package conversation

import (
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

func TestIntersectAuthorizationScopeNarrowsFolderACL(t *testing.T) {
	// Case 1: both scopes restricted on same KB intersect folder IDs and paths.
	freshRestricted := authz.AuthorizationScope{
		SubjectID:        "u1",
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a", "kb-b"},
		Capabilities:     []string{"read", "write"},
		ACLVersion:       "t1:5",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-a": {FolderIDs: []string{"fld-1", "fld-2"}, FolderPaths: []string{"/Public/", "/Public/Sub/"}},
			"kb-b": {FolderIDs: []string{"fld-b1"}, FolderPaths: []string{"/TeamB/"}},
		},
		WritableFolderIDs: map[string][]string{
			"kb-a": {"fld-2", "fld-3"},
		},
	}
	storedRestricted := authz.AuthorizationScope{
		SubjectID:        "u1",
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a", "kb-b"},
		Capabilities:     []string{"read"},
		ACLVersion:       "t1:3",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-a": {FolderIDs: []string{"fld-2"}, FolderPaths: []string{"/Public/Sub/"}},
			"kb-b": {FolderIDs: []string{"fld-b2"}, FolderPaths: []string{"/Other/"}},
		},
		WritableFolderIDs: map[string][]string{
			"kb-a": {"fld-2"},
		},
	}
	narrowed := intersectAuthorizationScope(freshRestricted, storedRestricted)
	if len(narrowed.KnowledgeBaseIDs) != 1 || narrowed.KnowledgeBaseIDs[0] != "kb-a" {
		t.Fatalf("disjoint kb-b must be excluded from KnowledgeBaseIDs, got %+v", narrowed.KnowledgeBaseIDs)
	}
	if len(narrowed.FolderScopes["kb-a"].FolderIDs) != 1 || narrowed.FolderScopes["kb-a"].FolderIDs[0] != "fld-2" {
		t.Fatalf("kb-a folder intersection = %+v", narrowed.FolderScopes["kb-a"])
	}
	if _, exists := narrowed.FolderScopes["kb-b"]; exists {
		t.Fatalf("disjoint kb-b should be excluded from KnowledgeBaseIDs & FolderScopes, got %+v", narrowed.FolderScopes["kb-b"])
	}
	if len(narrowed.WritableFolderIDs["kb-a"]) != 1 || narrowed.WritableFolderIDs["kb-a"][0] != "fld-2" {
		t.Fatalf("writable folder intersection = %+v", narrowed.WritableFolderIDs)
	}

	// Case 2: fresh unrestricted + stored restricted narrows to stored folder scope.
	freshFull := authz.AuthorizationScope{
		SubjectID: "u1", TenantID: "t1", KnowledgeBaseIDs: []string{"kb-a"}, Capabilities: []string{"read"}, ACLVersion: "t1:6",
	}
	narrowedFromStored := intersectAuthorizationScope(freshFull, storedRestricted)
	if access, ok := narrowedFromStored.FolderScopes["kb-a"]; !ok || len(access.FolderIDs) != 1 || access.FolderIDs[0] != "fld-2" {
		t.Fatalf("stored restriction must survive full fresh scope: %+v", narrowedFromStored.FolderScopes)
	}

	// Case 3: fresh restricted + stored unrestricted narrows to fresh folder scope.
	narrowedFromFresh := intersectAuthorizationScope(freshRestricted, freshFull)
	if access, ok := narrowedFromFresh.FolderScopes["kb-a"]; !ok || len(access.FolderIDs) != 2 {
		t.Fatalf("fresh restriction must survive full stored scope: %+v", narrowedFromFresh.FolderScopes)
	}
}

func TestIntersectAuthorizationScopeSourceACL(t *testing.T) {
	fresh := authz.AuthorizationScope{
		SubjectID:              "u1",
		TenantID:               "t1",
		KnowledgeBaseIDs:       []string{"kb-a"},
		Capabilities:           []string{"read"},
		BypassSourceACL:        true,
		EffectiveDepartmentIDs: []string{"dept-a", "dept-b"},
		EffectiveGroupIDs:      []string{"grp-1", "grp-2"},
		SourceACLRestrictedKBs: map[string]bool{"kb-a": true},
	}
	stored := authz.AuthorizationScope{
		SubjectID:              "u1",
		TenantID:               "t1",
		KnowledgeBaseIDs:       []string{"kb-a"},
		Capabilities:           []string{"read"},
		BypassSourceACL:        false,
		EffectiveDepartmentIDs: []string{"dept-b"},
		EffectiveGroupIDs:      []string{"grp-2"},
		SourceACLOnlyKBs:       map[string]bool{"kb-a": true},
	}
	got := intersectAuthorizationScope(fresh, stored)
	if got.BypassSourceACL {
		t.Fatal("BypassSourceACL must require both scopes to allow bypass")
	}
	if len(got.EffectiveDepartmentIDs) != 1 || got.EffectiveDepartmentIDs[0] != "dept-b" {
		t.Fatalf("departments = %+v, want [dept-b]", got.EffectiveDepartmentIDs)
	}
	if len(got.EffectiveGroupIDs) != 1 || got.EffectiveGroupIDs[0] != "grp-2" {
		t.Fatalf("groups = %+v, want [grp-2]", got.EffectiveGroupIDs)
	}
	if !got.SourceACLRestrictedKBs["kb-a"] || !got.SourceACLOnlyKBs["kb-a"] {
		t.Fatalf("source ACL KB maps must be preserved: restricted=%+v only=%+v", got.SourceACLRestrictedKBs, got.SourceACLOnlyKBs)
	}
}

func TestIntersectAuthorizationScopeEmptyStoredDeptAndGroupNeverWidens(t *testing.T) {
	fresh := authz.AuthorizationScope{
		SubjectID:              "u1",
		TenantID:               "t1",
		KnowledgeBaseIDs:       []string{"kb-a"},
		Capabilities:           []string{"read"},
		EffectiveDepartmentIDs: []string{"dept-secret"},
		EffectiveGroupIDs:      []string{"grp-secret"},
	}
	for name, stored := range map[string]authz.AuthorizationScope{
		"nil slices": {
			SubjectID:        "u1",
			TenantID:         "t1",
			KnowledgeBaseIDs: []string{"kb-a"},
			Capabilities:     []string{"read"},
		},
		"explicit empty slices": {
			SubjectID:              "u1",
			TenantID:               "t1",
			KnowledgeBaseIDs:       []string{"kb-a"},
			Capabilities:           []string{"read"},
			EffectiveDepartmentIDs: []string{},
			EffectiveGroupIDs:      []string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := intersectAuthorizationScope(fresh, stored)
			if len(got.EffectiveDepartmentIDs) != 0 {
				t.Fatalf("empty stored departments must not widen to fresh: got %v", got.EffectiveDepartmentIDs)
			}
			if len(got.EffectiveGroupIDs) != 0 {
				t.Fatalf("empty stored groups must not widen to fresh: got %v", got.EffectiveGroupIDs)
			}
		})
	}
}
