package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/logging"
)

const (
	defaultMigrationDir       = "migrations/postgres"
	defaultSearchBackend      = "paradedb"
	defaultMigrateLockTimeout = 60 * time.Second
	defaultPingAttemptTimeout = 5 * time.Second
)

// migrationAdvisoryLockKey is an arbitrary stable key ("rag_mig") shared by
// every migrator process. PostgreSQL scopes advisory locks to the database.
const migrationAdvisoryLockKey int64 = 0x7261675F6D6967

// legacyMigrationChecksums records historical SHA-256 checksums for migrations
// whose schema result stayed identical while being hardened for online
// execution (such as adding CONCURRENTLY to index builds). Databases that
// already applied the original release remain compatible on upgrade and -check.
var legacyMigrationChecksums = map[string][]string{
	"0062_projection_and_query_indexes": {
		"52c872f989849b5d91a82c2ad2d8f4d5113df769ea82d50e9e25e7a9e41cacfe",
	},
	"0063_postgres_fts_indexes": {
		"4ef1ae70c8be0be38fa2ef398f0abef3203a0a1cf7718b5c556b13f9a78d68b7",
	},
}

func checksumMatches(version, stored, current string) bool {
	if stored == current {
		return true
	}
	for _, legacy := range legacyMigrationChecksums[version] {
		if stored == legacy {
			return true
		}
	}
	return false
}

func main() {
	checkOnly := flag.Bool("check", false, "verify applied migrations match the SQL files without applying anything")
	downVersion := flag.String("down", "", "roll back one applied migration using <version>.down.sql")
	flag.Parse()
	if *checkOnly && *downVersion != "" {
		fmt.Fprintln(os.Stderr, "migrate: -check and -down are mutually exclusive")
		os.Exit(1)
	}

	cfg := config.Load()
	logger := logging.New(cfg.LogLevel)
	if err := cfg.Validate("migrate"); err != nil {
		logger.Error("configuration_invalid", "component", "migrate", "error", err)
		os.Exit(1)
	}

	database, err := sql.Open("pgx", cfg.AdminDBURL())
	if err != nil {
		logger.Error("migration_database_open_failed", "error", err)
		os.Exit(1)
	}
	defer database.Close()

	ctx := context.Background()
	var pingErr error
	for attempt := 1; attempt <= 30; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, defaultPingAttemptTimeout)
		pingErr = database.PingContext(pingCtx)
		cancel()
		if pingErr == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if pingErr != nil {
		logger.Error("migration_database_ping_failed", "error", pingErr)
		os.Exit(1)
	}
	if *downVersion != "" {
		if err := rollbackMigration(ctx, database, migrationDir(), *downVersion, logger); err != nil {
			logger.Error("migration_rollback_failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := runMigrations(ctx, database, migrationDir(), logger, *checkOnly); err != nil {
		logger.Error("migration_failed", "error", err)
		os.Exit(1)
	}
	if *checkOnly {
		logger.Info("migrations_compatible")
	}
}

// rollbackMigration applies one <version>.down.sql file and removes its
// schema_migrations row in the same transaction. Only migrations that ship a
// down file can be rolled back; the historical set intentionally has none.
func rollbackMigration(ctx context.Context, database *sql.DB, directory, version string, logger *slog.Logger) error {
	if version == "" || filepath.Base(version) != version {
		return fmt.Errorf("invalid migration version %q", version)
	}
	releaseLock, err := lockMigrations(ctx, database, logger)
	if err != nil {
		return err
	}
	defer releaseLock()

	if _, err := database.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        version VARCHAR(128) PRIMARY KEY,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	applied := false
	if err := database.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", version).Scan(&applied); err != nil {
		return fmt.Errorf("check applied migration %s: %w", version, err)
	}
	if !applied {
		return fmt.Errorf("migration %s is not applied", version)
	}
	path := filepath.Join(directory, version+".down.sql")
	sqlBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read down migration %s: %w", version, err)
	}
	sqlText := string(sqlBytes)
	backend := searchBackend()
	if requiresNonTransactional(sqlText) {
		conn, err := database.Conn(ctx)
		if err != nil {
			return fmt.Errorf("acquire connection for non-transactional rollback %s: %w", version, err)
		}
		defer func() {
			resetCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = conn.ExecContext(resetCtx, "RESET ALL")
			_ = conn.Close()
		}()
		statements, _ := filterStatementsForSearchBackend(sqlText, backend, version, logger)
		for idx, stmt := range statements {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("execute non-transactional rollback %s (statement %d): %w", version, idx+1, err)
			}
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = $1", version); err != nil {
			return fmt.Errorf("record rollback %s: %w", version, err)
		}
		logger.Info("migration_rolled_back", "version", version, "transactional", false)
		return nil
	}
	statements, skipped := filterStatementsForSearchBackend(sqlText, backend, version, logger)
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rollback %s: %w", version, err)
	}
	if skipped == 0 {
		if _, err := transaction.ExecContext(ctx, sqlText); err != nil {
			_ = transaction.Rollback()
			return fmt.Errorf("execute rollback %s: %w", version, err)
		}
	} else {
		for idx, stmt := range statements {
			if _, err := transaction.ExecContext(ctx, stmt); err != nil {
				_ = transaction.Rollback()
				return fmt.Errorf("execute rollback %s (statement %d): %w", version, idx+1, err)
			}
		}
	}
	if _, err := transaction.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = $1", version); err != nil {
		_ = transaction.Rollback()
		return fmt.Errorf("record rollback %s: %w", version, err)
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit rollback %s: %w", version, err)
	}
	logger.Info("migration_rolled_back", "version", version)
	return nil
}

type migrationFile struct {
	version  string
	path     string
	checksum string
}

func migrateLockTimeout() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("MIGRATE_LOCK_TIMEOUT_SECONDS"))
	if raw == "" {
		return defaultMigrateLockTimeout, nil
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("MIGRATE_LOCK_TIMEOUT_SECONDS must be a positive integer, got %q", raw)
	}
	return time.Duration(seconds) * time.Second, nil
}

// lockMigrations takes a session-level advisory lock on a dedicated
// connection with a bounded timeout so a stuck session never hangs deployments
// indefinitely. It must not use the pool: advisory locks belong to one session,
// and the pool could hand later statements to a different connection, which
// would leave the lock held by an idle session instead of the migration.
func lockMigrations(ctx context.Context, database *sql.DB, logger *slog.Logger) (func(), error) {
	lockTimeout, err := migrateLockTimeout()
	if err != nil {
		return nil, err
	}
	return lockMigrationsWithTimeout(ctx, database, lockTimeout, logger)
}

func lockMigrationsWithTimeout(ctx context.Context, database *sql.DB, lockTimeout time.Duration, logger *slog.Logger) (func(), error) {
	if lockTimeout <= 0 {
		lockTimeout = defaultMigrateLockTimeout
	}
	lockCtx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	connection, err := database.Conn(lockCtx)
	if err != nil {
		return nil, fmt.Errorf("acquire migration connection: %w", err)
	}
	if _, err := connection.ExecContext(lockCtx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLockKey); err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("acquire migration advisory lock (timeout %s): %w", lockTimeout, err)
	}
	logger.Info("migration_lock_acquired")
	return func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Closing the session releases the lock too, so a failed explicit
		// unlock cannot leak it past this process.
		_, _ = connection.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockKey)
		_ = connection.Close()
	}, nil
}

// checkMigrations verifies that every local migration file is applied and
// unmodified without executing any DDL, writes, or advisory locks.
func checkMigrations(ctx context.Context, database *sql.DB, directory string, logger *slog.Logger) error {
	files, err := readMigrationFiles(directory)
	if err != nil {
		return err
	}

	var tableExists bool
	if err := database.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'schema_migrations')",
	).Scan(&tableExists); err != nil {
		return fmt.Errorf("check schema_migrations table existence: %w", err)
	}
	if !tableExists {
		if len(files) == 0 {
			return nil
		}
		return fmt.Errorf("migration %s is not applied", files[0].version)
	}

	var hasChecksum bool
	if err := database.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'schema_migrations' AND column_name = 'checksum')",
	).Scan(&hasChecksum); err != nil {
		return fmt.Errorf("check schema_migrations.checksum column existence: %w", err)
	}

	applied := map[string]string{}
	query := "SELECT version, '' FROM schema_migrations ORDER BY version"
	if hasChecksum {
		query = "SELECT version, COALESCE(checksum, '') FROM schema_migrations ORDER BY version"
	}
	rows, err := database.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version, checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return fmt.Errorf("scan applied migration: %w", err)
		}
		applied[version] = checksum
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}

	migrated := map[string]bool{}
	for _, file := range files {
		migrated[file.version] = true
		stored, exists := applied[file.version]
		if !exists {
			return fmt.Errorf("migration %s is not applied", file.version)
		}
		if stored != "" && !checksumMatches(file.version, stored, file.checksum) {
			return fmt.Errorf("migration %s checksum mismatch: applied %s, file %s", file.version, stored, file.checksum)
		}
		logger.Info("migration_skipped", "version", file.version)
	}
	for version := range applied {
		if !migrated[version] {
			return fmt.Errorf("migration %s is applied but missing from %s", version, directory)
		}
	}
	return nil
}

// runMigrations applies pending files and records a sha256 of each. In check
// mode it stays strictly read-only and verifies that every local file is
// applied and unmodified without acquiring locks or running DDL.
// A session-level advisory lock serializes concurrent migrators: without it two
// replicas can both decide the same file is pending and race on schema_migrations.
func runMigrations(ctx context.Context, database *sql.DB, directory string, logger *slog.Logger, checkOnly bool) error {
	if checkOnly {
		return checkMigrations(ctx, database, directory, logger)
	}
	releaseLock, err := lockMigrations(ctx, database, logger)
	if err != nil {
		return err
	}
	defer releaseLock()

	if _, err := database.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        version VARCHAR(128) PRIMARY KEY,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	if _, err := database.ExecContext(ctx, `ALTER TABLE schema_migrations ADD COLUMN IF NOT EXISTS checksum VARCHAR(64)`); err != nil {
		return fmt.Errorf("add schema_migrations.checksum: %w", err)
	}

	files, err := readMigrationFiles(directory)
	if err != nil {
		return err
	}

	applied := map[string]string{}
	rows, err := database.QueryContext(ctx, "SELECT version, COALESCE(checksum, '') FROM schema_migrations ORDER BY version")
	if err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version, checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return fmt.Errorf("scan applied migration: %w", err)
		}
		applied[version] = checksum
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}

	for _, file := range files {
		stored, exists := applied[file.version]
		if !exists {
			if err := applyMigrationWithLogger(ctx, database, file, logger); err != nil {
				return err
			}
			logger.Info("migration_applied", "version", file.version)
			continue
		}
		if stored == "" {
			// Rows applied before checksum tracking are backfilled once; from then
			// on any edit to an applied file is reported as drift.
			if _, err := database.ExecContext(ctx, "UPDATE schema_migrations SET checksum = $1 WHERE version = $2", file.checksum, file.version); err != nil {
				return fmt.Errorf("backfill checksum for %s: %w", file.version, err)
			}
			logger.Info("migration_checksum_recorded", "version", file.version)
			continue
		}
		if !checksumMatches(file.version, stored, file.checksum) {
			return fmt.Errorf("migration %s checksum mismatch: applied %s, file %s", file.version, stored, file.checksum)
		}
		logger.Info("migration_skipped", "version", file.version)
	}
	return nil
}

func applyMigration(ctx context.Context, database *sql.DB, file migrationFile) error {
	return applyMigrationWithLogger(ctx, database, file, nil)
}

func applyMigrationWithLogger(ctx context.Context, database *sql.DB, file migrationFile, logger *slog.Logger) error {
	sqlBytes, err := os.ReadFile(file.path)
	if err != nil {
		return fmt.Errorf("read migration %s: %w", file.version, err)
	}
	sqlText := string(sqlBytes)
	backend := searchBackend()
	if requiresNonTransactional(sqlText) {
		return applyNonTransactionalMigration(ctx, database, file, sqlText, backend, logger)
	}
	statements, skipped := filterStatementsForSearchBackend(sqlText, backend, file.version, logger)
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", file.version, err)
	}
	if skipped == 0 {
		if _, err := transaction.ExecContext(ctx, sqlText); err != nil {
			_ = transaction.Rollback()
			return fmt.Errorf("execute migration %s: %w", file.version, err)
		}
	} else {
		for idx, stmt := range statements {
			if _, err := transaction.ExecContext(ctx, stmt); err != nil {
				_ = transaction.Rollback()
				return fmt.Errorf("execute migration %s (statement %d): %w", file.version, idx+1, err)
			}
		}
	}
	if _, err := transaction.ExecContext(ctx, "INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)", file.version, file.checksum); err != nil {
		_ = transaction.Rollback()
		return fmt.Errorf("record migration %s: %w", file.version, err)
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", file.version, err)
	}
	return nil
}

func applyNonTransactionalMigration(ctx context.Context, database *sql.DB, file migrationFile, sqlText, backend string, logger *slog.Logger) error {
	conn, err := database.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for non-transactional migration %s: %w", file.version, err)
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(resetCtx, "RESET ALL")
		_ = conn.Close()
	}()
	statements, _ := filterStatementsForSearchBackend(sqlText, backend, file.version, logger)
	for idx, stmt := range statements {
		isCreateConc, schemaName, indexName := extractConcurrentCreateIndexTarget(stmt)
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			if isCreateConc {
				cleanupInvalidConcurrentIndex(ctx, conn, schemaName, indexName, logger)
			}
			return fmt.Errorf("execute non-transactional migration %s (statement %d): %w", file.version, idx+1, err)
		}
		if isCreateConc {
			if err := verifyConcurrentIndexValid(ctx, conn, schemaName, indexName, logger); err != nil {
				return fmt.Errorf("non-transactional migration %s (statement %d): %w", file.version, idx+1, err)
			}
		}
	}
	if _, err := conn.ExecContext(
		ctx,
		"INSERT INTO schema_migrations (version, checksum, applied_at) VALUES ($1, $2, NOW())",
		file.version, file.checksum,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", file.version, err)
	}
	return nil
}

func searchBackend() string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("SEARCH_BACKEND")))
	if raw == "" {
		return defaultSearchBackend
	}
	return raw
}

func filterStatementsForSearchBackend(sqlText, backend, version string, logger *slog.Logger) ([]string, int) {
	statements := splitSQLStatements(sqlText)
	if backend == defaultSearchBackend {
		return statements, 0
	}
	kept := make([]string, 0, len(statements))
	skipped := 0
	for idx, stmt := range statements {
		if requiresPGSearch(stmt) {
			skipped++
			if logger != nil {
				logger.Info("migration_statement_skipped_search_backend",
					"version", version,
					"search_backend", backend,
					"statement_index", idx+1,
				)
			}
			continue
		}
		kept = append(kept, stmt)
	}
	return kept, skipped
}

type sqlToken struct {
	kind   byte // 'i' = identifier/keyword, '.' = dot, 'o' = other
	raw    string
	quoted bool
}

// lexTopLevelSQL extracts SQL identifiers/keywords and dots while skipping
// comments, single-quoted strings, and dollar-quoted bodies.
func lexTopLevelSQL(sqlText string) []sqlToken {
	tokens := make([]sqlToken, 0, 16)
	for i := 0; i < len(sqlText); {
		ch := sqlText[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			i++
		case ch == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-':
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*':
			i = skipBlockComment(sqlText, i)
		case ch == '\'':
			tokens = append(tokens, sqlToken{kind: 'o'})
			i = skipSingleQuoted(sqlText, i)
		case ch == '"':
			end := skipDoubleQuoted(sqlText, i)
			inner := ""
			if end > i+1 && sqlText[end-1] == '"' {
				inner = strings.ReplaceAll(sqlText[i+1:end-1], `""`, `"`)
			} else if end > i+1 {
				inner = sqlText[i+1 : end]
			}
			tokens = append(tokens, sqlToken{kind: 'i', raw: inner, quoted: true})
			i = end
		case ch == '$':
			if tag, ok := dollarQuoteTag(sqlText, i); ok {
				tokens = append(tokens, sqlToken{kind: 'o'})
				i = skipDollarQuoted(sqlText, i, tag)
			} else {
				tokens = append(tokens, sqlToken{kind: 'o'})
				i++
			}
		case ch == '.':
			tokens = append(tokens, sqlToken{kind: '.', raw: "."})
			i++
		case isSQLIdentStart(ch):
			start := i
			i++
			for i < len(sqlText) && isSQLIdentPart(sqlText[i]) {
				i++
			}
			if i < len(sqlText) && sqlText[i] == '\'' && i-start == 1 && (sqlText[start] == 'E' || sqlText[start] == 'e') {
				tokens = append(tokens, sqlToken{kind: 'o'})
				i = skipSingleQuoted(sqlText, i)
				continue
			}
			tokens = append(tokens, sqlToken{kind: 'i', raw: sqlText[start:i]})
		default:
			tokens = append(tokens, sqlToken{kind: 'o'})
			i++
		}
	}
	return tokens
}

// requiresPGSearch reports whether a single SQL statement depends on the
// ParadeDB pg_search extension (CREATE/DROP/ALTER EXTENSION pg_search,
// USING bm25 indexes, or paradedb.<object> DDL/calls). Comments and string
// literals are ignored so prose mentioning BM25/ParadeDB never triggers skips.
func requiresPGSearch(stmt string) bool {
	tokens := lexTopLevelSQL(stmt)
	sawExtension := false
	for i, tok := range tokens {
		if tok.kind != 'i' {
			continue
		}
		upper := strings.ToUpper(tok.raw)
		if !tok.quoted && upper == "EXTENSION" {
			sawExtension = true
			continue
		}
		if sawExtension && upper == "PG_SEARCH" {
			return true
		}
		if !tok.quoted && upper == "USING" && i+1 < len(tokens) && tokens[i+1].kind == 'i' && strings.EqualFold(tokens[i+1].raw, "bm25") {
			return true
		}
		if upper == "PARADEDB" && i+1 < len(tokens) && tokens[i+1].kind == '.' {
			return true
		}
	}
	return false
}

// extractConcurrentCreateIndexTarget parses CREATE [UNIQUE] INDEX CONCURRENTLY
// [IF NOT EXISTS] [schema.]index_name statements and returns the PostgreSQL
// identifier-folded schema and index names (empty indexName for anonymous indexes).
func extractConcurrentCreateIndexTarget(stmt string) (isCreateConcurrent bool, schemaName, indexName string) {
	tokens := lexTopLevelSQL(stmt)
	pos := 0
	matchKeyword := func(kw string) bool {
		if pos < len(tokens) && tokens[pos].kind == 'i' && !tokens[pos].quoted && strings.EqualFold(tokens[pos].raw, kw) {
			pos++
			return true
		}
		return false
	}
	if !matchKeyword("CREATE") {
		return false, "", ""
	}
	_ = matchKeyword("UNIQUE")
	if !matchKeyword("INDEX") || !matchKeyword("CONCURRENTLY") {
		return false, "", ""
	}
	if matchKeyword("IF") {
		if !matchKeyword("NOT") || !matchKeyword("EXISTS") {
			return true, "", ""
		}
	}
	if pos >= len(tokens) || tokens[pos].kind != 'i' {
		return true, "", ""
	}
	if !tokens[pos].quoted && strings.EqualFold(tokens[pos].raw, "ON") {
		return true, "", ""
	}
	foldIdent := func(tok sqlToken) string {
		if tok.quoted {
			return tok.raw
		}
		return strings.ToLower(tok.raw)
	}
	first := foldIdent(tokens[pos])
	pos++
	if pos+1 < len(tokens) && tokens[pos].kind == '.' && tokens[pos+1].kind == 'i' {
		return true, first, foldIdent(tokens[pos+1])
	}
	return true, "", first
}

func quoteSQLIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func formatQualifiedIndex(schemaName, indexName string) string {
	if schemaName != "" {
		return quoteSQLIdent(schemaName) + "." + quoteSQLIdent(indexName)
	}
	return quoteSQLIdent(indexName)
}

func verifyConcurrentIndexValid(ctx context.Context, conn *sql.Conn, schemaName, indexName string, logger *slog.Logger) error {
	if indexName == "" {
		var invSchema, invName string
		err := conn.QueryRowContext(ctx, `
SELECT n.nspname, c.relname
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = current_schema()
  AND NOT i.indisvalid
ORDER BY c.relname
LIMIT 1`).Scan(&invSchema, &invName)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check invalid concurrent indexes in current_schema(): %w", err)
		}
		qualified := formatQualifiedIndex(invSchema, invName)
		dropStmt := "DROP INDEX CONCURRENTLY IF EXISTS " + qualified
		if _, dropErr := conn.ExecContext(ctx, dropStmt); dropErr != nil {
			return fmt.Errorf("concurrent index %s is invalid (indisvalid=false) and cleanup %q failed: %w", qualified, dropStmt, dropErr)
		}
		if logger != nil {
			logger.Warn("migration_dropped_invalid_concurrent_index", "index", qualified)
		}
		return fmt.Errorf("concurrent index %s is invalid (indisvalid=false); dropped invalid index", qualified)
	}

	var valid bool
	err := conn.QueryRowContext(ctx, `
SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = COALESCE(NULLIF($1, ''), current_schema())
  AND c.relname = $2`, schemaName, indexName).Scan(&valid)
	qualified := formatQualifiedIndex(schemaName, indexName)
	if err != nil {
		return fmt.Errorf("verify concurrent index %s validity: %w", qualified, err)
	}
	if !valid {
		dropStmt := "DROP INDEX CONCURRENTLY IF EXISTS " + qualified
		if _, dropErr := conn.ExecContext(ctx, dropStmt); dropErr != nil {
			return fmt.Errorf("concurrent index %s is invalid (indisvalid=false) and cleanup %q failed: %w", qualified, dropStmt, dropErr)
		}
		if logger != nil {
			logger.Warn("migration_dropped_invalid_concurrent_index", "index", qualified)
		}
		return fmt.Errorf("concurrent index %s is invalid (indisvalid=false); dropped invalid index", qualified)
	}
	return nil
}

func cleanupInvalidConcurrentIndex(ctx context.Context, conn *sql.Conn, schemaName, indexName string, logger *slog.Logger) {
	if indexName == "" {
		return
	}
	cleanCtx := ctx
	var cancel context.CancelFunc
	if cleanCtx.Err() != nil {
		cleanCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	var valid bool
	err := conn.QueryRowContext(cleanCtx, `
SELECT i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = COALESCE(NULLIF($1, ''), current_schema())
  AND c.relname = $2`, schemaName, indexName).Scan(&valid)
	if err != nil || valid {
		return
	}
	qualified := formatQualifiedIndex(schemaName, indexName)
	dropStmt := "DROP INDEX CONCURRENTLY IF EXISTS " + qualified
	if _, dropErr := conn.ExecContext(cleanCtx, dropStmt); dropErr == nil && logger != nil {
		logger.Warn("migration_dropped_invalid_concurrent_index", "index", qualified)
	}
}

// requiresNonTransactional reports whether sqlText must execute outside a
// PostgreSQL transaction block: either because it declares an explicit
// "-- migrate: no-transaction" line comment directive or because any top-level
// statement is CREATE [UNIQUE] INDEX CONCURRENTLY or DROP INDEX CONCURRENTLY.
func requiresNonTransactional(sqlText string) bool {
	head := make([]string, 0, 4)
	parenDepth := 0
	for i := 0; i < len(sqlText); {
		ch := sqlText[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			i++
		case ch == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-':
			start := i + 2
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
			if isNoTransactionDirective(sqlText[start:i]) {
				return true
			}
		case ch == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*':
			i = skipBlockComment(sqlText, i)
		case ch == '\'':
			if parenDepth == 0 && len(head) < 4 {
				head = append(head, "")
			}
			i = skipSingleQuoted(sqlText, i)
		case ch == '"':
			if parenDepth == 0 && len(head) < 4 {
				head = append(head, "")
			}
			i = skipDoubleQuoted(sqlText, i)
		case ch == '$':
			if tag, ok := dollarQuoteTag(sqlText, i); ok {
				if parenDepth == 0 && len(head) < 4 {
					head = append(head, "")
				}
				i = skipDollarQuoted(sqlText, i, tag)
			} else {
				if parenDepth == 0 && len(head) < 4 {
					head = append(head, "")
				}
				i++
			}
		case ch == '(':
			parenDepth++
			i++
		case ch == ')':
			if parenDepth > 0 {
				parenDepth--
			}
			i++
		case ch == ';':
			if parenDepth == 0 {
				if isConcurrentIndexHead(head) {
					return true
				}
				head = head[:0]
			}
			i++
		case isSQLIdentStart(ch):
			start := i
			i++
			for i < len(sqlText) && isSQLIdentPart(sqlText[i]) {
				i++
			}
			// Handle E'...' / e'...' escape string literals cleanly.
			if i < len(sqlText) && sqlText[i] == '\'' && i-start == 1 && (sqlText[start] == 'E' || sqlText[start] == 'e') {
				if parenDepth == 0 && len(head) < 4 {
					head = append(head, "")
				}
				i = skipSingleQuoted(sqlText, i)
				continue
			}
			if parenDepth == 0 && len(head) < 4 {
				head = append(head, strings.ToUpper(sqlText[start:i]))
			}
		default:
			if parenDepth == 0 && len(head) < 4 {
				head = append(head, "")
			}
			i++
		}
	}
	return isConcurrentIndexHead(head)
}

// splitSQLStatements splits sqlText into individual non-empty top-level
// PostgreSQL statements while preserving single-quoted strings (including
// E'...'), double-quoted identifiers, dollar-quoted blocks ($$...$$ and
// $tag$...$tag$), line comments (--), and nested block comments (/* ... */).
func splitSQLStatements(sqlText string) []string {
	var statements []string
	stmtStart := 0
	hasCode := false
	for i := 0; i < len(sqlText); {
		ch := sqlText[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			i++
		case ch == '-' && i+1 < len(sqlText) && sqlText[i+1] == '-':
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(sqlText) && sqlText[i+1] == '*':
			i = skipBlockComment(sqlText, i)
		case ch == '\'':
			hasCode = true
			i = skipSingleQuoted(sqlText, i)
		case ch == '"':
			hasCode = true
			i = skipDoubleQuoted(sqlText, i)
		case ch == '$':
			hasCode = true
			if tag, ok := dollarQuoteTag(sqlText, i); ok {
				i = skipDollarQuoted(sqlText, i, tag)
			} else {
				i++
			}
		case ch == ';':
			if hasCode {
				if trimmed := strings.TrimSpace(sqlText[stmtStart:i]); trimmed != "" {
					statements = append(statements, trimmed)
				}
			}
			stmtStart = i + 1
			hasCode = false
			i++
		default:
			hasCode = true
			i++
		}
	}
	if hasCode {
		if trimmed := strings.TrimSpace(sqlText[stmtStart:]); trimmed != "" {
			statements = append(statements, trimmed)
		}
	}
	return statements
}

func isNoTransactionDirective(commentBody string) bool {
	trimmed := strings.TrimSpace(commentBody)
	if len(trimmed) < len("migrate:") || !strings.EqualFold(trimmed[:len("migrate:")], "migrate:") {
		return false
	}
	fields := strings.Fields(trimmed[len("migrate:"):])
	return len(fields) > 0 && strings.EqualFold(fields[0], "no-transaction")
}

func isConcurrentIndexHead(head []string) bool {
	if len(head) >= 3 && head[0] == "CREATE" && head[1] == "INDEX" && head[2] == "CONCURRENTLY" {
		return true
	}
	if len(head) >= 4 && head[0] == "CREATE" && head[1] == "UNIQUE" && head[2] == "INDEX" && head[3] == "CONCURRENTLY" {
		return true
	}
	if len(head) >= 3 && head[0] == "DROP" && head[1] == "INDEX" && head[2] == "CONCURRENTLY" {
		return true
	}
	return false
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9')
}

func isEscapeStringStart(s string, quotePos int) bool {
	if quotePos == 0 {
		return false
	}
	prev := s[quotePos-1]
	if prev != 'E' && prev != 'e' {
		return false
	}
	if quotePos >= 2 && (isSQLIdentPart(s[quotePos-2]) || s[quotePos-2] == '$') {
		return false
	}
	return true
}

func skipSingleQuoted(s string, quotePos int) int {
	escapeMode := isEscapeStringStart(s, quotePos)
	i := quotePos + 1
	for i < len(s) {
		if escapeMode && s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

func skipDoubleQuoted(s string, quotePos int) int {
	i := quotePos + 1
	for i < len(s) {
		if s[i] == '"' {
			if i+1 < len(s) && s[i+1] == '"' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

func skipBlockComment(s string, start int) int {
	depth := 1
	i := start + 2
	for i < len(s) && depth > 0 {
		if s[i] == '/' && i+1 < len(s) && s[i+1] == '*' {
			depth++
			i += 2
		} else if s[i] == '*' && i+1 < len(s) && s[i+1] == '/' {
			depth--
			i += 2
		} else {
			i++
		}
	}
	return i
}

func dollarQuoteTag(s string, pos int) (string, bool) {
	if pos >= len(s) || s[pos] != '$' {
		return "", false
	}
	if pos+1 < len(s) && s[pos+1] == '$' {
		return "$$", true
	}
	i := pos + 1
	if i >= len(s) || !isSQLIdentStart(s[i]) {
		return "", false
	}
	i++
	for i < len(s) && isSQLIdentPart(s[i]) {
		i++
	}
	if i < len(s) && s[i] == '$' {
		return s[pos : i+1], true
	}
	return "", false
}

func skipDollarQuoted(s string, start int, tag string) int {
	rest := s[start+len(tag):]
	idx := strings.Index(rest, tag)
	if idx < 0 {
		return len(s)
	}
	return start + len(tag) + idx + len(tag)
}

func readMigrationFiles(directory string) ([]migrationFile, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("read migration directory: %w", err)
	}
	files := make([]migrationFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") || strings.HasSuffix(entry.Name(), ".down.sql") {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		sum := sha256.Sum256(normalizeLineEndings(content))
		files = append(files, migrationFile{
			version:  strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())),
			path:     path,
			checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	return files, nil
}

// normalizeLineEndings canonicalizes CRLF to LF before checksumming so Windows
// and Linux checkouts of the same SQL file always produce identical hashes.
func normalizeLineEndings(content []byte) []byte {
	return bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
}

func migrationDir() string {
	if value := os.Getenv("MIGRATIONS_DIR"); value != "" {
		return value
	}
	return defaultMigrationDir
}
