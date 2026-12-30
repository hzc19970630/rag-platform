package ports

import (
	"math"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

func TestSortCandidates(t *testing.T) {
	negLogit := -2.5
	posLogit := 0.75
	nanScore := math.NaN()

	candidates := []Candidate{
		{ChunkID: "c-unscored-high", Score: 0.99},
		{ChunkID: "c-nan", RerankScore: &nanScore, Score: 0.5},
		{ChunkID: "c-neg", RerankScore: &negLogit, Score: 0.1},
		{ChunkID: "c-pos-b", RerankScore: &posLogit, FusionKey: "b"},
		{ChunkID: "c-pos-a", RerankScore: &posLogit, FusionKey: "a"},
		{ChunkID: "c-tie", Score: 0.5, FusionKey: "z"},
		{ChunkID: "c-tie", Score: 0.5, FusionKey: "a"},
	}
	SortCandidates(candidates)

	want := []string{"c-pos-a", "c-pos-b", "c-neg", "c-nan", "c-unscored-high", "c-tie", "c-tie"}
	for i, w := range want {
		if candidates[i].ChunkID != w {
			t.Fatalf("pos %d = %s, want %s (full=%v)", i, candidates[i].ChunkID, w, candidates)
		}
	}
	if candidates[5].FusionKey != "a" || candidates[6].FusionKey != "z" {
		t.Fatalf("tie fusion key order = [%s %s], want [a z]", candidates[5].FusionKey, candidates[6].FusionKey)
	}
}

func TestFolderSQLFilterAndHasRestrictedFolders(t *testing.T) {
	emptyScope := authz.AuthorizationScope{TenantID: "t1", SubjectID: "u1"}
	if clause, args, deny := FolderSQLFilter("d", nil, emptyScope); clause != "" || args != nil || deny {
		t.Fatalf("empty kbs = (%q, %v, %v), want empty", clause, args, deny)
	}
	if clause, args, deny := FolderSQLFilter("d", []string{"kb1"}, emptyScope); clause != "" || args != nil || deny {
		t.Fatalf("unrestricted = (%q, %v, %v), want empty", clause, args, deny)
	}
	if HasRestrictedFolders([]string{"kb1"}, emptyScope) {
		t.Fatal("unrestricted scope reported restricted")
	}

	denyScope := authz.AuthorizationScope{
		TenantID:     "t1",
		SubjectID:    "u1",
		FolderScopes: map[string]authz.FolderAccess{"kb1": {FolderIDs: nil}},
	}
	if _, _, deny := FolderSQLFilter("d", []string{"kb1"}, denyScope); !deny {
		t.Fatal("empty folder scope must denyAll")
	}
	if !HasRestrictedFolders([]string{"kb1"}, denyScope) {
		t.Fatal("folder-scoped kb must report restricted")
	}
	if HasRestrictedFolders([]string{"kb2"}, denyScope) {
		t.Fatal("unrelated kb must not report restricted")
	}

	mixedScope := authz.AuthorizationScope{
		TenantID:               "t1",
		SubjectID:              "u1",
		FolderScopes:           map[string]authz.FolderAccess{"kb-folder": {FolderIDs: []string{"f1", "f2"}}},
		SourceACLRestrictedKBs: map[string]bool{"kb-src": true},
	}
	clause, args, deny := FolderSQLFilter("d", []string{"kb-full", "kb-folder", "kb-src"}, mixedScope)
	if deny || clause == "" || len(args) == 0 {
		t.Fatalf("mixed scope = (%q, %v, %v), want predicate", clause, args, deny)
	}
	if !strings.Contains(clause, "d.knowledge_base_id IN ?") || !strings.Contains(clause, "d.folder_id IN ?") || !strings.Contains(clause, "document_source_acls") {
		t.Fatalf("unexpected mixed SQL clause: %s", clause)
	}
	if !HasRestrictedFolders([]string{"kb-src"}, mixedScope) {
		t.Fatal("source-acl kb must report restricted")
	}
}

func TestPortErrorTypes(t *testing.T) {
	if got := (PageRenderError{Code: "page_out_of_range", Message: "page 9 > 3"}).Error(); got != "page_out_of_range: page 9 > 3" {
		t.Fatalf("PageRenderError.Error() = %q", got)
	}
	if got := (PageRenderError{Code: "page_not_renderable", Message: "page_not_renderable"}).Error(); got != "page_not_renderable" {
		t.Fatalf("PageRenderError same code/msg = %q", got)
	}
	if got := (&TableSheetError{Status: 422, Message: "invalid sheet"}).Error(); got != "invalid sheet" {
		t.Fatalf("TableSheetError.Error() = %q", got)
	}
	if got := (SheetMeta{ParseStatus: ParseStatusMetadata}).StoredStorageMode(); got != StorageModeMetadata {
		t.Fatalf("StoredStorageMode(metadata) = %q", got)
	}
	if got := (SheetMeta{ParseStatus: ParseStatusTruncated}).StoredStorageMode(); got != StorageModeSampled {
		t.Fatalf("StoredStorageMode(truncated) = %q", got)
	}
	if got := (SheetMeta{ParseStatus: ParseStatusParsed}).StoredStorageMode(); got != StorageModeFull {
		t.Fatalf("StoredStorageMode(parsed) = %q", got)
	}
}
