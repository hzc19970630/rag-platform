package secrets

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKeyBase64(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestHTTPKMSEnvelopeEncryptDecryptRotateAndCache(t *testing.T) {
	var mu sync.Mutex
	activeKID := "kms-v1"
	unwrapCalls := 0
	stored := map[string][]byte{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer kms-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/wrap":
			var req struct {
				Plaintext string `json:"plaintext"`
				AAD       string `json:"aad"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			dek, _ := base64.StdEncoding.DecodeString(req.Plaintext)
			mu.Lock()
			kid := activeKID
			token := "wrapped-" + kid + "-" + req.Plaintext[:8]
			stored[kid+"|"+token] = dek
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ciphertext": base64.StdEncoding.EncodeToString([]byte(token)),
				"keyId":      kid,
			})
		case "/unwrap":
			var req struct {
				Ciphertext string `json:"ciphertext"`
				KeyID      string `json:"keyId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rawToken, _ := base64.StdEncoding.DecodeString(req.Ciphertext)
			mu.Lock()
			unwrapCalls++
			dek, ok := stored[req.KeyID+"|"+string(rawToken)]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"plaintext": base64.StdEncoding.EncodeToString(dek),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	kms, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: server.URL,
		HTTPToken:    "kms-secret",
		KeyID:        "kms-v1",
		Timeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}
	legacy := testKeyBase64(t)
	cipher, err := NewKeyringWithKMS("", legacy, "", kms, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS: %v", err)
	}
	if err := cipher.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if provider, kid := cipher.ActiveKeyRef(); provider != KMSProviderHTTP || kid != "kms-v1" {
		t.Fatalf("unexpected ActiveKeyRef: %s %s", provider, kid)
	}

	// Historical local v2 envelope still decrypts and reports NeedsRotation=true.
	localOnly, err := NewCipher(legacy)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	oldEnv, err := localOnly.Encrypt([]byte("legacy-secret"))
	if err != nil {
		t.Fatalf("local encrypt: %v", err)
	}
	if !cipher.NeedsRotation(oldEnv) {
		t.Fatalf("expected legacy v2 envelope to need rotation under KMS")
	}
	gotLegacy, err := cipher.Decrypt(oldEnv)
	if err != nil || string(gotLegacy) != "legacy-secret" {
		t.Fatalf("decrypt legacy envelope: %q %v", string(gotLegacy), err)
	}

	// New encryption produces v3 envelope and caches DEK.
	v3Env, err := cipher.Encrypt([]byte("top-secret-api-key"))
	if err != nil {
		t.Fatalf("kms encrypt: %v", err)
	}
	if !strings.HasPrefix(v3Env, "v3:http:kms-v1:") {
		t.Fatalf("unexpected v3 envelope prefix: %s", v3Env)
	}
	if cipher.NeedsRotation(v3Env) {
		t.Fatalf("expected active v3 envelope not to need rotation")
	}
	plain, err := cipher.Decrypt(v3Env)
	if err != nil || string(plain) != "top-secret-api-key" {
		t.Fatalf("decrypt v3 cached: %q %v", string(plain), err)
	}
	mu.Lock()
	callsAfterCached := unwrapCalls
	mu.Unlock()
	if callsAfterCached != 0 {
		t.Fatalf("expected DEK cache hit with 0 unwrap calls, got %d", callsAfterCached)
	}

	// Fresh cipher without cache hits /unwrap and decrypts identically.
	cipher2, err := NewKeyringWithKMS("", legacy, "", kms, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS 2: %v", err)
	}
	plain2, err := cipher2.Decrypt(v3Env)
	if err != nil || string(plain2) != "top-secret-api-key" {
		t.Fatalf("decrypt v3 uncached: %q %v", string(plain2), err)
	}
	mu.Lock()
	if unwrapCalls != 1 {
		t.Fatalf("expected 1 unwrap call, got %d", unwrapCalls)
	}
	activeKID = "kms-v2"
	mu.Unlock()

	kmsV2, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: server.URL,
		HTTPToken:    "kms-secret",
		KeyID:        "kms-v2",
	})
	if err != nil {
		t.Fatalf("NewKeyManager v2: %v", err)
	}
	cipherV2, err := NewKeyringWithKMS("", legacy, "", kmsV2, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS v2: %v", err)
	}
	if !cipherV2.NeedsRotation(v3Env) {
		t.Fatalf("expected kms-v1 envelope to need rotation under kms-v2")
	}
	plainOld, err := cipherV2.Decrypt(v3Env)
	if err != nil || string(plainOld) != "top-secret-api-key" {
		t.Fatalf("decrypt v1 under v2: %q %v", string(plainOld), err)
	}
}

func TestVaultTransitKMSEnvelope(t *testing.T) {
	stored := map[string]string{}
	latestVersion := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "root-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/v1/transit/keys/rag-kek":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"name": "rag-kek", "latest_version": latestVersion},
			})
		case "/v1/transit/encrypt/rag-kek":
			var req struct {
				Plaintext string `json:"plaintext"`
				Context   string `json:"context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			ct := "vault:v" + string(rune('0'+latestVersion)) + ":" + req.Plaintext + ":" + req.Context
			stored[ct] = req.Plaintext
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"ciphertext": ct, "key_version": latestVersion},
			})
		case "/v1/transit/decrypt/rag-kek":
			var req struct {
				Ciphertext string `json:"ciphertext"`
				Context    string `json:"context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !strings.HasSuffix(req.Ciphertext, ":"+req.Context) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"plaintext": stored[req.Ciphertext]},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	kms, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  server.URL,
		VaultToken: "root-token",
		VaultMount: "transit",
		VaultKey:   "rag-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager vault: %v", err)
	}
	cipher, err := NewKeyringWithKMS("", "", "", kms, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS vault: %v", err)
	}
	if err := cipher.Ready(context.Background()); err != nil {
		t.Fatalf("vault Ready: %v", err)
	}
	env, err := cipher.Encrypt([]byte("vault-protected"))
	if err != nil {
		t.Fatalf("vault encrypt: %v", err)
	}
	if !strings.HasPrefix(env, "v3:vault:rag-kek@v1:") {
		t.Fatalf("unexpected vault envelope: %s", env)
	}
	if cipher.NeedsRotation(env) {
		t.Fatalf("expected fresh vault v1 envelope NOT to need rotation")
	}
	// Uncached decrypt verifies stable derivation context between WrapKey and UnwrapKey.
	cipherUncached, _ := NewKeyringWithKMS("", "", "", kms, time.Minute)
	out, err := cipherUncached.Decrypt(env)
	if err != nil || string(out) != "vault-protected" {
		t.Fatalf("vault decrypt: %q %v", string(out), err)
	}
	// Simulate Vault key rotation to version 2 -> Ready refreshes latest_version and NeedsRotation flips true.
	latestVersion = 2
	if err := cipher.Ready(context.Background()); err != nil {
		t.Fatalf("vault Ready v2: %v", err)
	}
	if !cipher.NeedsRotation(env) {
		t.Fatalf("expected vault v1 envelope to need rotation after Vault rotated to v2")
	}
	envV2, err := cipher.Encrypt([]byte("vault-protected-v2"))
	if err != nil {
		t.Fatalf("vault encrypt v2: %v", err)
	}
	if !strings.HasPrefix(envV2, "v3:vault:rag-kek@v2:") || cipher.NeedsRotation(envV2) {
		t.Fatalf("expected fresh vault v2 envelope without rotation needed, got %s", envV2)
	}
}

func TestDEKCacheBoundedExpiryNoLeak(t *testing.T) {
	c := newDEKCache(10 * time.Millisecond)
	now := time.Now()
	dek := make([]byte, 32)
	for i := 0; i < maxDEKCacheSize*3; i++ {
		k := string(rune('a'+(i%26))) + "-" + strings.Repeat("x", i%5) + "-" + time.Duration(i).String()
		c.set(k, dek, now)
		// Expire immediately and access to verify both map and list shrink cleanly.
		if _, hit := c.get(k, now.Add(20*time.Millisecond)); hit {
			t.Fatalf("expected expired entry miss")
		}
	}
	if len(c.entries) != 0 || c.order.Len() != 0 {
		t.Fatalf("expected empty cache after expirations, got map=%d list=%d", len(c.entries), c.order.Len())
	}
	for i := 0; i < maxDEKCacheSize+50; i++ {
		c.set(time.Duration(i).String(), dek, now)
	}
	if len(c.entries) != maxDEKCacheSize || c.order.Len() != maxDEKCacheSize {
		t.Fatalf("expected bounded cache size %d, got map=%d list=%d", maxDEKCacheSize, len(c.entries), c.order.Len())
	}
}

func TestKeyManagerValidationAndErrors(t *testing.T) {
	if _, err := NewKeyManager(KMSOptions{Provider: "unknown"}); err == nil {
		t.Fatalf("expected error for unknown provider")
	}
	if _, err := NewKeyManager(KMSOptions{Provider: KMSProviderHTTP}); err == nil {
		t.Fatalf("expected error for missing HTTP endpoint")
	}
	if _, err := NewKeyManager(KMSOptions{Provider: KMSProviderVault}); err == nil {
		t.Fatalf("expected error for missing vault addr/token/key")
	}
	localKM, err := NewKeyManager(KMSOptions{Provider: KMSProviderLocal})
	if err != nil {
		t.Fatalf("local key manager: %v", err)
	}
	if localKM != nil {
		t.Fatalf("expected nil key manager for local provider")
	}

	// Unreachable / erroring HTTP KMS fails Ready and Wrap cleanly.
	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errServer.Close()

	badHTTP, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: errServer.URL,
		KeyID:        "kms-err",
	})
	if err != nil {
		t.Fatalf("badHTTP: %v", err)
	}
	if err := badHTTP.Ready(context.Background()); err == nil {
		t.Fatalf("expected Ready error on 500")
	}
	if _, _, err := badHTTP.WrapKey(context.Background(), []byte("0123456789abcdef0123456789abcdef"), nil); err == nil {
		t.Fatalf("expected WrapKey error on 500")
	}
	if _, err := badHTTP.UnwrapKey(context.Background(), []byte("ct"), "kms-err", nil); err == nil {
		t.Fatalf("expected UnwrapKey error on 500")
	}

	badVault, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  errServer.URL,
		VaultToken: "tok",
		VaultKey:   "k",
	})
	if err != nil {
		t.Fatalf("badVault: %v", err)
	}
	if err := badVault.Ready(context.Background()); err == nil {
		t.Fatalf("expected vault Ready error on 500")
	}
	if _, _, err := badVault.WrapKey(context.Background(), []byte("0123456789abcdef0123456789abcdef"), nil); err == nil {
		t.Fatalf("expected vault WrapKey error on 500")
	}
	if _, err := badVault.UnwrapKey(context.Background(), []byte("ct"), "k@v1", nil); err == nil {
		t.Fatalf("expected vault UnwrapKey error on 500")
	}
}
