package ingestion

import (
	"context"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/tableqa"
	"gorm.io/gorm"
)

type fakeColumnarReader struct {
	calls []string
}

func (f *fakeColumnarReader) QueryTable(context.Context, TableMaterializeTarget, string, ColumnarTableQuery) (ColumnarTableResult, error) {
	return ColumnarTableResult{}, nil
}

func (f *fakeColumnarReader) RunTableSQL(_ context.Context, _ TableMaterializeTarget, sheet string, query ColumnarSQLQuery) (ColumnarSQLResult, error) {
	f.calls = append(f.calls, query.SQL)
	upper := strings.ToUpper(query.SQL)
	columns := []TableSQLColumn{{Name: "订单号", Type: "VARCHAR"}, {Name: "客户", Type: "VARCHAR"}, {Name: "数量", Type: "BIGINT"}, {Name: "金额", Type: "BIGINT"}, {Name: "__row_number", Type: "BIGINT"}}
	if sheet == "库存" {
		columns = []TableSQLColumn{{Name: "商品", Type: "VARCHAR"}, {Name: "仓库", Type: "VARCHAR"}, {Name: "库存量", Type: "BIGINT"}, {Name: "单价", Type: "BIGINT"}, {Name: "__row_number", Type: "BIGINT"}}
	}
	rows := [][]any{{"A-100", "张三", int64(2), int64(10), int64(2)}, {"A-102", "张三", int64(3), int64(20), int64(4)}}
	if sheet == "库存" {
		rows = [][]any{{"商品-0150", "南仓", int64(150), int64(1), int64(151)}}
	}
	switch {
	case strings.Contains(upper, "GROUP BY"):
		return ColumnarSQLResult{
			Columns: []TableSQLColumn{
				{Name: "客户", Type: "VARCHAR"},
				{Name: "metric_value", Type: "DOUBLE"},
				{Name: "row_count", Type: "BIGINT"},
			},
			Rows:         [][]any{{"张三", float64(5), int64(2)}, {"李四", float64(3), int64(1)}},
			RowCount:     2,
			ReturnedRows: 2,
		}, nil
	case strings.Contains(upper, "COUNT(*)"):
		return ColumnarSQLResult{Columns: []TableSQLColumn{{Name: "value", Type: "BIGINT"}}, Rows: [][]any{{float64(len(rows))}}, RowCount: 1, ReturnedRows: 1}, nil
	case strings.Contains(upper, "SUM("):
		return ColumnarSQLResult{Columns: []TableSQLColumn{{Name: "value", Type: "DOUBLE"}}, Rows: [][]any{{float64(5)}}, RowCount: 1, ReturnedRows: 1}, nil
	case strings.Contains(upper, "ORDER BY TRY_CAST") && strings.Contains(upper, "DESC"):
		return ColumnarSQLResult{Columns: columns, Rows: [][]any{rows[1], rows[0]}, RowCount: len(rows), ReturnedRows: len(rows)}, nil
	default:
		return ColumnarSQLResult{Columns: columns, Rows: rows, RowCount: len(rows), ReturnedRows: len(rows)}, nil
	}
}

func TestCompileColumnarPlan(t *testing.T) {
	header := []string{"订单号", "客户", "数量"}
	compiled, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "sum", Column: "数量", Confidence: 0.9,
		Filters: []TableFilter{{Column: "客户", Op: "eq", Value: "张三"}},
	})
	if err != nil {
		t.Fatalf("compile sum: %v", err)
	}
	if !strings.Contains(compiled.SQL, "SUM("+numericSQL(`"数量"`)+")") || !strings.Contains(compiled.SQL, `CAST("客户" AS VARCHAR) = ?`) {
		t.Fatalf("sum sql = %s", compiled.SQL)
	}
	if len(compiled.Params) != 1 || compiled.Params[0] != "张三" || compiled.Limit != 1 {
		t.Fatalf("sum params = %+v", compiled)
	}
	if _, err := compileColumnarPlan(header, TableAskSQLPlan{Operation: "sum", Column: "缺失", Confidence: 0.9}); err == nil {
		t.Fatal("unknown column must fail")
	}
}

func TestColumnarRowsMapHeaderAndRowNumber(t *testing.T) {
	header := []string{"订单号", "客户", "数量"}
	result := TableSQLResult{
		Columns: []TableSQLColumn{{Name: "订单号", Type: "VARCHAR"}, {Name: "客户", Type: "VARCHAR"}, {Name: "数量", Type: "BIGINT"}, {Name: "__row_number", Type: "BIGINT"}},
		Rows:    [][]any{{"A-100", "张三", int64(2), int64(7)}},
	}
	rows := columnarRows(header, result)
	if len(rows) != 1 || rows[0].RowNumber != 7 || rows[0].Cells["客户"] != "张三" || rows[0].Cells["数量"] != "2" {
		t.Fatalf("rows = %+v", rows)
	}
}

// Regression test: AskTableSQL must reuse the pre-execution estimated row count
// instead of issuing a redundant second SELECT COUNT(*) HTTP call to tablehouse.
func TestAskTableSQLEliminatesRedundantCountCall(t *testing.T) {
	cases := []struct {
		name     string
		reply    string
		question string
	}{
		{
			name:     "sum aggregate",
			reply:    `{"operation":"sum","column":"数量","filters":[{"column":"客户","op":"eq","value":"张三"}],"confidence":0.95}`,
			question: "张三的数量总和是多少",
		},
		{
			name:     "top ranking",
			reply:    `{"operation":"top","column":"数量","desc":true,"limit":5,"confidence":0.95}`,
			question: "数量最高的订单前5条",
		},
		{
			name:     "count aggregate",
			reply:    `{"operation":"count","filters":[{"column":"客户","op":"eq","value":"张三"}],"confidence":0.95}`,
			question: "张三有多少条订单",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chatter := &scriptedChatter{reply: tc.reply}
			service, reader := newTableSQLFixture(t, chatter)
			res, err := service.AskTableSQL(context.Background(), ownerPrincipal(), "kb-a", TableAskSQLInput{
				Question: tc.question, AssetID: "asset-orders",
			})
			if err != nil {
				t.Fatalf("AskTableSQL(%s): %v", tc.name, err)
			}
			if res.Fallback || res.Result == nil || res.MatchedRows != 2 {
				t.Fatalf("unexpected AskTableSQL result: %+v", res)
			}
			countCalls := 0
			for _, sql := range reader.calls {
				if strings.Contains(strings.ToUpper(sql), "COUNT(*)") {
					countCalls++
				}
			}
			if countCalls != 1 {
				t.Fatalf("%s executed COUNT(*) %d times (calls=%v), want exactly 1", tc.name, countCalls, reader.calls)
			}
		})
	}
}

// Regression test: currentVersionAssets must narrow its documents lookup with
// id IN ? and Select("id, latest_version_id") instead of scanning every document
// in the knowledge base.
func TestCurrentVersionAssetsFiltersDocumentsByIDs(t *testing.T) {
	service, _ := newTableAskFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	var capturedSQL string
	const cbName = "test:capture_doc_query"
	if err := service.db.Callback().Query().After("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "documents" {
			sql := tx.Statement.SQL.String()
			if strings.Contains(sql, "latest_version_id") {
				capturedSQL = sql
			}
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	defer func() {
		_ = service.db.Callback().Query().Remove(cbName)
	}()

	if _, err := service.AskTable(ctx, principal, "kb-a", TableAskInput{
		Question: "count rows", AssetID: "asset-orders",
	}); err != nil {
		t.Fatalf("AskTable: %v", err)
	}
	upper := strings.ToUpper(capturedSQL)
	if !strings.Contains(upper, "SELECT ID, LATEST_VERSION_ID") && !strings.Contains(upper, "SELECT `ID`, `LATEST_VERSION_ID`") && !strings.Contains(upper, `SELECT "ID", "LATEST_VERSION_ID"`) {
		t.Fatalf("expected narrow Select(id, latest_version_id), got SQL: %s", capturedSQL)
	}
	if !strings.Contains(upper, "ID IN") {
		t.Fatalf("expected documents query to filter by id IN ?, got SQL: %s", capturedSQL)
	}
}

func TestCompileColumnarPlanWhitespaceDuplicateAndOrderBy(t *testing.T) {
	header := []string{" 金额 ", " 金额 ", "__row_number", " 排名 "}

	// Raw header with surrounding whitespace resolves to trimmed SQL column name.
	sumPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "sum", Column: " 金额 ", Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile whitespace column: %v", err)
	}
	if !strings.Contains(sumPlan.SQL, "SUM("+numericSQL(`"金额"`)+")") {
		t.Fatalf("sum sql = %s", sumPlan.SQL)
	}

	// Duplicate second column resolves by SQL name.
	dupPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "sum", Column: "金额_2", Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile duplicate column: %v", err)
	}
	if !strings.Contains(dupPlan.SQL, "SUM("+numericSQL(`"金额_2"`)+")") {
		t.Fatalf("dup sql = %s", dupPlan.SQL)
	}

	// Reserved __row_number header resolves via raw header position -> __row_number_2.
	reservedPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "max", Column: "__row_number", Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile reserved header column: %v", err)
	}
	if !strings.Contains(reservedPlan.SQL, "MAX("+numericSQL(`"__row_number_2"`)+")") {
		t.Fatalf("reserved sql = %s", reservedPlan.SQL)
	}

	// OpTop resolves whitespace OrderBy cleanly instead of silently dropping it.
	topPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "top", Column: " 金额 ", OrderBy: " 排名 ", Desc: true, Limit: 5, Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile top with whitespace orderBy: %v", err)
	}
	if !strings.Contains(topPlan.SQL, "ORDER BY "+numericSQL(`"排名"`)+" DESC") {
		t.Fatalf("top sql dropped OrderBy: %s", topPlan.SQL)
	}

	// Unknown OrderBy returns an explicit error instead of silently falling back to plan.Column.
	if _, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "top", Column: " 金额 ", OrderBy: "不存在列", Desc: true, Limit: 5, Confidence: 0.9,
	}); err == nil {
		t.Fatal("unknown OrderBy must fail instead of silently dropping")
	}
}

func TestCompileColumnarPlanGroupByDateRangeAndOffset(t *testing.T) {
	header := []string{"部门", "地区", "下单日期", "营收"}

	// 1. Grouped SUM with 2 columns (deduplicated), ISO date & timestamp filters, limit cap, offset.
	compiled, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "sum",
		Column:    "营收",
		GroupBy:   []string{"部门", "地区", "部门"},
		Filters: []TableFilter{
			{Column: "下单日期", Op: "gte", Value: "2026-01-01"},
			{Column: "下单日期", Op: "lte", Value: "2026-12-31 23:59:59"},
		},
		Desc:       true,
		Limit:      100, // capped at 50 for grouped queries
		Offset:     20,
		Confidence: 0.95,
	})
	if err != nil {
		t.Fatalf("compile grouped plan: %v", err)
	}
	wantFragments := []string{
		`SELECT "部门", "地区", SUM(` + numericSQL(`"营收"`) + `) AS metric_value, COUNT(*) AS row_count FROM t WHERE`,
		`TRY_CAST(CAST("下单日期" AS VARCHAR) AS DATE) >= CAST(? AS DATE)`,
		`TRY_CAST(CAST("下单日期" AS VARCHAR) AS TIMESTAMP) <= CAST(? AS TIMESTAMP)`,
		`GROUP BY "部门", "地区"`,
		`ORDER BY metric_value DESC NULLS LAST LIMIT ? OFFSET ?`,
	}
	for _, frag := range wantFragments {
		if !strings.Contains(compiled.SQL, frag) {
			t.Fatalf("grouped SQL missing %q:\n%s", frag, compiled.SQL)
		}
	}
	if compiled.Limit != 50 {
		t.Fatalf("grouped limit = %d, want capped at 50", compiled.Limit)
	}
	if len(compiled.WhereParams) != 2 || compiled.WhereParams[0] != "2026-01-01" || compiled.WhereParams[1] != "2026-12-31 23:59:59" {
		t.Fatalf("WhereParams = %#v", compiled.WhereParams)
	}
	if len(compiled.Params) != 4 || compiled.Params[2] != 50 || compiled.Params[3] != 20 {
		t.Fatalf("Params = %#v", compiled.Params)
	}

	// 2. Grouped COUNT with ASC ordering and no Column required.
	countGroup, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation:  "count",
		GroupBy:    []string{"部门"},
		Desc:       false,
		Limit:      15,
		Offset:     5,
		Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile grouped count: %v", err)
	}
	if !strings.Contains(countGroup.SQL, `COUNT(*) AS metric_value, COUNT(*) AS row_count`) ||
		!strings.Contains(countGroup.SQL, `ORDER BY metric_value ASC NULLS LAST LIMIT ? OFFSET ?`) {
		t.Fatalf("grouped count SQL = %s", countGroup.SQL)
	}

	// 3. Top with pagination offset.
	topPaged, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation:  "top",
		Column:     "营收",
		Desc:       true,
		Limit:      10,
		Offset:     30,
		Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile paged top: %v", err)
	}
	if !strings.Contains(topPaged.SQL, `LIMIT ? OFFSET ?`) || len(topPaged.Params) != 2 || topPaged.Params[0] != 10 || topPaged.Params[1] != 30 {
		t.Fatalf("topPaged = %+v", topPaged)
	}

	// 4. Reject invalid groupBy / offset / range filter values fail-closed.
	badPlans := []TableAskSQLPlan{
		{Operation: "top", Column: "营收", GroupBy: []string{"部门"}, Confidence: 0.9},
		{Operation: "sum", Column: "营收", GroupBy: []string{"部门", "地区", "下单日期"}, Confidence: 0.9},
		{Operation: "sum", Column: "营收", GroupBy: []string{"不存在"}, Confidence: 0.9},
		{Operation: "top", Column: "营收", Offset: -1, Confidence: 0.9},
		{Operation: "top", Column: "营收", Offset: 5001, Confidence: 0.9},
		{Operation: "sum", Column: "营收", Filters: []TableFilter{{Column: "下单日期", Op: "gte", Value: "2026-02-30"}}, Confidence: 0.9},
		{Operation: "sum", Column: "营收", Filters: []TableFilter{{Column: "下单日期", Op: "gte", Value: "not-a-date"}}, Confidence: 0.9},
	}
	for i, bad := range badPlans {
		if _, err := compileColumnarPlan(header, bad); err == nil {
			t.Fatalf("badPlans[%d] unexpectedly compiled: %+v", i, bad)
		}
	}
}

func TestColumnarNumericCleaningAndKeywordParamBudget(t *testing.T) {
	header := []string{"订单号", "客户", "金额"}

	// 1. Numeric range filters and aggregates clean currency/commas/percents via REGEXP_REPLACE.
	whereSQL, whereParams, err := columnarWhere(header, []TableFilter{
		{Column: "金额", Op: "gte", Value: "100"},
	})
	if err != nil {
		t.Fatalf("columnarWhere: %v", err)
	}
	if !strings.Contains(whereSQL, "REGEXP_REPLACE") || !strings.Contains(whereSQL, "TRY_CAST") || len(whereParams) != 1 {
		t.Fatalf("unexpected numeric range filter SQL: %q params=%v", whereSQL, whereParams)
	}

	// 2. lookupColumnar caps keyword tokens so len(filters) + 2*len(keywords) never exceeds maxTableSQLParams (32).
	service, reader := newTableSQLFixture(t, nil)
	filters := make([]TableFilter, 0, 26)
	for i := 0; i < 26; i++ {
		filters = append(filters, TableFilter{Column: "客户", Op: "ne", Value: "noise"})
	}
	// Rich question producing >8 tokens.
	question := "find alpha beta gamma delta epsilon zeta eta theta iota kappa lambda"
	res, err := service.AskTable(context.Background(), ownerPrincipal(), "kb-a", TableAskInput{
		Question: question,
		AssetID:  "asset-orders",
		Filters:  filters,
	})
	if err != nil {
		t.Fatalf("AskTable with 26 filters + many keywords must succeed within 32-param cap, got: %v", err)
	}
	if res.AssetID != "asset-orders" || len(reader.calls) == 0 {
		t.Fatalf("unexpected result: %+v calls=%d", res, len(reader.calls))
	}
	// Directly verify columnarKeywordClauseWithLimit respects exact cap.
	_, kwParams, _, scoreParams := columnarKeywordClauseWithLimit(header, question, 3)
	if len(kwParams) != 3 || len(scoreParams) != 3 {
		t.Fatalf("expected 3+3 keyword params, got %d+%d", len(kwParams), len(scoreParams))
	}
	w0, p0, o0, sp0 := columnarKeywordClauseWithLimit(header, question, 0)
	if w0 != "" || len(p0) != 0 || o0 != "" || len(sp0) != 0 {
		t.Fatalf("expected empty clause for maxTokens=0, got %q %v %q %v", w0, p0, o0, sp0)
	}
}

func TestLookupColumnarWideTableCTEAndBudgetTrim(t *testing.T) {
	question := "find alpha beta gamma delta epsilon zeta eta theta"

	// 1. 60-column wide sheet computes LOWER(concat_ws(...)) exactly once in CTE,
	//    keeping both lookup and count SQL well under maxTableSQLLength (8000).
	wide60 := make([]string, 60)
	for i := range wide60 {
		wide60[i] = "wide_business_metric_column_" + strings.Repeat("x", 12) + "_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26)))
	}
	plan60 := buildColumnarLookupPlan(wide60, question, "", nil, 8, 20)
	if plan60.ColumnCount != 60 {
		t.Fatalf("wide60 ColumnCount = %d, want 60", plan60.ColumnCount)
	}
	if plan60.SearchAlias != "__rag_search_text" {
		t.Fatalf("wide60 SearchAlias = %q, want __rag_search_text", plan60.SearchAlias)
	}
	if strings.Count(plan60.LookupSQL, "concat_ws(") != 1 || strings.Count(plan60.CountSQL, "concat_ws(") != 1 {
		t.Fatalf("concat_ws must be computed once in CTE:\nlookup=%s\ncount=%s", plan60.LookupSQL, plan60.CountSQL)
	}
	if !strings.HasPrefix(plan60.LookupSQL, "WITH __s AS (SELECT *, LOWER(concat_ws(' ', ") ||
		!strings.Contains(plan60.LookupSQL, "AS __rag_search_text FROM t) SELECT * EXCLUDE (__rag_search_text) FROM __s WHERE ") ||
		!strings.HasSuffix(plan60.LookupSQL, "DESC, __row_number LIMIT 20") {
		t.Fatalf("unexpected CTE lookup SQL shape:\n%s", plan60.LookupSQL)
	}
	if !strings.HasPrefix(plan60.CountSQL, "WITH __s AS (SELECT *, LOWER(concat_ws(' ', ") ||
		!strings.Contains(plan60.CountSQL, "SELECT COUNT(*) AS value FROM __s WHERE ") {
		t.Fatalf("unexpected CTE count SQL shape:\n%s", plan60.CountSQL)
	}
	if len(plan60.LookupSQL) > maxTableSQLLength || len(plan60.CountSQL) > maxTableSQLLength {
		t.Fatalf("wide60 SQL exceeded %d chars: lookup=%d count=%d", maxTableSQLLength, len(plan60.LookupSQL), len(plan60.CountSQL))
	}

	// 2. 150-column sheet caps concat_ws columns at 128.
	wide150 := make([]string, 150)
	for i := range wide150 {
		wide150[i] = "c" + string(rune('a'+(i%26))) + "_" + strings.Repeat("k", 2) + string(rune('0'+(i/100))) + string(rune('0'+((i/10)%10))) + string(rune('0'+(i%10)))
	}
	plan150 := buildColumnarLookupPlan(wide150, question, "", nil, 8, 20)
	if plan150.ColumnCount != maxColumnarConcatColumns {
		t.Fatalf("wide150 ColumnCount = %d, want capped at %d", plan150.ColumnCount, maxColumnarConcatColumns)
	}
	if len(plan150.LookupSQL) > maxTableSQLLength || len(plan150.CountSQL) > maxTableSQLLength {
		t.Fatalf("wide150 SQL exceeded %d chars: lookup=%d count=%d", maxTableSQLLength, len(plan150.LookupSQL), len(plan150.CountSQL))
	}

	// 3. Ultra-long column names budget-trim trailing columns so SQL stays <= maxTableSQLLength.
	longCols := make([]string, 128)
	for i := range longCols {
		longCols[i] = strings.Repeat("longheader", 10) + "_" + string(rune('0'+(i/100))) + string(rune('0'+((i/10)%10))) + string(rune('0'+(i%10)))
	}
	planLong := buildColumnarLookupPlan(longCols, question, "", nil, 8, 20)
	if planLong.ColumnCount <= 0 || planLong.ColumnCount >= 128 {
		t.Fatalf("expected budget trim between 1 and 127 columns, got %d", planLong.ColumnCount)
	}
	if len(planLong.LookupSQL) > maxTableSQLLength || len(planLong.CountSQL) > maxTableSQLLength {
		t.Fatalf("planLong SQL exceeded %d chars: lookup=%d count=%d", maxTableSQLLength, len(planLong.LookupSQL), len(planLong.CountSQL))
	}

	// 4. Colliding header column named "__rag_search_text" selects an unused alias.
	colliding := []string{"__rag_search_text", "__rag_search_text_2", "customer"}
	planCol := buildColumnarLookupPlan(colliding, "customer alpha", "", nil, 8, 10)
	if planCol.SearchAlias != "__rag_search_text_3" {
		t.Fatalf("SearchAlias = %q, want __rag_search_text_3", planCol.SearchAlias)
	}
	if !strings.Contains(planCol.LookupSQL, "AS __rag_search_text_3 FROM t)") {
		t.Fatalf("expected collision-free alias in SQL:\n%s", planCol.LookupSQL)
	}

	// 5. End-to-end AskTable lookupColumnar emits single-concat_ws CTE SQL for both lookup and count.
	service, reader := newTableSQLFixture(t, nil)
	if _, err := service.AskTable(context.Background(), ownerPrincipal(), "kb-a", TableAskInput{
		Question: "find 张三 订单",
		AssetID:  "asset-orders",
	}); err != nil {
		t.Fatalf("AskTable lookupColumnar: %v", err)
	}
	if len(reader.calls) != 2 {
		t.Fatalf("expected 2 columnar calls (lookup + count), got %d: %v", len(reader.calls), reader.calls)
	}
	for i, callSQL := range reader.calls {
		if !strings.HasPrefix(callSQL, "WITH __s AS (SELECT *, LOWER(concat_ws(' ', ") {
			t.Fatalf("call[%d] missing CTE prefix: %s", i, callSQL)
		}
		if strings.Count(callSQL, "concat_ws(") != 1 {
			t.Fatalf("call[%d] must invoke concat_ws once: %s", i, callSQL)
		}
	}
}

type bilingualSmallTableReader struct {
	calls []string
}

func (f *bilingualSmallTableReader) QueryTable(context.Context, TableMaterializeTarget, string, ColumnarTableQuery) (ColumnarTableResult, error) {
	return ColumnarTableResult{}, nil
}

func (f *bilingualSmallTableReader) RunTableSQL(_ context.Context, _ TableMaterializeTarget, _ string, query ColumnarSQLQuery) (ColumnarSQLResult, error) {
	f.calls = append(f.calls, query.SQL)
	cols := []TableSQLColumn{
		{Name: "region", Type: "VARCHAR"},
		{Name: "quarter", Type: "VARCHAR"},
		{Name: "revenue_usd", Type: "DOUBLE"},
		{Name: "__row_number", Type: "BIGINT"},
	}
	allRows := [][]any{
		{"APAC-SG", "2025-Q3", float64(120000), int64(2)},
		{"EU-Central", "2025-Q3", float64(98000), int64(3)},
		{"CN-East", "2025-Q3", float64(145000), int64(4)},
	}
	upper := strings.ToUpper(query.SQL)
	// Simulate keyword CTE matching zero rows for pure Chinese query over English CSV.
	if strings.Contains(upper, "__RAG_SEARCH_TEXT") {
		if strings.Contains(upper, "COUNT(*)") {
			return ColumnarSQLResult{
				Columns:      []TableSQLColumn{{Name: "value", Type: "BIGINT"}},
				Rows:         [][]any{{float64(0)}},
				RowCount:     1,
				ReturnedRows: 1,
			}, nil
		}
		return ColumnarSQLResult{Columns: cols, Rows: nil, RowCount: 0, ReturnedRows: 0}, nil
	}
	// Plain fallback query returns all rows from the small English CSV.
	return ColumnarSQLResult{Columns: cols, Rows: allRows, RowCount: len(allRows), ReturnedRows: len(allRows)}, nil
}

func TestBuildColumnarLookupPlanPrioritizesIdentifiersAndHeaderTokens(t *testing.T) {
	header := []string{"region", "quarter", "cost_rate", "sla_pct"}
	question := "请对比分析 2025-Q3 季度 CN-East、APAC-SG 和 EU-Central 的服务成本率与 region 达标情况"
	plan := buildColumnarLookupPlan(header, question, "", nil, 8, 20)

	// LookupArgs = countArgs (keywordParams) + scoreParams.
	paramStrs := make(map[string]bool)
	for _, arg := range plan.CountArgs {
		if s, ok := arg.(string); ok {
			paramStrs[s] = true
		}
	}
	for _, want := range []string{"%2025-q3%", "%cn-east%", "%apac-sg%", "%eu-central%"} {
		if !paramStrs[want] {
			t.Fatalf("buildColumnarLookupPlan dropped prioritized token %q under maxTokens=8; params=%v", want, plan.CountArgs)
		}
	}
	// Schema header word "region" must be demoted below data-value tokens when the 8-token budget is full.
	if paramStrs["%region%"] {
		t.Fatalf("header token %%region%% should be demoted behind data-value tokens under tight budget; params=%v", plan.CountArgs)
	}
	// When spare budget remains, header tokens still fill trailing slots.
	sparsePlan := buildColumnarLookupPlan(header, "2025-Q3 region", "", nil, 8, 20)
	sparseParams := make(map[string]bool)
	for _, arg := range sparsePlan.CountArgs {
		if s, ok := arg.(string); ok {
			sparseParams[s] = true
		}
	}
	if !sparseParams["%2025-q3%"] || !sparseParams["%region%"] {
		t.Fatalf("sparse query should retain identifier and trailing header token; params=%v", sparsePlan.CountArgs)
	}
}

func TestPrioritizeLookupTokensRetainsEntitiesAndDemotesHeaders(t *testing.T) {
	hasToken := func(tokens []string, target string) bool {
		for _, tok := range tokens {
			if tok == target {
				return true
			}
		}
		return false
	}

	t.Run("Chinese entity retained alongside underscored headers and identifier", func(t *testing.T) {
		header := []string{"customer_name", "region", "quarter", "cost_rate", "sla_pct", "order_id"}
		question := "请查询 2025-Q3 张三 customer_name cost_rate sla_pct order_id region"
		got := prioritizeLookupTokens(header, tableqa.Tokens(question), 8)
		for _, want := range []string{"2025-q3", "张三"} {
			if !hasToken(got, want) {
				t.Fatalf("expected %q retained in top-8 tokens, got %v", want, got)
			}
		}
		// Underscored column headers must NOT occupy identifier slots ahead of 张三.
		if idx := func(target string) int {
			for i, tok := range got {
				if tok == target {
					return i
				}
			}
			return -1
		}; idx("张三") < 0 || (idx("customer_name") >= 0 && idx("customer_name") < idx("张三")) || (idx("cost_rate") >= 0 && idx("cost_rate") < idx("张三")) {
			t.Fatalf("underscored headers outranked Chinese entity 张三: %v", got)
		}
	})

	t.Run("English entity Globex retained despite many underscored headers", func(t *testing.T) {
		header := []string{"customer_name", "region", "quarter", "cost_rate", "sla_pct", "order_id", "status", "unit_price"}
		question := "show customer_name Globex cost_rate sla_pct region quarter status unit_price order_id for 2025-Q3"
		got := prioritizeLookupTokens(header, tableqa.Tokens(question), 8)
		for _, want := range []string{"2025-q3", "globex"} {
			if !hasToken(got, want) {
				t.Fatalf("expected %q retained in top-8 tokens, got %v", want, got)
			}
		}
	})

	t.Run("Bilingual Globex query retains Globex and hyphenated identifiers", func(t *testing.T) {
		header := []string{"customer_name", "region", "quarter", "cost_rate", "sla_pct"}
		question := "请查询 2025-Q3 季度 Globex 在 CN-East 的 customer_name cost_rate 和 sla_pct 明细"
		got := prioritizeLookupTokens(header, tableqa.Tokens(question), 8)
		for _, want := range []string{"2025-q3", "cn-east", "globex"} {
			if !hasToken(got, want) {
				t.Fatalf("expected %q retained in top-8 tokens, got %v", want, got)
			}
		}
	})

	t.Run("2-char non-segment tokens are not misclassified as headers", func(t *testing.T) {
		header := []string{"region", "status", "customer_name"}
		// "on" is a substring of "region" and "us" is a substring of "status",
		// but neither is an exact header or underscore/word segment.
		tokens := []string{"region", "status", "customer_name", "on", "us"}
		got := prioritizeLookupTokens(header, tokens, 2)
		if len(got) != 2 || !hasToken(got, "on") || !hasToken(got, "us") {
			t.Fatalf("expected non-header tokens [on us] to outrank headers, got %v", got)
		}
	})
}

func TestLookupColumnarSmallTableBilingualFallback(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	// Small 3-row English CSV (RowCount <= default limit 20).
	seedColumnarAsset(t, db, "asset-small-en", "Metrics", []string{"region", "quarter", "revenue_usd"}, 3)
	// Large 300-row English CSV (RowCount > default limit 20) must NOT trigger small-table dump.
	seedColumnarAsset(t, db, "asset-large-en", "MetricsLarge", []string{"region", "quarter", "revenue_usd"}, 300)

	reader := &bilingualSmallTableReader{}
	service.SetTablehouse(reader)
	ctx := context.Background()

	smallRes, err := service.AskTable(ctx, ownerPrincipal(), "kb-a", TableAskInput{
		Question: "各区域本季度营收明细在哪里",
		AssetID:  "asset-small-en",
	})
	if err != nil {
		t.Fatalf("small bilingual AskTable: %v", err)
	}
	if len(smallRes.Rows) != 3 || smallRes.MatchedRows != 3 {
		t.Fatalf("expected small-table fallback to return all 3 rows, got rows=%d matched=%d notes=%v", len(smallRes.Rows), smallRes.MatchedRows, smallRes.Notes)
	}
	if smallRes.Rows[0].Cells["region"] != "APAC-SG" || smallRes.Rows[1].Cells["region"] != "EU-Central" {
		t.Fatalf("unexpected fallback rows: %+v", smallRes.Rows)
	}
	joinedNotes := strings.Join(smallRes.Notes, " | ")
	if !strings.Contains(joinedNotes, "small table") {
		t.Fatalf("expected clear small-table fallback note, got %v", smallRes.Notes)
	}

	largeRes, err := service.AskTable(ctx, ownerPrincipal(), "kb-a", TableAskInput{
		Question: "各区域本季度营收明细在哪里",
		AssetID:  "asset-large-en",
	})
	if err != nil {
		t.Fatalf("large bilingual AskTable: %v", err)
	}
	if len(largeRes.Rows) != 0 || largeRes.MatchedRows != 0 {
		t.Fatalf("large table must not trigger small-table full dump, got rows=%d matched=%d", len(largeRes.Rows), largeRes.MatchedRows)
	}
}

type emptyPlainTableReader struct {
	calls []string
}

func (f *emptyPlainTableReader) QueryTable(context.Context, TableMaterializeTarget, string, ColumnarTableQuery) (ColumnarTableResult, error) {
	return ColumnarTableResult{}, nil
}

func (f *emptyPlainTableReader) RunTableSQL(_ context.Context, _ TableMaterializeTarget, _ string, query ColumnarSQLQuery) (ColumnarSQLResult, error) {
	f.calls = append(f.calls, query.SQL)
	upper := strings.ToUpper(query.SQL)
	if strings.Contains(upper, "COUNT(*)") {
		return ColumnarSQLResult{
			Columns:      []TableSQLColumn{{Name: "value", Type: "BIGINT"}},
			Rows:         [][]any{{float64(0)}},
			RowCount:     1,
			ReturnedRows: 1,
		}, nil
	}
	return ColumnarSQLResult{
		Columns: []TableSQLColumn{
			{Name: "region", Type: "VARCHAR"},
			{Name: "quarter", Type: "VARCHAR"},
			{Name: "revenue_usd", Type: "DOUBLE"},
			{Name: "__row_number", Type: "BIGINT"},
		},
		Rows:         nil,
		RowCount:     0,
		ReturnedRows: 0,
	}, nil
}

func TestLookupColumnarLargeSampledParquetAndPlainSourceReuse(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()

	// 1. Sampled 50,000-row Parquet table (RowCount=10 sample, TotalRows=50000) MUST NOT trigger small-table fallback.
	seedColumnarAsset(t, db, "asset-sampled-50k", "Sampled50K", []string{"region", "quarter", "revenue_usd"}, 10)
	if err := db.Table("table_assets").Where("id = ?", "asset-sampled-50k").Updates(map[string]any{
		"total_rows":        50000,
		"materialized_rows": 50000,
		"truncated":         false,
	}).Error; err != nil {
		t.Fatalf("update sampled asset: %v", err)
	}

	// 2. Truncated small asset (RowCount=5, TotalRows=5, Truncated=true) MUST NOT trigger small-table fallback.
	seedColumnarAsset(t, db, "asset-truncated", "TruncatedSmall", []string{"region", "quarter", "revenue_usd"}, 5)
	if err := db.Table("table_assets").Where("id = ?", "asset-truncated").Updates(map[string]any{
		"total_rows":        5,
		"materialized_rows": 5,
		"truncated":         true,
	}).Error; err != nil {
		t.Fatalf("update truncated asset: %v", err)
	}

	// 3. Large materialized rows only (RowCount=5, TotalRows=0, MaterializedRows=10000) MUST NOT trigger fallback.
	seedColumnarAsset(t, db, "asset-mat-large", "MatLarge", []string{"region", "quarter", "revenue_usd"}, 5)
	if err := db.Table("table_assets").Where("id = ?", "asset-mat-large").Updates(map[string]any{
		"total_rows":        0,
		"materialized_rows": 10000,
		"truncated":         false,
	}).Error; err != nil {
		t.Fatalf("update materialized-large asset: %v", err)
	}

	reader := &bilingualSmallTableReader{}
	service.SetTablehouse(reader)

	for _, assetID := range []string{"asset-sampled-50k", "asset-truncated", "asset-mat-large"} {
		reader.calls = nil
		res, err := service.AskTable(ctx, ownerPrincipal(), "kb-a", TableAskInput{
			Question: "各区域本季度营收明细在哪里",
			AssetID:  assetID,
		})
		if err != nil {
			t.Fatalf("AskTable(%s): %v", assetID, err)
		}
		if len(res.Rows) != 0 || res.MatchedRows != 0 {
			t.Fatalf("%s must not trigger small-table fallback, got rows=%d matched=%d notes=%v", assetID, len(res.Rows), res.MatchedRows, res.Notes)
		}
		// Only keyword lookup + count (2 calls), no 3rd fallback sample query.
		if len(reader.calls) != 2 {
			t.Fatalf("%s expected 2 calls without fallback round-trip, got %d: %v", assetID, len(reader.calls), reader.calls)
		}
	}

	// 4. Genuine small table with SourceTable == "t" (no keyword tokens, e.g. single-char question)
	//    reuses rows directly WITHOUT a redundant 3rd columnarSampleRows round-trip (both non-empty and empty).
	seedColumnarAsset(t, db, "asset-small-plain", "SmallPlain", []string{"region", "quarter", "revenue_usd"}, 3)
	reader.calls = nil
	resNonEmpty, err := service.AskTable(ctx, ownerPrincipal(), "kb-a", TableAskInput{
		Question: "?",
		AssetID:  "asset-small-plain",
	})
	if err != nil {
		t.Fatalf("AskTable plain non-empty: %v", err)
	}
	if len(resNonEmpty.Rows) != 3 || resNonEmpty.MatchedRows != 3 {
		t.Fatalf("expected 3 reused rows, got %d (matched=%d)", len(resNonEmpty.Rows), resNonEmpty.MatchedRows)
	}
	if len(reader.calls) != 2 {
		t.Fatalf("plain SourceTable==t non-empty must issue exactly 2 calls (lookup + count), got %d: %v", len(reader.calls), reader.calls)
	}

	emptyReader := &emptyPlainTableReader{}
	service.SetTablehouse(emptyReader)
	resEmpty, err := service.AskTable(ctx, ownerPrincipal(), "kb-a", TableAskInput{
		Question: "?",
		AssetID:  "asset-small-plain",
		Filters:  []TableFilter{{Column: "region", Op: "eq", Value: "NO_SUCH_REGION"}},
	})
	if err != nil {
		t.Fatalf("AskTable plain empty: %v", err)
	}
	if len(resEmpty.Rows) != 0 || resEmpty.MatchedRows != 0 {
		t.Fatalf("expected 0 rows on unmatched filter, got %d", len(resEmpty.Rows))
	}
	if len(emptyReader.calls) != 2 {
		t.Fatalf("plain SourceTable==t empty must NOT issue a redundant 3rd columnarSampleRows round-trip, got %d calls: %v", len(emptyReader.calls), emptyReader.calls)
	}
}
