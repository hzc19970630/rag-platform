package accessreview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
)

type testFixture struct {
	db      *gorm.DB
	authz   *authz.Service
	service *Service
	now     time.Time
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.Tenant{},
		&models.Membership{},
		&models.AuthSession{},
		&models.APIKey{},
		&models.SCIMToken{},
		&models.AuthorizationRevision{},
		&models.KnowledgeBase{},
		&models.KnowledgeBaseMember{},
		&models.Folder{},
		&models.FolderACLEntry{},
		&models.AuditLog{},
		&models.AccessReviewCampaign{},
		&models.AccessReviewItem{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	authzSvc, err := authz.NewService(authz.NewPostgresStores(db))
	if err != nil {
		t.Fatalf("authz service: %v", err)
	}
	t.Cleanup(func() { _ = authzSvc.Close() })

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	old := now.Add(-120 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)
	future := now.Add(30 * 24 * time.Hour)

	mustCreate := func(v any) {
		if err := db.Create(v).Error; err != nil {
			t.Fatalf("seed %T: %v", v, err)
		}
	}

	mustCreate(&models.Tenant{ID: "tenant-a", Name: "Tenant A"})
	mustCreate(&models.Tenant{ID: "tenant-b", Name: "Tenant B"})
	mustCreate(&models.User{ID: "owner-a", Email: "owner@a.test", DisplayName: "Owner A"})
	mustCreate(&models.User{ID: "admin-a", Email: "admin@a.test", DisplayName: "Admin A"})
	mustCreate(&models.User{ID: "member-a", Email: "member@a.test", DisplayName: "=CMD|calc"})
	mustCreate(&models.User{ID: "stale-a", Email: "stale@a.test", DisplayName: "Stale User"})
	mustCreate(&models.User{ID: "owner-b", Email: "owner@b.test", DisplayName: "Owner B"})

	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "owner-a", Role: "owner", CreatedAt: old, UpdatedAt: old})
	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "admin-a", Role: "admin", CreatedAt: old, UpdatedAt: old})
	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "member", CreatedAt: recent, UpdatedAt: recent})
	mustCreate(&models.Membership{TenantID: "tenant-a", UserID: "stale-a", Role: "viewer", CreatedAt: old, UpdatedAt: old})
	mustCreate(&models.Membership{TenantID: "tenant-b", UserID: "owner-b", Role: "owner", CreatedAt: recent, UpdatedAt: recent})

	mustCreate(&models.AuthSession{ID: "ses-owner-a", TenantID: "tenant-a", UserID: "owner-a", TokenID: "tok-owner-a", ExpiresAt: future, LastSeenAt: recent})
	mustCreate(&models.AuthSession{ID: "ses-member-a", TenantID: "tenant-a", UserID: "member-a", TokenID: "tok-member-a", ExpiresAt: future, LastSeenAt: recent})
	mustCreate(&models.AuthSession{ID: "ses-stale-a", TenantID: "tenant-a", UserID: "stale-a", TokenID: "tok-stale-a", ExpiresAt: future, LastSeenAt: old})

	mustCreate(&models.KnowledgeBase{ID: "kb-a", TenantID: "tenant-a", OwnerID: "owner-a", Name: "KB A", ACLVersion: 1})
	mustCreate(&models.KnowledgeBase{ID: "kb-orphan", TenantID: "tenant-a", OwnerID: "gone-user", Name: "Orphan KB", ACLVersion: 1})
	mustCreate(&models.KnowledgeBase{ID: "kb-b", TenantID: "tenant-b", OwnerID: "owner-b", Name: "KB B", ACLVersion: 1})

	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "owner-a", Role: "admin"})
	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "member-a", Role: "editor"})
	mustCreate(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-b", UserID: "owner-b", Role: "admin"})

	mustCreate(&models.Folder{ID: "fld-a", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", Name: "Finance", Path: "/fld-a/", Depth: 1})
	mustCreate(&models.FolderACLEntry{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-a", UserID: "stale-a", Role: "viewer"})

	mustCreate(&models.APIKey{
		ID: "key-stale", TenantID: "tenant-a", CreatedBy: "stale-a", Name: "Legacy Bot",
		KeyPrefix: "rk_stale001", KeyHash: "super_secret_hash_must_never_leak_1",
		Capabilities: `["knowledge_base:read","knowledge_base:delete"]`, KnowledgeBaseIDs: `[]`, AllowedMCPTools: `["search"]`,
		CreatedAt: old, UpdatedAt: old,
	})
	mustCreate(&models.APIKey{
		ID: "key-scoped", TenantID: "tenant-a", CreatedBy: "owner-a", Name: "KB Scoped Key",
		KeyPrefix: "rk_scope002", KeyHash: "super_secret_hash_must_never_leak_2",
		Capabilities: `["knowledge_base:read"]`, KnowledgeBaseIDs: `["kb-a"]`, ExpiresAt: &future, LastUsedAt: &recent,
		CreatedAt: recent, UpdatedAt: recent,
	})
	mustCreate(&models.APIKey{
		ID: "key-b", TenantID: "tenant-b", CreatedBy: "owner-b", Name: "Tenant B Secret Key",
		KeyPrefix: "rk_tenantb", KeyHash: "super_secret_hash_b",
		Capabilities: `["knowledge_base:read"]`, KnowledgeBaseIDs: `[]`,
		CreatedAt: recent, UpdatedAt: recent,
	})
	mustCreate(&models.SCIMToken{
		ID: "scim-a", TenantID: "tenant-a", CreatedBy: "owner-a", Name: "Okta SCIM",
		TokenPrefix: "scim_a001", TokenHash: "scim_secret_hash_must_never_leak",
		ExpiresAt: &future, LastUsedAt: &recent, CreatedAt: recent, UpdatedAt: recent,
	})
	mustCreate(&models.AuditLog{
		TenantID: "tenant-a", ActorID: "owner-a", Action: "create", ResourceType: "knowledge_base", ResourceID: "kb-a", Allowed: true, CreatedAt: recent,
	})

	svc := NewService(db, authzSvc)
	svc.now = func() time.Time { return now }
	return &testFixture{db: db, authz: authzSvc, service: svc, now: now}
}

func principal(tenantID, userID, credType string) authz.Principal {
	return authz.Principal{TenantID: tenantID, SubjectID: userID, CredentialType: credType, RequestID: "req-1"}
}

func TestFindingsDetectsHygieneRisksWithoutAutoRevoking(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	report, err := f.service.Findings(ctx, principal("tenant-a", "owner-a", "session"), 90)
	if err != nil {
		t.Fatalf("Findings: %v", err)
	}
	categories := map[string]bool{}
	for _, item := range report.Findings {
		categories[item.Category] = true
		if strings.Contains(item.Detail, "tenant-b") || strings.Contains(item.SubjectID, "-b") {
			t.Fatalf("cross-tenant leak in finding: %+v", item)
		}
	}
	for _, want := range []string{
		FindingSingleOwnerTenant,
		FindingOwnerlessKB,
		FindingInactiveUser,
		FindingOverprivilegedRole,
		FindingUnusedAPIKey,
		FindingOverprivilegedKey,
	} {
		if !categories[want] {
			t.Fatalf("expected finding category %q in %+v", want, report.Findings)
		}
	}
	// Verify read-only: stale user & key remain active.
	var staleMembership models.Membership
	if err := f.db.First(&staleMembership, "tenant_id = ? AND user_id = ?", "tenant-a", "stale-a").Error; err != nil {
		t.Fatalf("stale membership was unexpectedly modified: %v", err)
	}
	var staleKey models.APIKey
	if err := f.db.First(&staleKey, "id = ?", "key-stale").Error; err != nil || staleKey.RevokedAt != nil {
		t.Fatalf("stale api key was unexpectedly revoked: %+v, err=%v", staleKey, err)
	}
}

func TestCampaignLifecycleImmediateRevocationAndExceptions(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	owner := principal("tenant-a", "owner-a", "session")
	admin := principal("tenant-a", "admin-a", "session")

	// Validation errors.
	if _, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{Name: "", DueAt: f.now.Add(24 * time.Hour)}); err == nil {
		t.Fatalf("expected error on empty name")
	}
	if _, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{Name: "Past", DueAt: f.now.Add(-time.Hour)}); err == nil {
		t.Fatalf("expected error on past dueAt")
	}
	if _, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{Name: "Bad Reviewer", ReviewerID: "owner-b", DueAt: f.now.Add(24 * time.Hour)}); err == nil {
		t.Fatalf("expected error on cross-tenant reviewer")
	}

	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:       "Q4 Quarterly Access Review",
		ScopeType:  ScopeTenant,
		Cycle:      CycleQuarterly,
		ReviewerID: "member-a",
		DueAt:      f.now.Add(7 * 24 * time.Hour),
		StaleDays:  90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if campaign.Status != CampaignStatusOpen || campaign.Summary.TotalItems == 0 || campaign.Summary.PendingItems != campaign.Summary.TotalItems {
		t.Fatalf("unexpected campaign summary: %+v", campaign)
	}

	// Assigned reviewer (non-admin) can list and read their assigned campaign.
	memberReviewer := principal("tenant-a", "member-a", "session")
	listed, err := f.service.ListCampaigns(ctx, memberReviewer, "OPEN")
	if err != nil || len(listed) != 1 || listed[0].ID != campaign.ID {
		t.Fatalf("assigned reviewer list = %+v, err=%v", listed, err)
	}

	// Unassigned non-admin gets 403.
	if _, _, err := f.service.GetCampaign(ctx, principal("tenant-a", "stale-a", "session"), campaign.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("unassigned non-admin GetCampaign = %v, want ErrForbidden", err)
	}

	// Cannot complete while pending items remain.
	if _, err := f.service.CompleteCampaign(ctx, owner, campaign.ID); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict completing campaign with pending items, got %v", err)
	}

	_, items, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}

	findItem := func(subjectType, subjectID string) ReviewItemView {
		for _, item := range items {
			if item.SubjectType == subjectType && item.SubjectID == subjectID {
				return item
			}
		}
		t.Fatalf("missing item %s:%s", subjectType, subjectID)
		return ReviewItemView{}
	}

	// Exception must require both reason and future expiry; owner cannot self-approve their own API key.
	scopedKeyItem := findItem(SubjectAPIKey, "key-scoped")
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, scopedKeyItem.ID, DecideItemInput{Decision: "exception", Reason: ""}); err == nil {
		t.Fatalf("expected error on exception without reason")
	}
	past := f.now.Add(-time.Hour)
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, scopedKeyItem.ID, DecideItemInput{Decision: "exception", Reason: "legacy integration", ExceptionExpiresAt: &past}); err == nil {
		t.Fatalf("expected error on exception with past expiry")
	}
	exp := f.now.Add(14 * 24 * time.Hour)
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, scopedKeyItem.ID, DecideItemInput{
		Decision: "exception", Reason: "self-approve own api key", ExceptionExpiresAt: &exp,
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner self-approving own API key = %v, want ErrForbidden", err)
	}
	decidedEx, err := f.service.DecideItem(ctx, admin, campaign.ID, scopedKeyItem.ID, DecideItemInput{
		Decision: "exception", Reason: "legacy pipeline migration", ExceptionExpiresAt: &exp,
	})
	if err != nil || decidedEx.Decision != DecisionException || decidedEx.ExceptionExpiresAt == nil {
		t.Fatalf("exception decision failed: %+v, err=%v", decidedEx, err)
	}

	// Admin cannot revoke owner, and last tenant owner cannot be revoked.
	ownerItem := findItem(SubjectTenantMember, "owner-a")
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, ownerItem.ID, DecideItemInput{Decision: "revoke"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin revoking owner = %v, want ErrForbidden", err)
	}
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, ownerItem.ID, DecideItemInput{Decision: "revoke"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("revoking last owner = %v, want ErrConflict", err)
	}

	// KB owner cannot be revoked from KB membership directly.
	kbOwnerItem := findItem(SubjectKBMember, "owner-a")
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, kbOwnerItem.ID, DecideItemInput{Decision: "revoke"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("revoking kb owner = %v, want ErrConflict", err)
	}

	// Revoke stale-a tenant member: immediately revokes membership, folder ACL, session, API key, and bumps authz revision!
	var revBefore models.AuthorizationRevision
	_ = f.db.First(&revBefore, "tenant_id = ?", "tenant-a").Error
	staleMemberItem := findItem(SubjectTenantMember, "stale-a")
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, staleMemberItem.ID, DecideItemInput{Decision: "revoke", Reason: "inactive > 90d"}); err != nil {
		t.Fatalf("revoke stale member: %v", err)
	}
	var revAfter models.AuthorizationRevision
	if err := f.db.First(&revAfter, "tenant_id = ?", "tenant-a").Error; err != nil || revAfter.Revision <= revBefore.Revision {
		t.Fatalf("expected authorization revision bump: before=%d after=%d err=%v", revBefore.Revision, revAfter.Revision, err)
	}
	var staleSess models.AuthSession
	if err := f.db.First(&staleSess, "id = ?", "ses-stale-a").Error; err != nil || staleSess.RevokedAt == nil {
		t.Fatalf("expected stale user session revoked immediately: %+v", staleSess)
	}
	var staleKey models.APIKey
	if err := f.db.First(&staleKey, "id = ?", "key-stale").Error; err != nil || staleKey.RevokedAt == nil {
		t.Fatalf("expected stale user api key revoked immediately: %+v", staleKey)
	}
	// Next authorization check fails immediately without TTL wait.
	allowed, err := f.authz.AuthorizeResource(ctx, principal("tenant-a", "stale-a", "session"), authz.ResourceTarget{KnowledgeBaseID: "kb-a", FolderID: "fld-a", FolderScoped: true}, "read")
	if err == nil && allowed {
		t.Fatalf("expected revoked member read to be denied immediately")
	}
	// Revoked item cannot be reverted back to confirmed.
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, staleMemberItem.ID, DecideItemInput{Decision: "confirm"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict reverting revoked item, got %v", err)
	}

	// Revoke KB member, folder ACL, and SCIM token too.
	kbMemberItem := findItem(SubjectKBMember, "member-a")
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, kbMemberItem.ID, DecideItemInput{Decision: "revoke", Reason: "no longer needed"}); err != nil {
		t.Fatalf("revoke kb member: %v", err)
	}
	scimItem := findItem(SubjectSCIMToken, "scim-a")
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, scimItem.ID, DecideItemInput{Decision: "revoke", Reason: "rotate scim"}); err != nil {
		t.Fatalf("revoke scim token: %v", err)
	}
	var scimRow models.SCIMToken
	if err := f.db.First(&scimRow, "id = ?", "scim-a").Error; err != nil || scimRow.RevokedAt == nil {
		t.Fatalf("expected scim token revoked: %+v", scimRow)
	}

	// Owner cannot self-approve their own access item.
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, ownerItem.ID, DecideItemInput{Decision: "confirm"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner self-confirming own item = %v, want ErrForbidden", err)
	}

	// Confirm all remaining pending items so campaign can complete (admin confirms owner's items).
	_, currentItems, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("reload items: %v", err)
	}
	for _, item := range currentItems {
		if item.Decision == DecisionPending {
			decider := owner
			if item.SubjectID == owner.SubjectID || item.Snapshot.CreatedBy == owner.SubjectID {
				decider = admin
			}
			if _, err := f.service.DecideItem(ctx, decider, campaign.ID, item.ID, DecideItemInput{Decision: "confirm"}); err != nil {
				t.Fatalf("confirm item %s: %v", item.ID, err)
			}
		}
	}

	completed, err := f.service.CompleteCampaign(ctx, owner, campaign.ID)
	if err != nil || completed.Status != CampaignStatusCompleted || completed.Summary.PendingItems != 0 {
		t.Fatalf("CompleteCampaign = %+v, err=%v", completed, err)
	}

	// Decisions rejected once completed.
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, ownerItem.ID, DecideItemInput{Decision: "confirm"}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("expected conflict deciding on completed campaign, got %v", err)
	}
}

func TestExportIsolationNoSecretsAndCSVFormulaSanitization(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	ownerA := principal("tenant-a", "owner-a", "session")
	ownerB := principal("tenant-b", "owner-b", "session")

	// Live snapshot JSON export.
	jsonExport, err := f.service.Export(ctx, ownerA, "json", "", 90)
	if err != nil {
		t.Fatalf("Export json: %v", err)
	}
	rawJSON := string(jsonExport.Body)
	for _, forbidden := range []string{"tenant-b", "owner-b", "key-b", "super_secret_hash", "scim_secret_hash"} {
		if strings.Contains(rawJSON, forbidden) {
			t.Fatalf("export leaked forbidden string %q", forbidden)
		}
	}
	var parsed PermissionSnapshot
	if err := json.Unmarshal(jsonExport.Body, &parsed); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if len(parsed.APIKeys) != 2 || len(parsed.TenantMembers) != 4 {
		t.Fatalf("unexpected counts in snapshot: keys=%d members=%d", len(parsed.APIKeys), len(parsed.TenantMembers))
	}

	// Live snapshot CSV export neutralizes spreadsheet formula injection (=CMD|calc).
	csvExport, err := f.service.Export(ctx, ownerA, "csv", "", 90)
	if err != nil {
		t.Fatalf("Export csv: %v", err)
	}
	rawCSV := string(csvExport.Body)
	if !strings.Contains(rawCSV, "'=CMD|calc") {
		t.Fatalf("expected formula-neutralized cell in csv:\n%s", rawCSV)
	}
	if strings.Contains(rawCSV, "tenant-b") || strings.Contains(rawCSV, "super_secret_hash") {
		t.Fatalf("csv leaked forbidden content")
	}

	// Campaign export + cross-tenant isolation.
	kbCampaign, err := f.service.CreateCampaign(ctx, ownerA, CreateCampaignInput{
		Name: "KB Review", ScopeType: ScopeKnowledgeBase, ScopeID: "kb-a", DueAt: f.now.Add(48 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateCampaign kb: %v", err)
	}
	if _, err := f.service.Export(ctx, ownerB, "json", kbCampaign.ID, 90); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant campaign export = %v, want ErrNotFound", err)
	}
	campCSV, err := f.service.Export(ctx, ownerA, "csv", kbCampaign.ID, 90)
	if err != nil || !strings.Contains(string(campCSV.Body), kbCampaign.ID) {
		t.Fatalf("campaign csv export failed: err=%v", err)
	}

	// Cancel campaign works for operator, blocked for non-admin, and re-cancel returns conflict.
	if _, err := f.service.CancelCampaign(ctx, principal("tenant-a", "member-a", "session"), kbCampaign.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-admin CancelCampaign = %v, want ErrForbidden", err)
	}
	cancelled, err := f.service.CancelCampaign(ctx, ownerA, kbCampaign.ID)
	if err != nil || cancelled.Status != CampaignStatusCancelled {
		t.Fatalf("CancelCampaign = %+v, err=%v", cancelled, err)
	}
	if _, err := f.service.CancelCampaign(ctx, ownerA, kbCampaign.ID); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("second CancelCampaign = %v, want ErrConflict", err)
	}

	// Leading-whitespace CSV formula injection neutralization.
	sanitized := sanitizeCSVRow([]string{" =1+1", "\n+SUM(A1)", "safe"})
	if sanitized[0] != "' =1+1" || sanitized[1] != "'\n+SUM(A1)" || sanitized[2] != "safe" {
		t.Fatalf("unexpected sanitizeCSVRow output: %#v", sanitized)
	}

	// Assigned reviewer filtering by status with 0 matches gets empty slice, not 403.
	memberCaller := principal("tenant-a", "member-a", "session")
	revCamp, err := f.service.CreateCampaign(ctx, ownerA, CreateCampaignInput{
		Name: "Assigned Filter Test", ScopeType: ScopeTenant, ReviewerID: "member-a", DueAt: f.now.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateCampaign assigned: %v", err)
	}
	if revCamp.Summary.TotalItems == 0 {
		t.Fatalf("expected snapshot items in campaign")
	}
	completedList, err := f.service.ListCampaigns(ctx, memberCaller, CampaignStatusCompleted)
	if err != nil || len(completedList) != 0 {
		t.Fatalf("reviewer filtered empty ListCampaigns = %+v, err=%v (want empty slice, nil)", completedList, err)
	}

	// API key and non-admin negative authorization checks.
	apiKeyPrincipal := principal("tenant-a", "owner-a", "api_key")
	memberPrincipal := principal("tenant-a", "member-a", "session")
	for _, caller := range []authz.Principal{apiKeyPrincipal, memberPrincipal} {
		if _, err := f.service.Findings(ctx, caller, 90); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("caller %+v Findings = %v, want ErrForbidden", caller, err)
		}
		if _, err := f.service.CreateCampaign(ctx, caller, CreateCampaignInput{Name: "Denied", DueAt: f.now.Add(time.Hour)}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("caller %+v CreateCampaign = %v, want ErrForbidden", caller, err)
		}
		if _, err := f.service.Export(ctx, caller, "json", "", 90); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("caller %+v Export = %v, want ErrForbidden", caller, err)
		}
	}
}
