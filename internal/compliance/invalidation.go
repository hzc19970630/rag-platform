package compliance

import (
	"context"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/redispubsub"
	"github.com/redis/go-redis/v9"
)

const (
	// InvalidationChannel is the Redis/Valkey Pub/Sub channel used to broadcast
	// tenant egress policy mutations across API and worker replicas.
	InvalidationChannel = "rag:egress:invalidate"
)

// InvalidationBus broadcasts per-tenant egress policy cache invalidations to
// peer replicas. Implementations must be safe for concurrent use.
type InvalidationBus = redispubsub.InvalidationBus

// RedisInvalidationOptions configures direct or Valkey/Redis Sentinel
// connections for cross-replica egress policy cache invalidation.
type RedisInvalidationOptions = redispubsub.ClientOptions

// RedisInvalidator publishes and subscribes to tenant egress invalidation
// events over Redis/Valkey Pub/Sub using a redis.UniversalClient.
type RedisInvalidator = redispubsub.Invalidator

// NewRedisInvalidator wraps an existing redis.UniversalClient for egress cache
// invalidation on channel (defaulting to InvalidationChannel when empty).
func NewRedisInvalidator(client redis.UniversalClient, channel string) *RedisInvalidator {
	if client == nil {
		return nil
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = InvalidationChannel
	}
	return redispubsub.NewInvalidator(client, ch)
}

// NewRedisClient dials a direct or Sentinel-managed Redis/Valkey client and
// verifies connectivity with PING. Returns (nil, nil) when neither Sentinel
// nor Addr is configured.
func NewRedisClient(ctx context.Context, opts RedisInvalidationOptions) (redis.UniversalClient, error) {
	client, err := redispubsub.NewClient(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("connect egress invalidation redis: %w", err)
	}
	return client, nil
}

// NewRedisInvalidatorWithOptions creates a RedisInvalidator from direct or
// Sentinel Redis options. Returns (nil, nil) when Redis is not configured.
func NewRedisInvalidatorWithOptions(ctx context.Context, opts RedisInvalidationOptions, channel string) (*RedisInvalidator, error) {
	client, err := NewRedisClient(ctx, opts)
	if err != nil || client == nil {
		return nil, err
	}
	return NewRedisInvalidator(client, channel), nil
}

// SetInvalidationBus configures a custom InvalidationBus for publishing
// per-tenant egress policy cache invalidations.
func (s *Service) SetInvalidationBus(bus InvalidationBus) {
	if s == nil {
		return
	}
	s.invalidation.SetBus(bus)
}

// SetInvalidationClient attaches a Redis/Valkey client (single node or
// Sentinel failover) for cross-replica egress policy cache invalidation.
func (s *Service) SetInvalidationClient(client redis.UniversalClient) {
	if s == nil {
		return
	}
	s.invalidation.SetClient(client)
}

// StartInvalidationSubscriber subscribes to InvalidationChannel so peer
// replicas evict cached egress policies immediately instead of waiting for the
// 30-second cache TTL. The background goroutine exits cleanly when ctx is
// cancelled or StopInvalidationSubscriber is called.
func (s *Service) StartInvalidationSubscriber(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.invalidation.Start(ctx)
}

func (s *Service) invalidateAllEgress() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.egressCache)
	s.mu.Unlock()
}

// StopInvalidationSubscriber cancels any running Pub/Sub subscriber and waits
// for its goroutine to exit.
func (s *Service) StopInvalidationSubscriber() {
	if s == nil {
		return
	}
	s.invalidation.Stop()
}

func (s *Service) publishInvalidation(ctx context.Context, tenantID string) {
	if s == nil {
		return
	}
	_ = s.invalidation.Publish(ctx, tenantID)
}
