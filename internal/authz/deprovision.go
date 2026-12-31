package authz

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const deprovisionKBBatchSize = 500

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
	// tenant.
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

	if opts.DeleteMembership {
		res := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.Membership{})
		if res.Error != nil {
			return result, fmt.Errorf("delete tenant membership: %w", res.Error)
		}
		result.MembershipsDeleted = res.RowsAffected
	}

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
	kbRes := tx.Where("user_id = ? AND knowledge_base_id IN (SELECT id FROM knowledge_bases WHERE tenant_id = ?)", userID, tenantID).
		Delete(&models.KnowledgeBaseMember{})
	if kbRes.Error != nil {
		return result, fmt.Errorf("delete knowledge base memberships: %w", kbRes.Error)
	}
	result.KBMembershipsDeleted = kbRes.RowsAffected

	deptRes := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.DepartmentMember{})
	if deptRes.Error != nil {
		return result, fmt.Errorf("delete department memberships: %w", deptRes.Error)
	}
	result.DepartmentMembersDeleted = deptRes.RowsAffected

	scimGrpRes := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Delete(&models.SCIMGroupMember{})
	if scimGrpRes.Error != nil {
		return result, fmt.Errorf("delete scim group memberships: %w", scimGrpRes.Error)
	}
	result.SCIMGroupMembersDeleted = scimGrpRes.RowsAffected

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
	folderACLRes := tenantdb.MustScoped(tx, tenantID).
		Where("(principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)",
			models.FolderACLPrincipalUser, userID, userID).
		Delete(&models.FolderACLEntry{})
	if folderACLRes.Error != nil {
		return result, fmt.Errorf("delete folder acl entries: %w", folderACLRes.Error)
	}
	result.FolderACLsDeleted = folderACLRes.RowsAffected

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
	sourceACLRes := tenantdb.MustScoped(tx, tenantID).
		Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalUser, userID).
		Delete(&models.DocumentSourceACL{})
	if sourceACLRes.Error != nil {
		return result, fmt.Errorf("delete document source acls: %w", sourceACLRes.Error)
	}
	result.DocumentSourceACLsDeleted = sourceACLRes.RowsAffected

	if opts.BumpKnowledgeBaseACLVersion && len(affectedKBSet) > 0 {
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

	if opts.RevokeSessions {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.AuthSession{}).
			Where("user_id = ? AND revoked_at IS NULL", userID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if res.Error != nil {
			return result, fmt.Errorf("revoke tenant sessions: %w", res.Error)
		}
		result.SessionsRevoked = res.RowsAffected
	}

	if opts.RevokeAPIKeys {
		res := tenantdb.MustScoped(tx, tenantID).Model(&models.APIKey{}).
			Where("created_by = ? AND revoked_at IS NULL", userID).
			Updates(map[string]any{"revoked_at": &now, "updated_at": now})
		if res.Error != nil {
			return result, fmt.Errorf("revoke tenant api keys: %w", res.Error)
		}
		result.APIKeysRevoked = res.RowsAffected
	}

	if opts.UpdateSCIMUserInactive {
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
