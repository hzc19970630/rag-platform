package ingestion

import (
	"context"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

func seedReadyPackageMismatch(t *testing.T, db *gorm.DB, tenantID string) {
	t.Helper()
	now := time.Now()
	documentID := "doc-" + tenantID
	versionID := "ver-" + tenantID
	if err := db.Create(&models.Document{
		ID: documentID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID, OwnerID: "user-a",
		Filename: "doc.md", MimeType: "text/markdown", Status: StatusParsing,
		LatestVersionID: versionID, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed document: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: versionID, DocumentID: documentID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		Version: 1, ContentHash: "hash", SizeBytes: 1, SourceObjectKey: "obj", Status: StatusParsing,
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-" + tenantID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		DocumentVersionID: versionID, ContentHash: "hash", ACLVersion: 1,
		Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed package: %v", err)
	}
}

func TestReconcileTenantRepairsOnlyItsTenant(t *testing.T) {
	db := newTestDB(t)
	seedReadyPackageMismatch(t, db, "tenant-a")
	seedReadyPackageMismatch(t, db, "tenant-b")

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.DocumentsRepaired != 1 || report.VersionsRepaired != 1 {
		t.Fatalf("expected one document and one version repaired, got %+v", report)
	}

	var document models.Document
	if err := db.First(&document, "id = ?", "doc-tenant-a").Error; err != nil {
		t.Fatalf("load tenant a document: %v", err)
	}
	if document.Status != StatusEvidenceReady {
		t.Fatalf("tenant a document status = %q", document.Status)
	}
	document = models.Document{}
	if err := db.First(&document, "id = ?", "doc-tenant-b").Error; err != nil {
		t.Fatalf("load tenant b document: %v", err)
	}
	if document.Status != StatusParsing {
		t.Fatalf("tenant b document was modified: %q", document.Status)
	}
}

func seedDeadLetter(t *testing.T, db *gorm.DB, tenantID string) {
	t.Helper()
	now := time.Now()
	key := tenantID + ":parse"
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: key, TaskType: TypeTask, Status: inboxSucceeded, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	if err := db.Create(&models.TaskDeadLetter{
		IdempotencyKey: key, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		DocumentVersionID: "ver-" + tenantID, TaskType: TypeTask, Stage: StageParse,
		Attempts: 5, LastError: "failed", Payload: "{}", Status: deadLetterPending,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed dead letter: %v", err)
	}
}

func TestReconcileTenantResolvesOnlyItsDeadLetters(t *testing.T) {
	db := newTestDB(t)
	seedDeadLetter(t, db, "tenant-a")
	seedDeadLetter(t, db, "tenant-b")

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.DeadLettersResolved != 1 {
		t.Fatalf("expected one dead letter resolved, got %+v", report)
	}
	var letter models.TaskDeadLetter
	if err := db.First(&letter, "idempotency_key = ?", "tenant-a:parse").Error; err != nil {
		t.Fatalf("load tenant a dead letter: %v", err)
	}
	if letter.Status != deadLetterResolved {
		t.Fatalf("tenant a dead letter status = %q", letter.Status)
	}
	letter = models.TaskDeadLetter{}
	if err := db.First(&letter, "idempotency_key = ?", "tenant-b:parse").Error; err != nil {
		t.Fatalf("load tenant b dead letter: %v", err)
	}
	if letter.Status != deadLetterPending {
		t.Fatalf("tenant b dead letter was modified: %q", letter.Status)
	}
}

func seedStaleInbox(t *testing.T, db *gorm.DB, tenantID string, cutoff time.Time) {
	t.Helper()
	now := time.Now()
	pipelineID := "pipe-" + tenantID
	key := tenantID + ":parse"
	if err := db.Create(&models.PipelineRun{
		ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		DocumentID: "doc-" + tenantID, DocumentVersionID: "ver-" + tenantID, RequestID: "req", TraceID: "trace",
		IdempotencyKey: "pipeline-" + tenantID, Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if err := db.Create(&models.StageRun{
		PipelineRunID: pipelineID, Stage: StageParse, Status: StageSucceeded,
		IdempotencyKey: key, CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: key, TaskType: TypeTask, Status: inboxProcessing,
		LeaseOwner: "crashed-worker", LeaseUntil: timePointer(cutoff.Add(-time.Minute)),
		CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
}

func TestReconcileTenantExpiresOnlyItsInboxLeases(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Minute)
	seedStaleInbox(t, db, "tenant-a", cutoff)
	seedStaleInbox(t, db, "tenant-b", cutoff)

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.InboxesExpired != 1 {
		t.Fatalf("expected one inbox expired, got %+v", report)
	}
	var inbox models.TaskInbox
	if err := db.First(&inbox, "idempotency_key = ?", "tenant-a:parse").Error; err != nil {
		t.Fatalf("load tenant a inbox: %v", err)
	}
	if inbox.Status != inboxFailed {
		t.Fatalf("tenant a inbox status = %q", inbox.Status)
	}
	if inbox.LeaseOwner != "" || inbox.LeaseUntil != nil {
		t.Fatalf("expired lease was not cleared: owner=%q until=%v", inbox.LeaseOwner, inbox.LeaseUntil)
	}
	inbox = models.TaskInbox{}
	if err := db.First(&inbox, "idempotency_key = ?", "tenant-b:parse").Error; err != nil {
		t.Fatalf("load tenant b inbox: %v", err)
	}
	if inbox.Status != inboxProcessing {
		t.Fatalf("tenant b inbox was modified: %q", inbox.Status)
	}
}

// A PROCESSING row whose lease was cleared without a terminal status is
// abandoned: lease expiry never sees it because lease_until is NULL.
func TestReconcileAbandonsLeaseLessProcessingInbox(t *testing.T) {
	db := newTestDB(t)
	old := time.Now().Add(-time.Hour)
	now := time.Now()
	for _, row := range []models.TaskInbox{
		{IdempotencyKey: "orphan:parse", TaskType: "document.ingestion.v1", Status: inboxProcessing, CreatedAt: old, UpdatedAt: old},
		{IdempotencyKey: "fresh:parse", TaskType: "document.ingestion.v1", Status: inboxProcessing, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed inbox %s: %v", row.IdempotencyKey, err)
		}
	}

	report, err := (&Service{db: db}).Reconcile(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if report.InboxesAbandoned != 1 {
		t.Fatalf("expected one abandoned inbox, got %+v", report)
	}

	var orphan models.TaskInbox
	if err := db.First(&orphan, "idempotency_key = ?", "orphan:parse").Error; err != nil {
		t.Fatalf("load orphan: %v", err)
	}
	if orphan.Status != inboxFailed || orphan.LastError != "reconcile: processing row has no lease owner" {
		t.Fatalf("orphan was not abandoned: status=%q error=%q", orphan.Status, orphan.LastError)
	}
	var fresh models.TaskInbox
	if err := db.First(&fresh, "idempotency_key = ?", "fresh:parse").Error; err != nil {
		t.Fatalf("load fresh: %v", err)
	}
	if fresh.Status != inboxProcessing {
		t.Fatalf("a row inside the grace window must be untouched, got %q", fresh.Status)
	}
}

// A worker heartbeat keeps lease_until in the future even though updated_at is
// old. Reconcile must trust the lease, not the row age, or it kills live work.
func TestReconcileKeepsInboxWithLiveLease(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Hour)
	seedStaleInbox(t, db, "tenant-a", cutoff)
	live := time.Now().Add(time.Hour)
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "tenant-a:parse").
		UpdateColumn("lease_until", &live).Error; err != nil {
		t.Fatalf("renew lease: %v", err)
	}

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.InboxesExpired != 0 {
		t.Fatalf("a live lease was expired: %+v", report)
	}
	inbox := loadInbox(t, &PipelineWorker{db: db}, "tenant-a:parse")
	if inbox.Status != inboxProcessing {
		t.Fatalf("live inbox status = %q", inbox.Status)
	}
	if inbox.LeaseOwner != "crashed-worker" || inbox.LeaseUntil == nil || !inbox.LeaseUntil.After(time.Now()) {
		t.Fatalf("live lease was modified: owner=%q until=%v", inbox.LeaseOwner, inbox.LeaseUntil)
	}
}

func seedProjectionInbox(t *testing.T, db *gorm.DB, tenantID string, cutoff time.Time, status string) {
	t.Helper()
	now := time.Now()
	runID := "proj-" + tenantID
	key := runID + ":collect"
	if err := db.Create(&models.ProjectionRun{
		ID: runID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID, EvidencePackageID: "pkg-" + tenantID,
		ProjectionType: "wiki", Status: "DRAFT", SourceHash: "hash", ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed projection run: %v", err)
	}
	if err := db.Create(&models.ProjectionStageRun{
		ProjectionRunID: runID, ProjectionType: "wiki", Stage: "collect", Status: StageProcessing,
		IdempotencyKey: key, CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed projection stage: %v", err)
	}
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: key, TaskType: "projection.wiki.collect", Status: status,
		LeaseOwner: leaseOwnerFor(status), LeaseUntil: leaseUntilFor(status, cutoff),
		CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
}

func leaseOwnerFor(status string) string {
	if status == inboxProcessing {
		return "crashed-worker"
	}
	return ""
}

func leaseUntilFor(status string, cutoff time.Time) *time.Time {
	if status == inboxProcessing {
		return timePointer(cutoff.Add(-time.Minute))
	}
	return nil
}

func timePointer(value time.Time) *time.Time { return &value }

func TestReconcileTenantExpiresOnlyItsProjectionInboxLeases(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Minute)
	seedProjectionInbox(t, db, "tenant-a", cutoff, inboxProcessing)
	seedProjectionInbox(t, db, "tenant-b", cutoff, inboxProcessing)

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.InboxesExpired != 1 {
		t.Fatalf("expected one projection inbox expired, got %+v", report)
	}
	var inbox models.TaskInbox
	if err := db.First(&inbox, "idempotency_key = ?", "proj-tenant-a:collect").Error; err != nil {
		t.Fatalf("load tenant a inbox: %v", err)
	}
	if inbox.Status != inboxFailed {
		t.Fatalf("tenant a inbox status = %q", inbox.Status)
	}
	if inbox.LeaseOwner != "" || inbox.LeaseUntil != nil {
		t.Fatalf("expired projection lease was not cleared: owner=%q until=%v", inbox.LeaseOwner, inbox.LeaseUntil)
	}
	inbox = models.TaskInbox{}
	if err := db.First(&inbox, "idempotency_key = ?", "proj-tenant-b:collect").Error; err != nil {
		t.Fatalf("load tenant b inbox: %v", err)
	}
	if inbox.Status != inboxProcessing {
		t.Fatalf("tenant b inbox was modified: %q", inbox.Status)
	}
}

func TestReconcileKeepsProjectionInboxWithLiveLease(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Hour)
	seedProjectionInbox(t, db, "tenant-a", cutoff, inboxProcessing)
	live := time.Now().Add(time.Hour)
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "proj-tenant-a:collect").
		UpdateColumn("lease_until", &live).Error; err != nil {
		t.Fatalf("renew lease: %v", err)
	}

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.InboxesExpired != 0 {
		t.Fatalf("a live projection lease was expired: %+v", report)
	}
	inbox := loadInbox(t, &PipelineWorker{db: db}, "proj-tenant-a:collect")
	if inbox.Status != inboxProcessing {
		t.Fatalf("live projection inbox status = %q", inbox.Status)
	}
}

// A projection inbox row of the tenant is visible through the projection run
// join; the expiry must still respect the lease status and cutoff. Without
// parentheses around the tenant OR-clause, the projection branch would match
// any row and turn a completed inbox back to FAILED.
func TestReconcileTenantKeepsCompletedProjectionInbox(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Minute)
	seedProjectionInbox(t, db, "tenant-a", cutoff, inboxSucceeded)

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.InboxesExpired != 0 {
		t.Fatalf("completed inbox was expired: %+v", report)
	}
	var inbox models.TaskInbox
	if err := db.First(&inbox, "idempotency_key = ?", "proj-tenant-a:collect").Error; err != nil {
		t.Fatalf("load inbox: %v", err)
	}
	if inbox.Status != inboxSucceeded {
		t.Fatalf("completed inbox status changed to %q", inbox.Status)
	}
}

func seedStaleStage(t *testing.T, db *gorm.DB, tenantID string, cutoff time.Time) {
	t.Helper()
	now := time.Now()
	documentID := "doc-" + tenantID
	versionID := "ver-" + tenantID
	if err := db.Create(&models.Document{
		ID: documentID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID, OwnerID: "user-a",
		Filename: "doc.md", MimeType: "text/markdown", Status: StatusParsing,
		LatestVersionID: versionID, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed document: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: versionID, DocumentID: documentID, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		Version: 1, ContentHash: "hash", SizeBytes: 1, SourceObjectKey: "obj", Status: StatusParsing,
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := db.Create(&models.PipelineRun{
		ID: "pipe-" + tenantID, PipelineType: PipelineTypeEvidence, TenantID: tenantID, KnowledgeBaseID: "kb-" + tenantID,
		DocumentID: documentID, DocumentVersionID: versionID, RequestID: "req", TraceID: "trace",
		IdempotencyKey: "pipeline-" + tenantID, Status: StatusParsing, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if err := db.Create(&models.StageRun{
		PipelineRunID: "pipe-" + tenantID, Stage: StageParse, Status: StagePending,
		IdempotencyKey: tenantID + ":parse", CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed stage: %v", err)
	}
}

func TestReconcileTenantRequeuesOnlyItsStages(t *testing.T) {
	db := newTestDB(t)
	cutoff := time.Now().Add(-time.Minute)
	seedStaleStage(t, db, "tenant-a", cutoff)
	seedStaleStage(t, db, "tenant-b", cutoff)

	service := &Service{db: db}
	report, err := service.ReconcileTenant(context.Background(), "tenant-a", time.Minute)
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if report.StagesRequeued != 1 {
		t.Fatalf("expected one stage requeued, got %+v", report)
	}
	var count int64
	if err := db.Model(&models.OutboxEvent{}).Where("tenant_id = ?", "tenant-a").Count(&count).Error; err != nil {
		t.Fatalf("count tenant a outbox: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected one tenant a outbox event, got %d", count)
	}
	count = 0
	if err := db.Model(&models.OutboxEvent{}).Where("tenant_id = ?", "tenant-b").Count(&count).Error; err != nil {
		t.Fatalf("count tenant b outbox: %v", err)
	}
	if count != 0 {
		t.Fatalf("tenant b was requeued: %d outbox events", count)
	}
}

func TestReconcileSkipsActiveInboxLeaseContinuesOnMissingAndProtectsCancelledOrRebuildingVersions(t *testing.T) {
	db := newTestDB(t)
	now := time.Now()
	staleAt := now.Add(-2 * time.Hour)
	liveLease := now.Add(30 * time.Minute)

	// 1. Slow PROCESSING stage whose task_inbox still has a live lease_until > now MUST NOT be requeued.
	seedStaleStage(t, db, "tenant-live", staleAt)
	if err := db.Model(&models.StageRun{}).Where("idempotency_key = ?", "tenant-live:parse").
		Update("status", StageProcessing).Error; err != nil {
		t.Fatalf("mark processing: %v", err)
	}
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: "tenant-live:parse", TaskType: TypeTask, Status: inboxProcessing,
		LeaseOwner: "slow-ocr-worker", LeaseUntil: &liveLease, CreatedAt: staleAt, UpdatedAt: staleAt,
	}).Error; err != nil {
		t.Fatalf("seed live inbox: %v", err)
	}

	// 2. Orphaned stage whose DocumentVersion was concurrently purged MUST be skipped (continue)
	//    without aborting reconciliation of subsequent valid stale stages.
	if err := db.Create(&models.PipelineRun{
		ID: "pipe-orphan", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-missing", DocumentVersionID: "ver-missing", RequestID: "r", TraceID: "t",
		IdempotencyKey: "pipe-orphan", Status: StatusParsing, CreatedAt: staleAt, UpdatedAt: staleAt,
	}).Error; err != nil {
		t.Fatalf("seed orphan pipeline: %v", err)
	}
	if err := db.Create(&models.StageRun{
		PipelineRunID: "pipe-orphan", Stage: StageParse, Status: StagePending,
		IdempotencyKey: "pipe-orphan:parse", CreatedAt: staleAt, UpdatedAt: staleAt,
	}).Error; err != nil {
		t.Fatalf("seed orphan stage: %v", err)
	}
	seedStaleStage(t, db, "tenant-a", staleAt)

	// 3. CANCELLED version and actively rebuilding STORED version with ready EvidencePackage
	//    MUST NOT be flipped back to EVIDENCE_READY by repairVersionStatuses.
	if err := db.Create(&models.Document{
		ID: "doc-cancelled", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "u",
		Filename: "c.md", MimeType: "text/markdown", Status: StatusCancelled, LatestVersionID: "ver-cancelled",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed cancelled doc: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-cancelled", DocumentID: "doc-cancelled", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h1", SizeBytes: 1, SourceObjectKey: "k1", Status: StatusCancelled,
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed cancelled version: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-cancelled", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-cancelled", ContentHash: "h1", ACLVersion: 1,
		Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed cancelled pkg: %v", err)
	}

	if err := db.Create(&models.Document{
		ID: "doc-rebuild", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "u",
		Filename: "r.xlsx", MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		Status: StatusStored, LatestVersionID: "ver-rebuild", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed rebuild doc: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-rebuild", DocumentID: "doc-rebuild", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h2", SizeBytes: 1, SourceObjectKey: "k2", Status: StatusStored,
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed rebuild version: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-rebuild", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-rebuild", ContentHash: "h2", ACLVersion: 1,
		Status: status.EvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed rebuild pkg: %v", err)
	}
	if err := db.Create(&models.PipelineRun{
		ID: "pipe-rebuild", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-rebuild", DocumentVersionID: "ver-rebuild", RequestID: "r2", TraceID: "t2",
		IdempotencyKey: "pipe-rebuild", Status: StatusStored, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed rebuild pipeline: %v", err)
	}

	report, err := (&Service{db: db}).Reconcile(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if report.StagesRequeued != 1 {
		t.Fatalf("StagesRequeued = %d, want 1 (skip live lease + skip missing version + requeue tenant-a)", report.StagesRequeued)
	}

	var liveStage models.StageRun
	if err := db.First(&liveStage, "idempotency_key = ?", "tenant-live:parse").Error; err != nil {
		t.Fatalf("load live stage: %v", err)
	}
	if liveStage.Status != StageProcessing {
		t.Fatalf("actively leased stage was reset to %q", liveStage.Status)
	}
	var liveOutbox int64
	db.Model(&models.OutboxEvent{}).Where("idempotency_key = ?", "tenant-live:parse").Count(&liveOutbox)
	if liveOutbox != 0 {
		t.Fatalf("actively leased stage was requeued into outbox: %d", liveOutbox)
	}

	var cancelledVer, rebuildVer models.DocumentVersion
	_ = db.First(&cancelledVer, "id = ?", "ver-cancelled")
	_ = db.First(&rebuildVer, "id = ?", "ver-rebuild")
	if cancelledVer.Status != StatusCancelled {
		t.Fatalf("CANCELLED version was flipped to %q", cancelledVer.Status)
	}
	if rebuildVer.Status != StatusStored {
		t.Fatalf("rebuilding STORED version was flipped to %q", rebuildVer.Status)
	}
	var rebuildDoc models.Document
	_ = db.First(&rebuildDoc, "id = ?", "doc-rebuild")
	if rebuildDoc.Status != StatusStored {
		t.Fatalf("rebuilding STORED document was flipped to %q", rebuildDoc.Status)
	}
}
