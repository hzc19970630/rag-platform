package search

import (
	"context"
	"database/sql/driver"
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
		`CREATE TABLE documents (id TEXT PRIMARY KEY, status TEXT NOT NULL DEFAULT 'EVIDENCE_READY', latest_version_id TEXT, deleted_at TEXT)`,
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
		`INSERT INTO documents (id, status, latest_version_id, deleted_at) VALUES ('d1', 'EVIDENCE_READY', 'dv1', NULL), ('d2', 'EVIDENCE_READY', 'dv2', NULL), ('d_del', 'EVIDENCE_READY', 'dv_del', '2026-01-01')`,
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

func TestChunkExpanderSkipsNeighboursForFAQChunks(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE documents (id TEXT PRIMARY KEY, status TEXT NOT NULL DEFAULT 'EVIDENCE_READY', latest_version_id TEXT, deleted_at TEXT)`,
		`CREATE TABLE document_versions (id TEXT PRIMARY KEY, document_id TEXT)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT, document_version_id TEXT, parent_id TEXT, ordinal INTEGER, content TEXT, content_hash TEXT, heading_path TEXT, page_number INTEGER, source_path TEXT, status TEXT, current_revision INTEGER NOT NULL DEFAULT 1)`,
		`INSERT INTO documents (id, status, latest_version_id, deleted_at) VALUES ('d-faq', 'EVIDENCE_READY', 'dv-faq', NULL)`,
		`INSERT INTO document_versions VALUES ('dv-faq', 'd-faq')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, status) VALUES
			('p-faq-1', 't1', 'kb1', 'dv-faq', NULL, 0, '问题：Q1\n答案：A1', 'hp1', 'Q1', 0, 'faq:pair:1', '` + status.Parent + `'),
			('p-faq-2', 't1', 'kb1', 'dv-faq', NULL, 1, '问题：Q2\n答案：OLD-A2', 'hp2', 'Q2', 0, 'faq:pair:2', '` + status.Parent + `'),
			('p-faq-long', 't1', 'kb1', 'dv-faq', NULL, 2, '问题：Q4\n答案：Part1+Part2', 'hpl', 'Q4', 0, 'faq:pair:4', '` + status.Parent + `'),
			('p-prose', 't1', 'kb1', 'dv-faq', NULL, 3, '常规说明段落', 'hp3', '说明', 0, 'section:1', '` + status.Parent + `'),
			('c-faq-1', 't1', 'kb1', 'dv-faq', 'p-faq-1', 0, '问题：Q1\n答案：A1', 'hc1', 'Q1', 0, 'faq:pair:1', '` + status.EvidenceReady + `'),
			('c-faq-2', 't1', 'kb1', 'dv-faq', 'p-faq-2', 1, '问题：Q2\n答案：EDITED-A2', 'hc2', 'Q2', 0, 'faq:pair:2', '` + status.EvidenceReady + `'),
			('c-faq-3', 't1', 'kb1', 'dv-faq', 'p-faq-2', 2, '问题：Q3\n答案：A3', 'hc3', 'Q3', 0, 'faq:pair:3', '` + status.EvidenceReady + `'),
			('c-faq-4p1', 't1', 'kb1', 'dv-faq', 'p-faq-long', 3, '问题：Q4\n答案：Part1', 'hc4', 'Q4', 0, 'faq:pair:4#part1', '` + status.EvidenceReady + `'),
			('c-prose-1', 't1', 'kb1', 'dv-faq', 'p-prose', 4, '常规说明段落', 'hc5', '说明', 0, 'section:1', '` + status.EvidenceReady + `')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}

	expander := NewChunkExpander(db)
	// 1. Single-part FAQ chunk skips both parent (prevents stale pre-B24 parent) and neighbours.
	selected := []ports.Candidate{{
		ChunkID:           "c-faq-2",
		DocumentID:        "d-faq",
		DocumentVersionID: "dv-faq",
		KnowledgeBaseID:   "kb1",
		ParentID:          "p-faq-2",
		Ordinal:           1,
		Content:           "问题：Q2\n答案：EDITED-A2",
		SourcePath:        "faq:pair:2",
		Score:             0.9,
		Channels:          []string{ports.ChannelVector},
	}}
	out, err := expander.Expand(context.Background(), ports.RecallRequest{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}}, selected, ports.ExpansionOptions{
		PerSide:     1,
		MaxTotal:    4,
		ScoreFactor: 0.5,
	})
	if err != nil {
		t.Fatalf("expand failed: %v", err)
	}
	seen := map[string]bool{}
	for _, item := range out {
		seen[item.ChunkID] = true
	}
	if !seen["c-faq-2"] {
		t.Fatalf("expected selected FAQ chunk, got %+v", out)
	}
	if seen["p-faq-2"] || seen["c-faq-1"] || seen["c-faq-3"] {
		t.Fatalf("single-part FAQ must not pull stale parent or neighbour chunks, got %+v", out)
	}

	// 2. Multi-part split FAQ (#part1) keeps its parent for full answer context, still skips neighbours.
	splitOut, err := expander.Expand(context.Background(), ports.RecallRequest{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}}, []ports.Candidate{{
		ChunkID:           "c-faq-4p1",
		DocumentID:        "d-faq",
		DocumentVersionID: "dv-faq",
		KnowledgeBaseID:   "kb1",
		ParentID:          "p-faq-long",
		Ordinal:           3,
		Content:           "问题：Q4\n答案：Part1",
		SourcePath:        "faq:pair:4#part1",
		Score:             0.9,
		Channels:          []string{ports.ChannelVector},
	}}, ports.ExpansionOptions{PerSide: 1, MaxTotal: 4, ScoreFactor: 0.5})
	if err != nil {
		t.Fatalf("expand split FAQ failed: %v", err)
	}
	splitSeen := map[string]bool{}
	for _, item := range splitOut {
		splitSeen[item.ChunkID] = true
	}
	if !splitSeen["c-faq-4p1"] || !splitSeen["p-faq-long"] {
		t.Fatalf("split FAQ should retain its own parent, got %+v", splitOut)
	}
	if splitSeen["c-faq-3"] || splitSeen["c-prose-1"] {
		t.Fatalf("split FAQ must not pull neighbour chunks, got %+v", splitOut)
	}

	// 3. Non-FAQ chunk in a mixed document must not pull an adjacent faq: chunk as a neighbour.
	mixedOut, err := expander.Expand(context.Background(), ports.RecallRequest{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}}, []ports.Candidate{{
		ChunkID:           "c-prose-1",
		DocumentID:        "d-faq",
		DocumentVersionID: "dv-faq",
		KnowledgeBaseID:   "kb1",
		ParentID:          "p-prose",
		Ordinal:           4,
		Content:           "常规说明段落",
		SourcePath:        "section:1",
		Score:             0.8,
		Channels:          []string{ports.ChannelKeyword},
	}}, ports.ExpansionOptions{PerSide: 1, MaxTotal: 4, ScoreFactor: 0.5})
	if err != nil {
		t.Fatalf("expand mixed doc failed: %v", err)
	}
	for _, item := range mixedOut {
		if strings.HasPrefix(item.SourcePath, "faq:") {
			t.Fatalf("non-FAQ chunk must not pull adjacent FAQ pair as neighbour: %+v", item)
		}
	}
}

func TestChunkExpanderUsesBoundedInOrdinalsForSparseAnchors(t *testing.T) {
	// Sparse anchors at ordinals 2 and 500 with perSide=1 must compute ONLY
	// [1, 2, 3, 499, 500, 501] rather than scanning BETWEEN 1 AND 501.
	targets := neighbourOrdinals([]int{500, 2}, 1)
	want := []int{1, 2, 3, 499, 500, 501}
	if len(targets) != len(want) {
		t.Fatalf("neighbourOrdinals = %v, want %v", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("neighbourOrdinals[%d] = %d, want %d (%v)", i, targets[i], want[i], targets)
		}
	}
	if !strings.Contains(neighbourChunksQuery, "c.ordinal IN ?") || strings.Contains(neighbourChunksQuery, "BETWEEN") {
		t.Fatalf("neighbourChunksQuery must use bounded IN clause instead of BETWEEN:\n%s", neighbourChunksQuery)
	}
}

func TestChunkExpanderBatchesMultipleDocumentVersionsIntoSingleQueryAndTx(t *testing.T) {
	cols := []string{
		"chunk_id", "chunk_revision", "document_id", "document_version_id",
		"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
		"heading_path", "page_number", "source_path",
	}
	mockRows := [][]driver.Value{
		{"c-v1-1", int64(1), "d1", "dv1", "kb1", "p1", int64(1), "v1 before", "h1", "H", int64(1), "d1.md"},
		{"c-v2-3", int64(1), "d2", "dv2", "kb1", "p2", int64(3), "v2 after", "h2", "H", int64(1), "d2.md"},
		{"c-v3-5", int64(1), "d3", "dv3", "kb1", "p3", int64(5), "v3 before", "h3", "H", int64(1), "d3.md"},
	}
	db, spy := openMockPostgresDB(t, cols, mockRows)
	expander := NewChunkExpander(db)

	selected := []ports.Candidate{
		{ChunkID: "c-v1-2", DocumentID: "d1", DocumentVersionID: "dv1", KnowledgeBaseID: "kb1", Ordinal: 2, Score: 0.9},
		{ChunkID: "c-v2-2", DocumentID: "d2", DocumentVersionID: "dv2", KnowledgeBaseID: "kb1", Ordinal: 2, Score: 0.8},
		{ChunkID: "c-v3-6", DocumentID: "d3", DocumentVersionID: "dv3", KnowledgeBaseID: "kb1", Ordinal: 6, Score: 0.7},
	}
	out, err := expander.Expand(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"},
	}, selected, ports.ExpansionOptions{PerSide: 1, MaxTotal: 6, ScoreFactor: 0.5})
	if err != nil {
		t.Fatalf("Expand failed: %v", err)
	}
	if len(out) != 6 {
		t.Fatalf("expected 3 anchors + 3 neighbours, got %d (%+v)", len(out), out)
	}
	queries := spy.queries()
	if len(queries) != 1 {
		t.Fatalf("expected 1 batched SQL query across 3 DocumentVersionIDs, got %d", len(queries))
	}
	if strings.Count(queries[0].sql, "c.document_version_id =") != 3 {
		t.Fatalf("expected 3 batched version predicates in single query:\n%s", queries[0].sql)
	}
}

func TestChunkExpanderExcludesQuarantinedAndArchivedDocuments(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE documents (id TEXT PRIMARY KEY, status TEXT NOT NULL, latest_version_id TEXT, deleted_at TEXT)`,
		`CREATE TABLE document_versions (id TEXT PRIMARY KEY, document_id TEXT)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT, knowledge_base_id TEXT, document_version_id TEXT, parent_id TEXT, ordinal INTEGER, content TEXT, content_hash TEXT, heading_path TEXT, page_number INTEGER, source_path TEXT, status TEXT, current_revision INTEGER NOT NULL DEFAULT 1)`,
		`INSERT INTO documents VALUES
			('d-quar', 'QUARANTINED', 'dv-quar', NULL),
			('d-arch', 'ARCHIVED', 'dv-arch', NULL)`,
		`INSERT INTO document_versions VALUES ('dv-quar', 'd-quar'), ('dv-arch', 'd-arch')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, status) VALUES
			('p-quar', 't1', 'kb1', 'dv-quar', NULL, 0, 'quarantined parent', 'h1', 'H', 1, 'q.md', '` + status.Parent + `'),
			('c-quar-1', 't1', 'kb1', 'dv-quar', 'p-quar', 1, 'quarantined neighbour', 'h2', 'H', 1, 'q.md', '` + status.EvidenceReady + `'),
			('c-quar-2', 't1', 'kb1', 'dv-quar', 'p-quar', 2, 'quarantined anchor', 'h3', 'H', 1, 'q.md', '` + status.EvidenceReady + `'),
			('p-arch', 't1', 'kb1', 'dv-arch', NULL, 0, 'archived parent', 'h4', 'H', 1, 'a.md', '` + status.Parent + `'),
			('c-arch-1', 't1', 'kb1', 'dv-arch', 'p-arch', 1, 'archived neighbour', 'h5', 'H', 1, 'a.md', '` + status.EvidenceReady + `'),
			('c-arch-2', 't1', 'kb1', 'dv-arch', 'p-arch', 2, 'archived anchor', 'h6', 'H', 1, 'a.md', '` + status.EvidenceReady + `')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}

	expander := NewChunkExpander(db)
	selected := []ports.Candidate{
		{ChunkID: "c-quar-2", DocumentID: "d-quar", DocumentVersionID: "dv-quar", KnowledgeBaseID: "kb1", ParentID: "p-quar", Ordinal: 2, Score: 0.9},
		{ChunkID: "c-arch-2", DocumentID: "d-arch", DocumentVersionID: "dv-arch", KnowledgeBaseID: "kb1", ParentID: "p-arch", Ordinal: 2, Score: 0.8},
	}
	out, err := expander.Expand(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"},
	}, selected, ports.ExpansionOptions{PerSide: 1, MaxTotal: 10, ScoreFactor: 0.5})
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("quarantined/archived parents or neighbours leaked during Expand: got %d items (%+v)", len(out), out)
	}
}
