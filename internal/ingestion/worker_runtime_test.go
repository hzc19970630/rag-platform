package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func seedWorkerStage(t *testing.T, db *gorm.DB, pipelineID, stage, status string) Task {
	t.Helper()
	now := time.Now()
	key := pipelineID + ":" + stage
	if err := db.Create(&models.PipelineRun{
		ID: pipelineID, PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-1",
		DocumentID: "doc-1", DocumentVersionID: "ver-1", RequestID: "req-1", TraceID: "trace-1",
		IdempotencyKey: "doc-1:ver-1:" + stage, Status: status, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	stageRow := models.StageRun{PipelineRunID: pipelineID, Stage: stage, Status: StageProcessing, IdempotencyKey: key, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(&stageRow).Error; err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	if err := db.Create(&models.TaskInbox{
		IdempotencyKey: key, TaskType: TypeTask, Status: inboxProcessing, StageRunID: stageRow.ID,
		LeaseOwner: "worker-a", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	return Task{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-1", DocumentID: "doc-1", DocumentVersionID: "ver-1",
		PipelineRunID: pipelineID, StageRunID: "1", IdempotencyKey: key,
		TaskType: TypeTask, Stage: stage,
	}
}

func TestCompleteStageChainsNextStageThroughPipelineRuntime(t *testing.T) {
	db := newTestDB(t)
	task := seedWorkerStage(t, db, "run-1", StageParse, StatusParsing)
	if err := (&PipelineWorker{db: db}).completeStage(context.Background(), task); err != nil {
		t.Fatalf("complete stage: %v", err)
	}
	var pipelineRun models.PipelineRun
	if err := db.First(&pipelineRun, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipelineRun.Status != StatusParsed {
		t.Fatalf("pipeline status = %q, want %q", pipelineRun.Status, StatusParsed)
	}
	var stage models.StageRun
	if err := db.First(&stage, "idempotency_key = ?", "run-1:parse").Error; err != nil {
		t.Fatalf("load parse stage: %v", err)
	}
	if stage.Status != StageSucceeded || stage.CompletedAt == nil {
		t.Fatalf("parse stage = %+v", stage)
	}
	if inbox := loadInbox(t, &PipelineWorker{db: db}, "run-1:parse"); inbox.Status != inboxSucceeded || inbox.LeaseOwner != "" {
		t.Fatalf("parse inbox = %+v", inbox)
	}
	var next models.StageRun
	if err := db.First(&next, "idempotency_key = ?", "run-1:normalize").Error; err != nil {
		t.Fatalf("load next stage: %v", err)
	}
	if next.Stage != StageNormalize || next.Status != StagePending {
		t.Fatalf("next stage = %+v", next)
	}
	var event models.OutboxEvent
	if err := db.First(&event, "idempotency_key = ?", "run-1:normalize").Error; err != nil {
		t.Fatalf("load outbox event: %v", err)
	}
	if event.EventType != "document.normalize" || event.AggregateType != "pipeline_run" || event.AggregateID != "run-1" {
		t.Fatalf("outbox event = %+v", event)
	}
	var payload Task
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.Stage != StageNormalize || payload.PipelineRunID != "run-1" || payload.IdempotencyKey != "run-1:normalize" {
		t.Fatalf("next task payload = %+v", payload)
	}
}

func TestProcessPropagatesCurrencyCheckFailure(t *testing.T) {
	db := newTestDB(t)
	task := seedWorkerStage(t, db, "run-1", StageParse, StatusParsing)
	task.SchemaVersion = SchemaTask
	if err := db.Callback().Query().Before("gorm:query").Register("test:fail_currency_lookup", func(tx *gorm.DB) {
		if tx.Statement.TableExpr != nil && strings.Contains(tx.Statement.TableExpr.SQL, "documents d") {
			tx.AddError(errors.New("injected currency lookup failure"))
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	err := (&PipelineWorker{db: db}).Process(context.Background(), task)
	if err == nil || !strings.Contains(err.Error(), "injected currency lookup failure") {
		t.Fatalf("expected the currency lookup failure to propagate, got %v", err)
	}
	// A transient lookup error must retry. Settling the inbox would silently
	// drop a document version that is still current.
	if apperror.IsTerminal(err) {
		t.Fatalf("currency lookup failure must stay retryable, got %v", err)
	}
	inbox := loadInbox(t, &PipelineWorker{db: db}, "run-1:parse")
	if inbox.Status != inboxProcessing || inbox.LeaseOwner != "" || inbox.LeaseUntil != nil {
		t.Fatalf("inbox must stay claimable for the retry, got %+v", inbox)
	}
	var stage models.StageRun
	if err := db.First(&stage, "idempotency_key = ?", "run-1:parse").Error; err != nil {
		t.Fatalf("load stage: %v", err)
	}
	if stage.Status != StageProcessing || stage.CompletedAt != nil {
		t.Fatalf("stage must not advance on a lookup failure, got %+v", stage)
	}
	var pipelineRun models.PipelineRun
	if err := db.First(&pipelineRun, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipelineRun.Status != StatusParsing {
		t.Fatalf("pipeline status = %q, want %q", pipelineRun.Status, StatusParsing)
	}
}

func TestProcessSettlesStaleVersionWithoutRunningStage(t *testing.T) {
	db := newTestDB(t)
	task := seedWorkerStage(t, db, "run-1", StageParse, StatusParsing)
	task.SchemaVersion = SchemaTask
	if err := (&PipelineWorker{db: db}).Process(context.Background(), task); err != nil {
		t.Fatalf("a stale version must settle quietly, got %v", err)
	}
	inbox := loadInbox(t, &PipelineWorker{db: db}, "run-1:parse")
	if inbox.Status != inboxSucceeded || inbox.LeaseUntil != nil {
		t.Fatalf("stale inbox = %+v", inbox)
	}
	var stage models.StageRun
	if err := db.First(&stage, "idempotency_key = ?", "run-1:parse").Error; err != nil {
		t.Fatalf("load stage: %v", err)
	}
	if stage.Status != StageProcessing {
		t.Fatalf("a stale version must not run the stage, got %+v", stage)
	}
}

func TestCompleteFinalStageEndsChain(t *testing.T) {
	db := newTestDB(t)
	task := seedWorkerStage(t, db, "run-1", StageIndex, StatusIndexing)
	if err := (&PipelineWorker{db: db}).completeStage(context.Background(), task); err != nil {
		t.Fatalf("complete stage: %v", err)
	}
	var pipelineRun models.PipelineRun
	if err := db.First(&pipelineRun, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipelineRun.Status != StatusEvidenceReady {
		t.Fatalf("pipeline status = %q, want %q", pipelineRun.Status, StatusEvidenceReady)
	}
	var count int64
	if err := db.Model(&models.OutboxEvent{}).Count(&count).Error; err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if count != 0 {
		t.Fatalf("final stage must not enqueue another event, found %d", count)
	}
}

func TestFailStageMarksPipelineFailed(t *testing.T) {
	db := newTestDB(t)
	task := seedWorkerStage(t, db, "run-1", StageParse, StatusParsing)
	now := time.Now()
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-1", DocumentID: "doc-1",
		Status: StatusParsing, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := (&PipelineWorker{db: db}).failStage(context.Background(), task, "parser_error", "bad bytes"); err != nil {
		t.Fatalf("fail stage: %v", err)
	}
	var stage models.StageRun
	if err := db.First(&stage, "idempotency_key = ?", "run-1:parse").Error; err != nil {
		t.Fatalf("load stage: %v", err)
	}
	if stage.Status != StageFailed || stage.ErrorCode != "parser_error" || stage.ErrorMessage != "bad bytes" {
		t.Fatalf("failed stage = %+v", stage)
	}
	var pipelineRun models.PipelineRun
	if err := db.First(&pipelineRun, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipelineRun.Status != StatusFailed || pipelineRun.ErrorCode != "parser_error" {
		t.Fatalf("failed pipeline = %+v", pipelineRun)
	}
	var version models.DocumentVersion
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load version: %v", err)
	}
	if version.Status != StatusFailed {
		t.Fatalf("version status = %q", version.Status)
	}
}

type slowParseReader struct {
	delay time.Duration
}

func (r slowParseReader) Parse(ctx context.Context, _ SourceObject, _ []byte) (ParseResult, error) {
	select {
	case <-time.After(r.delay):
		return ParseResult{Title: "Slow", ParserVersion: "v1", Blocks: []DocumentBlock{{Text: "parsed after delay"}}}, nil
	case <-ctx.Done():
		return ParseResult{}, ctx.Err()
	}
}

type slowOCRReader struct{}

func (slowOCRReader) Parse(context.Context, SourceObject, []byte) (ParseResult, error) {
	return ParseResult{}, errors.New("unexpected unary call")
}

func (slowOCRReader) ParseStream(context.Context, SourceObject, io.Reader, int64, int64) (ParseResult, error) {
	return ParseResult{}, errors.New("unexpected ParseStream call")
}

func (slowOCRReader) ParseBlocksStreamOCR(ctx context.Context, _ SourceObject, _ io.Reader, _, _ int64, _ func(TableRowBatch) error, onOCR func(OCRPage) error) (ParseResult, error) {
	if err := onOCR(OCRPage{PageNumber: 1, MimeType: "image/png", Content: []byte("img")}); err != nil {
		return ParseResult{}, err
	}
	if ctx.Err() != nil {
		return ParseResult{}, ctx.Err()
	}
	return ParseResult{Title: "Scanned", ParserVersion: "v1"}, nil
}

type slowOCRTranscriber struct {
	delay time.Duration
}

func (t slowOCRTranscriber) Transcribe(ctx context.Context, _, _ string, _ OCRPage) OCRTranscript {
	select {
	case <-time.After(t.delay):
		return OCRTranscript{Text: "transcribed text", Model: "vision-slow"}
	case <-ctx.Done():
		return OCRTranscript{SkipReason: OCRSkipTimeout}
	}
}

type slowEmbedder struct {
	delay time.Duration
}

func (e slowEmbedder) Name() string   { return "slow-embed" }
func (e slowEmbedder) Dimension() int { return 4 }
func (e slowEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	select {
	case <-time.After(e.delay):
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{0.1, 0.2, 0.3, 0.4}
		}
		return out, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestWorkerStageTimeoutsDeriveFromLeaseContextNotShorterProcessTimeout(t *testing.T) {
	t.Run("parseTimeout exceeds shorter worker timeout", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		worker.timeout = 40 * time.Millisecond
		worker.parseTimeout = 400 * time.Millisecond
		worker.reader = slowParseReader{delay: 100 * time.Millisecond}

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("StageParse must honor parseTimeout from leaseCtx, not shorter w.timeout: %v", err)
		}
	})

	t.Run("embeddingTimeout exceeds shorter worker timeout", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		worker.timeout = 40 * time.Millisecond
		worker.SetEmbeddingTimeout(400 * time.Millisecond)
		worker.embedder = slowEmbedder{delay: 100 * time.Millisecond}

		if err := runStage(t, worker, db, StageEmbed); err != nil {
			t.Fatalf("StageEmbed must honor embeddingTimeout from leaseCtx, not shorter w.timeout: %v", err)
		}
	})

	t.Run("ocrBudget exceeds shorter worker timeout", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		worker.timeout = 40 * time.Millisecond
		worker.streamChunkBytes = 1024
		worker.reader = slowOCRReader{}
		worker.SetOCR(slowOCRTranscriber{delay: 100 * time.Millisecond}, 400*time.Millisecond)

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("StageParse OCR must honor ocrBudget from leaseCtx, not shorter w.timeout: %v", err)
		}
	})

	t.Run("ocrBudget exceeds shorter explicit parseTimeout", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		worker.timeout = 40 * time.Millisecond
		worker.parseTimeout = 40 * time.Millisecond
		worker.streamChunkBytes = 1024
		worker.reader = slowOCRReader{}
		worker.SetOCR(slowOCRTranscriber{delay: 100 * time.Millisecond}, 400*time.Millisecond)

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("StageParse OCR must not be killed by shorter parseTimeout when ocrBudget is larger: %v", err)
		}
	})

	t.Run("ocrBudget exhaustion degrades cleanly instead of failing parseCtx", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		worker.timeout = 200 * time.Millisecond
		worker.parseTimeout = 200 * time.Millisecond
		worker.streamChunkBytes = 1024
		worker.reader = partialOCRReader{}
		worker.SetOCR(slowOCRTranscriber{delay: 150 * time.Millisecond}, 40*time.Millisecond)

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("OCR budget exhaustion must complete with partial text instead of failing parseCtx: %v", err)
		}
	})
}

type partialOCRReader struct{}

func (partialOCRReader) Parse(context.Context, SourceObject, []byte) (ParseResult, error) {
	return ParseResult{}, errors.New("unexpected unary call")
}

func (partialOCRReader) ParseStream(context.Context, SourceObject, io.Reader, int64, int64) (ParseResult, error) {
	return ParseResult{}, errors.New("unexpected ParseStream call")
}

func (partialOCRReader) ParseBlocksStreamOCR(ctx context.Context, _ SourceObject, _ io.Reader, _, _ int64, _ func(TableRowBatch) error, onOCR func(OCRPage) error) (ParseResult, error) {
	if err := onOCR(OCRPage{PageNumber: 1, MimeType: "image/png", Content: []byte("img")}); err != nil {
		return ParseResult{}, err
	}
	if ctx.Err() != nil {
		return ParseResult{}, ctx.Err()
	}
	return ParseResult{
		Title:         "Mixed",
		ParserVersion: "v1",
		Blocks:        []DocumentBlock{{BlockID: "b1", Kind: "paragraph", PageNumber: 2, Text: "native text layer"}},
	}, nil
}

func TestTaskEnvelopeFieldsMatchEvidenceEnvelope(t *testing.T) {
	envType := reflect.TypeOf(Envelope{})
	taskType := reflect.TypeOf(Task{})
	for i := 0; i < envType.NumField(); i++ {
		ef := envType.Field(i)
		tf, ok := taskType.FieldByName(ef.Name)
		if !ok {
			t.Fatalf("tasks.Ingestion missing field %s from evidence.Envelope", ef.Name)
		}
		if tf.Type != ef.Type {
			t.Fatalf("tasks.Ingestion.%s type = %v, want %v", ef.Name, tf.Type, ef.Type)
		}
		if tf.Tag.Get("json") != ef.Tag.Get("json") {
			t.Fatalf("tasks.Ingestion.%s json tag = %q, want %q", ef.Name, tf.Tag.Get("json"), ef.Tag.Get("json"))
		}
	}
}
