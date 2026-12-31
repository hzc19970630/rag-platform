package knowledgeprojection

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/evidencestore"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

type projectionTriggerSpec struct {
	projectionType string
	notEnabledMsg  string
	enabled        func(retrieval.IndexingStrategy) bool
	sourceHash     func(models.KnowledgeBase, []evidencestore.PackageMeta) string
	upsertExpected func(context.Context, models.KnowledgeBase, string) error
	promptVersion  func() string
	modelName      func() string
	readyStatus    string
	failedStatus   string
}

func (s *Service) wikiTriggerSpec() projectionTriggerSpec {
	return projectionTriggerSpec{
		projectionType: ProjectionTypeWiki,
		notEnabledMsg:  "wiki projection is not enabled",
		enabled:        func(st retrieval.IndexingStrategy) bool { return st.WikiEnabled },
		sourceHash: func(kb models.KnowledgeBase, pkgs []evidencestore.PackageMeta) string {
			hash, _ := packageMetaSourceHash(pkgs, kb.ACLVersion, s.generator.PromptVersion(), s.generator.Model())
			return hash
		},
		upsertExpected: s.upsertWikiExpectedHash,
		promptVersion:  func() string { return s.generator.PromptVersion() },
		modelName:      func() string { return s.generator.Model() },
		readyStatus:    ProjectionReady,
		failedStatus:   ProjectionFailed,
	}
}

func (s *Service) relationTriggerSpec() projectionTriggerSpec {
	return projectionTriggerSpec{
		projectionType: ProjectionTypeRelation,
		notEnabledMsg:  "relation projection is not enabled",
		enabled:        func(st retrieval.IndexingStrategy) bool { return st.GraphEnabled },
		sourceHash: func(kb models.KnowledgeBase, pkgs []evidencestore.PackageMeta) string {
			return s.relationMetaSourceHash(pkgs, kb.ACLVersion)
		},
		upsertExpected: s.upsertRelationExpectedHash,
		promptVersion:  func() string { return s.relation.PromptVersion() },
		modelName:      func() string { return s.relation.Model() },
		readyStatus:    RelationReady,
		failedStatus:   RelationFailed,
	}
}

// TriggerWiki is called by Pipeline A after it publishes an EvidencePackage.
// It coalesces triggers per knowledge base: a run projects every current
// package, so one live run is enough and parallel runs cannot race on pages.
func (s *Service) TriggerWiki(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string, aclVersion int64) error {
	_ = aclVersion
	return s.triggerProjection(ctx, tenantID, knowledgeBaseID, evidencePackageID, s.wikiTriggerSpec())
}

// RebuildKnowledgeBase is the internal lifecycle hook used after wiki is
// enabled on a knowledge base. It always creates a fresh run so existing pages
// are regenerated against the current evidence and prompt version.
func (s *Service) RebuildKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID string) (int, error) {
	return s.rebuildProjection(ctx, tenantID, knowledgeBaseID, s.wikiTriggerSpec())
}

// RebuildRelations regenerates the graph snapshot from current evidence. The
// previous ACTIVE snapshot stays queryable until the new one is reviewed and
// activated; rebuilding is not a silent publish.
func (s *Service) RebuildRelations(ctx context.Context, tenantID, knowledgeBaseID string) (int, error) {
	if s.relation == nil {
		return 0, fmt.Errorf("relation projection is not configured")
	}
	return s.rebuildProjection(ctx, tenantID, knowledgeBaseID, s.relationTriggerSpec())
}

// TriggerRelation is the Pipeline B relation entry point. It is independent of
// TriggerWiki so a wiki failure cannot suppress graph extraction and vice
// versa; both read the same immutable EvidencePackages.
func (s *Service) TriggerRelation(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string, aclVersion int64) error {
	if s.relation == nil {
		return nil
	}
	_ = aclVersion
	return s.triggerProjection(ctx, tenantID, knowledgeBaseID, evidencePackageID, s.relationTriggerSpec())
}

func (s *Service) triggerProjection(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string, spec projectionTriggerSpec) error {
	knowledgeBase, err := s.loadKnowledgeBase(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil || !spec.enabled(strategy) {
		return err
	}
	packages, err := s.loadCurrentPackageMeta(ctx, tenantID, knowledgeBaseID)
	if err != nil || len(packages) == 0 {
		return err
	}
	sourceHash := spec.sourceHash(knowledgeBase, packages)
	_ = spec.upsertExpected(ctx, knowledgeBase, sourceHash)

	var latest models.ProjectionRun
	lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBaseID, spec.projectionType).
		Order("created_at DESC, id DESC").First(&latest).Error
	if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return lookupErr
	}
	if lookupErr == nil {
		if isActiveProjectionStatus(spec.projectionType, latest.Status) {
			return nil
		}
		switch latest.Status {
		case spec.readyStatus:
			if latest.SourceHash == sourceHash && latest.PromptVersion == spec.promptVersion() && latest.Model == spec.modelName() {
				return nil
			}
		case spec.failedStatus:
			// A concurrent trigger may have claimed the retry first; that is the
			// intended coalescing outcome, not an ingestion failure.
			if err := s.resetRunForRetry(ctx, &latest); err != nil && !errors.Is(err, apperror.ErrConflict) {
				return err
			}
			return nil
		}
	}
	return s.createRunFor(ctx, knowledgeBase, spec.projectionType, evidencePackageID, sourceHash)
}

func (s *Service) rebuildProjection(ctx context.Context, tenantID, knowledgeBaseID string, spec projectionTriggerSpec) (int, error) {
	knowledgeBase, err := s.loadKnowledgeBase(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return 0, err
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return 0, err
	}
	if !spec.enabled(strategy) {
		return 0, fmt.Errorf("%s", spec.notEnabledMsg)
	}
	packages, err := s.loadCurrentPackageMeta(ctx, tenantID, knowledgeBaseID)
	if err != nil || len(packages) == 0 {
		return 0, err
	}
	var active models.ProjectionRun
	lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("knowledge_base_id = ? AND projection_type = ? AND status IN ?", knowledgeBaseID, spec.projectionType, activeStatusesFor(spec.projectionType)).
		First(&active).Error
	if lookupErr == nil {
		// Another rebuild already owns the single active slot; report coalesced
		// instead of pretending a new run was queued.
		return 0, nil
	}
	if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return 0, lookupErr
	}
	if err := s.clearGenerationCache(ctx, tenantID, knowledgeBaseID, spec.projectionType); err != nil {
		return 0, err
	}
	sourceHash := spec.sourceHash(knowledgeBase, packages)
	_ = spec.upsertExpected(ctx, knowledgeBase, sourceHash)
	last := packages[len(packages)-1]
	if err := s.createRunFor(ctx, knowledgeBase, spec.projectionType, last.ID, sourceHash); err != nil {
		return 0, err
	}
	return 1, nil
}

func isActiveProjectionStatus(projectionType, st string) bool {
	for _, active := range activeStatusesFor(projectionType) {
		if st == active {
			return true
		}
	}
	return false
}

func (s *Service) createRun(ctx context.Context, knowledgeBase models.KnowledgeBase, evidencePackageID, sourceHash string) error {
	return s.createRunFor(ctx, knowledgeBase, ProjectionTypeWiki, evidencePackageID, sourceHash)
}

func (s *Service) createRunFor(ctx context.Context, knowledgeBase models.KnowledgeBase, projectionType, evidencePackageID, sourceHash string) error {
	now := time.Now()
	activeStatuses := activeStatusesFor(projectionType)
	err := tenantdb.InTx(ctx, s.db, knowledgeBase.TenantID, func(tx *gorm.DB) error {
		return s.insertRunFor(ctx, tx, knowledgeBase, projectionType, evidencePackageID, sourceHash, now)
	})
	if err != nil {
		// A concurrent trigger may have won the one-active-run index. That is the
		// intended coalescing outcome, not a request failure.
		var active models.ProjectionRun
		if lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).Where("knowledge_base_id = ? AND projection_type = ? AND status IN ?", knowledgeBase.ID, projectionType,
			activeStatuses).First(&active).Error; lookupErr == nil {
			return nil
		}
		return fmt.Errorf("create %s projection run: %w", projectionType, err)
	}
	return nil
}

func activeStatusesFor(projectionType string) []string {
	if projectionType == ProjectionTypeRelation {
		return []string{RelationPending, RelationExtracting, RelationRetrying}
	}
	return []string{ProjectionPending, ProjectionRunning, ProjectionRetrying}
}

// insertRun creates one run, its first stage row and the durable outbox event.
// It takes a transaction so the caller can cancel a superseded run and create
// its replacement atomically.
func (s *Service) insertRun(ctx context.Context, tx *gorm.DB, knowledgeBase models.KnowledgeBase, evidencePackageID, sourceHash string, now time.Time) error {
	return s.insertRunFor(ctx, tx, knowledgeBase, ProjectionTypeWiki, evidencePackageID, sourceHash, now)
}

func (s *Service) insertRunFor(ctx context.Context, tx *gorm.DB, knowledgeBase models.KnowledgeBase, projectionType, evidencePackageID, sourceHash string, now time.Time) error {
	runID := stableID("prj", knowledgeBase.ID, projectionType, evidencePackageID, sourceHash, fmt.Sprint(now.UnixNano()))
	var state models.KnowledgeProjectionState
	if err := tenantdb.MustScoped(tx, knowledgeBase.TenantID).
		Where("knowledge_base_id = ?", knowledgeBase.ID).First(&state).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	baseEpoch := state.WikiAppliedEpoch
	if projectionType == ProjectionTypeRelation {
		baseEpoch = state.RelationAppliedEpoch
	}
	run := models.ProjectionRun{
		ID: runID, TenantID: knowledgeBase.TenantID, KnowledgeBaseID: knowledgeBase.ID,
		EvidencePackageID: evidencePackageID, ProjectionType: projectionType,
		Status: ProjectionPending, SourceHash: sourceHash, ACLVersion: knowledgeBase.ACLVersion,
		BaseEpoch: baseEpoch, TargetEpoch: state.TargetEpoch,
		CreatedAt: now, UpdatedAt: now,
	}
	if projectionType == ProjectionTypeRelation {
		if s.relation == nil {
			return fmt.Errorf("relation projection is not configured")
		}
		run.Status = RelationPending
		run.Model = s.relation.Model()
		run.PromptVersion = s.relation.PromptVersion()
	} else {
		run.Model = s.generator.Model()
		run.PromptVersion = s.generator.PromptVersion()
	}
	if err := tx.Create(&run).Error; err != nil {
		return err
	}
	stage := models.ProjectionStageRun{
		ProjectionRunID: run.ID, ProjectionType: projectionType, Stage: StageCollect,
		Status: StagePending, IdempotencyKey: run.ID + ":" + StageCollect, CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Create(&stage).Error; err != nil {
		return err
	}
	return reopenStage(ctx, tx, &run, StageCollect, 0)
}

func (s *Service) resetRunForRetry(ctx context.Context, run *models.ProjectionRun) error {
	now := time.Now()
	return tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		retryStatus := retryStatusFor(run.ProjectionType)
		// Claim the retry with a conditional update so two operators clicking at
		// the same time cannot both reset and re-enqueue the same units.
		claim := tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).
			Where("id = ? AND status = ?", run.ID, failedStatusFor(run.ProjectionType)).
			Updates(map[string]any{"status": retryStatus, "error_code": "", "error_message": "", "updated_at": now})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected == 0 {
			return fmt.Errorf("%w: only failed projection runs can be retried", apperror.ErrConflict)
		}
		run.Status = retryStatus
		run.ErrorCode, run.ErrorMessage = "", ""
		if run.ProjectionType == ProjectionTypeRelation {
			handled, err := s.resetRelationUnitsForRetry(ctx, tx, run, now)
			if err != nil {
				return err
			}
			if handled {
				return nil
			}
		}
		var stages []models.ProjectionStageRun
		if err := tx.Where("projection_run_id = ?", run.ID).Order("id").Find(&stages).Error; err != nil {
			return err
		}
		if len(stages) == 0 {
			return apperror.ErrConflict
		}
		retryStage := stages[0]
		for _, stage := range stages {
			if stage.Status != StageSucceeded {
				retryStage = stage
				break
			}
		}
		if err := tx.Model(&models.ProjectionStageRun{}).Where("projection_run_id = ? AND status <> ?", run.ID, StageSucceeded).Updates(map[string]any{
			"status": StagePending, "error_code": "", "error_message": "", "completed_at": nil, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		// An independent retry reopens the inbox as well: the original attempt may
		// have succeeded before the failure was recorded, and Asynq keeps the
		// completed task record. The next attempt number gives the enqueue a fresh
		// task id, and a non-SUCCEEDED inbox lets the worker claim it again.
		if err := pipeline.RequeueInbox(tx, run.ID+":"+retryStage.Stage, now); err != nil {
			return err
		}
		if err := reopenStage(ctx, tx, run, retryStage.Stage, retryStage.Attempts+1); err != nil {
			return err
		}
		return nil
	})
}

// InvalidateKnowledgeBase is called on ACL and configuration changes. It
// records an ACL change, cancels active runs and hides every derived page and
// snapshot immediately. Epoch counters are preserved; only the cached hashes
// are cleared so the rebuild recomputes them.
func (s *Service) InvalidateKnowledgeBase(ctx context.Context, tenantID, knowledgeBaseID, reason string) error {
	now := time.Now()
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&knowledgeBase, "id = ?", knowledgeBaseID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("load knowledge base for invalidation: %w", err)
	}
	// Graph invalidation runs before the wiki transaction: if it fails, the
	// caller still sees an error and no derived state is left queryable under
	// the old ACL. The two stores cannot share a transaction.
	if s.store != nil {
		if err := s.store.MarkStaleByKnowledgeBase(ctx, tenantID, knowledgeBaseID, now); err != nil {
			return fmt.Errorf("invalidate graph snapshots: %w", err)
		}
	}
	message := strings.TrimSpace(reason)
	if message == "" {
		message = "knowledge_base_changed"
	}
	key := fmt.Sprintf("acl:%s:%d", message, knowledgeBase.ACLVersion)
	var stalePageIDs []string
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID, Kind: projectionintent.KindACL,
			IdempotencyKey: key,
		}); err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).
			Where("tenant_id = ? AND knowledge_base_id = ? AND status <> ? AND status <> ?", tenantID, knowledgeBaseID, PageArchived, PageStale).
			Updates(map[string]any{"status": PageStale, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := tx.Raw(
			"SELECT DISTINCT wiki_page_id FROM knowledge_index_records WHERE tenant_id = ? AND knowledge_base_id = ?",
			tenantID, knowledgeBaseID,
		).Scan(&stalePageIDs).Error; err != nil {
			return err
		}
		if err := tx.Where("tenant_id = ? AND knowledge_base_id = ?", tenantID, knowledgeBaseID).Delete(&models.KnowledgeIndexRecord{}).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.KnowledgeProjectionState{}).
			Where("knowledge_base_id = ?", knowledgeBaseID).
			Updates(map[string]any{
				"acl_version": knowledgeBase.ACLVersion, "wiki_expected_hash": "", "relation_expected_hash": "",
				"wiki_prompt_version": "", "wiki_model": "", "relation_prompt_version": "", "relation_model": "",
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&models.ProjectionRun{}).
			Where("tenant_id = ? AND knowledge_base_id = ? AND status IN ?", tenantID, knowledgeBaseID,
				append(activeStatusesFor(ProjectionTypeWiki), activeStatusesFor(ProjectionTypeRelation)...)).
			Updates(map[string]any{"status": ProjectionCancelled, "error_code": "invalidated", "error_message": message, "updated_at": now}).Error
	}); err != nil {
		return err
	}
	s.deleteKnowledgeIndex(ctx, tenantID, stalePageIDs)
	return nil
}

// ScheduleMissing is the self-healing sweep. A trigger that failed before it
// created a run leaves no durable projection intent, so maintenance periodically
// compares the current evidence hash with the latest run and starts one when
// wiki is enabled. Failed runs are deliberately left to the operator retry path.
//
// The sweep pages by (updated_at, id) instead of always taking the first
// `limit` rows: otherwise a backlog larger than one page would starve every
// knowledge base past the first page forever. nextCursor is empty once the
// sweep is exhausted so the following call starts from the beginning again.
func (s *Service) ScheduleMissing(ctx context.Context, limit int, cursor string) (int, string, error) {
	if limit <= 0 {
		limit = 20
	}
	// SQLite renders JSON true as 1, PostgreSQL as 'true'; cast both to text so
	// the SQLite-backed tests exercise the real query.
	query := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "projection sweep: schedule missing projections across tenants").
		Where("CAST(indexing_strategy->>'wiki_enabled' AS TEXT) IN ('true', '1') OR CAST(indexing_strategy->>'graph_enabled' AS TEXT) IN ('true', '1')")
	position := cursor
	if position != "" {
		decoded, err := decodeProjectionCursor(position)
		if err != nil {
			return 0, "", err
		}
		query = query.Where("updated_at > ? OR (updated_at = ? AND id > ?)", decoded.UpdatedAt, decoded.UpdatedAt, decoded.ID)
	}
	var knowledgeBases []models.KnowledgeBase
	if err := query.Order("updated_at, id").Limit(limit).Find(&knowledgeBases).Error; err != nil {
		return 0, "", fmt.Errorf("list projection-enabled knowledge bases: %w", err)
	}
	started := 0
	for _, knowledgeBase := range knowledgeBases {
		strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
		if err != nil {
			continue
		}
		tenantCtx := tenantdb.WithTenant(ctx, knowledgeBase.TenantID)
		packages, err := s.loadCurrentPackageMeta(tenantCtx, knowledgeBase.TenantID, knowledgeBase.ID)
		if err != nil || len(packages) == 0 {
			continue
		}
		if strategy.WikiEnabled {
			created, err := s.scheduleProjection(tenantCtx, knowledgeBase, packages, ProjectionTypeWiki, s.generator.PromptVersion(), s.generator.Model(), false)
			if err != nil {
				return started, position, err
			}
			if created {
				started++
			}
		}
		if strategy.GraphEnabled && s.relation != nil {
			created, err := s.scheduleProjection(tenantCtx, knowledgeBase, packages, ProjectionTypeRelation, s.relation.PromptVersion(), s.relation.Model(), false)
			if err != nil {
				return started, position, err
			}
			if created {
				started++
			}
		}
	}
	nextCursor := ""
	if len(knowledgeBases) == limit {
		last := knowledgeBases[len(knowledgeBases)-1]
		nextCursor = encodeProjectionCursor(last.UpdatedAt, last.ID)
	}
	return started, nextCursor, nil
}

// projectionCursor is the keyset position of the missing-projection sweep.
type projectionCursor struct {
	UpdatedAt time.Time
	ID        string
}

func encodeProjectionCursor(updatedAt time.Time, id string) string {
	return fmt.Sprintf("%d-%s", updatedAt.UTC().UnixNano(), id)
}

func decodeProjectionCursor(raw string) (projectionCursor, error) {
	separator := strings.IndexByte(raw, '-')
	if separator <= 0 || separator == len(raw)-1 {
		return projectionCursor{}, fmt.Errorf("invalid projection sweep cursor")
	}
	nanos, err := strconv.ParseInt(raw[:separator], 10, 64)
	if err != nil {
		return projectionCursor{}, fmt.Errorf("invalid projection sweep cursor")
	}
	return projectionCursor{UpdatedAt: time.Unix(0, nanos).UTC(), ID: raw[separator+1:]}, nil
}

func (s *Service) scheduleProjection(ctx context.Context, knowledgeBase models.KnowledgeBase, packages []evidencestore.PackageMeta, projectionType, promptVersion, model string, batch bool) (bool, error) {
	var state models.KnowledgeProjectionState
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).
		Where("knowledge_base_id = ?", knowledgeBase.ID).First(&state).Error; err == nil {
		applied := state.WikiAppliedEpoch
		if projectionType == ProjectionTypeRelation {
			applied = state.RelationAppliedEpoch
		}
		if !batch && state.TargetEpoch > applied {
			// The batch scheduler owns pending epochs; the hash sweep must not
			// race it and create one run per tick.
			return false, nil
		}
	}
	sourceHash, err := packageMetaSourceHash(packages, knowledgeBase.ACLVersion, promptVersion, model)
	if err != nil {
		return false, nil
	}
	if projectionType == ProjectionTypeRelation {
		_ = s.upsertRelationExpectedHash(ctx, knowledgeBase, sourceHash)
	} else {
		_ = s.upsertWikiExpectedHash(ctx, knowledgeBase, sourceHash)
	}
	var latest models.ProjectionRun
	lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), knowledgeBase.TenantID).Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBase.ID, projectionType).
		Order("created_at DESC, id DESC").First(&latest).Error
	if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if lookupErr == nil {
		for _, status := range activeStatusesFor(projectionType) {
			if latest.Status == status {
				return false, nil
			}
		}
		if latest.Status == failedStatusFor(projectionType) {
			return false, nil
		}
		if latest.Status == readyStatusFor(projectionType) &&
			latest.SourceHash == sourceHash && latest.PromptVersion == promptVersion && latest.Model == model &&
			latest.ACLVersion == knowledgeBase.ACLVersion {
			return false, nil
		}
	}
	last := packages[len(packages)-1]
	if err := s.createRunFor(ctx, knowledgeBase, projectionType, last.ID, sourceHash); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) Status(ctx context.Context, principal authz.Principal, knowledgeBaseID string) (ProjectionStatus, error) {
	if _, err := s.authorize(ctx, principal, knowledgeBaseID, "read"); err != nil {
		return ProjectionStatus{}, err
	}
	knowledgeBase, err := s.loadKnowledgeBase(ctx, principal.TenantID, knowledgeBaseID)
	if err != nil {
		return ProjectionStatus{}, apperror.ErrNotFound
	}
	strategy, err := retrieval.ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
	if err != nil {
		return ProjectionStatus{}, err
	}
	var runs []models.ProjectionRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBaseID, ProjectionTypeWiki).
		Order("created_at DESC, id DESC").Limit(20).Find(&runs).Error; err != nil {
		return ProjectionStatus{}, err
	}
	var relationRuns []models.ProjectionRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBaseID, ProjectionTypeRelation).
		Order("created_at DESC, id DESC").Limit(20).Find(&relationRuns).Error; err != nil {
		return ProjectionStatus{}, err
	}
	counts, err := s.pageCounts(ctx, principal.TenantID, knowledgeBaseID)
	if err != nil {
		return ProjectionStatus{}, err
	}
	graph, err := s.graphCounts(ctx, principal.TenantID, knowledgeBaseID)
	if err != nil {
		return ProjectionStatus{}, err
	}
	joinStatus, err := s.joinStatus(ctx, knowledgeBase, strategy)
	if err != nil {
		return ProjectionStatus{}, err
	}
	state, err := s.ensureProjectionState(ctx, knowledgeBase, strategy)
	if err != nil {
		return ProjectionStatus{}, err
	}
	var pendingChanges int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Model(&models.ProjectionChange{}).
		Where("knowledge_base_id = ? AND applied_at IS NULL", knowledgeBaseID).Count(&pendingChanges).Error; err != nil {
		return ProjectionStatus{}, err
	}
	status := ProjectionStatus{
		KnowledgeBaseID: knowledgeBaseID, JoinStatus: joinStatus,
		WikiEnabled: strategy.WikiEnabled, GraphEnabled: strategy.GraphEnabled,
		Runs: runs, RelationRuns: relationRuns, Pages: counts, Graph: graph,
		TargetEpoch: state.TargetEpoch, WikiAppliedEpoch: state.WikiAppliedEpoch,
		RelationAppliedEpoch: state.RelationAppliedEpoch, PendingChanges: pendingChanges,
		Invalidated: state.InvalidatedAt != nil,
	}
	if state.ActiveWikiGenerationID != nil {
		status.ActiveWikiGeneration = *state.ActiveWikiGenerationID
	}
	return status, nil
}

func (s *Service) ListRuns(ctx context.Context, principal authz.Principal, knowledgeBaseID string, limit int) ([]models.ProjectionRun, error) {
	if _, err := s.authorize(ctx, principal, knowledgeBaseID, "read"); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var runs []models.ProjectionRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ? AND projection_type = ?", knowledgeBaseID, ProjectionTypeWiki).
		Order("created_at DESC, id DESC").Limit(limit).Find(&runs).Error; err != nil {
		return nil, err
	}
	return runs, nil
}

func (s *Service) GetRun(ctx context.Context, principal authz.Principal, runID string) (RunDetail, error) {
	var run models.ProjectionRun
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).First(&run, "id = ?", runID).Error
	}); err != nil {
		return RunDetail{}, apperror.ErrNotFound
	}
	if _, err := s.authorize(ctx, principal, run.KnowledgeBaseID, "read"); err != nil {
		return RunDetail{}, err
	}
	var stages []models.ProjectionStageRun
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.SetContext(tx, principal.TenantID); err != nil {
			return err
		}
		return tx.Where("projection_run_id = ?", run.ID).Order("id").Find(&stages).Error
	}); err != nil {
		return RunDetail{}, err
	}
	return RunDetail{Run: run, Stages: stages}, nil
}

func (s *Service) Retry(ctx context.Context, principal authz.Principal, runID string) (models.ProjectionRun, error) {
	if principal.CredentialType == "api_key" {
		return models.ProjectionRun{}, apperror.ErrForbidden
	}
	var run models.ProjectionRun
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).First(&run, "id = ?", runID).Error
	}); err != nil {
		return models.ProjectionRun{}, apperror.ErrNotFound
	}
	if _, err := s.authorize(ctx, principal, run.KnowledgeBaseID, "write"); err != nil {
		return models.ProjectionRun{}, err
	}
	if run.Status != failedStatusFor(run.ProjectionType) {
		return models.ProjectionRun{}, fmt.Errorf("%w: only failed projection runs can be retried", apperror.ErrConflict)
	}
	if err := s.resetRunForRetry(ctx, &run); err != nil {
		return models.ProjectionRun{}, err
	}
	action := "wiki_retry"
	resourceType := "wiki_page"
	if run.ProjectionType == ProjectionTypeRelation {
		action = "graph_retry"
		resourceType = "graph_run"
	}
	s.recordAuditResource(ctx, principal, run.KnowledgeBaseID, resourceType, run.ID, action)
	return run, nil
}

// Cancel stops an active projection run. Finished units and pages stay; queued
// tasks see the cancelled run and acknowledge without producing more work.
func (s *Service) Cancel(ctx context.Context, principal authz.Principal, runID string) (models.ProjectionRun, error) {
	if principal.CredentialType == "api_key" {
		return models.ProjectionRun{}, apperror.ErrForbidden
	}
	var run models.ProjectionRun
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).First(&run, "id = ?", runID).Error
	}); err != nil {
		return models.ProjectionRun{}, apperror.ErrNotFound
	}
	if _, err := s.authorize(ctx, principal, run.KnowledgeBaseID, "write"); err != nil {
		return models.ProjectionRun{}, err
	}
	if run.Status == ProjectionCancelled {
		return run, nil
	}
	active := false
	for _, candidate := range activeStatusesFor(run.ProjectionType) {
		if run.Status == candidate {
			active = true
			break
		}
	}
	if !active {
		return models.ProjectionRun{}, fmt.Errorf("%w: only an active projection run can be cancelled", apperror.ErrConflict)
	}
	now := time.Now()
	err := tenantdb.InTx(ctx, s.db, run.TenantID, func(tx *gorm.DB) error {
		result := tenantdb.MustScoped(tx, run.TenantID).Model(&models.ProjectionRun{}).
			Where("id = ? AND status = ?", run.ID, run.Status).Updates(map[string]any{
			"status": ProjectionCancelled, "error_code": "cancelled_by_operator",
			"error_message": "projection run cancelled by an operator",
			"completed_at":  &now, "updated_at": now,
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return apperror.ErrConflict
		}
		if err := tenantdb.SetContext(tx, run.TenantID); err != nil {
			return err
		}
		if err := tx.Model(&models.ProjectionStageRun{}).
			Where("projection_run_id = ? AND status NOT IN ?", run.ID, []string{StageSucceeded, StageFailed, ProjectionCancelled}).
			Updates(map[string]any{
				"status": ProjectionCancelled, "error_code": "cancelled",
				"error_message": "run cancelled", "updated_at": now,
			}).Error; err != nil {
			return err
		}
		if run.ProjectionType != ProjectionTypeRelation {
			return nil
		}
		return tx.Model(&models.ProjectionUnit{}).
			Where("projection_run_id = ? AND status <> ?", run.ID, StageSucceeded).
			Updates(map[string]any{
				"status": ProjectionCancelled, "error_code": "cancelled",
				"error_message": "run cancelled", "updated_at": now,
			}).Error
	})
	if err != nil {
		return models.ProjectionRun{}, err
	}
	run.Status = ProjectionCancelled
	run.ErrorCode = "cancelled_by_operator"
	run.ErrorMessage = "projection run cancelled by an operator"
	run.CompletedAt = &now
	action := "wiki_cancel"
	resourceType := "wiki_page"
	if run.ProjectionType == ProjectionTypeRelation {
		action = "graph_cancel"
		resourceType = "graph_run"
	}
	s.recordAuditResource(ctx, principal, run.KnowledgeBaseID, resourceType, run.ID, action)
	return run, nil
}

// Reconcile is the worker maintenance sweep. It stales pages and graph
// snapshots whose sources or ACL are no longer current, and closes units whose
// run can never finish them. It never touches Pipeline A.
func (s *Service) Reconcile(ctx context.Context) (int, error) {
	wikiCount, err := s.reconcileWiki(ctx)
	if err != nil {
		return wikiCount, err
	}
	graphCount, err := s.reconcileGraph(ctx)
	if err != nil {
		return wikiCount + graphCount, err
	}
	unitCount, err := s.reconcileUnits(ctx)
	return wikiCount + graphCount + unitCount, err
}

// terminalRunStatuses can never finish another unit. Wiki runs carry no units
// today; they are listed so a future unit-bearing run type cannot regress.
var terminalRunStatuses = []string{
	ProjectionReady, ProjectionFailed, RelationReady, RelationFailed,
	ProjectionCancelled, ProjectionSuperseded,
}

const defaultStuckUnitTimeout = 15 * time.Minute

func (s *Service) stuckUnitTimeout() time.Duration {
	timeout := s.unitTimeout
	if timeout <= 0 {
		timeout = s.timeout
	}
	if timeout > 0 {
		stuck := timeout * 2
		if s.leaseTTL > 0 && s.leaseTTL*2 > stuck {
			stuck = s.leaseTTL * 2
		}
		return stuck
	}
	if s.leaseTTL > 0 {
		return s.leaseTTL * 2
	}
	return defaultStuckUnitTimeout
}

// reconcileUnits closes units of terminal runs that are still PROCESSING and
// recovers stuck PROCESSING units whose lease/update timestamp exceeded
// stuckUnitTimeout even while the parent run is still active (EXTRACTING), so
// a crashed worker can never leave a relation projection run hanging forever.
func (s *Service) reconcileUnits(ctx context.Context) (int, error) {
	now := time.Now().UTC()
	maint := s.maintDB()
	terminal := tenantdb.Unscoped(maint.WithContext(ctx), "projection reconcile: terminal runs across tenants").
		Model(&models.ProjectionRun{}).Select("id").Where("status IN ?", terminalRunStatuses)
	result := tenantdb.Unscoped(maint.WithContext(ctx), "projection reconcile: close units of terminal runs across tenants").
		Model(&models.ProjectionUnit{}).
		Where("status = ?", StageProcessing).
		Where("projection_run_id IN (?)", terminal).
		Updates(map[string]any{
			"status": StageCancelled, "error_code": "run_terminal",
			"error_message": "projection run reached a terminal state before this unit finished",
			"completed_at":  &now, "updated_at": now,
		})
	if result.Error != nil {
		return 0, result.Error
	}
	closed := int(result.RowsAffected)

	// Recover stuck PROCESSING units belonging to still-active runs whose
	// updated_at crossed stuckUnitTimeout and which do not hold an active inbox lease.
	cutoff := now.Add(-s.stuckUnitTimeout())
	activeRunStatuses := []string{RelationPending, RelationExtracting, RelationRetrying}
	hasInboxTable := s.db.Migrator().HasTable(&models.TaskInbox{})
	type stuckUnitRow struct {
		UnitID          string `gorm:"column:unit_id"`
		ProjectionRunID string `gorm:"column:projection_run_id"`
		TenantID        string `gorm:"column:tenant_id"`
	}
	q := tenantdb.Unscoped(maint.WithContext(ctx), "projection reconcile: find stuck processing units across tenants").
		Table("projection_units u").
		Select("u.id AS unit_id, u.projection_run_id, r.tenant_id").
		Joins("JOIN projection_runs r ON r.id = u.projection_run_id").
		Where("u.status = ? AND u.updated_at < ? AND r.status IN ?", StageProcessing, cutoff, activeRunStatuses)
	if hasInboxTable {
		q = q.Where("NOT EXISTS (SELECT 1 FROM task_inbox ti WHERE ti.idempotency_key = u.id AND ti.status = ? AND ti.lease_until IS NOT NULL AND ti.lease_until > ?)", inboxProcessing, now)
	}
	var stuck []stuckUnitRow
	if err := q.Scan(&stuck).Error; err != nil {
		return closed, err
	}
	const stuckCode = "unit_lease_expired"
	const stuckMsg = "projection unit exceeded processing timeout while worker was lost"
	for _, item := range stuck {
		var recovered bool
		if err := tenantdb.InTx(ctx, s.db, item.TenantID, func(tx *gorm.DB) error {
			if err := tenantdb.SetContext(tx, item.TenantID); err != nil {
				return err
			}
			upd := tx.Model(&models.ProjectionUnit{}).
				Where("id = ? AND status = ? AND updated_at < ?", item.UnitID, StageProcessing, cutoff).
				Updates(map[string]any{
					"status": StageFailed, "error_code": stuckCode,
					"error_message": stuckMsg, "updated_at": now,
				})
			if upd.Error != nil {
				return upd.Error
			}
			if upd.RowsAffected == 0 {
				return nil
			}
			recovered = true
			var run models.ProjectionRun
			if err := tenantdb.MustScoped(tx, item.TenantID).First(&run, "id = ?", item.ProjectionRunID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
			if _, _, _, err := refreshRelationUnitCounts(tx, &run); err != nil {
				return err
			}
			_ = markStageRun(tx, item.TenantID, run.ID+":"+StageExtract, StageFailed, stuckCode, stuckMsg, now)
			if err := tenantdb.MustScoped(tx, item.TenantID).Model(&models.ProjectionRun{}).
				Where("id = ? AND status IN ?", run.ID, activeRunStatuses).
				Updates(map[string]any{
					"status": RelationFailed, "error_code": stuckCode,
					"error_message": stuckMsg, "updated_at": now,
				}).Error; err != nil {
				return err
			}
			if hasInboxTable {
				return pipeline.FailProcessingInbox(ctx, tx, item.UnitID, stuckMsg)
			}
			return nil
		}); err != nil {
			return closed, err
		}
		if recovered {
			closed++
		}
	}
	return closed, nil
}

func (s *Service) reconcileWiki(ctx context.Context) (int, error) {
	now := time.Now()
	type staleWikiRow struct {
		ID       string `gorm:"column:id"`
		TenantID string `gorm:"column:tenant_id"`
	}
	var staleRows []staleWikiRow
	maint := s.maintDB()
	if err := tenantdb.Unscoped(maint.WithContext(ctx), "projection reconcile: stale wiki pages across tenants").Table("wiki_pages p").
		Select("p.id, p.tenant_id").
		Where("p.status IN ?", []string{PagePublished, PageReviewRequired, PageDraft}).
		Where(`p.acl_version <> (SELECT kb.acl_version FROM knowledge_bases kb WHERE kb.id = p.knowledge_base_id)
		    OR EXISTS (
		        SELECT 1 FROM wiki_page_versions v
		        JOIN wiki_page_sources s ON s.wiki_page_version_id = v.id
		        LEFT JOIN documents d ON d.id = s.document_id
		        LEFT JOIN document_versions dv ON dv.id = s.document_version_id
		        WHERE v.id = COALESCE(p.published_version_id, p.current_version_id)
		          AND (d.id IS NULL OR d.deleted_at IS NOT NULL OR d.latest_version_id <> s.document_version_id
		               OR dv.status <> ?)
		    )`, status.EvidenceReady).Scan(&staleRows).Error; err != nil {
		return 0, err
	}
	if len(staleRows) == 0 {
		return 0, nil
	}
	staleIDs := make([]string, 0, len(staleRows))
	byTenant := make(map[string][]string)
	for _, row := range staleRows {
		staleIDs = append(staleIDs, row.ID)
		byTenant[row.TenantID] = append(byTenant[row.TenantID], row.ID)
	}
	err := tenantdb.Unscoped(maint.WithContext(ctx), "projection reconcile: mark stale wiki pages across tenants").Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.WikiPage{}).Where("id IN ?", staleIDs).Updates(map[string]any{"status": PageStale, "updated_at": now}).Error; err != nil {
			return err
		}
		return tx.Where("wiki_page_id IN ?", staleIDs).Delete(&models.KnowledgeIndexRecord{}).Error
	})
	if err != nil {
		return len(staleIDs), err
	}
	for tenantID, pageIDs := range byTenant {
		s.deleteKnowledgeIndex(ctx, tenantID, pageIDs)
	}
	return len(staleIDs), nil
}

// reconcileGraph enforces the same invariants at snapshot level: a pending or
// active snapshot whose ACL or any relation source drifted becomes STALE and
// therefore stops answering queries.
func (s *Service) reconcileGraph(ctx context.Context) (int, error) {
	if s.store == nil {
		return 0, nil
	}
	staleIDs, err := s.store.StaleSnapshotIDs(ctx)
	if err != nil {
		return 0, err
	}
	if len(staleIDs) == 0 {
		return 0, nil
	}
	if err := s.store.MarkStale(ctx, staleIDs, time.Now()); err != nil {
		return 0, err
	}
	return len(staleIDs), nil
}
