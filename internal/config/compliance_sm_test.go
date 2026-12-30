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
