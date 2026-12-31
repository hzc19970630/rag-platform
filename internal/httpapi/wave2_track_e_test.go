package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/llm"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/platform/storage"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Compile-time checks confirming production object stores satisfy streaming
// ingestion.ReaderObjectStore so putStreamedObject streams straight to S3/MinIO.
var (
	_ ingestion.ReaderObjectStore = (*storage.S3Store)(nil)
	_ ingestion.ReaderObjectStore = (*legalhold.GuardedObjectStore)(nil)
)

type trackEReaderObjectStore struct {
	data           map[string][]byte
	putCalls       atomic.Int32
	putReaderCalls atomic.Int32
}

func (s *trackEReaderObjectStore) Put(_ context.Context, key string, content []byte, _ string) error {
	s.putCalls.Add(1)
	s.data[key] = append([]byte(nil), content...)
	return nil
}

func (s *trackEReaderObjectStore) PutReader(_ context.Context, key string, body io.Reader, size int64, _ string) error {
	s.putReaderCalls.Add(1)
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(raw)) != size {
		return io.ErrUnexpectedEOF
	}
	s.data[key] = raw
	return nil
}

func (s *trackEReaderObjectStore) Get(_ context.Context, key string) ([]byte, error) {
	return s.data[key], nil
}

func (s *trackEReaderObjectStore) Stat(_ context.Context, key string) (int64, error) {
	return int64(len(s.data[key])), nil
}

func (s *trackEReaderObjectStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data[key])), nil
}

func (s *trackEReaderObjectStore) Delete(_ context.Context, key string) error {
	delete(s.data, key)
	return nil
}

func (s *trackEReaderObjectStore) DeletePrefix(_ context.Context, prefix string) error {
	for k := range s.data {
		if strings.HasPrefix(k, prefix) {
			delete(s.data, k)
		}
	}
	return nil
}

type trackENoopPublisher struct{}

func (trackENoopPublisher) Publish(context.Context, ingestion.Task) error        { return nil }
func (trackENoopPublisher) RemoveArchived(context.Context, ingestion.Task) error { return nil }

func TestDocumentUploadStreamsViaReaderAndUnifies413Status(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql db: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.AuditLog{}, &models.AuthSession{}, &models.APIKey{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{}, &models.Tag{}, &models.DocumentTag{},
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{}, &models.StageRun{},
		&models.OutboxEvent{}, &models.UploadSession{}, &models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "A", Quota: "{}", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "o@a.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	identSvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:0123456789abcdef0123456789abcdef"}, ActiveKeyID: "test",
		SessionTTLSeconds: 3600, APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	objects := &trackEReaderObjectStore{data: map[string][]byte{}}
	ingSvc := ingestion.NewService(db, authzSvc, objects, trackENoopPublisher{}, 64, 30, ingestion.Quota{})

	cfg := config.Config{
		AppEnv:       "test",
		MaxFileBytes: 64,
		Auth:         config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identSvc,
		Authorization: authzSvc,
		Ingestion:     ingSvc,
		Limiter:       ratelimit.New(0),
	}, slog.Default())

	// 1. Valid upload streams via PutReader (never Put) and boundedUploadReader
	//    preserves io.ReadSeeker so rewind + limit checks work without /tmp duplication.
	bounded := newBoundedUploadReader(bytes.NewReader([]byte("0123456789")), 10)
	rs, isSeekable := bounded.(io.ReadSeeker)
	if !isSeekable {
		t.Fatal("newBoundedUploadReader must preserve io.ReadSeeker for seekable files")
	}
	firstPass, err := io.ReadAll(rs)
	if err != nil || string(firstPass) != "0123456789" {
		t.Fatalf("first pass bounded read = (%q, %v)", string(firstPass), err)
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek(0, SeekStart): %v", err)
	}
	secondPass, err := io.ReadAll(rs)
	if err != nil || string(secondPass) != "0123456789" {
		t.Fatalf("second pass bounded read after rewind = (%q, %v)", string(secondPass), err)
	}

	okRec := multipartDocumentRequest(t, router, "/api/v1/knowledge-bases/kb-a/documents", "stream.txt", []byte("small streamed body"))
	if okRec.Code != http.StatusAccepted {
		t.Fatalf("upload status = %d, want 202: %s", okRec.Code, okRec.Body.String())
	}
	if objects.putReaderCalls.Load() != 1 || objects.putCalls.Load() != 0 {
		t.Fatalf("expected PutReader=1 Put=0, got PutReader=%d Put=%d", objects.putReaderCalls.Load(), objects.putCalls.Load())
	}

	// 2. Oversized multipart upload returns 413 payload_too_large.
	bigRec := multipartDocumentRequest(t, router, "/api/v1/knowledge-bases/kb-a/documents", "huge.txt", bytes.Repeat([]byte("x"), 128))
	if bigRec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(bigRec.Body.String(), "payload_too_large") {
		t.Fatalf("oversized multipart upload = %d body=%s, want 413 payload_too_large", bigRec.Code, bigRec.Body.String())
	}

	// 3. Oversized upload part PUT returns 413 payload_too_large.
	partReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/upl-1/parts/1", bytes.NewReader(bytes.Repeat([]byte("y"), 128)))
	partReq.ContentLength = 128
	partReq.Header.Set("X-Dev-User-ID", "owner-a")
	partReq.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	partRec := httptest.NewRecorder()
	router.ServeHTTP(partRec, partReq)
	if partRec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(partRec.Body.String(), "payload_too_large") {
		t.Fatalf("oversized upload part = %d body=%s, want 413 payload_too_large", partRec.Code, partRec.Body.String())
	}
}

func TestDroppedQueryParametersWiredOnAuditAuthorizationAndEDiscoveryExports(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.AuditLog{}, &models.AuthSession{}, &models.APIKey{},
		&models.LegalHold{}, &models.RetentionPolicy{}, &models.EDiscoveryExport{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "o@a.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error

	for _, row := range []models.AuditLog{
		{TenantID: "tenant-a", ActorID: "alice", Action: "delete", ResourceType: "document", ResourceID: "doc-1", Allowed: false, CreatedAt: now.Add(-3 * time.Minute)},
		{TenantID: "tenant-a", ActorID: "alice", Action: "delete", ResourceType: "document", ResourceID: "doc-2", Allowed: false, CreatedAt: now.Add(-2 * time.Minute)},
		{TenantID: "tenant-a", ActorID: "bob", Action: "read", ResourceType: "knowledge_base", ResourceID: "kb-1", Allowed: true, CreatedAt: now.Add(-1 * time.Minute)},
	} {
		_ = db.Create(&row).Error
	}
	for _, exp := range []models.EDiscoveryExport{
		{ID: "ed-1", TenantID: "tenant-a", Status: legalhold.ExportStatusQueued, RequestedBy: "owner-a", ScopeDeclaration: "{}", CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now},
		{ID: "ed-2", TenantID: "tenant-a", Status: legalhold.ExportStatusCompleted, RequestedBy: "owner-a", ScopeDeclaration: "{}", CreatedAt: now.Add(-1 * time.Minute), UpdatedAt: now},
	} {
		_ = db.Create(&exp).Error
	}

	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	identSvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:0123456789abcdef0123456789abcdef"}, ActiveKeyID: "test",
		SessionTTLSeconds: 3600, APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	lhSvc := legalhold.NewService(db, authzSvc, nil, nil, legalhold.Options{DownloadSigningKey: "secret-key-for-test-only-0123456789"})

	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"}}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identSvc,
		Authorization: authzSvc,
		LegalHold:     lhSvc,
		Limiter:       ratelimit.New(0),
	}, slog.Default())

	// 1. GET /api/v1/audit/authorization honors all 7 query parameters.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/audit/authorization?actorId=alice&action=delete&resourceType=document&allowed=false&limit=1&offset=1", nil)
	req.Header.Set("X-Dev-User-ID", "owner-a")
	req.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit/authorization status = %d: %s", rec.Code, rec.Body.String())
	}
	var auditResp contract.AuditEventList
	if err := json.Unmarshal(rec.Body.Bytes(), &auditResp); err != nil {
		t.Fatalf("decode audit response: %v", err)
	}
	if auditResp.Total != 2 || auditResp.Limit != 1 || auditResp.Offset != 1 || len(auditResp.Items) != 1 || auditResp.Items[0].ActorID != "alice" || auditResp.Items[0].Allowed {
		t.Fatalf("unexpected filtered audit/authorization page: %+v", auditResp)
	}

	reqByID := httptest.NewRequest(http.MethodGet, "/api/v1/audit/authorization?resourceId=doc-1", nil)
	reqByID.Header.Set("X-Dev-User-ID", "owner-a")
	reqByID.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	recByID := httptest.NewRecorder()
	router.ServeHTTP(recByID, reqByID)
	var byIDResp contract.AuditEventList
	_ = json.Unmarshal(recByID.Body.Bytes(), &byIDResp)
	if byIDResp.Total != 1 || len(byIDResp.Items) != 1 || byIDResp.Items[0].ResourceID != "doc-1" {
		t.Fatalf("resourceId filter failed: %+v", byIDResp)
	}

	// 2. GET /api/v1/ediscovery/exports?status=COMPLETED filters exports cleanly.
	expReq := httptest.NewRequest(http.MethodGet, "/api/v1/ediscovery/exports?status=completed", nil)
	expReq.Header.Set("X-Dev-User-ID", "owner-a")
	expReq.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	expRec := httptest.NewRecorder()
	router.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("ediscovery exports status = %d: %s", expRec.Code, expRec.Body.String())
	}
	var expResp contract.EDiscoveryExportList
	if err := json.Unmarshal(expRec.Body.Bytes(), &expResp); err != nil {
		t.Fatalf("decode exports: %v", err)
	}
	if len(expResp.Items) != 1 || expResp.Items[0].ID != "ed-2" {
		t.Fatalf("status=completed filter returned %+v, want only ed-2", expResp.Items)
	}
}

type countingScopeStore struct {
	authz.ScopeStore
	subjectCalls atomic.Int32
}

func (c *countingScopeStore) Subject(ctx context.Context, tenantID, subjectID string) (authz.ScopeSubject, bool, error) {
	c.subjectCalls.Add(1)
	return c.ScopeStore.Subject(ctx, tenantID, subjectID)
}

type traceHeaderRoundTripper struct {
	token   string
	reqID   string
	traceID string
	base    http.RoundTripper
}

func (rt traceHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	if rt.reqID != "" {
		clone.Header.Set("X-Request-ID", rt.reqID)
	}
	if rt.traceID != "" {
		clone.Header.Set("X-Trace-ID", rt.traceID)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestRemoteMCPStatelessSSE501SingleBuildScopeAndTraceID(t *testing.T) {
	// 1. Stateless mode returns 501 Not Implemented on /api/v1/mcp/sse.
	hStateless := newRemoteMCPHarness(t, func(cfg *config.Config) {
		cfg.MCP.RemoteStateless = true
	})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequest(method, hStateless.server.URL+"/api/v1/mcp/sse", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+hStateless.keyReadToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("stateless %s /mcp/sse: %v", method, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented || !strings.Contains(string(body), "/api/v1/mcp") {
			t.Fatalf("stateless %s /mcp/sse = %d body=%s, want 501 directing to /api/v1/mcp", method, resp.StatusCode, string(body))
		}
	}

	// 2. Single BuildScope per tools/call + SSE async metadata preservation + TraceID propagation on upload.
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{}, &models.AuthorizationRevision{}, &models.AuditLog{},
		&models.AuthSession{}, &models.APIKey{}, &models.MCPToolInvocation{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{}, &models.Tag{}, &models.DocumentTag{},
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{}, &models.StageRun{},
		&models.Chunk{}, &models.OutboxEvent{}, &models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now().UTC()
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "A", Quota: "{}", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "o@a.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error

	pgStores := authz.NewPostgresStores(db)
	countedScope := &countingScopeStore{ScopeStore: pgStores.Scope}
	pgStores.Scope = countedScope
	authzSvc, err := authz.NewService(pgStores)
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	identSvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:0123456789abcdef0123456789abcdef"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	kbSvc := knowledgebase.NewService(db, authzSvc, knowledgebase.EmbeddingBinding{Model: "m", Dimension: 4})
	ingSvc := ingestion.NewService(db, authzSvc, remoteTestObjectStore{}, remoteTestPublisher{}, 10*1024*1024, 30, ingestion.Quota{})
	retSvc := retrieval.NewService(retrieval.Options{
		DB: db,
		Keyword: &remoteTestKeywordSearcher{hits: []retrieval.Hit{
			{ChunkID: "chk-1", DocumentID: "doc-1", KnowledgeBaseID: "kb-a1", Content: "Single scope check", Score: 9.0, Rank: 1, Channel: retrieval.ChannelKeyword},
		}},
		Defaults: retrieval.Params{TopK: 8, KeywordTopK: 10, ContextTokenLimit: 4000, MaxPerDocument: 3, RRFK: 60},
	})
	opsSvc := ops.NewService(ops.NewPostgresStore(db))
	cfg := config.LoadFrom(func(string) (string, bool) { return "", false })
	cfg.AppEnv = "test"
	cfg.MCP.RemoteEnabled = true
	cfg.MCP.WriteToolsEnabled = true

	router := NewRouterWithMetrics(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), observability.New())
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identSvc, Authorization: authzSvc, KnowledgeBase: kbSvc,
		Ingestion: ingSvc, Retrieval: retSvc, Ops: opsSvc, Limiter: ratelimit.New(0),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(router)
	defer srv.Close()

	_, writeTok, err := identSvc.CreateAPIKey(context.Background(), authz.Principal{
		SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session",
	}, identity.CreateAPIKeyInput{
		Name:             "sse-write",
		Capabilities:     []string{"knowledge_base:read", "knowledge_base:write", "chat", mcptools.CapabilityWrite},
		KnowledgeBaseIDs: []string{"kb-a1"},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	sseClient := mcp.NewClient(&mcp.Implementation{Name: "sse-trace-client", Version: "1.0"}, nil)
	sseSess, err := sseClient.Connect(context.Background(), &mcp.SSEClientTransport{
		Endpoint: srv.URL + "/api/v1/mcp/sse",
		HTTPClient: &http.Client{Transport: traceHeaderRoundTripper{
			token:   writeTok,
			reqID:   "req-sse-meta-1",
			traceID: "trace-sse-upload-9",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer sseSess.Close()

	// Search with omitted knowledgeBaseId exercises middleware LoadIdentity + resolveKnowledgeBaseID + Search scope lookup.
	// API keys bypass authz's L1 cache, so counting ScopeStore.Subject directly verifies BuildScope ran ONCE!
	countedScope.subjectCalls.Store(0)
	searchRes, err := sseSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.Search,
		Arguments: map[string]any{"query": "single scope"},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("SSE search: err=%v res=%+v", err, searchRes)
	}
	if calls := countedScope.subjectCalls.Load(); calls != 1 {
		t.Fatalf("expected BuildScope (ScopeStore.Subject) to run ONCE per tools/call, got %d", calls)
	}

	// Upload over legacy SSE must propagate RequestID AND TraceID onto pipeline_runs even after POST returned 202.
	upRes, err := sseSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name: mcptools.UploadDocument,
		Arguments: map[string]any{
			"knowledgeBaseId": "kb-a1",
			"filename":        "sse-note.md",
			"content":         "# SSE Upload",
			"confirm":         true,
		},
	})
	if err != nil || upRes.IsError {
		t.Fatalf("SSE upload_document: err=%v res=%+v", err, upRes)
	}
	var run models.PipelineRun
	if err := db.Where("tenant_id = ? AND knowledge_base_id = ?", "tenant-a", "kb-a1").Order("created_at DESC").First(&run).Error; err != nil {
		t.Fatalf("load pipeline_run: %v", err)
	}
	if run.TraceID != "trace-sse-upload-9" {
		t.Fatalf("pipeline_run.TraceID = %q, want trace-sse-upload-9", run.TraceID)
	}
	if run.RequestID != "req-sse-meta-1" {
		t.Fatalf("pipeline_run.RequestID = %q, want req-sse-meta-1", run.RequestID)
	}
}

type capturingChatter struct {
	reqs  []model.ChatRequest
	ctxs  []context.Context
	text  string
	delay time.Duration
}

func (c *capturingChatter) answerReq() model.ChatRequest {
	for _, r := range c.reqs {
		if len(r.Evidence) > 0 {
			return r
		}
	}
	if len(c.reqs) > 0 {
		return c.reqs[0]
	}
	return model.ChatRequest{}
}

func (c *capturingChatter) Complete(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	c.reqs = append(c.reqs, req)
	c.ctxs = append(c.ctxs, ctx)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	return model.ChatResponse{Text: c.text, Model: "cap-llm", PromptTokens: 10, CompletionTokens: 5}, nil
}

func (c *capturingChatter) StreamComplete(ctx context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	c.reqs = append(c.reqs, req)
	c.ctxs = append(c.ctxs, ctx)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	if onDelta != nil && c.text != "" {
		if err := onDelta(c.text); err != nil {
			return model.ChatResponse{}, err
		}
	}
	return model.ChatResponse{Text: c.text, Model: "cap-llm", PromptTokens: 10, CompletionTokens: 5}, nil
}

func (c *capturingChatter) Name() string { return "cap-llm" }

func TestOpenAIFidelityHistoryTemperatureMaxTokensEphemeralContentFilterAndHeartbeat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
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
	_ = db.Create(&models.Tenant{ID: "tenant-a", Name: "A", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.User{ID: "owner-a", Email: "o@a.test", DisplayName: "Owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.KnowledgeBase{ID: "kb-empty", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Empty", ACLVersion: 1, IndexingStrategy: `{"vector_enabled":false,"keyword_enabled":true}`, RetrievalConfig: "{}", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Document{ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "owner-a", Filename: "f.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "ver-a1", CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.DocumentVersion{ID: "ver-a1", DocumentID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Version: 1, ContentHash: "h1", SizeBytes: 10, Status: "EVIDENCE_READY", ACLVersion: 1, CreatedAt: now, UpdatedAt: now}).Error
	_ = db.Create(&models.Chunk{ID: "chunk-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-a1", Ordinal: 0, Content: "Policy is 15 days.", ContentHash: "c1", SourcePath: "f.md", Status: "EVIDENCE_READY", CreatedAt: now, UpdatedAt: now}).Error

	authzSvc, _ := authz.NewService(authz.NewPostgresStores(db))
	identSvc, _ := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:0123456789abcdef0123456789abcdef"}, ActiveKeyID: "test",
		SessionTTLSeconds: 3600, APIKeyPepper: "pepper", DevAuthEnabled: true,
	})
	kbSvc := knowledgebase.NewService(db, authzSvc, knowledgebase.EmbeddingBinding{Model: "local", Dimension: 4})
	searcher := &openAITestKeywordSearcher{
		hitsByKB: map[string][]retrieval.Hit{
			"kb-a": {{ChunkID: "chunk-a1", DocumentID: "doc-a1", DocumentVersionID: "ver-a1", KnowledgeBaseID: "kb-a", Content: "Policy is 15 days.", SourcePath: "f.md", Score: 0.9}},
		},
	}
	capChatter := &capturingChatter{text: "Policy is 15 days [1]."}
	retSvc := retrieval.NewService(retrieval.Options{DB: db, Authz: authzSvc, Keyword: searcher, Defaults: retrieval.DefaultParams()})
	promptReg, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	convSvc := conversation.NewService(conversation.Options{
		Stores: conversation.NewPostgresStores(db), Authz: authzSvc, Retrieval: retSvc,
		Chat: capChatter, Prompts: promptReg, Timeout: 5 * time.Second,
	})
	metricsReg := observability.New()
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"}}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identSvc, Authorization: authzSvc, Limiter: ratelimit.New(0),
		KnowledgeBase: kbSvc, Conversation: convSvc, Retrieval: retSvc, Metrics: metricsReg,
	}, slog.Default())
	headers := map[string]string{"X-Dev-Tenant-ID": "tenant-a", "X-Dev-User-ID": "owner-a"}

	// 1. Multi-turn messages (system + prior user/assistant), temperature, max_tokens, and ephemeral persist_session=false.
	rec := doOpenAIRequest(router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-a",
		"temperature": 0.42,
		"max_tokens": 256,
		"messages": [
			{"role": "system", "content": "Answer in bullet points."},
			{"role": "user", "content": "What is our company name?"},
			{"role": "assistant", "content": "Acme Corp."},
			{"role": "user", "content": "What is the leave policy?"}
		],
		"rag_options": {"persist_session": false}
	}`, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("completion status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp contract.OpenAIChatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.RAGSessionID != "" {
		t.Fatalf("ephemeral call must omit rag_session_id, got %q", resp.RAGSessionID)
	}
	var convCount int64
	db.Model(&models.Conversation{}).Count(&convCount)
	if convCount != 0 {
		t.Fatalf("ephemeral call left %d orphan conversation(s)", convCount)
	}
	gotReq := capChatter.answerReq()
	if gotReq.Temperature == nil || *gotReq.Temperature != 0.42 {
		t.Fatalf("expected Temperature=0.42 forwarded, got %v", gotReq.Temperature)
	}
	// Verify caller creative temperature was NOT injected into askCtx via
	// llm.WithTemperature, so internal deterministic JSON planners stay at 0.
	if len(capChatter.ctxs) == 0 {
		t.Fatal("expected captured context from Complete")
	}
	var plannerTemp float64 = -1
	plannerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Temperature float64 `json:"temperature"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		plannerTemp = body.Temperature
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"model":"planner"}`))
	}))
	defer plannerSrv.Close()
	plannerChatter, err := llm.NewRemoteChatter(llm.RemoteChatterOptions{BaseURL: plannerSrv.URL, Model: "planner", Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewRemoteChatter: %v", err)
	}
	if _, err := plannerChatter.Complete(context.WithoutCancel(capChatter.ctxs[0]), model.ChatRequest{Query: "plan sql"}); err != nil {
		t.Fatalf("planner Complete with askCtx: %v", err)
	}
	if plannerTemp != 0 {
		t.Fatalf("askCtx leaked caller temperature %v into downstream deterministic planner (want 0)", plannerTemp)
	}
	if gotReq.MaxTokens != 256 {
		t.Fatalf("expected MaxTokens=256 forwarded, got %d", gotReq.MaxTokens)
	}
	if !strings.Contains(gotReq.SystemInstruction, "Answer in bullet points.") {
		t.Fatalf("expected system message forwarded, got %q", gotReq.SystemInstruction)
	}
	if len(gotReq.History) != 2 || gotReq.History[0].Role != "user" || gotReq.History[1].Role != "assistant" {
		t.Fatalf("expected 2 prior turns forwarded, got %+v", gotReq.History)
	}

	// 2. REFUSED returns finish_reason="content_filter" in both sync and streaming modes.
	refSync := doOpenAIRequest(router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-empty",
		"messages": [{"role": "user", "content": "anything"}],
		"rag_options": {"persist_session": false}
	}`, headers)
	var refResp contract.OpenAIChatCompletionResponse
	_ = json.Unmarshal(refSync.Body.Bytes(), &refResp)
	if len(refResp.Choices) != 1 || refResp.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("sync REFUSED finish_reason = %+v, want content_filter", refResp.Choices)
	}

	refStream := doOpenAIRequest(router, http.MethodPost, "/v1/chat/completions", `{
		"model": "kb:kb-empty",
		"messages": [{"role": "user", "content": "anything"}],
		"stream": true,
		"rag_options": {"persist_session": false}
	}`, headers)
	chunks, done := parseOpenAISSE(t, refStream.Body.String())
	if !done || len(chunks) == 0 {
		t.Fatalf("streaming REFUSED missing chunks/DONE")
	}
	last := chunks[len(chunks)-1]
	if last.Choices[0].FinishReason == nil || *last.Choices[0].FinishReason != "content_filter" {
		t.Fatalf("streaming REFUSED finish_reason = %v, want content_filter", last.Choices[0].FinishReason)
	}

	// 3. openAISSEStream emits `: ping\n\n` keepalive heartbeat and cleans up goroutine cleanly.
	recPing := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recPing)
	stream := newOpenAISSEStream(c, time.Now().Unix(), "kb:kb-a")
	stream.pingInterval = 10 * time.Millisecond
	if err := stream.ensureStarted(); err != nil {
		t.Fatalf("ensureStarted: %v", err)
	}
	time.Sleep(35 * time.Millisecond)
	_ = stream.finish(conversation.AnswerResult{Status: conversation.AnswerCompleted}, "", false)
	stream.close()
	if !strings.Contains(recPing.Body.String(), ": ping\n\n") {
		t.Fatalf("expected : ping keepalive in OpenAI SSE stream, got:\n%s", recPing.Body.String())
	}
}

func TestHTTPHardeningRequireOperatorRFC5987DeadlinesAndSCIMPublicBaseURL(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. requireOperator nil-check on deps.Authorization fails closed with 403 (never panics).
	r := gin.New()
	r.GET("/op", requireOperator(MiddlewareDeps{Authorization: nil}), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/op", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("requireOperator(nil authz) = %d, want 403", rec.Code)
	}

	// 2. RFC 5987 Content-Disposition preserves CJK filename* alongside ASCII fallback.
	cd := contentDisposition("attachment", "2026年财务报告.pdf")
	if !strings.Contains(cd, `filename="2026_____.pdf"`) || !strings.Contains(cd, "filename*=UTF-8''2026%E5%B9%B4%E8%B4%A2%E5%8A%A1%E6%8A%A5%E5%91%8A.pdf") {
		t.Fatalf("unexpected RFC 5987 Content-Disposition: %q", cd)
	}

	// 3. routeDeadlines includes ocr-retry and provenance/snapshots.
	if budget, ok := routeDeadline(http.MethodPost, "/api/v1/documents/:id/pages/:page/ocr-retry"); !ok || budget != transferDeadline {
		t.Fatalf("ocr-retry deadline = (%v, %v), want (%v, true)", budget, ok, transferDeadline)
	}
	if budget, ok := routeDeadline(http.MethodGet, "/api/v1/provenance/snapshots"); !ok || budget != transferDeadline {
		t.Fatalf("provenance/snapshots deadline = (%v, %v), want (%v, true)", budget, ok, transferDeadline)
	}

	// 4. scimBaseURL prefers configured PublicBaseURL over raw untrusted Host header.
	recSCIM := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recSCIM)
	c.Request = httptest.NewRequest(http.MethodGet, "http://evil.attacker.invalid/api/v1/scim/v2/Users", nil)
	c.Request.Host = "evil.attacker.invalid"
	got := scimBaseURL(c, config.Config{PublicBaseURL: "https://api.corp.example/"})
	if got != "https://api.corp.example/api/v1/scim/v2" {
		t.Fatalf("scimBaseURL with PublicBaseURL = %q, want https://api.corp.example/api/v1/scim/v2", got)
	}
}
