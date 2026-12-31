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
	db     *gorm.DB
	tables tablePresenceCache
}

func NewPostgresScopeStore(db *gorm.DB) *PostgresScopeStore {
	return &PostgresScopeStore{db: db}
}

func (s *PostgresScopeStore) hasTable(name string, model any) bool {
	return s.tables.hasTable(s.db, name, model)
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
		return ScopeSubject{Role: membership.Role, KnowledgeBaseIDs: ids, BypassSourceACL: true}, true, nil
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

	// Resolve B6-d department ancestors (downward org-tree inheritance) and
	// SCIM group IDs once in O(M * depth + G) for both folder ACLs and D4 source ACLs.
	deptIDs, err := s.userEffectiveDepartmentIDs(ctx, tenantID, userID)
	if err != nil {
		return ScopeSubject{}, false, err
	}
	groupIDs, err := s.userSCIMGroupIDs(ctx, tenantID, userID)
	if err != nil {
		return ScopeSubject{}, false, err
	}

	folderScopes, writableFolders, grantedKBs, err := s.folderScopeSubject(ctx, tenantID, userID, deptIDs, groupIDs, kbRoleByID)
	if err != nil {
		return ScopeSubject{}, false, err
	}
	for _, kbID := range grantedKBs {
		if !contains(ids, kbID) {
			ids = append(ids, kbID)
		}
	}

	sourceACLKBs, err := s.userSourceACLKnowledgeBaseIDs(ctx, tenantID, userID, deptIDs, groupIDs)
	if err != nil {
		return ScopeSubject{}, false, err
	}
	var sourceACLOnlyKBs map[string]bool
	for _, kbID := range sourceACLKBs {
		if !contains(ids, kbID) {
			ids = append(ids, kbID)
			if sourceACLOnlyKBs == nil {
				sourceACLOnlyKBs = make(map[string]bool)
			}
			sourceACLOnlyKBs[kbID] = true
		}
	}

	sourceACLRestrictedKBs, err := s.sourceACLRestrictedKnowledgeBases(ctx, tenantID, ids)
	if err != nil {
		return ScopeSubject{}, false, err
	}

	return ScopeSubject{
		Role:                   membership.Role,
		KnowledgeBaseIDs:       ids,
		FolderScopes:           folderScopes,
		WritableFolderIDs:      writableFolders,
		EffectiveDepartmentIDs: deptIDs,
		EffectiveGroupIDs:      groupIDs,
		SourceACLRestrictedKBs: sourceACLRestrictedKBs,
		SourceACLOnlyKBs:       sourceACLOnlyKBs,
	}, true, nil
}

func (s *PostgresScopeStore) folderScopeSubject(ctx context.Context, tenantID, userID string, deptIDs, groupIDs []string, kbRoleByID map[string]string) (map[string]FolderAccess, map[string][]string, []string, error) {
	if !s.hasTable("folders", &models.Folder{}) || !s.hasTable("folder_acl_entries", &models.FolderACLEntry{}) {
		return nil, nil, nil, nil
	}

	var (
		entries       []models.FolderACLEntry
		kbList        []string
		folders       []models.Folder
		folderBatches int
	)
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		entrySeen := make(map[[5]string]struct{})
		appendEntries := func(part []models.FolderACLEntry) {
			for _, entry := range part {
				key := [5]string{
					entry.KnowledgeBaseID,
					entry.FolderID,
					entry.EffectivePrincipalType(),
					entry.EffectivePrincipalID(),
					entry.Role,
				}
				if _, dup := entrySeen[key]; dup {
					continue
				}
				entrySeen[key] = struct{}{}
				entries = append(entries, entry)
			}
		}
		var userEntries []models.FolderACLEntry
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("((principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?))",
				models.FolderACLPrincipalUser, userID, userID).
			Find(&userEntries).Error; err != nil {
			return fmt.Errorf("load user folder acl entries: %w", err)
		}
		appendEntries(userEntries)
		if err := forEachIDBatch(deptIDs, authzInBatchSize, func(batch []string) error {
			var part []models.FolderACLEntry
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("principal_type = ? AND principal_id IN ?", models.FolderACLPrincipalDepartment, batch).
				Find(&part).Error; err != nil {
				return err
			}
			appendEntries(part)
			return nil
		}); err != nil {
			return fmt.Errorf("load user folder acl entries: %w", err)
		}
		if err := forEachIDBatch(groupIDs, authzInBatchSize, func(batch []string) error {
			var part []models.FolderACLEntry
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("principal_type = ? AND principal_id IN ?", models.FolderACLPrincipalGroup, batch).
				Find(&part).Error; err != nil {
				return err
			}
			appendEntries(part)
			return nil
		}); err != nil {
			return fmt.Errorf("load user folder acl entries: %w", err)
		}
		if len(entries) == 0 {
			return nil
		}
		kbSet := make(map[string]struct{}, len(entries))
		kbList = make([]string, 0, len(entries))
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
			return nil
		}
		if err := forEachIDBatch(kbList, authzInBatchSize, func(batch []string) error {
			folderBatches++
			var part []models.Folder
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("knowledge_base_id IN ?", batch).
				Order("path").
				Find(&part).Error; err != nil {
				return err
			}
			folders = append(folders, part...)
			return nil
		}); err != nil {
			return fmt.Errorf("load folders for folder acl scope: %w", err)
		}
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(entries) == 0 || len(kbList) == 0 {
		return nil, nil, nil, nil
	}
	if folderBatches > 1 {
		sort.Slice(folders, func(i, j int) bool {
			if folders[i].Path != folders[j].Path {
				return folders[i].Path < folders[j].Path
			}
			return folders[i].ID < folders[j].ID
		})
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
	if len(chunkIDs) > 0 && s.hasTable("chunks", &models.Chunk{}) && s.hasTable("document_versions", &models.DocumentVersion{}) && s.hasTable("documents", &models.Document{}) {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return forEachIDBatch(chunkIDs, authzInBatchSize, func(batch []string) error {
				var rows []struct {
					ResourceID string `gorm:"column:resource_id"`
					FolderID   string `gorm:"column:folder_id"`
				}
				if err := tx.Table("chunks c").
					Select("c.id AS resource_id, COALESCE(d.folder_id, '') AS folder_id").
					Joins("JOIN document_versions dv ON dv.id = c.document_version_id").
					Joins("JOIN documents d ON d.id = dv.document_id").
					Where("c.tenant_id = ? AND dv.tenant_id = ? AND d.tenant_id = ? AND d.deleted_at IS NULL AND d.latest_version_id = c.document_version_id AND c.id IN ?",
						tenantID, tenantID, tenantID, batch).
					Scan(&rows).Error; err != nil {
					return err
				}
				for _, row := range rows {
					chunkFolders[row.ResourceID] = row.FolderID
				}
				return nil
			})
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve chunk folders: %w", err)
		}
	}
	if len(documentIDs) > 0 && s.hasTable("documents", &models.Document{}) {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return forEachIDBatch(documentIDs, authzInBatchSize, func(batch []string) error {
				var rows []struct {
					ResourceID string `gorm:"column:resource_id"`
					FolderID   string `gorm:"column:folder_id"`
				}
				if err := tenantdb.MustScoped(tx, tenantID).
					Model(&models.Document{}).
					Select("id AS resource_id, COALESCE(folder_id, '') AS folder_id").
					Where("deleted_at IS NULL AND id IN ?", batch).
					Scan(&rows).Error; err != nil {
					return err
				}
				for _, row := range rows {
					documentFolders[row.ResourceID] = row.FolderID
				}
				return nil
			})
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve document folders: %w", err)
		}
	}
	return chunkFolders, documentFolders, nil
}

func (s *PostgresScopeStore) userSourceACLKnowledgeBaseIDs(ctx context.Context, tenantID, userID string, deptIDs, groupIDs []string) ([]string, error) {
	if !s.hasTable("document_source_acls", &models.DocumentSourceACL{}) || !s.hasTable("documents", &models.Document{}) {
		return nil, nil
	}
	kbSet := make(map[string]struct{})
	addIDs := func(ids []string) {
		for _, id := range ids {
			if id != "" {
				kbSet[id] = struct{}{}
			}
		}
	}
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var userKBs []string
		if err := tx.Table("document_source_acls dsa").
			Select("DISTINCT dsa.knowledge_base_id").
			Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
			Where("dsa.tenant_id = ? AND dsa.principal_type = ? AND dsa.principal_id = ?", tenantID, models.FolderACLPrincipalUser, userID).
			Pluck("dsa.knowledge_base_id", &userKBs).Error; err != nil {
			return err
		}
		addIDs(userKBs)
		if err := forEachIDBatch(deptIDs, authzInBatchSize, func(batch []string) error {
			var part []string
			if err := tx.Table("document_source_acls dsa").
				Select("DISTINCT dsa.knowledge_base_id").
				Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
				Where("dsa.tenant_id = ? AND dsa.principal_type = ? AND dsa.principal_id IN ?", tenantID, models.FolderACLPrincipalDepartment, batch).
				Pluck("dsa.knowledge_base_id", &part).Error; err != nil {
				return err
			}
			addIDs(part)
			return nil
		}); err != nil {
			return err
		}
		return forEachIDBatch(groupIDs, authzInBatchSize, func(batch []string) error {
			var part []string
			if err := tx.Table("document_source_acls dsa").
				Select("DISTINCT dsa.knowledge_base_id").
				Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
				Where("dsa.tenant_id = ? AND dsa.principal_type = ? AND dsa.principal_id IN ?", tenantID, models.FolderACLPrincipalGroup, batch).
				Pluck("dsa.knowledge_base_id", &part).Error; err != nil {
				return err
			}
			addIDs(part)
			return nil
		})
	}); err != nil {
		return nil, fmt.Errorf("load source acl knowledge bases: %w", err)
	}
	kbIDs := make([]string, 0, len(kbSet))
	for id := range kbSet {
		kbIDs = append(kbIDs, id)
	}
	sort.Strings(kbIDs)
	return kbIDs, nil
}

func (s *PostgresScopeStore) sourceACLRestrictedKnowledgeBases(ctx context.Context, tenantID string, kbIDs []string) (map[string]bool, error) {
	if len(kbIDs) == 0 || !s.hasTable("documents", &models.Document{}) || !s.hasTable("document_source_acls", &models.DocumentSourceACL{}) {
		return nil, nil
	}
	out := make(map[string]bool)
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		return forEachIDBatch(kbIDs, authzInBatchSize, func(batch []string) error {
			var part []string
			if err := tenantdb.MustScoped(tx, tenantID).
				Model(&models.Document{}).
				Distinct("knowledge_base_id").
				Where("knowledge_base_id IN ? AND source_acl_enforced = ? AND deleted_at IS NULL", batch, true).
				Pluck("knowledge_base_id", &part).Error; err != nil {
				return err
			}
			for _, kbID := range part {
				out[kbID] = true
			}
			return nil
		})
	}); err != nil {
		return nil, fmt.Errorf("load source acl restricted knowledge bases: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ResolveResourceAccess resolves folder ownership and D4 source-ACL
// admissibility for chunks and documents in bounded batched queries (O(n),
// zero N+1).
func (s *PostgresScopeStore) ResolveResourceAccess(ctx context.Context, scope AuthorizationScope, chunkIDs, documentIDs []string) (map[string]ResourceAccessMeta, map[string]ResourceAccessMeta, error) {
	chunkMeta := make(map[string]ResourceAccessMeta, len(chunkIDs))
	docMeta := make(map[string]ResourceAccessMeta, len(documentIDs))
	enforcedDocIDs := make([]string, 0)
	enforcedSeen := make(map[string]struct{})
	chunkToDoc := make(map[string]string, len(chunkIDs))

	if len(chunkIDs) > 0 && s.hasTable("chunks", &models.Chunk{}) && s.hasTable("document_versions", &models.DocumentVersion{}) && s.hasTable("documents", &models.Document{}) {
		if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
			return forEachIDBatch(chunkIDs, authzInBatchSize, func(batch []string) error {
				var rows []struct {
					ResourceID        string `gorm:"column:resource_id"`
					DocumentID        string `gorm:"column:document_id"`
					KnowledgeBaseID   string `gorm:"column:knowledge_base_id"`
					FolderID          string `gorm:"column:folder_id"`
					SourceACLEnforced bool   `gorm:"column:source_acl_enforced"`
				}
				if err := tx.Table("chunks c").
					Select("c.id AS resource_id, d.id AS document_id, d.knowledge_base_id AS knowledge_base_id, COALESCE(d.folder_id, '') AS folder_id, d.source_acl_enforced AS source_acl_enforced").
					Joins("JOIN document_versions dv ON dv.id = c.document_version_id").
					Joins("JOIN documents d ON d.id = dv.document_id").
					Where("c.tenant_id = ? AND dv.tenant_id = ? AND d.tenant_id = ? AND d.deleted_at IS NULL AND d.latest_version_id = c.document_version_id AND c.id IN ?",
						scope.TenantID, scope.TenantID, scope.TenantID, batch).
					Scan(&rows).Error; err != nil {
					return err
				}
				for _, row := range rows {
					chunkMeta[row.ResourceID] = ResourceAccessMeta{
						KnowledgeBaseID:   row.KnowledgeBaseID,
						FolderID:          row.FolderID,
						SourceACLEnforced: row.SourceACLEnforced,
					}
					chunkToDoc[row.ResourceID] = row.DocumentID
					if row.SourceACLEnforced {
						if _, seen := enforcedSeen[row.DocumentID]; !seen {
							enforcedSeen[row.DocumentID] = struct{}{}
							enforcedDocIDs = append(enforcedDocIDs, row.DocumentID)
						}
					}
				}
				return nil
			})
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve chunk access: %w", err)
		}
	}
	if len(documentIDs) > 0 && s.hasTable("documents", &models.Document{}) {
		if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
			return forEachIDBatch(documentIDs, authzInBatchSize, func(batch []string) error {
				var rows []struct {
					ResourceID        string `gorm:"column:resource_id"`
					KnowledgeBaseID   string `gorm:"column:knowledge_base_id"`
					FolderID          string `gorm:"column:folder_id"`
					SourceACLEnforced bool   `gorm:"column:source_acl_enforced"`
				}
				if err := tenantdb.MustScoped(tx, scope.TenantID).
					Model(&models.Document{}).
					Select("id AS resource_id, knowledge_base_id AS knowledge_base_id, COALESCE(folder_id, '') AS folder_id, source_acl_enforced").
					Where("deleted_at IS NULL AND id IN ?", batch).
					Scan(&rows).Error; err != nil {
					return err
				}
				for _, row := range rows {
					docMeta[row.ResourceID] = ResourceAccessMeta{
						KnowledgeBaseID:   row.KnowledgeBaseID,
						FolderID:          row.FolderID,
						SourceACLEnforced: row.SourceACLEnforced,
					}
					if row.SourceACLEnforced {
						if _, seen := enforcedSeen[row.ResourceID]; !seen {
							enforcedSeen[row.ResourceID] = struct{}{}
							enforcedDocIDs = append(enforcedDocIDs, row.ResourceID)
						}
					}
				}
				return nil
			})
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve document access: %w", err)
		}
	}
	if len(enforcedDocIDs) > 0 && !scope.BypassSourceACL && s.hasTable("document_source_acls", &models.DocumentSourceACL{}) {
		allowedSet := make(map[string]struct{})
		addAllowed := func(ids []string) {
			for _, id := range ids {
				allowedSet[id] = struct{}{}
			}
		}
		if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
			return forEachIDBatch(enforcedDocIDs, authzInBatchSize, func(docBatch []string) error {
				var userAllowed []string
				if err := tenantdb.MustScoped(tx, scope.TenantID).
					Model(&models.DocumentSourceACL{}).
					Distinct("document_id").
					Where("document_id IN ? AND principal_type = ? AND principal_id = ?",
						docBatch, models.FolderACLPrincipalUser, scope.SubjectID).
					Pluck("document_id", &userAllowed).Error; err != nil {
					return err
				}
				addAllowed(userAllowed)

				if err := forEachIDBatch(scope.EffectiveDepartmentIDs, authzInBatchSize, func(deptBatch []string) error {
					var deptAllowed []string
					if err := tenantdb.MustScoped(tx, scope.TenantID).
						Model(&models.DocumentSourceACL{}).
						Distinct("document_id").
						Where("document_id IN ? AND principal_type = ? AND principal_id IN ?",
							docBatch, models.FolderACLPrincipalDepartment, deptBatch).
						Pluck("document_id", &deptAllowed).Error; err != nil {
						return err
					}
					addAllowed(deptAllowed)
					return nil
				}); err != nil {
					return err
				}

				return forEachIDBatch(scope.EffectiveGroupIDs, authzInBatchSize, func(groupBatch []string) error {
					var groupAllowed []string
					if err := tenantdb.MustScoped(tx, scope.TenantID).
						Model(&models.DocumentSourceACL{}).
						Distinct("document_id").
						Where("document_id IN ? AND principal_type = ? AND principal_id IN ?",
							docBatch, models.FolderACLPrincipalGroup, groupBatch).
						Pluck("document_id", &groupAllowed).Error; err != nil {
						return err
					}
					addAllowed(groupAllowed)
					return nil
				})
			})
		}); err != nil {
			return nil, nil, fmt.Errorf("resolve document source acl grants: %w", err)
		}
		for docID, m := range docMeta {
			if m.SourceACLEnforced {
				_, m.SourceACLAllowed = allowedSet[docID]
				docMeta[docID] = m
			}
		}
		for chunkID, m := range chunkMeta {
			if m.SourceACLEnforced {
				_, m.SourceACLAllowed = allowedSet[chunkToDoc[chunkID]]
				chunkMeta[chunkID] = m
			}
		}
	}
	return chunkMeta, docMeta, nil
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
	if !s.hasTable("departments", &models.Department{}) || !s.hasTable("department_members", &models.DepartmentMember{}) {
		return nil, nil
	}
	var depts []models.Department
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var memberships []models.DepartmentMember
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("user_id = ?", userID).
			Find(&memberships).Error; err != nil {
			return fmt.Errorf("load user department memberships: %w", err)
		}
		if len(memberships) == 0 {
			return nil
		}
		directIDs := make([]string, 0, len(memberships))
		for _, m := range memberships {
			if m.DepartmentID != "" {
				directIDs = append(directIDs, m.DepartmentID)
			}
		}
		if len(directIDs) == 0 {
			return nil
		}
		if err := forEachIDBatch(directIDs, authzInBatchSize, func(batch []string) error {
			var part []models.Department
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("id IN ?", batch).
				Find(&part).Error; err != nil {
				return err
			}
			depts = append(depts, part...)
			return nil
		}); err != nil {
			return fmt.Errorf("load user departments: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(depts) == 0 {
		return nil, nil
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
	if !s.hasTable("scim_group_members", &models.SCIMGroupMember{}) {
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
