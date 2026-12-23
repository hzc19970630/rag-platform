package search

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestNeighbourWindowSpansPerSideAroundOutermostAnchors(t *testing.T) {
	// Two anchors in the same version: the span covers perSide chunks on each
	// side of the outermost ones, and asks the database for it in one query.
	low, high := neighbourWindow([]int{5, 3}, 1)
	if low != 2 || high != 6 {
		t.Fatalf("expected the window 2..6, got %d..%d", low, high)
	}
	if low, high := neighbourWindow([]int{7}, 0); low != 7 || high != 7 {
		t.Fatalf("perSide=0 must load only the anchor ordinals, got %d..%d", low, high)
	}
}

func TestWithinWindowUsesPerSideDistance(t *testing.T) {
	selected := []int{5, 9}
	if !withinWindow(6, selected, 1) {
		t.Fatalf("one step from an anchor must be inside a per-side window of 1")
	}
	if !withinWindow(8, selected, 1) {
		t.Fatalf("one step below the second anchor must be inside the window")
	}
	if withinWindow(7, selected, 1) {
		t.Fatalf("a chunk one step from both anchors must still be outside a window of 1")
	}
	if withinWindow(6, selected, 0) {
		t.Fatalf("a per-side window of 0 must only accept the anchors themselves")
	}
}

func TestChunkExpanderSQLiteIntegration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	ddl := []string{
		`CREATE TABLE documents (id TEXT PRIMARY KEY, latest_version_id TEXT, deleted_at TEXT)`,
		`CREATE TABLE document_versions (id TEXT PRIMARY KEY, document_id TEXT)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT, document_version_id TEXT, parent_id TEXT, ordinal INTEGER, content TEXT, content_hash TEXT, heading_path TEXT, page_number INTEGER, source_path TEXT, status TEXT, current_revision INTEGER NOT NULL DEFAULT 1)`,
	}
	for _, stmt := range ddl {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}

	expander := NewChunkExpander(db)

	// Empty selection returns cleanly without touching the database.
	if out, err := expander.Expand(context.Background(), ports.RecallRequest{TenantID: "t1"}, nil, ports.ExpansionOptions{}); err != nil || len(out) != 0 {
		t.Fatalf("empty expand = %+v, %v", out, err)
	}

	// Missing parent/neighbour rows test error branch when table dropped, after checking populated graph first.
	seeds := []string{
		`INSERT INTO documents VALUES ('d1', 'dv1', NULL), ('d2', 'dv2', NULL), ('d_del', 'dv_del', '2026-01-01')`,
		`INSERT INTO document_versions VALUES ('dv1', 'd1'), ('dv1_old', 'd1'), ('dv2', 'd2'), ('dv_del', 'd_del')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, status) VALUES
			('p1', 't1', 'kb1', 'dv1', NULL, 0, 'parent section', 'h-p1', 'H1', 1, 'doc.md', '` + status.Parent + `'),
			('c1', 't1', 'kb1', 'dv1', 'p1', 1, 'before anchor', 'h-c1', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `'),
			('c2', 't1', 'kb1', 'dv1', 'p1', 2, 'anchor chunk', 'h-c2', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `'),
			('c3', 't1', 'kb1', 'dv1', 'p1', 3, 'after anchor', 'h-c3', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `'),
			('c4', 't1', 'kb1', 'dv1', 'p1', 4, 'out of window', 'h-c4', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `'),
			('c_old', 't1', 'kb1', 'dv1_old', 'p1', 1, 'stale version', 'h-old', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `'),
			('c_other', 't2', 'kb1', 'dv2', 'p1', 1, 'other tenant', 'h-t2', 'H1', 1, 'doc.md', '` + status.EvidenceReady + `')`,
	}
	for _, stmt := range seeds {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("seed row: %v", err)
		}
	}

	selected := []ports.Candidate{{
		ChunkID:           "c2",
		DocumentID:        "d1",
		DocumentVersionID: "dv1",
		KnowledgeBaseID:   "kb1",
		ParentID:          "p1",
		Ordinal:           2,
		Content:           "anchor chunk",
		Score:             0.8,
		Channels:          []string{ports.ChannelVector},
	}}
	req := ports.RecallRequest{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}}
	out, err := expander.Expand(context.Background(), req, selected, ports.ExpansionOptions{
		PerSide:     1,
		MaxTotal:    2,
		ScoreFactor: 0.5,
	})
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	// Expect anchor c2 + parent p1 + two neighbours c1, c3 (never c4, c_old, c_other).
	seen := map[string]ports.Candidate{}
	for _, item := range out {
		seen[item.ChunkID] = item
	}
	for _, want := range []string{"c2", "p1", "c1", "c3"} {
		if _, ok := seen[want]; !ok {
			t.Fatalf("expected expanded chunk %s in %+v", want, out)
		}
	}
	for _, forbidden := range []string{"c4", "c_old", "c_other"} {
		if _, ok := seen[forbidden]; ok {
			t.Fatalf("unexpected chunk %s in expanded output", forbidden)
		}
	}
	if seen["p1"].Score != 0.4 || !strings.Contains(strings.Join(seen["p1"].Channels, ","), ports.ChannelParent) {
		t.Fatalf("unexpected parent candidate metadata: %+v", seen["p1"])
	}

	// Dropping chunks exercises the DB error path cleanly.
	if err := db.Exec(`DROP TABLE chunks`).Error; err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := expander.Expand(context.Background(), req, selected, ports.ExpansionOptions{PerSide: 1, MaxTotal: 2}); err == nil {
		t.Fatal("expected error querying dropped chunks table")
	}
}
