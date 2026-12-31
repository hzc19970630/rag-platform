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
