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

func startFakeCancelRedis(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	var (
		mu   sync.Mutex
		subs = map[string]map[*fakeCancelPubSubConn]struct{}{}
		wg   sync.WaitGroup
	)
	stop := func() {
		_ = ln.Close()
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
			sub := &fakeCancelPubSubConn{conn: conn}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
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
	return ln.Addr().String(), stop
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
