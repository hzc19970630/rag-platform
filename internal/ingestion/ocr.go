package ingestion

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"gorm.io/gorm"
)

const (
	// OCRPromptVersion invalidates cached transcriptions when the default strict
	// OCR instruction changes.
	OCRPromptVersion        = "b7a-ocr-v1"
	visionDescVersion       = "b7b-vision-desc-v1"
	visionLayoutVersion     = "b7b-vision-layout-v1"
	offlineOCRPromptVersion = "b42-offline-ocr-v1"
	visionModeOCR           = "ocr"
	visionModeDescribe      = "describe"
	visionModeLayout        = "layout"

	ocrMaxAttempts          = 2
	ocrRetryDelay           = 200 * time.Millisecond
	ocrEstimatedImageTokens = 256
)

const (
	ocrInstruction = "你是文档转录器。只输出图片中的文字，按自然阅读顺序逐行转录；表格行用 | 分隔列，保留数字与换行。不要解释、不要总结、不要添加任何标记；图片中没有可读文字时输出空字符串。"

	describeInstruction = "你是文档视觉与图文解析器。请严格基于图片实际内容输出，不要编造未出现的信息：\n1. 先忠实转录图中全部可见文字、数字、字段名与标签；若包含表格请用标准 Markdown 表格（| 分隔列）完整输出。\n2. 若图片包含系统架构图、流程图、拓扑图、统计图表或界面截图，请另起段落简洁说明各模块/步骤、连接流向、核心结论与关键数值关系。\n3. 若图片本身是纯文字扫描件或简单单据，完成第 1 步转录即可，无需冗余解释；图片中无有效可读或视觉信息时输出空字符串。"

	layoutInstruction = "你是文档版面与图文还原器。请严格依据当前页面图像按自然阅读顺序输出清晰 Markdown，不要编造页面不存在的内容：\n1. 按正确阅读顺序（多栏按先左栏后右栏顺序）还原标题层级（# / ##）与正文段落。\n2. 将页面内的表格完整还原为标准 Markdown 表格（| 分隔列），保留全部列名、数字与行列结构。\n3. 若页面内包含流程图、架构图、印章手写批注或示意图，在其对应位置补充描述图示结构、关键文字与核心结论；忽略重复页眉页脚和水印。"
)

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

// OCRTranscribeOptions controls cache behavior for page-level transcription.
type OCRTranscribeOptions struct {
	BypassCache    bool
	OverwriteCache bool
}

// OCRRetryTranscriber supports explicit single-page retry with cache overwrite
// for the B7a OCR review workbench.
type OCRRetryTranscriber interface {
	ResolveVisionModel(ctx context.Context, tenantID string) string
	RetryPage(ctx context.Context, tenantID, contentHash string, page OCRPage) (OCRTranscript, error)
}

// OCROutcome tracks one vision call's target metadata alongside its transcript.
type OCROutcome struct {
	PageNumber int
	Reason     string
	SourcePath string
	Transcript OCRTranscript
}

// PageCoverageEntry is one row of the per-page manifest stored on the version.
type PageCoverageEntry struct {
	Page   int    `json:"page"`
	Source string `json:"source"`
	Reason string `json:"reason,omitempty"`
	Model  string `json:"model,omitempty"`
}

// OfflineOCRResult holds one page's text recognized by a local CPU OCR engine.
type OfflineOCRResult = ports.OfflineOCRResult

// OfflineOCRRecognizer runs a pluggable, non-network CPU OCR engine (typically
// inside the hardened docreader sandbox) as a pure-intranet OCR option or
// fallback when no external VLM is configured or reachable (B42).
type OfflineOCRRecognizer = ports.OfflineOCRRecognizer

// OCRModelGovernance provides optional B41 budget checks, usage recording, and
// fallback audit logging for vision OCR calls.
type OCRModelGovernance interface {
	CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
	RecordFallbackAudit(ctx context.Context, tenantID, knowledgeBaseID, capability, fromModel, toModel, reason, requestID, actorID string)
}

type VisionOCRTranscriberOptions struct {
	DB      *gorm.DB
	Chatter model.Chatter
	// Model is the fallback deployment chat model that declares supportsVision.
	Model string
	// ModelResolver dynamically resolves the effective vision model for a tenant.
	ModelResolver func(ctx context.Context, tenantID string) (string, error)
	// ChainResolver dynamically resolves the ordered vision fallback chain for a
	// tenant and knowledge base (B41).
	ChainResolver func(ctx context.Context, tenantID, knowledgeBaseID string) (modelregistry.VisionRoutePlan, error)
	// Governance enforces model budgets, records token usage, and audits OCR fallbacks.
	Governance OCRModelGovernance
	// OfflineRecognizer executes local non-network CPU OCR (B42).
	OfflineRecognizer OfflineOCRRecognizer
	// OfflineEngine selects the offline backend: auto | tesseract | rapidocr.
	OfflineEngine string
	// OfflineLanguages sets the language packs (e.g. chi_sim+eng).
	OfflineLanguages string
	// PageTimeout bounds one page transcription; zero disables it.
	PageTimeout time.Duration
	// PromptVersion overrides OCRPromptVersion; empty uses the constant.
	PromptVersion string
}

type visionOCRTranscriber struct {
	db                *gorm.DB
	chatter           model.Chatter
	model             string
	modelResolver     func(ctx context.Context, tenantID string) (string, error)
	chainResolver     func(ctx context.Context, tenantID, knowledgeBaseID string) (modelregistry.VisionRoutePlan, error)
	governance        OCRModelGovernance
	offlineRecognizer OfflineOCRRecognizer
	offlineEngine     string
	offlineLanguages  string
	pageTimeout       time.Duration
	promptVersion     string
}

// NewVisionOCRTranscriber builds the vision-model OCR implementation used by
// the worker. It caches one transcription per (tenant, content hash, page,
// model, prompt version) so rebuilds and re-uploads do not pay twice.
func NewVisionOCRTranscriber(options VisionOCRTranscriberOptions) OCRTranscriber {
	version := strings.TrimSpace(options.PromptVersion)
	if version == "" {
		version = OCRPromptVersion
	}
	offlineEngine := strings.ToLower(strings.TrimSpace(options.OfflineEngine))
	if offlineEngine == "" {
		offlineEngine = "auto"
	}
	offlineLanguages := strings.TrimSpace(options.OfflineLanguages)
	if offlineLanguages == "" {
		offlineLanguages = "chi_sim+eng"
	}
	return &visionOCRTranscriber{
		db: options.DB, chatter: options.Chatter,
		model: strings.TrimSpace(options.Model), modelResolver: options.ModelResolver,
		chainResolver: options.ChainResolver, governance: options.Governance,
		offlineRecognizer: options.OfflineRecognizer,
		offlineEngine:     offlineEngine, offlineLanguages: offlineLanguages,
		pageTimeout: options.PageTimeout, promptVersion: version,
	}
}

func withOCRTenant(ctx context.Context, tenantID string) context.Context {
	if _, ok := tenantdb.TenantFrom(ctx); ok || strings.TrimSpace(tenantID) == "" {
		return ctx
	}
	return tenantdb.WithTenant(ctx, tenantID)
}

func (t *visionOCRTranscriber) modelForTenant(ctx context.Context, tenantID string) string {
	if t.modelResolver != nil {
		resolved, err := t.modelResolver(ctx, tenantID)
		if err == nil {
			return strings.TrimSpace(resolved)
		}
		slog.Warn("vision_model_resolve_failed", "tenant_id", tenantID, "error", err)
	}
	return t.model
}

// EnabledFor reports whether vision transcription has a configured model for tenantID.
func (t *visionOCRTranscriber) EnabledFor(ctx context.Context, tenantID string) bool {
	return t.EnabledForKB(ctx, tenantID, "")
}

// EnabledForKB reports whether vision transcription has at least one runnable
// candidate model (VLM or offline CPU OCR) for (tenantID, knowledgeBaseID).
func (t *visionOCRTranscriber) EnabledForKB(ctx context.Context, tenantID, knowledgeBaseID string) bool {
	ctx = withOCRTenant(ctx, tenantID)
	plan := t.chainFor(ctx, tenantID, knowledgeBaseID)
	for _, candidate := range plan.Candidates {
		if modelregistry.IsOfflineOCRModel(candidate) {
			if t.offlineRecognizer != nil {
				return true
			}
			continue
		}
		if t.chatter != nil {
			return true
		}
	}
	return false
}

func (t *visionOCRTranscriber) chainFor(ctx context.Context, tenantID, knowledgeBaseID string) modelregistry.VisionRoutePlan {
	if t.chainResolver != nil {
		plan, err := t.chainResolver(ctx, tenantID, knowledgeBaseID)
		if err == nil {
			return plan
		}
		slog.Warn("vision_chain_resolve_failed", "tenant_id", tenantID, "knowledge_base_id", knowledgeBaseID, "error", err)
	}
	if modelName := t.modelForTenant(ctx, tenantID); modelName != "" {
		return modelregistry.VisionRoutePlan{Primary: modelName, Candidates: []string{modelName}}
	}
	return modelregistry.VisionRoutePlan{}
}

func (t *visionOCRTranscriber) visionSpec(page OCRPage) (instruction, query, version string) {
	mode := strings.TrimSpace(page.VisionMode)
	if mode == "" {
		switch page.Reason {
		case "embedded_image", "image_document":
			mode = visionModeDescribe
		case "mixed_pdf_layout":
			mode = visionModeLayout
		default:
			mode = visionModeOCR
		}
	}
	switch mode {
	case visionModeDescribe:
		version = visionDescVersion
		if t.promptVersion != OCRPromptVersion {
			version = t.promptVersion + ":desc"
		}
		return describeInstruction, "解析这张图片中的全部文字与视觉结构信息", version
	case visionModeLayout:
		version = visionLayoutVersion
		if t.promptVersion != OCRPromptVersion {
			version = t.promptVersion + ":layout"
		}
		return layoutInstruction, "按自然阅读顺序还原这一页的标题、正文、表格和图示内容", version
	default:
		return ocrInstruction, "转录这一页", t.promptVersion
	}
}

func (t *visionOCRTranscriber) ResolveVisionModel(ctx context.Context, tenantID string) string {
	ctx = withOCRTenant(ctx, tenantID)
	return t.modelForTenant(ctx, tenantID)
}

func (t *visionOCRTranscriber) Transcribe(ctx context.Context, tenantID, contentHash string, page OCRPage) OCRTranscript {
	transcript, _ := t.transcribe(ctx, tenantID, contentHash, page, OCRTranscribeOptions{})
	return transcript
}

func (t *visionOCRTranscriber) RetryPage(ctx context.Context, tenantID, contentHash string, page OCRPage) (OCRTranscript, error) {
	return t.transcribe(ctx, tenantID, contentHash, page, OCRTranscribeOptions{
		BypassCache:    true,
		OverwriteCache: true,
	})
}

func (t *visionOCRTranscriber) transcribe(ctx context.Context, tenantID, contentHash string, page OCRPage, opts OCRTranscribeOptions) (OCRTranscript, error) {
	ctx = withOCRTenant(ctx, tenantID)
	plan := t.chainFor(ctx, tenantID, page.KnowledgeBaseID)
	if len(plan.Candidates) == 0 {
		return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}, apperror.Invalidf("vision_unavailable: no active vision model is configured")
	}
	instruction, query, version := t.visionSpec(page)
	cacheHash, cachePage := visionCacheKey(contentHash, page)
	if !opts.BypassCache {
		if text, cachedModel, ok := t.cachedAny(ctx, tenantID, cacheHash, cachePage, plan.Candidates, version); ok {
			return OCRTranscript{Text: text, Model: cachedModel}, nil
		}
	}

	candidates := plan.Candidates
	hasVLM, hasOffline := false, false
	firstOfflineIdx := -1
	for idx, c := range candidates {
		if modelregistry.IsOfflineOCRModel(c) {
			hasOffline = true
			if firstOfflineIdx < 0 {
				firstOfflineIdx = idx
			}
		} else {
			hasVLM = true
		}
	}
	if !hasOffline && t.chatter == nil {
		return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}, apperror.Invalidf("vision_unavailable: no active vision model is configured")
	}
	if !hasVLM && t.offlineRecognizer == nil {
		return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}, apperror.Invalidf("vision_unavailable: offline OCR recognizer is not configured")
	}

	primaryModel := plan.Primary
	if primaryModel == "" {
		primaryModel = candidates[0]
	}

	// Offline CPU OCR uses zero external tokens/cost, so budget hard caps only
	// govern runnable VLM candidates. When a VLM budget cap is hit and an offline
	// CPU OCR fallback is present in the chain, transparently degrade to offline OCR.
	var (
		budgetFallback bool
		budgetReserved bool
		usageRecorded  bool
		ocrReqID       string
	)
	if hasVLM && t.chatter != nil && t.governance != nil {
		ocrReqID = newBudgetRequestID("ocr")
		checkRes, budgetErr := t.governance.CheckBudget(ctx, tenantID, page.KnowledgeBaseID, "ocr", ocrReqID, "system")
		if budgetErr != nil {
			if hasOffline && t.offlineRecognizer != nil && firstOfflineIdx >= 0 {
				offlineCandidates := make([]string, 0, len(candidates))
				for _, c := range candidates {
					if modelregistry.IsOfflineOCRModel(c) {
						offlineCandidates = append(offlineCandidates, c)
					}
				}
				t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidates[0], offlineCandidates[0], "budget_exceeded", ocrReqID, "system")
				candidates = offlineCandidates
				budgetFallback = true
			} else {
				return OCRTranscript{SkipReason: OCRSkipBudgetExhausted}, budgetErr
			}
		} else {
			if strings.TrimSpace(checkRes.ReservationID) != "" {
				ocrReqID = checkRes.ReservationID
			}
			budgetReserved = true
			defer func() {
				if budgetReserved && !usageRecorded {
					releaseGovernanceBudget(context.WithoutCancel(ctx), t.governance, tenantID, page.KnowledgeBaseID, ocrReqID)
				}
			}()
		}
	}
	if !budgetFallback && plan.PreFlightFrom != "" && t.governance != nil {
		t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", plan.PreFlightFrom, candidates[0], plan.PreFlightReason, ocrReqID, "system")
	}

	var (
		response          model.ChatResponse
		usedModel         string
		usedPromptVersion = version
		lastErr           error
		anyVision         bool
	)
	for idx, candidate := range candidates {
		if modelregistry.IsOfflineOCRModel(candidate) {
			if t.offlineRecognizer == nil {
				lastErr = apperror.Invalidf("vision_unavailable: offline OCR recognizer is not configured")
				continue
			}
			anyVision = true
			if ctx.Err() != nil {
				return OCRTranscript{SkipReason: OCRSkipTimeout}, ctx.Err()
			}
			offlineRes, err := t.recognizePageOffline(ctx, candidate, page)
			if err == nil {
				engine := strings.TrimSpace(offlineRes.Engine)
				if engine == "" {
					engine = offlineEngineFromModel(candidate, t.offlineEngine)
				}
				usedModel = modelregistry.OfflineOCRModelName(engine)
				usedPromptVersion = offlineOCRPromptVersion
				response = model.ChatResponse{Text: offlineRes.Text, Model: usedModel}
				break
			}
			lastErr = err
			if ctx.Err() != nil {
				return OCRTranscript{SkipReason: OCRSkipTimeout}, ctx.Err()
			}
			continue
		}

		if t.chatter == nil || !model.ChatterSupportsVisionFor(ctx, t.chatter, candidate) {
			lastErr = apperror.Invalidf("vision_unavailable: configured model %s does not support vision", candidate)
			if idx+1 < len(candidates) && t.governance != nil {
				t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidate, candidates[idx+1], "vision_unsupported", ocrReqID, "system")
			}
			continue
		}
		anyVision = true
		attempts := ocrMaxAttempts
		// When backup vision models are available, try the current candidate once
		// before failing over on 429/5xx/circuit-open so we do not double-stall.
		if idx+1 < len(candidates) {
			attempts = 1
		}
		var err error
		for attempt := 0; attempt < attempts; attempt++ {
			if ctx.Err() != nil {
				return OCRTranscript{SkipReason: OCRSkipTimeout}, ctx.Err()
			}
			response, err = t.completePage(ctx, candidate, instruction, query, page)
			if err == nil {
				usedModel = candidate
				usedPromptVersion = version
				break
			}
			if errors.Is(err, model.ErrVisionUnsupported) {
				err = apperror.Invalidf("vision_unavailable: %s", err.Error())
				break
			}
			if ctx.Err() != nil {
				return OCRTranscript{SkipReason: OCRSkipTimeout}, ctx.Err()
			}
			if attempt+1 < attempts {
				slog.Warn("ocr_page_retrying", "tenant_id", tenantID, "model", candidate, "page", page.PageNumber, "attempt", attempt+1, "error", err)
				if !sleepWithContext(ctx, ocrRetryDelay) {
					return OCRTranscript{SkipReason: OCRSkipTimeout}, ctx.Err()
				}
			}
		}
		if err == nil {
			break
		}
		lastErr = err
		if idx+1 >= len(candidates) {
			break
		}
		reason, eligible := resilience.FallbackReason(err)
		if errors.Is(err, model.ErrVisionUnsupported) || strings.Contains(err.Error(), "vision_unavailable") {
			reason, eligible = "vision_unsupported", true
		}
		if !eligible || ctx.Err() != nil {
			break
		}
		slog.Warn("ocr_model_fallback", "tenant_id", tenantID, "knowledge_base_id", page.KnowledgeBaseID,
			"from_model", candidate, "to_model", candidates[idx+1], "reason", reason, "page", page.PageNumber)
		if t.governance != nil {
			t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidate, candidates[idx+1], reason, ocrReqID, "system")
		}
	}

	if usedModel == "" {
		if !anyVision || errors.Is(lastErr, model.ErrVisionUnsupported) || (lastErr != nil && strings.Contains(lastErr.Error(), "vision_unavailable")) {
			return OCRTranscript{SkipReason: OCRSkipVisionUnavailable}, lastErr
		}
		if errors.Is(lastErr, context.DeadlineExceeded) || errors.Is(lastErr, context.Canceled) {
			return OCRTranscript{SkipReason: OCRSkipTimeout}, lastErr
		}
		return OCRTranscript{SkipReason: OCRSkipError}, lastErr
	}
	promptTokens := response.PromptTokens
	completionTokens := response.CompletionTokens
	isOfflineOCR := modelregistry.IsOfflineOCRModel(usedModel)
	if !isOfflineOCR && promptTokens <= 0 && completionTokens <= 0 {
		promptTokens = token.Estimate(instruction + "\n" + query)
		if len(page.Content) > 0 {
			promptTokens += ocrEstimatedImageTokens
		}
		completionTokens = token.Estimate(response.Text)
	}
	if t.governance != nil {
		provider := ""
		if isOfflineOCR {
			provider = "offline"
		}
		if recordErr := t.governance.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
			TenantID:         tenantID,
			KnowledgeBaseID:  page.KnowledgeBaseID,
			Operation:        "ocr",
			Model:            usedModel,
			Provider:         provider,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			FallbackUsed:     usedModel != primaryModel && !offlineEquivalent(usedModel, primaryModel) || plan.PreFlightFrom != "",
			PrimaryModel:     primaryModel,
			RequestID:        ocrReqID,
			ActorID:          "system",
		}); recordErr != nil {
			slog.Warn("ocr_usage_record_failed", "tenant_id", tenantID, "model", usedModel, "error", recordErr)
		} else if strings.TrimSpace(usedModel) != "" {
			usageRecorded = true
		}
	}
	text := sanitizeOCRText(response.Text)
	if storeErr := t.store(ctx, tenantID, cacheHash, cachePage, usedModel, usedPromptVersion, text, promptTokens, completionTokens, opts.OverwriteCache); storeErr != nil {
		if opts.OverwriteCache {
			return OCRTranscript{}, fmt.Errorf("store retried ocr cache: %w", storeErr)
		}
		slog.Warn("ocr_cache_store_failed",
			"tenant_id", tenantID,
			"knowledge_base_id", page.KnowledgeBaseID,
			"page", page.PageNumber,
			"model", usedModel,
			"error", storeErr,
		)
	}
	return OCRTranscript{Text: text, Model: usedModel}, nil
}

func (t *visionOCRTranscriber) recognizePageOffline(ctx context.Context, modelName string, page OCRPage) (OfflineOCRResult, error) {
	if t.pageTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.pageTimeout)
		defer cancel()
	}
	engine := offlineEngineFromModel(modelName, t.offlineEngine)
	return t.offlineRecognizer.RecognizePage(ctx, page, engine, t.offlineLanguages)
}

func offlineEngineFromModel(modelName, fallback string) string {
	trimmed := strings.ToLower(strings.TrimSpace(modelName))
	if strings.HasPrefix(trimmed, modelregistry.OfflineOCRModelPrefix) {
		if engine := strings.TrimPrefix(trimmed, modelregistry.OfflineOCRModelPrefix); engine != "" {
			return engine
		}
	}
	if cleaned := strings.ToLower(strings.TrimSpace(fallback)); cleaned != "" {
		return cleaned
	}
	return "auto"
}

func offlineEquivalent(usedModel, primaryModel string) bool {
	return modelregistry.IsOfflineOCRModel(usedModel) && strings.EqualFold(strings.TrimSpace(primaryModel), modelregistry.OfflineOCRModelName("auto"))
}

func (t *visionOCRTranscriber) completePage(ctx context.Context, modelName, instruction, query string, page OCRPage) (model.ChatResponse, error) {
	if t.pageTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.pageTimeout)
		defer cancel()
	}
	return t.chatter.Complete(ctx, model.ChatRequest{
		SystemInstruction: instruction,
		ContextTemplate:   "{{query}}",
		Query:             query,
		Model:             modelName,
		MaxTokens:         4096,
		Images:            []model.ImagePart{{MimeType: page.MimeType, Content: page.Content}},
	})
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type budgetReservationReleaser interface {
	ReleaseBudgetReservation(ctx context.Context, tenantID, knowledgeBaseID, requestID string)
}

func newBudgetRequestID(prefix string) string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return prefix + ":" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%s:%d", prefix, time.Now().UTC().UnixNano())
}

func releaseGovernanceBudget(ctx context.Context, gov any, tenantID, kbID, reqID string) {
	if gov == nil || strings.TrimSpace(reqID) == "" {
		return
	}
	if releaser, ok := gov.(budgetReservationReleaser); ok {
		releaser.ReleaseBudgetReservation(ctx, tenantID, kbID, reqID)
	}
}
