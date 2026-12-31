package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/platform/docreader"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"time"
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
		if err := db.Exec(`CREATE TABLE IF NOT EXISTS knowledge_bases (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, acl_version INTEGER NOT NULL DEFAULT 0)`).Error; err != nil {
			t.Fatalf("create knowledge_bases table: %v", err)
		}
		if err := db.Exec(`INSERT OR REPLACE INTO knowledge_bases (id, tenant_id, acl_version) VALUES ('kb-1', 'tenant-1', 7)`).Error; err != nil {
			t.Fatalf("seed knowledge_bases row: %v", err)
		}
		var lastReqBody string
		var reqCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount++
			raw, _ := io.ReadAll(r.Body)
			lastReqBody = string(raw)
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
		if !strings.Contains(lastReqBody, `"acl_version":7`) {
			t.Fatalf("expected OpenSearch knowledge request to push down acl_version=7, got %s", lastReqBody)
		}
		if reqCount != 1 {
			t.Fatalf("expected 1 OpenSearch request for existing KB, got %d", reqCount)
		}

		// Missing KB, cross-tenant KB, and deleted KB MUST fail closed with 0 hits
		// and NEVER query OpenSearch without an acl_version filter.
		missingHits, err := wiring.knowledge.SearchKnowledgeKeyword(context.Background(), "tenant-1", "kb-missing", "retention", 5)
		if err != nil || len(missingHits) != 0 {
			t.Fatalf("missing KB search = (%+v, %v), want (0 hits, nil)", missingHits, err)
		}
		wrongTenantHits, err := wiring.knowledge.SearchKnowledgeKeyword(context.Background(), "tenant-other", "kb-1", "retention", 5)
		if err != nil || len(wrongTenantHits) != 0 {
			t.Fatalf("wrong-tenant KB search = (%+v, %v), want (0 hits, nil)", wrongTenantHits, err)
		}
		if err := db.Exec(`DELETE FROM knowledge_bases WHERE id = 'kb-1' AND tenant_id = 'tenant-1'`).Error; err != nil {
			t.Fatalf("delete knowledge_bases row: %v", err)
		}
		deletedHits, err := wiring.knowledge.SearchKnowledgeKeyword(context.Background(), "tenant-1", "kb-1", "retention", 5)
		if err != nil || len(deletedHits) != 0 {
			t.Fatalf("deleted KB search = (%+v, %v), want (0 hits, nil)", deletedHits, err)
		}
		if reqCount != 1 {
			t.Fatalf("missing/cross-tenant/deleted KB must never query OpenSearch, saw %d total requests", reqCount)
		}
		// Restore kb-1 for the deny egress test below.
		if err := db.Exec(`INSERT INTO knowledge_bases (id, tenant_id, acl_version) VALUES ('kb-1', 'tenant-1', 7)`).Error; err != nil {
			t.Fatalf("restore knowledge_bases row: %v", err)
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

func TestOpenSearchEnsureIndexesKnowledgeWriterAndLiveAllowedDocuments(t *testing.T) {
	db := openTestSQLiteDB(t)
	if err := db.AutoMigrate(&models.Document{}, &models.DocumentSourceACL{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	deletedAt := now
	seedDocs := []models.Document{
		{ID: "doc-user", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "u.txt", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-dept", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "d.txt", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-grp", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "g.txt", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-deleted", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "x.txt", SourceACLEnforced: true, DeletedAt: &deletedAt, CreatedAt: now, UpdatedAt: now},
		{ID: "doc-other-tenant", TenantID: "t2", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "t2.txt", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now},
	}
	for _, doc := range seedDocs {
		if err := db.Create(&doc).Error; err != nil {
			t.Fatalf("seed doc %s: %v", doc.ID, err)
		}
	}
	seedACLs := []models.DocumentSourceACL{
		{TenantID: "t1", DocumentID: "doc-user", PrincipalType: "user", PrincipalID: "alice", CreatedAt: now},
		{TenantID: "t1", DocumentID: "doc-dept", PrincipalType: "department", PrincipalID: "dept-eng", CreatedAt: now},
		{TenantID: "t1", DocumentID: "doc-grp", PrincipalType: "group", PrincipalID: "grp-sec", CreatedAt: now},
		{TenantID: "t1", DocumentID: "doc-deleted", PrincipalType: "user", PrincipalID: "alice", CreatedAt: now},
		{TenantID: "t2", DocumentID: "doc-other-tenant", PrincipalType: "user", PrincipalID: "alice", CreatedAt: now},
	}
	for _, acl := range seedACLs {
		if err := db.Create(&acl).Error; err != nil {
			t.Fatalf("seed acl: %v", err)
		}
	}

	resolver := newOpenSearchAllowedDocumentsFunc(db)
	gotIDs, err := resolver(context.Background(), "t1", []string{"kb1"}, "alice", []string{"dept-eng"}, []string{"grp-sec"})
	if err != nil {
		t.Fatalf("allowed docs resolver: %v", err)
	}
	gotSet := map[string]bool{}
	for _, id := range gotIDs {
		gotSet[id] = true
	}
	if len(gotSet) != 3 || !gotSet["doc-user"] || !gotSet["doc-dept"] || !gotSet["doc-grp"] {
		t.Fatalf("unexpected live allowed doc IDs: %v", gotIDs)
	}

	// Verify EnsureIndexes + knowledgeIndexWriterAdapter.
	var putPaths []string
	var bulkCalls, deleteCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut:
			putPaths = append(putPaths, r.URL.Path)
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/rag_idx_knowledge/_bulk":
			bulkCalls++
			_, _ = w.Write([]byte(`{"errors":false,"items":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/rag_idx_knowledge/_delete_by_query":
			deleteCalls++
			_, _ = w.Write([]byte(`{"deleted":1,"failures":[]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	wiring, err := buildKeywordSearchers(config.SearchConfig{
		Backend:               "opensearch",
		OpenSearchEndpoints:   []string{srv.URL},
		OpenSearchIndexPrefix: "rag_idx",
		OpenSearchTimeoutSec:  5,
	}, db, nil)
	if err != nil {
		t.Fatalf("buildKeywordSearchers: %v", err)
	}
	if err := ensureOpenSearchIndexes(context.Background(), wiring); err != nil {
		t.Fatalf("ensureOpenSearchIndexes: %v", err)
	}
	if len(putPaths) != 2 || putPaths[0] != "/rag_idx_chunks" || putPaths[1] != "/rag_idx_knowledge" {
		t.Fatalf("unexpected EnsureIndexes PUT paths: %v", putPaths)
	}
	if wiring.knowledgeWriter == nil {
		t.Fatal("expected knowledgeWriter to be wired in OpenSearch mode")
	}
	if err := wiring.knowledgeWriter.IndexKnowledgeRecords(context.Background(), []knowledgeprojection.KnowledgeIndexEntry{
		{PageID: "p1", VersionID: "v1", TenantID: "t1", KnowledgeBaseID: "kb1", Title: "T", Content: "Body", Status: "ACTIVE"},
	}); err != nil {
		t.Fatalf("IndexKnowledgeRecords: %v", err)
	}
	if err := wiring.knowledgeWriter.DeleteKnowledgeRecords(context.Background(), "t1", []string{"p1"}); err != nil {
		t.Fatalf("DeleteKnowledgeRecords: %v", err)
	}
	if bulkCalls != 1 || deleteCalls != 1 {
		t.Fatalf("expected bulk=1 delete=1, got bulk=%d delete=%d", bulkCalls, deleteCalls)
	}
	if err := wiring.openSearch.Close(); err != nil {
		t.Fatalf("openSearch.Close: %v", err)
	}

	// EnsureIndexes must fail fast when OpenSearch returns 500.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`cluster down`))
	}))
	defer failSrv.Close()
	failWiring, err := buildKeywordSearchers(config.SearchConfig{
		Backend:               "opensearch",
		OpenSearchEndpoints:   []string{failSrv.URL},
		OpenSearchIndexPrefix: "rag_fail",
		OpenSearchTimeoutSec:  1,
	}, db, nil)
	if err != nil {
		t.Fatalf("buildKeywordSearchers(fail): %v", err)
	}
	if err := ensureOpenSearchIndexes(context.Background(), failWiring); err == nil {
		t.Fatal("expected ensureOpenSearchIndexes to fail fast on 500")
	}
}
