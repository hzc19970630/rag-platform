package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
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
	AnswerJobCancelled = status.Cancelled
)

// errAnswerJobNotVisible is returned when a worker consumes the Asynq task
// before the API transaction that wrote the answer_jobs row has committed
// (for example when an explicit request transaction is still open). Returning
// this error lets Asynq retry instead of silently acking the task.
var errAnswerJobNotVisible = errors.New("answer job is not visible yet")

// errAnswerLeaseLost is returned inside RunAnswer when a stalled worker loses
// its lease before persisting a terminal assistant message.
var errAnswerLeaseLost = errors.New("answer job lease lost")

// storedPrincipalMeta persists the non-secret Principal scope metadata inside
// answer_jobs.scope_json so API-key restrictions and audit correlation survive
// async hand-off without placing secrets in the queue or database.
type storedPrincipalMeta struct {
	CredentialType         string   `json:"credentialType,omitempty"`
	Capabilities           []string `json:"capabilities,omitempty"`
	APIKeyKnowledgeBaseIDs []string `json:"apiKeyKnowledgeBaseIds,omitempty"`
	APIKeyAllowedMCPTools  []string `json:"apiKeyAllowedMcpTools,omitempty"`
	CredentialID           string   `json:"credentialId,omitempty"`
	RequestID              string   `json:"requestId,omitempty"`
}

// storedAnswerScope wraps authz.AuthorizationScope with backward-compatible
// JSON fields: legacy rows lacking the extra fields still decode cleanly.
type storedAnswerScope struct {
	authz.AuthorizationScope
	Principal          *storedPrincipalMeta `json:"principal,omitempty"`
	HasDepartmentScope bool                 `json:"hasDepartmentScope,omitempty"`
	HasGroupScope      bool                 `json:"hasGroupScope,omitempty"`
}

// PreparedAnswer is the API-side result of accepting one question. Existing is
// set for an idempotent retry; the caller should replay the recorded answer
// instead of waiting for a new terminal event. When a previously FAILED job is
// requeued (or a caller attaches to an in-flight retry), StartAfterSequence
// points past the earlier attempt's terminal events so tails skip stale
// EventError/EventComplete rows from Attempt 1.
type PreparedAnswer struct {
	RequestID          string
	Existing           *AnswerResult
	StartAfterSequence int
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
	// API replica checks budget read-only without acquiring an in-flight
	// reservation; the Worker replica acquires and releases the reservation
	// around actual LLM execution in RunAnswer.
	prepared, existing, err := s.prepareWithBudget(ctx, principal, input, false)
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
	startAfter := 0
	if !created {
		// The answer may have landed between the pre-flight lookup and the
		// insert; otherwise an active job is already generating it.
		if recorded, ok, loadErr := s.loadAnswer(ctx, principal, prepared.conversation.ID, prepared.requestID); loadErr != nil {
			return PreparedAnswer{}, loadErr
		} else if ok {
			return PreparedAnswer{RequestID: prepared.requestID, Existing: &recorded}, nil
		}
		if job.Status != AnswerJobFailed {
			if job.Status == AnswerJobQueued || job.Status == AnswerJobRunning {
				startAfter = s.latestTerminalEventSequence(ctx, principal, prepared.requestID)
			}
			return PreparedAnswer{RequestID: prepared.requestID, StartAfterSequence: startAfter}, nil
		}
		requeued, requeuedAfter, err := s.requeueAnswerJob(ctx, &job, prepared)
		if err != nil {
			return PreparedAnswer{}, err
		}
		if !requeued {
			startAfter = s.latestTerminalEventSequence(ctx, principal, prepared.requestID)
			return PreparedAnswer{RequestID: prepared.requestID, StartAfterSequence: startAfter}, nil
		}
		startAfter = requeuedAfter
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
			{EventStatus, map[string]any{"state": AnswerPlanned, "intent": retrieval.IntentFact, "mode": retrieval.ModeEvidence, "model": prepared.answerModel}},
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
	return PreparedAnswer{RequestID: job.RequestID, StartAfterSequence: startAfter}, nil
}

func (s *Service) latestTerminalEventSequence(ctx context.Context, principal authz.Principal, requestID string) int {
	events, err := s.ReplayEvents(ctx, principal, requestID, 0)
	if err != nil {
		return 0
	}
	latest := 0
	for _, ev := range events {
		if (ev.Type == EventError || ev.Type == EventComplete) && ev.Sequence > latest {
			latest = ev.Sequence
		}
	}
	return latest
}

// sanitizedAnswerErrorMessage maps internal failure codes to static client-safe
// messages so raw infrastructure errors (DSNs, IPs, SQL, stack traces) are
// never persisted into stream_events EventError payloads.
func sanitizedAnswerErrorMessage(code string) string {
	switch strings.TrimSpace(code) {
	case CodeTimeout:
		return "answer generation timed out"
	case CodeCancelled, CodeClientDisconnected:
		return "answer generation was cancelled"
	case CodeModelError:
		return "upstream model service failed to generate an answer"
	case apperror.CodeQuotaExceeded:
		return "model budget quota exceeded"
	case CodeForbidden:
		return "access denied for this knowledge base"
	case CodeWorkerLost:
		return "the worker lease expired before the answer completed"
	case CodeWorkerError:
		return "answer worker failed to complete the request"
	case CodeQueueUnavailable:
		return "answer queue is temporarily unavailable"
	case CodeJobInvalid:
		return "answer job payload is invalid"
	default:
		return "answer generation failed"
	}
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
	runCtx, stopHeartbeat, leaseLost := s.startAnswerLeaseHeartbeat(ctx, &job)
	defer stopHeartbeat()
	workCtx, cancelEntry, unregisterCancel := s.registerActiveCancel(runCtx, job.TenantID, job.UserID, job.ConversationID, job.RequestID)
	defer unregisterCancel()
	cancelledOrLost := func() bool {
		return leaseLost() || cancelEntry.explicitCancel.Load()
	}
	finalizeRelease := func(cause error) error {
		stopHeartbeat()
		if cancelledOrLost() {
			return nil
		}
		return s.releaseAnswerJob(ctx, &job, cause)
	}
	finalizeFail := func(code string, cause error) error {
		stopHeartbeat()
		if cancelledOrLost() {
			return nil
		}
		return s.failAnswerJob(ctx, &job, code, cause)
	}
	finalizeComplete := func(answerStatus, code string) error {
		stopHeartbeat()
		if cancelledOrLost() {
			return nil
		}
		return s.completeAnswerJob(ctx, &job, answerStatus, code)
	}
	principal := authz.Principal{SubjectID: task.SubjectID, TenantID: task.TenantID, RequestID: task.RequestID}
	if recorded, ok, err := s.loadAnswer(workCtx, principal, task.ConversationID, task.RequestID); err != nil {
		return finalizeRelease(err)
	} else if ok {
		return finalizeComplete(recorded.Status, recorded.ErrorCode)
	}
	stored, principalMeta, err := decodeAuthorizationScope(job.ScopeJSON)
	if err != nil {
		return finalizeFail(CodeForbidden, err)
	}
	applyStoredPrincipalMeta(&principal, principalMeta)
	conversation, err := s.loadConversation(workCtx, principal, task.ConversationID)
	if err != nil {
		return finalizeFail(CodeForbidden, err)
	}
	// Rebuild the scope from current membership and intersect it with the scope
	// recorded at acceptance. A revoked membership or API-key grant therefore
	// narrows the worker's access instead of being replayed from the queue.
	fresh, err := s.authorizedKnowledgeBase(workCtx, principal, conversation.KnowledgeBaseID)
	if err != nil {
		return finalizeFail(CodeForbidden, err)
	}
	scope := intersectAuthorizationScope(fresh, stored)
	if !containsString(scope.KnowledgeBaseIDs, conversation.KnowledgeBaseID) {
		return finalizeFail(CodeForbidden, apperror.ErrForbidden)
	}
	if err := s.checkModelBudget(workCtx, principal, conversation.KnowledgeBaseID, task.RequestID); err != nil {
		if errors.Is(err, apperror.ErrQuotaExceeded) {
			return finalizeFail(apperror.CodeQuotaExceeded, err)
		}
		return finalizeRelease(err)
	}
	defer s.releaseModelBudget(context.WithoutCancel(workCtx), principal.TenantID, conversation.KnowledgeBaseID, task.RequestID)
	plan, err := s.resolveChatRoute(workCtx, principal.TenantID, conversation.KnowledgeBaseID)
	if err != nil {
		return finalizeRelease(err)
	}
	chatModel := ""
	if len(plan.Candidates) > 0 {
		chatModel = plan.Candidates[0]
	}
	answerModel := chatModel
	if strings.TrimSpace(answerModel) == "" {
		answerModel = s.chatName()
	}
	history, err := s.loadHistory(workCtx, principal, conversation.ID)
	if err != nil {
		history = nil
	}
	query := s.conversationQuery(workCtx, job, task)
	if strings.TrimSpace(query) == "" {
		return finalizeFail(CodeJobInvalid, fmt.Errorf("answer job has no recorded question"))
	}
	emitCtx := s.fencedJobEventsInCtx(&job, nil)
	var (
		withOwnedLeaseTx func(context.Context, func(context.Context) error) (bool, error)
		completeJobInTx  func(context.Context, string, string) error
		completedInTx    bool
	)
	if txStore, ok := s.jobs.(leaseFencedTxStore); ok && job.LeaseOwner != "" {
		withOwnedLeaseTx = func(txCheckCtx context.Context, fn func(context.Context) error) (bool, error) {
			return txStore.WithOwnedLeaseTx(txCheckCtx, job.ID, job.TenantID, job.LeaseOwner, fn)
		}
		completeJobInTx = func(txCtx context.Context, answerStatus, code string) error {
			return s.completeAnswerJobInTx(txCtx, &job, answerStatus, code)
		}
	}
	prepared := preparedAnswer{
		conversation: conversation, principal: principal, scope: scope,
		requestID: task.RequestID, query: query, sessionOverride: task.SessionOverride,
		tagIDs:  normalizeAskTagIDs(task.TagIDs),
		history: history, chatModel: chatModel, chatCandidates: plan.Candidates,
		primaryChatModel: plan.Primary, preFlightFrom: plan.PreFlightFrom, preFlightReason: plan.PreFlightReason,
		answerModel: answerModel, started: time.Now(), queryDLPScreened: s.dlp != nil, asyncStream: true,
		verifyLease: func(checkCtx context.Context) (bool, error) {
			return s.verifyAnswerJobLease(checkCtx, &job)
		},
		withOwnedLeaseTx: withOwnedLeaseTx,
		emitEventInCtx:   emitCtx,
		completeJobInTx:  completeJobInTx,
		onCompletedInTx: func() {
			completedInTx = true
		},
	}
	result, execErr := s.execute(workCtx, prepared, func(eventType string, data map[string]any) error {
		return emitCtx(workCtx, eventType, data)
	})
	if completedInTx {
		stopHeartbeat()
		return nil
	}
	if execErr != nil {
		if errors.Is(execErr, errAnswerLeaseLost) || errors.Is(execErr, errAnswerCancelled) || cancelledOrLost() {
			stopHeartbeat()
			return nil
		}
		return finalizeRelease(execErr)
	}
	return finalizeComplete(result.Status, result.ErrorCode)
}

const (
	minAnswerLeaseHeartbeatInterval = 10 * time.Millisecond
	maxAnswerLeaseHeartbeatInterval = 10 * time.Second
)

func answerLeaseHeartbeatInterval(leaseTTL time.Duration) time.Duration {
	interval := leaseTTL / 3
	if interval > maxAnswerLeaseHeartbeatInterval {
		interval = maxAnswerLeaseHeartbeatInterval
	}
	if interval < minAnswerLeaseHeartbeatInterval {
		interval = minAnswerLeaseHeartbeatInterval
	}
	return interval
}

// startAnswerLeaseHeartbeat periodically extends the claimed job's lease while
// long retrieval/tool/LLM runs execute so the stale sweeper does not reclaim an
// active worker mid-flight. If ownership is lost, it cancels runCtx immediately
// so in-flight model work stops promptly without overwriting the new owner.
func (s *Service) startAnswerLeaseHeartbeat(ctx context.Context, job *models.AnswerJob) (context.Context, func(), func() bool) {
	renewer, ok := s.jobs.(leaseRenewingAnswerJobStore)
	if !ok || job == nil || job.LeaseOwner == "" || s.leaseTTL <= 0 {
		return ctx, func() {}, func() bool { return false }
	}
	interval := answerLeaseHeartbeatInterval(s.leaseTTL)
	runCtx, cancelRun := context.WithCancel(ctx)
	hbCtx, cancelHB := context.WithCancel(context.Background())
	done := make(chan struct{})
	var lost atomic.Bool
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				renewTimeout := terminalPersistTimeout
				if interval*2 < renewTimeout {
					renewTimeout = interval * 2
				}
				if renewTimeout < time.Second {
					renewTimeout = time.Second
				}
				renewCtx, cancelRenew := context.WithTimeout(hbCtx, renewTimeout)
				now := time.Now()
				owned, err := renewer.RenewLease(renewCtx, job.ID, job.TenantID, job.LeaseOwner, now.Add(s.leaseTTL), now)
				cancelRenew()
				if hbCtx.Err() != nil {
					return
				}
				if err != nil {
					slog.Warn("answer_job_lease_renew_failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", err)
					continue
				}
				if !owned {
					lost.Store(true)
					cancelRun()
					return
				}
			}
		}
	}()
	stop := func() {
		cancelHB()
		<-done
		cancelRun()
	}
	return runCtx, stop, lost.Load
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
	staleMsg := sanitizedAnswerErrorMessage(CodeWorkerLost)
	if atomicStore, ok := s.jobs.(atomicTerminalAnswerJobStore); ok {
		rows, err := atomicStore.SweepStaleWithTerminalEvents(ctx, now, limit, CodeWorkerLost, staleMsg)
		if err != nil {
			return 0, err
		}
		return int64(len(rows)), nil
	}
	rows, err := s.jobs.SweepStale(ctx, now, limit)
	if err != nil {
		return 0, err
	}
	var emitErrs []error
	for _, row := range rows {
		job := models.AnswerJob{ID: row.ID, TenantID: row.TenantID, UserID: row.UserID, RequestID: row.RequestID}
		jobCtx := tenantdb.WithTenant(ctx, row.TenantID)
		if err := s.emitFailedTerminalEventsFallback(jobCtx, &job, CodeWorkerLost, staleMsg); err != nil {
			slog.Warn("sweep_stale_answer_emit_failed", "job_id", row.ID, "tenant_id", row.TenantID, "error", err)
			emitErrs = append(emitErrs, fmt.Errorf("emit stale terminal events for job %s: %w", row.ID, err))
		}
	}
	return int64(len(rows)), errors.Join(emitErrs...)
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
	if isTerminalAnswerJobStatus(job.Status) {
		return nil
	}
	return s.failAnswerJobUnclaimed(ctx, &job, code, errors.New(message))
}

func (s *Service) ensureAnswerJob(ctx context.Context, prepared preparedAnswer) (models.AnswerJob, bool, error) {
	jobID, err := newID("job")
	if err != nil {
		return models.AnswerJob{}, false, err
	}
	value, err := encodeAuthorizationScope(prepared.scope, prepared.principal)
	if err != nil {
		return models.AnswerJob{}, false, err
	}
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

func (s *Service) requeueAnswerJob(ctx context.Context, job *models.AnswerJob, prepared preparedAnswer) (bool, int, error) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	scopeJSON, err := encodeAuthorizationScope(prepared.scope, prepared.principal)
	if err != nil {
		return false, 0, err
	}
	values := map[string]any{
		"status": AnswerJobQueued, "lease_owner": "", "lease_until": nil,
		"error_code": "", "scope_json": &scopeJSON, "updated_at": time.Now(),
	}
	startAfter := job.NextSequence
	if fenced, ok := s.jobs.(fencedAnswerJobStore); ok {
		seq, updated, err := fenced.RequeueIfFailed(writeCtx, job.ID, job.TenantID, values)
		if err != nil {
			return false, 0, fmt.Errorf("requeue answer job: %w", err)
		}
		if !updated {
			return false, 0, nil
		}
		startAfter = seq
	} else if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, values); err != nil {
		return false, 0, fmt.Errorf("requeue answer job: %w", err)
	}
	job.Status = AnswerJobQueued
	job.LeaseOwner = ""
	job.LeaseUntil = nil
	job.ErrorCode = ""
	job.ScopeJSON = &scopeJSON
	job.NextSequence = startAfter
	return true, startAfter, nil
}

func (s *Service) verifyAnswerJobLease(ctx context.Context, job *models.AnswerJob) (bool, error) {
	fenced, ok := s.jobs.(fencedAnswerJobStore)
	if !ok || job.LeaseOwner == "" {
		return true, nil
	}
	return fenced.VerifyLease(ctx, job.ID, job.TenantID, job.LeaseOwner)
}

func (s *Service) releaseAnswerJob(ctx context.Context, job *models.AnswerJob, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	values := map[string]any{
		"status": AnswerJobQueued, "lease_owner": "", "lease_until": nil,
		"error_code": CodeWorkerError, "updated_at": time.Now(),
	}
	if fenced, ok := s.jobs.(fencedAnswerJobStore); ok && job.LeaseOwner != "" {
		updated, err := fenced.UpdateIfOwned(writeCtx, job.ID, job.TenantID, job.LeaseOwner, values)
		if err != nil {
			return fmt.Errorf("release answer job %s: %w (original: %v)", job.ID, err, cause)
		}
		if !updated {
			// Lease was already reclaimed or finalized; ack this stale delivery
			// instead of returning an error that could trigger FailAnswerJob.
			return nil
		}
		return cause
	}
	if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, values); err != nil {
		return fmt.Errorf("release answer job %s: %w (original: %v)", job.ID, err, cause)
	}
	return cause
}

func (s *Service) completeAnswerJob(ctx context.Context, job *models.AnswerJob, answerStatus, code string) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	return s.completeAnswerJobInTx(writeCtx, job, answerStatus, code)
}

func (s *Service) completeAnswerJobInTx(ctx context.Context, job *models.AnswerJob, answerStatus, code string) error {
	jobStatus := AnswerJobCompleted
	switch answerStatus {
	case AnswerFailed, AnswerTimedOut, AnswerCancelled:
		jobStatus = AnswerJobFailed
	}
	values := map[string]any{
		"status": jobStatus, "error_code": code, "lease_owner": "", "lease_until": nil, "updated_at": time.Now(),
	}
	if fenced, ok := s.jobs.(fencedAnswerJobStore); ok && job.LeaseOwner != "" {
		updated, err := fenced.UpdateIfOwned(ctx, job.ID, job.TenantID, job.LeaseOwner, values)
		if err != nil {
			return fmt.Errorf("complete answer job %s: %w", job.ID, err)
		}
		if !updated {
			return errAnswerLeaseLost
		}
		return nil
	}
	if err := s.jobs.Update(ctx, job.ID, job.TenantID, values); err != nil {
		return fmt.Errorf("complete answer job %s: %w", job.ID, err)
	}
	return nil
}

// abortAnswerJob marks a job failed after the request could not enqueue or
// record its pre-flight work. It returns the original error.
func (s *Service) abortAnswerJob(ctx context.Context, job *models.AnswerJob, code string, cause error) error {
	_ = s.failAnswerJobUnclaimed(ctx, job, code, cause)
	return cause
}

// failAnswerJob records a terminal failure for a claimed worker job, fenced by
// the worker's lease token so a stalled worker cannot overwrite terminal states
// or emit duplicate failure events.
func (s *Service) failAnswerJob(ctx context.Context, job *models.AnswerJob, code string, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if cause != nil {
		slog.Warn("answer_job_failed",
			"job_id", job.ID, "tenant_id", job.TenantID, "request_id", job.RequestID,
			"code", code, "error", cause,
		)
	}
	msg := sanitizedAnswerErrorMessage(code)
	if atomicStore, ok := s.jobs.(atomicTerminalAnswerJobStore); ok && job.LeaseOwner != "" {
		if _, err := atomicStore.FailIfOwnedWithTerminalEvents(writeCtx, job.ID, job.TenantID, job.LeaseOwner, code, msg, time.Now()); err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
		return nil
	}
	values := map[string]any{
		"status": AnswerJobFailed, "error_code": code, "lease_owner": "", "lease_until": nil, "updated_at": time.Now(),
	}
	if fenced, ok := s.jobs.(fencedAnswerJobStore); ok && job.LeaseOwner != "" {
		updated, err := fenced.UpdateIfOwned(writeCtx, job.ID, job.TenantID, job.LeaseOwner, values)
		if err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
		if !updated {
			return nil
		}
	} else {
		if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, values); err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
	}
	_ = s.emitFailedTerminalEventsFallback(ctx, job, code, msg)
	return nil
}

// failAnswerJobUnclaimed fails a non-terminal job from outside a worker lease
// (enqueue abort or queue retry exhaustion), fenced against terminal states.
func (s *Service) failAnswerJobUnclaimed(ctx context.Context, job *models.AnswerJob, code string, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancel()
	if cause != nil {
		slog.Warn("answer_job_failed_unclaimed",
			"job_id", job.ID, "tenant_id", job.TenantID, "request_id", job.RequestID,
			"code", code, "error", cause,
		)
	}
	msg := sanitizedAnswerErrorMessage(code)
	if atomicStore, ok := s.jobs.(atomicTerminalAnswerJobStore); ok {
		if _, err := atomicStore.FailNonTerminalWithTerminalEvents(writeCtx, job.ID, job.TenantID, code, msg, time.Now()); err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
		return nil
	}
	values := map[string]any{
		"status": AnswerJobFailed, "error_code": code, "lease_owner": "", "lease_until": nil, "updated_at": time.Now(),
	}
	if fenced, ok := s.jobs.(fencedAnswerJobStore); ok {
		updated, err := fenced.UpdateNonTerminal(writeCtx, job.ID, job.TenantID, values)
		if err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
		if !updated {
			return nil
		}
	} else {
		if err := s.jobs.Update(writeCtx, job.ID, job.TenantID, values); err != nil {
			return fmt.Errorf("fail answer job %s: %w", job.ID, err)
		}
	}
	_ = s.emitFailedTerminalEventsFallback(ctx, job, code, msg)
	return nil
}

func (s *Service) emitFailedTerminalEventsFallback(ctx context.Context, job *models.AnswerJob, code, message string) error {
	emitEvent := func(eventType string, data map[string]any) error {
		seqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
		defer cancel()
		var (
			seq int
			err error
		)
		if failedSeq, ok := s.jobs.(failedSequenceAnswerJobStore); ok {
			var stillFailed bool
			seq, stillFailed, err = failedSeq.NextSequenceIfFailed(seqCtx, job.ID, job.TenantID)
			if err != nil {
				return err
			}
			if !stillFailed {
				return nil
			}
		} else {
			seq, err = s.nextAnswerSequence(seqCtx, job.ID, job.TenantID)
			if err != nil {
				return err
			}
		}
		return s.appendEventAt(ctx, job.RequestID, job.TenantID, job.UserID, seq, eventType, data, nil)
	}
	err1 := emitEvent(EventError, map[string]any{"code": code, "message": message})
	err2 := emitEvent(EventComplete, map[string]any{"status": AnswerFailed, "code": code})
	return errors.Join(err1, err2)
}

// jobEvents appends events at the job's shared sequence. emit is nil for worker
// runs; the HTTP tail replays the persisted rows.
func (s *Service) jobEvents(ctx context.Context, job *models.AnswerJob, emit Emitter) func(string, map[string]any) error {
	return s.jobEventsWithFencing(ctx, job, emit, false)
}

// fencedJobEvents appends events only while the claimed worker still owns the
// job lease, returning errAnswerLeaseLost if another worker or stale sweeper
// took over.
func (s *Service) fencedJobEvents(ctx context.Context, job *models.AnswerJob, emit Emitter) func(string, map[string]any) error {
	emitCtx := s.fencedJobEventsInCtx(job, emit)
	return func(eventType string, data map[string]any) error {
		return emitCtx(ctx, eventType, data)
	}
}

func (s *Service) fencedJobEventsInCtx(job *models.AnswerJob, emit Emitter) func(context.Context, string, map[string]any) error {
	return func(ctx context.Context, eventType string, data map[string]any) error {
		return s.appendJobEvent(ctx, job, emit, true, eventType, data)
	}
}

func (s *Service) jobEventsWithFencing(ctx context.Context, job *models.AnswerJob, emit Emitter, fenceLease bool) func(string, map[string]any) error {
	return func(eventType string, data map[string]any) error {
		return s.appendJobEvent(ctx, job, emit, fenceLease, eventType, data)
	}
}

func (s *Service) appendJobEvent(ctx context.Context, job *models.AnswerJob, emit Emitter, fenceLease bool, eventType string, data map[string]any) error {
	sequenceCtx := ctx
	cancel := func() {}
	// A canceled client or shutting-down worker must still allocate the
	// terminal sequence: the durable answer is already being written.
	if eventType == EventAnswer || eventType == EventComplete || eventType == EventError {
		sequenceCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	}
	defer cancel()
	var (
		sequence int
		err      error
	)
	if fenceLease && job.LeaseOwner != "" {
		if fenced, ok := s.jobs.(fencedAnswerJobStore); ok {
			var owned bool
			sequence, owned, err = fenced.NextSequenceIfOwned(sequenceCtx, job.ID, job.TenantID, job.LeaseOwner)
			if err != nil {
				return err
			}
			if !owned {
				return errAnswerLeaseLost
			}
		} else {
			sequence, err = s.nextAnswerSequence(sequenceCtx, job.ID, job.TenantID)
		}
	} else {
		sequence, err = s.nextAnswerSequence(sequenceCtx, job.ID, job.TenantID)
	}
	if err != nil {
		return err
	}
	return s.appendEventAt(ctx, job.RequestID, job.TenantID, job.UserID, sequence, eventType, data, emit)
}

func (s *Service) nextAnswerSequence(ctx context.Context, jobID, tenantID string) (int, error) {
	return s.jobs.NextSequence(ctx, jobID, tenantID)
}

func encodeAuthorizationScope(scope authz.AuthorizationScope, principal authz.Principal) (string, error) {
	payload := storedAnswerScope{
		AuthorizationScope: scope,
		Principal: &storedPrincipalMeta{
			CredentialType:         principal.CredentialType,
			Capabilities:           append([]string(nil), principal.Capabilities...),
			APIKeyKnowledgeBaseIDs: append([]string(nil), principal.APIKeyKnowledgeBaseIDs...),
			APIKeyAllowedMCPTools:  append([]string(nil), principal.APIKeyAllowedMCPTools...),
			CredentialID:           principal.CredentialID,
			RequestID:              principal.RequestID,
		},
		HasDepartmentScope: true,
		HasGroupScope:      true,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal answer scope: %w", err)
	}
	return string(raw), nil
}

func decodeAuthorizationScope(value *string) (authz.AuthorizationScope, *storedPrincipalMeta, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return authz.AuthorizationScope{}, nil, fmt.Errorf("answer job has no recorded authorization scope")
	}
	var payload storedAnswerScope
	if err := json.Unmarshal([]byte(*value), &payload); err != nil {
		return authz.AuthorizationScope{}, nil, fmt.Errorf("decode answer authorization scope: %w", err)
	}
	scope := payload.AuthorizationScope
	if payload.HasDepartmentScope && scope.EffectiveDepartmentIDs == nil {
		scope.EffectiveDepartmentIDs = []string{}
	}
	if payload.HasGroupScope && scope.EffectiveGroupIDs == nil {
		scope.EffectiveGroupIDs = []string{}
	}
	return scope, payload.Principal, nil
}

func applyStoredPrincipalMeta(principal *authz.Principal, meta *storedPrincipalMeta) {
	if principal == nil || meta == nil {
		return
	}
	principal.CredentialType = meta.CredentialType
	principal.Capabilities = append([]string(nil), meta.Capabilities...)
	principal.APIKeyKnowledgeBaseIDs = append([]string(nil), meta.APIKeyKnowledgeBaseIDs...)
	principal.APIKeyAllowedMCPTools = append([]string(nil), meta.APIKeyAllowedMCPTools...)
	principal.CredentialID = meta.CredentialID
	if meta.RequestID != "" {
		principal.RequestID = meta.RequestID
	}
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
	effDepts := intersectStrings(fresh.EffectiveDepartmentIDs, stored.EffectiveDepartmentIDs)
	effGroups := intersectStrings(fresh.EffectiveGroupIDs, stored.EffectiveGroupIDs)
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
