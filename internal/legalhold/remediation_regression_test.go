package legalhold

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func TestCheckObjectPrefixDeletionBlocksCanonicalDocumentKBAndTenantPrefixes(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Place a KB-scoped hold on kb-a (created by owner-a).
	_, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeKnowledgeBase,
		ScopeID:    "kb-a",
		CaseNumber: "CASE-PREFIX-1",
		Reason:     "Canonical prefix preservation",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)
	blockedPrefixes := []string{
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/",
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/",
		"tenants/tenant-a/documents/doc-a1/",
		"tenants/tenant-a/nested/area/documents/doc-a1/",
		"tenants/tenant-a/knowledge-bases/kb-a/",
		"tenants/tenant-a/knowledge-bases/",
		"tenants/tenant-a/",
		"/tenants/tenant-a/knowledge-bases/kb-a/tmp/../documents/doc-a1/",
	}
	for _, prefix := range blockedPrefixes {
		if err := guarded.DeletePrefix(ctx, prefix); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", prefix, err)
		}
	}

	// Unrelated sibling namespaces under tenants/tenant-a/ (not root/knowledge-bases/documents) must NOT be falsely blocked.
	for _, allowedPrefix := range []string{
		"tenants/tenant-a/tmp/scratch/",
		"tenants/tenant-a/uploads/session-1/",
		"tenants/tenant-b/knowledge-bases/kb-b/documents/doc-b1/",
	} {
		if err := guarded.DeletePrefix(ctx, allowedPrefix); err != nil {
			t.Fatalf("DeletePrefix(%q) = %v, want nil", allowedPrefix, err)
		}
	}
}

func TestBlockedObjectDeletionAuditsNeverBlameHoldCreator(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Hold is created by owner-a.
	hold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-ACTOR-1",
		Reason:     "Audit attribution check",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// 1. Canonical single-key deletion without actor in context -> "object_guard" (never owner-a).
	if err := guarded.Delete(ctx, "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/source/file.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("canonical Delete = %v, want ErrLegalHoldActive", err)
	}
	// 2. Non-canonical single-key deletion WITH actor in context -> "admin-a" (never owner-a).
	ctxWithActor := WithObjectGuardActor(ctx, "admin-a")
	if err := guarded.Delete(ctxWithActor, "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("non-canonical Delete = %v, want ErrLegalHoldActive", err)
	}
	// 3. Canonical prefix deletion WITH actor in context -> "member-a" (never owner-a).
	ctxWithMember := WithObjectGuardActor(ctx, "member-a")
	if err := guarded.DeletePrefix(ctxWithMember, "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("prefix DeletePrefix = %v, want ErrLegalHoldActive", err)
	}
	// 4. Direct RecordBlockedDeletion with empty actor & cancelled ctx -> still persists with "system" (never match.CreatedBy).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	f.service.RecordBlockedDeletion(cancelledCtx, "tenant-a", "", "purge", "document", "doc-a1", "", "", "", HoldMatch{
		HoldID:     hold.ID,
		CaseNumber: hold.CaseNumber,
		ScopeType:  ScopeDocument,
		CreatedBy:  "owner-a",
	}, "retention_worker")

	var rows []models.AuditLog
	if err := f.db.Where("tenant_id = ? AND allowed = ? AND resource_id = ?", "tenant-a", false, "doc-a1").
		Order("id ASC").
		Find(&rows).Error; err != nil {
		t.Fatalf("query audit logs: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("expected 4 blocked deletion audit rows, got %d: %+v", len(rows), rows)
	}
	wantActors := []string{"object_guard", "admin-a", "member-a", "system"}
	for i, want := range wantActors {
		if rows[i].ActorID != want {
			t.Fatalf("audit row[%d] ActorID = %q, want %q (must never be hold creator owner-a)", i, rows[i].ActorID, want)
		}
		if rows[i].ActorID == "owner-a" {
			t.Fatalf("audit row[%d] wrongly attributed blocked deletion to hold creator owner-a", i)
		}
	}
}

func TestObjectGuardBlocksPathTraversalOverwriteTableKBPrefixAndUnknownPrefixes(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Place a KB-scoped hold on kb-a.
	_, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeKnowledgeBase,
		ScopeID:    "kb-a",
		CaseNumber: "CASE-GUARD-P0",
		Reason:     "Path traversal, overwrite, and prefix hardening",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// 1. Path traversal via ediscovery/../ MUST NOT bypass legal holds (canonical, non-canonical, backslash, and prefix).
	canonicalHeld := "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/source/file.pdf"
	if err := f.objects.Put(ctx, canonicalHeld, []byte("ORIGINAL-CANONICAL"), "application/pdf"); err != nil {
		t.Fatalf("seed canonical held object: %v", err)
	}
	traversalKeys := []string{
		"ediscovery/../" + canonicalHeld,
		"ediscovery/../tenant-a/kb-a/doc-a1/v1.pdf",
		`ediscovery\..\tenants\tenant-a\knowledge-bases\kb-a\documents\doc-a1\versions\ver-a1-v1\source\file.pdf`,
		"/tenant-a/kb-a/doc-a1/v1.pdf",
		"foo/../tenant-a/kb-a/doc-a1/v1.pdf",
	}
	for _, key := range traversalKeys {
		if err := guarded.Delete(ctx, key); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Delete(%q) = %v, want ErrLegalHoldActive", key, err)
		}
	}

	// 2. GuardedObjectStore.Put MUST allow brand-new uploads into a held KB,
	//    while blocking overwrites of existing held objects (including via traversal).
	newKey := "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-new/versions/ver-new/source/new.pdf"
	if err := guarded.Put(ctx, newKey, []byte("BRAND-NEW-EVIDENCE"), "application/pdf"); err != nil {
		t.Fatalf("initial Put into held KB must succeed, got %v", err)
	}
	// Overwriting existing held canonical or non-canonical object must fail closed.
	for _, overwriteKey := range []string{
		canonicalHeld,
		newKey,
		"tenant-a/kb-a/doc-a1/v1.pdf",
		"ediscovery/../" + canonicalHeld,
		"ediscovery/../tenant-a/kb-a/doc-a1/v1.pdf",
	} {
		if err := guarded.Put(ctx, overwriteKey, []byte("TAMPERED"), "application/pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Put overwrite(%q) = %v, want ErrLegalHoldActive", overwriteKey, err)
		}
	}
	// Verify original evidence bytes remain untouched.
	if got, err := f.objects.Get(ctx, canonicalHeld); err != nil || string(got) != "ORIGINAL-CANONICAL" {
		t.Fatalf("held object corrupted: got=%q err=%v", string(got), err)
	}
	// Overwriting an existing UNHELD object (tenant-b or ediscovery/) still succeeds.
	if err := guarded.Put(ctx, "tenant-b/kb-b/doc-b1/v1.pdf", []byte("UPDATED-B"), "application/pdf"); err != nil {
		t.Fatalf("overwrite unheld tenant-b object failed: %v", err)
	}
	if err := guarded.Put(ctx, "ediscovery/tenant=tenant-a/export=ed-1/bundle.zip", []byte("ZIP1"), "application/zip"); err != nil {
		t.Fatalf("initial ediscovery Put failed: %v", err)
	}
	if err := guarded.Put(ctx, "ediscovery/tenant=tenant-a/export=ed-1/bundle.zip", []byte("ZIP2"), "application/zip"); err != nil {
		t.Fatalf("overwrite ediscovery Put failed: %v", err)
	}

	// 3. Prefix guard blocks ediscovery traversal, tablehouse KB/tenant prefixes,
	//    and unrecognized non-ediscovery prefixes (fail closed).
	for _, blocked := range []string{
		"ediscovery/../tenants/tenant-a/knowledge-bases/kb-a/",
		"ediscovery/..",
		"/",
		".",
		"tablehouse/tenant=tenant-a/kb=kb-a/",
		"tablehouse/tenant=tenant-a/",
		"tablehouse/",
		"tenants/",
		"tenant-a/kb-a/doc-a1/",
		"unknown/prefix/",
	} {
		if err := guarded.DeletePrefix(ctx, blocked); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", blocked, err)
		}
		if err := guarded.DeletePrefix(tenantdb.WithTenant(ctx, "tenant-a"), blocked); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(tenant-a ctx, %q) = %v, want ErrLegalHoldActive", blocked, err)
		}
	}

	// Unheld tablehouse KB/tenant prefixes and legitimate ediscovery prefixes remain allowed.
	for _, allowed := range []string{
		"ediscovery/",
		"ediscovery/tenant=tenant-a/export=ed-1/",
		"tablehouse/tenant=tenant-b/kb=kb-b/",
		"tablehouse/tenant=tenant-b/",
	} {
		if err := guarded.DeletePrefix(ctx, allowed); err != nil {
			t.Fatalf("DeletePrefix(%q) = %v, want nil", allowed, err)
		}
	}

	// 4. Slashless partial prefixes (which sweep sibling held keys under S3 raw string-prefix
	//    semantics), traversal paths landing on ediscovery/, and embedded tenant= segments
	//    inside held canonical namespaces MUST all fail closed.
	for _, bypassPrefix := range []string{
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc",
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1",
		"tablehouse/tenant=tenant-b/kb=kb-b",
		"tablehouse/tenant=tenant-a/kb=kb-a/doc=doc",
		"ediscovery",
		"tenants/tenant-a/tmp",
		"tenants/tenant-a/uploads",
		"tenants/tenant-a/../../ediscovery/",
		"tenants/tenant-a/tmp/../tmp/",
		"tenants/tenant-a/knowledge-bases/kb-a/documents/tenant=tenant-b/",
	} {
		if err := guarded.DeletePrefix(ctx, bypassPrefix); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", bypassPrefix, err)
		}
	}
	// Traversal landing under ediscovery/ must NOT bypass single-key Delete or Put overwrite.
	if err := guarded.Delete(ctx, "tenants/tenant-a/../../ediscovery/report.zip"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Delete traversal into ediscovery = %v, want ErrLegalHoldActive", err)
	}
	if err := guarded.Put(ctx, "tenants/tenant-a/../../ediscovery/report.zip", []byte("x"), "application/zip"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Put traversal into ediscovery = %v, want ErrLegalHoldActive", err)
	}
}

type failingDeleteObjectStore struct {
	*memoryObjectStore
	failKey     string
	notFoundKey string
	streamCalls int
	mu          sync.Mutex
}

func (f *failingDeleteObjectStore) Delete(ctx context.Context, key string) error {
	if key == f.failKey {
		return errors.New("simulated s3 delete error")
	}
	if key == f.notFoundKey {
		return os.ErrNotExist
	}
	return f.memoryObjectStore.Delete(ctx, key)
}

func (f *failingDeleteObjectStore) PutReader(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return errors.New("size mismatch")
	}
	f.mu.Lock()
	f.streamCalls++
	f.mu.Unlock()
	return f.memoryObjectStore.Put(ctx, key, data, contentType)
}

func TestEDiscoveryTempFileStreamingCASAndExpireContinuesOnError(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Wrap object store with PutReader support + selective Delete failure.
	store := &failingDeleteObjectStore{memoryObjectStore: f.objects}
	f.service.objects = store

	// 1. Create and process an export: verify temp-file streaming path is used and cleans up temp file.
	exp1, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport 1: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp1.ID); err != nil {
		t.Fatalf("ProcessExport 1: %v", err)
	}
	if store.streamCalls != 1 {
		t.Fatalf("expected PutReader streaming upload to be used once, got %d", store.streamCalls)
	}

	// 2. CAS in ProcessExport: a job already RUNNING must NOT be processed a second time.
	exp2, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport 2: %v", err)
	}
	if err := f.db.Model(&models.EDiscoveryExport{}).Where("id = ?", exp2.ID).Update("status", ExportStatusRunning).Error; err != nil {
		t.Fatalf("mark running: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp2.ID); err != nil {
		t.Fatalf("ProcessExport on already-RUNNING job should return nil no-op, got %v", err)
	}
	if store.streamCalls != 1 {
		t.Fatalf("ProcessExport re-ran an already-RUNNING job (CAS broken): streamCalls=%d", store.streamCalls)
	}
	// Reset exp2 to QUEUED and complete it so we have 2 completed exports to expire.
	if err := f.db.Model(&models.EDiscoveryExport{}).Where("id = ?", exp2.ID).Update("status", ExportStatusQueued).Error; err != nil {
		t.Fatalf("reset queued: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp2.ID); err != nil {
		t.Fatalf("ProcessExport 2: %v", err)
	}

	// Verify zipBundleBuilder creates a real temp file on disk and cleanup removes it.
	zb, err := newZipBundleBuilder(f.now, DefaultMaxExportBundleBytes)
	if err != nil {
		t.Fatalf("newZipBundleBuilder: %v", err)
	}
	tmpPath := zb.path
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("expected temp zip file to exist on disk: %v", err)
	}
	_, _ = zb.writeBytes("test.txt", []byte("hello"))
	if err := zb.close(); err != nil {
		t.Fatalf("zb.close: %v", err)
	}
	zb.cleanup()
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp zip file %s to be removed on cleanup, err=%v", tmpPath, err)
	}

	// 3. ExpireExports continues processing remaining exports when one objects.Delete fails.
	var row1, row2 models.EDiscoveryExport
	if err := f.db.First(&row1, "id = ?", exp1.ID).Error; err != nil {
		t.Fatalf("load row1: %v", err)
	}
	if err := f.db.First(&row2, "id = ?", exp2.ID).Error; err != nil {
		t.Fatalf("load row2: %v", err)
	}
	store.failKey = row1.ObjectKey
	f.service.now = func() time.Time { return f.now.Add(48 * time.Hour) }

	expiredCount, expireErr := f.service.ExpireExports(ctx, 10)
	if expireErr == nil || !strings.Contains(expireErr.Error(), "simulated s3 delete error") {
		t.Fatalf("expected joined delete error for exp1, got %v", expireErr)
	}
	if expiredCount != 1 {
		t.Fatalf("expected exp2 to still be expired despite exp1 delete error, expiredCount=%d", expiredCount)
	}
	after1, _ := f.service.GetExport(ctx, ownerA, exp1.ID)
	after2, _ := f.service.GetExport(ctx, ownerA, exp2.ID)
	if after1.Status != ExportStatusCompleted || after2.Status != ExportStatusExpired {
		t.Fatalf("unexpected statuses after partial expire: exp1=%s exp2=%s", after1.Status, after2.Status)
	}

	// 4. If an expired export's object was already removed from object storage (os.ErrNotExist),
	//    ExpireExports treats the delete as idempotent and marks the DB record EXPIRED.
	store.failKey = ""
	store.notFoundKey = row1.ObjectKey
	expiredCount2, expireErr2 := f.service.ExpireExports(ctx, 10)
	if expireErr2 != nil || expiredCount2 != 1 {
		t.Fatalf("ExpireExports with missing object = (%d, %v), want (1, nil)", expiredCount2, expireErr2)
	}
	after1Retry, _ := f.service.GetExport(ctx, ownerA, exp1.ID)
	if after1Retry.Status != ExportStatusExpired {
		t.Fatalf("expected exp1 to transition to EXPIRED when object is already gone, got %s", after1Retry.Status)
	}
}

func TestObjectGuardNonCanonicalKeyFailsClosedUnderRLSEnforceWithoutTenantContext(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-RLS-1",
		Reason:     "RLS fail-closed non-canonical check",
		Custodian:  "owner-a",
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	prevMode := tenantdb.CurrentRLSMode()
	if err := tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce)); err != nil {
		t.Fatalf("ConfigureRLSMode enforce: %v", err)
	}
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// Without tenant context under RLSModeEnforce, non-canonical Delete and Put overwrite MUST fail closed!
	if err := guarded.Delete(ctx, "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("unscoped non-canonical Delete under RLS enforce = %v, want ErrLegalHoldActive", err)
	}
	if err := guarded.Delete(ctx, "tenant-b/kb-b/doc-b1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("unscoped unheld non-canonical Delete under RLS enforce = %v, want ErrLegalHoldActive", err)
	}
	if err := guarded.Put(ctx, "tenant-a/kb-a/doc-a1/v1.pdf", []byte("OVERWRITE"), "application/pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("unscoped non-canonical Put overwrite under RLS enforce = %v, want ErrLegalHoldActive", err)
	}

	// With tenant context present, unheld tenant-b non-canonical Delete succeeds while held tenant-a still blocks!
	if err := guarded.Delete(tenantdb.WithTenant(ctx, "tenant-b"), "tenant-b/kb-b/doc-b1/v1.pdf"); err != nil {
		t.Fatalf("tenant-scoped unheld non-canonical Delete under RLS enforce = %v, want nil", err)
	}
	if err := guarded.Delete(tenantdb.WithTenant(ctx, "tenant-a"), "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("tenant-scoped held non-canonical Delete under RLS enforce = %v, want ErrLegalHoldActive", err)
	}

	// Canonical keys still work without ctx tenant because tenantID is parsed directly from the key.
	if err := guarded.Delete(ctx, "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1-v1/source/f.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("canonical held Delete under RLS enforce = %v, want ErrLegalHoldActive", err)
	}
	if err := guarded.Delete(ctx, "tenants/tenant-b/knowledge-bases/kb-b/documents/doc-b1/versions/ver-b1/source/f.pdf"); err != nil {
		t.Fatalf("canonical unheld Delete under RLS enforce = %v, want nil", err)
	}
}

func TestEDiscoveryAuditJSONLIncludesChainFieldsAndTruncationFlags(t *testing.T) {
	f := newHoldFixture(t)
	if err := f.db.AutoMigrate(&models.AuditChainHead{}, &models.AuditChainCheckpoint{}); err != nil {
		t.Fatalf("migrate audit chain tables: %v", err)
	}
	persistence.InstallAuditChainCallbacks(f.db)
	signer := persistence.ConfigureAuditChainSigner("ediscovery-hmac-secret", "kid-ed-1")
	t.Cleanup(func() { persistence.ConfigureAuditChainSigner("", "") })

	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// Seed 2 additional documents (3 total in kb-a) and 4 chained audit events on doc-a1.
	for i := 2; i <= 3; i++ {
		docID := fmt.Sprintf("doc-a%d", i)
		verID := fmt.Sprintf("ver-a%d-v1", i)
		if err := f.db.Create(&models.Document{
			ID: docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
			Filename: fmt.Sprintf("doc%d.pdf", i), MimeType: "application/pdf", Status: "EVIDENCE_READY",
			LatestVersionID: verID, CreatedAt: f.now.Add(time.Duration(i) * time.Minute), UpdatedAt: f.now,
		}).Error; err != nil {
			t.Fatalf("seed doc %d: %v", i, err)
		}
		if err := f.db.Create(&models.DocumentVersion{
			ID: verID, DocumentID: docID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: fmt.Sprintf("h%d", i), SizeBytes: 4, Status: "EVIDENCE_READY",
		}).Error; err != nil {
			t.Fatalf("seed ver %d: %v", i, err)
		}
	}
	// Replace unchained fixture audit with 4 properly hash-chained audits targeting doc-a1.
	f.db.Where("tenant_id = ?", "tenant-a").Delete(&models.AuditLog{})
	for i := 1; i <= 4; i++ {
		if err := f.db.Create(&models.AuditLog{
			TenantID: "tenant-a", ActorID: "owner-a", Action: "update", ResourceType: "document",
			ResourceID: "doc-a1", Allowed: true, Reason: fmt.Sprintf("chained-%d", i),
			RequestID: fmt.Sprintf("req-%d", i), IPAddress: "10.0.0.1", UserAgent: "ediscovery-test",
		}).Error; err != nil {
			t.Fatalf("create chained audit %d: %v", i, err)
		}
	}

	// Configure tight caps so BOTH documents (cap 2 of 3) and audits (cap 2 of 4) truncate.
	f.service.maxExportDocs = 2
	f.service.maxExportAudits = 2

	exp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport: %v", err)
	}

	view, err := f.service.GetExport(ctx, ownerA, exp.ID)
	if err != nil {
		t.Fatalf("GetExport: %v", err)
	}
	if view.DocumentCount != 2 || view.AuditEventCount != 2 {
		t.Fatalf("expected truncated counts (2 docs, 2 audits), got docs=%d audits=%d", view.DocumentCount, view.AuditEventCount)
	}
	if view.ScopeDeclaration["truncated"] != true || view.ScopeDeclaration["documentsTruncated"] != true || view.ScopeDeclaration["auditEventsTruncated"] != true {
		t.Fatalf("expected truncated/documentsTruncated/auditEventsTruncated=true in scope_declaration, got %+v", view.ScopeDeclaration)
	}

	// Inspect the ZIP archive's metadata/audit_logs.jsonl and verify hash-chain fields with AuditChainSigner.VerifyEntry!
	var row models.EDiscoveryExport
	if err := f.db.First(&row, "id = ?", exp.ID).Error; err != nil {
		t.Fatalf("load export row: %v", err)
	}
	zipBytes, err := f.objects.Get(ctx, row.ObjectKey)
	if err != nil {
		t.Fatalf("get zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	var auditLines []string
	for _, zf := range zr.File {
		if zf.Name == "metadata/audit_logs.jsonl" {
			rc, _ := zf.Open()
			raw, _ := io.ReadAll(rc)
			_ = rc.Close()
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if line != "" {
					auditLines = append(auditLines, line)
				}
			}
		}
	}
	if len(auditLines) != 2 {
		t.Fatalf("expected 2 audit lines in audit_logs.jsonl, got %d", len(auditLines))
	}
	for i, line := range auditLines {
		var rec struct {
			ID           uint64 `json:"id"`
			TenantID     string `json:"tenantId"`
			ActorID      string `json:"actorId"`
			Action       string `json:"action"`
			ResourceType string `json:"resourceType"`
			ResourceID   string `json:"resourceId"`
			Allowed      bool   `json:"allowed"`
			Reason       string `json:"reason"`
			RequestID    string `json:"requestId"`
			IPAddress    string `json:"ipAddress"`
			UserAgent    string `json:"userAgent"`
			ChainSeq     int64  `json:"chainSeq"`
			PrevHash     string `json:"prevHash"`
			EntryHash    string `json:"entryHash"`
			HashAlg      string `json:"hashAlg"`
			HashKID      string `json:"hashKid"`
			CreatedAt    string `json:"createdAt"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal audit line %d: %v", i, err)
		}
		if rec.ChainSeq <= 0 || rec.PrevHash == "" || rec.EntryHash == "" || rec.HashAlg != persistence.AuditHashAlgHMACSHA256 || rec.HashKID != "kid-ed-1" {
			t.Fatalf("exported audit line %d missing chain fields: %+v", i, rec)
		}
		ts, err := time.Parse("2006-01-02T15:04:05.000000Z", rec.CreatedAt)
		if err != nil {
			t.Fatalf("parse createdAt %q: %v", rec.CreatedAt, err)
		}
		ok, reason := signer.VerifyEntry(models.AuditLog{
			ID: rec.ID, TenantID: rec.TenantID, ActorID: rec.ActorID, Action: rec.Action,
			ResourceType: rec.ResourceType, ResourceID: rec.ResourceID, Allowed: rec.Allowed,
			Reason: rec.Reason, RequestID: rec.RequestID, IPAddress: rec.IPAddress, UserAgent: rec.UserAgent,
			ChainSeq: rec.ChainSeq, PrevHash: rec.PrevHash, EntryHash: rec.EntryHash,
			HashAlg: rec.HashAlg, HashKID: rec.HashKID, CreatedAt: ts,
		})
		if !ok {
			t.Fatalf("exported eDiscovery audit line %d failed VerifyEntry: %s", i, reason)
		}
	}

	// Non-truncated export (caps >= totals) must report truncated=false.
	f.service.maxExportDocs = 10
	f.service.maxExportAudits = 100
	expFull, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport full: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", expFull.ID); err != nil {
		t.Fatalf("ProcessExport full: %v", err)
	}
	fullView, err := f.service.GetExport(ctx, ownerA, expFull.ID)
	if err != nil {
		t.Fatalf("GetExport full: %v", err)
	}
	if fullView.ScopeDeclaration["truncated"] != false || fullView.ScopeDeclaration["documentsTruncated"] != false || fullView.ScopeDeclaration["auditEventsTruncated"] != false {
		t.Fatalf("expected non-truncated flags=false, got %+v", fullView.ScopeDeclaration)
	}
}

func TestRequireExplicitDownloadSigningKeyAndTempZipPermissions(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// 1. NewServiceChecked fails closed when RequireExplicitDownloadSigningKey=true and key is empty.
	if svc, err := NewServiceChecked(f.db, f.authz, f.objects, f.pub, Options{
		RequireExplicitDownloadSigningKey: true,
		DownloadSigningKey:                "   ",
	}); svc != nil || !errors.Is(err, ErrDownloadSigningKeyRequired) {
		t.Fatalf("NewServiceChecked(empty key, required=true) = (%v, %v), want (nil, ErrDownloadSigningKeyRequired)", svc, err)
	}
	if svc, err := NewServiceChecked(f.db, f.authz, f.objects, f.pub, Options{
		RequireExplicitDownloadSigningKey: true,
		DownloadSigningKey:                "explicit-shared-signing-key",
	}); err != nil || svc == nil || svc.SigningKeyError() != nil {
		t.Fatalf("NewServiceChecked(explicit key) = (%v, %v)", svc, err)
	}

	// 2. NewService with RequireExplicitDownloadSigningKey=true and empty key MUST NOT
	//    synthesize a random per-replica key, and must fail closed on download link issue/verify.
	failClosedSvc := NewService(f.db, f.authz, f.objects, f.pub, Options{
		RequireExplicitDownloadSigningKey: true,
	})
	failClosedSvc.now = func() time.Time { return f.now }
	if !errors.Is(failClosedSvc.SigningKeyError(), ErrDownloadSigningKeyRequired) {
		t.Fatalf("SigningKeyError() = %v, want ErrDownloadSigningKeyRequired", failClosedSvc.SigningKeyError())
	}
	if len(failClosedSvc.signingKey) != 0 {
		t.Fatalf("expected empty signingKey when RequireExplicitDownloadSigningKey=true without key, got len=%d", len(failClosedSvc.signingKey))
	}

	exp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport: %v", err)
	}
	if _, err := failClosedSvc.IssueDownloadLink(ctx, ownerA, exp.ID); !errors.Is(err, ErrDownloadSigningKeyRequired) {
		t.Fatalf("IssueDownloadLink without required signing key = %v, want ErrDownloadSigningKeyRequired", err)
	}
	if _, err := failClosedSvc.OpenExportDownload(ctx, ownerA, exp.ID, "a.b"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("OpenExportDownload without required signing key = %v, want ErrForbidden", err)
	}

	// 3. Temp ZIP file created by newZipBundleBuilder enforces 0600 permissions and cleans up.
	zb, err := newZipBundleBuilder(f.now, DefaultMaxExportBundleBytes)
	if err != nil {
		t.Fatalf("newZipBundleBuilder: %v", err)
	}
	tmpPath := zb.path
	info, err := os.Stat(tmpPath)
	if err != nil {
		zb.cleanup()
		t.Fatalf("stat temp zip: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		zb.cleanup()
		t.Fatalf("temp zip mode = %04o, want 0600", info.Mode().Perm())
	}
	zb.cleanup()
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("temp zip %s was not cleaned up: %v", tmpPath, err)
	}
}

func TestGuardedObjectStorePutReaderForwardsFallsBackAndEnforcesLegalHold(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeKnowledgeBase,
		ScopeID:    "kb-a",
		CaseNumber: "CASE-PUTREADER-1",
		Reason:     "Verify PutReader streaming and overwrite guard",
		Custodian:  "owner-a",
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	// 1. Inner implementing PutReader receives streaming calls directly.
	streamingInner := &failingDeleteObjectStore{memoryObjectStore: f.objects}
	guardedStreaming := NewGuardedObjectStore(streamingInner, f.service)

	newKey := "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-stream/versions/v1/source/doc.txt"
	body := []byte("brand new streamed evidence")
	if err := guardedStreaming.PutReader(ctx, newKey, bytes.NewReader(body), int64(len(body)), "text/plain"); err != nil {
		t.Fatalf("PutReader initial write failed: %v", err)
	}
	if streamingInner.streamCalls != 1 {
		t.Fatalf("expected PutReader to forward to inner PutReader, got streamCalls=%d", streamingInner.streamCalls)
	}
	if got, err := f.objects.Get(ctx, newKey); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("stored bytes = (%q, %v), want %q", string(got), err, string(body))
	}

	// Overwriting an existing held object via PutReader must fail closed without invoking inner.
	if err := guardedStreaming.PutReader(ctx, newKey, bytes.NewReader([]byte("tampered")), 8, "text/plain"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("PutReader overwrite of held key = %v, want ErrLegalHoldActive", err)
	}
	if streamingInner.streamCalls != 1 {
		t.Fatalf("blocked PutReader must not call inner PutReader, got streamCalls=%d", streamingInner.streamCalls)
	}

	// 2. Inner without PutReader falls back cleanly to Put.
	guardedFallback := NewGuardedObjectStore(f.objects, f.service)
	fbKey := "tenants/tenant-b/knowledge-bases/kb-b/documents/doc-fb/versions/v1/source/fb.txt"
	fbBody := []byte("fallback put bytes")
	if err := guardedFallback.PutReader(ctx, fbKey, bytes.NewReader(fbBody), int64(len(fbBody)), "text/plain"); err != nil {
		t.Fatalf("PutReader fallback failed: %v", err)
	}
	if got, err := f.objects.Get(ctx, fbKey); err != nil || !bytes.Equal(got, fbBody) {
		t.Fatalf("fallback stored bytes = (%q, %v), want %q", string(got), err, string(fbBody))
	}
}

func TestDownloadTokenSurvivesKeyRotationAndExportBundleSizeCapEnforced(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// 1. Issue a download token signed with oldKey, then verify via rotated service
	//    carrying newKey as active DownloadSigningKey and oldKey in DownloadVerifyKeys.
	oldSvc := NewService(f.db, f.authz, f.objects, f.pub, Options{
		DownloadSigningKey: "old-signing-key-0123456789abcdef",
	})
	oldSvc.now = func() time.Time { return f.now }
	exp, err := oldSvc.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport: %v", err)
	}
	if err := oldSvc.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport: %v", err)
	}
	link, err := oldSvc.IssueDownloadLink(ctx, ownerA, exp.ID)
	if err != nil {
		t.Fatalf("IssueDownloadLink: %v", err)
	}

	rotatedSvc := NewService(f.db, f.authz, f.objects, f.pub, Options{
		DownloadSigningKey: "new-signing-key-fedcba9876543210",
		DownloadVerifyKeys: []string{"old-signing-key-0123456789abcdef"},
	})
	rotatedSvc.now = func() time.Time { return f.now }
	_, token, ok := strings.Cut(link.DownloadURL, "token=")
	if !ok || token == "" {
		t.Fatalf("DownloadURL missing token: %q", link.DownloadURL)
	}
	dl, err := rotatedSvc.OpenExportDownload(ctx, ownerA, exp.ID, token)
	if err != nil {
		t.Fatalf("OpenExportDownload with rotated key failed: %v", err)
	}
	_ = dl.Body.Close()

	// 2. zipBundleBuilder fails fast with ErrExportBundleTooLarge when cumulative
	//    uncompressed or streamed payload exceeds MaxExportBundleBytes.
	capped, err := newZipBundleBuilder(f.now, 64)
	if err != nil {
		t.Fatalf("newZipBundleBuilder: %v", err)
	}
	defer capped.cleanup()
	if _, err := capped.writeBytes("a.txt", bytes.Repeat([]byte("a"), 40)); err != nil {
		t.Fatalf("writeBytes within cap failed: %v", err)
	}
	if _, err := capped.writeBytes("b.txt", bytes.Repeat([]byte("b"), 40)); !errors.Is(err, ErrExportBundleTooLarge) {
		t.Fatalf("writeBytes over cap = %v, want ErrExportBundleTooLarge", err)
	}
	if _, err := capped.writeStream("c.bin", bytes.NewReader(bytes.Repeat([]byte("c"), 40))); !errors.Is(err, ErrExportBundleTooLarge) {
		t.Fatalf("writeStream over cap = %v, want ErrExportBundleTooLarge", err)
	}
}

func TestLegalHoldRetentionHasTableReusesContextTxOnSingleConnPool(t *testing.T) {
	f := newHoldFixture(t)
	sqlDB, err := f.db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")
	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-TX-1",
		Reason:     "Verify cold hasTable reuses WithTx",
		Custodian:  "owner-a",
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	// Build a fresh service with cold atomic table-existence caches so every
	// hasTable check executes Migrator().HasTable inside the active WithTx.
	coldSvc := NewService(f.db, f.authz, f.objects, f.pub, Options{})
	coldSvc.now = func() time.Time { return f.now }

	txCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := tenantdb.InTx(txCtx, f.db, "tenant-a", func(tx *gorm.DB) error {
		inTxCtx := tenantdb.WithTx(txCtx, tx)
		if _, _, err := coldSvc.ResolveRetention(inTxCtx, "tenant-a", "kb-a"); err != nil {
			return fmt.Errorf("ResolveRetention: %w", err)
		}
		match, err := coldSvc.CheckDocumentHold(inTxCtx, "tenant-a", "kb-a", "doc-a1", nil)
		if err != nil || match == nil {
			return fmt.Errorf("CheckDocumentHold = (%+v, %v), want active hold", match, err)
		}
		held, err := coldSvc.BatchHeldDocumentIDs(inTxCtx, "tenant-a", []models.Document{{ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a"}})
		if err != nil || len(held) != 1 {
			return fmt.Errorf("BatchHeldDocumentIDs = (%+v, %v), want 1 held", held, err)
		}
		kbMatch, err := coldSvc.CheckKnowledgeBaseHold(inTxCtx, "tenant-a", "kb-a")
		if err != nil || kbMatch == nil {
			return fmt.Errorf("CheckKnowledgeBaseHold = (%+v, %v), want active hold", kbMatch, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("cold hasTable inside single-conn InTx failed: %v", err)
	}
}

func TestObjectGuardBlocksTablehouseKeysTableAssetsCanonicalNonVersionKeysAndAuditsOverwrite(t *testing.T) {
	f := newHoldFixture(t)
	if err := f.db.AutoMigrate(&models.TableAsset{}); err != nil {
		t.Fatalf("migrate table_assets: %v", err)
	}
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-GUARD-P1",
		Reason:     "Protect tablehouse parquet, table assets, and canonical artifacts",
		Custodian:  "owner-a",
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	// Seed a non-canonical TableAsset storage_uri pointing at held doc-a1.
	legacyParquetKey := "legacy-tables/sheet-a1.parquet"
	if err := f.db.Create(&models.TableAsset{
		ID: "ta-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a1", DocumentVersionID: "ver-a1-v1",
		Sheet: "Sheet1", StorageURI: legacyParquetKey, StorageFormat: "parquet",
		CreatedAt: f.now, UpdatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed table asset: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// Seed objects so overwrite attempts trigger objectExists == true.
	heldKeys := []string{
		"tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a1/ver=ver-a1-v1/sheet1.parquet",
		"tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a1/sheet1.parquet",
		"tablehouse/tenant=tenant-a/kb=kb-a/summary.parquet",
		"tablehouse/tenant=tenant-a/manifest.json",
		"tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/meta.json",
		"tenants/tenant-a/documents/doc-a1/raw.bin",
		"tenants/tenant-a/knowledge-bases/kb-a/catalog.json",
		legacyParquetKey,
	}
	for _, key := range heldKeys {
		if err := f.objects.Put(ctx, key, []byte("PRESERVED"), "application/octet-stream"); err != nil {
			t.Fatalf("seed %q: %v", key, err)
		}
	}

	// Under RLSModeEnforce without ctx tenant, structured tablehouse and canonical keys still block!
	prevMode := tenantdb.CurrentRLSMode()
	if err := tenantdb.ConfigureRLSMode(string(tenantdb.RLSModeEnforce)); err != nil {
		t.Fatalf("ConfigureRLSMode: %v", err)
	}
	t.Cleanup(func() { _ = tenantdb.ConfigureRLSMode(string(prevMode)) })

	for _, key := range heldKeys[:len(heldKeys)-1] {
		if err := guarded.Delete(ctx, key); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Delete(%q) = %v, want ErrLegalHoldActive", key, err)
		}
		if err := guarded.Put(ctx, key, []byte("TAMPERED"), "application/octet-stream"); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Put overwrite(%q) = %v, want ErrLegalHoldActive", key, err)
		}
	}

	// Non-canonical TableAsset fallback lookup blocks Delete and Put overwrite with tenant context.
	tenantACtx := tenantdb.WithTenant(ctx, "tenant-a")
	if err := guarded.Delete(tenantACtx, legacyParquetKey); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Delete(%q) = %v, want ErrLegalHoldActive", legacyParquetKey, err)
	}
	if err := guarded.Put(tenantACtx, legacyParquetKey, []byte("TAMPERED"), "application/octet-stream"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("Put overwrite(%q) = %v, want ErrLegalHoldActive", legacyParquetKey, err)
	}

	// Staging keys under tmp/ and uploads/ remain allowed without traversal.
	for _, stagingKey := range []string{
		"tenants/tenant-a/uploads/sess-1/part1",
		"tenants/tenant-a/tmp/scratch.bin",
	} {
		if err := f.objects.Put(ctx, stagingKey, []byte("tmp"), "application/octet-stream"); err != nil {
			t.Fatalf("seed staging %q: %v", stagingKey, err)
		}
		if err := guarded.Put(ctx, stagingKey, []byte("tmp2"), "application/octet-stream"); err != nil {
			t.Fatalf("overwrite staging %q = %v, want nil", stagingKey, err)
		}
		if err := guarded.Delete(ctx, stagingKey); err != nil {
			t.Fatalf("delete staging %q = %v, want nil", stagingKey, err)
		}
	}
	// Traversal out of staging into held doc must be blocked.
	if err := guarded.Delete(ctx, "tenants/tenant-a/uploads/../knowledge-bases/kb-a/documents/doc-a1/meta.json"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("staging traversal Delete = %v, want ErrLegalHoldActive", err)
	}

	// Verify audit logs distinguish delete_object vs overwrite_object actions.
	var deleteAudits, overwriteAudits int64
	if err := f.db.Model(&models.AuditLog{}).Where("tenant_id = ? AND action = ? AND allowed = ?", "tenant-a", "delete_object", false).Count(&deleteAudits).Error; err != nil {
		t.Fatalf("count delete_object audits: %v", err)
	}
	if err := f.db.Model(&models.AuditLog{}).Where("tenant_id = ? AND action = ? AND allowed = ?", "tenant-a", "overwrite_object", false).Count(&overwriteAudits).Error; err != nil {
		t.Fatalf("count overwrite_object audits: %v", err)
	}
	if deleteAudits == 0 || overwriteAudits == 0 {
		t.Fatalf("expected both delete_object (%d) and overwrite_object (%d) blocked audits", deleteAudits, overwriteAudits)
	}
}

func TestObjectGuardFailClosedEmptyPrefixNonGreedyPatternsTraversalAndTableAssetParentPrefix(t *testing.T) {
	f := newHoldFixture(t)
	if err := f.db.AutoMigrate(&models.TableAsset{}); err != nil {
		t.Fatalf("migrate table_assets: %v", err)
	}
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-GUARD-EDGE",
		Reason:     "Verify prefix fail-closed, non-greedy patterns, traversal, and TableAsset parent prefix",
		Custodian:  "owner-a",
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	// Seed TableAsset stored with an s3:// bucket + parent directory URI.
	if err := f.db.Create(&models.TableAsset{
		ID: "ta-dir-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a1", DocumentVersionID: "ver-a1-v1",
		Sheet: "Sheet1", StorageURI: "s3://analytics-bucket/legacy-ds/held-dir/",
		StorageFormat: "parquet", CreatedAt: f.now, UpdatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed directory table asset: %v", err)
	}

	guarded := NewGuardedObjectStore(f.objects, f.service)

	// 1. Empty and whitespace-only prefixes MUST fail closed with ErrLegalHoldActive.
	for _, blank := range []string{"", "   ", "\t\n"} {
		if err := guarded.DeletePrefix(ctx, blank); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", blank, err)
		}
	}

	// 2. Non-greedy regex quantifiers must match the OUTER held tenant/kb/doc,
	//    never skipping past it to a spoofed inner unheld tenant/kb/doc.
	spoofedKeys := []string{
		"tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a1/tenant=tenant-b/kb=kb-b/doc=doc-b1/part.parquet",
		"tenants/tenant-a/documents/doc-a1/documents/doc-b1/part.pdf",
	}
	for _, key := range spoofedKeys {
		if err := guarded.Delete(ctx, key); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Delete(%q) = %v, want ErrLegalHoldActive", key, err)
		}
	}

	// 3. DeletePrefix with path traversal segments MUST fail closed (never treated as staging).
	for _, badPrefix := range []string{
		"tenants/tenant-a/uploads/../knowledge-bases/kb-a/",
		"tenants/tenant-a/tmp/../",
		"tablehouse/tenant=tenant-a/../",
	} {
		if err := guarded.DeletePrefix(ctx, badPrefix); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("DeletePrefix(%q) = %v, want ErrLegalHoldActive", badPrefix, err)
		}
	}

	// 4. TableAsset fallback lookup matches parent-directory & s3:// scheme variants.
	tenantACtx := tenantdb.WithTenant(ctx, "tenant-a")
	for _, childKey := range []string{
		"legacy-ds/held-dir/part-000.parquet",
		"s3://analytics-bucket/legacy-ds/held-dir/part-000.parquet",
	} {
		if err := guarded.Delete(tenantACtx, childKey); !errors.Is(err, apperror.ErrLegalHoldActive) {
			t.Fatalf("Delete(%q) with parent-prefix TableAsset = %v, want ErrLegalHoldActive", childKey, err)
		}
	}
}
