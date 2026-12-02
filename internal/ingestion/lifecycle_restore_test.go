package ingestion

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openRestoreTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{},
		&models.StageRun{}, &models.EvidencePackage{}, &models.TaskInbox{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	return db
}

// A deletion that lands between the last stage commit and the pipeline
// completion leaves every stage SUCCEEDED, the evidence READY, and the pipeline
// row CANCELLED/deleted. Reappearance must settle that row; otherwise the
// document view reports CANCELLED forever. Regression for the M5 reappearance
// race.
func TestRestartDeletionCancelledPipelineSettlesFinishedRun(t *testing.T) {
	db := openRestoreTestDB(t)
	service := &Service{db: db}
	ctx := context.Background()
	now := time.Now().UTC()
	tenant := "t1"

	document := models.Document{
		ID: "doc-1", TenantID: tenant, KnowledgeBaseID: "kb-1", OwnerID: "u1",
		Filename: "alpha.md", MimeType: "text/markdown", Status: StatusEvidenceReady,
		LatestVersionID: "ver-1", CreatedAt: now, UpdatedAt: now,
	}
	version := models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-1", TenantID: tenant, KnowledgeBaseID: "kb-1",
		Version: 1, ContentHash: "hash", SizeBytes: 8, Status: StatusEvidenceReady,
		ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	pipeline := models.PipelineRun{
		ID: "pipe-1", PipelineType: "evidence", TenantID: tenant, KnowledgeBaseID: "kb-1",
		DocumentID: "doc-1", DocumentVersionID: "ver-1", RequestID: "req", TraceID: "trace",
		IdempotencyKey: "pipe-1", Status: StatusCancelled, ErrorCode: "deleted",
		ErrorMessage: "document deleted", CreatedAt: now, UpdatedAt: now,
	}
	evidence := models.EvidencePackage{
		ID: "pkg-1", TenantID: tenant, KnowledgeBaseID: "kb-1", DocumentVersionID: "ver-1",
		ContentHash: "hash", ACLVersion: 1, Status: StatusEvidenceReady,
		PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&document).Error; err != nil {
		t.Fatalf("create document: %v", err)
	}
	if err := db.Create(&version).Error; err != nil {
		t.Fatalf("create version: %v", err)
	}
	if err := db.Create(&pipeline).Error; err != nil {
		t.Fatalf("create pipeline: %v", err)
	}
	if err := db.Create(&evidence).Error; err != nil {
		t.Fatalf("create evidence: %v", err)
	}
	stages := make([]models.StageRun, 0, len(stageOrder))
	for _, stage := range stageOrder {
		stages = append(stages, models.StageRun{
			PipelineRunID: "pipe-1", Stage: stage, Status: StageSucceeded,
			IdempotencyKey: "pipe-1:" + stage, StartedAt: &now, CompletedAt: &now,
			CreatedAt: now, UpdatedAt: now,
		})
	}
	if err := db.Create(&stages).Error; err != nil {
		t.Fatalf("create stages: %v", err)
	}

	settled, err := service.restartDeletionCancelledPipeline(ctx, authz.Principal{TenantID: tenant}, "pipe-1")
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !settled {
		t.Fatalf("expected the finished pipeline to be settled")
	}
	var updated models.PipelineRun
	if err := db.First(&updated, "id = ?", "pipe-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if updated.Status != StatusEvidenceReady || updated.ErrorCode != "" {
		t.Fatalf("pipeline = %s/%s, want %s with no error", updated.Status, updated.ErrorCode, StatusEvidenceReady)
	}
}
