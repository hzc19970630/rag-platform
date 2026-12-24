package ingestion

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type chunkRow struct {
	ID, ParentID, Content, ContentHash, HeadingPath, SourcePath string
	IndexRole, TableAssetID                                     string
	Ordinal, PageNumber, StartOffset, EndOffset                 int
}

// chunkDocuments maps the rows just written into the searchable documents an
// external keyword/hybrid adapter receives. Chunk persistence stays in this
// package; only the derived index is handed to the port.
func chunkDocuments(rows []chunkRow) []ChunkDocument {
	documents := make([]ChunkDocument, 0, len(rows))
	for _, row := range rows {
		status := StatusParent
		if row.ParentID != "" {
			status = StatusChunked
		}
		documents = append(documents, ChunkDocument{
			ID: row.ID, ParentID: row.ParentID, Ordinal: row.Ordinal, Content: row.Content,
			ContentHash: row.ContentHash, HeadingPath: row.HeadingPath, PageNumber: row.PageNumber,
			SourcePath: row.SourcePath, StartOffset: row.StartOffset, EndOffset: row.EndOffset, Status: status,
		})
	}
	return documents
}

// chunkInsertBatchSize bounds how many chunk rows share one INSERT statement.
// Each row binds 17 parameters, so the default stays far below PostgreSQL's
// 65535-parameter limit.
var chunkInsertBatchSize = 500

const (
	chunkInsertColumns     = 19
	chunkInsertPlaceholder = "(?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, COALESCE(NULLIF(?, ''), 'both'), NULLIF(?, ''), ?, ?)"
)

// insertChunks writes rows in multi-row INSERT batches. The explicit timestamps
// keep SQLite test schemas (which have no column defaults) aligned with
// PostgreSQL without depending on database-side defaults.
func insertChunks(tx *gorm.DB, version models.DocumentVersion, rows []chunkRow, now time.Time) error {
	for start := 0; start < len(rows); start += chunkInsertBatchSize {
		end := start + chunkInsertBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		placeholders := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*chunkInsertColumns)
		for _, item := range batch {
			chunkStatus := StatusParent
			if item.ParentID != "" {
				chunkStatus = StatusChunked
			}
			placeholders = append(placeholders, chunkInsertPlaceholder)
			args = append(args, item.ID, version.TenantID, version.KnowledgeBaseID, version.ID, item.ParentID, item.Ordinal, item.Content, item.ContentHash, item.HeadingPath, item.PageNumber, item.SourcePath, item.StartOffset, item.EndOffset, chunkStatus, item.IndexRole, item.TableAssetID, now, now)
		}
		query := `INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, parent_id, ordinal, content, content_hash, heading_path, page_number, source_path, start_offset, end_offset, embedding_dimension, status, index_role, table_asset_id, created_at, updated_at) VALUES ` + strings.Join(placeholders, ", ")
		if err := tx.Exec(query, args...).Error; err != nil {
			return fmt.Errorf("insert chunk batch: %w", err)
		}
	}
	if !tx.Migrator().HasTable(&models.ChunkRevision{}) {
		return nil
	}
	revisions := make([]models.ChunkRevision, 0, len(rows))
	for _, item := range rows {
		if item.ParentID == "" {
			continue
		}
		revisions = append(revisions, models.ChunkRevision{
			ID:              item.ID + ":r1",
			TenantID:        version.TenantID,
			KnowledgeBaseID: version.KnowledgeBaseID,
			ChunkID:         item.ID,
			Revision:        1,
			Content:         item.Content,
			ContentHash:     item.ContentHash,
			Editor:          "system",
			Reason:          "initial",
			CreatedAt:       now,
		})
	}
	if len(revisions) == 0 {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&revisions, chunkInsertBatchSize).Error; err != nil {
		return fmt.Errorf("insert chunk revision batch: %w", err)
	}
	return nil
}

func (w *PipelineWorker) chunk(ctx context.Context, task Task) error {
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
	chunker := w.chunker
	if w.chunkingResolver != nil {
		resolved, err := w.chunkingResolver.ChunkerFor(ctx, version.TenantID, version.KnowledgeBaseID)
		if err != nil {
			return fmt.Errorf("resolve chunking policy: %w", err)
		}
		if resolved != nil {
			chunker = resolved
		}
	}
	var document models.Document
	if err := w.db.WithContext(ctx).First(&document, "id = ?", version.DocumentID).Error; err != nil {
		return fmt.Errorf("load document: %w", err)
	}
	documentMode := document.IndexMode
	if version.IndexMode != "" {
		documentMode = version.IndexMode
	}
	indexMode := resolveIndexMode(documentMode, normalized.Blocks)
	rows := make([]chunkRow, 0, len(normalized.Blocks)*2)
	blockAsset, assets := buildTableAssets(version, normalized.Blocks, normalized.Sheets)
	applyMaterialize(assets, normalized.Materialize)
	profile := tableProfile(normalized.Blocks)
	assetByID := make(map[string]models.TableAsset, len(assets))
	for index := range assets {
		assets[index].IndexMode = resolveSheetIndexMode(documentMode, assets[index], profile)
		assetByID[assets[index].ID] = assets[index]
	}
	if !explicitIndexMode(documentMode) {
		indexMode = aggregateAssetMode(assets, indexMode)
	}
	emittedSummary := map[string]bool{}
	coverage := struct {
		totalRows      int64
		parsedRows     int64
		parsedSheets   int
		totalSheets    int
		keywordRows    int64
		vectorRows     int64
		vectorSheets   map[string]bool
		vectorChars    int64
		storageMode    string
		parseTruncated bool
		coverageKnown  bool
		skippedImages  int
		skippedCharts  int
		skippedNotes   int
	}{vectorSheets: map[string]bool{}, storageMode: StorageModeFull}
	childOrdinal := 0
	type plannedChunk struct {
		content    string
		role       string
		sourcePath string
	}
	for blockIndex, block := range normalized.Blocks {
		info, isTable := tableMetaFor(block)
		assetID := blockAsset[blockIndex]
		asset := assetByID[assetID]
		fullStorage := asset.StorageMode == "" || asset.StorageMode == StorageModeFull
		parentID := stableID("parent", version.ID, fmt.Sprint(blockIndex), block.Text)
		rows = append(rows, chunkRow{ID: parentID, Content: block.Text, ContentHash: hashString(block.Text), HeadingPath: block.HeadingPath, PageNumber: block.PageNumber, SourcePath: block.SourcePath, StartOffset: block.StartOffset, EndOffset: block.EndOffset, Ordinal: blockIndex, IndexRole: IndexRoleBoth, TableAssetID: assetID})
		planned := make([]plannedChunk, 0, 2)
		if !isTable {
			for _, content := range chunker.Split(block.Text) {
				planned = append(planned, plannedChunk{content: cleanNormalizedBlockText(block, content), role: IndexRoleBoth})
			}
		} else if !fullStorage {
			// Sampled/metadata sheets have one summary representation only. It
			// can help retrieve the sheet, but it is not row evidence.
			if !emittedSummary[assetID] {
				summary := block.Text
				if !strings.Contains(block.SourcePath, "!summary") {
					summary = tableAssetSummary(asset)
				}
				if summary != "" {
					planned = append(planned, plannedChunk{content: cleanTableText(summary), role: IndexRoleBoth, sourcePath: summarySourcePath(asset.Sheet)})
					// The summary vector covers the sample rows, not every parsed
					// row; full-row materialization must not inflate vector coverage.
					coverage.vectorRows += int64(max(len(info.samples), 1))
					coverage.vectorChars += int64(len([]rune(summary)))
					if asset.Sheet != "" {
						coverage.vectorSheets[asset.Sheet] = true
					}
					emittedSummary[assetID] = true
				}
			}
		} else {
			contents := []string{block.Text}
			if splitter, ok := chunker.(TableSplitter); ok {
				contents = splitter.SplitTable(block.Text)
			}
			mode := asset.IndexMode
			if mode == "" {
				mode = indexMode
			}
			switch mode {
			case IndexModeDeep:
				for _, content := range contents {
					planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleBoth})
				}
				coverage.vectorRows += int64(info.rowCount)
				if asset.Sheet != "" {
					coverage.vectorSheets[asset.Sheet] = true
				}
				for _, content := range contents {
					coverage.vectorChars += int64(len([]rune(content)))
				}
			case IndexModeLexical:
				for _, content := range contents {
					planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleKeyword})
				}
			default:
				if !emittedSummary[assetID] {
					summary := tableSummaryText(info)
					if summary != "" {
						planned = append(planned, plannedChunk{content: summary, role: IndexRoleBoth, sourcePath: summarySourcePath(asset.Sheet)})
						coverage.vectorRows += int64(len(info.samples))
						if asset.Sheet != "" {
							coverage.vectorSheets[asset.Sheet] = true
						}
						coverage.vectorChars += int64(len([]rune(summary)))
						emittedSummary[assetID] = true
					}
				}
				for _, content := range contents {
					planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleKeyword})
				}
			}
		}
		for _, item := range planned {
			if item.content == "" {
				continue
			}
			sourcePath := block.SourcePath
			if item.sourcePath != "" {
				sourcePath = item.sourcePath
			}
			rows = append(rows, chunkRow{ID: stableID("chunk", version.ID, fmt.Sprint(childOrdinal), item.content), ParentID: parentID, Content: item.content, ContentHash: hashString(item.content), HeadingPath: block.HeadingPath, PageNumber: block.PageNumber, SourcePath: sourcePath, StartOffset: block.StartOffset, EndOffset: block.EndOffset, Ordinal: childOrdinal, IndexRole: item.role, TableAssetID: assetID})
			childOrdinal++
		}
	}
	coverage.totalSheets = len(normalized.Sheets)
	if coverage.totalSheets == 0 {
		coverage.totalSheets = len(assets)
	}
	coverage.coverageKnown = len(normalized.Sheets) > 0
	coverage.storageMode = normalized.StorageMode
	coverage.skippedImages = normalized.SkippedImages
	coverage.skippedCharts = normalized.SkippedCharts
	coverage.skippedNotes = normalized.SkippedNotes
	for _, asset := range assets {
		rowsTotal := asset.TotalRows
		if rowsTotal == 0 {
			rowsTotal = int64(asset.RowCount)
		}
		parsedRows := asset.ParsedRows
		if parsedRows == 0 && (asset.StorageMode == "" || asset.StorageMode == StorageModeFull) {
			parsedRows = int64(asset.RowCount)
		}
		coverage.totalRows += rowsTotal
		coverage.parsedRows += parsedRows
		coverage.keywordRows += parsedRows
		if asset.ParseStatus != ParseStatusSkipped && asset.ParseStatus != ParseStatusFailed {
			coverage.parsedSheets++
		}
		if asset.Truncated {
			coverage.parseTruncated = true
		}
		coverage.storageMode = mergeStorageMode(coverage.storageMode, asset.StorageMode)
	}
	coverage.parseTruncated = coverage.parseTruncated || normalized.Truncated
	coverage.vectorRows = min(coverage.vectorRows, coverage.parsedRows)
	if coverage.storageMode == "" {
		coverage.storageMode = StorageModeFull
	}
	parseStatus := ParseStatusParsed
	if coverage.parseTruncated {
		parseStatus = "partial"
	}
	if coverage.storageMode == StorageModeMetadata && coverage.parsedRows == 0 {
		parseStatus = ParseStatusMetadata
	}
	if len(rows) == 0 {
		return apperror.Terminalf("empty_document", "chunker returned no chunks")
	}
	childChunks := 0
	for _, row := range rows {
		if row.ParentID != "" && row.IndexRole != IndexRoleKeyword {
			childChunks++
		}
	}
	if w.embeddingMaxChunks > 0 && childChunks > w.embeddingMaxChunks {
		return apperror.Terminalf("embedding_budget_exceeded",
			"document produced %d chunks, above the %d chunk limit; split the table or raise EMBEDDING_MAX_CHUNKS_PER_DOCUMENT", childChunks, w.embeddingMaxChunks)
	}
	if w.embeddingWarning > 0 && childChunks > w.embeddingWarning {
		slog.Warn("embedding_budget_high", "document_version_id", version.ID, "chunks", childChunks, "warning_threshold", w.embeddingWarning)
		if w.metrics != nil {
			w.metrics.Inc("ingestion_embedding_budget_high_total", nil)
		}
	}
	// A reprocessed version reuses its id, so the old index entries must be
	// removed before the new chunks are written. PostgreSQL is a no-op; an
	// external index adapter performs the delete.
	if w.indexWriter != nil {
		if err := w.indexWriter.DeleteVersion(ctx, version.ID); err != nil {
			return fmt.Errorf("delete previous index: %w", err)
		}
	}
	if err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, writable, err := lockVersionForWrite(tx, version.TenantID, version.ID); err != nil {
			return err
		} else if !writable {
			return apperror.ErrVersionSuperseded
		}
		if err := tx.Where("document_version_id = ?", version.ID).Delete(&models.Chunk{}).Error; err != nil {
			return err
		}
		if err := tx.Where("document_version_id = ?", version.ID).Delete(&models.TableAsset{}).Error; err != nil {
			return err
		}
		if len(assets) > 0 {
			if err := tx.Create(&assets).Error; err != nil {
				return fmt.Errorf("insert table assets: %w", err)
			}
		}
		if err := insertChunks(tx, version, rows, time.Now()); err != nil {
			return err
		}
		if err := tx.Model(&models.Document{}).Where("id = ?", version.DocumentID).
			Update("index_mode", indexMode).Error; err != nil {
			return err
		}
		result := tx.Model(&models.DocumentVersion{}).
			Where("id = ? AND status <> ?", version.ID, StatusCancelled).
			Updates(statusFields(StatusChunked, map[string]any{
				"index_mode": indexMode, "storage_mode": coverage.storageMode,
				"parse_status": parseStatus, "parse_truncated": coverage.parseTruncated,
				"parsed_sheets": coverage.parsedSheets, "total_sheets": coverage.totalSheets,
				"parsed_rows": coverage.parsedRows, "keyword_rows": coverage.keywordRows,
				"total_rows": coverage.totalRows, "vector_rows": coverage.vectorRows,
				"vector_sheets": len(coverage.vectorSheets),
				"vector_tokens": estimateTokens(int(coverage.vectorChars)), "estimated_tokens": estimateTokens(int(coverage.vectorChars)),
				"coverage_known": coverage.coverageKnown,
				"skipped_images": coverage.skippedImages, "skipped_charts": coverage.skippedCharts,
				"skipped_notes": coverage.skippedNotes,
			}))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return apperror.ErrVersionSuperseded
		}
		return nil
	}); err != nil {
		return err
	}
	if w.indexWriter == nil {
		return fmt.Errorf("keyword_index_error: evidence index writer is not configured")
	}
	// The rows are committed before the derived index is notified, so a failed
	// external write is retried against the same version id.
	if err := w.indexWriter.IndexChunks(ctx, version.ID, chunkDocuments(rows)); err != nil {
		return fmt.Errorf("keyword_index_error: %w", err)
	}
	return nil
}
