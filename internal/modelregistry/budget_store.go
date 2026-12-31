package modelregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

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

type redisBudgetReservationPayload struct {
	Operation   string  `json:"op,omitempty"`
	Tokens      int64   `json:"tokens"`
	CostUSD     float64 `json:"costUsd"`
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
		tokens += item.Tokens
		cost += item.CostUSD
	}
	if len(expired) > 0 {
		_ = s.client.HDel(ctx, key, expired...).Err()
	}
	return tokens, roundUSD(cost), nil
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
	payload, err := json.Marshal(redisBudgetReservationPayload{
		Operation:   strings.TrimSpace(operation),
		Tokens:      tokens,
		CostUSD:     roundUSD(costUSD),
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
