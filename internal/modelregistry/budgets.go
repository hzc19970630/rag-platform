package modelregistry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	// In-flight hard-cap reservation defaults bound concurrent burst overshoot
	// between CheckBudget and RecordUsage. Package-level vars allow deterministic
	// concurrency and TTL regression tests.
	budgetReservationTokens         int64 = 1000
	budgetReservationCostUSD              = 0.01
	budgetReservationTTL                  = 2 * time.Minute
	budgetAnonReservationMaxTTL           = 30 * time.Second
	maxBudgetReservationKeys              = 4096
	budgetStoreTimeout                    = 500 * time.Millisecond
	budgetStoreBackoff                    = 5 * time.Second
	costBudgetPolicyCacheTTL              = 30 * time.Second
	maxCostBudgetPolicyCacheEntries       = 4096

	// ErrBudgetStoreUnavailable is returned when BudgetStoreFailClosed is true
	// and the shared reservation store fails or is in cooldown under a hard cap.
	ErrBudgetStoreUnavailable = errors.New("service_unavailable: budget reservation store is unavailable")
)

const (
	AuditActionModelBudgetUpdated = "model_budget_updated"
	AuditActionModelBudgetDeleted = "model_budget_deleted"
	AuditActionModelBudgetWarning = "model_budget_warning"
	AuditActionModelBudgetBlocked = "model_budget_blocked"
	AuditResourceModelBudget      = "model_budget"

	BudgetStatusOK       = "ok"
	BudgetStatusWarning  = "warning"
	BudgetStatusExceeded = "exceeded"
)

// BudgetPolicy describes one tenant-wide (KnowledgeBaseID=="") or per-KB
// token and estimated USD cost governance policy. Zero disables a threshold.
type BudgetPolicy struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenantId"`
	KnowledgeBaseID     string    `json:"knowledgeBaseId"`
	KnowledgeBaseName   string    `json:"knowledgeBaseName,omitempty"`
	DailyTokenWarn      int64     `json:"dailyTokenWarn"`
	DailyTokenLimit     int64     `json:"dailyTokenLimit"`
	MonthlyTokenWarn    int64     `json:"monthlyTokenWarn"`
	MonthlyTokenLimit   int64     `json:"monthlyTokenLimit"`
	DailyCostWarnUSD    float64   `json:"dailyCostWarnUsd"`
	DailyCostLimitUSD   float64   `json:"dailyCostLimitUsd"`
	MonthlyCostWarnUSD  float64   `json:"monthlyCostWarnUsd"`
	MonthlyCostLimitUSD float64   `json:"monthlyCostLimitUsd"`
	Enabled             bool      `json:"enabled"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// BudgetPolicyInput is the upsert payload for a tenant or KB budget policy.
type BudgetPolicyInput struct {
	KnowledgeBaseID     string
	DailyTokenWarn      int64
	DailyTokenLimit     int64
	MonthlyTokenWarn    int64
	MonthlyTokenLimit   int64
	DailyCostWarnUSD    float64
	DailyCostLimitUSD   float64
	MonthlyCostWarnUSD  float64
	MonthlyCostLimitUSD float64
	Enabled             *bool
}

// BudgetAlert identifies one crossed threshold (warning or hard limit).
type BudgetAlert struct {
	Scope           string  `json:"scope"`
	KnowledgeBaseID string  `json:"knowledgeBaseId,omitempty"`
	Window          string  `json:"window"`
	Metric          string  `json:"metric"`
	Level           string  `json:"level"`
	Current         float64 `json:"current"`
	Threshold       float64 `json:"threshold"`
}

// BudgetCheckResult reports the pre-flight evaluation of applicable policies.
// ReservationID carries the effective request/reservation identifier held for
// this call (including synthesized anonymous IDs when callers omit requestID).
type BudgetCheckResult struct {
	Status        string
	Warning       bool
	Alerts        []BudgetAlert
	ReservationID string
}

// UsageRecordInput records one executed model call into model_usage_events.
type UsageRecordInput struct {
	TenantID         string
	KnowledgeBaseID  string
	Operation        string
	Model            string
	Provider         string
	PromptTokens     int
	CompletionTokens int
	FallbackUsed     bool
	PrimaryModel     string
	RequestID        string
	ActorID          string
	CreatedAt        time.Time
	// KeepReservation retains the caller's in-flight budget reservation after
	// recording intermediate usage (for example between multi-turn tool rounds).
	KeepReservation bool
}

// UsageTotals aggregates tokens, estimated USD cost, request counts and fallbacks.
type UsageTotals struct {
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd"`
	RequestCount     int64   `json:"requestCount"`
	FallbackCount    int64   `json:"fallbackCount"`
}

// KnowledgeBaseUsageSummary summarizes daily/monthly/window usage for one KB.
type KnowledgeBaseUsageSummary struct {
	KnowledgeBaseID   string  `json:"knowledgeBaseId"`
	KnowledgeBaseName string  `json:"knowledgeBaseName"`
	DailyTokens       int64   `json:"dailyTokens"`
	MonthlyTokens     int64   `json:"monthlyTokens"`
	WindowTokens      int64   `json:"windowTokens"`
	DailyCostUSD      float64 `json:"dailyCostUsd"`
	MonthlyCostUSD    float64 `json:"monthlyCostUsd"`
	WindowCostUSD     float64 `json:"windowCostUsd"`
	RequestCount      int64   `json:"requestCount"`
	FallbackCount     int64   `json:"fallbackCount"`
}

// ModelUsageSummary summarizes daily/monthly/window usage for one (model, operation).
type ModelUsageSummary struct {
	Model          string  `json:"model"`
	Provider       string  `json:"provider"`
	Operation      string  `json:"operation"`
	DailyTokens    int64   `json:"dailyTokens"`
	MonthlyTokens  int64   `json:"monthlyTokens"`
	WindowTokens   int64   `json:"windowTokens"`
	DailyCostUSD   float64 `json:"dailyCostUsd"`
	MonthlyCostUSD float64 `json:"monthlyCostUsd"`
	WindowCostUSD  float64 `json:"windowCostUsd"`
	RequestCount   int64   `json:"requestCount"`
	FallbackCount  int64   `json:"fallbackCount"`
}

// BudgetScopeStatus combines a saved policy with its live daily/monthly usage.
type BudgetScopeStatus struct {
	Policy         BudgetPolicy  `json:"policy"`
	DailyTokens    int64         `json:"dailyTokens"`
	MonthlyTokens  int64         `json:"monthlyTokens"`
	DailyCostUSD   float64       `json:"dailyCostUsd"`
	MonthlyCostUSD float64       `json:"monthlyCostUsd"`
	Status         string        `json:"status"`
	Alerts         []BudgetAlert `json:"alerts"`
}

// ModelUsageSummaryReport is returned by GET /api/v1/ops/model-usage.
type ModelUsageSummaryReport struct {
	WindowDays      int                         `json:"windowDays"`
	Today           UsageTotals                 `json:"today"`
	Month           UsageTotals                 `json:"month"`
	Window          UsageTotals                 `json:"window"`
	ByKnowledgeBase []KnowledgeBaseUsageSummary `json:"byKnowledgeBase"`
	ByModel         []ModelUsageSummary         `json:"byModel"`
	BudgetStatuses  []BudgetScopeStatus         `json:"budgetStatuses"`
}

// ListBudgetPolicies returns every tenant and KB budget policy for tenantID.
func (r *Registry) ListBudgetPolicies(ctx context.Context, tenantID string) ([]BudgetPolicy, error) {
	if r.db == nil || !r.hasTable(r.db, &models.ModelBudgetPolicy{}, "model_budget_policies") {
		return []BudgetPolicy{}, nil
	}
	var rows []models.ModelBudgetPolicy
	var kbNames map[string]string
	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).
			Order("knowledge_base_id ASC, created_at ASC").
			Find(&rows).Error; err != nil {
			return fmt.Errorf("list model budget policies: %w", err)
		}
		var err error
		kbNames, err = r.loadKnowledgeBaseNames(tx, tenantID)
		return err
	})
	if err != nil {
		return nil, err
	}
	result := make([]BudgetPolicy, 0, len(rows))
	for _, row := range rows {
		result = append(result, budgetPolicyView(row, kbNames[row.KnowledgeBaseID]))
	}
	return result, nil
}

// UpsertBudgetPolicy creates or updates one tenant-wide or per-KB budget policy.
func (r *Registry) UpsertBudgetPolicy(ctx context.Context, tenantID string, actor Actor, input BudgetPolicyInput) (BudgetPolicy, error) {
	if r.db == nil {
		return BudgetPolicy{}, apperror.Invalidf("model registry database is not configured")
	}
	if err := validateBudgetPolicyInput(input); err != nil {
		return BudgetPolicy{}, err
	}
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	now := r.now().UTC()
	var saved models.ModelBudgetPolicy
	var kbName string

	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		if kbID != "" {
			var kb models.KnowledgeBase
			if err := tenantdb.MustScoped(tx, tenantID).Select("id", "name").Where("id = ?", kbID).Take(&kb).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return apperror.ErrNotFound
				}
				return fmt.Errorf("load knowledge base for budget policy: %w", err)
			}
			kbName = kb.Name
		}
		var existing models.ModelBudgetPolicy
		err := tenantdb.MustScoped(tx, tenantID).Where("knowledge_base_id = ?", kbID).Take(&existing).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load budget policy: %w", err)
		}
		id := existing.ID
		createdAt := existing.CreatedAt
		if id == "" {
			generated, genErr := newProviderID("mbp")
			if genErr != nil {
				return genErr
			}
			id = generated
			createdAt = now
		}
		saved = models.ModelBudgetPolicy{
			ID:                  id,
			TenantID:            tenantID,
			KnowledgeBaseID:     kbID,
			DailyTokenWarn:      input.DailyTokenWarn,
			DailyTokenLimit:     input.DailyTokenLimit,
			MonthlyTokenWarn:    input.MonthlyTokenWarn,
			MonthlyTokenLimit:   input.MonthlyTokenLimit,
			DailyCostWarnUSD:    roundUSD(input.DailyCostWarnUSD),
			DailyCostLimitUSD:   roundUSD(input.DailyCostLimitUSD),
			MonthlyCostWarnUSD:  roundUSD(input.MonthlyCostWarnUSD),
			MonthlyCostLimitUSD: roundUSD(input.MonthlyCostLimitUSD),
			Enabled:             enabled,
			CreatedAt:           createdAt,
			UpdatedAt:           now,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "tenant_id"}, {Name: "knowledge_base_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"daily_token_warn":       saved.DailyTokenWarn,
				"daily_token_limit":      saved.DailyTokenLimit,
				"monthly_token_warn":     saved.MonthlyTokenWarn,
				"monthly_token_limit":    saved.MonthlyTokenLimit,
				"daily_cost_warn_usd":    saved.DailyCostWarnUSD,
				"daily_cost_limit_usd":   saved.DailyCostLimitUSD,
				"monthly_cost_warn_usd":  saved.MonthlyCostWarnUSD,
				"monthly_cost_limit_usd": saved.MonthlyCostLimitUSD,
				"enabled":                saved.Enabled,
				"updated_at":             saved.UpdatedAt,
			}),
		}).Create(&saved).Error; err != nil {
			return fmt.Errorf("save model budget policy: %w", err)
		}
		scopeLabel := "tenant"
		resourceID := tenantID
		if kbID != "" {
			scopeLabel = "knowledge_base:" + kbID
			resourceID = kbID
		}
		reason := fmt.Sprintf("scope=%s enabled=%t dailyTokens=%d/%d monthlyTokens=%d/%d dailyCost=%.4f/%.4f monthlyCost=%.4f/%.4f",
			scopeLabel, saved.Enabled,
			saved.DailyTokenWarn, saved.DailyTokenLimit,
			saved.MonthlyTokenWarn, saved.MonthlyTokenLimit,
			saved.DailyCostWarnUSD, saved.DailyCostLimitUSD,
			saved.MonthlyCostWarnUSD, saved.MonthlyCostLimitUSD,
		)
		return tx.Create(&models.AuditLog{
			TenantID:     tenantID,
			ActorID:      actor.ID,
			Action:       AuditActionModelBudgetUpdated,
			ResourceType: AuditResourceModelBudget,
			ResourceID:   resourceID,
			Allowed:      true,
			Reason:       reason,
			RequestID:    actor.RequestID,
			IPAddress:    actor.IPAddress,
			UserAgent:    actor.UserAgent,
		}).Error
	})
	if err != nil {
		return BudgetPolicy{}, err
	}
	r.invalidateBudgetPolicyFlagsCache(tenantID)
	if !saved.Enabled || !hasHardLimit(saved) {
		r.clearBudgetReservations(ctx, tenantID, kbID)
	}
	return budgetPolicyView(saved, kbName), nil
}

// DeleteBudgetPolicy removes the tenant-wide (knowledgeBaseID=="") or per-KB
// budget policy. Deleting a non-existent policy returns ErrNotFound.
func (r *Registry) DeleteBudgetPolicy(ctx context.Context, tenantID string, actor Actor, knowledgeBaseID string) error {
	if r.db == nil {
		return apperror.Invalidf("model registry database is not configured")
	}
	kbID := strings.TrimSpace(knowledgeBaseID)
	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		result := tenantdb.MustScoped(tx, tenantID).
			Where("knowledge_base_id = ?", kbID).
			Delete(&models.ModelBudgetPolicy{})
		if result.Error != nil {
			return fmt.Errorf("delete model budget policy: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		resourceID := tenantID
		scopeLabel := "tenant"
		if kbID != "" {
			resourceID = kbID
			scopeLabel = "knowledge_base:" + kbID
		}
		return tx.Create(&models.AuditLog{
			TenantID:     tenantID,
			ActorID:      actor.ID,
			Action:       AuditActionModelBudgetDeleted,
			ResourceType: AuditResourceModelBudget,
			ResourceID:   resourceID,
			Allowed:      true,
			Reason:       "scope=" + scopeLabel,
			RequestID:    actor.RequestID,
			IPAddress:    actor.IPAddress,
			UserAgent:    actor.UserAgent,
		}).Error
	})
	if err == nil {
		r.invalidateBudgetPolicyFlagsCache(tenantID)
		r.clearBudgetReservations(ctx, tenantID, kbID)
	}
	return err
}

// CheckBudget evaluates applicable tenant-wide and knowledge-base budget
// policies against current UTC daily and monthly usage and reserves an
// in-flight allowance for requestID until RecordUsage or
// ReleaseBudgetReservation is called. Hard caps return ErrQuotaExceeded (HTTP
// 429) and write a denial audit; warning thresholds increment
// model_budget_warnings_total and emit a deduplicated audit notice without
// blocking the call.
func (r *Registry) CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (BudgetCheckResult, error) {
	return r.checkBudget(ctx, tenantID, knowledgeBaseID, operation, requestID, actorID, true)
}

// CheckBudgetReadOnly evaluates applicable tenant-wide and knowledge-base
// budget policies (including currently active in-flight reservations) WITHOUT
// acquiring a new reservation. Async API handlers use this before enqueueing
// work so reservations live exclusively on the worker that executes the LLM
// call and never leak phantom reservations on API replicas.
func (r *Registry) CheckBudgetReadOnly(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (BudgetCheckResult, error) {
	return r.checkBudget(ctx, tenantID, knowledgeBaseID, operation, requestID, actorID, false)
}

// ReleaseBudgetReservation releases any active in-flight budget reservation
// held by requestID for (tenantID, knowledgeBaseID). It is idempotent and only
// removes the exact matching requestID, never affecting other concurrent calls.
func (r *Registry) ReleaseBudgetReservation(ctx context.Context, tenantID, knowledgeBaseID, requestID string) {
	tenantID = strings.TrimSpace(tenantID)
	reqID := strings.TrimSpace(requestID)
	if tenantID == "" || reqID == "" {
		return
	}
	kbID := strings.TrimSpace(knowledgeBaseID)
	now := r.now().UTC()
	r.releaseLocalBudgetReservation(tenantID, kbID, reqID, now)
	r.releaseStoreBudgetReservation(ctx, tenantID, kbID, reqID, now)
}

func budgetStoreCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := budgetStoreTimeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	return context.WithTimeout(ctx, timeout)
}

func (r *Registry) budgetStoreInBackoff(now time.Time) bool {
	until := r.budgetStoreBackoffUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (r *Registry) noteBudgetStoreFailure(now time.Time, op string) {
	backoff := budgetStoreBackoff
	if backoff <= 0 {
		backoff = 5 * time.Second
	}
	r.budgetStoreBackoffUntil.Store(now.Add(backoff).UnixNano())
	if r.metrics != nil {
		r.metrics.Inc("model_budget_store_fallback_total", metrics.Labels("operation", op))
	}
}

func (r *Registry) noteBudgetStoreSuccess() {
	if r.budgetStoreBackoffUntil.Load() != 0 {
		r.budgetStoreBackoffUntil.Store(0)
	}
}

func (r *Registry) newAnonymousReservationID(now time.Time) string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "anon:" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("anon:%d", now.UTC().UnixNano())
}

func (r *Registry) resolveReservationIdentity(tenantID, kbID, operation, requestID string, now time.Time) (reqID string, ttl time.Duration) {
	ttl = budgetReservationTTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	reqID = strings.TrimSpace(requestID)
	if reqID != "" {
		return reqID, ttl
	}
	reqID = r.newAnonymousReservationID(now)
	maxAnon := budgetAnonReservationMaxTTL
	if maxAnon <= 0 {
		maxAnon = 30 * time.Second
	}
	if ttl > maxAnon {
		ttl = maxAnon
	}
	slog.Warn("budget_check_missing_request_id",
		"tenant_id", tenantID,
		"knowledge_base_id", kbID,
		"operation", strings.TrimSpace(operation),
		"reservation_id", reqID,
		"ttl_seconds", int(ttl.Seconds()),
	)
	return reqID, ttl
}

type budgetSnapshot struct {
	activePolicies []models.ModelBudgetPolicy
	usage          dualScopeUsage
	tenantPolicy   *models.ModelBudgetPolicy
	kbPolicy       *models.ModelBudgetPolicy
	tenantResAmt   scopeReservationAmount
	kbResAmt       scopeReservationAmount
}

func (s budgetSnapshot) hasHardCap() bool {
	return (s.tenantPolicy != nil && s.tenantResAmt.active()) || (s.kbPolicy != nil && s.kbResAmt.active())
}

func (r *Registry) loadBudgetSnapshot(ctx context.Context, tenantID, kbID string, now time.Time, warningsOnly bool) (budgetSnapshot, error) {
	scopes := []string{""}
	if kbID != "" {
		scopes = append(scopes, kbID)
	}
	dayStart, monthStart := utcWindowStarts(now)
	var snap budgetSnapshot
	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		var policies []models.ModelBudgetPolicy
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("enabled = ? AND knowledge_base_id IN ?", true, scopes).
			Find(&policies).Error; err != nil {
			return fmt.Errorf("load model budget policies: %w", err)
		}
		needTenant, needKB, needMonthly := false, false, false
		for _, policy := range policies {
			if warningsOnly {
				if !r.hasUnwarnedWarningThreshold(tenantID, policy, now) {
					continue
				}
				if policy.MonthlyTokenWarn > 0 || policy.MonthlyCostWarnUSD > 0 {
					needMonthly = true
				}
			} else {
				if !hasAnyThreshold(policy) {
					continue
				}
				if hasMonthlyThreshold(policy) {
					needMonthly = true
				}
				if hasHardLimit(policy) {
					amt := reservationAmountForPolicy(policy)
					if policy.KnowledgeBaseID == "" {
						pCopy := policy
						snap.tenantPolicy = &pCopy
						snap.tenantResAmt = amt
					} else if kbID != "" {
						pCopy := policy
						snap.kbPolicy = &pCopy
						snap.kbResAmt = amt
					}
				}
			}
			snap.activePolicies = append(snap.activePolicies, policy)
			if policy.KnowledgeBaseID == "" {
				needTenant = true
			} else {
				needKB = true
			}
		}
		if len(snap.activePolicies) == 0 {
			return nil
		}
		usage, err := sumPolicyUsage(tx, tenantID, kbID, dayStart, monthStart, needTenant, needKB, needMonthly)
		if err != nil {
			return err
		}
		snap.usage = usage
		return nil
	})
	if err != nil {
		return budgetSnapshot{}, err
	}
	return snap, nil
}

func evaluateSnapshotWithPending(snap budgetSnapshot, pendingTenantTok, pendingKBTok int64, pendingTenantCost, pendingKBCost float64) ([]BudgetAlert, *BudgetAlert) {
	var alerts []BudgetAlert
	var blockedAlert *BudgetAlert
	for _, policy := range snap.activePolicies {
		var dTokens, mTokens, pendTokens int64
		var dCost, mCost, pendCost float64
		if policy.KnowledgeBaseID == "" {
			dTokens, mTokens = snap.usage.TenantDailyTokens, snap.usage.TenantMonthlyTokens
			dCost, mCost = snap.usage.TenantDailyCost, snap.usage.TenantMonthlyCost
			pendTokens, pendCost = pendingTenantTok, pendingTenantCost
		} else {
			dTokens, mTokens = snap.usage.KBDailyTokens, snap.usage.KBMonthlyTokens
			dCost, mCost = snap.usage.KBDailyCost, snap.usage.KBMonthlyCost
			pendTokens, pendCost = pendingKBTok, pendingKBCost
		}
		status, scopeAlerts := evaluatePolicyWithPending(policy, dTokens, mTokens, dCost, mCost, pendTokens, pendCost)
		alerts = append(alerts, scopeAlerts...)
		if status == BudgetStatusExceeded && blockedAlert == nil {
			for index := range scopeAlerts {
				if scopeAlerts[index].Level == BudgetStatusExceeded {
					copyAlert := scopeAlerts[index]
					blockedAlert = &copyAlert
					break
				}
			}
		}
	}
	return alerts, blockedAlert
}

func collectDBWarningAlerts(snap budgetSnapshot) []BudgetAlert {
	var alerts []BudgetAlert
	for _, p := range snap.activePolicies {
		var dTokens, mTokens int64
		var dCost, mCost float64
		if p.KnowledgeBaseID == "" {
			dTokens, mTokens = snap.usage.TenantDailyTokens, snap.usage.TenantMonthlyTokens
			dCost, mCost = snap.usage.TenantDailyCost, snap.usage.TenantMonthlyCost
		} else {
			dTokens, mTokens = snap.usage.KBDailyTokens, snap.usage.KBMonthlyTokens
			dCost, mCost = snap.usage.KBDailyCost, snap.usage.KBMonthlyCost
		}
		_, scopeAlerts := evaluatePolicyWithPending(p, dTokens, mTokens, dCost, mCost, 0, 0)
		for _, a := range scopeAlerts {
			if a.Level == BudgetStatusWarning {
				alerts = append(alerts, a)
			}
		}
	}
	return alerts
}

func (r *Registry) evaluateAndReserveLocalSnapshot(
	snap budgetSnapshot,
	tenantID, kbID, operation, reqID string,
	ttl time.Duration,
	now time.Time,
	reserve bool,
) ([]BudgetAlert, *BudgetAlert, string) {
	lock := r.budgetLock(tenantID)
	lock.Lock()
	defer lock.Unlock()

	excludeReq := ""
	if reserve {
		excludeReq = strings.TrimSpace(reqID)
	}
	var pendingTenantTok, pendingKBTok int64
	var pendingTenantCost, pendingKBCost float64
	if snap.tenantPolicy != nil && snap.tenantResAmt.active() {
		pendingTenantTok, pendingTenantCost = r.localPendingBudgetUsage(tenantID, "", excludeReq, now)
	}
	if snap.kbPolicy != nil && snap.kbResAmt.active() && kbID != "" {
		pendingKBTok, pendingKBCost = r.localPendingBudgetUsage(tenantID, kbID, excludeReq, now)
	}
	alerts, blockedAlert := evaluateSnapshotWithPending(snap, pendingTenantTok, pendingKBTok, pendingTenantCost, pendingKBCost)
	if !reserve || blockedAlert != nil || !snap.hasHardCap() {
		return alerts, blockedAlert, ""
	}
	r.reserveLocalBudget(tenantID, kbID, operation, reqID, ttl, now, snap.tenantResAmt, snap.kbResAmt)
	return alerts, nil, reqID
}

func (r *Registry) rollbackTenantStoreReservation(ctx context.Context, store BudgetReservationStore, tenantID, kbID, reqID string) {
	if store == nil || strings.TrimSpace(reqID) == "" {
		return
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budgetStoreTimeout)
	defer cancel()
	if err := store.Release(rollbackCtx, tenantID, "", reqID); err != nil {
		slog.Warn("budget_reservation_tenant_rollback_failed",
			"tenant_id", tenantID,
			"knowledge_base_id", kbID,
			"request_id", reqID,
			"error", err,
		)
	}
}

func (r *Registry) checkBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string, reserve bool) (BudgetCheckResult, error) {
	if r.db == nil || strings.TrimSpace(tenantID) == "" {
		return BudgetCheckResult{Status: BudgetStatusOK}, nil
	}
	if !r.hasTable(r.db, &models.ModelBudgetPolicy{}, "model_budget_policies") ||
		!r.hasTable(r.db, &models.ModelUsageEvent{}, "model_usage_events") {
		return BudgetCheckResult{Status: BudgetStatusOK}, nil
	}
	kbID := strings.TrimSpace(knowledgeBaseID)
	now := r.now().UTC()

	var (
		alerts        []BudgetAlert
		blockedAlert  *BudgetAlert
		reservationID string
		err           error
	)

	store := r.activeBudgetStore()
	if store == nil {
		// In-process local mode: serialize DB read + local pending + local reserve
		// under the tenant mutex (zero network I/O outside DB).
		lock := r.budgetLock(tenantID)
		lock.Lock()
		snap, snapErr := r.loadBudgetSnapshot(ctx, tenantID, kbID, now, false)
		if snapErr != nil {
			lock.Unlock()
			return BudgetCheckResult{}, snapErr
		}
		if len(snap.activePolicies) > 0 {
			excludeReq := ""
			if reserve {
				excludeReq = strings.TrimSpace(requestID)
			}
			var pendingTenantTok, pendingKBTok int64
			var pendingTenantCost, pendingKBCost float64
			if snap.tenantPolicy != nil && snap.tenantResAmt.active() {
				pendingTenantTok, pendingTenantCost = r.localPendingBudgetUsage(tenantID, "", excludeReq, now)
			}
			if snap.kbPolicy != nil && snap.kbResAmt.active() && kbID != "" {
				pendingKBTok, pendingKBCost = r.localPendingBudgetUsage(tenantID, kbID, excludeReq, now)
			}
			alerts, blockedAlert = evaluateSnapshotWithPending(snap, pendingTenantTok, pendingKBTok, pendingTenantCost, pendingKBCost)
			if reserve && blockedAlert == nil && snap.hasHardCap() {
				reqID, ttl := r.resolveReservationIdentity(tenantID, kbID, operation, requestID, now)
				r.reserveLocalBudget(tenantID, kbID, operation, reqID, ttl, now, snap.tenantResAmt, snap.kbResAmt)
				reservationID = reqID
			}
		}
		lock.Unlock()
	} else {
		// Shared-store mode: load DB snapshot ONCE outside any process mutex so
		// neither PG nor Redis I/O ever runs while holding r.budgetLock.
		snap, snapErr := r.loadBudgetSnapshot(ctx, tenantID, kbID, now, false)
		if snapErr != nil {
			return BudgetCheckResult{}, snapErr
		}
		if len(snap.activePolicies) == 0 {
			return BudgetCheckResult{Status: BudgetStatusOK}, nil
		}
		// Fast-fail if persisted DB usage alone already breaches a hard limit.
		dbAlerts, dbBlocked := evaluateSnapshotWithPending(snap, 0, 0, 0, 0)
		if dbBlocked != nil {
			alerts, blockedAlert = dbAlerts, dbBlocked
			goto finalize
		}
		if !snap.hasHardCap() {
			alerts = collectDBWarningAlerts(snap)
			goto finalize
		}

		var reqID string
		var ttl time.Duration
		if reserve {
			reqID, ttl = r.resolveReservationIdentity(tenantID, kbID, operation, requestID, now)
		}

		if r.budgetStoreInBackoff(now) {
			if r.metrics != nil {
				r.metrics.Inc("model_budget_store_fallback_total", metrics.Labels("operation", "backoff"))
			}
			if r.budgetStoreFailClosed {
				return BudgetCheckResult{}, ErrBudgetStoreUnavailable
			}
			alerts, blockedAlert, reservationID = r.evaluateAndReserveLocalSnapshot(snap, tenantID, kbID, operation, reqID, ttl, now, reserve)
			goto finalize
		}

		if reserve {
			if atomicStore, ok := store.(AtomicBudgetReservationStore); ok {
				var handled bool
				alerts, blockedAlert, handled = r.reserveWithAtomicStore(ctx, atomicStore, snap, tenantID, kbID, operation, reqID, ttl, now)
				if handled {
					if blockedAlert == nil {
						reservationID = reqID
					}
					goto finalize
				}
				if r.budgetStoreFailClosed {
					return BudgetCheckResult{}, ErrBudgetStoreUnavailable
				}
				// Reuse the already-loaded DB snapshot in local memory only:
				// zero PG re-query and zero further Redis retries.
				alerts, blockedAlert, reservationID = r.evaluateAndReserveLocalSnapshot(snap, tenantID, kbID, operation, reqID, ttl, now, reserve)
				goto finalize
			}
		}

		// Non-atomic BudgetReservationStore or CheckBudgetReadOnly: execute
		// store calls outside r.budgetLock with bounded timeout.
		excludeReq := ""
		if reserve {
			excludeReq = strings.TrimSpace(reqID)
		}
		var pendingTenantTok, pendingKBTok int64
		var pendingTenantCost, pendingKBCost float64
		storeFailed := false
		if snap.tenantPolicy != nil && snap.tenantResAmt.active() {
			sCtx, cancel := budgetStoreCallContext(ctx)
			tok, cost, pErr := pendingUsageFromStore(sCtx, store, tenantID, "", excludeReq, now)
			cancel()
			if pErr != nil {
				r.noteBudgetStoreFailure(now, "pending_usage")
				slog.Warn("budget_reservation_store_pending_fallback", "tenant_id", tenantID, "scope", "tenant", "error", pErr)
				storeFailed = true
			} else {
				r.noteBudgetStoreSuccess()
				pendingTenantTok, pendingTenantCost = tok, cost
			}
		}
		if !storeFailed && snap.kbPolicy != nil && snap.kbResAmt.active() && kbID != "" {
			sCtx, cancel := budgetStoreCallContext(ctx)
			tok, cost, pErr := pendingUsageFromStore(sCtx, store, tenantID, kbID, excludeReq, now)
			cancel()
			if pErr != nil {
				r.noteBudgetStoreFailure(now, "pending_usage")
				slog.Warn("budget_reservation_store_pending_fallback", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", pErr)
				storeFailed = true
			} else {
				r.noteBudgetStoreSuccess()
				pendingKBTok, pendingKBCost = tok, cost
			}
		}
		if storeFailed {
			if r.budgetStoreFailClosed {
				return BudgetCheckResult{}, ErrBudgetStoreUnavailable
			}
			alerts, blockedAlert, reservationID = r.evaluateAndReserveLocalSnapshot(snap, tenantID, kbID, operation, reqID, ttl, now, reserve)
			goto finalize
		}

		alerts, blockedAlert = evaluateSnapshotWithPending(snap, pendingTenantTok, pendingKBTok, pendingTenantCost, pendingKBCost)
		if reserve && blockedAlert == nil {
			op := strings.TrimSpace(operation)
			reservedTenant := false
			reserveFailed := false
			if snap.tenantPolicy != nil && snap.tenantResAmt.active() {
				sCtx, cancel := budgetStoreCallContext(ctx)
				rErr := store.Reserve(sCtx, tenantID, "", reqID, op, snap.tenantResAmt.tokens, snap.tenantResAmt.costUSD, ttl, now)
				cancel()
				if rErr != nil {
					r.noteBudgetStoreFailure(now, "reserve")
					slog.Warn("budget_reservation_store_reserve_fallback", "tenant_id", tenantID, "scope", "tenant", "error", rErr)
					reserveFailed = true
				} else {
					r.noteBudgetStoreSuccess()
					reservedTenant = true
				}
			}
			if !reserveFailed && snap.kbPolicy != nil && snap.kbResAmt.active() && kbID != "" {
				sCtx, cancel := budgetStoreCallContext(ctx)
				rErr := store.Reserve(sCtx, tenantID, kbID, reqID, op, snap.kbResAmt.tokens, snap.kbResAmt.costUSD, ttl, now)
				cancel()
				if rErr != nil {
					r.noteBudgetStoreFailure(now, "reserve")
					if reservedTenant {
						r.rollbackTenantStoreReservation(ctx, store, tenantID, kbID, reqID)
					}
					slog.Warn("budget_reservation_store_reserve_fallback", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", rErr)
					reserveFailed = true
				} else {
					r.noteBudgetStoreSuccess()
				}
			}
			if reserveFailed {
				if r.budgetStoreFailClosed {
					return BudgetCheckResult{}, ErrBudgetStoreUnavailable
				}
				alerts, blockedAlert, reservationID = r.evaluateAndReserveLocalSnapshot(snap, tenantID, kbID, operation, reqID, ttl, now, reserve)
				goto finalize
			}
			reservationID = reqID
		}
	}

finalize:
	if err != nil {
		return BudgetCheckResult{}, err
	}
	if len(alerts) == 0 && blockedAlert == nil {
		return BudgetCheckResult{Status: BudgetStatusOK, ReservationID: reservationID}, nil
	}

	if blockedAlert != nil {
		if r.metrics != nil {
			r.metrics.Inc("model_budget_blocked_total", metrics.Labels(
				"scope", blockedAlert.Scope,
				"window", blockedAlert.Window,
				"metric", blockedAlert.Metric,
			))
		}
		auditReqID := strings.TrimSpace(requestID)
		r.recordBudgetAudit(ctx, tenantID, actorID, auditReqID, AuditActionModelBudgetBlocked, false, *blockedAlert, operation)
		return BudgetCheckResult{Status: BudgetStatusExceeded, Warning: true, Alerts: alerts},
			fmt.Errorf("%w: %s %s %s budget limit reached (%.4g >= %.4g)",
				apperror.ErrQuotaExceeded, blockedAlert.Scope, blockedAlert.Window, blockedAlert.Metric,
				blockedAlert.Current, blockedAlert.Threshold)
	}

	warning := false
	for _, alert := range alerts {
		if alert.Level != BudgetStatusWarning {
			continue
		}
		warning = true
		if r.metrics != nil {
			r.metrics.Inc("model_budget_warnings_total", metrics.Labels(
				"scope", alert.Scope,
				"window", alert.Window,
				"metric", alert.Metric,
			))
		}
		if r.markBudgetWarned(tenantID, alert, now) {
			auditReqID := strings.TrimSpace(requestID)
			if auditReqID == "" {
				auditReqID = reservationID
			}
			r.recordBudgetAudit(ctx, tenantID, actorID, auditReqID, AuditActionModelBudgetWarning, true, alert, operation)
		}
	}
	status := BudgetStatusOK
	if warning {
		status = BudgetStatusWarning
	}
	return BudgetCheckResult{Status: status, Warning: warning, Alerts: alerts, ReservationID: reservationID}, nil
}

type scopeReservationAmount struct {
	tokens  int64
	costUSD float64
}

func (a scopeReservationAmount) active() bool {
	return a.tokens > 0 || a.costUSD > 0
}

func reservationAmountForPolicy(policy models.ModelBudgetPolicy) scopeReservationAmount {
	var amt scopeReservationAmount
	var minTokLimit int64
	if policy.DailyTokenLimit > 0 {
		minTokLimit = policy.DailyTokenLimit
	}
	if policy.MonthlyTokenLimit > 0 && (minTokLimit == 0 || policy.MonthlyTokenLimit < minTokLimit) {
		minTokLimit = policy.MonthlyTokenLimit
	}
	if minTokLimit > 0 {
		capTok := minTokLimit / 4
		if capTok < 1 {
			capTok = 1
		}
		amt.tokens = budgetReservationTokens
		if amt.tokens <= 0 || amt.tokens > capTok {
			amt.tokens = capTok
		}
	}
	var minCostLimit float64
	if policy.DailyCostLimitUSD > 0 {
		minCostLimit = policy.DailyCostLimitUSD
	}
	if policy.MonthlyCostLimitUSD > 0 && (minCostLimit == 0 || policy.MonthlyCostLimitUSD < minCostLimit) {
		minCostLimit = policy.MonthlyCostLimitUSD
	}
	if minCostLimit > 0 {
		capCost := roundUSD(minCostLimit / 4)
		if capCost < 0.000001 {
			capCost = 0.000001
		}
		amt.costUSD = budgetReservationCostUSD
		if amt.costUSD <= 0 || amt.costUSD > capCost {
			amt.costUSD = capCost
		}
	}
	return amt
}

// evaluateScopedBudgets loads active tenant/KB budget policies and computes
// daily + monthly usage for both scopes in ONE transaction and ONE conditional
// SQL aggregation query (O(1) DB round-trips, zero N+1). When warningsOnly is
// true (post-write warning check), policies without an unwarned warning
// threshold are skipped so no redundant usage scan runs.
func (r *Registry) evaluateScopedBudgets(ctx context.Context, tenantID, kbID string, now time.Time, warningsOnly bool) ([]BudgetAlert, *BudgetAlert, scopeReservationAmount, scopeReservationAmount, error) {
	scopes := []string{""}
	if kbID != "" {
		scopes = append(scopes, kbID)
	}
	dayStart, monthStart := utcWindowStarts(now)
	var alerts []BudgetAlert
	var blockedAlert *BudgetAlert
	var tenantRes, kbRes scopeReservationAmount

	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		var policies []models.ModelBudgetPolicy
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("enabled = ? AND knowledge_base_id IN ?", true, scopes).
			Find(&policies).Error; err != nil {
			return fmt.Errorf("load model budget policies: %w", err)
		}
		activePolicies := make([]models.ModelBudgetPolicy, 0, len(policies))
		needTenant, needKB, needMonthly := false, false, false
		for _, policy := range policies {
			if warningsOnly {
				if !r.hasUnwarnedWarningThreshold(tenantID, policy, now) {
					continue
				}
				if policy.MonthlyTokenWarn > 0 || policy.MonthlyCostWarnUSD > 0 {
					needMonthly = true
				}
			} else {
				if !hasAnyThreshold(policy) {
					continue
				}
				if hasMonthlyThreshold(policy) {
					needMonthly = true
				}
				if hasHardLimit(policy) {
					amt := reservationAmountForPolicy(policy)
					if policy.KnowledgeBaseID == "" {
						tenantRes = amt
					} else {
						kbRes = amt
					}
				}
			}
			activePolicies = append(activePolicies, policy)
			if policy.KnowledgeBaseID == "" {
				needTenant = true
			} else {
				needKB = true
			}
		}
		if len(activePolicies) == 0 {
			return nil
		}
		usage, err := sumPolicyUsage(tx, tenantID, kbID, dayStart, monthStart, needTenant, needKB, needMonthly)
		if err != nil {
			return err
		}
		var pendingTenantTokens, pendingKBTokens int64
		var pendingTenantCost, pendingKBCost float64
		if !warningsOnly && (tenantRes.active() || kbRes.active()) {
			if tenantRes.active() {
				pendingTenantTokens, pendingTenantCost = r.pendingBudgetUsage(ctx, tenantID, "", now)
			}
			if kbRes.active() && kbID != "" {
				pendingKBTokens, pendingKBCost = r.pendingBudgetUsage(ctx, tenantID, kbID, now)
			}
		}
		for _, policy := range activePolicies {
			var dTokens, mTokens, pendTokens int64
			var dCost, mCost, pendCost float64
			if policy.KnowledgeBaseID == "" {
				dTokens, mTokens = usage.TenantDailyTokens, usage.TenantMonthlyTokens
				dCost, mCost = usage.TenantDailyCost, usage.TenantMonthlyCost
				pendTokens, pendCost = pendingTenantTokens, pendingTenantCost
			} else {
				dTokens, mTokens = usage.KBDailyTokens, usage.KBMonthlyTokens
				dCost, mCost = usage.KBDailyCost, usage.KBMonthlyCost
				pendTokens, pendCost = pendingKBTokens, pendingKBCost
			}
			status, scopeAlerts := evaluatePolicyWithPending(policy, dTokens, mTokens, dCost, mCost, pendTokens, pendCost)
			alerts = append(alerts, scopeAlerts...)
			if status == BudgetStatusExceeded && blockedAlert == nil {
				for index := range scopeAlerts {
					if scopeAlerts[index].Level == BudgetStatusExceeded {
						copyAlert := scopeAlerts[index]
						blockedAlert = &copyAlert
						break
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, scopeReservationAmount{}, scopeReservationAmount{}, err
	}
	return alerts, blockedAlert, tenantRes, kbRes, nil
}

func remainingPendingCaps(policy models.ModelBudgetPolicy, dTokens, mTokens int64, dCost, mCost float64) (maxPendingTokens int64, maxPendingCostUSD float64) {
	maxPendingTokens = -1
	if policy.DailyTokenLimit > 0 {
		rem := policy.DailyTokenLimit - dTokens
		if rem < 0 {
			rem = 0
		}
		maxPendingTokens = rem
	}
	if policy.MonthlyTokenLimit > 0 {
		rem := policy.MonthlyTokenLimit - mTokens
		if rem < 0 {
			rem = 0
		}
		if maxPendingTokens < 0 || rem < maxPendingTokens {
			maxPendingTokens = rem
		}
	}
	maxPendingCostUSD = -1
	if policy.DailyCostLimitUSD > 0 {
		rem := roundUSD(policy.DailyCostLimitUSD - dCost)
		if rem < 0 {
			rem = 0
		}
		maxPendingCostUSD = rem
	}
	if policy.MonthlyCostLimitUSD > 0 {
		rem := roundUSD(policy.MonthlyCostLimitUSD - mCost)
		if rem < 0 {
			rem = 0
		}
		if maxPendingCostUSD < 0 || rem < maxPendingCostUSD {
			maxPendingCostUSD = rem
		}
	}
	return maxPendingTokens, maxPendingCostUSD
}

type policyWindowCaps struct {
	dailyMaxTokens     int64
	dailyMaxCostUSD    float64
	dailyWindowStartMS int64

	monthlyMaxTokens     int64
	monthlyMaxCostUSD    float64
	monthlyWindowStartMS int64
}

func remainingPolicyWindowCaps(policy models.ModelBudgetPolicy, dTokens, mTokens int64, dCost, mCost float64, dayStart, monthStart time.Time) policyWindowCaps {
	caps := policyWindowCaps{
		dailyMaxTokens:    -1,
		dailyMaxCostUSD:   -1,
		monthlyMaxTokens:  -1,
		monthlyMaxCostUSD: -1,
	}
	if policy.DailyTokenLimit > 0 {
		rem := policy.DailyTokenLimit - dTokens
		if rem < 0 {
			rem = 0
		}
		caps.dailyMaxTokens = rem
		caps.dailyWindowStartMS = dayStart.UTC().UnixMilli()
	}
	if policy.DailyCostLimitUSD > 0 {
		rem := roundUSD(policy.DailyCostLimitUSD - dCost)
		if rem < 0 {
			rem = 0
		}
		caps.dailyMaxCostUSD = rem
		caps.dailyWindowStartMS = dayStart.UTC().UnixMilli()
	}
	if policy.MonthlyTokenLimit > 0 {
		rem := policy.MonthlyTokenLimit - mTokens
		if rem < 0 {
			rem = 0
		}
		caps.monthlyMaxTokens = rem
		caps.monthlyWindowStartMS = monthStart.UTC().UnixMilli()
	}
	if policy.MonthlyCostLimitUSD > 0 {
		rem := roundUSD(policy.MonthlyCostLimitUSD - mCost)
		if rem < 0 {
			rem = 0
		}
		caps.monthlyMaxCostUSD = rem
		caps.monthlyWindowStartMS = monthStart.UTC().UnixMilli()
	}
	return caps
}

// hardCapWindowStartMS returns the UTC millisecond start of the binding budget
// window for single-window callers. When a daily cap is configured and is as
// tight as or tighter than any monthly cap, dayStart is returned so a commit
// watermark from 23:59:59 UTC yesterday never consumes today's daily allowance
// right after UTC midnight rollover.
func hardCapWindowStartMS(policy models.ModelBudgetPolicy, dTokens, mTokens int64, dCost, mCost float64, dayStart, monthStart time.Time) int64 {
	caps := remainingPolicyWindowCaps(policy, dTokens, mTokens, dCost, mCost, dayStart, monthStart)
	hasDaily := caps.dailyWindowStartMS > 0
	hasMonthly := caps.monthlyWindowStartMS > 0
	if !hasMonthly {
		return dayStart.UTC().UnixMilli()
	}
	if !hasDaily {
		return monthStart.UTC().UnixMilli()
	}
	monthlyTighter := false
	if caps.monthlyMaxTokens >= 0 && (caps.dailyMaxTokens < 0 || caps.monthlyMaxTokens < caps.dailyMaxTokens) {
		monthlyTighter = true
	}
	if caps.monthlyMaxCostUSD >= 0 && (caps.dailyMaxCostUSD < 0 || caps.monthlyMaxCostUSD < caps.dailyMaxCostUSD) {
		monthlyTighter = true
	}
	if monthlyTighter {
		return monthStart.UTC().UnixMilli()
	}
	return dayStart.UTC().UnixMilli()
}

// reserveWithAtomicStore executes single-RTT atomic pending checks and
// reservations via AtomicBudgetReservationStore (Redis Lua) using the
// already-loaded DB snapshot + per-scope max_event_id watermarks, with bounded
// timeout and no tenant mutex held across network I/O. Returns handled=false
// when the shared store errors so the caller can fail closed or degrade locally
// without re-querying PostgreSQL.
func (r *Registry) reserveWithAtomicStore(
	ctx context.Context,
	store AtomicBudgetReservationStore,
	snap budgetSnapshot,
	tenantID, kbID, operation, reqID string,
	ttl time.Duration,
	now time.Time,
) ([]BudgetAlert, *BudgetAlert, bool) {
	op := strings.TrimSpace(operation)
	reservedTenant := false
	var (
		alerts       []BudgetAlert
		blockedAlert *BudgetAlert
	)
	usage := snap.usage
	dayStart, monthStart := utcWindowStarts(now)

	if snap.tenantPolicy != nil && snap.tenantResAmt.active() {
		maxTok, maxCost := remainingPendingCaps(*snap.tenantPolicy, usage.TenantDailyTokens, usage.TenantMonthlyTokens, usage.TenantDailyCost, usage.TenantMonthlyCost)
		winCaps := remainingPolicyWindowCaps(*snap.tenantPolicy, usage.TenantDailyTokens, usage.TenantMonthlyTokens, usage.TenantDailyCost, usage.TenantMonthlyCost, dayStart, monthStart)
		sCtx, cancel := budgetStoreCallContext(ctx)
		res, tryErr := store.TryReserve(sCtx, AtomicReserveRequest{
			TenantID:                 tenantID,
			KnowledgeBaseID:          "",
			RequestID:                reqID,
			Operation:                op,
			ReserveTokens:            snap.tenantResAmt.tokens,
			ReserveCostUSD:           snap.tenantResAmt.costUSD,
			MaxPendingTokens:         maxTok,
			MaxPendingCostUSD:        maxCost,
			DailyMaxPendingTokens:    winCaps.dailyMaxTokens,
			DailyMaxPendingCostUSD:   winCaps.dailyMaxCostUSD,
			DailyWindowStartMS:       winCaps.dailyWindowStartMS,
			MonthlyMaxPendingTokens:  winCaps.monthlyMaxTokens,
			MonthlyMaxPendingCostUSD: winCaps.monthlyMaxCostUSD,
			MonthlyWindowStartMS:     winCaps.monthlyWindowStartMS,
			DBMaxEventID:             usage.TenantMaxEventID,
			WindowStartMS:            hardCapWindowStartMS(*snap.tenantPolicy, usage.TenantDailyTokens, usage.TenantMonthlyTokens, usage.TenantDailyCost, usage.TenantMonthlyCost, dayStart, monthStart),
			TTL:                      ttl,
			Now:                      now,
		})
		cancel()
		if tryErr != nil {
			r.noteBudgetStoreFailure(now, "try_reserve")
			slog.Warn("budget_reservation_store_atomic_fallback", "tenant_id", tenantID, "scope", "tenant", "error", tryErr)
			return nil, nil, false
		}
		r.noteBudgetStoreSuccess()
		if !res.Admitted {
			dailyPendTok, dailyPendCost := res.PendingTokens, res.PendingCost
			monthlyPendTok, monthlyPendCost := res.PendingTokens, res.PendingCost
			if res.HasWindowPending {
				dailyPendTok, dailyPendCost = res.DailyPendingTokens, res.DailyPendingCost
				monthlyPendTok, monthlyPendCost = res.MonthlyPendingTokens, res.MonthlyPendingCost
			}
			_, scopeAlerts := evaluatePolicyWithWindowPending(*snap.tenantPolicy, usage.TenantDailyTokens, usage.TenantMonthlyTokens, usage.TenantDailyCost, usage.TenantMonthlyCost, dailyPendTok, dailyPendCost, monthlyPendTok, monthlyPendCost)
			alerts = append(alerts, scopeAlerts...)
			blockedAlert = selectAtomicBlockedAlert(scopeAlerts, res.DeniedWindow)
			if blockedAlert == nil {
				// Fail closed whenever the atomic store denies admission even
				// if policy thresholds changed concurrently or rounded near a boundary.
				blockedAlert = synthesizeAtomicDeniedAlert("tenant", "", *snap.tenantPolicy, usage.TenantDailyTokens, usage.TenantMonthlyTokens, usage.TenantDailyCost, usage.TenantMonthlyCost, dailyPendTok, dailyPendCost, monthlyPendTok, monthlyPendCost, res.DeniedWindow)
				alerts = append(alerts, *blockedAlert)
			}
			return alerts, blockedAlert, true
		}
		reservedTenant = reqID != ""
	}

	if snap.kbPolicy != nil && snap.kbResAmt.active() && kbID != "" {
		maxTok, maxCost := remainingPendingCaps(*snap.kbPolicy, usage.KBDailyTokens, usage.KBMonthlyTokens, usage.KBDailyCost, usage.KBMonthlyCost)
		winCaps := remainingPolicyWindowCaps(*snap.kbPolicy, usage.KBDailyTokens, usage.KBMonthlyTokens, usage.KBDailyCost, usage.KBMonthlyCost, dayStart, monthStart)
		sCtx, cancel := budgetStoreCallContext(ctx)
		res, tryErr := store.TryReserve(sCtx, AtomicReserveRequest{
			TenantID:                 tenantID,
			KnowledgeBaseID:          kbID,
			RequestID:                reqID,
			Operation:                op,
			ReserveTokens:            snap.kbResAmt.tokens,
			ReserveCostUSD:           snap.kbResAmt.costUSD,
			MaxPendingTokens:         maxTok,
			MaxPendingCostUSD:        maxCost,
			DailyMaxPendingTokens:    winCaps.dailyMaxTokens,
			DailyMaxPendingCostUSD:   winCaps.dailyMaxCostUSD,
			DailyWindowStartMS:       winCaps.dailyWindowStartMS,
			MonthlyMaxPendingTokens:  winCaps.monthlyMaxTokens,
			MonthlyMaxPendingCostUSD: winCaps.monthlyMaxCostUSD,
			MonthlyWindowStartMS:     winCaps.monthlyWindowStartMS,
			DBMaxEventID:             usage.KBMaxEventID,
			WindowStartMS:            hardCapWindowStartMS(*snap.kbPolicy, usage.KBDailyTokens, usage.KBMonthlyTokens, usage.KBDailyCost, usage.KBMonthlyCost, dayStart, monthStart),
			TTL:                      ttl,
			Now:                      now,
		})
		cancel()
		if tryErr != nil {
			r.noteBudgetStoreFailure(now, "try_reserve")
			if reservedTenant {
				r.rollbackTenantStoreReservation(ctx, store, tenantID, kbID, reqID)
			}
			slog.Warn("budget_reservation_store_atomic_fallback", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", tryErr)
			return nil, nil, false
		}
		r.noteBudgetStoreSuccess()
		if !res.Admitted {
			if reservedTenant {
				r.rollbackTenantStoreReservation(ctx, store, tenantID, kbID, reqID)
			}
			dailyPendTok, dailyPendCost := res.PendingTokens, res.PendingCost
			monthlyPendTok, monthlyPendCost := res.PendingTokens, res.PendingCost
			if res.HasWindowPending {
				dailyPendTok, dailyPendCost = res.DailyPendingTokens, res.DailyPendingCost
				monthlyPendTok, monthlyPendCost = res.MonthlyPendingTokens, res.MonthlyPendingCost
			}
			_, scopeAlerts := evaluatePolicyWithWindowPending(*snap.kbPolicy, usage.KBDailyTokens, usage.KBMonthlyTokens, usage.KBDailyCost, usage.KBMonthlyCost, dailyPendTok, dailyPendCost, monthlyPendTok, monthlyPendCost)
			alerts = append(alerts, scopeAlerts...)
			blockedAlert = selectAtomicBlockedAlert(scopeAlerts, res.DeniedWindow)
			if blockedAlert == nil {
				blockedAlert = synthesizeAtomicDeniedAlert("knowledge_base", kbID, *snap.kbPolicy, usage.KBDailyTokens, usage.KBMonthlyTokens, usage.KBDailyCost, usage.KBMonthlyCost, dailyPendTok, dailyPendCost, monthlyPendTok, monthlyPendCost, res.DeniedWindow)
				alerts = append(alerts, *blockedAlert)
			}
			return alerts, blockedAlert, true
		}
	}

	alerts = append(alerts, collectDBWarningAlerts(snap)...)
	return alerts, nil, true
}

// RecordUsage persists one model invocation's tokens and estimated USD cost,
// updates Prometheus token counters, and emits immediate budget warnings if a
// threshold was just crossed.
func (r *Registry) RecordUsage(ctx context.Context, input UsageRecordInput) error {
	tenantID := strings.TrimSpace(input.TenantID)
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	reqID := strings.TrimSpace(input.RequestID)
	modelName := strings.TrimSpace(input.Model)
	if tenantID == "" {
		return nil
	}
	if modelName == "" {
		// Never leak an active in-flight reservation when a caller omits Model.
		if !input.KeepReservation && reqID != "" {
			r.ReleaseBudgetReservation(ctx, tenantID, kbID, reqID)
		}
		return nil
	}
	promptTokens := input.PromptTokens
	if promptTokens < 0 {
		promptTokens = 0
	}
	completionTokens := input.CompletionTokens
	if completionTokens < 0 {
		completionTokens = 0
	}
	totalTokens := promptTokens + completionTokens
	operation := strings.TrimSpace(input.Operation)
	if operation == "" {
		operation = "chat"
	}

	if r.metrics != nil {
		r.addCounter("model_tokens_total", int64(promptTokens), metrics.Labels("operation", operation, "direction", "prompt"))
		r.addCounter("model_tokens_total", int64(completionTokens), metrics.Labels("operation", operation, "direction", "completion"))
	}

	if r.db == nil || !r.hasTable(r.db, &models.ModelUsageEvent{}, "model_usage_events") {
		if !input.KeepReservation && reqID != "" {
			r.ReleaseBudgetReservation(ctx, tenantID, kbID, reqID)
		}
		return nil
	}
	createdAt := input.CreatedAt
	if createdAt.IsZero() {
		createdAt = r.now().UTC()
	}

	providerName := strings.TrimSpace(input.Provider)
	var inputCost, outputCost float64
	if entry, ok := r.models[modelName]; ok {
		if providerName == "" {
			providerName = entry.Provider
		}
		inputCost = entry.InputCostPerMillionUSD
		outputCost = entry.OutputCostPerMillionUSD
	}
	if (inputCost == 0 && outputCost == 0 || providerName == "") && r.hasTable(r.db, &models.ModelCatalogEntry{}, "model_catalog_entries") {
		_ = tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
			var entry models.ModelCatalogEntry
			if err := tenantdb.MustScoped(tx, tenantID).
				Select("provider_id", "input_cost_per_million_usd", "output_cost_per_million_usd").
				Where("model = ?", modelName).
				Take(&entry).Error; err == nil {
				if inputCost == 0 && outputCost == 0 {
					inputCost = entry.InputCostPerMillionUSD
					outputCost = entry.OutputCostPerMillionUSD
				}
				if providerName == "" && entry.ProviderID != "" {
					var provider models.ModelProvider
					if pErr := tenantdb.MustScoped(tx, tenantID).
						Select("name").
						Where("id = ?", entry.ProviderID).
						Take(&provider).Error; pErr == nil {
						providerName = provider.Name
					}
				}
			}
			return nil
		})
	}
	estimatedCost := estimateCostUSD(promptTokens, completionTokens, inputCost, outputCost)
	if inputCost == 0 && outputCost == 0 && totalTokens > 0 && r.hasTable(r.db, &models.ModelBudgetPolicy{}, "model_budget_policies") {
		r.warnIfUnpricedUnderCostBudget(ctx, tenantID, strings.TrimSpace(input.KnowledgeBaseID), modelName, operation, totalTokens)
	}

	row := models.ModelUsageEvent{
		TenantID:         tenantID,
		KnowledgeBaseID:  strings.TrimSpace(input.KnowledgeBaseID),
		Operation:        operation,
		Model:            modelName,
		Provider:         providerName,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      totalTokens,
		EstimatedCostUSD: estimatedCost,
		FallbackUsed:     input.FallbackUsed,
		PrimaryModel:     strings.TrimSpace(input.PrimaryModel),
		RequestID:        strings.TrimSpace(input.RequestID),
		CreatedAt:        createdAt,
	}
	store := r.activeBudgetStore()
	now := r.now().UTC()
	var insertErr error
	if store == nil {
		// In-process mode: keep DB insert + local reservation release atomic
		// under the tenant mutex so concurrent checks cannot observe a gap.
		lock := r.budgetLock(tenantID)
		lock.Lock()
		insertErr = tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
			return tx.Create(&row).Error
		})
		if insertErr == nil && !input.KeepReservation {
			r.releaseLocalBudgetReservation(tenantID, row.KnowledgeBaseID, row.RequestID, now)
		}
		lock.Unlock()
	} else {
		insertErr = tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
			return tx.Create(&row).Error
		})
		if insertErr == nil {
			if !input.KeepReservation {
				r.releaseLocalBudgetReservation(tenantID, row.KnowledgeBaseID, row.RequestID, now)
			}
			r.commitOrReleaseStoreBudget(ctx, store, tenantID, row.KnowledgeBaseID, row.RequestID, int64(row.ID), int64(totalTokens), estimatedCost, input.KeepReservation, row.CreatedAt, now)
		}
	}
	if insertErr != nil {
		return fmt.Errorf("record model usage: %w", insertErr)
	}

	// Best-effort post-write warning evaluation so the very first request that
	// crosses a warning threshold immediately emits an alert metric & audit row,
	// while skipping SQL usage aggregation when no unwarned warning policy applies.
	r.evaluatePostWriteWarnings(ctx, tenantID, row.KnowledgeBaseID, operation, row.RequestID, input.ActorID)
	return nil
}

func (r *Registry) warnIfUnpricedUnderCostBudget(ctx context.Context, tenantID, kbID, modelName, operation string, totalTokens int) {
	if !r.hasCostBudgetPolicy(ctx, tenantID, kbID, r.now().UTC()) {
		return
	}
	if r.metrics != nil {
		r.metrics.Inc("model_usage_unpriced_total", metrics.Labels("operation", operation, "model", modelName))
	}
	slog.Warn("model_usage_unpriced_under_cost_budget",
		"tenant_id", tenantID,
		"knowledge_base_id", kbID,
		"model", modelName,
		"operation", operation,
		"total_tokens", totalTokens,
		"hint", "configure input/output cost per million USD in model catalog so cost budget policies track spend accurately",
	)
}

func (r *Registry) hasCostBudgetPolicy(ctx context.Context, tenantID, kbID string, now time.Time) bool {
	tenantFlags, kbFlags, ok := r.loadBudgetPolicyFlags(ctx, tenantID, kbID, now)
	if !ok {
		return false
	}
	return tenantFlags.hasCostPolicy || kbFlags.hasCostPolicy
}

func (r *Registry) loadBudgetPolicyFlags(ctx context.Context, tenantID, kbID string, now time.Time) (tenantFlags, kbFlags budgetPolicyFlags, ok bool) {
	if r.db == nil || !r.hasTable(r.db, &models.ModelBudgetPolicy{}, "model_budget_policies") {
		return budgetPolicyFlags{}, budgetPolicyFlags{}, true
	}
	tenantKey := budgetReservationKey(tenantID, "")
	kbKey := ""
	if kbID != "" {
		kbKey = budgetReservationKey(tenantID, kbID)
	}
	ttl := costBudgetPolicyCacheTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	r.mu.Lock()
	tEntry, tHit := r.budgetPolicyFlagsCache[tenantKey]
	tFresh := tHit && now.Sub(tEntry.checkedAt) < ttl
	kFresh := kbKey == ""
	var kEntry budgetPolicyFlagsCacheEntry
	if kbKey != "" {
		var kHit bool
		kEntry, kHit = r.budgetPolicyFlagsCache[kbKey]
		kFresh = kHit && now.Sub(kEntry.checkedAt) < ttl
	}
	r.mu.Unlock()
	if tFresh && kFresh {
		return tEntry.flags, kEntry.flags, true
	}

	scopes := []string{""}
	if kbID != "" {
		scopes = append(scopes, kbID)
	}
	var policies []models.ModelBudgetPolicy
	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		return tenantdb.MustScoped(tx, tenantID).
			Select("knowledge_base_id", "daily_token_limit", "monthly_token_limit", "daily_cost_warn_usd", "daily_cost_limit_usd", "monthly_cost_warn_usd", "monthly_cost_limit_usd").
			Where("enabled = ? AND knowledge_base_id IN ?", true, scopes).
			Find(&policies).Error
	})
	if err != nil {
		return budgetPolicyFlags{}, budgetPolicyFlags{}, false
	}

	for _, p := range policies {
		flags := budgetPolicyFlags{
			hasCostPolicy: p.DailyCostLimitUSD > 0 || p.MonthlyCostLimitUSD > 0 || p.DailyCostWarnUSD > 0 || p.MonthlyCostWarnUSD > 0,
			hasHardCap:    hasHardLimit(p),
		}
		if p.KnowledgeBaseID == "" {
			tenantFlags.hasCostPolicy = tenantFlags.hasCostPolicy || flags.hasCostPolicy
			tenantFlags.hasHardCap = tenantFlags.hasHardCap || flags.hasHardCap
		} else if p.KnowledgeBaseID == kbID {
			kbFlags.hasCostPolicy = kbFlags.hasCostPolicy || flags.hasCostPolicy
			kbFlags.hasHardCap = kbFlags.hasHardCap || flags.hasHardCap
		}
	}

	r.mu.Lock()
	if r.budgetPolicyFlagsCache == nil {
		r.budgetPolicyFlagsCache = make(map[string]budgetPolicyFlagsCacheEntry)
	}
	limit := maxCostBudgetPolicyCacheEntries
	put := func(key string, flags budgetPolicyFlags) {
		if limit > 0 && len(r.budgetPolicyFlagsCache) >= limit {
			if _, exists := r.budgetPolicyFlagsCache[key]; !exists {
				r.evictBudgetPolicyFlagsCacheLocked(now, ttl, limit)
			}
		}
		r.budgetPolicyFlagsCache[key] = budgetPolicyFlagsCacheEntry{
			flags:     flags,
			checkedAt: now,
		}
	}
	put(tenantKey, tenantFlags)
	if kbKey != "" {
		put(kbKey, kbFlags)
	}
	r.mu.Unlock()
	return tenantFlags, kbFlags, true
}

func (r *Registry) evictBudgetPolicyFlagsCacheLocked(now time.Time, ttl time.Duration, limit int) {
	for k, entry := range r.budgetPolicyFlagsCache {
		if now.Sub(entry.checkedAt) >= ttl {
			delete(r.budgetPolicyFlagsCache, k)
		}
	}
	if len(r.budgetPolicyFlagsCache) < limit {
		return
	}
	type item struct {
		key string
		at  time.Time
	}
	items := make([]item, 0, len(r.budgetPolicyFlagsCache))
	for k, entry := range r.budgetPolicyFlagsCache {
		items = append(items, item{key: k, at: entry.checkedAt})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].at.Equal(items[j].at) {
			return items[i].at.Before(items[j].at)
		}
		return items[i].key < items[j].key
	})
	keep := limit / 2
	evictCount := len(items) - keep
	for i := 0; i < evictCount && i < len(items); i++ {
		delete(r.budgetPolicyFlagsCache, items[i].key)
	}
}

func (r *Registry) invalidateBudgetPolicyFlagsCache(tenantID string) {
	prefix := strings.TrimSpace(tenantID) + "\x00"
	r.mu.Lock()
	for k := range r.budgetPolicyFlagsCache {
		if strings.HasPrefix(k, prefix) {
			delete(r.budgetPolicyFlagsCache, k)
		}
	}
	r.mu.Unlock()
}

func (r *Registry) evaluatePostWriteWarnings(ctx context.Context, tenantID, kbID, operation, requestID, actorID string) {
	if r.db == nil || !r.hasTable(r.db, &models.ModelBudgetPolicy{}, "model_budget_policies") {
		return
	}
	now := r.now().UTC()
	alerts, _, _, _, err := r.evaluateScopedBudgets(ctx, tenantID, kbID, now, true)
	if err != nil || len(alerts) == 0 {
		return
	}
	for _, alert := range alerts {
		if alert.Level != BudgetStatusWarning {
			continue
		}
		if r.markBudgetWarned(tenantID, alert, now) {
			if r.metrics != nil {
				r.metrics.Inc("model_budget_warnings_total", metrics.Labels(
					"scope", alert.Scope,
					"window", alert.Window,
					"metric", alert.Metric,
				))
			}
			r.recordBudgetAudit(ctx, tenantID, actorID, requestID, AuditActionModelBudgetWarning, true, alert, operation)
		}
	}
}

// UsageSummary builds the tenant's daily, monthly and rolling-window token and
// estimated USD cost breakdown across knowledge bases, models, and budget policies.
// All aggregations run in SQL via conditional SUMs so memory stays O(#KBs + #models)
// regardless of how many usage events exist in the window.
func (r *Registry) UsageSummary(ctx context.Context, tenantID, knowledgeBaseID string, days int) (ModelUsageSummaryReport, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	report := ModelUsageSummaryReport{
		WindowDays:      days,
		ByKnowledgeBase: []KnowledgeBaseUsageSummary{},
		ByModel:         []ModelUsageSummary{},
		BudgetStatuses:  []BudgetScopeStatus{},
	}
	if r.db == nil || !r.hasTable(r.db, &models.ModelUsageEvent{}, "model_usage_events") {
		return report, nil
	}

	now := r.now().UTC()
	dayStart, monthStart := utcWindowStarts(now)
	windowStart := now.Add(-time.Duration(days) * 24 * time.Hour)
	earliest := windowStart
	if monthStart.Before(earliest) {
		earliest = monthStart
	}
	if dayStart.Before(earliest) {
		earliest = dayStart
	}
	filterKB := strings.TrimSpace(knowledgeBaseID)

	type kbAggRow struct {
		KnowledgeBaseID        string  `gorm:"column:knowledge_base_id"`
		DailyPromptTokens      int64   `gorm:"column:daily_prompt_tokens"`
		DailyCompletionTokens  int64   `gorm:"column:daily_completion_tokens"`
		DailyTokens            int64   `gorm:"column:daily_tokens"`
		DailyCostUSD           float64 `gorm:"column:daily_cost_usd"`
		DailyRequests          int64   `gorm:"column:daily_requests"`
		DailyFallbacks         int64   `gorm:"column:daily_fallbacks"`
		MonthlyPromptTokens    int64   `gorm:"column:monthly_prompt_tokens"`
		MonthlyCompletionToks  int64   `gorm:"column:monthly_completion_tokens"`
		MonthlyTokens          int64   `gorm:"column:monthly_tokens"`
		MonthlyCostUSD         float64 `gorm:"column:monthly_cost_usd"`
		MonthlyRequests        int64   `gorm:"column:monthly_requests"`
		MonthlyFallbacks       int64   `gorm:"column:monthly_fallbacks"`
		WindowPromptTokens     int64   `gorm:"column:window_prompt_tokens"`
		WindowCompletionTokens int64   `gorm:"column:window_completion_tokens"`
		WindowTokens           int64   `gorm:"column:window_tokens"`
		WindowCostUSD          float64 `gorm:"column:window_cost_usd"`
		WindowRequests         int64   `gorm:"column:window_requests"`
		WindowFallbacks        int64   `gorm:"column:window_fallbacks"`
	}
	type modelAggRow struct {
		Model          string  `gorm:"column:model"`
		Provider       string  `gorm:"column:provider"`
		Operation      string  `gorm:"column:operation"`
		DailyTokens    int64   `gorm:"column:daily_tokens"`
		MonthlyTokens  int64   `gorm:"column:monthly_tokens"`
		WindowTokens   int64   `gorm:"column:window_tokens"`
		DailyCostUSD   float64 `gorm:"column:daily_cost_usd"`
		MonthlyCostUSD float64 `gorm:"column:monthly_cost_usd"`
		WindowCostUSD  float64 `gorm:"column:window_cost_usd"`
		RequestCount   int64   `gorm:"column:request_count"`
		FallbackCount  int64   `gorm:"column:fallback_count"`
	}

	var kbRows []kbAggRow
	var modelRows []modelAggRow
	var policies []models.ModelBudgetPolicy
	var kbNames map[string]string
	var tenantUsage dualScopeUsage
	var loadedTenantUsage bool

	err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		kbQ := tenantdb.MustScoped(tx, tenantID).
			Table("model_usage_events").
			Select(
				`knowledge_base_id,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN prompt_tokens ELSE 0 END), 0) AS daily_prompt_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN completion_tokens ELSE 0 END), 0) AS daily_completion_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS daily_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS daily_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS daily_requests,
				 COALESCE(SUM(CASE WHEN created_at >= ? AND fallback_used = ? THEN 1 ELSE 0 END), 0) AS daily_fallbacks,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN prompt_tokens ELSE 0 END), 0) AS monthly_prompt_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN completion_tokens ELSE 0 END), 0) AS monthly_completion_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS monthly_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS monthly_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS monthly_requests,
				 COALESCE(SUM(CASE WHEN created_at >= ? AND fallback_used = ? THEN 1 ELSE 0 END), 0) AS monthly_fallbacks,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN prompt_tokens ELSE 0 END), 0) AS window_prompt_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN completion_tokens ELSE 0 END), 0) AS window_completion_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS window_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS window_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS window_requests,
				 COALESCE(SUM(CASE WHEN created_at >= ? AND fallback_used = ? THEN 1 ELSE 0 END), 0) AS window_fallbacks`,
				dayStart, dayStart, dayStart, dayStart, dayStart, dayStart, true,
				monthStart, monthStart, monthStart, monthStart, monthStart, monthStart, true,
				windowStart, windowStart, windowStart, windowStart, windowStart, windowStart, true,
			).
			Where("created_at >= ?", earliest)
		if filterKB != "" {
			kbQ = kbQ.Where("knowledge_base_id = ?", filterKB)
		}
		if err := kbQ.Group("knowledge_base_id").Scan(&kbRows).Error; err != nil {
			return fmt.Errorf("aggregate model usage by knowledge base: %w", err)
		}

		modelQ := tenantdb.MustScoped(tx, tenantID).
			Table("model_usage_events").
			Select(
				`model, provider, operation,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS daily_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS monthly_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS window_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS daily_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS monthly_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS window_cost_usd,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS request_count,
				 COALESCE(SUM(CASE WHEN created_at >= ? AND fallback_used = ? THEN 1 ELSE 0 END), 0) AS fallback_count`,
				dayStart, monthStart, windowStart,
				dayStart, monthStart, windowStart,
				windowStart, windowStart, true,
			).
			Where("created_at >= ?", earliest)
		if filterKB != "" {
			modelQ = modelQ.Where("knowledge_base_id = ?", filterKB)
		}
		if err := modelQ.Group("model, provider, operation").Scan(&modelRows).Error; err != nil {
			return fmt.Errorf("aggregate model usage by model: %w", err)
		}

		if r.hasTable(tx, &models.ModelBudgetPolicy{}, "model_budget_policies") {
			pq := tenantdb.MustScoped(tx, tenantID).Model(&models.ModelBudgetPolicy{})
			if filterKB != "" {
				pq = pq.Where("knowledge_base_id IN ?", []string{"", filterKB})
			}
			if err := pq.Order("knowledge_base_id ASC, created_at ASC").Find(&policies).Error; err != nil {
				return fmt.Errorf("load budget policies: %w", err)
			}
		}
		if filterKB != "" {
			for _, p := range policies {
				if p.KnowledgeBaseID == "" {
					usage, err := sumPolicyUsage(tx, tenantID, "", dayStart, monthStart, true, false, true)
					if err != nil {
						return err
					}
					tenantUsage = usage
					loadedTenantUsage = true
					break
				}
			}
		}
		var err error
		kbNames, err = r.loadKnowledgeBaseNames(tx, tenantID)
		return err
	})
	if err != nil {
		return ModelUsageSummaryReport{}, err
	}

	kbMap := make(map[string]KnowledgeBaseUsageSummary, len(kbRows))
	report.ByKnowledgeBase = make([]KnowledgeBaseUsageSummary, 0, len(kbRows))
	for _, row := range kbRows {
		report.Today.PromptTokens += row.DailyPromptTokens
		report.Today.CompletionTokens += row.DailyCompletionTokens
		report.Today.TotalTokens += row.DailyTokens
		report.Today.EstimatedCostUSD += row.DailyCostUSD
		report.Today.RequestCount += row.DailyRequests
		report.Today.FallbackCount += row.DailyFallbacks

		report.Month.PromptTokens += row.MonthlyPromptTokens
		report.Month.CompletionTokens += row.MonthlyCompletionToks
		report.Month.TotalTokens += row.MonthlyTokens
		report.Month.EstimatedCostUSD += row.MonthlyCostUSD
		report.Month.RequestCount += row.MonthlyRequests
		report.Month.FallbackCount += row.MonthlyFallbacks

		report.Window.PromptTokens += row.WindowPromptTokens
		report.Window.CompletionTokens += row.WindowCompletionTokens
		report.Window.TotalTokens += row.WindowTokens
		report.Window.EstimatedCostUSD += row.WindowCostUSD
		report.Window.RequestCount += row.WindowRequests
		report.Window.FallbackCount += row.WindowFallbacks

		entry := KnowledgeBaseUsageSummary{
			KnowledgeBaseID:   row.KnowledgeBaseID,
			KnowledgeBaseName: kbNames[row.KnowledgeBaseID],
			DailyTokens:       row.DailyTokens,
			MonthlyTokens:     row.MonthlyTokens,
			WindowTokens:      row.WindowTokens,
			DailyCostUSD:      roundUSD(row.DailyCostUSD),
			MonthlyCostUSD:    roundUSD(row.MonthlyCostUSD),
			WindowCostUSD:     roundUSD(row.WindowCostUSD),
			RequestCount:      row.WindowRequests,
			FallbackCount:     row.WindowFallbacks,
		}
		kbMap[row.KnowledgeBaseID] = entry
		report.ByKnowledgeBase = append(report.ByKnowledgeBase, entry)
	}
	report.Today.EstimatedCostUSD = roundUSD(report.Today.EstimatedCostUSD)
	report.Month.EstimatedCostUSD = roundUSD(report.Month.EstimatedCostUSD)
	report.Window.EstimatedCostUSD = roundUSD(report.Window.EstimatedCostUSD)

	sort.Slice(report.ByKnowledgeBase, func(i, j int) bool {
		if report.ByKnowledgeBase[i].WindowTokens != report.ByKnowledgeBase[j].WindowTokens {
			return report.ByKnowledgeBase[i].WindowTokens > report.ByKnowledgeBase[j].WindowTokens
		}
		return report.ByKnowledgeBase[i].KnowledgeBaseID < report.ByKnowledgeBase[j].KnowledgeBaseID
	})

	report.ByModel = make([]ModelUsageSummary, 0, len(modelRows))
	for _, row := range modelRows {
		report.ByModel = append(report.ByModel, ModelUsageSummary{
			Model:          row.Model,
			Provider:       row.Provider,
			Operation:      row.Operation,
			DailyTokens:    row.DailyTokens,
			MonthlyTokens:  row.MonthlyTokens,
			WindowTokens:   row.WindowTokens,
			DailyCostUSD:   roundUSD(row.DailyCostUSD),
			MonthlyCostUSD: roundUSD(row.MonthlyCostUSD),
			WindowCostUSD:  roundUSD(row.WindowCostUSD),
			RequestCount:   row.RequestCount,
			FallbackCount:  row.FallbackCount,
		})
	}
	sort.Slice(report.ByModel, func(i, j int) bool {
		if report.ByModel[i].WindowTokens != report.ByModel[j].WindowTokens {
			return report.ByModel[i].WindowTokens > report.ByModel[j].WindowTokens
		}
		if report.ByModel[i].Model != report.ByModel[j].Model {
			return report.ByModel[i].Model < report.ByModel[j].Model
		}
		return report.ByModel[i].Operation < report.ByModel[j].Operation
	})

	tenantDailyTokens, tenantMonthlyTokens := report.Today.TotalTokens, report.Month.TotalTokens
	tenantDailyCost, tenantMonthlyCost := report.Today.EstimatedCostUSD, report.Month.EstimatedCostUSD
	if loadedTenantUsage {
		tenantDailyTokens, tenantMonthlyTokens = tenantUsage.TenantDailyTokens, tenantUsage.TenantMonthlyTokens
		tenantDailyCost, tenantMonthlyCost = tenantUsage.TenantDailyCost, tenantUsage.TenantMonthlyCost
	}

	report.BudgetStatuses = make([]BudgetScopeStatus, 0, len(policies))
	for _, policy := range policies {
		var dTokens, mTokens int64
		var dCost, mCost float64
		if policy.KnowledgeBaseID == "" {
			dTokens, mTokens = tenantDailyTokens, tenantMonthlyTokens
			dCost, mCost = tenantDailyCost, tenantMonthlyCost
		} else if kbEntry, ok := kbMap[policy.KnowledgeBaseID]; ok {
			dTokens, mTokens = kbEntry.DailyTokens, kbEntry.MonthlyTokens
			dCost, mCost = kbEntry.DailyCostUSD, kbEntry.MonthlyCostUSD
		}
		status := BudgetStatusOK
		var alerts []BudgetAlert
		if policy.Enabled {
			status, alerts = evaluatePolicy(policy, dTokens, mTokens, dCost, mCost)
		}
		if alerts == nil {
			alerts = []BudgetAlert{}
		}
		report.BudgetStatuses = append(report.BudgetStatuses, BudgetScopeStatus{
			Policy:         budgetPolicyView(policy, kbNames[policy.KnowledgeBaseID]),
			DailyTokens:    dTokens,
			MonthlyTokens:  mTokens,
			DailyCostUSD:   roundUSD(dCost),
			MonthlyCostUSD: roundUSD(mCost),
			Status:         status,
			Alerts:         alerts,
		})
	}
	return report, nil
}

// PurgeUsageEvents deletes at most one bounded batch of expired model usage rows
// across all tenants during worker retention maintenance.
func (r *Registry) PurgeUsageEvents(ctx context.Context, before time.Time, limit int) (int64, error) {
	if r.db == nil || before.IsZero() || !r.hasTable(r.db, &models.ModelUsageEvent{}, "model_usage_events") {
		return 0, nil
	}
	if limit <= 0 {
		limit = 1000
	}
	result := tenantdb.Unscoped(r.maintDB().WithContext(ctx), "retention: purge expired model usage events across tenants").Exec(`
		DELETE FROM model_usage_events
		WHERE id IN (
			SELECT id FROM model_usage_events WHERE created_at < ? ORDER BY created_at, id LIMIT ?
		)`, before, limit)
	if result.Error != nil {
		return 0, fmt.Errorf("purge model usage events: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (r *Registry) addCounter(name string, value int64, labels map[string]string) {
	if value <= 0 || r.metrics == nil {
		return
	}
	if adder, ok := r.metrics.(metrics.Adder); ok {
		adder.Add(name, value, labels)
		return
	}
	r.metrics.Inc(name, labels)
}

func budgetWarnKey(tenantID, scope, kbID, window, metric string, now time.Time) string {
	period := now.UTC().Format("2006-01-02")
	if window == "monthly" {
		period = now.UTC().Format("2006-01")
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", tenantID, scope, kbID, window, metric, period)
}

func (r *Registry) isBudgetWarned(tenantID, scope, kbID, window, metric string, now time.Time) bool {
	key := budgetWarnKey(tenantID, scope, kbID, window, metric, now)
	r.mu.Lock()
	_, exists := r.warnedBudgets[key]
	r.mu.Unlock()
	return exists
}

func (r *Registry) hasUnwarnedWarningThreshold(tenantID string, policy models.ModelBudgetPolicy, now time.Time) bool {
	scope := "tenant"
	if policy.KnowledgeBaseID != "" {
		scope = "knowledge_base"
	}
	if policy.DailyTokenWarn > 0 && !r.isBudgetWarned(tenantID, scope, policy.KnowledgeBaseID, "daily", "tokens", now) {
		return true
	}
	if policy.MonthlyTokenWarn > 0 && !r.isBudgetWarned(tenantID, scope, policy.KnowledgeBaseID, "monthly", "tokens", now) {
		return true
	}
	if policy.DailyCostWarnUSD > 0 && !r.isBudgetWarned(tenantID, scope, policy.KnowledgeBaseID, "daily", "cost", now) {
		return true
	}
	if policy.MonthlyCostWarnUSD > 0 && !r.isBudgetWarned(tenantID, scope, policy.KnowledgeBaseID, "monthly", "cost", now) {
		return true
	}
	return false
}

func (r *Registry) markBudgetWarned(tenantID string, alert BudgetAlert, now time.Time) bool {
	key := budgetWarnKey(tenantID, alert.Scope, alert.KnowledgeBaseID, alert.Window, alert.Metric, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warnedBudgets == nil {
		r.warnedBudgets = make(map[string]time.Time)
	}
	if _, exists := r.warnedBudgets[key]; exists {
		return false
	}
	limit := maxWarnedBudgetEntries
	if limit > 0 && len(r.warnedBudgets) >= limit {
		r.evictWarnedBudgetsLocked(limit)
	}
	r.warnedBudgets[key] = now
	return true
}

// evictWarnedBudgetsLocked prunes the oldest half of warnedBudgets so recent
// warning deduplication state survives capacity pressure instead of wiping all
// entries at once. Caller must hold r.mu.
func (r *Registry) evictWarnedBudgetsLocked(limit int) {
	type entry struct {
		key string
		at  time.Time
	}
	items := make([]entry, 0, len(r.warnedBudgets))
	for k, at := range r.warnedBudgets {
		items = append(items, entry{key: k, at: at})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].at.Equal(items[j].at) {
			return items[i].at.Before(items[j].at)
		}
		return items[i].key < items[j].key
	})
	keep := limit / 2
	if keep < 0 {
		keep = 0
	}
	evictCount := len(items) - keep
	for i := 0; i < evictCount && i < len(items); i++ {
		delete(r.warnedBudgets, items[i].key)
	}
}

func (r *Registry) budgetLock(tenantID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(tenantID))
	return &r.budgetLocks[h.Sum32()%budgetLockShards]
}

func budgetReservationKey(tenantID, kbID string) string {
	return tenantID + "\x00" + kbID
}

func (r *Registry) pendingBudgetUsage(ctx context.Context, tenantID, kbID string, now time.Time) (int64, float64) {
	if store := r.activeBudgetStore(); store != nil && !r.budgetStoreInBackoff(now) {
		sCtx, cancel := budgetStoreCallContext(ctx)
		tokens, cost, err := store.PendingUsage(sCtx, tenantID, kbID, now)
		cancel()
		if err == nil {
			r.noteBudgetStoreSuccess()
			return tokens, cost
		}
		r.noteBudgetStoreFailure(now, "pending_usage")
		slog.Warn("budget_reservation_store_pending_fallback", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", err)
	}
	return r.localPendingBudgetUsage(tenantID, kbID, "", now)
}

// excludingPendingUsageStore is an optional extension on BudgetReservationStore
// enabling non-atomic stores to exclude the caller's own in-flight requestID
// during multi-turn budget re-checks (matching atomic Lua idempotency).
type excludingPendingUsageStore interface {
	PendingUsageExcluding(ctx context.Context, tenantID, kbID, excludeRequestID string, now time.Time) (int64, float64, error)
}

func pendingUsageFromStore(ctx context.Context, store BudgetReservationStore, tenantID, kbID, excludeRequestID string, now time.Time) (int64, float64, error) {
	if excludeRequestID != "" {
		if ex, ok := store.(excludingPendingUsageStore); ok {
			return ex.PendingUsageExcluding(ctx, tenantID, kbID, excludeRequestID, now)
		}
	}
	return store.PendingUsage(ctx, tenantID, kbID, now)
}

func (r *Registry) localPendingBudgetUsage(tenantID, kbID, excludeRequestID string, now time.Time) (int64, float64) {
	key := budgetReservationKey(tenantID, kbID)
	excludeReq := strings.TrimSpace(excludeRequestID)
	r.mu.Lock()
	defer r.mu.Unlock()
	entries := r.budgetReservations[key]
	if len(entries) == 0 {
		return 0, 0
	}
	active := entries[:0]
	var tokens int64
	var cost float64
	for _, entry := range entries {
		if !entry.expiresAt.After(now) {
			continue
		}
		active = append(active, entry)
		if excludeReq != "" && entry.requestID == excludeReq {
			continue
		}
		tokens += entry.tokens
		cost += entry.costUSD
	}
	if len(active) == 0 {
		delete(r.budgetReservations, key)
	} else {
		r.budgetReservations[key] = active
	}
	return tokens, roundUSD(cost)
}

func (r *Registry) reserveLocalBudget(tenantID, kbID, operation, requestID string, ttl time.Duration, now time.Time, tenantRes, kbRes scopeReservationAmount) {
	if ttl <= 0 {
		ttl = budgetReservationTTL
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return
	}
	op := strings.TrimSpace(operation)
	expiresAt := now.Add(ttl)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.budgetReservations == nil {
		r.budgetReservations = make(map[string][]budgetReservation)
	}
	if len(r.budgetReservations) >= maxBudgetReservationKeys {
		for k, list := range r.budgetReservations {
			filtered := list[:0]
			for _, item := range list {
				if item.expiresAt.After(now) {
					filtered = append(filtered, item)
				}
			}
			if len(filtered) == 0 {
				delete(r.budgetReservations, k)
			} else {
				r.budgetReservations[k] = filtered
			}
		}
	}
	upsertScope := func(scopeKB string, amt scopeReservationAmount) {
		key := budgetReservationKey(tenantID, scopeKB)
		next := budgetReservation{
			requestID: reqID,
			operation: op,
			tokens:    amt.tokens,
			costUSD:   amt.costUSD,
			expiresAt: expiresAt,
		}
		list := r.budgetReservations[key]
		for i := range list {
			if list[i].requestID == reqID {
				list[i] = next
				return
			}
		}
		r.budgetReservations[key] = append(r.budgetReservations[key], next)
	}
	if tenantRes.active() {
		upsertScope("", tenantRes)
	}
	if kbRes.active() && kbID != "" {
		upsertScope(kbID, kbRes)
	}
}

func (r *Registry) commitOrReleaseStoreBudget(
	ctx context.Context,
	store BudgetReservationStore,
	tenantID, kbID, requestID string,
	eventID, tokens int64,
	costUSD float64,
	keepReservation bool,
	eventCreatedAt time.Time,
	now time.Time,
) {
	if store == nil {
		return
	}
	reqID := strings.TrimSpace(requestID)
	tenantFlags, kbFlags, flagsLoaded := r.loadBudgetPolicyFlags(ctx, tenantID, kbID, now)
	if r.budgetStoreInBackoff(now) {
		if r.metrics != nil {
			r.metrics.Inc("model_budget_store_fallback_total", metrics.Labels("operation", "commit_backoff"))
		}
		return
	}
	releaseOneScope := func(scopeKB, scopeLabel string) {
		if keepReservation || reqID == "" || r.budgetStoreInBackoff(now) {
			return
		}
		sCtx, cancel := budgetStoreCallContext(ctx)
		err := store.Release(sCtx, tenantID, scopeKB, reqID)
		cancel()
		if err != nil {
			r.noteBudgetStoreFailure(now, "release")
			slog.Warn("budget_reservation_store_release_failed", "tenant_id", tenantID, "scope", scopeLabel, "knowledge_base_id", scopeKB, "error", err)
		} else {
			r.noteBudgetStoreSuccess()
		}
	}
	if !flagsLoaded {
		// Policy lookup transiently failed: best-effort release of any active
		// reservation without writing new watermark fields.
		if !keepReservation && reqID != "" {
			r.releaseStoreBudgetReservation(ctx, tenantID, kbID, reqID, now)
		}
		return
	}
	if !tenantFlags.hasHardCap && !kbFlags.hasHardCap {
		// Even if our local budgetPolicyFlagsCache says hasHardCap=false, another
		// replica may have added a hard cap and reserved reqID within the 30s
		// cache TTL. Always release reqID (O(1) no-op if absent) so multi-replica
		// reservations can never leak, while skipping unnecessary commit watermarks.
		if !keepReservation && reqID != "" {
			r.releaseStoreBudgetReservation(ctx, tenantID, kbID, reqID, now)
		}
		return
	}
	if atomicStore, ok := store.(AtomicBudgetReservationStore); ok {
		commitOne := func(scopeKB, scopeLabel string) {
			sCtx, cancel := budgetStoreCallContext(ctx)
			err := atomicStore.CommitUsage(sCtx, AtomicCommitRequest{
				TenantID:        tenantID,
				KnowledgeBaseID: scopeKB,
				RequestID:       reqID,
				EventID:         eventID,
				Tokens:          tokens,
				CostUSD:         costUSD,
				KeepReservation: keepReservation,
				CreatedAt:       eventCreatedAt,
				Now:             now,
			})
			cancel()
			if err != nil {
				r.noteBudgetStoreFailure(now, "commit")
				slog.Warn("budget_reservation_store_commit_failed", "tenant_id", tenantID, "scope", scopeLabel, "knowledge_base_id", scopeKB, "error", err)
			} else {
				r.noteBudgetStoreSuccess()
			}
		}
		if tenantFlags.hasHardCap {
			commitOne("", "tenant")
		} else {
			releaseOneScope("", "tenant")
		}
		if kbID != "" && !r.budgetStoreInBackoff(now) {
			if kbFlags.hasHardCap {
				commitOne(kbID, "knowledge_base")
			} else {
				releaseOneScope(kbID, "knowledge_base")
			}
		}
		return
	}
	if !keepReservation && reqID != "" {
		releaseOneScope("", "tenant")
		if kbID != "" && !r.budgetStoreInBackoff(now) {
			releaseOneScope(kbID, "knowledge_base")
		}
	}
}

func (r *Registry) releaseStoreBudgetReservation(ctx context.Context, tenantID, kbID, requestID string, now time.Time) {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return
	}
	store := r.activeBudgetStore()
	if store == nil {
		return
	}
	if r.budgetStoreInBackoff(now) {
		if r.metrics != nil {
			r.metrics.Inc("model_budget_store_fallback_total", metrics.Labels("operation", "release_backoff"))
		}
		return
	}
	sCtx, cancel := budgetStoreCallContext(ctx)
	err := store.Release(sCtx, tenantID, "", reqID)
	cancel()
	if err != nil {
		r.noteBudgetStoreFailure(now, "release")
		slog.Warn("budget_reservation_store_release_failed", "tenant_id", tenantID, "scope", "tenant", "error", err)
		return
	}
	r.noteBudgetStoreSuccess()
	if kbID != "" {
		sCtx, cancel := budgetStoreCallContext(ctx)
		err := store.Release(sCtx, tenantID, kbID, reqID)
		cancel()
		if err != nil {
			r.noteBudgetStoreFailure(now, "release")
			slog.Warn("budget_reservation_store_release_failed", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", err)
		} else {
			r.noteBudgetStoreSuccess()
		}
	}
}

func (r *Registry) releaseLocalBudgetReservation(tenantID, kbID, requestID string, now time.Time) {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	releaseOne := func(scopeKB string) {
		key := budgetReservationKey(tenantID, scopeKB)
		entries := r.budgetReservations[key]
		if len(entries) == 0 {
			return
		}
		active := entries[:0]
		for _, entry := range entries {
			if entry.expiresAt.After(now) {
				active = append(active, entry)
			}
		}
		if len(active) == 0 {
			delete(r.budgetReservations, key)
			return
		}
		// Strictly match the caller's exact requestID. Never fall back to
		// operation-name or index-0 eviction: in multi-round tool calls,
		// round 1 already released requestID, so round 2 must cleanly no-op
		// instead of evicting another concurrent user's reservation.
		removeIdx := -1
		for i, entry := range active {
			if entry.requestID == reqID {
				removeIdx = i
				break
			}
		}
		if removeIdx < 0 {
			r.budgetReservations[key] = active
			return
		}
		active = append(active[:removeIdx], active[removeIdx+1:]...)
		if len(active) == 0 {
			delete(r.budgetReservations, key)
		} else {
			r.budgetReservations[key] = active
		}
	}
	releaseOne("")
	if kbID != "" {
		releaseOne(kbID)
	}
}

func (r *Registry) clearBudgetReservations(ctx context.Context, tenantID, kbID string) {
	key := budgetReservationKey(tenantID, kbID)
	r.mu.Lock()
	delete(r.budgetReservations, key)
	r.mu.Unlock()
	if store := r.activeBudgetStore(); store != nil {
		sCtx, cancel := budgetStoreCallContext(ctx)
		err := store.Clear(sCtx, tenantID, kbID)
		cancel()
		if err != nil {
			slog.Warn("budget_reservation_store_clear_failed", "tenant_id", tenantID, "knowledge_base_id", kbID, "error", err)
		}
	}
}

func (r *Registry) recordBudgetAudit(ctx context.Context, tenantID, actorID, requestID, action string, allowed bool, alert BudgetAlert, operation string) {
	if r.db == nil || !r.hasTable(r.db, &models.AuditLog{}, "audit_logs") {
		return
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "system"
	}
	resourceID := tenantID
	if alert.KnowledgeBaseID != "" {
		resourceID = alert.KnowledgeBaseID
	}
	reason := fmt.Sprintf("scope=%s window=%s metric=%s operation=%s current=%.6g threshold=%.6g",
		alert.Scope, alert.Window, alert.Metric, operation, alert.Current, alert.Threshold)
	_ = tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		return tx.Create(&models.AuditLog{
			TenantID:     tenantID,
			ActorID:      actorID,
			Action:       action,
			ResourceType: AuditResourceModelBudget,
			ResourceID:   resourceID,
			Allowed:      allowed,
			Reason:       reason,
			RequestID:    strings.TrimSpace(requestID),
		}).Error
	})
}

func validateBudgetPolicyInput(input BudgetPolicyInput) error {
	intFields := []struct {
		name  string
		value int64
	}{
		{"daily_token_warn", input.DailyTokenWarn},
		{"daily_token_limit", input.DailyTokenLimit},
		{"monthly_token_warn", input.MonthlyTokenWarn},
		{"monthly_token_limit", input.MonthlyTokenLimit},
	}
	for _, field := range intFields {
		if field.value < 0 {
			return apperror.Invalidf("%s must not be negative", field.name)
		}
	}
	floatFields := []struct {
		name  string
		value float64
	}{
		{"daily_cost_warn_usd", input.DailyCostWarnUSD},
		{"daily_cost_limit_usd", input.DailyCostLimitUSD},
		{"monthly_cost_warn_usd", input.MonthlyCostWarnUSD},
		{"monthly_cost_limit_usd", input.MonthlyCostLimitUSD},
	}
	for _, field := range floatFields {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) || field.value < 0 {
			return apperror.Invalidf("%s must be a non-negative number", field.name)
		}
	}
	if input.DailyTokenWarn > 0 && input.DailyTokenLimit > 0 && input.DailyTokenWarn > input.DailyTokenLimit {
		return apperror.Invalidf("daily_token_warn cannot exceed daily_token_limit")
	}
	if input.MonthlyTokenWarn > 0 && input.MonthlyTokenLimit > 0 && input.MonthlyTokenWarn > input.MonthlyTokenLimit {
		return apperror.Invalidf("monthly_token_warn cannot exceed monthly_token_limit")
	}
	if input.DailyCostWarnUSD > 0 && input.DailyCostLimitUSD > 0 && input.DailyCostWarnUSD > input.DailyCostLimitUSD {
		return apperror.Invalidf("daily_cost_warn_usd cannot exceed daily_cost_limit_usd")
	}
	if input.MonthlyCostWarnUSD > 0 && input.MonthlyCostLimitUSD > 0 && input.MonthlyCostWarnUSD > input.MonthlyCostLimitUSD {
		return apperror.Invalidf("monthly_cost_warn_usd cannot exceed monthly_cost_limit_usd")
	}
	return nil
}

func hasAnyThreshold(policy models.ModelBudgetPolicy) bool {
	return policy.DailyTokenWarn > 0 || policy.DailyTokenLimit > 0 ||
		policy.MonthlyTokenWarn > 0 || policy.MonthlyTokenLimit > 0 ||
		policy.DailyCostWarnUSD > 0 || policy.DailyCostLimitUSD > 0 ||
		policy.MonthlyCostWarnUSD > 0 || policy.MonthlyCostLimitUSD > 0
}

func hasHardLimit(policy models.ModelBudgetPolicy) bool {
	return policy.DailyTokenLimit > 0 || policy.MonthlyTokenLimit > 0 ||
		policy.DailyCostLimitUSD > 0 || policy.MonthlyCostLimitUSD > 0
}

func hasMonthlyThreshold(policy models.ModelBudgetPolicy) bool {
	return policy.MonthlyTokenWarn > 0 || policy.MonthlyTokenLimit > 0 ||
		policy.MonthlyCostWarnUSD > 0 || policy.MonthlyCostLimitUSD > 0
}

func evaluatePolicy(policy models.ModelBudgetPolicy, dailyTokens, monthlyTokens int64, dailyCost, monthlyCost float64) (string, []BudgetAlert) {
	return evaluatePolicyWithPending(policy, dailyTokens, monthlyTokens, dailyCost, monthlyCost, 0, 0)
}

func evaluatePolicyWithPending(policy models.ModelBudgetPolicy, dailyTokens, monthlyTokens int64, dailyCost, monthlyCost float64, pendingTokens int64, pendingCost float64) (string, []BudgetAlert) {
	return evaluatePolicyWithWindowPending(policy, dailyTokens, monthlyTokens, dailyCost, monthlyCost, pendingTokens, pendingCost, pendingTokens, pendingCost)
}

func evaluatePolicyWithWindowPending(policy models.ModelBudgetPolicy, dailyTokens, monthlyTokens int64, dailyCost, monthlyCost float64, dailyPendingTokens int64, dailyPendingCost float64, monthlyPendingTokens int64, monthlyPendingCost float64) (string, []BudgetAlert) {
	scope := "tenant"
	if policy.KnowledgeBaseID != "" {
		scope = "knowledge_base"
	}
	var alerts []BudgetAlert
	status := BudgetStatusOK

	check := func(window, metric string, actual, pending, warn, limit float64) {
		effective := actual + pending
		cmpLimit := limit
		cmpActual := actual
		cmpWarn := warn
		if metric == "cost" {
			effective = roundUSD(effective)
			cmpLimit = roundUSD(limit)
			cmpActual = roundUSD(actual)
			cmpWarn = roundUSD(warn)
		}
		if cmpLimit > 0 && effective >= cmpLimit {
			status = BudgetStatusExceeded
			alerts = append(alerts, BudgetAlert{
				Scope: scope, KnowledgeBaseID: policy.KnowledgeBaseID,
				Window: window, Metric: metric, Level: BudgetStatusExceeded,
				Current: effective, Threshold: cmpLimit,
			})
			return
		}
		if cmpWarn > 0 && cmpActual >= cmpWarn {
			if status == BudgetStatusOK {
				status = BudgetStatusWarning
			}
			alerts = append(alerts, BudgetAlert{
				Scope: scope, KnowledgeBaseID: policy.KnowledgeBaseID,
				Window: window, Metric: metric, Level: BudgetStatusWarning,
				Current: cmpActual, Threshold: cmpWarn,
			})
		}
	}

	check("daily", "tokens", float64(dailyTokens), float64(dailyPendingTokens), float64(policy.DailyTokenWarn), float64(policy.DailyTokenLimit))
	check("monthly", "tokens", float64(monthlyTokens), float64(monthlyPendingTokens), float64(policy.MonthlyTokenWarn), float64(policy.MonthlyTokenLimit))
	check("daily", "cost", roundUSD(dailyCost), roundUSD(dailyPendingCost), policy.DailyCostWarnUSD, policy.DailyCostLimitUSD)
	check("monthly", "cost", roundUSD(monthlyCost), roundUSD(monthlyPendingCost), policy.MonthlyCostWarnUSD, policy.MonthlyCostLimitUSD)
	return status, alerts
}

type dualScopeUsage struct {
	TenantDailyTokens   int64   `gorm:"column:tenant_daily_tokens"`
	TenantDailyCost     float64 `gorm:"column:tenant_daily_cost"`
	TenantMonthlyTokens int64   `gorm:"column:tenant_monthly_tokens"`
	TenantMonthlyCost   float64 `gorm:"column:tenant_monthly_cost"`
	KBDailyTokens       int64   `gorm:"column:kb_daily_tokens"`
	KBDailyCost         float64 `gorm:"column:kb_daily_cost"`
	KBMonthlyTokens     int64   `gorm:"column:kb_monthly_tokens"`
	KBMonthlyCost       float64 `gorm:"column:kb_monthly_cost"`
	TenantMaxEventID    int64   `gorm:"column:tenant_max_event_id"`
	KBMaxEventID        int64   `gorm:"column:kb_max_event_id"`
}

// sumPolicyUsage aggregates daily and (when needMonthly is true) monthly tokens
// + cost plus scope-specific COALESCE(MAX(id), 0) watermarks for the requested
// tenant and/or knowledge-base scope in a single SQL pass. Daily-only policies
// scan only rows since dayStart instead of the whole month.
func sumPolicyUsage(tx *gorm.DB, tenantID, kbID string, dayStart, monthStart time.Time, needTenant, needKB, needMonthly bool) (dualScopeUsage, error) {
	var row dualScopeUsage
	base := tenantdb.MustScoped(tx, tenantID).Table("model_usage_events")
	windowStart := monthStart
	if !needMonthly {
		windowStart = dayStart
	}
	var q *gorm.DB
	switch {
	case !needTenant && needKB:
		if !needMonthly {
			q = base.Select(
				`COALESCE(SUM(total_tokens), 0) AS kb_daily_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS kb_daily_cost,
				 COALESCE(MAX(id), 0) AS kb_max_event_id`,
			).Where("knowledge_base_id = ? AND created_at >= ?", kbID, windowStart)
		} else {
			q = base.Select(
				`COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS kb_daily_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS kb_daily_cost,
				 COALESCE(SUM(total_tokens), 0) AS kb_monthly_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS kb_monthly_cost,
				 COALESCE(MAX(id), 0) AS kb_max_event_id`,
				dayStart, dayStart,
			).Where("knowledge_base_id = ? AND created_at >= ?", kbID, windowStart)
		}
	case needTenant && !needKB:
		if !needMonthly {
			q = base.Select(
				`COALESCE(SUM(total_tokens), 0) AS tenant_daily_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS tenant_daily_cost,
				 COALESCE(MAX(id), 0) AS tenant_max_event_id`,
			).Where("created_at >= ?", windowStart)
		} else {
			q = base.Select(
				`COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS tenant_daily_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS tenant_daily_cost,
				 COALESCE(SUM(total_tokens), 0) AS tenant_monthly_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS tenant_monthly_cost,
				 COALESCE(MAX(id), 0) AS tenant_max_event_id`,
				dayStart, dayStart,
			).Where("created_at >= ?", windowStart)
		}
	default:
		if !needMonthly {
			q = base.Select(
				`COALESCE(SUM(total_tokens), 0) AS tenant_daily_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS tenant_daily_cost,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? THEN total_tokens ELSE 0 END), 0) AS kb_daily_tokens,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? THEN estimated_cost_usd ELSE 0 END), 0) AS kb_daily_cost,
				 COALESCE(MAX(id), 0) AS tenant_max_event_id,
				 COALESCE(MAX(CASE WHEN knowledge_base_id = ? THEN id END), 0) AS kb_max_event_id`,
				kbID, kbID, kbID,
			).Where("created_at >= ?", windowStart)
		} else {
			q = base.Select(
				`COALESCE(SUM(CASE WHEN created_at >= ? THEN total_tokens ELSE 0 END), 0) AS tenant_daily_tokens,
				 COALESCE(SUM(CASE WHEN created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS tenant_daily_cost,
				 COALESCE(SUM(total_tokens), 0) AS tenant_monthly_tokens,
				 COALESCE(SUM(estimated_cost_usd), 0) AS tenant_monthly_cost,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? AND created_at >= ? THEN total_tokens ELSE 0 END), 0) AS kb_daily_tokens,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? AND created_at >= ? THEN estimated_cost_usd ELSE 0 END), 0) AS kb_daily_cost,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? THEN total_tokens ELSE 0 END), 0) AS kb_monthly_tokens,
				 COALESCE(SUM(CASE WHEN knowledge_base_id = ? THEN estimated_cost_usd ELSE 0 END), 0) AS kb_monthly_cost,
				 COALESCE(MAX(id), 0) AS tenant_max_event_id,
				 COALESCE(MAX(CASE WHEN knowledge_base_id = ? THEN id END), 0) AS kb_max_event_id`,
				dayStart, dayStart, kbID, dayStart, kbID, dayStart, kbID, kbID, kbID,
			).Where("created_at >= ?", windowStart)
		}
	}
	if err := q.Scan(&row).Error; err != nil {
		return dualScopeUsage{}, fmt.Errorf("aggregate model usage window: %w", err)
	}
	row.TenantDailyCost = roundUSD(row.TenantDailyCost)
	row.TenantMonthlyCost = roundUSD(row.TenantMonthlyCost)
	row.KBDailyCost = roundUSD(row.KBDailyCost)
	row.KBMonthlyCost = roundUSD(row.KBMonthlyCost)
	return row, nil
}

func (r *Registry) loadKnowledgeBaseNames(tx *gorm.DB, tenantID string) (map[string]string, error) {
	names := map[string]string{}
	if !r.hasTable(tx, &models.KnowledgeBase{}, "knowledge_bases") {
		return names, nil
	}
	var rows []models.KnowledgeBase
	if err := tenantdb.MustScoped(tx, tenantID).Select("id", "name").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load knowledge base names: %w", err)
	}
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names, nil
}

func budgetPolicyView(row models.ModelBudgetPolicy, kbName string) BudgetPolicy {
	return BudgetPolicy{
		ID:                  row.ID,
		TenantID:            row.TenantID,
		KnowledgeBaseID:     row.KnowledgeBaseID,
		KnowledgeBaseName:   kbName,
		DailyTokenWarn:      row.DailyTokenWarn,
		DailyTokenLimit:     row.DailyTokenLimit,
		MonthlyTokenWarn:    row.MonthlyTokenWarn,
		MonthlyTokenLimit:   row.MonthlyTokenLimit,
		DailyCostWarnUSD:    roundUSD(row.DailyCostWarnUSD),
		DailyCostLimitUSD:   roundUSD(row.DailyCostLimitUSD),
		MonthlyCostWarnUSD:  roundUSD(row.MonthlyCostWarnUSD),
		MonthlyCostLimitUSD: roundUSD(row.MonthlyCostLimitUSD),
		Enabled:             row.Enabled,
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

func utcWindowStarts(now time.Time) (dayStart, monthStart time.Time) {
	u := now.UTC()
	dayStart = time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	monthStart = time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	return dayStart, monthStart
}

func estimateCostUSD(promptTokens, completionTokens int, inputPerMillion, outputPerMillion float64) float64 {
	if (inputPerMillion <= 0 && outputPerMillion <= 0) || (promptTokens <= 0 && completionTokens <= 0) {
		return 0
	}
	cost := (float64(promptTokens)*inputPerMillion + float64(completionTokens)*outputPerMillion) / 1_000_000.0
	return roundUSD(cost)
}

func roundUSD(value float64) float64 {
	return math.Round(value*1_000_000) / 1_000_000
}

func selectAtomicBlockedAlert(scopeAlerts []BudgetAlert, deniedWindow string) *BudgetAlert {
	if deniedWindow != "" {
		for idx := range scopeAlerts {
			if scopeAlerts[idx].Level == BudgetStatusExceeded && scopeAlerts[idx].Window == deniedWindow {
				c := scopeAlerts[idx]
				return &c
			}
		}
	}
	for idx := range scopeAlerts {
		if scopeAlerts[idx].Level == BudgetStatusExceeded {
			c := scopeAlerts[idx]
			return &c
		}
	}
	return nil
}

func synthesizeAtomicDeniedAlert(scope, kbID string, policy models.ModelBudgetPolicy, dTokens, mTokens int64, dCost, mCost float64, dailyPendTokens int64, dailyPendCost float64, monthlyPendTokens int64, monthlyPendCost float64, deniedWindow string) *BudgetAlert {
	if deniedWindow == "monthly" {
		if policy.MonthlyCostLimitUSD > 0 {
			return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "monthly", Metric: "cost", Level: BudgetStatusExceeded, Current: roundUSD(mCost + monthlyPendCost), Threshold: roundUSD(policy.MonthlyCostLimitUSD)}
		}
		if policy.MonthlyTokenLimit > 0 {
			return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "monthly", Metric: "tokens", Level: BudgetStatusExceeded, Current: float64(mTokens + monthlyPendTokens), Threshold: float64(policy.MonthlyTokenLimit)}
		}
	}
	if deniedWindow == "daily" {
		if policy.DailyCostLimitUSD > 0 {
			return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "daily", Metric: "cost", Level: BudgetStatusExceeded, Current: roundUSD(dCost + dailyPendCost), Threshold: roundUSD(policy.DailyCostLimitUSD)}
		}
		if policy.DailyTokenLimit > 0 {
			return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "daily", Metric: "tokens", Level: BudgetStatusExceeded, Current: float64(dTokens + dailyPendTokens), Threshold: float64(policy.DailyTokenLimit)}
		}
	}
	switch {
	case policy.DailyCostLimitUSD > 0:
		return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "daily", Metric: "cost", Level: BudgetStatusExceeded, Current: roundUSD(dCost + dailyPendCost), Threshold: roundUSD(policy.DailyCostLimitUSD)}
	case policy.MonthlyCostLimitUSD > 0:
		return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "monthly", Metric: "cost", Level: BudgetStatusExceeded, Current: roundUSD(mCost + monthlyPendCost), Threshold: roundUSD(policy.MonthlyCostLimitUSD)}
	case policy.DailyTokenLimit > 0:
		return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "daily", Metric: "tokens", Level: BudgetStatusExceeded, Current: float64(dTokens + dailyPendTokens), Threshold: float64(policy.DailyTokenLimit)}
	default:
		return &BudgetAlert{Scope: scope, KnowledgeBaseID: kbID, Window: "monthly", Metric: "tokens", Level: BudgetStatusExceeded, Current: float64(mTokens + monthlyPendTokens), Threshold: float64(policy.MonthlyTokenLimit)}
	}
}
