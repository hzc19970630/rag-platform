package ingestion

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// realDLPProcessor bridges the real *dlp.Service to ingestion.DLPProcessor,
// mirroring internal/app's dlpIngestionAdapter so the canary invariant exercises
// real SQLite policy loading, cache invalidation, RE2 rule evaluation, and
// metadata-only audit logging without importing internal/app.
type realDLPProcessor struct {
	service *dlp.Service
}

func (p realDLPProcessor) ProcessIngestBlocks(ctx context.Context, tenantID, kbID, actorID, documentID string, texts []string) ([]string, int, error) {
	res, err := p.service.ApplyStageBatch(ctx, tenantID, kbID, dlp.StageIngest, texts)
	if len(res.Findings) > 0 {
		p.service.RecordEvent(ctx, tenantID, actorID, dlp.StageIngest, "document", documentID, res.Blocked, res.Findings)
	}
	return res.Texts, res.Total, err
}

type canaryDocReader struct {
	result  ParseResult
	batches []TableRowBatch
}

func (r *canaryDocReader) Parse(context.Context, SourceObject, []byte) (ParseResult, error) {
	return r.result, nil
}

func (r *canaryDocReader) ParseBlocksStreamRows(_ context.Context, _ SourceObject, _ io.Reader, _, _ int64, onRows func(TableRowBatch) error) (ParseResult, error) {
	for _, batch := range r.batches {
		if err := onRows(batch); err != nil {
			return ParseResult{}, err
		}
	}
	return r.result, nil
}

type canaryMaterializedBatch struct {
	target TableMaterializeTarget
	batch  TableRowBatch
}

type canaryMaterializer struct {
	cleared         []TableMaterializeTarget
	written         []canaryMaterializedBatch
	activeByVersion map[string][]TableRowBatch
	events          []string
}

func newCanaryMaterializer() *canaryMaterializer {
	return &canaryMaterializer{
		activeByVersion: map[string][]TableRowBatch{},
	}
}

func (m *canaryMaterializer) ClearVersion(_ context.Context, target TableMaterializeTarget) error {
	m.cleared = append(m.cleared, target)
	delete(m.activeByVersion, target.VersionID)
	m.events = append(m.events, "clear:"+target.VersionID)
	return nil
}

func (m *canaryMaterializer) WriteBatch(_ context.Context, target TableMaterializeTarget, batch TableRowBatch) (TableMaterializeResult, error) {
	copied := batch
	if len(batch.Header) > 0 {
		copied.Header = append([]string(nil), batch.Header...)
	}
	if len(batch.Rows) > 0 {
		copied.Rows = make([][]string, len(batch.Rows))
		for i, row := range batch.Rows {
			copied.Rows[i] = append([]string(nil), row...)
		}
	}
	m.written = append(m.written, canaryMaterializedBatch{target: target, batch: copied})
	m.activeByVersion[target.VersionID] = append(m.activeByVersion[target.VersionID], copied)
	m.events = append(m.events, "write:"+target.VersionID+":"+batch.Sheet)

	res := TableMaterializeResult{
		Rows:        batch.ParsedRows,
		URI:         fmt.Sprintf("tablehouse/tenant=%s/kb=%s/doc=%s/ver=%s/sheet=%s", target.TenantID, target.KnowledgeBaseID, target.DocumentID, target.VersionID, batch.Sheet),
		ColumnTypes: append([]string(nil), batch.ColumnTypes...),
		ContentHash: batch.ContentHash,
	}
	if batch.SheetDone {
		res.Status = MaterializeStatusReady
	}
	return res, nil
}

func (m *canaryMaterializer) writtenForVersion(versionID string) []TableRowBatch {
	out := make([]TableRowBatch, 0, len(m.written))
	for _, entry := range m.written {
		if entry.target.VersionID == versionID {
			out = append(out, entry.batch)
		}
	}
	return out
}

func (m *canaryMaterializer) clearCountForVersion(versionID string) int {
	count := 0
	for _, target := range m.cleared {
		if target.VersionID == versionID {
			count++
		}
	}
	return count
}

type canaryIndexWriter struct {
	deletedVersions []string
	indexedChunks   map[string][]ChunkDocument
}

func newCanaryIndexWriter() *canaryIndexWriter {
	return &canaryIndexWriter{
		indexedChunks: map[string][]ChunkDocument{},
	}
}

func (w *canaryIndexWriter) IndexChunks(_ context.Context, versionID string, chunks []ChunkDocument) error {
	w.indexedChunks[versionID] = append([]ChunkDocument(nil), chunks...)
	return nil
}

func (w *canaryIndexWriter) DeleteVersion(_ context.Context, versionID string) error {
	w.deletedVersions = append(w.deletedVersions, versionID)
	return nil
}

func (w *canaryIndexWriter) IndexVersion(context.Context, string) error { return nil }

func (w *canaryIndexWriter) WriteEmbeddings(context.Context, string, string, []EmbeddingRecord) error {
	return nil
}

func openCanarySQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := models.MigrateAllSQLite(db); err != nil {
		t.Fatalf("models.MigrateAllSQLite: %v", err)
	}
	return db
}

func upsertCanaryDLPPolicy(t *testing.T, svc *dlp.Service, admin authz.Principal, mode string) {
	t.Helper()
	saved, err := svc.UpsertPolicy(context.Background(), admin, dlp.UpsertInput{
		Enabled:       true,
		Mode:          mode,
		ApplyOnIngest: true,
		BuiltinRules: []dlp.BuiltinRuleConfig{
			{ID: dlp.RuleCNMobile, Enabled: true, Action: dlp.ActionMask},
			{ID: dlp.RuleEmail, Enabled: true, Action: dlp.ActionMask},
			{ID: dlp.RuleCNIDCard, Enabled: true, Action: dlp.ActionMask},
		},
	})
	if err != nil {
		t.Fatalf("UpsertPolicy(mode=%s): %v", mode, err)
	}
	if !saved.Enabled || saved.Mode != mode || !saved.ApplyOnIngest {
		t.Fatalf("unexpected saved DLP policy: %+v", saved)
	}
}

func seedCanaryDocumentRun(t *testing.T, db *gorm.DB, objects *memoryObjects, tenantID, kbID, ownerID, docID, versionID, runID string) models.DocumentVersion {
	t.Helper()
	now := time.Now().UTC()
	sourceKey := fmt.Sprintf("tenants/%s/knowledge-bases/%s/documents/%s/versions/%s/source/contacts.xlsx", tenantID, kbID, docID, versionID)
	sourcePayload := []byte("synthetic-workbook-bytes")
	objects.data[sourceKey] = sourcePayload

	if err := db.Create(&models.Document{
		ID:              docID,
		TenantID:        tenantID,
		KnowledgeBaseID: kbID,
		OwnerID:         ownerID,
		Filename:        "contacts.xlsx",
		MimeType:        sheetMime,
		Status:          StatusStored,
		LatestVersionID: versionID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}).Error; err != nil {
		t.Fatalf("seed document %s: %v", docID, err)
	}
	version := models.DocumentVersion{
		ID:              versionID,
		DocumentID:      docID,
		TenantID:        tenantID,
		KnowledgeBaseID: kbID,
		Version:         1,
		Filename:        "contacts.xlsx",
		MimeType:        sheetMime,
		ContentHash:     hashString(versionID),
		SizeBytes:       int64(len(sourcePayload)),
		SourceObjectKey: sourceKey,
		Status:          StatusStored,
		ACLVersion:      1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(&version).Error; err != nil {
		t.Fatalf("seed version %s: %v", versionID, err)
	}
	if err := db.Create(&models.PipelineRun{
		ID:                runID,
		PipelineType:      PipelineTypeEvidence,
		TenantID:          tenantID,
		KnowledgeBaseID:   kbID,
		DocumentID:        docID,
		DocumentVersionID: versionID,
		RequestID:         "req-" + runID,
		TraceID:           "trace-" + runID,
		IdempotencyKey:    docID + ":" + versionID + ":parse",
		Status:            StatusStored,
		CreatedAt:         now,
		UpdatedAt:         now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline run %s: %v", runID, err)
	}
	for _, stage := range []string{StageParse, StageNormalize, StageChunk, StageEmbed, StageIndex} {
		if err := db.Create(&models.StageRun{
			PipelineRunID:  runID,
			Stage:          stage,
			Status:         StagePending,
			IdempotencyKey: runID + ":" + stage,
			CreatedAt:      now,
			UpdatedAt:      now,
		}).Error; err != nil {
			t.Fatalf("seed stage %s for %s: %v", stage, runID, err)
		}
	}
	return version
}

func buildCanaryStageTask(t *testing.T, db *gorm.DB, tenantID, kbID, docID, versionID, runID, stage string) Task {
	t.Helper()
	key := runID + ":" + stage
	var stageRow models.StageRun
	if err := db.First(&stageRow, "idempotency_key = ?", key).Error; err != nil {
		t.Fatalf("load stage %s: %v", key, err)
	}
	return Task{
		SchemaVersion:     SchemaTask,
		TenantID:          tenantID,
		KnowledgeBaseID:   kbID,
		DocumentID:        docID,
		DocumentVersionID: versionID,
		PipelineRunID:     runID,
		StageRunID:        fmt.Sprint(stageRow.ID),
		IdempotencyKey:    key,
		TaskType:          TypeTask,
		Stage:             stage,
	}
}

func runCanaryStageSucceeded(t *testing.T, worker *PipelineWorker, db *gorm.DB, tenantID, kbID, docID, versionID, runID, stage string) {
	t.Helper()
	task := buildCanaryStageTask(t, db, tenantID, kbID, docID, versionID, runID, stage)
	if err := worker.Process(context.Background(), task); err != nil {
		t.Fatalf("stage %s failed: %v", stage, err)
	}
	var stageRow models.StageRun
	if err := db.First(&stageRow, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
		t.Fatalf("reload stage %s: %v", stage, err)
	}
	if stageRow.Status != StageSucceeded {
		t.Fatalf("stage %s status = %q (error_code=%q, error_message=%q), want %q",
			stage, stageRow.Status, stageRow.ErrorCode, stageRow.ErrorMessage, StageSucceeded)
	}
}

func assertZeroCanaryBytes(t *testing.T, surface string, payload []byte, canaries []string) {
	t.Helper()
	for _, token := range canaries {
		if bytes.Contains(payload, []byte(token)) {
			t.Fatalf("PII CANARY LEAK in %s: found plaintext token %q inside %q", surface, token, string(payload))
		}
	}
}

// TestIngestPipelinePIIZeroLeakCanaryInvariant is a permanent end-to-end
// regression invariant proving that real dlp.NewService enforcement wired into
// PipelineWorker leaves zero plaintext canary PII across every persisted
// ingestion artifact (TableHouse Parquet batches, normalized.json object bytes,
// SQLite chunks/chunk_revisions, SQLite table_assets, and compliance audit logs)
// in MASK mode, and clears materialized batches while persisting zero SQLite
// records on terminal BLOCK mode failure.
func TestIngestPipelinePIIZeroLeakCanaryInvariant(t *testing.T) {
	const (
		tenantID = "tenant-canary"
		kbID     = "kb-canary"
		adminID  = "admin-canary"

		canaryPhone = "13800138000"
		canaryEmail = "canary.leak@bank.example"
		// Valid GB 11643-1999 check digit for prefix 11010119900101123 is '7'
		// (weighted sum 126 % 11 == 5 -> check table "10X98765432"[5] == '7').
		// dlp.NewService strictly validates the checksum so invalid-checksum
		// 18-digit numbers are intentionally not treated as CN ID cards.
		canaryID = "110101199001011237"

		maskedPhone = "138****8000"
		maskedEmail = "ca***@bank.example"
		maskedID    = "1101**********1237"
	)
	canaries := []string{canaryPhone, canaryEmail, canaryID}
	maskedTokens := []string{maskedPhone, maskedEmail, maskedID}

	db := openCanarySQLiteDB(t)
	now := time.Now().UTC()
	if err := db.Create(&models.Tenant{ID: tenantID, Name: "Canary Bank", CreatedAt: now}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if err := db.Create(&models.User{ID: adminID, Email: "secops@canary.internal", DisplayName: "SecOps", CreatedAt: now}).Error; err != nil {
		t.Fatalf("seed admin user: %v", err)
	}
	if err := db.Create(&models.Membership{TenantID: tenantID, UserID: adminID, Role: "admin", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed admin membership: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: kbID, TenantID: tenantID, OwnerID: adminID, Name: "Canary KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed knowledge base: %v", err)
	}

	dlpSvc := dlp.NewService(db, nil)
	admin := authz.Principal{TenantID: tenantID, SubjectID: adminID}

	t.Run("mask_mode_zero_leak_across_all_surfaces", func(t *testing.T) {
		upsertCanaryDLPPolicy(t, dlpSvc, admin, dlp.ModeMask)

		objects := &memoryObjects{data: map[string][]byte{}}
		docID, versionID, runID := "doc-mask-1", "ver-mask-1", "run-mask-1"
		seedCanaryDocumentRun(t, db, objects, tenantID, kbID, adminID, docID, versionID, runID)

		canaryHeader := []string{
			"customer_name",
			"phone_" + canaryPhone,
			"email: " + canaryEmail,
			"id_" + canaryID,
		}
		reader := &canaryDocReader{
			batches: []TableRowBatch{
				{
					Sheet:       "Customers",
					Header:      append([]string(nil), canaryHeader...),
					ColumnTypes: []string{"string", "string", "string", "string"},
					ParsedRows:  2,
					SheetDone:   false,
					Rows: [][]string{
						{"Alice", canaryPhone, canaryEmail, canaryID},
						{"Bob", "tel: " + canaryPhone, "contact " + canaryEmail, "nid: " + canaryID},
					},
				},
				{
					// SheetDone final batch with empty rows and canaries in batch.Header.
					Sheet:       "Customers",
					Header:      append([]string(nil), canaryHeader...),
					ColumnTypes: []string{"string", "string", "string", "string"},
					ParsedRows:  2,
					SheetDone:   true,
					ContentHash: "hash-customers-mask-v1",
					Rows:        nil,
				},
			},
			result: ParseResult{
				Title:         "Customer Directory",
				Language:      "en",
				ParserVersion: "canary-v1",
				TotalRows:     2,
				IndexedRows:   2,
				TotalSheets:   1,
				IndexedSheets: 1,
				StorageMode:   StorageModeFull,
				Sheets: []SheetMeta{
					{
						Name:        "Customers",
						Header:      append([]string(nil), canaryHeader...),
						ColumnCount: 4,
						TotalRows:   2,
						ParsedRows:  2,
						HeaderRow:   1,
						ParseStatus: ParseStatusParsed,
						SourcePath:  "sheet:Customers!A1:D3",
						SampleRows: []string{
							fmt.Sprintf("Alice | %s | %s | %s", canaryPhone, canaryEmail, canaryID),
							fmt.Sprintf("Bob | tel: %s | contact %s | nid: %s", canaryPhone, canaryEmail, canaryID),
						},
					},
				},
				Blocks: []DocumentBlock{
					{
						BlockID:     "blk-prose-1",
						Kind:        "paragraph",
						HeadingPath: "Customer Overview",
						PageNumber:  1,
						SourcePath:  "doc:page:1",
						Text:        fmt.Sprintf("Primary contact Alice has phone %s, email %s, and national ID %s on file.", canaryPhone, canaryEmail, canaryID),
					},
					{
						BlockID:     "blk-table-1",
						Kind:        "table",
						HeadingPath: "Customers",
						PageNumber:  2,
						SourcePath:  "sheet:Customers!A1:D3",
						Text: fmt.Sprintf(
							"customer_name | phone_%s | email: %s | id_%s\nAlice | %s | %s | %s\nBob | tel: %s | contact %s | nid: %s",
							canaryPhone, canaryEmail, canaryID,
							canaryPhone, canaryEmail, canaryID,
							canaryPhone, canaryEmail, canaryID,
						),
						Table: &TableMeta{
							Sheet:       "Customers",
							Header:      append([]string(nil), canaryHeader...),
							RowStart:    2,
							RowEnd:      3,
							ColumnCount: 4,
						},
					},
				},
			},
		}

		materializer := newCanaryMaterializer()
		indexWriter := newCanaryIndexWriter()
		worker := NewPipelineWorker(db, objects, reader, rebuildEmbedder{dimension: 8, model: "test-embed"}, indexWriter, nil, 5*time.Second)
		worker.SetTableMaterializer(materializer)
		worker.SetParseTransport(1024, 5*time.Second)
		worker.SetDLPProcessor(realDLPProcessor{service: dlpSvc})

		// Execute real PipelineWorker stages in order: Parse -> Normalize -> Chunk.
		runCanaryStageSucceeded(t, worker, db, tenantID, kbID, docID, versionID, runID, StageParse)
		runCanaryStageSucceeded(t, worker, db, tenantID, kbID, docID, versionID, runID, StageNormalize)
		runCanaryStageSucceeded(t, worker, db, tenantID, kbID, docID, versionID, runID, StageChunk)

		// Reload version and assert persisted artifact counts.
		var version models.DocumentVersion
		if err := db.First(&version, "id = ?", versionID).Error; err != nil {
			t.Fatalf("reload version: %v", err)
		}
		if version.Status != StatusChunked || version.NormalizedKey == "" {
			t.Fatalf("version after chunk = status:%q normalized_key:%q", version.Status, version.NormalizedKey)
		}

		writtenBatches := materializer.writtenForVersion(versionID)
		if len(writtenBatches) < 2 {
			t.Fatalf("captured WriteBatch count = %d, want >= 2", len(writtenBatches))
		}
		rawNormalized, ok := objects.data[version.NormalizedKey]
		if !ok || len(rawNormalized) == 0 {
			t.Fatalf("normalized.json missing at key %q", version.NormalizedKey)
		}

		var chunks []models.Chunk
		if err := db.Where("document_version_id = ?", versionID).Order("ordinal ASC, id ASC").Find(&chunks).Error; err != nil {
			t.Fatalf("query chunks: %v", err)
		}
		if len(chunks) < 1 {
			t.Fatalf("chunks count = %d, want >= 1", len(chunks))
		}

		var assets []models.TableAsset
		if err := db.Where("document_version_id = ?", versionID).Order("sheet ASC").Find(&assets).Error; err != nil {
			t.Fatalf("query table_assets: %v", err)
		}
		if len(assets) < 1 {
			t.Fatalf("table_assets count = %d, want >= 1", len(assets))
		}
		if assets[0].MaterializeStatus != MaterializeStatusReady {
			t.Fatalf("table_assets[0].MaterializeStatus = %q, want %q", assets[0].MaterializeStatus, MaterializeStatusReady)
		}

		// Surface 1: Every captured TableHouse WriteBatch (Header + every Row cell + full JSON bytes).
		for bIdx, batch := range writtenBatches {
			for cIdx, h := range batch.Header {
				assertZeroCanaryBytes(t, fmt.Sprintf("tablehouse.WriteBatch[%d].Header[%d]", bIdx, cIdx), []byte(h), canaries)
			}
			for rIdx, row := range batch.Rows {
				for cIdx, cell := range row {
					assertZeroCanaryBytes(t, fmt.Sprintf("tablehouse.WriteBatch[%d].Rows[%d][%d]", bIdx, rIdx, cIdx), []byte(cell), canaries)
				}
			}
			batchBytes, err := json.Marshal(batch)
			if err != nil {
				t.Fatalf("marshal batch[%d]: %v", bIdx, err)
			}
			assertZeroCanaryBytes(t, fmt.Sprintf("tablehouse.WriteBatch[%d].json", bIdx), batchBytes, canaries)
			// Positive check: confirm real masking occurred on both batch 1 and empty-rows batch 2 headers.
			headerJoined := strings.Join(batch.Header, " | ")
			for _, masked := range maskedTokens {
				if !strings.Contains(headerJoined, masked) {
					t.Fatalf("WriteBatch[%d].Header missing expected masked token %q: %v", bIdx, masked, batch.Header)
				}
			}
		}
		batch1RowsJoined := strings.Join(writtenBatches[0].Rows[0], " | ")
		for _, masked := range maskedTokens {
			if !strings.Contains(batch1RowsJoined, masked) {
				t.Fatalf("WriteBatch[0].Rows[0] missing expected masked token %q: %v", masked, writtenBatches[0].Rows[0])
			}
		}

		// Surface 2: Raw bytes of normalized.json in object storage.
		assertZeroCanaryBytes(t, "object_store.normalized.json", rawNormalized, canaries)
		for _, masked := range maskedTokens {
			if !bytes.Contains(rawNormalized, []byte(masked)) {
				t.Fatalf("normalized.json missing expected masked token %q: %s", masked, string(rawNormalized))
			}
		}
		var savedNorm NormalizedDocument
		if err := json.Unmarshal(rawNormalized, &savedNorm); err != nil {
			t.Fatalf("unmarshal normalized.json: %v", err)
		}
		if len(savedNorm.Blocks) < 2 || savedNorm.Blocks[1].Table == nil || len(savedNorm.Sheets) < 1 {
			t.Fatalf("unexpected decoded normalized document shape: blocks=%d sheets=%d", len(savedNorm.Blocks), len(savedNorm.Sheets))
		}
		for _, surface := range []struct {
			name string
			text string
		}{
			{"normalized.Blocks[0].Text", savedNorm.Blocks[0].Text},
			{"normalized.Blocks[1].Text", savedNorm.Blocks[1].Text},
			{"normalized.Blocks[1].Table.Header", strings.Join(savedNorm.Blocks[1].Table.Header, " | ")},
			{"normalized.Sheets[0].Header", strings.Join(savedNorm.Sheets[0].Header, " | ")},
			{"normalized.Sheets[0].SampleRows", strings.Join(savedNorm.Sheets[0].SampleRows, "\n")},
		} {
			for _, masked := range maskedTokens {
				if !strings.Contains(surface.text, masked) {
					t.Fatalf("%s missing expected masked token %q: %q", surface.name, masked, surface.text)
				}
			}
		}

		// Surface 3: Every chunks.content row in SQLite (+ chunk_revisions + search index handoff).
		var allChunkContent strings.Builder
		chunkIDs := make([]string, 0, len(chunks))
		sawMaskedProseChunk := false
		sawMaskedTableChunk := false
		for _, ch := range chunks {
			chunkIDs = append(chunkIDs, ch.ID)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.chunks[%s].content", ch.ID), []byte(ch.Content), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.chunks[%s].heading_path", ch.ID), []byte(ch.HeadingPath), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.chunks[%s].source_path", ch.ID), []byte(ch.SourcePath), canaries)
			if strings.Contains(ch.Content, "Primary contact Alice") &&
				strings.Contains(ch.Content, maskedPhone) &&
				strings.Contains(ch.Content, maskedEmail) &&
				strings.Contains(ch.Content, maskedID) {
				sawMaskedProseChunk = true
			}
			if strings.Contains(ch.Content, "customer_name") &&
				strings.Contains(ch.Content, maskedPhone) &&
				strings.Contains(ch.Content, maskedEmail) &&
				strings.Contains(ch.Content, maskedID) {
				sawMaskedTableChunk = true
			}
			allChunkContent.WriteString(ch.Content)
			allChunkContent.WriteByte('\n')
		}
		if !sawMaskedProseChunk {
			t.Fatalf("sqlite.chunks missing masked prose chunk; got %d chunks", len(chunks))
		}
		if !sawMaskedTableChunk {
			t.Fatalf("sqlite.chunks missing masked table chunk; got %d chunks", len(chunks))
		}
		for _, masked := range maskedTokens {
			if !strings.Contains(allChunkContent.String(), masked) {
				t.Fatalf("sqlite.chunks.content missing expected masked token %q", masked)
			}
		}
		var revisions []models.ChunkRevision
		if err := db.Where("chunk_id IN ?", chunkIDs).Find(&revisions).Error; err != nil {
			t.Fatalf("query chunk_revisions: %v", err)
		}
		if len(revisions) == 0 {
			t.Fatalf("expected non-empty chunk_revisions rows for %d chunks", len(chunkIDs))
		}
		for _, rev := range revisions {
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.chunk_revisions[%s].content", rev.ID), []byte(rev.Content), canaries)
		}
		indexedForVersion := indexWriter.indexedChunks[versionID]
		if len(indexedForVersion) == 0 {
			t.Fatalf("expected non-empty indexWriter.indexedChunks for version %s", versionID)
		}
		for idx, indexed := range indexedForVersion {
			assertZeroCanaryBytes(t, fmt.Sprintf("index_writer.ChunkDocument[%d].Content", idx), []byte(indexed.Content), canaries)
		}

		// Surface 4: Every table_assets column (header, columns, sample_rows + metadata) in SQLite.
		for _, asset := range assets {
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.table_assets[%s].header", asset.ID), []byte(asset.Header), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.table_assets[%s].columns", asset.ID), []byte(asset.Columns), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.table_assets[%s].sample_rows", asset.ID), []byte(asset.SampleRows), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.table_assets[%s].stats", asset.ID), []byte(asset.Stats), canaries)
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.table_assets[%s].schema_json", asset.ID), []byte(asset.SchemaJSON), canaries)
			for _, masked := range maskedTokens {
				if !strings.Contains(asset.Header, masked) {
					t.Fatalf("table_assets[%s].header missing masked token %q: %s", asset.ID, masked, asset.Header)
				}
				if !strings.Contains(asset.Columns, masked) {
					t.Fatalf("table_assets[%s].columns missing masked token %q: %s", asset.ID, masked, asset.Columns)
				}
				if !strings.Contains(asset.SampleRows, masked) {
					t.Fatalf("table_assets[%s].sample_rows missing masked token %q: %s", asset.ID, masked, asset.SampleRows)
				}
			}
		}

		// Defense-in-depth: compliance audit_logs emitted by real dlp.Service must be metadata-only.
		var auditLogs []models.AuditLog
		if err := db.Where("tenant_id = ? AND action = ?", tenantID, "dlp_masked").Find(&auditLogs).Error; err != nil {
			t.Fatalf("query audit_logs: %v", err)
		}
		if len(auditLogs) == 0 {
			t.Fatalf("expected dlp_masked audit log rows from real dlp.Service")
		}
		for _, logRow := range auditLogs {
			assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.audit_logs[%d].reason", logRow.ID), []byte(logRow.Reason), canaries)
		}
	})

	t.Run("block_mode_clears_tablehouse_and_persists_nothing", func(t *testing.T) {
		// Switch the active tenant policy on the SAME real dlp.Service from mask -> block.
		upsertCanaryDLPPolicy(t, dlpSvc, admin, dlp.ModeBlock)

		cases := []struct {
			name      string
			docID     string
			versionID string
			runID     string
			batch2    TableRowBatch
		}{
			{
				name:      "batch2_header_canary_after_clean_batch1",
				docID:     "doc-block-hdr",
				versionID: "ver-block-hdr",
				runID:     "run-block-hdr",
				batch2: TableRowBatch{
					Sheet:       "Customers",
					Header:      []string{"customer_name", "phone_" + canaryPhone},
					ColumnTypes: []string{"string", "string"},
					ParsedRows:  1,
					SheetDone:   true,
					Rows:        nil,
				},
			},
			{
				name:      "batch2_rows_canary_after_clean_batch1",
				docID:     "doc-block-rows",
				versionID: "ver-block-rows",
				runID:     "run-block-rows",
				batch2: TableRowBatch{
					Sheet:       "Customers",
					Header:      []string{"customer_name", "notes"},
					ColumnTypes: []string{"string", "string"},
					ParsedRows:  2,
					SheetDone:   true,
					Rows: [][]string{
						{"Bob", fmt.Sprintf("email %s id %s", canaryEmail, canaryID)},
					},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				objects := &memoryObjects{data: map[string][]byte{}}
				version := seedCanaryDocumentRun(t, db, objects, tenantID, kbID, adminID, tc.docID, tc.versionID, tc.runID)

				reader := &canaryDocReader{
					batches: []TableRowBatch{
						{
							// Batch 1 is completely clean and gets materialized to TableHouse.
							Sheet:       "Customers",
							Header:      []string{"customer_name", "notes"},
							ColumnTypes: []string{"string", "string"},
							ParsedRows:  1,
							SheetDone:   false,
							Rows:        [][]string{{"Alice", "verified-clean-record"}},
						},
						tc.batch2,
					},
					result: ParseResult{
						Title:         "Blocked Workbook",
						ParserVersion: "canary-v1",
						Blocks:        []DocumentBlock{{Kind: "paragraph", Text: "unreachable after stream block"}},
					},
				}

				materializer := newCanaryMaterializer()
				indexWriter := newCanaryIndexWriter()
				worker := NewPipelineWorker(db, objects, reader, rebuildEmbedder{dimension: 8, model: "test-embed"}, indexWriter, nil, 5*time.Second)
				worker.SetTableMaterializer(materializer)
				worker.SetParseTransport(1024, 5*time.Second)
				worker.SetDLPProcessor(realDLPProcessor{service: dlpSvc})

				task := buildCanaryStageTask(t, db, tenantID, kbID, tc.docID, tc.versionID, tc.runID, StageParse)
				if err := worker.Process(context.Background(), task); err != nil {
					t.Fatalf("terminal DLP block must settle without returning retryable error, got %v", err)
				}

				// Pipeline stage, run, document version, and task inbox must settle terminally with CodeDLPBlocked.
				var stageRow models.StageRun
				if err := db.First(&stageRow, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
					t.Fatalf("load parse stage_run: %v", err)
				}
				if stageRow.Status != StageFailed || stageRow.ErrorCode != apperror.CodeDLPBlocked {
					t.Fatalf("stage_run = status:%q error_code:%q, want failed/%q", stageRow.Status, stageRow.ErrorCode, apperror.CodeDLPBlocked)
				}

				var runRow models.PipelineRun
				if err := db.First(&runRow, "id = ?", tc.runID).Error; err != nil {
					t.Fatalf("load pipeline_run: %v", err)
				}
				if runRow.Status != StatusFailed || runRow.ErrorCode != apperror.CodeDLPBlocked {
					t.Fatalf("pipeline_run = status:%q error_code:%q, want failed/%q", runRow.Status, runRow.ErrorCode, apperror.CodeDLPBlocked)
				}

				var verRow models.DocumentVersion
				if err := db.First(&verRow, "id = ?", tc.versionID).Error; err != nil {
					t.Fatalf("load document_version: %v", err)
				}
				if verRow.Status != StatusFailed || verRow.ErrorCode != apperror.CodeDLPBlocked {
					t.Fatalf("document_version = status:%q error_code:%q, want failed/%q", verRow.Status, verRow.ErrorCode, apperror.CodeDLPBlocked)
				}

				var inboxRow models.TaskInbox
				if err := db.First(&inboxRow, "idempotency_key = ?", task.IdempotencyKey).Error; err != nil {
					t.Fatalf("load task_inbox: %v", err)
				}
				if inboxRow.Status != inboxFailed {
					t.Fatalf("task_inbox.Status = %q, want %q", inboxRow.Status, inboxFailed)
				}

				// Batch 1 was materialized before batch 2 triggered block; batch 2 must never reach WriteBatch.
				writtenBatches := materializer.writtenForVersion(tc.versionID)
				if len(writtenBatches) != 1 {
					t.Fatalf("WriteBatch calls = %d, want 1 (only clean batch 1)", len(writtenBatches))
				}
				batch1Bytes, err := json.Marshal(writtenBatches[0])
				if err != nil {
					t.Fatalf("marshal batch 1: %v", err)
				}
				assertZeroCanaryBytes(t, "blocked.tablehouse.batch1", batch1Bytes, canaries)

				// ClearVersion must have been invoked BOTH initially and AFTER batch 1 was written -> zero orphaned Parquet.
				if got := materializer.clearCountForVersion(tc.versionID); got != 2 {
					t.Fatalf("ClearVersion calls for %s = %d, want 2 (parse-start clear + post-block cleanup)", tc.versionID, got)
				}
				wantEvents := []string{"clear:" + tc.versionID, "write:" + tc.versionID + ":Customers", "clear:" + tc.versionID}
				if len(materializer.events) != len(wantEvents) {
					t.Fatalf("materializer events = %v, want %v", materializer.events, wantEvents)
				}
				for i := range wantEvents {
					if materializer.events[i] != wantEvents[i] {
						t.Fatalf("materializer events[%d] = %q, want %q (all=%v)", i, materializer.events[i], wantEvents[i], materializer.events)
					}
				}
				if remaining := len(materializer.activeByVersion[tc.versionID]); remaining != 0 {
					t.Fatalf("orphaned Parquet batches remaining for %s = %d, want 0", tc.versionID, remaining)
				}

				// No normalized.json persisted for the blocked version.
				if _, exists := objects.data[normalizedKeyFor(version)]; exists {
					t.Fatalf("normalized.json must not exist for blocked version %s", tc.versionID)
				}

				// Zero table_assets and zero chunks exist in SQLite for the blocked version.
				var assetCount int64
				if err := db.Model(&models.TableAsset{}).Where("document_version_id = ?", tc.versionID).Count(&assetCount).Error; err != nil {
					t.Fatalf("count table_assets: %v", err)
				}
				if assetCount != 0 {
					t.Fatalf("table_assets count for blocked version %s = %d, want 0", tc.versionID, assetCount)
				}

				var chunkCount int64
				if err := db.Model(&models.Chunk{}).Where("document_version_id = ?", tc.versionID).Count(&chunkCount).Error; err != nil {
					t.Fatalf("count chunks: %v", err)
				}
				if chunkCount != 0 {
					t.Fatalf("chunks count for blocked version %s = %d, want 0", tc.versionID, chunkCount)
				}

				// Audit log records dlp_blocked with zero plaintext PII canaries.
				var blockLogs []models.AuditLog
				if err := db.Where("tenant_id = ? AND action = ? AND resource_id = ?", tenantID, "dlp_blocked", tc.docID).Find(&blockLogs).Error; err != nil {
					t.Fatalf("query dlp_blocked audit logs: %v", err)
				}
				if len(blockLogs) == 0 {
					t.Fatalf("expected dlp_blocked audit log for %s", tc.docID)
				}
				for _, logRow := range blockLogs {
					assertZeroCanaryBytes(t, fmt.Sprintf("sqlite.audit_logs[%d].reason", logRow.ID), []byte(logRow.Reason), canaries)
				}
			})
		}

		t.Run("normalize_canary_clears_prior_materialized_tablehouse", func(t *testing.T) {
			objects := &memoryObjects{data: map[string][]byte{}}
			docID, versionID, runID := "doc-block-norm", "ver-block-norm", "run-block-norm"
			seedCanaryDocumentRun(t, db, objects, tenantID, kbID, adminID, docID, versionID, runID)

			reader := &canaryDocReader{
				batches: []TableRowBatch{
					{
						// Clean streamed table batch materializes successfully during StageParse.
						Sheet:       "Customers",
						Header:      []string{"customer_name", "tier"},
						ColumnTypes: []string{"string", "string"},
						ParsedRows:  1,
						SheetDone:   true,
						ContentHash: "hash-clean-parse-v1",
						Rows:        [][]string{{"Alice", "gold"}},
					},
				},
				result: ParseResult{
					Title:         "Clean Table With Sensitive Prose",
					ParserVersion: "canary-v1",
					Sheets: []SheetMeta{
						{
							Name:        "Customers",
							Header:      []string{"customer_name", "tier"},
							ColumnCount: 2,
							TotalRows:   1,
							ParsedRows:  1,
							SampleRows:  []string{"Alice | gold"},
						},
					},
					Blocks: []DocumentBlock{
						{
							BlockID: "blk-prose-block",
							Kind:    "paragraph",
							Text:    fmt.Sprintf("Confidential dossier for national ID %s.", canaryID),
						},
						{
							BlockID: "blk-table-clean",
							Kind:    "table",
							Text:    "customer_name | tier\nAlice | gold",
							Table:   &TableMeta{Sheet: "Customers", Header: []string{"customer_name", "tier"}, RowStart: 2, RowEnd: 2, ColumnCount: 2},
						},
					},
				},
			}

			materializer := newCanaryMaterializer()
			indexWriter := newCanaryIndexWriter()
			worker := NewPipelineWorker(db, objects, reader, rebuildEmbedder{dimension: 8, model: "test-embed"}, indexWriter, nil, 5*time.Second)
			worker.SetTableMaterializer(materializer)
			worker.SetParseTransport(1024, 5*time.Second)
			worker.SetDLPProcessor(realDLPProcessor{service: dlpSvc})

			runCanaryStageSucceeded(t, worker, db, tenantID, kbID, docID, versionID, runID, StageParse)
			if len(materializer.activeByVersion[versionID]) != 1 {
				t.Fatalf("expected 1 materialized batch after clean StageParse, got %d", len(materializer.activeByVersion[versionID]))
			}

			normTask := buildCanaryStageTask(t, db, tenantID, kbID, docID, versionID, runID, StageNormalize)
			if err := worker.Process(context.Background(), normTask); err != nil {
				t.Fatalf("terminal StageNormalize DLP block must settle without retryable error, got %v", err)
			}

			var stageRow models.StageRun
			if err := db.First(&stageRow, "idempotency_key = ?", normTask.IdempotencyKey).Error; err != nil {
				t.Fatalf("load normalize stage_run: %v", err)
			}
			if stageRow.Status != StageFailed || stageRow.ErrorCode != apperror.CodeDLPBlocked {
				t.Fatalf("normalize stage_run = status:%q error_code:%q, want failed/%q", stageRow.Status, stageRow.ErrorCode, apperror.CodeDLPBlocked)
			}
			if got := materializer.clearCountForVersion(versionID); got != 2 {
				t.Fatalf("ClearVersion calls for %s = %d, want 2 (parse-start + normalize block cleanup)", versionID, got)
			}
			if remaining := len(materializer.activeByVersion[versionID]); remaining != 0 {
				t.Fatalf("orphaned Parquet batches remaining for %s = %d, want 0", versionID, remaining)
			}

			var assetCount, chunkCount int64
			if err := db.Model(&models.TableAsset{}).Where("document_version_id = ?", versionID).Count(&assetCount).Error; err != nil {
				t.Fatalf("count table_assets: %v", err)
			}
			if err := db.Model(&models.Chunk{}).Where("document_version_id = ?", versionID).Count(&chunkCount).Error; err != nil {
				t.Fatalf("count chunks: %v", err)
			}
			if assetCount != 0 || chunkCount != 0 {
				t.Fatalf("blocked normalize version persisted assets=%d chunks=%d, want 0/0", assetCount, chunkCount)
			}
			var blockedAudits []models.AuditLog
			if err := db.Where("tenant_id = ? AND action = ?", tenantID, "dlp_blocked").Find(&blockedAudits).Error; err != nil {
				t.Fatalf("query dlp_blocked audit_logs: %v", err)
			}
			if len(blockedAudits) == 0 {
				t.Fatalf("expected dlp_blocked audit log on StageNormalize DLP block")
			}
			for _, row := range blockedAudits {
				assertZeroCanaryBytes(t, "audit_logs.dlp_blocked.reason", []byte(row.Reason), canaries)
			}
		})
	})
}
