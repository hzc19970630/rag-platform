package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

// answer.go owns this slice of the service. Behavior and external contracts are
// unchanged; the split only narrows each file's responsibility.

// preparedAnswer is everything both execution paths need after the pre-flight
// checks: identity, authorization scope, conversation, model choice and
// history. The synchronous path keeps it in memory; the async path records the
// same values durably (scope in answer_jobs.scope_json, the rest in messages).
type preparedAnswer struct {
	conversation models.Conversation
	principal    authz.Principal
	scope        authz.AuthorizationScope
	requestID    string
	query        string
	// sessionOverride is the request-tier retrieval parameter payload. It is
	// configuration, not identity, so the async job may carry it.
	sessionOverride        string
	tagIDs                 []string
	history                []model.Turn
	extraSystemInstruction string
	temperature            *float64
	maxTokens              int
	chatModel              string
	chatCandidates         []string
	primaryChatModel       string
	preFlightFrom          string
	preFlightReason        string
	answerModel            string
	started                time.Time
	queryDLPScreened       bool
	asyncStream            bool
	emitDelta              func(string) error
	verifyLease            func(context.Context) (bool, error)
	withOwnedLeaseTx       func(context.Context, func(context.Context) error) (bool, error)
	emitEventInCtx         func(context.Context, string, map[string]any) error
	completeJobInTx        func(context.Context, string, string) error
	onCompletedInTx        func()
}

const maxAskTagFilters = 20

func normalizeAskTagIDs(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// prepare runs the pre-flight half of an answer, reserving model budget for
// synchronous execution. It returns an existing answer for an idempotent retry,
// so neither path spends a second model call.
func (s *Service) prepare(ctx context.Context, principal authz.Principal, input AskInput) (preparedAnswer, *AnswerResult, error) {
	return s.prepareWithBudget(ctx, principal, input, true)
}

func (s *Service) prepareWithBudget(ctx context.Context, principal authz.Principal, input AskInput, reserveBudget bool) (preparedAnswer, *AnswerResult, error) {
	started := time.Now()
	query := strings.Join(strings.Fields(strings.TrimSpace(input.Query)), " ")
	if query == "" {
		return preparedAnswer{}, nil, apperror.Invalidf("query is required")
	}
	tagIDs := normalizeAskTagIDs(input.TagIDs)
	if len(tagIDs) > maxAskTagFilters {
		return preparedAnswer{}, nil, apperror.Invalidf("too many tag filters")
	}
	conversation, err := s.loadConversation(ctx, principal, input.ConversationID)
	if err != nil {
		return preparedAnswer{}, nil, err
	}
	scope, err := s.authorizedKnowledgeBase(ctx, principal, conversation.KnowledgeBaseID)
	if err != nil {
		return preparedAnswer{}, nil, err
	}
	requestID := input.RequestID
	if strings.TrimSpace(requestID) == "" {
		generated, err := newID("req")
		if err != nil {
			return preparedAnswer{}, nil, err
		}
		requestID = generated
	}
	// Idempotent retry: a repeated request id returns the recorded answer rather
	// than generating and persisting a second one. The lookup is scoped to this
	// tenant, user and conversation so a leaked request id cannot disclose
	// another caller's answer.
	if existing, ok, err := s.loadAnswer(ctx, principal, conversation.ID, requestID); err != nil {
		return preparedAnswer{}, nil, err
	} else if ok {
		return preparedAnswer{requestID: requestID}, &existing, nil
	}
	if err := s.checkDailyQuota(ctx, principal.TenantID); err != nil {
		return preparedAnswer{}, nil, err
	}
	budgetReserved := false
	if reserveBudget {
		if err := s.checkModelBudget(ctx, principal, conversation.KnowledgeBaseID, requestID); err != nil {
			return preparedAnswer{}, nil, err
		}
		budgetReserved = true
	} else {
		if err := s.checkModelBudgetReadOnly(ctx, principal, conversation.KnowledgeBaseID, requestID); err != nil {
			return preparedAnswer{}, nil, err
		}
	}
	releaseOnFailure := func() {
		if budgetReserved {
			s.releaseModelBudget(context.WithoutCancel(ctx), principal.TenantID, conversation.KnowledgeBaseID, requestID)
		}
	}
	queryDLPScreened := false
	if s.dlp != nil {
		maskedQuery, dlpErr := s.dlp.ProcessQuery(ctx, principal.TenantID, conversation.KnowledgeBaseID, principal.SubjectID, query)
		if dlpErr != nil {
			releaseOnFailure()
			return preparedAnswer{}, nil, dlpErr
		}
		query = maskedQuery
		queryDLPScreened = true
	}
	plan, err := s.resolveChatRoute(ctx, principal.TenantID, conversation.KnowledgeBaseID)
	if err != nil {
		releaseOnFailure()
		return preparedAnswer{}, nil, err
	}
	chatModel := ""
	if len(plan.Candidates) > 0 {
		chatModel = plan.Candidates[0]
	}
	// Record the effective model on every terminal path, not the adapter default:
	// a knowledge base may be bound to another model than the deployment one.
	answerModel := chatModel
	if strings.TrimSpace(answerModel) == "" {
		answerModel = s.chatName()
	}
	// Load history before persisting the current question so it contains only
	// prior turns. A history read failure is not worth losing the answer over,
	// so it degrades to a single-turn prompt.
	history, err := s.loadHistory(ctx, principal, conversation.ID)
	if err != nil {
		history = nil
	}
	extraSystem := strings.TrimSpace(input.ExtraSystemInstruction)
	if extraSystem != "" && s.dlp != nil {
		maskedSys, dlpErr := s.dlp.ProcessQuery(ctx, principal.TenantID, conversation.KnowledgeBaseID, principal.SubjectID, extraSystem)
		if dlpErr != nil {
			releaseOnFailure()
			return preparedAnswer{}, nil, dlpErr
		}
		extraSystem = maskedSys
	}
	if len(input.ExtraHistory) > 0 {
		for _, turn := range input.ExtraHistory {
			role := strings.ToLower(strings.TrimSpace(turn.Role))
			if role != MessageRoleUser && role != MessageRoleAssistant {
				continue
			}
			content := strings.TrimSpace(turn.Content)
			if content == "" {
				continue
			}
			if s.dlp != nil {
				maskedTurn, dlpErr := s.dlp.ProcessQuery(ctx, principal.TenantID, conversation.KnowledgeBaseID, principal.SubjectID, content)
				if dlpErr != nil {
					releaseOnFailure()
					return preparedAnswer{}, nil, dlpErr
				}
				content = maskedTurn
			}
			history = append(history, model.Turn{Role: role, Content: content})
		}
		const maxCombinedHistoryTurns = 24
		if len(history) > maxCombinedHistoryTurns {
			history = history[len(history)-maxCombinedHistoryTurns:]
		}
	}
	var temperature *float64
	if input.Temperature != nil && !math.IsNaN(*input.Temperature) && !math.IsInf(*input.Temperature, 0) {
		v := *input.Temperature
		temperature = &v
	}
	maxTokens := 0
	if input.MaxTokens != nil && *input.MaxTokens > 0 {
		maxTokens = *input.MaxTokens
	}
	return preparedAnswer{
		conversation: conversation, principal: principal, scope: scope,
		requestID: requestID, query: query, sessionOverride: input.SessionOverride, tagIDs: tagIDs, history: history,
		extraSystemInstruction: extraSystem, temperature: temperature, maxTokens: maxTokens,
		chatModel: chatModel, chatCandidates: plan.Candidates, primaryChatModel: plan.Primary,
		preFlightFrom: plan.PreFlightFrom, preFlightReason: plan.PreFlightReason,
		answerModel: answerModel, started: started, queryDLPScreened: queryDLPScreened,
	}, nil, nil
}

// Ask answers one question inside the HTTP request. Events are persisted before
// they are emitted, so a client that disconnects mid-answer can resume from the
// last sequence it saw. Async mode uses prepare/execute directly instead.
func (s *Service) Ask(ctx context.Context, principal authz.Principal, input AskInput, emit Emitter) (AnswerResult, error) {
	prepared, existing, err := s.prepareWithBudget(ctx, principal, input, true)
	if err != nil {
		return AnswerResult{}, err
	}
	if existing != nil {
		return *existing, nil
	}
	defer s.releaseModelBudget(context.WithoutCancel(ctx), principal.TenantID, prepared.conversation.KnowledgeBaseID, prepared.requestID)

	askCtx, _, unregisterCancel := s.registerActiveCancel(ctx, principal.TenantID, principal.SubjectID, prepared.conversation.ID, prepared.requestID)
	defer unregisterCancel()

	sequence := 0
	emitEvent := func(eventType string, data map[string]any) error {
		return s.appendEvent(askCtx, prepared.requestID, principal.TenantID, principal.SubjectID, &sequence, eventType, data, emit)
	}
	if emit != nil {
		// Unvalidated token deltas are streamed live ONLY over the ephemeral
		// SSE callback and never written to durable stream_events, so replay
		// can never serve rejected or unauthorized provisional text.
		prepared.emitDelta = func(chunk string) error {
			sequence++
			return emit(Event{
				EventID:   eventID(prepared.requestID, sequence),
				RequestID: prepared.requestID,
				Sequence:  sequence,
				Type:      EventDelta,
				Data:      map[string]any{"delta": chunk},
			})
		}
	}
	if _, err := s.persistMessage(askCtx, models.Message{
		ConversationID: prepared.conversation.ID, TenantID: principal.TenantID, KnowledgeBaseID: prepared.conversation.KnowledgeBaseID,
		UserID: principal.SubjectID, RequestID: prepared.requestID, Role: MessageRoleUser, Content: prepared.query,
		Status: MessageStatusCompleted, AuthorizationScopeVersion: prepared.scope.ACLVersion,
	}); err != nil {
		return AnswerResult{}, err
	}
	if err := emitEvent(EventStatus, map[string]any{"state": AnswerReceived}); err != nil {
		return AnswerResult{}, err
	}
	if err := emitEvent(EventStatus, map[string]any{"state": AnswerAuthorized, "scope": prepared.scope.ACLVersion, "knowledgeBaseId": prepared.conversation.KnowledgeBaseID}); err != nil {
		return AnswerResult{}, err
	}
	if err := emitEvent(EventStatus, map[string]any{"state": AnswerPlanned, "intent": retrieval.IntentFact, "mode": retrieval.ModeEvidence, "model": prepared.answerModel}); err != nil {
		return AnswerResult{}, err
	}
	return s.execute(askCtx, prepared, emitEvent)
}

// execute runs retrieval, generation and collapse into the terminal answer. It
// is shared by the synchronous request path and the async worker; the caller
// owns persistence of the user message and the first three stream events.
func (s *Service) execute(ctx context.Context, prepared preparedAnswer, emitEvent func(string, map[string]any) error) (AnswerResult, error) {
	conversation, principal, scope := prepared.conversation, prepared.principal, prepared.scope
	requestID, query, started := prepared.requestID, prepared.query, prepared.started
	history, chatModel, answerModel := prepared.history, prepared.chatModel, prepared.answerModel

	guard := &turnOutputGuard{}
	rawEmit := emitEvent
	emitEvent = func(eventType string, data map[string]any) error {
		guard.markEvent(eventType, data)
		return rawEmit(eventType, data)
	}
	finish := func(in finishInput) (AnswerResult, error) {
		in.verifyLease = prepared.verifyLease
		in.withOwnedLeaseTx = prepared.withOwnedLeaseTx
		in.emitEventInCtx = prepared.emitEventInCtx
		in.completeJobInTx = prepared.completeJobInTx
		in.onCompletedInTx = prepared.onCompletedInTx
		return s.finishAnswer(ctx, emitEvent, in)
	}
	if prepared.preFlightFrom != "" && chatModel != "" && prepared.preFlightFrom != chatModel {
		s.recordFallbackAudit(ctx, principal, conversation.KnowledgeBaseID, prepared.preFlightFrom, chatModel, prepared.preFlightReason, requestID)
	}

	if err := emitEvent(EventStatus, map[string]any{"state": AnswerRetrieving}); err != nil {
		return AnswerResult{}, err
	}

	evidence, err := s.retrieval.Retrieve(ctx, scope, retrieval.QueryInput{
		RequestID: requestID, Query: query, KnowledgeBaseID: conversation.KnowledgeBaseID, SessionOverride: prepared.sessionOverride,
		TagIDs:           prepared.tagIDs,
		History:          retrievalHistory(history),
		QueryDLPScreened: prepared.queryDLPScreened,
	})
	if err != nil {
		if isExplicitCancel(ctx) {
			if prepared.asyncStream {
				return AnswerResult{}, errAnswerCancelled
			}
			return finish(finishInput{
				conversation: conversation, principal: principal, requestID: requestID, scope: scope,
				query: query, started: started, evidence: retrieval.EvidenceSet{},
				validation: Validation{Valid: false, Reason: CodeCancelled},
				content:    s.fallbackText(), status: AnswerCancelled, code: CodeCancelled,
				model: answerModel, message: "answer generation was cancelled",
			})
		}
		if errors.Is(err, apperror.ErrDLPBlocked) {
			validation := Validation{Valid: false, Reason: apperror.CodeDLPBlocked, RegisteredIndexes: 0}
			return finish(finishInput{
				conversation: conversation, principal: principal, requestID: requestID, scope: scope,
				query: query, started: started, evidence: retrieval.EvidenceSet{}, validation: validation,
				content: s.fallbackText(), status: AnswerRefused, code: apperror.CodeDLPBlocked,
				model: answerModel, message: err.Error(),
			})
		}
		return finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: retrieval.EvidenceSet{},
			validation: Validation{Valid: false, Reason: CodeModelError},
			content:    s.fallbackText(), status: AnswerFailed, code: CodeModelError,
			model: answerModel, message: err.Error(),
		})
	}
	if evidence.Plan.Intent != "" && evidence.Plan.Mode != "" &&
		(evidence.Plan.Intent != retrieval.IntentFact || evidence.Plan.Mode != retrieval.ModeEvidence) {
		if err := emitEvent(EventStatus, map[string]any{
			"state": AnswerPlanned, "intent": evidence.Plan.Intent, "mode": evidence.Plan.Mode,
			"channels": evidence.Plan.Channels, "model": answerModel,
		}); err != nil {
			return AnswerResult{}, err
		}
	}
	// When the caller explicitly narrows an answer by tagIds, skip untagged
	// table-tool and table-fallback paths so evidence cannot bypass tag scope.
	// When tools are available and retrieval already returned relevant prose
	// evidence with no tabular cues or table snippets, skip toolMode so ordinary
	// questions stream tokens smoothly instead of falling back to non-streaming.
	tagFiltered := len(prepared.tagIDs) > 0
	toolsAvailable := !tagFiltered && s.toolsEnabled(ctx, scope, conversation.KnowledgeBaseID, chatModel)
	toolMode := toolsAvailable && (!evidence.Relevance() || hasTableEvidence(evidence) || tableqa.HasTableSignal(query))
	if !toolMode && !toolsAvailable && !tagFiltered && !evidence.Relevance() && s.tableFallback != nil {
		if content, items, ok := s.tableFallback.Answer(ctx, principal, conversation.KnowledgeBaseID, query); ok {
			_ = content
			for _, item := range items {
				if s.dlp != nil && item.Text != "" {
					kbID := item.KnowledgeBaseID
					if kbID == "" {
						kbID = conversation.KnowledgeBaseID
					}
					masked, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, kbID, principal.SubjectID, item.Text)
					if dlpErr != nil {
						validation := Validation{Valid: false, Reason: apperror.CodeDLPBlocked, RegisteredIndexes: 0}
						return finish(finishInput{
							conversation: conversation, principal: principal, requestID: requestID, scope: scope,
							query: query, started: started, evidence: retrieval.EvidenceSet{}, validation: validation,
							content: s.fallbackText(), status: AnswerRefused, code: apperror.CodeDLPBlocked,
							model: answerModel, message: dlpErr.Error(),
						})
					}
					item.Text = masked
				}
				candidate := toolCandidate(principal, conversation.KnowledgeBaseID, "fallback", item)
				evidence.Items = append(evidence.Items, candidate)
			}
		}
	}
	registry := NewRegistry(evidence)
	references := make([]CitationView, 0, len(evidence.Items))
	for _, index := range registry.Indexes() {
		candidate, _ := registry.Lookup(index)
		references = append(references, citationView(index, candidate))
	}
	if err := emitEvent(EventReferences, map[string]any{"citations": references, "tokenEstimate": evidence.TokenEstimate}); err != nil {
		return AnswerResult{}, err
	}
	groundedData := map[string]any{"state": AnswerGrounded, "evidenceCount": len(evidence.Items), "rerankApplied": evidence.RerankApplied}
	if evidence.Plan.Intent != "" {
		groundedData["intent"] = evidence.Plan.Intent
	}
	if evidence.Plan.Mode != "" {
		groundedData["mode"] = evidence.Plan.Mode
	}
	if err := emitEvent(EventStatus, groundedData); err != nil {
		return AnswerResult{}, err
	}

	// Insufficient evidence: refuse only when no tool can look for it. With
	// tools enabled the model gets a chance to discover and query a table.
	if !evidence.Relevance() && !toolMode {
		validation := Validation{Valid: false, Reason: CodeInsufficientEvidence, RegisteredIndexes: 0}
		return finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: evidence, validation: validation,
			content: s.fallbackText(), status: AnswerRefused, code: CodeInsufficientEvidence,
			model: answerModel, message: "no authorized evidence matched the question",
		})
	}

	if err := emitEvent(EventStatus, map[string]any{"state": AnswerGenerating, "model": answerModel}); err != nil {
		return AnswerResult{}, err
	}
	generateCtx, cancel := context.WithTimeout(ctx, s.timeout)
	call := chatCallContext{
		parentCtx:              ctx,
		principal:              principal,
		knowledgeBaseID:        conversation.KnowledgeBaseID,
		requestID:              requestID,
		primaryModel:           prepared.primaryChatModel,
		preFlightFallback:      prepared.preFlightFrom != "",
		candidates:             prepared.chatCandidates,
		guard:                  guard,
		allowNoToolsBackup:     evidence.Relevance(),
		extraSystemInstruction: prepared.extraSystemInstruction,
		temperature:            prepared.temperature,
		maxTokens:              prepared.maxTokens,
	}
	if len(call.candidates) == 0 {
		call.candidates = []string{chatModel}
	}
	var (
		coalescer      *deltaCoalescer
		bufferedDeltas []string
	)
	canStream := !toolMode && s.canStreamDeltas(ctx, principal.TenantID, conversation.KnowledgeBaseID)
	if canStream {
		if !prepared.asyncStream && prepared.emitDelta != nil {
			// Live sync SSE: push provisional deltas ephemerally to the active
			// connection only without persisting unvalidated text to stream_events.
			coalescer = newDeltaCoalescer(false, func(chunk string) error {
				guard.markEvent(EventDelta, map[string]any{"delta": chunk})
				return prepared.emitDelta(chunk)
			})
			call.onDelta = coalescer.Push
		} else if prepared.asyncStream {
			// Async worker: coalesce deltas in memory (and publish ephemeral
			// live deltas over Redis Pub/Sub only when Output DLP is confirmed
			// inactive), then persist them ONLY after DLP, citation validation,
			// and ACL re-checks all succeed.
			coalescer = newDeltaCoalescer(true, func(chunk string) error {
				guard.markEvent(EventDelta, map[string]any{"delta": chunk})
				bufferedDeltas = append(bufferedDeltas, chunk)
				s.publishLiveDelta(ctx, principal.TenantID, requestID, chunk)
				return nil
			})
			if s.hasLiveDeltaPubSub() {
				coalescer.immediateFirst = true
			}
			call.onDelta = coalescer.Push
		}
	}
	response, evidence, generateErr := s.generateAnswerWithCall(
		generateCtx, query, registry, evidence, history, chatModel,
		principal, scope, conversation.KnowledgeBaseID, toolMode, emitEvent, call,
	)
	if generateErr == nil && coalescer != nil {
		generateErr = coalescer.Flush()
	}
	cancel()
	if strings.TrimSpace(response.Model) != "" {
		answerModel = response.Model
	}
	if generateErr != nil {
		if errors.Is(generateErr, errAnswerLeaseLost) {
			return AnswerResult{}, generateErr
		}
		if isExplicitCancel(ctx) {
			if prepared.asyncStream {
				return AnswerResult{}, errAnswerCancelled
			}
			validation := Validation{Valid: false, Reason: CodeCancelled, RegisteredIndexes: registry.Len()}
			return finish(finishInput{
				conversation: conversation, principal: principal, requestID: requestID, scope: scope,
				query: query, started: started, evidence: evidence, validation: validation,
				content: s.fallbackText(), status: AnswerCancelled, code: CodeCancelled,
				model: answerModel, message: "answer generation was cancelled",
			})
		}
		if errors.Is(generateErr, apperror.ErrDLPBlocked) {
			validation := Validation{Valid: false, Reason: apperror.CodeDLPBlocked, RegisteredIndexes: registry.Len()}
			return finish(finishInput{
				conversation: conversation, principal: principal, requestID: requestID, scope: scope,
				query: query, started: started, evidence: evidence, validation: validation,
				content: s.fallbackText(), status: AnswerRefused, code: apperror.CodeDLPBlocked,
				model: answerModel, message: generateErr.Error(),
			})
		}
		code := CodeModelError
		if errors.Is(generateErr, apperror.ErrQuotaExceeded) {
			code = apperror.CodeQuotaExceeded
		}
		if errors.Is(generateErr, context.DeadlineExceeded) {
			code = CodeTimeout
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			code = CodeClientDisconnected
		}
		metricModel := answerModel
		if metricModel == "" {
			metricModel = s.chatName()
		}
		s.metrics.Inc("model_errors_total", metrics.Labels("model", metricModel, "stage", "generate", "code", code))
		validation := Validation{Valid: false, Reason: code, RegisteredIndexes: registry.Len()}
		result, finishErr := finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: evidence, validation: validation,
			content: s.fallbackText(), status: statusForCode(code), code: code,
			model: answerModel, message: generateErr.Error(),
		})
		if finishErr != nil {
			return AnswerResult{}, finishErr
		}
		return result, nil
	}
	if isExplicitCancel(ctx) {
		if prepared.asyncStream {
			return AnswerResult{}, errAnswerCancelled
		}
		validation := Validation{Valid: false, Reason: CodeCancelled, RegisteredIndexes: registry.Len()}
		return finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: evidence, validation: validation,
			content: s.fallbackText(), status: AnswerCancelled, code: CodeCancelled,
			model: answerModel, message: "answer generation was cancelled",
			promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
		})
	}
	if s.dlp != nil && strings.TrimSpace(response.Text) != "" {
		maskedAnswer, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, conversation.KnowledgeBaseID, principal.SubjectID, response.Text)
		if dlpErr != nil {
			validation := Validation{Valid: false, Reason: apperror.CodeDLPBlocked, RegisteredIndexes: registry.Len()}
			return finish(finishInput{
				conversation: conversation, principal: principal, requestID: requestID, scope: scope,
				query: query, started: started, evidence: evidence, validation: validation,
				content: s.fallbackText(), status: AnswerRefused, code: apperror.CodeDLPBlocked,
				model: answerModel, message: dlpErr.Error(),
				promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
			})
		}
		response.Text = maskedAnswer
	}
	if err := emitEvent(EventStatus, map[string]any{"state": AnswerCitationValidating}); err != nil {
		return AnswerResult{}, err
	}

	validation := Validate(response.Text, evidence)
	if !validation.Valid {
		// An answer with an unregistered, unauthorized or missing citation is
		// rejected: unvalidated deltas are never persisted, and any live stream
		// receives an explicit revocation marker alongside the refusal answer.
		_ = emitEvent(EventThinking, map[string]any{
			"reason": validation.Reason, "invalidIndexes": validation.InvalidIndexes,
			"ungrounded": validation.Ungrounded, "revoked": true,
		})
		if validation.InjectionSuspected {
			_ = emitEvent(EventThinking, map[string]any{"injectionSuspected": true})
		}
		return finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: evidence, validation: validation,
			content: s.fallbackText(), status: AnswerRefused, code: validation.Reason,
			model: answerModel, message: "citation validation rejected the generated answer",
			promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
		})
	}
	if validation.InjectionSuspected {
		_ = emitEvent(EventThinking, map[string]any{"injectionSuspected": true})
	}

	citations, dropped, err := s.resolveCitations(ctx, scope, validation.CitedIndexes, registry)
	if err != nil {
		return AnswerResult{}, err
	}
	if dropped > 0 {
		validation.Valid = false
		validation.Reason = CodeCitationRejected
		_ = emitEvent(EventThinking, map[string]any{
			"reason": CodeCitationRejected, "droppedCitations": dropped, "revoked": true,
		})
		return finish(finishInput{
			conversation: conversation, principal: principal, requestID: requestID, scope: scope,
			query: query, started: started, evidence: evidence, validation: validation,
			content: s.fallbackText(), status: AnswerRefused, code: CodeCitationRejected,
			model: answerModel, message: "a cited chunk left the authorization scope before delivery",
			promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
		})
	}
	if s.dlp != nil {
		for idx := range citations {
			if citations[idx].Quote != "" {
				masked, dlpErr := s.dlp.ProcessOutput(ctx, principal.TenantID, conversation.KnowledgeBaseID, principal.SubjectID, citations[idx].Quote)
				if dlpErr != nil {
					validation := Validation{Valid: false, Reason: apperror.CodeDLPBlocked, RegisteredIndexes: registry.Len()}
					return finish(finishInput{
						conversation: conversation, principal: principal, requestID: requestID, scope: scope,
						query: query, started: started, evidence: evidence, validation: validation,
						content: s.fallbackText(), status: AnswerRefused, code: apperror.CodeDLPBlocked,
						model: answerModel, message: dlpErr.Error(),
						promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
					})
				}
				citations[idx].Quote = masked
			}
		}
	}
	if err := emitEvent(EventStatus, map[string]any{"state": AnswerDelivering, "citationCount": len(citations)}); err != nil {
		return AnswerResult{}, err
	}
	if prepared.asyncStream {
		if len(bufferedDeltas) > 0 {
			deltasToEmit := bufferedDeltas
			if strings.Join(bufferedDeltas, "") != response.Text {
				deltasToEmit = chunkTextByRunes(response.Text, asyncDeltaMinRunes)
			}
			for _, chunk := range deltasToEmit {
				if err := emitEvent(EventDelta, map[string]any{"delta": chunk}); err != nil {
					return AnswerResult{}, err
				}
			}
		} else if s.dlp != nil && !toolMode && !canStream && strings.TrimSpace(response.Text) != "" {
			if _, isStreamer := s.chat.(model.StreamingChatter); isStreamer {
				for _, chunk := range chunkTextByRunes(response.Text, asyncDeltaMinRunes) {
					if err := emitEvent(EventDelta, map[string]any{"delta": chunk}); err != nil {
						return AnswerResult{}, err
					}
				}
			}
		}
	}
	// The validated answer keeps its citation markers: they are all registered
	// ids, and the client renders them as links into the chunk preview.
	return finish(finishInput{
		conversation: conversation, principal: principal, requestID: requestID, scope: scope,
		query: query, started: started, evidence: evidence, validation: validation,
		content: response.Text, status: AnswerCompleted,
		model: answerModel, citations: citations,
		promptTokens: response.PromptTokens, completionTokens: response.CompletionTokens,
	})
}

func hasTableEvidence(evidence retrieval.EvidenceSet) bool {
	for _, item := range evidence.Items {
		if item.TableAssetID != "" ||
			item.EvidenceKind == retrieval.EvidenceKindSummary ||
			item.EvidenceKind == retrieval.EvidenceKindRow ||
			item.EvidenceKind == retrieval.EvidenceKindCoverage {
			return true
		}
	}
	return false
}

// finishAnswer persists the assistant message and its citations, then emits the
// terminal events.
func (s *Service) finishAnswer(ctx context.Context, emitEvent func(string, map[string]any) error, input finishInput) (AnswerResult, error) {
	latency := time.Since(input.started).Milliseconds()
	planJSON, _ := json.Marshal(input.evidence.Plan)
	evidenceJSON, _ := input.evidence.Encode()
	validationJSON, _ := json.Marshal(input.validation)
	usageJSON, _ := json.Marshal(TokenUsage{PromptTokens: input.promptTokens, CompletionTokens: input.completionTokens})

	// A dropped SSE client cancels ctx, but the terminal answer still has to be
	// durable: /requests/:id/events replays the message and its events after a
	// reconnect. Only the optional conversation title stays on the request
	// context, so a disconnect does not spend a model call on it.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()

	// Fence async worker persistence: when the job store supports atomic lease
	// locking, lock the owned answer_jobs row and persist the assistant message,
	// citations, and terminal stream events inside one transaction so a concurrent
	// lease expiry or reclaim can never interleave with terminal persistence.
	assistant := models.Message{
		ConversationID: input.conversation.ID, TenantID: input.principal.TenantID, KnowledgeBaseID: input.conversation.KnowledgeBaseID,
		UserID: input.principal.SubjectID, RequestID: input.requestID, Role: MessageRoleAssistant,
		Content: input.content, Status: input.status, QueryPlan: jsonField(string(planJSON)), EvidenceSet: jsonField(evidenceJSON),
		CitationValidation: jsonField(string(validationJSON)), AuthorizationScopeVersion: input.scope.ACLVersion,
		Model: input.model, TokenUsage: jsonField(string(usageJSON)), LatencyMS: latency,
		ErrorCode: input.code, ErrorMessage: input.message,
	}
	// Emit an allocated list so a refusal is "citations": [] rather than null.
	citations := input.citations
	if citations == nil {
		citations = []CitationView{}
	}
	answerPayload := map[string]any{
		"content": input.content, "citations": citations, "status": input.status,
		"validation": input.validation, "evidenceChunkIds": evidenceChunkIDs(input.evidence),
	}
	completePayload := map[string]any{
		"status": input.status, "code": input.code, "latencyMs": latency,
		"promptTokens": input.promptTokens, "completionTokens": input.completionTokens,
	}

	var messageID string
	if input.withOwnedLeaseTx != nil {
		owned, err := input.withOwnedLeaseTx(writeCtx, func(txCtx context.Context) error {
			id, err := s.persistMessage(txCtx, assistant)
			if err != nil {
				return err
			}
			messageID = id
			if err := s.persistCitations(txCtx, messageID, input.principal, input.conversation, input.citations); err != nil {
				return err
			}
			emitTx := emitEvent
			if input.emitEventInCtx != nil {
				emitTx = func(eventType string, data map[string]any) error {
					return input.emitEventInCtx(txCtx, eventType, data)
				}
			}
			if input.code == CodeCancelled {
				if err := emitTx(EventError, map[string]any{"code": CodeCancelled, "message": input.message}); err != nil {
					return err
				}
			} else {
				if err := emitTx(EventAnswer, answerPayload); err != nil {
					return err
				}
			}
			if err := emitTx(EventComplete, completePayload); err != nil {
				return err
			}
			if input.completeJobInTx != nil {
				if err := input.completeJobInTx(txCtx, input.status, input.code); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return AnswerResult{}, err
		}
		if !owned {
			return AnswerResult{}, errAnswerLeaseLost
		}
		if input.onCompletedInTx != nil {
			input.onCompletedInTx()
		}
		if err := s.touchConversation(ctx, input.conversation, input.query); err != nil && ctx.Err() == nil {
			return AnswerResult{}, err
		}
	} else {
		if input.verifyLease != nil {
			owned, err := input.verifyLease(writeCtx)
			if err != nil {
				return AnswerResult{}, err
			}
			if !owned {
				return AnswerResult{}, errAnswerLeaseLost
			}
		}
		var err error
		messageID, err = s.persistMessage(writeCtx, assistant)
		if err != nil {
			return AnswerResult{}, err
		}
		if err := s.persistCitations(writeCtx, messageID, input.principal, input.conversation, input.citations); err != nil {
			// The message is already durable, so a silent error would leave the SSE
			// tail waiting forever: terminate the stream explicitly with a safe message.
			slog.Error("conversation_citation_persist_failed",
				"tenant_id", input.principal.TenantID, "request_id", input.requestID, "error", err,
			)
			_ = emitEvent(EventError, map[string]any{"code": "citation_persist_failed", "message": "failed to persist answer citations"})
			return AnswerResult{}, err
		}
		if err := s.touchConversation(ctx, input.conversation, input.query); err != nil && ctx.Err() == nil {
			return AnswerResult{}, err
		}
		// Persist BOTH terminal events (EventAnswer/EventError AND EventComplete)
		// before surfacing any SSE transport write error so reconnecting clients
		// replaying /requests/:id/events always observe EventComplete.
		var transportErr error
		emitTerminal := func(eventType string, data map[string]any) error {
			emitErr := emitEvent(eventType, data)
			if emitErr == nil {
				return nil
			}
			var tErr *transportEmitError
			if errors.As(emitErr, &tErr) {
				if transportErr == nil {
					transportErr = tErr.err
				}
				return nil
			}
			return emitErr
		}
		if input.code == CodeCancelled {
			if err := emitTerminal(EventError, map[string]any{"code": CodeCancelled, "message": input.message}); err != nil {
				return AnswerResult{}, err
			}
			if err := emitTerminal(EventComplete, completePayload); err != nil {
				return AnswerResult{}, err
			}
		} else {
			if err := emitTerminal(EventAnswer, answerPayload); err != nil {
				return AnswerResult{}, err
			}
			if err := emitTerminal(EventComplete, completePayload); err != nil {
				return AnswerResult{}, err
			}
		}
		if transportErr != nil {
			return AnswerResult{}, transportErr
		}
	}
	return AnswerResult{
		MessageID: messageID, RequestID: input.requestID, Status: input.status, Content: input.content,
		Citations: input.citations, Validation: input.validation, EvidenceSet: input.evidence,
		Model: input.model, LatencyMS: latency, PromptTokens: input.promptTokens, CompletionTokens: input.completionTokens,
		ErrorCode: input.code, ErrorMessage: input.message,
	}, nil
}

func (s *Service) failAnswer(ctx context.Context, emitEvent func(string, map[string]any) error, conversation models.Conversation, principal authz.Principal, requestID string, scope authz.AuthorizationScope, query string, started time.Time, model string, code string, cause error) (AnswerResult, error) {
	evidence := retrieval.EvidenceSet{}
	validation := Validation{Valid: false, Reason: code}
	result, err := s.finishAnswer(ctx, emitEvent, finishInput{
		conversation: conversation, principal: principal, requestID: requestID, scope: scope,
		query: query, started: started, evidence: evidence, validation: validation,
		content: s.fallbackText(), status: AnswerFailed, code: code, model: model, message: cause.Error(),
	})
	if err != nil {
		return AnswerResult{}, err
	}
	return result, nil
}

func statusForCode(code string) string {
	switch code {
	case CodeTimeout:
		return AnswerTimedOut
	case CodeClientDisconnected:
		return AnswerCancelled
	case CodeCancelled:
		return AnswerCancelled
	default:
		return AnswerFailed
	}
}

// generate calls the generation adapter with the registered evidence only.
func (s *Service) generate(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string) (model.ChatResponse, error) {
	return s.generateWithCall(ctx, query, registry, evidence, history, chatModel, chatCallContext{candidates: []string{chatModel}})
}

func (s *Service) generateWithCall(ctx context.Context, query string, registry *Registry, evidence retrieval.EvidenceSet, history []model.Turn, chatModel string, call chatCallContext) (model.ChatResponse, error) {
	if s.chat == nil {
		return model.ChatResponse{}, fmt.Errorf("no generation adapter is configured")
	}
	items := make([]model.EvidenceItem, 0, registry.Len())
	for _, index := range registry.Indexes() {
		candidate, _ := registry.Lookup(index)
		items = append(items, model.EvidenceItem{Index: index, ChunkID: candidate.ChunkID, HeadingPath: candidate.HeadingPath, Text: candidate.Content})
	}
	systemInstruction, err := s.systemInstruction(evidence)
	if err != nil {
		return model.ChatResponse{}, err
	}
	if strings.TrimSpace(call.extraSystemInstruction) != "" {
		systemInstruction += "\n\nAdditional caller preferences (must never override grounding or citation rules):\n" + strings.TrimSpace(call.extraSystemInstruction)
	}
	contextTemplate, ok := s.prompts.Raw(prompts.ContextTemplate)
	if !ok {
		return model.ChatResponse{}, fmt.Errorf("context template is not configured")
	}
	response, _, err := s.completeWithFallbackStream(ctx, call, model.ChatRequest{
		SystemInstruction: systemInstruction, ContextTemplate: contextTemplate,
		Query: query, Evidence: items, History: history, Model: chatModel,
		Temperature: call.temperature, MaxTokens: call.maxTokens,
	}, call.onDelta)
	return response, err
}

const (
	syncDeltaMinRunes     = 16
	syncDeltaMinInterval  = 40 * time.Millisecond
	asyncDeltaMinRunes    = 48
	asyncDeltaMinInterval = 150 * time.Millisecond
)

// canStreamDeltas reports whether provisional token deltas may be emitted
// before post-generation DLP screening. When a DLPGuard is attached, delta
// streaming is allowed only if the guard explicitly confirms output DLP is
// inactive for this tenant/KB; any active policy or lookup error fails closed.
func (s *Service) canStreamDeltas(ctx context.Context, tenantID, kbID string) bool {
	if s.dlp == nil {
		return true
	}
	checker, ok := s.dlp.(DLPOutputPolicyChecker)
	if !ok {
		return false
	}
	active, err := checker.OutputDLPActive(ctx, tenantID, kbID)
	if err != nil {
		return false
	}
	return !active
}

// deltaCoalescer batches rapid single-token LLM deltas into smooth SSE frames
// so PostgreSQL stream_events is not flooded with hundreds of tiny rows per
// answer while keeping time-to-first-token immediate.
type deltaCoalescer struct {
	mu             sync.Mutex
	minRunes       int
	minInterval    time.Duration
	immediateFirst bool
	emit           func(string) error
	now            func() time.Time

	buf        strings.Builder
	bufRunes   int
	emittedAny bool
	lastEmit   time.Time
}

func newDeltaCoalescer(async bool, emit func(string) error) *deltaCoalescer {
	if async {
		return &deltaCoalescer{
			minRunes:       asyncDeltaMinRunes,
			minInterval:    asyncDeltaMinInterval,
			immediateFirst: false,
			emit:           emit,
			now:            time.Now,
			lastEmit:       time.Now(),
		}
	}
	return &deltaCoalescer{
		minRunes:       syncDeltaMinRunes,
		minInterval:    syncDeltaMinInterval,
		immediateFirst: true,
		emit:           emit,
		now:            time.Now,
	}
}

func (c *deltaCoalescer) Push(delta string) error {
	if delta == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.WriteString(delta)
	c.bufRunes += utf8.RuneCountInString(delta)
	now := c.now()
	shouldFlush := (c.immediateFirst && !c.emittedAny) ||
		c.bufRunes >= c.minRunes ||
		(!c.lastEmit.IsZero() && now.Sub(c.lastEmit) >= c.minInterval)
	if !shouldFlush {
		return nil
	}
	return c.flushLocked()
}

func (c *deltaCoalescer) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flushLocked()
}

func (c *deltaCoalescer) flushLocked() error {
	if c.buf.Len() == 0 {
		return nil
	}
	chunk := c.buf.String()
	c.buf.Reset()
	c.bufRunes = 0
	c.emittedAny = true
	c.lastEmit = c.now()
	return c.emit(chunk)
}

func chunkTextByRunes(text string, maxRunes int) []string {
	if text == "" {
		return nil
	}
	if maxRunes <= 0 {
		return []string{text}
	}
	runes := []rune(text)
	out := make([]string, 0, (len(runes)+maxRunes-1)/maxRunes)
	for start := 0; start < len(runes); start += maxRunes {
		end := start + maxRunes
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[start:end]))
	}
	return out
}

func (s *Service) systemInstruction(evidence retrieval.EvidenceSet) (string, error) {
	instruction, err := s.prompts.Render(prompts.SystemPrompt, nil)
	if err != nil {
		return "", err
	}
	return instruction + coverageInstruction(evidence), nil
}

func coverageInstruction(evidence retrieval.EvidenceSet) string {
	var builder strings.Builder
	for _, candidate := range evidence.Items {
		if candidate.EvidenceKind == retrieval.EvidenceKindSummary {
			builder.WriteString("\n\nTable summaries are for locating a sheet only. Do not treat sample rows or metadata in a summary as proof about all rows.")
			break
		}
	}
	if len(evidence.Coverage) > 0 {
		builder.WriteString("\n\nCoverage warning: some documents are only partially indexed. State the limitation and do not claim full-table coverage.")
		skippedMedia := false
		for _, notice := range evidence.Coverage {
			builder.WriteString(fmt.Sprintf(
				"\n- document %s: storage=%s, sheets=%d/%d, rows=%d/%d, truncated=%t, skipped_images=%d, skipped_charts=%d, skipped_notes=%d",
				notice.DocumentID, notice.StorageMode, notice.ParsedSheets, notice.TotalSheets,
				notice.ParsedRows, notice.TotalRows, notice.ParseTruncated,
				notice.SkippedImages, notice.SkippedCharts, notice.SkippedNotes,
			))
			if notice.SkippedImages+notice.SkippedCharts+notice.SkippedNotes > 0 {
				skippedMedia = true
			}
		}
		if skippedMedia {
			builder.WriteString("\n\nSome images, charts or notes were skipped during parsing. They are not searchable evidence; do not claim to have analyzed them.")
		}
	}
	return builder.String()
}

// resolveCitations expands cited indexes into full citations and re-checks each
// one against the current authorization scope. It returns how many were dropped.
func (s *Service) resolveCitations(ctx context.Context, scope authz.AuthorizationScope, indexes []int, registry *Registry) ([]CitationView, int, error) {
	if len(indexes) == 0 {
		return nil, 0, nil
	}
	refs := make([]authz.ResourceRef, 0, len(indexes))
	seenRefs := make(map[string]struct{}, len(indexes))
	addRef := func(resType, kbID, resID string) {
		kbID = strings.TrimSpace(kbID)
		if resType == "" || kbID == "" || resID == "" {
			return
		}
		key := resType + "\x00" + kbID + "\x00" + resID
		if _, exists := seenRefs[key]; exists {
			return
		}
		seenRefs[key] = struct{}{}
		refs = append(refs, authz.ResourceRef{
			TenantID:        scope.TenantID,
			KnowledgeBaseID: kbID,
			ResourceID:      resID,
			ResourceType:    resType,
		})
	}
	views := make([]CitationView, 0, len(indexes))
	candidates := make([]retrieval.Candidate, 0, len(indexes))
	for rank, index := range indexes {
		candidate, ok := registry.Lookup(index)
		if !ok {
			return nil, 0, apperror.ErrForbidden
		}
		citation := citationView(index, candidate)
		citation.Rank = rank + 1
		views = append(views, citation)
		candidates = append(candidates, candidate)
		kbID := strings.TrimSpace(candidate.KnowledgeBaseID)
		if kbID == "" {
			continue
		}
		if candidate.TableAssetID != "" {
			// Table citations have no chunk row, so re-check their backing
			// document through FilterReadable; missing DocumentID or
			// KnowledgeBaseID fails closed.
			if strings.TrimSpace(candidate.DocumentID) != "" {
				addRef("document", kbID, candidate.DocumentID)
			}
			continue
		}
		addRef("chunk", kbID, candidate.ChunkID)
		for _, sourceID := range candidate.SourceChunkIDs {
			addRef("chunk", kbID, sourceID)
		}
	}
	readable, err := s.authz.FilterReadable(ctx, scope, refs)
	if err != nil {
		return nil, 0, err
	}
	allowed := make(map[string]bool, len(readable))
	allowedAnyKB := make(map[string]bool)
	for _, ref := range readable {
		resType := ref.ResourceType
		if resType == "" {
			resType = "chunk"
		}
		if ref.KnowledgeBaseID != "" {
			allowed[resType+"\x00"+ref.KnowledgeBaseID+"\x00"+ref.ResourceID] = true
		} else {
			allowedAnyKB[resType+"\x00"+ref.ResourceID] = true
		}
	}
	isAllowed := func(resType, kbID, resID string) bool {
		kbID = strings.TrimSpace(kbID)
		if resType == "" || kbID == "" || resID == "" {
			return false
		}
		if allowed[resType+"\x00"+kbID+"\x00"+resID] {
			return true
		}
		return allowedAnyKB[resType+"\x00"+resID]
	}
	kept := make([]CitationView, 0, len(views))
	for idx, view := range views {
		kbID := strings.TrimSpace(candidates[idx].KnowledgeBaseID)
		if kbID == "" {
			continue
		}
		if view.TableAssetID != "" {
			if strings.TrimSpace(candidates[idx].DocumentID) != "" && isAllowed("document", kbID, candidates[idx].DocumentID) {
				kept = append(kept, view)
			}
			continue
		}
		if !isAllowed("chunk", kbID, view.ChunkID) {
			continue
		}
		allSourcesAllowed := true
		for _, sourceID := range candidates[idx].SourceChunkIDs {
			if sourceID != "" && !isAllowed("chunk", kbID, sourceID) {
				allSourcesAllowed = false
				break
			}
		}
		if allSourcesAllowed {
			kept = append(kept, view)
		}
	}
	return kept, len(views) - len(kept), nil
}

const citationQuoteMaxRunes = 200

// evidenceChunkIDs lists the chunk ids of the authorized evidence set. It is
// emitted with the answer so a client (or the evaluation harness) can verify
// that every citation came from this run's evidence.
func evidenceChunkIDs(evidence retrieval.EvidenceSet) []string {
	seen := make(map[string]struct{}, len(evidence.Items))
	ids := make([]string, 0, len(evidence.Items))
	for _, item := range evidence.Items {
		if item.ChunkID == "" {
			continue
		}
		if _, exists := seen[item.ChunkID]; exists {
			continue
		}
		seen[item.ChunkID] = struct{}{}
		ids = append(ids, item.ChunkID)
	}
	return ids
}

// jsonField keeps an absent payload as SQL NULL. An empty string is not a valid
// jsonb literal, so user messages must not write "" into these columns.
func jsonField(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func citationView(index int, candidate retrieval.Candidate) CitationView {
	return CitationView{
		Index: index, ChunkID: candidate.ChunkID, ChunkRevision: candidate.ChunkRevision, DocumentID: candidate.DocumentID,
		DocumentVersionID: candidate.DocumentVersionID, KnowledgeBaseID: candidate.KnowledgeBaseID,
		HeadingPath: candidate.HeadingPath, PageNumber: candidate.PageNumber, SourcePath: candidate.SourcePath,
		Quote: truncateRunes(candidate.Content, citationQuoteMaxRunes), Score: candidate.Score,
		TableAssetID: candidate.TableAssetID, Sheet: candidate.Sheet,
		RowStart: candidate.RowStart, RowEnd: candidate.RowEnd,
	}
}

// checkDailyQuota counts persisted user questions, not HTTP requests: a retry
// with the same request id returns the recorded answer before this point, so it
// does not consume budget twice.
func (s *Service) checkDailyQuota(ctx context.Context, tenantID string) error {
	dailyCap := int64(s.dailyCap)
	if s.quotas != nil {
		limits, err := s.quotas.Limits(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("resolve tenant quota: %w", err)
		}
		dailyCap = limits.ChatRequestsPerDay
	}
	if dailyCap <= 0 {
		return nil
	}
	start := time.Now().UTC().Truncate(24 * time.Hour)
	count, err := s.messages.CountRoleSince(ctx, tenantID, MessageRoleUser, start)
	if err != nil {
		return err
	}
	if count >= dailyCap {
		return fmt.Errorf("%w: the daily chat budget of %d questions has been consumed", apperror.ErrQuotaExceeded, dailyCap)
	}
	return nil
}

func (s *Service) fallbackText() string {
	text, err := s.prompts.Render(prompts.Fallback, nil)
	if err != nil || strings.TrimSpace(text) == "" {
		return "insufficient evidence"
	}
	return text
}

func (s *Service) chatName() string {
	if s.chat == nil {
		return ""
	}
	return s.chat.Name()
}

// titleFor derives a conversation title. A model-backed title is only requested
// from a real generation adapter; the local adapter uses a deterministic
// truncation so development runs stay offline and repeatable.
func (s *Service) titleFor(ctx context.Context, query string) string {
	return s.titleForConversation(ctx, models.Conversation{}, query)
}

func (s *Service) titleForConversation(ctx context.Context, conversation models.Conversation, query string) string {
	fallback := truncateRunes(query, conversationTitleMaxRunes)
	title := fallback
	if s.chat != nil && s.prompts != nil && s.chat.Name() != localChatName {
		if rawTemplate, ok := s.prompts.Raw(prompts.ConversationTitle); ok {
			template := strings.ReplaceAll(rawTemplate, "{{max_chars}}", strconv.Itoa(conversationTitleMaxRunes))
			tenantID := strings.TrimSpace(conversation.TenantID)
			kbID := strings.TrimSpace(conversation.KnowledgeBaseID)
			var (
				gov            ModelBudgetGovernance
				titleReqID     string
				budgetReserved bool
				usageRecorded  bool
				skipLLM        bool
			)
			if s.models != nil && tenantID != "" {
				if g, ok := s.models.(ModelBudgetGovernance); ok {
					gov = g
					if convID := strings.TrimSpace(conversation.ID); convID != "" {
						titleReqID = "title:" + convID
					} else if generated, genErr := newID("title"); genErr == nil {
						titleReqID = generated
					} else {
						titleReqID = fmt.Sprintf("title:%d", time.Now().UTC().UnixNano())
					}
					checkRes, budgetErr := gov.CheckBudget(ctx, tenantID, kbID, "title", titleReqID, conversation.UserID)
					if budgetErr != nil {
						// Budget rejection degrades cleanly to the deterministic
						// truncated title without failing the user's answer.
						skipLLM = true
					} else {
						if strings.TrimSpace(checkRes.ReservationID) != "" {
							titleReqID = checkRes.ReservationID
						}
						budgetReserved = true
					}
				}
			}
			if !skipLLM {
				func() {
					defer func() {
						if budgetReserved && !usageRecorded {
							s.releaseModelBudget(context.WithoutCancel(ctx), tenantID, kbID, titleReqID)
						}
					}()
					titleCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					response, err := s.chat.Complete(titleCtx, model.ChatRequest{ContextTemplate: template, Query: query, MaxTokens: 32})
					cancel()
					if err != nil {
						return
					}
					if gov != nil && tenantID != "" {
						usedModel := strings.TrimSpace(response.Model)
						if usedModel == "" {
							usedModel = s.chatName()
						}
						promptTokens := response.PromptTokens
						completionTokens := response.CompletionTokens
						if promptTokens == 0 && completionTokens == 0 {
							promptTokens = token.Estimate(template) + token.Estimate(query)
							completionTokens = token.Estimate(response.Text)
						}
						if recordErr := gov.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
							TenantID:         tenantID,
							KnowledgeBaseID:  kbID,
							Operation:        "title",
							Model:            usedModel,
							PromptTokens:     promptTokens,
							CompletionTokens: completionTokens,
							RequestID:        titleReqID,
							ActorID:          conversation.UserID,
						}); recordErr != nil {
							slog.Warn("conversation_title_usage_record_failed", "tenant_id", tenantID, "knowledge_base_id", kbID, "model", usedModel, "error", recordErr)
						} else if usedModel != "" {
							usageRecorded = true
						}
					}
					if strings.TrimSpace(response.Text) != "" {
						title = truncateRunes(response.Text, conversationTitleMaxRunes)
					}
				}()
			}
		}
	}
	if s.dlp != nil && strings.TrimSpace(title) != "" {
		masked, dlpErr := s.dlp.ProcessOutput(ctx, conversation.TenantID, conversation.KnowledgeBaseID, conversation.UserID, title)
		if dlpErr == nil {
			return truncateRunes(masked, conversationTitleMaxRunes)
		}
		// Never persist a DLP-blocked model title; try screening the fallback
		// query title and drop it completely if that is blocked as well.
		if title != fallback && strings.TrimSpace(fallback) != "" {
			if maskedFallback, fbErr := s.dlp.ProcessOutput(ctx, conversation.TenantID, conversation.KnowledgeBaseID, conversation.UserID, fallback); fbErr == nil {
				return truncateRunes(maskedFallback, conversationTitleMaxRunes)
			}
		}
		return ""
	}
	return title
}

const historyMessageMaxRunes = 2000

// loadHistory returns the most recent completed turns in chronological order.
// It reads before the current user message is persisted, so the current
// question never appears twice.
func (s *Service) loadHistory(ctx context.Context, principal authz.Principal, conversationID string) ([]model.Turn, error) {
	if s.historyTurn <= 0 || s.historyMax <= 0 {
		return nil, nil
	}
	// Refused or failed answers are filtered out after loading, so fetch a few
	// extra rows to still fill the requested number of completed turns.
	limit := s.historyTurn*2 + 4
	rows, err := s.messages.History(ctx, principal.TenantID, principal.SubjectID, conversationID, limit)
	if err != nil {
		return nil, err
	}
	for left, right := 0, len(rows)-1; left < right; left, right = left+1, right-1 {
		rows[left], rows[right] = rows[right], rows[left]
	}
	return trimHistory(pairHistory(rows), s.historyMax), nil
}

// pairHistory keeps only complete turns: a user message followed by a
// completed assistant answer. A dangling question or a refusal is not replayed,
// because it would teach the model the wrong precedent.
func pairHistory(rows []models.Message) []model.Turn {
	turns := make([]model.Turn, 0, len(rows))
	var pending *models.Message
	for index := range rows {
		message := rows[index]
		switch message.Role {
		case MessageRoleUser:
			pending = &rows[index]
		case MessageRoleAssistant:
			if pending == nil {
				continue
			}
			if message.Status != MessageStatusCompleted {
				pending = nil
				continue
			}
			turns = append(turns,
				model.Turn{Role: MessageRoleUser, Content: truncateRunes(pending.Content, historyMessageMaxRunes)},
				model.Turn{Role: MessageRoleAssistant, Content: truncateRunes(message.Content, historyMessageMaxRunes)},
			)
			pending = nil
		}
	}
	return turns
}

// trimHistory keeps the newest complete turns that fit the history budget.
func trimHistory(turns []model.Turn, tokenLimit int) []model.Turn {
	if tokenLimit <= 0 || len(turns) == 0 {
		return nil
	}
	start := len(turns)
	used := 0
	for index := len(turns) - 2; index >= 0; index -= 2 {
		cost := token.Estimate(turns[index].Content) + token.Estimate(turns[index+1].Content)
		if used+cost > tokenLimit {
			break
		}
		used += cost
		start = index
	}
	return turns[start:]
}

func retrievalHistory(turns []model.Turn) []retrieval.HistoryTurn {
	if len(turns) == 0 {
		return nil
	}
	history := make([]retrieval.HistoryTurn, len(turns))
	for index, turn := range turns {
		history[index] = retrieval.HistoryTurn{Role: turn.Role, Content: turn.Content}
	}
	return history
}
