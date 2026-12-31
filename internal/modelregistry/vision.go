package modelregistry

import (
	"context"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	VisionModeInherit  = "inherit"
	VisionModeModel    = "model"
	VisionModeOffline  = "offline"
	VisionModeDisabled = "disabled"

	OfflineOCRModeOff      = "off"
	OfflineOCRModeFallback = "fallback"
	OfflineOCRModeOnly     = "only"
	OfflineOCRModelPrefix  = "offline:"

	visionModelDisabledSentinel = "__disabled__"
	visionModelOfflineSentinel  = "__offline__"
)

// OfflineOCRModelName returns the canonical model identifier stored in
// ocr_cache, page_coverage, and usage events for the B42 offline CPU OCR engine.
func OfflineOCRModelName(engine string) string {
	cleaned := strings.ToLower(strings.TrimSpace(engine))
	if cleaned == "" {
		cleaned = "auto"
	}
	return OfflineOCRModelPrefix + cleaned
}

// IsOfflineOCRModel reports whether modelName targets the local offline CPU OCR engine.
func IsOfflineOCRModel(modelName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelName)), OfflineOCRModelPrefix)
}

// VisionModelSetting describes how a tenant resolves its document OCR/vision
// model: explicit database selection, deployment env fallback, offline CPU OCR,
// or disabled.
type VisionModelSetting struct {
	Mode            string `json:"mode"`
	Model           string `json:"model"`
	EffectiveModel  string `json:"effectiveModel"`
	EffectiveSource string `json:"effectiveSource"`
	DeploymentModel string `json:"deploymentModel"`
	OfflineMode     string `json:"offlineMode"`
	OfflineEngine   string `json:"offlineEngine"`
}

func (r *Registry) loadTenantVisionRaw(ctx context.Context, tenantID string) (string, error) {
	if r.db == nil || strings.TrimSpace(tenantID) == "" || !r.hasTable(r.db, &models.Tenant{}, "tenants") {
		return "", nil
	}
	var row models.Tenant
	err := tenantdb.FromContext(tenantdb.WithTenant(ctx, tenantID), r.db).
		Select("id", "ocr_vision_model").
		Where("id = ?", tenantID).
		Take(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return "", nil
		}
		return "", fmt.Errorf("load tenant vision model: %w", err)
	}
	return strings.TrimSpace(row.OCRVisionModel), nil
}

// GetVisionModelSetting returns the tenant's vision model setting alongside
// the effective model resolved against the deployment fallback.
func (r *Registry) GetVisionModelSetting(ctx context.Context, tenantID string) (VisionModelSetting, error) {
	stored, err := r.loadTenantVisionRaw(ctx, tenantID)
	if err != nil {
		return VisionModelSetting{}, err
	}
	offlineMode := r.offlineOCRMode
	if offlineMode == "" {
		offlineMode = OfflineOCRModeOff
	}
	offlineEngine := r.offlineOCREngine
	if offlineEngine == "" {
		offlineEngine = "auto"
	}
	setting := VisionModelSetting{
		DeploymentModel: r.deploymentVisionModel,
		OfflineMode:     offlineMode,
		OfflineEngine:   offlineEngine,
	}
	switch {
	case stored == visionModelDisabledSentinel:
		setting.Mode = VisionModeDisabled
		setting.EffectiveSource = "none"
	case stored == visionModelOfflineSentinel:
		setting.Mode = VisionModeOffline
		setting.EffectiveModel = OfflineOCRModelName(offlineEngine)
		setting.EffectiveSource = "offline"
	case stored != "":
		setting.Mode = VisionModeModel
		setting.Model = stored
		setting.EffectiveModel = stored
		setting.EffectiveSource = "tenant"
	default:
		setting.Mode = VisionModeInherit
		switch {
		case offlineMode == OfflineOCRModeOnly:
			setting.EffectiveModel = OfflineOCRModelName(offlineEngine)
			setting.EffectiveSource = "offline"
		case r.deploymentVisionModel != "":
			setting.EffectiveModel = r.deploymentVisionModel
			setting.EffectiveSource = "deployment"
		case offlineMode == OfflineOCRModeFallback:
			setting.EffectiveModel = OfflineOCRModelName(offlineEngine)
			setting.EffectiveSource = "offline"
		default:
			setting.EffectiveSource = "none"
		}
	}
	return setting, nil
}

// ResolveVisionModel returns the active vision model name for worker document parsing.
func (r *Registry) ResolveVisionModel(ctx context.Context, tenantID string) (string, error) {
	setting, err := r.GetVisionModelSetting(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return setting.EffectiveModel, nil
}

// SetVisionModelSetting validates and persists the tenant's document vision model
// override, verifying that any named model belongs to an enabled chat entry
// with supports_vision=true.
func (r *Registry) SetVisionModelSetting(ctx context.Context, tenantID string, actor Actor, mode, modelName string) (VisionModelSetting, error) {
	mode = strings.TrimSpace(mode)
	modelName = strings.TrimSpace(modelName)
	var nextValue string
	switch mode {
	case VisionModeInherit:
		nextValue = ""
	case VisionModeDisabled:
		nextValue = visionModelDisabledSentinel
	case VisionModeOffline:
		nextValue = visionModelOfflineSentinel
	case VisionModeModel:
		if modelName == "" {
			return VisionModelSetting{}, apperror.Invalidf("vision model is required when mode is model")
		}
		if err := r.validateVisionCandidate(ctx, tenantID, modelName); err != nil {
			return VisionModelSetting{}, err
		}
		nextValue = modelName
	default:
		return VisionModelSetting{}, apperror.Invalidf("vision model mode must be inherit, model, offline, or disabled")
	}

	if err := tenantdb.InTx(ctx, r.db, tenantID, func(tx *gorm.DB) error {
		updated := tx.Model(&models.Tenant{}).Where("id = ?", tenantID).Update("ocr_vision_model", nextValue)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 0 {
			return apperror.ErrNotFound
		}
		reason := fmt.Sprintf("mode=%s", mode)
		if mode == VisionModeModel {
			reason = fmt.Sprintf("mode=model; model=%s", modelName)
		}
		return tx.WithContext(ctx).Create(&models.AuditLog{
			TenantID: tenantID, ActorID: actor.ID,
			Action: "update_vision_model", ResourceType: "tenant_config", ResourceID: tenantID,
			Allowed: true, Reason: reason,
			RequestID: actor.RequestID, IPAddress: actor.IPAddress, UserAgent: actor.UserAgent,
		}).Error
	}); err != nil {
		return VisionModelSetting{}, err
	}
	return r.GetVisionModelSetting(ctx, tenantID)
}

func (r *Registry) validateVisionCandidate(ctx context.Context, tenantID, modelName string) error {
	if deployment, ok := r.models[modelName]; ok {
		if deployment.supports(model.CapabilityChat) && (deployment.SupportsVision || modelName == r.deploymentVisionModel) {
			return nil
		}
		return apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", modelName)
	}
	if r.db == nil {
		return apperror.Invalidf("model registry database is not configured")
	}
	entry, provider, err := r.loadTenantEntry(ctx, tenantID, modelName)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", modelName)
		}
		return fmt.Errorf("validate vision candidate: %w", err)
	}
	if !entry.Enabled || !provider.Enabled || model.Capability(entry.Capability) != model.CapabilityChat || !entry.SupportsVision {
		return apperror.Invalidf("model %q must be an enabled chat model with supports_vision enabled", modelName)
	}
	return nil
}
