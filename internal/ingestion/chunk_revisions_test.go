package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type chunkRevSpyEmbedder struct {
	inner Embedder
	mu    sync.Mutex
	calls [][]string
}

func (e *chunkRevSpyEmbedder) Name() string   { return e.inner.Name() }
func (e *chunkRevSpyEmbedder) Dimension() int { return e.inner.Dimension() }
func (e *chunkRevSpyEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	copied := append([]string(nil), texts...)
	e.calls = append(e.calls, copied)
	e.mu.Unlock()
	return e.inner.Embed(ctx, texts)
}

type chunkRevSpyIndexWriter struct {
	mu               sync.Mutex
	useTx            bool
	txChunkIDs       []string
	writeChunkIDs    []string
	indexedChunkDocs [][]ChunkDocument
}

func (w *chunkRevSpyIndexWriter) IndexChunks(_ context.Context, _ string, chunks []ChunkDocument) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	copied := append([]ChunkDocument(nil), chunks...)
	w.indexedChunkDocs = append(w.indexedChunkDocs, copied)
	return nil
}

func (w *chunkRevSpyIndexWriter) WriteEmbeddings(_ context.Context, _, _ string, records []EmbeddingRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, rec := range records {
		w.writeChunkIDs = append(w.writeChunkIDs, rec.ChunkID)
	}
	return nil
}

func (w *chunkRevSpyIndexWriter) WriteChunkEmbeddingsTx(tx *gorm.DB, model string, records []EmbeddingRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, rec := range records {
		w.txChunkIDs = append(w.txChunkIDs, rec.ChunkID)
		if !w.useTx {
			continue
		}
		if err := tx.Model(&models.Chunk{}).Where("id = ?", rec.ChunkID).Updates(map[string]any{
			"embedding_dimension": len(rec.Vector),
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (w *chunkRevSpyIndexWriter) IndexVersion(context.Context, string) error  { return nil }
func (w *chunkRevSpyIndexWriter) DeleteVersion(context.Context, string) error { return nil }

// chunkRevFallbackWriter deliberately does NOT implement TxEmbeddingWriter so the
// fallback non-tx embedding write path stays tested alongside TxEmbeddingWriter.
type chunkRevFallbackWriter struct {
	mu            sync.Mutex
	writeChunkIDs []string
	indexedChunks [][]ChunkDocument
}

func (w *chunkRevFallbackWriter) IndexChunks(_ context.Context, _ string, chunks []ChunkDocument) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.indexedChunks = append(w.indexedChunks, append([]ChunkDocument(nil), chunks...))
	return nil
}

func (w *chunkRevFallbackWriter) WriteEmbeddings(_ context.Context, _, _ string, records []EmbeddingRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, rec := range records {
		w.writeChunkIDs = append(w.writeChunkIDs, rec.ChunkID)
	}
	return nil
}

func (w *chunkRevFallbackWriter) IndexVersion(context.Context, string) error  { return nil }
func (w *chunkRevFallbackWriter) DeleteVersion(context.Context, string) error { return nil }

type chunkRevSpyProjection struct {
	invalidated []string
	staled      []string
}

func (p *chunkRevSpyProjection) InvalidateDocument(_ context.Context, _, _, docID, _, _ string) error {
	p.invalidated = append(p.invalidated, docID)
	return nil
}

func (p *chunkRevSpyProjection) MarkDocumentStale(_ context.Context, _, _, docID, _, _ string) error {
	p.staled = append(p.staled, docID)
	return nil
}

func newChunkRevFixture(t *testing.T, txWriter bool) (*Service, *gorm.DB, *chunkRevSpyEmbedder, *chunkRevSpyIndexWriter, *chunkRevSpyProjection) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.Chunk{}, &models.ChunkRevision{},
		&models.EmbeddingMigration{}, &models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("migrate chunk revision tables: %v", err)
	}
	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	now := time.Now().UTC()
	for _, seed := range []any{
		&models.Tenant{ID: "tenant-a", Name: "Tenant A", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.Tenant{ID: "tenant-b", Name: "Tenant B", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "editor-a", Email: "editor@a.test", DisplayName: "Editor A", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "viewer-a", Email: "viewer@a.test", DisplayName: "Viewer A", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "editor-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{
			ID: "kb-a", TenantID: "tenant-a", OwnerID: "editor-a", Name: "KB A", ACLVersion: 1,
			EmbeddingModel: "local-test", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now,
		},
		&models.Document{
			ID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "editor-a",
			Filename: "policy.md", MimeType: "text/markdown", Status: StatusEvidenceReady,
			LatestVersionID: "ver-1", CreatedAt: now, UpdatedAt: now,
		},
		&models.DocumentVersion{
			ID: "ver-1", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: hashString("policy"), SizeBytes: 100, SourceObjectKey: "src-1",
			Status: StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}

	parent := models.Chunk{
		ID: "parent-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		Ordinal: 0, Content: "parent section", ContentHash: hashString("parent section"),
		HeadingPath: "Policy", PageNumber: 1, SourcePath: "policy.md", Status: StatusParent,
		CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	child1 := models.Chunk{
		ID: "chunk-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ParentID: "parent-1", Ordinal: 0, Content: "original alpha clause", ContentHash: hashString("original alpha clause"),
		HeadingPath: "Policy", PageNumber: 1, SourcePath: "policy.md", Status: StatusEvidenceReady,
		EmbeddingDimension: 8, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	siblingUpdatedAt := now.Add(-10 * time.Minute)
	sibling := models.Chunk{
		ID: "chunk-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ParentID: "parent-1", Ordinal: 1, Content: "untouched beta sibling", ContentHash: hashString("untouched beta sibling"),
		HeadingPath: "Policy", PageNumber: 2, SourcePath: "policy.md", Status: StatusEvidenceReady,
		EmbeddingDimension: 8, CurrentRevision: 1, CreatedAt: siblingUpdatedAt, UpdatedAt: siblingUpdatedAt,
	}
	tableAssetID := "table-1"
	tableRow := models.Chunk{
		ID: "chunk-table", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ParentID: "parent-1", TableAssetID: &tableAssetID, Ordinal: 2, Content: "row summary", ContentHash: hashString("row summary"),
		HeadingPath: "Table", PageNumber: 3, SourcePath: "policy.md", Status: StatusEvidenceReady,
		CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	keywordChild := models.Chunk{
		ID: "chunk-kw", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ParentID: "parent-1", Ordinal: 3, Content: "keyword only passage", ContentHash: hashString("keyword only passage"),
		HeadingPath: "KW", PageNumber: 4, SourcePath: "policy.md", Status: StatusEvidenceReady,
		IndexRole: IndexRoleKeyword, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	for _, chunk := range []models.Chunk{parent, child1, sibling, tableRow, keywordChild} {
		if err := db.Create(&chunk).Error; err != nil {
			t.Fatalf("seed chunk %s: %v", chunk.ID, err)
		}
	}
	pkgPayload, err := json.Marshal(evidence.Package{
		SchemaVersion: evidence.Schema,
		Envelope: evidence.Envelope{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a", DocumentVersionID: "ver-1",
		},
		ContentHash: hashString("pkg-initial"),
		ACLVersion:  1,
		Status:      StatusEvidenceReady,
		Chunks: []evidence.Chunk{
			{ID: "chunk-1", ParentID: "parent-1", Content: child1.Content, ContentHash: child1.ContentHash, HeadingPath: "Policy", PageNumber: 1, SourcePath: "policy.md"},
			{ID: "chunk-2", ParentID: "parent-1", Content: sibling.Content, ContentHash: sibling.ContentHash, HeadingPath: "Policy", PageNumber: 2, SourcePath: "policy.md"},
		},
	})
	if err != nil {
		t.Fatalf("marshal package: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		ContentHash: hashString("pkg-initial"), ACLVersion: 1, Status: StatusEvidenceReady,
		PackageJSON: string(pkgPayload), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed evidence package: %v", err)
	}

	spyEmbedder := &chunkRevSpyEmbedder{inner: NewLocalEmbedder(8)}
	spyWriter := &chunkRevSpyIndexWriter{useTx: txWriter}
	spyProj := &chunkRevSpyProjection{}
	objects := &memoryObjects{data: map[string][]byte{}}

	service := NewService(db, authorizer, objects, nil, 1<<20, 30, Quota{})
	service.SetIndexWriter(spyWriter)
	service.SetEmbedder(spyEmbedder)
	service.SetProjectionInvalidator(spyProj)
	return service, db, spyEmbedder, spyWriter, spyProj
}

func TestEditChunkReembedsOnlyEditedChunkRefreshesPackageAndMarksStale(t *testing.T) {
	service, db, embedder, writer, proj := newChunkRevFixture(t, true)
	principal := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	rev1 := 1
	updated, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{
		Content:          "revised gamma clause",
		Reason:           "fix OCR typo",
		ExpectedRevision: &rev1,
	})
	if err != nil {
		t.Fatalf("EditChunk r2: %v", err)
	}
	if updated.CurrentRevision != 2 || updated.ChunkRevision != 2 || updated.Content != "revised gamma clause" || !updated.Editable {
		t.Fatalf("unexpected updated chunk view: %+v", updated)
	}

	// Only the edited child chunk was sent to the embedder and vector writer.
	if len(embedder.calls) != 1 || len(embedder.calls[0]) != 1 || embedder.calls[0][0] != "revised gamma clause" {
		t.Fatalf("embedder calls = %#v, want single edited text only", embedder.calls)
	}
	if len(writer.txChunkIDs) != 1 || writer.txChunkIDs[0] != "chunk-1" {
		t.Fatalf("tx vector writes = %v, want [chunk-1]", writer.txChunkIDs)
	}
	if len(writer.indexedChunkDocs) != 1 || len(writer.indexedChunkDocs[0]) != 1 || writer.indexedChunkDocs[0][0].ID != "chunk-1" {
		t.Fatalf("indexed chunk docs = %#v, want single doc chunk-1", writer.indexedChunkDocs)
	}

	// Sibling chunk must remain completely untouched.
	var sibling models.Chunk
	if err := db.First(&sibling, "id = ?", "chunk-2").Error; err != nil {
		t.Fatalf("load sibling chunk: %v", err)
	}
	if sibling.Content != "untouched beta sibling" || sibling.ContentHash != hashString("untouched beta sibling") || sibling.CurrentRevision != 1 {
		t.Fatalf("sibling chunk was altered: %+v", sibling)
	}

	// Evidence package updates digest & payload while keeping the same ID.
	var pkg models.EvidencePackage
	if err := db.First(&pkg, "id = ?", "pkg-a").Error; err != nil {
		t.Fatalf("load evidence package: %v", err)
	}
	if pkg.ContentHash == hashString("pkg-initial") {
		t.Fatalf("evidence package content_hash did not change after chunk edit")
	}
	var decoded evidence.Package
	if err := json.Unmarshal([]byte(pkg.PackageJSON), &decoded); err != nil {
		t.Fatalf("decode updated package json: %v", err)
	}
	if decoded.ContentHash != pkg.ContentHash || !strings.Contains(pkg.PackageJSON, "revised gamma clause") {
		t.Fatalf("decoded package json not refreshed: hash=%s pkgHash=%s", decoded.ContentHash, pkg.ContentHash)
	}

	// Append projection update intent and mark document stale (never full delete invalidation).
	var changes []models.ProjectionChange
	if err := db.Where("document_id = ?", "doc-a").Find(&changes).Error; err != nil {
		t.Fatalf("load projection changes: %v", err)
	}
	if len(changes) != 1 || changes[0].Kind != "update" || changes[0].EvidencePackageID != "pkg-a" {
		t.Fatalf("projection changes = %+v, want one update intent", changes)
	}
	if len(proj.invalidated) != 0 {
		t.Fatalf("InvalidateDocument must not be called on edit, got %v", proj.invalidated)
	}
	if len(proj.staled) != 1 || proj.staled[0] != "doc-a" {
		t.Fatalf("MarkDocumentStale calls = %v, want [doc-a]", proj.staled)
	}

	// Audit log recorded chunk_edited against resource_type=chunk.
	var audits []models.AuditLog
	if err := db.Where("action = ?", AuditActionChunkEdited).Find(&audits).Error; err != nil {
		t.Fatalf("load audit logs: %v", err)
	}
	if len(audits) != 1 || audits[0].ResourceType != AuditResourceChunk || audits[0].ResourceID != "chunk-1" || !strings.Contains(audits[0].Reason, "fix OCR typo") {
		t.Fatalf("audit logs = %+v", audits)
	}

	// Second edit creates r3 and preserves immutable r1, r2, r3 snapshots.
	rev2 := 2
	updated3, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{
		Content:          "third delta clause",
		ExpectedRevision: &rev2,
	})
	if err != nil {
		t.Fatalf("EditChunk r3: %v", err)
	}
	if updated3.CurrentRevision != 3 {
		t.Fatalf("CurrentRevision = %d, want 3", updated3.CurrentRevision)
	}
	page, err := service.ListChunkRevisions(ctx, principal, "chunk-1")
	if err != nil {
		t.Fatalf("ListChunkRevisions: %v", err)
	}
	if page.CurrentRevision != 3 || len(page.Items) != 3 {
		t.Fatalf("revisions page = %+v", page)
	}
	if page.Items[0].Revision != 3 || !page.Items[0].Current || page.Items[2].Revision != 1 || page.Items[2].Content != "original alpha clause" {
		t.Fatalf("unexpected revision order/contents: %+v", page.Items)
	}
}

func TestActivateChunkRevisionRollsBackWithoutDuplicatingAndBumpsRevisionNumber(t *testing.T) {
	service, db, embedder, writer, _ := newChunkRevFixture(t, false)
	fallback := &chunkRevFallbackWriter{}
	service.SetIndexWriterForTest(fallback)
	_ = writer
	principal := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	if _, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{Content: "v2 edited text", Reason: "first edit"}); err != nil {
		t.Fatalf("EditChunk v2: %v", err)
	}

	rolled, err := service.ActivateChunkRevision(ctx, principal, "chunk-1", 1)
	if err != nil {
		t.Fatalf("ActivateChunkRevision r1: %v", err)
	}
	if rolled.CurrentRevision != 1 || rolled.ChunkRevision != 1 || rolled.Content != "original alpha clause" {
		t.Fatalf("unexpected rollback view: %+v", rolled)
	}
	if len(embedder.calls) != 2 || embedder.calls[1][0] != "original alpha clause" {
		t.Fatalf("rollback must re-embed original r1 text, calls = %#v", embedder.calls)
	}
	if len(fallback.writeChunkIDs) != 2 || fallback.writeChunkIDs[1] != "chunk-1" {
		t.Fatalf("fallback writer chunk ids = %v", fallback.writeChunkIDs)
	}

	// Activating must not duplicate chunk_revisions rows.
	var count int64
	if err := db.Model(&models.ChunkRevision{}).Where("chunk_id = ?", "chunk-1").Count(&count).Error; err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if count != 2 {
		t.Fatalf("revision count after rollback = %d, want 2", count)
	}

	// Activating already-active r1 is idempotent (no new embedder call).
	idem, err := service.ActivateChunkRevision(ctx, principal, "chunk-1", 1)
	if err != nil || idem.CurrentRevision != 1 {
		t.Fatalf("idempotent activate failed: view=%+v err=%v", idem, err)
	}
	if len(embedder.calls) != 2 {
		t.Fatalf("idempotent activate should not re-embed, calls = %d", len(embedder.calls))
	}

	// Next edit after rollback creates r3 (max+1), never overwrites r2.
	rev1 := 1
	next, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{Content: "v3 post rollback", ExpectedRevision: &rev1})
	if err != nil {
		t.Fatalf("EditChunk after rollback: %v", err)
	}
	if next.CurrentRevision != 3 {
		t.Fatalf("revision after rollback edit = %d, want 3", next.CurrentRevision)
	}
}

func (s *Service) SetIndexWriterForTest(writer EvidenceIndexWriter) {
	s.index = writer
}

func TestChunkRevisionGuardsAndExpectedRevisionConflict(t *testing.T) {
	service, db, _, _, _ := newChunkRevFixture(t, true)
	ctx := context.Background()
	editor := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	viewer := authz.Principal{SubjectID: "viewer-a", TenantID: "tenant-a", CredentialType: "session"}
	apiKey := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "api_key"}
	otherTenant := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-b", CredentialType: "session"}

	// Role & credential guards
	if _, err := service.EditChunk(ctx, apiKey, "chunk-1", EditChunkInput{Content: "blocked"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key edit err = %v, want ErrForbidden", err)
	}
	if _, err := service.ActivateChunkRevision(ctx, apiKey, "chunk-1", 1); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key activate err = %v, want ErrForbidden", err)
	}
	if _, err := service.EditChunk(ctx, viewer, "chunk-1", EditChunkInput{Content: "blocked"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("viewer edit err = %v, want ErrForbidden", err)
	}
	if _, err := service.EditChunk(ctx, otherTenant, "chunk-1", EditChunkInput{Content: "blocked"}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant edit err = %v, want ErrNotFound", err)
	}

	// Non-editable target types & empty/unchanged content
	if _, err := service.EditChunk(ctx, editor, "parent-1", EditChunkInput{Content: "blocked"}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("parent chunk edit err = %v, want ValidationError", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-table", EditChunkInput{Content: "blocked"}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("table row chunk edit err = %v, want ValidationError", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "   \n "}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("empty edit err = %v, want ValidationError", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "original alpha clause"}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("unchanged edit err = %v, want ValidationError", err)
	}

	// Stale expectedRevision returns 409 conflict
	wrongRev := 99
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "new text", ExpectedRevision: &wrongRev}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("wrong expectedRevision err = %v, want ErrConflict", err)
	}

	// Active embedding migration blocks edits
	now := time.Now().UTC()
	if err := db.Create(&models.EmbeddingMigration{
		ID: "mig-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Status: "reembedding",
		SourceModel: "local-test", SourceDimension: 8, TargetModel: "local-next", TargetDimension: 8,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed migration: %v", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "blocked by migration"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("active embedding migration err = %v, want ErrConflict", err)
	}
	if err := db.Model(&models.EmbeddingMigration{}).Where("id = ?", "mig-1").Update("status", "completed").Error; err != nil {
		t.Fatalf("finish migration: %v", err)
	}

	// Active pipeline run blocks edits
	if err := db.Create(&models.PipelineRun{
		ID: "pipe-1", PipelineType: PipelineTypeEvidence, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a", DocumentVersionID: "ver-1", RequestID: "req-1", TraceID: "tr-1",
		IdempotencyKey: "k-1", Status: "EMBEDDING", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pipeline run: %v", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "blocked by pipeline"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("active pipeline run err = %v, want ErrConflict", err)
	}
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", "pipe-1").Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("finish pipeline run: %v", err)
	}

	// Non-ready child chunk blocks edits even if version is ready
	if err := db.Model(&models.Chunk{}).Where("id = ?", "chunk-1").Update("status", StatusChunked).Error; err != nil {
		t.Fatalf("mark chunk chunked: %v", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "blocked by chunk state"}); !errors.Is(err, apperror.ErrNotReady) {
		t.Fatalf("non-ready chunk err = %v, want ErrNotReady", err)
	}
	if err := db.Model(&models.Chunk{}).Where("id = ?", "chunk-1").Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("restore chunk ready: %v", err)
	}

	// Non-EVIDENCE_READY version blocks edits
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Update("status", StatusCancelled).Error; err != nil {
		t.Fatalf("supersede version: %v", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "blocked by version state"}); !errors.Is(err, apperror.ErrNotReady) {
		t.Fatalf("non-ready version err = %v, want ErrNotReady", err)
	}

	// Soft-deleted document returns ErrNotFound
	deletedAt := now
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Update("deleted_at", &deletedAt).Error; err != nil {
		t.Fatalf("soft-delete doc: %v", err)
	}
	if _, err := service.EditChunk(ctx, editor, "chunk-1", EditChunkInput{Content: "blocked by delete"}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("deleted doc err = %v, want ErrNotFound", err)
	}
}

func TestChunkDetailRevisionAndKeywordChunkSkipsEmbedder(t *testing.T) {
	service, _, embedder, _, _ := newChunkRevFixture(t, true)
	principal := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	// Keyword-only chunk skips embedder while still creating r2.
	kwUpdated, err := service.EditChunk(ctx, principal, "chunk-kw", EditChunkInput{Content: "updated keyword text"})
	if err != nil {
		t.Fatalf("EditChunk keyword: %v", err)
	}
	if kwUpdated.CurrentRevision != 2 || len(embedder.calls) != 0 {
		t.Fatalf("keyword chunk edit = %+v embedCalls=%d", kwUpdated, len(embedder.calls))
	}

	hist, err := service.ChunkDetailRevision(ctx, principal, "chunk-kw", 1)
	if err != nil {
		t.Fatalf("ChunkDetailRevision r1: %v", err)
	}
	if hist.Content != "keyword only passage" || hist.ChunkRevision != 1 || hist.CurrentRevision != 2 {
		t.Fatalf("historical detail = %+v", hist)
	}
	if _, err := service.ChunkDetailRevision(ctx, principal, "chunk-kw", 99); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing revision err = %v, want ErrNotFound", err)
	}
}

func TestEditChunkRejectsOversizedInputsAndConcurrentModelCutover(t *testing.T) {
	service, db, _, _, _ := newChunkRevFixture(t, true)
	principal := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	oversized := strings.Repeat("x", maxChunkEditBytes+1)
	if _, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{Content: oversized}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("oversized content err = %v, want ValidationError", err)
	}
	longReason := strings.Repeat("测", maxChunkEditReasonRunes+1)
	if _, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{Content: "valid body", Reason: longReason}); func() bool { _, ok := apperror.AsValidation(err); return !ok }() {
		t.Fatalf("oversized reason err = %v, want ValidationError", err)
	}

	customResolver := &cuttingOverEmbeddingResolver{
		db:    db,
		model: "local-test",
		dim:   8,
		next:  "local-v2",
	}
	service.SetEmbeddingResolver(customResolver)
	if _, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{Content: "cutover race body"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("concurrent model cutover err = %v, want ErrConflict", err)
	}
	if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-a").Update("embedding_model", "local-test").Error; err != nil {
		t.Fatalf("restore model: %v", err)
	}
	service.SetEmbeddingResolver(nil)
}

type cuttingOverEmbeddingResolver struct {
	db    *gorm.DB
	model string
	dim   int
	next  string
}

func (r *cuttingOverEmbeddingResolver) ResolveEmbedding(ctx context.Context, tenantID, kbID string) (embedding.Binding, Embedder, error) {
	if err := r.db.WithContext(ctx).Model(&models.KnowledgeBase{}).Where("tenant_id = ? AND id = ?", tenantID, kbID).Update("embedding_model", r.next).Error; err != nil {
		return embedding.Binding{}, nil, err
	}
	return embedding.Binding{Model: r.model, Dimension: r.dim}, NewLocalEmbedder(r.dim), nil
}

type stubChunkDLPProcessor struct {
	block      bool
	lastActor  string
	callCount  int
	maskSource string
	maskTarget string
}

func (s *stubChunkDLPProcessor) ProcessIngestBlocks(_ context.Context, _, _, actorID, _ string, texts []string) ([]string, int, error) {
	s.callCount++
	s.lastActor = actorID
	out := make([]string, len(texts))
	findings := 0
	for i, text := range texts {
		if strings.Contains(text, s.maskSource) {
			findings++
			if s.block {
				return texts, findings, apperror.ErrDLPBlocked
			}
			out[i] = strings.ReplaceAll(text, s.maskSource, s.maskTarget)
		} else {
			out[i] = text
		}
	}
	return out, findings, nil
}

func TestEditChunkAndRollbackEnforceDLP(t *testing.T) {
	service, db, _, _, _ := newChunkRevFixture(t, true)
	principal := authz.Principal{SubjectID: "editor-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	// Seed revision 1 with legacy unmasked phone before DLP was enabled.
	if err := db.Model(&models.Chunk{}).Where("id = ?", "chunk-1").Update("content", "客户手机 13812345678").Error; err != nil {
		t.Fatalf("seed legacy chunk: %v", err)
	}

	stub := &stubChunkDLPProcessor{maskSource: "13812345678", maskTarget: "138****5678"}
	service.SetDLPProcessor(stub)

	// 1) Mask mode: editing re-masks PII before persistence and attributes actor.
	updated, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{
		Content: "客户张先生手机 13812345678",
		Reason:  "fix name",
	})
	if err != nil {
		t.Fatalf("EditChunk mask mode: %v", err)
	}
	if updated.Content != "客户张先生手机 138****5678" || updated.CurrentRevision != 2 {
		t.Fatalf("expected masked revision 2, got %+v", updated)
	}
	if stub.lastActor != "editor-a" {
		t.Fatalf("expected actor attribution editor-a, got %q", stub.lastActor)
	}

	// 2) Attempting to replace masked PII back with identical raw PII stays masked without creating revision 3.
	reverted, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{
		Content: "客户张先生手机 13812345678",
		Reason:  "try restore raw pii",
	})
	if err != nil {
		t.Fatalf("EditChunk masked-noop: %v", err)
	}
	if reverted.CurrentRevision != 2 || reverted.Content != "客户张先生手机 138****5678" {
		t.Fatalf("expected no duplicate revision when masked text equals stored text, got %+v", reverted)
	}

	// 3) Rollback to legacy unmasked revision 1 is blocked under active mask DLP.
	if _, err := service.ActivateChunkRevision(ctx, principal, "chunk-1", 1); !errors.Is(err, apperror.ErrDLPBlocked) {
		t.Fatalf("rollback to unmasked r1 err = %v, want ErrDLPBlocked", err)
	}

	// 4) Block mode rejects edits containing PII with ErrDLPBlocked and leaves chunk untouched.
	stub.block = true
	if _, err := service.EditChunk(ctx, principal, "chunk-1", EditChunkInput{
		Content: "新增联系 13812345678",
	}); !errors.Is(err, apperror.ErrDLPBlocked) {
		t.Fatalf("EditChunk block mode err = %v, want ErrDLPBlocked", err)
	}
	var current models.Chunk
	if err := db.First(&current, "id = ?", "chunk-1").Error; err != nil {
		t.Fatalf("reload chunk: %v", err)
	}
	if current.CurrentRevision != 2 || strings.Contains(current.Content, "13812345678") {
		t.Fatalf("blocked edit mutated chunk: %+v", current)
	}
}
