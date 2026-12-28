package ops

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type fakeStore struct {
	snapshot         Snapshot
	platform         PlatformSnapshot
	connections      MCPConnectionsReport
	invocations      MCPInvocationsPage
	recorded         []MCPToolInvocationInput
	purgedCount      int64
	err              error
	lastTenant       string
	lastSince        time.Time
	lastAttempts     int
	lastPlatformTime time.Time
}

func (f *fakeStore) Snapshot(_ context.Context, tenantID string, since time.Time, attempts int) (Snapshot, error) {
	f.lastTenant = tenantID
	f.lastSince = since
	f.lastAttempts = attempts
	return f.snapshot, f.err
}

func (f *fakeStore) PlatformSnapshot(_ context.Context, now time.Time, attempts int) (PlatformSnapshot, error) {
	f.lastPlatformTime = now
	f.lastAttempts = attempts
	return f.platform, f.err
}

func (f *fakeStore) RecordMCPInvocation(_ context.Context, input MCPToolInvocationInput) error {
	f.recorded = append(f.recorded, input)
	return f.err
}

func (f *fakeStore) MCPConnections(_ context.Context, tenantID string, _, _ time.Time, windowDays int) (MCPConnectionsReport, error) {
	f.lastTenant = tenantID
	report := f.connections
	report.WindowDays = windowDays
	return report, f.err
}

func (f *fakeStore) ListMCPInvocations(_ context.Context, tenantID string, _ MCPInvocationsQuery) (MCPInvocationsPage, error) {
	f.lastTenant = tenantID
	return f.invocations, f.err
}

func (f *fakeStore) PurgeMCPInvocations(_ context.Context, _ time.Time, _ int) (int64, error) {
	return f.purgedCount, f.err
}

func TestServiceDelegatesToStore(t *testing.T) {
	store := &fakeStore{
		snapshot: Snapshot{OutboxBacklog: 3, ParseFailureRate: 0.5},
		platform: PlatformSnapshot{OutboxBacklog: 7},
	}
	service := NewService(store)
	since := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	snapshot, err := service.Snapshot(context.Background(), "tenant-a", since, 5)
	if err != nil || snapshot.OutboxBacklog != 3 || store.lastTenant != "tenant-a" || store.lastAttempts != 5 || !store.lastSince.Equal(since) {
		t.Fatalf("Snapshot = %+v, %v, store=%+v", snapshot, err, store)
	}
	platform, err := service.PlatformSnapshot(context.Background(), since, 9)
	if err != nil || platform.OutboxBacklog != 7 || store.lastAttempts != 9 || !store.lastPlatformTime.Equal(since) {
		t.Fatalf("PlatformSnapshot = %+v, %v, store=%+v", platform, err, store)
	}
	store.err = errors.New("store down")
	if _, err := service.Snapshot(context.Background(), "tenant-a", since, 5); err == nil {
		t.Fatal("Snapshot must propagate the store error")
	}
	if _, err := service.PlatformSnapshot(context.Background(), since, 5); err == nil {
		t.Fatal("PlatformSnapshot must propagate the store error")
	}
}

func TestPostgresSnapshotCountsTenantSignals(t *testing.T) {
	db := openOpsDB(t)
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	seed := []any{
		&models.PipelineRun{ID: "run-a", PipelineType: "evidence", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-a", IdempotencyKey: "run-a", Status: "PARSED", CreatedAt: now, UpdatedAt: now},
		&models.PipelineRun{ID: "run-b", PipelineType: "evidence", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", DocumentID: "doc-b", DocumentVersionID: "ver-b", IdempotencyKey: "run-b", Status: "PARSED", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "run-a", Stage: "parse", Status: "SUCCEEDED", IdempotencyKey: "run-a:parse", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "run-a", Stage: "parse", Status: "FAILED", IdempotencyKey: "run-a:parse-2", CreatedAt: now, UpdatedAt: now},
		&models.StageRun{PipelineRunID: "run-b", Stage: "parse", Status: "FAILED", IdempotencyKey: "run-b:parse", CreatedAt: now, UpdatedAt: now},
		&models.Message{ID: "msg-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: "conv-a", UserID: "user-a", RequestID: "req-a", Role: "assistant", Status: "FAILED", Content: "x", CreatedAt: now, UpdatedAt: now},
		&models.TaskDeadLetter{IdempotencyKey: "dl-a", TenantID: "tenant-a", Status: "PENDING", TaskType: "t", Stage: "parse", Payload: "{}", CreatedAt: now, UpdatedAt: now},
		&models.TaskDeadLetter{IdempotencyKey: "dl-b", TenantID: "tenant-a", Status: "RETRYING", TaskType: "t", Stage: "parse", Payload: "{}", CreatedAt: now, UpdatedAt: now},
		&models.TaskDeadLetter{IdempotencyKey: "dl-c", TenantID: "tenant-b", Status: "PENDING", TaskType: "t", Stage: "parse", Payload: "{}", CreatedAt: now, UpdatedAt: now},
		&models.OutboxEvent{TenantID: "tenant-a", AggregateType: "a", AggregateID: "1", EventType: "e", IdempotencyKey: "o1", Payload: "{}", Attempts: 1},
		&models.OutboxEvent{TenantID: "tenant-a", AggregateType: "a", AggregateID: "2", EventType: "e", IdempotencyKey: "o2", Payload: "{}", Attempts: 1, PublishedAt: &now},
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	snapshot, err := NewPostgresStore(db).Snapshot(context.Background(), "tenant-a", since, 10)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snapshot.ParseFailureRate != 0.5 || snapshot.ModelErrors24h != 1 || snapshot.OutboxBacklog != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.Stages["parse"]["succeeded"] != 1 || snapshot.Stages["parse"]["failed"] != 1 {
		t.Fatalf("stage counts = %+v", snapshot.Stages)
	}
	if snapshot.DeadLetters["PENDING"] != 1 || snapshot.DeadLetters["RETRYING"] != 1 {
		t.Fatalf("dead letters = %+v", snapshot.DeadLetters)
	}
}

func TestPostgresSnapshotErrors(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	store := NewPostgresStore(db)
	if _, err := store.Snapshot(context.Background(), "tenant-a", time.Now(), 10); err == nil {
		t.Fatal("Snapshot must fail without its tables")
	}
	if _, err := store.PlatformSnapshot(context.Background(), time.Now(), 10); err == nil {
		t.Fatal("PlatformSnapshot must fail without its tables")
	}
}

func openOpsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.APIKey{}, &models.MCPToolInvocation{},
		&models.PipelineRun{}, &models.StageRun{}, &models.Message{}, &models.TaskDeadLetter{}, &models.OutboxEvent{},
	); err != nil {
		t.Fatalf("migrate ops tables: %v", err)
	}
	return db
}

func TestPostgresMCPConnectionsAggregationTenantIsolationAndPurge(t *testing.T) {
	db := openOpsDB(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	limit60 := 60
	revokedAt := now.Add(-time.Hour)
	seed := []any{
		&models.APIKey{ID: "key-a1", TenantID: "tenant-a", CreatedBy: "owner-a", Name: "mcp-a1", KeyPrefix: "rk_a1", KeyHash: "ha1", Capabilities: `["knowledge_base:read","chat"]`, KnowledgeBaseIDs: `["kb-a"]`, RateLimitPerMinute: &limit60, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now},
		&models.APIKey{ID: "key-a2", TenantID: "tenant-a", CreatedBy: "owner-a", Name: "mcp-a2", KeyPrefix: "rk_a2", KeyHash: "ha2", Capabilities: `["chat"]`, KnowledgeBaseIDs: `[]`, RevokedAt: &revokedAt, CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now},
		&models.APIKey{ID: "key-b1", TenantID: "tenant-b", CreatedBy: "owner-b", Name: "mcp-b1", KeyPrefix: "rk_b1", KeyHash: "hb1", Capabilities: `["chat"]`, KnowledgeBaseIDs: `["kb-b"]`, CreatedAt: now, UpdatedAt: now},
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	svc := NewService(NewPostgresStore(db))
	ctx := context.Background()
	events := []MCPToolInvocationInput{
		{TenantID: "tenant-a", APIKeyID: "key-a1", ActorID: "owner-a", ToolName: "search", ClientName: "Cursor/1.0", Method: "POST", Path: "/api/v1/search", StatusCode: 200, Outcome: "ok", DurationMS: 10, CreatedAt: now.Add(-5 * time.Minute)},
		{TenantID: "tenant-a", APIKeyID: "key-a1", ActorID: "owner-a", ToolName: "search", ClientName: "Cursor/1.0", Method: "POST", Path: "/api/v1/search", StatusCode: 200, Outcome: "ok", DurationMS: 20, CreatedAt: now.Add(-4 * time.Minute)},
		{TenantID: "tenant-a", APIKeyID: "key-a1", ActorID: "owner-a", ToolName: "ask", ClientName: "Cursor/1.0", Method: "POST", Path: "/api/v1/sessions/s1/messages", StatusCode: 200, Outcome: "ok", DurationMS: 200, CreatedAt: now.Add(-3 * time.Minute)},
		{TenantID: "tenant-a", APIKeyID: "key-a1", ActorID: "owner-a", ToolName: "search", ClientName: "Cursor/1.0", Method: "POST", Path: "/api/v1/search", StatusCode: 403, Outcome: "denied", ErrorCode: "forbidden", DurationMS: 5, CreatedAt: now.Add(-2 * time.Minute)},
		{TenantID: "tenant-a", APIKeyID: "key-a1", ActorID: "owner-a", ToolName: "search", ClientName: "Cursor/1.0", Method: "POST", Path: "/api/v1/search", StatusCode: 429, Outcome: "rate_limited", ErrorCode: "rate_limited", DurationMS: 2, CreatedAt: now.Add(-1 * time.Minute)},
		{TenantID: "tenant-b", APIKeyID: "key-b1", ActorID: "owner-b", ToolName: "search", ClientName: "Qoder/2.0", Method: "POST", Path: "/api/v1/search", StatusCode: 504, Outcome: "timeout", ErrorCode: "timeout", DurationMS: 5000, CreatedAt: now.Add(-1 * time.Minute)},
		{TenantID: "tenant-a", APIKeyID: "key-a2", ActorID: "owner-a", ToolName: "list_documents", Method: "GET", Path: "/api/v1/knowledge-bases/kb-a/documents", StatusCode: 200, Outcome: "ok", DurationMS: 12, CreatedAt: now.Add(-40 * 24 * time.Hour)},
	}
	for _, ev := range events {
		if err := svc.RecordMCPInvocation(ctx, ev); err != nil {
			t.Fatalf("RecordMCPInvocation: %v", err)
		}
	}

	report, err := svc.MCPConnections(ctx, "tenant-a", now, 30)
	if err != nil {
		t.Fatalf("MCPConnections: %v", err)
	}
	if report.Totals.TotalConnections != 2 || report.Totals.ActiveConnections != 1 || report.Totals.RevokedConnections != 1 {
		t.Fatalf("totals connections = %+v", report.Totals)
	}
	if report.Totals.TotalCalls != 5 || report.Totals.SuccessCount != 3 || report.Totals.Denied403Count != 1 || report.Totals.RateLimited429Count != 1 {
		t.Fatalf("totals calls = %+v", report.Totals)
	}
	if len(report.Connections) != 2 || report.Connections[0].APIKeyID != "key-a1" {
		t.Fatalf("connections = %+v", report.Connections)
	}
	c1 := report.Connections[0]
	if c1.RateLimitPerMinute == nil || *c1.RateLimitPerMinute != 60 || c1.LastClient != "Cursor/1.0" || c1.LastErrorCode != "rate_limited" {
		t.Fatalf("key-a1 summary = %+v", c1)
	}
	if c1.P95LatencyMS != 200 || len(c1.Tools) != 2 {
		t.Fatalf("key-a1 p95/tools = %+v", c1)
	}

	page, err := svc.ListMCPInvocations(ctx, "tenant-a", MCPInvocationsQuery{APIKeyID: "key-a1", Limit: 10})
	if err != nil || page.Total != 5 || len(page.Items) != 5 {
		t.Fatalf("ListMCPInvocations = %+v, err=%v", page, err)
	}
	for _, item := range page.Items {
		if item.TenantID != "tenant-a" {
			t.Fatalf("cross-tenant leak in invocations: %+v", item)
		}
	}

	purged, err := svc.PurgeMCPInvocations(ctx, now.Add(-35*24*time.Hour), 10)
	if err != nil || purged != 1 {
		t.Fatalf("PurgeMCPInvocations = (%d, %v), want (1, nil)", purged, err)
	}
}
