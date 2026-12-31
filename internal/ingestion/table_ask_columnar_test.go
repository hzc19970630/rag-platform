package ingestion

import (
	"context"
	"strings"
	"testing"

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
