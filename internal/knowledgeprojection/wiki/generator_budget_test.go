package wiki

import (
	"context"
	"errors"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/evidence"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/prompts"
)

type trackingWikiGovernance struct {
	budgetErr error
	checked   []string
	recorded  []modelregistry.UsageRecordInput
	released  []string
}

func (g *trackingWikiGovernance) CheckBudget(_ context.Context, _, _, operation, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	g.checked = append(g.checked, operation+":"+requestID)
	if g.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, g.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (g *trackingWikiGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	g.recorded = append(g.recorded, input)
	return nil
}

func (g *trackingWikiGovernance) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	g.released = append(g.released, requestID)
}

func TestWikiGeneratorBudgetCheckRecordAndRelease(t *testing.T) {
	registry, err := prompts.Load("../../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	pkg := evidence.Package{
		ID: "pkg-1",
		Envelope: evidence.Envelope{
			TenantID: "tenant-1", KnowledgeBaseID: "kb-1",
			DocumentID: "doc-1", DocumentVersionID: "ver-1",
		},
		ContentHash: "h1", ACLVersion: 1,
		Chunks: []evidence.Chunk{
			{ID: "c1", ParentID: "p1", HeadingPath: "Intro", Content: "System architecture overview.", Ordinal: 1},
		},
	}

	// 1. Success checks budget and records usage with operation="wiki_generation".
	gov := &trackingWikiGovernance{}
	chatter := &fakeChatter{text: "Generated wiki summary."}
	gen, err := NewGenerator(chatter, registry)
	if err != nil {
		t.Fatalf("NewGenerator: %v", err)
	}
	gen.SetGovernance(gov)
	if _, _, err := gen.Generate(context.Background(), "KB", []evidence.Package{pkg}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	// 1 document block + 1 overview block = 2 LLM calls.
	if len(gov.checked) != 2 || len(gov.recorded) != 2 || len(gov.released) != 0 {
		t.Fatalf("unexpected governance counts: checked=%d recorded=%d released=%d", len(gov.checked), len(gov.recorded), len(gov.released))
	}
	for _, rec := range gov.recorded {
		if rec.Operation != "wiki_generation" || rec.TenantID != "tenant-1" || rec.KnowledgeBaseID != "kb-1" || rec.PromptTokens <= 0 || rec.RequestID == "" {
			t.Fatalf("unexpected wiki usage record: %+v", rec)
		}
	}

	// 2. Budget exceeded blocks before calling chatter.
	blockedGov := &trackingWikiGovernance{budgetErr: apperror.ErrQuotaExceeded}
	blockedChatter := &fakeChatter{text: "should not run"}
	blockedGen, _ := NewGenerator(blockedChatter, registry)
	blockedGen.SetGovernance(blockedGov)
	if _, _, err := blockedGen.Generate(context.Background(), "KB", []evidence.Package{pkg}); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if len(blockedChatter.requests) != 0 {
		t.Fatalf("chatter must not run when budget exceeded, got %d calls", len(blockedChatter.requests))
	}

	// 3. Chatter failure releases budget reservation cleanly.
	failGov := &trackingWikiGovernance{}
	failChatter := &fakeChatter{err: errors.New("upstream 502")}
	failGen, _ := NewGenerator(failChatter, registry)
	failGen.SetGovernance(failGov)
	if _, _, err := failGen.Generate(context.Background(), "KB", []evidence.Package{pkg}); err == nil {
		t.Fatal("expected chatter error")
	}
	if len(failGov.checked) != 1 || len(failGov.released) != 1 || len(failGov.recorded) != 0 {
		t.Fatalf("expected 1 release on error: checked=%v released=%v recorded=%v", failGov.checked, failGov.released, failGov.recorded)
	}
}
