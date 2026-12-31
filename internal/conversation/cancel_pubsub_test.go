package conversation

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type fakeCancelPubSubConn struct {
	conn net.Conn
	mu   sync.Mutex
}

func (c *fakeCancelPubSubConn) write(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.WriteString(c.conn, s)
}

func startFakeCancelRedisWithControl(t *testing.T) (string, func(), func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var (
		mu    sync.Mutex
		subs  = map[string]map[*fakeCancelPubSubConn]struct{}{}
		kv    = map[string]string{}
		conns = map[net.Conn]struct{}{}
		wg    sync.WaitGroup
	)
	dropAll := func() {
		mu.Lock()
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
	}
	stop := func() {
		_ = ln.Close()
		dropAll()
		wg.Wait()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[conn] = struct{}{}
			mu.Unlock()
			sub := &fakeCancelPubSubConn{conn: conn}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, conn)
					for _, set := range subs {
						delete(set, sub)
					}
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					argc, err := strconv.Atoi(strings.TrimSpace(line[1:]))
					if err != nil || argc <= 0 {
						return
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, err := r.ReadString('\n')
						if err != nil {
							return
						}
						size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
						if err != nil {
							return
						}
						buf := make([]byte, size+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:size]))
					}
					if len(args) == 0 {
						continue
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						sub.write("-ERR unknown command 'HELLO'\r\n")
					case "PING":
						sub.write("+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*fakeCancelPubSubConn]struct{}{}
							}
							subs[ch][sub] = struct{}{}
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "UNSUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							delete(subs[ch], sub)
							mu.Unlock()
							sub.write(fmt.Sprintf("*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx))
						}
					case "SET":
						if len(args) >= 3 {
							mu.Lock()
							kv[args[1]] = args[2]
							mu.Unlock()
						}
						sub.write("+OK\r\n")
					case "GET":
						if len(args) < 2 {
							sub.write("$-1\r\n")
							continue
						}
						mu.Lock()
						val, ok := kv[args[1]]
						mu.Unlock()
						if !ok {
							sub.write("$-1\r\n")
						} else {
							sub.write(fmt.Sprintf("$%d\r\n%s\r\n", len(val), val))
						}
					case "MGET":
						var b strings.Builder
						b.WriteString(fmt.Sprintf("*%d\r\n", len(args)-1))
						mu.Lock()
						for _, key := range args[1:] {
							if val, ok := kv[key]; ok {
								b.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(val), val))
							} else {
								b.WriteString("$-1\r\n")
							}
						}
						mu.Unlock()
						sub.write(b.String())
					case "PUBLISH":
						if len(args) < 3 {
							sub.write(":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*fakeCancelPubSubConn, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							target.write(frame)
						}
						sub.write(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						sub.write("+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), stop, dropAll
}

func startFakeCancelRedis(t *testing.T) (string, func()) {
	addr, stop, _ := startFakeCancelRedisWithControl(t)
	return addr, stop
}

func TestRedisPubSubCrossReplicaCancelAbortsRemoteWorkerImmediately(t *testing.T) {
	addr, stopBroker := startFakeCancelRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()

	// Nil receiver / nil client guards.
	var nilSvc *Service
	nilSvc.SetCancelClient(pubClient)
	if err := nilSvc.StartCancelSubscriber(context.Background()); err != nil {
		t.Fatalf("nilSvc.StartCancelSubscriber = %v", err)
	}
	nilSvc.StopCancelSubscriber()
	if got := NewRedisCancelNotifier(nil, ""); got != nil {
		t.Fatalf("NewRedisCancelNotifier(nil) = %v, want nil", got)
	}

	// Simulate API replica (publisher) and Worker replica (subscriber) sharing DB state.
	chatter := &blockingChatter{started: make(chan struct{})}
	workerSvc, _, publisher := newFailureFixture(t, chatter, 10*time.Second)
	workerSvc.SetCancelClient(subClient)
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := workerSvc.StartCancelSubscriber(subCtx); err != nil {
		t.Fatalf("worker StartCancelSubscriber: %v", err)
	}
	defer workerSvc.StopCancelSubscriber()

	// API replica has its own empty activeCancels map, only sharing stores + Redis Pub/Sub.
	apiSvc := &Service{
		jobs:     workerSvc.jobs,
		events:   workerSvc.events,
		sessions: workerSvc.sessions,
		messages: workerSvc.messages,
		authz:    workerSvc.authz,
		async:    true,
	}
	apiSvc.SetCancelClient(pubClient)

	ctx := context.Background()
	principal, _, _ := prepareFailureTask(t, workerSvc, publisher, "req-remote-pubsub-cancel")
	task := publisher.tasks[0]

	workerDone := make(chan error, 1)
	go func() { workerDone <- workerSvc.RunAnswer(ctx, task) }()
	select {
	case <-chatter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not reach LLM generation")
	}

	// Invalid Pub/Sub payload must be ignored without crashing or cancelling the worker.
	if err := pubClient.Publish(ctx, CancelChannel, "not-valid-json").Err(); err != nil {
		t.Fatalf("publish garbage: %v", err)
	}

	// API replica cancels the request -> broadcasts over Redis -> worker aborts immediately!
	res, err := apiSvc.CancelAnswer(ctx, principal, "req-remote-pubsub-cancel")
	if err != nil {
		t.Fatalf("apiSvc.CancelAnswer: %v", err)
	}
	if res.Status != AnswerJobCancelled || res.AlreadyTerminal || res.CancelledLocal {
		t.Fatalf("unexpected api cancel result = %+v (expected CancelledLocal=false on separate API replica)", res)
	}

	select {
	case runErr := <-workerDone:
		if runErr != nil {
			t.Fatalf("remote worker RunAnswer after Pub/Sub cancel = %v, want nil", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("remote worker did not abort promptly via Redis Pub/Sub cancel broadcast")
	}

	// Clearing client disables publishing cleanly and StopCancelSubscriber is idempotent.
	apiSvc.SetCancelClient(nil)
	workerSvc.StopCancelSubscriber()
	workerSvc.StopCancelSubscriber()
}

func TestCancelSubscriberReconnectsAfterConnectionDrop(t *testing.T) {
	addr, stopBroker, dropAll := startFakeCancelRedisWithControl(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()

	svc := &Service{}
	svc.SetCancelClient(subClient)
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := svc.StartCancelSubscriber(subCtx); err != nil {
		t.Fatalf("StartCancelSubscriber: %v", err)
	}
	defer svc.StopCancelSubscriber()

	// Force-close every broker TCP socket to simulate a Redis failover/restart.
	dropAll()

	// Register a local active request and wait until the subscriber reconnects and receives cancel broadcasts.
	reqCtx, _, unregister := svc.registerActiveCancel(context.Background(), "tenant-a", "user-a", "conv-1", "req-after-drop")
	defer unregister()

	notifier := NewRedisCancelNotifier(pubClient, CancelChannel)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = notifier.PublishCancel(context.Background(), "tenant-a", "req-after-drop")
		select {
		case <-reqCtx.Done():
			return
		case <-time.After(75 * time.Millisecond):
		}
	}
	t.Fatal("cancel subscriber did not reconnect and deliver cancel broadcast after connection drop")
}

func TestCancelMarkerPersistedBeforeRegisterImmediatelyCancels(t *testing.T) {
	addr, stopBroker := startFakeCancelRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	workerClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer workerClient.Close()

	// Publish cancel BEFORE worker registers the active cancel entry (simulating
	// a cancel arriving while the worker is booting or before RunAnswer/Ask registers).
	notifier := NewRedisCancelNotifier(pubClient, CancelChannel)
	if err := notifier.PublishCancel(context.Background(), "tenant-a", "req-early-cancel"); err != nil {
		t.Fatalf("PublishCancel: %v", err)
	}

	svc := &Service{}
	svc.SetCancelClient(workerClient)

	reqCtx, _, unregister := svc.registerActiveCancel(context.Background(), "tenant-a", "user-a", "conv-1", "req-early-cancel")
	defer unregister()

	select {
	case <-reqCtx.Done():
	default:
		t.Fatal("registerActiveCancel must immediately cancel when durable Redis cancel marker already exists")
	}

	// Uncancelled requests must remain active.
	otherCtx, _, unregisterOther := svc.registerActiveCancel(context.Background(), "tenant-a", "user-a", "conv-1", "req-not-cancelled")
	defer unregisterOther()
	if otherCtx.Err() != nil {
		t.Fatalf("unrelated request should not be cancelled, got %v", otherCtx.Err())
	}
}

func TestCancelMarkerReconciledViaMGETAfterPubSubDisconnect(t *testing.T) {
	addr, stopBroker, dropAll := startFakeCancelRedisWithControl(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()

	svc := &Service{}
	svc.SetCancelClient(subClient)
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	if err := svc.StartCancelSubscriber(subCtx); err != nil {
		t.Fatalf("StartCancelSubscriber: %v", err)
	}
	defer svc.StopCancelSubscriber()

	// Register active cancel before the disconnect.
	reqCtx, _, unregister := svc.registerActiveCancel(context.Background(), "tenant-a", "user-a", "conv-1", "req-missed-pubsub")
	defer unregister()

	// Drop active Pub/Sub connections and immediately publish ONE cancel ONLY while
	// subscriber is disconnected (Pub/Sub frame will be dropped, only the durable SET
	// marker survives in Redis).
	dropAll()
	notifier := NewRedisCancelNotifier(pubClient, CancelChannel)
	if err := notifier.PublishCancel(context.Background(), "tenant-a", "req-missed-pubsub"); err != nil {
		t.Fatalf("PublishCancel during outage: %v", err)
	}

	select {
	case <-reqCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("reconcileActiveCancels did not cancel active request via MGET after Pub/Sub reconnect")
	}
}

func TestLiveDeltaPubSubDeliversChunksAndClosesCleanly(t *testing.T) {
	addr, stopBroker := startFakeCancelRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()

	workerSvc := &Service{}
	workerSvc.SetCancelClient(pubClient)
	apiSvc := &Service{}
	apiSvc.SetCancelClient(subClient)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, stop, ok := apiSvc.SubscribeLiveDeltas(ctx, "tenant-a", "req-live-1")
	if !ok || ch == nil || stop == nil {
		t.Fatalf("SubscribeLiveDeltas = (chNil=%v, stopNil=%v, ok=%v), want active subscription", ch == nil, stop == nil, ok)
	}

	want := []string{"Hello ", "world ", "[1]."}
	for _, chunk := range want {
		workerSvc.publishLiveDelta(ctx, "tenant-a", "req-live-1", chunk)
	}

	var got []string
	deadline := time.After(2 * time.Second)
	for len(got) < len(want) {
		select {
		case chunk, open := <-ch:
			if !open {
				t.Fatalf("channel closed early after %v", got)
			}
			got = append(got, chunk)
		case <-deadline:
			t.Fatalf("timed out waiting for live deltas, got %v want %v", got, want)
		}
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delta[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Idempotent stop must close channel cleanly without hanging.
	stop()
	stop()
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("expected live delta channel to be closed after stop()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live delta channel did not close promptly after stop()")
	}
}

func TestRedisBackoffShortCircuitsOutageAndRecoversAfterCooldown(t *testing.T) {
	// Blackhole TCP listener accepts connections and never replies, simulating a
	// hung Redis node during an outage.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blackhole: %v", err)
	}
	var accepted atomic.Int32
	var connsMu sync.Mutex
	var held []net.Conn
	defer func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		connsMu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			connsMu.Lock()
			held = append(held, c)
			connsMu.Unlock()
		}
	}()

	hungClient := redis.NewUniversalClient(&redis.UniversalOptions{
		Addrs:        []string{ln.Addr().String()},
		MaxRetries:   0,
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  100 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond,
	})
	defer hungClient.Close()

	svc := &Service{redisBackoffTTL: 150 * time.Millisecond}
	svc.SetCancelClient(hungClient)

	// 1. First publish hits the tight timeout (~150ms) and arms the backoff window.
	firstStart := time.Now()
	svc.publishLiveDelta(context.Background(), "tenant-a", "req-outage", "chunk-0")
	if elapsed := time.Since(firstStart); elapsed > time.Second {
		t.Fatalf("first publishLiveDelta during outage took %v, want fast bounded timeout", elapsed)
	}
	if !svc.inRedisBackoff(time.Now()) {
		t.Fatal("expected Redis backoff to be armed after outage failure")
	}

	// 2. Subsequent calls during cooldown short-circuit immediately without waiting on Redis.
	burstStart := time.Now()
	for i := 0; i < 30; i++ {
		svc.publishLiveDelta(context.Background(), "tenant-a", "req-outage", "chunk")
		if svc.hasCancelMarker(context.Background(), "tenant-a", "req-outage") {
			t.Fatal("hasCancelMarker must return false during backoff")
		}
		if _, _, ok := svc.SubscribeLiveDeltas(context.Background(), "tenant-a", "req-outage"); ok {
			t.Fatal("SubscribeLiveDeltas must return ok=false during backoff")
		}
	}
	if elapsed := time.Since(burstStart); elapsed > 50*time.Millisecond {
		t.Fatalf("backoff did not short-circuit repeated Redis calls: 90 calls took %v", elapsed)
	}

	// 3. Recovery after cooldown: swap in healthy broker and wait for TTL expiry
	//    (testing explicit backoff expiry without calling SetCancelClient which resets it).
	addr, stopHealthy := startFakeCancelRedis(t)
	defer stopHealthy()
	healthyClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer healthyClient.Close()

	svc.cancelMu.Lock()
	svc.cancelClient = healthyClient
	svc.cancelMu.Unlock()

	time.Sleep(180 * time.Millisecond)
	if svc.inRedisBackoff(time.Now()) {
		t.Fatal("expected backoff to expire after cooldown")
	}
	ch, stop, ok := svc.SubscribeLiveDeltas(context.Background(), "tenant-a", "req-recovered")
	if !ok || ch == nil {
		t.Fatal("SubscribeLiveDeltas did not recover after backoff cooldown")
	}
	defer stop()
	svc.publishLiveDelta(context.Background(), "tenant-a", "req-recovered", "back online")
	select {
	case got := <-ch:
		if got != "back online" {
			t.Fatalf("recovered live delta = %q, want %q", got, "back online")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live delta after backoff recovery")
	}
}
