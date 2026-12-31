package legalhold

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
)

func TestEDiscoverySMProfileManifestAndDownloadToken(t *testing.T) {
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      "sm2-ed-v1",
		PrivateKey: privHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
		Profile:   cryptoagile.ProfileSM,
		SM2Signer: sm2Signer,
	})

	svc := &Service{signingKey: []byte("ediscovery-sm-signing-key-32bytes")}
	tok, err := svc.signDownloadToken(downloadTokenClaims{
		ExportID:  "ed-1",
		TenantID:  "t-sm",
		SubjectID: "u-1",
		ExpiresAt: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("signDownloadToken(sm): %v", err)
	}
	claims, err := svc.verifyDownloadToken(tok)
	if err != nil || claims.ExportID != "ed-1" || claims.TenantID != "t-sm" {
		t.Fatalf("verifyDownloadToken(sm) failed: claims=%+v err=%v", claims, err)
	}
	if _, err := svc.verifyDownloadToken(tok + "x"); err == nil {
		t.Fatalf("expected tampered SM download token to be rejected")
	}

	b, err := newZipBundleBuilder(time.Now().UTC(), DefaultMaxExportBundleBytes)
	if err != nil {
		t.Fatalf("newZipBundleBuilder: %v", err)
	}
	defer b.cleanup()
	d1, err := b.writeBytes("scope.json", []byte(`{"case":"GM-01"}`))
	if err != nil || d1 != cryptoagile.DigestHex(cryptoagile.ProfileSM, []byte(`{"case":"GM-01"}`)) {
		t.Fatalf("writeBytes SM3 digest mismatch: got %s err=%v", d1, err)
	}
	d2, err := b.writeStream("doc.txt", bytes.NewReader([]byte("sm3-stream-payload")))
	if err != nil || d2 != cryptoagile.DigestHex(cryptoagile.ProfileSM, []byte("sm3-stream-payload")) {
		t.Fatalf("writeStream SM3 digest mismatch: got %s err=%v", d2, err)
	}
	if err := b.close(); err != nil {
		t.Fatalf("bundle close: %v", err)
	}
	zr, err := zip.OpenReader(b.path)
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("open zip: len=%d err=%v", len(zr.File), err)
	}
	defer zr.Close()
	for _, entry := range b.entries {
		if entry.DigestAlg != cryptoagile.DigestAlgSM3 || entry.SHA256 != "" {
			t.Fatalf("expected SM3-only manifest entry under sm profile, got %+v", entry)
		}
	}
	rc, _ := zr.File[0].Open()
	raw, _ := io.ReadAll(rc)
	_ = rc.Close()
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed["case"] != "GM-01" {
		t.Fatalf("unexpected zipped scope.json: %s", raw)
	}
}
