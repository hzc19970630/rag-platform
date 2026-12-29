package legalhold

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type memoryObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemoryObjectStore() *memoryObjectStore {
	return &memoryObjectStore{objects: map[string][]byte{}}
}

func (m *memoryObjectStore) Put(_ context.Context, key string, content []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), content...)
	return nil
}

func (m *memoryObjectStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, apperror.ErrContentUnavailable
	}
	return append([]byte(nil), data...), nil
}

func (m *memoryObjectStore) Stat(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return 0, apperror.ErrContentUnavailable
	}
	return int64(len(data)), nil
}

func (m *memoryObjectStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	data, err := m.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *memoryObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memoryObjectStore) DeletePrefix(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			delete(m.objects, k)
		}
	}
	return nil
}

type recordingPublisher struct {
	enqueued []string
}

func (p *recordingPublisher) EnqueueEDiscoveryExport(_ context.Context, _, exportID string) error {
	p.enqueued = append(p.enqueued, exportID)
	return nil
}

type holdFixture struct {
	db      *gorm.DB
	authz   *authz.Service
	objects *memoryObjectStore
	pub     *recordingPublisher
	service *Service
	now     time.Time
}

func newHoldFixture(t *testing.T) *holdFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.Tenant{},
		&models.Membership{},
		&models.AuthorizationRevision{},
		&models.KnowledgeBase{},
		&models.KnowledgeBaseMember{},
		&models.Folder{},
		&models.FolderACLEntry{},
		&models.Document{},
		&models.DocumentVersion{},
		&models.Chunk{},
		&models.Conversation{},
		&models.Message{},
		&models.MessageCitation{},
		&models.AuditLog{},
		&models.LegalHold{},
		&models.RetentionPolicy{},
		&models.EDiscoveryExport{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	t.Cleanup(func() { _ = authzSvc.Close() })

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	mustCreate := func(v any) {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}
	mustCreate(&models.Tenant{ID: "tenant-a", Name: "Tenant A"})
	mustCreate(&models.Tenant{ID: "tenant-b", Name: "Tenant B"})
	mustCreate(&models.User{ID: "owner-a", Email: "owner@a.test", DisplayName: "Owner A"})
	mustCreate(&models.User{ID: "admin-a", Email: "admin@a.test", DisplayName: "Admin A"})
	mustCreate(&models.User{ID: "member-a", Email: "member@a.test", DisplayName: "Member A"})
	mustCreate(&models.User{ID: "owner-b", Email: "owner@b.test", DisplayName: "Owner B"})

	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner"})
	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "admin-a", Role: "admin"})
	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "member"})
	mustCreate(&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner"})

	mustCreate(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Legal KB", ACLVersion: 1})
	mustCreate(&models.KnowledgeBase{ID: "kb-b", TenantID: "tenant-b", OwnerID: "owner-b", Name: "Other Tenant KB", ACLVersion: 1})
	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "owner-a", Role: "admin"})
	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "admin-a", Role: "admin"})
	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-b", UserID: "owner-b", Role: "admin"})

	mustCreate(&models.Document{
		ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "contract.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-a1-v2",
		CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now,
	})
	mustCreate(&models.DocumentVersion{
		ID: "ver-a1-v1", DocumentID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "hash1", SizeBytes: 12, SourceObjectKey: "tenant-a/kb-a/doc-a1/v1.pdf", NormalizedKey: "tenant-a/kb-a/doc-a1/v1.txt",
		Status: "STALE", ACLVersion: 1, CreatedAt: now.Add(-48 * time.Hour),
	})
	mustCreate(&models.DocumentVersion{
		ID: "ver-a1-v2", DocumentID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 2, ContentHash: "hash2", SizeBytes: 16, SourceObjectKey: "tenant-a/kb-a/doc-a1/v2.pdf",
		Status: "EVIDENCE_READY", ACLVersion: 1, CreatedAt: now.Add(-24 * time.Hour),
	})
	mustCreate(&models.Chunk{
		ID: "chk-a1-v2-0", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-a1-v2",
		Ordinal: 0, Content: "Clause 7: indemnity obligations remain in force.", ContentHash: "chash", HeadingPath: "Section 7", Status: "EMBEDDED",
	})
	verID := "ver-a1-v2"
	chunkID := "chk-a1-v2-0"
	mustCreate(&models.MessageCitation{
		ID: "cit-1", MessageID: "msg-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-a1", DocumentVersionID: &verID, ChunkID: &chunkID, CitationIndex: 1, Rank: 1, Score: 0.95, Quote: "Clause 7: indemnity",
		CreatedAt: now.Add(-12 * time.Hour),
	})
	mustCreate(&models.AuditLog{
		TenantID: "tenant-a", ActorID: "owner-a", Action: "create", ResourceType: "document", ResourceID: "doc-a1", Allowed: true, Reason: "uploaded",
		CreatedAt: now.Add(-48 * time.Hour),
	})
	// Tenant B doc that must NEVER leak into tenant A export or holds.
	mustCreate(&models.Document{
		ID: "doc-b1", TenantID: "tenant-b", KnowledgeBaseID: "kb-b", OwnerID: "owner-b",
		Filename: "secret-b.pdf", MimeType: "application/pdf", Status: "EVIDENCE_READY", LatestVersionID: "ver-b1",
		CreatedAt: now.Add(-24 * time.Hour), UpdatedAt: now,
	})
	mustCreate(&models.DocumentVersion{
		ID: "ver-b1", DocumentID: "doc-b1", TenantID: "tenant-b", KnowledgeBaseID: "kb-b",
		Version: 1, ContentHash: "hashb", SizeBytes: 10, SourceObjectKey: "tenant-b/kb-b/doc-b1/v1.pdf", Status: "EVIDENCE_READY", ACLVersion: 1,
	})

	objects := newMemoryObjectStore()
	_ = objects.Put(context.Background(), "tenant-a/kb-a/doc-a1/v1.pdf", []byte("PDF-V1-BYTES"), "application/pdf")
	_ = objects.Put(context.Background(), "tenant-a/kb-a/doc-a1/v1.txt", []byte("Normalized v1 text"), "text/plain")
	_ = objects.Put(context.Background(), "tenant-a/kb-a/doc-a1/v2.pdf", []byte("PDF-V2-NEW-BYTES"), "application/pdf")
	_ = objects.Put(context.Background(), "tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a1/ver=ver-a1-v2/part-0.parquet", []byte("PARQUET"), "application/octet-stream")
	_ = objects.Put(context.Background(), "tenant-b/kb-b/doc-b1/v1.pdf", []byte("TENANT-B-SECRET"), "application/pdf")

	pub := &recordingPublisher{}
	svc := NewService(db, authzSvc, objects, pub, Options{
		DownloadSigningKey: "test-signing-key-for-ediscovery",
		DownloadTTL:        5 * time.Minute,
		ExportTTL:          24 * time.Hour,
		DefaultRetDays:     30,
	})
	svc.now = func() time.Time { return now }
	return &holdFixture{db: db, authz: authzSvc, objects: objects, pub: pub, service: svc, now: now}
}

func p(tenantID, userID, cred string) authz.Principal {
	return authz.Principal{TenantID: tenantID, SubjectID: userID, CredentialType: cred, RequestID: "req-1"}
}

func TestHoldDualControlReleaseAndObjectGuard(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")
	adminA := p("tenant-a", "admin-a", "session")

	// Enable dual-control release default on tenant policy.
	pol, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{
		RetentionDays:      14,
		ExpiryAction:       ExpiryActionKeepMetadataOnly,
		AutoExpireDays:     365,
		DualControlRelease: true,
	})
	if err != nil || !pol.DualControlRelease || pol.ExpiryAction != ExpiryActionKeepMetadataOnly || pol.EffectiveRetentionDays != 14 {
		t.Fatalf("UpsertRetentionPolicy = %+v, err=%v", pol, err)
	}
	autoPolicies, err := f.service.ListAutoExpirePolicies(ctx)
	if err != nil || len(autoPolicies) != 1 || autoPolicies[0].AutoExpireDays != 365 {
		t.Fatalf("ListAutoExpirePolicies = %+v, err=%v", autoPolicies, err)
	}

	// Create document-version hold (inherits dualControl=true from policy).
	hold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocumentVersion,
		ScopeID:    "ver-a1-v1",
		CaseNumber: "CASE-2026-001",
		Reason:     "Regulatory audit freeze",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}
	if !hold.DualControl || !hold.EffectiveActive {
		t.Fatalf("expected active dual-control hold: %+v", hold)
	}

	// GuardedObjectStore blocks both single key and tablehouse prefix deletion!
	guarded := NewGuardedObjectStore(f.objects, f.service)
	if err := guarded.Delete(ctx, "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("guarded.Delete = %v, want ErrLegalHoldActive", err)
	}
	if err := guarded.DeletePrefix(ctx, "tablehouse/tenant=tenant-a/kb=kb-a/doc=doc-a1/"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("guarded.DeletePrefix = %v, want ErrLegalHoldActive", err)
	}
	// Verify object still exists in storage.
	if _, err := f.objects.Get(ctx, "tenant-a/kb-a/doc-a1/v1.pdf"); err != nil {
		t.Fatalf("held object should not have been deleted: %v", err)
	}
	// KB hold check also catches document_version hold inside kb-a.
	if match, err := f.service.CheckKnowledgeBaseHold(ctx, "tenant-a", "kb-a"); err != nil || match == nil || match.HoldID != hold.ID {
		t.Fatalf("CheckKnowledgeBaseHold = %+v, err=%v", match, err)
	}

	// Step 1 of dual-control release: owner-a requests release -> RELEASE_PENDING (still enforced!).
	pending, err := f.service.ReleaseHold(ctx, ownerA, hold.ID, ReleaseHoldInput{Reason: "case closed step 1"})
	if err != nil || pending.Status != HoldStatusReleasePending || !pending.EffectiveActive {
		t.Fatalf("first release step = %+v, err=%v", pending, err)
	}
	// Same user cannot self-approve step 2.
	if _, err := f.service.ReleaseHold(ctx, ownerA, hold.ID, ReleaseHoldInput{Reason: "self approve"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("same user dual-control release = %v, want ErrForbidden", err)
	}
	// Still blocks object deletion while RELEASE_PENDING.
	if err := guarded.Delete(ctx, "tenant-a/kb-a/doc-a1/v1.pdf"); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("RELEASE_PENDING must still block deletion, got %v", err)
	}

	// Step 2: second admin approves -> RELEASED!
	released, err := f.service.ReleaseHold(ctx, adminA, hold.ID, ReleaseHoldInput{Reason: "legal counsel confirmed"})
	if err != nil || released.Status != HoldStatusReleased || released.EffectiveActive || released.ReleasedBy != "admin-a" {
		t.Fatalf("second release step = %+v, err=%v", released, err)
	}
	// After release, deletion succeeds!
	if err := guarded.Delete(ctx, "tenant-a/kb-a/doc-a1/v1.pdf"); err != nil {
		t.Fatalf("post-release guarded.Delete: %v", err)
	}
}

func TestEDiscoveryExportManifestVerificationAndShortLivedToken(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")
	adminA := p("tenant-a", "admin-a", "session")
	ownerB := p("tenant-b", "owner-b", "session")
	memberA := p("tenant-a", "member-a", "session")

	hold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType:  ScopeDocument,
		ScopeID:    "doc-a1",
		CaseNumber: "CASE-EDISC-9",
		Reason:     "Discovery preservation",
		Custodian:  "owner-a",
	})
	if err != nil {
		t.Fatalf("CreateHold: %v", err)
	}

	// Negative checks: unbounded scope, cross-tenant doc, member & api_key callers.
	if _, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{}); err == nil {
		t.Fatalf("expected error on unbounded export")
	}
	if _, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{DocumentIDs: []string{"doc-b1"}}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant document export = %v, want ErrNotFound", err)
	}
	if _, err := f.service.CreateExport(ctx, memberA, CreateExportInput{CaseNumber: "CASE-EDISC-9"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-admin export = %v, want ErrForbidden", err)
	}
	if _, err := f.service.CreateExport(ctx, p("tenant-a", "owner-a", "api_key"), CreateExportInput{CaseNumber: "CASE-EDISC-9"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("api_key export = %v, want ErrForbidden", err)
	}

	// Queue export for case.
	exp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{LegalHoldID: hold.ID})
	if err != nil {
		t.Fatalf("CreateExport: %v", err)
	}
	if exp.Status != ExportStatusQueued || len(f.pub.enqueued) != 1 || f.pub.enqueued[0] != exp.ID {
		t.Fatalf("unexpected queued export: %+v, enqueued=%v", exp, f.pub.enqueued)
	}

	// Run async builder.
	if err := f.service.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport: %v", err)
	}
	ready, err := f.service.GetExport(ctx, ownerA, exp.ID)
	if err != nil || ready.Status != ExportStatusCompleted {
		t.Fatalf("GetExport = %+v, err=%v", ready, err)
	}
	if ready.DocumentCount != 1 || ready.VersionCount != 2 || ready.CitationCount != 1 || ready.AuditEventCount == 0 {
		t.Fatalf("unexpected export counts: %+v", ready)
	}

	// Cross-tenant cannot read or issue link.
	if _, err := f.service.GetExport(ctx, ownerB, exp.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant GetExport = %v, want ErrNotFound", err)
	}

	// Issue short-lived download link and verify token binding + TTL.
	link, err := f.service.IssueDownloadLink(ctx, ownerA, exp.ID)
	if err != nil {
		t.Fatalf("IssueDownloadLink: %v", err)
	}
	parsedURL, err := url.Parse(link.DownloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	token := parsedURL.Query().Get("token")
	if token == "" {
		t.Fatalf("missing token in downloadUrl %q", link.DownloadURL)
	}

	// Different admin cannot reuse owner-a's signed token!
	if _, err := f.service.OpenExportDownload(ctx, adminA, exp.ID, token); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("token reuse by different user = %v, want ErrForbidden", err)
	}

	// Valid download by ownerA.
	dl, err := f.service.OpenExportDownload(ctx, ownerA, exp.ID, token)
	if err != nil {
		t.Fatalf("OpenExportDownload: %v", err)
	}
	zipBytes, err := io.ReadAll(dl.Body)
	_ = dl.Body.Close()
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	if sha256Hex(zipBytes) != ready.BundleSHA256 {
		t.Fatalf("bundle sha256 mismatch: got %s want %s", sha256Hex(zipBytes), ready.BundleSHA256)
	}

	// Open ZIP and verify EVERY file against manifest.sha256 & manifest.json!
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	zipFiles := map[string][]byte{}
	for _, zf := range zr.File {
		rc, openErr := zf.Open()
		if openErr != nil {
			t.Fatalf("open zip entry %s: %v", zf.Name, openErr)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		zipFiles[zf.Name] = data
	}
	for _, required := range []string{
		"scope_declaration.json",
		"metadata/documents.jsonl",
		"metadata/versions.jsonl",
		"metadata/citations.jsonl",
		"metadata/audit_logs.jsonl",
		"files/doc-a1/v1_contract.pdf",
		"files/doc-a1/v2_contract.pdf",
		"parsed/doc-a1/v1.txt",
		"parsed/doc-a1/v2.txt",
		"manifest.json",
		"manifest.sha256",
	} {
		if _, ok := zipFiles[required]; !ok {
			t.Fatalf("missing expected archive entry %q", required)
		}
	}
	// Verify every SHA-256 line in manifest.sha256 matches exact file bytes.
	lines := strings.Split(strings.TrimSpace(string(zipFiles["manifest.sha256"])), "\n")
	if len(lines) < 10 {
		t.Fatalf("unexpected manifest.sha256 line count: %d", len(lines))
	}
	for _, line := range lines {
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed sha256 line: %q", line)
		}
		wantHex, filePath := parts[0], parts[1]
		data, exists := zipFiles[filePath]
		if !exists {
			t.Fatalf("manifest references missing file %q", filePath)
		}
		if gotHex := sha256Hex(data); gotHex != wantHex {
			t.Fatalf("sha256 mismatch for %s: got %s want %s", filePath, gotHex, wantHex)
		}
	}
	// Verify manifest.json and zero cross-tenant leakage.
	var mf manifestDocument
	if err := json.Unmarshal(zipFiles["manifest.json"], &mf); err != nil || mf.FileCount == 0 {
		t.Fatalf("manifest.json invalid: %+v, err=%v", mf, err)
	}
	for name, content := range zipFiles {
		if strings.Contains(string(content), "TENANT-B-SECRET") || strings.Contains(string(content), "doc-b1") {
			t.Fatalf("cross-tenant leak in %s", name)
		}
	}

	// Advance clock past download TTL -> token rejected!
	f.service.now = func() time.Time { return f.now.Add(10 * time.Minute) }
	if _, err := f.service.OpenExportDownload(ctx, ownerA, exp.ID, token); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expired download token = %v, want ErrForbidden", err)
	}

	// Advance clock past export TTL -> ExpireExports removes object & marks EXPIRED!
	f.service.now = func() time.Time { return f.now.Add(48 * time.Hour) }
	expiredCount, err := f.service.ExpireExports(ctx, 10)
	if err != nil || expiredCount != 1 {
		t.Fatalf("ExpireExports = %d, err=%v", expiredCount, err)
	}
	afterExpire, err := f.service.GetExport(ctx, ownerA, exp.ID)
	if err != nil || afterExpire.Status != ExportStatusExpired {
		t.Fatalf("expected EXPIRED export, got %+v, err=%v", afterExpire, err)
	}
}

func TestHoldScopesBatchMatchingRetentionPoliciesAndExportFilters(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")
	ownerB := p("tenant-b", "owner-b", "session")

	// Default synthesized retention policy before any row exists.
	defaultPolicies, err := f.service.ListRetentionPolicies(ctx, ownerA)
	if err != nil || len(defaultPolicies) != 1 || defaultPolicies[0].Source != "default" || defaultPolicies[0].EffectiveRetentionDays != 30 {
		t.Fatalf("default ListRetentionPolicies = %+v, err=%v", defaultPolicies, err)
	}

	// Retention policy validation errors.
	if _, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{RetentionDays: -1}); err == nil {
		t.Fatalf("expected validation error for negative retentionDays")
	}
	if _, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{ExpiryAction: "bogus"}); err == nil {
		t.Fatalf("expected validation error for invalid expiryAction")
	}
	if _, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{KnowledgeBaseID: "kb-b"}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant kb retention policy = %v, want ErrNotFound", err)
	}

	// Tenant + per-KB policy resolution, including AutoExpire ExcludedKnowledgeBaseIDs.
	if _, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{RetentionDays: 20, AutoExpireDays: 30, ExpiryAction: ExpiryActionDelete}); err != nil {
		t.Fatalf("upsert tenant policy: %v", err)
	}
	if _, err := f.service.UpsertRetentionPolicy(ctx, ownerA, RetentionPolicyInput{KnowledgeBaseID: "kb-a", RetentionDays: 7, AutoExpireDays: 0, ExpiryAction: ExpiryActionKeepMetadataOnly}); err != nil {
		t.Fatalf("upsert kb policy: %v", err)
	}
	autoPolicies, err := f.service.ListAutoExpirePolicies(ctx)
	if err != nil || len(autoPolicies) != 1 || autoPolicies[0].KnowledgeBaseID != "" || len(autoPolicies[0].ExcludedKnowledgeBaseIDs) != 1 || autoPolicies[0].ExcludedKnowledgeBaseIDs[0] != "kb-a" {
		t.Fatalf("ListAutoExpirePolicies = %+v, err=%v (want tenant rule excluding overridden kb-a)", autoPolicies, err)
	}
	days, action, err := f.service.ResolveRetention(ctx, "tenant-a", "kb-a")
	if err != nil || days != 7 || action != ExpiryActionKeepMetadataOnly {
		t.Fatalf("ResolveRetention(kb-a) = %d/%s, err=%v", days, action, err)
	}
	policies, err := f.service.ListRetentionPolicies(ctx, ownerA)
	if err != nil || len(policies) != 2 {
		t.Fatalf("ListRetentionPolicies = %+v, err=%v", policies, err)
	}

	// Hold validation errors & cross-tenant scope rejection.
	past := f.now.Add(-time.Hour)
	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{ScopeType: ScopeTenant, CaseNumber: "", Reason: "r"}); err == nil {
		t.Fatalf("expected validation error on empty caseNumber")
	}
	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{ScopeType: ScopeTenant, CaseNumber: "C1", Reason: "r", EndsAt: &past}); err == nil {
		t.Fatalf("expected validation error when endsAt <= startsAt")
	}
	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{ScopeType: ScopeKnowledgeBase, ScopeID: "kb-b", CaseNumber: "C1", Reason: "r"}); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant kb hold = %v, want ErrNotFound", err)
	}
	if _, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{ScopeType: "invalid", CaseNumber: "C1", Reason: "r"}); err == nil {
		t.Fatalf("expected validation error on invalid scopeType")
	}

	// KB hold + single-control release + batch check.
	kbHold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType: ScopeKnowledgeBase, ScopeID: "kb-a", CaseNumber: "CASE-KB", Reason: "KB freeze", Custodian: "owner@a.test",
	})
	if err != nil {
		t.Fatalf("CreateHold kb: %v", err)
	}
	docs := []models.Document{{ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a"}}
	batch, err := f.service.BatchHeldDocumentIDs(ctx, "tenant-a", docs)
	if err != nil || batch["doc-a1"].HoldID != kbHold.ID {
		t.Fatalf("BatchHeldDocumentIDs(kb) = %+v, err=%v", batch, err)
	}
	listed, err := f.service.ListHolds(ctx, ownerA, "ACTIVE", "CASE-KB")
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListHolds = %+v, err=%v", listed, err)
	}
	if _, err := f.service.GetHold(ctx, ownerB, kbHold.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant GetHold = %v, want ErrNotFound", err)
	}
	// RecordBlockedDeletion deduplicates repeated retention_worker calls within 10m.
	f.service.RecordBlockedDeletion(ctx, "tenant-a", "owner-a", "purge", "document", "doc-a1", "", "", "", HoldMatch{HoldID: kbHold.ID, CaseNumber: "CASE-KB", ScopeType: ScopeKnowledgeBase, CreatedBy: "owner-a"}, "retention_worker")
	f.service.RecordBlockedDeletion(ctx, "tenant-a", "owner-a", "purge", "document", "doc-a1", "", "", "", HoldMatch{HoldID: kbHold.ID, CaseNumber: "CASE-KB", ScopeType: ScopeKnowledgeBase, CreatedBy: "owner-a"}, "retention_worker")

	// Single-control release immediately releases.
	released, err := f.service.ReleaseHold(ctx, ownerA, kbHold.ID, ReleaseHoldInput{Reason: "done"})
	if err != nil || released.Status != HoldStatusReleased {
		t.Fatalf("single-control release = %+v, err=%v", released, err)
	}
	if _, err := f.service.ReleaseHold(ctx, ownerA, kbHold.ID, ReleaseHoldInput{Reason: "again"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("re-releasing hold = %v, want ErrConflict", err)
	}

	// Tenant-wide hold matches all docs in batch & KB hold check.
	tHold, err := f.service.CreateHold(ctx, ownerA, CreateHoldInput{
		ScopeType: ScopeTenant, CaseNumber: "CASE-TENANT", Reason: "Tenant freeze",
	})
	if err != nil {
		t.Fatalf("CreateHold tenant: %v", err)
	}
	batchTenant, err := f.service.BatchHeldDocumentIDs(ctx, "tenant-a", docs)
	if err != nil || batchTenant["doc-a1"].HoldID != tHold.ID {
		t.Fatalf("BatchHeldDocumentIDs(tenant) = %+v, err=%v", batchTenant, err)
	}
	if m, err := f.service.CheckKnowledgeBaseHold(ctx, "tenant-a", "kb-a"); err != nil || m == nil || m.HoldID != tHold.ID {
		t.Fatalf("CheckKnowledgeBaseHold(tenant) = %+v, err=%v", m, err)
	}

	// GuardedObjectStore pass-through methods (Put/Get/Stat/Open) and ediscovery bypass.
	guarded := NewGuardedObjectStore(f.objects, f.service)
	if err := guarded.Put(ctx, "ediscovery/tenant=tenant-a/export=ed-test/bundle.zip", []byte("ZIP"), "application/zip"); err != nil {
		t.Fatalf("guarded.Put: %v", err)
	}
	if size, err := guarded.Stat(ctx, "ediscovery/tenant=tenant-a/export=ed-test/bundle.zip"); err != nil || size != 3 {
		t.Fatalf("guarded.Stat = %d, err=%v", size, err)
	}
	if rc, err := guarded.Open(ctx, "ediscovery/tenant=tenant-a/export=ed-test/bundle.zip"); err != nil {
		t.Fatalf("guarded.Open: %v", err)
	} else {
		_ = rc.Close()
	}
	if err := guarded.Delete(ctx, "ediscovery/tenant=tenant-a/export=ed-test/bundle.zip"); err != nil {
		t.Fatalf("guarded.Delete(ediscovery) should bypass legal hold: %v", err)
	}
	// Canonical object key blocks in O(1) without requiring a document_versions scan.
	canonicalKey := "tenants/tenant-a/knowledge-bases/kb-a/documents/doc-a1/versions/ver-a1/source/contract.pdf"
	if err := guarded.Delete(ctx, canonicalKey); !errors.Is(err, apperror.ErrLegalHoldActive) {
		t.Fatalf("guarded.Delete(canonical held key) = %v, want ErrLegalHoldActive", err)
	}
	// Batched blocked deletion audit deduplicates within cooldown window.
	match := HoldMatch{HoldID: tHold.ID, CaseNumber: "CASE-TENANT", ScopeType: ScopeTenant, CreatedBy: "owner-a"}
	f.service.RecordBlockedDeletions(ctx, "tenant-a", []BlockedDeletionAudit{
		{ActorID: "owner-a", Action: "purge", ResourceType: "document", ResourceID: "doc-a1", Match: match, Source: "retention_worker"},
		{ActorID: "owner-a", Action: "purge", ResourceType: "document", ResourceID: "doc-a1", Match: match, Source: "retention_worker"},
	})
	var dedupedCount int64
	if err := f.db.Model(&models.AuditLog{}).
		Where("tenant_id = ? AND resource_id = ? AND action = ? AND reason LIKE ?", "tenant-a", "doc-a1", "purge", "%hold="+tHold.ID+"%").
		Count(&dedupedCount).Error; err != nil || dedupedCount != 1 {
		t.Fatalf("expected 1 deduplicated worker audit row, got %d, err=%v", dedupedCount, err)
	}

	// Export filtered by custodian email + date range + ListExports.
	from := f.now.Add(-72 * time.Hour)
	to := f.now.Add(time.Hour)
	exp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{
		Custodian: "owner@a.test", KnowledgeBaseID: "kb-a", DateFrom: &from, DateTo: &to,
	})
	if err != nil {
		t.Fatalf("CreateExport custodian: %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
		t.Fatalf("ProcessExport custodian: %v", err)
	}
	exports, err := f.service.ListExports(ctx, ownerA)
	if err != nil || len(exports) != 1 || exports[0].DocumentCount != 1 {
		t.Fatalf("ListExports = %+v, err=%v", exports, err)
	}
}
