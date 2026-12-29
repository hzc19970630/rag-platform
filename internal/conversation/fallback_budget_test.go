package conversation

import (
	"context"
	"errors"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

type scriptedModelChatter struct {
	calls  []string
	handle func(ctx context.Context, req model.ChatRequest, attempt int) (model.ChatResponse, error)
}

func (c *scriptedModelChatter) Name() string { return "primary-chat" }

func (c *scriptedModelChatter) SupportsToolCalls(context.Context, string) bool { return true }

func (c *scriptedModelChatter) Complete(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	c.calls = append(c.calls, req.Model)
	return c.handle(ctx, req, len(c.calls))
}

type fakeGovernanceResolver struct {
	plan           modelregistry.ChatRoutePlan
	budgetErr      error
	fallbackAudits []string
	suppressed     []string
	recordedUsage  []modelregistry.UsageRecordInput
}

func (f *fakeGovernanceResolver) ChatModel(context.Context, string, string) (string, error) {
	if len(f.plan.Candidates) > 0 {
		return f.plan.Candidates[0], nil
	}
	return f.plan.Primary, nil
}

func (f *fakeGovernanceResolver) ResolveChatChain(context.Context, string, string) (modelregistry.ChatRoutePlan, error) {
	return f.plan, nil
}

func (f *fakeGovernanceResolver) RecordFallbackAudit(_ context.Context, _, _, capName, from, to, reason, _, _ string) {
	f.fallbackAudits = append(f.fallbackAudits, capName+":"+from+"->"+to+":"+reason)
}

func (f *fakeGovernanceResolver) RecordFallbackSuppressed(capName, reason string) {
	f.suppressed = append(f.suppressed, capName+":"+reason)
}

func (f *fakeGovernanceResolver) CheckBudget(context.Context, string, string, string, string, string) (modelregistry.BudgetCheckResult, error) {
	if f.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, f.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK}, nil
}

func (f *fakeGovernanceResolver) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	f.recordedUsage = append(f.recordedUsage, input)
	return nil
}

type staticToolRuntime struct {
	reg *agenttools.Registry
}

func (r staticToolRuntime) Enabled(context.Context, authz.AuthorizationScope, string) bool {
	return true
}
func (r staticToolRuntime) Registry() *agenttools.Registry { return r.reg }

func TestCompleteWithFallbackSwitchesOn429And503AndRecordsUsageAndAudit(t *testing.T) {
	chatter := &scriptedModelChatter{
		handle: func(_ context.Context, req model.ChatRequest, _ int) (model.ChatResponse, error) {
			switch req.Model {
			case "chat-primary":
				return model.ChatResponse{}, resilience.ProviderStatusError(429, "rate limited")
			case "chat-backup-1":
				return model.ChatResponse{}, resilience.ProviderStatusError(503, "upstream unavailable")
			case "chat-backup-2":
				return model.ChatResponse{Text: "Backed up answer [1]", Model: "chat-backup-2", PromptTokens: 30, CompletionTokens: 15}, nil
			default:
				return model.ChatResponse{}, errors.New("unexpected model")
			}
		},
	}
	gov := &fakeGovernanceResolver{
		plan: modelregistry.ChatRoutePlan{
			Primary:    "chat-primary",
			Candidates: []string{"chat-primary", "chat-backup-1", "chat-backup-2"},
		},
	}
	svc := NewService(Options{Chat: chatter, Models: gov})
	guard := &turnOutputGuard{}

	resp, used, err := svc.completeWithFallback(context.Background(), chatCallContext{
		parentCtx:       context.Background(),
		principal:       authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
		knowledgeBaseID: "kb-1",
		requestID:       "req-1",
		primaryModel:    "chat-primary",
		candidates:      []string{"chat-primary", "chat-backup-1", "chat-backup-2"},
		guard:           guard,
	}, model.ChatRequest{Query: "hi"})
	if err != nil {
		t.Fatalf("completeWithFallback failed: %v", err)
	}
	if used != "chat-backup-2" || resp.Model != "chat-backup-2" {
		t.Fatalf("used=%q model=%q, want chat-backup-2", used, resp.Model)
	}
	if len(gov.fallbackAudits) != 2 ||
		gov.fallbackAudits[0] != "chat:chat-primary->chat-backup-1:http_429" ||
		gov.fallbackAudits[1] != "chat:chat-backup-1->chat-backup-2:http_503" {
		t.Fatalf("unexpected fallback audits: %v", gov.fallbackAudits)
	}
	if len(gov.recordedUsage) != 1 || gov.recordedUsage[0].Model != "chat-backup-2" || !gov.recordedUsage[0].FallbackUsed || gov.recordedUsage[0].PromptTokens != 30 {
		t.Fatalf("unexpected usage recorded: %+v", gov.recordedUsage)
	}
}

func TestCompleteWithFallbackDoesNotSwitchOn400OrClientCancel(t *testing.T) {
	chatter := &scriptedModelChatter{
		handle: func(_ context.Context, req model.ChatRequest, _ int) (model.ChatResponse, error) {
			return model.ChatResponse{}, resilience.ProviderStatusError(400, "invalid prompt")
		},
	}
	gov := &fakeGovernanceResolver{}
	svc := NewService(Options{Chat: chatter, Models: gov})

	_, _, err := svc.completeWithFallback(context.Background(), chatCallContext{
		parentCtx:  context.Background(),
		candidates: []string{"chat-primary", "chat-backup"},
		guard:      &turnOutputGuard{},
	}, model.ChatRequest{Query: "bad"})
	if err == nil {
		t.Fatal("expected 400 error")
	}
	if len(chatter.calls) != 1 || chatter.calls[0] != "chat-primary" {
		t.Fatalf("400 must not trigger fallback, calls=%v", chatter.calls)
	}
	if len(gov.fallbackAudits) != 0 {
		t.Fatalf("expected zero fallback audits on 400, got %v", gov.fallbackAudits)
	}
}

func TestHardGuardForbidsFallbackAfterContentBytesEmitted(t *testing.T) {
	chatter := &scriptedModelChatter{
		handle: func(ctx context.Context, req model.ChatRequest, _ int) (model.ChatResponse, error) {
			// Simulate emitting partial answer bytes to SSE before upstream 503 drops the stream.
			markOutputBytesEmitted(ctx)
			return model.ChatResponse{}, resilience.ProviderStatusError(503, "stream broken mid-answer")
		},
	}
	gov := &fakeGovernanceResolver{}
	svc := NewService(Options{Chat: chatter, Models: gov})
	guard := &turnOutputGuard{}

	_, _, err := svc.completeWithFallback(context.Background(), chatCallContext{
		parentCtx:  context.Background(),
		candidates: []string{"chat-primary", "chat-backup"},
		guard:      guard,
	}, model.ChatRequest{Query: "stream"})
	if err == nil {
		t.Fatal("expected error after partial content emitted")
	}
	if len(chatter.calls) != 1 || chatter.calls[0] != "chat-primary" {
		t.Fatalf("post-content-bytes failure must NEVER call backup model, calls=%v", chatter.calls)
	}
	if len(gov.suppressed) != 1 || gov.suppressed[0] != "chat:post_content_bytes" {
		t.Fatalf("expected suppressed counter for post_content_bytes, got %v", gov.suppressed)
	}
}

func TestHardGuardForbidsFallbackAfterToolCallEventEmitted(t *testing.T) {
	promptRegistry, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	toolReg := toolRegistry(t)

	chatter := &scriptedModelChatter{
		handle: func(_ context.Context, req model.ChatRequest, attempt int) (model.ChatResponse, error) {
			if attempt == 1 {
				// Round 0 emits a tool call on primary model.
				return model.ChatResponse{
					Model: "chat-primary",
					ToolCalls: []model.ToolCall{
						{ID: "call-1", Name: "table_query", Arguments: `{"question":"sum"}`},
					},
					PromptTokens:     20,
					CompletionTokens: 5,
				}, nil
			}
			// Round 1 fails with HTTP 429 AFTER EventToolCall was already emitted!
			return model.ChatResponse{}, resilience.ProviderStatusError(429, "rate limited on round 1")
		},
	}
	gov := &fakeGovernanceResolver{}
	svc := NewService(Options{
		Chat:          chatter,
		Models:        gov,
		Prompts:       promptRegistry,
		ToolRuntime:   staticToolRuntime{reg: toolReg},
		ToolMaxRounds: 2,
		ToolMaxCalls:  4,
	})
	guard := &turnOutputGuard{}
	var emitted []string
	emitEvent := func(eventType string, data map[string]any) error {
		guard.markEvent(eventType, data)
		emitted = append(emitted, eventType)
		return nil
	}

	evidence := retrieval.EvidenceSet{
		Items: []retrieval.Candidate{{ChunkID: "c1", Content: "sales table"}},
	}
	registry := NewRegistry(evidence)
	_, _, err = svc.generateWithToolsCall(
		context.Background(), "how many rows", registry, evidence, nil, "chat-primary",
		authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
		authz.AuthorizationScope{TenantID: "tenant-a", KnowledgeBaseIDs: []string{"kb-1"}},
		"kb-1", emitEvent,
		chatCallContext{
			parentCtx:       context.Background(),
			principal:       authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
			knowledgeBaseID: "kb-1",
			requestID:       "req-tool",
			primaryModel:    "chat-primary",
			candidates:      []string{"chat-primary", "chat-backup"},
			guard:           guard,
		},
	)
	if err == nil {
		t.Fatal("expected round 1 error to abort instead of switching models")
	}
	if len(chatter.calls) != 2 || chatter.calls[0] != "chat-primary" || chatter.calls[1] != "chat-primary" {
		t.Fatalf("post-tool-call failure MUST NOT invoke chat-backup, calls=%v", chatter.calls)
	}
	if len(gov.suppressed) != 1 || gov.suppressed[0] != "chat:post_tool_call" {
		t.Fatalf("expected suppressed post_tool_call metric, got %v", gov.suppressed)
	}
	if len(emitted) == 0 || emitted[0] != EventToolCall {
		t.Fatalf("expected EventToolCall to be emitted before round 1 failure, emitted=%v", emitted)
	}
}

func TestCheckModelBudgetBlocksOnHardCap(t *testing.T) {
	gov := &fakeGovernanceResolver{budgetErr: apperror.ErrQuotaExceeded}
	svc := NewService(Options{Models: gov})
	if err := svc.checkModelBudget(context.Background(), authz.Principal{TenantID: "tenant-a", SubjectID: "u1"}, "kb-1", "req-1"); !errors.Is(err, apperror.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
}
