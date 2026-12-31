package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// LDAPSyncResult summarizes one directory-to-tenant reconciliation.
type LDAPSyncResult struct {
	Users   int `json:"users"`
	Created int `json:"created"`
	Updated int `json:"updated"`
	Removed int `json:"removed"`
}

// LoginLDAP verifies the password with a direct user bind, maps directory
// groups to a tenant role and opens the same session as every other login path.
func (s *Service) LoginLDAP(ctx context.Context, username, password, userAgent, ipAddress string) (SessionResult, error) {
	if !s.LDAPEnabled() {
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	directory, err := s.ldap.Authenticate(ctx, username, password)
	if err != nil {
		return SessionResult{}, err
	}
	role, ok := s.ldap.RoleForGroups(directory.Groups)
	if !ok {
		// Do not distinguish "user exists but has no mapped group" from a bad
		// password at the HTTP boundary.
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	user, membership, err := s.resolveLDAPUser(ctx, directory, role)
	if err != nil {
		return SessionResult{}, err
	}
	if user.MFAEnabled {
		return s.beginMFAChallenge(ctx, user, membership, userAgent, ipAddress, "login", "credential_type=session;auth_source=ldap")
	}
	return s.createSession(ctx, user, membership, userAgent, ipAddress)
}

// SyncLDAP applies the directory's current users and groups to the configured
// tenant. Users that disappeared from LDAP lose their membership and every
// session for that tenant, so deprovisioning is not delayed by token TTL.
func (s *Service) SyncLDAP(ctx context.Context) (LDAPSyncResult, error) {
	result := LDAPSyncResult{}
	if !s.LDAPEnabled() {
		return result, nil
	}
	users, err := s.ldap.ListUsers(ctx)
	if err != nil {
		// Never run deprovisioning against a failed or partial directory listing.
		return result, err
	}
	result.Users = len(users)
	seen := make([]string, 0, len(users))
	for _, directory := range users {
		role, ok := s.ldap.RoleForGroups(directory.Groups)
		if !ok {
			continue
		}
		user, membership, err := s.resolveLDAPUser(ctx, directory, role)
		if err != nil {
			if errors.Is(err, apperror.ErrForbidden) && !s.cfg.LDAP.AutoProvision {
				// Closed registration: only already-provisioned users are synced.
				continue
			}
			// Abort before deprovisioning so a partial sync cannot remove valid users.
			return result, err
		}
		if membership.CreatedAt.Equal(membership.UpdatedAt) {
			result.Created++
		} else {
			result.Updated++
		}
		seen = append(seen, user.ID)
	}
	if len(seen) == 0 {
		var existingLDAPCount int64
		if countErr := s.db.WithContext(ctx).Table("memberships m").
			Joins("JOIN users u ON u.id = m.user_id").
			Where("m.tenant_id = ? AND u.ldap_dn <> ''", s.cfg.LDAP.TenantID).
			Count(&existingLDAPCount).Error; countErr != nil {
			return result, fmt.Errorf("count active ldap users: %w", countErr)
		}
		if existingLDAPCount > 0 {
			if !s.cfg.LDAP.AllowEmptySyncDeprovision {
				return result, fmt.Errorf("%w: ldap sync returned 0 mapped users while %d active ldap memberships exist; refusing mass deprovisioning", apperror.ErrConflict, existingLDAPCount)
			}
			removed, err := s.removeDeprovisionedLDAPUsers(ctx, s.cfg.LDAP.TenantID, seen)
			if err != nil {
				return result, err
			}
			result.Removed = removed
		}
		return result, nil
	}
	removed, err := s.removeDeprovisionedLDAPUsers(ctx, s.cfg.LDAP.TenantID, seen)
	if err != nil {
		return result, err
	}
	result.Removed = removed
	return result, nil
}

func (s *Service) resolveLDAPUser(ctx context.Context, directory LDAPIdentity, role string) (models.User, models.Membership, error) {
	tenantID := strings.TrimSpace(directory.TenantID)
	if tenantID == "" {
		return models.User{}, models.Membership{}, apperror.ErrForbidden
	}
	var tenant models.Tenant
	if err := s.db.WithContext(ctx).First(&tenant, "id = ?", tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
		return models.User{}, models.Membership{}, fmt.Errorf("load ldap tenant: %w", err)
	}

	var user models.User
	err := s.db.WithContext(ctx).Where("ldap_dn = ?", directory.DN).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
		if directory.Email != "" {
			var byEmail models.User
			if lookupErr := s.db.WithContext(ctx).Where("LOWER(email) = ? AND auth_source <> ?", strings.ToLower(directory.Email), models.AuthSourceLocal).First(&byEmail).Error; lookupErr == nil {
				byEmail.LDAPDN = directory.DN
				byEmail.DisplayName = firstNonEmpty(directory.Name, byEmail.DisplayName)
				if updateErr := s.db.WithContext(ctx).Save(&byEmail).Error; updateErr != nil {
					return models.User{}, models.Membership{}, fmt.Errorf("link ldap identity: %w", updateErr)
				}
				user = byEmail
			} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
				return models.User{}, models.Membership{}, fmt.Errorf("lookup ldap user by email: %w", lookupErr)
			}
		}
		if user.ID == "" {
			if !s.cfg.LDAP.AutoProvision {
				return models.User{}, models.Membership{}, apperror.ErrForbidden
			}
			id, idErr := newIdentityID("usr")
			if idErr != nil {
				return models.User{}, models.Membership{}, idErr
			}
			email := firstNonEmpty(directory.Email, directory.Username+"@ldap.local")
			user = models.User{
				ID: id, Email: email,
				DisplayName: firstNonEmpty(directory.Name, directory.Username, email),
				LDAPDN:      directory.DN,
			}
			if createErr := s.db.WithContext(ctx).Create(&user).Error; createErr != nil {
				return models.User{}, models.Membership{}, fmt.Errorf("create ldap user: %w", createErr)
			}
		}
	} else if err != nil {
		return models.User{}, models.Membership{}, fmt.Errorf("load ldap user: %w", err)
	} else {
		updates := map[string]any{
			"email":        firstNonEmpty(directory.Email, user.Email),
			"display_name": firstNonEmpty(directory.Name, user.DisplayName),
			"ldap_dn":      directory.DN,
		}
		if err := s.db.WithContext(ctx).Model(&user).Updates(updates).Error; err != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("update ldap user: %w", err)
		}
	}

	if user.ID != "" {
		deactivated, err := s.scimUserDeactivated(ctx, tenantID, user.ID)
		if err != nil {
			return models.User{}, models.Membership{}, err
		}
		if deactivated {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
	}

	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", tenantID, user.ID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.User{}, models.Membership{}, fmt.Errorf("load ldap membership: %w", err)
		}
		if !s.cfg.LDAP.AutoProvision {
			return models.User{}, models.Membership{}, apperror.ErrForbidden
		}
		now := time.Now()
		membership = models.Membership{TenantID: tenantID, UserID: user.ID, Role: role, CreatedAt: now, UpdatedAt: now}
		if createErr := s.db.WithContext(ctx).Create(&membership).Error; createErr != nil {
			return models.User{}, models.Membership{}, fmt.Errorf("create ldap membership: %w", createErr)
		}
		if err := s.syncUserDepartmentsFromGroups(ctx, tenantID, user.ID, directory.Groups, models.DepartmentSourceLDAP); err != nil {
			return models.User{}, models.Membership{}, err
		}
		if err := s.notifyAuthorizationChanged(ctx, tenantID); err != nil {
			return models.User{}, models.Membership{}, err
		}
		return user, membership, nil
	}
	roleChanged := false
	if membership.Role != role {
		now := time.Now().UTC()
		if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
			if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
				return err
			}
			var live models.Membership
			if err := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", user.ID).First(&live).Error; err != nil {
				return fmt.Errorf("reload ldap membership: %w", err)
			}
			if live.Role == role {
				membership.Role = role
				return nil
			}
			if live.Role == "owner" && role != "owner" {
				var owners int64
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
					Where("role = ?", "owner").Count(&owners).Error; err != nil {
					return fmt.Errorf("count tenant owners: %w", err)
				}
				if owners <= 1 {
					return fmt.Errorf("%w: the last tenant owner cannot be demoted by ldap sync", apperror.ErrConflict)
				}
			}
			if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
				Where("user_id = ?", user.ID).
				Updates(map[string]any{"role": role, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("update ldap membership role: %w", err)
			}
			if roleRank(role) < roleRank(live.Role) {
				if err := revokeUserTenantSessions(tx, tenantID, user.ID, now); err != nil {
					return fmt.Errorf("revoke downgraded ldap sessions: %w", err)
				}
			}
			membership.Role = role
			roleChanged = true
			return nil
		}); err != nil {
			return models.User{}, models.Membership{}, err
		}
	}
	if err := s.syncUserDepartmentsFromGroups(ctx, tenantID, user.ID, directory.Groups, models.DepartmentSourceLDAP); err != nil {
		return models.User{}, models.Membership{}, err
	}
	if roleChanged {
		if err := s.notifyAuthorizationChanged(ctx, tenantID); err != nil {
			return models.User{}, models.Membership{}, err
		}
	}
	return user, membership, nil
}

func (s *Service) removeDeprovisionedLDAPUsers(ctx context.Context, tenantID string, keepUserIDs []string) (int, error) {
	if len(keepUserIDs) == 0 && !s.cfg.LDAP.AllowEmptySyncDeprovision {
		return 0, fmt.Errorf("%w: refusing mass ldap deprovisioning with empty keep list", apperror.ErrConflict)
	}
	var removed int
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := persistence.LockResourceXact(tx, "membership:"+tenantID, persistence.DefaultXactLockTimeout); err != nil {
			return err
		}
		var rows []struct {
			UserID string
			Role   string
		}
		query := tx.Table("memberships m").
			Select("m.user_id, m.role").
			Joins("JOIN users u ON u.id = m.user_id").
			Where("m.tenant_id = ? AND u.ldap_dn <> ''", tenantID)
		if len(keepUserIDs) > 0 {
			query = query.Where("m.user_id NOT IN ?", keepUserIDs)
		}
		if err := query.Scan(&rows).Error; err != nil {
			return fmt.Errorf("list deprovisioned ldap users: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		var remainingOwners int64
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Membership{}).
			Where("role = ?", "owner").Count(&remainingOwners).Error; err != nil {
			return fmt.Errorf("count tenant owners before ldap deprovision: %w", err)
		}
		opts := authz.DefaultDeprovisionOptions(time.Now().UTC())
		for _, row := range rows {
			if row.Role == "owner" {
				if remainingOwners <= 1 {
					// Preserve the last tenant owner so directory sync can never lock out the tenant.
					continue
				}
				remainingOwners--
			}
			if _, err := authz.DeprovisionTenantMemberTx(tx, tenantID, row.UserID, opts); err != nil {
				return fmt.Errorf("deprovision ldap user %s: %w", row.UserID, err)
			}
			removed++
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if removed > 0 {
		if err := s.notifyAuthorizationChanged(ctx, tenantID); err != nil {
			return 0, err
		}
	}
	return removed, nil
}
