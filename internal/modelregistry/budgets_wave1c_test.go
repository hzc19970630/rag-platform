package modelregistry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/redis/go-redis/v9"
)

func TestMultiRoundRecordUsageNeverEvictsAnotherUsersReservation(t *testing.T) {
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
	enabled := true
	// Limit = 400 tokens -> per-request reservation = 400/4 = 100 tokens.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 400,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	// Seed 200 tokens used -> 200 tokens remaining (room for exactly 2 concurrent reservations of 100).
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 100, CompletionTokens: 100, TotalTokens: 200, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// User A and User B both pass CheckBudget concurrently (200 + 100 + 100 = 400 -> full).
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-user-a", "user-a"); err != nil {
		t.Fatalf("CheckBudget user A: %v", err)
	}
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-user-b", "user-b"); err != nil {
		t.Fatalf("CheckBudget user B: %v", err)
	}
	// User C is blocked while A and B are both in-flight (200 + 200 >= 400).
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-user-c", "user-c"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected user C blocked while A and B reserved, got %v", err)
	}

	// User A finishes tool round 1 (100 tokens) -> releases req-user-a ONLY.
	// Total now: 300 DB + 100 (req-user-b still reserved) = 400!
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 50, CompletionTokens: 50, RequestID: "req-user-a", ActorID: "user-a",
	}); err != nil {
		t.Fatalf("RecordUsage round 1: %v", err)
	}

	// User A finishes tool round 2 (50 tokens) -> req-user-a was already released on round 1.
	// MUST NOT fall back to op/index-0 eviction and steal User B's reservation!
	if err := reg.RecordUsage(ctx, UsageRecordInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 25, CompletionTokens: 25, RequestID: "req-user-a", ActorID: "user-a",
	}); err != nil {
		t.Fatalf("RecordUsage round 2: %v", err)
	}

	// Verify User B's reservation is STILL intact (pending = 100, DB = 350 -> 450 >= 400 blocks User C).
	pendingTokens, _ := reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now)
	if pendingTokens != 100 {
		t.Fatalf("User A round-2 RecordUsage corrupted User B reservation: pendingTokens=%d, want 100", pendingTokens)
	}
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-user-c2", "user-c"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected User C still blocked while User B reservation active, got %v", err)
	}

	// Releasing User B explicitly frees the reservation cleanly.
	reg.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", "req-user-b")
	pendingTokens, _ = reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now)
	if pendingTokens != 0 {
		t.Fatalf("expected 0 pending tokens after ReleaseBudgetReservation, got %d", pendingTokens)
	}
	// Now 350 < 400 -> User C is admitted!
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-user-c3", "user-c"); err != nil {
		t.Fatalf("expected User C allowed after User B released, got %v", err)
	}
}

func TestCheckBudgetReadOnlyDoesNotLeakReservations(t *testing.T) {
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
	enabled := true
	// Limit = 400 -> reservation would be 100 if CheckBudget were used.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 400,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 200, CompletionTokens: 150, TotalTokens: 350, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Repeated CheckBudgetReadOnly calls (as async PrepareAnswer does on API replicas)
	// must NEVER accumulate reservations!
	for i := 0; i < 10; i++ {
		if _, err := reg.CheckBudgetReadOnly(ctx, "tenant-a", "kb-a1", "chat", "api-req", "user-a"); err != nil {
			t.Fatalf("CheckBudgetReadOnly call %d unexpectedly failed: %v", i, err)
		}
	}
	if pending, _ := reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now); pending != 0 {
		t.Fatalf("CheckBudgetReadOnly leaked %d pending tokens", pending)
	}

	// Once a real CheckBudget reserves 100 tokens (350 + 100 >= 400), CheckBudgetReadOnly
	// MUST observe that reservation and return ErrQuotaExceeded!
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "worker-req-1", "user-a"); err != nil {
		t.Fatalf("CheckBudget worker-req-1: %v", err)
	}
	if _, err := reg.CheckBudgetReadOnly(ctx, "tenant-a", "kb-a1", "chat", "api-req-after", "user-a"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("CheckBudgetReadOnly must observe active worker reservation, got %v", err)
	}
}

type memSharedBudgetStore struct {
	mu           sync.Mutex
	reservations map[string]map[string]budgetReservation
	rpm          map[string]int
}

func newMemSharedBudgetStore() *memSharedBudgetStore {
	return &memSharedBudgetStore{
		reservations: make(map[string]map[string]budgetReservation),
		rpm:          make(map[string]int),
	}
}

func (m *memSharedBudgetStore) PendingUsage(_ context.Context, tenantID, kbID string, now time.Time) (int64, float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenantID + "|" + kbID
	var tokens int64
	var cost float64
	for reqID, item := range m.reservations[key] {
		if !item.expiresAt.After(now) {
			delete(m.reservations[key], reqID)
			continue
		}
		tokens += item.tokens
		cost += item.costUSD
	}
	return tokens, roundUSD(cost), nil
}

func (m *memSharedBudgetStore) Reserve(_ context.Context, tenantID, kbID, requestID, operation string, tokens int64, costUSD float64, ttl time.Duration, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenantID + "|" + kbID
	if m.reservations[key] == nil {
		m.reservations[key] = make(map[string]budgetReservation)
	}
	m.reservations[key][requestID] = budgetReservation{
		requestID: requestID,
		operation: operation,
		tokens:    tokens,
		costUSD:   costUSD,
		expiresAt: now.Add(ttl),
	}
	return nil
}

func (m *memSharedBudgetStore) Release(_ context.Context, tenantID, kbID, requestID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.reservations[tenantID+"|"+kbID], requestID)
	return nil
}

func (m *memSharedBudgetStore) Clear(_ context.Context, tenantID, kbID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.reservations, tenantID+"|"+kbID)
	return nil
}

func (m *memSharedBudgetStore) ConsumeRPM(_ context.Context, tenantID, capability string, limit int, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := tenantID + "|" + capability + "|" + now.UTC().Format("200601021504")
	if m.rpm[key] >= limit {
		return false, nil
	}
	m.rpm[key]++
	return true, nil
}

func TestSharedBudgetStoreCoordinatesMultiReplicaReservationsAndRPM(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := newMemSharedBudgetStore()

	newReplica := func() *Registry {
		r, err := New(db, Options{
			Models:            []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults:          map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			RequestsPerMinute: 2,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("new replica: %v", err)
		}
		r.SetBudgetStore(shared)
		return r
	}
	replicaA := newReplica()
	replicaB := newReplica()

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	if _, err := replicaA.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 300,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 150, CompletionTokens: 100, TotalTokens: 250, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Replica A acquires reservation (250 + 75 >= 300) -> Replica B MUST see it and block!
	if _, err := replicaA.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "r-a-1", "u1"); err != nil {
		t.Fatalf("replicaA CheckBudget: %v", err)
	}
	if _, err := replicaB.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "r-b-1", "u2"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("replicaB must see replicaA shared reservation, got %v", err)
	}
	// Release on Replica B (or A) unblocks the shared slot.
	replicaB.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", "r-a-1")
	if _, err := replicaB.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "r-b-2", "u2"); err != nil {
		t.Fatalf("replicaB CheckBudget after release: %v", err)
	}

	// Shared RPM quota of 2 across replicas: 1 on A + 1 on B allowed, 3rd on A blocked!
	if _, err := replicaA.ResolveChatChain(ctx, "tenant-a", "kb-a1"); err != nil {
		t.Fatalf("rpm 1 on replicaA: %v", err)
	}
	if _, err := replicaB.ResolveChatChain(ctx, "tenant-a", "kb-a1"); err != nil {
		t.Fatalf("rpm 2 on replicaB: %v", err)
	}
	if _, err := replicaA.ResolveChatChain(ctx, "tenant-a", "kb-a1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("rpm 3 across replicas must be blocked, got %v", err)
	}
}

func TestCheckBudgetEmptyRequestIDSynthesizesBoundedReservationAndClosesBypass(t *testing.T) {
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
	enabled := true
	// Limit = 400 -> per-request reservation = 400/4 = 100 tokens.
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 400,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}

	// Empty/whitespace requestIDs must synthesize unique anon:<rand> reservations
	// under hard caps (closing the concurrent bypass) and return ReservationID.
	seenIDs := make(map[string]bool)
	var reservationIDs []string
	for i, emptyID := range []string{"", "   ", "\t\n", ""} {
		res, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", emptyID, "user-a")
		if err != nil {
			t.Fatalf("CheckBudget(%q) call %d unexpectedly failed: %v", emptyID, i, err)
		}
		if !strings.HasPrefix(res.ReservationID, "anon:") {
			t.Fatalf("expected anon:<rand> ReservationID, got %q", res.ReservationID)
		}
		if seenIDs[res.ReservationID] {
			t.Fatalf("duplicate synthesized ReservationID %q", res.ReservationID)
		}
		seenIDs[res.ReservationID] = true
		reservationIDs = append(reservationIDs, res.ReservationID)
	}
	// 5th concurrent empty-requestID call MUST be blocked (4 * 100 = 400 >= 400)!
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "", "user-a"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected 5th empty-requestID call blocked with ErrQuotaExceeded, got %v", err)
	}
	if pending, _ := reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now); pending != 400 {
		t.Fatalf("expected 400 pending tokens for 4 synthesized reservations, got %d", pending)
	}

	// Releasing one synthesized reservation via ReservationID frees 100 tokens cleanly.
	reg.ReleaseBudgetReservation(ctx, "tenant-a", "kb-a1", reservationIDs[0])
	if pending, _ := reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now); pending != 300 {
		t.Fatalf("expected 300 pending tokens after releasing first anon reservation, got %d", pending)
	}

	// Remaining synthesized reservations carry bounded <=30s TTL so they never leak indefinitely.
	now = now.Add(31 * time.Second)
	if pending, cost := reg.pendingBudgetUsage(ctx, "tenant-a", "kb-a1", now); pending != 0 || cost != 0 {
		t.Fatalf("synthesized anon reservations must expire within 30s, got pending=%d cost=%v", pending, cost)
	}
}

type memCommittedWatermark struct {
	eventID     int64
	tokens      int64
	costUSD     float64
	createdAtMS int64
	expiresAt   time.Time
}

type memAtomicSharedBudgetStore struct {
	*memSharedBudgetStore
	committed   map[string]map[string]memCommittedWatermark
	commitCalls []AtomicCommitRequest
}

func (m *memAtomicSharedBudgetStore) TryReserve(_ context.Context, req AtomicReserveRequest) (AtomicReserveResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(req.RequestID) == "" && (req.ReserveTokens > 0 || req.ReserveCostUSD > 0) {
		return AtomicReserveResult{}, fmt.Errorf("request id is required for non-zero reservation")
	}
	key := req.TenantID + "|" + req.KnowledgeBaseID
	var activeTok int64
	var activeCost float64
	for reqID, item := range m.reservations[key] {
		if !item.expiresAt.After(req.Now) {
			delete(m.reservations[key], reqID)
			continue
		}
		if reqID == req.RequestID {
			continue
		}
		activeTok += item.tokens
		activeCost += item.costUSD
	}
	dualWindow := req.DailyWindowStartMS > 0 || req.MonthlyWindowStartMS > 0
	var (
		dailyCommitTok    int64
		dailyCommitCost   float64
		monthlyCommitTok  int64
		monthlyCommitCost float64
	)
	if m.committed != nil {
		for field, cw := range m.committed[key] {
			if !cw.expiresAt.After(req.Now) {
				delete(m.committed[key], field)
				continue
			}
			if cw.eventID > req.DBMaxEventID {
				if dualWindow {
					if req.DailyWindowStartMS > 0 && (cw.createdAtMS <= 0 || cw.createdAtMS >= req.DailyWindowStartMS) {
						dailyCommitTok += cw.tokens
						dailyCommitCost += cw.costUSD
					}
					if req.MonthlyWindowStartMS > 0 && (cw.createdAtMS <= 0 || cw.createdAtMS >= req.MonthlyWindowStartMS) {
						monthlyCommitTok += cw.tokens
						monthlyCommitCost += cw.costUSD
					}
				} else if req.WindowStartMS <= 0 || cw.createdAtMS <= 0 || cw.createdAtMS >= req.WindowStartMS {
					dailyCommitTok += cw.tokens
					dailyCommitCost += cw.costUSD
				}
			}
		}
	}
	dailyTok := activeTok + dailyCommitTok
	dailyCost := roundUSD(activeCost + dailyCommitCost)
	monthlyTok := activeTok + monthlyCommitTok
	monthlyCost := roundUSD(activeCost + monthlyCommitCost)

	if dualWindow {
		dailyMaxTok := int64(-1)
		dailyMaxCost := float64(-1)
		if req.DailyWindowStartMS > 0 {
			dailyMaxTok = req.DailyMaxPendingTokens
			dailyMaxCost = req.DailyMaxPendingCostUSD
		}
		monthlyMaxTok := int64(-1)
		monthlyMaxCost := float64(-1)
		if req.MonthlyWindowStartMS > 0 {
			monthlyMaxTok = req.MonthlyMaxPendingTokens
			monthlyMaxCost = req.MonthlyMaxPendingCostUSD
		}
		if (dailyMaxTok >= 0 && dailyTok >= dailyMaxTok) ||
			(dailyMaxCost >= 0 && dailyCost >= roundUSD(dailyMaxCost)) {
			return AtomicReserveResult{
				Admitted:             false,
				PendingTokens:        dailyTok,
				PendingCost:          dailyCost,
				HasWindowPending:     true,
				DeniedWindow:         "daily",
				DailyPendingTokens:   dailyTok,
				DailyPendingCost:     dailyCost,
				MonthlyPendingTokens: monthlyTok,
				MonthlyPendingCost:   monthlyCost,
			}, nil
		}
		if (monthlyMaxTok >= 0 && monthlyTok >= monthlyMaxTok) ||
			(monthlyMaxCost >= 0 && monthlyCost >= roundUSD(monthlyMaxCost)) {
			return AtomicReserveResult{
				Admitted:             false,
				PendingTokens:        monthlyTok,
				PendingCost:          monthlyCost,
				HasWindowPending:     true,
				DeniedWindow:         "monthly",
				DailyPendingTokens:   dailyTok,
				DailyPendingCost:     dailyCost,
				MonthlyPendingTokens: monthlyTok,
				MonthlyPendingCost:   monthlyCost,
			}, nil
		}
	} else {
		if (req.MaxPendingTokens >= 0 && dailyTok >= req.MaxPendingTokens) ||
			(req.MaxPendingCostUSD >= 0 && dailyCost >= roundUSD(req.MaxPendingCostUSD)) {
			return AtomicReserveResult{
				Admitted:             false,
				PendingTokens:        dailyTok,
				PendingCost:          dailyCost,
				DailyPendingTokens:   dailyTok,
				DailyPendingCost:     dailyCost,
				MonthlyPendingTokens: dailyTok,
				MonthlyPendingCost:   dailyCost,
			}, nil
		}
	}
	retTok, retCost := dailyTok, dailyCost
	if dualWindow && req.DailyWindowStartMS <= 0 && req.MonthlyWindowStartMS > 0 {
		retTok, retCost = monthlyTok, monthlyCost
	}
	if req.RequestID != "" && (req.ReserveTokens > 0 || req.ReserveCostUSD > 0) {
		if m.reservations[key] == nil {
			m.reservations[key] = make(map[string]budgetReservation)
		}
		m.reservations[key][req.RequestID] = budgetReservation{
			requestID: req.RequestID,
			operation: req.Operation,
			tokens:    req.ReserveTokens,
			costUSD:   roundUSD(req.ReserveCostUSD),
			expiresAt: req.Now.Add(req.TTL),
		}
		outDailyTok := dailyTok + req.ReserveTokens
		outDailyCost := roundUSD(dailyCost + req.ReserveCostUSD)
		outMonthlyTok := monthlyTok + req.ReserveTokens
		outMonthlyCost := roundUSD(monthlyCost + req.ReserveCostUSD)
		if !dualWindow {
			outMonthlyTok = outDailyTok
			outMonthlyCost = outDailyCost
		}
		return AtomicReserveResult{
			Admitted:             true,
			PendingTokens:        retTok + req.ReserveTokens,
			PendingCost:          roundUSD(retCost + req.ReserveCostUSD),
			HasWindowPending:     dualWindow,
			DailyPendingTokens:   outDailyTok,
			DailyPendingCost:     outDailyCost,
			MonthlyPendingTokens: outMonthlyTok,
			MonthlyPendingCost:   outMonthlyCost,
		}, nil
	}
	outMonthlyTok, outMonthlyCost := monthlyTok, monthlyCost
	if !dualWindow {
		outMonthlyTok, outMonthlyCost = dailyTok, dailyCost
	}
	return AtomicReserveResult{
		Admitted:             true,
		PendingTokens:        retTok,
		PendingCost:          retCost,
		HasWindowPending:     dualWindow,
		DailyPendingTokens:   dailyTok,
		DailyPendingCost:     dailyCost,
		MonthlyPendingTokens: outMonthlyTok,
		MonthlyPendingCost:   outMonthlyCost,
	}, nil
}

func (m *memAtomicSharedBudgetStore) CommitUsage(_ context.Context, req AtomicCommitRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commitCalls = append(m.commitCalls, req)
	key := req.TenantID + "|" + req.KnowledgeBaseID
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !req.KeepReservation && req.RequestID != "" {
		delete(m.reservations[key], req.RequestID)
	}
	for reqID, item := range m.reservations[key] {
		if !item.expiresAt.After(now) {
			delete(m.reservations[key], reqID)
		}
	}
	if m.committed != nil {
		for field, cw := range m.committed[key] {
			if !cw.expiresAt.After(now) {
				delete(m.committed[key], field)
			}
		}
	}
	if req.EventID > 0 && (req.Tokens > 0 || req.CostUSD > 0) {
		ttl := req.CommitTTL
		if ttl <= 0 {
			ttl = defaultBudgetCommitWatermarkTTL
		}
		createdAt := req.CreatedAt
		if createdAt.IsZero() {
			createdAt = now
		}
		if m.committed == nil {
			m.committed = make(map[string]map[string]memCommittedWatermark)
		}
		if m.committed[key] == nil {
			m.committed[key] = make(map[string]memCommittedWatermark)
		}
		m.committed[key][fmt.Sprintf("committed:%d", req.EventID)] = memCommittedWatermark{
			eventID:     req.EventID,
			tokens:      req.Tokens,
			costUSD:     roundUSD(req.CostUSD),
			createdAtMS: createdAt.UTC().UnixMilli(),
			expiresAt:   now.Add(ttl),
		}
	}
	return nil
}

func TestAtomicBudgetStoreBlocksOvershootAndRollsBackTenantOnKBDenial(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	newReplica := func() *Registry {
		r, err := New(db, Options{
			Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
			Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
			Now:      func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("new replica: %v", err)
		}
		r.SetBudgetStore(shared)
		return r
	}
	replicaA := newReplica()
	replicaB := newReplica()

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	// Tenant limit 1000 (plenty of room), KB limit 200 (reservation = 50 -> 150 used + 50 reserved = 200).
	if _, err := replicaA.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		DailyTokenLimit: 1000,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}
	if _, err := replicaA.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID: "kb-a1",
		DailyTokenLimit: 200,
		Enabled:         &enabled,
	}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// First request admitted on replicaA (occupies tenant + kb reservation).
	if _, err := replicaA.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-1", "u1"); err != nil {
		t.Fatalf("req-1 CheckBudget: %v", err)
	}
	// Second concurrent request on replicaB must be denied by KB cap AND roll back its tenant reservation!
	if _, err := replicaB.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-2", "u2"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("req-2 expected ErrQuotaExceeded, got %v", err)
	}
	tenantPending, _, _ := shared.PendingUsage(ctx, "tenant-a", "", now)
	if tenantPending != 250 { // only req-1's 1000/4 = 250, NOT req-2's leaked reservation!
		t.Fatalf("KB denial leaked tenant reservation: tenantPending=%d, want 250", tenantPending)
	}
}

func TestAtomicCostBudgetHandlesIEEE754RoundingFailClosed(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}

	reg, err := New(db, Options{
		Models:   []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults: map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	reg.SetBudgetStore(shared)

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	// Classic IEEE-754 boundary: limit = 0.10, used = 0.01, pending = 0.09.
	// In float64, 0.01 + 0.09 == 0.09999999999999999 < 0.10; atomic budget MUST still block!
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID:   "kb-a1",
		DailyCostLimitUSD: 0.10,
		Enabled:           &enabled,
	}); err != nil {
		t.Fatalf("upsert cost policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20, EstimatedCostUSD: 0.01, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if err := shared.Reserve(ctx, "tenant-a", "kb-a1", "req-existing", "chat", 0, 0.09, 2*time.Minute, now); err != nil {
		t.Fatalf("seed reservation: %v", err)
	}
	if _, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-new", "u1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("0.01 + 0.09 against 0.10 cost limit MUST return ErrQuotaExceeded, got %v", err)
	}
}

type labeledMetricEvent struct {
	name   string
	labels map[string]string
}

type labeledMetricsRecorder struct {
	mu     sync.Mutex
	events []labeledMetricEvent
}

func (m *labeledMetricsRecorder) Inc(name string, labels map[string]string) {
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	m.mu.Lock()
	m.events = append(m.events, labeledMetricEvent{name: name, labels: cp})
	m.mu.Unlock()
}

func (m *labeledMetricsRecorder) Observe(string, time.Duration, map[string]string) {}

func TestAtomicBudgetDualWindowMidnightMonthlyBreachAttribution(t *testing.T) {
	db := openB41TestDB(t)
	now := time.Date(2026, 6, 16, 0, 0, 5, 0, time.UTC)
	shared := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}
	metricsSpy := &labeledMetricsRecorder{}

	reg, err := New(db, Options{
		Models:      []Model{{Name: "deploy-chat", Provider: "local", Capabilities: []model.Capability{model.CapabilityChat}}},
		Defaults:    map[model.Capability]string{model.CapabilityChat: "deploy-chat"},
		Now:         func() time.Time { return now },
		Metrics:     metricsSpy,
		BudgetStore: shared,
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	ctx := tenantdb.WithTenant(context.Background(), "tenant-a")
	enabled := true
	// Both daily (500) and monthly (10000) hard caps enabled.
	// At 00:00:05 UTC, daily DB usage = 0, monthly DB usage = 9500.
	// A pre-midnight watermark of 600 tokens from 23:59:55 UTC yesterday breaches
	// ONLY the monthly limit (9500 + 600 >= 10000), NOT the daily limit (0 < 500)!
	if _, err := reg.UpsertBudgetPolicy(ctx, "tenant-a", Actor{ID: "admin-a"}, BudgetPolicyInput{
		KnowledgeBaseID:   "kb-a1",
		DailyTokenLimit:   500,
		MonthlyTokenLimit: 10000,
		Enabled:           &enabled,
	}); err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	if err := db.Create(&models.ModelUsageEvent{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Operation: "chat", Model: "deploy-chat",
		PromptTokens: 9500, CompletionTokens: 0, TotalTokens: 9500,
		CreatedAt: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatalf("seed monthly usage: %v", err)
	}
	yesterday := time.Date(2026, 6, 15, 23, 59, 55, 0, time.UTC)
	if err := shared.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a1",
		EventID: 99999, Tokens: 600, CommitTTL: 30 * time.Second,
		CreatedAt: yesterday, Now: yesterday,
	}); err != nil {
		t.Fatalf("seed pre-midnight watermark: %v", err)
	}

	res, err := reg.CheckBudget(ctx, "tenant-a", "kb-a1", "chat", "req-midnight-monthly", "u1")
	if !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "monthly") || strings.Contains(err.Error(), "daily") {
		t.Fatalf("expected monthly breach attribution, got error %q", err.Error())
	}
	var foundMonthly bool
	for _, a := range res.Alerts {
		if a.Level == BudgetStatusExceeded {
			if a.Window == "daily" {
				t.Fatalf("monthly-only midnight breach must NOT emit daily exceeded alert: %+v", res.Alerts)
			}
			if a.Window == "monthly" && a.Metric == "tokens" && a.Current == 10100 && a.Threshold == 10000 {
				foundMonthly = true
			}
		}
	}
	if !foundMonthly {
		t.Fatalf("expected monthly tokens exceeded alert (10100 >= 10000), got %+v", res.Alerts)
	}

	var metricMatched bool
	metricsSpy.mu.Lock()
	for _, ev := range metricsSpy.events {
		if ev.name == "model_budget_blocked_total" {
			if ev.labels["window"] != "monthly" {
				t.Fatalf("blocked metric window = %q, want monthly (labels=%v)", ev.labels["window"], ev.labels)
			}
			metricMatched = true
		}
	}
	metricsSpy.mu.Unlock()
	if !metricMatched {
		t.Fatalf("expected model_budget_blocked_total metric with window=monthly")
	}

	var audit models.AuditLog
	if err := db.Where("tenant_id = ? AND action = ?", "tenant-a", AuditActionModelBudgetBlocked).Order("id DESC").Take(&audit).Error; err != nil {
		t.Fatalf("load blocked audit: %v", err)
	}
	if !strings.Contains(audit.Reason, "window=monthly") {
		t.Fatalf("blocked audit reason = %q, want window=monthly", audit.Reason)
	}
}

type captureEvalHook struct {
	mu   sync.Mutex
	cmds [][]any
}

func (h *captureEvalHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *captureEvalHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *captureEvalHook) ProcessHook(_ redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		args := append([]any(nil), cmd.Args()...)
		h.mu.Lock()
		h.cmds = append(h.cmds, args)
		h.mu.Unlock()
		switch c := cmd.(type) {
		case *redis.Cmd:
			// Return an 8-element admitted reply for TryReserve or int 1 for other scripts.
			if len(args) >= 2 && strings.EqualFold(fmt.Sprint(args[0]), "evalsha") && len(args) > 15 {
				c.SetVal([]any{int64(1), int64(50), int64(0), int64(50), int64(0), int64(50), int64(0), int64(0)})
			} else {
				c.SetVal(int64(1))
			}
		}
		return nil
	}
}

func TestAtomicBudgetTryReserveZeroValueSingleWindowAndNamespaceIsolation(t *testing.T) {
	now := time.Date(2026, 6, 16, 10, 0, 0, 0, time.UTC)
	dayStartMS := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC).UnixMilli()
	monthStartMS := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	ctx := context.Background()

	// 1. In-memory store: daily-only caller with zero-value Monthly* fields MUST be admitted.
	mem := &memAtomicSharedBudgetStore{memSharedBudgetStore: newMemSharedBudgetStore()}
	dailyRes, err := mem.TryReserve(ctx, AtomicReserveRequest{
		TenantID:               "t1",
		KnowledgeBaseID:        "kb1",
		RequestID:              "req-daily-only",
		ReserveTokens:          50,
		DailyMaxPendingTokens:  500,
		DailyMaxPendingCostUSD: -1,
		DailyWindowStartMS:     dayStartMS,
		TTL:                    2 * time.Minute,
		Now:                    now,
	})
	if err != nil || !dailyRes.Admitted || dailyRes.PendingTokens != 50 {
		t.Fatalf("daily-only TryReserve with zero-value monthly fields denied: (%+v, %v)", dailyRes, err)
	}

	// Monthly-only caller with zero-value Daily* fields MUST be admitted.
	monthlyRes, err := mem.TryReserve(ctx, AtomicReserveRequest{
		TenantID:                 "t1",
		KnowledgeBaseID:          "kb2",
		RequestID:                "req-monthly-only",
		ReserveTokens:            50,
		MonthlyMaxPendingTokens:  500,
		MonthlyMaxPendingCostUSD: -1,
		MonthlyWindowStartMS:     monthStartMS,
		TTL:                      2 * time.Minute,
		Now:                      now,
	})
	if err != nil || !monthlyRes.Admitted || monthlyRes.PendingTokens != 50 {
		t.Fatalf("monthly-only TryReserve with zero-value daily fields denied: (%+v, %v)", monthlyRes, err)
	}

	// 2. RequestID == "committed:1" alongside committed EventID == 1 in mem store:
	//    zero watermark corruption and zero pending balance leak.
	if err := mem.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb-ns",
		EventID: 1, Tokens: 400, CommitTTL: 30 * time.Second,
		CreatedAt: now, Now: now,
	}); err != nil {
		t.Fatalf("seed committed:1 watermark: %v", err)
	}
	nsRes, err := mem.TryReserve(ctx, AtomicReserveRequest{
		TenantID:          "t1",
		KnowledgeBaseID:   "kb-ns",
		RequestID:         "committed:1",
		ReserveTokens:     100,
		MaxPendingTokens:  1000,
		MaxPendingCostUSD: -1,
		DBMaxEventID:      0,
		TTL:               2 * time.Minute,
		Now:               now,
	})
	if err != nil || !nsRes.Admitted || nsRes.PendingTokens != 500 {
		t.Fatalf("TryReserve(requestId='committed:1') alongside eventID=1 = (%+v, %v), want admitted pending=500", nsRes, err)
	}
	if err := mem.Release(ctx, "t1", "kb-ns", "committed:1"); err != nil {
		t.Fatalf("Release('committed:1'): %v", err)
	}
	if pendTok, _, _ := mem.PendingUsage(ctx, "t1", "kb-ns", now); pendTok != 0 {
		t.Fatalf("expected 0 active pending after releasing 'committed:1', got %d", pendTok)
	}
	// Committed watermark eventID=1 MUST remain intact (stale reader DBMaxEventID=0 sees 400 >= 400 and denies).
	checkWM, err := mem.TryReserve(ctx, AtomicReserveRequest{
		TenantID:          "t1",
		KnowledgeBaseID:   "kb-ns",
		RequestID:         "req-check",
		ReserveTokens:     10,
		MaxPendingTokens:  400,
		MaxPendingCostUSD: -1,
		DBMaxEventID:      0,
		TTL:               2 * time.Minute,
		Now:               now,
	})
	if err != nil || checkWM.Admitted || checkWM.PendingTokens != 400 {
		t.Fatalf("committed:1 watermark was corrupted after releasing requestId='committed:1': (%+v, %v)", checkWM, err)
	}

	// 3. RedisBudgetStore Go-level verification via command capture hook:
	//    - Active reservation fields are namespaced with "req:" across TryReserve, CommitUsage, Reserve, Release.
	//    - Zero-value inactive windows in dual-window TryReserve pass -1 caps to Lua.
	//    - Lua scripts guard HDEL resKey with parse_reservation(raw).
	hook := &captureEvalHook{}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(hook)
	store := NewRedisBudgetStore(client, "test:ns")

	if _, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID:               "t1",
		KnowledgeBaseID:        "kb1",
		RequestID:              "committed:1",
		ReserveTokens:          50,
		DailyMaxPendingTokens:  500,
		DailyMaxPendingCostUSD: -1,
		DailyWindowStartMS:     dayStartMS,
		TTL:                    2 * time.Minute,
		Now:                    now,
	}); err != nil {
		t.Fatalf("RedisBudgetStore.TryReserve(daily-only): %v", err)
	}
	if _, err := store.TryReserve(ctx, AtomicReserveRequest{
		TenantID:                 "t1",
		KnowledgeBaseID:          "kb1",
		RequestID:                "committed:1",
		ReserveTokens:            50,
		MonthlyMaxPendingTokens:  500,
		MonthlyMaxPendingCostUSD: -1,
		MonthlyWindowStartMS:     monthStartMS,
		TTL:                      2 * time.Minute,
		Now:                      now,
	}); err != nil {
		t.Fatalf("RedisBudgetStore.TryReserve(monthly-only): %v", err)
	}
	if err := store.CommitUsage(ctx, AtomicCommitRequest{
		TenantID: "t1", KnowledgeBaseID: "kb1",
		RequestID: "committed:1", EventID: 1, Tokens: 100,
		CommitTTL: 30 * time.Second, CreatedAt: now, Now: now,
	}); err != nil {
		t.Fatalf("RedisBudgetStore.CommitUsage: %v", err)
	}
	if err := store.Reserve(ctx, "t1", "kb1", "committed:1", "chat", 50, 0.01, time.Minute, now); err != nil {
		t.Fatalf("RedisBudgetStore.Reserve: %v", err)
	}
	if err := store.Release(ctx, "t1", "kb1", "committed:1"); err != nil {
		t.Fatalf("RedisBudgetStore.Release: %v", err)
	}

	hook.mu.Lock()
	cmds := append([][]any(nil), hook.cmds...)
	hook.mu.Unlock()
	if len(cmds) != 5 {
		t.Fatalf("expected 5 captured Redis script calls, got %d", len(cmds))
	}
	// evalsha <sha> <numkeys> <keys...> <ARGV[1]...>
	// 5-key scripts (TryReserve, CommitUsage): ARGV[1] is at index 8.
	// 3-key scripts (Reserve, Release): ARGV[1] is at index 6.
	if got := fmt.Sprint(cmds[0][8]); got != "req:committed:1" {
		t.Fatalf("TryReserve(daily-only) ARGV[1] = %q, want req:committed:1", got)
	}
	// Daily-only TryReserve must pass monthlyMaxTok=-1 (ARGV[11]=idx 18) and monthlyMaxCostMicros=-1 (ARGV[12]=idx 19).
	if cmds[0][18] != int64(-1) || cmds[0][19] != int64(-1) {
		t.Fatalf("daily-only TryReserve must force monthly caps to -1, got tok=%v cost=%v", cmds[0][18], cmds[0][19])
	}
	// Monthly-only TryReserve must pass dailyMaxTok=-1 (ARGV[8]=idx 15) and dailyMaxCostMicros=-1 (ARGV[9]=idx 16).
	if got := fmt.Sprint(cmds[1][8]); got != "req:committed:1" {
		t.Fatalf("TryReserve(monthly-only) ARGV[1] = %q, want req:committed:1", got)
	}
	if cmds[1][15] != int64(-1) || cmds[1][16] != int64(-1) {
		t.Fatalf("monthly-only TryReserve must force daily caps to -1, got tok=%v cost=%v", cmds[1][15], cmds[1][16])
	}
	// CommitUsage: ARGV[1] (reqID) == "req:committed:1" while ARGV[3] (commitField) == "committed:1".
	if gotReq, gotCommit := fmt.Sprint(cmds[2][8]), fmt.Sprint(cmds[2][10]); gotReq != "req:committed:1" || gotCommit != "committed:1" {
		t.Fatalf("CommitUsage fields = (req=%q, commit=%q), want (req:committed:1, committed:1)", gotReq, gotCommit)
	}
	// Reserve & Release (3 keys -> ARGV[1] at index 6).
	if got := fmt.Sprint(cmds[3][6]); got != "req:committed:1" {
		t.Fatalf("Reserve ARGV[1] = %q, want req:committed:1", got)
	}
	if got := fmt.Sprint(cmds[4][6]); got != "req:committed:1" {
		t.Fatalf("Release ARGV[1] = %q, want req:committed:1", got)
	}

	// Verify Lua scripts guard HDEL behind parse_reservation(raw) so direct calls never delete "c:..." entries.
	for name, src := range map[string]string{"release": redisReleaseBudgetLua, "commit": redisCommitBudgetLua} {
		parseIdx := strings.Index(src, "parse_reservation(raw)")
		hdelIdx := strings.Index(src, `redis.call("HDEL", resKey, reqID)`)
		if parseIdx < 0 || hdelIdx < 0 || hdelIdx < parseIdx {
			t.Fatalf("%s Lua script must guard HDEL resKey reqID behind parse_reservation(raw)", name)
		}
	}
}
