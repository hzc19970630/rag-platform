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
	// whole run, 2-char bigrams, and >=4-rune trigrams.
	latin, cjkTerms = extractFTSTerms("PostgreSQL数据库性能")
	if !reflect.DeepEqual(latin, []string{"postgresql"}) {
		t.Fatalf("mixed latin = %v, want [postgresql]", latin)
	}
	wantCJK := []string{"数据库性能", "数据", "据库", "库性", "性能", "数据库", "据库性", "库性能"}
	if !reflect.DeepEqual(cjkTerms, wantCJK) {
		t.Fatalf("mixed cjk = %v, want %v", cjkTerms, wantCJK)
	}

	// Natural Chinese splits on single-char stopwords ("的") and drops 2-char stopwords ("如何").
	latin, cjkTerms = extractFTSTerms("如何查询今年的预算审批")
	if len(latin) != 0 {
		t.Fatalf("unexpected latin = %v", latin)
	}
	wantNatural := []string{"如何查询今年", "预算审批", "何查", "查询", "询今", "今年", "预算", "算审", "审批", "如何查", "何查询", "查询今", "询今年", "预算审", "算审批"}
	if !reflect.DeepEqual(cjkTerms, wantNatural) {
		t.Fatalf("natural chinese cjk = %v, want %v", cjkTerms, wantNatural)
	}
	for _, term := range cjkTerms {
		if term == "如何" || term == "的" {
			t.Fatalf("stopword %q leaked into cjkTerms: %v", term, cjkTerms)
		}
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

	// Portable (SQLite) mode includes bounded runs, trigrams, and bigrams in LIKE
	// while keeping weighted [0,1] scoring (2.0 for >=3-rune when shorts exist, 1.0 for 2-char).
	scoreExpr, scoreArgs, matchExpr, matchArgs = buildFTSScoreAndMatch("c.content", nil, []string{"数据库", "数据", "据库"})
	if !strings.Contains(scoreExpr, "THEN 2.0 ELSE 0.0") || !strings.Contains(scoreExpr, "THEN 1.0 ELSE 0.0") || !strings.Contains(scoreExpr, "/ 4.0") {
		t.Fatalf("unexpected cjk scoreExpr: %s", scoreExpr)
	}
	if strings.Count(matchExpr, `lower(c.content) LIKE ? ESCAPE '\'`) != 3 {
		t.Fatalf("expected all 3 bounded CJK LIKE predicates in portable matchExpr, got: %s", matchExpr)
	}
	wantPatterns := []any{"%数据库%", "%数据%", "%据库%"}
	if !reflect.DeepEqual(scoreArgs, wantPatterns) || !reflect.DeepEqual(matchArgs, wantPatterns) {
		t.Fatalf("unexpected cjk args: score=%v match=%v", scoreArgs, matchArgs)
	}

	// PostgreSQL GIN bigram mode emits rag_cjk_bigrams(c.content) && ARRAY[?,?,...]::text[]
	// with explicit scalar placeholders while keeping weighted LIKE scoring.
	_, cjkNatural := extractFTSTerms("今年的预算审批")
	pgScoreExpr, _, pgMatchExpr, pgMatchArgs := buildFTSScoreAndMatchForDialect("c.content", nil, cjkNatural, true)
	if !strings.Contains(pgScoreExpr, `lower(c.content) LIKE ? ESCAPE '\'`) {
		t.Fatalf("expected weighted LIKE scoring on PG, got: %s", pgScoreExpr)
	}
	if pgMatchExpr != "rag_cjk_bigrams(c.content) && ARRAY[?,?,?,?]::text[]" {
		t.Fatalf("unexpected PG bigram matchExpr: %s", pgMatchExpr)
	}
	wantPGBigrams := []any{"今年", "预算", "算审", "审批"}
	if !reflect.DeepEqual(pgMatchArgs, wantPGBigrams) {
		t.Fatalf("unexpected PG bigram args: %v, want %v", pgMatchArgs, wantPGBigrams)
	}

	// Strictly 1-char CJK query (0 bigrams) on PostgreSQL falls back to LIKE.
	_, oneCharCJK := extractFTSTerms("税")
	_, _, oneCharPGMatch, oneCharPGArgs := buildFTSScoreAndMatchForDialect("c.content", nil, oneCharCJK, true)
	if oneCharPGMatch != `lower(c.content) LIKE ? ESCAPE '\'` || !reflect.DeepEqual(oneCharPGArgs, []any{"%税%"}) {
		t.Fatalf("unexpected 1-char PG fallback: expr=%s args=%v", oneCharPGMatch, oneCharPGArgs)
	}

	// Strictly 2-char CJK query ("预算") uses GIN bigram array on PG and LIKE on SQLite.
	_, twoCharCJK := extractFTSTerms("预算")
	_, _, twoCharMatchExpr, twoCharMatchArgs := buildFTSScoreAndMatch("c.content", nil, twoCharCJK)
	if twoCharMatchExpr != `lower(c.content) LIKE ? ESCAPE '\'` || !reflect.DeepEqual(twoCharMatchArgs, []any{"%预算%"}) {
		t.Fatalf("unexpected 2-char portable match: expr=%s args=%v", twoCharMatchExpr, twoCharMatchArgs)
	}
	_, _, twoCharPGExpr, twoCharPGArgs := buildFTSScoreAndMatchForDialect("c.content", nil, twoCharCJK, true)
	if twoCharPGExpr != "rag_cjk_bigrams(c.content) && ARRAY[?]::text[]" || !reflect.DeepEqual(twoCharPGArgs, []any{"预算"}) {
		t.Fatalf("unexpected 2-char PG bigram match: expr=%s args=%v", twoCharPGExpr, twoCharPGArgs)
	}

	// Mixed combines both expressions (portable and PG GIN).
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
	_, _, pgMixedMatch, pgMixedArgs := buildFTSScoreAndMatchForDialect("c.content", []string{"pg17"}, []string{"检索"}, true)
	if pgMixedMatch != "to_tsvector('simple', c.content) @@ to_tsquery('simple', ?) OR rag_cjk_bigrams(c.content) && ARRAY[?]::text[]" {
		t.Fatalf("unexpected PG mixed matchExpr: %s", pgMixedMatch)
	}
	if !reflect.DeepEqual(pgMixedArgs, []any{"pg17", "检索"}) {
		t.Fatalf("unexpected PG mixed args: %v", pgMixedArgs)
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
		"rag_cjk_bigrams(c.content) && ARRAY[",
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
		"rag_cjk_bigrams(k.content) && ARRAY[",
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

	// Execute migrations 0063, 0064 & 0069 up -> idempotent -> down -> up.
	for _, mig := range []struct {
		upFile   string
		downFile string
	}{
		{"0063_postgres_fts_indexes.sql", "0063_postgres_fts_indexes.down.sql"},
		{"0064_postgres_fts_cjk_trgm.sql", "0064_postgres_fts_cjk_trgm.down.sql"},
		{"0069_postgres_fts_cjk_bigrams.sql", "0069_postgres_fts_cjk_bigrams.down.sql"},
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
			for idx, stmt := range splitSQLStatements(script.sql) {
				if err := db.Exec(stmt).Error; err != nil {
					t.Fatalf("migration %s statement %d failed: %v\nSQL: %s", script.name, idx+1, err, stmt)
				}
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
		planLines = nil
		if err := tx.Raw(`EXPLAIN SELECT id FROM chunks WHERE parent_id IS NOT NULL AND rag_cjk_bigrams(content) && ARRAY['预算','审批']::text[]`).Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan = strings.Join(planLines, "\n")
		if !strings.Contains(plan, "chunks_cjk_bigrams_gin_idx") {
			t.Fatalf("expected planner to use chunks_cjk_bigrams_gin_idx, got:\n%s", plan)
		}
		planLines = nil
		if err := tx.Raw(`EXPLAIN SELECT id FROM knowledge_index_records WHERE status = 'ACTIVE' AND rag_cjk_bigrams(content) && ARRAY['检索']::text[]`).Pluck("QUERY PLAN", &planLines).Error; err != nil {
			return err
		}
		plan = strings.Join(planLines, "\n")
		if !strings.Contains(plan, "knowledge_index_records_cjk_bigrams_gin_idx") {
			t.Fatalf("expected planner to use knowledge_index_records_cjk_bigrams_gin_idx, got:\n%s", plan)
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
	// CJK word ("不存在词条") must recall chunks matching "预算" in a single query.
	mixedHits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "预算 不存在词条", TopK: 5,
	})
	if err != nil {
		t.Fatalf("mixed standalone 2-char + 3-char CJK query failed: %v", err)
	}
	if len(mixedHits) != 1 || mixedHits[0].ChunkID != "c-partial" || mixedHits[0].Score <= 0 {
		t.Fatalf("mixed query = %+v, want [c-partial]", mixedHits)
	}
	// Verify standaloneShortCJKTerms ignores substrings of >=3-rune terms.
	if got := standaloneShortCJKTerms([]string{"数据库", "数据", "据库"}); len(got) != 0 {
		t.Fatalf("substrings of >=3-rune terms must not trigger fallback, got %v", got)
	}
	if got := standaloneShortCJKTerms([]string{"预算", "知识库架构", "知识库"}); !reflect.DeepEqual(got, []string{"预算"}) {
		t.Fatalf("standaloneShortCJKTerms = %v, want [预算]", got)
	}

	// Natural Chinese sentence with stopword "的": "今年的预算审批" must match
	// "年度预算与财务审批流程" via 2-char bigrams "预算" and "审批".
	if err := db.Exec(`INSERT INTO chunks VALUES
		('c-budget', 't1', 'kb1', 'dv1', 'p1', 3, '年度预算与财务审批流程说明', 'hb', '财务', 3, 'finance.md', 'EVIDENCE_READY', 1)`).Error; err != nil {
		t.Fatalf("insert budget chunk: %v", err)
	}
	naturalHits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "今年的预算审批", TopK: 5,
	})
	if err != nil {
		t.Fatalf("natural chinese SearchKeyword: %v", err)
	}
	foundBudget := false
	for _, h := range naturalHits {
		if h.ChunkID == "c-budget" && h.Score > 0 {
			foundBudget = true
			break
		}
	}
	if !foundBudget {
		t.Fatalf("natural Chinese query '今年的预算审批' failed to match '年度预算与财务审批流程说明', got %+v", naturalHits)
	}

	// Long query with many >=4-char runs and trigrams must preserve trailing 2-char "预算".
	longQuery := "分布式微内核事务引擎监控诊断告警治理体系性能优化实施方案与架构评审规范 预算"
	longHits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: longQuery, TopK: 5,
	})
	if err != nil {
		t.Fatalf("long query SearchKeyword: %v", err)
	}
	foundLongBudget := false
	for _, h := range longHits {
		if h.ChunkID == "c-budget" || h.ChunkID == "c-partial" {
			foundLongBudget = true
			break
		}
	}
	if !foundLongBudget {
		t.Fatalf("long query starved standalone 2-char term '预算', got %+v", longHits)
	}
}

func TestPostgresFTSLongQueryPreservesBigramsAndEliminatesSecondQueryOnPG(t *testing.T) {
	// Balanced slot allocation ensures 2-char standalone/bigram terms are never
	// starved behind long runs and trigrams.
	longQuery := "分布式微内核事务引擎监控诊断告警治理体系性能优化实施方案与架构评审规范 预算"
	_, cjkTerms := extractFTSTerms(longQuery)
	bounded := boundFTSCJKTerms(cjkTerms, maxPostgresFTSCJKTerms)
	if len(bounded) > maxPostgresFTSCJKTerms {
		t.Fatalf("boundFTSCJKTerms exceeded cap %d: got %d", maxPostgresFTSCJKTerms, len(bounded))
	}
	hasBudget := false
	shortCount := 0
	for _, term := range bounded {
		if term == "预算" {
			hasBudget = true
		}
		if len([]rune(term)) <= 2 {
			shortCount++
		}
	}
	if !hasBudget {
		t.Fatalf("boundFTSCJKTerms dropped standalone 2-char term '预算': %v", bounded)
	}
	if shortCount == 0 {
		t.Fatalf("boundFTSCJKTerms starved all <=2-char terms: %v", bounded)
	}

	// PostgreSQL bigram array is capped at 32 spread bigrams and preserves "预算".
	bigrams := extractCJKBigramArray(cjkTerms, maxPostgresFTSBigramArray)
	if len(bigrams) == 0 || len(bigrams) > maxPostgresFTSBigramArray {
		t.Fatalf("extractCJKBigramArray len = %d, want (0, %d]", len(bigrams), maxPostgresFTSBigramArray)
	}
	hasBudgetBigram := false
	for _, bg := range bigrams {
		if bg == "预算" {
			hasBudgetBigram = true
			break
		}
	}
	if !hasBudgetBigram {
		t.Fatalf("extractCJKBigramArray dropped '预算': %v", bigrams)
	}

	// On PostgreSQL, a mixed query with 0 rows returned executes ONLY 1 SQL query
	// (no 2nd full-KB fallback query) and uses rag_cjk_bigrams(...) && ARRAY[...].
	chunkCols := []string{
		"chunk_id", "chunk_revision", "document_id", "document_version_id",
		"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
		"heading_path", "page_number", "source_path", "score",
	}
	db, spy := openMockPostgresDB(t, chunkCols, nil)
	searcher := NewPostgresFTSSearcher(db)
	hits, err := searcher.SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "预算 知识库架构", TopK: 5,
	})
	if err != nil {
		t.Fatalf("SearchKeyword on mock PG: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits from empty mock PG, got %+v", hits)
	}
	queries := spy.queries()
	if len(queries) != 1 {
		t.Fatalf("expected single GIN-indexed query on PostgreSQL (no 2nd fallback query), got %d queries", len(queries))
	}
	if !strings.Contains(queries[0].sql, "rag_cjk_bigrams(c.content) && ARRAY[") {
		t.Fatalf("expected rag_cjk_bigrams GIN predicate in PG SQL:\n%s", queries[0].sql)
	}
}

// splitSQLStatements splits a PostgreSQL migration script into individual
// top-level statements while preserving single/double quotes, comments, and
// dollar-quoted function bodies ($$...$$ or $tag$...$tag$) so
// CREATE/DROP INDEX CONCURRENTLY executes outside an implicit multi-statement tx.
func splitSQLStatements(script string) []string {
	var (
		stmts   []string
		buf     strings.Builder
		n       = len(script)
		inSQuot bool
		inDQuot bool
		inLine  bool
		inBlock bool
		dlrTag  string
	)
	for i := 0; i < n; i++ {
		ch := script[i]
		if inLine {
			if ch == '\n' {
				inLine = false
				buf.WriteByte(ch)
			}
			continue
		}
		if inBlock {
			if ch == '*' && i+1 < n && script[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if dlrTag != "" {
			if ch == '$' && strings.HasPrefix(script[i:], dlrTag) {
				buf.WriteString(dlrTag)
				i += len(dlrTag) - 1
				dlrTag = ""
				continue
			}
			buf.WriteByte(ch)
			continue
		}
		if inSQuot {
			buf.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && script[i+1] == '\'' {
					buf.WriteByte(script[i+1])
					i++
				} else {
					inSQuot = false
				}
			}
			continue
		}
		if inDQuot {
			buf.WriteByte(ch)
			if ch == '"' {
				if i+1 < n && script[i+1] == '"' {
					buf.WriteByte(script[i+1])
					i++
				} else {
					inDQuot = false
				}
			}
			continue
		}
		if ch == '-' && i+1 < n && script[i+1] == '-' {
			inLine = true
			i++
			continue
		}
		if ch == '/' && i+1 < n && script[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		if ch == '\'' {
			inSQuot = true
			buf.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDQuot = true
			buf.WriteByte(ch)
			continue
		}
		if ch == '$' {
			end := i + 1
			for end < n && (script[end] == '_' || (script[end] >= 'a' && script[end] <= 'z') || (script[end] >= 'A' && script[end] <= 'Z') || (script[end] >= '0' && script[end] <= '9')) {
				end++
			}
			if end < n && script[end] == '$' {
				dlrTag = script[i : end+1]
				buf.WriteString(dlrTag)
				i = end
				continue
			}
		}
		if ch == ';' {
			if stmt := strings.TrimSpace(buf.String()); stmt != "" {
				stmts = append(stmts, stmt)
			}
			buf.Reset()
			continue
		}
		buf.WriteByte(ch)
	}
	if stmt := strings.TrimSpace(buf.String()); stmt != "" {
		stmts = append(stmts, stmt)
	}
	return stmts
}

func TestSplitCJKStopwordsPreservesEnterpriseTermsAndShortFallback(t *testing.T) {
	// Common Chinese enterprise terms containing single-char BM25 stopwords
	// ("个", "上", "会", "人") must NOT be shattered into 0/1-char fragments,
	// and 2-char words containing particles ("标的", "了解") must retain their
	// original 2-char form so they stay on the GIN bigram index.
	cases := []struct {
		query      string
		wantBigram string
	}{
		{"个人", "个人"},
		{"上线", "上线"},
		{"会议", "会议"},
		{"人工", "人工"},
		{"人工智能", "人工"},
		{"上海分公司", "上海"},
		{"标的", "标的"},
		{"了解", "了解"},
		{"今年的预算审批", "预算"},
	}
	for _, tc := range cases {
		_, cjkTerms := extractFTSTerms(tc.query)
		if len(cjkTerms) == 0 {
			t.Fatalf("query %q produced 0 CJK terms", tc.query)
		}
		_, _, pgMatch, pgArgs := buildFTSScoreAndMatchForDialect("c.content", nil, cjkTerms, true)
		if !strings.HasPrefix(pgMatch, "rag_cjk_bigrams(c.content) && ARRAY[") {
			t.Fatalf("query %q degraded off GIN bigram index: match=%s", tc.query, pgMatch)
		}
		found := false
		for _, arg := range pgArgs {
			if arg == tc.wantBigram {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("query %q missing expected bigram %q in PG args %v", tc.query, tc.wantBigram, pgArgs)
		}
	}
}

func TestBuildFTSScoreAndMatchForDialectScoresAllGINBigramsNonZero(t *testing.T) {
	longQuery := "企业知识库检索系统架构设计安全审计合规审批流程与财务报销规范管理手册指南"
	_, cjkTerms := extractFTSTerms(longQuery)
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatchForDialect("c.content", nil, cjkTerms, true)
	if len(matchArgs) <= maxPostgresFTSCJKTerms {
		t.Fatalf("expected > %d GIN bigrams for long query, got %d (%v)", maxPostgresFTSCJKTerms, len(matchArgs), matchArgs)
	}
	if !strings.Contains(scoreExpr, "rag_cjk_bigrams(c.content) && ARRAY[") {
		t.Fatalf("PG scoreExpr must include GIN bigram base score so every WHERE-matched row scores > 0:\n%s", scoreExpr)
	}
	if got := strings.Count(scoreExpr, "?"); got != len(scoreArgs) {
		t.Fatalf("scoreExpr placeholder count (%d) != len(scoreArgs) (%d)", got, len(scoreArgs))
	}
	if got := strings.Count(matchExpr, "?"); got != len(matchArgs) {
		t.Fatalf("matchExpr placeholder count (%d) != len(matchArgs) (%d)", got, len(matchArgs))
	}
}

func TestPostgresFTSPreservesOneCharCJKAndUnspacedMixedLatinTokens(t *testing.T) {
	// 1. Mixed 2-char + 1-char CJK query ("预算 税") keeps 1-char "税" in scoreParts
	//    while keeping WHERE strictly GIN-indexed (no unindexed 1-char LIKE OR'd into WHERE).
	latin, cjkTerms, mixedLatin := extractFTSTermsWithMixed("预算 税")
	if len(latin) != 0 || len(mixedLatin) != 0 {
		t.Fatalf("unexpected latin/mixed for '预算 税': latin=%v mixed=%v", latin, mixedLatin)
	}
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatchForDialectWithMixed("c.content", latin, cjkTerms, mixedLatin, true)
	if matchExpr != "rag_cjk_bigrams(c.content) && ARRAY[?]::text[]" {
		t.Fatalf("expected pure bigram GIN predicate for '预算 税', got: %s", matchExpr)
	}
	if strings.Contains(matchExpr, "LIKE") {
		t.Fatalf("1-char CJK LIKE must not be OR'd into GIN WHERE: %s", matchExpr)
	}
	wantArgs := []any{"预算"}
	if !reflect.DeepEqual(matchArgs, wantArgs) {
		t.Fatalf("mixed 2-char + 1-char matchArgs = %v, want %v", matchArgs, wantArgs)
	}
	hasTaxInScore := false
	for _, a := range scoreArgs {
		if a == "%税%" {
			hasTaxInScore = true
			break
		}
	}
	if !hasTaxInScore {
		t.Fatalf("expected 1-char CJK term '税' retained in scoreArgs, got %v", scoreArgs)
	}
	if strings.Count(scoreExpr, "?") != len(scoreArgs) || strings.Count(matchExpr, "?") != len(matchArgs) {
		t.Fatalf("placeholder mismatch: score(%d/%d) match(%d/%d)",
			strings.Count(scoreExpr, "?"), len(scoreArgs), strings.Count(matchExpr, "?"), len(matchArgs))
	}

	// 2. Unspaced mixed Latin+CJK token ("PostgreSQL数据库", >=3-char Latin) emits
	//    pg_trgm-indexable LIKE substring match alongside to_tsvector and CJK bigrams.
	latin2, cjk2, mixedLatin2 := extractFTSTermsWithMixed("PostgreSQL数据库")
	if !reflect.DeepEqual(latin2, []string{"postgresql"}) || !reflect.DeepEqual(mixedLatin2, []string{"postgresql"}) {
		t.Fatalf("extractFTSTermsWithMixed('PostgreSQL数据库') = latin:%v mixed:%v", latin2, mixedLatin2)
	}
	score2, scoreArgs2, match2, matchArgs2 := buildFTSScoreAndMatchForDialectWithMixed("c.content", latin2, cjk2, mixedLatin2, true)
	for _, must := range []string{
		"to_tsvector('simple', c.content) @@ to_tsquery('simple', ?)",
		`lower(c.content) LIKE ? ESCAPE '\'`,
		"rag_cjk_bigrams(c.content) && ARRAY[?,?]::text[]",
	} {
		if !strings.Contains(match2, must) {
			t.Fatalf("unspaced mixed PG WHERE missing %q:\n%s", must, match2)
		}
	}
	wantArgs2 := []any{"postgresql", "%postgresql%", "数据", "据库"}
	if !reflect.DeepEqual(matchArgs2, wantArgs2) {
		t.Fatalf("unspaced mixed matchArgs = %v, want %v", matchArgs2, wantArgs2)
	}
	if strings.Count(score2, "?") != len(scoreArgs2) || strings.Count(match2, "?") != len(matchArgs2) {
		t.Fatalf("unspaced mixed placeholder mismatch: score(%d/%d) match(%d/%d)",
			strings.Count(score2, "?"), len(scoreArgs2), strings.Count(match2, "?"), len(matchArgs2))
	}

	// 3. End-to-end SearchKeyword on mock PG emits the >=3-char LIKE pattern for unspaced mixed query.
	chunkCols := []string{
		"chunk_id", "chunk_revision", "document_id", "document_version_id",
		"knowledge_base_id", "parent_id", "ordinal", "content", "content_hash",
		"heading_path", "page_number", "source_path", "score",
	}
	db, spy := openMockPostgresDB(t, chunkCols, nil)
	if _, err := NewPostgresFTSSearcher(db).SearchKeyword(context.Background(), ports.RecallRequest{
		TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}, Query: "PostgreSQL数据库", TopK: 5,
	}); err != nil {
		t.Fatalf("SearchKeyword unspaced mixed: %v", err)
	}
	qs := spy.queries()
	if len(qs) != 1 || !strings.Contains(qs[0].sql, `lower(c.content) LIKE`) {
		t.Fatalf("expected LIKE pattern in PG SearchKeyword SQL, got: %+v", qs)
	}
	foundLikeArg := false
	for _, a := range qs[0].args {
		if a == "%postgresql%" {
			foundLikeArg = true
			break
		}
	}
	if !foundLikeArg {
		t.Fatalf("expected %%postgresql%% arg in PG SearchKeyword args, got %v", qs[0].args)
	}
}

func TestPostgresFTSBigramGINExcludesShortLikePredicatesFromWhere(t *testing.T) {
	cases := []struct {
		query         string
		wantMatch     string
		wantMatchArgs []any
		wantScoreArg  string
	}{
		{
			query:         "Q1预算",
			wantMatch:     "to_tsvector('simple', c.content) @@ to_tsquery('simple', ?) OR rag_cjk_bigrams(c.content) && ARRAY[?]::text[]",
			wantMatchArgs: []any{"q1", "预算"},
			wantScoreArg:  "%q1%",
		},
		{
			query:         "V2接口",
			wantMatch:     "to_tsvector('simple', c.content) @@ to_tsquery('simple', ?) OR rag_cjk_bigrams(c.content) && ARRAY[?]::text[]",
			wantMatchArgs: []any{"v2", "接口"},
			wantScoreArg:  "%v2%",
		},
		{
			query:         "新的架构设计",
			wantMatch:     "rag_cjk_bigrams(c.content) && ARRAY[?,?,?]::text[]",
			wantMatchArgs: []any{"架构", "构设", "设计"},
			wantScoreArg:  "%新%",
		},
		{
			query:         "PostgreSQL 税",
			wantMatch:     "to_tsvector('simple', c.content) @@ to_tsquery('simple', ?)",
			wantMatchArgs: []any{"postgresql"},
			wantScoreArg:  "%税%",
		},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			latin, cjkTerms, mixedLatin := extractFTSTermsWithMixed(tc.query)
			scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatchForDialectWithMixed("c.content", latin, cjkTerms, mixedLatin, true)
			if strings.Contains(matchExpr, "LIKE") {
				t.Fatalf("query %q emitted unindexed <3-char LIKE in GIN WHERE: %s (args=%v)", tc.query, matchExpr, matchArgs)
			}
			if matchExpr != tc.wantMatch {
				t.Fatalf("query %q matchExpr = %q, want %q", tc.query, matchExpr, tc.wantMatch)
			}
			if !reflect.DeepEqual(matchArgs, tc.wantMatchArgs) {
				t.Fatalf("query %q matchArgs = %v, want %v", tc.query, matchArgs, tc.wantMatchArgs)
			}
			foundScore := false
			for _, a := range scoreArgs {
				if a == tc.wantScoreArg {
					foundScore = true
					break
				}
			}
			if !foundScore {
				t.Fatalf("query %q missing %q in scoreArgs %v", tc.query, tc.wantScoreArg, scoreArgs)
			}
			if strings.Count(scoreExpr, "?") != len(scoreArgs) || strings.Count(matchExpr, "?") != len(matchArgs) {
				t.Fatalf("query %q placeholder mismatch: score(%d/%d) match(%d/%d)",
					tc.query, strings.Count(scoreExpr, "?"), len(scoreArgs), strings.Count(matchExpr, "?"), len(matchArgs))
			}
		})
	}

	// Fallback when ONLY <3-char mixed Latin token is supplied directly with no other predicates.
	_, _, fbMatch, fbArgs := buildFTSScoreAndMatchForDialectWithMixed("c.content", nil, nil, []string{"q1"}, true)
	if fbMatch != `lower(c.content) LIKE ? ESCAPE '\'` || !reflect.DeepEqual(fbArgs, []any{"%q1%"}) {
		t.Fatalf("pure <3-char mixedLatin fallback = (%q, %v), want LIKE %%q1%%", fbMatch, fbArgs)
	}
}
