package httpapi

import (
	"bytes"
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
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/knowledgebase"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMergeSearchSessionOverride(t *testing.T) {
	topK := 12
	limit := 1600
	merged, err := mergeSearchSessionOverride(`{"rerank_enabled":true,"top_k":4}`, &topK, &limit)
	if err != nil {
		t.Fatalf("mergeSearchSessionOverride: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(merged), &decoded); err != nil {
		t.Fatalf("unmarshal merged override: %v", err)
	}
	if decoded["top_k"] != float64(12) || decoded["context_token_limit"] != float64(1600) || decoded["rerank_enabled"] != true {
		t.Fatalf("merged override = %#v", decoded)
	}

	untouched, err := mergeSearchSessionOverride(`{"top_k":6}`, nil, nil)
	if err != nil || untouched != `{"top_k":6}` {
		t.Fatalf("untouched = (%q, %v)", untouched, err)
	}

	invalidTopK := 999
	if _, err := mergeSearchSessionOverride("", &invalidTopK, nil); err == nil {
		t.Fatal("expected out-of-range topK to fail validation")
	}
}

func TestAPIKeyRateLimitMCPTelemetryAndOpsIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.User{}, &models.Membership{}, &models.AuthorizationRevision{}, &models.AuditLog{},
		&models.APIKey{}, &models.MCPToolInvocation{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.Folder{}, &models.FolderACLEntry{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	now := time.Now()
	seed := []any{
		&models.User{ID: "owner-a", Email: "owner-a@test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "viewer-a", Email: "viewer-a@test", DisplayName: "Viewer A", CreatedAt: now, UpdatedAt: now},
		&models.User{ID: "owner-b", Email: "owner-b@test", DisplayName: "Owner B", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A1", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a2", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A2", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-b1", TenantID: "tenant-b", OwnerID: "owner-b", Name: "KB B1", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	}
	for _, row := range seed {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	identityService, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	kbService := knowledgebase.NewService(db, authzService, knowledgebase.EmbeddingBinding{Model: "m", Dimension: 4})
	opsService := ops.NewService(ops.NewPostgresStore(db))
	registry := observability.New()

	cfg := config.Config{AppEnv: "test"}
	cfg.Auth.DevAuthEnabled = true
	cfg.Auth.CookieName = "rag_session"
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identityService,
		Authorization: authzService,
		Limiter:       ratelimit.New(0),
		KnowledgeBase: kbService,
		Ops:           opsService,
		Metrics:       registry,
	}, slog.Default())

	devReq := func(method, path, userID, tenantID, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Dev-User-ID", userID)
		req.Header.Set("X-Dev-Tenant-ID", tenantID)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	keyReq := func(method, path, token, mcpTool, mcpClient string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(nil))
		req.Header.Set("Authorization", "Bearer "+token)
		if mcpTool != "" {
			req.Header.Set("X-MCP-Tool", mcpTool)
		}
		if mcpClient != "" {
			req.Header.Set("X-MCP-Client", mcpClient)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Create two API keys in tenant-a: key1 with limit 2/min scoped to kb-a1; key2 with limit 5/min.
	res1 := devReq(http.MethodPost, "/api/v1/api-keys", "owner-a", "tenant-a",
		`{"name":"mcp-k1","capabilities":["knowledge_base:read","chat"],"knowledgeBaseIds":["kb-a1"],"rateLimitPerMinute":2}`)
	if res1.Code != http.StatusCreated {
		t.Fatalf("create key1 = %d: %s", res1.Code, res1.Body.String())
	}
	var created1 contract.APIKeyCreateResponse
	_ = json.Unmarshal(res1.Body.Bytes(), &created1)

	res2 := devReq(http.MethodPost, "/api/v1/api-keys", "owner-a", "tenant-a",
		`{"name":"mcp-k2","capabilities":["knowledge_base:read","chat"],"knowledgeBaseIds":["kb-a2"],"rateLimitPerMinute":5}`)
	if res2.Code != http.StatusCreated {
		t.Fatalf("create key2 = %d: %s", res2.Code, res2.Body.String())
	}
	var created2 contract.APIKeyCreateResponse
	_ = json.Unmarshal(res2.Body.Bytes(), &created2)

	// 1. Authorized MCP read succeeds.
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a1", created1.Token, "search", "Cursor/1.2"); rec.Code != http.StatusOK {
		t.Fatalf("authorized kb-a1 call = %d: %s", rec.Code, rec.Body.String())
	}
	// 2. Spoofed X-MCP-Tool header cannot bypass KB scope restriction (still 403).
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a2", created1.Token, "forged_admin_tool", "Cursor/1.2"); rec.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope kb-a2 with forged X-MCP-Tool = %d, want 403", rec.Code)
	}
	// 3. 3rd request hits key1's 2/min ceiling -> 429 with Retry-After, while key2 stays allowed.
	rec429 := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a1", created1.Token, "search", "Cursor/1.2")
	if rec429.Code != http.StatusTooManyRequests || rec429.Header().Get("Retry-After") == "" {
		t.Fatalf("rate-limited request = %d Retry-After=%q: %s", rec429.Code, rec429.Header().Get("Retry-After"), rec429.Body.String())
	}
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a2", created2.Token, "list_documents", "Qoder/1.0"); rec.Code != http.StatusOK {
		t.Fatalf("independent key2 affected by key1 rate limit: %d", rec.Code)
	}

	// Revoke key1 and verify subsequent call fails 401 and does NOT increment key1's ops invocation count.
	if rec := devReq(http.MethodDelete, "/api/v1/api-keys/"+created1.APIKey.ID, "owner-a", "tenant-a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke key1 = %d", rec.Code)
	}
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a1", created1.Token, "search", "Cursor/1.2"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key1 = %d, want 401", rec.Code)
	}

	// Verify /ops/mcp/connections aggregation and RBAC/tenant isolation.
	if rec := devReq(http.MethodGet, "/api/v1/ops/mcp/connections", "viewer-a", "tenant-a", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer /ops/mcp/connections = %d, want 403", rec.Code)
	}
	if rec := devReq(http.MethodGet, "/api/v1/ops/mcp/invocations", "viewer-a", "tenant-a", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer /ops/mcp/invocations = %d, want 403", rec.Code)
	}
	opsTenantB := devReq(http.MethodGet, "/api/v1/ops/mcp/connections", "owner-b", "tenant-b", "")
	if opsTenantB.Code != http.StatusOK {
		t.Fatalf("tenant-b /ops/mcp/connections = %d", opsTenantB.Code)
	}
	var reportB contract.MCPConnectionsResponse
	_ = json.Unmarshal(opsTenantB.Body.Bytes(), &reportB)
	if len(reportB.Connections) != 0 || reportB.Totals.TotalCalls != 0 {
		t.Fatalf("tenant-b saw cross-tenant MCP connections: %+v", reportB)
	}

	opsTenantA := devReq(http.MethodGet, "/api/v1/ops/mcp/connections?days=30", "owner-a", "tenant-a", "")
	if opsTenantA.Code != http.StatusOK {
		t.Fatalf("tenant-a /ops/mcp/connections = %d: %s", opsTenantA.Code, opsTenantA.Body.String())
	}
	var reportA contract.MCPConnectionsResponse
	_ = json.Unmarshal(opsTenantA.Body.Bytes(), &reportA)
	if reportA.Totals.TotalCalls != 4 || reportA.Totals.SuccessCount != 2 || reportA.Totals.Denied403Count != 1 || reportA.Totals.RateLimited429Count != 1 {
		t.Fatalf("reportA totals = %+v", reportA.Totals)
	}
	if len(reportA.Connections) != 2 || reportA.Connections[0].APIKeyID != created1.APIKey.ID || reportA.Connections[0].TotalCalls != 3 || reportA.Connections[0].Status != "revoked" {
		t.Fatalf("reportA connections = %+v", reportA.Connections)
	}

	invA := devReq(http.MethodGet, "/api/v1/ops/mcp/invocations?apiKeyId="+created1.APIKey.ID, "owner-a", "tenant-a", "")
	if invA.Code != http.StatusOK {
		t.Fatalf("tenant-a /ops/mcp/invocations = %d", invA.Code)
	}
	var pageA contract.MCPInvocationPage
	_ = json.Unmarshal(invA.Body.Bytes(), &pageA)
	if pageA.Total != 3 || len(pageA.Items) != 3 {
		t.Fatalf("invocations for key1 = %+v, want 3 (revoked 401 must not count)", pageA)
	}

	// Verify Prometheus collapsed the unknown spoofed header to "other" and recorded 401.
	snap := registry.Snapshot()
	counters := snap["counters"].(map[string]int64)
	if counters[`mcp_tool_calls_total{outcome=denied,status=403,tool=other}`] != 1 {
		t.Fatalf("expected spoofed tool 403 collapsed under tool=other in counters: %+v", counters)
	}
	if counters[`mcp_tool_calls_total{outcome=denied,status=401,tool=search}`] != 1 {
		t.Fatalf("expected revoked key 401 recorded in Prometheus counters: %+v", counters)
	}
}

func TestAPIKeyMCPToolAllowlistEnforcementAndAudit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&models.User{}, &models.Membership{}, &models.AuthorizationRevision{}, &models.AuditLog{},
		&models.APIKey{}, &models.MCPToolInvocation{},
		&models.KnowledgeBase{}, &models.KnowledgeBaseMember{}, &models.Folder{}, &models.FolderACLEntry{},
	); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	now := time.Now()
	for _, row := range []any{
		&models.User{ID: "owner-a", Email: "owner-a@test", DisplayName: "Owner A", CreatedAt: now, UpdatedAt: now},
		&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: now, UpdatedAt: now},
		&models.KnowledgeBase{ID: "kb-a1", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A1", EmbeddingModel: "m", EmbeddingDimension: 4, ACLVersion: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	identityService, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	kbService := knowledgebase.NewService(db, authzService, knowledgebase.EmbeddingBinding{Model: "m", Dimension: 4})
	opsService := ops.NewService(ops.NewPostgresStore(db))
	registry := observability.New()

	cfg := config.Config{AppEnv: "test"}
	cfg.Auth.DevAuthEnabled = true
	cfg.Auth.CookieName = "rag_session"
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identityService,
		Authorization: authzService,
		Limiter:       ratelimit.New(0),
		KnowledgeBase: kbService,
		Ops:           opsService,
		Metrics:       registry,
	}, slog.Default())

	devReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Dev-User-ID", "owner-a")
		req.Header.Set("X-Dev-Tenant-ID", "tenant-a")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	keyReq := func(method, path, token, mcpTool, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if mcpTool != "" {
			req.Header.Set("X-MCP-Tool", mcpTool)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Reject unknown MCP tool name on creation.
	badRes := devReq(http.MethodPost, "/api/v1/api-keys",
		`{"name":"bad","capabilities":["knowledge_base:read"],"allowedMcpTools":["search","unknown_tool"]}`)
	if badRes.Code != http.StatusBadRequest {
		t.Fatalf("invalid allowedMcpTools status = %d, want 400", badRes.Code)
	}

	// Restricted key: allows only search, list_documents, get_citation (blocks ask, table_query, list_knowledge_bases, unmapped routes).
	restrictedRes := devReq(http.MethodPost, "/api/v1/api-keys",
		`{"name":"mcp-readonly-search","capabilities":["knowledge_base:read","chat"],"knowledgeBaseIds":["kb-a1"],"allowedMcpTools":["search","list_documents","get_citation"]}`)
	if restrictedRes.Code != http.StatusCreated {
		t.Fatalf("create restricted key = %d: %s", restrictedRes.Code, restrictedRes.Body.String())
	}
	var restricted contract.APIKeyCreateResponse
	_ = json.Unmarshal(restrictedRes.Body.Bytes(), &restricted)
	if len(restricted.APIKey.AllowedMCPTools) != 3 {
		t.Fatalf("created APIKey.AllowedMCPTools = %+v", restricted.APIKey.AllowedMCPTools)
	}

	// Unrestricted legacy-compatible key: omitted allowedMcpTools keeps full access.
	unrestrictedRes := devReq(http.MethodPost, "/api/v1/api-keys",
		`{"name":"mcp-legacy","capabilities":["knowledge_base:read","chat"],"knowledgeBaseIds":["kb-a1"]}`)
	if unrestrictedRes.Code != http.StatusCreated {
		t.Fatalf("create unrestricted key = %d: %s", unrestrictedRes.Code, unrestrictedRes.Body.String())
	}
	var unrestricted contract.APIKeyCreateResponse
	_ = json.Unmarshal(unrestrictedRes.Body.Bytes(), &unrestricted)

	// /api/v1/me exposes principal.allowedMcpTools and single-KB scope even when list_knowledge_bases is disallowed.
	meRes := keyReq(http.MethodGet, "/api/v1/me", restricted.Token, "", "")
	if meRes.Code != http.StatusOK {
		t.Fatalf("restricted /me = %d: %s", meRes.Code, meRes.Body.String())
	}
	var me contract.MeResponse
	_ = json.Unmarshal(meRes.Body.Bytes(), &me)
	if len(me.Principal.AllowedMCPTools) != 3 || me.Principal.AllowedMCPTools[0] != "search" {
		t.Fatalf("/me allowedMcpTools = %+v", me.Principal.AllowedMCPTools)
	}

	// Disallowed routes and spoofed X-MCP-Tool headers must fail closed with 403 before reaching handlers.
	deniedCases := []struct {
		method string
		path   string
		tool   string
		body   string
	}{
		{http.MethodPost, "/api/v1/sessions", "ask", `{"knowledge_base_id":"kb-a1"}`},
		{http.MethodPost, "/api/v1/sessions/s1/messages", "search", `{"query":"spoofed header"}`},
		{http.MethodPost, "/api/v1/knowledge-bases/kb-a1/tables/ask/sql", "", `{"question":"sum"}`},
		{http.MethodGet, "/api/v1/knowledge-bases/kb-a1", "list_knowledge_bases", ""},
		{http.MethodGet, "/api/v1/knowledge-bases/kb-a1/tables", "list_tables", ""},
		{http.MethodGet, "/api/v1/me", "ask", ""},
		{http.MethodGet, "/api/v1/audit", "", ""},
	}
	for _, tc := range deniedCases {
		rec := keyReq(tc.method, tc.path, restricted.Token, tc.tool, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s (tool=%q) = %d, want 403: %s", tc.method, tc.path, tc.tool, rec.Code, rec.Body.String())
		}
	}

	// Key allowing only list_tables blocks explicit X-MCP-Tool: table_schema on the shared /tables route.
	listTablesOnlyRes := devReq(http.MethodPost, "/api/v1/api-keys",
		`{"name":"mcp-list-tables-only","capabilities":["knowledge_base:read"],"knowledgeBaseIds":["kb-a1"],"allowedMcpTools":["list_tables"]}`)
	if listTablesOnlyRes.Code != http.StatusCreated {
		t.Fatalf("create list_tables-only key = %d", listTablesOnlyRes.Code)
	}
	var listTablesOnly contract.APIKeyCreateResponse
	_ = json.Unmarshal(listTablesOnlyRes.Body.Bytes(), &listTablesOnly)
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a1/tables", listTablesOnly.Token, "table_schema", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("shared /tables route with disallowed X-MCP-Tool=table_schema = %d, want 403", rec.Code)
	}

	// Verify audit_logs persisted denial rows with action=mcp_tool.
	var deniedAudits []models.AuditLog
	if err := db.Where("tenant_id = ? AND action = ? AND allowed = ?", "tenant-a", "mcp_tool", false).Find(&deniedAudits).Error; err != nil {
		t.Fatalf("query denied mcp_tool audits: %v", err)
	}
	if len(deniedAudits) < len(deniedCases)+1 {
		t.Fatalf("expected >= %d denied audit rows, got %d (%+v)", len(deniedCases)+1, len(deniedAudits), deniedAudits)
	}
	if !strings.Contains(deniedAudits[0].Reason, "mcp_tool_denied:") || deniedAudits[0].ResourceType != "api_key" {
		t.Fatalf("unexpected audit row: %+v", deniedAudits[0])
	}

	// Verify unrestricted legacy key still accesses /knowledge-bases/kb-a1 cleanly.
	if rec := keyReq(http.MethodGet, "/api/v1/knowledge-bases/kb-a1", unrestricted.Token, "list_knowledge_bases", ""); rec.Code != http.StatusOK {
		t.Fatalf("unrestricted key /knowledge-bases/kb-a1 = %d: %s", rec.Code, rec.Body.String())
	}

	// Verify /ops/mcp/connections exposes allowedMcpTools and denial counters.
	opsRes := devReq(http.MethodGet, "/api/v1/ops/mcp/connections?days=30", "")
	if opsRes.Code != http.StatusOK {
		t.Fatalf("/ops/mcp/connections = %d: %s", opsRes.Code, opsRes.Body.String())
	}
	var report contract.MCPConnectionsResponse
	_ = json.Unmarshal(opsRes.Body.Bytes(), &report)
	byID := map[string]contract.MCPConnectionSummary{}
	for _, item := range report.Connections {
		byID[item.APIKeyID] = item
	}
	gotRestricted := byID[restricted.APIKey.ID]
	if len(gotRestricted.AllowedMCPTools) != 3 || gotRestricted.Denied403Count < 5 {
		t.Fatalf("ops summary for restricted key = %+v", gotRestricted)
	}
	if len(byID[unrestricted.APIKey.ID].AllowedMCPTools) != 0 {
		t.Fatalf("ops summary for unrestricted key should have empty allowlist: %+v", byID[unrestricted.APIKey.ID])
	}
}
