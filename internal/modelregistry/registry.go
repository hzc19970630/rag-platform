// Package modelregistry owns the deployment model catalog, the tenant provider
// catalog and the knowledge-base bindings that route chat, embedding and rerank
// calls. The deployment half is in-process: it describes the adapters this
// process built. The tenant half is persisted, so an administrator can add a
// provider without a redeploy; both are validated against what can be served.
package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const defaultHealthTTL = 30 * time.Second

// In-memory cache caps prevent unbounded growth under high tenant or provider
// churn. Package-level vars allow deterministic boundary testing.
var (
	maxProviderHealthEntries = 4096
	maxUsageWindowEntries    = 4096
	maxWarnedBudgetEntries   = 4096
)

const budgetLockShards = 256

// Model is one adapter this deployment can route to. Probe reports provider
// health; nil means the adapter has no remote dependency and is always healthy.
// ProviderID is empty for the deployment catalog and set for tenant providers.
type Model struct {
	Name       string
	Provider   string
	ProviderID string
	Version    string
	// Dimension is the embedding vector length. It is zero for chat and rerank
	// models and for adapters whose dimension is not fixed.
	Dimension    int
	Capabilities []model.Capability
	Probe        func(context.Context) error
	// SupportsVision declares whether this deployment chat model accepts image parts.
	SupportsVision bool
	// Optional USD cost hints per 1M tokens so deployment-catalog models can
	// participate in cost tracking and budget enforcement alongside tenant models.
	InputCostPerMillionUSD  float64
	OutputCostPerMillionUSD float64
}

// Resolution is the effective model for one knowledge base after applying the
// configured binding, provider health and the fallback default.
type Resolution struct {
	Requested  model.ModelRef
	Effective  model.ModelRef
	ProviderID string
	Degraded   bool
	Reason     string
}

// EmbeddingSpace is the exact vector space one knowledge base is pinned to.
// Deployment means the in-process adapter serves it; otherwise Route describes
// the tenant provider the composition root must build an adapter for.
type EmbeddingSpace struct {
	Binding    model.EmbeddingBinding
	Deployment bool
	Route      ProviderRoute
}

// HealthStatus is one provider probe result.
type HealthStatus struct {
	Model      string
	Provider   string
	Capability string
	Source     string
	Version    string
	Healthy    bool
	Error      string
	CheckedAt  time.Time
}

// Options configures the deployment catalog.
type Options struct {
	Models []Model
	// Defaults maps each routed capability to the model used when a knowledge
	// base has no binding or its bound provider is degraded.
	Defaults map[model.Capability]string
	// DeploymentVisionModel is the optional fallback OCR vision model from env.
	DeploymentVisionModel string
	// OfflineOCRMode controls B42 pure-intranet CPU OCR ("off" | "fallback" | "only").
	OfflineOCRMode string
	// OfflineOCREngine selects the offline OCR backend ("auto" | "tesseract" | "rapidocr").
	OfflineOCREngine string
	// RequestsPerMinute bounds catalog resolutions per tenant and capability.
	// Zero disables the limit.
	RequestsPerMinute int
	HealthTTL         time.Duration
	Now               func() time.Time
	// ValidateEgressURL optionally enforces B8 model egress allowlisting when
	// tenants create, update, or probe model provider endpoints.
	ValidateEgressURL func(ctx context.Context, rawURL string) error
	// Cipher protects tenant provider credentials. A registry without one can
	// still resolve the deployment catalog, but provider writes are rejected.
	Cipher SecretCipher
	// ProbeProvider checks a tenant provider's endpoint. The composition root
	// supplies it because probing an HTTP endpoint belongs there.
	ProbeProvider func(context.Context, ProviderRoute) error
	// Metrics records budget warnings, blocks, tokens and fallback switches.
	Metrics metrics.Recorder
	// BudgetStore optionally backs multi-replica budget reservations and RPM
	// quotas (e.g., via NewRedisBudgetStore). Nil uses in-process maps.
	BudgetStore BudgetReservationStore
	// BudgetStoreFailClosed rejects calls under a hard budget cap with
	// ErrBudgetStoreUnavailable when the configured BudgetStore is unreachable
	// instead of degrading to process-local reservations. Defaults to false.
	BudgetStoreFailClosed bool
}

// Registry is safe for concurrent use by the API and worker processes.
type Registry struct {
	db                    *gorm.DB
	maintenanceDB         *gorm.DB
	deploymentVisionModel string
	offlineOCRMode        string
	offlineOCREngine      string
	requestsPerMinute     int
	healthTTL             time.Duration
	now                   func() time.Time
	validateEgressURL     func(ctx context.Context, rawURL string) error
	cipher                SecretCipher
	probeProvider         func(context.Context, ProviderRoute) error
	metrics               metrics.Recorder
	budgetStoreFailClosed bool

	budgetStoreBackoffUntil atomic.Int64

	mu                     sync.Mutex
	models                 map[string]Model
	defaults               map[model.Capability]string
	health                 map[string]healthEntry
	providerHealth         map[string]healthEntry
	probeInFlight          map[string]*probeCall
	usage                  map[string]usageWindow
	warnedBudgets          map[string]time.Time
	budgetPolicyFlagsCache map[string]budgetPolicyFlagsCacheEntry
	budgetLocks            [budgetLockShards]sync.Mutex
	budgetReservations     map[string][]budgetReservation
	budgetStore            BudgetReservationStore
	knownTables            sync.Map
}

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// usage-event retention purges.
func (r *Registry) SetMaintenanceDB(db *gorm.DB) {
	if r != nil {
		r.maintenanceDB = db
	}
}

func (r *Registry) maintDB() *gorm.DB {
	if r != nil && r.maintenanceDB != nil {
		return r.maintenanceDB
	}
	return r.db
}

type probeCall struct {
	done   chan struct{}
	result healthEntry
}

type budgetReservation struct {
	requestID string
	operation string
	tokens    int64
	costUSD   float64
	expiresAt time.Time
}

type budgetPolicyFlags struct {
	hasCostPolicy bool
	hasHardCap    bool
}

type budgetPolicyFlagsCacheEntry struct {
	flags     budgetPolicyFlags
	checkedAt time.Time
}

type healthEntry struct {
	healthy  bool
	timedOut bool
	err      string
	checked  time.Time
}

type usageWindow struct {
	start time.Time
	count int
}

// New validates the catalog before it is wired into request handling.
func New(db *gorm.DB, options Options) (*Registry, error) {
	if options.HealthTTL <= 0 {
		options.HealthTTL = defaultHealthTTL
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	recorder := options.Metrics
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	offlineMode := strings.ToLower(strings.TrimSpace(options.OfflineOCRMode))
	if offlineMode == "" {
		offlineMode = OfflineOCRModeOff
	}
	offlineEngine := strings.ToLower(strings.TrimSpace(options.OfflineOCREngine))
	if offlineEngine == "" {
		offlineEngine = "auto"
	}
	registry := &Registry{
		db:                     db,
		deploymentVisionModel:  strings.TrimSpace(options.DeploymentVisionModel),
		offlineOCRMode:         offlineMode,
		offlineOCREngine:       offlineEngine,
		requestsPerMinute:      options.RequestsPerMinute,
		healthTTL:              options.HealthTTL,
		now:                    options.Now,
		validateEgressURL:      options.ValidateEgressURL,
		cipher:                 options.Cipher,
		probeProvider:          options.ProbeProvider,
		metrics:                recorder,
		budgetStoreFailClosed:  options.BudgetStoreFailClosed,
		models:                 make(map[string]Model, len(options.Models)),
		defaults:               make(map[model.Capability]string, len(options.Defaults)),
		health:                 make(map[string]healthEntry),
		providerHealth:         make(map[string]healthEntry),
		probeInFlight:          make(map[string]*probeCall),
		usage:                  make(map[string]usageWindow),
		warnedBudgets:          make(map[string]time.Time),
		budgetPolicyFlagsCache: make(map[string]budgetPolicyFlagsCacheEntry),
		budgetReservations:     make(map[string][]budgetReservation),
		budgetStore:            options.BudgetStore,
	}
	for _, entry := range options.Models {
		entry.Name = strings.TrimSpace(entry.Name)
		if entry.Name == "" {
			return nil, fmt.Errorf("model registry: model name is required")
		}
		if len(entry.Capabilities) == 0 {
			return nil, fmt.Errorf("model registry: model %q has no capability", entry.Name)
		}
		if entry.Version == "" {
			entry.Version = "deployment"
		}
		if math.IsNaN(entry.InputCostPerMillionUSD) || math.IsInf(entry.InputCostPerMillionUSD, 0) || entry.InputCostPerMillionUSD < 0 {
			return nil, fmt.Errorf("model registry: model %q has invalid input_cost_per_million_usd", entry.Name)
		}
		if math.IsNaN(entry.OutputCostPerMillionUSD) || math.IsInf(entry.OutputCostPerMillionUSD, 0) || entry.OutputCostPerMillionUSD < 0 {
			return nil, fmt.Errorf("model registry: model %q has invalid output_cost_per_million_usd", entry.Name)
		}
		if _, exists := registry.models[entry.Name]; exists {
			return nil, fmt.Errorf("model registry: duplicate model %q", entry.Name)
		}
		registry.models[entry.Name] = entry
	}
	for capability, name := range options.Defaults {
		entry, ok := registry.models[name]
		if !ok || !entry.supports(capability) {
			return nil, fmt.Errorf("model registry: default %s model %q is not registered", capability, name)
		}
		registry.defaults[capability] = name
	}
	return registry, nil
}

func (m Model) supports(capability model.Capability) bool {
	for _, candidate := range m.Capabilities {
		if candidate == capability {
			return true
		}
	}
	return false
}

func (m Model) ref() model.ModelRef {
	return model.ModelRef{Model: m.Name, Provider: m.Provider, Version: m.Version}
}

// ResolveBinding validates a binding write. An empty request resolves to the
// deployment default, which is how a knowledge base inherits routing. Tenant
// catalog entries are validated against the provider that serves them.
func (r *Registry) ResolveBinding(ctx context.Context, tenantID string, capability model.Capability, requested string) (model.ModelRef, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = r.defaults[capability]
	}
	if entry, ok := r.models[name]; ok {
		if !entry.supports(capability) {
			return model.ModelRef{}, apperror.Invalidf("unsupported %s model %q", capability, name)
		}
		return entry.ref(), nil
	}
	entry, provider, err := r.loadTenantEntry(ctx, tenantID, name)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.ModelRef{}, apperror.Invalidf("unsupported %s model %q", capability, name)
		}
		return model.ModelRef{}, err
	}
	if model.Capability(entry.Capability) != capability {
		return model.ModelRef{}, apperror.Invalidf("model %q does not support %s", name, capability)
	}
	if !entry.Enabled || !provider.Enabled {
		return model.ModelRef{}, apperror.Invalidf("%s model %q is disabled", capability, name)
	}
	return model.ModelRef{Model: entry.Model, Provider: provider.Name, Version: entry.Version}, nil
}

// ResolveForKnowledgeBase reads the knowledge base binding, verifies provider
// health and falls back to the deployment default when the bound provider is
// degraded. It also enforces the per-tenant model request budget.
func (r *Registry) ResolveForKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID string, capability model.Capability) (Resolution, error) {
	var row models.KnowledgeBase
	if err := r.db.WithContext(ctx).
		Select("id", "tenant_id", "chat_model", "chat_model_version", "rerank_model", "rerank_model_version", "embedding_model", "embedding_dimension").
		Where("tenant_id = ? AND id = ?", tenantID, knowledgeBaseID).
		Take(&row).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return Resolution{}, apperror.ErrNotFound
		}
		return Resolution{}, fmt.Errorf("load model binding: %w", err)
	}
	requested := bindingName(row, capability)
	resolution, err := r.resolveFor(ctx, tenantID, capability, requested)
	if err != nil {
		return Resolution{}, err
	}
	if capability == model.CapabilityRerank && (resolution.Effective.Model == "none" || resolution.Effective.Model == "lexical-overlap") {
		return resolution, nil
	}
	if err := r.consumeQuota(ctx, tenantID, capability); err != nil {
		return Resolution{}, err
	}
	return resolution, nil
}

// ResolveEmbedding returns the exact vector space a knowledge base is pinned
// to. Unlike chat and rerank it never falls back: substituting another
// embedding model would silently mix two vector spaces, so a missing, disabled
// or mismatched provider is an error the caller must surface.
func (r *Registry) ResolveEmbedding(ctx context.Context, tenantID, knowledgeBaseID string) (EmbeddingSpace, error) {
	var row models.KnowledgeBase
	if err := r.db.WithContext(ctx).
		Select("id", "embedding_model", "embedding_dimension").
		Where("tenant_id = ? AND id = ?", tenantID, knowledgeBaseID).
		Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return EmbeddingSpace{}, apperror.ErrNotFound
		}
		return EmbeddingSpace{}, fmt.Errorf("load embedding binding: %w", err)
	}
	binding, deployment, route, err := r.embeddingModel(ctx, tenantID, row.EmbeddingModel)
	if err != nil {
		return EmbeddingSpace{}, err
	}
	if row.EmbeddingDimension != 0 && row.EmbeddingDimension != binding.Dimension {
		return EmbeddingSpace{}, apperror.Invalidf("knowledge base %s is bound to %s/%d, the model serves %d dimensions", knowledgeBaseID, binding.Model, row.EmbeddingDimension, binding.Dimension)
	}
	return EmbeddingSpace{Binding: binding, Deployment: deployment, Route: route}, nil
}

// ResolveEmbeddingModel validates a binding write and returns the dimension the
// model actually produces. An empty name resolves to the deployment default.
func (r *Registry) ResolveEmbeddingModel(ctx context.Context, tenantID, requested string) (model.EmbeddingBinding, error) {
	binding, _, _, err := r.embeddingModel(ctx, tenantID, requested)
	return binding, err
}

// ResolveEmbeddingModelSpace resolves a model name to the space it serves. It
// backs migrations, where the target model is not yet the knowledge-base
// binding and the caller needs the provider route to build an adapter.
func (r *Registry) ResolveEmbeddingModelSpace(ctx context.Context, tenantID, requested string) (EmbeddingSpace, error) {
	binding, deployment, route, err := r.embeddingModel(ctx, tenantID, requested)
	if err != nil {
		return EmbeddingSpace{}, err
	}
	return EmbeddingSpace{Binding: binding, Deployment: deployment, Route: route}, nil
}

// embeddingModel resolves one embedding model name. Empty means the deployment
// default. It never substitutes another model: a fallback would silently move
// a knowledge base into a different vector space.
func (r *Registry) embeddingModel(ctx context.Context, tenantID, requested string) (model.EmbeddingBinding, bool, ProviderRoute, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		// A pre-upgrade row inherits the deployment default; the binding is
		// backfilled at startup, so this path only covers an in-flight row.
		entry, ok := r.models[r.defaults[model.CapabilityEmbedding]]
		if !ok || !entry.supports(model.CapabilityEmbedding) || entry.Dimension <= 0 {
			return model.EmbeddingBinding{}, false, ProviderRoute{}, fmt.Errorf("model registry: no deployment embedding model is registered")
		}
		return model.EmbeddingBinding{Model: entry.Name, Dimension: entry.Dimension}, true, ProviderRoute{}, nil
	}
	if entry, ok := r.models[name]; ok {
		if !entry.supports(model.CapabilityEmbedding) {
			return model.EmbeddingBinding{}, false, ProviderRoute{}, apperror.Invalidf("model %q does not support embedding", name)
		}
		if entry.Dimension <= 0 {
			return model.EmbeddingBinding{}, false, ProviderRoute{}, fmt.Errorf("model registry: deployment embedding model %q has no dimension", name)
		}
		return model.EmbeddingBinding{Model: entry.Name, Dimension: entry.Dimension}, true, ProviderRoute{}, nil
	}
	entry, provider, err := r.loadTenantEntry(ctx, tenantID, name)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.EmbeddingBinding{}, false, ProviderRoute{}, apperror.Invalidf("unsupported embedding model %q", name)
		}
		return model.EmbeddingBinding{}, false, ProviderRoute{}, fmt.Errorf("resolve embedding model %q: %w", name, err)
	}
	if model.Capability(entry.Capability) != model.CapabilityEmbedding {
		return model.EmbeddingBinding{}, false, ProviderRoute{}, apperror.Invalidf("model %q does not support embedding", name)
	}
	if !entry.Enabled || !provider.Enabled {
		return model.EmbeddingBinding{}, false, ProviderRoute{}, apperror.Invalidf("embedding model %q is disabled", name)
	}
	if entry.Dimension <= 0 {
		return model.EmbeddingBinding{}, false, ProviderRoute{}, apperror.Invalidf("embedding model %q has no dimension", name)
	}
	route, err := r.routeFor(provider, entry)
	if err != nil {
		return model.EmbeddingBinding{}, false, ProviderRoute{}, fmt.Errorf("resolve embedding provider %q: %w", name, err)
	}
	return model.EmbeddingBinding{Model: entry.Model, Dimension: entry.Dimension}, false, route, nil
}

func bindingName(row models.KnowledgeBase, capability model.Capability) string {
	switch capability {
	case model.CapabilityChat:
		return row.ChatModel
	case model.CapabilityRerank:
		return row.RerankModel
	case model.CapabilityEmbedding:
		return row.EmbeddingModel
	default:
		return ""
	}
}

// resolveFor routes one binding. Deployment models keep the historical health
// and fallback semantics; tenant entries degrade the same way when their
// provider is missing, disabled or unhealthy.
func (r *Registry) resolveFor(ctx context.Context, tenantID string, capability model.Capability, requested string) (Resolution, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		return r.resolve(ctx, capability, "")
	}
	if _, ok := r.models[name]; ok {
		return r.resolve(ctx, capability, name)
	}
	entry, provider, err := r.loadTenantEntry(ctx, tenantID, name)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return r.fallback(ctx, capability, requested, "bound model is not registered")
		}
		return Resolution{}, err
	}
	if model.Capability(entry.Capability) != capability {
		return r.fallback(ctx, capability, requested, "bound model does not support "+string(capability))
	}
	if !entry.Enabled || !provider.Enabled {
		return r.fallback(ctx, capability, requested, "bound model is disabled")
	}
	healthy, timedOut := r.probeProviderHealth(ctx, provider, []models.ModelCatalogEntry{entry})
	if healthy {
		return Resolution{
			Requested:  model.ModelRef{Model: entry.Model, Provider: provider.Name, Version: entry.Version},
			Effective:  model.ModelRef{Model: entry.Model, Provider: provider.Name, Version: entry.Version},
			ProviderID: provider.ID,
		}, nil
	}
	if timedOut {
		return Resolution{
			Requested:  model.ModelRef{Model: entry.Model, Provider: provider.Name, Version: entry.Version},
			Effective:  model.ModelRef{Model: entry.Model, Provider: provider.Name, Version: entry.Version},
			ProviderID: provider.ID,
			Degraded:   true,
			Reason:     "provider health probe timed out; attempting the bound model",
		}, nil
	}
	return r.fallback(ctx, capability, requested, "bound provider is unhealthy")
}

func (r *Registry) fallback(ctx context.Context, capability model.Capability, requested, reason string) (Resolution, error) {
	fallbackName := r.defaults[capability]
	fallback, ok := r.models[fallbackName]
	if !ok || !fallback.supports(capability) {
		return Resolution{}, fmt.Errorf("model registry: no %s model is registered", capability)
	}
	if healthy, _ := r.probeHealth(ctx, fallback); !healthy {
		return Resolution{}, fmt.Errorf("model registry: no healthy %s provider is available", capability)
	}
	return r.degraded(model.ModelRef{Model: requested}, fallback, reason)
}

func (r *Registry) resolve(ctx context.Context, capability model.Capability, requested string) (Resolution, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = r.defaults[capability]
	}
	bound, ok := r.models[name]
	if !ok || !bound.supports(capability) {
		// A binding can outlive a catalog entry after a deployment rollback.
		// Degrading to the default is safer than failing every query.
		name = r.defaults[capability]
		bound, ok = r.models[name]
		if !ok || !bound.supports(capability) {
			return Resolution{}, fmt.Errorf("model registry: no %s model is registered", capability)
		}
		return r.degraded(model.ModelRef{Model: requested}, bound, "bound model is not registered")
	}
	healthy, timedOut := r.probeHealth(ctx, bound)
	if healthy {
		return Resolution{Requested: bound.ref(), Effective: bound.ref()}, nil
	}
	fallbackName := r.defaults[capability]
	fallback, ok := r.models[fallbackName]
	if !ok || !fallback.supports(capability) || fallback.Name == bound.Name {
		if timedOut {
			// A probe timeout is inconclusive and must not become a request-path
			// outage: attempt the real call and let it report its own failure.
			return r.degraded(bound.ref(), bound, "provider health probe timed out; attempting the bound model")
		}
		return Resolution{}, fmt.Errorf("model registry: %s provider for model %q is unhealthy", capability, bound.Name)
	}
	fallbackHealthy, fallbackTimedOut := r.probeHealth(ctx, fallback)
	if !fallbackHealthy {
		if fallbackTimedOut {
			return r.degraded(bound.ref(), fallback, "fallback provider health probe timed out; attempting it")
		}
		if timedOut {
			return r.degraded(bound.ref(), bound, "fallback provider is unhealthy; attempting the bound model")
		}
		return Resolution{}, fmt.Errorf("model registry: no healthy %s provider is available", capability)
	}
	return r.degraded(bound.ref(), fallback, "bound provider is unhealthy")
}

// hasTable memoizes positive table-existence checks per Registry so hot paths
// never issue repeated information_schema queries on PostgreSQL while still
// discovering tables migrated lazily in unit tests.
func (r *Registry) hasTable(db *gorm.DB, model any, tableName string) bool {
	if db == nil {
		return false
	}
	if _, ok := r.knownTables.Load(tableName); ok {
		return true
	}
	if db.Migrator().HasTable(model) {
		r.knownTables.Store(tableName, struct{}{})
		return true
	}
	return false
}

func (r *Registry) loadTenantEntry(ctx context.Context, tenantID, name string) (models.ModelCatalogEntry, models.ModelProvider, error) {
	var entry models.ModelCatalogEntry
	if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).Where("model = ?", name).Take(&entry).Error; err != nil {
		return models.ModelCatalogEntry{}, models.ModelProvider{}, err
	}
	var provider models.ModelProvider
	if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).Where("id = ?", entry.ProviderID).Take(&provider).Error; err != nil {
		return models.ModelCatalogEntry{}, models.ModelProvider{}, err
	}
	return entry, provider, nil
}

// runDedupedProbe checks the health cache, coalesces concurrent probes for the
// same key on TTL expiry to prevent thundering herds, and stamps checked AFTER
// the probe finishes so slow probes do not immediately expire their own TTL.
func (r *Registry) runDedupedProbe(
	ctx context.Context,
	inflightKey string,
	lookup func(now time.Time) (healthEntry, bool),
	store func(entry healthEntry, finishedAt time.Time),
	probe func(context.Context) error,
) healthEntry {
	now := r.now()
	r.mu.Lock()
	if cached, ok := lookup(now); ok {
		r.mu.Unlock()
		return cached
	}
	if r.probeInFlight == nil {
		r.probeInFlight = make(map[string]*probeCall)
	}
	if call, inFlight := r.probeInFlight[inflightKey]; inFlight {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.result
		case <-ctx.Done():
			err := ctx.Err()
			return healthEntry{
				healthy:  false,
				timedOut: probeTimedOut(err) || errors.Is(err, context.DeadlineExceeded),
				err:      err.Error(),
				checked:  r.now(),
			}
		}
	}
	call := &probeCall{done: make(chan struct{})}
	r.probeInFlight[inflightKey] = call
	r.mu.Unlock()

	err := probe(ctx)
	finishedAt := r.now()
	next := healthEntry{healthy: err == nil, timedOut: probeTimedOut(err), checked: finishedAt}
	if err != nil {
		next.err = err.Error()
	}

	r.mu.Lock()
	delete(r.probeInFlight, inflightKey)
	if ctx.Err() == nil {
		store(next, finishedAt)
	}
	call.result = next
	close(call.done)
	r.mu.Unlock()
	return next
}

// probeProviderHealth caches per provider revision: a catalog edit bumps
// updated_at, which invalidates the cached verdict. The first enabled entry
// supplies the endpoint identity; probing is provider-level.
func (r *Registry) probeProviderHealth(ctx context.Context, provider models.ModelProvider, entries []models.ModelCatalogEntry) (healthy, timedOut bool) {
	healthy, timedOut, _ = r.probeProviderHealthDetail(ctx, provider, entries)
	return healthy, timedOut
}

func (r *Registry) probeProviderHealthDetail(ctx context.Context, provider models.ModelProvider, entries []models.ModelCatalogEntry) (healthy, timedOut bool, errMsg string) {
	if r.probeProvider == nil {
		return true, false, ""
	}
	key := provider.ID + "@" + provider.UpdatedAt.UTC().Format(time.RFC3339Nano)
	entry := r.runDedupedProbe(
		ctx,
		"provider:"+key,
		func(now time.Time) (healthEntry, bool) {
			cached, ok := r.providerHealth[key]
			if ok && now.Sub(cached.checked) < r.healthTTL {
				return cached, true
			}
			return healthEntry{}, false
		},
		func(next healthEntry, finishedAt time.Time) {
			r.evictProviderHealthLocked(finishedAt, key)
			r.providerHealth[key] = next
		},
		func(probeCtx context.Context) error {
			return r.probeProviderRow(probeCtx, provider, entries)
		},
	)
	return entry.healthy, entry.timedOut, entry.err
}

// evictProviderHealthLocked keeps r.providerHealth strictly bounded: expired
// entries are pruned first, and if still at capacity the oldest entries are
// evicted down to 75% capacity to amortize churn. Caller must hold r.mu.
func (r *Registry) evictProviderHealthLocked(now time.Time, incomingKey string) {
	limit := maxProviderHealthEntries
	if limit <= 0 || len(r.providerHealth) < limit {
		return
	}
	if _, exists := r.providerHealth[incomingKey]; exists {
		return
	}
	for k, entry := range r.providerHealth {
		if now.Sub(entry.checked) >= r.healthTTL {
			delete(r.providerHealth, k)
		}
	}
	if len(r.providerHealth) < limit {
		return
	}
	type item struct {
		key     string
		checked time.Time
	}
	items := make([]item, 0, len(r.providerHealth))
	for k, entry := range r.providerHealth {
		items = append(items, item{key: k, checked: entry.checked})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].checked.Equal(items[j].checked) {
			return items[i].checked.Before(items[j].checked)
		}
		return items[i].key < items[j].key
	})
	target := (limit * 3) / 4
	if target >= limit {
		target = limit - 1
	}
	evictCount := len(items) - target
	for i := 0; i < evictCount && i < len(items); i++ {
		delete(r.providerHealth, items[i].key)
	}
}

// probeProviderRow performs one fresh probe for the provider's first enabled
// entry. A provider with no entries has nothing to serve, so it counts healthy.
func (r *Registry) probeProviderRow(ctx context.Context, provider models.ModelProvider, entries []models.ModelCatalogEntry) error {
	if r.probeProvider == nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.Enabled {
			continue
		}
		route, err := r.routeFor(provider, entry)
		if err != nil {
			return err
		}
		return r.probeProvider(ctx, route)
	}
	return nil
}

// routeFor decrypts one entry's provider into the connection the composition
// root uses for both probing and request routing.
func (r *Registry) routeFor(provider models.ModelProvider, entry models.ModelCatalogEntry) (ProviderRoute, error) {
	apiKey := ""
	if strings.TrimSpace(provider.APIKeyCipher) != "" {
		if r.cipher == nil {
			return ProviderRoute{}, fmt.Errorf("credential encryption is not configured")
		}
		plaintext, err := r.cipher.Decrypt(provider.APIKeyCipher)
		if err != nil {
			return ProviderRoute{}, fmt.Errorf("decrypt provider credential: %w", err)
		}
		apiKey = string(plaintext)
	}
	return ProviderRoute{
		ProviderID: provider.ID, Kind: provider.Kind, BaseURL: provider.BaseURL, APIKey: apiKey,
		HealthURL: provider.HealthURL, RerankProtocol: provider.RerankProtocol,
		Model: entry.Model, Version: entry.Version,
		Dimension: entry.Dimension, Capability: model.Capability(entry.Capability),
		SupportsTools:           entry.SupportsTools && model.Capability(entry.Capability) == model.CapabilityChat,
		SupportsVision:          entry.SupportsVision && model.Capability(entry.Capability) == model.CapabilityChat,
		InputCostPerMillionUSD:  entry.InputCostPerMillionUSD,
		OutputCostPerMillionUSD: entry.OutputCostPerMillionUSD,
		UpdatedAt:               provider.UpdatedAt,
	}, nil
}

func (r *Registry) degraded(requested model.ModelRef, effective Model, reason string) (Resolution, error) {
	return Resolution{Requested: requested, Effective: effective.ref(), Degraded: true, Reason: reason}, nil
}

// ChatModel is the conversation-facing resolver. An empty string means the
// adapter's configured model, which is what offline adapters expect.
func (r *Registry) ChatModel(ctx context.Context, tenantID, knowledgeBaseID string) (string, error) {
	resolution, err := r.ResolveForKnowledgeBase(ctx, tenantID, knowledgeBaseID, model.CapabilityChat)
	if err != nil {
		return "", err
	}
	return resolution.Effective.Model, nil
}

// RerankModel is the retrieval-facing resolver. It performs the same binding,
// health and quota checks as ChatModel.
func (r *Registry) RerankModel(ctx context.Context, tenantID, knowledgeBaseID string) (string, error) {
	resolution, err := r.ResolveForKnowledgeBase(ctx, tenantID, knowledgeBaseID, model.CapabilityRerank)
	if err != nil {
		return "", err
	}
	return resolution.Effective.Model, nil
}

// probeHealth returns the cached provider state and whether the last failure
// was a timeout. A timeout is treated as inconclusive: it may only be the
// health endpoint being slow while completions still work.
func (r *Registry) probeHealth(ctx context.Context, entry Model) (healthy, timedOut bool) {
	if entry.Probe == nil {
		return true, false
	}
	res := r.runDedupedProbe(
		ctx,
		"deploy:"+entry.Name,
		func(now time.Time) (healthEntry, bool) {
			cached, ok := r.health[entry.Name]
			if ok && now.Sub(cached.checked) < r.healthTTL {
				return cached, true
			}
			return healthEntry{}, false
		},
		func(next healthEntry, _ time.Time) {
			r.health[entry.Name] = next
		},
		entry.Probe,
	)
	return res.healthy, res.timedOut
}

func probeTimedOut(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func capabilityOf(capabilities []model.Capability) string {
	if len(capabilities) == 0 {
		return ""
	}
	return string(capabilities[0])
}

// TestDeploymentCapability probes every deployment adapter serving one
// capability. It backs the configuration "test connection" button without
// exposing adapter credentials to the transport layer.
func (r *Registry) TestDeploymentCapability(ctx context.Context, capability model.Capability) (ProviderTestResult, error) {
	r.mu.Lock()
	entries := make([]Model, 0, len(r.models))
	for _, entry := range r.models {
		entries = append(entries, entry)
	}
	r.mu.Unlock()
	result := ProviderTestResult{Healthy: true, CheckedAt: r.now().UTC()}
	found := false
	for _, entry := range entries {
		if !entry.supports(capability) {
			continue
		}
		found = true
		if entry.Probe == nil {
			continue
		}
		if err := entry.Probe(ctx); err != nil {
			result.Healthy = false
			result.Error = err.Error()
			return result, nil
		}
	}
	if !found {
		return ProviderTestResult{}, apperror.Invalidf("no deployment model serves capability %q", capability)
	}
	return result, nil
}

// SetBudgetStore attaches an optional shared BudgetReservationStore (such as
// NewRedisBudgetStore) for cross-replica budget reservations and RPM quotas.
// Passing nil reverts to in-process maps.
func (r *Registry) SetBudgetStore(store BudgetReservationStore) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.budgetStore = store
	r.mu.Unlock()
	r.budgetStoreBackoffUntil.Store(0)
}

func (r *Registry) activeBudgetStore() BudgetReservationStore {
	r.mu.Lock()
	store := r.budgetStore
	r.mu.Unlock()
	return store
}

func (r *Registry) consumeQuota(ctx context.Context, tenantID string, capability model.Capability) error {
	if r.requestsPerMinute <= 0 {
		return nil
	}
	now := r.now()
	if store := r.activeBudgetStore(); store != nil {
		if !r.budgetStoreInBackoff(now) {
			storeCtx, cancel := budgetStoreCallContext(ctx)
			admitted, err := store.ConsumeRPM(storeCtx, tenantID, string(capability), r.requestsPerMinute, now)
			cancel()
			if err == nil {
				r.noteBudgetStoreSuccess()
				if !admitted {
					return fmt.Errorf("%w: the model request budget of %d per minute has been consumed", apperror.ErrQuotaExceeded, r.requestsPerMinute)
				}
				return nil
			}
			r.noteBudgetStoreFailure(now, "rpm")
			slog.Warn("model_rpm_store_fallback", "tenant_id", tenantID, "capability", string(capability), "error", err)
		} else if r.metrics != nil {
			r.metrics.Inc("model_budget_store_fallback_total", metrics.Labels("operation", "rpm_backoff"))
		}
	}
	key := tenantID + "|" + string(capability)
	r.mu.Lock()
	defer r.mu.Unlock()
	window := r.usage[key]
	if window.start.IsZero() || now.Sub(window.start) >= time.Minute {
		window = usageWindow{start: now}
	}
	if window.count >= r.requestsPerMinute {
		return fmt.Errorf("%w: the model request budget of %d per minute has been consumed", apperror.ErrQuotaExceeded, r.requestsPerMinute)
	}
	window.count++
	r.evictUsageLocked(now, key)
	r.usage[key] = window
	return nil
}

// evictUsageLocked bounds r.usage by pruning expired 1-minute windows first
// and evicting the oldest entries down to 75% capacity if still at limit.
// Caller must hold r.mu.
func (r *Registry) evictUsageLocked(now time.Time, incomingKey string) {
	limit := maxUsageWindowEntries
	if limit <= 0 || len(r.usage) < limit {
		return
	}
	if _, exists := r.usage[incomingKey]; exists {
		return
	}
	for k, w := range r.usage {
		if now.Sub(w.start) >= time.Minute {
			delete(r.usage, k)
		}
	}
	if len(r.usage) < limit {
		return
	}
	type item struct {
		key   string
		start time.Time
	}
	items := make([]item, 0, len(r.usage))
	for k, w := range r.usage {
		items = append(items, item{key: k, start: w.start})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].start.Equal(items[j].start) {
			return items[i].start.Before(items[j].start)
		}
		return items[i].key < items[j].key
	})
	target := (limit * 3) / 4
	if target >= limit {
		target = limit - 1
	}
	evictCount := len(items) - target
	for i := 0; i < evictCount && i < len(items); i++ {
		delete(r.usage, items[i].key)
	}
}

// Health probes every provider and returns the snapshot used for degradation.
// It covers the deployment catalog always and the tenant catalog when the
// request carries a tenant, which is how /ops reports both.
func (r *Registry) Health(ctx context.Context) []HealthStatus {
	r.mu.Lock()
	entries := make([]Model, 0, len(r.models))
	for _, entry := range r.models {
		entries = append(entries, entry)
	}
	r.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	statuses := make([]HealthStatus, 0, len(entries))
	for _, entry := range entries {
		healthy, _ := r.probeHealth(ctx, entry)
		status := HealthStatus{Model: entry.Name, Provider: entry.Provider, Capability: capabilityOf(entry.Capabilities), Source: "deployment", Version: entry.Version, Healthy: healthy, CheckedAt: r.now()}
		r.mu.Lock()
		if cached, ok := r.health[entry.Name]; ok {
			status.Error = cached.err
		}
		r.mu.Unlock()
		statuses = append(statuses, status)
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok || r.db == nil {
		return statuses
	}
	var tenantEntries []models.ModelCatalogEntry
	if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).Order("model ASC").Find(&tenantEntries).Error; err != nil {
		return statuses
	}
	providerIDs := make([]string, 0, len(tenantEntries))
	seenProviders := make(map[string]struct{}, len(tenantEntries))
	for _, entry := range tenantEntries {
		if _, dup := seenProviders[entry.ProviderID]; !dup {
			seenProviders[entry.ProviderID] = struct{}{}
			providerIDs = append(providerIDs, entry.ProviderID)
		}
	}
	providerCache := make(map[string]*providerEntries, len(providerIDs))
	if len(providerIDs) > 0 {
		var providers []models.ModelProvider
		if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).
			Where("id IN ?", providerIDs).
			Find(&providers).Error; err != nil {
			return statuses
		}
		for _, provider := range providers {
			providerCache[provider.ID] = &providerEntries{row: provider}
		}
	}
	for _, entry := range tenantEntries {
		if group, ok := providerCache[entry.ProviderID]; ok {
			group.entries = append(group.entries, entry)
		}
	}
	for _, group := range providerCache {
		healthy, _, probeErr := r.probeProviderHealthDetail(ctx, group.row, group.entries)
		for _, entry := range group.entries {
			status := HealthStatus{Model: entry.Model, Provider: group.row.Name, Capability: entry.Capability, Source: "tenant", Version: entry.Version, Healthy: healthy && entry.Enabled && group.row.Enabled, CheckedAt: r.now()}
			if !entry.Enabled || !group.row.Enabled {
				status.Error = "disabled"
			} else if !healthy {
				status.Error = probeErr
			}
			statuses = append(statuses, status)
		}
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Model < statuses[j].Model })
	return statuses
}

// providerEntries keeps the probe input grouped per provider: one endpoint
// check covers every model it serves.
type providerEntries struct {
	row     models.ModelProvider
	entries []models.ModelCatalogEntry
}
