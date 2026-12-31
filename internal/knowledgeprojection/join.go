package knowledgeprojection

import (
	"context"
	"errors"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/relationstore"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ComputeJoin is the ProjectionJoin rule as a pure function. Each enabled
// projection is evaluated independently: wiki and relation never block one
// another, but KNOWLEDGE_READY requires every enabled projection to describe
// the current evidence.
func ComputeJoin(wikiEnabled, graphEnabled bool, latestWiki, latestRelation *models.ProjectionRun, expectedWikiHash, expectedRelationHash string) string {
	if !wikiEnabled && !graphEnabled {
		return JoinEvidenceReady
	}
	if wikiEnabled && !projectionCurrent(latestWiki, expectedWikiHash) {
		return JoinKnowledgePartial
	}
	if graphEnabled && !projectionCurrent(latestRelation, expectedRelationHash) {
		return JoinKnowledgePartial
	}
	return JoinKnowledgeReady
}

func projectionCurrent(run *models.ProjectionRun, expectedHash string) bool {
	if run == nil {
		return false
	}
	return run.Status == readyStatusFor(run.ProjectionType) && run.SourceHash == expectedHash
}

// JoinStatus is the public port used to display the aggregated projection
// state. It never exposes internal rows: the caller only learns EVIDENCE_READY,
// KNOWLEDGE_READY or KNOWLEDGE_PARTIAL.
func (s *Service) JoinStatus(ctx context.Context, tenantID, knowledgeBaseID string) (string, error) {
	knowledgeBase, strategy, err := s.loadJoinScope(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return "", err
	}
	evaluation, err := s.evaluateJoin(ctx, knowledgeBase, strategy)
	if err != nil {
		return "", err
	}
	return evaluation.status, nil
}

// CapabilityStatus reports each projection independently so that a query is
// gated only by the capabilities it declares. A failed relation run must not
// fail a wiki-only or evidence-only query.
func (s *Service) CapabilityStatus(ctx context.Context, tenantID, knowledgeBaseID string) (retrieval.CapabilityStatus, error) {
	knowledgeBase, strategy, err := s.loadJoinScope(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return retrieval.CapabilityStatus{}, err
	}
	evaluation, err := s.evaluateJoin(ctx, knowledgeBase, strategy)
	if err != nil {
		return retrieval.CapabilityStatus{}, err
	}
	return retrieval.CapabilityStatus{WikiReady: evaluation.wikiReady, RelationReady: evaluation.relationReady}, nil
}

type joinEvaluation struct {
	status        string
	wikiReady     bool
	relationReady bool
}

func (s *Service) loadJoinScope(ctx context.Context, tenantID, knowledgeBaseID string) (models.KnowledgeBase, retrieval.IndexingStrategy, error) {
	knowledgeBase, err := s.loadKnowledgeBase(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return models.KnowledgeBase{}, retrieval.IndexingStrategy{}, err
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return models.KnowledgeBase{}, retrieval.IndexingStrategy{}, err
	}
	return knowledgeBase, strategy, nil
}

func (s *Service) joinStatus(ctx context.Context, knowledgeBase models.KnowledgeBase, strategy retrieval.IndexingStrategy) (string, error) {
	evaluation, err := s.evaluateJoin(ctx, knowledgeBase, strategy)
	if err != nil {
		return "", err
	}
	return evaluation.status, nil
}

// evaluateJoin computes the aggregate status once, together with the
// per-projection readiness the query gate needs. A disabled projection is
// reported ready so callers can gate only declared capabilities. Expected
// hashes come from the materialized state row; only a missing or stale row
// triggers a full package scan.
func (s *Service) evaluateJoin(ctx context.Context, knowledgeBase models.KnowledgeBase, strategy retrieval.IndexingStrategy) (joinEvaluation, error) {
	if !strategy.WikiEnabled && !strategy.GraphEnabled {
		return joinEvaluation{status: JoinEvidenceReady, wikiReady: true, relationReady: true}, nil
	}
	state, err := s.ensureProjectionState(ctx, knowledgeBase, strategy)
	if err != nil {
		return joinEvaluation{}, err
	}
	if state.InvalidatedAt != nil {
		// A delete or ACL change is not projected yet: no derived content may be
		// served until the rebuild catches up.
		return joinEvaluation{status: JoinKnowledgePartial, wikiReady: false, relationReady: false}, nil
	}
	evaluation := joinEvaluation{wikiReady: true, relationReady: true}
	var latestWiki, latestRelation *models.ProjectionRun
	if strategy.WikiEnabled {
		latestWiki, err = s.latestRun(ctx, knowledgeBase.TenantID, knowledgeBase.ID, ProjectionTypeWiki)
		if err != nil {
			return joinEvaluation{}, err
		}
		evaluation.wikiReady = projectionCurrent(latestWiki, state.WikiExpectedHash)
		if evaluation.wikiReady {
			activated, err := s.wikiProjectionActivated(ctx, knowledgeBase, state, latestWiki)
			if err != nil {
				return joinEvaluation{}, err
			}
			evaluation.wikiReady = activated
		}
	}
	if strategy.GraphEnabled {
		if s.relation != nil {
			latestRelation, err = s.latestRun(ctx, knowledgeBase.TenantID, knowledgeBase.ID, ProjectionTypeRelation)
			if err != nil {
				return joinEvaluation{}, err
			}
			evaluation.relationReady = projectionCurrent(latestRelation, state.RelationExpectedHash)
			if evaluation.relationReady && s.store != nil {
				activated, err := s.relationProjectionActivated(ctx, knowledgeBase, state, latestRelation)
				if err != nil {
					return joinEvaluation{}, err
				}
				evaluation.relationReady = activated
			}
		} else {
			evaluation.relationReady = false
		}
	}
	evaluation.status = ComputeJoin(strategy.WikiEnabled, strategy.GraphEnabled, latestWiki, latestRelation, state.WikiExpectedHash, state.RelationExpectedHash)
	if (strategy.WikiEnabled && !evaluation.wikiReady) || (strategy.GraphEnabled && !evaluation.relationReady) {
		evaluation.status = JoinKnowledgePartial
	}
	return evaluation, nil
}

// wikiProjectionActivated verifies that a finished wiki projection run has an
// ACTIVE generation rather than sitting in REVIEW or SUPERSEDED. Legacy
// fixtures that seed only ProjectionRun rows without any WikiGeneration records
// keep backward-compatible readiness.
func (s *Service) wikiProjectionActivated(ctx context.Context, knowledgeBase models.KnowledgeBase, state models.KnowledgeProjectionState, latestWiki *models.ProjectionRun) (bool, error) {
	if latestWiki == nil {
		return false, nil
	}
	var generation models.WikiGeneration
	err := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).
		Where("knowledge_base_id = ? AND projection_run_id = ?", knowledgeBase.ID, latestWiki.ID).
		Order("generation_no DESC, id DESC").First(&generation).Error
	if err == nil {
		return generation.Status == status.Active, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, err
	}
	var generationCount int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).
		Model(&models.WikiGeneration{}).
		Where("knowledge_base_id = ?", knowledgeBase.ID).
		Count(&generationCount).Error; err != nil {
		return false, err
	}
	if generationCount == 0 && state.ActiveWikiGenerationID == nil {
		return true, nil
	}
	if state.ActiveWikiGenerationID == nil {
		return false, nil
	}
	var active models.WikiGeneration
	err = tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).
		Where("knowledge_base_id = ? AND id = ? AND status = ?", knowledgeBase.ID, *state.ActiveWikiGenerationID, status.Active).
		First(&active).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return active.SourceHash == state.WikiExpectedHash, nil
}

// relationProjectionActivated verifies that a finished relation projection run
// has been approved into an ACTIVE graph snapshot matching the current ACL
// version (PENDING_REVIEW, REJECTED, STALE, and SUPERSEDED snapshots are not
// queryable and must not report KNOWLEDGE_READY).
func (s *Service) relationProjectionActivated(ctx context.Context, knowledgeBase models.KnowledgeBase, state models.KnowledgeProjectionState, latestRelation *models.ProjectionRun) (bool, error) {
	if latestRelation == nil {
		return false, nil
	}
	tenantCtx := tenantdb.WithTenant(ctx, knowledgeBase.TenantID)
	snapshot, err := s.store.SnapshotByRun(tenantCtx, latestRelation.ID)
	if err == nil {
		return snapshot.Status == models.GraphSnapshotActive && snapshot.ACLVersion == knowledgeBase.ACLVersion, nil
	}
	if !errors.Is(err, relationstore.ErrNotFound) {
		return false, err
	}
	active, err := s.store.ActiveSnapshot(tenantCtx, knowledgeBase.TenantID, knowledgeBase.ID, knowledgeBase.ACLVersion)
	if err != nil {
		return false, err
	}
	if active == nil {
		return false, nil
	}
	return active.SourceHash == state.RelationExpectedHash && active.ACLVersion == knowledgeBase.ACLVersion, nil
}

// ensureProjectionState returns a state row whose hashes match the current
// evidence, ACL and generator configuration. A stale row is refreshed with one
// package scan and written back; the common path is a single indexed read.
func (s *Service) ensureProjectionState(ctx context.Context, knowledgeBase models.KnowledgeBase, strategy retrieval.IndexingStrategy) (models.KnowledgeProjectionState, error) {
	state, found, err := s.loadProjectionState(ctx, knowledgeBase.TenantID, knowledgeBase.ID)
	if err != nil {
		return models.KnowledgeProjectionState{}, err
	}
	wikiPrompt, wikiModel, err := s.wikiConfiguration()
	if err != nil {
		return models.KnowledgeProjectionState{}, err
	}
	relationPrompt, relationModel := "", ""
	if s.relation != nil {
		relationPrompt, relationModel = s.relation.PromptVersion(), s.relation.Model()
	}
	if found && s.projectionStateCurrent(state, knowledgeBase, strategy, wikiPrompt, wikiModel, relationPrompt, relationModel) {
		changed, err := s.evidenceChangedSince(ctx, knowledgeBase, state.UpdatedAt)
		if err != nil {
			return models.KnowledgeProjectionState{}, err
		}
		if !changed {
			return state, nil
		}
	}

	packages, err := s.loadCurrentPackageMeta(ctx, knowledgeBase.TenantID, knowledgeBase.ID)
	if err != nil {
		return models.KnowledgeProjectionState{}, err
	}
	if !found {
		state = models.KnowledgeProjectionState{TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID}
	}
	// Package metadata was just loaded; always refresh all enabled expected hashes from
	// current evidence (and clear them when no packages remain) so a partial-state
	// refresh never stamps UpdatedAt over a stale hash from another projection.
	state.ACLVersion = knowledgeBase.ACLVersion
	state.WikiExpectedHash = ""
	state.RelationExpectedHash = ""
	if len(packages) > 0 {
		if strategy.WikiEnabled {
			state.WikiExpectedHash, _ = packageMetaSourceHash(packages, knowledgeBase.ACLVersion, wikiPrompt, wikiModel)
			state.WikiPromptVersion, state.WikiModel = wikiPrompt, wikiModel
		}
		if strategy.GraphEnabled && s.relation != nil {
			state.RelationExpectedHash = s.relationMetaSourceHash(packages, knowledgeBase.ACLVersion)
			state.RelationPromptVersion, state.RelationModel = relationPrompt, relationModel
		}
	}
	state.UpdatedAt = time.Now()
	if err := tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "knowledge_base_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"acl_version", "wiki_expected_hash", "wiki_prompt_version", "wiki_model",
				"relation_expected_hash", "relation_prompt_version", "relation_model", "updated_at",
			}),
		}).Create(&state).Error
	}); err != nil {
		return models.KnowledgeProjectionState{}, err
	}
	return state, nil
}

// evidenceChangedSince is a cheap safety net for a crash between publishing an
// EvidencePackage and invalidating the state row. It compares timestamps only;
// the expensive package load happens only when the state is actually stale.
func (s *Service) evidenceChangedSince(ctx context.Context, knowledgeBase models.KnowledgeBase, at time.Time) (bool, error) {
	var row struct{ UpdatedAt time.Time }
	if err := tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, knowledgeBase.TenantID).Table("evidence_packages").
			Select("updated_at").
			Where("knowledge_base_id = ? AND status = ?", knowledgeBase.ID, status.EvidenceReady).
			Order("updated_at DESC").Limit(1).Scan(&row).Error
	}); err != nil {
		return false, err
	}
	if row.UpdatedAt.IsZero() {
		return false, nil
	}
	return row.UpdatedAt.After(at), nil
}

func (s *Service) projectionStateCurrent(state models.KnowledgeProjectionState, knowledgeBase models.KnowledgeBase, strategy retrieval.IndexingStrategy, wikiPrompt, wikiModel, relationPrompt, relationModel string) bool {
	if state.ACLVersion != knowledgeBase.ACLVersion {
		return false
	}
	if strategy.WikiEnabled && (state.WikiExpectedHash == "" || state.WikiPromptVersion != wikiPrompt || state.WikiModel != wikiModel) {
		return false
	}
	if strategy.GraphEnabled && s.relation != nil && (state.RelationExpectedHash == "" || state.RelationPromptVersion != relationPrompt || state.RelationModel != relationModel) {
		return false
	}
	return true
}

func (s *Service) wikiConfiguration() (string, string, error) {
	if s.generator == nil {
		return "", "", nil
	}
	return s.generator.PromptVersion(), s.generator.Model(), nil
}

func (s *Service) loadProjectionState(ctx context.Context, tenantID, knowledgeBaseID string) (models.KnowledgeProjectionState, bool, error) {
	var state models.KnowledgeProjectionState
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id = ?", knowledgeBaseID).First(&state).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	return state, true, nil
}

// upsertWikiExpectedHash records the hash the next wiki run must match. It does
// not touch the relation columns or acl_version, so a concurrent relation
// trigger cannot overwrite them; a stale ACL is detected on the next read.
func (s *Service) upsertWikiExpectedHash(ctx context.Context, knowledgeBase models.KnowledgeBase, hash string) error {
	prompt, model := "", ""
	if s.generator != nil {
		prompt, model = s.generator.PromptVersion(), s.generator.Model()
	}
	state := models.KnowledgeProjectionState{
		TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID, ACLVersion: knowledgeBase.ACLVersion,
		WikiExpectedHash: hash, WikiPromptVersion: prompt, WikiModel: model, UpdatedAt: time.Now(),
	}
	return tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "knowledge_base_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"wiki_expected_hash", "wiki_prompt_version", "wiki_model", "updated_at"}),
		}).Create(&state).Error
	})
}

func (s *Service) upsertRelationExpectedHash(ctx context.Context, knowledgeBase models.KnowledgeBase, hash string) error {
	prompt, model := "", ""
	if s.relation != nil {
		prompt, model = s.relation.PromptVersion(), s.relation.Model()
	}
	state := models.KnowledgeProjectionState{
		TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID, ACLVersion: knowledgeBase.ACLVersion,
		RelationExpectedHash: hash, RelationPromptVersion: prompt, RelationModel: model, UpdatedAt: time.Now(),
	}
	return tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "tenant_id"}, {Name: "knowledge_base_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"relation_expected_hash", "relation_prompt_version", "relation_model", "updated_at"}),
		}).Create(&state).Error
	})
}

// InvalidateProjectionState drops the cached hashes so the next gated query
// recomputes them. Epoch counters and invalidation flags survive; only the
// source hashes are cleared.
func (s *Service) InvalidateProjectionState(ctx context.Context, tenantID, knowledgeBaseID string) error {
	now := time.Now()
	return tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.KnowledgeProjectionState{
			TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID, UpdatedAt: now,
		}).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, tenantID).Model(&models.KnowledgeProjectionState{}).
			Where("knowledge_base_id = ?", knowledgeBaseID).
			Updates(map[string]any{
				"wiki_expected_hash": "", "wiki_prompt_version": "", "wiki_model": "",
				"relation_expected_hash": "", "relation_prompt_version": "", "relation_model": "",
				"updated_at": now,
			}).Error
	})
}

func (s *Service) latestRun(ctx context.Context, tenantID, knowledgeBaseID, projectionType string) (*models.ProjectionRun, error) {
	var run models.ProjectionRun
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBaseID, projectionType).
			Order("created_at DESC, id DESC").First(&run).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &run, nil
}
