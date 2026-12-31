package legalhold

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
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

func TestEDiscoveryBundleManifestSigJSONStandardHMACAndSM2(t *testing.T) {
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})

	runBundleExport := func(t *testing.T) map[string][]byte {
		t.Helper()
		f := newHoldFixture(t)
		ctx := context.Background()
		ownerA := p("tenant-a", "owner-a", "session")
		exp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
		if err != nil {
			t.Fatalf("CreateExport: %v", err)
		}
		if err := f.service.ProcessExport(ctx, "tenant-a", exp.ID); err != nil {
			t.Fatalf("ProcessExport: %v", err)
		}
		link, err := f.service.IssueDownloadLink(ctx, ownerA, exp.ID)
		if err != nil {
			t.Fatalf("IssueDownloadLink: %v", err)
		}
		parsedURL, _ := url.Parse(link.DownloadURL)
		dl, err := f.service.OpenExportDownload(ctx, ownerA, exp.ID, parsedURL.Query().Get("token"))
		if err != nil {
			t.Fatalf("OpenExportDownload: %v", err)
		}
		zipBytes, err := io.ReadAll(dl.Body)
		_ = dl.Body.Close()
		if err != nil {
			t.Fatalf("read zip: %v", err)
		}
		zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
		if err != nil {
			t.Fatalf("zip.NewReader: %v", err)
		}
		files := make(map[string][]byte, len(zr.File))
		for _, zf := range zr.File {
			rc, err := zf.Open()
			if err != nil {
				t.Fatalf("open %s: %v", zf.Name, err)
			}
			data, _ := io.ReadAll(rc)
			_ = rc.Close()
			files[zf.Name] = data
		}
		return files
	}

	t.Run("SM profile with SM2 writes and verifies v2 manifest.sig.json", func(t *testing.T) {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
		_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
		if err != nil {
			t.Fatalf("GenerateSM2KeyPair: %v", err)
		}
		sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
			KeyID:      "sm2-bundle-v2",
			PrivateKey: privHex,
		})
		if err != nil {
			t.Fatalf("NewSM2Signer: %v", err)
		}
		signer := persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
			Profile:   cryptoagile.ProfileSM,
			SM2Signer: sm2Signer,
		})

		files := runBundleExport(t)
		manifestBytes, ok := files["manifest.sm3"]
		if !ok {
			t.Fatalf("missing manifest.sm3 in SM bundle")
		}
		sigRaw, ok := files["manifest.sig.json"]
		if !ok {
			t.Fatalf("missing manifest.sig.json in SM2-signed bundle")
		}
		if strings.Contains(string(manifestBytes), "manifest.sig.json") {
			t.Fatalf("manifest.sig.json must never be listed inside manifest.sm3")
		}
		var sigDoc map[string]string
		if err := json.Unmarshal(sigRaw, &sigDoc); err != nil {
			t.Fatalf("decode manifest.sig.json: %v", err)
		}
		wantDigest := cryptoagile.DigestHex(cryptoagile.ProfileSM, manifestBytes)
		if sigDoc["schemaVersion"] != persistence.ExportSignatureVersion ||
			sigDoc["signingInput"] != persistence.ExportSigningInputPayload ||
			sigDoc["target"] != "manifest.sm3" ||
			sigDoc["digestAlg"] != persistence.AuditHashAlgSM3 ||
			sigDoc["digest"] != wantDigest ||
			sigDoc["algorithm"] != persistence.AuditSignAlgSM2SM3 ||
			sigDoc["keyId"] != "sm2-bundle-v2" {
			t.Fatalf("unexpected manifest.sig.json fields: %+v", sigDoc)
		}
		if !signer.VerifyExportBytes(manifestBytes, sigDoc["signature"], sigDoc["algorithm"], sigDoc["keyId"]) {
			t.Fatalf("SM2 signature in manifest.sig.json failed cryptographic verification")
		}
		if signer.VerifyExportBytes(append(append([]byte(nil), manifestBytes...), 'x'), sigDoc["signature"], sigDoc["algorithm"], sigDoc["keyId"]) {
			t.Fatalf("SM2 signature unexpectedly verified tampered manifest bytes")
		}
	})

	t.Run("Standard profile with HMAC writes and verifies v2 manifest.sig.json", func(t *testing.T) {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		signer := persistence.ConfigureAuditChainSigner("std-ediscovery-hmac-secret", "hmac-ed-v2")

		files := runBundleExport(t)
		manifestBytes, ok := files["manifest.sha256"]
		if !ok {
			t.Fatalf("missing manifest.sha256 in standard bundle")
		}
		sigRaw, ok := files["manifest.sig.json"]
		if !ok {
			t.Fatalf("missing manifest.sig.json in HMAC-signed standard bundle")
		}
		if strings.Contains(string(manifestBytes), "manifest.sig.json") {
			t.Fatalf("manifest.sig.json must never be listed inside manifest.sha256")
		}
		var sigDoc map[string]string
		if err := json.Unmarshal(sigRaw, &sigDoc); err != nil {
			t.Fatalf("decode manifest.sig.json: %v", err)
		}
		wantDigest := cryptoagile.DigestHex(cryptoagile.ProfileStandard, manifestBytes)
		if sigDoc["schemaVersion"] != persistence.ExportSignatureVersion ||
			sigDoc["signingInput"] != persistence.ExportSigningInputPayload ||
			sigDoc["target"] != "manifest.sha256" ||
			sigDoc["digestAlg"] != persistence.AuditHashAlgSHA256 ||
			sigDoc["digest"] != wantDigest ||
			sigDoc["algorithm"] != persistence.AuditHashAlgHMACSHA256 ||
			sigDoc["keyId"] != "hmac-ed-v2" {
			t.Fatalf("unexpected standard HMAC manifest.sig.json fields: %+v", sigDoc)
		}
		if !signer.VerifyExportBytes(manifestBytes, sigDoc["signature"], sigDoc["algorithm"], sigDoc["keyId"]) {
			t.Fatalf("HMAC-SHA256 signature in manifest.sig.json failed cryptographic verification")
		}
	})
}

func TestEDiscoveryDownloadDigestAlgSurvivesProfileSwitch(t *testing.T) {
	t.Cleanup(func() {
		cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
		persistence.ConfigureAuditChainSigner("", "")
	})

	f := newHoldFixture(t)
	ctx := context.Background()
	ownerA := p("tenant-a", "owner-a", "session")

	// 1. Create and process export under standard profile (SHA-256).
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
	persistence.ConfigureAuditChainSigner("", "")
	stdExp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport(std): %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", stdExp.ID); err != nil {
		t.Fatalf("ProcessExport(std): %v", err)
	}
	stdView, err := f.service.GetExport(ctx, ownerA, stdExp.ID)
	if err != nil {
		t.Fatalf("GetExport(std): %v", err)
	}
	if got := stdView.ScopeDeclaration["digestAlg"]; got != cryptoagile.DigestAlgSHA256 {
		t.Fatalf("standard export scopeDeclaration.digestAlg = %v, want %q", got, cryptoagile.DigestAlgSHA256)
	}

	// 2. Switch global profile to SM and download the previously created standard bundle.
	//    It MUST still report sha256 rather than drifting to sm3!
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	link, err := f.service.IssueDownloadLink(ctx, ownerA, stdExp.ID)
	if err != nil {
		t.Fatalf("IssueDownloadLink(std under sm): %v", err)
	}
	parsedURL, _ := url.Parse(link.DownloadURL)
	dl, err := f.service.OpenExportDownload(ctx, ownerA, stdExp.ID, parsedURL.Query().Get("token"))
	if err != nil {
		t.Fatalf("OpenExportDownload(std under sm): %v", err)
	}
	zipBytes, err := io.ReadAll(dl.Body)
	_ = dl.Body.Close()
	if err != nil {
		t.Fatalf("read standard zip under sm: %v", err)
	}
	if dl.DigestAlg != cryptoagile.DigestAlgSHA256 {
		t.Fatalf("standard bundle downloaded after switching to sm reported DigestAlg=%q, want %q", dl.DigestAlg, cryptoagile.DigestAlgSHA256)
	}
	if want := cryptoagile.DigestHex(cryptoagile.ProfileStandard, zipBytes); dl.BundleSHA256 != want {
		t.Fatalf("standard bundle digest = %q, want sha256 %q", dl.BundleSHA256, want)
	}

	// 3. Reverse direction: create under SM profile, switch global profile back to standard -> still reports sm3!
	smExp, err := f.service.CreateExport(ctx, ownerA, CreateExportInput{KnowledgeBaseID: "kb-a"})
	if err != nil {
		t.Fatalf("CreateExport(sm): %v", err)
	}
	if err := f.service.ProcessExport(ctx, "tenant-a", smExp.ID); err != nil {
		t.Fatalf("ProcessExport(sm): %v", err)
	}
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileStandard)
	smLink, err := f.service.IssueDownloadLink(ctx, ownerA, smExp.ID)
	if err != nil {
		t.Fatalf("IssueDownloadLink(sm under std): %v", err)
	}
	smURL, _ := url.Parse(smLink.DownloadURL)
	smDL, err := f.service.OpenExportDownload(ctx, ownerA, smExp.ID, smURL.Query().Get("token"))
	if err != nil {
		t.Fatalf("OpenExportDownload(sm under std): %v", err)
	}
	smZipBytes, err := io.ReadAll(smDL.Body)
	_ = smDL.Body.Close()
	if err != nil {
		t.Fatalf("read sm zip under std: %v", err)
	}
	if smDL.DigestAlg != cryptoagile.DigestAlgSM3 {
		t.Fatalf("sm bundle downloaded after switching to standard reported DigestAlg=%q, want %q", smDL.DigestAlg, cryptoagile.DigestAlgSM3)
	}
	if want := cryptoagile.DigestHex(cryptoagile.ProfileSM, smZipBytes); smDL.BundleSHA256 != want {
		t.Fatalf("sm bundle digest = %q, want sm3 %q", smDL.BundleSHA256, want)
	}

	// 4. Legacy row lacking digestAlg in scope_declaration falls back to active DefaultProfile.
	if err := f.db.Model(&models.EDiscoveryExport{}).Where("id = ?", stdExp.ID).
		Update("scope_declaration", `{"exportId":"legacy"}`).Error; err != nil {
		t.Fatalf("clear digestAlg on legacy row: %v", err)
	}
	cryptoagile.SetDefaultProfile(cryptoagile.ProfileSM)
	legacyLink, err := f.service.IssueDownloadLink(ctx, ownerA, stdExp.ID)
	if err != nil {
		t.Fatalf("IssueDownloadLink(legacy): %v", err)
	}
	legacyURL, _ := url.Parse(legacyLink.DownloadURL)
	legacyDL, err := f.service.OpenExportDownload(ctx, ownerA, stdExp.ID, legacyURL.Query().Get("token"))
	if err != nil {
		t.Fatalf("OpenExportDownload(legacy): %v", err)
	}
	_ = legacyDL.Body.Close()
	if legacyDL.DigestAlg != cryptoagile.DigestAlgSM3 {
		t.Fatalf("legacy row lacking digestAlg got %q, want fallback %q", legacyDL.DigestAlg, cryptoagile.DigestAlgSM3)
	}
}
