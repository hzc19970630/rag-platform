package ingestion

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type scriptedVisionChatter struct {
	calls int
	text  string
	err   error
	last  model.ChatRequest
}

func (c *scriptedVisionChatter) Name() string { return "vision-test" }

func (c *scriptedVisionChatter) SupportsVision() bool { return true }

func (c *scriptedVisionChatter) SupportsVisionModel(context.Context, string) bool { return true }

func (c *scriptedVisionChatter) Complete(_ context.Context, request model.ChatRequest) (model.ChatResponse, error) {
	c.calls++
	c.last = request
	if c.err != nil {
		return model.ChatResponse{}, c.err
	}
	return model.ChatResponse{Text: c.text, Model: "vision-test", PromptTokens: 11, CompletionTokens: 5}, nil
}

func openOCRTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.OcrCache{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	return db
}

func TestVisionOCRTranscriberCachesAndClassifies(t *testing.T) {
	db := openOCRTestDB(t)
	chatter := &scriptedVisionChatter{text: "```text\nA公司 华东 100\n```"}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: chatter, Model: "qwen4-max",
	})
	page := OCRPage{PageNumber: 2, MimeType: "image/jpeg", Content: []byte("jpeg"), Width: 100, Height: 200}
	ctx := context.Background()

	first := transcriber.Transcribe(ctx, "t1", "hash-1", page)
	if first.SkipReason != "" || !strings.Contains(first.Text, "A公司 华东 100") {
		t.Fatalf("first transcript = %+v", first)
	}
	if chatter.calls != 1 || len(chatter.last.Images) != 1 || chatter.last.Images[0].MimeType != "image/jpeg" {
		t.Fatalf("vision request = %+v calls=%d", chatter.last, chatter.calls)
	}

	second := transcriber.Transcribe(ctx, "t1", "hash-1", page)
	if second.Text != first.Text || chatter.calls != 1 {
		t.Fatalf("second transcript did not use the cache: %+v calls=%d", second, chatter.calls)
	}

	timeoutChatter := &scriptedVisionChatter{err: context.DeadlineExceeded}
	timeout := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: timeoutChatter, Model: "qwen4-max"})
	if result := timeout.Transcribe(ctx, "t1", "hash-1", OCRPage{PageNumber: 3}); result.SkipReason != OCRSkipTimeout {
		t.Fatalf("timeout skip = %+v", result)
	}

	unsupported := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: &scriptedVisionChatter{err: model.ErrVisionUnsupported}, Model: "qwen4-max",
	})
	if result := unsupported.Transcribe(ctx, "t1", "hash-1", OCRPage{PageNumber: 4}); result.SkipReason != OCRSkipVisionUnavailable {
		t.Fatalf("unsupported skip = %+v", result)
	}

	disabled := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db})
	if result := disabled.Transcribe(ctx, "t1", "hash-1", OCRPage{PageNumber: 5}); result.SkipReason != OCRSkipVisionUnavailable {
		t.Fatalf("disabled skip = %+v", result)
	}
	if _, err := db.Model(&models.OcrCache{}).Where("page = ?", 2).Rows(); err != nil {
		t.Fatalf("cache rows: %v", err)
	}
}

func TestBuildPageCoverageMergesSources(t *testing.T) {
	result := ParseResult{
		Blocks: []DocumentBlock{
			{PageNumber: 1, Kind: "paragraph", Text: "native", SourcePath: "page:1"},
			{PageNumber: 2, Kind: "paragraph", Text: "ocr", SourcePath: "ocr:page:2"},
			{PageNumber: 5, Kind: "paragraph", Text: "Revenue: Q1=120", SourcePath: "chart:ppt/charts/chart1.xml"},
		},
		SkippedOCRPages: []OCRPageSkip{
			{PageNumber: 3, Reason: OCRSkipBudgetExhausted},
			{PageNumber: 4, Reason: OCRSkipNotRequested},
		},
	}
	coverage := buildPageCoverage(result, map[int]OCRTranscript{
		2: {Text: "ocr", Model: "qwen4-max"},
	}, true)
	if len(coverage) != 5 {
		t.Fatalf("coverage = %+v", coverage)
	}
	if coverage[4].Page != 5 || coverage[4].Source != CoverageSourceChart {
		t.Fatalf("page 5 = %+v", coverage[4])
	}
	if coverage[0].Page != 1 || coverage[0].Source != CoverageSourceText {
		t.Fatalf("page 1 = %+v", coverage[0])
	}
	if coverage[1].Page != 2 || coverage[1].Source != CoverageSourceOCR || coverage[1].Model != "qwen4-max" {
		t.Fatalf("page 2 = %+v", coverage[1])
	}
	if coverage[2].Page != 3 || coverage[2].Source != CoverageSourceMediaSkipped || coverage[2].Reason != OCRSkipBudgetExhausted {
		t.Fatalf("page 3 = %+v", coverage[2])
	}
	if coverage[3].Page != 4 || coverage[3].Reason != OCRSkipVisionUnavailable {
		t.Fatalf("page 4 = %+v", coverage[3])
	}
}

func TestBuildPageCoverageKeepsChartBesideText(t *testing.T) {
	result := ParseResult{
		Blocks: []DocumentBlock{
			{PageNumber: 1, Kind: "paragraph", Text: "slide", SourcePath: "page:1"},
			{PageNumber: 1, Kind: "paragraph", Text: "Revenue: Q1=120", SourcePath: "chart:ppt/charts/chart1.xml"},
		},
	}
	coverage := buildPageCoverage(result, nil, false)
	if len(coverage) != 2 {
		t.Fatalf("coverage = %+v", coverage)
	}
	if coverage[0].Page != 1 || coverage[0].Source != CoverageSourceText {
		t.Fatalf("text entry = %+v", coverage[0])
	}
	if coverage[1].Page != 1 || coverage[1].Source != CoverageSourceChart {
		t.Fatalf("chart entry = %+v", coverage[1])
	}
}
