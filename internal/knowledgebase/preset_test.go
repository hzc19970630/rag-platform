package knowledgebase

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/presets"
)

type fakePresetCatalog struct {
	manifest presets.Manifest
	err      error
	gotName  string
	gotVer   string
}

func (c *fakePresetCatalog) Get(_ context.Context, _ string, name, version string) (presets.Manifest, error) {
	c.gotName = name
	c.gotVer = version
	return c.manifest, c.err
}

func TestCreateAppliesPresetDefaults(t *testing.T) {
	service, _ := newKBFixture(t)
	catalog := &fakePresetCatalog{manifest: presets.Manifest{
		Name:    "team-pack",
		Version: "1.0.0",
		Retrieval: map[string]json.RawMessage{
			"top_k": json.RawMessage(`5`),
		},
		Chunking: map[string]json.RawMessage{
			"size":    json.RawMessage(`400`),
			"overlap": json.RawMessage(`40`),
		},
	}}
	service.SetPresetCatalog(catalog)

	created, err := service.Create(context.Background(), ownerA(), CreateInput{
		Name: "Preset KB", PresetName: "team-pack", PresetVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("create with preset: %v", err)
	}
	if catalog.gotName != "team-pack" || catalog.gotVer != "1.0.0" {
		t.Fatalf("catalog lookup = %q@%q", catalog.gotName, catalog.gotVer)
	}
	if created.PresetName != "team-pack" || created.PresetVersion != "1.0.0" {
		t.Fatalf("preset binding = %q@%q", created.PresetName, created.PresetVersion)
	}
	var retrieval map[string]any
	if err := json.Unmarshal([]byte(created.RetrievalConfig), &retrieval); err != nil || retrieval["top_k"] != float64(5) {
		t.Fatalf("retrieval config = %s, err=%v", created.RetrievalConfig, err)
	}
	var chunking map[string]any
	if err := json.Unmarshal([]byte(created.ChunkingConfig), &chunking); err != nil || chunking["size"] != float64(400) || chunking["overlap"] != float64(40) {
		t.Fatalf("chunking config = %s, err=%v", created.ChunkingConfig, err)
	}

	withoutPreset, err := service.Create(context.Background(), ownerA(), CreateInput{Name: "Plain KB"})
	if err != nil {
		t.Fatalf("create without preset: %v", err)
	}
	if withoutPreset.PresetName != "" || withoutPreset.PresetVersion != "" {
		t.Fatalf("plain knowledge base must not inherit a preset binding: %+v", withoutPreset)
	}
	if withoutPreset.ChunkingConfig != "{}" || withoutPreset.RetrievalConfig != "{}" {
		t.Fatalf("plain knowledge base must keep empty config defaults: %+v", withoutPreset)
	}
}

func TestCreatePresetLookupErrors(t *testing.T) {
	service, _ := newKBFixture(t)
	if _, err := service.Create(context.Background(), ownerA(), CreateInput{Name: "No Catalog", PresetName: "team-pack"}); err == nil {
		t.Fatal("missing preset catalog must be rejected")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("missing catalog = %v, want validation error", err)
	}
	service.SetPresetCatalog(&fakePresetCatalog{err: apperror.Invalidf("unknown preset %q", "missing-pack")})
	if _, err := service.Create(context.Background(), ownerA(), CreateInput{Name: "Unknown", PresetName: "missing-pack"}); err == nil || !strings.Contains(err.Error(), "unknown preset") {
		t.Fatalf("unknown preset = %v", err)
	}
}

func TestCreatePresetWithRerankEnabledEnforcesQualityGate(t *testing.T) {
	service, db := newKBFixture(t)
	ctx := context.Background()

	rerankPreset := &fakePresetCatalog{manifest: presets.Manifest{
		Name:    "rerank-pack",
		Version: "1.0.0",
		Retrieval: map[string]json.RawMessage{
			"rerank_enabled": json.RawMessage(`true`),
			"top_k":          json.RawMessage(`6`),
		},
		Chunking: map[string]json.RawMessage{"size": json.RawMessage(`512`)},
	}}
	service.SetPresetCatalog(rerankPreset)
	gate := &stubQualityGate{err: apperror.ErrConflict}
	service.SetQualityGate(gate)

	// 1. Tenant effective rerank_enabled is false -> preset enabling rerank_enabled=true
	//    MUST run checkRetrievalQualityGate and block creation with ErrConflict!
	if _, err := service.Create(ctx, ownerA(), CreateInput{
		Name: "Blocked Rerank KB", PresetName: "rerank-pack", PresetVersion: "1.0.0",
	}); !errors.Is(err, apperror.ErrConflict) {
		t.Fatalf("Create with rerank preset without eval = %v, want ErrConflict", err)
	}
	if gate.calls != 1 {
		t.Fatalf("expected 1 quality gate call, got %d", gate.calls)
	}
	var count int64
	db.Model(&models.KnowledgeBase{}).Where("name = ?", "Blocked Rerank KB").Count(&count)
	if count != 0 {
		t.Fatalf("blocked preset KB must not be persisted, found %d rows", count)
	}

	// 2. When tenant already enables rerank_enabled=true effectively, preset does not
	//    transition false->true and MUST NOT invoke the quality gate.
	service.SetTenantParamsResolver(&stubTenantParamsResolver{override: `{"rerank_enabled":true}`})
	if _, err := service.Create(ctx, ownerA(), CreateInput{
		Name: "Inherited Rerank KB", PresetName: "rerank-pack", PresetVersion: "1.0.0",
	}); err != nil {
		t.Fatalf("Create with already-enabled tenant rerank failed: %v", err)
	}
	if gate.calls != 1 {
		t.Fatalf("expected no extra quality gate call when tenant already enables rerank, got %d", gate.calls)
	}

	// 3. When tenant effective is false and quality gate passes, preset Create succeeds.
	service.SetTenantParamsResolver(&stubTenantParamsResolver{override: `{}`})
	gate.err = nil
	created, err := service.Create(ctx, ownerA(), CreateInput{
		Name: "Allowed Rerank KB", PresetName: "rerank-pack", PresetVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("Create with rerank preset and passing eval failed: %v", err)
	}
	if gate.calls != 2 || created.PresetName != "rerank-pack" {
		t.Fatalf("unexpected gate calls=%d created=%+v", gate.calls, created)
	}
}
