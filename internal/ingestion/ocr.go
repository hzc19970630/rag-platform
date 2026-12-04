package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// OCRPromptVersion invalidates cached transcriptions when the instruction
// changes. Bump it together with any edit to ocrInstruction.
const OCRPromptVersion = "b7a-ocr-v1"

const ocrInstruction = "你是文档转录器。只输出图片中的文字，按自然阅读顺序逐行转录；表格行用 | 分隔列，保留数字与换行。不要解释、不要总结、不要添加任何标记；图片中没有可读文字时输出空字符串。"

// Skip reasons shared by the reader summary and the transcriber. The worker
// records them verbatim in the page coverage manifest.
const (
	OCRSkipVisionUnavailable = "vision_unavailable"
	OCRSkipTimeout           = "ocr_timeout"
	OCRSkipError             = "ocr_error"
	OCRSkipBudgetExhausted   = "ocr_budget_exhausted"
	// OCRSkipNotRequested comes from the reader when the caller passed no sink.
	OCRSkipNotRequested = "ocr_not_requested"
)

// Coverage sources for one page.
const (
	CoverageSourceText         = "text"
	CoverageSourceChart        = "chart"
	CoverageSourceOCR          = "ocr"
	CoverageSourceMediaSkipped = "media_skipped"
)

// OCRTranscript is the outcome for one rendered page. A non-empty SkipReason
// means the page produced no searchable text.
type OCRTranscript struct {
	Text       string
	Model      string
	SkipReason string
}

// OCRTranscriber turns one rendered page into text. Implementations own model
// selection, caching and skip classification; the pipeline only records the
// outcome in the coverage manifest.
type OCRTranscriber interface {
	Transcribe(ctx context.Context, tenantID, contentHash string, page OCRPage) OCRTranscript
}

// PageCoverageEntry is one row of the per-page manifest stored on the version.
type PageCoverageEntry struct {
	Page   int    `json:"page"`
	Source string `json:"source"`
	Reason string `json:"reason,omitempty"`
	Model  string `json:"model,omitempty"`
}

type VisionOCRTranscriberOptions struct {
	DB      *gorm.DB
	Chatter model.Chatter
	// Model is the catalog chat model that declares supportsVision.
	Model string
	// PageTimeout bounds one page transcription; zero disables it.
	PageTimeout time.Duration
	// PromptVersion overrides OCRPromptVersion; empty uses the constant.
	PromptVersion string
}

type visionOCRTranscriber struct {
	db            *gorm.DB
	chatter       model.Chatter
	model         string
	pageTimeout   time.Duration
	promptVersion string
}

// NewVisionOCRTranscriber builds the vision-model OCR implementation used by
// the worker. It caches one transcription per (tenant, content hash, page,
// model, prompt version) so rebuilds and re-uploads do not pay twice.
func NewVisionOCRTranscriber(options VisionOCRTranscriberOptions) OCRTranscriber {
	version := strings.TrimSpace(options.PromptVersion)
	if version == "" {
		version = OCRPromptVersion
	}
	return &visionOCRTranscriber{
		db: options.DB, chatter: options.Chatter,
		model: strings.TrimSpace(options.Model), pageTimeout: options.PageTimeout,
		promptVersion: version,
	}
}

func (t *visionOCRTranscriber) Transcribe(ctx context.Context, tenantID, contentHash string, page OCRPage) OCRTranscript {
	if t.chatter == nil || t.model == "" {
		return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}
	}
	if !model.ChatterSupportsVisionFor(ctx, t.chatter, t.model) {
		return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}
	}
	if text, ok := t.cached(ctx, tenantID, contentHash, page.PageNumber); ok {
		return OCRTranscript{Text: text, Model: t.model}
	}
	if t.pageTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.pageTimeout)
		defer cancel()
	}
	response, err := t.chatter.Complete(ctx, model.ChatRequest{
		SystemInstruction: ocrInstruction,
		ContextTemplate:   "{{query}}",
		Query:             "转录这一页",
		Model:             t.model,
		MaxTokens:         4096,
		Images:            []model.ImagePart{{MimeType: page.MimeType, Content: page.Content}},
	})
	if err != nil {
		switch {
		case errors.Is(err, model.ErrVisionUnsupported):
			return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			return OCRTranscript{SkipReason: OCRSkipTimeout}
		default:
			return OCRTranscript{SkipReason: OCRSkipError}
		}
	}
	text := sanitizeOCRText(response.Text)
	t.store(ctx, tenantID, contentHash, page.PageNumber, text, response.PromptTokens, response.CompletionTokens)
	return OCRTranscript{Text: text, Model: t.model}
}

func (t *visionOCRTranscriber) cached(ctx context.Context, tenantID, contentHash string, page int) (string, bool) {
	if t.db == nil || strings.TrimSpace(contentHash) == "" {
		return "", false
	}
	var entry models.OcrCache
	err := tenantdb.MustScoped(t.db.WithContext(ctx), tenantID).
		Where("content_hash = ? AND page = ? AND model = ? AND prompt_version = ?",
			contentHash, page, t.model, t.promptVersion).
		Take(&entry).Error
	if err != nil {
		return "", false
	}
	return entry.Text, true
}

func (t *visionOCRTranscriber) store(ctx context.Context, tenantID, contentHash string, page int, text string, promptTokens, completionTokens int) {
	if t.db == nil || strings.TrimSpace(contentHash) == "" {
		return
	}
	now := time.Now()
	entry := models.OcrCache{
		TenantID: tenantID, ContentHash: contentHash, Page: page,
		Model: t.model, PromptVersion: t.promptVersion, Text: text,
		PromptTokens: promptTokens, CompletionTokens: completionTokens,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := tenantdb.MustScoped(t.db.WithContext(ctx), tenantID).
		Clauses(clause.OnConflict{DoNothing: true}).Create(&entry).Error; err != nil {
		// Cache writes are best effort; a failure must not fail ingestion.
		return
	}
}

// mergeOCRBlocks interleaves transcribed pages into the reader's blocks by page
// number; non-paginated documents keep their original order.
func mergeOCRBlocks(blocks, extra []DocumentBlock) []DocumentBlock {
	if len(extra) == 0 {
		return blocks
	}
	merged := make([]DocumentBlock, 0, len(blocks)+len(extra))
	merged = append(merged, blocks...)
	merged = append(merged, extra...)
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].PageNumber < merged[j].PageNumber })
	return merged
}

// buildPageCoverage merges text pages, OCR outcomes and reader skips into one
// per-page manifest. Pages without an entry are not padded.
func buildPageCoverage(result ParseResult, transcripts map[int]OCRTranscript, ocrDisabled bool) []PageCoverageEntry {
	entries := map[int]PageCoverageEntry{}
	chartPages := map[int]bool{}
	for _, block := range result.Blocks {
		if block.PageNumber <= 0 || strings.HasPrefix(block.SourcePath, "ocr:page:") {
			continue
		}
		isChart := strings.HasPrefix(block.SourcePath, "chart:")
		if isChart {
			chartPages[block.PageNumber] = true
		}
		existing, exists := entries[block.PageNumber]
		if exists {
			if !isChart && existing.Source == CoverageSourceChart {
				entries[block.PageNumber] = PageCoverageEntry{Page: block.PageNumber, Source: CoverageSourceText}
			}
			continue
		}
		source := CoverageSourceText
		if isChart {
			source = CoverageSourceChart
		}
		entries[block.PageNumber] = PageCoverageEntry{Page: block.PageNumber, Source: source}
	}
	add := func(entry PageCoverageEntry) {
		if existing, ok := entries[entry.Page]; ok && existing.Source == CoverageSourceText {
			return
		}
		entries[entry.Page] = entry
	}
	for _, skip := range result.SkippedOCRPages {
		reason := skip.Reason
		if reason == OCRSkipNotRequested && ocrDisabled {
			reason = OCRSkipVisionUnavailable
		}
		add(PageCoverageEntry{Page: skip.PageNumber, Source: CoverageSourceMediaSkipped, Reason: reason})
	}
	for page, transcript := range transcripts {
		if transcript.SkipReason != "" {
			add(PageCoverageEntry{Page: page, Source: CoverageSourceMediaSkipped, Reason: transcript.SkipReason})
			continue
		}
		add(PageCoverageEntry{Page: page, Source: CoverageSourceOCR, Model: transcript.Model})
	}
	pageSet := map[int]bool{}
	for page := range entries {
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
		entry, ok := entries[page]
		if ok {
			coverage = append(coverage, entry)
		}
		if chartPages[page] && (!ok || entry.Source != CoverageSourceChart) {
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
