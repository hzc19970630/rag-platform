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
	// Legacy B6-c field; still accepted when PrincipalType is empty or "user".
	UserID        string `json:"user_id,omitempty"`
	PrincipalType string `json:"principal_type,omitempty"`
	PrincipalID   string `json:"principal_id,omitempty"`
	Role          string `json:"role" binding:"required"`
}

type FolderACLItem struct {
	Entry         models.FolderACLEntry `json:"entry"`
	PrincipalName string                `json:"principalName,omitempty"`
}

type InheritedFolderACL struct {
	SourceFolderID   string `json:"sourceFolderId"`
	SourceFolderName string `json:"sourceFolderName"`
	SourceFolderPath string `json:"sourceFolderPath"`
	PrincipalType    string `json:"principalType"`
	PrincipalID      string `json:"principalId"`
	PrincipalName    string `json:"principalName,omitempty"`
	UserID           string `json:"userId,omitempty"`
	Role             string `json:"role"`
}

type FolderACLView struct {
	FolderID        string                  `json:"folderId"`
	KnowledgeBaseID string                  `json:"knowledgeBaseId"`
	Items           []models.FolderACLEntry `json:"items"`
	PrincipalNames  map[string]string       `json:"principalNames,omitempty"`
	Inherited       []InheritedFolderACL    `json:"inherited"`
}

type KnowledgeBaseFolderACL struct {
	Entry         models.FolderACLEntry `json:"entry"`
	PrincipalName string                `json:"principalName,omitempty"`
	FolderName    string                `json:"folderName"`
	FolderPath    string                `json:"folderPath"`
}

func normalizePrincipalInput(input FolderACLInput) (string, string, error) {
	pType := strings.ToLower(strings.TrimSpace(input.PrincipalType))
	pID := strings.TrimSpace(input.PrincipalID)
	uID := strings.TrimSpace(input.UserID)
	if pType == "" {
		pType = models.FolderACLPrincipalUser
	}
	switch pType {
	case models.FolderACLPrincipalUser:
		if pID == "" {
			pID = uID
		}
		if pID == "" {
			return "", "", apperror.Invalidf("user_id or principal_id is required")
		}
	case models.FolderACLPrincipalDepartment, models.FolderACLPrincipalGroup:
		if pID == "" {
			return "", "", apperror.Invalidf("principal_id is required")
		}
	default:
		return "", "", apperror.Invalidf("unsupported principal_type %q; must be user, department, or group", pType)
	}
	return pType, pID, nil
}

func principalMapKey(pType, pID string) string {
	if pType == "" {
		pType = models.FolderACLPrincipalUser
	}
	return pType + ":" + pID
}

// resolvePrincipalNames resolves display names for all user, department, and
// SCIM group principals in at most 3 batched IN queries (strict O(N)).
func (s *Service) resolvePrincipalNames(ctx context.Context, tenantID string, entries []models.FolderACLEntry) map[string]string {
	userIDs := make([]string, 0)
	deptIDs := make([]string, 0)
	groupIDs := make([]string, 0)
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		pType := entry.EffectivePrincipalType()
		pID := entry.EffectivePrincipalID()
		if pID == "" {
			continue
		}
		key := principalMapKey(pType, pID)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		switch pType {
		case models.FolderACLPrincipalUser:
			userIDs = append(userIDs, pID)
		case models.FolderACLPrincipalDepartment:
			deptIDs = append(deptIDs, pID)
		case models.FolderACLPrincipalGroup:
			groupIDs = append(groupIDs, pID)
		}
	}
	names := make(map[string]string, len(seen))
	if len(userIDs) > 0 {
		var users []models.User
		if err := s.db.WithContext(ctx).Where("id IN ?", userIDs).Find(&users).Error; err == nil {
			for _, u := range users {
				label := strings.TrimSpace(u.DisplayName)
				if label == "" {
					label = strings.TrimSpace(u.Email)
				}
				if label != "" {
					names[principalMapKey(models.FolderACLPrincipalUser, u.ID)] = label
				}
			}
		}
	}
	if len(deptIDs) > 0 && s.db.Migrator().HasTable(&models.Department{}) {
		var depts []models.Department
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id IN ?", deptIDs).Find(&depts).Error; err == nil {
			for _, d := range depts {
				names[principalMapKey(models.FolderACLPrincipalDepartment, d.ID)] = d.Name
			}
		}
	}
	if len(groupIDs) > 0 && s.db.Migrator().HasTable(&models.SCIMGroup{}) {
		var groups []models.SCIMGroup
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Where("id IN ?", groupIDs).Find(&groups).Error; err == nil {
			for _, g := range groups {
				names[principalMapKey(models.FolderACLPrincipalGroup, g.ID)] = g.DisplayName
			}
		}
	}
	return names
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
		Order("created_at, principal_type, principal_id").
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
		if candidate.ID != folder.ID && isAncestorFolderPath(folder.Path, candidate.Path) {
			ancestors[candidate.ID] = candidate
			ancestorIDs = append(ancestorIDs, candidate.ID)
		}
	}
	var inheritedRows []models.FolderACLEntry
	if len(ancestorIDs) > 0 {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("knowledge_base_id = ? AND folder_id IN ?", folder.KnowledgeBaseID, ancestorIDs).
			Order("principal_type, principal_id").
			Find(&inheritedRows).Error; err != nil {
			return FolderACLView{}, fmt.Errorf("load inherited folder acl entries: %w", err)
		}
	}
	allRows := make([]models.FolderACLEntry, 0, len(entries)+len(inheritedRows))
	allRows = append(allRows, entries...)
	allRows = append(allRows, inheritedRows...)
	names := s.resolvePrincipalNames(ctx, principal.TenantID, allRows)

	var inherited []InheritedFolderACL
	if len(inheritedRows) > 0 {
		inherited = make([]InheritedFolderACL, 0, len(inheritedRows))
		for _, row := range inheritedRows {
			source := ancestors[row.FolderID]
			pType := row.EffectivePrincipalType()
			pID := row.EffectivePrincipalID()
			uID := ""
			if pType == models.FolderACLPrincipalUser {
				uID = pID
			}
			inherited = append(inherited, InheritedFolderACL{
				SourceFolderID:   source.ID,
				SourceFolderName: source.Name,
				SourceFolderPath: source.Path,
				PrincipalType:    pType,
				PrincipalID:      pID,
				PrincipalName:    names[principalMapKey(pType, pID)],
				UserID:           uID,
				Role:             row.Role,
			})
		}
		sort.SliceStable(inherited, func(i, j int) bool {
			li, lj := ancestors[inherited[i].SourceFolderID].Depth, ancestors[inherited[j].SourceFolderID].Depth
			if li != lj {
				return li < lj
			}
			if inherited[i].PrincipalType != inherited[j].PrincipalType {
				return inherited[i].PrincipalType < inherited[j].PrincipalType
			}
			return inherited[i].PrincipalID < inherited[j].PrincipalID
		})
	}
	return FolderACLView{
		FolderID:        folder.ID,
		KnowledgeBaseID: folder.KnowledgeBaseID,
		Items:           entries,
		PrincipalNames:  names,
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
		Order("created_at, folder_id, principal_type, principal_id").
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
	names := s.resolvePrincipalNames(ctx, principal.TenantID, entries)
	items := make([]KnowledgeBaseFolderACL, 0, len(entries))
	for _, entry := range entries {
		folder := byID[entry.FolderID]
		pType := entry.EffectivePrincipalType()
		pID := entry.EffectivePrincipalID()
		items = append(items, KnowledgeBaseFolderACL{
			Entry:         entry,
			PrincipalName: names[principalMapKey(pType, pID)],
			FolderName:    folder.Name,
			FolderPath:    folder.Path,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].FolderPath != items[j].FolderPath {
			return items[i].FolderPath < items[j].FolderPath
		}
		ti, tj := items[i].Entry.EffectivePrincipalType(), items[j].Entry.EffectivePrincipalType()
		if ti != tj {
			return ti < tj
		}
		return items[i].Entry.EffectivePrincipalID() < items[j].Entry.EffectivePrincipalID()
	})
	return items, nil
}

func (s *Service) SetFolderACL(ctx context.Context, principal authz.Principal, folderID string, input FolderACLInput) (models.FolderACLEntry, error) {
	role := strings.TrimSpace(input.Role)
	if role != "viewer" && role != "editor" {
		return models.FolderACLEntry{}, apperror.Invalidf("unsupported folder acl role")
	}
	pType, pID, err := normalizePrincipalInput(input)
	if err != nil {
		return models.FolderACLEntry{}, err
	}
	folder, err := s.loadFolder(ctx, principal.TenantID, folderID)
	if err != nil {
		return models.FolderACLEntry{}, err
	}
	if _, err := s.authorizedScope(ctx, principal, folder.KnowledgeBaseID, "manage_members"); err != nil {
		return models.FolderACLEntry{}, err
	}

	// Validate target principal belongs to the same tenant.
	switch pType {
	case models.FolderACLPrincipalUser:
		var membership models.Membership
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			First(&membership, "user_id = ?", pID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return models.FolderACLEntry{}, apperror.Invalidf("user is not a member of this organization")
			}
			return models.FolderACLEntry{}, fmt.Errorf("load tenant member: %w", err)
		}
	case models.FolderACLPrincipalDepartment:
		var dept models.Department
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("id = ?", pID).First(&dept).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return models.FolderACLEntry{}, apperror.ErrNotFound
			}
			return models.FolderACLEntry{}, fmt.Errorf("load target department: %w", err)
		}
	case models.FolderACLPrincipalGroup:
		var group models.SCIMGroup
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("id = ?", pID).First(&group).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return models.FolderACLEntry{}, apperror.ErrNotFound
			}
			return models.FolderACLEntry{}, fmt.Errorf("load target scim group: %w", err)
		}
	}

	now := time.Now().UTC()
	entry := models.FolderACLEntry{
		TenantID:        principal.TenantID,
		KnowledgeBaseID: folder.KnowledgeBaseID,
		FolderID:        folder.ID,
		PrincipalType:   pType,
		PrincipalID:     pID,
		Role:            role,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if pType == models.FolderACLPrincipalUser {
		entry.UserID = pID
	}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "folder_id"}, {Name: "principal_type"}, {Name: "principal_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"role":                role,
				"source_connector_id": "",
				"external_key":        "",
				"updated_at":          now,
			}),
		}).Create(&entry).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Model(&models.KnowledgeBase{}).
			Where("id = ?", folder.KnowledgeBaseID).
			UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error; err != nil {
			return fmt.Errorf("update acl version: %w", err)
		}
		return tenantdb.MustScoped(tx, principal.TenantID).
			Where("folder_id = ? AND principal_type = ? AND principal_id = ?", folder.ID, pType, pID).
			First(&entry).Error
	}); err != nil {
		return models.FolderACLEntry{}, fmt.Errorf("save folder acl entry: %w", err)
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return models.FolderACLEntry{}, err
	}
	if err := s.projectionInvalidate(ctx, principal.TenantID, folder.KnowledgeBaseID, "folder_acl_changed"); err != nil {
		return models.FolderACLEntry{}, err
	}
	if err := s.recordFolderACLAudit(ctx, principal, "set_folder_acl", folder.ID, fmt.Sprintf("kb=%s %s=%s role=%s", folder.KnowledgeBaseID, pType, pID, role)); err != nil {
		return models.FolderACLEntry{}, err
	}
	return entry, nil
}

// DeleteFolderACL removes one folder ACL entry. When principalType is empty,
// it defaults to "user" for full backward compatibility with B6-c callers.
func (s *Service) DeleteFolderACL(ctx context.Context, principal authz.Principal, folderID, principalID string, principalType ...string) error {
	pID := strings.TrimSpace(principalID)
	if pID == "" {
		return apperror.ErrNotFound
	}
	pType := models.FolderACLPrincipalUser
	if len(principalType) > 0 && strings.TrimSpace(principalType[0]) != "" {
		pType = strings.ToLower(strings.TrimSpace(principalType[0]))
	}
	if pType != models.FolderACLPrincipalUser && pType != models.FolderACLPrincipalDepartment && pType != models.FolderACLPrincipalGroup {
		return apperror.Invalidf("unsupported principal_type %q", pType)
	}
	folder, err := s.loadFolder(ctx, principal.TenantID, folderID)
	if err != nil {
		return err
	}
	if _, err := s.authorizedScope(ctx, principal, folder.KnowledgeBaseID, "manage_members"); err != nil {
		return err
	}
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		q := tenantdb.MustScoped(tx, principal.TenantID).
			Where("knowledge_base_id = ? AND folder_id = ?", folder.KnowledgeBaseID, folder.ID)
		if pType == models.FolderACLPrincipalUser {
			q = q.Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)", pType, pID, pID)
		} else {
			q = q.Where("principal_type = ? AND principal_id = ?", pType, pID)
		}
		result := q.Delete(&models.FolderACLEntry{})
		if result.Error != nil {
			return fmt.Errorf("delete folder acl entry: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Model(&models.KnowledgeBase{}).
			Where("id = ?", folder.KnowledgeBaseID).
			UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error; err != nil {
			return fmt.Errorf("update acl version: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.authz.BumpRevision(ctx, principal.TenantID); err != nil {
		return err
	}
	if err := s.projectionInvalidate(ctx, principal.TenantID, folder.KnowledgeBaseID, "folder_acl_changed"); err != nil {
		return err
	}
	return s.recordFolderACLAudit(ctx, principal, "delete_folder_acl", folder.ID, fmt.Sprintf("kb=%s %s=%s", folder.KnowledgeBaseID, pType, pID))
}

func isAncestorFolderPath(folderPath, candidatePath string) bool {
	folderNorm := normalizeFolderPrefix(folderPath)
	candidateNorm := normalizeFolderPrefix(candidatePath)
	if candidateNorm == "" || folderNorm == "" || candidateNorm == folderNorm {
		return false
	}
	return strings.HasPrefix(folderNorm, candidateNorm)
}

func normalizeFolderPrefix(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	if !strings.HasSuffix(trimmed, "/") {
		trimmed += "/"
	}
	return trimmed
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
