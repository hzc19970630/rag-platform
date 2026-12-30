package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/transport/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type flushOrderSpyWriter struct {
	header  http.Header
	events  []string
	flushed bool
}

func (w *flushOrderSpyWriter) Header() http.Header         { return w.header }
func (w *flushOrderSpyWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *flushOrderSpyWriter) WriteHeader(int)             {}
func (w *flushOrderSpyWriter) Flush() {
	w.flushed = true
	w.events = append(w.events, "flush")
}

func TestStreamableSessionCaptureWriterCapturesBeforeFlush(t *testing.T) {
	spy := &flushOrderSpyWriter{header: make(http.Header)}
	var capturedID string
	writer := &streamableSessionCaptureWriter{
		ResponseWriter: spy,
		onSessionID: func(id string) {
			capturedID = id
			spy.events = append(spy.events, "capture:"+id)
		},
	}

	// Flushing before the session header exists must not latch captured=true.
	writer.Flush()
	if capturedID != "" {
		t.Fatalf("unexpected capture before header set: %q", capturedID)
	}
	spy.events = nil

	// Once Mcp-Session-Id is set, Flush must bind the session BEFORE flushing.
	writer.Header().Set(mcpHeaderSessionID, "sess-123")
	writer.Flush()

	if capturedID != "sess-123" || !spy.flushed {
		t.Fatalf("expected session captured and flushed, got id=%q flushed=%v", capturedID, spy.flushed)
	}
	if len(spy.events) != 2 || spy.events[0] != "capture:sess-123" || spy.events[1] != "flush" {
		t.Fatalf("expected capture before flush, got event order %v", spy.events)
	}

	// Concurrent WriteHeader + Flush must serialize so Flush cannot emit headers before onSessionID completes.
	var mu sync.Mutex
	order := []string{}
	startedCapture := make(chan struct{})
	releaseCapture := make(chan struct{})
	flushDone := make(chan struct{})
	concSpy := &concurrentFlushSpyWriter{
		header: make(http.Header),
		onFlush: func() {
			mu.Lock()
			order = append(order, "flush")
			mu.Unlock()
		},
	}
	concWriter := &streamableSessionCaptureWriter{
		ResponseWriter: concSpy,
		onSessionID: func(id string) {
			close(startedCapture)
			<-releaseCapture
			mu.Lock()
			order = append(order, "capture-done:"+id)
			mu.Unlock()
		},
	}
	concWriter.Header().Set(mcpHeaderSessionID, "sess-race")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		concWriter.WriteHeader(http.StatusOK)
	}()
	<-startedCapture
	go func() {
		defer close(flushDone)
		concWriter.Flush()
	}()
	select {
	case <-flushDone:
		t.Fatal("Flush returned before in-flight onSessionID completed")
	case <-time.After(25 * time.Millisecond):
	}
	close(releaseCapture)
	<-flushDone
	wg.Wait()
	if len(order) != 2 || order[0] != "capture-done:sess-race" || order[1] != "flush" {
		t.Fatalf("expected capture-done before flush under concurrency, got %v", order)
	}
}

type concurrentFlushSpyWriter struct {
	header  http.Header
	onFlush func()
}

func (w *concurrentFlushSpyWriter) Header() http.Header         { return w.header }
func (w *concurrentFlushSpyWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *concurrentFlushSpyWriter) WriteHeader(int)             {}
func (w *concurrentFlushSpyWriter) Flush()                      { w.onFlush() }

func TestInProcessMCPBackendNilServiceChecksAndErrorMapping(t *testing.T) {
	backend := &inProcessMCPBackend{}
	ctx := context.Background()

	assertUnavailable := func(name string, err error) {
		t.Helper()
		var statusErr *mcpserver.StatusError
		if !errors.As(err, &statusErr) || statusErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("%s with nil service = %v, want 503 StatusError", name, err)
		}
	}

	_, err := backend.LoadIdentity(ctx)
	assertUnavailable("LoadIdentity", err)
	_, _, err = backend.ListKnowledgeBases(ctx)
	assertUnavailable("ListKnowledgeBases", err)
	_, err = backend.GetKnowledgeBase(ctx, "kb-1")
	assertUnavailable("GetKnowledgeBase", err)
	_, _, err = backend.CountKnowledgeBaseDocuments(ctx, "kb-1")
	assertUnavailable("CountKnowledgeBaseDocuments", err)
	_, err = backend.ListDocuments(ctx, "kb-1", "", 10)
	assertUnavailable("ListDocuments", err)
	_, err = backend.ListFolders(ctx, "kb-1")
	assertUnavailable("ListFolders", err)
	_, err = backend.ListTags(ctx, "kb-1")
	assertUnavailable("ListTags", err)
	_, err = backend.GetDocument(ctx, "doc-1")
	assertUnavailable("GetDocument", err)
	_, err = backend.GetDocumentContent(ctx, "doc-1")
	assertUnavailable("GetDocumentContent", err)
	_, err = backend.GetDocumentStatus(ctx, "doc-1")
	assertUnavailable("GetDocumentStatus", err)
	_, err = backend.Search(ctx, mcpserver.SearchParams{Query: "q"})
	assertUnavailable("Search", err)
	_, err = backend.Ask(ctx, mcpserver.AskParams{Question: "q"})
	assertUnavailable("Ask", err)
	_, err = backend.GetCitation(ctx, "chk-1")
	assertUnavailable("GetCitation", err)
	_, err = backend.ListTables(ctx, "kb-1")
	assertUnavailable("ListTables", err)
	_, err = backend.QueryTable(ctx, "kb-1", "q", "")
	assertUnavailable("QueryTable", err)
	_, err = backend.UploadDocument(ctx, mcpserver.UploadDocumentParams{KnowledgeBaseID: "kb-1"})
	assertUnavailable("UploadDocument", err)
	_, err = backend.CreateFolder(ctx, "kb-1", "f", "")
	assertUnavailable("CreateFolder", err)
	_, err = backend.MoveDocuments(ctx, "kb-1", []string{"d1"}, "")
	assertUnavailable("MoveDocuments", err)
	_, err = backend.CreateTag(ctx, "kb-1", "t")
	assertUnavailable("CreateTag", err)
	_, err = backend.TagDocuments(ctx, "kb-1", []string{"d1"}, []string{"t1"})
	assertUnavailable("TagDocuments", err)
	_, err = backend.UntagDocuments(ctx, "kb-1", []string{"d1"}, []string{"t1"})
	assertUnavailable("UntagDocuments", err)
	_, err = backend.SetFolderACL(ctx, mcpserver.SetFolderACLParams{FolderID: "f1", UserID: "u1", Role: "viewer"})
	assertUnavailable("SetFolderACL", err)

	for _, tc := range []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{apperror.ErrPasswordChangeRequired, http.StatusForbidden, apperror.CodePasswordChangeRequired},
		{apperror.ErrEgressDenied, http.StatusForbidden, apperror.CodeEgressDenied},
		{apperror.ErrDLPBlocked, http.StatusUnprocessableEntity, apperror.CodeDLPBlocked},
	} {
		mapped := mapDomainError(tc.err)
		var statusErr *mcpserver.StatusError
		if !errors.As(mapped, &statusErr) || statusErr.Status != tc.wantStatus || statusErr.Code != tc.wantCode {
			t.Fatalf("mapDomainError(%v) = %+v, want %d/%s", tc.err, mapped, tc.wantStatus, tc.wantCode)
		}
	}
}

func TestRemoteMCPBlocksMustChangePasswordAndSearchOnlyResourceRead(t *testing.T) {
	// 1. MustChangePassword session bearer is rejected on /api/v1/mcp with 403 password_change_required.
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := identity.BootstrapLocalAdmin(t.Context(), db, identity.BootstrapLocalAdminInput{
		TenantID: "tenant-local", TenantName: "Local Org",
		Email: "mcp-admin@local.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper",
		LocalAdmin:   identity.LocalAdminOptions{Enabled: true, RateLimitPerMinute: 10, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	cfg := config.Config{
		AppEnv: "test",
		Auth:   config.AuthConfig{CookieName: "rag_session", LocalAdmin: config.LocalAdminConfig{Enabled: true, RateLimitPerMinute: 10, PasswordMinLength: 12}},
		MCP:    config.MCPConfig{RemoteEnabled: true, RemoteMaxSessions: 8, RemoteMaxSessionsPerTenant: 4},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(600),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	loginResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mcp-admin@local.test","password":"InitPassword#2026!"}`)
	if loginResp.Code != http.StatusOK {
		t.Fatalf("local login = %d: %s", loginResp.Code, loginResp.Body.String())
	}
	var loginBody contract.DevLoginResponse
	_ = json.Unmarshal(loginResp.Body.Bytes(), &loginBody)

	mcpResp := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, loginBody.Token)
	if mcpResp.Code != http.StatusForbidden || !strings.Contains(mcpResp.Body.String(), apperror.CodePasswordChangeRequired) {
		t.Fatalf("remote MCP while mustChangePassword = %d %s, want 403 password_change_required", mcpResp.Code, mcpResp.Body.String())
	}

	// 2. End-to-end hosted remote MCP: search-only API key CANNOT bypass allowlist via resources/read.
	h := newRemoteMCPHarness(t, nil)
	ownerA := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	_, searchOnlyTok, err := h.identitySvc.CreateAPIKey(context.Background(), ownerA, identity.CreateAPIKeyInput{
		Name:             "remote-search-only",
		Capabilities:     []string{"knowledge_base:read"},
		KnowledgeBaseIDs: []string{"kb-a1"},
		AllowedMCPTools:  []string{mcptools.Search},
	})
	if err != nil {
		t.Fatalf("create search-only key: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "restricted-remote-client", Version: "1.0"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: searchOnlyTok}},
	}, nil)
	if err != nil {
		t.Fatalf("connect restricted remote MCP: %v", err)
	}
	defer sess.Close()

	for _, uri := range []string{
		"rag://knowledge-bases/kb-a1",
		"rag://knowledge-bases/kb-a1/documents/doc-a1",
		"rag://documents/doc-a1/content",
	} {
		if _, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri}); err == nil {
			t.Fatalf("search-only key on hosted remote MCP must not read %s", uri)
		}
	}
}

func TestAPIKeyBlockedFromTenantMemberWritesAndAuditQuery(t *testing.T) {
	router, _ := newAuthFlowRouter(t)
	login := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	if login.Code != http.StatusOK {
		t.Fatalf("dev-login = %d: %s", login.Code, login.Body.String())
	}
	var session contract.DevLoginResponse
	_ = json.Unmarshal(login.Body.Bytes(), &session)

	// Create an unrestricted owner API key (empty allowedMcpTools).
	createKey := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/api-keys", `{"name":"unrestricted-owner"}`, session.Token)
	if createKey.Code != http.StatusCreated {
		t.Fatalf("create api key = %d: %s", createKey.Code, createKey.Body.String())
	}
	var created contract.APIKeyCreateResponse
	_ = json.Unmarshal(createKey.Body.Bytes(), &created)

	// API key must be rejected with 403 on /tenant/members (read & write) and /audit endpoints.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/tenant/members", ""},
		{http.MethodPost, "/api/v1/tenant/members", `{"userId":"owner-b","role":"viewer"}`},
		{http.MethodPatch, "/api/v1/tenant/members/viewer-a", `{"role":"admin"}`},
		{http.MethodDelete, "/api/v1/tenant/members/viewer-a", ""},
		{http.MethodGet, "/api/v1/audit", ""},
		{http.MethodGet, "/api/v1/audit/authorization", ""},
	} {
		rec := authRequestWithBearer(t, router, tc.method, tc.path, tc.body, created.Token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with API key = %d, want 403: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Session token continues to work on GET /audit, GET /audit/authorization, and /tenant/members.
	if rec := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/audit", "", session.Token); rec.Code != http.StatusOK {
		t.Fatalf("GET /audit with session = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/audit/authorization", "", session.Token); rec.Code != http.StatusOK {
		t.Fatalf("GET /audit/authorization with session = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/tenant/members", "", session.Token); rec.Code != http.StatusOK {
		t.Fatalf("GET /tenant/members with session = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := authRequestWithBearer(t, router, http.MethodPatch, "/api/v1/tenant/members/viewer-a", `{"role":"member"}`, session.Token); rec.Code != http.StatusNoContent {
		t.Fatalf("PATCH /tenant/members with session = %d, want 204: %s", rec.Code, rec.Body.String())
	}
}

func TestLDAPLoginRateLimitingAndRedirectAuthErrorEscaping(t *testing.T) {
	// 1. LDAP login enforces IP + username rate limiting.
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper",
		LDAP: identity.LDAPOptions{
			Enabled:        true,
			URL:            "ldaps://127.0.0.1:1",
			BaseDN:         "dc=example,dc=com",
			UserFilter:     "(uid=%s)",
			TenantID:       "tenant-a",
			TimeoutSeconds: 1,
		},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	cfg := config.Config{
		AppEnv:       "test",
		WebPublicURL: "https://web.example",
		Auth: config.AuthConfig{
			CookieName: "rag_session",
			LocalAdmin: config.LocalAdminConfig{RateLimitPerMinute: 2},
		},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(600)}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	for attempt := 1; attempt <= 2; attempt++ {
		rec := authRequest(t, router, http.MethodPost, "/api/v1/auth/ldap/login", `{"username":"alice","password":"wrong"}`)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d unexpectedly rate limited", attempt)
		}
	}
	limited := authRequest(t, router, http.MethodPost, "/api/v1/auth/ldap/login", `{"username":"alice","password":"wrong"}`)
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd LDAP attempt = %d (Retry-After=%q), want 429", limited.Code, limited.Header().Get("Retry-After"))
	}

	// 2. redirectAuthError must URL-escape provider error parameter to prevent query injection.
	injected := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state=abc&error=access_denied%26next%3Dhttps://evil.test", "",
		&http.Cookie{Name: oidcStateCookie, Value: "abc"},
		&http.Cookie{Name: oidcNonceCookie, Value: "nonce"},
		&http.Cookie{Name: oidcVerifierCookie, Value: "verifier"},
	)
	if injected.Code != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", injected.Code)
	}
	loc := injected.Header().Get("Location")
	if strings.Contains(loc, "&next=") || !strings.HasPrefix(loc, "https://web.example/login?error=access_denied%26next%3D") {
		t.Fatalf("redirectAuthError failed to escape error code: Location=%q", loc)
	}
}

func TestSyncAskIdempotentRetryStreamsRecordedAnswer(t *testing.T) {
	router, db := newProjectionHTTPRouter(t)
	now := time.Now().UTC()

	create := projectionRequest(t, router, http.MethodPost, "/api/v1/sessions", `{"knowledge_base_id":"kb-a","title":"Sync Retry"}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create session = %d: %s", create.Code, create.Body.String())
	}
	var session struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(create.Body.Bytes(), &session)

	// Seed an already-completed assistant answer for requestId="req-idem-1" to simulate an idempotent retry.
	if err := db.Create(&models.Message{
		ID: "msg-idem-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: session.ID,
		UserID: "owner-a", RequestID: "req-idem-1", Role: "assistant",
		Content: "Recorded idempotent answer.", Status: "COMPLETED",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed assistant message: %v", err)
	}

	retry := projectionRequest(t, router, http.MethodPost, "/api/v1/sessions/"+session.ID+"/messages", `{"query":"repeat question","requestId":"req-idem-1"}`)
	if retry.Code != http.StatusOK {
		t.Fatalf("sync idempotent retry status = %d, want 200: %s", retry.Code, retry.Body.String())
	}
	if ct := retry.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("sync idempotent retry Content-Type = %q, want text/event-stream", ct)
	}
	body := retry.Body.String()
	for _, want := range []string{"event: answer", "Recorded idempotent answer.", "event: complete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("sync idempotent retry SSE body missing %q: %q", want, body)
		}
	}
}

func TestRouterCORSDevHeadersAndRequestIDResponseHeader(t *testing.T) {
	// Production / DevAuthEnabled=false allows configured WebPublicURL origin
	// without exposing X-Dev-User-ID or X-Dev-Tenant-ID, and omits CORS headers
	// when Origin is absent or disallowed.
	prodRouter := NewRouter(config.Config{
		AppEnv:       "production",
		WebPublicURL: "https://app.example.com",
		Auth:         config.AuthConfig{DevAuthEnabled: false},
	})
	prodNoOrigin := httptest.NewRecorder()
	prodRouter.ServeHTTP(prodNoOrigin, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if got := prodNoOrigin.Header().Get("Access-Control-Allow-Headers"); got != "" {
		t.Fatalf("no-origin request must not emit Access-Control-Allow-Headers: %q", got)
	}
	// X-Request-ID must be generated and written when absent.
	genID := prodNoOrigin.Header().Get("X-Request-ID")
	if genID == "" {
		t.Fatal("expected generated X-Request-ID response header when caller omitted it")
	}

	prodAllowedReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	prodAllowedReq.Header.Set("Origin", "https://app.example.com:443")
	prodRec := httptest.NewRecorder()
	prodRouter.ServeHTTP(prodRec, prodAllowedReq)
	if got := prodRec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com:443" {
		t.Fatalf("production allowed WebPublicURL origin = %q, want https://app.example.com:443", got)
	}
	allowProd := prodRec.Header().Get("Access-Control-Allow-Headers")
	if allowProd == "" || strings.Contains(allowProd, "X-Dev-User-ID") || strings.Contains(allowProd, "X-Dev-Tenant-ID") {
		t.Fatalf("production CORS must emit headers without dev headers: %q", allowProd)
	}

	// DevAuthEnabled=true in development includes X-Dev-* headers for allowed origins and echoes caller X-Request-ID.
	devRouter := NewRouter(config.Config{AppEnv: "development", Auth: config.AuthConfig{DevAuthEnabled: true}})
	devReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	devReq.Header.Set("Origin", "http://localhost:5173")
	devReq.Header.Set("X-Request-ID", "client-req-42")
	devRec := httptest.NewRecorder()
	devRouter.ServeHTTP(devRec, devReq)
	allowDev := devRec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(allowDev, "X-Dev-User-ID") || !strings.Contains(allowDev, "X-Dev-Tenant-ID") {
		t.Fatalf("dev-auth CORS should include dev headers: %q", allowDev)
	}
	if got := devRec.Header().Get("X-Request-ID"); got != "client-req-42" {
		t.Fatalf("X-Request-ID = %q, want client-req-42", got)
	}

	// Non-ASCII and control characters in caller X-Request-ID are stripped to printable ASCII.
	dirtyReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	dirtyReq.Header.Set("X-Request-ID", "req-\r\nInjected:1-测试-ok")
	dirtyRec := httptest.NewRecorder()
	devRouter.ServeHTTP(dirtyRec, dirtyReq)
	if got := dirtyRec.Header().Get("X-Request-ID"); got != "req-Injected:1--ok" {
		t.Fatalf("sanitized X-Request-ID = %q, want req-Injected:1--ok", got)
	}
}

func TestRemoteMCPRefreshesPerRequestAuditMetadata(t *testing.T) {
	h := newRemoteMCPHarness(t, nil)

	// 1. Initialize stateful session with initial request metadata.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"meta-probe","version":"1.0"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(initBody))
	initReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initReq.Header.Set("X-Request-ID", "req-session-init")
	initReq.Header.Set("User-Agent", "InitAgent/1.0")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	initResp.Body.Close()
	sessionID := initResp.Header.Get(mcpHeaderSessionID)
	if initResp.StatusCode != http.StatusOK || sessionID == "" {
		t.Fatalf("initialize status=%d sessionID=%q", initResp.StatusCode, sessionID)
	}

	// Send initialized notification.
	notifReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Accept", "application/json, text/event-stream")
	notifReq.Header.Set(mcpHeaderSessionID, sessionID)
	notifResp, err := http.DefaultClient.Do(notifReq)
	if err != nil {
		t.Fatalf("notifications/initialized: %v", err)
	}
	notifResp.Body.Close()

	// 2. Call a tool on the SAME session with a distinct X-Request-ID and User-Agent.
	callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_knowledge_bases","arguments":{}}}`
	callReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(callBody))
	callReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	callReq.Header.Set("Content-Type", "application/json")
	callReq.Header.Set("Accept", "application/json, text/event-stream")
	callReq.Header.Set(mcpHeaderSessionID, sessionID)
	callReq.Header.Set("X-Request-ID", "req-tool-call-2")
	callReq.Header.Set("User-Agent", "ToolAgent/2.0")
	callResp, err := http.DefaultClient.Do(callReq)
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	callResp.Body.Close()
	if callResp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call status = %d, want 200", callResp.StatusCode)
	}

	// Telemetry row must record the per-request X-Request-ID, not stale req-session-init.
	var inv models.MCPToolInvocation
	if err := h.db.Where("tenant_id = ? AND tool_name = ?", "tenant-a", mcptools.ListKnowledgeBases).Order("id desc").First(&inv).Error; err != nil {
		t.Fatalf("load mcp invocation: %v", err)
	}
	if inv.RequestID != "req-tool-call-2" {
		t.Fatalf("recorded MCP invocation RequestID = %q, want req-tool-call-2 (stale session metadata leaked)", inv.RequestID)
	}

	// Direct unit verification of liveContext + auditPrincipal refreshing IP/UserAgent/RequestID.
	backend := &inProcessMCPBackend{
		basePrincipal: authz.Principal{
			TenantID:  "tenant-a",
			SubjectID: "owner-a",
			RequestID: "req-stale",
			IPAddress: "192.0.2.1",
			UserAgent: "OldAgent/1.0",
		},
	}
	reqCtx := context.WithValue(context.Background(), mcpRemoteAuthCtxKey{}, mcpRemoteAuth{
		RequestID: "req-fresh",
		Principal: authz.Principal{
			TenantID:  "tenant-a",
			SubjectID: "owner-a",
			RequestID: "req-fresh",
			IPAddress: "198.51.100.77",
			UserAgent: "FreshAgent/2.0",
		},
	})
	refreshed := backend.auditPrincipal(reqCtx)
	if refreshed.RequestID != "req-fresh" || refreshed.IPAddress != "198.51.100.77" || refreshed.UserAgent != "FreshAgent/2.0" {
		t.Fatalf("auditPrincipal failed to refresh request metadata: %+v", refreshed)
	}
}
