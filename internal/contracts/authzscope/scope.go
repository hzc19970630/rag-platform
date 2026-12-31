// Package authzscope defines the database-free authorization scope value types
// shared across port definitions, domain services, and search/vector adapters.
package authzscope

import "strings"

// FolderAccess describes the folder subtree visible to a non-member of a
// knowledge base.
type FolderAccess struct {
	FolderIDs   []string `json:"folderIds"`
	FolderPaths []string `json:"folderPaths,omitempty"`
}

// FolderGrant is an alias for FolderAccess kept for caller clarity.
type FolderGrant = FolderAccess

// AuthorizationScope is the resolved tenant, knowledge-base, folder, and
// source-ACL visibility envelope attached to recall and authorization queries.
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

// HasRestrictedFolders reports whether any requested knowledge base is subject
// to folder-level or D4 per-document source-ACL narrowing in this scope.
func (s AuthorizationScope) HasRestrictedFolders(knowledgeBaseIDs []string) bool {
	if s.HasSourceACLRestriction(knowledgeBaseIDs) {
		return true
	}
	if len(s.FolderScopes) == 0 {
		return false
	}
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := s.FolderScopes[kbID]; restricted {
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

// FolderSQLFilter returns a parameterized SQL predicate narrowing document rows
// (identified by tableAlias) to folders and D4 per-document source ACLs
// readable in this scope. When the scope places neither folder nor source-ACL
// restrictions on any target knowledge base, it returns empty strings and
// denyAll=false so callers incur zero overhead.
func (s AuthorizationScope) FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string) (clause string, args []any, denyAll bool) {
	if len(knowledgeBaseIDs) == 0 {
		return "", nil, false
	}
	hasFolderRestricted := false
	hasSourceRestricted := false
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := s.FolderScopes[kbID]; restricted {
			hasFolderRestricted = true
		}
		if !s.BypassSourceACL && (s.SourceACLRestrictedKBs[kbID] || s.SourceACLOnlyKBs[kbID]) {
			hasSourceRestricted = true
		}
	}
	if !hasFolderRestricted && !hasSourceRestricted {
		return "", nil, false
	}
	var (
		fullKBs   []string
		predParts []string
	)
	for _, kbID := range knowledgeBaseIDs {
		kbSourceRestricted := !s.BypassSourceACL && (s.SourceACLRestrictedKBs[kbID] || s.SourceACLOnlyKBs[kbID])
		_, kbFolderRestricted := s.FolderScopes[kbID]
		if kbSourceRestricted {
			subClause, subArgs, subDeny := s.SingleKBDocumentAccessSQL(tableAlias, kbID)
			if subDeny {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+subClause+")")
			args = append(args, kbID)
			args = append(args, subArgs...)
			continue
		}
		if kbFolderRestricted {
			access := s.FolderScopes[kbID]
			if len(access.FolderIDs) == 0 {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+tableAlias+".folder_id IN ?)")
			args = append(args, kbID, access.FolderIDs)
			continue
		}
		fullKBs = append(fullKBs, kbID)
	}
	if len(fullKBs) > 0 {
		predParts = append([]string{tableAlias + ".knowledge_base_id IN ?"}, predParts...)
		args = append([]any{fullKBs}, args...)
	}
	if len(predParts) == 0 {
		return "", nil, true
	}
	return "(" + strings.Join(predParts, " OR ") + ")", args, false
}
