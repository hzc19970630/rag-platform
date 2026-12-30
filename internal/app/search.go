package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

// evidenceIndexStore combines the ingestion write port, transactional chunk
// embedding writes, and managed embedding migration variant writes. Both the
// primary PostgreSQL writer and the OpenSearch MultiWriter satisfy it.
type evidenceIndexStore interface {
	ingestion.EvidenceIndexWriter
	ingestion.TxEmbeddingWriter
	variantSink
}

var (
	_ evidenceIndexStore                           = (*evidenceindex.Writer)(nil)
	_ evidenceIndexStore                           = (*evidenceindex.MultiWriter)(nil)
	_ knowledgeprojection.KnowledgeKeywordSearcher = knowledgeSearchAdapter{}
)

type searchWiring struct {
	backend    string
	keyword    retrieval.KeywordSearcher
	knowledge  knowledgeprojection.KnowledgeKeywordSearcher
	index      evidenceIndexStore
	openSearch *search.OpenSearchSearcher
}

// knowledgeSearchAdapter bridges search.KnowledgeKeywordSearcher hits into the
// knowledgeprojection domain type so platform search adapters stay decoupled
// from internal/knowledgeprojection.
type knowledgeSearchAdapter struct {
	inner search.KnowledgeKeywordSearcher
}

func (a knowledgeSearchAdapter) SearchKnowledgeKeyword(ctx context.Context, tenantID, knowledgeBaseID, query string, limit int) ([]knowledgeprojection.KnowledgeHit, error) {
	if a.inner == nil {
		return nil, nil
	}
	hits, err := a.inner.SearchKnowledgeKeyword(ctx, tenantID, knowledgeBaseID, query, limit)
	if err != nil {
		return nil, err
	}
	result := make([]knowledgeprojection.KnowledgeHit, len(hits))
	for i, hit := range hits {
		result[i] = knowledgeprojection.KnowledgeHit{
			PageID:          hit.PageID,
			VersionID:       hit.VersionID,
			KnowledgeBaseID: hit.KnowledgeBaseID,
			Title:           hit.Title,
			Content:         hit.Content,
			Score:           hit.Score,
		}
	}
	return result, nil
}

func buildSearchBackendConfig(cfg config.SearchConfig, guard *egress.Guard) search.BackendConfig {
	backend := cfg.NormalizedBackend()
	timeout := time.Duration(cfg.OpenSearchTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultOpenSearchTimeoutSec) * time.Second
	}
	prefix := strings.TrimSpace(cfg.OpenSearchIndexPrefix)
	if prefix == "" {
		prefix = config.DefaultOpenSearchIndexPrefix
	}
	searchCfg := search.BackendConfig{
		Backend: backend,
		OpenSearch: search.OpenSearchOptions{
			Endpoints:   append([]string(nil), cfg.OpenSearchEndpoints...),
			IndexPrefix: prefix,
			Username:    cfg.OpenSearchUsername,
			Password:    cfg.OpenSearchPassword,
			APIKey:      cfg.OpenSearchAPIKey,
			Timeout:     timeout,
		},
	}
	if backend == search.BackendOpenSearch && guard != nil {
		searchCfg.OpenSearch.HTTPClient = guard.HTTPClient(timeout)
	}
	return searchCfg
}

// buildKeywordSearchers wires Pillar B pluggable keyword searchers for both
// Evidence retrieval and Knowledge Index recall, and wraps the PostgreSQL
// evidence index writer in MultiWriter when OpenSearch is active.
func buildKeywordSearchers(cfg config.SearchConfig, db *gorm.DB, guard *egress.Guard) (searchWiring, error) {
	searchCfg := buildSearchBackendConfig(cfg, guard)
	keywordSearcher, err := search.NewKeywordSearcher(searchCfg, db)
	if err != nil {
		return searchWiring{}, fmt.Errorf("initialize keyword searcher (%s): %w", searchCfg.Backend, err)
	}
	var knowledgeRaw search.KnowledgeKeywordSearcher
	var openSearchClient *search.OpenSearchSearcher
	if client, ok := keywordSearcher.(*search.OpenSearchSearcher); ok {
		openSearchClient = client
		knowledgeRaw = client
	} else {
		knowledgeRaw, err = search.NewKnowledgeKeywordSearcher(searchCfg, db)
		if err != nil {
			return searchWiring{}, fmt.Errorf("initialize knowledge keyword searcher (%s): %w", searchCfg.Backend, err)
		}
	}
	pgWriter := evidenceindex.New(db)
	var indexStore evidenceIndexStore = pgWriter
	if searchCfg.Backend == search.BackendOpenSearch && openSearchClient != nil {
		indexStore = evidenceindex.NewMultiWriter(pgWriter, openSearchClient)
	}
	return searchWiring{
		backend:    searchCfg.Backend,
		keyword:    keywordSearcher,
		knowledge:  knowledgeSearchAdapter{inner: knowledgeRaw},
		index:      indexStore,
		openSearch: openSearchClient,
	}, nil
}
