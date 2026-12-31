package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/pipeline"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/inboxlease"
	"gorm.io/gorm"
)

const (
	inboxProcessing = pipeline.InboxProcessing
	inboxSucceeded  = pipeline.InboxSucceeded
	inboxFailed     = pipeline.InboxFailed
)

// DefaultChunking is used only when a caller constructs a worker without an
// explicit chunker. Production wiring resolves the policy from configuration.
var DefaultChunking = NewTokenAwareChunker(TokenAwareChunkerOptions{
	ChunkSize:    900,
	OverlapRunes: 120,
	Strategy:     StrategyTokenAware,
})

type PipelineWorker struct {
	db                 *gorm.DB
	objects            ObjectStore
	reader             DocumentReader
	embedder           Embedder
	embeddingResolver  EmbeddingResolver
	indexWriter        EvidenceIndexWriter
	chunker            Chunker
	chunkingResolver   ChunkingResolver
	timeout            time.Duration
	streamChunkBytes   int64
	parseTimeout       time.Duration
	embeddingWarning   int
	embeddingMaxChunks int
	embeddingTimeout   time.Duration
	metrics            *observability.Registry
	projection         ProjectionTrigger
	leaseOwner         inboxlease.Owner
	leaseTTL           time.Duration
	formats            formats.Registry
	materializer       TableMaterializer
	// ocr transcribes rendered pages; nil disables OCR (pages are skipped with
	// an explicit reason). ocrBudget bounds all transcription of one document.
	ocr       OCRTranscriber
	ocrBudget time.Duration
	// dlp optionally applies tenant/KB PII masking or blocking at normalize.
	dlp DLPProcessor
	// legalHold re-checks active legal holds before StageIndex supersedes an
	// existing live version during zero-downtime shadow reparse cutover.
	legalHold LegalHoldGuard
}

func (w *PipelineWorker) SetLegalHoldGuard(guard LegalHoldGuard) {
	w.legalHold = guard
}

// DLPProcessor applies tenant/knowledge-base PII/DLP rules across a document's
// normalized blocks or edited chunks without coupling ingestion to internal/dlp.
type DLPProcessor interface {
	ProcessIngestBlocks(ctx context.Context, tenantID, kbID, actorID, documentID string, texts []string) (cleaned []string, findings int, err error)
}

func (w *PipelineWorker) SetDLPProcessor(processor DLPProcessor) {
	w.dlp = processor
}

// SetOCR wires vision-model transcription for pages without a text layer. A
// nil transcriber disables OCR; the reader then reports skipped pages instead
// of rendering them.
func (w *PipelineWorker) SetOCR(transcriber OCRTranscriber, documentBudget time.Duration) {
	w.ocr = transcriber
	w.ocrBudget = documentBudget
}

// ChunkingResolver resolves the chunking policy for one tenant. The worker
// calls it per document, so a policy change applies to the next ingestion
// without rewriting existing chunks.
type ChunkingResolver interface {
	ChunkerFor(ctx context.Context, tenantID, knowledgeBaseID string) (Chunker, error)
}

// SetChunkingResolver wires the tenant-aware chunking policy. A nil resolver
// keeps the single policy passed to NewPipelineWorker.
func (w *PipelineWorker) SetChunkingResolver(resolver ChunkingResolver) {
	w.chunkingResolver = resolver
}

// EmbeddingResolver resolves the exact vector space for one knowledge base.
// The worker calls it per document, so a knowledge base pinned to a tenant
// embedding provider is written in that provider's space.
type EmbeddingResolver interface {
	ResolveEmbedding(ctx context.Context, tenantID, knowledgeBaseID string) (embedding.Binding, Embedder, error)
}

// SetFormatRegistry replaces the accepted-format set.
func (w *PipelineWorker) SetFormatRegistry(registry formats.Registry) {
	if registry != nil {
		w.formats = registry
	}
}

// SetEmbeddingResolver wires per-knowledge-base embedding routing. A nil
// resolver keeps the single adapter passed to NewPipelineWorker.
func (w *PipelineWorker) SetEmbeddingResolver(resolver EmbeddingResolver) {
	w.embeddingResolver = resolver
}

func (w *PipelineWorker) runtime() *pipeline.Runtime {
	return pipeline.NewRuntime(w.db, &w.leaseOwner, w.leaseTTL)
}

// ProjectionTrigger is the Pipeline B port. It is optional: when projection is
// disabled, or when one trigger fails, the Evidence Index result is unaffected.
type ProjectionTrigger interface {
	TriggerWiki(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string, aclVersion int64) error
	TriggerRelation(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string, aclVersion int64) error
	// NoteEvidenceChange appends one ordered projection intent. Batch scheduling
	// turns the intents into runs after the quiet window; ingestion no longer
	// creates one run per published package.
	NoteEvidenceChange(ctx context.Context, tenantID, knowledgeBaseID, evidencePackageID string) error
	// InvalidateProjectionState drops cached expected hashes before the triggers
	// run, so a failed trigger cannot leave ProjectionJoin trusting stale state.
	InvalidateProjectionState(ctx context.Context, tenantID, knowledgeBaseID string) error
}

func (w *PipelineWorker) SetProjectionTrigger(trigger ProjectionTrigger) {
	w.projection = trigger
}

// SetParseTransport switches parsing to the streaming docreader RPC and gives
// the parse stage its own deadline. Zero values keep the unary path.
func (w *PipelineWorker) SetParseTransport(chunkBytes int64, timeout time.Duration) {
	w.streamChunkBytes = chunkBytes
	w.parseTimeout = timeout
}

// SetEmbeddingBudget guards large tables before embedding. warning<=0 disables
// the warning; maxChunks<=0 disables the hard failure.
func (w *PipelineWorker) SetEmbeddingBudget(warning, maxChunks int) {
	w.embeddingWarning = warning
	w.embeddingMaxChunks = maxChunks
}

// SetEmbeddingTimeout bounds the embed stage independently of the ingestion
// task timeout so a large deep index is not killed by the parse budget.
func (w *PipelineWorker) SetEmbeddingTimeout(timeout time.Duration) {
	w.embeddingTimeout = timeout
}

func (w *PipelineWorker) SetMetrics(registry *observability.Registry) {
	w.metrics = registry
}

// SetTableMaterializer wires the columnar copy writer. When unset (tests,
// deployments without tablehouse) the parser keeps its block-only behavior.
func (w *PipelineWorker) SetTableMaterializer(materializer TableMaterializer) {
	w.materializer = materializer
}

func (w *PipelineWorker) recordParseMetrics(source SourceObject, result ParseResult, err error, elapsed time.Duration) {
	if w.metrics == nil {
		return
	}
	status := "ok"
	if err != nil || result.ErrorCode != "" {
		status = "error"
	}
	format := source.MimeType
	w.metrics.Inc("ingestion_parse_total", metrics.Labels("status", status, "format", format))
	w.metrics.Observe("ingestion_parse_duration", elapsed, metrics.Labels("format", format))
	if result.ErrorCode == "parser_busy" || result.ErrorCode == "spool_unavailable" ||
		(err != nil && (strings.Contains(err.Error(), "parser_busy") || strings.Contains(err.Error(), "spool_unavailable"))) {
		w.metrics.Inc("ingestion_spool_reject_total", nil)
	}
	if status == "ok" {
		w.metrics.Add("ingestion_parse_rows", result.IndexedRows, nil)
		if result.Truncated {
			w.metrics.Inc("ingestion_parse_truncated_total", nil)
		}
	}
}

func NewPipelineWorker(db *gorm.DB, objects ObjectStore, reader DocumentReader, embedder Embedder, indexWriter EvidenceIndexWriter, chunker Chunker, timeout time.Duration) *PipelineWorker {
	if chunker == nil {
		chunker = DefaultChunking
	}
	return &PipelineWorker{db: db, objects: objects, reader: reader, embedder: embedder, indexWriter: indexWriter, chunker: chunker, timeout: timeout, formats: formats.Default()}
}

func (w *PipelineWorker) Process(ctx context.Context, task Task) error {
	if task.SchemaVersion != SchemaTask || task.Stage == "" || task.DocumentVersionID == "" || task.PipelineRunID == "" {
		return fmt.Errorf("invalid ingestion task envelope")
	}
	claimed, err := w.claimInbox(ctx, task)
	if errors.Is(err, inboxlease.ErrStaleDelivery) {
		slog.Info("stale_delivery_acked", "idempotency_key", task.IdempotencyKey)
		return nil
	}
	if err != nil || !claimed {
		return err
	}
	leaseCtx, releaseLease, retainLease, leaseLost := w.runtime().Heartbeat(ctx, task.IdempotencyKey)
	retainOnReturn := false
	defer func() {
		if retainOnReturn {
			retainLease()
			return
		}
		releaseLease()
	}()
	current, err := w.isCurrent(ctx, task)
	if err != nil {
		return err
	}
	if !current {
		return w.finishInbox(ctx, task.IdempotencyKey, inboxSucceeded, nil)
	}
	if err := w.markStageProcessing(ctx, task); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
		}
		return err
	}
	processCtx := leaseCtx
	if w.timeout > 0 {
		var cancel context.CancelFunc
		processCtx, cancel = context.WithTimeout(leaseCtx, w.timeout)
		defer cancel()
	}
	var processErr error
	switch task.Stage {
	case StageParse:
		// Parse and OCR have independent stage budgets; pass leaseCtx so
		// parseTimeout and ocrBudget are derived from leaseCtx rather than the
		// shorter w.timeout-capped processCtx.
		processErr = w.parse(leaseCtx, task)
	case StageNormalize:
		processErr = w.normalize(processCtx, task)
	case StageChunk:
		processErr = w.chunk(processCtx, task)
	case StageEmbed:
		embedCtx := processCtx
		if w.embeddingTimeout > 0 {
			var cancel context.CancelFunc
			embedCtx, cancel = context.WithTimeout(leaseCtx, w.embeddingTimeout)
			defer cancel()
		}
		processErr = w.embed(embedCtx, task)
	case StageIndex:
		processErr = w.index(processCtx, task)
	default:
		processErr = fmt.Errorf("unsupported stage %q", task.Stage)
	}
	// The lease can expire while a slow stage runs. Another worker then owns the
	// row, so this attempt must not write stage or inbox outcomes over it.
	if leaseLost() || errors.Is(processErr, pipeline.ErrLeaseLost) {
		return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
	}
	if processErr != nil && errors.Is(processErr, apperror.ErrVersionSuperseded) {
		if err := w.cancelSupersededStage(ctx, task); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
			}
			return err
		}
		return w.finishInbox(ctx, task.IdempotencyKey, inboxSucceeded, nil)
	}
	if processErr != nil {
		terminal := apperror.IsTerminal(processErr)
		code, message := splitPipelineError(processErr)
		if err := w.failStageAndInbox(ctx, task, code, message, processErr, !terminal); err != nil {
			if errors.Is(err, pipeline.ErrLeaseLost) {
				return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
			}
			return err
		}
		if terminal {
			return nil
		}
		retainOnReturn = true
		return processErr
	}
	if err := w.completeStage(ctx, task); err != nil {
		if errors.Is(err, pipeline.ErrLeaseLost) {
			return fmt.Errorf("inbox lease lost for %s: %w", task.IdempotencyKey, context.Canceled)
		}
		return err
	}
	return nil
}

// readNormalizedDocument decodes the stored normalized document as a stream.
// Normalized JSON can approach the source file size, so it must not be buffered
// whole just to be decoded.
func readNormalizedDocument(ctx context.Context, objects ObjectStore, key string) (NormalizedDocument, error) {
	reader, err := objects.Open(ctx, key)
	if err != nil {
		return NormalizedDocument{}, fmt.Errorf("load normalized document: %w", err)
	}
	defer reader.Close()
	var normalized NormalizedDocument
	if err := json.NewDecoder(reader).Decode(&normalized); err != nil {
		return NormalizedDocument{}, fmt.Errorf("decode normalized document: %w", err)
	}
	return normalized, nil
}
