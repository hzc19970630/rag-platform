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
	t.Cleanup(func() {
		if sqlDB, closeErr := fileDB.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})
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
	txOpts                 []driver.TxOptions
	failExecPattern        string
	failCommit             bool
	transientBeginErrs     []error
	transientSetConfigErrs []error
}

func (r *fakePGRecorder) reset() {
	r.begins = 0
	r.commits = 0
	r.rollbacks = 0
	r.setConfigs = 0
	r.txOpts = nil
	r.failExecPattern = ""
	r.failCommit = false
	r.transientBeginErrs = nil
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
	if len(c.rec.transientBeginErrs) > 0 {
		err := c.rec.transientBeginErrs[0]
		c.rec.transientBeginErrs = c.rec.transientBeginErrs[1:]
		return nil, err
	}
	c.rec.begins++
	return &fakePGTx{rec: c.rec}, nil
}
func (c *fakePGConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if len(c.rec.transientBeginErrs) > 0 {
		err := c.rec.transientBeginErrs[0]
		c.rec.transientBeginErrs = c.rec.transientBeginErrs[1:]
		return nil, err
	}
	c.rec.begins++
	c.rec.txOpts = append(c.rec.txOpts, opts)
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

func TestInTxSweepsStalePoolConnectionsAndRollsBackOnPanic(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{
		transientBeginErrs: []error{
			errors.New("read tcp: connection reset by peer"),
		},
		transientSetConfigErrs: []error{
			errors.New("ERROR: cannot execute SELECT in a read-only transaction (SQLSTATE 25006)"),
			io.EOF,
		},
	}
	db := openFakePostgresDB(t, rec)
	fnCalls := 0
	err := InTx(context.Background(), db, "t-ha", func(tx *gorm.DB) error {
		fnCalls++
		return tx.Create(&scopedRow{ID: "r-ha", TenantID: "t-ha"}).Error
	})
	if err != nil {
		t.Fatalf("InTx should recover from stale pool connections before executing fn, got: %v", err)
	}
	if fnCalls != 1 || rec.begins != 3 || rec.rollbacks != 2 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("unexpected InTx HA failover counters: fnCalls=%d rec=%+v", fnCalls, rec)
	}

	// Panic inside fn must roll back the transaction cleanly.
	rec.reset()
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = InTx(context.Background(), db, "t-ha", func(*gorm.DB) error {
			panic("callback boom")
		})
	}()
	if !panicked {
		t.Fatal("expected panic to propagate out of InTx")
	}
	if rec.begins != 1 || rec.rollbacks != 1 || rec.commits != 0 {
		t.Fatalf("panic in InTx must roll back cleanly, got %+v", rec)
	}
}

func TestStartOperationTxSweepsStaleConnectionsAndCleansLeakedState(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{
		transientBeginErrs: []error{
			errors.New("broken pipe"),
		},
		transientSetConfigErrs: []error{
			errors.New("FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"),
		},
	}
	db := openFakePostgresDB(t, rec)
	InstallOperationTxCallbacks(db)

	var rows []scopedRow
	ctx := WithTenant(context.Background(), "t-op-ha")
	if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
		t.Fatalf("standalone Find should retry stale pool conn in startOperationTx, got: %v", err)
	}
	if rec.begins != 2 || rec.rollbacks != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("unexpected startOperationTx failover counters: %+v", rec)
	}

	// Simulate leaked operation tx state (e.g. a panic between begin and end callbacks).
	rec.reset()
	leakedSession := db.WithContext(ctx)
	startOperationTx(leakedSession, "t-op-ha")
	if !inTransaction(leakedSession) {
		t.Fatal("expected operation tx to be attached to statement")
	}
	// Starting a new op tx (or explicit cleanup) must roll back the leaked tx and restore pool.
	startOperationTx(leakedSession, "t-op-ha")
	if rec.rollbacks != 1 {
		t.Fatalf("expected leaked operation tx to be rolled back, got rollbacks=%d", rec.rollbacks)
	}
	endOperationTx(leakedSession)
	if rec.commits != 1 || inTransaction(leakedSession) {
		t.Fatalf("expected second op tx to commit and restore pool, got %+v inTx=%v", rec, inTransaction(leakedSession))
	}
}

func TestShadowModeSetConfigOnlyRunsInsideTransaction(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeShadow)); err != nil {
		t.Fatalf("configure shadow mode: %v", err)
	}
	rec := &fakePGRecorder{}
	db := openFakePostgresDB(t, rec)

	// Outside a transaction, Scoped and SetContext must NOT issue autocommit set_config(..., true).
	if _, err := Scoped(db, "t-shadow"); err != nil {
		t.Fatalf("Scoped outside tx in shadow mode: %v", err)
	}
	if err := SetContext(db, "t-shadow"); err != nil {
		t.Fatalf("SetContext outside tx in shadow mode: %v", err)
	}
	if rec.setConfigs != 0 {
		t.Fatalf("shadow mode outside tx must not run set_config(..., true), got %d", rec.setConfigs)
	}

	// Inside a transaction, both Scoped and SetContext apply set_config(..., true).
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin tx: %v", tx.Error)
	}
	if _, err := Scoped(tx, "t-shadow"); err != nil {
		t.Fatalf("Scoped inside tx in shadow mode: %v", err)
	}
	if err := SetContext(tx, "t-shadow"); err != nil {
		t.Fatalf("SetContext inside tx in shadow mode: %v", err)
	}
	_ = tx.Rollback().Error
	if rec.setConfigs != 2 {
		t.Fatalf("shadow mode inside tx must issue set_config, got %d", rec.setConfigs)
	}
}

func TestStandaloneWritesWithDefaultTransactionsSweepStaleConnections(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{
		transientBeginErrs: []error{
			errors.New("read tcp: connection reset by peer"),
		},
		transientSetConfigErrs: []error{
			errors.New("ERROR: cannot execute SELECT in a read-only transaction (SQLSTATE 25006)"),
		},
	}
	sqlDB := sql.OpenDB(&fakePGConnector{rec: rec})
	t.Cleanup(func() { _ = sqlDB.Close() })
	// Mirror production persistence.Open: SkipDefaultTransaction is FALSE.
	db, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: false,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open fake postgres default-tx db: %v", err)
	}
	InstallOperationTxCallbacks(db)

	ctx := WithTenant(context.Background(), "t-default-tx")
	if err := db.WithContext(ctx).Create(&scopedRow{ID: "r1", TenantID: "t-default-tx"}).Error; err != nil {
		t.Fatalf("standalone Create with SkipDefaultTransaction=false must sweep stale conns, got: %v", err)
	}
	if rec.begins != 2 || rec.rollbacks != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("unexpected Create failover counters: %+v", rec)
	}

	// Update and Delete also run inside our op tx with stale-connection retry.
	rec.reset()
	rec.transientSetConfigErrs = []error{io.EOF}
	if err := db.WithContext(ctx).Model(&scopedRow{}).Where("id = ?", "r1").Update("tenant_id", "t-default-tx").Error; err != nil {
		t.Fatalf("standalone Update must sweep stale conns, got: %v", err)
	}
	if rec.begins != 2 || rec.rollbacks != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("unexpected Update failover counters: %+v", rec)
	}

	rec.reset()
	rec.transientBeginErrs = []error{errors.New("broken pipe")}
	if err := db.WithContext(ctx).Where("id = ?", "r1").Delete(&scopedRow{}).Error; err != nil {
		t.Fatalf("standalone Delete must sweep stale conns, got: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("unexpected Delete failover counters: %+v", rec)
	}
}

func TestNilContextHandledSafelyInInTxAndBeginRequestTx(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{}
	db := openFakePostgresDB(t, rec)

	if WithTenant(nil, "t-nil") == nil {
		t.Fatal("WithTenant(nil) must return a non-nil context")
	}
	if err := InTx(nil, db, "t-nil", func(tx *gorm.DB) error {
		return tx.Create(&scopedRow{ID: "r-nil", TenantID: "t-nil"}).Error
	}); err != nil {
		t.Fatalf("InTx(nil) failed: %v", err)
	}
	reqCtx, finish, err := BeginRequestTx(nil, db, "t-nil")
	if err != nil {
		t.Fatalf("BeginRequestTx(nil) failed: %v", err)
	}
	if !RequestTxActive(reqCtx) {
		t.Fatal("expected active request tx from BeginRequestTx(nil)")
	}
	finish(nil)
}

func TestManualTransactionBindsTenantContextOnQueryRawAndRow(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{}
	db := openFakePostgresDB(t, rec)
	InstallOperationTxCallbacks(db)

	ctx := WithTenant(context.Background(), "t-manual-read")

	// Raw db.Transaction Find() binds app.tenant_id symmetrically with Create().
	rec.reset()
	if err := db.Transaction(func(tx *gorm.DB) error {
		var rows []scopedRow
		return tx.WithContext(ctx).Find(&rows).Error
	}); err != nil {
		t.Fatalf("manual db.Transaction Find failed: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("manual db.Transaction Find should bind set_config once, got %+v", rec)
	}

	// Raw db.Transaction Raw().Exec() binds app.tenant_id.
	rec.reset()
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.WithContext(ctx).Exec("SELECT 1").Error
	}); err != nil {
		t.Fatalf("manual db.Transaction Exec failed: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("manual db.Transaction Exec should bind set_config once, got %+v", rec)
	}

	// Raw db.Transaction Row() and Rows() bind app.tenant_id via Row() op_tx callback.
	rec.reset()
	if err := db.Transaction(func(tx *gorm.DB) error {
		rows, err := tx.WithContext(ctx).Raw("SELECT id, tenant_id FROM scoped_rows").Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("manual db.Transaction Rows failed: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("manual db.Transaction Rows should bind set_config once, got %+v", rec)
	}

	// Inside InTx, Row()/Rows() reuse the already-bound tenant without redundant set_config.
	rec.reset()
	if err := InTx(context.Background(), db, "t-manual-read", func(tx *gorm.DB) error {
		rows, err := tx.Raw("SELECT id, tenant_id FROM scoped_rows").Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		return rows.Err()
	}); err != nil {
		t.Fatalf("InTx Rows failed: %v", err)
	}
	if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
		t.Fatalf("InTx Rows should issue exactly 1 set_config total, got %+v", rec)
	}
}

func TestInTxRejectsCrossTenantSwitchAndNilDB(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	// Nil DB returns a clean error instead of panicking.
	if err := InTx(context.Background(), nil, "t-a", func(*gorm.DB) error { return nil }); err == nil {
		t.Fatal("InTx with nil db must return an error")
	}

	rec := &fakePGRecorder{}
	db := openFakePostgresDB(t, rec)

	// Nested InTx on an already-bound transaction must reject switching to a different tenant.
	err := InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
		return InTx(tx.Statement.Context, tx, "tenant-b", func(*gorm.DB) error {
			t.Fatal("cross-tenant nested InTx must not execute callback")
			return nil
		})
	})
	if !errors.Is(err, ErrTenantScopeMismatch) {
		t.Fatalf("nested cross-tenant InTx = %v, want ErrTenantScopeMismatch", err)
	}

	// Active request transaction must reject InTx for a different tenant.
	reqCtx, finish, err := BeginRequestTx(context.Background(), db, "tenant-a")
	if err != nil {
		t.Fatalf("BeginRequestTx: %v", err)
	}
	defer finish(nil)
	if err := InTx(reqCtx, db, "tenant-b", func(*gorm.DB) error {
		t.Fatal("cross-tenant request-tx InTx must not execute callback")
		return nil
	}); !errors.Is(err, ErrTenantScopeMismatch) {
		t.Fatalf("cross-tenant request-tx InTx = %v, want ErrTenantScopeMismatch", err)
	}
}

func TestScopedRejectsNestedCrossTenantPoisoning(t *testing.T) {
	if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
		t.Fatalf("configure rls mode: %v", err)
	}
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	rec := &fakePGRecorder{}
	db := openFakePostgresDB(t, rec)
	InstallOperationTxCallbacks(db)

	// 1. Inside a tenant-a InTx, nested Scoped(tx, "tenant-b") MUST error with
	//    ErrTenantScopeMismatch, record the error on tx, and never issue set_config for tenant-b.
	err := InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
		if TxTenantFrom(tx.Statement.Context) != "tenant-a" {
			t.Fatalf("expected active tx tenant-a, got %q", TxTenantFrom(tx.Statement.Context))
		}
		// Same-tenant nested Scoped succeeds without extra set_config.
		if _, sameErr := Scoped(tx, "tenant-a"); sameErr != nil {
			t.Fatalf("same-tenant Scoped inside InTx failed: %v", sameErr)
		}
		if rec.setConfigs != 1 {
			t.Fatalf("same-tenant Scoped should not re-issue set_config, got %d", rec.setConfigs)
		}
		// Cross-tenant Scoped MUST fail with ErrTenantScopeMismatch.
		scopedB, crossErr := Scoped(tx, "tenant-b")
		if scopedB != nil || !errors.Is(crossErr, ErrTenantScopeMismatch) {
			t.Fatalf("nested Scoped(tx, tenant-b) = (%v, %v), want (nil, ErrTenantScopeMismatch)", scopedB, crossErr)
		}
		if !errors.Is(tx.Error, ErrTenantScopeMismatch) {
			t.Fatalf("expected tx.Error to carry ErrTenantScopeMismatch, got %v", tx.Error)
		}
		if TxTenantFrom(tx.Statement.Context) != "tenant-a" {
			t.Fatalf("active tx tenant was altered: got %q, want tenant-a", TxTenantFrom(tx.Statement.Context))
		}
		return crossErr
	})
	if !errors.Is(err, ErrTenantScopeMismatch) {
		t.Fatalf("InTx error = %v, want ErrTenantScopeMismatch", err)
	}
	if rec.setConfigs != 1 || rec.rollbacks != 1 || rec.commits != 0 {
		t.Fatalf("cross-tenant Scoped must never overwrite app.tenant_id and must rollback, got %+v", rec)
	}

	// 2. Inside BeginRequestTx for tenant-a, Scoped(db.WithContext(reqCtx), "tenant-b") fails closed.
	rec.reset()
	reqCtx, finish, err := BeginRequestTx(context.Background(), db, "tenant-a")
	if err != nil {
		t.Fatalf("BeginRequestTx: %v", err)
	}
	defer finish(nil)
	if _, err := Scoped(db.WithContext(reqCtx), "tenant-b"); !errors.Is(err, ErrTenantScopeMismatch) {
		t.Fatalf("request-tx Scoped(tenant-b) = %v, want ErrTenantScopeMismatch", err)
	}
	if rec.setConfigs != 1 {
		t.Fatalf("request-tx cross-tenant Scoped must not call set_config, got %d", rec.setConfigs)
	}

	// 3. SetContext inside a bound tx also rejects cross-tenant switching.
	rec.reset()
	_ = InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
		if err := SetContext(tx, "tenant-b"); !errors.Is(err, ErrTenantScopeMismatch) {
			t.Fatalf("SetContext(tx, tenant-b) = %v, want ErrTenantScopeMismatch", err)
		}
		return nil
	})
	if rec.setConfigs != 1 {
		t.Fatalf("cross-tenant SetContext must not call set_config, got %d", rec.setConfigs)
	}

	// 4. Operation callbacks reject cross-tenant WithTenant inside a bound tx.
	rec.reset()
	_ = InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
		var rows []scopedRow
		poisonCtx := WithTenant(tx.Statement.Context, "tenant-b")
		if err := tx.WithContext(poisonCtx).Find(&rows).Error; !errors.Is(err, ErrTenantScopeMismatch) {
			t.Fatalf("cross-tenant Find inside bound tx = %v, want ErrTenantScopeMismatch", err)
		}
		return nil
	})
	if rec.setConfigs != 1 {
		t.Fatalf("cross-tenant Find inside bound tx must not call set_config, got %d", rec.setConfigs)
	}
}

func TestInReadOnlySnapshotTxIsolationRetryAndFallbacks(t *testing.T) {
	defer func() { _ = ConfigureRLSMode(string(RLSModeShadow)) }()

	t.Run("Postgres opens repeatable-read read-only tx with single set_config and stale-conn retry", func(t *testing.T) {
		if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
			t.Fatalf("configure enforce mode: %v", err)
		}
		rec := &fakePGRecorder{
			transientBeginErrs:     []error{errors.New("connection reset by peer")},
			transientSetConfigErrs: []error{io.EOF},
		}
		db := openFakePostgresDB(t, rec)
		InstallOperationTxCallbacks(db)

		err := InReadOnlySnapshotTx(context.Background(), db, "tenant-snap", func(tx *gorm.DB) error {
			if TxTenantFrom(tx.Statement.Context) != "tenant-snap" {
				t.Fatalf("TxTenantFrom = %q, want tenant-snap", TxTenantFrom(tx.Statement.Context))
			}
			var rows []scopedRow
			if err := MustScoped(tx, "tenant-snap").Find(&rows).Error; err != nil {
				return err
			}
			return MustScoped(tx, "tenant-snap").Find(&rows).Error
		})
		if err != nil {
			t.Fatalf("InReadOnlySnapshotTx: %v", err)
		}
		if rec.begins != 2 || rec.rollbacks != 1 || rec.commits != 1 || rec.setConfigs != 1 {
			t.Fatalf("unexpected snapshot tx counters: %+v", rec)
		}
		if len(rec.txOpts) != 2 {
			t.Fatalf("expected 2 BeginTx option records, got %d", len(rec.txOpts))
		}
		lastOpt := rec.txOpts[len(rec.txOpts)-1]
		if lastOpt.Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || !lastOpt.ReadOnly {
			t.Fatalf("BeginTx opts = %+v, want RepeatableRead + ReadOnly", lastOpt)
		}
	})

	t.Run("WithTenant context issues exactly one set_config under operation callbacks", func(t *testing.T) {
		if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
			t.Fatalf("configure enforce mode: %v", err)
		}
		rec := &fakePGRecorder{}
		db := openFakePostgresDB(t, rec)
		InstallOperationTxCallbacks(db)

		ctx := WithTenant(context.Background(), "tenant-snap")
		if err := InReadOnlySnapshotTx(ctx, db, "tenant-snap", func(tx *gorm.DB) error {
			var rows []scopedRow
			return MustScoped(tx, "tenant-snap").Find(&rows).Error
		}); err != nil {
			t.Fatalf("InReadOnlySnapshotTx with WithTenant ctx: %v", err)
		}
		if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
			t.Fatalf("InReadOnlySnapshotTx with WithTenant ctx counters = %+v, want begins=1 commits=1 setConfigs=1", rec)
		}

		rec.reset()
		if err := InTx(ctx, db, "tenant-snap", func(tx *gorm.DB) error {
			var rows []scopedRow
			return MustScoped(tx, "tenant-snap").Find(&rows).Error
		}); err != nil {
			t.Fatalf("InTx with WithTenant ctx: %v", err)
		}
		if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
			t.Fatalf("InTx with WithTenant ctx counters = %+v, want begins=1 commits=1 setConfigs=1", rec)
		}

		rec.reset()
		reqCtx, finish, err := BeginRequestTx(ctx, db, "tenant-snap")
		if err != nil {
			t.Fatalf("BeginRequestTx with WithTenant ctx: %v", err)
		}
		var rows []scopedRow
		if err := MustScoped(db.WithContext(reqCtx), "tenant-snap").Find(&rows).Error; err != nil {
			finish(err)
			t.Fatalf("request tx query: %v", err)
		}
		finish(nil)
		if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
			t.Fatalf("BeginRequestTx with WithTenant ctx counters = %+v, want begins=1 commits=1 setConfigs=1", rec)
		}

		// Nested InTx on an already-open raw db.Transaction with WithTenant ctx also issues exactly one set_config.
		rec.reset()
		if err := db.Transaction(func(rawTx *gorm.DB) error {
			return InTx(ctx, rawTx, "tenant-snap", func(tx *gorm.DB) error {
				var rows []scopedRow
				return MustScoped(tx, "tenant-snap").Find(&rows).Error
			})
		}); err != nil {
			t.Fatalf("nested raw db.Transaction InTx with WithTenant ctx: %v", err)
		}
		if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != 1 {
			t.Fatalf("nested raw tx InTx counters = %+v, want begins=1 commits=1 setConfigs=1", rec)
		}
	})

	t.Run("Shadow and Off modes still use repeatable-read read-only on Postgres", func(t *testing.T) {
		for _, tc := range []struct {
			mode           RLSMode
			wantSetConfigs int
		}{
			{mode: RLSModeShadow, wantSetConfigs: 1},
			{mode: RLSModeOff, wantSetConfigs: 0},
		} {
			if err := ConfigureRLSMode(string(tc.mode)); err != nil {
				t.Fatalf("configure mode %s: %v", tc.mode, err)
			}
			rec := &fakePGRecorder{}
			db := openFakePostgresDB(t, rec)
			if err := InReadOnlySnapshotTx(context.Background(), db, "tenant-snap", func(tx *gorm.DB) error {
				var rows []scopedRow
				return tx.Find(&rows).Error
			}); err != nil {
				t.Fatalf("mode %s snapshot tx: %v", tc.mode, err)
			}
			if rec.begins != 1 || rec.commits != 1 || rec.setConfigs != tc.wantSetConfigs {
				t.Fatalf("mode %s counters = %+v, want setConfigs=%d", tc.mode, rec, tc.wantSetConfigs)
			}
			if len(rec.txOpts) != 1 || rec.txOpts[0].Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || !rec.txOpts[0].ReadOnly {
				t.Fatalf("mode %s opts = %+v, want RepeatableRead+ReadOnly", tc.mode, rec.txOpts)
			}
		}
	})

	t.Run("error and panic roll back snapshot tx cleanly and empty tenant fails closed", func(t *testing.T) {
		if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
			t.Fatalf("configure enforce mode: %v", err)
		}
		rec := &fakePGRecorder{}
		db := openFakePostgresDB(t, rec)

		if err := InReadOnlySnapshotTx(context.Background(), db, "  ", func(*gorm.DB) error { return nil }); !errors.Is(err, ErrTenantRequired) {
			t.Fatalf("empty tenant error = %v, want ErrTenantRequired", err)
		}
		if err := InReadOnlySnapshotTx(context.Background(), nil, "tenant-a", func(*gorm.DB) error { return nil }); err == nil {
			t.Fatal("nil db must return error")
		}

		boom := errors.New("snapshot failure")
		if err := InReadOnlySnapshotTx(context.Background(), db, "tenant-a", func(*gorm.DB) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("error = %v, want %v", err, boom)
		}
		if rec.rollbacks != 1 || rec.commits != 0 {
			t.Fatalf("failed snapshot tx must roll back: %+v", rec)
		}

		rec.reset()
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = InReadOnlySnapshotTx(context.Background(), db, "tenant-a", func(*gorm.DB) error {
				panic("snapshot panic")
			})
		}()
		if !panicked || rec.rollbacks != 1 || rec.commits != 0 {
			t.Fatalf("panic rollback failed: panicked=%v rec=%+v", panicked, rec)
		}
	})

	t.Run("falls back to InTx when nested, inside request tx, or on SQLite", func(t *testing.T) {
		if err := ConfigureRLSMode(string(RLSModeEnforce)); err != nil {
			t.Fatalf("configure enforce mode: %v", err)
		}
		rec := &fakePGRecorder{}
		db := openFakePostgresDB(t, rec)

		// Inside request tx -> reuses request tx without opening a second transaction.
		reqCtx, finish, err := BeginRequestTx(context.Background(), db, "tenant-a")
		if err != nil {
			t.Fatalf("BeginRequestTx: %v", err)
		}
		if err := InReadOnlySnapshotTx(reqCtx, db, "tenant-a", func(tx *gorm.DB) error {
			var rows []scopedRow
			return tx.Find(&rows).Error
		}); err != nil {
			t.Fatalf("nested request-tx snapshot: %v", err)
		}
		if rec.begins != 1 {
			t.Fatalf("expected request tx reuse (begins=1), got %d", rec.begins)
		}
		if err := InReadOnlySnapshotTx(reqCtx, db, "tenant-b", func(*gorm.DB) error { return nil }); !errors.Is(err, ErrTenantScopeMismatch) {
			t.Fatalf("cross-tenant request-tx snapshot = %v, want ErrTenantScopeMismatch", err)
		}
		finish(nil)

		// Nested inside InTx -> delegates to InTx without opening a top-level RepeatableRead tx.
		rec.reset()
		if err := InTx(context.Background(), db, "tenant-a", func(tx *gorm.DB) error {
			return InReadOnlySnapshotTx(tx.Statement.Context, tx, "tenant-a", func(inner *gorm.DB) error {
				var rows []scopedRow
				return inner.Find(&rows).Error
			})
		}); err != nil {
			t.Fatalf("nested InTx snapshot: %v", err)
		}
		if rec.begins != 1 || rec.commits != 1 {
			t.Fatalf("nested snapshot should reuse outer tx: %+v", rec)
		}

		// SQLite falls back cleanly to InTx.
		sqliteDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := sqliteDB.AutoMigrate(&scopedRow{}); err != nil {
			t.Fatalf("migrate sqlite: %v", err)
		}
		if err := InReadOnlySnapshotTx(context.Background(), sqliteDB, "tenant-a", func(tx *gorm.DB) error {
			var count int64
			return tx.Model(&scopedRow{}).Count(&count).Error
		}); err != nil {
			t.Fatalf("sqlite snapshot fallback failed: %v", err)
		}
	})
}
