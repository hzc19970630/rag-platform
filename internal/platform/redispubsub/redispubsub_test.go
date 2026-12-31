package redispubsub

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/redispubsub/pubsubtest"
	"github.com/redis/go-redis/v9"
)

func TestClientOptionsSentinelTarget(t *testing.T) {
	if m, addrs, ok := (ClientOptions{}).SentinelTarget(); ok || m != "" || addrs != nil {
		t.Fatalf("empty SentinelTarget = (%q, %v, %v), want empty/false", m, addrs, ok)
	}
	if _, _, ok := (ClientOptions{SentinelMaster: "master", SentinelAddrs: []string{"  ", ""}}).SentinelTarget(); ok {
		t.Fatal("blank SentinelAddrs must return ok=false")
	}
	if _, _, ok := (ClientOptions{SentinelMaster: "  ", SentinelAddrs: []string{"s1:26379"}}).SentinelTarget(); ok {
		t.Fatal("blank SentinelMaster must return ok=false")
	}
	master, addrs, ok := (ClientOptions{
		SentinelMaster: " rag-primary ",
		SentinelAddrs:  []string{" s1:26379 ", "", "  ", "s2:26379"},
	}).SentinelTarget()
	if !ok || master != "rag-primary" || len(addrs) != 2 || addrs[0] != "s1:26379" || addrs[1] != "s2:26379" {
		t.Fatalf("SentinelTarget = (%q, %v, %v)", master, addrs, ok)
	}
}

func TestNewClientDirectEmptyInvalidAndCustomTimeouts(t *testing.T) {
	// Empty config returns (nil, nil) cleanly even with nil ctx.
	client, err := NewClient(nil, ClientOptions{})
	if err != nil || client != nil {
		t.Fatalf("NewClient(empty) = (%v, %v), want (nil, nil)", client, err)
	}

	// Unreachable direct address closes client and returns error.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c, err := NewClient(ctx, ClientOptions{
		Addr:        "127.0.0.1:1",
		DialTimeout: 50 * time.Millisecond,
		PingTimeout: 200 * time.Millisecond,
	}); err == nil || c != nil {
		t.Fatalf("NewClient(unreachable direct) = (%v, %v), want error", c, err)
	}

	// Unreachable Sentinel returns error with custom ReadTimeout/WriteTimeout applied.
	if c, err := NewClient(ctx, ClientOptions{
		SentinelMaster: "rag-primary",
		SentinelAddrs:  []string{"127.0.0.1:1"},
		DialTimeout:    50 * time.Millisecond,
		ReadTimeout:    100 * time.Millisecond,
		WriteTimeout:   100 * time.Millisecond,
		PoolTimeout:    100 * time.Millisecond,
		PingTimeout:    200 * time.Millisecond,
	}); err == nil || c != nil {
		t.Fatalf("NewClient(unreachable sentinel) = (%v, %v), want error", c, err)
	}

	// Live direct broker with custom ReadTimeout/WriteTimeout succeeds and passes PING.
	broker := pubsubtest.Start(t)
	live, err := NewClient(context.Background(), ClientOptions{
		Addr:         broker.Addr(),
		ReadTimeout:  500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond,
	})
	if err != nil || live == nil {
		t.Fatalf("NewClient(live) = (%v, %v)", live, err)
	}
	defer live.Close()
	if err := live.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("live client PING failed: %v", err)
	}
}

func startStalledSubscribeBroker(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stalled broker: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					upper := strings.ToUpper(strings.TrimSpace(line))
					switch upper {
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command\r\n"))
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "CLIENT":
						_, _ = c.Write([]byte("+OK\r\n"))
					}
					// Intentionally never reply to SUBSCRIBE so ReceiveTimeout blocks until timeout or close.
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestReceiveSubscribeAckSuccessCancelAndTimeout(t *testing.T) {
	if err := ReceiveSubscribeAck(context.Background(), nil, time.Second); err == nil {
		t.Fatal("ReceiveSubscribeAck(nil pubsub) must return error")
	}

	// 1. Success on live broker (including nil ctx and zero timeout defaults).
	broker := pubsubtest.Start(t)
	liveClient, err := NewClient(context.Background(), ClientOptions{Addr: broker.Addr()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer liveClient.Close()

	ps := liveClient.Subscribe(context.Background(), "test:ack")
	if err := ReceiveSubscribeAck(nil, ps, 0); err != nil {
		t.Fatalf("ReceiveSubscribeAck(live) = %v, want nil", err)
	}
	_ = ps.Close()

	// 2. Pre-cancelled context returns immediately and closes pubsub.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	psPre := liveClient.Subscribe(context.Background(), "test:precancel")
	if err := ReceiveSubscribeAck(preCanceled, psPre, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReceiveSubscribeAck(pre-canceled) = %v, want context.Canceled", err)
	}

	// 3. Stalled broker: ctx cancellation aborts promptly well before the 5s socket timeout.
	stalledAddr := startStalledSubscribeBroker(t)
	stalledClient := redis.NewClient(&redis.Options{
		Addr:                  stalledAddr,
		Protocol:              2,
		MaxRetries:            -1,
		ContextTimeoutEnabled: true,
	})
	defer stalledClient.Close()

	cancelCtx, cancel := context.WithCancel(context.Background())
	psCancel := stalledClient.Subscribe(cancelCtx, "test:stalled:cancel")
	defer psCancel.Close()
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := ReceiveSubscribeAck(cancelCtx, psCancel, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReceiveSubscribeAck(in-flight cancel) = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ReceiveSubscribeAck(ctx cancel) hung for %v", elapsed)
	}

	// 4. Stalled broker: hard socket timeout aborts promptly when ctx is not cancelled.
	psTimeout := stalledClient.Subscribe(context.Background(), "test:stalled:timeout")
	defer psTimeout.Close()
	start = time.Now()
	if err := ReceiveSubscribeAck(context.Background(), psTimeout, 80*time.Millisecond); err == nil {
		t.Fatal("expected timeout error on stalled broker")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ReceiveSubscribeAck(timeout) hung for %v", elapsed)
	}

	// 5. Shorter ctx deadline clamps timeout.
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer dlCancel()
	psDL := stalledClient.Subscribe(dlCtx, "test:stalled:deadline")
	defer psDL.Close()
	start = time.Now()
	if err := ReceiveSubscribeAck(dlCtx, psDL, 5*time.Second); err == nil {
		t.Fatal("expected deadline error on stalled broker")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ReceiveSubscribeAck(deadline) hung for %v", elapsed)
	}
}

func TestInvalidatorNilGuardsAndPublish(t *testing.T) {
	var nilInv *Invalidator
	if nilInv.Client() != nil || nilInv.Channel() != "" || nilInv.Close() != nil {
		t.Fatal("nil Invalidator accessors must be no-op")
	}
	if err := nilInv.Publish(context.Background(), "t-1"); err != nil {
		t.Fatalf("nil Invalidator Publish = %v, want nil", err)
	}
	if got := NewInvalidator(nil, "ch"); got != nil {
		t.Fatalf("NewInvalidator(nil) = %v, want nil", got)
	}

	broker := pubsubtest.Start(t)
	client, err := NewClient(context.Background(), ClientOptions{Addr: broker.Addr()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if got := NewInvalidator(client, "   "); got != nil {
		t.Fatalf("NewInvalidator(blank channel) = %v, want nil", got)
	}

	inv := NewInvalidator(client, " rag:test:inv ")
	if inv == nil || inv.Channel() != "rag:test:inv" || inv.Client() != client {
		t.Fatalf("unexpected Invalidator: %+v", inv)
	}
	if err := inv.Publish(nil, "   "); err != nil {
		t.Fatalf("Publish(blank tenant) = %v, want nil", err)
	}
	if err := inv.Publish(nil, "tenant-a"); err != nil {
		t.Fatalf("Publish(tenant-a) = %v, want nil", err)
	}
	if err := inv.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

type blockingBus struct {
	calls atomic.Int32
}

func (b *blockingBus) Publish(ctx context.Context, _ string) error {
	b.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

func TestTenantInvalidatorLifecycleEvictionReconnectBackoffAndConcurrency(t *testing.T) {
	// Nil receiver guards.
	var nilTI *TenantInvalidator
	nilTI.SetBus(nil)
	nilTI.SetClient(nil)
	nilTI.SetReconnectDelays(10*time.Millisecond, 50*time.Millisecond)
	nilTI.Stop()
	if err := nilTI.Start(context.Background()); err != nil {
		t.Fatalf("nil Start = %v, want nil", err)
	}
	if err := nilTI.Publish(context.Background(), "t-1"); err != nil {
		t.Fatalf("nil Publish = %v, want nil", err)
	}

	broker := pubsubtest.Start(t)
	subClient, err := NewClient(context.Background(), ClientOptions{Addr: broker.Addr()})
	if err != nil {
		t.Fatalf("NewClient(sub): %v", err)
	}
	defer subClient.Close()
	pubClient, err := NewClient(context.Background(), ClientOptions{Addr: broker.Addr()})
	if err != nil {
		t.Fatalf("NewClient(pub): %v", err)
	}
	defer pubClient.Close()

	var (
		mu      sync.Mutex
		evicted []string
		resets  atomic.Int32
	)
	ti := NewTenantInvalidator(SubscriberConfig{
		Channel:        "rag:test:tenant",
		PublishTimeout: 80 * time.Millisecond,
		ReconnectBase:  15 * time.Millisecond,
		ReconnectMax:   40 * time.Millisecond,
		OnTenant: func(tid string) {
			mu.Lock()
			evicted = append(evicted, tid)
			mu.Unlock()
		},
		OnReset: func() {
			resets.Add(1)
		},
	})

	// No client attached: Start/Publish are clean no-ops.
	if err := ti.Start(nil); err != nil {
		t.Fatalf("Start(no client) = %v, want nil", err)
	}
	if err := ti.Publish(nil, "t-1"); err != nil {
		t.Fatalf("Publish(no bus) = %v, want nil", err)
	}

	// Attach via SetBus(*Invalidator) and override reconnect delays.
	ti.SetBus(NewInvalidator(subClient, "rag:test:tenant"))
	ti.SetReconnectDelays(15*time.Millisecond, 40*time.Millisecond)

	// Concurrent Start calls must serialize cleanly without leaking goroutines.
	var startWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		startWG.Add(1)
		go func() {
			defer startWG.Done()
			if err := ti.Start(context.Background()); err != nil {
				t.Errorf("concurrent Start failed: %v", err)
			}
		}()
	}
	startWG.Wait()
	defer ti.Stop()

	// Publish tenant ID from peer -> OnTenant receives it.
	pubInv := NewInvalidator(pubClient, "rag:test:tenant")
	if err := pubInv.Publish(context.Background(), "tenant-42"); err != nil {
		t.Fatalf("peer publish: %v", err)
	}
	waitFor(t, 2*time.Second, "tenant-42 eviction", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, id := range evicted {
			if id == "tenant-42" {
				return true
			}
		}
		return false
	})

	// DropSubscribers triggers internal go-redis reconnect -> *redis.Subscription -> OnReset.
	beforeDrop := resets.Load()
	broker.DropSubscribers()
	waitFor(t, 3*time.Second, "reset on subscriber drop", func() bool {
		return resets.Load() > beforeDrop
	})

	// Force active PubSub channel close during a full broker outage so runLoop
	// exercises OnReset before sleep, exponential backoff on failed reconnect,
	// recovery after SetOutage(false), and OnReset on reconnect success.
	beforeOutage := resets.Load()
	broker.SetOutage(true)
	ti.mu.RLock()
	active := ti.activePubSub
	ti.mu.RUnlock()
	if active != nil {
		_ = active.Close()
	}
	// Let at least 2 backoff retries fail while outage is active (15ms + 30ms + 40ms).
	time.Sleep(120 * time.Millisecond)
	broker.SetOutage(false)

	// Wait for post-outage reconnect + full reset and verify live delivery resumes.
	waitFor(t, 4*time.Second, "post-outage delivery", func() bool {
		_ = pubInv.Publish(context.Background(), "tenant-recovered")
		mu.Lock()
		defer mu.Unlock()
		for _, id := range evicted {
			if id == "tenant-recovered" {
				return true
			}
		}
		return false
	})
	if resets.Load() < beforeOutage+2 {
		t.Fatalf("expected OnReset before sleep and after reconnect, before=%d after=%d", beforeOutage, resets.Load())
	}

	// Blocking custom bus is bounded by PublishTimeout.
	bb := &blockingBus{}
	ti.SetBus(bb)
	start := time.Now()
	if err := ti.Publish(nil, "tenant-timeout"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Publish(blocking bus) = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Publish(blocking bus) blocked too long: %v", elapsed)
	}
	if bb.calls.Load() != 1 {
		t.Fatalf("blocking bus calls = %d, want 1", bb.calls.Load())
	}

	// Blank tenant ID is a no-op.
	if err := ti.Publish(context.Background(), "   "); err != nil {
		t.Fatalf("Publish(blank) = %v, want nil", err)
	}

	// Blank channel disables subscriber cleanly without subscribing to "".
	blankChan := NewTenantInvalidator(SubscriberConfig{})
	blankChan.SetClient(pubInv.Client())
	if err := blankChan.Start(context.Background()); err != nil {
		t.Fatalf("Start(blank channel) = %v, want nil", err)
	}

	// Clearing client disables subscriber cleanly; unreachable client returns formatted error.
	ti.SetClient(nil)
	if err := ti.Start(context.Background()); err != nil {
		t.Fatalf("Start(cleared client) = %v, want nil", err)
	}
	badClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 50 * time.Millisecond, MaxRetries: -1})
	defer badClient.Close()
	ti.SetClient(badClient)
	failCtx, cancelFail := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelFail()
	if err := ti.Start(failCtx); err == nil || !strings.Contains(err.Error(), "subscribe invalidation channel rag:test:tenant") {
		t.Fatalf("Start(unreachable) = %v, want formatted subscribe error", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
