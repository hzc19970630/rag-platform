package conversation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/status"
)

type spyCancelNotifier struct {
	mu    sync.Mutex
	calls []struct {
		tenantID  string
		requestID string
	}
	err error
}

func (n *spyCancelNotifier) PublishCancel(_ context.Context, tenantID, requestID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, struct {
		tenantID  string
		requestID string
	}{tenantID: tenantID, requestID: requestID})
	return n.err
}

func (n *spyCancelNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.calls)
}

func TestCancelAnswerInFlightSyncAsk(t *testing.T) {
	chatter := &blockingChatter{started: make(chan struct{})}
	service, db, _ := newAskFixture(t, "unused")
	service.chat = chatter
	notifier := &spyCancelNotifier{}
	service.SetCancelNotifier(notifier)

	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "sync-cancel"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	var (
		eventsMu sync.Mutex
		emitted  []Event
	)
	type askOutcome struct {
		res AnswerResult
		err error
	}
	done := make(chan askOutcome, 1)
	go func() {
		res, askErr := service.Ask(ctx, principal, AskInput{
			ConversationID: conv.ID,
			Query:          "What is the answer?",
			RequestID:      "req-sync-cancel",
		}, func(ev Event) error {
			eventsMu.Lock()
			emitted = append(emitted, ev)
			eventsMu.Unlock()
			return nil
		})
		done <- askOutcome{res: res, err: askErr}
	}()

	select {
	case <-chatter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("sync Ask did not reach generation")
	}

	// Cross-tenant caller gets 404 and same-tenant non-owner gets 403 while sync Ask is in flight.
	if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "member-b", Role: "member"}).Error; err != nil {
		t.Fatalf("seed member-b: %v", err)
	}
	if _, err := service.CancelAnswer(ctx, authz.Principal{SubjectID: "admin-b", TenantID: "tenant-b", CredentialType: "session"}, "req-sync-cancel"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant sync cancel = %v, want ErrNotFound", err)
	}
	if _, err := service.CancelAnswer(ctx, authz.Principal{SubjectID: "member-b", TenantID: "tenant-a", CredentialType: "session"}, "req-sync-cancel"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("non-owner sync cancel = %v, want ErrForbidden", err)
	}

	cancelRes, err := service.CancelAnswer(ctx, principal, "req-sync-cancel")
	if err != nil {
		t.Fatalf("CancelAnswer: %v", err)
	}
	if cancelRes.Status != status.Cancelled || cancelRes.AlreadyTerminal || !cancelRes.CancelledLocal || cancelRes.RequestID != "req-sync-cancel" {
		t.Fatalf("unexpected cancel result: %+v", cancelRes)
	}
	if notifier.count() != 1 {
		t.Fatalf("expected CancelNotifier called once, got %d", notifier.count())
	}

	var outcome askOutcome
	select {
	case outcome = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("sync Ask did not abort promptly after CancelAnswer")
	}
	if outcome.err != nil {
		t.Fatalf("sync Ask returned error instead of terminal CANCELLED result: %v", outcome.err)
	}
	if outcome.res.Status != AnswerCancelled || outcome.res.ErrorCode != CodeCancelled {
		t.Fatalf("sync Ask result = status %q code %q, want %q/%q", outcome.res.Status, outcome.res.ErrorCode, AnswerCancelled, CodeCancelled)
	}

	eventsMu.Lock()
	tail := append([]Event(nil), emitted...)
	eventsMu.Unlock()
	if len(tail) < 2 {
		t.Fatalf("expected terminal SSE events, got %+v", tail)
	}
	if tail[len(tail)-2].Type != EventError || tail[len(tail)-2].Data["code"] != CodeCancelled {
		t.Fatalf("expected EventError(cancelled), got %+v", tail[len(tail)-2])
	}
	if tail[len(tail)-1].Type != EventComplete || tail[len(tail)-1].Data["status"] != AnswerCancelled || tail[len(tail)-1].Data["code"] != CodeCancelled {
		t.Fatalf("expected EventComplete(CANCELLED/cancelled), got %+v", tail[len(tail)-1])
	}

	// Verify activeCancels registry has been cleaned up.
	service.cancelMu.Lock()
	remaining := len(service.activeCancels)
	service.cancelMu.Unlock()
	if remaining != 0 {
		t.Fatalf("activeCancels leaked %d entries", remaining)
	}

	// Persisted assistant message has status CANCELLED and error_code cancelled.
	var assistant models.Message
	if err := db.Where("request_id = ? AND role = ?", "req-sync-cancel", MessageRoleAssistant).First(&assistant).Error; err != nil {
		t.Fatalf("load cancelled assistant message: %v", err)
	}
	if assistant.Status != AnswerCancelled || assistant.ErrorCode != CodeCancelled {
		t.Fatalf("persisted assistant = %+v", assistant)
	}

	// Repeating CancelAnswer after completion is idempotent with AlreadyTerminal=true.
	again, err := service.CancelAnswer(ctx, principal, "req-sync-cancel")
	if err != nil {
		t.Fatalf("second CancelAnswer: %v", err)
	}
	if !again.AlreadyTerminal || again.Status != AnswerCancelled {
		t.Fatalf("second CancelAnswer = %+v, want AlreadyTerminal=true status=CANCELLED", again)
	}
}

func TestCancelAnswerPendingAsyncJobPreventsWorkerExecution(t *testing.T) {
	service, db, chat, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "pending-cancel"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-pending-cancel",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]

	res, err := service.CancelAnswer(ctx, principal, "req-pending-cancel")
	if err != nil {
		t.Fatalf("CancelAnswer pending job: %v", err)
	}
	if res.Status != status.Cancelled || res.AlreadyTerminal {
		t.Fatalf("pending cancel result = %+v", res)
	}

	var job models.AnswerJob
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("load job: %v", err)
	}
	if job.Status != AnswerJobCancelled || job.ErrorCode != CodeCancelled || job.LeaseOwner != "" || job.LeaseUntil != nil {
		t.Fatalf("cancelled job state = %+v", job)
	}

	// Worker picking up the cancelled task must not claim or call the LLM.
	if err := service.RunAnswer(ctx, task); err != nil {
		t.Fatalf("RunAnswer on cancelled job: %v", err)
	}
	if chat.calls != 0 {
		t.Fatalf("worker must not invoke LLM for cancelled job, calls=%d", chat.calls)
	}

	// ReplayEvents terminates cleanly with EventError(cancelled) + EventComplete(CANCELLED).
	events, err := service.ReplayEvents(ctx, principal, "req-pending-cancel", 0)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("expected terminal cancel events, got %+v", events)
	}
	if events[len(events)-2].Type != EventError || events[len(events)-2].Data["code"] != CodeCancelled {
		t.Fatalf("penultimate event = %+v, want EventError(cancelled)", events[len(events)-2])
	}
	if events[len(events)-1].Type != EventComplete || events[len(events)-1].Data["status"] != AnswerCancelled || events[len(events)-1].Data["code"] != CodeCancelled {
		t.Fatalf("last event = %+v, want EventComplete(CANCELLED/cancelled)", events[len(events)-1])
	}

	// Idempotent second cancel must not append duplicate events.
	beforeCount := len(events)
	again, err := service.CancelAnswer(ctx, principal, "req-pending-cancel")
	if err != nil {
		t.Fatalf("second CancelAnswer: %v", err)
	}
	if !again.AlreadyTerminal || again.Status != AnswerJobCancelled {
		t.Fatalf("second CancelAnswer = %+v", again)
	}
	afterEvents, err := service.ReplayEvents(ctx, principal, "req-pending-cancel", 0)
	if err != nil {
		t.Fatalf("ReplayEvents after second cancel: %v", err)
	}
	if len(afterEvents) != beforeCount {
		t.Fatalf("second cancel appended duplicate events: %d -> %d", beforeCount, len(afterEvents))
	}
}

func TestCancelAnswerRunningAsyncWorkerStopsLLMAndPreservesCancelledStatus(t *testing.T) {
	chatter := &blockingChatter{started: make(chan struct{})}
	service, db, publisher := newFailureFixture(t, chatter, 10*time.Second)
	notifier := &spyCancelNotifier{}
	service.SetCancelNotifier(notifier)

	ctx := context.Background()
	principal, _, jobID := prepareFailureTask(t, service, publisher, "req-running-cancel")
	task := publisher.tasks[0]

	workerDone := make(chan error, 1)
	go func() { workerDone <- service.RunAnswer(ctx, task) }()

	select {
	case <-chatter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("async worker did not reach LLM generation")
	}

	res, err := service.CancelAnswer(ctx, principal, "req-running-cancel")
	if err != nil {
		t.Fatalf("CancelAnswer running job: %v", err)
	}
	if res.Status != AnswerJobCancelled || res.AlreadyTerminal || !res.CancelledLocal {
		t.Fatalf("running cancel result = %+v", res)
	}
	if notifier.count() != 1 {
		t.Fatalf("expected CancelNotifier called once, got %d", notifier.count())
	}

	select {
	case runErr := <-workerDone:
		if runErr != nil {
			t.Fatalf("cancelled RunAnswer must exit cleanly with nil, got %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunAnswer did not abort immediately after CancelAnswer")
	}

	var job models.AnswerJob
	if err := db.First(&job, "id = ?", jobID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobCancelled || job.ErrorCode != CodeCancelled || job.LeaseOwner != "" || job.LeaseUntil != nil {
		t.Fatalf("job must stay CANCELLED (not overwritten to FAILED): %+v", job)
	}

	// Late FailAnswerJob (e.g. from retry exhaustion) must NOT overwrite CANCELLED.
	if err := service.FailAnswerJob(ctx, jobID, CodeWorkerLost, "late"); err != nil {
		t.Fatalf("FailAnswerJob after cancel: %v", err)
	}
	if err := db.First(&job, "id = ?", jobID).Error; err != nil {
		t.Fatalf("reload job after FailAnswerJob: %v", err)
	}
	if job.Status != AnswerJobCancelled {
		t.Fatalf("FailAnswerJob overwrote CANCELLED status to %s", job.Status)
	}

	// Worker must not have written a bogus FAILED assistant message.
	var msgCount int64
	if err := db.Model(&models.Message{}).Where("request_id = ? AND role = ?", "req-running-cancel", MessageRoleAssistant).Count(&msgCount).Error; err != nil {
		t.Fatalf("count assistant messages: %v", err)
	}
	if msgCount != 0 {
		t.Fatalf("cancelled worker must not persist FAILED assistant message, got %d", msgCount)
	}

	// SSE stream ends with EventError(cancelled) + EventComplete(CANCELLED).
	events, err := service.ReplayEvents(ctx, principal, "req-running-cancel", 0)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(events) < 2 || events[len(events)-2].Type != EventError || events[len(events)-2].Data["code"] != CodeCancelled ||
		events[len(events)-1].Type != EventComplete || events[len(events)-1].Data["status"] != AnswerCancelled {
		t.Fatalf("unexpected terminal events: %+v", events)
	}
}

func TestCancelAnswerAlreadyCompletedIsIdempotent(t *testing.T) {
	service, db, _, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "done"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-done",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	if err := service.RunAnswer(ctx, publisher.tasks[0]); err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}

	eventsBefore, err := service.ReplayEvents(ctx, principal, "req-done", 0)
	if err != nil {
		t.Fatalf("ReplayEvents before: %v", err)
	}

	res, err := service.CancelAnswer(ctx, principal, "req-done")
	if err != nil {
		t.Fatalf("CancelAnswer completed job: %v", err)
	}
	if !res.AlreadyTerminal || res.Status != AnswerJobCompleted {
		t.Fatalf("completed cancel result = %+v, want AlreadyTerminal=true Status=COMPLETED", res)
	}

	var job models.AnswerJob
	if err := db.First(&job, "id = ?", publisher.tasks[0].JobID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobCompleted {
		t.Fatalf("completed job status mutated to %s", job.Status)
	}
	eventsAfter, err := service.ReplayEvents(ctx, principal, "req-done", 0)
	if err != nil {
		t.Fatalf("ReplayEvents after: %v", err)
	}
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("cancelling completed job appended events: %d -> %d", len(eventsBefore), len(eventsAfter))
	}

	// Also verify already-completed sync request (no answer_jobs row).
	syncSvc, _, _ := newAskFixture(t, "The answer is 42 [1].")
	syncConv, err := syncSvc.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "sync-done"})
	if err != nil {
		t.Fatalf("sync CreateConversation: %v", err)
	}
	if _, err := syncSvc.Ask(ctx, principal, AskInput{
		ConversationID: syncConv.ID, Query: "What is the answer?", RequestID: "req-sync-done",
	}, nil); err != nil {
		t.Fatalf("sync Ask: %v", err)
	}
	syncCancel, err := syncSvc.CancelAnswer(ctx, principal, "req-sync-done")
	if err != nil {
		t.Fatalf("CancelAnswer completed sync: %v", err)
	}
	if !syncCancel.AlreadyTerminal || syncCancel.Status != AnswerCompleted {
		t.Fatalf("sync completed cancel = %+v", syncCancel)
	}
}

func TestCancelAnswerAuthorizationAndCrossTenantIsolation(t *testing.T) {
	service, db, _, _ := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()

	// Seed a regular member, a tenant admin in tenant-a, and an owner in tenant-b.
	memberships := []models.Membership{
		{TenantID: "tenant-a", UserID: "member-b", Role: "member"},
		{TenantID: "tenant-a", UserID: "admin-a", Role: "admin"},
		{TenantID: "tenant-b", UserID: "admin-b", Role: "owner"},
	}
	for _, m := range memberships {
		if err := db.Create(&m).Error; err != nil {
			t.Fatalf("seed membership %+v: %v", m, err)
		}
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}

	owner := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	conv, err := service.CreateConversation(ctx, owner, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "authz"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, owner, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-authz",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}

	// 1. Unauthenticated / invalid input checks.
	if _, err := service.CancelAnswer(ctx, authz.Principal{}, "req-authz"); !errors.Is(err, apperror.ErrUnauthenticated) {
		t.Fatalf("empty principal = %v, want ErrUnauthenticated", err)
	}
	if _, err := service.CancelAnswer(ctx, owner, "   "); err == nil {
		t.Fatal("empty requestID must fail")
	} else if _, ok := apperror.AsValidation(err); !ok {
		t.Fatalf("empty requestID = %v, want ValidationError", err)
	}
	if _, err := service.CancelAnswer(ctx, owner, "req-does-not-exist"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("missing requestID = %v, want ErrNotFound", err)
	}

	// 2. Cross-tenant caller (even tenant-b owner) gets 404 NotFound (no existence leak).
	crossTenant := authz.Principal{SubjectID: "admin-b", TenantID: "tenant-b", CredentialType: "session"}
	if _, err := service.CancelAnswer(ctx, crossTenant, "req-authz"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-tenant cancel = %v, want ErrNotFound", err)
	}

	// 3. Same-tenant non-owner member gets 403 Forbidden.
	otherMember := authz.Principal{SubjectID: "member-b", TenantID: "tenant-a", CredentialType: "session"}
	if _, err := service.CancelAnswer(ctx, otherMember, "req-authz"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("same-tenant non-owner cancel = %v, want ErrForbidden", err)
	}

	// 4. API key belonging to admin-a cannot exercise tenant operator override on another user's job.
	adminAPIKey := authz.Principal{
		SubjectID: "admin-a", TenantID: "tenant-a", CredentialType: "api_key",
		Capabilities: []string{"knowledge_base:read", "knowledge_base:manage_members"},
	}
	if _, err := service.CancelAnswer(ctx, adminAPIKey, "req-authz"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("admin api_key cancelling other user = %v, want ErrForbidden", err)
	}

	// 4b. KB-scoped API key belonging to owner cannot cancel owner's request in a disallowed KB.
	wrongKBAPIKey := authz.Principal{
		SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "api_key",
		APIKeyKnowledgeBaseIDs: []string{"kb-other"},
	}
	if _, err := service.CancelAnswer(ctx, wrongKBAPIKey, "req-authz"); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("wrong-kb api_key cancelling own job = %v, want ErrForbidden", err)
	}

	// 5. Same-tenant admin session CAN cancel another user's job and terminates owner's SSE stream.
	tenantAdmin := authz.Principal{SubjectID: "admin-a", TenantID: "tenant-a", CredentialType: "session"}
	adminRes, err := service.CancelAnswer(ctx, tenantAdmin, "req-authz")
	if err != nil {
		t.Fatalf("tenant admin cancel: %v", err)
	}
	if adminRes.Status != AnswerJobCancelled || adminRes.AlreadyTerminal {
		t.Fatalf("tenant admin cancel result = %+v", adminRes)
	}
	ownerEvents, err := service.ReplayEvents(ctx, owner, "req-authz", 0)
	if err != nil {
		t.Fatalf("owner ReplayEvents after admin cancel: %v", err)
	}
	if len(ownerEvents) < 2 || ownerEvents[len(ownerEvents)-1].Type != EventComplete || ownerEvents[len(ownerEvents)-1].Data["status"] != AnswerCancelled {
		t.Fatalf("owner stream did not receive admin cancel terminal event: %+v", ownerEvents)
	}
}

func TestCancelAnswerConcurrentRaceAndCancelLocalHook(t *testing.T) {
	chatter := &blockingChatter{started: make(chan struct{})}
	service, _, publisher := newFailureFixture(t, chatter, 10*time.Second)
	ctx := context.Background()
	principal, _, _ := prepareFailureTask(t, service, publisher, "req-race")
	task := publisher.tasks[0]

	workerDone := make(chan error, 1)
	go func() { workerDone <- service.RunAnswer(ctx, task) }()
	select {
	case <-chatter.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}

	const goroutines = 8
	var (
		wg            sync.WaitGroup
		transitionedN atomic.Int32
		terminalN     atomic.Int32
		errN          atomic.Int32
	)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			res, err := service.CancelAnswer(ctx, principal, "req-race")
			if err != nil {
				errN.Add(1)
				return
			}
			if res.AlreadyTerminal {
				terminalN.Add(1)
			} else {
				transitionedN.Add(1)
			}
		}()
	}
	wg.Wait()

	if err := <-workerDone; err != nil {
		t.Fatalf("worker exit err = %v", err)
	}
	if errN.Load() != 0 {
		t.Fatalf("expected 0 errors from concurrent cancels, got %d", errN.Load())
	}
	if transitionedN.Load() != 1 || terminalN.Load() != goroutines-1 {
		t.Fatalf("expected exactly 1 transition and %d idempotent AlreadyTerminal, got %d / %d",
			goroutines-1, transitionedN.Load(), terminalN.Load())
	}

	events, err := service.ReplayEvents(ctx, principal, "req-race", 0)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	completeCount := 0
	for _, ev := range events {
		if ev.Type == EventComplete {
			completeCount++
		}
	}
	if completeCount != 1 {
		t.Fatalf("expected exactly 1 EventComplete under concurrent cancels, got %d (%+v)", completeCount, events)
	}

	// Verify CancelLocal standalone cross-replica hook.
	if service.CancelLocal("tenant-a", "req-nonexistent") {
		t.Fatal("CancelLocal must return false when no in-flight entry exists")
	}
	subCtx, entry, unregister := service.registerActiveCancel(ctx, "tenant-a", "user-a", "conv-1", "req-local-hook")
	defer unregister()
	if !service.CancelLocal("tenant-a", "req-local-hook") {
		t.Fatal("CancelLocal must return true for registered request")
	}
	if subCtx.Err() == nil || !entry.explicitCancel.Load() || !isExplicitCancel(subCtx) {
		t.Fatal("CancelLocal did not cancel subCtx and mark explicitCancel")
	}
}

func TestCancelAsyncJobAtomicSingleTransactionRollsBackOnEventInsertFailure(t *testing.T) {
	service, db, _, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "atomic-cancel"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-atomic-cancel",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]

	// Inject a SQLite trigger that aborts inserting terminal stream_events to simulate
	// a DB/crash failure between updating answer_jobs and writing terminal events.
	if err := db.Exec(`
		CREATE TRIGGER fail_cancel_event_insert
		BEFORE INSERT ON stream_events
		WHEN NEW.request_id = 'req-atomic-cancel' AND NEW.event_type = 'complete'
		BEGIN
			SELECT RAISE(ABORT, 'simulated crash before terminal complete event');
		END;
	`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	if _, err := service.CancelAnswer(ctx, principal, "req-atomic-cancel"); err == nil {
		t.Fatal("expected CancelAnswer to fail when terminal stream_events insert fails")
	}

	// Because CancelIfOwnedOrRunningWithTerminalEvents runs in ONE transaction,
	// answer_jobs MUST roll back to QUEUED (never stranded as CANCELLED without EventComplete).
	var job models.AnswerJob
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("load job after rollback: %v", err)
	}
	if job.Status != AnswerJobQueued {
		t.Fatalf("job status after failed atomic cancel = %q, want %q (must roll back)", job.Status, AnswerJobQueued)
	}
	var cancelEvents int64
	if err := db.Model(&models.StreamEvent{}).
		Where("request_id = ? AND event_type IN ?", "req-atomic-cancel", []string{EventError, EventComplete}).
		Count(&cancelEvents).Error; err != nil {
		t.Fatalf("count events after rollback: %v", err)
	}
	if cancelEvents != 0 {
		t.Fatalf("expected 0 partial terminal events after rollback, got %d", cancelEvents)
	}

	// Drop trigger and retry CancelAnswer -> succeeds atomically with status=CANCELLED + both terminal events.
	if err := db.Exec(`DROP TRIGGER fail_cancel_event_insert`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	res, err := service.CancelAnswer(ctx, principal, "req-atomic-cancel")
	if err != nil {
		t.Fatalf("CancelAnswer retry after recovery: %v", err)
	}
	if res.Status != status.Cancelled || res.AlreadyTerminal {
		t.Fatalf("unexpected retry cancel result: %+v", res)
	}
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobCancelled {
		t.Fatalf("job status after retry = %q, want CANCELLED", job.Status)
	}
	events, err := service.ReplayEvents(ctx, principal, "req-atomic-cancel", 0)
	if err != nil || len(events) < 2 || events[len(events)-2].Type != EventError || events[len(events)-1].Type != EventComplete {
		t.Fatalf("expected atomic EventError + EventComplete, got events=%+v err=%v", events, err)
	}
}
