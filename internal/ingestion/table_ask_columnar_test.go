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
	if !strings.Contains(compiled.SQL, `SUM(TRY_CAST("数量" AS DOUBLE))`) || !strings.Contains(compiled.SQL, `CAST("客户" AS VARCHAR) = ?`) {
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
	if !strings.Contains(sumPlan.SQL, `SUM(TRY_CAST("金额" AS DOUBLE))`) {
		t.Fatalf("sum sql = %s", sumPlan.SQL)
	}

	// Duplicate second column resolves by SQL name.
	dupPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "sum", Column: "金额_2", Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile duplicate column: %v", err)
	}
	if !strings.Contains(dupPlan.SQL, `SUM(TRY_CAST("金额_2" AS DOUBLE))`) {
		t.Fatalf("dup sql = %s", dupPlan.SQL)
	}

	// Reserved __row_number header resolves via raw header position -> __row_number_2.
	reservedPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "max", Column: "__row_number", Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile reserved header column: %v", err)
	}
	if !strings.Contains(reservedPlan.SQL, `MAX(TRY_CAST("__row_number_2" AS DOUBLE))`) {
		t.Fatalf("reserved sql = %s", reservedPlan.SQL)
	}

	// OpTop resolves whitespace OrderBy cleanly instead of silently dropping it.
	topPlan, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "top", Column: " 金额 ", OrderBy: " 排名 ", Desc: true, Limit: 5, Confidence: 0.9,
	})
	if err != nil {
		t.Fatalf("compile top with whitespace orderBy: %v", err)
	}
	if !strings.Contains(topPlan.SQL, `ORDER BY TRY_CAST("排名" AS DOUBLE) DESC`) {
		t.Fatalf("top sql dropped OrderBy: %s", topPlan.SQL)
	}

	// Unknown OrderBy returns an explicit error instead of silently falling back to plan.Column.
	if _, err := compileColumnarPlan(header, TableAskSQLPlan{
		Operation: "top", Column: " 金额 ", OrderBy: "不存在列", Desc: true, Limit: 5, Confidence: 0.9,
	}); err == nil {
		t.Fatal("unknown OrderBy must fail instead of silently dropping")
	}
}
