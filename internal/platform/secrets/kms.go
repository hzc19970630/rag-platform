package secrets

import (
	"bytes"
	"container/list"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

const (
	KMSProviderLocal = "local"
	KMSProviderVault = "vault"
	KMSProviderHTTP  = "http"
	KMSProviderSM2   = "sm2"

	envelopeV3Prefix    = "v3:"
	envelopeV3SM4Prefix = "v3-sm4:"
	defaultDEKTTL       = 60 * time.Second
	maxDEKCacheSize     = 256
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
	Provider     string
	VaultAddr    string
	VaultToken   string
	VaultMount   string
	VaultKey     string
	HTTPEndpoint string
	HTTPToken    string
	KeyID        string
	Timeout      time.Duration
	DEKCacheTTL  time.Duration
	HTTPClient   *http.Client
	SM2Signer    *cryptoagile.SM2Signer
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
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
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
		return &VaultTransitManager{
			addr:   addr,
			token:  token,
			mount:  mount,
			key:    key,
			client: client,
		}, nil
	case KMSProviderHTTP:
		endpoint := strings.TrimRight(strings.TrimSpace(opts.HTTPEndpoint), "/")
		keyID := strings.TrimSpace(opts.KeyID)
		if keyID == "" {
			keyID = "default"
		}
		if endpoint == "" {
			return nil, fmt.Errorf("http kms requires KMS_HTTP_ENDPOINT")
		}
		return &HTTPKMSManager{
			endpoint: endpoint,
			token:    strings.TrimSpace(opts.HTTPToken),
			keyID:    keyID,
			client:   client,
		}, nil
	case KMSProviderSM2:
		if opts.SM2Signer == nil || !opts.SM2Signer.CanSign() {
			return nil, fmt.Errorf("sm2 kms requires CRYPTO_SM2_PRIVATE_KEY")
		}
		return &SM2KeyManager{signer: opts.SM2Signer}, nil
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
		entry.dek = stored
		entry.expiresAt = now.Add(c.ttl)
		c.order.MoveToBack(elem)
		return
	}
	for len(c.entries) >= maxDEKCacheSize && c.order.Len() > 0 {
		oldest := c.order.Front()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cachedDEK).key)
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

func (c *Cipher) encryptV3(ctx context.Context, plaintext []byte) (string, error) {
	dek := make([]byte, 32)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("generate data encryption key: %w", err)
	}
	defer clear(dek)
	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", fmt.Errorf("create data cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create data gcm: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate envelope nonce: %w", err)
	}
	provider := c.kms.Provider()
	aadHint := []byte(envelopeV3Prefix + provider)
	wrapped, keyID, err := c.kms.WrapKey(ctx, dek, aadHint)
	if err != nil {
		return "", fmt.Errorf("kms wrap key: %w", err)
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = c.kms.KeyID()
	}
	aad := envelopeV3Prefix + provider + ":" + keyID
	sealed := aead.Seal(nil, nonce, plaintext, []byte(aad))
	if c.dekCache != nil {
		c.dekCache.set(dekCacheKey(cryptoagile.ProfileStandard, provider, keyID, wrapped), dek, time.Now())
	}
	return envelopeV3Prefix + provider + ":" + keyID + ":" +
		base64.RawStdEncoding.EncodeToString(wrapped) + ":" +
		base64.RawStdEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func (c *Cipher) encryptV3SM4(ctx context.Context, plaintext []byte) (string, error) {
	dek := make([]byte, cryptoagile.AEADKeySize(cryptoagile.ProfileSM))
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return "", fmt.Errorf("generate sm4 data encryption key: %w", err)
	}
	defer clear(dek)
	aead, err := cryptoagile.NewAEAD(cryptoagile.ProfileSM, dek)
	if err != nil {
		return "", fmt.Errorf("create sm4 data gcm: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate sm4 envelope nonce: %w", err)
	}
	provider := c.kms.Provider()
	aadHint := []byte(envelopeV3SM4Prefix + provider)
	wrapped, keyID, err := c.kms.WrapKey(ctx, dek, aadHint)
	if err != nil {
		return "", fmt.Errorf("kms wrap sm4 key: %w", err)
	}
	if strings.TrimSpace(keyID) == "" {
		keyID = c.kms.KeyID()
	}
	aad := envelopeV3SM4Prefix + provider + ":" + keyID
	sealed := aead.Seal(nil, nonce, plaintext, []byte(aad))
	if c.dekCache != nil {
		c.dekCache.set(dekCacheKey(cryptoagile.ProfileSM, provider, keyID, wrapped), dek, time.Now())
	}
	return envelopeV3SM4Prefix + provider + ":" + keyID + ":" +
		base64.RawStdEncoding.EncodeToString(wrapped) + ":" +
		base64.RawStdEncoding.EncodeToString(append(nonce, sealed...)), nil
}

func (c *Cipher) decryptV3(ctx context.Context, envelope string) ([]byte, error) {
	if c.kms == nil {
		return nil, fmt.Errorf("v3 credential envelope requires an external KMS provider")
	}
	parts := strings.SplitN(strings.TrimPrefix(envelope, envelopeV3Prefix), ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return nil, fmt.Errorf("malformed v3 credential envelope")
	}
	provider, keyID, wrappedEnc, dataEnc := parts[0], parts[1], parts[2], parts[3]
	if provider != c.kms.Provider() {
		return nil, fmt.Errorf("credential envelope provider %q does not match configured KMS provider %q", provider, c.kms.Provider())
	}
	wrapped, err := base64.RawStdEncoding.DecodeString(wrappedEnc)
	if err != nil {
		return nil, fmt.Errorf("decode wrapped key: %w", err)
	}
	cacheKey := dekCacheKey(cryptoagile.ProfileStandard, provider, keyID, wrapped)
	dek, ok := c.dekCache.get(cacheKey, time.Now())
	if !ok {
		aadHint := []byte(envelopeV3Prefix + provider)
		dek, err = c.kms.UnwrapKey(ctx, wrapped, keyID, aadHint)
		if err != nil {
			return nil, fmt.Errorf("kms unwrap key: %w", err)
		}
		if len(dek) != 32 {
			return nil, fmt.Errorf("kms returned invalid dek length %d", len(dek))
		}
		if c.dekCache != nil {
			c.dekCache.set(cacheKey, dek, time.Now())
		}
	}
	defer clear(dek)
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("create data cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create data gcm: %w", err)
	}
	return openEnvelope(aead, envelopeV3Prefix+provider+":"+keyID, dataEnc)
}

func (c *Cipher) decryptV3SM4(ctx context.Context, envelope string) ([]byte, error) {
	if c.kms == nil {
		return nil, fmt.Errorf("v3-sm4 credential envelope requires an external or SM2 KMS provider")
	}
	parts := strings.SplitN(strings.TrimPrefix(envelope, envelopeV3SM4Prefix), ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return nil, fmt.Errorf("malformed v3-sm4 credential envelope")
	}
	provider, keyID, wrappedEnc, dataEnc := parts[0], parts[1], parts[2], parts[3]
	if provider != c.kms.Provider() {
		return nil, fmt.Errorf("credential envelope provider %q does not match configured KMS provider %q", provider, c.kms.Provider())
	}
	wrapped, err := base64.RawStdEncoding.DecodeString(wrappedEnc)
	if err != nil {
		return nil, fmt.Errorf("decode wrapped sm4 key: %w", err)
	}
	cacheKey := dekCacheKey(cryptoagile.ProfileSM, provider, keyID, wrapped)
	dek, ok := c.dekCache.get(cacheKey, time.Now())
	if !ok {
		aadHint := []byte(envelopeV3SM4Prefix + provider)
		dek, err = c.kms.UnwrapKey(ctx, wrapped, keyID, aadHint)
		if err != nil {
			return nil, fmt.Errorf("kms unwrap sm4 key: %w", err)
		}
		if len(dek) != cryptoagile.AEADKeySize(cryptoagile.ProfileSM) {
			return nil, fmt.Errorf("kms returned invalid sm4 dek length %d", len(dek))
		}
		if c.dekCache != nil {
			c.dekCache.set(cacheKey, dek, time.Now())
		}
	}
	defer clear(dek)
	aead, err := cryptoagile.NewAEAD(cryptoagile.ProfileSM, dek)
	if err != nil {
		return nil, fmt.Errorf("create sm4 data gcm: %w", err)
	}
	return openEnvelope(aead, envelopeV3SM4Prefix+provider+":"+keyID, dataEnc)
}

// SM2KeyManager implements KeyManager using GM/T 0003 SM2 asymmetric C1C3C2
// encapsulation for data encryption keys, binding AAD inside the ciphertext so
// wrapped DEKs cannot be transplanted across envelope contexts.
type SM2KeyManager struct {
	signer *cryptoagile.SM2Signer
}

func (m *SM2KeyManager) Provider() string { return KMSProviderSM2 }
func (m *SM2KeyManager) KeyID() string    { return m.signer.KeyID() }

func (m *SM2KeyManager) WrapKey(_ context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	if len(aad) > 65535 {
		return nil, "", fmt.Errorf("sm2 wrap aad exceeds 65535 bytes")
	}
	buf := make([]byte, 2+len(aad)+len(dek))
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
	if kid := strings.TrimSpace(keyID); kid != "" && kid != m.signer.KeyID() {
		return nil, fmt.Errorf("sm2 kms key id %q does not match active key id %q", kid, m.signer.KeyID())
	}
	plain, err := m.signer.Decrypt(wrapped)
	if err != nil {
		return nil, err
	}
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
	addr          string
	token         string
	mount         string
	key           string
	latestVersion atomic.Int64
	client        *http.Client
}

func (v *VaultTransitManager) Provider() string { return KMSProviderVault }
func (v *VaultTransitManager) KeyID() string {
	if ver := v.latestVersion.Load(); ver > 0 {
		return fmt.Sprintf("%s@v%d", v.key, ver)
	}
	return v.key
}

func (v *VaultTransitManager) WrapKey(ctx context.Context, dek []byte, aad []byte) ([]byte, string, error) {
	body := map[string]string{
		"plaintext": base64.StdEncoding.EncodeToString(dek),
	}
	if len(aad) > 0 {
		body["context"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/%s/encrypt/%s", v.mount, v.key), body, &resp); err != nil {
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
	if base, _, ok := strings.Cut(keyID, "@"); ok && strings.TrimSpace(base) != "" {
		keyName = strings.TrimSpace(base)
	}
	body := map[string]string{
		"ciphertext": string(wrapped),
	}
	if len(aad) > 0 {
		body["context"] = base64.StdEncoding.EncodeToString(aad)
	}
	var resp struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/%s/decrypt/%s", v.mount, keyName), body, &resp); err != nil {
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
		} `json:"data"`
	}
	if err := v.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/%s/keys/%s", v.mount, v.key), nil, &resp); err != nil {
		return err
	}
	if resp.Data.LatestVersion > 0 {
		v.latestVersion.Store(resp.Data.LatestVersion)
	}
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
		return fmt.Errorf("vault transit %s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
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
	endpoint string
	token    string
	keyID    string
	client   *http.Client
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
	}
	return wrapped, kid, nil
}

func (h *HTTPKMSManager) UnwrapKey(ctx context.Context, wrapped []byte, keyID string, aad []byte) ([]byte, error) {
	if strings.TrimSpace(keyID) == "" {
		keyID = h.keyID
	}
	payload := map[string]string{
		"keyId":      keyID,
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
		return fmt.Errorf("http kms %s %s returned %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode http kms response: %w", err)
		}
	}
	return nil
}
