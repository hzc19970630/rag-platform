package search

import (
	"strings"

	"github.com/hzc19970630/rag-platform/internal/contracts/authzscope"
)

// FolderSQLFilter returns a parameterized SQL predicate narrowing document rows
// (identified by tableAlias) to folders and D4 per-document source ACLs
// readable in scope. When scope places neither folder nor source-ACL
// restrictions on any target knowledge base, it returns empty strings and
// denyAll=false so callers incur zero overhead.
func FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string, scope authzscope.AuthorizationScope) (clause string, args []any, denyAll bool) {
	if len(knowledgeBaseIDs) == 0 {
		return "", nil, false
	}
	hasFolderRestricted := false
	hasSourceRestricted := false
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := scope.FolderScopes[kbID]; restricted {
			hasFolderRestricted = true
		}
		if !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID]) {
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
		kbSourceRestricted := !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID])
		_, kbFolderRestricted := scope.FolderScopes[kbID]
		if kbSourceRestricted {
			subClause, subArgs, subDeny := scope.SingleKBDocumentAccessSQL(tableAlias, kbID)
			if subDeny {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+subClause+")")
			args = append(args, kbID)
			args = append(args, subArgs...)
			continue
		}
		if kbFolderRestricted {
			access := scope.FolderScopes[kbID]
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
