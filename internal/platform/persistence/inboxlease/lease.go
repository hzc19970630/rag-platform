// Package inboxlease gives task_inbox rows an ownership lease, so two workers
// that receive the same delivery cannot execute the same stage concurrently.
// The lease is a conditional row update; no transaction or row lock is needed.
package inboxlease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

const (
	// DefaultTTL outlives one stage attempt by a wide margin: the worker renews
	// it every third of the TTL while the stage runs.
	DefaultTTL = 2 * time.Minute

	StatusProcessing = status.Processing
	StatusSucceeded  = status.Succeeded
)

// Owner lazily assigns one immutable identity to a worker. A worker built as a
// zero-value struct (tests, tooling) still gets a unique owner on first use.
type Owner struct {
	mu    sync.Mutex
	value string
}

func (o *Owner) Get() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.value == "" {
		o.value = NewOwner()
	}
	return o.value
}

// Peek returns the assigned owner identity if Get has already been called, or
// empty string if this owner has not claimed any lease yet.
func (o *Owner) Peek() string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.value
}

func NewOwner() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "worker"
	}
	return fmt.Sprintf("%s-%d-%d", hostname, os.Getpid(), time.Now().UnixNano())
}

type Lease struct {
	Owner string
	TTL   time.Duration
}

func New(owner string, ttl time.Duration) Lease {
	return Lease{Owner: owner, TTL: ttl}
}

func (l Lease) ttl() time.Duration {
	if l.TTL <= 0 {
		return DefaultTTL
	}
	return l.TTL
}

func (l Lease) HeartbeatInterval() time.Duration {
	interval := l.ttl() / 3
	if interval <= 0 {
		interval = time.Second
	}
	return interval
}

// ErrStaleDelivery reports a delivery whose owning run no longer exists. The
// row is deliberately not created: after a purge, accepting the delivery would
// resurrect an inbox row with no tenant, and neither lease expiry nor the
// tenant-scoped reconcile pass would ever sweep it.
var ErrStaleDelivery = errors.New("stale delivery: owning run no longer exists")

// Claim takes the inbox row for lease.Owner. It succeeds only when the row is
// idle (never started, failed, reopened) or when its previous lease expired.
// SUCCEEDED rows are never reclaimed, and a live PROCESSING lease is left
// untouched. A missing row is created already leased unless its owning run is
// gone; that case returns ErrStaleDelivery so the handler can acknowledge it.
func Claim(ctx context.Context, db *gorm.DB, key, taskType string, stageRunID uint64, lease Lease) (bool, error) {
	if lease.Owner == "" {
		return false, errors.New("inbox lease owner is required")
	}
	now := time.Now()
	until := now.Add(lease.ttl())
	tenantID, checked, err := resolveTenant(ctx, db, key)
	if err != nil {
		return false, err
	}
	// Reject stale or cross-tenant deliveries BEFORE touching task_inbox so a
	// purged run or mismatched tenant context can never reclaim an existing
	// inbox row via unscoped fallback.
	if checked && tenantID == nil {
		return false, ErrStaleDelivery
	}
	claimed, err := take(ctx, db, key, tenantID, lease, now, until)
	if err != nil || claimed {
		return claimed, err
	}

	var count int64
	if err := countInbox(ctx, db, key, tenantID, &count); err != nil {
		return false, err
	}
	if count > 0 {
		return false, nil
	}

	row := models.TaskInbox{
		IdempotencyKey: key, TaskType: taskType, Status: StatusProcessing, StageRunID: stageRunID,
		TenantID: tenantID, LeaseOwner: lease.Owner, LeaseUntil: &until, CreatedAt: now, UpdatedAt: now,
	}
	if createErr := createInbox(ctx, db, tenantID, &row); createErr != nil {
		// Another delivery inserted first. Re-running the conditional take either
		// wins against a live row that is already gone or reports the row exists.
		claimed, takeErr := take(ctx, db, key, tenantID, lease, now, until)
		if takeErr != nil {
			return false, fmt.Errorf("claim inbox after insert race: %w", takeErr)
		}
		if claimed {
			return true, nil
		}
		if countErr := countInbox(ctx, db, key, tenantID, &count); countErr != nil {
			return false, countErr
		}
		if count == 0 {
			return false, fmt.Errorf("create inbox row: %w", createErr)
		}
		return false, nil
	}
	return true, nil
}

// inboxDB marks the deliberate bypass: task_inbox is a child table keyed by
// idempotency key, so its rows are reached through the owning pipeline or
// projection run rather than a tenant column when no tenant context is carried.
func inboxDB(db *gorm.DB) *gorm.DB {
	return tenantdb.Unscoped(db, "inbox lease: task_inbox is scoped by idempotency key")
}

func countInbox(ctx context.Context, db *gorm.DB, key string, tenantID *string, count *int64) error {
	if tenantID != nil && *tenantID != "" {
		return tenantdb.InTx(ctx, db, *tenantID, func(tx *gorm.DB) error {
			return inboxDB(tx).Model(&models.TaskInbox{}).
				Where("idempotency_key = ? AND (tenant_id = ? OR tenant_id IS NULL)", key, *tenantID).
				Count(count).Error
		})
	}
	return inboxDB(db).WithContext(ctx).Model(&models.TaskInbox{}).Where("idempotency_key = ?", key).Count(count).Error
}

func createInbox(ctx context.Context, db *gorm.DB, tenantID *string, row *models.TaskInbox) error {
	if tenantID != nil && *tenantID != "" {
		return tenantdb.InTx(ctx, db, *tenantID, func(tx *gorm.DB) error {
			return tx.Create(row).Error
		})
	}
	return inboxDB(db).WithContext(ctx).Create(row).Error
}

type parentTableCacheKey struct {
	sqlDB *sql.DB
	table string
}

var (
	parentTableCacheMu sync.RWMutex
	parentTableCache   = make(map[parentTableCacheKey]bool)
)

func hasParentTable(owner *gorm.DB, table string) bool {
	sqlDB, err := owner.DB()
	if err != nil || sqlDB == nil {
		return owner.Migrator().HasTable(table)
	}
	key := parentTableCacheKey{sqlDB: sqlDB, table: table}
	parentTableCacheMu.RLock()
	exists, cached := parentTableCache[key]
	parentTableCacheMu.RUnlock()
	if cached {
		return exists
	}
	exists = owner.Migrator().HasTable(table)
	// Only cache positive table presence so migrations or late test AutoMigrate
	// calls are never hidden by a stale negative cache entry.
	if exists {
		parentTableCacheMu.Lock()
		if len(parentTableCache) > 256 {
			clear(parentTableCache)
		}
		parentTableCache[key] = true
		parentTableCacheMu.Unlock()
	}
	return exists
}

// resolveTenant maps an idempotency key back to the tenant of its owning run.
// When ctx already carries a tenant (worker handlers running on the NOBYPASSRLS
// role), the owning run check runs inside a tenant-scoped transaction so FORCE
// ROW LEVEL SECURITY is satisfied while still rejecting stale purged deliveries.
func resolveTenant(ctx context.Context, db *gorm.DB, key string) (tenantID *string, checked bool, err error) {
	ctxTenant, hasCtxTenant := tenantdb.TenantFrom(ctx)
	runID, _, ok := strings.Cut(key, ":")
	if !ok || runID == "" {
		if hasCtxTenant {
			t := ctxTenant
			return &t, false, nil
		}
		return nil, false, nil
	}
	if hasCtxTenant {
		var presentTables []string
		for _, table := range []string{"pipeline_runs", "projection_runs"} {
			if hasParentTable(db, table) {
				presentTables = append(presentTables, table)
			}
		}
		if len(presentTables) == 0 {
			t := ctxTenant
			return &t, false, nil
		}
		checked = true
		var resolved *string
		txErr := tenantdb.InTx(ctx, db, ctxTenant, func(tx *gorm.DB) error {
			for _, table := range presentTables {
				var row struct{ TenantID string }
				if err := tenantdb.MustScoped(tx, ctxTenant).Table(table).Select("tenant_id").Where("id = ?", runID).Limit(1).Scan(&row).Error; err != nil {
					return fmt.Errorf("resolve inbox tenant from %s: %w", table, err)
				}
				if row.TenantID != "" {
					t := row.TenantID
					resolved = &t
					return nil
				}
			}
			return nil
		})
		if txErr != nil {
			return nil, checked, txErr
		}
		if resolved != nil {
			return resolved, true, nil
		}
		return nil, true, nil
	}
	// pipeline_runs and projection_runs are tenant tables, but resolution is
	// the deliberate cross-tenant lookup that precedes knowing the tenant.
	owner := tenantdb.Unscoped(db, "inbox lease: resolve owning run tenant")
	for _, table := range []string{"pipeline_runs", "projection_runs"} {
		if !hasParentTable(owner, table) {
			continue
		}
		checked = true
		var row struct{ TenantID string }
		if err := owner.WithContext(ctx).Table(table).Select("tenant_id").Where("id = ?", runID).Limit(1).Scan(&row).Error; err != nil {
			return nil, true, fmt.Errorf("resolve inbox tenant from %s: %w", table, err)
		}
		if row.TenantID != "" {
			tenantID := row.TenantID
			return &tenantID, true, nil
		}
	}
	return nil, checked, nil
}

func take(ctx context.Context, db *gorm.DB, key string, tenantID *string, lease Lease, now, until time.Time) (bool, error) {
	values := map[string]any{
		"status": StatusProcessing, "lease_owner": lease.Owner, "lease_until": until,
		"last_error": "", "updated_at": now,
	}
	if tenantID != nil {
		values["tenant_id"] = *tenantID
	}
	if tenantID != nil && *tenantID != "" {
		var rows int64
		err := tenantdb.InTx(ctx, db, *tenantID, func(tx *gorm.DB) error {
			res := inboxDB(tx).Model(&models.TaskInbox{}).
				Where("idempotency_key = ? AND (tenant_id = ? OR tenant_id IS NULL) AND status <> ?", key, *tenantID, StatusSucceeded).
				Where("(lease_until IS NULL OR lease_until <= ?)", now).
				Updates(values)
			if res.Error != nil {
				return res.Error
			}
			rows = res.RowsAffected
			return nil
		})
		if err != nil {
			return false, err
		}
		return rows == 1, nil
	}
	result := inboxDB(db).WithContext(ctx).Model(&models.TaskInbox{}).
		Where("idempotency_key = ? AND status <> ?", key, StatusSucceeded).
		Where("(lease_until IS NULL OR lease_until <= ?)", now).
		Updates(values)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// Renew extends a lease only while the caller still owns the row. A false
// result means the lease expired and another worker took over.
func Renew(ctx context.Context, db *gorm.DB, key string, lease Lease) (bool, error) {
	if lease.Owner == "" {
		return false, errors.New("inbox lease owner is required")
	}
	now := time.Now()
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		var rows int64
		err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
			res := tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{}).
				Where("idempotency_key = ? AND status = ? AND lease_owner = ?", key, StatusProcessing, lease.Owner).
				Updates(map[string]any{"lease_until": now.Add(lease.ttl()), "updated_at": now})
			if res.Error != nil {
				return res.Error
			}
			rows = res.RowsAffected
			return nil
		})
		if err != nil {
			return false, err
		}
		return rows == 1, nil
	}
	result := inboxDB(db).WithContext(ctx).Model(&models.TaskInbox{}).
		Where("idempotency_key = ? AND status = ? AND lease_owner = ?", key, StatusProcessing, lease.Owner).
		Updates(map[string]any{"lease_until": now.Add(lease.ttl()), "updated_at": now})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// Release clears the lease so a retry can claim the row immediately. It never
// touches a lease owned by another worker.
func Release(ctx context.Context, db *gorm.DB, key, owner string) error {
	if owner == "" {
		return nil
	}
	if tenantID, ok := tenantdb.TenantFrom(ctx); ok && tenantID != "" {
		return tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, tenantID).Model(&models.TaskInbox{}).
				Where("idempotency_key = ? AND lease_owner = ?", key, owner).
				Updates(map[string]any{"lease_owner": "", "lease_until": nil}).Error
		})
	}
	return inboxDB(db).WithContext(ctx).Model(&models.TaskInbox{}).
		Where("idempotency_key = ? AND lease_owner = ?", key, owner).
		Updates(map[string]any{"lease_owner": "", "lease_until": nil}).Error
}

// Keep renews lease in the background until stop is called or ctx ends. When
// the lease can no longer be renewed — including when consecutive renewal
// errors outlive the lease deadline — it invokes onLost exactly once and exits;
// the caller should stop writing results for the task at that point.
func Keep(ctx context.Context, db *gorm.DB, key string, lease Lease, onLost func()) func() {
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() { close(done) })
	}
	leaseUntil := time.Now().Add(lease.ttl())
	go func() {
		ticker := time.NewTicker(lease.HeartbeatInterval())
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				attemptStart := time.Now()
				renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				renewed, err := Renew(renewCtx, db, key, lease)
				cancel()
				if err != nil {
					slog.Warn("inbox_lease_renew_failed", "idempotency_key", key, "error", err)
					if !time.Now().Before(leaseUntil) {
						if onLost != nil {
							onLost()
						}
						return
					}
					continue
				}
				if !renewed {
					if onLost != nil {
						onLost()
					}
					return
				}
				leaseUntil = attemptStart.Add(lease.ttl())
			}
		}
	}()
	return stop
}
