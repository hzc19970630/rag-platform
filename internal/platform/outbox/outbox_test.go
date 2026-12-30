package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type testTask struct {
	N int `json:"n"`
}

func testPublisher(t *testing.T, batchSize int, publish func(context.Context, testTask) error) (*Publisher, *gorm.DB) {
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
