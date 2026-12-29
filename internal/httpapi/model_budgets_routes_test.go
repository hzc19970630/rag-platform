package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestModelBudgetAndFallbackRoutes(t *testing.T) {
	router, db := newProjectionHTTPRouter(t)
	now := time.Now().UTC()

	// Seed a tenant provider with one vision-enabled chat model and pricing hints.
	createProvider := projectionRequest(t, router, http.MethodPost, "/api/v1/models/providers", `{
		"name":"b41-provider",
		"kind":"openai_compatible",
		"base_url":"https://llm.example.com/v1",
		"enabled":true,
		"models":[
			{"model":"chat-b1","capability":"chat","supports_tools":true,"supports_vision":true,"input_cost_per_million_usd":1.5,"output_cost_per_million_usd":3.0},
			{"model":"chat-b2","capability":"chat","supports_tools":true,"supports_vision":false,"input_cost_per_million_usd":0.5,"output_cost_per_million_usd":1.0}
		]
	}`)
	if createProvider.Code != http.StatusCreated {
		t.Fatalf("create provider = %d, body = %s", createProvider.Code, createProvider.Body.String())
	}

	// Non-vision model rejected in ocr_fallback_models.
	badOCR := projectionRequest(t, router, http.MethodPatch, "/api/v1/knowledge-bases/kb-a", `{"ocr_fallback_models":["chat-b2"]}`)
	if badOCR.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-vision ocr fallback, got %d: %s", badOCR.Code, badOCR.Body.String())
	}

	// Valid chat + ocr fallback chains persist and surface in /configuration.
	patchKB := projectionRequest(t, router, http.MethodPatch, "/api/v1/knowledge-bases/kb-a", `{"chat_fallback_models":["chat-b1","chat-b2"],"ocr_fallback_models":["chat-b1"]}`)
	if patchKB.Code != http.StatusOK {
		t.Fatalf("patch kb fallbacks = %d: %s", patchKB.Code, patchKB.Body.String())
	}
	cfgResp := projectionRequest(t, router, http.MethodGet, "/api/v1/knowledge-bases/kb-a/configuration", "")
	if cfgResp.Code != http.StatusOK {
		t.Fatalf("get configuration = %d: %s", cfgResp.Code, cfgResp.Body.String())
	}
	var cfgBody struct {
		ModelBinding struct {
			ChatFallbacks []string `json:"chatFallbacks"`
			OCRFallbacks  []string `json:"ocrFallbacks"`
		} `json:"modelBinding"`
	}
	if err := json.Unmarshal(cfgResp.Body.Bytes(), &cfgBody); err != nil {
		t.Fatalf("decode configuration: %v", err)
	}
	if len(cfgBody.ModelBinding.ChatFallbacks) != 2 || cfgBody.ModelBinding.ChatFallbacks[0] != "chat-b1" ||
		len(cfgBody.ModelBinding.OCRFallbacks) != 1 || cfgBody.ModelBinding.OCRFallbacks[0] != "chat-b1" {
		t.Fatalf("unexpected modelBinding fallbacks: %+v", cfgBody.ModelBinding)
	}

	// Non-operator (viewer-a) cannot access /ops/model-budgets or /ops/model-usage.
	reqViewer := httptest.NewRequest(http.MethodGet, "/api/v1/ops/model-usage", nil)
	reqViewer.Header.Set("X-Dev-User-ID", "viewer-a")
	reqViewer.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	recViewer := httptest.NewRecorder()
	router.ServeHTTP(recViewer, reqViewer)
	if recViewer.Code != http.StatusForbidden {
		t.Fatalf("viewer /ops/model-usage = %d, want 403", recViewer.Code)
	}

	// Upsert tenant and KB budget policies.
	badBudget := projectionRequest(t, router, http.MethodPut, "/api/v1/ops/model-budgets", `{"daily_token_warn":500,"daily_token_limit":100}`)
	if badBudget.Code != http.StatusBadRequest {
		t.Fatalf("invalid budget warn > limit = %d, want 400", badBudget.Code)
	}
	upsertKB := projectionRequest(t, router, http.MethodPut, "/api/v1/ops/model-budgets", `{
		"knowledge_base_id":"kb-a",
		"daily_token_warn":50,
		"daily_token_limit":200,
		"daily_cost_warn_usd":0.01,
		"daily_cost_limit_usd":0.5,
		"enabled":true
	}`)
	if upsertKB.Code != http.StatusOK {
		t.Fatalf("upsert kb budget = %d: %s", upsertKB.Code, upsertKB.Body.String())
	}

	// Seed one usage row for tenant-a / kb-a and one for another tenant (must not leak).
	for _, ev := range []models.ModelUsageEvent{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Operation: "chat", Model: "chat-b1", Provider: "b41-provider", PromptTokens: 40, CompletionTokens: 30, TotalTokens: 70, EstimatedCostUSD: 0.00015, FallbackUsed: true, PrimaryModel: "local-extractive", CreatedAt: now},
		{TenantID: "tenant-other", KnowledgeBaseID: "kb-other", Operation: "chat", Model: "chat-other", PromptTokens: 900, CompletionTokens: 100, TotalTokens: 1000, EstimatedCostUSD: 1.0, CreatedAt: now},
	} {
		if err := db.Create(&ev).Error; err != nil {
			t.Fatalf("seed usage: %v", err)
		}
	}

	listBudgets := projectionRequest(t, router, http.MethodGet, "/api/v1/ops/model-budgets", "")
	if listBudgets.Code != http.StatusOK {
		t.Fatalf("list budgets = %d: %s", listBudgets.Code, listBudgets.Body.String())
	}
	usageResp := projectionRequest(t, router, http.MethodGet, "/api/v1/ops/model-usage?days=30", "")
	if usageResp.Code != http.StatusOK {
		t.Fatalf("get model usage = %d: %s", usageResp.Code, usageResp.Body.String())
	}
	var usageBody struct {
		Today struct {
			TotalTokens   int64 `json:"totalTokens"`
			FallbackCount int64 `json:"fallbackCount"`
		} `json:"today"`
		BudgetStatuses []struct {
			Status string `json:"status"`
		} `json:"budgetStatuses"`
	}
	if err := json.Unmarshal(usageResp.Body.Bytes(), &usageBody); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if usageBody.Today.TotalTokens != 70 || usageBody.Today.FallbackCount != 1 {
		t.Fatalf("unexpected tenant-a usage (must exclude tenant-other): %+v", usageBody.Today)
	}
	if len(usageBody.BudgetStatuses) != 1 || usageBody.BudgetStatuses[0].Status != "warning" {
		t.Fatalf("expected 1 warning budget status, got %+v", usageBody.BudgetStatuses)
	}

	// Delete KB budget policy returns 204, second delete returns 404.
	del := projectionRequest(t, router, http.MethodDelete, "/api/v1/ops/model-budgets?knowledgeBaseId=kb-a", "")
	if del.Code != http.StatusNoContent {
		t.Fatalf("delete budget = %d, want 204", del.Code)
	}
	delAgain := projectionRequest(t, router, http.MethodDelete, "/api/v1/ops/model-budgets?knowledgeBaseId=kb-a", "")
	if delAgain.Code != http.StatusNotFound {
		t.Fatalf("delete missing budget = %d, want 404", delAgain.Code)
	}
	_ = bytes.NewReader(nil)
}
