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
	mu            sync.Mutex
	tableExists   bool
	hasChecksum   bool
	applied       [][2]string
	blockLock     bool
	allowTx       bool
	beginCalls    int
	commitCalls   int
	rollbackCalls int
	failOnSubstr  string
	executedSQL   []string
	queriedSQL    []string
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
func (c *fakeMigrateConn) Close() error { return nil }
func (c *fakeMigrateConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *fakeMigrateConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.beginCalls++
	allowTx := c.state.allowTx
	c.state.mu.Unlock()
	if !allowTx {
		return nil, errors.New("transactions are disabled in this fake DB")
	}
	return &fakeMigrateTx{state: c.state}, nil
}

type fakeMigrateTx struct {
	state *fakeMigrateDBState
}

func (tx *fakeMigrateTx) Commit() error {
	tx.state.mu.Lock()
	tx.state.commitCalls++
	tx.state.mu.Unlock()
	return nil
}

func (tx *fakeMigrateTx) Rollback() error {
	tx.state.mu.Lock()
	tx.state.rollbackCalls++
	tx.state.mu.Unlock()
	return nil
}

func (c *fakeMigrateConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.executedSQL = append(c.state.executedSQL, query)
	block := c.state.blockLock
	failOn := c.state.failOnSubstr
	c.state.mu.Unlock()

	if block && strings.Contains(query, "pg_advisory_lock") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if failOn != "" && strings.Contains(query, failOn) {
		return nil, errors.New("injected exec failure: " + failOn)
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
	case strings.Contains(query, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version"):
		return &fakeRows{cols: []string{"exists"}, rows: [][]driver.Value{{len(applied) > 0}}}, nil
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

func TestRequiresNonTransactionalDetection(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "explicit directive with space",
			sql:  "-- migrate: no-transaction\nCREATE INDEX idx_a ON t(a);\n",
			want: true,
		},
		{
			name: "explicit directive compact uppercase",
			sql:  "--   MIGRATE:no-transaction   required for vacuum\nVACUUM ANALYZE chunks;\n",
			want: true,
		},
		{
			name: "create index concurrently",
			sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_a ON chunks(tenant_id);\n",
			want: true,
		},
		{
			name: "create unique index concurrently multiline with block comment",
			sql:  "create /* keep online */ unique\n  index\n  concurrently idx_u on docs(id);\n",
			want: true,
		},
		{
			name: "drop index concurrently as second statement",
			sql:  "SET lock_timeout = '5s';\nDROP INDEX CONCURRENTLY IF EXISTS idx_old;\n",
			want: true,
		},
		{
			name: "normal create index stays transactional",
			sql:  "CREATE INDEX IF NOT EXISTS idx_normal ON chunks(tenant_id);\n",
			want: false,
		},
		{
			name: "concurrently mentioned only in line comment",
			sql:  "-- CREATE INDEX CONCURRENTLY idx_comment ON chunks(tenant_id);\nCREATE INDEX idx_real ON chunks(tenant_id);\n",
			want: false,
		},
		{
			name: "concurrently mentioned only in nested block comment",
			sql:  "/* outer /* DROP INDEX CONCURRENTLY idx_x; */ CREATE INDEX CONCURRENTLY idx_y; */\nSELECT 1;\n",
			want: false,
		},
		{
			name: "concurrently and directive inside single-quoted string",
			sql:  "INSERT INTO notes (body) VALUES ('-- migrate: no-transaction\nCREATE INDEX CONCURRENTLY idx_s ON t(a)');\n",
			want: false,
		},
		{
			name: "concurrently inside escape string literal",
			sql:  "SELECT E'it\\'s CREATE INDEX CONCURRENTLY';\n",
			want: false,
		},
		{
			name: "concurrently inside dollar-quoted DO block",
			sql:  "DO $body$\nBEGIN\n  RAISE NOTICE 'CREATE INDEX CONCURRENTLY';\nEND\n$body$;\n",
			want: false,
		},
		{
			name: "non-matching migrate comment",
			sql:  "-- migrate: transactional\nCREATE TABLE demo (id TEXT PRIMARY KEY);\n",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requiresNonTransactional(tc.sql); got != tc.want {
				t.Fatalf("requiresNonTransactional(%q) = %v, want %v", tc.sql, got, tc.want)
			}
		})
	}
}

func TestSplitSQLStatementsHandlesQuotesDollarBlocksAndComments(t *testing.T) {
	sqlText := `
-- migrate: no-transaction
-- leading comment with ; semicolon
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_one ON chunks (tenant_id) WHERE note <> 'a;b''c';

/* nested /* comment ; */ with ; semicolon */
DO $$
BEGIN
    PERFORM 'inside;dollar';
    EXECUTE format('SELECT %L', 'a;b');
END
$$;

DO $tag_1$
BEGIN
    -- $1 positional param and semicolon inside tagged dollar quote
    RAISE NOTICE 'val=%; $1', E'esc\';still';
END
$tag_1$;

CREATE UNIQUE INDEX CONCURRENTLY "idx;quoted" ON docs (id);
;;
-- trailing comment only with ;
`
	got := splitSQLStatements(sqlText)
	if len(got) != 4 {
		t.Fatalf("splitSQLStatements returned %d statements, want 4:\n%#v", len(got), got)
	}
	if !strings.Contains(got[0], "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_one") || !strings.Contains(got[0], "'a;b''c'") {
		t.Fatalf("unexpected stmt[0]: %q", got[0])
	}
	if !strings.Contains(got[1], "DO $$") || !strings.Contains(got[1], "PERFORM 'inside;dollar';") {
		t.Fatalf("unexpected stmt[1]: %q", got[1])
	}
	if !strings.Contains(got[2], "DO $tag_1$") || !strings.Contains(got[2], `E'esc\';still'`) {
		t.Fatalf("unexpected stmt[2]: %q", got[2])
	}
	if !strings.Contains(got[3], `CREATE UNIQUE INDEX CONCURRENTLY "idx;quoted"`) {
		t.Fatalf("unexpected stmt[3]: %q", got[3])
	}

	// Trailing statement without semicolon is still returned.
	noSemi := splitSQLStatements("DROP INDEX CONCURRENTLY IF EXISTS idx_tail")
	if len(noSemi) != 1 || noSemi[0] != "DROP INDEX CONCURRENTLY IF EXISTS idx_tail" {
		t.Fatalf("unexpected no-semicolon split: %#v", noSemi)
	}
}

func TestRunMigrationsExecutesConcurrentlyWithoutBeginTx(t *testing.T) {
	dir := t.TempDir()
	concurrentSQL := strings.Join([]string{
		"-- Online index creation",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_a ON chunks (tenant_id);",
		"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_b ON docs (id);",
		"-- trailing comment",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "0066_online_idx.sql"), []byte(concurrentSQL), 0o644); err != nil {
		t.Fatalf("write concurrent migration: %v", err)
	}

	// allowTx=false guarantees any accidental BeginTx call fails the test immediately.
	state := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: false}
	db := sql.OpenDB(&fakeMigrateConnector{state: state})
	defer db.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := runMigrations(context.Background(), db, dir, logger, false); err != nil {
		t.Fatalf("runMigrations non-transactional failed: %v", err)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.beginCalls != 0 {
		t.Fatalf("expected 0 BeginTx calls for CONCURRENTLY migration, got %d", state.beginCalls)
	}
	// Verify both index statements ran separately followed by schema_migrations insert.
	idxA, idxB, idxRecord := -1, -1, -1
	for i, q := range state.executedSQL {
		switch {
		case strings.Contains(q, "idx_a"):
			idxA = i
		case strings.Contains(q, "idx_b"):
			idxB = i
		case strings.Contains(q, "INSERT INTO schema_migrations (version, checksum, applied_at)"):
			idxRecord = i
		}
	}
	if idxA < 0 || idxB <= idxA || idxRecord <= idxB {
		t.Fatalf("unexpected non-transactional exec order (idxA=%d idxB=%d idxRecord=%d): %v", idxA, idxB, idxRecord, state.executedSQL)
	}
}

func TestApplyMigrationDirectiveAndErrorStopsBeforeRecording(t *testing.T) {
	dir := t.TempDir()
	sqlText := "-- migrate: no-transaction\nSELECT 1;\nSELECT fail_here;\n"
	path := filepath.Join(dir, "0067_directive.sql")
	if err := os.WriteFile(path, []byte(sqlText), 0o644); err != nil {
		t.Fatalf("write sql: %v", err)
	}
	files, err := readMigrationFiles(dir)
	if err != nil {
		t.Fatalf("readMigrationFiles: %v", err)
	}

	state := &fakeMigrateDBState{allowTx: false, failOnSubstr: "fail_here"}
	db := sql.OpenDB(&fakeMigrateConnector{state: state})
	defer db.Close()

	err = applyMigration(context.Background(), db, files[0])
	if err == nil || !strings.Contains(err.Error(), "statement 2") {
		t.Fatalf("expected statement 2 error, got %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.beginCalls != 0 {
		t.Fatalf("expected 0 BeginTx calls, got %d", state.beginCalls)
	}
	for _, q := range state.executedSQL {
		if strings.Contains(q, "INSERT INTO schema_migrations") {
			t.Fatalf("failed non-transactional migration must not record schema_migrations: %v", state.executedSQL)
		}
	}
}

func TestTransactionalMigrationAndRollbackModes(t *testing.T) {
	dir := t.TempDir()
	txUp := "CREATE TABLE demo_tx (id TEXT PRIMARY KEY);\n"
	txDown := "DROP TABLE IF EXISTS demo_tx;\n"
	concDown := "DROP INDEX CONCURRENTLY IF EXISTS idx_a;\n"
	if err := os.WriteFile(filepath.Join(dir, "0001_tx.sql"), []byte(txUp), 0o644); err != nil {
		t.Fatalf("write tx up: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0001_tx.down.sql"), []byte(txDown), 0o644); err != nil {
		t.Fatalf("write tx down: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0002_conc.down.sql"), []byte(concDown), 0o644); err != nil {
		t.Fatalf("write conc down: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Normal transactional migration still runs inside BeginTx and commits.
	txState := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: true}
	txDB := sql.OpenDB(&fakeMigrateConnector{state: txState})
	defer txDB.Close()
	if err := runMigrations(context.Background(), txDB, dir, logger, false); err != nil {
		t.Fatalf("transactional runMigrations failed: %v", err)
	}
	if txState.beginCalls != 1 || txState.commitCalls != 1 {
		t.Fatalf("expected 1 BeginTx + 1 Commit, got begin=%d commit=%d", txState.beginCalls, txState.commitCalls)
	}

	// Normal transactional rollback uses BeginTx.
	txState.applied = [][2]string{{"0001_tx", "abc"}}
	if err := rollbackMigration(context.Background(), txDB, dir, "0001_tx", logger); err != nil {
		t.Fatalf("transactional rollbackMigration failed: %v", err)
	}
	if txState.beginCalls != 2 || txState.commitCalls != 2 {
		t.Fatalf("expected 2 BeginTx + 2 Commit after rollback, got begin=%d commit=%d", txState.beginCalls, txState.commitCalls)
	}

	// Non-transactional DROP INDEX CONCURRENTLY rollback runs without BeginTx.
	concState := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: true,
		allowTx:     false,
		applied:     [][2]string{{"0002_conc", "def"}},
	}
	concDB := sql.OpenDB(&fakeMigrateConnector{state: concState})
	defer concDB.Close()
	if err := rollbackMigration(context.Background(), concDB, dir, "0002_conc", logger); err != nil {
		t.Fatalf("non-transactional rollbackMigration failed: %v", err)
	}
	if concState.beginCalls != 0 {
		t.Fatalf("expected 0 BeginTx calls for CONCURRENTLY rollback, got %d", concState.beginCalls)
	}

	// Invalid or unapplied rollback versions fail cleanly.
	if err := rollbackMigration(context.Background(), concDB, dir, "../escape", logger); err == nil {
		t.Fatal("expected path traversal rollback version to fail")
	}
	unappliedState := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: true}
	unappliedDB := sql.OpenDB(&fakeMigrateConnector{state: unappliedState})
	defer unappliedDB.Close()
	if err := rollbackMigration(context.Background(), unappliedDB, dir, "0001_tx", logger); err == nil || !strings.Contains(err.Error(), "not applied") {
		t.Fatalf("expected not-applied rollback error, got %v", err)
	}
}

func TestRunMigrationsChecksumBackfillSkipDriftAndHelpers(t *testing.T) {
	t.Setenv("MIGRATIONS_DIR", "")
	if got := migrationDir(); got != defaultMigrationDir {
		t.Fatalf("default migrationDir = %q, want %q", got, defaultMigrationDir)
	}
	t.Setenv("MIGRATIONS_DIR", "/custom/migrations")
	if got := migrationDir(); got != "/custom/migrations" {
		t.Fatalf("env migrationDir = %q, want /custom/migrations", got)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_a.sql"), []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatalf("write 0001: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0002_b.sql"), []byte("SELECT 2;\n"), 0o644); err != nil {
		t.Fatalf("write 0002: %v", err)
	}
	files, err := readMigrationFiles(dir)
	if err != nil {
		t.Fatalf("readMigrationFiles: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 0001 has empty legacy checksum (backfilled), 0002 matches (skipped).
	state := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: true,
		allowTx:     true,
		applied:     [][2]string{{"0001_a", ""}, {"0002_b", files[1].checksum}},
	}
	db := sql.OpenDB(&fakeMigrateConnector{state: state})
	defer db.Close()
	if err := runMigrations(context.Background(), db, dir, logger, false); err != nil {
		t.Fatalf("runMigrations backfill/skip failed: %v", err)
	}
	backfilled := false
	for _, q := range state.executedSQL {
		if strings.Contains(q, "UPDATE schema_migrations SET checksum") {
			backfilled = true
		}
	}
	if !backfilled {
		t.Fatalf("expected legacy checksum backfill UPDATE, got %v", state.executedSQL)
	}

	// Checksum drift during apply returns error.
	driftState := &fakeMigrateDBState{
		tableExists: true,
		hasChecksum: true,
		applied:     [][2]string{{"0001_a", "badhash"}, {"0002_b", files[1].checksum}},
	}
	driftDB := sql.OpenDB(&fakeMigrateConnector{state: driftState})
	defer driftDB.Close()
	if err := runMigrations(context.Background(), driftDB, dir, logger, false); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}

	// Edge cases for SQL lexer helpers: escaped double quotes, positional $1, unterminated dollar quote.
	if requiresNonTransactional(`SELECT "a""b", $1, (CREATE INDEX CONCURRENTLY foo ON bar(x))`) {
		t.Fatal("parenthesized/quoted text must not trigger non-transactional mode")
	}
	parts := splitSQLStatements(`SELECT "a""b", $1; SELECT $$unterminated`)
	if len(parts) != 2 {
		t.Fatalf("expected 2 statements, got %#v", parts)
	}
}
