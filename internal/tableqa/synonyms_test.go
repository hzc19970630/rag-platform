package tableqa

import (
	"slices"
	"testing"
)

func TestMatchColumnsBilingualSynonymsCNToEN(t *testing.T) {
	header := []string{"id", "department", "revenue", "cost", "profit", "order_date", "notes"}
	cols := MatchColumns("2026年各部门营收", header)
	if !slices.Contains(cols, "revenue") || !slices.Contains(cols, "department") {
		t.Fatalf("expected revenue and department for 2026年各部门营收, got %v", cols)
	}
	for _, unwanted := range []string{"id", "cost", "profit", "order_date", "notes"} {
		if slices.Contains(cols, unwanted) {
			t.Fatalf("unexpected column %q matched in %v", unwanted, cols)
		}
	}

	// Same Chinese question against Chinese synonym column headers.
	cnHeader := []string{"编号", "所属部门", "营业收入", "备注"}
	cnCols := MatchColumns("2026年各部门营收", cnHeader)
	if !slices.Contains(cnCols, "营业收入") || !slices.Contains(cnCols, "所属部门") {
		t.Fatalf("expected 营业收入 and 所属部门, got %v", cnCols)
	}
	if slices.Contains(cnCols, "备注") || slices.Contains(cnCols, "编号") {
		t.Fatalf("unexpected columns matched: %v", cnCols)
	}
}

func TestMatchColumnsBilingualSynonymsENToCN(t *testing.T) {
	cases := []struct {
		question string
		header   []string
		want     string
	}{
		{"total revenue by department", []string{"编号", "营业收入", "备注"}, "营业收入"},
		{"average unit_price", []string{"品名", "单价", "状态"}, "单价"},
		{"sum of cost and expense", []string{"日期", "成本", "客户"}, "成本"},
		{"highest net_income", []string{"利润", "地区", "负责人"}, "利润"},
		{"top 5 qty", []string{"数量", "状态", "备注"}, "数量"},
		{"filter by region", []string{"产品", "地区", "单价"}, "地区"},
		{"group by customer", []string{"客户", "日期", "金额"}, "客户"},
		{"sales by product", []string{"商品", "负责人", "比率"}, "商品"},
		{"orders by status", []string{"状态", "城市", "费用"}, "状态"},
		{"deals by owner", []string{"负责人", "金额", "时间"}, "负责人"},
		{"highest growth_rate", []string{"增长率", "部门", "客户"}, "增长率"},
		{"revenue by month", []string{"月份", "备注", "状态"}, "月份"},
		{"total amount", []string{"金额", "客户", "地区"}, "金额"},
	}
	for _, tc := range cases {
		cols := MatchColumns(tc.question, tc.header)
		if !slices.Contains(cols, tc.want) {
			t.Fatalf("%q against %v: got %v, want %q", tc.question, tc.header, cols, tc.want)
		}
	}
}

func TestMatchColumnsScoringHierarchyExactOverSynonymOverSimilarity(t *testing.T) {
	header := []string{"销售明细", "sales_amount", "营业收入", "营收"}
	scored := MatchColumnsWithScores("各部门营收情况", header)
	if len(scored) < 3 {
		t.Fatalf("expected at least 3 matches, got %+v", scored)
	}
	// Exact match "营收" must rank strictly above synonym matches ("营业收入", "sales_amount").
	if scored[0].Column != "营收" || scored[0].Tier != MatchTierExact {
		t.Fatalf("top match = %+v, want exact match on 营收", scored[0])
	}
	// Synonym match ("营业收入" is a full synonym term; "sales_amount" is compound).
	synIdx := -1
	simIdx := -1
	for i, m := range scored {
		if m.Column == "营业收入" {
			if m.Tier != MatchTierSynonym {
				t.Fatalf("营业收入 tier = %s, want synonym", m.Tier)
			}
			synIdx = i
		}
		if m.Column == "sales_amount" && m.Tier != MatchTierSynonym {
			t.Fatalf("sales_amount tier = %s, want synonym", m.Tier)
		}
	}
	if synIdx <= 0 {
		t.Fatalf("expected synonym match after exact match: %+v", scored)
	}

	// Verify exact > synonym > CJK bigram similarity in one query.
	mixedHeader := []string{"满意度评分", "profit", "毛利"}
	mixed := MatchColumnsWithScores("毛利与客户满意度", mixedHeader)
	for i, m := range mixed {
		if m.Column == "满意度评分" {
			simIdx = i
		}
	}
	if len(mixed) != 3 {
		t.Fatalf("mixed matches = %+v, want 3", mixed)
	}
	if mixed[0].Column != "毛利" || mixed[0].Tier != MatchTierExact {
		t.Fatalf("first = %+v, want exact 毛利", mixed[0])
	}
	if mixed[1].Column != "profit" || mixed[1].Tier != MatchTierSynonym {
		t.Fatalf("second = %+v, want synonym profit", mixed[1])
	}
	if simIdx != 2 || mixed[2].Tier != MatchTierSimilarity {
		t.Fatalf("third = %+v, want similarity 满意度评分", mixed[2])
	}
	if !(mixed[0].Score > mixed[1].Score && mixed[1].Score > mixed[2].Score) {
		t.Fatalf("scores not strictly ordered: %+v", mixed)
	}
}

func TestMatchColumnsNormalizedTokensAndCamelCase(t *testing.T) {
	// Plural & camelCase ASCII matching for domain words outside the ontology.
	cols := MatchColumns("total shipments by warehouse", []string{"shipmentId", "warehouseCode", "remarks"})
	if !slices.Contains(cols, "shipmentId") || !slices.Contains(cols, "warehouseCode") {
		t.Fatalf("expected shipmentId and warehouseCode, got %v", cols)
	}
	if slices.Contains(cols, "remarks") {
		t.Fatalf("remarks must not match: %v", cols)
	}

	// Word-boundary safety: "update" must NOT trigger "date", "generate" must NOT trigger "rate".
	noFalse := MatchColumns("update generate report", []string{"order_date", "growth_rate", "salesperson"})
	if len(noFalse) != 0 {
		t.Fatalf("expected no false-positive substring matches, got %v", noFalse)
	}

	// Resolve binds bilingual column cleanly.
	resolved := Resolve("2026年营收总和是多少", []string{"department", "revenue", "created_at"})
	if resolved.Route != RouteAggregate || resolved.Operation != OpSum || resolved.Column != "revenue" || resolved.NeedsColumn {
		t.Fatalf("Resolve bilingual sum = %+v", resolved)
	}
}

func TestMatchColumnsEmptyAndNegativeCases(t *testing.T) {
	if got := MatchColumns("", []string{"revenue"}); len(got) != 0 {
		t.Fatalf("empty question must match nothing: %v", got)
	}
	if got := MatchColumns("revenue", nil); len(got) != 0 {
		t.Fatalf("empty header must match nothing: %v", got)
	}
	if got := MatchColumns("总和是多少", []string{"订单号", "数量"}); len(got) != 0 {
		t.Fatalf("generic aggregate without column must match nothing: %v", got)
	}
	if got := MatchColumns("ID是什么", []string{"id", "名称"}); len(got) != 0 {
		t.Fatalf("short ASCII id must match nothing: %v", got)
	}
}
