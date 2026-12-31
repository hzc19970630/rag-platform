package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type testTask struct {
	N int `json:"n"`
}

func testPublisher(t *testing.T, batchSize int, publish func(context.Context, testTask) error) (*Publisher, *gorm.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "outbox.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.OutboxEvent{}); err != nil {
		t.Fatalf("migrate outbox: %v", err)
	}
	publisher := New(Options{
		DB:          db,
		MaxAttempts: 3,
		BatchSize:   batchSize,
		Lease:       time.Minute,
		Label:       "test publisher",
		Decode: func(payload []byte) (any, error) {
			var task testTask
			if err := json.Unmarshal(payload, &task); err != nil {
				return nil, err
			}
			return task, nil
		},
		Publish: func(ctx context.Context, _ models.OutboxEvent, task any) error {
			return publish(ctx, task.(testTask))
		},
	})
	return publisher, db
}

func seedEvents(t *testing.T, db *gorm.DB, payloads ...string) {
	t.Helper()
	for index, payload := range payloads {
		event := models.OutboxEvent{
			TenantID:       "tenant-1",
			AggregateType:  "document_version",
			AggregateID:    fmt.Sprintf("version-%d", index),
			EventType:      "document.parse",
			IdempotencyKey: fmt.Sprintf("event-%d", index),
			Payload:        payload,
		}
		if err := db.Create(&event).Error; err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
}

func unpublishedCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&models.OutboxEvent{}).Where("published_at IS NULL").Count(&count).Error; err != nil {
		t.Fatalf("count unpublished: %v", err)
	}
	return count
}

func TestPublishBatchClaimsOnlyBatchSizeAndPendingDrainsRest(t *testing.T) {
	var published []int
	publisher, db := testPublisher(t, 2, func(_ context.Context, task testTask) error {
		published = append(published, task.N)
		return nil
	})
	seedEvents(t, db, `{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`, `{"n":5}`)

	count, err := publisher.publishBatch(context.Background())
	if err != nil {
		t.Fatalf("publish batch: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 published in one batch, got %d", count)
	}
	if remaining := unpublishedCount(t, db); remaining != 3 {
		t.Fatalf("expected 3 unpublished after first batch, got %d", remaining)
	}

	if err := publisher.PublishPending(context.Background()); err != nil {
		t.Fatalf("drain pending: %v", err)
	}
	if remaining := unpublishedCount(t, db); remaining != 0 {
		t.Fatalf("expected all events published, %d remain", remaining)
	}
	if len(published) != 5 {
		t.Fatalf("expected 5 publish calls, got %d", len(published))
	}
}

func TestPublishFailureSetsBackoffAndAttempts(t *testing.T) {
	publisher, db := testPublisher(t, 4, func(_ context.Context, _ testTask) error {
		return errors.New("redis unavailable")
	})
	seedEvents(t, db, `{"n":1}`)

	count, err := publisher.publishBatch(context.Background())
	if err == nil || !strings.Contains(err.Error(), "redis unavailable") {
		t.Fatalf("expected error when entire batch fails to publish, got %v", err)
	}
	if count != 0 {
		t.Fatalf("expected no published events, got %d", count)
	}
	var event models.OutboxEvent
	if err := db.First(&event).Error; err != nil {
		t.Fatalf("load event: %v", err)
	}
	if event.Attempts != 1 {
		t.Fatalf("expected attempts 1, got %d", event.Attempts)
	}
	if event.PublishedAt != nil {
		t.Fatal("failed event must not be marked published")
	}
	if event.NextAttemptAt == nil || !event.NextAttemptAt.After(time.Now()) {
		t.Fatalf("expected a future backoff, got %+v", event.NextAttemptAt)
	}
}

func TestMalformedPayloadParksAtAttemptLimit(t *testing.T) {
	publisher, db := testPublisher(t, 4, func(_ context.Context, _ testTask) error {
		t.Fatal("malformed payload must not be published")
		return nil
	})
	seedEvents(t, db, `{not-json`)

	count, err := publisher.publishBatch(context.Background())
	if err != nil {
		t.Fatalf("publish batch: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected no published events, got %d", count)
	}
	var event models.OutboxEvent
	if err := db.First(&event).Error; err != nil {
		t.Fatalf("load event: %v", err)
	}
	if event.Attempts != publisher.options.MaxAttempts {
		t.Fatalf("expected attempts %d, got %d", publisher.options.MaxAttempts, event.Attempts)
	}
}

func TestPublishBatchPersistsPublishedMarksOnShutdownCancelAndMarkError(t *testing.T) {
	t.Run("shutdown cancellation still flushes already published events", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		publisher, db := testPublisher(t, 4, func(_ context.Context, task testTask) error {
			if task.N == 1 {
				cancel()
			}
			return nil
		})
		seedEvents(t, db, `{"n":1}`, `{"n":2}`)

		published, err := publisher.publishBatch(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if published != 1 {
			t.Fatalf("published = %d, want 1", published)
		}
		if remaining := unpublishedCount(t, db); remaining != 1 {
			t.Fatalf("expected event 1 to be marked published despite ctx cancel, remaining=%d", remaining)
		}
	})

	t.Run("later mark error still flushes earlier published events", func(t *testing.T) {
		publisher, db := testPublisher(t, 4, func(_ context.Context, task testTask) error {
			if task.N == 2 {
				return errors.New("publish failure on 2")
			}
			return nil
		})
		seedEvents(t, db, `{"n":1}`, `{"n":2}`)

		// Inject a DB error only when recording the failure for event 2 (which sets next_attempt_at and last_error).
		const cbName = "test:fail_mark_event2"
		if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if values, ok := tx.Statement.Dest.(map[string]any); ok {
				if msg, hasErr := values["last_error"].(string); hasErr && msg == "publish failure on 2" {
					tx.AddError(errors.New("db write error on event 2"))
				}
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}
		defer func() { _ = db.Callback().Update().Remove(cbName) }()

		published, err := publisher.publishBatch(context.Background())
		if err == nil || !strings.Contains(err.Error(), "record failure") {
			t.Fatalf("expected record failure error, got %v", err)
		}
		if published != 1 {
			t.Fatalf("published = %d, want 1", published)
		}
		var first models.OutboxEvent
		if err := db.First(&first, "idempotency_key = ?", "event-0").Error; err != nil {
			t.Fatalf("load first event: %v", err)
		}
		if first.PublishedAt == nil {
			t.Fatal("event 1 must still be marked published even when event 2 mark fails")
		}
	})

	t.Run("already published event is not double-incremented", func(t *testing.T) {
		var dbRef *gorm.DB
		origPublished := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		publisher, db := testPublisher(t, 2, func(_ context.Context, _ testTask) error {
			// Simulate concurrent publisher already marking event published.
			return dbRef.Model(&models.OutboxEvent{}).Where("idempotency_key = ?", "event-0").
				Updates(map[string]any{"published_at": &origPublished, "attempts": 5}).Error
		})
		dbRef = db
		seedEvents(t, db, `{"n":1}`)

		if _, err := publisher.publishBatch(context.Background()); err != nil {
			t.Fatalf("publishBatch: %v", err)
		}
		var event models.OutboxEvent
		if err := db.First(&event, "idempotency_key = ?", "event-0").Error; err != nil {
			t.Fatalf("load event: %v", err)
		}
		if event.Attempts != 5 {
			t.Fatalf("already-published event attempts mutated to %d, want 5", event.Attempts)
		}
	})
}

func TestRetryBackoffJitterAndAtomicFailureAttempts(t *testing.T) {
	// 1. retryBackoff adds randomized jitter in [base, 1.5*base] and caps shift at 6.
	seen := make(map[time.Duration]bool)
	for i := 0; i < 64; i++ {
		d := retryBackoff(2) // base = 4s -> [4s, 6s]
		if d < 4*time.Second || d > 6*time.Second {
			t.Fatalf("retryBackoff(2) = %v, want [4s, 6s]", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected jittered backoff values to vary, got %v", seen)
	}
	capped := retryBackoff(99) // base = 64s -> [64s, 96s]
	if capped < 64*time.Second || capped > 96*time.Second {
		t.Fatalf("retryBackoff(99) = %v, want [64s, 96s]", capped)
	}

	// 2. Failure update uses atomic SQL attempts + 1 rather than stale event.Attempts + 1.
	var dbRef *gorm.DB
	publisher, db := testPublisher(t, 2, func(_ context.Context, _ testTask) error {
		// Simulate concurrent attempt bump while Publish was in flight.
		if err := dbRef.Model(&models.OutboxEvent{}).Where("idempotency_key = ?", "event-0").
			Update("attempts", 2).Error; err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
		return errors.New("temporary redis error")
	})
	dbRef = db
	seedEvents(t, db, `{"n":1}`)

	if _, err := publisher.publishBatch(context.Background()); err == nil {
		t.Fatal("expected publish error")
	}
	var event models.OutboxEvent
	if err := db.First(&event, "idempotency_key = ?", "event-0").Error; err != nil {
		t.Fatalf("load event: %v", err)
	}
	if event.Attempts != 3 {
		t.Fatalf("expected atomic attempts = 3 (2 + 1), got %d", event.Attempts)
	}
}

func TestRunDrainsFullBatchesImmediatelyAndPurgePublished(t *testing.T) {
	// 1. Run loops immediately on full batches without waiting Interval between batches.
	var publishedCount int
	doneAll := make(chan struct{})
	publisher, db := testPublisher(t, 2, func(_ context.Context, _ testTask) error {
		publishedCount++
		if publishedCount == 8 {
			close(doneAll)
		}
		return nil
	})
	publisher.options.Interval = 80 * time.Millisecond
	seedEvents(t, db, `{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`, `{"n":5}`, `{"n":6}`, `{"n":7}`, `{"n":8}`)

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	started := time.Now()
	go func() {
		publisher.Run(ctx)
		close(runDone)
	}()
	select {
	case <-doneAll:
		elapsed := time.Since(started)
		// 4 batches of 2 with 80ms interval would take >= 320ms without immediate draining.
		if elapsed > 280*time.Millisecond {
			t.Fatalf("Run took %v to drain 4 full batches; expected immediate loop after first tick", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Run to drain 8 events (got %d)", publishedCount)
	}
	cancel()
	<-runDone

	// 2. PurgePublished deletes only published rows older than olderThan, honoring limit.
	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-5 * time.Minute)
	if err := db.Model(&models.OutboxEvent{}).Where("idempotency_key IN ?", []string{"event-0", "event-1", "event-2"}).
		Update("published_at", &oldTime).Error; err != nil {
		t.Fatalf("backdate published_at: %v", err)
	}
	if err := db.Model(&models.OutboxEvent{}).Where("idempotency_key IN ?", []string{"event-3", "event-4"}).
		Update("published_at", &recentTime).Error; err != nil {
		t.Fatalf("set recent published_at: %v", err)
	}
	// Seed one old unpublished event that MUST NOT be purged.
	if err := db.Create(&models.OutboxEvent{
		TenantID: "tenant-1", AggregateType: "doc", AggregateID: "unpub", EventType: "document.parse",
		IdempotencyKey: "event-unpub", Payload: `{"n":99}`, CreatedAt: oldTime,
	}).Error; err != nil {
		t.Fatalf("seed unpublished: %v", err)
	}

	purged1, err := publisher.PurgePublished(context.Background(), 24*time.Hour, 2)
	if err != nil || purged1 != 2 {
		t.Fatalf("PurgePublished(limit=2) = (%d, %v), want (2, nil)", purged1, err)
	}
	purged2, err := publisher.PurgePublished(context.Background(), 24*time.Hour, 10)
	if err != nil || purged2 != 1 {
		t.Fatalf("PurgePublished(rest) = (%d, %v), want (1, nil)", purged2, err)
	}
	var remainingUnpub int64
	db.Model(&models.OutboxEvent{}).Where("idempotency_key = ?", "event-unpub").Count(&remainingUnpub)
	if remainingUnpub != 1 {
		t.Fatalf("unpublished event must never be purged")
	}
	var remainingRecent int64
	db.Model(&models.OutboxEvent{}).Where("idempotency_key IN ?", []string{"event-3", "event-4"}).Count(&remainingRecent)
	if remainingRecent != 2 {
		t.Fatalf("recently published events must remain, got %d", remainingRecent)
	}
}

type fakeMetricsRecorder struct {
	incs []struct {
		name   string
		labels map[string]string
	}
}

func (f *fakeMetricsRecorder) Inc(name string, labels map[string]string) {
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	f.incs = append(f.incs, struct {
		name   string
		labels map[string]string
	}{name: name, labels: cp})
}

func (f *fakeMetricsRecorder) Observe(string, time.Duration, map[string]string) {}

func (f *fakeMetricsRecorder) count(name, key, value string) int {
	total := 0
	for _, entry := range f.incs {
		if entry.name == name && entry.labels[key] == value {
			total++
		}
	}
	return total
}

func TestPublisherRecordsParkedMetricsOnInjectedRecorder(t *testing.T) {
	var _ metrics.Recorder = (*fakeMetricsRecorder)(nil)
	rec := &fakeMetricsRecorder{}
	publisher, db := testPublisher(t, 4, func(_ context.Context, _ testTask) error {
		return errors.New("queue down")
	})
	publisher.WithMetrics(rec)
	publisher.options.MaxAttempts = 2

	seedEvents(t, db, `{bad-json`, `{"n":1}`)

	// First batch: malformed event parks immediately; valid event fails attempt 1 of 2 (not parked yet).
	if _, err := publisher.publishBatch(context.Background()); err == nil || !strings.Contains(err.Error(), "queue down") {
		t.Fatalf("expected queue down error when no event published, got %v", err)
	}
	if got := rec.count("outbox_events_parked_total", "reason", "malformed"); got != 1 {
		t.Fatalf("malformed parked count = %d, want 1", got)
	}
	if got := rec.count("outbox_events_parked_total", "reason", "max_attempts"); got != 0 {
		t.Fatalf("max_attempts parked count after attempt 1 = %d, want 0", got)
	}

	// Make valid event immediately eligible for attempt 2 of 2 -> parks with reason=max_attempts.
	past := time.Now().Add(-time.Second)
	if err := db.Model(&models.OutboxEvent{}).Where("idempotency_key = ?", "event-1").Update("next_attempt_at", &past).Error; err != nil {
		t.Fatalf("rewind next_attempt_at: %v", err)
	}
	if _, err := publisher.publishBatch(context.Background()); err == nil {
		t.Fatal("expected publish error on attempt 2")
	}
	if got := rec.count("outbox_events_parked_total", "reason", "max_attempts"); got != 1 {
		t.Fatalf("max_attempts parked count = %d, want 1", got)
	}
}

func TestORFilterParenthesizationInPurgeAndClaim(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&models.OutboxEvent{}); err != nil {
		t.Fatalf("migrate outbox: %v", err)
	}

	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-5 * time.Minute)
	rows := []models.OutboxEvent{
		{TenantID: "t1", AggregateType: "a", AggregateID: "1", EventType: "type.a", IdempotencyKey: "a-old-pub", Payload: `{"n":1}`, PublishedAt: &oldTime},
		{TenantID: "t1", AggregateType: "a", AggregateID: "2", EventType: "type.a", IdempotencyKey: "a-recent-pub", Payload: `{"n":2}`, PublishedAt: &recentTime},
		{TenantID: "t1", AggregateType: "a", AggregateID: "3", EventType: "type.a", IdempotencyKey: "a-unpub", Payload: `{"n":3}`},
		{TenantID: "t1", AggregateType: "b", AggregateID: "4", EventType: "type.b", IdempotencyKey: "b-old-pub", Payload: `{"n":4}`, PublishedAt: &oldTime},
		{TenantID: "t1", AggregateType: "c", AggregateID: "5", EventType: "type.c", IdempotencyKey: "c-old-pub", Payload: `{"n":5}`, PublishedAt: &oldTime},
	}
	for _, row := range rows {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.IdempotencyKey, err)
		}
	}

	var claimedKeys []string
	publisher := New(Options{
		DB:          db,
		MaxAttempts: 3,
		BatchSize:   10,
		Label:       "or-filter test",
		Filter:      "event_type = ? OR event_type = ?",
		FilterArgs:  []any{"type.a", "type.b"},
		Decode:      DecodeJSON[testTask](),
		Publish: func(_ context.Context, ev models.OutboxEvent, _ any) error {
			claimedKeys = append(claimedKeys, ev.IdempotencyKey)
			return nil
		},
	})

	// 1. PurgePublished with OR filter MUST ONLY purge old published rows matching type.a OR type.b,
	//    NEVER unpublished or recent type.a rows, and NEVER type.c rows!
	purged, err := publisher.PurgePublished(context.Background(), 24*time.Hour, 100)
	if err != nil {
		t.Fatalf("PurgePublished: %v", err)
	}
	if purged != 2 {
		t.Fatalf("PurgePublished purged %d rows, want 2 (a-old-pub, b-old-pub)", purged)
	}
	var remaining []string
	if err := db.Model(&models.OutboxEvent{}).Order("idempotency_key ASC").Pluck("idempotency_key", &remaining).Error; err != nil {
		t.Fatalf("pluck remaining: %v", err)
	}
	wantRemaining := []string{"a-recent-pub", "a-unpub", "c-old-pub"}
	if strings.Join(remaining, ",") != strings.Join(wantRemaining, ",") {
		t.Fatalf("remaining after OR-filter PurgePublished = %v, want %v", remaining, wantRemaining)
	}

	// 2. claimBatch/publishBatch with OR filter MUST ONLY claim a-unpub (NOT a-recent-pub!).
	count, err := publisher.publishBatch(context.Background())
	if err != nil {
		t.Fatalf("publishBatch: %v", err)
	}
	if count != 1 || len(claimedKeys) != 1 || claimedKeys[0] != "a-unpub" {
		t.Fatalf("OR-filter publishBatch claimed %v (count=%d), want [a-unpub]", claimedKeys, count)
	}
}

type signalLogHandler struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	inner   slog.Handler
	logged  chan struct{}
	once    sync.Once
	trigger string
}

func newSignalLogHandler(trigger string) *signalLogHandler {
	h := &signalLogHandler{
		logged:  make(chan struct{}),
		trigger: trigger,
	}
	h.inner = slog.NewJSONHandler(&h.buf, nil)
	return h
}

func (h *signalLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *signalLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	h.mu.Lock()
	err := h.inner.Handle(ctx, rec)
	matched := strings.Contains(h.buf.String(), h.trigger)
	h.mu.Unlock()
	if matched {
		h.once.Do(func() { close(h.logged) })
	}
	return err
}

func (h *signalLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *signalLogHandler) WithGroup(name string) slog.Handler       { return h }

func (h *signalLogHandler) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

func TestPublishBatchDoesNotSwallowPartialFailuresAndLogsWarning(t *testing.T) {
	errQueueA := errors.New("redis timeout on task 2")
	errQueueB := errors.New("quota exceeded on task 4")

	t.Run("mixed batch flushes successes and returns joined error for all failures", func(t *testing.T) {
		publisher, db := testPublisher(t, 4, func(_ context.Context, task testTask) error {
			switch task.N {
			case 2:
				return errQueueA
			case 4:
				return errQueueB
			default:
				return nil
			}
		})
		seedEvents(t, db, `{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`)

		published, err := publisher.publishBatch(context.Background())
		if published != 2 {
			t.Fatalf("published = %d, want 2", published)
		}
		if err == nil {
			t.Fatal("mixed batch with 2 failures MUST return non-nil error")
		}
		if !errors.Is(err, errQueueA) || !errors.Is(err, errQueueB) {
			t.Fatalf("error must join all per-event publish errors, got: %v", err)
		}
		if !strings.Contains(err.Error(), "published=2 failed=2 claimed=4") {
			t.Fatalf("error missing batch counts summary: %v", err)
		}
		if remaining := unpublishedCount(t, db); remaining != 2 {
			t.Fatalf("expected 2 published and 2 unpublished remaining, got %d unpublished", remaining)
		}
	})

	t.Run("PublishPending propagates partial failure error and drains past malformed batches", func(t *testing.T) {
		publisher, db := testPublisher(t, 2, func(_ context.Context, task testTask) error {
			if task.N == 2 {
				return errQueueA
			}
			return nil
		})
		// Batch 1: 2 malformed rows (both parked, err==nil, claimed==batchSize -> must continue to batch 2!).
		// Batch 2: 1 valid + 1 failing -> partial failure must propagate non-nil error.
		seedEvents(t, db, `{bad-1`, `{bad-2`, `{"n":1}`, `{"n":2}`)

		err := publisher.PublishPending(context.Background())
		if !errors.Is(err, errQueueA) {
			t.Fatalf("PublishPending error = %v, want joined %v", err, errQueueA)
		}
		// Event 3 ({"n":1}) was published despite batch 1 containing only malformed rows!
		var ev3 models.OutboxEvent
		if err := db.First(&ev3, "idempotency_key = ?", "event-2").Error; err != nil {
			t.Fatalf("load event-2: %v", err)
		}
		if ev3.PublishedAt == nil {
			t.Fatal("PublishPending stopped at malformed-only batch instead of draining batch 2")
		}
	})

	t.Run("Run logs outbox_publish_failed on partial batch failure", func(t *testing.T) {
		handler := newSignalLogHandler("outbox_publish_failed")
		prev := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prev) })

		publisher, db := testPublisher(t, 4, func(_ context.Context, task testTask) error {
			if task.N == 2 {
				return errQueueA
			}
			return nil
		})
		publisher.options.Interval = 5 * time.Millisecond
		seedEvents(t, db, `{"n":1}`, `{"n":2}`)

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan struct{})
		go func() {
			publisher.Run(ctx)
			close(runDone)
		}()

		select {
		case <-handler.logged:
		case <-time.After(2 * time.Second):
			cancel()
			<-runDone
			t.Fatalf("timed out waiting for outbox_publish_failed log; got: %s", handler.String())
		}
		cancel()
		<-runDone

		logged := handler.String()
		for _, want := range []string{
			`"msg":"outbox_publish_failed"`,
			`redis timeout on task 2`,
			`"published":1`,
			`"failed":1`,
			`"claimed":2`,
		} {
			if !strings.Contains(logged, want) {
				t.Fatalf("Run warning log missing %q:\n%s", want, logged)
			}
		}
	})
}

func TestRunThrottlesRepeatedWarningsAcrossChangingEventIDsAndFlushFailurePublishedZero(t *testing.T) {
	t.Run("Run throttles identical root-cause failures even when event IDs and counts differ", func(t *testing.T) {
		handler := newSignalLogHandler("outbox_publish_failed")
		prev := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prev) })

		var (
			mu         sync.Mutex
			tickErr    = errors.New("redis connection refused")
			callCount  int
			batchReady = make(chan int, 16)
		)
		publisher, db := testPublisher(t, 2, func(_ context.Context, _ testTask) error {
			mu.Lock()
			callCount++
			n := callCount
			err := tickErr
			mu.Unlock()
			batchReady <- n
			return err
		})
		publisher.options.Interval = 5 * time.Millisecond

		// Batch 1 has 2 events (ids 1, 2); batch 2 has 1 event (id 3); batch 3 has 1 event (id 4).
		// All fail with the exact same root cause ("redis connection refused") despite different event IDs and counts.
		seedEvents(t, db, `{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`)

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan struct{})
		go func() {
			publisher.Run(ctx)
			close(runDone)
		}()

		// Wait for all 4 events to be attempted across at least 2 distinct batches (batch 1: ids 1-2, batch 2: ids 3-4).
		for i := 0; i < 4; i++ {
			select {
			case <-batchReady:
			case <-time.After(2 * time.Second):
				cancel()
				<-runDone
				t.Fatalf("timed out waiting for publish attempt %d", i+1)
			}
		}
		// Seed a 5th event with a distinct single-event batch (id 5, claimed=1) and wait for it to fail too.
		if err := db.Create(&models.OutboxEvent{
			TenantID: "tenant-1", AggregateType: "doc", AggregateID: "v-5", EventType: "document.parse",
			IdempotencyKey: "event-5", Payload: `{"n":5}`,
		}).Error; err != nil {
			t.Fatalf("seed event 5: %v", err)
		}
		select {
		case <-batchReady:
		case <-time.After(2 * time.Second):
			cancel()
			<-runDone
			t.Fatal("timed out waiting for event 5 attempt")
		}

		// Now switch to a NEW root-cause error and seed event 6 -> MUST log a 2nd warning immediately!
		mu.Lock()
		tickErr = errors.New("redis auth failed")
		mu.Unlock()
		if err := db.Create(&models.OutboxEvent{
			TenantID: "tenant-1", AggregateType: "doc", AggregateID: "v-6", EventType: "document.parse",
			IdempotencyKey: "event-6", Payload: `{"n":6}`,
		}).Error; err != nil {
			t.Fatalf("seed event 6: %v", err)
		}
		select {
		case <-batchReady:
		case <-time.After(2 * time.Second):
			cancel()
			<-runDone
			t.Fatal("timed out waiting for event 6 attempt")
		}
		// Wait deterministically for the 2nd warning to appear in the log buffer before cancelling.
		deadline := time.After(2 * time.Second)
		for !strings.Contains(handler.String(), "redis auth failed") {
			select {
			case <-deadline:
				cancel()
				<-runDone
				t.Fatalf("timed out waiting for new root-cause warning; logs:\n%s", handler.String())
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
		cancel()
		<-runDone

		logged := handler.String()
		if got := strings.Count(logged, `"msg":"outbox_publish_failed"`); got != 2 {
			t.Fatalf("expected exactly 2 throttled warnings (1 for redis connection refused across changing event IDs + 1 for redis auth failed), got %d:\n%s", got, logged)
		}
	})

	t.Run("flushPublished DB failure reports outcome.published == 0", func(t *testing.T) {
		publisher, db := testPublisher(t, 4, func(_ context.Context, task testTask) error {
			if task.N == 3 {
				return errors.New("publish error on 3")
			}
			return nil
		})
		seedEvents(t, db, `{"n":1}`, `{"n":2}`, `{"n":3}`)

		// Inject a DB error specifically on the flushPublished() UPDATE (which sets published_at).
		const cbName = "test:fail_flush_published"
		if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if values, ok := tx.Statement.Dest.(map[string]any); ok {
				if _, hasPub := values["published_at"]; hasPub {
					_ = tx.AddError(errors.New("db commit failure on mark published"))
				}
			}
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}
		defer func() { _ = db.Callback().Update().Remove(cbName) }()

		outcome, err := publisher.publishBatchOutcome(context.Background())
		if err == nil || !strings.Contains(err.Error(), "mark published") {
			t.Fatalf("expected mark published error, got %v", err)
		}
		if outcome.published != 0 {
			t.Fatalf("outcome.published = %d, want 0 when flushPublished fails", outcome.published)
		}
		if outcome.failed != 1 || outcome.claimed != 3 {
			t.Fatalf("unexpected outcome counts: %+v", outcome)
		}
		if !strings.Contains(err.Error(), "published=0 failed=1 claimed=3") {
			t.Fatalf("batch error summary must reflect published=0 on flush failure, got: %v", err)
		}

		// Also verify an all-success batch whose flushPublished fails reports published=0.
		if err := db.Model(&models.OutboxEvent{}).Where("1 = 1").Delete(&models.OutboxEvent{}).Error; err != nil {
			t.Fatalf("clear events: %v", err)
		}
		seedEvents(t, db, `{"n":10}`, `{"n":11}`)
		pubCount, err := publisher.publishBatch(context.Background())
		if err == nil || !strings.Contains(err.Error(), "mark published") {
			t.Fatalf("expected mark published error on all-success batch, got %v", err)
		}
		if pubCount != 0 {
			t.Fatalf("publishBatch returned published=%d, want 0 when flushPublished fails", pubCount)
		}
	})

	t.Run("Run suppresses shutdown warning when context cancellation interrupts claimBatch", func(t *testing.T) {
		handler := newSignalLogHandler("outbox_publish_failed")
		prev := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prev) })

		publisher, db := testPublisher(t, 2, func(_ context.Context, _ testTask) error {
			return nil
		})
		publisher.options.Interval = 5 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		const cbName = "test:cancel_during_claim"
		if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			once.Do(func() {
				cancel()
				_ = tx.AddError(errors.New("interrupted (9)"))
			})
		}); err != nil {
			t.Fatalf("register callback: %v", err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

		runDone := make(chan struct{})
		go func() {
			publisher.Run(ctx)
			close(runDone)
		}()

		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			cancel()
			<-runDone
			t.Fatal("timed out waiting for publisher.Run to exit after cancellation")
		}

		if logged := handler.String(); strings.Contains(logged, `"msg":"outbox_publish_failed"`) {
			t.Fatalf("expected no outbox_publish_failed warning on shutdown cancellation, got:\n%s", logged)
		}
	})
}
