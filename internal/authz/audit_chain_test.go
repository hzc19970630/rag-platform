package authz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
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
	if exp.Count != 5 || len(exp.SHA256) != 64 || len(exp.Signature) != 64 {
		t.Fatalf("unexpected jsonl export: count=%d sha=%s sig=%s", exp.Count, exp.SHA256, exp.Signature)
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
