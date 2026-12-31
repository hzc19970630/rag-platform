package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func leaseTask(key string) Task {
	return Task{
		Envelope: Envelope{StageRunID: "1", IdempotencyKey: key},
		TaskType: TypeTask, Stage: StageParse,
	}
}

// seedLeaseRun gives the inbox key an owning run: Claim refuses to create a
// row for a delivery whose parent was already purged.
func seedLeaseRun(t *testing.T, db *gorm.DB, runID string) {
	t.Helper()
	now := time.Now()
	if err := db.Create(&models.PipelineRun{
		ID: runID, PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a", DocumentVersionID: "ver-a", RequestID: "req-1", TraceID: "trace-1",
		IdempotencyKey: runID, Status: "QUEUED", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline run: %v", err)
	}
}

func TestProcessAcknowledgesStaleDelivery(t *testing.T) {
	db := newTestDB(t)
	task := Task{
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: "ver-a", PipelineRunID: "run-gone",
			StageRunID: "1", IdempotencyKey: "run-gone:parse",
		},
		TaskType: TypeTask, Stage: StageParse,
	}
	if err := (&PipelineWorker{db: db}).Process(context.Background(), task); err != nil {
		t.Fatalf("stale delivery must be acknowledged, got %v", err)
	}
	var rows int64
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", task.IdempotencyKey).Count(&rows).Error; err != nil {
		t.Fatalf("count inbox: %v", err)
	}
	if rows != 0 {
		t.Fatal("stale delivery must not create an inbox row")
	}
}

func loadInbox(t *testing.T, worker *PipelineWorker, key string) models.TaskInbox {
	t.Helper()
	var row models.TaskInbox
	if err := worker.db.First(&row, "idempotency_key = ?", key).Error; err != nil {
		t.Fatalf("load inbox %s: %v", key, err)
	}
	return row
}

func TestClaimInboxRejectsLiveLease(t *testing.T) {
	db := newTestDB(t)
	seedLeaseRun(t, db, "run")
	task := leaseTask("run:parse")
	first := &PipelineWorker{db: db}
	claimed, err := first.claimInbox(context.Background(), task)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	before := loadInbox(t, first, task.IdempotencyKey)
	if before.LeaseOwner == "" || before.LeaseUntil == nil || !before.LeaseUntil.After(time.Now()) {
		t.Fatalf("first claim must record a live lease, got owner=%q until=%v", before.LeaseOwner, before.LeaseUntil)
	}

	second := &PipelineWorker{db: db}
	claimed, err = second.claimInbox(context.Background(), task)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if claimed {
		t.Fatal("a live lease must not be claimed by a second worker")
	}
	after := loadInbox(t, first, task.IdempotencyKey)
	if after.LeaseOwner != before.LeaseOwner || after.LeaseUntil == nil || !after.LeaseUntil.Equal(*before.LeaseUntil) {
		t.Fatalf("rejected claim modified the lease: owner %q -> %q, until %v -> %v", before.LeaseOwner, after.LeaseOwner, before.LeaseUntil, after.LeaseUntil)
	}
}

func TestClaimInboxTakesOverExpiredLease(t *testing.T) {
	db := newTestDB(t)
	seedLeaseRun(t, db, "run")
	task := leaseTask("run:parse")
	first := &PipelineWorker{db: db}
	if claimed, err := first.claimInbox(context.Background(), task); err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	before := loadInbox(t, first, task.IdempotencyKey)
	expired := time.Now().Add(-time.Minute)
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", task.IdempotencyKey).
		Updates(map[string]any{"lease_until": &expired}).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	second := &PipelineWorker{db: db}
	claimed, err := second.claimInbox(context.Background(), task)
	if err != nil {
		t.Fatalf("take over expired lease: %v", err)
	}
	if !claimed {
		t.Fatal("an expired lease must be claimable")
	}
	after := loadInbox(t, first, task.IdempotencyKey)
	if after.LeaseOwner == before.LeaseOwner {
		t.Fatalf("takeover must replace the owner, still %q", after.LeaseOwner)
	}
	if after.LeaseUntil == nil || !after.LeaseUntil.After(time.Now()) {
		t.Fatalf("takeover must install a new live lease, got %v", after.LeaseUntil)
	}
}

func TestClaimInboxNeverClaimsSucceeded(t *testing.T) {
	future := time.Now().Add(time.Hour)
	expired := time.Now().Add(-time.Hour)
	cases := map[string]*time.Time{
		"live lease":    &future,
		"expired lease": &expired,
		"no lease":      nil,
	}
	for name, leaseUntil := range cases {
		t.Run(name, func(t *testing.T) {
			db := newTestDB(t)
			seedLeaseRun(t, db, "run")
			task := leaseTask("run:parse")
			now := time.Now()
			if err := db.Create(&models.TaskInbox{
				IdempotencyKey: task.IdempotencyKey, TaskType: TypeTask, Status: inboxSucceeded,
				LeaseOwner: "worker-a", LeaseUntil: leaseUntil, ProcessedAt: &now, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed inbox: %v", err)
			}
			claimed, err := (&PipelineWorker{db: db}).claimInbox(context.Background(), task)
			if err != nil {
				t.Fatalf("claim succeeded row: %v", err)
			}
			if claimed {
				t.Fatal("SUCCEEDED inbox must never be claimed again")
			}
		})
	}
}

func TestClaimInboxClaimsReopenedRow(t *testing.T) {
	for _, status := range []string{inboxFailed, StagePending} {
		t.Run(status, func(t *testing.T) {
			db := newTestDB(t)
			seedLeaseRun(t, db, "run")
			task := leaseTask("run:parse")
			now := time.Now()
			if err := db.Create(&models.TaskInbox{
				IdempotencyKey: task.IdempotencyKey, TaskType: TypeTask, Status: status,
				CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed inbox: %v", err)
			}
			claimed, err := (&PipelineWorker{db: db}).claimInbox(context.Background(), task)
			if err != nil || !claimed {
				t.Fatalf("reopened row must be claimable: %v, %v", claimed, err)
			}
			if row := loadInbox(t, &PipelineWorker{db: db}, task.IdempotencyKey); row.Status != inboxProcessing {
				t.Fatalf("status after claim = %q", row.Status)
			}
		})
	}
}

// Two workers delivered the same stage concurrently must elect exactly one
// owner; otherwise the stage work runs twice.
func TestClaimInboxElectsSingleOwner(t *testing.T) {
	db := newTestDB(t)
	seedLeaseRun(t, db, "run")
	task := leaseTask("run:parse")
	workers := 8
	var wait sync.WaitGroup
	results := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			claimed, err := (&PipelineWorker{db: db}).claimInbox(context.Background(), task)
			if err != nil {
				t.Errorf("claim: %v", err)
				results <- false
				return
			}
			results <- claimed
		}()
	}
	wait.Wait()
	close(results)
	winners := 0
	for claimed := range results {
		if claimed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly one claim winner, got %d", winners)
	}
}

type stealLeaseReader struct {
	onParse func()
}

func (r *stealLeaseReader) Parse(_ context.Context, _ SourceObject, _ []byte) (ParseResult, error) {
	if r.onParse != nil {
		r.onParse()
	}
	return ParseResult{
		Title:         "Doc",
		ParserVersion: "v1",
		Blocks:        []DocumentBlock{{BlockID: "b1", Kind: "paragraph", Text: "hello world"}},
	}, nil
}

type stealLeaseEmbedder struct {
	onEmbed func()
}

func (e *stealLeaseEmbedder) Name() string   { return "test-embed" }
func (e *stealLeaseEmbedder) Dimension() int { return 3 }
func (e *stealLeaseEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if e.onEmbed != nil {
		e.onEmbed()
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

type spyTxIndexWriter struct {
	txWrites      int
	directWrites  int
	deleteCalls   int
	indexChunks   int
	indexVersions int
	lastDeleteTen string
	lastChunkTen  string
	onBeforeIndex func()
}

func (w *spyTxIndexWriter) WriteEmbeddings(context.Context, string, string, []EmbeddingRecord) error {
	w.directWrites++
	return nil
}

func (w *spyTxIndexWriter) WriteEmbeddingsTx(_ *gorm.DB, _, _ string, _ []EmbeddingRecord) error {
	w.txWrites++
	return nil
}

func (w *spyTxIndexWriter) IndexVersion(context.Context, string) error {
	if w.onBeforeIndex != nil {
		w.onBeforeIndex()
	}
	w.indexVersions++
	return nil
}

func (w *spyTxIndexWriter) IndexChunks(ctx context.Context, _ string, _ []ChunkDocument) error {
	if tid, ok := tenantdb.TenantFrom(ctx); ok {
		w.lastChunkTen = tid
	}
	w.indexChunks++
	return nil
}

func (w *spyTxIndexWriter) DeleteVersion(ctx context.Context, _ string) error {
	if tid, ok := tenantdb.TenantFrom(ctx); ok {
		w.lastDeleteTen = tid
	}
	w.deleteCalls++
	return nil
}

func TestPipelineWorkerFencesStageCommitsAndExternalIndexCallsOnLostLease(t *testing.T) {
	ctx := context.Background()

	// 1. Parse stage loses lease while reader is executing -> Process returns context.Canceled,
	//    does NOT write normalized object or mutate DocumentVersion/TaskInbox.
	t.Run("parse_lost_lease", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		worker.leaseTTL = time.Hour
		objects.data["source-key"] = []byte("hello world")
		worker.reader = &stealLeaseReader{onParse: func() {
			_ = db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "run-1:parse").
				Update("lease_owner", "other-worker").Error
		}}
		task := Task{
			Envelope: Envelope{
				SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				DocumentID: "doc-a", DocumentVersionID: "ver-1", PipelineRunID: "run-1",
				StageRunID: "1", IdempotencyKey: "run-1:parse",
			},
			TaskType: TypeTask, Stage: StageParse,
		}
		err := worker.Process(ctx, task)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parse with lost lease = %v, want context.Canceled", err)
		}
		var ver models.DocumentVersion
		if err := db.First(&ver, "id = ?", "ver-1").Error; err != nil {
			t.Fatalf("load version: %v", err)
		}
		if ver.Status == StatusParsed || ver.NormalizedKey != "" {
			t.Fatalf("stale parse mutated DocumentVersion: %+v", ver)
		}
		if inbox := loadInbox(t, worker, "run-1:parse"); inbox.Status != inboxProcessing || inbox.LeaseOwner != "other-worker" {
			t.Fatalf("stale parse clobbered other-worker inbox: %+v", inbox)
		}
	})

	// 2. Embed stage with txEmbeddingWriter runs VerifyLeaseTx -> WriteEmbeddingsTx -> markKeywordOnly
	//    in one tx, and aborts cleanly with context.Canceled if lease was stolen during Embed().
	t.Run("embed_tx_writer_fenced_on_lost_lease", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		worker.leaseTTL = time.Hour
		now := time.Now()
		_ = db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusChunked).Error
		_ = db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("status", StatusChunked).Error
		_ = db.Create(&models.Chunk{
			ID: "p-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
			Ordinal: 0, Content: "parent", ContentHash: "hp", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
		}).Error
		_ = db.Create(&models.Chunk{
			ID: "c-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
			ParentID: "p-1", Ordinal: 0, Content: "child text", ContentHash: "hc", IndexRole: IndexRoleBoth, Status: StatusChunked, CreatedAt: now, UpdatedAt: now,
		}).Error
		_ = db.Create(&models.Chunk{
			ID: "c-kw", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
			ParentID: "p-1", Ordinal: 1, Content: "kw text", ContentHash: "hkw", IndexRole: IndexRoleKeyword, Status: StatusChunked, CreatedAt: now, UpdatedAt: now,
		}).Error

		spyWriter := &spyTxIndexWriter{}
		worker.indexWriter = spyWriter
		worker.embedder = &stealLeaseEmbedder{onEmbed: func() {
			_ = db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "run-1:embed").
				Update("lease_owner", "other-worker").Error
		}}
		task := Task{
			Envelope: Envelope{
				SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				DocumentID: "doc-a", DocumentVersionID: "ver-1", PipelineRunID: "run-1",
				StageRunID: "4", IdempotencyKey: "run-1:embed",
			},
			TaskType: TypeTask, Stage: StageEmbed,
		}
		err := worker.Process(ctx, task)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("embed with lost lease = %v, want context.Canceled", err)
		}
		if spyWriter.txWrites != 0 || spyWriter.directWrites != 0 {
			t.Fatalf("stale embed must not invoke WriteEmbeddingsTx/WriteEmbeddings, got tx=%d direct=%d", spyWriter.txWrites, spyWriter.directWrites)
		}
		var kwChunk models.Chunk
		if err := db.First(&kwChunk, "id = ?", "c-kw").Error; err != nil {
			t.Fatalf("load kw chunk: %v", err)
		}
		if kwChunk.Status != StatusChunked {
			t.Fatalf("stale embed mutated keyword chunk status: %s", kwChunk.Status)
		}
		if inbox := loadInbox(t, worker, "run-1:embed"); inbox.Status != inboxProcessing || inbox.LeaseOwner != "other-worker" {
			t.Fatalf("stale embed clobbered other-worker inbox: %+v", inbox)
		}
	})

	// 3. Chunk stage passes tenant context to DeleteVersion & IndexChunks (P1-12).
	t.Run("chunk_passes_tenant_context_to_external_index", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		worker.leaseTTL = time.Hour
		_ = db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusNormalized).Error
		_ = db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
			"status": StatusNormalized, "normalized_key": "norm-1",
		}).Error
		rawNorm, _ := json.Marshal(NormalizedDocument{
			SchemaVersion: SchemaNormalizedDocument,
			Blocks:        []DocumentBlock{{BlockID: "b1", Kind: "paragraph", Text: "tenant scoped chunk content"}},
		})
		objects.data["norm-1"] = rawNorm
		spyWriter := &spyTxIndexWriter{}
		worker.indexWriter = spyWriter
		task := Task{
			Envelope: Envelope{
				SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				DocumentID: "doc-a", DocumentVersionID: "ver-1", PipelineRunID: "run-1",
				StageRunID: "3", IdempotencyKey: "run-1:chunk",
			},
			TaskType: TypeTask, Stage: StageChunk,
		}
		if err := worker.Process(ctx, task); err != nil {
			t.Fatalf("chunk Process: %v", err)
		}
		if spyWriter.deleteCalls != 1 || spyWriter.indexChunks != 1 {
			t.Fatalf("expected 1 delete + 1 indexChunks, got delete=%d index=%d", spyWriter.deleteCalls, spyWriter.indexChunks)
		}
		if spyWriter.lastDeleteTen != "tenant-a" || spyWriter.lastChunkTen != "tenant-a" {
			t.Fatalf("expected tenant-a on index ctx, got delete=%q chunks=%q", spyWriter.lastDeleteTen, spyWriter.lastChunkTen)
		}
	})
}

func assertMonotonicTableOrder(t *testing.T, label string, events []string, rank map[string]int) {
	t.Helper()
	lastRank := -1
	lastTable := ""
	for _, table := range events {
		r, ok := rank[table]
		if !ok {
			continue
		}
		if r < lastRank {
			t.Fatalf("%s inverted global lock order: touched %q (rank %d) after %q (rank %d); sequence=%v",
				label, table, r, lastTable, lastRank, events)
		}
		if r > lastRank {
			lastRank = r
			lastTable = table
		}
	}
}

func TestIngestionGlobalLockOrderAndStageChunkDocumentFence(t *testing.T) {
	ctx := context.Background()
	globalRank := map[string]int{
		"task_inbox":        1,
		"knowledge_bases":   2,
		"documents":         3,
		"document_versions": 4,
		"pipeline_runs":     5,
		"stage_runs":        6,
	}

	// 1. StageChunk locks documents BEFORE document_versions, and rejects deleted/cancelled parent docs.
	t.Run("stage_chunk_locks_document_before_version_and_rejects_deleted_or_cancelled_doc", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		var version models.DocumentVersion
		if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
			t.Fatalf("load version: %v", err)
		}
		var mu sync.Mutex
		var touched []string
		record := func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table == "" {
				return
			}
			if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx {
				return
			}
			mu.Lock()
			touched = append(touched, tx.Statement.Table)
			mu.Unlock()
		}
		_ = db.Callback().Query().After("gorm:query").Register("test:chunk_order_q", record)
		_ = db.Callback().Update().After("gorm:update").Register("test:chunk_order_u", record)

		rows := []chunkRow{
			{ID: "p-order-1", Ordinal: 0, Content: "parent", ContentHash: "hp"},
			{ID: "c-order-1", ParentID: "p-order-1", Ordinal: 0, Content: "hello", ContentHash: "h1", IndexRole: IndexRoleBoth},
		}
		if err := worker.replaceAndIndexVersionChunksFenced(ctx, "", version, rows, nil, IndexModeStandard, chunkCoverage{}); err != nil {
			t.Fatalf("replaceAndIndexVersionChunksFenced happy path: %v", err)
		}
		mu.Lock()
		seq := append([]string(nil), touched...)
		mu.Unlock()
		docIdx, verIdx := -1, -1
		for i, tbl := range seq {
			if tbl == "documents" && docIdx == -1 {
				docIdx = i
			}
			if tbl == "document_versions" && verIdx == -1 {
				verIdx = i
			}
		}
		if docIdx == -1 || verIdx == -1 || docIdx > verIdx {
			t.Fatalf("StageChunk must lock documents before document_versions; sequence=%v", seq)
		}

		// Soft-deleted parent document must abort with ErrVersionSuperseded.
		deletedAt := time.Now().UTC()
		if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Update("deleted_at", &deletedAt).Error; err != nil {
			t.Fatalf("soft-delete doc: %v", err)
		}
		if err := worker.replaceAndIndexVersionChunksFenced(ctx, "", version, rows, nil, IndexModeStandard, chunkCoverage{}); !errors.Is(err, apperror.ErrVersionSuperseded) {
			t.Fatalf("StageChunk on deleted parent doc = %v, want ErrVersionSuperseded", err)
		}

		// Cancelled parent document must also abort with ErrVersionSuperseded.
		if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{"deleted_at": nil, "status": StatusCancelled}).Error; err != nil {
			t.Fatalf("cancel doc: %v", err)
		}
		if err := worker.replaceAndIndexVersionChunksFenced(ctx, "", version, rows, nil, IndexModeStandard, chunkCoverage{}); !errors.Is(err, apperror.ErrVersionSuperseded) {
			t.Fatalf("StageChunk on cancelled parent doc = %v, want ErrVersionSuperseded", err)
		}
	})

	// 2. workerStage.Succeed, failStageRecords, cancelSupersededStage, and cancelOtherPipelines
	//    must strictly obey: document_versions -> pipeline_runs -> stage_runs.
	t.Run("pipeline_stage_and_cancel_writes_obey_global_lock_order", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		now := time.Now().UTC()
		if err := db.Model(&models.StageRun{}).Where("idempotency_key = ?", "run-1:parse").
			Update("status", StageProcessing).Error; err != nil {
			t.Fatalf("set stage processing: %v", err)
		}
		if err := db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusParsing).Error; err != nil {
			t.Fatalf("set pipeline parsing: %v", err)
		}

		var mu sync.Mutex
		var writes []string
		reset := func() {
			mu.Lock()
			writes = nil
			mu.Unlock()
		}
		capture := func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table == "" {
				return
			}
			mu.Lock()
			writes = append(writes, tx.Statement.Table)
			mu.Unlock()
		}
		_ = db.Callback().Update().After("gorm:update").Register("test:lock_order_u", capture)

		task := Task{
			Envelope: Envelope{
				TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a",
				DocumentVersionID: "ver-1", PipelineRunID: "run-1", StageRunID: "1",
				IdempotencyKey: "run-1:parse",
			},
			TaskType: TypeTask, Stage: StageParse,
		}

		// a) workerStage.Succeed: pipeline_runs -> stage_runs
		reset()
		if err := db.Transaction(func(tx *gorm.DB) error {
			_, err := (workerStage{task: task}).Succeed(tx, now)
			return err
		}); err != nil {
			t.Fatalf("workerStage.Succeed: %v", err)
		}
		assertMonotonicTableOrder(t, "workerStage.Succeed", writes, globalRank)

		// b) failStageRecords: document_versions -> pipeline_runs -> stage_runs
		reset()
		if err := db.Transaction(func(tx *gorm.DB) error {
			return failStageRecords(tx, task, "err_code", "boom", now)
		}); err != nil {
			t.Fatalf("failStageRecords: %v", err)
		}
		assertMonotonicTableOrder(t, "failStageRecords", writes, globalRank)

		// c) cancelSupersededStage: pipeline_runs -> stage_runs
		_ = db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusParsing).Error
		_ = db.Model(&models.StageRun{}).Where("idempotency_key = ?", "run-1:parse").Update("status", StageProcessing).Error
		reset()
		if err := worker.cancelSupersededStage(ctx, task); err != nil {
			t.Fatalf("cancelSupersededStage: %v", err)
		}
		assertMonotonicTableOrder(t, "cancelSupersededStage", writes, globalRank)

		// d) cancelOtherPipelines: document_versions -> pipeline_runs -> stage_runs
		_ = db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("status", StatusParsing).Error
		_ = db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusParsing).Error
		_ = db.Model(&models.StageRun{}).Where("idempotency_key = ?", "run-1:parse").Update("status", StageProcessing).Error
		reset()
		if err := db.Transaction(func(tx *gorm.DB) error {
			return cancelOtherPipelines(tx, "tenant-a", "doc-a", "ver-new")
		}); err != nil {
			t.Fatalf("cancelOtherPipelines: %v", err)
		}
		assertMonotonicTableOrder(t, "cancelOtherPipelines", writes, globalRank)
	})
}
