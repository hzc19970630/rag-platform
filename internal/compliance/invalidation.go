package compliance

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// InvalidationChannel is the Redis/Valkey Pub/Sub channel used to broadcast
	// tenant egress policy mutations across API and worker replicas.
	InvalidationChannel = "rag:egress:invalidate"

	invalidationPublishTimeout = 200 * time.Millisecond
)

var (
	invalidationReconnectBaseDelay = 100 * time.Millisecond
	invalidationReconnectMaxDelay  = 5 * time.Second
)

// InvalidationBus broadcasts per-tenant egress policy cache invalidations to
// peer replicas. Implementations must be safe for concurrent use.
type InvalidationBus interface {
	Publish(ctx context.Context, tenantID string) error
}

// RedisInvalidationOptions configures direct or Valkey/Redis Sentinel
// connections for cross-replica egress policy cache invalidation.
type RedisInvalidationOptions struct {
	Addr             string
	Password         string
	SentinelAddrs    []string
	SentinelMaster   string
	SentinelPassword string
}

// RedisInvalidator publishes and subscribes to tenant egress invalidation
// events over Redis/Valkey Pub/Sub using a redis.UniversalClient.
type RedisInvalidator struct {
	client  redis.UniversalClient
	channel string
}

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
	return &RedisInvalidator{client: client, channel: ch}
}

// NewRedisClient dials a direct or Sentinel-managed Redis/Valkey client and
// verifies connectivity with PING. Returns (nil, nil) when neither Sentinel
// nor Addr is configured.
func NewRedisClient(ctx context.Context, opts RedisInvalidationOptions) (redis.UniversalClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sentinels := make([]string, 0, len(opts.SentinelAddrs))
	for _, raw := range opts.SentinelAddrs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			sentinels = append(sentinels, trimmed)
		}
	}
	var client redis.UniversalClient
	if len(sentinels) > 0 && strings.TrimSpace(opts.SentinelMaster) != "" {
		client = redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:            strings.TrimSpace(opts.SentinelMaster),
			SentinelAddrs:         sentinels,
			SentinelPassword:      opts.SentinelPassword,
			Password:              opts.Password,
			DialTimeout:           500 * time.Millisecond,
			PoolTimeout:           500 * time.Millisecond,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
	} else if addr := strings.TrimSpace(opts.Addr); addr != "" {
		client = redis.NewClient(&redis.Options{
			Addr:                  addr,
			Password:              opts.Password,
			DialTimeout:           500 * time.Millisecond,
			PoolTimeout:           500 * time.Millisecond,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		})
	} else {
		return nil, nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	err := client.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		_ = client.Close()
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

// Publish emits a tenant invalidation message to the Redis/Valkey channel.
func (r *RedisInvalidator) Publish(ctx context.Context, tenantID string) error {
	if r == nil || r.client == nil {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return r.client.Publish(ctx, r.channel, tenantID).Err()
}

// Client returns the underlying redis.UniversalClient.
func (r *RedisInvalidator) Client() redis.UniversalClient {
	if r == nil {
		return nil
	}
	return r.client
}

// Channel returns the Pub/Sub channel name.
func (r *RedisInvalidator) Channel() string {
	if r == nil {
		return ""
	}
	return r.channel
}

// Close closes the underlying Redis client.
func (r *RedisInvalidator) Close() error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Close()
}

// SetInvalidationBus configures a custom InvalidationBus for publishing
// per-tenant egress policy cache invalidations.
func (s *Service) SetInvalidationBus(bus InvalidationBus) {
	if s == nil {
		return
	}
	s.invalidationMu.Lock()
	s.invalidationBus = bus
	if ri, ok := bus.(*RedisInvalidator); ok && ri != nil {
		s.invalidationClient = ri.Client()
	}
	s.invalidationMu.Unlock()
}

// SetInvalidationClient attaches a Redis/Valkey client (single node or
// Sentinel failover) for cross-replica egress policy cache invalidation.
func (s *Service) SetInvalidationClient(client redis.UniversalClient) {
	if s == nil {
		return
	}
	s.invalidationMu.Lock()
	s.invalidationClient = client
	if client != nil {
		s.invalidationBus = NewRedisInvalidator(client, InvalidationChannel)
	} else {
		s.invalidationBus = nil
	}
	s.invalidationMu.Unlock()
}

// StartInvalidationSubscriber subscribes to InvalidationChannel so peer
// replicas evict cached egress policies immediately instead of waiting for the
// 30-second cache TTL. The background goroutine exits cleanly when ctx is
// cancelled or StopInvalidationSubscriber is called.
func (s *Service) StartInvalidationSubscriber(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.StopInvalidationSubscriber()

	s.invalidationMu.RLock()
	client := s.invalidationClient
	s.invalidationMu.RUnlock()
	if client == nil {
		return nil
	}

	subCtx, cancel := context.WithCancel(ctx)
	pubsub := client.Subscribe(subCtx, InvalidationChannel)
	handshakeCtx, handshakeCancel := context.WithTimeout(subCtx, 5*time.Second)
	_, err := pubsub.Receive(handshakeCtx)
	handshakeCancel()
	if err != nil {
		_ = pubsub.Close()
		cancel()
		return fmt.Errorf("subscribe egress invalidation channel %s: %w", InvalidationChannel, err)
	}

	done := make(chan struct{})
	s.invalidationMu.Lock()
	s.subCancel = cancel
	s.subDone = done
	s.invalidationMu.Unlock()

	go func() {
		defer close(done)
		current := pubsub
		backoff := invalidationReconnectBaseDelay
		for {
			if current != nil {
				ch := current.ChannelWithSubscriptions()
				closed := false
				for !closed {
					select {
					case <-subCtx.Done():
						_ = current.Close()
						return
					case raw, ok := <-ch:
						if !ok {
							closed = true
							break
						}
						switch ev := raw.(type) {
						case *redis.Message:
							if tid := strings.TrimSpace(ev.Payload); tid != "" {
								s.invalidateEgress(tid)
							}
						case *redis.Subscription:
							// Evict all cached egress policies on reconnect so
							// mutations broadcast during disconnection cannot linger.
							s.invalidateAllEgress()
						}
					}
				}
				_ = current.Close()
				current = nil
			}
			if subCtx.Err() != nil {
				return
			}
			s.invalidateAllEgress()
			slog.Warn("egress_invalidation_pubsub_reconnecting", "channel", InvalidationChannel, "backoff", backoff.String())
			timer := time.NewTimer(backoff)
			select {
			case <-subCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			next := client.Subscribe(subCtx, InvalidationChannel)
			hCtx, hCancel := context.WithTimeout(subCtx, 5*time.Second)
			_, subErr := next.Receive(hCtx)
			hCancel()
			if subErr != nil {
				_ = next.Close()
				if backoff < invalidationReconnectMaxDelay {
					backoff *= 2
					if backoff > invalidationReconnectMaxDelay {
						backoff = invalidationReconnectMaxDelay
					}
				}
				continue
			}
			s.invalidateAllEgress()
			backoff = invalidationReconnectBaseDelay
			current = next
		}
	}()
	return nil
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
	s.invalidationMu.Lock()
	cancel := s.subCancel
	done := s.subDone
	s.subCancel = nil
	s.subDone = nil
	s.invalidationMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *Service) publishInvalidation(ctx context.Context, tenantID string) {
	if s == nil {
		return
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return
	}
	s.invalidationMu.RLock()
	bus := s.invalidationBus
	s.invalidationMu.RUnlock()
	if bus == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pubCtx, cancel := context.WithTimeout(ctx, invalidationPublishTimeout)
	defer cancel()
	_ = bus.Publish(pubCtx, tenantID)
}
