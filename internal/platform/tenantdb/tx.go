package tenantdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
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

	// Anchor write setup after tenant:request_tx and before gorm:begin_transaction
	// so standalone Create/Update/Delete writes open their operation transaction
	// (with HA stale-connection retry + set_config) before GORM's own default
	// transaction runs (SkipDefaultTransaction is false in persistence.Open).
	db.Callback().Create().After("tenant:request_tx").Before("gorm:begin_transaction").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Update().After("tenant:request_tx").Before("gorm:begin_transaction").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Delete().After("tenant:request_tx").Before("gorm:begin_transaction").Register("tenant:op_tx_write", beginWriteOperationTx)
	db.Callback().Create().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Update().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Delete().Before("gorm:commit_or_rollback_transaction").Register("tenant:op_tx_end", endOperationTx)

	// Query and Raw callbacks bracket standalone reads in short transactions;
	// Row callbacks bind app.tenant_id inside caller-opened transactions while
	// leaving cursor lifetime to the caller (InTx or db.Transaction).
	db.Callback().Query().After("tenant:request_tx").Before("gorm:query").Register("tenant:op_tx_begin", beginOperationTx)
	db.Callback().Query().After("gorm:after_query").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Raw().After("tenant:request_tx").Before("gorm:raw").Register("tenant:op_tx_begin", beginOperationTx)
	db.Callback().Raw().After("gorm:raw").Register("tenant:op_tx_end", endOperationTx)
	db.Callback().Row().After("tenant:request_tx").Before("gorm:row").Register("tenant:op_tx_begin", beginRowOperationTx)
}

// InstallOperationTxCallbacks installs operation-level tenant transaction
// callbacks on db. It shares implementation with InstallRequestTxCallbacks.
func InstallOperationTxCallbacks(db *gorm.DB) {
	InstallRequestTxCallbacks(db)
}

type opTxCloser struct {
	committer gorm.TxCommitter
	closed    *atomic.Bool
}

type opTxHandle struct {
	sub     *gorm.DB
	closed  *atomic.Bool
	cleanup runtime.Cleanup
}

func rollbackLeakedOpTx(closer opTxCloser) {
	if closer.committer != nil && closer.closed != nil && closer.closed.CompareAndSwap(false, true) {
		_ = closer.committer.Rollback()
	}
}

func beginWriteOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil {
		return
	}
	cleanupLeakedOperationTx(tx)
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(tx) {
		return
	}
	tenantID, ok := TenantFrom(tx.Statement.Context)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return
	}
	if inTransaction(tx) {
		if boundTenant := TxTenantFrom(tx.Statement.Context); boundTenant != "" && boundTenant != tenantID {
			_ = tx.AddError(fmt.Errorf("%w: active transaction is scoped to %q, cannot switch to %q", ErrTenantScopeMismatch, boundTenant, tenantID))
			return
		}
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
	cleanupLeakedOperationTx(tx)
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(tx) {
		return
	}
	tenantID, ok := TenantFrom(tx.Statement.Context)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return
	}
	if inTransaction(tx) {
		if boundTenant := TxTenantFrom(tx.Statement.Context); boundTenant != "" && boundTenant != tenantID {
			_ = tx.AddError(fmt.Errorf("%w: active transaction is scoped to %q, cannot switch to %q", ErrTenantScopeMismatch, boundTenant, tenantID))
			return
		}
		// Symmetrically with beginWriteOperationTx, ensure raw db.Transaction(...)
		// blocks without InTx/BeginRequestTx still bind app.tenant_id before reads.
		if TxTenantFrom(tx.Statement.Context) != tenantID {
			if err := execTenantContext(tx.Statement.Context, tx.Statement.ConnPool, tenantID); err != nil {
				_ = tx.AddError(err)
			}
		}
		return
	}
	if requestTxFor(tx) != nil {
		return
	}
	startOperationTx(tx, tenantID)
}

func beginRowOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Error != nil || tx.DryRun || tx.Statement == nil {
		return
	}
	cleanupLeakedOperationTx(tx)
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(tx) {
		return
	}
	tenantID, ok := TenantFrom(tx.Statement.Context)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return
	}
	if inTransaction(tx) {
		if boundTenant := TxTenantFrom(tx.Statement.Context); boundTenant != "" && boundTenant != tenantID {
			_ = tx.AddError(fmt.Errorf("%w: active transaction is scoped to %q, cannot switch to %q", ErrTenantScopeMismatch, boundTenant, tenantID))
			return
		}
		if TxTenantFrom(tx.Statement.Context) != tenantID {
			if err := execTenantContext(tx.Statement.Context, tx.Statement.ConnPool, tenantID); err != nil {
				_ = tx.AddError(err)
			}
		}
		return
	}
	if requestTxFor(tx) != nil {
		return
	}
	// Streaming Row()/Rows() cursors outlive the callback so a short operation
	// transaction cannot be committed before Scan/Next completes; log so callers
	// use InTx/db.Transaction in enforce mode.
	slog.Warn("tenant_row_outside_transaction", "tenant_id", tenantID)
}

func maxStaleConnAttempts(db *gorm.DB) int {
	maxStaleConnRetries := 6
	if db != nil {
		if sqlDB, err := db.DB(); err == nil {
			if candidate := sqlDB.Stats().Idle + 2; candidate > maxStaleConnRetries {
				maxStaleConnRetries = min(candidate, 32)
			}
		}
	}
	return maxStaleConnRetries
}

func startOperationTx(tx *gorm.DB, tenantID string) {
	cleanupLeakedOperationTx(tx)
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var sub *gorm.DB
	var lastErr error
	maxRetries := maxStaleConnAttempts(tx)
	for attempt := 0; attempt < maxRetries; attempt++ {
		sub = tx.Begin()
		if sub.Error != nil {
			lastErr = fmt.Errorf("begin tenant operation transaction: %w", sub.Error)
			if isStalePoolConnError(sub.Error) && ctx.Err() == nil {
				continue
			}
			_ = tx.AddError(lastErr)
			return
		}
		if err := execTenantContext(ctx, sub.Statement.ConnPool, tenantID); err != nil {
			_ = sub.Rollback().Error
			lastErr = err
			if isStalePoolConnError(err) && ctx.Err() == nil {
				continue
			}
			_ = tx.AddError(err)
			return
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		_ = tx.AddError(lastErr)
		return
	}
	closed := &atomic.Bool{}
	handle := &opTxHandle{sub: sub, closed: closed}
	if committer, ok := sub.Statement.ConnPool.(gorm.TxCommitter); ok && committer != nil {
		handle.cleanup = runtime.AddCleanup(handle, rollbackLeakedOpTx, opTxCloser{committer: committer, closed: closed})
	}
	tx.Statement.Settings.Store("tenant:op_tx", handle)
	tx.Statement.Settings.Store("tenant:op_tx_pool", tx.Statement.ConnPool)
	tx.Statement.ConnPool = sub.Statement.ConnPool
}

func popOperationTx(tx *gorm.DB) *gorm.DB {
	if tx == nil || tx.Statement == nil {
		return nil
	}
	raw, ok := tx.Statement.Settings.LoadAndDelete("tenant:op_tx")
	if !ok || raw == nil {
		return nil
	}
	if pool, hasPool := tx.Statement.Settings.LoadAndDelete("tenant:op_tx_pool"); hasPool {
		if cp, ok := pool.(gorm.ConnPool); ok && cp != nil {
			tx.Statement.ConnPool = cp
		}
	} else {
		tx.Statement.ConnPool = tx.ConnPool
	}
	switch typed := raw.(type) {
	case *opTxHandle:
		if typed != nil {
			typed.cleanup.Stop()
			if typed.closed.CompareAndSwap(false, true) {
				return typed.sub
			}
		}
	case *gorm.DB:
		return typed
	}
	return nil
}

func cleanupLeakedOperationTx(tx *gorm.DB) {
	if sub := popOperationTx(tx); sub != nil {
		slog.Warn("tenant_operation_tx_leaked_rollback")
		_ = sub.Rollback().Error
	}
}

func endOperationTx(tx *gorm.DB) {
	if tx == nil || tx.Statement == nil {
		return
	}
	sub := popOperationTx(tx)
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

func beginTenantTxWithRetry(ctx context.Context, db *gorm.DB, tenantID, errPrefix string) (*gorm.DB, error) {
	return beginTenantTxWithOptions(ctx, db, tenantID, errPrefix, true, nil)
}

func beginTenantTxWithOptions(ctx context.Context, db *gorm.DB, tenantID, errPrefix string, applyContext bool, opts *sql.TxOptions) (*gorm.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var tx *gorm.DB
	var lastErr error
	maxStaleConnRetries := maxStaleConnAttempts(db)
	for attempt := 0; attempt < maxStaleConnRetries; attempt++ {
		if opts != nil {
			tx = db.WithContext(ctx).Begin(opts)
		} else {
			tx = db.WithContext(ctx).Begin()
		}
		if tx.Error != nil {
			lastErr = fmt.Errorf("%s: %w", errPrefix, tx.Error)
			if isStalePoolConnError(tx.Error) && ctx.Err() == nil {
				continue
			}
			return nil, lastErr
		}
		if applyContext {
			if err := execTenantContext(ctx, tx.Statement.ConnPool, tenantID); err != nil {
				_ = tx.Rollback().Error
				lastErr = err
				if isStalePoolConnError(err) && ctx.Err() == nil {
					continue
				}
				return nil, err
			}
		}
		return tx, nil
	}
	return nil, lastErr
}

// BeginRequestTx opens the tenant transaction that spans one API request. It
// is a no-op outside enforce mode and on non-PostgreSQL databases, which keeps
// shadow traffic and the SQLite test suite unchanged. finish rolls the
// transaction back on error and commits otherwise.
func BeginRequestTx(ctx context.Context, db *gorm.DB, tenantID string) (context.Context, func(error), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	noop := func(error) {}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(db) {
		return ctx, noop, nil
	}
	if err := Require(tenantID); err != nil {
		return ctx, nil, err
	}
	tx, err := beginTenantTxWithRetry(ctx, db, tenantID, "begin tenant request transaction")
	if err != nil {
		return ctx, nil, err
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
	if ctx == nil {
		ctx = context.Background()
	}
	if requestTx := TxFrom(ctx); requestTx != nil {
		if txTenant := TxTenantFrom(ctx); txTenant != "" && strings.TrimSpace(tenantID) != "" && txTenant != tenantID {
			return fmt.Errorf("%w: active request transaction is scoped to %q, cannot switch to %q", ErrTenantScopeMismatch, txTenant, tenantID)
		}
		panicked := true
		defer func() {
			if panicked {
				MarkRollback(ctx)
			}
		}()
		err := fn(requestTx.WithContext(ctx))
		panicked = false
		if err != nil {
			MarkRollback(ctx)
		}
		return err
	}
	if db == nil {
		return fmt.Errorf("tenant transaction: database is not configured")
	}
	if CurrentRLSMode() != RLSModeEnforce || !isPostgres(db) {
		return db.WithContext(ctx).Transaction(fn)
	}
	if err := Require(tenantID); err != nil {
		return err
	}
	if inTransaction(db) {
		boundTenant := TxTenantFrom(ctx)
		if boundTenant != "" && boundTenant != tenantID {
			return fmt.Errorf("%w: active transaction is scoped to %q, cannot switch to %q", ErrTenantScopeMismatch, boundTenant, tenantID)
		}
		if boundTenant != tenantID {
			if err := execTenantContext(ctx, db.Statement.ConnPool, tenantID); err != nil {
				return err
			}
		}
		scopedCtx := WithTxTenant(WithTenant(ctx, tenantID), tenantID)
		return db.WithContext(scopedCtx).Transaction(func(tx *gorm.DB) error {
			return fn(tx.WithContext(scopedCtx))
		})
	}
	tx, err := beginTenantTxWithRetry(ctx, db, tenantID, "begin tenant transaction")
	if err != nil {
		return err
	}
	panicked := true
	defer func() {
		if panicked {
			_ = tx.Rollback().Error
		}
	}()
	if err := fn(tx.WithContext(WithTxTenant(WithTenant(ctx, tenantID), tenantID))); err != nil {
		_ = tx.Rollback().Error
		panicked = false
		return err
	}
	panicked = false
	return tx.Commit().Error
}

// InReadOnlySnapshotTx runs fn inside a repeatable-read read-only transaction
// on PostgreSQL so multi-table reads observe one atomic snapshot with a single
// tenant RLS context binding. When a transaction is already active (either via
// request context or on db) or on non-PostgreSQL databases (such as SQLite),
// it falls back to InTx.
func InReadOnlySnapshotTx(ctx context.Context, db *gorm.DB, tenantID string, fn func(tx *gorm.DB) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if TxFrom(ctx) != nil || db == nil || !isPostgres(db) || inTransaction(db) {
		return InTx(ctx, db, tenantID, fn)
	}
	if err := Require(tenantID); err != nil {
		return err
	}
	applyContext := CurrentRLSMode() != RLSModeOff
	opts := &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}
	tx, err := beginTenantTxWithOptions(ctx, db, tenantID, "begin tenant read-only snapshot transaction", applyContext, opts)
	if err != nil {
		return err
	}
	txCtx := WithTenant(ctx, tenantID)
	if applyContext {
		txCtx = WithTxTenant(txCtx, tenantID)
	}
	panicked := true
	defer func() {
		if panicked {
			_ = tx.Rollback().Error
		}
	}()
	if err := fn(tx.WithContext(txCtx)); err != nil {
		_ = tx.Rollback().Error
		panicked = false
		return err
	}
	panicked = false
	return tx.Commit().Error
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
