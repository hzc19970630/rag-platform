package ingestion

import (
	"encoding/json"
	"sort"
	"strings"
)

// mergeOCRBlocks interleaves transcribed pages and embedded visual blocks into the
// reader's blocks by page number while dropping replaced raw paragraphs on pages
// where full-page layout vision reconstruction succeeded.
func mergeOCRBlocks(blocks, extra []DocumentBlock, replacedLayoutPages map[int]bool) []DocumentBlock {
	if len(extra) == 0 && len(replacedLayoutPages) == 0 {
		return blocks
	}
	filtered := make([]DocumentBlock, 0, len(blocks)+len(extra))
	for _, block := range blocks {
		if block.PageNumber > 0 && replacedLayoutPages[block.PageNumber] && block.Kind != "table" && !strings.HasPrefix(block.SourcePath, "chart:") && !strings.HasPrefix(block.SourcePath, "smartart:") {
			continue
		}
		filtered = append(filtered, block)
	}
	filtered = append(filtered, extra...)
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].PageNumber < filtered[j].PageNumber })
	return filtered
}

// buildPageCoverage merges text pages, OCR outcomes and reader skips into one
// per-page manifest. Pages without an entry are not padded; mixed pages keep both
// native text and vision outcomes when embedded images were enriched via vision.
func buildPageCoverage(result ParseResult, outcomes []OCROutcome, ocrDisabled bool) []PageCoverageEntry {
	textEntries := map[int]PageCoverageEntry{}
	chartPages := map[int]bool{}
	for _, block := range result.Blocks {
		if block.PageNumber <= 0 || strings.HasPrefix(block.SourcePath, "ocr:") {
			continue
		}
		isChart := strings.HasPrefix(block.SourcePath, "chart:")
		if isChart {
			chartPages[block.PageNumber] = true
		}
		existing, exists := textEntries[block.PageNumber]
		if exists {
			if !isChart && existing.Source == CoverageSourceChart {
				textEntries[block.PageNumber] = PageCoverageEntry{Page: block.PageNumber, Source: CoverageSourceText}
			}
			continue
		}
		source := CoverageSourceText
		if isChart {
			source = CoverageSourceChart
		}
		textEntries[block.PageNumber] = PageCoverageEntry{Page: block.PageNumber, Source: source}
	}

	ocrByPage := map[int]PageCoverageEntry{}
	for _, skip := range result.SkippedOCRPages {
		if skip.PageNumber <= 0 {
			continue
		}
		reason := skip.Reason
		if reason == OCRSkipNotRequested && ocrDisabled {
			reason = OCRSkipVisionUnavailable
		}
		ocrByPage[skip.PageNumber] = PageCoverageEntry{Page: skip.PageNumber, Source: CoverageSourceMediaSkipped, Reason: reason}
	}
	for _, outcome := range outcomes {
		if outcome.PageNumber <= 0 {
			continue
		}
		if outcome.Transcript.SkipReason != "" {
			if _, exists := ocrByPage[outcome.PageNumber]; !exists || ocrByPage[outcome.PageNumber].Source != CoverageSourceOCR {
				ocrByPage[outcome.PageNumber] = PageCoverageEntry{Page: outcome.PageNumber, Source: CoverageSourceMediaSkipped, Reason: outcome.Transcript.SkipReason}
			}
			continue
		}
		ocrByPage[outcome.PageNumber] = PageCoverageEntry{Page: outcome.PageNumber, Source: CoverageSourceOCR, Reason: outcome.Reason, Model: outcome.Transcript.Model}
	}

	pageSet := map[int]bool{}
	for page := range textEntries {
		pageSet[page] = true
	}
	for page := range ocrByPage {
		pageSet[page] = true
	}
	for page := range chartPages {
		pageSet[page] = true
	}
	pages := make([]int, 0, len(pageSet))
	for page := range pageSet {
		pages = append(pages, page)
	}
	sort.Ints(pages)
	coverage := make([]PageCoverageEntry, 0, len(pages))
	for _, page := range pages {
		textEntry, hasText := textEntries[page]
		if hasText {
			coverage = append(coverage, textEntry)
		}
		if ocrEntry, hasOCR := ocrByPage[page]; hasOCR {
			coverage = append(coverage, ocrEntry)
		}
		if chartPages[page] && (!hasText || textEntry.Source != CoverageSourceChart) {
			coverage = append(coverage, PageCoverageEntry{Page: page, Source: CoverageSourceChart})
		}
	}
	return coverage
}

// parsePageCoverage decodes the persisted manifest; invalid JSON means no
// coverage (older versions or a failed write), never an error.
func parsePageCoverage(raw string) []PageCoverageEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var entries []PageCoverageEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	return entries
}

// sanitizeOCRText strips code fences and surrounding whitespace some models add
// despite the instruction.
func sanitizeOCRText(raw string) string {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "```") {
		if index := strings.Index(text, "\n"); index >= 0 {
			text = text[index+1:]
		}
		text = strings.TrimSuffix(strings.TrimSpace(text), "```")
	}
	return strings.TrimSpace(text)
}
