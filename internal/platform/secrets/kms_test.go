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
	"unicode/utf8"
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
		Provider:        KMSProviderHTTP,
		HTTPEndpoint:    server.URL,
		HTTPToken:       "kms-secret",
		KeyID:           "kms-v2",
		HTTPAllowedKeys: []string{"kms-v1"},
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
				"data": map[string]any{"name": "rag-kek", "latest_version": latestVersion, "derived": true},
			})
		case "/v1/transit/encrypt/rag-kek":
			var req struct {
				Plaintext string `json:"plaintext"`
				Context   string `json:"context"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Context == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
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
			if req.Context == "" || !strings.HasSuffix(req.Ciphertext, ":"+req.Context) {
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

func TestDEKCacheZeroizesOnExpiryEvictionAndOverwrite(t *testing.T) {
	c := newDEKCache(10 * time.Millisecond)
	now := time.Now()

	assertAllZero := func(label string, b []byte) {
		t.Helper()
		for i, v := range b {
			if v != 0 {
				t.Fatalf("%s: byte %d not zeroized (got 0x%x)", label, i, v)
			}
		}
	}

	// 1. Expiration zeroizes cached DEK slice in place.
	c.set("exp-key", []byte("0123456789abcdef0123456789abcdef"), now)
	expRef := c.entries["exp-key"].Value.(*cachedDEK).dek
	if _, hit := c.get("exp-key", now.Add(20*time.Millisecond)); hit {
		t.Fatal("expected expired entry miss")
	}
	assertAllZero("expiry", expRef)

	// 2. Overwrite zeroizes previous DEK slice in place.
	c.set("dup-key", []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), now)
	oldRef := c.entries["dup-key"].Value.(*cachedDEK).dek
	c.set("dup-key", []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), now)
	assertAllZero("overwrite", oldRef)

	// 3. LRU eviction zeroizes evicted DEK slice in place.
	c.set("evict-me", []byte("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"), now)
	evictRef := c.entries["evict-me"].Value.(*cachedDEK).dek
	for i := 0; i < maxDEKCacheSize+10; i++ {
		c.set("fill-"+time.Duration(i).String(), []byte("11111111111111111111111111111111"), now)
	}
	assertAllZero("eviction", evictRef)
}

func TestVaultTransitRejectsPathTraversalAndKeyMismatch(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  server.URL,
		VaultToken: "tok",
		VaultMount: "transit",
		VaultKey:   "rag-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}

	maliciousKeys := []string{
		"../sys/raw@v1",
		"../../sys/mounts@v1",
		"rag-kek/../../secret@v1",
		"other-tenant-key@v1",
		"other-tenant-key",
		"rag-kek?foo=bar@v1",
		"rag-kek#frag@v1",
		"rag-kek%2f..@v1",
	}
	for _, kid := range maliciousKeys {
		if _, err := km.UnwrapKey(context.Background(), []byte("vault:v1:abc"), kid, []byte("aad")); err == nil {
			t.Fatalf("expected UnwrapKey(%q) to be rejected", kid)
		}
	}
	if requests != 0 {
		t.Fatalf("malicious key names must be rejected before issuing HTTP requests, saw %d requests", requests)
	}

	// Constructor also rejects traversal in VaultMount / VaultKey.
	if _, err := NewKeyManager(KMSOptions{Provider: KMSProviderVault, VaultAddr: server.URL, VaultToken: "tok", VaultMount: "../sys", VaultKey: "rag-kek"}); err == nil {
		t.Fatal("expected traversal VaultMount to be rejected")
	}
	if _, err := NewKeyManager(KMSOptions{Provider: KMSProviderVault, VaultAddr: server.URL, VaultToken: "tok", VaultMount: "transit", VaultKey: "../other"}); err == nil {
		t.Fatal("expected traversal VaultKey to be rejected")
	}
}

func TestVaultTransitDerivedAndNonDerivedContextHandling(t *testing.T) {
	// Non-derived Vault key rejects any request carrying "context" (real Vault behavior).
	nonDerivedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/plain-kek":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"latest_version": 1, "derived": false}})
		case "/v1/transit/encrypt/plain-kek":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasCtx := body["context"]; hasCtx {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":["context cannot be provided for non-derived keys"]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ciphertext": "vault:v1:" + body["plaintext"].(string), "key_version": 1}})
		case "/v1/transit/decrypt/plain-kek":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, hasCtx := body["context"]; hasCtx {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":["context cannot be provided for non-derived keys"]}`))
				return
			}
			pt := strings.TrimPrefix(body["ciphertext"].(string), "vault:v1:")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"plaintext": pt}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nonDerivedServer.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  nonDerivedServer.URL,
		VaultToken: "tok",
		VaultMount: "transit",
		VaultKey:   "plain-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager non-derived: %v", err)
	}
	if err := km.Ready(context.Background()); err != nil {
		t.Fatalf("Ready non-derived: %v", err)
	}
	dek := []byte("0123456789abcdef0123456789abcdef")
	wrapped, kid, err := km.WrapKey(context.Background(), dek, []byte("v3:vault"))
	if err != nil {
		t.Fatalf("WrapKey non-derived: %v", err)
	}
	got, err := km.UnwrapKey(context.Background(), wrapped, kid, []byte("v3:vault"))
	if err != nil || string(got) != string(dek) {
		t.Fatalf("UnwrapKey non-derived: %q %v", string(got), err)
	}

	// Derived Vault key requires "context" and auto-enables via Ready() or VaultDerived.
	derivedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/derived-kek":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"latest_version": 1, "derived": true}})
		case "/v1/transit/encrypt/derived-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["context"] == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ciphertext": "vault:v1:" + body["plaintext"] + "|" + body["context"], "key_version": 1}})
		case "/v1/transit/decrypt/derived-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["context"] == "" || !strings.HasSuffix(body["ciphertext"], "|"+body["context"]) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pt := strings.TrimSuffix(strings.TrimPrefix(body["ciphertext"], "vault:v1:"), "|"+body["context"])
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"plaintext": pt}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer derivedServer.Close()

	derivedKM, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  derivedServer.URL,
		VaultToken: "tok",
		VaultMount: "transit",
		VaultKey:   "derived-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager derived: %v", err)
	}
	// Do NOT call Ready() first: WrapKey/UnwrapKey must lazily probe key metadata
	// once and discover derived=true automatically.
	wrapped2, kid2, err := derivedKM.WrapKey(context.Background(), dek, []byte("v3:vault"))
	if err != nil {
		t.Fatalf("WrapKey derived (lazy probe): %v", err)
	}
	got2, err := derivedKM.UnwrapKey(context.Background(), wrapped2, kid2, []byte("v3:vault"))
	if err != nil || string(got2) != string(dek) {
		t.Fatalf("UnwrapKey derived: %q %v", string(got2), err)
	}
	if _, err := derivedKM.UnwrapKey(context.Background(), wrapped2, kid2, []byte("wrong-aad")); err == nil {
		t.Fatal("expected derived key context mismatch error")
	}
}

func TestKMSErrorBodiesAreTruncatedAndSanitized(t *testing.T) {
	hugeBody := "错误详情：\r\n\t" + strings.Repeat("密钥服务异常", 120) + "END_SENTINEL"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(hugeBody))
	}))
	defer server.Close()

	vaultKM, _ := NewKeyManager(KMSOptions{Provider: KMSProviderVault, VaultAddr: server.URL, VaultToken: "tok", VaultKey: "k"})
	err := vaultKM.Ready(context.Background())
	if err == nil {
		t.Fatal("expected vault error")
	}
	if len(err.Error()) > 400 || strings.Contains(err.Error(), "END_SENTINEL") || strings.ContainsAny(err.Error(), "\r\n\t") || !utf8.ValidString(err.Error()) {
		t.Fatalf("vault error body was not safely sanitized/truncated as valid UTF-8: len=%d err=%q", len(err.Error()), err.Error())
	}

	httpKM, _ := NewKeyManager(KMSOptions{Provider: KMSProviderHTTP, HTTPEndpoint: server.URL, KeyID: "k"})
	err = httpKM.Ready(context.Background())
	if err == nil {
		t.Fatal("expected http kms error")
	}
	if len(err.Error()) > 400 || strings.Contains(err.Error(), "END_SENTINEL") || strings.ContainsAny(err.Error(), "\r\n\t") || !utf8.ValidString(err.Error()) {
		t.Fatalf("http kms error body was not safely sanitized/truncated as valid UTF-8: len=%d err=%q", len(err.Error()), err.Error())
	}

	// Nil SM2KeyManager / nil signer must return safe empty/error values without panicking.
	var nilSM2 *SM2KeyManager
	if nilSM2.KeyID() != "" {
		t.Fatalf("nil SM2KeyManager KeyID = %q, want empty", nilSM2.KeyID())
	}
	if _, _, err := nilSM2.WrapKey(context.Background(), []byte("0123456789abcdef"), nil); err == nil {
		t.Fatal("expected error from nil SM2KeyManager.WrapKey")
	}
	emptySM2 := &SM2KeyManager{}
	if emptySM2.KeyID() != "" {
		t.Fatalf("empty SM2KeyManager KeyID = %q, want empty", emptySM2.KeyID())
	}
	if _, _, err := emptySM2.WrapKey(context.Background(), []byte("0123456789abcdef"), nil); err == nil {
		t.Fatal("expected error from empty SM2KeyManager.WrapKey")
	}
}

func TestVaultTransitCachesForbiddenMetadataProbe(t *testing.T) {
	var keyReads int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/minimal-kek":
			mu.Lock()
			keyReads++
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		case "/v1/transit/encrypt/minimal-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ciphertext": "vault:v1:" + body["plaintext"], "key_version": 1}})
		case "/v1/transit/decrypt/minimal-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			pt := strings.TrimPrefix(body["ciphertext"], "vault:v1:")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"plaintext": pt}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  server.URL,
		VaultToken: "minimal-token",
		VaultMount: "transit",
		VaultKey:   "minimal-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}
	dek := []byte("0123456789abcdef0123456789abcdef")
	for i := 0; i < 5; i++ {
		wrapped, kid, err := km.WrapKey(context.Background(), dek, []byte("v3:vault"))
		if err != nil {
			t.Fatalf("WrapKey %d: %v", i, err)
		}
		got, err := km.UnwrapKey(context.Background(), wrapped, kid, []byte("v3:vault"))
		if err != nil || string(got) != string(dek) {
			t.Fatalf("UnwrapKey %d: got=%q err=%v", i, got, err)
		}
	}
	mu.Lock()
	reads := keyReads
	mu.Unlock()
	if reads != 1 {
		t.Fatalf("expected 403 metadata probe to be cached after 1 attempt, got %d requests", reads)
	}
}

func TestHTTPKMSUnwrapEnforcesAllowedKeysAllowlist(t *testing.T) {
	httpCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls++
		_ = json.NewEncoder(w).Encode(map[string]string{
			"plaintext": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		})
	}))
	defer server.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: server.URL,
		KeyID:        "kms-active",
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}
	// Disallowed key IDs must fail closed before issuing any HTTP request.
	for _, badKey := range []string{"other-tenant-key", "../escape", "bad\nkey"} {
		if _, err := km.UnwrapKey(context.Background(), []byte("ct"), badKey, []byte("aad")); err == nil {
			t.Fatalf("expected UnwrapKey(%q) to be rejected", badKey)
		}
	}
	if httpCalls != 0 {
		t.Fatalf("rejected HTTP KMS keys must not trigger network requests, saw %d calls", httpCalls)
	}

	// Explicitly allowlisting a historical key permits unwrapping it.
	httpMgr := km.(*HTTPKMSManager)
	if err := httpMgr.AllowDecryptKeys("kms-prev"); err != nil {
		t.Fatalf("AllowDecryptKeys: %v", err)
	}
	if _, err := km.UnwrapKey(context.Background(), []byte("ct"), "kms-prev", []byte("aad")); err != nil {
		t.Fatalf("expected allowlisted rotation key to unwrap: %v", err)
	}
	if httpCalls != 1 {
		t.Fatalf("expected 1 HTTP unwrap call for allowlisted key, got %d", httpCalls)
	}

	// Versioned key IDs (<allowedBase>@<version>) unwrap across restarts/replicas while
	// unrelated versioned keys and colon-containing key IDs remain rejected.
	if _, err := km.UnwrapKey(context.Background(), []byte("ct"), "kms-active@v2", []byte("aad")); err != nil {
		t.Fatalf("expected versioned active key to unwrap after restart: %v", err)
	}
	if _, err := km.UnwrapKey(context.Background(), []byte("ct"), "kms-prev@v1", []byte("aad")); err != nil {
		t.Fatalf("expected versioned allowlisted key to unwrap: %v", err)
	}
	for _, bad := range []string{"untrusted-key@v1", "kms-active@", "@v1", "kms-active@v1@v2", "kms:colon"} {
		if _, err := km.UnwrapKey(context.Background(), []byte("ct"), bad, []byte("aad")); err == nil {
			t.Fatalf("expected UnwrapKey(%q) to be rejected", bad)
		}
	}
	if httpCalls != 3 {
		t.Fatalf("expected exactly 3 HTTP unwrap calls total, got %d", httpCalls)
	}
	if _, err := NewKeyManager(KMSOptions{Provider: KMSProviderHTTP, HTTPEndpoint: server.URL, KeyID: "bad:key"}); err == nil {
		t.Fatal("colon in HTTP KMS keyID must be rejected")
	}
}

func TestVaultTransitCanceledContextDoesNotPoisonMetadataProbe(t *testing.T) {
	var keyReads int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/derived-kek":
			mu.Lock()
			keyReads++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"latest_version": 1, "derived": true}})
		case "/v1/transit/encrypt/derived-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["context"] == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ciphertext": "vault:v1:" + body["plaintext"], "key_version": 1}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  server.URL,
		VaultToken: "tok",
		VaultMount: "transit",
		VaultKey:   "derived-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}

	// Caller 1 cancels before calling WrapKey: must NOT poison negative cache for caller 2.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := km.WrapKey(canceledCtx, []byte("0123456789abcdef0123456789abcdef"), []byte("v3:vault")); err == nil {
		t.Fatal("expected canceled WrapKey to fail")
	}
	// Caller 2 with healthy context must immediately discover derived=true and succeed.
	if _, _, err := km.WrapKey(context.Background(), []byte("0123456789abcdef0123456789abcdef"), []byte("v3:vault")); err != nil {
		t.Fatalf("healthy WrapKey after canceled caller failed (negative cache poisoned): %v", err)
	}
	mu.Lock()
	reads := keyReads
	mu.Unlock()
	if reads != 1 {
		t.Fatalf("expected 1 successful metadata probe after canceled caller, got %d", reads)
	}
}

func TestKMSManagersRejectRedirectsWithoutLeakingTokens(t *testing.T) {
	var attackerHits int
	var mu sync.Mutex
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attackerHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	callerClient := &http.Client{Timeout: 2 * time.Second}
	vaultKM, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  redirector.URL,
		VaultToken: "super-secret-vault-token",
		VaultKey:   "rag-kek",
		HTTPClient: callerClient,
	})
	if err != nil {
		t.Fatalf("NewKeyManager vault: %v", err)
	}
	if callerClient.CheckRedirect != nil {
		t.Fatal("NewKeyManager must not mutate caller-supplied *http.Client")
	}
	if err := vaultKM.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("expected vault 302 redirect rejection, got %v", err)
	}
	if _, _, err := vaultKM.WrapKey(context.Background(), make([]byte, 32), nil); err == nil {
		t.Fatal("expected vault WrapKey to reject redirect")
	}

	httpKM, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: redirector.URL,
		HTTPToken:    "super-secret-http-token",
		KeyID:        "kms-v1",
	})
	if err != nil {
		t.Fatalf("NewKeyManager http: %v", err)
	}
	if err := httpKM.Ready(context.Background()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("expected http kms 302 redirect rejection, got %v", err)
	}
	if _, _, err := httpKM.WrapKey(context.Background(), make([]byte, 32), nil); err == nil {
		t.Fatal("expected http kms WrapKey to reject redirect")
	}

	mu.Lock()
	hits := attackerHits
	mu.Unlock()
	if hits != 0 {
		t.Fatalf("KMS HTTP client followed redirect and leaked request/token to attacker (%d hits)", hits)
	}
}

func TestVaultTransitStartupNeedsRotationAnd403NegativeCacheRecovery(t *testing.T) {
	var mu sync.Mutex
	allowRead := false
	keyReads := 0
	latestVersion := 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/rag-kek":
			mu.Lock()
			keyReads++
			allowed := allowRead
			ver := latestVersion
			mu.Unlock()
			if !allowed {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"latest_version": ver, "derived": true},
			})
		case "/v1/transit/encrypt/rag-kek":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["context"] == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":["context is required for derived keys"]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"ciphertext": "vault:v2:" + body["plaintext"] + "|" + body["context"], "key_version": 2},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  server.URL,
		VaultToken: "tok",
		VaultKey:   "rag-kek",
	})
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}
	vm := km.(*VaultTransitManager)
	vm.metaNegativeTTL = 25 * time.Millisecond

	cipher, err := NewKeyringWithKMS("", "", "", km, time.Minute)
	if err != nil {
		t.Fatalf("NewKeyringWithKMS: %v", err)
	}

	// 1. Before first Ready()/WrapKey() (latestVersion == 0), matching key name
	//    envelopes must NOT falsely report NeedsRotation=true, while mismatched keys DO.
	if cipher.NeedsRotation("v3:vault:rag-kek@v1:d3JhcA:ZGF0YQ") {
		t.Fatal("startup before Ready() falsely flagged matching vault key envelope as needing rotation")
	}
	if cipher.NeedsRotation("v3:vault:rag-kek:d3JhcA:ZGF0YQ") {
		t.Fatal("startup before Ready() falsely flagged unversioned matching vault key as needing rotation")
	}
	if !cipher.NeedsRotation("v3:vault:other-kek@v1:d3JhcA:ZGF0YQ") {
		t.Fatal("mismatched vault key name must report NeedsRotation=true")
	}
	if !cipher.NeedsRotation("v3:vault:rag-kek@badver:d3JhcA:ZGF0YQ") {
		t.Fatal("malformed vault version suffix must report NeedsRotation=true")
	}
	if !cipher.NeedsRotation("v2:legacy:ZGF0YQ") {
		t.Fatal("legacy local v2 envelope must report NeedsRotation=true under Vault KMS")
	}

	// 2. Initial 403 on /keys/ must NOT permanently lock derived=false:
	//    first attempt fails because derived key requires context, and once Vault
	//    policy is fixed and negative TTL expires, WrapKey re-probes and succeeds.
	dek := []byte("0123456789abcdef0123456789abcdef")
	if _, _, err := km.WrapKey(context.Background(), dek, []byte("v3:vault")); err == nil {
		t.Fatal("expected WrapKey to fail while /keys/ returns 403 for derived key")
	}
	mu.Lock()
	allowRead = true
	mu.Unlock()
	time.Sleep(35 * time.Millisecond)

	if _, kid, err := km.WrapKey(context.Background(), dek, []byte("v3:vault")); err != nil || kid != "rag-kek@v2" {
		t.Fatalf("expected WrapKey to recover after 403 negative TTL expired, got kid=%q err=%v", kid, err)
	}
	// Once latestVersion=2 is learned, older @v1 envelopes accurately report NeedsRotation=true.
	if !cipher.NeedsRotation("v3:vault:rag-kek@v1:d3JhcA:ZGF0YQ") {
		t.Fatal("after learning latestVersion=2, @v1 envelope must report NeedsRotation=true")
	}
	if cipher.NeedsRotation("v3:vault:rag-kek@v2:d3JhcA:ZGF0YQ") {
		t.Fatal("after learning latestVersion=2, @v2 envelope must report NeedsRotation=false")
	}
	mu.Lock()
	reads := keyReads
	mu.Unlock()
	if reads != 2 {
		t.Fatalf("expected 2 metadata probes (initial 403 + recovery), got %d", reads)
	}
}

func TestKeyManagerRequireTLSRejectsPlaintextHTTP(t *testing.T) {
	// Vault KMS with RequireTLS=true rejects http:// and accepts https://.
	if _, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  "http://vault.internal:8200",
		VaultToken: "tok",
		VaultKey:   "rag-kek",
		RequireTLS: true,
	}); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("Vault KMS http:// with RequireTLS=true = %v, want https:// error", err)
	}
	if km, err := NewKeyManager(KMSOptions{
		Provider:   KMSProviderVault,
		VaultAddr:  "https://vault.internal:8200",
		VaultToken: "tok",
		VaultKey:   "rag-kek",
		RequireTLS: true,
	}); err != nil || km == nil {
		t.Fatalf("Vault KMS https:// with RequireTLS=true failed: %v", err)
	}

	// HTTP KMS with RequireTLS=true rejects http:// and accepts https://.
	if _, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: "http://kms.internal:8080",
		KeyID:        "kms-v1",
		RequireTLS:   true,
	}); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("HTTP KMS http:// with RequireTLS=true = %v, want https:// error", err)
	}
	if km, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: "https://kms.internal:8080",
		KeyID:        "kms-v1",
		RequireTLS:   true,
	}); err != nil || km == nil {
		t.Fatalf("HTTP KMS https:// with RequireTLS=true failed: %v", err)
	}

	// Unsupported scheme is always rejected even with RequireTLS=false.
	if _, err := NewKeyManager(KMSOptions{
		Provider:     KMSProviderHTTP,
		HTTPEndpoint: "ftp://kms.internal:21",
		KeyID:        "kms-v1",
	}); err == nil {
		t.Fatal("expected ftp:// KMS endpoint to be rejected")
	}
}
