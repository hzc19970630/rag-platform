package rerank

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
)

func TestRemoteRerankerUsesTheResolvedModel(t *testing.T) {
	var received rerankRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rerank" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{"index": 0, "relevance_score": 0.9}},
		})
	}))
	defer server.Close()

	reranker, err := NewRemoteReranker(RemoteRerankerOptions{
		BaseURL: server.URL, Model: "deployment-rerank", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("build reranker: %v", err)
	}
	if reranker.Name() != "deployment-rerank" {
		t.Fatalf("Name must be the configured model so the catalog can register it, got %q", reranker.Name())
	}
	scored, err := reranker.RerankWithModel(context.Background(), "kb-rerank", "question", []ports.Candidate{{ChunkID: "chunk-1", Content: "text"}})
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if received.Model != "kb-rerank" {
		t.Fatalf("the provider must receive the resolved model, got %q", received.Model)
	}
	if len(scored) != 1 || scored[0].RerankScore == nil || *scored[0].RerankScore != 0.9 {
		t.Fatalf("unexpected scored candidates: %+v", scored)
	}
}

func TestRemoteRerankerProbeDistinguishesReachability(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer healthy.Close()
	reranker, err := NewRemoteReranker(RemoteRerankerOptions{BaseURL: healthy.URL, Model: "m"})
	if err != nil {
		t.Fatalf("build reranker: %v", err)
	}
	// A provider that answers 404 is reachable; probes assert liveness, not the
	// existence of a vendor-specific health route.
	if err := reranker.Probe(context.Background()); err != nil {
		t.Fatalf("a reachable provider must probe healthy: %v", err)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	failing, err := NewRemoteReranker(RemoteRerankerOptions{BaseURL: unhealthy.URL, Model: "m"})
	if err != nil {
		t.Fatalf("build reranker: %v", err)
	}
	if err := failing.Probe(context.Background()); err == nil {
		t.Fatalf("a 5xx provider must probe unhealthy")
	}
}

func TestRemoteRerankerRetriesTransientErrorsAndTripsCircuitBreaker(t *testing.T) {
	t.Run("retries transient 5xx and succeeds", func(t *testing.T) {
		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if atomic.AddInt32(&calls, 1) < 3 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"index": 0, "relevance_score": 0.85}},
			})
		}))
		defer server.Close()

		guard := resilience.New(resilience.Config{MaxAttempts: 3, BaseBackoff: time.Millisecond})
		reranker, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL, Model: "rerank-v1", Timeout: time.Second, Guard: guard,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker: %v", err)
		}
		scored, err := reranker.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}})
		if err != nil {
			t.Fatalf("rerank after retry: %v", err)
		}
		if calls != 3 || len(scored) != 1 || scored[0].RerankScore == nil || *scored[0].RerankScore != 0.85 {
			t.Fatalf("unexpected result: calls=%d scored=%+v", calls, scored)
		}
	})

	t.Run("opens circuit breaker on persistent failures and provider timeouts", func(t *testing.T) {
		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
				http.Error(w, "slow failure", http.StatusBadGateway)
			}
		}))
		defer server.Close()

		guard := resilience.New(resilience.Config{FailureThreshold: 1, Cooldown: time.Minute, MaxAttempts: 1})
		reranker, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL, Model: "rerank-v1", Timeout: 25 * time.Millisecond, Guard: guard,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker: %v", err)
		}
		// A caller-supplied short deadline must return DeadlineExceeded without
		// poisoning the shared process-wide circuit breaker.
		shortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if _, err := reranker.Rerank(shortCtx, "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller deadline err = %v, want DeadlineExceeded", err)
		}
		// A provider timeout (exceeding reranker's own Timeout while caller ctx
		// is still alive) trips the circuit breaker.
		if _, err := reranker.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}}); err == nil {
			t.Fatal("expected provider timeout error")
		}
		if _, err := reranker.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}}); !errors.Is(err, resilience.ErrCircuitOpen) {
			t.Fatalf("post-failure call err = %v, want ErrCircuitOpen", err)
		}
		if atomic.LoadInt32(&calls) != 2 {
			t.Fatalf("provider calls = %d, want 2 while circuit is open", calls)
		}
	})
}

func TestRemoteRerankerDoesNotMutateCallerChannelsAndRejectsOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{"index": 0, "relevance_score": 0.91}},
		})
	}))
	defer server.Close()

	reranker, err := NewRemoteReranker(RemoteRerankerOptions{
		BaseURL: server.URL, Model: "rerank-v1", Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteReranker: %v", err)
	}
	backing := make([]string, 1, 4)
	backing[0] = ports.ChannelVector
	backing = backing[:1]
	// Put a sentinel in the spare capacity slot [1] to detect backing-array mutation.
	backing[:2][1] = "sentinel"
	input := []ports.Candidate{{ChunkID: "c1", Content: "text", Channels: backing}}
	scored, err := reranker.Rerank(context.Background(), "q", input)
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	if len(scored[0].Channels) != 2 || scored[0].Channels[1] != ports.ChannelReranked {
		t.Fatalf("unexpected scored channels: %v", scored[0].Channels)
	}
	if backing[:2][1] != "sentinel" {
		t.Fatalf("Rerank mutated caller Channels backing array: got %q", backing[:2][1])
	}

	// Response exceeding 1 MiB must return explicit size-limit error.
	hugeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, (1<<20)+64)
		for i := range buf {
			buf[i] = 'a'
		}
		_, _ = w.Write(buf)
	}))
	defer hugeSrv.Close()
	hugeReranker, _ := NewRemoteReranker(RemoteRerankerOptions{
		BaseURL: hugeSrv.URL, Model: "rerank-v1", Timeout: time.Second,
		Guard: resilience.New(resilience.Config{MaxAttempts: 1}),
	})
	if _, err := hugeReranker.Rerank(context.Background(), "q", input); err == nil || !errors.Is(err, err) || err.Error() == "" {
		t.Fatalf("expected oversized response error, got %v", err)
	} else if !containsStr(err.Error(), "exceeded") {
		t.Fatalf("expected size-limit error, got %v", err)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRemoteRerankerIncludesHeadingPathAndDisablesReturnDocuments(t *testing.T) {
	var rawBody map[string]any
	var received rerankRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf []byte
		buf, _ = json.Marshal(nil)
		_ = buf
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&rawBody); err != nil {
			t.Errorf("decode raw request: %v", err)
			return
		}
		reencoded, _ := json.Marshal(rawBody)
		_ = json.Unmarshal(reencoded, &received)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"index": 0, "relevance_score": 0.92},
				{"index": 1, "relevance_score": 0.40},
			},
		})
	}))
	defer server.Close()

	reranker, err := NewRemoteReranker(RemoteRerankerOptions{
		BaseURL: server.URL, Model: "bge-reranker", Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteReranker: %v", err)
	}
	_, err = reranker.Rerank(context.Background(), "storage architecture", []ports.Candidate{
		{ChunkID: "c1", HeadingPath: "Architecture > Storage", Content: "Uses PostgreSQL and S3."},
		{ChunkID: "c2", Content: "Plain chunk without heading."},
	})
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	retDocs, present := rawBody["return_documents"]
	if !present || retDocs != false {
		t.Fatalf("expected explicit return_documents=false in JSON payload, got %#v", rawBody)
	}
	if len(received.Documents) != 2 {
		t.Fatalf("documents count = %d, want 2", len(received.Documents))
	}
	if received.Documents[0] != "Architecture > Storage\nUses PostgreSQL and S3." {
		t.Fatalf("document[0] = %q, want heading + newline + content", received.Documents[0])
	}
	if received.Documents[1] != "Plain chunk without heading." {
		t.Fatalf("document[1] = %q, want plain content", received.Documents[1])
	}
}

func TestRemoteRerankerMultiProtocolEndpointsEncodersDecodersAndAutoLatch(t *testing.T) {
	t.Run("endpoint and health URL resolution avoids double /rerank and resolves DashScope", func(t *testing.T) {
		if got := resolveRerankEndpoint("https://api.jina.ai/v1/rerank", ProtocolStandard); got != "https://api.jina.ai/v1/rerank" {
			t.Fatalf("already-suffixed /rerank was double-appended: %q", got)
		}
		if got := resolveRerankEndpoint("https://api.vllm.local/v1/", ProtocolStandard); got != "https://api.vllm.local/v1/rerank" {
			t.Fatalf("base URL missing /rerank: %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/api/v1", ProtocolDashScope); got != "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("dashscope endpoint = %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank", ProtocolDashScope); got != "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("full dashscope URL was double-appended: %q", got)
		}
		if got := resolveRerankHealthURL("https://api.jina.ai/v1/rerank", ""); got != "https://api.jina.ai/v1/health" {
			t.Fatalf("safe health URL for /rerank = %q", got)
		}
		if got := resolveRerankHealthURL("https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank", ""); got != "https://dashscope.aliyuncs.com/api/v1/health" {
			t.Fatalf("safe health URL for dashscope = %q", got)
		}
	})

	t.Run("cohere_v2 omits return_documents and extracts meta tokens", func(t *testing.T) {
		var gotPath string
		var rawBody map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&rawBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"index": 0, "relevance_score": 0.0},
					{"index": 1, "relevance_score": 0.75},
				},
				"meta": map[string]any{"tokens": map[string]any{"input_tokens": 55, "output_tokens": 0}},
			})
		}))
		defer server.Close()

		// Auto-detected via /v2/rerank suffix without double-appending /rerank.
		rr, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL + "/v2/rerank", Model: "rerank-v3.5", Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker: %v", err)
		}
		scored, tokens, err := rr.RerankWithUsage(context.Background(), "", "query", []ports.Candidate{
			{ChunkID: "c1", Content: "first"},
			{ChunkID: "c2", Content: "second"},
		})
		if err != nil {
			t.Fatalf("RerankWithUsage cohere_v2: %v", err)
		}
		if gotPath != "/v2/rerank" {
			t.Fatalf("path = %q, want /v2/rerank", gotPath)
		}
		if _, present := rawBody["return_documents"]; present {
			t.Fatalf("cohere_v2 must omit return_documents, got %#v", rawBody)
		}
		if tokens != 55 {
			t.Fatalf("tokens = %d, want 55", tokens)
		}
		if len(scored) != 2 || scored[0].ChunkID != "c2" || scored[1].RerankScore == nil || *scored[1].RerankScore != 0.0 {
			t.Fatalf("0.0 score must be preserved: %+v", scored)
		}
	})

	t.Run("dashscope encodes input/parameters and decodes output.results + usage", func(t *testing.T) {
		var gotPath string
		var rawBody map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&rawBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output": map[string]any{
					"results": []map[string]any{
						{"index": 1, "relevance_score": 0.93},
						{"index": 0, "relevance_score": 0.12},
					},
				},
				"usage": map[string]any{"total_tokens": 118},
			})
		}))
		defer server.Close()

		rr, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL + "/api/v1", Model: "gte-rerank", Protocol: ProtocolDashScope, Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker dashscope: %v", err)
		}
		scored, tokens, err := rr.RerankWithUsage(context.Background(), "", "query", []ports.Candidate{
			{ChunkID: "c1", Content: "first"},
			{ChunkID: "c2", Content: "second"},
		})
		if err != nil {
			t.Fatalf("dashscope rerank: %v", err)
		}
		if gotPath != "/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("dashscope path = %q", gotPath)
		}
		if _, hasInput := rawBody["input"]; !hasInput {
			t.Fatalf("dashscope payload missing input: %#v", rawBody)
		}
		if _, hasParams := rawBody["parameters"]; !hasParams {
			t.Fatalf("dashscope payload missing parameters: %#v", rawBody)
		}
		if tokens != 118 || scored[0].ChunkID != "c2" || *scored[0].RerankScore != 0.93 {
			t.Fatalf("unexpected dashscope result: tokens=%d scored=%+v", tokens, scored)
		}
	})

	t.Run("auto 422 missing texts retries TEI format and latches for subsequent calls", func(t *testing.T) {
		var requests int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasTexts := body["texts"]; !hasTexts {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`Failed to deserialize the JSON body: missing field 'texts'`))
				return
			}
			if body["truncate"] != true {
				t.Errorf("TEI payload must set truncate=true, got %#v", body)
			}
			// Top-level JSON array response with `score` field (including 0.0).
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"index": 0, "score": 0.0},
				{"index": 1, "score": 0.88},
			})
		}))
		defer server.Close()

		guard := resilience.New(resilience.Config{FailureThreshold: 1, Cooldown: time.Minute, MaxAttempts: 1})
		rr, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL, Model: "bge-reranker-v2-m3", Protocol: ProtocolAuto, Timeout: time.Second, Guard: guard,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker auto TEI: %v", err)
		}
		cands := []ports.Candidate{{ChunkID: "c1", Content: "a"}, {ChunkID: "c2", Content: "b"}}
		scored1, err := rr.Rerank(context.Background(), "q", cands)
		if err != nil {
			t.Fatalf("first auto TEI call failed: %v", err)
		}
		if atomic.LoadInt32(&requests) != 2 || scored1[0].ChunkID != "c2" || *scored1[1].RerankScore != 0.0 {
			t.Fatalf("first TEI auto-detect unexpected: reqs=%d scored=%+v", requests, scored1)
		}
		// Second call MUST use latched TEI directly (only 1 additional HTTP request, total 3).
		scored2, err := rr.Rerank(context.Background(), "q", cands)
		if err != nil {
			t.Fatalf("second latched TEI call failed: %v", err)
		}
		if atomic.LoadInt32(&requests) != 3 || scored2[0].ChunkID != "c2" {
			t.Fatalf("latched TEI call should take 1 request (total 3), got reqs=%d", requests)
		}
	})

	t.Run("universal decoder supports data envelope with score field and rejects invalid protocol", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":  []map[string]any{{"index": 0, "score": 0.64}},
				"usage": map[string]any{"prompt_tokens": 33},
			})
		}))
		defer server.Close()

		rr, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: server.URL, Model: "proxy-rerank", Protocol: ProtocolCohereV1, Timeout: time.Second,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker cohere_v1: %v", err)
		}
		scored, tokens, err := rr.RerankWithUsage(context.Background(), "", "q", []ports.Candidate{{ChunkID: "c1", Content: "a"}})
		if err != nil || tokens != 33 || len(scored) != 1 || *scored[0].RerankScore != 0.64 {
			t.Fatalf("data envelope decode = (%+v, %d, %v)", scored, tokens, err)
		}
		if _, err := NewRemoteReranker(RemoteRerankerOptions{BaseURL: server.URL, Model: "m", Protocol: "bogus"}); err == nil {
			t.Fatal("expected error for unsupported protocol")
		}
	})

	t.Run("C3 does not latch TEI on generic 422 mentioning texts or failed TEI retry", func(t *testing.T) {
		// 1. Non-missing-field 422 mentioning "texts" (e.g. validation error) must NOT retry or latch TEI.
		var calls1 int32
		srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls1, 1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"input texts exceed token limit"}`))
		}))
		defer srv1.Close()
		rr1, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: srv1.URL, Model: "m1", Protocol: ProtocolAuto, Timeout: time.Second,
			Guard: resilience.New(resilience.Config{FailureThreshold: 10, Cooldown: time.Minute, MaxAttempts: 1}),
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker srv1: %v", err)
		}
		if _, err := rr1.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "a"}}); err == nil {
			t.Fatal("expected 422 error")
		}
		if atomic.LoadInt32(&calls1) != 1 || rr1.activeProtocol() != ProtocolStandard {
			t.Fatalf("generic 422 must not retry or latch TEI: calls=%d proto=%q", calls1, rr1.activeProtocol())
		}

		// 2. Missing-field 422 whose TEI retry ALSO fails (or returns invalid JSON) must NOT permanently latch TEI.
		var calls2 int32
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := atomic.AddInt32(&calls2, 1)
			if n == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`missing field 'texts'`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`server error`))
		}))
		defer srv2.Close()
		rr2, err := NewRemoteReranker(RemoteRerankerOptions{
			BaseURL: srv2.URL, Model: "m2", Protocol: ProtocolAuto, Timeout: time.Second,
			Guard: resilience.New(resilience.Config{FailureThreshold: 10, Cooldown: time.Minute, MaxAttempts: 1}),
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker srv2: %v", err)
		}
		if _, err := rr2.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "a"}}); err == nil {
			t.Fatal("expected failed TEI retry error")
		}
		if atomic.LoadInt32(&calls2) != 2 || rr2.activeProtocol() != ProtocolStandard {
			t.Fatalf("failed TEI retry must not permanently latch TEI: calls=%d proto=%q", calls2, rr2.activeProtocol())
		}
	})

	t.Run("H3 DashScope compatible-api auto-detects standard and endpoint handles partial and compatible-mode paths", func(t *testing.T) {
		if got := detectRerankProtocol("https://dashscope.aliyuncs.com/compatible-api/v1/rerank", ProtocolAuto); got != ProtocolStandard {
			t.Fatalf("compatible-api path must detect standard, got %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank", ProtocolDashScope); got != "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("partial /services/rerank/text-rerank endpoint = %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/compatible-mode/v1", ProtocolDashScope); got != "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("compatible-mode dashscope endpoint = %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank", ProtocolDashScope); got != "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank" {
			t.Fatalf("complete dashscope endpoint = %q", got)
		}
		// Plural /reranks suffix (DashScope compatible-api/v1/reranks) must NOT append /rerank.
		if got := detectRerankProtocol("https://dashscope.aliyuncs.com/compatible-api/v1/reranks", ProtocolAuto); got != ProtocolStandard {
			t.Fatalf("compatible-api /reranks must detect standard, got %q", got)
		}
		if got := resolveRerankEndpoint("https://dashscope.aliyuncs.com/compatible-api/v1/reranks", ProtocolStandard); got != "https://dashscope.aliyuncs.com/compatible-api/v1/reranks" {
			t.Fatalf("/reranks endpoint was mangled: %q", got)
		}
		if got := resolveRerankHealthURL("https://dashscope.aliyuncs.com/compatible-api/v1/reranks", ""); got != "https://dashscope.aliyuncs.com/compatible-api/v1/health" {
			t.Fatalf("safe health URL for /reranks = %q", got)
		}
	})
}
