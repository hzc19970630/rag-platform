package tableqa

import (
	"context"
	"testing"
)

func TestClassifyRoutes(t *testing.T) {
	cases := []struct {
		question  string
		route     string
		operation string
		column    string
		topN      int
		desc      bool
	}{
		{"这张表有哪些列", RouteExplain, "", "", 0, false},
		{"介绍一下这张表", RouteExplain, "", "", 0, false},
		{"各产品的数量总和是多少", RouteAggregate, OpSum, "数量", 0, false},
		{"金额最高的前5个订单", RouteAggregate, OpTop, "金额", 5, true},
		{"最低的3条记录", RouteAggregate, OpTop, "", 3, false},
		{"数量最多的前十个", RouteAggregate, OpTop, "数量", 10, true},
		{"一共有多少行", RouteAggregate, OpCount, "", 0, false},
		{"客户A的订单在哪里", RouteLookup, OpRows, "", 0, false},
		{"帮我找一下编号 A-100 的记录", RouteLookup, OpRows, "", 0, false},
		{"top 10 amount", RouteAggregate, OpTop, "amount", 10, true},
	}
	for _, testCase := range cases {
		header := []string{"订单号", "客户", "数量", "金额", "amount"}
		result := Resolve(testCase.question, header)
		if result.Route != testCase.route || result.Operation != testCase.operation {
			t.Fatalf("%q route = %s/%s, want %s/%s (%v)", testCase.question, result.Route, result.Operation, testCase.route, testCase.operation, result.MatchedRules)
		}
		if result.Column != testCase.column {
			t.Fatalf("%q column = %q, want %q (%v)", testCase.question, result.Column, testCase.column, result.MatchedRules)
		}
		if result.TopN != testCase.topN || result.Desc != testCase.desc {
			t.Fatalf("%q topN/desc = %d/%t, want %d/%t (%v)", testCase.question, result.TopN, result.Desc, testCase.topN, testCase.desc, result.MatchedRules)
		}
	}
}

func TestResolveNeedsColumn(t *testing.T) {
	result := Resolve("总金额是多少", []string{"订单号", "客户"})
	if result.Route != RouteAggregate || result.Operation != OpSum {
		t.Fatalf("result = %+v", result)
	}
	if !result.NeedsColumn {
		t.Fatalf("expected NeedsColumn when the question names no header column: %+v", result)
	}
	count := Resolve("一共有多少行", []string{"订单号"})
	if count.NeedsColumn {
		t.Fatalf("count does not need a column: %+v", count)
	}
}

func TestMatchColumnsPrefersLongestAlias(t *testing.T) {
	columns := MatchColumns("请给出总金额最高的行", []string{"金额（元）", "金额", "数量"})
	if len(columns) != 2 || columns[0] != "金额（元）" || columns[1] != "金额" {
		t.Fatalf("columns = %v", columns)
	}
	if Chinese := MatchColumns("ID是什么", []string{"id", "名称"}); len(Chinese) != 0 {
		t.Fatalf("short ascii aliases must not match: %v", Chinese)
	}
}

func TestTokensKeepLookupTerms(t *testing.T) {
	tokens := Tokens("客户的订单在哪里")
	set := map[string]bool{}
	for _, token := range tokens {
		set[token] = true
	}
	for _, want := range []string{"客户", "订单"} {
		if !set[want] {
			t.Fatalf("tokens %v missing %q", tokens, want)
		}
	}
	if set["的"] {
		t.Fatalf("stop runes leaked into tokens: %v", tokens)
	}
}

func TestTokensPreserveHyphenatedIdentifiersAndOrderBeforeCJK(t *testing.T) {
	question := "请对比分析 2025-Q3 季度 CN-East、APAC-SG 和 EU-Central 区域的服务成本率与可靠性达标表现"
	tokens := Tokens(question)

	// 1. All hyphenated identifiers are preserved intact in lowercase AND appear within the first 8 tokens!
	top8 := map[string]bool{}
	for i := 0; i < len(tokens) && i < 8; i++ {
		top8[tokens[i]] = true
	}
	for _, want := range []string{"2025-q3", "cn-east", "apac-sg", "eu-central"} {
		if !top8[want] {
			t.Fatalf("identifier %q missing from top-8 tokens (got %v)", want, tokens)
		}
	}

	// 2. Component parts are also available alongside whole tokens.
	all := map[string]bool{}
	for _, tok := range tokens {
		all[tok] = true
	}
	for _, part := range []string{"2025", "q3", "cn", "east", "apac", "sg", "eu", "central"} {
		if !all[part] {
			t.Fatalf("component part %q missing from tokens %v", part, tokens)
		}
	}

	// 3. Every alphanumeric/code token precedes the first CJK n-gram.
	seenCJK := false
	for _, tok := range tokens {
		isCJK := containsHan([]rune(tok))
		if isCJK {
			seenCJK = true
		} else if seenCJK {
			t.Fatalf("alphanumeric token %q appeared after CJK n-grams in %v", tok, tokens)
		}
	}
	if !seenCJK {
		t.Fatalf("expected CJK n-grams to remain present after alphanumeric tokens: %v", tokens)
	}
}

func TestParseNumber(t *testing.T) {
	cases := map[string]float64{
		"1,234.5":   1234.5,
		"￥2,000":    2000,
		"€1,234.50": 1234.5,
		"£500":      500,
		"(€250.25)": -250.25,
		"-£99.5":    -99.5,
		"€ 100":     100,
		"(300)":     -300,
		"12%":       12,
		" 42 元":     42,
	}
	for raw, want := range cases {
		value, ok := ParseNumber(raw)
		if !ok || value != want {
			t.Fatalf("ParseNumber(%q) = %v/%t, want %v", raw, value, ok, want)
		}
	}
	for _, raw := range []string{"", "-", "N/A", "abc"} {
		if _, ok := ParseNumber(raw); ok {
			t.Fatalf("ParseNumber(%q) must fail", raw)
		}
	}
}

func TestClassifyWithFallback(t *testing.T) {
	called := 0
	fallback := func(context.Context, string) (Classification, error) {
		called++
		return Classification{Route: RouteAggregate, Operation: OpCount, Confidence: 0.7}, nil
	}
	known := ClassifyWithFallback(context.Background(), "这张表有哪些列", fallback)
	if called != 0 || known.Fallback {
		t.Fatalf("high-confidence rules must not call the fallback: %+v", known)
	}
	unknown := ClassifyWithFallback(context.Background(), "嗯嗯", fallback)
	if called != 1 || !unknown.Fallback || unknown.Route != RouteAggregate {
		t.Fatalf("low-confidence question should use the fallback: %+v", unknown)
	}
	failing := ClassifyWithFallback(context.Background(), "嗯嗯", func(context.Context, string) (Classification, error) {
		return Classification{}, context.Canceled
	})
	if failing.Route != RouteLookup || failing.Fallback {
		t.Fatalf("a failing fallback must keep the rule decision: %+v", failing)
	}
}

func TestShouldForceToolAndHasTableSignalAvoidProseOverTrigger(t *testing.T) {
	proseQueries := []string{
		"who owns the incident response runbook?",
		"when was the security policy updated?",
		"where are backups stored?",
		"which services use Redis?",
		"list the supported deployment architectures",
		"show the onboarding checklist",
		"find the escalation contact",
		"谁负责审批变更单？",
		"发布流程在哪里查看？",
		"哪个团队维护网关？",
		"是否支持离线部署？",
		"有没有容灾演练手册？",
		"SLA 目标是多少？",
	}
	for _, q := range proseQueries {
		if ShouldForceTool(q) {
			t.Fatalf("prose query %q must not force tool_choice=required", q)
		}
		if HasTableSignal(q) {
			t.Fatalf("prose query %q must not trigger table signal", q)
		}
	}

	forcedQueries := []string{
		"各产品的数量总和是多少",
		"金额最高的前5个订单",
		"一共有多少行",
		"top 10 amount",
		"这张表有哪些列",
		"show rows in the table for customer A",
		"帮我找一下表格中编号 A-100 的记录",
		"average revenue per quarter",
	}
	for _, q := range forcedQueries {
		if !ShouldForceTool(q) {
			t.Fatalf("tabular/aggregate query %q should force tool_choice=required", q)
		}
		if !HasTableSignal(q) {
			t.Fatalf("tabular/aggregate query %q should have table signal", q)
		}
	}
}

func TestAggregateAndTopPrecedenceOverMeaning(t *testing.T) {
	header := []string{"product", "revenue", "price", "quantity", "销售额", "金额", "单价", "库存"}
	cases := []struct {
		question  string
		route     string
		operation string
		column    string
		topN      int
		desc      bool
	}{
		// English "What is / What's" aggregate & top queries must NOT fall into RouteExplain.
		{"What is the total revenue?", RouteAggregate, OpSum, "revenue", 0, false},
		{"What's the sum of price?", RouteAggregate, OpSum, "price", 0, false},
		{"What is the average price?", RouteAggregate, OpAvg, "price", 0, false},
		{"What is the maximum revenue?", RouteAggregate, OpMax, "revenue", 0, false},
		{"What is the minimum quantity?", RouteAggregate, OpMin, "quantity", 0, false},
		{"What is the count of rows?", RouteAggregate, OpCount, "", 0, false},
		{"What is the number of records?", RouteAggregate, OpCount, "", 0, false},
		{"What is the top 5 revenue?", RouteAggregate, OpTop, "revenue", 5, true},
		{"Explain the highest revenue value", RouteAggregate, OpMax, "revenue", 0, false},

		// Chinese "是什么" aggregate & top queries must route to aggregate/top.
		{"总销售额是什么？", RouteAggregate, OpSum, "销售额", 0, false},
		{"销售额总和是什么？", RouteAggregate, OpSum, "销售额", 0, false},
		{"总金额是什么", RouteAggregate, OpSum, "金额", 0, false},
		{"平均单价是什么？", RouteAggregate, OpAvg, "单价", 0, false},
		{"最高销售额是什么？", RouteAggregate, OpMax, "销售额", 0, false},
		{"最低库存是什么？", RouteAggregate, OpMin, "库存", 0, false},
		{"总共有多少行是什么情况", RouteAggregate, OpCount, "", 0, false},
		{"销售额最高的前3名是什么？", RouteAggregate, OpTop, "销售额", 3, true},
		{"库存最低的前5个是什么？", RouteAggregate, OpTop, "库存", 5, false},

		// Pure meaning/schema queries without aggregate cues still route to RouteExplain.
		{"这张表是什么？", RouteExplain, "", "", 0, false},
		{"What is this table about?", RouteExplain, "", "", 0, false},
		{"What are the columns of this table?", RouteExplain, "", "", 0, false},
		{"Explain the meaning of this dataset", RouteExplain, "", "", 0, false},
	}
	for _, tc := range cases {
		res := Resolve(tc.question, header)
		if res.Route != tc.route || res.Operation != tc.operation {
			t.Fatalf("%q => route=%s op=%s (rules=%v), want route=%s op=%s",
				tc.question, res.Route, res.Operation, res.MatchedRules, tc.route, tc.operation)
		}
		if tc.column != "" && res.Column != tc.column {
			t.Fatalf("%q => column=%q, want %q", tc.question, res.Column, tc.column)
		}
		if tc.topN > 0 && (res.TopN != tc.topN || res.Desc != tc.desc) {
			t.Fatalf("%q => topN=%d desc=%t, want topN=%d desc=%t", tc.question, res.TopN, res.Desc, tc.topN, tc.desc)
		}
	}
}
