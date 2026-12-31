package datasource

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// MaintenanceManager owns one slice of the datasource use cases and shares the
// service dependencies through the embedded service.
type MaintenanceManager struct{ *Service }

// ScheduleDue turns due connectors into durable PENDING runs. It is called from
// the worker maintenance loop, not from the API request path.
func (s *MaintenanceManager) ScheduleDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	now := time.Now()
	var connectors []models.Connector
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "connector scheduler: list due connectors across tenants").
		Where("enabled = TRUE AND next_sync_at IS NOT NULL AND next_sync_at <= ?", now).
		Order("next_sync_at").Limit(limit).Find(&connectors).Error; err != nil {
		return 0, fmt.Errorf("list due connectors: %w", err)
	}
	triggered := 0
	var firstErr error
	for _, connector := range connectors {
		tenantCtx := tenantdb.WithTenant(ctx, connector.TenantID)
		_, err := s.createRun(tenantCtx, connector, ModeScheduled, "", "{}", "scheduler")
		if err != nil && !errors.Is(err, apperror.ErrConflict) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err == nil {
			triggered++
		}
		var next *time.Time
		if connector.SyncIntervalSeconds > 0 {
			value := now.Add(time.Duration(connector.SyncIntervalSeconds) * time.Second)
			next = &value
		}
		if err := tenantdb.InTx(tenantCtx, s.db, connector.TenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, connector.TenantID).Model(&models.Connector{}).Where("id = ?", connector.ID).
				Updates(map[string]any{"next_sync_at": next, "updated_at": now}).Error
		}); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("reschedule connector %s: %w", connector.ID, err)
		}
	}
	return triggered, firstErr
}

// ExpireStaleRuns recovers work that Redis lost after the run row was written.
// Without it the one-active-run index would block that connector forever.
// Runs whose lease was cleanly released to NULL for Asynq exponential backoff
// receive the full 1-hour retry grace window instead of the 5-minute
// crashed-worker threshold.
func (s *MaintenanceManager) ExpireStaleRuns(ctx context.Context, now time.Time) (int, error) {
	result := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "connector maintenance: expire stale sync runs across tenants").Model(&models.SyncRun{}).
		Where("status = ? AND lease_until IS NOT NULL AND lease_until < ?", StatusRunning, now.Add(-5*time.Minute)).
		Updates(map[string]any{"status": StatusFailed, "error_summary": "worker lease expired", "finished_at": &now, "updated_at": now})
	if result.Error != nil {
		return 0, fmt.Errorf("expire stale sync runs: %w", result.Error)
	}
	expired := int(result.RowsAffected)
	staleRetrying := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "connector maintenance: expire stale sync runs across tenants").Model(&models.SyncRun{}).
		Where("status = ? AND lease_until IS NULL AND updated_at < ?", StatusRunning, now.Add(-time.Hour)).
		Updates(map[string]any{"status": StatusFailed, "error_summary": "sync retry timed out", "finished_at": &now, "updated_at": now})
	if staleRetrying.Error != nil {
		return expired, fmt.Errorf("expire stale retrying sync runs: %w", staleRetrying.Error)
	}
	expired += int(staleRetrying.RowsAffected)
	stalePending := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "connector maintenance: expire stale sync runs across tenants").Model(&models.SyncRun{}).
		Where("status = ? AND created_at < ?", StatusPending, now.Add(-time.Hour)).
		Updates(map[string]any{"status": StatusFailed, "error_summary": "sync dispatch timed out", "finished_at": &now, "updated_at": now})
	if stalePending.Error != nil {
		return expired, fmt.Errorf("expire pending sync runs: %w", stalePending.Error)
	}
	return expired + int(stalePending.RowsAffected), nil
}

// FailRun is the terminal hook for an exhausted Asynq retry budget. It only
// touches active runs, so a late failure cannot overwrite a completed result.
func (s *MaintenanceManager) FailRun(ctx context.Context, task SyncTask, cause error) error {
	if task.SyncRunID == "" {
		return nil
	}
	message := "sync worker exhausted retries"
	if cause != nil {
		message = truncate("sync worker exhausted retries: "+cause.Error(), 2000)
	}
	now := time.Now()
	return tenantdb.InTx(ctx, s.db, task.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, task.TenantID).Model(&models.SyncRun{}).
			Where("id = ? AND status IN ?", task.SyncRunID, []string{StatusPending, StatusRunning}).
			Updates(map[string]any{"status": StatusFailed, "error_summary": message, "finished_at": &now, "updated_at": now}).Error
	})
}
