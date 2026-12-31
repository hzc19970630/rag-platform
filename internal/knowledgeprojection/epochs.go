package knowledgeprojection

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// projectionTargetEpoch reads the current target epoch for a knowledge base.
func (s *Service) projectionTargetEpoch(ctx context.Context, tenantID, knowledgeBaseID string) (int64, error) {
	var state models.KnowledgeProjectionState
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id = ?", knowledgeBaseID).
			First(&state).Error
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	return state.TargetEpoch, nil
}

// supersedeStaleRun marks a run that was built for an older epoch as
// SUPERSEDED. Its pages/snapshot must not be published; the batch scheduler
// starts the catch-up run.
func (s *Service) supersedeStaleRun(ctx context.Context, run *models.ProjectionRun) (bool, error) {
	target, err := s.projectionTargetEpoch(ctx, run.TenantID, run.KnowledgeBaseID)
	if err != nil {
		return false, err
	}
	if target <= run.TargetEpoch {
		return false, nil
	}
	return true, s.markRunSuperseded(ctx, run, fmt.Sprintf("newer evidence epoch %d superseded this run", target))
}

func (s *Service) markRunSuperseded(ctx context.Context, run *models.ProjectionRun, message string) error {
	now := time.Now()
	if s.metrics != nil {
		s.metrics.Inc("projection_run_superseded_total", metrics.Labels("projection_type", run.ProjectionType))
	}
	return tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).Where("id = ?", run.ID).Updates(map[string]any{
			"status": ProjectionSuperseded, "error_code": "epoch_superseded",
			"error_message": message, "completed_at": &now, "updated_at": now,
		}).Error
	})
}

// markProjectionApplied advances one projection's applied epoch under a row
// lock on knowledge_projection_states, clears the invalidation gate ONLY when
// every enabled projection has reached target_epoch, and marks change log rows
// applied only up to the minimum applied epoch across enabled projections so
// activating one projection never masks pending work for another.
func (s *Service) markProjectionApplied(ctx context.Context, tenantID, knowledgeBaseID, projectionType string, epoch int64) error {
	if epoch <= 0 {
		return nil
	}
	now := time.Now().UTC()
	return tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var dbState models.KnowledgeProjectionState
		if err := tenantdb.MustScoped(tx, tenantID).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("knowledge_base_id = ?", knowledgeBaseID).
			First(&dbState).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("lock projection state for %s: %w", projectionType, err)
		}
		newWikiEpoch := dbState.WikiAppliedEpoch
		newRelationEpoch := dbState.RelationAppliedEpoch
		updates := map[string]any{"updated_at": now}
		if projectionType == ProjectionTypeRelation {
			if epoch > newRelationEpoch {
				newRelationEpoch = epoch
			}
			updates["relation_applied_epoch"] = newRelationEpoch
		} else {
			if epoch > newWikiEpoch {
				newWikiEpoch = epoch
			}
			updates["wiki_applied_epoch"] = newWikiEpoch
		}
		allReady, minAppliedEpoch, err := s.projectionEpochsReadyTx(tx, tenantID, knowledgeBaseID, dbState.TargetEpoch, newWikiEpoch, newRelationEpoch)
		if err != nil {
			return fmt.Errorf("evaluate projection epochs for %s: %w", projectionType, err)
		}
		if allReady && dbState.InvalidatedAt != nil {
			updates["invalidated_at"] = nil
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.KnowledgeProjectionState{}).
			Where("knowledge_base_id = ?", knowledgeBaseID).
			Updates(updates).Error; err != nil {
			return fmt.Errorf("advance %s applied epoch: %w", projectionType, err)
		}
		if minAppliedEpoch <= 0 {
			return nil
		}
		return tenantdb.MustScoped(tx, tenantID).Model(&models.ProjectionChange{}).
			Where("knowledge_base_id = ? AND applied_at IS NULL AND epoch <= ?", knowledgeBaseID, minAppliedEpoch).
			Update("applied_at", now).Error
	})
}

// projectionEpochsReadyTx reports whether every enabled projection on the
// knowledge base has caught up to targetEpoch, together with the highest epoch
// covered by all enabled projections (safe to mark applied in projection_changes).
func (s *Service) projectionEpochsReadyTx(tx *gorm.DB, tenantID, knowledgeBaseID string, targetEpoch, wikiAppliedEpoch, relationAppliedEpoch int64) (bool, int64, error) {
	var kb models.KnowledgeBase
	err := tenantdb.MustScoped(tx, tenantID).
		Select("indexing_strategy").
		Where("id = ?", knowledgeBaseID).
		First(&kb).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			best := wikiAppliedEpoch
			if relationAppliedEpoch > best {
				best = relationAppliedEpoch
			}
			return best >= targetEpoch, best, nil
		}
		return false, 0, err
	}
	strategy, err := retrieval.ParseIndexingStrategy(kb.IndexingStrategy)
	if err != nil {
		return false, 0, err
	}
	switch {
	case strategy.WikiEnabled && strategy.GraphEnabled:
		minEpoch := wikiAppliedEpoch
		if relationAppliedEpoch < minEpoch {
			minEpoch = relationAppliedEpoch
		}
		return wikiAppliedEpoch >= targetEpoch && relationAppliedEpoch >= targetEpoch, minEpoch, nil
	case strategy.WikiEnabled:
		return wikiAppliedEpoch >= targetEpoch, wikiAppliedEpoch, nil
	case strategy.GraphEnabled:
		return relationAppliedEpoch >= targetEpoch, relationAppliedEpoch, nil
	default:
		best := wikiAppliedEpoch
		if relationAppliedEpoch > best {
			best = relationAppliedEpoch
		}
		return true, best, nil
	}
}
