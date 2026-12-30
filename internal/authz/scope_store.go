package authz

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type PostgresScopeStore struct {
	db *gorm.DB
}

func NewPostgresScopeStore(db *gorm.DB) *PostgresScopeStore {
	return &PostgresScopeStore{db: db}
}

func (s *PostgresScopeStore) Subject(ctx context.Context, tenantID, userID string) (ScopeSubject, bool, error) {
	var membership models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		First(&membership, "user_id = ?", userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ScopeSubject{}, false, nil
		}
		return ScopeSubject{}, false, fmt.Errorf("load tenant membership: %w", err)
	}
	ids := make([]string, 0, 8)
	if membership.Role == "owner" || membership.Role == "admin" {
		var knowledgeBases []models.KnowledgeBase
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Find(&knowledgeBases).Error; err != nil {
			return ScopeSubject{}, false, fmt.Errorf("list tenant knowledge bases: %w", err)
		}
		for _, knowledgeBase := range knowledgeBases {
			ids = append(ids, knowledgeBase.ID)
		}
		return ScopeSubject{Role: membership.Role, KnowledgeBaseIDs: ids}, true, nil
	}

	var rows []struct {
		KnowledgeBaseID string
		Role            string
	}
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return tx.Table("knowledge_base_members kb_member").
			Select("kb_member.knowledge_base_id, kb_member.role").
			Joins("JOIN knowledge_bases kb ON kb.id = kb_member.knowledge_base_id").
			Where("kb.tenant_id = ? AND kb_member.user_id = ?", tenantID, userID).
			Scan(&rows).Error
	}); err != nil {
		return ScopeSubject{}, false, fmt.Errorf("list member knowledge bases: %w", err)
	}
	kbRoleByID := make(map[string]string, len(rows))
	for _, row := range rows {
		kbRoleByID[row.KnowledgeBaseID] = row.Role
		ids = append(ids, row.KnowledgeBaseID)
	}

	folderScopes, writableFolders, grantedKBs, err := s.folderScopeSubject(ctx, tenantID, userID, kbRoleByID)
	if err != nil {
		return ScopeSubject{}, false, err
	}
	for _, kbID := range grantedKBs {
		if !contains(ids, kbID) {
			ids = append(ids, kbID)
		}
	}
	return ScopeSubject{
		Role:              membership.Role,
		KnowledgeBaseIDs:  ids,
		FolderScopes:      folderScopes,
		WritableFolderIDs: writableFolders,
	}, true, nil
}

func (s *PostgresScopeStore) folderScopeSubject(ctx context.Context, tenantID, userID string, kbRoleByID map[string]string) (map[string]FolderAccess, map[string][]string, []string, error) {
	if !s.db.Migrator().HasTable(&models.Folder{}) || !s.db.Migrator().HasTable(&models.FolderACLEntry{}) {
		return nil, nil, nil, nil
	}
	// Resolve B6-d department ancestors (downward org-tree inheritance) and
	// SCIM group IDs in O(M * depth + G) with zero recursive SQL.
	deptIDs, err := s.userEffectiveDepartmentIDs(ctx, tenantID, userID)
	if err != nil {
		return nil, nil, nil, err
	}
	groupIDs, err := s.userSCIMGroupIDs(ctx, tenantID, userID)
	if err != nil {
		return nil, nil, nil, err
	}

	var entries []models.FolderACLEntry
	q := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	clauses := []string{"((principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?))"}
	args := []any{models.FolderACLPrincipalUser, userID, userID}
	if len(deptIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalDepartment, deptIDs)
	}
	if len(groupIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalGroup, groupIDs)
	}
	if err := q.Where(strings.Join(clauses, " OR "), args...).Find(&entries).Error; err != nil {
		return nil, nil, nil, fmt.Errorf("load user folder acl entries: %w", err)
	}
	if len(entries) == 0 {
		return nil, nil, nil, nil
	}
	kbSet := make(map[string]struct{}, len(entries))
	kbList := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Role != "viewer" && entry.Role != "editor" {
			continue
		}
		if _, ok := kbSet[entry.KnowledgeBaseID]; !ok {
			kbSet[entry.KnowledgeBaseID] = struct{}{}
			kbList = append(kbList, entry.KnowledgeBaseID)
		}
	}
	if len(kbList) == 0 {
		return nil, nil, nil, nil
	}
	var folders []models.Folder
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("knowledge_base_id IN ?", kbList).
		Order("path").
		Find(&folders).Error; err != nil {
		return nil, nil, nil, fmt.Errorf("load folders for folder acl scope: %w", err)
	}
	foldersByKB := make(map[string][]models.Folder, len(kbList))
	folderByID := make(map[string]models.Folder, len(folders))
	for _, folder := range folders {
		foldersByKB[folder.KnowledgeBaseID] = append(foldersByKB[folder.KnowledgeBaseID], folder)
		folderByID[folder.ID] = folder
	}

	readRootsByKB := make(map[string][]string)
	writeRootsByKB := make(map[string][]string)
	for _, entry := range entries {
		folder, ok := folderByID[entry.FolderID]
		if !ok || folder.KnowledgeBaseID != entry.KnowledgeBaseID {
			continue
		}
		if entry.Role != "viewer" && entry.Role != "editor" {
			continue
		}
		readRootsByKB[folder.KnowledgeBaseID] = appendUniqueString(readRootsByKB[folder.KnowledgeBaseID], folder.Path)
		if entry.Role == "editor" {
			writeRootsByKB[folder.KnowledgeBaseID] = appendUniqueString(writeRootsByKB[folder.KnowledgeBaseID], folder.Path)
		}
	}

	sort.Strings(kbList)
	var (
		folderScopes    map[string]FolderAccess
		writableFolders map[string][]string
		extraKBs        []string
	)
	for _, kbID := range kbList {
		kbFolders := foldersByKB[kbID]
		if len(kbFolders) == 0 {
			continue
		}
		kbRole, isMember := kbRoleByID[kbID]
		if !isMember {
			readableIDs := descendantFolderIDs(kbFolders, readRootsByKB[kbID])
			if len(readableIDs) > 0 {
				if folderScopes == nil {
					folderScopes = make(map[string]FolderAccess)
				}
				paths := append([]string(nil), readRootsByKB[kbID]...)
				sort.Strings(paths)
				folderScopes[kbID] = FolderAccess{
					FolderIDs:   readableIDs,
					FolderPaths: paths,
				}
				extraKBs = append(extraKBs, kbID)
			}
		}
		hasKBWrite := kbRole == "owner" || kbRole == "admin" || kbRole == "editor"
		if !hasKBWrite && len(writeRootsByKB[kbID]) > 0 {
			writableIDs := descendantFolderIDs(kbFolders, writeRootsByKB[kbID])
			if len(writableIDs) > 0 {
				if writableFolders == nil {
					writableFolders = make(map[string][]string)
				}
				writableFolders[kbID] = writableIDs
			}
		}
	}
	return folderScopes, writableFolders, extraKBs, nil
}

func (s *PostgresScopeStore) ResolveResourceFolders(ctx context.Context, tenantID string, chunkIDs, documentIDs []string) (map[string]string, map[string]string, error) {
	chunkFolders := make(map[string]string, len(chunkIDs))
	documentFolders := make(map[string]string, len(documentIDs))
	if len(chunkIDs) > 0 && s.db.Migrator().HasTable(&models.Chunk{}) && s.db.Migrator().HasTable(&models.DocumentVersion{}) && s.db.Migrator().HasTable(&models.Document{}) {
		var rows []struct {
			ResourceID string `gorm:"column:resource_id"`
			FolderID   string `gorm:"column:folder_id"`
		}
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return tx.Table("chunks c").
				Select("c.id AS resource_id, COALESCE(d.folder_id, '') AS folder_id").
				Joins("JOIN document_versions dv ON dv.id = c.document_version_id").
				Joins("JOIN documents d ON d.id = dv.document_id").
				Where("c.tenant_id = ? AND dv.tenant_id = ? AND d.tenant_id = ? AND d.deleted_at IS NULL AND d.latest_version_id = c.document_version_id AND c.id IN ?",
					tenantID, tenantID, tenantID, chunkIDs).
				Scan(&rows).Error
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve chunk folders: %w", err)
		}
		for _, row := range rows {
			chunkFolders[row.ResourceID] = row.FolderID
		}
	}
	if len(documentIDs) > 0 && s.db.Migrator().HasTable(&models.Document{}) {
		var rows []struct {
			ResourceID string `gorm:"column:resource_id"`
			FolderID   string `gorm:"column:folder_id"`
		}
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
			Model(&models.Document{}).
			Select("id AS resource_id, COALESCE(folder_id, '') AS folder_id").
			Where("deleted_at IS NULL AND id IN ?", documentIDs).
			Scan(&rows).Error; err != nil {
			return nil, nil, fmt.Errorf("resolve document folders: %w", err)
		}
		for _, row := range rows {
			documentFolders[row.ResourceID] = row.FolderID
		}
	}
	return chunkFolders, documentFolders, nil
}

func appendUniqueString(values []string, candidate string) []string {
	if candidate == "" || contains(values, candidate) {
		return values
	}
	return append(values, candidate)
}

// userEffectiveDepartmentIDs returns the user's direct departments plus all of
// their ancestor departments (derived by splitting each department's
// materialized path in memory, O(M * depth) with zero recursive SQL).
func (s *PostgresScopeStore) userEffectiveDepartmentIDs(ctx context.Context, tenantID, userID string) ([]string, error) {
	if !s.db.Migrator().HasTable(&models.Department{}) || !s.db.Migrator().HasTable(&models.DepartmentMember{}) {
		return nil, nil
	}
	var memberships []models.DepartmentMember
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("user_id = ?", userID).
		Find(&memberships).Error; err != nil {
		return nil, fmt.Errorf("load user department memberships: %w", err)
	}
	if len(memberships) == 0 {
		return nil, nil
	}
	directIDs := make([]string, 0, len(memberships))
	for _, m := range memberships {
		if m.DepartmentID != "" {
			directIDs = append(directIDs, m.DepartmentID)
		}
	}
	if len(directIDs) == 0 {
		return nil, nil
	}
	var depts []models.Department
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("id IN ?", directIDs).
		Find(&depts).Error; err != nil {
		return nil, fmt.Errorf("load user departments: %w", err)
	}
	seen := make(map[string]struct{}, len(depts)*3)
	out := make([]string, 0, len(depts)*3)
	for _, dept := range depts {
		// Path format is "/<rootId>/<childId>/.../<deptId>/".
		for _, seg := range strings.Split(dept.Path, "/") {
			if seg == "" {
				continue
			}
			if _, ok := seen[seg]; !ok {
				seen[seg] = struct{}{}
				out = append(out, seg)
			}
		}
		if _, ok := seen[dept.ID]; !ok {
			seen[dept.ID] = struct{}{}
			out = append(out, dept.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *PostgresScopeStore) userSCIMGroupIDs(ctx context.Context, tenantID, userID string) ([]string, error) {
	if !s.db.Migrator().HasTable(&models.SCIMGroupMember{}) {
		return nil, nil
	}
	var rows []models.SCIMGroupMember
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("user_id = ?", userID).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load user scim groups: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.GroupID != "" {
			out = append(out, r.GroupID)
		}
	}
	sort.Strings(out)
	return out, nil
}

func descendantFolderIDs(folders []models.Folder, rootPaths []string) []string {
	if len(rootPaths) == 0 || len(folders) == 0 {
		return nil
	}
	ids := make([]string, 0, len(folders))
	for _, folder := range folders {
		for _, prefix := range rootPaths {
			if prefix != "" && strings.HasPrefix(folder.Path, prefix) {
				ids = append(ids, folder.ID)
				break
			}
		}
	}
	sort.Strings(ids)
	return ids
}
