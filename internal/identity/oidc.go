package identity

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

var defaultOIDCGroupClaims = []string{"groups", "roles", "realm_access.roles"}

const (
	defaultOIDCHTTPTimeout           = 15 * time.Second
	defaultJWKSRefreshCooldown       = 30 * time.Second
	oidcClockSkewSeconds       int64 = 30
	minOIDCRSAModulusBits            = 2048
)

type oidcDiscoveryFlight struct {
	done      chan struct{}
	discovery oidcDiscovery
	err       error
}

type oidcJWKSFlight struct {
	done chan struct{}
	err  error
}

// OIDCClient is a discovery-based OpenID Connect client. It deliberately
// supports the standard authorization-code flow with PKCE and RS256 ID tokens,
// so any compliant provider works without a provider-specific adapter.
type OIDCClient struct {
	cfg         OIDCOptions
	client      *http.Client
	roleByGroup map[string]string

	mu              sync.Mutex
	guardedClient   *http.Client
	guardedWith     *egress.Guard
	discovery       *oidcDiscovery
	discoveryFlight *oidcDiscoveryFlight
	keys            map[string]*rsa.PublicKey
	unnamedKeys     []*rsa.PublicKey
	jwksFlight      *oidcJWKSFlight
	lastJWKSRefresh time.Time
	jwksCooldown    time.Duration
	now             func() time.Time
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type OIDCIdentity struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	TenantID      string
	Groups        []string
}

type oidcTokenResponse struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

type jwksDocument struct {
	Keys []struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

func NewOIDCClient(cfg OIDCOptions) *OIDCClient {
	return &OIDCClient{
		cfg:          cfg,
		roleByGroup:  parseGroupRoleMapWith(cfg.GroupRoleMap, normalizeOIDCGroup),
		keys:         map[string]*rsa.PublicKey{},
		jwksCooldown: defaultJWKSRefreshCooldown,
		now:          time.Now,
	}
}

func (c *OIDCClient) httpClient() *http.Client {
	if c == nil {
		return &http.Client{Timeout: defaultOIDCHTTPTimeout}
	}
	if c.client != nil {
		return c.client
	}
	guard := egress.DefaultGuard()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.guardedClient == nil || c.guardedWith != guard {
		c.guardedWith = guard
		if guard != nil {
			c.guardedClient = guard.HTTPClient(defaultOIDCHTTPTimeout)
		} else {
			c.guardedClient = &http.Client{Timeout: defaultOIDCHTTPTimeout}
		}
	}
	return c.guardedClient
}

func (c *OIDCClient) currentTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *OIDCClient) jwksRefreshCooldown() time.Duration {
	if c != nil && c.jwksCooldown > 0 {
		return c.jwksCooldown
	}
	return defaultJWKSRefreshCooldown
}

func (c *OIDCClient) Enabled() bool { return c != nil && c.cfg.Enabled }

// HasGroupRoleMap reports whether OIDC logins are governed by group/role claim
// mapping rules rather than static manual tenant memberships.
func (c *OIDCClient) HasGroupRoleMap() bool {
	return c != nil && len(c.roleByGroup) > 0
}

// RoleForGroups maps OIDC group/role claims to the highest-privilege tenant
// role, falling back to OIDC_DEFAULT_ROLE when configured.
func (c *OIDCClient) RoleForGroups(groups []string) (string, bool) {
	if c == nil {
		return "", false
	}
	return resolveMappedRole(groups, c.roleByGroup, c.cfg.DefaultRole, func(group string) []string {
		key := normalizeOIDCGroup(group)
		if key == "" {
			return nil
		}
		return []string{key}
	})
}

func (c *OIDCClient) AuthorizationURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	discovery, err := c.loadDiscovery(ctx)
	if err != nil {
		return "", err
	}
	challenge := sha256.Sum256([]byte(verifier))
	values := url.Values{}
	values.Set("client_id", c.cfg.ClientID)
	values.Set("response_type", "code")
	values.Set("redirect_uri", c.cfg.RedirectURL)
	values.Set("scope", strings.Join(c.cfg.Scopes, " "))
	values.Set("state", state)
	values.Set("nonce", nonce)
	values.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	values.Set("code_challenge_method", "S256")
	separator := "?"
	if strings.Contains(discovery.AuthorizationEndpoint, "?") {
		separator = "&"
	}
	return discovery.AuthorizationEndpoint + separator + values.Encode(), nil
}

func (c *OIDCClient) Exchange(ctx context.Context, code, verifier, nonce string) (OIDCIdentity, error) {
	if strings.TrimSpace(nonce) == "" {
		return OIDCIdentity{}, fmt.Errorf("oidc nonce is required")
	}
	discovery, err := c.loadDiscovery(ctx)
	if err != nil {
		return OIDCIdentity{}, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.cfg.RedirectURL)
	form.Set("client_id", c.cfg.ClientID)
	form.Set("code_verifier", verifier)
	if c.cfg.ClientSecret != "" {
		form.Set("client_secret", c.cfg.ClientSecret)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return OIDCIdentity{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := c.httpClient().Do(request)
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("oidc token exchange: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("read oidc token response: %w", err)
	}
	var token oidcTokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return OIDCIdentity{}, fmt.Errorf("decode oidc token response: %w", err)
	}
	if response.StatusCode != http.StatusOK || token.Error != "" {
		return OIDCIdentity{}, fmt.Errorf("oidc token exchange failed: %s %s", token.Error, token.Description)
	}
	if token.IDToken == "" {
		return OIDCIdentity{}, fmt.Errorf("oidc token response did not include an id_token")
	}
	return c.verifyIDToken(ctx, token.IDToken, nonce)
}

func (c *OIDCClient) verifyIDToken(ctx context.Context, raw, expectedNonce string) (OIDCIdentity, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token header")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token header")
	}
	if header.Alg != "RS256" {
		return OIDCIdentity{}, fmt.Errorf("unsupported id_token algorithm %q", header.Alg)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := c.verifyIDTokenSignature(ctx, header.Kid, digest[:], signature); err != nil {
		return OIDCIdentity{}, err
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token payload")
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return OIDCIdentity{}, fmt.Errorf("malformed id_token payload")
	}
	issuer, _ := claims["iss"].(string)
	if strings.TrimSuffix(issuer, "/") != strings.TrimSuffix(c.cfg.Issuer, "/") {
		return OIDCIdentity{}, fmt.Errorf("id_token issuer mismatch")
	}
	if !audienceContains(claims["aud"], c.cfg.ClientID) {
		return OIDCIdentity{}, fmt.Errorf("id_token audience mismatch")
	}
	// Per OIDC Core §3.1.3.7 rules 4-5: require azp when multiple audiences are
	// present, and whenever azp is present require it to equal client_id.
	if rawAZP, hasAZP := claims["azp"]; hasAZP {
		azp, ok := rawAZP.(string)
		if !ok || azp != c.cfg.ClientID {
			return OIDCIdentity{}, fmt.Errorf("id_token azp mismatch")
		}
	} else if hasMultipleAudiences(claims["aud"]) {
		return OIDCIdentity{}, fmt.Errorf("id_token with multiple audiences requires azp")
	}
	nowUnix := c.currentTime().Unix()
	if expires, ok := numericClaim(claims["exp"]); !ok || nowUnix >= expires+oidcClockSkewSeconds {
		return OIDCIdentity{}, fmt.Errorf("id_token expired")
	}
	if rawNBF, hasNBF := claims["nbf"]; hasNBF {
		notBefore, ok := numericClaim(rawNBF)
		if !ok {
			return OIDCIdentity{}, fmt.Errorf("id_token nbf claim is invalid")
		}
		if nowUnix+oidcClockSkewSeconds < notBefore {
			return OIDCIdentity{}, fmt.Errorf("id_token not yet valid")
		}
	}
	expectedNonce = strings.TrimSpace(expectedNonce)
	if expectedNonce == "" {
		return OIDCIdentity{}, fmt.Errorf("id_token nonce is required")
	}
	nonce, _ := claims["nonce"].(string)
	if subtle.ConstantTimeCompare([]byte(nonce), []byte(expectedNonce)) != 1 {
		return OIDCIdentity{}, fmt.Errorf("id_token nonce mismatch")
	}
	subject, _ := claims["sub"].(string)
	if strings.TrimSpace(subject) == "" {
		return OIDCIdentity{}, fmt.Errorf("id_token is missing sub")
	}
	identity := OIDCIdentity{
		Issuer:   strings.TrimSuffix(issuer, "/"),
		Subject:  subject,
		Email:    stringClaim(claims, c.cfg.EmailClaim),
		Name:     stringClaim(claims, c.cfg.NameClaim),
		TenantID: stringClaim(claims, c.cfg.TenantClaim),
		Groups:   extractGroupClaims(claims, c.groupClaims()),
	}
	if identity.Email == "" {
		identity.Email = stringClaim(claims, "email")
	}
	if identity.Name == "" {
		identity.Name = stringClaim(claims, "name")
	}
	switch value := claims["email_verified"].(type) {
	case bool:
		identity.EmailVerified = value
	case string:
		identity.EmailVerified = strings.EqualFold(value, "true")
	}
	return identity, nil
}

func (c *OIDCClient) flightTimeout() time.Duration {
	if c != nil && c.client != nil && c.client.Timeout > 0 {
		return c.client.Timeout
	}
	return defaultOIDCHTTPTimeout
}

func (c *OIDCClient) loadDiscovery(ctx context.Context) (oidcDiscovery, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.discovery != nil {
		d := *c.discovery
		c.mu.Unlock()
		return d, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return oidcDiscovery{}, err
	}
	flight := c.discoveryFlight
	if flight == nil {
		flight = &oidcDiscoveryFlight{done: make(chan struct{})}
		c.discoveryFlight = flight
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.flightTimeout())
		go func(f *oidcDiscoveryFlight) {
			defer cancel()
			var (
				discovery oidcDiscovery
				err       error
			)
			defer func() {
				if r := recover(); r != nil && err == nil {
					err = fmt.Errorf("oidc discovery panic: %v", r)
				}
				c.mu.Lock()
				if err == nil && discovery.AuthorizationEndpoint != "" {
					dCopy := discovery
					c.discovery = &dCopy
				}
				if c.discoveryFlight == f {
					c.discoveryFlight = nil
				}
				c.mu.Unlock()
				f.discovery = discovery
				f.err = err
				close(f.done)
			}()
			discovery, err = c.fetchDiscovery(fetchCtx)
		}(flight)
	}
	c.mu.Unlock()

	select {
	case <-flight.done:
		return flight.discovery, flight.err
	case <-ctx.Done():
		return oidcDiscovery{}, ctx.Err()
	}
}

func (c *OIDCClient) fetchDiscovery(ctx context.Context) (oidcDiscovery, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.cfg.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return oidcDiscovery{}, err
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery returned status %d", response.StatusCode)
	}
	var discovery oidcDiscovery
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&discovery); err != nil {
		return oidcDiscovery{}, fmt.Errorf("decode oidc discovery: %w", err)
	}
	if discovery.AuthorizationEndpoint == "" || discovery.TokenEndpoint == "" || discovery.JWKSURI == "" {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery document is incomplete")
	}
	if discovery.Issuer != "" && strings.TrimSuffix(discovery.Issuer, "/") != strings.TrimSuffix(c.cfg.Issuer, "/") {
		return oidcDiscovery{}, fmt.Errorf("oidc discovery issuer mismatch")
	}
	return discovery, nil
}

func (c *OIDCClient) verifyIDTokenSignature(ctx context.Context, rawKid string, digest, signature []byte) error {
	kid := strings.TrimSpace(rawKid)
	if kid != "" {
		key, err := c.signingKey(ctx, kid)
		if err != nil {
			return err
		}
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
			return fmt.Errorf("invalid id_token signature")
		}
		return nil
	}
	candidates, refreshed, err := c.unnamedCandidateKeys(ctx, false)
	if err != nil {
		return err
	}
	for _, key := range candidates {
		if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature) == nil {
			return nil
		}
	}
	if !refreshed {
		candidates, _, err = c.unnamedCandidateKeys(ctx, true)
		if err == nil {
			for _, key := range candidates {
				if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature) == nil {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("invalid id_token signature")
}

func (c *OIDCClient) unnamedCandidateKeys(ctx context.Context, forceRefresh bool) ([]*rsa.PublicKey, bool, error) {
	c.mu.Lock()
	hasKeys := len(c.keys) > 0 || len(c.unnamedKeys) > 0
	lastRefresh := c.lastJWKSRefresh
	candidates := c.copyUnnamedCandidatesLocked()
	c.mu.Unlock()

	if !forceRefresh && len(candidates) > 0 {
		return candidates, false, nil
	}
	if hasKeys && !lastRefresh.IsZero() && c.currentTime().Sub(lastRefresh) < c.jwksRefreshCooldown() {
		if len(candidates) == 0 {
			return nil, false, fmt.Errorf("id_token signing key %q not found", "")
		}
		return candidates, false, nil
	}
	if err := c.refreshKeys(ctx); err != nil {
		return nil, false, err
	}
	c.mu.Lock()
	candidates = c.copyUnnamedCandidatesLocked()
	c.mu.Unlock()
	if len(candidates) == 0 {
		return nil, true, fmt.Errorf("id_token signing key %q not found", "")
	}
	return candidates, true, nil
}

func (c *OIDCClient) copyUnnamedCandidatesLocked() []*rsa.PublicKey {
	if len(c.unnamedKeys) > 0 {
		out := make([]*rsa.PublicKey, len(c.unnamedKeys))
		copy(out, c.unnamedKeys)
		return out
	}
	if len(c.keys) == 1 {
		for _, key := range c.keys {
			return []*rsa.PublicKey{key}
		}
	}
	return nil
}

func (c *OIDCClient) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	kid = strings.TrimSpace(kid)
	c.mu.Lock()
	key, ok := c.lookupKeyLocked(kid)
	lastRefresh := c.lastJWKSRefresh
	hasKeys := len(c.keys) > 0 || len(c.unnamedKeys) > 0
	c.mu.Unlock()
	if ok {
		return key, nil
	}
	if hasKeys && !lastRefresh.IsZero() && c.currentTime().Sub(lastRefresh) < c.jwksRefreshCooldown() {
		return nil, fmt.Errorf("id_token signing key %q not found", kid)
	}
	if err := c.refreshKeys(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key, ok = c.lookupKeyLocked(kid)
	if !ok {
		return nil, fmt.Errorf("id_token signing key %q not found", kid)
	}
	return key, nil
}

func (c *OIDCClient) lookupKeyLocked(kid string) (*rsa.PublicKey, bool) {
	if kid != "" {
		key, ok := c.keys[kid]
		return key, ok
	}
	if len(c.unnamedKeys) == 1 {
		return c.unnamedKeys[0], true
	}
	if len(c.unnamedKeys) == 0 && len(c.keys) == 1 {
		for _, key := range c.keys {
			return key, true
		}
	}
	return nil, false
}

func (c *OIDCClient) refreshKeys(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	flight := c.jwksFlight
	if flight == nil {
		flight = &oidcJWKSFlight{done: make(chan struct{})}
		c.jwksFlight = flight
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.flightTimeout())
		go func(f *oidcJWKSFlight) {
			defer cancel()
			var (
				keys        map[string]*rsa.PublicKey
				unnamedKeys []*rsa.PublicKey
				err         error
			)
			defer func() {
				if r := recover(); r != nil && err == nil {
					err = fmt.Errorf("oidc jwks panic: %v", r)
				}
				c.mu.Lock()
				// Only advance lastJWKSRefresh on a successful JWKS fetch so a
				// transient outage during key rotation does not lock out logins
				// for the entire refresh cooldown window.
				if err == nil && (len(keys) > 0 || len(unnamedKeys) > 0) {
					c.keys = keys
					c.unnamedKeys = unnamedKeys
					c.lastJWKSRefresh = c.currentTime()
				}
				if c.jwksFlight == f {
					c.jwksFlight = nil
				}
				c.mu.Unlock()
				f.err = err
				close(f.done)
			}()
			keys, unnamedKeys, err = c.fetchJWKS(fetchCtx)
		}(flight)
	}
	c.mu.Unlock()

	select {
	case <-flight.done:
		return flight.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *OIDCClient) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, []*rsa.PublicKey, error) {
	discovery, err := c.loadDiscovery(ctx)
	if err != nil {
		return nil, nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, discovery.JWKSURI, nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("oidc jwks: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("oidc jwks returned status %d", response.StatusCode)
	}
	var document jwksDocument
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&document); err != nil {
		return nil, nil, fmt.Errorf("decode oidc jwks: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(document.Keys))
	var unnamed []*rsa.PublicKey
	for _, item := range document.Keys {
		if item.Kty != "RSA" || item.N == "" || item.E == "" {
			continue
		}
		if use := strings.TrimSpace(item.Use); use != "" && use != "sig" {
			continue
		}
		if alg := strings.TrimSpace(item.Alg); alg != "" && alg != "RS256" {
			continue
		}
		modulus, err := base64.RawURLEncoding.DecodeString(item.N)
		if err != nil {
			continue
		}
		n := new(big.Int).SetBytes(modulus)
		if n.BitLen() < minOIDCRSAModulusBits {
			continue
		}
		exponentBytes, err := base64.RawURLEncoding.DecodeString(item.E)
		if err != nil || len(exponentBytes) == 0 || len(exponentBytes) > 4 {
			continue
		}
		exponent := 0
		for _, value := range exponentBytes {
			exponent = exponent<<8 + int(value)
		}
		if exponent < 3 || exponent%2 == 0 {
			continue
		}
		pub := &rsa.PublicKey{N: n, E: exponent}
		if kid := strings.TrimSpace(item.Kid); kid == "" {
			unnamed = append(unnamed, pub)
		} else {
			keys[kid] = pub
		}
	}
	if len(keys) == 0 && len(unnamed) == 0 {
		return nil, nil, fmt.Errorf("oidc jwks contains no RSA signing keys")
	}
	return keys, unnamed, nil
}

func audienceContains(value any, expected string) bool {
	switch current := value.(type) {
	case string:
		return current == expected
	case []any:
		for _, item := range current {
			if audience, ok := item.(string); ok && audience == expected {
				return true
			}
		}
	}
	return false
}

func hasMultipleAudiences(value any) bool {
	items, ok := value.([]any)
	return ok && len(items) > 1
}

func stringClaim(claims map[string]any, name string) string {
	if name == "" {
		return ""
	}
	value, _ := claims[name].(string)
	return strings.TrimSpace(value)
}

func numericClaim(value any) (int64, bool) {
	number, ok := value.(float64)
	if !ok {
		return 0, false
	}
	return int64(number), true
}

func (c *OIDCClient) groupClaims() []string {
	if len(c.cfg.GroupClaims) > 0 {
		return c.cfg.GroupClaims
	}
	return defaultOIDCGroupClaims
}

func normalizeOIDCGroup(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func extractGroupClaims(claims map[string]any, paths []string) []string {
	seen := map[string]struct{}{}
	var groups []string
	appendValue := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := normalizeOIDCGroup(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		groups = append(groups, trimmed)
	}
	for _, path := range paths {
		value, ok := lookupClaimPath(claims, strings.TrimSpace(path))
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case string:
			appendValue(typed)
		case []string:
			for _, item := range typed {
				appendValue(item)
			}
		case []any:
			for _, item := range typed {
				if text, ok := item.(string); ok {
					appendValue(text)
				}
			}
		}
	}
	return groups
}

func lookupClaimPath(claims map[string]any, path string) (any, bool) {
	if path == "" || claims == nil {
		return nil, false
	}
	if value, ok := claims[path]; ok {
		return value, true
	}
	current := any(claims)
	for _, segment := range strings.Split(path, ".") {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			return nil, false
		}
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := object[segment]
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}
