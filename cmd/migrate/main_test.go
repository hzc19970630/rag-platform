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
	mu                    sync.Mutex
	tableExists           bool
	hasChecksum           bool
	applied               [][2]string
	blockLock             bool
	allowTx               bool
	beginCalls            int
	commitCalls           int
	rollbackCalls         int
	failOnSubstr          string
	invalidIndexes        map[string]bool
	anonymousInvalidIndex [2]string
	executedSQL           []string
	queriedSQL            []string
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

func (c *fakeMigrateConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.queriedSQL = append(c.state.queriedSQL, query)
	tableExists := c.state.tableExists
	hasChecksum := c.state.hasChecksum
	applied := append([][2]string(nil), c.state.applied...)
	invalidIndexes := make(map[string]bool, len(c.state.invalidIndexes))
	for k, v := range c.state.invalidIndexes {
		invalidIndexes[k] = v
	}
	anonInvalid := c.state.anonymousInvalidIndex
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
	case strings.Contains(query, "FROM pg_index") && strings.Contains(query, "SELECT i.indisvalid"):
		idxName := ""
		if len(args) >= 2 {
			idxName, _ = args[1].Value.(string)
		}
		valid := !invalidIndexes[idxName]
		return &fakeRows{cols: []string{"indisvalid"}, rows: [][]driver.Value{{valid}}}, nil
	case strings.Contains(query, "FROM pg_index") && strings.Contains(query, "NOT i.indisvalid"):
		if anonInvalid[1] != "" {
			return &fakeRows{cols: []string{"nspname", "relname"}, rows: [][]driver.Value{{anonInvalid[0], anonInvalid[1]}}}, nil
		}
		return &fakeRows{cols: []string{"nspname", "relname"}, rows: nil}, nil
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

func TestRequiresPGSearchAndSearchBackendFiltering(t *testing.T) {
	cases := []struct {
		name string
		stmt string
		want bool
	}{
		{"create extension pg_search", "CREATE EXTENSION IF NOT EXISTS pg_search", true},
		{"create extension quoted pg_search", `CREATE EXTENSION IF NOT EXISTS "pg_search"`, true},
		{"drop extension pg_search", "DROP EXTENSION IF EXISTS pg_search", true},
		{"create index using bm25", "CREATE INDEX IF NOT EXISTS chunks_bm25_idx ON chunks USING bm25 (id, content) WITH (key_field = 'id')", true},
		{"paradedb schema call", "CALL paradedb.create_bm25(index_name => 'idx', table_name => 'chunks')", true},
		{"create extension vector", "CREATE EXTENSION IF NOT EXISTS vector", false},
		{"create gin fts index", "CREATE INDEX CONCURRENTLY IF NOT EXISTS chunks_fts_idx ON chunks USING gin (to_tsvector('simple', content))", false},
		{"comment mentioning bm25 and paradedb", "-- ParadeDB pg_search BM25\nCREATE TABLE probe (id BIGINT PRIMARY KEY)", false},
		{"comment on table mentioning bm25", "COMMENT ON TABLE table_assets IS 'raw rows stay in chunks for BM25/structured retrieval.'", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requiresPGSearch(tc.stmt); got != tc.want {
				t.Fatalf("requiresPGSearch(%q) = %v, want %v", tc.stmt, got, tc.want)
			}
		})
	}

	dir := t.TempDir()
	migSQL := strings.Join([]string{
		"CREATE EXTENSION IF NOT EXISTS vector;",
		"CREATE EXTENSION IF NOT EXISTS pg_search;",
		"-- PostgreSQL + ParadeDB BM25 probe",
		"CREATE TABLE IF NOT EXISTS probe (id BIGINT PRIMARY KEY, content TEXT);",
		"CREATE INDEX IF NOT EXISTS probe_bm25_idx ON probe USING bm25 (id, content) WITH (key_field = 'id');",
		"CALL paradedb.create_bm25('probe_idx', 'probe');",
		"COMMENT ON TABLE probe IS 'keeps BM25 metadata note';",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "0001_bootstrap.sql"), []byte(migSQL), 0o644); err != nil {
		t.Fatalf("write 0001: %v", err)
	}
	onlyPGSearch := "CREATE EXTENSION IF NOT EXISTS pg_search;\n"
	if err := os.WriteFile(filepath.Join(dir, "0002_only_pg_search.sql"), []byte(onlyPGSearch), 0o644); err != nil {
		t.Fatalf("write 0002: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// With SEARCH_BACKEND=postgres_fts, pg_search / bm25 / paradedb.* statements are skipped.
	t.Setenv("SEARCH_BACKEND", "postgres_fts")
	ftsState := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: true}
	ftsDB := sql.OpenDB(&fakeMigrateConnector{state: ftsState})
	defer ftsDB.Close()
	if err := runMigrations(context.Background(), ftsDB, dir, logger, false); err != nil {
		t.Fatalf("runMigrations(postgres_fts) failed: %v", err)
	}
	joinedFTS := strings.Join(ftsState.executedSQL, "\n")
	for _, forbidden := range []string{"CREATE EXTENSION IF NOT EXISTS pg_search", "USING bm25", "paradedb.create_bm25"} {
		if strings.Contains(joinedFTS, forbidden) {
			t.Fatalf("SEARCH_BACKEND=postgres_fts must skip %q, executed:\n%s", forbidden, joinedFTS)
		}
	}
	for _, required := range []string{"CREATE EXTENSION IF NOT EXISTS vector", "CREATE TABLE IF NOT EXISTS probe", "COMMENT ON TABLE probe"} {
		if !strings.Contains(joinedFTS, required) {
			t.Fatalf("SEARCH_BACKEND=postgres_fts must preserve %q, executed:\n%s", required, joinedFTS)
		}
	}

	// With SEARCH_BACKEND=paradedb, all statements execute unchanged.
	t.Setenv("SEARCH_BACKEND", "paradedb")
	pdbState := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: true}
	pdbDB := sql.OpenDB(&fakeMigrateConnector{state: pdbState})
	defer pdbDB.Close()
	if err := runMigrations(context.Background(), pdbDB, dir, logger, false); err != nil {
		t.Fatalf("runMigrations(paradedb) failed: %v", err)
	}
	joinedPDB := strings.Join(pdbState.executedSQL, "\n")
	for _, expected := range []string{"CREATE EXTENSION IF NOT EXISTS pg_search", "USING bm25", "paradedb.create_bm25"} {
		if !strings.Contains(joinedPDB, expected) {
			t.Fatalf("SEARCH_BACKEND=paradedb must execute %q, executed:\n%s", expected, joinedPDB)
		}
	}
}

func TestConcurrentIndexIndisvalidCheckAndInvalidCleanup(t *testing.T) {
	t.Setenv("SEARCH_BACKEND", "paradedb")
	parseCases := []struct {
		stmt       string
		wantCreate bool
		wantSchema string
		wantIndex  string
	}{
		{"CREATE INDEX CONCURRENTLY IF NOT EXISTS Outbox_Idx ON outbox_events (aggregate_id)", true, "", "outbox_idx"},
		{`CREATE UNIQUE INDEX CONCURRENTLY "My;Idx" ON docs (id)`, true, "", "My;Idx"},
		{"CREATE INDEX CONCURRENTLY public.MyIdx ON docs (id)", true, "public", "myidx"},
		{"CREATE INDEX CONCURRENTLY ON docs (id)", true, "", ""},
		{"DROP INDEX CONCURRENTLY IF EXISTS outbox_idx", false, "", ""},
		{"CREATE INDEX IF NOT EXISTS regular_idx ON docs (id)", false, "", ""},
	}
	for _, tc := range parseCases {
		gotCreate, gotSchema, gotIdx := extractConcurrentCreateIndexTarget(tc.stmt)
		if gotCreate != tc.wantCreate || gotSchema != tc.wantSchema || gotIdx != tc.wantIndex {
			t.Fatalf("extractConcurrentCreateIndexTarget(%q) = (%v, %q, %q), want (%v, %q, %q)",
				tc.stmt, gotCreate, gotSchema, gotIdx, tc.wantCreate, tc.wantSchema, tc.wantIndex)
		}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Case 1: CREATE INDEX CONCURRENTLY IF NOT EXISTS succeeds (e.g. retry on leftover INVALID index),
	// pg_index reports indisvalid=false -> must DROP INDEX CONCURRENTLY, return error, and NOT record schema_migrations.
	dir := t.TempDir()
	sqlText := "CREATE INDEX CONCURRENTLY IF NOT EXISTS outbox_events_aggregate_id_idx ON outbox_events (aggregate_id);\n"
	if err := os.WriteFile(filepath.Join(dir, "0066_conc.sql"), []byte(sqlText), 0o644); err != nil {
		t.Fatalf("write sql: %v", err)
	}
	invState := &fakeMigrateDBState{
		tableExists:    true,
		hasChecksum:    true,
		allowTx:        false,
		invalidIndexes: map[string]bool{"outbox_events_aggregate_id_idx": true},
	}
	invDB := sql.OpenDB(&fakeMigrateConnector{state: invState})
	defer invDB.Close()

	err := runMigrations(context.Background(), invDB, dir, logger, false)
	if err == nil || !strings.Contains(err.Error(), "indisvalid=false") {
		t.Fatalf("expected indisvalid=false error, got %v", err)
	}
	droppedInvalid := false
	for _, q := range invState.executedSQL {
		if strings.Contains(q, `DROP INDEX CONCURRENTLY IF EXISTS "outbox_events_aggregate_id_idx"`) {
			droppedInvalid = true
		}
		if strings.Contains(q, "INSERT INTO schema_migrations") {
			t.Fatalf("invalid concurrent index must never be recorded in schema_migrations: %v", invState.executedSQL)
		}
	}
	if !droppedInvalid {
		t.Fatalf("expected DROP INDEX CONCURRENTLY cleanup for invalid index, executed: %v", invState.executedSQL)
	}

	// Case 2: CREATE INDEX CONCURRENTLY fails during build and leaves an invalid index behind -> cleaned up on error path.
	failState := &fakeMigrateDBState{
		tableExists:    true,
		hasChecksum:    true,
		allowTx:        false,
		failOnSubstr:   "outbox_events_aggregate_id_idx",
		invalidIndexes: map[string]bool{"outbox_events_aggregate_id_idx": true},
	}
	failDB := sql.OpenDB(&fakeMigrateConnector{state: failState})
	defer failDB.Close()
	if err := runMigrations(context.Background(), failDB, dir, logger, false); err == nil {
		t.Fatal("expected error from failing CREATE INDEX CONCURRENTLY")
	}
	foundCleanup := false
	for _, q := range failState.executedSQL {
		if strings.Contains(q, `DROP INDEX CONCURRENTLY IF EXISTS "outbox_events_aggregate_id_idx"`) {
			foundCleanup = true
		}
	}
	if !foundCleanup {
		t.Fatalf("expected invalid index cleanup after failed CREATE INDEX CONCURRENTLY, got: %v", failState.executedSQL)
	}

	// Case 3: Anonymous CREATE INDEX CONCURRENTLY ON table(col) detects invalid index in current_schema().
	anonDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(anonDir, "0067_anon.sql"), []byte("CREATE INDEX CONCURRENTLY ON docs (id);\n"), 0o644); err != nil {
		t.Fatalf("write anon sql: %v", err)
	}
	anonState := &fakeMigrateDBState{
		tableExists:           true,
		hasChecksum:           true,
		allowTx:               false,
		anonymousInvalidIndex: [2]string{"public", "docs_id_idx"},
	}
	anonDB := sql.OpenDB(&fakeMigrateConnector{state: anonState})
	defer anonDB.Close()
	if err := runMigrations(context.Background(), anonDB, anonDir, logger, false); err == nil || !strings.Contains(err.Error(), "indisvalid=false") {
		t.Fatalf("expected anonymous invalid index error, got %v", err)
	}
	foundAnonDrop := false
	for _, q := range anonState.executedSQL {
		if strings.Contains(q, `DROP INDEX CONCURRENTLY IF EXISTS "public"."docs_id_idx"`) {
			foundAnonDrop = true
		}
	}
	if !foundAnonDrop {
		t.Fatalf("expected anonymous invalid index drop, got: %v", anonState.executedSQL)
	}
}

func TestRepositoryMigrations0062_0063_0066AndPostgresFTSCompatibility(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations", "postgres")
	for _, name := range []string{
		"0062_projection_and_query_indexes.sql",
		"0063_postgres_fts_indexes.sql",
		"0066_harden_audit_immutability_and_outbox_indexes.sql",
		"0066_harden_audit_immutability_and_outbox_indexes.down.sql",
	} {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if strings.Contains(string(raw), "\r\n") {
			t.Fatalf("%s must use LF line endings", name)
		}
		if !requiresNonTransactional(string(raw)) {
			t.Fatalf("%s must trigger non-transactional execution", name)
		}
		stmts := splitSQLStatements(string(raw))
		if len(stmts) == 0 {
			t.Fatalf("%s split into 0 statements", name)
		}
	}

	// Verify 0066 splits cleanly without corrupting $$ PL/pgSQL trigger functions and executes cleanly.
	raw0066, err := os.ReadFile(filepath.Join(migrationsDir, "0066_harden_audit_immutability_and_outbox_indexes.sql"))
	if err != nil {
		t.Fatalf("read 0066: %v", err)
	}
	stmts0066 := splitSQLStatements(string(raw0066))
	if len(stmts0066) != 14 {
		t.Fatalf("expected 14 statements in 0066, got %d:\n%#v", len(stmts0066), stmts0066)
	}
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "0066_harden_audit_immutability_and_outbox_indexes.sql"), raw0066, 0o644); err != nil {
		t.Fatalf("write temp 0066: %v", err)
	}
	raw0066Down, err := os.ReadFile(filepath.Join(migrationsDir, "0066_harden_audit_immutability_and_outbox_indexes.down.sql"))
	if err != nil {
		t.Fatalf("read 0066 down: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "0066_harden_audit_immutability_and_outbox_indexes.down.sql"), raw0066Down, 0o644); err != nil {
		t.Fatalf("write temp 0066 down: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Setenv("SEARCH_BACKEND", "postgres_fts")
	state := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: false}
	db := sql.OpenDB(&fakeMigrateConnector{state: state})
	defer db.Close()
	if err := runMigrations(context.Background(), db, tmpDir, logger, false); err != nil {
		t.Fatalf("apply 0066 failed: %v", err)
	}
	if state.beginCalls != 0 {
		t.Fatalf("0066 must execute non-transactionally, got beginCalls=%d", state.beginCalls)
	}
	// Verify both CONCURRENTLY indexes in 0066 had pg_index indisvalid checks.
	indisvalidChecks := 0
	for _, q := range state.queriedSQL {
		if strings.Contains(q, "SELECT i.indisvalid") {
			indisvalidChecks++
		}
	}
	if indisvalidChecks != 2 {
		t.Fatalf("expected 2 indisvalid checks for 0066 concurrent indexes, got %d", indisvalidChecks)
	}

	state.applied = [][2]string{{"0066_harden_audit_immutability_and_outbox_indexes", "ok"}}
	if err := rollbackMigration(context.Background(), db, tmpDir, "0066_harden_audit_immutability_and_outbox_indexes", logger); err != nil {
		t.Fatalf("rollback 0066 failed: %v", err)
	}

	// Verify ALL real repository migrations execute with ZERO pg_search/bm25 DDL when SEARCH_BACKEND=postgres_fts.
	allState := &fakeMigrateDBState{tableExists: true, hasChecksum: true, allowTx: true}
	allDB := sql.OpenDB(&fakeMigrateConnector{state: allState})
	defer allDB.Close()
	if err := runMigrations(context.Background(), allDB, migrationsDir, logger, false); err != nil {
		t.Fatalf("full repository migration under SEARCH_BACKEND=postgres_fts failed: %v", err)
	}
	for _, q := range allState.executedSQL {
		if requiresPGSearch(q) {
			t.Fatalf("full repository migration under postgres_fts executed pg_search DDL: %s", q)
		}
	}
}

func TestLegacyMigrationChecksumsFor0062And0063(t *testing.T) {
	migrationsDir := filepath.Join("..", "..", "migrations", "postgres")
	tmpDir := t.TempDir()
	for _, name := range []string{
		"0062_projection_and_query_indexes.sql",
		"0063_postgres_fts_indexes.sql",
	} {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, name), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	files, err := readMigrationFiles(tmpDir)
	if err != nil || len(files) != 2 {
		t.Fatalf("readMigrationFiles = (%d, %v), want 2", len(files), err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	legacy0062 := legacyMigrationChecksums["0062_projection_and_query_indexes"][0]
	legacy0063 := legacyMigrationChecksums["0063_postgres_fts_indexes"][0]
	if legacy0062 == files[0].checksum || legacy0063 == files[1].checksum {
		t.Fatal("legacy checksums must differ from CONCURRENTLY-hardened current checksums")
	}

	// 1. Existing origin/main databases storing pre-CONCURRENTLY checksums pass BOTH -check and apply.
	for _, checkOnly := range []bool{true, false} {
		state := &fakeMigrateDBState{
			tableExists: true,
			hasChecksum: true,
			allowTx:     false,
			applied: [][2]string{
				{"0062_projection_and_query_indexes", legacy0062},
				{"0063_postgres_fts_indexes", legacy0063},
			},
		}
		db := sql.OpenDB(&fakeMigrateConnector{state: state})
		if err := runMigrations(context.Background(), db, tmpDir, logger, checkOnly); err != nil {
			db.Close()
			t.Fatalf("legacy checksums checkOnly=%v failed: %v", checkOnly, err)
		}
		db.Close()
	}

	// 2. Fresh databases storing current CONCURRENTLY checksums pass BOTH -check and apply.
	for _, checkOnly := range []bool{true, false} {
		state := &fakeMigrateDBState{
			tableExists: true,
			hasChecksum: true,
			allowTx:     false,
			applied: [][2]string{
				{"0062_projection_and_query_indexes", files[0].checksum},
				{"0063_postgres_fts_indexes", files[1].checksum},
			},
		}
		db := sql.OpenDB(&fakeMigrateConnector{state: state})
		if err := runMigrations(context.Background(), db, tmpDir, logger, checkOnly); err != nil {
			db.Close()
			t.Fatalf("current checksums checkOnly=%v failed: %v", checkOnly, err)
		}
		db.Close()
	}

	// 3. Tampered or cross-version swapped checksums MUST still fail in BOTH -check and apply.
	badAppliedSets := [][][2]string{
		{
			{"0062_projection_and_query_indexes", "deadbeef"},
			{"0063_postgres_fts_indexes", files[1].checksum},
		},
		{
			{"0062_projection_and_query_indexes", legacy0063}, // wrong migration's legacy hash
			{"0063_postgres_fts_indexes", legacy0062},
		},
	}
	for _, badApplied := range badAppliedSets {
		for _, checkOnly := range []bool{true, false} {
			state := &fakeMigrateDBState{
				tableExists: true,
				hasChecksum: true,
				allowTx:     false,
				applied:     badApplied,
			}
			db := sql.OpenDB(&fakeMigrateConnector{state: state})
			err := runMigrations(context.Background(), db, tmpDir, logger, checkOnly)
			db.Close()
			if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("tampered checksums (%v) checkOnly=%v = %v, want checksum mismatch", badApplied, checkOnly, err)
			}
		}
	}
}
