package ingestion

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type ocrReviewMemoryObjects struct {
	data map[string][]byte
}

func (o *ocrReviewMemoryObjects) Put(_ context.Context, key string, content []byte, _ string) error {
	o.data[key] = append([]byte(nil), content...)
	return nil
}

func (o *ocrReviewMemoryObjects) Get(_ context.Context, key string) ([]byte, error) {
	raw, ok := o.data[key]
	if !ok {
		return nil, apperror.ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func (o *ocrReviewMemoryObjects) Stat(_ context.Context, key string) (int64, error) {
	raw, ok := o.data[key]
	if !ok {
		return 0, apperror.ErrNotFound
	}
	return int64(len(raw)), nil
}

func (o *ocrReviewMemoryObjects) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	raw, err := o.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func (o *ocrReviewMemoryObjects) Delete(_ context.Context, key string) error {
	delete(o.data, key)
	return nil
}

func (o *ocrReviewMemoryObjects) DeletePrefix(context.Context, string) error { return nil }

type stubPageRenderer struct {
	fn func(targetPage int, purpose string) (PageRenderResult, error)
}

func (r stubPageRenderer) RenderPage(_ context.Context, _ SourceObject, _ io.Reader, _, _ int64, targetPage int, purpose string) (PageRenderResult, error) {
	return r.fn(targetPage, purpose)
}

type spyVisionChatter struct {
	failCount int
	calls     int
	response  string
}

func (c *spyVisionChatter) Name() string         { return "vision-test" }
func (c *spyVisionChatter) SupportsVision() bool { return true }
func (c *spyVisionChatter) Complete(context.Context, model.ChatRequest) (model.ChatResponse, error) {
	c.calls++
	if c.failCount > 0 {
		c.failCount--
		return model.ChatResponse{}, errors.New("upstream error")
	}
	return model.ChatResponse{Text: c.response, Model: "vision-test", PromptTokens: 12, CompletionTokens: 6}, nil
}

func newOCRReviewFixture(t *testing.T) (*Service, *gorm.DB, *ocrReviewMemoryObjects, *spyVisionChatter) {
	t.Helper()
	db := newTestDB(t)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.Chunk{}, &models.ChunkRevision{},
		&models.OcrCache{}, &models.EmbeddingMigration{}, &models.OutboxEvent{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("migrate ocr review tables: %v", err)
	}
	authorizer, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	pdfBytes := []byte("%PDF-1.4 scan bytes")
	hash := contentHash(pdfBytes)
	now := time.Now().UTC()
	for _, seed := range []any{
		&models.Tenant{ID: "tenant-a", Name: "Tenant A", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "editor-a", Email: "editor@a.test", DisplayName: "Editor", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "viewer-a", Email: "viewer@a.test", DisplayName: "Viewer", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "editor-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "editor-a", Name: "KB A", ACLVersion: 1, EmbeddingModel: "local", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: "doc-scan", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "editor-a", Filename: "scan.pdf", MimeType: "application/pdf", Status: StatusEvidenceReady, LatestVersionID: "ver-scan", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{
			ID: "ver-scan", DocumentID: "doc-scan", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: hash, SizeBytes: int64(len(pdfBytes)), SourceObjectKey: "src-scan",
			Status: StatusEvidenceReady, ACLVersion: 1,
			PageCoverage: `[{"page":1,"source":"ocr","model":"vision-test"},{"page":2,"source":"media_skipped","reason":"ocr_timeout"}]`,
			CreatedAt:    now, UpdatedAt: now,
		},
		&models.OcrCache{TenantID: "tenant-a", ContentHash: hash, Page: 1, Model: "vision-test", PromptVersion: OCRPromptVersion, Text: "page 1 old ocr", CreatedAt: now, UpdatedAt: now},
		&models.Chunk{ID: "parent-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-scan", Ordinal: 0, Content: "parent", ContentHash: hashString("parent"), HeadingPath: "Scan", PageNumber: 1, Status: StatusParent, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
		&models.Chunk{ID: "child-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-scan", ParentID: "parent-1", Ordinal: 0, Content: "page 1 chunk", ContentHash: hashString("page 1 chunk"), HeadingPath: "Scan", PageNumber: 1, Status: StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}

	objects := &ocrReviewMemoryObjects{data: map[string][]byte{"src-scan": pdfBytes}}
	chatter := &spyVisionChatter{response: "page 2 recovered text"}
	service := NewService(db, authorizer, objects, nil, 1<<20, 30, Quota{})
	service.SetOCR(NewVisionOCRTranscriber(VisionOCRTranscriberOptions{DB: db, Chatter: chatter, Model: "vision-test"}))
	service.SetPageRenderer(stubPageRenderer{fn: func(targetPage int, purpose string) (PageRenderResult, error) {
		if targetPage > 2 {
			return PageRenderResult{}, PageRenderError{Code: "page_out_of_range"}
		}
		if purpose == "preview" {
			return PageRenderResult{TotalPages: 2, Pages: []OCRPage{{PageNumber: targetPage, MimeType: "image/jpeg", Content: []byte("jpeg"), Width: 400, Height: 600, Reason: "preview"}}}, nil
		}
		return PageRenderResult{TotalPages: 2, Pages: []OCRPage{{PageNumber: targetPage, MimeType: "image/jpeg", Content: []byte("jpeg"), Width: 400, Height: 600, Reason: "scanned_pdf", VisionMode: "ocr"}}}, nil
	}})
	return service, db, objects, chatter
}

func TestOCRReviewAndSinglePageRetryWorkflow(t *testing.T) {
	service, db, _, chatter := newOCRReviewFixture(t)
	ctx := context.Background()
	owner := authz.Principal{TenantID: "tenant-a", SubjectID: "editor-a", CredentialType: "session"}
	viewer := authz.Principal{TenantID: "tenant-a", SubjectID: "viewer-a", CredentialType: "session"}
	apiKey := authz.Principal{TenantID: "tenant-a", SubjectID: "editor-a", CredentialType: "api_key"}

	// 1. Viewer can inspect OCR review + render page image cleanly.
	review, err := service.GetOCRReview(ctx, viewer, "doc-scan")
	if err != nil {
		t.Fatalf("GetOCRReview: %v", err)
	}
	if !review.Renderable || review.TotalPages != 2 || review.ActiveVisionModel != "vision-test" || len(review.Pages) != 2 {
		t.Fatalf("unexpected review header: %+v", review)
	}
	if review.Pages[0].OCRText != "page 1 old ocr" || len(review.Pages[0].Chunks) != 1 || review.Pages[0].Chunks[0].ChunkID != "child-1" {
		t.Fatalf("unexpected page 1 review: %+v", review.Pages[0])
	}
	if review.Pages[1].Source != CoverageSourceMediaSkipped || review.Pages[1].Reason != OCRSkipTimeout {
		t.Fatalf("unexpected page 2 review: %+v", review.Pages[1])
	}

	img, err := service.RenderDocumentPage(ctx, viewer, "doc-scan", 2)
	if err != nil || string(img.Content) != "jpeg" || img.MimeType != "image/jpeg" {
		t.Fatalf("RenderDocumentPage: img=%+v err=%v", img, err)
	}
	var validationErr *apperror.ValidationError
	if _, err := service.RenderDocumentPage(ctx, viewer, "doc-scan", 9); !errors.As(err, &validationErr) {
		t.Fatalf("expected ValidationError for out-of-range page, got %v", err)
	}

	// 2. API key & viewer cannot retry OCR.
	if _, err := service.RetryDocumentPageOCR(ctx, apiKey, "doc-scan", 2); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api key forbidden, got %v", err)
	}
	if _, err := service.RetryDocumentPageOCR(ctx, viewer, "doc-scan", 2); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected viewer forbidden, got %v", err)
	}

	// 3. Hard failure on RetryPage leaves cache clean and does NOT start a Reparse.
	chatter.failCount = ocrMaxAttempts
	if _, err := service.RetryDocumentPageOCR(ctx, owner, "doc-scan", 1); err == nil {
		t.Fatal("expected error when vision calls exhaust attempts")
	}
	var cachedAfterFail models.OcrCache
	if err := db.Where("tenant_id = ? AND page = ? AND model = ?", "tenant-a", 1, "vision-test").First(&cachedAfterFail).Error; err != nil {
		t.Fatalf("load cached page 1 after fail: %v", err)
	}
	if cachedAfterFail.Text != "page 1 old ocr" {
		t.Fatalf("failed retry corrupted ocr_cache: got %q", cachedAfterFail.Text)
	}

	// 4. Successful retry overwrites ocr_cache in place and triggers Reparse.
	chatter.response = "page 1 fresh overwritten ocr"
	chatter.failCount = 0
	res, err := service.RetryDocumentPageOCR(ctx, owner, "doc-scan", 1)
	if err != nil {
		t.Fatalf("RetryDocumentPageOCR page 1: %v", err)
	}
	if res.Page != 1 || res.OCRText != "page 1 fresh overwritten ocr" || res.Model != "vision-test" || res.PipelineID == "" {
		t.Fatalf("unexpected retry result: %+v", res)
	}

	// Cache entry on page 1 must be overwritten in place, not ignored!
	var row models.OcrCache
	if err := db.Where("tenant_id = ? AND page = ? AND model = ?", "tenant-a", 1, "vision-test").First(&row).Error; err != nil {
		t.Fatalf("load updated ocr cache: %v", err)
	}
	if row.Text != "page 1 fresh overwritten ocr" {
		t.Fatalf("ocr_cache was not overwritten: got %q", row.Text)
	}

	// Audit log and reparse outbox event both recorded; retrying again while active hits ErrConflict.
	var audits []models.AuditLog
	if err := db.Where("action = ?", AuditActionOCRPageRetried).Find(&audits).Error; err != nil {
		t.Fatalf("load audit logs: %v", err)
	}
	if len(audits) != 1 || audits[0].ResourceID != "doc-scan" || !strings.Contains(audits[0].Reason, "page=1") {
		t.Fatalf("unexpected audit records: %+v", audits)
	}
	if _, err := service.RetryDocumentPageOCR(ctx, owner, "doc-scan", 2); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected active pipeline conflict on concurrent retry, got %v", err)
	}
}

func TestGetOCRReviewFailedScannedPDFProbesTotalPages(t *testing.T) {
	service, db, _, _ := newOCRReviewFixture(t)
	now := time.Now().UTC()
	for _, seed := range []any{
		&models.Document{ID: "doc-failed", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "editor-a", Filename: "broken.pdf", MimeType: "application/pdf", Status: StatusFailed, LatestVersionID: "ver-failed", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: "ver-failed", DocumentID: "doc-failed", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h-fail", SizeBytes: 10, SourceObjectKey: "src-scan", Status: StatusFailed, ErrorCode: "ocr_unavailable", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed failed doc: %v", err)
		}
	}
	owner := authz.Principal{TenantID: "tenant-a", SubjectID: "editor-a", CredentialType: "session"}
	review, err := service.GetOCRReview(context.Background(), owner, "doc-failed")
	if err != nil {
		t.Fatalf("GetOCRReview failed doc: %v", err)
	}
	if !review.Renderable || review.TotalPages != 2 || len(review.Pages) != 2 {
		t.Fatalf("expected 2 renderable pages on failed PDF, got %+v", review)
	}
	if review.Pages[0].Reason != OCRSkipVisionUnavailable || !review.Pages[1].Renderable {
		t.Fatalf("unexpected failed page entries: %+v", review.Pages)
	}
}

func TestGetOCRReviewCoveragePriorityAndEmbeddedChunkFallback(t *testing.T) {
	service, db, _, _ := newOCRReviewFixture(t)
	now := time.Now().UTC()
	for _, seed := range []any{
		&models.Document{ID: "doc-mixed", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "editor-a", Filename: "mixed.pdf", MimeType: "application/pdf", Status: StatusEvidenceReady, LatestVersionID: "ver-mixed", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{
			ID: "ver-mixed", DocumentID: "doc-mixed", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
			Version: 1, ContentHash: "h-mix", SizeBytes: 42, SourceObjectKey: "src-scan",
			Status: StatusEvidenceReady, ACLVersion: 1,
			// Order matches buildPageCoverage: text, ocr/media_skipped, chart on same page.
			PageCoverage: `[{"page":1,"source":"text"},{"page":1,"source":"ocr","model":"vision-test"},{"page":1,"source":"chart"},{"page":2,"source":"text"},{"page":2,"source":"media_skipped","reason":"ocr_timeout"}]`,
			CreatedAt:    now, UpdatedAt: now,
		},
		&models.Chunk{ID: "parent-mix", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-mixed", Ordinal: 0, Content: "p", ContentHash: hashString("pm"), PageNumber: 1, Status: StatusParent, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
		&models.Chunk{ID: "child-mix-ocr", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-mixed", ParentID: "parent-mix", Ordinal: 0, Content: "embedded architecture diagram text", ContentHash: hashString("emb"), PageNumber: 1, SourcePath: "ocr:pdf:page:1:image:1", Status: StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed mixed doc: %v", err)
		}
	}

	owner := authz.Principal{TenantID: "tenant-a", SubjectID: "editor-a", CredentialType: "session"}
	review, err := service.GetOCRReview(context.Background(), owner, "doc-mixed")
	if err != nil {
		t.Fatalf("GetOCRReview mixed: %v", err)
	}
	if len(review.Pages) != 2 {
		t.Fatalf("pages = %d, want 2", len(review.Pages))
	}
	if review.Pages[0].Source != CoverageSourceOCR || review.Pages[0].Model != "vision-test" {
		t.Fatalf("page 1 source clobbered: %+v", review.Pages[0])
	}
	if review.Pages[0].OCRText != "embedded architecture diagram text" {
		t.Fatalf("page 1 embedded chunk fallback = %q", review.Pages[0].OCRText)
	}
	if review.Pages[1].Source != CoverageSourceMediaSkipped || review.Pages[1].Reason != OCRSkipTimeout {
		t.Fatalf("page 2 skip source clobbered: %+v", review.Pages[1])
	}
}

func TestEnsureDocumentIdleForMutationBlocksDuringCutoverWindow(t *testing.T) {
	service, db, _, _ := newOCRReviewFixture(t)
	now := time.Now().UTC()
	if err := db.Create(&models.EmbeddingMigration{
		ID: "emig-cutover", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Status: "cutover",
		SourceModel: "old", SourceDimension: 4, TargetModel: "new", TargetDimension: 8,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed cutover migration: %v", err)
	}
	err := ensureDocumentIdleForMutation(context.Background(), service.db, "tenant-a", "doc-scan", "kb-a", "ver-scan")
	if !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected ErrConflict during cutover migration window, got %v", err)
	}
}
