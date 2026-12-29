package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	contract "github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type scimRouteHarness struct {
	router   *gin.Engine
	db       *gorm.DB
	identity *identity.Service
	authz    *authz.Service
}

func newSCIMRouteHarness(t *testing.T, scimEnabled bool, groupRoleMap, defaultRole string, rpm int) *scimRouteHarness {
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
		&models.User{}, &models.Tenant{}, &models.Membership{},
		&models.AuthSession{}, &models.AuditLog{}, &models.APIKey{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.SCIMToken{}, &models.SCIMUser{}, &models.SCIMGroup{}, &models.SCIMGroupMember{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	for _, tenant := range []models.Tenant{
		{ID: "tenant-a", Name: "Tenant A"},
		{ID: "tenant-b", Name: "Tenant B"},
	} {
		if err := db.Create(&tenant).Error; err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
	}
	for _, user := range []models.User{
		{ID: "owner-a", Email: "owner-a@example.test", DisplayName: "Owner A"},
		{ID: "viewer-a", Email: "viewer-a@example.test", DisplayName: "Viewer A"},
		{ID: "owner-b", Email: "owner-b@example.test", DisplayName: "Owner B"},
	} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	for _, m := range []models.Membership{
		{TenantID: "tenant-a", UserID: "owner-a", Role: "owner"},
		{TenantID: "tenant-a", UserID: "viewer-a", Role: "viewer"},
		{TenantID: "tenant-b", UserID: "owner-b", Role: "owner"},
	} {
		if err := db.Create(&m).Error; err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}

	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	t.Cleanup(func() { _ = authzService.Close() })

	identityService, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys:       []string{"test:0123456789abcdef0123456789abcdef"},
		ActiveKeyID:       "test",
		SessionTTLSeconds: 3600,
		APIKeyPepper:      "test-pepper",
		DevAuthEnabled:    true,
		SCIM: identity.SCIMOptions{
			Enabled:      scimEnabled,
			GroupRoleMap: groupRoleMap,
			DefaultRole:  defaultRole,
		},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identityService.SetAuthorizationChangedHook(authzService.BumpRevision)

	cfg := config.Config{AppEnv: "test"}
	cfg.Auth.DevAuthEnabled = true
	cfg.Auth.CookieName = "rag_session"
	cfg.Auth.SessionTTLSeconds = 3600

	router := NewRouter(cfg)
	var limiter ratelimit.Limiter
	if rpm > 0 {
		limiter = ratelimit.New(rpm)
	}
	RegisterRoutes(router, cfg, RouteDeps{
		Identity:      identityService,
		Authorization: authzService,
		Limiter:       limiter,
		DB:            db,
	}, slog.Default())

	return &scimRouteHarness{
		router:   router,
		db:       db,
		identity: identityService,
		authz:    authzService,
	}
}

func (h *scimRouteHarness) do(method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else if raw, ok := body.(string); ok {
		reader = bytes.NewReader([]byte(raw))
	} else {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func TestSCIMRoutesDisabledReturnsNotFoundAndAuthConfigFalse(t *testing.T) {
	h := newSCIMRouteHarness(t, false, "", "", 0)

	cfgRec := h.do(http.MethodGet, "/api/v1/auth/config", nil, nil)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("auth/config status = %d", cfgRec.Code)
	}
	var authCfg contract.AuthConfig
	if err := json.Unmarshal(cfgRec.Body.Bytes(), &authCfg); err != nil {
		t.Fatalf("decode auth config: %v", err)
	}
	if authCfg.SCIMEnabled {
		t.Fatal("expected scimEnabled=false")
	}

	rec := h.do(http.MethodGet, "/api/v1/scim/v2/ServiceProviderConfig", nil, map[string]string{
		"Authorization": "Bearer scim_fake_token",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled scim status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/scim+json") {
		t.Fatalf("content-type = %q, want application/scim+json", rec.Header().Get("Content-Type"))
	}
}

func TestSCIMEndToEndHTTPProvisioningSecurityAndAudit(t *testing.T) {
	h := newSCIMRouteHarness(t, true, "Eng-Admins=admin;All-Staff=member", "viewer", 0)

	// 1. Auth config reports scimEnabled=true.
	cfgRec := h.do(http.MethodGet, "/api/v1/auth/config", nil, nil)
	var authCfg contract.AuthConfig
	_ = json.Unmarshal(cfgRec.Body.Bytes(), &authCfg)
	if !authCfg.SCIMEnabled {
		t.Fatal("expected scimEnabled=true")
	}

	// Login as owner-a, viewer-a, owner-b, and create an owner-a API key.
	ownerASess, err := h.identity.LoginDevelopment(t.Context(), "owner-a", "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("owner-a login: %v", err)
	}
	viewerASess, err := h.identity.LoginDevelopment(t.Context(), "viewer-a", "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("viewer-a login: %v", err)
	}
	ownerBSess, err := h.identity.LoginDevelopment(t.Context(), "owner-b", "tenant-b", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("owner-b login: %v", err)
	}
	_, apiKeyA, err := h.identity.CreateAPIKey(t.Context(), ownerASess.Principal, identity.CreateAPIKeyInput{Name: "Key A"})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	// 2. Token admin endpoints enforce session-only + Owner/Admin authorization.
	if rec := h.do(http.MethodPost, "/api/v1/scim/tokens", map[string]any{"name": "Denied"}, map[string]string{
		"Authorization": "Bearer " + apiKeyA, "Content-Type": "application/json",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("api key creating scim token status = %d, want 403", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/api/v1/scim/tokens", map[string]any{"name": "Denied"}, map[string]string{
		"Authorization": "Bearer " + viewerASess.Token, "Content-Type": "application/json",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer creating scim token status = %d, want 403", rec.Code)
	}

	tokARec := h.do(http.MethodPost, "/api/v1/scim/tokens", map[string]any{"name": "Okta Tenant A"}, map[string]string{
		"Authorization": "Bearer " + ownerASess.Token, "Content-Type": "application/json",
	})
	if tokARec.Code != http.StatusCreated {
		t.Fatalf("create scim token A status = %d: %s", tokARec.Code, tokARec.Body.String())
	}
	var tokAResp contract.SCIMTokenCreateResponse
	if err := json.Unmarshal(tokARec.Body.Bytes(), &tokAResp); err != nil {
		t.Fatalf("decode scim token A: %v", err)
	}
	tokBRec := h.do(http.MethodPost, "/api/v1/scim/tokens", map[string]any{"name": "Entra Tenant B"}, map[string]string{
		"Authorization": "Bearer " + ownerBSess.Token, "Content-Type": "application/json",
	})
	if tokBRec.Code != http.StatusCreated {
		t.Fatalf("create scim token B status = %d: %s", tokBRec.Code, tokBRec.Body.String())
	}
	var tokBResp contract.SCIMTokenCreateResponse
	_ = json.Unmarshal(tokBRec.Body.Bytes(), &tokBResp)

	// List tokens returns metadata without plaintext.
	listTokRec := h.do(http.MethodGet, "/api/v1/scim/tokens", nil, map[string]string{
		"Authorization": "Bearer " + ownerASess.Token,
	})
	if listTokRec.Code != http.StatusOK || strings.Contains(listTokRec.Body.String(), tokAResp.Token) {
		t.Fatalf("list scim tokens status=%d leaked=%v", listTokRec.Code, strings.Contains(listTokRec.Body.String(), tokAResp.Token))
	}

	// 3. Privilege separation negative checks:
	// - SCIM token cannot access regular /api/v1/me or /api/v1/scim/tokens.
	if rec := h.do(http.MethodGet, "/api/v1/me", nil, map[string]string{"Authorization": "Bearer " + tokAResp.Token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("scim token on /me status = %d, want 401", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/api/v1/scim/tokens", nil, map[string]string{"Authorization": "Bearer " + tokAResp.Token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("scim token on /scim/tokens status = %d, want 401", rec.Code)
	}
	// - Session JWT, API Key, and X-Dev headers cannot access /api/v1/scim/v2/*.
	for name, hdr := range map[string]map[string]string{
		"missing": nil,
		"session": {"Authorization": "Bearer " + ownerASess.Token},
		"api_key": {"Authorization": "Bearer " + apiKeyA},
		"dev_hdr": {"X-Dev-User-ID": "owner-a", "X-Dev-Tenant-ID": "tenant-a"},
	} {
		if rec := h.do(http.MethodGet, "/api/v1/scim/v2/Users", nil, hdr); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s on /scim/v2/Users status = %d, want 401", name, rec.Code)
		}
	}

	scimA := map[string]string{
		"Authorization": "Bearer " + tokAResp.Token,
		"Content-Type":  "application/scim+json",
	}
	scimB := map[string]string{
		"Authorization": "Bearer " + tokBResp.Token,
		"Content-Type":  "application/scim+json",
	}

	// 4. Discovery endpoints return 200 application/scim+json.
	for _, endpoint := range []string{"/api/v1/scim/v2/ServiceProviderConfig", "/api/v1/scim/v2/ResourceTypes", "/api/v1/scim/v2/Schemas"} {
		rec := h.do(http.MethodGet, endpoint, nil, scimA)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/scim+json") {
			t.Fatalf("%s status=%d ct=%q body=%s", endpoint, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}

	// 5. Create user in Tenant A via SCIM 2.0 -> 201 + Location header.
	createUserRec := h.do(http.MethodPost, "/api/v1/scim/v2/Users", map[string]any{
		"schemas":     []string{identity.SCIMSchemaUser},
		"externalId":  "okta-u-1",
		"userName":    "erin@corp.test",
		"displayName": "Erin Eng",
		"name":        map[string]any{"givenName": "Erin", "familyName": "Eng"},
		"emails":      []map[string]any{{"value": "erin@corp.test", "type": "work", "primary": true}},
		"active":      true,
	}, scimA)
	if createUserRec.Code != http.StatusCreated || createUserRec.Header().Get("Location") == "" {
		t.Fatalf("create user status=%d loc=%q body=%s", createUserRec.Code, createUserRec.Header().Get("Location"), createUserRec.Body.String())
	}
	var erin contract.SCIMUser
	if err := json.Unmarshal(createUserRec.Body.Bytes(), &erin); err != nil {
		t.Fatalf("decode erin: %v", err)
	}

	// Filter query returns erin; invalid startIndex returns 400 SCIM error.
	filterRec := h.do(http.MethodGet, `/api/v1/scim/v2/Users?filter=userName+eq+%22erin@corp.test%22`, nil, scimA)
	if filterRec.Code != http.StatusOK {
		t.Fatalf("filter users status=%d body=%s", filterRec.Code, filterRec.Body.String())
	}
	var userList contract.SCIMUserListResponse
	_ = json.Unmarshal(filterRec.Body.Bytes(), &userList)
	if userList.TotalResults != 1 || len(userList.Resources) != 1 || userList.Resources[0].ID != erin.ID {
		t.Fatalf("filtered users = %+v", userList)
	}
	if badPage := h.do(http.MethodGet, "/api/v1/scim/v2/Users?startIndex=bad", nil, scimA); badPage.Code != http.StatusBadRequest {
		t.Fatalf("bad startIndex status = %d, want 400", badPage.Code)
	}

	// 6. Push Eng-Admins group with Erin -> Erin becomes tenant admin immediately.
	createGrpRec := h.do(http.MethodPost, "/api/v1/scim/v2/Groups", map[string]any{
		"schemas":     []string{identity.SCIMSchemaGroup},
		"externalId":  "okta-g-1",
		"displayName": "Eng-Admins",
		"members":     []map[string]any{{"value": erin.ID}},
	}, scimA)
	if createGrpRec.Code != http.StatusCreated {
		t.Fatalf("create group status=%d body=%s", createGrpRec.Code, createGrpRec.Body.String())
	}
	var grp contract.SCIMGroup
	_ = json.Unmarshal(createGrpRec.Body.Bytes(), &grp)

	// Erin logs in and verifies /api/v1/me carries tenant:admin capability.
	erinSess, err := h.identity.LoginDevelopment(t.Context(), erin.ID, "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("erin login: %v", err)
	}
	meRec := h.do(http.MethodGet, "/api/v1/me", nil, map[string]string{"Authorization": "Bearer " + erinSess.Token})
	if meRec.Code != http.StatusOK || !strings.Contains(meRec.Body.String(), "tenant:admin") {
		t.Fatalf("erin /me status=%d body=%s", meRec.Code, meRec.Body.String())
	}

	// 7. Tenant B cannot read or mutate Tenant A's user or group!
	if rec := h.do(http.MethodGet, "/api/v1/scim/v2/Users/"+erin.ID, nil, scimB); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET user status = %d, want 404", rec.Code)
	}
	if rec := h.do(http.MethodGet, "/api/v1/scim/v2/Groups/"+grp.ID, nil, scimB); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET group status = %d, want 404", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/api/v1/scim/v2/Groups", map[string]any{
		"displayName": "CrossTenant",
		"members":     []map[string]any{{"value": erin.ID}},
	}, scimB); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-tenant member injection status = %d, want 400", rec.Code)
	}

	// 8. PATCH group removing Erin via valuePath -> demoted to viewer and session revoked!
	if badSchema := h.do(http.MethodPatch, "/api/v1/scim/v2/Groups/"+grp.ID, map[string]any{
		"schemas":    []string{"urn:wrong"},
		"Operations": []map[string]any{{"op": "remove", "path": "members"}},
	}, scimA); badSchema.Code != http.StatusBadRequest {
		t.Fatalf("bad patch schema status = %d, want 400", badSchema.Code)
	}
	patchGrpRec := h.do(http.MethodPatch, "/api/v1/scim/v2/Groups/"+grp.ID, map[string]any{
		"schemas": []string{identity.SCIMSchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "Remove", "path": `members[value eq "` + erin.ID + `"]`},
		},
	}, scimA)
	if patchGrpRec.Code != http.StatusOK {
		t.Fatalf("patch group status=%d body=%s", patchGrpRec.Code, patchGrpRec.Body.String())
	}
	if rec := h.do(http.MethodGet, "/api/v1/me", nil, map[string]string{"Authorization": "Bearer " + erinSess.Token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked erin session after demotion status = %d, want 401", rec.Code)
	}

	// 9. Erin logs back in as viewer (no tenant:admin), then Okta deactivates Erin via PATCH.
	erinSess2, err := h.identity.LoginDevelopment(t.Context(), erin.ID, "tenant-a", "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("erin relogin: %v", err)
	}
	meRec2 := h.do(http.MethodGet, "/api/v1/me", nil, map[string]string{"Authorization": "Bearer " + erinSess2.Token})
	if meRec2.Code != http.StatusOK || strings.Contains(meRec2.Body.String(), "tenant:admin") {
		t.Fatalf("erin demoted /me status=%d body=%s", meRec2.Code, meRec2.Body.String())
	}
	deactRec := h.do(http.MethodPatch, "/api/v1/scim/v2/Users/"+erin.ID, map[string]any{
		"schemas":    []string{identity.SCIMSchemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "value": map[string]any{"active": false}}},
	}, scimA)
	if deactRec.Code != http.StatusOK {
		t.Fatalf("deactivate user status=%d body=%s", deactRec.Code, deactRec.Body.String())
	}
	if rec := h.do(http.MethodGet, "/api/v1/me", nil, map[string]string{"Authorization": "Bearer " + erinSess2.Token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deactivated erin session status = %d, want 401", rec.Code)
	}

	// 10. Full PUT replace, GET, DELETE user & group, and audit query check.
	putUserRec := h.do(http.MethodPut, "/api/v1/scim/v2/Users/"+erin.ID, map[string]any{
		"userName":    "erin@corp.test",
		"displayName": "Erin Updated",
		"active":      true,
	}, scimA)
	if putUserRec.Code != http.StatusOK {
		t.Fatalf("PUT user status=%d body=%s", putUserRec.Code, putUserRec.Body.String())
	}
	putGrpRec := h.do(http.MethodPut, "/api/v1/scim/v2/Groups/"+grp.ID, map[string]any{
		"displayName": "All-Staff",
		"members":     []map[string]any{{"value": erin.ID}},
	}, scimA)
	if putGrpRec.Code != http.StatusOK {
		t.Fatalf("PUT group status=%d body=%s", putGrpRec.Code, putGrpRec.Body.String())
	}
	listGrpRec := h.do(http.MethodGet, `/api/v1/scim/v2/Groups?filter=displayName+eq+%22All-Staff%22`, nil, scimA)
	if listGrpRec.Code != http.StatusOK || !strings.Contains(listGrpRec.Body.String(), grp.ID) {
		t.Fatalf("GET groups status=%d body=%s", listGrpRec.Code, listGrpRec.Body.String())
	}
	if delGrp := h.do(http.MethodDelete, "/api/v1/scim/v2/Groups/"+grp.ID, nil, scimA); delGrp.Code != http.StatusNoContent {
		t.Fatalf("DELETE group status=%d", delGrp.Code)
	}
	if delUser := h.do(http.MethodDelete, "/api/v1/scim/v2/Users/"+erin.ID, nil, scimA); delUser.Code != http.StatusNoContent {
		t.Fatalf("DELETE user status=%d", delUser.Code)
	}

	// Verify audit trail is queryable via /api/v1/audit.
	auditRec := h.do(http.MethodGet, "/api/v1/audit?resourceType=scim_user&limit=50", nil, map[string]string{
		"Authorization": "Bearer " + ownerASess.Token,
	})
	if auditRec.Code != http.StatusOK || !strings.Contains(auditRec.Body.String(), "scim_user_deactivated") {
		t.Fatalf("audit query status=%d body=%s", auditRec.Code, auditRec.Body.String())
	}

	// Revoke SCIM token via DELETE /api/v1/scim/tokens/:id -> subsequent SCIM call returns 401.
	if revRec := h.do(http.MethodDelete, "/api/v1/scim/tokens/"+tokAResp.SCIMToken.ID, nil, map[string]string{
		"Authorization": "Bearer " + ownerASess.Token,
	}); revRec.Code != http.StatusNoContent {
		t.Fatalf("revoke scim token status=%d", revRec.Code)
	}
	if rec := h.do(http.MethodGet, "/api/v1/scim/v2/Users", nil, scimA); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked scim token on /Users status = %d, want 401", rec.Code)
	}
}

func TestSCIMRateLimitingReturns429(t *testing.T) {
	h := newSCIMRouteHarness(t, true, "", "viewer", 1)
	ownerASess, _ := h.identity.LoginDevelopment(t.Context(), "owner-a", "tenant-a", "ua", "127.0.0.1")
	_, raw, err := h.identity.CreateSCIMToken(t.Context(), ownerASess.Principal, identity.CreateSCIMTokenInput{Name: "Limited"})
	if err != nil {
		t.Fatalf("CreateSCIMToken: %v", err)
	}
	hdr := map[string]string{"Authorization": "Bearer " + raw}
	if first := h.do(http.MethodGet, "/api/v1/scim/v2/Users", nil, hdr); first.Code != http.StatusOK {
		t.Fatalf("first scim request status = %d, want 200", first.Code)
	}
	second := h.do(http.MethodGet, "/api/v1/scim/v2/Users", nil, hdr)
	if second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" {
		t.Fatalf("second scim request status=%d retry-after=%q body=%s", second.Code, second.Header().Get("Retry-After"), second.Body.String())
	}
}
