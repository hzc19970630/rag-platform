package relation

import (
	"context"
	"errors"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
)

type trackingRelationGovernance struct {
	budgetErr error
	checked   []string
	recorded  []modelregistry.UsageRecordInput
	released  []string
}

func (g *trackingRelationGovernance) CheckBudget(_ context.Context, _, _, operation, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	g.checked = append(g.checked, operation+":"+requestID)
	if g.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, g.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (g *trackingRelationGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	g.recorded = append(g.recorded, input)
	return nil
}

func (g *trackingRelationGovernance) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	g.released = append(g.released, requestID)
}

func TestRelationExtractorBudgetCheckRecordAndRelease(t *testing.T) {
	pkg := evidence.Package{
		ID: "pkg-1",
		Envelope: evidence.Envelope{
			TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
			DocumentID: "doc-1", DocumentVersionID: "ver-1",
		},
		ContentHash: "h1", ACLVersion: 1,
		Chunks: []evidence.Chunk{
			{ID: "chunk-1", ParentID: "p1", Content: "Alice works at Acme Corp.", Ordinal: 1},
		},
	}

	// 1. Success checks budget and records usage with operation="relation_extraction".
	gov := &trackingRelationGovernance{}
	okChatter := &fakeChatter{
		name: "gpt-4o",
		text: `{"entities":[{"name":"Alice","sourceChunkIds":["chunk-1"]}],"relations":[]}`,
	}
	ext := newTestExtractor(t, okChatter)
	ext.SetGovernance(gov)
	if _, err := ext.ExtractPackage(context.Background(), pkg); err != nil {
		t.Fatalf("ExtractPackage: %v", err)
	}
	if len(gov.checked) != 1 || len(gov.recorded) != 1 || len(gov.released) != 0 {
		t.Fatalf("unexpected governance counts: checked=%d recorded=%d released=%d", len(gov.checked), len(gov.recorded), len(gov.released))
	}
	rec := gov.recorded[0]
	if rec.Operation != "relation_extraction" || rec.TenantID != "tenant-1" || rec.KnowledgeBaseID != "kb-1" || rec.Model != "gpt-4o" || rec.PromptTokens <= 0 || rec.RequestID == "" {
		t.Fatalf("unexpected relation usage record: %+v", rec)
	}

	// 2. Malformed LLM JSON STILL records usage (tokens were spent) without releasing twice.
	badJSONGov := &trackingRelationGovernance{}
	badJSONExt := newTestExtractor(t, &fakeChatter{name: "gpt-4o", text: "not valid json"})
	badJSONExt.SetGovernance(badJSONGov)
	if _, err := badJSONExt.ExtractPackage(context.Background(), pkg); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if len(badJSONGov.recorded) != 1 || len(badJSONGov.released) != 0 {
		t.Fatalf("malformed LLM reply must still record spent tokens: recorded=%d released=%d", len(badJSONGov.recorded), len(badJSONGov.released))
	}

	// 3. Budget exceeded blocks before calling chatter.
	blockedGov := &trackingRelationGovernance{budgetErr: apperror.ErrQuotaExceeded}
	blockedChatter := &fakeChatter{name: "gpt-4o", text: `{}`}
	blockedExt := newTestExtractor(t, blockedChatter)
	blockedExt.SetGovernance(blockedGov)
	if _, err := blockedExt.ExtractPackage(context.Background(), pkg); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if blockedChatter.calls != 0 {
		t.Fatalf("chatter must not run when budget exceeded, got %d calls", blockedChatter.calls)
	}

	// 4. Chatter error releases reservation cleanly.
	failGov := &trackingRelationGovernance{}
	failExt := newTestExtractor(t, &fakeChatter{name: "gpt-4o", err: errors.New("timeout")})
	failExt.SetGovernance(failGov)
	if _, err := failExt.ExtractPackage(context.Background(), pkg); err == nil {
		t.Fatal("expected chatter error")
	}
	if len(failGov.checked) != 1 || len(failGov.released) != 1 || len(failGov.recorded) != 0 {
		t.Fatalf("expected 1 release on error: checked=%v released=%v recorded=%v", failGov.checked, failGov.released, failGov.recorded)
	}
}
