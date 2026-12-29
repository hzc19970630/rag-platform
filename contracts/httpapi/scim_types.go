package httpapi

import (
	"encoding/json"
	"time"
)

// SCIMTokenCreateRequest issues a new tenant-scoped SCIM 2.0 bearer token.
type SCIMTokenCreateRequest struct {
	Name      string     `json:"name" binding:"required" oa:"required"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// SCIMToken is the safe metadata view of one tenant SCIM provisioning token.
type SCIMToken struct {
	ID          string     `json:"id" oa:"required"`
	Name        string     `json:"name" oa:"required"`
	TokenPrefix string     `json:"tokenPrefix" oa:"required"`
	CreatedBy   string     `json:"createdBy" oa:"required"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt" oa:"required"`
}

type SCIMTokenList struct {
	Items []SCIMToken `json:"items" oa:"required"`
}

type SCIMTokenCreateResponse struct {
	SCIMToken SCIMToken `json:"scimToken" oa:"required"`
	Token     string    `json:"token" oa:"required"`
}

// SCIMErrorResponse matches RFC 7644 §3.12 error payload structure.
type SCIMErrorResponse struct {
	Schemas  []string `json:"schemas" oa:"required"`
	Status   string   `json:"status" oa:"required"`
	SCIMType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

type SCIMMeta struct {
	ResourceType string `json:"resourceType" oa:"required"`
	Created      string `json:"created,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Location     string `json:"location,omitempty"`
}

type SCIMName struct {
	Formatted  string `json:"formatted,omitempty"`
	GivenName  string `json:"givenName,omitempty"`
	FamilyName string `json:"familyName,omitempty"`
}

type SCIMEmail struct {
	Value   string `json:"value" oa:"required"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

type SCIMGroupRef struct {
	Value   string `json:"value" oa:"required"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
}

type SCIMUser struct {
	Schemas     []string       `json:"schemas" oa:"required"`
	ID          string         `json:"id" oa:"required"`
	ExternalID  string         `json:"externalId,omitempty"`
	UserName    string         `json:"userName" oa:"required"`
	DisplayName string         `json:"displayName,omitempty"`
	Name        *SCIMName      `json:"name,omitempty"`
	Emails      []SCIMEmail    `json:"emails,omitempty"`
	Active      bool           `json:"active" oa:"required"`
	Groups      []SCIMGroupRef `json:"groups,omitempty"`
	Meta        SCIMMeta       `json:"meta" oa:"required"`
}

type SCIMUserWriteRequest struct {
	Schemas     []string    `json:"schemas,omitempty"`
	ExternalID  string      `json:"externalId,omitempty"`
	UserName    string      `json:"userName" binding:"required" oa:"required"`
	DisplayName string      `json:"displayName,omitempty"`
	Name        *SCIMName   `json:"name,omitempty"`
	Emails      []SCIMEmail `json:"emails,omitempty"`
	Active      *bool       `json:"active,omitempty"`
}

type SCIMUserListResponse struct {
	Schemas      []string   `json:"schemas" oa:"required"`
	TotalResults int        `json:"totalResults" oa:"required"`
	StartIndex   int        `json:"startIndex" oa:"required"`
	ItemsPerPage int        `json:"itemsPerPage" oa:"required"`
	Resources    []SCIMUser `json:"Resources" oa:"required"`
}

type SCIMMemberRef struct {
	Value   string `json:"value" oa:"required"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
}

type SCIMGroup struct {
	Schemas     []string        `json:"schemas" oa:"required"`
	ID          string          `json:"id" oa:"required"`
	ExternalID  string          `json:"externalId,omitempty"`
	DisplayName string          `json:"displayName" oa:"required"`
	Members     []SCIMMemberRef `json:"members" oa:"required"`
	Meta        SCIMMeta        `json:"meta" oa:"required"`
}

type SCIMGroupWriteRequest struct {
	Schemas     []string        `json:"schemas,omitempty"`
	ExternalID  string          `json:"externalId,omitempty"`
	DisplayName string          `json:"displayName" binding:"required" oa:"required"`
	Members     []SCIMMemberRef `json:"members,omitempty"`
}

type SCIMGroupListResponse struct {
	Schemas      []string    `json:"schemas" oa:"required"`
	TotalResults int         `json:"totalResults" oa:"required"`
	StartIndex   int         `json:"startIndex" oa:"required"`
	ItemsPerPage int         `json:"itemsPerPage" oa:"required"`
	Resources    []SCIMGroup `json:"Resources" oa:"required"`
}

type SCIMPatchOperation struct {
	Op    string          `json:"op" binding:"required" oa:"required"`
	Path  string          `json:"path,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

type SCIMPatchRequest struct {
	Schemas    []string             `json:"schemas,omitempty"`
	Operations []SCIMPatchOperation `json:"Operations" binding:"required" oa:"required"`
}

type SCIMFeatureSupport struct {
	Supported bool `json:"supported" oa:"required"`
}

type SCIMBulkSupport struct {
	Supported      bool `json:"supported" oa:"required"`
	MaxOperations  int  `json:"maxOperations" oa:"required"`
	MaxPayloadSize int  `json:"maxPayloadSize" oa:"required"`
}

type SCIMFilterSupport struct {
	Supported  bool `json:"supported" oa:"required"`
	MaxResults int  `json:"maxResults" oa:"required"`
}

type SCIMAuthScheme struct {
	Type        string `json:"type" oa:"required"`
	Name        string `json:"name" oa:"required"`
	Description string `json:"description" oa:"required"`
	Primary     bool   `json:"primary,omitempty"`
}

type SCIMServiceProviderConfig struct {
	Schemas               []string           `json:"schemas" oa:"required"`
	Patch                 SCIMFeatureSupport `json:"patch" oa:"required"`
	Bulk                  SCIMBulkSupport    `json:"bulk" oa:"required"`
	Filter                SCIMFilterSupport  `json:"filter" oa:"required"`
	ChangePassword        SCIMFeatureSupport `json:"changePassword" oa:"required"`
	Sort                  SCIMFeatureSupport `json:"sort" oa:"required"`
	ETag                  SCIMFeatureSupport `json:"etag" oa:"required"`
	AuthenticationSchemes []SCIMAuthScheme   `json:"authenticationSchemes" oa:"required"`
	Meta                  SCIMMeta           `json:"meta" oa:"required"`
}

type SCIMResourceType struct {
	Schemas     []string `json:"schemas" oa:"required"`
	ID          string   `json:"id" oa:"required"`
	Name        string   `json:"name" oa:"required"`
	Endpoint    string   `json:"endpoint" oa:"required"`
	Description string   `json:"description,omitempty"`
	Schema      string   `json:"schema" oa:"required"`
	Meta        SCIMMeta `json:"meta" oa:"required"`
}

type SCIMResourceTypeListResponse struct {
	Schemas      []string           `json:"schemas" oa:"required"`
	TotalResults int                `json:"totalResults" oa:"required"`
	StartIndex   int                `json:"startIndex" oa:"required"`
	ItemsPerPage int                `json:"itemsPerPage" oa:"required"`
	Resources    []SCIMResourceType `json:"Resources" oa:"required"`
}

type SCIMSchemaAttribute struct {
	Name        string `json:"name" oa:"required"`
	Type        string `json:"type" oa:"required"`
	MultiValued bool   `json:"multiValued" oa:"required"`
	Required    bool   `json:"required" oa:"required"`
	CaseExact   bool   `json:"caseExact,omitempty"`
	Mutability  string `json:"mutability,omitempty"`
	Returned    string `json:"returned,omitempty"`
	Uniqueness  string `json:"uniqueness,omitempty"`
}

type SCIMSchemaDefinition struct {
	Schemas     []string              `json:"schemas" oa:"required"`
	ID          string                `json:"id" oa:"required"`
	Name        string                `json:"name" oa:"required"`
	Description string                `json:"description,omitempty"`
	Attributes  []SCIMSchemaAttribute `json:"attributes" oa:"required"`
	Meta        SCIMMeta              `json:"meta" oa:"required"`
}

type SCIMSchemaListResponse struct {
	Schemas      []string               `json:"schemas" oa:"required"`
	TotalResults int                    `json:"totalResults" oa:"required"`
	StartIndex   int                    `json:"startIndex" oa:"required"`
	ItemsPerPage int                    `json:"itemsPerPage" oa:"required"`
	Resources    []SCIMSchemaDefinition `json:"Resources" oa:"required"`
}
