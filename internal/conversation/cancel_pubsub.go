package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// CancelChannel is the Redis/Valkey Pub/Sub channel used to broadcast answer
// cancellations across API and worker replicas so remote workers abort
// in-flight LLM HTTP calls immediately without waiting for the next lease
// heartbeat.
const CancelChannel = "rag:answer:cancel"

const (
	cancelMarkerPrefix      = "rag:answer:cancelled:"
	cancelMarkerTTL         = 300 * time.Second
	cancelMarkerCheckBudget = 250 * time.Millisecond
	cancelReconcileBatch    = 200
	liveDeltaChannelPrefix  = "rag:answer:delta:"
	liveDeltaPublishTimeout = 150 * time.Millisecond
	liveDeltaSubTimeout     = 250 * time.Millisecond
	liveDeltaChannelBuffer  = 64
	redisOpBackoffDuration  = 10 * time.Second

	cancelSubscribeTimeout  = 5 * time.Second
	cancelReconnectInitial  = 250 * time.Millisecond
	cancelReconnectMaxDelay = 10 * time.Second
)

type cancelBroadcastPayload struct {
	TenantID  string `json:"tenantId"`
	RequestID string `json:"requestId"`
}

type liveDeltaPayload struct {
	Delta string `json:"delta"`
}

func cancelMarkerKey(tenantID, requestID string) string {
	return cancelMarkerPrefix + strings.TrimSpace(tenantID) + ":" + strings.TrimSpace(requestID)
}

func liveDeltaChannel(tenantID, requestID string) string {
	return liveDeltaChannelPrefix + strings.TrimSpace(tenantID) + ":" + strings.TrimSpace(requestID)
}

// RedisCancelNotifier publishes answer cancellation signals over Redis Pub/Sub.
type RedisCancelNotifier struct {
	client  redis.UniversalClient
	channel string
}

// NewRedisCancelNotifier wraps client to broadcast cancellation signals on
// channel (defaults to CancelChannel when blank).
func NewRedisCancelNotifier(client redis.UniversalClient, channel string) *RedisCancelNotifier {
	if client == nil {
		return nil
	}
	channel = strings.TrimSpace(channel)
	if channel == "" {
		channel = CancelChannel
	}
	return &RedisCancelNotifier{client: client, channel: channel}
}

// PublishCancel persists a durable short-lived cancel marker key in Redis BEFORE
// broadcasting (tenantID, requestID) over Pub/Sub so cancellation intent survives
// Pub/Sub disconnects and worker startup races.
func (n *RedisCancelNotifier) PublishCancel(ctx context.Context, tenantID, requestID string) error {
	if n == nil || n.client == nil {
		return nil
	}
	tenantID = strings.TrimSpace(tenantID)
	requestID = strings.TrimSpace(requestID)
	if tenantID == "" || requestID == "" {
		return nil
	}
	payload, err := json.Marshal(cancelBroadcastPayload{
		TenantID:  tenantID,
		RequestID: requestID,
	})
	if err != nil {
		return fmt.Errorf("marshal cancel broadcast: %w", err)
	}
	pipe := n.client.Pipeline()
	pipe.Set(ctx, cancelMarkerKey(tenantID, requestID), "1", cancelMarkerTTL)
	pipe.Publish(ctx, n.channel, string(payload))
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	return nil
}

func (s *Service) inRedisBackoff(now time.Time) bool {
	if s == nil {
		return false
	}
	until := s.redisBackoffUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (s *Service) noteRedisFailure(now time.Time) {
	if s == nil {
		return
	}
	ttl := s.redisBackoffTTL
	if ttl <= 0 {
		ttl = redisOpBackoffDuration
	}
	s.redisBackoffUntil.Store(now.Add(ttl).UnixNano())
}

func (s *Service) noteRedisSuccess() {
	if s == nil {
		return
	}
	if s.redisBackoffUntil.Load() != 0 {
		s.redisBackoffUntil.Store(0)
	}
}

func (s *Service) hasCancelMarker(ctx context.Context, tenantID, requestID string) bool {
	if s == nil {
		return false
	}
	tenantID = strings.TrimSpace(tenantID)
	requestID = strings.TrimSpace(requestID)
	if tenantID == "" || requestID == "" {
		return false
	}
	now := time.Now()
	if s.inRedisBackoff(now) {
		return false
	}
	s.cancelMu.Lock()
	client := s.cancelClient
	s.cancelMu.Unlock()
	if client == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, cancelMarkerCheckBudget)
	defer cancel()
	val, err := client.Get(checkCtx, cancelMarkerKey(tenantID, requestID)).Result()
	if err != nil {
		if err == redis.Nil {
			s.noteRedisSuccess()
			return false
		}
		if ctx.Err() == nil {
			s.noteRedisFailure(time.Now())
			slog.Warn("answer_cancel_marker_get_failed", "tenant_id", tenantID, "request_id", requestID, "error", err)
		}
		return false
	}
	s.noteRedisSuccess()
	return strings.TrimSpace(val) == "1"
}

func (s *Service) reconcileActiveCancels(ctx context.Context) {
	if s == nil {
		return
	}
	type pair struct {
		tenantID  string
		requestID string
	}
	s.cancelMu.Lock()
	client := s.cancelClient
	var pairs []pair
	if client != nil && len(s.activeCancels) > 0 {
		pairs = make([]pair, 0, len(s.activeCancels))
		for _, entries := range s.activeCancels {
			if len(entries) == 0 {
				continue
			}
			tID := strings.TrimSpace(entries[0].tenantID)
			rID := strings.TrimSpace(entries[0].requestID)
			if tID != "" && rID != "" {
				pairs = append(pairs, pair{tenantID: tID, requestID: rID})
			}
		}
	}
	s.cancelMu.Unlock()
	if client == nil || len(pairs) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for start := 0; start < len(pairs); start += cancelReconcileBatch {
		end := start + cancelReconcileBatch
		if end > len(pairs) {
			end = len(pairs)
		}
		batch := pairs[start:end]
		keys := make([]string, len(batch))
		for i, p := range batch {
			keys[i] = cancelMarkerKey(p.tenantID, p.requestID)
		}
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		vals, err := client.MGet(checkCtx, keys...).Result()
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("answer_cancel_reconcile_failed", "count", len(keys), "error", err)
			}
			return
		}
		for i, raw := range vals {
			if i >= len(batch) || raw == nil {
				continue
			}
			var marked bool
			switch v := raw.(type) {
			case string:
				marked = strings.TrimSpace(v) == "1"
			case []byte:
				marked = strings.TrimSpace(string(v)) == "1"
			}
			if marked {
				s.CancelLocal(batch[i].tenantID, batch[i].requestID)
			}
		}
	}
}

func (s *Service) hasLiveDeltaPubSub() bool {
	if s == nil {
		return false
	}
	s.cancelMu.Lock()
	has := s.cancelClient != nil
	s.cancelMu.Unlock()
	return has
}

// publishLiveDelta broadcasts an ephemeral token delta over Redis Pub/Sub so
// async SSE tails achieve low time-to-first-token without persisting unvalidated
// text to PostgreSQL. Callers MUST only invoke this when Output DLP is confirmed
// inactive for the request's tenant/KB.
func (s *Service) publishLiveDelta(ctx context.Context, tenantID, requestID, delta string) {
	if s == nil || delta == "" {
		return
	}
	tenantID = strings.TrimSpace(tenantID)
	requestID = strings.TrimSpace(requestID)
	if tenantID == "" || requestID == "" {
		return
	}
	if s.inRedisBackoff(time.Now()) {
		return
	}
	s.cancelMu.Lock()
	client := s.cancelClient
	s.cancelMu.Unlock()
	if client == nil {
		return
	}
	payload, err := json.Marshal(liveDeltaPayload{Delta: delta})
	if err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pubCtx, cancel := context.WithTimeout(ctx, liveDeltaPublishTimeout)
	defer cancel()
	if err := client.Publish(pubCtx, liveDeltaChannel(tenantID, requestID), string(payload)).Err(); err != nil {
		if ctx.Err() == nil {
			s.noteRedisFailure(time.Now())
			slog.Warn("answer_live_delta_publish_failed", "tenant_id", tenantID, "request_id", requestID, "error", err)
		}
		return
	}
	s.noteRedisSuccess()
}

// SubscribeLiveDeltas opens an ephemeral Redis Pub/Sub subscription for
// rag:answer:delta:<tenantID>:<requestID>. The returned stop function is
// idempotent and guarantees the subscription and reader goroutine exit cleanly
// with zero leaks. When Redis Pub/Sub is unconfigured or unreachable, it
// returns (nil, noop, false) so callers fall back cleanly to DB polling.
func (s *Service) SubscribeLiveDeltas(ctx context.Context, tenantID, requestID string) (<-chan string, func(), bool) {
	noop := func() {}
	if s == nil {
		return nil, noop, false
	}
	tenantID = strings.TrimSpace(tenantID)
	requestID = strings.TrimSpace(requestID)
	if tenantID == "" || requestID == "" {
		return nil, noop, false
	}
	if s.inRedisBackoff(time.Now()) {
		return nil, noop, false
	}
	s.cancelMu.Lock()
	client := s.cancelClient
	s.cancelMu.Unlock()
	if client == nil {
		return nil, noop, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	subCtx, cancel := context.WithCancel(ctx)
	channelName := liveDeltaChannel(tenantID, requestID)
	pubsub := client.Subscribe(subCtx, channelName)
	if err := receiveSubscribeAck(subCtx, pubsub, liveDeltaSubTimeout); err != nil {
		_ = pubsub.Close()
		cancel()
		if ctx.Err() == nil {
			s.noteRedisFailure(time.Now())
		}
		return nil, noop, false
	}
	s.noteRedisSuccess()
	out := make(chan string, liveDeltaChannelBuffer)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		defer func() { _ = pubsub.Close() }()
		ch := pubsub.Channel()
		for {
			select {
			case <-subCtx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var payload liveDeltaPayload
				if err := json.Unmarshal([]byte(msg.Payload), &payload); err != nil || payload.Delta == "" {
					continue
				}
				select {
				case out <- payload.Delta:
				case <-subCtx.Done():
					return
				}
			}
		}
	}()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			_ = pubsub.Close()
			<-done
		})
	}
	return out, stop, true
}

// SetCancelClient attaches a shared Redis/Sentinel UniversalClient for
// publishing and subscribing to cross-replica answer cancellations. Passing nil
// disables remote cancel broadcasts.
func (s *Service) SetCancelClient(client redis.UniversalClient) {
	if s == nil {
		return
	}
	s.cancelMu.Lock()
	s.cancelClient = client
	if client != nil {
		s.cancelNotifier = NewRedisCancelNotifier(client, CancelChannel)
	} else {
		s.cancelNotifier = nil
	}
	s.cancelMu.Unlock()
	s.redisBackoffUntil.Store(0)
}

// receiveSubscribeAck waits for the initial Redis SUBSCRIBE confirmation with
// a hard socket read timeout AND aborts immediately if ctx is cancelled.
// go-redis PubSub.Receive ignores ctx deadlines on the underlying socket read,
// so ReceiveTimeout + close-on-cancel prevents stalled brokers from hanging
// process startup or graceful shutdown.
func receiveSubscribeAck(ctx context.Context, pubsub *redis.PubSub, timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pubsub.Close()
		case <-done:
		}
	}()
	_, err := pubsub.ReceiveTimeout(ctx, timeout)
	close(done)
	if err != nil {
		return err
	}
	return ctx.Err()
}

// StartCancelSubscriber subscribes to CancelChannel so peer API and worker
// replicas call CancelLocal immediately upon receiving a cancellation broadcast.
// The initial handshake is bounded by cancelSubscribeTimeout so a stalled Redis
// broker cannot hang process startup indefinitely.
func (s *Service) StartCancelSubscriber(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.cancelLifecycleMu.Lock()
	defer s.cancelLifecycleMu.Unlock()

	s.stopCancelSubscriberLocked()

	s.cancelMu.Lock()
	client := s.cancelClient
	s.cancelMu.Unlock()
	if client == nil {
		return nil
	}

	subCtx, cancel := context.WithCancel(ctx)
	pubsub := client.Subscribe(subCtx, CancelChannel)
	if err := receiveSubscribeAck(subCtx, pubsub, cancelSubscribeTimeout); err != nil {
		_ = pubsub.Close()
		cancel()
		return fmt.Errorf("subscribe answer cancel channel %s: %w", CancelChannel, err)
	}
	s.reconcileActiveCancels(subCtx)

	done := make(chan struct{})
	s.cancelMu.Lock()
	s.cancelSubCancel = cancel
	s.cancelSubDone = done
	s.cancelMu.Unlock()

	go func() {
		defer close(done)
		current := pubsub
		defer func() {
			if current != nil {
				_ = current.Close()
			}
		}()
		backoff := cancelReconnectInitial
		for {
			// Use ChannelWithSubscriptions so go-redis internal reconnects
			// (which silently re-send SUBSCRIBE without closing the channel)
			// still deliver a *redis.Subscription event that triggers
			// reconcileActiveCancels via MGET.
			ch := current.ChannelWithSubscriptions()
			disconnected := false
			for !disconnected {
				select {
				case <-subCtx.Done():
					return
				case rawMsg, ok := <-ch:
					if !ok {
						disconnected = true
						break
					}
					backoff = cancelReconnectInitial
					switch msg := rawMsg.(type) {
					case *redis.Subscription:
						if strings.EqualFold(msg.Kind, "subscribe") {
							s.reconcileActiveCancels(subCtx)
						}
					case *redis.Message:
						var payload cancelBroadcastPayload
						if err := json.Unmarshal([]byte(msg.Payload), &payload); err != nil {
							slog.Warn("answer_cancel_payload_invalid", "error", err)
							continue
						}
						if strings.TrimSpace(payload.TenantID) != "" && strings.TrimSpace(payload.RequestID) != "" {
							s.CancelLocal(payload.TenantID, payload.RequestID)
						}
					}
				}
			}
			_ = current.Close()
			current = nil
			if subCtx.Err() != nil {
				return
			}
			slog.Warn("answer_cancel_subscriber_disconnected", "channel", CancelChannel, "retry_in", backoff.String())
			for {
				timer := time.NewTimer(backoff)
				select {
				case <-subCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				next := client.Subscribe(subCtx, CancelChannel)
				recErr := receiveSubscribeAck(subCtx, next, cancelSubscribeTimeout)
				if recErr == nil {
					current = next
					backoff = cancelReconnectInitial
					slog.Info("answer_cancel_subscriber_reconnected", "channel", CancelChannel)
					s.reconcileActiveCancels(subCtx)
					break
				}
				_ = next.Close()
				if subCtx.Err() != nil {
					return
				}
				backoff *= 2
				if backoff > cancelReconnectMaxDelay {
					backoff = cancelReconnectMaxDelay
				}
				slog.Warn("answer_cancel_subscriber_reconnect_failed", "channel", CancelChannel, "error", recErr, "retry_in", backoff.String())
			}
		}
	}()
	return nil
}

// StopCancelSubscriber cancels any active Redis Pub/Sub cancel listener and
// waits for its goroutine to exit cleanly.
func (s *Service) StopCancelSubscriber() {
	if s == nil {
		return
	}
	s.cancelLifecycleMu.Lock()
	defer s.cancelLifecycleMu.Unlock()
	s.stopCancelSubscriberLocked()
}

func (s *Service) stopCancelSubscriberLocked() {
	s.cancelMu.Lock()
	cancel := s.cancelSubCancel
	done := s.cancelSubDone
	s.cancelSubCancel = nil
	s.cancelSubDone = nil
	s.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
