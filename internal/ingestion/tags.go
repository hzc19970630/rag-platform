package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Service) ListTags(ctx context.Context, principal authz.Principal, knowledgeBaseID string) ([]models.Tag, error) {
	if _, err := s.authorizedKnowledgeBase(ctx, principal, knowledgeBaseID, "read"); err != nil {
		return nil, err
	}
	var rows []models.Tag
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ?", knowledgeBaseID).
		Order("lower(name)").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list tags: %w", err)
	}
	return rows, nil
}

func (s *Service) CreateTag(ctx context.Context, principal authz.Principal, knowledgeBaseID, name string) (models.Tag, error) {
	if _, err := s.authorizedKnowledgeBase(ctx, principal, knowledgeBaseID, "write"); err != nil {
		return models.Tag{}, err
	}
	name, err := validTagName(name)
	if err != nil {
		return models.Tag{}, err
	}
	if err := s.ensureTagNameFree(ctx, principal.TenantID, knowledgeBaseID, name, ""); err != nil {
		return models.Tag{}, err
	}
	id, err := newID("tag")
	if err != nil {
		return models.Tag{}, err
	}
	tag := models.Tag{ID: id, TenantID: principal.TenantID, KnowledgeBaseID: knowledgeBaseID, Name: name}
	if err := s.db.WithContext(ctx).Create(&tag).Error; err != nil {
		if isDuplicateTag(err) {
			return models.Tag{}, apperror.Invalidf("tag name already exists")
		}
		return models.Tag{}, fmt.Errorf("create tag: %w", err)
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "create", "tag", tag.ID, name); err != nil {
		return models.Tag{}, err
	}
	return tag, nil
}

func (s *Service) UpdateTag(ctx context.Context, principal authz.Principal, tagID, name string) (models.Tag, error) {
	tag, err := s.loadTag(ctx, principal.TenantID, tagID)
	if err != nil {
		return models.Tag{}, err
	}
	if _, err := s.authorizedKnowledgeBase(ctx, principal, tag.KnowledgeBaseID, "write"); err != nil {
		return models.Tag{}, err
	}
	name, err = validTagName(name)
	if err != nil {
		return models.Tag{}, err
	}
	if err := s.ensureTagNameFree(ctx, principal.TenantID, tag.KnowledgeBaseID, name, tag.ID); err != nil {
		return models.Tag{}, err
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Model(&models.Tag{}).
		Where("id = ? AND knowledge_base_id = ?", tag.ID, tag.KnowledgeBaseID).
		Updates(map[string]any{"name": name, "updated_at": time.Now().UTC()}).Error; err != nil {
		if isDuplicateTag(err) {
			return models.Tag{}, apperror.Invalidf("tag name already exists")
		}
		return models.Tag{}, fmt.Errorf("update tag: %w", err)
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "update", "tag", tag.ID, name); err != nil {
		return models.Tag{}, err
	}
	return s.loadTag(ctx, principal.TenantID, tag.ID)
}

func (s *Service) DeleteTag(ctx context.Context, principal authz.Principal, tagID string) error {
	tag, err := s.loadTag(ctx, principal.TenantID, tagID)
	if err != nil {
		return err
	}
	if _, err := s.authorizedKnowledgeBase(ctx, principal, tag.KnowledgeBaseID, "write"); err != nil {
		return err
	}
	var affectedDocIDs []string
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if tx.Migrator().HasTable(&models.DocumentTag{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DocumentTag{}).
				Where("knowledge_base_id = ? AND tag_id = ?", tag.KnowledgeBaseID, tag.ID).
				Distinct("document_id").
				Pluck("document_id", &affectedDocIDs).Error; err != nil {
				return fmt.Errorf("load tagged documents: %w", err)
			}
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND tag_id = ?", tag.KnowledgeBaseID, tag.ID).
				Delete(&models.DocumentTag{}).Error; err != nil {
				return fmt.Errorf("delete document tag bindings: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Where("id = ? AND knowledge_base_id = ?", tag.ID, tag.KnowledgeBaseID).
			Delete(&models.Tag{}).Error; err != nil {
			return fmt.Errorf("delete tag: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, docID := range affectedDocIDs {
		s.syncDocumentIndex(ctx, principal.TenantID, docID)
	}
	return s.recordWorkspaceAudit(ctx, principal, "delete", "tag", tag.ID, tag.Name)
}

func (s *Service) loadTag(ctx context.Context, tenantID, tagID string) (models.Tag, error) {
	var tag models.Tag
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id = ?", tagID).First(&tag).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Tag{}, apperror.ErrNotFound
		}
		return models.Tag{}, fmt.Errorf("load tag: %w", err)
	}
	return tag, nil
}

// validateTagIDs rejects ids outside the knowledge base so a forged id cannot
// silently turn a filter into an empty result.
func (s *Service) validateTagIDs(ctx context.Context, tenantID, knowledgeBaseID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	unique := uniqueStrings(ids)
	if len(unique) > maxTagFilters {
		return apperror.Invalidf("too many tag filters")
	}
	var count int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.Tag{}).
		Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, unique).Count(&count).Error; err != nil {
		return fmt.Errorf("validate tags: %w", err)
	}
	if count != int64(len(unique)) {
		return apperror.ErrNotFound
	}
	return nil
}

func (s *Service) ensureTagNameFree(ctx context.Context, tenantID, knowledgeBaseID, name, excludeID string) error {
	var count int64
	query := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.Tag{}).
		Where("knowledge_base_id = ? AND lower(name) = lower(?)", knowledgeBaseID, name)
	if excludeID != "" {
		query = query.Where("id <> ?", excludeID)
	}
	if err := query.Count(&count).Error; err != nil {
		return fmt.Errorf("check tag name: %w", err)
	}
	if count > 0 {
		return apperror.Invalidf("tag name already exists")
	}
	return nil
}

func validTagName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" {
		return "", apperror.Invalidf("tag name is required")
	}
	if utf8.RuneCountInString(name) > maxTagNameSize {
		return "", apperror.Invalidf("tag name is too long")
	}
	return name, nil
}

func isDuplicateTag(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "tags_scope_name")
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// normalizeTagNames validates, trims, and case-insensitively deduplicates tag
// names supplied at upload or connector sync time in O(T).
func normalizeTagNames(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		name, err := validTagName(trimmed)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	if len(out) > maxTagFilters {
		return nil, apperror.Invalidf("too many tags")
	}
	return out, nil
}

// validateRequestedTags fast-fails malformed names, tag count overflow, or
// unknown/cross-KB tag IDs before writing any object bytes.
func (s *Service) validateRequestedTags(ctx context.Context, tenantID, knowledgeBaseID string, tagIDs, tagNames []string) ([]string, []string, error) {
	uniqueIDs := uniqueStrings(tagIDs)
	uniqueNames, err := normalizeTagNames(tagNames)
	if err != nil {
		return nil, nil, err
	}
	if len(uniqueIDs)+len(uniqueNames) > maxTagFilters {
		return nil, nil, apperror.Invalidf("too many tags")
	}
	if len(uniqueIDs) > 0 {
		if err := s.validateTagIDs(ctx, tenantID, knowledgeBaseID, uniqueIDs); err != nil {
			return nil, nil, err
		}
	}
	return uniqueIDs, uniqueNames, nil
}

// ensureTagIDsByNameTx resolves existing knowledge-base tags matching names
// (case-insensitively) and creates missing ones in at most 2 batched queries.
func ensureTagIDsByNameTx(tx *gorm.DB, tenantID, knowledgeBaseID string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	lowered := make([]string, len(names))
	for i, name := range names {
		lowered[i] = strings.ToLower(name)
	}
	var existing []models.Tag
	if err := tenantdb.MustScoped(tx, tenantID).
		Where("knowledge_base_id = ? AND lower(name) IN ?", knowledgeBaseID, lowered).
		Find(&existing).Error; err != nil {
		return nil, fmt.Errorf("load tags by name: %w", err)
	}
	byLower := make(map[string]string, len(existing))
	for _, row := range existing {
		byLower[strings.ToLower(row.Name)] = row.ID
	}
	toCreate := make([]models.Tag, 0, len(names)-len(existing))
	now := time.Now().UTC()
	for _, name := range names {
		key := strings.ToLower(name)
		if _, ok := byLower[key]; ok {
			continue
		}
		id, err := newID("tag")
		if err != nil {
			return nil, err
		}
		toCreate = append(toCreate, models.Tag{
			ID: id, TenantID: tenantID, KnowledgeBaseID: knowledgeBaseID,
			Name: name, CreatedAt: now, UpdatedAt: now,
		})
	}
	if len(toCreate) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&toCreate).Error; err != nil {
			return nil, fmt.Errorf("create tags by name: %w", err)
		}
		var reloaded []models.Tag
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("knowledge_base_id = ? AND lower(name) IN ?", knowledgeBaseID, lowered).
			Find(&reloaded).Error; err != nil {
			return nil, fmt.Errorf("reload tags by name: %w", err)
		}
		for _, row := range reloaded {
			byLower[strings.ToLower(row.Name)] = row.ID
		}
	}
	resolved := make([]string, 0, len(names))
	for _, name := range names {
		if id := byLower[strings.ToLower(name)]; id != "" {
			resolved = append(resolved, id)
		}
	}
	return resolved, nil
}

// attachDocumentTagsTx binds tagIDs and tagNames (auto-creating missing KB tags
// by name) to a document inside the upload registration transaction so worker
// chunking deterministically sees tags (including "faq") on first ingestion.
func attachDocumentTagsTx(tx *gorm.DB, tenantID, knowledgeBaseID, documentID string, tagIDs, tagNames []string) error {
	if len(tagIDs) == 0 && len(tagNames) == 0 {
		return nil
	}
	if !tx.Migrator().HasTable(&models.Tag{}) || !tx.Migrator().HasTable(&models.DocumentTag{}) {
		return nil
	}
	merged := make([]string, 0, len(tagIDs)+len(tagNames))
	seen := make(map[string]struct{}, len(tagIDs)+len(tagNames))
	if len(tagIDs) > 0 {
		var valid []string
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Tag{}).
			Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, uniqueStrings(tagIDs)).
			Pluck("id", &valid).Error; err != nil {
			return fmt.Errorf("verify document tag ids: %w", err)
		}
		for _, id := range valid {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			merged = append(merged, id)
		}
	}
	if len(tagNames) > 0 {
		resolved, err := ensureTagIDsByNameTx(tx, tenantID, knowledgeBaseID, tagNames)
		if err != nil {
			return err
		}
		for _, id := range resolved {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			merged = append(merged, id)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	now := time.Now().UTC()
	rows := make([]models.DocumentTag, 0, len(merged))
	for _, tagID := range merged {
		rows = append(rows, models.DocumentTag{
			TenantID:        tenantID,
			KnowledgeBaseID: knowledgeBaseID,
			DocumentID:      documentID,
			TagID:           tagID,
			CreatedAt:       now,
		})
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
		return fmt.Errorf("attach document tags: %w", err)
	}
	return nil
}

// hasFAQTag reports in O(1) whether the document carries the knowledge-base
// "faq" tag (matched case-insensitively). Runs inside tenantdb.InTx so GORM's
// Scan/Row cursor receives app.tenant_id under TENANT_RLS_MODE=enforce.
func hasFAQTag(ctx context.Context, db *gorm.DB, tenantID, knowledgeBaseID, documentID string) (bool, error) {
	if db == nil || documentID == "" {
		return false, nil
	}
	if !db.Migrator().HasTable(&models.DocumentTag{}) || !db.Migrator().HasTable(&models.Tag{}) {
		return false, nil
	}
	var hit int
	err := tenantdb.InTx(ctx, db, tenantID, func(tx *gorm.DB) error {
		return tx.Table("document_tags AS dt").
			Select("1").
			Joins("JOIN tags AS t ON t.id = dt.tag_id AND t.tenant_id = dt.tenant_id").
			Where("dt.tenant_id = ? AND dt.knowledge_base_id = ? AND dt.document_id = ? AND lower(t.name) = ?",
				tenantID, knowledgeBaseID, documentID, FAQTagName).
			Limit(1).
			Scan(&hit).Error
	})
	if err != nil {
		return false, fmt.Errorf("check faq tag: %w", err)
	}
	return hit == 1, nil
}
