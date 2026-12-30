package models

import "time"

const (
	DepartmentSourceManual = "manual"
	DepartmentSourceSCIM   = "scim"
	DepartmentSourceOIDC   = "oidc"
	DepartmentSourceLDAP   = "ldap"

	FolderACLPrincipalUser       = "user"
	FolderACLPrincipalDepartment = "department"
	FolderACLPrincipalGroup      = "group"
)

// Department is one node in a tenant's materialized-path organizational tree
// (B6-d). ExternalGroupKey optionally binds the department to an IdP group
// (SCIM Group displayName/externalId/id, OIDC group claim, or LDAP group).
type Department struct {
	ID               string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID         string    `gorm:"size:64;not null;index" json:"tenantId"`
	ParentID         *string   `gorm:"size:64;index" json:"parentId,omitempty"`
	Name             string    `gorm:"size:255;not null" json:"name"`
	Path             string    `gorm:"size:4096;not null" json:"path"`
	Depth            int       `gorm:"not null;default:1" json:"depth"`
	ExternalGroupKey string    `gorm:"column:external_group_key;size:255;not null;default:''" json:"externalGroupKey,omitempty"`
	Source           string    `gorm:"size:32;not null;default:'manual'" json:"source"`
	CreatedAt        time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt        time.Time `gorm:"not null" json:"updatedAt"`
}

func (Department) TableName() string { return "departments" }

// DepartmentMember associates a tenant user with a department. Source isolates
// IdP-managed memberships from manually assigned ones so re-syncs never delete
// manual assignments.
type DepartmentMember struct {
	TenantID     string    `gorm:"size:64;not null;index" json:"tenantId"`
	DepartmentID string    `gorm:"primaryKey;size:64" json:"departmentId"`
	UserID       string    `gorm:"primaryKey;size:64;index" json:"userId"`
	Source       string    `gorm:"size:32;not null;default:'manual'" json:"source"`
	CreatedAt    time.Time `gorm:"not null" json:"createdAt"`
}

func (DepartmentMember) TableName() string { return "department_members" }
