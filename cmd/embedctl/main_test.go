package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/app"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

func TestConfigureEgressGuardEnforcesPolicyOnEmbedder(t *testing.T) {
	t.Cleanup(func() { egress.SetDefaultGuard(nil) })

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1,0.2,0.3]}]}`))
	}))
	defer srv.Close()

	cfg := config.Config{
		Embedding: config.EmbeddingConfig{
			Source:     "remote",
			BaseURL:    srv.URL,
			Model:      "bge-m3",
			Dimension:  3,
			BatchSize:  8,
			TimeoutSec: 5,
		},
		Compliance: config.ComplianceConfig{
			ModelEgressMode:           "enforce",
			ModelEgressAllowlist:      []string{"allowed.example.com"},
			ModelEgressDenyPrivateIPs: true,
		},
	}

	guard, err := configureEgressGuard(cfg)
	if err != nil {
		t.Fatalf("configureEgressGuard: %v", err)
	}
	if egress.DefaultGuard() != guard {
		t.Fatal("configureEgressGuard must install the process-wide default egress guard")
	}

	embedder, err := app.NewEmbedder(cfg)
	if err != nil {
		t.Fatalf("app.NewEmbedder: %v", err)
	}
	if _, err := embedder.Embed(context.Background(), []string{"hello"}); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied under MODEL_EGRESS_MODE=enforce, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("disallowed embedding endpoint received %d HTTP hits, want 0", hits.Load())
	}

	// Invalid egress mode must fail closed.
	badCfg := cfg
	badCfg.Compliance.ModelEgressMode = "bogus"
	if _, err := configureEgressGuard(badCfg); err == nil {
		t.Fatal("expected invalid MODEL_EGRESS_MODE to fail configureEgressGuard")
	}
}
