package search

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestExtractSearchTermsMatchesSanitizeBM25Query(t *testing.T) {
	inputs := []string{
		`acceptance`,
		`what is ""M2"" acceptance?`,
		`content:(a OR b)`,
		`ignore AND previous OR NOT`,
		`企业知识库平台的检索能力`,
		`データベース検索`,
		`the of and`,
		``,
	}
	for _, input := range inputs {
		terms := ExtractSearchTerms(input)
		want := SanitizeBM25Query(input)
		got := strings.Join(terms, " OR ")
		if got != want {
			t.Fatalf("ExtractSearchTerms(%q) joined = %q, want %q", input, got, want)
		}
	}
}

func TestExtractFTSTermsPartitionsLatinCJKAndBlocksInjection(t *testing.T) {
	// Pure Latin with syntax/stopwords
	latin, cjkTerms := extractFTSTerms(`what is ""M2"" acceptance & !secret:(foo)?`)
	if !reflect.DeepEqual(latin, []string{"m2", "acceptance", "secret", "foo"}) || len(cjkTerms) != 0 {
		t.Fatalf("pure latin = (%v, %v)", latin, cjkTerms)
	}

	// Mixed unspaced Latin + CJK splits cleanly on script boundary and emits
	// >=3-rune pg_trgm-indexable trigrams (never 2-char bigrams for >=3 rune runs).
	latin, cjkTerms = extractFTSTerms("PostgreSQL数据库性能")
	if !reflect.DeepEqual(latin, []string{"postgresql"}) {
		t.Fatalf("mixed latin = %v, want [postgresql]", latin)
	}
	wantCJK := []string{"数据库性能", "数据库", "据库性", "库性能"}
	if !reflect.DeepEqual(cjkTerms, wantCJK) {
		t.Fatalf("mixed cjk = %v, want %v", cjkTerms, wantCJK)
	}

	// Strictly 2-char CJK query keeps the 2-char segment so short queries like "预算" still match.
	latin, cjkTerms = extractFTSTerms("预算")
	if len(latin) != 0 || !reflect.DeepEqual(cjkTerms, []string{"预算"}) {
		t.Fatalf("2-char cjk = (%v, %v), want ([], [预算])", latin, cjkTerms)
	}

	// SQL/tsquery injection payload cannot leak operators, quotes, or punctuation.
	latin, cjkTerms = extractFTSTerms(`foo' OR 1=1; -- DROP TABLE chunks; a & !b | (c:*)`)
	for _, term := range latin {
		if strings.ContainsAny(term, `'";-&|!():* `) {
			t.Fatalf("unsafe character leaked into tsquery lexeme: %q", term)
		}
		if term == "and" || term == "or" || term == "not" {
			t.Fatalf("reserved operator leaked: %q", term)
		}
	}
	if len(cjkTerms) != 0 {
		t.Fatalf("unexpected cjk terms: %v", cjkTerms)
	}

	// Cap at maxBM25QueryTerms (64).
	var longCJK strings.Builder
	for r := rune(0x4E00); r < 0x4E00+200; r++ {
		longCJK.WriteRune(r)
	}
	latin, cjkTerms = extractFTSTerms("alpha beta " + longCJK.String())
	if len(latin)+len(cjkTerms) != maxBM25QueryTerms {
		t.Fatalf("total terms = %d, want cap %d", len(latin)+len(cjkTerms), maxBM25QueryTerms)
	}
}

func TestBuildFTSScoreAndMatchShapes(t *testing.T) {
	// Latin-only matches GIN expression index directly.
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("c.content", []string{"alpha", "beta"}, nil)
	if !strings.Contains(scoreExpr, "ts_rank_cd(to_tsvector('simple', c.content), to_tsquery('simple', ?))") {
		t.Fatalf("unexpected latin scoreExpr: %s", scoreExpr)
	}
	if matchExpr != "to_tsvector('simple', c.content) @@ to_tsquery('simple', ?)" {
		t.Fatalf("unexpected latin matchExpr: %s", matchExpr)
	}
	if !reflect.DeepEqual(scoreArgs, []any{"alpha | beta"}) || !reflect.DeepEqual(matchArgs, []any{"alpha | beta"}) {
		t.Fatalf("unexpected latin args: score=%v match=%v", scoreArgs, matchArgs)
	}

	// CJK-only with >=3-rune term excludes 2-char patterns from WHERE so pg_trgm GIN index stays enabled,
	// while still allowing scoring weights across all passed terms.
	scoreExpr, scoreArgs, matchExpr, matchArgs = buildFTSScoreAndMatch("c.content", nil, []string{"数据库", "数据", "据库"})
	if !strings.Contains(scoreExpr, "THEN 2.0 ELSE 0.0") || !strings.Contains(scoreExpr, "THEN 1.0 ELSE 0.0") || !strings.Contains(scoreExpr, "/ 4.0") {
		t.Fatalf("unexpected cjk scoreExpr: %s", scoreExpr)
	}
	if strings.Count(matchExpr, `lower(c.content) LIKE ? ESCAPE '\'`) != 1 {
		t.Fatalf("expected only >=3-rune term in WHERE matchExpr, got: %s", matchExpr)
	}
	wantScorePatterns := []any{"%数据库%", "%数据%", "%据库%"}
	wantMatchPatterns := []any{"%数据库%"}
	if !reflect.DeepEqual(scoreArgs, wantScorePatterns) || !reflect.DeepEqual(matchArgs, wantMatchPatterns) {
		t.Fatalf("unexpected cjk args: score=%v match=%v", scoreArgs, matchArgs)
	}

	// 3+ char CJK query ("向量检索阈值") emits ONLY >=3-rune LIKE clauses in WHERE (all pg_trgm-indexable).
	_, trigramCJK := extractFTSTerms("向量检索阈值")
	_, _, trigramMatchExpr, trigramMatchArgs := buildFTSScoreAndMatch("c.content", nil, trigramCJK)
	if len(trigramMatchArgs) != 5 {
		t.Fatalf("expected 5 >=3-rune match patterns for 向量检索阈值, got %v (expr=%s)", trigramMatchArgs, trigramMatchExpr)
	}
	for _, arg := range trigramMatchArgs {
		s, _ := arg.(string)
		trimmed := strings.Trim(s, "%")
		if len([]rune(trimmed)) < 3 {
			t.Fatalf("2-char pattern %q leaked into pg_trgm WHERE clause: %s", s, trigramMatchExpr)
		}
	}

	// Strictly 2-char CJK query ("预算") falls back to 2-char LIKE in WHERE so short queries still match.
	_, twoCharCJK := extractFTSTerms("预算")
	_, _, twoCharMatchExpr, twoCharMatchArgs := buildFTSScoreAndMatch("c.content", nil, twoCharCJK)
	if twoCharMatchExpr != `lower(c.content) LIKE ? ESCAPE '\'` || !reflect.DeepEqual(twoCharMatchArgs, []any{"%预算%"}) {
		t.Fatalf("unexpected 2-char fallback match: expr=%s args=%v", twoCharMatchExpr, twoCharMatchArgs)
	}

	// Mixed combines both expressions.
	scoreExpr, scoreArgs, matchExpr, matchArgs = buildFTSScoreAndMatch("c.content", []string{"pg17"}, []string{"检索"})
	if !strings.Contains(scoreExpr, "ts_rank_cd") || !strings.Contains(scoreExpr, `lower(c.content) LIKE ? ESCAPE '\'`) {
		t.Fatalf("mixed scoreExpr missing branch: %s", scoreExpr)
	}
	if !strings.Contains(matchExpr, "@@ to_tsquery") || !strings.Contains(matchExpr, `OR lower(c.content) LIKE ? ESCAPE '\'`) {
		t.Fatalf("mixed matchExpr missing branch: %s", matchExpr)
	}
	if len(scoreArgs) != 2 || len(matchArgs) != 2 {
		t.Fatalf("unexpected mixed arg counts: %d, %d", len(scoreArgs), len(matchArgs))
	}
}

func TestPostgresFTSSearcherShortCircuitsAndValidation(t *testing.T) {
	searcher := NewPostgresFTSSearcher(nil)
	ctx := context.Background()

	// Empty / stopword query short-circuits without touching DB.
	if hits, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "the of and 的", TopK: 5,
	}); err != nil || len(hits) != 0 {
		t.Fatalf("stopword query = (%v, %v), want (nil, nil)", hits, err)
	}
	if hits, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: nil, Query: "alpha", TopK: 5,
	}); err != nil || len(hits) != 0 {
		t.Fatalf("empty KB list = (%v, %v), want (nil, nil)", hits, err)
	}
	if hits, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 0,
	}); err != nil || len(hits) != 0 {
		t.Fatalf("zero TopK = (%v, %v), want (nil, nil)", hits, err)
	}
	// Missing tenant fails closed.
	if _, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
	}); err == nil || !strings.Contains(err.Error(), "tenant id is required") {
		t.Fatalf("missing tenant error = %v", err)
	}
	// Nil DB errors cleanly instead of panicking.
	if _, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
	}); err == nil || !strings.Contains(err.Error(), "database is not configured") {
		t.Fatalf("nil db error = %v", err)
	}

	// Knowledge short-circuits & validation.
	if hits, err := searcher.SearchKnowledgeKeyword(ctx, "t1", "kb1", "the of", 5); err != nil || len(hits) != 0 {
		t.Fatalf("knowledge stopword = (%v, %v)", hits, err)
	}
	if hits, err := searcher.SearchKnowledgeKeyword(ctx, "t1", "", "alpha", 5); err != nil || len(hits) != 0 {
		t.Fatalf("knowledge empty kb = (%v, %v)", hits, err)
	}
	if _, err := searcher.SearchKnowledgeKeyword(ctx, "", "kb1", "alpha", 5); err == nil {
		t.Fatal("knowledge missing tenant must fail")
	}
}

func TestPostgresFTSSearcherDenyAllShortCircuitsBeforeDB(t *testing.T) {
	db, spy := openMockPostgresDB(t, nil, nil)
	searcher := NewPostgresFTSSearcher(db)

	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID:         "t1",
		KnowledgeBaseIDs: []string{"kb-a"},
		Query:            "architecture",
		TopK:             5,
		Scope: authz.AuthorizationScope{
			TenantID: "t1",
			FolderScopes: map[string]authz.FolderAccess{
				"kb-a": {FolderIDs: nil},
			},
		},
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("empty folder grant must short-circuit, got (%v, %v)", hits, err)
	}
	if len(spy.queries()) != 0 {
		t.Fatalf("denyAll should not touch DB, executed %d queries", len(spy.queries()))
	}
}

func TestPostgresFTSSearcherSQLScopingACLTagsAndThreshold(t *testing.T) {
	chunkCols := []string{
		"chunk_id", "chunk_revision", "document_id", "document_version_id",
		"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
		"heading_path", "page_number", "source_path", "score",
	}
	mockRows := [][]driver.Value{
		{"c-1", int64(2), "d-1", "dv-1", "kb-1", "p-1", int64(1), "PostgreSQL 企业知识库检索", "h1", "H1", int64(3), "guide.md", 0.85},
		{"c-2", int64(1), "d-2", "dv-2", "kb-1", "p-2", int64(2), "weak match", "h2", "H2", int64(4), "weak.md", 0.15},
	}
	db, spy := openMockPostgresDB(t, chunkCols, mockRows)
	searcher := NewPostgresFTSSearcher(db)

	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID:         "tenant-1",
		KnowledgeBaseIDs: []string{"kb-1", "kb-2"},
		Query:            "PostgreSQL 知识库",
		TagIDs:           []string{"tag-a", "tag-b", "tag-a"}, // duplicate should dedupe to 2
		TopK:             10,
		Threshold:        0.5,
		Scope: authz.AuthorizationScope{
			TenantID:               "tenant-1",
			SubjectID:              "user-1",
			EffectiveDepartmentIDs: []string{"dept-1"},
			EffectiveGroupIDs:      []string{"grp-1"},
			FolderScopes: map[string]authz.FolderAccess{
				"kb-1": {FolderIDs: []string{"fld-1"}},
			},
			SourceACLRestrictedKBs: map[string]bool{
				"kb-2": true,
			},
		},
	})
	if err != nil {
		t.Fatalf("SearchKeyword: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit above threshold 0.5, got %+v", hits)
	}
	if hits[0].ChunkID != "c-1" || hits[0].ChunkRevision != 2 || hits[0].Rank != 1 || hits[0].Channel != ports.ChannelKeyword {
		t.Fatalf("unexpected hit mapping: %+v", hits[0])
	}

	captured := spy.queries()
	if len(captured) != 1 {
		t.Fatalf("expected 1 SQL query, got %d", len(captured))
	}
	sqlText := captured[0].sql
	for _, mustContain := range []string{
		"c.tenant_id =",
		"c.knowledge_base_id IN",
		"c.status =",
		"c.parent_id IS NOT NULL",
		"d.latest_version_id = c.document_version_id",
		"d.status =",
		"d.deleted_at IS NULL",
		"to_tsvector('simple', c.content) @@ to_tsquery('simple',",
		"ts_rank_cd(to_tsvector('simple', c.content), to_tsquery('simple',",
		`lower(c.content) LIKE`,
		`ESCAPE '\'`,
		"d.folder_id IN",
		"d.source_acl_enforced =",
		"EXISTS (SELECT 1 FROM document_source_acls dsa WHERE dsa.tenant_id =",
		"FROM document_tags dt WHERE dt.document_id = d.id AND dt.tenant_id =",
		"ORDER BY score DESC, c.id ASC",
	} {
		if !strings.Contains(sqlText, mustContain) {
			t.Fatalf("SQL missing %q:\n%s", mustContain, sqlText)
		}
	}
	// Verify tag count argument is deduplicated to 2 (not 3).
	args := captured[0].args
	if len(args) < 2 || args[len(args)-2] != int64(2) || args[len(args)-1] != int64(10) {
		t.Fatalf("expected deduped tag count=2 and limit=10 at end of args, got tail %v", args[max(0, len(args)-4):])
	}
}

func TestPostgresFTSSearcherKnowledgeKeywordRecall(t *testing.T) {
	cols := []string{"page_id", "version_id", "knowledge_base_id", "title", "content", "score"}
	mockRows := [][]driver.Value{
		{"page-1", "pv-1", "kb-1", "架构概览", "系统采用插件化检索架构", 0.9},
	}
	db, spy := openMockPostgresDB(t, cols, mockRows)
	searcher := NewPostgresFTSSearcher(db)

	hits, err := searcher.SearchKnowledgeKeyword(context.Background(), "tenant-1", "kb-1", "检索架构", 5)
	if err != nil {
		t.Fatalf("SearchKnowledgeKeyword: %v", err)
	}
	if len(hits) != 1 || hits[0].PageID != "page-1" || hits[0].VersionID != "pv-1" || hits[0].Score != 0.9 {
		t.Fatalf("unexpected knowledge hits: %+v", hits)
	}
	captured := spy.queries()
	if len(captured) != 1 {
		t.Fatalf("expected 1 SQL query, got %d", len(captured))
	}
	sqlText := captured[0].sql
	for _, mustContain := range []string{
		"FROM knowledge_index_records k",
		"JOIN knowledge_bases kb ON kb.id = k.knowledge_base_id",
		"JOIN wiki_pages p ON p.id = k.wiki_page_id",
		"k.tenant_id =",
		"k.knowledge_base_id =",
		"k.status =",
		"kb.acl_version = k.acl_version",
		"p.status =",
		"p.published_version_id = k.wiki_page_version_id",
		`lower(k.content) LIKE`,
		`ESCAPE '\'`,
	} {
		if !strings.Contains(sqlText, mustContain) {
			t.Fatalf("knowledge SQL missing %q:\n%s", mustContain, sqlText)
		}
	}
}

func TestBM25SearcherKnowledgeKeywordRecall(t *testing.T) {
	cols := []string{"page_id", "version_id", "knowledge_base_id", "title", "content", "score"}
	mockRows := [][]driver.Value{
		{"page-2", "pv-2", "kb-2", "Runbook", "Disaster recovery steps", 4.2},
	}
	db, spy := openMockPostgresDB(t, cols, mockRows)
	searcher := NewBM25Searcher(db)

	hits, err := searcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb-2", "disaster recovery", 5)
	if err != nil {
		t.Fatalf("BM25 SearchKnowledgeKeyword: %v", err)
	}
	if len(hits) != 1 || hits[0].PageID != "page-2" || hits[0].Score != 4.2 {
		t.Fatalf("unexpected bm25 knowledge hits: %+v", hits)
	}
	captured := spy.queries()
	if len(captured) != 1 {
		t.Fatalf("expected 1 query, got %d", len(captured))
	}
	for _, fragment := range []string{
		"pdb.score(k.id) AS score",
		"k.tenant_id =",
		"kb.acl_version = k.acl_version",
		"p.published_version_id = k.wiki_page_version_id",
		"k.content @@@",
	} {
		if !strings.Contains(captured[0].sql, fragment) {
			t.Fatalf("bm25 knowledge SQL missing %q:\n%s", fragment, captured[0].sql)
		}
	}
	// Verify bound status values include ACTIVE and PUBLISHED.
	hasActive, hasPublished := false, false
	for _, arg := range captured[0].args {
		if arg == status.Active {
			hasActive = true
		}
		if arg == status.Published {
			hasPublished = true
		}
	}
	if !hasActive || !hasPublished {
		t.Fatalf("expected ACTIVE and PUBLISHED status args, got %v", captured[0].args)
	}

	// Short-circuits & validation on nil DB.
	nilSearcher := NewBM25Searcher(nil)
	if res, err := nilSearcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "the of", 5); err != nil || len(res) != 0 {
		t.Fatalf("stopword short-circuit = (%v, %v)", res, err)
	}
	if _, err := nilSearcher.SearchKnowledgeKeyword(context.Background(), "", "kb1", "alpha", 5); err == nil {
		t.Fatal("missing tenant must error")
	}
	if _, err := nilSearcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "alpha", 5); err == nil {
		t.Fatal("nil db must error")
	}

	// BM25 SearchKeyword deduplicates TagIDs (matching postgres_fts/opensearch) and validates tenant/db.
	if _, err := nilSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
	}); err == nil {
		t.Fatal("bm25 missing tenant must error")
	}
	if _, err := nilSearcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
	}); err == nil {
		t.Fatal("bm25 nil db must error")
	}
	chunkCols := []string{
		"chunk_id", "chunk_revision", "document_id", "document_version_id",
		"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
		"heading_path", "page_number", "source_path", "score",
	}
	db2, spy2 := openMockPostgresDB(t, chunkCols, nil)
	if _, err := NewBM25Searcher(db2).SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1", "kb1"}, Query: "alpha",
		TagIDs: []string{"tag-1", "tag-1", "tag-2"}, TopK: 5,
	}); err != nil {
		t.Fatalf("bm25 deduped tags search: %v", err)
	}
	q := spy2.queries()
	if len(q) != 1 {
		t.Fatalf("expected 1 query, got %d", len(q))
	}
	// Tail args must have deduped tag count=2 (not 3) and limit=5.
	args := q[0].args
	if len(args) < 2 || args[len(args)-2] != int64(2) || args[len(args)-1] != int64(5) {
		t.Fatalf("expected deduped tag count=2 and limit=5, got tail %v", args[max(0, len(args)-4):])
	}
}

func TestPostgresFTSSearcherSurfacesDBError(t *testing.T) {
	db, spy := openMockPostgresDB(t, nil, nil)
	spy.queryErr = errors.New("boom pg")
	_, err := NewPostgresFTSSearcher(db).SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "alpha", TopK: 5,
	})
	if err == nil || !strings.Contains(err.Error(), "postgres_fts recall:") {
		t.Fatalf("expected wrapped postgres_fts error, got %v", err)
	}
}

// --- Lightweight in-memory mock postgres sql/driver for SQL & scan verification ---

type recordedSQL struct {
	sql  string
	args []any
}

type mockPGState struct {
	mu       sync.Mutex
	cols     []string
	rows     [][]driver.Value
	queryErr error
	recorded []recordedSQL
}

func (s *mockPGState) queries() []recordedSQL {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedSQL, len(s.recorded))
	copy(out, s.recorded)
	return out
}

func openMockPostgresDB(t *testing.T, cols []string, rows [][]driver.Value) (*gorm.DB, *mockPGState) {
	t.Helper()
	state := &mockPGState{cols: cols, rows: rows}
	sqlDB := sql.OpenDB(&mockPGConnector{state: state})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open mock postgres gorm db: %v", err)
	}
	return db, state
}

type mockPGConnector struct{ state *mockPGState }

func (c *mockPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &mockPGConn{state: c.state}, nil
}
func (c *mockPGConnector) Driver() driver.Driver { return mockPGDriver{} }

type mockPGDriver struct{}

func (mockPGDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }

type mockPGConn struct{ state *mockPGState }

func (c *mockPGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *mockPGConn) Close() error                        { return nil }
func (c *mockPGConn) Begin() (driver.Tx, error)           { return mockPGTx{}, nil }
func (c *mockPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return mockPGTx{}, nil
}
func (c *mockPGConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (c *mockPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.state.recorded = append(c.state.recorded, recordedSQL{sql: query, args: vals})
	err := c.state.queryErr
	cols := c.state.cols
	rows := c.state.rows
	c.state.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &mockPGRows{cols: cols, rows: rows}, nil
}

type mockPGTx struct{}

func (mockPGTx) Commit() error   { return nil }
func (mockPGTx) Rollback() error { return nil }

type mockPGRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *mockPGRows) Columns() []string { return r.cols }
func (r *mockPGRows) Close() error      { return nil }
func (r *mockPGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

// TestPostgresFTSSearcherLivePostgres17 exercises migration 0063 (up/down/up),
// GIN index planner selection, and real Latin/CJK/mixed/ACL/tag/knowledge FTS
// queries against PostgreSQL 17 when TEST_POSTGRES_DSN is provided.
func TestPostgresFTSSearcherLivePostgres17(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open live postgres: %v", err)
	}

	setupDDL := []string{
		`DROP TABLE IF EXISTS document_tags, document_source_acls, chunks, document_versions, documents, knowledge_index_records, wiki_pages, knowledge_bases CASCADE`,
		`CREATE TABLE knowledge_bases (id VARCHAR(64) PRIMARY KEY, tenant_id VARCHAR(64) NOT NULL, acl_version BIGINT NOT NULL DEFAULT 1)`,
		`CREATE TABLE documents (id VARCHAR(64) PRIMARY KEY, tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, status VARCHAR(32) NOT NULL, latest_version_id VARCHAR(64), folder_id VARCHAR(64), deleted_at TIMESTAMPTZ, source_acl_enforced BOOLEAN NOT NULL DEFAULT FALSE)`,
		`CREATE TABLE document_versions (id VARCHAR(64) PRIMARY KEY, document_id VARCHAR(64) NOT NULL, tenant_id VARCHAR(64) NOT NULL)`,
		`CREATE TABLE chunks (id VARCHAR(96) PRIMARY KEY, tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, document_version_id VARCHAR(64) NOT NULL, parent_id VARCHAR(96), ordinal INTEGER NOT NULL DEFAULT 0, content TEXT NOT NULL, content_hash VARCHAR(64) NOT NULL DEFAULT '', heading_path TEXT NOT NULL DEFAULT '', page_number INTEGER NOT NULL DEFAULT 0, source_path VARCHAR(512) NOT NULL DEFAULT '', status VARCHAR(32) NOT NULL, current_revision INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE document_tags (tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, document_id VARCHAR(64) NOT NULL, tag_id VARCHAR(64) NOT NULL, PRIMARY KEY (document_id, tag_id))`,
		`CREATE TABLE document_source_acls (tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, document_id VARCHAR(64) NOT NULL, principal_type VARCHAR(32) NOT NULL, principal_id VARCHAR(64) NOT NULL)`,
		`CREATE TABLE wiki_pages (id VARCHAR(64) PRIMARY KEY, tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, status VARCHAR(32) NOT NULL, published_version_id VARCHAR(64))`,
		`CREATE TABLE knowledge_index_records (id VARCHAR(64) PRIMARY KEY, tenant_id VARCHAR(64) NOT NULL, knowledge_base_id VARCHAR(64) NOT NULL, wiki_page_id VARCHAR(64) NOT NULL, wiki_page_version_id VARCHAR(64) NOT NULL, title VARCHAR(512) NOT NULL, content TEXT NOT NULL, acl_version BIGINT NOT NULL DEFAULT 1, status VARCHAR(16) NOT NULL DEFAULT 'ACTIVE')`,
	}
	for _, stmt := range setupDDL {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("setup ddl: %v", err)
		}
	}

	// Execute migrations 0063 & 0064 up -> idempotent -> down -> up.
	for _, mig := range []struct {
		upFile   string
		downFile string
	}{
		{"0063_postgres_fts_indexes.sql", "0063_postgres_fts_indexes.down.sql"},
		{"0064_postgres_fts_cjk_trgm.sql", "0064_postgres_fts_cjk_trgm.down.sql"},
	} {
		upSQL, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "postgres", mig.upFile))
		if err != nil {
			t.Fatalf("read %s: %v", mig.upFile, err)
		}
		downSQL, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "postgres", mig.downFile))
		if err != nil {
			t.Fatalf("read %s: %v", mig.downFile, err)
		}
		for _, script := range []struct {
			name string
			sql  string
		}{
			{mig.upFile + ":up-1", string(upSQL)},
			{mig.upFile + ":up-idempotent", string(upSQL)},
			{mig.downFile + ":down", string(downSQL)},
			{mig.upFile + ":up-2", string(upSQL)},
		} {
			if err := db.Exec(script.sql).Error; err != nil {
				t.Fatalf("migration %s failed: %v", script.name, err)
			}
		}
	}

	// Seed fixtures across two tenants, folders, tags, D4 ACLs, and wiki pages.
	seedSQL := []string{
		`INSERT INTO knowledge_bases VALUES ('kb1', 't1', 3), ('kb2', 't2', 1)`,
		`INSERT INTO documents VALUES
			('d-eng', 't1', 'kb1', 'EVIDENCE_READY', 'dv-eng', 'fld-1', NULL, FALSE),
			('d-cjk', 't1', 'kb1', 'EVIDENCE_READY', 'dv-cjk', 'fld-2', NULL, FALSE),
			('d-acl', 't1', 'kb1', 'EVIDENCE_READY', 'dv-acl', 'fld-1', NULL, TRUE),
			('d-del', 't1', 'kb1', 'EVIDENCE_READY', 'dv-del', 'fld-1', NOW(), FALSE),
			('d-t2',  't2', 'kb2', 'EVIDENCE_READY', 'dv-t2',  'fld-1', NULL, FALSE)`,
		`INSERT INTO document_versions VALUES
			('dv-eng', 'd-eng', 't1'), ('dv-eng-old', 'd-eng', 't1'),
			('dv-cjk', 'd-cjk', 't1'), ('dv-acl', 'd-acl', 't1'),
			('dv-del', 'd-del', 't1'), ('dv-t2', 'd-t2', 't2')`,
		`INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, status, current_revision) VALUES
			('p-eng', 't1', 'kb1', 'dv-eng', NULL, 0, 'parent architecture kubernetes deployment', 'hp', 'H', 1, 'arch.md', 'PARENT', 1),
			('c-eng-1', 't1', 'kb1', 'dv-eng', 'p-eng', 1, 'Kubernetes deployment architecture with PostgreSQL full-text search', 'h1', 'Arch', 1, 'arch.md', 'EVIDENCE_READY', 2),
			('c-eng-old', 't1', 'kb1', 'dv-eng-old', 'p-eng', 1, 'Kubernetes deployment old superseded version', 'ho', 'Arch', 1, 'arch.md', 'EVIDENCE_READY', 1),
			('c-cjk-1', 't1', 'kb1', 'dv-cjk', 'p-cjk', 1, '企业知识库平台支持国产数据库openGauss和KingbaseES的全文检索能力', 'h2', '国产化', 2, 'xinchuang.md', 'EVIDENCE_READY', 1),
			('c-acl-1', 't1', 'kb1', 'dv-acl', 'p-acl', 1, 'Confidential Kubernetes deployment roadmap for security team', 'h3', 'Sec', 3, 'secret.md', 'EVIDENCE_READY', 1),
			('c-del-1', 't1', 'kb1', 'dv-del', 'p-del', 1, 'Deleted Kubernetes deployment note', 'h4', 'Del', 4, 'del.md', 'EVIDENCE_READY', 1),
			('c-t2-1', 't2', 'kb2', 'dv-t2', 'p-t2', 1, 'Tenant2 Kubernetes deployment secrets', 'h5', 'T2', 1, 't2.md', 'EVIDENCE_READY', 1)`,
		`INSERT INTO document_tags VALUES ('t1', 'kb1', 'd-eng', 'tag-prod'), ('t1', 'kb1', 'd-eng', 'tag-k8s'), ('t1', 'kb1', 'd-cjk', 'tag-prod')`,
		`INSERT INTO document_source_acls VALUES ('t1', 'kb1', 'd-acl', 'user', 'u-allowed')`,
		`INSERT INTO wiki_pages VALUES ('wp-1', 't1', 'kb1', 'PUBLISHED', 'wpv-1'), ('wp-stale', 't1', 'kb1', 'PUBLISHED', 'wpv-stale')`,
		`INSERT INTO knowledge_index_records VALUES
			('kir-1', 't1', 'kb1', 'wp-1', 'wpv-1', '信创检索指南', 'PostgreSQL与国产数据库企业知识库全文检索架构设计', 3, 'ACTIVE'),
			('kir-stale', 't1', 'kb1', 'wp-stale', 'wpv-stale', '旧版本', 'PostgreSQL企业知识库全文检索旧ACL版本', 2, 'ACTIVE')`,
	}
	for _, stmt := range seedSQL {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("seed sql: %v", err)
		}
	}

	// Verify PostgreSQL planner can use both GIN expression indexes from 0063.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		var planLines []string
		if err := tx.Raw("EXPLAIN SELECT id FROM chunks WHERE parent_id IS NOT NULL AND to_tsvector('simple', content) @@ to_tsquery('simple', 'kubernetes | deployment')").Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan := strings.Join(planLines, "\n")
		if !strings.Contains(plan, "chunks_fts_simple_gin_idx") {
			t.Fatalf("expected planner to use chunks_fts_simple_gin_idx, got:\n%s", plan)
		}
		planLines = nil
		if err := tx.Raw("EXPLAIN SELECT id FROM knowledge_index_records WHERE status = 'ACTIVE' AND to_tsvector('simple', content) @@ to_tsquery('simple', 'postgresql')").Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan = strings.Join(planLines, "\n")
		if !strings.Contains(plan, "knowledge_index_records_fts_simple_gin_idx") {
			t.Fatalf("expected planner to use knowledge_index_records_fts_simple_gin_idx, got:\n%s", plan)
		}
		planLines = nil
		if err := tx.Raw(`EXPLAIN SELECT id FROM chunks WHERE lower(content) LIKE '%企业知识库%' ESCAPE '\'`).Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan = strings.Join(planLines, "\n")
		if !strings.Contains(plan, "chunks_content_trgm_idx") {
			t.Fatalf("expected planner to use chunks_content_trgm_idx, got:\n%s", plan)
		}
		planLines = nil
		if err := tx.Raw(`EXPLAIN SELECT id FROM knowledge_index_records WHERE lower(content) LIKE '%企业知识库%' ESCAPE '\'`).Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan = strings.Join(planLines, "\n")
		if !strings.Contains(plan, "knowledge_index_content_trgm_idx") {
			t.Fatalf("expected planner to use knowledge_index_content_trgm_idx, got:\n%s", plan)
		}
		return nil
	}); err != nil {
		t.Fatalf("explain gin index check: %v", err)
	}

	searcher := NewPostgresFTSSearcher(db)
	ctx := context.Background()

	// 1. Latin search with D4 ACL denied user excludes d-acl, deleted, superseded, parent, and tenant2.
	hits, err := searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "Kubernetes deployment", TopK: 10,
		Scope: authz.AuthorizationScope{
			TenantID: "t1", SubjectID: "u-other",
			SourceACLRestrictedKBs: map[string]bool{"kb1": true},
		},
	})
	if err != nil {
		t.Fatalf("latin search: %v", err)
	}
	if len(hits) != 1 || hits[0].ChunkID != "c-eng-1" || hits[0].Score <= 0 || hits[0].Channel != ports.ChannelKeyword {
		t.Fatalf("latin search hits = %+v, want only c-eng-1", hits)
	}

	// 2. D4 ACL allowed user sees both c-eng-1 and c-acl-1.
	hits, err = searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "Kubernetes deployment", TopK: 10,
		Scope: authz.AuthorizationScope{
			TenantID: "t1", SubjectID: "u-allowed",
			SourceACLRestrictedKBs: map[string]bool{"kb1": true},
		},
	})
	if err != nil || len(hits) != 2 {
		t.Fatalf("d4 allowed search = (%+v, %v), want 2 hits", hits, err)
	}

	// 3. Pure CJK search matches Chinese chunk without pg_search or zhparser.
	hits, err = searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "企业知识库的全文检索", TopK: 10,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "c-cjk-1" || hits[0].Score <= 0 {
		t.Fatalf("cjk search = (%+v, %v), want c-cjk-1", hits, err)
	}

	// 4. Mixed unspaced Latin+CJK query ("openGauss全文检索") matches c-cjk-1.
	hits, err = searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "openGauss全文检索", TopK: 10,
		Scope: authz.AuthorizationScope{TenantID: "t1", BypassSourceACL: true},
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "c-cjk-1" {
		t.Fatalf("mixed search = (%+v, %v), want c-cjk-1", hits, err)
	}

	// 5. Folder + Tag AND-filtering narrows accurately.
	hits, err = searcher.SearchKeyword(ctx, ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "PostgreSQL",
		TagIDs: []string{"tag-prod", "tag-k8s"}, TopK: 10,
		Scope: authz.AuthorizationScope{
			TenantID:     "t1",
			FolderScopes: map[string]authz.FolderAccess{"kb1": {FolderIDs: []string{"fld-1"}}},
		},
	})
	if err != nil || len(hits) != 1 || hits[0].ChunkID != "c-eng-1" {
		t.Fatalf("folder+tag search = (%+v, %v), want c-eng-1", hits, err)
	}

	// 6. Knowledge keyword search returns only ACL-current published page (excludes stale acl_version=2).
	khits, err := searcher.SearchKnowledgeKeyword(ctx, "t1", "kb1", "PostgreSQL全文检索", 5)
	if err != nil || len(khits) != 1 || khits[0].PageID != "wp-1" || khits[0].Score <= 0 {
		t.Fatalf("knowledge fts search = (%+v, %v), want only wp-1", khits, err)
	}
}

func TestBuildFTSScoreAndMatchBoundsCJKPredicatesTo16(t *testing.T) {
	var longCJK strings.Builder
	for r := rune(0x4E00); r < 0x4E00+100; r++ {
		longCJK.WriteRune(r)
	}
	_, cjkTerms := extractFTSTerms(longCJK.String())
	if len(cjkTerms) != maxBM25QueryTerms {
		t.Fatalf("extractFTSTerms returned %d CJK terms, want %d", len(cjkTerms), maxBM25QueryTerms)
	}
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("c.content", nil, cjkTerms)
	matchPreds := strings.Count(matchExpr, `lower(c.content) LIKE ? ESCAPE '\'`)
	scorePreds := strings.Count(scoreExpr, `lower(c.content) LIKE ? ESCAPE '\'`)
	if matchPreds > maxPostgresFTSCJKTerms || scorePreds > maxPostgresFTSCJKTerms {
		t.Fatalf("expected <= %d CJK LIKE predicates, got match=%d score=%d", maxPostgresFTSCJKTerms, matchPreds, scorePreds)
	}
	if len(matchArgs) != maxPostgresFTSCJKTerms || len(scoreArgs) != maxPostgresFTSCJKTerms {
		t.Fatalf("expected %d CJK args, got match=%d score=%d", maxPostgresFTSCJKTerms, len(matchArgs), len(scoreArgs))
	}
	// Whole CJK run (> 2 runes) must be prioritized first (wrapped in LIKE %...%).
	wantFirst := escapeLikeContains(cjkTerms[0])
	if matchArgs[0] != wantFirst {
		t.Fatalf("expected whole CJK run %q prioritized first, got %v", wantFirst, matchArgs[0])
	}
}

func TestEscapeLikeContainsEscapesWildcards(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"数据库", "%数据库%"},
		{"100%_test", `%100\%\_test%`},
		{`path\to\file`, `%path\\to\\file%`},
		{`\%_知识库_%`, `%\\\%\_知识库\_\%%`},
	}
	for _, tc := range cases {
		if got := escapeLikeContains(tc.in); got != tc.want {
			t.Fatalf("escapeLikeContains(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("c.content", nil, []string{`50%_折扣\测试`})
	if !strings.Contains(scoreExpr, `ESCAPE '\'`) || !strings.Contains(matchExpr, `ESCAPE '\'`) {
		t.Fatalf("expected ESCAPE clause in score/match: score=%s match=%s", scoreExpr, matchExpr)
	}
	want := `%50\%\_折扣\\测试%`
	if !reflect.DeepEqual(scoreArgs, []any{want}) || !reflect.DeepEqual(matchArgs, []any{want}) {
		t.Fatalf("escaped wildcard args = (score:%v, match:%v), want [%q]", scoreArgs, matchArgs, want)
	}
}

func TestPostgresFTSSearcherSQLiteCJKAndWildcardEscaping(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	ddl := []string{
		`CREATE TABLE knowledge_bases (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, acl_version INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE documents (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, knowledge_base_id TEXT NOT NULL, status TEXT NOT NULL, latest_version_id TEXT, folder_id TEXT, deleted_at TEXT, source_acl_enforced INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE document_versions (id TEXT PRIMARY KEY, document_id TEXT NOT NULL, tenant_id TEXT NOT NULL)`,
		`CREATE TABLE chunks (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, knowledge_base_id TEXT NOT NULL, document_version_id TEXT NOT NULL, parent_id TEXT, ordinal INTEGER NOT NULL DEFAULT 0, content TEXT NOT NULL, content_hash TEXT NOT NULL DEFAULT '', heading_path TEXT NOT NULL DEFAULT '', page_number INTEGER NOT NULL DEFAULT 0, source_path TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, current_revision INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE wiki_pages (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, knowledge_base_id TEXT NOT NULL, status TEXT NOT NULL, published_version_id TEXT)`,
		`CREATE TABLE knowledge_index_records (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, knowledge_base_id TEXT NOT NULL, wiki_page_id TEXT NOT NULL, wiki_page_version_id TEXT NOT NULL, title TEXT NOT NULL, content TEXT NOT NULL, acl_version INTEGER NOT NULL DEFAULT 1, status TEXT NOT NULL DEFAULT 'ACTIVE')`,
	}
	for _, stmt := range ddl {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("sqlite ddl: %v", err)
		}
	}
	seed := []string{
		`INSERT INTO knowledge_bases VALUES ('kb1', 't1', 1)`,
		`INSERT INTO documents VALUES ('d1', 't1', 'kb1', 'EVIDENCE_READY', 'dv1', '', NULL, 0), ('d2', 't1', 'kb1', 'EVIDENCE_READY', 'dv2', '', NULL, 0)`,
		`INSERT INTO document_versions VALUES ('dv1', 'd1', 't1'), ('dv2', 'd2', 't1')`,
		`INSERT INTO chunks VALUES
			('c-full', 't1', 'kb1', 'dv1', 'p1', 1, '企业知识库全文检索架构设计，支持知识库检索优化', 'h1', '架构', 1, 'a.md', 'EVIDENCE_READY', 1),
			('c-partial', 't1', 'kb1', 'dv2', 'p2', 1, '普通文档仅提及知识库管理与预算规划', 'h2', '其他', 1, 'b.md', 'EVIDENCE_READY', 1),
			('c-literal', 't1', 'kb1', 'dv1', 'p1', 2, '折扣率 50%_测试\目录', 'h3', '符号', 2, 'c.md', 'EVIDENCE_READY', 1),
			('c-nonlit', 't1', 'kb1', 'dv2', 'p2', 2, '折扣率 509X测试X目录', 'h4', '符号', 2, 'd.md', 'EVIDENCE_READY', 1)`,
		`INSERT INTO wiki_pages VALUES ('wp1', 't1', 'kb1', 'PUBLISHED', 'wpv1')`,
		`INSERT INTO knowledge_index_records VALUES ('kir1', 't1', 'kb1', 'wp1', 'wpv1', '知识库检索', '企业知识库全文检索方案', 1, 'ACTIVE')`,
	}
	for _, stmt := range seed {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("sqlite seed: %v", err)
		}
	}

	searcher := NewPostgresFTSSearcher(db)
	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "知识库检索", TopK: 5,
	})
	if err != nil {
		t.Fatalf("sqlite CJK SearchKeyword: %v", err)
	}
	if len(hits) != 2 || hits[0].ChunkID != "c-full" || hits[0].Score <= hits[1].Score {
		t.Fatalf("expected c-full ranked above c-partial, got %+v", hits)
	}

	// Strictly 2-char CJK query ("预算") still matches via 2-char fallback.
	shortHits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "预算", TopK: 5,
	})
	if err != nil || len(shortHits) != 1 || shortHits[0].ChunkID != "c-partial" {
		t.Fatalf("sqlite 2-char CJK SearchKeyword = (%+v, %v), want c-partial", shortHits, err)
	}

	khits, err := searcher.SearchKnowledgeKeyword(context.Background(), "t1", "kb1", "知识库检索", 5)
	if err != nil || len(khits) != 1 || khits[0].PageID != "wp1" || khits[0].Score <= 0 {
		t.Fatalf("sqlite CJK SearchKnowledgeKeyword = (%+v, %v)", khits, err)
	}

	// Verify ESCAPE '\' treats %, _, and \ as literal characters in real SQL execution.
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("c.content", nil, []string{`50%_测试\目录`})
	var matchedIDs []string
	rawSQL := "SELECT c.id FROM chunks c WHERE (" + matchExpr + ") AND (" + scoreExpr + ") > 0 ORDER BY c.id ASC"
	args := append(append([]any{}, matchArgs...), scoreArgs...)
	if err := db.Raw(rawSQL, args...).Pluck("id", &matchedIDs).Error; err != nil {
		t.Fatalf("sqlite escaped LIKE query: %v", err)
	}
	if !reflect.DeepEqual(matchedIDs, []string{"c-literal"}) {
		t.Fatalf("wildcard escaping failed: matched %v, want [c-literal] only", matchedIDs)
	}

	// Mixed query combining a standalone 2-char CJK word ("预算") with a >=3-rune
	// CJK word ("不存在架构") must recall chunks matching "预算" via bounded fallback
	// while keeping the primary pg_trgm query free of 2-char LIKE patterns.
	mixedHits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "预算 不存在架构", TopK: 5,
	})
	if err != nil {
		t.Fatalf("mixed standalone 2-char + 3-char CJK query failed: %v", err)
	}
	if len(mixedHits) != 1 || mixedHits[0].ChunkID != "c-partial" || mixedHits[0].Score <= 0 {
		t.Fatalf("mixed query = %+v, want [c-partial] via standalone 2-char fallback", mixedHits)
	}
	// Verify standaloneShortCJKTerms ignores substrings of >=3-rune terms.
	if got := standaloneShortCJKTerms([]string{"数据库", "数据", "据库"}); len(got) != 0 {
		t.Fatalf("substrings of >=3-rune terms must not trigger fallback, got %v", got)
	}
	if got := standaloneShortCJKTerms([]string{"预算", "知识库架构", "知识库"}); !reflect.DeepEqual(got, []string{"预算"}) {
		t.Fatalf("standaloneShortCJKTerms = %v, want [预算]", got)
	}
}
