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
	if received.Documents[0].Text != "Architecture > Storage\nUses PostgreSQL and S3." {
		t.Fatalf("document[0].text = %q, want heading + newline + content", received.Documents[0].Text)
	}
	if received.Documents[1].Text != "Plain chunk without heading." {
		t.Fatalf("document[1].text = %q, want plain content", received.Documents[1].Text)
	}
}
