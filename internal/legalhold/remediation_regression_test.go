package legalhold

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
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
	zb, err := newZipBundleBuilder(f.now)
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
