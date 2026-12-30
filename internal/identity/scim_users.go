package identity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func (s *Service) scimUserDeactivated(ctx context.Context, tenantID, userID string) (bool, error) {
	if s.db == nil || tenantID == "" || userID == "" {
		return false, nil
	}
	if !s.hasSCIMUsers(ctx) {
		return false, nil
	}
	var row models.SCIMUser
	err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND user_id = ?", tenantID, userID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check scim user active state: %w", err)
	}
	return !row.Active, nil
}

func (s *Service) ListSCIMUsers(ctx context.Context, principal SCIMPrincipal, filter string, startIndex, count int, countProvided bool) (SCIMUserList, error) {
	startIndex, count = normalizeSCIMPage(startIndex, count, countProvided)
	filterSQL, filterArgs, err := buildSCIMFilterSQL(filter, scimUserFilterColumns)
	if err != nil {
		return SCIMUserList{}, err
	}
	var total int64
	var rows []models.SCIMUser
	var groupsByUser map[string][]SCIMGroupRef
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		base := tx.Model(&models.SCIMUser{}).Where("tenant_id = ?", principal.TenantID)
		if filterSQL != "" {
			base = base.Where(filterSQL, filterArgs...)
		}
		if err := base.Count(&total).Error; err != nil {
			return fmt.Errorf("count scim users: %w", err)
		}
		if count == 0 || total == 0 {
			return nil
		}
		if err := base.Order("created_at ASC, user_id ASC").Offset(startIndex - 1).Limit(count).Find(&rows).Error; err != nil {
			return fmt.Errorf("list scim users: %w", err)
		}
		userIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			userIDs = append(userIDs, row.UserID)
		}
		groupsByUser, err = loadSCIMGroupsForUsersTx(tx, principal.TenantID, userIDs)
		return err
	}); err != nil {
		return SCIMUserList{}, err
	}
	resources := make([]SCIMUserView, 0, len(rows))
	for _, row := range rows {
		resources = append(resources, scimUserView(row, groupsByUser[row.UserID]))
	}
	return SCIMUserList{
		TotalResults: int(total),
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	}, nil
}

func (s *Service) GetSCIMUser(ctx context.Context, principal SCIMPrincipal, userID string) (SCIMUserView, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return SCIMUserView{}, newSCIMError(http.StatusNotFound, "", "user not found")
	}
	var row models.SCIMUser
	var groups []SCIMGroupRef
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, userID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "user not found")
			}
			return fmt.Errorf("load scim user: %w", err)
		}
		loaded, err := loadSCIMGroupsForUsersTx(tx, principal.TenantID, []string{row.UserID})
		if err != nil {
			return err
		}
		groups = loaded[row.UserID]
		return nil
	}); err != nil {
		return SCIMUserView{}, err
	}
	return scimUserView(row, groups), nil
}

func (s *Service) CreateSCIMUser(ctx context.Context, principal SCIMPrincipal, input SCIMUserInput) (SCIMUserView, error) {
	normalized, err := normalizeSCIMUserInput(input, true)
	if err != nil {
		return SCIMUserView{}, err
	}
	var created models.SCIMUser
	var groups []SCIMGroupRef
	authzChanged := false
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		if err := ensureSCIMUserUniqueTx(tx, principal.TenantID, "", normalized.UserName, normalized.ExternalID); err != nil {
			return err
		}
		user, err := findOrCreateGlobalUserForSCIMTx(tx, normalized, now)
		if err != nil {
			return err
		}
		var existing models.SCIMUser
		if lookupErr := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, user.ID).First(&existing).Error; lookupErr == nil {
			return newSCIMError(http.StatusConflict, "uniqueness", "a SCIM user with this email already exists in the tenant")
		} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return fmt.Errorf("check existing scim user: %w", lookupErr)
		}
		created = models.SCIMUser{
			TenantID:    principal.TenantID,
			UserID:      user.ID,
			ExternalID:  normalized.ExternalID,
			UserName:    normalized.UserName,
			Email:       normalized.Email,
			DisplayName: normalized.DisplayName,
			GivenName:   normalized.GivenName,
			FamilyName:  normalized.FamilyName,
			Active:      *normalized.Active,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&created).Error; err != nil {
			return fmt.Errorf("create scim user: %w", err)
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       "scim_user_created",
			ResourceType: "scim_user",
			ResourceID:   created.UserID,
			Allowed:      true,
			Reason:       fmt.Sprintf("token=%s;userName=%s;active=%t", principal.TokenID, truncate(created.UserName, 128), created.Active),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record scim user create audit: %w", err)
		}
		changed, err := s.syncSCIMUserRolesTx(tx, principal.TenantID, []string{created.UserID}, principal, "scim_user_create")
		if err != nil {
			return err
		}
		authzChanged = changed
		loaded, err := loadSCIMGroupsForUsersTx(tx, principal.TenantID, []string{created.UserID})
		if err != nil {
			return err
		}
		groups = loaded[created.UserID]
		return nil
	}); err != nil {
		return SCIMUserView{}, err
	}
	if authzChanged {
		if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
			return SCIMUserView{}, err
		}
	}
	return scimUserView(created, groups), nil
}

func (s *Service) ReplaceSCIMUser(ctx context.Context, principal SCIMPrincipal, userID string, input SCIMUserInput) (SCIMUserView, error) {
	normalized, err := normalizeSCIMUserInput(input, true)
	if err != nil {
		return SCIMUserView{}, err
	}
	return s.applySCIMUserMutation(ctx, principal, userID, func(_ models.SCIMUser) (SCIMUserInput, error) {
		return normalized, nil
	}, "scim_user_replace")
}

func (s *Service) PatchSCIMUser(ctx context.Context, principal SCIMPrincipal, userID string, ops []SCIMPatchOp) (SCIMUserView, error) {
	if len(ops) == 0 {
		return SCIMUserView{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", "Operations must not be empty")
	}
	return s.applySCIMUserMutation(ctx, principal, userID, func(current models.SCIMUser) (SCIMUserInput, error) {
		return applySCIMUserPatchOps(current, ops)
	}, "scim_user_patch")
}

func (s *Service) applySCIMUserMutation(
	ctx context.Context,
	principal SCIMPrincipal,
	userID string,
	mutate func(models.SCIMUser) (SCIMUserInput, error),
	reasonPrefix string,
) (SCIMUserView, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return SCIMUserView{}, newSCIMError(http.StatusNotFound, "", "user not found")
	}
	var updated models.SCIMUser
	var groups []SCIMGroupRef
	authzChanged := false
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.SCIMUser
		if err := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, userID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "user not found")
			}
			return fmt.Errorf("load scim user: %w", err)
		}
		nextInput, err := mutate(current)
		if err != nil {
			return err
		}
		normalized, err := normalizeSCIMUserInput(nextInput, current.Active)
		if err != nil {
			return err
		}
		if err := ensureSCIMUserUniqueTx(tx, principal.TenantID, current.UserID, normalized.UserName, normalized.ExternalID); err != nil {
			return err
		}
		wasActive := current.Active
		nextActive := *normalized.Active
		current.ExternalID = normalized.ExternalID
		current.UserName = normalized.UserName
		current.Email = normalized.Email
		current.DisplayName = normalized.DisplayName
		current.GivenName = normalized.GivenName
		current.FamilyName = normalized.FamilyName
		current.Active = nextActive
		current.UpdatedAt = now
		if err := tx.Model(&models.SCIMUser{}).
			Where("tenant_id = ? AND user_id = ?", principal.TenantID, current.UserID).
			Updates(map[string]any{
				"external_id":  current.ExternalID,
				"user_name":    current.UserName,
				"email":        current.Email,
				"display_name": current.DisplayName,
				"given_name":   current.GivenName,
				"family_name":  current.FamilyName,
				"active":       current.Active,
				"updated_at":   now,
			}).Error; err != nil {
			return fmt.Errorf("update scim user: %w", err)
		}
		if err := s.syncGlobalUserFromSCIM(ctx, tx, principal.TenantID, current, now); err != nil {
			return err
		}
		action := "scim_user_updated"
		reason := fmt.Sprintf("token=%s;active=%t", principal.TokenID, current.Active)
		if wasActive && !nextActive {
			action = "scim_user_deactivated"
			reason = fmt.Sprintf("token=%s;active=false", principal.TokenID)
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       action,
			ResourceType: "scim_user",
			ResourceID:   current.UserID,
			Allowed:      true,
			Reason:       reason,
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record scim user update audit: %w", err)
		}
		changed, err := s.syncSCIMUserRolesTx(tx, principal.TenantID, []string{current.UserID}, principal, reasonPrefix)
		if err != nil {
			return err
		}
		if !nextActive && !changed {
			// Even when the user had no active membership row, ensure any
			// lingering group memberships, ACLs, sessions, or API keys in this
			// tenant are revoked/cleaned fail-closed.
			if _, err := authz.DeprovisionTenantMemberTx(tx, principal.TenantID, current.UserID, authz.DefaultDeprovisionOptions(now)); err != nil {
				return fmt.Errorf("deprovision deactivated scim user: %w", err)
			}
		}
		authzChanged = changed || (wasActive != nextActive)
		updated = current
		loaded, err := loadSCIMGroupsForUsersTx(tx, principal.TenantID, []string{current.UserID})
		if err != nil {
			return err
		}
		groups = loaded[current.UserID]
		return nil
	}); err != nil {
		return SCIMUserView{}, err
	}
	if authzChanged {
		if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
			return SCIMUserView{}, err
		}
	}
	return scimUserView(updated, groups), nil
}

func (s *Service) DeleteSCIMUser(ctx context.Context, principal SCIMPrincipal, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return newSCIMError(http.StatusNotFound, "", "user not found")
	}
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.SCIMUser
		if err := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, userID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "user not found")
			}
			return fmt.Errorf("load scim user for delete: %w", err)
		}
		if err := guardNotLastTenantOwnerTx(tx, principal.TenantID, current.UserID); err != nil {
			return err
		}
		if err := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, current.UserID).
			Delete(&models.SCIMUser{}).Error; err != nil {
			return fmt.Errorf("delete scim user: %w", err)
		}
		if _, err := authz.DeprovisionTenantMemberTx(tx, principal.TenantID, current.UserID, authz.DefaultDeprovisionOptions(now)); err != nil {
			return err
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       "scim_user_deleted",
			ResourceType: "scim_user",
			ResourceID:   current.UserID,
			Allowed:      true,
			Reason:       fmt.Sprintf("token=%s;userName=%s", principal.TokenID, truncate(current.UserName, 128)),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error
	}); err != nil {
		return err
	}
	return s.notifyAuthorizationChanged(ctx, principal.TenantID)
}

func ensureSCIMUserUniqueTx(tx *gorm.DB, tenantID, excludeUserID, userName, externalID string) error {
	var count int64
	query := tx.Model(&models.SCIMUser{}).Where("tenant_id = ? AND LOWER(user_name) = ?", tenantID, strings.ToLower(userName))
	if excludeUserID != "" {
		query = query.Where("user_id <> ?", excludeUserID)
	}
	if err := query.Count(&count).Error; err != nil {
		return fmt.Errorf("check scim userName uniqueness: %w", err)
	}
	if count > 0 {
		return newSCIMError(http.StatusConflict, "uniqueness", fmt.Sprintf("userName %q already exists", userName))
	}
	if externalID != "" {
		extQuery := tx.Model(&models.SCIMUser{}).Where("tenant_id = ? AND external_id = ?", tenantID, externalID)
		if excludeUserID != "" {
			extQuery = extQuery.Where("user_id <> ?", excludeUserID)
		}
		if err := extQuery.Count(&count).Error; err != nil {
			return fmt.Errorf("check scim externalId uniqueness: %w", err)
		}
		if count > 0 {
			return newSCIMError(http.StatusConflict, "uniqueness", fmt.Sprintf("externalId %q already exists", externalID))
		}
	}
	return nil
}

func loadSCIMGroupsForUsersTx(tx *gorm.DB, tenantID string, userIDs []string) (map[string][]SCIMGroupRef, error) {
	result := make(map[string][]SCIMGroupRef, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	var rows []struct {
		UserID      string
		GroupID     string
		DisplayName string
	}
	if err := tx.Table("scim_group_members m").
		Select("m.user_id, g.id AS group_id, g.display_name").
		Joins("JOIN scim_groups g ON g.id = m.group_id AND g.tenant_id = m.tenant_id").
		Where("m.tenant_id = ? AND m.user_id IN ?", tenantID, userIDs).
		Order("g.display_name ASC, g.id ASC").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load scim user groups: %w", err)
	}
	for _, row := range rows {
		result[row.UserID] = append(result[row.UserID], SCIMGroupRef{
			Value:   row.GroupID,
			Display: row.DisplayName,
		})
	}
	return result, nil
}
