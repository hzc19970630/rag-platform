package datasource

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
)

type stubHoldGuard struct {
	held map[string]ingestion.LegalHoldMatch
}

func (g *stubHoldGuard) CheckDocumentHold(_ context.Context, _, _, documentID string, _ []string) (*ingestion.LegalHoldMatch, error) {
	if match, ok := g.held[documentID]; ok {
		return &match, nil
	}
	return nil, nil
}

func (g *stubHoldGuard) BatchHeldDocumentIDs(_ context.Context, _ string, docs []models.Document) (map[string]ingestion.LegalHoldMatch, error) {
	out := make(map[string]ingestion.LegalHoldMatch)
	for _, doc := range docs {
		if match, ok := g.held[doc.ID]; ok {
			out[doc.ID] = match
		}
	}
	return out, nil
}

func (g *stubHoldGuard) RecordBlockedDeletion(context.Context, string, string, string, string, string, string, string, string, ingestion.LegalHoldMatch, string) {
}

func (g *stubHoldGuard) RecordBlockedDeletions(context.Context, string, []ingestion.BlockedDeletionRecord) {
}

func (g *stubHoldGuard) ResolveRetention(context.Context, string, string) (int, string, error) {
	return 30, "delete", nil
}

func (g *stubHoldGuard) ListAutoExpirePolicies(context.Context) ([]ingestion.AutoExpireRule, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// S3 Connector Tests
// ---------------------------------------------------------------------------

func TestS3ConnectorNormalizeAndCredentials(t *testing.T) {
	port := S3Connector{}
	if port.Type() != TypeS3 {
		t.Fatalf("type = %q", port.Type())
	}

	// Reject invalid configs.
	invalidConfigs := []ConnectorConfig{
		{},
		{S3: &S3ConnectorConfig{Endpoint: "", Bucket: "archive"}},
		{S3: &S3ConnectorConfig{Endpoint: "minio:9000", Bucket: ""}},
		{S3: &S3ConnectorConfig{Endpoint: "https://user:pass@minio:9000", Bucket: "archive"}},
		{S3: &S3ConnectorConfig{Endpoint: "ftp://minio:9000", Bucket: "archive"}},
		{S3: &S3ConnectorConfig{Endpoint: "http://minio:9000", Bucket: "bad/bucket"}},
	}
	for _, cfg := range invalidConfigs {
		if _, err := port.NormalizeConfig(cfg, 1000); err == nil {
			t.Fatalf("expected invalid S3 config to fail: %+v", cfg)
		}
	}

	// Valid config normalization + defaults.
	norm, err := port.NormalizeConfig(ConnectorConfig{
		S3: &S3ConnectorConfig{
			Endpoint:          "  http://minio.internal:9000/  ",
			Bucket:            "  compliance-archive  ",
			Prefix:            "/policies/",
			IncludeExtensions: []string{"PDF", ".md", "md"},
			ExcludePrefixes:   []string{"/tmp/", "tmp/"},
		},
	}, 1000)
	if err != nil {
		t.Fatalf("normalize valid s3 config: %v", err)
	}
	if norm.S3.Region != "us-east-1" || norm.S3.Bucket != "compliance-archive" || norm.S3.Prefix != "policies/" {
		t.Fatalf("unexpected normalized S3 config: %+v", norm.S3)
	}
	if norm.S3.UseTLS {
		t.Fatalf("http endpoint must default useTls to false: %+v", norm.S3.UseTLS)
	}
	if norm.S3.SkipUnsupportedFiles == nil || !*norm.S3.SkipUnsupportedFiles {
		t.Fatalf("skipUnsupportedFiles must default to true")
	}
	if len(norm.S3.IncludeExtensions) != 2 {
		t.Fatalf("expected deduplicated extensions, got %v", norm.S3.IncludeExtensions)
	}

	// Credential validation.
	if err := port.ValidateCredential(nil); err != nil {
		t.Fatalf("nil credential should be allowed: %v", err)
	}
	if err := port.ValidateCredential(&Credentials{Type: CredS3Static, AccessKey: "ak", SecretKey: "sk"}); err != nil {
		t.Fatalf("valid s3_static credential rejected: %v", err)
	}
	for _, bad := range []*Credentials{
		{Type: CredBearer, Token: "t"},
		{Type: CredBasic, Username: "u", Password: "p"},
		{Type: CredS3Static, AccessKey: "ak"},
		{Type: CredS3Static, SecretKey: "sk"},
	} {
		if err := port.ValidateCredential(bad); err == nil {
			t.Fatalf("expected credential %+v to be rejected", bad)
		}
	}
}

func TestS3ConnectorFetchManifestFileAndTestConnection(t *testing.T) {
	objects := map[string]string{
		"policies/aml.md":    "# AML Policy\nUpdated 2026.",
		"policies/kyc.txt":   "KYC review guidelines",
		"policies/tmp/a.md":  "excluded by prefix",
		"policies/raw.bin":   "unsupported binary",
		"policies/notes.csv": "ignored by ext filter",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.TrimSuffix(r.URL.Path, "/") == "/archive":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/archive" && r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>archive</Name><IsTruncated>false</IsTruncated>`)
			for _, key := range []string{"policies/aml.md", "policies/kyc.txt", "policies/tmp/a.md", "policies/raw.bin", "policies/notes.csv"} {
				body := objects[key]
				fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>2026-12-01T00:00:00.000Z</LastModified><ETag>"etag-%s"</ETag><Size>%d</Size></Contents>`, key, strings.ReplaceAll(key, "/", "_"), len(body))
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = w.Write([]byte(b.String()))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/archive/"):
			key := strings.TrimPrefix(r.URL.Path, "/archive/")
			body, ok := objects[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Last-Modified", "Mon, 01 Dec 2026 00:00:00 GMT")
			w.Header().Set("ETag", `"etag-obj"`)
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	port := S3Connector{}
	cfg, err := port.NormalizeConfig(ConnectorConfig{
		MaxItemsPerRun: 100,
		S3: &S3ConnectorConfig{
			Endpoint:          server.URL,
			Region:            "us-east-1",
			Bucket:            "archive",
			Prefix:            "policies/",
			UseTLS:            false,
			ForcePathStyle:    true,
			ExcludePrefixes:   []string{"policies/tmp/"},
			IncludeExtensions: []string{".md", ".txt"},
		},
	}, 500)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	cred := &Credentials{Type: CredS3Static, AccessKey: "minioadmin", SecretKey: "minioadmin"}
	fetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: true})

	// TestConnection succeeds (probes bucket + up to 5 sample keys).
	res, err := port.TestConnection(context.Background(), fetcher, "conn-s3", cfg, cred)
	if err != nil || !res.OK || res.SampleCount != 5 {
		t.Fatalf("TestConnection = %+v, err=%v", res, err)
	}

	// FetchManifest returns only aml.md and kyc.txt (excluded tmp/ and raw.bin and notes.csv).
	manifest, hash, err := port.FetchManifest(context.Background(), fetcher, "conn-s3", cfg, cred)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if len(manifest.Items) != 2 || hash == "" {
		t.Fatalf("unexpected manifest: %+v hash=%q", manifest.Items, hash)
	}

	// FetchFile downloads content and computes sha256.
	file, err := port.FetchFile(context.Background(), fetcher, "conn-s3", cfg, manifest.Items[0], cred)
	if err != nil {
		t.Fatalf("FetchFile: %v", err)
	}
	if string(file.Content) != objects[manifest.Items[0].ExternalID] || len(file.ContentHash) != 64 {
		t.Fatalf("unexpected file: %q hash=%q", string(file.Content), file.ContentHash)
	}

	// SSRF guard rejects private IP when AllowPrivateNetworks is false.
	strictFetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: false})
	resBlocked, err := port.TestConnection(context.Background(), strictFetcher, "conn-s3", cfg, cred)
	if err != nil {
		t.Fatalf("TestConnection should report connectivity failure in result, not transport panic: %v", err)
	}
	if resBlocked.OK {
		t.Fatalf("private loopback S3 endpoint must be blocked by SSRF guard: %+v", resBlocked)
	}
}

// ---------------------------------------------------------------------------
// Enterprise DMS Connector Tests
// ---------------------------------------------------------------------------

func TestEnterpriseDMSPresetsAndPagination(t *testing.T) {
	port := EnterpriseDMSConnector{}
	if port.Type() != TypeEnterpriseDMS {
		t.Fatalf("type = %q", port.Type())
	}

	// All 4 presets normalize cleanly.
	for _, preset := range []string{"generic_rest", "weaver_oa", "landray_oa", "documentum_rest"} {
		cfg, err := port.NormalizeConfig(ConnectorConfig{
			EnterpriseDMS: &EnterpriseDMSConfig{
				Preset:  preset,
				BaseURL: "https://dms.corp.internal",
			},
		}, 1000)
		if err != nil {
			t.Fatalf("preset %q failed normalization: %v", preset, err)
		}
		if cfg.EnterpriseDMS.ListPath == "" || cfg.EnterpriseDMS.PaginationMode == "" {
			t.Fatalf("preset %q missing defaults: %+v", preset, cfg.EnterpriseDMS)
		}
	}

	// Reject unknown preset and unsafe header credentials.
	if _, err := port.NormalizeConfig(ConnectorConfig{EnterpriseDMS: &EnterpriseDMSConfig{Preset: "unknown", BaseURL: "https://dms.corp.internal"}}, 1000); err == nil {
		t.Fatal("unknown preset must be rejected")
	}
	if err := port.ValidateCredential(&Credentials{Type: CredS3Static, AccessKey: "a", SecretKey: "b"}); err == nil {
		t.Fatal("s3_static must be rejected for enterprise_dms")
	}
	if err := port.ValidateCredential(&Credentials{Type: CredHeader, HeaderName: "Host", Token: "evil"}); err == nil {
		t.Fatal("reserved Host header must be rejected")
	}
	if err := port.ValidateCredential(&Credentials{Type: CredHeader, HeaderName: "X-API-Key", Token: "k-123"}); err != nil {
		t.Fatalf("valid header credential rejected: %v", err)
	}

	// Cursor pagination across 2 pages + X-API-Key + explicit deleted flag + downloadUrlTemplate.
	var receivedAPIKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAPIKey = r.Header.Get("X-API-Key")
		if receivedAPIKey != "oa-secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/doc/list":
			cursor := r.URL.Query().Get("cursor")
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"nextCursor": "p2",
						"hasMore":    true,
						"records": []map[string]any{
							{"docId": "oa-1", "fileName": "合规制度.md", "modifyTime": "2026-12-01T00:00:00Z", "deleted": false},
						},
					},
				})
			} else if cursor == "p2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"nextCursor": "",
						"hasMore":    false,
						"records": []map[string]any{
							{"docId": "oa-2", "fileName": "风控手册.txt", "modifyTime": "2026-12-02T00:00:00Z", "deleted": false},
							{"docId": "oa-old", "fileName": "旧制度.txt", "modifyTime": "2026-12-03T00:00:00Z", "deleted": true},
						},
					},
				})
			}
		case "/api/doc/download/oa-1":
			_, _ = w.Write([]byte("# 合规制度正文"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := port.NormalizeConfig(ConnectorConfig{
		MaxItemsPerRun: 100,
		EnterpriseDMS: &EnterpriseDMSConfig{
			Preset:              "weaver_oa",
			BaseURL:             server.URL,
			ListPath:            "/api/doc/list",
			DownloadURLTemplate: "/api/doc/download/{id}",
			ExtraHeaders:        map[string]string{"X-App-Id": "bank-internal"},
		},
	}, 500)
	if err != nil {
		t.Fatalf("normalize weaver_oa: %v", err)
	}
	cred := &Credentials{Type: CredHeader, HeaderName: "X-API-Key", Token: "oa-secret-key"}
	fetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: true})

	testRes, err := port.TestConnection(context.Background(), fetcher, "conn-dms", cfg, cred)
	if err != nil || !testRes.OK || testRes.SampleCount != 1 {
		t.Fatalf("TestConnection = %+v err=%v", testRes, err)
	}

	manifest, _, err := port.FetchManifest(context.Background(), fetcher, "conn-dms", cfg, cred)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if len(manifest.Items) != 3 {
		t.Fatalf("expected 3 items across 2 pages, got %d: %+v", len(manifest.Items), manifest.Items)
	}
	if !manifest.Items[2].Deleted || manifest.Items[2].ExternalID != "oa-old" {
		t.Fatalf("third item must carry explicit deleted=true: %+v", manifest.Items[2])
	}

	file, err := port.FetchFile(context.Background(), fetcher, "conn-dms", cfg, manifest.Items[0], cred)
	if err != nil {
		t.Fatalf("FetchFile: %v", err)
	}
	if string(file.Content) != "# 合规制度正文" {
		t.Fatalf("unexpected downloaded content: %q", string(file.Content))
	}

	// Cross-origin download must NOT leak X-API-Key or ExtraHeaders.
	var leakedHeader, leakedExtra string
	otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedHeader = r.Header.Get("X-API-Key")
		leakedExtra = r.Header.Get("X-App-Id")
		_, _ = w.Write([]byte("public file"))
	}))
	defer otherOrigin.Close()
	if _, err := port.FetchFile(context.Background(), fetcher, "conn-dms", cfg, ManifestItem{
		ExternalID: "ext", URL: otherOrigin.URL + "/pub.txt", Path: "pub.txt",
	}, cred); err != nil {
		t.Fatalf("cross-origin FetchFile: %v", err)
	}
	if leakedHeader != "" || leakedExtra != "" {
		t.Fatalf("headers leaked to cross-origin host: apiKey=%q extra=%q", leakedHeader, leakedExtra)
	}
}

func TestEnterpriseDMSCursorLoopGuardAndPagePagination(t *testing.T) {
	port := EnterpriseDMSConnector{}
	calls := 0
	loopServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":      []map[string]any{{"id": fmt.Sprintf("doc-%d", calls), "title": "a.txt", "downloadUrl": "/a.txt"}},
			"nextCursor": "stuck-cursor",
		})
	}))
	defer loopServer.Close()

	cfg, err := port.NormalizeConfig(ConnectorConfig{
		EnterpriseDMS: &EnterpriseDMSConfig{
			Preset:   "generic_rest",
			BaseURL:  loopServer.URL,
			ListPath: "/items",
			MaxPages: 10,
		},
	}, 500)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	fetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: true})
	_, _, err = port.FetchManifest(context.Background(), fetcher, "conn-loop", cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "cursor loop") {
		t.Fatalf("cursor loop must fail fast with loop error, got err=%v", err)
	}
	if calls != 2 {
		t.Fatalf("cursor loop guard failed: calls=%d, want 2", calls)
	}

	// Page pagination (landray_oa).
	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("pageno")
		if page == "1" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"hasNext": true,
					"list": []map[string]any{
						{"fdId": "l-1", "fdFileName": "a.md", "downloadUrl": "/a.md"},
						{"fdId": "l-2", "fdFileName": "b.md", "downloadUrl": "/b.md"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"hasNext": false,
				"list": []map[string]any{
					{"fdId": "l-3", "fdFileName": "c.md", "downloadUrl": "/c.md"},
				},
			},
		})
	}))
	defer pageServer.Close()

	pageCfg, err := port.NormalizeConfig(ConnectorConfig{
		EnterpriseDMS: &EnterpriseDMSConfig{
			Preset:   "landray_oa",
			BaseURL:  pageServer.URL,
			ListPath: "/api/landray",
			PageSize: 2,
		},
	}, 500)
	if err != nil {
		t.Fatalf("normalize landray_oa: %v", err)
	}
	manifest, _, err := port.FetchManifest(context.Background(), fetcher, "conn-page", pageCfg, nil)
	if err != nil {
		t.Fatalf("page pagination: %v", err)
	}
	if len(manifest.Items) != 3 {
		t.Fatalf("expected 3 items across 2 pages, got %d", len(manifest.Items))
	}
}

// ---------------------------------------------------------------------------
// WebDAV Connector Tests
// ---------------------------------------------------------------------------

func TestWebDAVConnectorBFSAndCycleProtection(t *testing.T) {
	port := WebDAVConnector{}
	if port.Type() != TypeWebDAV {
		t.Fatalf("type = %q", port.Type())
	}

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("davuser:davpass"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == "PROPFIND" {
			depth := r.Header.Get("Depth")
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "/dav/":
				if depth == "0" {
					_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response></d:multistatus>`))
					return
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/root.txt</d:href><d:propstat><d:prop><d:getetag>"e1"</d:getetag><d:getlastmodified>Mon, 01 Dec 2026 00:00:00 GMT</d:getlastmodified><d:getcontentlength>12</d:getcontentlength></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/skip.bin</d:href><d:propstat><d:prop><d:getetag>"e2"</d:getetag><d:getcontentlength>10</d:getcontentlength></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/trash/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav2/sibling-escape.txt</d:href><d:propstat><d:prop><d:getetag>"e8"</d:getetag><d:getcontentlength>10</d:getcontentlength></d:prop></d:propstat></d:response>
  <d:response><d:href>/other/parent-escape.md</d:href><d:propstat><d:prop><d:getetag>"e9"</d:getetag><d:getcontentlength>10</d:getcontentlength></d:prop></d:propstat></d:response>
</d:multistatus>`))
			case "/dav/sub/":
				// Includes a symlink cycle back to /dav/ to verify visitedDirs guard.
				_, _ = w.Write([]byte(`<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/sub/nested.md</d:href><d:propstat><d:prop><d:getetag>"e3"</d:getetag><d:getlastmodified>Tue, 02 Dec 2026 00:00:00 GMT</d:getlastmodified><d:getcontentlength>15</d:getcontentlength></d:prop></d:propstat></d:response>
</d:multistatus>`))
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/dav/sub/nested.md" {
			_, _ = w.Write([]byte("# Nested WebDAV"))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	cfg, err := port.NormalizeConfig(ConnectorConfig{
		WebDAV: &WebDAVConfig{
			BaseURL:         server.URL,
			RootPath:        "/dav/",
			MaxDepth:        4,
			ExcludePrefixes: []string{"trash/"},
		},
	}, 500)
	if err != nil {
		t.Fatalf("normalize webdav: %v", err)
	}
	cred := &Credentials{Type: CredBasic, Username: "davuser", Password: "davpass"}
	fetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: true})

	testRes, err := port.TestConnection(context.Background(), fetcher, "conn-dav", cfg, cred)
	if err != nil || !testRes.OK {
		t.Fatalf("webdav TestConnection = %+v err=%v", testRes, err)
	}

	manifest, _, err := port.FetchManifest(context.Background(), fetcher, "conn-dav", cfg, cred)
	if err != nil {
		t.Fatalf("webdav FetchManifest: %v", err)
	}
	if len(manifest.Items) != 2 {
		t.Fatalf("expected 2 supported files (root.txt, sub/nested.md), got %d: %+v", len(manifest.Items), manifest.Items)
	}
	var nested ManifestItem
	for _, it := range manifest.Items {
		if strings.HasSuffix(it.Path, "nested.md") {
			nested = it
		}
	}
	if nested.ExternalID == "" || !strings.Contains(nested.Version, "e3|") {
		t.Fatalf("unexpected nested item: %+v", nested)
	}
	file, err := port.FetchFile(context.Background(), fetcher, "conn-dav", cfg, nested, cred)
	if err != nil || string(file.Content) != "# Nested WebDAV" {
		t.Fatalf("webdav FetchFile: %q err=%v", string(file.Content), err)
	}
}

// ---------------------------------------------------------------------------
// Service, TargetFolder, Test Endpoint, Explicit Deleted, and Legal Hold Tests
// ---------------------------------------------------------------------------

func TestConnectorTargetFolderTestAndLegalHoldResilientTombstone(t *testing.T) {
	service, db := newDSFixture(t)
	ctx := context.Background()
	if err := db.AutoMigrate(&models.Folder{}); err != nil {
		t.Fatalf("migrate folder table: %v", err)
	}
	now := time.Now()
	if err := db.Create(&models.Folder{
		ID: "fld-compliance", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Name: "Compliance", Path: "/Compliance", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed folder: %v", err)
	}

	var items []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/docs":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/files/held.md":
			_, _ = w.Write([]byte("held policy document"))
		case "/files/normal.md":
			_, _ = w.Write([]byte("normal policy document"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Reject nonexistent targetFolderId.
	if _, err := service.Connectors().Create(ctx, dsOwner(), "kb-a", CreateConnectorInput{
		Name: "bad-folder",
		Type: TypeEnterpriseDMS,
		Config: ConnectorConfig{
			TargetFolderID: "fld-does-not-exist",
			EnterpriseDMS:  &EnterpriseDMSConfig{BaseURL: server.URL, ListPath: "/api/docs"},
		},
	}); err == nil {
		t.Fatal("nonexistent targetFolderId must be rejected")
	}

	// Create Enterprise DMS connector bound to fld-compliance.
	created, err := service.Connectors().Create(ctx, dsOwner(), "kb-a", CreateConnectorInput{
		Name: "dms-compliance",
		Type: TypeEnterpriseDMS,
		Config: ConnectorConfig{
			TargetFolderID: "fld-compliance",
			EnterpriseDMS:  &EnterpriseDMSConfig{BaseURL: server.URL, ListPath: "/api/docs"},
		},
		Credential: &CredentialInput{Type: CredHeader, HeaderName: "X-API-Key", Token: "secret-k"},
	})
	if err != nil {
		t.Fatalf("create dms connector: %v", err)
	}
	if created.Config.TargetFolderID != "fld-compliance" || !created.HasCredential {
		t.Fatalf("unexpected created connector: %+v", created)
	}

	// Viewer cannot call Test; Owner succeeds and emits audit event.
	if _, err := service.Connectors().Test(ctx, dsViewer(), created.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer Test = %v, want forbidden", err)
	}
	items = []map[string]any{
		{"id": "doc-held", "title": "held.md", "downloadUrl": "/files/held.md", "updatedAt": "2026-12-01T00:00:00Z"},
		{"id": "doc-normal", "title": "normal.md", "downloadUrl": "/files/normal.md", "updatedAt": "2026-12-01T00:00:00Z"},
	}
	testRes, err := service.Connectors().Test(ctx, dsOwner(), created.ID)
	if err != nil || !testRes.OK || testRes.SampleCount != 2 {
		t.Fatalf("owner Test = %+v err=%v", testRes, err)
	}

	// Wire real ingestion service + B32 LegalHoldGuard and run Worker syncs.
	cipher, _ := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	authzService, _ := authz.NewService(authz.NewPostgresStores(db))
	objects := &dsObjects{data: map[string][]byte{}}
	ingester := ingestion.NewService(db, authzService, objects, nil, 1<<20, 30, ingestion.Quota{})
	holdGuard := &stubHoldGuard{held: map[string]ingestion.LegalHoldMatch{}}
	ingester.SetLegalHoldGuard(holdGuard)
	worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)

	// Run 1: both items ingested into fld-compliance.
	run1 := seedWorkerRun(t, db, "run-b7b-1", created.ID, StatusPending)
	if err := worker.Process(ctx, run1); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	r1 := loadRun(t, db, "run-b7b-1")
	if r1.Status != StatusSucceeded || r1.ItemsCreated != 2 || r1.ItemsFailed != 0 {
		t.Fatalf("run 1 status = %+v", r1)
	}
	heldDocID := stableDocumentID(created.ID, "doc-held")
	normalDocID := stableDocumentID(created.ID, "doc-normal")
	var heldDoc models.Document
	if err := db.First(&heldDoc, "id = ?", heldDocID).Error; err != nil {
		t.Fatalf("load held doc: %v", err)
	}
	if heldDoc.FolderID != "fld-compliance" {
		t.Fatalf("synced document must inherit targetFolderId, got %q", heldDoc.FolderID)
	}

	// Place a B32 Legal Hold on heldDocID, then mark doc-held as explicit deleted=true
	// and remove doc-normal from the feed altogether.
	holdGuard.held[heldDocID] = ingestion.LegalHoldMatch{HoldID: "lh-1", CaseNumber: "CASE-2026-01"}
	items = []map[string]any{
		{"id": "doc-held", "title": "held.md", "downloadUrl": "/files/held.md", "updatedAt": "2026-12-02T00:00:00Z", "deleted": true},
	}

	run2 := seedWorkerRun(t, db, "run-b7b-2", created.ID, StatusPending)
	if err := worker.Process(ctx, run2); err != nil {
		t.Fatalf("run 2 must not fail fatally on legal hold: %v", err)
	}
	r2 := loadRun(t, db, "run-b7b-2")
	if r2.Status != StatusPartial || r2.ItemsDeleted != 1 || r2.ItemsFailed != 1 {
		t.Fatalf("run 2 should be PARTIAL (1 deleted, 1 held failure), got %+v", r2)
	}
	if !strings.Contains(r2.ErrorSummary, "legal_hold_active") {
		t.Fatalf("run 2 error summary should explain legal hold: %q", r2.ErrorSummary)
	}

	// Verify held document & mapping stayed ACTIVE, while normal document & mapping were TOMBSTONED.
	var heldItem, normalItem models.ConnectorItem
	_ = db.First(&heldItem, "connector_id = ? AND external_id = ?", created.ID, "doc-held")
	_ = db.First(&normalItem, "connector_id = ? AND external_id = ?", created.ID, "doc-normal")
	if heldItem.Status != ItemActive {
		t.Fatalf("held connector item must stay ACTIVE, got %q", heldItem.Status)
	}
	if normalItem.Status != ItemTombstoned {
		t.Fatalf("non-held connector item must be TOMBSTONED, got %q", normalItem.Status)
	}
	var normalDoc models.Document
	_ = db.First(&heldDoc, "id = ?", heldDocID)
	_ = db.First(&normalDoc, "id = ?", normalDocID)
	if heldDoc.DeletedAt != nil {
		t.Fatal("held document must not be soft-deleted")
	}
	if normalDoc.DeletedAt == nil {
		t.Fatal("non-held document must be soft-deleted")
	}

	// If targetFolderId is deleted before a sync run, worker fails terminally instead of retrying FK errors.
	if err := db.Delete(&models.Folder{}, "id = ?", "fld-compliance").Error; err != nil {
		t.Fatalf("delete folder: %v", err)
	}
	run3 := seedWorkerRun(t, db, "run-b7b-3", created.ID, StatusPending)
	if err := worker.Process(ctx, run3); err != nil {
		t.Fatalf("deleted target folder should fail terminally, got err=%v", err)
	}
	r3 := loadRun(t, db, "run-b7b-3")
	if r3.Status != StatusFailed || !strings.Contains(r3.ErrorSummary, "target folder no longer exists") {
		t.Fatalf("expected terminal missing-folder failure, got %+v", r3)
	}
}

func TestTruncatedManifestsMarkedAcrossConnectorsAndSkipTombstoning(t *testing.T) {
	ctx := context.Background()
	fetcher := NewFetcher(FetchOptions{AllowPrivateNetworks: true})

	// 1. S3 marks Truncated=true when scanned > maxScanned.
	t.Run("s3 scan cap marks truncated", func(t *testing.T) {
		origMult, origMin := s3MaxScannedMultiplier, s3MinMaxScanned
		s3MaxScannedMultiplier, s3MinMaxScanned = 1, 2
		t.Cleanup(func() {
			s3MaxScannedMultiplier, s3MinMaxScanned = origMult, origMin
		})
		s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>archive</Name><IsTruncated>false</IsTruncated>` +
				`<Contents><Key>a.md</Key><LastModified>2026-12-01T00:00:00.000Z</LastModified><ETag>"e1"</ETag><Size>5</Size></Contents>` +
				`<Contents><Key>b.bin</Key><LastModified>2026-12-01T00:00:00.000Z</LastModified><ETag>"e2"</ETag><Size>5</Size></Contents>` +
				`<Contents><Key>c.md</Key><LastModified>2026-12-01T00:00:00.000Z</LastModified><ETag>"e3"</ETag><Size>5</Size></Contents>` +
				`</ListBucketResult>`))
		}))
		defer s3Server.Close()
		port := S3Connector{}
		cfg, err := port.NormalizeConfig(ConnectorConfig{
			MaxItemsPerRun: 2,
			S3:             &S3ConnectorConfig{Endpoint: s3Server.URL, Bucket: "archive", ForcePathStyle: true},
		}, 100)
		if err != nil {
			t.Fatalf("normalize s3: %v", err)
		}
		manifest, _, err := port.FetchManifest(ctx, fetcher, "conn-s3-trunc", cfg, nil)
		if err != nil {
			t.Fatalf("s3 FetchManifest: %v", err)
		}
		if !manifest.Truncated {
			t.Fatalf("expected S3 manifest.Truncated=true when scanned > maxScanned, got %+v", manifest)
		}
	})

	// 2. WebDAV marks Truncated=true on maxDepth and maxDirs caps.
	t.Run("webdav depth and dir caps mark truncated", func(t *testing.T) {
		davServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "/dav/":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` +
					`<d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>` +
					`<d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>` +
					`<d:response><d:href>/dav/a.md</d:href><d:propstat><d:prop><d:getetag>"1"</d:getetag><d:getcontentlength>3</d:getcontentlength></d:prop></d:propstat></d:response>` +
					`</d:multistatus>`))
			case "/dav/sub/":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` +
					`<d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>` +
					`<d:response><d:href>/dav/sub/deep/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>` +
					`</d:multistatus>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer davServer.Close()
		port := WebDAVConnector{}
		cfg, err := port.NormalizeConfig(ConnectorConfig{
			MaxItemsPerRun: 50,
			WebDAV:         &WebDAVConfig{BaseURL: davServer.URL, RootPath: "/dav/", MaxDepth: 1},
		}, 100)
		if err != nil {
			t.Fatalf("normalize webdav: %v", err)
		}
		manifest, _, err := port.FetchManifest(ctx, fetcher, "conn-dav-depth", cfg, nil)
		if err != nil {
			t.Fatalf("webdav FetchManifest (depth): %v", err)
		}
		if !manifest.Truncated {
			t.Fatalf("expected WebDAV manifest.Truncated=true when subdir exceeds maxDepth, got %+v", manifest)
		}

		origMinDirs, origHardDirs := webdavMinMaxDirs, webdavHardMaxDirs
		webdavMinMaxDirs, webdavHardMaxDirs = 1, 1
		t.Cleanup(func() {
			webdavMinMaxDirs, webdavHardMaxDirs = origMinDirs, origHardDirs
		})
		cfg2, _ := port.NormalizeConfig(ConnectorConfig{
			MaxItemsPerRun: 50,
			WebDAV:         &WebDAVConfig{BaseURL: davServer.URL, RootPath: "/dav/", MaxDepth: 4},
		}, 100)
		manifest2, _, err := port.FetchManifest(ctx, fetcher, "conn-dav-dirs", cfg2, nil)
		if err != nil {
			t.Fatalf("webdav FetchManifest (maxDirs): %v", err)
		}
		if !manifest2.Truncated {
			t.Fatalf("expected WebDAV manifest.Truncated=true when len(visitedDirs) >= maxDirs, got %+v", manifest2)
		}
	})

	// 3. EnterpriseDMS maxPages truncation skips tombstoning in Worker.Process.
	t.Run("dms maxPages truncation skips tombstoning in worker", func(t *testing.T) {
		service, db := newDSFixture(t)
		dmsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/docs":
				if r.URL.Query().Get("cursor") == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items":      []map[string]any{{"id": "d1", "name": "d1.md", "downloadUrl": "/d1.md", "version": "1"}},
						"nextCursor": "p2",
						"hasMore":    true,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":      []map[string]any{{"id": "d2", "name": "d2.md", "downloadUrl": "/d2.md", "version": "1"}},
					"nextCursor": "",
					"hasMore":    false,
				})
			default:
				_, _ = w.Write([]byte("# doc body"))
			}
		}))
		defer dmsServer.Close()

		owner := dsOwner()
		conn, err := service.Connectors().Create(ctx, owner, "kb-a", CreateConnectorInput{
			Name: "dms-trunc-test",
			Type: TypeEnterpriseDMS,
			Config: ConnectorConfig{
				EnterpriseDMS: &EnterpriseDMSConfig{
					BaseURL:  dmsServer.URL,
					ListPath: "/api/docs",
					MaxPages: 2,
				},
			},
		})
		if err != nil {
			t.Fatalf("create connector: %v", err)
		}
		cipher, _ := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
		authzService, _ := authz.NewService(authz.NewPostgresStores(db))
		ingester := ingestion.NewService(db, authzService, &dsObjects{data: map[string][]byte{}}, nil, 1<<20, 30, ingestion.Quota{})
		worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)

		// Run 1: full 2 pages -> both d1 and d2 synced.
		run1 := seedWorkerRun(t, db, "run-trunc-1", conn.ID, StatusPending)
		if err := worker.Process(ctx, run1); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		if r1 := loadRun(t, db, "run-trunc-1"); r1.Status != StatusSucceeded || r1.ItemsCreated != 2 {
			t.Fatalf("run 1 = %+v", r1)
		}

		// Lower maxPages to 1 so manifest is truncated (page 1 says hasMore=true).
		if _, err := service.Connectors().Update(ctx, owner, conn.ID, UpdateConnectorInput{
			Config: &ConnectorConfig{
				EnterpriseDMS: &EnterpriseDMSConfig{
					BaseURL:  dmsServer.URL,
					ListPath: "/api/docs",
					MaxPages: 1,
				},
			},
		}); err != nil {
			t.Fatalf("update maxPages=1: %v", err)
		}

		// Run 2: truncated manifest MUST NOT tombstone d2!
		run2 := seedWorkerRun(t, db, "run-trunc-2", conn.ID, StatusPending)
		if err := worker.Process(ctx, run2); err != nil {
			t.Fatalf("run 2: %v", err)
		}
		if r2 := loadRun(t, db, "run-trunc-2"); r2.Status != StatusSucceeded || r2.ItemsDeleted != 0 {
			t.Fatalf("truncated run must not delete items: %+v", r2)
		}
		var item2 models.ConnectorItem
		if err := db.First(&item2, "connector_id = ? AND external_id = ?", conn.ID, "d2").Error; err != nil {
			t.Fatalf("load d2 item: %v", err)
		}
		if item2.Status != ItemActive {
			t.Fatalf("d2 was accidentally tombstoned on truncated manifest: %+v", item2)
		}
		var doc2 models.Document
		if err := db.First(&doc2, "id = ?", *item2.DocumentID).Error; err != nil {
			t.Fatalf("load d2 doc: %v", err)
		}
		if doc2.DeletedAt != nil {
			t.Fatalf("d2 document was soft-deleted on truncated manifest")
		}
	})
}
