package authzscope

import (
	"strings"
	"testing"
)

func TestAuthorizationScopePureHelpers(t *testing.T) {
	scope := AuthorizationScope{
		SubjectID:              "u1",
		TenantID:               "t1",
		FolderScopes:           map[string]FolderAccess{"kb-folder": {FolderIDs: []string{"f1"}}},
		EffectiveDepartmentIDs: []string{"dept-1"},
		EffectiveGroupIDs:      []string{"grp-1"},
		SourceACLRestrictedKBs: map[string]bool{"kb-src": true},
		SourceACLOnlyKBs:       map[string]bool{"kb-only": true},
	}

	if !scope.IsKBNarrowed("kb-folder") || !scope.IsKBNarrowed("kb-src") || !scope.IsKBNarrowed("kb-only") || scope.IsKBNarrowed("kb-open") {
		t.Fatalf("unexpected IsKBNarrowed results")
	}
	if !scope.HasRestrictedFolders([]string{"kb-folder"}) || !scope.HasRestrictedFolders([]string{"kb-src"}) || scope.HasRestrictedFolders([]string{"kb-open"}) {
		t.Fatalf("unexpected HasRestrictedFolders results")
	}
	sqlPred, args, deny := scope.SingleKBDocumentAccessSQL("d", "kb-src")
	if deny || !strings.Contains(sqlPred, "document_source_acls") || len(args) == 0 {
		t.Fatalf("unexpected SingleKBDocumentAccessSQL(kb-src) = (%q, %v, %t)", sqlPred, args, deny)
	}
	bypass := scope
	bypass.BypassSourceACL = true
	if bypass.HasSourceACLRestriction([]string{"kb-src"}) {
		t.Fatal("BypassSourceACL must disable source ACL restriction")
	}
}

func TestAuthorizationScopeFolderSQLFilter(t *testing.T) {
	emptyScope := AuthorizationScope{TenantID: "t1", SubjectID: "u1"}
	if clause, args, deny := emptyScope.FolderSQLFilter("d", nil); clause != "" || args != nil || deny {
		t.Fatalf("empty kbs = (%q, %v, %v), want empty", clause, args, deny)
	}
	if clause, args, deny := emptyScope.FolderSQLFilter("d", []string{"kb1"}); clause != "" || args != nil || deny {
		t.Fatalf("unrestricted = (%q, %v, %v), want empty", clause, args, deny)
	}

	denyScope := AuthorizationScope{
		TenantID:     "t1",
		SubjectID:    "u1",
		FolderScopes: map[string]FolderAccess{"kb1": {FolderIDs: nil}},
	}
	if clause, args, deny := denyScope.FolderSQLFilter("d", []string{"kb1"}); clause != "" || args != nil || !deny {
		t.Fatalf("empty folder scope = (%q, %v, %v), want denyAll", clause, args, deny)
	}

	mixedScope := AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "u1",
		EffectiveDepartmentIDs: []string{"dept-1"},
		EffectiveGroupIDs:      []string{"grp-1"},
		FolderScopes: map[string]FolderAccess{
			"kb-folder":     {FolderIDs: []string{"f1", "f2"}},
			"kb-folder-src": {FolderIDs: []string{"f3"}},
			"kb-denied":     {FolderIDs: nil},
		},
		SourceACLRestrictedKBs: map[string]bool{
			"kb-src":        true,
			"kb-folder-src": true,
		},
		SourceACLOnlyKBs: map[string]bool{
			"kb-only": true,
		},
	}
	clause, args, deny := mixedScope.FolderSQLFilter("d", []string{"kb-full", "kb-folder", "kb-src", "kb-folder-src", "kb-only", "kb-denied"})
	if deny || clause == "" || len(args) == 0 {
		t.Fatalf("mixed scope = (%q, %v, %v), want predicate", clause, args, deny)
	}
	if got := strings.Count(clause, "?"); got != len(args) {
		t.Fatalf("placeholder count = %d, args len = %d; clause=%s args=%v", got, len(args), clause, args)
	}
	if full, ok := args[0].([]string); !ok || len(full) != 1 || full[0] != "kb-full" {
		t.Fatalf("args[0] = %#v, want []string{\"kb-full\"}", args[0])
	}
	for _, arg := range args {
		if s, ok := arg.(string); ok && s == "kb-denied" {
			t.Fatalf("denied KB leaked into args: %v", args)
		}
	}
	for _, want := range []string{
		"d.knowledge_base_id IN ?",
		"d.folder_id IN ?",
		"d.source_acl_enforced = ?",
		"document_source_acls",
		"principal_type = 'department'",
		"principal_type = 'group'",
	} {
		if !strings.Contains(clause, want) {
			t.Fatalf("mixed SQL clause missing %q: %s", want, clause)
		}
	}

	bypassScope := mixedScope
	bypassScope.BypassSourceACL = true
	if clause, args, deny := bypassScope.FolderSQLFilter("d", []string{"kb-src", "kb-only"}); clause != "" || args != nil || deny {
		t.Fatalf("BypassSourceACL without folder scope = (%q, %v, %v), want empty", clause, args, deny)
	}
	if clause, args, deny := bypassScope.FolderSQLFilter("d", []string{"kb-folder"}); deny || !strings.Contains(clause, "d.folder_id IN ?") || len(args) != 2 {
		t.Fatalf("BypassSourceACL with folder scope = (%q, %v, %v)", clause, args, deny)
	}
}
