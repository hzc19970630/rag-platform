package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/platform/evidenceindex"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	pgrelationstore "github.com/hzc19970630/rag-platform/internal/platform/relationstore"
	"gorm.io/gorm"
)

// Two concurrent writers targeting the same chunk with the same expectedRevision
// must serialize on FOR UPDATE in PostgreSQL: one creates r2 and one gets 409 conflict,
// while sibling chunks stay untouched.
func TestEditChunkConcurrentExpectedRevisionConflictPostgres(t *testing.T) {
	db := openGuardDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	suffix := fmt.Sprintf("%d", now.UnixNano())
	tenantID := "ten-rev-" + suffix
	userID := "user-rev-" + suffix
	kbID := "kb-rev-" + suffix
	docID := "doc-rev-" + suffix
	verID := "ver-rev-" + suffix
	parentID := "par-rev-" + suffix
	chunk1ID := "c1-rev-" + suffix
	chunk2ID := "c2-rev-" + suffix
	pkgID := "pkg-rev-" + suffix

	t.Cleanup(func() {
		db.Where("tenant_id = ?", tenantID).Delete(&models.AuthorizationRevision{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.AuditLog{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.ProjectionChange{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.ChunkRevision{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.EvidencePackage{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.Chunk{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.DocumentVersion{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.Document{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.KnowledgeBase{})
		db.Where("tenant_id = ?", tenantID).Delete(&models.Membership{})
		db.Where("id = ?", userID).Delete(&models.User{})
		db.Where("id = ?", tenantID).Delete(&models.Tenant{})
	})

	for _, seed := range []any{
		&models.User{ID: userID, Email: userID + "@example.test", DisplayName: "Rev User", CreatedAt: now, UpdatedAt: now},
		&models.Tenant{ID: tenantID, Name: tenantID, Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: tenantID, UserID: userID, Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.AuthorizationRevision{TenantID: tenantID, Revision: 1, UpdatedAt: now},
		&models.KnowledgeBase{ID: kbID, TenantID: tenantID, OwnerID: userID, Name: "Rev KB", ACLVersion: 1, EmbeddingModel: "local-test", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: docID, TenantID: tenantID, KnowledgeBaseID: kbID, OwnerID: userID, Filename: "rev.md", MimeType: "text/markdown", Status: ingestion.StatusEvidenceReady, LatestVersionID: verID, CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: verID, DocumentID: docID, TenantID: tenantID, KnowledgeBaseID: kbID, Version: 1, ContentHash: "h-" + suffix, SizeBytes: 32, SourceObjectKey: "src-" + suffix, Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}
	for _, c := range []models.Chunk{
		{ID: parentID, TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: verID, Ordinal: 0, Content: "parent", ContentHash: "hp", Status: ingestion.StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
		{ID: chunk1ID, TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: verID, ParentID: parentID, Ordinal: 0, Content: "initial alpha", ContentHash: "hc1", Status: ingestion.StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
		{ID: chunk2ID, TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: verID, ParentID: parentID, Ordinal: 1, Content: "untouched beta", ContentHash: "hc2", Status: ingestion.StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Omit("Embedding").Create(&c).Error; err != nil {
			t.Fatalf("seed chunk %s: %v", c.ID, err)
		}
	}
	embedder := ingestion.NewLocalEmbedder(8)
	writer := evidenceindex.New(db)
	vecs, err := embedder.Embed(ctx, []string{"initial alpha", "untouched beta"})
	if err != nil {
		t.Fatalf("seed vectors: %v", err)
	}
	if err := writer.WriteEmbeddings(ctx, "", embedder.Name(), []ingestion.EmbeddingRecord{
		{ChunkID: chunk1ID, Vector: vecs[0]},
		{ChunkID: chunk2ID, Vector: vecs[1]},
	}); err != nil {
		t.Fatalf("write initial embeddings: %v", err)
	}
	pkgJSON, _ := json.Marshal(evidence.Package{
		SchemaVersion: evidence.Schema,
		Envelope:      evidence.Envelope{TenantID: tenantID, KnowledgeBaseID: kbID, DocumentID: docID, DocumentVersionID: verID},
		ContentHash:   "pkg-init", ACLVersion: 1, Status: ingestion.StatusEvidenceReady,
		Chunks: []evidence.Chunk{
			{ID: chunk1ID, ParentID: parentID, Content: "initial alpha", ContentHash: "hc1", PageNumber: 1, SourcePath: "rev.md"},
			{ID: chunk2ID, ParentID: parentID, Content: "untouched beta", ContentHash: "hc2", PageNumber: 1, SourcePath: "rev.md"},
		},
	})
	if err := db.Create(&models.EvidencePackage{
		ID: pkgID, TenantID: tenantID, KnowledgeBaseID: kbID, DocumentVersionID: verID,
		ContentHash: "pkg-init", ACLVersion: 1, Status: ingestion.StatusEvidenceReady, PackageJSON: string(pkgJSON), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed package: %v", err)
	}

	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	service := ingestion.NewService(db, authorizer, nil, nil, 1<<20, 30, ingestion.Quota{})
	service.SetIndexWriter(writer)
	service.SetEmbedder(embedder)

	principal := authz.Principal{SubjectID: userID, TenantID: tenantID, CredentialType: "session"}
	expected := 1
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = service.EditChunk(ctx, principal, chunk1ID, ingestion.EditChunkInput{
				Content:          fmt.Sprintf("concurrent edit %d", idx),
				ExpectedRevision: &expected,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, conflictCount int
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, apperror.ErrConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent edit error: %v", e)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("ok=%d conflict=%d errs=%v, want exactly 1 win + 1 conflict", okCount, conflictCount, errs)
	}

	var revs []models.ChunkRevision
	if err := db.Where("tenant_id = ? AND chunk_id = ?", tenantID, chunk1ID).Order("revision ASC").Find(&revs).Error; err != nil {
		t.Fatalf("load chunk revisions: %v", err)
	}
	if len(revs) != 2 || revs[0].Revision != 1 || revs[1].Revision != 2 {
		t.Fatalf("chunk_revisions = %+v, want r1 and r2", revs)
	}

	var sibling models.Chunk
	if err := db.Omit("Embedding").First(&sibling, "id = ?", chunk2ID).Error; err != nil {
		t.Fatalf("reload sibling chunk: %v", err)
	}
	if sibling.Content != "untouched beta" || sibling.CurrentRevision != 1 {
		t.Fatalf("sibling chunk modified by concurrent edit: %+v", sibling)
	}
}

func TestChunkRevisionsStrictRLSIsolation(t *testing.T) {
	conn := openRLSConn(t)
	ctx := context.Background()

	var strictPolicy bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'chunk_revisions' AND policyname = 'tenant_isolation')",
	).Scan(&strictPolicy); err != nil {
		t.Fatalf("probe chunk_revisions policy: %v", err)
	}
	if !strictPolicy {
		skipOrFailInCI(t, "chunk_revisions has no tenant_isolation policy; apply migration 0048")
	}

	var hasRole bool
	if err := conn.QueryRowContext(ctx, "SELECT to_regrole('rag_app') IS NOT NULL").Scan(&hasRole); err != nil || !hasRole {
		skipOrFailInCI(t, "rag_app does not exist; run make m13-rls-setup")
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	suffix := time.Now().UnixNano()
	u := fmt.Sprintf("rls-cr-u-%d", suffix)
	tenA := fmt.Sprintf("rls-cr-a-%d", suffix)
	tenB := fmt.Sprintf("rls-cr-b-%d", suffix)
	kbA := fmt.Sprintf("rls-kb-a-%d", suffix)
	kbB := fmt.Sprintf("rls-kb-b-%d", suffix)
	docA := fmt.Sprintf("rls-doc-a-%d", suffix)
	docB := fmt.Sprintf("rls-doc-b-%d", suffix)
	verA := fmt.Sprintf("rls-ver-a-%d", suffix)
	verB := fmt.Sprintf("rls-ver-b-%d", suffix)
	chA := fmt.Sprintf("rls-ch-a-%d", suffix)
	chB := fmt.Sprintf("rls-ch-b-%d", suffix)

	exec("INSERT INTO users (id, email, display_name) VALUES ($1, $2, $3)", u, u+"@example.test", "RLS CR")
	exec("INSERT INTO tenants (id, name) VALUES ($1, $2), ($3, $4)", tenA, "A", tenB, "B")
	exec("INSERT INTO knowledge_bases (id, tenant_id, owner_id, name, acl_version) VALUES ($1, $2, $3, 'KA', 1), ($4, $5, $3, 'KB', 1)", kbA, tenA, u, kbB, tenB)
	exec("INSERT INTO documents (id, tenant_id, knowledge_base_id, owner_id, filename, mime_type, status) VALUES ($1, $2, $3, $4, 'a.md', 'text/markdown', 'EVIDENCE_READY'), ($5, $6, $7, $4, 'b.md', 'text/markdown', 'EVIDENCE_READY')", docA, tenA, kbA, u, docB, tenB, kbB)
	exec("INSERT INTO document_versions (id, document_id, tenant_id, knowledge_base_id, version, content_hash, size_bytes, source_object_key, status, acl_version) VALUES ($1, $2, $3, $4, 1, 'ha', 1, 'sa', 'EVIDENCE_READY', 1), ($5, $6, $7, $8, 1, 'hb', 1, 'sb', 'EVIDENCE_READY', 1)", verA, docA, tenA, kbA, verB, docB, tenB, kbB)
	exec("INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, ordinal, content, content_hash, status) VALUES ($1, $2, $3, $4, 0, 'ca', 'hca', 'EVIDENCE_READY'), ($5, $6, $7, $8, 0, 'cb', 'hcb', 'EVIDENCE_READY')", chA, tenA, kbA, verA, chB, tenB, kbB, verB)
	exec("INSERT INTO chunk_revisions (id, tenant_id, knowledge_base_id, chunk_id, revision, content, content_hash) VALUES ($1, $2, $3, $4, 1, 'ca', 'hca'), ($5, $6, $7, $8, 1, 'cb', 'hcb')", chA+":r1", tenA, kbA, chA, chB+":r1", tenB, kbB, chB)

	exec("SET LOCAL ROLE rag_app")
	exec("SELECT set_config('app.tenant_id', $1, true)", tenA)

	var crossCount, ownCount int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM chunk_revisions WHERE tenant_id = $1", tenB).Scan(&crossCount); err != nil {
		t.Fatalf("cross-tenant select: %v", err)
	}
	if crossCount != 0 {
		t.Fatalf("rag_app saw %d cross-tenant chunk_revisions rows", crossCount)
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM chunk_revisions WHERE tenant_id = $1", tenA).Scan(&ownCount); err != nil {
		t.Fatalf("own-tenant select: %v", err)
	}
	if ownCount != 1 {
		t.Fatalf("rag_app saw %d own chunk_revisions rows, want 1", ownCount)
	}

	exec("SAVEPOINT before_cross_rev_insert")
	_, err = tx.ExecContext(ctx, "INSERT INTO chunk_revisions (id, tenant_id, knowledge_base_id, chunk_id, revision, content, content_hash) VALUES ($1, $2, $3, $4, 2, 'hack', 'hh')", chB+":r2", tenB, kbB, chB)
	if err == nil {
		t.Fatalf("rag_app inserted cross-tenant chunk_revisions row")
	}
	exec("ROLLBACK TO SAVEPOINT before_cross_rev_insert")
}

// MarkDocumentStale runs on the API request path (rag_app under enforce RLS).
// RelationStore.MarkStaleByDocument must set app.tenant_id via tenantdb.InTx so
// strict RLS lets the caller mark its own tenant's graph snapshot STALE while
// leaving other tenants' snapshots untouched.
func TestMarkDocumentStaleMarksGraphSnapshotUnderStrictRLSPostgres(t *testing.T) {
	conn := openRLSConn(t)
	db := openGuardDB(t)
	ctx := context.Background()

	var strictPolicy bool
	if err := conn.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policies WHERE schemaname = 'public' AND tablename = 'graph_snapshots' AND policyname = 'tenant_isolation')",
	).Scan(&strictPolicy); err != nil {
		t.Fatalf("probe graph_snapshots policy: %v", err)
	}
	if !strictPolicy {
		skipOrFailInCI(t, "graph_snapshots has no strict tenant_isolation policy")
	}

	var hasRole bool
	if err := db.Raw("SELECT to_regrole('rag_app') IS NOT NULL").Scan(&hasRole).Error; err != nil {
		t.Fatalf("probe rag_app: %v", err)
	}
	if !hasRole {
		skipOrFailInCI(t, "rag_app does not exist; run make m13-rls-setup (never silently fall back to superuser)")
	}

	now := time.Now().UTC()
	suffix := fmt.Sprintf("%d", now.UnixNano())
	tenA := "ten-gs-a-" + suffix
	tenB := "ten-gs-b-" + suffix
	user := "user-gs-" + suffix
	kbA := "kb-gs-a-" + suffix
	kbB := "kb-gs-b-" + suffix
	docA := "doc-gs-a-" + suffix
	docB := "doc-gs-b-" + suffix
	verA := "ver-gs-a-" + suffix
	verB := "ver-gs-b-" + suffix
	chA := "ch-gs-a-" + suffix
	chB := "ch-gs-b-" + suffix
	runA := "run-gs-a-" + suffix
	runB := "run-gs-b-" + suffix
	snapA := "snap-gs-a-" + suffix
	snapB := "snap-gs-b-" + suffix
	entA1, entA2 := "ent-a1-"+suffix, "ent-a2-"+suffix
	entB1, entB2 := "ent-b1-"+suffix, "ent-b2-"+suffix
	relA, relB := "rel-a-"+suffix, "rel-b-"+suffix

	t.Cleanup(func() {
		for _, ten := range []string{tenA, tenB} {
			db.Where("tenant_id = ?", ten).Delete(&models.GraphRelationSource{})
			db.Where("tenant_id = ?", ten).Delete(&models.GraphRelation{})
			db.Where("tenant_id = ?", ten).Delete(&models.GraphEntity{})
			db.Where("tenant_id = ?", ten).Delete(&models.GraphSnapshot{})
			db.Where("tenant_id = ?", ten).Delete(&models.KnowledgeProjectionState{})
			db.Where("tenant_id = ?", ten).Delete(&models.ProjectionRun{})
			db.Where("tenant_id = ?", ten).Delete(&models.EvidencePackage{})
			db.Where("tenant_id = ?", ten).Delete(&models.Chunk{})
			db.Where("tenant_id = ?", ten).Delete(&models.DocumentVersion{})
			db.Where("tenant_id = ?", ten).Delete(&models.Document{})
			db.Where("tenant_id = ?", ten).Delete(&models.KnowledgeBase{})
			db.Where("id = ?", ten).Delete(&models.Tenant{})
		}
		db.Where("id = ?", user).Delete(&models.User{})
	})

	for _, seed := range []any{
		&models.User{ID: user, Email: user + "@example.test", DisplayName: "GS", CreatedAt: now, UpdatedAt: now},
		&models.Tenant{ID: tenA, Name: tenA, Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.Tenant{ID: tenB, Name: tenB, Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: kbA, TenantID: tenA, OwnerID: user, Name: "KA", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: kbB, TenantID: tenB, OwnerID: user, Name: "KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: docA, TenantID: tenA, KnowledgeBaseID: kbA, OwnerID: user, Filename: "a.md", MimeType: "text/markdown", Status: ingestion.StatusEvidenceReady, LatestVersionID: verA, CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: docB, TenantID: tenB, KnowledgeBaseID: kbB, OwnerID: user, Filename: "b.md", MimeType: "text/markdown", Status: ingestion.StatusEvidenceReady, LatestVersionID: verB, CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: verA, DocumentID: docA, TenantID: tenA, KnowledgeBaseID: kbA, Version: 1, ContentHash: "ha", SizeBytes: 1, SourceObjectKey: "sa", Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: verB, DocumentID: docB, TenantID: tenB, KnowledgeBaseID: kbB, Version: 1, ContentHash: "hb", SizeBytes: 1, SourceObjectKey: "sb", Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.EvidencePackage{ID: "pkg-" + suffix, TenantID: tenA, KnowledgeBaseID: kbA, DocumentVersionID: verA, ContentHash: "ha", ACLVersion: 1, Status: ingestion.StatusEvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now},
		&models.EvidencePackage{ID: "pkgb-" + suffix, TenantID: tenB, KnowledgeBaseID: kbB, DocumentVersionID: verB, ContentHash: "hb", ACLVersion: 1, Status: ingestion.StatusEvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now},
		&models.ProjectionRun{ID: runA, TenantID: tenA, KnowledgeBaseID: kbA, EvidencePackageID: "pkg-" + suffix, ProjectionType: knowledgeprojection.ProjectionTypeRelation, Status: knowledgeprojection.RelationReady, SourceHash: "ha", PromptVersion: "p", Model: "m", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.ProjectionRun{ID: runB, TenantID: tenB, KnowledgeBaseID: kbB, EvidencePackageID: "pkgb-" + suffix, ProjectionType: knowledgeprojection.ProjectionTypeRelation, Status: knowledgeprojection.RelationReady, SourceHash: "hb", PromptVersion: "p", Model: "m", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphSnapshot{ID: snapA, TenantID: tenA, KnowledgeBaseID: kbA, ProjectionRunID: runA, Version: 1, Status: models.GraphSnapshotActive, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphSnapshot{ID: snapB, TenantID: tenB, KnowledgeBaseID: kbB, ProjectionRunID: runB, Version: 1, Status: models.GraphSnapshotActive, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphEntity{ID: entA1, TenantID: tenA, KnowledgeBaseID: kbA, SnapshotID: snapA, CanonicalKey: "k1", EntityType: "c", Name: "E1", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphEntity{ID: entA2, TenantID: tenA, KnowledgeBaseID: kbA, SnapshotID: snapA, CanonicalKey: "k2", EntityType: "c", Name: "E2", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphEntity{ID: entB1, TenantID: tenB, KnowledgeBaseID: kbB, SnapshotID: snapB, CanonicalKey: "k1", EntityType: "c", Name: "E1", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphEntity{ID: entB2, TenantID: tenB, KnowledgeBaseID: kbB, SnapshotID: snapB, CanonicalKey: "k2", EntityType: "c", Name: "E2", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.GraphRelation{ID: relA, TenantID: tenA, KnowledgeBaseID: kbA, SnapshotID: snapA, SubjectID: entA1, Predicate: "uses", ObjectID: entA2, ACLVersion: 1, Status: "ACTIVE", CreatedAt: now, UpdatedAt: now},
		&models.GraphRelation{ID: relB, TenantID: tenB, KnowledgeBaseID: kbB, SnapshotID: snapB, SubjectID: entB1, Predicate: "uses", ObjectID: entB2, ACLVersion: 1, Status: "ACTIVE", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}
	for _, c := range []models.Chunk{
		{ID: chA, TenantID: tenA, KnowledgeBaseID: kbA, DocumentVersionID: verA, Ordinal: 0, Content: "ca", ContentHash: "hca", Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now},
		{ID: chB, TenantID: tenB, KnowledgeBaseID: kbB, DocumentVersionID: verB, Ordinal: 0, Content: "cb", ContentHash: "hcb", Status: ingestion.StatusEvidenceReady, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Omit("Embedding").Create(&c).Error; err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}
	for _, s := range []models.GraphRelationSource{
		{TenantID: tenA, KnowledgeBaseID: kbA, RelationID: relA, DocumentID: docA, DocumentVersionID: verA, ChunkID: chA},
		{TenantID: tenB, KnowledgeBaseID: kbB, RelationID: relB, DocumentID: docB, DocumentVersionID: verB, ChunkID: chB},
	} {
		if err := db.Create(&s).Error; err != nil {
			t.Fatalf("seed graph relation source: %v", err)
		}
	}

	runStale := func(targetDB *gorm.DB) error {
		proj := knowledgeprojection.NewService(knowledgeprojection.Options{
			DB:    targetDB,
			Store: pgrelationstore.New(targetDB),
		})
		return proj.MarkDocumentStale(ctx, tenA, kbA, docA, verA, "chunk_edited")
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL ROLE rag_app").Error; err != nil {
			return err
		}
		return runStale(tx)
	}); err != nil {
		t.Fatalf("MarkDocumentStale as rag_app under strict RLS: %v", err)
	}

	var gotA, gotB models.GraphSnapshot
	if err := db.First(&gotA, "id = ?", snapA).Error; err != nil {
		t.Fatalf("reload snapA: %v", err)
	}
	if err := db.First(&gotB, "id = ?", snapB).Error; err != nil {
		t.Fatalf("reload snapB: %v", err)
	}
	if gotA.Status != models.GraphSnapshotStale {
		t.Fatalf("snapA status = %s, want STALE under RLS", gotA.Status)
	}
	if gotB.Status != models.GraphSnapshotActive {
		t.Fatalf("snapB status = %s, want ACTIVE (untouched across tenant)", gotB.Status)
	}
}
