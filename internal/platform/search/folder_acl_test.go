package search

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestBM25SearcherShortCircuitsEmptyFolderGrant(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// Empty chunks/documents tables would fail if SQL executed, so returning nil proves short-circuit.
	hits, err := NewBM25Searcher(db).SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a"},
		Query:            "alpha",
		TopK:             5,
		Scope: authz.AuthorizationScope{
			TenantID: "t1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-a": {FolderIDs: nil},
			},
		},
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty folder grant must short-circuit with nil hits, got %+v, %v", hits, err)
	}
}

func TestChunkExpanderEnforcesFolderScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	ddl := []string{
		`CREATE TABLE documents (id TEXT PRIMARY KEY, knowledge_base_id TEXT, folder_id TEXT, latest_version_id TEXT, status TEXT NOT NULL DEFAULT 'EVIDENCE_READY', deleted_at TEXT)`,
		`CREATE TABLE document_versions (id TEXT PRIMARY KEY, document_id TEXT)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT, document_version_id TEXT, parent_id TEXT, ordinal INTEGER, content TEXT, content_hash TEXT, heading_path TEXT, page_number INTEGER, source_path TEXT, status TEXT, current_revision INTEGER NOT NULL DEFAULT 1)`,
		`INSERT INTO documents (id, knowledge_base_id, folder_id, latest_version_id, status, deleted_at) VALUES ('d-allowed', 'kb-a', 'fld-1', 'dv-allowed', '` + status.EvidenceReady + `', NULL), ('d-denied', 'kb-a', 'fld-2', 'dv-denied', '` + status.EvidenceReady + `', NULL)`,
		`INSERT INTO document_versions VALUES ('dv-allowed', 'd-allowed'), ('dv-denied', 'd-denied')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, status) VALUES
			('p-allowed', 't1', 'kb-a', 'dv-allowed', NULL, 0, 'allowed parent', 'hp1', 'H', 1, 'a.md', '` + status.Parent + `'),
			('c-allowed', 't1', 'kb-a', 'dv-allowed', 'p-allowed', 1, 'allowed child', 'hc1', 'H', 1, 'a.md', '` + status.EvidenceReady + `'),
			('p-denied', 't1', 'kb-a', 'dv-denied', NULL, 0, 'denied parent', 'hp2', 'H', 1, 'b.md', '` + status.Parent + `'),
			('c-denied', 't1', 'kb-a', 'dv-denied', 'p-denied', 1, 'denied child', 'hc2', 'H', 1, 'b.md', '` + status.EvidenceReady + `'),
			('c-denied-neigh', 't1', 'kb-a', 'dv-denied', 'p-denied', 2, 'denied neighbour', 'hc3', 'H', 1, 'b.md', '` + status.EvidenceReady + `')`,
	}
	for _, stmt := range ddl {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("exec %s: %v", stmt, err)
		}
	}
	expander := NewChunkExpander(db)
	selected := []ports.Candidate{
		{ChunkID: "c-allowed", DocumentID: "d-allowed", DocumentVersionID: "dv-allowed", KnowledgeBaseID: "kb-a", ParentID: "p-allowed", Ordinal: 1, Score: 0.9},
		{ChunkID: "c-denied", DocumentID: "d-denied", DocumentVersionID: "dv-denied", KnowledgeBaseID: "kb-a", ParentID: "p-denied", Ordinal: 1, Score: 0.8},
	}
	req := ports.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a"},
		Scope: authz.AuthorizationScope{
			TenantID: "t1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-a": {FolderIDs: []string{"fld-1"}},
			},
		},
	}
	out, err := expander.Expand(context.Background(), req, selected, ports.ExpansionOptions{PerSide: 1, MaxTotal: 10, ScoreFactor: 0.5})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	got := map[string]bool{}
	for _, candidate := range out {
		got[candidate.ChunkID] = true
	}
	if !got["p-allowed"] {
		t.Fatalf("expected allowed parent to expand, got %+v", out)
	}
	if got["p-denied"] || got["c-denied-neigh"] {
		t.Fatalf("disallowed folder parent/neighbour leaked into expansion: %+v", out)
	}

	// Empty folder access returns selected unchanged without querying DB.
	req.Scope.FolderScopes["kb-a"] = authz.FolderAccess{}
	unchanged, err := expander.Expand(context.Background(), req, selected, ports.ExpansionOptions{PerSide: 1, MaxTotal: 10, ScoreFactor: 0.5})
	if err != nil || len(unchanged) != len(selected) {
		t.Fatalf("denyAll expand = %+v, %v", unchanged, err)
	}
}
