package authz

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type PostgresAuditStore struct {
	db *gorm.DB
}

func NewPostgresAuditStore(db *gorm.DB) *PostgresAuditStore {
	return &PostgresAuditStore{db: db}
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

// Purge deletes at most one bounded batch of expired audit rows across tenants,
// setting the retention purge guard and recording per-tenant hash chain
// checkpoints so subsequent chain verifications remain unbroken.
func (s *PostgresAuditStore) Purge(ctx context.Context, before time.Time, limit int) (int64, error) {
	type purgeRow struct {
		ID        uint64
		TenantID  string
		ChainSeq  int64
		EntryHash string
	}
	var deleted int64
	err := tenantdb.Unscoped(s.db.WithContext(ctx), "retention: purge expired audit logs across tenants").Transaction(func(tx *gorm.DB) error {
		var rows []purgeRow
		if err := tx.Raw(`
			SELECT id, tenant_id, chain_seq, entry_hash
			FROM audit_logs
			WHERE created_at < ?
			ORDER BY created_at, id
			LIMIT ?`, before, limit).Scan(&rows).Error; err != nil {
			return fmt.Errorf("select expired audit logs: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint64, 0, len(rows))
		type tenantAnchor struct {
			maxSeq int64
			hash   string
			count  int64
		}
		anchors := make(map[string]*tenantAnchor)
		for _, r := range rows {
			ids = append(ids, r.ID)
			if r.ChainSeq > 0 {
				a, ok := anchors[r.TenantID]
				if !ok {
					a = &tenantAnchor{}
					anchors[r.TenantID] = a
				}
				a.count++
				if r.ChainSeq > a.maxSeq {
					a.maxSeq = r.ChainSeq
					a.hash = r.EntryHash
				}
			}
		}
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			if err := tx.Exec("SELECT set_config('app.audit_retention_purge', 'on', true)").Error; err != nil {
				return fmt.Errorf("set audit retention purge guard: %w", err)
			}
		}
		res := tx.Exec("DELETE FROM audit_logs WHERE id IN ?", ids)
		if res.Error != nil {
			return fmt.Errorf("purge audit logs: %w", res.Error)
		}
		deleted = res.RowsAffected

		now := time.Now().UTC()
		hasCheckpoints := tx.Migrator().HasTable(&models.AuditChainCheckpoint{})
		for tenantID, a := range anchors {
			if !hasCheckpoints || a.maxSeq <= 0 {
				continue
			}
			cpID, err := newCheckpointID()
			if err != nil {
				return err
			}
			cp := models.AuditChainCheckpoint{
				ID:          cpID,
				TenantID:    tenantID,
				PurgedUpTo:  a.maxSeq,
				AnchorHash:  a.hash,
				PurgedCount: a.count,
				CreatedAt:   now,
			}
			if err := tx.Create(&cp).Error; err != nil {
				return fmt.Errorf("record audit chain checkpoint: %w", err)
			}
			if err := tenantdb.MustScoped(tx, tenantID).
				Model(&models.AuditChainHead{}).
				Where("anchor_seq < ?", a.maxSeq).
				Updates(map[string]any{
					"anchor_seq":  a.maxSeq,
					"anchor_hash": a.hash,
					"updated_at":  now,
				}).Error; err != nil {
				return fmt.Errorf("advance audit chain anchor: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *PostgresAuditStore) Create(ctx context.Context, entry models.AuditLog) error {
	return s.db.WithContext(ctx).Create(&entry).Error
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
