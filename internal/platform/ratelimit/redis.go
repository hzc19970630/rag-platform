package ratelimit

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const defaultRedisOpTimeout = 200 * time.Millisecond

var fixedWindowScript = redis.NewScript(`
local current = redis.call("INCR", KEYS[1])
if current == 1 or redis.call("PTTL", KEYS[1]) < 0 then
	redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return current
`)

// RedisLimiter shares per-key fixed-window counters across API replicas in
// Redis/Valkey. When Redis is temporarily unreachable, it degrades to a bounded
// local MemoryLimiter instead of dropping limits or rejecting traffic.
type RedisLimiter struct {
	client   redis.Scripter
	closer   io.Closer
	limit    int
	window   time.Duration
	timeout  time.Duration
	prefix   string
	now      func() time.Time
	fallback *MemoryLimiter
	logger   *slog.Logger
}

// NewRedis constructs a distributed limiter over an existing Redis client.
func NewRedis(client redis.Scripter, limit int, logger *slog.Logger) *RedisLimiter {
	if logger == nil {
		logger = slog.Default()
	}
	return &RedisLimiter{
		client:   client,
		limit:    limit,
		window:   time.Minute,
		timeout:  defaultRedisOpTimeout,
		prefix:   "rag:ratelimit",
		now:      time.Now,
		fallback: New(limit),
		logger:   logger,
	}
}

// NewRedisFromAddr connects to Redis/Valkey and verifies connectivity with PING.
func NewRedisFromAddr(ctx context.Context, addr, password string, limit int, logger *slog.Logger) (*RedisLimiter, error) {
	if strings.TrimSpace(addr) == "" {
		return nil, fmt.Errorf("redis address is required for distributed rate limiter")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := redis.NewClient(&redis.Options{Addr: addr, Password: password})
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("connect rate limit redis: %w", err)
	}
	limiter := NewRedis(client, limit, logger)
	limiter.closer = client
	return limiter, nil
}

// Allow increments the shared fixed-window bucket in Redis for key using the
// limiter's default budget. A non-positive limit disables limiting.
func (r *RedisLimiter) Allow(key string) bool {
	if r == nil {
		return true
	}
	allowed, _ := r.AllowWithLimit(key, r.limit)
	return allowed
}

// AllowWithLimit enforces an explicit fixed-window limit for key in Redis,
// falling back to local memory if Redis is unreachable.
func (r *RedisLimiter) AllowWithLimit(key string, limit int) (bool, time.Duration) {
	if r == nil || limit <= 0 {
		return true, 0
	}
	if r.client == nil {
		return r.fallback.AllowWithLimit(key, limit)
	}
	window := r.window
	if window <= 0 {
		window = time.Minute
	}
	windowSeconds := int64(window / time.Second)
	if windowSeconds <= 0 {
		windowSeconds = 1
	}
	now := r.now()
	unixNow := now.Unix()
	bucket := unixNow / windowSeconds
	redisKey := fmt.Sprintf("%s:%s:%d", r.prefix, key, bucket)
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer cancel()
	count, err := fixedWindowScript.Run(ctx, r.client, []string{redisKey}, window.Milliseconds()).Int()
	if err != nil {
		r.logger.Warn("redis rate limiter unavailable, falling back to local memory", "key", key, "error", err)
		return r.fallback.AllowWithLimit(key, limit)
	}
	if count <= limit {
		return true, 0
	}
	remainingSeconds := windowSeconds - (unixNow % windowSeconds)
	if remainingSeconds < 1 {
		remainingSeconds = 1
	}
	return false, time.Duration(remainingSeconds) * time.Second
}

// RetryAfter reports how long the caller should wait before the window resets.
func (r *RedisLimiter) RetryAfter() time.Duration {
	if r == nil {
		return 0
	}
	return r.window
}

// Close releases the underlying Redis client when owned by this limiter.
func (r *RedisLimiter) Close() error {
	if r == nil || r.closer == nil {
		return nil
	}
	return r.closer.Close()
}
