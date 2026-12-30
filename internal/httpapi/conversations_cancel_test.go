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
	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type blockingCancelChatter struct {
	started chan struct{}
}

func (c *blockingCancelChatter) Complete(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	select {
	case <-c.started:
	default:
		close(c.started)
	}
	<-ctx.Done()
	return model.ChatResponse{}, ctx.Err()
}

func (c *blockingCancelChatter) Name() string { return "blocking-chat" }

type cancelTestKeywordSearcher struct {
	hits []retrieval.Hit
}

func (s cancelTestKeywordSearcher) SearchKeyword(_ context.Context, _ retrieval.RecallRequest) ([]retrieval.Hit, error) {
	return s.hits, nil
}

func setupCancelTestRouter(t *testing.T, devAuth bool, asyncEnabled bool, chatter model.Chatter) (*gin.Engine, *gorm.DB, *conversation.Service) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.AuditLog{}, &models.AuthSession{}, &models.APIKey{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.Folder{}, &models.FolderACLEntry{},
		&models.Document{}, &models.DocumentVersion{}, &models.Chunk{},
		&models.Conversation{}, &models.Message{}, &models.MessageCitation{}, &models.StreamEvent{}, &models.AnswerJob{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	for _, tenant := range []models.Tenant{
		{ID: "tenant-a", Name: "Tenant A", CreatedAt: now, UpdatedAt: now},
		{ID: "tenant-b", Name: "Tenant B", CreatedAt: now, UpdatedAt: now},
	} {
		_ = db.Create(&tenant).Error
	}
	for _, m := range []models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "member-a", Role: "member", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now},
	} {
		_ = db.Create(&m).Error
	}
	_ = db.Create(&models.KnowledgeBase{
		ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", ACLVersion: 1,
		IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.KnowledgeBaseMember{
		KnowledgeBaseID: "kb-a", UserID: "member-a", Role: "viewer", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.Document{
		ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "doc.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "ver-1",
		CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-1", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h", SizeBytes: 10, Status: "EVIDENCE_READY", ACLVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chunk-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
		Ordinal: 0, Content: "Relevant fact for cancel test", ContentHash: "ch", Status: "EVIDENCE_READY",
		CreatedAt: now, UpdatedAt: now,
	}).Error

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	identSvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "pepper", DevAuthEnabled: devAuth,
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	retSvc := retrieval.NewService(retrieval.Options{
		DB: db, Authz: authzSvc,
		Keyword: cancelTestKeywordSearcher{hits: []retrieval.Hit{{
			ChunkID: "chunk-1", DocumentID: "doc-1", DocumentVersionID: "ver-1", KnowledgeBaseID: "kb-a",
			Content: "Relevant fact for cancel test", Score: 0.95,
		}}},
		Defaults: retrieval.DefaultParams(),
	})
	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	convSvc := conversation.NewService(conversation.Options{
		Stores:       conversation.NewPostgresStores(db),
		Authz:        authzSvc,
		Retrieval:    retSvc,
		Chat:         chatter,
		Prompts:      promptReg,
		Timeout:      10 * time.Second,
		AsyncEnabled: asyncEnabled,
	})

	cfg := config.Config{
		AppEnv: "test",
		Auth:   config.AuthConfig{DevAuthEnabled: devAuth, CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identSvc,
		Authorization: authzSvc,
		Limiter:       ratelimit.New(0),
		Conversation:  convSvc,
		Retrieval:     retSvc,
		Metrics:       observability.New(),
	}, slog.Default())
	return router, db, convSvc
}

func cancelHTTPRequest(router http.Handler, tenantID, userID, requestID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/requests/"+requestID+"/cancel", nil)
	if tenantID != "" {
		req.Header.Set("X-Dev-Tenant-ID", tenantID)
	}
	if userID != "" {
		req.Header.Set("X-Dev-User-ID", userID)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestCancelAnswerRouteAsyncSuccessIdempotencyTenantAndOwnerACL(t *testing.T) {
	router, db, _ := setupCancelTestRouter(t, true, true, nil)
	now := time.Now().UTC()

	// Seed an in-flight async job owned by owner-a and another owned by member-a.
	jobs := []models.AnswerJob{
		{
			ID: "job-owner", TenantID: "tenant-a", UserID: "owner-a", ConversationID: "conv-1",
			RequestID: "req-owner-run", Status: conversation.AnswerJobRunning,
			CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "job-member", TenantID: "tenant-a", UserID: "member-a", ConversationID: "conv-2",
			RequestID: "req-member-run", Status: conversation.AnswerJobQueued,
			CreatedAt: now, UpdatedAt: now,
		},
	}
	for _, job := range jobs {
		if err := db.Create(&job).Error; err != nil {
			t.Fatalf("seed job %s: %v", job.ID, err)
		}
	}

	// 1. Cross-tenant caller receives 404 (tenant isolation).
	crossTenant := cancelHTTPRequest(router, "tenant-b", "owner-b", "req-owner-run")
	if crossTenant.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant cancel status = %d, want 404: %s", crossTenant.Code, crossTenant.Body.String())
	}

	// 2. Same-tenant non-owner member (not tenant admin) receives 403 Forbidden.
	nonOwner := cancelHTTPRequest(router, "tenant-a", "member-a", "req-owner-run")
	if nonOwner.Code != http.StatusForbidden {
		t.Fatalf("non-owner cancel status = %d, want 403: %s", nonOwner.Code, nonOwner.Body.String())
	}

	// 3. Owner cancels their own running job -> 200 OK, CANCELLED, alreadyTerminal=false.
	first := cancelHTTPRequest(router, "tenant-a", "owner-a", "req-owner-run")
	if first.Code != http.StatusOK {
		t.Fatalf("owner cancel status = %d, want 200: %s", first.Code, first.Body.String())
	}
	var resp1 contract.CancelAnswerResponse
	if err := json.Unmarshal(first.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode cancel response: %v", err)
	}
	if resp1.RequestID != "req-owner-run" || resp1.Status != status.Cancelled || resp1.AlreadyTerminal {
		t.Fatalf("unexpected first cancel response: %+v", resp1)
	}

	// 4. Calling cancel again is idempotent -> 200 OK, alreadyTerminal=true.
	second := cancelHTTPRequest(router, "tenant-a", "owner-a", "req-owner-run")
	if second.Code != http.StatusOK {
		t.Fatalf("second cancel status = %d, want 200: %s", second.Code, second.Body.String())
	}
	var resp2 contract.CancelAnswerResponse
	if err := json.Unmarshal(second.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode second cancel response: %v", err)
	}
	if resp2.RequestID != "req-owner-run" || resp2.Status != status.Cancelled || !resp2.AlreadyTerminal {
		t.Fatalf("unexpected idempotent cancel response: %+v", resp2)
	}

	// 5. Tenant owner/admin CAN cancel a member's job -> 200 OK.
	adminCancel := cancelHTTPRequest(router, "tenant-a", "owner-a", "req-member-run")
	if adminCancel.Code != http.StatusOK {
		t.Fatalf("admin cancel member job status = %d, want 200: %s", adminCancel.Code, adminCancel.Body.String())
	}
	var respAdmin contract.CancelAnswerResponse
	if err := json.Unmarshal(adminCancel.Body.Bytes(), &respAdmin); err != nil {
		t.Fatalf("decode admin cancel: %v", err)
	}
	if respAdmin.Status != status.Cancelled || respAdmin.AlreadyTerminal {
		t.Fatalf("unexpected admin cancel response: %+v", respAdmin)
	}
}

func TestCancelAnswerRouteCancelsActiveLocalSyncAsk(t *testing.T) {
	chatter := &blockingCancelChatter{started: make(chan struct{})}
	router, _, convSvc := setupCancelTestRouter(t, true, false, chatter)
	principal := authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "dev"}
	conv, err := convSvc.CreateConversation(context.Background(), principal, conversation.CreateConversationInput{
		KnowledgeBaseID: "kb-a", Title: "Sync Cancel",
	})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	askDone := make(chan conversation.AnswerResult, 1)
	go func() {
		res, _ := convSvc.Ask(context.Background(), principal, conversation.AskInput{
			ConversationID: conv.ID, Query: "please wait", RequestID: "req-sync-live",
		}, nil)
		askDone <- res
	}()

	select {
	case <-chatter.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Ask to reach model call")
	}

	rec := cancelHTTPRequest(router, "tenant-a", "owner-a", "req-sync-live")
	if rec.Code != http.StatusOK {
		t.Fatalf("sync cancel status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp contract.CancelAnswerResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode sync cancel response: %v", err)
	}
	if resp.Status != status.Cancelled || resp.AlreadyTerminal || !resp.CancelledLocal {
		t.Fatalf("unexpected sync cancel response: %+v", resp)
	}

	select {
	case res := <-askDone:
		if res.Status != conversation.AnswerCancelled {
			t.Fatalf("Ask result status = %q, want %q", res.Status, conversation.AnswerCancelled)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled Ask goroutine to return")
	}
}

func TestCancelAnswerRouteRequiresAuthentication(t *testing.T) {
	router, _, _ := setupCancelTestRouter(t, false, false, nil)
	rec := cancelHTTPRequest(router, "", "", "req-any")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated cancel status = %d, want 401: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "unauthenticated") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}
