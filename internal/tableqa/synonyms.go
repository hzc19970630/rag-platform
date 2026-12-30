package tableqa

import (
	"sort"
	"strings"
	"unicode"
)

const (
	// MatchTierExact marks a direct column-name or alias substring match.
	MatchTierExact = "exact"
	// MatchTierSynonym marks a bilingual enterprise concept synonym match.
	MatchTierSynonym = "synonym"
	// MatchTierSimilarity marks a normalized token or CJK-bigram overlap match.
	MatchTierSimilarity = "similarity"
)

const (
	scoreTierExact      = 3000
	scoreTierSynonym    = 2000
	scoreTierSimilarity = 1000
)

// ColumnMatch explains why a header column matched a natural-language question.
// Higher scores rank earlier; exact > synonym > similarity.
type ColumnMatch struct {
	Column   string   `json:"column"`
	Tier     string   `json:"tier"`
	Score    int      `json:"score"`
	Concepts []string `json:"concepts,omitempty"`
}

type conceptDef struct {
	id string
	en []string
	cn []string
}

type cnSynonymEntry struct {
	term    string
	runes   int
	concept string
}

var enterpriseOntology = []conceptDef{
	{
		id: "revenue",
		en: []string{"revenue", "revenues", "sales", "income", "turnover", "gmv", "arr", "mrr", "gross_sales", "net_sales"},
		cn: []string{"营业收入", "销售收入", "销售额", "营收额", "营业额", "营收", "收入"},
	},
	{
		id: "cost",
		en: []string{"cost", "costs", "expense", "expenses", "expenditure", "spend", "spending", "cogs", "opex", "capex"},
		cn: []string{"成本", "费用", "支出", "开销", "花费"},
	},
	{
		id: "profit",
		en: []string{"profit", "profits", "margin", "net_income", "net_profit", "gross_profit", "ebitda", "earnings", "operating_income"},
		cn: []string{"净利润", "毛利润", "利润", "毛利", "净利", "盈余", "盈利"},
	},
	{
		id: "amount",
		en: []string{"amount", "amounts", "total", "subtotal", "total_amount", "payment", "budget", "balance"},
		cn: []string{"总金额", "金额", "总额", "合计", "款项", "货款", "预算", "余额"},
	},
	{
		id: "quantity",
		en: []string{"quantity", "quantities", "qty", "count", "counts", "volume", "units"},
		cn: []string{"数量", "件数", "笔数", "个数", "份数", "销量"},
	},
	{
		id: "price",
		en: []string{"price", "prices", "unit_price", "unitprice", "cost_price", "list_price", "sale_price"},
		cn: []string{"单价", "价格", "售价", "标价", "定价", "报价", "均价"},
	},
	{
		id: "date",
		en: []string{"date", "dates", "time", "datetime", "timestamp", "day", "month", "year", "quarter", "period", "created_at", "updated_at", "order_date"},
		cn: []string{"下单日期", "创建时间", "日期", "时间", "月份", "年份", "季度", "年月", "期间", "账期"},
	},
	{
		id: "department",
		en: []string{"department", "departments", "dept", "depts", "org", "organization", "division", "team", "teams", "business_unit", "branch"},
		cn: []string{"所属部门", "分支机构", "事业部", "部门", "机构", "团队", "科室", "组织"},
	},
	{
		id: "region",
		en: []string{"region", "regions", "area", "areas", "city", "cities", "province", "provinces", "country", "territory", "location", "zone", "district"},
		cn: []string{"地区", "区域", "大区", "城市", "省份", "省市", "地点", "地域", "片区"},
	},
	{
		id: "customer",
		en: []string{"customer", "customers", "client", "clients", "buyer", "buyers", "purchaser", "consumer", "account"},
		cn: []string{"客户名称", "购买方", "客户名", "客户", "买家", "顾客", "买方"},
	},
	{
		id: "product",
		en: []string{"product", "products", "item", "items", "sku", "skus", "goods", "merchandise", "commodity", "category"},
		cn: []string{"商品名称", "产品名", "产品", "商品", "品名", "货品", "物料", "品类"},
	},
	{
		id: "status",
		en: []string{"status", "state", "stage", "phase", "progress"},
		cn: []string{"审批状态", "订单状态", "状态", "进度", "阶段"},
	},
	{
		id: "owner",
		en: []string{"owner", "owners", "assignee", "manager", "managers", "lead", "leader", "director", "salesperson", "handler", "operator"},
		cn: []string{"负责人", "经办人", "跟进人", "归属人", "销售员", "业务员", "处理人", "经理", "主管"},
	},
	{
		id: "rate",
		en: []string{"rate", "rates", "ratio", "ratios", "percent", "percentage", "pct", "growth_rate", "yoy", "mom", "margin_rate", "interest_rate", "conversion_rate"},
		cn: []string{"增长率", "利润率", "毛利率", "转化率", "百分比", "比率", "占比", "利率", "比例", "增速", "同比", "环比"},
	},
	{
		id: "inventory",
		en: []string{"inventory", "stock", "stocks", "on_hand"},
		cn: []string{"库存量", "库存", "存货", "结存"},
	},
	{
		id: "warehouse",
		en: []string{"warehouse", "warehouses", "depot", "storehouse"},
		cn: []string{"仓库", "库房", "仓别"},
	},
	{
		id: "order",
		en: []string{"order", "orders", "order_id", "order_no", "invoice", "contract", "deal"},
		cn: []string{"订单号", "订单", "单号", "合同", "账单"},
	},
}

var (
	enSynonymIndex map[string][]string
	cnSynonymTerms []cnSynonymEntry
)

func init() {
	enSynonymIndex = make(map[string][]string, 160)
	cnSynonymTerms = make([]cnSynonymEntry, 0, 160)
	for _, def := range enterpriseOntology {
		for _, raw := range def.en {
			term := strings.ToLower(strings.TrimSpace(raw))
			if term == "" {
				continue
			}
			enSynonymIndex[term] = appendUniqueString(enSynonymIndex[term], def.id)
		}
		for _, raw := range def.cn {
			term := strings.TrimSpace(raw)
			if term == "" {
				continue
			}
			cnSynonymTerms = append(cnSynonymTerms, cnSynonymEntry{
				term:    term,
				runes:   len([]rune(term)),
				concept: def.id,
			})
		}
	}
	sort.SliceStable(cnSynonymTerms, func(i, j int) bool {
		return cnSynonymTerms[i].runes > cnSynonymTerms[j].runes
	})
}

// MatchColumnsWithScores ranks header columns matched by question across three
// deterministic tiers: exact alias match > bilingual synonym concept match >
// normalized token / CJK-bigram similarity match.
func MatchColumnsWithScores(question string, header []string) []ColumnMatch {
	text := strings.ToLower(strings.TrimSpace(question))
	if text == "" || len(header) == 0 {
		return []ColumnMatch{}
	}
	qConcepts := extractConcepts(question)
	qTokens := normalizedASCIITokens(question)
	qBigrams := meaningfulCJKBigramSet(question)

	matches := make([]ColumnMatch, 0, len(header))
	for _, column := range header {
		if m, ok := scoreColumnMatch(text, qConcepts, qTokens, qBigrams, column); ok {
			matches = append(matches, m)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].Score > matches[j].Score
	})
	return matches
}

func scoreColumnMatch(lowerQuestion string, qConcepts map[string]conceptHit, qTokens map[string]struct{}, qBigrams map[string]struct{}, column string) (ColumnMatch, bool) {
	// Tier 3: direct alias match (preserves longest-alias ordering).
	longestExact := 0
	for _, alias := range aliases(column) {
		if !meaningfulAlias(alias) || !matchesAlias(lowerQuestion, alias) {
			continue
		}
		if size := len([]rune(alias)); size > longestExact {
			longestExact = size
		}
	}
	if longestExact > 0 {
		return ColumnMatch{
			Column: column,
			Tier:   MatchTierExact,
			Score:  scoreTierExact + longestExact*10,
		}, true
	}

	// Tier 2: bilingual enterprise synonym concept match.
	if len(qConcepts) > 0 {
		colConcepts := extractColumnConcepts(column)
		bestScore := 0
		var matchedConcepts []string
		for concept, colHit := range colConcepts {
			qHit, ok := qConcepts[concept]
			if !ok {
				continue
			}
			matchedConcepts = append(matchedConcepts, concept)
			bonus := 0
			if colHit.exactColumn {
				bonus = 500
			}
			termWeight := qHit.runes
			if colHit.runes > termWeight {
				termWeight = colHit.runes
			}
			if termWeight > 40 {
				termWeight = 40
			}
			candidate := scoreTierSynonym + bonus + termWeight*10
			if candidate > bestScore {
				bestScore = candidate
			}
		}
		if bestScore > 0 {
			sort.Strings(matchedConcepts)
			return ColumnMatch{
				Column:   column,
				Tier:     MatchTierSynonym,
				Score:    bestScore,
				Concepts: matchedConcepts,
			}, true
		}
	}

	// Tier 1: normalized ASCII token stem / CJK-bigram similarity match.
	if simScore := similarityScore(qTokens, qBigrams, column); simScore > 0 {
		return ColumnMatch{
			Column: column,
			Tier:   MatchTierSimilarity,
			Score:  scoreTierSimilarity + simScore,
		}, true
	}
	return ColumnMatch{}, false
}

type conceptHit struct {
	runes       int
	exactColumn bool
}

// extractConcepts finds all enterprise concepts referenced by free text.
func extractConcepts(raw string) map[string]conceptHit {
	hits := make(map[string]conceptHit)
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return hits
	}
	record := func(concept string, runes int, exact bool) {
		prev, exists := hits[concept]
		if !exists || runes > prev.runes || (exact && !prev.exactColumn) {
			hits[concept] = conceptHit{
				runes:       maxInt(runes, prev.runes),
				exactColumn: prev.exactColumn || exact,
			}
		}
	}

	// Match ASCII word tokens and adjacent 2-word snake_case compounds.
	words := splitASCIIWords(raw)
	for i, w := range words {
		if concepts, ok := lookupENSynonym(w); ok {
			for _, c := range concepts {
				record(c, len(w), false)
			}
		}
		if i+1 < len(words) {
			pair := w + "_" + words[i+1]
			if concepts, ok := enSynonymIndex[pair]; ok {
				for _, c := range concepts {
					record(c, len(pair), false)
				}
			}
		}
	}

	// Match Chinese concept terms (longest first).
	for _, entry := range cnSynonymTerms {
		if strings.Contains(lower, entry.term) {
			record(entry.concept, entry.runes, false)
		}
	}
	return hits
}

// extractColumnConcepts extracts concepts for a table header column and tracks
// whether the entire normalized column header is itself a canonical synonym.
func extractColumnConcepts(column string) map[string]conceptHit {
	hits := extractConcepts(column)
	base := strings.ToLower(strings.TrimSpace(column))
	if base == "" {
		return hits
	}
	stripped := stripHeaderUnitSuffix(base)
	candidates := []string{base}
	if stripped != "" && stripped != base {
		candidates = append(candidates, stripped)
	}
	for _, cand := range candidates {
		normalizedEN := strings.ReplaceAll(strings.ReplaceAll(cand, "-", "_"), " ", "_")
		if concepts, ok := lookupENSynonym(normalizedEN); ok {
			for _, c := range concepts {
				prev := hits[c]
				hits[c] = conceptHit{runes: maxInt(prev.runes, len(normalizedEN)), exactColumn: true}
			}
		}
		for _, entry := range cnSynonymTerms {
			if cand == entry.term {
				prev := hits[entry.concept]
				hits[entry.concept] = conceptHit{runes: maxInt(prev.runes, entry.runes), exactColumn: true}
			}
		}
	}
	return hits
}

func stripHeaderUnitSuffix(base string) string {
	for _, sep := range []string{"（", "(", "：", ":"} {
		if idx := strings.Index(base, sep); idx > 0 {
			return strings.TrimSpace(base[:idx])
		}
	}
	return base
}

func lookupENSynonym(word string) ([]string, bool) {
	if concepts, ok := enSynonymIndex[word]; ok {
		return concepts, true
	}
	if stem := simpleSingular(word); stem != word {
		if concepts, ok := enSynonymIndex[stem]; ok {
			return concepts, true
		}
	}
	return nil, false
}

// splitASCIIWords splits ASCII runs on non-alphanumeric separators and
// camelCase boundaries (e.g. "totalRevenueUSD" -> ["total", "revenue", "usd"]).
func splitASCIIWords(raw string) []string {
	runes := []rune(raw)
	words := make([]string, 0, 8)
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			if len(cur) > 0 && unicode.IsUpper(r) {
				prev := cur[len(cur)-1]
				nextLower := i+1 < len(runes) && runes[i+1] < unicode.MaxASCII && unicode.IsLower(runes[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					flush()
				}
			}
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	return words
}

func simpleSingular(word string) string {
	if len(word) < 4 {
		return word
	}
	if strings.HasSuffix(word, "ies") && len(word) > 4 {
		return word[:len(word)-3] + "y"
	}
	if strings.HasSuffix(word, "es") && len(word) > 4 {
		base := word[:len(word)-2]
		if strings.HasSuffix(base, "s") || strings.HasSuffix(base, "x") || strings.HasSuffix(base, "z") ||
			strings.HasSuffix(base, "ch") || strings.HasSuffix(base, "sh") {
			return base
		}
	}
	if strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") && !strings.HasSuffix(word, "us") {
		return word[:len(word)-1]
	}
	return word
}

func normalizedASCIITokens(raw string) map[string]struct{} {
	words := splitASCIIWords(raw)
	tokens := make(map[string]struct{}, len(words))
	for _, w := range words {
		stem := simpleSingular(w)
		if !meaningfulSimilarityASCII(stem) {
			continue
		}
		tokens[stem] = struct{}{}
	}
	return tokens
}

func meaningfulSimilarityASCII(token string) bool {
	if len(token) < 3 {
		return false
	}
	allDigits := true
	for _, r := range token {
		if !unicode.IsDigit(r) {
			allDigits = false
			break
		}
	}
	if allDigits {
		return false
	}
	switch token {
	case "the", "and", "for", "with", "from", "into", "that", "this", "what", "which", "who",
		"where", "when", "how", "all", "per", "each", "top", "sum", "avg", "min", "max",
		"row", "col", "column", "field", "table", "sheet", "data", "info", "list", "show",
		"find", "get", "name", "type", "code", "num", "value", "val", "desc", "note", "notes",
		"record", "records", "total", "count", "average", "highest", "lowest", "largest", "smallest":
		return false
	}
	return true
}

func meaningfulCJKBigramSet(raw string) map[string]struct{} {
	set := make(map[string]struct{})
	var run []rune
	flush := func() {
		if len(run) >= 2 {
			for i := 0; i+1 < len(run); i++ {
				bg := string(run[i : i+2])
				if !stopCJKBigram(bg) {
					set[bg] = struct{}{}
				}
			}
		}
		run = run[:0]
	}
	for _, r := range raw {
		if unicode.Is(unicode.Han, r) {
			if strings.ContainsRune("的了吗呢吧啊请帮我你他她它这那个些各每按与和及或在为是以被把对从到年", r) {
				flush()
				continue
			}
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return set
}

func stopCJKBigram(bg string) bool {
	switch bg {
	case "多少", "哪些", "哪个", "什么", "怎么", "如何", "是否", "请问", "一下", "一共",
		"数据", "表格", "表里", "表中", "文件", "信息", "里面", "这张", "那个", "这些", "那些",
		"查询", "查找", "列出", "显示", "找出", "统计", "汇总", "总和", "总计", "求和", "平均",
		"均值", "最高", "最大", "最多", "最低", "最小", "最少", "排名", "排行", "升序", "降序",
		"记录", "明细", "字段", "表头", "列名", "工作", "清单":
		return true
	}
	return false
}

func similarityScore(qTokens map[string]struct{}, qBigrams map[string]struct{}, column string) int {
	best := 0

	// Normalized ASCII token overlap (handles plurals & snake/camelCase columns).
	if len(qTokens) > 0 {
		colTokens := normalizedASCIITokens(column)
		if len(colTokens) > 0 {
			shared := 0
			for tok := range colTokens {
				if _, ok := qTokens[tok]; ok {
					shared++
				}
			}
			if shared > 0 {
				recall := float64(shared) / float64(len(colTokens))
				score := int(recall*500) + shared*50
				if score > best {
					best = score
				}
			}
		}
	}

	// CJK bigram overlap (conservative threshold to prevent false positives).
	if len(qBigrams) > 0 {
		colBigrams := meaningfulCJKBigramSet(column)
		if len(colBigrams) > 0 {
			shared := 0
			for bg := range colBigrams {
				if _, ok := qBigrams[bg]; ok {
					shared++
				}
			}
			recall := float64(shared) / float64(len(colBigrams))
			if shared >= 2 || (shared == 1 && len(colBigrams) <= 2 && recall >= 0.5) {
				score := int(recall*500) + shared*50
				if score > best {
					best = score
				}
			}
		}
	}
	if best > 999 {
		best = 999
	}
	return best
}

func appendUniqueString(slice []string, value string) []string {
	for _, existing := range slice {
		if existing == value {
			return slice
		}
	}
	return append(slice, value)
}

func matchesAlias(lowerText, alias string) bool {
	if containsHan([]rune(alias)) {
		return strings.Contains(lowerText, alias)
	}
	return containsASCIIPhrase(lowerText, alias)
}

func containsASCIIPhrase(text, needle string) bool {
	if needle == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(text[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isASCIIWordByte(text[start-1])
		rightOK := end == len(text) || !isASCIIWordByte(text[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
