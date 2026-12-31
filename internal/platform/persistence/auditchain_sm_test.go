package persistence

import (
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestAuditChainSignerSM3HMACSM3AndMixedHistory(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	entry1 := models.AuditLog{
		TenantID:     "tenant-gm",
		ChainSeq:     1,
		PrevHash:     GenesisAuditHash,
		ActorID:      "admin-1",
		Action:       "document_upload",
		ResourceType: "document",
		ResourceID:   "doc-1",
		Allowed:      true,
		CreatedAt:    now,
	}

	// Row 1 sealed under historical standard SHA-256.
	stdSigner := NewAuditChainSigner("", "")
	h1, alg1, kid1 := stdSigner.Sign(entry1)
	if alg1 != AuditHashAlgSHA256 || kid1 != "" || len(h1) != 64 {
		t.Fatalf("unexpected standard sign: alg=%s kid=%s len=%d", alg1, kid1, len(h1))
	}
	entry1.EntryHash, entry1.HashAlg, entry1.HashKID = h1, alg1, kid1

	// Row 2 sealed under SM3 (no HMAC).
	entry2 := entry1
	entry2.ChainSeq = 2
	entry2.PrevHash = entry1.EntryHash
	entry2.Action = "kb_query"
	sm3Signer := NewAuditChainSignerWithOptions(AuditChainSignerOptions{Profile: cryptoagile.ProfileSM})
	h2, alg2, kid2 := sm3Signer.Sign(entry2)
	if alg2 != AuditHashAlgSM3 || kid2 != "" || len(h2) != 64 {
		t.Fatalf("unexpected sm3 sign: alg=%s kid=%s len=%d", alg2, kid2, len(h2))
	}
	entry2.EntryHash, entry2.HashAlg, entry2.HashKID = h2, alg2, kid2

	// Row 3 sealed under HMAC-SM3 + SM2 export/head signing.
	_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      "sm2-audit-v1",
		PrivateKey: privHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	fullSM := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		HMACKey:   "gm-hmac-secret-key",
		HMACKID:   "hmac-sm3-v1",
		SM2Signer: sm2Signer,
	})
	if fullSM.Algorithm() != AuditHashAlgHMACSM3 || !fullSM.SM2SigningEnabled() {
		t.Fatalf("unexpected fullSM state: alg=%s sm2=%v", fullSM.Algorithm(), fullSM.SM2SigningEnabled())
	}

	entry3 := entry2
	entry3.ChainSeq = 3
	entry3.PrevHash = entry2.EntryHash
	entry3.Action = "kms_rotate"
	h3, alg3, kid3 := fullSM.Sign(entry3)
	if alg3 != AuditHashAlgHMACSM3 || kid3 != "hmac-sm3-v1" || len(h3) != 64 {
		t.Fatalf("unexpected hmac-sm3 sign: alg=%s kid=%s len=%d", alg3, kid3, len(h3))
	}
	entry3.EntryHash, entry3.HashAlg, entry3.HashKID = h3, alg3, kid3

	// Default HMAC-configured signer rejects unkeyed sha256 and sm3 downgrade rows,
	// while accepting keyed hmac-sm3 rows.
	for i, row := range []models.AuditLog{entry1, entry2} {
		if ok, reason := fullSM.VerifyEntry(row); ok || reason != "alg_downgrade_rejected" {
			t.Fatalf("default HMAC signer must reject unkeyed row %d (%s), got ok=%v reason=%q", i+1, row.HashAlg, ok, reason)
		}
	}
	if ok, reason := fullSM.VerifyEntry(entry3); !ok {
		t.Fatalf("row 3 (hmac-sm3) failed verification: %s", reason)
	}

	// Explicit AllowUnkeyedLegacy opt-in verifies mixed historical sha256 + sm3 + hmac-sm3 rows.
	fullSMLegacy := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile:            cryptoagile.ProfileSM,
		HMACKey:            "gm-hmac-secret-key",
		HMACKID:            "hmac-sm3-v1",
		SM2Signer:          sm2Signer,
		AllowUnkeyedLegacy: true,
	})
	for i, row := range []models.AuditLog{entry1, entry2, entry3} {
		if ok, reason := fullSMLegacy.VerifyEntry(row); !ok {
			t.Fatalf("row %d (%s) failed opt-in legacy verification: %s", i+1, row.HashAlg, reason)
		}
	}

	// Tampered SM3 / HMAC-SM3 entries must fail verification.
	tampered := entry2
	tampered.Reason = "tampered"
	if ok, reason := fullSMLegacy.VerifyEntry(tampered); ok || reason != "sm3_mismatch" {
		t.Fatalf("expected sm3_mismatch, got ok=%v reason=%q", ok, reason)
	}
	tampered3 := entry3
	tampered3.Allowed = false
	if ok, reason := fullSM.VerifyEntry(tampered3); ok || reason != "hmac_sm3_mismatch" {
		t.Fatalf("expected hmac_sm3_mismatch, got ok=%v reason=%q", ok, reason)
	}

	// SM2-SM3 export signature and chain-head attestation.
	exportPayload := []byte("sm3-export-digest-payload")
	sig, sigAlg, sigKID := fullSM.SignExportPayload(exportPayload)
	if sigAlg != AuditSignAlgSM2SM3 || sigKID != "sm2-audit-v1" || !sm2Signer.VerifyHex(exportPayload, sig, sigKID) {
		t.Fatalf("SM2 export signature invalid: alg=%s kid=%s", sigAlg, sigKID)
	}
	headSig, headAlg, headKID := fullSM.SignChainHead("tenant-gm", 3, entry3.EntryHash)
	if headAlg != AuditSignAlgSM2SM3 || headKID != "sm2-audit-v1" {
		t.Fatalf("unexpected head attestation: alg=%s kid=%s", headAlg, headKID)
	}
	if !fullSM.VerifyChainHead("tenant-gm", 3, entry3.EntryHash, headSig, headKID) {
		t.Fatalf("VerifyChainHead failed on valid attestation")
	}
	if fullSM.VerifyChainHead("tenant-gm", 4, entry3.EntryHash, headSig, headKID) {
		t.Fatalf("VerifyChainHead accepted mismatched sequence")
	}

	// Unified v2 SignExportBytes / VerifyExportBytes across SM3, HMAC-SM3, and SM2-SM3.
	rawExport := []byte("{\"tenantId\":\"tenant-gm\",\"chainSeq\":1}\n")
	wantSM3 := cryptoagile.DigestHex(cryptoagile.ProfileSM, rawExport)

	sm3Exp, err := sm3Signer.SignExportBytes(rawExport)
	if err != nil {
		t.Fatalf("SignExportBytes(sm3): %v", err)
	}
	if sm3Exp.DigestAlg != AuditHashAlgSM3 || sm3Exp.Digest != wantSM3 || sm3Exp.SHA256 != "" ||
		sm3Exp.Signature != wantSM3 || sm3Exp.SignAlg != AuditHashAlgSM3 || sm3Exp.SignatureVersion != ExportSignatureVersion {
		t.Fatalf("unexpected sm3 SignExportBytes: %+v", sm3Exp)
	}
	if !sm3Signer.VerifyExportBytes(rawExport, sm3Exp.Signature, sm3Exp.SignAlg, sm3Exp.SignKID) {
		t.Fatal("VerifyExportBytes failed for unkeyed sm3")
	}

	hmacSM := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile: cryptoagile.ProfileSM,
		HMACKey: "gm-hmac-secret-key",
		HMACKID: "hmac-sm3-v1",
	})
	hmacSMExp, err := hmacSM.SignExportBytes(rawExport)
	if err != nil {
		t.Fatalf("SignExportBytes(hmac-sm3): %v", err)
	}
	wantHMACSM3 := cryptoagile.MACHex(cryptoagile.ProfileSM, []byte("gm-hmac-secret-key"), rawExport)
	if hmacSMExp.Signature != wantHMACSM3 || hmacSMExp.SignAlg != AuditHashAlgHMACSM3 ||
		hmacSMExp.SignKID != "hmac-sm3-v1" || hmacSMExp.SHA256 != "" || hmacSMExp.SignatureVersion != ExportSignatureVersion {
		t.Fatalf("unexpected hmac-sm3 SignExportBytes: %+v", hmacSMExp)
	}
	if !hmacSM.VerifyExportBytes(rawExport, hmacSMExp.Signature, hmacSMExp.SignAlg, hmacSMExp.SignKID) {
		t.Fatal("VerifyExportBytes failed for hmac-sm3")
	}

	sm2Exp, err := fullSM.SignExportBytes(rawExport)
	if err != nil {
		t.Fatalf("SignExportBytes(sm2-sm3): %v", err)
	}
	if sm2Exp.DigestAlg != AuditHashAlgSM3 || sm2Exp.Digest != wantSM3 || sm2Exp.SHA256 != "" ||
		sm2Exp.SignAlg != AuditSignAlgSM2SM3 || sm2Exp.SignKID != "sm2-audit-v1" || sm2Exp.SignatureVersion != ExportSignatureVersion {
		t.Fatalf("unexpected sm2-sm3 SignExportBytes: %+v", sm2Exp)
	}
	if !fullSM.VerifyExportBytes(rawExport, sm2Exp.Signature, sm2Exp.SignAlg, sm2Exp.SignKID) {
		t.Fatal("VerifyExportBytes failed for sm2-sm3")
	}
	if fullSM.VerifyExportBytes([]byte("tampered"), sm2Exp.Signature, sm2Exp.SignAlg, sm2Exp.SignKID) {
		t.Fatal("VerifyExportBytes accepted tampered payload for sm2-sm3")
	}

	// Algorithm-downgrade defense under SM2:
	// 1. SM2-only signer rejects unkeyed sha256/sm3 AND HMAC algorithms (even if historical verify keys exist).
	sm2Only := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		SM2Signer: sm2Signer,
		HMACVerifyKeys: map[string][]byte{
			"hmac-sm3-v1": []byte("gm-hmac-secret-key"),
		},
	})
	wantSHA := cryptoagile.DigestHex(cryptoagile.ProfileStandard, rawExport)
	if !sm2Only.VerifyExportBytes(rawExport, sm2Exp.Signature, sm2Exp.SignAlg, sm2Exp.SignKID) {
		t.Fatal("sm2-only signer failed to verify valid sm2-sm3 signature")
	}
	if sm2Only.VerifyExportBytes(rawExport, wantSM3, AuditHashAlgSM3, "") {
		t.Fatal("sm2-only signer must reject unkeyed sm3 downgrade by default")
	}
	if sm2Only.VerifyExportBytes(rawExport, wantSHA, AuditHashAlgSHA256, "") {
		t.Fatal("sm2-only signer must reject unkeyed sha256 downgrade by default")
	}
	if sm2Only.VerifyExportBytes(rawExport, hmacSMExp.Signature, AuditHashAlgHMACSM3, hmacSMExp.SignKID) {
		t.Fatal("sm2-only signer without active HMAC must reject hmac-sm3 downgrade")
	}
	wantHMACSHA := cryptoagile.MACHex(cryptoagile.ProfileStandard, []byte("gm-hmac-secret-key"), rawExport)
	if sm2Only.VerifyExportBytes(rawExport, wantHMACSHA, AuditHashAlgHMACSHA256, "hmac-sm3-v1") {
		t.Fatal("sm2-only signer without active HMAC must reject hmac-sha256 downgrade")
	}

	// 2. Public-key-only SM2 verifier also rejects unkeyed and HMAC downgrades.
	sm2PubOnly, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:     "sm2-audit-v1",
		PublicKey: sm2Signer.PublicKeyHex(),
	})
	if err != nil {
		t.Fatalf("NewSM2Signer(pubOnly): %v", err)
	}
	sm2Verifier := NewAuditChainSignerWithOptions(AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		SM2Signer: sm2PubOnly,
	})
	if !sm2Verifier.VerifyExportBytes(rawExport, sm2Exp.Signature, sm2Exp.SignAlg, sm2Exp.SignKID) {
		t.Fatal("public-key-only SM2 verifier failed to verify valid sm2-sm3 signature")
	}
	if sm2Verifier.VerifyExportBytes(rawExport, wantSM3, AuditHashAlgSM3, "") ||
		sm2Verifier.VerifyExportBytes(rawExport, wantSHA, AuditHashAlgSHA256, "") {
		t.Fatal("public-key-only SM2 verifier must reject unkeyed digest downgrade")
	}

	// 3. SM2 + HMAC signer rejects unkeyed sha256/sm3 by default, allows them only with AllowUnkeyedLegacy=true.
	if fullSM.VerifyExportBytes(rawExport, wantSM3, AuditHashAlgSM3, "") ||
		fullSM.VerifyExportBytes(rawExport, wantSHA, AuditHashAlgSHA256, "") {
		t.Fatal("SM2+HMAC signer must reject unkeyed digest downgrade by default")
	}
	if !fullSMLegacy.VerifyExportBytes(rawExport, wantSM3, AuditHashAlgSM3, "") {
		t.Fatal("SM2+HMAC signer with AllowUnkeyedLegacy=true should accept legacy unkeyed sm3")
	}
}
