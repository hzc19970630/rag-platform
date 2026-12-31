package httpapi

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/provenance"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestProvenanceRoutesEndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{}, &models.AuthSession{}, &models.APIKey{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.AuthorizationRevision{},
		&models.AuditLog{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{}, &models.StageRun{},
		&models.Chunk{}, &models.ChunkRevision{}, &models.EvidencePackage{}, &models.TableAsset{},
		&models.Connector{}, &models.ConnectorItem{},
		&models.Conversation{}, &models.Message{}, &models.MessageCitation{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	_ = db.Create(&models.Tenant{ID: "t1", Name: "T1", CreatedAt: now}).Error
	_ = db.Create(&models.User{ID: "u1", Email: "u1@test", DisplayName: "U1", CreatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "t1", UserID: "u1", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb1", TenantID: "t1", OwnerID: "u1", Name: "KB1", RetrievalConfig: "{}", IndexingStrategy: "{}", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Document{ID: "doc1", TenantID: "t1", KnowledgeBaseID: "kb1", OwnerID: "u1", Filename: "a.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "ver1", CreatedAt: now.Add(-time.Minute), UpdatedAt: now}).Error
	_ = db.Create(&models.DocumentVersion{ID: "ver1", DocumentID: "doc1", TenantID: "t1", KnowledgeBaseID: "kb1", Version: 1, ContentHash: strings.Repeat("a", 64), Status: "EVIDENCE_READY", CreatedAt: now.Add(-time.Minute), UpdatedAt: now}).Error
	_ = db.Create(&models.Conversation{ID: "c1", TenantID: "t1", KnowledgeBaseID: "kb1", UserID: "u1", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Message{ID: "m1", ConversationID: "c1", TenantID: "t1", KnowledgeBaseID: "kb1", UserID: "u1", RequestID: "r1", Role: "assistant", Content: "hi", Status: "COMPLETED", CreatedAt: now, UpdatedAt: now}).Error

	authzSvc, _ := authz.NewService(authz.NewPostgresStores(db))
	idSvc, err := identity.NewService(db, identity.AuthOptions{
		DevAuthEnabled:    true,
		SigningKeys:       []string{"k1:test-signing-key-32-bytes-minimum"},
		ActiveKeyID:       "k1",
		SessionTTLSeconds: 3600,
		APIKeyPepper:      "pepper",
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	provSvc := provenance.NewService(db, authzSvc)

	router := gin.New()
	RegisterRoutes(router, config.Config{AppEnv: "development", Auth: config.AuthConfig{DevAuthEnabled: true}}, RouteDeps{
		Identity: idSvc, Authorization: authzSvc, Provenance: provSvc,
	}, slog.Default())

	doReq := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Dev-Tenant-ID", "t1")
		req.Header.Set("X-Dev-User-ID", "u1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	if rec := doReq("/api/v1/provenance/answers/m1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"messageId":"m1"`) {
		t.Fatalf("GET answer provenance = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq("/api/v1/provenance/answers/m1/export?format=jsonld"); rec.Code != http.StatusOK ||
		rec.Header().Get("X-Provenance-SHA256") == "" ||
		rec.Header().Get("X-Provenance-Signature-Version") != "v2" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "application/ld+json") {
		t.Fatalf("GET export jsonld = %d hdr=%+v", rec.Code, rec.Header())
	}
	if rec := doReq("/api/v1/provenance/answers/m1/export?format=turtle"); rec.Code != http.StatusOK ||
		rec.Header().Get("X-Provenance-Signature-Version") != "v2" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "text/turtle") {
		t.Fatalf("GET export turtle = %d hdr=%+v", rec.Code, rec.Header())
	}
	at := now.Add(time.Minute).Format(time.RFC3339)
	if rec := doReq("/api/v1/provenance/snapshots?knowledgeBaseId=kb1&at=" + at); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"documentId":"doc1"`) {
		t.Fatalf("GET snapshot json = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq("/api/v1/provenance/snapshots?knowledgeBaseId=kb1&at=" + at + "&format=jsonld"); rec.Code != http.StatusOK ||
		rec.Header().Get("X-Provenance-Signature") == "" ||
		rec.Header().Get("X-Provenance-Signature-Version") != "v2" {
		t.Fatalf("GET snapshot jsonld = %d hdr=%+v", rec.Code, rec.Header())
	}
	if rec := doReq("/api/v1/provenance/snapshots?knowledgeBaseId=kb1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing at timestamp must return 400, got %d", rec.Code)
	}
}
