package tenantconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type allowOperator struct{}

func (allowOperator) RequireTenantOperator(context.Context, authz.Principal) error { return nil }

func openTenantConfigDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.Tenant{}, &models.KnowledgeBase{}, &models.AuditLog{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Create(&models.Tenant{ID: "tenant-1", Name: "one"}).Error; err != nil {
		t.Fatalf("seed tenant 1: %v", err)
	}
	if err := db.Create(&models.Tenant{ID: "tenant-2", Name: "two"}).Error; err != nil {
		t.Fatalf("seed tenant 2: %v", err)
	}
	return db
}

func testConfig() config.Config {
	return config.Config{
		Chunk: config.ChunkConfig{Size: 900, Overlap: 120, MinSize: 0, Markers: []string{"\n\n", "\n"}},
		Retrieval: config.RetrievalConfig{
			TopK: 8, EmbeddingTopK: 20, KeywordTopK: 20, VectorThreshold: 0.2,
			RerankTopK: 8, RerankThreshold: -10, VectorOversample: 1,
			VectorIterativeScan: true, ContextTokenLimit: 3000, AdjacentExpansion: 1,
			MaxAdjacentChunks: 2, RRFK: 60, ExpansionScoreFactor: 0.5,
		},
	}
}

func testDeployment() Deployment {
	cfg := testConfig()
	return Deployment{
		Retrieval: configschema.NewTier(config.RetrievalValues(cfg.Retrieval), map[string]bool{}),
		Chunking:  configschema.NewTier(config.ChunkingValues(cfg.Chunk), map[string]bool{}),
		Chunk: ChunkPolicy{
			Size: cfg.Chunk.Size, Overlap: cfg.Chunk.Overlap, MinSize: cfg.Chunk.MinSize, Markers: cfg.Chunk.Markers,
		},
	}
}

func rawValues(t *testing.T, values map[string]any) map[string]json.RawMessage {
	t.Helper()
	result := map[string]json.RawMessage{}
	for key, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		result[key] = encoded
	}
	return result
}

func TestPutResolvesTenantTier(t *testing.T) {
	db := openTenantConfigDB(t)
	service := NewService(db, allowOperator{}, testDeployment())
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1", RequestID: "req-1"}

	view, err := service.Put(context.Background(), principal, Input{
		Retrieval: rawValues(t, map[string]any{"top_k": 5}),
		Chunking:  rawValues(t, map[string]any{"size": 512}),
	})
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if view.Retrieval.States["top_k"].Source != configschema.SourceTenant {
		t.Fatalf("top_k source = %+v", view.Retrieval.States["top_k"])
	}
	if string(view.Retrieval.Effective["top_k"]) != "5" {
		t.Fatalf("top_k effective = %s", view.Retrieval.Effective["top_k"])
	}
	if view.Retrieval.States["keyword_top_k"].Source != configschema.SourceDefault {
		t.Fatalf("keyword_top_k source = %+v", view.Retrieval.States["keyword_top_k"])
	}
	if string(view.Retrieval.States["keyword_top_k"].Default) != "20" {
		t.Fatalf("keyword_top_k default = %s", view.Retrieval.States["keyword_top_k"].Default)
	}
	if view.Chunking.States["size"].ApplyMode != configschema.ApplyNextIngest {
		t.Fatalf("chunking apply mode = %q", view.Chunking.States["size"].ApplyMode)
	}

	raw, err := service.TenantRetrievalOverride(context.Background(), "tenant-1")
	if err != nil || !strings.Contains(raw, `"top_k":5`) {
		t.Fatalf("tenant override = %q, err=%v", raw, err)
	}
	chunking, err := service.ChunkingForTenant(context.Background(), "tenant-1")
	if err != nil {
		t.Fatalf("chunking: %v", err)
	}
	if chunking.Size != 512 || chunking.Overlap != 120 {
		t.Fatalf("chunking = %+v", chunking)
	}
}

func TestPutRejectsUnknownAndOutOfRange(t *testing.T) {
	db := openTenantConfigDB(t)
	service := NewService(db, allowOperator{}, testDeployment())
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	if _, err := service.Put(context.Background(), principal, Input{Retrieval: rawValues(t, map[string]any{"top_k": 900})}); err == nil {
		t.Fatal("expected range error")
	}
	if _, err := service.Put(context.Background(), principal, Input{Retrieval: rawValues(t, map[string]any{"typo_key": 1})}); err == nil {
		t.Fatal("expected unknown key error")
	}
	if _, err := service.Put(context.Background(), principal, Input{Chunking: rawValues(t, map[string]any{"size": 100, "overlap": 100})}); err == nil {
		t.Fatal("expected chunking relation error")
	}
}

func TestPutValidatesPartialChunkingAgainstDeploymentDefaults(t *testing.T) {
	db := openTenantConfigDB(t)
	// Deployment defaults: size=900, overlap=120, min_size=0.
	service := NewService(db, allowOperator{}, testDeployment())
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	for _, tc := range []struct {
		name  string
		patch map[string]any
	}{
		{"overlap larger than deployment size", map[string]any{"overlap": 1000}},
		{"overlap equal to deployment size", map[string]any{"overlap": 900}},
		{"size smaller than deployment overlap", map[string]any{"size": 100}},
		{"size equal to deployment overlap", map[string]any{"size": 120}},
		{"min_size equal to deployment size", map[string]any{"min_size": 900}},
		{"min_size larger than deployment size", map[string]any{"min_size": 1200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := service.Put(context.Background(), principal, Input{
				Chunking: rawValues(t, tc.patch),
			}); err == nil {
				t.Fatalf("partial chunking patch %v must be rejected against deployment defaults", tc.patch)
			}
		})
	}

	// Paired override lowering both size and overlap must succeed.
	if _, err := service.Put(context.Background(), principal, Input{
		Chunking: rawValues(t, map[string]any{"size": 100, "overlap": 50}),
	}); err != nil {
		t.Fatalf("paired chunking override rejected: %v", err)
	}
	// Clearing chunking overrides back to empty map must succeed.
	if _, err := service.Put(context.Background(), principal, Input{
		Chunking: map[string]json.RawMessage{},
	}); err != nil {
		t.Fatalf("clearing chunking overrides rejected: %v", err)
	}
}

func TestPutIsTenantScoped(t *testing.T) {
	db := openTenantConfigDB(t)
	service := NewService(db, allowOperator{}, testDeployment())
	principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

	if _, err := service.Put(context.Background(), principal, Input{
		Retrieval: rawValues(t, map[string]any{"top_k": 3}),
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	var other models.Tenant
	if err := db.Where("id = ?", "tenant-2").Take(&other).Error; err != nil {
		t.Fatalf("load tenant 2: %v", err)
	}
	if strings.TrimSpace(other.RetrievalConfig) != "{}" {
		t.Fatalf("tenant 2 retrieval config leaked: %q", other.RetrievalConfig)
	}
	otherView, err := service.Get(context.Background(), authz.Principal{SubjectID: "owner", TenantID: "tenant-2"})
	if err != nil {
		t.Fatalf("get tenant 2: %v", err)
	}
	if otherView.Retrieval.States["top_k"].Source != configschema.SourceDefault {
		t.Fatalf("tenant 2 top_k source = %+v", otherView.Retrieval.States["top_k"])
	}
}

func TestPutWritesAuditRow(t *testing.T) {
	db := openTenantConfigDB(t)
	service := NewService(db, allowOperator{}, testDeployment())
	if _, err := service.Put(context.Background(), authz.Principal{SubjectID: "owner", TenantID: "tenant-1", RequestID: "req-9"}, Input{
		Retrieval: rawValues(t, map[string]any{"top_k": 4}),
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	var audit models.AuditLog
	if err := db.Where("resource_type = ? AND resource_id = ?", "tenant_config", "tenant-1").Take(&audit).Error; err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if audit.Action != "update_tenant_config" || audit.RequestID != "req-9" || !strings.Contains(audit.Reason, "retrieval_after") {
		t.Fatalf("audit = %+v", audit)
	}
}

type stubQualityGate struct {
	err   error
	calls int
}

func (g *stubQualityGate) RequireRecentEval(context.Context, string, string) error {
	g.calls++
	return g.err
}

func TestPutQualityGateMatchesEffectiveRerankSemantics(t *testing.T) {
	t.Run("deployment rerank_enabled=true avoids false 409 and blocks clearing false override", func(t *testing.T) {
		db := openTenantConfigDB(t)
		cfg := testConfig()
		cfg.Retrieval.RerankEnabled = true
		deployment := Deployment{
			Retrieval: configschema.NewTier(config.RetrievalValues(cfg.Retrieval), map[string]bool{"rerank_enabled": true}),
			Chunking:  configschema.NewTier(config.ChunkingValues(cfg.Chunk), map[string]bool{}),
			Chunk: ChunkPolicy{
				Size: cfg.Chunk.Size, Overlap: cfg.Chunk.Overlap, MinSize: cfg.Chunk.MinSize, Markers: cfg.Chunk.Markers,
			},
		}
		service := NewService(db, allowOperator{}, deployment)
		gate := &stubQualityGate{err: apperror.ErrConflict}
		service.SetQualityGate(gate)
		principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

		// 1. Tenant initially has {} -> inherits rerank_enabled=true from deployment.
		//    Saving explicit rerank_enabled=true MUST NOT trigger false 409!
		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: rawValues(t, map[string]any{"rerank_enabled": true, "top_k": 6}),
		}); err != nil {
			t.Fatalf("Put with already-inherited deployment rerank_enabled=true failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("expected 0 quality gate calls when effective rerank was already true, got %d", gate.calls)
		}

		// 2. Disabling rerank on tenant (true -> false) is allowed without eval.
		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: rawValues(t, map[string]any{"rerank_enabled": false}),
		}); err != nil {
			t.Fatalf("Put disabling rerank failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("disabling rerank must not invoke quality gate, got %d calls", gate.calls)
		}

		// 3. Clearing tenant override to {} re-enables rerank via deployment inheritance (false -> true):
		//    MUST trigger quality gate and return ErrConflict!
		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: map[string]json.RawMessage{},
		}); !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("clearing tenant rerank_enabled=false under deployment true bypassed gate: got err=%v, want ErrConflict", err)
		}
		if gate.calls != 1 {
			t.Fatalf("expected 1 quality gate call when clearing false override re-enables rerank, got %d", gate.calls)
		}

		// Once eval passes, clearing {} succeeds and effective rerank returns to true.
		gate.err = nil
		view, err := service.Put(context.Background(), principal, Input{
			Retrieval: map[string]json.RawMessage{},
		})
		if err != nil {
			t.Fatalf("clearing tenant override with passing eval failed: %v", err)
		}
		if string(view.Retrieval.Effective["rerank_enabled"]) != "true" {
			t.Fatalf("effective rerank_enabled = %s, want true", view.Retrieval.Effective["rerank_enabled"])
		}
	})

	t.Run("deployment rerank_enabled=false blocks false->true and allows keeping true", func(t *testing.T) {
		db := openTenantConfigDB(t)
		service := NewService(db, allowOperator{}, testDeployment())
		gate := &stubQualityGate{err: apperror.ErrConflict}
		service.SetQualityGate(gate)
		principal := authz.Principal{SubjectID: "owner", TenantID: "tenant-1"}

		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: rawValues(t, map[string]any{"rerank_enabled": true}),
		}); !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("enabling rerank without eval = %v, want ErrConflict", err)
		}
		if gate.calls != 1 {
			t.Fatalf("gate calls = %d, want 1", gate.calls)
		}

		gate.err = nil
		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: rawValues(t, map[string]any{"rerank_enabled": true}),
		}); err != nil {
			t.Fatalf("enabling rerank with passing eval failed: %v", err)
		}

		// Subsequent tuning while rerank remains enabled must not require eval again.
		gate.err = apperror.ErrConflict
		gate.calls = 0
		if _, err := service.Put(context.Background(), principal, Input{
			Retrieval: rawValues(t, map[string]any{"rerank_enabled": true, "top_k": 5}),
		}); err != nil {
			t.Fatalf("keeping rerank enabled while tuning top_k failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("keeping rerank enabled must not invoke quality gate, got %d calls", gate.calls)
		}
	})
}
