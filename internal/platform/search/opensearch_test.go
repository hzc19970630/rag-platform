package search

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/status"
)

func TestNewOpenSearchSearcherValidation(t *testing.T) {
	if _, err := NewOpenSearchSearcher(OpenSearchOptions{}); err == nil {
		t.Fatal("empty endpoints must fail")
	}
	badEndpoints := []string{
		"ftp://search.local:9200",
		"http://",
		"https://user:pass@search.local:9200",
		"https://search.local:9200?foo=bar",
		"https://search.local:9200#frag",
	}
	for _, ep := range badEndpoints {
		if _, err := NewOpenSearchSearcher(OpenSearchOptions{Endpoints: []string{ep}}); err == nil {
			t.Fatalf("expected invalid endpoint %q to fail", ep)
		}
	}
	badPrefixes := []string{
		"../etc/passwd",
		"foo/bar",
		"foo*bar",
		"UpperCase",
		"-leading-dash",
		"_leading-underscore",
		"prefix?query=1",
	}
	for _, prefix := range badPrefixes {
		if _, err := NewOpenSearchSearcher(OpenSearchOptions{
			Endpoints:   []string{"http://localhost:9200"},
			IndexPrefix: prefix,
		}); err == nil {
			t.Fatalf("expected invalid index prefix %q to fail", prefix)
		}
	}

	s, err := NewOpenSearchSearcher(OpenSearchOptions{Endpoints: []string{"http://localhost:9200/"}})
	if err != nil {
		t.Fatalf("valid options failed: %v", err)
	}
	if s.ChunksIndex() != "rag_platform_chunks" || s.KnowledgeIndex() != "rag_platform_knowledge" {
		t.Fatalf("unexpected default index names: %s, %s", s.ChunksIndex(), s.KnowledgeIndex())
	}
}

func TestOpenSearchSearchKeywordFiltersAuthAndMapping(t *testing.T) {
	var (
		gotPath string
		gotAuth string
		gotBody map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"hits": {
				"hits": [
					{
						"_id": "chunk-1",
						"_score": 5.4,
						"_source": {
							"chunk_id": "chunk-1",
							"chunk_revision": 3,
							"tenant_id": "t1",
							"knowledge_base_id": "kb-1",
							"document_id": "doc-1",
							"document_version_id": "dv-1",
							"parent_id": "parent-1",
							"ordinal": 2,
							"content": "OpenSearch BM25 retrieval",
							"content_hash": "hash-1",
							"heading_path": "Architecture > Search",
							"page_number": 7,
							"source_path": "arch.md"
						}
					},
					{
						"_id": "chunk-low",
						"_score": 0.4,
						"_source": {
							"chunk_id": "chunk-low",
							"content": "below threshold"
						}
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:   []string{srv.URL},
		IndexPrefix: "prod_rag",
		APIKey:      "secret-api-key",
	})
	if err != nil {
		t.Fatalf("new opensearch: %v", err)
	}

	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-1"},
		Query:            `what is "OpenSearch" retrieval?`,
		TagIDs:           []string{"tag-1", "tag-2", "tag-1"},
		TopK:             10,
		Threshold:        1.0,
		Scope: authz.AuthorizationScope{
			TenantID:  "t1",
			SubjectID: "user-1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-1": {FolderIDs: []string{"fld-1", "fld-2"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("SearchKeyword: %v", err)
	}
	if gotPath != "/prod_rag_chunks/_search" {
		t.Fatalf("path = %q, want /prod_rag_chunks/_search", gotPath)
	}
	if gotAuth != "ApiKey secret-api-key" {
		t.Fatalf("Authorization = %q, want ApiKey secret-api-key", gotAuth)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit above threshold, got %+v", hits)
	}
	if hits[0].ChunkID != "chunk-1" || hits[0].ChunkRevision != 3 || hits[0].Rank != 1 || hits[0].Channel != ports.ChannelKeyword || hits[0].Score != 5.4 {
		t.Fatalf("unexpected hit: %+v", hits[0])
	}

	// Verify request JSON structure: tenant_id, kb, status, exists parent_id, AND tags, folder_id, non-source-acl guard.
	encoded, _ := json.Marshal(gotBody)
	bodyStr := string(encoded)
	for _, needle := range []string{
		`"min_score":1`,
		`"query":"opensearch retrieval"`,
		`{"term":{"tenant_id":"t1"}}`,
		`{"terms":{"knowledge_base_id":["kb-1"]}}`,
		`{"term":{"status":"EVIDENCE_READY"}}`,
		`{"exists":{"field":"parent_id"}}`,
		`{"term":{"tag_ids":"tag-1"}}`,
		`{"term":{"tag_ids":"tag-2"}}`,
		`{"terms":{"folder_id":["fld-1","fld-2"]}}`,
		`"must_not":[{"term":{"source_acl_enforced":true}}]`,
	} {
		if !strings.Contains(bodyStr, needle) {
			t.Fatalf("OpenSearch query JSON missing %s:\n%s", needle, bodyStr)
		}
	}
}

func TestOpenSearchFailClosedACLsAndD4SourceACL(t *testing.T) {
	var calls atomic.Int32
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		lastBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
	}))
	defer srv.Close()

	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		Username:  "elastic",
		Password:  "changeme",
	})
	if err != nil {
		t.Fatalf("new opensearch: %v", err)
	}

	// 1. Missing tenant fails closed without HTTP request.
	if _, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
	}); err == nil {
		t.Fatal("empty tenant must error")
	}

	// 2. Empty folder scope denies all without HTTP request.
	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:     "t1",
			FolderScopes: map[string]authz.FolderAccess{"kb-1": {}},
		},
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty folder grant = (%v, %v)", hits, err)
	}

	// 3. SourceACLOnlyKB with no caller principals fails closed without HTTP request.
	hits, err = searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:         "t1",
			SourceACLOnlyKBs: map[string]bool{"kb-1": true},
		},
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("source-acl-only with no principals = (%v, %v)", hits, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for fail-closed cases, got %d", calls.Load())
	}

	// 4. FolderPaths-only grant builds folder_path prefix filter (and prevents sibling prefix collision when trailing slash omitted).
	_, err = searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID: "t1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-1": {FolderPaths: []string{"/root/eng"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("folder path search: %v", err)
	}
	if !strings.Contains(lastBody, `{"term":{"folder_path":"/root/eng"}}`) || !strings.Contains(lastBody, `{"prefix":{"folder_path":"/root/eng/"}}`) {
		t.Fatalf("expected boundary-safe folder_path filter, got %s", lastBody)
	}

	// 5. D4 SourceACLOnlyKB with user/department/group principals builds allowed_principals filter.
	_, err = searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:               "t1",
			SubjectID:              "u1",
			EffectiveDepartmentIDs: []string{"d1"},
			EffectiveGroupIDs:      []string{"g1"},
			SourceACLOnlyKBs:       map[string]bool{"kb-1": true},
		},
	})
	if err != nil {
		t.Fatalf("d4 source acl search: %v", err)
	}
	if !strings.Contains(lastBody, `{"term":{"source_acl_enforced":true}}`) ||
		!strings.Contains(lastBody, `{"terms":{"allowed_principals":["department:d1","group:g1","user:u1"]}}`) {
		t.Fatalf("expected D4 allowed_principals filter, got %s", lastBody)
	}

	// 6. Live AllowedDocumentIDsFunc overrides principal tokens and fails closed on error or empty set.
	liveSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		AllowedDocumentIDsFunc: func(context.Context, string, []string, string, []string, []string) ([]string, error) {
			return []string{"doc-allowed-1", "doc-allowed-2"}, nil
		},
	})
	if err != nil {
		t.Fatalf("new live opensearch: %v", err)
	}
	_, err = liveSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:         "t1",
			SubjectID:        "u1",
			SourceACLOnlyKBs: map[string]bool{"kb-1": true},
		},
	})
	if err != nil {
		t.Fatalf("live allowed docs search: %v", err)
	}
	if !strings.Contains(lastBody, `{"terms":{"document_id":["doc-allowed-1","doc-allowed-2"]}}`) {
		t.Fatalf("expected live document_id filter, got %s", lastBody)
	}

	// Resolver error fails closed.
	errSearcher, _ := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		AllowedDocumentIDsFunc: func(context.Context, string, []string, string, []string, []string) ([]string, error) {
			return nil, errors.New("acl db down")
		},
	})
	if _, err := errSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:               "t1",
			SourceACLRestrictedKBs: map[string]bool{"kb-1": true},
		},
	}); err == nil || !strings.Contains(err.Error(), "acl db down") {
		t.Fatalf("expected fail-closed resolver error, got %v", err)
	}
}

func TestOpenSearchKnowledgeBulkDeleteAndEnsureIndexes(t *testing.T) {
	var (
		gotBulkNDJSON string
		gotBulkCT     string
		gotDeleteBody string
		gotBasicAuth  string
		putIndexes    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBasicAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/app_"):
			putIndexes = append(putIndexes, r.URL.Path)
			if r.URL.Path == "/app_knowledge" {
				// Simulate idempotent already-exists response.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"resource_already_exists_exception"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
		case r.URL.Path == "/app_chunks/_bulk":
			gotBulkCT = r.Header.Get("Content-Type")
			gotBulkNDJSON = string(body)
			_, _ = w.Write([]byte(`{"errors":false,"items":[{"index":{"_id":"c1","status":201}}]}`))
		case r.URL.Path == "/app_chunks/_delete_by_query":
			gotDeleteBody = string(body)
			_, _ = w.Write([]byte(`{"deleted":3,"failures":[]}`))
		case r.URL.Path == "/app_knowledge/_search":
			_, _ = w.Write([]byte(`{"hits":{"hits":[{"_id":"p1","_score":3.2,"_source":{"page_id":"p1","version_id":"pv1","knowledge_base_id":"kb1","title":"Ops","content":"Runbook"}}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:   []string{srv.URL},
		IndexPrefix: "app",
		Username:    "admin",
		Password:    "s3cr3t",
	})
	if err != nil {
		t.Fatalf("new opensearch: %v", err)
	}

	if err := searcher.EnsureIndexes(context.Background()); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	if len(putIndexes) != 2 || putIndexes[0] != "/app_chunks" || putIndexes[1] != "/app_knowledge" {
		t.Fatalf("putIndexes = %v", putIndexes)
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:s3cr3t"))
	if gotBasicAuth != wantBasic {
		t.Fatalf("basic auth header = %q, want %q", gotBasicAuth, wantBasic)
	}

	// Bulk indexing chunks
	if err := searcher.IndexChunks(context.Background(), []IndexableChunk{{
		ChunkID:           "c1",
		ChunkRevision:     1,
		TenantID:          "t1",
		KnowledgeBaseID:   "kb1",
		DocumentID:        "d1",
		DocumentVersionID: "dv1",
		ParentID:          "p1",
		Content:           "hello opensearch",
		Status:            status.EvidenceReady,
	}}); err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}
	if gotBulkCT != "application/x-ndjson" {
		t.Fatalf("bulk Content-Type = %q", gotBulkCT)
	}
	lines := strings.Split(strings.TrimSuffix(gotBulkNDJSON, "\n"), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"_index":"app_chunks"`) || !strings.Contains(lines[1], `"chunk_id":"c1"`) {
		t.Fatalf("unexpected NDJSON bulk body:\n%s", gotBulkNDJSON)
	}

	// Reject tenantless chunk
	if err := searcher.IndexChunks(context.Background(), []IndexableChunk{{ChunkID: "c2"}}); err == nil {
		t.Fatal("tenantless chunk must be rejected")
	}

	// DeleteDocumentVersion
	if err := searcher.DeleteDocumentVersion(context.Background(), "t1", "dv1"); err != nil {
		t.Fatalf("DeleteDocumentVersion: %v", err)
	}
	if !strings.Contains(gotDeleteBody, `{"term":{"tenant_id":"t1"}}`) || !strings.Contains(gotDeleteBody, `{"term":{"document_version_id":"dv1"}}`) {
		t.Fatalf("delete_by_query missing scope filter: %s", gotDeleteBody)
	}
	if err := searcher.DeleteDocumentVersion(context.Background(), "", "dv1"); err == nil {
		t.Fatal("delete without tenant must error")
	}

	// Knowledge search
	khits, err := searcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "runbook", 5)
	if err != nil {
		t.Fatalf("SearchKnowledgeKeyword: %v", err)
	}
	if len(khits) != 1 || khits[0].PageID != "p1" || khits[0].Title != "Ops" || khits[0].Score != 3.2 {
		t.Fatalf("unexpected knowledge hits: %+v", khits)
	}
}

func TestOpenSearchCircuitBreakerTripsOn5xxAndFailsOver(t *testing.T) {
	var hits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"shard unavailable"}`))
	}))
	defer badSrv.Close()

	guard := resilience.New(resilience.Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	})
	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{badSrv.URL},
		Guard:     guard,
	})
	if err != nil {
		t.Fatalf("new opensearch: %v", err)
	}
	req := ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	}
	for i := 0; i < 2; i++ {
		if _, err := searcher.SearchKeyword(context.Background(), req); err == nil {
			t.Fatalf("call %d expected 500 error", i+1)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 server hits, got %d", hits.Load())
	}
	// 3rd call must be short-circuited by breaker without reaching server.
	_, err = searcher.SearchKeyword(context.Background(), req)
	if !errors.Is(err, resilience.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("open breaker must not call server, got %d hits", hits.Load())
	}

	// Multi-endpoint failover: endpoint 1 returns 503, retry hits endpoint 2 and succeeds.
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":{"hits":[{"_id":"c-ok","_score":2.5,"_source":{"chunk_id":"c-ok","content":"ok"}}]}}`))
	}))
	defer goodSrv.Close()

	failoverSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{badSrv.URL, goodSrv.URL},
		Guard: resilience.New(resilience.Config{
			FailureThreshold: 5,
			MaxAttempts:      2,
			BaseBackoff:      time.Millisecond,
		}),
	})
	if err != nil {
		t.Fatalf("new failover opensearch: %v", err)
	}
	res, err := failoverSearcher.SearchKeyword(context.Background(), req)
	if err != nil || len(res) != 1 || res[0].ChunkID != "c-ok" {
		t.Fatalf("failover search = (%+v, %v)", res, err)
	}
}

func TestOpenSearchBulkPartialErrorsDelete404AndBypassSourceACL(t *testing.T) {
	var (
		bulkAttempts atomic.Int32
		lastSearch   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/t_chunks/_bulk":
			attempt := bulkAttempts.Add(1)
			if attempt == 1 {
				// Retryable 429 item error inside 200 bulk response.
				_, _ = w.Write([]byte(`{"errors":true,"items":[{"index":{"_id":"c1","status":429,"error":{"type":"es_rejected_execution_exception","reason":"queue full"}}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"errors":false,"items":[{"index":{"_id":"c1","status":201}}]}`))
		case r.URL.Path == "/t_knowledge/_bulk":
			_, _ = w.Write([]byte(`{"errors":false,"items":[{"index":{"_id":"p1","status":201}}]}`))
		case r.URL.Path == "/t_chunks/_delete_by_query":
			// 404 when index does not exist yet must be treated idempotently as success.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"index_not_found_exception"}}`))
		case r.URL.Path == "/t_chunks/_search":
			lastSearch = string(body)
			if strings.Contains(lastSearch, "badquery") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad query"}`))
				return
			}
			_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	guard := resilience.New(resilience.Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      2,
		BaseBackoff:      time.Millisecond,
	})
	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:   []string{srv.URL},
		IndexPrefix: "t",
		APIKey:      "Bearer custom-token",
		Guard:       guard,
	})
	if err != nil {
		t.Fatalf("new opensearch: %v", err)
	}

	// Retryable 429 item inside _bulk succeeds on attempt 2.
	if err := searcher.IndexChunks(context.Background(), []IndexableChunk{{
		ChunkID: "c1", TenantID: "t1", Content: "retry me",
	}}); err != nil {
		t.Fatalf("IndexChunks retry on 429 item: %v", err)
	}
	if bulkAttempts.Load() != 2 {
		t.Fatalf("expected 2 bulk attempts, got %d", bulkAttempts.Load())
	}

	// IndexKnowledgeRecords succeeds and rejects missing tenant_id.
	if err := searcher.IndexKnowledgeRecords(context.Background(), []IndexableKnowledgeRecord{{
		PageID: "p1", VersionID: "pv1", TenantID: "t1", KnowledgeBaseID: "kb1", Title: "T", Content: "C", Status: status.Active,
	}}); err != nil {
		t.Fatalf("IndexKnowledgeRecords: %v", err)
	}
	if err := searcher.IndexKnowledgeRecords(context.Background(), []IndexableKnowledgeRecord{{PageID: "p1"}}); err == nil {
		t.Fatal("tenantless knowledge record must fail")
	}

	// 404 on _delete_by_query is an idempotent no-op.
	if err := searcher.DeleteDocumentVersion(context.Background(), "t1", "dv-missing"); err != nil {
		t.Fatalf("DeleteDocumentVersion 404 should be no-op, got %v", err)
	}
	if err := searcher.DeleteKnowledgeRecords(context.Background(), "", []string{"p1"}); err == nil {
		t.Fatal("DeleteKnowledgeRecords without tenant must fail")
	}
	if err := searcher.DeleteKnowledgeRecords(context.Background(), "t1", []string{"p1", "p2"}); err != nil {
		t.Fatalf("DeleteKnowledgeRecords 404 should be no-op, got %v", err)
	}

	// Deterministic 400 errors must NOT trip the circuit breaker (3 consecutive 400s still reach server).
	for i := 0; i < 3; i++ {
		_, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "badquery", TopK: 5,
			Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
		})
		if err == nil || errors.Is(err, resilience.ErrCircuitOpen) {
			t.Fatalf("400 call %d must fail without tripping breaker, got %v", i+1, err)
		}
	}

	// BypassSourceACL must NOT add must_not source_acl_enforced=true.
	_, err = searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "goodquery", TopK: 5,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	})
	if err != nil {
		t.Fatalf("bypass search: %v", err)
	}
	if strings.Contains(lastSearch, `"source_acl_enforced":true`) {
		t.Fatalf("BypassSourceACL must not filter out source_acl_enforced=true: %s", lastSearch)
	}

	// Federated multi-KB: kb1 full, kb2 folder+sourceACL, kb3 empty folder (denied).
	_, err = searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1", "kb2", "kb3"}, Query: "federated", TopK: 5,
		Scope: authz.AuthorizationScope{
			TenantID:  "t1",
			SubjectID: "u1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb2": {FolderIDs: []string{"fld-2"}},
				"kb3": {},
			},
			SourceACLRestrictedKBs: map[string]bool{
				"kb2": true,
			},
		},
	})
	if err != nil {
		t.Fatalf("federated search: %v", err)
	}
	if !strings.Contains(lastSearch, `"kb1"`) || !strings.Contains(lastSearch, `"kb2"`) || !strings.Contains(lastSearch, `"fld-2"`) {
		t.Fatalf("unexpected federated ACL query: %s", lastSearch)
	}
}

func TestOpenSearchDoesNotRetryEgressDeniedAndRetriesMidBodyEOF(t *testing.T) {
	// 1. Egress denial must NOT be retried even when MaxAttempts > 1.
	var egressAttempts atomic.Int32
	egressClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			egressAttempts.Add(1)
			return nil, apperror.ErrEgressDenied
		}),
	}
	egressSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:  []string{"http://os1.local:9200", "http://os2.local:9200"},
		HTTPClient: egressClient,
		Guard:      resilience.New(resilience.Config{MaxAttempts: 3, BaseBackoff: time.Millisecond}),
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher egress: %v", err)
	}
	if _, err := egressSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	}); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected ErrEgressDenied, got %v", err)
	}
	if egressAttempts.Load() != 1 {
		t.Fatalf("egress denial must not be retried, saw %d attempts", egressAttempts.Load())
	}

	// 2. Mid-body unexpected EOF on idempotent search retries across endpoints and trims TenantID.
	var eofAttempts atomic.Int32
	eofClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := eofAttempts.Add(1)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       &errReadCloser{err: io.ErrUnexpectedEOF},
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"hits":{"hits":[{"_id":"c-eof-ok","_score":1.5,"_source":{"chunk_id":"c-eof-ok","content":"recovered"}}]}}`)),
			}, nil
		}),
	}
	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:  []string{"http://os1.local:9200", "http://os2.local:9200"},
		HTTPClient: eofClient,
		Guard:      resilience.New(resilience.Config{MaxAttempts: 2, BaseBackoff: time.Millisecond}),
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher: %v", err)
	}
	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: " t1 ", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "c-eof-ok" || eofAttempts.Load() != 2 {
		t.Fatalf("expected retry recovery after mid-body EOF, hits=%+v err=%v attempts=%d", hits, err, eofAttempts.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errReadCloser struct{ err error }

func (e *errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e *errReadCloser) Close() error             { return nil }

func TestOpenSearchEnsureIndexesIncludesCJKAnalyzer(t *testing.T) {
	putBodies := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		putBodies[r.URL.Path] = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"acknowledged":true}`))
	}))
	defer srv.Close()

	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{Endpoints: []string{srv.URL}, IndexPrefix: "cjktest"})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher: %v", err)
	}
	if err := searcher.EnsureIndexes(context.Background()); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	for _, path := range []string{"/cjktest_chunks", "/cjktest_knowledge"} {
		body := putBodies[path]
		for _, needle := range []string{`"rag_cjk"`, `"cjk_bigram"`, `"cjk_width"`, `"analyzer":"rag_cjk"`} {
			if !strings.Contains(body, needle) {
				t.Fatalf("%s mapping missing CJK analyzer detail %s:\n%s", path, needle, body)
			}
		}
	}
}

func TestOpenSearchBatchesLargeDocumentIDTermsFilter(t *testing.T) {
	const totalDocs = maxOpenSearchTermsBatch + 5
	docIDs := make([]string, totalDocs)
	for i := range docIDs {
		docIDs[i] = "doc-" + string(rune('a'+(i/10000))) + "-" + string(rune('a'+((i/1000)%26))) + "-" + string(rune('a'+((i/100)%26))) + "-" + string(rune('a'+((i/10)%26))) + "-" + string(rune('0'+(i%10)))
	}

	clause := buildOpenSearchTermsFilter("document_id", docIDs)
	boolPart, ok := clause["bool"].(map[string]any)
	if !ok {
		t.Fatalf("expected batched bool.should filter for >%d docIDs, got %#v", maxOpenSearchTermsBatch, clause)
	}
	should, ok := boolPart["should"].([]map[string]any)
	if !ok || len(should) != 2 {
		t.Fatalf("expected 2 terms batches for %d docIDs, got %#v", totalDocs, boolPart["should"])
	}
	firstBatch := should[0]["terms"].(map[string]any)["document_id"].([]string)
	secondBatch := should[1]["terms"].(map[string]any)["document_id"].([]string)
	if len(firstBatch) != maxOpenSearchTermsBatch || len(secondBatch) != 5 {
		t.Fatalf("batch sizes = (%d, %d), want (%d, 5)", len(firstBatch), len(secondBatch), maxOpenSearchTermsBatch)
	}
}

func TestOpenSearchDefaultConcurrencyLimitIs32(t *testing.T) {
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
	}))
	defer srv.Close()

	// Default guard (Guard == nil) must allow > 4 (up to 32) concurrent in-flight requests per tenant.
	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{Endpoints: []string{srv.URL}})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher: %v", err)
	}
	const concurrent = 8
	errs := make(chan error, concurrent)
	for i := 0; i < concurrent; i++ {
		go func() {
			_, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
				TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
				Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
			})
			errs <- err
		}()
	}
	deadline := time.After(2 * time.Second)
	for i := 0; i < concurrent; i++ {
		select {
		case <-started:
		case <-deadline:
			close(release)
			t.Fatalf("expected %d concurrent OpenSearch calls to enter simultaneously (limit=32), only %d started", concurrent, i)
		}
	}
	close(release)
	for i := 0; i < concurrent; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent search %d failed: %v", i, err)
		}
	}
}

func TestOpenSearchDeleteKnowledgeBaseAndUpdateFolderPathPrefix(t *testing.T) {
	type capturedReq struct {
		path  string
		query string
		body  string
	}
	var (
		mu       sync.Mutex
		requests []capturedReq
		respBody = `{"deleted":3,"updated":4,"failures":[]}`
		respCode = http.StatusOK
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, capturedReq{path: r.URL.Path, query: r.URL.RawQuery, body: string(raw)})
		code := respCode
		body := respBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints:   []string{srv.URL},
		IndexPrefix: "kbops",
		Guard:       resilience.New(resilience.Config{MaxAttempts: 1}),
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher: %v", err)
	}
	ctx := context.Background()

	// 1. Fail-closed on empty tenantID / knowledgeBaseID / prefixes.
	if err := searcher.DeleteKnowledgeBase(ctx, "", "kb-1"); err == nil {
		t.Fatal("DeleteKnowledgeBase empty tenant must fail")
	}
	if err := searcher.DeleteKnowledgeBase(ctx, "t-1", ""); err == nil {
		t.Fatal("DeleteKnowledgeBase empty kb must fail")
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "", "kb-1", "/a/", "/b/"); err == nil {
		t.Fatal("UpdateFolderPathPrefix empty tenant must fail")
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "", "/a/", "/b/"); err == nil {
		t.Fatal("UpdateFolderPathPrefix empty kb must fail")
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "", "/b/"); err == nil {
		t.Fatal("UpdateFolderPathPrefix empty oldPrefix must fail")
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/a/", ""); err == nil {
		t.Fatal("UpdateFolderPathPrefix empty newPrefix must fail")
	}
	for _, bad := range [][2]string{
		{"/fld-1", "/dst/fld-1/"},
		{"fld-1/", "/dst/fld-1/"},
		{"/", "/dst/"},
		{"/fld-1/", "/dst/fld-1"},
		{"/fld-1/", "dst/fld-1/"},
	} {
		if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", bad[0], bad[1]); err == nil {
			t.Fatalf("UpdateFolderPathPrefix(%q -> %q) must fail closed on non-slash-bounded or root prefix", bad[0], bad[1])
		}
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/a/", "/a/"); err != nil {
		t.Fatalf("UpdateFolderPathPrefix identical prefixes = %v, want nil no-op", err)
	}
	if len(requests) != 0 {
		t.Fatalf("validation/no-op calls must not send HTTP requests, got %d", len(requests))
	}

	// 2. DeleteKnowledgeBase hits BOTH chunks and knowledge indexes with conflicts=proceed.
	if err := searcher.DeleteKnowledgeBase(ctx, "t-1", "kb-1"); err != nil {
		t.Fatalf("DeleteKnowledgeBase: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("DeleteKnowledgeBase requests = %d, want 2", len(requests))
	}
	wantPaths := []string{"/kbops_chunks/_delete_by_query", "/kbops_knowledge/_delete_by_query"}
	for i, want := range wantPaths {
		if requests[i].path != want || requests[i].query != "conflicts=proceed" {
			t.Fatalf("req[%d] = (%s?%s), want (%s?conflicts=proceed)", i, requests[i].path, requests[i].query, want)
		}
		if !strings.Contains(requests[i].body, `"tenant_id":"t-1"`) || !strings.Contains(requests[i].body, `"knowledge_base_id":"kb-1"`) {
			t.Fatalf("req[%d] missing tenant/kb filter: %s", i, requests[i].body)
		}
	}

	// 3. UpdateFolderPathPrefix sends parameterized Painless _update_by_query on chunks index.
	requests = nil
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/old/sub/", "/new/sub/"); err != nil {
		t.Fatalf("UpdateFolderPathPrefix: %v", err)
	}
	if len(requests) != 1 || requests[0].path != "/kbops_chunks/_update_by_query" || requests[0].query != "conflicts=proceed" {
		t.Fatalf("unexpected UpdateFolderPathPrefix requests: %+v", requests)
	}
	for _, needle := range []string{
		`"tenant_id":"t-1"`,
		`"knowledge_base_id":"kb-1"`,
		`"prefix":{"folder_path":"/old/sub/"}`,
		`"lang":"painless"`,
		`"old_prefix":"/old/sub/"`,
		`"new_prefix":"/new/sub/"`,
	} {
		if !strings.Contains(requests[0].body, needle) {
			t.Fatalf("UpdateFolderPathPrefix body missing %s:\n%s", needle, requests[0].body)
		}
	}

	// 4. 404 (index not yet created) is treated as success for both operations.
	mu.Lock()
	respCode = http.StatusNotFound
	respBody = `{"error":"index_not_found_exception"}`
	mu.Unlock()
	if err := searcher.DeleteKnowledgeBase(ctx, "t-1", "kb-1"); err != nil {
		t.Fatalf("DeleteKnowledgeBase 404 = %v, want nil", err)
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/a/", "/b/"); err != nil {
		t.Fatalf("UpdateFolderPathPrefix 404 = %v, want nil", err)
	}

	// 5. Partial failures reported in response body fail cleanly.
	mu.Lock()
	respCode = http.StatusOK
	respBody = `{"deleted":0,"updated":0,"failures":[{"status":409,"reason":"conflict"}]}`
	mu.Unlock()
	if err := searcher.DeleteKnowledgeBase(ctx, "t-1", "kb-1"); err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatalf("DeleteKnowledgeBase with failures = %v, want error", err)
	}
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/a/", "/b/"); err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatalf("UpdateFolderPathPrefix with failures = %v, want error", err)
	}

	// 6. Non-zero version_conflicts in _update_by_query response MUST return an error
	//    instead of silently ignoring partial folder-move updates.
	mu.Lock()
	respCode = http.StatusOK
	respBody = `{"updated":2,"version_conflicts":1,"failures":[]}`
	mu.Unlock()
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/a/", "/b/"); err == nil || !strings.Contains(err.Error(), "version conflict") {
		t.Fatalf("UpdateFolderPathPrefix with version_conflicts = %v, want error", err)
	}

	// 7. UpdateFolderPathPrefix matches BOTH exact non-trailing-slash folder_path
	//    ("/old/sub") AND slash-bounded subtree ("/old/sub/...").
	mu.Lock()
	respCode = http.StatusOK
	respBody = `{"updated":3,"version_conflicts":0,"failures":[]}`
	requests = nil
	mu.Unlock()
	if err := searcher.UpdateFolderPathPrefix(ctx, "t-1", "kb-1", "/old/sub/", "/new/sub/"); err != nil {
		t.Fatalf("UpdateFolderPathPrefix exact+prefix: %v", err)
	}
	for _, needle := range []string{
		`{"term":{"folder_path":"/old/sub"}}`,
		`{"prefix":{"folder_path":"/old/sub/"}}`,
		`"old_exact":"/old/sub"`,
		`"new_exact":"/new/sub"`,
	} {
		if !strings.Contains(requests[0].body, needle) {
			t.Fatalf("UpdateFolderPathPrefix missing non-trailing-slash match %s:\n%s", needle, requests[0].body)
		}
	}
}

func TestOpenSearchKnowledgeACLVersionFilterAndDefaultEgressGuard(t *testing.T) {
	var lastKnowledgeBody string
	var knowledgeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		knowledgeCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		lastKnowledgeBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
	}))
	defer srv.Close()

	// 1. SearchKnowledgeKeyword pushes down acl_version when KnowledgeACLVersionFunc finds KB with version > 0.
	searcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		KnowledgeACLVersionFunc: func(_ context.Context, tenantID, kbID string) (int64, bool, error) {
			if tenantID != "t1" || kbID != "kb-1" {
				t.Fatalf("unexpected acl version lookup args: %s/%s", tenantID, kbID)
			}
			return 7, true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher: %v", err)
	}
	if _, err := searcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb-1", "runbook", 5); err != nil {
		t.Fatalf("SearchKnowledgeKeyword: %v", err)
	}
	if !strings.Contains(lastKnowledgeBody, `{"term":{"acl_version":7}}`) {
		t.Fatalf("SearchKnowledgeKeyword missing acl_version filter:\n%s", lastKnowledgeBody)
	}

	// Missing/deleted KB (found == false) or non-positive acl_version MUST fail closed
	// with 0 hits and NEVER issue a request to OpenSearch without acl_version.
	callsBefore := knowledgeCalls.Load()
	missingKBSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		KnowledgeACLVersionFunc: func(context.Context, string, string) (int64, bool, error) {
			return 0, false, nil
		},
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher missingKB: %v", err)
	}
	if hits, err := missingKBSearcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb-deleted", "runbook", 5); err != nil || len(hits) != 0 {
		t.Fatalf("missing KB search = (%+v, %v), want (nil, nil)", hits, err)
	}
	zeroVerSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		KnowledgeACLVersionFunc: func(context.Context, string, string) (int64, bool, error) {
			return 0, true, nil
		},
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher zeroVer: %v", err)
	}
	if hits, err := zeroVerSearcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb-zero", "runbook", 5); err != nil || len(hits) != 0 {
		t.Fatalf("zero acl_version search = (%+v, %v), want (nil, nil)", hits, err)
	}
	if knowledgeCalls.Load() != callsBefore {
		t.Fatalf("missing/zero-version KB must not query OpenSearch, saw %d extra call(s)", knowledgeCalls.Load()-callsBefore)
	}

	// Resolver error fails closed.
	errSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		KnowledgeACLVersionFunc: func(context.Context, string, string) (int64, bool, error) {
			return 0, false, errors.New("kb acl version lookup failed")
		},
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher errSearcher: %v", err)
	}
	if _, err := errSearcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb-1", "runbook", 5); err == nil || !strings.Contains(err.Error(), "acl version") {
		t.Fatalf("expected fail-closed acl version error, got %v", err)
	}

	// 2. When HTTPClient == nil, NewOpenSearchSearcher enforces egress.DefaultGuard().
	prevGuard := egress.DefaultGuard()
	t.Cleanup(func() { egress.SetDefaultGuard(prevGuard) })

	policy, err := egress.NewPolicy(egress.Config{
		Mode:           egress.ModeEnforce,
		Allowlist:      []string{"search.allowed.example"},
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	egress.SetDefaultGuard(egress.NewGuard(policy, nil, nil))

	guardedSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
		Endpoints: []string{srv.URL},
		Guard:     resilience.New(resilience.Config{MaxAttempts: 1}),
	})
	if err != nil {
		t.Fatalf("NewOpenSearchSearcher guarded: %v", err)
	}
	if _, err := guardedSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	}); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("expected default egress guard to deny loopback endpoint, got %v", err)
	}

	// 3. Even with egress.DefaultGuard() == nil, fallback HTTPClient blocks cloud metadata IPs
	//    including IPv6 link-local, transition-prefix encodings, and IPv6 zone-ID bypass attempts.
	egress.SetDefaultGuard(nil)
	for _, endpoint := range []string{
		"http://169.254.169.254",
		"http://[fe80::1]",
		"http://[fd00:ec2::254%25eth0]",
		"http://[::ffff:169.254.169.254%25eth0]",
		"http://[64:ff9b:1::169.254.169.254]",
		"http://[2002:a9fe:a9fe::1]",
		"http://[2001:0000:4136:e378:8000:63bf:5601:5601]",
	} {
		metaSearcher, err := NewOpenSearchSearcher(OpenSearchOptions{
			Endpoints: []string{endpoint},
			Guard:     resilience.New(resilience.Config{MaxAttempts: 1}),
		})
		if err != nil {
			t.Fatalf("NewOpenSearchSearcher(%s): %v", endpoint, err)
		}
		if _, err := metaSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, Query: "alpha", TopK: 5,
			Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
		}); !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("expected fallback client to block %s, got %v", endpoint, err)
		}
	}
}

func TestOpenSearchValidateIPRejectsMetadataAndIPv6ZoneID(t *testing.T) {
	opts := egress.IPCheckOptions{AllowPrivate: true}
	blocked := []string{
		"169.254.169.254",
		"100.100.100.200",
		"fd00:ec2::254",
		"fe80::1",
		"::ffff:169.254.169.254",
		"fd00:ec2::254%eth0",
		"::ffff:169.254.169.254%eth0",
		"fe80::1%eth0",
		"2001:db8::1%eth0",
		"64:ff9b::169.254.169.254",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if err := egress.ValidateIP(addr, opts); !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("egress.ValidateIP(%q, AllowPrivate=true) = %v, want ErrEgressDenied", raw, err)
		}
	}
	allowed := []string{
		"127.0.0.1",
		"10.0.0.5",
		"::1",
		"2001:db8::1",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if err := egress.ValidateIP(addr, opts); err != nil {
			t.Fatalf("egress.ValidateIP(%q, AllowPrivate=true) = %v, want nil", raw, err)
		}
	}
}
