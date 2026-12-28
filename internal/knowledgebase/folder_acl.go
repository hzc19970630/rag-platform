package knowledgebase

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type FolderACLInput struct {
	UserID string `json:"user_id" binding:"required"`
	Role   string `json:"role" binding:"required"`
}

type InheritedFolderACL struct {
	SourceFolderID   string `json:"sourceFolderId"`
	SourceFolderName string `json:"sourceFolderName"`
	SourceFolderPath string `json:"sourceFolderPath"`
	UserID           string `json:"userId"`
	Role             string `json:"role"`
}

type FolderACLView struct {
	FolderID        string                  `json:"folderId"`
	KnowledgeBaseID string                  `json:"knowledgeBaseId"`
	Items           []models.FolderACLEntry `json:"items"`
	Inherited       []InheritedFolderACL    `json:"inherited"`
}

type KnowledgeBaseFolderACL struct {
	Entry      models.FolderACLEntry `json:"entry"`
	FolderName string                `json:"folderName"`
	FolderPath string                `json:"folderPath"`
}

func (s *Service) ListFolderACL(ctx context.Context, principal authz.Principal, folderID string) (FolderACLView, error) {
	folder, err := s.loadFolder(ctx, principal.TenantID, folderID)
	if err != nil {
		return FolderACLView{}, err
	}
	if _, err := s.authorizedScope(ctx, principal, folder.KnowledgeBaseID, "manage_members"); err != nil {
		return FolderACLView{}, err
	}
	var entries []models.FolderACLEntry
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ? AND folder_id = ?", folder.KnowledgeBaseID, folder.ID).
		Order("created_at, user_id").
		Find(&entries).Error; err != nil {
		return FolderACLView{}, fmt.Errorf("list folder acl entries: %w", err)
	}

	var kbFolders []models.Folder
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ?", folder.KnowledgeBaseID).
		Order("depth, path").
		Find(&kbFolders).Error; err != nil {
		return FolderACLView{}, fmt.Errorf("load ancestor folders: %w", err)
	}
	ancestors := make(map[string]models.Folder)
	ancestorIDs := make([]string, 0)
	for _, candidate := range kbFolders {
		if candidate.ID != folder.ID && strings.HasPrefix(folder.Path, candidate.Path) {
			ancestors[candidate.ID] = candidate
			ancestorIDs = append(ancestorIDs, candidate.ID)
		}
	}
	var inherited []InheritedFolderACL
	if len(ancestorIDs) > 0 {
		var inheritedRows []models.FolderACLEntry
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND folder_id IN ?", folder.KnowledgeBaseID, ancestorIDs).
			Order("user_id").
			Find(&inheritedRows).Error; err != nil {
			return FolderACLView{}, fmt.Errorf("load inherited folder acl entries: %w", err)
		}
		for _, row := range inheritedRows {
			source := ancestors[row.FolderID]
			inherited = append(inherited, InheritedFolderACL{
				SourceFolderID:   source.ID,
				SourceFolderName: source.Name,
				SourceFolderPath: source.Path,
				UserID:           row.UserID,
				Role:             row.Role,
			})
		}
		sort.SliceStable(inherited, func(i, j int) bool {
			li, lj := ancestors[inherited[i].SourceFolderID].Depth, ancestors[inherited[j].SourceFolderID].Depth
			if li != lj {
				return li < lj
			}
			return inherited[i].UserID < inherited[j].UserID
		})
	}
	return FolderACLView{
		FolderID:        folder.ID,
		KnowledgeBaseID: folder.KnowledgeBaseID,
		Items:           entries,
		Inherited:       inherited,
	}, nil
}

func (s *Service) ListKnowledgeBaseFolderACLs(ctx context.Context, principal authz.Principal, knowledgeBaseID string) ([]KnowledgeBaseFolderACL, error) {
	if _, err := s.authorizedScope(ctx, principal, knowledgeBaseID, "manage_members"); err != nil {
		return nil, err
	}
	if !s.db.Migrator().HasTable(&models.FolderACLEntry{}) || !s.db.Migrator().HasTable(&models.Folder{}) {
		return []KnowledgeBaseFolderACL{}, nil
	}
	var entries []models.FolderACLEntry
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ?", knowledgeBaseID).
		Order("created_at, folder_id, user_id").
		Find(&entries).Error; err != nil {
		return nil, fmt.Errorf("list knowledge base folder acls: %w", err)
	}
	if len(entries) == 0 {
		return []KnowledgeBaseFolderACL{}, nil
	}
	var folders []models.Folder
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ?", knowledgeBaseID).
		Find(&folders).Error; err != nil {
		return nil, fmt.Errorf("load folders for folder acl list: %w", err)
	}
	byID := make(map[string]models.Folder, len(folders))
	for _, folder := range folders {
		byID[folder.ID] = folder
	}
	items := make([]KnowledgeBaseFolderACL, 0, len(entries))
	for _, entry := range entries {
		folder := byID[entry.FolderID]
		items = append(items, KnowledgeBaseFolderACL{
			Entry:      entry,
			FolderName: folder.Name,
			FolderPath: folder.Path,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].FolderPath != items[j].FolderPath {
			return items[i].FolderPath < items[j].FolderPath
		}
		return items[i].Entry.UserID < items[j].Entry.UserID
	})
	return items, nil
}

func (s *Service) SetFolderACL(ctx context.Context, principal authz.Principal, folderID string, input FolderACLInput) (models.FolderACLEntry, error) {
	role := strings.TrimSpace(input.Role)
	if role != "viewer" && role != "editor" {
		return models.FolderACLEntry{}, apperror.Invalidf("unsupported folder acl role")
	}
	userID := strings.TrimSpace(input.UserID)
	if userID == "" {
		return models.FolderACLEntry{}, apperror.Invalidf("user_id is required")
	}
	folder, err := s.loadFolder(ctx, principal.TenantID, folderID)
	if err != nil {
		return models.FolderACLEntry{}, err
	}
	if _, err := s.authorizedScope(ctx, principal, folder.KnowledgeBaseID, "manage_members"); err != nil {
		return models.FolderACLEntry{}, err
	}
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		First(&membership, "user_id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.FolderACLEntry{}, apperror.Invalidf("user is not a member of this organization")
		}
		return models.FolderACLEntry{}, fmt.Errorf("load tenant member: %w", err)
	}
	now := time.Now().UTC()
	entry := models.FolderACLEntry{
		TenantID:        principal.TenantID,
		KnowledgeBaseID: folder.KnowledgeBaseID,
		FolderID:        folder.ID,
		UserID:          userID,
		Role:            role,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "folder_id"}, {Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"role", "updated_at"}),
		}).Create(&entry).Error; err != nil {
			return err
		}
		return tenantdb.MustScoped(tx, principal.TenantID).
			Where("folder_id = ? AND user_id = ?", folder.ID, userID).
			First(&entry).Error
	}); err != nil {
		return models.FolderACLEntry{}, fmt.Errorf("save folder acl entry: %w", err)
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return models.FolderACLEntry{}, err
	}
	if err := s.recordFolderACLAudit(ctx, principal, "set_folder_acl", folder.ID, fmt.Sprintf("kb=%s user=%s role=%s", folder.KnowledgeBaseID, userID, role)); err != nil {
		return models.FolderACLEntry{}, err
	}
	return entry, nil
}

func (s *Service) DeleteFolderACL(ctx context.Context, principal authz.Principal, folderID, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return apperror.ErrNotFound
	}
	folder, err := s.loadFolder(ctx, principal.TenantID, folderID)
	if err != nil {
		return err
	}
	if _, err := s.authorizedScope(ctx, principal, folder.KnowledgeBaseID, "manage_members"); err != nil {
		return err
	}
	result := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ? AND folder_id = ? AND user_id = ?", folder.KnowledgeBaseID, folder.ID, userID).
		Delete(&models.FolderACLEntry{})
	if result.Error != nil {
		return fmt.Errorf("delete folder acl entry: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return apperror.ErrNotFound
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return err
	}
	return s.recordFolderACLAudit(ctx, principal, "delete_folder_acl", folder.ID, fmt.Sprintf("kb=%s user=%s", folder.KnowledgeBaseID, userID))
}

func (s *Service) loadFolder(ctx context.Context, tenantID, folderID string) (models.Folder, error) {
	if strings.TrimSpace(folderID) == "" || !s.db.Migrator().HasTable(&models.Folder{}) {
		return models.Folder{}, apperror.ErrNotFound
	}
	var folder models.Folder
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("id = ?", folderID).First(&folder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Folder{}, apperror.ErrNotFound
		}
		return models.Folder{}, fmt.Errorf("load folder: %w", err)
	}
	return folder, nil
}

func (s *Service) recordFolderACLAudit(ctx context.Context, principal authz.Principal, action, folderID, reason string) error {
	return s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       action,
		ResourceType: "folder_acl",
		ResourceID:   folderID,
		Allowed:      true,
		Reason:       reason,
		RequestID:    principal.RequestID,
		IPAddress:    principal.IPAddress,
		UserAgent:    principal.UserAgent,
	}).Error
}
