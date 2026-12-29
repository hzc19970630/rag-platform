package ratelimit

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeRESPServer implements the minimal subset of RESP2 used by go-redis
// fixedWindowScript (`PING`, `EVALSHA`, `EVAL`) for isolated unit tests.
type fakeRESPServer struct {
	ln     net.Listener
	mu     sync.Mutex
	counts map[string]int
	errMsg string
	closed bool
}

func startFakeRESPServer(t *testing.T) *fakeRESPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	srv := &fakeRESPServer{ln: ln, counts: map[string]int{}}
	t.Cleanup(func() { srv.stop() })
	go srv.serve()
	return srv
}

func (s *fakeRESPServer) addr() string {
	return s.ln.Addr().String()
}

func (s *fakeRESPServer) setError(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errMsg = msg
}

func (s *fakeRESPServer) stop() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
}

func (s *fakeRESPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeRESPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(reader)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			_, _ = conn.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
		case "CLIENT":
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "PING":
			_, _ = conn.Write([]byte("+PONG\r\n"))
		case "EVALSHA":
			s.mu.Lock()
			errMsg := s.errMsg
			s.mu.Unlock()
			if errMsg != "" {
				_, _ = fmt.Fprintf(conn, "-ERR %s\r\n", errMsg)
				continue
			}
			// Simulate script cache miss on EVALSHA so go-redis transparently exercises EVAL fallback too,
			// or execute directly if cached; here return NOSCRIPT first time only if preferred. Simply execute!
			if len(args) >= 4 {
				key := args[3]
				s.mu.Lock()
				s.counts[key]++
				n := s.counts[key]
				s.mu.Unlock()
				_, _ = fmt.Fprintf(conn, ":%d\r\n", n)
			} else {
				_, _ = conn.Write([]byte("-ERR wrong args\r\n"))
			}
		case "EVAL":
			s.mu.Lock()
			errMsg := s.errMsg
			s.mu.Unlock()
			if errMsg != "" {
				_, _ = fmt.Fprintf(conn, "-ERR %s\r\n", errMsg)
				continue
			}
			if len(args) >= 4 {
				key := args[3]
				s.mu.Lock()
				s.counts[key]++
				n := s.counts[key]
				s.mu.Unlock()
				_, _ = fmt.Fprintf(conn, ":%d\r\n", n)
			} else {
				_, _ = conn.Write([]byte("-ERR wrong args\r\n"))
			}
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(strings.TrimPrefix(line, "*"))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for i := 0; i < count; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(hdr, "\r\n")
		n, err := strconv.Atoi(strings.TrimPrefix(hdr, "$"))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:n]))
	}
	return args, nil
}

func TestRedisLimiterDistributedAcrossReplicasAndWindowReset(t *testing.T) {
	srv := startFakeRESPServer(t)
	now := time.Unix(1200, 0)

	c1 := redis.NewClient(&redis.Options{Addr: srv.addr(), Protocol: 2})
	defer c1.Close()
	c2 := redis.NewClient(&redis.Options{Addr: srv.addr(), Protocol: 2})
	defer c2.Close()

	replica1 := NewRedis(c1, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	replica2 := NewRedis(c2, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	replica1.now = func() time.Time { return now }
	replica2.now = func() time.Time { return now }

	if !replica1.Allow("tenant-shared") {
		t.Fatal("first request on replica 1 must be allowed")
	}
	if !replica2.Allow("tenant-shared") {
		t.Fatal("second request on replica 2 must share quota and be allowed")
	}
	if replica1.Allow("tenant-shared") {
		t.Fatal("third request across replicas must hit shared limit")
	}
	if !replica2.Allow("tenant-other") {
		t.Fatal("separate tenant must have independent quota")
	}

	now = now.Add(time.Minute)
	if !replica2.Allow("tenant-shared") {
		t.Fatal("advancing to next minute bucket must reset shared counter")
	}
}

func TestRedisLimiterFallsBackToMemoryOnRedisError(t *testing.T) {
	srv := startFakeRESPServer(t)
	client := redis.NewClient(&redis.Options{Addr: srv.addr(), Protocol: 2, MaxRetries: 0})
	defer client.Close()

	now := time.Unix(2400, 0)
	limiter := NewRedis(client, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	limiter.now = func() time.Time { return now }
	limiter.fallback.now = func() time.Time { return now }

	srv.setError("redis temporarily down")
	if !limiter.Allow("tenant-fallback") || !limiter.Allow("tenant-fallback") {
		t.Fatal("fallback memory limiter must still allow up to local limit")
	}
	if limiter.Allow("tenant-fallback") {
		t.Fatal("fallback memory limiter must still enforce limit during Redis outage")
	}
}

func TestRedisLimiterNonPositiveAndNilSafe(t *testing.T) {
	var nilLimiter *RedisLimiter
	if !nilLimiter.Allow("tenant") || nilLimiter.RetryAfter() != 0 || nilLimiter.Close() != nil {
		t.Fatal("nil RedisLimiter must be no-op")
	}
	disabled := NewRedis(nil, 0, nil)
	if !disabled.Allow("tenant") || disabled.RetryAfter() != time.Minute {
		t.Fatal("non-positive limit must disable limiting and keep window metadata")
	}
}

func TestRedisLimiterNewRedisFromAddrAndClose(t *testing.T) {
	if _, err := NewRedisFromAddr(context.Background(), "   ", "", 10, nil); err == nil {
		t.Fatal("blank redis address must fail")
	}

	srv := startFakeRESPServer(t)
	limiter, err := NewRedisFromAddr(nil, srv.addr(), "", 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewRedisFromAddr failed: %v", err)
	}
	if !limiter.Allow("tenant-addr") {
		t.Fatal("first request through NewRedisFromAddr must succeed")
	}
	if limiter.Allow("tenant-addr") {
		t.Fatal("second request exceeding limit=1 must be rejected")
	}
	if err := limiter.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestRedisLimiterAllowWithLimitEnforcesPerKeyLimit(t *testing.T) {
	srv := startFakeRESPServer(t)
	client := redis.NewClient(&redis.Options{Addr: srv.addr(), Protocol: 2})
	defer client.Close()

	now := time.Unix(1220, 0) // 20s into minute bucket 20
	limiter := NewRedis(client, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	limiter.now = func() time.Time { return now }
	limiter.fallback.now = func() time.Time { return now }

	if ok, retry := limiter.AllowWithLimit("apikey:k1", 1); !ok || retry != 0 {
		t.Fatalf("1st per-key request = (%v, %s), want (true, 0)", ok, retry)
	}
	if ok, retry := limiter.AllowWithLimit("apikey:k1", 1); ok || retry != 40*time.Second {
		t.Fatalf("2nd per-key request = (%v, %s), want (false, 40s)", ok, retry)
	}
	if ok, _ := limiter.AllowWithLimit("apikey:k2", 2); !ok {
		t.Fatal("separate key must have independent quota")
	}
	// Fallback when Redis fails still respects explicit per-key limit.
	srv.setError("redis down")
	if ok, _ := limiter.AllowWithLimit("apikey:k3", 1); !ok {
		t.Fatal("fallback first request must succeed")
	}
	if ok, retry := limiter.AllowWithLimit("apikey:k3", 1); ok || retry <= 0 {
		t.Fatalf("fallback second request = (%v, %s), want (false, >0)", ok, retry)
	}
}

func TestRedisLimiterNewRedisFromOptionsAndPing(t *testing.T) {
	if _, err := NewRedisFromOptions(context.Background(), RedisOptions{}, 5, nil); err == nil {
		t.Fatal("empty RedisOptions must fail")
	}
	if err := (*RedisLimiter)(nil).Ping(context.Background()); err == nil {
		t.Fatal("nil RedisLimiter Ping must return error")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := NewRedisFromOptions(ctx, RedisOptions{
		SentinelAddrs:  []string{"127.0.0.1:1"},
		SentinelMaster: "rag-primary",
	}, 5, nil); err == nil {
		t.Fatal("unreachable sentinel must fail connection")
	}

	srv := startFakeRESPServer(t)
	limiter, err := NewRedisFromOptions(context.Background(), RedisOptions{Addr: srv.addr()}, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewRedisFromOptions direct addr failed: %v", err)
	}
	defer limiter.Close()
	if err := limiter.Ping(context.Background()); err != nil {
		t.Fatalf("Ping on healthy fake RESP server failed: %v", err)
	}
}

func TestRedisLimiterBlackholeTimeoutHonorsContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blackhole: %v", err)
	}
	defer ln.Close()

	var stallScripts sync.Mutex
	stall := false
	setStall := func(v bool) {
		stallScripts.Lock()
		stall = v
		stallScripts.Unlock()
	}
	isStalled := func() bool {
		stallScripts.Lock()
		defer stallScripts.Unlock()
		return stall
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					args, err := readRESPArray(r)
					if err != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "EVALSHA", "EVAL":
						if isStalled() {
							time.Sleep(5 * time.Second)
							return
						}
						_, _ = c.Write([]byte(":1\r\n"))
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	limiter, err := NewRedisFromOptions(context.Background(), RedisOptions{Addr: ln.Addr().String()}, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewRedisFromOptions failed: %v", err)
	}
	defer limiter.Close()

	setStall(true)
	start := time.Now()
	if !limiter.Allow("tenant-blackhole") {
		t.Fatal("first fallback request during blackhole must succeed")
	}
	if limiter.Allow("tenant-blackhole") {
		t.Fatal("second fallback request exceeding limit=1 must be rejected")
	}
	if elapsed := time.Since(start); elapsed > 1200*time.Millisecond {
		t.Fatalf("blackholed Redis calls took %s, expected fast context-bounded fallback < 1.2s", elapsed)
	}
}
