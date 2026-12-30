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
