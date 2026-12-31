package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/minio/minio-go/v7"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestACLResolverBatchesUserQueriesAndCachesHasTable(t *testing.T) {
	ctx := context.Background()
	db, _, _ := setupD4TestEnv(t)
	now := time.Now().UTC()

	// Seed 10 additional users/memberships so total > aclUserBatchSize when batch=3.
	for i := 0; i < 10; i++ {
		uid := fmt.Sprintf("u-batch-%02d", i)
		if err := db.Create(&models.User{
			ID: uid, Email: fmt.Sprintf("batch%02d@bank.test", i), DisplayName: fmt.Sprintf("User %02d", i),
			CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed user %s: %v", uid, err)
		}
		if err := db.Create(&models.Membership{
			TenantID: "t1", UserID: uid, Role: "member", CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed membership %s: %v", uid, err)
		}
	}

	origBatch := aclUserBatchSize
	aclUserBatchSize = 3
	t.Cleanup(func() { aclUserBatchSize = origBatch })

	var userQueries atomic.Int32
	var maxUserBindParams atomic.Int32
	var schemaQueries atomic.Int32
	if err := db.Callback().Query().Before("gorm:query").Register("wave1e:inspect_acl_queries", func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		if tx.Statement.Table == "users" {
			userQueries.Add(1)
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	if err := db.Callback().Query().After("gorm:query").Register("wave1e:inspect_acl_sql", func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		sqlText := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sqlText, "sqlite_master") || strings.Contains(sqlText, "sqlite_schema") {
			schemaQueries.Add(1)
		}
		if tx.Statement.Table == "users" {
			n := int32(len(tx.Statement.Vars))
			for {
				prev := maxUserBindParams.Load()
				if n <= prev || maxUserBindParams.CompareAndSwap(prev, n) {
					break
				}
			}
		}
	}); err != nil {
		t.Fatalf("register sql callback: %v", err)
	}

	res, err := loadTenantPrincipalResolver(ctx, db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}
	if len(res.userByEmail) != 13 {
		t.Fatalf("expected 13 tenant users loaded across batches, got %d", len(res.userByEmail))
	}
	if userQueries.Load() < 5 {
		t.Fatalf("expected at least 5 batched user queries for 13 users (batch=3), got %d", userQueries.Load())
	}
	if maxUserBindParams.Load() > 3 {
		t.Fatalf("expected <= 3 bind params per users query, got %d", maxUserBindParams.Load())
	}

	// Subsequent calls and per-document reconcileDocumentSourceACLsTx must reuse cached HasTable.
	// Prime DocumentSourceACL table check once, then verify repeated calls do zero extra schema queries.
	docID := "doc-cache-test"
	if err := db.Create(&models.Document{
		ID: docID, TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u-owner",
		Filename: "a.md", MimeType: "text/markdown", Status: "STORED",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed doc: %v", err)
	}
	grants := []resolvedGrant{{PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "dept-risk", Role: "viewer"}}
	if _, err := reconcileDocumentSourceACLsTx(db, "t1", "kb1", "conn-1", docID, grants, now); err != nil {
		t.Fatalf("prime reconcileDocumentSourceACLsTx: %v", err)
	}
	beforeSecond := schemaQueries.Load()
	for i := 0; i < 5; i++ {
		if _, err := loadTenantPrincipalResolver(ctx, db, "t1"); err != nil {
			t.Fatalf("cached loadTenantPrincipalResolver %d: %v", i, err)
		}
		if _, err := reconcileDocumentSourceACLsTx(db, "t1", "kb1", "conn-1", docID, grants, now); err != nil {
			t.Fatalf("cached reconcileDocumentSourceACLsTx %d: %v", i, err)
		}
	}
	if afterSecond := schemaQueries.Load(); afterSecond != beforeSecond {
		t.Fatalf("expected cached HasTable to issue 0 additional schema queries, got %d (before=%d after=%d)",
			afterSecond-beforeSecond, beforeSecond, afterSecond)
	}

	// Verify isolation: a fresh DB without document_source_acls table must NOT be poisoned by the first DB's cache.
	otherDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open second sqlite: %v", err)
	}
	if hasTableCached(otherDB, &models.DocumentSourceACL{}, "document_source_acls") {
		t.Fatal("HasTable cache leaked positive result from another DB instance")
	}
}

func TestPluginV2NextCursorPersistedAndResumedAcrossSyncRuns(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	if err := db.AutoMigrate(&models.EvidencePackage{}, &models.TaskInbox{}, &models.TaskDeadLetter{}, &models.Chunk{}); err != nil {
		t.Fatalf("migrate ingestion tables: %v", err)
	}

	var mu sync.Mutex
	var receivedCursors []string
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/manifest":
			var req pluginV2ManifestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			receivedCursors = append(receivedCursors, req.Cursor)
			mu.Unlock()
			switch req.Cursor {
			case "":
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items:      []ManifestItem{{ExternalID: "p-doc-1", Path: "1.md", Version: "v1"}},
					HasMore:    true,
					NextCursor: "cursor-page-2",
				})
			case "cursor-page-2":
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items:      []ManifestItem{{ExternalID: "p-doc-2", Path: "2.md", Version: "v1"}},
					HasMore:    false,
					NextCursor: "delta-token-3",
				})
			case "delta-token-3":
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items:      []ManifestItem{{ExternalID: "p-doc-3", Path: "3.md", Version: "v1"}},
					HasMore:    false,
					NextCursor: "",
				})
			default:
				http.Error(w, "unexpected cursor: "+req.Cursor, http.StatusBadRequest)
			}
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Incremental page doc"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "v2_cursor_resume_mock"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "V2 Cursor Resume",
		Endpoint:      pluginServer.URL,
		PageSize:      1,
		MaxPages:      1, // 1 page per run to force cross-run continuation
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Incremental V2 Feed",
		Type:   pluginType,
		Config: ConnectorConfig{MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	runSync := func(label string) models.SyncRun {
		t.Helper()
		run, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
		if err != nil {
			t.Fatalf("TriggerSync %s: %v", label, err)
		}
		if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run.ID}); err != nil {
			t.Fatalf("ProcessSync %s: %v", label, err)
		}
		var stored models.SyncRun
		if err := db.First(&stored, "id = ?", run.ID).Error; err != nil {
			t.Fatalf("reload %s: %v", label, err)
		}
		return stored
	}

	r1 := runSync("run1")
	if got := decodeCursor(r1.Cursor); got.NextCursor != "cursor-page-2" {
		t.Fatalf("run1 saved nextCursor = %q, want cursor-page-2", got.NextCursor)
	}
	r2 := runSync("run2")
	if got := decodeCursor(r2.Cursor); got.StartCursor != "cursor-page-2" || got.NextCursor != "delta-token-3" {
		t.Fatalf("run2 cursor = %+v, want start=cursor-page-2 next=delta-token-3", got)
	}
	r3 := runSync("run3")
	if got := decodeCursor(r3.Cursor); got.StartCursor != "delta-token-3" || got.NextCursor != "" {
		t.Fatalf("run3 cursor = %+v, want start=delta-token-3 next=''", got)
	}
	// Run 4 should restart from "" because Run 3 cleared nextCursor.
	_ = runSync("run4")

	mu.Lock()
	gotCursors := append([]string(nil), receivedCursors...)
	mu.Unlock()
	wantCursors := []string{"", "cursor-page-2", "delta-token-3", ""}
	if len(gotCursors) != len(wantCursors) {
		t.Fatalf("received cursors = %v, want %v", gotCursors, wantCursors)
	}
	for i := range wantCursors {
		if gotCursors[i] != wantCursors[i] {
			t.Fatalf("cursor[%d] = %q, want %q (all=%v)", i, gotCursors[i], wantCursors[i], gotCursors)
		}
	}
}

func TestPluginHTTPUsesFreshPerAttemptTimeoutAcrossRetries(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			// Exceed the plugin's per-attempt 60ms timeout on attempt 1.
			time.Sleep(150 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Manifest{
			Items: []ManifestItem{{ExternalID: "ok-1", Path: "ok.md", Version: "1"}},
		})
	}))
	defer srv.Close()

	plugin := &HTTPPluginConnector{
		schemaVersion: pluginSchemaVersionV1,
		descriptor:    ConnectorDescriptor{Type: "timeout_retry_plugin"},
		endpointStr:   srv.URL,
		timeout:       60 * time.Millisecond,
		client:        srv.Client(),
	}
	manifest, _, err := plugin.FetchManifest(context.Background(), nil, "c1", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if err != nil {
		t.Fatalf("expected attempt 2 with fresh timeout context to succeed, got err=%v (attempts=%d)", err, attempts.Load())
	}
	if attempts.Load() != 2 || len(manifest.Items) != 1 {
		t.Fatalf("attempts=%d items=%d, want 2 and 1", attempts.Load(), len(manifest.Items))
	}

	// If the parent context itself is cancelled, retries must stop promptly.
	parentCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	attempts.Store(0)
	_, _, err = plugin.FetchManifest(parentCtx, nil, "c1", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected parent DeadlineExceeded, got %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("cancelled parent ctx must not retry, got %d attempts", attempts.Load())
	}
}

func TestClaimSyncRunReloadsPostIncrementAttemptsAndExpireStaleRespectsReleasedRetryLease(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)
	now := time.Now().UTC()

	// 1. Stale in-memory run.Attempts must be refreshed from DB after SQL increment so saveProgressTx never hits spurious errSyncLeaseLost.
	if err := db.Create(&models.Connector{
		ID: "conn-race", TenantID: "t1", KnowledgeBaseID: "kb1", Name: "Race Conn", Type: TypeHTTPManifest,
		Config: `{"manifestUrl":"https://example.com/m.json","aclMode":"knowledge_base"}`, Enabled: true, CreatedBy: "u-owner",
	}).Error; err != nil {
		t.Fatalf("seed conn-race: %v", err)
	}
	pastLease := now.Add(-time.Minute)
	run := models.SyncRun{
		ID: "run-stale-attempts", TenantID: "t1", ConnectorID: "conn-race", KnowledgeBaseID: "kb1",
		Mode: ModeManual, Status: StatusRunning, Attempts: 1, Cursor: "{}", LeaseUntil: &pastLease, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	// Another worker bumped attempts to 4 in DB before our claimSyncRun ran.
	if err := db.Model(&models.SyncRun{}).Where("id = ?", run.ID).Update("attempts", 4).Error; err != nil {
		t.Fatalf("bump db attempts: %v", err)
	}
	claimed, err := svc.worker.claimSyncRun(ctx, &run)
	if err != nil || !claimed {
		t.Fatalf("claimSyncRun = (%t, %v), want (true, nil)", claimed, err)
	}
	if run.Attempts != 5 {
		t.Fatalf("claimed run.Attempts = %d, want 5 (refreshed from DB)", run.Attempts)
	}
	if err := svc.worker.saveProgress(ctx, "t1", run.ID, run.Attempts, cursorState{Position: 2, Phase: cursorPhaseItems}, syncCounters{created: 2}, ""); err != nil {
		t.Fatalf("saveProgress after claimSyncRun failed: %v", err)
	}
	// Mark part-1 run completed so part-2 ExpireStaleRuns counts only retryRun.
	if err := db.Model(&models.SyncRun{}).Where("id = ?", run.ID).Updates(map[string]any{"status": StatusSucceeded, "lease_until": nil}).Error; err != nil {
		t.Fatalf("settle part-1 run: %v", err)
	}

	// 2. Retryable error releases lease to NULL so ExpireStaleRuns does NOT kill the run after 5m Asynq backoff,
	//    but still reaps abandoned released runs after > 1 hour.
	failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failingServer.Close()

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	retryConn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Retry Backoff Conn",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: failingServer.URL + "/m.json"},
	})
	if err != nil {
		t.Fatalf("Create retryConn: %v", err)
	}
	retryRun, err := svc.Runs().TriggerSync(ctx, owner, retryConn.ID)
	if err != nil {
		t.Fatalf("TriggerSync retryRun: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: retryConn.ID, SyncRunID: retryRun.ID}); err == nil {
		t.Fatal("expected retryable 503 error")
	}
	var afterRetryErr models.SyncRun
	if err := db.First(&afterRetryErr, "id = ?", retryRun.ID).Error; err != nil {
		t.Fatalf("load retryRun: %v", err)
	}
	if afterRetryErr.Status != StatusRunning || afterRetryErr.LeaseUntil != nil {
		t.Fatalf("expected Status=RUNNING and LeaseUntil=nil after retry release, got status=%s lease=%v",
			afterRetryErr.Status, afterRetryErr.LeaseUntil)
	}

	// At t + 10m (longer than 5m crashed-worker window, during Asynq backoff): MUST NOT be expired!
	if expired, err := svc.Maintenance().ExpireStaleRuns(ctx, time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatalf("ExpireStaleRuns(10m): %v", err)
	} else if expired != 0 {
		t.Fatalf("ExpireStaleRuns(10m) prematurely killed retrying run: expired=%d", expired)
	}
	var stillRunning models.SyncRun
	if err := db.First(&stillRunning, "id = ?", retryRun.ID).Error; err != nil {
		t.Fatalf("reload retryRun: %v", err)
	}
	if stillRunning.Status != StatusRunning {
		t.Fatalf("retrying run status = %s after 10m, want RUNNING", stillRunning.Status)
	}

	// At t + 65m (abandoned past 1h retry window): MUST be reaped so the connector is not stuck forever!
	if expired, err := svc.Maintenance().ExpireStaleRuns(ctx, time.Now().UTC().Add(65*time.Minute)); err != nil {
		t.Fatalf("ExpireStaleRuns(65m): %v", err)
	} else if expired != 1 {
		t.Fatalf("ExpireStaleRuns(65m) = %d, want 1", expired)
	}
	var reaped models.SyncRun
	if err := db.First(&reaped, "id = ?", retryRun.ID).Error; err != nil {
		t.Fatalf("reload reaped run: %v", err)
	}
	if reaped.Status != StatusFailed {
		t.Fatalf("abandoned retrying run status = %s after 65m, want FAILED", reaped.Status)
	}
}

func TestNAT64BlockedAndCancelledRateLimiterDoesNotAdvanceNext(t *testing.T) {
	for _, raw := range []string{
		"64:ff9b::8.8.8.8",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::1",
		"64:ff9b:1:abcd::1234",
	} {
		if !egress.IsPrivateOrLocalIP(netip.MustParseAddr(raw)) {
			t.Fatalf("expected NAT64 address %s to be blocked by egress.IsPrivateOrLocalIP", raw)
		}
	}
	for _, raw := range []string{
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
	} {
		if !egress.IsCloudMetadataIP(netip.MustParseAddr(raw)) {
			t.Fatalf("expected NAT64-embedded metadata IP %s to be blocked by egress.IsCloudMetadataIP", raw)
		}
	}

	limiter := &rateLimiter{interval: 200 * time.Millisecond}
	if err := limiter.wait(context.Background()); err != nil {
		t.Fatalf("first wait: %v", err)
	}
	limiter.mu.Lock()
	initialNext := limiter.next
	limiter.mu.Unlock()

	for i := 0; i < 10; i++ {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		err := limiter.wait(cctx)
		cancel()
		if err == nil {
			t.Fatalf("cancelled wait %d unexpectedly succeeded", i)
		}
	}
	limiter.mu.Lock()
	afterCancelledNext := limiter.next
	limiter.mu.Unlock()
	if !afterCancelledNext.Equal(initialNext) {
		t.Fatalf("cancelled waits must not advance r.next: before=%v after=%v", initialNext, afterCancelledNext)
	}
}

func TestS3ConnectorReusesMinioClientAcrossManifestAndFileFetches(t *testing.T) {
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/archive/":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>archive</Name>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>a.md</Key><ETag>"e1"</ETag><Size>5</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
  <Contents><Key>b.md</Key><ETag>"e2"</ETag><Size>5</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
  <Contents><Key>c.md</Key><ETag>"e3"</ETag><Size>5</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>
</ListBucketResult>`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/archive/"):
			w.Header().Set("Content-Type", "text/markdown")
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			w.Header().Set("ETag", `"e1"`)
			_, _ = w.Write([]byte("# doc"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s3Srv.Close()

	var clientCreations atomic.Int32
	origBuilder := newMinioClient
	newMinioClient = func(endpoint string, opts *minio.Options) (*minio.Client, error) {
		clientCreations.Add(1)
		return origBuilder(endpoint, opts)
	}
	t.Cleanup(func() { newMinioClient = origBuilder })

	port, ok := ConnectorFor(TypeS3)
	if !ok {
		t.Fatal("s3 connector not registered")
	}
	cfg, err := port.NormalizeConfig(ConnectorConfig{
		S3: &S3ConnectorConfig{
			Endpoint:       s3Srv.URL,
			Bucket:         "archive",
			ForcePathStyle: true,
		},
	}, 100)
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	fetcher := testFetcher(true)
	manifest, _, err := port.FetchManifest(context.Background(), fetcher, "conn-s3-reuse", cfg, nil)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if len(manifest.Items) != 3 {
		t.Fatalf("expected 3 manifest items, got %d", len(manifest.Items))
	}
	for _, item := range manifest.Items {
		if _, err := port.FetchFile(context.Background(), fetcher, "conn-s3-reuse", cfg, item, nil); err != nil {
			t.Fatalf("FetchFile(%s): %v", item.ExternalID, err)
		}
	}
	if got := clientCreations.Load(); got != 1 {
		t.Fatalf("expected minio.New called once across FetchManifest + 3 FetchFile calls, got %d", got)
	}
}
