package ingestion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type scriptedVisionChatter struct {
	calls           int
	text            string
	err             error
	last            model.ChatRequest
	sawVisionTenant string
	sawChatTenant   string
}

func (c *scriptedVisionChatter) Name() string { return "vision-test" }

func (c *scriptedVisionChatter) SupportsVision() bool { return true }

func (c *scriptedVisionChatter) SupportsVisionModel(ctx context.Context, _ string) bool {
	c.sawVisionTenant, _ = tenantdb.TenantFrom(ctx)
	return true
}

func (c *scriptedVisionChatter) Complete(ctx context.Context, request model.ChatRequest) (model.ChatResponse, error) {
	c.calls++
	c.last = request
	c.sawChatTenant, _ = tenantdb.TenantFrom(ctx)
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
	coverage := buildPageCoverage(result, []OCROutcome{
		{PageNumber: 2, Reason: "scanned_pdf", Transcript: OCRTranscript{Text: "ocr", Model: "qwen4-max"}},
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

func TestVisionOCRTranscriberDualStrategyAndEmbeddedCache(t *testing.T) {
	db := openOCRTestDB(t)
	chatter := &scriptedVisionChatter{text: "### 架构说明\n| 服务 | 端口 |\n| --- | --- |\n| api | 8080 |"}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: chatter, Model: "qwen4-max",
	})
	ctx := context.Background()

	// Embedded image #1 in a DOCX (page 0) uses describe prompt + image-hash cache key.
	img1 := OCRPage{
		PageNumber: 0, MimeType: "image/png", Content: []byte("diagram-one"),
		Reason: "embedded_image", VisionMode: "describe", SourcePath: "docx:word/media/image1.png",
	}
	img2 := OCRPage{
		PageNumber: 0, MimeType: "image/png", Content: []byte("diagram-two"),
		Reason: "embedded_image", VisionMode: "describe", SourcePath: "docx:word/media/image2.png",
	}
	layoutPage := OCRPage{
		PageNumber: 3, MimeType: "image/jpeg", Content: []byte("layout-page"),
		Reason: "mixed_pdf_layout", VisionMode: "layout", SourcePath: "pdf:page:3:layout",
	}

	res1 := transcriber.Transcribe(ctx, "t1", "doc-hash-1", img1)
	if res1.SkipReason != "" || !strings.Contains(chatter.last.SystemInstruction, "视觉与图文解析器") {
		t.Fatalf("img1 = %+v instruction=%q", res1, chatter.last.SystemInstruction)
	}
	// Second distinct embedded image on page 0 must NOT collide in ocr_cache.
	res2 := transcriber.Transcribe(ctx, "t1", "doc-hash-1", img2)
	if res2.SkipReason != "" || chatter.calls != 2 {
		t.Fatalf("img2 expected miss on distinct image bytes: %+v calls=%d", res2, chatter.calls)
	}
	// Same embedded image in another doc reuses image-hash cache cleanly.
	res1Cached := transcriber.Transcribe(ctx, "t1", "doc-hash-other", img1)
	if res1Cached.Text != res1.Text || chatter.calls != 2 {
		t.Fatalf("expected cache reuse across documents for identical embedded image: calls=%d", chatter.calls)
	}
	// Mixed layout mode selects layout prompt and isolates cache from strict ocr mode.
	_ = transcriber.Transcribe(ctx, "t1", "doc-hash-1", OCRPage{PageNumber: 3, MimeType: "image/jpeg", Content: []byte("scan-3"), Reason: "scanned_pdf"})
	resLayout := transcriber.Transcribe(ctx, "t1", "doc-hash-1", layoutPage)
	if resLayout.SkipReason != "" || !strings.Contains(chatter.last.SystemInstruction, "版面与图文还原器") || chatter.calls != 4 {
		t.Fatalf("layout = %+v calls=%d instruction=%q", resLayout, chatter.calls, chatter.last.SystemInstruction)
	}
}

func TestMergeOCRBlocksAndMultilineNormalization(t *testing.T) {
	blocks := []DocumentBlock{
		{BlockID: "p1", Kind: "paragraph", Text: "intro", PageNumber: 1, SourcePath: "page:1"},
		{BlockID: "p2-bad", Kind: "paragraph", Text: "garbled", PageNumber: 2, SourcePath: "page:2"},
		{BlockID: "p2-tbl", Kind: "table", Text: "A | B\n1 | 2", PageNumber: 2, SourcePath: "sheet:第2页 表格1!A2:B2"},
	}
	extra := []DocumentBlock{
		{BlockID: "ocr-2", Kind: "paragraph", Text: "# 标题\n\n| 列1 | 列2 |\n| --- | --- |\n| x | 10 |", PageNumber: 2, SourcePath: "ocr:pdf:page:2:layout"},
	}
	merged := mergeOCRBlocks(blocks, extra, map[int]bool{2: true})
	if len(merged) != 3 {
		t.Fatalf("merged = %+v", merged)
	}
	for _, b := range merged {
		if b.BlockID == "p2-bad" {
			t.Fatalf("replaced raw paragraph on page 2 should be dropped: %+v", merged)
		}
	}
	normalizedOCR := cleanNormalizedBlockText(extra[0], "  #   标题 \n\n  |  列1  |  列2  |  \n  |  x  |  10  | ")
	if normalizedOCR != "# 标题\n\n| 列1 | 列2 |\n| x | 10 |" {
		t.Fatalf("unexpected multiline normalized text: %q", normalizedOCR)
	}
}

func TestBuildPageCoverageMixedTextAndEmbeddedOCR(t *testing.T) {
	result := ParseResult{
		Blocks: []DocumentBlock{
			{PageNumber: 1, Kind: "paragraph", Text: "caption", SourcePath: "page:1"},
			{PageNumber: 1, Kind: "paragraph", Text: "diagram summary", SourcePath: "ocr:pdf:page:1:image:1"},
		},
	}
	coverage := buildPageCoverage(result, []OCROutcome{
		{PageNumber: 1, Reason: "embedded_image", SourcePath: "ocr:pdf:page:1:image:1", Transcript: OCRTranscript{Text: "diagram summary", Model: "qwen4-max"}},
	}, false)
	if len(coverage) != 2 || coverage[0].Source != CoverageSourceText || coverage[1].Source != CoverageSourceOCR || coverage[1].Reason != "embedded_image" {
		t.Fatalf("mixed coverage = %+v", coverage)
	}
}

func TestVisionOCRTranscriberResolvesTenantModelDynamically(t *testing.T) {
	db := openOCRTestDB(t)
	chatter := &scriptedVisionChatter{text: "dynamic ocr"}
	activeByTenant := map[string]string{"t-custom": "qwen4-max", "t-off": ""}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: chatter, Model: "fallback-vision",
		ModelResolver: func(_ context.Context, tenantID string) (string, error) {
			return activeByTenant[tenantID], nil
		},
	})
	checker := transcriber.(interface {
		EnabledFor(context.Context, string) bool
	})
	ctx := context.Background()

	if !checker.EnabledFor(ctx, "t-custom") {
		t.Fatal("expected t-custom OCR enabled")
	}
	if checker.EnabledFor(ctx, "t-off") {
		t.Fatal("expected t-off OCR disabled")
	}
	got := transcriber.Transcribe(ctx, "t-custom", "h1", OCRPage{PageNumber: 1, MimeType: "image/jpeg", Content: []byte("img")})
	if got.SkipReason != "" || got.Model != "qwen4-max" || chatter.last.Model != "qwen4-max" {
		t.Fatalf("custom tenant transcribe = %+v last=%+v", got, chatter.last)
	}
	if chatter.sawVisionTenant != "t-custom" || chatter.sawChatTenant != "t-custom" {
		t.Fatalf("expected tenant scope propagated to chatter, vision=%q chat=%q", chatter.sawVisionTenant, chatter.sawChatTenant)
	}
	skipped := transcriber.Transcribe(ctx, "t-off", "h1", OCRPage{PageNumber: 1, MimeType: "image/jpeg", Content: []byte("img")})
	if skipped.SkipReason != OCRSkipVisionUnavailable {
		t.Fatalf("expected vision_unavailable for disabled tenant, got %+v", skipped)
	}

	fallbackTranscriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB: db, Chatter: chatter, Model: "fallback-vision",
		ModelResolver: func(context.Context, string) (string, error) {
			return "", errors.New("db unavailable")
		},
	})
	fallback := fallbackTranscriber.Transcribe(ctx, "t-err", "h2", OCRPage{PageNumber: 1, MimeType: "image/jpeg", Content: []byte("img2")})
	if fallback.SkipReason != "" || fallback.Model != "fallback-vision" {
		t.Fatalf("expected fallback on resolver error, got %+v", fallback)
	}
}

type flakyVisionChatter struct {
	errs []error
	text string
	seen int
}

func (c *flakyVisionChatter) Name() string { return "flaky-vision" }

func (c *flakyVisionChatter) SupportsVision() bool { return true }

func (c *flakyVisionChatter) Complete(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	c.seen++
	idx := c.seen - 1
	if idx < len(c.errs) && c.errs[idx] != nil {
		return model.ChatResponse{}, c.errs[idx]
	}
	return model.ChatResponse{Text: c.text, Model: "flaky-vision", PromptTokens: 10, CompletionTokens: 4}, nil
}

func TestVisionOCRTranscriberRetriesTransientTimeoutAndRespectsParentCancel(t *testing.T) {
	db := openOCRTestDB(t)
	ctx := context.Background()

	// Single-page timeout on attempt 1 recovers on attempt 2 and writes ocr_cache.
	flakyTimeout := &flakyVisionChatter{
		errs: []error{context.DeadlineExceeded, nil},
		text: "recovered text",
	}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: flakyTimeout, Model: "qwen4-max"})
	page := OCRPage{PageNumber: 7, MimeType: "image/jpeg", Content: []byte("page-7")}
	res := transcriber.Transcribe(ctx, "t1", "hash-retry", page)
	if res.SkipReason != "" || res.Text != "recovered text" || flakyTimeout.seen != 2 {
		t.Fatalf("retry after timeout = %+v calls=%d", res, flakyTimeout.seen)
	}
	cachedRes := transcriber.Transcribe(ctx, "t1", "hash-retry", page)
	if cachedRes.Text != "recovered text" || flakyTimeout.seen != 2 {
		t.Fatalf("expected cached hit after recovery = %+v calls=%d", cachedRes, flakyTimeout.seen)
	}

	// Transient provider error on attempt 1 also recovers on attempt 2.
	flakyErr := &flakyVisionChatter{
		errs: []error{errors.New("429 upstream busy"), nil},
		text: "ok after 429",
	}
	errTranscriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: flakyErr, Model: "qwen4-max"})
	res2 := errTranscriber.Transcribe(ctx, "t1", "hash-retry-2", OCRPage{PageNumber: 8, MimeType: "image/jpeg", Content: []byte("page-8")})
	if res2.SkipReason != "" || res2.Text != "ok after 429" || flakyErr.seen != 2 {
		t.Fatalf("retry after transient error = %+v calls=%d", res2, flakyErr.seen)
	}

	// Permanent ErrVisionUnsupported never retries.
	unsupported := &flakyVisionChatter{errs: []error{model.ErrVisionUnsupported, nil}, text: "should not reach"}
	unsupportedT := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: unsupported, Model: "qwen4-max"})
	if got := unsupportedT.Transcribe(ctx, "t1", "hash-unsupported", OCRPage{PageNumber: 9}); got.SkipReason != OCRSkipVisionUnavailable || unsupported.seen != 1 {
		t.Fatalf("ErrVisionUnsupported must not retry: %+v calls=%d", got, unsupported.seen)
	}

	// Cancelled parent context exits immediately without calling chatter or retrying.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	cancelledChatter := &flakyVisionChatter{text: "should not run"}
	cancelT := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: cancelledChatter, Model: "qwen4-max"})
	if got := cancelT.Transcribe(cancelledCtx, "t1", "hash-cancel", OCRPage{PageNumber: 10}); got.SkipReason != OCRSkipTimeout || cancelledChatter.seen != 0 {
		t.Fatalf("cancelled parent must exit cleanly: %+v calls=%d", got, cancelledChatter.seen)
	}
}

type trackingOCRGovernance struct {
	checkedReqIDs  []string
	recordedReqIDs []string
	releasedReqIDs []string
	releasedCtxErr []error
}

func (g *trackingOCRGovernance) CheckBudget(_ context.Context, _, _, _, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	g.checkedReqIDs = append(g.checkedReqIDs, requestID)
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (g *trackingOCRGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	g.recordedReqIDs = append(g.recordedReqIDs, input.RequestID)
	return nil
}

func (g *trackingOCRGovernance) RecordFallbackAudit(context.Context, string, string, string, string, string, string, string, string) {
}

func (g *trackingOCRGovernance) ReleaseBudgetReservation(ctx context.Context, _, _, requestID string) {
	g.releasedReqIDs = append(g.releasedReqIDs, requestID)
	g.releasedCtxErr = append(g.releasedCtxErr, ctx.Err())
}

func TestVisionOCRPassesUniqueRequestIDAndReleasesReservationOnFailureOrCancel(t *testing.T) {
	// 1. Success passes matching unique non-empty ocrReqID to CheckBudget & RecordUsage (no release).
	gov := &trackingOCRGovernance{}
	okChatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{Text: "hello", Model: req.Model, PromptTokens: 10, CompletionTokens: 5}, nil
		},
	}
	okT := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		Chatter:    okChatter,
		Model:      "vlm-1",
		Governance: gov,
	})
	res := okT.Transcribe(context.Background(), "t1", "h-ok", OCRPage{KnowledgeBaseID: "kb-1", PageNumber: 1, Content: []byte("img")})
	if res.SkipReason != "" || len(gov.checkedReqIDs) != 1 || gov.checkedReqIDs[0] == "" {
		t.Fatalf("expected non-empty ocrReqID on success, res=%+v checked=%v", res, gov.checkedReqIDs)
	}
	if len(gov.recordedReqIDs) != 1 || gov.recordedReqIDs[0] != gov.checkedReqIDs[0] {
		t.Fatalf("RecordUsage must receive matching ocrReqID: checked=%v recorded=%v", gov.checkedReqIDs, gov.recordedReqIDs)
	}
	if len(gov.releasedReqIDs) != 0 {
		t.Fatalf("successful OCR must not release after RecordUsage, got %v", gov.releasedReqIDs)
	}

	// 2. Failure / canceled context releases reservation with uncanceled context!
	failGov := &trackingOCRGovernance{}
	failChatter := &scriptedOCRChatter{
		handle: func(model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{}, errors.New("provider error")
		},
	}
	failT := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		Chatter:    failChatter,
		Model:      "vlm-1",
		Governance: failGov,
	})
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	failRes := failT.Transcribe(cancelledCtx, "t1", "h-fail", OCRPage{KnowledgeBaseID: "kb-1", PageNumber: 2, Content: []byte("img")})
	if failRes.SkipReason != OCRSkipTimeout {
		t.Fatalf("expected timeout skip on canceled ctx, got %+v", failRes)
	}
	if len(failGov.checkedReqIDs) != 1 || len(failGov.releasedReqIDs) != 1 || failGov.releasedReqIDs[0] != failGov.checkedReqIDs[0] {
		t.Fatalf("expected reservation released on cancel/failure: checked=%v released=%v", failGov.checkedReqIDs, failGov.releasedReqIDs)
	}
	if failGov.releasedCtxErr[0] != nil {
		t.Fatalf("release must use context.WithoutCancel, got err=%v", failGov.releasedCtxErr[0])
	}
}
