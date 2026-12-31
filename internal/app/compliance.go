package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/compliance"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/conversation"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/legalhold"
	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func buildAuditChainSignerOptions(cfg config.ComplianceConfig, profile cryptoagile.Profile, sm2Signer *cryptoagile.SM2Signer) (persistence.AuditChainSignerOptions, error) {
	verifyKeys, err := config.ParseAuditHMACVerifyKeys(cfg.AuditHMACVerifyKeys)
	if err != nil {
		return persistence.AuditChainSignerOptions{}, fmt.Errorf("parse audit hmac verify keys: %w", err)
	}
	return persistence.AuditChainSignerOptions{
		Profile:            profile,
		HMACKey:            cfg.AuditHMACKey,
		HMACKID:            cfg.AuditHMACKID,
		HMACVerifyKeys:     verifyKeys,
		SM2Signer:          sm2Signer,
		AllowUnkeyedLegacy: cfg.AuditChainAllowUnkeyedLegacy,
	}, nil
}

func buildKMSOptions(cfg config.ComplianceConfig, sm2Signer *cryptoagile.SM2Signer) (secrets.KMSOptions, error) {
	sm2PrevSigners, err := config.ParseSM2PreviousSigners(cfg.CryptoSM2PreviousKeys)
	if err != nil {
		return secrets.KMSOptions{}, fmt.Errorf("parse sm2 previous keys: %w", err)
	}
	return secrets.KMSOptions{
		Provider:           cfg.KMSProvider,
		VaultAddr:          cfg.KMSVaultAddr,
		VaultToken:         cfg.KMSVaultToken,
		VaultMount:         cfg.KMSVaultMount,
		VaultKey:           cfg.KMSVaultKey,
		VaultDerived:       cfg.KMSVaultDerived,
		VaultAllowedKeys:   append([]string(nil), cfg.KMSVaultAllowedKeys...),
		HTTPEndpoint:       cfg.KMSHTTPEndpoint,
		HTTPToken:          cfg.KMSHTTPToken,
		HTTPAllowedKeys:    append([]string(nil), cfg.KMSHTTPAllowedKeys...),
		KeyID:              cfg.KMSKeyID,
		Timeout:            time.Duration(cfg.KMSTimeoutSec) * time.Second,
		DEKCacheTTL:        time.Duration(cfg.KMSDEKCacheSec) * time.Second,
		SM2Signer:          sm2Signer,
		SM2PreviousSigners: sm2PrevSigners,
	}, nil
}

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

// allSigningSecrets returns every configured signing secret (active + retired
// verification keys) so eDiscovery download tokens remain valid across
// JWT_SIGNING_KEYS rotations until their short DownloadTTL expires.
func allSigningSecrets(auth config.AuthConfig) []string {
	seen := make(map[string]struct{}, len(auth.SigningKeys)+1)
	out := make([]string, 0, len(auth.SigningKeys)+1)
	add := func(secret string) {
		s := strings.TrimSpace(secret)
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, entry := range auth.SigningKeys {
		if _, secret, ok := strings.Cut(entry, ":"); ok {
			add(secret)
		}
	}
	add(auth.APIKeyPepper)
	return out
}

// NewLegalHoldGuard bridges *legalhold.Service to ingestion.LegalHoldGuard
// so callers (such as cmd/worker) can enforce legal holds without coupling
// ingestion directly to internal/legalhold.
func NewLegalHoldGuard(holds *legalhold.Service) ingestion.LegalHoldGuard {
	if holds == nil {
		return nil
	}
	return legalHoldIngestionAdapter{holds: holds}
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

// legalHoldConversationAdapter bridges *legalhold.Service to
// conversation.LegalHoldGuard so the conversation domain never imports
// internal/legalhold.
type legalHoldConversationAdapter struct {
	holds *legalhold.Service
}

func (a legalHoldConversationAdapter) BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]conversation.LegalHoldMatch, error) {
	held, err := a.holds.BatchHeldDocumentIDs(ctx, tenantID, docs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]conversation.LegalHoldMatch, len(held))
	for docID, match := range held {
		out[docID] = conversation.LegalHoldMatch{
			HoldID:     match.HoldID,
			CaseNumber: match.CaseNumber,
			ScopeType:  match.ScopeType,
			CreatedBy:  match.CreatedBy,
		}
	}
	return out, nil
}

func (a legalHoldConversationAdapter) RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match conversation.LegalHoldMatch, source string) {
	a.holds.RecordBlockedDeletion(ctx, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent, legalhold.HoldMatch{
		HoldID:     match.HoldID,
		CaseNumber: match.CaseNumber,
		ScopeType:  match.ScopeType,
		CreatedBy:  match.CreatedBy,
	}, source)
}

var _ conversation.LegalHoldGuard = legalHoldConversationAdapter{}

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

func newDLPRuntimeAdapter(_ *gorm.DB, service *dlp.Service) dlpRuntimeAdapter {
	return dlpRuntimeAdapter{service: service}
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

// OutputDLPActive delegates directly to *dlp.Service.OutputDLPActive so output
// screening checks reuse its immediately-invalidated policy cache with zero
// staleness on policy updates and fail closed on lookup errors.
func (a dlpRuntimeAdapter) OutputDLPActive(ctx context.Context, tenantID, kbID string) (bool, error) {
	if a.service == nil {
		return false, nil
	}
	return a.service.OutputDLPActive(ctx, tenantID, kbID)
}

var _ conversation.DLPOutputPolicyChecker = dlpRuntimeAdapter{}

func dlpRedisOptions(cfg config.Config) dlp.RedisInvalidationOptions {
	return dlp.RedisInvalidationOptions{
		Addr:             cfg.RedisAddr,
		Password:         cfg.RedisPassword,
		SentinelAddrs:    cfg.RedisSentinelAddrs,
		SentinelMaster:   cfg.RedisSentinelMaster,
		SentinelPassword: cfg.RedisSentinelPassword,
	}
}

// wirePolicyInvalidation attaches a shared Redis/Sentinel Pub/Sub client to
// both DLP and Compliance services so policy mutations invalidate peer replica
// caches immediately without waiting for the local TTL. It returns the shared
// client and runtime context so conversation answer cancellation can reuse the
// exact same Pub/Sub connection and LIFO shutdown sequence.
func wirePolicyInvalidation(startupCtx context.Context, cfg config.Config, dlpService *dlp.Service, complianceService *compliance.Service, stack *closerStack) (redis.UniversalClient, context.Context, error) {
	if !cfg.RedisTargetConfigured() {
		return nil, nil, nil
	}
	client, err := dlp.NewRedisClient(startupCtx, dlpRedisOptions(cfg))
	if err != nil || client == nil {
		return nil, nil, err
	}
	runtimeCtx, cancelRuntime := context.WithCancel(context.Background())
	cleanup := true
	defer func() {
		if cleanup {
			if complianceService != nil {
				complianceService.StopInvalidationSubscriber()
			}
			if dlpService != nil {
				dlpService.StopInvalidationSubscriber()
			}
			cancelRuntime()
			_ = client.Close()
		}
	}()
	if dlpService != nil {
		dlpService.SetInvalidationClient(client)
		if err := dlpService.StartInvalidationSubscriber(runtimeCtx); err != nil {
			return nil, nil, err
		}
	}
	if complianceService != nil {
		complianceService.SetInvalidationClient(client)
		if err := complianceService.StartInvalidationSubscriber(runtimeCtx); err != nil {
			return nil, nil, err
		}
	}
	cleanup = false
	if stack != nil {
		// closerStack unwinds LIFO: stop subscribers first, cancel runtimeCtx, then close the shared Redis client.
		stack.add(client.Close)
		stack.add(func() error { cancelRuntime(); return nil })
		if dlpService != nil {
			stack.add(func() error { dlpService.StopInvalidationSubscriber(); return nil })
		}
		if complianceService != nil {
			stack.add(func() error { complianceService.StopInvalidationSubscriber(); return nil })
		}
	}
	return client, runtimeCtx, nil
}
