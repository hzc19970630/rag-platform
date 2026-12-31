package knowledgeprojection

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

// SchedulePendingChanges turns accumulated evidence changes into one batch run
// per projection after the quiet window. A run that finished for an older epoch
// is left SUPERSEDED by the completion path; this sweep starts the catch-up.
//
// The quiet window is measured from the last change; MaxWait forces progress
// when a knowledge base keeps receiving writes. Manual rebuild endpoints bypass
// this sweep and create their run immediately.
type pendingProjectionRow struct {
	models.KnowledgeProjectionState
	IndexingStrategy string `gorm:"column:indexing_strategy"`
}

func (s *Service) SchedulePendingChanges(ctx context.Context, limit int) (int, error) {
	if s.generator == nil && s.relation == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 50
	}
	batchSize := limit
	if batchSize < 50 {
		batchSize = 50
	}
	const maxPages = 20
	now := time.Now()
	started := 0
	processed := 0
	isPostgres := s.db.Dialector != nil && s.db.Dialector.Name() == "postgres"
	hasCursor := false
	cursorTenant := ""
	cursorKB := ""

	var epochClauses []string
	if s.generator != nil {
		epochClauses = append(epochClauses, "s.target_epoch > s.wiki_applied_epoch")
	}
	if s.relation != nil {
		epochClauses = append(epochClauses, "s.target_epoch > s.relation_applied_epoch")
	}
	epochPredicate := strings.Join(epochClauses, " OR ")

	var pgEnabledClauses []string
	if isPostgres {
		if s.generator != nil {
			pgEnabledClauses = append(pgEnabledClauses,
				`(s.target_epoch > s.wiki_applied_epoch AND (LOWER(COALESCE(kb.indexing_strategy->>'wiki_enabled', '')) = 'true' OR LOWER(COALESCE(kb.indexing_strategy->>'wikiEnabled', '')) = 'true'))`,
			)
		}
		if s.relation != nil {
			pgEnabledClauses = append(pgEnabledClauses,
				`(s.target_epoch > s.relation_applied_epoch AND (LOWER(COALESCE(kb.indexing_strategy->>'graph_enabled', '')) = 'true' OR LOWER(COALESCE(kb.indexing_strategy->>'graphEnabled', '')) = 'true'))`,
			)
		}
	}

	for page := 0; page < maxPages && processed < limit; page++ {
		query := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "projection batch scheduler: pending epochs across tenants").
			Table("knowledge_projection_states s").
			Select("s.*, kb.indexing_strategy").
			Joins("JOIN knowledge_bases kb ON kb.tenant_id = s.tenant_id AND kb.id = s.knowledge_base_id").
			Where(epochPredicate)
		if len(pgEnabledClauses) > 0 {
			query = query.Where("(" + strings.Join(pgEnabledClauses, " OR ") + ")")
		}
		if hasCursor {
			query = query.Where("(s.tenant_id > ?) OR (s.tenant_id = ? AND s.knowledge_base_id > ?)", cursorTenant, cursorTenant, cursorKB)
		}
		var rows []pendingProjectionRow
		if err := query.Order("s.tenant_id ASC, s.knowledge_base_id ASC").
			Limit(batchSize).
			Find(&rows).Error; err != nil {
			return started, fmt.Errorf("list pending projection states: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		lastRow := rows[len(rows)-1]
		cursorTenant = lastRow.TenantID
		cursorKB = lastRow.KnowledgeBaseID
		hasCursor = true
		for _, row := range rows {
			if processed >= limit {
				break
			}
			strategy, err := retrieval.ParseIndexingStrategy(row.IndexingStrategy)
			if err != nil {
				continue
			}
			needsWiki := strategy.WikiEnabled && s.generator != nil && row.WikiAppliedEpoch < row.TargetEpoch
			needsGraph := strategy.GraphEnabled && s.relation != nil && row.RelationAppliedEpoch < row.TargetEpoch
			if !needsWiki && !needsGraph {
				continue
			}
			tenantCtx := tenantdb.WithTenant(ctx, row.TenantID)
			if row.LastChangeAt != nil {
				elapsed := now.Sub(*row.LastChangeAt)
				maxElapsed := elapsed
				if firstAt, ok := s.firstPendingChangeAt(tenantCtx, row.TenantID, row.KnowledgeBaseID); ok {
					if wait := now.Sub(firstAt); wait > maxElapsed {
						maxElapsed = wait
					}
				}
				if elapsed < s.batchQuiet && maxElapsed < s.batchMaxWait {
					continue
				}
			}
			var knowledgeBase models.KnowledgeBase
			if err := tenantdb.InTx(tenantCtx, s.db, row.TenantID, func(tx *gorm.DB) error {
				return tenantdb.MustScoped(tx, row.TenantID).
					Where("id = ?", row.KnowledgeBaseID).First(&knowledgeBase).Error
			}); err != nil {
				continue
			}
			packages, err := s.loadCurrentPackageMeta(tenantCtx, row.TenantID, row.KnowledgeBaseID)
			if err != nil || len(packages) == 0 {
				continue
			}
			processed++
			if needsWiki {
				created, err := s.scheduleProjection(tenantCtx, knowledgeBase, packages, ProjectionTypeWiki, s.generator.PromptVersion(), s.generator.Model(), true)
				if err != nil {
					return started, err
				}
				if created {
					started++
					s.metrics.Inc("projection_batch_scheduled_total", metrics.Labels("projection_type", ProjectionTypeWiki))
				}
			}
			if needsGraph {
				created, err := s.scheduleProjection(tenantCtx, knowledgeBase, packages, ProjectionTypeRelation, s.relation.PromptVersion(), s.relation.Model(), true)
				if err != nil {
					return started, err
				}
				if created {
					started++
					s.metrics.Inc("projection_batch_scheduled_total", metrics.Labels("projection_type", ProjectionTypeRelation))
				}
			}
		}
		if len(rows) < batchSize {
			break
		}
	}
	return started, nil
}

func (s *Service) firstPendingChangeAt(ctx context.Context, tenantID, knowledgeBaseID string) (time.Time, bool) {
	var row struct {
		CreatedAt time.Time
	}
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).
			Model(&models.ProjectionChange{}).
			Select("created_at").
			Where("knowledge_base_id = ? AND applied_at IS NULL", knowledgeBaseID).
			Order("created_at ASC, epoch ASC").
			Limit(1).
			Scan(&row).Error
	}); err != nil || row.CreatedAt.IsZero() {
		return time.Time{}, false
	}
	return row.CreatedAt, true
}
