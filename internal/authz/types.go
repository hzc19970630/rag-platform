package authz

import (
	"context"

	"github.com/hzc19970630/rag-platform/internal/contracts/authzscope"
)

type Principal struct {
	SubjectID    string   `json:"subjectId"`
	TenantID     string   `json:"tenantId"`
	Capabilities []string `json:"capabilities,omitempty"`
	// CredentialType is session, api_key or dev. It is part of the audit record
	// and decides whether Capabilities narrows the role.
	CredentialType string `json:"credentialType,omitempty"`
	CredentialID   string `json:"credentialId,omitempty"`
	// AuthSource is "external" (OIDC/LDAP/SCIM/dev) or "local" (B25 break-glass
	// local bootstrap admin). MustChangePassword and MFASetupRequired gate
	// protected routes until initial password rotation / MFA enrollment finish.
	AuthSource         string `json:"authSource,omitempty"`
	MustChangePassword bool   `json:"mustChangePassword,omitempty"`
	MFAEnabled         bool   `json:"mfaEnabled,omitempty"`
	MFASetupRequired   bool   `json:"mfaSetupRequired,omitempty"`
	// APIKeyKnowledgeBaseIDs is the key's own scope. Empty means "all knowledge
	// bases the subject can read"; the role scope is still applied.
	APIKeyKnowledgeBaseIDs []string `json:"-"`
	// APIKeyAllowedMCPTools optionally restricts an API key to a closed subset
	// of first-party MCP tools. Empty means unrestricted for backward compat.
	APIKeyAllowedMCPTools []string `json:"-"`
	// APIKeyRateLimitPerMinute optionally caps requests per minute for this key
	// on top of the tenant limiter. Non-positive disables per-key limiting.
	APIKeyRateLimitPerMinute int `json:"-"`
	// Request metadata travels with the principal so every audit row carries the
	// correlation id and client origin without threading a second context type
	// through each service.
	RequestID string `json:"-"`
	IPAddress string `json:"-"`
	UserAgent string `json:"-"`
}

type AccessContext struct {
	Principal
	RequestID   string
	DevIdentity bool
}

type QueryTarget struct {
	KnowledgeBaseID  string
	KnowledgeBaseIDs []string
}

// ResourceTarget names the object a resource action applies to. When
// FolderID is set, checks target that folder (or a document inside it) via
// folders.path subtree inheritance. Setting FolderScoped with an empty
// FolderID targets the root level outside all folders, which requires
// knowledge-base-level permissions; leaving both zero targets the knowledge
// base workspace itself.
type ResourceTarget struct {
	KnowledgeBaseID string
	FolderID        string
	FolderScoped    bool
}

// FolderAccess describes the folder subtree visible to a non-member of a
// knowledge base.
type FolderAccess = authzscope.FolderAccess

// FolderGrant is an alias for FolderAccess kept for caller clarity.
type FolderGrant = authzscope.FolderGrant

// AuthorizationScope is the resolved visibility envelope aliased from
// internal/contracts/authzscope so domain and adapter ports share one type
// without a reverse dependency on internal/authz.
type AuthorizationScope = authzscope.AuthorizationScope

type ResourceRef struct {
	TenantID        string
	KnowledgeBaseID string
	FolderID        string
	ResourceID      string
	ResourceType    string
}

type AuthorizationPort interface {
	BuildScope(context.Context, Principal, QueryTarget) (AuthorizationScope, error)
	CanRead(context.Context, AuthorizationScope, ResourceRef) (bool, error)
	FilterReadable(context.Context, AuthorizationScope, []ResourceRef) ([]ResourceRef, error)
}
