package ingestion

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

const (
	// FAQTagName is the canonical knowledge-base tag (matched case-insensitively)
	// that opts a normal document into B26 structured Q&A pair chunking.
	FAQTagName = "faq"

	// FAQSourcePathPrefix marks every chunk emitted from a structured FAQ pair.
	// Retrieval uses this prefix to classify EvidenceKindFAQ ("faq_pair") and
	// ChunkExpander uses it to skip unrelated sibling-neighbour expansion.
	FAQSourcePathPrefix = "faq:"
	faqPairSourcePrefix = "faq:pair:"

	faqHeadingMaxRunes     = 120
	defaultMaxFAQPairRunes = 1800
	faqMaxDigitsAfterMark  = 4
)

// FAQPair is one structured question-answer evidence unit extracted in O(n)
// from a faq-tagged document.
type FAQPair struct {
	Question         string
	Answer           string
	Category         string
	SimilarQuestions string
	Keywords         string
	HeadingPath      string
	SourcePath       string
	PageNumber       int
	StartOffset      int
	EndOffset        int
}

type faqExtraction struct {
	pairs          []FAQPair
	consumedBlocks map[int]bool
	consumedSheets map[string]bool
}

type faqTableColumns struct {
	question int
	answer   int
	category int
	similar  int
	keywords int
}

var (
	faqQuestionHeaders = map[string]bool{
		"question":          true,
		"q":                 true,
		"query":             true,
		"title":             true,
		"faq_question":      true,
		"standard_question": true,
		"问题":                true,
		"标准问题":              true,
		"提问":                true,
		"问":                 true,
		"常见问题":              true,
		"咨询问题":              true,
		"题目":                true,
	}
	faqAnswerHeaders = map[string]bool{
		"answer":          true,
		"a":               true,
		"reply":           true,
		"response":        true,
		"solution":        true,
		"content":         true,
		"faq_answer":      true,
		"standard_answer": true,
		"答案":              true,
		"标准答案":            true,
		"回答":              true,
		"答":               true,
		"回复":              true,
		"解答":              true,
		"答复":              true,
	}
	faqCategoryHeaders = map[string]bool{
		"category": true,
		"topic":    true,
		"group":    true,
		"section":  true,
		"module":   true,
		"分类":       true,
		"类别":       true,
		"主题":       true,
		"模块":       true,
		"分组":       true,
		"目录":       true,
	}
	faqSimilarHeaders = map[string]bool{
		"similar_questions": true,
		"similar_question":  true,
		"similar questions": true,
		"similar question":  true,
		"aliases":           true,
		"synonyms":          true,
		"variants":          true,
		"alt_questions":     true,
		"相似问":               true,
		"相似问题":              true,
		"同义问":               true,
		"扩展问":               true,
		"常见问法":              true,
	}
	faqKeywordHeaders = map[string]bool{
		"keywords": true,
		"keyword":  true,
		"关键词":      true,
		"标签":       true,
	}
)

// extractFAQFromBlocks runs a deterministic O(n) single-pass extraction of Q&A
// pairs across table blocks, explicit Q:/A: text streams, and (as fallback)
// heading-answer pairs. Unmatched blocks stay unconsumed so mixed documents
// preserve reference tables or prose cleanly.
func extractFAQFromBlocks(blocks []DocumentBlock) faqExtraction {
	result := faqExtraction{
		consumedBlocks: map[int]bool{},
		consumedSheets: map[string]bool{},
	}
	if len(blocks) == 0 {
		return result
	}
	nextOrdinal := 1

	// Pass 1: structured FAQ tables (CSV, XLSX, ET, DOCX/HTML tables).
	consumedSheetCandidates := map[string]bool{}
	unconsumedTableSheets := map[string]bool{}
	for blockIndex, block := range blocks {
		if block.Kind != "table" {
			continue
		}
		sheet := ""
		rowStart := 2
		if block.Table != nil {
			sheet = strings.TrimSpace(block.Table.Sheet)
			if block.Table.RowStart > 0 {
				rowStart = block.Table.RowStart
			}
		}
		if sheet == "" {
			sheet = sheetFromSourcePath(block.SourcePath)
		}
		if sheet == "" {
			sheet = "default"
		}
		lines := cleanTableLines(block.Text)
		if len(lines) < 2 {
			unconsumedTableSheets[sheet] = true
			continue
		}
		var header []string
		if block.Table != nil && len(block.Table.Header) > 0 {
			header = block.Table.Header
		} else {
			header = splitEscapedPipeCells(lines[0])
		}
		cols, ok := detectFAQTableColumns(header)
		if !ok {
			unconsumedTableSheets[sheet] = true
			continue
		}
		rowOffset := 0
		extractedFromBlock := 0
		for _, line := range lines[1:] {
			if strings.HasPrefix(line, "[sheet metadata:") || strings.HasPrefix(line, "[truncated:") {
				continue
			}
			cells := splitEscapedPipeCells(line)
			if isMarkdownTableSeparator(cells) {
				continue
			}
			rowNum := rowStart + rowOffset
			rowOffset++
			question := cellAt(cells, cols.question)
			answer := cellAt(cells, cols.answer)
			if question == "" || answer == "" {
				continue
			}
			category := cellAt(cells, cols.category)
			similar := cellAt(cells, cols.similar)
			keywords := cellAt(cells, cols.keywords)
			result.pairs = append(result.pairs, FAQPair{
				Question:         question,
				Answer:           answer,
				Category:         category,
				SimilarQuestions: similar,
				Keywords:         keywords,
				HeadingPath:      composeFAQHeading(block.HeadingPath, sheet, category, question),
				SourcePath:       fmt.Sprintf("%s%d!sheet:%s!row:%d", faqPairSourcePrefix, nextOrdinal, sheet, rowNum),
				PageNumber:       block.PageNumber,
				StartOffset:      block.StartOffset,
				EndOffset:        block.EndOffset,
			})
			nextOrdinal++
			extractedFromBlock++
		}
		if extractedFromBlock > 0 {
			result.consumedBlocks[blockIndex] = true
			consumedSheetCandidates[sheet] = true
		} else {
			unconsumedTableSheets[sheet] = true
		}
	}
	for sheet := range consumedSheetCandidates {
		if !unconsumedTableSheets[sheet] {
			result.consumedSheets[sheet] = true
		}
	}

	// Pass 2: explicit Q:/A: markers across remaining non-table blocks.
	textPairs, textConsumed := extractExplicitTextFAQPairs(blocks, result.consumedBlocks, &nextOrdinal)
	if len(textPairs) > 0 {
		result.pairs = append(result.pairs, textPairs...)
		for idx := range textConsumed {
			result.consumedBlocks[idx] = true
		}
	}

	// Pass 3: heading-as-question fallback only when neither tables nor explicit
	// Q:/A: markers matched anywhere in the document.
	if len(result.pairs) == 0 {
		headingPairs, headingConsumed := extractHeadingFAQPairs(blocks, &nextOrdinal)
		if len(headingPairs) > 0 {
			result.pairs = append(result.pairs, headingPairs...)
			for idx := range headingConsumed {
				result.consumedBlocks[idx] = true
			}
		}
	}
	return result
}

func detectFAQTableColumns(header []string) (faqTableColumns, bool) {
	cols := faqTableColumns{question: -1, answer: -1, category: -1, similar: -1, keywords: -1}
	for index, raw := range header {
		key := normalizeFAQHeader(raw)
		if key == "" {
			continue
		}
		switch {
		case cols.question < 0 && faqQuestionHeaders[key]:
			cols.question = index
		case cols.answer < 0 && faqAnswerHeaders[key]:
			cols.answer = index
		case cols.category < 0 && faqCategoryHeaders[key]:
			cols.category = index
		case cols.similar < 0 && faqSimilarHeaders[key]:
			cols.similar = index
		case cols.keywords < 0 && faqKeywordHeaders[key]:
			cols.keywords = index
		}
	}
	if cols.question < 0 || cols.answer < 0 || cols.question == cols.answer {
		return faqTableColumns{}, false
	}
	return cols, true
}

func normalizeFAQHeader(raw string) string {
	trimmed := strings.TrimPrefix(raw, "\ufeff")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(trimmed), " "))
}

// splitEscapedPipeCells splits a docreader table row ("a | b | c") in O(n),
// preserving empty positional columns and unescaping "\|" back to "|".
func splitEscapedPipeCells(line string) []string {
	cells := make([]string, 0, 4)
	var current strings.Builder
	current.Grow(min(len(line), 128))
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			if ch == '|' {
				current.WriteByte('|')
			} else {
				current.WriteByte('\\')
				current.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '|' {
			cells = append(cells, cleanText(current.String()))
			current.Reset()
			continue
		}
		current.WriteByte(ch)
	}
	if escaped {
		current.WriteByte('\\')
	}
	cells = append(cells, cleanText(current.String()))
	return cells
}

func cellAt(cells []string, index int) string {
	if index < 0 || index >= len(cells) {
		return ""
	}
	return strings.TrimSpace(cells[index])
}

func isMarkdownTableSeparator(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	seenDash := false
	for _, cell := range cells {
		trimmed := strings.TrimSpace(cell)
		if trimmed == "" {
			continue
		}
		dashes := 0
		for i := 0; i < len(trimmed); i++ {
			switch trimmed[i] {
			case '-':
				dashes++
			case ':':
			default:
				return false
			}
		}
		if dashes == 0 {
			return false
		}
		seenDash = true
	}
	return seenDash
}

type faqMarkerKind int

const (
	faqMarkerNone faqMarkerKind = iota
	faqMarkerQuestion
	faqMarkerAnswer
	faqMarkerSimilar
	faqMarkerKeywords
)

func appendUniqueBlockIndex(indices []int, blockIndex int) []int {
	if len(indices) > 0 && indices[len(indices)-1] == blockIndex {
		return indices
	}
	return append(indices, blockIndex)
}

func extractExplicitTextFAQPairs(blocks []DocumentBlock, alreadyConsumed map[int]bool, nextOrdinal *int) ([]FAQPair, map[int]bool) {
	var pairs []FAQPair
	consumed := map[int]bool{}

	type activePair struct {
		questionLines []string
		similar       []string
		keywords      []string
		answerLines   []string
		hasAnswer     bool
		headingPath   string
		sourcePath    string
		pageNumber    int
		startOffset   int
		endOffset     int
		blockIndices  []int
	}

	var current *activePair

	flush := func() {
		if current == nil {
			return
		}
		answer := strings.TrimSpace(strings.Join(current.answerLines, "\n"))
		question := strings.TrimSpace(strings.Join(current.questionLines, " "))
		if question != "" && answer != "" {
			ordinal := *nextOrdinal
			*nextOrdinal = ordinal + 1
			source := fmt.Sprintf("%s%d", faqPairSourcePrefix, ordinal)
			if current.sourcePath != "" {
				source = fmt.Sprintf("%s%d!%s", faqPairSourcePrefix, ordinal, current.sourcePath)
			}
			pairs = append(pairs, FAQPair{
				Question:         question,
				Answer:           answer,
				Category:         current.headingPath,
				SimilarQuestions: strings.Join(current.similar, "；"),
				Keywords:         strings.Join(current.keywords, "、"),
				HeadingPath:      composeFAQHeading(current.headingPath, "", "", question),
				SourcePath:       source,
				PageNumber:       current.pageNumber,
				StartOffset:      current.startOffset,
				EndOffset:        current.endOffset,
			})
			for _, idx := range current.blockIndices {
				consumed[idx] = true
			}
		}
		current = nil
	}

	for blockIndex, block := range blocks {
		if alreadyConsumed[blockIndex] || block.Kind == "table" {
			flush()
			continue
		}
		inFence := false
		lines := strings.Split(block.Text, "\n")
		for _, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if isCodeFenceLine(line) {
				inFence = !inFence
				if current != nil && current.hasAnswer {
					current.answerLines = append(current.answerLines, rawLine)
					current.blockIndices = appendUniqueBlockIndex(current.blockIndices, blockIndex)
					if block.EndOffset > current.endOffset {
						current.endOffset = block.EndOffset
					}
				}
				continue
			}
			if !inFence && isHorizontalRule(line) {
				flush()
				continue
			}
			if !inFence {
				kind, value := matchFAQLine(line)
				switch kind {
				case faqMarkerQuestion:
					if value != "" {
						flush()
						category := block.HeadingPath
						if block.Kind == "heading" {
							category = parentHeadingPath(block.HeadingPath, block.Text)
						}
						current = &activePair{
							questionLines: []string{cleanText(value)},
							headingPath:   category,
							sourcePath:    block.SourcePath,
							pageNumber:    block.PageNumber,
							startOffset:   block.StartOffset,
							endOffset:     block.EndOffset,
							blockIndices:  []int{blockIndex},
						}
						continue
					}
				case faqMarkerAnswer:
					if current != nil {
						current.hasAnswer = true
						if clean := cleanText(value); clean != "" {
							current.answerLines = append(current.answerLines, clean)
						}
						current.blockIndices = appendUniqueBlockIndex(current.blockIndices, blockIndex)
						if block.EndOffset > current.endOffset {
							current.endOffset = block.EndOffset
						}
						continue
					}
				case faqMarkerSimilar:
					if current != nil && value != "" {
						current.similar = append(current.similar, cleanText(value))
						current.blockIndices = appendUniqueBlockIndex(current.blockIndices, blockIndex)
						continue
					}
				case faqMarkerKeywords:
					if current != nil && value != "" {
						current.keywords = append(current.keywords, cleanText(value))
						current.blockIndices = appendUniqueBlockIndex(current.blockIndices, blockIndex)
						continue
					}
				}
				if block.Kind == "heading" && current != nil {
					// A non-Q heading begins a new section and terminates the current pair.
					flush()
					continue
				}
			}
			if current != nil {
				if current.hasAnswer {
					current.answerLines = append(current.answerLines, cleanText(rawLine))
				} else if qLine := cleanText(rawLine); qLine != "" {
					// Continuation of a multi-line question before A: appears (O(n) slice append).
					current.questionLines = append(current.questionLines, qLine)
				}
				current.blockIndices = appendUniqueBlockIndex(current.blockIndices, blockIndex)
				if block.EndOffset > current.endOffset {
					current.endOffset = block.EndOffset
				}
			}
		}
	}
	flush()
	return pairs, consumed
}

func extractHeadingFAQPairs(blocks []DocumentBlock, nextOrdinal *int) ([]FAQPair, map[int]bool) {
	var pairs []FAQPair
	consumed := map[int]bool{}

	type headingCandidate struct {
		question     string
		category     string
		answerLines  []string
		sourcePath   string
		pageNumber   int
		startOffset  int
		endOffset    int
		blockIndices []int
	}

	var current *headingCandidate
	flush := func() {
		if current == nil {
			return
		}
		answer := strings.TrimSpace(strings.Join(current.answerLines, "\n"))
		question := strings.TrimSpace(current.question)
		if question != "" && answer != "" {
			ordinal := *nextOrdinal
			*nextOrdinal = ordinal + 1
			source := fmt.Sprintf("%s%d", faqPairSourcePrefix, ordinal)
			if current.sourcePath != "" {
				source = fmt.Sprintf("%s%d!%s", faqPairSourcePrefix, ordinal, current.sourcePath)
			}
			pairs = append(pairs, FAQPair{
				Question:    question,
				Answer:      answer,
				Category:    current.category,
				HeadingPath: composeFAQHeading(current.category, "", "", question),
				SourcePath:  source,
				PageNumber:  current.pageNumber,
				StartOffset: current.startOffset,
				EndOffset:   current.endOffset,
			})
			for _, idx := range current.blockIndices {
				consumed[idx] = true
			}
		}
		current = nil
	}

	for blockIndex, block := range blocks {
		switch block.Kind {
		case "heading":
			flush()
			title := cleanText(block.Text)
			if title == "" {
				continue
			}
			current = &headingCandidate{
				question:     title,
				category:     parentHeadingPath(block.HeadingPath, block.Text),
				sourcePath:   block.SourcePath,
				pageNumber:   block.PageNumber,
				startOffset:  block.StartOffset,
				endOffset:    block.EndOffset,
				blockIndices: []int{blockIndex},
			}
		case "table":
			flush()
		default:
			if current == nil {
				continue
			}
			text := cleanText(block.Text)
			if text == "" || isHorizontalRule(text) {
				continue
			}
			current.answerLines = append(current.answerLines, text)
			current.blockIndices = append(current.blockIndices, blockIndex)
			if block.EndOffset > current.endOffset {
				current.endOffset = block.EndOffset
			}
		}
	}
	flush()
	return pairs, consumed
}

// matchFAQLine parses explicit Q:/A:/similar/keywords prefixes in strict O(len(line)).
func matchFAQLine(raw string) (faqMarkerKind, string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return faqMarkerNone, ""
	}
	// Strip optional leading list bullet ("- ", "* ", "• ").
	for _, bullet := range []string{"- ", "* ", "• "} {
		if strings.HasPrefix(line, bullet) {
			line = strings.TrimSpace(line[len(bullet):])
			break
		}
	}
	// Strip optional surrounding Markdown emphasis around the marker or entire line.
	line = stripOuterEmphasis(line)
	if line == "" {
		return faqMarkerNone, ""
	}

	if value, ok := matchLabeledPrefix(line, []string{
		"相似问题", "相似问", "同义问", "扩展问",
		"similar questions", "similar question", "aliases",
	}, false); ok {
		return faqMarkerSimilar, stripLeadingEmphasis(value)
	}
	if value, ok := matchLabeledPrefix(line, []string{
		"关键词", "keywords", "keyword",
	}, false); ok {
		return faqMarkerKeywords, stripLeadingEmphasis(value)
	}
	if value, ok := matchLabeledPrefix(line, []string{
		"标准问题", "问题", "提问", "问", "question", "q",
	}, true); ok {
		return faqMarkerQuestion, stripLeadingEmphasis(value)
	}
	if value, ok := matchLabeledPrefix(line, []string{
		"标准答案", "答案", "回答", "回复", "解答", "答", "answer", "a",
	}, true); ok {
		return faqMarkerAnswer, stripLeadingEmphasis(value)
	}
	return faqMarkerNone, ""
}

// matchLabeledPrefix checks whether line starts with any keyword in prefixes
// (case-insensitive for ASCII, zero heap allocation), optional digits (when
// allowNumber=true), an optional closing emphasis ("**"/"__"), and a required
// delimiter (:, ：, ., 、, ), ）).
func matchLabeledPrefix(line string, prefixes []string, allowNumber bool) (string, bool) {
	for _, prefix := range prefixes {
		rest, ok := trimPrefixFold(line, prefix)
		if !ok {
			continue
		}
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if allowNumber {
			digits := 0
			for digits < len(rest) && digits < faqMaxDigitsAfterMark && rest[digits] >= '0' && rest[digits] <= '9' {
				digits++
			}
			rest = strings.TrimLeftFunc(rest[digits:], unicode.IsSpace)
		}
		// Allow "**Q1**: text" or "**Q1:** text" styles.
		afterDelim, ok := consumeFAQDelimiter(rest)
		if !ok {
			if stripped, changed := trimLeadingEmphasisToken(rest); changed {
				afterDelim, ok = consumeFAQDelimiter(strings.TrimLeftFunc(stripped, unicode.IsSpace))
			}
		}
		if !ok {
			continue
		}
		afterDelim = strings.TrimSpace(afterDelim)
		if stripped, changed := trimLeadingEmphasisToken(afterDelim); changed {
			afterDelim = strings.TrimSpace(stripped)
		}
		return afterDelim, true
	}
	return "", false
}

// trimPrefixFold matches a lowercase prefix against s in O(len(prefix)) with
// zero allocations, folding ASCII A-Z without slicing mid-rune.
func trimPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) {
		return "", false
	}
	for i := 0; i < len(prefix); i++ {
		a := s[i]
		b := prefix[i]
		if a == b {
			continue
		}
		if a >= 'A' && a <= 'Z' && a+('a'-'A') == b {
			continue
		}
		return "", false
	}
	return s[len(prefix):], true
}

func consumeFAQDelimiter(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	r, size := utf8.DecodeRuneInString(s)
	switch r {
	case ':', '：', '.', '、', ')', '）':
		return s[size:], true
	default:
		return "", false
	}
}

func stripOuterEmphasis(s string) string {
	for _, token := range []string{"**", "__"} {
		if strings.HasPrefix(s, token) {
			inner := s[len(token):]
			if strings.HasSuffix(inner, token) && len(inner) > len(token) {
				return strings.TrimSpace(inner[:len(inner)-len(token)])
			}
			return strings.TrimSpace(inner)
		}
	}
	return s
}

func trimLeadingEmphasisToken(s string) (string, bool) {
	for _, token := range []string{"**", "__"} {
		if strings.HasPrefix(s, token) {
			return s[len(token):], true
		}
	}
	return s, false
}

func stripLeadingEmphasis(s string) string {
	s = strings.TrimSpace(s)
	if stripped, ok := trimLeadingEmphasisToken(s); ok {
		s = strings.TrimSpace(stripped)
	}
	for _, token := range []string{"**", "__"} {
		if strings.HasSuffix(s, token) && !strings.Contains(s[:len(s)-len(token)], token) {
			s = strings.TrimSpace(s[:len(s)-len(token)])
		}
	}
	return s
}

func isCodeFenceLine(line string) bool {
	return strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~")
}

func isHorizontalRule(line string) bool {
	if len(line) < 3 {
		return false
	}
	ch := line[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ch {
			count++
		} else if line[i] != ' ' && line[i] != '\t' {
			return false
		}
	}
	return count >= 3
}

func parentHeadingPath(headingPath, self string) string {
	parts := strings.Split(headingPath, " / ")
	cleanSelf := strings.TrimSpace(self)
	if len(parts) <= 1 {
		return ""
	}
	if strings.TrimSpace(parts[len(parts)-1]) == cleanSelf {
		return strings.TrimSpace(strings.Join(parts[:len(parts)-1], " / "))
	}
	return strings.TrimSpace(headingPath)
}

func composeFAQHeading(existingHeading, sheet, category, question string) string {
	parts := make([]string, 0, 3)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		for _, prev := range parts {
			if strings.EqualFold(prev, value) {
				return
			}
		}
		parts = append(parts, value)
	}
	if category != "" {
		add(category)
	} else if existingHeading != "" {
		add(existingHeading)
	} else if sheet != "" && !strings.EqualFold(sheet, "default") {
		add(sheet)
	}
	add(question)
	joined := strings.Join(parts, " / ")
	return truncateRunes(joined, faqHeadingMaxRunes)
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit]))
}

// formatFAQPairText renders one FAQ pair into canonical evidence text shared
// across BM25 indexing, embedding, LLM prompting, and B24 revision editing.
func formatFAQPairText(pair FAQPair, answerOverride string) string {
	answer := strings.TrimSpace(pair.Answer)
	if answerOverride != "" {
		answer = strings.TrimSpace(answerOverride)
	}
	var b strings.Builder
	b.Grow(len(pair.Question) + len(pair.SimilarQuestions) + len(pair.Keywords) + len(answer) + 64)
	b.WriteString("问题：")
	b.WriteString(strings.TrimSpace(pair.Question))
	if similar := strings.TrimSpace(pair.SimilarQuestions); similar != "" {
		b.WriteString("\n相似问：")
		b.WriteString(similar)
	}
	if keywords := strings.TrimSpace(pair.Keywords); keywords != "" {
		b.WriteString("\n关键词：")
		b.WriteString(keywords)
	}
	b.WriteString("\n答案：")
	b.WriteString(answer)
	return b.String()
}

func maxFAQPairRunes(chunker Chunker) int {
	if rc, ok := chunker.(RuneChunker); ok && rc.size > 0 {
		limit := rc.size * 2
		if limit < 600 {
			limit = 600
		}
		return limit
	}
	return defaultMaxFAQPairRunes
}

// buildFAQChunkRows constructs 1:1 parent/child chunk rows for extracted FAQ
// pairs (splitting overly long answers while preserving the question header in
// every child) and preserves normal chunking for any unconsumed blocks.
func buildFAQChunkRows(
	version models.DocumentVersion,
	blocks []DocumentBlock,
	extracted faqExtraction,
	blockAsset map[int]string,
	assetByID map[string]models.TableAsset,
	indexMode string,
	chunker Chunker,
	emittedSummary map[string]bool,
	coverage *chunkCoverage,
) []chunkRow {
	rows := make([]chunkRow, 0, len(extracted.pairs)*2+len(blocks))
	maxPairRunes := maxFAQPairRunes(chunker)
	parentOrdinal := 0
	childOrdinal := 0

	for _, pair := range extracted.pairs {
		fullText := formatFAQPairText(pair, "")
		if fullText == "" {
			continue
		}
		parentID := stableID("parent", version.ID, fmt.Sprintf("faq-%d", parentOrdinal), fullText)
		rows = append(rows, chunkRow{
			ID:           parentID,
			Content:      fullText,
			ContentHash:  hashString(fullText),
			HeadingPath:  pair.HeadingPath,
			PageNumber:   pair.PageNumber,
			SourcePath:   pair.SourcePath,
			StartOffset:  pair.StartOffset,
			EndOffset:    pair.EndOffset,
			Ordinal:      parentOrdinal,
			IndexRole:    IndexRoleBoth,
			TableAssetID: "",
		})
		parentOrdinal++

		if utf8.RuneCountInString(fullText) <= maxPairRunes || chunker == nil {
			rows = append(rows, chunkRow{
				ID:           stableID("chunk", version.ID, fmt.Sprint(childOrdinal), fullText),
				ParentID:     parentID,
				Content:      fullText,
				ContentHash:  hashString(fullText),
				HeadingPath:  pair.HeadingPath,
				PageNumber:   pair.PageNumber,
				SourcePath:   pair.SourcePath,
				StartOffset:  pair.StartOffset,
				EndOffset:    pair.EndOffset,
				Ordinal:      childOrdinal,
				IndexRole:    IndexRoleBoth,
				TableAssetID: "",
			})
			childOrdinal++
			continue
		}

		answerParts := chunker.Split(pair.Answer)
		if len(answerParts) == 0 {
			answerParts = []string{pair.Answer}
		}
		for partIndex, part := range answerParts {
			partText := formatFAQPairText(pair, part)
			if partText == "" {
				continue
			}
			partSource := pair.SourcePath
			if len(answerParts) > 1 {
				partSource = fmt.Sprintf("%s#part%d", pair.SourcePath, partIndex+1)
			}
			rows = append(rows, chunkRow{
				ID:           stableID("chunk", version.ID, fmt.Sprint(childOrdinal), partText),
				ParentID:     parentID,
				Content:      partText,
				ContentHash:  hashString(partText),
				HeadingPath:  pair.HeadingPath,
				PageNumber:   pair.PageNumber,
				SourcePath:   partSource,
				StartOffset:  pair.StartOffset,
				EndOffset:    pair.EndOffset,
				Ordinal:      childOrdinal,
				IndexRole:    IndexRoleBoth,
				TableAssetID: "",
			})
			childOrdinal++
		}
	}

	// Preserve non-FAQ blocks (e.g., an accompanying non-FAQ reference table).
	// Standalone structural headings and horizontal rules carry no independent
	// evidence once FAQ pairs are extracted and would otherwise become tiny
	// orphan chunks.
	for blockIndex, block := range blocks {
		if extracted.consumedBlocks[blockIndex] {
			continue
		}
		if block.Kind == "heading" || isHorizontalRule(strings.TrimSpace(block.Text)) {
			continue
		}
		assetID := blockAsset[blockIndex]
		planned := planBlockChunks(block, assetByID[assetID], indexMode, chunker, emittedSummary, coverage)
		nonEmpty := make([]plannedChunk, 0, len(planned))
		for _, item := range planned {
			if item.content != "" {
				nonEmpty = append(nonEmpty, item)
			}
		}
		if len(nonEmpty) == 0 {
			continue
		}
		parentID := stableID("parent", version.ID, fmt.Sprint(parentOrdinal), block.Text)
		rows = append(rows, chunkRow{
			ID:           parentID,
			Content:      block.Text,
			ContentHash:  hashString(block.Text),
			HeadingPath:  block.HeadingPath,
			PageNumber:   block.PageNumber,
			SourcePath:   block.SourcePath,
			StartOffset:  block.StartOffset,
			EndOffset:    block.EndOffset,
			Ordinal:      parentOrdinal,
			IndexRole:    IndexRoleBoth,
			TableAssetID: assetID,
		})
		parentOrdinal++
		for _, item := range nonEmpty {
			sourcePath := block.SourcePath
			if item.sourcePath != "" {
				sourcePath = item.sourcePath
			}
			rows = append(rows, chunkRow{
				ID:           stableID("chunk", version.ID, fmt.Sprint(childOrdinal), item.content),
				ParentID:     parentID,
				Content:      item.content,
				ContentHash:  hashString(item.content),
				HeadingPath:  block.HeadingPath,
				PageNumber:   block.PageNumber,
				SourcePath:   sourcePath,
				StartOffset:  block.StartOffset,
				EndOffset:    block.EndOffset,
				Ordinal:      childOrdinal,
				IndexRole:    item.role,
				TableAssetID: assetID,
			})
			childOrdinal++
		}
	}
	return rows
}

func filterNonFAQSheets(sheets []SheetMeta, consumedSheets map[string]bool) []SheetMeta {
	if len(sheets) == 0 || len(consumedSheets) == 0 {
		return sheets
	}
	kept := make([]SheetMeta, 0, len(sheets))
	for _, meta := range sheets {
		name := meta.Name
		if name == "" {
			name = "default"
		}
		if consumedSheets[name] {
			continue
		}
		kept = append(kept, meta)
	}
	return kept
}

func filterNonFAQTableBlocks(blocks []DocumentBlock, consumedBlocks map[int]bool) []DocumentBlock {
	if len(blocks) == 0 || len(consumedBlocks) == 0 {
		return blocks
	}
	filtered := make([]DocumentBlock, len(blocks))
	for i, block := range blocks {
		if consumedBlocks[i] {
			// Blank out consumed FAQ blocks so buildTableAssets skips them while
			// preserving original block indices for any remaining tables.
			continue
		}
		filtered[i] = block
	}
	return filtered
}
