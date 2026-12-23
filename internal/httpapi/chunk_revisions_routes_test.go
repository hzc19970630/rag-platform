package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/confighealth"
	"github.com/hzc19970630/rag-platform/internal/configpreview"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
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
	"gorm.io/gorm"
)

type httpChunkIndexWriter struct {
	written []string
}

func (w *httpChunkIndexWriter) IndexChunks(context.Context, string, []ingestion.ChunkDocument) error {
	return nil
}
func (w *httpChunkIndexWriter) WriteEmbeddings(_ context.Context, _, _ string, records []ingestion.EmbeddingRecord) error {
	for _, r := range records {
		w.written = append(w.written, r.ChunkID)
	}
	return nil
}
func (w *httpChunkIndexWriter) WriteChunkEmbeddingsTx(tx *gorm.DB, _ string, records []ingestion.EmbeddingRecord) error {
	for _, r := range records {
		w.written = append(w.written, r.ChunkID)
		if err := tx.Model(&models.Chunk{}).Where("id = ?", r.ChunkID).Updates(map[string]any{
			"embedding_dimension": len(r.Vector),
		}).Error; err != nil {
			return err
		}
	}
	return nil
}
func (w *httpChunkIndexWriter) IndexVersion(context.Context, string) error  { return nil }
func (w *httpChunkIndexWriter) DeleteVersion(context.Context, string) error { return nil }

func newChunkRevisionHTTPRouter(t *testing.T) (*gin.Engine, *gorm.DB, *httpChunkIndexWriter) {
	t.Helper()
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
	); err != nil {
		t.Fatalf("migrate chunk revision http tables: %v", err)
	}

	now := time.Now().UTC()
	for _, seed := range []any{
		&models.User{ID: "viewer-chunk-a", Email: "viewer-chunk-a@test", DisplayName: "Viewer A", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-chunk-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-chunk-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB Chunk A", ACLVersion: 1, EmbeddingModel: "local", EmbeddingDimension: 8, CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: "doc-chunk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", OwnerID: "owner-a", Filename: "doc.md", MimeType: "text/markdown", Status: ingestion.StatusEvidenceReady, LatestVersionID: "ver-chunk-a", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: "ver-chunk-a", DocumentID: "doc-chunk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", Version: 1, ContentHash: "h-doc", SizeBytes: 12, SourceObjectKey: "src-a", Status: ingestion.StatusEvidenceReady, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.Chunk{ID: "parent-chunk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", DocumentVersionID: "ver-chunk-a", Ordinal: 0, Content: "parent", ContentHash: "hp", HeadingPath: "H", PageNumber: 1, SourcePath: "doc.md", Status: ingestion.StatusEvidenceReady, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
		&models.Chunk{ID: "chunk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", DocumentVersionID: "ver-chunk-a", ParentID: "parent-chunk-a", Ordinal: 0, Content: "initial http chunk", ContentHash: "hc1", HeadingPath: "H", PageNumber: 1, SourcePath: "doc.md", Status: ingestion.StatusEvidenceReady, EmbeddingDimension: 8, CurrentRevision: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(seed).Error; err != nil {
			t.Fatalf("seed %T: %v", seed, err)
		}
	}
	pkgBytes, _ := json.Marshal(evidence.Package{
		SchemaVersion: evidence.Schema,
		Envelope:      evidence.Envelope{TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", DocumentID: "doc-chunk-a", DocumentVersionID: "ver-chunk-a"},
		ContentHash:   "pkg-h1", ACLVersion: 1, Status: ingestion.StatusEvidenceReady,
		Chunks: []evidence.Chunk{{ID: "chunk-a", ParentID: "parent-chunk-a", Content: "initial http chunk", ContentHash: "hc1", PageNumber: 1, SourcePath: "doc.md"}},
	})
	if err := db.Create(&models.EvidencePackage{
		ID: "pkg-chunk-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-chunk-a", DocumentVersionID: "ver-chunk-a",
		ContentHash: "pkg-h1", ACLVersion: 1, Status: ingestion.StatusEvidenceReady, PackageJSON: string(pkgBytes), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed evidence package: %v", err)
	}

	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	projection := knowledgeprojection.NewService(knowledgeprojection.Options{
		DB: db, Authz: httpProjectionAuthorizer{}, Embedder: ingestion.NewLocalEmbedder(8),
	})
	knowledgeBases := knowledgebase.NewService(db, authzService, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 8})
	objects := &httpDocObjects{data: map[string][]byte{"src-a": []byte("hello")}}
	indexWriter := &httpChunkIndexWriter{}
	ingestionService := ingestion.NewService(db, authzService, objects, nil, 1<<20, 30, ingestion.Quota{})
	ingestionService.SetIndexWriter(indexWriter)
	ingestionService.SetEmbedder(ingestion.NewLocalEmbedder(8))
	ingestionService.SetProjectionInvalidator(projection)
	cipher, err := secrets.NewCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	dataSources := datasource.NewService(db, authzService, cipher, ingestionService, datasource.FetchOptions{AllowPrivateNetworks: true}, 500)
	deployment := tenantconfig.Deployment{Chunk: tenantconfig.ChunkPolicy{Size: 800, Overlap: 80, MinSize: 100, Markers: []string{"\n## "}}}
	tenantConfig := tenantconfig.NewService(db, authzService, deployment)
	configPreview := configpreview.NewService(configpreview.Options{DB: db, Authz: authzService, Deployment: deployment, EmbeddingModel: "local", EmbeddingDimension: 8})
	configHealth := confighealth.NewService(confighealth.Options{
		DB: db, AppEnv: "test", EmbeddingDimension: 8, Now: time.Now,
		CheckIndexes:   func(context.Context) (confighealth.IndexReport, error) { return confighealth.IndexReport{}, nil },
		IndexDimension: func(context.Context) (int, bool, error) { return 8, true, nil },
		ProbeDeployment: func(context.Context, model.Capability) (modelregistry.ProviderTestResult, error) {
			return modelregistry.ProviderTestResult{Healthy: true}, nil
		},
		ProbeProvider: func(context.Context, string, modelregistry.Actor, string) (modelregistry.ProviderTestResult, error) {
			return modelregistry.ProviderTestResult{Healthy: true}, nil
		},
	})
	conversationService := conversation.NewService(conversation.Options{Stores: conversation.NewPostgresStores(db), Authz: authzService, Timeout: 5 * time.Second})
	modelRegistry, _ := modelregistry.New(db, modelregistry.Options{Now: time.Now, ProbeProvider: func(context.Context, modelregistry.ProviderRoute) error { return nil }})
	builtinPresets, _ := presets.LoadBuiltin()
	presetResolver := presets.NewResolver(builtinPresets, presets.NewStore(db))
	cfg := config.Config{AppEnv: "test", MaxFileBytes: 1 << 20, Auth: config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"}}

	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(0),
		Projection: projection, KnowledgeBase: knowledgeBases, Ingestion: ingestionService,
		DataSources: dataSources, TenantConfig: tenantConfig, ConfigPreview: configPreview, ConfigHealth: configHealth,
		Conversation: conversationService, Models: modelRegistry, Presets: presetResolver,
		Tasks: ingestion.NewTaskInspector(db, nil), Ops: ops.NewService(httpOpsStore{}), Metrics: observability.New(),
	}, slog.Default())
	return router, db, indexWriter
}

func devHTTPRequest(t *testing.T, router http.Handler, method, path, userID, tenantID, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("X-Dev-User-ID", userID)
	request.Header.Set("X-Dev-Tenant-ID", tenantID)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func TestChunkRevisionHTTPHandlers(t *testing.T) {
	router, _, _ := newChunkRevisionHTTPRouter(t)

	// Invalid query / path revision params rejected cleanly (400)
	if rec := devHTTPRequest(t, router, http.MethodGet, "/api/v1/chunks/chunk-a?revision=abc", "owner-a", "tenant-a", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid revision query status = %d, want 400 body=%s", rec.Code, rec.Body.String())
	}
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/chunks/chunk-a/revisions/0/activate", "owner-a", "tenant-a", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid activate revision status = %d, want 400 body=%s", rec.Code, rec.Body.String())
	}

	// Edit chunk -> r2
	editRes := devHTTPRequest(t, router, http.MethodPost, "/api/v1/chunks/chunk-a/revisions", "owner-a", "tenant-a",
		`{"content":"updated http chunk","reason":"typo fix","expectedRevision":1}`)
	if editRes.Code != http.StatusOK {
		t.Fatalf("POST revisions status = %d body=%s", editRes.Code, editRes.Body.String())
	}
	var updated httpapi.Chunk
	if err := json.Unmarshal(editRes.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode edited chunk: %v", err)
	}
	if updated.CurrentRevision != 2 || updated.ChunkRevision != 2 || updated.Content != "updated http chunk" || !updated.Editable {
		t.Fatalf("unexpected edited response: %+v", updated)
	}

	// Stale expectedRevision -> 409 Conflict
	conflictRes := devHTTPRequest(t, router, http.MethodPost, "/api/v1/chunks/chunk-a/revisions", "owner-a", "tenant-a",
		`{"content":"concurrent loser","expectedRevision":1}`)
	if conflictRes.Code != http.StatusConflict {
		t.Fatalf("stale expectedRevision status = %d, want 409 body=%s", conflictRes.Code, conflictRes.Body.String())
	}

	// Historical revision lookup returns r1 text with currentRevision=2
	histRes := devHTTPRequest(t, router, http.MethodGet, "/api/v1/chunks/chunk-a?revision=1", "owner-a", "tenant-a", "")
	if histRes.Code != http.StatusOK {
		t.Fatalf("GET historical chunk status = %d body=%s", histRes.Code, histRes.Body.String())
	}
	var hist httpapi.Chunk
	if err := json.Unmarshal(histRes.Body.Bytes(), &hist); err != nil {
		t.Fatalf("decode historical chunk: %v", err)
	}
	if hist.Content != "initial http chunk" || hist.ChunkRevision != 1 || hist.CurrentRevision != 2 {
		t.Fatalf("unexpected historical chunk: %+v", hist)
	}

	// Revisions list returns [r2, r1]
	listRes := devHTTPRequest(t, router, http.MethodGet, "/api/v1/chunks/chunk-a/revisions", "owner-a", "tenant-a", "")
	if listRes.Code != http.StatusOK {
		t.Fatalf("GET revisions status = %d body=%s", listRes.Code, listRes.Body.String())
	}
	var page httpapi.ChunkRevisionPage
	if err := json.Unmarshal(listRes.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode revision page: %v", err)
	}
	if page.CurrentRevision != 2 || len(page.Items) != 2 || page.Items[0].Reason != "typo fix" {
		t.Fatalf("unexpected revision page: %+v", page)
	}

	// Activate historical r1 (API-only rollback)
	actRes := devHTTPRequest(t, router, http.MethodPost, "/api/v1/chunks/chunk-a/revisions/1/activate", "owner-a", "tenant-a", "")
	if actRes.Code != http.StatusOK {
		t.Fatalf("POST activate r1 status = %d body=%s", actRes.Code, actRes.Body.String())
	}

	// Viewer cannot edit or activate
	if rec := devHTTPRequest(t, router, http.MethodPost, "/api/v1/chunks/chunk-a/revisions", "viewer-chunk-a", "tenant-a", `{"content":"nope"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer edit status = %d, want 403", rec.Code)
	}

	// API key credential cannot edit or activate even if created by owner
	keyRes := devHTTPRequest(t, router, http.MethodPost, "/api/v1/api-keys", "owner-a", "tenant-a", `{"name":"ci-key"}`)
	if keyRes.Code != http.StatusCreated {
		t.Fatalf("create api key status = %d body=%s", keyRes.Code, keyRes.Body.String())
	}
	var createdKey httpapi.APIKeyCreateResponse
	if err := json.Unmarshal(keyRes.Body.Bytes(), &createdKey); err != nil {
		t.Fatalf("decode api key: %v", err)
	}
	apiReq := httptest.NewRequest(http.MethodPost, "/api/v1/chunks/chunk-a/revisions", strings.NewReader(`{"content":"api key attempt"}`))
	apiReq.Header.Set("Authorization", "Bearer "+createdKey.Token)
	apiReq.Header.Set("Content-Type", "application/json")
	apiRec := httptest.NewRecorder()
	router.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusForbidden {
		t.Fatalf("api_key edit status = %d, want 403 body=%s", apiRec.Code, apiRec.Body.String())
	}
}
