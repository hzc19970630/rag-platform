package retrieval

import (
	"context"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

type spyEmbedder struct{}

func (spyEmbedder) Name() string   { return "test-embed" }
func (spyEmbedder) Dimension() int { return 2 }
func (spyEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return [][]float32{{0.1, 0.2}}, nil
}

type spyVectorSearcher struct {
	seen []RecallRequest
}

func (s *spyVectorSearcher) SearchVector(_ context.Context, req RecallRequest, _ []float32) ([]Hit, error) {
	s.seen = append(s.seen, req)
	return []Hit{{ChunkID: "c1", Score: 0.9}}, nil
}

func TestFolderSQLFilterAndRestrictionHelpers(t *testing.T) {
	// Unrestricted scope produces no clause and does not deny.
	clause, args, denyAll := FolderSQLFilter("d", []string{"kb-a"}, authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb-a"}})
	if clause != "" || len(args) != 0 || denyAll {
		t.Fatalf("unrestricted filter = (%q, %v, %v)", clause, args, denyAll)
	}
	if HasRestrictedFolders([]string{"kb-a"}, authz.AuthorizationScope{}) {
		t.Fatal("HasRestrictedFolders must be false for unrestricted scope")
	}

	// Restricted scope with empty folder list denies everything without extra full KBs.
	emptyScope := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-a": {FolderIDs: nil},
		},
	}
	clause, args, denyAll = FolderSQLFilter("d", []string{"kb-a"}, emptyScope)
	if !denyAll || clause != "" || len(args) != 0 {
		t.Fatalf("empty folder scope = (%q, %v, %v), want denyAll=true", clause, args, denyAll)
	}
	if !HasRestrictedFolders([]string{"kb-a"}, emptyScope) {
		t.Fatal("HasRestrictedFolders must be true when KB is folder-restricted")
	}

	// Restricted only (single KB with granted folder IDs).
	onlyRestricted := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-a": {FolderIDs: []string{"fld-1", "fld-2"}},
		},
	}
	clause, args, denyAll = FolderSQLFilter("d", []string{"kb-a"}, onlyRestricted)
	if denyAll || !strings.Contains(clause, "d.folder_id IN ?") || len(args) != 2 {
		t.Fatalf("restricted filter = (%q, %v, %v)", clause, args, denyAll)
	}

	// Mixed full KB + folder-restricted KB preserves full access to kb-full while scoping kb-a.
	clause, args, denyAll = FolderSQLFilter("d", []string{"kb-full", "kb-a"}, onlyRestricted)
	if denyAll || !strings.Contains(clause, "d.knowledge_base_id IN ?") || !strings.Contains(clause, "d.folder_id IN ?") || len(args) != 3 {
		t.Fatalf("mixed filter = (%q, %v, %v)", clause, args, denyAll)
	}
}

func TestVectorChannelBumpsOversampleForRestrictedFolders(t *testing.T) {
	searcher := &spyVectorSearcher{}
	ch := VectorChannel{Searcher: searcher, Embedder: spyEmbedder{}}
	scope := authz.AuthorizationScope{
		TenantID: "t1",
		FolderScopes: map[string]authz.FolderAccess{
			"kb-a": {FolderIDs: []string{"fld-1"}},
		},
	}
	_, err := ch.Recall(context.Background(), RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a"},
		Query:            "spec",
		Scope:            scope,
	}, Params{EmbeddingTopK: 10, VectorOversample: 1})
	if err != nil {
		t.Fatalf("vector recall: %v", err)
	}
	if len(searcher.seen) != 1 || searcher.seen[0].Oversample < 4 {
		t.Fatalf("expected oversample >= 4 when folder-restricted, got %+v", searcher.seen)
	}
}
