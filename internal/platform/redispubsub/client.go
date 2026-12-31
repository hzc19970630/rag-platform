// Package redispubsub consolidates direct and Sentinel-managed Redis/Valkey
// client construction, bounded Pub/Sub subscribe handshakes, and cross-replica
// tenant cache invalidation loops.
package redispubsub

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// DefaultDialTimeout is applied when ClientOptions.DialTimeout is zero.
	DefaultDialTimeout = 500 * time.Millisecond
	// DefaultPoolTimeout is applied when ClientOptions.PoolTimeout is zero.
	DefaultPoolTimeout = 500 * time.Millisecond
	// DefaultPingTimeout bounds the startup connectivity PING in NewClient.
	DefaultPingTimeout = 3 * time.Second
)

// ClientOptions configures direct or Valkey/Redis Sentinel connections.
// Leaving ReadTimeout and WriteTimeout zero preserves go-redis defaults, which
// is required for long-lived Pub/Sub subscriptions.
type ClientOptions struct {
	Addr             string
	Password         string
	SentinelAddrs    []string
	SentinelMaster   string
	SentinelPassword string

	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	PoolTimeout  time.Duration
	PingTimeout  time.Duration
}

// SentinelTarget normalizes Sentinel configuration, trimming entries and
// dropping blanks. It returns ok=true only when both master name and at least
// one Sentinel address are present.
func (o ClientOptions) SentinelTarget() (master string, addrs []string, ok bool) {
	master = strings.TrimSpace(o.SentinelMaster)
	if master == "" || len(o.SentinelAddrs) == 0 {
		return "", nil, false
	}
	addrs = make([]string, 0, len(o.SentinelAddrs))
	for _, raw := range o.SentinelAddrs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			addrs = append(addrs, trimmed)
		}
	}
	if len(addrs) == 0 {
		return "", nil, false
	}
	return master, addrs, true
}

// NewClient dials a direct or Sentinel-managed Redis/Valkey client and
// verifies connectivity with PING. Returns (nil, nil) when neither Sentinel
// nor Addr is configured.
func NewClient(ctx context.Context, opts ClientOptions) (redis.UniversalClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	poolTimeout := opts.PoolTimeout
	if poolTimeout <= 0 {
		poolTimeout = DefaultPoolTimeout
	}
	pingTimeout := opts.PingTimeout
	if pingTimeout <= 0 {
		pingTimeout = DefaultPingTimeout
	}

	var client redis.UniversalClient
	if master, sentinels, ok := opts.SentinelTarget(); ok {
		fo := &redis.FailoverOptions{
			MasterName:            master,
			SentinelAddrs:         sentinels,
			SentinelPassword:      opts.SentinelPassword,
			Password:              opts.Password,
			DialTimeout:           dialTimeout,
			PoolTimeout:           poolTimeout,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		}
		if opts.ReadTimeout != 0 {
			fo.ReadTimeout = opts.ReadTimeout
		}
		if opts.WriteTimeout != 0 {
			fo.WriteTimeout = opts.WriteTimeout
		}
		client = redis.NewFailoverClient(fo)
	} else if addr := strings.TrimSpace(opts.Addr); addr != "" {
		ro := &redis.Options{
			Addr:                  addr,
			Password:              opts.Password,
			DialTimeout:           dialTimeout,
			PoolTimeout:           poolTimeout,
			MaxRetries:            1,
			ContextTimeoutEnabled: true,
		}
		if opts.ReadTimeout != 0 {
			ro.ReadTimeout = opts.ReadTimeout
		}
		if opts.WriteTimeout != 0 {
			ro.WriteTimeout = opts.WriteTimeout
		}
		client = redis.NewClient(ro)
	} else {
		return nil, nil
	}

	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	err := client.Ping(pingCtx).Err()
	cancel()
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// ReceiveSubscribeAck waits for the initial Redis SUBSCRIBE confirmation with
// a hard socket read timeout AND aborts immediately if ctx is cancelled.
// go-redis PubSub.Receive ignores ctx deadlines on the underlying socket read,
// so ReceiveTimeout + close-on-cancel prevents stalled brokers from hanging
// process startup or graceful shutdown. The cancel watcher goroutine is joined
// before returning so it can never close pubsub after a successful handshake.
func ReceiveSubscribeAck(ctx context.Context, pubsub *redis.PubSub, timeout time.Duration) error {
	if pubsub == nil {
		return errors.New("redis pubsub is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultSubscribeTimeout
	}
	if err := ctx.Err(); err != nil {
		_ = pubsub.Close()
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = pubsub.Close()
			return context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}

	stopWatch := make(chan struct{})
	watcherDone := make(chan struct{})
	var closedByCancel atomic.Bool
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			closedByCancel.Store(true)
			_ = pubsub.Close()
		case <-stopWatch:
		}
	}()

	_, err := pubsub.ReceiveTimeout(ctx, timeout)
	close(stopWatch)
	<-watcherDone

	if err != nil {
		if closedByCancel.Load() {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
		}
		return err
	}
	if closedByCancel.Load() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return context.Canceled
	}
	return ctx.Err()
}
