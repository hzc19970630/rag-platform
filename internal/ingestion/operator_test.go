package ingestion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type recordingPublisher struct {
	published []Task
	removed   []Task
	err       error
}

func (p *recordingPublisher) Publish(_ context.Context, task Task) error {
	p.published = append(p.published, task)
	return p.err
}

func (p *recordingPublisher) RemoveArchived(_ context.Context, task Task) error {
	p.removed = append(p.removed, task)
	return p.err
}

func seedDeadLetterFixture(t *testing.T, db *gorm.DB) Task {
	t.Helper()
	now := time.Now()
	if err := db.Create(&models.StageRun{
		PipelineRunID: "run-1", Stage: StageParse, Status: StageFailed, Attempts: 3,
		IdempotencyKey: "run-1:parse", ErrorCode: "parser_error", ErrorMessage: "bad bytes",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: "run-1:parse", TaskType: TypeTask, Status: inboxProcessing,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	return Task{
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-1",
			DocumentVersionID: "ver-1", StageRunID: "1", IdempotencyKey: "run-1:parse",
		},
		TaskType: TypeTask, Stage: StageParse,
	}
}

func TestDeadLetterWorkflow(t *testing.T) {
	db := newTestDB(t)
	if err := db.AutoMigrate(&models.AuditLog{}); err != nil {
		t.Fatalf("migrate audit logs: %v", err)
	}
	seedOperator(t, db, "tenant-a", "user-a", "owner")
	seedOperator(t, db, "tenant-a", "viewer-a", "viewer")
	publisher := &recordingPublisher{}
	inspector := NewTaskInspector(db, publisher)
	task := seedDeadLetterFixture(t, db)
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}

	if _, err := inspector.Inspect(ctx, principal, "  "); err == nil {
		t.Fatal("blank idempotency key must be rejected")
	}
	if err := inspector.RecordDeadLetter(ctx, task, errors.New("retry budget exhausted")); err != nil {
		t.Fatalf("RecordDeadLetter: %v", err)
	}
	var row models.TaskDeadLetter
	if err := db.First(&row, "idempotency_key = ?", "run-1:parse").Error; err != nil {
		t.Fatalf("load dead letter: %v", err)
	}
	if row.Status != deadLetterPending || row.Attempts != 3 || row.LastError != "retry budget exhausted" {
		t.Fatalf("dead letter = %+v", row)
	}
	if rows, err := inspector.ListDeadLetters(ctx, principal, "pending", 0); err != nil || len(rows) != 1 {
		t.Fatalf("ListDeadLetters = %d, %v", len(rows), err)
	}
	if rows, err := inspector.ListDeadLetters(ctx, principal, "", 1000); err != nil || len(rows) != 1 {
		t.Fatalf("ListDeadLetters unfiltered = %d, %v", len(rows), err)
	}
	if _, err := inspector.ListDeadLetters(ctx, authz.Principal{SubjectID: "viewer-a", TenantID: "tenant-a"}, "", 10); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer ListDeadLetters = %v, want forbidden", err)
	}

	if err := inspector.RetryDeadLetter(ctx, principal, row.ID); err != nil {
		t.Fatalf("RetryDeadLetter: %v", err)
	}
	if len(publisher.removed) != 1 || len(publisher.published) != 1 || publisher.published[0].Queue != "interactive" {
		t.Fatalf("publisher calls = removed=%v published=%+v", publisher.removed, publisher.published)
	}
	if err := db.First(&row, "id = ?", row.ID).Error; err != nil {
		t.Fatalf("reload dead letter: %v", err)
	}
	if row.Status != deadLetterRetrying {
		t.Fatalf("dead letter status = %s, want retrying", row.Status)
	}
	if err := inspector.RetryDeadLetter(ctx, principal, row.ID); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("second retry = %v, want conflict", err)
	}
	if err := inspector.RetryDeadLetter(ctx, principal, 9999); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing retry = %v, want not found", err)
	}

	if err := inspector.DiscardDeadLetter(ctx, principal, row.ID); err != nil {
		t.Fatalf("DiscardDeadLetter: %v", err)
	}
	if err := db.First(&row, "id = ?", row.ID).Error; err != nil {
		t.Fatalf("reload dead letter: %v", err)
	}
	if row.Status != deadLetterDiscarded || row.ResolvedAt == nil {
		t.Fatalf("discarded dead letter = %+v", row)
	}
	var audits int64
	if err := db.Model(&models.AuditLog{}).Where("tenant_id = ? AND resource_type = ?", "tenant-a", "dead_letter").Count(&audits).Error; err != nil {
		t.Fatalf("count operator audits: %v", err)
	}
	if audits != 2 {
		t.Fatalf("operator audits = %d, want 2", audits)
	}
}

func TestRetryDeadLetterRequiresOperator(t *testing.T) {
	db := newTestDB(t)
	seedOperator(t, db, "tenant-a", "user-a", "owner")
	inspector := NewTaskInspector(db, &recordingPublisher{})
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "api_key"}
	if err := inspector.RetryDeadLetter(context.Background(), principal, 1); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api key retry = %v, want forbidden", err)
	}
}

func TestCancelPipeline(t *testing.T) {
	db := newTestDB(t)
	if err := db.AutoMigrate(&models.AuditLog{}); err != nil {
		t.Fatalf("migrate audit logs: %v", err)
	}
	seedOperator(t, db, "tenant-a", "user-a", "owner")
	seedOperator(t, db, "tenant-a", "viewer-a", "viewer")
	now := time.Now()
	if err := db.Create(&models.PipelineRun{
		ID: "run-1", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-1",
		DocumentID: "doc-1", DocumentVersionID: "ver-1", IdempotencyKey: "run-1",
		Status: StatusParsing, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if err := db.Create(&[]models.StageRun{
		{PipelineRunID: "run-1", Stage: StageParse, Status: StageProcessing, IdempotencyKey: "run-1:parse", CreatedAt: now, UpdatedAt: now},
		{PipelineRunID: "run-1", Stage: StageNormalize, Status: StagePending, IdempotencyKey: "run-1:normalize", CreatedAt: now, UpdatedAt: now},
		{PipelineRunID: "run-1", Stage: StageChunk, Status: StageSucceeded, IdempotencyKey: "run-1:chunk", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed stages: %v", err)
	}
	inspector := NewTaskInspector(db, nil)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	if err := inspector.CancelPipeline(context.Background(), principal, "run-1"); err != nil {
		t.Fatalf("CancelPipeline: %v", err)
	}
	var pipeline models.PipelineRun
	if err := db.First(&pipeline, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipeline.Status != StatusCancelled || pipeline.ErrorCode != "cancelled" {
		t.Fatalf("pipeline = %+v", pipeline)
	}
	var cancelled, succeeded int64
	if err := db.Model(&models.StageRun{}).Where("pipeline_run_id = ? AND status = ?", "run-1", StageCancelled).Count(&cancelled).Error; err != nil {
		t.Fatalf("count cancelled stages: %v", err)
	}
	if err := db.Model(&models.StageRun{}).Where("pipeline_run_id = ? AND status = ?", "run-1", StageSucceeded).Count(&succeeded).Error; err != nil {
		t.Fatalf("count succeeded stages: %v", err)
	}
	if cancelled != 2 || succeeded != 1 {
		t.Fatalf("cancelled=%d succeeded=%d", cancelled, succeeded)
	}
	if err := inspector.CancelPipeline(context.Background(), principal, "missing"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing pipeline = %v, want not found", err)
	}
	if err := inspector.CancelPipeline(context.Background(), authz.Principal{SubjectID: "viewer-a", TenantID: "tenant-a"}, "run-1"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer cancel = %v, want forbidden", err)
	}
	if err := inspector.DiscardDeadLetter(context.Background(), principal, 9999); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing discard = %v, want not found", err)
	}
}

type hookPublisher struct {
	onPublish func(Task) error
	removed   []Task
}

func (p *hookPublisher) Publish(_ context.Context, task Task) error {
	if p.onPublish != nil {
		return p.onPublish(task)
	}
	return nil
}

func (p *hookPublisher) RemoveArchived(_ context.Context, task Task) error {
	p.removed = append(p.removed, task)
	return nil
}

// Regression test for R4: RetryDeadLetter must commit DB state updates
// (dead_letter=retrying, inbox.processed_at=NULL, stage=PENDING) BEFORE calling
// publisher.Publish so a fast worker never sees stale processed_at != NULL.
// If Publish fails, dead_letter.status rolls back so the operator can retry.
func TestRetryDeadLetterCommitsDBBeforePublishAndRollsBackOnPublishError(t *testing.T) {
	db := newTestDB(t)
	if err := db.AutoMigrate(&models.AuditLog{}); err != nil {
		t.Fatalf("migrate audit logs: %v", err)
	}
	seedOperator(t, db, "tenant-a", "user-a", "owner")
	task := seedDeadLetterFixture(t, db)
	now := time.Now()
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", task.IdempotencyKey).
		Updates(map[string]any{"status": inboxFailed, "processed_at": &now, "last_error": "bad bytes"}).Error; err != nil {
		t.Fatalf("mark inbox processed: %v", err)
	}

	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}

	var seenInboxProcessedAt *time.Time
	var seenStageStatus string
	var seenDeadStatus string
	publishErr := errors.New("redis unavailable")

	pub := &hookPublisher{}
	inspector := NewTaskInspector(db, pub)
	if err := inspector.RecordDeadLetter(ctx, task, errors.New("exhausted")); err != nil {
		t.Fatalf("RecordDeadLetter: %v", err)
	}
	var row models.TaskDeadLetter
	if err := db.First(&row, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("load dead letter: %v", err)
	}

	pub.onPublish = func(_ Task) error {
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
			t.Errorf("load inbox during Publish: %v", err)
		}
		seenInboxProcessedAt = inbox.ProcessedAt

		var stage models.StageRun
		if err := db.First(&stage, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
			t.Errorf("load stage during Publish: %v", err)
		}
		seenStageStatus = stage.Status

		var dl models.TaskDeadLetter
		if err := db.First(&dl, "id = ?", row.ID).Error; err != nil {
			t.Errorf("load dead letter during Publish: %v", err)
		}
		seenDeadStatus = dl.Status
		return publishErr
	}

	// First attempt: Publish fails -> DB updates were ALREADY committed before Publish,
	// and dead_letter, stage_run, and task_inbox are ALL restored so reconcile does
	// not observe contradictory PENDING / processed_at=NULL state.
	if err := inspector.RetryDeadLetter(ctx, principal, row.ID); !errors.Is(err, publishErr) {
		t.Fatalf("RetryDeadLetter(publish fail) = %v, want %v", err, publishErr)
	}
	if seenInboxProcessedAt != nil {
		t.Fatalf("Publish ran while task_inbox.processed_at was still non-NULL (%v)", seenInboxProcessedAt)
	}
	if seenStageStatus != StagePending || seenDeadStatus != deadLetterRetrying {
		t.Fatalf("state seen during Publish: stage=%s dead=%s, want PENDING/RETRYING", seenStageStatus, seenDeadStatus)
	}
	if err := db.First(&row, "id = ?", row.ID).Error; err != nil {
		t.Fatalf("reload dead letter after failed publish: %v", err)
	}
	if row.Status != deadLetterPending {
		t.Fatalf("dead letter stuck in %s after publish failure, want %s", row.Status, deadLetterPending)
	}
	var rolledBackStage models.StageRun
	if err := db.First(&rolledBackStage, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("reload stage after failed publish: %v", err)
	}
	if rolledBackStage.Status != StageFailed || rolledBackStage.ErrorCode != "parser_error" || rolledBackStage.ErrorMessage != "bad bytes" {
		t.Fatalf("stage_run not rolled back on publish failure: %+v", rolledBackStage)
	}
	var rolledBackInbox models.TaskInbox
	if err := db.First(&rolledBackInbox, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("reload inbox after failed publish: %v", err)
	}
	if rolledBackInbox.ProcessedAt == nil || rolledBackInbox.LastError != "bad bytes" {
		t.Fatalf("task_inbox not rolled back on publish failure: processedAt=%v lastError=%q", rolledBackInbox.ProcessedAt, rolledBackInbox.LastError)
	}

	// Second attempt: Publish succeeds -> dead_letter stays RETRYING.
	publishErr = nil
	if err := inspector.RetryDeadLetter(ctx, principal, row.ID); err != nil {
		t.Fatalf("RetryDeadLetter(success): %v", err)
	}
	if err := db.First(&row, "id = ?", row.ID).Error; err != nil {
		t.Fatalf("reload dead letter: %v", err)
	}
	if row.Status != deadLetterRetrying {
		t.Fatalf("dead letter status = %s, want %s", row.Status, deadLetterRetrying)
	}
}

// Regression test for R4: CancelPipeline must also transition the active
// DocumentVersion to StatusCancelled so running worker stages observe
// cancellation promptly.
func TestCancelPipelineCancelsActiveDocumentVersion(t *testing.T) {
	db := newTestDB(t)
	if err := db.AutoMigrate(&models.AuditLog{}); err != nil {
		t.Fatalf("migrate audit logs: %v", err)
	}
	seedOperator(t, db, "tenant-a", "user-a", "owner")
	now := time.Now()
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-cancel", DocumentID: "doc-cancel", TenantID: "tenant-a", KnowledgeBaseID: "kb-1",
		Version: 1, ContentHash: "h1", SizeBytes: 12, SourceObjectKey: "src-1",
		Status: StatusParsing, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := db.Create(&models.PipelineRun{
		ID: "run-cancel", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-1",
		DocumentID: "doc-cancel", DocumentVersionID: "ver-cancel", IdempotencyKey: "run-cancel",
		Status: StatusParsing, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if err := db.Create(&models.StageRun{
		PipelineRunID: "run-cancel", Stage: StageParse, Status: StageProcessing,
		IdempotencyKey: "run-cancel:parse", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed stage: %v", err)
	}

	inspector := NewTaskInspector(db, nil)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	if err := inspector.CancelPipeline(context.Background(), principal, "run-cancel"); err != nil {
		t.Fatalf("CancelPipeline: %v", err)
	}

	var version models.DocumentVersion
	if err := db.First(&version, "id = ?", "ver-cancel").Error; err != nil {
		t.Fatalf("reload version: %v", err)
	}
	if version.Status != StatusCancelled || version.ErrorCode != "cancelled" {
		t.Fatalf("DocumentVersion after CancelPipeline = %+v, want CANCELLED/cancelled", version)
	}
}
