package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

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
		defer clear(encoded)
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
	defer clear(raw)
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
