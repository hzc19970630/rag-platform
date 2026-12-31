package authz

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestAuditVisibilityFiltersAndPaging(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	service := &Service{auditStore: NewPostgresAuditStore(db)}
	ctx := context.Background()
	now := time.Now().UTC()
	rows := []models.AuditLog{
		{TenantID: "tenant-a", ActorID: "viewer-a", Action: "read", ResourceType: "chunk", ResourceID: "v1", Allowed: false, Reason: "policy_denied", CreatedAt: now.Add(-4 * time.Minute)},
		{TenantID: "tenant-a", ActorID: "viewer-a", Action: "write", ResourceType: "knowledge_base", ResourceID: "v2", Allowed: true, Reason: "allowed", CreatedAt: now.Add(-3 * time.Minute)},
		{TenantID: "tenant-a", ActorID: "owner-a", Action: "write", ResourceType: "knowledge_base", ResourceID: "o1", Allowed: true, Reason: "allowed", CreatedAt: now.Add(-2 * time.Minute)},
		{TenantID: "tenant-b", ActorID: "owner-b", Action: "write", ResourceType: "knowledge_base", ResourceID: "b1", Allowed: true, Reason: "allowed", CreatedAt: now.Add(-time.Minute)},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed audit rows: %v", err)
	}

	if _, err := service.QueryAudit(ctx, Principal{TenantID: "tenant-a", SubjectID: "ghost"}, AuditQuery{}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-member QueryAudit = %v, want forbidden", err)
	}

	viewerRows, err := service.QueryAudit(ctx, Principal{TenantID: "tenant-a", SubjectID: "viewer-a"}, AuditQuery{})
	if err != nil {
		t.Fatalf("viewer QueryAudit: %v", err)
	}
	if len(viewerRows) != 2 {
		t.Fatalf("viewer rows = %d, want 2", len(viewerRows))
	}
	for _, row := range viewerRows {
		if row.ActorID != "viewer-a" {
			t.Fatalf("viewer saw another actor's row: %+v", row)
		}
	}

	// A viewer cannot widen the filter to another actor.
	widened, err := service.QueryAudit(ctx, Principal{TenantID: "tenant-a", SubjectID: "viewer-a"}, AuditQuery{ActorID: "owner-a"})
	if err != nil {
		t.Fatalf("viewer filtered QueryAudit: %v", err)
	}
	if len(widened) != 2 {
		t.Fatalf("viewer actor filter returned %d rows, want own 2", len(widened))
	}

	owner := Principal{TenantID: "tenant-a", SubjectID: "owner-a"}
	ownerRows, err := service.QueryAudit(ctx, owner, AuditQuery{})
	if err != nil {
		t.Fatalf("owner QueryAudit: %v", err)
	}
	if len(ownerRows) != 3 {
		t.Fatalf("owner rows = %d, want 3", len(ownerRows))
	}

	filtered, err := service.QueryAudit(ctx, owner, AuditQuery{ActorID: "viewer-a"})
	if err != nil {
		t.Fatalf("owner filtered QueryAudit: %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("filtered rows = %d, want 2", len(filtered))
	}

	listed, err := service.ListAudit(ctx, owner, 10)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("ListAudit rows = %d, want 3", len(listed))
	}

	page, err := service.QueryAuditPage(ctx, owner, AuditQuery{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("QueryAuditPage: %v", err)
	}
	if page.Total != 3 || page.Limit != 2 || page.Offset != 1 || len(page.Items) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Items[0].ResourceID != "v2" || page.Items[1].ResourceID != "v1" {
		t.Fatalf("page rows = %+v", page.Items)
	}

	normalized, err := service.auditFilter(ctx, owner, AuditQuery{Limit: 0, Offset: -3})
	if err != nil {
		t.Fatalf("auditFilter: %v", err)
	}
	if normalized.Limit != 100 || normalized.Offset != 0 {
		t.Fatalf("normalized filter = %+v", normalized)
	}
	normalized, err = service.auditFilter(ctx, owner, AuditQuery{Limit: 501})
	if err != nil {
		t.Fatalf("auditFilter over limit: %v", err)
	}
	if normalized.Limit != 100 {
		t.Fatalf("over-limit filter = %+v", normalized)
	}
	normalized, err = service.auditFilter(ctx, owner, AuditQuery{Limit: 50, Offset: 2})
	if err != nil {
		t.Fatalf("auditFilter explicit: %v", err)
	}
	if normalized.Limit != 50 || normalized.Offset != 2 {
		t.Fatalf("explicit filter = %+v", normalized)
	}
}

func TestRecordAuditMarksApiKeyCredential(t *testing.T) {
	db := openAuthzDB(t)
	seedAuthz(t, db)
	service := &Service{auditStore: NewPostgresAuditStore(db)}
	principal := Principal{
		TenantID:       "tenant-a",
		SubjectID:      "owner-a",
		CredentialType: "api_key",
		CredentialID:   "key-1",
	}
	if err := service.recordAudit(context.Background(), principal, "write", "/knowledge-bases/kb-a", false, "denied"); err != nil {
		t.Fatalf("recordAudit: %v", err)
	}
	var row models.AuditLog
	if err := db.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("load audit row: %v", err)
	}
	if !strings.Contains(row.Reason, "denied;credential=api_key:key-1") {
		t.Fatalf("audit reason = %q", row.Reason)
	}
	if row.Allowed {
		t.Fatalf("audit row should be denied: %+v", row)
	}
}

func TestPurgeAuditLogsRejectsZeroCutoff(t *testing.T) {
	db := openAuthzDB(t)
	service := &Service{auditStore: NewPostgresAuditStore(db)}
	purged, err := service.PurgeAuditLogs(context.Background(), time.Time{}, 10)
	if err != nil {
		t.Fatalf("PurgeAuditLogs: %v", err)
	}
	if purged != 0 {
		t.Fatalf("purged = %d, want 0", purged)
	}
}

func TestPurgeAuditLogsSkipsTenantUnderActiveLegalHold(t *testing.T) {
	db := openAuthzDB(t)
	if err := db.AutoMigrate(&models.LegalHold{}); err != nil {
		t.Fatalf("migrate legal_holds: %v", err)
	}
	old := time.Now().UTC().Add(-48 * time.Hour)
	for _, entry := range []models.AuditLog{
		{TenantID: "tenant-held", ActorID: "u1", Action: "read", ResourceType: "doc", ResourceID: "d1", Allowed: true, CreatedAt: old},
		{TenantID: "tenant-pending", ActorID: "u3", Action: "read", ResourceType: "doc", ResourceID: "d3", Allowed: true, CreatedAt: old},
		{TenantID: "tenant-free", ActorID: "u2", Action: "read", ResourceType: "doc", ResourceID: "d2", Allowed: true, CreatedAt: old},
	} {
		if err := db.Create(&entry).Error; err != nil {
			t.Fatalf("seed audit %s: %v", entry.TenantID, err)
		}
	}
	for _, hold := range []models.LegalHold{
		{
			ID: "hold-audit-1", TenantID: "tenant-held", CaseNumber: "CASE-AUDIT-1", Reason: "Litigation",
			ScopeType: "tenant", Status: "ACTIVE", CreatedBy: "u1", StartsAt: time.Now().UTC().Add(-time.Hour),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		},
		{
			ID: "hold-audit-2", TenantID: "tenant-pending", CaseNumber: "CASE-AUDIT-2", Reason: "Dual-control release pending",
			ScopeType: "tenant", Status: "RELEASE_PENDING", CreatedBy: "u3", StartsAt: time.Now().UTC().Add(-time.Hour),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		},
	} {
		if err := db.Create(&hold).Error; err != nil {
			t.Fatalf("seed legal hold %s: %v", hold.ID, err)
		}
	}

	service := &Service{auditStore: NewPostgresAuditStore(db)}
	purged, err := service.PurgeAuditLogs(context.Background(), time.Now().UTC().Add(-24*time.Hour), 100)
	if err != nil {
		t.Fatalf("PurgeAuditLogs: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1 (only tenant-free)", purged)
	}
	for _, protectedTenant := range []string{"tenant-held", "tenant-pending"} {
		var heldCount int64
		if err := db.Model(&models.AuditLog{}).Where("tenant_id = ?", protectedTenant).Count(&heldCount).Error; err != nil {
			t.Fatalf("count %s audit rows: %v", protectedTenant, err)
		}
		if heldCount != 1 {
			t.Fatalf("%s audit rows = %d, want 1 (must not purge under ACTIVE or RELEASE_PENDING legal hold)", protectedTenant, heldCount)
		}
	}
}

// Regression test for NEW-P0-4: Purge MUST execute the per-tenant deletion
// transaction on maintenanceDB (rag_maintenance with BYPASSRLS) rather than the
// runtime db handle (rag_app) so migration 0066/0068 accepts retention purges
// in TENANT_RLS_MODE=enforce.
func TestPurgeAuditLogsUsesMaintenanceDBForPerTenantDelete(t *testing.T) {
	maintDB := openAuthzDB(t)
	appDB := openAuthzDB(t) // distinct empty DB representing non-privileged runtime pool
	if err := maintDB.AutoMigrate(&models.AuditChainHead{}, &models.AuditChainCheckpoint{}); err != nil {
		t.Fatalf("migrate maint audit tables: %v", err)
	}
	old := time.Now().UTC().Add(-48 * time.Hour)
	if err := maintDB.Create(&models.AuditLog{
		TenantID: "tenant-maint", ActorID: "u1", Action: "read", ResourceType: "doc", ResourceID: "d1", Allowed: true, CreatedAt: old,
	}).Error; err != nil {
		t.Fatalf("seed maint audit log: %v", err)
	}

	store := NewPostgresAuditStore(appDB)
	store.SetMaintenanceDB(maintDB)
	service := &Service{auditStore: store}

	purged, err := service.PurgeAuditLogs(context.Background(), time.Now().UTC().Add(-24*time.Hour), 100)
	if err != nil {
		t.Fatalf("PurgeAuditLogs via maintenanceDB: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1", purged)
	}
	var remaining int64
	if err := maintDB.Model(&models.AuditLog{}).Where("tenant_id = ?", "tenant-maint").Count(&remaining).Error; err != nil {
		t.Fatalf("count remaining: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining audit logs on maintDB = %d, want 0", remaining)
	}
}
