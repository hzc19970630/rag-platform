package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/rerank"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type staticRoutes map[string]modelregistry.ProviderRoute

func (s staticRoutes) ProviderForModel(_ context.Context, _ string, name string) (modelregistry.ProviderRoute, error) {
	if route, ok := s[name]; ok {
		return route, nil
	}
	return modelregistry.ProviderRoute{}, apperror.ErrNotFound
}

type stubChatter struct {
	name      string
	lastModel string
}

func (s *stubChatter) Name() string { return s.name }

func (s *stubChatter) Complete(_ context.Context, request model.ChatRequest) (model.ChatResponse, error) {
	s.lastModel = request.Model
	return model.ChatResponse{Text: "deployment", Model: s.name}, nil
}

func TestRoutingChatterKeepsDeploymentAliases(t *testing.T) {
	fallback := &stubChatter{name: "deploy-chat"}
	chatter := newRoutingChatter(fallback, staticRoutes{}, 0)
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")
	response, err := chatter.Complete(ctx, model.ChatRequest{Model: "chat-b", Query: "hello"})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if response.Text != "deployment" || fallback.lastModel != "chat-b" {
		t.Fatalf("expected the deployment adapter to serve the alias, got %+v model=%q", response, fallback.lastModel)
	}
}

func TestRoutingChatterDispatchesToTenantProvider(t *testing.T) {
	var gotModel, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotAuth = request.Header.Get("Authorization")
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		gotModel = payload.Model
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"model":"tenant-chat","choices":[{"message":{"role":"assistant","content":"tenant answer"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`)
	}))
	defer server.Close()

	fallback := &stubChatter{name: "deploy-chat"}
	routes := staticRoutes{"tenant-chat": {
		ProviderID: "provider-1", Kind: modelregistry.ProviderKindOpenAICompatible,
		BaseURL: server.URL, APIKey: "sk-test", Model: "tenant-chat",
		Capability: model.CapabilityChat, UpdatedAt: time.Now(),
	}}
	chatter := newRoutingChatter(fallback, routes, 0)
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")

	response, err := chatter.Complete(ctx, model.ChatRequest{Model: "tenant-chat", Query: "hello"})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if response.Text != "tenant answer" {
		t.Fatalf("expected the tenant provider answer, got %+v", response)
	}
	if gotModel != "tenant-chat" || gotAuth != "Bearer sk-test" {
		t.Fatalf("unexpected provider request: model=%q auth=%q", gotModel, gotAuth)
	}

	// A request without a tenant context cannot name a tenant provider; it must
	// stay on the deployment adapter instead of leaking a cross-tenant lookup.
	response, err = chatter.Complete(context.Background(), model.ChatRequest{Model: "tenant-chat", Query: "hello"})
	if err != nil || response.Text != "deployment" {
		t.Fatalf("expected deployment fallback without tenant, got %+v err=%v", response, err)
	}
}

func TestRoutingRerankerWrapsOfflineWhenRoutesPresentAndFallsBackSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"results":[{"index":1,"relevance_score":0.95},{"index":0,"relevance_score":0.1}]}`)
	}))
	defer server.Close()

	// Without routes, offline rerankers stay unwrapped.
	unwrapped := newRoutingReranker(retrieval.NoopReranker{}, nil, 0)
	if _, ok := unwrapped.(retrieval.ModelReranker); ok {
		t.Fatal("nil routes must leave offline reranker unwrapped")
	}

	routes := staticRoutes{"tenant-rerank": {
		ProviderID: "provider-2", Kind: modelregistry.ProviderKindOpenAICompatible,
		BaseURL: server.URL, Model: "tenant-rerank", Capability: model.CapabilityRerank, UpdatedAt: time.Now(),
	}}
	candidates := []retrieval.Candidate{{ChunkID: "a", Content: "first"}, {ChunkID: "b", Content: "second"}}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")

	// With routes present, NoopReranker AND LexicalReranker MUST be wrapped so
	// tenant KB bindings route to the tenant provider, and unknown models fall
	// back safely without panicking on a ModelReranker type assertion.
	for _, fallback := range []retrieval.Reranker{retrieval.NoopReranker{}, retrieval.LexicalReranker{}} {
		routed := newRoutingReranker(fallback, routes, 0)
		mr, ok := routed.(retrieval.ModelReranker)
		if !ok {
			t.Fatalf("expected %s reranker to be wrapped when routes != nil", fallback.Name())
		}
		if routed.Name() != fallback.Name() {
			t.Fatalf("wrapped reranker Name() = %q, want %q", routed.Name(), fallback.Name())
		}
		scored, err := mr.RerankWithModel(ctx, "tenant-rerank", "query", candidates)
		if err != nil {
			t.Fatalf("tenant rerank over %s fallback: %v", fallback.Name(), err)
		}
		if scored[0].ChunkID != "b" || scored[0].RerankScore == nil {
			t.Fatalf("expected tenant provider to rank b first over %s fallback, got %+v", fallback.Name(), scored)
		}
		// ErrNotFound fallback must NOT panic when fallback does not implement ModelReranker.
		fallbackOut, err := mr.RerankWithModel(ctx, "unregistered-model", "first", candidates)
		if err != nil {
			t.Fatalf("fallback on unknown model over %s: %v", fallback.Name(), err)
		}
		if len(fallbackOut) != 2 {
			t.Fatalf("expected 2 candidates from %s fallback, got %d", fallback.Name(), len(fallbackOut))
		}
	}

	remote, err := rerank.NewRemoteReranker(rerank.RemoteRerankerOptions{BaseURL: server.URL, Model: "deploy-rerank"})
	if err != nil {
		t.Fatalf("build deployment reranker: %v", err)
	}
	routed := newRoutingReranker(remote, routes, 0)
	scored, err := routed.(retrieval.ModelReranker).RerankWithModel(ctx, "tenant-rerank", "query", candidates)
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if scored[0].ChunkID != "b" || scored[0].RerankScore == nil {
		t.Fatalf("expected the provider to score candidate b first, got %+v", scored)
	}
}

func TestProbeProviderRouteUsesExplicitHealthURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer sk-test" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	err := probeProviderRoute(context.Background(), modelregistry.ProviderRoute{
		Kind: modelregistry.ProviderKindOpenAICompatible, BaseURL: server.URL,
		HealthURL: server.URL + "/health", APIKey: "sk-test",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	err = probeProviderRoute(context.Background(), modelregistry.ProviderRoute{
		Kind: modelregistry.ProviderKindOpenAICompatible, BaseURL: server.URL,
		HealthURL: server.URL + "/health", APIKey: "wrong",
	})
	if err == nil {
		t.Fatal("expected a credential rejection")
	}
}

type streamingStubChatter struct {
	name   string
	chunks []string
}

func (s *streamingStubChatter) Name() string { return s.name }

func (s *streamingStubChatter) Complete(_ context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	return model.ChatResponse{Text: strings.Join(s.chunks, ""), Model: s.name}, nil
}

func (s *streamingStubChatter) StreamComplete(_ context.Context, _ model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	for _, chunk := range s.chunks {
		if onDelta != nil {
			if err := onDelta(chunk); err != nil {
				return model.ChatResponse{}, err
			}
		}
	}
	return model.ChatResponse{Text: strings.Join(s.chunks, ""), Model: s.name, PromptTokens: 3, CompletionTokens: 4}, nil
}

func TestRoutingChatterStreamCompleteForwardsTenantAndFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		if !payload.Stream {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: {\"model\":\"tenant-stream\",\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n")
		_, _ = io.WriteString(writer, "data: {\"model\":\"tenant-stream\",\"choices\":[{\"delta\":{\"content\":\"tenant [1].\"}}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":5}}\n\n")
		_, _ = io.WriteString(writer, "data: [DONE]\n\n")
	}))
	defer server.Close()

	routes := staticRoutes{"tenant-stream": {
		ProviderID: "provider-stream", Kind: modelregistry.ProviderKindOpenAICompatible,
		BaseURL: server.URL, APIKey: "sk-stream", Model: "tenant-stream",
		Capability: model.CapabilityChat, UpdatedAt: time.Now(),
	}}

	// 1. Routed tenant provider streams incremental deltas.
	nonStreamingFallback := &stubChatter{name: "deploy-chat"}
	chatter := newRoutingChatter(nonStreamingFallback, routes, 10*time.Second)
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")

	var tenantDeltas []string
	resp, err := chatter.StreamComplete(ctx, model.ChatRequest{Model: "tenant-stream", Query: "hi"}, func(delta string) error {
		tenantDeltas = append(tenantDeltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("tenant StreamComplete: %v", err)
	}
	if resp.Text != "Hello tenant [1]." || resp.PromptTokens != 7 || resp.CompletionTokens != 5 {
		t.Fatalf("unexpected tenant stream response: %+v", resp)
	}
	if strings.Join(tenantDeltas, "") != "Hello tenant [1]." || len(tenantDeltas) != 2 {
		t.Fatalf("unexpected tenant deltas: %#v", tenantDeltas)
	}

	// 2. Non-streaming fallback degrades cleanly to Complete without calling onDelta.
	var fallbackDeltas []string
	resp, err = chatter.StreamComplete(ctx, model.ChatRequest{Model: "deploy-chat", Query: "hi"}, func(delta string) error {
		fallbackDeltas = append(fallbackDeltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("non-streaming fallback StreamComplete: %v", err)
	}
	if resp.Text != "deployment" || len(fallbackDeltas) != 0 {
		t.Fatalf("expected Complete fallback without deltas, got resp=%+v deltas=%#v", resp, fallbackDeltas)
	}

	// 3. Streaming deployment fallback forwards StreamComplete directly.
	streamingFallback := &streamingStubChatter{name: "deploy-stream", chunks: []string{"part-1 ", "part-2"}}
	streamingChatter := newRoutingChatter(streamingFallback, routes, 10*time.Second)
	var deployDeltas []string
	resp, err = streamingChatter.StreamComplete(ctx, model.ChatRequest{Model: "deploy-stream", Query: "hi"}, func(delta string) error {
		deployDeltas = append(deployDeltas, delta)
		return nil
	})
	if err != nil {
		t.Fatalf("streaming fallback StreamComplete: %v", err)
	}
	if resp.Text != "part-1 part-2" || len(deployDeltas) != 2 {
		t.Fatalf("expected streaming fallback deltas, got resp=%+v deltas=%#v", resp, deployDeltas)
	}
}

func TestRoutingAdaptersRespectConfiguredTimeouts(t *testing.T) {
	defaultChat := newRoutingChatter(&stubChatter{name: "deploy"}, staticRoutes{}, 0)
	if defaultChat.timeout != 60*time.Second {
		t.Fatalf("default chat timeout = %v, want 60s", defaultChat.timeout)
	}
	customChat := newRoutingChatter(&stubChatter{name: "deploy"}, staticRoutes{}, 15*time.Second)
	if customChat.timeout != 15*time.Second {
		t.Fatalf("custom chat timeout = %v, want 15s", customChat.timeout)
	}

	remoteRerank, err := rerank.NewRemoteReranker(rerank.RemoteRerankerOptions{BaseURL: "https://rerank.example/v1", Model: "deploy-rerank"})
	if err != nil {
		t.Fatalf("build reranker: %v", err)
	}
	defaultRerank := newRoutingReranker(remoteRerank, staticRoutes{}, -5*time.Second).(*routingReranker)
	if defaultRerank.timeout != 60*time.Second {
		t.Fatalf("default rerank timeout = %v, want 60s", defaultRerank.timeout)
	}
	customRerank := newRoutingReranker(remoteRerank, staticRoutes{}, 25*time.Second).(*routingReranker)
	if customRerank.timeout != 25*time.Second {
		t.Fatalf("custom rerank timeout = %v, want 25s", customRerank.timeout)
	}

	// Verify the configured short timeout is wired into the constructed HTTP client.
	slowServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-time.After(400 * time.Millisecond):
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"model":"slow-chat","choices":[{"message":{"role":"assistant","content":"late"}}]}`)
		case <-request.Context().Done():
		}
	}))
	defer slowServer.Close()

	routes := staticRoutes{"slow-chat": {
		ProviderID: "provider-slow", Kind: modelregistry.ProviderKindOpenAICompatible,
		BaseURL: slowServer.URL, Model: "slow-chat",
		Capability: model.CapabilityChat, UpdatedAt: time.Now(),
	}}
	shortChat := newRoutingChatter(&stubChatter{name: "deploy"}, routes, 50*time.Millisecond)
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")
	if _, err := shortChat.Complete(ctx, model.ChatRequest{Model: "slow-chat", Query: "hi"}); err == nil {
		t.Fatal("expected configured 50ms timeout to fail against 400ms server")
	}
}

func TestAdapterCacheEvictsOldestHalfByLRU(t *testing.T) {
	cache := newAdapterCache[string](4)
	for i := 1; i <= 4; i++ {
		cache.put(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}
	// Mark k1 and k2 as recently used; k3 and k4 become the oldest half.
	if v, ok := cache.get("k1"); !ok || v != "v1" {
		t.Fatalf("expected k1 hit, got %q ok=%v", v, ok)
	}
	if v, ok := cache.get("k2"); !ok || v != "v2" {
		t.Fatalf("expected k2 hit, got %q ok=%v", v, ok)
	}

	// Inserting k5 when full must evict only the oldest half (k3, k4), keeping hot tenants.
	cache.put("k5", "v5")
	if got := cache.len(); got != 3 {
		t.Fatalf("cache len after half eviction = %d, want 3", got)
	}
	for _, kept := range []string{"k1", "k2", "k5"} {
		if _, ok := cache.get(kept); !ok {
			t.Fatalf("expected hot/new key %s to remain cached", kept)
		}
	}
	for _, evicted := range []string{"k3", "k4"} {
		if _, ok := cache.get(evicted); ok {
			t.Fatalf("expected cold key %s to be evicted", evicted)
		}
	}
}

func TestAdapterCacheKeyDistinguishesEndpointCapabilitiesAndCredentials(t *testing.T) {
	ts := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	base := modelregistry.ProviderRoute{
		ProviderID: "p-1", Kind: modelregistry.ProviderKindOpenAICompatible,
		BaseURL: "https://a.example/v1", HealthURL: "https://a.example/health",
		APIKey: "sk-1", Model: "gpt-4o", SupportsTools: true, SupportsVision: false, UpdatedAt: ts,
	}
	baseKey := adapterCacheKey(base)
	variants := []struct {
		name   string
		mutate func(*modelregistry.ProviderRoute)
	}{
		{"BaseURL", func(r *modelregistry.ProviderRoute) { r.BaseURL = "https://b.example/v1" }},
		{"HealthURL", func(r *modelregistry.ProviderRoute) { r.HealthURL = "https://b.example/health" }},
		{"Kind", func(r *modelregistry.ProviderRoute) { r.Kind = modelregistry.ProviderKindOllama }},
		{"RerankProtocol", func(r *modelregistry.ProviderRoute) { r.RerankProtocol = rerank.ProtocolTEI }},
		{"SupportsTools", func(r *modelregistry.ProviderRoute) { r.SupportsTools = false }},
		{"SupportsVision", func(r *modelregistry.ProviderRoute) { r.SupportsVision = true }},
		{"APIKey", func(r *modelregistry.ProviderRoute) { r.APIKey = "sk-2" }},
	}
	for _, tc := range variants {
		other := base
		tc.mutate(&other)
		got := adapterCacheKey(other)
		if got == baseKey {
			t.Fatalf("adapterCacheKey did not change when %s changed: %q", tc.name, got)
		}
		if strings.Contains(got, other.APIKey) {
			t.Fatalf("adapterCacheKey must not embed raw API key material: %q", got)
		}
	}
}

type closeIdleSpy struct {
	closedIdle int
}

func (s *closeIdleSpy) CloseIdleConnections() { s.closedIdle++ }

type closeErrSpy struct {
	closed int
}

func (s *closeErrSpy) Close() error { s.closed++; return nil }

func TestAdapterCacheEvictionClosesIdleConnectionsAndOllamaHealthURLTrimsTrailingSlash(t *testing.T) {
	idleCache := newAdapterCache[*closeIdleSpy](2)
	s1 := &closeIdleSpy{}
	s2 := &closeIdleSpy{}
	s3 := &closeIdleSpy{}
	idleCache.put("k1", s1)
	idleCache.put("k2", s2)
	idleCache.put("k3", s3)
	if s1.closedIdle != 1 || s2.closedIdle != 0 || s3.closedIdle != 0 {
		t.Fatalf("expected evicted adapter s1 to close idle connections, got s1=%d s2=%d s3=%d", s1.closedIdle, s2.closedIdle, s3.closedIdle)
	}

	closeCache := newAdapterCache[*closeErrSpy](2)
	c1 := &closeErrSpy{}
	c2 := &closeErrSpy{}
	c3 := &closeErrSpy{}
	closeCache.put("k1", c1)
	closeCache.put("k2", c2)
	closeCache.put("k3", c3)
	if c1.closed != 1 || c2.closed != 0 || c3.closed != 0 {
		t.Fatalf("expected evicted adapter c1 to Close(), got c1=%d c2=%d c3=%d", c1.closed, c2.closed, c3.closed)
	}

	// Ollama route with trailing slash (/v1/) must probe /api/tags, not /v1/api/tags.
	var gotPath string
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer ollamaSrv.Close()

	rc := newRoutingChatter(&stubChatter{name: "deploy"}, staticRoutes{}, 5*time.Second)
	adapter, err := rc.adapter(modelregistry.ProviderRoute{
		ProviderID: "ollama-1",
		Kind:       modelregistry.ProviderKindOllama,
		BaseURL:    ollamaSrv.URL + "/v1/",
		Model:      "qwen2.5",
		Capability: model.CapabilityChat,
		UpdatedAt:  time.Now(),
	})
	if err != nil {
		t.Fatalf("build ollama adapter: %v", err)
	}
	if err := adapter.Probe(context.Background()); err != nil {
		t.Fatalf("ollama probe failed: %v", err)
	}
	if gotPath != "/api/tags" {
		t.Fatalf("ollama health probe path = %q, want /api/tags", gotPath)
	}

	// adapterCache.closeAll() closes every cached entry and empties the cache.
	allCache := newAdapterCache[*closeIdleSpy](4)
	a1, a2 := &closeIdleSpy{}, &closeIdleSpy{}
	allCache.put("a1", a1)
	allCache.put("a2", a2)
	allCache.closeAll()
	if allCache.len() != 0 || a1.closedIdle != 1 || a2.closedIdle != 1 {
		t.Fatalf("closeAll failed: len=%d a1=%d a2=%d", allCache.len(), a1.closedIdle, a2.closedIdle)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("routingChatter.Close: %v", err)
	}
}

func TestOCRVisionModelFourHopWiring(t *testing.T) {
	var seenModels []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		seenModels = append(seenModels, payload.Model)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"`+payload.Model+`","choices":[{"message":{"role":"assistant","content":"ocr text"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer server.Close()

	cfg := config.Config{
		Chat: config.ChatConfig{
			Source:         "remote",
			BaseURL:        server.URL,
			Model:          "deepseek-chat",
			OCRVisionModel: "gpt-4o-mini",
			MaxTokens:      256,
			TimeoutSec:     5,
		},
		Rerank:    config.RerankConfig{Source: "none"},
		Embedding: config.EmbeddingConfig{Source: "hash", Dimension: 64},
	}

	// Hop 1 & 2: NewChatter wires VisionModels into RemoteChatter, and
	// routingChatter.SupportsVisionModel forwards model name to fallback.
	chatter, err := NewChatter(cfg)
	if err != nil {
		t.Fatalf("NewChatter: %v", err)
	}
	routed := newRoutingChatter(chatter, staticRoutes{}, 5*time.Second)

	// Missing tenant context -> fallback check must still honor deployment OCRVisionModel.
	if !model.ChatterSupportsVisionFor(context.Background(), routed, "gpt-4o-mini") {
		t.Fatal("expected deployment OCR_VISION_MODEL to support vision without tenant context")
	}
	// With tenant context but model not in tenant routes (ErrNotFound) -> fallback check must still honor it.
	tenantCtx := tenantdb.WithTenant(context.Background(), "tenant-1")
	if !model.ChatterSupportsVisionFor(tenantCtx, routed, "gpt-4o-mini") {
		t.Fatal("expected deployment OCR_VISION_MODEL to support vision on ErrNotFound fallback")
	}
	// Non-vision primary chat model must stay false.
	if model.ChatterSupportsVisionFor(tenantCtx, routed, "deepseek-chat") {
		t.Fatal("expected non-vision primary chat model to report SupportsVision=false")
	}

	// Vision request targeting OCR_VISION_MODEL succeeds through Complete.
	visionReq := model.ChatRequest{
		Model: "gpt-4o-mini",
		Query: "extract text",
		Images: []model.ImagePart{{
			MimeType: "image/png",
			Content:  []byte{0x89, 0x50, 0x4e, 0x47},
		}},
	}
	resp, err := routed.Complete(tenantCtx, visionReq)
	if err != nil {
		t.Fatalf("Complete with OCR_VISION_MODEL image request: %v", err)
	}
	if resp.Text != "ocr text" {
		t.Fatalf("unexpected OCR response: %+v", resp)
	}

	// Same image request targeting non-vision model must be rejected before hitting upstream.
	nonVisionReq := visionReq
	nonVisionReq.Model = "deepseek-chat"
	if _, err := routed.Complete(tenantCtx, nonVisionReq); err == nil {
		t.Fatal("expected image request for non-vision chat model to be rejected")
	}
	if len(seenModels) != 1 || seenModels[0] != "gpt-4o-mini" {
		t.Fatalf("expected only gpt-4o-mini upstream call, got %#v", seenModels)
	}

	// Hop 3 & 4: newModelRegistry registers/marks OCR_VISION_MODEL with SupportsVision=true
	// and catalog exposes SupportsVision accurately.
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "models.db")+"?_pragma=busy_timeout(5000)"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.ModelProvider{}, &models.ModelCatalogEntry{}); err != nil {
		t.Fatalf("migrate model catalog tables: %v", err)
	}
	reg, err := newModelRegistry(db, cfg, "deepseek-chat", "none", "hash-v1", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	catalog, err := reg.ListCatalog(tenantCtx, "tenant-1")
	if err != nil {
		t.Fatalf("ListCatalog: %v", err)
	}
	foundVision := false
	foundPrimary := false
	for _, item := range catalog {
		if item.Capability != model.CapabilityChat {
			continue
		}
		if item.Model == "gpt-4o-mini" {
			foundVision = true
			if !item.SupportsVision {
				t.Fatalf("expected catalog entry for OCR_VISION_MODEL to have SupportsVision=true, got %+v", item)
			}
		}
		if item.Model == "deepseek-chat" {
			foundPrimary = true
			if item.SupportsVision {
				t.Fatalf("expected primary non-vision model to have SupportsVision=false, got %+v", item)
			}
		}
	}
	if !foundVision || !foundPrimary {
		t.Fatalf("expected both gpt-4o-mini and deepseek-chat in chat catalog, got %+v", catalog)
	}

	// When OCRVisionModel equals primary Chat.Model, empty-model fallback also supports vision,
	// while unrelated text-only aliases stay SupportsVision=false (no global SupportsVision=true leak).
	sameCfg := cfg
	sameCfg.Chat.OCRVisionModel = sameCfg.Chat.Model
	sameChatter, err := NewChatter(sameCfg)
	if err != nil {
		t.Fatalf("NewChatter same model: %v", err)
	}
	sameRouted := newRoutingChatter(sameChatter, staticRoutes{}, 5*time.Second)
	if !model.ChatterSupportsVisionFor(tenantCtx, sameRouted, "") {
		t.Fatal("expected empty model fallback to support vision when OCRVisionModel == Chat.Model")
	}
	if model.ChatterSupportsVisionFor(tenantCtx, sameRouted, "text-only-alias") {
		t.Fatal("unrelated text-only alias must stay SupportsVision=false when OCRVisionModel == Chat.Model")
	}

	// L2: defaultProviderHealthURL for rerank strips /rerank and DashScope paths before appending /health.
	if got := defaultProviderHealthURL(modelregistry.ProviderRoute{
		Kind: modelregistry.ProviderKindOpenAICompatible, Capability: model.CapabilityRerank,
		BaseURL: "https://api.jina.ai/v1/rerank/",
	}); got != "https://api.jina.ai/v1/health" {
		t.Fatalf("rerank health URL = %q, want https://api.jina.ai/v1/health", got)
	}
	if got := defaultProviderHealthURL(modelregistry.ProviderRoute{
		Kind: modelregistry.ProviderKindOpenAICompatible, Capability: model.CapabilityRerank,
		BaseURL: "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank",
	}); got != "https://dashscope.aliyuncs.com/api/v1/health" {
		t.Fatalf("dashscope rerank health URL = %q, want https://dashscope.aliyuncs.com/api/v1/health", got)
	}
}

func TestNewRerankerWiresProtocolFromConfigAndEnv(t *testing.T) {
	var seenKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["texts"]; ok {
			seenKeys = append(seenKeys, "texts")
		} else {
			seenKeys = append(seenKeys, "documents")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"index":0,"score":0.88}]`)
	}))
	defer server.Close()

	// 1. Explicit cfg.Rerank.Protocol="tei".
	rr, err := NewReranker(config.Config{
		Rerank: config.RerankConfig{
			Source:     "remote",
			BaseURL:    server.URL + "/rerank",
			Model:      "bge-reranker",
			Protocol:   "tei",
			TimeoutSec: 5,
		},
	})
	if err != nil {
		t.Fatalf("NewReranker with explicit protocol: %v", err)
	}
	if _, err := rr.Rerank(context.Background(), "query", []retrieval.Candidate{{ChunkID: "c1", Content: "doc"}}); err != nil {
		t.Fatalf("rerank tei config: %v", err)
	}

	// 2. Empty cfg.Rerank.Protocol falls back to RERANK_PROTOCOL env var.
	t.Setenv("RERANK_PROTOCOL", "tei")
	rrEnv, err := NewReranker(config.Config{
		Rerank: config.RerankConfig{
			Source:     "remote",
			BaseURL:    server.URL + "/rerank",
			Model:      "bge-reranker",
			TimeoutSec: 5,
		},
	})
	if err != nil {
		t.Fatalf("NewReranker with env protocol: %v", err)
	}
	if _, err := rrEnv.Rerank(context.Background(), "query", []retrieval.Candidate{{ChunkID: "c1", Content: "doc"}}); err != nil {
		t.Fatalf("rerank tei env: %v", err)
	}
	if len(seenKeys) != 2 || seenKeys[0] != "texts" || seenKeys[1] != "texts" {
		t.Fatalf("expected TEI texts payload in both calls, got %#v", seenKeys)
	}
}

func TestRoutingRerankerPassesRerankProtocolAndHandlesReranksHealthURL(t *testing.T) {
	var seenKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["texts"]; ok {
			seenKeys = append(seenKeys, "texts")
		} else if _, ok := body["input"]; ok {
			seenKeys = append(seenKeys, "input")
		} else {
			seenKeys = append(seenKeys, "documents")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"index":0,"score":0.91}]`)
	}))
	defer server.Close()

	routes := staticRoutes{
		"tenant-tei-rerank": {
			ProviderID:     "p-tei",
			Kind:           modelregistry.ProviderKindOpenAICompatible,
			BaseURL:        server.URL + "/rerank",
			Model:          "tenant-tei-rerank",
			Capability:     model.CapabilityRerank,
			RerankProtocol: rerank.ProtocolTEI,
			UpdatedAt:      time.Now(),
		},
	}
	routed := newRoutingReranker(retrieval.NoopReranker{}, routes, 5*time.Second)
	ctx := tenantdb.WithTenant(context.Background(), "tenant-1")
	scored, err := routed.(retrieval.ModelReranker).RerankWithModel(ctx, "tenant-tei-rerank", "q", []retrieval.Candidate{
		{ChunkID: "c1", Content: "doc"},
	})
	if err != nil {
		t.Fatalf("RerankWithModel TEI protocol: %v", err)
	}
	if len(scored) != 1 || scored[0].RerankScore == nil || *scored[0].RerankScore != 0.91 {
		t.Fatalf("unexpected scored: %+v", scored)
	}
	if len(seenKeys) != 1 || seenKeys[0] != "texts" {
		t.Fatalf("routingReranker did not pass RerankProtocol=tei to RemoteReranker, payloads=%v", seenKeys)
	}
	if got := defaultProviderHealthURL(modelregistry.ProviderRoute{
		Kind: modelregistry.ProviderKindOpenAICompatible, Capability: model.CapabilityRerank,
		BaseURL: "https://dashscope.aliyuncs.com/compatible-api/v1/reranks",
	}); got != "https://dashscope.aliyuncs.com/compatible-api/v1/health" {
		t.Fatalf("reranks health URL = %q", got)
	}
}

type zeroUsageEmbedder struct{}

func (zeroUsageEmbedder) Dimension() int { return 3 }
func (zeroUsageEmbedder) Name() string   { return "remote-embed" }
func (zeroUsageEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}
func (zeroUsageEmbedder) EmbedWithUsage(ctx context.Context, texts []string) ([][]float32, int, error) {
	vecs, err := (zeroUsageEmbedder{}).Embed(ctx, texts)
	return vecs, 0, err
}

type spyEmbedBudgetGovernance struct {
	recorded []modelregistry.UsageRecordInput
	released []string
}

func (s *spyEmbedBudgetGovernance) CheckBudget(_ context.Context, _, _, _, reqID, _ string) (modelregistry.BudgetCheckResult, error) {
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: reqID}, nil
}
func (s *spyEmbedBudgetGovernance) RecordUsage(_ context.Context, in modelregistry.UsageRecordInput) error {
	s.recorded = append(s.recorded, in)
	return nil
}
func (s *spyEmbedBudgetGovernance) ReleaseBudgetReservation(_ context.Context, _, _, reqID string) {
	s.released = append(s.released, reqID)
}

func TestMeteredEmbedderFallsBackToTokenEstimateWhenProviderReturnsZeroUsage(t *testing.T) {
	gov := &spyEmbedBudgetGovernance{}
	metered := &meteredEmbedder{
		inner:      zeroUsageEmbedder{},
		governance: gov,
		tenantID:   "tenant-1",
		kbID:       "kb-1",
		modelName:  "remote-embed",
	}
	vecs, err := metered.Embed(context.Background(), []string{"Enterprise RAG architecture overview", "Budget governance policy"})
	if err != nil || len(vecs) != 2 {
		t.Fatalf("Embed = (%d vecs, %v)", len(vecs), err)
	}
	if len(gov.recorded) != 1 || gov.recorded[0].PromptTokens <= 0 {
		t.Fatalf("expected positive fallback token estimate when provider reports 0 usage, got %+v", gov.recorded)
	}
}
