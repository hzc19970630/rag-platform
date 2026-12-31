package inboxlease

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newLeaseDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := models.MigrateAllSQLite(db); err != nil {
		t.Fatalf("migrate inbox: %v", err)
	}
	return db
}

func seedPipelineRun(t *testing.T, db *gorm.DB, id, tenantID string) {
	t.Helper()
	now := time.Now()
	if err := db.Create(&models.PipelineRun{
		ID: id, PipelineType: "ingestion", TenantID: tenantID,
		KnowledgeBaseID: "kb-1", DocumentID: "doc-1", DocumentVersionID: "dv-1",
		RequestID: "req-1", TraceID: "trace-1", IdempotencyKey: id,
		Status: "QUEUED", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create pipeline run %s: %v", id, err)
	}
}

func loadLeaseRow(t *testing.T, db *gorm.DB, key string) models.TaskInbox {
	t.Helper()
	var row models.TaskInbox
	if err := db.First(&row, "idempotency_key = ?", key).Error; err != nil {
		t.Fatalf("load inbox: %v", err)
	}
	return row
}

func TestClaimCopiesOwningRunTenant(t *testing.T) {
	db := newLeaseDB(t)
	now := time.Now()
	run := models.PipelineRun{
		ID: "pipe-tenant-a", PipelineType: "ingestion", TenantID: "tenant-a",
		KnowledgeBaseID: "kb-1", DocumentID: "doc-1", DocumentVersionID: "dv-1",
		RequestID: "req-1", TraceID: "trace-1", IdempotencyKey: "pipe-tenant-a",
		Status: "QUEUED", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("create pipeline run: %v", err)
	}
	ctx := context.Background()
	key := "pipe-tenant-a:parse"
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, New("owner-a", time.Minute)); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	row := loadLeaseRow(t, db, key)
	if row.TenantID == nil || *row.TenantID != "tenant-a" {
		t.Fatalf("new inbox row did not copy the run tenant: %v", row.TenantID)
	}

	legacyKey := "pipe-tenant-a:chunk"
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: legacyKey, TaskType: "document.ingestion.v1", Status: "FAILED",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create legacy inbox row: %v", err)
	}
	if claimed, err := Claim(ctx, db, legacyKey, "document.ingestion.v1", 0, New("owner-a", time.Minute)); err != nil || !claimed {
		t.Fatalf("legacy claim = %v, %v", claimed, err)
	}
	row = loadLeaseRow(t, db, legacyKey)
	if row.TenantID == nil || *row.TenantID != "tenant-a" {
		t.Fatalf("legacy inbox row was not backfilled with the run tenant: %v", row.TenantID)
	}

	unknownKey := "orphan:parse"
	if claimed, err := Claim(ctx, db, unknownKey, "document.ingestion.v1", 0, New("owner-a", time.Minute)); !errors.Is(err, ErrStaleDelivery) || claimed {
		t.Fatalf("claim for a missing run = %v, %v; want ErrStaleDelivery", claimed, err)
	}
	var orphans int64
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", unknownKey).Count(&orphans).Error; err != nil {
		t.Fatalf("count inbox: %v", err)
	}
	if orphans != 0 {
		t.Fatal("a stale delivery must not create an inbox row")
	}
}

// Non-prefixed idempotency keys have no owning run to resolve, so they keep a
// NULL tenant, whereas an unknown run:stage key is rejected as stale.
func TestClaimUnprefixedKeyKeepsNullTenantAndUnknownRunIsStale(t *testing.T) {
	db := newLeaseDB(t)
	key := "standalone-task"
	if claimed, err := Claim(context.Background(), db, key, "document.ingestion.v1", 0, New("owner-a", time.Minute)); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	row := loadLeaseRow(t, db, key)
	if row.TenantID != nil {
		t.Fatalf("unprefixed key must not attribute a tenant, got %q", *row.TenantID)
	}
	if claimed, err := Claim(context.Background(), db, "missing-run:parse", "document.ingestion.v1", 0, New("owner-a", time.Minute)); !errors.Is(err, ErrStaleDelivery) || claimed {
		t.Fatalf("unknown run:stage claim = (%v, %v), want (false, ErrStaleDelivery)", claimed, err)
	}
}

func TestRenewExtendsOnlyTheOwnerLease(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "run", "tenant-1")
	ctx := context.Background()
	key := "run:parse"
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, New("owner-a", time.Second)); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	before := loadLeaseRow(t, db, key)
	renewed, err := Renew(ctx, db, key, New("owner-a", time.Minute))
	if err != nil || !renewed {
		t.Fatalf("owner renew = %v, %v", renewed, err)
	}
	after := loadLeaseRow(t, db, key)
	if after.LeaseUntil == nil || after.LeaseUntil.Before(*before.LeaseUntil) {
		t.Fatalf("renew did not extend the lease: %v -> %v", before.LeaseUntil, after.LeaseUntil)
	}

	renewed, err = Renew(ctx, db, key, New("owner-b", time.Minute))
	if err != nil {
		t.Fatalf("foreign renew: %v", err)
	}
	if renewed {
		t.Fatal("a worker that does not own the lease must not renew it")
	}
}

func TestReleaseNeverClearsAnotherWorkersLease(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "run", "tenant-1")
	ctx := context.Background()
	key := "run:parse"
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, New("owner-a", time.Minute)); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if err := Release(ctx, db, key, "owner-b"); err != nil {
		t.Fatalf("foreign release: %v", err)
	}
	row := loadLeaseRow(t, db, key)
	if row.LeaseOwner != "owner-a" || row.LeaseUntil == nil {
		t.Fatalf("foreign release cleared the lease: owner=%q until=%v", row.LeaseOwner, row.LeaseUntil)
	}
	if err := Release(ctx, db, key, "owner-a"); err != nil {
		t.Fatalf("owner release: %v", err)
	}
	row = loadLeaseRow(t, db, key)
	if row.LeaseOwner != "" || row.LeaseUntil != nil {
		t.Fatalf("owner release did not clear the lease: owner=%q until=%v", row.LeaseOwner, row.LeaseUntil)
	}
	if row.Status != StatusProcessing {
		t.Fatalf("release must not change the status, got %q", row.Status)
	}
}

func TestKeepRenewsUntilStopped(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "run", "tenant-1")
	ctx := context.Background()
	key := "run:parse"
	lease := New("owner-a", 300*time.Millisecond)
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, lease); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	before := loadLeaseRow(t, db, key)
	stop := Keep(ctx, db, key, lease, func() { t.Error("lease unexpectedly lost") })
	defer stop()

	deadline := time.Now().Add(2 * time.Second)
	for {
		row := loadLeaseRow(t, db, key)
		if row.LeaseUntil != nil && row.LeaseUntil.After(before.LeaseUntil.Add(100*time.Millisecond)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat did not extend the lease: %v -> %v", before.LeaseUntil, row.LeaseUntil)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestKeepReportsLostLease(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "run", "tenant-1")
	ctx := context.Background()
	key := "run:parse"
	lease := New("owner-a", 300*time.Millisecond)
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, lease); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	lost := make(chan struct{})
	stop := Keep(ctx, db, key, lease, func() { close(lost) })
	defer stop()
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key).
		UpdateColumn("lease_owner", "owner-b").Error; err != nil {
		t.Fatalf("steal lease: %v", err)
	}
	select {
	case <-lost:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat did not report the lost lease")
	}
}

func TestKeepMarksLeaseLostWhenRenewErrorsExceedDeadline(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "run", "tenant-1")
	ctx := context.Background()
	key := "run:parse-db-outage"
	lease := New("owner-a", 120*time.Millisecond)
	if claimed, err := Claim(ctx, db, key, "document.ingestion.v1", 0, lease); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	// Inject persistent DB update failures simulating a database outage.
	const cbName = "test:fail_lease_renew"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		tx.AddError(errors.New("db connection lost"))
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = db.Callback().Update().Remove(cbName) }()

	lost := make(chan struct{})
	stop := Keep(ctx, db, key, lease, func() { close(lost) })
	defer stop()

	select {
	case <-lost:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat did not mark lease lost after renewal errors persisted past lease deadline")
	}
}

func TestTenantScopedClaimRenewRelease(t *testing.T) {
	db := newLeaseDB(t)
	seedPipelineRun(t, db, "pipe-t1", "t1")

	// Wrong tenant context must treat another tenant's run as stale (no cross-tenant visibility).
	ctxOther := tenantdb.WithTenant(context.Background(), "t2")
	if claimed, err := Claim(ctxOther, db, "pipe-t1:parse", "document.ingestion.v1", 0, New("owner-other", time.Minute)); !errors.Is(err, ErrStaleDelivery) || claimed {
		t.Fatalf("cross-tenant claim = (%v, %v), want (false, ErrStaleDelivery)", claimed, err)
	}

	// Owning tenant context succeeds across Claim, Renew, and Release.
	ctxOwn := tenantdb.WithTenant(context.Background(), "t1")
	lease := New("owner-t1", time.Minute)
	if claimed, err := Claim(ctxOwn, db, "pipe-t1:parse", "document.ingestion.v1", 0, lease); err != nil || !claimed {
		t.Fatalf("tenant-scoped claim = (%v, %v), want (true, nil)", claimed, err)
	}
	if renewed, err := Renew(ctxOwn, db, "pipe-t1:parse", lease); err != nil || !renewed {
		t.Fatalf("tenant-scoped renew = (%v, %v), want (true, nil)", renewed, err)
	}
	// Cross-tenant renew must fail closed.
	if renewed, err := Renew(ctxOther, db, "pipe-t1:parse", lease); err != nil || renewed {
		t.Fatalf("cross-tenant renew = (%v, %v), want (false, nil)", renewed, err)
	}
	if err := Release(ctxOwn, db, "pipe-t1:parse", lease.Owner); err != nil {
		t.Fatalf("tenant-scoped release = %v", err)
	}
	row := loadLeaseRow(t, db, "pipe-t1:parse")
	if row.LeaseOwner != "" || row.LeaseUntil != nil {
		t.Fatalf("expected lease cleared after tenant-scoped release, got owner=%q until=%v", row.LeaseOwner, row.LeaseUntil)
	}
}
