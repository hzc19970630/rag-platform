package conversation

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/llm"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

type recordingChatter struct {
	request model.ChatRequest
	output  string
	err     error
}

func (r *recordingChatter) Complete(_ context.Context, request model.ChatRequest) (model.ChatResponse, error) {
	r.request = request
	return model.ChatResponse{Text: r.output}, r.err
}

func (r *recordingChatter) Name() string { return "remote-test" }

func loadRewritePrompts(t *testing.T) *prompts.Registry {
	t.Helper()
	registry, err := prompts.Load(filepath.Join("..", "..", "config", "prompt_templates"))
	if err != nil {
		t.Fatalf("load prompt templates: %v", err)
	}
	return registry
}

func TestQueryRewriterSendsHistoryAndReturnsStandaloneQuery(t *testing.T) {
	chatter := &recordingChatter{output: "second point details\n"}
	rewriter := NewQueryRewriter(chatter, loadRewritePrompts(t), time.Second, nil)
	history := []retrieval.HistoryTurn{
		{Role: MessageRoleUser, Content: "first question"},
		{Role: MessageRoleAssistant, Content: "first answer"},
	}
	got, err := rewriter.Rewrite(context.Background(), "and the second one?", history)
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if got != "second point details" {
		t.Fatalf("rewritten query = %q", got)
	}
	if len(chatter.request.History) != 2 {
		t.Fatalf("history turns = %d, want 2", len(chatter.request.History))
	}
	if chatter.request.History[0].Role != MessageRoleUser || chatter.request.History[1].Role != MessageRoleAssistant {
		t.Fatalf("history roles = %+v", chatter.request.History)
	}
	if chatter.request.MaxTokens != 128 {
		t.Fatalf("rewrite max tokens = %d", chatter.request.MaxTokens)
	}
}

func TestQueryRewriterFallsBackOnError(t *testing.T) {
	chatter := &recordingChatter{err: errors.New("provider down")}
	rewriter := NewQueryRewriter(chatter, loadRewritePrompts(t), time.Second, nil)
	got, err := rewriter.Rewrite(context.Background(), "original", []retrieval.HistoryTurn{{Role: MessageRoleUser, Content: "prior"}})
	if err == nil {
		t.Fatalf("expected the provider error")
	}
	if got != "original" {
		t.Fatalf("fallback query = %q", got)
	}
}

func TestQueryRewriterSkipsLocalAdapter(t *testing.T) {
	rewriter := NewQueryRewriter(llm.NewLocalChatter(), loadRewritePrompts(t), time.Second, nil)
	got, err := rewriter.Rewrite(context.Background(), "original", []retrieval.HistoryTurn{{Role: MessageRoleUser, Content: "prior"}})
	if err != nil || got != "original" {
		t.Fatalf("local rewrite = %q, %v", got, err)
	}
}

func TestCleanRewrite(t *testing.T) {
	cases := map[string]string{
		"  \"standalone\"\n": "standalone",
		"'second point'":     "second point",
		"one\nignore this":   "one",
		"  ":                 "",
	}
	for input, want := range cases {
		if got := cleanRewrite(input); got != want {
			t.Fatalf("cleanRewrite(%q) = %q, want %q", input, got, want)
		}
	}
}

type trackingRewriteGovernance struct {
	budgetErr error
	checked   []string
	recorded  []modelregistry.UsageRecordInput
	released  []string
}

func (g *trackingRewriteGovernance) CheckBudget(_ context.Context, _, _, operation, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	g.checked = append(g.checked, operation+":"+requestID)
	if g.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, g.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (g *trackingRewriteGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	g.recorded = append(g.recorded, input)
	return nil
}

func (g *trackingRewriteGovernance) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	g.released = append(g.released, requestID)
}

func TestQueryRewriterScopedBudgetEnforcementAndRelease(t *testing.T) {
	history := []retrieval.HistoryTurn{{Role: MessageRoleUser, Content: "first question"}}

	// 1. Success records usage under operation="query_rewrite" with scoped reqID.
	gov := &trackingRewriteGovernance{}
	chatter := &recordingChatter{output: "standalone follow-up"}
	rewriter := NewQueryRewriter(chatter, loadRewritePrompts(t), time.Second, nil)
	rewriter.SetGovernance(gov)
	got, err := rewriter.RewriteScoped(context.Background(), "tenant-1", "kb-1", "req-1", "user-1", "and more?", history)
	if err != nil || got != "standalone follow-up" {
		t.Fatalf("RewriteScoped = (%q, %v)", got, err)
	}
	if len(gov.checked) != 1 || gov.checked[0] != "query_rewrite:req-1:rewrite" {
		t.Fatalf("unexpected checked: %v", gov.checked)
	}
	if len(gov.recorded) != 1 || gov.recorded[0].Operation != "query_rewrite" || gov.recorded[0].PromptTokens <= 0 || gov.recorded[0].RequestID != "req-1:rewrite" {
		t.Fatalf("unexpected recorded: %+v", gov.recorded)
	}
	if len(gov.released) != 0 {
		t.Fatalf("unexpected releases on success: %v", gov.released)
	}

	// 2. Budget exceeded returns ErrQuotaExceeded + original query without calling chatter.
	blockedGov := &trackingRewriteGovernance{budgetErr: apperror.ErrQuotaExceeded}
	blockedChatter := &recordingChatter{output: "never"}
	blockedRewriter := NewQueryRewriter(blockedChatter, loadRewritePrompts(t), time.Second, nil)
	blockedRewriter.SetGovernance(blockedGov)
	got, err = blockedRewriter.RewriteScoped(context.Background(), "tenant-1", "kb-1", "req-2", "user-1", "raw question", history)
	if !errors.Is(err, apperror.ErrQuotaExceeded) || got != "raw question" {
		t.Fatalf("expected ErrQuotaExceeded + raw query, got (%q, %v)", got, err)
	}
	if blockedChatter.request.Query != "" {
		t.Fatalf("chatter must not be invoked when budget exceeded")
	}

	// 3. Provider failure releases reservation cleanly.
	failGov := &trackingRewriteGovernance{}
	failRewriter := NewQueryRewriter(&recordingChatter{err: errors.New("503")}, loadRewritePrompts(t), time.Second, nil)
	failRewriter.SetGovernance(failGov)
	if _, err := failRewriter.RewriteScoped(context.Background(), "tenant-1", "kb-1", "req-3", "user-1", "raw", history); err == nil {
		t.Fatal("expected provider error")
	}
	if len(failGov.released) != 1 || failGov.released[0] != "req-3:rewrite" {
		t.Fatalf("expected reservation released on provider error: %v", failGov.released)
	}
}
