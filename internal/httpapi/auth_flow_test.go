package httpapi

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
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
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/ratelimit"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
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

	// While mustChangePassword=true, /me works, /tenant/members and /auth/refresh are blocked with 403 password_change_required,
	// and /auth/logout MUST succeed (204), clear the cookie, and revoke the session.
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
	logoutWhileLocked := authRequest(t, router, http.MethodPost, "/api/v1/auth/logout", "", firstCookie)
	if logoutWhileLocked.Code != http.StatusNoContent {
		t.Fatalf("/auth/logout while mustChangePassword = %d, want 204: %s", logoutWhileLocked.Code, logoutWhileLocked.Body.String())
	}
	clearedWhileLocked := responseCookie(t, logoutWhileLocked, "rag_session")
	if clearedWhileLocked.Value != "" || clearedWhileLocked.MaxAge != -1 {
		t.Fatalf("cleared cookie on logout while mustChangePassword = %+v", clearedWhileLocked)
	}
	if revokedCheck := authRequest(t, router, http.MethodGet, "/api/v1/me", "", firstCookie); revokedCheck.Code != http.StatusUnauthorized {
		t.Fatalf("/me after logout while mustChangePassword = %d, want 401", revokedCheck.Code)
	}

	// Re-login (slot #2 of 3/min limit) to complete forced password rotation.
	loginResp2 := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"admin@local.test","password":"InitPassword#2026!"}`)
	if loginResp2.Code != http.StatusOK {
		t.Fatalf("second local login = %d, want 200: %s", loginResp2.Code, loginResp2.Body.String())
	}
	secondCookie := responseCookie(t, loginResp2, "rag_session")

	// Change password rotates cookie and unlocks protected endpoints.
	changeResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/change-password",
		`{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}`, secondCookie)
	if changeResp.Code != http.StatusOK {
		t.Fatalf("change-password = %d, want 200: %s", changeResp.Code, changeResp.Body.String())
	}
	rotatedCookie := responseCookie(t, changeResp, "rag_session")
	if oldCheck := authRequest(t, router, http.MethodGet, "/api/v1/me", "", secondCookie); oldCheck.Code != http.StatusUnauthorized {
		t.Fatalf("prior cookie must be revoked after password change, got %d", oldCheck.Code)
	}
	if unlocked := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", rotatedCookie); unlocked.Code != http.StatusOK {
		t.Fatalf("unlocked tenant/members = %d, want 200: %s", unlocked.Code, unlocked.Body.String())
	}

	// Rate limit (3/min per IP): 2 successful logins already consumed slots #1 and #2; 3rd fails 401, 4th returns 429 + Retry-After.
	bad := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"admin@local.test","password":"BadPassword#2026!"}`)
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("attempt 3 = %d, want 401", bad.Code)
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

func testGenerateTOTP(t *testing.T, secretBase32 string, at time.Time) string {
	t.Helper()
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secretBase32)
	if err != nil {
		t.Fatalf("decode base32 secret: %v", err)
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	bin := (uint32(sum[offset]&0x7f) << 24) | (uint32(sum[offset+1]) << 16) | (uint32(sum[offset+2]) << 8) | uint32(sum[offset+3])
	return fmt.Sprintf("%06d", bin%1_000_000)
}

func assertNoCookie(t *testing.T, recorder *httptest.ResponseRecorder, name string) {
	t.Helper()
	for _, c := range recorder.Result().Cookies() {
		if c.Name == name && c.Value != "" {
			t.Fatalf("expected no %q cookie to be set, got %+v", name, c)
		}
	}
}

func TestMFAHTTPFlowAndRequiredGateOrdering(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := identity.BootstrapLocalAdmin(t.Context(), db, identity.BootstrapLocalAdminInput{
		TenantID: "tenant-mfa", TenantName: "MFA Org",
		Email: "mfa-admin@local.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}

	now := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper", DevAuthEnabled: true,
		MFA:        identity.MFAOptions{Issuer: "RAG Platform", ChallengeTTLSeconds: 300},
		LocalAdmin: identity.LocalAdminOptions{Enabled: true, MFARequired: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identities.SetClock(func() time.Time { return now })
	authzService, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	cfg := config.Config{
		AppEnv: "test",
		Auth: config.AuthConfig{
			CookieName:     "rag_session",
			DevAuthEnabled: true,
			MFA:            config.MFAConfig{Issuer: "RAG Platform", ChallengeTTLSeconds: 300},
			LocalAdmin:     config.LocalAdminConfig{Enabled: true, MFARequired: true, RateLimitPerMinute: 30, PasswordMinLength: 12},
		},
		MCP: config.MCPConfig{RemoteEnabled: true, RemoteMaxSessions: 8, RemoteMaxSessionsPerTenant: 4},
	}
	router := gin.New()
	RegisterRoutes(router, cfg, RouteDeps{
		Identity: identities, Authorization: authzService, Limiter: ratelimit.New(600),
	}, slog.Default())

	// Phase 1: MustChangePassword runs BEFORE MFASetupRequired.
	login1 := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mfa-admin@local.test","password":"InitPassword#2026!"}`)
	if login1.Code != http.StatusOK {
		t.Fatalf("initial local login = %d: %s", login1.Code, login1.Body.String())
	}
	var login1Body httpapi.DevLoginResponse
	if err := json.Unmarshal(login1.Body.Bytes(), &login1Body); err != nil {
		t.Fatalf("decode login1: %v", err)
	}
	if !login1Body.Principal.MustChangePassword || !login1Body.Principal.MFASetupRequired {
		t.Fatalf("expected MustChangePassword & MFASetupRequired, got %+v", login1Body.Principal)
	}
	cookie1 := responseCookie(t, login1, "rag_session")

	// While MustChangePassword=true, /auth/mfa/setup is blocked with 403 password_change_required.
	setupBeforePw := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/setup", "", cookie1)
	if setupBeforePw.Code != http.StatusForbidden || !strings.Contains(setupBeforePw.Body.String(), "password_change_required") {
		t.Fatalf("mfa/setup while MustChangePassword = %d %s, want 403 password_change_required", setupBeforePw.Code, setupBeforePw.Body.String())
	}

	// Rotate initial password -> transitions cleanly into MFASetupRequired gate.
	pwChange := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/change-password",
		`{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}`, cookie1)
	if pwChange.Code != http.StatusOK {
		t.Fatalf("change-password = %d: %s", pwChange.Code, pwChange.Body.String())
	}
	var pwChangeBody httpapi.DevLoginResponse
	_ = json.Unmarshal(pwChange.Body.Bytes(), &pwChangeBody)
	if pwChangeBody.Principal.MustChangePassword || !pwChangeBody.Principal.MFASetupRequired {
		t.Fatalf("expected MustChangePassword=false & MFASetupRequired=true, got %+v", pwChangeBody.Principal)
	}
	cookie2 := responseCookie(t, pwChange, "rag_session")

	// Phase 2: While MFASetupRequired=true, /me and /auth/mfa/status work, while protected routes, /auth/refresh, and /api/v1/mcp fail 403 mfa_setup_required.
	if meResp := authRequest(t, router, http.MethodGet, "/api/v1/me", "", cookie2); meResp.Code != http.StatusOK {
		t.Fatalf("/me while MFASetupRequired = %d: %s", meResp.Code, meResp.Body.String())
	}
	statusResp := authRequest(t, router, http.MethodGet, "/api/v1/auth/mfa/status", "", cookie2)
	if statusResp.Code != http.StatusOK {
		t.Fatalf("/auth/mfa/status while MFASetupRequired = %d: %s", statusResp.Code, statusResp.Body.String())
	}
	var statusBody httpapi.MFAStatusResponse
	_ = json.Unmarshal(statusResp.Body.Bytes(), &statusBody)
	if statusBody.Enabled || !statusBody.Required || statusBody.RecoveryCodesRemaining != 0 {
		t.Fatalf("unexpected initial mfa status: %+v", statusBody)
	}
	if blocked := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", cookie2); blocked.Code != http.StatusForbidden || !strings.Contains(blocked.Body.String(), "mfa_setup_required") {
		t.Fatalf("protected route while MFASetupRequired = %d %s, want 403 mfa_setup_required", blocked.Code, blocked.Body.String())
	}
	if refBlocked := authRequest(t, router, http.MethodPost, "/api/v1/auth/refresh", "", cookie2); refBlocked.Code != http.StatusForbidden || !strings.Contains(refBlocked.Body.String(), "mfa_setup_required") {
		t.Fatalf("/auth/refresh while MFASetupRequired = %d %s, want 403 mfa_setup_required", refBlocked.Code, refBlocked.Body.String())
	}
	if mcpBlocked := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, pwChangeBody.Token); mcpBlocked.Code != http.StatusForbidden || !strings.Contains(mcpBlocked.Body.String(), "mfa_setup_required") {
		t.Fatalf("/api/v1/mcp while MFASetupRequired = %d %s, want 403 mfa_setup_required", mcpBlocked.Code, mcpBlocked.Body.String())
	}
	// Logout MUST succeed while MFASetupRequired=true.
	logoutMFA := authRequest(t, router, http.MethodPost, "/api/v1/auth/logout", "", cookie2)
	if logoutMFA.Code != http.StatusNoContent {
		t.Fatalf("/auth/logout while MFASetupRequired = %d, want 204", logoutMFA.Code)
	}
	if revoked := authRequest(t, router, http.MethodGet, "/api/v1/me", "", cookie2); revoked.Code != http.StatusUnauthorized {
		t.Fatalf("/me after logout while MFASetupRequired = %d, want 401", revoked.Code)
	}

	// Re-login and complete MFA enrollment: setup -> confirm.
	login2 := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mfa-admin@local.test","password":"RotatedStrong#2026!"}`)
	if login2.Code != http.StatusOK {
		t.Fatalf("re-login = %d: %s", login2.Code, login2.Body.String())
	}
	cookie3 := responseCookie(t, login2, "rag_session")

	setupResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/setup", "", cookie3)
	if setupResp.Code != http.StatusOK {
		t.Fatalf("mfa/setup = %d: %s", setupResp.Code, setupResp.Body.String())
	}
	var setupBody httpapi.MFASetupResponse
	if err := json.Unmarshal(setupResp.Body.Bytes(), &setupBody); err != nil {
		t.Fatalf("decode mfa/setup: %v", err)
	}
	if setupBody.Secret == "" || !strings.HasPrefix(setupBody.OtpauthURI, "otpauth://totp/") {
		t.Fatalf("unexpected mfa/setup response: %+v", setupBody)
	}

	// Confirm with bad code -> 401; with valid code -> 200 + 10 recovery codes.
	if badConfirm := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/confirm", `{"code":"000000"}`, cookie3); badConfirm.Code != http.StatusUnauthorized {
		t.Fatalf("bad mfa/confirm = %d, want 401", badConfirm.Code)
	}
	confirmCode := testGenerateTOTP(t, setupBody.Secret, now)
	confirmResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/confirm", fmt.Sprintf(`{"code":%q}`, confirmCode), cookie3)
	if confirmResp.Code != http.StatusOK {
		t.Fatalf("mfa/confirm = %d: %s", confirmResp.Code, confirmResp.Body.String())
	}
	var confirmBody httpapi.MFAConfirmResponse
	if err := json.Unmarshal(confirmResp.Body.Bytes(), &confirmBody); err != nil {
		t.Fatalf("decode mfa/confirm: %v", err)
	}
	if !confirmBody.Enabled || len(confirmBody.RecoveryCodes) != 10 || confirmBody.RecoveryCodesRemaining != 10 {
		t.Fatalf("unexpected mfa/confirm body: %+v", confirmBody)
	}

	// Gate is now unlocked!
	if unlocked := authRequest(t, router, http.MethodGet, "/api/v1/tenant/members", "", cookie3); unlocked.Code != http.StatusOK {
		t.Fatalf("tenant/members after mfa/confirm = %d: %s", unlocked.Code, unlocked.Body.String())
	}
	if refOK := authRequest(t, router, http.MethodPost, "/api/v1/auth/refresh", "", cookie3); refOK.Code != http.StatusOK {
		t.Fatalf("/auth/refresh after mfa/confirm = %d: %s", refOK.Code, refOK.Body.String())
	}

	// Dev identity cannot call /auth/mfa/setup (403).
	devSetupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/mfa/setup", nil)
	devSetupReq.Header.Set("X-Dev-User-ID", "owner-a")
	devSetupReq.Header.Set("X-Dev-Tenant-ID", "tenant-a")
	devSetupRec := httptest.NewRecorder()
	router.ServeHTTP(devSetupRec, devSetupReq)
	if devSetupRec.Code != http.StatusForbidden {
		t.Fatalf("dev identity mfa/setup = %d, want 403", devSetupRec.Code)
	}

	// Phase 3: Local login with MFA enabled returns mfaRequired=true and NO rag_session cookie.
	mfaLogin := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mfa-admin@local.test","password":"RotatedStrong#2026!"}`)
	if mfaLogin.Code != http.StatusOK {
		t.Fatalf("local login with MFA = %d: %s", mfaLogin.Code, mfaLogin.Body.String())
	}
	assertNoCookie(t, mfaLogin, "rag_session")
	var chalBody httpapi.DevLoginResponse
	if err := json.Unmarshal(mfaLogin.Body.Bytes(), &chalBody); err != nil {
		t.Fatalf("decode mfa challenge: %v", err)
	}
	if !chalBody.MFARequired || chalBody.Token != "" || chalBody.MFAChallengeToken == "" || chalBody.MFAChallengeExpiresAt == nil {
		t.Fatalf("unexpected mfa challenge body: %+v", chalBody)
	}

	// Challenge token rejected as Bearer on /me (strict typ separation).
	if bearerChal := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/me", "", chalBody.MFAChallengeToken); bearerChal.Code != http.StatusUnauthorized {
		t.Fatalf("/me with MFA challenge Bearer = %d, want 401", bearerChal.Code)
	}

	// Bad code on /auth/mfa/verify -> 401 with no cookie.
	badVerify := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":"000000"}`, chalBody.MFAChallengeToken))
	if badVerify.Code != http.StatusUnauthorized {
		t.Fatalf("bad mfa/verify = %d, want 401", badVerify.Code)
	}
	assertNoCookie(t, badVerify, "rag_session")

	// Valid TOTP at next 30s window -> 200 and sets rag_session cookie.
	now = now.Add(30 * time.Second)
	validCode := testGenerateTOTP(t, setupBody.Secret, now)
	okVerify := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":%q}`, chalBody.MFAChallengeToken, validCode))
	if okVerify.Code != http.StatusOK {
		t.Fatalf("valid mfa/verify = %d: %s", okVerify.Code, okVerify.Body.String())
	}
	verifiedCookie := responseCookie(t, okVerify, "rag_session")
	if verifiedCookie.Value == "" {
		t.Fatal("expected non-empty rag_session cookie after mfa/verify")
	}

	// Replaying the SAME TOTP code in a fresh login challenge fails 401 (monotonic replay guard).
	mfaLogin2 := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mfa-admin@local.test","password":"RotatedStrong#2026!"}`)
	var chalBody2 httpapi.DevLoginResponse
	_ = json.Unmarshal(mfaLogin2.Body.Bytes(), &chalBody2)
	replayTOTP := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":%q}`, chalBody2.MFAChallengeToken, validCode))
	if replayTOTP.Code != http.StatusUnauthorized {
		t.Fatalf("replayed TOTP on mfa/verify = %d, want 401", replayTOTP.Code)
	}

	// Recovery code works once and fails on second attempt.
	rcVerify := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":%q}`, chalBody2.MFAChallengeToken, confirmBody.RecoveryCodes[0]))
	if rcVerify.Code != http.StatusOK {
		t.Fatalf("recovery code mfa/verify = %d: %s", rcVerify.Code, rcVerify.Body.String())
	}
	rcCookie := responseCookie(t, rcVerify, "rag_session")

	mfaLogin3 := authRequest(t, router, http.MethodPost, "/api/v1/auth/local/login", `{"email":"mfa-admin@local.test","password":"RotatedStrong#2026!"}`)
	var chalBody3 httpapi.DevLoginResponse
	_ = json.Unmarshal(mfaLogin3.Body.Bytes(), &chalBody3)
	rcReuse := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":%q}`, chalBody3.MFAChallengeToken, confirmBody.RecoveryCodes[0]))
	if rcReuse.Code != http.StatusUnauthorized {
		t.Fatalf("reused recovery code = %d, want 401", rcReuse.Code)
	}

	// Regenerate recovery codes with next TOTP window.
	now = now.Add(30 * time.Second)
	regenCode := testGenerateTOTP(t, setupBody.Secret, now)
	regenResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/recovery-codes/regenerate",
		fmt.Sprintf(`{"code":%q}`, regenCode), rcCookie)
	if regenResp.Code != http.StatusOK {
		t.Fatalf("mfa/recovery-codes/regenerate = %d: %s", regenResp.Code, regenResp.Body.String())
	}
	var regenBody httpapi.MFARecoveryCodesResponse
	_ = json.Unmarshal(regenResp.Body.Bytes(), &regenBody)
	if len(regenBody.RecoveryCodes) != 10 || regenBody.RecoveryCodesRemaining != 10 {
		t.Fatalf("unexpected regenerate response: %+v", regenBody)
	}
	// Old unused recovery code is invalidated after regeneration.
	oldRCResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify",
		fmt.Sprintf(`{"challengeToken":%q,"code":%q}`, chalBody3.MFAChallengeToken, confirmBody.RecoveryCodes[1]))
	if oldRCResp.Code != http.StatusUnauthorized {
		t.Fatalf("old recovery code after regeneration = %d, want 401", oldRCResp.Code)
	}

	// Disable MFA for local account requires currentPassword + valid code.
	now = now.Add(30 * time.Second)
	disableCode := testGenerateTOTP(t, setupBody.Secret, now)
	noPwdDisable := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/disable",
		fmt.Sprintf(`{"code":%q}`, disableCode), rcCookie)
	if noPwdDisable.Code != http.StatusBadRequest {
		t.Fatalf("disable without currentPassword = %d, want 400: %s", noPwdDisable.Code, noPwdDisable.Body.String())
	}
	badPwdDisable := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/disable",
		fmt.Sprintf(`{"code":%q,"currentPassword":"WrongPassword#2026!"}`, disableCode), rcCookie)
	if badPwdDisable.Code != http.StatusUnauthorized {
		t.Fatalf("disable with wrong currentPassword = %d, want 401: %s", badPwdDisable.Code, badPwdDisable.Body.String())
	}
	okDisable := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/disable",
		fmt.Sprintf(`{"code":%q,"currentPassword":"RotatedStrong#2026!"}`, disableCode), rcCookie)
	if okDisable.Code != http.StatusOK {
		t.Fatalf("disable with valid password+code = %d: %s", okDisable.Code, okDisable.Body.String())
	}
	var disabledStatus httpapi.MFAStatusResponse
	_ = json.Unmarshal(okDisable.Body.Bytes(), &disabledStatus)
	if disabledStatus.Enabled || disabledStatus.RecoveryCodesRemaining != 0 || !disabledStatus.Required {
		t.Fatalf("unexpected disabled status: %+v", disabledStatus)
	}

	// API keys cannot query MFA status or initiate MFA setup (403).
	devLogin := authRequest(t, router, http.MethodPost, "/api/v1/auth/dev-login", `{"userId":"owner-a","tenantId":"tenant-a"}`)
	var devSess httpapi.DevLoginResponse
	_ = json.Unmarshal(devLogin.Body.Bytes(), &devSess)
	apiKeyResp := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/api-keys", `{"name":"mfa-check","capabilities":["knowledge_base:read"]}`, devSess.Token)
	if apiKeyResp.Code != http.StatusCreated {
		t.Fatalf("create api key = %d: %s", apiKeyResp.Code, apiKeyResp.Body.String())
	}
	var createdKey struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(apiKeyResp.Body.Bytes(), &createdKey)
	if keyStatus := authRequestWithBearer(t, router, http.MethodGet, "/api/v1/auth/mfa/status", "", createdKey.Token); keyStatus.Code != http.StatusForbidden {
		t.Fatalf("api key mfa/status = %d, want 403", keyStatus.Code)
	}
	if keySetup := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/auth/mfa/setup", "", createdKey.Token); keySetup.Code != http.StatusForbidden {
		t.Fatalf("api key mfa/setup = %d, want 403", keySetup.Code)
	}
}

func TestMFAVerifyEnforcesIPAndSubjectRateLimits(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := identity.BootstrapLocalAdmin(t.Context(), db, identity.BootstrapLocalAdminInput{
		TenantID: "tenant-mfa-rl", TenantName: "MFA RL Org",
		Email: "rl-admin@local.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	now := time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper",
		LocalAdmin:   identity.LocalAdminOptions{Enabled: true, RateLimitPerMinute: 2, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identities.SetClock(func() time.Time { return now })
	cfg := config.Config{
		AppEnv: "test",
		Auth: config.AuthConfig{
			CookieName: "rag_session",
			LocalAdmin: config.LocalAdminConfig{Enabled: true, RateLimitPerMinute: 2, PasswordMinLength: 12},
		},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(600)}, slog.Default())

	// Enroll MFA directly through service so we can obtain a real signed challenge token.
	loginRes, err := identities.LoginLocal(t.Context(), "rl-admin@local.test", "InitPassword#2026!", "", "ua", "10.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	setup, err := identities.BeginMFASetup(t.Context(), loginRes.Principal)
	if err != nil {
		t.Fatalf("BeginMFASetup: %v", err)
	}
	if _, err := identities.ConfirmMFASetup(t.Context(), loginRes.Principal, testGenerateTOTP(t, setup.Secret, now)); err != nil {
		t.Fatalf("ConfirmMFASetup: %v", err)
	}
	chal, err := identities.LoginLocal(t.Context(), "rl-admin@local.test", "InitPassword#2026!", "", "ua", "10.0.0.1")
	if err != nil || !chal.MFARequired {
		t.Fatalf("MFA challenge login: %+v %v", chal, err)
	}

	// Send 2 attempts from distinct IPs for the SAME challenge subject; 3rd attempt from a 3rd IP must hit subject rate limit (429).
	body := fmt.Sprintf(`{"challengeToken":%q,"code":"000000"}`, chal.MFAChallengeToken)
	for i, ip := range []string{"198.51.100.1:1234", "198.51.100.2:1234", "198.51.100.3:1234"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/mfa/verify", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = ip
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if i < 2 {
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d from %s = %d, want 401", i+1, ip, rec.Code)
			}
		} else {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("3rd attempt (same challenge subject, fresh IP) = %d Retry-After=%q, want 429", rec.Code, rec.Header().Get("Retry-After"))
			}
		}
	}
}

func TestOIDCLoginEnforcesEnrolledTOTPWithHttpOnlyChallengeCookie(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.FolderACLEntry{}, &models.SCIMUser{}); err != nil {
		t.Fatalf("migrate auth tables: %v", err)
	}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	var currentNonce string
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
				"iss": idp.URL, "aud": "client-1", "sub": "oidc-mfa-user",
				"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
				"nonce": currentNonce, "email": "oidc-mfa@example.com", "email_verified": true,
				"name": "OIDC MFA User", "tenant_id": "tenant-a",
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
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600, APIKeyPepper: "test-pepper",
		MFA: identity.MFAOptions{Issuer: "RAG Platform", ChallengeTTLSeconds: 240},
		OIDC: identity.OIDCOptions{
			Enabled: true, Issuer: idp.URL, ClientID: "client-1", ClientSecret: "secret",
			RedirectURL: "https://web.example/api/v1/auth/callback", Scopes: []string{"openid", "email", "profile"},
			TenantClaim: "tenant_id", EmailClaim: "email", NameClaim: "name",
			AutoProvision: true, DefaultTenant: "tenant-a",
		},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identities.SetClock(func() time.Time { return now })

	cfg := config.Config{
		AppEnv:       "test",
		WebPublicURL: "https://web.example",
		Auth: config.AuthConfig{
			CookieName:   "rag_session",
			CookieSecure: true,
			MFA:          config.MFAConfig{Issuer: "RAG Platform", ChallengeTTLSeconds: 240},
			LocalAdmin:   config.LocalAdminConfig{RateLimitPerMinute: 30},
		},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities, Authorization: authzService}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(0)}, slog.Default())

	runOIDCCallback := func(loginQuery, callbackExtraQuery string) *httptest.ResponseRecorder {
		start := authRequest(t, router, http.MethodGet, "/api/v1/auth/oidc/login"+loginQuery, "")
		if start.Code != http.StatusFound {
			t.Fatalf("oidc start status = %d", start.Code)
		}
		parsed, err := url.Parse(start.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse redirect: %v", err)
		}
		cookies := []*http.Cookie{
			responseCookie(t, start, oidcStateCookie),
			responseCookie(t, start, oidcNonceCookie),
			responseCookie(t, start, oidcVerifierCookie),
		}
		for _, c := range start.Result().Cookies() {
			if c.Name == oidcNextCookie {
				cookies = append(cookies, c)
			}
		}
		currentNonce = cookies[1].Value
		return authRequest(t, router, http.MethodGet, "/api/v1/auth/callback?state="+parsed.Query().Get("state")+"&code=ok"+callbackExtraQuery, "", cookies...)
	}

	// 1. Open two pre-MFA sessions (Session A and Session B).
	cbA := runOIDCCallback("", "")
	sessA := responseCookie(t, cbA, "rag_session")
	cbB := runOIDCCallback("", "")
	sessB := responseCookie(t, cbB, "rag_session")

	// Session B enrolls and confirms MFA -> Session A MUST immediately become 401 while Session B stays 200.
	setupResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/setup", "", sessB)
	if setupResp.Code != http.StatusOK || setupResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mfa/setup = %d Cache-Control=%q: %s", setupResp.Code, setupResp.Header().Get("Cache-Control"), setupResp.Body.String())
	}
	var setupBody httpapi.MFASetupResponse
	_ = json.Unmarshal(setupResp.Body.Bytes(), &setupBody)

	confirmResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/confirm", fmt.Sprintf(`{"code":%q}`, testGenerateTOTP(t, setupBody.Secret, now)), sessB)
	if confirmResp.Code != http.StatusOK || confirmResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mfa/confirm = %d Cache-Control=%q: %s", confirmResp.Code, confirmResp.Header().Get("Cache-Control"), confirmResp.Body.String())
	}
	if meA := authRequest(t, router, http.MethodGet, "/api/v1/me", "", sessA); meA.Code != http.StatusUnauthorized {
		t.Fatalf("Session A (pre-MFA) /me = %d, want 401", meA.Code)
	}
	if meB := authRequest(t, router, http.MethodGet, "/api/v1/me", "", sessB); meB.Code != http.StatusOK {
		t.Fatalf("Session B (confirming session) /me = %d, want 200", meB.Code)
	}

	// 2. OIDC login with MFA enabled and safe next=/knowledge-bases -> NO rag_session, sets rag_mfa_challenge cookie, redirects to /login?mfa=required&next=...
	cbMFA := runOIDCCallback("?next=%2Fknowledge-bases", "")
	if cbMFA.Code != http.StatusFound {
		t.Fatalf("OIDC MFA callback status = %d, want 302", cbMFA.Code)
	}
	if loc := cbMFA.Header().Get("Location"); loc != "https://web.example/login?mfa=required&next=%2Fknowledge-bases" {
		t.Fatalf("OIDC MFA callback Location = %q", loc)
	}
	assertNoCookie(t, cbMFA, "rag_session")
	mfaCookie := responseCookie(t, cbMFA, mfaChallengeCookie)
	if mfaCookie.Value == "" || !mfaCookie.HttpOnly || !mfaCookie.Secure || mfaCookie.Path != "/api/v1/auth/mfa" || mfaCookie.SameSite != http.SameSiteLaxMode || mfaCookie.MaxAge <= 0 || mfaCookie.MaxAge > 240 {
		t.Fatalf("unexpected rag_mfa_challenge cookie attributes: %+v", mfaCookie)
	}

	// Unsafe next param (//evil.test) must be stripped on redirect.
	cbUnsafeNext := runOIDCCallback("?next=%2F%2Fevil.test", "&next=https://evil.test")
	if loc := cbUnsafeNext.Header().Get("Location"); loc != "https://web.example/login?mfa=required" {
		t.Fatalf("unsafe next was not stripped: Location = %q", loc)
	}

	// 3. POST /api/v1/auth/mfa/verify using rag_mfa_challenge cookie (empty challengeToken in JSON) + valid TOTP mints rag_session and clears rag_mfa_challenge.
	now = now.Add(30 * time.Second)
	validCode := testGenerateTOTP(t, setupBody.Secret, now)
	verifyResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify", fmt.Sprintf(`{"code":%q}`, validCode), mfaCookie)
	if verifyResp.Code != http.StatusOK {
		t.Fatalf("cookie mfa/verify = %d: %s", verifyResp.Code, verifyResp.Body.String())
	}
	if verifyResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mfa/verify Cache-Control = %q, want no-store", verifyResp.Header().Get("Cache-Control"))
	}
	newSessionCookie := responseCookie(t, verifyResp, "rag_session")
	if newSessionCookie.Value == "" {
		t.Fatal("expected rag_session cookie after cookie-backed mfa/verify")
	}
	clearedMFA := responseCookie(t, verifyResp, mfaChallengeCookie)
	if clearedMFA.Value != "" || clearedMFA.MaxAge != -1 || clearedMFA.Path != "/api/v1/auth/mfa" {
		t.Fatalf("rag_mfa_challenge was not cleared on verify success: %+v", clearedMFA)
	}
	if meAfter := authRequest(t, router, http.MethodGet, "/api/v1/me", "", newSessionCookie); meAfter.Code != http.StatusOK {
		t.Fatalf("/me after OIDC MFA verify = %d, want 200", meAfter.Code)
	}

	// 4. Exhausting 5 wrong codes clears rag_mfa_challenge on the 5th failure (leaving it intact for retries 1..4).
	cbExhaust := runOIDCCallback("", "")
	exhaustCookie := responseCookie(t, cbExhaust, mfaChallengeCookie)
	for attempt := 1; attempt <= 5; attempt++ {
		rec := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify", `{"code":"000000"}`, exhaustCookie)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("exhaust attempt %d = %d, want 401", attempt, rec.Code)
		}
		if attempt < 5 {
			for _, c := range rec.Result().Cookies() {
				if c.Name == mfaChallengeCookie && c.MaxAge == -1 {
					t.Fatalf("attempt %d prematurely cleared rag_mfa_challenge cookie", attempt)
				}
			}
		} else {
			cleared := responseCookie(t, rec, mfaChallengeCookie)
			if cleared.Value != "" || cleared.MaxAge != -1 || cleared.Path != "/api/v1/auth/mfa" {
				t.Fatalf("5th failure must clear rag_mfa_challenge cookie, got %+v", cleared)
			}
		}
	}

	// 5. Expired challenge cookie is cleared immediately on verify attempt.
	cbExpired := runOIDCCallback("", "")
	expiredCookie := responseCookie(t, cbExpired, mfaChallengeCookie)
	now = now.Add(10 * time.Minute)
	expResp := authRequest(t, router, http.MethodPost, "/api/v1/auth/mfa/verify", `{"code":"123456"}`, expiredCookie)
	if expResp.Code != http.StatusUnauthorized {
		t.Fatalf("expired cookie verify = %d, want 401", expResp.Code)
	}
	clearedExp := responseCookie(t, expResp, mfaChallengeCookie)
	if clearedExp.Value != "" || clearedExp.MaxAge != -1 || clearedExp.Path != "/api/v1/auth/mfa" {
		t.Fatalf("expired challenge must clear rag_mfa_challenge cookie, got %+v", clearedExp)
	}
}

func TestMFASetupRateLimitNoStoreHeadersAndRotationReportView(t *testing.T) {
	_, _, db := newTenantHTTPTest(t)
	if err := db.AutoMigrate(&models.AuthSession{}, &models.KnowledgeBaseMember{}, &models.SCIMUser{}, &models.AuthorizationRevision{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := identity.BootstrapLocalAdmin(t.Context(), db, identity.BootstrapLocalAdminInput{
		TenantID: "tenant-setup-rl", TenantName: "Setup RL Org",
		Email: "setup-rl@local.test", Password: "InitPassword#2026!",
	}); err != nil {
		t.Fatalf("BootstrapLocalAdmin: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	identities, err := identity.NewService(db, identity.AuthOptions{
		SigningKeys: []string{"test:secret-key-32-chars-minimum-123456"}, ActiveKeyID: "test", SessionTTLSeconds: 3600,
		APIKeyPepper: "test-pepper",
		LocalAdmin:   identity.LocalAdminOptions{Enabled: true, RateLimitPerMinute: 2, PasswordMinLength: 12},
	})
	if err != nil {
		t.Fatalf("identity service: %v", err)
	}
	identities.SetClock(func() time.Time { return now })
	cfg := config.Config{
		AppEnv: "test",
		Auth: config.AuthConfig{
			CookieName: "rag_session",
			LocalAdmin: config.LocalAdminConfig{Enabled: true, RateLimitPerMinute: 2, PasswordMinLength: 12},
		},
	}
	router := gin.New()
	RegisterAuthRoutes(router, cfg, AuthDeps{Identity: identities}, MiddlewareDeps{Identity: identities, Limiter: ratelimit.New(600)}, slog.Default())

	loginRes, err := identities.LoginLocal(t.Context(), "setup-rl@local.test", "InitPassword#2026!", "", "ua", "10.0.0.1")
	if err != nil {
		t.Fatalf("LoginLocal: %v", err)
	}
	rotated, err := identities.ChangeLocalPassword(t.Context(), loginRes.Principal, "InitPassword#2026!", "RotatedStrong#2026!", "ua", "10.0.0.1")
	if err != nil {
		t.Fatalf("ChangeLocalPassword: %v", err)
	}

	// 2 setup calls from distinct IPs succeed with Cache-Control: no-store; 3rd hits per-user rate limit (429).
	var lastSecret string
	for i, ip := range []string{"198.51.100.11:1234", "198.51.100.12:1234", "198.51.100.13:1234"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/mfa/setup", nil)
		req.Header.Set("Authorization", "Bearer "+rotated.Token)
		req.RemoteAddr = ip
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("mfa/setup attempt %d Cache-Control = %q, want no-store", i+1, rec.Header().Get("Cache-Control"))
		}
		if i < 2 {
			if rec.Code != http.StatusOK {
				t.Fatalf("mfa/setup attempt %d = %d, want 200: %s", i+1, rec.Code, rec.Body.String())
			}
			var body httpapi.MFASetupResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			lastSecret = body.Secret
		} else {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("3rd mfa/setup (same user, fresh IP) = %d Retry-After=%q, want 429", rec.Code, rec.Header().Get("Retry-After"))
			}
		}
	}

	// Confirm and regenerate both set Cache-Control: no-store.
	confirmRec := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/auth/mfa/confirm",
		fmt.Sprintf(`{"code":%q}`, testGenerateTOTP(t, lastSecret, now)), rotated.Token)
	if confirmRec.Code != http.StatusOK || confirmRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mfa/confirm = %d Cache-Control=%q: %s", confirmRec.Code, confirmRec.Header().Get("Cache-Control"), confirmRec.Body.String())
	}
	now = now.Add(30 * time.Second)
	regenRec := authRequestWithBearer(t, router, http.MethodPost, "/api/v1/auth/mfa/recovery-codes/regenerate",
		fmt.Sprintf(`{"code":%q}`, testGenerateTOTP(t, lastSecret, now)), rotated.Token)
	if regenRec.Code != http.StatusOK || regenRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mfa/recovery-codes/regenerate = %d Cache-Control=%q: %s", regenRec.Code, regenRec.Header().Get("Cache-Control"), regenRec.Body.String())
	}

	// Verify views.KMSRotationReport exposes RotatedMFASecrets as rotatedMfaSecrets.
	view := views.KMSRotationReport(compliance.RotationReport{
		Provider: "local", KeyID: "k2", RotatedConnectors: 1, RotatedProviders: 2, RotatedMFASecrets: 3, SkippedAlreadyFresh: 4, CompletedAt: now,
	})
	rawJSON, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal KMSRotationReport view: %v", err)
	}
	if view.RotatedMFASecrets != 3 || !strings.Contains(string(rawJSON), `"rotatedMfaSecrets":3`) {
		t.Fatalf("KMSRotationReport view missing rotatedMfaSecrets: %+v json=%s", view, string(rawJSON))
	}
}
