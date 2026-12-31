package knowledgebase

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

func TestNewID(t *testing.T) {
	id, err := newID("kb")
	if err != nil {
		t.Fatalf("newID returned error: %v", err)
	}
	if !strings.HasPrefix(id, "kb-") || len(id) != len("kb-")+24 {
		t.Fatalf("unexpected knowledge base id %q", id)
	}
}

type stubTenantParamsResolver struct {
	override       string
	deploymentTier configschema.Tier
	err            error
}

func (r *stubTenantParamsResolver) TenantRetrievalOverride(context.Context, string) (string, error) {
	return r.override, r.err
}

func (r *stubTenantParamsResolver) DeploymentRetrievalTier() configschema.Tier {
	return r.deploymentTier
}

func TestRetrievalQualityGateMatchesEffectiveRerankSemantics(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	intPtr := func(v int) *int { return &v }

	t.Run("inherited true from tenant avoids false 409 and blocks clearing false override", func(t *testing.T) {
		db := openConfigurationTestDB(t)
		seedAuthorization(t, db)
		ctx := context.Background()
		service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "test-embedding", Dimension: 3})
		resolver := &stubTenantParamsResolver{override: `{"rerank_enabled":true}`}
		service.SetTenantParamsResolver(resolver)
		gate := &stubQualityGate{err: apperror.ErrConflict}
		service.SetQualityGate(gate)
		principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

		// 1. KB currently inherits rerank_enabled=true from tenant ({}).
		//    Saving explicit rerank_enabled=true via ReplaceRetrievalConfig or Update MUST NOT trigger 409!
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{
			RerankEnabled: boolPtr(true),
			TopK:          intPtr(6),
		}); err != nil {
			t.Fatalf("ReplaceRetrievalConfig with already-inherited rerank_enabled=true failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("expected 0 quality gate calls when effective rerank was already true, got %d", gate.calls)
		}
		// Reset KB back to {} and verify PATCH Update with rerank_enabled=true also skips gate.
		if err := db.Model(&models.KnowledgeBase{}).Where("id = ?", "kb-1").Update("retrieval_config", "{}").Error; err != nil {
			t.Fatalf("reset kb retrieval_config: %v", err)
		}
		if _, err := service.Update(ctx, principal, "kb-1", UpdateInput{
			RetrievalConfig: &retrieval.ParamsOverride{RerankEnabled: boolPtr(true)},
		}); err != nil {
			t.Fatalf("Update with already-inherited rerank_enabled=true failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("expected 0 quality gate calls on PATCH when effective rerank was already true, got %d", gate.calls)
		}

		// 2. Disabling rerank on KB (true -> false) is always allowed without eval.
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{
			RerankEnabled: boolPtr(false),
		}); err != nil {
			t.Fatalf("disabling rerank on KB must succeed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("disabling rerank must not invoke quality gate, got %d calls", gate.calls)
		}

		// 3. Clearing KB false override back to {} re-enables rerank via tenant inheritance (false -> true):
		//    MUST trigger quality gate and return ErrConflict without passing eval!
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{}); !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("clearing KB rerank_enabled=false under tenant true bypassed quality gate: got err=%v, want ErrConflict", err)
		}
		if gate.calls != 1 {
			t.Fatalf("expected 1 quality gate call when clearing false override re-enables rerank, got %d", gate.calls)
		}

		// Once eval passes, clearing {} succeeds.
		gate.err = nil
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{}); err != nil {
			t.Fatalf("clearing KB override with passing eval failed: %v", err)
		}
	})

	t.Run("inherited true from deployment tier avoids false 409 and blocks clearing false override", func(t *testing.T) {
		db := openConfigurationTestDB(t)
		seedAuthorization(t, db)
		ctx := context.Background()
		service := NewService(db, mustAuthorizer(t, db), EmbeddingBinding{Model: "test-embedding", Dimension: 3})
		resolver := &stubTenantParamsResolver{
			override:       `{}`,
			deploymentTier: configschema.NewTier(map[string]any{"rerank_enabled": true}, map[string]bool{"rerank_enabled": true}),
		}
		service.SetTenantParamsResolver(resolver)
		gate := &stubQualityGate{err: apperror.ErrConflict}
		service.SetQualityGate(gate)
		principal := authz.Principal{SubjectID: "editor", TenantID: "tenant-1"}

		// 1. Deployment default is rerank_enabled=true, tenant={}, KB={} -> already effectively true!
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{
			RerankEnabled: boolPtr(true),
		}); err != nil {
			t.Fatalf("ReplaceRetrievalConfig with deployment-inherited rerank_enabled=true failed: %v", err)
		}
		if gate.calls != 0 {
			t.Fatalf("expected 0 quality gate calls under deployment-inherited true, got %d", gate.calls)
		}

		// 2. Disable on KB (true -> false) -> allowed.
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{
			RerankEnabled: boolPtr(false),
		}); err != nil {
			t.Fatalf("disable rerank on KB: %v", err)
		}

		// 3. Clear KB override to {} (false -> true via deployment inheritance) -> blocked!
		if _, err := service.ReplaceRetrievalConfig(ctx, principal, "kb-1", retrieval.ParamsOverride{}); !errors.Is(err, apperror.ErrConflict) {
			t.Fatalf("clearing KB false override under deployment true bypassed gate: got err=%v, want ErrConflict", err)
		}
		if gate.calls != 1 {
			t.Fatalf("expected 1 quality gate call when clearing false override under deployment true, got %d", gate.calls)
		}
	})
}
