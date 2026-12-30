package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/status"
)

// Async answer job states. They describe durable hand-off, not the answer:
// a job is COMPLETED once a terminal assistant message exists, even when that
// message is a refusal or a timeout. FAILED means no terminal answer was
// produced (lost worker, denied scope, queue unavailable).
const (
	AnswerJobQueued    = status.AnswerQueued
	AnswerJobRunning   = status.AnswerRunning
	AnswerJobCompleted = status.AnswerCompleted
	AnswerJobFailed    = status.Failed
)

// errAnswerJobNotVisible is returned when a worker consumes the Asynq task
// before the API transaction that wrote the answer_jobs row has committed
// (for example when an explicit request transaction is still open). Returning
// this error lets Asynq retry instead of silently acking the task.
var errAnswerJobNotVisible = errors.New("answer job is not visible yet")

// PreparedAnswer is the API-side result of accepting one question. Existing is
// set for an idempotent retry; the caller should replay the recorded answer
// instead of waiting for a new terminal event.
type PreparedAnswer struct {
	RequestID string
	Existing  *AnswerResult
}

// AsyncEnabled reports whether POST /sessions/:id/messages should enqueue work.
func (s *Service) AsyncEnabled() bool { return s.async }

// PrepareAnswer performs the pre-flight checks, records the question and the
// first three stream events, and enqueues exactly one generation job. The user
// message and events are written only by the request that creates the job, so a
// concurrent retry cannot duplicate them.
func (s *Service) PrepareAnswer(ctx context.Context, principal authz.Principal, input AskInput) (PreparedAnswer, error) {
	if s.answers == nil {
		return PreparedAnswer{}, fmt.Errorf("async answer publisher is not configured")
	}
	prepared, existing, err := s.prepare(ctx, principal, input)
	if err != nil {
		return PreparedAnswer{}, err
	}
	if existing != nil {
		return PreparedAnswer{RequestID: prepared.requestID, Existing: existing}, nil
	}
	job, created, err := s.ensureAnswerJob(ctx, prepared)
	if err != nil {
		return PreparedAnswer{}, err
	}
	if !created {
		// The answer may have landed between the pre-flight lookup and the
		// insert; otherwise an active job is already generating it.
		if recorded, ok, loadErr := s.loadAnswer(ctx, principal, prepared.conversation.ID, prepared.requestID); loadErr != nil {
			return PreparedAnswer{}, loadErr
		} else if ok {
			return PreparedAnswer{RequestID: prepared.requestID, Existing: &recorded}, nil
		}
		if job.Status != AnswerJobFailed {
			return PreparedAnswer{RequestID: prepared.requestID}, nil
		}
		if err := s.requeueAnswerJob(ctx, &job); err != nil {
			return PreparedAnswer{}, err
		}
	} else {
		if _, err := s.persistMessage(ctx, models.Message{
			ConversationID: prepared.conversation.ID, TenantID: principal.TenantID, KnowledgeBaseID: prepared.conversation.KnowledgeBaseID,
			UserID: principal.SubjectID, RequestID: prepared.requestID, Role: MessageRoleUser, Content: prepared.query,
			Status: MessageStatusCompleted, AuthorizationScopeVersion: prepared.scope.ACLVersion,
		}); err != nil {
			return PreparedAnswer{}, s.abortAnswerJob(ctx, &job, CodeQueueUnavailable, err)
		}
		emit := s.jobEvents(ctx, &job, nil)
		for _, event := range []struct {
			eventType string
			data      map[string]any
		}{
			{EventStatus, map[string]any{"state": AnswerReceived}},
			{EventStatus, map[string]any{"state": AnswerAuthorized, "scope": prepared.scope.ACLVersion, "knowledgeBaseId": prepared.conversation.KnowledgeBaseID}},
			{EventStatus, map[string]any{"state": AnswerPlanned, "intent": retrieval.IntentFact, "mode": retrieval.ModeEvidence}},
		} {
			if err := emit(event.eventType, event.data); err != nil {
				return PreparedAnswer{}, s.abortAnswerJob(ctx, &job, CodeQueueUnavailable, err)
			}
		}
	}
	timeout := int(s.timeout / time.Second)
	if err := s.answers.PublishAnswer(ctx, tasks.Answer{
		SchemaVersion: tasks.SchemaAnswer, JobID: job.ID, TenantID: job.TenantID, SubjectID: job.UserID,
		ConversationID: job.ConversationID, RequestID: job.RequestID,
		SessionOverride: prepared.sessionOverride, TagIDs: prepared.tagIDs, TimeoutSeconds: timeout,
		TraceParent: observability.InjectTraceParent(ctx),
	}); err != nil {
		return PreparedAnswer{}, s.abortAnswerJob(ctx, &job, CodeQueueUnavailable, fmt.Errorf("enqueue answer job: %w", err))
	}
	return PreparedAnswer{RequestID: job.RequestID}, nil
}

// RunAnswer executes one queued answer job. It is safe to call more than once:
// the conditional claim admits one worker at a time, and a recorded answer is
// returned without a second model call.
func (s *Service) RunAnswer(ctx context.Context, task tasks.Answer) error {
	if strings.TrimSpace(task.JobID) == "" || strings.TrimSpace(task.TenantID) == "" {
		return fmt.Errorf("answer task is missing its job identity")
	}
	job, claimed, err := s.claimAnswerJob(ctx, task)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	principal := authz.Principal{SubjectID: task.SubjectID, TenantID: task.TenantID}
	if recorded, ok, err := s.loadAnswer(ctx, principal, task.ConversationID, task.RequestID); err != nil {
		return s.releaseAnswerJob(ctx, &job, err)
	} else if ok {
		return s.completeAnswerJob(ctx, &job, recorded.Status, recorded.ErrorCode)
	}
	conversation, err := s.loadConversation(ctx, principal, task.ConversationID)
	if err != nil {
		return s.failAnswerJob(ctx, &job, CodeForbidden, err)
	}
	stored, err := decodeAuthorizationScope(job.ScopeJSON)
	if err != nil {
		return s.failAnswerJob(ctx, &job, CodeForbidden, err)
	}
	// Rebuild the scope from current membership and intersect it with the scope
	// recorded at acceptance. A revoked membership or API-key grant therefore
	// narrows the worker's access instead of being replayed from the queue.
	fresh, err := s.authorizedKnowledgeBase(ctx, principal, conversation.KnowledgeBaseID)
	if err != nil {
		return s.failAnswerJob(ctx, &job, CodeForbidden, err)
	}
	scope := intersectAuthorizationScope(fresh, stored)
	if !containsString(scope.KnowledgeBaseIDs, conversation.KnowledgeBaseID) {
		return s.failAnswerJob(ctx, &job, CodeForbidden, apperror.ErrForbidden)
	}
	if err := s.checkModelBudget(ctx, principal, conversation.KnowledgeBaseID, task.RequestID); err != nil {
		if errors.Is(err, apperror.ErrQuotaExceeded) {
			return s.failAnswerJob(ctx, &job, apperror.CodeQuotaExceeded, err)
		}
		return s.releaseAnswerJob(ctx, &job, err)
	}
	plan, err := s.resolveChatRoute(ctx, principal.TenantID, conversation.KnowledgeBaseID)
	if err != nil {
		return s.releaseAnswerJob(ctx, &job, err)
	}
	chatModel := ""
	if len(plan.Candidates) > 0 {
		chatModel = plan.Candidates[0]
	}
	answerModel := chatModel
	if strings.TrimSpace(answerModel) == "" {
		answerModel = s.chatName()
	}
	history, err := s.loadHistory(ctx, principal, conversation.ID)
	if err != nil {
		history = nil
	}
	query := s.conversationQuery(ctx, job, task)
	if strings.TrimSpace(query) == "" {
		return s.failAnswerJob(ctx, &job, CodeJobInvalid, fmt.Errorf("answer job has no recorded question"))
	}
	prepared := preparedAnswer{
		conversation: conversation, principal: principal, scope: scope,
		requestID: task.RequestID, query: query, sessionOverride: task.SessionOverride,
		tagIDs:  normalizeAskTagIDs(task.TagIDs),
		history: history, chatModel: chatModel, chatCandidates: plan.Candidates,
		primaryChatModel: plan.Primary, preFlightFrom: plan.PreFlightFrom, preFlightReason: plan.PreFlightReason,
		answerModel: answerModel, started: time.Now(),
	}
	result, execErr := s.execute(ctx, prepared, s.jobEvents(ctx, &job, nil))
	if execErr != nil {
		return s.releaseAnswerJob(ctx, &job, execErr)
	}
	return s.completeAnswerJob(ctx, &job, result.Status, result.ErrorCode)
}

// conversationQuery reads the question back from the user message persisted by
// PrepareAnswer. The queue payload intentionally does not carry prompt text.
func (s *Service) conversationQuery(ctx context.Context, job models.AnswerJob, task tasks.Answer) string {
	content, ok, err := s.messages.LatestQuestion(ctx, job.TenantID, job.UserID, task.ConversationID, task.RequestID)
	if err != nil || !ok {
		return ""
	}
	return content
}

// SweepStaleAnswers fails jobs whose worker lease expired and appends a terminal
// error to their event stream, so an SSE tail (or a reconnect) always ends.
func (s *Service) SweepStaleAnswers(ctx context.Context, now time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.jobs.SweepStale(ctx, now, limit)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		job := models.AnswerJob{ID: row.ID, TenantID: row.TenantID, UserID: row.UserID, RequestID: row.RequestID}
		emit := s.jobEvents(ctx, &job, nil)
		_ = emit(EventError, map[string]any{"code": CodeWorkerLost, "message": "the worker lease expired before the answer completed"})
		_ = emit(EventComplete, map[string]any{"status": AnswerFailed, "code": CodeWorkerLost})
	}
	return int64(len(rows)), nil
}

// FailAnswerJob is the terminal hook for a queue task whose retry budget is
// spent. A job that already reached a terminal state is left alone.
func (s *Service) FailAnswerJob(ctx context.Context, jobID, code, message string) error {
	if strings.TrimSpace(jobID) == "" {
		return nil
	}
	job, err := s.jobs.Load(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Status == AnswerJobCompleted || job.Status == AnswerJobFailed {
		return nil
	}
	return s.failAnswerJob(ctx, &job, code, errors.New(message))
}

func (s *Service) ensureAnswerJob(ctx context.Context, prepared preparedAnswer) (models.AnswerJob, bool, error) {
	jobID, err := newID("job")
	if err != nil {
		return models.AnswerJob{}, false, err
	}
	scope, err := json.Marshal(prepared.scope)
	if err != nil {
		return models.AnswerJob{}, false, fmt.Errorf("marshal answer scope: %w", err)
	}
	value := string(scope)
	job := models.AnswerJob{
		ID: jobID, TenantID: prepared.principal.TenantID, UserID: prepared.principal.SubjectID,
		ConversationID: prepared.conversation.ID, RequestID: prepared.requestID,
		Status: AnswerJobQueued, ScopeJSON: &value,
	}
	return s.jobs.CreateOrLoad(ctx, job)
}

// claimAnswerJob admits one worker per job and renews the lease atomically.
func (s *Service) claimAnswerJob(ctx context.Context, task tasks.Answer) (models.AnswerJob, bool, error) {
	now := time.Now()
	job, claimed, err := s.jobs.Claim(ctx, task.JobID, task.TenantID, now.Add(s.leaseTTL), now)
	if err != nil {
		return models.AnswerJob{}, false, err
	}
	if claimed {
		return job, true, nil
	}
	exists, err := s.jobs.Exists(ctx, task.JobID, task.TenantID)
	if err != nil {
		return models.AnswerJob{}, false, err
	}
	if !exists {
		return models.AnswerJob{}, false, errAnswerJobNotVisible
	}
	return models.AnswerJob{}, false, nil
}

func (s *Service) requeueAnswerJob(ctx context.Context, job *models.AnswerJob) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, map[string]any{
		"status": AnswerJobQueued, "lease_owner": "", "lease_until": nil, "error_code": "", "updated_at": time.Now(),
	}); err != nil {
		return fmt.Errorf("requeue answer job: %w", err)
	}
	job.Status = AnswerJobQueued
	job.LeaseOwner = ""
	job.LeaseUntil = nil
	job.ErrorCode = ""
	return nil
}

func (s *Service) releaseAnswerJob(ctx context.Context, job *models.AnswerJob, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, map[string]any{
		"status": AnswerJobQueued, "lease_owner": "", "lease_until": nil,
		"error_code": CodeWorkerError, "updated_at": time.Now(),
	}); err != nil {
		return fmt.Errorf("release answer job %s: %w (original: %v)", job.ID, err, cause)
	}
	return cause
}

func (s *Service) completeAnswerJob(ctx context.Context, job *models.AnswerJob, answerStatus, code string) error {
	status := AnswerJobCompleted
	switch answerStatus {
	case AnswerFailed, AnswerTimedOut, AnswerCancelled:
		status = AnswerJobFailed
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, map[string]any{
		"status": status, "error_code": code, "lease_owner": "", "lease_until": nil, "updated_at": time.Now(),
	}); err != nil {
		return fmt.Errorf("complete answer job %s: %w", job.ID, err)
	}
	return nil
}

// abortAnswerJob marks a job failed after the request could not enqueue or
// record its pre-flight work. It returns the original error.
func (s *Service) abortAnswerJob(ctx context.Context, job *models.AnswerJob, code string, cause error) error {
	_ = s.failAnswerJob(ctx, job, code, cause)
	return cause
}

// failAnswerJob records a terminal failure and appends the terminal events the
// SSE tail waits for. Event failures are best effort: the job row is the
// durable signal.
func (s *Service) failAnswerJob(ctx context.Context, job *models.AnswerJob, code string, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, map[string]any{
		"status": AnswerJobFailed, "error_code": code, "lease_owner": "", "lease_until": nil, "updated_at": time.Now(),
	}); err != nil {
		return fmt.Errorf("fail answer job %s: %w", job.ID, err)
	}
	emit := s.jobEvents(ctx, job, nil)
	_ = emit(EventError, map[string]any{"code": code, "message": cause.Error()})
	_ = emit(EventComplete, map[string]any{"status": AnswerFailed, "code": code})
	return nil
}

// jobEvents appends events at the job's shared sequence. emit is nil for worker
// runs; the HTTP tail replays the persisted rows.
func (s *Service) jobEvents(ctx context.Context, job *models.AnswerJob, emit Emitter) func(string, map[string]any) error {
	return func(eventType string, data map[string]any) error {
		sequenceCtx := ctx
		cancel := func() {}
		// A canceled client or shutting-down worker must still allocate the
		// terminal sequence: the durable answer is already being written.
		if eventType == EventAnswer || eventType == EventComplete || eventType == EventError {
			sequenceCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
		}
		defer cancel()
		sequence, err := s.nextAnswerSequence(sequenceCtx, job.ID, job.TenantID)
		if err != nil {
			return err
		}
		return s.appendEventAt(ctx, job.RequestID, job.TenantID, job.UserID, sequence, eventType, data, emit)
	}
}

func (s *Service) nextAnswerSequence(ctx context.Context, jobID, tenantID string) (int, error) {
	return s.jobs.NextSequence(ctx, jobID, tenantID)
}

func decodeAuthorizationScope(value *string) (authz.AuthorizationScope, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return authz.AuthorizationScope{}, fmt.Errorf("answer job has no recorded authorization scope")
	}
	var scope authz.AuthorizationScope
	if err := json.Unmarshal([]byte(*value), &scope); err != nil {
		return authz.AuthorizationScope{}, fmt.Errorf("decode answer authorization scope: %w", err)
	}
	return scope, nil
}

// intersectAuthorizationScope keeps the narrower of the current role scope and
// the scope accepted with the request. Only the current ACL version is valid.
func intersectAuthorizationScope(fresh, stored authz.AuthorizationScope) authz.AuthorizationScope {
	knowledgeBases := intersectStrings(fresh.KnowledgeBaseIDs, stored.KnowledgeBaseIDs)
	capabilities := intersectStrings(fresh.Capabilities, stored.Capabilities)
	var (
		folderScopes      map[string]authz.FolderAccess
		writableFolders   map[string][]string
		keptKnowledgeBase = make([]string, 0, len(knowledgeBases))
	)
	for _, kbID := range knowledgeBases {
		freshAccess, freshRestricted := fresh.FolderScopes[kbID]
		storedAccess, storedRestricted := stored.FolderScopes[kbID]
		switch {
		case freshRestricted && storedRestricted:
			ids := intersectStrings(freshAccess.FolderIDs, storedAccess.FolderIDs)
			if len(ids) == 0 {
				continue
			}
			if folderScopes == nil {
				folderScopes = make(map[string]authz.FolderAccess)
			}
			folderScopes[kbID] = authz.FolderAccess{
				FolderIDs:   ids,
				FolderPaths: append([]string(nil), freshAccess.FolderPaths...),
			}
		case freshRestricted:
			if len(freshAccess.FolderIDs) == 0 {
				continue
			}
			if folderScopes == nil {
				folderScopes = make(map[string]authz.FolderAccess)
			}
			folderScopes[kbID] = authz.FolderAccess{
				FolderIDs:   append([]string(nil), freshAccess.FolderIDs...),
				FolderPaths: append([]string(nil), freshAccess.FolderPaths...),
			}
		case storedRestricted:
			if len(storedAccess.FolderIDs) == 0 {
				continue
			}
			if folderScopes == nil {
				folderScopes = make(map[string]authz.FolderAccess)
			}
			folderScopes[kbID] = authz.FolderAccess{
				FolderIDs:   append([]string(nil), storedAccess.FolderIDs...),
				FolderPaths: append([]string(nil), storedAccess.FolderPaths...),
			}
		}
		keptKnowledgeBase = append(keptKnowledgeBase, kbID)
		if freshWrite := fresh.WritableFolderIDs[kbID]; len(freshWrite) > 0 {
			if storedWrite := stored.WritableFolderIDs[kbID]; len(storedWrite) > 0 {
				if intersected := intersectStrings(freshWrite, storedWrite); len(intersected) > 0 {
					if writableFolders == nil {
						writableFolders = make(map[string][]string)
					}
					writableFolders[kbID] = intersected
				}
			}
		}
	}
	bypassSourceACL := fresh.BypassSourceACL && stored.BypassSourceACL
	var sourceACLRestricted, sourceACLOnly map[string]bool
	if !bypassSourceACL {
		for _, kbID := range keptKnowledgeBase {
			if fresh.SourceACLRestrictedKBs[kbID] || stored.SourceACLRestrictedKBs[kbID] {
				if sourceACLRestricted == nil {
					sourceACLRestricted = make(map[string]bool)
				}
				sourceACLRestricted[kbID] = true
			}
			if fresh.SourceACLOnlyKBs[kbID] || stored.SourceACLOnlyKBs[kbID] {
				if sourceACLOnly == nil {
					sourceACLOnly = make(map[string]bool)
				}
				sourceACLOnly[kbID] = true
			}
		}
	}
	effDepts := fresh.EffectiveDepartmentIDs
	if len(stored.EffectiveDepartmentIDs) > 0 {
		effDepts = intersectStrings(fresh.EffectiveDepartmentIDs, stored.EffectiveDepartmentIDs)
	}
	effGroups := fresh.EffectiveGroupIDs
	if len(stored.EffectiveGroupIDs) > 0 {
		effGroups = intersectStrings(fresh.EffectiveGroupIDs, stored.EffectiveGroupIDs)
	}
	return authz.AuthorizationScope{
		SubjectID: fresh.SubjectID, TenantID: fresh.TenantID,
		KnowledgeBaseIDs: keptKnowledgeBase, ResourceIDs: keptKnowledgeBase,
		Capabilities: capabilities, ACLVersion: fresh.ACLVersion,
		FolderScopes: folderScopes, WritableFolderIDs: writableFolders,
		BypassSourceACL:        bypassSourceACL,
		EffectiveDepartmentIDs: effDepts,
		EffectiveGroupIDs:      effGroups,
		SourceACLRestrictedKBs: sourceACLRestricted,
		SourceACLOnlyKBs:       sourceACLOnly,
	}
}

func intersectStrings(left, right []string) []string {
	if len(left) == 0 || len(right) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(right))
	for _, value := range right {
		allowed[value] = true
	}
	result := make([]string, 0, len(left))
	for _, value := range left {
		if allowed[value] {
			result = append(result, value)
		}
	}
	return result
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
