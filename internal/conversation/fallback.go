package conversation

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
)

// ChatFallbackResolver is the optional B41 extension on ChatModelResolver that
// returns an ordered list of chat models (primary + KB fallbacks) and writes
// structured audit/metrics when a switch occurs or is suppressed.
type ChatFallbackResolver interface {
	ResolveChatChain(ctx context.Context, tenantID, knowledgeBaseID string) (modelregistry.ChatRoutePlan, error)
	RecordFallbackAudit(ctx context.Context, tenantID, knowledgeBaseID, capability, fromModel, toModel, reason, requestID, actorID string)
	RecordFallbackSuppressed(capability, reason string)
}

// ModelBudgetGovernance is the optional B41 extension that checks tenant/KB
// daily and monthly token/cost budgets before calling a model and records
// actual token usage afterward.
type ModelBudgetGovernance interface {
	CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
}

// ModelBudgetReadOnlyChecker is an optional extension on ModelBudgetGovernance
// that evaluates budgets without acquiring an in-flight reservation (used by
// async API replicas in PrepareAnswer so reservations are held only by workers).
type ModelBudgetReadOnlyChecker interface {
	CheckBudgetReadOnly(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
}

// ModelBudgetReleaser is an optional extension on ModelBudgetGovernance that
// releases an in-flight reservation when a call fails, is refused, or is
// cancelled before RecordUsage runs.
type ModelBudgetReleaser interface {
	ReleaseBudgetReservation(ctx context.Context, tenantID, knowledgeBaseID, requestID string)
}

// turnOutputGuard enforces the B41 hard streaming/tool-loop invariant: once any
// answer content bytes or tool-call event has been emitted to the SSE stream
// for a turn, cross-model failover and replay are strictly forbidden.
type turnOutputGuard struct {
	mu                  sync.Mutex
	contentBytesEmitted bool
	toolEventEmitted    bool
}

func (g *turnOutputGuard) markEvent(eventType string, data map[string]any) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch eventType {
	case EventToolCall, EventToolResult:
		g.toolEventEmitted = true
	case EventAnswer:
		if content, _ := data["content"].(string); len(content) > 0 {
			g.contentBytesEmitted = true
		}
	case EventDelta, "token", "chunk", "content_delta":
		g.contentBytesEmitted = true
	}
}

func (g *turnOutputGuard) MarkContentBytesEmitted() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.contentBytesEmitted = true
	g.mu.Unlock()
}

func (g *turnOutputGuard) CanFallback() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.contentBytesEmitted && !g.toolEventEmitted
}

func (g *turnOutputGuard) blockReason() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.contentBytesEmitted {
		return "post_content_bytes"
	}
	if g.toolEventEmitted {
		return "post_tool_call"
	}
	return ""
}

type outputGuardContextKey struct{}

// withOutputGuard attaches the turn's output guard to ctx so streaming adapters
// or test hooks can mark emitted answer bytes before returning an error.
func withOutputGuard(ctx context.Context, guard *turnOutputGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, outputGuardContextKey{}, guard)
}

// markOutputBytesEmitted marks on the context's turnOutputGuard (if present)
// that answer content bytes have already reached the stream.
func markOutputBytesEmitted(ctx context.Context) {
	if guard, ok := ctx.Value(outputGuardContextKey{}).(*turnOutputGuard); ok && guard != nil {
		guard.MarkContentBytesEmitted()
	}
}

func (s *Service) resolveChatRoute(ctx context.Context, tenantID, knowledgeBaseID string) (modelregistry.ChatRoutePlan, error) {
	if s.models == nil {
		name := s.chatName()
		return modelregistry.ChatRoutePlan{Primary: name, Candidates: []string{""}}, nil
	}
	if resolver, ok := s.models.(ChatFallbackResolver); ok {
		return resolver.ResolveChatChain(ctx, tenantID, knowledgeBaseID)
	}
	resolved, err := s.models.ChatModel(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return modelregistry.ChatRoutePlan{}, err
	}
	return modelregistry.ChatRoutePlan{Primary: resolved, Candidates: []string{resolved}}, nil
}

func (s *Service) checkModelBudget(ctx context.Context, principal authz.Principal, knowledgeBaseID, requestID string) error {
	if s.models == nil {
		return nil
	}
	gov, ok := s.models.(ModelBudgetGovernance)
	if !ok {
		return nil
	}
	_, err := gov.CheckBudget(ctx, principal.TenantID, knowledgeBaseID, "chat", requestID, principal.SubjectID)
	return err
}

func (s *Service) checkModelBudgetReadOnly(ctx context.Context, principal authz.Principal, knowledgeBaseID, requestID string) error {
	if s.models == nil {
		return nil
	}
	if ro, ok := s.models.(ModelBudgetReadOnlyChecker); ok {
		_, err := ro.CheckBudgetReadOnly(ctx, principal.TenantID, knowledgeBaseID, "chat", requestID, principal.SubjectID)
		return err
	}
	return s.checkModelBudget(ctx, principal, knowledgeBaseID, requestID)
}

func (s *Service) releaseModelBudget(ctx context.Context, tenantID, knowledgeBaseID, requestID string) {
	if s.models == nil || strings.TrimSpace(requestID) == "" {
		return
	}
	if releaser, ok := s.models.(ModelBudgetReleaser); ok {
		releaser.ReleaseBudgetReservation(ctx, tenantID, knowledgeBaseID, requestID)
	}
}

func (s *Service) recordFallbackAudit(ctx context.Context, principal authz.Principal, knowledgeBaseID, fromModel, toModel, reason, requestID string) {
	if s.models == nil {
		return
	}
	if resolver, ok := s.models.(ChatFallbackResolver); ok {
		resolver.RecordFallbackAudit(ctx, principal.TenantID, knowledgeBaseID, "chat", fromModel, toModel, reason, requestID, principal.SubjectID)
	}
}

func (s *Service) recordFallbackSuppressed(reason string) {
	if s.models == nil {
		return
	}
	if resolver, ok := s.models.(ChatFallbackResolver); ok {
		resolver.RecordFallbackSuppressed("chat", reason)
	}
}

func (s *Service) recordChatUsage(ctx context.Context, principal authz.Principal, knowledgeBaseID, requestID, usedModel, primaryModel string, fallbackUsed, keepReservation bool, request model.ChatRequest, response model.ChatResponse) {
	if s.models == nil {
		return
	}
	gov, ok := s.models.(ModelBudgetGovernance)
	if !ok {
		return
	}
	modelName := strings.TrimSpace(usedModel)
	if modelName == "" {
		modelName = strings.TrimSpace(response.Model)
	}
	if modelName == "" {
		modelName = s.chatName()
	}
	promptTokens := response.PromptTokens
	completionTokens := response.CompletionTokens
	if promptTokens <= 0 && completionTokens <= 0 {
		promptTokens = estimateChatRequestTokens(request)
		completionTokens = estimateChatResponseTokens(response)
	}
	if err := gov.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
		TenantID:         principal.TenantID,
		KnowledgeBaseID:  knowledgeBaseID,
		Operation:        "chat",
		Model:            modelName,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		FallbackUsed:     fallbackUsed,
		PrimaryModel:     primaryModel,
		RequestID:        requestID,
		ActorID:          principal.SubjectID,
		KeepReservation:  keepReservation,
	}); err != nil {
		slog.Warn("chat_usage_record_failed", "tenant_id", principal.TenantID, "model", modelName, "error", err)
	}
}

func estimateChatRequestTokens(req model.ChatRequest) int {
	total := 0
	if strings.TrimSpace(req.SystemInstruction) != "" {
		total += token.Estimate(req.SystemInstruction)
	}
	for _, turn := range req.History {
		if turn.Content != "" {
			total += token.Estimate(turn.Content)
		}
		for _, tc := range turn.ToolCalls {
			total += token.Estimate(tc.Name) + token.Estimate(tc.Arguments)
		}
	}
	if strings.TrimSpace(req.ContextTemplate) != "" {
		total += token.Estimate(model.ApplyContextTemplate(req.ContextTemplate, req.Query, req.Evidence))
	} else {
		if req.Query != "" {
			total += token.Estimate(req.Query)
		}
		for _, item := range req.Evidence {
			if item.HeadingPath != "" {
				total += token.Estimate(item.HeadingPath)
			}
			if item.Text != "" {
				total += token.Estimate(item.Text)
			}
		}
	}
	return total
}

func estimateChatResponseTokens(resp model.ChatResponse) int {
	total := 0
	if resp.Text != "" {
		total += token.Estimate(resp.Text)
	}
	if resp.ReasoningText != "" {
		total += token.Estimate(resp.ReasoningText)
	}
	for _, tc := range resp.ToolCalls {
		total += token.Estimate(tc.Name) + token.Estimate(tc.Arguments)
	}
	return total
}

type chatCallContext struct {
	parentCtx              context.Context
	principal              authz.Principal
	knowledgeBaseID        string
	requestID              string
	primaryModel           string
	preFlightFallback      bool
	candidates             []string
	guard                  *turnOutputGuard
	allowNoToolsBackup     bool
	keepReservation        bool
	onDelta                func(string) error
	extraSystemInstruction string
	temperature            *float64
	maxTokens              int
}

// completeWithFallback executes one chat completion across the ordered
// candidate chain while strictly honoring the B41 output guardrail:
//   - Pre-output 429 / 5xx / circuit-open / transport failures advance to the
//     next candidate and record a model_fallback audit row.
//   - Once ANY answer content byte or tool-call event has been emitted
//     (guard.CanFallback() == false), switching models is strictly forbidden.
//   - Client cancellations and non-429 4xx errors never trigger fallback.
func (s *Service) completeWithFallback(ctx context.Context, call chatCallContext, request model.ChatRequest) (model.ChatResponse, string, error) {
	return s.completeWithFallbackStream(ctx, call, request, nil)
}

// completeWithFallbackStream executes one chat completion across the ordered
// candidate chain, streaming incremental deltas when the active chatter
// implements model.StreamingChatter, no tools are requested, and onDelta is
// non-nil. As soon as the first non-empty delta is forwarded, turnOutputGuard
// forbids cross-model failover so mid-stream failures never produce garbled
// dual answers.
func (s *Service) completeWithFallbackStream(ctx context.Context, call chatCallContext, request model.ChatRequest, onDelta func(string) error) (model.ChatResponse, string, error) {
	if s.chat == nil {
		return model.ChatResponse{}, "", errors.New("no generation adapter is configured")
	}
	candidates := call.candidates
	if len(candidates) == 0 {
		candidates = []string{request.Model}
	}
	streamer, canStream := s.chat.(model.StreamingChatter)
	callCtx := withOutputGuard(ctx, call.guard)
	var lastErr error
	for idx, candidate := range candidates {
		attemptReq := request
		attemptReq.Model = candidate
		if len(attemptReq.Tools) > 0 && !model.ChatterSupportsToolsFor(callCtx, s.chat, candidate) {
			if idx > 0 && call.allowNoToolsBackup {
				attemptReq.Tools = nil
				attemptReq.ToolChoice = ""
			} else if idx+1 < len(candidates) && call.guard.CanFallback() {
				s.recordFallbackAudit(ctx, call.principal, call.knowledgeBaseID, candidate, candidates[idx+1], "tools_unsupported", call.requestID)
				continue
			}
		}

		var (
			response model.ChatResponse
			err      error
		)
		if canStream && onDelta != nil && len(attemptReq.Tools) == 0 {
			response, err = streamer.StreamComplete(callCtx, attemptReq, func(delta string) error {
				if delta == "" {
					return nil
				}
				call.guard.MarkContentBytesEmitted()
				return onDelta(delta)
			})
		} else {
			response, err = s.chat.Complete(callCtx, attemptReq)
			if err != nil && attemptReq.ToolChoice == "required" {
				// Preserve DeepSeek/reasoning-model compatibility: a 400 rejecting
				// forced tool_choice degrades to "auto" on the SAME model only.
				if _, eligible := resilience.FallbackReason(err); !eligible && !errors.Is(err, context.Canceled) {
					attemptReq.ToolChoice = "auto"
					response, err = s.chat.Complete(callCtx, attemptReq)
				}
			}
		}
		if err == nil {
			usedModel := strings.TrimSpace(candidate)
			if usedModel == "" {
				usedModel = strings.TrimSpace(response.Model)
			}
			if usedModel == "" {
				usedModel = s.chatName()
			}
			if strings.TrimSpace(response.Model) == "" {
				response.Model = usedModel
			}
			fallbackUsed := call.preFlightFallback || idx > 0 || (call.primaryModel != "" && usedModel != call.primaryModel)
			s.recordChatUsage(ctx, call.principal, call.knowledgeBaseID, call.requestID, usedModel, call.primaryModel, fallbackUsed, call.keepReservation, attemptReq, response)
			return response, usedModel, nil
		}

		lastErr = err
		if idx+1 >= len(candidates) {
			break
		}
		// Hard guardrail: NEVER switch models or replay once answer bytes or
		// tool-call events have been emitted to the SSE stream.
		if !call.guard.CanFallback() {
			reason, eligible := resilience.FallbackReason(err)
			if eligible {
				blockReason := call.guard.blockReason()
				s.recordFallbackSuppressed(blockReason)
				slog.Warn("chat_model_fallback_suppressed",
					"tenant_id", call.principal.TenantID, "knowledge_base_id", call.knowledgeBaseID,
					"model", candidate, "error_reason", reason, "guard_reason", blockReason)
			}
			break
		}
		// Do not failover if the outer request was cancelled or already expired.
		if call.parentCtx != nil && call.parentCtx.Err() != nil {
			break
		}
		reason, eligible := resilience.FallbackReason(err)
		if !eligible {
			break
		}
		nextCandidate := candidates[idx+1]
		slog.Warn("chat_model_fallback",
			"tenant_id", call.principal.TenantID, "knowledge_base_id", call.knowledgeBaseID,
			"from_model", candidate, "to_model", nextCandidate, "reason", reason)
		s.recordFallbackAudit(ctx, call.principal, call.knowledgeBaseID, candidate, nextCandidate, reason, call.requestID)
	}
	if lastErr != nil && !call.keepReservation {
		s.releaseModelBudget(context.WithoutCancel(ctx), call.principal.TenantID, call.knowledgeBaseID, call.requestID)
	}
	return model.ChatResponse{}, "", lastErr
}
