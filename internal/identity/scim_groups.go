package identity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func (s *Service) ListSCIMGroups(ctx context.Context, principal SCIMPrincipal, filter string, startIndex, count int, countProvided bool) (SCIMGroupList, error) {
	startIndex, count = normalizeSCIMPage(startIndex, count, countProvided)
	filterSQL, filterArgs, err := buildSCIMFilterSQL(filter, scimGroupFilterColumns)
	if err != nil {
		return SCIMGroupList{}, err
	}
	var total int64
	var rows []models.SCIMGroup
	var membersByGroup map[string][]SCIMMemberRef
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		base := tx.Model(&models.SCIMGroup{}).Where("tenant_id = ?", principal.TenantID)
		if filterSQL != "" {
			base = base.Where(filterSQL, filterArgs...)
		}
		if err := base.Count(&total).Error; err != nil {
			return fmt.Errorf("count scim groups: %w", err)
		}
		if count == 0 || total == 0 {
			return nil
		}
		if err := base.Order("created_at ASC, id ASC").Offset(startIndex - 1).Limit(count).Find(&rows).Error; err != nil {
			return fmt.Errorf("list scim groups: %w", err)
		}
		groupIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			groupIDs = append(groupIDs, row.ID)
		}
		membersByGroup, err = loadSCIMMembersForGroupsTx(tx, principal.TenantID, groupIDs)
		return err
	}); err != nil {
		return SCIMGroupList{}, err
	}
	resources := make([]SCIMGroupView, 0, len(rows))
	for _, row := range rows {
		resources = append(resources, scimGroupView(row, membersByGroup[row.ID]))
	}
	return SCIMGroupList{
		TotalResults: int(total),
		StartIndex:   startIndex,
		ItemsPerPage: len(resources),
		Resources:    resources,
	}, nil
}

func (s *Service) GetSCIMGroup(ctx context.Context, principal SCIMPrincipal, groupID string) (SCIMGroupView, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return SCIMGroupView{}, newSCIMError(http.StatusNotFound, "", "group not found")
	}
	var row models.SCIMGroup
	var members []SCIMMemberRef
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := tx.Where("tenant_id = ? AND id = ?", principal.TenantID, groupID).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "group not found")
			}
			return fmt.Errorf("load scim group: %w", err)
		}
		loaded, err := loadSCIMMembersForGroupsTx(tx, principal.TenantID, []string{row.ID})
		if err != nil {
			return err
		}
		members = loaded[row.ID]
		return nil
	}); err != nil {
		return SCIMGroupView{}, err
	}
	return scimGroupView(row, members), nil
}

func (s *Service) CreateSCIMGroup(ctx context.Context, principal SCIMPrincipal, input SCIMGroupInput) (SCIMGroupView, error) {
	displayName := strings.TrimSpace(input.DisplayName)
	externalID := strings.TrimSpace(input.ExternalID)
	if displayName == "" {
		return SCIMGroupView{}, newSCIMError(http.StatusBadRequest, "invalidValue", "displayName is required")
	}
	if len(displayName) > 255 || len(externalID) > 255 {
		return SCIMGroupView{}, newSCIMError(http.StatusBadRequest, "invalidValue", "displayName and externalId must be 255 characters or fewer")
	}
	memberIDs := dedupeStrings(input.MemberIDs)
	id, err := newIdentityID("scg")
	if err != nil {
		return SCIMGroupView{}, err
	}
	var group models.SCIMGroup
	var members []SCIMMemberRef
	authzChanged := false
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		if err := ensureSCIMGroupUniqueTx(tx, principal.TenantID, "", displayName, externalID); err != nil {
			return err
		}
		if err := validateSCIMMemberIDsTx(tx, principal.TenantID, memberIDs); err != nil {
			return err
		}
		group = models.SCIMGroup{
			ID:          id,
			TenantID:    principal.TenantID,
			ExternalID:  externalID,
			DisplayName: displayName,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&group).Error; err != nil {
			return fmt.Errorf("create scim group: %w", err)
		}
		if len(memberIDs) > 0 {
			rows := make([]models.SCIMGroupMember, 0, len(memberIDs))
			for _, userID := range memberIDs {
				rows = append(rows, models.SCIMGroupMember{
					TenantID:  principal.TenantID,
					GroupID:   group.ID,
					UserID:    userID,
					CreatedAt: now,
				})
			}
			if err := tx.Create(&rows).Error; err != nil {
				return fmt.Errorf("create scim group members: %w", err)
			}
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       "scim_group_created",
			ResourceType: "scim_group",
			ResourceID:   group.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("token=%s;displayName=%s;members=%d", principal.TokenID, truncate(group.DisplayName, 128), len(memberIDs)),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record scim group create audit: %w", err)
		}
		changed, err := s.syncSCIMUserRolesTx(tx, principal.TenantID, memberIDs, principal, "scim_group_create")
		if err != nil {
			return err
		}
		deptChanged, err := syncSCIMGroupToDepartmentsTx(tx, principal.TenantID, group, memberIDs, false, now)
		if err != nil {
			return err
		}
		authzChanged = changed || deptChanged
		loaded, err := loadSCIMMembersForGroupsTx(tx, principal.TenantID, []string{group.ID})
		if err != nil {
			return err
		}
		members = loaded[group.ID]
		return nil
	}); err != nil {
		return SCIMGroupView{}, err
	}
	if authzChanged {
		if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
			return SCIMGroupView{}, err
		}
	}
	return scimGroupView(group, members), nil
}

func (s *Service) ReplaceSCIMGroup(ctx context.Context, principal SCIMPrincipal, groupID string, input SCIMGroupInput) (SCIMGroupView, error) {
	displayName := strings.TrimSpace(input.DisplayName)
	externalID := strings.TrimSpace(input.ExternalID)
	if displayName == "" {
		return SCIMGroupView{}, newSCIMError(http.StatusBadRequest, "invalidValue", "displayName is required")
	}
	if len(displayName) > 255 || len(externalID) > 255 {
		return SCIMGroupView{}, newSCIMError(http.StatusBadRequest, "invalidValue", "displayName and externalId must be 255 characters or fewer")
	}
	return s.applySCIMGroupMutation(ctx, principal, groupID, func(_ models.SCIMGroup, _ []string) (string, string, []string, error) {
		return displayName, externalID, dedupeStrings(input.MemberIDs), nil
	}, "scim_group_replace")
}

func (s *Service) PatchSCIMGroup(ctx context.Context, principal SCIMPrincipal, groupID string, ops []SCIMPatchOp) (SCIMGroupView, error) {
	if len(ops) == 0 {
		return SCIMGroupView{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", "Operations must not be empty")
	}
	return s.applySCIMGroupMutation(ctx, principal, groupID, func(current models.SCIMGroup, currentMembers []string) (string, string, []string, error) {
		return applySCIMGroupPatchOps(current, currentMembers, ops)
	}, "scim_group_patch")
}

func (s *Service) applySCIMGroupMutation(
	ctx context.Context,
	principal SCIMPrincipal,
	groupID string,
	mutate func(models.SCIMGroup, []string) (displayName, externalID string, nextMembers []string, err error),
	reasonPrefix string,
) (SCIMGroupView, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return SCIMGroupView{}, newSCIMError(http.StatusNotFound, "", "group not found")
	}
	var updated models.SCIMGroup
	var members []SCIMMemberRef
	authzChanged := false
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.SCIMGroup
		if err := tx.Where("tenant_id = ? AND id = ?", principal.TenantID, groupID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "group not found")
			}
			return fmt.Errorf("load scim group: %w", err)
		}
		var existingMemberRows []models.SCIMGroupMember
		if err := tx.Where("tenant_id = ? AND group_id = ?", principal.TenantID, current.ID).Find(&existingMemberRows).Error; err != nil {
			return fmt.Errorf("load scim group members: %w", err)
		}
		oldMemberIDs := make([]string, 0, len(existingMemberRows))
		for _, row := range existingMemberRows {
			oldMemberIDs = append(oldMemberIDs, row.UserID)
		}
		nextDisplayName, nextExternalID, nextMemberIDs, err := mutate(current, oldMemberIDs)
		if err != nil {
			return err
		}
		nextDisplayName = strings.TrimSpace(nextDisplayName)
		nextExternalID = strings.TrimSpace(nextExternalID)
		if nextDisplayName == "" {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName is required")
		}
		if len(nextDisplayName) > 255 || len(nextExternalID) > 255 {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName and externalId must be 255 characters or fewer")
		}
		nextMemberIDs = dedupeStrings(nextMemberIDs)
		if err := ensureSCIMGroupUniqueTx(tx, principal.TenantID, current.ID, nextDisplayName, nextExternalID); err != nil {
			return err
		}
		if err := validateSCIMMemberIDsTx(tx, principal.TenantID, nextMemberIDs); err != nil {
			return err
		}
		previous := current
		current.DisplayName = nextDisplayName
		current.ExternalID = nextExternalID
		current.UpdatedAt = now
		if err := tx.Model(&models.SCIMGroup{}).
			Where("tenant_id = ? AND id = ?", principal.TenantID, current.ID).
			Updates(map[string]any{
				"display_name": current.DisplayName,
				"external_id":  current.ExternalID,
				"updated_at":   now,
			}).Error; err != nil {
			return fmt.Errorf("update scim group: %w", err)
		}
		if err := tx.Where("tenant_id = ? AND group_id = ?", principal.TenantID, current.ID).
			Delete(&models.SCIMGroupMember{}).Error; err != nil {
			return fmt.Errorf("clear scim group members: %w", err)
		}
		if len(nextMemberIDs) > 0 {
			rows := make([]models.SCIMGroupMember, 0, len(nextMemberIDs))
			for _, userID := range nextMemberIDs {
				rows = append(rows, models.SCIMGroupMember{
					TenantID:  principal.TenantID,
					GroupID:   current.ID,
					UserID:    userID,
					CreatedAt: now,
				})
			}
			if err := tx.Create(&rows).Error; err != nil {
				return fmt.Errorf("replace scim group members: %w", err)
			}
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       "scim_group_updated",
			ResourceType: "scim_group",
			ResourceID:   current.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("token=%s;displayName=%s;members=%d", principal.TokenID, truncate(current.DisplayName, 128), len(nextMemberIDs)),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record scim group update audit: %w", err)
		}
		affected := dedupeStrings(append(oldMemberIDs, nextMemberIDs...))
		changed, err := s.syncSCIMUserRolesTx(tx, principal.TenantID, affected, principal, reasonPrefix)
		if err != nil {
			return err
		}
		renamedDetachedChanged, err := cleanupDetachedSCIMDepartmentsTx(tx, principal.TenantID, previous, current)
		if err != nil {
			return err
		}
		deptChanged, err := syncSCIMGroupToDepartmentsTx(tx, principal.TenantID, current, nextMemberIDs, false, now)
		if err != nil {
			return err
		}
		authzChanged = changed || renamedDetachedChanged || deptChanged
		updated = current
		loaded, err := loadSCIMMembersForGroupsTx(tx, principal.TenantID, []string{current.ID})
		if err != nil {
			return err
		}
		members = loaded[current.ID]
		return nil
	}); err != nil {
		return SCIMGroupView{}, err
	}
	if authzChanged {
		if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
			return SCIMGroupView{}, err
		}
	}
	return scimGroupView(updated, members), nil
}

func (s *Service) DeleteSCIMGroup(ctx context.Context, principal SCIMPrincipal, groupID string) error {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return newSCIMError(http.StatusNotFound, "", "group not found")
	}
	authzChanged := false
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := lockSCIMTenantTx(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.SCIMGroup
		if err := tx.Where("tenant_id = ? AND id = ?", principal.TenantID, groupID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return newSCIMError(http.StatusNotFound, "", "group not found")
			}
			return fmt.Errorf("load scim group for delete: %w", err)
		}
		var memberRows []models.SCIMGroupMember
		if err := tx.Where("tenant_id = ? AND group_id = ?", principal.TenantID, current.ID).Find(&memberRows).Error; err != nil {
			return fmt.Errorf("load scim group members for delete: %w", err)
		}
		affected := make([]string, 0, len(memberRows))
		for _, row := range memberRows {
			affected = append(affected, row.UserID)
		}
		if err := tx.Where("tenant_id = ? AND group_id = ?", principal.TenantID, current.ID).
			Delete(&models.SCIMGroupMember{}).Error; err != nil {
			return fmt.Errorf("delete scim group members: %w", err)
		}
		if err := tx.Where("tenant_id = ? AND id = ?", principal.TenantID, current.ID).
			Delete(&models.SCIMGroup{}).Error; err != nil {
			return fmt.Errorf("delete scim group: %w", err)
		}
		if err := tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.ActorID,
			Action:       "scim_group_deleted",
			ResourceType: "scim_group",
			ResourceID:   current.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("token=%s;displayName=%s", principal.TokenID, truncate(current.DisplayName, 128)),
			RequestID:    truncate(principal.RequestID, 128),
			IPAddress:    truncate(principal.IPAddress, 128),
			UserAgent:    truncate(principal.UserAgent, 512),
		}).Error; err != nil {
			return fmt.Errorf("record scim group delete audit: %w", err)
		}
		changed, err := s.syncSCIMUserRolesTx(tx, principal.TenantID, affected, principal, "scim_group_delete")
		if err != nil {
			return err
		}
		deptChanged, err := syncSCIMGroupToDepartmentsTx(tx, principal.TenantID, current, nil, true, time.Now().UTC())
		if err != nil {
			return err
		}
		authzChanged = changed || deptChanged
		return nil
	}); err != nil {
		return err
	}
	if authzChanged {
		return s.notifyAuthorizationChanged(ctx, principal.TenantID)
	}
	return nil
}

func ensureSCIMGroupUniqueTx(tx *gorm.DB, tenantID, excludeGroupID, displayName, externalID string) error {
	var count int64
	query := tx.Model(&models.SCIMGroup{}).Where("tenant_id = ? AND LOWER(display_name) = ?", tenantID, strings.ToLower(displayName))
	if excludeGroupID != "" {
		query = query.Where("id <> ?", excludeGroupID)
	}
	if err := query.Count(&count).Error; err != nil {
		return fmt.Errorf("check scim group displayName uniqueness: %w", err)
	}
	if count > 0 {
		return newSCIMError(http.StatusConflict, "uniqueness", fmt.Sprintf("group displayName %q already exists", displayName))
	}
	if externalID != "" {
		extQuery := tx.Model(&models.SCIMGroup{}).Where("tenant_id = ? AND external_id = ?", tenantID, externalID)
		if excludeGroupID != "" {
			extQuery = extQuery.Where("id <> ?", excludeGroupID)
		}
		if err := extQuery.Count(&count).Error; err != nil {
			return fmt.Errorf("check scim group externalId uniqueness: %w", err)
		}
		if count > 0 {
			return newSCIMError(http.StatusConflict, "uniqueness", fmt.Sprintf("group externalId %q already exists", externalID))
		}
	}
	return nil
}

func validateSCIMMemberIDsTx(tx *gorm.DB, tenantID string, memberIDs []string) error {
	if len(memberIDs) == 0 {
		return nil
	}
	var count int64
	if err := tx.Model(&models.SCIMUser{}).
		Where("tenant_id = ? AND user_id IN ?", tenantID, memberIDs).
		Count(&count).Error; err != nil {
		return fmt.Errorf("validate scim group members: %w", err)
	}
	if int(count) != len(memberIDs) {
		return newSCIMError(http.StatusBadRequest, "invalidValue", "one or more group members do not exist in this tenant")
	}
	return nil
}

func loadSCIMMembersForGroupsTx(tx *gorm.DB, tenantID string, groupIDs []string) (map[string][]SCIMMemberRef, error) {
	result := make(map[string][]SCIMMemberRef, len(groupIDs))
	if len(groupIDs) == 0 {
		return result, nil
	}
	var rows []struct {
		GroupID     string
		UserID      string
		DisplayName string
		UserName    string
	}
	if err := tx.Table("scim_group_members m").
		Select("m.group_id, m.user_id, u.display_name, u.user_name").
		Joins("JOIN scim_users u ON u.user_id = m.user_id AND u.tenant_id = m.tenant_id").
		Where("m.tenant_id = ? AND m.group_id IN ?", tenantID, groupIDs).
		Order("u.user_name ASC, m.user_id ASC").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load scim group members: %w", err)
	}
	for _, row := range rows {
		result[row.GroupID] = append(result[row.GroupID], SCIMMemberRef{
			Value:   row.UserID,
			Display: firstNonEmpty(row.DisplayName, row.UserName),
		})
	}
	return result, nil
}
