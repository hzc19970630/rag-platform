// Package outbox drains the transactional outbox with one implementation of
// claim, publish, backoff and malformed-payload handling. Each domain supplies
// its event filter and decoder, so retry semantics cannot drift per queue.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Options struct {
	DB          *gorm.DB
	MaxAttempts int
	// BatchSize is how many events one tick claims. Claiming a batch instead of
	// one row is what lets worker replicas share the outbox without a 500ms
	// per-event ceiling.
	BatchSize int
	// Lease marks claimed rows invisible to other publishers while this process
	// publishes them. A crashed publisher retries after the lease expires.
	Lease time.Duration
	// Label prefixes wrapped errors, e.g. "publish connector sync event".
	Label string
	// Filter is a WHERE fragment selecting this publisher's events. It runs in
	// the same claim as the published/attempt/backoff predicates.
	Filter     string
	FilterArgs []any
	// Decode parses the payload. A decode failure parks the event at the attempt
	// limit because no retry can succeed.
	Decode func([]byte) (any, error)
	// Publish delivers the decoded task. It runs after the claim transaction
	// commits, so a slow Redis call never holds a database row lock.
	Publish  func(context.Context, models.OutboxEvent, any) error
	Interval time.Duration
	// Metrics records outbox lifecycle counters (such as parked events) on the
	// process metrics registry. When nil, metrics are omitted.
	Metrics metrics.Recorder
}

type Publisher struct {
	options Options
	// Run is the only caller, so the error log can be throttled without a lock.
	lastLogAt time.Time
	lastError string
}

func New(options Options) *Publisher {
	if options.MaxAttempts <= 0 {
		options.MaxAttempts = 10
	}
	if options.Interval <= 0 {
		options.Interval = 500 * time.Millisecond
	}
	if options.BatchSize <= 0 {
		options.BatchSize = 64
	}
	if options.Lease <= 0 {
		options.Lease = 60 * time.Second
	}
	if options.Filter == "" {
		options.Filter = "1=1"
	}
	return &Publisher{options: options}
}

// WithMetrics attaches a process metrics recorder to this publisher and
// returns it for fluent wiring in command entrypoints.
func (p *Publisher) WithMetrics(recorder metrics.Recorder) *Publisher {
	if p != nil {
		p.options.Metrics = recorder
	}
	return p
}

func (p *Publisher) recordParked(reason string) {
	if p != nil && p.options.Metrics != nil {
		p.options.Metrics.Inc("outbox_events_parked_total", metrics.Labels("reason", reason))
	}
}

// Run drains eligible batches on each tick until the context is cancelled.
// Whenever a batch claims a full BatchSize of events without error, it loops
// immediately without waiting for the next Interval tick so throughput is not
// capped at BatchSize/Interval during bursts (including batches of malformed
// parked rows).
func (p *Publisher) Run(ctx context.Context) {
	ticker := time.NewTicker(p.options.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for ctx.Err() == nil {
				outcome, err := p.publishBatchOutcome(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					now := time.Now()
					errKey := outcome.errorKey
					if errKey == "" {
						errKey = err.Error()
					}
					if errKey != p.lastError || now.Sub(p.lastLogAt) >= time.Minute {
						slog.Warn("outbox_publish_failed",
							"label", p.options.Label,
							"claimed", outcome.claimed,
							"published", outcome.published,
							"failed", outcome.failed,
							"parked", outcome.parked,
							"error", err,
						)
						p.lastLogAt = now
						p.lastError = errKey
					}
					break
				}
				p.lastError = ""
				if outcome.claimed < p.options.BatchSize {
					break
				}
			}
		}
	}
}

// PurgePublished deletes up to limit already-published outbox_events whose
// published_at is older than olderThan so the outbox table does not grow
// without bound.
func (p *Publisher) PurgePublished(ctx context.Context, olderThan time.Duration, limit int) (int64, error) {
	if p == nil || p.options.DB == nil || olderThan < 0 {
		return 0, nil
	}
	if limit <= 0 {
		limit = 1000
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	args := append([]any{}, p.options.FilterArgs...)
	args = append(args, cutoff)
	var ids []uint64
	if err := tenantdb.Unscoped(p.options.DB.WithContext(ctx), "outbox retention: select published events across tenants").
		Model(&models.OutboxEvent{}).
		Where("("+p.options.Filter+") AND published_at IS NOT NULL AND published_at < ?", args...).
		Order("published_at ASC, id ASC").
		Limit(limit).
		Pluck("id", &ids).Error; err != nil {
		return 0, fmt.Errorf("%s: select published events to purge: %w", p.options.Label, err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res := tenantdb.Unscoped(p.options.DB.WithContext(ctx), "outbox retention: purge published events across tenants").
		Where("id IN ? AND published_at IS NOT NULL", ids).
		Delete(&models.OutboxEvent{})
	if res.Error != nil {
		return 0, fmt.Errorf("%s: purge published events: %w", p.options.Label, res.Error)
	}
	return res.RowsAffected, nil
}

// PublishPending drains everything currently eligible and returns the first
// batch error. It is used by recovery and tests.
func (p *Publisher) PublishPending(ctx context.Context) error {
	for {
		outcome, err := p.publishBatchOutcome(ctx)
		if err != nil {
			return err
		}
		if outcome.claimed < p.options.BatchSize {
			return nil
		}
	}
}

// claimBatch selects and leases a batch inside one transaction. Claiming does
// not increment attempts; a failed publish does. The lease keeps another
// publisher from taking the same rows while this one talks to Redis.
func (p *Publisher) claimBatch(ctx context.Context) ([]models.OutboxEvent, error) {
	var events []models.OutboxEvent
	now := time.Now()
	// The outbox is a deployment-wide fan-out: one publisher drains every
	// tenant's events by design.
	base := tenantdb.Unscoped(p.options.DB.WithContext(ctx), "outbox publisher: drain events across tenants")
	err := base.Transaction(func(tx *gorm.DB) error {
		args := append([]any{}, p.options.FilterArgs...)
		args = append(args, p.options.MaxAttempts, now)
		query := tx.Where("("+p.options.Filter+") AND published_at IS NULL AND attempts < ? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)", args...)
		if tx.Dialector.Name() != "sqlite" {
			query = query.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}
		if err := query.Order("id").Limit(p.options.BatchSize).Find(&events).Error; err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		ids := make([]uint64, 0, len(events))
		for _, event := range events {
			ids = append(ids, event.ID)
		}
		return tx.Model(&models.OutboxEvent{}).Where("id IN ?", ids).Update("next_attempt_at", now.Add(p.options.Lease)).Error
	})
	if err != nil {
		return nil, fmt.Errorf("%s: claim batch: %w", p.options.Label, err)
	}
	return events, nil
}

type batchOutcome struct {
	claimed   int
	published int
	failed    int
	parked    int
	errorKey  string
}

// publishBatch claims a batch, publishes outside the transaction, then records
// the outcome. At-least-once delivery is safe: ingestion/sync/projection tasks
// carry an idempotency key that Asynq and task_inbox already deduplicate.
func (p *Publisher) publishBatch(ctx context.Context) (int, error) {
	outcome, err := p.publishBatchOutcome(ctx)
	return outcome.published, err
}

func (p *Publisher) publishBatchOutcome(ctx context.Context) (batchOutcome, error) {
	events, err := p.claimBatch(ctx)
	if err != nil {
		return batchOutcome{errorKey: err.Error()}, err
	}
	if len(events) == 0 {
		return batchOutcome{}, nil
	}

	outcome := batchOutcome{claimed: len(events)}
	publishedIDs := make([]uint64, 0, len(events))
	flushPublished := func() error {
		if len(publishedIDs) == 0 {
			return nil
		}
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		publishedAt := time.Now()
		markDB := tenantdb.Unscoped(p.options.DB.WithContext(markCtx), "outbox publisher: drain events across tenants")
		if err := markDB.Model(&models.OutboxEvent{}).
			Where("id IN ? AND published_at IS NULL", publishedIDs).
			Updates(map[string]any{
				"published_at": &publishedAt, "attempts": gorm.Expr("attempts + 1"), "last_error": "", "next_attempt_at": nil,
			}).Error; err != nil {
			return fmt.Errorf("%s: mark published: %w", p.options.Label, err)
		}
		return nil
	}

	var publishErrs []error
	for _, event := range events {
		if ctx.Err() != nil {
			errs := []error{ctx.Err()}
			if flushErr := flushPublished(); flushErr != nil {
				errs = append(errs, flushErr)
			} else {
				outcome.published = len(publishedIDs)
			}
			if len(publishErrs) > 0 {
				errs = append(errs, publishErrs...)
			}
			if outcome.errorKey == "" {
				outcome.errorKey = ctx.Err().Error()
			}
			return outcome, errors.Join(errs...)
		}
		task, decodeErr := p.options.Decode([]byte(event.Payload))
		if decodeErr != nil {
			markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			markDB := tenantdb.Unscoped(p.options.DB.WithContext(markCtx), "outbox publisher: drain events across tenants")
			markErr := markDB.Model(&models.OutboxEvent{}).
				Where("id = ? AND published_at IS NULL", event.ID).
				Updates(map[string]any{
					"attempts": p.options.MaxAttempts, "last_error": "malformed payload: " + decodeErr.Error(),
				}).Error
			cancel()
			if markErr != nil {
				errs := []error{fmt.Errorf("%s: park malformed event %d: %w", p.options.Label, event.ID, markErr)}
				if flushErr := flushPublished(); flushErr != nil {
					errs = append(errs, flushErr)
				} else {
					outcome.published = len(publishedIDs)
				}
				if len(publishErrs) > 0 {
					errs = append(errs, publishErrs...)
				}
				if outcome.errorKey == "" {
					outcome.errorKey = "park_malformed:" + markErr.Error()
				}
				return outcome, errors.Join(errs...)
			}
			p.recordParked("malformed")
			outcome.parked++
			continue
		}
		if publishErr := p.options.Publish(ctx, event, task); publishErr != nil {
			outcome.failed++
			if outcome.errorKey == "" {
				outcome.errorKey = publishErr.Error()
			}
			publishErrs = append(publishErrs, fmt.Errorf("event %d: %w", event.ID, publishErr))
			attempts := event.Attempts + 1
			backoff := retryBackoff(attempts)
			next := time.Now().Add(backoff)
			markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			markDB := tenantdb.Unscoped(p.options.DB.WithContext(markCtx), "outbox publisher: drain events across tenants")
			markErr := markDB.Model(&models.OutboxEvent{}).
				Where("id = ? AND published_at IS NULL", event.ID).
				Updates(map[string]any{
					"attempts": gorm.Expr("attempts + 1"), "next_attempt_at": &next, "last_error": publishErr.Error(),
				}).Error
			cancel()
			if markErr != nil {
				errs := []error{fmt.Errorf("%s: record failure for event %d: %w", p.options.Label, event.ID, markErr)}
				if flushErr := flushPublished(); flushErr != nil {
					errs = append(errs, flushErr)
				} else {
					outcome.published = len(publishedIDs)
				}
				errs = append(errs, publishErrs...)
				return outcome, errors.Join(errs...)
			}
			if attempts >= p.options.MaxAttempts {
				p.recordParked("max_attempts")
				outcome.parked++
			}
			continue
		}
		publishedIDs = append(publishedIDs, event.ID)
	}
	flushErr := flushPublished()
	if flushErr == nil {
		outcome.published = len(publishedIDs)
	}
	if len(publishErrs) > 0 {
		batchErr := fmt.Errorf(
			"%s: publish batch failed (published=%d failed=%d claimed=%d): %w",
			p.options.Label, outcome.published, outcome.failed, outcome.claimed,
			errors.Join(publishErrs...),
		)
		if flushErr != nil {
			return outcome, errors.Join(flushErr, batchErr)
		}
		return outcome, batchErr
	}
	if flushErr != nil {
		outcome.errorKey = flushErr.Error()
		return outcome, flushErr
	}
	return outcome, nil
}

// retryBackoff computes bounded exponential backoff (1<<min(attempts,6) seconds)
// plus randomized jitter in [0, base/2] so failing outbox rows do not retry in
// lockstep.
func retryBackoff(attempts int) time.Duration {
	shift := attempts
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	base := time.Duration(1<<shift) * time.Second
	jitterRange := int64(base / 2)
	if jitterRange <= 0 {
		return base
	}
	return base + time.Duration(rand.Int64N(jitterRange+1))
}

// DecodeJSON adapts a typed decoder to Options.Decode.
func DecodeJSON[T any]() func([]byte) (any, error) {
	return func(payload []byte) (any, error) {
		var value T
		if err := json.Unmarshal(payload, &value); err != nil {
			return nil, err
		}
		return value, nil
	}
}
