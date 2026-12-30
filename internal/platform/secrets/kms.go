package secrets

import (
	"bytes"
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

const (
	KMSProviderLocal = "local"
	KMSProviderVault = "vault"
	KMSProviderHTTP  = "http"
	KMSProviderSM2   = "sm2"

	envelopeV3Prefix        = "v3:"
	envelopeV3SM4Prefix     = "v3-sm4:"
	defaultDEKTTL           = 60 * time.Second
	defaultMetaForbiddenTTL = 5 * time.Minute
	maxDEKCacheSize         = 256
	maxKMSErrorBodyLen      = 256
)

// KeyManager wraps and unwraps 32-byte data encryption keys (DEKs) using an
// external Key Management Service (HashiCorp Vault Transit or a generic HTTP
// KMS proxy). Implementations must be safe for concurrent use.
type KeyManager interface {
	Provider() string
	KeyID() string
	WrapKey(ctx context.Context, dek []byte, aad []byte) (wrapped []byte, keyID string, err error)
	UnwrapKey(ctx context.Context, wrapped []byte, keyID string, aad []byte) (dek []byte, err error)
	Ready(ctx context.Context) error
}

// KMSOptions configures the optional external KeyManager for envelope
// encryption (v3 envelopes). When Provider is "" or "local", Cipher stays on
// the local keyring (v1/v2 envelopes).
type KMSOptions struct {
	Provider           string
	VaultAddr          string
	VaultToken         string
	VaultMount         string
	VaultKey           string
	VaultDerived       bool
	VaultAllowedKeys   []string
	HTTPEndpoint       string
	HTTPToken          string
	HTTPAllowedKeys    []string
	KeyID              string
	Timeout            time.Duration
	DEKCacheTTL        time.Duration
	HTTPClient         *http.Client
	SM2Signer          *cryptoagile.SM2Signer
	SM2PreviousSigners []*cryptoagile.SM2Signer
}

// NewKeyManager constructs a remote KeyManager from options. Provider "local"
// or empty returns (nil, nil), signalling local keyring mode.
func NewKeyManager(opts KMSOptions) (KeyManager, error) {
	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider == "" || provider == KMSProviderLocal {
		return nil, nil
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := cloneNoRedirectHTTPClient(opts.HTTPClient, timeout)
	switch provider {
	case KMSProviderVault:
		addr := strings.TrimRight(strings.TrimSpace(opts.VaultAddr), "/")
		token := strings.TrimSpace(opts.VaultToken)
		mount := strings.Trim(strings.TrimSpace(opts.VaultMount), "/")
		if mount == "" {
			mount = "transit"
		}
		key := strings.TrimSpace(opts.VaultKey)
		if key == "" {
			key = strings.TrimSpace(opts.KeyID)
		}
		if addr == "" || token == "" || key == "" {
			return nil, fmt.Errorf("vault kms requires KMS_VAULT_ADDR, KMS_VAULT_TOKEN and KMS_VAULT_KEY")
		}
		escapedMount, err := sanitizeVaultMountPath(mount)
		if err != nil {
			return nil, err
		}
		if !isValidVaultTransitKeyName(key) {
			return nil, fmt.Errorf("invalid vault transit key name %q", key)
		}
		mgr := &VaultTransitManager{
			addr:        addr,
			token:       token,
			mount:       escapedMount,
			key:         key,
			allowedKeys: map[string]struct{}{key: {}},
			client:      client,
		}
		if opts.VaultDerived {
			mgr.derived.Store(true)
			mgr.derivedKnown.Store(true)
		}
		for _, allowed := range opts.VaultAllowedKeys {
			trimmed := strings.TrimSpace(allowed)
			if trimmed == "" {
				continue
			}
			if !isValidVaultTransitKeyName(trimmed) {
				return nil, fmt.Errorf("invalid vault transit allowed key name %q", trimmed)
			}
			mgr.allowedKeys[trimmed] = struct{}{}
		}
		return mgr, nil
	case KMSProviderHTTP:
		endpoint := strings.TrimRight(strings.TrimSpace(opts.HTTPEndpoint), "/")
		keyID := strings.TrimSpace(opts.KeyID)
		if keyID == "" {
			keyID = "default"
		}
		if endpoint == "" {
			return nil, fmt.Errorf("http kms requires KMS_HTTP_ENDPOINT")
		}
		if !isValidHTTPKMSKeyID(keyID) {
			return nil, fmt.Errorf("invalid http kms key id %q", keyID)
		}
		mgr := &HTTPKMSManager{
			endpoint:    endpoint,
			token:       strings.TrimSpace(opts.HTTPToken),
			keyID:       keyID,
			allowedKeys: map[string]struct{}{keyID: {}},
			client:      client,
		}
		for _, allowed := range opts.HTTPAllowedKeys {
			trimmed := strings.TrimSpace(allowed)
			if trimmed == "" {
				continue
			}
			if !isValidHTTPKMSKeyID(trimmed) {
				return nil, fmt.Errorf("invalid http kms allowed key id %q", trimmed)
			}
			mgr.allowedKeys[trimmed] = struct{}{}
		}
		return mgr, nil
	case KMSProviderSM2:
		if opts.SM2Signer == nil || !opts.SM2Signer.CanSign() {
			return nil, fmt.Errorf("sm2 kms requires CRYPTO_SM2_PRIVATE_KEY")
		}
		mgr := &SM2KeyManager{
			signer:    opts.SM2Signer,
			fallbacks: map[string]*cryptoagile.SM2Signer{},
		}
		for _, prev := range opts.SM2PreviousSigners {
			if prev == nil {
				continue
			}
			if err := mgr.AddDecryptSigner(prev); err != nil {
				return nil, err
			}
		}
		return mgr, nil
	default:
		return nil, fmt.Errorf("unsupported KMS_PROVIDER %q (expected local, vault, http, or sm2)", opts.Provider)
	}
}

type cachedDEK struct {
	key       string
	dek       []byte
	expiresAt time.Time
}

// dekCache is a strictly O(1) bounded LRU+TTL cache backed by container/list.
// Expired entries are removed from both the map and linked list on access so
// memory stays strictly bounded at maxDEKCacheSize even under constant expiry.
type dekCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]*list.Element
	order   *list.List
}

func newDEKCache(ttl time.Duration) *dekCache {
	if ttl <= 0 {
		ttl = defaultDEKTTL
	}
	return &dekCache{
		ttl:     ttl,
		entries: make(map[string]*list.Element, 32),
		order:   list.New(),
	}
}

func (c *dekCache) get(key string, now time.Time) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cachedDEK)
	if now.After(entry.expiresAt) {
		clear(entry.dek)
		entry.dek = nil
		c.order.Remove(elem)
		delete(c.entries, key)
		return nil, false
	}
	c.order.MoveToBack(elem)
	out := make([]byte, len(entry.dek))
	copy(out, entry.dek)
	return out, true
}

func (c *dekCache) set(key string, dek []byte, now time.Time) {
	if c == nil || len(dek) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stored := make([]byte, len(dek))
	copy(stored, dek)
	if elem, exists := c.entries[key]; exists {
		entry := elem.Value.(*cachedDEK)
		clear(entry.dek)
		entry.dek = stored
		entry.expiresAt = now.Add(c.ttl)
		c.order.MoveToBack(elem)
		return
	}
	for len(c.entries) >= maxDEKCacheSize && c.order.Len() > 0 {
		oldest := c.order.Front()
		evicted := oldest.Value.(*cachedDEK)
		clear(evicted.dek)
		evicted.dek = nil
		c.order.Remove(oldest)
		delete(c.entries, evicted.key)
	}
	elem := c.order.PushBack(&cachedDEK{
		key:       key,
		dek:       stored,
		expiresAt: now.Add(c.ttl),
	})
	c.entries[key] = elem
}

func dekCacheKey(profile cryptoagile.Profile, provider, keyID string, wrapped []byte) string {
	return string(profile) + "|" + provider + "|" + keyID + "|" + cryptoagile.DigestHex(profile, wrapped)
}

func v3EnvelopePrefix(profile cryptoagile.Profile) string {
	if profile.IsSM() {
		return envelopeV3SM4Prefix
	}
	return envelopeV3Prefix
}

func (c *Cipher) encryptV3WithProfile(ctx context.Context, plaintext []byte, profile cryptoagile.Profile) (string, error) {
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	prefix := v3EnvelopePrefix(profile)
	dek := make([]byte, cryptoagile.AEADKeySize(profile))
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("generate data encryption key: %w", err)
	}
	aead, err := cryptoagile.NewAEAD(profile, dek)
	if err != nil {
		return "", fmt.Errorf("create data gcm: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate envelope nonce: %w", err)
	}
	provider := c.kms.Provider()
	aadHint := []byte(prefix + provider)
	wrapped, keyID, err := c.kms.WrapKey(ctx, dek, aadHint)
	if err != nil {
		return "", fmt.Errorf("kms wrap key: %w", err)
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = c.kms.KeyID()
	}
	aad := prefix + provider + ":" + keyID
	sealed := aead.Seal(nil, nonce, plaintext, []byte(aad))
	if c.dekCache != nil {
		c.dekCache.set(dekCacheKey(profile, provider, keyID, wrapped), dek, time.Now())
	}
	return prefix + provider + ":" + keyID + ":" +
		base64.RawStdEncoding.EncodeToString(wrapped) + ":" +
		base64.RawStdEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func (c *Cipher) decryptV3WithProfile(ctx context.Context, envelope string, profile cryptoagile.Profile) ([]byte, error) {
	if profile == "" {
		profile = cryptoagile.ProfileStandard
	}
	prefix := v3EnvelopePrefix(profile)
	if c.kms == nil {
		return nil, fmt.Errorf("%s credential envelope requires an external KMS provider", strings.TrimSuffix(prefix, ":"))
	}
	parts := strings.SplitN(strings.TrimPrefix(envelope, prefix), ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return nil, fmt.Errorf("malformed %s credential envelope", strings.TrimSuffix(prefix, ":"))
	}
	provider, keyID, wrappedEnc, dataEnc := parts[0], parts[1], parts[2], parts[3]
	if provider != c.kms.Provider() {
		return nil, fmt.Errorf("credential envelope provider %q does not match configured KMS provider %q", provider, c.kms.Provider())
	}
	wrapped, err := base64.RawStdEncoding.DecodeString(wrappedEnc)
	if err != nil {
		return nil, fmt.Errorf("decode wrapped key: %w", err)
	}
	cacheKey := dekCacheKey(profile, provider, keyID, wrapped)
	var dek []byte
	defer func() { clear(dek) }()
	var ok bool
	if c.dekCache != nil {
		dek, ok = c.dekCache.get(cacheKey, time.Now())
	}
	if !ok {
		aadHint := []byte(prefix + provider)
		dek, err = c.kms.UnwrapKey(ctx, wrapped, keyID, aadHint)
		if err != nil {
			return nil, fmt.Errorf("kms unwrap key: %w", err)
		}
		if len(dek) != cryptoagile.AEADKeySize(profile) {
			return nil, fmt.Errorf("kms returned invalid dek length %d", len(dek))
		}
		if c.dekCache != nil {
			c.dekCache.set(cacheKey, dek, time.Now())
		}
	}
	aead, err := cryptoagile.NewAEAD(profile, dek)
	if err != nil {
		return nil, fmt.Errorf("create data gcm: %w", err)
	}
	return openEnvelope(aead, prefix+provider+":"+keyID, dataEnc)
}

// SM2KeyManager implements KeyManager using GM/T 0003 SM2 asymmetric C1C3C2
// encapsulation for data encryption keys, binding AAD inside the ciphertext so
// wrapped DEKs cannot be transplanted across envelope contexts.
type SM2KeyManager struct {
	mu        sync.RWMutex
	signer    *cryptoagile.SM2Signer
	fallbacks map[string]*cryptoagile.SM2Signer
}

func (m *SM2KeyManager) Provider() string { return KMSProviderSM2 }
func (m *SM2KeyManager) KeyID() string {
	if m == nil || m.signer == nil {
		return ""
	}
	return m.signer.KeyID()
}

// AddDecryptSigner registers a historical SM2 private key for decrypting
// envelopes wrapped under an older key ID during zero-downtime key rotation.
func (m *SM2KeyManager) AddDecryptSigner(signer *cryptoagile.SM2Signer) error {
	if m == nil {
		return fmt.Errorf("sm2 kms manager is nil")
	}
	if signer == nil || !signer.CanSign() {
		return fmt.Errorf("sm2 fallback decrypt signer requires a private key")
	}
	kid := strings.TrimSpace(signer.KeyID())
	if kid == "" {
		return fmt.Errorf("sm2 fallback decrypt signer requires a non-empty key id")
	}
	m.mu.Lock()
	if m.fallbacks == nil {
		m.fallbacks = map[string]*cryptoagile.SM2Signer{}
	}
	m.fallbacks[kid] = signer
	m.mu.Unlock()
	return nil
}

// WithPreviousSigners registers optional historical SM2 private keys for
// decryption and returns m for chaining.
func (m *SM2KeyManager) WithPreviousSigners(signers ...*cryptoagile.SM2Signer) *SM2KeyManager {
	if m == nil {
		return nil
	}
	for _, s := range signers {
		if s == nil || !s.CanSign() {
			continue
		}
		_ = m.AddDecryptSigner(s)
	}
	return m
}

func (m *SM2KeyManager) decryptSignerFor(kid string) (*cryptoagile.SM2Signer, error) {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return nil, fmt.Errorf("sm2 kms private key is not configured")
	}
	if kid == "" || kid == m.signer.KeyID() {
		return m.signer, nil
	}
	m.mu.RLock()
	fallback := m.fallbacks[kid]
	m.mu.RUnlock()
	if fallback != nil && fallback.CanSign() {
		return fallback, nil
	}
	return nil, fmt.Errorf("sm2 kms key id %q does not match active key id %q", kid, m.signer.KeyID())
}

func (m *SM2KeyManager) WrapKey(_ context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return nil, "", fmt.Errorf("sm2 kms private key is not configured")
	}
	if len(aad) > 65535 {
		return nil, "", fmt.Errorf("sm2 wrap aad exceeds 65535 bytes")
	}
	buf := make([]byte, 2+len(aad)+len(dek))
	defer clear(buf)
	binary.BigEndian.PutUint16(buf[:2], uint16(len(aad)))
	copy(buf[2:2+len(aad)], aad)
	copy(buf[2+len(aad):], dek)
	wrapped, err := m.signer.Encrypt(buf)
	if err != nil {
		return nil, "", err
	}
	return wrapped, m.signer.KeyID(), nil
}

func (m *SM2KeyManager) UnwrapKey(_ context.Context, wrapped []byte, keyID string, aad []byte) ([]byte, error) {
	signer, err := m.decryptSignerFor(strings.TrimSpace(keyID))
	if err != nil {
		return nil, err
	}
	plain, err := signer.Decrypt(wrapped)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	if len(plain) < 2 {
		return nil, fmt.Errorf("sm2 wrapped key payload is truncated")
	}
	aadLen := int(binary.BigEndian.Uint16(plain[:2]))
	if 2+aadLen >= len(plain) {
		return nil, fmt.Errorf("sm2 wrapped key payload has invalid aad length")
	}
	gotAAD := plain[2 : 2+aadLen]
	if !hmac.Equal(gotAAD, aad) {
		return nil, fmt.Errorf("sm2 wrapped key aad mismatch")
	}
	dek := make([]byte, len(plain)-(2+aadLen))
	copy(dek, plain[2+aadLen:])
	return dek, nil
}

func (m *SM2KeyManager) Ready(_ context.Context) error {
	if m == nil || m.signer == nil || !m.signer.CanSign() {
		return fmt.Errorf("sm2 kms private key is not configured")
	}
	return nil
}

// VaultTransitManager implements KeyManager against HashiCorp Vault / OpenBao
// Transit secrets engine (/v1/<mount>/encrypt/<key> and /decrypt/<key>).
type VaultTransitManager struct {
	addr            string
	token           string
	mount           string
	key             string
	mu              sync.RWMutex
	allowedKeys     map[string]struct{}
	metaMu          sync.Mutex
	derived         atomic.Bool
	derivedKnown    atomic.Bool
	metaRetryAfter  atomic.Int64
	metaNegativeTTL time.Duration
	latestVersion   atomic.Int64
	client          *http.Client
}

type kmsStatusError struct {
	provider   string
	method     string
	path       string
	statusCode int
	body       string
}

func (e *kmsStatusError) Error() string {
	return fmt.Sprintf("%s %s %s returned %d: %s", e.provider, e.method, e.path, e.statusCode, e.body)
}

// AllowDecryptKeys registers additional Vault transit key names permitted for
// UnwrapKey during key-name rotation while continuing to block arbitrary keys.
func (v *VaultTransitManager) AllowDecryptKeys(keys ...string) error {
	if v == nil {
		return fmt.Errorf("vault transit manager is nil")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.allowedKeys == nil {
		v.allowedKeys = map[string]struct{}{v.key: {}}
	}
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if !isValidVaultTransitKeyName(trimmed) {
			return fmt.Errorf("invalid vault transit allowed key name %q", trimmed)
		}
		v.allowedKeys[trimmed] = struct{}{}
	}
	return nil
}

func (v *VaultTransitManager) keyAllowed(keyName string) bool {
	if keyName == v.key {
		return true
	}
	v.mu.RLock()
	_, ok := v.allowedKeys[keyName]
	v.mu.RUnlock()
	return ok
}

func cloneNoRedirectHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		c.Timeout = timeout
	}
	// Never follow HTTP redirects for KMS endpoints so X-Vault-Token and
	// Authorization bearer credentials cannot be forwarded cross-host.
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func (v *VaultTransitManager) Provider() string { return KMSProviderVault }
func (v *VaultTransitManager) KeyID() string {
	if ver := v.latestVersion.Load(); ver > 0 {
		return fmt.Sprintf("%s@v%d", v.key, ver)
	}
	return v.key
}

// MatchesEnvelopeKeyID reports whether envelopeKeyID is already encrypted under
// the active Vault key (and latest version once known). Before the first Ready
// or WrapKey call learns latestVersion, versioned envelopes matching the active
// key name (e.g. "<key>@v1") are treated as fresh instead of triggering false
// rotation reports at startup.
func (v *VaultTransitManager) MatchesEnvelopeKeyID(envelopeKeyID string) bool {
	if v == nil || strings.TrimSpace(envelopeKeyID) == "" {
		return false
	}
	if ver := v.latestVersion.Load(); ver > 0 {
		return envelopeKeyID == fmt.Sprintf("%s@v%d", v.key, ver)
	}
	if envelopeKeyID == v.key {
		return true
	}
	base, ver, ok := strings.Cut(envelopeKeyID, "@")
	return ok && base == v.key && isVaultVersionSuffix(ver)
}

func isVaultVersionSuffix(ver string) bool {
	if len(ver) < 2 || ver[0] != 'v' || ver[1] < '1' || ver[1] > '9' {
		return false
	}
	for i := 2; i < len(ver); i++ {
		if ver[i] < '0' || ver[i] > '9' {
			return false
		}
	}
	return true
}

func (v *VaultTransitManager) ensureDerivedMetadata(ctx context.Context) {
	if v.derivedKnown.Load() {
		return
	}
	if retryAfter := v.metaRetryAfter.Load(); retryAfter > 0 && time.Now().UnixNano() < retryAfter {
		return
	}
	v.metaMu.Lock()
	defer v.metaMu.Unlock()
	if v.derivedKnown.Load() {
		return
	}
	if retryAfter := v.metaRetryAfter.Load(); retryAfter > 0 && time.Now().UnixNano() < retryAfter {
		return
	}
	// Best-effort probe of key metadata so derived=true keys work even before
	// /readyz runs. Never permanently cache derived=false on HTTP 403/404:
	// backoff with a bounded negative TTL and log so policy fixes take effect
	// without restarting the process and minimal tokens still avoid probe storms.
	err := v.Ready(ctx)
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		// Never poison shared metadata detection because one caller canceled its context.
		return
	}
	var statusErr *kmsStatusError
	if errors.As(err, &statusErr) && (statusErr.statusCode == http.StatusForbidden || statusErr.statusCode == http.StatusNotFound) {
		ttl := v.metaNegativeTTL
		if ttl <= 0 {
			ttl = defaultMetaForbiddenTTL
		}
		slog.Warn("vault_transit_metadata_probe_deferred",
			"status", statusErr.statusCode,
			"mount", v.mount,
			"key", v.key,
			"retry_after", ttl.String(),
		)
		v.metaRetryAfter.Store(time.Now().Add(ttl).UnixNano())
		return
	}
	ttl := v.metaNegativeTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	v.metaRetryAfter.Store(time.Now().Add(ttl).UnixNano())
}

func (v *VaultTransitManager) WrapKey(ctx context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	if len(aad) > 0 {
		v.ensureDerivedMetadata(ctx)
	}
	body := map[string]string{
		"plaintext": base64.StdEncoding.EncodeToString(dek),
	}
	if v.derived.Load() && len(aad) > 0 {
		body["context"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/%s/encrypt/%s", v.mount, url.PathEscape(v.key)), body, &resp); err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(resp.Data.Ciphertext) == "" {
		return nil, "", fmt.Errorf("vault transit encrypt returned empty ciphertext")
	}
	kid := v.key
	if resp.Data.KeyVersion > 0 {
		v.latestVersion.Store(int64(resp.Data.KeyVersion))
		kid = fmt.Sprintf("%s@v%d", v.key, resp.Data.KeyVersion)
	}
	return []byte(resp.Data.Ciphertext), kid, nil
}

func (v *VaultTransitManager) UnwrapKey(ctx context.Context, wrapped []byte, keyID string, aad []byte) ([]byte, error) {
	keyName := v.key
	if trimmed := strings.TrimSpace(keyID); trimmed != "" {
		if base, _, ok := strings.Cut(trimmed, "@"); ok {
			keyName = strings.TrimSpace(base)
		} else {
			keyName = trimmed
		}
	}
	if !isValidVaultTransitKeyName(keyName) {
		return nil, fmt.Errorf("vault transit key name %q is invalid", keyName)
	}
	if !v.keyAllowed(keyName) {
		return nil, fmt.Errorf("vault transit key %q does not match configured key %q", keyName, v.key)
	}
	if len(aad) > 0 {
		v.ensureDerivedMetadata(ctx)
	}
	body := map[string]string{
		"ciphertext": string(wrapped),
	}
	if v.derived.Load() && len(aad) > 0 {
		body["context"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/%s/decrypt/%s", v.mount, url.PathEscape(keyName)), body, &resp); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(resp.Data.Plaintext)
	if err != nil {
		return nil, fmt.Errorf("decode vault transit plaintext: %w", err)
	}
	return dek, nil
}

func (v *VaultTransitManager) Ready(ctx context.Context) error {
	var resp struct {
		Data struct {
			LatestVersion int64 `json:"latest_version"`
			Derived       bool  `json:"derived"`
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/%s/keys/%s", v.mount, url.PathEscape(v.key)), nil, &resp); err != nil {
		return err
	}
	if resp.Data.LatestVersion > 0 {
		v.latestVersion.Store(resp.Data.LatestVersion)
	}
	if resp.Data.Derived {
		v.derived.Store(true)
	}
	v.derivedKnown.Store(true)
	v.metaRetryAfter.Store(0)
	return nil
}

func (v *VaultTransitManager) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, v.addr+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", v.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &kmsStatusError{
			provider:   "vault transit",
			method:     method,
			path:       path,
			statusCode: resp.StatusCode,
			body:       sanitizeKMSErrorBody(raw),
		}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode vault transit response: %w", err)
		}
	}
	return nil
}

// HTTPKMSManager implements KeyManager against a lightweight enterprise KMS
// HTTP wrapper (/wrap, /unwrap, /healthz).
type HTTPKMSManager struct {
	endpoint    string
	token       string
	keyID       string
	mu          sync.RWMutex
	allowedKeys map[string]struct{}
	client      *http.Client
}

// AllowDecryptKeys registers additional HTTP KMS key IDs permitted for
// UnwrapKey during key rotation while continuing to reject arbitrary key IDs.
func (h *HTTPKMSManager) AllowDecryptKeys(keys ...string) error {
	if h == nil {
		return fmt.Errorf("http kms manager is nil")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.allowedKeys == nil {
		h.allowedKeys = map[string]struct{}{h.keyID: {}}
	}
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if !isValidHTTPKMSKeyID(trimmed) {
			return fmt.Errorf("invalid http kms allowed key id %q", trimmed)
		}
		h.allowedKeys[trimmed] = struct{}{}
	}
	return nil
}

func (h *HTTPKMSManager) keyAllowed(keyID string) bool {
	if keyID == h.keyID {
		return true
	}
	h.mu.RLock()
	_, ok := h.allowedKeys[keyID]
	if !ok {
		// Permit versioned key IDs (<allowedBase>@<version>) returned by HTTP KMS
		// servers so envelopes remain decryptable across restarts and replicas
		// while still rejecting any unconfigured base key ID.
		if base, version, hasVer := strings.Cut(keyID, "@"); hasVer && base != "" && version != "" && !strings.Contains(version, "@") {
			if base == h.keyID {
				ok = true
			} else {
				_, ok = h.allowedKeys[base]
			}
		}
	}
	h.mu.RUnlock()
	return ok
}

func (h *HTTPKMSManager) Provider() string { return KMSProviderHTTP }
func (h *HTTPKMSManager) KeyID() string    { return h.keyID }

func (h *HTTPKMSManager) WrapKey(ctx context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	payload := map[string]string{
		"keyId":     h.keyID,
		"plaintext": base64.StdEncoding.EncodeToString(dek),
	}
	if len(aad) > 0 {
		payload["aad"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Ciphertext string `json:"ciphertext"`
		KeyID      string `json:"keyId"`
	}
	if err := h.doJSON(ctx, http.MethodPost, "/wrap", payload, &resp); err != nil {
		return nil, "", err
	}
	wrapped, err := base64.StdEncoding.DecodeString(resp.Ciphertext)
	if err != nil {
		return nil, "", fmt.Errorf("decode kms wrapped key: %w", err)
	}
	kid := strings.TrimSpace(resp.KeyID)
	if kid == "" {
		kid = h.keyID
	} else if kid != h.keyID && strings.HasPrefix(kid, h.keyID+"@") && isValidHTTPKMSKeyID(kid) {
		h.mu.Lock()
		if h.allowedKeys == nil {
			h.allowedKeys = map[string]struct{}{h.keyID: {}}
		}
		if len(h.allowedKeys) < 64 {
			h.allowedKeys[kid] = struct{}{}
		}
		h.mu.Unlock()
	}
	return wrapped, kid, nil
}

func (h *HTTPKMSManager) UnwrapKey(ctx context.Context, wrapped []byte, keyID string, aad []byte) ([]byte, error) {
	trimmed := strings.TrimSpace(keyID)
	if trimmed == "" {
		trimmed = h.keyID
	}
	if !isValidHTTPKMSKeyID(trimmed) {
		return nil, fmt.Errorf("http kms key id %q is invalid", trimmed)
	}
	if !h.keyAllowed(trimmed) {
		return nil, fmt.Errorf("http kms key id %q does not match configured key %q", trimmed, h.keyID)
	}
	payload := map[string]string{
		"keyId":      trimmed,
		"ciphertext": base64.StdEncoding.EncodeToString(wrapped),
	}
	if len(aad) > 0 {
		payload["aad"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Plaintext string `json:"plaintext"`
	}
	if err := h.doJSON(ctx, http.MethodPost, "/unwrap", payload, &resp); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(resp.Plaintext)
	if err != nil {
		return nil, fmt.Errorf("decode kms plaintext key: %w", err)
	}
	return dek, nil
}

func (h *HTTPKMSManager) Ready(ctx context.Context) error {
	return h.doJSON(ctx, http.MethodGet, "/healthz", nil, nil)
}

func (h *HTTPKMSManager) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.endpoint+path, bodyReader)
	if err != nil {
		return err
	}
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &kmsStatusError{
			provider:   "http kms",
			method:     method,
			path:       path,
			statusCode: resp.StatusCode,
			body:       sanitizeKMSErrorBody(raw),
		}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode http kms response: %w", err)
		}
	}
	return nil
}

func isValidHTTPKMSKeyID(id string) bool {
	if id == "" || len(id) > 256 || id == "." || id == ".." || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		// Reject ':' as well because v3 envelopes are colon-delimited
		// (v3:<provider>:<keyID>:<wrapped>:<data>).
		if c <= 0x20 || c >= 0x7f || c == ':' {
			return false
		}
	}
	return true
}

func isValidVaultTransitKeyName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "..") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		switch c {
		case '/', '\\', '?', '#', '%', '@', ':':
			return false
		}
	}
	return true
}

func sanitizeVaultMountPath(mount string) (string, error) {
	segments := strings.Split(mount, "/")
	escaped := make([]string, 0, len(segments))
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || !isValidVaultTransitKeyName(seg) {
			return "", fmt.Errorf("invalid vault transit mount %q", mount)
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	if len(escaped) == 0 {
		return "", fmt.Errorf("invalid vault transit mount %q", mount)
	}
	return strings.Join(escaped, "/"), nil
}

func sanitizeKMSErrorBody(raw []byte) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxKMSErrorBodyLen+3))
	lastSpace := true
	truncated := false
	for _, r := range string(raw) {
		if r == utf8.RuneError || unicode.IsControl(r) {
			if !lastSpace {
				if b.Len()+1 > maxKMSErrorBodyLen {
					truncated = true
					break
				}
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if lastSpace {
				continue
			}
			if b.Len()+1 > maxKMSErrorBodyLen {
				truncated = true
				break
			}
			b.WriteByte(' ')
			lastSpace = true
			continue
		}
		rLen := utf8.RuneLen(r)
		if rLen <= 0 {
			continue
		}
		if b.Len()+rLen > maxKMSErrorBodyLen {
			truncated = true
			break
		}
		b.WriteRune(r)
		lastSpace = false
	}
	out := strings.TrimSpace(b.String())
	if truncated {
		return out + "..."
	}
	return out
}
