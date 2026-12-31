package authz

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const authzInBatchSize = 500

// forEachIDBatch deduplicates non-empty IDs while preserving first-seen order
// and invokes fn on chunks of at most batchSize elements so GORM IN (?)
// queries never hit database bind-parameter limits.
func forEachIDBatch(ids []string, batchSize int, fn func([]string) error) error {
	if len(ids) == 0 {
		return nil
	}
	if batchSize <= 0 {
		batchSize = authzInBatchSize
	}
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += batchSize {
		end := start + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		if err := fn(unique[start:end]); err != nil {
			return err
		}
	}
	return nil
}

type policyTableFlags struct {
	folders            bool
	folderACLs         bool
	departments        bool
	deptMembers        bool
	scimGroupMembers   bool
	documentSourceACLs bool
	documents          bool
}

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

func (s *PostgresPolicyStore) probePolicyTables() policyTableFlags {
	return policyTableFlags{
		folders:            s.hasTable("folders", &models.Folder{}),
		folderACLs:         s.hasTable("folder_acl_entries", &models.FolderACLEntry{}),
		departments:        s.hasTable("departments", &models.Department{}),
		deptMembers:        s.hasTable("department_members", &models.DepartmentMember{}),
		scimGroupMembers:   s.hasTable("scim_group_members", &models.SCIMGroupMember{}),
		documentSourceACLs: s.hasTable("document_source_acls", &models.DocumentSourceACL{}),
		documents:          s.hasTable("documents", &models.Document{}),
	}
}

func (s *PostgresPolicyStore) LoadTenantPolicy(ctx context.Context, tenantID string) (TenantPolicyData, error) {
	ctx = tenantdb.WithTenant(ctx, tenantID)
	// Probe optional tables before opening the snapshot transaction so SQLite
	// tests with SetMaxOpenConns(1) cannot deadlock inside Migrator().HasTable.
	tables := s.probePolicyTables()
	var data TenantPolicyData
	err := tenantdb.InReadOnlySnapshotTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var loadErr error
		data, loadErr = loadTenantPolicyTx(tx, tenantID, tables)
		return loadErr
	})
	if err != nil {
		return TenantPolicyData{}, err
	}
	return data, nil
}

// LoadTenantPolicySnapshot reads authorization_revisions and all 9 policy
// tables inside one repeatable-read read-only snapshot transaction so the
// rebuilt Casbin enforcer is tagged with the exact revision of the rows it
// projected.
func (s *PostgresPolicyStore) LoadTenantPolicySnapshot(ctx context.Context, tenantID string) (int64, TenantPolicyData, error) {
	ctx = tenantdb.WithTenant(ctx, tenantID)
	tables := s.probePolicyTables()
	var (
		revision        int64
		data            TenantPolicyData
		missingRevision bool
	)
	readSnapshot := func() error {
		missingRevision = false
		return tenantdb.InReadOnlySnapshotTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			var row models.AuthorizationRevision
			if err := tenantdb.MustScoped(tx, tenantID).First(&row).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					missingRevision = true
					return nil
				}
				return fmt.Errorf("load authorization revision: %w", err)
			}
			revision = row.Revision
			var loadErr error
			data, loadErr = loadTenantPolicyTx(tx, tenantID, tables)
			return loadErr
		})
	}
	if err := readSnapshot(); err != nil {
		return 0, TenantPolicyData{}, err
	}
	if missingRevision {
		// Initialize the tenant's revision row outside the read-only snapshot
		// transaction, then take one atomic snapshot containing both the
		// committed revision and all 9 policy tables.
		if _, err := s.CurrentRevision(ctx, tenantID); err != nil {
			return 0, TenantPolicyData{}, err
		}
		if err := readSnapshot(); err != nil {
			return 0, TenantPolicyData{}, err
		}
		if missingRevision {
			return 0, TenantPolicyData{}, fmt.Errorf("load authorization revision after init: %w", gorm.ErrRecordNotFound)
		}
	}
	return revision, data, nil
}

func loadTenantPolicyTx(tx *gorm.DB, tenantID string, tables policyTableFlags) (TenantPolicyData, error) {
	var memberships []models.Membership
	if err := tenantdb.MustScoped(tx, tenantID).Find(&memberships).Error; err != nil {
		return TenantPolicyData{}, fmt.Errorf("load tenant memberships: %w", err)
	}
	var knowledgeBases []models.KnowledgeBase
	if err := tenantdb.MustScoped(tx, tenantID).Find(&knowledgeBases).Error; err != nil {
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
		if err := forEachIDBatch(kbIDs, authzInBatchSize, func(batch []string) error {
			var part []models.KnowledgeBaseMember
			if err := tx.Where("knowledge_base_id IN ?", batch).Find(&part).Error; err != nil {
				return err
			}
			kbMembers = append(kbMembers, part...)
			return nil
		}); err != nil {
			return TenantPolicyData{}, fmt.Errorf("load knowledge base memberships: %w", err)
		}
		if tables.folders {
			folderBatches := 0
			if err := forEachIDBatch(kbIDs, authzInBatchSize, func(batch []string) error {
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
				return TenantPolicyData{}, fmt.Errorf("load tenant folders: %w", err)
			}
			if folderBatches > 1 {
				sort.Slice(folders, func(i, j int) bool {
					if folders[i].Path != folders[j].Path {
						return folders[i].Path < folders[j].Path
					}
					return folders[i].ID < folders[j].ID
				})
			}
		}
		if tables.folderACLs {
			if err := forEachIDBatch(kbIDs, authzInBatchSize, func(batch []string) error {
				var part []models.FolderACLEntry
				if err := tenantdb.MustScoped(tx, tenantID).
					Where("knowledge_base_id IN ?", batch).
					Find(&part).Error; err != nil {
					return err
				}
				folderACLEntries = append(folderACLEntries, part...)
				return nil
			}); err != nil {
				return TenantPolicyData{}, fmt.Errorf("load folder acl entries: %w", err)
			}
		}
	}
	var departments []models.Department
	if tables.departments {
		if err := tenantdb.MustScoped(tx, tenantID).
			Order("depth ASC, path ASC").
			Find(&departments).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant departments: %w", err)
		}
	}
	var deptMembers []models.DepartmentMember
	if tables.deptMembers {
		if err := tenantdb.MustScoped(tx, tenantID).
			Find(&deptMembers).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant department members: %w", err)
		}
	}
	var scimGroupMembers []models.SCIMGroupMember
	if tables.scimGroupMembers {
		if err := tenantdb.MustScoped(tx, tenantID).
			Find(&scimGroupMembers).Error; err != nil {
			return TenantPolicyData{}, fmt.Errorf("load tenant scim group members: %w", err)
		}
	}
	var sourceACLGrants []SourceACLDiscoveryGrant
	if len(kbIDs) > 0 && tables.documentSourceACLs && tables.documents {
		if err := forEachIDBatch(kbIDs, authzInBatchSize, func(batch []string) error {
			var part []SourceACLDiscoveryGrant
			if err := tx.Table("document_source_acls dsa").
				Select("DISTINCT dsa.knowledge_base_id, dsa.principal_type, dsa.principal_id").
				Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
				Where("dsa.tenant_id = ? AND dsa.knowledge_base_id IN ?", tenantID, batch).
				Scan(&part).Error; err != nil {
				return err
			}
			sourceACLGrants = append(sourceACLGrants, part...)
			return nil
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
			res := s.db.WithContext(tenantdb.WithTenant(ctx, tenantID)).
				Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "tenant_id"}}, DoNothing: true}).
				Create(&row)
			if res.Error != nil {
				return 0, fmt.Errorf("create authorization revision: %w", res.Error)
			}
			if res.RowsAffected == 0 {
				var existing models.AuthorizationRevision
				if lookupErr := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&existing).Error; lookupErr != nil {
					return 0, fmt.Errorf("load authorization revision after conflict: %w", lookupErr)
				}
				return existing.Revision, nil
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
