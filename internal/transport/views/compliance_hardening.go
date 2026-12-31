package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
)

func AuditChainSummary(v authz.AuditChainSummary) httpapi.AuditChainSummary {
	return httpapi.AuditChainSummary{
		Algorithm:          v.Algorithm,
		HMACConfigured:     v.HMACConfigured,
		KeyID:              v.KeyID,
		LastSeq:            v.LastSeq,
		LastHash:           v.LastHash,
		AnchorSeq:          v.AnchorSeq,
		LastVerifiedSeq:    v.LastVerifiedSeq,
		LastVerifiedAt:     v.LastVerifiedAt,
		LastVerifiedValid:  v.LastVerifiedValid,
		HeadSignature:      v.HeadSignature,
		HeadSignatureAlg:   v.HeadSignatureAlg,
		HeadSignatureKeyID: v.HeadSignatureKeyID,
	}
}

func AuditChainVerify(v authz.AuditChainVerification) httpapi.AuditChainVerifyResponse {
	return httpapi.AuditChainVerifyResponse{
		TenantID:           v.TenantID,
		Valid:              v.Valid,
		Algorithm:          v.Algorithm,
		KeyID:              v.KeyID,
		CheckedCount:       v.CheckedCount,
		LegacyCount:        v.LegacyCount,
		AnchorSeq:          v.AnchorSeq,
		FirstSeq:           v.FirstSeq,
		LastSeq:            v.LastSeq,
		HeadHash:           v.HeadHash,
		HeadSignature:      v.HeadSignature,
		HeadSignatureAlg:   v.HeadSignatureAlg,
		HeadSignatureKeyID: v.HeadSignatureKeyID,
		BrokenAtSeq:        v.BrokenAtSeq,
		BrokenReason:       v.BrokenReason,
		VerifiedAt:         v.VerifiedAt,
	}
}

func ComplianceStatus(v compliance.Status) httpapi.ComplianceStatus {
	deployHosts := v.EgressDeployHosts
	if deployHosts == nil {
		deployHosts = []string{}
	}
	tenantHosts := v.EgressTenantHosts
	if tenantHosts == nil {
		tenantHosts = []string{}
	}
	return httpapi.ComplianceStatus{
		TenantID:                v.TenantID,
		RLSMode:                 v.RLSMode,
		CryptoProfile:           v.CryptoProfile,
		CredentialCipher:        v.CredentialCipher,
		ObjectCipher:            v.ObjectCipher,
		SM2SigningEnabled:       v.SM2SigningEnabled,
		SM2KeyID:                v.SM2KeyID,
		SM2PublicKeyFingerprint: v.SM2PublicKeyFingerprint,
		KMSProvider:             v.KMSProvider,
		KMSKeyID:                v.KMSKeyID,
		KMSHealthy:              v.KMSHealthy,
		KMSError:                v.KMSError,
		S3SSEMode:               v.S3SSEMode,
		S3SSEKMSKeyID:           v.S3SSEKMSKeyID,
		AuditChain:              AuditChainSummary(v.AuditChain),
		EgressMode:              v.EgressMode,
		EgressDeployHosts:       deployHosts,
		EgressTenantHosts:       tenantHosts,
		EgressDenyPrivate:       v.EgressDenyPrivate,
		EgressRequireTLS:        v.EgressRequireTLS,
		DLPEnabled:              v.DLPEnabled,
		DLPMode:                 v.DLPMode,
		DLPKBOverrides:          v.DLPKBOverrides,
		GeneratedAt:             v.GeneratedAt,
	}
}

func KMSRotationReport(v compliance.RotationReport) httpapi.KMSRotationReport {
	return httpapi.KMSRotationReport{
		Provider:            v.Provider,
		KeyID:               v.KeyID,
		RotatedConnectors:   v.RotatedConnectors,
		RotatedProviders:    v.RotatedProviders,
		RotatedMFASecrets:   v.RotatedMFASecrets,
		SkippedAlreadyFresh: v.SkippedAlreadyFresh,
		CompletedAt:         v.CompletedAt,
	}
}

func DLPPolicy(v dlp.PolicyView) httpapi.DLPPolicy {
	builtins := make([]httpapi.DLPBuiltinRule, 0, len(v.BuiltinRules))
	for _, r := range v.BuiltinRules {
		builtins = append(builtins, httpapi.DLPBuiltinRule{ID: r.ID, Enabled: r.Enabled, Action: r.Action})
	}
	customs := make([]httpapi.DLPCustomRule, 0, len(v.CustomRules))
	for _, r := range v.CustomRules {
		customs = append(customs, httpapi.DLPCustomRule{
			Name: r.Name, Pattern: r.Pattern, Action: r.Action, Replacement: r.Replacement, Enabled: r.Enabled,
		})
	}
	return httpapi.DLPPolicy{
		ID:              v.ID,
		TenantID:        v.TenantID,
		KnowledgeBaseID: v.KnowledgeBaseID,
		Enabled:         v.Enabled,
		Mode:            v.Mode,
		ApplyOnIngest:   v.ApplyOnIngest,
		ApplyOnQuery:    v.ApplyOnQuery,
		ApplyOnOutput:   v.ApplyOnOutput,
		BuiltinRules:    builtins,
		CustomRules:     customs,
		UpdatedBy:       v.UpdatedBy,
		CreatedAt:       v.CreatedAt,
		UpdatedAt:       v.UpdatedAt,
	}
}

func DLPPolicies(rows []dlp.PolicyView) []httpapi.DLPPolicy {
	out := make([]httpapi.DLPPolicy, 0, len(rows))
	for _, row := range rows {
		out = append(out, DLPPolicy(row))
	}
	return out
}

func DLPTest(v dlp.Result) httpapi.DLPTestResponse {
	findings := make([]httpapi.DLPFindingCount, 0, len(v.Findings))
	for _, f := range v.Findings {
		findings = append(findings, httpapi.DLPFindingCount{Rule: f.Rule, Action: f.Action, Count: f.Count})
	}
	return httpapi.DLPTestResponse{
		Text:     v.Text,
		Modified: v.Modified,
		Blocked:  v.Blocked,
		Total:    v.Total,
		Findings: findings,
	}
}

func EgressPolicy(v compliance.EgressPolicyView) httpapi.EgressPolicy {
	deployHosts := v.DeploymentAllowlist
	if deployHosts == nil {
		deployHosts = []string{}
	}
	tenantHosts := v.TenantAllowedHosts
	if tenantHosts == nil {
		tenantHosts = []string{}
	}
	return httpapi.EgressPolicy{
		DeploymentMode:        v.DeploymentMode,
		DeploymentAllowlist:   deployHosts,
		DeploymentDenyPrivate: v.DeploymentDenyPrivate,
		DeploymentRequireTLS:  v.DeploymentRequireTLS,
		TenantEnabled:         v.TenantEnabled,
		TenantAllowedHosts:    tenantHosts,
		TenantDenyPrivate:     v.TenantDenyPrivate,
		TenantRequireTLS:      v.TenantRequireTLS,
		UpdatedBy:             v.UpdatedBy,
		UpdatedAt:             v.UpdatedAt,
	}
}

func EgressCheck(v egress.Decision) httpapi.EgressCheckResponse {
	return httpapi.EgressCheckResponse{
		Allowed: v.Allowed,
		Audited: v.Audited,
		Mode:    v.Mode,
		Host:    v.Host,
		Reason:  v.Reason,
	}
}
