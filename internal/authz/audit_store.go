package authz

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type PostgresAuditStore struct {
	db            *gorm.DB
	maintenanceDB *gorm.DB
}

func NewPostgresAuditStore(db *gorm.DB) *PostgresAuditStore {
	return &PostgresAuditStore{db: db}
}

// SetMaintenanceDB configures the BYPASSRLS handle used for cross-tenant
// retention discovery and per-tenant retention purge transactions (required by
// migrations 0066/0068 in TENANT_RLS_MODE=enforce).
func (s *PostgresAuditStore) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *PostgresAuditStore) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
}

func (s *PostgresAuditStore) MemberRole(ctx context.Context, tenantID, userID string) (string, bool, error) {
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		First(&membership, "user_id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("load tenant membership: %w", err)
	}
	return membership.Role, true, nil
}

func (s *PostgresAuditStore) List(ctx context.Context, tenantID string, filter AuditFilter) ([]models.AuditLog, error) {
	var rows []models.AuditLog
	if err := s.filtered(ctx, tenantID, filter).Order("id DESC").Limit(filter.Limit).Offset(filter.Offset).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query audit: %w", err)
	}
	return rows, nil
}

func (s *PostgresAuditStore) Count(ctx context.Context, tenantID string, filter AuditFilter) (int64, error) {
	var total int64
	if err := s.filtered(ctx, tenantID, filter).Count(&total).Error; err != nil {
		return 0, fmt.Errorf("count audit: %w", err)
	}
	return total, nil
}

func (s *PostgresAuditStore) filtered(ctx context.Context, tenantID string, filter AuditFilter) *gorm.DB {
	dbQuery := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.AuditLog{})
	if filter.ActorID != "" {
		dbQuery = dbQuery.Where("actor_id = ?", filter.ActorID)
	}
	if filter.Action != "" {
		dbQuery = dbQuery.Where("action = ?", filter.Action)
	}
	if filter.ResourceType != "" {
		dbQuery = dbQuery.Where("resource_type = ?", filter.ResourceType)
	}
	if filter.ResourceID != "" {
		dbQuery = dbQuery.Where("resource_id = ?", filter.ResourceID)
	}
	if filter.Allowed != nil {
		dbQuery = dbQuery.Where("allowed = ?", *filter.Allowed)
	}
	if filter.From != nil {
		dbQuery = dbQuery.Where("created_at >= ?", filter.From.UTC())
	}
	if filter.To != nil {
		dbQuery = dbQuery.Where("created_at <= ?", filter.To.UTC())
	}
	return dbQuery
}

// Purge deletes at most one bounded batch of expired audit rows across tenants.
// Each tenant executes in its own tenant-scoped transaction (setting
// app.tenant_id for FORCE ROW LEVEL SECURITY and app.audit_retention_purge for
// the append-only trigger), acquires the tenant's audit_chain advisory lock,
// and deletes only a contiguous expired chain_seq prefix so subsequent
// hash-chain verifications remain unbroken even with out-of-order timestamps or
// concurrent writes.
func (s *PostgresAuditStore) Purge(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	maint := s.maintDB()
	cutoff := before.UTC()
	var tenantIDs []string
	if err := tenantdb.Unscoped(maint.WithContext(ctx), "retention: list tenants with expired audit logs").
		Model(&models.AuditLog{}).
		Distinct("tenant_id").
		Where("created_at < ?", cutoff).
		Order("tenant_id ASC").
		Pluck("tenant_id", &tenantIDs).Error; err != nil {
		return 0, fmt.Errorf("select expired audit tenants: %w", err)
	}
	if len(tenantIDs) == 0 {
		return 0, nil
	}

	hasHeads := maint.Migrator().HasTable(&models.AuditChainHead{})
	hasCheckpoints := maint.Migrator().HasTable(&models.AuditChainCheckpoint{})
	hasLegalHolds := maint.Migrator().HasTable(&models.LegalHold{})
	nowUTC := time.Now().UTC()
	remaining := limit
	var deleted int64

	for _, tenantID := range tenantIDs {
		if remaining <= 0 {
			break
		}
		var tenantDeleted int64
		// Run the per-tenant purge transaction on maintDB (rag_maintenance with
		// BYPASSRLS) while still setting app.tenant_id and MustScoped so
		// migrations 0066/0068 accept the retention purge guard in enforce mode.
		if err := tenantdb.InTx(ctx, maint, tenantID, func(tx *gorm.DB) error {
			if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
				if err := tx.Exec("SELECT set_config('app.audit_retention_purge', 'on', true)").Error; err != nil {
					return fmt.Errorf("set audit retention purge guard: %w", err)
				}
			}
			if err := persistence.LockResourceXact(tx, "audit_chain:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
				return fmt.Errorf("lock audit chain for purge: %w", err)
			}
			// P0-3: Never purge audit logs for a tenant under an active (or
			// dual-control RELEASE_PENDING) legal hold, since eDiscovery bundles
			// include audit_logs as regulated evidence.
			if hasLegalHolds {
				var holdID string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.LegalHold{}).
					Select("id").
					Where("status IN ? AND starts_at <= ? AND (ends_at IS NULL OR ends_at > ?)",
						[]string{"ACTIVE", "RELEASE_PENDING"}, nowUTC, nowUTC).
					Limit(1).Scan(&holdID).Error; err != nil {
					return fmt.Errorf("check legal holds before audit purge: %w", err)
				}
				if holdID != "" {
					return nil
				}
			}

			budget := remaining
			ids := make([]uint64, 0, min(budget, 500))

			// 1. Delete expired legacy (unchained) rows first.
			var legacyIDs []uint64
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.AuditLog{}).
				Where("chain_seq = 0 AND created_at < ?", cutoff).
				Order("created_at ASC, id ASC").
				Limit(budget).
				Pluck("id", &legacyIDs).Error; err != nil {
				return fmt.Errorf("select expired legacy audit logs: %w", err)
			}
			ids = append(ids, legacyIDs...)
			budget -= len(legacyIDs)

			// 2. Delete ONLY a contiguous expired prefix of chained rows
			// starting right after anchor_seq so the chain never develops gaps.
			var (
				maxSeq       int64
				anchorHash   string
				chainedCount int64
			)
			if budget > 0 {
				var (
					expectedSeq   int64 = 1
					startAfterSeq int64 = 0
					hasHead       bool
				)
				if hasHeads {
					var head models.AuditChainHead
					headErr := tenantdb.MustScoped(tx, tenantID).First(&head).Error
					if headErr == nil {
						hasHead = true
						startAfterSeq = head.AnchorSeq
						expectedSeq = head.AnchorSeq + 1
					} else if !errors.Is(headErr, gorm.ErrRecordNotFound) {
						return fmt.Errorf("load audit chain head for purge: %w", headErr)
					}
				}
				var chainedRows []models.AuditLog
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.AuditLog{}).
					Select("id, chain_seq, entry_hash, created_at").
					Where("chain_seq > ?", startAfterSeq).
					Order("chain_seq ASC").
					Limit(budget).
					Find(&chainedRows).Error; err != nil {
					return fmt.Errorf("select chained audit prefix for purge: %w", err)
				}
				for idx, row := range chainedRows {
					if !row.CreatedAt.UTC().Before(cutoff) {
						break
					}
					if hasHead {
						if row.ChainSeq != expectedSeq {
							break
						}
					} else if idx == 0 {
						expectedSeq = row.ChainSeq
					} else if row.ChainSeq != expectedSeq {
						break
					}
					ids = append(ids, row.ID)
					maxSeq = row.ChainSeq
					anchorHash = row.EntryHash
					chainedCount++
					expectedSeq = row.ChainSeq + 1
				}
			}

			if len(ids) == 0 {
				return nil
			}
			const deleteBatchSize = 500
			for start := 0; start < len(ids); start += deleteBatchSize {
				end := start + deleteBatchSize
				if end > len(ids) {
					end = len(ids)
				}
				res := tenantdb.MustScoped(tx, tenantID).
					Where("id IN ?", ids[start:end]).
					Delete(&models.AuditLog{})
				if res.Error != nil {
					return fmt.Errorf("purge audit logs: %w", res.Error)
				}
				tenantDeleted += res.RowsAffected
			}

			now := time.Now().UTC()
			if chainedCount > 0 && maxSeq > 0 {
				if hasCheckpoints {
					cpID, err := newCheckpointID()
					if err != nil {
						return err
					}
					cp := models.AuditChainCheckpoint{
						ID:          cpID,
						TenantID:    tenantID,
						PurgedUpTo:  maxSeq,
						AnchorHash:  anchorHash,
						PurgedCount: chainedCount,
						CreatedAt:   now,
					}
					if err := tx.Create(&cp).Error; err != nil {
						return fmt.Errorf("record audit chain checkpoint: %w", err)
					}
				}
				if hasHeads {
					if err := tenantdb.MustScoped(tx, tenantID).
						Model(&models.AuditChainHead{}).
						Where("anchor_seq < ?", maxSeq).
						Updates(map[string]any{
							"anchor_seq":  maxSeq,
							"anchor_hash": anchorHash,
							"updated_at":  now,
						}).Error; err != nil {
						return fmt.Errorf("advance audit chain anchor: %w", err)
					}
				}
			}
			return nil
		}); err != nil {
			return deleted, err
		}
		deleted += tenantDeleted
		remaining -= int(tenantDeleted)
	}
	return deleted, nil
}

func (s *PostgresAuditStore) Create(ctx context.Context, entry models.AuditLog) error {
	return s.db.WithContext(ctx).Create(&entry).Error
}

// InAuditVerifySnapshot executes fn inside a single REPEATABLE READ read-only
// PostgreSQL transaction with tenant RLS context attached, ensuring
// LoadChainHead, CountLegacyAudit, and paginated ListChainedBatch observe a
// single consistent snapshot even while retention purges run concurrently.
func (s *PostgresAuditStore) InAuditVerifySnapshot(ctx context.Context, tenantID string, fn func(snapCtx context.Context) error) error {
	if s == nil || s.db == nil || s.db.Dialector == nil || s.db.Dialector.Name() != "postgres" {
		return fn(ctx)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx := s.db.WithContext(ctx).Begin(&sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if tx.Error != nil {
		return fmt.Errorf("begin audit verify snapshot tx: %w", tx.Error)
	}
	panicked := true
	defer func() {
		if panicked {
			_ = tx.Rollback().Error
		}
	}()
	if err := tenantdb.SetContext(tx, tenantID); err != nil {
		_ = tx.Rollback().Error
		panicked = false
		return err
	}
	snapCtx := tenantdb.WithTxTenant(tenantdb.WithTx(tenantdb.WithTenant(ctx, tenantID), tx), tenantID)
	if err := fn(snapCtx); err != nil {
		_ = tx.Rollback().Error
		panicked = false
		return err
	}
	panicked = false
	if err := tx.Commit().Error; err != nil {
		return fmt.Errorf("commit audit verify snapshot tx: %w", err)
	}
	return nil
}

func (s *PostgresAuditStore) LoadChainHead(ctx context.Context, tenantID string) (models.AuditChainHead, bool, error) {
	var head models.AuditChainHead
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&head).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.AuditChainHead{}, false, nil
	}
	if err != nil {
		return models.AuditChainHead{}, false, fmt.Errorf("load audit chain head: %w", err)
	}
	return head, true, nil
}

func (s *PostgresAuditStore) FindAnchorCheckpoint(ctx context.Context, tenantID string, purgedUpTo int64) (models.AuditChainCheckpoint, bool, error) {
	var cp models.AuditChainCheckpoint
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("purged_up_to_seq = ?", purgedUpTo).
		Order("created_at DESC, id DESC").
		First(&cp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.AuditChainCheckpoint{}, false, nil
	}
	if err != nil {
		return models.AuditChainCheckpoint{}, false, fmt.Errorf("load audit chain checkpoint: %w", err)
	}
	return cp, true, nil
}

func (s *PostgresAuditStore) UpdateChainVerification(ctx context.Context, tenantID string, verifiedSeq int64, verifiedAt time.Time, valid bool) error {
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Model(&models.AuditChainHead{}).
		Updates(map[string]any{
			"last_verified_seq":   verifiedSeq,
			"last_verified_at":    verifiedAt.UTC(),
			"last_verified_valid": valid,
			"updated_at":          verifiedAt.UTC(),
		}).Error
}

func (s *PostgresAuditStore) CountLegacyAudit(ctx context.Context, tenantID string) (int64, error) {
	var count int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Model(&models.AuditLog{}).Where("chain_seq = 0").Count(&count).Error; err != nil {
		return 0, fmt.Errorf("count legacy audit logs: %w", err)
	}
	return count, nil
}

func (s *PostgresAuditStore) ListChainedBatch(ctx context.Context, tenantID string, afterSeq int64, limit int) ([]models.AuditLog, error) {
	var rows []models.AuditLog
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("chain_seq > ?", afterSeq).
		Order("chain_seq ASC").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list chained audit batch: %w", err)
	}
	return rows, nil
}

func (s *PostgresAuditStore) ListExportBatch(ctx context.Context, tenantID string, filter AuditFilter, afterID uint64, limit int) ([]models.AuditLog, error) {
	var rows []models.AuditLog
	q := s.filtered(ctx, tenantID, filter)
	if afterID > 0 {
		q = q.Where("id > ?", afterID)
	}
	if err := q.Order("id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list audit export batch: %w", err)
	}
	return rows, nil
}

func newCheckpointID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate checkpoint id: %w", err)
	}
	return "acp-" + hex.EncodeToString(buf), nil
}
