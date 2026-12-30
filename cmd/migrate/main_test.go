package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMigrateDBState struct {
	mu          sync.Mutex
	tableExists bool
	hasChecksum bool
	applied     [][2]string
	blockLock   bool
	executedSQL []string
	queriedSQL  []string
}

type fakeMigrateConnector struct {
	state *fakeMigrateDBState
}

func (c *fakeMigrateConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeMigrateConn{state: c.state}, nil
}

func (c *fakeMigrateConnector) Driver() driver.Driver { return nil }

type fakeMigrateConn struct {
	state *fakeMigrateDBState
}

func (c *fakeMigrateConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *fakeMigrateConn) Close() error              { return nil }
func (c *fakeMigrateConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

func (c *fakeMigrateConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.executedSQL = append(c.state.executedSQL, query)
	block := c.state.blockLock
	c.state.mu.Unlock()

	if block && strings.Contains(query, "pg_advisory_lock") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return driver.RowsAffected(1), nil
}

func (c *fakeMigrateConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.queriedSQL = append(c.state.queriedSQL, query)
	tableExists := c.state.tableExists
	hasChecksum := c.state.hasChecksum
	applied := append([][2]string(nil), c.state.applied...)
	c.state.mu.Unlock()

	switch {
	case strings.Contains(query, "information_schema.tables"):
		return &fakeRows{cols: []string{"exists"}, rows: [][]driver.Value{{tableExists}}}, nil
	case strings.Contains(query, "information_schema.columns"):
		return &fakeRows{cols: []string{"exists"}, rows: [][]driver.Value{{hasChecksum}}}, nil
	case strings.Contains(query, "FROM schema_migrations"):
		out := make([][]driver.Value, 0, len(applied))
		for _, pair := range applied {
			out = append(out, []driver.Value{pair[0], pair[1]})
		}
		return &fakeRows{cols: []string{"version", "checksum"}, rows: out}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

type fakeRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestReadMigrationFilesNormalizesCRLFChecksums(t *testing.T) {
	dirLF := t.TempDir()
	dirCRLF := t.TempDir()
	sqlLF := "CREATE TABLE demo (\n  id TEXT PRIMARY KEY\n);\n"
	sqlCRLF := strings.ReplaceAll(sqlLF, "\n", "\r\n")

	if err := os.WriteFile(filepath.Join(dirLF, "0001_init.sql"), []byte(sqlLF), 0o644); err != nil {
		t.Fatalf("write LF sql: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirCRLF, "0001_init.sql"), []byte(sqlCRLF), 0o644); err != nil {
		t.Fatalf("write CRLF sql: %v", err)
	}

	filesLF, err := readMigrationFiles(dirLF)
	if err != nil {
		t.Fatalf("read LF dir: %v", err)
	}
	filesCRLF, err := readMigrationFiles(dirCRLF)
	if err != nil {
		t.Fatalf("read CRLF dir: %v", err)
	}
	if len(filesLF) != 1 || len(filesCRLF) != 1 {
		t.Fatalf("unexpected file counts: lf=%d crlf=%d", len(filesLF), len(filesCRLF))
	}
	if filesLF[0].checksum != filesCRLF[0].checksum {
		t.Fatalf("CRLF checksum drifted from LF: lf=%s crlf=%s", filesLF[0].checksum, filesCRLF[0].checksum)
	}
}

func TestLockMigrationsRespectsTimeoutAndEnvValidation(t *testing.T) {
	t.Setenv("MIGRATE_LOCK_TIMEOUT_SECONDS", "")
	if got, err := migrateLockTimeout(); err != nil || got != defaultMigrateLockTimeout {
		t.Fatalf("default timeout = (%v, %v), want (%v, nil)", got, err, defaultMigrateLockTimeout)
	}
	t.Setenv("MIGRATE_LOCK_TIMEOUT_SECONDS", "15")
	if got, err := migrateLockTimeout(); err != nil || got != 15*time.Second {
		t.Fatalf("custom timeout = (%v, %v), want (15s, nil)", got, err)
	}
	for _, bad := range []string{"0", "-5", "abc"} {
		t.Setenv("MIGRATE_LOCK_TIMEOUT_SECONDS", bad)
		if _, err := migrateLockTimeout(); err == nil {
			t.Fatalf("expected error for invalid MIGRATE_LOCK_TIMEOUT_SECONDS=%q", bad)
		}
	}

	state := &fakeMigrateDBState{blockLock: true}
	db := sql.OpenDB(&fakeMigrateConnector{state: state})
	defer db.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	started := time.Now()
	_, err := lockMigrationsWithTimeout(context.Background(), db, 60*time.Millisecond, logger)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on blocked advisory lock, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("advisory lock wait took too long: %v", elapsed)
	}
}

func TestCheckModeIsStrictlyReadOnlyWithNoDDLOrAdvisoryLocks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_init.sql"), []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatalf("write sql: %v", err)
	}
	files, err := readMigrationFiles(dir)
	if err != nil {
		t.Fatalf("readMigrationFiles: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	assertReadOnly := func(t *testing.T, state *fakeMigrateDBState) {
		t.Helper()
		state.mu.Lock()
		execs := append([]string(nil), state.executedSQL...)
		queries := append([]string(nil), state.queriedSQL...)
		state.mu.Unlock()
		if len(execs) != 0 {
			t.Fatalf("-check mode must never call ExecContext (DDL/locks/writes), got %v", execs)
		}
		for _, q := range queries {
			upper := strings.ToUpper(q)
			for _, forbidden := range []string{"CREATE ", "ALTER ", "INSERT ", "UPDATE ", "DELETE ", "PG_ADVISORY_LOCK"} {
				if strings.Contains(upper, forbidden) {
					t.Fatalf("-check mode executed forbidden statement %q: %s", forbidden, q)
				}
			}
		}
	}

	// 1. Fresh DB without schema_migrations returns pending cleanly without CREATE TABLE.
	stateMissing := &fakeMigrateDBState{tableExists: false}
	dbMissing := sql.OpenDB(&fakeMigrateConnector{state: stateMissing})
	defer dbMissing.Close()
	if err := runMigrations(context.Background(), dbMissing, dir, logger, true); err == nil || !strings.Contains(err.Error(), "0001_init is not applied") {
		t.Fatalf("missing table check = %v, want pending error", err)
	}
	assertReadOnly(t, stateMissing)

	// 2. Legacy schema_migrations without checksum column checks cleanly without ALTER TABLE.
	stateLegacy := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: false,
		applied:     [][2]string{{"0001_init", ""}},
	}
	dbLegacy := sql.OpenDB(&fakeMigrateConnector{state: stateLegacy})
	defer dbLegacy.Close()
	if err := runMigrations(context.Background(), dbLegacy, dir, logger, true); err != nil {
		t.Fatalf("legacy schema check failed: %v", err)
	}
	assertReadOnly(t, stateLegacy)

	// 3. Matching checksum passes read-only; mismatched checksum fails read-only.
	stateOK := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: true,
		applied:     [][2]string{{"0001_init", files[0].checksum}},
	}
	dbOK := sql.OpenDB(&fakeMigrateConnector{state: stateOK})
	defer dbOK.Close()
	if err := runMigrations(context.Background(), dbOK, dir, logger, true); err != nil {
		t.Fatalf("matching checksum check failed: %v", err)
	}
	assertReadOnly(t, stateOK)

	stateDrift := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: true,
		applied:     [][2]string{{"0001_init", "deadbeef"}},
	}
	dbDrift := sql.OpenDB(&fakeMigrateConnector{state: stateDrift})
	defer dbDrift.Close()
	if err := runMigrations(context.Background(), dbDrift, dir, logger, true); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("drifted checksum check = %v, want checksum mismatch", err)
	}
	assertReadOnly(t, stateDrift)
}
