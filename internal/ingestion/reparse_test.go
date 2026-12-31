package ingestion

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type memoryObjects struct {
	mu        sync.Mutex
	data      map[string][]byte
	getCalls  int
	openCalls int
}

func (m *memoryObjects) Put(_ context.Context, key string, content []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), content...)
	return nil
}

func (m *memoryObjects) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	content, ok := m.data[key]
	if !ok {
		return nil, errors.New("object not found")
	}
	return content, nil
}

func (m *memoryObjects) Stat(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	content, ok := m.data[key]
	if !ok {
		return 0, errors.New("object not found")
	}
	return int64(len(content)), nil
}

func (m *memoryObjects) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openCalls++
	content, ok := m.data[key]
	if !ok {
		return nil, errors.New("object not found")
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func (m *memoryObjects) counts() (gets, opens int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getCalls, m.openCalls
}

func (m *memoryObjects) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func (m *memoryObjects) DeletePrefix(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.data {
		if strings.HasPrefix(key, prefix) {
			delete(m.data, key)
		}
	}
	return nil
}

func newReparseFixture(t *testing.T) (*Service, *gorm.DB, *memoryObjects) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.Chunk{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("migrate reparse tables: %v", err)
	}
	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("new authz service: %v", err)
	}
	now := time.Now()
	if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "user-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "user-a", Name: "KB A", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed knowledge base: %v", err)
	}
	content := []byte("reparse idempotency fixture")
	if err := db.Create(&models.Document{
		ID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
		Filename: "doc.txt", MimeType: "text/plain", Status: StatusEvidenceReady,
		LatestVersionID: "ver-1", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed document: %v", err)
	}
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: contentHash(content), SizeBytes: int64(len(content)),
		SourceObjectKey: "source-key", Status: StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed version: %v", err)
	}
	objects := &memoryObjects{data: map[string][]byte{"source-key": content}}
	return NewService(db, authorizer, objects, nil, 1<<20, 30, Quota{}), db, objects
}

// RebuildTables is the coverage-card repair path: it must start a parse run so
// the worker can clear the version prefix and rematerialize every sheet.
func TestRebuildTablesStartsParse(t *testing.T) {
	service, _, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	result, err := service.RebuildTables(context.Background(), principal, "doc-a")
	if err != nil {
		t.Fatalf("rebuild tables: %v", err)
	}
	if result.Pipeline.ID == "" || len(result.Stages) == 0 || result.Stages[0].Stage != StageParse {
		t.Fatalf("rebuild did not start a parse run: %+v", result)
	}
}

// A completed rebuild must not block the next one: unlike Reparse, the rebuild
// endpoint exists to retry a finished sheet, so each completed rebuild allows a
// fresh shadow candidate version + run while coalescing active in-flight runs.
func TestRebuildTablesRestartsAfterCompletion(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()
	first, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	active, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("active rebuild: %v", err)
	}
	if active.Pipeline.ID != first.Pipeline.ID || active.Version.ID != first.Version.ID {
		t.Fatalf("active rebuild created a second run: %s/%s vs %s/%s", active.Pipeline.ID, active.Version.ID, first.Pipeline.ID, first.Version.ID)
	}
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", first.Pipeline.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("finish pipeline: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", first.Version.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("finish version: %v", err)
	}
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{
		"status": StatusEvidenceReady, "latest_version_id": first.Version.ID,
	}).Error; err != nil {
		t.Fatalf("finish document: %v", err)
	}
	second, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	if second.Pipeline.ID == first.Pipeline.ID {
		t.Fatalf("completed rebuild was reused instead of restarted")
	}
	if second.Version.ID == first.Version.ID {
		t.Fatalf("zero-downtime rebuild must allocate a fresh candidate version instead of mutating live version %s in place", first.Version.ID)
	}
	var doc models.Document
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != first.Version.ID {
		t.Fatalf("live document blacked out during second rebuild: status=%s latest=%s want %s", doc.Status, doc.LatestVersionID, first.Version.ID)
	}
}

// Retried reparse requests must reuse the run they already started. Before the
// fix every call allocated a new version and pipeline, so three retries left
// three runs behind.
func TestReparseReusesExistingRun(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	var first UploadResult
	for attempt := 0; attempt < 3; attempt++ {
		result, err := service.Reparse(ctx, principal, "doc-a")
		if err != nil {
			t.Fatalf("reparse attempt %d: %v", attempt, err)
		}
		if attempt == 0 {
			first = result
			continue
		}
		if result.Pipeline.ID != first.Pipeline.ID || result.Version.ID != first.Version.ID {
			t.Fatalf("attempt %d created a new run: pipeline=%s version=%s, want %s/%s",
				attempt, result.Pipeline.ID, result.Version.ID, first.Pipeline.ID, first.Version.ID)
		}
	}

	var pipelines int64
	if err := db.Model(&models.PipelineRun{}).Where("document_id = ?", "doc-a").Count(&pipelines).Error; err != nil {
		t.Fatalf("count pipelines: %v", err)
	}
	if pipelines != 1 {
		t.Fatalf("three reparses produced %d pipeline runs, want 1", pipelines)
	}
	var versions int64
	if err := db.Model(&models.DocumentVersion{}).Where("document_id = ?", "doc-a").Count(&versions).Error; err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if versions != 2 {
		t.Fatalf("three reparses produced %d versions, want 2 (source + target)", versions)
	}
	var outbox int64
	if err := db.Model(&models.OutboxEvent{}).Where("aggregate_id = ?", first.Version.ID).Count(&outbox).Error; err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outbox != 1 {
		t.Fatalf("reparse emitted %d outbox events, want 1", outbox)
	}
	wantKey := "reparse:doc-a:" + first.Version.ID + ":" + StageParse
	if first.Pipeline.IdempotencyKey != wantKey {
		t.Fatalf("idempotency key = %q, want %q", first.Pipeline.IdempotencyKey, wantKey)
	}
}

// Concurrent retries race between the lookup and the insert. The unique
// pipeline key plus the in-transaction recheck must still leave one run.
func TestConcurrentReparseCreatesOneRun(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	const workers = 4
	results := make(chan UploadResult, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := service.Reparse(ctx, principal, "doc-a")
			if err != nil {
				errs <- err
				return
			}
			results <- result
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reparse: %v", err)
	}
	var pipelineID, versionID string
	for result := range results {
		if pipelineID == "" {
			pipelineID, versionID = result.Pipeline.ID, result.Version.ID
			continue
		}
		if result.Pipeline.ID != pipelineID || result.Version.ID != versionID {
			t.Fatalf("concurrent retry created a new run: pipeline=%s version=%s, want %s/%s",
				result.Pipeline.ID, result.Version.ID, pipelineID, versionID)
		}
	}
	var pipelines int64
	if err := db.Model(&models.PipelineRun{}).Where("document_id = ?", "doc-a").Count(&pipelines).Error; err != nil {
		t.Fatalf("count pipelines: %v", err)
	}
	if pipelines != 1 {
		t.Fatalf("concurrent reparses produced %d pipeline runs, want 1", pipelines)
	}
}

// An index-mode switch must produce a distinct target version even when the
// source content is unchanged; otherwise deep indexing reuses the standard run.
func TestIndexModeReparseCreatesModeSpecificVersion(t *testing.T) {
	service, _, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	standard, err := service.reparseForIndexMode(ctx, principal, "doc-a", IndexModeStandard, "ver-1")
	if err != nil {
		t.Fatalf("standard reparse: %v", err)
	}
	deep, err := service.reparseForIndexMode(ctx, principal, "doc-a", IndexModeDeep, standard.Version.ID)
	if err != nil {
		t.Fatalf("deep reparse: %v", err)
	}
	if standard.Version.ID == deep.Version.ID || standard.Pipeline.ID == deep.Pipeline.ID {
		t.Fatalf("mode switch reused the run: standard=%s deep=%s", standard.Version.ID, deep.Version.ID)
	}
	repeat, err := service.reparseForIndexMode(ctx, principal, "doc-a", IndexModeDeep, standard.Version.ID)
	if err != nil {
		t.Fatalf("repeat deep reparse: %v", err)
	}
	if repeat.Version.ID != deep.Version.ID || repeat.Pipeline.ID != deep.Pipeline.ID {
		t.Fatalf("repeating a mode switch must reuse its run: got %s/%s want %s/%s",
			repeat.Version.ID, repeat.Pipeline.ID, deep.Version.ID, deep.Pipeline.ID)
	}
	if public, err := service.Reparse(ctx, principal, "doc-a"); err != nil {
		t.Fatalf("plain reparse: %v", err)
	} else if public.Version.ID == standard.Version.ID || public.Version.ID == deep.Version.ID {
		t.Fatalf("plain reparse must keep the content-only target version")
	}
}

func TestReparseRestartsAfterTerminalRunWhileCoalescingActiveRun(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	first, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("first reparse: %v", err)
	}
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", first.Pipeline.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("complete first pipeline: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", first.Version.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("complete first version: %v", err)
	}

	second, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("second reparse: %v", err)
	}
	if second.Pipeline.ID == first.Pipeline.ID || second.Version.ID == first.Version.ID {
		t.Fatalf("completed reparse was reused instead of starting a new version: %+v vs %+v", second, first)
	}
	if second.Version.Version != 3 {
		t.Fatalf("second version number = %d, want 3", second.Version.Version)
	}

	coalesced, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("coalesced reparse: %v", err)
	}
	if coalesced.Pipeline.ID != second.Pipeline.ID || coalesced.Version.ID != second.Version.ID {
		t.Fatalf("active reparse not coalesced: %+v vs %+v", coalesced, second)
	}

	if err := db.Model(&models.PipelineRun{}).Where("id = ?", second.Pipeline.ID).Update("status", StatusFailed).Error; err != nil {
		t.Fatalf("fail second pipeline: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", second.Version.ID).Update("status", StatusFailed).Error; err != nil {
		t.Fatalf("fail second version: %v", err)
	}

	third, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("third reparse after failed: %v", err)
	}
	if third.Pipeline.ID == second.Pipeline.ID || third.Version.ID == second.Version.ID || third.Version.Version != 4 {
		t.Fatalf("third reparse after failure = %+v", third)
	}
}

func TestReparseSkipsVersionCreatedByRebuildTables(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	ctx := context.Background()

	rebuilt, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("rebuild tables: %v", err)
	}
	if err := db.Model(&models.PipelineRun{}).Where("id = ?", rebuilt.Pipeline.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("complete rebuild pipeline: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", rebuilt.Version.ID).Update("status", StatusEvidenceReady).Error; err != nil {
		t.Fatalf("complete rebuild version: %v", err)
	}

	reparsed, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("reparse after rebuild: %v", err)
	}
	if reparsed.Version.ID == rebuilt.Version.ID {
		t.Fatalf("reparse collided with rebuild version %s", rebuilt.Version.ID)
	}
}

// Regression test: reparseVersion must reuse current.SourceObjectKey via Stat
// without buffering the full source file via Get or duplicating it via Put.
func TestReparseReusesSourceObjectKeyWithoutBuffering(t *testing.T) {
	service, _, objects := newReparseFixture(t)
	principal := ownerPrincipal()
	ctx := context.Background()

	beforeGets, _ := objects.counts()
	beforeKeys := len(objects.data)

	reparsed, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("Reparse: %v", err)
	}
	afterGets, _ := objects.counts()
	if afterGets != beforeGets {
		t.Fatalf("Reparse called objects.Get %d times, want 0 (must not buffer source object)", afterGets-beforeGets)
	}
	if reparsed.Version.SourceObjectKey != "source-key" {
		t.Fatalf("Reparse SourceObjectKey = %q, want reused %q", reparsed.Version.SourceObjectKey, "source-key")
	}
	if len(objects.data) != beforeKeys {
		t.Fatalf("Reparse duplicated source object in storage: keys before=%d after=%d", beforeKeys, len(objects.data))
	}
}

// Regression test: storeVersion sets SourceACLEnforced on newly generated IDs,
// upgrades it when requested on existing docs, and preserves true on normal
// re-uploads; concurrent version updates supersede the fresh LatestVersionID.
func TestStoreVersionSourceACLEnforcedAndSupersedeConsistency(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	// 1. New document with empty DocumentID honors SourceACLEnforced=true.
	created, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", Filename: "acl.txt", MimeType: "text/plain",
		Content: []byte("v1"), SourceACLEnforced: true,
	})
	if err != nil {
		t.Fatalf("upload v1: %v", err)
	}
	if !created.Document.SourceACLEnforced {
		t.Fatalf("expected SourceACLEnforced=true on created doc, got false")
	}

	// 2. Re-uploading a new version with SourceACLEnforced=false MUST preserve true.
	v2, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: created.Document.ID, Filename: "acl.txt",
		MimeType: "text/plain", Content: []byte("v2"), SourceACLEnforced: false,
	})
	if err != nil {
		t.Fatalf("upload v2: %v", err)
	}
	if !v2.Document.SourceACLEnforced {
		t.Fatalf("re-upload cleared SourceACLEnforced on existing document")
	}

	// 3. Connector IngestExternal with SourceACLEnforced=true upgrades an existing manual doc.
	upgraded, err := service.IngestExternal(ctx, ExternalUploadInput{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-a",
		Filename: "doc.txt", MimeType: "text/plain", Content: []byte("connector v2"),
		SourceACLEnforced: true, ActorID: "connector-1",
	})
	if err != nil {
		t.Fatalf("IngestExternal upgrade: %v", err)
	}
	if !upgraded.Document.SourceACLEnforced {
		t.Fatalf("IngestExternal failed to enable SourceACLEnforced on existing document")
	}

	// 4. Sequential rapid updates supersede the latest version every time (no orphaned active versions).
	v3, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: created.Document.ID, Filename: "acl.txt",
		MimeType: "text/plain", Content: []byte("v3"),
	})
	if err != nil {
		t.Fatalf("upload v3: %v", err)
	}
	var activeVersions int64
	if err := db.Model(&models.DocumentVersion{}).
		Where("document_id = ? AND status <> ?", created.Document.ID, StatusCancelled).
		Count(&activeVersions).Error; err != nil {
		t.Fatalf("count active versions: %v", err)
	}
	if activeVersions != 1 || v3.Document.LatestVersionID != v3.Version.ID {
		t.Fatalf("expected exactly 1 active version (%s), got active=%d latest=%s", v3.Version.ID, activeVersions, v3.Document.LatestVersionID)
	}
}

type statHookObjects struct {
	*memoryObjects
	onStat func()
}

func (s *statHookObjects) Stat(ctx context.Context, key string) (int64, error) {
	if s.onStat != nil {
		fn := s.onStat
		s.onStat = nil
		fn()
	}
	return s.memoryObjects.Stat(ctx, key)
}

// Regression test for S5: if a newer document version commits after reparseVersion
// loaded current, reparseVersion MUST return ErrConflict instead of superseding
// the newer version with stale source bytes.
func TestReparseVersionRejectsConcurrentNewerVersion(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	var newerVersionID string
	var uploadErr error
	service.objects = &statHookObjects{
		memoryObjects: objects,
		onStat: func() {
			newer, err := service.Upload(ctx, principal, UploadInput{
				KnowledgeBaseID: "kb-a", DocumentID: "doc-a", Filename: "doc.txt",
				MimeType: "text/plain", Content: []byte("newer upload payload"),
			})
			uploadErr = err
			newerVersionID = newer.Version.ID
		},
	}

	if _, err := service.Reparse(ctx, principal, "doc-a"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("Reparse racing with newer Upload = %v, want ErrConflict", err)
	}
	if uploadErr != nil {
		t.Fatalf("concurrent upload failed: %v", uploadErr)
	}
	var reloaded models.Document
	if err := db.First(&reloaded, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc: %v", err)
	}
	if reloaded.Status != StatusEvidenceReady || reloaded.LatestVersionID != "ver-1" {
		t.Fatalf("live version must stay active during shadow upload: status=%s latest=%s", reloaded.Status, reloaded.LatestVersionID)
	}
	var newerVer models.DocumentVersion
	if err := db.First(&newerVer, "id = ?", newerVersionID).Error; err != nil {
		t.Fatalf("reload newer shadow version: %v", err)
	}
	if newerVer.Status != StatusStored {
		t.Fatalf("newer shadow upload version status = %s, want STORED (untouched by rejected Reparse)", newerVer.Status)
	}
}

// P0-2 Regression: Reparsing an EVIDENCE_READY document must keep the live
// version searchable while the candidate runs and if the candidate fails, then
// atomically cut over and supersede the old version when StageIndex succeeds.
func TestReparseKeepsPreviousVersionSearchableUntilCutoverOrOnFailure(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	now := time.Now().UTC()
	if err := db.Create(&models.Chunk{
		ID: "chunk-live-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", Ordinal: 0, Content: "live searchable text",
		ContentHash: "h-live", Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live chunk: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-live-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", ContentHash: "h-live", ACLVersion: 1,
		Status: StatusEvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live package: %v", err)
	}

	reparsed, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("Reparse: %v", err)
	}

	// 1. Immediately after enqueuing Reparse, doc-a and ver-1 MUST remain live.
	var doc models.Document
	var oldVer models.DocumentVersion
	var liveChunk models.Chunk
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("load doc: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" {
		t.Fatalf("live document blacked out during reparse: status=%s latest=%s", doc.Status, doc.LatestVersionID)
	}
	if err := db.First(&oldVer, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load old version: %v", err)
	}
	if oldVer.Status != StatusEvidenceReady {
		t.Fatalf("old version superseded prematurely: status=%s", oldVer.Status)
	}
	if err := db.First(&liveChunk, "id = ?", "chunk-live-1").Error; err != nil {
		t.Fatalf("load live chunk: %v", err)
	}
	if liveChunk.Status != StatusEvidenceReady {
		t.Fatalf("live chunk marked stale prematurely: status=%s", liveChunk.Status)
	}

	// 2. If the candidate fails, doc-a and ver-1 STILL remain live and searchable.
	if err := failStageRecords(db, Task{
		Envelope: Envelope{
			TenantID: "tenant-a", PipelineRunID: reparsed.Pipeline.ID,
			DocumentVersionID: reparsed.Version.ID, IdempotencyKey: reparsed.Stages[0].IdempotencyKey,
		},
	}, "ocr_unavailable", "simulated parse failure", now); err != nil {
		t.Fatalf("failStageRecords: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after failed reparse: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" {
		t.Fatalf("failed reparse broke live document: status=%s latest=%s", doc.Status, doc.LatestVersionID)
	}
	// A transient failure on the newest shadow candidate must STILL pass isCurrent
	// so Asynq retries and operator RetryDeadLetter execute rather than being swallowed.
	retryWorker := NewPipelineWorker(db, objects, nil, nil, &recordingIndexWriter{}, nil, 0)
	stillCurrent, err := retryWorker.isCurrent(ctx, Task{
		Stage: StageParse,
		Envelope: Envelope{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: reparsed.Version.ID, PipelineRunID: reparsed.Pipeline.ID,
		},
	})
	if err != nil {
		t.Fatalf("isCurrent after transient shadow failure: %v", err)
	}
	if !stillCurrent {
		t.Fatalf("transiently failed latest shadow candidate must remain current for retries")
	}

	// 3. A subsequent successful reparse supersedes the failed shadow candidate
	// and cuts over atomically at StageIndex.
	reparsed2, err := service.Reparse(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("second Reparse: %v", err)
	}
	staleAfterNewer, err := retryWorker.isCurrent(ctx, Task{
		Stage: StageParse,
		Envelope: Envelope{
			TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: reparsed.Version.ID, PipelineRunID: reparsed.Pipeline.ID,
		},
	})
	if err != nil {
		t.Fatalf("isCurrent on superseded failed shadow candidate: %v", err)
	}
	if staleAfterNewer {
		t.Fatalf("older failed shadow candidate must become stale once a newer reparse exists")
	}
	// Seed embedded chunks on candidate version and execute StageIndex.
	if err := db.Create(&models.Chunk{
		ID: "cand-parent", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: reparsed2.Version.ID, Ordinal: 0, Content: "new text",
		ContentHash: "h-new-p", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed candidate parent: %v", err)
	}
	parentID := "cand-parent"
	if err := db.Create(&models.Chunk{
		ID: "cand-child", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: reparsed2.Version.ID, ParentID: parentID, Ordinal: 0, Content: "new text",
		ContentHash: "h-new-c", Status: StatusEmbedded, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed candidate child: %v", err)
	}
	writer := &recordingIndexWriter{}
	worker := NewPipelineWorker(db, objects, nil, nil, writer, nil, 0)
	if err := worker.index(ctx, Task{
		Stage: StageIndex,
		Envelope: Envelope{
			SchemaVersion: SchemaTask,
			TenantID:      "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: reparsed2.Version.ID, PipelineRunID: reparsed2.Pipeline.ID,
			IdempotencyKey: reparsed2.Pipeline.ID + ":" + StageIndex,
		},
	}); err != nil {
		t.Fatalf("candidate StageIndex cutover: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after cutover: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != reparsed2.Version.ID {
		t.Fatalf("StageIndex failed to atomically cut over: status=%s latest=%s want %s", doc.Status, doc.LatestVersionID, reparsed2.Version.ID)
	}
	if err := db.First(&oldVer, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("reload old version after cutover: %v", err)
	}
	if oldVer.Status != StatusCancelled || oldVer.ErrorCode != "superseded" {
		t.Fatalf("old version not superseded after cutover: status=%s code=%s", oldVer.Status, oldVer.ErrorCode)
	}
}

// NEW-P0-5 Regression: RebuildTables on an EVIDENCE_READY document must build
// a shadow candidate version so live chunks, EvidencePackage, and Parquet remain
// queryable throughout rebuild and on failure, cutting over atomically at StageIndex.
func TestRebuildTablesKeepsPreviousVersionAndTablesLiveUntilCutoverOrOnFailure(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	now := time.Now().UTC()
	if err := db.Create(&models.Chunk{
		ID: "chunk-tbl-live", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", Ordinal: 0, Content: "live table summary",
		ContentHash: "h-tbl-live", Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live chunk: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-tbl-live", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", ContentHash: "h-tbl-live", ACLVersion: 1,
		Status: StatusEvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live package: %v", err)
	}

	rebuilt, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("RebuildTables: %v", err)
	}
	if rebuilt.Version.ID == "ver-1" {
		t.Fatalf("RebuildTables reused live version ver-1 in place (would wipe live Parquet/chunks)")
	}

	// 1. Live version and chunks stay EVIDENCE_READY while rebuild runs.
	var doc models.Document
	var liveVer models.DocumentVersion
	var liveChunk models.Chunk
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("load doc: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" {
		t.Fatalf("RebuildTables blacked out live doc: status=%s latest=%s", doc.Status, doc.LatestVersionID)
	}
	if err := db.First(&liveVer, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load live ver: %v", err)
	}
	if liveVer.Status != StatusEvidenceReady {
		t.Fatalf("live version superseded prematurely during rebuild: status=%s", liveVer.Status)
	}
	if err := db.First(&liveChunk, "id = ?", "chunk-tbl-live").Error; err != nil {
		t.Fatalf("load live chunk: %v", err)
	}
	if liveChunk.Status != StatusEvidenceReady {
		t.Fatalf("live chunk marked stale prematurely during rebuild: status=%s", liveChunk.Status)
	}

	// 2. If rebuild fails, live version remains untouched and queryable.
	if err := failStageRecords(db, Task{
		Envelope: Envelope{
			TenantID: "tenant-a", PipelineRunID: rebuilt.Pipeline.ID,
			DocumentVersionID: rebuilt.Version.ID, IdempotencyKey: rebuilt.Stages[0].IdempotencyKey,
		},
	}, "tablehouse_error", "simulated rebuild failure", now); err != nil {
		t.Fatalf("failStageRecords: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after rebuild failure: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" {
		t.Fatalf("failed rebuild broke live doc: status=%s latest=%s", doc.Status, doc.LatestVersionID)
	}

	// 3. Subsequent rebuild succeeds and cuts over atomically at StageIndex.
	rebuilt2, err := service.RebuildTables(ctx, principal, "doc-a")
	if err != nil {
		t.Fatalf("second RebuildTables: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "tbl-cand-p", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: rebuilt2.Version.ID, Ordinal: 0, Content: "rebuilt table",
		ContentHash: "h-r-p", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed parent chunk: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "tbl-cand-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: rebuilt2.Version.ID, ParentID: "tbl-cand-p", Ordinal: 0, Content: "rebuilt table",
		ContentHash: "h-r-c", Status: StatusEmbedded, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed child chunk: %v", err)
	}
	worker := NewPipelineWorker(db, objects, nil, nil, &recordingIndexWriter{}, nil, 0)
	if err := worker.index(ctx, Task{
		Stage: StageIndex,
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: rebuilt2.Version.ID, PipelineRunID: rebuilt2.Pipeline.ID,
			IdempotencyKey: rebuilt2.Pipeline.ID + ":" + StageIndex,
		},
	}); err != nil {
		t.Fatalf("rebuild StageIndex cutover: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after rebuild cutover: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != rebuilt2.Version.ID {
		t.Fatalf("StageIndex failed to cut over rebuilt version: status=%s latest=%s want %s", doc.Status, doc.LatestVersionID, rebuilt2.Version.ID)
	}
	if err := db.First(&liveVer, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("reload old ver: %v", err)
	}
	if liveVer.Status != StatusCancelled {
		t.Fatalf("old ver status after rebuild cutover = %s, want CANCELLED", liveVer.Status)
	}
}

// NEW-P0-5 Regression: Uploading a new version of an EVIDENCE_READY document
// must keep the live version and its chunks searchable during processing and on
// failure, cancel superseded in-flight shadow uploads on rapid updates, and cut
// over atomically at StageIndex.
func TestUploadNewVersionKeepsPreviousVersionLiveUntilCutoverOrOnFailure(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()

	now := time.Now().UTC()
	if err := db.Create(&models.Chunk{
		ID: "chunk-up-live", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", Ordinal: 0, Content: "v1 searchable text",
		ContentHash: "h-up-live", Status: StatusEvidenceReady, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live chunk: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-up-live", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", ContentHash: "h-up-live", ACLVersion: 1,
		Status: StatusEvidenceReady, PackageJSON: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed live package: %v", err)
	}

	v2, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: "doc-a", Filename: "doc.txt",
		MimeType: "text/plain", Content: []byte("v2 replacement content"),
	})
	if err != nil {
		t.Fatalf("upload v2: %v", err)
	}

	// 1. Live v1 remains EVIDENCE_READY and searchable while v2 is processing.
	var doc models.Document
	var v1 models.DocumentVersion
	var liveChunk models.Chunk
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("load doc: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" {
		t.Fatalf("new-version upload blacked out live doc: status=%s latest=%s", doc.Status, doc.LatestVersionID)
	}
	if err := db.First(&v1, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("load v1: %v", err)
	}
	if v1.Status != StatusEvidenceReady {
		t.Fatalf("v1 superseded prematurely: status=%s", v1.Status)
	}
	if err := db.First(&liveChunk, "id = ?", "chunk-up-live").Error; err != nil {
		t.Fatalf("load live chunk: %v", err)
	}
	if liveChunk.Status != StatusEvidenceReady {
		t.Fatalf("v1 chunk marked stale prematurely: status=%s", liveChunk.Status)
	}

	// 2. Rapidly uploading v3 (with a new filename & MIME type) cancels
	// in-flight shadow v2 without disturbing live v1's content or metadata.
	v3, err := service.Upload(ctx, principal, UploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: "doc-a", Filename: "doc-v3.md",
		MimeType: "text/markdown", Content: []byte("# v3 replacement content"),
	})
	if err != nil {
		t.Fatalf("upload v3: %v", err)
	}
	var v2Row models.DocumentVersion
	if err := db.First(&v2Row, "id = ?", v2.Version.ID).Error; err != nil {
		t.Fatalf("load v2: %v", err)
	}
	if v2Row.Status != StatusCancelled {
		t.Fatalf("superseded in-flight shadow v2 status = %s, want CANCELLED", v2Row.Status)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after v3: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != "ver-1" || doc.Filename != "doc.txt" || doc.MimeType != "text/plain" {
		t.Fatalf("v3 upload disturbed live v1 before cutover: status=%s latest=%s filename=%s mime=%s", doc.Status, doc.LatestVersionID, doc.Filename, doc.MimeType)
	}

	// 3. StageIndex on v3 atomically switches LatestVersionID, filename,
	// mime_type, and supersedes v1.
	if err := db.Create(&models.Chunk{
		ID: "v3-p", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: v3.Version.ID, Ordinal: 0, Content: "v3 content",
		ContentHash: "h-v3-p", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed v3 parent: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "v3-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: v3.Version.ID, ParentID: "v3-p", Ordinal: 0, Content: "v3 content",
		ContentHash: "h-v3-c", Status: StatusEmbedded, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed v3 child: %v", err)
	}
	worker := NewPipelineWorker(db, objects, nil, nil, &recordingIndexWriter{}, nil, 0)
	if err := worker.index(ctx, Task{
		Stage: StageIndex,
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: v3.Version.ID, PipelineRunID: v3.Pipeline.ID,
			IdempotencyKey: v3.Pipeline.ID + ":" + StageIndex,
		},
	}); err != nil {
		t.Fatalf("v3 StageIndex cutover: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after v3 cutover: %v", err)
	}
	if doc.Status != StatusEvidenceReady || doc.LatestVersionID != v3.Version.ID || doc.Filename != "doc-v3.md" || doc.MimeType != "text/markdown" {
		t.Fatalf("v3 StageIndex failed cutover: status=%s latest=%s filename=%s mime=%s want %s/doc-v3.md/text/markdown",
			doc.Status, doc.LatestVersionID, doc.Filename, doc.MimeType, v3.Version.ID)
	}
	if err := db.First(&v1, "id = ?", "ver-1").Error; err != nil {
		t.Fatalf("reload v1 after cutover: %v", err)
	}
	if v1.Status != StatusCancelled || v1.ErrorCode != "superseded" {
		t.Fatalf("v1 not superseded after v3 cutover: status=%s code=%s", v1.Status, v1.ErrorCode)
	}
}

func TestShadowUploadPreservesChineseAndSpaceFilenamesAcrossCutover(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()
	now := time.Now().UTC()

	// Seed initial EVIDENCE_READY document named report_v1.pdf.
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{
		"filename": "report_v1.pdf", "mime_type": "application/pdf",
	}).Error; err != nil {
		t.Fatalf("seed report_v1.pdf: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
		"filename": "report_v1.pdf", "mime_type": "application/pdf",
		"source_object_key": "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a/versions/ver-1/source/report_v1.pdf",
	}).Error; err != nil {
		t.Fatalf("seed ver-1 filename: %v", err)
	}

	cutOver := func(t *testing.T, upload UploadResult, tag string) {
		t.Helper()
		pID := "p-" + tag
		cID := "c-" + tag
		if err := db.Create(&models.Chunk{
			ID: pID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentVersionID: upload.Version.ID, Ordinal: 0, Content: "body " + tag,
			ContentHash: "hp-" + tag, Status: StatusParent, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed parent %s: %v", tag, err)
		}
		if err := db.Create(&models.Chunk{
			ID: cID, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentVersionID: upload.Version.ID, ParentID: pID, Ordinal: 0, Content: "body " + tag,
			ContentHash: "hc-" + tag, Status: StatusEmbedded, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed child %s: %v", tag, err)
		}
		worker := NewPipelineWorker(db, objects, nil, nil, &recordingIndexWriter{}, nil, 0)
		if err := worker.index(ctx, Task{
			Stage: StageIndex,
			Envelope: Envelope{
				SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				DocumentID: "doc-a", DocumentVersionID: upload.Version.ID, PipelineRunID: upload.Pipeline.ID,
				IdempotencyKey: upload.Pipeline.ID + ":" + StageIndex,
			},
		}); err != nil {
			t.Fatalf("StageIndex cutover %s: %v", tag, err)
		}
	}

	cases := []struct {
		tag      string
		filename string
		body     string
	}{
		{"cjk1", "2026年财报.pdf", "%PDF-1.4 cjk1"},
		{"space", "Q3 Report.pdf", "%PDF-1.4 space"},
		{"cjk2", "财务报告.pdf", "%PDF-1.4 cjk2"},
		// Uploading a purely-CJK filename over another purely-CJK filename: both
		// S3 object keys sanitize to `_.pdf`, yet documents.filename MUST update.
		{"cjk3", "审计报告.pdf", "%PDF-1.4 cjk3"},
	}

	prevFilename := "report_v1.pdf"
	for _, tc := range cases {
		uploaded, err := service.Upload(ctx, principal, UploadInput{
			KnowledgeBaseID: "kb-a", DocumentID: "doc-a",
			Filename: tc.filename, MimeType: "application/pdf",
			Content: []byte(tc.body),
		})
		if err != nil {
			t.Fatalf("upload %s (%s): %v", tc.tag, tc.filename, err)
		}
		if uploaded.Version.Filename != tc.filename || uploaded.Version.MimeType != "application/pdf" {
			t.Fatalf("%s version persisted filename=%q mime=%q, want %q / application/pdf",
				tc.tag, uploaded.Version.Filename, uploaded.Version.MimeType, tc.filename)
		}
		// Before cutover, live document filename remains unchanged.
		var beforeDoc models.Document
		if err := db.First(&beforeDoc, "id = ?", "doc-a").Error; err != nil {
			t.Fatalf("reload doc before %s cutover: %v", tc.tag, err)
		}
		if beforeDoc.Filename != prevFilename {
			t.Fatalf("before %s cutover filename = %q, want live %q", tc.tag, beforeDoc.Filename, prevFilename)
		}

		cutOver(t, uploaded, tc.tag)

		var afterDoc models.Document
		if err := db.First(&afterDoc, "id = ?", "doc-a").Error; err != nil {
			t.Fatalf("reload doc after %s cutover: %v", tc.tag, err)
		}
		if afterDoc.Filename != tc.filename || afterDoc.MimeType != "application/pdf" {
			t.Fatalf("after %s cutover filename=%q mime=%q, want %q / application/pdf",
				tc.tag, afterDoc.Filename, afterDoc.MimeType, tc.filename)
		}
		prevFilename = tc.filename
	}
}

func TestReparseForIndexModeDoesNotMutateLiveDocumentBeforeCutover(t *testing.T) {
	service, db, objects := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()
	now := time.Now().UTC()

	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Update("index_mode", IndexModeStandard).Error; err != nil {
		t.Fatalf("seed document index_mode: %v", err)
	}
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
		"index_mode": IndexModeStandard, "storage_mode": StorageModeFull,
	}).Error; err != nil {
		t.Fatalf("seed version index_mode: %v", err)
	}

	switched, err := service.SetIndexMode(ctx, principal, "doc-a", IndexModeDeep)
	if err != nil {
		t.Fatalf("SetIndexMode(deep): %v", err)
	}
	if switched.Version.IndexMode != IndexModeDeep {
		t.Fatalf("candidate version index_mode = %q, want %q", switched.Version.IndexMode, IndexModeDeep)
	}
	var doc models.Document
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc: %v", err)
	}
	if doc.IndexMode != IndexModeStandard || doc.LatestVersionID != "ver-1" {
		t.Fatalf("live doc index_mode mutated before cutover: index_mode=%q latest=%q", doc.IndexMode, doc.LatestVersionID)
	}

	// Simulate StageIndex cutover -> documents.index_mode now flips atomically to deep.
	if err := db.Create(&models.Chunk{
		ID: "im-p", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: switched.Version.ID, Ordinal: 0, Content: "deep table",
		ContentHash: "h-im-p", Status: StatusParent, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed parent: %v", err)
	}
	if err := db.Create(&models.Chunk{
		ID: "im-c", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: switched.Version.ID, ParentID: "im-p", Ordinal: 0, Content: "deep table",
		ContentHash: "h-im-c", Status: StatusEmbedded, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed child: %v", err)
	}
	worker := NewPipelineWorker(db, objects, nil, nil, &recordingIndexWriter{}, nil, 0)
	if err := worker.index(ctx, Task{
		Stage: StageIndex,
		Envelope: Envelope{
			SchemaVersion: SchemaTask, TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			DocumentID: "doc-a", DocumentVersionID: switched.Version.ID, PipelineRunID: switched.Pipeline.ID,
			IdempotencyKey: switched.Pipeline.ID + ":" + StageIndex,
		},
	}); err != nil {
		t.Fatalf("StageIndex cutover: %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc after cutover: %v", err)
	}
	if doc.IndexMode != IndexModeDeep || doc.LatestVersionID != switched.Version.ID {
		t.Fatalf("after cutover doc index_mode=%q latest=%q, want deep/%s", doc.IndexMode, doc.LatestVersionID, switched.Version.ID)
	}
}

func TestActivateVersionRestoresFilenameMimeTypeAndIndexMode(t *testing.T) {
	service, db, _ := newReparseFixture(t)
	ctx := context.Background()
	principal := ownerPrincipal()
	now := time.Now().UTC()

	const docxMime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

	// v1 is a superseded .pdf version indexed in standard mode (with ready package).
	if err := db.Model(&models.DocumentVersion{}).Where("id = ?", "ver-1").Updates(map[string]any{
		"filename":   "report_v1.pdf",
		"mime_type":  "application/pdf",
		"index_mode": IndexModeStandard,
		"status":     StatusCancelled,
	}).Error; err != nil {
		t.Fatalf("update ver-1: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-v1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-1", ContentHash: "h-v1", ACLVersion: 1,
		Status: StatusStale, PackageJSON: "{}", PublishedAt: &now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pkg-v1: %v", err)
	}

	// v2 is the current live .docx version indexed in deep mode.
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-2", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 2, ContentHash: "h-v2", SizeBytes: 64, SourceObjectKey: "source-key-v2",
		Filename: "report_v2.docx", MimeType: docxMime, IndexMode: IndexModeDeep,
		Status: StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed ver-2: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-v2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-2", ContentHash: "h-v2", ACLVersion: 1,
		Status: StatusEvidenceReady, PackageJSON: "{}", PublishedAt: &now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pkg-v2: %v", err)
	}
	if err := db.Model(&models.Document{}).Where("id = ?", "doc-a").Updates(map[string]any{
		"filename":          "report_v2.docx",
		"mime_type":         docxMime,
		"index_mode":        IndexModeDeep,
		"latest_version_id": "ver-2",
		"status":            StatusEvidenceReady,
	}).Error; err != nil {
		t.Fatalf("seed doc-a on v2: %v", err)
	}

	// Roll back from v2 (.docx, deep) -> v1 (.pdf, standard).
	view, err := service.ActivateVersion(ctx, principal, "doc-a", "ver-1")
	if err != nil {
		t.Fatalf("ActivateVersion(ver-1): %v", err)
	}
	if view.Document.LatestVersionID != "ver-1" || view.Document.Filename != "report_v1.pdf" ||
		view.Document.MimeType != "application/pdf" || view.Document.IndexMode != IndexModeStandard {
		t.Fatalf("returned DocumentView after rollback = %+v, want ver-1 / report_v1.pdf / application/pdf / standard", view.Document)
	}
	var doc models.Document
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc-a: %v", err)
	}
	if doc.LatestVersionID != "ver-1" || doc.Filename != "report_v1.pdf" ||
		doc.MimeType != "application/pdf" || doc.IndexMode != IndexModeStandard {
		t.Fatalf("persisted doc after rollback = filename:%q mime:%q index_mode:%q latest:%q, want report_v1.pdf / application/pdf / standard / ver-1",
			doc.Filename, doc.MimeType, doc.IndexMode, doc.LatestVersionID)
	}

	// Roll back to a version whose mime_type is blank -> mime_type is inferred from filename.
	if err := db.Create(&models.DocumentVersion{
		ID: "ver-3", DocumentID: "doc-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 3, ContentHash: "h-v3", SizeBytes: 32, SourceObjectKey: "source-key-v3",
		Filename: "notes.md", MimeType: "", IndexMode: IndexModeLexical,
		Status: StatusCancelled, ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed ver-3: %v", err)
	}
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-v3", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentVersionID: "ver-3", ContentHash: "h-v3", ACLVersion: 1,
		Status: StatusStale, PackageJSON: "{}", PublishedAt: &now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed pkg-v3: %v", err)
	}
	if _, err := service.ActivateVersion(ctx, principal, "doc-a", "ver-3"); err != nil {
		t.Fatalf("ActivateVersion(ver-3): %v", err)
	}
	if err := db.First(&doc, "id = ?", "doc-a").Error; err != nil {
		t.Fatalf("reload doc-a after ver-3: %v", err)
	}
	if doc.LatestVersionID != "ver-3" || doc.Filename != "notes.md" ||
		doc.MimeType != "text/markdown" || doc.IndexMode != IndexModeLexical {
		t.Fatalf("persisted doc after inferred-mime rollback = filename:%q mime:%q index_mode:%q latest:%q, want notes.md / text/markdown / lexical / ver-3",
			doc.Filename, doc.MimeType, doc.IndexMode, doc.LatestVersionID)
	}
}

type cancellingPrefixUpdaterIndex struct {
	cancel context.CancelFunc
	calls  int
}

func (u *cancellingPrefixUpdaterIndex) WriteEmbeddings(context.Context, string, string, []EmbeddingRecord) error {
	return nil
}
func (u *cancellingPrefixUpdaterIndex) IndexChunks(context.Context, string, []ChunkDocument) error {
	return nil
}
func (u *cancellingPrefixUpdaterIndex) DeleteVersion(context.Context, string) error { return nil }
func (u *cancellingPrefixUpdaterIndex) IndexVersion(context.Context, string) error  { return nil }
func (u *cancellingPrefixUpdaterIndex) UpdateFolderPathPrefix(context.Context, string, string, string, string) error {
	u.calls++
	if u.cancel != nil {
		u.cancel()
	}
	return errors.New("prefix update transient failure")
}

func TestRefreshMovedFolderIndexLogsActualAttemptsOnContextCancel(t *testing.T) {
	service, _, _ := newReparseFixture(t)
	prevMax := folderPrefixUpdateMaxAttempts
	prevBackoff := folderPrefixUpdateBaseBackoff
	folderPrefixUpdateMaxAttempts = 3
	folderPrefixUpdateBaseBackoff = 50 * time.Millisecond
	t.Cleanup(func() {
		folderPrefixUpdateMaxAttempts = prevMax
		folderPrefixUpdateBaseBackoff = prevBackoff
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spy := &cancellingPrefixUpdaterIndex{cancel: cancel}
	service.SetIndexWriter(spy)

	var buf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	service.refreshMovedFolderIndex(ctx, "tenant-a", "kb-a", "/old/", "/new/")

	if spy.calls != 1 {
		t.Fatalf("UpdateFolderPathPrefix calls = %d, want 1", spy.calls)
	}
	logged := buf.String()
	if !strings.Contains(logged, "attempts=1") {
		t.Fatalf("expected warning log to report actual attempts=1, got: %s", logged)
	}
}
