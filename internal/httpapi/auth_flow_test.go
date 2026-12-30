package httpapi

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"gorm.io/gorm"
)

func newAuthFlowRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}); err != nil {
		t.Fatalf("migrate auth sessions: %v", err)
	}
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper", DevAuthEnabled: true,
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	cfg := config.Config{
		AppEnv:       "test",
		WebPublicURL: "https://web.example",
		Auth:         config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(0),
	}, slog.Default())
	return router, db
}

func authRequest(t *testing.T, router http.Handler, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func authRequestWithBearer(t *testing.T, router http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func responseCookie(t *testing.T, recorder *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("cookie %q not found in %v", name, recorder.Result().Cookies())
	return nil
}

func TestAuthConfigAndDevLoginFlow(t *testing.T) {
	router, _ := newAuthFlowRouter(t)

	configRecorder := authRequest(t, router, http.MethodGet, "/api/v1/auth/config", "")
	if configRecorder.Code != http.StatusOK {
		t.Fatalf("auth config status = %d, want 200", configRecorder.Code)
	}
	var authConfig httpapi.AuthConfig
	if err := json.Unmarshal(configRecorder.Body.Bytes(), &authConfig); err != nil {
		t.Fatalf("decode auth config: %v", err)
	}
	if !authConfig.DevAuthEnabled || authConfig.SessionCookie != "rag_session" {
		t.Fatalf("auth config = %+v", authConfig)
	}

	invalid := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", "{")
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid dev-login status = %d, want 400", invalid.Code)
	}

	defaults := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", "{}")
	if defaults.Code != http.StatusForbidden {
		t.Fatalf("default dev-login status = %d, want 403 (no dev membership)", defaults.Code)
	}

	login := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	if login.Code != http.StatusOK {
		t.Fatalf("dev-login status = %d, body = %s", login.Code, login.Body.String())
	}
	var session httpapi.DevLoginResponse
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode dev-login: %v", err)
	}
	if session.Token == "" || session.User.ID != "owner-a" || session.Principal.TenantID != "tenant-a" {
		t.Fatalf("dev-login response = %+v", session)
	}
	sessionCookie := responseCookie(t, login, "rag_session")
	if sessionCookie.Value != session.Token || sessionCookie.Path != "/" || !sessionCookie.HttpOnly {
		t.Fatalf("session cookie = %+v", sessionCookie)
	}
	if sessionCookie.SameSite != http.SameSiteLaxMode || sessionCookie.MaxAge <= 0 {
		t.Fatalf("session cookie attributes = %+v", sessionCookie)
	}

	me := authRequest(t, router, http.MethodGet, "/api/v1/me", "", sessionCookie)
	if me.Code != http.StatusOK {
		t.Fatalf("me with session cookie status = %d, body = %s", me.Code, me.Body.String())
	}

	refresh := authRequest(t, router, http.MethodPost, "/api/v1/auth/refresh", "", sessionCookie)
	if refresh.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body = %s", refresh.Code, refresh.Body.String())
	}
	var refreshed httpapi.RefreshResponse
	if err := json.Unmarshal(refresh.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if refreshed.Token == "" {
		t.Fatal("refresh returned an empty token")
	}
	refreshedCookie := responseCookie(t, refresh, "rag_session")
	if refreshedCookie.Value != refreshed.Token {
		t.Fatalf("refreshed cookie = %+v", refreshedCookie)
	}

	logout := authRequest(t, router, http.MethodPost, "/api/v1/auth/logout", "", refreshedCookie)
	if logout.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", logout.Code)
	}
	cleared := responseCookie(t, logout, "rag_session")
	if cleared.Value != "" || cleared.MaxAge != -1 {
		t.Fatalf("cleared cookie = %+v", cleared)
	}
	afterLogout := authRequest(t, router, http.MethodGet, "/api/v1/me", "", refreshedCookie)
	if afterLogout.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout status = %d, want 401", afterLogout.Code)
	}
}

func TestDevLoginDisabledReturnsNotFound(t *testing.T) {
	_, identities, _ := newTenantHTTPTest(t)
	gin.SetMode(gin.TestMode)
	cfg := config.Config{AppEnv: "test", Auth: config.AuthConfig{DevAuthEnabled: false, CookieName: "rag_session"}}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(0)}, slog.Default())

	login := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	if login.Code != http.StatusNotFound {
		t.Fatalf("disabled dev-login status = %d, want 404", login.Code)
	}
	oidc := authRequest(t, router, http.MethodGet, "/api/v1/auth/oidc/login", "")
	if oidc.Code != http.StatusNotFound {
		t.Fatalf("disabled oidc-login status = %d, want 404", oidc.Code)
	}
	configRecorder := authRequest(t, router, http.MethodGet, "/api/v1/auth/config", "")
	var authConfig httpapi.AuthConfig
	if err := json.Unmarshal(configRecorder.Body.Bytes(), &authConfig); err != nil {
		t.Fatalf("decode auth config: %v", err)
	}
	if authConfig.DevAuthEnabled {
		t.Fatalf("auth config = %+v, want dev login disabled", authConfig)
	}
}

func TestOIDCCallbackFailures(t *testing.T) {
	router, _, _ := newTenantHTTPTest(t)

	mismatch := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback", "")
	if mismatch.Code != http.StatusFound || mismatch.Header().Get("Location") != "/login?error=state_mismatch" {
		t.Fatalf("state mismatch callback = %d %q", mismatch.Code, mismatch.Header().Get("Location"))
	}
	for _, name := range []string{oidcStateCookie, oidcNonceCookie, oidcVerifierCookie} {
		cleared := responseCookie(t, mismatch, name)
		if cleared.Value != "" || cleared.MaxAge != -1 || cleared.Path != "/api/v1/auth" {
			t.Fatalf("cleared oidc cookie %s = %+v", name, cleared)
		}
	}

	providerError := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state=abc&error=access_denied", "",
		&http.Cookie{Name: oidcStateCookie, Value: "abc"},
		&http.Cookie{Name: oidcNonceCookie, Value: "nonce"},
		&http.Cookie{Name: oidcVerifierCookie, Value: "verifier"},
	)
	if providerError.Code != http.StatusFound || providerError.Header().Get("Location") != "/login?error=access_denied" {
		t.Fatalf("provider error callback = %d %q", providerError.Code, providerError.Header().Get("Location"))
	}

	// Missing nonce or PKCE verifier cookie must be rejected as state_mismatch.
	missingNonce := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state=abc&code=code", "",
		&http.Cookie{Name: oidcStateCookie, Value: "abc"},
		&http.Cookie{Name: oidcVerifierCookie, Value: "verifier"},
	)
	if missingNonce.Code != http.StatusFound || missingNonce.Header().Get("Location") != "/login?error=state_mismatch" {
		t.Fatalf("missing nonce callback = %d %q", missingNonce.Code, missingNonce.Header().Get("Location"))
	}
	missingVerifier := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state=abc&code=code", "",
		&http.Cookie{Name: oidcStateCookie, Value: "abc"},
		&http.Cookie{Name: oidcNonceCookie, Value: "nonce"},
	)
	if missingVerifier.Code != http.StatusFound || missingVerifier.Header().Get("Location") != "/login?error=state_mismatch" {
		t.Fatalf("missing verifier callback = %d %q", missingVerifier.Code, missingVerifier.Header().Get("Location"))
	}

	callbackCookies := []*http.Cookie{
		{Name: oidcStateCookie, Value: "abc"},
		{Name: oidcNonceCookie, Value: "nonce"},
		{Name: oidcVerifierCookie, Value: "verifier"},
	}
	exchangeFailure := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state=abc&code=code", "", callbackCookies...)
	if exchangeFailure.Code != http.StatusFound || exchangeFailure.Header().Get("Location") != "/login?error=oidc_callback_failed" {
		t.Fatalf("exchange failure callback = %d %q", exchangeFailure.Code, exchangeFailure.Header().Get("Location"))
	}
}

func TestOIDCLoginRedirectsWithStateCookies(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	var discovery *httptest.Server
	discovery = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]string{
			"issuer":                 discovery.URL,
			"authorization_endpoint": discovery.URL + "/authorize",
			"token_endpoint":         discovery.URL + "/token",
			"jwks_uri":               discovery.URL + "/jwks",
		})
	}))
	t.Cleanup(discovery.Close)

	oidcIdentities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, APIKeyPepper: "test-pepper",
		OIDC: identity.OIDCOptions{
			Enabled: true, Issuer: discovery.URL, ClientID: "client-1", ClientSecret: "secret",
			RedirectURL: "http://localhost/callback", Scopes: []string{"openid", "email"},
			TenantClaim: "tenant_id", EmailClaim: "email", NameClaim: "name", DefaultTenant: "tenant-a",
		},
	})
	if err != nil {
		t.Fatalf("oidc identity service: %v", err)
	}
	gin.SetMode(gin.TestMode)
	cfg := config.Config{
		AppEnv:       "test",
		WebPublicURL: "https://web.example",
		Auth:         config.AuthConfig{DevAuthEnabled: true, CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: oidcIdentities}, MiddlewareDeps{Identity: oidcIdentities, Limiter: ratelimit.New(0)}, slog.Default())

	login := authRequest(t, router, http.MethodGet, "/api/v1/auth/oidc/login", "")
	if login.Code != http.StatusFound {
		t.Fatalf("oidc login status = %d, body = %s", login.Code, login.Body.String())
	}
	location := login.Header().Get("Location")
	if !strings.HasPrefix(location, discovery.URL+"/authorize?") || !strings.Contains(location, "code_challenge=") || !strings.Contains(location, "state=") {
		t.Fatalf("oidc login location = %q", location)
	}
	for _, name := range []string{oidcStateCookie, oidcNonceCookie, oidcVerifierCookie} {
		cookie := responseCookie(t, login, name)
		if cookie.Value == "" || cookie.Path != "/api/v1/auth" || cookie.MaxAge != oidcCookieTTL || !cookie.HttpOnly {
			t.Fatalf("oidc cookie %s = %+v", name, cookie)
		}
	}
}

func TestAPIKeyCredentialCannotManageAPIKeys(t *testing.T) {
	router, _ := newAuthFlowRouter(t)
	login := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	var session httpapi.DevLoginResponse
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode dev-login: %v", err)
	}

	create := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/api-keys", `{"name":"ci","capabilities":["knowledge_base:read"]}`, session.Token)
	if create.Code != http.StatusCreated {
		t.Fatalf("create api key status = %d, body = %s", create.Code, create.Body.String())
	}
	var created struct {
		APIKey struct {
			ID string `json:"id"`
		} `json:"apiKey"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode api key: %v", err)
	}
	if !strings.HasPrefix(created.Token, "rk_") || created.APIKey.ID == "" {
		t.Fatalf("created api key = %+v", created)
	}

	list := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/api-keys", "", created.Token)
	if list.Code != http.StatusForbidden {
		t.Fatalf("api-key list with api key status = %d, want 403", list.Code)
	}
	remove := authRequestWithBearer(t, router, http.MethodDelete, "/api/v1/api-keys/"+created.APIKey.ID, "", created.Token)
	if remove.Code != http.StatusForbidden {
		t.Fatalf("api-key delete with api key status = %d, want 403", remove.Code)
	}
}

func TestOIDCCallbackClaimRoleSyncAndAuthzInvalidation(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.FolderACLEntry{}); err != nil {
		t.Fatalf("migrate auth tables: %v", err)
	}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	var currentNonce string
	var currentGroups []string
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(writer).Encode(map[string]string{
				"issuer":                 idp.URL,
				"authorization_endpoint": idp.URL + "/authorize",
				"token_endpoint":         idp.URL + "/token",
				"jwks_uri":               idp.URL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(writer).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(privateKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privateKey.E)).Bytes()),
			}}})
		case "/token":
			header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
			payload, _ := json.Marshal(map[string]any{
				"iss": idp.URL, "aud": "client-1", "sub": "kc-user-1",
				"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
				"nonce": currentNonce, "email": "kc@example.com", "email_verified": true,
				"name": "Keycloak User", "tenant_id": "tenant-a",
				"realm_access": map[string]any{"roles": currentGroups},
			})
			input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
			digest := sha256.Sum256([]byte(input))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
			_ = json.NewEncoder(writer).Encode(map[string]string{
				"id_token":     input + "." + base64.RawURLEncoding.EncodeToString(sig),
				"access_token": "acc",
				"token_type":   "Bearer",
			})
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(idp.Close)

	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, APIKeyPepper: "test-pepper",
		OIDC: identity.OIDCOptions{
			Enabled: true, Issuer: idp.URL, ClientID: "client-1", ClientSecret: "secret",
			RedirectURL: "https://web.example/api/v1/auth/callback", Scopes: []string{"openid", "email", "profile"},
			TenantClaim: "tenant_id", EmailClaim: "email", NameClaim: "name",
			GroupClaims:   []string{"groups", "roles", "realm_access.roles"},
			AutoProvision: true, DefaultTenant: "tenant-a",
			GroupRoleMap: "rag-admins=admin;rag-viewers=viewer",
		},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identities.SetAuthorizationChangedHook(authzService.BumpRevision)

	cfg := config.Config{
		AppEnv:       "test",
		WebPublicURL: "https://web.example",
		Auth:         config.AuthConfig{CookieName: "rag_session"},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities, Authorization: authzService}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(0)}, slog.Default())

	loginOnce := func(groups []string) (*httptest.ResponseRecorder, *http.Cookie) {
		currentGroups = groups
		start := authRequest(t, router, http.MethodGet, "/api/v1/auth/oidc/login", "")
		if start.Code != http.StatusFound {
			t.Fatalf("oidc start status = %d", start.Code)
		}
		parsed, err := url.Parse(start.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse redirect: %v", err)
		}
		stateCookie := responseCookie(t, start, oidcStateCookie)
		nonceCookie := responseCookie(t, start, oidcNonceCookie)
		verifierCookie := responseCookie(t, start, oidcVerifierCookie)
		currentNonce = nonceCookie.Value
		cb := authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state="+parsed.Query().Get("state")+"&code=ok", "", stateCookie, nonceCookie, verifierCookie)
		if cb.Code != http.StatusFound {
			t.Fatalf("oidc callback status = %d", cb.Code)
		}
		if strings.Contains(cb.Header().Get("Location"), "error=") {
			return cb, nil
		}
		return cb, responseCookie(t, cb, "rag_session")
	}

	// Login 1: rag-admins -> admin -> tenant/members allowed (200).
	_, adminCookie := loginOnce([]string{"rag-admins"})
	if adminCookie == nil {
		t.Fatal("expected admin session cookie")
	}
	membersResp := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", adminCookie)
	if membersResp.Code != http.StatusOK {
		t.Fatalf("admin tenant/members = %d, want 200: %s", membersResp.Code, membersResp.Body.String())
	}

	// Login 2: downgraded to rag-viewers -> old cookie returns 401, new cookie
	// returns 403 immediately (cache invalidated via BumpRevision).
	_, viewerCookie := loginOnce([]string{"rag-viewers"})
	if viewerCookie == nil {
		t.Fatal("expected viewer session cookie")
	}
	if oldResp := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", adminCookie); oldResp.Code != http.StatusUnauthorized {
		t.Fatalf("revoked admin cookie tenant/members = %d, want 401", oldResp.Code)
	}
	if viewerResp := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", viewerCookie); viewerResp.Code != http.StatusForbidden {
		t.Fatalf("downgraded viewer cookie tenant/members = %d, want 403", viewerResp.Code)
	}

	// Login 3: unmapped group -> redirects to login error, revokes viewer cookie.
	deniedResp, deniedCookie := loginOnce([]string{"unknown-group"})
	if deniedCookie != nil || deniedResp.Header().Get("Location") != "https://web.example/login?error=oidc_callback_failed" {
		t.Fatalf("unmapped redirect = %q, cookie = %+v", deniedResp.Header().Get("Location"), deniedCookie)
	}
	if afterDeny := authRequest(t, router, http.MethodGet, "/api/v1/me", "", viewerCookie); afterDeny.Code != http.StatusUnauthorized {
		t.Fatalf("session after unmapped group denial = %d, want 401", afterDeny.Code)
	}
}

func TestLocalAdminHTTPFlowRateLimitAndForcedPasswordChange(t *testing.T) {
	// 1. Default-off router must return 404 for local login and hide localAdminEnabled.
	offRouter, _ := newAuthFlowRouter(t)
	cfgResp := authRequest(t, offRouter, http.MethodGet, "/api/v1/auth/config", "")
	if cfgResp.Code != http.StatusOK {
		t.Fatalf("auth/config = %d", cfgResp.Code)
	}
	var offCfg httpapi.AuthConfig
	if err := json.Unmarshal(cfgResp.Body.Bytes(), &offCfg); err != nil {
		t.Fatalf("decode auth/config: %v", err)
	}
	if offCfg.LocalAdminEnabled {
		t.Fatal("localAdminEnabled must be false by default")
	}
	if resp := authRequest(t, offRouter, http.MethodPost, "/api/v1/auth/local/login", `{"email":"a@b.test","password":"InitPassword#2026!"}`); resp.Code != http.StatusNotFound {
		t.Fatalf("disabled local login = %d, want 404", resp.Code)
	}
	if resp := authRequest(t, offRouter, http.MethodPost, "/api/v1/auth/local/change-password", `{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}`); resp.Code != http.StatusNotFound {
		t.Fatalf("disabled local change-password = %d, want 404", resp.Code)
	}

	// 2. Enabled router with rate limit = 3/min.
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := identity.BootstrapLocalAdmin(t.Context(), db, identity.BootstrapLocalAdminInput{
		TenantID: "tenant-local", TenantName: "Break Glass Org",
		Email: "admin@local.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper",
		LocalAdmin:   identity.LocalAdminOptions{Enabled: true, RateLimitPerMinute: 3, PasswordMinLength: 12},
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
		Auth: config.AuthConfig{
			CookieName: "rag_session",
			LocalAdmin: config.LocalAdminConfig{Enabled: true, RateLimitPerMinute: 3, PasswordMinLength: 12},
		},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(600),
	}, slog.Default())

	// Initial login succeeds with mustChangePassword=true.
	loginResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"admin@local.test","password":"InitPassword#2026!"}`)
	if loginResp.Code != http.StatusOK {
		t.Fatalf("local login = %d, want 200: %s", loginResp.Code, loginResp.Body.String())
	}
	var loginBody httpapi.DevLoginResponse
	if err := json.Unmarshal(loginResp.Body.Bytes(), &loginBody); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if !loginBody.Principal.MustChangePassword || loginBody.Principal.AuthSource != models.AuthSourceLocal {
		t.Fatalf("unexpected principal: %+v", loginBody.Principal)
	}
	firstCookie := responseCookie(t, loginResp, "rag_session")

	// While mustChangePassword=true, /me works, but /tenant/members and /auth/refresh are blocked with 403 password_change_required.
	if meResp := authRequest(t, router, http.MethodGet, "/api/v1/me", "", firstCookie); meResp.Code != http.StatusOK {
		t.Fatalf("/me while mustChangePassword = %d, want 200: %s", meResp.Code, meResp.Body.String())
	}
	blocked := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", firstCookie)
	if blocked.Code != http.StatusForbidden || !strings.Contains(blocked.Body.String(), "password_change_required") {
		t.Fatalf("expected 403 password_change_required on protected route, got %d: %s", blocked.Code, blocked.Body.String())
	}
	if refResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/refresh", "", firstCookie); refResp.Code != http.StatusForbidden {
		t.Fatalf("/auth/refresh while mustChangePassword = %d, want 403", refResp.Code)
	}

	// Change password rotates cookie and unlocks protected endpoints.
	changeResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/change-password",
		`{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}`, firstCookie)
	if changeResp.Code != http.StatusOK {
		t.Fatalf("change-password = %d, want 200: %s", changeResp.Code, changeResp.Body.String())
	}
	rotatedCookie := responseCookie(t, changeResp, "rag_session")
	if oldCheck := authRequest(t, router, http.MethodGet, "/api/v1/me", "", firstCookie); oldCheck.Code != http.StatusUnauthorized {
		t.Fatalf("prior cookie must be revoked after password change, got %d", oldCheck.Code)
	}
	if unlocked := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", rotatedCookie); unlocked.Code != http.StatusOK {
		t.Fatalf("unlocked tenant/members = %d, want 200: %s", unlocked.Code, unlocked.Body.String())
	}

	// Rate limit (3/min per IP): 1 successful login already consumed slot #1; next 2 fail 401, 4th returns 429 + Retry-After.
	for attempt := 2; attempt <= 3; attempt++ {
		bad := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"admin@local.test","password":"BadPassword#2026!"}`)
		if bad.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", attempt, bad.Code)
		}
	}
	limited := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"admin@local.test","password":"BadPassword#2026!"}`)
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d headers=%v body=%s", limited.Code, limited.Header(), limited.Body.String())
	}
}

func TestAuthEndpointsEnforceIPRateLimits(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	var discovery *httptest.Server
	discovery = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]string{
			"issuer":                 discovery.URL,
			"authorization_endpoint": discovery.URL + "/authorize",
			"token_endpoint":         discovery.URL + "/token",
			"jwks_uri":               discovery.URL + "/jwks",
		})
	}))
	t.Cleanup(discovery.Close)

	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, APIKeyPepper: "test-pepper",
		OIDC: identity.OIDCOptions{
			Enabled: true, Issuer: discovery.URL, ClientID: "client-1", ClientSecret: "secret",
			RedirectURL: "http://localhost/callback", Scopes: []string{"openid"},
		},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	cfg := config.Config{
		AppEnv: "test",
		Auth:   config.AuthConfig{CookieName: "rag_session"},
		Limits: config.LimitsConfig{RateLimitPerMinute: 2},
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(600)}, slog.Default())

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/auth/refresh"},
		{http.MethodGet, "/api/v1/auth/oidc/login"},
		{http.MethodGet, "/api/v1/auth/callback"},
	} {
		for attempt := 1; attempt <= 2; attempt++ {
			rec := authRequest(t, router, tc.method, tc.path, "")
			if rec.Code == http.StatusTooManyRequests {
				t.Fatalf("%s %s attempt %d unexpectedly rate limited", tc.method, tc.path, attempt)
			}
		}
		limited := authRequest(t, router, tc.method, tc.path, "")
		if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" {
			t.Fatalf("%s %s 3rd attempt = %d (Retry-After=%q), want 429", tc.method, tc.path, limited.Code, limited.Header().Get("Retry-After"))
		}
	}
}
