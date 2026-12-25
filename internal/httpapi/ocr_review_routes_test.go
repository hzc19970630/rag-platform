package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/confighealth"
	"github.com/hzc19970630/rag-platform/internal/configpreview"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/datasource"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/knowledgeprojection"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/presets"
	"github.com/hzc19970630/rag-platform/internal/tenantconfig"
)

type httpTestPageRenderer struct{}

func (httpTestPageRenderer) RenderPage(_ context.Context, _ ingestion.SourceObject, _ io.Reader, _, _ int64, targetPage int, purpose string) (ingestion.PageRenderResult, error) {
	if targetPage > 2 {
		return ingestion.PageRenderResult{}, ingestion.PageRenderError{Code: "page_out_of_range"}
	}
	return ingestion.PageRenderResult{
		TotalPages: 2,
		Pages: []ingestion.OCRPage{{
			PageNumber: targetPage, MimeType: "image/jpeg", Content: []byte("fake-jpeg"),
			Width: 640, Height: 480, Reason: purpose, VisionMode: "ocr",
		}},
	}, nil
}

type httpTestVisionChatter struct{}

func (httpTestVisionChatter) Name() string         { return "vision-http" }
func (httpTestVisionChatter) SupportsVision() bool { return true }
func (httpTestVisionChatter) Complete(context.Context, model.ChatRequest) (model.ChatResponse, error) {
	return model.ChatResponse{Text: "http retried ocr text", Model: "vision-http"}, nil
}

func TestOCRReviewHTTPHandlers(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(
		&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.Chunk{}, &models.ChunkRevision{},
		&models.TableAsset{}, &models.TableRow{}, &models.Folder{}, &models.Tag{}, &models.DocumentTag{},
		&models.WikiPage{}, &models.WikiPageVersion{}, &models.WikiPageSource{},
		&models.KnowledgeIndexRecord{}, &models.ProjectionRun{}, &models.ProjectionStageRun{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{}, &models.EvidencePackage{},
		&models.TaskInbox{}, &models.TaskDeadLetter{}, &models.PipelineRun{}, &models.StageRun{},
		&models.EmbeddingMigration{}, &models.OutboxEvent{}, &models.SyncRun{}, &models.AnswerJob{},
		&models.MessageCitation{}, &models.StreamEvent{}, &models.Connector{}, &models.ConnectorItem{},
		&models.Conversation{}, &models.ModelProvider{}, &models.ModelCatalogEntry{}, &models.TenantPreset{},
		&models.OcrCache{},
	); err != nil {
		t.Fatalf("migrate ocr review http tables: %v", err)
	}

	now := time.Now().UTC()
	for _, seed := range []any{
		&models.User{ID: "viewer-ocr-a", Email: "viewer-ocr@a.test", DisplayName: "Viewer", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-ocr-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-ocr-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB OCR", ACLVersion: 1, EmbeddingModel: "local", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-ocr-a", UserID: "viewer-ocr-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: "doc-ocr-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-ocr-a", OwnerID: "owner-a", Filename: "scan.pdf", MimeType: "application/pdf", Status: ingestion.StatusEvidenceReady, LatestVersionID: "ver-ocr-a", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{
			ID: "ver-ocr-a", DocumentID: "doc-ocr-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-ocr-a",
			Version: 1, ContentHash: "h-ocr-http", SizeBytes: 16, SourceObjectKey: "src-ocr",
			Status: ingestion.StatusEvidenceReady, ACLVersion: 1,
			PageCoverage: `[{"page":1,"source":"ocr","model":"vision-http"},{"page":2,"source":"media_skipped","reason":"ocr_timeout"}]`,
			CreatedAt:    now, UpdatedAt: now,
		},
		&models.OcrCache{TenantID: "tenant-a", ContentHash: "h-ocr-http", Page: 1, Model: "vision-http", PromptVersion: ingestion.OCRPromptVersion, Text: "page 1 cached text", CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}

	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	projection := knowledgeprojection.NewService(knowledgeprojection.Options{DB: db, Authz: httpProjectionAuthorizer{}, Embedder: ingestion.NewLocalEmbedder(8)})
	knowledgeBases := knowledgebase.NewService(db, authzService, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 8})
	objects := &httpDocObjects{data: map[string][]byte{"src-ocr": []byte("%PDF-1.4 payload")}}
	ingestionService := ingestion.NewService(db, authzService, objects, nil, 1<<20, 30, ingestion.Quota{})
	ingestionService.SetEmbedder(ingestion.NewLocalEmbedder(8))
	ingestionService.SetPageRenderer(httpTestPageRenderer{})
	ingestionService.SetOCR(ingestion.NewVisionOCRTranscriber(ingestion.VisionOCRTranscriberOptions{
		DB: db, Chatter: httpTestVisionChatter{}, Model: "vision-http",
	}))
	cipher, _ := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	dataSources := datasource.NewService(db, authzService, cipher, ingestionService, datasource.FetchOptions{AllowPrivateNetworks: true}, 500)
	deployment := tenantconfig.Deployment{Chunk: tenantconfig.ChunkPolicy{Size: 800, Overlap: 80, MinSize: 100, Markers: []string{"\n## "}}}
	modelRegistry, _ := modelregistry.New(db, modelregistry.Options{Now: time.Now, ProbeProvider: func(context.Context, modelregistry.ProviderRoute) error { return nil }})
	builtinPresets, _ := presets.LoadBuiltin()
	cfg := config.Config{AppEnv: "test", MaxFileBytes: 1 << 20, Auth: config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"}}

	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(0),
		Projection: projection, KnowledgeBase: knowledgeBases, Ingestion: ingestionService,
		DataSources: dataSources, TenantConfig: tenantconfig.NewService(db, authzService, deployment),
		ConfigPreview: configpreview.NewService(configpreview.Options{DB: db, Authz: authzService, Deployment: deployment, EmbeddingModel: "local", EmbeddingDimension: 8}),
		ConfigHealth:  confighealth.NewService(confighealth.Options{DB: db, AppEnv: "test", EmbeddingDimension: 8, Now: time.Now}),
		Conversation:  conversation.NewService(conversation.Options{Stores: conversation.NewPostgresStores(db), Authz: authzService, Timeout: 5 * time.Second}),
		Models:        modelRegistry, Presets: presets.NewResolver(builtinPresets, presets.NewStore(db)),
		Tasks: ingestion.NewTaskInspector(db, nil), Ops: ops.NewService(httpOpsStore{}), Metrics: observability.New(),
	}, slog.Default())

	// GET ocr-review returns structured review payload.
	rec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/documents/doc-ocr-a/ocr-review", "viewer-ocr-a", "tenant-a", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET ocr-review = %d body=%s", rec.Code, rec.Body.String())
	}
	var review httpapi.DocumentOCRReview
	if err := json.Unmarshal(rec.Body.Bytes(), &review); err != nil {
		t.Fatalf("decode ocr-review: %v", err)
	}
	if !review.Renderable || review.TotalPages != 2 || review.Pages[0].OCRText != "page 1 cached text" {
		t.Fatalf("unexpected review payload: %+v", review)
	}

	// GET page image returns binary JPEG + nosniff.
	imgRec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/documents/doc-ocr-a/pages/1/image", "viewer-ocr-a", "tenant-a", "")
	if imgRec.Code != http.StatusOK || imgRec.Body.String() != "fake-jpeg" || imgRec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("GET page image = %d ct=%s body=%q", imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Body.String())
	}
	if badRec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/documents/doc-ocr-a/pages/0/image", "viewer-ocr-a", "tenant-a", ""); badRec.Code != http.StatusBadRequest {
		t.Fatalf("page 0 status = %d, want 400", badRec.Code)
	}

	// Viewer cannot retry OCR (403); owner gets 202 Accepted.
	if forbidRec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/documents/doc-ocr-a/pages/2/ocr-retry", "viewer-ocr-a", "tenant-a", ""); forbidRec.Code != http.StatusForbidden {
		t.Fatalf("viewer retry status = %d, want 403", forbidRec.Code)
	}
	retryRec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/documents/doc-ocr-a/pages/2/ocr-retry", "owner-a", "tenant-a", "")
	if retryRec.Code != http.StatusAccepted {
		t.Fatalf("POST ocr-retry = %d body=%s", retryRec.Code, retryRec.Body.String())
	}
	var retried httpapi.OCRPageRetryResult
	if err := json.Unmarshal(retryRec.Body.Bytes(), &retried); err != nil {
		t.Fatalf("decode retry response: %v", err)
	}
	if retried.Page != 2 || retried.OCRText != "http retried ocr text" || retried.PipelineID == "" {
		t.Fatalf("unexpected retry response: %+v", retried)
	}
}
