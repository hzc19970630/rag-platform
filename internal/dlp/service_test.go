package dlp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDLPServiceCRUDStagesAndAudit(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.User{ID: "u-viewer", Email: "v@fin.test", DisplayName: "Viewer", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-viewer", Role: "viewer", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-1", OwnerID: "u-admin", Name: "KB1", CreatedAt: now, UpdatedAt: now})

	svc := NewService(db, nil)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}
	viewer := authz.Principal{TenantID: "t-1", SubjectID: "u-viewer"}

	if _, err := svc.ListPolicies(ctx, viewer); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected viewer forbidden, got %v", err)
	}
	// API keys owned by tenant admins must be rejected on DLP admin APIs.
	adminAPIKey := authz.Principal{TenantID: "t-1", SubjectID: "u-admin", CredentialType: "api_key", Capabilities: []string{"knowledge_base:read", "knowledge_base:write"}}
	if _, err := svc.ListPolicies(ctx, adminAPIKey); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key ListPolicies forbidden, got %v", err)
	}
	if _, err := svc.UpsertPolicy(ctx, adminAPIKey, UpsertInput{Enabled: true, Mode: ModeMask}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key UpsertPolicy forbidden, got %v", err)
	}
	if err := svc.DeletePolicy(ctx, adminAPIKey, "any"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key DeletePolicy forbidden, got %v", err)
	}
	if _, err := svc.DryRun(ctx, adminAPIKey, "", "13812345678", nil); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("expected api_key DryRun forbidden, got %v", err)
	}

	// Upsert tenant default mask policy.
	saved, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeMask, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
		CustomRules: []CustomRuleConfig{{Name: "cust", Pattern: `CUST-\d{4}`, Action: ActionRedact, Enabled: true}},
	})
	if err != nil || !saved.Enabled || saved.ID == "" {
		t.Fatalf("UpsertPolicy default: %+v %v", saved, err)
	}
	// Update existing tenant default.
	saved2, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled: true, Mode: ModeMask, ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: true,
	})
	if err != nil || saved2.ID != saved.ID {
		t.Fatalf("Update existing default: %+v %v", saved2, err)
	}

	// Upsert KB override in block mode.
	kbPol, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		KnowledgeBaseID: "kb-1", Enabled: true, Mode: ModeBlock,
		ApplyOnIngest: true, ApplyOnQuery: true, ApplyOnOutput: false,
	})
	if err != nil || kbPol.KnowledgeBaseID != "kb-1" {
		t.Fatalf("UpsertPolicy KB: %+v %v", kbPol, err)
	}

	list, err := svc.ListPolicies(ctx, admin)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListPolicies: len=%d err=%v", len(list), err)
	}

	enabled, mode, overrides, err := svc.SummaryForTenant(ctx, "t-1")
	if err != nil || !enabled || mode != ModeMask || overrides != 1 {
		t.Fatalf("SummaryForTenant: %v %s %d %v", enabled, mode, overrides, err)
	}

	// DryRun against persisted policy & candidate policy.
	dry, err := svc.DryRun(ctx, admin, "", "手机13812345678", nil)
	if err != nil || !dry.Modified || !strings.Contains(dry.Text, "138****5678") {
		t.Fatalf("DryRun persisted: %+v %v", dry, err)
	}
	cand := PolicySpec{Enabled: true, Mode: ModeAuditOnly, BuiltinRules: DefaultBuiltinRules()}
	dryAudit, err := svc.DryRun(ctx, admin, "", "手机13812345678", &cand)
	if err != nil || dryAudit.Modified || dryAudit.Total != 1 {
		t.Fatalf("DryRun audit_only: %+v %v", dryAudit, err)
	}

	// ApplyStage on default (mask) and KB override (block on ingest, disabled on output).
	resMask, err := svc.ApplyStage(ctx, "t-1", "", StageIngest, "邮箱bob@bank.test")
	if err != nil || !resMask.Modified || !strings.Contains(resMask.Text, "bo***@bank.test") {
		t.Fatalf("ApplyStage mask: %+v %v", resMask, err)
	}
	svc.RecordEvent(ctx, "t-1", "u-admin", StageIngest, "document", "doc-1", false, resMask.Findings)

	resBlock, err := svc.ApplyStage(ctx, "t-1", "kb-1", StageQuery, "手机13812345678")
	if !errors.Is(err, apperror.ErrDLPBlocked) || !resBlock.Blocked {
		t.Fatalf("expected ErrDLPBlocked on kb-1 query, got %+v %v", resBlock, err)
	}
	svc.RecordEvent(ctx, "t-1", "u-admin", StageQuery, "knowledge_base", "kb-1", true, resBlock.Findings)

	resOut, err := svc.ApplyStage(ctx, "t-1", "kb-1", StageOutput, "手机13812345678")
	if err != nil || resOut.Modified {
		t.Fatalf("expected output stage skipped on kb-1, got %+v %v", resOut, err)
	}

	// Verify audit rows never contain raw PII.
	var audits []models.AuditLog
	db.Find(&audits)
	for _, a := range audits {
		if strings.Contains(a.Reason, "13812345678") || strings.Contains(a.Reason, "bob@bank.test") {
			t.Fatalf("raw PII leaked into audit reason: %s", a.Reason)
		}
	}

	// Delete KB override and confirm fallback to tenant default.
	if err := svc.DeletePolicy(ctx, admin, kbPol.ID); err != nil {
		t.Fatalf("DeletePolicy: %v", err)
	}
	if err := svc.DeletePolicy(ctx, admin, "missing"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Batch ingest resolves policy once and aggregates findings across many blocks.
	batchRes, err := svc.ApplyStageBatch(ctx, "t-1", "kb-1", StageIngest, []string{
		"块1手机13812345678",
		"块2普通文本无敏感信息",
		"块3手机13987654321 邮箱alice@fin.test",
	})
	if err != nil || !batchRes.Modified || batchRes.Total != 3 {
		t.Fatalf("unexpected batch result: %+v err=%v", batchRes, err)
	}
	if batchRes.Texts[0] != "块1手机138****5678" || batchRes.Texts[1] != "块2普通文本无敏感信息" || !strings.Contains(batchRes.Texts[2], "139****4321") {
		t.Fatalf("unexpected masked batch texts: %+v", batchRes.Texts)
	}
}

func TestServiceOutputDLPActiveInvalidatesImmediatelyOnUpsert(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.Tenant{}, &models.User{}, &models.Membership{},
		&models.KnowledgeBase{}, &models.DLPPolicy{}, &models.AuditLog{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC()
	db.Create(&models.Tenant{ID: "t-1", Name: "Fin", CreatedAt: now})
	db.Create(&models.User{ID: "u-admin", Email: "a@fin.test", DisplayName: "Admin", CreatedAt: now})
	db.Create(&models.Membership{TenantID: "t-1", UserID: "u-admin", Role: "admin", CreatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-1", TenantID: "t-1", OwnerID: "u-admin", Name: "KB1", CreatedAt: now, UpdatedAt: now})
	db.Create(&models.KnowledgeBase{ID: "kb-2", TenantID: "t-1", OwnerID: "u-admin", Name: "KB2", CreatedAt: now, UpdatedAt: now})

	svc := NewService(db, nil)
	ctx := context.Background()
	admin := authz.Principal{TenantID: "t-1", SubjectID: "u-admin"}

	// Prime cache with disabled/absent policy.
	active, err := svc.OutputDLPActive(ctx, "t-1", "kb-1")
	if err != nil || active {
		t.Fatalf("expected inactive initially, got active=%v err=%v", active, err)
	}

	// Enable output DLP on tenant default — must invalidate immediately (no 30s staleness).
	if _, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		Enabled:       true,
		Mode:          ModeMask,
		ApplyOnOutput: true,
	}); err != nil {
		t.Fatalf("UpsertPolicy enable: %v", err)
	}
	active, err = svc.OutputDLPActive(ctx, "t-1", "kb-1")
	if err != nil || !active {
		t.Fatalf("expected OutputDLPActive=true immediately after enable, got active=%v err=%v", active, err)
	}

	// Override KB to disable output screening — must reflect immediately for kb-1 while staying true for kb-2.
	if _, err := svc.UpsertPolicy(ctx, admin, UpsertInput{
		KnowledgeBaseID: "kb-1",
		Enabled:         true,
		Mode:            ModeBlock,
		ApplyOnIngest:   true,
		ApplyOnOutput:   false,
	}); err != nil {
		t.Fatalf("UpsertPolicy kb override: %v", err)
	}
	if active, err := svc.OutputDLPActive(ctx, "t-1", "kb-1"); err != nil || active {
		t.Fatalf("expected OutputDLPActive=false for kb-1 override, got active=%v err=%v", active, err)
	}
	if active, err := svc.OutputDLPActive(ctx, "t-1", "kb-2"); err != nil || !active {
		t.Fatalf("expected OutputDLPActive=true for kb-2 default, got active=%v err=%v", active, err)
	}
}
