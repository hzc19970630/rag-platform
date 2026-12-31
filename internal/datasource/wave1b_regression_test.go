package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

func TestIncrementalSyncModeSkipsImplicitTombstonesAndHonorsExplicitDeletes(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	var phase atomic.Int32
	phase.Store(1)
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/manifest":
			if phase.Load() == 1 {
				_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
					Items: []ManifestItem{
						{ExternalID: "sp-unchanged", Path: "unchanged.md", Version: "v1"},
						{ExternalID: "sp-deleted", Path: "deleted.md", Version: "v1"},
					},
					HasMore:    false,
					NextCursor: "delta-tok-1",
					SyncMode:   SyncModeFull,
				})
				return
			}
			// Phase 2: incremental delta returns ONLY newly changed item + explicit deletedExternalIds.
			// sp-unchanged is NOT in Items and MUST stay ACTIVE!
			_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
				Items: []ManifestItem{
					{ExternalID: "sp-new", Path: "new.md", Version: "v1"},
				},
				DeletedExternalIDs: []string{"sp-deleted"},
				HasMore:            false,
				NextCursor:         "delta-tok-2",
				SyncMode:           SyncModeIncremental,
			})
		case "/v2/fetch":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# SharePoint delta doc"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "sp_incremental_delta_mock"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "SharePoint Delta Mock",
		Endpoint:      pluginServer.URL,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "SP Delta Feed",
		Type:   pluginType,
		Config: ConnectorConfig{MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}

	phase.Store(2)
	run2, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run2.ID}); err != nil {
		t.Fatalf("ProcessSync 2: %v", err)
	}

	checkItem := func(extID, wantStatus string) {
		t.Helper()
		var item models.ConnectorItem
		if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, extID).First(&item).Error; err != nil {
			t.Fatalf("load %s: %v", extID, err)
		}
		if item.Status != wantStatus {
			t.Fatalf("item %s status = %q, want %q", extID, item.Status, wantStatus)
		}
	}
	checkItem("sp-unchanged", ItemActive)
	checkItem("sp-new", ItemActive)
	checkItem("sp-deleted", ItemTombstoned)
}

func TestPartialRunDoesNotAdvanceNextCursorAndRetryRunReattemptsFailedItems(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	var failItem2 atomic.Bool
	failItem2.Store(true)
	var receivedCursors []string

	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/manifest":
			var req pluginV2ManifestRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			receivedCursors = append(receivedCursors, req.Cursor)
			_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
				Items: []ManifestItem{
					{ExternalID: "ok-1", Path: "ok1.md", Version: "v1"},
					{ExternalID: "flaky-2", Path: "flaky2.md", Version: "v1"},
					{ExternalID: "ok-3", Path: "ok3.md", Version: "v1"},
				},
				HasMore:    false,
				NextCursor: "cursor-after-batch",
				SyncMode:   SyncModeIncremental,
			})
		case "/v2/fetch":
			var req pluginRequestEnvelope
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Item != nil && req.Item.ExternalID == "flaky-2" && failItem2.Load() {
				http.Error(w, "bad item", http.StatusNotFound) // 404 is terminal item failure -> PARTIAL
				return
			}
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Recovered item content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pluginServer.Close()

	const pluginType = "partial_cursor_retry_mock"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "Partial Cursor Retry Mock",
		Endpoint:      pluginServer.URL,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Partial Retry Feed",
		Type:   pluginType,
		Config: ConnectorConfig{MaxItemsPerRun: 50},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Run 1: item 2 fails with 404 -> run finishes PARTIAL with Position=3, Phase="done",
	// and MUST NOT advance NextCursor!
	run1, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
	if err != nil {
		t.Fatalf("TriggerSync 1: %v", err)
	}
	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run1.ID}); err != nil {
		t.Fatalf("ProcessSync 1: %v", err)
	}
	var stored1 models.SyncRun
	if err := db.First(&stored1, "id = ?", run1.ID).Error; err != nil {
		t.Fatalf("load run1: %v", err)
	}
	if stored1.Status != StatusPartial || stored1.ItemsCreated != 2 || stored1.ItemsFailed != 1 {
		t.Fatalf("run1 = %+v, want PARTIAL created=2 failed=1", stored1)
	}
	state1 := decodeCursor(stored1.Cursor)
	if state1.NextCursor != "" {
		t.Fatalf("PARTIAL run must NOT advance NextCursor, got %q", state1.NextCursor)
	}
	if state1.Phase != cursorPhaseDone || state1.Position != 3 {
		t.Fatalf("expected run1 cursor phase=done position=3, got %+v", state1)
	}

	// Fix item 2 and invoke RetryRun on the PARTIAL run.
	// RetryRun MUST reset Phase/Position so resumed run re-attempts flaky-2 instead of 0 iterations!
	failItem2.Store(false)
	retryView, err := svc.Runs().RetryRun(ctx, owner, conn.ID, run1.ID)
	if err != nil {
		t.Fatalf("RetryRun: %v", err)
	}
	var retrySeed models.SyncRun
	if err := db.First(&retrySeed, "id = ?", retryView.ID).Error; err != nil {
		t.Fatalf("load retry seed: %v", err)
	}
	var rawRetryState cursorState
	if err := json.Unmarshal([]byte(retrySeed.Cursor), &rawRetryState); err != nil {
		t.Fatalf("decode retry cursor: %v", err)
	}
	if rawRetryState.Position != 0 || rawRetryState.Phase != "" {
		t.Fatalf("RetryRun on PARTIAL must reset Position=0 Phase='', got %+v", rawRetryState)
	}

	if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: retryView.ID}); err != nil {
		t.Fatalf("ProcessSync retry: %v", err)
	}
	var storedRetry models.SyncRun
	if err := db.First(&storedRetry, "id = ?", retryView.ID).Error; err != nil {
		t.Fatalf("load retry run: %v", err)
	}
	if storedRetry.Status != StatusSucceeded || storedRetry.ItemsCreated != 1 || storedRetry.ItemsSkipped != 2 || storedRetry.ItemsFailed != 0 {
		t.Fatalf("retry run = %+v, want SUCCEEDED created=1 skipped=2 failed=0", storedRetry)
	}
	if got := decodeCursor(storedRetry.Cursor).NextCursor; got != "cursor-after-batch" {
		t.Fatalf("SUCCEEDED retry run must advance NextCursor to cursor-after-batch, got %q", got)
	}
}

func TestReEnablingConnectorRecalculatesNextSyncAt(t *testing.T) {
	service, _ := newDSFixture(t)
	ctx := context.Background()
	view := createTestConnector(t, service, "conn-reenable")
	if view.NextSyncAt == nil || view.SyncIntervalSeconds != 3600 {
		t.Fatalf("initial connector = %+v", view)
	}

	// Disable clears NextSyncAt while preserving SyncIntervalSeconds.
	disabled := false
	afterDisable, err := service.Connectors().Update(ctx, dsOwner(), view.ID, UpdateConnectorInput{Enabled: &disabled})
	if err != nil {
		t.Fatalf("disable connector: %v", err)
	}
	if afterDisable.Enabled || afterDisable.NextSyncAt != nil || afterDisable.SyncIntervalSeconds != 3600 {
		t.Fatalf("after disable = %+v", afterDisable)
	}

	// Re-enabling without specifying SyncIntervalSeconds must recalculate NextSyncAt = now + interval.
	beforeEnable := time.Now()
	enabled := true
	afterEnable, err := service.Connectors().Update(ctx, dsOwner(), view.ID, UpdateConnectorInput{Enabled: &enabled})
	if err != nil {
		t.Fatalf("re-enable connector: %v", err)
	}
	if !afterEnable.Enabled || afterEnable.NextSyncAt == nil {
		t.Fatalf("re-enabled connector must restore NextSyncAt: %+v", afterEnable)
	}
	if afterEnable.NextSyncAt.Before(beforeEnable.Add(3500 * time.Second)) {
		t.Fatalf("recalculated NextSyncAt = %v, want ~now+3600s", afterEnable.NextSyncAt)
	}
}

func TestUnchangedContentHashUpdatesRemoteVersionToAvoidRedownload(t *testing.T) {
	ctx := context.Background()
	db, svc, _ := setupD4TestEnv(t)

	var version atomic.Value
	version.Store("v1")
	var downloadHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{{ExternalID: "doc-1", URL: "/doc.md", Path: "doc.md", Version: version.Load().(string)}},
			})
		case "/doc.md":
			downloadHits.Add(1)
			_, _ = w.Write([]byte("# Identical bytes across metadata touch"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	conn, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "Version Refresh Feed",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: server.URL + "/manifest.json"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	runSync := func(label string) {
		t.Helper()
		run, err := svc.Runs().TriggerSync(ctx, owner, conn.ID)
		if err != nil {
			t.Fatalf("TriggerSync %s: %v", label, err)
		}
		if err := svc.ProcessSync(ctx, SyncTask{TenantID: "t1", ConnectorID: conn.ID, SyncRunID: run.ID}); err != nil {
			t.Fatalf("ProcessSync %s: %v", label, err)
		}
	}

	// Run 1 (v1): downloads once.
	runSync("v1")
	if downloadHits.Load() != 1 {
		t.Fatalf("run1 downloads = %d, want 1", downloadHits.Load())
	}

	// Run 2 (v2, identical content): downloads once to verify hash, MUST update RemoteVersion to "v2"!
	version.Store("v2")
	runSync("v2-first")
	if downloadHits.Load() != 2 {
		t.Fatalf("run2 downloads = %d, want 2", downloadHits.Load())
	}
	var item models.ConnectorItem
	if err := db.Where("connector_id = ? AND external_id = ?", conn.ID, "doc-1").First(&item).Error; err != nil {
		t.Fatalf("load connector item: %v", err)
	}
	if item.RemoteVersion != "v2" {
		t.Fatalf("mapping.RemoteVersion = %q, want v2", item.RemoteVersion)
	}

	// Run 3 (still v2): MUST skip without re-downloading!
	runSync("v2-second")
	if downloadHits.Load() != 2 {
		t.Fatalf("run3 unexpectedly re-downloaded unchanged file: downloads=%d, want 2", downloadHits.Load())
	}
}

func TestUnknownItemACLPrincipalTypesFailClosedWithoutDefaultACLFallback(t *testing.T) {
	ctx := context.Background()
	db, _, _ := setupD4TestEnv(t)
	res, err := loadTenantPrincipalResolver(ctx, db, "t1")
	if err != nil {
		t.Fatalf("loadTenantPrincipalResolver: %v", err)
	}

	auto := true
	cfg, err := normalizeACLMapping(ACLModeSourceItemACL, "", &ACLMappingConfig{
		AutoMatchExternalKeys: &auto,
		FallbackToDefaultACL:  true,
	})
	if err != nil {
		t.Fatalf("normalizeACLMapping: %v", err)
	}
	byKey, wildcard := indexRulesByKey(cfg)
	defaultACL := normalizeSourceACL(&SourceACL{Departments: []string{"oa:risk-dept"}})

	// 1. Raw item ACL containing ONLY unrecognized principal types passes through normalizeSourceACL
	//    (just like FetchManifest / plugin_http / extractSourceACLFromMap does).
	normalizedUnknown := normalizeSourceACL(&SourceACL{
		Principals: []SourceACLPrincipal{{Type: "custom_role", ID: "board-members"}},
	})
	if normalizedUnknown == nil || normalizedUnknown.isEmpty() {
		t.Fatalf("normalizeSourceACL must preserve fail-closed marker for unknown principal types, got %+v", normalizedUnknown)
	}

	grants, _, unmapped := res.resolveItemGrants(cfg, ManifestItem{
		ExternalID: "restricted-board-doc",
		Path:       "board.md",
		ACL:        normalizedUnknown,
	}, defaultACL, byKey, wildcard)
	if len(grants) != 0 {
		t.Fatalf("item with unknown principal types must fail closed (0 grants), NOT fall back to defaultAcl: got %+v", grants)
	}
	if len(unmapped) != 1 || unmapped[0] != "custom_role:board-members" {
		t.Fatalf("expected custom_role:board-members reported as unmapped, got %+v", unmapped)
	}

	// 2. Contrast: an item with genuinely absent/empty ACL still honors FallbackToDefaultACL.
	fallbackGrants, _, _ := res.resolveItemGrants(cfg, ManifestItem{
		ExternalID: "public-doc",
		Path:       "public.md",
		ACL:        normalizeSourceACL(&SourceACL{}),
	}, defaultACL, byKey, wildcard)
	if len(fallbackGrants) != 1 || fallbackGrants[0].PrincipalID != "dept-risk" {
		t.Fatalf("absent item ACL with FallbackToDefaultACL=true should receive defaultAcl, got %+v", fallbackGrants)
	}
}

func TestPluginV2PageZeroItemCapFailsClearlyWithoutInfiniteLoop(t *testing.T) {
	ctx := context.Background()
	pluginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Misbehaving plugin ignores pageSize and returns 4 items on page 0.
		_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
			Items: []ManifestItem{
				{ExternalID: "i1", Path: "1.md", Version: "1"},
				{ExternalID: "i2", Path: "2.md", Version: "1"},
				{ExternalID: "i3", Path: "3.md", Version: "1"},
				{ExternalID: "i4", Path: "4.md", Version: "1"},
			},
			HasMore:    true,
			NextCursor: "page-2",
		})
	}))
	defer pluginServer.Close()

	const pluginType = "v2_page0_cap_mock"
	defer UnregisterConnectorType(pluginType)
	manifestJSON, _ := json.Marshal(PluginManifest{
		SchemaVersion: pluginSchemaVersionV2,
		Type:          pluginType,
		DisplayName:   "V2 Page 0 Cap Mock",
		Endpoint:      pluginServer.URL,
		PageSize:      10,
		MaxPages:      5,
	})
	if _, err := LoadExternalPlugins(PluginLoadOptions{PluginsJSON: string(manifestJSON)}); err != nil {
		t.Fatalf("LoadExternalPlugins: %v", err)
	}

	rawConn, _ := ConnectorFor(pluginType)
	_, _, err := rawConn.FetchManifest(ctx, nil, "c1", ConnectorConfig{MaxItemsPerRun: 2}, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeded maxItemsPerRun") {
		t.Fatalf("expected clear page-0 maxItemsPerRun failure instead of infinite cursor reset, got %v", err)
	}
	if IsRetryable(err) {
		t.Fatalf("page-0 maxItemsPerRun error must be terminal (non-retryable), got %v", err)
	}
}

func TestLegalHeldTombstoneAvoidsRepeatedForeverFailuresAndTombstonesAfterRelease(t *testing.T) {
	service, db := newDSFixture(t)
	ctx := context.Background()

	var manifestItems []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": manifestItems})
		default:
			_, _ = w.Write([]byte("# legal held policy"))
		}
	}))
	defer server.Close()

	conn, err := service.Connectors().Create(ctx, dsOwner(), "kb-a", CreateConnectorInput{
		Name:   "legal-hold-repeat",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: server.URL + "/manifest.json"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	cipher, _ := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	authzService, _ := authz.NewService(authz.NewPostgresStores(db))
	ingester := ingestion.NewService(db, authzService, &dsObjects{data: map[string][]byte{}}, nil, 1<<20, 30, ingestion.Quota{})
	holdGuard := &stubHoldGuard{held: map[string]ingestion.LegalHoldMatch{}}
	ingester.SetLegalHoldGuard(holdGuard)
	worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)

	// Run 1: ingest held-doc and keep-doc.
	manifestItems = []map[string]any{
		{"id": "held-doc", "url": "/held.md", "path": "held.md", "version": "1"},
		{"id": "keep-doc", "url": "/keep.md", "path": "keep.md", "version": "1"},
	}
	if err := worker.Process(ctx, seedWorkerRun(t, db, "lh-run-1", conn.ID, StatusPending)); err != nil {
		t.Fatalf("run1: %v", err)
	}

	// Place legal hold on held-doc and remove it from manifest.
	heldDocID := stableDocumentID(conn.ID, "held-doc")
	holdGuard.held[heldDocID] = ingestion.LegalHoldMatch{HoldID: "lh-99", CaseNumber: "CASE-99"}
	manifestItems = []map[string]any{
		{"id": "keep-doc", "url": "/keep.md", "path": "keep.md", "version": "1"},
	}

	// Run 2 (first encounter): fails item once -> PARTIAL with legal_hold_active.
	if err := worker.Process(ctx, seedWorkerRun(t, db, "lh-run-2", conn.ID, StatusPending)); err != nil {
		t.Fatalf("run2: %v", err)
	}
	r2 := loadRun(t, db, "lh-run-2")
	if r2.Status != StatusPartial || r2.ItemsFailed != 1 || !strings.Contains(r2.ErrorSummary, apperror.CodeLegalHoldActive) {
		t.Fatalf("run2 = %+v, want PARTIAL failed=1 legal_hold_active", r2)
	}

	// Run 3 (hold still active): already known held -> SUCCEEDED (no repeated failure forever!).
	if err := worker.Process(ctx, seedWorkerRun(t, db, "lh-run-3", conn.ID, StatusPending)); err != nil {
		t.Fatalf("run3: %v", err)
	}
	r3 := loadRun(t, db, "lh-run-3")
	if r3.Status != StatusSucceeded || r3.ItemsFailed != 0 {
		t.Fatalf("run3 = %+v, want SUCCEEDED failed=0 while already-known hold stays active", r3)
	}
	var heldItem models.ConnectorItem
	_ = db.First(&heldItem, "connector_id = ? AND external_id = ?", conn.ID, "held-doc")
	if heldItem.Status != ItemActive {
		t.Fatalf("held item must remain ACTIVE while hold is active, got %q", heldItem.Status)
	}

	// Release legal hold -> Run 4 tombstones held-doc cleanly!
	delete(holdGuard.held, heldDocID)
	if err := worker.Process(ctx, seedWorkerRun(t, db, "lh-run-4", conn.ID, StatusPending)); err != nil {
		t.Fatalf("run4: %v", err)
	}
	r4 := loadRun(t, db, "lh-run-4")
	if r4.Status != StatusSucceeded || r4.ItemsDeleted != 1 || r4.ItemsFailed != 0 {
		t.Fatalf("run4 = %+v, want SUCCEEDED deleted=1 failed=0 after hold release", r4)
	}
	_ = db.First(&heldItem, "connector_id = ? AND external_id = ?", conn.ID, "held-doc")
	if heldItem.Status != ItemTombstoned {
		t.Fatalf("held item must become TOMBSTONED after hold release, got %q", heldItem.Status)
	}
}

func TestPluginHungTimeoutTripsBreakerAndTenantBreakersAreIsolated(t *testing.T) {
	// 1. Hung plugin timeouts trip the circuit breaker (DoWithTimeout inside guard).
	var hungHits atomic.Int32
	hungServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hungHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer hungServer.Close()

	hungPlugin := &HTTPPluginConnector{
		schemaVersion: pluginSchemaVersionV2,
		descriptor:    ConnectorDescriptor{Type: "hung_timeout_plugin"},
		endpointStr:   hungServer.URL,
		timeout:       25 * time.Millisecond,
		client:        hungServer.Client(),
	}
	hungPlugin.SetGuardConfig(resilience.Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	})
	ctxHung := tenantdb.WithTenant(context.Background(), "tenant-hung")
	for i := 0; i < 2; i++ {
		_, _, err := hungPlugin.FetchManifest(ctxHung, nil, "c-hung", ConnectorConfig{MaxItemsPerRun: 10}, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hung call %d = %v, want context.DeadlineExceeded", i+1, err)
		}
	}
	if hungHits.Load() != 2 {
		t.Fatalf("expected 2 hung server hits before tripping, got %d", hungHits.Load())
	}
	_, _, errOpen := hungPlugin.FetchManifest(ctxHung, nil, "c-hung", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if !errors.Is(errOpen, resilience.ErrCircuitOpen) {
		t.Fatalf("3rd call after 2 hung timeouts must hit ErrCircuitOpen, got %v", errOpen)
	}
	if hungHits.Load() != 2 {
		t.Fatalf("open circuit must short-circuit without calling hung server: hits=%d", hungHits.Load())
	}

	// 2. Per-tenant isolation: Tenant A's failures open Tenant A's breaker while Tenant B stays healthy.
	tenantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginV2ManifestRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ConnectorID == "conn-tenant-a" {
			http.Error(w, "tenant A upstream down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pluginV2ManifestResponse{
			Items: []ManifestItem{{ExternalID: "b-1", Path: "b.md", Version: "1"}},
		})
	}))
	defer tenantServer.Close()

	isoPlugin := &HTTPPluginConnector{
		schemaVersion: pluginSchemaVersionV2,
		descriptor:    ConnectorDescriptor{Type: "tenant_isolated_plugin"},
		endpointStr:   tenantServer.URL,
		timeout:       2 * time.Second,
		client:        tenantServer.Client(),
	}
	isoPlugin.SetGuardConfig(resilience.Config{
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MaxAttempts:      1,
		BaseBackoff:      time.Millisecond,
	})

	ctxA := tenantdb.WithTenant(context.Background(), "tenant-a")
	ctxB := tenantdb.WithTenant(context.Background(), "tenant-b")

	for i := 0; i < 2; i++ {
		if _, _, err := isoPlugin.FetchManifest(ctxA, nil, "conn-tenant-a", ConnectorConfig{MaxItemsPerRun: 10}, nil); err == nil {
			t.Fatalf("tenant-a call %d expected 503 failure", i+1)
		}
	}
	if _, _, err := isoPlugin.FetchManifest(ctxA, nil, "conn-tenant-a", ConnectorConfig{MaxItemsPerRun: 10}, nil); !errors.Is(err, resilience.ErrCircuitOpen) {
		t.Fatalf("tenant-a must now see ErrCircuitOpen, got %v", err)
	}

	// Tenant B must still succeed completely unaffected by Tenant A's open circuit breaker!
	manifestB, _, err := isoPlugin.FetchManifest(ctxB, nil, "conn-tenant-b", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if err != nil || len(manifestB.Items) != 1 || manifestB.Items[0].ExternalID != "b-1" {
		t.Fatalf("tenant-b must remain isolated from tenant-a circuit breaker: manifest=%+v err=%v", manifestB, err)
	}
}

func TestEgressDefaultGuardHonoredByFetcherAndPlugin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Manifest{Items: []ManifestItem{{ExternalID: "1", URL: "/1.md", Path: "1.md"}}})
	}))
	defer srv.Close()

	policy, err := egress.NewPolicy(egress.Config{
		Mode:      egress.ModeEnforce,
		Allowlist: []string{"allowed-only.example.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	egress.SetDefaultGuard(egress.NewGuard(policy, nil, nil))
	t.Cleanup(func() { egress.SetDefaultGuard(nil) })

	// 1. Fetcher denies non-allowlisted target non-retryably with ErrEgressDenied.
	manifestURL, _ := ParseManifestURL(srv.URL + "/manifest.json")
	_, _, err = testFetcher(true).FetchManifest(context.Background(), "conn-egress", manifestURL, nil, 50)
	if !errors.Is(err, apperror.ErrEgressDenied) || IsRetryable(err) {
		t.Fatalf("Fetcher egress denial = %v (retryable=%v), want non-retryable ErrEgressDenied", err, IsRetryable(err))
	}

	// 2. HTTPPluginConnector also enforces egress allowlist non-retryably.
	plugin := &HTTPPluginConnector{
		schemaVersion: pluginSchemaVersionV2,
		descriptor:    ConnectorDescriptor{Type: "egress_checked_plugin"},
		endpointStr:   srv.URL,
		timeout:       2 * time.Second,
		client:        srv.Client(),
	}
	_, _, err = plugin.FetchManifest(context.Background(), nil, "conn-egress-plugin", ConnectorConfig{MaxItemsPerRun: 10}, nil)
	if !errors.Is(err, apperror.ErrEgressDenied) || IsRetryable(err) {
		t.Fatalf("Plugin egress denial = %v (retryable=%v), want non-retryable ErrEgressDenied", err, IsRetryable(err))
	}

	// 3. When policy has DenyPrivateIPs=true without allowlist/HTTPS, AllowPrivateNetworks=true still permits dev/test loopback.
	privPolicy, err := egress.NewPolicy(egress.Config{
		Mode:           egress.ModeEnforce,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy priv: %v", err)
	}
	egress.SetDefaultGuard(egress.NewGuard(privPolicy, nil, nil))
	if _, _, err := testFetcher(true).FetchManifest(context.Background(), "conn-dev-loopback", manifestURL, nil, 50); err != nil {
		t.Fatalf("dev AllowPrivateNetworks=true should permit loopback when no allowlist blocks it, got %v", err)
	}
	if _, _, err := testFetcher(false).FetchManifest(context.Background(), "conn-prod-loopback", manifestURL, nil, 50); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("prod AllowPrivateNetworks=false must enforce DenyPrivateIPs, got %v", err)
	}
}

type staticPolicyResolver struct {
	policy *egress.Policy
}

func (r staticPolicyResolver) Resolve(context.Context) (*egress.Policy, error) {
	return r.policy, nil
}

func TestEgressTenantEmptyAllowedHostsCannotBypassParentAndIPv6TransitionSSRF(t *testing.T) {
	// 1. Tenant override with empty AllowedHosts + DenyPrivateIPs=true over a deployment
	//    MODEL_EGRESS_ALLOWLIST MUST NOT bypass the deployment allowlist even when
	//    AllowPrivateNetworks=true.
	deployPolicy, err := egress.NewPolicy(egress.Config{
		Mode:      egress.ModeEnforce,
		Allowlist: []string{"allowed-only.example.com"},
	})
	if err != nil {
		t.Fatalf("NewPolicy deploy: %v", err)
	}
	tenantNarrowed, err := deployPolicy.Intersect(egress.TenantOverride{
		Enabled:        true,
		AllowedHosts:   nil,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("Intersect: %v", err)
	}
	egress.SetDefaultGuard(egress.NewGuard(deployPolicy, staticPolicyResolver{policy: tenantNarrowed}, nil))
	t.Cleanup(func() { egress.SetDefaultGuard(nil) })

	for _, target := range []string{"http://127.0.0.1:8080/manifest.json", "http://localhost:8080/manifest.json"} {
		if err := checkEgressURL(context.Background(), target, true); !errors.Is(err, apperror.ErrEgressDenied) {
			t.Fatalf("checkEgressURL(%q, allowPrivate=true) = %v, want ErrEgressDenied (parent allowlist must not be bypassed)", target, err)
		}
	}

	// 2. Public IP literals MUST NOT be exempted from egress validation (hook must fire)
	//    even when AllowPrivateNetworks=true and DenyPrivateIPs=true without allowlist.
	privOnlyPolicy, err := egress.NewPolicy(egress.Config{
		Mode:           egress.ModeEnforce,
		DenyPrivateIPs: true,
	})
	if err != nil {
		t.Fatalf("NewPolicy privOnly: %v", err)
	}
	var hookTargets []string
	egress.SetDefaultGuard(egress.NewGuard(privOnlyPolicy, nil, func(_ context.Context, target string, _ egress.Decision) {
		hookTargets = append(hookTargets, target)
	}))
	if err := checkEgressURL(context.Background(), "http://93.184.216.34/manifest.json", true); err != nil {
		t.Fatalf("expected public IP allowed by privOnlyPolicy, got %v", err)
	}
	if len(hookTargets) != 1 || hookTargets[0] != "http://93.184.216.34/manifest.json" {
		t.Fatalf("public IP literal bypassed egress.DefaultGuard instead of being validated: hookTargets=%v", hookTargets)
	}

	// Zoned IPv6 loopback must also not bypass egress validation.
	if err := checkEgressURL(context.Background(), "http://[::1%25lo]:8080/manifest.json", true); !errors.Is(err, apperror.ErrEgressDenied) {
		t.Fatalf("zoned IPv6 loopback should be rejected by egress policy, got %v", err)
	}

	// 3. RFC 2544 benchmarking (198.18.0.0/15), 6to4 (2002::/16), and Teredo (2001:0000::/32)
	//    are blocked by egress.IsPrivateOrLocalIP, and 6to4/Teredo-wrapped cloud metadata is
	//    blocked by egress.IsCloudMetadataIP and checkEgressURL even with allowPrivate=true.
	for _, rawIP := range []string{
		"198.18.0.1",
		"198.19.255.254",
		"2002:0a00:0001::1",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2",
	} {
		if !egress.IsPrivateOrLocalIP(netip.MustParseAddr(rawIP)) {
			t.Errorf("egress.IsPrivateOrLocalIP(%q) = false, want true", rawIP)
		}
	}
	for _, metaIP := range []string{
		"2002:a9fe:a9fe::1",                       // 6to4 -> 169.254.169.254
		"2002:6464:64c8::1",                       // 6to4 -> 100.100.100.200 (Alibaba IMDS)
		"2001:0000:4136:e378:8000:63bf:5601:5601", // Teredo -> ~169.254.169.254
		"2001:0000:4136:e378:8000:63bf:9b9b:9b37", // Teredo -> ~100.100.100.200
	} {
		if !egress.IsCloudMetadataIP(netip.MustParseAddr(metaIP)) {
			t.Errorf("egress.IsCloudMetadataIP(%q) = false, want true", metaIP)
		}
		target := "http://[" + metaIP + "]/latest/meta-data/"
		if err := checkEgressURL(context.Background(), target, true); !errors.Is(err, apperror.ErrEgressDenied) {
			t.Errorf("checkEgressURL(%q, allowPrivate=true) = %v, want ErrEgressDenied", target, err)
		}
	}
}
