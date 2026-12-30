package authz

import (
	"context"
	"strings"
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
	// local bootstrap admin). MustChangePassword gates protected routes until
	// the initial break-glass password has been rotated.
	AuthSource         string `json:"authSource,omitempty"`
	MustChangePassword bool   `json:"mustChangePassword,omitempty"`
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
type FolderAccess struct {
	FolderIDs   []string `json:"folderIds"`
	FolderPaths []string `json:"folderPaths,omitempty"`
}

type AuthorizationScope struct {
	SubjectID              string                  `json:"subjectId"`
	TenantID               string                  `json:"tenantId"`
	CredentialType         string                  `json:"credentialType,omitempty"`
	KnowledgeBaseIDs       []string                `json:"knowledgeBaseIds"`
	ResourceIDs            []string                `json:"resourceIds"`
	Capabilities           []string                `json:"capabilities"`
	ACLVersion             string                  `json:"aclVersion"`
	FolderScopes           map[string]FolderAccess `json:"folderScopes,omitempty"`
	WritableFolderIDs      map[string][]string     `json:"writableFolderIds,omitempty"`
	BypassSourceACL        bool                    `json:"bypassSourceAcl,omitempty"`
	EffectiveDepartmentIDs []string                `json:"effectiveDepartmentIds,omitempty"`
	EffectiveGroupIDs      []string                `json:"effectiveGroupIds,omitempty"`
	SourceACLRestrictedKBs map[string]bool         `json:"sourceAclRestrictedKbs,omitempty"`
	SourceACLOnlyKBs       map[string]bool         `json:"sourceAclOnlyKbs,omitempty"`
}

// IsKBNarrowed reports whether document visibility within kbID is restricted
// by folder scopes or D4 per-document source ACLs for this scope.
func (s AuthorizationScope) IsKBNarrowed(kbID string) bool {
	if _, ok := s.FolderScopes[kbID]; ok {
		return true
	}
	if !s.BypassSourceACL && (s.SourceACLRestrictedKBs[kbID] || s.SourceACLOnlyKBs[kbID]) {
		return true
	}
	return false
}

// HasSourceACLRestriction reports whether any requested knowledge base (or any
// KB in scope when knowledgeBaseIDs is empty) requires D4 per-document source
// ACL filtering for this subject.
func (s AuthorizationScope) HasSourceACLRestriction(knowledgeBaseIDs []string) bool {
	if s.BypassSourceACL || (len(s.SourceACLRestrictedKBs) == 0 && len(s.SourceACLOnlyKBs) == 0) {
		return false
	}
	if len(knowledgeBaseIDs) == 0 {
		return true
	}
	for _, kbID := range knowledgeBaseIDs {
		if s.SourceACLRestrictedKBs[kbID] || s.SourceACLOnlyKBs[kbID] {
			return true
		}
	}
	return false
}

// SourceACLMatchSQL builds the parameterized EXISTS predicate matching the
// subject's user, effective department tree, or SCIM group grants in
// document_source_acls.
func (s AuthorizationScope) SourceACLMatchSQL(docIDExpr string) (string, []any) {
	clauses := []string{"(dsa.principal_type = 'user' AND dsa.principal_id = ?)"}
	args := []any{s.TenantID, s.SubjectID}
	if len(s.EffectiveDepartmentIDs) > 0 {
		clauses = append(clauses, "(dsa.principal_type = 'department' AND dsa.principal_id IN ?)")
		args = append(args, s.EffectiveDepartmentIDs)
	}
	if len(s.EffectiveGroupIDs) > 0 {
		clauses = append(clauses, "(dsa.principal_type = 'group' AND dsa.principal_id IN ?)")
		args = append(args, s.EffectiveGroupIDs)
	}
	sql := "EXISTS (SELECT 1 FROM document_source_acls dsa WHERE dsa.tenant_id = ? AND dsa.document_id = " + docIDExpr + " AND (" + strings.Join(clauses, " OR ") + "))"
	return sql, args
}

// SingleKBDocumentAccessSQL returns a parameterized SQL predicate narrowing
// document rows (aliased by tableAlias) within one knowledge base according to
// both B6-c/B6-d folder scopes and D4 per-document source ACLs.
func (s AuthorizationScope) SingleKBDocumentAccessSQL(tableAlias, kbID string) (string, []any, bool) {
	if s.BypassSourceACL {
		return "", nil, false
	}
	prefix := ""
	if tableAlias != "" {
		prefix = tableAlias + "."
	}
	sourceOnly := s.SourceACLOnlyKBs[kbID]
	sourceRestricted := s.SourceACLRestrictedKBs[kbID]
	folderAccess, folderRestricted := s.FolderScopes[kbID]
	if sourceOnly {
		existsSQL, existsArgs := s.SourceACLMatchSQL(prefix + "id")
		args := append([]any{true}, existsArgs...)
		return "(" + prefix + "source_acl_enforced = ? AND " + existsSQL + ")", args, false
	}
	if folderRestricted && sourceRestricted {
		existsSQL, existsArgs := s.SourceACLMatchSQL(prefix + "id")
		if len(folderAccess.FolderIDs) == 0 {
			args := append([]any{true}, existsArgs...)
			return "(" + prefix + "source_acl_enforced = ? AND " + existsSQL + ")", args, false
		}
		args := []any{false, folderAccess.FolderIDs, true}
		args = append(args, existsArgs...)
		return "((" + prefix + "source_acl_enforced = ? AND " + prefix + "folder_id IN ?) OR (" + prefix + "source_acl_enforced = ? AND " + existsSQL + "))", args, false
	}
	if sourceRestricted {
		existsSQL, existsArgs := s.SourceACLMatchSQL(prefix + "id")
		args := append([]any{false}, existsArgs...)
		return "(" + prefix + "source_acl_enforced = ? OR " + existsSQL + ")", args, false
	}
	if folderRestricted {
		if len(folderAccess.FolderIDs) == 0 {
			return "", nil, true
		}
		return prefix + "folder_id IN ?", []any{folderAccess.FolderIDs}, false
	}
	return "", nil, false
}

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
