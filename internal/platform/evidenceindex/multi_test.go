package evidenceindex

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Compile-time check that *search.OpenSearchSearcher satisfies ExternalSearchSink.
var _ ExternalSearchSink = (*search.OpenSearchSearcher)(nil)

type spyExternalSink struct {
	indexed   [][]search.IndexableChunk
	deleted   [][2]string
	indexErr  error
	deleteErr error
}

func (s *spyExternalSink) IndexChunks(_ context.Context, chunks []search.IndexableChunk) error {
	if s.indexErr != nil {
		return s.indexErr
	}
	copied := make([]search.IndexableChunk, len(chunks))
	copy(copied, chunks)
	s.indexed = append(s.indexed, copied)
	return nil
}

func (s *spyExternalSink) DeleteDocumentVersion(_ context.Context, tenantID, versionID string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleted = append(s.deleted, [2]string{tenantID, versionID})
	return nil
}

func openFullMultiDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+filepath.Join(t.TempDir(), "multi.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, closeErr := db.DB(); closeErr == nil {
			_ = sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&models.Document{}, &models.DocumentVersion{}, &models.Chunk{}, &models.Folder{}, &models.DocumentTag{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	if err := db.Exec(`CREATE TABLE document_source_acls (
		tenant_id TEXT NOT NULL,
		knowledge_base_id TEXT NOT NULL,
		document_id TEXT NOT NULL,
		principal_type TEXT NOT NULL,
		principal_id TEXT NOT NULL
	)`).Error; err != nil {
		t.Fatalf("create document_source_acls: %v", err)
	}
	return db
}

func seedMultiVersion(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now()
	if err := db.Create(&models.Folder{
		ID: "fld-1", TenantID: "t1", KnowledgeBaseID: "kb-1", Name: "Eng", Path: "/fld-root/fld-1/", Depth: 2, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create folder: %v", err)
	}
	if err := db.Create(&models.Document{
		ID: "doc-1", TenantID: "t1", KnowledgeBaseID: "kb-1", OwnerID: "u1", Filename: "spec.md", MimeType: "text/markdown",
		Status: status.EvidenceReady, LatestVersionID: "ver-1", FolderID: "fld-1", SourceACLEnforced: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create document: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-1", TenantID: "t1", KnowledgeBaseID: "kb-1", Version: 1,
		ContentHash: "h1", SizeBytes: 128, SourceObjectKey: "obj/1", Status: ports.StatusEmbedded, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create version: %v", err)
	}
	if err := db.Create(&models.DocumentTag{
		TenantID: "t1", KnowledgeBaseID: "kb-1", DocumentID: "doc-1", TagID: "tag-sec", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create tag: %v", err)
	}
	if err := db.Exec(`INSERT INTO document_source_acls VALUES ('t1', 'kb-1', 'doc-1', 'user', 'u1'), ('t1', 'kb-1', 'doc-1', 'group', 'g-sec')`).Error; err != nil {
		t.Fatalf("insert source acls: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "child-1", TenantID: "t1", KnowledgeBaseID: "kb-1", DocumentVersionID: "ver-1", ParentID: "parent-1",
		Ordinal: 1, Content: "secret spec", ContentHash: "ch1", HeadingPath: "H1", PageNumber: 1, SourcePath: "spec.md",
		Status: ports.StatusEmbedded, CurrentRevision: 2, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create child chunk: %v", err)
	}
}

func TestMultiWriterIndexChunksAndPublish(t *testing.T) {
	db := openFullMultiDB(t)
	seedMultiVersion(t, db)
	sink := &spyExternalSink{}
	mw := NewMultiWriter(New(db), sink)
	ctx := tenantdb.WithTenant(context.Background(), "t1")

	// IndexChunks skips parent chunks and enriches child chunks with folder/tag/ACL/revision metadata.
	err := mw.IndexChunks(ctx, "ver-1", []ports.ChunkDocument{
		{ID: "parent-1", ParentID: "", Ordinal: 0, Content: "parent", Status: status.Parent},
		{ID: "child-1", ParentID: "parent-1", Ordinal: 1, Content: "secret spec", ContentHash: "ch1", HeadingPath: "H1", PageNumber: 1, SourcePath: "spec.md", Status: status.Chunked},
	})
	if err != nil {
		t.Fatalf("IndexChunks: %v", err)
	}
	if len(sink.indexed) != 1 || len(sink.indexed[0]) != 1 {
		t.Fatalf("expected 1 enriched child chunk, got %+v", sink.indexed)
	}
	got := sink.indexed[0][0]
	if got.ChunkID != "child-1" || got.ChunkRevision != 2 || got.TenantID != "t1" || got.KnowledgeBaseID != "kb-1" || got.DocumentID != "doc-1" {
		t.Fatalf("unexpected chunk identity: %+v", got)
	}
	if got.FolderID != "fld-1" || got.FolderPath != "/fld-root/fld-1/" || !got.SourceACLEnforced {
		t.Fatalf("unexpected folder/acl metadata: %+v", got)
	}
	if !reflect.DeepEqual(got.TagIDs, []string{"tag-sec"}) {
		t.Fatalf("unexpected tags: %v", got.TagIDs)
	}
	if !reflect.DeepEqual(got.AllowedPrincipals, []string{"group:g-sec", "user:u1"}) {
		t.Fatalf("unexpected allowed principals: %v", got.AllowedPrincipals)
	}
	if got.Status != status.Chunked {
		t.Fatalf("expected CHUNKED status before publish, got %q", got.Status)
	}

	// IndexVersion promotes embedded child chunks to EVIDENCE_READY after Postgres succeeds.
	if err := mw.IndexVersion(ctx, "ver-1"); err != nil {
		t.Fatalf("IndexVersion: %v", err)
	}
	if len(sink.indexed) != 2 || len(sink.indexed[1]) != 1 {
		t.Fatalf("expected publish batch, got %+v", sink.indexed)
	}
	if sink.indexed[1][0].Status != status.EvidenceReady {
		t.Fatalf("published status = %q, want EVIDENCE_READY", sink.indexed[1][0].Status)
	}

	// Postgres IndexVersion failure must prevent external forwarding.
	if err := mw.IndexVersion(ctx, "missing-ver"); err == nil || !strings.Contains(err.Error(), "no embedded chunks") {
		t.Fatalf("missing version error = %v", err)
	}
	if len(sink.indexed) != 2 {
		t.Fatalf("failed postgres IndexVersion must not call external sink")
	}
}

func TestMultiWriterDeleteVersionAndNilExternalNoOp(t *testing.T) {
	db := openFullMultiDB(t)
	seedMultiVersion(t, db)
	sink := &spyExternalSink{}
	mw := NewMultiWriter(New(db), sink)

	// 1. Resolve tenant from DB when context has no tenant.
	if err := mw.DeleteVersion(context.Background(), "ver-1"); err != nil {
		t.Fatalf("DeleteVersion via DB lookup: %v", err)
	}
	if len(sink.deleted) != 1 || sink.deleted[0] != [2]string{"t1", "ver-1"} {
		t.Fatalf("deleted = %+v", sink.deleted)
	}

	// 2. Resolve tenant from context even after DB row is purged.
	ctx := tenantdb.WithTenant(context.Background(), "t-purged")
	if err := mw.DeleteVersion(ctx, "ver-already-purged"); err != nil {
		t.Fatalf("DeleteVersion via context: %v", err)
	}
	if len(sink.deleted) != 2 || sink.deleted[1] != [2]string{"t-purged", "ver-already-purged"} {
		t.Fatalf("deleted = %+v", sink.deleted)
	}

	// 3. Fail closed when tenant cannot be resolved from context or DB.
	if err := mw.DeleteVersion(context.Background(), "ver-unknown"); err == nil {
		t.Fatal("delete without resolvable tenant must error")
	}

	// 4. Nil external sink behaves cleanly as pure Postgres writer.
	pgOnly := NewMultiWriter(New(db), nil)
	if err := pgOnly.IndexChunks(context.Background(), "ver-1", []ports.ChunkDocument{{ID: "child-1", ParentID: "parent-1"}}); err != nil {
		t.Fatalf("nil external IndexChunks: %v", err)
	}
	if err := pgOnly.IndexVersion(context.Background(), "ver-1"); err != nil {
		t.Fatalf("nil external IndexVersion: %v", err)
	}
	if err := pgOnly.DeleteVersion(context.Background(), "ver-1"); err != nil {
		t.Fatalf("nil external DeleteVersion: %v", err)
	}

	// 5. External sink errors propagate cleanly.
	sink.indexErr = errors.New("opensearch down")
	if err := mw.IndexChunks(tenantdb.WithTenant(context.Background(), "t1"), "ver-1", []ports.ChunkDocument{{ID: "child-1", ParentID: "parent-1"}}); err == nil || !strings.Contains(err.Error(), "opensearch down") {
		t.Fatalf("expected external index error, got %v", err)
	}

	// 6. Parent-only batch does not invoke external sink.
	sink.indexErr = nil
	prevCalls := len(sink.indexed)
	if err := mw.IndexChunks(tenantdb.WithTenant(context.Background(), "t1"), "ver-1", []ports.ChunkDocument{
		{ID: "parent-only", ParentID: "", Status: status.Parent},
	}); err != nil {
		t.Fatalf("parent-only IndexChunks: %v", err)
	}
	if len(sink.indexed) != prevCalls {
		t.Fatalf("parent-only batch must not invoke external sink")
	}

	// 7. Embedding delegation guards nil postgres writer cleanly and forwards to non-nil writer.
	nilPG := NewMultiWriter(nil, sink)
	if err := nilPG.WriteEmbeddings(context.Background(), "ver-1", "m", nil); err == nil {
		t.Fatal("nil pg WriteEmbeddings must error")
	}
	if err := nilPG.WriteChunkEmbeddingsTx(nil, "m", nil); err == nil {
		t.Fatal("nil pg WriteChunkEmbeddingsTx must error")
	}
	if err := nilPG.WriteVariants(context.Background(), "m", nil); err == nil {
		t.Fatal("nil pg WriteVariants must error")
	}
	if err := mw.WriteEmbeddings(context.Background(), "ver-1", "m", nil); err == nil || !strings.Contains(err.Error(), "no records") {
		t.Fatalf("WriteEmbeddings delegation error = %v", err)
	}
	if err := mw.WriteVariants(context.Background(), "m", nil); err != nil {
		t.Fatalf("WriteVariants empty no-op delegation = %v", err)
	}
}

func TestMultiWriterIndexVersionDeletesSupersededVersions(t *testing.T) {
	db := openFullMultiDB(t)
	seedMultiVersion(t, db)
	now := time.Now()
	// Add a newer version ver-2 for the same doc-1.
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-2", DocumentID: "doc-1", TenantID: "t1", KnowledgeBaseID: "kb-1", Version: 2,
		ContentHash: "h2", SizeBytes: 256, SourceObjectKey: "obj/2", Status: ports.StatusEmbedded, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create ver-2: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "child-2", TenantID: "t1", KnowledgeBaseID: "kb-1", DocumentVersionID: "ver-2", ParentID: "parent-2",
		Ordinal: 1, Content: "updated spec v2", ContentHash: "ch2", HeadingPath: "H1", PageNumber: 1, SourcePath: "spec.md",
		Status: ports.StatusEmbedded, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create child-2: %v", err)
	}

	sink := &spyExternalSink{}
	mw := NewMultiWriter(New(db), sink)
	ctx := tenantdb.WithTenant(context.Background(), "t1")

	// IndexChunks during CHUNK stage must NOT delete the old live version ver-1 yet.
	if err := mw.IndexChunks(ctx, "ver-2", []ports.ChunkDocument{
		{ID: "child-2", ParentID: "parent-2", Ordinal: 1, Content: "updated spec v2", Status: status.Chunked},
	}); err != nil {
		t.Fatalf("IndexChunks ver-2: %v", err)
	}
	if len(sink.deleted) != 0 {
		t.Fatalf("IndexChunks must not delete superseded versions prematurely, got %+v", sink.deleted)
	}

	// While doc-1 still points at ver-1 (e.g. a concurrent rollback won), a stale
	// IndexVersion(ver-2) must be a no-op and never delete the active ver-1.
	if err := mw.IndexVersion(ctx, "ver-2"); err != nil {
		t.Fatalf("stale IndexVersion ver-2: %v", err)
	}
	if len(sink.indexed) != 1 || len(sink.deleted) != 0 {
		t.Fatalf("stale IndexVersion must not publish or delete active ver-1: indexed=%d deleted=%+v", len(sink.indexed), sink.deleted)
	}

	// Once StageIndex atomically flips documents.latest_version_id to ver-2,
	// IndexVersion must publish ver-2 and then delete superseded ver-1.
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-1").Update("latest_version_id", "ver-2").Error; err != nil {
		t.Fatalf("cut over latest_version_id to ver-2: %v", err)
	}
	if err := mw.IndexVersion(ctx, "ver-2"); err != nil {
		t.Fatalf("IndexVersion ver-2: %v", err)
	}
	if len(sink.indexed) != 2 || sink.indexed[1][0].DocumentVersionID != "ver-2" || sink.indexed[1][0].Status != status.EvidenceReady {
		t.Fatalf("expected ver-2 published chunks, got %+v", sink.indexed)
	}
	if len(sink.deleted) != 1 || sink.deleted[0] != [2]string{"t1", "ver-1"} {
		t.Fatalf("expected superseded ver-1 to be deleted from external index, got %+v", sink.deleted)
	}
}

func TestMultiWriterIndexVersionIdempotentReplayAndCachesHasTable(t *testing.T) {
	db := openFullMultiDB(t)
	seedMultiVersion(t, db)
	// Simulate crash replay after Postgres already promoted chunks to EVIDENCE_READY.
	if err := db.Model(&models.Chunk{}).Where("document_version_id = ?", "ver-1").
		Update("status", status.EvidenceReady).Error; err != nil {
		t.Fatalf("promote chunks: %v", err)
	}

	sink := &spyExternalSink{}
	mw := NewMultiWriter(New(db), sink)
	ctx := tenantdb.WithTenant(context.Background(), "t1")

	if err := mw.IndexVersion(ctx, "ver-1"); err != nil {
		t.Fatalf("first IndexVersion replay: %v", err)
	}
	// Verify HasTable results were cached after the first call.
	mw.tableMu.RLock()
	cachedCount := len(mw.tableCache)
	mw.tableMu.RUnlock()
	if cachedCount < 4 {
		t.Fatalf("expected cached HasTable entries, got %d", cachedCount)
	}

	schemaQueries := 0
	const cbName = "test:count_schema_queries"
	if err := db.Callback().Raw().Before("gorm:raw").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "sqlite_master") {
			schemaQueries++
		}
	}); err != nil {
		t.Fatalf("register raw callback: %v", err)
	}
	defer func() { _ = db.Callback().Raw().Remove(cbName) }()

	if err := mw.IndexVersion(ctx, "ver-1"); err != nil {
		t.Fatalf("second IndexVersion replay: %v", err)
	}
	if schemaQueries != 0 {
		t.Fatalf("expected 0 HasTable catalog queries after warm cache, got %d", schemaQueries)
	}
	if len(sink.indexed) != 2 {
		t.Fatalf("expected both IndexVersion replays to mirror chunks, got %d batches", len(sink.indexed))
	}
}

type spyPrefixSink struct {
	spyExternalSink
	prefixCalls [][4]string
	prefixErr   error
}

func (s *spyPrefixSink) UpdateFolderPathPrefix(_ context.Context, tenantID, kbID, oldPrefix, newPrefix string) error {
	s.prefixCalls = append(s.prefixCalls, [4]string{tenantID, kbID, oldPrefix, newPrefix})
	return s.prefixErr
}

func TestMultiWriterMaintenanceDBUnscopedFallbackAndUpdateFolderPathPrefix(t *testing.T) {
	// Use two separate SQLite DBs: appDB has the chunks/metadata, maintDB has
	// the document_versions row so unscoped tenant resolution proves it queries
	// maintDB() instead of pg.db when ctx omits tenant.
	appDB := openFullMultiDB(t)
	seedMultiVersion(t, appDB)

	maintDB := openFullMultiDB(t)
	seedMultiVersion(t, maintDB)
	// Track whether maintDB was queried when ctx has no tenant.
	maintQueries := 0
	if err := maintDB.Callback().Query().Before("gorm:query").Register("test:count_maint_queries", func(tx *gorm.DB) {
		maintQueries++
	}); err != nil {
		t.Fatalf("register maint callback: %v", err)
	}

	sink := &spyPrefixSink{}
	mw := NewMultiWriter(New(appDB), sink)
	mw.SetMaintenanceDB(maintDB)

	// 1. DeleteVersion without tenant in ctx resolves tenant via maintDB().
	if err := mw.DeleteVersion(context.Background(), "ver-1"); err != nil {
		t.Fatalf("DeleteVersion via maintDB: %v", err)
	}
	if maintQueries == 0 {
		t.Fatal("expected resolveTenantID to query maintenanceDB when ctx has no tenant")
	}
	if len(sink.deleted) != 1 || sink.deleted[0] != [2]string{"t1", "ver-1"} {
		t.Fatalf("deleted = %+v", sink.deleted)
	}

	// 2. IndexVersion without tenant in ctx resolves tenant via maintDB() and passes
	//    resolved tenantCtx to pg.IndexVersion.
	beforeMaint := maintQueries
	if err := mw.IndexVersion(context.Background(), "ver-1"); err != nil {
		t.Fatalf("IndexVersion via maintDB: %v", err)
	}
	if maintQueries <= beforeMaint {
		t.Fatal("expected IndexVersion without tenant ctx to resolve tenant via maintenanceDB")
	}

	// 3. UpdateFolderPathPrefix forwards to external sink supporting folderPathUpdater.
	if err := mw.UpdateFolderPathPrefix(context.Background(), "t1", "kb-1", "/a/", "/b/a/"); err != nil {
		t.Fatalf("UpdateFolderPathPrefix: %v", err)
	}
	if len(sink.prefixCalls) != 1 || sink.prefixCalls[0] != [4]string{"t1", "kb-1", "/a/", "/b/a/"} {
		t.Fatalf("prefixCalls = %+v", sink.prefixCalls)
	}

	// 4. External sink without folderPathUpdater returns an error so callers fall back.
	mwBasic := NewMultiWriter(New(appDB), &spyExternalSink{})
	if err := mwBasic.UpdateFolderPathPrefix(context.Background(), "t1", "kb-1", "/a/", "/b/a/"); err == nil {
		t.Fatal("expected error when external sink does not implement UpdateFolderPathPrefix")
	}

	// 5. Nil external sink returns nil (Postgres-only no-op).
	mwPGOnly := NewMultiWriter(New(appDB), nil)
	if err := mwPGOnly.UpdateFolderPathPrefix(context.Background(), "t1", "kb-1", "/a/", "/b/a/"); err != nil {
		t.Fatalf("Postgres-only MultiWriter.UpdateFolderPathPrefix = %v, want nil", err)
	}

	// 6. loadVersionMetadata batches >500 chunkIDs into multiple chunk queries.
	now := time.Now().UTC()
	const manyChunks = 550
	bulkChunks := make([]models.Chunk, 0, manyChunks)
	chunkIDs := make([]string, 0, manyChunks)
	for i := 0; i < manyChunks; i++ {
		cid := fmt.Sprintf("chunk-batch-%04d", i)
		chunkIDs = append(chunkIDs, cid)
		bulkChunks = append(bulkChunks, models.Chunk{
			ID: cid, TenantID: "t1", KnowledgeBaseID: "kb-1", DocumentVersionID: "ver-1",
			ParentID: "p-1", Ordinal: i + 10, Content: "text", ContentHash: cid,
			Status: status.EvidenceReady, CurrentRevision: (i % 5) + 1,
			CreatedAt: now, UpdatedAt: now,
		})
	}
	if err := appDB.CreateInBatches(&bulkChunks, 200).Error; err != nil {
		t.Fatalf("seed 550 chunks: %v", err)
	}
	chunkQueries := 0
	const cbChunkBatch = "test:count_chunk_batch_queries"
	if err := appDB.Callback().Row().Before("gorm:row").Register(cbChunkBatch, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "chunks" {
			chunkQueries++
		}
	}); err != nil {
		t.Fatalf("register chunk row callback: %v", err)
	}
	defer func() { _ = appDB.Callback().Row().Remove(cbChunkBatch) }()

	_, revs, err := mw.loadVersionMetadata(tenantdb.WithTenant(context.Background(), "t1"), "ver-1", chunkIDs)
	if err != nil {
		t.Fatalf("loadVersionMetadata(550 chunks): %v", err)
	}
	if chunkQueries < 2 {
		t.Fatalf("expected >=2 batched chunk revision queries for 550 chunkIDs, got %d", chunkQueries)
	}
	if len(revs) != manyChunks || revs["chunk-batch-0549"] != (549%5)+1 {
		t.Fatalf("loaded %d revisions (tail=%d), want %d (tail=%d)", len(revs), revs["chunk-batch-0549"], manyChunks, (549%5)+1)
	}
}

type hookExternalSink struct {
	spyExternalSink
	onIndex func(call int, chunks []search.IndexableChunk)
}

func (s *hookExternalSink) IndexChunks(ctx context.Context, chunks []search.IndexableChunk) error {
	if err := s.spyExternalSink.IndexChunks(ctx, chunks); err != nil {
		return err
	}
	if s.onIndex != nil {
		s.onIndex(len(s.indexed), chunks)
	}
	return nil
}

func TestMultiWriterIndexVersionGuardsConcurrentACLRevocationAndRollback(t *testing.T) {
	// 1. Concurrent ACL revocation / source_acl_enforced flip / acl_version bump
	//    during IndexChunks triggers a bounded refresh so stale ACLs never win.
	t.Run("acl_revocation_during_index_chunks_triggers_refresh", func(t *testing.T) {
		db := openFullMultiDB(t)
		if err := db.AutoMigrate(&models.KnowledgeBase{}); err != nil {
			t.Fatalf("migrate knowledge_bases: %v", err)
		}
		seedMultiVersion(t, db)
		now := time.Now().UTC()
		if err := db.Create(&models.KnowledgeBase{
			ID: "kb-1", TenantID: "t1", OwnerID: "u1", Name: "KB 1", ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed kb: %v", err)
		}
		// Start with source_acl_enforced=false (open within KB).
		if err := db.Model(&models.Document{}).Where("id = ?", "doc-1").Update("source_acl_enforced", false).Error; err != nil {
			t.Fatalf("set initial source_acl_enforced=false: %v", err)
		}

		sink := &hookExternalSink{
			onIndex: func(call int, _ []search.IndexableChunk) {
				if call == 1 {
					// Simulate concurrent ACL revocation + enforcement + KB acl_version bump while HTTP bulk is in flight!
					_ = db.Model(&models.Document{}).Where("id = ?", "doc-1").Update("source_acl_enforced", true).Error
					_ = db.Exec(`DELETE FROM document_source_acls WHERE document_id = 'doc-1' AND principal_id = 'u1'`).Error
					_ = db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-1").Update("acl_version", 2).Error
				}
			},
		}
		mw := NewMultiWriter(New(db), sink)
		ctx := tenantdb.WithTenant(context.Background(), "t1")

		if err := mw.IndexVersion(ctx, "ver-1"); err != nil {
			t.Fatalf("IndexVersion with concurrent ACL revocation: %v", err)
		}
		if len(sink.indexed) != 2 {
			t.Fatalf("expected 2 IndexChunks calls (stale + refreshed), got %d", len(sink.indexed))
		}
		if sink.indexed[0][0].SourceACLEnforced {
			t.Fatalf("first call should reflect pre-revocation snapshot")
		}
		final := sink.indexed[1][0]
		if !final.SourceACLEnforced || !reflect.DeepEqual(final.AllowedPrincipals, []string{"group:g-sec"}) {
			t.Fatalf("refreshed chunk did not carry revoked ACLs: enforced=%t principals=%v", final.SourceACLEnforced, final.AllowedPrincipals)
		}
	})

	// 2. Concurrent version rollback / deletion during IndexChunks deletes the
	//    stale just-written version so it cannot linger in OpenSearch.
	t.Run("rollback_during_index_chunks_deletes_stale_version", func(t *testing.T) {
		db := openFullMultiDB(t)
		seedMultiVersion(t, db)

		sink := &hookExternalSink{
			onIndex: func(call int, _ []search.IndexableChunk) {
				if call == 1 {
					_ = db.Model(&models.Document{}).Where("id = ?", "doc-1").Update("latest_version_id", "ver-other").Error
				}
			},
		}
		mw := NewMultiWriter(New(db), sink)
		ctx := tenantdb.WithTenant(context.Background(), "t1")

		if err := mw.IndexVersion(ctx, "ver-1"); err != nil {
			t.Fatalf("IndexVersion with concurrent rollback: %v", err)
		}
		if len(sink.deleted) != 1 || sink.deleted[0] != [2]string{"t1", "ver-1"} {
			t.Fatalf("expected stale ver-1 to be deleted after concurrent rollback, got %+v", sink.deleted)
		}
	})
}
