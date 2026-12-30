package projectionintent

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newIntentFixture(t *testing.T) *gorm.DB {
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
	if err := db.AutoMigrate(&models.KnowledgeProjectionState{}, &models.ProjectionChange{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestRecordAdvancesEpochAndDedupes(t *testing.T) {
	db := newIntentFixture(t)
	ctx := context.Background()
	input := Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindAdd,
		DocumentID: "d1", DocumentVersionID: "v1", ContentHash: "h1"}
	first, err := Record(ctx, db, input)
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	second, err := Record(ctx, db, input)
	if err != nil {
		t.Fatalf("dedupe: %v", err)
	}
	if first != 1 || second != 1 {
		t.Fatalf("epochs = %d,%d, want 1,1", first, second)
	}
	third, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindUpdate,
		DocumentID: "d1", DocumentVersionID: "v2", ContentHash: "h2"})
	if err != nil || third != 2 {
		t.Fatalf("second change = %d, %v", third, err)
	}
	pending, err := Pending(ctx, db, "t1", "kb1", 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if err := MarkApplied(ctx, db, "t1", "kb1", 1); err != nil {
		t.Fatalf("mark applied: %v", err)
	}
	pending, err = Pending(ctx, db, "t1", "kb1", 10)
	if err != nil || len(pending) != 1 || pending[0].Epoch != 2 {
		t.Fatalf("pending after apply = %+v, %v", pending, err)
	}
}

func TestRecordDeleteInvalidatesAndACLNeedsKey(t *testing.T) {
	db := newIntentFixture(t)
	ctx := context.Background()
	if _, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindAdd,
		DocumentID: "d1", DocumentVersionID: "v1", ContentHash: "h1"}); err != nil {
		t.Fatalf("record add: %v", err)
	}
	if _, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindDelete,
		DocumentID: "d1", DocumentVersionID: "v1"}); err != nil {
		t.Fatalf("record delete: %v", err)
	}
	var state models.KnowledgeProjectionState
	if err := db.First(&state, "tenant_id = ? AND knowledge_base_id = ?", "t1", "kb1").Error; err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.InvalidatedAt == nil || state.TargetEpoch != 2 {
		t.Fatalf("state = %+v", state)
	}
	if _, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindACL}); err == nil {
		t.Fatalf("acl without key must fail")
	}
	if _, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindACL, IdempotencyKey: "acl:2"}); err != nil {
		t.Fatalf("acl with key: %v", err)
	}
	if _, err := Record(ctx, db, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: "bogus", IdempotencyKey: "x"}); err == nil {
		t.Fatalf("unknown kind must fail")
	}
}

func TestRecordTxRollsBackWithTransaction(t *testing.T) {
	db := newIntentFixture(t)
	err := db.Transaction(func(tx *gorm.DB) error {
		if _, err := RecordTx(tx, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindAdd,
			DocumentVersionID: "v1", ContentHash: "h1"}); err != nil {
			return err
		}
		return context.Canceled
	})
	if err == nil {
		t.Fatalf("transaction should roll back")
	}
	var count int64
	if err := db.Model(&models.ProjectionChange{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("changes after rollback = %d", count)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, err := RecordTx(tx, Input{TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindAdd,
			DocumentVersionID: "v1", ContentHash: "h1"})
		return err
	}); err != nil {
		t.Fatalf("record tx: %v", err)
	}
	if err := db.Model(&models.ProjectionChange{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("changes = %d, %v", count, err)
	}
}

type recordingPGConn struct {
	queries *[]string
}

func (c *recordingPGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *recordingPGConn) Close() error                        { return nil }
func (c *recordingPGConn) Begin() (driver.Tx, error)           { return noopTx{}, nil }
func (c *recordingPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return noopTx{}, nil
}
func (c *recordingPGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	*c.queries = append(*c.queries, query)
	return driver.RowsAffected(1), nil
}
func (c *recordingPGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*c.queries = append(*c.queries, query)
	lower := strings.ToLower(query)
	if strings.Contains(lower, "knowledge_projection_states") && strings.Contains(lower, "for update") {
		return &singleEpochRows{cols: []string{"tenant_id", "knowledge_base_id", "target_epoch"}, vals: []driver.Value{"t1", "kb1", int64(3)}}, nil
	}
	if strings.Contains(lower, "returning target_epoch") {
		return &singleEpochRows{cols: []string{"target_epoch"}, vals: []driver.Value{int64(4)}}, nil
	}
	return &singleEpochRows{cols: []string{"epoch"}, done: true}, nil
}

type recordingPGConnector struct{ queries *[]string }

func (c *recordingPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &recordingPGConn{queries: c.queries}, nil
}
func (c *recordingPGConnector) Driver() driver.Driver { return recordingPGDriver{} }

type recordingPGDriver struct{}

func (recordingPGDriver) Open(string) (driver.Conn, error) { return nil, errors.New("not used") }

type noopTx struct{}

func (noopTx) Commit() error   { return nil }
func (noopTx) Rollback() error { return nil }

type singleEpochRows struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *singleEpochRows) Columns() []string { return r.cols }
func (r *singleEpochRows) Close() error      { return nil }
func (r *singleEpochRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	copy(dest, r.vals)
	r.done = true
	return nil
}

func TestRecordTxLocksStateForUpdateBeforeIdempotencyLookup(t *testing.T) {
	var queries []string
	sqlDB := sql.OpenDB(&recordingPGConnector{queries: &queries})
	defer sqlDB.Close()

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB, PreferSimpleProtocol: true}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open mock pg: %v", err)
	}

	epoch, err := RecordTx(db, Input{
		TenantID: "t1", KnowledgeBaseID: "kb1", Kind: KindAdd,
		DocumentID: "d1", DocumentVersionID: "v1", ContentHash: "h1",
	})
	if err != nil {
		t.Fatalf("RecordTx: %v", err)
	}
	if epoch != 4 {
		t.Fatalf("epoch = %d, want 4", epoch)
	}

	lockIdx, lookupIdx := -1, -1
	for i, q := range queries {
		lower := strings.ToLower(q)
		if lockIdx == -1 && strings.Contains(lower, "knowledge_projection_states") && strings.Contains(lower, "for update") {
			lockIdx = i
		}
		if lookupIdx == -1 && strings.Contains(lower, "projection_changes") && strings.Contains(lower, "idempotency_key") && strings.HasPrefix(strings.TrimSpace(lower), "select") {
			lookupIdx = i
		}
	}
	if lockIdx == -1 {
		t.Fatalf("expected FOR UPDATE lock on knowledge_projection_states, saw queries:\n%s", strings.Join(queries, "\n"))
	}
	if lookupIdx == -1 {
		t.Fatalf("expected idempotency_key lookup on projection_changes, saw queries:\n%s", strings.Join(queries, "\n"))
	}
	if lockIdx > lookupIdx {
		t.Fatalf("FOR UPDATE lock (idx=%d) must execute BEFORE idempotency_key lookup (idx=%d):\n%s",
			lockIdx, lookupIdx, strings.Join(queries, "\n"))
	}
}
