package config

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

func TestComplianceConfigSMValidationAndDefaults(t *testing.T) {
	_, privHex, pubHex, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}

	// Default under CRYPTO_PROFILE=sm auto-selects S3_SSE_MODE=sm4.
	smCfg := LoadFrom(func(k string) (string, bool) {
		switch k {
		case "CRYPTO_PROFILE":
			return "sm", true
		case "CRYPTO_SM2_PRIVATE_KEY":
			return privHex, true
		case "CRYPTO_SM2_PUBLIC_KEY":
			return pubHex, true
		case "KMS_PROVIDER":
			return "sm2", true
		default:
			return "", false
		}
	})
	if smCfg.Compliance.CryptoProfile != "sm" {
		t.Fatalf("CryptoProfile = %q, want sm", smCfg.Compliance.CryptoProfile)
	}
	if smCfg.Compliance.S3SSEMode != "sm4" {
		t.Fatalf("S3SSEMode = %q, want auto-default sm4 under CRYPTO_PROFILE=sm", smCfg.Compliance.S3SSEMode)
	}
	if err := smCfg.Compliance.Validate("production", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err != nil {
		t.Fatalf("valid sm production config failed: %v", err)
	}

	// Reject S3_SSE_MODE=s3 (AES-256) under CRYPTO_PROFILE=sm.
	badAES := smCfg.Compliance
	badAES.S3SSEMode = "s3"
	if err := badAES.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil {
		t.Fatalf("expected error for S3_SSE_MODE=s3 under CRYPTO_PROFILE=sm")
	}

	// Reject S3_SSE_MODE=none in production under CRYPTO_PROFILE=sm.
	badNoneProd := smCfg.Compliance
	badNoneProd.S3SSEMode = "none"
	if err := badNoneProd.Validate("production", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil {
		t.Fatalf("expected error for S3_SSE_MODE=none in production under CRYPTO_PROFILE=sm")
	}

	// Reject KMS_PROVIDER=sm2 under standard profile.
	badKMS := ComplianceConfig{
		CryptoProfile:       "standard",
		KMSProvider:         "sm2",
		CryptoSM2PrivateKey: privHex,
		KMSTimeoutSec:       5,
	}
	if err := badKMS.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil {
		t.Fatalf("expected error for KMS_PROVIDER=sm2 under standard profile")
	}

	// Reject invalid SM2 private key WITHOUT echoing the secret.
	sentinel := "SECRET_SM2_RAW_VALUE_DO_NOT_LEAK_777"
	badPriv := ComplianceConfig{
		CryptoProfile:       "sm",
		CryptoSM2PrivateKey: sentinel,
		KMSTimeoutSec:       5,
	}
	err = badPriv.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{})
	if err == nil {
		t.Fatalf("expected error for invalid SM2 private key")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("Validate leaked private key material in error: %s", err.Error())
	}

	// Full production API config with KMS_PROVIDER=sm2 and no local CONNECTOR_ENCRYPTION_KEY passes.
	smProd := productionAPIEnv()
	delete(smProd, "CONNECTOR_ENCRYPTION_KEY")
	smProd["CRYPTO_PROFILE"] = "sm"
	smProd["CRYPTO_SM2_PRIVATE_KEY"] = privHex
	smProd["CRYPTO_SM2_PUBLIC_KEY"] = pubHex
	smProd["KMS_PROVIDER"] = "sm2"
	if err := LoadFrom(lookupFrom(smProd)).Validate("api"); err != nil {
		t.Fatalf("production SM2 KMS-only api config rejected: %v", err)
	}
}

func TestComplianceEnforceValidatesHealthAndKMSURLs(t *testing.T) {
	baseCompliance := ComplianceConfig{
		CryptoProfile:           "standard",
		KMSProvider:             "local",
		KMSTimeoutSec:           5,
		S3SSEMode:               "none",
		ModelEgressMode:         "enforce",
		ModelEgressAllowlist:    []string{"allowed.example.com"},
		ModelEgressRequireHTTPS: true,
	}
	validChat := ChatConfig{Source: "remote", BaseURL: "https://allowed.example.com/v1", Model: "m", HealthURL: "https://allowed.example.com/health"}
	validEmbed := EmbeddingConfig{Source: "remote", BaseURL: "https://allowed.example.com/v1", Model: "e", Dimension: 4, HealthURL: "https://allowed.example.com/embed-health"}
	validRerank := RerankConfig{Source: "remote", BaseURL: "https://allowed.example.com/v1", Model: "r", HealthURL: "https://allowed.example.com/rerank-health"}

	okCompliance := baseCompliance
	okCompliance.KMSVaultAddr = "https://allowed.example.com:8200"
	okCompliance.KMSHTTPEndpoint = "https://allowed.example.com:8443"
	if err := okCompliance.Validate("production", validChat, validEmbed, validRerank); err != nil {
		t.Fatalf("allowlisted HTTPS health and KMS URLs must pass: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*ComplianceConfig, *ChatConfig, *EmbeddingConfig, *RerankConfig)
		want   string
	}{
		{
			name: "disallowed chat health url",
			mutate: func(_ *ComplianceConfig, c *ChatConfig, _ *EmbeddingConfig, _ *RerankConfig) {
				c.HealthURL = "https://evil.example.net/health"
			},
			want: "CHAT_HEALTH_URL",
		},
		{
			name: "non-https embedding health url",
			mutate: func(_ *ComplianceConfig, _ *ChatConfig, e *EmbeddingConfig, _ *RerankConfig) {
				e.HealthURL = "http://allowed.example.com/health"
			},
			want: "EMBEDDING_HEALTH_URL",
		},
		{
			name: "disallowed rerank health url",
			mutate: func(_ *ComplianceConfig, _ *ChatConfig, _ *EmbeddingConfig, r *RerankConfig) {
				r.HealthURL = "https://evil.example.net/rerank"
			},
			want: "RERANK_HEALTH_URL",
		},
		{
			name: "disallowed kms vault addr",
			mutate: func(comp *ComplianceConfig, _ *ChatConfig, _ *EmbeddingConfig, _ *RerankConfig) {
				comp.KMSVaultAddr = "https://evil.example.net:8200"
			},
			want: "KMS_VAULT_ADDR",
		},
		{
			name: "malformed kms vault addr",
			mutate: func(comp *ComplianceConfig, _ *ChatConfig, _ *EmbeddingConfig, _ *RerankConfig) {
				comp.KMSVaultAddr = "ftp://allowed.example.com:8200"
			},
			want: "KMS_VAULT_ADDR",
		},
		{
			name: "disallowed kms http endpoint",
			mutate: func(comp *ComplianceConfig, _ *ChatConfig, _ *EmbeddingConfig, _ *RerankConfig) {
				comp.KMSHTTPEndpoint = "https://evil.example.net:8443"
			},
			want: "KMS_HTTP_ENDPOINT",
		},
		{
			name: "malformed kms http endpoint",
			mutate: func(comp *ComplianceConfig, _ *ChatConfig, _ *EmbeddingConfig, _ *RerankConfig) {
				comp.KMSHTTPEndpoint = "not-a-url"
			},
			want: "KMS_HTTP_ENDPOINT",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comp := baseCompliance
			chat := validChat
			embed := validEmbed
			rerank := validRerank
			tc.mutate(&comp, &chat, &embed, &rerank)
			err := comp.Validate("production", chat, embed, rerank)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error naming %s, got %v", tc.want, err)
			}
		})
	}

	// Even with egress mode off, malformed KMS URLs fail validation when that KMS provider is active.
	badVault := ComplianceConfig{KMSProvider: "vault", KMSVaultAddr: "vault:8200", KMSVaultToken: "tok", KMSVaultKey: "kek", KMSTimeoutSec: 5}
	if err := badVault.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil || !strings.Contains(err.Error(), "KMS_VAULT_ADDR") {
		t.Fatalf("expected malformed KMS_VAULT_ADDR error, got %v", err)
	}
	badHTTP := ComplianceConfig{KMSProvider: "http", KMSHTTPEndpoint: "kms:8443", KMSTimeoutSec: 5}
	if err := badHTTP.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil || !strings.Contains(err.Error(), "KMS_HTTP_ENDPOINT") {
		t.Fatalf("expected malformed KMS_HTTP_ENDPOINT error, got %v", err)
	}
}

func TestComplianceKeyRotationAuditLegacyAndTablehouseTokenConfig(t *testing.T) {
	_, privHex1, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair 1: %v", err)
	}
	_, privHex2, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair 2: %v", err)
	}
	_, activePrivHex, activePubHex, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair active: %v", err)
	}

	env := map[string]string{
		"AUDIT_HMAC_KEY":                   "current-audit-hmac-secret-value-2026",
		"AUDIT_HMAC_KID":                   "hmac-v3",
		"AUDIT_HMAC_VERIFY_KEYS":           "hmac-v1=old-secret-one; hmac-v2=old-secret-two",
		"AUDIT_CHAIN_ALLOW_UNKEYED_LEGACY": "true",
		"KMS_VAULT_ALLOWED_KEYS":           "rag-kek-v1, rag-kek-v2",
		"KMS_VAULT_DERIVED":                "true",
		"KMS_HTTP_ALLOWED_KEYS":            "http-kek-v1,http-kek-v2",
		"CRYPTO_PROFILE":                   "sm",
		"CRYPTO_SM2_KEY_ID":                "sm2-v3",
		"CRYPTO_SM2_PRIVATE_KEY":           activePrivHex,
		"CRYPTO_SM2_PUBLIC_KEY":            activePubHex,
		"CRYPTO_SM2_PREVIOUS_KEYS":         "sm2-v1=" + privHex1 + "," + privHex2,
		"KMS_PROVIDER":                     "sm2",
		"TABLEHOUSE_AUTH_TOKEN":            "th-secret-token",
	}
	cfg := LoadFrom(lookupFrom(env))

	if cfg.TablehouseAuthToken != "th-secret-token" {
		t.Fatalf("TablehouseAuthToken = %q, want th-secret-token", cfg.TablehouseAuthToken)
	}
	if !cfg.Compliance.AuditChainAllowUnkeyedLegacy {
		t.Fatal("AuditChainAllowUnkeyedLegacy = false, want true")
	}
	if !cfg.Compliance.KMSVaultDerived {
		t.Fatal("KMSVaultDerived = false, want true")
	}
	if len(cfg.Compliance.KMSVaultAllowedKeys) != 2 || cfg.Compliance.KMSVaultAllowedKeys[0] != "rag-kek-v1" || cfg.Compliance.KMSVaultAllowedKeys[1] != "rag-kek-v2" {
		t.Fatalf("KMSVaultAllowedKeys = %#v", cfg.Compliance.KMSVaultAllowedKeys)
	}
	if len(cfg.Compliance.KMSHTTPAllowedKeys) != 2 || cfg.Compliance.KMSHTTPAllowedKeys[0] != "http-kek-v1" || cfg.Compliance.KMSHTTPAllowedKeys[1] != "http-kek-v2" {
		t.Fatalf("KMSHTTPAllowedKeys = %#v", cfg.Compliance.KMSHTTPAllowedKeys)
	}
	verifyKeys, err := ParseAuditHMACVerifyKeys(cfg.Compliance.AuditHMACVerifyKeys)
	if err != nil {
		t.Fatalf("ParseAuditHMACVerifyKeys: %v", err)
	}
	if string(verifyKeys["hmac-v1"]) != "old-secret-one" || string(verifyKeys["hmac-v2"]) != "old-secret-two" {
		t.Fatalf("unexpected verifyKeys: %#v", verifyKeys)
	}
	prevSigners, err := ParseSM2PreviousSigners(cfg.Compliance.CryptoSM2PreviousKeys)
	if err != nil {
		t.Fatalf("ParseSM2PreviousSigners: %v", err)
	}
	if len(prevSigners) != 2 || prevSigners[0].KeyID() != "sm2-v1" || prevSigners[1].KeyID() != "sm2-prev-2" || !prevSigners[0].CanSign() || !prevSigners[1].CanSign() {
		t.Fatalf("unexpected prevSigners: %#v", prevSigners)
	}
	if err := cfg.Compliance.Validate("production", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err != nil {
		t.Fatalf("valid SM2 key-rotation config rejected: %v", err)
	}

	// Default AUDIT_CHAIN_ALLOW_UNKEYED_LEGACY must be false.
	defaultCfg := LoadFrom(func(string) (string, bool) { return "", false })
	if defaultCfg.Compliance.AuditChainAllowUnkeyedLegacy {
		t.Fatal("default AuditChainAllowUnkeyedLegacy must be false")
	}

	// Malformed AUDIT_HMAC_VERIFY_KEYS must fail without leaking secret material.
	secretSentinel := "SUPER_SECRET_AUDIT_VERIFY_DO_NOT_LEAK"
	if _, err := ParseAuditHMACVerifyKeys("missing_equals_" + secretSentinel); err == nil || strings.Contains(err.Error(), secretSentinel) {
		t.Fatalf("expected error without leaking secret, got %v", err)
	}
	if _, err := ParseAuditHMACVerifyKeys("v1=a,v1=b"); err == nil {
		t.Fatal("expected duplicate AUDIT_HMAC_VERIFY_KEYS error")
	}

	// Malformed CRYPTO_SM2_PREVIOUS_KEYS must fail without leaking raw private key.
	sm2Sentinel := "SECRET_PREV_SM2_KEY_DO_NOT_LEAK"
	if _, err := ParseSM2PreviousSigners("sm2-v0=" + sm2Sentinel); err == nil || strings.Contains(err.Error(), sm2Sentinel) {
		t.Fatalf("expected SM2 previous key parse error without leaking key, got %v", err)
	}

	// Vault and HTTP invalid allowed keys fail ComplianceConfig.Validate.
	badVaultAllowed := ComplianceConfig{
		KMSProvider: "vault", KMSVaultAddr: "https://vault.example:8200", KMSVaultToken: "tok",
		KMSVaultKey: "kek", KMSVaultAllowedKeys: []string{"../escape"}, KMSTimeoutSec: 5,
	}
	if err := badVaultAllowed.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil {
		t.Fatal("expected invalid KMS_VAULT_ALLOWED_KEYS to fail validation")
	}
	badHTTPAllowed := ComplianceConfig{
		KMSProvider: "http", KMSHTTPEndpoint: "https://kms.example:8443",
		KMSHTTPAllowedKeys: []string{"bad key with spaces"}, KMSTimeoutSec: 5,
	}
	if err := badHTTPAllowed.Validate("development", ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err == nil {
		t.Fatal("expected invalid KMS_HTTP_ALLOWED_KEYS to fail validation")
	}
}

func TestModelEgressEnforceValidatesOIDCIssuerAtStartup(t *testing.T) {
	// 1. Disallowed OIDC_ISSUER fails fast in Config.Validate("api") when MODEL_EGRESS_MODE=enforce.
	env := productionAPIEnv()
	env["MODEL_EGRESS_MODE"] = "enforce"
	env["MODEL_EGRESS_ALLOWLIST"] = "api.example.com"
	env["MODEL_EGRESS_REQUIRE_HTTPS"] = "true"
	if err := LoadFrom(lookupFrom(env)).Validate("api"); err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") {
		t.Fatalf("expected MODEL_EGRESS_MODE=enforce rejection for disallowed OIDC_ISSUER, got %v", err)
	}

	// 2. Plain HTTP OIDC_ISSUER fails fast when MODEL_EGRESS_REQUIRE_HTTPS=true even if host is allowlisted.
	envHTTP := productionAPIEnv()
	envHTTP["MODEL_EGRESS_MODE"] = "enforce"
	envHTTP["MODEL_EGRESS_ALLOWLIST"] = "api.example.com,idp.example.com"
	envHTTP["MODEL_EGRESS_REQUIRE_HTTPS"] = "true"
	envHTTP["OIDC_ISSUER"] = "http://idp.example.com"
	if err := LoadFrom(lookupFrom(envHTTP)).Validate("api"); err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") {
		t.Fatalf("expected MODEL_EGRESS_REQUIRE_HTTPS rejection for HTTP OIDC_ISSUER, got %v", err)
	}

	// 3. Private/loopback OIDC_ISSUER fails fast when MODEL_EGRESS_DENY_PRIVATE_IPS=true.
	envPriv := productionAPIEnv()
	envPriv["MODEL_EGRESS_MODE"] = "enforce"
	envPriv["MODEL_EGRESS_DENY_PRIVATE_IPS"] = "true"
	envPriv["OIDC_ISSUER"] = "https://127.0.0.1:8443"
	if err := LoadFrom(lookupFrom(envPriv)).Validate("api"); err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") {
		t.Fatalf("expected MODEL_EGRESS_DENY_PRIVATE_IPS rejection for loopback OIDC_ISSUER, got %v", err)
	}

	// 4. Allowlisted HTTPS OIDC_ISSUER passes Config.Validate("api").
	envOK := productionAPIEnv()
	envOK["MODEL_EGRESS_MODE"] = "enforce"
	envOK["MODEL_EGRESS_ALLOWLIST"] = "api.example.com,idp.example.com"
	envOK["MODEL_EGRESS_REQUIRE_HTTPS"] = "true"
	if err := LoadFrom(lookupFrom(envOK)).Validate("api"); err != nil {
		t.Fatalf("allowlisted HTTPS OIDC_ISSUER should pass Validate(api), got %v", err)
	}

	// 5. Disabled OIDC is ignored even when OIDC_ISSUER is not allowlisted.
	envDisabled := productionAPIEnv()
	envDisabled["OIDC_ENABLED"] = "false"
	envDisabled["LOCAL_ADMIN_LOGIN_ENABLED"] = "true"
	envDisabled["MODEL_EGRESS_MODE"] = "enforce"
	envDisabled["MODEL_EGRESS_ALLOWLIST"] = "api.example.com"
	if err := LoadFrom(lookupFrom(envDisabled)).Validate("api"); err != nil {
		t.Fatalf("disabled OIDC must not fail egress validation, got %v", err)
	}

	// 6. Audit mode does not block startup for non-allowlisted OIDC_ISSUER.
	envAudit := productionAPIEnv()
	envAudit["MODEL_EGRESS_MODE"] = "audit"
	envAudit["MODEL_EGRESS_ALLOWLIST"] = "api.example.com"
	if err := LoadFrom(lookupFrom(envAudit)).Validate("api"); err != nil {
		t.Fatalf("audit mode should allow non-allowlisted OIDC_ISSUER, got %v", err)
	}
}
