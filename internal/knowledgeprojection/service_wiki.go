package knowledgeprojection

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/vecutil"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

func (s *Service) pageCounts(ctx context.Context, tenantID, knowledgeBaseID string) (PageCounts, error) {
	var counts PageCounts
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).Where("knowledge_base_id = ?", knowledgeBaseID).Count(&counts.Total).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).Where("knowledge_base_id = ? AND status = ?", knowledgeBaseID, PagePublished).Count(&counts.Published).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).Where("knowledge_base_id = ? AND status = ?", knowledgeBaseID, PageReviewRequired).Count(&counts.PendingReview).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).Where("knowledge_base_id = ? AND status = ?", knowledgeBaseID, PageStale).Count(&counts.Stale).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, tenantID).Model(&models.KnowledgeIndexRecord{}).Where("knowledge_base_id = ? AND status = ?", knowledgeBaseID, IndexActive).Count(&counts.Indexed).Error
	})
	return counts, err
}

func (s *Service) ListPages(ctx context.Context, principal authz.Principal, knowledgeBaseID string) ([]PageSummary, error) {
	scope, err := s.authorize(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return nil, err
	}
	var pages []models.WikiPage
	versions := map[string]models.WikiPageVersion{}
	activeVersionByPage := map[string]string{}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("knowledge_base_id = ? AND status <> ?", knowledgeBaseID, PageStale).
			Order("page_type, title").Find(&pages).Error; err != nil {
			return err
		}
		ids := make([]string, 0, len(pages)*2)
		activeVersionByPage = make(map[string]string, len(pages))
		for _, page := range pages {
			if page.CurrentVersionID != nil {
				ids = append(ids, *page.CurrentVersionID)
			}
			if page.PublishedVersionID != nil {
				ids = append(ids, *page.PublishedVersionID)
				activeVersionByPage[page.ID] = *page.PublishedVersionID
			} else if page.CurrentVersionID != nil {
				activeVersionByPage[page.ID] = *page.CurrentVersionID
			}
		}
		if len(ids) > 0 {
			var rows []models.WikiPageVersion
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id IN ?", ids).Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				versions[row.ID] = row
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var versionReadable map[string]bool
	if scopeRestrictedForKB(scope, knowledgeBaseID) && len(pages) > 0 {
		activeIDs := make([]string, 0, len(activeVersionByPage))
		for _, versionID := range activeVersionByPage {
			activeIDs = append(activeIDs, versionID)
		}
		var err error
		versionReadable, err = s.readableWikiVersions(ctx, scope, activeIDs)
		if err != nil {
			return nil, err
		}
	}
	result := make([]PageSummary, 0, len(pages))
	for _, page := range pages {
		if versionReadable != nil {
			activeID := activeVersionByPage[page.ID]
			if activeID == "" || !versionReadable[activeID] {
				continue
			}
		}
		summary := PageSummary{Page: page}
		if page.CurrentVersionID != nil {
			if version, ok := versions[*page.CurrentVersionID]; ok {
				summary.CurrentVersion = &version
			}
		}
		if page.PublishedVersionID != nil {
			if version, ok := versions[*page.PublishedVersionID]; ok {
				summary.PublishedVersion = &version
			}
		}
		result = append(result, summary)
	}
	return result, nil
}

func (s *Service) GetPage(ctx context.Context, principal authz.Principal, pageID string) (PageDetail, error) {
	var page models.WikiPage
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).First(&page, "id = ?", pageID).Error
	}); err != nil {
		return PageDetail{}, apperror.ErrNotFound
	}
	scope, err := s.authorize(ctx, principal, page.KnowledgeBaseID, "read")
	if err != nil {
		return PageDetail{}, err
	}
	if page.Status == PageStale {
		return PageDetail{}, apperror.ErrNotFound
	}
	versionID := page.CurrentVersionID
	if page.PublishedVersionID != nil {
		versionID = page.PublishedVersionID
	}
	restricted := scopeRestrictedForKB(scope, page.KnowledgeBaseID)
	detail := PageDetail{Page: page}
	if versionID == nil {
		if restricted {
			return PageDetail{}, apperror.ErrForbidden
		}
		return detail, nil
	}
	var version models.WikiPageVersion
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).First(&version, "id = ?", *versionID).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Where("wiki_page_version_id = ?", version.ID).Order("id").Find(&detail.Sources).Error
	}); err != nil {
		return PageDetail{}, err
	}
	detail.Version = &version
	if err := json.Unmarshal([]byte(version.Blocks), &detail.Blocks); err != nil {
		return PageDetail{}, fmt.Errorf("decode wiki blocks: %w", err)
	}
	if restricted {
		ok, err := s.sourcesReadable(ctx, scope, detail.Sources)
		if err != nil {
			return PageDetail{}, err
		}
		if !ok {
			return PageDetail{}, apperror.ErrForbidden
		}
	}
	return detail, nil
}

func (s *Service) ListVersions(ctx context.Context, principal authz.Principal, pageID string) ([]models.WikiPageVersion, error) {
	var page models.WikiPage
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).First(&page, "id = ?", pageID).Error
	}); err != nil {
		return nil, apperror.ErrNotFound
	}
	scope, err := s.authorize(ctx, principal, page.KnowledgeBaseID, "read")
	if err != nil {
		return nil, err
	}
	var versions []models.WikiPageVersion
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).Where("wiki_page_id = ?", pageID).Order("version DESC").Find(&versions).Error
	}); err != nil {
		return nil, err
	}
	if scopeRestrictedForKB(scope, page.KnowledgeBaseID) && len(versions) > 0 {
		ids := make([]string, 0, len(versions))
		for _, version := range versions {
			ids = append(ids, version.ID)
		}
		readable, err := s.readableWikiVersions(ctx, scope, ids)
		if err != nil {
			return nil, err
		}
		filtered := make([]models.WikiPageVersion, 0, len(versions))
		for _, version := range versions {
			if readable[version.ID] {
				filtered = append(filtered, version)
			}
		}
		if len(filtered) == 0 {
			return nil, apperror.ErrForbidden
		}
		return filtered, nil
	}
	return versions, nil
}

func scopeRestrictedForKB(scope authz.AuthorizationScope, knowledgeBaseID string) bool {
	if _, restricted := scope.FolderScopes[knowledgeBaseID]; restricted {
		return true
	}
	return scope.HasSourceACLRestriction([]string{knowledgeBaseID})
}

func (s *Service) sourcesReadable(ctx context.Context, scope authz.AuthorizationScope, sources []models.WikiPageSource) (bool, error) {
	if len(sources) == 0 {
		return false, nil
	}
	refs := make([]authz.ResourceRef, 0, len(sources))
	for _, source := range sources {
		refs = append(refs, authz.ResourceRef{
			TenantID:        scope.TenantID,
			KnowledgeBaseID: source.KnowledgeBaseID,
			ResourceID:      source.ChunkID,
			ResourceType:    "chunk",
		})
	}
	readable, err := s.authz.FilterReadable(ctx, scope, refs)
	if err != nil {
		return false, err
	}
	return len(readable) == len(refs), nil
}

func (s *Service) readableWikiVersions(ctx context.Context, scope authz.AuthorizationScope, versionIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(versionIDs))
	if len(versionIDs) == 0 {
		return result, nil
	}
	var sources []models.WikiPageSource
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), scope.TenantID).
		Where("wiki_page_version_id IN ?", versionIDs).
		Order("wiki_page_version_id, chunk_id").
		Find(&sources).Error; err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return result, nil
	}
	refs := make([]authz.ResourceRef, 0, len(sources))
	seenChunk := make(map[string]bool, len(sources))
	sourcesByVersion := make(map[string][]models.WikiPageSource, len(versionIDs))
	for _, source := range sources {
		sourcesByVersion[source.WikiPageVersionID] = append(sourcesByVersion[source.WikiPageVersionID], source)
		if !seenChunk[source.ChunkID] {
			seenChunk[source.ChunkID] = true
			refs = append(refs, authz.ResourceRef{
				TenantID:        scope.TenantID,
				KnowledgeBaseID: source.KnowledgeBaseID,
				ResourceID:      source.ChunkID,
				ResourceType:    "chunk",
			})
		}
	}
	allowedRefs, err := s.authz.FilterReadable(ctx, scope, refs)
	if err != nil {
		return nil, err
	}
	allowedChunks := make(map[string]bool, len(allowedRefs))
	for _, ref := range allowedRefs {
		allowedChunks[ref.ResourceID] = true
	}
	for versionID, versionSources := range sourcesByVersion {
		allOK := len(versionSources) > 0
		for _, source := range versionSources {
			if !allowedChunks[source.ChunkID] {
				allOK = false
				break
			}
		}
		result[versionID] = allOK
	}
	return result, nil
}

func (s *Service) Review(ctx context.Context, principal authz.Principal, pageID, versionID string, input ReviewInput) (models.WikiPageVersion, error) {
	action := strings.ToLower(strings.TrimSpace(input.Action))
	if action != "approve" && action != "reject" {
		return models.WikiPageVersion{}, apperror.Invalidf("unsupported review action %q", input.Action)
	}
	page, version, err := s.loadPageVersion(ctx, principal.TenantID, pageID, versionID)
	if err != nil {
		return models.WikiPageVersion{}, err
	}
	if _, err := s.requireReviewer(ctx, principal, page.KnowledgeBaseID); err != nil {
		return models.WikiPageVersion{}, err
	}
	if version.ReviewStatus != ReviewPending {
		return models.WikiPageVersion{}, fmt.Errorf("%w: only pending versions can be reviewed", apperror.ErrConflict)
	}
	status := ReviewApproved
	if action == "reject" {
		status = ReviewRejected
	}
	now := time.Now()
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.WikiPageVersion{}).Where("id = ?", version.ID).Updates(map[string]any{
			"review_status": status, "review_note": input.Note, "reviewed_by": principal.SubjectID,
			"reviewed_at": &now,
		}).Error; err != nil {
			return err
		}
		pageStatus := PageDraft
		if page.PublishedVersionID != nil {
			pageStatus = PagePublished
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.WikiPage{}).Where("id = ?", page.ID).Updates(map[string]any{"status": pageStatus, "updated_at": now}).Error
	})
	if err != nil {
		return models.WikiPageVersion{}, err
	}
	version.ReviewStatus = status
	version.ReviewNote = input.Note
	version.ReviewedBy = principal.SubjectID
	version.ReviewedAt = &now
	if err := s.completeGenerationReview(ctx, principal.TenantID, page.KnowledgeBaseID, version.ID); err != nil {
		return models.WikiPageVersion{}, err
	}
	s.recordAudit(ctx, principal, page.KnowledgeBaseID, page.ID, "wiki_review_"+status)
	return version, nil
}

func (s *Service) Publish(ctx context.Context, principal authz.Principal, pageID, versionID string) (models.WikiPage, error) {
	page, version, err := s.loadPageVersion(ctx, principal.TenantID, pageID, versionID)
	if err != nil {
		return models.WikiPage{}, err
	}
	if _, err := s.requireReviewer(ctx, principal, page.KnowledgeBaseID); err != nil {
		return models.WikiPage{}, err
	}
	if version.ReviewStatus != ReviewApproved {
		return models.WikiPage{}, fmt.Errorf("%w: only approved versions can be published", apperror.ErrConflict)
	}
	var waitForGeneration bool
	_ = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var mapping models.WikiGenerationPage
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("wiki_page_version_id = ?", version.ID).First(&mapping).Error; err == nil {
			var generation models.WikiGeneration
			if err := tenantdb.MustScoped(tx, principal.TenantID).First(&generation, "id = ?", mapping.GenerationID).Error; err == nil && generation.Status != status.Active {
				waitForGeneration = true
			}
		}
		return nil
	})
	if waitForGeneration {
		return models.WikiPage{}, fmt.Errorf("%w: wait for the whole generation to activate", apperror.ErrConflict)
	}
	return s.publishVersion(ctx, principal, page, version, "wiki_publish")
}

func (s *Service) Rollback(ctx context.Context, principal authz.Principal, pageID string, input RollbackInput) (models.WikiPage, error) {
	page, version, err := s.loadPageVersion(ctx, principal.TenantID, pageID, input.VersionID)
	if err != nil {
		return models.WikiPage{}, err
	}
	if _, err := s.requireReviewer(ctx, principal, page.KnowledgeBaseID); err != nil {
		return models.WikiPage{}, err
	}
	if version.ReviewStatus != ReviewApproved {
		return models.WikiPage{}, fmt.Errorf("%w: only approved versions can be restored", apperror.ErrConflict)
	}
	return s.publishVersion(ctx, principal, page, version, "wiki_rollback")
}

func (s *Service) publishVersion(ctx context.Context, principal authz.Principal, page models.WikiPage, version models.WikiPageVersion, auditAction string) (models.WikiPage, error) {
	knowledgeBase, err := s.loadKnowledgeBase(ctx, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return models.WikiPage{}, apperror.ErrNotFound
	}
	if version.ACLVersion != knowledgeBase.ACLVersion {
		s.invalidatePage(ctx, page.TenantID, page.ID)
		return models.WikiPage{}, fmt.Errorf("%w: acl_changed: rebuild and review the page under the current ACL", apperror.ErrConflict)
	}
	if err := s.validateSources(ctx, page.TenantID, version.ID); err != nil {
		s.invalidatePage(ctx, page.TenantID, page.ID)
		return models.WikiPage{}, err
	}
	binding, vector, err := s.embedPage(ctx, page.TenantID, page.KnowledgeBaseID, page.Title, version.Content)
	if err != nil {
		return models.WikiPage{}, err
	}
	now := time.Now()
	record := models.KnowledgeIndexRecord{
		ID: stableID("kir", page.ID, version.ID), TenantID: page.TenantID, KnowledgeBaseID: page.KnowledgeBaseID,
		WikiPageID: page.ID, WikiPageVersionID: version.ID, Title: page.Title, Content: version.Content,
		ContentHash: sha256Hex(page.Title + "\n" + version.Content), Embedding: vecutil.Literal(vector),
		EmbeddingModel: binding.Model, EmbeddingDimension: binding.Dimension,
		ACLVersion: knowledgeBase.ACLVersion, Status: IndexActive, IndexedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	err = tenantdb.InTx(ctx, s.db, page.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("wiki_page_id = ?", page.ID).Delete(&models.KnowledgeIndexRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Model(&models.WikiPage{}).Where("id = ?", page.ID).Updates(map[string]any{
			"published_version_id": version.ID, "status": PagePublished,
			"acl_version": knowledgeBase.ACLVersion, "updated_at": now,
		}).Error
	})
	if err != nil {
		return models.WikiPage{}, err
	}
	s.syncKnowledgeIndex(ctx, []models.KnowledgeIndexRecord{record})
	page.PublishedVersionID = &version.ID
	page.Status = PagePublished
	page.ACLVersion = knowledgeBase.ACLVersion
	s.recordAudit(ctx, principal, page.KnowledgeBaseID, page.ID, auditAction)
	return page, nil
}

func (s *Service) Rebuild(ctx context.Context, principal authz.Principal, knowledgeBaseID string) (int, error) {
	if principal.CredentialType == "api_key" {
		return 0, apperror.ErrForbidden
	}
	if _, err := s.authorize(ctx, principal, knowledgeBaseID, "write"); err != nil {
		return 0, err
	}
	count, err := s.RebuildKnowledgeBase(ctx, principal.TenantID, knowledgeBaseID)
	if err != nil {
		return 0, err
	}
	s.recordAudit(ctx, principal, knowledgeBaseID, knowledgeBaseID, "wiki_rebuild")
	return count, nil
}

func (s *Service) loadPageVersion(ctx context.Context, tenantID, pageID, versionID string) (models.WikiPage, models.WikiPageVersion, error) {
	var page models.WikiPage
	var version models.WikiPageVersion
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).First(&page, "id = ?", pageID).Error; err != nil {
			return apperror.ErrNotFound
		}
		if err := tenantdb.MustScoped(tx, tenantID).First(&version, "id = ? AND wiki_page_id = ?", versionID, pageID).Error; err != nil {
			return apperror.ErrNotFound
		}
		return nil
	}); err != nil {
		return models.WikiPage{}, models.WikiPageVersion{}, err
	}
	return page, version, nil
}

func (s *Service) validateSources(ctx context.Context, tenantID, versionID string) error {
	var total, invalid int64
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tx.Table("wiki_page_sources s").
			Where("s.tenant_id = ? AND s.wiki_page_version_id = ?", tenantID, versionID).Count(&total).Error; err != nil {
			return err
		}
		if total == 0 {
			return nil
		}
		return tx.Table("wiki_page_sources s").
			Joins("LEFT JOIN document_versions dv ON dv.id = s.document_version_id").
			Joins("LEFT JOIN documents d ON d.id = s.document_id").
			Joins("LEFT JOIN chunks c ON c.id = s.chunk_id").
			Where("s.tenant_id = ? AND s.wiki_page_version_id = ? AND (d.id IS NULL OR dv.id IS NULL OR c.id IS NULL OR d.latest_version_id <> s.document_version_id OR d.deleted_at IS NOT NULL OR d.status <> ? OR dv.status <> ? OR c.status <> ?)",
				tenantID, versionID, ingestion.StatusEvidenceReady, ingestion.StatusEvidenceReady, ingestion.StatusEvidenceReady).
			Count(&invalid).Error
	}); err != nil {
		return err
	}
	if total == 0 {
		return fmt.Errorf("%w: page version has no source chunks", apperror.ErrConflict)
	}
	if invalid > 0 {
		return fmt.Errorf("%w: a source chunk is no longer evidence-ready; rebuild is required", apperror.ErrConflict)
	}
	return nil
}

func (s *Service) embedPage(ctx context.Context, tenantID, knowledgeBaseID, title, content string) (embedding.Binding, []float32, error) {
	binding, adapter, err := s.embeddingFor(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return embedding.Binding{}, nil, err
	}
	text := strings.TrimSpace(title + "\n" + content)
	vectors, err := adapter.Embed(ctx, []string{text})
	if err != nil {
		return embedding.Binding{}, nil, fmt.Errorf("embed wiki page: %w", err)
	}
	if len(vectors) != 1 || len(vectors[0]) != binding.Dimension {
		return embedding.Binding{}, nil, fmt.Errorf("embed wiki page returned an unexpected vector")
	}
	return binding, vectors[0], nil
}

// embeddingFor resolves the knowledge base's vector space. A nil resolver keeps
// the deployment adapter for fixtures and single-space deployments.
func (s *Service) embeddingFor(ctx context.Context, tenantID, knowledgeBaseID string) (embedding.Binding, ingestion.Embedder, error) {
	if s.resolver != nil {
		return s.resolver.ResolveEmbedding(ctx, tenantID, knowledgeBaseID)
	}
	if s.embedder == nil {
		return embedding.Binding{}, nil, fmt.Errorf("knowledge index requires an embedding adapter")
	}
	return embedding.Binding{Model: s.embedder.Name(), Dimension: s.embedder.Dimension()}, s.embedder, nil
}

func (s *Service) invalidatePage(ctx context.Context, tenantID, pageID string) {
	now := time.Now()
	_ = tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).Where("id = ?", pageID).Updates(map[string]any{"status": PageStale, "updated_at": now}).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, tenantID).Where("wiki_page_id = ?", pageID).Delete(&models.KnowledgeIndexRecord{}).Error
	})
	s.deleteKnowledgeIndex(ctx, tenantID, []string{pageID})
}
