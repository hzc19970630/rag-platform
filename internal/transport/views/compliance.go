package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/accessreview"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
)

func AccessReviewCampaign(v accessreview.CampaignView) httpapi.AccessReviewCampaign {
	return httpapi.AccessReviewCampaign{
		ID:          v.ID,
		TenantID:    v.TenantID,
		Name:        v.Name,
		Description: v.Description,
		ScopeType:   v.ScopeType,
		ScopeID:     v.ScopeID,
		Cycle:       v.Cycle,
		ReviewerID:  v.ReviewerID,
		DueAt:       v.DueAt,
		StaleDays:   v.StaleDays,
		Status:      v.Status,
		CreatedBy:   v.CreatedBy,
		CompletedBy: v.CompletedBy,
		CompletedAt: v.CompletedAt,
		CreatedAt:   v.CreatedAt,
		UpdatedAt:   v.UpdatedAt,
		Summary: httpapi.AccessReviewCampaignSummary{
			TotalItems:     v.Summary.TotalItems,
			PendingItems:   v.Summary.PendingItems,
			ConfirmedItems: v.Summary.ConfirmedItems,
			RevokedItems:   v.Summary.RevokedItems,
			ExceptionItems: v.Summary.ExceptionItems,
			RiskItems:      v.Summary.RiskItems,
		},
	}
}

func AccessReviewCampaigns(rows []accessreview.CampaignView) []httpapi.AccessReviewCampaign {
	out := make([]httpapi.AccessReviewCampaign, 0, len(rows))
	for _, row := range rows {
		out = append(out, AccessReviewCampaign(row))
	}
	return out
}

func AccessReviewItem(v accessreview.ReviewItemView) httpapi.AccessReviewItem {
	riskFlags := v.RiskFlags
	if riskFlags == nil {
		riskFlags = []string{}
	}
	return httpapi.AccessReviewItem{
		ID:              v.ID,
		CampaignID:      v.CampaignID,
		SubjectType:     v.SubjectType,
		SubjectID:       v.SubjectID,
		SubjectLabel:    v.SubjectLabel,
		KnowledgeBaseID: v.KnowledgeBaseID,
		FolderID:        v.FolderID,
		GrantedRole:     v.GrantedRole,
		Snapshot: httpapi.AccessReviewItemSnapshot{
			Email:              v.Snapshot.Email,
			DisplayName:        v.Snapshot.DisplayName,
			KnowledgeBaseName:  v.Snapshot.KnowledgeBaseName,
			FolderName:         v.Snapshot.FolderName,
			FolderPath:         v.Snapshot.FolderPath,
			IsOwner:            v.Snapshot.IsOwner,
			KeyPrefix:          v.Snapshot.KeyPrefix,
			CreatedBy:          v.Snapshot.CreatedBy,
			Capabilities:       v.Snapshot.Capabilities,
			KnowledgeBaseIDs:   v.Snapshot.KnowledgeBaseIDs,
			AllowedMCPTools:    v.Snapshot.AllowedMCPTools,
			RateLimitPerMinute: v.Snapshot.RateLimitPerMinute,
			ExpiresAt:          v.Snapshot.ExpiresAt,
			LastUsedAt:         v.Snapshot.LastUsedAt,
			LastSeenAt:         v.Snapshot.LastSeenAt,
			Status:             v.Snapshot.Status,
		},
		RiskFlags:          riskFlags,
		Decision:           v.Decision,
		DecisionReason:     v.DecisionReason,
		ExceptionExpiresAt: v.ExceptionExpiresAt,
		DecidedBy:          v.DecidedBy,
		DecidedAt:          v.DecidedAt,
		CreatedAt:          v.CreatedAt,
		UpdatedAt:          v.UpdatedAt,
	}
}

func AccessReviewItems(rows []accessreview.ReviewItemView) []httpapi.AccessReviewItem {
	out := make([]httpapi.AccessReviewItem, 0, len(rows))
	for _, row := range rows {
		out = append(out, AccessReviewItem(row))
	}
	return out
}

func AccessReviewFindings(report accessreview.FindingsReport) httpapi.AccessReviewFindingsResponse {
	findings := make([]httpapi.AccessReviewFinding, 0, len(report.Findings))
	for _, item := range report.Findings {
		findings = append(findings, httpapi.AccessReviewFinding{
			ID:                item.ID,
			Category:          item.Category,
			Severity:          item.Severity,
			SubjectType:       item.SubjectType,
			SubjectID:         item.SubjectID,
			SubjectLabel:      item.SubjectLabel,
			KnowledgeBaseID:   item.KnowledgeBaseID,
			Detail:            item.Detail,
			LastActivityAt:    item.LastActivityAt,
			RecommendedAction: item.RecommendedAction,
		})
	}
	return httpapi.AccessReviewFindingsResponse{
		TenantID:     report.TenantID,
		GeneratedAt:  report.GeneratedAt,
		InactiveDays: report.InactiveDays,
		Findings:     findings,
	}
}

func LegalHold(v legalhold.HoldView) httpapi.LegalHold {
	return httpapi.LegalHold{
		ID:                   v.ID,
		TenantID:             v.TenantID,
		ScopeType:            v.ScopeType,
		ScopeID:              v.ScopeID,
		CaseNumber:           v.CaseNumber,
		Reason:               v.Reason,
		Custodian:            v.Custodian,
		CreatedBy:            v.CreatedBy,
		StartsAt:             v.StartsAt,
		EndsAt:               v.EndsAt,
		Status:               v.Status,
		EffectiveActive:      v.EffectiveActive,
		DualControl:          v.DualControl,
		ReleaseRequestedBy:   v.ReleaseRequestedBy,
		ReleaseRequestedAt:   v.ReleaseRequestedAt,
		ReleaseRequestReason: v.ReleaseRequestReason,
		ReleasedBy:           v.ReleasedBy,
		ReleasedAt:           v.ReleasedAt,
		ReleaseReason:        v.ReleaseReason,
		CreatedAt:            v.CreatedAt,
		UpdatedAt:            v.UpdatedAt,
	}
}

func LegalHolds(rows []legalhold.HoldView) []httpapi.LegalHold {
	out := make([]httpapi.LegalHold, 0, len(rows))
	for _, row := range rows {
		out = append(out, LegalHold(row))
	}
	return out
}

func RetentionPolicy(v legalhold.RetentionPolicyView) httpapi.RetentionPolicy {
	return httpapi.RetentionPolicy{
		ID:                     v.ID,
		TenantID:               v.TenantID,
		KnowledgeBaseID:        v.KnowledgeBaseID,
		RetentionDays:          v.RetentionDays,
		EffectiveRetentionDays: v.EffectiveRetentionDays,
		ExpiryAction:           v.ExpiryAction,
		AutoExpireDays:         v.AutoExpireDays,
		DualControlRelease:     v.DualControlRelease,
		Source:                 v.Source,
		UpdatedBy:              v.UpdatedBy,
		UpdatedAt:              v.UpdatedAt,
	}
}

func RetentionPolicies(rows []legalhold.RetentionPolicyView) []httpapi.RetentionPolicy {
	out := make([]httpapi.RetentionPolicy, 0, len(rows))
	for _, row := range rows {
		out = append(out, RetentionPolicy(row))
	}
	return out
}

func EDiscoveryExport(v legalhold.ExportView) httpapi.EDiscoveryExport {
	return httpapi.EDiscoveryExport{
		ID:               v.ID,
		TenantID:         v.TenantID,
		LegalHoldID:      v.LegalHoldID,
		CaseNumber:       v.CaseNumber,
		Custodian:        v.Custodian,
		KnowledgeBaseID:  v.KnowledgeBaseID,
		DocumentIDs:      v.DocumentIDs,
		DateFrom:         v.DateFrom,
		DateTo:           v.DateTo,
		Status:           v.Status,
		ScopeDeclaration: v.ScopeDeclaration,
		BundleSHA256:     v.BundleSHA256,
		ManifestSHA256:   v.ManifestSHA256,
		BundleSizeBytes:  v.BundleSizeBytes,
		DocumentCount:    v.DocumentCount,
		VersionCount:     v.VersionCount,
		CitationCount:    v.CitationCount,
		AuditEventCount:  v.AuditEventCount,
		ErrorCode:        v.ErrorCode,
		ErrorMessage:     v.ErrorMessage,
		RequestedBy:      v.RequestedBy,
		ExpiresAt:        v.ExpiresAt,
		StartedAt:        v.StartedAt,
		CompletedAt:      v.CompletedAt,
		CreatedAt:        v.CreatedAt,
		UpdatedAt:        v.UpdatedAt,
	}
}

func EDiscoveryExports(rows []legalhold.ExportView) []httpapi.EDiscoveryExport {
	out := make([]httpapi.EDiscoveryExport, 0, len(rows))
	for _, row := range rows {
		out = append(out, EDiscoveryExport(row))
	}
	return out
}

func EDiscoveryDownloadLink(v legalhold.DownloadLinkView) httpapi.EDiscoveryDownloadLink {
	return httpapi.EDiscoveryDownloadLink{
		ExportID:       v.ExportID,
		DownloadURL:    v.DownloadURL,
		ExpiresAt:      v.ExpiresAt,
		BundleSHA256:   v.BundleSHA256,
		ManifestSHA256: v.ManifestSHA256,
		SizeBytes:      v.SizeBytes,
	}
}
