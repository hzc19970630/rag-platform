package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openB41TestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{},
		&models.KnowledgeBase{},
		&models.ModelProvider{},
		&models.ModelCatalogEntry{},
		&models.ModelBudgetPolicy{},
		&models.ModelUsageEvent{},
		&models.AuditLog{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	for _, tenantID := range []string{"tenant-a", "tenant-b"} {
		if err := db.Create(&models.Tenant{ID: tenantID, Name: tenantID, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed tenant %s: %v", tenantID, err)
		}
	}
	for _, kb := range []models.KnowledgeBase{
		{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "u1", Name: "KB A1", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-a2", TenantID: "tenant-a", OwnerID: "u1", Name: "KB A2", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-b1", TenantID: "tenant-b", OwnerID: "u2", Name: "KB B1", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&kb).Error; err != nil {
			t.Fatalf("seed kb %s: %v", kb.ID, err)
		}
	}
	return db
}

func TestBudgetPolicyLifecycleWarningHardCapAndTenantIsolation(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	metricsReg := observability.New()
	reg, err := New(db, Options{
		Models: []Model{
			{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}},
		},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:      func() time.Time { return now },
		Metrics:  metricsReg,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	// Seed a tenant provider with explicit cost hints ($2/1M input, $4/1M output).
	if err := db.Create(&models.ModelProvider{
		ID: "mp-1", TenantID: "tenant-a", Name: "openai-a", Kind: ProviderKindOpenAICompatible,
		BaseURL: "https://api.example.com/v1", Enabled: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if err := db.Create(&models.ModelCatalogEntry{
		ID: "mm-1", TenantID: "tenant-a", ProviderID: "mp-1", Model: "gpt-priced",
		Capability: string(model.CapabilityChat), Enabled: true,
		InputCostPerMillionUSD: 2.0, OutputCostPerMillionUSD: 4.0,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed catalog entry: %v", err)
	}

	ctxA := tenantdb.WithTenant(context.Background(), "tenant-a")
	ctxB := tenantdb.WithTenant(context.Background(), "tenant-b")
	actor := Actor{ID: "admin-a", RequestID: "req-1"}

	// Validation rejects warn > limit and negative values.
	if _, err := reg.UpsertBudgetPolicy(ctxA, "tenant-a", actor, BudgetPolicyInput{
		DailyTokenWarn: 1000, DailyTokenLimit: 500,
	}); err == nil {
		t.Fatal("expected error when daily_token_warn > daily_token_limit")
	}
	if _, err := reg.UpsertBudgetPolicy(ctxA, "tenant-a", actor, BudgetPolicyInput{
		DailyCostWarnUSD: -1,
	}); err == nil {
		t.Fatal("expected error on negative daily_cost_warn_usd")
	}
	// Cross-tenant KB policy cannot reference another tenant's KB.
	if _, err := reg.UpsertBudgetPolicy(ctxA, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "kb-b1", DailyTokenLimit: 100,
	}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for foreign KB, got %v", err)
	}

	// Unconfigured budgets pass cleanly.
	check, err := reg.CheckBudget(ctxA, "tenant-a", "kb-a1", "chat", "req-0", "user-a")
	if err != nil || check.Status != BudgetStatusOK {
		t.Fatalf("unconfigured CheckBudget = (%+v, %v), want ok", check, err)
	}

	// Configure KB-level warn=100, limit=300 tokens AND tenant-level warn=$0.001, limit=$0.01.
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctxA, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1", DailyTokenWarn: 100, DailyTokenLimit: 300, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}
	if _, err := reg.UpsertBudgetPolicy(ctxA, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "", DailyCostWarnUSD: 0.001, DailyCostLimitUSD: 0.01, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}

	// Record 150 tokens on kb-a1: 100 prompt ($0.0002) + 50 completion ($0.0002) = $0.0004.
	if err := reg.RecordUsage(ctxA, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "gpt-priced", PromptTokens: 100, CompletionTokens: 50,
		RequestID: "req-u1", ActorID: "user-a",
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	// Now kb-a1 is above warn (150 >= 100) but below limit (300) -> allowed with warning!
	check, err = reg.CheckBudget(ctxA, "tenant-a", "kb-a1", "chat", "req-2", "user-a")
	if err != nil {
		t.Fatalf("expected warning-only CheckBudget to allow, got err=%v", err)
	}
	if !check.Warning || check.Status != BudgetStatusWarning {
		t.Fatalf("expected warning status, got %+v", check)
	}

	// Record another 200 tokens on kb-a1 (total 350 >= 300 limit).
	if err := reg.RecordUsage(ctxA, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "gpt-priced", PromptTokens: 100, CompletionTokens: 100,
		FallbackUsed: true, PrimaryModel: "primary-chat",
		RequestID: "req-u2", ActorID: "user-a",
	}); err != nil {
		t.Fatalf("RecordUsage 2: %v", err)
	}

	// kb-a1 is now hard-blocked (429 / ErrQuotaExceeded), while kb-a2 in tenant-a is still allowed!
	if _, err := reg.CheckBudget(ctxA, "tenant-a", "kb-a1", "chat", "req-3", "user-a"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded on kb-a1, got %v", err)
	}
	if _, err := reg.CheckBudget(ctxA, "tenant-a", "kb-a2", "chat", "req-4", "user-a"); err != nil {
		t.Fatalf("expected kb-a2 to stay allowed, got %v", err)
	}

	// Cross-tenant isolation: tenant-b sees zero policies and zero usage.
	policiesB, err := reg.ListBudgetPolicies(ctxB, "tenant-b")
	if err != nil || len(policiesB) != 0 {
		t.Fatalf("tenant-b policies = (%+v, %v), want empty", policiesB, err)
	}
	summaryB, err := reg.UsageSummary(ctxB, "tenant-b", "", 30)
	if err != nil || summaryB.Today.TotalTokens != 0 || len(summaryB.BudgetStatuses) != 0 {
		t.Fatalf("tenant-b usage leaked: %+v, err=%v", summaryB, err)
	}

	// Tenant A summary reflects exact tokens, estimated USD cost, fallback count, and exceeded status.
	summaryA, err := reg.UsageSummary(ctxA, "tenant-a", "", 30)
	if err != nil {
		t.Fatalf("UsageSummary A: %v", err)
	}
	if summaryA.Today.TotalTokens != 350 || summaryA.Today.FallbackCount != 1 {
		t.Fatalf("unexpected today totals: %+v", summaryA.Today)
	}
	if summaryA.Today.EstimatedCostUSD <= 0.0009 || summaryA.Today.EstimatedCostUSD >= 0.0011 {
		t.Fatalf("expected ~$0.0010 estimated cost, got %f", summaryA.Today.EstimatedCostUSD)
	}
	if len(summaryA.ByKnowledgeBase) != 1 || len(summaryA.ByModel) != 1 || len(summaryA.BudgetStatuses) != 2 {
		t.Fatalf("unexpected summary slices: kbs=%d models=%d budgets=%d",
			len(summaryA.ByKnowledgeBase), len(summaryA.ByModel), len(summaryA.BudgetStatuses))
	}

	// Delete policy works and writes audit.
	if err := reg.DeleteBudgetPolicy(ctxA, "tenant-a", actor, "kb-a1"); err != nil {
		t.Fatalf("DeleteBudgetPolicy: %v", err)
	}
	if _, err := reg.CheckBudget(ctxA, "tenant-a", "kb-a1", "chat", "req-5", "user-a"); err != nil {
		t.Fatalf("expected kb-a1 allowed after deleting KB policy, got %v", err)
	}

	// PurgeUsageEvents removes only rows older than cutoff.
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "gpt-priced",
		PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20, CreatedAt: now.Add(-120 * 24 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed old usage: %v", err)
	}
	purged, err := reg.PurgeUsageEvents(context.Background(), now.Add(-90*24*time.Hour), 100)
	if err != nil || purged != 1 {
		t.Fatalf("PurgeUsageEvents = (%d, %v), want (1, nil)", purged, err)
	}
}

func TestUsageSummaryMultiWindowSQLAggregationAndKBFilter(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	reg, err := New(db, Options{
		Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	actor := Actor{ID: "admin-a"}
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "", DailyTokenWarn: 150, DailyTokenLimit: 1000, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1", MonthlyTokenWarn: 500, MonthlyTokenLimit: 2000, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}

	// Seed rows spanning: today (kb-a1 + kb-a2), earlier this month (kb-a1),
	// earlier in 30d window (previous month, kb-a1), and outside 30d window.
	events := []models.ModelUsageEvent{
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "m1", Provider: "p1", PromptTokens: 60, CompletionTokens: 40, TotalTokens: 100, EstimatedCostUSD: 0.01, FallbackUsed: false, CreatedAt: now.Add(-1 * time.Hour)},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", Operation: "ocr", Model: "m2", Provider: "p1", PromptTokens: 50, CompletionTokens: 50, TotalTokens: 100, EstimatedCostUSD: 0.02, FallbackUsed: true, CreatedAt: now.Add(-30 * time.Minute)},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "m1", Provider: "p1", PromptTokens: 300, CompletionTokens: 200, TotalTokens: 500, EstimatedCostUSD: 0.05, FallbackUsed: true, CreatedAt: now.Add(-3 * 24 * time.Hour)},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "m1", Provider: "p1", PromptTokens: 200, CompletionTokens: 200, TotalTokens: 400, EstimatedCostUSD: 0.04, FallbackUsed: false, CreatedAt: now.Add(-20 * 24 * time.Hour)},
		{TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "m1", Provider: "p1", PromptTokens: 900, CompletionTokens: 100, TotalTokens: 1000, EstimatedCostUSD: 0.10, FallbackUsed: false, CreatedAt: now.Add(-45 * 24 * time.Hour)},
	}
	for i := range events {
		if err := db.Create(&events[i]).Error; err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	// Unfiltered 30-day summary: Today=200 (1 fallback), Month=700 (2 fallbacks), Window=1100 (2 fallbacks).
	all, err := reg.UsageSummary(ctx, "tenant-a", "", 30)
	if err != nil {
		t.Fatalf("UsageSummary all: %v", err)
	}
	if all.Today.TotalTokens != 200 || all.Today.RequestCount != 2 || all.Today.FallbackCount != 1 {
		t.Fatalf("unexpected today totals: %+v", all.Today)
	}
	if all.Month.TotalTokens != 700 || all.Month.RequestCount != 3 || all.Month.FallbackCount != 2 {
		t.Fatalf("unexpected month totals: %+v", all.Month)
	}
	if all.Window.TotalTokens != 1100 || all.Window.RequestCount != 4 || all.Window.FallbackCount != 2 {
		t.Fatalf("unexpected window totals: %+v", all.Window)
	}

	// Filtered to kb-a1: Today=100, Month=600, Window=1000,
	// BUT tenant-wide budget status MUST still report accurate tenant daily tokens = 200 (>= 150 warn)!
	filtered, err := reg.UsageSummary(ctx, "tenant-a", "kb-a1", 30)
	if err != nil {
		t.Fatalf("UsageSummary kb-a1: %v", err)
	}
	if filtered.Today.TotalTokens != 100 || filtered.Month.TotalTokens != 600 || filtered.Window.TotalTokens != 1000 {
		t.Fatalf("unexpected filtered totals: today=%+v month=%+v window=%+v", filtered.Today, filtered.Month, filtered.Window)
	}
	if len(filtered.BudgetStatuses) != 2 {
		t.Fatalf("expected tenant + kb-a1 budget statuses, got %+v", filtered.BudgetStatuses)
	}
	if filtered.BudgetStatuses[0].Policy.KnowledgeBaseID != "" || filtered.BudgetStatuses[0].DailyTokens != 200 || filtered.BudgetStatuses[0].Status != BudgetStatusWarning {
		t.Fatalf("expected truthful tenant-wide budget status when filtered by KB, got %+v", filtered.BudgetStatuses[0])
	}
	if filtered.BudgetStatuses[1].Policy.KnowledgeBaseID != "kb-a1" || filtered.BudgetStatuses[1].MonthlyTokens != 600 || filtered.BudgetStatuses[1].Status != BudgetStatusWarning {
		t.Fatalf("expected kb-a1 monthly warning status, got %+v", filtered.BudgetStatuses[1])
	}

	// Verify KB-only branch of CheckBudget (after deleting tenant policy).
	if err := reg.DeleteBudgetPolicy(ctx, "tenant-a", actor, ""); err != nil {
		t.Fatalf("delete tenant policy: %v", err)
	}
	kbCheck, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-kb", "u1")
	if err != nil || kbCheck.Status != BudgetStatusWarning {
		t.Fatalf("expected kb-only warning, got (%+v, %v)", kbCheck, err)
	}
}

func TestResolveChatAndVisionFallbackChainsAndBindingProtection(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Now().UTC()
	unhealthyProviders := map[string]bool{"mp-primary": true}

	reg, err := New(db, Options{
		Models: []Model{
			{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}},
		},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		ProbeProvider: func(_ context.Context, route ProviderRoute) error {
			if unhealthyProviders[route.ProviderID] {
				return errors.New("provider 503")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	for _, p := range []models.ModelProvider{
		{ID: "mp-primary", TenantID: "tenant-a", Name: "primary-p", Kind: ProviderKindOpenAICompatible, BaseURL: "https://p1.example.com/v1", Enabled: true, CreatedAt: now, UpdatedAt: now},
		{ID: "mp-backup", TenantID: "tenant-a", Name: "backup-p", Kind: ProviderKindOpenAICompatible, BaseURL: "https://p2.example.com/v1", Enabled: true, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("seed provider %s: %v", p.ID, err)
		}
	}
	for _, e := range []models.ModelCatalogEntry{
		{ID: "mm-p1", TenantID: "tenant-a", ProviderID: "mp-primary", Model: "chat-primary", Capability: "chat", Enabled: true, SupportsTools: true, SupportsVision: true, CreatedAt: now, UpdatedAt: now},
		{ID: "mm-b1", TenantID: "tenant-a", ProviderID: "mp-backup", Model: "chat-backup", Capability: "chat", Enabled: true, SupportsTools: true, SupportsVision: true, CreatedAt: now, UpdatedAt: now},
		{ID: "mm-text", TenantID: "tenant-a", ProviderID: "mp-backup", Model: "chat-text-only", Capability: "chat", Enabled: true, SupportsTools: true, SupportsVision: false, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(&e).Error; err != nil {
			t.Fatalf("seed entry %s: %v", e.ID, err)
		}
	}

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

	// Validate fallback lists.
	if _, err := reg.ValidateOCRFallbacks(ctx, "tenant-a", []string{"chat-text-only"}); err == nil {
		t.Fatal("expected OCR fallback validation to reject non-vision model")
	}
	if _, err := reg.ValidateChatFallbacks(ctx, "tenant-a", []string{"chat-backup", "chat-backup"}); err == nil {
		t.Fatal("expected duplicate fallback model to be rejected")
	}
	chatFB, err := reg.ValidateChatFallbacks(ctx, "tenant-a", []string{"chat-backup"})
	if err != nil || len(chatFB) != 1 || chatFB[0] != "chat-backup" {
		t.Fatalf("ValidateChatFallbacks = (%v, %v)", chatFB, err)
	}
	ocrFB, err := reg.ValidateOCRFallbacks(ctx, "tenant-a", []string{"chat-backup"})
	if err != nil || len(ocrFB) != 1 || ocrFB[0] != "chat-backup" {
		t.Fatalf("ValidateOCRFallbacks = (%v, %v)", ocrFB, err)
	}

	// Bind primary + fallbacks on kb-a1 and tenant vision model = chat-primary.
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-a1").Updates(map[string]any{
		"chat_model":           "chat-primary",
		"chat_fallback_models": EncodeFallbackList(chatFB),
		"ocr_fallback_models":  EncodeFallbackList(ocrFB),
	}).Error; err != nil {
		t.Fatalf("update kb: %v", err)
	}
	if _, err := reg.SetVisionModelSetting(ctx, "tenant-a", Actor{ID: "admin-a"}, VisionModeModel, "chat-primary"); err != nil {
		t.Fatalf("SetVisionModelSetting: %v", err)
	}

	// Pre-flight probe sees primary unhealthy -> transparently promotes chat-backup!
	chatPlan, err := reg.ResolveChatChain(ctx, "tenant-a", "kb-a1")
	if err != nil {
		t.Fatalf("ResolveChatChain: %v", err)
	}
	if chatPlan.Primary != "chat-primary" || len(chatPlan.Candidates) != 1 || chatPlan.Candidates[0] != "chat-backup" || chatPlan.PreFlightFrom != "chat-primary" {
		t.Fatalf("unexpected pre-flight chat plan: %+v", chatPlan)
	}

	visionPlan, err := reg.ResolveVisionChain(ctx, "tenant-a", "kb-a1")
	if err != nil {
		t.Fatalf("ResolveVisionChain: %v", err)
	}
	if visionPlan.Primary != "chat-primary" || len(visionPlan.Candidates) != 1 || visionPlan.Candidates[0] != "chat-backup" || visionPlan.PreFlightFrom != "chat-primary" {
		t.Fatalf("unexpected pre-flight vision plan: %+v", visionPlan)
	}

	// modelIsBound protects models referenced only in fallback chains from provider deletion.
	if err := reg.DeleteProvider(ctx, "tenant-a", Actor{ID: "admin-a"}, "mp-backup"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected ErrConflict deleting provider bound via fallback chain, got %v", err)
	}
}

func TestDeploymentModelPricingAndMapEvictionBounds(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	// Invalid negative pricing on deployment model is rejected at construction.
	if _, err := New(db, Options{
		Models: []Model{{Name: "bad-price", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}, InputCostPerMillionUSD: -1}},
	}); err == nil {
		t.Fatal("expected negative InputCostPerMillionUSD to be rejected")
	}

	reg, err := New(db, Options{
		Models: []Model{
			{
				Name: "deploy-priced", Provider: "local",
				Capabilities:            []model.Capability{model.CapabilityChat},
				InputCostPerMillionUSD:  3.0,
				OutputCostPerMillionUSD: 6.0,
			},
		},
		Defaults:          map[model.Capability]string{model.CapabilityChat: "deploy-priced"},
		RequestsPerMinute: 100,
		HealthTTL:         30 * time.Second,
		Now:               func() time.Time { return now },
		ProbeProvider:     func(context.Context, ProviderRoute) error { return nil },
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

	// ListCatalog surfaces deployment pricing hints.
	catalog, err := reg.ListCatalog(ctx, "tenant-a")
	if err != nil || len(catalog) == 0 {
		t.Fatalf("ListCatalog = (%+v, %v)", catalog, err)
	}
	if catalog[0].InputCostPerMillionUSD != 3.0 || catalog[0].OutputCostPerMillionUSD != 6.0 {
		t.Fatalf("deployment catalog pricing = (%v, %v), want (3.0, 6.0)", catalog[0].InputCostPerMillionUSD, catalog[0].OutputCostPerMillionUSD)
	}

	// RecordUsage estimates non-zero USD cost for deployment model:
	// 1000 * $3/1M ($0.003) + 500 * $6/1M ($0.003) = $0.006.
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "deploy-priced", PromptTokens: 1000, CompletionTokens: 500, RequestID: "req-dp1",
	}); err != nil {
		t.Fatalf("RecordUsage deployment model: %v", err)
	}
	summary, err := reg.UsageSummary(ctx, "tenant-a", "kb-a1", 30)
	if err != nil {
		t.Fatalf("UsageSummary: %v", err)
	}
	if summary.Today.EstimatedCostUSD < 0.0059 || summary.Today.EstimatedCostUSD > 0.0061 {
		t.Fatalf("deployment model EstimatedCostUSD = %f, want 0.006", summary.Today.EstimatedCostUSD)
	}

	// Map eviction bounds r.usage and r.providerHealth under churn.
	origUsageCap, origHealthCap := maxUsageWindowEntries, maxProviderHealthEntries
	maxUsageWindowEntries = 8
	maxProviderHealthEntries = 8
	t.Cleanup(func() {
		maxUsageWindowEntries = origUsageCap
		maxProviderHealthEntries = origHealthCap
	})

	for i := 0; i < 25; i++ {
		now = now.Add(time.Second)
		if err := reg.consumeQuota(ctx, fmt.Sprintf("tenant-%02d", i), model.CapabilityChat); err != nil {
			t.Fatalf("consumeQuota %d: %v", i, err)
		}
		prov := models.ModelProvider{ID: fmt.Sprintf("mp-%02d", i), UpdatedAt: now}
		entry := models.ModelCatalogEntry{Model: "m", Capability: "chat", Enabled: true}
		reg.probeProviderHealth(ctx, prov, []models.ModelCatalogEntry{entry})
	}
	reg.mu.Lock()
	usageLen := len(reg.usage)
	healthLen := len(reg.providerHealth)
	reg.mu.Unlock()
	if usageLen > 8 {
		t.Fatalf("r.usage grew unboundedly: len=%d, want <= 8", usageLen)
	}
	if healthLen > 8 {
		t.Fatalf("r.providerHealth grew unboundedly: len=%d, want <= 8", healthLen)
	}
}
