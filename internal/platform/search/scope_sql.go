package search

import (
	"github.com/hzc19970630/rag-platform/internal/contracts/authzscope"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
)

// FolderSQLFilter returns a parameterized SQL predicate narrowing document rows
// (identified by tableAlias) to folders and D4 per-document source ACLs
// readable in scope. When scope places neither folder nor source-ACL
// restrictions on any target knowledge base, it returns empty strings and
// denyAll=false so callers incur zero overhead.
func FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string, scope authzscope.AuthorizationScope) (clause string, args []any, denyAll bool) {
	return ports.FolderSQLFilter(tableAlias, knowledgeBaseIDs, scope)
}
