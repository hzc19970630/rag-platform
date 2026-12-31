package search

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/contracts/authzscope"
)

func TestFolderSQLFilter(t *testing.T) {
	emptyScope := authzscope.AuthorizationScope{TenantID: "t1", SubjectID: "u1"}
	if clause, args, deny := FolderSQLFilter("d", nil, emptyScope); clause != "" || args != nil || deny {
		t.Fatalf("empty kbs = (%q, %v, %v), want empty", clause, args, deny)
	}
	if clause, args, deny := FolderSQLFilter("d", []string{"kb1"}, emptyScope); clause != "" || args != nil || deny {
		t.Fatalf("unrestricted = (%q, %v, %v), want empty", clause, args, deny)
	}

	denyScope := authzscope.AuthorizationScope{
		TenantID:     "t1",
		SubjectID:    "u1",
		FolderScopes: map[string]authzscope.FolderAccess{"kb1": {FolderIDs: nil}},
	}
	if _, _, deny := FolderSQLFilter("d", []string{"kb1"}, denyScope); !deny {
		t.Fatal("empty folder scope must denyAll")
	}

	mixedScope := authzscope.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "u1",
		FolderScopes:           map[string]authzscope.FolderAccess{"kb-folder": {FolderIDs: []string{"f1", "f2"}}},
		SourceACLRestrictedKBs: map[string]bool{"kb-src": true},
	}
	clause, args, deny := FolderSQLFilter("d", []string{"kb-full", "kb-folder", "kb-src"}, mixedScope)
	if deny || clause == "" || len(args) == 0 {
		t.Fatalf("mixed scope = (%q, %v, %v), want predicate", clause, args, deny)
	}
	if !strings.Contains(clause, "d.knowledge_base_id IN ?") || !strings.Contains(clause, "d.folder_id IN ?") || !strings.Contains(clause, "document_source_acls") {
		t.Fatalf("unexpected mixed SQL clause: %s", clause)
	}
}
