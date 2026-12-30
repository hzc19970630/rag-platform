package confighealth

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestConfigHealthSMProfileChecks(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	svc := NewService(Options{
		AppEnv:                  "production",
		CryptoProfile:           "sm",
		CredentialCipher:        "sm4-gcm",
		ObjectCipher:            "sm4-gcm-v1",
		SM2SigningEnabled:       true,
		SM2KeyID:                "sm2-prod-v1",
		SM2PublicKeyFingerprint: "sm3:0123456789abcdef0123456789abcdef",
		KMSProvider:             "sm2",
		KMSKeyID:                "sm2-prod-v1",
		S3SSEMode:               "sm4",
		ModelEgressMode:         "enforce",
		AuditHMACSet:            true,
	})

	cp := svc.cryptoProfileCheck(now)
	if cp.Status != StatusOK || !strings.Contains(cp.Detail, "profile=sm") || !strings.Contains(cp.Detail, "sm4-gcm-v1") {
		t.Fatalf("unexpected cryptoProfileCheck: %+v", cp)
	}
	kms := svc.kmsCheck(context.Background(), now)
	if kms.Status != StatusOK || !strings.Contains(kms.Detail, "provider=sm2") {
		t.Fatalf("unexpected kmsCheck: %+v", kms)
	}
	sse := svc.storageEncryptionCheck(now)
	if sse.Status != StatusOK || !strings.Contains(sse.Detail, "sm4") {
		t.Fatalf("unexpected storageEncryptionCheck: %+v", sse)
	}
	audit := svc.auditChainCheck(context.Background(), "", now)
	if audit.Status != StatusOK || !strings.Contains(audit.Detail, "hmac-sm3+sm2-sm3") {
		t.Fatalf("unexpected auditChainCheck: %+v", audit)
	}
}
