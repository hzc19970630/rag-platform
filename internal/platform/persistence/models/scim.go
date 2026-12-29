package models

import "time"

// SCIMToken stores a salted SHA-256 hash of a tenant-scoped SCIM 2.0 bearer
// provisioning token. Raw secrets are returned once at creation and rejected
// everywhere outside /api/v1/scim/v2/*.
type SCIMToken struct {
	ID          string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID    string     `gorm:"size:64;not null;index" json:"tenantId"`
	CreatedBy   string     `gorm:"size:64;not null" json:"createdBy"`
	Name        string     `gorm:"size:255;not null" json:"name"`
	TokenPrefix string     `gorm:"column:token_prefix;size:32;not null;uniqueIndex" json:"tokenPrefix"`
	TokenHash   string     `gorm:"column:token_hash;size:128;not null;uniqueIndex" json:"-"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt   time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt   time.Time  `gorm:"not null" json:"updatedAt"`
}

func (SCIMToken) TableName() string { return "scim_tokens" }

// SCIMUser tracks a tenant-scoped SCIM 2.0 user lifecycle binding onto the
// shared users table. Keeping active state per tenant guarantees that
// deactivating a user in one tenant revokes access only in that tenant.
type SCIMUser struct {
	TenantID    string    `gorm:"primaryKey;size:64" json:"tenantId"`
	UserID      string    `gorm:"primaryKey;size:64" json:"userId"`
	ExternalID  string    `gorm:"column:external_id;size:255;not null;default:''" json:"externalId"`
	UserName    string    `gorm:"column:user_name;size:255;not null" json:"userName"`
	Email       string    `gorm:"size:255;not null" json:"email"`
	DisplayName string    `gorm:"column:display_name;size:255;not null;default:''" json:"displayName"`
	GivenName   string    `gorm:"column:given_name;size:255;not null;default:''" json:"givenName"`
	FamilyName  string    `gorm:"column:family_name;size:255;not null;default:''" json:"familyName"`
	Active      bool      `gorm:"not null" json:"active"`
	CreatedAt   time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt   time.Time `gorm:"not null" json:"updatedAt"`
}

func (SCIMUser) TableName() string { return "scim_users" }

// SCIMGroup stores one tenant-scoped IdP group pushed over SCIM 2.0.
type SCIMGroup struct {
	ID          string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID    string    `gorm:"size:64;not null;index" json:"tenantId"`
	ExternalID  string    `gorm:"column:external_id;size:255;not null;default:''" json:"externalId"`
	DisplayName string    `gorm:"column:display_name;size:255;not null" json:"displayName"`
	CreatedAt   time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt   time.Time `gorm:"not null" json:"updatedAt"`
}

func (SCIMGroup) TableName() string { return "scim_groups" }

// SCIMGroupMember associates one SCIM-managed user with a SCIM group inside a
// single tenant.
type SCIMGroupMember struct {
	TenantID  string    `gorm:"size:64;not null;index" json:"tenantId"`
	GroupID   string    `gorm:"primaryKey;size:64" json:"groupId"`
	UserID    string    `gorm:"primaryKey;size:64" json:"userId"`
	CreatedAt time.Time `gorm:"not null" json:"createdAt"`
}

func (SCIMGroupMember) TableName() string { return "scim_group_members" }
