package identity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func (s *Service) scimRoleByGroup() map[string]string {
	return parseGroupRoleMapWith(s.cfg.SCIM.GroupRoleMap, normalizeSCIMGroupKey)
}

func normalizeSCIMGroupKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func scimGroupCandidates(value string) []string {
	normalized := normalizeSCIMGroupKey(value)
	if normalized == "" {
		return nil
	}
	return []string{normalized}
}

func (s *Service) resolveSCIMRole(groupKeys []string) (string, bool) {
	roleByGroup := s.scimRoleByGroup()
	if len(roleByGroup) > 0 {
		return resolveMappedRole(groupKeys, roleByGroup, s.cfg.SCIM.DefaultRole, scimGroupCandidates)
	}
	return firstNonEmpty(strings.ToLower(strings.TrimSpace(s.cfg.SCIM.DefaultRole)), "member"), true
}

// syncSCIMUserRolesTx recomputes effective tenant memberships for the affected
// SCIM users in O(U + M) using batched queries and enforces last-owner safety.
func (s *Service) syncSCIMUserRolesTx(tx *gorm.DB, tenantID string, userIDs []string, actor SCIMPrincipal, reasonPrefix string) (bool, error) {
	userIDs = dedupeStrings(userIDs)
	if len(userIDs) == 0 {
		return false, nil
	}
	var scimUsers []models.SCIMUser
	if err := tx.Where("tenant_id = ? AND user_id IN ?", tenantID, userIDs).Find(&scimUsers).Error; err != nil {
		return false, fmt.Errorf("load scim users for role sync: %w", err)
	}
	scimByID := make(map[string]models.SCIMUser, len(scimUsers))
	for _, row := range scimUsers {
		scimByID[row.UserID] = row
	}

	var groupMemberships []struct {
		UserID      string
		DisplayName string
		ExternalID  string
	}
	if err := tx.Table("scim_group_members m").
		Select("m.user_id, g.display_name, g.external_id").
		Joins("JOIN scim_groups g ON g.id = m.group_id AND g.tenant_id = m.tenant_id").
		Where("m.tenant_id = ? AND m.user_id IN ?", tenantID, userIDs).
		Scan(&groupMemberships).Error; err != nil {
		return false, fmt.Errorf("load scim group memberships for role sync: %w", err)
	}
	groupKeysByUser := make(map[string][]string, len(userIDs))
	for _, row := range groupMemberships {
		if row.DisplayName != "" {
			groupKeysByUser[row.UserID] = append(groupKeysByUser[row.UserID], row.DisplayName)
		}
		if row.ExternalID != "" {
			groupKeysByUser[row.UserID] = append(groupKeysByUser[row.UserID], row.ExternalID)
		}
	}

	var existingRows []models.Membership
	if err := tx.Where("tenant_id = ? AND user_id IN ?", tenantID, userIDs).Find(&existingRows).Error; err != nil {
		return false, fmt.Errorf("load existing memberships for scim role sync: %w", err)
	}
	existingByUser := make(map[string]models.Membership, len(existingRows))
	for _, row := range existingRows {
		existingByUser[row.UserID] = row
	}

	var remainingOwners int64
	if err := tx.Model(&models.Membership{}).
		Where("tenant_id = ? AND role = ?", tenantID, "owner").
		Count(&remainingOwners).Error; err != nil {
		return false, fmt.Errorf("count tenant owners: %w", err)
	}

	now := time.Now().UTC()
	changed := false
	for _, userID := range userIDs {
		scimUser, exists := scimByID[userID]
		desiredRole := ""
		if exists && scimUser.Active {
			if role, ok := s.resolveSCIMRole(groupKeysByUser[userID]); ok {
				desiredRole = role
			}
		}
		existing, hasMembership := existingByUser[userID]
		switch {
		case desiredRole == "" && hasMembership:
			if existing.Role == "owner" && remainingOwners <= 1 {
				return false, newSCIMError(http.StatusBadRequest, "mutability", "the last tenant owner cannot be deactivated or removed")
			}
			if existing.Role == "owner" {
				remainingOwners--
			}
			if _, err := authz.DeprovisionTenantMemberTx(tx, tenantID, userID, authz.DefaultDeprovisionOptions(now)); err != nil {
				return false, err
			}
			if err := tx.Create(&models.AuditLog{
				TenantID:     tenantID,
				ActorID:      actor.ActorID,
				Action:       "remove_member",
				ResourceType: "membership",
				ResourceID:   userID,
				Allowed:      true,
				Reason:       fmt.Sprintf("token=%s;%s:deprovisioned", actor.TokenID, reasonPrefix),
				RequestID:    truncate(actor.RequestID, 128),
				IPAddress:    truncate(actor.IPAddress, 128),
				UserAgent:    truncate(actor.UserAgent, 512),
			}).Error; err != nil {
				return false, fmt.Errorf("record scim member removal audit: %w", err)
			}
			changed = true

		case desiredRole != "" && !hasMembership:
			membership := models.Membership{
				TenantID:  tenantID,
				UserID:    userID,
				Role:      desiredRole,
				CreatedAt: now,
				UpdatedAt: now,
			}
			if err := tx.Create(&membership).Error; err != nil {
				return false, fmt.Errorf("create scim membership: %w", err)
			}
			if desiredRole == "owner" {
				remainingOwners++
			}
			if err := tx.Create(&models.AuditLog{
				TenantID:     tenantID,
				ActorID:      actor.ActorID,
				Action:       "add_member",
				ResourceType: "membership",
				ResourceID:   userID,
				Allowed:      true,
				Reason:       fmt.Sprintf("token=%s;%s:role=%s", actor.TokenID, reasonPrefix, desiredRole),
				RequestID:    truncate(actor.RequestID, 128),
				IPAddress:    truncate(actor.IPAddress, 128),
				UserAgent:    truncate(actor.UserAgent, 512),
			}).Error; err != nil {
				return false, fmt.Errorf("record scim member add audit: %w", err)
			}
			changed = true

		case desiredRole != "" && hasMembership && existing.Role != desiredRole:
			if existing.Role == "owner" && desiredRole != "owner" && remainingOwners <= 1 {
				return false, newSCIMError(http.StatusBadRequest, "mutability", "the last tenant owner cannot be demoted")
			}
			if existing.Role == "owner" && desiredRole != "owner" {
				remainingOwners--
			} else if existing.Role != "owner" && desiredRole == "owner" {
				remainingOwners++
			}
			if err := tx.Model(&models.Membership{}).
				Where("tenant_id = ? AND user_id = ?", tenantID, userID).
				Updates(map[string]any{"role": desiredRole, "updated_at": now}).Error; err != nil {
				return false, fmt.Errorf("update scim membership role: %w", err)
			}
			if roleRank(desiredRole) < roleRank(existing.Role) {
				if err := revokeUserTenantSessions(tx, tenantID, userID, now); err != nil {
					return false, fmt.Errorf("revoke downgraded scim sessions: %w", err)
				}
			}
			if err := tx.Create(&models.AuditLog{
				TenantID:     tenantID,
				ActorID:      actor.ActorID,
				Action:       "update_member",
				ResourceType: "membership",
				ResourceID:   userID,
				Allowed:      true,
				Reason:       fmt.Sprintf("token=%s;%s:%s->%s", actor.TokenID, reasonPrefix, existing.Role, desiredRole),
				RequestID:    truncate(actor.RequestID, 128),
				IPAddress:    truncate(actor.IPAddress, 128),
				UserAgent:    truncate(actor.UserAgent, 512),
			}).Error; err != nil {
				return false, fmt.Errorf("record scim role update audit: %w", err)
			}
			changed = true
		}
	}
	return changed, nil
}

func guardNotLastTenantOwnerTx(tx *gorm.DB, tenantID, userID string) error {
	var membership models.Membership
	err := tx.Where("tenant_id = ? AND user_id = ?", tenantID, userID).First(&membership).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load membership for owner guard: %w", err)
	}
	if membership.Role != "owner" {
		return nil
	}
	var owners int64
	if err := tx.Model(&models.Membership{}).
		Where("tenant_id = ? AND role = ?", tenantID, "owner").
		Count(&owners).Error; err != nil {
		return fmt.Errorf("count tenant owners: %w", err)
	}
	if owners <= 1 {
		return newSCIMError(http.StatusBadRequest, "mutability", "the last tenant owner cannot be deactivated or removed")
	}
	return nil
}

func lockSCIMTenantTx(tx *gorm.DB, tenantID string) error {
	// Align advisory lock namespace with authz/membership_store, ldap_service,
	// and accessreview so concurrent SCIM, LDAP, and manual membership updates
	// serialize cleanly and cannot race past the last-owner guard.
	return persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout)
}

// syncGlobalUserFromSCIMTx propagates profile edits to the shared users row
// only when the user is exclusive to this tenant, preventing one tenant's SCIM
// client from altering another tenant's member profile.
//
// Under PostgreSQL TENANT_RLS_MODE=enforce, the runtime role (rag_app) runs
// under FORCE ROW LEVEL SECURITY on memberships and scim_users; without a
// separate BYPASSRLS maintenance DB handle, tenantdb.Unscoped cannot observe
// other tenants' rows in Postgres, so fail closed and skip overwriting users.
func syncGlobalUserFromSCIMTx(tx *gorm.DB, tenantID string, current models.SCIMUser, now time.Time) error {
	return syncGlobalUserFromSCIMWithMaintenanceTx(context.Background(), nil, tx, tenantID, current, now)
}

func (s *Service) syncGlobalUserFromSCIM(ctx context.Context, tx *gorm.DB, tenantID string, current models.SCIMUser, now time.Time) error {
	var maintDB *gorm.DB
	if s != nil && s.runtimeDB != nil && s.db != nil {
		maintDB = s.db
	}
	return syncGlobalUserFromSCIMWithMaintenanceTx(ctx, maintDB, tx, tenantID, current, now)
}

func syncGlobalUserFromSCIMWithMaintenanceTx(ctx context.Context, maintDB, tx *gorm.DB, tenantID string, current models.SCIMUser, now time.Time) error {
	checkDB := tx
	if tx != nil && tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		if maintDB != nil {
			checkDB = maintDB.WithContext(ctx)
		} else if tenantdb.CurrentRLSMode() == tenantdb.RLSModeEnforce {
			return nil
		}
	}
	var otherMemberships int64
	if err := tenantdb.Unscoped(checkDB, "scim: check cross-tenant memberships before global profile sync").
		Model(&models.Membership{}).
		Where("user_id = ? AND tenant_id <> ?", current.UserID, tenantID).
		Count(&otherMemberships).Error; err != nil {
		return fmt.Errorf("check cross-tenant memberships before profile sync: %w", err)
	}
	if otherMemberships > 0 {
		return nil
	}
	var otherSCIM int64
	if err := tenantdb.Unscoped(checkDB, "scim: check cross-tenant memberships before global profile sync").
		Model(&models.SCIMUser{}).
		Where("user_id = ? AND tenant_id <> ?", current.UserID, tenantID).
		Count(&otherSCIM).Error; err != nil {
		return fmt.Errorf("check cross-tenant scim users before profile sync: %w", err)
	}
	if otherSCIM > 0 {
		return nil
	}
	if err := tx.Model(&models.User{}).
		Where("id = ? AND auth_source <> ?", current.UserID, models.AuthSourceLocal).
		Updates(map[string]any{
			"email":        current.Email,
			"display_name": firstNonEmpty(current.DisplayName, current.UserName, current.Email),
			"updated_at":   now,
		}).Error; err != nil {
		return fmt.Errorf("sync global user from scim: %w", err)
	}
	return nil
}

func findOrCreateGlobalUserForSCIMTx(tx *gorm.DB, input SCIMUserInput, now time.Time) (models.User, error) {
	var existing models.User
	err := tx.Where("LOWER(email) = ? AND auth_source <> ?", strings.ToLower(input.Email), models.AuthSourceLocal).First(&existing).Error
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return models.User{}, fmt.Errorf("lookup user by email for scim: %w", err)
	}
	id, err := newIdentityID("usr")
	if err != nil {
		return models.User{}, err
	}
	user := models.User{
		ID:          id,
		Email:       input.Email,
		DisplayName: firstNonEmpty(input.DisplayName, input.UserName, input.Email),
		AuthSource:  models.AuthSourceExternal,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := tx.Create(&user).Error; err != nil {
		return models.User{}, fmt.Errorf("create global user for scim: %w", err)
	}
	return user, nil
}
