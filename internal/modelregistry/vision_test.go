package modelregistry

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openVisionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "vision.db") + "?_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&models.Tenant{}, &models.KnowledgeBase{}, &models.ModelProvider{}, &models.ModelCatalogEntry{}, &models.AuditLog{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.Tenant{ID: "tenant-1", Name: "T1", Quota: "{}", RetrievalConfig: "{}", ChunkingConfig: "{}", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	return db
}

func TestVisionModelSettingLifecycle(t *testing.T) {
	db := openVisionTestDB(t)
	registry := newTestRegistry(t, db, Options{
		Models:                catalogModels(nil),
		DeploymentVisionModel: "env-vision",
		Cipher:                fakeCipher{},
	})
	ctx := context.Background()

	initial, err := registry.GetVisionModelSetting(ctx, "tenant-1")
	if err != nil {
		t.Fatalf("initial get: %v", err)
	}
	if initial.Mode != "inherit" || initial.EffectiveModel != "env-vision" || initial.EffectiveSource != "deployment" {
		t.Fatalf("initial = %+v", initial)
	}

	now := time.Now().UTC()
	if err := db.Create(&models.ModelProvider{
		ID: "mp-vis", TenantID: "tenant-1", Name: "Multi", Kind: "openai_compatible", BaseURL: "https://v.example/v1", Enabled: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if err := db.Create(&models.ModelCatalogEntry{
		ID: "me-vis", TenantID: "tenant-1", ProviderID: "mp-vis", Model: "qwen4-max", DisplayName: "qwen4-max", Capability: "chat", Enabled: true, SupportsVision: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed vision model: %v", err)
	}
	if err := db.Create(&models.ModelCatalogEntry{
		ID: "me-txt", TenantID: "tenant-1", ProviderID: "mp-vis", Model: "text-only", DisplayName: "text-only", Capability: "chat", Enabled: true, SupportsVision: false, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed text model: %v", err)
	}

	if _, err := registry.SetVisionModelSetting(ctx, "tenant-1", Actor{ID: "admin-1"}, "model", "text-only"); !isValidation(err) {
		t.Fatalf("expected validation error for non-vision model, got %v", err)
	}

	updated, err := registry.SetVisionModelSetting(ctx, "tenant-1", Actor{ID: "admin-1"}, "model", "qwen4-max")
	if err != nil {
		t.Fatalf("set model: %v", err)
	}
	if updated.Mode != "model" || updated.Model != "qwen4-max" || updated.EffectiveModel != "qwen4-max" || updated.EffectiveSource != "tenant" {
		t.Fatalf("updated = %+v", updated)
	}

	resolved, err := registry.ResolveVisionModel(ctx, "tenant-1")
	if err != nil || resolved != "qwen4-max" {
		t.Fatalf("resolve = %q, err=%v", resolved, err)
	}

	disabled, err := registry.SetVisionModelSetting(ctx, "tenant-1", Actor{ID: "admin-1"}, "disabled", "")
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if disabled.Mode != "disabled" || disabled.EffectiveModel != "" || disabled.EffectiveSource != "none" {
		t.Fatalf("disabled = %+v", disabled)
	}

	var audit models.AuditLog
	if err := db.Where("tenant_id = ? AND action = ?", "tenant-1", "update_vision_model").Order("id DESC").First(&audit).Error; err != nil {
		t.Fatalf("audit missing: %v", err)
	}
}
