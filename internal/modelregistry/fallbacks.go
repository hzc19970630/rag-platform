package modelregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	// MaxFallbackModels bounds ordered Chat/OCR fallback chains per knowledge base
	// so a degraded outage cannot fan out unboundedly across many upstreams.
	MaxFallbackModels = 5

	AuditActionModelFallback = "model_fallback"
)

// ChatRoutePlan is the ordered list of chat models to attempt for one turn.
// Candidates[0] is the first runnable model after pre-flight health checks; if
// the primary model failed pre-flight, PreFlightFrom/PreFlightReason describe
// that initial switch so the caller can record an audit event.
type ChatRoutePlan struct {
	Primary         string
	Candidates      []string
	PreFlightFrom   string
	PreFlightReason string
}

// VisionRoutePlan is the ordered list of OCR/vision models to attempt for one
// document page in a knowledge base.
type VisionRoutePlan struct {
	Primary         string
	Candidates      []string
	PreFlightFrom   string
	PreFlightReason string
}

// ParseFallbackList decodes a stored JSON array of model names. Invalid or empty
// payloads return an empty slice so legacy rows degrade cleanly.
func ParseFallbackList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return []string{}
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return []string{}
	}
	return normalizeUniqueList(values)
}

// EncodeFallbackList serializes a normalized fallback list to JSONB text.
func EncodeFallbackList(values []string) string {
	normalized := normalizeUniqueList(values)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func normalizeUniqueList(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		name := strings.TrimSpace(value)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, name)
	}
	return result
}

// ValidateChatFallbacks validates an ordered list of chat backup models against
// the deployment and tenant catalog. Every model must be enabled and serve chat.
func (r *Registry) ValidateChatFallbacks(ctx context.Context, tenantID string, requested []string) ([]string, error) {
	return r.validateFallbacks(ctx, tenantID, requested, false)
}

// ValidateOCRFallbacks validates an ordered list of OCR/vision backup models.
// Every model must be an enabled chat model declaring supports_vision=true.
func (r *Registry) ValidateOCRFallbacks(ctx context.Context, tenantID string, requested []string) ([]string, error) {
	return r.validateFallbacks(ctx, tenantID, requested, true)
}

func (r *Registry) validateFallbacks(ctx context.Context, tenantID string, requested []string, requireVision bool) ([]string, error) {
	if len(requested) == 0 {
		return []string{}, nil
	}
	cleaned := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			return nil, apperror.Invalidf("fallback model %q is listed more than once", name)
		}
		seen[name] = struct{}{}
		cleaned = append(cleaned, name)
	}
	if len(cleaned) > MaxFallbackModels {
		return nil, apperror.Invalidf("at most %d fallback models may be configured", MaxFallbackModels)
	}
	if len(cleaned) == 0 {
		return cleaned, nil
	}
	// Preload all candidate tenant catalog entries and their providers in at most
	// 2 batched queries instead of N+1 per-candidate lookups.
	toLoad := make([]string, 0, len(cleaned))
	for _, name := range cleaned {
		if _, isDeployment := r.models[name]; !isDeployment {
			toLoad = append(toLoad, name)
		}
	}
	entriesByModel, providersByID, err := r.loadTenantEntriesBatch(ctx, tenantID, toLoad)
	if err != nil {
		return nil, err
	}
	for _, name := range cleaned {
		if requireVision {
			if deployment, ok := r.models[name]; ok {
				if !deployment.supports(model.CapabilityChat) || (!deployment.SupportsVision && name != r.deploymentVisionModel) {
					return nil, apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", name)
				}
				continue
			}
			entry, ok := entriesByModel[name]
			if !ok {
				return nil, apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", name)
			}
			provider, pOK := providersByID[entry.ProviderID]
			if !pOK || !entry.Enabled || !provider.Enabled || model.Capability(entry.Capability) != model.CapabilityChat || !entry.SupportsVision {
				return nil, apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", name)
			}
			continue
		}
		if deployment, ok := r.models[name]; ok {
			if !deployment.supports(model.CapabilityChat) {
				return nil, apperror.Invalidf("unsupported %s model %q", model.CapabilityChat, name)
			}
			continue
		}
		entry, ok := entriesByModel[name]
		if !ok {
			return nil, apperror.Invalidf("unsupported %s model %q", model.CapabilityChat, name)
		}
		provider, pOK := providersByID[entry.ProviderID]
		if !pOK {
			return nil, apperror.Invalidf("unsupported %s model %q", model.CapabilityChat, name)
		}
		if model.Capability(entry.Capability) != model.CapabilityChat {
			return nil, apperror.Invalidf("model %q does not support %s", name, model.CapabilityChat)
		}
		if !entry.Enabled || !provider.Enabled {
			return nil, apperror.Invalidf("%s model %q is disabled", model.CapabilityChat, name)
		}
	}
	return cleaned, nil
}

// ResolveChatChain resolves the knowledge base's primary chat model and ordered
// fallback chain after applying pre-flight health checks and per-tenant RPM
// quota. If the primary fails pre-flight (disabled, missing, or unhealthy), the
// first healthy fallback becomes Candidates[0] and PreFlightFrom records the
// skipped primary so the caller can write a model_fallback audit entry.
func (r *Registry) ResolveChatChain(ctx context.Context, tenantID, knowledgeBaseID string) (ChatRoutePlan, error) {
	var row models.KnowledgeBase
	if err := r.db.WithContext(ctx).
		Select("id", "tenant_id", "chat_model", "chat_model_version", "chat_fallback_models").
		Where("tenant_id = ? AND id = ?", tenantID, knowledgeBaseID).
		Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ChatRoutePlan{}, apperror.ErrNotFound
		}
		return ChatRoutePlan{}, fmt.Errorf("load chat fallback chain: %w", err)
	}

	primaryName := strings.TrimSpace(row.ChatModel)
	if primaryName == "" {
		primaryName = r.defaults[model.CapabilityChat]
	}
	requested := make([]string, 0, 1+MaxFallbackModels)
	if primaryName != "" {
		requested = append(requested, primaryName)
	}
	requested = append(requested, ParseFallbackList(row.ChatFallbackModels)...)
	requested = normalizeUniqueList(requested)

	if len(requested) == 0 {
		return ChatRoutePlan{}, fmt.Errorf("model registry: no %s model is registered", model.CapabilityChat)
	}

	toLoad := make([]string, 0, len(requested))
	for _, name := range requested {
		if _, isDeployment := r.models[name]; !isDeployment {
			toLoad = append(toLoad, name)
		}
	}
	entriesByModel, providersByID, err := r.loadTenantEntriesBatch(ctx, tenantID, toLoad)
	if err != nil {
		return ChatRoutePlan{}, err
	}

	candidates := make([]string, 0, len(requested))
	var preFlightReason string
	primarySkipped := false
	for idx, name := range requested {
		ok, reason := r.preflightChatCandidateBatch(ctx, name, false, entriesByModel, providersByID)
		if ok {
			candidates = append(candidates, name)
			continue
		}
		if idx == 0 {
			primarySkipped = true
			preFlightReason = reason
		}
	}

	if len(candidates) == 0 {
		// Mirror historical ResolveForKnowledgeBase semantics: if every explicit
		// candidate in the chain failed pre-flight, fall back to the deployment
		// default when healthy.
		defaultName := r.defaults[model.CapabilityChat]
		if defaultName != "" {
			if ok, _ := r.preflightChatCandidateBatch(ctx, defaultName, false, entriesByModel, providersByID); ok {
				candidates = append(candidates, defaultName)
			}
		}
	}
	if len(candidates) == 0 {
		return ChatRoutePlan{}, fmt.Errorf("model registry: no healthy %s provider is available", model.CapabilityChat)
	}
	if err := r.consumeQuota(ctx, tenantID, model.CapabilityChat); err != nil {
		return ChatRoutePlan{}, err
	}

	plan := ChatRoutePlan{
		Primary:    requested[0],
		Candidates: candidates,
	}
	if primarySkipped && candidates[0] != requested[0] {
		plan.PreFlightFrom = requested[0]
		plan.PreFlightReason = preFlightReason
	}
	return plan, nil
}

// ResolveVisionChain resolves the ordered OCR/vision model chain for one
// knowledge base: [tenant/deployment active vision model, ...kb.ocr_fallback_models].
// When the tenant explicitly disabled vision OCR, an empty plan is returned.
func (r *Registry) ResolveVisionChain(ctx context.Context, tenantID, knowledgeBaseID string) (VisionRoutePlan, error) {
	setting, err := r.GetVisionModelSetting(ctx, tenantID)
	if err != nil {
		return VisionRoutePlan{}, err
	}
	if setting.Mode == VisionModeDisabled {
		return VisionRoutePlan{}, nil
	}
	offlineModel := OfflineOCRModelName(setting.OfflineEngine)
	if setting.Mode == VisionModeOffline || (setting.Mode == VisionModeInherit && setting.OfflineMode == OfflineOCRModeOnly) {
		return VisionRoutePlan{
			Primary:    offlineModel,
			Candidates: []string{offlineModel},
		}, nil
	}
	if setting.EffectiveSource == "none" || strings.TrimSpace(setting.EffectiveModel) == "" {
		return VisionRoutePlan{}, nil
	}
	requested := make([]string, 0, 2+MaxFallbackModels)
	if strings.TrimSpace(setting.EffectiveModel) != "" && !IsOfflineOCRModel(setting.EffectiveModel) {
		requested = append(requested, strings.TrimSpace(setting.EffectiveModel))
	}
	if r.db != nil && strings.TrimSpace(knowledgeBaseID) != "" && r.hasTable(r.db, &models.KnowledgeBase{}, "knowledge_bases") {
		var row models.KnowledgeBase
		err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).
			Select("id", "ocr_fallback_models").
			Where("id = ?", knowledgeBaseID).
			Take(&row).Error
		if err == nil {
			requested = append(requested, ParseFallbackList(row.OCRFallbackModels)...)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return VisionRoutePlan{}, fmt.Errorf("load knowledge base ocr fallbacks: %w", err)
		}
	}
	requested = normalizeUniqueList(requested)
	if len(requested) == 0 {
		if setting.OfflineMode == OfflineOCRModeFallback {
			return VisionRoutePlan{Primary: offlineModel, Candidates: []string{offlineModel}}, nil
		}
		return VisionRoutePlan{}, nil
	}

	entriesByModel, providersByID, err := r.loadTenantEntriesBatch(ctx, tenantID, requested)
	if err != nil {
		return VisionRoutePlan{}, err
	}

	candidates := make([]string, 0, len(requested)+1)
	var preFlightReason string
	primarySkipped := false
	for idx, name := range requested {
		// Deployment vision model (from OCR_VISION_MODEL env) may be served via the
		// deployment chat adapter even if not listed as a tenant provider row.
		if name == r.deploymentVisionModel && name != "" {
			if _, isTenantEntry := entriesByModel[name]; !isTenantEntry {
				candidates = append(candidates, name)
				continue
			}
		}
		ok, reason := r.preflightChatCandidateBatch(ctx, name, true, entriesByModel, providersByID)
		if ok {
			candidates = append(candidates, name)
			continue
		}
		if idx == 0 {
			primarySkipped = true
			preFlightReason = reason
		}
	}
	if setting.OfflineMode == OfflineOCRModeFallback {
		candidates = append(candidates, offlineModel)
	}
	plan := VisionRoutePlan{
		Primary:    requested[0],
		Candidates: candidates,
	}
	if primarySkipped && len(candidates) > 0 && candidates[0] != requested[0] {
		plan.PreFlightFrom = requested[0]
		plan.PreFlightReason = preFlightReason
	}
	return plan, nil
}

// loadTenantEntriesBatch loads a bounded set of tenant catalog entries and
// their distinct providers in at most 2 SQL queries (eliminating per-candidate
// N+1 queries during validation and route chain resolution).
func (r *Registry) loadTenantEntriesBatch(ctx context.Context, tenantID string, names []string) (map[string]models.ModelCatalogEntry, map[string]models.ModelProvider, error) {
	entriesByModel := make(map[string]models.ModelCatalogEntry, len(names))
	providersByID := make(map[string]models.ModelProvider)
	if r.db == nil || len(names) == 0 || !r.hasTable(r.db, &models.ModelCatalogEntry{}, "model_catalog_entries") {
		return entriesByModel, providersByID, nil
	}
	var entries []models.ModelCatalogEntry
	if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).
		Where("model IN ?", names).
		Find(&entries).Error; err != nil {
		return nil, nil, err
	}
	if len(entries) == 0 {
		return entriesByModel, providersByID, nil
	}
	providerIDs := make([]string, 0, len(entries))
	seenProviders := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		entriesByModel[entry.Model] = entry
		if _, dup := seenProviders[entry.ProviderID]; !dup {
			seenProviders[entry.ProviderID] = struct{}{}
			providerIDs = append(providerIDs, entry.ProviderID)
		}
	}
	if len(providerIDs) > 0 && r.hasTable(r.db, &models.ModelProvider{}, "model_providers") {
		var providers []models.ModelProvider
		if err := tenantdb.MustScoped(r.db.WithContext(ctx), tenantID).
			Where("id IN ?", providerIDs).
			Find(&providers).Error; err != nil {
			return nil, nil, err
		}
		for _, provider := range providers {
			providersByID[provider.ID] = provider
		}
	}
	return entriesByModel, providersByID, nil
}

func (r *Registry) preflightChatCandidateBatch(
	ctx context.Context,
	name string,
	requireVision bool,
	entriesByModel map[string]models.ModelCatalogEntry,
	providersByID map[string]models.ModelProvider,
) (bool, string) {
	if deployment, ok := r.models[name]; ok {
		if !deployment.supports(model.CapabilityChat) {
			return false, "unsupported_capability"
		}
		if requireVision && !deployment.SupportsVision && name != r.deploymentVisionModel {
			return false, "vision_unsupported"
		}
		healthy, timedOut := r.probeHealth(ctx, deployment)
		if healthy || timedOut {
			return true, ""
		}
		return false, "preflight_unhealthy"
	}
	entry, ok := entriesByModel[name]
	if !ok {
		return false, "not_registered"
	}
	provider, pOK := providersByID[entry.ProviderID]
	if !pOK {
		return false, "not_registered"
	}
	if model.Capability(entry.Capability) != model.CapabilityChat {
		return false, "unsupported_capability"
	}
	if requireVision && !entry.SupportsVision {
		return false, "vision_unsupported"
	}
	if !entry.Enabled || !provider.Enabled {
		return false, "disabled"
	}
	healthy, timedOut := r.probeProviderHealth(ctx, provider, []models.ModelCatalogEntry{entry})
	if healthy || timedOut {
		return true, ""
	}
	return false, "preflight_unhealthy"
}

// RecordFallbackAudit writes an audit_logs row and increments model_fallback_total
// whenever Chat or OCR transparently switches from a failing model to a backup.
func (r *Registry) RecordFallbackAudit(ctx context.Context, tenantID, knowledgeBaseID, capability, fromModel, toModel, reason, requestID, actorID string) {
	capLabel := strings.TrimSpace(capability)
	if capLabel == "" {
		capLabel = "chat"
	}
	reasonLabel := strings.TrimSpace(reason)
	if reasonLabel == "" {
		reasonLabel = "provider_error"
	}
	if r.metrics != nil {
		r.metrics.Inc("model_fallback_total", metrics.Labels("capability", capLabel, "reason", reasonLabel))
	}
	if r.db == nil || strings.TrimSpace(tenantID) == "" || !r.hasTable(r.db, &models.AuditLog{}, "audit_logs") {
		return
	}
	resourceID := strings.TrimSpace(knowledgeBaseID)
	if resourceID == "" {
		resourceID = tenantID
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "system"
	}
	detail := fmt.Sprintf("capability=%s from=%s to=%s reason=%s", capLabel, strings.TrimSpace(fromModel), strings.TrimSpace(toModel), reasonLabel)
	_ = tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		return tx.Create(&models.AuditLog{
			TenantID:     tenantID,
			ActorID:      actorID,
			Action:       AuditActionModelFallback,
			ResourceType: "model_binding",
			ResourceID:   resourceID,
			Allowed:      true,
			Reason:       detail,
			RequestID:    strings.TrimSpace(requestID),
		}).Error
	})
}

// RecordFallbackSuppressed increments the guardrail counter when a failure occurs
// after output bytes or tool-call events have already been emitted and fallback
// is intentionally suppressed.
func (r *Registry) RecordFallbackSuppressed(capability, reason string) {
	if r.metrics == nil {
		return
	}
	if strings.TrimSpace(capability) == "" {
		capability = "chat"
	}
	if strings.TrimSpace(reason) == "" {
		reason = "post_output"
	}
	r.metrics.Inc("model_fallback_suppressed_total", metrics.Labels("capability", capability, "reason", reason))
}
