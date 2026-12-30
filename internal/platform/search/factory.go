package search

import (
	"context"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"gorm.io/gorm"
)

const (
	// BackendParadeDB uses the ParadeDB pg_search BM25 extension on PostgreSQL.
	BackendParadeDB = "paradedb"
	// BackendPostgresFTS uses standard PostgreSQL / openGauss / KingbaseES
	// full-text search (to_tsvector/ts_rank_cd + CJK bigram scoring) with zero
	// AGPL-3.0 extension dependencies.
	BackendPostgresFTS = "postgres_fts"
	// BackendOpenSearch delegates keyword recall and chunk indexing to an
	// external OpenSearch 2.x/3.x or Elasticsearch 8.x cluster over REST JSON.
	BackendOpenSearch = "opensearch"
)

// KnowledgeKeywordHit is one keyword recall result from the Knowledge Index
// (published wiki pages). Owned by package search so all backends stay
// decoupled from internal/knowledgeprojection.
type KnowledgeKeywordHit struct {
	PageID          string
	VersionID       string
	KnowledgeBaseID string
	Title           string
	Content         string
	Score           float64
}

// KnowledgeKeywordSearcher executes keyword recall over published Knowledge
// Index records. Every search backend implements this interface alongside
// ports.KeywordSearcher.
type KnowledgeKeywordSearcher interface {
	SearchKnowledgeKeyword(ctx context.Context, tenantID, kbID, query string, limit int) ([]KnowledgeKeywordHit, error)
}

// BackendConfig selects and configures the keyword search backend.
// An empty Backend defaults to BackendParadeDB for backward compatibility.
type BackendConfig struct {
	Backend    string
	OpenSearch OpenSearchOptions
}

var (
	_ ports.KeywordSearcher    = (*BM25Searcher)(nil)
	_ ports.KeywordSearcher    = (*PostgresFTSSearcher)(nil)
	_ ports.KeywordSearcher    = (*OpenSearchSearcher)(nil)
	_ KnowledgeKeywordSearcher = (*BM25Searcher)(nil)
	_ KnowledgeKeywordSearcher = (*PostgresFTSSearcher)(nil)
	_ KnowledgeKeywordSearcher = (*OpenSearchSearcher)(nil)
)

// ValidateBackend verifies that name is one of the supported keyword search
// backends (paradedb, postgres_fts, opensearch).
func ValidateBackend(name string) error {
	switch normalizeBackend(name) {
	case BackendParadeDB, BackendPostgresFTS, BackendOpenSearch:
		return nil
	default:
		return fmt.Errorf("unsupported search backend %q: must be one of %s, %s, %s",
			name, BackendParadeDB, BackendPostgresFTS, BackendOpenSearch)
	}
}

func normalizeBackend(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func resolveBackend(name string) (string, error) {
	normalized := normalizeBackend(name)
	if normalized == "" {
		return BackendParadeDB, nil
	}
	if err := ValidateBackend(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// NewKeywordSearcher constructs a ports.KeywordSearcher for cfg.Backend.
// Database-backed adapters (paradedb, postgres_fts) require a non-nil db;
// opensearch validates and connects via cfg.OpenSearch.
func NewKeywordSearcher(cfg BackendConfig, db *gorm.DB) (ports.KeywordSearcher, error) {
	backend, err := resolveBackend(cfg.Backend)
	if err != nil {
		return nil, err
	}
	switch backend {
	case BackendParadeDB:
		if db == nil {
			return nil, fmt.Errorf("search backend %s requires a database handle", BackendParadeDB)
		}
		return NewBM25Searcher(db), nil
	case BackendPostgresFTS:
		if db == nil {
			return nil, fmt.Errorf("search backend %s requires a database handle", BackendPostgresFTS)
		}
		return NewPostgresFTSSearcher(db), nil
	case BackendOpenSearch:
		return NewOpenSearchSearcher(cfg.OpenSearch)
	default:
		return nil, fmt.Errorf("unsupported search backend %q", cfg.Backend)
	}
}

// NewKnowledgeKeywordSearcher constructs a KnowledgeKeywordSearcher for
// cfg.Backend with the same validation and defaulting rules as
// NewKeywordSearcher.
func NewKnowledgeKeywordSearcher(cfg BackendConfig, db *gorm.DB) (KnowledgeKeywordSearcher, error) {
	backend, err := resolveBackend(cfg.Backend)
	if err != nil {
		return nil, err
	}
	switch backend {
	case BackendParadeDB:
		if db == nil {
			return nil, fmt.Errorf("search backend %s requires a database handle", BackendParadeDB)
		}
		return NewBM25Searcher(db), nil
	case BackendPostgresFTS:
		if db == nil {
			return nil, fmt.Errorf("search backend %s requires a database handle", BackendPostgresFTS)
		}
		return NewPostgresFTSSearcher(db), nil
	case BackendOpenSearch:
		return NewOpenSearchSearcher(cfg.OpenSearch)
	default:
		return nil, fmt.Errorf("unsupported search backend %q", cfg.Backend)
	}
}
