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
	if m.committed != nil {
		for field, cw := range m.committed[key] {
			if !cw.expiresAt.After(req.Now) {
				delete(m.committed[key], field)
				continue
			}
			if cw.eventID > req.DBMaxEventID && (req.WindowStartMS <= 0 || cw.createdAtMS <= 0 || cw.createdAtMS >= req.WindowStartMS) {
				activeTok += cw.tokens
				activeCost += cw.costUSD
			}
		}
	}
	activeCost = roundUSD(activeCost)
	if (req.MaxPendingTokens >= 0 && activeTok >= req.MaxPendingTokens) ||
		(req.MaxPendingCostUSD >= 0 && activeCost >= roundUSD(req.MaxPendingCostUSD)) {
		return AtomicReserveResult{Admitted: false, PendingTokens: activeTok, PendingCost: activeCost}, nil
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
		return AtomicReserveResult{
			Admitted:      true,
			PendingTokens: activeTok + req.ReserveTokens,
			PendingCost:   roundUSD(activeCost + req.ReserveCostUSD),
		}, nil
	}
	return AtomicReserveResult{Admitted: true, PendingTokens: activeTok, PendingCost: activeCost}, nil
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
