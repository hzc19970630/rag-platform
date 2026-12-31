// Package pipeline owns the queue runtime shared by ingestion and projection:
// inbox claim, execution lease, and the transactional stage/inbox/outbox
// updates. Each domain supplies a Stage that knows its rows and state machine.
package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/inboxlease"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrLeaseRetained tells the queue handler that a failed attempt deliberately
// kept its inbox lease until the retry backoff expires. The task must be
// retried later instead of being acknowledged as a duplicate.
var ErrLeaseRetained = errors.New("inbox lease retained until retry backoff")

// ErrLeaseLost reports that the worker's inbox lease expired or was claimed by
// another worker before this attempt could commit its outcome.
var ErrLeaseLost = errors.New("inbox lease lost")

const (
	InboxProcessing = inboxlease.StatusProcessing
	InboxSucceeded  = inboxlease.StatusSucceeded
	InboxFailed     = status.Failed
)

// Stage is the domain half of one queue stage. Every method runs inside the
// transaction Runtime opens, so the stage rows, the inbox outcome and the next
// outbox event commit or roll back together.
type Stage interface {
	// Start records that the stage is running and validates the transition.
	Start(tx *gorm.DB, now time.Time) error
	// Succeed records the stage outcome. A non-nil event is the next stage's
	// outbox event; nil ends the chain.
	Succeed(tx *gorm.DB, now time.Time) (*models.OutboxEvent, error)
	// Fail records a failed stage attempt.
	Fail(tx *gorm.DB, code, message string, now time.Time) error
}

// MultiStage is implemented by a stage that fans out into several durable
// events instead of one next-stage event. Complete prefers it and commits every
// returned event in the same transaction as the stage and inbox outcome.
type MultiStage interface {
	SucceedMany(tx *gorm.DB, now time.Time) ([]models.OutboxEvent, error)
}

type Runtime struct {
	db    *gorm.DB
	owner *inboxlease.Owner
	ttl   time.Duration
}

func NewRuntime(db *gorm.DB, owner *inboxlease.Owner, ttl time.Duration) *Runtime {
	if owner == nil {
		owner = &inboxlease.Owner{}
	}
	return &Runtime{db: db, owner: owner, ttl: ttl}
}

func (r *Runtime) lease() inboxlease.Lease {
	return inboxlease.New(r.owner.Get(), r.ttl)
}

// Claim elects exactly one owner for the inbox row, or reports false when
// another worker holds a live lease. A failed attempt that retained its lease
// is reported as ErrLeaseRetained so the queue retries later instead of
// acknowledging the delivery as a duplicate.
func (r *Runtime) inTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		return tenantdb.InTx(ctx, r.db, tenantID, fn)
	}
	return r.db.WithContext(ctx).Transaction(fn)
}

func (r *Runtime) Claim(ctx context.Context, key, taskType string, stageRunID uint64) (bool, error) {
	claimed, err := inboxlease.Claim(ctx, r.db, key, taskType, stageRunID, r.lease())
	if err != nil || claimed {
		return claimed, err
	}
	var row models.TaskInbox
	queryErr := func() error {
		if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
			return tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
				return tenantdb.MustScoped(tx, tenantID).Where("idempotency_key = ?", key).First(&row).Error
			})
		}
		return r.db.WithContext(ctx).Where("idempotency_key = ?", key).First(&row).Error
	}()
	if queryErr != nil {
		if errors.Is(queryErr, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, queryErr
	}
	if row.Status == InboxFailed && row.LeaseUntil != nil && row.LeaseUntil.After(time.Now()) {
		return false, ErrLeaseRetained
	}
	return false, nil
}

// Heartbeat renews the lease while the stage runs. The returned context is
// canceled when the lease is lost. release drops this owner's lease; retain
// stops the heartbeat but keeps the lease until its TTL, which is how a
// retryable failure honours the queue's retry backoff. lost reports whether
// another worker may already own the row.
func (r *Runtime) Heartbeat(ctx context.Context, key string) (context.Context, func(), func(), func() bool) {
	lease := r.lease()
	leaseCtx, cancel := context.WithCancel(ctx)
	var lost atomic.Bool
	stop := inboxlease.Keep(leaseCtx, r.db, key, lease, func() {
		lost.Store(true)
		cancel()
	})
	retain := func() {
		stop()
		cancel()
	}
	release := func() {
		retain()
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer releaseCancel()
		if err := inboxlease.Release(releaseCtx, r.db, key, lease.Owner); err != nil {
			slog.Warn("inbox_lease_release_failed", "idempotency_key", key, "error", err)
		}
	}
	return leaseCtx, release, retain, lost.Load
}

// RetainFailedInbox marks a retryable failure while keeping the current lease
// intact. The next claim cannot start before the lease expires, so a fast retry
// cannot bypass the queue's exponential backoff.
func RetainFailedInbox(ctx context.Context, db *gorm.DB, key, message string) error {
	return retainFailedInbox(ctx, db, key, "", message)
}

// RetainFailedInbox marks a retryable failure while fencing the update to this
// runtime's lease owner so a stalled worker cannot overwrite another worker's
// active lease.
func (r *Runtime) RetainFailedInbox(ctx context.Context, key, message string) error {
	return retainFailedInbox(ctx, r.db, key, r.owner.Peek(), message)
}

func retainFailedInbox(ctx context.Context, db *gorm.DB, key, owner, message string) error {
	now := time.Now()
	run := func(tx *gorm.DB) error {
		query := tx.Model(&models.TaskInbox{}).
			Where("idempotency_key = ? AND status = ?", key, InboxProcessing)
		if owner != "" {
			query = query.Where("lease_owner = ?", owner)
		}
		return query.Updates(map[string]any{
			"status": InboxFailed, "last_error": message, "updated_at": now,
		}).Error
	}
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		return tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
			return run(tenantdb.MustScoped(tx, tenantID))
		})
	}
	return run(db.WithContext(ctx))
}

// VerifyLeaseTx verifies inside an existing transaction that this runtime still
// owns the active PROCESSING inbox lease for key, locking the task_inbox row
// FOR UPDATE on PostgreSQL so a concurrent takeover cannot commit while the
// transaction is open. When the runtime has not claimed a lease (owner == ""),
// it is a no-op so direct unit tests continue to pass.
func (r *Runtime) VerifyLeaseTx(tx *gorm.DB, ctx context.Context, key string) error {
	if r == nil || tx == nil {
		return nil
	}
	return r.verifyLeaseTx(tx, ctx, key, r.owner.Peek())
}

// CheckLease verifies outside a write transaction (e.g. before issuing an
// external index or object-store mutation) that this runtime still owns the
// active PROCESSING inbox lease for key. When owner == "", it is a no-op.
func (r *Runtime) CheckLease(ctx context.Context, key string) error {
	if r == nil || r.db == nil {
		return nil
	}
	owner := r.owner.Peek()
	if owner == "" || key == "" {
		return nil
	}
	return r.inTx(ctx, func(tx *gorm.DB) error {
		query := tx.Model(&models.TaskInbox{})
		if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
			query = tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{})
		}
		var row models.TaskInbox
		if err := query.Select("idempotency_key").
			Where("idempotency_key = ? AND status = ? AND lease_owner = ? AND (lease_until IS NULL OR lease_until > ?)", key, InboxProcessing, owner, time.Now()).
			Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLeaseLost
			}
			return err
		}
		return nil
	})
}

func (r *Runtime) verifyLeaseTx(tx *gorm.DB, ctx context.Context, key, owner string) error {
	if owner == "" || key == "" {
		return nil
	}
	query := tx.Model(&models.TaskInbox{})
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		query = tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{})
	}
	query = query.Where("idempotency_key = ? AND status = ? AND lease_owner = ? AND (lease_until IS NULL OR lease_until > ?)", key, InboxProcessing, owner, time.Now())
	if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var row models.TaskInbox
	if err := query.Select("idempotency_key").Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrLeaseLost
		}
		return err
	}
	return nil
}

func (r *Runtime) Start(ctx context.Context, stage Stage) error {
	now := time.Now()
	return r.inTx(ctx, func(tx *gorm.DB) error {
		return stage.Start(tx, now)
	})
}

// StartFenced transitions the stage to processing while verifying inside the
// same transaction that this runtime still owns the inbox lease for key.
func (r *Runtime) StartFenced(ctx context.Context, key string, stage Stage) error {
	now := time.Now()
	owner := r.owner.Peek()
	return r.inTx(ctx, func(tx *gorm.DB) error {
		if err := r.verifyLeaseTx(tx, ctx, key, owner); err != nil {
			return err
		}
		return stage.Start(tx, now)
	})
}

// Complete commits the stage outcome, the inbox SUCCEEDED row and, when the
// domain returns one, the next stage's event in a single transaction. When this
// runtime claimed the lease, the inbox update is fenced by lease_owner so a
// split-brain worker whose lease expired rolls back cleanly with ErrLeaseLost.
func (r *Runtime) Complete(ctx context.Context, key string, stage Stage) error {
	now := time.Now()
	owner := r.owner.Peek()
	return r.inTx(ctx, func(tx *gorm.DB) error {
		if err := r.verifyLeaseTx(tx, ctx, key, owner); err != nil {
			return err
		}
		var events []models.OutboxEvent
		if multi, ok := stage.(MultiStage); ok {
			next, err := multi.SucceedMany(tx, now)
			if err != nil {
				return err
			}
			events = next
		} else {
			next, err := stage.Succeed(tx, now)
			if err != nil {
				return err
			}
			if next != nil {
				events = []models.OutboxEvent{*next}
			}
		}
		var inboxQuery *gorm.DB
		if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
			inboxQuery = tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{}).Where("idempotency_key = ?", key)
		} else {
			inboxQuery = tx.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key)
		}
		if owner != "" {
			inboxQuery = inboxQuery.Where("lease_owner = ?", owner)
		}
		res := inboxQuery.Updates(map[string]any{
			"status": InboxSucceeded, "processed_at": &now, "lease_owner": "", "lease_until": nil, "updated_at": now,
		})
		if res.Error != nil {
			return res.Error
		}
		if owner != "" && res.RowsAffected == 0 {
			return ErrLeaseLost
		}
		for index := range events {
			if err := ReopenEvent(tx, events[index]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Runtime) Fail(ctx context.Context, stage Stage, code, message string) error {
	now := time.Now()
	return r.inTx(ctx, func(tx *gorm.DB) error {
		return stage.Fail(tx, code, message, now)
	})
}

// FailAndFinish atomically records a stage failure and settles or retains the
// task_inbox row in a single transaction fenced by lease_owner. If another
// worker took ownership of the lease, the transaction rolls back with
// ErrLeaseLost so the stale attempt cannot clobber the active worker's rows.
func (r *Runtime) FailAndFinish(ctx context.Context, key string, stage Stage, code, message string, processErr error, retain bool) error {
	now := time.Now()
	owner := r.owner.Peek()
	return r.inTx(ctx, func(tx *gorm.DB) error {
		if err := r.verifyLeaseTx(tx, ctx, key, owner); err != nil {
			return err
		}
		if err := stage.Fail(tx, code, message, now); err != nil {
			return err
		}
		var inboxQuery *gorm.DB
		if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
			inboxQuery = tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{})
		} else {
			inboxQuery = tx.Model(&models.TaskInbox{})
		}
		var values map[string]any
		if retain {
			inboxQuery = inboxQuery.Where("idempotency_key = ? AND status = ?", key, InboxProcessing)
			errMsg := message
			if processErr != nil {
				errMsg = processErr.Error()
			}
			values = map[string]any{
				"status": InboxFailed, "last_error": errMsg, "updated_at": now,
			}
		} else {
			inboxQuery = inboxQuery.Where("idempotency_key = ?", key)
			values = inboxFinishValues(InboxFailed, processErr, now)
		}
		if owner != "" {
			inboxQuery = inboxQuery.Where("lease_owner = ?", owner)
		}
		res := inboxQuery.Updates(values)
		if res.Error != nil {
			return res.Error
		}
		if owner != "" && res.RowsAffected == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (r *Runtime) FinishInbox(ctx context.Context, key, status string, processErr error) error {
	run := func(tx *gorm.DB) error {
		query := tx.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key)
		if owner := r.owner.Peek(); owner != "" {
			query = query.Where("lease_owner = ?", owner)
		}
		return query.Updates(inboxFinishValues(status, processErr, time.Now())).Error
	}
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		return tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
			return run(tenantdb.MustScoped(tx, tenantID))
		})
	}
	return run(r.db.WithContext(ctx))
}

// SettleInbox marks a row finished from a recovery path that repaired work
// without running the stage handler. It shares the terminal field set with
// FinishInbox so recovery and the worker cannot drift.
func SettleInbox(tx *gorm.DB, key, status string, now time.Time) error {
	return tx.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key).
		Updates(inboxFinishValues(status, nil, now)).Error
}

// RequeueInbox makes a finished inbox row claimable again. A retry is not a
// success: the row stays FAILED, but cleared processed_at and lease fields let
// the next attempt claim it.
func RequeueInbox(tx *gorm.DB, key string, now time.Time) error {
	return tx.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key).Updates(map[string]any{
		"status": InboxFailed, "processed_at": nil, "last_error": "",
		"lease_owner": "", "lease_until": nil, "updated_at": now,
	}).Error
}

func inboxFinishValues(status string, processErr error, now time.Time) map[string]any {
	values := map[string]any{"status": status, "lease_owner": "", "lease_until": nil, "updated_at": now}
	if status == InboxSucceeded || status == InboxFailed {
		values["processed_at"] = now
	}
	if status == InboxSucceeded {
		values["last_error"] = ""
	}
	if processErr != nil {
		values["last_error"] = processErr.Error()
	}
	return values
}
