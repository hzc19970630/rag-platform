package ingestion

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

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
