package ingestion

import (
	"strings"
	"testing"
)

func TestEstimateTokensMixedCJKAndLatin(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("empty EstimateTokens = %d, want 0", got)
	}
	if got := EstimateTokens("   \t\n  "); got != 0 {
		t.Fatalf("whitespace EstimateTokens = %d, want 0", got)
	}

	// Pure Latin words (~1.3 tokens/word).
	en := EstimateTokens("The quick brown fox jumps over the lazy dog.")
	if en < 10 || en > 16 {
		t.Fatalf("English 9-word sentence EstimateTokens = %d, expected in [10, 16]", en)
	}

	// Pure CJK ideographs (~1.5 tokens/rune).
	zh := EstimateTokens("企业知识库平台检索能力")
	if zh < 14 || zh > 20 {
		t.Fatalf("CJK 11-rune string EstimateTokens = %d, expected in [14, 20]", zh)
	}

	// Mixed CJK + Latin + digits + punctuation + code symbols.
	mixed := EstimateTokens("PostgreSQL 数据库 2025-Q3 HTTP [503] slots[12]")
	if mixed < 14 || mixed > 28 {
		t.Fatalf("mixed string EstimateTokens = %d, expected in [14, 28]", mixed)
	}

	// Long code identifier (> 12 chars) scales proportionally instead of 1.3.
	longID := EstimateTokens("veryLongCamelCaseIdentifierNameForTestingTokenScaling")
	if longID < 12 {
		t.Fatalf("long identifier EstimateTokens = %d, expected >= 12", longID)
	}

	// Monotonicity: appending non-whitespace content never decreases estimate.
	samples := []string{"a", "alpha", "alpha 数据库", "alpha 数据库 123456", "alpha 数据库 123456 () {}"}
	prev := 0
	for _, s := range samples {
		cur := EstimateTokens(s)
		if cur < prev {
			t.Fatalf("EstimateTokens decreased on %q: %d < %d", s, cur, prev)
		}
		prev = cur
	}
}

func TestTokenAwareChunkerDefaultsAndOptions(t *testing.T) {
	def := NewTokenAwareChunker(TokenAwareChunkerOptions{})
	if def.TargetTokens() != defaultTargetTokens || def.ChunkSize() != defaultTargetTokens*2 {
		t.Fatalf("unexpected defaults: tokens=%d size=%d", def.TargetTokens(), def.ChunkSize())
	}
	if def.Strategy() != StrategyTokenAware {
		t.Fatalf("default strategy = %q, want %q", def.Strategy(), StrategyTokenAware)
	}

	derived := NewTokenAwareChunker(TokenAwareChunkerOptions{
		ChunkSize:    600,
		OverlapRunes: 100,
		MinRunes:     80,
		Strategy:     "hierarchical",
	})
	if derived.TargetTokens() != 300 || derived.ChunkSize() != 600 {
		t.Fatalf("derived budget = (%d, %d), want (300, 600)", derived.TargetTokens(), derived.ChunkSize())
	}
	if derived.overlapTokens != 50 || derived.minTokens != 40 {
		t.Fatalf("derived overlap/min = (%d, %d), want (50, 40)", derived.overlapTokens, derived.minTokens)
	}
	if derived.Strategy() != StrategyHierarchical {
		t.Fatalf("strategy = %q, want %q", derived.Strategy(), StrategyHierarchical)
	}

	// Invalid overlap/min values clamp cleanly to 0.
	clamped := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens:  40,
		OverlapTokens: 40,
		MinTokens:     50,
	})
	if clamped.overlapTokens != 0 || clamped.minTokens != 0 {
		t.Fatalf("expected clamped overlap/min to be 0, got (%d, %d)", clamped.overlapTokens, clamped.minTokens)
	}

	if parts := def.Split("   \n\t "); parts != nil {
		t.Fatalf("blank input must return nil, got %+v", parts)
	}
	if parts := def.SplitBlock(DocumentBlock{Text: "  "}); parts != nil {
		t.Fatalf("blank block must return nil, got %+v", parts)
	}
}

func TestTokenAwareChunkerPreservesFencedCodeBlockIntact(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens:  60,
		OverlapTokens: 8,
	})
	codeBlock := "```go\nfunc handleProbe(status int) string {\n\tif status == 503 {\n\t\treturn \"DEGRADE\"\n\t}\n\treturn \"OK\"\n}\n```"
	doc := strings.Repeat("Operational runbook introduction sentence for gateway monitoring. ", 3) +
		"\n\n" + codeBlock + "\n\n" +
		strings.Repeat("Post-code verification steps and escalation runbook notes. ", 3)

	parts := chunker.Split(doc)
	if len(parts) < 2 {
		t.Fatalf("expected multiple chunks, got %d: %+v", len(parts), parts)
	}
	foundIntact := false
	for _, part := range parts {
		if strings.Contains(part, codeBlock) {
			foundIntact = true
		}
		// Never split mid-fence: every opening fence must have a closing fence.
		if strings.Count(part, "```")%2 != 0 {
			t.Fatalf("unbalanced code fence in chunk:\n%s", part)
		}
	}
	if !foundIntact {
		t.Fatalf("expected fenced code block to stay intact inside a single chunk, got:\n%v", parts)
	}
}

func TestTokenAwareChunkerSplitsOversizedCodeBlockWithFenceContext(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens: 35,
	})
	lines := []string{
		"```go",
		"package kmsclient",
		"var retryBackoff = [3]int{120, 350, 900}",
		"func stepOne(code int) string { return \"step_one_ok\" }",
		"func stepTwo(code int) string { return \"step_two_ok\" }",
		"func stepThree(code int) string { return \"step_three_ok\" }",
		"func stepFour(code int) string { return \"step_four_ok\" }",
		"```",
	}
	block := DocumentBlock{
		Kind:        "code",
		HeadingPath: "Cloud Security / KMS Runbook",
		Text:        strings.Join(lines, "\n"),
	}

	parts := chunker.SplitBlock(block)
	if len(parts) < 2 {
		t.Fatalf("expected oversized code block to split, got %d parts", len(parts))
	}
	for i, part := range parts {
		if !strings.HasPrefix(part, "## Cloud Security / KMS Runbook\n") {
			t.Fatalf("part %d missing heading breadcrumb:\n%s", i, part)
		}
		if !strings.Contains(part, "```go\n") || !strings.HasSuffix(part, "\n```") {
			t.Fatalf("part %d missing preserved go fence context:\n%s", i, part)
		}
	}
	joined := strings.Join(parts, "\n")
	for _, fn := range []string{"stepOne", "stepTwo", "stepThree", "stepFour"} {
		if !strings.Contains(joined, fn) {
			t.Fatalf("split code lost function %s", fn)
		}
	}
}

func TestTokenAwareChunkerHandlesRawCodeBlockAndMinifiedLine(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 25})

	// Short raw code block stays untouched without extra fences.
	shortRaw := DocumentBlock{Kind: "code", Text: "\nreturn 200\n"}
	shortParts := chunker.SplitBlock(shortRaw)
	if len(shortParts) != 1 || shortParts[0] != "return 200" {
		t.Fatalf("short raw code block = %+v", shortParts)
	}

	// Oversized raw code block gets line-boundary splits wrapped in ``` fences.
	longRaw := DocumentBlock{
		Kind: "code",
		Text: "line_alpha = fetch_config(tenant_a)\nline_beta = fetch_config(tenant_b)\nline_gamma = fetch_config(tenant_c)\nline_delta = fetch_config(tenant_d)",
	}
	rawParts := chunker.SplitBlock(longRaw)
	if len(rawParts) < 2 {
		t.Fatalf("expected oversized raw code to split, got %d", len(rawParts))
	}
	for i, part := range rawParts {
		if !strings.HasPrefix(part, "```\n") || !strings.HasSuffix(part, "\n```") {
			t.Fatalf("raw split part %d missing fence context:\n%s", i, part)
		}
	}

	// Oversized single minified line still terminates cleanly without panic.
	minified := DocumentBlock{
		Kind: "code",
		Text: "```js\n" + strings.Repeat("const x = computeValue(alpha, beta); ", 12) + "\n```",
	}
	minParts := chunker.SplitBlock(minified)
	if len(minParts) < 2 {
		t.Fatalf("expected minified code line to split cleanly, got %d", len(minParts))
	}
	for i, part := range minParts {
		if strings.Count(part, "```") != 2 {
			t.Fatalf("minified part %d fence unbalanced:\n%s", i, part)
		}
	}
}

func TestTokenAwareChunkerHeadingBreadcrumbOnMultiChunkSection(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens:  45,
		OverlapTokens: 6,
	})

	// Single chunk does not prepend redundant breadcrumb.
	shortBlock := DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "财务摘要 / 核心指标",
		Text:        "2025年Q3总营收12.84亿元。",
	}
	shortParts := chunker.SplitBlock(shortBlock)
	if len(shortParts) != 1 || strings.Contains(shortParts[0], "## 财务摘要") {
		t.Fatalf("single-chunk section should stay clean, got %+v", shortParts)
	}

	// Multi-chunk section prepends breadcrumb to child chunks unless already present.
	longText := "## 财务摘要 / 核心指标\n" +
		"第一段详细披露2025年第三季度总营收达到12.84亿元人民币，同比重述口径增长26.5%。\n\n" +
		"第二段介绍智能检索与数据平台业务线实现收入5.66亿元，同比增长38.0%，成为第一大收入来源。\n\n" +
		"第三段说明净美元留存率保持在118.4%，企业大客户总数达到412家，回款质量稳健。"
	longBlock := DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "财务摘要 / 核心指标",
		Text:        longText,
	}
	parts := chunker.SplitBlock(longBlock)
	if len(parts) < 2 {
		t.Fatalf("expected multi-chunk split, got %d: %+v", len(parts), parts)
	}
	// Chunk 0 already starts with "## 财务摘要 / 核心指标" -> must NOT duplicate it!
	if strings.Count(parts[0], "财务摘要 / 核心指标") != 1 {
		t.Fatalf("breadcrumb duplicated in first chunk:\n%s", parts[0])
	}
	// Subsequent chunks must receive the prepended breadcrumb.
	for i := 1; i < len(parts); i++ {
		if !strings.HasPrefix(parts[i], "## 财务摘要 / 核心指标\n") {
			t.Fatalf("child chunk %d missing heading breadcrumb:\n%s", i, parts[i])
		}
	}

	// DisableHeadingBreadcrumb suppresses prepending.
	noBreadcrumb := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens:             45,
		DisableHeadingBreadcrumb: true,
	})
	plainParts := noBreadcrumb.SplitBlock(DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "Finance / Q3",
		Text:        strings.Repeat("Quarterly financial note describing operating margin improvements. ", 8),
	})
	if len(plainParts) < 2 {
		t.Fatalf("expected split, got %d", len(plainParts))
	}
	for i, part := range plainParts {
		if strings.HasPrefix(part, "## Finance / Q3") {
			t.Fatalf("breadcrumb should be disabled on part %d: %s", i, part)
		}
	}
}

func TestTokenAwareChunkerCompactsLongHeadingBreadcrumb(t *testing.T) {
	compact := compactHeadingBreadcrumb("Root Handbook / Chapter One / Detailed Operations / Deep Subheading", 12)
	if compact == "" || EstimateTokens(compact) > 12 {
		t.Fatalf("compactHeadingBreadcrumb = %q (tokens=%d), expected <= 12 tokens", compact, EstimateTokens(compact))
	}
	if !strings.Contains(compact, "Deep Subheading") {
		t.Fatalf("expected deepest segment preserved, got %q", compact)
	}

	singleLong := compactHeadingBreadcrumb(strings.Repeat("超长章节标题", 20), 10)
	if singleLong == "" || EstimateTokens(singleLong) > 10 {
		t.Fatalf("single long heading compact = %q (tokens=%d), expected <= 10", singleLong, EstimateTokens(singleLong))
	}
}

func TestTokenAwareChunkerOverlapAndTailMergeAndTildeFences(t *testing.T) {
	// Hard split without sentence markers uses OverlapTokens and does not chop ASCII words.
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{
		TargetTokens:  30,
		OverlapTokens: 8,
		MinTokens:     12,
	})
	words := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		words = append(words, "architecture")
	}
	parts := chunker.Split(strings.Join(words, " "))
	if len(parts) < 2 {
		t.Fatalf("expected hard-split chunks, got %d", len(parts))
	}
	for i, part := range parts {
		for _, tok := range strings.Fields(part) {
			if tok != "architecture" {
				t.Fatalf("part %d chopped ASCII word: %q", i, tok)
			}
		}
	}

	// Tilde fences (~~~) and unclosed fences are parsed safely without panics.
	tildeDoc := "Intro paragraph before tilde code.\n\n~~~yaml\nalerts:\n  - name: test\n    threshold: 3\n~~~\n\nClosing note."
	tildeParts := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 20}).Split(tildeDoc)
	if len(tildeParts) < 2 {
		t.Fatalf("expected tilde doc to split around code block, got %+v", tildeParts)
	}
	foundYAML := false
	wantYAML := "~~~yaml\nalerts:\n  - name: test\n    threshold: 3\n~~~"
	for _, p := range tildeParts {
		if strings.Contains(p, wantYAML) {
			foundYAML = true
		}
	}
	if !foundYAML {
		t.Fatalf("tilde fenced block was not preserved intact: %+v", tildeParts)
	}

	unclosed := "Start text.\n\n```python\nprint(1)\nprint(2)"
	if unclosedParts := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 10}).Split(unclosed); len(unclosedParts) == 0 {
		t.Fatal("unclosed fence should still yield chunks")
	}

	// SplitTable keeps table header and rows intact.
	table := "col1 | col2\n  v1 | v2  \n\nv3 | v4"
	tParts := chunker.SplitTable(table)
	if len(tParts) != 1 || tParts[0] != "col1 | col2\nv1 | v2\nv3 | v4" {
		t.Fatalf("SplitTable = %+v", tParts)
	}
	if empty := chunker.SplitTable("  \n  "); empty != nil {
		t.Fatalf("empty SplitTable = %+v, want nil", empty)
	}
}
