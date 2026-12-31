package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func tailFixture(t *testing.T) (*gorm.DB, *conversation.Service) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.Message{}, &models.StreamEvent{}); err != nil {
		t.Fatalf("migrate replay tables: %v", err)
	}
	if err := db.Create(&models.Message{
		ID: "msg-tail", ConversationID: "conv-tail", TenantID: "tenant-a", UserID: "user-a",
		RequestID: "req-tail", Role: conversation.MessageRoleAssistant, Status: conversation.MessageStatusCompleted,
	}).Error; err != nil {
		t.Fatalf("seed message: %v", err)
	}
	return db, conversation.NewService(conversation.Options{Stores: conversation.NewPostgresStores(db)})
}

func seededEvents(t *testing.T, db *gorm.DB) {
	t.Helper()
	events := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"RECEIVED"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventAnswer, Payload: `{"content":"answer"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}
	if err := db.Create(&events).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}
}

func tailConfig() config.Config {
	return config.Config{Answer: config.AnswerConfig{PollIntervalMS: 5, TailTimeoutSec: 2}}
}

func TestAnswerTailGaugeTracksConcurrency(t *testing.T) {
	registry := observability.New()
	read := func() float64 {
		return registry.Snapshot()["gauges"].(map[string]float64)["sse_tails_active"]
	}

	release := enterAnswerTail(registry)
	if got := read(); got < 1 {
		t.Fatalf("an active tail must be visible: got %v", got)
	}
	release()
	baseline := read()
	releaseSecond := enterAnswerTail(registry)
	if got := read(); got != baseline+1 {
		t.Fatalf("second tail must raise the gauge: got %v want %v", got, baseline+1)
	}
	releaseSecond()
	if got := read(); got != baseline {
		t.Fatalf("released tail must lower the gauge: got %v want %v", got, baseline)
	}

	// A nil registry keeps the counter working without panicking.
	releaseNoop := enterAnswerTail(nil)
	releaseNoop()
}

func TestTailAnswerStreamResumesAfterLastSequence(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	seededEvents(t, db)
	recorder := newLockedRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(ctx)

	tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 1, false, tailConfig(), stream, nil)
	stream.finish()

	body := recorder.String()
	if strings.Contains(body, "id: req-tail:1") {
		t.Fatalf("resume must not re-emit the sequence the client already saw: %q", body)
	}
	for _, want := range []string{"id: req-tail:2", "id: req-tail:3", "event: complete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("resume body is missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, tailTimeoutCode) {
		t.Fatalf("a terminal event must stop the tail before the timeout: %q", body)
	}
}

func TestTailAnswerStreamEndsWithExplicitTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_, service := tailFixture(t)
	recorder := newLockedRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(ctx)
	cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 5, TailTimeoutSec: 1}}

	started := time.Now()
	tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
	stream.finish()
	elapsed := time.Since(started)

	if elapsed < time.Second || elapsed > 3*time.Second {
		t.Fatalf("tail timeout took %s, want about 1s", elapsed)
	}
	if !strings.Contains(recorder.String(), tailTimeoutCode) {
		t.Fatalf("tail must tell the client to reconnect: %q", recorder.String())
	}
}

func TestTwoConcurrentTailsBothReceiveTerminalEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	seededEvents(t, db)
	cfg := tailConfig()

	var wait sync.WaitGroup
	bodies := make([]string, 2)
	for index := range bodies {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			recorder := newLockedRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			stream := newSSEStream(ctx)
			tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
			stream.finish()
			bodies[index] = recorder.String()
		}(index)
	}
	wait.Wait()
	for index, body := range bodies {
		if !strings.Contains(body, "event: complete") {
			t.Fatalf("tail %d did not receive the terminal event: %q", index, body)
		}
	}
}

// A streaming tail can outlive the request by minutes. Because authentication
// binds only the tenant ID (never pinning a request-wide DB transaction), the
// streaming handler replays persisted events through short per-poll operations
// without holding any request transaction.
func TestRequestEventsStreamsTailWithoutRequestTx(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	seededEvents(t, db)

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/api/v1/requests/req-tail/events?stream=1", nil)
	c.Request = c.Request.WithContext(tenantdb.WithTenant(c.Request.Context(), "tenant-a"))
	c.Params = gin.Params{{Key: "requestID", Value: "req-tail"}}
	c.Set(accessContextKey, authz.AccessContext{
		Principal: authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
	})

	handleRequestEvents(c, ConversationDeps{Conversation: service}, tailConfig())

	if tenantdb.TxFrom(c.Request.Context()) != nil {
		t.Fatal("the streaming tail must not hold a request transaction")
	}
	body := recorder.String()
	for _, want := range []string{"id: req-tail:1", "id: req-tail:3", "event: complete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("tail body is missing %q: %q", want, body)
		}
	}
}

func TestTailAnswerStreamExitsCleanlyOnClientDisconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_, service := tailFixture(t)
	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tailAnswerStream(ctx, service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, tailConfig(), stream, nil)

	if stream.started() {
		stream.finish()
		t.Fatal("disconnected tail must not start SSE response or heartbeat")
	}
	if body := recorder.String(); strings.Contains(body, "internal_error") || body != "" {
		t.Fatalf("disconnected tail must not emit internal_error, got %q", body)
	}

	// Also verify handleRequestEvents?stream=1 leaves dead socket untouched.
	rec2 := newLockedRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	req := httptest.NewRequest("GET", "/api/v1/requests/req-tail/events?stream=1", nil)
	reqCtx, cancelReq := context.WithCancel(tenantdb.WithTenant(req.Context(), "tenant-a"))
	cancelReq()
	c2.Request = req.WithContext(reqCtx)
	c2.Params = gin.Params{{Key: "requestID", Value: "req-tail"}}
	c2.Set(accessContextKey, authz.AccessContext{
		Principal: authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
	})
	handleRequestEvents(c2, ConversationDeps{Conversation: service}, tailConfig())
	if body := rec2.String(); body != "" {
		t.Fatalf("handleRequestEvents on canceled context must not write error frame, got %q", body)
	}
}

func TestTailAnswerStreamDefaultsZeroTailTimeoutAndSanitizesDBErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	seededEvents(t, db)

	// TailTimeoutSec == 0 must default to 180s instead of immediately timing out.
	recorder := newLockedRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(ctx)
	tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, config.Config{
		Answer: config.AnswerConfig{PollIntervalMS: 5, TailTimeoutSec: 0},
	}, stream, nil)
	stream.finish()
	if body := recorder.String(); strings.Contains(body, tailTimeoutCode) || !strings.Contains(body, "event: complete") {
		t.Fatalf("zero TailTimeoutSec should default to 180s and finish normally, got %q", body)
	}

	// Internal DB errors from ReplayEvents must be sanitized before emitting SSE error frame.
	if err := db.Exec("DROP TABLE stream_events").Error; err != nil {
		t.Fatalf("drop stream_events: %v", err)
	}
	errRec := newLockedRecorder()
	errCtx, _ := gin.CreateTestContext(errRec)
	errStream := newSSEStream(errCtx)
	tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, tailConfig(), errStream, nil)
	errStream.finish()
	errBody := errRec.String()
	if !strings.Contains(errBody, `"code":"internal_error"`) {
		t.Fatalf("expected sanitized internal_error SSE event, got %q", errBody)
	}
	if strings.Contains(errBody, "stream_events") || strings.Contains(errBody, "no such table") {
		t.Fatalf("SSE error frame leaked raw SQL error: %q", errBody)
	}
}

func startFakeLiveDeltaRedis(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	type subConn struct {
		conn net.Conn
		mu   sync.Mutex
	}
	writeConn := func(c *subConn, s string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, _ = io.WriteString(c.conn, s)
	}
	var (
		mu    sync.Mutex
		subs  = map[string]map[*subConn]struct{}{}
		conns = map[net.Conn]struct{}{}
		wg    sync.WaitGroup
	)
	stop := func() {
		_ = ln.Close()
		mu.Lock()
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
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
			sc := &subConn{conn: conn}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(conns, conn)
					for _, set := range subs {
						delete(set, sc)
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
						writeConn(sc, "-ERR unknown command 'HELLO'\r\n")
					case "PING":
						writeConn(sc, "+PONG\r\n")
					case "SUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*subConn]struct{}{}
							}
							subs[ch][sc] = struct{}{}
							mu.Unlock()
							writeConn(sc, fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx+1))
						}
					case "UNSUBSCRIBE":
						for idx, ch := range args[1:] {
							mu.Lock()
							delete(subs[ch], sc)
							mu.Unlock()
							writeConn(sc, fmt.Sprintf("*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, idx))
						}
					case "PUBLISH":
						if len(args) < 3 {
							writeConn(sc, ":0\r\n")
							continue
						}
						ch, payload := args[1], args[2]
						mu.Lock()
						targets := make([]*subConn, 0, len(subs[ch]))
						for target := range subs[ch] {
							targets = append(targets, target)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							writeConn(target, frame)
						}
						writeConn(sc, fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						writeConn(sc, "+OK\r\n")
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), stop
}

func TestTailAnswerStreamStreamsLiveDeltasAndDedupsDBDeltas(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	addr, stopBroker := startFakeLiveDeltaRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()
	service.SetCancelClient(subClient)

	// Seed initial non-terminal status event only.
	if err := db.Create(&models.StreamEvent{
		RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
		Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
	}).Error; err != nil {
		t.Fatalf("seed status event: %v", err)
	}

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)
	cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
		stream.finish()
	}()

	// Wait until the tail subscribes to Redis Pub/Sub live delta channel.
	deltaChannel := "rag:answer:delta:tenant-a:req-tail"
	publishedFirst := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"LiveChunk1 "}`).Result()
		if err == nil && n > 0 {
			publishedFirst = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !publishedFirst {
		t.Fatal("tailAnswerStream did not subscribe to Redis live delta channel")
	}
	if err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"LiveChunk2 [1]."}`).Err(); err != nil {
		t.Fatalf("publish second live delta: %v", err)
	}

	// Wait briefly until live deltas are flushed BEFORE DB terminal events exist.
	waitLive := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitLive) {
		if strings.Contains(recorder.String(), "LiveChunk2 [1].") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(recorder.String(), "LiveChunk1 ") || !strings.Contains(recorder.String(), "LiveChunk2 [1].") {
		t.Fatalf("live deltas were not flushed before DB persistence: %q", recorder.String())
	}

	// Now persist durable DB events (including duplicate EventDelta rows + thinking + answer + complete).
	dbEvents := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventThinking, Payload: `{"injectionSuspected":false}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventDelta, Payload: `{"delta":"LiveChunk1 "}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventDelta, Payload: `{"delta":"LiveChunk2 [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventAnswer, Payload: `{"content":"LiveChunk1 LiveChunk2 [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 6, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}
	if err := db.Create(&dbEvents).Error; err != nil {
		t.Fatalf("seed terminal db events: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("tailAnswerStream did not finish after DB complete event")
	}

	body := recorder.String()
	// Live deltas must appear once each (DB duplicates skipped).
	if got := strings.Count(body, `"delta":"LiveChunk1 "`); got != 1 {
		t.Fatalf("LiveChunk1 delta count = %d, want 1 (DB duplicate must be skipped); body=%q", got, body)
	}
	if got := strings.Count(body, `"delta":"LiveChunk2 [1]."`); got != 1 {
		t.Fatalf("LiveChunk2 delta count = %d, want 1 (DB duplicate must be skipped); body=%q", got, body)
	}
	// Non-delta events must all be emitted cleanly.
	for _, want := range []string{"event: thinking", "id: req-tail:2", "event: answer", "id: req-tail:5", "event: complete", "id: req-tail:6"} {
		if !strings.Contains(body, want) {
			t.Fatalf("tail body missing %q: %q", want, body)
		}
	}
}

func TestTailAnswerStreamDeliversPersistedMaskedDeltasWhenNoLiveDeltas(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	addr, stopBroker := startFakeLiveDeltaRedis(t)
	defer stopBroker()

	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()
	service.SetCancelClient(subClient)

	// Output DLP suppressed Redis live deltas -> only masked DB EventDelta rows exist.
	events := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"Masked [REDACTED] "}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventDelta, Payload: `{"delta":"answer [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventAnswer, Payload: `{"content":"Masked [REDACTED] answer [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}
	if err := db.Create(&events).Error; err != nil {
		t.Fatalf("seed masked events: %v", err)
	}

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)
	tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, tailConfig(), stream, nil)
	stream.finish()

	body := recorder.String()
	for _, want := range []string{`"delta":"Masked [REDACTED] "`, `"delta":"answer [1]."`, "event: answer", "event: complete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("masked DB delta delivery missing %q: %q", want, body)
		}
	}
}

func TestTailAnswerStreamReconcilesLaggedOrDroppedTrailingDeltasWithoutDuplication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	addr, stopBroker := startFakeLiveDeltaRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()
	service.SetCancelClient(subClient)

	if err := db.Create(&models.StreamEvent{
		RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
		Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
	}).Error; err != nil {
		t.Fatalf("seed status: %v", err)
	}

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)
	cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
		stream.finish()
	}()

	deltaChannel := "rag:answer:delta:tenant-a:req-tail"
	published := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		// Live Pub/Sub delivers only a partial prefix ("Hel") while the rest
		// ("lo " + "world [1].") lags or drops before DB completion commits.
		n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"Hel"}`).Result()
		if err == nil && n > 0 {
			published = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !published {
		t.Fatal("tailAnswerStream did not subscribe to Redis live delta channel")
	}

	waitLive := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitLive) {
		if strings.Contains(recorder.String(), `"delta":"Hel"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(recorder.String(), `"delta":"Hel"`) {
		t.Fatalf("expected initial live prefix to flush, got %q", recorder.String())
	}

	// DB commits full coalesced deltas ("Hello " + "world [1].") + answer + complete.
	dbEvents := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"Hello "}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventDelta, Payload: `{"delta":"world [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventAnswer, Payload: `{"content":"Hello world [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}
	if err := db.Create(&dbEvents).Error; err != nil {
		t.Fatalf("seed db events: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("tailAnswerStream did not finish")
	}

	body := recorder.String()
	// Client must receive exact non-overlapping chunks: "Hel", "lo ", "world [1].".
	for _, want := range []string{`"delta":"Hel"`, `"delta":"lo "`, `"delta":"world [1]."`, "id: req-tail:2", "id: req-tail:3", "event: complete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("reconciled tail missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, `"delta":"Hello "`) {
		t.Fatalf("already-streamed prefix was duplicated in DB reconciliation: %q", body)
	}
}

func TestTailAnswerStreamRequeuedAttemptSkipsAttempt1StaleTerminalEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	addr, stopBroker := startFakeLiveDeltaRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()
	service.SetCancelClient(subClient)

	// Attempt 1 failed and wrote EventError (seq 2) + EventComplete (seq 3).
	attempt1 := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"RECEIVED"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventError, Payload: `{"code":"worker_lost","message":"the worker lease expired before the answer completed"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventComplete, Payload: `{"status":"FAILED","code":"worker_lost"}`},
	}
	if err := db.Create(&attempt1).Error; err != nil {
		t.Fatalf("seed attempt1 events: %v", err)
	}

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)
	cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

	// Requeued Attempt 2 tails from StartAfterSequence=3 with subscribeLive=true!
	done := make(chan struct{})
	go func() {
		defer close(done)
		tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 3, true, cfg, stream, nil)
		stream.finish()
	}()

	deltaChannel := "rag:answer:delta:tenant-a:req-tail"
	published := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"Attempt 2 ok [1]."}`).Result()
		if err == nil && n > 0 {
			published = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !published {
		t.Fatal("requeued tail with after=3, subscribeLive=true did not subscribe to live deltas")
	}

	// Attempt 2 completes at sequences 4..6.
	attempt2 := []models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventDelta, Payload: `{"delta":"Attempt 2 ok [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventAnswer, Payload: `{"content":"Attempt 2 ok [1].","status":"COMPLETED"}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 6, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}
	if err := db.Create(&attempt2).Error; err != nil {
		t.Fatalf("seed attempt2 events: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("requeued tail did not complete")
	}

	body := recorder.String()
	if strings.Contains(body, "worker_lost") || strings.Contains(body, "event: error") || strings.Contains(body, `"status":"FAILED"`) || strings.Contains(body, "id: req-tail:2") {
		t.Fatalf("requeued tail emitted stale Attempt 1 failure events: %q", body)
	}
	for _, want := range []string{`"delta":"Attempt 2 ok [1]."`, "id: req-tail:5", "id: req-tail:6", `"status":"COMPLETED"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("requeued tail missing Attempt 2 event %q: %q", want, body)
		}
	}
}

func TestTailAnswerStreamReconcilesLateSubscribeMissedPrefixAndDisjointDeltas(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("late subscribe missed prefix emits remaining trailing delta after overlap", func(t *testing.T) {
		db, service := tailFixture(t)
		addr, stopBroker := startFakeLiveDeltaRedis(t)
		defer stopBroker()

		pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer pubClient.Close()
		subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer subClient.Close()
		service.SetCancelClient(subClient)

		if err := db.Create(&models.StreamEvent{
			RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
			Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
		}).Error; err != nil {
			t.Fatalf("seed status: %v", err)
		}

		recorder := newLockedRecorder()
		c, _ := gin.CreateTestContext(recorder)
		stream := newSSEStream(c)
		cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

		done := make(chan struct{})
		go func() {
			defer close(done)
			tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
			stream.finish()
		}()

		// Simulate late Pub/Sub subscription that missed "Hello ", received ONLY "world ",
		// and missed the trailing "[1].".
		deltaChannel := "rag:answer:delta:tenant-a:req-tail"
		published := false
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"world "}`).Result()
			if err == nil && n > 0 {
				published = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !published {
			t.Fatal("tailAnswerStream did not subscribe to live delta channel")
		}
		waitLive := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitLive) {
			if strings.Contains(recorder.String(), `"delta":"world "`) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// DB persists full deltas: "Hello ", "world ", "[1].".
		dbEvents := []models.StreamEvent{
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"Hello "}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventDelta, Payload: `{"delta":"world "}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventDelta, Payload: `{"delta":"[1]."}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventAnswer, Payload: `{"content":"Hello world [1]."}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 6, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
		}
		if err := db.Create(&dbEvents).Error; err != nil {
			t.Fatalf("seed db events: %v", err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("tailAnswerStream did not finish")
		}

		body := recorder.String()
		if !strings.Contains(body, `"delta":"[1]."`) {
			t.Fatalf("late-subscribe dropped trailing delta [1].: %q", body)
		}
		if strings.Count(body, `"delta":"world "`) != 1 {
			t.Fatalf("world delta duplicated: %q", body)
		}
		if strings.Contains(body, `"delta":"Hello "`) {
			t.Fatalf("missed prefix must not be appended out-of-order after live middle chunk: %q", body)
		}
	})

	t.Run("disjoint live delta flushes durable DB deltas before EventAnswer", func(t *testing.T) {
		db, service := tailFixture(t)
		addr, stopBroker := startFakeLiveDeltaRedis(t)
		defer stopBroker()

		pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer pubClient.Close()
		subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer subClient.Close()
		service.SetCancelClient(subClient)

		if err := db.Create(&models.StreamEvent{
			RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
			Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
		}).Error; err != nil {
			t.Fatalf("seed status: %v", err)
		}

		recorder := newLockedRecorder()
		c, _ := gin.CreateTestContext(recorder)
		stream := newSSEStream(c)
		cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

		done := make(chan struct{})
		go func() {
			defer close(done)
			tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
			stream.finish()
		}()

		deltaChannel := "rag:answer:delta:tenant-a:req-tail"
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"provisional-attempt-1"}`).Result()
			if err == nil && n > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		waitLive := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitLive) {
			if strings.Contains(recorder.String(), "provisional-attempt-1") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		dbEvents := []models.StreamEvent{
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"Authoritative final [1]."}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventAnswer, Payload: `{"content":"Authoritative final [1]."}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
		}
		if err := db.Create(&dbEvents).Error; err != nil {
			t.Fatalf("seed db events: %v", err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("tailAnswerStream did not finish")
		}

		body := recorder.String()
		if !strings.Contains(body, `"delta":"Authoritative final [1]."`) {
			t.Fatalf("disjoint DB delta was silently dropped: %q", body)
		}
	})

	t.Run("disjoint DB delta sharing 1-byte suffix-prefix coincidence is not dropped", func(t *testing.T) {
		db, service := tailFixture(t)
		addr, stopBroker := startFakeLiveDeltaRedis(t)
		defer stopBroker()

		pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer pubClient.Close()
		subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
		defer subClient.Close()
		service.SetCancelClient(subClient)

		if err := db.Create(&models.StreamEvent{
			RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
			Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
		}).Error; err != nil {
			t.Fatalf("seed status: %v", err)
		}

		recorder := newLockedRecorder()
		c, _ := gin.CreateTestContext(recorder)
		stream := newSSEStream(c)
		cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 20, TailTimeoutSec: 5}}

		done := make(chan struct{})
		go func() {
			defer close(done)
			tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
			stream.finish()
		}()

		deltaChannel := "rag:answer:delta:tenant-a:req-tail"
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"provisional-attempt-1"}`).Result()
			if err == nil && n > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		waitLive := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitLive) {
			if strings.Contains(recorder.String(), "provisional-attempt-1") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// "The answer is top" ends with 'p' and "provisional-attempt-1" starts with 'p'.
		// A 1-byte coincidence must NEVER suppress the authoritative DB delta.
		dbEvents := []models.StreamEvent{
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"The answer is top"}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventAnswer, Payload: `{"content":"The answer is top"}`},
			{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
		}
		if err := db.Create(&dbEvents).Error; err != nil {
			t.Fatalf("seed db events: %v", err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("tailAnswerStream did not finish")
		}

		body := recorder.String()
		if !strings.Contains(body, `"delta":"The answer is top"`) {
			t.Fatalf("disjoint DB delta with 1-byte suffix/prefix coincidence was dropped: %q", body)
		}
	})
}

func extractSSEDeltas(t *testing.T, body string) []string {
	t.Helper()
	var deltas []string
	for _, block := range strings.Split(body, "\n\n") {
		var evType, dataLine string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				evType = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			} else if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			}
		}
		if evType != conversation.EventDelta || dataLine == "" {
			continue
		}
		var envelope struct {
			Data struct {
				Delta string `json:"delta"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(dataLine), &envelope); err != nil {
			t.Fatalf("unmarshal delta payload %q: %v", dataLine, err)
		}
		deltas = append(deltas, envelope.Data.Delta)
	}
	return deltas
}

func TestTailAnswerStreamInterleavedLiveAndDBCatchUpNoDuplication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, service := tailFixture(t)
	addr, stopBroker := startFakeLiveDeltaRedis(t)
	defer stopBroker()

	pubClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer pubClient.Close()
	subClient := redis.NewUniversalClient(&redis.UniversalOptions{Addrs: []string{addr}})
	defer subClient.Close()
	service.SetCancelClient(subClient)

	if err := db.Create(&models.StreamEvent{
		RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a",
		Sequence: 1, EventType: conversation.EventStatus, Payload: `{"state":"GENERATING"}`,
	}).Error; err != nil {
		t.Fatalf("seed status: %v", err)
	}

	recorder := newLockedRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := newSSEStream(c)
	cfg := config.Config{Answer: config.AnswerConfig{PollIntervalMS: 10, TailTimeoutSec: 5}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		tailAnswerStream(context.Background(), service, authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "req-tail", 0, true, cfg, stream, nil)
		stream.finish()
	}()

	waitFor := func(substr, desc string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(recorder.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (%q); body=%q", desc, substr, recorder.String())
	}

	// Step 1: Publish live chunk 1 over Redis and wait for it to stream.
	deltaChannel := "rag:answer:delta:tenant-a:req-tail"
	publishedFirst := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		n, err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"Chunk1 "}`).Result()
		if err == nil && n > 0 {
			publishedFirst = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !publishedFirst {
		t.Fatal("tailAnswerStream did not subscribe to Redis live delta channel")
	}
	waitFor(`"delta":"Chunk1 "`, "live chunk 1")

	// Step 2: Persist DB chunk 1 + a thinking marker so we can deterministically
	// observe that DB chunk 1 has been polled (len(dbAll) == len(liveAll)).
	if err := db.Create(&[]models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 2, EventType: conversation.EventDelta, Payload: `{"delta":"Chunk1 "}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 3, EventType: conversation.EventThinking, Payload: `{"injectionSuspected":false}`},
	}).Error; err != nil {
		t.Fatalf("seed db chunk 1: %v", err)
	}
	waitFor("id: req-tail:3", "DB poll after chunk 1")

	// Step 3: Publish live chunk 2 over Redis and wait for it to stream live.
	if err := pubClient.Publish(context.Background(), deltaChannel, `{"delta":"Chunk2 [1]."}`).Err(); err != nil {
		t.Fatalf("publish live chunk 2: %v", err)
	}
	waitFor(`"delta":"Chunk2 [1]."`, "live chunk 2")

	// Step 4: Persist DB chunk 2 + EventAnswer + EventComplete.
	if err := db.Create(&[]models.StreamEvent{
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 4, EventType: conversation.EventDelta, Payload: `{"delta":"Chunk2 [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 5, EventType: conversation.EventAnswer, Payload: `{"content":"Chunk1 Chunk2 [1]."}`},
		{RequestID: "req-tail", TenantID: "tenant-a", UserID: "user-a", Sequence: 6, EventType: conversation.EventComplete, Payload: `{"status":"COMPLETED"}`},
	}).Error; err != nil {
		t.Fatalf("seed db chunk 2 + terminal events: %v", err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("tailAnswerStream did not finish")
	}

	deltas := extractSSEDeltas(t, recorder.String())
	if len(deltas) != 2 || deltas[0] != "Chunk1 " || deltas[1] != "Chunk2 [1]." {
		t.Fatalf("interleaved live/DB catch-up emitted wrong deltas %#v, want [\"Chunk1 \", \"Chunk2 [1].\"]; body=%q", deltas, recorder.String())
	}
}

func TestHasSuffixPrefixOverlapKMPAndUTF8Boundaries(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"empty_a", "", "provisional", false},
		{"empty_b", "answer", "", false},
		{"single_byte_coincidence_p", "The answer is top", "provisional-attempt-1", false},
		{"short_partial_non_containment", "abcd", "cdef", false},
		{"seven_runes_below_threshold", "prefix 1234567", "1234567 suffix", false},
		{"eight_runes_meets_threshold", "prefix 12345678", "12345678 suffix", true},
		{"exact_containment_short_a", "short", "short tail", true},
		{"exact_containment_short_b", "head short", "short", true},
		{"exact_equality_short", "hi", "hi", true},
		{"utf8_cjk_seven_runes_below_threshold", "前缀一二三四五六七", "一二三四五六七后缀", false},
		{"utf8_cjk_eight_runes_meets_threshold", "前缀一二三四五六七八", "一二三四五六七八后缀", true},
		{"invalid_utf8_bytes_do_not_false_match", "abc\xfe\xfe\xfe\xfe\xfe\xfe\xfe\xfe", "\xff\xff\xff\xff\xff\xff\xff\xffdef", false},
		{"large_disjoint_linear_time", strings.Repeat("a", 20000) + "b", "c" + strings.Repeat("a", 20000), false},
		{"large_overlap_linear_time", strings.Repeat("a", 20000) + "bcdefghij", "bcdefghij" + strings.Repeat("z", 20000), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasSuffixPrefixOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("hasSuffixPrefixOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
