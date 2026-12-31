package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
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
)

const defaultMetaForbiddenTTL = 5 * time.Minute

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
		defer clear(encoded)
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
	defer clear(raw)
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
