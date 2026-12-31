package authz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAuditChainTestDB(t *testing.T) (*gorm.DB, *Service) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.AuthorizationRevision{}, &models.KnowledgeBase{}, &models.KnowledgeBaseMember{},
		&models.Folder{}, &models.FolderACLEntry{},
		&models.AuditLog{}, &models.AuditChainHead{}, &models.AuditChainCheckpoint{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	persistence.InstallAuditChainCallbacks(db)
	persistence.ConfigureAuditChainSigner("", "")

	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-a", Name: "Tenant A", CreatedAt: now})
	db.Create(&models.Tenant{ID: "t-b", Name: "Tenant B", CreatedAt: now})
	db.Create(&models.User{ID: "u-owner", Email: "owner@a.test", DisplayName: "Owner", CreatedAt: now})
	db.Create(&models.User{ID: "u-viewer", Email: "viewer@a.test", DisplayName: "Viewer", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-a", UserID: "u-owner", Role: "owner", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-a", UserID: "u-viewer", Role: "viewer", CreatedAt: now})

	svc, err := NewService(NewPostgresStores(db))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return db, svc
}

func TestAuditChainVerifyTamperPurgeAndSignedExport(t *testing.T) {
	db, svc := openAuditChainTestDB(t)
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}
	viewer := Principal{TenantID: "t-a", SubjectID: "u-viewer", CredentialType: "session"}

	// Append 4 chained entries for tenant A and 1 for tenant B.
	for i := 0; i < 4; i++ {
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("create audit %d: %v", i, err)
		}
	}
	if err := db.Create(&models.AuditLog{
		TenantID: "t-b", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-b", Allowed: true, Reason: "other",
	}).Error; err != nil {
		t.Fatalf("create tenant b audit: %v", err)
	}

	// Viewer cannot verify or export.
	if _, err := svc.VerifyAuditChain(ctx, viewer); err == nil {
		t.Fatalf("expected viewer verify to be forbidden")
	}
	if _, err := svc.ExportAudit(ctx, viewer, AuditExportQuery{Format: "jsonl"}); err == nil {
		t.Fatalf("expected viewer export to be forbidden")
	}

	// Verify passes on untouched chain.
	res, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain: %v", err)
	}
	if !res.Valid || res.CheckedCount != 4 || res.FirstSeq != 1 || res.LastSeq != 4 {
		t.Fatalf("unexpected verify result: %+v", res)
	}

	// Signed JSONL export contains only tenant A rows (4 + 1 audit_verify = 5).
	exp, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl"})
	if err != nil {
		t.Fatalf("ExportAudit jsonl: %v", err)
	}
	if exp.Count != 5 || len(exp.SHA256) != 64 || len(exp.Signature) != 64 || exp.SignatureVersion != persistence.ExportSignatureVersion {
		t.Fatalf("unexpected jsonl export: count=%d sha=%s sig=%s ver=%s", exp.Count, exp.SHA256, exp.Signature, exp.SignatureVersion)
	}
	// v2 signing signs raw export body bytes directly (no double-hashing).
	if exp.Signature != exp.SHA256 || !persistence.DefaultAuditChainSigner().VerifyExportBytes(exp.Body, exp.Signature, exp.SignAlg, exp.SignKID) {
		t.Fatalf("v2 unkeyed audit export must sign raw body bytes without double-hashing: sha=%s sig=%s", exp.SHA256, exp.Signature)
	}
	lines := strings.Split(strings.TrimSpace(string(exp.Body)), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 jsonl lines, got %d", len(lines))
	}
	var first exportedAuditJSONL
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal jsonl line: %v", err)
	}
	if first.TenantID != "t-a" || first.ChainSeq != 1 || first.EntryHash == "" {
		t.Fatalf("unexpected exported row: %+v", first)
	}

	// CSV export neutralizes formula cells.
	_ = db.Create(&models.AuditLog{
		TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-csv", Allowed: true, Reason: "=HYPERLINK(1)",
	}).Error
	csvExp, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "csv"})
	if err != nil {
		t.Fatalf("ExportAudit csv: %v", err)
	}
	if !strings.Contains(string(csvExp.Body), "'=HYPERLINK(1)") {
		t.Fatalf("expected formula cell neutralization in csv export")
	}

	// Retention purge records checkpoint anchor so remaining chain still verifies!
	cutoff := time.Now().UTC().Add(time.Hour)
	purged, err := svc.PurgeAuditLogs(ctx, cutoff, 2)
	if err != nil || purged != 2 {
		t.Fatalf("PurgeAuditLogs: purged=%d err=%v", purged, err)
	}
	afterPurge, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain after purge: %v", err)
	}
	if !afterPurge.Valid || afterPurge.AnchorSeq == 0 {
		t.Fatalf("expected valid chain after checkpointed purge, got %+v", afterPurge)
	}

	// Direct tampering breaks verification at exact sequence number.
	if err := db.Exec("UPDATE audit_logs SET reason = 'tampered' WHERE tenant_id = 't-a' AND chain_seq = ?", afterPurge.LastSeq).Error; err != nil {
		t.Fatalf("tamper row: %v", err)
	}
	broken, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain after tamper: %v", err)
	}
	if broken.Valid || broken.BrokenAtSeq != afterPurge.LastSeq || broken.BrokenReason != "sha256_mismatch" {
		t.Fatalf("expected tamper detection at seq %d, got %+v", afterPurge.LastSeq, broken)
	}
}

func TestAuditChainRejectsAlgorithmDowngrade(t *testing.T) {
	db, svc := openAuditChainTestDB(t)
	t.Cleanup(func() { persistence.ConfigureAuditChainSigner("", "") })
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}

	// 1. Seed row 1 as historical unkeyed sha256, then switch to HMAC for row 2.
	persistence.ConfigureAuditChainSigner("", "")
	if err := db.Create(&models.AuditLog{
		TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "historical",
	}).Error; err != nil {
		t.Fatalf("create historical sha256 audit: %v", err)
	}
	persistence.ConfigureAuditChainSigner("hmac-secret-2026", "kid-1")
	if err := db.Create(&models.AuditLog{
		TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-2", Allowed: true, Reason: "keyed",
	}).Error; err != nil {
		t.Fatalf("create keyed hmac audit: %v", err)
	}

	// Default HMAC signer (AllowUnkeyedLegacy=false) rejects any unkeyed row (blocks full-chain rewrite attacks).
	strictRes, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain strict: %v", err)
	}
	if strictRes.Valid || strictRes.BrokenAtSeq != 1 || strictRes.BrokenReason != "alg_downgrade_rejected" {
		t.Fatalf("expected alg_downgrade_rejected at seq 1 under default HMAC signer, got %+v", strictRes)
	}

	// Explicit AllowUnkeyedLegacy=true allows monotonic sha256 -> hmac-sha256 upgrade.
	persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
		HMACKey:            "hmac-secret-2026",
		HMACKID:            "kid-1",
		AllowUnkeyedLegacy: true,
	})
	upgradeRes, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain opt-in legacy: %v", err)
	}
	if !upgradeRes.Valid {
		t.Fatalf("expected monotonic sha256 -> hmac-sha256 chain to verify with AllowUnkeyedLegacy=true, got %+v", upgradeRes)
	}

	// 2. Simulate DB attacker appending/rewriting a row after keyed rows using unkeyed sha256.
	var head models.AuditChainHead
	if err := db.First(&head, "tenant_id = ?", "t-a").Error; err != nil {
		t.Fatalf("load head: %v", err)
	}
	downgraded := models.AuditLog{
		TenantID:     "t-a",
		ActorID:      "u-owner",
		Action:       "write",
		ResourceType: "document",
		ResourceID:   "forged",
		Allowed:      true,
		Reason:       "forged-unkeyed",
		ChainSeq:     head.LastSeq + 1,
		PrevHash:     head.LastHash,
		CreatedAt:    time.Now().UTC().Truncate(time.Microsecond),
	}
	unkeyedSigner := persistence.NewAuditChainSigner("", "")
	downgraded.EntryHash, downgraded.HashAlg, downgraded.HashKID = unkeyedSigner.Sign(downgraded)
	// Insert directly via SQL to bypass the GORM sealing callback, mimicking a DB attacker.
	if err := db.Exec(
		"INSERT INTO audit_logs (tenant_id, actor_id, action, resource_type, resource_id, allowed, reason, request_id, ip_address, user_agent, chain_seq, prev_hash, entry_hash, hash_alg, hash_kid, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, '', '', '', ?, ?, ?, ?, ?, ?)",
		downgraded.TenantID, downgraded.ActorID, downgraded.Action, downgraded.ResourceType, downgraded.ResourceID,
		downgraded.Allowed, downgraded.Reason, downgraded.ChainSeq, downgraded.PrevHash, downgraded.EntryHash,
		downgraded.HashAlg, downgraded.HashKID, downgraded.CreatedAt,
	).Error; err != nil {
		t.Fatalf("insert forged unkeyed row: %v", err)
	}
	if err := db.Model(&models.AuditChainHead{}).Where("tenant_id = ?", "t-a").
		Updates(map[string]any{"last_seq": downgraded.ChainSeq, "last_hash": downgraded.EntryHash}).Error; err != nil {
		t.Fatalf("update head: %v", err)
	}

	// Even with AllowUnkeyedLegacy=true, monotonic enforcement MUST reject unkeyed rows after a keyed row!
	downgradeRes, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain downgrade: %v", err)
	}
	if downgradeRes.Valid || downgradeRes.BrokenAtSeq != downgraded.ChainSeq || downgradeRes.BrokenReason != "alg_downgrade_rejected" {
		t.Fatalf("expected monotonic alg_downgrade_rejected at seq %d, got %+v", downgraded.ChainSeq, downgradeRes)
	}
}

// Regression test for NEW-P0-3: advancing audit_chain_heads.anchor_seq without
// an immutable matching audit_chain_checkpoints row (or with a mismatched hash)
// MUST fail VerifyAuditChain closed and MUST NOT emit a HeadSignature.
func TestVerifyAuditChainRejectsForgedOrMismatchedAnchorCheckpoint(t *testing.T) {
	db, svc := openAuditChainTestDB(t)
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}

	for i := 0; i < 3; i++ {
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-1", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("create audit %d: %v", i, err)
		}
	}
	var head models.AuditChainHead
	if err := db.First(&head, "tenant_id = ?", "t-a").Error; err != nil {
		t.Fatalf("load head: %v", err)
	}

	// 1. Forged anchor_seq = last_seq with NO matching audit_chain_checkpoints row.
	if err := db.Model(&models.AuditChainHead{}).Where("tenant_id = ?", "t-a").
		Updates(map[string]any{"anchor_seq": head.LastSeq, "anchor_hash": head.LastHash}).Error; err != nil {
		t.Fatalf("forge head anchor: %v", err)
	}
	missingRes, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain missing checkpoint: %v", err)
	}
	if missingRes.Valid || missingRes.BrokenAtSeq != head.LastSeq || missingRes.BrokenReason != "missing_anchor_checkpoint" {
		t.Fatalf("expected missing_anchor_checkpoint at seq %d, got %+v", head.LastSeq, missingRes)
	}
	if missingRes.HeadSignature != "" {
		t.Fatalf("forged chain must not receive HeadSignature, got %q", missingRes.HeadSignature)
	}

	// 2. Checkpoint exists for anchor_seq, but its anchor_hash disagrees with head.AnchorHash.
	if err := db.Create(&models.AuditChainCheckpoint{
		ID: "acp-mismatch-1", TenantID: "t-a", PurgedUpTo: head.LastSeq,
		AnchorHash: "0000000000000000000000000000000000000000000000000000000000000000", PurgedCount: head.LastSeq,
		CreatedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed mismatched checkpoint: %v", err)
	}
	mismatchRes, err := svc.VerifyAuditChain(ctx, owner)
	if err != nil {
		t.Fatalf("VerifyAuditChain mismatched checkpoint: %v", err)
	}
	if mismatchRes.Valid || mismatchRes.BrokenAtSeq != head.LastSeq || mismatchRes.BrokenReason != "anchor_checkpoint_hash_mismatch" {
		t.Fatalf("expected anchor_checkpoint_hash_mismatch at seq %d, got %+v", head.LastSeq, mismatchRes)
	}
	if mismatchRes.HeadSignature != "" {
		t.Fatalf("mismatched checkpoint chain must not receive HeadSignature, got %q", mismatchRes.HeadSignature)
	}
}

func TestAuditChainExportV2SignsRawPayloadForHMACAndSM2(t *testing.T) {
	t.Cleanup(func() { persistence.ConfigureAuditChainSigner("", "") })
	ctx := context.Background()
	owner := Principal{TenantID: "t-a", SubjectID: "u-owner", CredentialType: "session"}

	t.Run("HMAC-SHA256 signs raw payload bytes", func(t *testing.T) {
		db, svc := openAuditChainTestDB(t)
		signer := persistence.ConfigureAuditChainSigner("audit-export-v2-hmac", "kid-v2")
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-hmac", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("create audit: %v", err)
		}
		exp, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl"})
		if err != nil {
			t.Fatalf("ExportAudit hmac: %v", err)
		}
		if exp.SignatureVersion != persistence.ExportSignatureVersion ||
			exp.DigestAlg != persistence.AuditHashAlgSHA256 ||
			exp.SHA256 != exp.Digest ||
			exp.SignAlg != persistence.AuditHashAlgHMACSHA256 ||
			exp.SignKID != "kid-v2" {
			t.Fatalf("unexpected v2 HMAC export metadata: %+v", exp)
		}
		if !signer.VerifyExportBytes(exp.Body, exp.Signature, exp.SignAlg, exp.SignKID) {
			t.Fatal("v2 HMAC audit export signature failed raw-payload verification")
		}
	})

	t.Run("SM2-SM3 signs raw payload bytes and omits SHA256", func(t *testing.T) {
		db, svc := openAuditChainTestDB(t)
		_, privHex, _, err := cryptoagile.GenerateSM2KeyPair()
		if err != nil {
			t.Fatalf("GenerateSM2KeyPair: %v", err)
		}
		sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
			KeyID:      "sm2-audit-v2",
			PrivateKey: privHex,
		})
		if err != nil {
			t.Fatalf("NewSM2Signer: %v", err)
		}
		signer := persistence.ConfigureAuditChainSignerWithOptions(persistence.AuditChainSignerOptions{
			Profile:   cryptoagile.ProfileSM,
			SM2Signer: sm2Signer,
		})
		if err := db.Create(&models.AuditLog{
			TenantID: "t-a", ActorID: "u-owner", Action: "write", ResourceType: "document", ResourceID: "doc-sm2", Allowed: true, Reason: "ok",
		}).Error; err != nil {
			t.Fatalf("create audit: %v", err)
		}
		exp, err := svc.ExportAudit(ctx, owner, AuditExportQuery{Format: "jsonl"})
		if err != nil {
			t.Fatalf("ExportAudit sm2: %v", err)
		}
		if exp.SignatureVersion != persistence.ExportSignatureVersion ||
			exp.DigestAlg != persistence.AuditHashAlgSM3 ||
			exp.SHA256 != "" ||
			exp.SignAlg != persistence.AuditSignAlgSM2SM3 ||
			exp.SignKID != "sm2-audit-v2" {
			t.Fatalf("unexpected v2 SM2 export metadata: %+v", exp)
		}
		if !signer.VerifyExportBytes(exp.Body, exp.Signature, exp.SignAlg, exp.SignKID) {
			t.Fatal("v2 SM2-SM3 audit export signature failed raw-payload verification")
		}
	})
}
