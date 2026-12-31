package identity

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ListIdentityGroups lists the tenant's SCIM-provisioned groups alongside
// member counts and any bound department in 3 batched O(N) queries.
func (s *Service) ListIdentityGroups(ctx context.Context, principal authz.Principal) ([]IdentityGroupView, error) {
	if err := s.requireTenantMember(ctx, principal); err != nil {
		return nil, err
	}
	tdb := s.tenantDB()
	if !tdb.Migrator().HasTable(&models.SCIMGroup{}) {
		return []IdentityGroupView{}, nil
	}
	var groups []models.SCIMGroup
	counts := make(map[string]int64)
	deptByKey := make(map[string]models.Department)
	if err := tenantdb.InTx(ctx, tdb, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Order("display_name ASC, id ASC").
			Find(&groups).Error; err != nil {
			return fmt.Errorf("list identity groups: %w", err)
		}
		if len(groups) == 0 {
			return nil
		}
		if tx.Migrator().HasTable(&models.SCIMGroupMember{}) {
			var agg []struct {
				GroupID string `gorm:"column:group_id"`
				Count   int64  `gorm:"column:cnt"`
			}
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.SCIMGroupMember{}).
				Select("group_id, COUNT(*) AS cnt").
				Group("group_id").
				Scan(&agg).Error; err != nil {
				return fmt.Errorf("count scim group members: %w", err)
			}
			for _, item := range agg {
				counts[item.GroupID] = item.Count
			}
		}
		if tx.Migrator().HasTable(&models.Department{}) {
			var bound []models.Department
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("external_group_key <> ''").
				Find(&bound).Error; err != nil {
				return fmt.Errorf("load bound departments: %w", err)
			}
			for _, dept := range bound {
				deptByKey[normalizeGroupKey(dept.ExternalGroupKey)] = dept
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return []IdentityGroupView{}, nil
	}
	out := make([]IdentityGroupView, 0, len(groups))
	for _, g := range groups {
		view := IdentityGroupView{
			ID:          g.ID,
			ExternalID:  g.ExternalID,
			DisplayName: g.DisplayName,
			MemberCount: counts[g.ID],
			UpdatedAt:   g.UpdatedAt.UTC(),
		}
		for _, candidate := range scimGroupKeyCandidates(g) {
			if dept, ok := deptByKey[candidate]; ok {
				view.LinkedDepartmentID = dept.ID
				view.LinkedDepartmentName = dept.Name
				break
			}
		}
		out = append(out, view)
	}
	return out, nil
}

// retainUsersBySiblingSCIMGroupsTx returns, for each department in depts, the
// set of user IDs still granted that department through any surviving sibling
// SCIM group (id <> excludeGroupID) in the tenant.
func retainUsersBySiblingSCIMGroupsTx(tx *gorm.DB, tenantID, excludeGroupID string, depts []models.Department) (map[string]map[string]struct{}, error) {
	retained := make(map[string]map[string]struct{}, len(depts))
	if len(depts) == 0 || !tx.Migrator().HasTable(&models.SCIMGroup{}) || !tx.Migrator().HasTable(&models.SCIMGroupMember{}) {
		return retained, nil
	}
	var otherGroups []models.SCIMGroup
	q := tx.Where("tenant_id = ?", tenantID)
	if excludeGroupID != "" {
		q = q.Where("id <> ?", excludeGroupID)
	}
	if err := q.Find(&otherGroups).Error; err != nil {
		return nil, fmt.Errorf("load sibling scim groups: %w", err)
	}
	if len(otherGroups) == 0 {
		return retained, nil
	}
	deptIDsByKey := make(map[string][]string, len(depts))
	for _, dept := range depts {
		if key := normalizeGroupKey(dept.ExternalGroupKey); key != "" {
			deptIDsByKey[key] = append(deptIDsByKey[key], dept.ID)
		}
	}
	groupToDeptIDs := make(map[string][]string)
	matchedGroupIDs := make([]string, 0)
	for _, g := range otherGroups {
		seenDept := make(map[string]struct{})
		for _, cand := range scimGroupKeyCandidates(g) {
			for _, deptID := range deptIDsByKey[cand] {
				if _, dup := seenDept[deptID]; dup {
					continue
				}
				seenDept[deptID] = struct{}{}
				groupToDeptIDs[g.ID] = append(groupToDeptIDs[g.ID], deptID)
			}
		}
		if len(groupToDeptIDs[g.ID]) > 0 {
			matchedGroupIDs = append(matchedGroupIDs, g.ID)
		}
	}
	if len(matchedGroupIDs) == 0 {
		return retained, nil
	}
	var members []models.SCIMGroupMember
	if err := tx.Where("tenant_id = ? AND group_id IN ?", tenantID, matchedGroupIDs).Find(&members).Error; err != nil {
		return nil, fmt.Errorf("load retained scim group members: %w", err)
	}
	for _, m := range members {
		for _, deptID := range groupToDeptIDs[m.GroupID] {
			if retained[deptID] == nil {
				retained[deptID] = make(map[string]struct{})
			}
			retained[deptID][m.UserID] = struct{}{}
		}
	}
	return retained, nil
}

// cleanupDetachedSCIMDepartmentsTx removes SCIM-managed department memberships
// from any department that previously matched a SCIM group's displayName or
// externalId before a rename/update and no longer matches the updated group
// (while preserving members that still belong via another matching SCIM group
// and never touching manual/OIDC/LDAP memberships).
func cleanupDetachedSCIMDepartmentsTx(tx *gorm.DB, tenantID string, previous, current models.SCIMGroup) (bool, error) {
	if previous.DisplayName == current.DisplayName && previous.ExternalID == current.ExternalID {
		return false, nil
	}
	if !tx.Migrator().HasTable(&models.Department{}) || !tx.Migrator().HasTable(&models.DepartmentMember{}) {
		return false, nil
	}
	var boundDepts []models.Department
	if err := tx.Where("tenant_id = ? AND external_group_key <> ''", tenantID).Find(&boundDepts).Error; err != nil {
		return false, fmt.Errorf("load bound departments for scim rename cleanup: %w", err)
	}
	if len(boundDepts) == 0 {
		return false, nil
	}
	prevKeys := make(map[string]struct{}, 3)
	for _, k := range scimGroupKeyCandidates(previous) {
		prevKeys[k] = struct{}{}
	}
	curKeys := make(map[string]struct{}, 3)
	for _, k := range scimGroupKeyCandidates(current) {
		curKeys[k] = struct{}{}
	}
	var detached []models.Department
	for _, dept := range boundDepts {
		key := normalizeGroupKey(dept.ExternalGroupKey)
		if _, wasMatched := prevKeys[key]; !wasMatched {
			continue
		}
		if _, stillMatched := curKeys[key]; stillMatched {
			continue
		}
		detached = append(detached, dept)
	}
	if len(detached) == 0 {
		return false, nil
	}
	retainedByDept, err := retainUsersBySiblingSCIMGroupsTx(tx, tenantID, current.ID, detached)
	if err != nil {
		return false, err
	}
	changed := false
	for _, dept := range detached {
		q := tx.Where("tenant_id = ? AND department_id = ? AND source = ?", tenantID, dept.ID, models.DepartmentSourceSCIM)
		if keep := retainedByDept[dept.ID]; len(keep) > 0 {
			keepUsers := make([]string, 0, len(keep))
			for uid := range keep {
				keepUsers = append(keepUsers, uid)
			}
			q = q.Where("user_id NOT IN ?", keepUsers)
		}
		res := q.Delete(&models.DepartmentMember{})
		if res.Error != nil {
			return false, fmt.Errorf("prune detached scim department members: %w", res.Error)
		}
		if res.RowsAffected > 0 {
			changed = true
		}
	}
	return changed, nil
}

// syncSCIMGroupToDepartmentsTx reconciles SCIM group members into any tenant
// department whose external_group_key matches the group (preserving manual
// assignments) and reports whether authorization caches must be bumped.
func syncSCIMGroupToDepartmentsTx(tx *gorm.DB, tenantID string, group models.SCIMGroup, nextMemberIDs []string, deleted bool, now time.Time) (bool, error) {
	changed := false
	// Any folder ACL directly granted to this SCIM group requires cache refresh.
	if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
		if deleted {
			res := tx.Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", tenantID, models.FolderACLPrincipalGroup, group.ID).
				Delete(&models.FolderACLEntry{})
			if res.Error != nil {
				return false, fmt.Errorf("delete scim group folder acls: %w", res.Error)
			}
			if res.RowsAffected > 0 {
				changed = true
			}
		} else {
			var aclCount int64
			if err := tx.Model(&models.FolderACLEntry{}).
				Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", tenantID, models.FolderACLPrincipalGroup, group.ID).
				Count(&aclCount).Error; err != nil {
				return false, fmt.Errorf("count scim group folder acls: %w", err)
			}
			if aclCount > 0 {
				changed = true
			}
		}
	}
	if tx.Migrator().HasTable(&models.DocumentSourceACL{}) {
		if deleted {
			res := tx.Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", tenantID, models.FolderACLPrincipalGroup, group.ID).
				Delete(&models.DocumentSourceACL{})
			if res.Error != nil {
				return false, fmt.Errorf("delete scim group document source acls: %w", res.Error)
			}
			if res.RowsAffected > 0 {
				changed = true
			}
		} else {
			var aclCount int64
			if err := tx.Model(&models.DocumentSourceACL{}).
				Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", tenantID, models.FolderACLPrincipalGroup, group.ID).
				Count(&aclCount).Error; err != nil {
				return false, fmt.Errorf("count scim group document source acls: %w", err)
			}
			if aclCount > 0 {
				changed = true
			}
		}
	}
	if !tx.Migrator().HasTable(&models.Department{}) || !tx.Migrator().HasTable(&models.DepartmentMember{}) {
		return changed, nil
	}
	var boundDepts []models.Department
	if err := tx.Where("tenant_id = ? AND external_group_key <> ''", tenantID).Find(&boundDepts).Error; err != nil {
		return false, fmt.Errorf("load bound departments for scim sync: %w", err)
	}
	if len(boundDepts) == 0 {
		return changed, nil
	}
	candSet := make(map[string]struct{}, 3)
	for _, key := range scimGroupKeyCandidates(group) {
		candSet[key] = struct{}{}
	}
	matchedDepts := make([]models.Department, 0, 2)
	matchedDeptIDs := make([]string, 0, 2)
	for _, dept := range boundDepts {
		if _, ok := candSet[normalizeGroupKey(dept.ExternalGroupKey)]; ok {
			matchedDepts = append(matchedDepts, dept)
			matchedDeptIDs = append(matchedDeptIDs, dept.ID)
		}
	}
	if len(matchedDepts) == 0 {
		return changed, nil
	}
	retainedByDept, err := retainUsersBySiblingSCIMGroupsTx(tx, tenantID, group.ID, matchedDepts)
	if err != nil {
		return false, err
	}
	if deleted {
		for _, dept := range matchedDepts {
			q := tx.Where("tenant_id = ? AND department_id = ? AND source = ?", tenantID, dept.ID, models.DepartmentSourceSCIM)
			if keep := retainedByDept[dept.ID]; len(keep) > 0 {
				keepUsers := make([]string, 0, len(keep))
				for uid := range keep {
					keepUsers = append(keepUsers, uid)
				}
				q = q.Where("user_id NOT IN ?", keepUsers)
			}
			res := q.Delete(&models.DepartmentMember{})
			if res.Error != nil {
				return false, fmt.Errorf("clear scim department members on group delete: %w", res.Error)
			}
			if res.RowsAffected > 0 {
				changed = true
			}
		}
		return changed, nil
	}

	nextSet := make(map[string]struct{}, len(nextMemberIDs))
	for _, uid := range nextMemberIDs {
		nextSet[uid] = struct{}{}
	}
	var existing []models.DepartmentMember
	if err := tx.Where("tenant_id = ? AND department_id IN ?", tenantID, matchedDeptIDs).Find(&existing).Error; err != nil {
		return false, fmt.Errorf("load department members for scim sync: %w", err)
	}
	existingByDeptUser := make(map[string]string, len(existing))
	staleByDept := make(map[string][]string, len(matchedDeptIDs))
	for _, row := range existing {
		existingByDeptUser[row.DepartmentID+"|"+row.UserID] = row.Source
		if row.Source == models.DepartmentSourceSCIM {
			_, inNext := nextSet[row.UserID]
			_, inSibling := retainedByDept[row.DepartmentID][row.UserID]
			if !inNext && !inSibling {
				staleByDept[row.DepartmentID] = append(staleByDept[row.DepartmentID], row.UserID)
			}
		}
	}
	for _, deptID := range matchedDeptIDs {
		staleUserIDs := staleByDept[deptID]
		if len(staleUserIDs) == 0 {
			continue
		}
		res := tx.Where("tenant_id = ? AND department_id = ? AND user_id IN ? AND source = ?",
			tenantID, deptID, staleUserIDs, models.DepartmentSourceSCIM).
			Delete(&models.DepartmentMember{})
		if res.Error != nil {
			return false, fmt.Errorf("remove stale scim department members: %w", res.Error)
		}
		if res.RowsAffected > 0 {
			changed = true
		}
	}
	toInsert := make([]models.DepartmentMember, 0, len(nextMemberIDs)*len(matchedDeptIDs))
	for _, deptID := range matchedDeptIDs {
		for _, uid := range nextMemberIDs {
			if _, exists := existingByDeptUser[deptID+"|"+uid]; !exists {
				toInsert = append(toInsert, models.DepartmentMember{
					TenantID:     tenantID,
					DepartmentID: deptID,
					UserID:       uid,
					Source:       models.DepartmentSourceSCIM,
					CreatedAt:    now,
				})
			}
		}
	}
	if len(toInsert) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&toInsert).Error; err != nil {
			return false, fmt.Errorf("insert scim department members: %w", err)
		}
		changed = true
	}
	return changed, nil
}

// syncUserDepartmentsFromGroups reconciles one user's OIDC or LDAP group claims
// against departments bound via external_group_key in O(D + G), never touching
// manually assigned department memberships.
func (s *Service) syncUserDepartmentsFromGroups(ctx context.Context, tenantID, userID string, groups []string, source string) error {
	if !s.db.Migrator().HasTable(&models.Department{}) || !s.db.Migrator().HasTable(&models.DepartmentMember{}) {
		return nil
	}
	var boundDepts []models.Department
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("external_group_key <> ''").
		Find(&boundDepts).Error; err != nil {
		return fmt.Errorf("load bound departments for %s sync: %w", source, err)
	}
	matchedSet := make(map[string]struct{}, 4)
	if len(boundDepts) > 0 {
		groupKeySet := make(map[string]struct{}, len(groups)*2)
		for _, raw := range groups {
			norm := normalizeGroupKey(raw)
			if norm == "" {
				continue
			}
			groupKeySet[norm] = struct{}{}
			// Extract CN from LDAP DN (e.g. "cn=risk-team,ou=groups,dc=corp" -> "risk-team").
			if strings.HasPrefix(norm, "cn=") {
				if comma := strings.IndexByte(norm, ','); comma > 3 {
					groupKeySet[strings.TrimSpace(norm[3:comma])] = struct{}{}
				}
			}
		}
		for _, dept := range boundDepts {
			if _, ok := groupKeySet[normalizeGroupKey(dept.ExternalGroupKey)]; ok {
				matchedSet[dept.ID] = struct{}{}
			}
		}
	}

	changed := false
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var existing []models.DepartmentMember
		if err := tenantdb.MustScoped(tx, tenantID).Where("user_id = ?", userID).Find(&existing).Error; err != nil {
			return fmt.Errorf("load user department members: %w", err)
		}
		existingDepts := make(map[string]string, len(existing))
		staleDeptIDs := make([]string, 0)
		for _, row := range existing {
			existingDepts[row.DepartmentID] = row.Source
			if row.Source == source {
				if _, keep := matchedSet[row.DepartmentID]; !keep {
					staleDeptIDs = append(staleDeptIDs, row.DepartmentID)
				}
			}
		}
		if len(staleDeptIDs) > 0 {
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("department_id IN ? AND user_id = ? AND source = ?", staleDeptIDs, userID, source).
				Delete(&models.DepartmentMember{}).Error; err != nil {
				return err
			}
			changed = true
		}
		toInsert := make([]models.DepartmentMember, 0, len(matchedSet))
		for deptID := range matchedSet {
			if _, exists := existingDepts[deptID]; !exists {
				toInsert = append(toInsert, models.DepartmentMember{
					TenantID:     tenantID,
					DepartmentID: deptID,
					UserID:       userID,
					Source:       source,
					CreatedAt:    now,
				})
			}
		}
		if len(toInsert) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&toInsert).Error; err != nil {
				return err
			}
			changed = true
		}
		return nil
	}); err != nil {
		return err
	}
	if changed {
		return s.notifyAuthorizationChanged(ctx, tenantID)
	}
	return nil
}

func backfillDepartmentFromSCIMTx(tx *gorm.DB, tenantID string, dept models.Department, now time.Time) (int64, error) {
	if dept.ExternalGroupKey == "" || !tx.Migrator().HasTable(&models.SCIMGroup{}) || !tx.Migrator().HasTable(&models.SCIMGroupMember{}) {
		return 0, nil
	}
	var groups []models.SCIMGroup
	if err := tx.Where("tenant_id = ?", tenantID).Find(&groups).Error; err != nil {
		return 0, fmt.Errorf("load scim groups for department backfill: %w", err)
	}
	wantKey := normalizeGroupKey(dept.ExternalGroupKey)
	matchedGroupIDs := make([]string, 0, 2)
	for _, g := range groups {
		for _, cand := range scimGroupKeyCandidates(g) {
			if cand == wantKey {
				matchedGroupIDs = append(matchedGroupIDs, g.ID)
				break
			}
		}
	}
	if len(matchedGroupIDs) == 0 {
		return 0, nil
	}
	var members []models.SCIMGroupMember
	if err := tx.Where("tenant_id = ? AND group_id IN ?", tenantID, matchedGroupIDs).Find(&members).Error; err != nil {
		return 0, fmt.Errorf("load scim group members for department backfill: %w", err)
	}
	if len(members) == 0 {
		return 0, nil
	}
	seen := make(map[string]struct{}, len(members))
	rows := make([]models.DepartmentMember, 0, len(members))
	for _, m := range members {
		if _, dup := seen[m.UserID]; dup {
			continue
		}
		seen[m.UserID] = struct{}{}
		rows = append(rows, models.DepartmentMember{
			TenantID:     tenantID,
			DepartmentID: dept.ID,
			UserID:       m.UserID,
			Source:       models.DepartmentSourceSCIM,
			CreatedAt:    now,
		})
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
		return 0, fmt.Errorf("backfill department members from scim: %w", err)
	}
	return int64(len(rows)), nil
}

func ensureDepartmentUniqueTx(tx *gorm.DB, tenantID, excludeID string, parentID *string, name, extKey string) error {
	var siblings []models.Department
	q := tenantdb.MustScoped(tx, tenantID)
	if parentID == nil {
		q = q.Where("parent_id IS NULL")
	} else {
		q = q.Where("parent_id = ?", *parentID)
	}
	if err := q.Find(&siblings).Error; err != nil {
		return fmt.Errorf("check sibling department names: %w", err)
	}
	for _, sib := range siblings {
		if sib.ID != excludeID && strings.EqualFold(sib.Name, name) {
			return fmt.Errorf("%w: department %q already exists under this parent", apperror.ErrConflict, name)
		}
	}
	if extKey != "" {
		var bound []models.Department
		if err := tenantdb.MustScoped(tx, tenantID).Where("external_group_key <> ''").Find(&bound).Error; err != nil {
			return fmt.Errorf("check department external group keys: %w", err)
		}
		for _, dept := range bound {
			if dept.ID != excludeID && strings.EqualFold(dept.ExternalGroupKey, extKey) {
				return fmt.Errorf("%w: externalGroupKey %q is already bound to department %q", apperror.ErrConflict, extKey, dept.Name)
			}
		}
	}
	return nil
}

func recordDepartmentAuditTx(tx *gorm.DB, principal authz.Principal, action, deptID, reason string) error {
	return tx.Create(&models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       action,
		ResourceType: "department",
		ResourceID:   deptID,
		Allowed:      true,
		Reason:       reason,
		RequestID:    truncate(principal.RequestID, 128),
		IPAddress:    truncate(principal.IPAddress, 128),
		UserAgent:    truncate(principal.UserAgent, 512),
	}).Error
}

func departmentView(row models.Department, memberCount int64) DepartmentView {
	return DepartmentView{
		ID:               row.ID,
		ParentID:         row.ParentID,
		Name:             row.Name,
		Path:             row.Path,
		Depth:            row.Depth,
		ExternalGroupKey: row.ExternalGroupKey,
		Source:           row.Source,
		MemberCount:      memberCount,
		CreatedAt:        row.CreatedAt.UTC(),
		UpdatedAt:        row.UpdatedAt.UTC(),
	}
}

func normalizeGroupKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func scimGroupKeyCandidates(group models.SCIMGroup) []string {
	out := make([]string, 0, 3)
	for _, raw := range []string{group.DisplayName, group.ExternalID, group.ID} {
		if norm := normalizeGroupKey(raw); norm != "" {
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
