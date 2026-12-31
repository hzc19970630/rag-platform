package accessreview

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestDelegatedNonAdminReviewerCannotRevokeAdminAPIKeyOrSCIMToken(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	owner := principal("tenant-a", "owner-a", "session")
	admin := principal("tenant-a", "admin-a", "session")
	reviewer := principal("tenant-a", "member-a", "session")

	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:       "Delegated Reviewer Guard",
		ScopeType:  ScopeTenant,
		Cycle:      CycleQuarterly,
		ReviewerID: "member-a",
		DueAt:      f.now.Add(7 * 24 * time.Hour),
		StaleDays:  90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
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

	adminItem := findItem(SubjectTenantMember, "admin-a")
	ownerItem := findItem(SubjectTenantMember, "owner-a")
	apiKeyItem := findItem(SubjectAPIKey, "key-scoped")
	scimTokenItem := findItem(SubjectSCIMToken, "scim-a")

	// Delegated non-admin reviewer must be forbidden from revoking owner, admin, API keys, or SCIM tokens.
	for _, target := range []struct {
		name string
		item ReviewItemView
	}{
		{name: "owner", item: ownerItem},
		{name: "admin", item: adminItem},
		{name: "api_key", item: apiKeyItem},
		{name: "scim_token", item: scimTokenItem},
	} {
		if _, err := f.service.DecideItem(ctx, reviewer, campaign.ID, target.item.ID, DecideItemInput{
			Decision: "revoke",
			Reason:   "attempted privilege escalation",
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("delegated non-admin revoking %s = %v, want ErrForbidden", target.name, err)
		}
	}

	// Verify none of those targets were revoked.
	var adminMembership models.Membership
	if err := f.db.First(&adminMembership, "tenant_id = ? AND user_id = ?", "tenant-a", "admin-a").Error; err != nil {
		t.Fatalf("admin membership should still exist: %v", err)
	}
	var keyRow models.APIKey
	if err := f.db.First(&keyRow, "id = ?", "key-scoped").Error; err != nil || keyRow.RevokedAt != nil {
		t.Fatalf("api key should remain active: %+v err=%v", keyRow, err)
	}
	var scimRow models.SCIMToken
	if err := f.db.First(&scimRow, "id = ?", "scim-a").Error; err != nil || scimRow.RevokedAt != nil {
		t.Fatalf("scim token should remain active: %+v err=%v", scimRow, err)
	}

	// Tenant admin CAN revoke API key and SCIM token.
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, apiKeyItem.ID, DecideItemInput{
		Decision: "revoke",
		Reason:   "admin rotation",
	}); err != nil {
		t.Fatalf("admin revoking api key failed: %v", err)
	}
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, scimTokenItem.ID, DecideItemInput{
		Decision: "revoke",
		Reason:   "admin rotation",
	}); err != nil {
		t.Fatalf("admin revoking scim token failed: %v", err)
	}
	if err := f.db.First(&keyRow, "id = ?", "key-scoped").Error; err != nil || keyRow.RevokedAt == nil {
		t.Fatalf("expected api key revoked by admin: %+v err=%v", keyRow, err)
	}
	if err := f.db.First(&scimRow, "id = ?", "scim-a").Error; err != nil || scimRow.RevokedAt == nil {
		t.Fatalf("expected scim token revoked by admin: %+v err=%v", scimRow, err)
	}
}

func TestRevokeTenantMemberCleansDocumentSourceACLAndSCIMGroupMember(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	if err := f.db.AutoMigrate(&models.DocumentSourceACL{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate extra tables: %v", err)
	}
	// Seed DocumentSourceACL and SCIMGroupMember for stale-a (to be revoked) and member-a (to be preserved).
	if err := f.db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1", ConnectorID: "conn-1",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "stale-a", ExternalKey: "stale@a.test",
	}).Error; err != nil {
		t.Fatalf("seed stale source acl: %v", err)
	}
	if err := f.db.Create(&models.DocumentSourceACL{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1", ConnectorID: "conn-1",
		PrincipalType: models.FolderACLPrincipalUser, PrincipalID: "member-a", ExternalKey: "member@a.test",
	}).Error; err != nil {
		t.Fatalf("seed member source acl: %v", err)
	}
	if err := f.db.Create(&models.SCIMGroup{
		ID: "grp-a", TenantID: "tenant-a", DisplayName: "Analysts",
	}).Error; err != nil {
		t.Fatalf("seed scim group: %v", err)
	}
	if err := f.db.Create(&models.SCIMGroupMember{
		TenantID: "tenant-a", GroupID: "grp-a", UserID: "stale-a",
	}).Error; err != nil {
		t.Fatalf("seed stale scim group member: %v", err)
	}
	if err := f.db.Create(&models.SCIMGroupMember{
		TenantID: "tenant-a", GroupID: "grp-a", UserID: "member-a",
	}).Error; err != nil {
		t.Fatalf("seed member scim group member: %v", err)
	}

	owner := principal("tenant-a", "owner-a", "session")
	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:      "Cleanup Check",
		ScopeType: ScopeTenant,
		Cycle:     CycleOneTime,
		DueAt:     f.now.Add(48 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, items, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	var staleItem ReviewItemView
	for _, item := range items {
		if item.SubjectType == SubjectTenantMember && item.SubjectID == "stale-a" {
			staleItem = item
			break
		}
	}
	if staleItem.ID == "" {
		t.Fatalf("stale-a item not found")
	}

	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, staleItem.ID, DecideItemInput{
		Decision: "revoke",
		Reason:   "offboarded",
	}); err != nil {
		t.Fatalf("DecideItem revoke stale-a: %v", err)
	}

	var staleSourceACLs int64
	f.db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalUser, "stale-a").Count(&staleSourceACLs)
	if staleSourceACLs != 0 {
		t.Fatalf("expected stale-a DocumentSourceACL rows deleted, got %d", staleSourceACLs)
	}
	var memberSourceACLs int64
	f.db.Model(&models.DocumentSourceACL{}).Where("tenant_id = ? AND principal_type = ? AND principal_id = ?", "tenant-a", models.FolderACLPrincipalUser, "member-a").Count(&memberSourceACLs)
	if memberSourceACLs != 1 {
		t.Fatalf("expected member-a DocumentSourceACL row preserved, got %d", memberSourceACLs)
	}
	var staleGroupMembers int64
	f.db.Model(&models.SCIMGroupMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", "stale-a").Count(&staleGroupMembers)
	if staleGroupMembers != 0 {
		t.Fatalf("expected stale-a SCIMGroupMember rows deleted, got %d", staleGroupMembers)
	}
	var memberGroupMembers int64
	f.db.Model(&models.SCIMGroupMember{}).Where("tenant_id = ? AND user_id = ?", "tenant-a", "member-a").Count(&memberGroupMembers)
	if memberGroupMembers != 1 {
		t.Fatalf("expected member-a SCIMGroupMember row preserved, got %d", memberGroupMembers)
	}
}

func TestSelfApprovalBlockedAndNonAdminRevocationGuards(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	owner := principal("tenant-a", "owner-a", "session")
	reviewer := principal("tenant-a", "member-a", "session")

	// Seed a second non-admin user who IS a KB admin on kb-a (but NOT tenant admin and NOT admin on kb-orphan),
	// plus a folder ACL for member-a so self-approval on folder ACL can also be verified.
	if err := f.db.Create(&models.User{ID: "kbadmin-a", Email: "kbadmin@a.test", DisplayName: "KB Admin"}).Error; err != nil {
		t.Fatalf("seed kbadmin user: %v", err)
	}
	if err := f.db.Create(&models.Membership{TenantID: "tenant-a", UserID: "kbadmin-a", Role: "member", CreatedAt: f.now, UpdatedAt: f.now}).Error; err != nil {
		t.Fatalf("seed kbadmin membership: %v", err)
	}
	if err := f.db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "kbadmin-a", Role: "admin"}).Error; err != nil {
		t.Fatalf("seed kbadmin kb-a membership: %v", err)
	}
	if err := f.db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-orphan", UserID: "stale-a", Role: "viewer"}).Error; err != nil {
		t.Fatalf("seed stale-a on kb-orphan: %v", err)
	}
	if err := f.db.Create(&models.FolderACLEntry{TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-a", UserID: "member-a", Role: "viewer"}).Error; err != nil {
		t.Fatalf("seed member-a folder acl: %v", err)
	}

	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:       "SoD & Delegation Guard",
		ScopeType:  ScopeTenant,
		Cycle:      CycleQuarterly,
		ReviewerID: "member-a",
		DueAt:      f.now.Add(7 * 24 * time.Hour),
		StaleDays:  90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, items, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	findItem := func(subjectType, subjectID, kbID string) ReviewItemView {
		for _, item := range items {
			if item.SubjectType == subjectType && item.SubjectID == subjectID && (kbID == "" || item.KnowledgeBaseID == kbID) {
				return item
			}
		}
		t.Fatalf("missing item %s:%s:%s", subjectType, subjectID, kbID)
		return ReviewItemView{}
	}

	// 1. Self-approval (confirm & exception) must be forbidden for tenant member, KB member, and folder ACL.
	future := f.now.Add(24 * time.Hour)
	for _, selfCase := range []struct {
		name string
		item ReviewItemView
	}{
		{"self_tenant_member", findItem(SubjectTenantMember, "member-a", "")},
		{"self_kb_member", findItem(SubjectKBMember, "member-a", "kb-a")},
		{"self_folder_acl", findItem(SubjectFolderACL, "member-a", "kb-a")},
	} {
		if _, err := f.service.DecideItem(ctx, reviewer, campaign.ID, selfCase.item.ID, DecideItemInput{
			Decision: "confirm", Reason: "self-approve",
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("%s confirm = %v, want ErrForbidden", selfCase.name, err)
		}
		if _, err := f.service.DecideItem(ctx, reviewer, campaign.ID, selfCase.item.ID, DecideItemInput{
			Decision: "exception", Reason: "self-exception", ExceptionExpiresAt: &future,
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("%s exception = %v, want ErrForbidden", selfCase.name, err)
		}
	}

	// 2. Delegated non-admin reviewer (member-a, who is only KB editor on kb-a) MUST NOT revoke
	//    SubjectTenantMember (even viewer stale-a), SubjectKBMember, or SubjectFolderACL!
	staleMemberItem := findItem(SubjectTenantMember, "stale-a", "")
	kbAdminKBMemberItem := findItem(SubjectKBMember, "kbadmin-a", "kb-a")
	staleFolderItem := findItem(SubjectFolderACL, "stale-a", "kb-a")
	for _, target := range []struct {
		name string
		item ReviewItemView
	}{
		{"tenant_member", staleMemberItem},
		{"kb_member", kbAdminKBMemberItem},
		{"folder_acl", staleFolderItem},
	} {
		if _, err := f.service.DecideItem(ctx, reviewer, campaign.ID, target.item.ID, DecideItemInput{
			Decision: "revoke", Reason: "unauthorized revocation",
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("non-admin reviewer revoking %s = %v, want ErrForbidden", target.name, err)
		}
	}

	// 3. A campaign assigned to kbadmin-a (non-tenant-admin, but KB admin on kb-a)
	//    CAN revoke KB member & folder ACL on kb-a, MUST STILL be forbidden on
	//    tenant member revocation and on kb-orphan where kbadmin-a is not KB admin!
	kbCamp, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:       "KB Admin Campaign",
		ScopeType:  ScopeTenant,
		Cycle:      CycleQuarterly,
		ReviewerID: "kbadmin-a",
		DueAt:      f.now.Add(7 * 24 * time.Hour),
		StaleDays:  90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign kbadmin: %v", err)
	}
	_, kbItems, err := f.service.GetCampaign(ctx, owner, kbCamp.ID)
	if err != nil {
		t.Fatalf("GetCampaign kbadmin: %v", err)
	}
	findKBItem := func(subjectType, subjectID, kbID string) ReviewItemView {
		for _, item := range kbItems {
			if item.SubjectType == subjectType && item.SubjectID == subjectID && (kbID == "" || item.KnowledgeBaseID == kbID) {
				return item
			}
		}
		t.Fatalf("missing kbCamp item %s:%s:%s", subjectType, subjectID, kbID)
		return ReviewItemView{}
	}
	kbAdminCaller := principal("tenant-a", "kbadmin-a", "session")
	if _, err := f.service.DecideItem(ctx, kbAdminCaller, kbCamp.ID, findKBItem(SubjectTenantMember, "stale-a", "").ID, DecideItemInput{
		Decision: "revoke",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kb admin revoking tenant member = %v, want ErrForbidden", err)
	}
	if _, err := f.service.DecideItem(ctx, kbAdminCaller, kbCamp.ID, findKBItem(SubjectKBMember, "stale-a", "kb-orphan").ID, DecideItemInput{
		Decision: "revoke",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("kb admin revoking member on unrelated kb-orphan = %v, want ErrForbidden", err)
	}
	if _, err := f.service.DecideItem(ctx, kbAdminCaller, kbCamp.ID, findKBItem(SubjectKBMember, "member-a", "kb-a").ID, DecideItemInput{
		Decision: "revoke", Reason: "kb admin cleanup",
	}); err != nil {
		t.Fatalf("kb admin revoking kb-a member failed: %v", err)
	}
	if _, err := f.service.DecideItem(ctx, kbAdminCaller, kbCamp.ID, findKBItem(SubjectFolderACL, "stale-a", "kb-a").ID, DecideItemInput{
		Decision: "revoke", Reason: "kb admin folder cleanup",
	}); err != nil {
		t.Fatalf("kb admin revoking kb-a folder acl failed: %v", err)
	}
}

func TestSelfApprovalBlockedForAPIKeyAndSCIMToken(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	owner := principal("tenant-a", "owner-a", "session")
	admin := principal("tenant-a", "admin-a", "session")

	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name:      "Token SoD Check",
		ScopeType: ScopeTenant,
		Cycle:     CycleQuarterly,
		DueAt:     f.now.Add(7 * 24 * time.Hour),
		StaleDays: 90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, items, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	var apiKeyItem, scimTokenItem ReviewItemView
	for _, item := range items {
		if item.SubjectType == SubjectAPIKey && item.SubjectID == "key-scoped" {
			apiKeyItem = item
		}
		if item.SubjectType == SubjectSCIMToken && item.SubjectID == "scim-a" {
			scimTokenItem = item
		}
	}
	if apiKeyItem.ID == "" || scimTokenItem.ID == "" {
		t.Fatalf("missing key/token items: api=%+v scim=%+v", apiKeyItem, scimTokenItem)
	}

	future := f.now.Add(48 * time.Hour)
	// owner-a created both key-scoped and scim-a and MUST NOT self-confirm or self-exception either.
	for _, target := range []struct {
		name string
		item ReviewItemView
	}{
		{"api_key", apiKeyItem},
		{"scim_token", scimTokenItem},
	} {
		if _, err := f.service.DecideItem(ctx, owner, campaign.ID, target.item.ID, DecideItemInput{
			Decision: "confirm", Reason: "self-approve",
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("owner self-confirming %s = %v, want ErrForbidden", target.name, err)
		}
		if _, err := f.service.DecideItem(ctx, owner, campaign.ID, target.item.ID, DecideItemInput{
			Decision: "exception", Reason: "self-exception", ExceptionExpiresAt: &future,
		}); !errors.Is(err, apperror.ErrForbidden) {
			t.Fatalf("owner self-exception on %s = %v, want ErrForbidden", target.name, err)
		}
	}

	// Even if legacy SnapshotJSON lacks createdBy, live DB lookup still blocks self-approval.
	if err := f.db.Model(&models.AccessReviewItem{}).Where("id IN ?", []string{apiKeyItem.ID, scimTokenItem.ID}).
		Update("snapshot_json", "{}").Error; err != nil {
		t.Fatalf("strip snapshot_json: %v", err)
	}
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, apiKeyItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "legacy snapshot self-approve",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner self-confirming api_key with empty snapshot = %v, want ErrForbidden", err)
	}
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, scimTokenItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "legacy snapshot self-approve",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("owner self-confirming scim_token with empty snapshot = %v, want ErrForbidden", err)
	}

	// A different reviewer (admin-a) CAN confirm owner-a's API key and SCIM token.
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, apiKeyItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "independent review",
	}); err != nil {
		t.Fatalf("admin confirming owner api_key failed: %v", err)
	}
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, scimTokenItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "independent review",
	}); err != nil {
		t.Fatalf("admin confirming owner scim_token failed: %v", err)
	}
}

func TestSelfApprovalBlockedForDepartmentAndGroupFolderACL(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	if err := f.db.AutoMigrate(&models.Department{}, &models.DepartmentMember{}, &models.SCIMGroup{}, &models.SCIMGroupMember{}); err != nil {
		t.Fatalf("migrate dept/scim tables: %v", err)
	}
	parentDept := models.Department{
		ID: "dept-root", TenantID: "tenant-a", Name: "Engineering", Path: "/dept-root/", Depth: 1, Source: "manual",
		CreatedAt: f.now, UpdatedAt: f.now,
	}
	childDept := models.Department{
		ID: "dept-child", TenantID: "tenant-a", ParentID: &parentDept.ID, Name: "Backend", Path: "/dept-root/dept-child/", Depth: 2, Source: "manual",
		CreatedAt: f.now, UpdatedAt: f.now,
	}
	if err := f.db.Create(&parentDept).Error; err != nil {
		t.Fatalf("seed parent dept: %v", err)
	}
	if err := f.db.Create(&childDept).Error; err != nil {
		t.Fatalf("seed child dept: %v", err)
	}
	// admin-a is a member of childDept (therefore effectively in parentDept too!) and scim group grp-eng.
	if err := f.db.Create(&models.DepartmentMember{
		TenantID: "tenant-a", DepartmentID: "dept-child", UserID: "admin-a", Source: "manual", CreatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed dept member: %v", err)
	}
	if err := f.db.Create(&models.SCIMGroup{
		ID: "grp-eng", TenantID: "tenant-a", DisplayName: "eng-scim", CreatedAt: f.now, UpdatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed scim group: %v", err)
	}
	if err := f.db.Create(&models.SCIMGroupMember{
		TenantID: "tenant-a", GroupID: "grp-eng", UserID: "admin-a", CreatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed scim group member: %v", err)
	}
	if err := f.db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-a",
		PrincipalType: models.FolderACLPrincipalDepartment, PrincipalID: "dept-root",
		Role: "editor", CreatedAt: f.now, UpdatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed dept folder acl: %v", err)
	}
	if err := f.db.Create(&models.FolderACLEntry{
		TenantID: "tenant-a", KnowledgeBaseID: "kb-a", FolderID: "fld-a",
		PrincipalType: models.FolderACLPrincipalGroup, PrincipalID: "grp-eng",
		Role: "viewer", CreatedAt: f.now, UpdatedAt: f.now,
	}).Error; err != nil {
		t.Fatalf("seed group folder acl: %v", err)
	}

	owner := principal("tenant-a", "owner-a", "session")
	admin := principal("tenant-a", "admin-a", "session")
	campaign, err := f.service.CreateCampaign(ctx, owner, CreateCampaignInput{
		Name: "Dept/Group Folder ACL SoD", ScopeType: ScopeTenant, Cycle: CycleQuarterly,
		DueAt: f.now.Add(7 * 24 * time.Hour), StaleDays: 90,
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	_, items, err := f.service.GetCampaign(ctx, owner, campaign.ID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	var deptItem, grpItem ReviewItemView
	for _, it := range items {
		if it.SubjectType == SubjectFolderACL && it.SubjectID == "department:dept-root" {
			deptItem = it
		}
		if it.SubjectType == SubjectFolderACL && it.SubjectID == "group:grp-eng" {
			grpItem = it
		}
	}
	if deptItem.ID == "" || grpItem.ID == "" {
		t.Fatalf("missing dept/group folder ACL items: dept=%+v grp=%+v", deptItem, grpItem)
	}
	// admin-a belongs to dept-child (ancestor dept-root) and grp-eng -> self-confirm MUST be forbidden!
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, deptItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "self-approve inherited dept",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin self-confirming ancestor department folder ACL = %v, want ErrForbidden", err)
	}
	if _, err := f.service.DecideItem(ctx, admin, campaign.ID, grpItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "self-approve group",
	}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin self-confirming SCIM group folder ACL = %v, want ErrForbidden", err)
	}
	// Independent reviewer (owner-a, not in dept or group) CAN confirm both!
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, deptItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "independent dept review",
	}); err != nil {
		t.Fatalf("owner confirming dept folder ACL failed: %v", err)
	}
	if _, err := f.service.DecideItem(ctx, owner, campaign.ID, grpItem.ID, DecideItemInput{
		Decision: "confirm", Reason: "independent group review",
	}); err != nil {
		t.Fatalf("owner confirming group folder ACL failed: %v", err)
	}
}
