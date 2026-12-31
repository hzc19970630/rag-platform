package app

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/platform/rerank"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

// NewReranker resolves the reranking adapter from configuration. The retrieval
// layer depends only on the retrieval.Reranker interface, so moving between the
// offline pass-through, the offline overlap reranker and a hosted model is a
// configuration change rather than a code change.
func NewReranker(cfg config.Config) (retrieval.Reranker, error) {
	switch cfg.Rerank.Source {
	case "none":
		return retrieval.NoopReranker{}, nil
	case "lexical":
		return retrieval.LexicalReranker{}, nil
	case "remote":
		protocol := strings.TrimSpace(cfg.Rerank.Protocol)
		if protocol == "" {
			protocol = strings.TrimSpace(os.Getenv("RERANK_PROTOCOL"))
		}
		return rerank.NewRemoteReranker(rerank.RemoteRerankerOptions{
			BaseURL:   cfg.Rerank.BaseURL,
			APIKey:    cfg.Rerank.APIKey,
			Model:     cfg.Rerank.Model,
			Protocol:  protocol,
			Timeout:   time.Duration(cfg.Rerank.TimeoutSec) * time.Second,
			HealthURL: cfg.Rerank.HealthURL,
		})
	default:
		return nil, fmt.Errorf("unsupported RERANK_SOURCE %q", cfg.Rerank.Source)
	}
}
