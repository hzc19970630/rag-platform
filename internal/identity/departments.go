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
	"gorm.io/gorm/clause"
)

const (
	MaxDepartmentDepth        = 12
	MaxBatchDepartmentMembers = 200
)

type DepartmentView struct {
	ID               string    `json:"id"`
	ParentID         *string   `json:"parentId,omitempty"`
	Name             string    `json:"name"`
	Path             string    `json:"path"`
	Depth            int       `json:"depth"`
	ExternalGroupKey string    `json:"externalGroupKey,omitempty"`
	Source           string    `json:"source"`
	MemberCount      int64     `json:"memberCount"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type DepartmentCreateInput struct {
	Name             string  `json:"name"`
	ParentID         *string `json:"parentId,omitempty"`
	ExternalGroupKey string  `json:"externalGroupKey,omitempty"`
}

type DepartmentUpdateInput struct {
	Name             *string `json:"name,omitempty"`
	ParentID         *string `json:"parentId,omitempty"`
	ParentIDSet      bool    `json:"-"`
	ExternalGroupKey *string `json:"externalGroupKey,omitempty"`
}

type DepartmentMemberView struct {
	DepartmentID string    `json:"departmentId"`
	UserID       string    `json:"userId"`
	Email        string    `json:"email"`
	DisplayName  string    `json:"displayName"`
	TenantRole   string    `json:"tenantRole"`
	Source       string    `json:"source"`
	CreatedAt    time.Time `json:"createdAt"`
}

type IdentityGroupView struct {
	ID                   string    `json:"id"`
	ExternalID           string    `json:"externalId,omitempty"`
	DisplayName          string    `json:"displayName"`
	MemberCount          int64     `json:"memberCount"`
	LinkedDepartmentID   string    `json:"linkedDepartmentId,omitempty"`
	LinkedDepartmentName string    `json:"linkedDepartmentName,omitempty"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

func (s *Service) requireTenantMember(ctx context.Context, principal authz.Principal) error {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	var membership models.Membership
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, principal.TenantID).
			First(&membership, "user_id = ?", principal.SubjectID).Error
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperror.ErrForbidden
		}
		return fmt.Errorf("load tenant membership: %w", err)
	}
	return nil
}

func (s *Service) requireDepartmentAdminSession(ctx context.Context, principal authz.Principal) error {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	return s.requireTenantAdminMembership(ctx, principal.TenantID, principal.SubjectID)
}

// ListDepartments returns the tenant's department hierarchy ordered by depth
// and path with per-department member counts in 2 batched O(N) queries.
func (s *Service) ListDepartments(ctx context.Context, principal authz.Principal) ([]DepartmentView, error) {
	if err := s.requireTenantMember(ctx, principal); err != nil {
		return nil, err
	}
	tdb := s.tenantDB()
	if !tdb.Migrator().HasTable(&models.Department{}) {
		return []DepartmentView{}, nil
	}
	var rows []models.Department
	counts := make(map[string]int64)
	if err := tenantdb.InTx(ctx, tdb, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Order("depth ASC, path ASC, name ASC").
			Find(&rows).Error; err != nil {
			return fmt.Errorf("list departments: %w", err)
		}
		if len(rows) > 0 && tx.Migrator().HasTable(&models.DepartmentMember{}) {
			var agg []struct {
				DepartmentID string `gorm:"column:department_id"`
				Count        int64  `gorm:"column:cnt"`
			}
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.DepartmentMember{}).
				Select("department_id, COUNT(*) AS cnt").
				Group("department_id").
				Scan(&agg).Error; err != nil {
				return fmt.Errorf("count department members: %w", err)
			}
			for _, item := range agg {
				counts[item.DepartmentID] = item.Count
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	out := make([]DepartmentView, 0, len(rows))
	for _, row := range rows {
		out = append(out, departmentView(row, counts[row.ID]))
	}
	return out, nil
}

func (s *Service) CreateDepartment(ctx context.Context, principal authz.Principal, input DepartmentCreateInput) (DepartmentView, error) {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return DepartmentView{}, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 255 {
		return DepartmentView{}, apperror.Invalidf("department name must be between 1 and 255 characters")
	}
	extKey := strings.TrimSpace(input.ExternalGroupKey)
	if len(extKey) > 255 {
		return DepartmentView{}, apperror.Invalidf("externalGroupKey must be 255 characters or fewer")
	}
	var parentID *string
	if input.ParentID != nil && strings.TrimSpace(*input.ParentID) != "" {
		pid := strings.TrimSpace(*input.ParentID)
		parentID = &pid
	}
	id, err := newIdentityID("dept")
	if err != nil {
		return DepartmentView{}, err
	}
	now := time.Now().UTC()
	var created models.Department
	var syncedCount int64
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockTenantXact(tx, principal.TenantID); err != nil {
			return err
		}
		depth := 1
		path := "/" + id + "/"
		if parentID != nil {
			var parent models.Department
			if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", *parentID).First(&parent).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return apperror.ErrNotFound
				}
				return fmt.Errorf("load parent department: %w", err)
			}
			if parent.Depth+1 > MaxDepartmentDepth {
				return apperror.Invalidf("department hierarchy exceeds maximum depth %d", MaxDepartmentDepth)
			}
			depth = parent.Depth + 1
			path = parent.Path + id + "/"
		}
		if err := ensureDepartmentUniqueTx(tx, principal.TenantID, "", parentID, name, extKey); err != nil {
			return err
		}
		created = models.Department{
			ID:               id,
			TenantID:         principal.TenantID,
			ParentID:         parentID,
			Name:             name,
			Path:             path,
			Depth:            depth,
			ExternalGroupKey: extKey,
			Source:           models.DepartmentSourceManual,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := tx.Create(&created).Error; err != nil {
			return fmt.Errorf("create department: %w", err)
		}
		if extKey != "" {
			cnt, err := backfillDepartmentFromSCIMTx(tx, principal.TenantID, created, now)
			if err != nil {
				return err
			}
			syncedCount = cnt
		}
		return recordDepartmentAuditTx(tx, principal, "department_created", created.ID, fmt.Sprintf("name=%s;parent=%s;extKey=%s", created.Name, derefString(parentID), extKey))
	}); err != nil {
		return DepartmentView{}, err
	}
	if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
		return DepartmentView{}, err
	}
	return departmentView(created, syncedCount), nil
}

func (s *Service) UpdateDepartment(ctx context.Context, principal authz.Principal, deptID string, input DepartmentUpdateInput) (DepartmentView, error) {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return DepartmentView{}, err
	}
	deptID = strings.TrimSpace(deptID)
	if deptID == "" {
		return DepartmentView{}, apperror.ErrNotFound
	}
	now := time.Now().UTC()
	var updated models.Department
	var memberCount int64
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockTenantXact(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.Department
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", deptID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load department: %w", err)
		}
		nextName := current.Name
		if input.Name != nil {
			nextName = strings.TrimSpace(*input.Name)
			if nextName == "" || len(nextName) > 255 {
				return apperror.Invalidf("department name must be between 1 and 255 characters")
			}
		}
		nextExtKey := current.ExternalGroupKey
		extKeyChanged := false
		if input.ExternalGroupKey != nil {
			nextExtKey = strings.TrimSpace(*input.ExternalGroupKey)
			if len(nextExtKey) > 255 {
				return apperror.Invalidf("externalGroupKey must be 255 characters or fewer")
			}
			extKeyChanged = !strings.EqualFold(nextExtKey, current.ExternalGroupKey)
		}
		nextParentID := current.ParentID
		moving := false
		if input.ParentIDSet {
			var targetPID *string
			if input.ParentID != nil && strings.TrimSpace(*input.ParentID) != "" {
				pid := strings.TrimSpace(*input.ParentID)
				targetPID = &pid
			}
			if derefString(targetPID) != derefString(current.ParentID) {
				nextParentID = targetPID
				moving = true
			}
		}

		nextPath := current.Path
		nextDepth := current.Depth
		var descendants []models.Department
		if moving {
			var targetParentPath string
			targetParentDepth := 0
			if nextParentID != nil {
				if *nextParentID == current.ID {
					return apperror.Invalidf("department cannot be moved under itself")
				}
				var parent models.Department
				if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", *nextParentID).First(&parent).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return apperror.ErrNotFound
					}
					return fmt.Errorf("load target parent department: %w", err)
				}
				if strings.HasPrefix(parent.Path, current.Path) {
					return apperror.Invalidf("cannot move department into its own descendant")
				}
				targetParentPath = parent.Path
				targetParentDepth = parent.Depth
			}
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("path LIKE ? AND id <> ?", current.Path+"%", current.ID).
				Find(&descendants).Error; err != nil {
				return fmt.Errorf("load descendant departments: %w", err)
			}
			maxSubtreeOffset := 0
			for _, desc := range descendants {
				if offset := desc.Depth - current.Depth; offset > maxSubtreeOffset {
					maxSubtreeOffset = offset
				}
			}
			nextDepth = targetParentDepth + 1
			if nextDepth+maxSubtreeOffset > MaxDepartmentDepth {
				return apperror.Invalidf("moving department would exceed maximum depth %d", MaxDepartmentDepth)
			}
			if targetParentPath == "" {
				nextPath = "/" + current.ID + "/"
			} else {
				nextPath = targetParentPath + current.ID + "/"
			}
		}

		if err := ensureDepartmentUniqueTx(tx, principal.TenantID, current.ID, nextParentID, nextName, nextExtKey); err != nil {
			return err
		}

		depthDelta := nextDepth - current.Depth
		oldPath := current.Path
		current.Name = nextName
		current.ParentID = nextParentID
		current.Path = nextPath
		current.Depth = nextDepth
		current.ExternalGroupKey = nextExtKey
		current.UpdatedAt = now
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Department{}).
			Where("id = ?", current.ID).
			Updates(map[string]any{
				"name":               current.Name,
				"parent_id":          current.ParentID,
				"path":               current.Path,
				"depth":              current.Depth,
				"external_group_key": current.ExternalGroupKey,
				"updated_at":         now,
			}).Error; err != nil {
			return fmt.Errorf("update department: %w", err)
		}
		// Single set-based O(1) SQL statement for descendant path and depth rewrite.
		if moving && len(descendants) > 0 {
			prefixLen := len(oldPath) + 1 // SQL substr is 1-indexed.
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Department{}).
				Where("path LIKE ? AND id <> ?", oldPath+"%", current.ID).
				Updates(map[string]any{
					"path":       gorm.Expr("? || substr(path, ?)", nextPath, prefixLen),
					"depth":      gorm.Expr("depth + ?", depthDelta),
					"updated_at": now,
				}).Error; err != nil {
				return fmt.Errorf("update descendant departments: %w", err)
			}
		}
		if extKeyChanged {
			// Clear stale external-synced rows (SCIM/OIDC/LDAP) bound to the old key
			// while preserving manually assigned members.
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("department_id = ? AND source IN ?", current.ID, []string{
					models.DepartmentSourceSCIM,
					models.DepartmentSourceOIDC,
					models.DepartmentSourceLDAP,
				}).
				Delete(&models.DepartmentMember{}).Error; err != nil {
				return fmt.Errorf("clear stale external department members: %w", err)
			}
			if nextExtKey != "" {
				if _, err := backfillDepartmentFromSCIMTx(tx, principal.TenantID, current, now); err != nil {
					return err
				}
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.DepartmentMember{}).
			Where("department_id = ?", current.ID).Count(&memberCount).Error; err != nil {
			return fmt.Errorf("count department members: %w", err)
		}
		updated = current
		return recordDepartmentAuditTx(tx, principal, "department_updated", current.ID, fmt.Sprintf("name=%s;parent=%s;extKey=%s", current.Name, derefString(nextParentID), nextExtKey))
	}); err != nil {
		return DepartmentView{}, err
	}
	if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
		return DepartmentView{}, err
	}
	return departmentView(updated, memberCount), nil
}

func (s *Service) DeleteDepartment(ctx context.Context, principal authz.Principal, deptID string) error {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return err
	}
	deptID = strings.TrimSpace(deptID)
	if deptID == "" {
		return apperror.ErrNotFound
	}
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockTenantXact(tx, principal.TenantID); err != nil {
			return err
		}
		var current models.Department
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", deptID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load department for delete: %w", err)
		}
		var childCount int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Department{}).
			Where("parent_id = ?", current.ID).Count(&childCount).Error; err != nil {
			return fmt.Errorf("count child departments: %w", err)
		}
		if childCount > 0 {
			return apperror.Invalidf("department has %d sub-departments; remove or move them first", childCount)
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Where("department_id = ?", current.ID).Delete(&models.DepartmentMember{}).Error; err != nil {
			return fmt.Errorf("delete department members: %w", err)
		}
		if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalDepartment, current.ID).
				Delete(&models.FolderACLEntry{}).Error; err != nil {
				return fmt.Errorf("delete department folder acls: %w", err)
			}
		}
		if tx.Migrator().HasTable(&models.DocumentSourceACL{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("principal_type = ? AND principal_id = ?", models.FolderACLPrincipalDepartment, current.ID).
				Delete(&models.DocumentSourceACL{}).Error; err != nil {
				return fmt.Errorf("delete department document source acls: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Where("id = ?", current.ID).Delete(&models.Department{}).Error; err != nil {
			return fmt.Errorf("delete department: %w", err)
		}
		return recordDepartmentAuditTx(tx, principal, "department_deleted", current.ID, fmt.Sprintf("name=%s", current.Name))
	}); err != nil {
		return err
	}
	return s.notifyAuthorizationChanged(ctx, principal.TenantID)
}

func (s *Service) ListDepartmentMembers(ctx context.Context, principal authz.Principal, deptID string) ([]DepartmentMemberView, error) {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return nil, err
	}
	deptID = strings.TrimSpace(deptID)
	if deptID == "" {
		return nil, apperror.ErrNotFound
	}
	var rows []struct {
		DepartmentID string    `gorm:"column:department_id"`
		UserID       string    `gorm:"column:user_id"`
		Email        string    `gorm:"column:email"`
		DisplayName  string    `gorm:"column:display_name"`
		TenantRole   string    `gorm:"column:tenant_role"`
		Source       string    `gorm:"column:source"`
		CreatedAt    time.Time `gorm:"column:created_at"`
	}
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		var dept models.Department
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", deptID).First(&dept).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load department: %w", err)
		}
		return tx.Table("department_members dm").
			Select("dm.department_id, dm.user_id, u.email, u.display_name, COALESCE(m.role, '') AS tenant_role, dm.source, dm.created_at").
			Joins("JOIN users u ON u.id = dm.user_id").
			Joins("LEFT JOIN memberships m ON m.tenant_id = dm.tenant_id AND m.user_id = dm.user_id").
			Where("dm.tenant_id = ? AND dm.department_id = ?", principal.TenantID, dept.ID).
			Order("dm.created_at ASC, dm.user_id ASC").
			Scan(&rows).Error
	}); err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("list department members: %w", err)
	}
	out := make([]DepartmentMemberView, 0, len(rows))
	for _, r := range rows {
		out = append(out, DepartmentMemberView{
			DepartmentID: r.DepartmentID,
			UserID:       r.UserID,
			Email:        r.Email,
			DisplayName:  r.DisplayName,
			TenantRole:   r.TenantRole,
			Source:       r.Source,
			CreatedAt:    r.CreatedAt.UTC(),
		})
	}
	return out, nil
}

func (s *Service) AddDepartmentMembers(ctx context.Context, principal authz.Principal, deptID string, userIDs []string) ([]DepartmentMemberView, error) {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return nil, err
	}
	deptID = strings.TrimSpace(deptID)
	if deptID == "" {
		return nil, apperror.ErrNotFound
	}
	cleaned := dedupeStrings(userIDs)
	if len(cleaned) == 0 {
		return nil, apperror.Invalidf("userIds must not be empty")
	}
	if len(cleaned) > MaxBatchDepartmentMembers {
		return nil, apperror.Invalidf("at most %d users can be added per request", MaxBatchDepartmentMembers)
	}
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		var dept models.Department
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", deptID).First(&dept).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load department: %w", err)
		}
		// Batch-verify every target user is a member of this tenant in O(U).
		var memberRows []models.Membership
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("user_id IN ?", cleaned).Find(&memberRows).Error; err != nil {
			return fmt.Errorf("verify tenant members: %w", err)
		}
		if len(memberRows) != len(cleaned) {
			return apperror.Invalidf("one or more users are not members of this organization")
		}
		rows := make([]models.DepartmentMember, 0, len(cleaned))
		for _, uid := range cleaned {
			rows = append(rows, models.DepartmentMember{
				TenantID:     principal.TenantID,
				DepartmentID: dept.ID,
				UserID:       uid,
				Source:       models.DepartmentSourceManual,
				CreatedAt:    now,
			})
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "department_id"}, {Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"source"}),
		}).Create(&rows).Error; err != nil {
			return fmt.Errorf("add department members: %w", err)
		}
		return recordDepartmentAuditTx(tx, principal, "department_member_added", dept.ID, fmt.Sprintf("count=%d", len(cleaned)))
	}); err != nil {
		return nil, err
	}
	if err := s.notifyAuthorizationChanged(ctx, principal.TenantID); err != nil {
		return nil, err
	}
	return s.ListDepartmentMembers(ctx, principal, deptID)
}

func (s *Service) RemoveDepartmentMember(ctx context.Context, principal authz.Principal, deptID, userID string) error {
	if err := s.requireDepartmentAdminSession(ctx, principal); err != nil {
		return err
	}
	deptID = strings.TrimSpace(deptID)
	userID = strings.TrimSpace(userID)
	if deptID == "" || userID == "" {
		return apperror.ErrNotFound
	}
	if err := tenantdb.InTx(ctx, s.tenantDB(), principal.TenantID, func(tx *gorm.DB) error {
		var dept models.Department
		if err := tenantdb.MustScoped(tx, principal.TenantID).Where("id = ?", deptID).First(&dept).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load department: %w", err)
		}
		res := tenantdb.MustScoped(tx, principal.TenantID).
			Where("department_id = ? AND user_id = ?", dept.ID, userID).
			Delete(&models.DepartmentMember{})
		if res.Error != nil {
			return fmt.Errorf("remove department member: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		return recordDepartmentAuditTx(tx, principal, "department_member_removed", dept.ID, "user="+userID)
	}); err != nil {
		return err
	}
	return s.notifyAuthorizationChanged(ctx, principal.TenantID)
}
