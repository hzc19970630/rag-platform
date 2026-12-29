package persistence

import (
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestAuditChainSignerSHA256AndHMACProgressive(t *testing.T) {
	ts := time.Date(2026, 12, 29, 10, 20, 30, 123456789, time.UTC)
	entry := models.AuditLog{
		TenantID:     "t-1",
		ChainSeq:     1,
		PrevHash:     GenesisAuditHash,
		ActorID:      "u-1",
		Action:       "update_member",
		ResourceType: "membership",
		ResourceID:   "u-2",
		Allowed:      true,
		Reason:       "role=admin|injected:123",
		RequestID:    "req-1",
		IPAddress:    "10.0.0.1",
		UserAgent:    "test",
		CreatedAt:    ts,
	}

	shaSigner := NewAuditChainSigner("", "")
	hash, alg, kid := shaSigner.Sign(entry)
	if alg != AuditHashAlgSHA256 || kid != "" || len(hash) != 64 {
		t.Fatalf("unexpected sha256 sign: alg=%s kid=%s len=%d", alg, kid, len(hash))
	}
	entry.EntryHash = hash
	entry.HashAlg = alg
	entry.HashKID = kid

	// Microsecond truncation ensures Postgres TIMESTAMPTZ round-trip matches.
	entryPG := entry
	entryPG.CreatedAt = ts.Truncate(time.Microsecond)
	if ok, reason := shaSigner.VerifyEntry(entryPG); !ok {
		t.Fatalf("expected truncated PG timestamp to verify, got %s", reason)
	}

	// Tampering any field breaks verification.
	tampered := entryPG
	tampered.Reason = "role=viewer|injected:123"
	if ok, _ := shaSigner.VerifyEntry(tampered); ok {
		t.Fatalf("expected tampered reason to fail verification")
	}

	// Upgrading to HMAC verifies historical SHA-256 and signs new rows with HMAC.
	hmacSigner := NewAuditChainSigner("super-secret-hmac-key", "hmac-2026")
	if ok, reason := hmacSigner.VerifyEntry(entryPG); !ok {
		t.Fatalf("expected HMAC signer to verify historical sha256 row, got %s", reason)
	}
	entry2 := entryPG
	entry2.ChainSeq = 2
	entry2.PrevHash = entryPG.EntryHash
	h2, a2, k2 := hmacSigner.Sign(entry2)
	if a2 != AuditHashAlgHMACSHA256 || k2 != "hmac-2026" {
		t.Fatalf("unexpected hmac metadata: %s %s", a2, k2)
	}
	entry2.EntryHash, entry2.HashAlg, entry2.HashKID = h2, a2, k2
	if ok, reason := hmacSigner.VerifyEntry(entry2); !ok {
		t.Fatalf("expected hmac entry to verify, got %s", reason)
	}
	if ok, reason := shaSigner.VerifyEntry(entry2); ok || reason != "hmac_key_missing" {
		t.Fatalf("expected missing HMAC key error, got ok=%v reason=%s", ok, reason)
	}
}
