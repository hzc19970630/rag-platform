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

	t.Run("opens circuit breaker on persistent failures and timeouts", func(t *testing.T) {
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
			BaseURL: server.URL, Model: "rerank-v1", Timeout: time.Second, Guard: guard,
		})
		if err != nil {
			t.Fatalf("NewRemoteReranker: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := reranker.Rerank(ctx, "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first call err = %v, want DeadlineExceeded", err)
		}
		if _, err := reranker.Rerank(context.Background(), "q", []ports.Candidate{{ChunkID: "c1", Content: "text"}}); !errors.Is(err, resilience.ErrCircuitOpen) {
			t.Fatalf("second call err = %v, want ErrCircuitOpen", err)
		}
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("provider calls = %d, want 1 while circuit is open", calls)
		}
	})
}
