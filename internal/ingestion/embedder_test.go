package ingestion

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newTestRemoteEmbedder(t *testing.T, handler func(writer http.ResponseWriter, request *http.Request, attempt int)) (*RemoteEmbedder, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		handler(writer, request, int(attempts.Add(1)))
	}))
	t.Cleanup(server.Close)
	embedder, err := NewRemoteEmbedder(RemoteEmbedderOptions{
		BaseURL: server.URL, Model: "test-model", Dimension: 2, BatchSize: 8, Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteEmbedder: %v", err)
	}
	previous := embedRetryBaseDelay
	embedRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { embedRetryBaseDelay = previous })
	return embedder, &attempts
}

func writeEmbeddingResponse(t *testing.T, writer http.ResponseWriter) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(map[string]any{
		"data": []map[string]any{{"index": 0, "embedding": []float32{0.25, 0.75}}},
	}); err != nil {
		t.Errorf("encode embedding response: %v", err)
	}
}

func TestRemoteEmbedderBatchesByTokenBudget(t *testing.T) {
	var batchSizes []int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		batchSizes = append(batchSizes, len(payload.Input))
		data := make([]map[string]any, 0, len(payload.Input))
		for index := range payload.Input {
			data = append(data, map[string]any{"index": index, "embedding": []float32{0.25, 0.75}})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	embedder, err := NewRemoteEmbedder(RemoteEmbedderOptions{
		BaseURL: server.URL, Model: "test-model", Dimension: 2, BatchSize: 8,
		BatchMaxTokens: 4, CharsPerToken: 2, Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteEmbedder: %v", err)
	}
	if _, err := embedder.Embed(context.Background(), []string{"aaaa", "bbbb", "cccc", "dddd"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(batchSizes) != 2 || batchSizes[0] != 2 || batchSizes[1] != 2 {
		t.Fatalf("batch sizes = %v, want two batches of 2", batchSizes)
	}
}

func TestRemoteEmbedderHonorsRetryAfter(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			writer.Header().Set("Retry-After", "1")
			writer.WriteHeader(http.StatusTooManyRequests)
			return
		}
		writeEmbeddingResponse(t, writer)
	}))
	defer server.Close()
	embedder, err := NewRemoteEmbedder(RemoteEmbedderOptions{
		BaseURL: server.URL, Model: "test-model", Dimension: 2, BatchSize: 8, Timeout: 2 * time.Second,
		RetryAfterMax: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRemoteEmbedder: %v", err)
	}
	started := time.Now()
	if _, err := embedder.Embed(context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
		t.Fatalf("Retry-After not honored, elapsed=%s", elapsed)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestRemoteEmbedderRetriesTransientProviderFailures(t *testing.T) {
	embedder, attempts := newTestRemoteEmbedder(t, func(writer http.ResponseWriter, _ *http.Request, attempt int) {
		if attempt < 3 {
			http.Error(writer, "temporary", http.StatusInternalServerError)
			return
		}
		writeEmbeddingResponse(t, writer)
	})
	vectors, err := embedder.Embed(context.Background(), []string{"hello"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(vectors) != 1 || len(vectors[0]) != 2 || vectors[0][0] != 0.25 {
		t.Fatalf("vectors = %#v", vectors)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("provider attempts = %d, want 3", got)
	}
}

func TestRemoteEmbedderDoesNotRetryClientErrors(t *testing.T) {
	embedder, attempts := newTestRemoteEmbedder(t, func(writer http.ResponseWriter, _ *http.Request, _ int) {
		http.Error(writer, "bad request", http.StatusBadRequest)
	})
	if _, err := embedder.Embed(context.Background(), []string{"hello"}); err == nil {
		t.Fatal("expected a provider error")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("provider attempts = %d, want 1", got)
	}
}

func TestRemoteEmbedderStopsOnCanceledContext(t *testing.T) {
	embedder, attempts := newTestRemoteEmbedder(t, func(writer http.ResponseWriter, _ *http.Request, _ int) {
		writeEmbeddingResponse(t, writer)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := embedder.Embed(ctx, []string{"hello"}); err == nil {
		t.Fatal("expected the canceled context error")
	}
	if got := attempts.Load(); got != 0 {
		t.Fatalf("provider attempts = %d, want 0", got)
	}
}

func TestRemoteEmbedderEmbedWithUsageDecodesProviderUsageAndFallsBackToEstimate(t *testing.T) {
	t.Run("decodes provider usage prompt_tokens across batches", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var payload struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(request.Body).Decode(&payload)
			data := make([]map[string]any, 0, len(payload.Input))
			for idx := range payload.Input {
				data = append(data, map[string]any{"index": idx, "embedding": []float32{0.5, 0.5}})
			}
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"data":  data,
				"usage": map[string]any{"prompt_tokens": 42, "total_tokens": 42},
			})
		}))
		defer server.Close()
		embedder, err := NewRemoteEmbedder(RemoteEmbedderOptions{
			BaseURL: server.URL, Model: "text-embedding-3-small", Dimension: 2, BatchSize: 2, Timeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewRemoteEmbedder: %v", err)
		}
		vecs, tokens, err := embedder.EmbedWithUsage(context.Background(), []string{"a", "b", "c"})
		if err != nil {
			t.Fatalf("EmbedWithUsage: %v", err)
		}
		if len(vecs) != 3 || tokens != 84 { // 2 batches * 42 prompt_tokens
			t.Fatalf("got len=%d tokens=%d, want len=3 tokens=84", len(vecs), tokens)
		}
	})

	t.Run("falls back to estimateTextTokens when usage is omitted", func(t *testing.T) {
		embedder, _ := newTestRemoteEmbedder(t, func(writer http.ResponseWriter, _ *http.Request, _ int) {
			writeEmbeddingResponse(t, writer)
		})
		vecs, tokens, err := embedder.EmbedWithUsage(context.Background(), []string{"abcdefgh"}) // 8 runes / 2 = 4 tokens
		if err != nil {
			t.Fatalf("EmbedWithUsage fallback: %v", err)
		}
		if len(vecs) != 1 || tokens != 4 {
			t.Fatalf("got len=%d tokens=%d, want len=1 tokens=4", len(vecs), tokens)
		}
	})

	t.Run("returns partial tokens from completed earlier batches on error", func(t *testing.T) {
		var calls int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if atomic.AddInt32(&calls, 1) > 1 {
				writer.WriteHeader(http.StatusBadRequest)
				_, _ = writer.Write([]byte(`{"error":"bad batch"}`))
				return
			}
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"data":  []map[string]any{{"index": 0, "embedding": []float32{0.5, 0.5}}},
				"usage": map[string]any{"prompt_tokens": 33, "total_tokens": 33},
			})
		}))
		defer server.Close()
		embedder, err := NewRemoteEmbedder(RemoteEmbedderOptions{
			BaseURL: server.URL, Model: "text-embedding-3-small", Dimension: 2, BatchSize: 1, Timeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewRemoteEmbedder: %v", err)
		}
		_, partialTokens, err := embedder.EmbedWithUsage(context.Background(), []string{"batch-1", "batch-2"})
		if err == nil {
			t.Fatal("expected second batch error")
		}
		if partialTokens != 33 {
			t.Fatalf("expected partial tokens 33 from completed batch 1, got %d", partialTokens)
		}
	})
}
