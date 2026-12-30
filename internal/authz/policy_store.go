package authz

import (
	"context"
	"errors"
	"fmt"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

type PostgresPolicyStore struct {
	db     *gorm.DB
	tables tablePresenceCache
}

func NewPostgresPolicyStore(db *gorm.DB) *PostgresPolicyStore {
	return &PostgresPolicyStore{db: db}
}

func (s *PostgresPolicyStore) hasTable(name string, model any) bool {
	return s.tables.hasTable(s.db, name, model)
}

func (s *PostgresPolicyStore) LoadTenantPolicy(ctx context.Context, tenantID string) (TenantPolicyData, error) {
	ctx = tenantdb.WithTenant(ctx, tenantID)
	var memberships []models.Membership
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Find(&memberships).Error; err != nil {
		return TenantPolicyData{}, fmt.Errorf("load tenant memberships: %w", err)
	}
	var knowledgeBases []models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Find(&knowledgeBases).Error; err != nil {
		return TenantPolicyData{}, fmt.Errorf("load tenant knowledge bases: %w", err)
	}
	kbIDs := make([]string, 0, len(knowledgeBases))
	for _, knowledgeBase := range knowledgeBases {
		kbIDs = append(kbIDs, knowledgeBase.ID)
	}
	var kbMembers []models.KnowledgeBaseMember
	var folders []models.Folder
	var folderACLEntries []models.FolderACLEntry
	if len(kbIDs) > 0 {
		if err := s.db.WithContext(ctx).Where("knowledge_base_id IN ?", kbIDs).Find(&kbMembers).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load knowledge base memberships: %w", err)
		}
		if s.hasTable("folders", &models.Folder{}) {
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
				Where("knowledge_base_id IN ?", kbIDs).
				Order("path").
				Find(&folders).Error; err != nil {
				return TenantPolicyData{}, fmt.Errorf("load tenant folders: %w", err)
			}
		}
		if s.hasTable("folder_acl_entries", &models.FolderACLEntry{}) {
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
				Where("knowledge_base_id IN ?", kbIDs).
				Find(&folderACLEntries).Error; err != nil {
				return TenantPolicyData{}, fmt.Errorf("load folder acl entries: %w", err)
			}
		}
	}
	var departments []models.Department
	if s.hasTable("departments", &models.Department{}) {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
			Order("depth ASC, path ASC").
			Find(&departments).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant departments: %w", err)
		}
	}
	var deptMembers []models.DepartmentMember
	if s.hasTable("department_members", &models.DepartmentMember{}) {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
			Find(&deptMembers).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant department members: %w", err)
		}
	}
	var scimGroupMembers []models.SCIMGroupMember
	if s.hasTable("scim_group_members", &models.SCIMGroupMember{}) {
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
			Find(&scimGroupMembers).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant scim group members: %w", err)
		}
	}
	var sourceACLGrants []SourceACLDiscoveryGrant
	if len(kbIDs) > 0 && s.hasTable("document_source_acls", &models.DocumentSourceACL{}) && s.hasTable("documents", &models.Document{}) {
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			return tx.Table("document_source_acls dsa").
				Select("DISTINCT dsa.knowledge_base_id, dsa.principal_type, dsa.principal_id").
				Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
				Where("dsa.tenant_id = ? AND dsa.knowledge_base_id IN ?", tenantID, kbIDs).
				Scan(&sourceACLGrants).Error
		}); err != nil {
			return TenantPolicyData{}, fmt.Errorf("load document source acl discovery grants: %w", err)
		}
	}
	return TenantPolicyData{
		Memberships:          memberships,
		KnowledgeBases:       knowledgeBases,
		KnowledgeBaseMembers: kbMembers,
		Folders:              folders,
		FolderACLEntries:     folderACLEntries,
		Departments:          departments,
		DepartmentMembers:    deptMembers,
		SCIMGroupMembers:     scimGroupMembers,
		SourceACLGrants:      sourceACLGrants,
	}, nil
}

func (s *PostgresPolicyStore) LoadFolderPath(ctx context.Context, tenantID, knowledgeBaseID, folderID string) (string, bool, error) {
	if !s.hasTable("folders", &models.Folder{}) {
		return "", false, nil
	}
	var folder models.Folder
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("knowledge_base_id = ? AND id = ?", knowledgeBaseID, folderID).
		First(&folder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("load folder path: %w", err)
	}
	return folder.Path, true, nil
}

func (s *PostgresPolicyStore) CurrentRevision(ctx context.Context, tenantID string) (int64, error) {
	ctx = tenantdb.WithTenant(ctx, tenantID)
	var row models.AuthorizationRevision
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row = models.AuthorizationRevision{TenantID: tenantID, Revision: 1}
			if createErr := s.db.WithContext(tenantdb.WithTenant(ctx, tenantID)).Create(&row).Error; createErr != nil {
				var existing models.AuthorizationRevision
				if lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&existing).Error; lookupErr == nil {
					return existing.Revision, nil
				}
				return 0, fmt.Errorf("create authorization revision: %w", createErr)
			}
			return row.Revision, nil
		}
		return 0, fmt.Errorf("load authorization revision: %w", err)
	}
	return row.Revision, nil
}

func (s *PostgresPolicyStore) BumpRevision(ctx context.Context, tenantID string) (int64, error) {
	var revision int64
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		result := tenantdb.MustScoped(tx, tenantID).Model(&models.AuthorizationRevision{}).Updates(map[string]any{"revision": gorm.Expr("revision + 1"), "updated_at": nowUTC()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			row := models.AuthorizationRevision{TenantID: tenantID, Revision: 1}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			revision = row.Revision
			return nil
		}
		var row models.AuthorizationRevision
		if err := tenantdb.MustScoped(tx, tenantID).First(&row).Error; err != nil {
			return err
		}
		revision = row.Revision
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}
