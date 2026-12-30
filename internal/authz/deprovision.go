package authz

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	deprovisionTableCacheLimit = 64
	deprovisionKBBatchSize     = 500
)

// DeprovisionMemberOptions controls which tenant-scoped access artifacts are
// cleaned up by DeprovisionTenantMemberTx.
type DeprovisionMemberOptions struct {
	// Now overrides the timestamp recorded in revoked_at and updated_at.
	// When zero, nowUTC() is used.
	Now time.Time

	// DeleteMembership removes the user's tenant membership row in memberships.
	DeleteMembership bool

	// RevokeSessions revokes active auth_sessions rows for this user in the tenant.
	RevokeSessions bool

	// RevokeAPIKeys revokes active api_keys rows created by this user in the tenant.
	RevokeAPIKeys bool

	// UpdateSCIMUserInactive sets scim_users.active = false for this user in the
	// tenant when the scim_users table is present.
	UpdateSCIMUserInactive bool

	// BumpKnowledgeBaseACLVersion increments knowledge_bases.acl_version for
	// every KB in the tenant where this user held a KB membership, folder ACL,
	// or document source ACL.
	BumpKnowledgeBaseACLVersion bool
}

// DefaultDeprovisionOptions returns the canonical full deprovisioning policy
// shared across manual member removal, SCIM, LDAP, and access reviews.
func DefaultDeprovisionOptions(now time.Time) DeprovisionMemberOptions {
	return DeprovisionMemberOptions{
		Now:                         now,
		DeleteMembership:            true,
		RevokeSessions:              true,
		RevokeAPIKeys:               true,
		BumpKnowledgeBaseACLVersion: true,
	}
}

// DeprovisionResult summarizes the tenant-scoped access artifacts cleaned up by
// DeprovisionTenantMemberTx.
type DeprovisionResult struct {
	MembershipsDeleted        int64
	KBMembershipsDeleted      int64
	DepartmentMembersDeleted  int64
	SCIMGroupMembersDeleted   int64
	FolderACLsDeleted         int64
	DocumentSourceACLsDeleted int64
	SessionsRevoked           int64
	APIKeysRevoked            int64
	SCIMUsersDeactivated      int64
	AffectedKnowledgeBaseIDs  []string
}

// deprovisionTables memoizes positive Migrator().HasTable checks per database
// handle (falling back to the comparable Dialector pointer inside GORM
// transactions where ConnPool is *sql.Tx rather than *sql.DB). Negative results
// are never cached so tables migrated later (e.g. in tests) are immediately
// discovered, and the map is bounded so ephemeral test pools cannot accumulate
// unbounded entries.
var (
	deprovisionTablesMu sync.RWMutex
	deprovisionTables   = map[any]map[string]struct{}{}
)

func deprovisionCacheKey(tx *gorm.DB) any {
	if tx == nil || tx.Config == nil {
		return nil
	}
	if pool := tx.Config.ConnPool; pool != nil {
		if db, ok := pool.(*sql.DB); ok && db != nil {
			return db
		}
		if getter, ok := pool.(gorm.GetDBConnector); ok {
			if db, err := getter.GetDBConn(); err == nil && db != nil {
				return db
			}
		}
	}
	if tx.Dialector != nil {
		t := reflect.TypeOf(tx.Dialector)
		if t != nil && t.Comparable() {
			return tx.Dialector
		}
	}
	return nil
}

func hasDeprovisionTable(tx *gorm.DB, tableName string, model any) bool {
	if tx == nil {
		return false
	}
	cacheKey := deprovisionCacheKey(tx)
	if cacheKey != nil {
		deprovisionTablesMu.RLock()
		if present, ok := deprovisionTables[cacheKey]; ok {
			if _, hit := present[tableName]; hit {
				deprovisionTablesMu.RUnlock()
				return true
			}
		}
		deprovisionTablesMu.RUnlock()
	}
	if !tx.Migrator().HasTable(model) {
		return false
	}
	if cacheKey != nil {
		deprovisionTablesMu.Lock()
		if len(deprovisionTables) >= deprovisionTableCacheLimit {
			if _, exists := deprovisionTables[cacheKey]; !exists {
				deprovisionTables = map[any]map[string]struct{}{}
			}
		}
		present, ok := deprovisionTables[cacheKey]
		if !ok {
			present = map[string]struct{}{}
			deprovisionTables[cacheKey] = present
		}
		present[tableName] = struct{}{}
		deprovisionTablesMu.Unlock()
	}
	return true
}

// DeprovisionTenantMemberTx removes all tenant-scoped grants and revokes active
// credentials for one user inside an existing tenant transaction.
//
// Callers are responsible for enforcing last-owner and role-escalation checks
// before calling this helper, and for bumping the tenant authorization revision
// after the transaction commits.
func DeprovisionTenantMemberTx(tx *gorm.DB, tenantID, userID string, opts DeprovisionMemberOptions) (DeprovisionResult, error) {
	var result DeprovisionResult
	if tx == nil {
		return result, errors.New("deprovision tenant member: nil transaction")
	}
	tenantID = strings.TrimSpace(tenantID)
	userID = strings.TrimSpace(userID)
	if tenantID == "" || userID == "" {
		return result, errors.New("deprovision tenant member: tenantID and userID are required")
	}
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = nowUTC()
	}

	affectedKBSet := map[string]struct{}{}
	recordAffectedKBs := func(ids []string) {
		for _, id := range ids {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				affectedKBSet[trimmed] = struct{}{}
			}
		}
	}

	if opts.DeleteMembership && hasDeprovisionTable(tx, "memberships", &models.Membership{}) {
		res := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.Membership{})
		if res.Error != nil {
			return result, fmt.Errorf("delete tenant membership: %w", res.Error)
		}
		result.MembershipsDeleted = res.RowsAffected
	}

	if hasDeprovisionTable(tx, "knowledge_base_members", &models.KnowledgeBaseMember{}) &&
		hasDeprovisionTable(tx, "knowledge_bases", &models.KnowledgeBase{}) {
		if opts.BumpKnowledgeBaseACLVersion {
			var kbIDs []string
			if err := tx.Table("knowledge_base_members kbm").
				Select("DISTINCT kbm.knowledge_base_id").
				Joins("JOIN knowledge_bases kb ON kb.id = kbm.knowledge_base_id").
				Where("kb.tenant_id = ? AND kbm.user_id = ?", tenantID, userID).
				Scan(&kbIDs).Error; err != nil {
				return result, fmt.Errorf("list user knowledge bases: %w", err)
			}
			recordAffectedKBs(kbIDs)
		}
		res := tx.Where("user_id = ? AND knowledge_base_id IN (SELECT id FROM knowledge_bases WHERE tenant_id = ?)", userID, tenantID).
			Delete(&models.KnowledgeBaseMember{})
		if res.Error != nil {
			return result, fmt.Errorf("delete knowledge base memberships: %w", res.Error)
		}
		result.KBMembershipsDeleted = res.RowsAffected
	}

	if hasDeprovisionTable(tx, "department_members", &models.DepartmentMember{}) {
		res := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.DepartmentMember{})
		if res.Error != nil {
			return result, fmt.Errorf("delete department memberships: %w", res.Error)
		}
		result.DepartmentMembersDeleted = res.RowsAffected
	}

	if hasDeprovisionTable(tx, "scim_group_members", &models.SCIMGroupMember{}) {
		res := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.SCIMGroupMember{})
		if res.Error != nil {
			return result, fmt.Errorf("delete scim group memberships: %w", res.Error)
		}
		result.SCIMGroupMembersDeleted = res.RowsAffected
	}

	if hasDeprovisionTable(tx, "folder_acl_entries", &models.FolderACLEntry{}) {
		if opts.BumpKnowledgeBaseACLVersion {
			var kbIDs []string
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.FolderACLEntry{}).
				Distinct("knowledge_base_id").
				Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)",
					models.FolderACLPrincipalUser, userID, userID).
				Pluck("knowledge_base_id", &kbIDs).Error; err != nil {
				return result, fmt.Errorf("list user folder acl knowledge bases: %w", err)
			}
			recordAffectedKBs(kbIDs)
		}
		res := tenantdb.MustScoped(tx, tenantID).
			Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)",
				models.FolderACLPrincipalUser, userID, userID).
			Delete(&models.FolderACLEntry{})
		if res.Error != nil {
			return result, fmt.Errorf("delete folder acl entries: %w", res.Error)
		}
		result.FolderACLsDeleted = res.RowsAffected
	}

	if hasDeprovisionTable(tx, "document_source_acls", &models.DocumentSourceACL{}) {
		if opts.BumpKnowledgeBaseACLVersion {
			var kbIDs []string
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentSourceACL{}).
				Distinct("knowledge_base_id").
				Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalUser, userID).
				Pluck("knowledge_base_id", &kbIDs).Error; err != nil {
				return result, fmt.Errorf("list user document source acl knowledge bases: %w", err)
			}
			recordAffectedKBs(kbIDs)
		}
		res := tenantdb.MustScoped(tx, tenantID).
			Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalUser, userID).
			Delete(&models.DocumentSourceACL{})
		if res.Error != nil {
			return result, fmt.Errorf("delete document source acls: %w", res.Error)
		}
		result.DocumentSourceACLsDeleted = res.RowsAffected
	}

	if opts.BumpKnowledgeBaseACLVersion && len(affectedKBSet) > 0 && hasDeprovisionTable(tx, "knowledge_bases", &models.KnowledgeBase{}) {
		kbIDs := make([]string, 0, len(affectedKBSet))
		for id := range affectedKBSet {
			kbIDs = append(kbIDs, id)
		}
		sort.Strings(kbIDs)
		result.AffectedKnowledgeBaseIDs = kbIDs
		for start := 0; start < len(kbIDs); start += deprovisionKBBatchSize {
			end := start + deprovisionKBBatchSize
			if end > len(kbIDs) {
				end = len(kbIDs)
			}
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.KnowledgeBase{}).
				Where("id IN ?", kbIDs[start:end]).
				UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error; err != nil {
				return result, fmt.Errorf("bump knowledge base acl versions: %w", err)
			}
		}
	}

	if opts.RevokeSessions && hasDeprovisionTable(tx, "auth_sessions", &models.AuthSession{}) {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.AuthSession{}).
			Where("user_id = ? AND revoked_at IS NULL", userID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if res.Error != nil {
			return result, fmt.Errorf("revoke tenant sessions: %w", res.Error)
		}
		result.SessionsRevoked = res.RowsAffected
	}

	if opts.RevokeAPIKeys && hasDeprovisionTable(tx, "api_keys", &models.APIKey{}) {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.APIKey{}).
			Where("created_by = ? AND revoked_at IS NULL", userID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if res.Error != nil {
			return result, fmt.Errorf("revoke tenant api keys: %w", res.Error)
		}
		result.APIKeysRevoked = res.RowsAffected
	}

	if opts.UpdateSCIMUserInactive && hasDeprovisionTable(tx, "scim_users", &models.SCIMUser{}) {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.SCIMUser{}).
			Where("user_id = ? AND active = ?", userID, true).
			Updates(map[string]any{"active": false, "updated_at": now})
		if res.Error != nil {
			return result, fmt.Errorf("deactivate scim user: %w", res.Error)
		}
		result.SCIMUsersDeactivated = res.RowsAffected
	}

	return result, nil
}
