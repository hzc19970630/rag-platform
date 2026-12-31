package ingestion

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestCoalesceShortParagraphBlocksWithTokenAwareChunker(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 25})
	blocks := []DocumentBlock{
		{BlockID: "h1", Kind: "heading", Text: "Section One", HeadingPath: "Section One", PageNumber: 1, StartOffset: 0, EndOffset: 11},
		{BlockID: "p1", Kind: "paragraph", Text: "Short alpha line.", HeadingPath: "Section One", PageNumber: 1, StartOffset: 12, EndOffset: 29},
		{BlockID: "p2", Kind: "paragraph", Text: "Short beta line.", HeadingPath: "Section One", PageNumber: 1, StartOffset: 30, EndOffset: 46},
		{BlockID: "p3", Kind: "paragraph", Text: strings.Repeat("Overflow paragraph words exceed budget. ", 4), HeadingPath: "Section One", PageNumber: 1, StartOffset: 47, EndOffset: 210},
		{BlockID: "p4", Kind: "paragraph", Text: "Next page paragraph.", HeadingPath: "Section One", PageNumber: 2, StartOffset: 211, EndOffset: 231},
		{BlockID: "p5", Kind: "paragraph", Text: "Different heading.", HeadingPath: "Section Two", PageNumber: 2, StartOffset: 232, EndOffset: 250},
		{BlockID: "p6", Kind: "paragraph", Text: "OCR paragraph.", HeadingPath: "Section Two", PageNumber: 2, SourcePath: "ocr:page:2", StartOffset: 251, EndOffset: 265},
		{BlockID: "c1", Kind: "code", Text: "```go\nreturn 1\n```", HeadingPath: "Section Two", PageNumber: 2, StartOffset: 266, EndOffset: 284},
	}

	merged := coalesceShortParagraphBlocks(blocks, chunker)
	if len(merged) != 7 {
		t.Fatalf("coalesced count = %d, want 7: %+v", len(merged), merged)
	}
	if merged[0].Kind != "heading" {
		t.Fatalf("heading altered: %+v", merged[0])
	}
	if merged[1].Text != "Short alpha line.\n\nShort beta line." || merged[1].StartOffset != 12 || merged[1].EndOffset != 46 {
		t.Fatalf("merged token paragraph = %+v", merged[1])
	}
	if merged[2].BlockID != "p3" || merged[3].PageNumber != 2 || merged[4].HeadingPath != "Section Two" || merged[5].SourcePath != "ocr:page:2" || merged[6].Kind != "code" {
		t.Fatalf("boundary preservation failed: %+v", merged[2:])
	}
}

func TestPlanBlockChunksUsesBlockChunkerAndPreservesCodeFormatting(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 40})
	coverage := newChunkCoverage()

	codeBlock := DocumentBlock{
		Kind:        "code",
		HeadingPath: "KMS / Diagnostics",
		Text:        "```go\nfunc probe() string {\n\tif true {\n\t\treturn \"HTTP [200]\"\n\t}\n\treturn \"HTTP [503]\"\n}\n```",
	}
	planned := planBlockChunks(codeBlock, models.TableAsset{}, IndexModeStandard, chunker, map[string]bool{}, &coverage)
	if len(planned) != 1 {
		t.Fatalf("expected 1 intact code chunk, got %d: %+v", len(planned), planned)
	}
	if !strings.Contains(planned[0].content, "\n\tif true {\n\t\treturn \"HTTP [200]\"\n") {
		t.Fatalf("code indentation and newlines were destroyed:\n%s", planned[0].content)
	}

	longProse := DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "Privacy / Retention",
		Text:        strings.Repeat("Audit trails are stored in immutable WORM object storage for seven years. ", 6),
	}
	prosePlanned := planBlockChunks(longProse, models.TableAsset{}, IndexModeStandard, chunker, map[string]bool{}, &coverage)
	if len(prosePlanned) < 2 {
		t.Fatalf("expected multi-chunk prose split, got %d", len(prosePlanned))
	}
	for i, item := range prosePlanned {
		if item.role != IndexRoleBoth {
			t.Fatalf("chunk %d role = %q, want %q", i, item.role, IndexRoleBoth)
		}
		if !strings.HasPrefix(item.content, "## Privacy / Retention\n") {
			t.Fatalf("chunk %d lost multiline heading breadcrumb:\n%s", i, item.content)
		}
	}

	// Coalesced wrapped Markdown prose lines (joined with "\n\n" by
	// coalesceShortParagraphBlocks) must normalize cleanly to single spaces
	// instead of leaving mid-sentence blank lines, while OCR blocks still keep
	// multiline formatting.
	wrappedProse := DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "Retrieval Handbook / Hybrid recall",
		SourcePath:  "line:5",
		Text:        "The evidence index answers questions with hybrid recall: BM25 keyword scoring runs in\n\nparallel with vector cosine similarity.",
	}
	wrappedPlanned := planBlockChunks(wrappedProse, models.TableAsset{}, IndexModeStandard, chunker, map[string]bool{}, &coverage)
	if len(wrappedPlanned) != 1 {
		t.Fatalf("expected 1 wrapped prose chunk, got %d: %+v", len(wrappedPlanned), wrappedPlanned)
	}
	wantWrapped := "The evidence index answers questions with hybrid recall: BM25 keyword scoring runs in parallel with vector cosine similarity."
	if wrappedPlanned[0].content != wantWrapped {
		t.Fatalf("wrapped prose chunk = %q, want %q", wrappedPlanned[0].content, wantWrapped)
	}

	ocrBlock := DocumentBlock{
		Kind:        "paragraph",
		HeadingPath: "Scanned",
		SourcePath:  "ocr:page:1",
		Text:        "# Heading\n\n| ColA | ColB |\n| 1 | 2 |",
	}
	ocrPlanned := planBlockChunks(ocrBlock, models.TableAsset{}, IndexModeStandard, chunker, map[string]bool{}, &coverage)
	if len(ocrPlanned) != 1 || !strings.Contains(ocrPlanned[0].content, "\n| 1 | 2 |") {
		t.Fatalf("OCR multiline layout was not preserved: %+v", ocrPlanned)
	}
}

func TestDefaultChunkingUsesTokenAwareStrategy(t *testing.T) {
	if DefaultChunking.Strategy() != StrategyTokenAware {
		t.Fatalf("DefaultChunking.Strategy() = %q, want %q", DefaultChunking.Strategy(), StrategyTokenAware)
	}
	w := NewPipelineWorker(nil, nil, nil, nil, nil, nil, 0)
	if _, ok := w.chunker.(TokenAwareChunker); !ok {
		t.Fatalf("NewPipelineWorker default chunker = %T, want TokenAwareChunker", w.chunker)
	}
}
