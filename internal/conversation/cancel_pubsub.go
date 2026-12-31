package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// CancelChannel is the Redis/Valkey Pub/Sub channel used to broadcast answer
// cancellations across API and worker replicas so remote workers abort
// in-flight LLM HTTP calls immediately without waiting for the next lease
// heartbeat.
const CancelChannel = "rag:answer:cancel"

const (
	cancelSubscribeTimeout  = 5 * time.Second
	cancelReconnectInitial  = 250 * time.Millisecond
	cancelReconnectMaxDelay = 10 * time.Second
)

type cancelBroadcastPayload struct {
	TenantID  string `json:"tenantId"`
	RequestID string `json:"requestId"`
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

// PublishCancel broadcasts (tenantID, requestID) to all peer replicas.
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
	return n.client.Publish(ctx, n.channel, string(payload)).Err()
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
			ch := current.Channel()
			disconnected := false
			for !disconnected {
				select {
				case <-subCtx.Done():
					return
				case msg, ok := <-ch:
					if !ok {
						disconnected = true
						break
					}
					backoff = cancelReconnectInitial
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
