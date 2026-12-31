package ingestion

import (
	"fmt"
	"strings"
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
	tablePairs, tableConsumed, tableSheets := extractTableFAQPairs(blocks, &nextOrdinal)
	if len(tablePairs) > 0 {
		result.pairs = append(result.pairs, tablePairs...)
		for idx := range tableConsumed {
			result.consumedBlocks[idx] = true
		}
		for sheet := range tableSheets {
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
	if chunker == nil {
		return defaultMaxFAQPairRunes
	}
	if sc, ok := chunker.(SizedChunker); ok && sc.ChunkSize() > 0 {
		limit := sc.ChunkSize() * 2
		if limit < 600 {
			limit = 600
		}
		return limit
	}
	if tc, ok := chunker.(TokenBudgetChunker); ok && tc.TargetTokens() > 0 {
		limit := tc.TargetTokens() * 4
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
