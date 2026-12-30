package search

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestValidateBackend(t *testing.T) {
	for _, valid := range []string{
		BackendParadeDB,
		BackendPostgresFTS,
		BackendOpenSearch,
		" ParadeDB ",
		"POSTGRES_FTS",
		"OpenSearch",
	} {
		if err := ValidateBackend(valid); err != nil {
			t.Fatalf("ValidateBackend(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "   ", "elastic", "solr", "bm25"} {
		if err := ValidateBackend(invalid); err == nil {
			t.Fatalf("ValidateBackend(%q) expected error, got nil", invalid)
		}
	}
}

func TestFactoryConstructsAllBackends(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}

	// Empty backend defaults to ParadeDB.
	s, err := NewKeywordSearcher(BackendConfig{}, db)
	if err != nil {
		t.Fatalf("default backend: %v", err)
	}
	if _, ok := s.(*BM25Searcher); !ok {
		t.Fatalf("default backend = %T, want *BM25Searcher", s)
	}

	// Explicit paradedb
	s, err = NewKeywordSearcher(BackendConfig{Backend: BackendParadeDB}, db)
	if err != nil {
		t.Fatalf("paradedb: %v", err)
	}
	if _, ok := s.(*BM25Searcher); !ok {
		t.Fatalf("paradedb = %T, want *BM25Searcher", s)
	}
	if _, err := NewKeywordSearcher(BackendConfig{Backend: BackendParadeDB}, nil); err == nil {
		t.Fatal("paradedb with nil db must error")
	}

	// postgres_fts
	s, err = NewKeywordSearcher(BackendConfig{Backend: BackendPostgresFTS}, db)
	if err != nil {
		t.Fatalf("postgres_fts: %v", err)
	}
	if _, ok := s.(*PostgresFTSSearcher); !ok {
		t.Fatalf("postgres_fts = %T, want *PostgresFTSSearcher", s)
	}
	if _, err := NewKeywordSearcher(BackendConfig{Backend: BackendPostgresFTS}, nil); err == nil {
		t.Fatal("postgres_fts with nil db must error")
	}

	// opensearch (works without db)
	s, err = NewKeywordSearcher(BackendConfig{
		Backend: BackendOpenSearch,
		OpenSearch: OpenSearchOptions{
			Endpoints:   []string{"http://localhost:9200"},
			IndexPrefix: "test_idx",
		},
	}, nil)
	if err != nil {
		t.Fatalf("opensearch: %v", err)
	}
	if _, ok := s.(*OpenSearchSearcher); !ok {
		t.Fatalf("opensearch = %T, want *OpenSearchSearcher", s)
	}
	if _, err := NewKeywordSearcher(BackendConfig{Backend: BackendOpenSearch}, nil); err == nil {
		t.Fatal("opensearch without endpoints must error")
	}

	// Unknown backend
	if _, err := NewKeywordSearcher(BackendConfig{Backend: "unknown"}, db); err == nil {
		t.Fatal("unknown backend must error")
	}

	// KnowledgeKeywordSearcher factory parity
	ks, err := NewKnowledgeKeywordSearcher(BackendConfig{}, db)
	if err != nil {
		t.Fatalf("default knowledge searcher: %v", err)
	}
	if _, ok := ks.(*BM25Searcher); !ok {
		t.Fatalf("default knowledge searcher = %T", ks)
	}
	ks, err = NewKnowledgeKeywordSearcher(BackendConfig{Backend: BackendPostgresFTS}, db)
	if err != nil {
		t.Fatalf("postgres_fts knowledge searcher: %v", err)
	}
	if _, ok := ks.(*PostgresFTSSearcher); !ok {
		t.Fatalf("postgres_fts knowledge searcher = %T", ks)
	}
	ks, err = NewKnowledgeKeywordSearcher(BackendConfig{
		Backend:    BackendOpenSearch,
		OpenSearch: OpenSearchOptions{Endpoints: []string{"http://localhost:9200"}},
	}, nil)
	if err != nil {
		t.Fatalf("opensearch knowledge searcher: %v", err)
	}
	if _, ok := ks.(*OpenSearchSearcher); !ok {
		t.Fatalf("opensearch knowledge searcher = %T", ks)
	}
	if _, err := NewKnowledgeKeywordSearcher(BackendConfig{Backend: "bad"}, db); err == nil {
		t.Fatal("invalid knowledge backend must error")
	}
}
