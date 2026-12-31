package conversation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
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

type budgetCheckCall struct {
	TenantID        string
	KnowledgeBaseID string
	Operation       string
	RequestID       string
	ActorID         string
}

type fakeGovernanceResolver struct {
	plan           modelregistry.ChatRoutePlan
	budgetErr      error
	checkBudgetFn  func(callNum int, call budgetCheckCall) (modelregistry.BudgetCheckResult, error)
	budgetChecks   []budgetCheckCall
	releasedReqs   []string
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

func (f *fakeGovernanceResolver) CheckBudget(_ context.Context, tenantID, kbID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error) {
	call := budgetCheckCall{
		TenantID:        tenantID,
		KnowledgeBaseID: kbID,
		Operation:       operation,
		RequestID:       requestID,
		ActorID:         actorID,
	}
	f.budgetChecks = append(f.budgetChecks, call)
	if f.checkBudgetFn != nil {
		return f.checkBudgetFn(len(f.budgetChecks), call)
	}
	if f.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, f.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: requestID}, nil
}

func (f *fakeGovernanceResolver) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	f.recordedUsage = append(f.recordedUsage, input)
	return nil
}

func (f *fakeGovernanceResolver) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	f.releasedReqs = append(f.releasedReqs, requestID)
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

type scriptedStreamingChatter struct {
	completeCalls []string
	streamCalls   []string
	onComplete    func(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error)
	onStream      func(ctx context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error)
}

func (c *scriptedStreamingChatter) Name() string { return "primary-stream" }

func (c *scriptedStreamingChatter) SupportsToolCalls(context.Context, string) bool { return true }

func (c *scriptedStreamingChatter) Complete(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	c.completeCalls = append(c.completeCalls, req.Model)
	if c.onComplete != nil {
		return c.onComplete(ctx, req)
	}
	return model.ChatResponse{Text: "complete:" + req.Model, Model: req.Model}, nil
}

func (c *scriptedStreamingChatter) StreamComplete(ctx context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	c.streamCalls = append(c.streamCalls, req.Model)
	return c.onStream(ctx, req, onDelta)
}

func TestCompleteWithFallbackStreamFailoverAndPostDeltaGuard(t *testing.T) {
	t.Run("switches to backup before first delta and records usage and audit", func(t *testing.T) {
		chatter := &scriptedStreamingChatter{
			onStream: func(_ context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
				if req.Model == "chat-primary" {
					// Empty delta must not trip the output guard.
					if err := onDelta(""); err != nil {
						return model.ChatResponse{}, err
					}
					return model.ChatResponse{}, resilience.ProviderStatusError(429, "rate limited")
				}
				for _, chunk := range []string{"Backup ", "stream [1]."} {
					if err := onDelta(chunk); err != nil {
						return model.ChatResponse{}, err
					}
				}
				return model.ChatResponse{Text: "Backup stream [1].", Model: "chat-backup", PromptTokens: 18, CompletionTokens: 9}, nil
			},
		}
		gov := &fakeGovernanceResolver{}
		svc := NewService(Options{Chat: chatter, Models: gov})
		guard := &turnOutputGuard{}

		var gotDeltas []string
		resp, used, err := svc.completeWithFallbackStream(context.Background(), chatCallContext{
			parentCtx:       context.Background(),
			principal:       authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
			knowledgeBaseID: "kb-1",
			requestID:       "req-stream-fb",
			primaryModel:    "chat-primary",
			candidates:      []string{"chat-primary", "chat-backup"},
			guard:           guard,
		}, model.ChatRequest{Query: "hello"}, func(delta string) error {
			gotDeltas = append(gotDeltas, delta)
			return nil
		})
		if err != nil {
			t.Fatalf("completeWithFallbackStream failed: %v", err)
		}
		if used != "chat-backup" || resp.Text != "Backup stream [1]." {
			t.Fatalf("unexpected response: used=%q resp=%+v", used, resp)
		}
		if len(gotDeltas) != 2 || gotDeltas[0] != "Backup " || gotDeltas[1] != "stream [1]." {
			t.Fatalf("unexpected deltas: %#v", gotDeltas)
		}
		if len(gov.fallbackAudits) != 1 || gov.fallbackAudits[0] != "chat:chat-primary->chat-backup:http_429" {
			t.Fatalf("unexpected fallback audits: %v", gov.fallbackAudits)
		}
		if len(gov.recordedUsage) != 1 || gov.recordedUsage[0].Model != "chat-backup" || !gov.recordedUsage[0].FallbackUsed || gov.recordedUsage[0].PromptTokens != 18 {
			t.Fatalf("unexpected usage recorded: %+v", gov.recordedUsage)
		}
	})

	t.Run("suppresses failover immediately after first non-empty delta is emitted", func(t *testing.T) {
		chatter := &scriptedStreamingChatter{
			onStream: func(_ context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
				if err := onDelta("Partial "); err != nil {
					return model.ChatResponse{}, err
				}
				return model.ChatResponse{}, resilience.ProviderStatusError(503, "stream dropped mid-answer")
			},
		}
		gov := &fakeGovernanceResolver{}
		svc := NewService(Options{Chat: chatter, Models: gov})
		guard := &turnOutputGuard{}

		var gotDeltas []string
		_, _, err := svc.completeWithFallbackStream(context.Background(), chatCallContext{
			parentCtx:       context.Background(),
			principal:       authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
			knowledgeBaseID: "kb-1",
			requestID:       "req-stream-suppress",
			primaryModel:    "chat-primary",
			candidates:      []string{"chat-primary", "chat-backup"},
			guard:           guard,
		}, model.ChatRequest{Query: "hello"}, func(delta string) error {
			gotDeltas = append(gotDeltas, delta)
			return nil
		})
		if err == nil {
			t.Fatal("expected error after mid-stream failure")
		}
		if len(gotDeltas) != 1 || gotDeltas[0] != "Partial " {
			t.Fatalf("expected first delta to be delivered, got %#v", gotDeltas)
		}
		if len(chatter.streamCalls) != 1 || chatter.streamCalls[0] != "chat-primary" {
			t.Fatalf("mid-stream failure MUST NOT switch to backup, calls=%v", chatter.streamCalls)
		}
		if len(gov.suppressed) != 1 || gov.suppressed[0] != "chat:post_content_bytes" {
			t.Fatalf("expected post_content_bytes suppression, got %v", gov.suppressed)
		}
	})

	t.Run("uses Complete instead of StreamComplete when tools are requested", func(t *testing.T) {
		chatter := &scriptedStreamingChatter{
			onStream: func(_ context.Context, _ model.ChatRequest, _ func(string) error) (model.ChatResponse, error) {
				t.Fatal("StreamComplete must not be called when Tools are present")
				return model.ChatResponse{}, nil
			},
		}
		svc := NewService(Options{Chat: chatter})
		resp, _, err := svc.completeWithFallbackStream(context.Background(), chatCallContext{
			parentCtx:  context.Background(),
			candidates: []string{"chat-primary"},
			guard:      &turnOutputGuard{},
		}, model.ChatRequest{
			Query: "sum rows",
			Tools: []model.ToolSpec{{Name: "table_query"}},
		}, func(string) error {
			t.Fatal("onDelta must not be called when Tools are present")
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Text != "complete:chat-primary" || len(chatter.completeCalls) != 1 || len(chatter.streamCalls) != 0 {
			t.Fatalf("expected Complete for tool request, got resp=%+v complete=%v stream=%v", resp, chatter.completeCalls, chatter.streamCalls)
		}
	})
}

func TestMultiTurnToolsKeepReservationAndEnforceBudgetAcrossRounds(t *testing.T) {
	promptRegistry, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	toolReg := toolRegistry(t)
	principal := authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"}
	scope := authz.AuthorizationScope{TenantID: "tenant-a", KnowledgeBaseIDs: []string{"kb-1"}}

	t.Run("enforces budget before round 1 and sets KeepReservation on intermediate usage", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, attempt int) (model.ChatResponse, error) {
				if attempt == 1 {
					return model.ChatResponse{
						Model:            "chat-primary",
						ToolCalls:        []model.ToolCall{{ID: "call-1", Name: "table_query", Arguments: `{"question":"sum"}`}},
						PromptTokens:     100,
						CompletionTokens: 25,
					}, nil
				}
				t.Fatalf("round 1 LLM call should have been blocked by budget check (attempt=%d)", attempt)
				return model.ChatResponse{}, nil
			},
		}
		gov := &fakeGovernanceResolver{
			budgetErr: apperror.ErrQuotaExceeded,
		}
		svc := NewService(Options{
			Chat:          chatter,
			Models:        gov,
			Prompts:       promptRegistry,
			ToolRuntime:   staticToolRuntime{reg: toolReg},
			ToolMaxRounds: 2,
			ToolMaxCalls:  4,
		})
		evidence := retrieval.EvidenceSet{Items: []retrieval.Candidate{{ChunkID: "c1", DocumentID: "doc-1", KnowledgeBaseID: "kb-1", Content: "sales table"}}}
		registry := NewRegistry(evidence)
		_, _, err := svc.generateWithToolsCall(
			context.Background(), "how many rows", registry, evidence, nil, "chat-primary",
			principal, scope, "kb-1", func(string, map[string]any) error { return nil },
			chatCallContext{
				parentCtx:       context.Background(),
				principal:       principal,
				knowledgeBaseID: "kb-1",
				requestID:       "req-mt-r1",
				primaryModel:    "chat-primary",
				candidates:      []string{"chat-primary"},
				guard:           &turnOutputGuard{},
			},
		)
		if !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("expected ErrQuotaExceeded on round 1 budget check, got %v", err)
		}
		if len(chatter.calls) != 1 {
			t.Fatalf("LLM calls = %d, want 1 (blocked before round 1)", len(chatter.calls))
		}
		if len(gov.budgetChecks) != 1 || gov.budgetChecks[0].RequestID != "req-mt-r1" {
			t.Fatalf("expected round 1 CheckBudget with requestID=req-mt-r1, got %+v", gov.budgetChecks)
		}
		if len(gov.recordedUsage) != 1 || !gov.recordedUsage[0].KeepReservation {
			t.Fatalf("round 0 RecordUsage must keep reservation, got %+v", gov.recordedUsage)
		}
		if len(gov.releasedReqs) != 0 {
			t.Fatalf("fallback must not release reservation prematurely when keepReservation=true, released=%v", gov.releasedReqs)
		}
	})

	t.Run("enforces budget before final no-tools synthesis and preserves reservation on failure", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, attempt int) (model.ChatResponse, error) {
				if attempt <= 2 {
					return model.ChatResponse{
						Model:            "chat-primary",
						ToolCalls:        []model.ToolCall{{ID: "call-" + string(rune('0'+attempt)), Name: "table_query", Arguments: `{"question":"sum"}`}},
						PromptTokens:     50,
						CompletionTokens: 10,
					}, nil
				}
				t.Fatalf("final synthesis LLM call should have been blocked by budget check (attempt=%d)", attempt)
				return model.ChatResponse{}, nil
			},
		}
		gov := &fakeGovernanceResolver{
			checkBudgetFn: func(callNum int, call budgetCheckCall) (modelregistry.BudgetCheckResult, error) {
				// callNum 1 = before round 1 (allow); callNum 2 = before final no-tools synthesis (deny).
				if callNum == 1 {
					return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: call.RequestID}, nil
				}
				return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, apperror.ErrQuotaExceeded
			},
		}
		svc := NewService(Options{
			Chat:          chatter,
			Models:        gov,
			Prompts:       promptRegistry,
			ToolRuntime:   staticToolRuntime{reg: toolReg},
			ToolMaxRounds: 2,
			ToolMaxCalls:  4,
		})
		evidence := retrieval.EvidenceSet{Items: []retrieval.Candidate{{ChunkID: "c1", DocumentID: "doc-1", KnowledgeBaseID: "kb-1", Content: "sales table"}}}
		registry := NewRegistry(evidence)
		_, _, err := svc.generateWithToolsCall(
			context.Background(), "how many rows", registry, evidence, nil, "chat-primary",
			principal, scope, "kb-1", func(string, map[string]any) error { return nil },
			chatCallContext{
				parentCtx:       context.Background(),
				principal:       principal,
				knowledgeBaseID: "kb-1",
				requestID:       "req-mt-final",
				primaryModel:    "chat-primary",
				candidates:      []string{"chat-primary"},
				guard:           &turnOutputGuard{},
			},
		)
		if !errors.Is(err, apperror.ErrQuotaExceeded) {
			t.Fatalf("expected ErrQuotaExceeded before final synthesis, got %v", err)
		}
		if len(chatter.calls) != 2 {
			t.Fatalf("LLM calls = %d, want 2", len(chatter.calls))
		}
		if len(gov.budgetChecks) != 2 {
			t.Fatalf("expected 2 CheckBudget calls (round 1 + final synthesis), got %d", len(gov.budgetChecks))
		}
		for idx, rec := range gov.recordedUsage {
			if !rec.KeepReservation {
				t.Fatalf("usage[%d] must have KeepReservation=true: %+v", idx, rec)
			}
		}
	})

	t.Run("retryWithCitations checks budget and skips retry when exceeded", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, attempt int) (model.ChatResponse, error) {
				switch attempt {
				case 1:
					// Round 0 triggers a tool call so toolEvidence becomes true.
					return model.ChatResponse{
						Model:            "chat-primary",
						ToolCalls:        []model.ToolCall{{ID: "call-retry", Name: "table_query", Arguments: `{"question":"sum"}`}},
						PromptTokens:     30,
						CompletionTokens: 10,
					}, nil
				case 2:
					// Round 1 returns uncited text, which would normally trigger retryWithCitations.
					return model.ChatResponse{
						Model:            "chat-primary",
						Text:             "There are 42 rows in total without citation markers.",
						PromptTokens:     40,
						CompletionTokens: 12,
					}, nil
				default:
					t.Fatalf("retryWithCitations must not call LLM when budget is exceeded (attempt=%d)", attempt)
					return model.ChatResponse{}, nil
				}
			},
		}
		gov := &fakeGovernanceResolver{
			checkBudgetFn: func(callNum int, call budgetCheckCall) (modelregistry.BudgetCheckResult, error) {
				// callNum 1 = before round 1 (allow); callNum 2 = inside retryWithCitations (deny).
				if callNum == 1 {
					return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: call.RequestID}, nil
				}
				return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, apperror.ErrQuotaExceeded
			},
		}
		svc := NewService(Options{
			Chat:          chatter,
			Models:        gov,
			Prompts:       promptRegistry,
			ToolRuntime:   staticToolRuntime{reg: toolReg},
			ToolMaxRounds: 2,
			ToolMaxCalls:  4,
		})
		evidence := retrieval.EvidenceSet{Items: []retrieval.Candidate{{ChunkID: "c1", DocumentID: "doc-1", KnowledgeBaseID: "kb-1", Content: "sales table"}}}
		registry := NewRegistry(evidence)
		resp, _, err := svc.generateWithToolsCall(
			context.Background(), "how many rows", registry, evidence, nil, "chat-primary",
			principal, scope, "kb-1", func(string, map[string]any) error { return nil },
			chatCallContext{
				parentCtx:       context.Background(),
				principal:       principal,
				knowledgeBaseID: "kb-1",
				requestID:       "req-mt-retry",
				primaryModel:    "chat-primary",
				candidates:      []string{"chat-primary"},
				guard:           &turnOutputGuard{},
			},
		)
		if err != nil {
			t.Fatalf("retryWithCitations budget rejection should fall back cleanly to original response, got %v", err)
		}
		if len(chatter.calls) != 2 || resp.Text != "There are 42 rows in total without citation markers." {
			t.Fatalf("unexpected retry behavior: calls=%d text=%q", len(chatter.calls), resp.Text)
		}
		if len(gov.budgetChecks) != 2 || gov.budgetChecks[1].RequestID != "req-mt-retry" {
			t.Fatalf("expected round 1 + retryWithCitations CheckBudget calls, got %+v", gov.budgetChecks)
		}
	})

	t.Run("error path does not release reservation when keepReservation is true", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, _ int) (model.ChatResponse, error) {
				return model.ChatResponse{}, resilience.ProviderStatusError(400, "bad prompt")
			},
		}
		gov := &fakeGovernanceResolver{}
		svc := NewService(Options{Chat: chatter, Models: gov})
		_, _, err := svc.completeWithFallback(context.Background(), chatCallContext{
			parentCtx:       context.Background(),
			principal:       principal,
			knowledgeBaseID: "kb-1",
			requestID:       "req-keep-err",
			primaryModel:    "chat-primary",
			candidates:      []string{"chat-primary"},
			guard:           &turnOutputGuard{},
			keepReservation: true,
		}, model.ChatRequest{Query: "bad"})
		if err == nil {
			t.Fatal("expected error")
		}
		if len(gov.releasedReqs) != 0 {
			t.Fatalf("keepReservation=true must defer release to outer owner, got released=%v", gov.releasedReqs)
		}
	})
}

func TestTitleForConversationMetersBudgetAndFallsBackOnQuotaExceeded(t *testing.T) {
	promptRegistry, err := prompts.Load("../../config/prompt_templates")
	if err != nil {
		t.Fatalf("load prompts: %v", err)
	}
	conv := models.Conversation{
		ID:              "conv-title-1",
		TenantID:        "tenant-a",
		KnowledgeBaseID: "kb-1",
		UserID:          "user-a",
	}
	query := "How do we configure automated database backups and retention policies for compliance?"

	t.Run("checks budget and records title token usage on success", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, _ int) (model.ChatResponse, error) {
				return model.ChatResponse{
					Text:             "Database Backup Policy",
					Model:            "gpt-4o-mini",
					PromptTokens:     42,
					CompletionTokens: 6,
				}, nil
			},
		}
		gov := &fakeGovernanceResolver{}
		svc := NewService(Options{Chat: chatter, Models: gov, Prompts: promptRegistry})

		got := svc.titleForConversation(context.Background(), conv, query)
		if got != "Database Backup Policy" {
			t.Fatalf("title = %q, want %q", got, "Database Backup Policy")
		}
		if len(gov.budgetChecks) != 1 {
			t.Fatalf("budgetChecks = %+v, want 1", gov.budgetChecks)
		}
		chk := gov.budgetChecks[0]
		if chk.Operation != "title" || chk.TenantID != "tenant-a" || chk.KnowledgeBaseID != "kb-1" || chk.RequestID != "title:conv-title-1" || chk.ActorID != "user-a" {
			t.Fatalf("unexpected title budget check: %+v", chk)
		}
		if len(gov.recordedUsage) != 1 {
			t.Fatalf("recordedUsage = %+v, want 1", gov.recordedUsage)
		}
		rec := gov.recordedUsage[0]
		if rec.Operation != "title" || rec.Model != "gpt-4o-mini" || rec.PromptTokens != 42 || rec.CompletionTokens != 6 || rec.RequestID != "title:conv-title-1" || rec.KeepReservation {
			t.Fatalf("unexpected title usage record: %+v", rec)
		}
		if len(gov.releasedReqs) != 0 {
			t.Fatalf("successful RecordUsage releases reservation; unexpected extra ReleaseBudgetReservation: %v", gov.releasedReqs)
		}
	})

	t.Run("degrades gracefully to truncated fallback when quota exceeded", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, _ int) (model.ChatResponse, error) {
				t.Fatal("title LLM must not be called when budget is exceeded")
				return model.ChatResponse{}, nil
			},
		}
		gov := &fakeGovernanceResolver{budgetErr: apperror.ErrQuotaExceeded}
		svc := NewService(Options{Chat: chatter, Models: gov, Prompts: promptRegistry})

		got := svc.titleForConversation(context.Background(), conv, query)
		want := truncateRunes(query, conversationTitleMaxRunes)
		if got != want || strings.TrimSpace(got) == "" {
			t.Fatalf("fallback title = %q, want %q", got, want)
		}
		if len(chatter.calls) != 0 {
			t.Fatalf("expected 0 LLM calls on quota exceeded, got %d", len(chatter.calls))
		}
		if len(gov.recordedUsage) != 0 {
			t.Fatalf("expected 0 usage records on quota exceeded, got %+v", gov.recordedUsage)
		}
	})

	t.Run("releases reservation and falls back when title LLM call fails", func(t *testing.T) {
		chatter := &scriptedModelChatter{
			handle: func(_ context.Context, _ model.ChatRequest, _ int) (model.ChatResponse, error) {
				return model.ChatResponse{}, errors.New("upstream unavailable")
			},
		}
		gov := &fakeGovernanceResolver{}
		svc := NewService(Options{Chat: chatter, Models: gov, Prompts: promptRegistry})

		got := svc.titleForConversation(context.Background(), conv, query)
		want := truncateRunes(query, conversationTitleMaxRunes)
		if got != want {
			t.Fatalf("fallback title on LLM error = %q, want %q", got, want)
		}
		if len(gov.releasedReqs) != 1 || gov.releasedReqs[0] != "title:conv-title-1" {
			t.Fatalf("expected reservation release on title LLM error, got %v", gov.releasedReqs)
		}
	})
}

func TestRecordChatUsageFallsBackToTokenEstimateWhenProviderOmitsUsage(t *testing.T) {
	chatter := &scriptedStreamingChatter{
		onStream: func(_ context.Context, req model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
			_ = onDelta("Streamed grounded answer [1].")
			// Simulate streaming provider omitting usage metadata (0 prompt, 0 completion).
			return model.ChatResponse{
				Text:             "Streamed grounded answer [1].",
				ReasoningText:    "Checked source chunk [1] for accuracy.",
				Model:            "stream-no-usage",
				PromptTokens:     0,
				CompletionTokens: 0,
			}, nil
		},
	}
	gov := &fakeGovernanceResolver{}
	svc := NewService(Options{Chat: chatter, Models: gov})

	_, _, err := svc.completeWithFallbackStream(context.Background(), chatCallContext{
		parentCtx:       context.Background(),
		principal:       authz.Principal{TenantID: "tenant-a", SubjectID: "user-a"},
		knowledgeBaseID: "kb-1",
		requestID:       "req-zero-usage",
		primaryModel:    "stream-no-usage",
		candidates:      []string{"stream-no-usage"},
		guard:           &turnOutputGuard{},
	}, model.ChatRequest{
		SystemInstruction: "Answer strictly from evidence.",
		ContextTemplate:   "<evidence>\n{{evidence}}\n</evidence>\n<user_question>{{query}}</user_question>",
		Query:             "What is the retention policy?",
		Evidence:          []model.EvidenceItem{{Index: 1, HeadingPath: "Compliance", Text: "Audit logs are retained for 365 days."}},
	}, func(string) error { return nil })
	if err != nil {
		t.Fatalf("completeWithFallbackStream: %v", err)
	}
	if len(gov.recordedUsage) != 1 {
		t.Fatalf("recordedUsage = %+v, want 1", gov.recordedUsage)
	}
	rec := gov.recordedUsage[0]
	if rec.PromptTokens <= 0 || rec.CompletionTokens <= 0 {
		t.Fatalf("expected positive fallback token estimates when provider omits usage, got prompt=%d completion=%d", rec.PromptTokens, rec.CompletionTokens)
	}
}
