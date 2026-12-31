package conversation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestAskPersistsEventCompleteEvenWhenClientDisconnectsOnEventAnswer(t *testing.T) {
	service, _, _ := newAskFixture(t, "The answer is documented [1].")
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(context.Background(), principal, CreateConversationInput{
		KnowledgeBaseID: "kb-a", Title: "disconnect",
	})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	writeErr := errors.New("broken pipe: client disconnected")
	_, err = service.Ask(context.Background(), principal, AskInput{
		ConversationID: conv.ID,
		Query:          "What is documented?",
		RequestID:      "req-disconnect-complete",
	}, func(ev Event) error {
		if ev.Type == EventAnswer {
			return writeErr
		}
		return nil
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("expected transport write error surfaced, got %v", err)
	}

	// Reconnecting client replaying events MUST see BOTH EventAnswer AND EventComplete!
	replayed, err := service.ReplayEvents(context.Background(), principal, "req-disconnect-complete", 0)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(replayed) < 2 {
		t.Fatalf("expected terminal events persisted, got %+v", replayed)
	}
	last := replayed[len(replayed)-1]
	prev := replayed[len(replayed)-2]
	if prev.Type != EventAnswer || last.Type != EventComplete {
		t.Fatalf("expected [..., EventAnswer, EventComplete] on replay after disconnect, got prev=%s last=%s (all=%+v)", prev.Type, last.Type, replayed)
	}
	if last.Data["status"] != AnswerCompleted {
		t.Fatalf("EventComplete status = %v, want %s", last.Data["status"], AnswerCompleted)
	}
}

type trackingBudgetResolver struct {
	plan          modelregistry.ChatRoutePlan
	checkCalls    []string
	readOnlyCalls []string
	releaseCalls  []string
	recordedUsage []modelregistry.UsageRecordInput
	budgetErr     error
	readOnlyErr   error
}

func (r *trackingBudgetResolver) ChatModel(context.Context, string, string) (string, error) {
	if len(r.plan.Candidates) > 0 {
		return r.plan.Candidates[0], nil
	}
	return "chat-primary", nil
}

func (r *trackingBudgetResolver) ResolveChatChain(context.Context, string, string) (modelregistry.ChatRoutePlan, error) {
	if len(r.plan.Candidates) == 0 {
		return modelregistry.ChatRoutePlan{Primary: "chat-primary", Candidates: []string{"chat-primary"}}, nil
	}
	return r.plan, nil
}

func (r *trackingBudgetResolver) RecordFallbackAudit(context.Context, string, string, string, string, string, string, string, string) {
}

func (r *trackingBudgetResolver) RecordFallbackSuppressed(string, string) {}

func (r *trackingBudgetResolver) CheckBudget(_ context.Context, _, _, _, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	r.checkCalls = append(r.checkCalls, requestID)
	if r.budgetErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, r.budgetErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK}, nil
}

func (r *trackingBudgetResolver) CheckBudgetReadOnly(_ context.Context, _, _, _, requestID, _ string) (modelregistry.BudgetCheckResult, error) {
	r.readOnlyCalls = append(r.readOnlyCalls, requestID)
	if r.readOnlyErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, r.readOnlyErr
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK}, nil
}

func (r *trackingBudgetResolver) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	r.releaseCalls = append(r.releaseCalls, requestID)
}

func (r *trackingBudgetResolver) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	r.recordedUsage = append(r.recordedUsage, input)
	return nil
}

func TestFailedAskReleasesBudgetReservation(t *testing.T) {
	base, db, _ := newAskFixture(t, "unused")
	gov := &trackingBudgetResolver{}
	failingChatter := &scriptedModelChatter{
		handle: func(context.Context, model.ChatRequest, int) (model.ChatResponse, error) {
			return model.ChatResponse{}, errors.New("upstream 500 boom")
		},
	}
	svc := NewService(Options{
		Stores:    NewPostgresStores(db),
		Authz:     base.authz,
		Retrieval: base.retrieval,
		Chat:      failingChatter,
		Models:    gov,
		Prompts:   base.prompts,
	})
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := svc.CreateConversation(context.Background(), principal, CreateConversationInput{
		KnowledgeBaseID: "kb-a", Title: "fail-release",
	})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	res, err := svc.Ask(context.Background(), principal, AskInput{
		ConversationID: conv.ID, Query: "What is documented?", RequestID: "req-fail-rel",
	}, nil)
	if err != nil {
		t.Fatalf("Ask should record failed terminal answer cleanly, got err: %v", err)
	}
	if res.Status != AnswerFailed {
		t.Fatalf("status = %s, want %s", res.Status, AnswerFailed)
	}
	if len(gov.checkCalls) != 1 || gov.checkCalls[0] != "req-fail-rel" {
		t.Fatalf("expected 1 CheckBudget call, got %v", gov.checkCalls)
	}
	if len(gov.releaseCalls) == 0 || gov.releaseCalls[0] != "req-fail-rel" {
		t.Fatalf("failed LLM call MUST release budget reservation, got releaseCalls=%v", gov.releaseCalls)
	}
}

func TestAsyncPrepareAnswerUsesReadOnlyBudgetAndRunAnswerCompletesJobAtomicallyInTx(t *testing.T) {
	base, db, _ := newAskFixture(t, "Documented answer [1].")
	if err := db.AutoMigrate(&models.AnswerJob{}); err != nil {
		t.Fatalf("migrate answer jobs: %v", err)
	}
	gov := &trackingBudgetResolver{}
	publisher := &fakeAnswerPublisher{}
	baseStore := NewPostgresAnswerJobStore(db)
	var statusAfterOwnedLeaseTx string
	var updateCallsOutsideTx int
	spyStore := &atomicCompletionSpyJobStore{
		PostgresAnswerJobStore: baseStore,
		onAfterOwnedLeaseTx: func(jobID string) {
			var row models.AnswerJob
			if err := db.First(&row, "id = ?", jobID).Error; err == nil {
				statusAfterOwnedLeaseTx = row.Status
			}
		},
		onUpdateIfOwnedOutsideTx: func() {
			updateCallsOutsideTx++
		},
	}
	stores := NewPostgresStores(db)
	stores.Jobs = spyStore

	svc := NewService(Options{
		Stores:          stores,
		Authz:           base.authz,
		Retrieval:       base.retrieval,
		Chat:            base.chat,
		Models:          gov,
		Prompts:         base.prompts,
		AnswerPublisher: publisher,
		AsyncEnabled:    true,
		AnswerLease:     time.Minute,
	})
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := svc.CreateConversation(context.Background(), principal, CreateConversationInput{
		KnowledgeBaseID: "kb-a", Title: "async-atomic",
	})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	// 1. PrepareAnswer on API replica MUST call CheckBudgetReadOnly (NEVER CheckBudget).
	if _, err := svc.PrepareAnswer(context.Background(), principal, AskInput{
		ConversationID: conv.ID, Query: "What is documented?", RequestID: "req-async-atomic",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	if len(gov.readOnlyCalls) != 1 || gov.readOnlyCalls[0] != "req-async-atomic" {
		t.Fatalf("PrepareAnswer must call CheckBudgetReadOnly, got readOnly=%v check=%v", gov.readOnlyCalls, gov.checkCalls)
	}
	if len(gov.checkCalls) != 0 {
		t.Fatalf("PrepareAnswer must NOT acquire a reservation on API replica, got checkCalls=%v", gov.checkCalls)
	}
	if len(publisher.tasks) != 1 {
		t.Fatalf("expected 1 queued task, got %d", len(publisher.tasks))
	}

	// 2. RunAnswer on Worker replica acquires budget, executes, and completes answer_jobs
	//    INSIDE the exact same WithOwnedLeaseTx transaction as finishAnswer!
	if err := svc.RunAnswer(context.Background(), publisher.tasks[0]); err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}
	if len(gov.checkCalls) != 1 || gov.checkCalls[0] != "req-async-atomic" {
		t.Fatalf("RunAnswer must call CheckBudget on worker, got %v", gov.checkCalls)
	}
	if statusAfterOwnedLeaseTx != AnswerJobCompleted {
		t.Fatalf("answer_jobs.status immediately after WithOwnedLeaseTx = %q, want %q (must complete atomically inside tx)", statusAfterOwnedLeaseTx, AnswerJobCompleted)
	}
	if updateCallsOutsideTx != 0 {
		t.Fatalf("expected 0 post-tx UpdateIfOwned calls after atomic tx completion, got %d", updateCallsOutsideTx)
	}

	// 3. SweepStaleAnswers after completion finds 0 stale jobs and never appends worker_lost.
	swept, err := svc.SweepStaleAnswers(context.Background(), time.Now().Add(time.Hour), 10)
	if err != nil || swept != 0 {
		t.Fatalf("SweepStaleAnswers = (%d, %v), want (0, nil)", swept, err)
	}
}

type atomicCompletionSpyJobStore struct {
	*PostgresAnswerJobStore
	inOwnedTx                bool
	onAfterOwnedLeaseTx      func(jobID string)
	onUpdateIfOwnedOutsideTx func()
}

func (s *atomicCompletionSpyJobStore) WithOwnedLeaseTx(ctx context.Context, jobID, tenantID, leaseOwner string, fn func(txCtx context.Context) error) (bool, error) {
	s.inOwnedTx = true
	owned, err := s.PostgresAnswerJobStore.WithOwnedLeaseTx(ctx, jobID, tenantID, leaseOwner, fn)
	s.inOwnedTx = false
	if err == nil && owned && s.onAfterOwnedLeaseTx != nil {
		s.onAfterOwnedLeaseTx(jobID)
	}
	return owned, err
}

func (s *atomicCompletionSpyJobStore) UpdateIfOwned(ctx context.Context, jobID, tenantID, leaseOwner string, values map[string]any) (bool, error) {
	if !s.inOwnedTx && s.onUpdateIfOwnedOutsideTx != nil {
		s.onUpdateIfOwnedOutsideTx()
	}
	return s.PostgresAnswerJobStore.UpdateIfOwned(ctx, jobID, tenantID, leaseOwner, values)
}
