package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func TestHardCapBudgetConcurrencyClosesTOCTOURaceAndSkipsRedundantScans(t *testing.T) {
	db := openB41TestDB(t)
	var nowMu sync.Mutex
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	reg, err := New(db, Options{
		Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	actor := Actor{ID: "admin-a"}
	enabled := true
	// Hard-cap only policy (no warning thresholds): DailyTokenLimit = 300.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", actor, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 300,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	// Seed 250 tokens used (50 tokens remaining, reservation is 300/4 = 75).
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 150, CompletionTokens: 100, TotalTokens: 250, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Launch 10 concurrent CheckBudget calls: only ONE may pass the hard-cap gate!
	var allowed, blocked atomic.Int32
	var firstReqID atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 10; i++ {
		wg.Add(1)
		reqID := fmt.Sprintf("burst-%d", i)
		go func() {
			defer wg.Done()
			<-start
			_, checkErr := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", reqID, "u1")
			if checkErr == nil {
				allowed.Add(1)
				firstReqID.Store(reqID)
			} else if errors.Is(checkErr, apperror.ErrQuotaExceeded) {
				blocked.Add(1)
			} else {
				t.Errorf("unexpected error from CheckBudget: %v", checkErr)
			}
		}()
	}
	close(start)
	wg.Wait()

	if allowed.Load() != 1 || blocked.Load() != 9 {
		t.Fatalf("TOCTOU hard-cap race: allowed=%d blocked=%d, want 1 and 9", allowed.Load(), blocked.Load())
	}

	// Track SELECT queries on model_usage_events during RecordUsage: since no warning policy is active,
	// RecordUsage must perform ZERO usage-aggregation SELECT scans!
	var usageSelects atomic.Int32
	if err := db.Callback().Query().After("gorm:query").Register("wave1e:count_usage_selects", func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "model_usage_events") {
			usageSelects.Add(1)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}

	winnerReqID, _ := firstReqID.Load().(string)
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 10, CompletionTokens: 10, RequestID: winnerReqID, ActorID: "u1",
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	if usageSelects.Load() != 0 {
		t.Fatalf("RecordUsage with hard-cap-only policy (no warnings) must skip sumPolicyUsage, got %d queries", usageSelects.Load())
	}

	// Reservation released and total DB usage is 270 < 300: next request is allowed again!
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "after-release", "u1"); err != nil {
		t.Fatalf("expected CheckBudget allowed after RecordUsage released reservation, got %v", err)
	}

	// If that caller never calls RecordUsage, advancing past reservation TTL releases the reservation.
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "blocked-during-inflight", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded while previous reservation is active, got %v", err)
	}
	nowMu.Lock()
	now = now.Add(budgetReservationTTL + time.Second)
	nowMu.Unlock()
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "after-ttl", "u1"); err != nil {
		t.Fatalf("expected reservation to expire after TTL, got %v", err)
	}
}

func TestWarnedBudgetsEvictsOldestHalfInsteadOfWipingAll(t *testing.T) {
	origCap := maxWarnedBudgetEntries
	maxWarnedBudgetEntries = 8
	t.Cleanup(func() { maxWarnedBudgetEntries = origCap })

	reg, err := New(nil, Options{})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	base := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		alert := BudgetAlert{Scope: "tenant", Window: "daily", Metric: fmt.Sprintf("m-%02d", i)}
		if !reg.markBudgetWarned("t1", alert, base.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("expected first warn %d to return true", i)
		}
	}
	// Adding 9th entry evicts oldest 4 (m-00..m-03), keeps newest 4 (m-04..m-07) + new m-08 = 5 total.
	if !reg.markBudgetWarned("t1", BudgetAlert{Scope: "tenant", Window: "daily", Metric: "m-08"}, base.Add(8*time.Second)) {
		t.Fatal("expected 9th warn to return true")
	}
	reg.mu.Lock()
	size := len(reg.warnedBudgets)
	reg.mu.Unlock()
	if size != 5 {
		t.Fatalf("warnedBudgets size after eviction = %d, want 5 (newest half + incoming)", size)
	}
	// Newest prior entry m-07 must still be deduplicated (returns false); oldest m-00 was evicted (returns true).
	if reg.markBudgetWarned("t1", BudgetAlert{Scope: "tenant", Window: "daily", Metric: "m-07"}, base.Add(9*time.Second)) {
		t.Fatal("expected recent m-07 to survive oldest-half eviction")
	}
	if !reg.markBudgetWarned("t1", BudgetAlert{Scope: "tenant", Window: "daily", Metric: "m-00"}, base.Add(10*time.Second)) {
		t.Fatal("expected oldest m-00 to have been evicted")
	}
}

func TestHealthPropagatesTenantErrorDeduplicatesProbesAndStampsCheckedAfterProbe(t *testing.T) {
	db := openB41TestDB(t)
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var deployCalls atomic.Int32
	var providerCalls atomic.Int32
	releaseDeploy := make(chan struct{})
	releaseProvider := make(chan struct{})

	reg, err := New(db, Options{
		Models: []Model{
			{
				Name: "deploy-slow", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat},
				Probe: func(context.Context) error {
					deployCalls.Add(1)
					<-releaseDeploy
					// Simulate probe taking 20s before finishing.
					clockMu.Lock()
					now = now.Add(20 * time.Second)
					clockMu.Unlock()
					return nil
				},
			},
		},
		Defaults:  map[model.Capability]string{model.CapabilityChat: "deploy-slow"},
		HealthTTL: 30 * time.Second,
		Now:       nowFn,
		ProbeProvider: func(context.Context, ProviderRoute) error {
			providerCalls.Add(1)
			<-releaseProvider
			return errors.New("upstream TLS handshake failed")
		},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	if err := db.Create(&models.ModelProvider{
		ID: "mp-err", TenantID: "tenant-a", Name: "failing-provider", Kind: ProviderKindOpenAICompatible,
		BaseURL: "https://fail.example.com/v1", Enabled: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if err := db.Create(&models.ModelCatalogEntry{
		ID: "mm-err", TenantID: "tenant-a", ProviderID: "mp-err", Model: "tenant-fail-chat",
		Capability: "chat", Enabled: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed entry: %v", err)
	}

	// 1. Concurrent probes on TTL miss must coalesce into a single execution each.
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	var wg sync.WaitGroup
	results := make([][]HealthStatus, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = reg.Health(ctx)
		}()
	}
	// Give goroutines a moment to pile onto the in-flight probe, then release both probes.
	time.Sleep(30 * time.Millisecond)
	close(releaseDeploy)
	close(releaseProvider)
	wg.Wait()

	if deployCalls.Load() != 1 {
		t.Fatalf("expected concurrent deployment probes coalesced to 1 call, got %d", deployCalls.Load())
	}
	if providerCalls.Load() != 1 {
		t.Fatalf("expected concurrent tenant provider probes coalesced to 1 call, got %d", providerCalls.Load())
	}

	// 2. Tenant HealthStatus MUST carry the underlying probe error message!
	var tenantStatus *HealthStatus
	for i := range results[0] {
		if results[0][i].Model == "tenant-fail-chat" {
			tenantStatus = &results[0][i]
			break
		}
	}
	if tenantStatus == nil || tenantStatus.Healthy || tenantStatus.Error != "upstream TLS handshake failed" {
		t.Fatalf("expected tenant HealthStatus error preserved, got %+v", tenantStatus)
	}

	// 3. Deployment probe finished at t=20s; advancing to t=35s (35s > 30s TTL from start,
	//    but only 15s < 30s from finish) MUST still be a cache hit because checked was stamped AFTER probe finished!
	clockMu.Lock()
	now = now.Add(15 * time.Second)
	clockMu.Unlock()
	reg.Health(ctx)
	if deployCalls.Load() != 1 {
		t.Fatalf("checked must be stamped after probe completion (expected 1 call at finish+15s), got %d", deployCalls.Load())
	}
}

func TestBoundModelSetProtectsTenantOCRVisionModelAndVisionChainRespectsNone(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Now().UTC()
	reg, err := New(db, Options{
		Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Cipher:   fakeCipher{},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	actor := Actor{ID: "admin-a"}
	supportsVision := true
	prov, err := reg.CreateProvider(ctx, "tenant-a", actor, ProviderInput{
		Name:    "vision-p",
		Kind:    ProviderKindOpenAICompatible,
		BaseURL: "https://vision.example.com/v1",
		Models: []CatalogEntryInput{
			{Model: "vision-primary", Capability: "chat", SupportsVision: &supportsVision},
			{Model: "vision-backup", Capability: "chat", SupportsVision: &supportsVision},
		},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	// Configure kb-a1 with ocr_fallback_models while tenant vision setting is inherit with NO deployment vision model (EffectiveSource=="none").
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-a1").
		Update("ocr_fallback_models", EncodeFallbackList([]string{"vision-backup"})).Error; err != nil {
		t.Fatalf("set ocr_fallback_models: %v", err)
	}
	setting, err := reg.GetVisionModelSetting(ctx, "tenant-a")
	if err != nil || setting.EffectiveSource != "none" || setting.EffectiveModel != "" {
		t.Fatalf("expected EffectiveSource=none, got %+v (err=%v)", setting, err)
	}
	plan, err := reg.ResolveVisionChain(ctx, "tenant-a", "kb-a1")
	if err != nil {
		t.Fatalf("ResolveVisionChain: %v", err)
	}
	if len(plan.Candidates) != 0 || plan.Primary != "" {
		t.Fatalf("ResolveVisionChain must NOT silently activate ocr_fallback_models when EffectiveSource==none, got %+v", plan)
	}

	// Clear kb-a1 fallback so ONLY tenants.ocr_vision_model binds vision-primary.
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-a1").
		Update("ocr_fallback_models", "[]").Error; err != nil {
		t.Fatalf("clear ocr_fallback_models: %v", err)
	}
	if _, err := reg.SetVisionModelSetting(ctx, "tenant-a", actor, VisionModeModel, "vision-primary"); err != nil {
		t.Fatalf("SetVisionModelSetting: %v", err)
	}

	// Deleting provider or removing/re-typing vision-primary MUST fail with ErrConflict!
	if err := reg.DeleteProvider(ctx, "tenant-a", actor, prov.ID); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected ErrConflict deleting provider bound to tenants.ocr_vision_model, got %v", err)
	}
	if _, err := reg.UpdateProvider(ctx, "tenant-a", actor, prov.ID, ProviderInput{
		Name:    "vision-p",
		Kind:    ProviderKindOpenAICompatible,
		BaseURL: "https://vision.example.com/v1",
		Models:  []CatalogEntryInput{{Model: "vision-backup", Capability: "chat", SupportsVision: &supportsVision}},
	}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected ErrConflict removing model bound to tenants.ocr_vision_model, got %v", err)
	}

	// Disabling tenant vision model unbinds it and allows DeleteProvider to succeed.
	if _, err := reg.SetVisionModelSetting(ctx, "tenant-a", actor, VisionModeDisabled, ""); err != nil {
		t.Fatalf("disable vision: %v", err)
	}
	if err := reg.DeleteProvider(ctx, "tenant-a", actor, prov.ID); err != nil {
		t.Fatalf("DeleteProvider after unbinding vision model failed: %v", err)
	}
	_ = now
}
