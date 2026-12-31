package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
)

func TestCursorRoundTripAndDefaults(t *testing.T) {
	state := cursorState{ManifestHash: "abc", Position: 7, Phase: cursorPhaseTombstones}
	decoded := decodeCursor(encodeCursor(state))
	if !reflect.DeepEqual(decoded, state) {
		t.Fatalf("cursor round trip: %+v != %+v", decoded, state)
	}
	if got := decodeCursor(""); got.Phase != cursorPhaseItems || got.Position != 0 {
		t.Fatalf("empty cursor must start the item phase: %+v", got)
	}
	if got := decodeCursor("not-json"); got.Phase != cursorPhaseItems {
		t.Fatalf("invalid cursor must restart safely: %+v", got)
	}
	if got := decodeCursor(`{"position":3}`); got.Phase != cursorPhaseItems || got.Position != 3 {
		t.Fatalf("missing phase must default to items: %+v", got)
	}
}

func TestUnchangedByMetadataUsesVersionAndChecksum(t *testing.T) {
	mapping := models.ConnectorItem{RemoteVersion: "v1", ContentHash: strings.Repeat("a", 64)}
	if !unchangedByMetadata(mapping, ManifestItem{Version: "v1"}) {
		t.Fatalf("matching version must skip the download")
	}
	if !unchangedByMetadata(mapping, ManifestItem{SHA256: strings.Repeat("a", 64)}) {
		t.Fatalf("matching checksum must skip the download")
	}
	if unchangedByMetadata(mapping, ManifestItem{Version: "v2"}) {
		t.Fatalf("changed version must not skip")
	}
	if unchangedByMetadata(mapping, ManifestItem{SHA256: strings.Repeat("b", 64)}) {
		t.Fatalf("changed checksum must not skip")
	}
	if unchangedByMetadata(models.ConnectorItem{}, ManifestItem{}) {
		t.Fatalf("no remote change token cannot prove an item unchanged")
	}
}

func TestSupportedFilename(t *testing.T) {
	for _, name := range []string{"a.pdf", "A.DOCX", "notes.md", "readme.txt", "report.xlsx", "deck.pptx", "page.html", "page.htm", "Page.HTM", "PAGE.XLSX", "scan.png", "SCAN.JPG", "photo.jpeg"} {
		if !formats.Default().ExtensionSupported(name) {
			t.Fatalf("expected %q to be supported", name)
		}
	}
	for _, name := range []string{"", "image.gif", "archive.zip", "noext", "legacy.xls", "legacy.ppt"} {
		if formats.Default().ExtensionSupported(name) {
			t.Fatalf("expected %q to be rejected", name)
		}
	}
}

func TestTerminalIngestError(t *testing.T) {
	terminal := []error{
		apperror.ErrQuotaExceeded,
		fmt.Errorf("wrapped: %w", apperror.ErrNotFound),
		fmt.Errorf("wrapped: %w", apperror.ErrForbidden),
		apperror.ErrLegalHoldActive,
		fmt.Errorf("wrapped: %w", apperror.ErrLegalHoldActive),
		apperror.ErrDLPBlocked,
		fmt.Errorf("wrapped: %w", apperror.ErrDLPBlocked),
		apperror.Terminal("policy_rejected", fmt.Errorf("permanent ingestion policy rejection")),
		fmt.Errorf("unsupported mime type: image/png"),
		fmt.Errorf("file exceeds maximum size"),
		fmt.Errorf("filename is required"),
		fmt.Errorf("chunks must not be empty"),
	}
	for _, err := range terminal {
		if !terminalIngestError(err) {
			t.Fatalf("expected terminal: %v", err)
		}
	}
	for _, err := range []error{nil, fmt.Errorf("dial tcp: connection refused"), fmt.Errorf("object storage unavailable")} {
		if terminalIngestError(err) {
			t.Fatalf("infrastructure error must be retried: %v", err)
		}
	}
}

// Regression test (P1-9a): Updating a document blocked by an active legal hold
// must record a per-item failure, advance cursor position, finish remaining
// items and tombstones cleanly, and complete the run as StatusPartial instead
// of stalling the entire connector sync run.
func TestWorkerLegalHoldUpdateAdvancesCursorAndCompletesPartial(t *testing.T) {
	service, db := newDSFixture(t)
	ctx := context.Background()

	var (
		manifestItems []map[string]any
		heldBody      = "held document version 1"
		normalBody    = "normal document version 1"
		staleBody     = "stale document version 1"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": manifestItems})
		case "/files/held.md":
			_, _ = w.Write([]byte(heldBody))
		case "/files/normal.md":
			_, _ = w.Write([]byte(normalBody))
		case "/files/stale.md":
			_, _ = w.Write([]byte(staleBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	created, err := service.Connectors().Create(ctx, dsOwner(), "kb-a", CreateConnectorInput{
		Name: "legal-hold-update-conn",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL:    server.URL + "/manifest.json",
			MaxItemsPerRun: 100,
			ACLMode:        ACLModeKnowledgeBase,
		},
	})
	if err != nil {
		t.Fatalf("create connector: %v", err)
	}

	cipher, err := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz: %v", err)
	}
	objects := &dsObjects{data: map[string][]byte{}}
	ingester := ingestion.NewService(db, authzService, objects, nil, 1<<20, 30, ingestion.Quota{})
	holdGuard := &stubHoldGuard{held: map[string]ingestion.LegalHoldMatch{}}
	ingester.SetLegalHoldGuard(holdGuard)
	worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)

	// Run 1: ingest held, normal, and stale documents.
	manifestItems = []map[string]any{
		{"id": "ext-held", "url": "/files/held.md", "path": "held.md", "version": "v1"},
		{"id": "ext-normal", "url": "/files/normal.md", "path": "normal.md", "version": "v1"},
		{"id": "ext-stale", "url": "/files/stale.md", "path": "stale.md", "version": "v1"},
	}
	run1 := seedWorkerRun(t, db, "run-lh-1", created.ID, StatusPending)
	if err := worker.Process(ctx, run1); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	r1 := loadRun(t, db, "run-lh-1")
	if r1.Status != StatusSucceeded || r1.ItemsCreated != 3 || r1.ItemsFailed != 0 {
		t.Fatalf("run 1 = %+v, want succeeded with 3 created", r1)
	}

	// Place active legal hold on ext-held, then update ext-held + ext-normal and remove ext-stale.
	heldDocID := stableDocumentID(created.ID, "ext-held")
	holdGuard.held[heldDocID] = ingestion.LegalHoldMatch{HoldID: "hold-p1-9a", CaseNumber: "CASE-2026-09"}
	heldBody = "held document version 2 (must be rejected by legal hold)"
	normalBody = "normal document version 2 (must succeed after held item)"
	manifestItems = []map[string]any{
		{"id": "ext-held", "url": "/files/held.md", "path": "held.md", "version": "v2"},
		{"id": "ext-normal", "url": "/files/normal.md", "path": "normal.md", "version": "v2"},
	}

	run2 := seedWorkerRun(t, db, "run-lh-2", created.ID, StatusPending)
	if err := worker.Process(ctx, run2); err != nil {
		t.Fatalf("run 2 must complete cleanly instead of returning retryable error: %v", err)
	}
	r2 := loadRun(t, db, "run-lh-2")
	if r2.Status != StatusPartial {
		t.Fatalf("run 2 status = %q, want %q (summary=%q)", r2.Status, StatusPartial, r2.ErrorSummary)
	}
	if r2.ItemsFailed != 1 || r2.ItemsUpdated != 1 || r2.ItemsDeleted != 1 {
		t.Fatalf("run 2 counters = failed:%d updated:%d deleted:%d, want 1/1/1", r2.ItemsFailed, r2.ItemsUpdated, r2.ItemsDeleted)
	}
	if !strings.Contains(r2.ErrorSummary, "ext-held") || !strings.Contains(r2.ErrorSummary, "legal_hold_active") {
		t.Fatalf("run 2 summary must record ext-held legal hold error, got: %q", r2.ErrorSummary)
	}
	cursor := decodeCursor(r2.Cursor)
	if cursor.Phase != cursorPhaseDone || cursor.Position != 2 {
		t.Fatalf("run 2 cursor = %+v, want phase=%q position=2", cursor, cursorPhaseDone)
	}
}

// Regression test (High #7 & Medium #10):
//  1. When a legal-held document receives BOTH a content update (blocked by
//     ErrLegalHoldActive) and a source-ACL narrowing, the worker MUST still
//     reconcile document_source_acls on the live prior version.
//  2. The first encounter alerts once (StatusPartial, NextCursor held), while a
//     subsequent run with the same unchanged blocked revision counts it as
//     skipped so the run completes StatusSucceeded and advances NextCursor.
//  3. Once the legal hold is released, the next run ingests the pending update
//     and clears PolicyBlockedItems.
func TestWorkerPolicyBlockedAdvancementAndACLReconciliation(t *testing.T) {
	ctx := context.Background()
	db, svc, authorizer := setupD4TestEnv(t)
	if err := db.AutoMigrate(
		&models.Chunk{}, &models.ChunkRevision{}, &models.ChunkEmbedding{},
		&models.EmbeddingMigration{}, &models.TableAsset{},
		&models.EvidencePackage{}, &models.TaskInbox{},
	); err != nil {
		t.Fatalf("migrate ingestion tables: %v", err)
	}

	var (
		heldBody   = "policy document v1"
		heldVer    = "v1"
		heldACL    = &SourceACL{Departments: []string{"oa:risk-dept"}}
		nextCursor = "cursor-p1"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Manifest{
				Items: []ManifestItem{
					{ExternalID: "ext-policy", URL: "/files/policy.md", Path: "policy.md", Version: heldVer, ACL: heldACL},
				},
				NextCursor: nextCursor,
			})
		case "/files/policy.md":
			_, _ = w.Write([]byte(heldBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	created, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name: "acl-hold-conn",
		Type: TypeHTTPManifest,
		Config: ConnectorConfig{
			ManifestURL:    server.URL + "/manifest.json",
			MaxItemsPerRun: 100,
			ACLMode:        ACLModeSourceItemACL,
		},
	})
	if err != nil {
		t.Fatalf("create connector: %v", err)
	}

	cipher, err := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	ingester := ingestion.NewService(db, authorizer, &dsObjects{data: map[string][]byte{}}, nil, 1<<20, 30, ingestion.Quota{})
	holdGuard := &stubHoldGuard{held: map[string]ingestion.LegalHoldMatch{}}
	ingester.SetLegalHoldGuard(holdGuard)
	worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)
	worker.SetAuthorizer(authorizer)

	seedRun := func(runID string) SyncTask {
		t.Helper()
		if err := db.Create(&models.SyncRun{
			ID: runID, TenantID: "t1", ConnectorID: created.ID, KnowledgeBaseID: "kb1",
			Mode: ModeManual, Status: StatusPending, Cursor: "{}",
		}).Error; err != nil {
			t.Fatalf("seed run %s: %v", runID, err)
		}
		return SyncTask{TenantID: "t1", ConnectorID: created.ID, SyncRunID: runID}
	}

	// Run 1: initial sync succeeds with dept-risk ACL and advances NextCursor.
	if err := worker.Process(ctx, seedRun("run-acl-lh-1")); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	r1 := loadRun(t, db, "run-acl-lh-1")
	if r1.Status != StatusSucceeded || r1.ItemsCreated != 1 || decodeCursor(r1.Cursor).NextCursor != "cursor-p1" {
		t.Fatalf("run 1 = %+v cursor=%+v", r1, decodeCursor(r1.Cursor))
	}

	docID := stableDocumentID(created.ID, "ext-policy")
	var initialACLs []models.DocumentSourceACL
	if err := db.Where("tenant_id = ? AND document_id = ?", "t1", docID).Find(&initialACLs).Error; err != nil {
		t.Fatalf("query initial acls: %v", err)
	}
	if len(initialACLs) != 1 || initialACLs[0].PrincipalID != "dept-risk" {
		t.Fatalf("initial ACLs = %+v, want dept-risk", initialACLs)
	}

	// Activate legal hold on docID; simultaneously update content (v2) AND narrow ACL to Audit Committee.
	holdGuard.held[docID] = ingestion.LegalHoldMatch{HoldID: "hold-acl-1", CaseNumber: "CASE-ACL-1"}
	heldVer = "v2"
	heldBody = "policy document v2 (blocked by legal hold)"
	heldACL = &SourceACL{Groups: []string{"Audit Committee"}}
	nextCursor = "cursor-p2"

	// Run 2 (first encounter): fails once (alerts operator), records PolicyBlockedItems,
	// AND STILL reconciles document_source_acls from dept-risk -> scg-audit!
	if err := worker.Process(ctx, seedRun("run-acl-lh-2")); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	r2 := loadRun(t, db, "run-acl-lh-2")
	if r2.Status != StatusFailed && r2.Status != StatusPartial {
		t.Fatalf("run 2 status = %q, want failed/partial on first encounter", r2.Status)
	}
	if r2.ItemsFailed != 1 {
		t.Fatalf("run 2 ItemsFailed = %d, want 1", r2.ItemsFailed)
	}
	c2 := decodeCursor(r2.Cursor)
	if c2.PolicyBlockedItems["ext-policy"] == "" {
		t.Fatalf("run 2 must record PolicyBlockedItems for ext-policy, got %+v", c2)
	}
	var updatedACLs []models.DocumentSourceACL
	if err := db.Where("tenant_id = ? AND document_id = ?", "t1", docID).Find(&updatedACLs).Error; err != nil {
		t.Fatalf("query updated acls: %v", err)
	}
	if len(updatedACLs) != 1 || updatedACLs[0].PrincipalID != "scg-audit" {
		t.Fatalf("ACLs must be reconciled even when content update hits legal hold, got %+v", updatedACLs)
	}

	// Run 3 (subsequent run while hold stays active and v2 unchanged): skips duplicate
	// failure escalation so the run completes StatusSucceeded and advances NextCursor!
	if err := worker.Process(ctx, seedRun("run-acl-lh-3")); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	r3 := loadRun(t, db, "run-acl-lh-3")
	if r3.Status != StatusSucceeded || r3.ItemsFailed != 0 || r3.ItemsSkipped != 1 {
		t.Fatalf("run 3 = status:%s failed:%d skipped:%d, want succeeded/0/1", r3.Status, r3.ItemsFailed, r3.ItemsSkipped)
	}
	c3 := decodeCursor(r3.Cursor)
	if c3.NextCursor != "cursor-p2" {
		t.Fatalf("run 3 NextCursor = %q, want cursor-p2 (must not stall)", c3.NextCursor)
	}

	// Run 4: release legal hold -> v2 now ingests cleanly and clears PolicyBlockedItems.
	delete(holdGuard.held, docID)
	nextCursor = "cursor-p3"
	if err := worker.Process(ctx, seedRun("run-acl-lh-4")); err != nil {
		t.Fatalf("run 4: %v", err)
	}
	r4 := loadRun(t, db, "run-acl-lh-4")
	if r4.Status != StatusSucceeded || r4.ItemsUpdated != 1 || r4.ItemsFailed != 0 {
		t.Fatalf("run 4 = status:%s updated:%d failed:%d, want succeeded/1/0", r4.Status, r4.ItemsUpdated, r4.ItemsFailed)
	}
	c4 := decodeCursor(r4.Cursor)
	if len(c4.PolicyBlockedItems) != 0 || c4.NextCursor != "cursor-p3" {
		t.Fatalf("run 4 cursor = %+v, want empty PolicyBlockedItems and NextCursor=cursor-p3", c4)
	}
}

func TestAppendSummaryCapsLength(t *testing.T) {
	summary := ""
	for index := 0; index < 500; index++ {
		summary = appendSummary(summary, fmt.Sprintf("item-%d", index), fmt.Errorf("failed"))
	}
	if len(summary) != 4000 {
		t.Fatalf("summary must be capped at 4000 characters, got %d", len(summary))
	}
	if !strings.Contains(summary, "item-0: failed") {
		t.Fatalf("summary must retain earlier failures: %q", summary[:80])
	}
	if got := appendSummary("", "a", fmt.Errorf("boom")); got != "a: boom" {
		t.Fatalf("unexpected summary line: %q", got)
	}
}

func TestCountersAndRunStatus(t *testing.T) {
	run := models.SyncRun{ItemsTotal: 5, ItemsCreated: 1, ItemsUpdated: 2, ItemsDeleted: 3, ItemsSkipped: 4, ItemsFailed: 5}
	counters := countersFrom(run)
	if counters != (syncCounters{total: 5, created: 1, updated: 2, deleted: 3, skipped: 4, failed: 5}) {
		t.Fatalf("unexpected counters: %+v", counters)
	}
	for _, status := range []string{StatusPending, StatusRunning} {
		if !runActive(status) {
			t.Fatalf("%s must be active", status)
		}
	}
	for _, status := range []string{StatusSucceeded, StatusPartial, StatusFailed, StatusCancelled, ""} {
		if runActive(status) {
			t.Fatalf("%q must not be active", status)
		}
	}
}

func TestRetryDelayHonorsRetryAfterWithCap(t *testing.T) {
	if got := retryDelay(0, "2"); got.Seconds() != 2 {
		t.Fatalf("retry-after not honored: %v", got)
	}
	if got := retryDelay(0, "3600"); got.Seconds() != 30 {
		t.Fatalf("retry-after must be capped at 30s: %v", got)
	}
	if got := retryDelay(2, ""); got.Milliseconds() != 2000 {
		t.Fatalf("unexpected backoff: %v", got)
	}
	if got := retryDelay(0, "-5"); got.Milliseconds() != 500 {
		t.Fatalf("invalid retry-after must fall back to backoff: %v", got)
	}
}

func TestWorkerIncrementalSyncCarriesForwardPolicyBlockedItems(t *testing.T) {
	ctx := context.Background()
	db, svc, authorizer := setupD4TestEnv(t)
	if err := db.AutoMigrate(
		&models.Chunk{}, &models.ChunkRevision{}, &models.ChunkEmbedding{},
		&models.EmbeddingMigration{}, &models.TableAsset{},
		&models.EvidencePackage{}, &models.TaskInbox{},
	); err != nil {
		t.Fatalf("migrate ingestion tables: %v", err)
	}

	var (
		currentManifest Manifest
		heldBody        = "held content v1"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(currentManifest)
		case "/files/held.md":
			_, _ = w.Write([]byte(heldBody))
		case "/files/other.md":
			_, _ = w.Write([]byte("other incremental content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	owner := authz.Principal{SubjectID: "u-owner", TenantID: "t1", CredentialType: "session"}
	created, err := svc.Connectors().Create(ctx, owner, "kb1", CreateConnectorInput{
		Name:   "inc-policy-carry-conn",
		Type:   TypeHTTPManifest,
		Config: ConnectorConfig{ManifestURL: server.URL + "/manifest.json", MaxItemsPerRun: 100},
	})
	if err != nil {
		t.Fatalf("create connector: %v", err)
	}

	cipher, err := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	ingester := ingestion.NewService(db, authorizer, &dsObjects{data: map[string][]byte{}}, nil, 1<<20, 30, ingestion.Quota{})
	holdGuard := &stubHoldGuard{held: map[string]ingestion.LegalHoldMatch{}}
	ingester.SetLegalHoldGuard(holdGuard)
	worker := NewWorker(db, cipher, NewFetcher(FetchOptions{AllowPrivateNetworks: true}), ingester)
	worker.SetAuthorizer(authorizer)

	seedRun := func(runID string) SyncTask {
		t.Helper()
		if err := db.Create(&models.SyncRun{
			ID: runID, TenantID: "t1", ConnectorID: created.ID, KnowledgeBaseID: "kb1",
			Mode: ModeManual, Status: StatusPending, Cursor: "{}",
		}).Error; err != nil {
			t.Fatalf("seed run %s: %v", runID, err)
		}
		return SyncTask{TenantID: "t1", ConnectorID: created.ID, SyncRunID: runID}
	}

	// Run 1: initial full sync ingests ext-held v1.
	currentManifest = Manifest{
		Items: []ManifestItem{{ExternalID: "ext-held", URL: "/files/held.md", Path: "held.md", Version: "v1"}},
	}
	if err := worker.Process(ctx, seedRun("run-inc-pb-1")); err != nil {
		t.Fatalf("run 1: %v", err)
	}

	// Activate legal hold on ext-held and publish v2 -> Run 2 records PolicyBlockedItems["ext-held"].
	docID := stableDocumentID(created.ID, "ext-held")
	holdGuard.held[docID] = ingestion.LegalHoldMatch{HoldID: "hold-inc-1", CaseNumber: "CASE-INC-1"}
	heldBody = "held content v2 (blocked by legal hold)"
	currentManifest = Manifest{
		Items: []ManifestItem{{ExternalID: "ext-held", URL: "/files/held.md", Path: "held.md", Version: "v2"}},
	}
	if err := worker.Process(ctx, seedRun("run-inc-pb-2")); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	r2 := loadRun(t, db, "run-inc-pb-2")
	fp := decodeCursor(r2.Cursor).PolicyBlockedItems["ext-held"]
	if r2.ItemsFailed != 1 || fp == "" {
		t.Fatalf("run 2 expected 1 failure and recorded fingerprint, got failed=%d cursor=%+v", r2.ItemsFailed, decodeCursor(r2.Cursor))
	}

	// Run 3: incremental sync slice touching only ext-other (does NOT include ext-held).
	// It MUST carry forward PolicyBlockedItems["ext-held"]!
	currentManifest = Manifest{
		SyncMode:   SyncModeIncremental,
		NextCursor: "inc-cursor-3",
		Items:      []ManifestItem{{ExternalID: "ext-other", URL: "/files/other.md", Path: "other.md", Version: "v1"}},
	}
	if err := worker.Process(ctx, seedRun("run-inc-pb-3")); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	r3 := loadRun(t, db, "run-inc-pb-3")
	c3 := decodeCursor(r3.Cursor)
	if r3.Status != StatusSucceeded || c3.PolicyBlockedItems["ext-held"] != fp {
		t.Fatalf("incremental run 3 dropped PolicyBlockedItems: status=%s cursor=%+v want fp=%q", r3.Status, c3, fp)
	}

	// Run 4: subsequent full sync sees ext-held v2 again -> must recognize it as already-known
	// policy-blocked (skipped=1, failed=0, StatusSucceeded) rather than re-escalating!
	currentManifest = Manifest{
		Items: []ManifestItem{
			{ExternalID: "ext-held", URL: "/files/held.md", Path: "held.md", Version: "v2"},
			{ExternalID: "ext-other", URL: "/files/other.md", Path: "other.md", Version: "v1"},
		},
	}
	if err := worker.Process(ctx, seedRun("run-inc-pb-4")); err != nil {
		t.Fatalf("run 4: %v", err)
	}
	r4 := loadRun(t, db, "run-inc-pb-4")
	if r4.Status != StatusSucceeded || r4.ItemsFailed != 0 || r4.ItemsSkipped != 2 {
		t.Fatalf("run 4 re-escalated carried-forward policy-blocked item: status=%s failed=%d skipped=%d",
			r4.Status, r4.ItemsFailed, r4.ItemsSkipped)
	}
}
