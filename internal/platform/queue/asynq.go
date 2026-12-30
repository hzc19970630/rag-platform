package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/contracts/tasks"
)

const (
	TaskTypeIngestion = tasks.TypeIngestion
	// TaskTypeSync mirrors tasks.TypeSync. The contract package owns the
	// transport name so the worker mux and the outbox publisher cannot drift.
	TaskTypeSync = tasks.TypeSync
	// TaskTypeWiki carries one Wiki projection stage.
	TaskTypeWiki = tasks.TypeWiki
	// TaskTypeRelation carries one relation projection stage. It shares the
	// projection queue with Wiki but is an independent task type so one
	// pipeline's failures cannot be retried as the other.
	TaskTypeRelation = tasks.TypeRelation
	// TaskTypeAnswer carries one async answer job from the API to a worker.
	TaskTypeAnswer = tasks.TypeAnswer
	// TaskTypeEmbeddingMigration carries one batch step of a managed embedding
	// migration. It runs in the maintenance pool because it is operator work.
	TaskTypeEmbeddingMigration = tasks.TypeEmbeddingMigration
	// TaskTypeEDiscoveryExport builds one asynchronous eDiscovery bundle.
	TaskTypeEDiscoveryExport = tasks.TypeEDiscoveryExport

	QueueIngestion   = "ingestion"
	QueueInteractive = "interactive"
	QueueMaintenance = "maintenance"
	// QueueProjection isolates Pipeline B from ingestion and online work, so a
	// large upload backlog cannot delay Wiki generation or vice versa.
	QueueProjection = "projection"
)

type Publisher struct {
	client    *asynq.Client
	inspector *asynq.Inspector
}

// RedisOptions configures direct or Sentinel-managed Redis connections for Asynq.
type RedisOptions struct {
	Addr             string
	Password         string
	SentinelAddrs    []string
	SentinelMaster   string
	SentinelPassword string
}

// AsynqConnOpt builds an Asynq Redis connection option supporting either direct Redis or Redis Sentinel failover.
func AsynqConnOpt(opts RedisOptions) asynq.RedisConnOpt {
	sentinels := make([]string, 0, len(opts.SentinelAddrs))
	for _, raw := range opts.SentinelAddrs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			sentinels = append(sentinels, trimmed)
		}
	}
	if len(sentinels) > 0 && strings.TrimSpace(opts.SentinelMaster) != "" {
		return asynq.RedisFailoverClientOpt{
			MasterName:       strings.TrimSpace(opts.SentinelMaster),
			SentinelAddrs:    sentinels,
			SentinelPassword: opts.SentinelPassword,
			Password:         opts.Password,
		}
	}
	return asynq.RedisClientOpt{
		Addr:     strings.TrimSpace(opts.Addr),
		Password: opts.Password,
	}
}

func NewPublisher(redisAddr, redisPassword string) *Publisher {
	return NewPublisherWithOptions(RedisOptions{
		Addr:     redisAddr,
		Password: redisPassword,
	})
}

// NewPublisherWithOptions constructs an Asynq Publisher configured for Sentinel or direct Redis.
func NewPublisherWithOptions(opts RedisOptions) *Publisher {
	options := AsynqConnOpt(opts)
	return &Publisher{client: asynq.NewClient(options), inspector: asynq.NewInspector(options)}
}

// EnqueueEmbeddingMigration publishes the next batch step. The durable row owns
// progress, so a lost or duplicated message only re-reads the same cursor.
func (p *Publisher) EnqueueEmbeddingMigration(ctx context.Context, tenantID, migrationID string, attempt int) error {
	payload, err := json.Marshal(tasks.EmbeddingMigration{
		SchemaVersion: tasks.SchemaEmbeddingMigration,
		TenantID:      tenantID,
		MigrationID:   migrationID,
		Attempt:       attempt,
		CreatedAt:     time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("encode embedding migration task: %w", err)
	}
	task := asynq.NewTask(TaskTypeEmbeddingMigration, payload)
	_, err = p.client.EnqueueContext(ctx, task,
		asynq.Queue(QueueMaintenance),
		asynq.TaskID(migrationID+":"+strconv.Itoa(attempt)),
		asynq.MaxRetry(5),
	)
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue embedding migration: %w", err)
	}
	return nil
}

// EnqueueEDiscoveryExport schedules asynchronous assembly of one eDiscovery
// bundle on the maintenance pool. ExportID is the task ID so redelivery is idempotent.
func (p *Publisher) EnqueueEDiscoveryExport(ctx context.Context, tenantID, exportID string) error {
	payload, err := json.Marshal(tasks.EDiscoveryExport{
		SchemaVersion: tasks.SchemaEDiscoveryExport,
		TenantID:      tenantID,
		ExportID:      exportID,
		CreatedAt:     time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("encode ediscovery export task: %w", err)
	}
	task := asynq.NewTask(TaskTypeEDiscoveryExport, payload)
	_, err = p.client.EnqueueContext(ctx, task,
		asynq.Queue(QueueMaintenance),
		asynq.TaskID("ediscovery:"+exportID),
		asynq.MaxRetry(3),
	)
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue ediscovery export: %w", err)
	}
	return nil
}

func (p *Publisher) Close() error {
	_ = p.inspector.Close()
	return p.client.Close()
}

func (p *Publisher) Publish(ctx context.Context, task tasks.Ingestion) error {
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("marshal ingestion task: %w", err)
	}
	_, err = p.client.EnqueueContext(ctx, asynq.NewTask(TaskTypeIngestion, payload), asynq.Queue(poolFor(task)), asynq.TaskID(task.IdempotencyKey), asynq.MaxRetry(5))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue ingestion task: %w", err)
	}
	return nil
}

// PublishSync enqueues one connector sync attempt. Sync work runs in the
// maintenance pool so a bulk upload backlog cannot delay an operator retry of a
// failed connector.
func (p *Publisher) PublishSync(ctx context.Context, task tasks.Sync) error {
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("marshal connector sync task: %w", err)
	}
	_, err = p.client.EnqueueContext(ctx, asynq.NewTask(TaskTypeSync, payload), asynq.Queue(QueueMaintenance), asynq.TaskID(task.IdempotencyKey), asynq.MaxRetry(5))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue connector sync task: %w", err)
	}
	return nil
}

// PublishWiki enqueues one Wiki projection stage in its own pool. The task id
// includes the attempt so an independent retry is not suppressed by Asynq's
// retained completed-task record.
func (p *Publisher) PublishWiki(ctx context.Context, task tasks.Projection) error {
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("marshal wiki projection task: %w", err)
	}
	_, err = p.client.EnqueueContext(ctx, asynq.NewTask(TaskTypeWiki, payload), asynq.Queue(QueueProjection), asynq.TaskID(task.QueueID()), asynq.MaxRetry(5))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue wiki projection task: %w", err)
	}
	return nil
}

// PublishRelation enqueues one relation projection stage. It uses a distinct
// Asynq task type from Wiki so retries and dead-letter inspection stay
// attributable to the projection that failed.
func (p *Publisher) PublishRelation(ctx context.Context, task tasks.Projection) error {
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("marshal relation projection task: %w", err)
	}
	_, err = p.client.EnqueueContext(ctx, asynq.NewTask(TaskTypeRelation, payload), asynq.Queue(QueueProjection), asynq.TaskID(task.QueueID()), asynq.MaxRetry(5))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue relation projection task: %w", err)
	}
	return nil
}

// PublishAnswer enqueues one recorded answer job on the interactive pool, so a
// user waiting on a chat answer is not stuck behind bulk ingestion. JobID is the
// task id: redelivery of the same job is absorbed by Asynq, while two
// conversations that happen to use the same client request id stay distinct.
func (p *Publisher) PublishAnswer(ctx context.Context, task tasks.Answer) error {
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("marshal answer task: %w", err)
	}
	_, err = p.client.EnqueueContext(ctx, asynq.NewTask(TaskTypeAnswer, payload), asynq.Queue(QueueInteractive), asynq.TaskID(task.JobID), asynq.MaxRetry(3))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return fmt.Errorf("enqueue answer task: %w", err)
	}
	return nil
}

// RemoveArchived deletes the archived record left behind when the retry budget
// is exhausted. It is idempotent: a missing task or queue means there is
// nothing left to clean.
func (p *Publisher) RemoveArchived(_ context.Context, task tasks.Ingestion) error {
	if strings.TrimSpace(task.IdempotencyKey) == "" {
		return nil
	}
	err := p.inspector.DeleteTask(poolFor(task), task.IdempotencyKey)
	if err == nil || errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
		return nil
	}
	return fmt.Errorf("remove archived task %s: %w", task.IdempotencyKey, err)
}

// QueueDepth reports pending and active work per pool. It is the alerting
// signal for a stalled worker, so it must stay independent of task contents.
func (p *Publisher) QueueDepth(ctx context.Context) (map[string]map[string]int, error) {
	result := make(map[string]map[string]int, 4)
	for _, queueName := range []string{QueueIngestion, QueueInteractive, QueueMaintenance, QueueProjection} {
		info, err := p.inspector.GetQueueInfo(queueName)
		if isUncreatedQueue(err) {
			// Asynq creates a queue lazily on first enqueue; an unused pool is
			// an empty pool, not an inspection failure.
			result[queueName] = map[string]int{"pending": 0, "active": 0, "retry": 0, "archived": 0}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect queue %s: %w", queueName, err)
		}
		result[queueName] = map[string]int{"pending": info.Pending, "active": info.Active, "retry": info.Retry, "archived": info.Archived}
	}
	return result, nil
}

// isUncreatedQueue covers both shapes asynq uses for a queue that has never
// been enqueued: GetQueueInfo wraps ErrQueueNotFound for some calls but the
// stats command returns its internal NOT_FOUND error directly.
func isUncreatedQueue(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, asynq.ErrQueueNotFound) {
		return true
	}
	message := err.Error()
	return strings.HasPrefix(message, "NOT_FOUND: queue ") && strings.HasSuffix(message, " does not exist")
}

func poolFor(task tasks.Ingestion) string {
	switch task.Queue {
	case QueueInteractive, QueueMaintenance:
		return task.Queue
	default:
		return QueueIngestion
	}
}
