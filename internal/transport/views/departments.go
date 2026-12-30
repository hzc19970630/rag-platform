package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/identity"
)

func Department(row identity.DepartmentView) httpapi.Department {
	return httpapi.Department{
		ID:               row.ID,
		ParentID:         row.ParentID,
		Name:             row.Name,
		Path:             row.Path,
		Depth:            row.Depth,
		ExternalGroupKey: row.ExternalGroupKey,
		Source:           row.Source,
		MemberCount:      row.MemberCount,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

func DepartmentList(rows []identity.DepartmentView) httpapi.DepartmentList {
	items := make([]httpapi.Department, 0, len(rows))
	for _, row := range rows {
		items = append(items, Department(row))
	}
	return httpapi.DepartmentList{Items: items}
}

func DepartmentMemberList(rows []identity.DepartmentMemberView) httpapi.DepartmentMemberList {
	items := make([]httpapi.DepartmentMember, 0, len(rows))
	for _, row := range rows {
		items = append(items, httpapi.DepartmentMember{
			DepartmentID: row.DepartmentID,
			UserID:       row.UserID,
			Email:        row.Email,
			DisplayName:  row.DisplayName,
			TenantRole:   row.TenantRole,
			Source:       row.Source,
			CreatedAt:    row.CreatedAt,
		})
	}
	return httpapi.DepartmentMemberList{Items: items}
}

func IdentityGroupList(rows []identity.IdentityGroupView) httpapi.IdentityGroupList {
	items := make([]httpapi.IdentityGroup, 0, len(rows))
	for _, row := range rows {
		items = append(items, httpapi.IdentityGroup{
			ID:                   row.ID,
			ExternalID:           row.ExternalID,
			DisplayName:          row.DisplayName,
			MemberCount:          row.MemberCount,
			LinkedDepartmentID:   row.LinkedDepartmentID,
			LinkedDepartmentName: row.LinkedDepartmentName,
			UpdatedAt:            row.UpdatedAt,
		})
	}
	return httpapi.IdentityGroupList{Items: items}
}
