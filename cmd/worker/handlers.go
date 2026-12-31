package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/app"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/queue"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"gorm.io/gorm"
)

func wrapDecodeError(label string, err error) error {
	return fmt.Errorf("decode %s: %w: %w", label, err, asynq.SkipRetry)
}

// wrapTerminalError marks terminal domain errors with asynq.SkipRetry while
// preserving the underlying error chain so ErrorHandler hooks can inspect it.
func wrapTerminalError(err error) error {
	if err != nil && apperror.IsTerminal(err) {
		return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
	}
	return err
}

func isExhaustedOrTerminal(ctx context.Context, taskErr error) bool {
	if errors.Is(taskErr, asynq.SkipRetry) || apperror.IsTerminal(taskErr) {
		return true
	}
	retried, hasRetried := asynq.GetRetryCount(ctx)
	maxRetry, hasMax := asynq.GetMaxRetry(ctx)
	return hasRetried && hasMax && retried >= maxRetry
}

// taskHandlers owns the mapping from a transport task type to the domain
// worker. Keeping it outside main lets the registry grow without duplicating
// decode/metric/terminal-error logic at the call site.
type taskHandlers struct {
	pipeline    *ingestion.PipelineWorker
	application *app.Application
	logger      *slog.Logger
	metrics     metrics.Recorder
}

func newTaskHandlers(pipeline *ingestion.PipelineWorker, application *app.Application, logger *slog.Logger, recorder metrics.Recorder) *taskHandlers {
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	return &taskHandlers{pipeline: pipeline, application: application, logger: logger, metrics: recorder}
}

func (h *taskHandlers) register(mux *asynq.ServeMux) {
	mux.HandleFunc(queue.TaskTypeIngestion, h.ingest)
	mux.HandleFunc(queue.TaskTypeSync, h.sync)
	mux.HandleFunc(queue.TaskTypeWiki, h.wiki)
	mux.HandleFunc(queue.TaskTypeRelation, h.relation)
	mux.HandleFunc(queue.TaskTypeAnswer, h.answer)
	mux.HandleFunc(queue.TaskTypeEmbeddingMigration, h.embeddingMigration)
	mux.HandleFunc(queue.TaskTypeEDiscoveryExport, h.ediscoveryExport)
}

// ediscoveryExport builds one asynchronous tenant-scoped eDiscovery ZIP archive
// with a SHA-256 manifest in object storage.
func (h *taskHandlers) ediscoveryExport(ctx context.Context, task *asynq.Task) (err error) {
	var message tasks.EDiscoveryExport
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError("ediscovery export task", err)
	}
	if h.application.LegalHold == nil {
		return wrapTerminalError(apperror.Terminalf("ediscovery_unavailable", "legal hold service is not configured"))
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, "compliance.ediscovery.export",
		attribute.String("tenant.id", message.TenantID),
		attribute.String("ediscovery.export.id", message.ExportID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	err = h.application.LegalHold.ProcessExport(ctx, message.TenantID, message.ExportID)
	return wrapTerminalError(err)
}

// embeddingMigration advances one managed vector-space move. The durable job
// row owns progress; a duplicate delivery re-reads the same batch cursor.
func (h *taskHandlers) embeddingMigration(ctx context.Context, task *asynq.Task) (err error) {
	var message tasks.EmbeddingMigration
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError("embedding migration task", err)
	}
	if h.application.Embeddings == nil {
		return wrapTerminalError(apperror.Terminalf("embedding_migration_unavailable", "embedding migration service is not configured"))
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, "embedding.migration",
		attribute.String("tenant.id", message.TenantID),
		attribute.String("embedding.migration.id", message.MigrationID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	err = h.application.Embeddings.Step(ctx, message.MigrationID)
	return wrapTerminalError(err)
}

// answer runs one async answer job. The job row owns the lease and the event
// sequence, so a duplicate delivery is a no-op rather than a second answer.
func (h *taskHandlers) answer(ctx context.Context, task *asynq.Task) (err error) {
	var message tasks.Answer
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError("answer task", err)
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, "answer.generate",
		attribute.String("request.id", message.RequestID),
		attribute.String("conversation.id", message.ConversationID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	started := time.Now()
	err = h.application.Conversation.RunAnswer(ctx, message)
	result := "success"
	if err != nil {
		result = "failure"
	}
	h.metrics.Inc("answer_job_total", metrics.Labels("result", result))
	h.metrics.Observe("answer_job_duration_ms", time.Since(started), metrics.Labels("result", result))
	return wrapTerminalError(err)
}

func (h *taskHandlers) ingest(ctx context.Context, task *asynq.Task) (err error) {
	var message ingestion.Task
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError("ingestion task", err)
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, "ingestion.stage",
		attribute.String("stage", message.Stage),
		attribute.String("pipeline_run.id", message.PipelineRunID),
		attribute.String("document_version.id", message.DocumentVersionID),
		attribute.String("trace.id", message.TraceID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	started := time.Now()
	err = h.pipeline.Process(ctx, message)
	result := "success"
	if err != nil {
		result = "failure"
	}
	h.metrics.Inc("ingestion_stage_total", metrics.Labels("stage", message.Stage, "result", result))
	h.metrics.Observe("ingestion_stage_duration_ms", time.Since(started), metrics.Labels("stage", message.Stage))
	if err != nil && message.Stage == ingestion.StageEmbed {
		h.metrics.Inc("model_errors_total", metrics.Labels("model", "embedding", "stage", "embed"))
	}
	// Terminal failures are already recorded on the stage, version and
	// inbox. Retrying them five times only delays the operator signal.
	return wrapTerminalError(err)
}

func (h *taskHandlers) sync(ctx context.Context, task *asynq.Task) (err error) {
	var message datasource.SyncTask
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError("connector sync task", err)
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, "connector.sync",
		attribute.String("connector.id", message.ConnectorID),
		attribute.String("sync_run.id", message.SyncRunID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	started := time.Now()
	err = h.application.DataSources.ProcessSync(ctx, message)
	result := "success"
	if err != nil {
		result = "failure"
	}
	h.metrics.Inc("connector_sync_attempt_total", metrics.Labels("result", result))
	h.metrics.Observe("connector_sync_duration_ms", time.Since(started), metrics.Labels("mode", message.Queue))
	return wrapTerminalError(err)
}

func (h *taskHandlers) wiki(ctx context.Context, task *asynq.Task) error {
	return h.projection(ctx, task, queue.TaskTypeWiki, "wiki_projection")
}

func (h *taskHandlers) relation(ctx context.Context, task *asynq.Task) error {
	return h.projection(ctx, task, queue.TaskTypeRelation, "relation_projection")
}

func (h *taskHandlers) projection(ctx context.Context, task *asynq.Task, decodeLabel, metricPrefix string) (err error) {
	var message knowledgeprojection.Task
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		return wrapDecodeError(decodeLabel+" task", err)
	}
	ctx = tenantdb.WithTenant(ctx, message.TenantID)
	ctx = observability.ExtractTraceParent(ctx, message.TraceParent)
	ctx, span := observability.StartSpan(ctx, metricPrefix+".stage",
		attribute.String("stage", message.Stage),
		attribute.String("projection_type", message.ProjectionType),
		attribute.String("projection_run.id", message.ProjectionRunID),
		attribute.String("evidence_package.id", message.EvidencePackageID),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	started := time.Now()
	err = h.application.Projection.Process(ctx, message)
	result := "success"
	if err != nil {
		result = "failure"
	}
	h.metrics.Inc(metricPrefix+"_stage_total", metrics.Labels("stage", message.Stage, "result", result))
	h.metrics.Observe(metricPrefix+"_stage_duration_ms", time.Since(started), metrics.Labels("stage", message.Stage))
	// Terminal projection failures are recorded on the run/stage rows and
	// must not retry. Evidence RAG is unaffected either way.
	return wrapTerminalError(err)
}

// recordAnswerFailure is the terminal hook for an answer task whose retry
// budget is spent or which returned a terminal error. Without it the job would
// stay QUEUED and its stream would never receive a terminal event.
func recordAnswerFailure(logger *slog.Logger, application *app.Application, ctx context.Context, task *asynq.Task, taskErr error) {
	if !isExhaustedOrTerminal(ctx, taskErr) {
		return
	}
	var message tasks.Answer
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		logger.Error("answer_task_payload_invalid", "error", err)
		return
	}
	if application == nil || application.Conversation == nil {
		logger.Warn("answer_job_failed", "job_id", message.JobID, "request_id", message.RequestID, "error", taskErr)
		return
	}
	recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 5*time.Second)
	defer cancel()
	if err := application.Conversation.FailAnswerJob(recordCtx, message.JobID, conversation.CodeWorkerError, taskErr.Error()); err != nil {
		logger.Error("answer_job_failure_record_failed", "job_id", message.JobID, "error", err)
		return
	}
	logger.Warn("answer_job_failed", "job_id", message.JobID, "request_id", message.RequestID, "error", taskErr)
}

// recordEmbeddingMigrationFailure persists a terminal failure state onto the
// embedding_migrations row once retries are exhausted or a terminal error fires.
func recordEmbeddingMigrationFailure(logger *slog.Logger, application *app.Application, ctx context.Context, task *asynq.Task, taskErr error) {
	var message tasks.EmbeddingMigration
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		logger.Error("embedding_migration_payload_invalid", "error", err)
		return
	}
	if !isExhaustedOrTerminal(ctx, taskErr) {
		logger.Warn("embedding_migration_task_failed", "tenant_id", message.TenantID, "migration_id", message.MigrationID, "error", taskErr)
		return
	}
	code := "embedding_migration_failed"
	if terminal, ok := apperror.AsTerminal(taskErr); ok && strings.TrimSpace(terminal.Code) != "" {
		code = terminal.Code
	}
	if application != nil && application.Embeddings != nil && strings.TrimSpace(message.TenantID) != "" && strings.TrimSpace(message.MigrationID) != "" {
		recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 15*time.Second)
		defer cancel()
		if err := application.Embeddings.MarkFailed(recordCtx, message.TenantID, message.MigrationID, taskErr.Error()); err != nil {
			logger.Error("embedding_migration_failure_record_failed", "tenant_id", message.TenantID, "migration_id", message.MigrationID, "error", err)
			return
		}
	}
	logger.Warn("embedding_migration_failed", "tenant_id", message.TenantID, "migration_id", message.MigrationID, "error_code", code, "error", taskErr)
}

// recordEDiscoveryExportFailure persists a terminal failure state onto the
// ediscovery_exports row once retries are exhausted or a terminal error fires.
func recordEDiscoveryExportFailure(logger *slog.Logger, application *app.Application, ctx context.Context, task *asynq.Task, taskErr error) {
	var message tasks.EDiscoveryExport
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		logger.Error("ediscovery_export_payload_invalid", "error", err)
		return
	}
	if !isExhaustedOrTerminal(ctx, taskErr) {
		logger.Warn("ediscovery_export_task_failed", "tenant_id", message.TenantID, "export_id", message.ExportID, "error", taskErr)
		return
	}
	code := "ediscovery_export_failed"
	if terminal, ok := apperror.AsTerminal(taskErr); ok && strings.TrimSpace(terminal.Code) != "" {
		code = terminal.Code
	}
	if application != nil && application.DB != nil && strings.TrimSpace(message.TenantID) != "" && strings.TrimSpace(message.ExportID) != "" {
		recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 5*time.Second)
		defer cancel()
		now := time.Now().UTC()
		if err := tenantdb.InTx(recordCtx, application.DB, message.TenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, message.TenantID).
				Model(&models.EDiscoveryExport{}).
				Where("id = ? AND status IN ?", message.ExportID, []string{
					legalhold.ExportStatusQueued,
					legalhold.ExportStatusRunning,
				}).
				Updates(map[string]any{
					"status":        legalhold.ExportStatusFailed,
					"error_code":    code,
					"error_message": taskErr.Error(),
					"updated_at":    now,
				}).Error
		}); err != nil {
			logger.Error("ediscovery_export_failure_record_failed", "tenant_id", message.TenantID, "export_id", message.ExportID, "error", err)
			return
		}
	}
	logger.Warn("ediscovery_export_failed", "tenant_id", message.TenantID, "export_id", message.ExportID, "error_code", code, "error", taskErr)
}

// recordDeadLetter only fires when the retry budget is spent. A transient
// failure that still has retries left must not create operator noise.
func recordDeadLetter(logger *slog.Logger, application *app.Application, ctx context.Context, task *asynq.Task, taskErr error) {
	if errors.Is(taskErr, asynq.SkipRetry) {
		return
	}
	retried, hasRetried := asynq.GetRetryCount(ctx)
	maxRetry, hasMax := asynq.GetMaxRetry(ctx)
	if !hasRetried || !hasMax || retried < maxRetry {
		return
	}
	// Projection tasks carry an evidence package, not a document version, so the
	// ingestion dead-letter table cannot represent them. A spent relation unit
	// still has to move its run out of RETRY_RELATION; the run and unit rows are
	// the durable record, and releasing the inbox enables the operator retry.
	if task.Type() == queue.TaskTypeRelation {
		var message tasks.Projection
		if err := json.Unmarshal(task.Payload(), &message); err == nil && message.UnitID != "" {
			if application == nil || application.Projection == nil {
				logger.Warn("dead_letter_skipped_projection", "task_type", task.Type())
				return
			}
			recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 5*time.Second)
			defer cancel()
			if err := application.Projection.AbandonRelationUnit(recordCtx, message.TenantID, message.ProjectionRunID, message.UnitID, taskErr); err != nil {
				logger.Error("relation_unit_abandon_failed", "unit_id", message.UnitID, "error", err)
				return
			}
			logger.Warn("relation_unit_abandoned", "run_id", message.ProjectionRunID, "unit_id", message.UnitID)
			return
		}
		logger.Warn("dead_letter_skipped_projection", "task_type", task.Type())
		return
	}
	if task.Type() == queue.TaskTypeWiki {
		logger.Warn("dead_letter_skipped_projection", "task_type", task.Type())
		return
	}
	var message ingestion.Task
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		logger.Error("dead_letter_payload_invalid", "error", err)
		return
	}
	if application == nil || application.Tasks == nil {
		logger.Warn("dead_letter_skipped_no_tasks_service", "idempotency_key", message.IdempotencyKey, "stage", message.Stage)
		return
	}
	recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 5*time.Second)
	defer cancel()
	if err := application.Tasks.RecordDeadLetter(recordCtx, message, taskErr); err != nil {
		logger.Error("dead_letter_record_failed", "idempotency_key", message.IdempotencyKey, "error", err)
		return
	}
	logger.Warn("dead_letter_recorded", "idempotency_key", message.IdempotencyKey, "stage", message.Stage)
}

// recordSyncFailure is the terminal hook for a connector sync task whose retry
// budget is spent or which returned a terminal error. The durable run row is
// the source of truth, so retries that still have budget are ignored here.
func recordSyncFailure(logger *slog.Logger, application *app.Application, ctx context.Context, task *asynq.Task, taskErr error) {
	if !isExhaustedOrTerminal(ctx, taskErr) {
		return
	}
	var message datasource.SyncTask
	if err := json.Unmarshal(task.Payload(), &message); err != nil {
		logger.Error("connector_sync_payload_invalid", "error", err)
		return
	}
	if application == nil || application.DataSources == nil {
		logger.Warn("connector_sync_failed", "run_id", message.SyncRunID, "connector_id", message.ConnectorID, "error", taskErr)
		return
	}
	recordCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), message.TenantID), 5*time.Second)
	defer cancel()
	if err := application.DataSources.Maintenance().FailRun(recordCtx, message, taskErr); err != nil {
		logger.Error("connector_sync_failure_record_failed", "run_id", message.SyncRunID, "error", err)
		return
	}
	logger.Warn("connector_sync_failed", "run_id", message.SyncRunID, "connector_id", message.ConnectorID, "error", taskErr)
}
