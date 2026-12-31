package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type stubReader struct {
	result ParseResult
	err    error
}

func (r *stubReader) Parse(context.Context, SourceObject, []byte) (ParseResult, error) {
	return r.result, r.err
}

type rowStreamingReader struct {
	result  ParseResult
	batches []TableRowBatch
}

func (r *rowStreamingReader) Parse(context.Context, SourceObject, []byte) (ParseResult, error) {
	return r.result, nil
}

func (r *rowStreamingReader) ParseBlocksStreamRows(_ context.Context, _ SourceObject, _ io.Reader, _, _ int64, onRows func(TableRowBatch) error) (ParseResult, error) {
	for _, batch := range r.batches {
		if err := onRows(batch); err != nil {
			return ParseResult{}, err
		}
	}
	return r.result, nil
}

type recordingMaterializer struct {
	cleared      []TableMaterializeTarget
	clearErr     error
	clearErrs    []error
	batches      map[string]int
	written      []TableRowBatch
	transportErr map[string]error
	sheetErr     map[string]string
}

func (m *recordingMaterializer) ClearVersion(_ context.Context, target TableMaterializeTarget) error {
	m.cleared = append(m.cleared, target)
	if len(m.clearErrs) > 0 {
		err := m.clearErrs[0]
		m.clearErrs = m.clearErrs[1:]
		return err
	}
	return m.clearErr
}

func (m *recordingMaterializer) WriteBatch(_ context.Context, target TableMaterializeTarget, batch TableRowBatch) (TableMaterializeResult, error) {
	m.batches[batch.Sheet]++
	copiedBatch := batch
	if len(batch.Header) > 0 {
		copiedBatch.Header = append([]string(nil), batch.Header...)
	}
	if len(batch.Rows) > 0 {
		copiedBatch.Rows = make([][]string, len(batch.Rows))
		for i, row := range batch.Rows {
			copiedBatch.Rows[i] = append([]string(nil), row...)
		}
	}
	m.written = append(m.written, copiedBatch)
	if err := m.transportErr[batch.Sheet]; err != nil {
		return TableMaterializeResult{}, err
	}
	if message, ok := m.sheetErr[batch.Sheet]; ok {
		return TableMaterializeResult{}, &TableSheetError{Status: 400, Message: message}
	}
	result := TableMaterializeResult{
		Rows: batch.ParsedRows, URI: "tablehouse/tenant=" + target.TenantID + "/ver=" + target.VersionID + "/sheet=" + batch.Sheet,
		ColumnTypes: batch.ColumnTypes, ContentHash: batch.ContentHash,
	}
	if batch.SheetDone {
		result.Status = MaterializeStatusReady
	}
	return result, nil
}

func TestParseStageStreamsRowsToTablehouse(t *testing.T) {
	worker, db, objects, _, _ := newWorkerFixture(t)
	reader := &rowStreamingReader{
		result: ParseResult{
			Title: "Workbook", ParserVersion: "v1",
			Blocks: []DocumentBlock{{Kind: "table", Text: "name | qty\npen | 2", Table: &TableMeta{Sheet: "Sheet1", Header: []string{"name", "qty"}, RowStart: 2, RowEnd: 2, ColumnCount: 2}}},
		},
		batches: []TableRowBatch{
			{Sheet: "Sheet1", Header: []string{"name", "qty"}, ColumnTypes: []string{"string", "int"}, ParsedRows: 1, Rows: [][]string{{"pen", "2"}}},
			{Sheet: "Sheet1", ParsedRows: 2, SheetDone: true, ContentHash: "hash-1", Rows: [][]string{{"tape", "5"}}},
			{Sheet: "Broken", Header: []string{"id"}, ColumnTypes: []string{"string"}, ParsedRows: 1, Rows: [][]string{{"x"}}},
			{Sheet: "Broken", ParsedRows: 2, SheetDone: true, Rows: [][]string{{"y"}}},
		},
	}
	materializer := &recordingMaterializer{
		batches:  map[string]int{},
		sheetErr: map[string]string{"Broken": "sheet row limit exceeded"},
	}
	worker.reader = reader
	worker.SetTableMaterializer(materializer)
	worker.SetParseTransport(1024, time.Second)
	if err := runStage(t, worker, db, StageParse); err != nil {
		t.Fatalf("parse stage: %v", err)
	}
	if len(materializer.cleared) != 1 || materializer.cleared[0].VersionID != "ver-1" || materializer.cleared[0].KnowledgeBaseID != "kb-a" {
		t.Fatalf("clear calls = %+v", materializer.cleared)
	}
	if materializer.batches["Sheet1"] != 2 {
		t.Fatalf("sheet1 batches = %d", materializer.batches["Sheet1"])
	}
	if materializer.batches["Broken"] != 1 {
		t.Fatalf("broken sheet batches = %d, want 1 (skipped after rejection)", materializer.batches["Broken"])
	}
	var version models.DocumentVersion
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load version: %v", err)
	}
	var normalized NormalizedDocument
	if err := json.Unmarshal(objects.data[version.NormalizedKey], &normalized); err != nil {
		t.Fatalf("decode normalized: %v", err)
	}
	good, ok := normalized.Materialize["Sheet1"]
	if !ok || good.Status != MaterializeStatusReady || good.Rows != 2 || good.URI == "" || good.ContentHash != "hash-1" {
		t.Fatalf("sheet1 materialize = %+v", normalized.Materialize)
	}
	broken, ok := normalized.Materialize["Broken"]
	if !ok || broken.Status != MaterializeStatusFailed || broken.Error != "sheet row limit exceeded" || broken.URI != "" {
		t.Fatalf("broken materialize = %+v", normalized.Materialize)
	}
}

func TestRowForwarderPropagatesTransportErrors(t *testing.T) {
	worker := &PipelineWorker{}
	materializer := &recordingMaterializer{
		batches:      map[string]int{},
		transportErr: map[string]error{"Sheet1": errors.New("connection refused")},
	}
	worker.SetTableMaterializer(materializer)
	if err := worker.rowForwarder(context.Background(), TableMaterializeTarget{}, map[string]TableMaterializeResult{})(TableRowBatch{Sheet: "Sheet1"}); err == nil {
		t.Fatalf("transport error must abort the parse stage")
	}
}

func TestParseAndNormalizeEnforceDLPOnTablehouseParquet(t *testing.T) {
	// 1. DLP MASK masks PII inside both table header and row cells in a single
	//    DLP batch BEFORE calling materializer.WriteBatch, without mutating
	//    caller-owned header/row slices.
	t.Run("mask_header_and_rows_before_write_batch", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		origHeader := []string{"name", "phone_13812345678", ""}
		origRows := [][]string{
			{"Alice", "13812345678", ""},
			{"Bob", "safe-value", "   "},
		}
		reader := &rowStreamingReader{
			result: ParseResult{
				Title: "Contacts", ParserVersion: "v1",
				Blocks: []DocumentBlock{{Kind: "table", Text: "name | phone_13812345678\nAlice | 13812345678", Table: &TableMeta{Sheet: "Contacts", Header: []string{"name", "phone_13812345678", "note"}, RowStart: 2, RowEnd: 3, ColumnCount: 3}}},
			},
			batches: []TableRowBatch{
				{Sheet: "Contacts", Header: origHeader, ColumnTypes: []string{"string", "string", "string"}, ParsedRows: 2, SheetDone: true, Rows: origRows},
			},
		}
		materializer := &recordingMaterializer{batches: map[string]int{}}
		dlpStub := &stubChunkDLPProcessor{maskSource: "13812345678", maskTarget: "138****5678"}
		worker.reader = reader
		worker.SetTableMaterializer(materializer)
		worker.SetParseTransport(1024, time.Second)
		worker.SetDLPProcessor(dlpStub)

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("parse stage with DLP mask: %v", err)
		}
		if dlpStub.callCount != 1 {
			t.Fatalf("DLP ProcessIngestBlocks calls = %d, want 1 (header + rows in single batch)", dlpStub.callCount)
		}
		if len(materializer.written) != 1 {
			t.Fatalf("written batches = %d, want 1", len(materializer.written))
		}
		gotHeader := materializer.written[0].Header
		if gotHeader[0] != "name" || gotHeader[1] != "phone_138****5678" || gotHeader[2] != "" {
			t.Fatalf("written header = %v, want masked header phone_138****5678", gotHeader)
		}
		if origHeader[1] != "phone_13812345678" {
			t.Fatalf("rowForwarder mutated caller-owned header slice in place")
		}
		gotRow := materializer.written[0].Rows[0]
		if gotRow[0] != "Alice" || gotRow[1] != "138****5678" || gotRow[2] != "" {
			t.Fatalf("written row = %v, want masked phone 138****5678", gotRow)
		}
		if origRows[0][1] != "13812345678" {
			t.Fatalf("rowForwarder mutated caller-owned row slice in place")
		}
	})

	// 1b. DLP MASK also masks PII in batch.Header on empty-rows SheetDone batches.
	t.Run("mask_header_on_empty_rows_sheet_done_batch", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		origHeader := []string{"owner_13812345678", "qty"}
		reader := &rowStreamingReader{
			result: ParseResult{
				Title: "EmptySheet", ParserVersion: "v1",
				Blocks: []DocumentBlock{{Kind: "table", Text: "owner | qty"}},
			},
			batches: []TableRowBatch{
				{Sheet: "EmptySheet", Header: origHeader, ColumnTypes: []string{"string", "int"}, ParsedRows: 0, SheetDone: true, Rows: nil},
			},
		}
		materializer := &recordingMaterializer{batches: map[string]int{}}
		worker.reader = reader
		worker.SetTableMaterializer(materializer)
		worker.SetParseTransport(1024, time.Second)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{maskSource: "13812345678", maskTarget: "138****5678"})

		if err := runStage(t, worker, db, StageParse); err != nil {
			t.Fatalf("parse stage with empty-rows header mask: %v", err)
		}
		if len(materializer.written) != 1 {
			t.Fatalf("written batches = %d, want 1", len(materializer.written))
		}
		if got := materializer.written[0].Header; len(got) != 2 || got[0] != "owner_138****5678" || got[1] != "qty" {
			t.Fatalf("written empty-rows header = %v, want masked owner_138****5678", got)
		}
		if origHeader[0] != "owner_13812345678" {
			t.Fatalf("rowForwarder mutated caller-owned empty-rows header slice in place")
		}
	})

	// 2. DLP BLOCK in rowForwarder immediately stops forwarding, clears already-written
	//    Parquet batches via ClearVersion, and fails StageParse terminally with CodeDLPBlocked.
	t.Run("block_rows_clears_version_and_fails_terminally", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		reader := &rowStreamingReader{
			result: ParseResult{
				Title: "Contacts", ParserVersion: "v1",
				Blocks: []DocumentBlock{{Kind: "table", Text: "name | phone\nAlice | ok"}},
			},
			batches: []TableRowBatch{
				{Sheet: "Contacts", Header: []string{"name", "phone"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 1, Rows: [][]string{{"Alice", "ok"}}},
				{Sheet: "Contacts", Header: []string{"name", "phone"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 2, SheetDone: true, Rows: [][]string{{"Bob", "13812345678"}}},
			},
		}
		materializer := &recordingMaterializer{batches: map[string]int{}}
		worker.reader = reader
		worker.SetTableMaterializer(materializer)
		worker.SetParseTransport(1024, time.Second)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

		expectTerminalStageFailure(t, worker, db, StageParse, apperror.CodeDLPBlocked)
		// Initial ClearVersion at parse start + ClearVersion on DLP block = 2 calls.
		if len(materializer.cleared) != 2 {
			t.Fatalf("ClearVersion calls = %d, want 2 (initial + DLP block cleanup)", len(materializer.cleared))
		}
		// Batch 1 was written before batch 2 triggered block; batch 2 must never be written.
		if len(materializer.written) != 1 {
			t.Fatalf("written batches = %d, want 1 (blocked batch must not be written)", len(materializer.written))
		}
	})

	// 2b. DLP BLOCK on batch 1 header (with rows) skips redundant ClearVersion
	//     because no WriteBatch occurred yet; DLP BLOCK on a subsequent
	//     empty-rows SheetDone header clears previously written batches.
	t.Run("block_header_with_rows_and_empty_rows_sheet_done", func(t *testing.T) {
		t.Run("first_batch_header_skips_redundant_clear", func(t *testing.T) {
			worker, db, _, _, _ := newWorkerFixture(t)
			reader := &rowStreamingReader{
				result: ParseResult{
					Title: "Contacts", ParserVersion: "v1",
					Blocks: []DocumentBlock{{Kind: "table", Text: "name | phone\nAlice | ok"}},
				},
				batches: []TableRowBatch{
					{Sheet: "Contacts", Header: []string{"name", "phone_13812345678"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 1, SheetDone: true, Rows: [][]string{{"Alice", "ok"}}},
				},
			}
			materializer := &recordingMaterializer{batches: map[string]int{}}
			worker.reader = reader
			worker.SetTableMaterializer(materializer)
			worker.SetParseTransport(1024, time.Second)
			worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

			expectTerminalStageFailure(t, worker, db, StageParse, apperror.CodeDLPBlocked)
			// Only the initial ClearVersion at parse start ran; no WriteBatch occurred.
			if len(materializer.cleared) != 1 {
				t.Fatalf("ClearVersion calls = %d, want 1 (no extra clear when nothing was written)", len(materializer.cleared))
			}
			if len(materializer.written) != 0 {
				t.Fatalf("written batches = %d, want 0", len(materializer.written))
			}
		})

		t.Run("empty_rows_sheet_done_header_clears_prior_batches", func(t *testing.T) {
			worker, db, _, _, _ := newWorkerFixture(t)
			reader := &rowStreamingReader{
				result: ParseResult{
					Title: "Contacts", ParserVersion: "v1",
					Blocks: []DocumentBlock{{Kind: "table", Text: "name | phone\nAlice | ok"}},
				},
				batches: []TableRowBatch{
					{Sheet: "Contacts", Header: []string{"name", "phone"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 1, Rows: [][]string{{"Alice", "ok"}}},
					{Sheet: "Contacts", Header: []string{"name", "phone_13812345678"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 1, SheetDone: true, Rows: nil},
				},
			}
			materializer := &recordingMaterializer{batches: map[string]int{}}
			worker.reader = reader
			worker.SetTableMaterializer(materializer)
			worker.SetParseTransport(1024, time.Second)
			worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

			expectTerminalStageFailure(t, worker, db, StageParse, apperror.CodeDLPBlocked)
			if len(materializer.cleared) != 2 {
				t.Fatalf("ClearVersion calls = %d, want 2 (initial + DLP block cleanup)", len(materializer.cleared))
			}
			if len(materializer.written) != 1 {
				t.Fatalf("written batches = %d, want 1", len(materializer.written))
			}
		})
	})

	// 2c. If ClearVersion fails after a DLP block in rowForwarder, StageParse
	//     MUST return a retryable (non-terminal) error so blocked Parquet files
	//     are never stranded permanently.
	t.Run("row_forwarder_clear_version_failure_returns_retryable_error", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		reader := &rowStreamingReader{
			result: ParseResult{
				Title: "Contacts", ParserVersion: "v1",
				Blocks: []DocumentBlock{{Kind: "table", Text: "name | phone\nAlice | ok"}},
			},
			batches: []TableRowBatch{
				{Sheet: "Contacts", Header: []string{"name", "phone"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 1, Rows: [][]string{{"Alice", "ok"}}},
				{Sheet: "Contacts", Header: []string{"name", "phone"}, ColumnTypes: []string{"string", "string"}, ParsedRows: 2, SheetDone: true, Rows: [][]string{{"Bob", "13812345678"}}},
			},
		}
		// Initial parse-start clear succeeds; post-DLP-block clear fails transiently.
		materializer := &recordingMaterializer{
			batches:   map[string]int{},
			clearErrs: []error{nil, errors.New("tablehouse timeout")},
		}
		worker.reader = reader
		worker.SetTableMaterializer(materializer)
		worker.SetParseTransport(1024, time.Second)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

		err := worker.Process(context.Background(), workerTaskForStage(t, db, StageParse))
		if err == nil || !strings.Contains(err.Error(), "clear tablehouse after dlp block") {
			t.Fatalf("StageParse Process = %v, want retryable clear tablehouse after dlp block error", err)
		}
		if apperror.IsTerminal(err) {
			t.Fatalf("ClearVersion failure on DLP block must NOT be terminal: %v", err)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", "run-1:"+StageParse).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.ProcessedAt != nil {
			t.Fatalf("retryable ClearVersion failure must not permanently finish inbox: processed_at=%v", inbox.ProcessedAt)
		}

		// Once TableHouse recovers, retrying StageParse clears Parquet and settles terminally.
		if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "run-1:"+StageParse).
			Updates(map[string]any{"lease_owner": "", "lease_until": nil}).Error; err != nil {
			t.Fatalf("clear lease for retry: %v", err)
		}
		expectTerminalStageFailure(t, worker, db, StageParse, apperror.CodeDLPBlocked)
	})

	// 3. DLP BLOCK in StageNormalize clears Parquet batches materialized during
	//    parse when normalized.Materialize is non-empty, skips ClearVersion on
	//    non-tabular documents, and returns a retryable error if ClearVersion fails.
	t.Run("normalize_dlp_block_clears_materialized_version", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		normKey := normalizedKeyFor(models.DocumentVersion{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", ID: "ver-1"})
		payload, err := json.Marshal(NormalizedDocument{
			SchemaVersion: SchemaNormalizedDocument,
			Blocks:        []DocumentBlock{{Text: "prose paragraph containing 13812345678"}},
			Materialize: map[string]TableMaterializeResult{
				"Contacts": {Status: MaterializeStatusReady, Rows: 1},
			},
		})
		if err != nil {
			t.Fatalf("marshal normalized: %v", err)
		}
		objects.data[normKey] = payload
		if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
			"status": StatusParsed, "normalized_key": normKey,
		}).Error; err != nil {
			t.Fatalf("seed parsed version: %v", err)
		}
		materializer := &recordingMaterializer{batches: map[string]int{}}
		worker.SetTableMaterializer(materializer)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

		expectTerminalStageFailure(t, worker, db, StageNormalize, apperror.CodeDLPBlocked)
		if len(materializer.cleared) != 1 || materializer.cleared[0].VersionID != "ver-1" {
			t.Fatalf("expected ClearVersion for ver-1 on StageNormalize DLP block, got %+v", materializer.cleared)
		}
	})

	t.Run("normalize_dlp_block_skips_clear_when_non_tabular", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		normKey := normalizedKeyFor(models.DocumentVersion{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", ID: "ver-1"})
		payload, err := json.Marshal(NormalizedDocument{
			SchemaVersion: SchemaNormalizedDocument,
			Blocks:        []DocumentBlock{{Text: "prose paragraph containing 13812345678"}},
		})
		if err != nil {
			t.Fatalf("marshal normalized: %v", err)
		}
		objects.data[normKey] = payload
		if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
			"status": StatusParsed, "normalized_key": normKey,
		}).Error; err != nil {
			t.Fatalf("seed parsed version: %v", err)
		}
		materializer := &recordingMaterializer{batches: map[string]int{}, clearErr: errors.New("should not be called")}
		worker.SetTableMaterializer(materializer)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

		expectTerminalStageFailure(t, worker, db, StageNormalize, apperror.CodeDLPBlocked)
		if len(materializer.cleared) != 0 {
			t.Fatalf("non-tabular normalize DLP block must skip ClearVersion, got %+v", materializer.cleared)
		}
	})

	t.Run("normalize_clear_version_failure_returns_retryable_error", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		normKey := normalizedKeyFor(models.DocumentVersion{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", ID: "ver-1"})
		payload, err := json.Marshal(NormalizedDocument{
			SchemaVersion: SchemaNormalizedDocument,
			Blocks:        []DocumentBlock{{Text: "prose paragraph containing 13812345678"}},
			Materialize: map[string]TableMaterializeResult{
				"Contacts": {Status: MaterializeStatusReady, Rows: 1},
			},
		})
		if err != nil {
			t.Fatalf("marshal normalized: %v", err)
		}
		objects.data[normKey] = payload
		if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
			"status": StatusParsed, "normalized_key": normKey,
		}).Error; err != nil {
			t.Fatalf("seed parsed version: %v", err)
		}
		materializer := &recordingMaterializer{
			batches:  map[string]int{},
			clearErr: errors.New("s3 delete failed"),
		}
		worker.SetTableMaterializer(materializer)
		worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

		if err := db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusForStage(StageNormalize)).Error; err != nil {
			t.Fatalf("set pipeline status: %v", err)
		}
		err = worker.Process(context.Background(), workerTaskForStage(t, db, StageNormalize))
		if err == nil || !strings.Contains(err.Error(), "clear tablehouse after dlp block") {
			t.Fatalf("StageNormalize Process = %v, want retryable clear tablehouse after dlp block error", err)
		}
		if apperror.IsTerminal(err) {
			t.Fatalf("normalize ClearVersion failure must NOT be terminal: %v", err)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", "run-1:"+StageNormalize).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.ProcessedAt != nil {
			t.Fatalf("retryable normalize ClearVersion failure must not permanently finish inbox: processed_at=%v", inbox.ProcessedAt)
		}

		// Once ClearVersion recovers, retrying StageNormalize clears Parquet and settles terminally.
		materializer.clearErr = nil
		if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "run-1:"+StageNormalize).
			Updates(map[string]any{"lease_owner": "", "lease_until": nil}).Error; err != nil {
			t.Fatalf("clear lease for retry: %v", err)
		}
		expectTerminalStageFailure(t, worker, db, StageNormalize, apperror.CodeDLPBlocked)
		if len(materializer.cleared) != 2 {
			t.Fatalf("ClearVersion calls after retry = %d, want 2", len(materializer.cleared))
		}
	})

	// 4. DLP MASK in StageNormalize masks PII across blocks[].Text,
	//    blocks[].Table.Header, normalized.Sheets[].Header, and
	//    normalized.Sheets[].SampleRows before persisting normalized.json.
	t.Run("normalize_masks_sheet_header_sample_rows_and_block_table_header", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		normKey := normalizedKeyFor(models.DocumentVersion{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", ID: "ver-1"})
		payload, err := json.Marshal(NormalizedDocument{
			SchemaVersion: SchemaNormalizedDocument,
			Sheets: []SheetMeta{
				{
					Name:       "Contacts",
					Header:     []string{"name", "phone_13812345678", ""},
					SampleRows: []string{"Alice | 13812345678", "Bob | ok"},
				},
			},
			Blocks: []DocumentBlock{
				{
					Kind: "table",
					Text: "name | phone_13812345678\nAlice | 13812345678",
					Table: &TableMeta{
						Sheet:  "Contacts",
						Header: []string{"name", "phone_13812345678", ""},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("marshal normalized: %v", err)
		}
		objects.data[normKey] = payload
		if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
			"status": StatusParsed, "normalized_key": normKey,
		}).Error; err != nil {
			t.Fatalf("seed parsed version: %v", err)
		}
		dlpStub := &stubChunkDLPProcessor{maskSource: "13812345678", maskTarget: "138****5678"}
		worker.SetDLPProcessor(dlpStub)

		if err := runStage(t, worker, db, StageNormalize); err != nil {
			t.Fatalf("StageNormalize mask: %v", err)
		}
		if dlpStub.callCount != 1 {
			t.Fatalf("DLP calls = %d, want 1 combined call", dlpStub.callCount)
		}
		rawSaved := string(objects.data[normKey])
		if strings.Contains(rawSaved, "13812345678") {
			t.Fatalf("unmasked PII leaked into normalized.json: %s", rawSaved)
		}
		var saved NormalizedDocument
		if err := json.Unmarshal(objects.data[normKey], &saved); err != nil {
			t.Fatalf("unmarshal saved normalized: %v", err)
		}
		if got := saved.Sheets[0].Header; len(got) != 3 || got[1] != "phone_138****5678" {
			t.Fatalf("saved Sheets[0].Header = %v", got)
		}
		if got := saved.Sheets[0].SampleRows; len(got) != 2 || got[0] != "Alice | 138****5678" || got[1] != "Bob | ok" {
			t.Fatalf("saved Sheets[0].SampleRows = %v", got)
		}
		if got := saved.Blocks[0].Table.Header; len(got) != 3 || got[1] != "phone_138****5678" {
			t.Fatalf("saved Blocks[0].Table.Header = %v", got)
		}
		if !strings.Contains(saved.Blocks[0].Text, "138****5678") {
			t.Fatalf("saved Blocks[0].Text = %q, want masked phone", saved.Blocks[0].Text)
		}
	})

	// 5. DLP BLOCK in StageNormalize blocks PII occurring ONLY in
	//    Sheets[].Header, Sheets[].SampleRows, or Blocks[].Table.Header.
	t.Run("normalize_blocks_pii_in_table_metadata_fields", func(t *testing.T) {
		cases := []struct {
			name string
			doc  NormalizedDocument
		}{
			{
				name: "sheets_header",
				doc: NormalizedDocument{
					SchemaVersion: SchemaNormalizedDocument,
					Blocks:        []DocumentBlock{{Kind: "table", Text: "safe text"}},
					Sheets:        []SheetMeta{{Name: "S1", Header: []string{"name", "phone_13812345678"}}},
					Materialize:   map[string]TableMaterializeResult{"S1": {Status: MaterializeStatusReady, Rows: 1}},
				},
			},
			{
				name: "sheets_sample_rows",
				doc: NormalizedDocument{
					SchemaVersion: SchemaNormalizedDocument,
					Blocks:        []DocumentBlock{{Kind: "table", Text: "safe text"}},
					Sheets:        []SheetMeta{{Name: "S1", Header: []string{"name", "phone"}, SampleRows: []string{"Alice | 13812345678"}}},
					Materialize:   map[string]TableMaterializeResult{"S1": {Status: MaterializeStatusReady, Rows: 1}},
				},
			},
			{
				name: "block_table_header",
				doc: NormalizedDocument{
					SchemaVersion: SchemaNormalizedDocument,
					Blocks: []DocumentBlock{{
						Kind:  "table",
						Text:  "safe text",
						Table: &TableMeta{Sheet: "S1", Header: []string{"name", "phone_13812345678"}},
					}},
					Materialize: map[string]TableMaterializeResult{"S1": {Status: MaterializeStatusReady, Rows: 1}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				worker, db, objects, _, _ := newWorkerFixture(t)
				normKey := normalizedKeyFor(models.DocumentVersion{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", ID: "ver-1"})
				payload, err := json.Marshal(tc.doc)
				if err != nil {
					t.Fatalf("marshal normalized: %v", err)
				}
				objects.data[normKey] = payload
				if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
					"status": StatusParsed, "normalized_key": normKey,
				}).Error; err != nil {
					t.Fatalf("seed parsed version: %v", err)
				}
				materializer := &recordingMaterializer{batches: map[string]int{}}
				worker.SetTableMaterializer(materializer)
				worker.SetDLPProcessor(&stubChunkDLPProcessor{block: true, maskSource: "13812345678"})

				expectTerminalStageFailure(t, worker, db, StageNormalize, apperror.CodeDLPBlocked)
				if len(materializer.cleared) != 1 || materializer.cleared[0].VersionID != "ver-1" {
					t.Fatalf("%s: expected ClearVersion for ver-1, got %+v", tc.name, materializer.cleared)
				}
			})
		}
	})
}

type recordingIndexWriter struct {
	db              *gorm.DB
	deletedVersions []string
	indexedChunks   []string
	indexedVersions []string
	embeddingModel  string
	embeddings      int
	deleteErr       error
	indexChunksErr  error
	writeErr        error
	indexVersionErr error
}

func (w *recordingIndexWriter) IndexChunks(_ context.Context, versionID string, chunks []ChunkDocument) error {
	w.indexedChunks = append(w.indexedChunks, versionID)
	if len(chunks) == 0 {
		return errors.New("no chunks")
	}
	return w.indexChunksErr
}

func (w *recordingIndexWriter) DeleteVersion(_ context.Context, versionID string) error {
	w.deletedVersions = append(w.deletedVersions, versionID)
	return w.deleteErr
}

func (w *recordingIndexWriter) IndexVersion(_ context.Context, versionID string) error {
	w.indexedVersions = append(w.indexedVersions, versionID)
	return w.indexVersionErr
}

func (w *recordingIndexWriter) WriteEmbeddings(_ context.Context, versionID, model string, records []EmbeddingRecord) error {
	if w.writeErr != nil {
		return w.writeErr
	}
	w.embeddingModel = model
	w.embeddings += len(records)
	for _, record := range records {
		if err := w.db.Model(&models.Chunk{}).Where("id = ?", record.ChunkID).
			Updates(map[string]any{"status": StatusEmbedded, "embedding_dimension": len(record.Vector)}).Error; err != nil {
			return err
		}
	}
	return nil
}

type recordingProjection struct {
	invalidated []string
	noted       []string
	err         error
}

func (p *recordingProjection) InvalidateProjectionState(_ context.Context, _, knowledgeBaseID string) error {
	p.invalidated = append(p.invalidated, knowledgeBaseID)
	return p.err
}

func (p *recordingProjection) TriggerWiki(_ context.Context, _, knowledgeBaseID, packageID string, _ int64) error {
	return p.err
}

func (p *recordingProjection) TriggerRelation(_ context.Context, _, knowledgeBaseID, packageID string, _ int64) error {
	return p.err
}

func (p *recordingProjection) NoteEvidenceChange(_ context.Context, _, _, packageID string) error {
	p.noted = append(p.noted, packageID)
	return p.err
}

type failingChunkingResolver struct{ err error }

func (r failingChunkingResolver) ChunkerFor(context.Context, string, string) (Chunker, error) {
	return nil, r.err
}

type staticEmbeddingResolver struct {
	binding  embedding.Binding
	embedder Embedder
	err      error
}

func (r staticEmbeddingResolver) ResolveEmbedding(context.Context, string, string) (embedding.Binding, Embedder, error) {
	return r.binding, r.embedder, r.err
}

type shortEmbedder struct{ dimension int }

func (e shortEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	return [][]float32{make([]float32, e.dimension)}, nil
}
func (e shortEmbedder) Dimension() int { return e.dimension }
func (e shortEmbedder) Name() string   { return "short-embed" }

func newWorkerFixture(t *testing.T) (*PipelineWorker, *gorm.DB, *memoryObjects, *recordingIndexWriter, *stubReader) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(&models.KnowledgeBase{}, &models.Chunk{}, &models.EmbeddingMigration{}, &models.AuditLog{}); err != nil {
		t.Fatalf("migrate worker tables: %v", err)
	}
	now := time.Now()
	if err := db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "user-a", Name: "KB", ACLVersion: 3, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed knowledge base: %v", err)
	}
	if err := db.Create(&models.Document{
		ID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
		Filename: "doc.txt", MimeType: "text/plain", Status: StatusParsing, LatestVersionID: "ver-1",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed document: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "hash-1", SizeBytes: 11, SourceObjectKey: "source-key",
		Status: StatusParsing, ACLVersion: 3, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if err := db.Create(&models.PipelineRun{
		ID: "run-1", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a", DocumentVersionID: "ver-1", RequestID: "req-1", TraceID: "trace-1",
		IdempotencyKey: "doc-a:ver-1:parse", Status: StatusParsing, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if err := db.Create(&models.StageRun{
		PipelineRunID: "run-1", Stage: StageParse, Status: StagePending, IdempotencyKey: "run-1:parse",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed parse stage: %v", err)
	}
	for _, stage := range []string{StageNormalize, StageChunk, StageEmbed, StageIndex} {
		if err := db.Create(&models.StageRun{
			PipelineRunID: "run-1", Stage: stage, Status: StagePending, IdempotencyKey: "run-1:" + stage,
			CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed %s stage: %v", stage, err)
		}
	}
	objects := &memoryObjects{data: map[string][]byte{"source-key": []byte("source text")}}
	reader := &stubReader{result: ParseResult{
		Title: "Doc", Language: "en", ParserVersion: "v1",
		Blocks: []DocumentBlock{
			{Text: "Hello   world.", HeadingPath: "H1", PageNumber: 1},
			{Text: "Second block.", HeadingPath: "H2", PageNumber: 2},
		},
	}}
	writer := &recordingIndexWriter{db: db}
	worker := NewPipelineWorker(db, objects, reader, rebuildEmbedder{dimension: 8, model: "test-embed"}, writer, nil, 0)
	return worker, db, objects, writer, reader
}

func workerTaskForStage(t *testing.T, db *gorm.DB, stage string) Task {
	t.Helper()
	key := "run-1:" + stage
	var stageRow models.StageRun
	if err := db.First(&stageRow, "idempotency_key = ?", key).Error; err != nil {
		t.Fatalf("load %s stage: %v", stage, err)
	}
	var inboxes int64
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", key).Count(&inboxes).Error; err != nil {
		t.Fatalf("count inbox: %v", err)
	}
	if inboxes == 0 {
		now := time.Now()
		if err := db.Create(&models.TaskInbox{
			IdempotencyKey: key, TaskType: TypeTask, Status: inboxProcessing, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed inbox: %v", err)
		}
	}
	return Task{
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: "ver-1", PipelineRunID: "run-1",
			StageRunID: fmt.Sprint(stageRow.ID), IdempotencyKey: key,
		},
		TaskType: TypeTask, Stage: stage,
	}
}

func runStage(t *testing.T, worker *PipelineWorker, db *gorm.DB, stage string) error {
	t.Helper()
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusForStage(stage)).Error; err != nil {
		t.Fatalf("reset pipeline status: %v", err)
	}
	task := workerTaskForStage(t, db, stage)
	if err := worker.Process(context.Background(), task); err != nil {
		return err
	}
	var stageRow models.StageRun
	if err := db.First(&stageRow, "idempotency_key = ?", "run-1:"+stage).Error; err != nil {
		t.Fatalf("load stage: %v", err)
	}
	if stageRow.Status != StageSucceeded {
		t.Fatalf("%s stage status = %s, want succeeded", stage, stageRow.Status)
	}
	return nil
}

func expectTerminalStageFailure(t *testing.T, worker *PipelineWorker, db *gorm.DB, stage, wantCode string) {
	t.Helper()
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", "run-1").Update("status", StatusForStage(stage)).Error; err != nil {
		t.Fatalf("reset pipeline status: %v", err)
	}
	task := workerTaskForStage(t, db, stage)
	if err := worker.Process(context.Background(), task); err != nil {
		t.Fatalf("terminal failure must settle without an error, got %v", err)
	}
	var stageRow models.StageRun
	if err := db.First(&stageRow, "idempotency_key = ?", "run-1:"+stage).Error; err != nil {
		t.Fatalf("load stage: %v", err)
	}
	if stageRow.Status != StageFailed || stageRow.ErrorCode != wantCode {
		t.Fatalf("stage = %+v, want failed with %q", stageRow, wantCode)
	}
	var inbox models.TaskInbox
	if err := db.First(&inbox, "idempotency_key = ?", "run-1:"+stage).Error; err != nil {
		t.Fatalf("load inbox: %v", err)
	}
	if inbox.Status != inboxFailed {
		t.Fatalf("inbox status = %s, want failed", inbox.Status)
	}
}

func TestWorkerRunsEveryStageEndToEnd(t *testing.T) {
	worker, db, objects, writer, _ := newWorkerFixture(t)
	projection := &recordingProjection{}
	worker.SetProjectionTrigger(projection)

	if err := runStage(t, worker, db, StageParse); err != nil {
		t.Fatalf("parse stage: %v", err)
	}
	var version models.DocumentVersion
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load version: %v", err)
	}
	if version.Status != StatusParsed || version.NormalizedKey == "" {
		t.Fatalf("version after parse = %+v", version)
	}
	if _, ok := objects.data[version.NormalizedKey]; !ok {
		t.Fatalf("normalized object %q was not stored", version.NormalizedKey)
	}

	if err := runStage(t, worker, db, StageNormalize); err != nil {
		t.Fatalf("normalize stage: %v", err)
	}
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("reload version: %v", err)
	}
	if version.Status != StatusNormalized {
		t.Fatalf("version after normalize = %+v", version)
	}

	if err := runStage(t, worker, db, StageChunk); err != nil {
		t.Fatalf("chunk stage: %v", err)
	}
	if len(writer.deletedVersions) != 1 || len(writer.indexedChunks) != 1 {
		t.Fatalf("chunk index calls = deleted=%v indexed=%v", writer.deletedVersions, writer.indexedChunks)
	}
	var children int64
	if err := db.Model(&models.Chunk{}).Where("document_version_id = ? AND parent_id IS NOT NULL", "ver-1").Count(&children).Error; err != nil {
		t.Fatalf("count chunks: %v", err)
	}
	if children == 0 {
		t.Fatal("chunk stage wrote no child chunks")
	}

	if err := runStage(t, worker, db, StageEmbed); err != nil {
		t.Fatalf("embed stage: %v", err)
	}
	if writer.embeddingModel != "test-embed" || writer.embeddings == 0 {
		t.Fatalf("embedding writes = %q/%d", writer.embeddingModel, writer.embeddings)
	}

	if err := runStage(t, worker, db, StageIndex); err != nil {
		t.Fatalf("index stage: %v", err)
	}
	if len(writer.indexedVersions) != 1 || writer.indexedVersions[0] != "ver-1" {
		t.Fatalf("indexed versions = %v", writer.indexedVersions)
	}
	var packageCount int64
	if err := db.Model(&models.EvidencePackage{}).Where("document_version_id = ?", "ver-1").Count(&packageCount).Error; err != nil {
		t.Fatalf("count packages: %v", err)
	}
	if packageCount != 1 {
		t.Fatalf("evidence packages = %d, want 1", packageCount)
	}
	var pipelineRun models.PipelineRun
	if err := db.First(&pipelineRun, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipelineRun.Status != StatusEvidenceReady {
		t.Fatalf("pipeline status = %s, want %s", pipelineRun.Status, StatusEvidenceReady)
	}
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("reload version: %v", err)
	}
	if version.Status != StatusEvidenceReady {
		t.Fatalf("version status = %s, want %s", version.Status, StatusEvidenceReady)
	}
	if len(projection.invalidated) != 1 || len(projection.noted) != 1 {
		t.Fatalf("projection calls = %+v", projection)
	}
}

func TestChunkStageRecordsPerSheetCoverage(t *testing.T) {
	worker, db, objects, _, _ := newWorkerFixture(t)
	normalized := NormalizedDocument{
		SchemaVersion: SchemaNormalizedDocument,
		Sheets: []SheetMeta{
			{Name: "small", Header: []string{"name", "qty"}, TotalRows: 2, ParsedRows: 2, ColumnCount: 2, ParseStatus: ParseStatusParsed},
			{Name: "huge", Header: []string{"name", "qty"}, DeclaredRows: 50000, TotalRows: 50000, ParsedRows: 50, ColumnCount: 2, ParseStatus: ParseStatusSampled, Truncated: true, SampleRows: []string{"pen | 2"}},
			{Name: "catalog", Header: []string{"id", "v"}, DeclaredRows: 6000000, TotalRows: 6000000, ColumnCount: 2, ParseStatus: ParseStatusMetadata, Truncated: true},
		},
		Blocks: []DocumentBlock{
			{Kind: "table", SourcePath: "sheet:small!A2:B3", Text: "name | qty\npen | 2\ntape | 5",
				Table: &TableMeta{Sheet: "small", Header: []string{"name", "qty"}, RowStart: 2, RowEnd: 3, ColumnCount: 2}},
			{Kind: "table", SourcePath: "sheet:huge!A2:B51", Text: "name | qty\npen | 2",
				Table: &TableMeta{Sheet: "huge", Header: []string{"name", "qty"}, RowStart: 2, RowEnd: 51, ColumnCount: 2}},
			{Kind: "table", SourcePath: "sheet:huge!A52:B52", Text: "name | qty\nbox | 3",
				Table: &TableMeta{Sheet: "huge", Header: []string{"name", "qty"}, RowStart: 52, RowEnd: 52, ColumnCount: 2}},
			{Kind: "table", SourcePath: "sheet:catalog!A1:B1", Text: "id | v",
				Table: &TableMeta{Sheet: "catalog", Header: []string{"id", "v"}, RowStart: 2, RowEnd: 1, ColumnCount: 2}},
		},
		Materialize: map[string]TableMaterializeResult{
			"small": {
				Rows: 2, Bytes: 512, Status: MaterializeStatusReady, URI: "tablehouse/tenant=t/kb=kb/doc=doc/ver=ver-1/sheet=small",
				ColumnTypes: []string{"string", "int"}, ContentHash: "hash-small",
			},
			"huge": {
				Rows: 50000, Bytes: 4096, Status: MaterializeStatusPartial, URI: "tablehouse/tenant=t/kb=kb/doc=doc/ver=ver-1/sheet=huge",
				ColumnTypes: []string{"string", "int"}, ContentHash: "hash-huge",
			},
			"catalog": {Status: MaterializeStatusFailed, Error: "sheet row limit exceeded"},
		},
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal normalized: %v", err)
	}
	objects.data["normalized-key"] = data
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Updates(map[string]any{"normalized_key": "normalized-key", "status": StatusNormalized}).Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	if err := runStage(t, worker, db, StageChunk); err != nil {
		t.Fatalf("chunk stage: %v", err)
	}

	var assets []models.TableAsset
	if err := db.Where("document_version_id = ?", "ver-1").Order("sheet").Find(&assets).Error; err != nil {
		t.Fatalf("load assets: %v", err)
	}
	if len(assets) != 3 {
		t.Fatalf("assets = %d, want 3", len(assets))
	}
	bySheet := map[string]models.TableAsset{}
	for _, asset := range assets {
		bySheet[asset.Sheet] = asset
	}
	small := bySheet["small"]
	if small.StorageMode != StorageModeFull || small.RowCount != 2 || small.ParsedRows != 2 || small.IndexMode != IndexModeDeep {
		t.Fatalf("small asset = %+v", small)
	}
	huge := bySheet["huge"]
	if huge.StorageMode != StorageModeSampled || huge.RowCount != 50 || huge.ParsedRows != 50 || huge.TotalRows != 50000 || huge.IndexMode != IndexModeStandard || !huge.Truncated {
		t.Fatalf("huge asset = %+v", huge)
	}
	catalog := bySheet["catalog"]
	if catalog.StorageMode != StorageModeMetadata || catalog.ParsedRows != 0 || catalog.TotalRows != 6000000 || catalog.IndexMode != IndexModeStandard {
		t.Fatalf("catalog asset = %+v", catalog)
	}

	if small.MaterializeStatus != MaterializeStatusReady || small.MaterializedRows != 2 || small.StorageURI == "" || small.StorageFormat != "parquet" || small.MaterializedAt == nil {
		t.Fatalf("small materialize = %+v", small)
	}
	if huge.MaterializeStatus != MaterializeStatusPartial || huge.MaterializedRows != 50000 {
		t.Fatalf("huge materialize = %+v", huge)
	}
	if catalog.MaterializeStatus != MaterializeStatusFailed || catalog.MaterializeError != "sheet row limit exceeded" || catalog.StorageURI != "" {
		t.Fatalf("catalog materialize = %+v", catalog)
	}

	var tableRows int64
	if err := db.Model(&models.TableRow{}).Where("document_version_id = ?", "ver-1").Count(&tableRows).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if tableRows != 0 {
		t.Fatalf("persisted table rows = %d, want 0 after B39", tableRows)
	}

	var summaries int64
	if err := db.Model(&models.Chunk{}).
		Where("document_version_id = ? AND source_path = ?", "ver-1", "sheet:huge!summary").Count(&summaries).Error; err != nil {
		t.Fatalf("count summaries: %v", err)
	}
	if summaries != 1 {
		t.Fatalf("huge summary chunks = %d, want 1 for repeated row blocks", summaries)
	}

	var version models.DocumentVersion
	if err := db.First(&version, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load version: %v", err)
	}
	if version.StorageMode != StorageModeMetadata || version.ParseStatus != "partial" || !version.ParseTruncated || !version.CoverageKnown {
		t.Fatalf("version coverage = %+v", version)
	}
	if version.ParsedSheets != 3 || version.TotalSheets != 3 || version.ParsedRows != 52 || version.TotalRows != 6050002 {
		t.Fatalf("version rows = parsed %d/%d sheets %d/%d total %d", version.ParsedRows, version.TotalRows, version.ParsedSheets, version.TotalSheets, version.TotalRows)
	}
	if version.KeywordRows != 52 || version.VectorRows != 4 || version.VectorSheets != 3 {
		t.Fatalf("version index coverage = %+v", version)
	}

	var document models.Document
	if err := db.First(&document, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("load document: %v", err)
	}
	if document.IndexMode != IndexModeStandard {
		t.Fatalf("document index mode = %q, want the aggregate of deep+standard sheets", document.IndexMode)
	}
}

type fixedChunker struct{ parts []string }

func (c fixedChunker) Split(string) []string { return c.parts }

func TestWorkerUsesResolvers(t *testing.T) {
	t.Run("chunking resolver", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		seedNormalizedObject(t, db, objects)
		worker.SetChunkingResolver(chunkingResolverFunc(func(context.Context, string) (Chunker, error) {
			return fixedChunker{parts: []string{"alpha", "beta"}}, nil
		}))
		if err := runStage(t, worker, db, StageChunk); err != nil {
			t.Fatalf("chunk stage: %v", err)
		}
		var children int64
		if err := db.Model(&models.Chunk{}).Where("document_version_id = ? AND parent_id IS NOT NULL", "ver-1").Count(&children).Error; err != nil {
			t.Fatalf("count children: %v", err)
		}
		if children != 2 {
			t.Fatalf("chunks = %d, want 2 from the resolved policy", children)
		}
	})

	t.Run("embedding resolver", func(t *testing.T) {
		worker, db, _, writer, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		worker.SetEmbeddingResolver(staticEmbeddingResolver{
			binding:  embedding.Binding{Model: "resolved", Dimension: 8},
			embedder: rebuildEmbedder{dimension: 8, model: "resolved"},
		})
		if err := runStage(t, worker, db, StageEmbed); err != nil {
			t.Fatalf("embed stage: %v", err)
		}
		if writer.embeddingModel != "resolved" {
			t.Fatalf("embedding model = %q, want resolved", writer.embeddingModel)
		}
	})
}

type chunkingResolverFunc func(context.Context, string) (Chunker, error)

func (f chunkingResolverFunc) ChunkerFor(ctx context.Context, tenantID, knowledgeBaseID string) (Chunker, error) {
	return f(ctx, tenantID)
}

func TestWorkerProjectionFailuresDoNotFailIndexing(t *testing.T) {
	worker, db, _, _, _ := newWorkerFixture(t)
	worker.SetProjectionTrigger(&recordingProjection{err: errors.New("projection down")})
	if err := runStage(t, worker, db, StageParse); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := runStage(t, worker, db, StageNormalize); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := runStage(t, worker, db, StageChunk); err != nil {
		t.Fatalf("chunk: %v", err)
	}
	if err := runStage(t, worker, db, StageEmbed); err != nil {
		t.Fatalf("embed: %v", err)
	}
	if err := runStage(t, worker, db, StageIndex); err != nil {
		t.Fatalf("index must ignore projection failures: %v", err)
	}
}

func TestWorkerRejectsInvalidEnvelope(t *testing.T) {
	worker := &PipelineWorker{}
	err := worker.Process(context.Background(), Task{})
	if err == nil || !strings.Contains(err.Error(), "invalid ingestion task envelope") {
		t.Fatalf("Process = %v", err)
	}
}

func TestWorkerParseFailurePaths(t *testing.T) {
	t.Run("parser error is retryable", func(t *testing.T) {
		worker, db, _, _, reader := newWorkerFixture(t)
		reader.err = errors.New("bad bytes")
		err := worker.Process(context.Background(), workerTaskForStage(t, db, StageParse))
		if err == nil || !strings.Contains(err.Error(), "parser_error") {
			t.Fatalf("Process = %v", err)
		}
		var stage models.StageRun
		if err := db.First(&stage, "idempotency_key = ?", "run-1:parse").Error; err != nil {
			t.Fatalf("load stage: %v", err)
		}
		if stage.Status != StageFailed || stage.ErrorCode != "parser_error" {
			t.Fatalf("stage = %+v", stage)
		}
	})

	t.Run("parser reads a missing object", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		delete(objects.data, "source-key")
		err := worker.Process(context.Background(), workerTaskForStage(t, db, StageParse))
		if err == nil || !strings.Contains(err.Error(), "load source object") {
			t.Fatalf("parse = %v", err)
		}
	})

	t.Run("terminal parser code", func(t *testing.T) {
		worker, db, _, _, reader := newWorkerFixture(t)
		reader.result = ParseResult{ErrorCode: "document_too_complex", ErrorMessage: "too complex"}
		expectTerminalStageFailure(t, worker, db, StageParse, "document_too_complex")
	})

	t.Run("scanned pdf without a vision model", func(t *testing.T) {
		worker, db, _, _, reader := newWorkerFixture(t)
		reader.result = ParseResult{ErrorCode: "unsupported_scanned_pdf", ErrorMessage: "scanned"}
		expectTerminalStageFailure(t, worker, db, StageParse, "ocr_unavailable")
	})

	t.Run("empty document", func(t *testing.T) {
		worker, db, _, _, reader := newWorkerFixture(t)
		reader.result = ParseResult{Blocks: nil}
		expectTerminalStageFailure(t, worker, db, StageParse, "empty_document")
	})
}

func TestWorkerNormalizeEmptyDocumentIsTerminal(t *testing.T) {
	worker, db, objects, _, _ := newWorkerFixture(t)
	normalized := NormalizedDocument{SchemaVersion: SchemaNormalizedDocument, Blocks: []DocumentBlock{{Text: "   ", HeadingPath: " "}}}
	data, _ := json.Marshal(normalized)
	objects.data["normalized-key"] = data
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("normalized_key", "normalized-key").Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	expectTerminalStageFailure(t, worker, db, StageNormalize, "empty_document")
}

func TestWorkerNormalizeMissingObject(t *testing.T) {
	worker, db, _, _, _ := newWorkerFixture(t)
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("normalized_key", "missing-key").Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	err := runStage(t, worker, db, StageNormalize)
	if err == nil || !strings.Contains(err.Error(), "load normalized document") {
		t.Fatalf("normalize = %v", err)
	}
}

func TestWorkerChunkMissingNormalizedObject(t *testing.T) {
	worker, db, _, _, _ := newWorkerFixture(t)
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("normalized_key", "missing-key").Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	err := runStage(t, worker, db, StageChunk)
	if err == nil || !strings.Contains(err.Error(), "load normalized document") {
		t.Fatalf("chunk = %v", err)
	}
}

func TestWorkerEmbedMissingWriter(t *testing.T) {
	worker, db, _, _, _ := newWorkerFixture(t)
	seedEmbeddableChunks(t, db, StatusChunked)
	worker.indexWriter = nil
	err := runStage(t, worker, db, StageEmbed)
	if err == nil || !strings.Contains(err.Error(), "evidence index writer is not configured") {
		t.Fatalf("embed = %v", err)
	}
}

func TestWorkerChunkFailurePaths(t *testing.T) {
	t.Run("chunking resolver error", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		seedNormalizedObject(t, db, objects)
		worker.SetChunkingResolver(failingChunkingResolver{err: errors.New("policy down")})
		err := runStage(t, worker, db, StageChunk)
		if err == nil || !strings.Contains(err.Error(), "resolve chunking policy") {
			t.Fatalf("chunk = %v", err)
		}
	})

	t.Run("missing index writer", func(t *testing.T) {
		worker, db, objects, _, _ := newWorkerFixture(t)
		seedNormalizedObject(t, db, objects)
		worker.indexWriter = nil
		err := runStage(t, worker, db, StageChunk)
		if err == nil || !strings.Contains(err.Error(), "keyword_index_error") {
			t.Fatalf("chunk = %v", err)
		}
	})

	t.Run("index chunks failure", func(t *testing.T) {
		worker, db, objects, writer, _ := newWorkerFixture(t)
		seedNormalizedObject(t, db, objects)
		writer.indexChunksErr = errors.New("keyword down")
		err := runStage(t, worker, db, StageChunk)
		if err == nil || !strings.Contains(err.Error(), "keyword_index_error") {
			t.Fatalf("chunk = %v", err)
		}
	})

	t.Run("delete version failure", func(t *testing.T) {
		worker, db, objects, writer, _ := newWorkerFixture(t)
		seedNormalizedObject(t, db, objects)
		writer.deleteErr = errors.New("delete down")
		err := runStage(t, worker, db, StageChunk)
		if err == nil || !strings.Contains(err.Error(), "delete previous index") {
			t.Fatalf("chunk = %v", err)
		}
	})
}

func seedNormalizedObject(t *testing.T, db *gorm.DB, objects *memoryObjects) {
	t.Helper()
	normalized := NormalizedDocument{
		SchemaVersion: SchemaNormalizedDocument,
		Blocks:        []DocumentBlock{{Text: "Hello world.", HeadingPath: "H1", PageNumber: 1}},
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal normalized document: %v", err)
	}
	objects.data["normalized-key"] = data
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Updates(map[string]any{"normalized_key": "normalized-key", "status": StatusNormalized}).Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
}

func seedEmbeddableChunks(t *testing.T, db *gorm.DB, statuses ...string) {
	t.Helper()
	now := time.Now()
	for index, chunkStatus := range statuses {
		chunk := models.Chunk{
			ID: fmt.Sprintf("chunk-%d", index), TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentVersionID: "ver-1", ParentID: "parent-1", Ordinal: index, Content: "text",
			ContentHash: "hash", Status: chunkStatus, CreatedAt: now, UpdatedAt: now,
		}
		if err := db.Create(&chunk).Error; err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}
}

func TestWorkerEmbedFailurePaths(t *testing.T) {
	t.Run("active migration returns retryable error instead of permanent failure", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		if err := db.Create(&models.EmbeddingMigration{
			ID: "emig-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Status: "reembedding",
			SourceModel: "old", SourceDimension: 4, TargetModel: "new", TargetDimension: 8,
		}).Error; err != nil {
			t.Fatalf("seed migration: %v", err)
		}
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "embedding_migration_in_progress") {
			t.Fatalf("embed during migration = %v, want embedding_migration_in_progress error", err)
		}
		if apperror.IsTerminal(err) {
			t.Fatalf("embedding_migration_in_progress must be retryable, not terminal: %v", err)
		}
		var stage models.StageRun
		if err := db.First(&stage, "idempotency_key = ?", "run-1:"+StageEmbed).Error; err != nil {
			t.Fatalf("load stage: %v", err)
		}
		if stage.ErrorCode != "embedding_migration_in_progress" {
			t.Fatalf("stage error_code = %q, want embedding_migration_in_progress", stage.ErrorCode)
		}
		var inbox models.TaskInbox
		if err := db.First(&inbox, "idempotency_key = ?", "run-1:"+StageEmbed).Error; err != nil {
			t.Fatalf("load inbox: %v", err)
		}
		if inbox.ProcessedAt != nil {
			t.Fatalf("retryable migration block must not permanently finish inbox: processed_at=%v", inbox.ProcessedAt)
		}
	})

	t.Run("cutover window pauses embedding as retryable", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		if err := db.Create(&models.EmbeddingMigration{
			ID: "emig-cutover", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Status: "cutover",
			SourceModel: "old", SourceDimension: 4, TargetModel: "new", TargetDimension: 8,
		}).Error; err != nil {
			t.Fatalf("seed cutover migration: %v", err)
		}
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "embedding_migration_in_progress") {
			t.Fatalf("embed during cutover = %v, want embedding_migration_in_progress", err)
		}
		if apperror.IsTerminal(err) {
			t.Fatalf("cutover pause must be retryable, got %v", err)
		}
	})

	t.Run("transient embedding resolver DB error stays retryable while invalid binding is terminal", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		worker.SetEmbeddingResolver(staticEmbeddingResolver{
			err: errors.New("load embedding binding: dial tcp 10.0.0.2:5432: connection refused"),
		})
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("transient resolver error = %v", err)
		}
		if apperror.IsTerminal(err) {
			t.Fatalf("transient DB error must NOT be marked terminal: %v", err)
		}

		worker2, db2, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db2, StatusChunked)
		worker2.SetEmbeddingResolver(staticEmbeddingResolver{
			err: apperror.Invalidf("embedding model %q is disabled", "text-embed-3"),
		})
		expectTerminalStageFailure(t, worker2, db2, StageEmbed, "embedding_binding_unavailable")
	})

	t.Run("missing adapter", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		worker.embedder = nil
		expectTerminalStageFailure(t, worker, db, StageEmbed, "embedding_binding_unavailable")
	})

	t.Run("no child chunks", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		expectTerminalStageFailure(t, worker, db, StageEmbed, "empty_document")
	})

	t.Run("vector count mismatch", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked, StatusChunked)
		worker.embedder = shortEmbedder{dimension: 8}
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "vector count mismatch") {
			t.Fatalf("embed = %v", err)
		}
	})

	t.Run("vector dimension mismatch", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		worker.SetEmbeddingResolver(staticEmbeddingResolver{
			binding:  embedding.Binding{Model: "resolved", Dimension: 8},
			embedder: shortEmbedder{dimension: 4},
		})
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "vector dimension mismatch") {
			t.Fatalf("embed = %v", err)
		}
	})

	t.Run("writer failure", func(t *testing.T) {
		worker, db, _, writer, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusChunked)
		writer.writeErr = errors.New("write down")
		err := runStage(t, worker, db, StageEmbed)
		if err == nil || !strings.Contains(err.Error(), "embedding_error") {
			t.Fatalf("embed = %v", err)
		}
	})
}

func TestWorkerIndexFailurePaths(t *testing.T) {
	t.Run("no embedded chunks", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		expectTerminalStageFailure(t, worker, db, StageIndex, "empty_document")
	})

	t.Run("missing writer", func(t *testing.T) {
		worker, db, _, _, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusEmbedded)
		worker.indexWriter = nil
		err := runStage(t, worker, db, StageIndex)
		if err == nil || !strings.Contains(err.Error(), "evidence index writer is not configured") {
			t.Fatalf("index = %v", err)
		}
	})

	t.Run("index version failure", func(t *testing.T) {
		worker, db, _, writer, _ := newWorkerFixture(t)
		seedEmbeddableChunks(t, db, StatusEmbedded)
		writer.indexVersionErr = errors.New("index down")
		err := runStage(t, worker, db, StageIndex)
		if err == nil || !strings.Contains(err.Error(), "keyword_index_error") {
			t.Fatalf("index = %v", err)
		}
	})
}

// Regression test: StageIndex must promote embedded child chunks to
// StatusEvidenceReady in a single bulk UPDATE (no N+1 loop) while preserving
// StatusParent on parent chunks.
func TestWorkerIndexBulkUpdatesChildChunksWithoutNPlusOne(t *testing.T) {
	worker, db, _, _, _ := newWorkerFixture(t)
	now := time.Now()
	if err := db.Create(&models.Chunk{
		ID: "parent-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", Ordinal: 0, Content: "parent",
		ContentHash: "ph", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed parent chunk: %v", err)
	}
	seedEmbeddableChunks(t, db, StatusEmbedded, StatusEmbedded, StatusEmbedded, StatusEmbedded, StatusEmbedded)

	chunkUpdates := 0
	const cbName = "test:count_chunk_updates"
	if err := db.Callback().Update().After("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "chunks" {
			chunkUpdates++
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() {
		_ = db.Callback().Update().Remove(cbName)
	}()

	if err := runStage(t, worker, db, StageIndex); err != nil {
		t.Fatalf("StageIndex: %v", err)
	}
	if chunkUpdates != 1 {
		t.Fatalf("StageIndex executed %d UPDATE statements on chunks, want 1 bulk update", chunkUpdates)
	}
	var parent models.Chunk
	if err := db.First(&parent, "id = ?", "parent-1").Error; err != nil {
		t.Fatalf("reload parent: %v", err)
	}
	if parent.Status != StatusParent {
		t.Fatalf("parent chunk status changed to %s, want %s", parent.Status, StatusParent)
	}
	var readyChildren int64
	if err := db.Model(&models.Chunk{}).
		Where("document_version_id = ? AND parent_id IS NOT NULL AND status = ?", "ver-1", StatusEvidenceReady).
		Count(&readyChildren).Error; err != nil {
		t.Fatalf("count ready children: %v", err)
	}
	if readyChildren != 5 {
		t.Fatalf("ready child chunks = %d, want 5", readyChildren)
	}
}

type hookIndexWriter struct {
	*recordingIndexWriter
	onIndexVersion func(ctx context.Context, versionID string) error
}

func (w *hookIndexWriter) IndexVersion(ctx context.Context, versionID string) error {
	w.indexedVersions = append(w.indexedVersions, versionID)
	if w.onIndexVersion != nil {
		return w.onIndexVersion(ctx, versionID)
	}
	return w.indexVersionErr
}

// Regression test for Task 2: StageIndex must run IndexVersion OUTSIDE the DB
// transaction (after EVIDENCE_READY is committed), failStageRecords must never
// clobber an already-EVIDENCE_READY DocumentVersion back to FAILED, and a
// subsequent retry must succeed idempotently.
func TestWorkerIndexRetryPreservesEvidenceReadyAndRunsOutsideDBTx(t *testing.T) {
	worker, db, _, baseWriter, _ := newWorkerFixture(t)
	seedEmbeddableChunks(t, db, StatusEmbedded, StatusEmbedded)

	attempt := 0
	var versionStatusDuringIndex string
	writer := &hookIndexWriter{
		recordingIndexWriter: baseWriter,
		onIndexVersion: func(ctx context.Context, versionID string) error {
			attempt++
			// Because IndexVersion runs OUTSIDE the Postgres transaction, a
			// fresh read sees the already-committed EVIDENCE_READY version.
			var ver models.DocumentVersion
			if err := db.First(&ver, "id = ?", versionID).Error; err != nil {
				return err
			}
			versionStatusDuringIndex = ver.Status
			if attempt == 1 {
				return errors.New("opensearch transient timeout")
			}
			return nil
		},
	}
	worker.indexWriter = writer

	// First attempt: Postgres commits EVIDENCE_READY, then external IndexVersion fails.
	if err := runStage(t, worker, db, StageIndex); err == nil || !strings.Contains(err.Error(), "keyword_index_error") {
		t.Fatalf("first StageIndex attempt = %v, want keyword_index_error", err)
	}
	if versionStatusDuringIndex != StatusEvidenceReady {
		t.Fatalf("DocumentVersion status during IndexVersion = %q, want %q (must commit before external I/O)", versionStatusDuringIndex, StatusEvidenceReady)
	}
	// failStageRecords MUST NOT clobber DocumentVersion back to FAILED!
	var ver models.DocumentVersion
	if err := db.First(&ver, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load version after index failure: %v", err)
	}
	if ver.Status != StatusEvidenceReady {
		t.Fatalf("DocumentVersion clobbered to %q after transient external index failure, want %q", ver.Status, StatusEvidenceReady)
	}

	// Expire retained failed inbox lease so retry can claim and replay StageIndex.
	if err := db.Model(&models.TaskInbox{}).Where("idempotency_key = ?", "run-1:"+StageIndex).
		Updates(map[string]any{"lease_owner": "", "lease_until": nil}).Error; err != nil {
		t.Fatalf("clear lease for retry: %v", err)
	}
	if err := runStage(t, worker, db, StageIndex); err != nil {
		t.Fatalf("retry StageIndex after crash/transient failure: %v", err)
	}
	var pipe models.PipelineRun
	if err := db.First(&pipe, "id = ?", "run-1").Error; err != nil {
		t.Fatalf("load pipeline: %v", err)
	}
	if pipe.Status != StatusEvidenceReady {
		t.Fatalf("pipeline status after retry = %q, want %q", pipe.Status, StatusEvidenceReady)
	}
}

func TestStageChunkCoalescesShortSiblingParagraphBlocks(t *testing.T) {
	worker, db, objects, _, _ := newWorkerFixture(t)
	worker.chunker = NewRuneChunker(RuneChunkerOptions{Size: 200, Overlap: 0})
	normalized := NormalizedDocument{
		SchemaVersion: SchemaNormalizedDocument,
		Blocks: []DocumentBlock{
			{BlockID: "b1", Kind: "paragraph", Text: "Line one.", HeadingPath: "Guide / Setup", PageNumber: 1, StartOffset: 0, EndOffset: 9},
			{BlockID: "b2", Kind: "paragraph", Text: "Line two.", HeadingPath: "Guide / Setup", PageNumber: 1, StartOffset: 10, EndOffset: 19},
			{BlockID: "b3", Kind: "paragraph", Text: "Line three.", HeadingPath: "Guide / Setup", PageNumber: 1, StartOffset: 20, EndOffset: 31},
			{BlockID: "b4", Kind: "paragraph", Text: "Line four.", HeadingPath: "Guide / Setup", PageNumber: 1, StartOffset: 32, EndOffset: 42},
			{BlockID: "b5", Kind: "paragraph", Text: "Line five.", HeadingPath: "Guide / Setup", PageNumber: 1, StartOffset: 43, EndOffset: 53},
		},
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal normalized: %v", err)
	}
	objects.data["normalized-key"] = data
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").
		Updates(map[string]any{"normalized_key": "normalized-key", "status": StatusNormalized}).Error; err != nil {
		t.Fatalf("set normalized key: %v", err)
	}
	if err := runStage(t, worker, db, StageChunk); err != nil {
		t.Fatalf("StageChunk: %v", err)
	}
	var children []models.Chunk
	if err := db.Where("document_version_id = ? AND parent_id IS NOT NULL", "ver-1").Find(&children).Error; err != nil {
		t.Fatalf("load child chunks: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("expected 5 short sibling paragraphs to coalesce into 1 child chunk, got %d", len(children))
	}
	if !strings.Contains(children[0].Content, "Line one.") || !strings.Contains(children[0].Content, "Line five.") {
		t.Fatalf("coalesced chunk missing content: %q", children[0].Content)
	}
}
