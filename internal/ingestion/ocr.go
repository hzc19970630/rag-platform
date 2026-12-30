package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

	ocrMaxAttempts = 2
	ocrRetryDelay  = 200 * time.Millisecond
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
type OfflineOCRResult struct {
	Text      string
	Engine    string
	ElapsedMS int
}

// OfflineOCRRecognizer runs a pluggable, non-network CPU OCR engine (typically
// inside the hardened docreader sandbox) as a pure-intranet OCR option or
// fallback when no external VLM is configured or reachable (B42).
type OfflineOCRRecognizer interface {
	RecognizePage(ctx context.Context, page OCRPage, engine, languages string) (OfflineOCRResult, error)
}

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

func visionCacheKey(contentHash string, page OCRPage) (string, int) {
	if page.SourcePath != "" && page.Reason != "mixed_pdf_layout" {
		if len(page.Content) > 0 {
			return "img:" + hashBytes(page.Content), 0
		}
		return "img:" + hashString(contentHash+"\x00"+page.SourcePath), 0
	}
	return contentHash, page.PageNumber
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
	budgetFallback := false
	if hasVLM && t.chatter != nil && t.governance != nil {
		if _, budgetErr := t.governance.CheckBudget(ctx, tenantID, page.KnowledgeBaseID, "ocr", "", "system"); budgetErr != nil {
			if hasOffline && t.offlineRecognizer != nil && firstOfflineIdx >= 0 {
				offlineCandidates := make([]string, 0, len(candidates))
				for _, c := range candidates {
					if modelregistry.IsOfflineOCRModel(c) {
						offlineCandidates = append(offlineCandidates, c)
					}
				}
				t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidates[0], offlineCandidates[0], "budget_exceeded", "", "system")
				candidates = offlineCandidates
				budgetFallback = true
			} else {
				return OCRTranscript{SkipReason: OCRSkipBudgetExhausted}, budgetErr
			}
		}
	}
	if !budgetFallback && plan.PreFlightFrom != "" && t.governance != nil {
		t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", plan.PreFlightFrom, candidates[0], plan.PreFlightReason, "", "system")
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
				t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidate, candidates[idx+1], "vision_unsupported", "", "system")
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
			t.governance.RecordFallbackAudit(ctx, tenantID, page.KnowledgeBaseID, "ocr", candidate, candidates[idx+1], reason, "", "system")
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
	if t.governance != nil {
		provider := ""
		if modelregistry.IsOfflineOCRModel(usedModel) {
			provider = "offline"
		}
		if recordErr := t.governance.RecordUsage(ctx, modelregistry.UsageRecordInput{
			TenantID:         tenantID,
			KnowledgeBaseID:  page.KnowledgeBaseID,
			Operation:        "ocr",
			Model:            usedModel,
			Provider:         provider,
			PromptTokens:     response.PromptTokens,
			CompletionTokens: response.CompletionTokens,
			FallbackUsed:     usedModel != primaryModel && !offlineEquivalent(usedModel, primaryModel) || plan.PreFlightFrom != "",
			PrimaryModel:     primaryModel,
			ActorID:          "system",
		}); recordErr != nil {
			slog.Warn("ocr_usage_record_failed", "tenant_id", tenantID, "model", usedModel, "error", recordErr)
		}
	}
	text := sanitizeOCRText(response.Text)
	if storeErr := t.store(ctx, tenantID, cacheHash, cachePage, usedModel, usedPromptVersion, text, response.PromptTokens, response.CompletionTokens, opts.OverwriteCache); storeErr != nil && opts.OverwriteCache {
		return OCRTranscript{}, fmt.Errorf("store retried ocr cache: %w", storeErr)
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

// cachedAny looks up cached OCR transcriptions across all candidate models
// (both VLM and offline CPU OCR) in a single SQL query and returns the
// highest-priority candidate's cached text.
func (t *visionOCRTranscriber) cachedAny(ctx context.Context, tenantID, contentHash string, page int, candidates []string, promptVersion string) (string, string, bool) {
	if t.db == nil || strings.TrimSpace(contentHash) == "" || len(candidates) == 0 {
		return "", "", false
	}
	queryModels := make([]string, 0, len(candidates)+2)
	seenModels := make(map[string]struct{}, len(candidates)+2)
	addModel := func(name string) {
		if _, dup := seenModels[name]; !dup {
			seenModels[name] = struct{}{}
			queryModels = append(queryModels, name)
		}
	}
	hasOffline, hasVLM := false, false
	for _, c := range candidates {
		if modelregistry.IsOfflineOCRModel(c) {
			hasOffline = true
			addModel(c)
			if strings.EqualFold(c, modelregistry.OfflineOCRModelName("auto")) {
				addModel(modelregistry.OfflineOCRModelName("rapidocr"))
				addModel(modelregistry.OfflineOCRModelName("tesseract"))
			}
		} else {
			hasVLM = true
			addModel(c)
		}
	}
	versions := make([]string, 0, 2)
	if hasVLM {
		versions = append(versions, promptVersion)
	}
	if hasOffline {
		versions = append(versions, offlineOCRPromptVersion)
	}
	var entries []models.OcrCache
	err := tenantdb.MustScoped(t.db.WithContext(ctx), tenantID).
		Select("model", "prompt_version", "text").
		Where("content_hash = ? AND page = ? AND prompt_version IN ? AND model IN ?",
			contentHash, page, versions, queryModels).
		Find(&entries).Error
	if err != nil || len(entries) == 0 {
		return "", "", false
	}
	type cacheKey struct {
		model         string
		promptVersion string
	}
	byKey := make(map[cacheKey]string, len(entries))
	for _, entry := range entries {
		byKey[cacheKey{model: entry.Model, promptVersion: entry.PromptVersion}] = entry.Text
	}
	for _, candidate := range candidates {
		if modelregistry.IsOfflineOCRModel(candidate) {
			checkList := []string{candidate}
			if strings.EqualFold(candidate, modelregistry.OfflineOCRModelName("auto")) {
				checkList = []string{
					modelregistry.OfflineOCRModelName("rapidocr"),
					modelregistry.OfflineOCRModelName("tesseract"),
					candidate,
				}
			}
			for _, m := range checkList {
				if text, ok := byKey[cacheKey{model: m, promptVersion: offlineOCRPromptVersion}]; ok {
					return text, m, true
				}
			}
			continue
		}
		if text, ok := byKey[cacheKey{model: candidate, promptVersion: promptVersion}]; ok {
			return text, candidate, true
		}
	}
	return "", "", false
}

func (t *visionOCRTranscriber) store(ctx context.Context, tenantID, contentHash string, page int, modelName, promptVersion, text string, promptTokens, completionTokens int, overwrite bool) error {
	if t.db == nil || strings.TrimSpace(contentHash) == "" {
		return nil
	}
	now := time.Now()
	entry := models.OcrCache{
		TenantID: tenantID, ContentHash: contentHash, Page: page,
		Model: modelName, PromptVersion: promptVersion, Text: text,
		PromptTokens: promptTokens, CompletionTokens: completionTokens,
		CreatedAt: now, UpdatedAt: now,
	}
	onConflict := clause.OnConflict{DoNothing: true}
	if overwrite {
		onConflict = clause.OnConflict{
			Columns: []clause.Column{
				{Name: "tenant_id"}, {Name: "content_hash"}, {Name: "page"},
				{Name: "model"}, {Name: "prompt_version"},
			},
			DoUpdates: clause.Assignments(map[string]any{
				"text":              text,
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"updated_at":        now,
			}),
		}
	}
	return tenantdb.InTx(ctx, t.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).Clauses(onConflict).Create(&entry).Error
	})
}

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
