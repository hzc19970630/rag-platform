package views

import (
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/accessreview"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
)

func TestComplianceViewMappers(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	rpm := 60

	campaigns := AccessReviewCampaigns([]accessreview.CampaignView{{
		ID: "arc-1", TenantID: "t1", Name: "Q4", ScopeType: "tenant", Cycle: "quarterly",
		ReviewerID: "u1", DueAt: exp, StaleDays: 90, Status: "OPEN", CreatedBy: "u1",
		CreatedAt: now, UpdatedAt: now,
		Summary: accessreview.CampaignSummary{TotalItems: 2, PendingItems: 1, ConfirmedItems: 1, RiskItems: 1},
	}})
	if len(campaigns) != 1 || campaigns[0].Summary.TotalItems != 2 {
		t.Fatalf("AccessReviewCampaigns = %+v", campaigns)
	}

	items := AccessReviewItems([]accessreview.ReviewItemView{{
		ID: "ari-1", CampaignID: "arc-1", SubjectType: "api_key", SubjectID: "key-1", SubjectLabel: "Bot",
		Snapshot: accessreview.ItemSnapshot{KeyPrefix: "rk_1", Capabilities: []string{"chat"}, RateLimitPerMinute: &rpm, ExpiresAt: &exp},
		Decision: "PENDING", CreatedAt: now, UpdatedAt: now,
	}})
	if len(items) != 1 || items[0].RiskFlags == nil || items[0].Snapshot.KeyPrefix != "rk_1" {
		t.Fatalf("AccessReviewItems = %+v", items)
	}

	findings := AccessReviewFindings(accessreview.FindingsReport{
		TenantID: "t1", GeneratedAt: now, InactiveDays: 90,
		Findings: []accessreview.FindingView{{ID: "f1", Category: "single_owner_tenant", Severity: "high", SubjectType: "tenant", SubjectID: "t1", SubjectLabel: "t1", Detail: "single", RecommendedAction: "add"}},
	})
	if len(findings.Findings) != 1 || findings.Findings[0].Category != "single_owner_tenant" {
		t.Fatalf("AccessReviewFindings = %+v", findings)
	}

	holds := LegalHolds([]legalhold.HoldView{{
		ID: "lh-1", TenantID: "t1", ScopeType: "document", ScopeID: "doc-1", CaseNumber: "CASE-1",
		Reason: "freeze", Custodian: "u1", CreatedBy: "u1", StartsAt: now, Status: "ACTIVE", EffectiveActive: true, DualControl: true,
		CreatedAt: now, UpdatedAt: now,
	}})
	if len(holds) != 1 || !holds[0].EffectiveActive || !holds[0].DualControl {
		t.Fatalf("LegalHolds = %+v", holds)
	}

	policies := RetentionPolicies([]legalhold.RetentionPolicyView{{
		ID: "rp-1", TenantID: "t1", KnowledgeBaseID: "", RetentionDays: 14, EffectiveRetentionDays: 14,
		ExpiryAction: "keep_metadata_only", AutoExpireDays: 365, DualControlRelease: true, Source: "tenant", UpdatedBy: "u1", UpdatedAt: now,
	}})
	if len(policies) != 1 || policies[0].ExpiryAction != "keep_metadata_only" {
		t.Fatalf("RetentionPolicies = %+v", policies)
	}

	exports := EDiscoveryExports([]legalhold.ExportView{{
		ID: "ed-1", TenantID: "t1", CaseNumber: "CASE-1", Status: "COMPLETED",
		BundleSHA256: "abc", ManifestSHA256: "def", BundleSizeBytes: 128, DocumentCount: 1, VersionCount: 2,
		RequestedBy: "u1", CreatedAt: now, UpdatedAt: now,
	}})
	if len(exports) != 1 || exports[0].BundleSHA256 != "abc" {
		t.Fatalf("EDiscoveryExports = %+v", exports)
	}

	link := EDiscoveryDownloadLink(legalhold.DownloadLinkView{
		ExportID: "ed-1", DownloadURL: "/api/v1/ediscovery/exports/ed-1/download?token=x",
		ExpiresAt: exp, BundleSHA256: "abc", ManifestSHA256: "def", SizeBytes: 128,
	})
	if link.ExportID != "ed-1" || link.SizeBytes != 128 {
		t.Fatalf("EDiscoveryDownloadLink = %+v", link)
	}
}
