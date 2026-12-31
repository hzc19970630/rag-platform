package ops

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestPlatformSnapshotCountsBacklogAndLag(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.OutboxEvent{}, &models.TaskInbox{}, &models.ProjectionRun{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	old := now.Add(-10 * time.Minute)
	rows := []any{
		&models.OutboxEvent{TenantID: "t", AggregateType: "a", AggregateID: "1", EventType: "e", IdempotencyKey: "o1", Payload: "{}", Attempts: 1},
		&models.OutboxEvent{TenantID: "t", AggregateType: "a", AggregateID: "2", EventType: "e", IdempotencyKey: "o2", Payload: "{}", Attempts: 1, PublishedAt: &now},
		&models.OutboxEvent{TenantID: "t", AggregateType: "a", AggregateID: "3", EventType: "e", IdempotencyKey: "o3", Payload: "{}", Attempts: 10, LastError: "malformed payload"},
		&models.OutboxEvent{TenantID: "t", AggregateType: "a", AggregateID: "4", EventType: "e", IdempotencyKey: "o4", Payload: "{}", Attempts: 12, LastError: "exhausted"},
		&models.TaskInbox{IdempotencyKey: "i1", TaskType: "ingestion", Status: "PROCESSING", LeaseUntil: &past},
		&models.TaskInbox{IdempotencyKey: "i2", TaskType: "ingestion", Status: "PROCESSING", LeaseUntil: &future},
		&models.TaskInbox{IdempotencyKey: "i3", TaskType: "ingestion", Status: "SUCCEEDED", LeaseUntil: &past},
		&models.ProjectionRun{ID: "p1", TenantID: "t", KnowledgeBaseID: "kb", EvidencePackageID: "pkg", ProjectionType: "wiki", Status: "WIKI_PENDING", CreatedAt: old},
		&models.ProjectionRun{ID: "p2", TenantID: "t", KnowledgeBaseID: "kb", EvidencePackageID: "pkg", ProjectionType: "wiki", Status: "WIKI_READY", CreatedAt: old},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	snapshot, err := NewPostgresStore(db).PlatformSnapshot(context.Background(), now, 10)
	if err != nil {
		t.Fatalf("platform snapshot: %v", err)
	}
	if snapshot.OutboxBacklog != 1 {
		t.Fatalf("outbox backlog = %d, want 1", snapshot.OutboxBacklog)
	}
	if snapshot.OutboxParked != 2 {
		t.Fatalf("outbox parked = %d, want 2", snapshot.OutboxParked)
	}
	if snapshot.InboxExpiredLeases != 1 {
		t.Fatalf("expired inbox leases = %d, want 1", snapshot.InboxExpiredLeases)
	}
	if snapshot.ProjectionPendingRuns != 1 {
		t.Fatalf("pending projection runs = %d, want 1", snapshot.ProjectionPendingRuns)
	}
	if snapshot.ProjectionOldestPendingSeconds < 600 {
		t.Fatalf("projection lag = %f, want >= 600", snapshot.ProjectionOldestPendingSeconds)
	}
}

func TestSnapshotTenantIsolationInsideInTx(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.PipelineRun{},
		&models.StageRun{},
		&models.Message{},
		&models.TaskDeadLetter{},
		&models.OutboxEvent{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	since := now.Add(-time.Hour)
	rows := []any{
		&models.PipelineRun{ID: "pr-a", PipelineType: "ingestion", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "d-a", DocumentVersionID: "v-a", IdempotencyKey: "k-a", Status: "SUCCEEDED", CreatedAt: now, UpdatedAt: now},
		&models.PipelineRun{ID: "pr-b", PipelineType: "ingestion", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", DocumentID: "d-b", DocumentVersionID: "v-b", IdempotencyKey: "k-b", Status: "FAILED", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "pr-a", Stage: "parse", Status: "SUCCEEDED", IdempotencyKey: "s-a1", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "pr-a", Stage: "parse", Status: "FAILED", IdempotencyKey: "s-a2", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "pr-b", Stage: "parse", Status: "FAILED", IdempotencyKey: "s-b1", CreatedAt: now, UpdatedAt: now},
		&models.Message{ID: "m-a", ConversationID: "c-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "u-a", Role: "assistant", Status: "FAILED", CreatedAt: now, UpdatedAt: now},
		&models.Message{ID: "m-b", ConversationID: "c-b", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", UserID: "u-b", Role: "assistant", Status: "FAILED", CreatedAt: now, UpdatedAt: now},
		&models.TaskDeadLetter{IdempotencyKey: "dl-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "v-a", TaskType: "ingestion", Stage: "parse", Attempts: 3, LastError: "err", Payload: "{}", Status: "PENDING", CreatedAt: now, UpdatedAt: now},
		&models.TaskDeadLetter{IdempotencyKey: "dl-b", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", DocumentVersionID: "v-b", TaskType: "ingestion", Stage: "parse", Attempts: 3, LastError: "err", Payload: "{}", Status: "PENDING", CreatedAt: now, UpdatedAt: now},
		&models.OutboxEvent{TenantID: "tenant-a", AggregateType: "doc", AggregateID: "d-a", EventType: "e", IdempotencyKey: "ob-a", Payload: "{}", Attempts: 1},
		&models.OutboxEvent{TenantID: "tenant-a", AggregateType: "doc", AggregateID: "d-a-parked", EventType: "e", IdempotencyKey: "ob-a-parked", Payload: "{}", Attempts: 10, LastError: "poison pill"},
		&models.OutboxEvent{TenantID: "tenant-b", AggregateType: "doc", AggregateID: "d-b", EventType: "e", IdempotencyKey: "ob-b", Payload: "{}", Attempts: 1},
		&models.OutboxEvent{TenantID: "tenant-b", AggregateType: "doc", AggregateID: "d-b-parked", EventType: "e", IdempotencyKey: "ob-b-parked", Payload: "{}", Attempts: 10, LastError: "poison pill"},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	snap, err := NewPostgresStore(db).Snapshot(context.Background(), "tenant-a", since, 10)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Stages["parse"]["succeeded"] != 1 || snap.Stages["parse"]["failed"] != 1 || snap.ParseFailureRate != 0.5 {
		t.Fatalf("unexpected tenant-a parse stages/rate: stages=%+v rate=%v", snap.Stages, snap.ParseFailureRate)
	}
	if snap.ModelErrors24h != 1 || snap.DeadLetters["PENDING"] != 1 || snap.OutboxBacklog != 1 || snap.OutboxParked != 1 {
		t.Fatalf("unexpected tenant-a snapshot counts: %+v", snap)
	}
}
