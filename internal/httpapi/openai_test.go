package httpapi

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type openAITestKeywordSearcher struct {
	hitsByKB map[string][]retrieval.Hit
}

func (s *openAITestKeywordSearcher) SearchKeyword(_ context.Context, req retrieval.RecallRequest) ([]retrieval.Hit, error) {
	var out []retrieval.Hit
	for _, kbID := range req.KnowledgeBaseIDs {
		out = append(out, s.hitsByKB[kbID]...)
	}
	return out, nil
}

type openAITestStreamingChatter struct {
	deltas []string
	text   string
	err    error
	onCall func()
}

func (c *openAITestStreamingChatter) Complete(_ context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	if c.onCall != nil {
		c.onCall()
	}
	if c.err != nil {
		return model.ChatResponse{}, c.err
	}
	return model.ChatResponse{
		Text:             c.text,
		Model:            "openai-test-llm",
		PromptTokens:     18,
		CompletionTokens: 9,
	}, nil
}

func (c *openAITestStreamingChatter) StreamComplete(_ context.Context, _ model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	if c.onCall != nil {
		c.onCall()
	}
	for _, d := range c.deltas {
		if err := onDelta(d); err != nil {
			return model.ChatResponse{}, err
		}
	}
	if c.err != nil {
		return model.ChatResponse{}, c.err
	}
	return model.ChatResponse{
		Text:             c.text,
		Model:            "openai-test-llm",
		PromptTokens:     18,
		CompletionTokens: 9,
	}, nil
}

func (c *openAITestStreamingChatter) Name() string { return "openai-test-llm" }

type openAITestDLPGuard struct {
	service *dlp.Service
}

func (g openAITestDLPGuard) ProcessQuery(ctx context.Context, tenantID, kbID, actorID, text string) (string, error) {
	res, err := g.service.ApplyStage(ctx, tenantID, kbID, dlp.StageQuery, text)
	return res.Text, err
}

func (g openAITestDLPGuard) ProcessOutput(ctx context.Context, tenantID, kbID, actorID, text string) (string, error) {
	res, err := g.service.ApplyStage(ctx, tenantID, kbID, dlp.StageOutput, text)
	return res.Text, err
}

func (g openAITestDLPGuard) OutputDLPActive(ctx context.Context, tenantID, kbID string) (bool, error) {
	return g.service.OutputDLPActive(ctx, tenantID, kbID)
}

type openAIFixture struct {
	router     *gin.Engine
	db         *gorm.DB
	identities *identity.Service
	dlpSvc     *dlp.Service
	chatter    *openAITestStreamingChatter
	searcher   *openAITestKeywordSearcher
}

func newOpenAIFixture(t *testing.T, devAuth bool) *openAIFixture {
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
		&models.DLPPolicy{},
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
	for _, u := range []models.User{
		{ID: "owner-a", Email: "owner@a.test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now},
		{ID: "viewer-a", Email: "viewer@a.test", DisplayName: "Viewer A", CreatedAt: now, UpdatedAt: now},
		{ID: "owner-b", Email: "owner@b.test", DisplayName: "Owner B", CreatedAt: now, UpdatedAt: now},
	} {
		_ = db.Create(&u).Error
	}
	for _, m := range []models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now},
	} {
		_ = db.Create(&m).Error
	}
	for _, kb := range []models.KnowledgeBase{
		{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Engineering Docs", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-secret", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Secret Exec KB", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-empty", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Empty KB", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now},
		{ID: "kb-b", TenantID: "tenant-b", OwnerID: "owner-b", Name: "Tenant B KB", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now},
	} {
		_ = db.Create(&kb).Error
	}
	// viewer-a only has read access to kb-a (NOT kb-secret, NOT kb-b).
	_ = db.Create(&models.KnowledgeBaseMember{
		KnowledgeBaseID: "kb-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.Document{
		ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a",
		Filename: "policy.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "ver-a1",
		CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.DocumentVersion{
		ID: "ver-a1", DocumentID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		Version: 1, ContentHash: "h1", SizeBytes: 42, Status: "EVIDENCE_READY", ACLVersion: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error
	_ = db.Create(&models.Chunk{
		ID: "chunk-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-a1",
		Ordinal: 0, Content: "Annual leave is 15 days for full-time staff.", ContentHash: "c1",
		HeadingPath: "HR / Leave", PageNumber: 2, SourcePath: "policy.md", Status: "EVIDENCE_READY",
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
	kbSvc := knowledgebase.NewService(db, authzSvc, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 8})
	searcher := &openAITestKeywordSearcher{
		hitsByKB: map[string][]retrieval.Hit{
			"kb-a": {{
				ChunkID: "chunk-a1", DocumentID: "doc-a1", DocumentVersionID: "ver-a1", KnowledgeBaseID: "kb-a",
				Content: "Annual leave is 15 days for full-time staff.", HeadingPath: "HR / Leave",
				PageNumber: 2, SourcePath: "policy.md", Score: 0.92,
			}},
		},
	}
	chatter := &openAITestStreamingChatter{
		deltas: []string{"Annual leave is ", "15 days [1]."},
		text:   "Annual leave is 15 days [1].",
	}
	retSvc := retrieval.NewService(retrieval.Options{
		DB: db, Authz: authzSvc, Keyword: searcher, Defaults: retrieval.DefaultParams(),
	})
	dlpSvc := dlp.NewService(db, nil)
	dlpGuard := openAITestDLPGuard{service: dlpSvc}
	retSvc.SetDLPGuard(dlpGuard)

	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	convSvc := conversation.NewService(conversation.Options{
		Stores:    conversation.NewPostgresStores(db),
		Authz:     authzSvc,
		Retrieval: retSvc,
		Chat:      chatter,
		Prompts:   promptReg,
		Timeout:   5 * time.Second,
	})
	convSvc.SetDLPGuard(dlpGuard)

	cfg := config.Config{
		AppEnv: "test",
		Auth:   config.AuthConfig{DevAuthEnabled: devAuth, CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identSvc,
		Authorization: authzSvc,
		Limiter:       ratelimit.New(0),
		KnowledgeBase: kbSvc,
		Conversation:  convSvc,
		Retrieval:     retSvc,
		Metrics:       observability.New(),
	}, slog.Default())

	return &openAIFixture{
		router:     router,
		db:         db,
		identities: identSvc,
		dlpSvc:     dlpSvc,
		chatter:    chatter,
		searcher:   searcher,
	}
}

func doOpenAIRequest(router http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestOpenAIModelsACLAndAPIKeyIsolation(t *testing.T) {
	f := newOpenAIFixture(t, true)

	// 1. owner-a sees all tenant-a KBs, never tenant-b's kb-b.
	ownerRec := doOpenAIRequest(f.router, http.MethodGet, "/v1/models", "", map[string]string{
		"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "owner-a",
	})
	if ownerRec.Code != http.StatusOK {
		t.Fatalf("owner /v1/models status = %d: %s", ownerRec.Code, ownerRec.Body.String())
	}
	var ownerList contract.OpenAIModelList
	if err := json.Unmarshal(ownerRec.Body.Bytes(), &ownerList); err != nil {
		t.Fatalf("decode owner models: %v", err)
	}
	if ownerList.Object != "list" || len(ownerList.Data) != 3 {
		t.Fatalf("owner models = %+v, want 3 tenant-a KBs", ownerList)
	}
	for _, m := range ownerList.Data {
		if m.OwnedBy != "tenant-a" || m.Object != "model" || !strings.HasPrefix(m.ID, "kb:") {
			t.Fatalf("unexpected model entry: %+v", m)
		}
		if m.RAGKnowledgeBaseID == "kb-b" {
			t.Fatal("tenant-a leaked tenant-b knowledge base")
		}
	}

	// 2. viewer-a only sees kb-a (ACL filtered).
	viewerRec := doOpenAIRequest(f.router, http.MethodGet, "/v1/models", "", map[string]string{
		"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "viewer-a",
	})
	if viewerRec.Code != http.StatusOK {
		t.Fatalf("viewer /v1/models status = %d: %s", viewerRec.Code, viewerRec.Body.String())
	}
	var viewerList contract.OpenAIModelList
	if err := json.Unmarshal(viewerRec.Body.Bytes(), &viewerList); err != nil {
		t.Fatalf("decode viewer models: %v", err)
	}
	if len(viewerList.Data) != 1 || viewerList.Data[0].ID != "kb:kb-a" || viewerList.Data[0].RAGKnowledgeBaseName != "Engineering Docs" {
		t.Fatalf("viewer models = %+v, want only kb:kb-a", viewerList)
	}

	// 3. API Key Bearer rk_... scoped to kb-a only lists kb-a.
	_, rawKey, err := f.identities.CreateAPIKey(context.Background(), authz.Principal{
		TenantID: "tenant-a", SubjectID: "owner-a", CredentialType: "session",
	}, identity.CreateAPIKeyInput{
		Name:             "OpenAI Scoped Key",
		Capabilities:     []string{"knowledge_base:read", "chat"},
		KnowledgeBaseIDs: []string{"kb-a"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	keyRec := doOpenAIRequest(f.router, http.MethodGet, "/v1/models", "", map[string]string{
		"Authorization": "Bearer " + rawKey,
	})
	if keyRec.Code != http.StatusOK {
		t.Fatalf("api key /v1/models status = %d: %s", keyRec.Code, keyRec.Body.String())
	}
	var keyList contract.OpenAIModelList
	if err := json.Unmarshal(keyRec.Body.Bytes(), &keyList); err != nil {
		t.Fatalf("decode api key models: %v", err)
	}
	if len(keyList.Data) != 1 || keyList.Data[0].ID != "kb:kb-a" {
		t.Fatalf("api key scoped models = %+v, want only kb:kb-a", keyList)
	}
}

func TestOpenAIChatCompletionsSyncCitationsAndSessionReuse(t *testing.T) {
	f := newOpenAIFixture(t, true)
	headers := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "viewer-a"}

	// Sync completion with multimodal content array and citations enabled (default).
	rec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [
			{"role": "system", "content": "be concise"},
			{"role": "user", "content": [{"type": "text", "text": "How many annual leave days?"}]}
		],
		"stream": false
	}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync completion status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp contract.OpenAIChatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if resp.Object != "chat.completion" || !strings.HasPrefix(resp.ID, "chatcmpl-") || resp.Model != "kb:kb-a" {
		t.Fatalf("unexpected completion envelope: %+v", resp)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Role != "assistant" || resp.Choices[0].Message.Content != "Annual leave is 15 days [1]." || resp.Choices[0].FinishReason != "stop" {
		t.Fatalf("unexpected choices: %+v", resp.Choices)
	}
	if resp.Usage.PromptTokens != 18 || resp.Usage.CompletionTokens != 9 || resp.Usage.TotalTokens != 27 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.RAGStatus != conversation.AnswerCompleted || resp.RAGSessionID == "" || len(resp.RAGCitations) != 1 || resp.RAGCitations[0].ChunkID != "chunk-a1" {
		t.Fatalf("unexpected RAG metadata: %+v", resp)
	}

	// Reuse session_id and suppress citations via include_citations: false.
	rec2 := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "Follow-up about leave"}],
		"rag_options": {"session_id": "`+resp.RAGSessionID+`", "include_citations": false}
	}`, headers)
	if rec2.Code != http.StatusOK {
		t.Fatalf("reuse session status = %d: %s", rec2.Code, rec2.Body.String())
	}
	var resp2 contract.OpenAIChatCompletionResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode completion 2: %v", err)
	}
	if resp2.RAGSessionID != resp.RAGSessionID || len(resp2.RAGCitations) != 0 {
		t.Fatalf("expected reused session and omitted citations, got %+v", resp2)
	}
}

func TestOpenAIChatCompletionsStreamingSSEAndCitations(t *testing.T) {
	f := newOpenAIFixture(t, true)
	headers := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "owner-a"}

	rec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "What is the annual leave policy?"}],
		"stream": true
	}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("streaming completion status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	chunks, sawDone := parseOpenAISSE(t, rec.Body.String())
	if !sawDone {
		t.Fatalf("SSE stream missing data: [DONE]:\n%s", rec.Body.String())
	}
	if len(chunks) < 3 {
		t.Fatalf("expected role + delta + final chunks, got %d: %+v", len(chunks), chunks)
	}
	if chunks[0].Object != "chat.completion.chunk" || chunks[0].Choices[0].Delta.Role != "assistant" {
		t.Fatalf("first chunk must carry assistant role delta: %+v", chunks[0])
	}
	var combined strings.Builder
	for _, ch := range chunks {
		combined.WriteString(ch.Choices[0].Delta.Content)
	}
	if combined.String() != "Annual leave is 15 days [1]." {
		t.Fatalf("combined streamed text = %q, want %q", combined.String(), "Annual leave is 15 days [1].")
	}
	last := chunks[len(chunks)-1]
	if last.Choices[0].FinishReason == nil || *last.Choices[0].FinishReason != "stop" {
		t.Fatalf("final chunk missing finish_reason=stop: %+v", last)
	}
	if last.RAGStatus != conversation.AnswerCompleted || len(last.RAGCitations) != 1 || last.RAGCitations[0].ChunkID != "chunk-a1" {
		t.Fatalf("final chunk missing RAG status/citations: %+v", last)
	}
}

func TestOpenAIChatCompletionsRefusalRevocationAndDLPFailClosed(t *testing.T) {
	f := newOpenAIFixture(t, true)
	headers := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "owner-a"}

	// 1. Insufficient evidence in kb-empty -> refusal in both sync and streaming modes.
	syncRefusal := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-empty",
		"messages": [{"role": "user", "content": "Unanswerable question"}],
		"stream": false
	}`, headers)
	if syncRefusal.Code != http.StatusOK {
		t.Fatalf("refusal sync status = %d: %s", syncRefusal.Code, syncRefusal.Body.String())
	}
	var refResp contract.OpenAIChatCompletionResponse
	if err := json.Unmarshal(syncRefusal.Body.Bytes(), &refResp); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if refResp.RAGStatus != conversation.AnswerRefused || refResp.Choices[0].Message.Content == "" || len(refResp.RAGCitations) != 0 {
		t.Fatalf("expected refusal response, got %+v", refResp)
	}

	// 2. Streaming citation revocation: ungrounded deltas rejected by citation validator NEVER hit the wire; only refusal + content_filter + [DONE] are emitted.
	f.chatter.deltas = []string{"Ungrounded hallucination without citation."}
	f.chatter.text = "Ungrounded hallucination without citation."
	revokeRec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "Tell me about leave"}],
		"stream": true
	}`, headers)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("revoked stream status = %d: %s", revokeRec.Code, revokeRec.Body.String())
	}
	if strings.Contains(revokeRec.Body.String(), "Ungrounded hallucination") {
		t.Fatalf("P0-7 regression: unvalidated hallucinated delta leaked over OpenAI SSE stream:\n%s", revokeRec.Body.String())
	}
	chunks, sawDone := parseOpenAISSE(t, revokeRec.Body.String())
	if !sawDone || len(chunks) == 0 {
		t.Fatalf("revoked stream did not terminate cleanly with [DONE]")
	}
	last := chunks[len(chunks)-1]
	if last.RAGStatus != conversation.AnswerRefused || len(last.RAGCitations) != 0 {
		t.Fatalf("revoked stream final chunk = %+v, want REFUSED with 0 citations", last)
	}
	if last.Choices[0].FinishReason == nil || *last.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("revoked stream finish_reason = %v, want content_filter", last.Choices[0].FinishReason)
	}

	// 3. Output DLP active (fail-closed): raw deltas are NOT emitted; masked/refusal output is delivered cleanly.
	if _, err := f.dlpSvc.UpsertPolicy(context.Background(), authz.Principal{
		TenantID: "tenant-a", SubjectID: "owner-a",
	}, dlp.UpsertInput{
		KnowledgeBaseID: "kb-a",
		Enabled:         true,
		Mode:            dlp.ModeMask,
		ApplyOnOutput:   true,
	}); err != nil {
		t.Fatalf("upsert output DLP policy: %v", err)
	}
	f.chatter.deltas = []string{"Contact alice@corp.example [1]."}
	f.chatter.text = "Contact alice@corp.example [1]."
	dlpRec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "Who is the HR contact?"}],
		"stream": true
	}`, headers)
	if dlpRec.Code != http.StatusOK {
		t.Fatalf("DLP stream status = %d: %s", dlpRec.Code, dlpRec.Body.String())
	}
	if strings.Contains(dlpRec.Body.String(), "alice@corp.example") {
		t.Fatalf("output DLP leaked raw email over OpenAI SSE stream:\n%s", dlpRec.Body.String())
	}
	dlpChunks, dlpDone := parseOpenAISSE(t, dlpRec.Body.String())
	if !dlpDone || len(dlpChunks) < 2 {
		t.Fatalf("DLP stream did not finish cleanly: %s", dlpRec.Body.String())
	}
}

func TestOpenAIChatCompletionsErrorsAndAuthorization(t *testing.T) {
	f := newOpenAIFixture(t, true)
	viewerHeaders := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "viewer-a"}

	// 1. Unauthorized KB -> 403 permission_error in OpenAI envelope.
	unauthKB := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-secret",
		"messages": [{"role": "user", "content": "secret?"}]
	}`, viewerHeaders)
	if unauthKB.Code != http.StatusForbidden {
		t.Fatalf("unauthorized KB status = %d, want 403: %s", unauthKB.Code, unauthKB.Body.String())
	}
	var errResp contract.OpenAIErrorResponse
	if err := json.Unmarshal(unauthKB.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if errResp.Error.Type != "permission_error" || errResp.Error.Code != "forbidden" {
		t.Fatalf("unexpected 403 error envelope: %+v", errResp)
	}

	// 2. Nonexistent session_id -> 404 not_found_error.
	missingSession := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "hello"}],
		"rag_options": {"session_id": "conv-missing"}
	}`, viewerHeaders)
	if missingSession.Code != http.StatusNotFound {
		t.Fatalf("missing session status = %d, want 404: %s", missingSession.Code, missingSession.Body.String())
	}

	// 3. Invalid payloads -> 400 invalid_request_error.
	for name, body := range map[string]string{
		"bad json":           `{bad`,
		"missing model":      `{"messages":[{"role":"user","content":"hi"}]}`,
		"missing user msg":   `{"model":"kb:kb-a","messages":[{"role":"system","content":"sys"}]}`,
		"empty user content": `{"model":"kb:kb-a","messages":[{"role":"user","content":"   "}]}`,
	} {
		rec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", body, viewerHeaders)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
			continue
		}
		var oe contract.OpenAIErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &oe); err != nil || oe.Error.Type != "invalid_request_error" {
			t.Errorf("%s: unexpected OpenAI error envelope: %s", name, rec.Body.String())
		}
	}

	// 4. Unauthenticated request with DevAuth disabled -> 401 in OpenAI error envelope.
	fStrict := newOpenAIFixture(t, false)
	recUnauth := doOpenAIRequest(fStrict.router, http.MethodGet, "/v1/models", "", nil)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /v1/models status = %d, want 401: %s", recUnauth.Code, recUnauth.Body.String())
	}
	var unauthErr contract.OpenAIErrorResponse
	if err := json.Unmarshal(recUnauth.Body.Bytes(), &unauthErr); err != nil || unauthErr.Error.Type != "authentication_error" || unauthErr.Error.Code != "unauthenticated" {
		t.Fatalf("unauthenticated /v1/models did not return OpenAI error envelope: %s", recUnauth.Body.String())
	}

	// 5. Query DLP ModeBlock/ModeMask must never persist raw unscreened PII in conversations.title.
	if _, err := f.dlpSvc.UpsertPolicy(context.Background(), authz.Principal{
		TenantID: "tenant-a", SubjectID: "owner-a",
	}, dlp.UpsertInput{
		KnowledgeBaseID: "kb-a",
		Enabled:         true,
		Mode:            dlp.ModeBlock,
		ApplyOnQuery:    true,
	}); err != nil {
		t.Fatalf("upsert query DLP block policy: %v", err)
	}
	blockedRec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "Email secret-pii@corp.example about leave"}]
	}`, viewerHeaders)
	if blockedRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("query DLP block status = %d, want 422: %s", blockedRec.Code, blockedRec.Body.String())
	}
	var dlpErr contract.OpenAIErrorResponse
	if err := json.Unmarshal(blockedRec.Body.Bytes(), &dlpErr); err != nil || dlpErr.Error.Code != "dlp_policy_blocked" {
		t.Fatalf("unexpected query DLP block error envelope: %s", blockedRec.Body.String())
	}
	var convs []models.Conversation
	if err := f.db.Find(&convs, "tenant_id = ?", "tenant-a").Error; err != nil {
		t.Fatalf("list conversations: %v", err)
	}
	for _, conv := range convs {
		if strings.Contains(conv.Title, "secret-pii@corp.example") {
			t.Fatalf("raw unscreened PII leaked into conversations.title: %q", conv.Title)
		}
	}

	// Switch to ModeMask and verify title gets masked text (never raw email).
	if _, err := f.dlpSvc.UpsertPolicy(context.Background(), authz.Principal{
		TenantID: "tenant-a", SubjectID: "owner-a",
	}, dlp.UpsertInput{
		KnowledgeBaseID: "kb-a",
		Enabled:         true,
		Mode:            dlp.ModeMask,
		ApplyOnQuery:    true,
	}); err != nil {
		t.Fatalf("upsert query DLP mask policy: %v", err)
	}
	maskedRec := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "Contact masked-pii@corp.example about leave"}]
	}`, viewerHeaders)
	if maskedRec.Code != http.StatusOK {
		t.Fatalf("query DLP mask status = %d, want 200: %s", maskedRec.Code, maskedRec.Body.String())
	}
	var convsAfterMask []models.Conversation
	if err := f.db.Find(&convsAfterMask, "tenant_id = ?", "tenant-a").Error; err != nil {
		t.Fatalf("list conversations after mask: %v", err)
	}
	for _, conv := range convsAfterMask {
		if strings.Contains(conv.Title, "masked-pii@corp.example") {
			t.Fatalf("raw unscreened PII leaked into conversations.title under ModeMask: %q", conv.Title)
		}
	}
}

func parseOpenAISSE(t *testing.T, body string) ([]contract.OpenAIChatCompletionChunk, bool) {
	t.Helper()
	var chunks []contract.OpenAIChatCompletionChunk
	sawDone := false
	for _, block := range strings.Split(body, "\n\n") {
		line := strings.TrimSpace(block)
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk contract.OpenAIChatCompletionChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatalf("unmarshal OpenAI SSE chunk %q: %v", payload, err)
		}
		chunks = append(chunks, chunk)
	}
	return chunks, sawDone
}

func TestOpenAIChatCompletionsUpstreamErrorPropagationAndSanitization(t *testing.T) {
	// 1. Unit check for classifyAnswerFailure across all terminal statuses.
	cases := []struct {
		status     string
		errorCode  string
		wantIsErr  bool
		wantStatus int
		wantCode   string
	}{
		{conversation.AnswerTimedOut, conversation.CodeTimeout, true, http.StatusGatewayTimeout, "gateway_timeout"},
		{conversation.AnswerCancelled, conversation.CodeCancelled, true, http.StatusRequestTimeout, "request_cancelled"},
		{conversation.AnswerFailed, conversation.CodeModelError, true, http.StatusBadGateway, "bad_gateway"},
		{conversation.AnswerFailed, "unexpected_internal", true, http.StatusInternalServerError, "internal_error"},
		{conversation.AnswerRefused, conversation.CodeUngroundedAnswer, false, 0, ""},
		{conversation.AnswerCompleted, "", false, 0, ""},
	}
	for _, tc := range cases {
		spec, isErr := classifyAnswerFailure(tc.status, tc.errorCode)
		if isErr != tc.wantIsErr {
			t.Fatalf("classifyAnswerFailure(%q,%q) isErr=%v, want %v", tc.status, tc.errorCode, isErr, tc.wantIsErr)
		}
		if isErr && (spec.status != tc.wantStatus || spec.code != tc.wantCode) {
			t.Fatalf("classifyAnswerFailure(%q,%q) = (%d,%q), want (%d,%q)", tc.status, tc.errorCode, spec.status, spec.code, tc.wantStatus, tc.wantCode)
		}
	}

	// 2. End-to-end sync AND streaming HTTP propagation on /v1/chat/completions.
	f := newOpenAIFixture(t, true)
	headers := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "owner-a"}
	secretLeak := "postgres://admin:supersecret@db:5432/prod sk-live-99999"

	errScenarios := []struct {
		name       string
		chatErr    error
		cancelReq  bool
		wantStatus int
		wantCode   string
	}{
		{"timeout_504", context.DeadlineExceeded, false, http.StatusGatewayTimeout, "gateway_timeout"},
		{"cancelled_408", context.Canceled, true, http.StatusRequestTimeout, "request_cancelled"},
		{"model_error_502_sanitized", errors.New("upstream failed: " + secretLeak), false, http.StatusBadGateway, "bad_gateway"},
	}

	doReqWithCancel := func(body string, cancelOnCall bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if cancelOnCall {
			reqCtx, cancel := context.WithCancel(req.Context())
			req = req.WithContext(reqCtx)
			f.chatter.onCall = cancel
			defer func() {
				f.chatter.onCall = nil
				cancel()
			}()
		} else {
			f.chatter.onCall = nil
		}
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, req)
		return rec
	}

	for _, sc := range errScenarios {
		t.Run(sc.name+"_sync", func(t *testing.T) {
			f.chatter.err = sc.chatErr
			f.chatter.deltas = nil
			f.chatter.text = ""
			rec := doReqWithCancel(`{"model":"kb:kb-a","messages":[{"role":"user","content":"What is policy?"}]}`, sc.cancelReq)
			if rec.Code != sc.wantStatus {
				t.Fatalf("sync status = %d, want %d; body=%s", rec.Code, sc.wantStatus, rec.Body.String())
			}
			raw := rec.Body.String()
			if strings.Contains(raw, "supersecret") || strings.Contains(raw, "sk-live-99999") || strings.Contains(raw, "postgres://") {
				t.Fatalf("OpenAI sync error response leaked raw internal error: %s", raw)
			}
			var errResp contract.OpenAIErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decode OpenAI error envelope: %v (raw=%s)", err, raw)
			}
			if errResp.Error.Code != sc.wantCode || strings.TrimSpace(errResp.Error.Message) == "" {
				t.Fatalf("unexpected sync error envelope: %+v", errResp)
			}
		})

		t.Run(sc.name+"_stream_post_start", func(t *testing.T) {
			// Streaming headers flush on EventStatus before generation fails, so
			// OpenAI SSE must emit a sanitized SSE error frame + [DONE] with NO
			// fake fallback text and NO finish_reason=stop.
			f.chatter.err = sc.chatErr
			f.chatter.deltas = nil
			f.chatter.text = ""
			rec := doReqWithCancel(`{"model":"kb:kb-a","messages":[{"role":"user","content":"What is policy?"}],"stream":true}`, sc.cancelReq)
			raw := rec.Body.String()
			if strings.Contains(raw, "supersecret") || strings.Contains(raw, "sk-live-99999") || strings.Contains(raw, "postgres://") {
				t.Fatalf("OpenAI stream error leaked raw internal error: %s", raw)
			}
			if !strings.Contains(raw, `"code":"`+sc.wantCode+`"`) || !strings.Contains(raw, "data: [DONE]") {
				t.Fatalf("stream post-start missing sanitized error code %q or [DONE]: %s", sc.wantCode, raw)
			}
			if strings.Contains(raw, `"finish_reason":"stop"`) || strings.Contains(raw, "insufficient evidence") {
				t.Fatalf("stream post-start must not emit fake fallback text or finish_reason=stop: %s", raw)
			}
		})
	}

	// 2b. Streaming pre-start (!stream.isStarted()): idempotent replay of an
	//     already-failed answer returns the proper HTTP error status + JSON envelope.
	now := time.Now().UTC()
	convPre := models.Conversation{
		ID: "conv-openai-prestart", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "owner-a",
		Title: "prestart", CreatedAt: now, UpdatedAt: now,
	}
	if err := f.db.Create(&convPre).Error; err != nil {
		t.Fatalf("seed conv-openai-prestart: %v", err)
	}
	if err := f.db.Create(&models.Message{
		ID: "msg-openai-prestart", ConversationID: convPre.ID, TenantID: "tenant-a", UserID: "owner-a",
		RequestID: "req-openai-prestart-504", Role: conversation.MessageRoleAssistant,
		Content: "fallback", Status: conversation.AnswerTimedOut, ErrorCode: conversation.CodeTimeout,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed msg-openai-prestart: %v", err)
	}
	reqPre := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "What is policy?"}],
		"stream": true,
		"rag_options": {"session_id": "conv-openai-prestart"}
	}`))
	reqPre.Header.Set("Content-Type", "application/json")
	reqPre.Header.Set("X-Request-ID", "req-openai-prestart-504")
	for k, v := range headers {
		reqPre.Header.Set(k, v)
	}
	recPre := httptest.NewRecorder()
	f.router.ServeHTTP(recPre, reqPre)
	if recPre.Code != http.StatusGatewayTimeout {
		t.Fatalf("stream pre-start status = %d, want 504; body=%s", recPre.Code, recPre.Body.String())
	}
	var preErr contract.OpenAIErrorResponse
	if err := json.Unmarshal(recPre.Body.Bytes(), &preErr); err != nil || preErr.Error.Code != "gateway_timeout" {
		t.Fatalf("stream pre-start envelope = %+v (raw=%s), want gateway_timeout", preErr, recPre.Body.String())
	}

	// 3. AnswerRefused MUST still return 200 OK with finish_reason="content_filter" on sync & stream.
	f.chatter.err = nil
	f.chatter.deltas = []string{"Ungrounded answer with no citations."}
	f.chatter.text = "Ungrounded answer with no citations."

	refusedSync := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "What is policy?"}]
	}`, headers)
	if refusedSync.Code != http.StatusOK {
		t.Fatalf("refused sync status = %d, want 200: %s", refusedSync.Code, refusedSync.Body.String())
	}
	var syncResp contract.OpenAIChatCompletionResponse
	if err := json.Unmarshal(refusedSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("decode refused sync response: %v", err)
	}
	if len(syncResp.Choices) != 1 || syncResp.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("refused sync choices = %+v, want finish_reason=content_filter", syncResp.Choices)
	}

	refusedStream := doOpenAIRequest(f.router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"messages": [{"role": "user", "content": "What is policy?"}],
		"stream": true
	}`, headers)
	if refusedStream.Code != http.StatusOK {
		t.Fatalf("refused stream status = %d, want 200: %s", refusedStream.Code, refusedStream.Body.String())
	}
	refusedChunks, sawDone := parseOpenAISSE(t, refusedStream.Body.String())
	if !sawDone || len(refusedChunks) == 0 {
		t.Fatalf("refused stream did not complete cleanly: %s", refusedStream.Body.String())
	}
	lastChoice := refusedChunks[len(refusedChunks)-1].Choices
	if len(lastChoice) != 1 || lastChoice[0].FinishReason == nil || *lastChoice[0].FinishReason != "content_filter" {
		t.Fatalf("refused stream final finish_reason = %+v, want content_filter", lastChoice)
	}

	// 4. Streaming post-start error emits SSE error frame + [DONE] with NO fake fallback text or finish_reason=stop.
	recPostStart := httptest.NewRecorder()
	cPostStart, _ := gin.CreateTestContext(recPostStart)
	postStream := newOpenAISSEStream(cPostStart, time.Now().Unix(), "kb:kb-a")
	if err := postStream.ensureStarted(); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	spec, _ := classifyAnswerFailure(conversation.AnswerFailed, conversation.CodeModelError)
	if err := postStream.emitErrorSpec(spec, nil); err != nil {
		t.Fatalf("emitErrorSpec: %v", err)
	}
	postBody := recPostStart.Body.String()
	if !strings.Contains(postBody, `"code":"bad_gateway"`) || !strings.Contains(postBody, "data: [DONE]") {
		t.Fatalf("post-start SSE error frame missing bad_gateway or [DONE]: %q", postBody)
	}
	if strings.Contains(postBody, `"finish_reason":"stop"`) || strings.Contains(postBody, "insufficient evidence") {
		t.Fatalf("post-start SSE error must not emit fake fallback text or finish_reason=stop: %q", postBody)
	}
}

func TestOpenAIContextCanceledReturns499RequestCancelled(t *testing.T) {
	spec := classifyDomainError(context.Canceled)
	if spec.status != 499 || spec.code != "request_cancelled" {
		t.Fatalf("classifyDomainError(context.Canceled) = %+v, want status=499 code=request_cancelled", spec)
	}
	resp := buildOpenAIErrorResponseFromSpec(spec, context.Canceled)
	if resp.Error.Type != "request_cancelled" || resp.Error.Code != "request_cancelled" || resp.Error.Message != "request was cancelled" {
		t.Fatalf("buildOpenAIErrorResponseFromSpec(499) = %+v, want type=request_cancelled code=request_cancelled", resp)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v1/canceled", func(c *gin.Context) {
		writeOpenAIError(c, context.Canceled)
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/canceled", nil))
	if rec.Code != 499 {
		t.Fatalf("writeOpenAIError(context.Canceled) status = %d, want 499; body=%s", rec.Code, rec.Body.String())
	}
	var wire contract.OpenAIErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode 499 OpenAI error response: %v (body=%s)", err, rec.Body.String())
	}
	if wire.Error.Type != "request_cancelled" || wire.Error.Code != "request_cancelled" {
		t.Fatalf("writeOpenAIError(context.Canceled) body = %+v, want type=request_cancelled code=request_cancelled", wire)
	}
}
