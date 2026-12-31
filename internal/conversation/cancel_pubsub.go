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

const cancelSubscribeTimeout = 5 * time.Second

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
	s.StopCancelSubscriber()

	s.cancelMu.Lock()
	client := s.cancelClient
	s.cancelMu.Unlock()
	if client == nil {
		return nil
	}

	subCtx, cancel := context.WithCancel(ctx)
	pubsub := client.Subscribe(subCtx, CancelChannel)
	handshakeCtx, handshakeCancel := context.WithTimeout(subCtx, cancelSubscribeTimeout)
	_, err := pubsub.Receive(handshakeCtx)
	handshakeCancel()
	if err != nil {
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
	}()
	return nil
}

// StopCancelSubscriber cancels any active Redis Pub/Sub cancel listener and
// waits for its goroutine to exit cleanly.
func (s *Service) StopCancelSubscriber() {
	if s == nil {
		return
	}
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
