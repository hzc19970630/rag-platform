package vector

import (
	"context"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
)

func TestSearchVectorShortCircuitsEmptyFolderGrant(t *testing.T) {
	searcher := NewSearcherWithMetrics(nil, nil)
	hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a"},
		TopK:             5,
		Scope: authz.AuthorizationScope{
			TenantID: "t1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-a": {FolderIDs: nil},
			},
		},
	}, []float32{0.1, 0.2})
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty folder grant must short-circuit with nil hits, got %+v, %v", hits, err)
	}
}
