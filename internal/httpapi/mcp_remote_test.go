package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

type remoteTestKeywordSearcher struct {
	hits []retrieval.Hit
}

func (s *remoteTestKeywordSearcher) SearchKeyword(_ context.Context, req retrieval.RecallRequest) ([]retrieval.Hit, error) {
	allowed := make(map[string]bool, len(req.KnowledgeBaseIDs))
	for _, id := range req.KnowledgeBaseIDs {
		allowed[id] = true
	}
	var out []retrieval.Hit
	for _, h := range s.hits {
		if allowed[h.KnowledgeBaseID] {
			out = append(out, h)
		}
	}
	return out, nil
}

type remoteTestObjectStore struct{}

func (remoteTestObjectStore) Put(context.Context, string, []byte, string) error { return nil }
func (remoteTestObjectStore) Get(context.Context, string) ([]byte, error)       { return nil, nil }
func (remoteTestObjectStore) Stat(context.Context, string) (int64, error)       { return 0, nil }
func (remoteTestObjectStore) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (remoteTestObjectStore) Delete(context.Context, string) error       { return nil }
func (remoteTestObjectStore) DeletePrefix(context.Context, string) error { return nil }

type remoteTestPublisher struct{}

func (remoteTestPublisher) Publish(context.Context, ingestion.Task) error        { return nil }
func (remoteTestPublisher) RemoveArchived(context.Context, ingestion.Task) error { return nil }

type remoteTestHarness struct {
	server        *httptest.Server
	db            *gorm.DB
	identitySvc   *identity.Service
	opsSvc        *ops.Service
	keyReadToken  string
	keyReadID     string
	keyWriteToken string
	keyAdminToken string
	keyTenantB    string
}

func newRemoteMCPHarness(t *testing.T, mutateCfg func(*config.Config)) *remoteTestHarness {
	t.Helper()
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
		&models.Tenant{}, &models.User{}, &models.Membership{}, &models.AuthorizationRevision{}, &models.AuditLog{},
		&models.AuthSession{}, &models.APIKey{}, &models.MCPToolInvocation{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{}, &models.Tag{}, &models.DocumentTag{},
		&models.Document{}, &models.DocumentVersion{}, &models.PipelineRun{}, &models.StageRun{},
		&models.Chunk{}, &models.ChunkRevision{}, &models.TableAsset{}, &models.OutboxEvent{},
		&models.KnowledgeProjectionState{}, &models.ProjectionChange{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	now := time.Now()
	seed := []any{
		&models.Tenant{ID: "tenant-a", Name: "Tenant A", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.Tenant{ID: "tenant-b", Name: "Tenant B", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "owner-a", Email: "owner-a@test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "member-a", Email: "member-a@test", DisplayName: "Member A", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "owner-b", Email: "owner-b@test", DisplayName: "Owner B", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Policy KB", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a2", TenantID: "tenant-a", OwnerID: "owner-a", Name: "Finance KB", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-b1", TenantID: "tenant-b", OwnerID: "owner-b", Name: "Tenant B KB", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.Document{ID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", OwnerID: "owner-a", Filename: "guide.md", MimeType: "text/markdown", Status: "EVIDENCE_READY", LatestVersionID: "ver-a1", CreatedAt: now, UpdatedAt: now},
		&models.DocumentVersion{ID: "ver-a1", DocumentID: "doc-a1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", Version: 1, ContentHash: "hash-a1", SizeBytes: 24, SourceObjectKey: "tenants/tenant-a/doc-a1/v1", Status: "EVIDENCE_READY", ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.PipelineRun{ID: "run-a1", PipelineType: "ingest", TenantID: "tenant-a", KnowledgeBaseID: "kb-a1", DocumentID: "doc-a1", DocumentVersionID: "ver-a1", RequestID: "req-a1", TraceID: "trace-a1", IdempotencyKey: "idem-a1", Status: "COMPLETED", CreatedAt: now, UpdatedAt: now},
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	identitySvc, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-for-tests"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz: %v", err)
	}
	kbSvc := knowledgebase.NewService(db, authzSvc, knowledgebase.EmbeddingBinding{Model: "m", Dimension: 4})
	ingSvc := ingestion.NewService(db, authzSvc, remoteTestObjectStore{}, remoteTestPublisher{}, 10*1024*1024, 30, ingestion.Quota{})
	retSvc := retrieval.NewService(retrieval.Options{
		DB: db,
		Keyword: &remoteTestKeywordSearcher{hits: []retrieval.Hit{
			{ChunkID: "chk-1", DocumentID: "doc-a1", KnowledgeBaseID: "kb-a1", Content: "Remote MCP policy clause", ContentHash: "h1", Score: 9.0, Rank: 1, Channel: retrieval.ChannelKeyword},
			{ChunkID: "chk-2", DocumentID: "doc-a2", KnowledgeBaseID: "kb-a2", Content: "Remote MCP finance note", ContentHash: "h2", Score: 8.5, Rank: 2, Channel: retrieval.ChannelKeyword},
		}},
		Defaults: retrieval.Params{TopK: 8, KeywordTopK: 10, ContextTokenLimit: 4000, MaxPerDocument: 3, RRFK: 60},
	})
	opsSvc := ops.NewService(ops.NewPostgresStore(db))
	metricsReg := observability.New()
	limiter := ratelimit.New(600)

	cfg := config.LoadFrom(func(string) (string, bool) { return "", false })
	cfg.AppEnv = "test"
	cfg.MCP.RemoteEnabled = true
	cfg.MCP.WriteToolsEnabled = true
	cfg.MCP.RemoteMaxSessions = 16
	cfg.MCP.RemoteMaxSessionsPerTenant = 8
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}

	router := NewRouterWithMetrics(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), metricsReg)
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identitySvc,
		Authorization: authzSvc,
		KnowledgeBase: kbSvc,
		Ingestion:     ingSvc,
		Retrieval:     retSvc,
		Ops:           opsSvc,
		Metrics:       metricsReg,
		Limiter:       limiter,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	ownerA := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	ownerB := authz.Principal{SubjectID: "owner-b", TenantID: "tenant-b", CredentialType: "session"}

	readKey, readTok, err := identitySvc.CreateAPIKey(context.Background(), ownerA, identity.CreateAPIKeyInput{
		Name:             "remote-read",
		Capabilities:     []string{"knowledge_base:read", "knowledge_base:write", "chat"},
		KnowledgeBaseIDs: []string{"kb-a1", "kb-a2"},
	})
	if err != nil {
		t.Fatalf("create read key: %v", err)
	}
	_, writeTok, err := identitySvc.CreateAPIKey(context.Background(), ownerA, identity.CreateAPIKeyInput{
		Name:             "remote-write",
		Capabilities:     []string{"knowledge_base:read", "knowledge_base:write", "chat", mcptools.CapabilityWrite},
		KnowledgeBaseIDs: []string{"kb-a1", "kb-a2"},
	})
	if err != nil {
		t.Fatalf("create write key: %v", err)
	}
	_, adminTok, err := identitySvc.CreateAPIKey(context.Background(), ownerA, identity.CreateAPIKeyInput{
		Name:             "remote-acl",
		Capabilities:     []string{"knowledge_base:read", "knowledge_base:write", "knowledge_base:manage_members", "chat", mcptools.CapabilityWrite},
		KnowledgeBaseIDs: []string{"kb-a1"},
	})
	if err != nil {
		t.Fatalf("create admin key: %v", err)
	}
	_, tokB, err := identitySvc.CreateAPIKey(context.Background(), ownerB, identity.CreateAPIKeyInput{
		Name:             "tenant-b-key",
		Capabilities:     []string{"knowledge_base:read", "chat"},
		KnowledgeBaseIDs: []string{"kb-b1"},
	})
	if err != nil {
		t.Fatalf("create tenant B key: %v", err)
	}

	return &remoteTestHarness{
		server:        srv,
		db:            db,
		identitySvc:   identitySvc,
		opsSvc:        opsSvc,
		keyReadToken:  readTok,
		keyReadID:     readKey.ID,
		keyWriteToken: writeTok,
		keyAdminToken: adminTok,
		keyTenantB:    tokB,
	}
}

func TestRemoteMCPStreamableHTTPFederatedWriteAndTelemetry(t *testing.T) {
	h := newRemoteMCPHarness(t, nil)

	// Connect with write-capable key via real MCP StreamableClientTransport.
	client := mcp.NewClient(&mcp.Implementation{Name: "remote-test-client", Version: "2.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: h.keyWriteToken}},
	}
	sess, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("streamable connect: %v", err)
	}
	defer sess.Close()

	listed, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	hasUpload, hasACL := false, false
	for _, tool := range listed.Tools {
		if tool.Name == mcptools.UploadDocument {
			hasUpload = true
		}
		if tool.Name == mcptools.SetFolderACL {
			hasACL = true
		}
	}
	if !hasUpload || hasACL {
		t.Fatalf("expected upload_document=true set_folder_acl=false (no manage_members), got upload=%v acl=%v", hasUpload, hasACL)
	}

	// Federated search across kb-a1 + kb-a2 in one MCP call.
	searchRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.SearchFederated,
		Arguments: map[string]any{"query": "remote mcp", "knowledgeBaseIds": []string{"kb-a1", "kb-a2"}},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("search_federated: err=%v res=%+v", err, searchRes)
	}
	var searchBody map[string]any
	_ = json.Unmarshal([]byte(searchRes.Content[0].(*mcp.TextContent).Text), &searchBody)
	ev, _ := searchBody["evidence"].(map[string]any)
	items, _ := ev["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("federated search items = %d, want 2 (%+v)", len(items), ev)
	}

	// Create folder dry-run preview vs confirmed write.
	preview, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.CreateFolder,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "name": "AgentNotes"},
	})
	if err != nil || preview.IsError {
		t.Fatalf("create_folder preview: %v %+v", err, preview)
	}
	var previewCount int64
	h.db.Model(&models.Folder{}).Where("knowledge_base_id = ?", "kb-a1").Count(&previewCount)
	if previewCount != 0 {
		t.Fatalf("dry-run preview must not persist folder, count=%d", previewCount)
	}

	created, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.CreateFolder,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "name": "AgentNotes", "confirm": true},
	})
	if err != nil || created.IsError {
		t.Fatalf("create_folder confirm: %v %+v", err, created)
	}
	var folderPayload struct {
		Folder struct {
			ID string `json:"id"`
		} `json:"folder"`
	}
	_ = json.Unmarshal([]byte(created.Content[0].(*mcp.TextContent).Text), &folderPayload)
	if folderPayload.Folder.ID == "" {
		t.Fatalf("missing folder id: %s", created.Content[0].(*mcp.TextContent).Text)
	}

	// Move existing doc-a1 into the created folder, create tag, tag & untag doc-a1.
	moved, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.MoveDocuments,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "documentIds": []string{"doc-a1"}, "folderId": folderPayload.Folder.ID, "confirm": true},
	})
	if err != nil || moved.IsError {
		t.Fatalf("move_documents: %v %+v", err, moved)
	}
	tagCreated, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.CreateTag,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "name": "agent-curated", "confirm": true},
	})
	if err != nil || tagCreated.IsError {
		t.Fatalf("create_tag: %v %+v", err, tagCreated)
	}
	var tagPayload struct {
		Tag struct {
			ID string `json:"id"`
		} `json:"tag"`
	}
	_ = json.Unmarshal([]byte(tagCreated.Content[0].(*mcp.TextContent).Text), &tagPayload)
	if tagged, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.TagDocuments,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "documentIds": []string{"doc-a1"}, "tagIds": []string{tagPayload.Tag.ID}, "confirm": true},
	}); err != nil || tagged.IsError {
		t.Fatalf("tag_documents: %v %+v", err, tagged)
	}
	if untagged, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.UntagDocuments,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "documentIds": []string{"doc-a1"}, "tagIds": []string{tagPayload.Tag.ID}, "confirm": true},
	}); err != nil || untagged.IsError {
		t.Fatalf("untag_documents: %v %+v", err, untagged)
	}

	// Upload inline markdown note via MCP.
	if uploaded, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.UploadDocument,
		Arguments: map[string]any{"knowledgeBaseId": "kb-a1", "filename": "mcp-note.md", "content": "# MCP Note\nCreated remotely.", "folderId": folderPayload.Folder.ID, "confirm": true},
	}); err != nil || uploaded.IsError {
		msg := ""
		if uploaded != nil && len(uploaded.Content) > 0 {
			if tc, ok := uploaded.Content[0].(*mcp.TextContent); ok {
				msg = tc.Text
			}
		}
		t.Fatalf("upload_document: err=%v msg=%s", err, msg)
	}

	// SetFolderACL via admin key with manage_members + mcp:write.
	adminClient := mcp.NewClient(&mcp.Implementation{Name: "acl-client", Version: "1.0"}, nil)
	adminSess, err := adminClient.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: h.keyAdminToken}},
	}, nil)
	if err != nil {
		t.Fatalf("admin streamable connect: %v", err)
	}
	defer adminSess.Close()
	if aclRes, err := adminSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      mcptools.SetFolderACL,
		Arguments: map[string]any{"folderId": folderPayload.Folder.ID, "userId": "member-a", "role": "viewer", "confirm": true},
	}); err != nil || aclRes.IsError {
		t.Fatalf("set_folder_acl: %v %+v", err, aclRes)
	}

	// Telemetry persisted in mcp_tool_invocations under tenant-a.
	var invCount int64
	h.db.Model(&models.MCPToolInvocation{}).Where("tenant_id = ? AND path = ?", "tenant-a", "/api/v1/mcp").Count(&invCount)
	if invCount < 5 {
		t.Fatalf("remote mcp_tool_invocations count = %d, want >= 5", invCount)
	}

	// Read tools, resources, prompts, and DELETE session cleanup over Streamable HTTP.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{mcptools.ListKnowledgeBases, nil},
		{mcptools.ListDocuments, map[string]any{"knowledgeBaseId": "kb-a1"}},
		{mcptools.ListFolders, map[string]any{"knowledgeBaseId": "kb-a1"}},
		{mcptools.ListTags, map[string]any{"knowledgeBaseId": "kb-a1"}},
		{mcptools.GetDocument, map[string]any{"documentId": "doc-a1"}},
		{mcptools.GetDocumentStatus, map[string]any{"documentId": "doc-a1"}},
		{mcptools.Search, map[string]any{"knowledgeBaseId": "kb-a1", "query": "remote"}},
		{mcptools.ListTables, map[string]any{"knowledgeBaseId": "kb-a1"}},
	} {
		out, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || out.IsError {
			msg := ""
			if out != nil && len(out.Content) > 0 {
				if content, ok := out.Content[0].(*mcp.TextContent); ok {
					msg = content.Text
				}
			}
			t.Fatalf("remote read tool %s failed: err=%v msg=%s", tc.name, err, msg)
		}
	}
	resList, err := sess.ListResources(context.Background(), nil)
	if err != nil || len(resList.Resources) != 2 {
		t.Fatalf("remote ListResources = (%+v, %v)", resList, err)
	}
	if _, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://knowledge-bases/kb-a1"}); err != nil {
		t.Fatalf("remote ReadResource kb: %v", err)
	}
	if _, err := sess.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rag://knowledge-bases/kb-a1/documents/doc-a1"}); err != nil {
		t.Fatalf("remote ReadResource doc: %v", err)
	}
	if _, err := sess.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "grounded_answer",
		Arguments: map[string]string{"knowledgeBaseId": "kb-a1", "question": "policy?"},
	}); err != nil {
		t.Fatalf("remote GetPrompt: %v", err)
	}
}

func TestRemoteMCPStatelessAndDomainErrorMapping(t *testing.T) {
	h := newRemoteMCPHarness(t, func(cfg *config.Config) {
		cfg.MCP.RemoteStateless = true
	})
	client := mcp.NewClient(&mcp.Implementation{Name: "stateless-client", Version: "1.0"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: h.keyReadToken}},
	}, nil)
	if err != nil {
		t.Fatalf("stateless connect: %v", err)
	}
	defer sess.Close()
	out, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: mcptools.ListKnowledgeBases})
	if err != nil || out.IsError {
		t.Fatalf("stateless list_knowledge_bases failed: %v %+v", err, out)
	}

	// Verify session guard expiration sweep and error mapper branches.
	now := time.Now()
	guard := newRemoteSessionGuard(2, 1, time.Second)
	guard.now = func() time.Time { return now }
	if !guard.reserveSlot("t1") {
		t.Fatal("reserveSlot should succeed")
	}
	guard.bindStreamableSlot("s1", "t1", "owner1")
	if guard.reserveSlot("t1") {
		t.Fatal("per-tenant limit should block second slot")
	}
	now = now.Add(2 * time.Second)
	if !guard.reserveSlot("t1") {
		t.Fatal("expired streamable session should be swept")
	}
	guard.releaseSlot("t1", "")
	// Calling releaseSlot twice for a bound session must be idempotent and never
	// corrupt reserved/tenant counters for another active reservation.
	if !guard.reserveSlot("t1") {
		t.Fatal("reserveSlot for t1 should succeed")
	}
	guard.bindReservedSlot("sse-1", "t1", "owner1")
	guard.releaseSlot("t1", "sse-1")
	guard.releaseSlot("t1", "sse-1")
	if !guard.reserveSlot("t1") {
		t.Fatal("second reserveSlot after idempotent release should succeed")
	}
	guard.releaseSlot("t1", "")
	// Unknown non-empty session IDs must fail closed.
	if !guard.checkOwner("unknown-session-id", "owner1") {
		t.Fatal("checkOwner must fail closed on unknown session ID")
	}

	for _, err := range []error{
		apperror.ErrUnauthenticated, apperror.ErrForbidden, apperror.ErrNotFound,
		apperror.ErrLegalHoldActive, apperror.ErrConflict, apperror.ErrNotReady,
		apperror.ErrRateLimited, apperror.ErrQuotaExceeded, apperror.ErrContentUnavailable,
		context.DeadlineExceeded, apperror.Invalidf("bad"),
	} {
		if mapped := mapDomainError(err); mapped == nil {
			t.Fatalf("mapDomainError(%v) returned nil", err)
		}
	}
	// Unknown internal errors must never leak raw SQL/driver strings to MCP clients.
	if mapped := mapDomainError(errors.New("SQL logic error: secret_table")); mapped == nil || strings.Contains(mapped.Error(), "secret_table") {
		t.Fatalf("mapDomainError leaked internal error details: %v", mapped)
	}
}

func TestRemoteMCPSecurityBoundariesSessionHijackRevocationAndSSE(t *testing.T) {
	h := newRemoteMCPHarness(t, func(cfg *config.Config) {
		cfg.MCP.WriteToolsEnabled = false
		cfg.MCP.RemoteMaxSessionsPerTenant = 2
	})

	// 1. Missing Bearer token or dev headers rejected with 401.
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-User-ID", "owner-a")
	req.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	// 2. Disallowed cross-origin rejected with 403.
	crossReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(`{}`))
	crossReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	crossReq.Header.Set("Origin", "https://evil.example")
	crossResp, err := http.DefaultClient.Do(crossReq)
	if err != nil {
		t.Fatalf("cross-origin request: %v", err)
	}
	crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", crossResp.StatusCode)
	}

	// 3. Open stateful Streamable HTTP session with Tenant A key, then attempt
	// session hijacking with Tenant B key -> 403 Forbidden.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"probe","version":"1.0"}}}`
	initReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", bytes.NewBufferString(initBody))
	initReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", initResp.StatusCode)
	}
	sessionID := initResp.Header.Get(mcpHeaderSessionID)
	if sessionID == "" {
		t.Fatal("expected Mcp-Session-Id header on stateful initialize")
	}

	hijackReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	hijackReq.Header.Set("Authorization", "Bearer "+h.keyTenantB)
	hijackReq.Header.Set("Content-Type", "application/json")
	hijackReq.Header.Set("Accept", "application/json, text/event-stream")
	hijackReq.Header.Set(mcpHeaderSessionID, sessionID)
	hijackResp, err := http.DefaultClient.Do(hijackReq)
	if err != nil {
		t.Fatalf("hijack request: %v", err)
	}
	hijackResp.Body.Close()
	if hijackResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant hijack status = %d, want 403", hijackResp.StatusCode)
	}

	// 4. Legacy SSE transport connects, lists tools (write tools hidden when disabled), and calls list_knowledge_bases.
	sseClient := mcp.NewClient(&mcp.Implementation{Name: "legacy-sse-client", Version: "1.0"}, nil)
	sseSess, err := sseClient.Connect(context.Background(), &mcp.SSEClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp/sse",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: h.keyReadToken}},
	}, nil)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	listed, err := sseSess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("SSE ListTools: %v", err)
	}
	for _, tool := range listed.Tools {
		if mcptools.IsWriteTool(tool.Name) {
			t.Fatalf("write tool %q must be hidden when MCP_WRITE_TOOLS_ENABLED=false", tool.Name)
		}
	}
	kbRes, err := sseSess.CallTool(context.Background(), &mcp.CallToolParams{Name: mcptools.ListKnowledgeBases})
	if err != nil || kbRes.IsError {
		t.Fatalf("SSE list_knowledge_bases: err=%v res=%+v", err, kbRes)
	}

	// 5. Session cap enforcement (already 2 sessions for tenant-a: 1 streamable + 1 SSE -> 3rd gets 429).
	thirdReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", bytes.NewBufferString(initBody))
	thirdReq.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	thirdReq.Header.Set("Content-Type", "application/json")
	thirdReq.Header.Set("Accept", "application/json, text/event-stream")
	thirdResp, err := http.DefaultClient.Do(thirdReq)
	if err != nil {
		t.Fatalf("3rd session request: %v", err)
	}
	thirdResp.Body.Close()
	if thirdResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd session status = %d, want 429", thirdResp.StatusCode)
	}
	_ = sseSess.Close()

	// 6. Revoking key mid-session immediately returns 401 on the existing session.
	ownerA := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	if err := h.identitySvc.RevokeAPIKey(context.Background(), ownerA, h.keyReadID); err != nil {
		t.Fatalf("revoke key: %v", err)
	}
	afterRevoke, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`))
	afterRevoke.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	afterRevoke.Header.Set("Content-Type", "application/json")
	afterRevoke.Header.Set("Accept", "application/json, text/event-stream")
	afterRevoke.Header.Set(mcpHeaderSessionID, sessionID)
	revResp, err := http.DefaultClient.Do(afterRevoke)
	if err != nil {
		t.Fatalf("post-revoke request: %v", err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-revoke status = %d, want 401", revResp.StatusCode)
	}
}

func TestRemoteMCPDisabledAndFederatedAllowlistEnforcement(t *testing.T) {
	h := newRemoteMCPHarness(t, func(cfg *config.Config) {
		cfg.MCP.RemoteEnabled = false
	})
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("disabled remote request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled remote MCP status = %d, want 404", resp.StatusCode)
	}

	// API key restricted to single-KB "search" must be denied on multi-KB federated POST /api/v1/search.
	ownerA := authz.Principal{SubjectID: "owner-a", TenantID: "tenant-a", CredentialType: "session"}
	_, singleOnlyTok, err := h.identitySvc.CreateAPIKey(context.Background(), ownerA, identity.CreateAPIKeyInput{
		Name:             "single-search-only",
		Capabilities:     []string{"knowledge_base:read"},
		KnowledgeBaseIDs: []string{"kb-a1", "kb-a2"},
		AllowedMCPTools:  []string{mcptools.Search},
	})
	if err != nil {
		t.Fatalf("create single-only key: %v", err)
	}
	singleReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/search", strings.NewReader(`{"query":"remote","knowledgeBaseId":"kb-a1"}`))
	singleReq.Header.Set("Authorization", "Bearer "+singleOnlyTok)
	singleReq.Header.Set("Content-Type", "application/json")
	singleResp, err := http.DefaultClient.Do(singleReq)
	if err != nil {
		t.Fatalf("single search: %v", err)
	}
	singleResp.Body.Close()
	if singleResp.StatusCode != http.StatusOK {
		t.Fatalf("single search status = %d, want 200", singleResp.StatusCode)
	}

	fedReq, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/search", strings.NewReader(`{"query":"remote","knowledgeBaseIds":["kb-a1","kb-a2"]}`))
	fedReq.Header.Set("Authorization", "Bearer "+singleOnlyTok)
	fedReq.Header.Set("Content-Type", "application/json")
	fedResp, err := http.DefaultClient.Do(fedReq)
	if err != nil {
		t.Fatalf("federated search: %v", err)
	}
	fedResp.Body.Close()
	if fedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("federated search with search-only allowlist status = %d, want 403", fedResp.StatusCode)
	}
}

func TestRemoteMCPUnknownSessionFailsClosedReusesAuthAndTracksAsyncTailGauge(t *testing.T) {
	h := newRemoteMCPHarness(t, nil)

	// 1. Unknown Mcp-Session-Id on Streamable HTTP and unknown ?sessionid= on SSE fail closed with 403.
	forgedStream, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	forgedStream.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	forgedStream.Header.Set("Content-Type", "application/json")
	forgedStream.Header.Set(mcpHeaderSessionID, "forged-unknown-session")
	forgedStreamResp, err := http.DefaultClient.Do(forgedStream)
	if err != nil {
		t.Fatalf("forged streamable request: %v", err)
	}
	forgedStreamResp.Body.Close()
	if forgedStreamResp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown Mcp-Session-Id status = %d, want 403", forgedStreamResp.StatusCode)
	}

	forgedSSE, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/mcp/sse?sessionid=forged-sse-session", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	forgedSSE.Header.Set("Authorization", "Bearer "+h.keyReadToken)
	forgedSSE.Header.Set("Content-Type", "application/json")
	forgedSSEResp, err := http.DefaultClient.Do(forgedSSE)
	if err != nil {
		t.Fatalf("forged sse request: %v", err)
	}
	forgedSSEResp.Body.Close()
	if forgedSSEResp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown SSE sessionid status = %d, want 403", forgedSSEResp.StatusCode)
	}

	// 2. End-to-end Streamable HTTP call reuses the principal verified by
	// mcpRemoteAuthMiddleware without querying api_keys a second time inside inProcessMCPBackend.
	client := mcp.NewClient(&mcp.Implementation{Name: "single-auth-probe", Version: "1.0"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.server.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: h.keyReadToken}},
	}, nil)
	if err != nil {
		t.Fatalf("connect single-auth probe: %v", err)
	}
	defer sess.Close()

	apiKeyQueries := 0
	if err := h.db.Callback().Query().Before("gorm:query").Register("test:count_api_keys", func(tx *gorm.DB) {
		if tx != nil && tx.Statement != nil && tx.Statement.Table == "api_keys" {
			apiKeyQueries++
		}
	}); err != nil {
		t.Fatalf("register query counter: %v", err)
	}
	defer func() { _ = h.db.Callback().Query().Remove("test:count_api_keys") }()

	callRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: mcptools.ListKnowledgeBases})
	if err != nil || callRes.IsError {
		t.Fatalf("CallTool list_knowledge_bases: err=%v res=%+v", err, callRes)
	}
	if apiKeyQueries != 1 {
		t.Fatalf("api_keys queries during one Streamable HTTP tool call = %d, want 1 (middleware only, no double DB auth)", apiKeyQueries)
	}

	// Unverified context with nil Identity must still fail closed.
	backendNoIdentity := &inProcessMCPBackend{
		rawToken: "rk_unused",
		deps:     MCPRemoteDeps{Identity: nil},
	}
	if _, livePrincipal, liveErr := backendNoIdentity.liveContext(context.Background()); liveErr == nil || livePrincipal.TenantID != "" {
		t.Fatalf("unverified context with nil Identity must fail, got (%+v, %v)", livePrincipal, liveErr)
	}

	// 3. waitAsyncAnswer tracks active async tails via enterAnswerTail(deps.Metrics).
	db, convSvc := tailFixture(t)
	seededEvents(t, db)
	metricsReg := observability.New()
	asyncBackend := &inProcessMCPBackend{
		cfg:  config.Config{Answer: config.AnswerConfig{PollIntervalMS: 5}, MCP: config.MCPConfig{RemoteToolTimeoutSeconds: 5}},
		deps: MCPRemoteDeps{Conversation: convSvc, Metrics: metricsReg},
	}
	baseline := activeAnswerTails.Load()
	res, err := asyncBackend.waitAsyncAnswer(context.Background(), authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}, "conv-tail", "req-tail")
	if err != nil || res.Content != "answer" || res.Status != "COMPLETED" {
		t.Fatalf("waitAsyncAnswer = (%+v, %v)", res, err)
	}
	gauges, _ := metricsReg.Snapshot()["gauges"].(map[string]float64)
	if _, recorded := gauges["sse_tails_active"]; !recorded {
		t.Fatalf("waitAsyncAnswer did not record sse_tails_active gauge: %v", gauges)
	}
	if got := activeAnswerTails.Load(); got != baseline {
		t.Fatalf("activeAnswerTails leaked after waitAsyncAnswer: got %d, want %d", got, baseline)
	}
}

func TestAttachMCPRequestMetaZeroTTLDeterministicAndLegacySSECap(t *testing.T) {
	prevCap := mcpRequestMetaMaxEntries
	mcpRequestMetaMaxEntries = 3
	mcpRequestMetaMu.Lock()
	clear(mcpRequestMetaStore)
	mcpRequestMetaLastSweep = time.Time{}
	mcpRequestMetaMu.Unlock()
	t.Cleanup(func() {
		mcpRequestMetaMaxEntries = prevCap
		mcpRequestMetaMu.Lock()
		clear(mcpRequestMetaStore)
		mcpRequestMetaLastSweep = time.Time{}
		mcpRequestMetaMu.Unlock()
	})

	baseReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
	makeAuth := func(reqID string) mcpRemoteAuth {
		return mcpRemoteAuth{
			Principal: authz.Principal{TenantID: "tenant-a", SubjectID: "owner-a", RequestID: reqID},
			RequestID: reqID,
			TraceID:   "trace-" + reqID,
		}
	}

	// 1. ttl == 0 (Streamable HTTP & SSE GET): no expiry set, deterministic cleanup via releaseMeta.
	reqZero, releaseZero := attachMCPRequestMeta(baseReq, makeAuth("req-stream"), 0)
	zeroNonce := reqZero.Header.Get(mcpInternalMetaHeader)
	metaZero, ok := loadMCPRequestMeta(zeroNonce)
	if !ok || !metaZero.ExpiresAt.IsZero() || metaZero.RequestID != "req-stream" {
		t.Fatalf("zero-TTL metadata = (%+v, %v), want active with zero ExpiresAt", metaZero, ok)
	}

	// 2. Positive TTL entries (legacy SSE POST) expire after TTL and stay strictly
	//    bounded by mcpRequestMetaMaxEntries, evicting expired/oldest TTL entries
	//    first while preserving the active zero-TTL request!
	reqExpired, _ := attachMCPRequestMeta(baseReq, makeAuth("req-expired"), 5*time.Millisecond)
	expiredNonce := reqExpired.Header.Get(mcpInternalMetaHeader)
	time.Sleep(15 * time.Millisecond)
	if _, ok := loadMCPRequestMeta(expiredNonce); ok {
		t.Fatal("expired SSE POST metadata must not be returned after TTL")
	}

	reqTTL1, _ := attachMCPRequestMeta(baseReq, makeAuth("req-ttl-1"), 20*time.Second)
	ttl1Nonce := reqTTL1.Header.Get(mcpInternalMetaHeader)
	reqTTL2, _ := attachMCPRequestMeta(baseReq, makeAuth("req-ttl-2"), 40*time.Second)
	ttl2Nonce := reqTTL2.Header.Get(mcpInternalMetaHeader)
	// Store is now at cap=3 (zeroNonce, ttl1Nonce, ttl2Nonce). Inserting a 4th
	// entry must evict oldest TTL entry (ttl1Nonce), NOT zeroNonce!
	reqTTL3, _ := attachMCPRequestMeta(baseReq, makeAuth("req-ttl-3"), 60*time.Second)
	ttl3Nonce := reqTTL3.Header.Get(mcpInternalMetaHeader)

	mcpRequestMetaMu.RLock()
	storeLen := len(mcpRequestMetaStore)
	mcpRequestMetaMu.RUnlock()
	if storeLen != 3 {
		t.Fatalf("store length = %d, want capped at 3", storeLen)
	}
	if _, ok := loadMCPRequestMeta(ttl1Nonce); ok {
		t.Fatal("expected oldest TTL entry (req-ttl-1) to be evicted when cap exceeded")
	}
	if _, ok := loadMCPRequestMeta(zeroNonce); !ok {
		t.Fatal("active zero-TTL entry must not be evicted by legacy SSE POST flood")
	}
	if _, ok := loadMCPRequestMeta(ttl2Nonce); !ok {
		t.Fatal("newer TTL entry req-ttl-2 should still be present")
	}
	if _, ok := loadMCPRequestMeta(ttl3Nonce); !ok {
		t.Fatal("newest TTL entry req-ttl-3 should be present")
	}

	// Deterministic cleanup via releaseZero removes the zero-TTL entry cleanly.
	releaseZero()
	if _, ok := loadMCPRequestMeta(zeroNonce); ok {
		t.Fatal("releaseMeta() did not remove zero-TTL entry")
	}
}
