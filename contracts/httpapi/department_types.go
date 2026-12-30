package httpapi

import "time"

type Department struct {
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

type DepartmentList struct {
	Items []Department `json:"items" oa:"required"`
}

type DepartmentCreateRequest struct {
	Name             string  `json:"name" binding:"required"`
	ParentID         *string `json:"parentId,omitempty"`
	ExternalGroupKey string  `json:"externalGroupKey,omitempty"`
}

type DepartmentUpdateRequest struct {
	Name             *string `json:"name,omitempty"`
	ParentID         *string `json:"parentId,omitempty"`
	ExternalGroupKey *string `json:"externalGroupKey,omitempty"`
}

type DepartmentMember struct {
	DepartmentID string    `json:"departmentId"`
	UserID       string    `json:"userId"`
	Email        string    `json:"email"`
	DisplayName  string    `json:"displayName"`
	TenantRole   string    `json:"tenantRole"`
	Source       string    `json:"source"`
	CreatedAt    time.Time `json:"createdAt"`
}

type DepartmentMemberList struct {
	Items []DepartmentMember `json:"items" oa:"required"`
}

type DepartmentMembersAddRequest struct {
	UserIDs []string `json:"userIds" binding:"required"`
}

type IdentityGroup struct {
	ID                   string    `json:"id"`
	ExternalID           string    `json:"externalId,omitempty"`
	DisplayName          string    `json:"displayName"`
	MemberCount          int64     `json:"memberCount"`
	LinkedDepartmentID   string    `json:"linkedDepartmentId,omitempty"`
	LinkedDepartmentName string    `json:"linkedDepartmentName,omitempty"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

type IdentityGroupList struct {
	Items []IdentityGroup `json:"items" oa:"required"`
}
