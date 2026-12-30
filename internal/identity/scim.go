package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	SCIMSchemaUser                = "urn:ietf:params:scim:schemas:core:2.0:User"
	SCIMSchemaGroup               = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SCIMSchemaListResponse        = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SCIMSchemaPatchOp             = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	SCIMSchemaError               = "urn:ietf:params:scim:api:messages:2.0:Error"
	SCIMSchemaServiceProviderConf = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	SCIMSchemaResourceType        = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	SCIMSchemaSchema              = "urn:ietf:params:scim:schemas:core:2.0:Schema"

	scimDefaultPageCount = 100
	scimMaxPageCount     = 200
)

// SCIMError carries an RFC 7644 §3.12 status code and optional scimType.
type SCIMError struct {
	Status   int
	SCIMType string
	Detail   string
}

func (e *SCIMError) Error() string {
	return e.Detail
}

func newSCIMError(status int, scimType, detail string) *SCIMError {
	return &SCIMError{Status: status, SCIMType: scimType, Detail: detail}
}

type SCIMUserInput struct {
	ExternalID  string
	UserName    string
	Email       string
	DisplayName string
	GivenName   string
	FamilyName  string
	Active      *bool
}

type SCIMGroupRef struct {
	Value   string
	Display string
}

type SCIMUserView struct {
	ID          string
	ExternalID  string
	UserName    string
	Email       string
	DisplayName string
	GivenName   string
	FamilyName  string
	Active      bool
	Groups      []SCIMGroupRef
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type SCIMMemberRef struct {
	Value   string
	Display string
}

type SCIMGroupInput struct {
	ExternalID  string
	DisplayName string
	MemberIDs   []string
}

type SCIMGroupView struct {
	ID          string
	ExternalID  string
	DisplayName string
	Members     []SCIMMemberRef
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type SCIMPatchOp struct {
	Op    string
	Path  string
	Value json.RawMessage
}

type SCIMUserList struct {
	TotalResults int
	StartIndex   int
	ItemsPerPage int
	Resources    []SCIMUserView
}

type SCIMGroupList struct {
	TotalResults int
	StartIndex   int
	ItemsPerPage int
	Resources    []SCIMGroupView
}

var scimMemberValuePathPattern = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+(?:"([^"]+)"|'([^']+)')\s*\]$`)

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

func normalizeSCIMPage(startIndex, count int, countProvided bool) (int, int) {
	if startIndex < 1 {
		startIndex = 1
	}
	if !countProvided {
		count = scimDefaultPageCount
	}
	if count < 0 {
		count = 0
	}
	if count > scimMaxPageCount {
		count = scimMaxPageCount
	}
	return startIndex, count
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
		if err := syncGlobalUserFromSCIMTx(tx, principal.TenantID, current, now); err != nil {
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
			if err := deprovisionTenantMemberTx(tx, principal.TenantID, current.UserID, now); err != nil {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
			Delete(&models.SCIMGroupMember{}).Error; err != nil {
			return fmt.Errorf("delete scim group memberships: %w", err)
		}
		if err := tx.Where("tenant_id = ? AND user_id = ?", principal.TenantID, current.UserID).
			Delete(&models.SCIMUser{}).Error; err != nil {
			return fmt.Errorf("delete scim user: %w", err)
		}
		if err := deprovisionTenantMemberTx(tx, principal.TenantID, current.UserID, now); err != nil {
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

func (s *Service) ListSCIMGroups(ctx context.Context, principal SCIMPrincipal, filter string, startIndex, count int, countProvided bool) (SCIMGroupList, error) {
	startIndex, count = normalizeSCIMPage(startIndex, count, countProvided)
	filterSQL, filterArgs, err := buildSCIMFilterSQL(filter, scimGroupFilterColumns)
	if err != nil {
		return SCIMGroupList{}, err
	}
	var total int64
	var rows []models.SCIMGroup
	var membersByGroup map[string][]SCIMMemberRef
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
		deptChanged, err := syncSCIMGroupToDepartmentsTx(tx, principal.TenantID, current, nextMemberIDs, false, now)
		if err != nil {
			return err
		}
		authzChanged = changed || deptChanged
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
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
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
			if err := deprovisionTenantMemberTx(tx, tenantID, userID, now); err != nil {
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

func deprovisionTenantMemberTx(tx *gorm.DB, tenantID, userID string, now time.Time) error {
	if err := tx.Where("tenant_id = ? AND user_id = ?", tenantID, userID).
		Delete(&models.Membership{}).Error; err != nil {
		return fmt.Errorf("delete tenant membership: %w", err)
	}
	if tx.Migrator().HasTable(&models.KnowledgeBaseMember{}) && tx.Migrator().HasTable(&models.KnowledgeBase{}) {
		if err := tx.Where("user_id = ? AND knowledge_base_id IN (SELECT id FROM knowledge_bases WHERE tenant_id = ?)", userID, tenantID).
			Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
			return fmt.Errorf("delete knowledge base memberships: %w", err)
		}
	}
	if tx.Migrator().HasTable(&models.DepartmentMember{}) {
		if err := tx.Where("tenant_id = ? AND user_id = ?", tenantID, userID).
			Delete(&models.DepartmentMember{}).Error; err != nil {
			return fmt.Errorf("delete department memberships: %w", err)
		}
	}
	if tx.Migrator().HasTable(&models.SCIMGroupMember{}) {
		if err := tx.Where("tenant_id = ? AND user_id = ?", tenantID, userID).
			Delete(&models.SCIMGroupMember{}).Error; err != nil {
			return fmt.Errorf("delete scim group memberships: %w", err)
		}
	}
	if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
		if err := tx.Where("tenant_id = ? AND (principal_type = ? OR principal_type = '') AND (principal_id = ? OR user_id = ?)",
			tenantID, models.FolderACLPrincipalUser, userID, userID).
			Delete(&models.FolderACLEntry{}).Error; err != nil {
			return fmt.Errorf("delete folder acl entries: %w", err)
		}
	}
	if tx.Migrator().HasTable(&models.DocumentSourceACL{}) {
		if err := tx.Where("tenant_id = ? AND principal_type = ? AND principal_id = ?",
			tenantID, models.FolderACLPrincipalUser, userID).
			Delete(&models.DocumentSourceACL{}).Error; err != nil {
			return fmt.Errorf("delete document source acls: %w", err)
		}
	}
	if err := revokeUserTenantSessions(tx, tenantID, userID, now); err != nil {
		return fmt.Errorf("revoke tenant sessions: %w", err)
	}
	if err := revokeUserTenantAPIKeys(tx, tenantID, userID, now); err != nil {
		return fmt.Errorf("revoke tenant api keys: %w", err)
	}
	return nil
}

func revokeUserTenantAPIKeys(tx *gorm.DB, tenantID, userID string, now time.Time) error {
	if !tx.Migrator().HasTable(&models.APIKey{}) {
		return nil
	}
	return tx.Model(&models.APIKey{}).
		Where("tenant_id = ? AND created_by = ? AND revoked_at IS NULL", tenantID, userID).
		Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error
}

func normalizeSCIMUserInput(input SCIMUserInput, defaultActive bool) (SCIMUserInput, error) {
	userName := strings.TrimSpace(input.UserName)
	if userName == "" {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "userName is required")
	}
	if len(userName) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "userName must be 255 characters or fewer")
	}
	externalID := strings.TrimSpace(input.ExternalID)
	if len(externalID) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be 255 characters or fewer")
	}
	email := strings.TrimSpace(input.Email)
	if email == "" {
		if strings.Contains(userName, "@") {
			email = userName
		} else {
			email = userName + "@scim.local"
		}
	}
	if len(email) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "email must be 255 characters or fewer")
	}
	givenName := strings.TrimSpace(input.GivenName)
	familyName := strings.TrimSpace(input.FamilyName)
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(strings.Join([]string{givenName, familyName}, " "))
	}
	if displayName == "" {
		displayName = userName
	}
	active := defaultActive
	if input.Active != nil {
		active = *input.Active
	}
	return SCIMUserInput{
		ExternalID:  externalID,
		UserName:    userName,
		Email:       email,
		DisplayName: truncate(displayName, 255),
		GivenName:   truncate(givenName, 255),
		FamilyName:  truncate(familyName, 255),
		Active:      &active,
	}, nil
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

func lockSCIMTenantTx(tx *gorm.DB, tenantID string) error {
	// Dedicated per-tenant advisory key serializes concurrent SCIM directory
	// writes (preventing uniqueness and last-owner TOCTOU races) without
	// contending with document upload quota locks.
	return persistence.LockResourceXact(tx, "scim:"+tenantID, persistence.DefaultXactLockTimeout)
}

// syncGlobalUserFromSCIMTx propagates profile edits to the shared users row
// only when the user is exclusive to this tenant, preventing one tenant's SCIM
// client from altering another tenant's member profile.
func syncGlobalUserFromSCIMTx(tx *gorm.DB, tenantID string, current models.SCIMUser, now time.Time) error {
	var otherMemberships int64
	if err := tenantdb.Unscoped(tx, "scim: check cross-tenant memberships before global profile sync").
		Model(&models.Membership{}).
		Where("user_id = ? AND tenant_id <> ?", current.UserID, tenantID).
		Count(&otherMemberships).Error; err != nil {
		return fmt.Errorf("check cross-tenant memberships before profile sync: %w", err)
	}
	if otherMemberships > 0 {
		return nil
	}
	var otherSCIM int64
	if err := tenantdb.Unscoped(tx, "scim: check cross-tenant memberships before global profile sync").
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

func scimUserView(row models.SCIMUser, groups []SCIMGroupRef) SCIMUserView {
	if groups == nil {
		groups = []SCIMGroupRef{}
	}
	return SCIMUserView{
		ID:          row.UserID,
		ExternalID:  row.ExternalID,
		UserName:    row.UserName,
		Email:       row.Email,
		DisplayName: row.DisplayName,
		GivenName:   row.GivenName,
		FamilyName:  row.FamilyName,
		Active:      row.Active,
		Groups:      groups,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func scimGroupView(row models.SCIMGroup, members []SCIMMemberRef) SCIMGroupView {
	if members == nil {
		members = []SCIMMemberRef{}
	}
	return SCIMGroupView{
		ID:          row.ID,
		ExternalID:  row.ExternalID,
		DisplayName: row.DisplayName,
		Members:     members,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func applySCIMUserPatchOps(current models.SCIMUser, ops []SCIMPatchOp) (SCIMUserInput, error) {
	active := current.Active
	state := SCIMUserInput{
		ExternalID:  current.ExternalID,
		UserName:    current.UserName,
		Email:       current.Email,
		DisplayName: current.DisplayName,
		GivenName:   current.GivenName,
		FamilyName:  current.FamilyName,
		Active:      &active,
	}
	for _, operation := range ops {
		op := strings.ToLower(strings.TrimSpace(operation.Op))
		if op != "add" && op != "replace" && op != "remove" {
			return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", operation.Op))
		}
		path := strings.TrimSpace(operation.Path)
		if path == "" {
			if op == "remove" {
				return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "noTarget", "remove operation requires a path")
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(operation.Value, &payload); err != nil {
				return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", "pathless patch value must be a JSON object")
			}
			keys := sortedMapKeys(payload)
			for _, key := range keys {
				if err := applySCIMUserFieldPatch(&state, op, key, payload[key]); err != nil {
					return SCIMUserInput{}, err
				}
			}
			continue
		}
		if err := applySCIMUserFieldPatch(&state, op, path, operation.Value); err != nil {
			return SCIMUserInput{}, err
		}
	}
	return state, nil
}

func applySCIMUserFieldPatch(state *SCIMUserInput, op, rawPath string, rawValue json.RawMessage) error {
	path := normalizeSCIMFilterAttr(rawPath)
	switch path {
	case "active":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "active cannot be removed")
		}
		value, ok := parseSCIMJSONBool(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "active must be a boolean")
		}
		state.Active = &value
	case "username":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "userName cannot be removed")
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok || strings.TrimSpace(value) == "" {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "userName must be a non-empty string")
		}
		state.UserName = strings.TrimSpace(value)
	case "externalid":
		if op == "remove" {
			state.ExternalID = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be a string")
		}
		state.ExternalID = strings.TrimSpace(value)
	case "displayname":
		if op == "remove" {
			state.DisplayName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName must be a string")
		}
		state.DisplayName = strings.TrimSpace(value)
	case "name":
		if op == "remove" {
			state.GivenName = ""
			state.FamilyName = ""
			return nil
		}
		var nameObj struct {
			Formatted  string `json:"formatted"`
			GivenName  string `json:"givenName"`
			FamilyName string `json:"familyName"`
		}
		if err := json.Unmarshal(rawValue, &nameObj); err != nil {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name must be an object")
		}
		if strings.TrimSpace(nameObj.GivenName) != "" || op == "replace" {
			state.GivenName = strings.TrimSpace(nameObj.GivenName)
		}
		if strings.TrimSpace(nameObj.FamilyName) != "" || op == "replace" {
			state.FamilyName = strings.TrimSpace(nameObj.FamilyName)
		}
		if strings.TrimSpace(nameObj.Formatted) != "" && state.DisplayName == "" {
			state.DisplayName = strings.TrimSpace(nameObj.Formatted)
		}
	case "name.givenname":
		if op == "remove" {
			state.GivenName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.givenName must be a string")
		}
		state.GivenName = strings.TrimSpace(value)
	case "name.familyname":
		if op == "remove" {
			state.FamilyName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.familyName must be a string")
		}
		state.FamilyName = strings.TrimSpace(value)
	case "name.formatted":
		if op == "remove" {
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.formatted must be a string")
		}
		if strings.TrimSpace(value) != "" {
			state.DisplayName = strings.TrimSpace(value)
		}
	case "emails", "emails.value":
		if op == "remove" {
			return nil
		}
		email, ok := extractSCIMEmailFromJSON(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "emails value must be a string or email array")
		}
		if email != "" {
			state.Email = email
		}
	default:
		// Optional profile or enterprise extension attributes (e.g. title,
		// preferredLanguage, enterprise:2.0:User:department) are accepted as no-ops
		// for Entra ID / Okta compatibility.
		return nil
	}
	return nil
}

func applySCIMGroupPatchOps(current models.SCIMGroup, currentMembers []string, ops []SCIMPatchOp) (string, string, []string, error) {
	displayName := current.DisplayName
	externalID := current.ExternalID
	memberSet := make(map[string]struct{}, len(currentMembers))
	for _, id := range currentMembers {
		memberSet[id] = struct{}{}
	}
	for _, operation := range ops {
		op := strings.ToLower(strings.TrimSpace(operation.Op))
		if op != "add" && op != "replace" && op != "remove" {
			return "", "", nil, newSCIMError(http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", operation.Op))
		}
		rawPath := strings.TrimSpace(operation.Path)
		if rawPath == "" {
			if op == "remove" {
				return "", "", nil, newSCIMError(http.StatusBadRequest, "noTarget", "remove operation requires a path")
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(operation.Value, &payload); err != nil {
				return "", "", nil, newSCIMError(http.StatusBadRequest, "invalidSyntax", "pathless patch value must be a JSON object")
			}
			keys := sortedMapKeys(payload)
			for _, key := range keys {
				if err := applySCIMGroupFieldPatch(&displayName, &externalID, memberSet, op, key, payload[key]); err != nil {
					return "", "", nil, err
				}
			}
			continue
		}
		if err := applySCIMGroupFieldPatch(&displayName, &externalID, memberSet, op, rawPath, operation.Value); err != nil {
			return "", "", nil, err
		}
	}
	members := make([]string, 0, len(memberSet))
	for id := range memberSet {
		members = append(members, id)
	}
	sort.Strings(members)
	return displayName, externalID, members, nil
}

func applySCIMGroupFieldPatch(displayName, externalID *string, memberSet map[string]struct{}, op, rawPath string, rawValue json.RawMessage) error {
	trimmedPath := stripSCIMSchemaPrefix(strings.TrimSpace(rawPath))
	if matches := scimMemberValuePathPattern.FindStringSubmatch(trimmedPath); len(matches) == 3 {
		targetID := strings.TrimSpace(firstNonEmpty(matches[1], matches[2]))
		if targetID == "" {
			return newSCIMError(http.StatusBadRequest, "invalidPath", "member valuePath must specify a user id")
		}
		switch op {
		case "remove":
			delete(memberSet, targetID)
			return nil
		case "add", "replace":
			memberSet[targetID] = struct{}{}
			return nil
		}
	}
	switch strings.ToLower(trimmedPath) {
	case "displayname":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "displayName cannot be removed")
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok || strings.TrimSpace(value) == "" {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName must be a non-empty string")
		}
		*displayName = strings.TrimSpace(value)
	case "externalid":
		if op == "remove" {
			*externalID = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be a string")
		}
		*externalID = strings.TrimSpace(value)
	case "members":
		switch op {
		case "add":
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				memberSet[id] = struct{}{}
			}
		case "replace":
			clear(memberSet)
			if len(strings.TrimSpace(string(rawValue))) == 0 || strings.TrimSpace(string(rawValue)) == "null" {
				return nil
			}
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				memberSet[id] = struct{}{}
			}
		case "remove":
			if len(strings.TrimSpace(string(rawValue))) == 0 || strings.TrimSpace(string(rawValue)) == "null" {
				clear(memberSet)
				return nil
			}
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				delete(memberSet, id)
			}
		}
	default:
		return nil
	}
	return nil
}

func parseSCIMJSONString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func parseSCIMJSONBool(raw json.RawMessage) (bool, bool) {
	var value bool
	if err := json.Unmarshal(raw, &value); err == nil {
		return value, true
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return parseSCIMBoolString(asString)
	}
	return false, false
}

func extractSCIMEmailFromJSON(raw json.RawMessage) (string, bool) {
	if asString, ok := parseSCIMJSONString(raw); ok {
		return strings.TrimSpace(asString), true
	}
	var list []struct {
		Value   string `json:"value"`
		Primary bool   `json:"primary"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		fallback := ""
		for _, item := range list {
			value := strings.TrimSpace(item.Value)
			if value == "" {
				continue
			}
			if item.Primary {
				return value, true
			}
			if fallback == "" {
				fallback = value
			}
		}
		return fallback, true
	}
	var single struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.TrimSpace(single.Value), true
	}
	return "", false
}

func extractSCIMMemberIDsFromJSON(raw json.RawMessage) ([]string, error) {
	var list []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		ids := make([]string, 0, len(list))
		for _, item := range list {
			if value := strings.TrimSpace(item.Value); value != "" {
				ids = append(ids, value)
			}
		}
		return ids, nil
	}
	var single struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.Value) != "" {
		return []string{strings.TrimSpace(single.Value)}, nil
	}
	return nil, newSCIMError(http.StatusBadRequest, "invalidValue", "members value must be a list of member references with value")
}

func sortedMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		result = append(result, trimmed)
	}
	return result
}
