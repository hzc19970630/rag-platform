package app

import (
	"context"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func activeSigningSecret(auth config.AuthConfig) string {
	for _, entry := range auth.SigningKeys {
		kid, secret, ok := strings.Cut(entry, ":")
		if ok && strings.TrimSpace(kid) == strings.TrimSpace(auth.ActiveKeyID) && strings.TrimSpace(secret) != "" {
			return secret
		}
	}
	if len(auth.SigningKeys) > 0 {
		if _, secret, ok := strings.Cut(auth.SigningKeys[0], ":"); ok && strings.TrimSpace(secret) != "" {
			return secret
		}
	}
	return auth.APIKeyPepper
}

// legalHoldIngestionAdapter bridges *legalhold.Service to ingestion.LegalHoldGuard
// so the ingestion domain never imports internal/legalhold.
type legalHoldIngestionAdapter struct {
	holds *legalhold.Service
}

func (a legalHoldIngestionAdapter) CheckDocumentHold(ctx context.Context, tenantID, knowledgeBaseID, documentID string, versionIDs []string) (*ingestion.LegalHoldMatch, error) {
	match, err := a.holds.CheckDocumentHold(ctx, tenantID, knowledgeBaseID, documentID, versionIDs)
	if err != nil || match == nil {
		return nil, err
	}
	return &ingestion.LegalHoldMatch{
		HoldID:     match.HoldID,
		CaseNumber: match.CaseNumber,
		ScopeType:  match.ScopeType,
		CreatedBy:  match.CreatedBy,
	}, nil
}

func (a legalHoldIngestionAdapter) BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]ingestion.LegalHoldMatch, error) {
	held, err := a.holds.BatchHeldDocumentIDs(ctx, tenantID, docs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ingestion.LegalHoldMatch, len(held))
	for docID, match := range held {
		out[docID] = ingestion.LegalHoldMatch{
			HoldID:     match.HoldID,
			CaseNumber: match.CaseNumber,
			ScopeType:  match.ScopeType,
			CreatedBy:  match.CreatedBy,
		}
	}
	return out, nil
}

func (a legalHoldIngestionAdapter) RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match ingestion.LegalHoldMatch, source string) {
	a.holds.RecordBlockedDeletion(ctx, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent, legalhold.HoldMatch{
		HoldID:     match.HoldID,
		CaseNumber: match.CaseNumber,
		ScopeType:  match.ScopeType,
		CreatedBy:  match.CreatedBy,
	}, source)
}

func (a legalHoldIngestionAdapter) RecordBlockedDeletions(ctx context.Context, tenantID string, entries []ingestion.BlockedDeletionRecord) {
	converted := make([]legalhold.BlockedDeletionAudit, 0, len(entries))
	for _, entry := range entries {
		converted = append(converted, legalhold.BlockedDeletionAudit{
			ActorID:      entry.ActorID,
			Action:       entry.Action,
			ResourceType: entry.ResourceType,
			ResourceID:   entry.ResourceID,
			RequestID:    entry.RequestID,
			IPAddress:    entry.IPAddress,
			UserAgent:    entry.UserAgent,
			Match: legalhold.HoldMatch{
				HoldID:     entry.Match.HoldID,
				CaseNumber: entry.Match.CaseNumber,
				ScopeType:  entry.Match.ScopeType,
				CreatedBy:  entry.Match.CreatedBy,
			},
			Source: entry.Source,
		})
	}
	a.holds.RecordBlockedDeletions(ctx, tenantID, converted)
}

func (a legalHoldIngestionAdapter) ResolveRetention(ctx context.Context, tenantID, knowledgeBaseID string) (int, string, error) {
	return a.holds.ResolveRetention(ctx, tenantID, knowledgeBaseID)
}

func (a legalHoldIngestionAdapter) ListAutoExpirePolicies(ctx context.Context) ([]ingestion.AutoExpireRule, error) {
	policies, err := a.holds.ListAutoExpirePolicies(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ingestion.AutoExpireRule, 0, len(policies))
	for _, p := range policies {
		out = append(out, ingestion.AutoExpireRule{
			TenantID:                 p.TenantID,
			KnowledgeBaseID:          p.KnowledgeBaseID,
			AutoExpireDays:           p.AutoExpireDays,
			ExpiryAction:             p.ExpiryAction,
			ExcludedKnowledgeBaseIDs: p.ExcludedKnowledgeBaseIDs,
		})
	}
	return out, nil
}

// legalHoldKBAdapter bridges *legalhold.Service to knowledgebase.LegalHoldChecker.
type legalHoldKBAdapter struct {
	holds *legalhold.Service
}

func (a legalHoldKBAdapter) CheckKnowledgeBaseHold(ctx context.Context, tenantID, knowledgeBaseID string) (bool, string, string, error) {
	match, err := a.holds.CheckKnowledgeBaseHold(ctx, tenantID, knowledgeBaseID)
	if err != nil || match == nil {
		return false, "", "", err
	}
	return true, match.HoldID, match.CaseNumber, nil
}

func (a legalHoldKBAdapter) RecordBlockedKBDeletion(ctx context.Context, principal authz.Principal, knowledgeBaseID, holdID, caseNumber string) {
	a.holds.RecordBlockedDeletion(ctx, principal.TenantID, principal.SubjectID, "delete", "knowledge_base", knowledgeBaseID, principal.RequestID, principal.IPAddress, principal.UserAgent, legalhold.HoldMatch{
		HoldID:     holdID,
		CaseNumber: caseNumber,
		ScopeType:  legalhold.ScopeKnowledgeBase,
		CreatedBy:  principal.SubjectID,
	}, "api")
}

// dlpIngestionAdapter bridges *dlp.Service to ingestion.DLPProcessor.
type dlpIngestionAdapter struct {
	service *dlp.Service
}

// NewDLPProcessor constructs the worker ingestion DLP bridge.
func NewDLPProcessor(service *dlp.Service) ingestion.DLPProcessor {
	if service == nil {
		return nil
	}
	return dlpIngestionAdapter{service: service}
}

func (a dlpIngestionAdapter) ProcessIngestBlocks(ctx context.Context, tenantID, kbID, actorID, documentID string, texts []string) ([]string, int, error) {
	res, err := a.service.ApplyStageBatch(ctx, tenantID, kbID, dlp.StageIngest, texts)
	if len(res.Findings) > 0 {
		a.service.RecordEvent(ctx, tenantID, actorID, dlp.StageIngest, "document", documentID, res.Blocked, res.Findings)
	}
	return res.Texts, res.Total, err
}

// dlpRuntimeAdapter bridges *dlp.Service to retrieval.DLPGuard and conversation.DLPGuard.
type dlpRuntimeAdapter struct {
	service *dlp.Service
}

func (a dlpRuntimeAdapter) ProcessQuery(ctx context.Context, tenantID, kbID, actorID, text string) (string, error) {
	res, err := a.service.ApplyStage(ctx, tenantID, kbID, dlp.StageQuery, text)
	if len(res.Findings) > 0 {
		a.service.RecordEvent(ctx, tenantID, actorID, dlp.StageQuery, "knowledge_base", kbID, res.Blocked, res.Findings)
	}
	return res.Text, err
}

func (a dlpRuntimeAdapter) ProcessOutput(ctx context.Context, tenantID, kbID, actorID, text string) (string, error) {
	res, err := a.service.ApplyStage(ctx, tenantID, kbID, dlp.StageOutput, text)
	if len(res.Findings) > 0 {
		a.service.RecordEvent(ctx, tenantID, actorID, dlp.StageOutput, "knowledge_base", kbID, res.Blocked, res.Findings)
	}
	return res.Text, err
}

// OutputDLPActive reports whether any DLP policy is enabled for the tenant,
// allowing the conversation service to suppress raw token deltas whenever
// output screening may redact or block generated content. Lookup errors fail
// closed so unscreened output never bypasses DLP.
func (a dlpRuntimeAdapter) OutputDLPActive(ctx context.Context, tenantID, _ string) (bool, error) {
	if a.service == nil {
		return false, nil
	}
	enabled, _, kbOverrides, err := a.service.SummaryForTenant(ctx, tenantID)
	if err != nil {
		return true, err
	}
	return enabled || kbOverrides > 0, nil
}

var _ conversation.DLPOutputPolicyChecker = dlpRuntimeAdapter{}
