package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type spyMetricsRecorder struct {
	mu     sync.Mutex
	counts map[string]int64
}

func newSpyMetricsRecorder() *spyMetricsRecorder {
	return &spyMetricsRecorder{counts: make(map[string]int64)}
}

func (m *spyMetricsRecorder) Inc(name string, _ map[string]string) {
	m.mu.Lock()
	m.counts[name]++
	m.mu.Unlock()
}

func (m *spyMetricsRecorder) Add(name string, value int64, _ map[string]string) {
	m.mu.Lock()
	m.counts[name] += value
	m.mu.Unlock()
}

func (m *spyMetricsRecorder) Observe(string, time.Duration, map[string]string) {}

func (m *spyMetricsRecorder) count(name string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[name]
}

func TestAtomicBudgetWatermarkClosesDBCommitTOCTOU(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	reg, err := New(db, Options{
		Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:         func() time.Time { return now },
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 300,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	// Seed event #1 (100 tokens).
	seed := models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 60, CompletionTokens: 40, TotalTokens: 100, CreatedAt: now,
	}
	if err := db.Create(&seed).Error; err != nil {
		t.Fatalf("seed event 1: %v", err)
	}

	// Capture watermark before request A commits event #2.
	dayStart, monthStart := utcWindowStarts(now)
	var beforeUsage dualScopeUsage
	if err := tenantdb.InTx(ctx, db, "tenant-a", func(tx *gorm.DB) error {
		var uErr error
		beforeUsage, uErr = sumPolicyUsage(tx, "tenant-a", "kb-a1", dayStart, monthStart, false, true, false)
		return uErr
	}); err != nil {
		t.Fatalf("sumPolicyUsage before: %v", err)
	}
	if beforeUsage.KBMaxEventID != int64(seed.ID) {
		t.Fatalf("KBMaxEventID before = %d, want %d", beforeUsage.KBMaxEventID, seed.ID)
	}

	// Request A reserves and then records 200 tokens (reaches hard limit 300, writes event #2 + watermark).
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-a", "u1"); err != nil {
		t.Fatalf("req-a CheckBudget: %v", err)
	}
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 120, CompletionTokens: 80, RequestID: "req-a", ActorID: "u1",
	}); err != nil {
		t.Fatalf("req-a RecordUsage: %v", err)
	}

	// PendingUsage ignores committed watermark entries (req-a itself was released).
	if pendTok, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pendTok != 0 {
		t.Fatalf("PendingUsage must ignore committed watermarks, got %d", pendTok)
	}

	// Simulate Request B that read DB before event #2 (dbMaxEventID == seed.ID, remaining = 200):
	// TryReserve MUST count committed event #2 (200 tokens >= remaining 200) and deny admission!
	staleRes, err := shared.TryReserve(ctx, AtomicReserveRequest{
		TenantID:          "tenant-a",
		KnowledgeBaseID:   "kb-a1",
		RequestID:         "req-b",
		Operation:         "chat",
		ReserveTokens:     75,
		MaxPendingTokens:  200,
		MaxPendingCostUSD: -1,
		DBMaxEventID:      beforeUsage.KBMaxEventID,
		TTL:               2 * time.Minute,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("stale TryReserve: %v", err)
	}
	if staleRes.Admitted || staleRes.PendingTokens != 200 {
		t.Fatalf("stale DB snapshot MUST see committed watermark 200 and deny: got %+v", staleRes)
	}

	// Simulate Request C that read DB AFTER event #2 (dbMaxEventID == event #2):
	// committed event #2 is already in DB sum, so TryReserve MUST NOT double-count it!
	var afterUsage dualScopeUsage
	if err := tenantdb.InTx(ctx, db, "tenant-a", func(tx *gorm.DB) error {
		var uErr error
		afterUsage, uErr = sumPolicyUsage(tx, "tenant-a", "kb-a1", dayStart, monthStart, false, true, false)
		return uErr
	}); err != nil {
		t.Fatalf("sumPolicyUsage after: %v", err)
	}
	if afterUsage.KBMaxEventID <= beforeUsage.KBMaxEventID {
		t.Fatalf("expected KBMaxEventID to advance: before=%d after=%d", beforeUsage.KBMaxEventID, afterUsage.KBMaxEventID)
	}
	freshRes, err := shared.TryReserve(ctx, AtomicReserveRequest{
		TenantID:          "tenant-a",
		KnowledgeBaseID:   "kb-a1",
		RequestID:         "req-c",
		Operation:         "chat",
		ReserveTokens:     50,
		MaxPendingTokens:  100,
		MaxPendingCostUSD: -1,
		DBMaxEventID:      afterUsage.KBMaxEventID,
		TTL:               2 * time.Minute,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("fresh TryReserve: %v", err)
	}
	if !freshRes.Admitted || freshRes.PendingTokens != 50 {
		t.Fatalf("fresh DB snapshot must not double-count watermark: got %+v", freshRes)
	}
}

func TestRedisBudgetStoreRejectsEmptyRequestIDForNonZeroReservation(t *testing.T) {
	// Client will never be dialed because validation fails before script execution.
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	defer client.Close()
	store := NewRedisBudgetStore(client, "test:budget")

	if _, err := store.TryReserve(context.Background(), AtomicReserveRequest{
		TenantID: "t1", RequestID: "", ReserveTokens: 100, MaxPendingTokens: 500, MaxPendingCostUSD: -1,
	}); err == nil || !strings.Contains(err.Error(), "request id is required") {
		t.Fatalf("expected empty requestID rejection for token reservation, got %v", err)
	}
	if _, err := store.TryReserve(context.Background(), AtomicReserveRequest{
		TenantID: "t1", RequestID: "   ", ReserveCostUSD: 0.01, MaxPendingTokens: -1, MaxPendingCostUSD: 1.0,
	}); err == nil || !strings.Contains(err.Error(), "request id is required") {
		t.Fatalf("expected empty requestID rejection for cost reservation, got %v", err)
	}
}

type failingAtomicBudgetStore struct {
	tryCalls     atomic.Int32
	pendingCalls atomic.Int32
	reserveCalls atomic.Int32
	delay        time.Duration
	fail         atomic.Bool
	releaseCh    chan context.Context
}

func (f *failingAtomicBudgetStore) PendingUsage(ctx context.Context, _, _ string, _ time.Time) (int64, float64, error) {
	f.pendingCalls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		}
	}
	if f.fail.Load() {
		return 0, 0, errors.New("redis down")
	}
	return 0, 0, nil
}

func (f *failingAtomicBudgetStore) Reserve(context.Context, string, string, string, string, int64, float64, time.Duration, time.Time) error {
	f.reserveCalls.Add(1)
	if f.fail.Load() {
		return errors.New("redis down")
	}
	return nil
}

func (f *failingAtomicBudgetStore) Release(ctx context.Context, _, _, _ string) error {
	if f.releaseCh != nil {
		f.releaseCh <- ctx
	}
	return nil
}

func (f *failingAtomicBudgetStore) Clear(context.Context, string, string) error { return nil }

func (f *failingAtomicBudgetStore) ConsumeRPM(context.Context, string, string, int, time.Time) (bool, error) {
	if f.fail.Load() {
		return false, errors.New("redis down")
	}
	return true, nil
}

func (f *failingAtomicBudgetStore) TryReserve(ctx context.Context, req AtomicReserveRequest) (AtomicReserveResult, error) {
	f.tryCalls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return AtomicReserveResult{}, ctx.Err()
		}
	}
	if f.fail.Load() {
		return AtomicReserveResult{}, errors.New("redis timeout")
	}
	return AtomicReserveResult{Admitted: true, PendingTokens: req.ReserveTokens, PendingCost: req.ReserveCostUSD}, nil
}

func (f *failingAtomicBudgetStore) CommitUsage(context.Context, AtomicCommitRequest) error {
	if f.fail.Load() {
		return errors.New("redis down")
	}
	return nil
}

func TestBudgetStoreOutageBoundsTimeoutTripsBackoffSkipsPGRequeryAndFailClosed(t *testing.T) {
	origTimeout := budgetStoreTimeout
	origBackoff := budgetStoreBackoff
	budgetStoreTimeout = 40 * time.Millisecond
	budgetStoreBackoff = 5 * time.Second
	t.Cleanup(func() {
		budgetStoreTimeout = origTimeout
		budgetStoreBackoff = origBackoff
	})

	db := openB41TestDB(t)
	var nowMu sync.Mutex
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	metricsSpy := newSpyMetricsRecorder()
	store := &failingAtomicBudgetStore{delay: 2 * time.Second}
	store.fail.Store(true)

	reg, err := New(db, Options{
		Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:         nowFn,
		Metrics:     metricsSpy,
		BudgetStore: store,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 400,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}

	// Count model_usage_events SELECTs during CheckBudget when Redis hangs.
	// GORM .Scan() runs through the Row callback.
	var usageSelects atomic.Int32
	countUsage := func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "model_usage_events") {
			usageSelects.Add(1)
		}
	}
	if err := db.Callback().Row().After("gorm:row").Register("p115:count_usage_selects_row", countUsage); err != nil {
		t.Fatalf("register row callback: %v", err)
	}
	if err := db.Callback().Query().After("gorm:query").Register("p115:count_usage_selects_q", countUsage); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	started := time.Now()
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-outage-1", "u1"); err != nil {
		t.Fatalf("fail-open CheckBudget during outage should degrade cleanly, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("hanging Redis call was not bounded by budgetStoreTimeout: elapsed=%v", elapsed)
	}
	if got := usageSelects.Load(); got != 1 {
		t.Fatalf("expected exactly 1 PG usage query (no re-query on fallback), got %d", got)
	}
	if store.tryCalls.Load() != 1 || store.pendingCalls.Load() != 0 || store.reserveCalls.Load() != 0 {
		t.Fatalf("expected exactly 1 TryReserve attempt (no 3x serial retries), got try=%d pending=%d reserve=%d",
			store.tryCalls.Load(), store.pendingCalls.Load(), store.reserveCalls.Load())
	}
	if metricsSpy.count("model_budget_store_fallback_total") == 0 {
		t.Fatalf("expected model_budget_store_fallback_total incremented on outage")
	}

	// Immediate second call during 5s backoff skips Redis completely (0 additional TryReserve calls).
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-outage-2", "u1"); err != nil {
		t.Fatalf("backoff CheckBudget: %v", err)
	}
	if store.tryCalls.Load() != 1 {
		t.Fatalf("backoff cooldown must skip Redis calls, got tryCalls=%d", store.tryCalls.Load())
	}

	// Advance past 5s backoff and restore Redis: backoff clears on success.
	store.delay = 0
	store.fail.Store(false)
	nowMu.Lock()
	now = now.Add(6 * time.Second)
	nowMu.Unlock()
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-recovered", "u1"); err != nil {
		t.Fatalf("recovered CheckBudget: %v", err)
	}
	if store.tryCalls.Load() != 2 || reg.budgetStoreBackoffUntil.Load() != 0 {
		t.Fatalf("expected recovery to call store and clear backoff: tryCalls=%d backoff=%d",
			store.tryCalls.Load(), reg.budgetStoreBackoffUntil.Load())
	}

	// BudgetStoreFailClosed=true rejects hard-cap calls with ErrBudgetStoreUnavailable when store fails.
	store.fail.Store(true)
	regFailClosed, err := New(db, Options{
		Models:                []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:              map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:                   nowFn,
		Metrics:               metricsSpy,
		BudgetStore:           store,
		BudgetStoreFailClosed: true,
	})
	if err != nil {
		t.Fatalf("new fail-closed registry: %v", err)
	}
	if _, err := regFailClosed.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-fc-1", "u1"); !errors.Is(err, ErrBudgetStoreUnavailable) {
		t.Fatalf("BudgetStoreFailClosed under hard cap must return ErrBudgetStoreUnavailable, got %v", err)
	}
	// While in backoff, fail-closed also rejects immediately without touching Redis.
	callsBefore := store.tryCalls.Load()
	if _, err := regFailClosed.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-fc-2", "u1"); !errors.Is(err, ErrBudgetStoreUnavailable) {
		t.Fatalf("BudgetStoreFailClosed during backoff must return ErrBudgetStoreUnavailable, got %v", err)
	}
	if store.tryCalls.Load() != callsBefore {
		t.Fatalf("fail-closed backoff must not dial Redis")
	}
}

func TestRecordUsageKeepReservationRetainsReservationAcrossTurns(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	reg, err := New(db, Options{
		Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:         func() time.Time { return now },
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 400,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}

	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-multi", "u1"); err != nil {
		t.Fatalf("CheckBudget: %v", err)
	}
	// Intermediate tool turn records usage with KeepReservation=true.
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 30, CompletionTokens: 20, RequestID: "req-multi", ActorID: "u1",
		KeepReservation: true,
	}); err != nil {
		t.Fatalf("intermediate RecordUsage: %v", err)
	}
	if pendTok, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pendTok != 100 {
		t.Fatalf("KeepReservation=true must keep reservation active (pending=100), got %d", pendTok)
	}

	// Final turn records usage with KeepReservation=false -> releases reservation!
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 20, CompletionTokens: 20, RequestID: "req-multi", ActorID: "u1",
		KeepReservation: false,
	}); err != nil {
		t.Fatalf("final RecordUsage: %v", err)
	}
	if pendTok, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pendTok != 0 {
		t.Fatalf("final RecordUsage must release reservation, got pending=%d", pendTok)
	}
}

type kbFailAfterTenantReserveStore struct {
	*memAtomicSharedBudgetStore
	cancelCaller      context.CancelFunc
	rollbackCtxErr    error
	rollbackHasCancel bool
	rollbackCalled    bool
}

func (s *kbFailAfterTenantReserveStore) TryReserve(ctx context.Context, req AtomicReserveRequest) (AtomicReserveResult, error) {
	if req.KnowledgeBaseID == "" {
		res, err := s.memAtomicSharedBudgetStore.TryReserve(ctx, req)
		// Simulate caller context canceling right after tenant TryReserve succeeds.
		if s.cancelCaller != nil {
			s.cancelCaller()
		}
		return res, err
	}
	return AtomicReserveResult{Admitted: false, PendingTokens: 999}, nil
}

func (s *kbFailAfterTenantReserveStore) Release(ctx context.Context, tenantID, kbID, requestID string) error {
	s.rollbackCalled = true
	s.rollbackCtxErr = ctx.Err()
	_, s.rollbackHasCancel = ctx.Deadline()
	return s.memAtomicSharedBudgetStore.Release(ctx, tenantID, kbID, requestID)
}

func TestKBRollbackUsesUncanceledBoundedContextAndCostPolicyCacheInvalidates(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	parentCtx, cancel := context.WithCancel(tenantdb.WithTenant(context.Background(), "tenant-a"))
	store := &kbFailAfterTenantReserveStore{
		memAtomicSharedBudgetStore: &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()},
		cancelCaller:               cancel,
	}
	metricsSpy := newSpyMetricsRecorder()
	reg, err := New(db, Options{
		Models:      []Model{{Name: "unpriced-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "unpriced-chat"},
		Now:         func() time.Time { return now },
		Metrics:     metricsSpy,
		BudgetStore: store,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	baseCtx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(baseCtx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		DailyTokenLimit: 1000,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}
	if _, err := reg.UpsertBudgetPolicy(baseCtx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID:   "kb-a1",
		DailyTokenLimit:   400,
		DailyCostLimitUSD: 1.0,
		Enabled:           &enabled,
	}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}

	// 1. KB denial after caller ctx canceled must still roll back tenant reservation with live bounded ctx.
	if _, err := reg.CheckBudget(parentCtx, "tenant-a", "kb-a1", "chat", "req-rb", "u1"); err == nil {
		t.Fatal("expected KB denial error")
	}
	if !store.rollbackCalled {
		t.Fatal("expected tenant rollback Release to be called")
	}
	if store.rollbackCtxErr != nil {
		t.Fatalf("tenant rollback context must not inherit caller cancellation, got err=%v", store.rollbackCtxErr)
	}
	if !store.rollbackHasCancel {
		t.Fatal("tenant rollback context must carry a bounded timeout deadline")
	}

	// 2. Unpriced alert cost-budget lookup is cached (1 policy query across 3 RecordUsage calls)
	//    and invalidated immediately when policy is deleted.
	var policySelects atomic.Int32
	if err := db.Callback().Query().After("gorm:query").Register("p115:count_cost_policy_selects", func(tx *gorm.DB) {
		if tx.Statement != nil {
			sqlText := strings.ToLower(tx.Statement.SQL.String())
			if strings.Contains(sqlText, "model_budget_policies") && strings.Contains(sqlText, "daily_cost_limit_usd") {
				policySelects.Add(1)
			}
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := reg.RecordUsage(baseCtx, UsageRecordInput{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "unpriced-chat",
			PromptTokens: 10, CompletionTokens: 10, RequestID: "unp", ActorID: "u1",
		}); err != nil {
			t.Fatalf("RecordUsage %d: %v", i, err)
		}
	}
	if got := policySelects.Load(); got != 1 {
		t.Fatalf("expected hasCostBudgetPolicy cached (1 DB query across 3 calls), got %d", got)
	}
	if got := metricsSpy.count("model_usage_unpriced_total"); got != 3 {
		t.Fatalf("expected 3 unpriced alerts from cache, got %d", got)
	}

	// Delete KB cost policy -> cache invalidated -> next RecordUsage re-queries once and stops alerting.
	if err := reg.DeleteBudgetPolicy(baseCtx, "tenant-a", Actor{ID: "admin-a"}, "kb-a1"); err != nil {
		t.Fatalf("DeleteBudgetPolicy: %v", err)
	}
	if err := reg.RecordUsage(baseCtx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "unpriced-chat",
		PromptTokens: 10, CompletionTokens: 10, RequestID: "unp-after", ActorID: "u1",
	}); err != nil {
		t.Fatalf("RecordUsage after delete: %v", err)
	}
	if got := policySelects.Load(); got != 2 {
		t.Fatalf("expected cache invalidation after DeleteBudgetPolicy (2 queries total), got %d", got)
	}
	if got := metricsSpy.count("model_usage_unpriced_total"); got != 3 {
		t.Fatalf("expected no unpriced alert after cost policy deleted, got %d", got)
	}
}

func TestDeploymentModelSupportsVisionExposedInListCatalog(t *testing.T) {
	db := openB41TestDB(t)
	reg, err := New(db, Options{
		Models: []Model{
			{Name: "deploy-text", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}},
			{Name: "deploy-vision", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}, SupportsVision: true},
		},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-text"},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	items, err := reg.ListCatalog(tenantdb.WithTenant(context.Background(), "tenant-a"), "tenant-a")
	if err != nil {
		t.Fatalf("ListCatalog: %v", err)
	}
	foundText, foundVision := false, false
	for _, item := range items {
		switch item.Model {
		case "deploy-text":
			foundText = true
			if item.SupportsVision {
				t.Fatalf("deploy-text must report SupportsVision=false")
			}
		case "deploy-vision":
			foundVision = true
			if !item.SupportsVision {
				t.Fatalf("deploy-vision must report SupportsVision=true")
			}
		}
	}
	if !foundText || !foundVision {
		t.Fatalf("missing deployment models in catalog: %+v", items)
	}
}

func TestBudgetLockNotHeldAcrossRedisIO(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	barrierStore := &barrierAtomicBudgetStore{entered: entered, release: release}

	reg, err := New(db, Options{
		Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:         func() time.Time { return now },
		BudgetStore: barrierStore,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1", DailyTokenLimit: 1000, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}

	var wg sync.WaitGroup
	for _, reqID := range []string{"req-1", "req-2"} {
		wg.Add(1)
		id := reqID
		go func() {
			defer wg.Done()
			_, _ = reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", id, "u1")
		}()
	}

	// Both same-tenant goroutines MUST reach TryReserve concurrently (if r.budgetLock
	// were held across Redis I/O, the 2nd goroutine would deadlock waiting on the 1st).
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			close(release)
			t.Fatalf("same-tenant CheckBudget blocked on mutex across Redis I/O (only %d/2 entered)", i)
		}
	}
	close(release)
	wg.Wait()
}

type barrierAtomicBudgetStore struct {
	entered chan struct{}
	release chan struct{}
}

func (b *barrierAtomicBudgetStore) PendingUsage(context.Context, string, string, time.Time) (int64, float64, error) {
	return 0, 0, nil
}
func (b *barrierAtomicBudgetStore) Reserve(context.Context, string, string, string, string, int64, float64, time.Duration, time.Time) error {
	return nil
}
func (b *barrierAtomicBudgetStore) Release(context.Context, string, string, string) error { return nil }
func (b *barrierAtomicBudgetStore) Clear(context.Context, string, string) error           { return nil }
func (b *barrierAtomicBudgetStore) ConsumeRPM(context.Context, string, string, int, time.Time) (bool, error) {
	return true, nil
}
func (b *barrierAtomicBudgetStore) TryReserve(ctx context.Context, req AtomicReserveRequest) (AtomicReserveResult, error) {
	b.entered <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return AtomicReserveResult{}, ctx.Err()
	}
	return AtomicReserveResult{Admitted: true, PendingTokens: req.ReserveTokens}, nil
}
func (b *barrierAtomicBudgetStore) CommitUsage(context.Context, AtomicCommitRequest) error {
	return nil
}

func TestRedisBudgetStoreLiveLuaWatermarkAndKeepReservation(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping redis %s: %v", addr, err)
	}
	store := NewRedisBudgetStore(client, "test:p115:"+t.Name())
	_ = store.Clear(ctx, "t1", "kb1")
	t.Cleanup(func() { _ = store.Clear(ctx, "t1", "kb1") })

	now := time.Now().UTC()
	// 1. Reserve req-1 (100 tokens, maxPending=200).
	res, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-1", Operation: "chat",
		ReserveTokens: 100, MaxPendingTokens: 200, MaxPendingCostUSD: -1, DBMaxEventID: 10,
		TTL: 2 * time.Minute, Now: now,
	})
	if err != nil || !res.Admitted || res.PendingTokens != 100 {
		t.Fatalf("initial TryReserve = (%+v, %v)", res, err)
	}

	// 2. CommitUsage with KeepReservation=true (event 11, 80 tokens): req-1 remains active AND watermark 11 written.
	if err := store.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-1",
		EventID: 11, Tokens: 80, KeepReservation: true, CommitTTL: 30 * time.Second, Now: now,
	}); err != nil {
		t.Fatalf("intermediate CommitUsage: %v", err)
	}
	// PendingUsage ignores committed watermark 11, returns only req-1's 100.
	if pend, _, err := store.PendingUsage(ctx, "t1", "kb1", now); err != nil || pend != 100 {
		t.Fatalf("PendingUsage after intermediate commit = (%d, %v), want 100", pend, err)
	}

	// 3. Final CommitUsage with KeepReservation=false (event 12, 120 tokens): deletes req-1, writes watermark 12.
	if err := store.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-1",
		EventID: 12, Tokens: 120, KeepReservation: false, CommitTTL: 30 * time.Second, Now: now,
	}); err != nil {
		t.Fatalf("final CommitUsage: %v", err)
	}
	if pend, _, err := store.PendingUsage(ctx, "t1", "kb1", now); err != nil || pend != 0 {
		t.Fatalf("PendingUsage after final commit = (%d, %v), want 0", pend, err)
	}

	// 4. Stale reader (DBMaxEventID=10) sees BOTH committed:11 (80) + committed:12 (120) = 200 >= 200 -> DENIED!
	stale, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-2", Operation: "chat",
		ReserveTokens: 50, MaxPendingTokens: 200, MaxPendingCostUSD: -1, DBMaxEventID: 10,
		TTL: 2 * time.Minute, Now: now,
	})
	if err != nil || stale.Admitted || stale.PendingTokens != 200 {
		t.Fatalf("stale reader must see 200 committed watermark tokens and be denied: (%+v, %v)", stale, err)
	}

	// 5. Mid reader (DBMaxEventID=11) sees ONLY committed:12 (120 < 200) -> ADMITTED with 120+50=170!
	mid, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-3", Operation: "chat",
		ReserveTokens: 50, MaxPendingTokens: 200, MaxPendingCostUSD: -1, DBMaxEventID: 11,
		TTL: 2 * time.Minute, Now: now,
	})
	if err != nil || !mid.Admitted || mid.PendingTokens != 170 {
		t.Fatalf("mid reader must see committed:12 (120) + own 50 = 170: (%+v, %v)", mid, err)
	}

	// 6. Fresh reader (DBMaxEventID=12) ignores both committed:11 and committed:12, sees only req-3 (50)!
	fresh, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1", RequestID: "req-4", Operation: "chat",
		ReserveTokens: 50, MaxPendingTokens: 200, MaxPendingCostUSD: -1, DBMaxEventID: 12,
		TTL: 2 * time.Minute, Now: now,
	})
	if err != nil || !fresh.Admitted || fresh.PendingTokens != 100 {
		t.Fatalf("fresh reader must see only req-3 (50) + own 50 = 100: (%+v, %v)", fresh, err)
	}

	// 7. M2 UTC rollover: a committed watermark created before WindowStartMS is ignored
	//    even when DBMaxEventID == 0 (first call after midnight rollover).
	beforeMidnight := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	afterMidnight := time.Date(2026, 6, 16, 0, 0, 5, 0, time.UTC)
	dayStartMS := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC).UnixMilli()
	_ = store.Clear(ctx, "t1", "kb-rollover")
	t.Cleanup(func() { _ = store.Clear(ctx, "t1", "kb-rollover") })
	if err := store.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb-rollover", EventID: 99, Tokens: 1000,
		CommitTTL: 30 * time.Second, CreatedAt: beforeMidnight, Now: beforeMidnight,
	}); err != nil {
		t.Fatalf("pre-midnight CommitUsage: %v", err)
	}
	rolled, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t1", KnowledgeBaseID: "kb-rollover", RequestID: "req-newday", Operation: "chat",
		ReserveTokens: 100, MaxPendingTokens: 1000, MaxPendingCostUSD: -1, DBMaxEventID: 0,
		WindowStartMS: dayStartMS, TTL: 2 * time.Minute, Now: afterMidnight,
	})
	if err != nil || !rolled.Admitted || rolled.PendingTokens != 100 {
		t.Fatalf("post-midnight TryReserve must ignore pre-midnight watermark: (%+v, %v)", rolled, err)
	}

	// 8. C1: CommitUsage prunes expired watermark fields so heavy RecordUsage traffic
	//    does not accumulate stale fields between TryReserve calls.
	if err := store.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb-rollover", EventID: 100, Tokens: 50,
		CommitTTL: 30 * time.Second, CreatedAt: afterMidnight.Add(40 * time.Second), Now: afterMidnight.Add(40 * time.Second),
	}); err != nil {
		t.Fatalf("pruning CommitUsage: %v", err)
	}
	fields, err := client.HKeys(ctx, store.reservationKey("t1", "kb-rollover")).Result()
	if err != nil {
		t.Fatalf("HKeys: %v", err)
	}
	for _, f := range fields {
		if f == "committed:99" {
			t.Fatalf("expected CommitUsage to prune expired committed:99, remaining keys=%v", fields)
		}
	}
}

func TestRecordUsageSkipsRedisWithoutHardCapAndScopingByHardCap(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}
	reg, err := New(db, Options{
		Models: []Model{
			{Name: "chat-a", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}},
		},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "chat-a"},
		Now:         func() time.Time { return now },
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := context.Background()

	// 1. No budget policy at all -> RecordUsage must NOT call CommitUsage on Redis.
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 100, CompletionTokens: 50, RequestID: "req-no-cap",
	}); err != nil {
		t.Fatalf("RecordUsage without policy: %v", err)
	}
	if len(shared.commitCalls) != 0 {
		t.Fatalf("expected 0 Redis CommitUsage calls without hard-cap policy, got %d", len(shared.commitCalls))
	}

	// 2. Warn-only policy (no hard cap) -> still 0 Redis CommitUsage calls.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		DailyTokenWarn: 500,
	}); err != nil {
		t.Fatalf("upsert warn-only policy: %v", err)
	}
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 100, CompletionTokens: 50, RequestID: "req-warn-only",
	}); err != nil {
		t.Fatalf("RecordUsage under warn-only policy: %v", err)
	}
	if len(shared.commitCalls) != 0 {
		t.Fatalf("expected 0 Redis CommitUsage calls under warn-only policy, got %d", len(shared.commitCalls))
	}

	// 3. KB-only hard cap -> ONLY kb-a1 gets CommitUsage, NOT tenant "" scope!
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 1000,
	}); err != nil {
		t.Fatalf("upsert kb hard cap: %v", err)
	}
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 100, CompletionTokens: 50, RequestID: "req-kb-cap",
	}); err != nil {
		t.Fatalf("RecordUsage under kb hard cap: %v", err)
	}
	if len(shared.commitCalls) != 1 || shared.commitCalls[0].KnowledgeBaseID != "kb-a1" {
		t.Fatalf("expected exactly 1 CommitUsage targeting kb-a1 only, got %+v", shared.commitCalls)
	}

	// 4. Subsequent CommitUsage after TTL expiry prunes the expired committed field.
	now = now.Add(35 * time.Second)
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 50, CompletionTokens: 50, RequestID: "req-kb-cap-2",
	}); err != nil {
		t.Fatalf("second RecordUsage: %v", err)
	}
	if got := len(shared.committed["tenant-a|kb-a1"]); got != 1 {
		t.Fatalf("expected expired watermark pruned leaving 1 active watermark, got %d (%+v)", got, shared.committed["tenant-a|kb-a1"])
	}
}

func TestBudgetWatermarkUTCMidnightRolloverAndPerScopeMaxEventID(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}
	reg, err := New(db, Options{
		Models: []Model{
			{Name: "chat-a", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}},
		},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "chat-a"},
		Now:         func() time.Time { return now },
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := context.Background()

	// Tenant hard cap = 5000, KB-1 hard cap = 1000.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		DailyTokenLimit: 5000,
	}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 1000,
	}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}

	// Exhaust KB-1's 1000-token daily cap at 23:59:55 UTC (writes watermark with CreatedAt=23:59:55 UTC).
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 600, CompletionTokens: 400, RequestID: "req-eod",
	}); err != nil {
		t.Fatalf("record EOD usage: %v", err)
	}
	// At 23:59:58 UTC, KB-1 is blocked.
	now = time.Date(2026, 6, 15, 23, 59, 58, 0, time.UTC)
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-still-eod", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded before midnight, got %v", err)
	}
	// At 00:00:05 UTC (10s later, within watermark 30s TTL!), daily cap rolled over:
	// pre-midnight watermark must be ignored and request admitted!
	now = time.Date(2026, 6, 16, 0, 0, 5, 0, time.UTC)
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-after-midnight", "u1"); err != nil {
		t.Fatalf("expected admission after UTC midnight rollover despite live 30s watermark, got %v", err)
	}
	reg.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", "req-after-midnight")

	// Per-scope max_event_id isolation: create KB-2 event with higher ID than KB-1.
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "chat-a", PromptTokens: 100, CompletionTokens: 0, RequestID: "req-kb1-1",
	}); err != nil {
		t.Fatalf("record kb1 usage: %v", err)
	}
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", Operation: "chat",
		Model: "chat-a", PromptTokens: 200, CompletionTokens: 0, RequestID: "req-kb2-1",
	}); err != nil {
		t.Fatalf("record kb2 usage: %v", err)
	}
	dayStart, monthStart := utcWindowStarts(now)
	var usage dualScopeUsage
	if err := tenantdb.InTx(ctx, db, "tenant-a", func(tx *gorm.DB) error {
		var sumErr error
		usage, sumErr = sumPolicyUsage(tx, "tenant-a", "kb-a1", dayStart, monthStart, true, true, false)
		return sumErr
	}); err != nil {
		t.Fatalf("sumPolicyUsage: %v", err)
	}
	if usage.TenantMaxEventID <= usage.KBMaxEventID {
		t.Fatalf("expected TenantMaxEventID (%d) > KBMaxEventID (%d) after kb-a2 event", usage.TenantMaxEventID, usage.KBMaxEventID)
	}
	if usage.KBMaxEventID <= 0 {
		t.Fatalf("expected KBMaxEventID > 0 for kb-a1, got %d", usage.KBMaxEventID)
	}
}

func TestDeploymentVisionModelAcceptedByVisionSettingAndOCRFallbacks(t *testing.T) {
	db := openB41TestDB(t)
	if err := db.AutoMigrate(&models.Tenant{}, &models.ModelProvider{}, &models.ModelCatalogEntry{}); err != nil {
		t.Fatalf("migrate vision tables: %v", err)
	}
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	reg, err := New(db, Options{
		Models: []Model{
			{Name: "deepseek-chat", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}},
			{Name: "qwen-vl-max", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}, SupportsVision: true},
		},
		Defaults:              map[model.Capability]string{model.CapabilityChat: "deepseek-chat"},
		DeploymentVisionModel: "qwen-vl-max",
		Now:                   func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := context.Background()

	// 1. SetVisionModelSetting accepts deployment vision model, rejects non-vision deployment chat model.
	if _, err := reg.SetVisionModelSetting(ctx, "tenant-a", Actor{ID: "admin"}, VisionModeModel, "qwen-vl-max"); err != nil {
		t.Fatalf("SetVisionModelSetting must accept deployment vision model: %v", err)
	}
	if _, err := reg.SetVisionModelSetting(ctx, "tenant-a", Actor{ID: "admin"}, VisionModeModel, "deepseek-chat"); err == nil {
		t.Fatal("SetVisionModelSetting must reject non-vision deployment chat model")
	}

	// 2. ValidateOCRFallbacks accepts deployment vision model, rejects non-vision deployment chat model.
	got, err := reg.ValidateOCRFallbacks(ctx, "tenant-a", []string{"qwen-vl-max"})
	if err != nil || len(got) != 1 || got[0] != "qwen-vl-max" {
		t.Fatalf("ValidateOCRFallbacks must accept deployment vision model: got=%v err=%v", got, err)
	}
	if _, err := reg.ValidateOCRFallbacks(ctx, "tenant-a", []string{"deepseek-chat"}); err == nil {
		t.Fatal("ValidateOCRFallbacks must reject non-vision deployment chat model")
	}

	// 3. preflightChatCandidateBatch accepts deployment SupportsVision=true even when DeploymentVisionModel differs.
	reg2, err := New(db, Options{
		Models: []Model{
			{Name: "deepseek-chat", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}},
			{Name: "gpt-4o-vision", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}, SupportsVision: true},
		},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deepseek-chat"},
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new registry2: %v", err)
	}
	if ok, reason := reg2.preflightChatCandidateBatch(ctx, "gpt-4o-vision", true, nil, nil); !ok {
		t.Fatalf("preflightChatCandidateBatch must accept deployment SupportsVision=true, got reason=%q", reason)
	}
	if ok, reason := reg2.preflightChatCandidateBatch(ctx, "deepseek-chat", true, nil, nil); ok || reason != "vision_unsupported" {
		t.Fatalf("preflightChatCandidateBatch must reject non-vision deployment model, got ok=%v reason=%q", ok, reason)
	}
}

func TestResolveForKnowledgeBaseSkipsRPMQuotaForOfflineRerankModels(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-none", TenantID: "tenant-a", OwnerID: "u1", Name: "KB None",
		RerankModel: "none", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb-none: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-lex", TenantID: "tenant-a", OwnerID: "u1", Name: "KB Lex",
		RerankModel: "lexical-overlap", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb-lex: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{
		ID: "kb-remote", TenantID: "tenant-a", OwnerID: "u1", Name: "KB Remote",
		RerankModel: "bge-reranker", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed kb-remote: %v", err)
	}

	reg, err := New(db, Options{
		Models: []Model{
			{Name: "none", Provider: "none", Capabilities: []model.Capability{model.CapabilityRerank}},
			{Name: "lexical-overlap", Provider: "lexical", Capabilities: []model.Capability{model.CapabilityRerank}},
			{Name: "bge-reranker", Provider: "remote", Capabilities: []model.Capability{model.CapabilityRerank}},
		},
		Defaults:          map[model.Capability]string{model.CapabilityRerank: "none"},
		RequestsPerMinute: 1,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := context.Background()

	// Offline rerank models ("none" and "lexical-overlap") must NOT consume RPM quota.
	for i := 0; i < 5; i++ {
		if _, err := reg.ResolveForKnowledgeBase(ctx, "tenant-a", "kb-none", model.CapabilityRerank); err != nil {
			t.Fatalf("kb-none iter %d must not hit RPM quota: %v", i, err)
		}
		if _, err := reg.ResolveForKnowledgeBase(ctx, "tenant-a", "kb-lex", model.CapabilityRerank); err != nil {
			t.Fatalf("kb-lex iter %d must not hit RPM quota: %v", i, err)
		}
	}

	// Remote rerank model still consumes RPM quota (limit=1 -> 1st succeeds, 2nd hits ErrQuotaExceeded).
	if _, err := reg.ResolveForKnowledgeBase(ctx, "tenant-a", "kb-remote", model.CapabilityRerank); err != nil {
		t.Fatalf("first remote rerank resolution failed: %v", err)
	}
	if _, err := reg.ResolveForKnowledgeBase(ctx, "tenant-a", "kb-remote", model.CapabilityRerank); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("second remote rerank resolution must hit ErrQuotaExceeded, got %v", err)
	}
}

type excludingNonAtomicBudgetStore struct {
	mu      sync.Mutex
	entries map[string]map[string]int64
}

func newExcludingNonAtomicBudgetStore() *excludingNonAtomicBudgetStore {
	return &excludingNonAtomicBudgetStore{entries: make(map[string]map[string]int64)}
}

func (s *excludingNonAtomicBudgetStore) scopeKey(tenantID, kbID string) string {
	return tenantID + "|" + kbID
}

func (s *excludingNonAtomicBudgetStore) PendingUsage(_ context.Context, tenantID, kbID string, _ time.Time) (int64, float64, error) {
	return s.PendingUsageExcluding(context.Background(), tenantID, kbID, "", time.Time{})
}

func (s *excludingNonAtomicBudgetStore) PendingUsageExcluding(_ context.Context, tenantID, kbID, excludeRequestID string, _ time.Time) (int64, float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for reqID, tok := range s.entries[s.scopeKey(tenantID, kbID)] {
		if excludeRequestID != "" && reqID == excludeRequestID {
			continue
		}
		total += tok
	}
	return total, 0, nil
}

func (s *excludingNonAtomicBudgetStore) Reserve(_ context.Context, tenantID, kbID, requestID, _ string, tokens int64, _ float64, _ time.Duration, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.scopeKey(tenantID, kbID)
	if s.entries[k] == nil {
		s.entries[k] = make(map[string]int64)
	}
	s.entries[k][requestID] = tokens
	return nil
}

func (s *excludingNonAtomicBudgetStore) Release(_ context.Context, tenantID, kbID, requestID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries[s.scopeKey(tenantID, kbID)], requestID)
	return nil
}

func (s *excludingNonAtomicBudgetStore) Clear(_ context.Context, tenantID, kbID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, s.scopeKey(tenantID, kbID))
	return nil
}

func (s *excludingNonAtomicBudgetStore) ConsumeRPM(_ context.Context, _, _ string, _ int, _ time.Time) (bool, error) {
	return true, nil
}

func TestMultiTurnKeepReservationDoesNotSelfBlockInLocalAndFallbackModes(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	seedPolicy := func(t *testing.T, db *gorm.DB, reg *Registry, dailyLimit int64) {
		t.Helper()
		ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
		enabled := true
		if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
			KnowledgeBaseID: "kb-a1",
			DailyTokenLimit: dailyLimit,
			Enabled:         &enabled,
		}); err != nil {
			t.Fatalf("UpsertBudgetPolicy: %v", err)
		}
		_ = db
	}

	// 1. Local mode (store == nil): reservation amount is cap/4 = 100 for cap=400.
	//    Round 0 reserves 100 and records 320 tokens with KeepReservation=true (320+100=420 >= 400!).
	//    Round 1 re-check with same requestID excludes its own 100 reservation -> 320 < 400 (ADMITTED, no self-block!),
	//    while a DIFFERENT requestID sees DB=320 + req-mt-1(100) = 420 >= 400 (BLOCKED!),
	//    and once DB crosses 400 (+100 tokens -> DB=420), same requestID IS blocked!
	t.Run("local mode excludes own requestID and still enforces real cap", func(t *testing.T) {
		db := openB41TestDB(t)
		reg, err := New(db, Options{
			Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			Now:      func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("new registry: %v", err)
		}
		seedPolicy(t, db, reg, 400)
		ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-mt-1", "u1"); err != nil {
			t.Fatalf("round 0 CheckBudget failed: %v", err)
		}
		if err := reg.RecordUsage(ctx, UsageRecordInput{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
			PromptTokens: 200, CompletionTokens: 120, RequestID: "req-mt-1", ActorID: "u1", KeepReservation: true,
		}); err != nil {
			t.Fatalf("round 0 RecordUsage: %v", err)
		}

		// Round 1 same requestID must NOT self-block despite 320 DB + 100 own reservation = 420 >= 400!
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-mt-1", "u1"); err != nil {
			t.Fatalf("round 1 CheckBudget self-blocked on own KeepReservation: %v", err)
		}
		// Another concurrent request MUST still see req-mt-1's 100 reservation and be blocked (320+100 >= 400).
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-other", "u2"); !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("concurrent different requestID should be blocked by req-mt-1 reservation, got %v", err)
		}
		// Read-only check must NOT exclude req-mt-1 (sees 320+100 >= 400).
		if _, err := reg.CheckBudgetReadOnly(ctx, "tenant-a", "kb-a1", "chat", "req-mt-1", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("CheckBudgetReadOnly should include active reservations, got %v", err)
		}
		// Once actual DB usage crosses 400 (320+100=420), Round 2 MUST block even for req-mt-1!
		if err := reg.RecordUsage(ctx, UsageRecordInput{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
			PromptTokens: 60, CompletionTokens: 40, RequestID: "req-mt-1", ActorID: "u1", KeepReservation: true,
		}); err != nil {
			t.Fatalf("round 1 RecordUsage: %v", err)
		}
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-mt-1", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("round 2 CheckBudget must block once DB usage (420) exceeds cap (400), got %v", err)
		}
		reg.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", "req-mt-1")
	})

	// 2. Redis-outage fallback (evaluateAndReserveLocalSnapshot) excludes own requestID.
	t.Run("redis outage local fallback excludes own requestID", func(t *testing.T) {
		db := openB41TestDB(t)
		failingStore := &failingAtomicBudgetStore{}
		failingStore.fail.Store(true)
		reg, err := New(db, Options{
			Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			Now:         func() time.Time { return now },
			BudgetStore: failingStore,
		})
		if err != nil {
			t.Fatalf("new registry: %v", err)
		}
		seedPolicy(t, db, reg, 400)
		ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-fb-1", "u1"); err != nil {
			t.Fatalf("round 0 fallback CheckBudget failed: %v", err)
		}
		if err := reg.RecordUsage(ctx, UsageRecordInput{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
			PromptTokens: 200, CompletionTokens: 120, RequestID: "req-fb-1", ActorID: "u1", KeepReservation: true,
		}); err != nil {
			t.Fatalf("round 0 fallback RecordUsage: %v", err)
		}
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-fb-1", "u1"); err != nil {
			t.Fatalf("round 1 fallback CheckBudget self-blocked: %v", err)
		}
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-fb-other", "u2"); !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("different requestID should be blocked on fallback local snapshot, got %v", err)
		}
	})

	// 3. Non-atomic store implementing excludingPendingUsageStore excludes own requestID.
	t.Run("non-atomic excludingPendingUsageStore excludes own requestID", func(t *testing.T) {
		db := openB41TestDB(t)
		store := newExcludingNonAtomicBudgetStore()
		reg, err := New(db, Options{
			Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			Now:         func() time.Time { return now },
			BudgetStore: store,
		})
		if err != nil {
			t.Fatalf("new registry: %v", err)
		}
		seedPolicy(t, db, reg, 400)
		ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-na-1", "u1"); err != nil {
			t.Fatalf("round 0 non-atomic CheckBudget failed: %v", err)
		}
		if err := reg.RecordUsage(ctx, UsageRecordInput{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
			PromptTokens: 200, CompletionTokens: 120, RequestID: "req-na-1", ActorID: "u1", KeepReservation: true,
		}); err != nil {
			t.Fatalf("round 0 non-atomic RecordUsage: %v", err)
		}
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-na-1", "u1"); err != nil {
			t.Fatalf("round 1 non-atomic CheckBudget self-blocked: %v", err)
		}
		if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-na-other", "u2"); !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("different requestID should be blocked on non-atomic store, got %v", err)
		}
	})
}

func TestStaleBudgetPolicyFlagsCacheAndEmptyModelStillReleaseReservation(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	newReplica := func() *Registry {
		r, err := New(db, Options{
			Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			Now:         func() time.Time { return now },
			BudgetStore: shared,
		})
		if err != nil {
			t.Fatalf("new replica: %v", err)
		}
		return r
	}
	replicaA := newReplica()
	replicaB := newReplica()
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")

	// 1. Replica B records usage while NO hard cap exists -> warms local
	//    budgetPolicyFlagsCache with hasHardCap=false (TTL 30s).
	if err := replicaB.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "deploy-chat", PromptTokens: 10, CompletionTokens: 5, RequestID: "req-warm",
	}); err != nil {
		t.Fatalf("warm Replica B cache: %v", err)
	}

	// 2. Replica A creates a KB hard cap (invalidates only Replica A's cache,
	//    NOT Replica B's!) and reserves req-cross-replica in Redis.
	enabled := true
	if _, err := replicaA.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1", DailyTokenLimit: 400, Enabled: &enabled,
	}); err != nil {
		t.Fatalf("Replica A upsert hard cap: %v", err)
	}
	if _, err := replicaA.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-cross-replica", "u1"); err != nil {
		t.Fatalf("Replica A CheckBudget: %v", err)
	}
	if pend, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pend != 100 {
		t.Fatalf("expected 100 pending before RecordUsage, got %d", pend)
	}

	// 3. Replica B (whose local cache STILL holds hasHardCap=false!) calls RecordUsage
	//    with req-cross-replica -> MUST release the reservation in Redis!
	if err := replicaB.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "deploy-chat", PromptTokens: 20, CompletionTokens: 10, RequestID: "req-cross-replica",
	}); err != nil {
		t.Fatalf("Replica B RecordUsage: %v", err)
	}
	if pend, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pend != 0 {
		t.Fatalf("stale budgetPolicyFlagsCache leaked reservation on Replica B: pending=%d, want 0", pend)
	}

	// 4. RecordUsage with empty Model == "" MUST still release requestID instead of returning early.
	if _, err := replicaA.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-empty-model", "u1"); err != nil {
		t.Fatalf("CheckBudget req-empty-model: %v", err)
	}
	if err := replicaA.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat",
		Model: "", PromptTokens: 10, RequestID: "req-empty-model",
	}); err != nil {
		t.Fatalf("RecordUsage empty model: %v", err)
	}
	if pend, _, _ := shared.PendingUsage(ctx, "tenant-a", "kb-a1", now); pend != 0 {
		t.Fatalf("empty model RecordUsage leaked reservation: pending=%d, want 0", pend)
	}
}

func TestBudgetRolloverWithBothDailyAndMonthlyCapsIgnoresYesterdayForDailyCap(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	reg, err := New(db, Options{
		Models:      []Model{{Name: "chat-a", Provider: "remote", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "chat-a"},
		Now:         func() time.Time { return now },
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true

	// Policy has BOTH daily (1000) and monthly (100000) hard caps!
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		KnowledgeBaseID:   "kb-a1",
		DailyTokenLimit:   1000,
		MonthlyTokenLimit: 100000,
		Enabled:           &enabled,
	}); err != nil {
		t.Fatalf("upsert dual-window policy: %v", err)
	}

	// Simulate an uncommitted watermark from 23:59:55 UTC yesterday (1000 tokens, eventID 500 > DBMaxEventID=0).
	if err := shared.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1",
		EventID: 500, Tokens: 1000, CommitTTL: 30 * time.Second,
		CreatedAt: now, Now: now,
	}); err != nil {
		t.Fatalf("CommitUsage pre-midnight: %v", err)
	}

	// At 00:00:05 UTC next day (within 30s TTL!), daily cap rolled over (remaining 1000),
	// monthly remaining is 100000. Yesterday's 23:59:55 UTC watermark MUST NOT consume
	// today's daily budget!
	now = time.Date(2026, 6, 16, 0, 0, 5, 0, time.UTC)
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-new-day", "u1"); err != nil {
		t.Fatalf("daily+monthly policy falsely blocked at 00:00:05 UTC due to yesterday's watermark: %v", err)
	}
	reg.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", "req-new-day")

	// Conversely, when the MONTHLY cap IS the tight constraint (9500 used earlier this month
	// out of 10000 monthly limit -> 500 monthly remaining < 1000 daily remaining), yesterday's
	// uncommitted 600-token watermark from the same month MUST still block!
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin"}, BudgetPolicyInput{
		KnowledgeBaseID:   "kb-a2",
		DailyTokenLimit:   1000,
		MonthlyTokenLimit: 10000,
		Enabled:           &enabled,
	}); err != nil {
		t.Fatalf("upsert tight-monthly policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a2", Operation: "chat", Model: "chat-a",
		PromptTokens: 9500, CompletionTokens: 0, TotalTokens: 9500,
		CreatedAt: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatalf("seed monthly usage: %v", err)
	}
	yesterday := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	if err := shared.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a2",
		EventID: 99999, Tokens: 600, CommitTTL: 30 * time.Second,
		CreatedAt: yesterday, Now: yesterday,
	}); err != nil {
		t.Fatalf("CommitUsage tight-monthly pre-midnight: %v", err)
	}
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a2", "chat", "req-monthly-block", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected monthly cap breach (9500 + 600 >= 10000) to block, got %v", err)
	}
}

func TestRedisBudgetStoreLuaScriptsAvoidHGETALLAndColocateClusterKeys(t *testing.T) {
	// Verify NONE of the hot-path Lua scripts use O(N) HGETALL scans.
	scripts := map[string]string{
		"pending":    redisPendingBudgetLua,
		"reserve":    redisReserveBudgetLua,
		"release":    redisReleaseBudgetLua,
		"tryReserve": redisTryReserveBudgetLua,
		"commit":     redisCommitBudgetLua,
	}
	for name, src := range scripts {
		if strings.Contains(strings.ToUpper(src), "HGETALL") {
			t.Fatalf("Lua script %q still contains O(N) HGETALL scan", name)
		}
	}

	// Verify all 5 companion keys share an identical Redis Cluster {hash_tag}.
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	defer client.Close()
	store := NewRedisBudgetStore(client, "rag:budget")
	keys := store.reservationKeys("tenant-x", "kb-y")
	if len(keys) != 5 {
		t.Fatalf("expected 5 companion keys, got %d", len(keys))
	}
	const wantTag = "{tenant-x:kb-y}"
	for _, k := range keys {
		if !strings.Contains(k, wantTag) {
			t.Fatalf("companion key %q missing cluster hash tag %q", k, wantTag)
		}
	}

	// High-cardinality live Redis Lua test when TEST_REDIS_ADDR is provided.
	addr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	if addr == "" {
		return
	}
	liveClient := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = liveClient.Close() })
	ctx := context.Background()
	liveStore := NewRedisBudgetStore(liveClient, "test:highcard:"+t.Name())
	_ = liveStore.Clear(ctx, "t-hc", "kb-hc")
	t.Cleanup(func() { _ = liveStore.Clear(ctx, "t-hc", "kb-hc") })

	baseNow := time.Date(2026, 6, 16, 0, 0, 5, 0, time.UTC)
	dayStartMS := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC).UnixMilli()
	monthStartMS := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	// Insert 300 active reservations and 300 committed watermarks, verifying O(1) aggregate accuracy.
	for i := 1; i <= 300; i++ {
		res, err := liveStore.TryReserve(ctx, AtomicReserveRequest{
			TenantID: "t-hc", KnowledgeBaseID: "kb-hc",
			RequestID: fmt.Sprintf("req-%d", i), Operation: "chat",
			ReserveTokens: 10, ReserveCostUSD: 0.001,
			DailyMaxPendingTokens: 100000, DailyMaxPendingCostUSD: 100, DailyWindowStartMS: dayStartMS,
			MonthlyMaxPendingTokens: 1000000, MonthlyMaxPendingCostUSD: 1000, MonthlyWindowStartMS: monthStartMS,
			DBMaxEventID: int64(i - 1), TTL: 2 * time.Minute, Now: baseNow,
		})
		if err != nil || !res.Admitted {
			t.Fatalf("high-cardinality TryReserve %d = (%+v, %v)", i, res, err)
		}
		if err := liveStore.CommitUsage(ctx, AtomicCommitRequest{
			TenantID: "t-hc", KnowledgeBaseID: "kb-hc",
			RequestID: "", EventID: int64(i), Tokens: 5, CostUSD: 0.0005,
			KeepReservation: true, CommitTTL: 30 * time.Second,
			CreatedAt: baseNow, Now: baseNow,
		}); err != nil {
			t.Fatalf("high-cardinality CommitUsage %d: %v", i, err)
		}
	}
	pendTok, pendCost, err := liveStore.PendingUsage(ctx, "t-hc", "kb-hc", baseNow)
	if err != nil || pendTok != 3000 || pendCost < 0.299 || pendCost > 0.301 {
		t.Fatalf("PendingUsage(300 active) = (%d, %v, %v), want (3000, 0.3, nil)", pendTok, pendCost, err)
	}
	// Dual-window UTC midnight rollover check directly on live Redis Lua:
	// pre-midnight event 301 (5000 tokens) must NOT block daily cap (remaining 4000),
	// because 3000 active < 4000 daily and 3000+5000 < 1000000 monthly.
	yesterday := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	if err := liveStore.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t-hc", KnowledgeBaseID: "kb-hc",
		EventID: 301, Tokens: 5000, CostUSD: 0.5,
		KeepReservation: true, CommitTTL: 30 * time.Second,
		CreatedAt: yesterday, Now: baseNow,
	}); err != nil {
		t.Fatalf("pre-midnight CommitUsage: %v", err)
	}
	resRoll, err := liveStore.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t-hc", KnowledgeBaseID: "kb-hc",
		RequestID: "req-after-midnight", Operation: "chat",
		ReserveTokens: 10, ReserveCostUSD: 0.001,
		DailyMaxPendingTokens: 4000, DailyMaxPendingCostUSD: 100, DailyWindowStartMS: dayStartMS,
		MonthlyMaxPendingTokens: 1000000, MonthlyMaxPendingCostUSD: 1000, MonthlyWindowStartMS: monthStartMS,
		DBMaxEventID: 300, TTL: 2 * time.Minute, Now: baseNow,
	})
	if err != nil || !resRoll.Admitted {
		t.Fatalf("live Redis dual-window rollover failed: (%+v, %v)", resRoll, err)
	}
	// Advance clock past TTL -> all 301 reservations expire and PendingUsage returns 0.
	afterTTL := baseNow.Add(3 * time.Minute)
	pendTok, pendCost, err = liveStore.PendingUsage(ctx, "t-hc", "kb-hc", afterTTL)
	if err != nil || pendTok != 0 || pendCost != 0 {
		t.Fatalf("PendingUsage after TTL = (%d, %v, %v), want (0, 0, nil)", pendTok, pendCost, err)
	}

	// Namespace collision regression on live Redis Lua: requestId="committed:1" alongside eventID=1.
	_ = liveStore.Clear(ctx, "t-ns", "kb-ns")
	t.Cleanup(func() { _ = liveStore.Clear(ctx, "t-ns", "kb-ns") })
	if err := liveStore.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t-ns", KnowledgeBaseID: "kb-ns",
		EventID: 1, Tokens: 400, CostUSD: 0.4,
		CommitTTL: 30 * time.Second, CreatedAt: baseNow, Now: baseNow,
	}); err != nil {
		t.Fatalf("live CommitUsage(eventID=1): %v", err)
	}
	resNS, err := liveStore.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t-ns", KnowledgeBaseID: "kb-ns",
		RequestID: "committed:1", Operation: "chat",
		ReserveTokens: 100, ReserveCostUSD: 0.1,
		MaxPendingTokens: 1000, MaxPendingCostUSD: -1,
		DBMaxEventID: 0, TTL: 2 * time.Minute, Now: baseNow,
	})
	if err != nil || !resNS.Admitted || resNS.PendingTokens != 500 {
		t.Fatalf("live TryReserve(requestId=committed:1) = (%+v, %v), want admitted pending=500", resNS, err)
	}
	if err := liveStore.Release(ctx, "t-ns", "kb-ns", "committed:1"); err != nil {
		t.Fatalf("live Release(committed:1): %v", err)
	}
	// Active pending must be 0 (no aggKey leak) and committed:1 watermark must remain untouched.
	if pendTok, pendCost, err := liveStore.PendingUsage(ctx, "t-ns", "kb-ns", baseNow); err != nil || pendTok != 0 || pendCost != 0 {
		t.Fatalf("live PendingUsage after release(committed:1) = (%d, %v, %v), want (0, 0, nil)", pendTok, pendCost, err)
	}
	rawWM, err := liveClient.HGet(ctx, liveStore.reservationKey("t-ns", "kb-ns"), "committed:1").Result()
	if err != nil || !strings.HasPrefix(rawWM, "c:400:") {
		t.Fatalf("committed:1 watermark corrupted: raw=%q err=%v", rawWM, err)
	}
	// Direct invocation of release/commit Lua with raw "committed:1" must NOT delete the committed watermark.
	if err := redisReleaseBudgetScript.Run(ctx, liveClient, liveStore.reservationKeys("t-ns", "kb-ns")[:3], "committed:1").Err(); err != nil {
		t.Fatalf("direct release Lua: %v", err)
	}
	if rawAfter, err := liveClient.HGet(ctx, liveStore.reservationKey("t-ns", "kb-ns"), "committed:1").Result(); err != nil || rawAfter != rawWM {
		t.Fatalf("direct release Lua deleted committed:1 watermark: after=%q err=%v", rawAfter, err)
	}
	if err := redisCommitBudgetScript.Run(ctx, liveClient, liveStore.reservationKeys("t-ns", "kb-ns"), "committed:1", 0, "", "", "0", "0", 0, baseNow.UTC().UnixMilli()).Err(); err != nil {
		t.Fatalf("direct commit Lua: %v", err)
	}
	if rawAfter, err := liveClient.HGet(ctx, liveStore.reservationKey("t-ns", "kb-ns"), "committed:1").Result(); err != nil || rawAfter != rawWM {
		t.Fatalf("direct commit Lua deleted committed:1 watermark: after=%q err=%v", rawAfter, err)
	}
	// Dual-window midnight monthly-only breach on live Redis Lua returns per-window pending and DeniedWindow="monthly".
	_ = liveStore.Clear(ctx, "t-dw", "kb-dw")
	t.Cleanup(func() { _ = liveStore.Clear(ctx, "t-dw", "kb-dw") })
	if err := liveStore.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t-dw", KnowledgeBaseID: "kb-dw",
		EventID: 10, Tokens: 600, CommitTTL: 30 * time.Second,
		CreatedAt: yesterday, Now: baseNow,
	}); err != nil {
		t.Fatalf("live CommitUsage pre-midnight: %v", err)
	}
	dwDenied, err := liveStore.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t-dw", KnowledgeBaseID: "kb-dw", RequestID: "req-dw",
		ReserveTokens:         50,
		DailyMaxPendingTokens: 500, DailyMaxPendingCostUSD: -1, DailyWindowStartMS: dayStartMS,
		MonthlyMaxPendingTokens: 500, MonthlyMaxPendingCostUSD: -1, MonthlyWindowStartMS: monthStartMS,
		DBMaxEventID: 0, TTL: 2 * time.Minute, Now: baseNow,
	})
	if err != nil || dwDenied.Admitted || !dwDenied.HasWindowPending || dwDenied.DeniedWindow != "monthly" || dwDenied.DailyPendingTokens != 0 || dwDenied.MonthlyPendingTokens != 600 {
		t.Fatalf("live dual-window monthly breach = (%+v, %v), want denied monthly (daily=0, monthly=600)", dwDenied, err)
	}
	// Zero-value single-window daily-only TryReserve on live Redis Lua is admitted.
	dwZero, err := liveStore.TryReserve(ctx, AtomicReserveRequest{
		TenantID: "t-dw", KnowledgeBaseID: "kb-dw", RequestID: "req-dw-daily",
		ReserveTokens:         50,
		DailyMaxPendingTokens: 500, DailyMaxPendingCostUSD: -1, DailyWindowStartMS: dayStartMS,
		DBMaxEventID: 0, TTL: 2 * time.Minute, Now: baseNow,
	})
	if err != nil || !dwZero.Admitted {
		t.Fatalf("live zero-value single-window TryReserve = (%+v, %v), want admitted", dwZero, err)
	}
}
