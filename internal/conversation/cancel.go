package conversation

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
)

// errAnswerCancelled is returned inside execute when CancelAnswer explicitly
// cancelled an async worker run whose job row has already been transitioned to
// CANCELLED with terminal events emitted.
var errAnswerCancelled = errors.New("answer generation cancelled")

// CancelAnswerResult reports the outcome of a server-side answer cancellation.
type CancelAnswerResult struct {
	RequestID       string `json:"requestId"`
	Status          string `json:"status"`
	AlreadyTerminal bool   `json:"alreadyTerminal"`
	CancelledLocal  bool   `json:"cancelledLocal,omitempty"`
}

// CancelNotifier optionally broadcasts cancel signals across API and worker
// replicas (for example via Redis Pub/Sub) so remote workers abort in-flight
// LLM HTTP calls immediately without waiting for the next lease heartbeat.
type CancelNotifier interface {
	PublishCancel(ctx context.Context, tenantID, requestID string) error
}

type activeCancelEntry struct {
	id             uint64
	tenantID       string
	userID         string
	conversationID string
	requestID      string
	cancel         context.CancelFunc
	explicitCancel *atomic.Bool
}

type explicitCancelContextKey struct{}

// SetCancelNotifier attaches an optional cross-replica cancel broadcaster.
func (s *Service) SetCancelNotifier(notifier CancelNotifier) {
	s.cancelMu.Lock()
	s.cancelNotifier = notifier
	s.cancelMu.Unlock()
}

func cancelRegistryKey(tenantID, requestID string) string {
	return tenantID + "\x00" + requestID
}

func (s *Service) registerActiveCancel(parent context.Context, tenantID, userID, conversationID, requestID string) (context.Context, *activeCancelEntry, func()) {
	flag := &atomic.Bool{}
	baseCtx := context.WithValue(parent, explicitCancelContextKey{}, flag)
	subCtx, cancel := context.WithCancel(baseCtx)
	entry := &activeCancelEntry{
		id:             s.cancelSeq.Add(1),
		tenantID:       tenantID,
		userID:         userID,
		conversationID: conversationID,
		requestID:      requestID,
		cancel:         cancel,
		explicitCancel: flag,
	}
	key := cancelRegistryKey(tenantID, requestID)
	s.cancelMu.Lock()
	if s.activeCancels == nil {
		s.activeCancels = make(map[string][]*activeCancelEntry)
	}
	s.activeCancels[key] = append(s.activeCancels[key], entry)
	s.cancelMu.Unlock()

	if s.hasCancelMarker(parent, tenantID, requestID) {
		entry.explicitCancel.Store(true)
		cancel()
	}

	unregister := func() {
		s.cancelMu.Lock()
		entries := s.activeCancels[key]
		for i, candidate := range entries {
			if candidate.id == entry.id {
				entries = append(entries[:i], entries[i+1:]...)
				break
			}
		}
		if len(entries) == 0 {
			delete(s.activeCancels, key)
		} else {
			s.activeCancels[key] = entries
		}
		s.cancelMu.Unlock()
		cancel()
	}
	return subCtx, entry, unregister
}

func isExplicitCancel(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, ok := ctx.Value(explicitCancelContextKey{}).(*atomic.Bool)
	return ok && flag != nil && flag.Load()
}

// CancelLocal immediately aborts any in-process Ask or RunAnswer context
// registered for (tenantID, requestID). Cross-replica subscribers (e.g. Redis
// Pub/Sub listeners) call this hook to stop remote workers instantaneously.
func (s *Service) CancelLocal(tenantID, requestID string) bool {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(requestID) == "" {
		return false
	}
	key := cancelRegistryKey(tenantID, requestID)
	s.cancelMu.Lock()
	entries := append([]*activeCancelEntry(nil), s.activeCancels[key]...)
	s.cancelMu.Unlock()
	cancelled := false
	for _, entry := range entries {
		entry.explicitCancel.Store(true)
		entry.cancel()
		cancelled = true
	}
	return cancelled
}

func (s *Service) cancelLocalForUser(tenantID, requestID, userID string) bool {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(requestID) == "" {
		return false
	}
	key := cancelRegistryKey(tenantID, requestID)
	s.cancelMu.Lock()
	entries := append([]*activeCancelEntry(nil), s.activeCancels[key]...)
	s.cancelMu.Unlock()
	cancelled := false
	for _, entry := range entries {
		if userID != "" && entry.userID != userID {
			continue
		}
		entry.explicitCancel.Store(true)
		entry.cancel()
		cancelled = true
	}
	return cancelled
}

func (s *Service) notifyRemoteCancel(ctx context.Context, tenantID, requestID string) {
	s.cancelMu.Lock()
	notifier := s.cancelNotifier
	s.cancelMu.Unlock()
	if notifier == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := notifier.PublishCancel(pubCtx, tenantID, requestID); err != nil {
		slog.Warn("answer_cancel_notify_failed", "tenant_id", tenantID, "request_id", requestID, "error", err)
	}
}

func (s *Service) canCancelOthersRequest(ctx context.Context, principal authz.Principal) bool {
	if s.authz == nil {
		return false
	}
	return s.authz.RequireTenantOperator(ctx, principal) == nil
}

func (s *Service) ensureAPIKeyKBScope(ctx context.Context, principal authz.Principal, conversationID, knownKBID string) error {
	if principal.CredentialType != "api_key" || len(principal.APIKeyKnowledgeBaseIDs) == 0 {
		return nil
	}
	kbID := strings.TrimSpace(knownKBID)
	if kbID == "" && s.sessions != nil && strings.TrimSpace(conversationID) != "" {
		conv, err := s.sessions.Load(ctx, principal.TenantID, principal.SubjectID, conversationID)
		if err != nil {
			return apperror.ErrForbidden
		}
		kbID = strings.TrimSpace(conv.KnowledgeBaseID)
	}
	if kbID == "" {
		return apperror.ErrForbidden
	}
	for _, allowed := range principal.APIKeyKnowledgeBaseIDs {
		if strings.TrimSpace(allowed) == kbID {
			return nil
		}
	}
	return apperror.ErrForbidden
}

func isTerminalAnswerJobStatus(value string) bool {
	switch value {
	case AnswerJobCompleted, AnswerJobFailed, AnswerJobCancelled, AnswerTimedOut:
		return true
	default:
		return false
	}
}

// CancelAnswer stops an in-flight sync or async answer generation for
// requestID. The caller must belong to the same tenant and either own the
// request or be a tenant admin/owner. Already-terminal requests return
// idempotently with AlreadyTerminal=true and no error.
func (s *Service) CancelAnswer(ctx context.Context, principal authz.Principal, requestID string) (CancelAnswerResult, error) {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return CancelAnswerResult{}, apperror.ErrUnauthenticated
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return CancelAnswerResult{}, apperror.Invalidf("request id is required")
	}

	// 1. Async durable job path: inspect tenant-scoped answer_jobs first so the
	// atomic DB transition fences workers before any local cancel signal fires.
	if s.async && s.jobs != nil {
		if canceller, ok := s.jobs.(cancellableAnswerJobStore); ok {
			job, found, err := s.findAuthorizedJobForCancel(ctx, canceller, principal, requestID)
			if err != nil {
				return CancelAnswerResult{}, err
			}
			if found {
				return s.cancelAsyncJob(ctx, canceller, job)
			}
		}
	}

	// 2. Local in-flight synchronous Ask path (no answer_jobs row exists).
	if result, handled, err := s.cancelLocalSyncRequest(ctx, principal, requestID); err != nil {
		return CancelAnswerResult{}, err
	} else if handled {
		return result, nil
	}

	// 3. Recorded synchronous messages path (already completed/failed/cancelled
	// or an in-flight sync request on another replica).
	if s.messages != nil {
		if lookup, ok := s.messages.(requestLookupMessageStore); ok {
			return s.cancelRecordedRequest(ctx, lookup, principal, requestID)
		}
	}
	return CancelAnswerResult{}, apperror.ErrNotFound
}

func (s *Service) findAuthorizedJobForCancel(ctx context.Context, canceller cancellableAnswerJobStore, principal authz.Principal, requestID string) (models.AnswerJob, bool, error) {
	if job, found, err := canceller.FindByRequest(ctx, principal.TenantID, principal.SubjectID, requestID); err != nil {
		return models.AnswerJob{}, false, err
	} else if found {
		if err := s.ensureAPIKeyKBScope(ctx, principal, job.ConversationID, ""); err != nil {
			return models.AnswerJob{}, false, err
		}
		return job, true, nil
	}
	job, found, err := canceller.FindByRequestAnyUser(ctx, principal.TenantID, requestID)
	if err != nil || !found {
		return models.AnswerJob{}, false, err
	}
	if !s.canCancelOthersRequest(ctx, principal) {
		return models.AnswerJob{}, false, apperror.ErrForbidden
	}
	return job, true, nil
}

func (s *Service) cancelAsyncJob(ctx context.Context, canceller cancellableAnswerJobStore, job models.AnswerJob) (CancelAnswerResult, error) {
	if isTerminalAnswerJobStatus(job.Status) {
		return CancelAnswerResult{
			RequestID:       job.RequestID,
			Status:          job.Status,
			AlreadyTerminal: true,
		}, nil
	}
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), terminalPersistTimeout)
	defer cancelWrite()

	// Transition the DB row to CANCELLED, clear lease_owner, and persist both
	// terminal events (EventError + EventComplete) atomically in a SINGLE
	// transaction BEFORE signaling local/remote workers so a crash between
	// status update and event emission can never strand SSE clients for 180s.
	const cancelMsg = "answer generation was cancelled"
	var (
		transitioned  bool
		eventsEmitted bool
		err           error
	)
	if atomicCanceller, ok := canceller.(atomicCancelAnswerJobStore); ok {
		transitioned, err = atomicCanceller.CancelIfOwnedOrRunningWithTerminalEvents(
			writeCtx, job.ID, job.TenantID, CodeCancelled, cancelMsg, time.Now(),
		)
		eventsEmitted = transitioned
	} else {
		transitioned, err = canceller.CancelNonTerminal(writeCtx, job.ID, job.TenantID, time.Now())
	}
	if err != nil {
		return CancelAnswerResult{}, err
	}
	cancelledLocal := s.cancelLocalForUser(job.TenantID, job.RequestID, job.UserID)
	s.notifyRemoteCancel(writeCtx, job.TenantID, job.RequestID)

	if !transitioned {
		currentStatus := job.Status
		if reloaded, found, reloadErr := canceller.FindByRequest(writeCtx, job.TenantID, job.UserID, job.RequestID); reloadErr == nil && found {
			currentStatus = reloaded.Status
		}
		return CancelAnswerResult{
			RequestID:       job.RequestID,
			Status:          currentStatus,
			AlreadyTerminal: true,
			CancelledLocal:  cancelledLocal,
		}, nil
	}

	if !eventsEmitted {
		emit := s.jobEvents(writeCtx, &job, nil)
		if err := emit(EventError, map[string]any{
			"code":    CodeCancelled,
			"message": cancelMsg,
		}); err != nil {
			slog.Warn("answer_cancel_emit_error_failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", err)
		}
		if err := emit(EventComplete, map[string]any{
			"status": AnswerCancelled,
			"code":   CodeCancelled,
		}); err != nil {
			slog.Warn("answer_cancel_emit_complete_failed", "job_id", job.ID, "tenant_id", job.TenantID, "error", err)
		}
	}
	return CancelAnswerResult{
		RequestID:       job.RequestID,
		Status:          status.Cancelled,
		AlreadyTerminal: false,
		CancelledLocal:  cancelledLocal,
	}, nil
}

func (s *Service) cancelLocalSyncRequest(ctx context.Context, principal authz.Principal, requestID string) (CancelAnswerResult, bool, error) {
	key := cancelRegistryKey(principal.TenantID, requestID)
	s.cancelMu.Lock()
	entries := append([]*activeCancelEntry(nil), s.activeCancels[key]...)
	s.cancelMu.Unlock()
	if len(entries) == 0 {
		return CancelAnswerResult{}, false, nil
	}
	var owned []*activeCancelEntry
	for _, entry := range entries {
		if entry.userID == principal.SubjectID {
			owned = append(owned, entry)
		}
	}
	targets := owned
	if len(targets) == 0 {
		if !s.canCancelOthersRequest(ctx, principal) {
			return CancelAnswerResult{}, false, apperror.ErrForbidden
		}
		targets = entries
	} else if principal.CredentialType == "api_key" && len(principal.APIKeyKnowledgeBaseIDs) > 0 {
		var allowed []*activeCancelEntry
		for _, entry := range targets {
			if s.ensureAPIKeyKBScope(ctx, principal, entry.conversationID, "") == nil {
				allowed = append(allowed, entry)
			}
		}
		if len(allowed) == 0 {
			return CancelAnswerResult{}, false, apperror.ErrForbidden
		}
		targets = allowed
	}
	for _, entry := range targets {
		entry.explicitCancel.Store(true)
		entry.cancel()
	}
	s.notifyRemoteCancel(ctx, principal.TenantID, requestID)
	return CancelAnswerResult{
		RequestID:       requestID,
		Status:          status.Cancelled,
		AlreadyTerminal: false,
		CancelledLocal:  true,
	}, true, nil
}

func (s *Service) cancelRecordedRequest(ctx context.Context, lookup requestLookupMessageStore, principal authz.Principal, requestID string) (CancelAnswerResult, error) {
	rows, err := lookup.FindRequestMessages(ctx, principal.TenantID, requestID)
	if err != nil {
		return CancelAnswerResult{}, err
	}
	if len(rows) == 0 {
		return CancelAnswerResult{}, apperror.ErrNotFound
	}
	var scoped []models.Message
	for _, row := range rows {
		if row.UserID == principal.SubjectID {
			scoped = append(scoped, row)
		}
	}
	if len(scoped) == 0 {
		if !s.canCancelOthersRequest(ctx, principal) {
			return CancelAnswerResult{}, apperror.ErrForbidden
		}
		scoped = rows
	} else if principal.CredentialType == "api_key" && len(principal.APIKeyKnowledgeBaseIDs) > 0 {
		var allowed []models.Message
		for _, row := range scoped {
			if s.ensureAPIKeyKBScope(ctx, principal, row.ConversationID, row.KnowledgeBaseID) == nil {
				allowed = append(allowed, row)
			}
		}
		if len(allowed) == 0 {
			return CancelAnswerResult{}, apperror.ErrForbidden
		}
		scoped = allowed
	}
	for i := len(scoped) - 1; i >= 0; i-- {
		if scoped[i].Role == MessageRoleAssistant {
			return CancelAnswerResult{
				RequestID:       requestID,
				Status:          scoped[i].Status,
				AlreadyTerminal: true,
			}, nil
		}
	}
	// Only a user message exists (for example a synchronous request running on
	// another API replica): broadcast a cancel signal if configured.
	s.notifyRemoteCancel(ctx, principal.TenantID, requestID)
	return CancelAnswerResult{
		RequestID:       requestID,
		Status:          status.Cancelled,
		AlreadyTerminal: false,
		CancelledLocal:  false,
	}, nil
}
