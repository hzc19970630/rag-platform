package ingestion

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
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

type chunkCoverage struct {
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
}

func newChunkCoverage() chunkCoverage {
	return chunkCoverage{vectorSheets: map[string]bool{}, storageMode: StorageModeFull}
}

func (c *chunkCoverage) recordVector(rows int64, chars int64, sheet string) {
	c.vectorRows += rows
	c.vectorChars += chars
	if sheet != "" {
		c.vectorSheets[sheet] = true
	}
}

func (c *chunkCoverage) finalize(normalized NormalizedDocument, assets []models.TableAsset) {
	c.totalSheets = len(normalized.Sheets)
	if c.totalSheets == 0 {
		c.totalSheets = len(assets)
	}
	c.coverageKnown = len(normalized.Sheets) > 0
	c.storageMode = normalized.StorageMode
	c.skippedImages = normalized.SkippedImages
	c.skippedCharts = normalized.SkippedCharts
	c.skippedNotes = normalized.SkippedNotes
	for _, asset := range assets {
		rowsTotal := asset.TotalRows
		if rowsTotal == 0 {
			rowsTotal = int64(asset.RowCount)
		}
		parsedRows := asset.ParsedRows
		if parsedRows == 0 && (asset.StorageMode == "" || asset.StorageMode == StorageModeFull) {
			parsedRows = int64(asset.RowCount)
		}
		c.totalRows += rowsTotal
		c.parsedRows += parsedRows
		c.keywordRows += parsedRows
		if asset.ParseStatus != ParseStatusSkipped && asset.ParseStatus != ParseStatusFailed {
			c.parsedSheets++
		}
		if asset.Truncated {
			c.parseTruncated = true
		}
		c.storageMode = mergeStorageMode(c.storageMode, asset.StorageMode)
	}
	c.parseTruncated = c.parseTruncated || normalized.Truncated
	c.vectorRows = min(c.vectorRows, c.parsedRows)
	if c.storageMode == "" {
		c.storageMode = StorageModeFull
	}
}

func (c chunkCoverage) parseStatus() string {
	if c.storageMode == StorageModeMetadata && c.parsedRows == 0 {
		return ParseStatusMetadata
	}
	if c.parseTruncated {
		return "partial"
	}
	return ParseStatusParsed
}

func (c chunkCoverage) versionUpdates(indexMode string) map[string]any {
	return statusFields(StatusChunked, map[string]any{
		"index_mode": indexMode, "storage_mode": c.storageMode,
		"parse_status": c.parseStatus(), "parse_truncated": c.parseTruncated,
		"parsed_sheets": c.parsedSheets, "total_sheets": c.totalSheets,
		"parsed_rows": c.parsedRows, "keyword_rows": c.keywordRows,
		"total_rows": c.totalRows, "vector_rows": c.vectorRows,
		"vector_sheets": len(c.vectorSheets),
		"vector_tokens": estimateTokens(int(c.vectorChars)), "estimated_tokens": estimateTokens(int(c.vectorChars)),
		"coverage_known": c.coverageKnown,
		"skipped_images": c.skippedImages, "skipped_charts": c.skippedCharts,
		"skipped_notes": c.skippedNotes,
	})
}

type plannedChunk struct {
	content    string
	role       string
	sourcePath string
}

func planBlockChunks(block DocumentBlock, asset models.TableAsset, indexMode string, chunker Chunker, emittedSummary map[string]bool, coverage *chunkCoverage) []plannedChunk {
	info, isTable := tableMetaFor(block)
	if !isTable {
		if blockChunker, ok := chunker.(BlockChunker); ok {
			parts := blockChunker.SplitBlock(block)
			planned := make([]plannedChunk, 0, len(parts))
			for _, content := range parts {
				cleaned := cleanBlockChunkContent(block, content)
				if cleaned != "" {
					planned = append(planned, plannedChunk{content: cleaned, role: IndexRoleBoth})
				}
			}
			return planned
		}
		parts := chunker.Split(block.Text)
		planned := make([]plannedChunk, 0, len(parts))
		for _, content := range parts {
			planned = append(planned, plannedChunk{content: cleanNormalizedBlockText(block, content), role: IndexRoleBoth})
		}
		return planned
	}
	fullStorage := asset.StorageMode == "" || asset.StorageMode == StorageModeFull
	if !fullStorage {
		return planSummaryOnlyTableChunks(block, asset, info, emittedSummary, coverage)
	}
	return planFullTableChunks(block, asset, info, indexMode, chunker, emittedSummary, coverage)
}

// cleanBlockChunkContent preserves fenced code block formatting, OCR multiline
// layout, and multiline heading breadcrumbs emitted by a BlockChunker while
// normalizing plain prose paragraphs (including coalesced wrapped Markdown
// lines) cleanly onto single spaces.
func cleanBlockChunkContent(block DocumentBlock, content string) string {
	normalized := normalizeNewlines(content)
	if block.Kind == "code" || containsCodeFence(normalized) {
		return trimOuterBlankLines(normalized)
	}
	if strings.HasPrefix(block.SourcePath, "ocr:") {
		return cleanMultilineText(normalized)
	}
	if first, rest, hasNL := strings.Cut(normalized, "\n"); hasNL && strings.HasPrefix(first, "## ") {
		body := cleanText(rest)
		if body == "" {
			return cleanText(first)
		}
		return cleanText(first) + "\n" + body
	}
	return cleanNormalizedBlockText(block, normalized)
}

func planSummaryOnlyTableChunks(block DocumentBlock, asset models.TableAsset, info tableMetaInfo, emittedSummary map[string]bool, coverage *chunkCoverage) []plannedChunk {
	// Sampled/metadata sheets have one summary representation only. It
	// can help retrieve the sheet, but it is not row evidence.
	if emittedSummary[asset.ID] {
		return nil
	}
	summary := block.Text
	if !strings.Contains(block.SourcePath, "!summary") {
		summary = tableAssetSummary(asset)
	}
	if summary == "" {
		return nil
	}
	// The summary vector covers the sample rows, not every parsed row;
	// full-row materialization must not inflate vector coverage.
	coverage.recordVector(int64(max(len(info.samples), 1)), int64(len([]rune(summary))), asset.Sheet)
	emittedSummary[asset.ID] = true
	return []plannedChunk{{content: cleanTableText(summary), role: IndexRoleBoth, sourcePath: summarySourcePath(asset.Sheet)}}
}

func planFullTableChunks(block DocumentBlock, asset models.TableAsset, info tableMetaInfo, indexMode string, chunker Chunker, emittedSummary map[string]bool, coverage *chunkCoverage) []plannedChunk {
	contents := []string{block.Text}
	if splitter, ok := chunker.(TableSplitter); ok {
		contents = splitter.SplitTable(block.Text)
	}
	mode := asset.IndexMode
	if mode == "" {
		mode = indexMode
	}
	planned := make([]plannedChunk, 0, len(contents)+1)
	switch mode {
	case IndexModeDeep:
		var chars int64
		for _, content := range contents {
			planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleBoth})
			chars += int64(len([]rune(content)))
		}
		coverage.recordVector(int64(info.rowCount), chars, asset.Sheet)
	case IndexModeLexical:
		for _, content := range contents {
			planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleKeyword})
		}
	default:
		if !emittedSummary[asset.ID] {
			if summary := tableSummaryText(info); summary != "" {
				planned = append(planned, plannedChunk{content: summary, role: IndexRoleBoth, sourcePath: summarySourcePath(asset.Sheet)})
				coverage.recordVector(int64(len(info.samples)), int64(len([]rune(summary))), asset.Sheet)
				emittedSummary[asset.ID] = true
			}
		}
		for _, content := range contents {
			planned = append(planned, plannedChunk{content: cleanTableText(content), role: IndexRoleKeyword})
		}
	}
	return planned
}

func (w *PipelineWorker) resolveChunker(ctx context.Context, tenantID, knowledgeBaseID string) (Chunker, error) {
	if w.chunkingResolver == nil {
		return w.chunker, nil
	}
	resolved, err := w.chunkingResolver.ChunkerFor(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return nil, fmt.Errorf("resolve chunking policy: %w", err)
	}
	if resolved != nil {
		return resolved, nil
	}
	return w.chunker, nil
}

// coalesceShortParagraphBlocks merges consecutive short sibling paragraph
// blocks that share the same PageNumber, HeadingPath, and OCR provenance up to
// the chunker's target budget (TargetTokens for TokenBudgetChunker, or
// ChunkSize in runes for SizedChunker), preventing one-line fragmentation
// without crossing page, section, or non-paragraph block boundaries.
func coalesceShortParagraphBlocks(blocks []DocumentBlock, chunker Chunker) []DocumentBlock {
	if len(blocks) <= 1 || chunker == nil {
		return blocks
	}
	const sep = "\n\n"
	isMergeableParagraph := func(b DocumentBlock) bool {
		return b.Kind == "paragraph" && b.Table == nil && strings.TrimSpace(b.Text) != ""
	}
	sameScope := func(cur, next DocumentBlock) bool {
		if !isMergeableParagraph(cur) || !isMergeableParagraph(next) {
			return false
		}
		if cur.PageNumber != next.PageNumber || cur.HeadingPath != next.HeadingPath {
			return false
		}
		return strings.HasPrefix(cur.SourcePath, "ocr:") == strings.HasPrefix(next.SourcePath, "ocr:")
	}

	if tokenChunker, ok := chunker.(TokenBudgetChunker); ok && tokenChunker.TargetTokens() > 0 {
		maxTokens := tokenChunker.TargetTokens()
		out := make([]DocumentBlock, 0, len(blocks))
		curTokens := 0
		for _, block := range blocks {
			nextTokens := EstimateTokens(block.Text)
			if len(out) > 0 && sameScope(out[len(out)-1], block) && curTokens+1+nextTokens <= maxTokens {
				last := &out[len(out)-1]
				last.Text += sep + block.Text
				if block.EndOffset > last.EndOffset {
					last.EndOffset = block.EndOffset
				}
				curTokens = EstimateTokens(last.Text)
				continue
			}
			out = append(out, block)
			curTokens = nextTokens
		}
		return out
	}

	sized, ok := chunker.(SizedChunker)
	if !ok || sized.ChunkSize() <= 0 {
		return blocks
	}
	maxRunes := sized.ChunkSize()
	sepRunes := len([]rune(sep))

	out := make([]DocumentBlock, 0, len(blocks))
	curRunes := 0
	for _, block := range blocks {
		nextRunes := len([]rune(block.Text))
		if len(out) > 0 && sameScope(out[len(out)-1], block) && curRunes+sepRunes+nextRunes <= maxRunes {
			last := &out[len(out)-1]
			last.Text += sep + block.Text
			if block.EndOffset > last.EndOffset {
				last.EndOffset = block.EndOffset
			}
			curRunes += sepRunes + nextRunes
			continue
		}
		out = append(out, block)
		curRunes = nextRunes
	}
	return out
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
	chunker, err := w.resolveChunker(ctx, version.TenantID, version.KnowledgeBaseID)
	if err != nil {
		return err
	}
	var document models.Document
	if err := w.db.WithContext(ctx).First(&document, "id = ?", version.DocumentID).Error; err != nil {
		return fmt.Errorf("load document: %w", err)
	}
	documentMode := document.IndexMode
	if version.IndexMode != "" {
		documentMode = version.IndexMode
	}
	isFAQ, err := hasFAQTag(ctx, w.db, version.TenantID, version.KnowledgeBaseID, version.DocumentID)
	if err != nil {
		return err
	}
	var extracted faqExtraction
	if isFAQ {
		extracted = extractFAQFromBlocks(normalized.Blocks)
		if len(extracted.pairs) == 0 {
			slog.Info("faq_chunking_fallback_standard", "document_id", version.DocumentID, "document_version_id", version.ID)
		}
	}

	tableBlocks := normalized.Blocks
	tableSheets := normalized.Sheets
	coverageDoc := normalized
	var blocksToChunk []DocumentBlock
	if len(extracted.pairs) > 0 {
		tableBlocks = filterNonFAQTableBlocks(normalized.Blocks, extracted.consumedBlocks)
		tableSheets = filterNonFAQSheets(normalized.Sheets, extracted.consumedSheets)
		coverageDoc.Sheets = tableSheets
		if len(tableSheets) == 0 {
			coverageDoc.StorageMode = StorageModeFull
			coverageDoc.Truncated = false
		}
		blocksToChunk = normalized.Blocks
	} else {
		blocksToChunk = coalesceShortParagraphBlocks(normalized.Blocks, chunker)
		tableBlocks = blocksToChunk
	}

	indexMode := resolveIndexMode(documentMode, tableBlocks)
	blockAsset, assets := buildTableAssets(version, tableBlocks, tableSheets)
	applyMaterialize(assets, normalized.Materialize)
	profile := tableProfile(tableBlocks)
	assetByID := make(map[string]models.TableAsset, len(assets))
	for index := range assets {
		assets[index].IndexMode = resolveSheetIndexMode(documentMode, assets[index], profile)
		assetByID[assets[index].ID] = assets[index]
	}
	if !explicitIndexMode(documentMode) {
		indexMode = aggregateAssetMode(assets, indexMode)
	}

	emittedSummary := map[string]bool{}
	coverage := newChunkCoverage()
	var rows []chunkRow
	if len(extracted.pairs) > 0 {
		rows = buildFAQChunkRows(version, normalized.Blocks, extracted, blockAsset, assetByID, indexMode, chunker, emittedSummary, &coverage)
	} else {
		rows = make([]chunkRow, 0, len(blocksToChunk)*2)
		childOrdinal := 0
		for blockIndex, block := range blocksToChunk {
			assetID := blockAsset[blockIndex]
			parentID := stableID("parent", version.ID, fmt.Sprint(blockIndex), block.Text)
			rows = append(rows, chunkRow{ID: parentID, Content: block.Text, ContentHash: hashString(block.Text), HeadingPath: block.HeadingPath, PageNumber: block.PageNumber, SourcePath: block.SourcePath, StartOffset: block.StartOffset, EndOffset: block.EndOffset, Ordinal: blockIndex, IndexRole: IndexRoleBoth, TableAssetID: assetID})
			for _, item := range planBlockChunks(block, assetByID[assetID], indexMode, chunker, emittedSummary, &coverage) {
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
	}
	coverage.finalize(coverageDoc, assets)
	if len(rows) == 0 {
		return apperror.Terminalf("empty_document", "chunker returned no chunks")
	}
	if err := w.enforceEmbeddingBudget(version.ID, rows); err != nil {
		return err
	}
	return w.replaceAndIndexVersionChunksFenced(ctx, task.IdempotencyKey, version, rows, assets, indexMode, coverage)
}

func (w *PipelineWorker) enforceEmbeddingBudget(versionID string, rows []chunkRow) error {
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
		slog.Warn("embedding_budget_high", "document_version_id", versionID, "chunks", childChunks, "warning_threshold", w.embeddingWarning)
		if w.metrics != nil {
			w.metrics.Inc("ingestion_embedding_budget_high_total", nil)
		}
	}
	return nil
}

func (w *PipelineWorker) replaceAndIndexVersionChunks(ctx context.Context, version models.DocumentVersion, rows []chunkRow, assets []models.TableAsset, indexMode string, coverage chunkCoverage) error {
	return w.replaceAndIndexVersionChunksFenced(ctx, "", version, rows, assets, indexMode, coverage)
}

func (w *PipelineWorker) replaceAndIndexVersionChunksFenced(ctx context.Context, leaseKey string, version models.DocumentVersion, rows []chunkRow, assets []models.TableAsset, indexMode string, coverage chunkCoverage) error {
	if err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := w.runtime().VerifyLeaseTx(tx, ctx, leaseKey); err != nil {
			return err
		}
		// Maintain global lock order (task_inbox -> documents -> document_versions)
		// before updating documents.index_mode or rewriting version chunks so
		// StageChunk cannot AB-BA deadlock with StageIndex, Upload, Reparse,
		// ActivateVersion, or EditChunk.
		doc, err := lockDocumentForUpdate(tx, version.TenantID, version.DocumentID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrVersionSuperseded
			}
			return err
		}
		if doc.DeletedAt != nil || doc.Status == StatusCancelled {
			return apperror.ErrVersionSuperseded
		}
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
		if err := tx.Model(&models.Document{}).
			Where("id = ? AND (latest_version_id = ? OR status <> ?)", version.DocumentID, version.ID, StatusEvidenceReady).
			Update("index_mode", indexMode).Error; err != nil {
			return err
		}
		result := tx.Model(&models.DocumentVersion{}).
			Where("id = ? AND status <> ?", version.ID, StatusCancelled).
			Updates(coverage.versionUpdates(indexMode))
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
	// Run external index delete + re-index strictly AFTER PostgreSQL commits so
	// a rolled-back or superseded transaction never deletes live entries from
	// the derived index. Verify lease ownership before each external call so a
	// split-brain worker never mutates OpenSearch after losing its lease.
	if err := w.runtime().CheckLease(ctx, leaseKey); err != nil {
		return err
	}
	indexCtx := tenantdb.WithTenant(ctx, version.TenantID)
	if err := w.indexWriter.DeleteVersion(indexCtx, version.ID); err != nil {
		slog.Warn("external_index_delete_failed",
			"tenant_id", version.TenantID,
			"document_id", version.DocumentID,
			"document_version_id", version.ID,
			"error", err,
		)
		if w.metrics != nil {
			w.metrics.Inc("ingestion_external_index_errors_total", metrics.Labels("stage", StageChunk, "op", "delete_version"))
		}
		return fmt.Errorf("delete previous index: %w", err)
	}
	if err := w.runtime().CheckLease(ctx, leaseKey); err != nil {
		return err
	}
	if err := w.indexWriter.IndexChunks(indexCtx, version.ID, chunkDocuments(rows)); err != nil {
		slog.Warn("external_index_chunks_failed",
			"tenant_id", version.TenantID,
			"document_id", version.DocumentID,
			"document_version_id", version.ID,
			"chunks", len(rows),
			"error", err,
		)
		if w.metrics != nil {
			w.metrics.Inc("ingestion_external_index_errors_total", metrics.Labels("stage", StageChunk, "op", "index_chunks"))
		}
		return fmt.Errorf("keyword_index_error: %w", err)
	}
	return nil
}
