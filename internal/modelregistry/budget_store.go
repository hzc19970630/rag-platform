package modelregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// AtomicReserveRequest describes an atomic check-and-reserve operation for one
// budget scope (tenant or knowledge base) against a shared reservation store.
// MaxPendingTokens / MaxPendingCostUSD < 0 indicate no cap on that dimension.
// DBMaxEventID is the scope-specific COALESCE(MAX(id), 0) watermark from the
// caller's DB usage snapshot so committed entries with eventId > DBMaxEventID
// are counted once while older committed entries already reflected in the DB
// sum are ignored. WindowStartMS is the UTC millisecond start of the active
// budget window so committed watermarks created before a midnight/month
// rollover are ignored cleanly.
type AtomicReserveRequest struct {
	TenantID          string
	KnowledgeBaseID   string
	RequestID         string
	Operation         string
	ReserveTokens     int64
	ReserveCostUSD    float64
	MaxPendingTokens  int64
	MaxPendingCostUSD float64
	DBMaxEventID      int64
	WindowStartMS     int64
	TTL               time.Duration
	Now               time.Time
}

// AtomicCommitRequest atomically records a short-lived DB commit watermark in
// the reservation hash and releases RequestID (unless KeepReservation is true)
// so concurrent TryReserve calls holding an older DB snapshot cannot overshoot
// a hard cap during the DB-commit -> HDEL window.
type AtomicCommitRequest struct {
	TenantID        string
	KnowledgeBaseID string
	RequestID       string
	EventID         int64
	Tokens          int64
	CostUSD         float64
	KeepReservation bool
	CommitTTL       time.Duration
	CreatedAt       time.Time
	Now             time.Time
}

// AtomicReserveResult reports whether an atomic reservation was admitted along
// with the live pending totals observed inside the store.
type AtomicReserveResult struct {
	Admitted      bool
	PendingTokens int64
	PendingCost   float64
}

// AtomicBudgetReservationStore extends BudgetReservationStore with single-RTT
// atomic check-and-reserve and commit-watermark operations (backed by Redis
// Lua) so multi-replica deployments cannot overshoot hard budget caps via
// HGETALL -> HSET or DB-commit -> HDEL TOCTOU races.
type AtomicBudgetReservationStore interface {
	BudgetReservationStore
	TryReserve(ctx context.Context, req AtomicReserveRequest) (AtomicReserveResult, error)
	CommitUsage(ctx context.Context, req AtomicCommitRequest) error
}

// BudgetReservationStore backs cross-replica in-flight budget reservations and
// per-tenant RPM counters (for example via Redis). When nil on Registry, local
// in-process maps are used.
type BudgetReservationStore interface {
	PendingUsage(ctx context.Context, tenantID, kbID string, now time.Time) (tokens int64, costUSD float64, err error)
	Reserve(ctx context.Context, tenantID, kbID, requestID, operation string, tokens int64, costUSD float64, ttl time.Duration, now time.Time) error
	Release(ctx context.Context, tenantID, kbID, requestID string) error
	Clear(ctx context.Context, tenantID, kbID string) error
	ConsumeRPM(ctx context.Context, tenantID, capability string, limit int, now time.Time) (bool, error)
}

// RedisBudgetStore implements BudgetReservationStore on Redis/Valkey so
// multi-replica API and worker pods share in-flight budget reservations and
// per-tenant RPM quotas without cross-request interference.
type RedisBudgetStore struct {
	client redis.UniversalClient
	prefix string
}

// NewRedisBudgetStore creates a Redis-backed BudgetReservationStore. prefix
// defaults to "rag:budget" when empty.
func NewRedisBudgetStore(client redis.UniversalClient, prefix string) *RedisBudgetStore {
	if client == nil {
		return nil
	}
	prefix = strings.TrimRight(strings.TrimSpace(prefix), ":")
	if prefix == "" {
		prefix = "rag:budget"
	}
	return &RedisBudgetStore{client: client, prefix: prefix}
}

const defaultBudgetCommitWatermarkTTL = 30 * time.Second

type redisBudgetReservationPayload struct {
	State       string  `json:"state,omitempty"`
	EventID     int64   `json:"eventId,omitempty"`
	Operation   string  `json:"op,omitempty"`
	Tokens      int64   `json:"tokens"`
	CostUSD     float64 `json:"costUsd"`
	CostMicros  int64   `json:"costMicros,omitempty"`
	CreatedAtMS int64   `json:"createdAtMs,omitempty"`
	ExpiresAtMS int64   `json:"expiresAtMs"`
}

func (s *RedisBudgetStore) reservationKey(tenantID, kbID string) string {
	scope := strings.TrimSpace(kbID)
	if scope == "" {
		scope = "_tenant"
	}
	return fmt.Sprintf("%s:res:%s:%s", s.prefix, strings.TrimSpace(tenantID), scope)
}

func (s *RedisBudgetStore) rpmKey(tenantID, capability string, now time.Time) string {
	minuteBucket := now.UTC().Unix() / 60
	return fmt.Sprintf("%s:rpm:%s:%s:%d", s.prefix, strings.TrimSpace(tenantID), strings.TrimSpace(capability), minuteBucket)
}

var redisReserveBudgetScript = redis.NewScript(`
redis.call("HSET", KEYS[1], ARGV[1], ARGV[2])
local cur = redis.call("PTTL", KEYS[1])
local want = tonumber(ARGV[3])
if cur < want then
	redis.call("PEXPIRE", KEYS[1], want)
end
return 1
`)

var redisTryReserveBudgetScript = redis.NewScript(`
local key = KEYS[1]
local reqID = ARGV[1]
local payload = ARGV[2]
local keyTTLMS = tonumber(ARGV[3])
local nowMS = tonumber(ARGV[4])
local reserveTokens = tonumber(ARGV[5])
local reserveCostMicros = tonumber(ARGV[6])
local maxPendingTokens = tonumber(ARGV[7])
local maxPendingCostMicros = tonumber(ARGV[8])
local dbMaxEventID = tonumber(ARGV[9]) or 0
local windowStartMS = tonumber(ARGV[10]) or 0

local raw = redis.call("HGETALL", key)
local activeTokens = 0
local activeCostMicros = 0
local expired = {}
for i = 1, #raw, 2 do
	local field = raw[i]
	local val = raw[i + 1]
	local ok, decoded = pcall(cjson.decode, val)
	if (not ok) or (type(decoded) ~= "table") or ((tonumber(decoded["expiresAtMs"]) or 0) <= nowMS) then
		table.insert(expired, field)
	elseif decoded["state"] == "committed" then
		local eventID = tonumber(decoded["eventId"]) or 0
		local createdAtMS = tonumber(decoded["createdAtMs"]) or 0
		if eventID > dbMaxEventID and (windowStartMS <= 0 or createdAtMS <= 0 or createdAtMS >= windowStartMS) then
			activeTokens = activeTokens + (tonumber(decoded["tokens"]) or 0)
			local cm = tonumber(decoded["costMicros"])
			if cm == nil then
				cm = math.floor(((tonumber(decoded["costUsd"]) or 0) * 1000000) + 0.5)
			end
			activeCostMicros = activeCostMicros + cm
		end
	elseif field ~= reqID then
		activeTokens = activeTokens + (tonumber(decoded["tokens"]) or 0)
		local cm = tonumber(decoded["costMicros"])
		if cm == nil then
			cm = math.floor(((tonumber(decoded["costUsd"]) or 0) * 1000000) + 0.5)
		end
		activeCostMicros = activeCostMicros + cm
	end
end
if #expired > 0 then
	for i = 1, #expired, 1000 do
		local last = i + 999
		if last > #expired then
			last = #expired
		end
		redis.call("HDEL", key, unpack(expired, i, last))
	end
end

if (maxPendingTokens >= 0 and activeTokens >= maxPendingTokens) or (maxPendingCostMicros >= 0 and activeCostMicros >= maxPendingCostMicros) then
	return {0, activeTokens, activeCostMicros}
end

if reqID ~= "" and (reserveTokens > 0 or reserveCostMicros > 0) then
	redis.call("HSET", key, reqID, payload)
	local cur = redis.call("PTTL", key)
	if cur < keyTTLMS then
		redis.call("PEXPIRE", key, keyTTLMS)
	end
	return {1, activeTokens + reserveTokens, activeCostMicros + reserveCostMicros}
end
return {1, activeTokens, activeCostMicros}
`)

var redisCommitBudgetScript = redis.NewScript(`
local key = KEYS[1]
local reqID = ARGV[1]
local keepReservation = tonumber(ARGV[2]) or 0
local commitField = ARGV[3]
local commitPayload = ARGV[4]
local keyTTLMS = tonumber(ARGV[5]) or 0
local nowMS = tonumber(ARGV[6]) or 0

if keepReservation == 0 and reqID ~= "" then
	redis.call("HDEL", key, reqID)
end
if nowMS > 0 then
	local raw = redis.call("HGETALL", key)
	local expired = {}
	for i = 1, #raw, 2 do
		local field = raw[i]
		local val = raw[i + 1]
		local ok, decoded = pcall(cjson.decode, val)
		if (not ok) or (type(decoded) ~= "table") or ((tonumber(decoded["expiresAtMs"]) or 0) <= nowMS) then
			table.insert(expired, field)
		end
	end
	if #expired > 0 then
		for i = 1, #expired, 1000 do
			local last = i + 999
			if last > #expired then
				last = #expired
			end
			redis.call("HDEL", key, unpack(expired, i, last))
		end
	end
end
if commitField ~= "" and commitPayload ~= "" then
	redis.call("HSET", key, commitField, commitPayload)
	local cur = redis.call("PTTL", key)
	if cur < keyTTLMS then
		redis.call("PEXPIRE", key, keyTTLMS)
	end
end
return 1
`)

var redisConsumeRPMScript = redis.NewScript(`
local current = tonumber(redis.call("GET", KEYS[1]) or "0")
local limit = tonumber(ARGV[1])
if current >= limit then
	return 0
end
local nextVal = redis.call("INCR", KEYS[1])
if nextVal == 1 then
	redis.call("EXPIRE", KEYS[1], tonumber(ARGV[2]))
end
return 1
`)

func (s *RedisBudgetStore) PendingUsage(ctx context.Context, tenantID, kbID string, now time.Time) (int64, float64, error) {
	if s == nil || s.client == nil {
		return 0, 0, nil
	}
	key := s.reservationKey(tenantID, kbID)
	entries, err := s.client.HGetAll(ctx, key).Result()
	if err != nil {
		return 0, 0, fmt.Errorf("redis pending budget usage: %w", err)
	}
	if len(entries) == 0 {
		return 0, 0, nil
	}
	nowMS := now.UTC().UnixMilli()
	var (
		tokens  int64
		cost    float64
		expired []string
	)
	for field, raw := range entries {
		var item redisBudgetReservationPayload
		if err := json.Unmarshal([]byte(raw), &item); err != nil || item.ExpiresAtMS <= nowMS {
			expired = append(expired, field)
			continue
		}
		if item.State == "committed" {
			continue
		}
		tokens += item.Tokens
		cost += item.CostUSD
	}
	if len(expired) > 0 {
		_ = s.client.HDel(ctx, key, expired...).Err()
	}
	return tokens, roundUSD(cost), nil
}

func usdToMicros(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	return int64(math.Round(usd * 1_000_000))
}

func (s *RedisBudgetStore) TryReserve(ctx context.Context, req AtomicReserveRequest) (AtomicReserveResult, error) {
	if s == nil || s.client == nil {
		return AtomicReserveResult{Admitted: true}, nil
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" && (req.ReserveTokens > 0 || req.ReserveCostUSD > 0) {
		return AtomicReserveResult{}, fmt.Errorf("redis atomic try-reserve budget: request id is required for non-zero reservation")
	}
	costMicros := usdToMicros(roundUSD(req.ReserveCostUSD))
	payload, err := json.Marshal(redisBudgetReservationPayload{
		Operation:   strings.TrimSpace(req.Operation),
		Tokens:      req.ReserveTokens,
		CostUSD:     roundUSD(req.ReserveCostUSD),
		CostMicros:  costMicros,
		ExpiresAtMS: now.UTC().Add(ttl).UnixMilli(),
	})
	if err != nil {
		return AtomicReserveResult{}, fmt.Errorf("marshal atomic budget reservation: %w", err)
	}
	maxTok := req.MaxPendingTokens
	maxCostMicros := int64(-1)
	if req.MaxPendingCostUSD >= 0 {
		maxCostMicros = usdToMicros(roundUSD(req.MaxPendingCostUSD))
	}
	keyTTLMS := (ttl + 30*time.Second).Milliseconds()
	vals, err := redisTryReserveBudgetScript.Run(
		ctx,
		s.client,
		[]string{s.reservationKey(req.TenantID, req.KnowledgeBaseID)},
		reqID,
		string(payload),
		keyTTLMS,
		now.UTC().UnixMilli(),
		req.ReserveTokens,
		costMicros,
		maxTok,
		maxCostMicros,
		req.DBMaxEventID,
		req.WindowStartMS,
	).Int64Slice()
	if err != nil {
		return AtomicReserveResult{}, fmt.Errorf("redis atomic try-reserve budget: %w", err)
	}
	if len(vals) < 3 {
		return AtomicReserveResult{}, fmt.Errorf("redis atomic try-reserve budget: unexpected reply length %d", len(vals))
	}
	return AtomicReserveResult{
		Admitted:      vals[0] == 1,
		PendingTokens: vals[1],
		PendingCost:   roundUSD(float64(vals[2]) / 1_000_000.0),
	}, nil
}

func (s *RedisBudgetStore) CommitUsage(ctx context.Context, req AtomicCommitRequest) error {
	if s == nil || s.client == nil {
		return nil
	}
	reqID := strings.TrimSpace(req.RequestID)
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	commitTTL := req.CommitTTL
	if commitTTL <= 0 {
		commitTTL = defaultBudgetCommitWatermarkTTL
	}
	keepFlag := 0
	if req.KeepReservation {
		keepFlag = 1
	}
	commitField := ""
	commitPayload := ""
	var keyTTLMS int64
	createdAt := req.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	if req.EventID > 0 && (req.Tokens > 0 || req.CostUSD > 0) {
		rounded := roundUSD(req.CostUSD)
		encoded, err := json.Marshal(redisBudgetReservationPayload{
			State:       "committed",
			EventID:     req.EventID,
			Tokens:      req.Tokens,
			CostUSD:     rounded,
			CostMicros:  usdToMicros(rounded),
			CreatedAtMS: createdAt.UTC().UnixMilli(),
			ExpiresAtMS: now.UTC().Add(commitTTL).UnixMilli(),
		})
		if err != nil {
			return fmt.Errorf("marshal budget commit watermark: %w", err)
		}
		commitField = fmt.Sprintf("committed:%d", req.EventID)
		commitPayload = string(encoded)
		keyTTLMS = (commitTTL + 15*time.Second).Milliseconds()
	}
	if keepFlag == 1 && commitField == "" {
		return nil
	}
	if keepFlag == 0 && reqID == "" && commitField == "" {
		return nil
	}
	if err := redisCommitBudgetScript.Run(
		ctx,
		s.client,
		[]string{s.reservationKey(req.TenantID, req.KnowledgeBaseID)},
		reqID,
		keepFlag,
		commitField,
		commitPayload,
		keyTTLMS,
		now.UTC().UnixMilli(),
	).Err(); err != nil {
		return fmt.Errorf("redis commit budget usage: %w", err)
	}
	return nil
}

func (s *RedisBudgetStore) Reserve(ctx context.Context, tenantID, kbID, requestID, operation string, tokens int64, costUSD float64, ttl time.Duration, now time.Time) error {
	if s == nil || s.client == nil {
		return nil
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return nil
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	rounded := roundUSD(costUSD)
	payload, err := json.Marshal(redisBudgetReservationPayload{
		Operation:   strings.TrimSpace(operation),
		Tokens:      tokens,
		CostUSD:     rounded,
		CostMicros:  usdToMicros(rounded),
		ExpiresAtMS: now.UTC().Add(ttl).UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("marshal budget reservation: %w", err)
	}
	keyTTLMS := (ttl + 30*time.Second).Milliseconds()
	if err := redisReserveBudgetScript.Run(ctx, s.client, []string{s.reservationKey(tenantID, kbID)}, reqID, string(payload), keyTTLMS).Err(); err != nil {
		return fmt.Errorf("redis reserve budget: %w", err)
	}
	return nil
}

func (s *RedisBudgetStore) Release(ctx context.Context, tenantID, kbID, requestID string) error {
	if s == nil || s.client == nil {
		return nil
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		return nil
	}
	if err := s.client.HDel(ctx, s.reservationKey(tenantID, kbID), reqID).Err(); err != nil {
		return fmt.Errorf("redis release budget reservation: %w", err)
	}
	return nil
}

func (s *RedisBudgetStore) Clear(ctx context.Context, tenantID, kbID string) error {
	if s == nil || s.client == nil {
		return nil
	}
	if err := s.client.Del(ctx, s.reservationKey(tenantID, kbID)).Err(); err != nil {
		return fmt.Errorf("redis clear budget reservations: %w", err)
	}
	return nil
}

func (s *RedisBudgetStore) ConsumeRPM(ctx context.Context, tenantID, capability string, limit int, now time.Time) (bool, error) {
	if s == nil || s.client == nil || limit <= 0 {
		return true, nil
	}
	admitted, err := redisConsumeRPMScript.Run(ctx, s.client, []string{s.rpmKey(tenantID, capability, now)}, limit, 120).Int()
	if err != nil {
		return false, fmt.Errorf("redis consume rpm quota: %w", err)
	}
	return admitted == 1, nil
}
