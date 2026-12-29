package knowledgebase

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

type fakeModelCatalog struct {
	capability map[string]model.Capability
	refs       map[string]model.ModelRef
	dimensions map[string]int
}

func (f fakeModelCatalog) ResolveBinding(_ context.Context, _ string, capability model.Capability, requested string) (model.ModelRef, error) {
	ref, ok := f.refs[requested]
	if !ok || f.capability[requested] != capability {
		return model.ModelRef{}, apperror.Invalidf("unsupported %s model %q", capability, requested)
	}
	return ref, nil
}

func (f fakeModelCatalog) ResolveEmbeddingModel(_ context.Context, _, requested string) (model.EmbeddingBinding, error) {
	if f.capability[requested] != model.CapabilityEmbedding {
		return model.EmbeddingBinding{}, apperror.Invalidf("unsupported embedding model %q", requested)
	}
	dimension, ok := f.dimensions[requested]
	if !ok || dimension <= 0 {
		return model.EmbeddingBinding{}, apperror.Invalidf("embedding model %q has no dimension", requested)
	}
	return model.EmbeddingBinding{Model: requested, Dimension: dimension}, nil
}

func newFakeModelCatalog() fakeModelCatalog {
	return fakeModelCatalog{
		capability: map[string]model.Capability{
			"chat-a": model.CapabilityChat, "chat-b": model.CapabilityChat, "embed-x": model.CapabilityEmbedding,
			"m-1024": model.CapabilityEmbedding,
		},
		refs: map[string]model.ModelRef{
			"chat-a":  {Model: "chat-a", Provider: "remote", Version: "2024-08"},
			"chat-b":  {Model: "chat-b", Provider: "remote", Version: "2025-01"},
			"embed-x": {Model: "embed-x", Provider: "remote", Version: "v3"},
			"m-1024":  {Model: "m-1024", Provider: "remote", Version: "v1"},
		},
		dimensions: map[string]int{"embed-x": 1024, "m-1024": 1024},
	}
}

func bindModel(t *testing.T, service *Service, principal authz.Principal, id string, input UpdateInput) models.KnowledgeBase {
	t.Helper()
	row, err := service.Update(context.Background(), principal, id, input)
	if err != nil {
		t.Fatalf("update knowledge base %s: %v", id, err)
	}
	return row
}

func chatBinding(name string) UpdateInput { return UpdateInput{ChatModel: &name} }

func TestKnowledgeBasesBindDifferentChatModelsAndAudit(t *testing.T) {
	db := openConfigurationTestDB(t)
	seedAuthorization(t, db)
	now := time.Now().UTC()
	second := models.KnowledgeBase{
		ID: "kb-2", TenantID: "tenant-1", OwnerID: "owner", Name: "Second",
		RetrievalConfig: "{}", IndexingStrategy: "{}", ACLVersion: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&second).Error; err != nil {
		t.Fatalf("create second knowledge base: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-2", UserID: "editor", Role: "editor", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("grant editor access: %v", err)
	}
	authorizer := mustAuthorizer(t, db)
	if err := authorizer.RefreshPolicies(context.Background()); err != nil {
		t.Fatalf("refresh policies: %v", err)
	}
	service := NewService(db, authorizer, EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	service.SetModelCatalog(newFakeModelCatalog())
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	first := bindModel(t, service, principal, "kb-1", chatBinding("chat-a"))
	secondRow := bindModel(t, service, principal, "kb-2", chatBinding("chat-b"))
	if first.ChatModel != "chat-a" || first.ChatModelVersion != "2024-08" {
		t.Fatalf("unexpected kb-1 binding: %s/%s", first.ChatModel, first.ChatModelVersion)
	}
	if secondRow.ChatModel != "chat-b" || secondRow.ChatModelVersion != "2025-01" {
		t.Fatalf("unexpected kb-2 binding: %s/%s", secondRow.ChatModel, secondRow.ChatModelVersion)
	}

	var audits []models.AuditLog
	if err := db.Where("resource_type = ?", "model_binding").Order("created_at").Find(&audits).Error; err != nil {
		t.Fatalf("load binding audits: %v", err)
	}
	if len(audits) != 2 {
		t.Fatalf("expected two binding audits, got %d", len(audits))
	}
	firstAudit := decodeBindingAudit(t, audits[0].Reason)
	if firstAudit["capability"] != "chat" || firstAudit["model"] != "chat-a" || firstAudit["version"] != "2024-08" || firstAudit["previousModel"] != "" {
		t.Fatalf("unexpected kb-1 audit: %+v", firstAudit)
	}
	secondAudit := decodeBindingAudit(t, audits[1].Reason)
	if secondAudit["model"] != "chat-b" || secondAudit["previousVersion"] != "" {
		t.Fatalf("unexpected kb-2 audit: %+v", secondAudit)
	}
}

func TestModelBindingRejectsUnsupportedModelAndWritesNoAudit(t *testing.T) {
	db := openConfigurationTestDB(t)
	seedAuthorization(t, db)
	service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	service.SetModelCatalog(newFakeModelCatalog())
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	unknown := "chat-retired"
	if _, err := service.Update(context.Background(), principal, "kb-1", chatBinding(unknown)); err == nil {
		t.Fatal("expected unsupported model to be rejected")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("expected validation error, got %v", err)
	}
	var row models.KnowledgeBase
	if err := db.Where("id = ?", "kb-1").First(&row).Error; err != nil {
		t.Fatalf("load knowledge base: %v", err)
	}
	if row.ChatModel != "" {
		t.Fatalf("failed update must not persist a binding, got %q", row.ChatModel)
	}
	var audits int64
	if err := db.Model(&models.AuditLog{}).Where("resource_type = ?", "model_binding").Count(&audits).Error; err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if audits != 0 {
		t.Fatalf("failed update must not write an audit, got %d", audits)
	}

	// A capability mismatch is rejected the same way, not silently accepted.
	embeddingName := "embed-x"
	if _, err := service.Update(context.Background(), principal, "kb-1", chatBinding(embeddingName)); err == nil {
		t.Fatal("expected wrong-capability model to be rejected")
	}
}

func TestModelBindingRequiresConfiguredCatalog(t *testing.T) {
	db := openConfigurationTestDB(t)
	seedAuthorization(t, db)
	service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	// Clearing an override without a catalog is a no-op and stays allowed.
	empty := ""
	if _, err := service.Update(context.Background(), principal, "kb-1", chatBinding(empty)); err != nil {
		t.Fatalf("clearing an unset binding: %v", err)
	}
	if _, err := service.Update(context.Background(), principal, "kb-1", chatBinding("chat-a")); err == nil || !strings.Contains(err.Error(), "model registry is not configured") {
		t.Fatalf("expected registry configuration error, got %v", err)
	}
}

func TestModelBindingClearRecordsPreviousVersion(t *testing.T) {
	db := openConfigurationTestDB(t)
	seedAuthorization(t, db)
	service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	service.SetModelCatalog(newFakeModelCatalog())
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	bindModel(t, service, principal, "kb-1", chatBinding("chat-a"))
	// Re-selecting the same binding is not a change and must not add an audit.
	bindModel(t, service, principal, "kb-1", chatBinding("chat-a"))

	cleared := bindModel(t, service, principal, "kb-1", chatBinding(""))
	if cleared.ChatModel != "" || cleared.ChatModelVersion != "" {
		t.Fatalf("clearing the override must reset both fields, got %q/%q", cleared.ChatModel, cleared.ChatModelVersion)
	}

	var audits []models.AuditLog
	if err := db.Where("resource_type = ?", "model_binding").Order("created_at").Find(&audits).Error; err != nil {
		t.Fatalf("load binding audits: %v", err)
	}
	if len(audits) != 2 {
		t.Fatalf("expected bind and clear audits, got %d", len(audits))
	}
	clearAudit := decodeBindingAudit(t, audits[1].Reason)
	if clearAudit["model"] != "" || clearAudit["previousModel"] != "chat-a" || clearAudit["previousVersion"] != "2024-08" {
		t.Fatalf("unexpected clear audit: %+v", clearAudit)
	}
}

func TestModelBindingValidatesEmbeddingDimensionAndAllowsRegisteredModels(t *testing.T) {
	db := openConfigurationTestDB(t)
	seedAuthorization(t, db)
	service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	service.SetModelCatalog(newFakeModelCatalog())
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	modelName, dimension := "m-1024", 768
	if _, err := service.Update(context.Background(), principal, "kb-1", UpdateInput{EmbeddingModel: &modelName, EmbeddingDimension: &dimension}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected dimension mismatch rejection, got %v", err)
	}
	// An empty knowledge base may adopt any registered embedding model; the
	// dimension comes from the catalog, not from the caller.
	otherModel, otherDimension := "embed-x", 1024
	row, err := service.Update(context.Background(), principal, "kb-1", UpdateInput{EmbeddingModel: &otherModel, EmbeddingDimension: &otherDimension})
	if err != nil {
		t.Fatalf("bind registered embedding model: %v", err)
	}
	if row.EmbeddingModel != "embed-x" || row.EmbeddingDimension != 1024 {
		t.Fatalf("unexpected embedding binding: %s/%d", row.EmbeddingModel, row.EmbeddingDimension)
	}

	// A chat binding does not touch the embedding columns.
	var before models.KnowledgeBase
	if err := db.Where("id = ?", "kb-1").First(&before).Error; err != nil {
		t.Fatalf("load knowledge base: %v", err)
	}
	row = bindModel(t, service, principal, "kb-1", chatBinding("chat-a"))
	if row.EmbeddingModel != before.EmbeddingModel || row.EmbeddingDimension != before.EmbeddingDimension {
		t.Fatalf("chat binding must not change embedding binding, got %q/%d", row.EmbeddingModel, row.EmbeddingDimension)
	}
}

func decodeBindingAudit(t *testing.T, reason string) map[string]any {
	t.Helper()
	const prefix = "model_binding_updated: "
	if !strings.HasPrefix(reason, prefix) {
		t.Fatalf("unexpected audit reason: %q", reason)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(reason, prefix)), &payload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	return payload
}

type fakeFallbackCatalog struct {
	fakeModelCatalog
	vision map[string]bool
}

func (f fakeFallbackCatalog) ValidateChatFallbacks(ctx context.Context, tenantID string, requested []string) ([]string, error) {
	out := make([]string, 0, len(requested))
	for _, m := range requested {
		if _, err := f.ResolveBinding(ctx, tenantID, model.CapabilityChat, m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (f fakeFallbackCatalog) ValidateOCRFallbacks(_ context.Context, _ string, requested []string) ([]string, error) {
	out := make([]string, 0, len(requested))
	for _, m := range requested {
		if !f.vision[m] {
			return nil, apperror.Invalidf("model %q does not support vision", m)
		}
		out = append(out, m)
	}
	return out, nil
}

func TestFallbackModelsValidationAuditAndConfiguration(t *testing.T) {
	db := openConfigurationTestDB(t)
	if err := db.AutoMigrate(&models.ModelBudgetPolicy{}); err != nil {
		t.Fatalf("automigrate budget policy: %v", err)
	}
	seedAuthorization(t, db)
	principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

	// First test the legacy catalog path (does not implement FallbackModelCatalog).
	legacySvc := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	legacySvc.SetModelCatalog(newFakeModelCatalog())
	dups := []string{"chat-a", "chat-a"}
	if _, err := legacySvc.Update(context.Background(), principal, "kb-1", UpdateInput{ChatFallbackModels: &dups}); err == nil {
		t.Fatal("expected duplicate chat fallback rejection")
	}
	tooMany := []string{"chat-a", "chat-b", "c3", "c4", "c5", "c6"}
	if _, err := legacySvc.Update(context.Background(), principal, "kb-1", UpdateInput{ChatFallbackModels: &tooMany}); err == nil {
		t.Fatal("expected >5 chat fallback rejection")
	}
	ocrList := []string{"chat-a"}
	if _, err := legacySvc.Update(context.Background(), principal, "kb-1", UpdateInput{OCRFallbackModels: &ocrList}); err == nil {
		t.Fatal("expected ocr fallback rejection without FallbackModelCatalog")
	}
	validLegacy := []string{"chat-a", "chat-b"}
	updated, err := legacySvc.Update(context.Background(), principal, "kb-1", UpdateInput{ChatFallbackModels: &validLegacy})
	if err != nil {
		t.Fatalf("update legacy chat fallbacks: %v", err)
	}
	if got := decodeFallbackModels(updated.ChatFallbackModels); len(got) != 2 || got[0] != "chat-a" || got[1] != "chat-b" {
		t.Fatalf("unexpected decoded fallbacks: %v", got)
	}

	// Now test the full FallbackModelCatalog path with vision OCR fallbacks.
	fullSvc := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "m-1024", Dimension: 1024})
	fullSvc.SetModelCatalog(fakeFallbackCatalog{
		fakeModelCatalog: newFakeModelCatalog(),
		vision:           map[string]bool{"chat-b": true},
	})
	badOCR := []string{"chat-a"}
	if _, err := fullSvc.Update(context.Background(), principal, "kb-1", UpdateInput{OCRFallbackModels: &badOCR}); err == nil {
		t.Fatal("expected non-vision OCR fallback rejection")
	}
	goodOCR := []string{"chat-b"}
	updated, err = fullSvc.Update(context.Background(), principal, "kb-1", UpdateInput{OCRFallbackModels: &goodOCR})
	if err != nil {
		t.Fatalf("update ocr fallbacks: %v", err)
	}
	if got := decodeFallbackModels(updated.OCRFallbackModels); len(got) != 1 || got[0] != "chat-b" {
		t.Fatalf("unexpected ocr fallbacks: %v", got)
	}
	// Clear fallbacks cleanly.
	empty := []string{}
	updated, err = fullSvc.Update(context.Background(), principal, "kb-1", UpdateInput{ChatFallbackModels: &empty, OCRFallbackModels: &empty})
	if err != nil {
		t.Fatalf("clear fallbacks: %v", err)
	}
	if len(decodeFallbackModels(updated.ChatFallbackModels)) != 0 || len(decodeFallbackModels(updated.OCRFallbackModels)) != 0 {
		t.Fatalf("expected cleared fallbacks, got chat=%s ocr=%s", updated.ChatFallbackModels, updated.OCRFallbackModels)
	}
	// Verify invalid JSON degrades safely.
	if len(decodeFallbackModels("{bad")) != 0 || encodeFallbackModels(nil) != "[]" {
		t.Fatal("decode/encode fallback helpers did not handle edge cases")
	}
}
