package redispubsub

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// DefaultPublishTimeout bounds best-effort invalidation PUBLISH calls.
	DefaultPublishTimeout = 200 * time.Millisecond
	// DefaultSubscribeTimeout bounds initial and reconnect SUBSCRIBE handshakes.
	DefaultSubscribeTimeout = 5 * time.Second
	// DefaultReconnectBase is the initial backoff delay when re-subscribing.
	DefaultReconnectBase = 100 * time.Millisecond
	// DefaultReconnectMax caps exponential reconnect backoff.
	DefaultReconnectMax = 5 * time.Second
)

// InvalidationBus broadcasts per-tenant cache invalidations to peer replicas.
// Implementations must be safe for concurrent use.
type InvalidationBus interface {
	Publish(ctx context.Context, tenantID string) error
}

// Invalidator publishes tenant invalidation events over Redis/Valkey Pub/Sub
// using a redis.UniversalClient (single node or Sentinel).
type Invalidator struct {
	client  redis.UniversalClient
	channel string
}

// NewInvalidator wraps an existing redis.UniversalClient for cache
// invalidation on channel. Returns nil when client is nil or channel is blank.
func NewInvalidator(client redis.UniversalClient, channel string) *Invalidator {
	if client == nil {
		return nil
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		return nil
	}
	return &Invalidator{client: client, channel: ch}
}

// Publish emits a tenant invalidation message to the Redis/Valkey channel.
func (r *Invalidator) Publish(ctx context.Context, tenantID string) error {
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
func (r *Invalidator) Client() redis.UniversalClient {
	if r == nil {
		return nil
	}
	return r.client
}

// Channel returns the Pub/Sub channel name.
func (r *Invalidator) Channel() string {
	if r == nil {
		return ""
	}
	return r.channel
}

// Close closes the underlying Redis client.
func (r *Invalidator) Close() error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Close()
}

// SubscriberConfig configures a TenantInvalidator's Pub/Sub channel, logging,
// timeouts, reconnect delays, and cache eviction callbacks.
type SubscriberConfig struct {
	Channel           string
	ErrorPrefix       string
	ReconnectLogEvent string
	PublishTimeout    time.Duration
	SubscribeTimeout  time.Duration
	ReconnectBase     time.Duration
	ReconnectMax      time.Duration
	OnTenant          func(tenantID string)
	OnReset           func()
}

// TenantInvalidator coordinates cross-replica per-tenant cache invalidation
// over Redis/Valkey Pub/Sub with serialized Start/Stop lifecycle management
// and exponential-backoff reconnection.
type TenantInvalidator struct {
	cfg SubscriberConfig

	lifecycleMu sync.Mutex

	mu            sync.RWMutex
	bus           InvalidationBus
	client        redis.UniversalClient
	subCancel     context.CancelFunc
	subDone       chan struct{}
	activePubSub  *redis.PubSub
	reconnectBase time.Duration
	reconnectMax  time.Duration
}

// NewTenantInvalidator constructs a TenantInvalidator with sensible defaults
// for omitted timeouts, delays, and log/error labels.
func NewTenantInvalidator(cfg SubscriberConfig) *TenantInvalidator {
	cfg.Channel = strings.TrimSpace(cfg.Channel)
	cfg.ErrorPrefix = strings.TrimSpace(cfg.ErrorPrefix)
	if cfg.ErrorPrefix == "" {
		cfg.ErrorPrefix = "subscribe invalidation channel"
	}
	cfg.ReconnectLogEvent = strings.TrimSpace(cfg.ReconnectLogEvent)
	if cfg.ReconnectLogEvent == "" {
		cfg.ReconnectLogEvent = "invalidation_pubsub_reconnecting"
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = DefaultPublishTimeout
	}
	if cfg.SubscribeTimeout <= 0 {
		cfg.SubscribeTimeout = DefaultSubscribeTimeout
	}
	if cfg.ReconnectBase <= 0 {
		cfg.ReconnectBase = DefaultReconnectBase
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = DefaultReconnectMax
	}
	if cfg.ReconnectMax < cfg.ReconnectBase {
		cfg.ReconnectMax = cfg.ReconnectBase
	}
	return &TenantInvalidator{
		cfg:           cfg,
		reconnectBase: cfg.ReconnectBase,
		reconnectMax:  cfg.ReconnectMax,
	}
}

// SetBus configures a custom InvalidationBus for publishing invalidations.
// When bus is an *Invalidator, its underlying client is also attached for
// subscribing.
func (t *TenantInvalidator) SetBus(bus InvalidationBus) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.bus = bus
	if ri, ok := bus.(*Invalidator); ok && ri != nil {
		t.client = ri.Client()
	}
	t.mu.Unlock()
}

// SetClient attaches a Redis/Valkey client for both publishing and subscribing
// to tenant invalidations. Passing nil disables both.
func (t *TenantInvalidator) SetClient(client redis.UniversalClient) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.client = client
	if client != nil {
		t.bus = NewInvalidator(client, t.cfg.Channel)
	} else {
		t.bus = nil
	}
	t.mu.Unlock()
}

// SetReconnectDelays overrides the base and max reconnect backoff delays.
func (t *TenantInvalidator) SetReconnectDelays(base, max time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if base > 0 {
		t.reconnectBase = base
	}
	if max > 0 {
		t.reconnectMax = max
	}
	if t.reconnectMax < t.reconnectBase {
		t.reconnectMax = t.reconnectBase
	}
	t.mu.Unlock()
}

// Start subscribes to the configured channel and processes tenant invalidation
// messages until ctx is cancelled or Stop is called. Concurrent Start/Stop
// calls are serialized so no background goroutine can leak.
func (t *TenantInvalidator) Start(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()

	t.stopLocked()

	t.mu.RLock()
	client := t.client
	t.mu.RUnlock()
	if client == nil || t.cfg.Channel == "" {
		return nil
	}

	subCtx, cancel := context.WithCancel(ctx)
	pubsub := client.Subscribe(subCtx, t.cfg.Channel)
	if err := ReceiveSubscribeAck(subCtx, pubsub, t.cfg.SubscribeTimeout); err != nil {
		_ = pubsub.Close()
		cancel()
		return fmt.Errorf("%s %s: %w", t.cfg.ErrorPrefix, t.cfg.Channel, err)
	}

	done := make(chan struct{})
	t.mu.Lock()
	t.subCancel = cancel
	t.subDone = done
	t.activePubSub = pubsub
	t.mu.Unlock()

	go t.runLoop(subCtx, client, pubsub, done)
	return nil
}

// Stop cancels any running Pub/Sub subscriber and waits for its goroutine to
// exit cleanly.
func (t *TenantInvalidator) Stop() {
	if t == nil {
		return
	}
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	t.stopLocked()
}

// Publish broadcasts a per-tenant invalidation message bounded by
// SubscriberConfig.PublishTimeout.
func (t *TenantInvalidator) Publish(ctx context.Context, tenantID string) error {
	if t == nil {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil
	}
	t.mu.RLock()
	bus := t.bus
	t.mu.RUnlock()
	if bus == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pubCtx, cancel := context.WithTimeout(ctx, t.cfg.PublishTimeout)
	defer cancel()
	return bus.Publish(pubCtx, tenantID)
}

func (t *TenantInvalidator) stopLocked() {
	t.mu.Lock()
	cancel := t.subCancel
	done := t.subDone
	t.subCancel = nil
	t.subDone = nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (t *TenantInvalidator) reconnectDelays() (time.Duration, time.Duration) {
	t.mu.RLock()
	base, max := t.reconnectBase, t.reconnectMax
	t.mu.RUnlock()
	return base, max
}

func (t *TenantInvalidator) setActivePubSub(ps *redis.PubSub) {
	t.mu.Lock()
	t.activePubSub = ps
	t.mu.Unlock()
}

func (t *TenantInvalidator) notifyReset() {
	if t.cfg.OnReset != nil {
		t.cfg.OnReset()
	}
}

func (t *TenantInvalidator) consume(subCtx context.Context, pubsub *redis.PubSub) {
	ch := pubsub.ChannelWithSubscriptions()
	for {
		select {
		case <-subCtx.Done():
			return
		case raw, ok := <-ch:
			if !ok {
				return
			}
			switch ev := raw.(type) {
			case *redis.Message:
				if tid := strings.TrimSpace(ev.Payload); tid != "" && t.cfg.OnTenant != nil {
					t.cfg.OnTenant(tid)
				}
			case *redis.Subscription:
				t.notifyReset()
			}
		}
	}
}

func (t *TenantInvalidator) runLoop(subCtx context.Context, client redis.UniversalClient, initial *redis.PubSub, done chan struct{}) {
	defer close(done)
	defer t.setActivePubSub(nil)

	current := initial
	backoff, _ := t.reconnectDelays()
	for {
		if current != nil {
			t.consume(subCtx, current)
			t.setActivePubSub(nil)
			_ = current.Close()
			current = nil
		}
		if subCtx.Err() != nil {
			return
		}
		t.notifyReset()
		slog.Warn(t.cfg.ReconnectLogEvent, "channel", t.cfg.Channel, "backoff", backoff.String())
		if !sleepWithContext(subCtx, backoff) {
			return
		}
		next := client.Subscribe(subCtx, t.cfg.Channel)
		if err := ReceiveSubscribeAck(subCtx, next, t.cfg.SubscribeTimeout); err != nil {
			_ = next.Close()
			_, maxDelay := t.reconnectDelays()
			if backoff < maxDelay {
				backoff *= 2
			}
			if backoff > maxDelay {
				backoff = maxDelay
			}
			continue
		}
		t.notifyReset()
		backoff, _ = t.reconnectDelays()
		t.setActivePubSub(next)
		current = next
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
