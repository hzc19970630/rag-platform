package ingestion

import (
	"context"
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type scriptedOCRChatter struct {
	calls  []string
	handle func(req model.ChatRequest) (model.ChatResponse, error)
}

func (c *scriptedOCRChatter) Name() string                                     { return "ocr-primary" }
func (c *scriptedOCRChatter) SupportsVisionModel(context.Context, string) bool { return true }
func (c *scriptedOCRChatter) Complete(_ context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	c.calls = append(c.calls, req.Model)
	return c.handle(req)
}

type fakeOCRGovernance struct {
	budgetErr error
	audits    []string
	usage     []modelregistry.UsageRecordInput
}

func (f *fakeOCRGovernance) CheckBudget(context.Context, string, string, string, string, string) (modelregistry.BudgetCheckResult, error) {
	if f.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, f.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK}, nil
}

func (f *fakeOCRGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	f.usage = append(f.usage, input)
	return nil
}

func (f *fakeOCRGovernance) RecordFallbackAudit(_ context.Context, _, _, capName, from, to, reason, _, _ string) {
	f.audits = append(f.audits, capName+":"+from+"->"+to+":"+reason)
}

func TestVisionOCRFallbackChainAndBudgetCap(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.OcrCache{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	chatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			if req.Model == "ocr-primary" {
				return model.ChatResponse{}, resilience.ProviderStatusError(429, "vision rate limited")
			}
			return model.ChatResponse{Text: "transcribed by backup", Model: req.Model, PromptTokens: 120, CompletionTokens: 40}, nil
		},
	}
	gov := &fakeOCRGovernance{}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB:      db,
		Chatter: chatter,
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "ocr-primary",
				Candidates: []string{"ocr-primary", "ocr-backup"},
			}, nil
		},
		Governance: gov,
	})

	transcript := transcriber.Transcribe(context.Background(), "tenant-a", "hash-1", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("img"),
	})
	if transcript.SkipReason != "" || transcript.Model != "ocr-backup" || transcript.Text != "transcribed by backup" {
		t.Fatalf("unexpected OCR fallback transcript: %+v", transcript)
	}
	if len(chatter.calls) != 2 || chatter.calls[0] != "ocr-primary" || chatter.calls[1] != "ocr-backup" {
		t.Fatalf("unexpected OCR calls: %v", chatter.calls)
	}
	if len(gov.audits) != 1 || gov.audits[0] != "ocr:ocr-primary->ocr-backup:http_429" {
		t.Fatalf("unexpected OCR fallback audits: %v", gov.audits)
	}
	if len(gov.usage) != 1 || gov.usage[0].Operation != "ocr" || gov.usage[0].Model != "ocr-backup" || !gov.usage[0].FallbackUsed {
		t.Fatalf("unexpected OCR usage: %+v", gov.usage)
	}

	// Second call hits the batched OCR cache for ocr-backup in one query without calling the adapter.
	cached := transcriber.Transcribe(context.Background(), "tenant-a", "hash-1", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("img"),
	})
	if cached.SkipReason != "" || cached.Model != "ocr-backup" || cached.Text != "transcribed by backup" {
		t.Fatalf("expected cached OCR hit for ocr-backup, got %+v", cached)
	}
	if len(chatter.calls) != 2 {
		t.Fatalf("cached OCR hit must not invoke adapter, calls=%v", chatter.calls)
	}

	// Hard budget cap blocks OCR before calling the vision adapter.
	gov.budgetErr = apperror.ErrQuotaExceeded
	blocked := transcriber.Transcribe(context.Background(), "tenant-a", "hash-2", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 2, MimeType: "image/jpeg", Content: []byte("img2"),
	})
	if blocked.SkipReason != OCRSkipBudgetExhausted {
		t.Fatalf("expected OCRSkipBudgetExhausted, got %+v", blocked)
	}
	if len(chatter.calls) != 2 {
		t.Fatalf("budget-blocked OCR must not call adapter, calls=%v", chatter.calls)
	}
}

func TestVisionOCRFallbackDoesNotSwitchOn400(t *testing.T) {
	chatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{}, resilience.ProviderStatusError(400, "bad image")
		},
	}
	gov := &fakeOCRGovernance{}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		Chatter: chatter,
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "ocr-primary",
				Candidates: []string{"ocr-primary", "ocr-backup"},
			}, nil
		},
		Governance: gov,
	})
	transcript := transcriber.Transcribe(context.Background(), "tenant-a", "hash-3", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("bad"),
	})
	if transcript.SkipReason != OCRSkipError {
		t.Fatalf("expected OCRSkipError, got %+v", transcript)
	}
	if len(chatter.calls) != 1 || len(gov.audits) != 0 {
		t.Fatalf("400 must not fallback in OCR, calls=%v audits=%v", chatter.calls, gov.audits)
	}
	_ = errors.New("")
}

type fakeOfflineOCRRecognizer struct {
	calls     int
	lastEng   string
	lastLangs string
	res       OfflineOCRResult
	err       error
}

func (f *fakeOfflineOCRRecognizer) RecognizePage(_ context.Context, _ OCRPage, engine, languages string) (OfflineOCRResult, error) {
	f.calls++
	f.lastEng = engine
	f.lastLangs = languages
	if f.err != nil {
		return OfflineOCRResult{}, f.err
	}
	return f.res, nil
}

func TestOfflineCPUOCRPureAirGappedCacheAndVLMFallback(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.OcrCache{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	// 1) Pure air-gapped offline OCR mode (Chatter == nil, zero external calls).
	offline := &fakeOfflineOCRRecognizer{
		res: OfflineOCRResult{Text: "离线 CPU 识别发票编号 INV-4200", Engine: "tesseract", ElapsedMS: 45},
	}
	gov := &fakeOCRGovernance{}
	airGapped := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB:                db,
		Chatter:           nil,
		OfflineRecognizer: offline,
		OfflineEngine:     "auto",
		OfflineLanguages:  "chi_sim+eng",
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "offline:auto",
				Candidates: []string{"offline:auto"},
			}, nil
		},
		Governance: gov,
	})

	if checker, ok := airGapped.(interface {
		EnabledForKB(context.Context, string, string) bool
	}); !ok || !checker.EnabledForKB(context.Background(), "tenant-a", "kb-1") {
		t.Fatal("expected offline-only OCR transcriber to be enabled without Chatter")
	}

	first := airGapped.Transcribe(context.Background(), "tenant-a", "scan-hash-1", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan"),
	})
	if first.SkipReason != "" || first.Model != "offline:tesseract" || first.Text != "离线 CPU 识别发票编号 INV-4200" {
		t.Fatalf("unexpected offline OCR result: %+v", first)
	}
	if offline.calls != 1 || offline.lastEng != "auto" || offline.lastLangs != "chi_sim+eng" {
		t.Fatalf("unexpected offline recognizer call: calls=%d eng=%q langs=%q", offline.calls, offline.lastEng, offline.lastLangs)
	}
	if len(gov.usage) != 1 || gov.usage[0].Model != "offline:tesseract" || gov.usage[0].Provider != "offline" || gov.usage[0].PromptTokens != 0 || gov.usage[0].FallbackUsed {
		t.Fatalf("unexpected offline usage record: %+v", gov.usage)
	}

	// Second call hits ocr_cache (offline:auto expands to offline:tesseract in 1 SQL query).
	second := airGapped.Transcribe(context.Background(), "tenant-a", "scan-hash-1", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan"),
	})
	if second.Text != first.Text || second.Model != "offline:tesseract" || offline.calls != 1 {
		t.Fatalf("expected offline cache hit without second call: %+v calls=%d", second, offline.calls)
	}

	// 2) Hybrid VLM -> offline fallback when VLM returns 429 OR hits budget cap.
	chatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{}, resilience.ProviderStatusError(429, "vlm rate limited")
		},
	}
	gov2 := &fakeOCRGovernance{}
	hybrid := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB:                db,
		Chatter:           chatter,
		OfflineRecognizer: offline,
		OfflineEngine:     "tesseract",
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "vlm-primary",
				Candidates: []string{"vlm-primary", "offline:tesseract"},
			}, nil
		},
		Governance: gov2,
	})
	fbRes := hybrid.Transcribe(context.Background(), "tenant-a", "scan-hash-2", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan2"),
	})
	if fbRes.SkipReason != "" || fbRes.Model != "offline:tesseract" {
		t.Fatalf("expected VLM 429 fallback to offline:tesseract, got %+v", fbRes)
	}
	if len(gov2.audits) != 1 || gov2.audits[0] != "ocr:vlm-primary->offline:tesseract:http_429" {
		t.Fatalf("expected fallback audit for VLM->offline, got %v", gov2.audits)
	}

	// When VLM budget hard cap is exceeded, offline fallback degrades cleanly without calling VLM!
	gov2.budgetErr = apperror.ErrQuotaExceeded
	callsBefore := len(chatter.calls)
	budgetRes := hybrid.Transcribe(context.Background(), "tenant-a", "scan-hash-3", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan3"),
	})
	if budgetRes.SkipReason != "" || budgetRes.Model != "offline:tesseract" {
		t.Fatalf("expected budget-capped VLM to fall back to offline:tesseract, got %+v", budgetRes)
	}
	if len(chatter.calls) != callsBefore {
		t.Fatalf("budget-capped VLM must not be called before offline fallback")
	}
	if len(gov2.audits) != 2 || gov2.audits[1] != "ocr:vlm-primary->offline:tesseract:budget_exceeded" {
		t.Fatalf("expected budget_exceeded fallback audit, got %v", gov2.audits)
	}

	// 3) Hybrid chain with Chatter == nil must skip VLM budget gate and run offline OCR directly.
	gov3 := &fakeOCRGovernance{budgetErr: apperror.ErrQuotaExceeded}
	noChatterHybrid := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB:                db,
		Chatter:           nil,
		OfflineRecognizer: offline,
		OfflineEngine:     "tesseract",
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "vlm-primary",
				Candidates: []string{"vlm-primary", "offline:tesseract"},
			}, nil
		},
		Governance: gov3,
	})
	noChatRes := noChatterHybrid.Transcribe(context.Background(), "tenant-a", "scan-hash-4", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan4"),
	})
	if noChatRes.SkipReason != "" || noChatRes.Model != "offline:tesseract" {
		t.Fatalf("expected nil-Chatter hybrid chain to run offline:tesseract, got %+v", noChatRes)
	}
	if len(gov3.audits) != 1 || gov3.audits[0] != "ocr:vlm-primary->offline:tesseract:vision_unsupported" {
		t.Fatalf("expected single vision_unsupported fallback audit without bogus budget audit, got %v", gov3.audits)
	}
}

func TestVisionOCRBudgetExceededFiltersTrailingVLMsOut(t *testing.T) {
	chatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{Text: "should never run", Model: req.Model}, nil
		},
	}
	offline := &fakeOfflineOCRRecognizer{
		err: errors.New("offline engine failed"),
	}
	gov := &fakeOCRGovernance{budgetErr: apperror.ErrQuotaExceeded}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		Chatter:           chatter,
		OfflineRecognizer: offline,
		OfflineEngine:     "tesseract",
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{
				Primary:    "vlm-primary",
				Candidates: []string{"vlm-primary", "offline:tesseract", "vlm-trailing-backup"},
			}, nil
		},
		Governance: gov,
	})

	res := transcriber.Transcribe(context.Background(), "tenant-a", "budget-trailing-vlm", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("scan"),
	})
	if res.SkipReason != OCRSkipError {
		t.Fatalf("expected OCRSkipError after offline failure, got %+v", res)
	}
	if len(chatter.calls) != 0 {
		t.Fatalf("budget-exceeded fallback leaked to trailing VLM candidates: calls=%v", chatter.calls)
	}
	if offline.calls != 1 {
		t.Fatalf("expected offline recognizer tried once, got %d", offline.calls)
	}
}

func TestVisionOCREstimatesTokensWhenProviderReportsZeroUsage(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.OcrCache{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	chatter := &scriptedOCRChatter{
		handle: func(req model.ChatRequest) (model.ChatResponse, error) {
			return model.ChatResponse{Text: "Invoice #2026-001 Total $4,500", Model: req.Model, PromptTokens: 0, CompletionTokens: 0}, nil
		},
	}
	gov := &fakeOCRGovernance{}
	transcriber := NewVisionOCRTranscriber(VisionOCRTranscriberOptions{
		DB:      db,
		Chatter: chatter,
		ChainResolver: func(context.Context, string, string) (modelregistry.VisionRoutePlan, error) {
			return modelregistry.VisionRoutePlan{Primary: "vlm-zero-usage", Candidates: []string{"vlm-zero-usage"}}, nil
		},
		Governance: gov,
	})

	res := transcriber.Transcribe(context.Background(), "tenant-a", "hash-zero-usage", OCRPage{
		KnowledgeBaseID: "kb-1", PageNumber: 1, MimeType: "image/jpeg", Content: []byte("fake-jpeg-bytes"),
	})
	if res.SkipReason != "" || res.Text == "" {
		t.Fatalf("unexpected transcript: %+v", res)
	}
	if len(gov.usage) != 1 {
		t.Fatalf("expected 1 usage record, got %+v", gov.usage)
	}
	if gov.usage[0].PromptTokens < ocrEstimatedImageTokens || gov.usage[0].CompletionTokens <= 0 {
		t.Fatalf("expected estimated non-zero VLM usage when provider returns 0, got %+v", gov.usage[0])
	}
}
