package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestLockResourceXactIsNoopOutsidePostgres(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return LockResourceXact(tx, "kb:tenant-a:kb-a", time.Second)
	}); err != nil {
		t.Fatalf("sqlite lock must be a no-op: %v", err)
	}
}

func TestLockResourceXactUses64BitHashAndRestoresLockTimeout(t *testing.T) {
	rec := &auditOrderRecorder{prevLockTimeout: "12s"}
	sqlDB := sql.OpenDB(&auditFakeConnector{rec: rec})
	defer sqlDB.Close()

	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake pg: %v", err)
	}

	if err := LockResourceXact(db.WithContext(context.Background()), "kb:tenant-a:kb-1", 2*time.Second); err != nil {
		t.Fatalf("LockResourceXact: %v", err)
	}
	if len(rec.execs) != 3 {
		t.Fatalf("expected set lock_timeout, advisory lock, restore lock_timeout; got %v", rec.execs)
	}
	if !strings.Contains(rec.execs[0], "set_config('lock_timeout'") || !strings.Contains(rec.execs[0], "2000ms") && len(rec.execArgs[0]) == 0 {
		t.Fatalf("unexpected set lock_timeout query: %q args=%v", rec.execs[0], rec.execArgs[0])
	}
	if !strings.Contains(rec.execs[1], "hashtextextended") || strings.Contains(rec.execs[1], "hashtext(") {
		t.Fatalf("expected 64-bit hashtextextended in advisory lock, got %q", rec.execs[1])
	}
	if !strings.Contains(rec.execs[2], "set_config('lock_timeout'") || len(rec.execArgs[2]) == 0 || rec.execArgs[2][0] != "12s" {
		t.Fatalf("expected outer lock_timeout restored to 12s, got query=%q args=%v", rec.execs[2], rec.execArgs[2])
	}

	// SQLSTATE 55P03 maps to apperror.ErrConflict and does not attempt restore on aborted tx.
	rec.execs = nil
	rec.execArgs = nil
	rec.failLockState = "55P03"
	if err := LockResourceXact(db.WithContext(context.Background()), "kb:tenant-a:kb-1", time.Second); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("55P03 lock timeout = %v, want ErrConflict", err)
	}
	if len(rec.execs) != 2 {
		t.Fatalf("aborted 55P03 tx must not attempt restore set_config, got execs=%v", rec.execs)
	}
}
