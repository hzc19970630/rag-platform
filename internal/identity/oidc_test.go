package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// oidcTestProvider is a wire-level OpenID provider: discovery, JWKS and token
// endpoints over real HTTP with RS256 signatures, so the client is exercised
// the same way it meets a hosted identity provider.
type oidcTestProvider struct {
	server      *httptest.Server
	key         *rsa.PrivateKey
	kid         string
	clientID    string
	nonce       string
	issuer      string
	extraClaims map[string]any
}

func newOIDCTestProvider(t *testing.T, clientID string) *oidcTestProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	provider := &oidcTestProvider{key: key, kid: "test-key", clientID: clientID}
	provider.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(writer).Encode(map[string]string{
				"issuer": provider.server.URL, "authorization_endpoint": provider.server.URL + "/authorize",
				"token_endpoint": provider.server.URL + "/token", "jwks_uri": provider.server.URL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(writer).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": provider.kid, "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			if err := request.ParseForm(); err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}
			if request.Form.Get("code") != "valid-code" || request.Form.Get("code_verifier") != "valid-verifier" {
				writer.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(writer).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			idToken, err := provider.signToken(provider.claims())
			if err != nil {
				http.Error(writer, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(writer).Encode(map[string]string{"id_token": idToken, "access_token": "access", "token_type": "Bearer"})
		default:
			http.NotFound(writer, request)
		}
	}))
	provider.issuer = provider.server.URL
	t.Cleanup(provider.server.Close)
	return provider
}

func (p *oidcTestProvider) claims() map[string]any {
	claims := map[string]any{
		"iss": p.issuer, "aud": p.clientID, "sub": "user-42",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"nonce": p.nonce, "email": "user@example.com", "email_verified": true,
		"name": "Test User", "tenant_id": "tenant-42",
	}
	for k, v := range p.extraClaims {
		claims[k] = v
	}
	return claims
}

func (p *oidcTestProvider) signToken(claims map[string]any) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": p.kid})
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func (p *oidcTestProvider) client(t *testing.T) *OIDCClient {
	t.Helper()
	return NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: p.server.URL, ClientID: p.clientID, ClientSecret: "secret",
		RedirectURL: "http://localhost/callback", Scopes: []string{"openid", "email", "profile"},
		TenantClaim: "tenant_id", EmailClaim: "email", NameClaim: "name",
	})
}

func TestOIDCAuthorizationURLUsesPKCEStateAndNonce(t *testing.T) {
	provider := newOIDCTestProvider(t, "client-1")
	authorizationURL, err := provider.client(t).AuthorizationURL(context.Background(), "state-1", "nonce-1", "verifier-1")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	query := parsed.Query()
	challenge := sha256.Sum256([]byte("verifier-1"))
	if query.Get("state") != "state-1" || query.Get("nonce") != "nonce-1" {
		t.Fatalf("state/nonce missing from authorization URL: %s", authorizationURL)
	}
	if query.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challenge[:]) || query.Get("code_challenge_method") != "S256" {
		t.Fatalf("PKCE challenge missing from authorization URL: %s", authorizationURL)
	}
	if query.Get("client_id") != "client-1" || query.Get("response_type") != "code" || query.Get("scope") != "openid email profile" {
		t.Fatalf("authorization parameters incomplete: %s", authorizationURL)
	}
}

func TestOIDCExchangeVerifiesSignedIdentity(t *testing.T) {
	provider := newOIDCTestProvider(t, "client-1")
	provider.nonce = "nonce-1"
	identity, err := provider.client(t).Exchange(context.Background(), "valid-code", "valid-verifier", "nonce-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if identity.Subject != "user-42" || identity.Email != "user@example.com" || !identity.EmailVerified || identity.TenantID != "tenant-42" || identity.Name != "Test User" {
		t.Fatalf("identity claims not mapped: %+v", identity)
	}
	if identity.Issuer != provider.issuer {
		t.Fatalf("issuer = %q, want %q", identity.Issuer, provider.issuer)
	}
}

func TestOIDCExchangeRejectsInvalidResponses(t *testing.T) {
	provider := newOIDCTestProvider(t, "client-1")
	client := provider.client(t)
	if _, err := client.Exchange(context.Background(), "wrong-code", "valid-verifier", "nonce-1"); err == nil {
		t.Fatal("a rejected authorization code must fail the exchange")
	}

	provider.nonce = "nonce-1"
	if _, err := client.Exchange(context.Background(), "valid-code", "valid-verifier", "different-nonce"); err == nil {
		t.Fatal("a mismatched nonce must be rejected")
	}
	if _, err := client.Exchange(context.Background(), "valid-code", "valid-verifier", ""); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("an empty expected nonce must be rejected, got %v", err)
	}
}

func TestOIDCRejectsUnsignedClaims(t *testing.T) {
	provider := newOIDCTestProvider(t, "client-1")
	provider.nonce = "nonce-1"
	client := provider.client(t)
	if _, err := client.Exchange(context.Background(), "valid-code", "valid-verifier", "nonce-1"); err != nil {
		t.Fatalf("setup exchange: %v", err)
	}

	claims := provider.claims()
	claims["tenant_id"] = "attacker-tenant"
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": provider.kid})
	payload, _ := json.Marshal(claims)
	forged := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString([]byte("forged"))
	if _, err := client.verifyIDToken(context.Background(), forged, "nonce-1"); err == nil {
		t.Fatal("a forged signature must be rejected")
	}

	wrongIssuer := provider.claims()
	wrongIssuer["iss"] = "https://evil.example.com"
	token, err := provider.signToken(wrongIssuer)
	if err != nil {
		t.Fatalf("sign wrong issuer: %v", err)
	}
	if _, err := client.verifyIDToken(context.Background(), token, "nonce-1"); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("an issuer mismatch must be rejected, got %v", err)
	}

	wrongAudience := provider.claims()
	wrongAudience["aud"] = "other-client"
	token, err = provider.signToken(wrongAudience)
	if err != nil {
		t.Fatalf("sign wrong audience: %v", err)
	}
	if _, err := client.verifyIDToken(context.Background(), token, "nonce-1"); err == nil || !strings.Contains(err.Error(), "audience") {
		t.Fatalf("an audience mismatch must be rejected, got %v", err)
	}

	expired := provider.claims()
	expired["exp"] = time.Now().Add(-time.Minute).Unix()
	token, err = provider.signToken(expired)
	if err != nil {
		t.Fatalf("sign expired: %v", err)
	}
	if _, err := client.verifyIDToken(context.Background(), token, "nonce-1"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("an expired token must be rejected, got %v", err)
	}

	// Empty expectedNonce must fail closed even on an otherwise valid signed id_token.
	validToken, err := provider.signToken(provider.claims())
	if err != nil {
		t.Fatalf("sign valid: %v", err)
	}
	if _, err := client.verifyIDToken(context.Background(), validToken, ""); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("empty expectedNonce must be rejected by verifyIDToken, got %v", err)
	}
	// Missing nonce claim in id_token must fail closed.
	missingNonce := provider.claims()
	delete(missingNonce, "nonce")
	noNonceToken, err := provider.signToken(missingNonce)
	if err != nil {
		t.Fatalf("sign missing nonce: %v", err)
	}
	if _, err := client.verifyIDToken(context.Background(), noNonceToken, "nonce-1"); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("missing id_token nonce claim must be rejected, got %v", err)
	}
}

func TestOIDCDiscoveryIssuerMismatchFailsClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]string{
			"issuer": "https://attacker.example.com", "authorization_endpoint": "https://attacker.example.com/authorize",
			"token_endpoint": "https://attacker.example.com/token", "jwks_uri": "https://attacker.example.com/jwks",
		})
	}))
	defer server.Close()
	client := NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: server.URL, ClientID: "client-1",
		RedirectURL: "http://localhost/callback", Scopes: []string{"openid"},
	})
	if _, err := client.loadDiscovery(context.Background()); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("discovery must reject an issuer that differs from configuration, got %v", err)
	}
}

func TestOIDCExtractsAndMapsStandardIdPClaims(t *testing.T) {
	provider := newOIDCTestProvider(t, "client-1")
	provider.nonce = "nonce-1"

	// Cover Okta `groups`, Azure AD/Entra `roles`, Keycloak nested
	// `realm_access.roles` + `resource_access.<client>.roles`, and literal dots.
	provider.extraClaims = map[string]any{
		"groups": []any{"  ", 42, "rag-viewers", "Engineering"},
		"roles":  "App.Member",
		"realm_access": map[string]any{
			"roles": []any{"rag-admins"},
		},
		"resource_access": map[string]any{
			"client-1": map[string]any{
				"roles": []any{"rag-owners"},
			},
		},
		"https://example.com/claims/groups": []any{"custom-owner"},
	}

	client := NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: provider.server.URL, ClientID: "client-1", ClientSecret: "secret",
		RedirectURL: "http://localhost/callback", Scopes: []string{"openid", "email", "profile"},
		TenantClaim: "tenant_id", EmailClaim: "email", NameClaim: "name",
		GroupClaims: []string{
			"groups", "roles", "realm_access.roles", "resource_access.client-1.roles",
			"https://example.com/claims/groups",
		},
		GroupRoleMap: "rag-viewers=viewer;app.member=member;RAG-ADMINS=admin",
		DefaultRole:  "viewer",
	})
	identity, err := client.Exchange(context.Background(), "valid-code", "valid-verifier", "nonce-1")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(identity.Groups) != 6 {
		t.Fatalf("extracted groups = %#v", identity.Groups)
	}
	role, ok := client.RoleForGroups(identity.Groups)
	if !ok || role != "admin" {
		t.Fatalf("RoleForGroups = (%q, %v), want (admin, true)", role, ok)
	}

	// Missing/unknown groups fall back to DefaultRole when configured, and fail
	// closed when DefaultRole is empty.
	if fallback, ok := client.RoleForGroups([]string{"marketing"}); !ok || fallback != "viewer" {
		t.Fatalf("RoleForGroups unknown with default = (%q, %v), want (viewer, true)", fallback, ok)
	}
	strict := NewOIDCClient(OIDCOptions{
		Enabled:      true,
		GroupRoleMap: "rag-admins=admin",
	})
	if role, ok := strict.RoleForGroups(nil); ok || role != "" {
		t.Fatalf("RoleForGroups missing without default = (%q, %v), want (\"\", false)", role, ok)
	}
	if role, ok := strict.RoleForGroups([]string{"unknown"}); ok || role != "" {
		t.Fatalf("RoleForGroups unknown without default = (%q, %v), want (\"\", false)", role, ok)
	}
}

func TestOIDCDiscoveryDoesNotHoldLockAcrossIOAndCoalescesConcurrentCallers(t *testing.T) {
	var discoveryHits atomic.Int32
	inHandler := make(chan struct{})
	release := make(chan struct{})
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			if discoveryHits.Add(1) == 1 {
				close(inHandler)
				<-release
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":                 server.URL,
				"authorization_endpoint": server.URL + "/authorize",
				"token_endpoint":         server.URL + "/token",
				"jwks_uri":               server.URL + "/jwks",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: server.URL, ClientID: "client-1", RedirectURL: "http://localhost/callback",
	})

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.loadDiscovery(context.Background())
			errs <- err
		}()
	}

	// Wait until discovery HTTP I/O is actively blocked in flight.
	<-inHandler

	// Verify c.mu is NOT held across network I/O by acquiring it immediately.
	lockAcquired := make(chan struct{})
	go func() {
		client.mu.Lock()
		client.mu.Unlock()
		close(lockAcquired)
	}()
	select {
	case <-lockAcquired:
	case <-time.After(500 * time.Millisecond):
		close(release)
		t.Fatal("OIDCClient.mu was held across discovery HTTP I/O")
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent loadDiscovery err: %v", err)
		}
	}
	if got := discoveryHits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced discovery HTTP call, got %d", got)
	}
}

func TestOIDCJWKSCooldownAndKeyUseAndRSAMinBitValidation(t *testing.T) {
	goodKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate 2048-bit key: %v", err)
	}
	weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate 1024-bit key: %v", err)
	}
	encKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate enc key: %v", err)
	}

	var jwksHits atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":                 server.URL,
				"authorization_endpoint": server.URL + "/authorize",
				"token_endpoint":         server.URL + "/token",
				"jwks_uri":               server.URL + "/jwks",
			})
		case "/jwks":
			jwksHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
				{
					"kty": "RSA", "kid": "weak-1024", "alg": "RS256", "use": "sig",
					"n": base64.RawURLEncoding.EncodeToString(weakKey.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(weakKey.E)).Bytes()),
				},
				{
					"kty": "RSA", "kid": "enc-only", "alg": "RS256", "use": "enc",
					"n": base64.RawURLEncoding.EncodeToString(encKey.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(encKey.E)).Bytes()),
				},
				{
					"kty": "RSA", "kid": "good-2048", "alg": "RS256", "use": "sig",
					"n": base64.RawURLEncoding.EncodeToString(goodKey.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(goodKey.E)).Bytes()),
				},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	client := NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: server.URL, ClientID: "client-1", RedirectURL: "http://localhost/callback",
	})
	client.now = func() time.Time { return now }
	client.jwksCooldown = 30 * time.Second

	// Valid 2048-bit sig key loads cleanly on first JWKS fetch.
	if _, err := client.signingKey(context.Background(), "good-2048"); err != nil {
		t.Fatalf("good-2048 signingKey: %v", err)
	}
	if jwksHits.Load() != 1 {
		t.Fatalf("expected 1 JWKS fetch, got %d", jwksHits.Load())
	}

	// Weak 1024-bit key and use="enc" key must be ignored/rejected.
	if _, err := client.signingKey(context.Background(), "weak-1024"); err == nil {
		t.Fatal("expected 1024-bit RSA key to be rejected")
	}
	if _, err := client.signingKey(context.Background(), "enc-only"); err == nil {
		t.Fatal("expected use=enc key to be rejected")
	}

	// Unknown kid flood within cooldown must NOT trigger extra JWKS fetches.
	for i := 0; i < 10; i++ {
		if _, err := client.signingKey(context.Background(), "unknown-kid-flood"); err == nil {
			t.Fatal("expected unknown kid to fail")
		}
	}
	if got := jwksHits.Load(); got != 1 {
		t.Fatalf("JWKS refresh amplification: expected 1 fetch during cooldown, got %d", got)
	}

	// After cooldown elapses, an unknown kid triggers one new refresh.
	now = now.Add(31 * time.Second)
	_, _ = client.signingKey(context.Background(), "still-unknown")
	if got := jwksHits.Load(); got != 2 {
		t.Fatalf("expected JWKS refresh after cooldown elapsed, got %d hits", got)
	}
}

func TestOIDCInflightLeaderCancellationDoesNotPoisonFollowers(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	discInFlight := make(chan struct{})
	discRelease := make(chan struct{})
	jwksInFlight := make(chan struct{})
	jwksRelease := make(chan struct{})
	var discHits, jwksHits atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if discHits.Add(1) == 1 {
				close(discInFlight)
				<-discRelease
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":                 server.URL,
				"authorization_endpoint": server.URL + "/authorize",
				"token_endpoint":         server.URL + "/token",
				"jwks_uri":               server.URL + "/jwks",
			})
		case "/jwks":
			if jwksHits.Add(1) == 1 {
				close(jwksInFlight)
				<-jwksRelease
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewOIDCClient(OIDCOptions{
		Enabled: true, Issuer: server.URL, ClientID: "client-1", RedirectURL: "http://localhost/callback",
	})

	// 1. Leader cancels while discovery is in flight; follower with healthy ctx must still succeed!
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := client.loadDiscovery(leaderCtx)
		leaderErrCh <- err
	}()
	<-discInFlight

	followerErrCh := make(chan error, 1)
	go func() {
		_, err := client.loadDiscovery(context.Background())
		followerErrCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancelLeader()
	if err := <-leaderErrCh; err == nil {
		t.Fatal("expected cancelled leader loadDiscovery to return error")
	}
	close(discRelease)
	if err := <-followerErrCh; err != nil {
		t.Fatalf("coalesced discovery follower poisoned by leader cancel: %v", err)
	}
	if got := discHits.Load(); got != 1 {
		t.Fatalf("expected 1 discovery fetch despite leader cancel, got %d", got)
	}

	// 2. Leader cancels while JWKS refresh is in flight; follower with healthy ctx must still obtain key!
	leaderJWKSCtx, cancelJWKSLeader := context.WithCancel(context.Background())
	jwksLeaderErrCh := make(chan error, 1)
	go func() {
		_, err := client.signingKey(leaderJWKSCtx, "k1")
		jwksLeaderErrCh <- err
	}()
	<-jwksInFlight

	jwksFollowerErrCh := make(chan error, 1)
	go func() {
		_, err := client.signingKey(context.Background(), "k1")
		jwksFollowerErrCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancelJWKSLeader()
	if err := <-jwksLeaderErrCh; err == nil {
		t.Fatal("expected cancelled leader signingKey to return error")
	}
	close(jwksRelease)
	if err := <-jwksFollowerErrCh; err != nil {
		t.Fatalf("coalesced JWKS follower poisoned by leader cancel: %v", err)
	}
	if got := jwksHits.Load(); got != 1 {
		t.Fatalf("expected 1 JWKS fetch despite leader cancel, got %d", got)
	}
}
