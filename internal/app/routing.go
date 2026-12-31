package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/llm"
	"github.com/hzc19970630/rag-platform/internal/platform/netprobe"
	"github.com/hzc19970630/rag-platform/internal/platform/rerank"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

const (
	defaultRouteAdapterTimeout = 60 * time.Second
	adapterCacheMaxEntries     = 256
)

type cachedAdapter[T any] struct {
	value    T
	lastUsed uint64
}

// adapterCache bounds cached remote model adapters per process and evicts the
// least-recently-used half when full instead of wiping all active tenants.
type adapterCache[T any] struct {
	mu      sync.Mutex
	maxSize int
	seq     uint64
	entries map[string]cachedAdapter[T]
}

func newAdapterCache[T any](maxSize int) *adapterCache[T] {
	if maxSize <= 0 {
		maxSize = adapterCacheMaxEntries
	}
	return &adapterCache[T]{
		maxSize: maxSize,
		entries: make(map[string]cachedAdapter[T]),
	}
}

func (c *adapterCache[T]) get(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		var zero T
		return zero, false
	}
	c.seq++
	entry.lastUsed = c.seq
	c.entries[key] = entry
	return entry.value, true
}

func (c *adapterCache[T]) put(key string, value T) T {
	var evicted []T
	c.mu.Lock()
	if existing, ok := c.entries[key]; ok {
		c.seq++
		existing.lastUsed = c.seq
		c.entries[key] = existing
		c.mu.Unlock()
		return existing.value
	}
	if len(c.entries) >= c.maxSize {
		evicted = c.evictOldestHalfLocked()
	}
	c.seq++
	c.entries[key] = cachedAdapter[T]{value: value, lastUsed: c.seq}
	c.mu.Unlock()
	for _, item := range evicted {
		closeEvictedAdapter(item)
	}
	return value
}

func (c *adapterCache[T]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *adapterCache[T]) closeAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	items := make([]T, 0, len(c.entries))
	for key, entry := range c.entries {
		items = append(items, entry.value)
		delete(c.entries, key)
	}
	c.mu.Unlock()
	for _, item := range items {
		closeEvictedAdapter(item)
	}
}

func (c *adapterCache[T]) evictOldestHalfLocked() []T {
	type keyAge struct {
		key      string
		lastUsed uint64
	}
	items := make([]keyAge, 0, len(c.entries))
	for key, entry := range c.entries {
		items = append(items, keyAge{key: key, lastUsed: entry.lastUsed})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].lastUsed < items[j].lastUsed
	})
	evictCount := len(items) / 2
	if evictCount < 1 && len(items) > 0 {
		evictCount = 1
	}
	evicted := make([]T, 0, evictCount)
	for i := 0; i < evictCount; i++ {
		if entry, ok := c.entries[items[i].key]; ok {
			evicted = append(evicted, entry.value)
			delete(c.entries, items[i].key)
		}
	}
	return evicted
}

func closeEvictedAdapter(value any) {
	switch closer := value.(type) {
	case interface{ CloseIdleConnections() }:
		closer.CloseIdleConnections()
	case interface{ Close() error }:
		_ = closer.Close()
	case interface{ Close() }:
		closer.Close()
	}
}

// providerRoutes resolves a model name to the tenant provider that serves it.
// The registry owns the data; this package owns adapter construction, which is
// why the two are separate.
type providerRoutes interface {
	ProviderForModel(ctx context.Context, tenantID, modelName string) (modelregistry.ProviderRoute, error)
}

// routingChatter sends a call to the tenant provider when the request names a
// bound model. Everything else (session titles, projections, query rewriting,
// the worker) keeps the deployment adapter because it carries no Model.
type routingChatter struct {
	fallback model.Chatter
	routes   providerRoutes
	timeout  time.Duration
	cache    *adapterCache[*llm.RemoteChatter]
}

func newRoutingChatter(fallback model.Chatter, routes providerRoutes, timeout time.Duration) *routingChatter {
	if timeout <= 0 {
		timeout = defaultRouteAdapterTimeout
	}
	return &routingChatter{
		fallback: fallback,
		routes:   routes,
		timeout:  timeout,
		cache:    newAdapterCache[*llm.RemoteChatter](adapterCacheMaxEntries),
	}
}

func (c *routingChatter) Name() string { return c.fallback.Name() }

// Close releases idle HTTP connections on every cached tenant adapter and the
// deployment fallback adapter.
func (c *routingChatter) Close() error {
	if c == nil {
		return nil
	}
	c.cache.closeAll()
	closeEvictedAdapter(c.fallback)
	return nil
}

// SupportsToolCalls resolves the capability of the model this request names.
// A deployment alias falls back to the deployment adapter; an unknown tenant
// model keeps the fallback's capability so the request fails consistently.
func (c *routingChatter) SupportsToolCalls(ctx context.Context, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == c.fallback.Name() {
		return model.ChatterSupportsTools(c.fallback)
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok {
		return model.ChatterSupportsTools(c.fallback)
	}
	route, err := c.routes.ProviderForModel(ctx, tenantID, name)
	if err != nil {
		return model.ChatterSupportsTools(c.fallback)
	}
	return route.SupportsTools
}

// SupportsVisionModel resolves image capability for the named model. Unknown
// tenant models delegate to the fallback's per-model resolver so deployment
// OCR_VISION_MODEL sharing CHAT_BASE_URL is recognized while text-only models
// continue recording vision_unavailable.
func (c *routingChatter) SupportsVisionModel(ctx context.Context, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == c.fallback.Name() {
		return model.ChatterSupportsVisionFor(ctx, c.fallback, name)
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok || c.routes == nil {
		return model.ChatterSupportsVisionFor(ctx, c.fallback, name)
	}
	route, err := c.routes.ProviderForModel(ctx, tenantID, name)
	if err != nil {
		return model.ChatterSupportsVisionFor(ctx, c.fallback, name)
	}
	return route.SupportsVision
}

func (c *routingChatter) resolveTarget(ctx context.Context, request model.ChatRequest) (model.Chatter, error) {
	name := strings.TrimSpace(request.Model)
	if name == "" || name == c.fallback.Name() {
		return c.fallback, nil
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok {
		return c.fallback, nil
	}
	route, err := c.routes.ProviderForModel(ctx, tenantID, name)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			// A deployment alias (CHAT_MODELS) is served by the deployment
			// adapter; only a tenant catalog entry needs a routed provider.
			return c.fallback, nil
		}
		return nil, fmt.Errorf("route chat model %q: %w", name, err)
	}
	if route.Capability != model.CapabilityChat {
		return nil, fmt.Errorf("model %q is not a chat model", name)
	}
	return c.adapter(route)
}

func (c *routingChatter) Complete(ctx context.Context, request model.ChatRequest) (model.ChatResponse, error) {
	target, err := c.resolveTarget(ctx, request)
	if err != nil {
		return model.ChatResponse{}, err
	}
	return target.Complete(ctx, request)
}

// StreamComplete forwards token-level streaming to the resolved tenant or
// deployment adapter when it implements model.StreamingChatter, falling back
// cleanly to Complete otherwise.
func (c *routingChatter) StreamComplete(ctx context.Context, request model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	target, err := c.resolveTarget(ctx, request)
	if err != nil {
		return model.ChatResponse{}, err
	}
	if streamer, ok := target.(model.StreamingChatter); ok {
		return streamer.StreamComplete(ctx, request, onDelta)
	}
	return target.Complete(ctx, request)
}

func (c *routingChatter) adapter(route modelregistry.ProviderRoute) (*llm.RemoteChatter, error) {
	key := adapterCacheKey(route)
	if cached, ok := c.cache.get(key); ok {
		return cached, nil
	}
	supportsTools := route.SupportsTools
	supportsVision := route.SupportsVision
	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultRouteAdapterTimeout
	}
	options := llm.RemoteChatterOptions{
		BaseURL: route.BaseURL, APIKey: route.APIKey, Model: route.Model,
		Timeout: timeout, HealthURL: route.HealthURL,
		SupportsTools: &supportsTools, SupportsVision: &supportsVision,
	}
	if options.HealthURL == "" && route.Kind == modelregistry.ProviderKindOllama {
		options.HealthURL = strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1") + "/api/tags"
	}
	adapter, err := llm.NewRemoteChatter(options)
	if err != nil {
		return nil, fmt.Errorf("build chat adapter for provider %q: %w", route.ProviderID, err)
	}
	return c.cache.put(key, adapter), nil
}

var _ model.StreamingChatter = (*routingChatter)(nil)

// routingReranker mirrors the chatter for retrieval. Rerank itself always uses
// the deployment adapter; only a knowledge-base binding selects a tenant model.
type routingReranker struct {
	fallback retrieval.Reranker
	routes   providerRoutes
	timeout  time.Duration
	cache    *adapterCache[*rerank.RemoteReranker]
}

// newRoutingReranker wraps the deployment reranker whenever tenant provider
// routes are available — even when the deployment fallback is NoopReranker or
// LexicalReranker — so knowledge bases bound to a tenant-configured remote
// rerank provider still route to it.
func newRoutingReranker(fallback retrieval.Reranker, routes providerRoutes, timeout time.Duration) retrieval.Reranker {
	if routes == nil {
		return fallback
	}
	if timeout <= 0 {
		timeout = defaultRouteAdapterTimeout
	}
	return &routingReranker{
		fallback: fallback,
		routes:   routes,
		timeout:  timeout,
		cache:    newAdapterCache[*rerank.RemoteReranker](adapterCacheMaxEntries),
	}
}

type usageReportingReranker interface {
	RerankWithUsage(ctx context.Context, model, query string, candidates []retrieval.Candidate) ([]retrieval.Candidate, int, error)
}

func (r *routingReranker) Name() string { return r.fallback.Name() }

// Close releases idle HTTP connections on every cached tenant adapter and the
// deployment fallback adapter.
func (r *routingReranker) Close() error {
	if r == nil {
		return nil
	}
	r.cache.closeAll()
	closeEvictedAdapter(r.fallback)
	return nil
}

func (r *routingReranker) Rerank(ctx context.Context, query string, candidates []retrieval.Candidate) ([]retrieval.Candidate, error) {
	return r.fallback.Rerank(ctx, query, candidates)
}

func (r *routingReranker) RerankWithModel(ctx context.Context, modelName, query string, candidates []retrieval.Candidate) ([]retrieval.Candidate, error) {
	scored, _, err := r.RerankWithUsage(ctx, modelName, query, candidates)
	return scored, err
}

func (r *routingReranker) RerankWithUsage(ctx context.Context, modelName, query string, candidates []retrieval.Candidate) ([]retrieval.Candidate, int, error) {
	fallbackRerank := func(effectiveModel string) ([]retrieval.Candidate, int, error) {
		if effectiveModel != "" {
			if ur, ok := r.fallback.(usageReportingReranker); ok {
				return ur.RerankWithUsage(ctx, effectiveModel, query, candidates)
			}
			if mr, ok := r.fallback.(retrieval.ModelReranker); ok {
				scored, err := mr.RerankWithModel(ctx, effectiveModel, query, candidates)
				return scored, 0, err
			}
		} else if ur, ok := r.fallback.(usageReportingReranker); ok {
			return ur.RerankWithUsage(ctx, "", query, candidates)
		}
		scored, err := r.fallback.Rerank(ctx, query, candidates)
		return scored, 0, err
	}

	name := strings.TrimSpace(modelName)
	if name == "" || name == r.fallback.Name() {
		return fallbackRerank("")
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok {
		return fallbackRerank("")
	}
	route, err := r.routes.ProviderForModel(ctx, tenantID, name)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return fallbackRerank(name)
		}
		return nil, 0, fmt.Errorf("route rerank model %q: %w", name, err)
	}
	if route.Capability != model.CapabilityRerank {
		return nil, 0, fmt.Errorf("model %q is not a rerank model", name)
	}
	adapter, err := r.adapter(route)
	if err != nil {
		return nil, 0, err
	}
	return adapter.RerankWithUsage(ctx, route.Model, query, candidates)
}

func (r *routingReranker) adapter(route modelregistry.ProviderRoute) (*rerank.RemoteReranker, error) {
	if route.Kind != modelregistry.ProviderKindOpenAICompatible {
		return nil, fmt.Errorf("provider kind %q does not serve rerank", route.Kind)
	}
	key := adapterCacheKey(route)
	if cached, ok := r.cache.get(key); ok {
		return cached, nil
	}
	timeout := r.timeout
	if timeout <= 0 {
		timeout = defaultRouteAdapterTimeout
	}
	adapter, err := rerank.NewRemoteReranker(rerank.RemoteRerankerOptions{
		BaseURL: route.BaseURL, APIKey: route.APIKey, Model: route.Model,
		Protocol: route.RerankProtocol,
		Timeout:  timeout, HealthURL: route.HealthURL,
	})
	if err != nil {
		return nil, fmt.Errorf("build rerank adapter for provider %q: %w", route.ProviderID, err)
	}
	return r.cache.put(key, adapter), nil
}

// adapterCacheKey ties an adapter to the provider revision, endpoint, protocol,
// model, capabilities, and credential fingerprint so catalog edits (or synthetic
// routes sharing an UpdatedAt) never serve stale remote adapters.
func adapterCacheKey(route modelregistry.ProviderRoute) string {
	keyHash := sha256.Sum256([]byte(route.APIKey))
	return fmt.Sprintf("%s@%s|%s|%s|%s|%s|%s|tools=%t|vision=%t|key=%s",
		route.ProviderID,
		route.UpdatedAt.UTC().Format(time.RFC3339Nano),
		route.Kind,
		route.BaseURL,
		route.HealthURL,
		route.RerankProtocol,
		route.Model,
		route.SupportsTools,
		route.SupportsVision,
		hex.EncodeToString(keyHash[:8]),
	)
}

// probeProviderRoute is the registry's liveness hook. It checks the provider
// endpoint directly; a 401/403 means the stored credential is wrong.
func probeProviderRoute(ctx context.Context, route modelregistry.ProviderRoute) error {
	endpoint := strings.TrimSpace(route.HealthURL)
	if endpoint == "" {
		endpoint = defaultProviderHealthURL(route)
	}
	return netprobe.Check(ctx, endpoint, route.APIKey)
}

func defaultProviderHealthURL(route modelregistry.ProviderRoute) string {
	baseURL := strings.TrimRight(route.BaseURL, "/")
	if route.Kind == modelregistry.ProviderKindOllama {
		return strings.TrimSuffix(baseURL, "/v1") + "/api/tags"
	}
	if route.Capability == model.CapabilityRerank {
		lower := strings.ToLower(baseURL)
		if idx := strings.Index(lower, "/services/rerank/text-rerank"); idx >= 0 {
			baseURL = strings.TrimRight(baseURL[:idx], "/")
		} else if strings.HasSuffix(lower, "/reranks") {
			baseURL = strings.TrimRight(baseURL[:len(baseURL)-len("/reranks")], "/")
		} else if strings.HasSuffix(lower, "/rerank") {
			baseURL = strings.TrimRight(baseURL[:len(baseURL)-len("/rerank")], "/")
		}
		return baseURL + "/health"
	}
	return baseURL + "/models"
}
