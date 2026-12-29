package tenantdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"

	"gorm.io/gorm"
)

// txContextKey carries the request transaction. Every query built from a
// non-transaction handle while this value is present is redirected onto it, so
// existing service code keeps its shape while sharing one tenant-scoped
// connection and transaction.
type txContextKey struct{}

// requestTxState holds the request transaction plus the poisoned flag. A
// service-level transaction that fails inside the request must roll the whole
// request back: the request transaction has no savepoints of its own.
type requestTxState struct {
	db       *gorm.DB
	rollback atomic.Bool
	done     atomic.Bool
}

// WithTx attaches a request transaction to the context.
func WithTx(ctx context.Context, tx *gorm.DB) context.Context {
	if tx == nil {
		return ctx
	}
	return context.WithValue(ctx, txContextKey{}, &requestTxState{db: tx})
}

func txStateFrom(ctx context.Context) *requestTxState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(txContextKey{}).(*requestTxState)
	return state
}

// TxFrom returns the request transaction, if any.
func TxFrom(ctx context.Context) *gorm.DB {
	state := txStateFrom(ctx)
	if state == nil || state.done.Load() {
		return nil
	}
	return state.db
}

// RequestTxActive reports whether a request transaction is attached. It pins
// one driver connection for the whole request, and that connection cannot run
// two statements at once, so callers that would fan out queries must run them
// sequentially while it is active.
func RequestTxActive(ctx context.Context) bool {
	return TxFrom(ctx) != nil
}

// CommitRequestTx commits the request transaction before the handler returns.
// Long-lived streaming handlers that persist a hand-off row and then wait on
// another process must call it: the worker cannot see uncommitted writes, and
// holding the transaction open for the whole stream deadlocks the hand-off.
// A no-op outside enforce mode, and idempotent.
func CommitRequestTx(ctx context.Context) error {
	state := txStateFrom(ctx)
	if state == nil {
		return nil
	}
	if !state.done.CompareAndSwap(false, true) {
		return nil
	}
	if err := state.db.Commit().Error; err != nil {
		return fmt.Errorf("commit tenant request transaction: %w", err)
	}
	return nil
}

// MarkRollback poisons the request transaction. It is used when a nested
// service transaction fails: the statement-level callback cannot roll one group
// back on its own, so the request middleware rolls everything back instead.
func MarkRollback(ctx context.Context) {
	if state := txStateFrom(ctx); state != nil {
		state.rollback.Store(true)
	}
}

// FromContext returns the request transaction when one is attached; otherwise
// it returns db bound to ctx. Raw-SQL call sites use it the same way the GORM
// callback redirect covers chained queries.
func FromContext(ctx context.Context, db *gorm.DB) *gorm.DB {
	if tx := TxFrom(ctx); tx != nil {
		return tx.WithContext(ctx)
	}
	return db.WithContext(ctx)
}

func inTransaction(db *gorm.DB) bool {
	if db == nil || db.Statement == nil {
		return false
	}
	_, ok := db.Statement.ConnPool.(gorm.TxCommitter)
	return ok
}

// requestTxFor reports the transaction a statement should join. A handle that
// already runs inside a transaction keeps it: service-level transactions must
// remain atomic even though the request context carries a wider one.
func requestTxFor(db *gorm.DB) *gorm.DB {
	if inTransaction(db) || db.Statement == nil {
		return nil
	}
	return TxFrom(db.Statement.Context)
}

// InstallRequestTxCallbacks installs both request-transaction redirection (for
// callers that explicitly open BeginRequestTx) and operation-level tenant
// transaction enforcement (when no request transaction is active in enforce
// mode on PostgreSQL, preventing slow HTTP requests from pinning pooled DB
// connections while allowing concurrent recall channels).
func InstallRequestTxCallbacks(db *gorm.DB) {
	if db == nil {
		return
	}
	redirect := func(tx *gorm.DB) {
		requestTx := requestTxFor(tx)
		if requestTx == nil || requestTx.Statement == nil {
			return
		}
		tx.Statement.ConnPool = requestTx.Statement.ConnPool
	}
	db.Callback().Create().Before("gorm:begin_transaction").Register("tenant:request_tx", redirect)
	db.Callback().Update().Before("gorm:begin_transaction").Register("tenant:request_tx", redirect)
	db.Callback().Delete().Before("gorm:begin_transaction").Register("tenant:request_tx", redirect)
	db.Callback().Query().Before("gorm:query").Register("tenant:request_tx", redirect)
	db.Callback().Row().Before("gorm:row").Register("tenant:request_tx", redirect)
	db.Callback().Raw().Before("gorm:raw").Register("tenant:request_tx", redirect)

	// GORM's After() appends after already-sorted callbacks (past commit), so
	// anchor write setup with Before(gorm:before_*) after gorm:begin_transaction.
	db.Callback().Create().Before("gorm:before_create").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Update().Before("gorm:before_update").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Delete().Before("gorm:before_delete").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Create().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Update().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Delete().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)

	// Query and Raw callbacks bracket standalone reads in short transactions;
	// streaming Row/Rows cursors use explicit InTx so the transaction remains
	// open until scanning completes.
	db.Callback().Query().Before("gorm:query").Register("tenant:op_tx_begin", beginOperationTx)
	db.Callback().Query().After("gorm:after_query").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Raw().Before("gorm:raw").Register("tenant:op_tx_begin", beginOperationTx)
	db.Callback().Raw().After("gorm:raw").Register("tenant:op_tx_end", endOperationTx)
}

// InstallOperationTxCallbacks installs operation-level tenant transaction
// callbacks on db. It shares implementation with InstallRequestTxCallbacks.
func InstallOperationTxCallbacks(db *gorm.DB) {
	InstallRequestTxCallbacks(db)
}

func beginWriteOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil {
		return
	}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(tx) {
		return
	}
	tenantID, ok := TenantFrom(tx.Statement.Context)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return
	}
	if inTransaction(tx) {
		// If GORM's own BeginTransaction started a transaction or a caller opened
		// db.Transaction directly without InTx/BeginRequestTx, ensure app.tenant_id
		// is bound on the active connection before SQL runs.
		if _, gormStarted := tx.InstanceGet("gorm:started_transaction"); gormStarted || TxTenantFrom(tx.Statement.Context) != tenantID {
			if err := execTenantContext(tx.Statement.Context, tx.Statement.ConnPool, tenantID); err != nil {
				_ = tx.AddError(err)
			}
		}
		return
	}
	startOperationTx(tx, tenantID)
}

func beginOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil {
		return
	}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(tx) {
		return
	}
	if inTransaction(tx) || requestTxFor(tx) != nil {
		return
	}
	tenantID, ok := TenantFrom(tx.Statement.Context)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return
	}
	startOperationTx(tx, tenantID)
}

func startOperationTx(tx *gorm.DB, tenantID string) {
	sub := tx.Begin()
	if sub.Error != nil {
		_ = tx.AddError(fmt.Errorf("begin tenant operation transaction: %w", sub.Error))
		return
	}
	if err := execTenantContext(tx.Statement.Context, sub.Statement.ConnPool, tenantID); err != nil {
		_ = sub.Rollback().Error
		_ = tx.AddError(err)
		return
	}
	tx.InstanceSet("tenant:op_tx", sub)
	tx.InstanceSet("tenant:op_tx_pool", tx.Statement.ConnPool)
	tx.Statement.ConnPool = sub.Statement.ConnPool
}

func endOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Statement == nil {
		return
	}
	raw, ok := tx.InstanceGet("tenant:op_tx")
	if !ok {
		return
	}
	tx.InstanceSet("tenant:op_tx", nil)
	if pool, hasPool := tx.InstanceGet("tenant:op_tx_pool"); hasPool {
		if cp, ok := pool.(gorm.ConnPool); ok && cp != nil {
			tx.Statement.ConnPool = cp
		}
	} else {
		tx.Statement.ConnPool = tx.ConnPool
	}
	sub, _ := raw.(*gorm.DB)
	if sub == nil {
		return
	}
	if tx.Error != nil && !errors.Is(tx.Error, gorm.ErrRecordNotFound) {
		_ = sub.Rollback().Error
		return
	}
	if err := sub.Commit().Error; err != nil {
		_ = tx.AddError(fmt.Errorf("commit tenant operation transaction: %w", err))
	}
}

// BeginRequestTx opens the tenant transaction that spans one API request. It
// is a no-op outside enforce mode and on non-PostgreSQL databases, which keeps
// shadow traffic and the SQLite test suite unchanged. finish rolls the
// transaction back on error and commits otherwise.
func BeginRequestTx(ctx context.Context, db *gorm.DB, tenantID string) (context.Context, func(error), error) {
	noop := func(error) {}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(db) {
		return ctx, noop, nil
	}
	if err := Require(tenantID); err != nil {
		return ctx, nil, err
	}
	var tx *gorm.DB
	var lastErr error
	maxStaleConnRetries := 6
	if sqlDB, err := db.DB(); err == nil {
		if candidate := sqlDB.Stats().Idle + 2; candidate > maxStaleConnRetries {
			maxStaleConnRetries = min(candidate, 32)
		}
	}
	for attempt := 0; attempt < maxStaleConnRetries; attempt++ {
		tx = db.WithContext(ctx).Begin()
		if tx.Error != nil {
			lastErr = fmt.Errorf("begin tenant request transaction: %w", tx.Error)
			if isStalePoolConnError(tx.Error) && ctx.Err() == nil {
				continue
			}
			return ctx, nil, lastErr
		}
		if err := setTenantContext(tx, tenantID); err != nil {
			_ = tx.Rollback().Error
			lastErr = err
			if isStalePoolConnError(err) && ctx.Err() == nil {
				continue
			}
			return ctx, nil, err
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		return ctx, nil, lastErr
	}
	ctx = WithTxTenant(WithTx(ctx, tx), tenantID)
	state := txStateFrom(ctx)
	finish := func(cause error) {
		if !state.done.CompareAndSwap(false, true) {
			return
		}
		if cause != nil || state.rollback.Load() {
			if err := tx.Rollback().Error; err != nil {
				slog.Error("tenant_request_rollback_failed", "error", err)
			}
			return
		}
		if err := tx.Commit().Error; err != nil {
			// The response is already written at this point; losing the commit is
			// loud on purpose rather than silently swallowing tenant writes.
			slog.Error("tenant_request_commit_failed", "tenant_id", tenantID, "error", err)
		}
	}
	return ctx, finish, nil
}

// InTx is the service-level transaction entry point. Inside a request it joins
// the request transaction: strict policies only see app.tenant_id on that
// connection, and a second connection would fail closed. Outside enforce mode
// it keeps the original transaction semantics so SQLite tests and shadow
// deployments are unchanged.
func InTx(ctx context.Context, db *gorm.DB, tenantID string, fn func(tx *gorm.DB) error) error {
	if requestTx := TxFrom(ctx); requestTx != nil {
		err := fn(requestTx.WithContext(ctx))
		if err != nil {
			MarkRollback(ctx)
		}
		return err
	}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(db) {
		return db.WithContext(ctx).Transaction(fn)
	}
	if err := Require(tenantID); err != nil {
		return err
	}
	alreadyScoped := inTransaction(db) && TxTenantFrom(ctx) == tenantID
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if !alreadyScoped {
			if err := setTenantContext(tx, tenantID); err != nil {
				return err
			}
		}
		return fn(tx.WithContext(WithTxTenant(WithTenant(ctx, tenantID), tenantID)))
	})
}

func setTenantContext(tx *gorm.DB, tenantID string) error {
	if err := tx.Exec("SELECT set_config('app.tenant_id', ?, true)", tenantID).Error; err != nil {
		return fmt.Errorf("set tenant rls context: %w", err)
	}
	return nil
}

func execTenantContext(ctx context.Context, pool gorm.ConnPool, tenantID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := pool.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set tenant rls context: %w", err)
	}
	return nil
}

// isStalePoolConnError identifies dead/terminated or read-only standby sockets
// popped from the pool during primary failover so BeginRequestTx can sweep them
// cleanly before any query or mutation executes.
func isStalePoolConnError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"terminating connection due to administrator command",
		"read-only sql transaction",
		"in a read-only transaction",
		"connection reset by peer",
		"broken pipe",
		"unexpected eof",
		"conn closed",
		"closed network connection",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
