package tenantdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestRequestTransactionEnforcePaths(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	unreachable, err := gorm.Open(postgres.Open("host=127.0.0.1 port=1 user=x dbname=x sslmode=disable connect_timeout=1"), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open postgres dialector: %v", err)
	}
	if _, _, err := BeginRequestTx(context.Background(), unreachable, " "); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("empty tenant request tx = %v, want tenant required", err)
	}
	if _, finish, err := BeginRequestTx(context.Background(), unreachable, "tenant-1"); err == nil {
		finish(nil)
		t.Fatal("unreachable postgres must fail to begin the request transaction")
	}
	if err := InTx(context.Background(), unreachable, "tenant-1", func(*gorm.DB) error { return nil }); err == nil {
		t.Fatal("unreachable postgres must fail the service transaction")
	}

	fileDB, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "tx.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	tx := fileDB.Begin()
	if tx.Error != nil {
		t.Fatalf("begin sqlite: %v", tx.Error)
	}
	if err := setTenantContext(tx, "tenant-1"); err == nil {
		t.Fatal("set_config is PostgreSQL-only and must fail on SQLite")
	}
	_ = tx.Rollback().Error

	InstallOperationTxCallbacks(unreachable)
	var rows []scopedRow
	queryErr := unreachable.WithContext(WithTenant(context.Background(), "tenant-1")).Find(&rows).Error
	if queryErr == nil || !strings.Contains(queryErr.Error(), "begin tenant operation transaction") {
		t.Fatalf("query with tenant under enforce must open operation tx, got: %v", queryErr)
	}
	scoped, err := Scoped(unreachable, "tenant-1")
	if err != nil {
		t.Fatalf("Scoped in enforce without open tx should attach context cleanly, got: %v", err)
	}
	if err := scoped.Find(&rows).Error; err == nil || !strings.Contains(err.Error(), "begin tenant operation transaction") {
		t.Fatalf("MustScoped query under enforce must open operation tx, got: %v", err)
	}
}

func TestPostgresEnforceOperationTxAndInTx(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	if TxTenantFrom(nil) != "" {
		t.Fatal("nil context must yield empty tx tenant")
	}
	if TxTenantFrom(WithTxTenant(nil, "t1")) != "t1" {
		t.Fatal("WithTxTenant(nil) must safely promote to background context")
	}

	recorder := &fakePGRecorder{}
	db := openFakePostgresDB(t, recorder)
	InstallOperationTxCallbacks(db)

	ctx := WithTenant(context.Background(), "t-enforce")

	// Standalone Query runs inside a short operation transaction with set_config.
	var rows []scopedRow
	if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
		t.Fatalf("query in enforce mode failed: %v", err)
	}
	if recorder.begins != 1 || recorder.commits != 1 || recorder.setConfigs != 1 {
		t.Fatalf("unexpected query tx counts: %+v", recorder)
	}

	// Standalone Create/Update/Delete each run in short operation transactions.
	recorder.reset()
	if err := db.WithContext(ctx).Create(&scopedRow{ID: "r1", TenantID: "t-enforce"}).Error; err != nil {
		t.Fatalf("create in enforce mode failed: %v", err)
	}
	if err := db.WithContext(ctx).Model(&scopedRow{}).Where("id = ?", "r1").Update("tenant_id", "t-enforce").Error; err != nil {
		t.Fatalf("update in enforce mode failed: %v", err)
	}
	if err := db.WithContext(ctx).Where("id = ?", "r1").Delete(&scopedRow{}).Error; err != nil {
		t.Fatalf("delete in enforce mode failed: %v", err)
	}
	if err := db.WithContext(ctx).Exec("DELETE FROM scoped_rows WHERE id = ?", "r1").Error; err != nil {
		t.Fatalf("raw exec in enforce mode failed: %v", err)
	}
	if recorder.begins != 4 || recorder.commits != 4 || recorder.setConfigs != 4 {
		t.Fatalf("expected 4 op txs/commits/set_configs for write+raw ops, got %+v", recorder)
	}

	// Failed statement rolls back its operation transaction.
	recorder.reset()
	recorder.failExecPattern = "DELETE FROM"
	if err := db.WithContext(ctx).Exec("DELETE FROM scoped_rows").Error; err == nil {
		t.Fatal("expected forced exec error")
	}
	if recorder.rollbacks != 1 || recorder.commits != 0 {
		t.Fatalf("failed op tx must rollback cleanly, got %+v", recorder)
	}

	// Failed set_config aborts operation tx before SQL runs.
	recorder.reset()
	recorder.failExecPattern = "set_config"
	if err := db.WithContext(ctx).Find(&rows).Error; err == nil || !strings.Contains(err.Error(), "set tenant rls context") {
		t.Fatalf("expected set_config failure, got: %v", err)
	}
	if recorder.rollbacks != 1 || recorder.commits != 0 {
		t.Fatalf("failed set_config must rollback op tx, got %+v", recorder)
	}

	// InTx binds set_config once for the whole transaction and skips redundant set_config in inner ops.
	recorder.reset()
	if err := InTx(context.Background(), db, "t-enforce", func(tx *gorm.DB) error {
		if TxTenantFrom(tx.Statement.Context) != "t-enforce" {
			t.Fatalf("expected TxTenantFrom=t-enforce inside InTx, got %q", TxTenantFrom(tx.Statement.Context))
		}
		if err := tx.Create(&scopedRow{ID: "r2", TenantID: "t-enforce"}).Error; err != nil {
			return err
		}
		return tx.Find(&rows).Error
	}); err != nil {
		t.Fatalf("InTx failed: %v", err)
	}
	if recorder.begins != 1 || recorder.commits != 1 || recorder.setConfigs != 1 {
		t.Fatalf("InTx should issue exactly 1 BEGIN/COMMIT/set_config, got %+v", recorder)
	}

	// Manual db.Transaction without InTx still binds set_config on write when TxTenantFrom differs.
	recorder.reset()
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.WithContext(WithTenant(context.Background(), "t-manual")).Create(&scopedRow{ID: "r3", TenantID: "t-manual"}).Error
	}); err != nil {
		t.Fatalf("manual db.Transaction failed: %v", err)
	}
	if recorder.begins != 1 || recorder.commits != 1 || recorder.setConfigs != 1 {
		t.Fatalf("manual db.Transaction write should bind set_config once, got %+v", recorder)
	}

	// BeginRequestTx + CommitRequestTx commit error + rollback paths.
	recorder.reset()
	reqCtx, finish, err := BeginRequestTx(context.Background(), db, "t-req")
	if err != nil {
		t.Fatalf("BeginRequestTx failed: %v", err)
	}
	if TxTenantFrom(reqCtx) != "t-req" || !RequestTxActive(reqCtx) {
		t.Fatalf("BeginRequestTx must bind tenant and active tx")
	}
	MarkRollback(reqCtx)
	finish(nil)
	finish(nil) // idempotent second call
	if recorder.rollbacks != 1 || recorder.commits != 0 {
		t.Fatalf("marked rollback must rollback request tx once, got %+v", recorder)
	}

	recorder.reset()
	reqCtx2, finish2, err := BeginRequestTx(context.Background(), db, "t-req")
	if err != nil {
		t.Fatalf("second BeginRequestTx failed: %v", err)
	}
	recorder.failCommit = true
	if err := CommitRequestTx(reqCtx2); err == nil || !strings.Contains(err.Error(), "commit tenant request transaction") {
		t.Fatalf("expected CommitRequestTx commit error, got %v", err)
	}
	finish2(nil) // state already marked done by CommitRequestTx

	// Empty tenant fails closed in InTx.
	if err := InTx(context.Background(), db, " ", func(*gorm.DB) error { return nil }); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("expected ErrTenantRequired, got %v", err)
	}
}

type fakePGRecorder struct {
	begins                 int
	commits                int
	rollbacks              int
	setConfigs             int
	failExecPattern        string
	failCommit             bool
	transientSetConfigErrs []error
}

func (r *fakePGRecorder) reset() {
	r.begins = 0
	r.commits = 0
	r.rollbacks = 0
	r.setConfigs = 0
	r.failExecPattern = ""
	r.failCommit = false
	r.transientSetConfigErrs = nil
}

func openFakePostgresDB(t *testing.T, rec *fakePGRecorder) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(&fakePGConnector{rec: rec})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake postgres gorm db: %v", err)
	}
	return db
}

type fakePGConnector struct{ rec *fakePGRecorder }

func (c *fakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGConn{rec: c.rec}, nil
}

func (c *fakePGConnector) Driver() driver.Driver { return &fakePGDriver{rec: c.rec} }

type fakePGDriver struct{ rec *fakePGRecorder }

func (d *fakePGDriver) Open(string) (driver.Conn, error) { return &fakePGConn{rec: d.rec}, nil }

type fakePGConn struct{ rec *fakePGRecorder }

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return fakePGStmt{}, nil }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) {
	c.rec.begins++
	return &fakePGTx{rec: c.rec}, nil
}
func (c *fakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.rec.begins++
	return &fakePGTx{rec: c.rec}, nil
}
func (c *fakePGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "set_config") {
		if len(c.rec.transientSetConfigErrs) > 0 {
			err := c.rec.transientSetConfigErrs[0]
			c.rec.transientSetConfigErrs = c.rec.transientSetConfigErrs[1:]
			return nil, err
		}
		if c.rec.failExecPattern != "" && strings.Contains(query, c.rec.failExecPattern) {
			return nil, errors.New("forced set_config error")
		}
		c.rec.setConfigs++
		return driver.RowsAffected(1), nil
	}
	if c.rec.failExecPattern != "" && strings.Contains(query, c.rec.failExecPattern) {
		return nil, errors.New("forced exec error")
	}
	return driver.RowsAffected(1), nil
}
func (c *fakePGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.rec.failExecPattern != "" && strings.Contains(query, c.rec.failExecPattern) {
		return nil, errors.New("forced query error")
	}
	return &fakePGRows{}, nil
}

type fakePGTx struct{ rec *fakePGRecorder }

func (tx *fakePGTx) Commit() error {
	if tx.rec.failCommit {
		return errors.New("forced commit error")
	}
	tx.rec.commits++
	return nil
}
func (tx *fakePGTx) Rollback() error {
	tx.rec.rollbacks++
	return nil
}

type fakePGStmt struct{}

func (fakePGStmt) Close() error                               { return nil }
func (fakePGStmt) NumInput() int                              { return -1 }
func (fakePGStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (fakePGStmt) Query([]driver.Value) (driver.Rows, error)  { return &fakePGRows{}, nil }

type fakePGRows struct{}

func (*fakePGRows) Columns() []string         { return []string{"id", "tenant_id"} }
func (*fakePGRows) Close() error              { return nil }
func (*fakePGRows) Next([]driver.Value) error { return io.EOF }

func TestBeginRequestTxSweepsStalePoolConnections(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{
		transientSetConfigErrs: []error{
			errors.New("FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"),
			io.EOF,
			errors.New("ERROR: cannot execute SELECT in a read-only transaction (SQLSTATE 25006)"),
		},
	}
	db := openFakePostgresDB(t, rec)
	reqCtx, finish, err := BeginRequestTx(context.Background(), db, "t-failover")
	if err != nil {
		t.Fatalf("BeginRequestTx should sweep stale pooled sockets and succeed, got %v", err)
	}
	if rec.begins != 4 || rec.rollbacks != 3 || rec.setConfigs != 1 {
		t.Fatalf("unexpected retry counters after failover sweep: %+v", rec)
	}
	finish(nil)
	_ = reqCtx
}
