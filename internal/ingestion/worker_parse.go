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
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

func (w *PipelineWorker) parse(ctx context.Context, task Task) error {
	var version models.DocumentVersion
	if err := w.db.WithContext(ctx).First(&version, "id = ?", task.DocumentVersionID).Error; err != nil {
		return fmt.Errorf("load version: %w", err)
	}
	if version.Status == StatusCancelled {
		return apperror.ErrVersionSuperseded
	}
	streaming, streamingOK := w.reader.(StreamingDocumentReader)
	blockStreaming, blockStreamOK := w.reader.(BlockStreamingDocumentReader)
	rowStreaming, rowStreamOK := w.reader.(RowStreamingDocumentReader)
	ocrStreaming, ocrStreamOK := w.reader.(OCRStreamingDocumentReader)
	ocrEnabled := w.ocr != nil && ocrStreamOK && w.streamChunkBytes > 0
	if checkerKB, ok := w.ocr.(interface {
		EnabledForKB(context.Context, string, string) bool
	}); ok {
		ocrEnabled = ocrEnabled && checkerKB.EnabledForKB(ctx, version.TenantID, version.KnowledgeBaseID)
	} else if checker, ok := w.ocr.(interface {
		EnabledFor(context.Context, string) bool
	}); ok {
		ocrEnabled = ocrEnabled && checker.EnabledFor(ctx, version.TenantID)
	}
	parseBudget := w.parseTimeout
	if parseBudget <= 0 {
		parseBudget = w.timeout
	}
	if ocrEnabled && w.ocrBudget > 0 {
		if parseBudget > 0 {
			// Give the streaming parse RPC its own base parse window plus the
			// full OCR budget so ocrBudget > parseTimeout is honored and
			// graceful OCRSkipBudgetExhausted completion never races with
			// parseCtx cancellation.
			parseBudget += w.ocrBudget
		}
	}
	parseCtx := ctx
	if parseBudget > 0 {
		var cancel context.CancelFunc
		parseCtx, cancel = context.WithTimeout(ctx, parseBudget)
		defer cancel()
	}
	var err error
	var content []byte
	if !streamingOK || w.streamChunkBytes <= 0 {
		content, err = w.objects.Get(parseCtx, version.SourceObjectKey)
		if err != nil {
			return fmt.Errorf("load source object: %w", err)
		}
	}
	sourceFilename := strings.TrimSpace(version.Filename)
	if sourceFilename == "" {
		sourceFilename = filenameFromKey(version.SourceObjectKey)
	}
	sourceMime := strings.TrimSpace(version.MimeType)
	if sourceMime == "" {
		sourceMime = w.mimeForFilename(sourceFilename)
	}
	source := SourceObject{SchemaVersion: SchemaSourceObject, Envelope: Envelope{SchemaVersion: SchemaSourceObject, TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentID: version.DocumentID, DocumentVersionID: version.ID, ContentHash: version.ContentHash}, ObjectKey: version.SourceObjectKey, Filename: sourceFilename, MimeType: sourceMime, SizeBytes: version.SizeBytes}
	parseStarted := time.Now()
	var result ParseResult
	materialized := map[string]TableMaterializeResult{}
	target := TableMaterializeTarget{
		TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID,
		DocumentID: version.DocumentID, VersionID: version.ID,
	}
	ocrEntries := make([]OCROutcome, 0, 8)
	if ocrEnabled {
		if w.materializer != nil && rowStreamOK {
			if err := w.materializer.ClearVersion(parseCtx, target); err != nil {
				return fmt.Errorf("tablehouse clear: %w", err)
			}
		}
		body, openErr := w.objects.Open(parseCtx, version.SourceObjectKey)
		if openErr != nil {
			return openErr
		}
		defer body.Close()
		ocrCtx := parseCtx
		if w.ocrBudget > 0 {
			var cancel context.CancelFunc
			ocrCtx, cancel = context.WithTimeout(ctx, w.ocrBudget)
			defer cancel()
		}
		onRows := func(TableRowBatch) error { return nil }
		if w.materializer != nil && rowStreamOK {
			onRows = w.rowForwarder(parseCtx, target, materialized)
		}
		ocrBlocks := make([]DocumentBlock, 0, 8)
		replacedLayoutPages := map[int]bool{}
		onOCR := func(page OCRPage) error {
			if page.KnowledgeBaseID == "" {
				page.KnowledgeBaseID = version.KnowledgeBaseID
			}
			entry := w.ocr.Transcribe(ocrCtx, version.TenantID, version.ContentHash, page)
			if entry.SkipReason == OCRSkipTimeout && ocrCtx.Err() != nil {
				entry.SkipReason = OCRSkipBudgetExhausted
			}
			sourcePath := fmt.Sprintf("ocr:page:%d", page.PageNumber)
			if page.SourcePath != "" {
				sourcePath = "ocr:" + page.SourcePath
			}
			ocrEntries = append(ocrEntries, OCROutcome{
				PageNumber: page.PageNumber,
				Reason:     page.Reason,
				SourcePath: sourcePath,
				Transcript: entry,
			})
			text := strings.TrimSpace(entry.Text)
			if entry.SkipReason != "" || text == "" {
				return nil
			}
			if page.Reason == "mixed_pdf_layout" && page.PageNumber > 0 {
				replacedLayoutPages[page.PageNumber] = true
			}
			blockID := fmt.Sprintf("ocr-page-%d-%d", page.PageNumber, len(ocrBlocks)+1)
			if page.SourcePath == "" && page.PageNumber > 0 {
				blockID = fmt.Sprintf("ocr-page-%d", page.PageNumber)
			}
			ocrBlocks = append(ocrBlocks, DocumentBlock{
				BlockID: blockID, Kind: "paragraph", Text: text,
				HeadingPath: page.HeadingPath, PageNumber: page.PageNumber, SourcePath: sourcePath,
			})
			return nil
		}
		result, err = ocrStreaming.ParseBlocksStreamOCR(parseCtx, source, body, version.SizeBytes, w.streamChunkBytes, onRows, onOCR)
		if err == nil {
			for _, outcome := range ocrEntries {
				if outcome.PageNumber <= 0 && outcome.Transcript.SkipReason != "" {
					result.SkippedImages++
				}
			}
			result.Blocks = mergeOCRBlocks(result.Blocks, ocrBlocks, replacedLayoutPages)
		}
	} else if w.materializer != nil && rowStreamOK && w.streamChunkBytes > 0 {
		if err := w.materializer.ClearVersion(parseCtx, target); err != nil {
			return fmt.Errorf("tablehouse clear: %w", err)
		}
		body, openErr := w.objects.Open(parseCtx, version.SourceObjectKey)
		if openErr != nil {
			return openErr
		}
		defer body.Close()
		result, err = rowStreaming.ParseBlocksStreamRows(parseCtx, source, body, version.SizeBytes, w.streamChunkBytes,
			w.rowForwarder(parseCtx, target, materialized))
	} else if blockStreamOK && w.streamChunkBytes > 0 {
		body, openErr := w.objects.Open(parseCtx, version.SourceObjectKey)
		if openErr != nil {
			return openErr
		}
		defer body.Close()
		result, err = blockStreaming.ParseBlocksStream(parseCtx, source, body, version.SizeBytes, w.streamChunkBytes)
	} else if streamingOK && w.streamChunkBytes > 0 {
		body, openErr := w.objects.Open(parseCtx, version.SourceObjectKey)
		if openErr != nil {
			return openErr
		}
		defer body.Close()
		result, err = streaming.ParseStream(parseCtx, source, body, version.SizeBytes, w.streamChunkBytes)
	} else {
		result, err = w.reader.Parse(parseCtx, source, content)
	}
	w.recordParseMetrics(source, result, err, time.Since(parseStarted))
	if err != nil {
		if apperror.IsTerminal(err) {
			return err
		}
		return fmt.Errorf("parser_error: %w", err)
	}
	slog.Info("document_parsed", "document_version_id", version.ID, "parser_version", result.ParserVersion,
		"blocks", len(result.Blocks), "truncated", result.Truncated, "total_rows", result.TotalRows,
		"indexed_rows", result.IndexedRows, "total_sheets", result.TotalSheets, "indexed_sheets", result.IndexedSheets,
		"skipped_images", result.SkippedImages, "skipped_charts", result.SkippedCharts, "skipped_notes", result.SkippedNotes)
	if result.ErrorCode != "" {
		if result.ErrorCode == "unsupported_scanned_pdf" && !ocrEnabled {
			return apperror.Terminalf("ocr_unavailable", "document has no text layer and no vision model is configured")
		}
		if terminalParserCode(result.ErrorCode) {
			return apperror.Terminalf(result.ErrorCode, "%s", result.ErrorMessage)
		}
		return fmt.Errorf("%s: %s", result.ErrorCode, result.ErrorMessage)
	}
	if len(result.Blocks) == 0 {
		if !ocrEnabled && len(result.SkippedOCRPages) > 0 {
			return apperror.Terminalf("ocr_unavailable", "scanned pages need a vision model; no page was transcribed")
		}
		return apperror.Terminalf("empty_document", "parser returned no text blocks")
	}
	normalized := NormalizedDocument{SchemaVersion: SchemaNormalizedDocument, Envelope: Envelope{SchemaVersion: SchemaNormalizedDocument, TenantID: version.TenantID, KnowledgeBaseID: version.KnowledgeBaseID, DocumentID: version.DocumentID, DocumentVersionID: version.ID, PipelineRunID: task.PipelineRunID, StageRunID: task.StageRunID, TraceID: task.TraceID, RequestID: task.RequestID, ActorID: task.ActorID, IdempotencyKey: task.IdempotencyKey, ContentHash: version.ContentHash, CreatedAt: time.Now().UTC()}, Title: result.Title, Language: result.Language, ParserVersion: result.ParserVersion, Blocks: result.Blocks, Truncated: result.Truncated, TotalRows: result.TotalRows, IndexedRows: result.IndexedRows, TotalSheets: result.TotalSheets, IndexedSheets: result.IndexedSheets, Sheets: result.Sheets, StorageMode: result.StorageMode, SkippedImages: result.SkippedImages, SkippedCharts: result.SkippedCharts, SkippedNotes: result.SkippedNotes}
	if len(materialized) > 0 {
		normalized.Materialize = materialized
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("marshal normalized document: %w", err)
	}
	key := normalizedKeyFor(version)
	if err := w.runtime().CheckLease(ctx, task.IdempotencyKey); err != nil {
		return err
	}
	if err := w.objects.Put(ctx, key, data, "application/json"); err != nil {
		return fmt.Errorf("store normalized document: %w", err)
	}
	coverageJSON := "[]"
	if coverage := buildPageCoverage(result, ocrEntries, !ocrEnabled); len(coverage) > 0 {
		encoded, marshalErr := json.Marshal(coverage)
		if marshalErr != nil {
			return fmt.Errorf("marshal page coverage: %w", marshalErr)
		}
		coverageJSON = string(encoded)
	}
	return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
			return err
		}
		updated := tx.Model(&models.DocumentVersion{}).
			Where("id = ? AND status <> ?", version.ID, StatusCancelled).
			Updates(statusFields(StatusParsed, map[string]any{"normalized_key": key, "page_coverage": coverageJSON, "updated_at": time.Now()}))
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 0 {
			return apperror.ErrVersionSuperseded
		}
		return nil
	})
}

// rowForwarder sends parser row batches to the columnar store. When ingest DLP
// is active, non-empty header and row cells are screened/masked before
// persistence and any DLP block clears already-written batches for the version
// before failing terminally (returning a retryable error if cleanup fails so
// blocked Parquet data is never stranded). A rejected sheet is recorded and
// skipped without failing the document; a transport failure returns an error
// so the parse stage retries and clears the copy.
func (w *PipelineWorker) rowForwarder(ctx context.Context, target TableMaterializeTarget, results map[string]TableMaterializeResult) func(TableRowBatch) error {
	failed := map[string]bool{}
	wroteAny := false
	return func(batch TableRowBatch) error {
		sheet := batch.Sheet
		if sheet == "" {
			sheet = "default"
		}
		if failed[sheet] {
			return nil
		}
		if w.dlp != nil && (len(batch.Rows) > 0 || len(batch.Header) > 0) {
			type cellPos struct {
				isHeader bool
				row      int
				col      int
			}
			var (
				positions []cellPos
				rawCells  []string
			)
			for cIdx, col := range batch.Header {
				if strings.TrimSpace(col) == "" {
					continue
				}
				positions = append(positions, cellPos{isHeader: true, col: cIdx})
				rawCells = append(rawCells, col)
			}
			for rIdx, row := range batch.Rows {
				for cIdx, cell := range row {
					if strings.TrimSpace(cell) == "" {
						continue
					}
					positions = append(positions, cellPos{row: rIdx, col: cIdx})
					rawCells = append(rawCells, cell)
				}
			}
			if len(rawCells) > 0 {
				cleanedCells, _, dlpErr := w.dlp.ProcessIngestBlocks(ctx, target.TenantID, target.KnowledgeBaseID, "system", target.DocumentID, rawCells)
				if dlpErr != nil {
					if errors.Is(dlpErr, apperror.ErrDLPBlocked) {
						if wroteAny && w.materializer != nil {
							clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
							defer cancel()
							if clearErr := w.materializer.ClearVersion(clearCtx, target); clearErr != nil {
								slog.Warn("table_materialize_dlp_clear_failed",
									"tenant_id", target.TenantID,
									"document_id", target.DocumentID,
									"document_version_id", target.VersionID,
									"error", clearErr,
								)
								return fmt.Errorf("clear tablehouse after dlp block: %w", clearErr)
							}
						}
						return apperror.Terminalf(apperror.CodeDLPBlocked, "%s", dlpErr.Error())
					}
					return fmt.Errorf("apply dlp on table rows: %w", dlpErr)
				}
				var (
					maskedHeader []string
					maskedRows   [][]string
				)
				for i, pos := range positions {
					if i >= len(cleanedCells) {
						break
					}
					if pos.isHeader {
						if maskedHeader == nil {
							maskedHeader = append([]string(nil), batch.Header...)
						}
						maskedHeader[pos.col] = cleanedCells[i]
					} else {
						if maskedRows == nil {
							maskedRows = make([][]string, len(batch.Rows))
							for rIdx, row := range batch.Rows {
								maskedRows[rIdx] = append([]string(nil), row...)
							}
						}
						maskedRows[pos.row][pos.col] = cleanedCells[i]
					}
				}
				if maskedHeader != nil {
					batch.Header = maskedHeader
				}
				if maskedRows != nil {
					batch.Rows = maskedRows
				}
			}
		}
		wroteAny = true
		started := time.Now()
		result, err := w.materializer.WriteBatch(ctx, target, batch)
		status := "ok"
		if err != nil {
			status = "error"
		}
		if w.metrics != nil {
			w.metrics.Inc("ingestion_table_materialize_total", metrics.Labels("status", status))
			w.metrics.Observe("ingestion_table_materialize_duration", time.Since(started), nil)
		}
		if err != nil {
			var sheetErr *TableSheetError
			if errors.As(err, &sheetErr) {
				failed[sheet] = true
				results[sheet] = TableMaterializeResult{Status: MaterializeStatusFailed, Error: sheetErr.Message}
				slog.Warn("table_materialize_sheet_failed", "document_version_id", target.VersionID, "sheet", sheet, "error", sheetErr.Message)
				return nil
			}
			return err
		}
		if result.Status != "" {
			results[sheet] = result
		} else if previous, ok := results[sheet]; !ok {
			results[sheet] = result
		} else {
			previous.Rows = result.Rows
			previous.URI = result.URI
			results[sheet] = previous
		}
		return nil
	}
}

func (w *PipelineWorker) normalize(ctx context.Context, task Task) error {
	var version models.DocumentVersion
	if err := w.db.WithContext(ctx).First(&version, "id = ?", task.DocumentVersionID).Error; err != nil {
		return fmt.Errorf("load version: %w", err)
	}
	if version.Status == StatusCancelled {
		return apperror.ErrVersionSuperseded
	}
	normalized, err := readNormalizedDocument(ctx, w.objects, version.NormalizedKey)
	if err != nil {
		return err
	}
	blocks := normalized.Blocks[:0]
	for _, block := range normalized.Blocks {
		block.Text = cleanNormalizedBlockText(block, block.Text)
		block.HeadingPath = cleanText(block.HeadingPath)
		if block.Text != "" {
			blocks = append(blocks, block)
		}
	}
	if w.dlp != nil && (len(blocks) > 0 || len(normalized.Sheets) > 0) {
		type dlpFieldKind uint8
		const (
			dlpBlockText dlpFieldKind = iota
			dlpBlockTableHeader
			dlpSheetHeader
			dlpSheetSampleRow
		)
		type dlpFieldPos struct {
			kind      dlpFieldKind
			parentIdx int
			itemIdx   int
		}
		var (
			positions []dlpFieldPos
			rawTexts  []string
		)
		for i := range blocks {
			positions = append(positions, dlpFieldPos{kind: dlpBlockText, parentIdx: i})
			rawTexts = append(rawTexts, blocks[i].Text)
			if blocks[i].Table != nil {
				for cIdx, col := range blocks[i].Table.Header {
					if strings.TrimSpace(col) == "" {
						continue
					}
					positions = append(positions, dlpFieldPos{kind: dlpBlockTableHeader, parentIdx: i, itemIdx: cIdx})
					rawTexts = append(rawTexts, col)
				}
			}
		}
		for j := range normalized.Sheets {
			for cIdx, col := range normalized.Sheets[j].Header {
				if strings.TrimSpace(col) == "" {
					continue
				}
				positions = append(positions, dlpFieldPos{kind: dlpSheetHeader, parentIdx: j, itemIdx: cIdx})
				rawTexts = append(rawTexts, col)
			}
			for rIdx, sample := range normalized.Sheets[j].SampleRows {
				if strings.TrimSpace(sample) == "" {
					continue
				}
				positions = append(positions, dlpFieldPos{kind: dlpSheetSampleRow, parentIdx: j, itemIdx: rIdx})
				rawTexts = append(rawTexts, sample)
			}
		}
		if len(rawTexts) > 0 {
			cleanedTexts, _, dlpErr := w.dlp.ProcessIngestBlocks(ctx, version.TenantID, version.KnowledgeBaseID, "system", version.DocumentID, rawTexts)
			if dlpErr != nil {
				if errors.Is(dlpErr, apperror.ErrDLPBlocked) {
					if w.materializer != nil && len(normalized.Materialize) > 0 {
						clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
						defer cancel()
						target := TableMaterializeTarget{
							TenantID:        version.TenantID,
							KnowledgeBaseID: version.KnowledgeBaseID,
							DocumentID:      version.DocumentID,
							VersionID:       version.ID,
						}
						if clearErr := w.materializer.ClearVersion(clearCtx, target); clearErr != nil {
							slog.Warn("normalize_dlp_tablehouse_clear_failed",
								"tenant_id", version.TenantID,
								"document_id", version.DocumentID,
								"document_version_id", version.ID,
								"error", clearErr,
							)
							return fmt.Errorf("clear tablehouse after dlp block: %w", clearErr)
						}
					}
					return apperror.Terminalf(apperror.CodeDLPBlocked, "%s", dlpErr.Error())
				}
				return fmt.Errorf("apply dlp on ingest: %w", dlpErr)
			}
			for i, pos := range positions {
				if i >= len(cleanedTexts) {
					break
				}
				switch pos.kind {
				case dlpBlockText:
					blocks[pos.parentIdx].Text = cleanedTexts[i]
				case dlpBlockTableHeader:
					blocks[pos.parentIdx].Table.Header[pos.itemIdx] = cleanedTexts[i]
				case dlpSheetHeader:
					normalized.Sheets[pos.parentIdx].Header[pos.itemIdx] = cleanedTexts[i]
				case dlpSheetSampleRow:
					normalized.Sheets[pos.parentIdx].SampleRows[pos.itemIdx] = cleanedTexts[i]
				}
			}
			filtered := blocks[:0]
			for _, block := range blocks {
				if block.Text != "" {
					filtered = append(filtered, block)
				}
			}
			blocks = filtered
		}
	}
	if len(blocks) == 0 {
		return apperror.Terminalf("empty_document", "normalized document has no text")
	}
	normalized.Blocks = blocks
	data, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("marshal cleaned document: %w", err)
	}
	if err := w.runtime().CheckLease(ctx, task.IdempotencyKey); err != nil {
		return err
	}
	if err := w.objects.Put(ctx, version.NormalizedKey, data, "application/json"); err != nil {
		return fmt.Errorf("store cleaned document: %w", err)
	}
	return w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := w.runtime().VerifyLeaseTx(tx, ctx, task.IdempotencyKey); err != nil {
			return err
		}
		result := tx.Model(&models.DocumentVersion{}).
			Where("id = ? AND status <> ?", version.ID, StatusCancelled).
			Updates(statusFields(StatusNormalized, map[string]any{"updated_at": time.Now()}))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return apperror.ErrVersionSuperseded
		}
		return nil
	})
}

func normalizedKeyFor(version models.DocumentVersion) string {
	if version.TenantID != "" && version.KnowledgeBaseID != "" && version.DocumentID != "" && version.ID != "" {
		return fmt.Sprintf("tenants/%s/knowledge-bases/%s/documents/%s/versions/%s/normalized.json",
			version.TenantID, version.KnowledgeBaseID, version.DocumentID, version.ID)
	}
	return strings.TrimSuffix(version.SourceObjectKey, "/source/"+filenameFromKey(version.SourceObjectKey)) + "/normalized.json"
}
