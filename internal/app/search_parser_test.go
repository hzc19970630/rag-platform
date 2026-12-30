package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type stubKnowledgeKeywordSearcher struct {
	hits []search.KnowledgeKeywordHit
	err  error
}

func (s stubKnowledgeKeywordSearcher) SearchKnowledgeKeyword(context.Context, string, string, string, int) ([]search.KnowledgeKeywordHit, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.hits, nil
}

func openTestSQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return db
}

func TestBuildKeywordSearchersBackends(t *testing.T) {
	db := openTestSQLiteDB(t)

	t.Run("paradedb default", func(t *testing.T) {
		wiring, err := buildKeywordSearchers(config.SearchConfig{Backend: "paradedb"}, db, nil)
		if err != nil {
			t.Fatalf("buildKeywordSearchers(paradedb): %v", err)
		}
		if _, ok := wiring.keyword.(*search.BM25Searcher); !ok {
			t.Fatalf("keyword searcher type = %T, want *search.BM25Searcher", wiring.keyword)
		}
		if _, ok := wiring.index.(*evidenceindex.Writer); !ok {
			t.Fatalf("index writer type = %T, want *evidenceindex.Writer", wiring.index)
		}
		adapter, ok := wiring.knowledge.(knowledgeSearchAdapter)
		if !ok {
			t.Fatalf("knowledge searcher type = %T, want knowledgeSearchAdapter", wiring.knowledge)
		}
		if _, ok := adapter.inner.(*search.BM25Searcher); !ok {
			t.Fatalf("knowledge adapter inner = %T, want *search.BM25Searcher", adapter.inner)
		}
		if wiring.openSearch != nil {
			t.Fatalf("openSearch must be nil for paradedb")
		}
	})

	t.Run("postgres_fts", func(t *testing.T) {
		wiring, err := buildKeywordSearchers(config.SearchConfig{Backend: "postgres_fts"}, db, nil)
		if err != nil {
			t.Fatalf("buildKeywordSearchers(postgres_fts): %v", err)
		}
		if _, ok := wiring.keyword.(*search.PostgresFTSSearcher); !ok {
			t.Fatalf("keyword searcher type = %T, want *search.PostgresFTSSearcher", wiring.keyword)
		}
		if _, ok := wiring.index.(*evidenceindex.Writer); !ok {
			t.Fatalf("index writer type = %T, want *evidenceindex.Writer", wiring.index)
		}
		adapter, ok := wiring.knowledge.(knowledgeSearchAdapter)
		if !ok {
			t.Fatalf("knowledge searcher type = %T, want knowledgeSearchAdapter", wiring.knowledge)
		}
		if _, ok := adapter.inner.(*search.PostgresFTSSearcher); !ok {
			t.Fatalf("knowledge adapter inner = %T, want *search.PostgresFTSSearcher", adapter.inner)
		}
	})

	t.Run("opensearch wires MultiWriter, shared client, and egress guard", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hits": map[string]any{
					"hits": []map[string]any{
						{
							"_id":    "page-1",
							"_score": 3.5,
							"_source": map[string]any{
								"page_id":           "page-1",
								"version_id":        "ver-1",
								"knowledge_base_id": "kb-1",
								"title":             "Policy",
								"content":           "Retention rules",
							},
						},
					},
				},
			})
		}))
		defer srv.Close()

		parsedURL, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("parse server url: %v", err)
		}
		allowPolicy, err := egress.NewPolicy(egress.Config{
			Mode:      egress.ModeEnforce,
			Allowlist: []string{parsedURL.Host},
		})
		if err != nil {
			t.Fatalf("allow policy: %v", err)
		}
		allowGuard := egress.NewGuard(allowPolicy, nil, nil)

		wiring, err := buildKeywordSearchers(config.SearchConfig{
			Backend:               "opensearch",
			OpenSearchEndpoints:   []string{srv.URL},
			OpenSearchIndexPrefix: "rag_test",
			OpenSearchTimeoutSec:  5,
		}, db, allowGuard)
		if err != nil {
			t.Fatalf("buildKeywordSearchers(opensearch): %v", err)
		}
		osClient, ok := wiring.keyword.(*search.OpenSearchSearcher)
		if !ok {
			t.Fatalf("keyword searcher type = %T, want *search.OpenSearchSearcher", wiring.keyword)
		}
		if _, ok := wiring.index.(*evidenceindex.MultiWriter); !ok {
			t.Fatalf("index writer type = %T, want *evidenceindex.MultiWriter", wiring.index)
		}
		adapter, ok := wiring.knowledge.(knowledgeSearchAdapter)
		if !ok || adapter.inner != osClient {
			t.Fatalf("knowledge adapter must wrap shared OpenSearchSearcher, got %#v", wiring.knowledge)
		}

		hits, err := wiring.knowledge.SearchKnowledgeKeyword(context.Background(), "tenant-1", "kb-1", "retention", 5)
		if err != nil {
			t.Fatalf("allowlisted opensearch knowledge query failed: %v", err)
		}
		if len(hits) != 1 || hits[0].PageID != "page-1" || hits[0].VersionID != "ver-1" || hits[0].Title != "Policy" {
			t.Fatalf("unexpected knowledge hits: %+v", hits)
		}

		// Verify egress guard enforcement blocks non-allowlisted OpenSearch requests.
		denyPolicy, err := egress.NewPolicy(egress.Config{
			Mode:      egress.ModeEnforce,
			Allowlist: []string{"allowed.example.com"},
		})
		if err != nil {
			t.Fatalf("deny policy: %v", err)
		}
		denyWiring, err := buildKeywordSearchers(config.SearchConfig{
			Backend:               "opensearch",
			OpenSearchEndpoints:   []string{srv.URL},
			OpenSearchIndexPrefix: "rag_test",
			OpenSearchTimeoutSec:  5,
		}, db, egress.NewGuard(denyPolicy, nil, nil))
		if err != nil {
			t.Fatalf("buildKeywordSearchers(deny): %v", err)
		}
		_, err = denyWiring.knowledge.SearchKnowledgeKeyword(context.Background(), "tenant-1", "kb-1", "retention", 5)
		if !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("expected ErrEgressDenied for blocked OpenSearch target, got %v", err)
		}
	})

	t.Run("invalid backend returns error", func(t *testing.T) {
		if _, err := buildKeywordSearchers(config.SearchConfig{Backend: "bogus"}, db, nil); err == nil {
			t.Fatalf("expected error for unsupported search backend")
		}
	})
}

func TestKnowledgeSearchAdapterConversionAndErrors(t *testing.T) {
	hits, err := (knowledgeSearchAdapter{}).SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "q", 5)
	if err != nil || hits != nil {
		t.Fatalf("nil inner = (%v, %v), want (nil, nil)", hits, err)
	}

	boom := errors.New("search failed")
	if _, err := (knowledgeSearchAdapter{inner: stubKnowledgeKeywordSearcher{err: boom}}).SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "q", 5); !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}

	adapter := knowledgeSearchAdapter{
		inner: stubKnowledgeKeywordSearcher{
			hits: []search.KnowledgeKeywordHit{
				{
					PageID:          "wp-1",
					VersionID:       "wpv-2",
					KnowledgeBaseID: "kb-9",
					Title:           "Architecture",
					Content:         "Layered design",
					Score:           4.25,
				},
			},
		},
	}
	got, err := adapter.SearchKnowledgeKeyword(context.Background(), "t1", "kb-9", "layered", 3)
	if err != nil {
		t.Fatalf("SearchKnowledgeKeyword: %v", err)
	}
	if len(got) != 1 || got[0].PageID != "wp-1" || got[0].VersionID != "wpv-2" ||
		got[0].KnowledgeBaseID != "kb-9" || got[0].Title != "Architecture" ||
		got[0].Content != "Layered design" || got[0].Score != 4.25 {
		t.Fatalf("unexpected adapted hits: %+v", got)
	}
}

func TestBuildDocumentReaderRouting(t *testing.T) {
	localClient, err := docreader.New("127.0.0.1:50051")
	if err != nil {
		t.Fatalf("docreader.New: %v", err)
	}
	defer func() { _ = localClient.Close() }()

	t.Run("none returns local client unchanged", func(t *testing.T) {
		reader, err := buildDocumentReader(config.Config{
			ExternalParser: config.ExternalParserConfig{Provider: "none"},
		}, localClient, nil)
		if err != nil {
			t.Fatalf("buildDocumentReader(none): %v", err)
		}
		if reader != localClient {
			t.Fatalf("expected local *docreader.Client, got %T", reader)
		}

		nilReader, err := buildDocumentReader(config.Config{
			ExternalParser: config.ExternalParserConfig{Provider: "none"},
		}, nil, nil)
		if err != nil || nilReader != nil {
			t.Fatalf("expected untyped nil DocumentReader when local is nil, got (%#v, %v)", nilReader, err)
		}
	})

	for _, provider := range []string{"mineru", "docling", "generic_layout"} {
		t.Run(provider+" wraps local in ParserRouter", func(t *testing.T) {
			reader, err := buildDocumentReader(config.Config{
				MaxFileBytes: 64 << 20,
				ExternalParser: config.ExternalParserConfig{
					Provider:        provider,
					Endpoint:        "https://parser.example.com",
					APIKey:          "test-key",
					Extensions:      []string{".pdf", ".png"},
					TimeoutSec:      60,
					MaxResponseMB:   16,
					FallbackToLocal: true,
				},
			}, localClient, nil)
			if err != nil {
				t.Fatalf("buildDocumentReader(%s): %v", provider, err)
			}
			if _, ok := reader.(*docreader.ParserRouter); !ok {
				t.Fatalf("reader type for %s = %T, want *docreader.ParserRouter", provider, reader)
			}
		})
	}

	t.Run("generic_layout enforces egress guard via buildDocumentReader", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title": "Sample",
				"blocks": []map[string]any{
					{"kind": "paragraph", "text": "Parsed externally", "page_number": 1},
				},
			})
		}))
		defer srv.Close()

		parsedURL, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("parse server url: %v", err)
		}
		allowPolicy, err := egress.NewPolicy(egress.Config{
			Mode:      egress.ModeEnforce,
			Allowlist: []string{parsedURL.Host},
		})
		if err != nil {
			t.Fatalf("allow policy: %v", err)
		}
		reader, err := buildDocumentReader(config.Config{
			MaxFileBytes: 10 << 20,
			ExternalParser: config.ExternalParserConfig{
				Provider:        "generic_layout",
				Endpoint:        srv.URL,
				Extensions:      []string{".pdf"},
				TimeoutSec:      10,
				MaxResponseMB:   4,
				FallbackToLocal: false,
			},
		}, nil, egress.NewGuard(allowPolicy, nil, nil))
		if err != nil {
			t.Fatalf("buildDocumentReader(allow): %v", err)
		}
		res, err := reader.Parse(context.Background(), ingestion.SourceObject{
			Envelope: ingestion.Envelope{DocumentVersionID: "dv-1"},
			Filename: "report.pdf",
			MimeType: "application/pdf",
		}, []byte("%PDF-1.4"))
		if err != nil {
			t.Fatalf("allowlisted external parse failed: %v", err)
		}
		if len(res.Blocks) != 1 || res.Blocks[0].Text != "Parsed externally" {
			t.Fatalf("unexpected parse result: %+v", res)
		}

		denyPolicy, err := egress.NewPolicy(egress.Config{
			Mode:      egress.ModeEnforce,
			Allowlist: []string{"allowed.example.com"},
		})
		if err != nil {
			t.Fatalf("deny policy: %v", err)
		}
		blockedReader, err := buildDocumentReader(config.Config{
			MaxFileBytes: 10 << 20,
			ExternalParser: config.ExternalParserConfig{
				Provider:        "generic_layout",
				Endpoint:        srv.URL,
				Extensions:      []string{".pdf"},
				TimeoutSec:      10,
				MaxResponseMB:   4,
				FallbackToLocal: false,
			},
		}, nil, egress.NewGuard(denyPolicy, nil, nil))
		if err != nil {
			t.Fatalf("buildDocumentReader(deny): %v", err)
		}
		_, err = blockedReader.Parse(context.Background(), ingestion.SourceObject{
			Envelope: ingestion.Envelope{DocumentVersionID: "dv-2"},
			Filename: "report.pdf",
			MimeType: "application/pdf",
		}, []byte("%PDF-1.4"))
		if !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("expected ErrEgressDenied for blocked external parser, got %v", err)
		}
	})

	t.Run("invalid external parser returns error", func(t *testing.T) {
		if _, err := buildDocumentReader(config.Config{
			ExternalParser: config.ExternalParserConfig{Provider: "mineru"},
		}, localClient, nil); err == nil {
			t.Fatalf("expected error when external parser endpoint is missing")
		}
	})
}

func TestRetrievalDefaultsDelegatesToConfigParams(t *testing.T) {
	cfg := config.LoadFrom(func(string) (string, bool) { return "", false })
	got := retrievalDefaults(cfg.Retrieval)
	want := retrieval.DefaultParams()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("retrievalDefaults = %+v, want %+v", got, want)
	}
}
