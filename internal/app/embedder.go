package app

import (
	"fmt"
	"net/http"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

// NewEmbedder resolves the embedding adapter from configuration. The pipeline
// depends only on the ingestion.Embedder interface, so swapping local hash
// vectors for a hosted or self-hosted model is a configuration change, not a
// code change. The worker and the embedctl rebuild command resolve it through
// the same factory so they cannot drift apart.
func NewEmbedder(cfg config.Config) (ingestion.Embedder, error) {
	switch cfg.Embedding.Source {
	case "local":
		return ingestion.NewLocalEmbedder(cfg.Embedding.Dimension), nil
	case "remote":
		timeout := time.Duration(cfg.Embedding.TimeoutSec) * time.Second
		var httpClient *http.Client
		if guard := egress.DefaultGuard(); guard != nil {
			httpClient = guard.HTTPClient(timeout)
		}
		return ingestion.NewRemoteEmbedder(ingestion.RemoteEmbedderOptions{
			BaseURL:        cfg.Embedding.BaseURL,
			APIKey:         cfg.Embedding.APIKey,
			Model:          cfg.Embedding.Model,
			Dimension:      cfg.Embedding.Dimension,
			BatchSize:      cfg.Embedding.BatchSize,
			BatchMaxTokens: cfg.Embedding.BatchMaxTokens,
			TPMBudget:      cfg.Embedding.TPMBudget,
			CharsPerToken:  cfg.Embedding.CharsPerToken,
			RetryAfterMax:  time.Duration(cfg.Embedding.RetryAfterMaxSec) * time.Second,
			Timeout:        timeout,
			HealthURL:      cfg.Embedding.HealthURL,
			HTTPClient:     httpClient,
		})
	default:
		return nil, fmt.Errorf("unsupported EMBEDDING_SOURCE %q", cfg.Embedding.Source)
	}
}
