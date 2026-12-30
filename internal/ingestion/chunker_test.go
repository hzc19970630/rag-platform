package ingestion

import (
	"strings"
	"testing"
)

func joinRunes(parts []string) string { return strings.Join(parts, "") }

func runeLen(value string) int { return len([]rune(value)) }

func TestRuneChunkerKeepsShortBlockIntact(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 100, Overlap: 10})
	block := strings.Repeat("短", 50)
	parts := chunker.Split(block)
	if len(parts) != 1 || parts[0] != block {
		t.Fatalf("expected single unchanged chunk, got %d parts", len(parts))
	}
}

func TestRuneChunkerRespectsSizeWithoutMarkers(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 100, Overlap: 20})
	block := strings.Repeat("a", 250)
	parts := chunker.Split(block)
	if len(parts) < 3 {
		t.Fatalf("expected at least 3 parts for 250 runes at size 100, got %d", len(parts))
	}
	for index, part := range parts {
		if runeLen(part) > 100 {
			t.Fatalf("part %d exceeds size: %d", index, runeLen(part))
		}
	}
	// Overlapping windows must still cover the original content.
	if !strings.HasSuffix(block, parts[len(parts)-1]) {
		t.Fatalf("last part is not the tail of the block")
	}
}

func TestRuneChunkerPrefersMarkerBoundary(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 100, Overlap: 20, Markers: []string{"\n\n"}})
	paragraph := strings.Repeat("x", 40)
	block := paragraph + "\n\n" + strings.Repeat("y", 200)
	parts := chunker.Split(block)
	if len(parts) < 2 {
		t.Fatalf("expected marker to produce a boundary, got %d parts", len(parts))
	}
	if !strings.HasSuffix(parts[0], "\n\n") {
		t.Fatalf("first chunk should end at the marker, got %q tail", parts[0][len(parts[0])-4:])
	}
}

func TestRuneChunkerMergesSmallTail(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 100, Overlap: 0, MinSize: 40})
	block := strings.Repeat("a", 100) + strings.Repeat("b", 10)
	parts := chunker.Split(block)
	if len(parts) != 1 {
		t.Fatalf("expected the 10-rune tail to merge, got %d parts", len(parts))
	}
	if joinRunes(parts) != block {
		t.Fatalf("merge lost content")
	}
}

func TestRuneChunkerDropsOverlapWhenMarkerUsed(t *testing.T) {
	// With a marker at every boundary, whole paragraphs must not be duplicated
	// by the fixed overlap window.
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 50, Overlap: 20, Markers: []string{"\n\n"}})
	block := strings.Repeat("x", 40) + "\n\n" + strings.Repeat("y", 40) + "\n\n" + strings.Repeat("z", 40)
	parts := chunker.Split(block)
	if joined := joinRunes(parts); strings.Count(joined, "\n\n") != 2 {
		t.Fatalf("marker should appear exactly twice, got %d", strings.Count(joined, "\n\n"))
	}
}

func TestRuneChunkerEmptyInput(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 100})
	if parts := chunker.Split(""); parts != nil {
		t.Fatalf("expected nil for empty input")
	}
}

func TestCoalesceShortParagraphBlocks(t *testing.T) {
	chunker := NewRuneChunker(RuneChunkerOptions{Size: 40, Overlap: 0})
	blocks := []DocumentBlock{
		{BlockID: "h1", Kind: "heading", Text: "Intro", HeadingPath: "Intro", PageNumber: 1, StartOffset: 0, EndOffset: 5},
		{BlockID: "p1", Kind: "paragraph", Text: "First short line.", HeadingPath: "Intro", PageNumber: 1, StartOffset: 6, EndOffset: 23},
		{BlockID: "p2", Kind: "paragraph", Text: "Second line.", HeadingPath: "Intro", PageNumber: 1, StartOffset: 24, EndOffset: 36},
		{BlockID: "p3", Kind: "paragraph", Text: "Third line exceeds forty.", HeadingPath: "Intro", PageNumber: 1, StartOffset: 37, EndOffset: 62},
		{BlockID: "p4", Kind: "paragraph", Text: "Page two line.", HeadingPath: "Intro", PageNumber: 2, StartOffset: 63, EndOffset: 77},
		{BlockID: "p5", Kind: "paragraph", Text: "Other heading.", HeadingPath: "Details", PageNumber: 2, StartOffset: 78, EndOffset: 92},
		{BlockID: "p6", Kind: "paragraph", Text: "OCR text.", HeadingPath: "Details", PageNumber: 2, SourcePath: "ocr:page:2", StartOffset: 93, EndOffset: 102},
		{BlockID: "t1", Kind: "table", Text: "a | b\n1 | 2", HeadingPath: "Details", PageNumber: 2, StartOffset: 103, EndOffset: 114},
	}

	merged := coalesceShortParagraphBlocks(blocks, chunker)
	// p1 (17) + "\n\n" (2) + p2 (12) = 31 <= 40 -> merged!
	// adding p3 (25) would be 58 > 40 -> separate block!
	// p4 has different PageNumber -> separate!
	// p5 has different HeadingPath -> separate!
	// p6 has ocr: SourcePath -> separate from non-OCR p5!
	// h1 and t1 are non-paragraph -> untouched!
	if len(merged) != 7 {
		t.Fatalf("coalesced blocks = %d, want 7: %+v", len(merged), merged)
	}
	if merged[0].Kind != "heading" || merged[0].Text != "Intro" {
		t.Fatalf("heading block altered: %+v", merged[0])
	}
	if merged[1].Text != "First short line.\n\nSecond line." || merged[1].StartOffset != 6 || merged[1].EndOffset != 36 {
		t.Fatalf("merged paragraph block = %+v", merged[1])
	}
	if merged[2].Text != "Third line exceeds forty." {
		t.Fatalf("overflow paragraph block = %+v", merged[2])
	}
	if merged[3].PageNumber != 2 || merged[4].HeadingPath != "Details" || merged[5].SourcePath != "ocr:page:2" || merged[6].Kind != "table" {
		t.Fatalf("boundary preservation failed: %+v", merged[3:])
	}
}
