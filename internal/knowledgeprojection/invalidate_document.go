package knowledgeprojection

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/projectionintent"
	"gorm.io/gorm"
)

// InvalidateDocument is the immediate-delete entry point used by ingestion.
// It records a delete change (atomically with the row delete when the caller
// already did so), hides every wiki page and graph snapshot sourced from the
// document, and cancels active projection runs. Rebuild may lag; old content is
// not queryable in the meantime.
func (s *Service) InvalidateDocument(ctx context.Context, tenantID, knowledgeBaseID, documentID, documentVersionID, reason string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(knowledgeBaseID) == "" || strings.TrimSpace(documentID) == "" {
		return fmt.Errorf("document invalidation requires tenant, knowledge base and document")
	}
	now := time.Now()
	if s.store != nil {
		if err := s.store.MarkStaleByDocument(ctx, tenantID, knowledgeBaseID, documentID, now); err != nil {
			return fmt.Errorf("invalidate document graph snapshots: %w", err)
		}
	}
	message := strings.TrimSpace(reason)
	if message == "" {
		message = "document_deleted"
	}
	var stalePageIDs []string
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if _, err := projectionintent.RecordTx(tx, projectionintent.Input{
			TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID, Kind: projectionintent.KindDelete,
			DocumentID: documentID, DocumentVersionID: documentVersionID,
		}); err != nil {
			return err
		}
		var err error
		stalePageIDs, err = staleDocumentWikiAndIndex(tx, tenantID, knowledgeBaseID, documentID, documentVersionID, now)
		if err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, tenantID).Model(&models.ProjectionRun{}).
			Where("knowledge_base_id = ? AND status IN ?", knowledgeBaseID,
				append(activeStatusesFor(ProjectionTypeWiki), activeStatusesFor(ProjectionTypeRelation)...)).
			Updates(map[string]any{"status": ProjectionCancelled, "error_code": "invalidated", "error_message": message, "updated_at": now}).Error
	}); err != nil {
		return err
	}
	s.deleteKnowledgeIndex(ctx, tenantID, stalePageIDs)
	return nil
}

// MarkDocumentStale marks wiki pages, knowledge index records, and graph
// snapshots derived from the edited document as stale without cancelling
// active runs or wiping published projection content.
func (s *Service) MarkDocumentStale(ctx context.Context, tenantID, knowledgeBaseID, documentID, documentVersionID, reason string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(knowledgeBaseID) == "" || strings.TrimSpace(documentID) == "" {
		return fmt.Errorf("document stale marking requires tenant, knowledge base and document")
	}
	now := time.Now()
	if s.store != nil {
		if err := s.store.MarkStaleByDocument(ctx, tenantID, knowledgeBaseID, documentID, now); err != nil {
			return fmt.Errorf("stale document graph snapshots: %w", err)
		}
	}
	if err := s.InvalidateProjectionState(ctx, tenantID, knowledgeBaseID); err != nil {
		return fmt.Errorf("invalidate projection state: %w", err)
	}
	var stalePageIDs []string
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var err error
		stalePageIDs, err = staleDocumentWikiAndIndex(tx, tenantID, knowledgeBaseID, documentID, documentVersionID, now)
		return err
	}); err != nil {
		return err
	}
	s.deleteKnowledgeIndex(ctx, tenantID, stalePageIDs)
	return nil
}

func staleDocumentWikiAndIndex(tx *gorm.DB, tenantID, knowledgeBaseID, documentID, documentVersionID string, now time.Time) ([]string, error) {
	pageSelect := `SELECT DISTINCT v.wiki_page_id
		FROM wiki_page_sources s JOIN wiki_page_versions v ON v.id = s.wiki_page_version_id
		WHERE s.tenant_id = ? AND s.knowledge_base_id = ? AND s.document_id = ?`
	args := []any{tenantID, knowledgeBaseID, documentID}
	if strings.TrimSpace(documentVersionID) != "" {
		pageSelect += " AND s.document_version_id = ?"
		args = append(args, documentVersionID)
	}
	var pageIDs []string
	if err := tx.Raw(pageSelect, args...).Scan(&pageIDs).Error; err != nil {
		return nil, fmt.Errorf("find stale document wiki pages: %w", err)
	}
	if len(pageIDs) == 0 {
		return nil, nil
	}
	if err := tenantdb.MustScoped(tx, tenantID).Model(&models.WikiPage{}).
		Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, pageIDs).
		Updates(map[string]any{"status": PageStale, "updated_at": now}).Error; err != nil {
		return nil, fmt.Errorf("stale document wiki pages: %w", err)
	}
	if err := tenantdb.MustScoped(tx, tenantID).
		Where("knowledge_base_id = ? AND wiki_page_id IN ?", knowledgeBaseID, pageIDs).
		Delete(&models.KnowledgeIndexRecord{}).Error; err != nil {
		return nil, fmt.Errorf("drop document knowledge index: %w", err)
	}
	return pageIDs, nil
}
