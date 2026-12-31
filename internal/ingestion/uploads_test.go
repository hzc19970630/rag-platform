package ingestion

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type memoryMultipart struct {
	mu        sync.Mutex
	objects   *memoryObjects
	uploads   map[string]*memoryMultipartUpload
	next      int
	aborted   []string
	completed int
}

type memoryMultipartUpload struct {
	key   string
	parts map[int][]byte
}

func newMemoryMultipart(objects *memoryObjects) *memoryMultipart {
	return &memoryMultipart{objects: objects, uploads: map[string]*memoryMultipartUpload{}}
}

func (m *memoryMultipart) NewMultipart(_ context.Context, key, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	id := "mp-" + string(rune('a'+m.next-1))
	m.uploads[id] = &memoryMultipartUpload{key: key, parts: map[int][]byte{}}
	return id, nil
}

func (m *memoryMultipart) PutPart(_ context.Context, key, uploadID string, part int, body io.Reader, size int64) (MultipartPart, error) {
	content, err := io.ReadAll(body)
	if err != nil {
		return MultipartPart{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	upload, ok := m.uploads[uploadID]
	if !ok || upload.key != key {
		return MultipartPart{}, apperror.ErrNotFound
	}
	if int64(len(content)) != size {
		return MultipartPart{}, apperror.Invalidf("part size mismatch")
	}
	upload.parts[part] = content
	return MultipartPart{Number: part, Size: size, ETag: "etag"}, nil
}

func (m *memoryMultipart) PresignPart(_ context.Context, key, uploadID string, part int, _ time.Duration) (string, error) {
	return "https://storage.example/" + uploadID + "/" + key + "?part=" + string(rune('0'+part)), nil
}

func (m *memoryMultipart) ListParts(_ context.Context, key, uploadID string) ([]MultipartPart, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	upload, ok := m.uploads[uploadID]
	if !ok || upload.key != key {
		return nil, apperror.ErrNotFound
	}
	parts := make([]MultipartPart, 0, len(upload.parts))
	for number, content := range upload.parts {
		parts = append(parts, MultipartPart{Number: number, Size: int64(len(content)), ETag: "etag"})
	}
	return parts, nil
}

func (m *memoryMultipart) CompleteMultipart(_ context.Context, key, uploadID string, _ []MultipartPart) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	upload, ok := m.uploads[uploadID]
	if !ok || upload.key != key {
		return 0, apperror.ErrNotFound
	}
	composed := []byte{}
	for number := 1; number <= len(upload.parts); number++ {
		composed = append(composed, upload.parts[number]...)
	}
	_ = m.objects.Put(context.Background(), key, composed, "text/plain")
	delete(m.uploads, uploadID)
	m.completed++
	return int64(len(composed)), nil
}

func (m *memoryMultipart) AbortMultipart(_ context.Context, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.aborted = append(m.aborted, uploadID)
	delete(m.uploads, uploadID)
	return nil
}

func (m *memoryMultipart) abortedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.aborted)
}

func newUploadFixture(t *testing.T, support UploadSupport) (*Service, *gorm.DB, *memoryMultipart, authz.Principal) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.UploadSession{}, &models.User{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("migrate upload tables: %v", err)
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
	objects := &memoryObjects{data: map[string][]byte{}}
	service := NewService(db, authorizer, objects, nil, 64<<20, 30, Quota{})
	if support.Multipart == nil {
		support.Multipart = newMemoryMultipart(objects)
	}
	service.SetUploadSupport(support)
	return service, db, support.Multipart.(*memoryMultipart), authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
}

func TestCreateUploadSessionReservesQuotaAndSignsParts(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{Direct: true, PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	result, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 10, IdempotencyKey: "key-1",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if result.Session.Transport != uploadTransportDirect || result.Session.PartCount != 3 || result.Session.Status != uploadStatusPending {
		t.Fatalf("session = %+v", result.Session)
	}
	if len(result.Parts) != 3 || result.Parts[0].SizeBytes != 4 || result.Parts[2].SizeBytes != 2 {
		t.Fatalf("parts = %+v", result.Parts)
	}
	for _, part := range result.Parts {
		if part.URL == "" {
			t.Fatalf("direct transport must sign every part: %+v", part)
		}
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", result.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.ReservedBytes != 10 || stored.MultipartUploadID == "" {
		t.Fatalf("stored session = %+v", stored)
	}
	if multipart.next != 1 {
		t.Fatalf("multipart uploads = %d, want 1", multipart.next)
	}
}

func TestCreateUploadSessionIsIdempotent(t *testing.T) {
	service, _, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	input := CreateUploadInput{KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "same-key"}
	first, err := service.CreateUploadSession(context.Background(), principal, input)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	second, err := service.CreateUploadSession(context.Background(), principal, input)
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if first.Session.ID != second.Session.ID {
		t.Fatalf("idempotent create returned %s then %s", first.Session.ID, second.Session.ID)
	}
	if multipart.next != 1 {
		t.Fatalf("multipart uploads = %d, want 1", multipart.next)
	}
}

func TestCreateUploadSessionEnforcesActiveLimit(t *testing.T) {
	service, _, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 1, MaxActivePerKB: 1})
	if _, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "one",
	}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "b.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "two",
	})
	if !errors.Is(err, apperror.ErrRateLimited) {
		t.Fatalf("second create error = %v, want rate limited", err)
	}
}

func TestPutUploadPartValidatesSizeAndReportsProgress(t *testing.T) {
	service, _, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	created, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "parts",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Session.Transport != uploadTransportProxy {
		t.Fatalf("transport = %s, want proxy", created.Session.Transport)
	}
	if _, err := service.PutUploadPart(context.Background(), principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("put part: %v", err)
	}
	if _, err := service.PutUploadPart(context.Background(), principal, created.Session.ID, 1, bytes.NewReader([]byte("ab")), 2); err == nil {
		t.Fatal("a part with the wrong size must be rejected")
	}
	status, err := service.GetUploadSession(context.Background(), principal, created.Session.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if !status.Parts[0].Uploaded || status.Parts[1].Uploaded {
		t.Fatalf("parts after one upload = %+v", status.Parts)
	}
	if status.Session.Status != uploadStatusUploading {
		t.Fatalf("status = %s, want uploading", status.Session.Status)
	}
}

func TestAbortUploadSessionIsIdempotent(t *testing.T) {
	service, _, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	created, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "abort",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := service.AbortUploadSession(context.Background(), principal, created.Session.ID); err != nil {
			t.Fatalf("abort attempt %d: %v", attempt, err)
		}
	}
	if multipart.abortedCount() != 1 {
		t.Fatalf("aborted calls = %d, want 1", multipart.abortedCount())
	}
	status, err := service.GetUploadSession(context.Background(), principal, created.Session.ID)
	if err != nil {
		t.Fatalf("get aborted session: %v", err)
	}
	if status.Session.Status != uploadStatusAborted {
		t.Fatalf("status = %s, want aborted", status.Session.Status)
	}
}

func TestExpireUploadSessionsAbortsAndReleasesSlot(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 1, MaxActivePerKB: 1})
	created, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "expire",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	past := time.Now().UTC().Add(-time.Minute)
	if err := db.Model(&models.UploadSession{}).Where("id = ?", created.Session.ID).Update("expires_at", past).Error; err != nil {
		t.Fatalf("age session: %v", err)
	}
	expired, err := service.ExpireUploadSessions(context.Background(), time.Now().UTC(), 10)
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if expired != 1 || multipart.abortedCount() != 1 {
		t.Fatalf("expired = %d, aborted = %d", expired, multipart.abortedCount())
	}
	// The reservation no longer counts, so the next session fits the same cap.
	if _, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "b.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "after-expire",
	}); err != nil {
		t.Fatalf("create after expiry: %v", err)
	}
}

func TestCompleteUploadSessionRegistersOnceAndIsIdempotent(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "complete",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 2, bytes.NewReader([]byte("ef")), 2); err != nil {
		t.Fatalf("part 2: %v", err)
	}
	result, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "req-1", "trace-1")
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if result.Document.ID != created.Session.DocumentID || result.Version.ID != created.Session.VersionID {
		t.Fatalf("registered ids = %s/%s, session ids = %s/%s", result.Document.ID, result.Version.ID, created.Session.DocumentID, created.Session.VersionID)
	}
	if result.Version.SizeBytes != 6 {
		t.Fatalf("version size = %d", result.Version.SizeBytes)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusCompleted || stored.ResultPipelineID != result.Pipeline.ID || stored.MultipartUploadID != "" {
		t.Fatalf("settled session = %+v", stored)
	}
	var outbox, documents int64
	db.Model(&models.OutboxEvent{}).Count(&outbox)
	db.Model(&models.Document{}).Count(&documents)
	if outbox != 1 || documents != 1 {
		t.Fatalf("outbox=%d documents=%d", outbox, documents)
	}
	if content := multipart.objects.data[stored.ObjectKey]; string(content) != "abcdef" {
		t.Fatalf("composed object = %q", content)
	}

	replayed, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "req-2", "trace-2")
	if err != nil {
		t.Fatalf("replay complete: %v", err)
	}
	if replayed.Version.ID != result.Version.ID {
		t.Fatalf("replay version = %s, want %s", replayed.Version.ID, result.Version.ID)
	}
	db.Model(&models.OutboxEvent{}).Count(&outbox)
	if outbox != 1 {
		t.Fatalf("replay enqueued again: outbox=%d", outbox)
	}
}

func TestCompleteUploadSessionRejectsMissingPartsAndKeepsReservation(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "incomplete",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if _, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "", ""); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("complete error = %v, want missing parts", err)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusUploading {
		t.Fatalf("status = %s, want uploading after failed complete", stored.Status)
	}
	var outbox int64
	db.Model(&models.OutboxEvent{}).Count(&outbox)
	if outbox != 0 {
		t.Fatalf("failed complete enqueued parse: outbox=%d", outbox)
	}
}

func TestCompleteUploadSessionDuplicateContentReusesVersion(t *testing.T) {
	service, _, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	first, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "duplicate-1",
	})
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, first.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("first part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, first.Session.ID, 2, bytes.NewReader([]byte("ef")), 2); err != nil {
		t.Fatalf("first part 2: %v", err)
	}
	original, err := service.CompleteUploadSession(ctx, principal, first.Session.ID, "", "")
	if err != nil {
		t.Fatalf("complete first: %v", err)
	}
	replacement, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", DocumentID: original.Document.ID, Filename: "a.txt", MimeType: "text/plain",
		SizeBytes: 6, IdempotencyKey: "duplicate-2",
	})
	if err != nil {
		t.Fatalf("create replacement: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, replacement.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("replacement part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, replacement.Session.ID, 2, bytes.NewReader([]byte("ef")), 2); err != nil {
		t.Fatalf("replacement part 2: %v", err)
	}
	duplicate, err := service.CompleteUploadSession(ctx, principal, replacement.Session.ID, "", "")
	if err != nil {
		t.Fatalf("complete replacement: %v", err)
	}
	if duplicate.Version.ID != original.Version.ID {
		t.Fatalf("duplicate version = %s, want %s", duplicate.Version.ID, original.Version.ID)
	}
	if _, err := multipart.objects.Stat(ctx, replacement.Session.ObjectKey); err == nil {
		t.Fatal("duplicate upload object must be removed")
	}
	get, err := service.GetUploadSession(ctx, principal, replacement.Session.ID)
	if err != nil {
		t.Fatalf("get replacement session: %v", err)
	}
	if get.Session.Status != uploadStatusCompleted || get.Session.ResultVersionID != original.Version.ID {
		t.Fatalf("replacement session = %+v", get.Session)
	}
}

func TestCreateUploadSessionRequiresWritePermission(t *testing.T) {
	service, db, _, _ := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	now := time.Now()
	if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "user-b", Role: "member", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed second membership: %v", err)
	}
	_, err := service.CreateUploadSession(context.Background(), authz.Principal{SubjectID: "user-b", TenantID: "tenant-a", CredentialType: "session"}, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4,
	})
	if !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("create as tenant member error = %v, want forbidden", err)
	}
}

func TestCompleteUploadSessionEnforcesQuotaAtSettlement(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "quota",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 2, bytes.NewReader([]byte("ef")), 2); err != nil {
		t.Fatalf("part 2: %v", err)
	}
	// The limit drops between reservation and settlement; the version must not
	// be written and the session must stay retryable.
	service.quota = Quota{MaxStorageBytes: 5}
	if _, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "", ""); err == nil || !strings.Contains(err.Error(), "storage limit") {
		t.Fatalf("complete error = %v, want storage limit", err)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusUploading {
		t.Fatalf("status = %s, want uploading after quota rejection", stored.Status)
	}
	var documents, outbox int64
	db.Model(&models.Document{}).Count(&documents)
	db.Model(&models.OutboxEvent{}).Count(&outbox)
	if documents != 0 || outbox != 0 {
		t.Fatalf("documents=%d outbox=%d after rejected settlement", documents, outbox)
	}
}

func TestAbortKnowledgeBaseUploadsTxStopsActiveMultipart(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	if _, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "kb-delete",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := service.AbortKnowledgeBaseUploadsTx(context.Background(), db, "tenant-a", "kb-a"); err != nil {
		t.Fatalf("abort knowledge base uploads: %v", err)
	}
	if multipart.abortedCount() != 1 {
		t.Fatalf("aborted calls = %d, want 1", multipart.abortedCount())
	}
}

func TestUploadSessionStatsReportsActiveReservations(t *testing.T) {
	service, _, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	created, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "stats",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	active, reserved, err := service.UploadSessionStats(context.Background())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if active != 1 || reserved != 6 {
		t.Fatalf("stats = %d/%d, want 1/6", active, reserved)
	}
	if err := service.AbortUploadSession(context.Background(), principal, created.Session.ID); err != nil {
		t.Fatalf("abort: %v", err)
	}
	active, reserved, err = service.UploadSessionStats(context.Background())
	if err != nil {
		t.Fatalf("stats after abort: %v", err)
	}
	if active != 0 || reserved != 0 {
		t.Fatalf("stats after abort = %d/%d", active, reserved)
	}
}

func TestPurgeUploadSessionsOnlyRemovesOldTerminalSessions(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	old, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "old.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "purge-old",
	})
	if err != nil {
		t.Fatalf("create old: %v", err)
	}
	if err := service.AbortUploadSession(ctx, principal, old.Session.ID); err != nil {
		t.Fatalf("abort old: %v", err)
	}
	past := time.Now().UTC().Add(-48 * time.Hour)
	if err := db.Model(&models.UploadSession{}).Where("id = ?", old.Session.ID).Update("updated_at", past).Error; err != nil {
		t.Fatalf("age old session: %v", err)
	}
	active, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "active.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "purge-active",
	})
	if err != nil {
		t.Fatalf("create active: %v", err)
	}
	purged, err := service.PurgeUploadSessions(ctx, time.Now().UTC().Add(-24*time.Hour), 10)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1", purged)
	}
	var remaining int64
	db.Model(&models.UploadSession{}).Count(&remaining)
	if remaining != 1 {
		t.Fatalf("remaining sessions = %d, want active only", remaining)
	}
	if err := db.First(&models.UploadSession{}, "id = ?", active.Session.ID).Error; err != nil {
		t.Fatalf("active session removed: %v", err)
	}
}

func TestCreateUploadSessionRejectsOversizeAndUnsupportedFormat(t *testing.T) {
	service, _, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4})
	_, err := service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.gif", SizeBytes: 4,
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported mime type") {
		t.Fatalf("unsupported format error = %v", err)
	}
	_, err = service.CreateUploadSession(context.Background(), principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", SizeBytes: 65 << 20,
	})
	if err == nil || !strings.Contains(err.Error(), "maximum size") {
		t.Fatalf("oversize error = %v", err)
	}
}

// Regression test for R2: a session left in uploadStatusCompleting after an
// earlier crash (before document registration) must recover cleanly on retry
// instead of deadlocking inside markUploadCompleting.
func TestCompleteUploadSessionRecoversFromStuckCompletingState(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "recover.txt", MimeType: "text/plain", SizeBytes: 6, IdempotencyKey: "crash-recover",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 2, bytes.NewReader([]byte("ef")), 2); err != nil {
		t.Fatalf("part 2: %v", err)
	}
	// Simulate a crashed attempt whose completing lease has gone stale before registration.
	staleAt := time.Now().UTC().Add(-uploadCompletingStaleAfter - time.Minute).Truncate(time.Microsecond)
	if err := db.Model(&models.UploadSession{}).Where("id = ?", created.Session.ID).
		Updates(map[string]any{"status": uploadStatusCompleting, "updated_at": staleAt}).Error; err != nil {
		t.Fatalf("force stale completing status: %v", err)
	}

	result, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "req-recover", "trace-recover")
	if err != nil {
		t.Fatalf("CompleteUploadSession recovery failed: %v", err)
	}
	if result.Document.ID != created.Session.DocumentID || result.Version.ID != created.Session.VersionID {
		t.Fatalf("recovered result = %+v", result)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusCompleted {
		t.Fatalf("recovered session status = %s, want completed", stored.Status)
	}
}

// Regression test for M2: an active (fresh) completing lease MUST reject a
// concurrent CompleteUploadSession with ErrConflict without resetting the live
// session's completing status, and a stale lease's resetUploadSession must not
// overwrite a newer lease.
func TestCompleteUploadSessionRejectsFreshConcurrentCompleteWithoutResettingLease(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "race.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "race-complete",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}
	liveLease := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Model(&models.UploadSession{}).Where("id = ?", created.Session.ID).
		Updates(map[string]any{"status": uploadStatusCompleting, "updated_at": liveLease}).Error; err != nil {
		t.Fatalf("seed live completing lease: %v", err)
	}

	if _, err := service.CompleteUploadSession(ctx, principal, created.Session.ID, "req-b", "trace-b"); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("concurrent CompleteUploadSession = %v, want ErrConflict", err)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusCompleting {
		t.Fatalf("concurrent CompleteUploadSession sabotaged live status to %s, want completing", stored.Status)
	}

	// A stale/losing attempt calling resetUploadSession with an older lease timestamp
	// MUST NOT flip the live lease back to uploading.
	if err := service.resetUploadSession(ctx, principal.TenantID, created.Session.ID, liveLease.Add(-time.Minute)); err != nil {
		t.Fatalf("resetUploadSession(stale lease): %v", err)
	}
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("reload session: %v", err)
	}
	if stored.Status != uploadStatusCompleting {
		t.Fatalf("stale resetUploadSession overwrote live completing lease to %s", stored.Status)
	}
}

type cancelOnListPartsMultipart struct {
	*memoryMultipart
	cancel context.CancelFunc
}

func (m *cancelOnListPartsMultipart) ListParts(ctx context.Context, key, uploadID string) ([]MultipartPart, error) {
	if m.cancel != nil {
		m.cancel()
	}
	return nil, context.Canceled
}

// Regression test for R2: a client disconnect (context cancellation) during
// CompleteUploadSession must still reset status from completing back to
// uploading using a detached context so the session is never stuck.
func TestCompleteUploadSessionResetsStatusOnClientCancel(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "cancel.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "cancel-reset",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.PutUploadPart(ctx, principal, created.Session.ID, 1, bytes.NewReader([]byte("abcd")), 4); err != nil {
		t.Fatalf("part 1: %v", err)
	}

	reqCtx, cancel := context.WithCancel(ctx)
	service.uploads.Multipart = &cancelOnListPartsMultipart{memoryMultipart: multipart, cancel: cancel}
	if _, err := service.CompleteUploadSession(reqCtx, principal, created.Session.ID, "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	var stored models.UploadSession
	if err := db.First(&stored, "id = ?", created.Session.ID).Error; err != nil {
		t.Fatalf("load session: %v", err)
	}
	if stored.Status != uploadStatusUploading {
		t.Fatalf("status after client disconnect = %s, want uploading (must not stay completing)", stored.Status)
	}
}

type failingAbortMultipart struct {
	*memoryMultipart
	abortErr error
}

func (m *failingAbortMultipart) AbortMultipart(_ context.Context, _, _ string) error {
	return m.abortErr
}

// Regression test for R2: ExpireUploadSessions must still expire sessions (and
// release reservedUploadBytes quota) when AbortMultipart returns not-found /
// already-completed errors, while still skipping on transient storage errors.
func TestExpireUploadSessionsHandlesMissingOrCompletedAbortErrors(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Minute)

	createExpired := func(key string) models.UploadSession {
		t.Helper()
		service.uploads.Multipart = multipart
		created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
			KnowledgeBaseID: "kb-a", Filename: key + ".txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: key,
		})
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		if err := db.Model(&models.UploadSession{}).Where("id = ?", created.Session.ID).Update("expires_at", past).Error; err != nil {
			t.Fatalf("expire %s: %v", key, err)
		}
		return created.Session
	}

	// 1. NotFound / NoSuchUpload -> MUST expire and release quota.
	s1 := createExpired("abort-not-found")
	service.uploads.Multipart = &failingAbortMultipart{memoryMultipart: multipart, abortErr: apperror.ErrNotFound}
	expired, err := service.ExpireUploadSessions(ctx, time.Now().UTC(), 10)
	if err != nil || expired != 1 {
		t.Fatalf("ExpireUploadSessions(ErrNotFound) = %d, %v (want 1)", expired, err)
	}
	reserved, err := reservedUploadBytes(db, "tenant-a")
	if err != nil || reserved != 0 {
		t.Fatalf("reserved bytes after ErrNotFound expiry = %d, %v (want 0)", reserved, err)
	}

	// 2. Already completed error -> MUST expire and release quota.
	s2 := createExpired("abort-completed")
	service.uploads.Multipart = &failingAbortMultipart{memoryMultipart: multipart, abortErr: errors.New("multipart upload has already been completed")}
	expired, err = service.ExpireUploadSessions(ctx, time.Now().UTC(), 10)
	if err != nil || expired != 1 {
		t.Fatalf("ExpireUploadSessions(already completed) = %d, %v (want 1)", expired, err)
	}
	var loaded1, loaded2 models.UploadSession
	_ = db.First(&loaded1, "id = ?", s1.ID).Error
	_ = db.First(&loaded2, "id = ?", s2.ID).Error
	if loaded1.Status != uploadStatusExpired || loaded2.Status != uploadStatusExpired {
		t.Fatalf("statuses = %s/%s, want expired/expired", loaded1.Status, loaded2.Status)
	}

	// 3. Transient storage error and infrastructure errors (e.g. "bucket not found")
	//    must NOT be swallowed as ignorable upload-not-found errors.
	s3 := createExpired("abort-transient")
	service.uploads.Multipart = &failingAbortMultipart{memoryMultipart: multipart, abortErr: errors.New("connection refused")}
	expired, err = service.ExpireUploadSessions(ctx, time.Now().UTC(), 10)
	if err != nil || expired != 0 {
		t.Fatalf("ExpireUploadSessions(transient) = %d, %v (want 0)", expired, err)
	}
	service.uploads.Multipart = &failingAbortMultipart{memoryMultipart: multipart, abortErr: errors.New("bucket not found")}
	expired, err = service.ExpireUploadSessions(ctx, time.Now().UTC(), 10)
	if err != nil || expired != 0 {
		t.Fatalf("ExpireUploadSessions(bucket not found) = %d, %v (want 0)", expired, err)
	}
	var loaded3 models.UploadSession
	_ = db.First(&loaded3, "id = ?", s3.ID).Error
	if loaded3.Status == uploadStatusExpired {
		t.Fatalf("transient/infra error should not expire session prematurely: %+v", loaded3)
	}
}

type hookNewMultipart struct {
	*memoryMultipart
	onNew func()
}

func (m *hookNewMultipart) NewMultipart(ctx context.Context, key, mimeType string) (string, error) {
	if m.onNew != nil {
		m.onNew()
	}
	return m.memoryMultipart.NewMultipart(ctx, key, mimeType)
}

func TestCreateUploadSessionIdempotencyCollisionRejectsUnauthorizedCaller(t *testing.T) {
	service, db, multipart, ownerA := newUploadFixture(t, UploadSupport{
		Direct: true, PartSize: 4, MaxActivePerTenant: 10, MaxActivePerKB: 10,
	})
	ctx := context.Background()
	if err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_upload_sessions_tenant_idem ON upload_sessions (tenant_id, idempotency_key)").Error; err != nil {
		t.Fatalf("create unique index: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "user-b", Role: "member", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed user-b membership: %v", err)
	}
	if err := db.Create(&models.KnowledgeBase{ID: "kb-b", TenantID: "tenant-a", OwnerID: "user-b", Name: "KB B", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed kb-b: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-b", UserID: "user-b", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed kb-b member: %v", err)
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump authz: %v", err)
	}
	userB := authz.Principal{SubjectID: "user-b", TenantID: "tenant-a", CredentialType: "session"}

	// 1. Direct idempotency-key collision before insert must fail closed.
	if _, err := service.CreateUploadSession(ctx, ownerA, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "secret.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "shared-direct-key",
	}); err != nil {
		t.Fatalf("ownerA create: %v", err)
	}
	res, err := service.CreateUploadSession(ctx, userB, CreateUploadInput{
		KnowledgeBaseID: "kb-b", Filename: "other.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "shared-direct-key",
	})
	if !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("direct idempotency collision = (%+v, %v), want ErrForbidden", res, err)
	}
	if len(res.Parts) != 0 {
		t.Fatalf("unauthorized caller received upload parts: %+v", res.Parts)
	}

	// 2. Concurrent unique-index fallback path: ownerA wins the unique key AFTER
	// userB passes the pre-insert lookup and BEFORE userB's tx.Create.
	injected := false
	service.uploads.Multipart = &hookNewMultipart{
		memoryMultipart: multipart,
		onNew: func() {
			if injected {
				return
			}
			injected = true
			_ = db.Create(&models.UploadSession{
				ID: "upl-owner-race", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				DocumentID: "doc-owner-race", VersionID: "ver-owner-race",
				Filename: "confidential.txt", MimeType: "text/plain", SizeBytes: 4,
				PartSize: 4, PartCount: 1, ObjectKey: "tenants/tenant-a/kb-a/confidential.txt",
				MultipartUploadID: "mp-owner-race", Transport: uploadTransportDirect,
				Status: uploadStatusPending, ReservedBytes: 4, IdempotencyKey: "race-idem-key",
				CreatedBy: ownerA.SubjectID, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
			}).Error
		},
	}
	raceRes, err := service.CreateUploadSession(ctx, userB, CreateUploadInput{
		KnowledgeBaseID: "kb-b", Filename: "probe.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "race-idem-key",
	})
	if !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("concurrent unique-key fallback = (%+v, %v), want ErrForbidden", raceRes, err)
	}
	if len(raceRes.Parts) != 0 {
		t.Fatalf("unauthorized caller received presigned URLs on race fallback: %+v", raceRes.Parts)
	}
}

func TestPurgeUploadSessionsHonorsLimit(t *testing.T) {
	service, db, _, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 10, MaxActivePerKB: 10})
	ctx := context.Background()
	past := time.Now().UTC().Add(-48 * time.Hour)
	for i, key := range []string{"purge-lim-1", "purge-lim-2", "purge-lim-3"} {
		created, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
			KnowledgeBaseID: "kb-a", Filename: key + ".txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: key,
		})
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		if err := service.AbortUploadSession(ctx, principal, created.Session.ID); err != nil {
			t.Fatalf("abort %s: %v", key, err)
		}
		if err := db.Model(&models.UploadSession{}).Where("id = ?", created.Session.ID).
			Update("updated_at", past.Add(time.Duration(i)*time.Minute)).Error; err != nil {
			t.Fatalf("age %s: %v", key, err)
		}
	}

	purged, err := service.PurgeUploadSessions(ctx, time.Now().UTC().Add(-24*time.Hour), 2)
	if err != nil {
		t.Fatalf("purge batch 1: %v", err)
	}
	if purged != 2 {
		t.Fatalf("purged batch 1 = %d, want 2", purged)
	}
	var remaining int64
	db.Model(&models.UploadSession{}).Count(&remaining)
	if remaining != 1 {
		t.Fatalf("remaining after batch 1 = %d, want 1", remaining)
	}
	purged, err = service.PurgeUploadSessions(ctx, time.Now().UTC().Add(-24*time.Hour), 2)
	if err != nil || purged != 1 {
		t.Fatalf("purge batch 2 = (%d, %v), want (1, nil)", purged, err)
	}
}

type deferredAbortMultipart struct {
	*memoryMultipart
	abortErr error
}

func (f *deferredAbortMultipart) AbortMultipart(ctx context.Context, key, uploadID string) error {
	if f.abortErr != nil {
		return f.abortErr
	}
	return f.memoryMultipart.AbortMultipart(ctx, key, uploadID)
}

func TestCollectKnowledgeBaseUploadsTxDefersAbortUntilPostCommit(t *testing.T) {
	service, db, multipart, principal := newUploadFixture(t, UploadSupport{PartSize: 4, MaxActivePerTenant: 5, MaxActivePerKB: 5})
	ctx := context.Background()
	if _, err := service.CreateUploadSession(ctx, principal, CreateUploadInput{
		KnowledgeBaseID: "kb-a", Filename: "a.txt", MimeType: "text/plain", SizeBytes: 4, IdempotencyKey: "kb-defer-1",
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	var abortFn func(context.Context) error
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		abortFn, err = service.CollectKnowledgeBaseUploadsTx(ctx, tx, "tenant-a", "kb-a")
		if err != nil {
			return err
		}
		if multipart.abortedCount() != 0 {
			t.Fatalf("CollectKnowledgeBaseUploadsTx must not call AbortMultipart inside tx, got %d", multipart.abortedCount())
		}
		return nil
	}); err != nil {
		t.Fatalf("tx: %v", err)
	}
	if abortFn == nil {
		t.Fatal("expected non-nil post-commit abort closure")
	}
	if err := abortFn(ctx); err != nil {
		t.Fatalf("post-commit abortFn: %v", err)
	}
	if multipart.abortedCount() != 1 {
		t.Fatalf("aborted count = %d, want 1", multipart.abortedCount())
	}

	// Ignorable storage errors (e.g. NoSuchUpload) do not fail post-commit cleanup.
	service.uploads.Multipart = &deferredAbortMultipart{
		memoryMultipart: multipart,
		abortErr:        errors.New("NoSuchUpload: upload already finished"),
	}
	if err := abortFn(ctx); err != nil {
		t.Fatalf("ignorable NoSuchUpload error should be swallowed, got %v", err)
	}
}
