package ingestion

import (
	"fmt"
	"strings"
)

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

// extractTableFAQPairs extracts structured Q&A pairs from table blocks (CSV,
// XLSX, ET, DOCX/HTML tables) and reports the consumed block indices and fully
// consumed sheet names.
func extractTableFAQPairs(blocks []DocumentBlock, nextOrdinal *int) ([]FAQPair, map[int]bool, map[string]bool) {
	var pairs []FAQPair
	consumedBlocks := map[int]bool{}
	consumedSheets := map[string]bool{}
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
			ordinal := *nextOrdinal
			*nextOrdinal = ordinal + 1
			pairs = append(pairs, FAQPair{
				Question:         question,
				Answer:           answer,
				Category:         category,
				SimilarQuestions: similar,
				Keywords:         keywords,
				HeadingPath:      composeFAQHeading(block.HeadingPath, sheet, category, question),
				SourcePath:       fmt.Sprintf("%s%d!sheet:%s!row:%d", faqPairSourcePrefix, ordinal, sheet, rowNum),
				PageNumber:       block.PageNumber,
				StartOffset:      block.StartOffset,
				EndOffset:        block.EndOffset,
			})
			extractedFromBlock++
		}
		if extractedFromBlock > 0 {
			consumedBlocks[blockIndex] = true
			consumedSheetCandidates[sheet] = true
		} else {
			unconsumedTableSheets[sheet] = true
		}
	}
	for sheet := range consumedSheetCandidates {
		if !unconsumedTableSheets[sheet] {
			consumedSheets[sheet] = true
		}
	}
	return pairs, consumedBlocks, consumedSheets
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
