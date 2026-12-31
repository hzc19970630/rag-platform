package models

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// All returns a fresh slice of pointers to every GORM table model defined in
// this package (all 78 persistent tables). Keep sorted alphabetically and in
// sync with models_test.go.
func All() []any {
	return []any{
		&APIKey{},
		&AccessReviewCampaign{},
		&AccessReviewItem{},
		&AnswerJob{},
		&AuditChainCheckpoint{},
		&AuditChainHead{},
		&AuditLog{},
		&AuthSession{},
		&AuthorizationRevision{},
		&Chunk{},
		&ChunkEmbedding{},
		&ChunkRevision{},
		&Connector{},
		&ConnectorItem{},
		&Conversation{},
		&DLPPolicy{},
		&Department{},
		&DepartmentMember{},
		&Document{},
		&DocumentSourceACL{},
		&DocumentTag{},
		&DocumentVersion{},
		&EDiscoveryExport{},
		&EmbeddingMigration{},
		&EvidencePackage{},
		&Folder{},
		&FolderACLEntry{},
		&GraphEntity{},
		&GraphEntityAlias{},
		&GraphRelation{},
		&GraphRelationSource{},
		&GraphSnapshot{},
		&KnowledgeBase{},
		&KnowledgeBaseMember{},
		&KnowledgeIndexRecord{},
		&KnowledgeProjectionState{},
		&LegalHold{},
		&MCPToolInvocation{},
		&Membership{},
		&Message{},
		&MessageCitation{},
		&ModelBudgetPolicy{},
		&ModelCatalogEntry{},
		&ModelProvider{},
		&ModelUsageEvent{},
		&OcrCache{},
		&OutboxEvent{},
		&PipelineRun{},
		&ProjectionChange{},
		&ProjectionGenerationCache{},
		&ProjectionRun{},
		&ProjectionStageRun{},
		&ProjectionUnit{},
		&RetentionPolicy{},
		&RetrievalEvalRun{},
		&RetrievalFeedback{},
		&SCIMGroup{},
		&SCIMGroupMember{},
		&SCIMToken{},
		&SCIMUser{},
		&StageRun{},
		&StreamEvent{},
		&SyncRun{},
		&TableAsset{},
		&TableRow{},
		&Tag{},
		&TaskDeadLetter{},
		&TaskInbox{},
		&Tenant{},
		&TenantEgressPolicy{},
		&TenantPreset{},
		&UploadSession{},
		&User{},
		&WikiGeneration{},
		&WikiGenerationPage{},
		&WikiPage{},
		&WikiPageSource{},
		&WikiPageVersion{},
	}
}

var (
	sqliteDDLMu     sync.RWMutex
	cachedSQLiteDDL []string
)

// MigrateAllSQLite creates all 78 schema tables and indexes on a SQLite test
// database. The first clean call in a process derives DDL via GORM AutoMigrate
// and caches the idempotent CREATE statements; subsequent calls replay the
// cached DDL in a single SQL transaction (<1ms) without triggering GORM
// callbacks.
func MigrateAllSQLite(db *gorm.DB) error {
	if db == nil {
		return errors.New("models.MigrateAllSQLite: nil db")
	}
	if db.DryRun {
		return errors.New("models.MigrateAllSQLite: dry-run db is not supported")
	}
	if db.Dialector == nil || db.Dialector.Name() != "sqlite" {
		name := ""
		if db.Dialector != nil {
			name = db.Dialector.Name()
		}
		return fmt.Errorf("models.MigrateAllSQLite: unsupported dialector %q (sqlite only)", name)
	}
	if db.Statement != nil {
		if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx {
			return errors.New("models.MigrateAllSQLite: cannot run inside an active transaction")
		}
	}

	sqliteDDLMu.RLock()
	ddl := cachedSQLiteDDL
	sqliteDDLMu.RUnlock()
	if len(ddl) > 0 {
		return applySQLiteDDL(db, ddl)
	}

	sqliteDDLMu.Lock()
	if len(cachedSQLiteDDL) > 0 {
		ddl = cachedSQLiteDDL
		sqliteDDLMu.Unlock()
		return applySQLiteDDL(db, ddl)
	}
	defer sqliteDDLMu.Unlock()

	dirty, err := hasPreexistingModelTables(db)
	if err != nil {
		return err
	}
	if err := db.AutoMigrate(All()...); err != nil {
		return fmt.Errorf("models.MigrateAllSQLite: automigrate: %w", err)
	}
	if dirty {
		// Caller already had customized/pre-existing schema on this DB; avoid
		// poisoning the process-wide clean DDL cache.
		return nil
	}
	captured, err := captureSQLiteDDL(db)
	if err != nil {
		return err
	}
	cachedSQLiteDDL = captured
	return nil
}

func hasPreexistingModelTables(db *gorm.DB) (bool, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return false, fmt.Errorf("models.MigrateAllSQLite: sql.DB: %w", err)
	}
	allowed := modelTableNameSet()
	rows, err := sqlDB.Query(`SELECT tbl_name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return false, fmt.Errorf("models.MigrateAllSQLite: check preexisting tables: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var tblName string
		if err := rows.Scan(&tblName); err != nil {
			return false, fmt.Errorf("models.MigrateAllSQLite: scan preexisting table: %w", err)
		}
		if allowed[tblName] {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("models.MigrateAllSQLite: preexisting rows err: %w", err)
	}
	return false, nil
}

func captureSQLiteDDL(db *gorm.DB) ([]string, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("models.MigrateAllSQLite: sql.DB: %w", err)
	}
	allowed := modelTableNameSet()
	rows, err := sqlDB.Query(`SELECT type, tbl_name, sql FROM sqlite_master WHERE type IN ('table', 'index') AND sql IS NOT NULL ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END, name`)
	if err != nil {
		return nil, fmt.Errorf("models.MigrateAllSQLite: inspect sqlite_master: %w", err)
	}
	defer rows.Close()

	var statements []string
	tablesCaptured := 0
	for rows.Next() {
		var objType, tblName, stmt string
		if err := rows.Scan(&objType, &tblName, &stmt); err != nil {
			return nil, fmt.Errorf("models.MigrateAllSQLite: scan sqlite_master: %w", err)
		}
		if !allowed[tblName] {
			continue
		}
		if objType == "table" {
			tablesCaptured++
		}
		statements = append(statements, makeSQLiteDDLIdempotent(stmt))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("models.MigrateAllSQLite: rows err: %w", err)
	}
	if tablesCaptured != len(allowed) {
		return nil, fmt.Errorf("models.MigrateAllSQLite: captured %d/%d tables from sqlite_master", tablesCaptured, len(allowed))
	}
	return statements, nil
}

func applySQLiteDDL(db *gorm.DB, statements []string) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("models.MigrateAllSQLite: sql.DB: %w", err)
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		return fmt.Errorf("models.MigrateAllSQLite: begin tx: %w", err)
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("models.MigrateAllSQLite: exec cached ddl: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("models.MigrateAllSQLite: commit tx: %w", err)
	}
	return nil
}

func modelTableNameSet() map[string]bool {
	all := All()
	set := make(map[string]bool, len(all))
	for _, item := range all {
		if tabler, ok := item.(schema.Tabler); ok {
			set[tabler.TableName()] = true
		}
	}
	return set
}

func makeSQLiteDDLIdempotent(stmt string) string {
	trimmed := strings.TrimSpace(stmt)
	upper := strings.ToUpper(trimmed)
	switch {
	case strings.HasPrefix(upper, "CREATE TABLE IF NOT EXISTS "):
		return trimmed
	case strings.HasPrefix(upper, "CREATE TABLE "):
		return "CREATE TABLE IF NOT EXISTS " + trimmed[len("CREATE TABLE "):]
	case strings.HasPrefix(upper, "CREATE UNIQUE INDEX IF NOT EXISTS "):
		return trimmed
	case strings.HasPrefix(upper, "CREATE UNIQUE INDEX "):
		return "CREATE UNIQUE INDEX IF NOT EXISTS " + trimmed[len("CREATE UNIQUE INDEX "):]
	case strings.HasPrefix(upper, "CREATE INDEX IF NOT EXISTS "):
		return trimmed
	case strings.HasPrefix(upper, "CREATE INDEX "):
		return "CREATE INDEX IF NOT EXISTS " + trimmed[len("CREATE INDEX "):]
	default:
		return trimmed
	}
}
