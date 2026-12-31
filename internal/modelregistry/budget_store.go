package modelregistry

import (
	"context"
	"fmt"
	"math"
	"strconv"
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
// rollover are ignored cleanly. When DailyWindowStartMS or MonthlyWindowStartMS
// is populated, daily and monthly caps are evaluated independently against
// their respective window start timestamps.
type AtomicReserveRequest struct {
	TenantID                 string
	KnowledgeBaseID          string
	RequestID                string
	Operation                string
	ReserveTokens            int64
	ReserveCostUSD           float64
	MaxPendingTokens         int64
	MaxPendingCostUSD        float64
	DailyMaxPendingTokens    int64
	DailyMaxPendingCostUSD   float64
	DailyWindowStartMS       int64
	MonthlyMaxPendingTokens  int64
	MonthlyMaxPendingCostUSD float64
	MonthlyWindowStartMS     int64
	DBMaxEventID             int64
	WindowStartMS            int64
	TTL                      time.Duration
	Now                      time.Time
}

// AtomicCommitRequest atomically records a short-lived DB commit watermark in
// the reservation store and releases RequestID (unless KeepReservation is true)
// so concurrent TryReserve calls holding an older DB snapshot cannot overshoot
// a hard cap during the DB-commit -> release window.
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
// with the live pending totals observed inside the store. When dual-window
// evaluation is active, HasWindowPending is true and DailyPending* /
// MonthlyPending* carry per-window pending totals so callers attribute daily
// vs monthly limit breaches accurately across UTC midnight rollovers.
type AtomicReserveResult struct {
	Admitted             bool
	PendingTokens        int64
	PendingCost          float64
	HasWindowPending     bool
	DeniedWindow         string
	DailyPendingTokens   int64
	DailyPendingCost     float64
	MonthlyPendingTokens int64
	MonthlyPendingCost   float64
}

// AtomicBudgetReservationStore extends BudgetReservationStore with single-RTT
// atomic check-and-reserve and commit-watermark operations (backed by Redis
// Lua) so multi-replica deployments cannot overshoot hard budget caps via
// check-then-set or DB-commit -> release TOCTOU races.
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
//
// Storage layout per (tenantID, scope) uses hash-tagged companion keys so all
// keys colocate in the same Redis Cluster slot and operations stay O(log N +
// expired) instead of O(N) HGETALL + cjson.decode scans:
//   - <base>       (HASH)  active reservations ("req:<reqID>" -> "r:<tok>:<costMicros>:<expMS>")
//     and committed watermarks ("committed:<id>" -> "c:<tok>:<costMicros>:<createdMS>:<expMS>")
//   - <base>:exp   (ZSET)  active reservation expiry index (score=expMS, member="req:<reqID>")
//   - <base>:agg   (HASH)  O(1) running totals for active reservations ("tokens", "costMicros")
//   - <base>:cexp  (ZSET)  committed watermark expiry index (score=expMS, member="committed:<id>")
//   - <base>:cidx  (ZSET)  committed watermark eventID index (score=eventID, member="committed:<id>")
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

func (s *RedisBudgetStore) reservationKey(tenantID, kbID string) string {
	scope := strings.TrimSpace(kbID)
	if scope == "" {
		scope = "_tenant"
	}
	return fmt.Sprintf("%s:res:{%s:%s}", s.prefix, strings.TrimSpace(tenantID), scope)
}

func (s *RedisBudgetStore) reservationKeys(tenantID, kbID string) []string {
	base := s.reservationKey(tenantID, kbID)
	return []string{
		base,
		base + ":exp",
		base + ":agg",
		base + ":cexp",
		base + ":cidx",
	}
}

func (s *RedisBudgetStore) rpmKey(tenantID, capability string, now time.Time) string {
	minuteBucket := now.UTC().Unix() / 60
	return fmt.Sprintf("%s:rpm:%s:%s:%d", s.prefix, strings.TrimSpace(tenantID), strings.TrimSpace(capability), minuteBucket)
}

func reservationField(reqID string) string {
	if reqID == "" {
		return ""
	}
	return "req:" + reqID
}

func packReservationPayload(tokens, costMicros, expiresAtMS int64) string {
	return fmt.Sprintf("r:%d:%d:%d", tokens, costMicros, expiresAtMS)
}

func packCommittedPayload(tokens, costMicros, createdAtMS, expiresAtMS int64) string {
	return fmt.Sprintf("c:%d:%d:%d:%d", tokens, costMicros, createdAtMS, expiresAtMS)
}

const budgetLuaHelpers = `
local function parse_reservation(raw)
	if not raw then
		return 0, 0, 0, false
	end
	local tok, cm, exp = string.match(raw, "^r:(%-?%d+):(%-?%d+):(%d+)$")
	if tok then
		return tonumber(tok) or 0, tonumber(cm) or 0, tonumber(exp) or 0, true
	end
	local ok, decoded = pcall(cjson.decode, raw)
	if ok and type(decoded) == "table" and decoded["state"] ~= "committed" then
		local t = tonumber(decoded["tokens"]) or 0
		local c = tonumber(decoded["costMicros"])
		if c == nil then
			c = math.floor(((tonumber(decoded["costUsd"]) or 0) * 1000000) + 0.5)
		end
		local e = tonumber(decoded["expiresAtMs"]) or 0
		return t, c, e, true
	end
	return 0, 0, 0, false
end

local function parse_committed(raw)
	if not raw then
		return 0, 0, 0, 0, false
	end
	local tok, cm, crt, exp = string.match(raw, "^c:(%-?%d+):(%-?%d+):(%d+):(%d+)$")
	if tok then
		return tonumber(tok) or 0, tonumber(cm) or 0, tonumber(crt) or 0, tonumber(exp) or 0, true
	end
	local ok, decoded = pcall(cjson.decode, raw)
	if ok and type(decoded) == "table" and decoded["state"] == "committed" then
		local t = tonumber(decoded["tokens"]) or 0
		local c = tonumber(decoded["costMicros"])
		if c == nil then
			c = math.floor(((tonumber(decoded["costUsd"]) or 0) * 1000000) + 0.5)
		end
		local cr = tonumber(decoded["createdAtMs"]) or 0
		local e = tonumber(decoded["expiresAtMs"]) or 0
		return t, c, cr, e, true
	end
	return 0, 0, 0, 0, false
end

local function adjust_agg(aggKey, deltaTok, deltaCost)
	if deltaTok ~= 0 then
		local nextTok = redis.call("HINCRBY", aggKey, "tokens", deltaTok)
		if nextTok < 0 then
			redis.call("HSET", aggKey, "tokens", 0)
		end
	end
	if deltaCost ~= 0 then
		local nextCost = redis.call("HINCRBY", aggKey, "costMicros", deltaCost)
		if nextCost < 0 then
			redis.call("HSET", aggKey, "costMicros", 0)
		end
	end
end

local function extend_ttl(key, wantMS)
	if wantMS <= 0 then
		return
	end
	local cur = redis.call("PTTL", key)
	if cur < wantMS then
		redis.call("PEXPIRE", key, wantMS)
	end
end

local function prune_expired_reservations(resKey, expKey, aggKey, nowMS, maxBatches)
	local batches = 0
	while batches < maxBatches do
		local expired = redis.call("ZRANGEBYSCORE", expKey, "-inf", nowMS, "LIMIT", 0, 256)
		if #expired == 0 then
			break
		end
		local vals = redis.call("HMGET", resKey, unpack(expired))
		local subTok = 0
		local subCost = 0
		local toDel = {}
		for i = 1, #expired do
			local t, c, _, ok = parse_reservation(vals[i])
			if ok then
				subTok = subTok + t
				subCost = subCost + c
				toDel[#toDel + 1] = expired[i]
			end
		end
		if #toDel > 0 then
			redis.call("HDEL", resKey, unpack(toDel))
		end
		redis.call("ZREM", expKey, unpack(expired))
		if subTok ~= 0 or subCost ~= 0 then
			adjust_agg(aggKey, -subTok, -subCost)
		end
		batches = batches + 1
		if #expired < 256 then
			break
		end
	end
	if redis.call("ZCARD", expKey) == 0 then
		redis.call("DEL", aggKey)
	end
end

local function prune_expired_committed(resKey, cExpKey, cIdxKey, nowMS, maxBatches)
	local batches = 0
	while batches < maxBatches do
		local expired = redis.call("ZRANGEBYSCORE", cExpKey, "-inf", nowMS, "LIMIT", 0, 256)
		if #expired == 0 then
			break
		end
		redis.call("HDEL", resKey, unpack(expired))
		redis.call("ZREM", cExpKey, unpack(expired))
		redis.call("ZREM", cIdxKey, unpack(expired))
		batches = batches + 1
		if #expired < 256 then
			break
		end
	end
end
`

const (
	redisPendingBudgetLua = budgetLuaHelpers + `
local resKey = KEYS[1]
local expKey = KEYS[2]
local aggKey = KEYS[3]
local nowMS = ARGV[1]

prune_expired_reservations(resKey, expKey, aggKey, nowMS, 64)
local aggVals = redis.call("HMGET", aggKey, "tokens", "costMicros")
local activeTokens = tonumber(aggVals[1]) or 0
local activeCostMicros = tonumber(aggVals[2]) or 0
if activeTokens < 0 then activeTokens = 0 end
if activeCostMicros < 0 then activeCostMicros = 0 end
return {activeTokens, activeCostMicros}
`

	redisReserveBudgetLua = budgetLuaHelpers + `
local resKey = KEYS[1]
local expKey = KEYS[2]
local aggKey = KEYS[3]
local reqID = ARGV[1]
local payload = ARGV[2]
local expiresAtStr = ARGV[3]
local keyTTLMS = tonumber(ARGV[4]) or 0
local nowMS = ARGV[5]
local reserveTokens = tonumber(ARGV[6]) or 0
local reserveCostMicros = tonumber(ARGV[7]) or 0

prune_expired_reservations(resKey, expKey, aggKey, nowMS, 4)

local oldTok = 0
local oldCost = 0
local existingRaw = redis.call("HGET", resKey, reqID)
if existingRaw then
	local t, c, _, ok = parse_reservation(existingRaw)
	if ok then
		oldTok = t
		oldCost = c
	else
		local _, _, _, _, isCommitted = parse_committed(existingRaw)
		if isCommitted then
			return 0
		end
	end
end

redis.call("HSET", resKey, reqID, payload)
redis.call("ZADD", expKey, expiresAtStr, reqID)
adjust_agg(aggKey, reserveTokens - oldTok, reserveCostMicros - oldCost)
extend_ttl(resKey, keyTTLMS)
extend_ttl(expKey, keyTTLMS)
extend_ttl(aggKey, keyTTLMS)
return 1
`

	redisReleaseBudgetLua = budgetLuaHelpers + `
local resKey = KEYS[1]
local expKey = KEYS[2]
local aggKey = KEYS[3]
local reqID = ARGV[1]

local raw = redis.call("HGET", resKey, reqID)
if not raw then
	return 0
end
local t, c, _, ok = parse_reservation(raw)
if not ok then
	return 0
end
redis.call("HDEL", resKey, reqID)
redis.call("ZREM", expKey, reqID)
if t ~= 0 or c ~= 0 then
	adjust_agg(aggKey, -t, -c)
end
if redis.call("ZCARD", expKey) == 0 then
	redis.call("DEL", aggKey)
end
return 1
`

	redisTryReserveBudgetLua = budgetLuaHelpers + `
local resKey = KEYS[1]
local expKey = KEYS[2]
local aggKey = KEYS[3]
local cExpKey = KEYS[4]
local cIdxKey = KEYS[5]

local reqID = ARGV[1]
local payload = ARGV[2]
local expiresAtStr = ARGV[3]
local keyTTLMS = tonumber(ARGV[4]) or 0
local nowStr = ARGV[5]
local nowMS = tonumber(ARGV[5]) or 0
local reserveTokens = tonumber(ARGV[6]) or 0
local reserveCostMicros = tonumber(ARGV[7]) or 0
local dailyMaxTok = tonumber(ARGV[8])
local dailyMaxCostMicros = tonumber(ARGV[9])
local dailyWindowStartMS = tonumber(ARGV[10]) or 0
local monthlyMaxTok = tonumber(ARGV[11])
local monthlyMaxCostMicros = tonumber(ARGV[12])
local monthlyWindowStartMS = tonumber(ARGV[13]) or 0
local dualWindow = tonumber(ARGV[14]) or 0
local dbMaxEventIDExclusive = ARGV[15]

if dualWindow == 1 then
	if dailyWindowStartMS <= 0 then
		dailyMaxTok = -1
		dailyMaxCostMicros = -1
	end
	if monthlyWindowStartMS <= 0 then
		monthlyMaxTok = -1
		monthlyMaxCostMicros = -1
	end
end

prune_expired_reservations(resKey, expKey, aggKey, nowStr, 16)
prune_expired_committed(resKey, cExpKey, cIdxKey, nowStr, 4)

local aggVals = redis.call("HMGET", aggKey, "tokens", "costMicros")
local activeTokens = tonumber(aggVals[1]) or 0
local activeCostMicros = tonumber(aggVals[2]) or 0
if activeTokens < 0 then activeTokens = 0 end
if activeCostMicros < 0 then activeCostMicros = 0 end

local ownTokens = 0
local ownCostMicros = 0
if reqID ~= "" then
	local existingRaw = redis.call("HGET", resKey, reqID)
	if existingRaw then
		local t, c, exp, ok = parse_reservation(existingRaw)
		if ok then
			if exp <= nowMS then
				redis.call("HDEL", resKey, reqID)
				redis.call("ZREM", expKey, reqID)
				adjust_agg(aggKey, -t, -c)
				activeTokens = math.max(0, activeTokens - t)
				activeCostMicros = math.max(0, activeCostMicros - c)
			else
				ownTokens = t
				ownCostMicros = c
				activeTokens = math.max(0, activeTokens - t)
				activeCostMicros = math.max(0, activeCostMicros - c)
			end
		end
	end
end

local dailyCommitTok = 0
local dailyCommitCost = 0
local monthlyCommitTok = 0
local monthlyCommitCost = 0

local recentFields = redis.call("ZRANGEBYSCORE", cIdxKey, dbMaxEventIDExclusive, "+inf")
if #recentFields > 0 then
	for startIdx = 1, #recentFields, 500 do
		local endIdx = startIdx + 499
		if endIdx > #recentFields then
			endIdx = #recentFields
		end
		local cVals = redis.call("HMGET", resKey, unpack(recentFields, startIdx, endIdx))
		for i = 1, #cVals do
			local t, c, crt, exp, ok = parse_committed(cVals[i])
			if ok and exp > nowMS then
				if dualWindow == 1 then
					if dailyWindowStartMS > 0 and (crt <= 0 or crt >= dailyWindowStartMS) then
						dailyCommitTok = dailyCommitTok + t
						dailyCommitCost = dailyCommitCost + c
					end
					if monthlyWindowStartMS > 0 and (crt <= 0 or crt >= monthlyWindowStartMS) then
						monthlyCommitTok = monthlyCommitTok + t
						monthlyCommitCost = monthlyCommitCost + c
					end
				else
					if dailyWindowStartMS <= 0 or crt <= 0 or crt >= dailyWindowStartMS then
						dailyCommitTok = dailyCommitTok + t
						dailyCommitCost = dailyCommitCost + c
					end
				end
			end
		end
	end
end

local dailyTok = activeTokens + dailyCommitTok
local dailyCost = activeCostMicros + dailyCommitCost
local monthlyTok = activeTokens + monthlyCommitTok
local monthlyCost = activeCostMicros + monthlyCommitCost
if dualWindow == 0 then
	monthlyTok = dailyTok
	monthlyCost = dailyCost
end

if (dailyMaxTok >= 0 and dailyTok >= dailyMaxTok) or (dailyMaxCostMicros >= 0 and dailyCost >= dailyMaxCostMicros) then
	local deniedWin = 0
	if dualWindow == 1 then
		deniedWin = 1
	end
	return {0, dailyTok, dailyCost, dailyTok, dailyCost, monthlyTok, monthlyCost, deniedWin}
end

if dualWindow == 1 then
	if (monthlyMaxTok >= 0 and monthlyTok >= monthlyMaxTok) or (monthlyMaxCostMicros >= 0 and monthlyCost >= monthlyMaxCostMicros) then
		return {0, monthlyTok, monthlyCost, dailyTok, dailyCost, monthlyTok, monthlyCost, 2}
	end
end

local retTok = dailyTok
local retCost = dailyCost
if dualWindow == 1 and dailyWindowStartMS <= 0 and monthlyWindowStartMS > 0 then
	retTok = monthlyTok
	retCost = monthlyCost
end

if reqID ~= "" and (reserveTokens > 0 or reserveCostMicros > 0) then
	redis.call("HSET", resKey, reqID, payload)
	redis.call("ZADD", expKey, expiresAtStr, reqID)
	adjust_agg(aggKey, reserveTokens - ownTokens, reserveCostMicros - ownCostMicros)
	extend_ttl(resKey, keyTTLMS)
	extend_ttl(expKey, keyTTLMS)
	extend_ttl(aggKey, keyTTLMS)
	return {1, retTok + reserveTokens, retCost + reserveCostMicros, dailyTok + reserveTokens, dailyCost + reserveCostMicros, monthlyTok + reserveTokens, monthlyCost + reserveCostMicros, 0}
end
return {1, retTok, retCost, dailyTok, dailyCost, monthlyTok, monthlyCost, 0}
`

	redisCommitBudgetLua = budgetLuaHelpers + `
local resKey = KEYS[1]
local expKey = KEYS[2]
local aggKey = KEYS[3]
local cExpKey = KEYS[4]
local cIdxKey = KEYS[5]

local reqID = ARGV[1]
local keepReservation = tonumber(ARGV[2]) or 0
local commitField = ARGV[3]
local commitPayload = ARGV[4]
local commitExpiresStr = ARGV[5]
local eventIDStr = ARGV[6]
local keyTTLMS = tonumber(ARGV[7]) or 0
local nowStr = ARGV[8]
local nowMS = tonumber(ARGV[8]) or 0

if keepReservation == 0 and reqID ~= "" then
	local raw = redis.call("HGET", resKey, reqID)
	if raw then
		local t, c, _, ok = parse_reservation(raw)
		if ok then
			redis.call("HDEL", resKey, reqID)
			redis.call("ZREM", expKey, reqID)
			if t ~= 0 or c ~= 0 then
				adjust_agg(aggKey, -t, -c)
			end
		end
	end
end

if nowMS > 0 then
	prune_expired_reservations(resKey, expKey, aggKey, nowStr, 4)
	prune_expired_committed(resKey, cExpKey, cIdxKey, nowStr, 8)
elseif redis.call("ZCARD", expKey) == 0 then
	redis.call("DEL", aggKey)
end

if commitField ~= "" and commitPayload ~= "" then
	redis.call("HSET", resKey, commitField, commitPayload)
	redis.call("ZADD", cExpKey, commitExpiresStr, commitField)
	redis.call("ZADD", cIdxKey, eventIDStr, commitField)
	extend_ttl(resKey, keyTTLMS)
	extend_ttl(cExpKey, keyTTLMS)
	extend_ttl(cIdxKey, keyTTLMS)
end
return 1
`
)

var (
	redisPendingBudgetScript    = redis.NewScript(redisPendingBudgetLua)
	redisReserveBudgetScript    = redis.NewScript(redisReserveBudgetLua)
	redisReleaseBudgetScript    = redis.NewScript(redisReleaseBudgetLua)
	redisTryReserveBudgetScript = redis.NewScript(redisTryReserveBudgetLua)
	redisCommitBudgetScript     = redis.NewScript(redisCommitBudgetLua)
)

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
	if now.IsZero() {
		now = time.Now().UTC()
	}
	keys := s.reservationKeys(tenantID, kbID)[:3]
	vals, err := redisPendingBudgetScript.Run(
		ctx,
		s.client,
		keys,
		strconv.FormatInt(now.UTC().UnixMilli(), 10),
	).Int64Slice()
	if err != nil {
		return 0, 0, fmt.Errorf("redis pending budget usage: %w", err)
	}
	if len(vals) < 2 {
		return 0, 0, fmt.Errorf("redis pending budget usage: unexpected reply length %d", len(vals))
	}
	return vals[0], roundUSD(float64(vals[1]) / 1_000_000.0), nil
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
	resField := reservationField(reqID)
	costMicros := usdToMicros(roundUSD(req.ReserveCostUSD))
	expiresAtMS := now.UTC().Add(ttl).UnixMilli()
	payload := packReservationPayload(req.ReserveTokens, costMicros, expiresAtMS)

	dualWindow := 0
	dailyMaxTok := req.MaxPendingTokens
	dailyMaxCostMicros := int64(-1)
	if req.MaxPendingCostUSD >= 0 {
		dailyMaxCostMicros = usdToMicros(roundUSD(req.MaxPendingCostUSD))
	}
	dailyWindowStartMS := req.WindowStartMS
	monthlyMaxTok := int64(-1)
	monthlyMaxCostMicros := int64(-1)
	monthlyWindowStartMS := int64(0)

	if req.DailyWindowStartMS > 0 || req.MonthlyWindowStartMS > 0 {
		dualWindow = 1
		if req.DailyWindowStartMS > 0 {
			dailyMaxTok = req.DailyMaxPendingTokens
			dailyMaxCostMicros = -1
			if req.DailyMaxPendingCostUSD >= 0 {
				dailyMaxCostMicros = usdToMicros(roundUSD(req.DailyMaxPendingCostUSD))
			}
			dailyWindowStartMS = req.DailyWindowStartMS
		} else {
			dailyMaxTok = -1
			dailyMaxCostMicros = -1
			dailyWindowStartMS = 0
		}
		if req.MonthlyWindowStartMS > 0 {
			monthlyMaxTok = req.MonthlyMaxPendingTokens
			monthlyMaxCostMicros = -1
			if req.MonthlyMaxPendingCostUSD >= 0 {
				monthlyMaxCostMicros = usdToMicros(roundUSD(req.MonthlyMaxPendingCostUSD))
			}
			monthlyWindowStartMS = req.MonthlyWindowStartMS
		} else {
			monthlyMaxTok = -1
			monthlyMaxCostMicros = -1
			monthlyWindowStartMS = 0
		}
	}

	keyTTLMS := (ttl + 30*time.Second).Milliseconds()
	vals, err := redisTryReserveBudgetScript.Run(
		ctx,
		s.client,
		s.reservationKeys(req.TenantID, req.KnowledgeBaseID),
		resField,
		payload,
		strconv.FormatInt(expiresAtMS, 10),
		keyTTLMS,
		strconv.FormatInt(now.UTC().UnixMilli(), 10),
		req.ReserveTokens,
		costMicros,
		dailyMaxTok,
		dailyMaxCostMicros,
		dailyWindowStartMS,
		monthlyMaxTok,
		monthlyMaxCostMicros,
		monthlyWindowStartMS,
		dualWindow,
		fmt.Sprintf("(%d", req.DBMaxEventID),
	).Int64Slice()
	if err != nil {
		return AtomicReserveResult{}, fmt.Errorf("redis atomic try-reserve budget: %w", err)
	}
	if len(vals) < 8 {
		return AtomicReserveResult{}, fmt.Errorf("redis atomic try-reserve budget: unexpected reply length %d", len(vals))
	}
	deniedWindow := ""
	switch vals[7] {
	case 1:
		deniedWindow = "daily"
	case 2:
		deniedWindow = "monthly"
	}
	return AtomicReserveResult{
		Admitted:             vals[0] == 1,
		PendingTokens:        vals[1],
		PendingCost:          roundUSD(float64(vals[2]) / 1_000_000.0),
		HasWindowPending:     dualWindow == 1,
		DeniedWindow:         deniedWindow,
		DailyPendingTokens:   vals[3],
		DailyPendingCost:     roundUSD(float64(vals[4]) / 1_000_000.0),
		MonthlyPendingTokens: vals[5],
		MonthlyPendingCost:   roundUSD(float64(vals[6]) / 1_000_000.0),
	}, nil
}

func (s *RedisBudgetStore) CommitUsage(ctx context.Context, req AtomicCommitRequest) error {
	if s == nil || s.client == nil {
		return nil
	}
	reqID := strings.TrimSpace(req.RequestID)
	resField := reservationField(reqID)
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
	commitExpiresStr := "0"
	eventIDStr := "0"
	var keyTTLMS int64
	createdAt := req.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	if req.EventID > 0 && (req.Tokens > 0 || req.CostUSD > 0) {
		rounded := roundUSD(req.CostUSD)
		commitExpiresMS := now.UTC().Add(commitTTL).UnixMilli()
		commitField = fmt.Sprintf("committed:%d", req.EventID)
		commitPayload = packCommittedPayload(req.Tokens, usdToMicros(rounded), createdAt.UTC().UnixMilli(), commitExpiresMS)
		commitExpiresStr = strconv.FormatInt(commitExpiresMS, 10)
		eventIDStr = strconv.FormatInt(req.EventID, 10)
		keyTTLMS = (commitTTL + 15*time.Second).Milliseconds()
	}
	if keepFlag == 1 && commitField == "" {
		return nil
	}
	if keepFlag == 0 && resField == "" && commitField == "" {
		return nil
	}
	if err := redisCommitBudgetScript.Run(
		ctx,
		s.client,
		s.reservationKeys(req.TenantID, req.KnowledgeBaseID),
		resField,
		keepFlag,
		commitField,
		commitPayload,
		commitExpiresStr,
		eventIDStr,
		keyTTLMS,
		strconv.FormatInt(now.UTC().UnixMilli(), 10),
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
	resField := reservationField(reqID)
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	costMicros := usdToMicros(roundUSD(costUSD))
	expiresAtMS := now.UTC().Add(ttl).UnixMilli()
	payload := packReservationPayload(tokens, costMicros, expiresAtMS)
	keyTTLMS := (ttl + 30*time.Second).Milliseconds()
	if err := redisReserveBudgetScript.Run(
		ctx,
		s.client,
		s.reservationKeys(tenantID, kbID)[:3],
		resField,
		payload,
		strconv.FormatInt(expiresAtMS, 10),
		keyTTLMS,
		strconv.FormatInt(now.UTC().UnixMilli(), 10),
		tokens,
		costMicros,
	).Err(); err != nil {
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
	resField := reservationField(reqID)
	if err := redisReleaseBudgetScript.Run(
		ctx,
		s.client,
		s.reservationKeys(tenantID, kbID)[:3],
		resField,
	).Err(); err != nil {
		return fmt.Errorf("redis release budget reservation: %w", err)
	}
	return nil
}

func (s *RedisBudgetStore) Clear(ctx context.Context, tenantID, kbID string) error {
	if s == nil || s.client == nil {
		return nil
	}
	if err := s.client.Del(ctx, s.reservationKeys(tenantID, kbID)...).Err(); err != nil {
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
