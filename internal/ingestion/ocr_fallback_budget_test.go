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
