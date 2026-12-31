package vector

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The vector recall query must inline the dimension as a type modifier (the
// HNSW index is partial on embedding_dimension) and bind the scope with the
// expandable IN form. A bare ANY(?) binding fails at runtime.
func TestVectorRecallTemplateScopeAndDimensionBinding(t *testing.T) {
	if strings.Contains(vectorRecallTemplate, "ANY(?)") {
		t.Fatalf("vector recall must bind the knowledge-base scope with IN ?, not ANY(?)")
	}
	for _, fragment := range []string{
		"FROM chunk_embeddings e",
		"JOIN chunks c ON c.id = ann.chunk_id",
		"e.tenant_id = ?",
		"e.knowledge_base_id IN (?)",
		"e.model = ?",
		"e.dimension = %d",
		"c.status = ?",
		"d.latest_version_id = c.document_version_id",
	} {
		if !strings.Contains(vectorRecallTemplate, fragment) {
			t.Fatalf("vector recall query is missing %q", fragment)
		}
	}
	rendered := fmt.Sprintf(vectorRecallTemplate, 3, 3, 3, 3, 3)
	if strings.Contains(rendered, "%d") {
		t.Fatalf("the rendered query must not keep printf verbs: %s", rendered)
	}
	if !strings.Contains(rendered, "halfvec(3)") {
		t.Fatalf("the rendered query must cast to halfvec(3): %s", rendered)
	}
	if !strings.Contains(rendered, "LIMIT ?") {
		t.Fatalf("the rendered query must keep the bound LIMIT: %s", rendered)
	}
}

func TestVectorScanLimitAppliesOversampleAndCap(t *testing.T) {
	cases := []struct {
		topK, oversample, want int
	}{
		{20, 1, 20},
		{20, 4, 80},
		{0, 4, 0},
		{20, 0, 20},
		{500, 20, maxVectorLimit},
	}
	for _, testCase := range cases {
		if got := vectorScanLimit(testCase.topK, testCase.oversample); got != testCase.want {
			t.Fatalf("vectorScanLimit(%d, %d) = %d, want %d", testCase.topK, testCase.oversample, got, testCase.want)
		}
	}
}

func TestVectorEFSearchStatementRendersValidatedInt(t *testing.T) {
	if got := fmt.Sprintf(vectorEFSearchStatement, 200); got != "SET LOCAL hnsw.ef_search = 200" {
		t.Fatalf("unexpected ef_search statement: %q", got)
	}
}

// Raw SQL does not expand a slice placeholder unless it is written as "(?)".
// A bare "IN ?" is sent as "IN $n", which PostgreSQL rejects; the vector
// channel then fails silently and only keyword recall grounds the answer.
func TestVectorRecallRawExpandsKnowledgeBaseSlice(t *testing.T) {
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=x dbname=x sslmode=disable"}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatalf("open dry-run database: %v", err)
	}
	rendered := fmt.Sprintf(vectorRecallTemplate, 3, 3, 3, 3, 3)
	tx := db.Raw(rendered,
		"lit", "tenant-1", []string{"kb-1", "kb-2"}, "model-a",
		"lit", 200,
		"EVIDENCE_READY", "EVIDENCE_READY", 20)
	statement := tx.Statement.SQL.String()
	if strings.Contains(statement, "IN $") {
		t.Fatalf("knowledge-base scope was not expanded: %s", statement)
	}
	if !regexp.MustCompile(`IN \(\$\d+,\$\d+\)`).MatchString(statement) {
		t.Fatalf("knowledge-base scope must expand to two placeholders: %s", statement)
	}
	maxPlaceholder := 0
	for _, match := range regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(statement, -1) {
		value, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("parse placeholder %q: %v", match[0], err)
		}
		if value > maxPlaceholder {
			maxPlaceholder = value
		}
	}
	if maxPlaceholder != len(tx.Statement.Vars) {
		t.Fatalf("placeholder count %d does not match %d bound vars: %s", maxPlaceholder, len(tx.Statement.Vars), statement)
	}
}

func TestTagFilterUsesAllMatchSubquery(t *testing.T) {
	if !strings.Contains(vectorTagFilter, "document_tags") || !strings.Contains(vectorTagFilter, "count(*)") {
		t.Fatalf("tag filter must count matching document tags, got %q", vectorTagFilter)
	}
	if strings.Count(vectorTagFilter, "?") != 3 {
		t.Fatalf("tag filter expects tenant, tag list and count placeholders, got %q", vectorTagFilter)
	}
	if !strings.HasSuffix(vectorTagFilter, "\n") {
		t.Fatalf("tag filter must end with newline before ORDER BY so postgres does not see '?ORDER', got %q", vectorTagFilter)
	}
}

func TestVectorFilteredRecallTemplateHasNoCTEBarrier(t *testing.T) {
	if strings.Contains(vectorFilteredRecallTemplate, "WITH ann AS") {
		t.Fatalf("filtered vector recall must not introduce a CTE LIMIT barrier before ACL/tag filters")
	}
	for _, fragment := range []string{
		"SELECT * FROM (",
		"FROM chunk_embeddings e",
		"JOIN chunks c ON c.id = e.chunk_id AND c.tenant_id = e.tenant_id",
		"JOIN document_versions dv ON dv.id = c.document_version_id AND dv.tenant_id = e.tenant_id",
		"JOIN documents d ON d.id = dv.document_id AND d.tenant_id = e.tenant_id",
		"ORDER BY e.embedding::halfvec(%d) <=> ?::halfvec(%d) ASC",
		") AS sub\nORDER BY sub.score DESC",
	} {
		if !strings.Contains(vectorFilteredRecallTemplate, fragment) {
			t.Fatalf("filtered vector recall query is missing %q", fragment)
		}
	}
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 user=x dbname=x sslmode=disable"}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatalf("open dry-run database: %v", err)
	}
	rendered := fmt.Sprintf(vectorFilteredRecallTemplate, 3, 3, 3, 3, 3)
	rendered = strings.Replace(rendered, "ORDER BY e.embedding::halfvec", "\n  AND (d.folder_id IN (?))\nORDER BY e.embedding::halfvec", 1)
	rendered = strings.Replace(rendered, "ORDER BY e.embedding::halfvec", vectorTagFilter+"ORDER BY e.embedding::halfvec", 1)
	tx := db.Raw(rendered,
		"lit", "tenant-1", []string{"kb-1", "kb-2"}, "model-a",
		"EVIDENCE_READY", "EVIDENCE_READY",
		[]string{"folder-1", "folder-2"},
		"tenant-1", []string{"tag-1", "tag-2"}, 2,
		"lit", 20)
	statement := tx.Statement.SQL.String()
	if strings.Contains(statement, "IN $") {
		t.Fatalf("slice parameters were not expanded: %s", statement)
	}
	maxPlaceholder := 0
	for _, match := range regexp.MustCompile(`\$(\d+)`).FindAllStringSubmatch(statement, -1) {
		value, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("parse placeholder %q: %v", match[0], err)
		}
		if value > maxPlaceholder {
			maxPlaceholder = value
		}
	}
	if maxPlaceholder != len(tx.Statement.Vars) {
		t.Fatalf("placeholder count %d does not match %d bound vars: %s", maxPlaceholder, len(tx.Statement.Vars), statement)
	}
}

type fakeSQLStateErr struct {
	state string
	msg   string
}

func (e fakeSQLStateErr) Error() string    { return e.msg }
func (e fakeSQLStateErr) SQLState() string { return e.state }

func TestDedupeVectorStringsAndIterativeScanCompatDetection(t *testing.T) {
	got := dedupeVectorStrings([]string{" tag-a ", "", "tag-b", "tag-a", "   ", "tag-c"})
	want := []string{"tag-a", "tag-b", "tag-c"}
	if len(got) != len(want) {
		t.Fatalf("dedupeVectorStrings len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dedupeVectorStrings[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	if !isUnrecognizedConfigParam(fakeSQLStateErr{state: "42704", msg: `ERROR: unrecognized configuration parameter "hnsw.iterative_scan"`}) {
		t.Fatalf("expected SQLSTATE 42704 to be recognized as unsupported iterative_scan")
	}
	if !isUnrecognizedConfigParam(fmt.Errorf(`unrecognized configuration parameter "hnsw.iterative_scan"`)) {
		t.Fatalf("expected unrecognized configuration parameter message to match")
	}
	if isUnrecognizedConfigParam(fmt.Errorf(`near "SET": syntax error`)) {
		t.Fatalf("SQLite syntax error must NOT be treated as unrecognized configuration parameter")
	}
}

// --- Lightweight mock postgres sql/driver for P1-13 recall & GUC regression tests ---

type vectorMockState struct {
	mu           sync.Mutex
	execs        []string
	queries      []string
	execErr      func(sqlText string) error
	queryResults [][][]driver.Value
	queryIdx     int
}

func (s *vectorMockState) snapshot() (execs, queries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	execs = append([]string(nil), s.execs...)
	queries = append([]string(nil), s.queries...)
	return execs, queries
}

func openVectorMockPostgresDB(t *testing.T, state *vectorMockState) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(&vectorMockConnector{state: state})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open mock postgres db: %v", err)
	}
	return db
}

type vectorMockConnector struct{ state *vectorMockState }

func (c *vectorMockConnector) Connect(context.Context) (driver.Conn, error) {
	return &vectorMockConn{state: c.state}, nil
}
func (c *vectorMockConnector) Driver() driver.Driver { return vectorMockDriver{} }

type vectorMockDriver struct{}

func (vectorMockDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }

type vectorMockConn struct{ state *vectorMockState }

func (c *vectorMockConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *vectorMockConn) Close() error              { return nil }
func (c *vectorMockConn) Begin() (driver.Tx, error) { return vectorMockTx{}, nil }
func (c *vectorMockConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return vectorMockTx{}, nil
}
func (c *vectorMockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.execs = append(c.state.execs, strings.TrimSpace(query))
	fn := c.state.execErr
	c.state.mu.Unlock()
	if fn != nil {
		if err := fn(query); err != nil {
			return nil, err
		}
	}
	return driver.RowsAffected(1), nil
}

var vectorMockCols = []string{
	"chunk_id", "chunk_revision", "document_id", "document_version_id",
	"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
	"heading_path", "page_number", "source_path", "score", "ann_rows",
}

func (c *vectorMockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	var rows [][]driver.Value
	if c.state.queryIdx < len(c.state.queryResults) {
		rows = c.state.queryResults[c.state.queryIdx]
	}
	c.state.queryIdx++
	c.state.mu.Unlock()
	return &vectorMockRows{cols: vectorMockCols, rows: rows}, nil
}

type vectorMockTx struct{}

func (vectorMockTx) Commit() error   { return nil }
func (vectorMockTx) Rollback() error { return nil }

type vectorMockRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *vectorMockRows) Columns() []string { return r.cols }
func (r *vectorMockRows) Close() error      { return nil }
func (r *vectorMockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func vectorHitRow(chunkID string, score float64, annRows int64) []driver.Value {
	return []driver.Value{
		chunkID, int64(1), "doc-1", "dv-1", "kb-1", "p-1", int64(1),
		"chunk content", "hash-1", "H1", int64(1), "doc.md", score, annRows,
	}
}

func TestSearchVectorFallbackSentinelAndThresholdPruning(t *testing.T) {
	t.Run("empty KB executes single query without fallback", func(t *testing.T) {
		state := &vectorMockState{
			queryResults: [][][]driver.Value{
				nil, // 0 rows in ann -> sentinel not emitted -> annRows=0
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 5, Oversample: 4, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("expected 0 hits, got %+v", hits)
		}
		_, queries := state.snapshot()
		if len(queries) != 1 {
			t.Fatalf("empty KB must execute exactly 1 query (no fallback), got %d", len(queries))
		}
		if !strings.Contains(queries[0], "UNION ALL") || !strings.Contains(queries[0], "matched") {
			t.Fatalf("primary query missing sentinel CTE structure: %s", queries[0])
		}
	})

	t.Run("threshold-pruned scan executes single query without fallback", func(t *testing.T) {
		state := &vectorMockState{
			queryResults: [][][]driver.Value{
				{
					vectorHitRow("c-1", 0.90, 20),
					vectorHitRow("c-2", 0.40, 20), // pruned by threshold 0.60
				},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 5, Oversample: 4, Threshold: 0.60, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector: %v", err)
		}
		if len(hits) != 1 || hits[0].ChunkID != "c-1" {
			t.Fatalf("expected 1 hit above threshold, got %+v", hits)
		}
		_, queries := state.snapshot()
		if len(queries) != 1 {
			t.Fatalf("threshold-pruned scan must execute exactly 1 query, got %d", len(queries))
		}
	})

	t.Run("saturated stale CTE sentinel row triggers fallback", func(t *testing.T) {
		state := &vectorMockState{
			queryResults: [][][]driver.Value{
				// Primary CTE saturated limit=20 with stale/deleted chunks -> sentinel row with chunk_id="" and ann_rows=20.
				{
					vectorHitRow("", 0.0, 20),
				},
				// Fallback joined iterative scan recovers active chunks.
				{
					vectorHitRow("c-fresh-1", 0.88, 0),
					vectorHitRow("c-fresh-2", 0.77, 0),
				},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 5, Oversample: 4, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector: %v", err)
		}
		if len(hits) != 2 || hits[0].ChunkID != "c-fresh-1" || hits[1].ChunkID != "c-fresh-2" {
			t.Fatalf("expected fallback hits, got %+v", hits)
		}
		_, queries := state.snapshot()
		if len(queries) != 2 {
			t.Fatalf("saturated stale CTE must trigger fallback (2 queries), got %d", len(queries))
		}
		if strings.Contains(queries[1], "WITH ann AS") {
			t.Fatalf("fallback query must use filtered joined scan without CTE barrier: %s", queries[1])
		}
	})
}

func TestSearchVectorPgvector07FallbackBumpsAndClampsEFSearch(t *testing.T) {
	t.Run("42704 bumps ef_search to scanLimit after iterative_scan check", func(t *testing.T) {
		state := &vectorMockState{
			execErr: func(sqlText string) error {
				if strings.Contains(sqlText, "hnsw.iterative_scan") {
					return fakeSQLStateErr{state: "42704", msg: `ERROR: unrecognized configuration parameter "hnsw.iterative_scan"`}
				}
				return nil
			},
			queryResults: [][][]driver.Value{
				{vectorHitRow("c-1", 0.91, 10)},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		// TopK=50, Oversample=4 -> scanLimit=200; EFSearch=0 -> bumped to 200 on 42704.
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 50, Oversample: 4, EFSearch: 0, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector on 42704: %v", err)
		}
		if len(hits) != 1 || hits[0].ChunkID != "c-1" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
		execs, _ := state.snapshot()
		iterIdx, efIdx := -1, -1
		for i, stmt := range execs {
			if strings.Contains(stmt, "SET LOCAL hnsw.iterative_scan") {
				iterIdx = i
			}
			if stmt == "SET LOCAL hnsw.ef_search = 200" {
				efIdx = i
			}
		}
		if iterIdx < 0 || efIdx < 0 || efIdx <= iterIdx {
			t.Fatalf("expected SET LOCAL hnsw.ef_search = 200 after iterative_scan 42704 rollback, execs=%v", execs)
		}
	})

	t.Run("clamps dynamic and explicit ef_search at pgvector hard cap 1000", func(t *testing.T) {
		state := &vectorMockState{
			execErr: func(sqlText string) error {
				if strings.Contains(sqlText, "hnsw.iterative_scan") {
					return fakeSQLStateErr{state: "42704", msg: `ERROR: unrecognized configuration parameter "hnsw.iterative_scan"`}
				}
				return nil
			},
			queryResults: [][][]driver.Value{
				{vectorHitRow("c-1", 0.91, 10)},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		// TopK=500, Oversample=4 -> scanLimit=2000 (>1000), EFSearch=1500 (>1000) -> must clamp to 1000!
		if _, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 500, Oversample: 4, EFSearch: 1500, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3}); err != nil {
			t.Fatalf("SearchVector clamp test: %v", err)
		}
		execs, _ := state.snapshot()
		foundClamped := false
		for _, stmt := range execs {
			if strings.HasPrefix(stmt, "SET LOCAL hnsw.ef_search = ") {
				if stmt != "SET LOCAL hnsw.ef_search = 1000" {
					t.Fatalf("hnsw.ef_search must clamp at 1000, got %q", stmt)
				}
				foundClamped = true
			}
		}
		if !foundClamped {
			t.Fatalf("expected SET LOCAL hnsw.ef_search = 1000, execs=%v", execs)
		}
	})

	t.Run("caches iterativeScanUnsupported after 42704 to avoid repeat savepoint RTTs", func(t *testing.T) {
		state := &vectorMockState{
			execErr: func(sqlText string) error {
				if strings.Contains(sqlText, "hnsw.iterative_scan") {
					return fakeSQLStateErr{state: "42704", msg: `ERROR: unrecognized configuration parameter "hnsw.iterative_scan"`}
				}
				return nil
			},
			queryResults: [][][]driver.Value{
				{vectorHitRow("c-1", 0.91, 10)},
				{vectorHitRow("c-2", 0.89, 10)},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		req := ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 50, Oversample: 4, EFSearch: 0, IterativeScan: true,
		}
		if _, err := searcher.SearchVector(context.Background(), req, []float32{0.1, 0.2, 0.3}); err != nil {
			t.Fatalf("first SearchVector: %v", err)
		}
		execsAfterFirst, _ := state.snapshot()
		if _, err := searcher.SearchVector(context.Background(), req, []float32{0.1, 0.2, 0.3}); err != nil {
			t.Fatalf("second SearchVector: %v", err)
		}
		execsAfterSecond, _ := state.snapshot()
		secondExecs := execsAfterSecond[len(execsAfterFirst):]
		foundEFBoost := false
		for _, stmt := range secondExecs {
			if strings.Contains(stmt, "SAVEPOINT") || strings.Contains(stmt, "hnsw.iterative_scan") {
				t.Fatalf("second query must skip savepoint/iterative_scan after 42704 cache, got %v", secondExecs)
			}
			if stmt == "SET LOCAL hnsw.ef_search = 200" {
				foundEFBoost = true
			}
		}
		if !foundEFBoost {
			t.Fatalf("second query must still boost hnsw.ef_search to 200, got %v", secondExecs)
		}
	})
}

type spyVectorMetrics struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (m *spyVectorMetrics) Inc(name string, _ map[string]string) {
	m.mu.Lock()
	if m.counts == nil {
		m.counts = make(map[string]int64)
	}
	m.counts[name]++
	m.mu.Unlock()
}

func (m *spyVectorMetrics) Observe(string, time.Duration, map[string]string) {}

func (m *spyVectorMetrics) count(name string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[name]
}

func TestSearchVectorDimensionCapSkipsFutileSecondScanAndSuppressesThresholdUnderfillMetric(t *testing.T) {
	t.Run("rejects dimension exceeding pgvector halfvec 4000 limit", func(t *testing.T) {
		state := &vectorMockState{}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		oversized := make([]float32, maxHalfvecDimension+1)
		if _, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1", TopK: 5,
		}, oversized); err == nil || !strings.Contains(err.Error(), "exceeds halfvec limit") {
			t.Fatalf("expected halfvec dimension limit error, got %v", err)
		}
	})

	t.Run("skips futile 2nd HNSW fallback scan when iterativeScanUnsupported is true", func(t *testing.T) {
		state := &vectorMockState{
			execErr: func(sqlText string) error {
				if strings.Contains(sqlText, "hnsw.iterative_scan") {
					return fakeSQLStateErr{state: "42704", msg: `ERROR: unrecognized configuration parameter "hnsw.iterative_scan"`}
				}
				return nil
			},
			queryResults: [][][]driver.Value{
				// Primary CTE saturates limit=20 with stale chunks (sentinel row ann_rows=20),
				// but iterative_scan returned 42704 -> must NOT waste a 2nd scan!
				{vectorHitRow("", 0.0, 20)},
			},
		}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), nil)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 5, Oversample: 4, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("expected 0 hits, got %+v", hits)
		}
		_, queries := state.snapshot()
		if len(queries) != 1 {
			t.Fatalf("expected 1 query when iterativeScanUnsupported=true (skip futile 2nd scan), got %d", len(queries))
		}
	})

	t.Run("does not increment vector_recall_underfill_total when full pool was threshold-pruned", func(t *testing.T) {
		// TopK=3, DB returns 3 active rows (full candidate pool), 2 pruned by Threshold=0.70 -> 1 hit.
		state := &vectorMockState{
			queryResults: [][][]driver.Value{
				{
					vectorHitRow("c-1", 0.90, 12),
					vectorHitRow("c-2", 0.50, 12),
					vectorHitRow("c-3", 0.30, 12),
				},
			},
		}
		metricsSpy := &spyVectorMetrics{}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), metricsSpy)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 3, Oversample: 4, Threshold: 0.70, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector: %v", err)
		}
		if len(hits) != 1 {
			t.Fatalf("expected 1 hit above threshold, got %d", len(hits))
		}
		if got := metricsSpy.count("vector_recall_underfill_total"); got != 0 {
			t.Fatalf("threshold-pruned full candidate pool must not increment underfill metric, got %d", got)
		}

		// Genuine underfill (only 1 raw row returned for TopK=3) MUST still increment underfill metric.
		state2 := &vectorMockState{
			queryResults: [][][]driver.Value{
				{vectorHitRow("c-1", 0.90, 1)},
			},
		}
		searcher2 := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state2), metricsSpy)
		if _, err := searcher2.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 3, Oversample: 4, Threshold: 0.70, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3}); err != nil {
			t.Fatalf("SearchVector genuine underfill: %v", err)
		}
		if got := metricsSpy.count("vector_recall_underfill_total"); got != 1 {
			t.Fatalf("genuine underfill must increment underfill metric to 1, got %d", got)
		}
	})

	t.Run("equal-hit fallback with threshold-pruned full pool does not falsely increment underfill metric", func(t *testing.T) {
		// TopK=3, Oversample=4 (limit=12), Threshold=0.70.
		// Primary CTE saturates ann_rows=12 with stale rows + 1 active row above threshold (rawRows=1, thresholdPruned=false).
		// Fallback joined scan finds 3 active rows (1 above threshold, 2 pruned below 0.70 -> len(fallbackHits)==len(hits)==1,
		// fallbackRawRows=3 >= TopK, fallbackThresholdPruned=true). Underfill metric MUST stay 0!
		state := &vectorMockState{
			queryResults: [][][]driver.Value{
				{
					vectorHitRow("c-1", 0.90, 12),
				},
				{
					vectorHitRow("c-1", 0.90, 0),
					vectorHitRow("c-2", 0.50, 0),
					vectorHitRow("c-3", 0.30, 0),
				},
			},
		}
		metricsSpy := &spyVectorMetrics{}
		searcher := NewSearcherWithMetrics(openVectorMockPostgresDB(t, state), metricsSpy)
		hits, err := searcher.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 3, Oversample: 4, Threshold: 0.70, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector equal-hit fallback: %v", err)
		}
		if len(hits) != 1 || hits[0].ChunkID != "c-1" {
			t.Fatalf("expected 1 hit c-1, got %+v", hits)
		}
		_, queries := state.snapshot()
		if len(queries) != 2 {
			t.Fatalf("expected primary + fallback (2 queries), got %d", len(queries))
		}
		if got := metricsSpy.count("vector_recall_underfill_total"); got != 0 {
			t.Fatalf("equal-hit fallback with threshold-pruned full pool must not increment underfill metric, got %d", got)
		}

		// Also verify 0-hit equal fallback (primary sentinel ann_rows=12, fallback finds 3 rows all below threshold).
		stateZero := &vectorMockState{
			queryResults: [][][]driver.Value{
				{vectorHitRow("", 0.0, 12)},
				{
					vectorHitRow("c-a", 0.50, 0),
					vectorHitRow("c-b", 0.40, 0),
					vectorHitRow("c-c", 0.30, 0),
				},
			},
		}
		searcherZero := NewSearcherWithMetrics(openVectorMockPostgresDB(t, stateZero), metricsSpy)
		zeroHits, err := searcherZero.SearchVector(context.Background(), ports.RecallRequest{
			TenantID: "t1", KnowledgeBaseIDs: []string{"kb-1"}, EmbeddingModel: "m1",
			TopK: 3, Oversample: 4, Threshold: 0.70, IterativeScan: true,
		}, []float32{0.1, 0.2, 0.3})
		if err != nil {
			t.Fatalf("SearchVector 0-hit equal fallback: %v", err)
		}
		if len(zeroHits) != 0 {
			t.Fatalf("expected 0 hits below threshold, got %+v", zeroHits)
		}
		if got := metricsSpy.count("vector_recall_underfill_total"); got != 0 {
			t.Fatalf("0-hit equal fallback with threshold-pruned full pool must not increment underfill metric, got %d", got)
		}
	})
}
