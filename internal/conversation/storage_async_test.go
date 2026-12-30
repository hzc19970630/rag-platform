package conversation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/contracts/tasks"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gorm.io/gorm"
)

func TestAnswerJobStoreLifecycle(t *testing.T) {
	db := newTestConversationDB(t)
	store := NewPostgresAnswerJobStore(db)
	ctx := context.Background()
	now := time.Now().UTC()
	job := models.AnswerJob{
		ID: "job-1", TenantID: "tenant-a", UserID: "user-a", ConversationID: "conv-1",
		RequestID: "req-1", Status: AnswerJobQueued, CreatedAt: now, UpdatedAt: now,
	}

	created, isNew, err := store.CreateOrLoad(ctx, job)
	if err != nil || !isNew || created.ID != "job-1" {
		t.Fatalf("CreateOrLoad = %+v, %v, %v", created, isNew, err)
	}
	duplicate := job
	duplicate.ID = "job-2"
	existing, isNew, err := store.CreateOrLoad(ctx, duplicate)
	if err != nil || isNew || existing.ID != "job-1" {
		t.Fatalf("duplicate CreateOrLoad = %+v, %v, %v", existing, isNew, err)
	}

	claimed, ok, err := store.Claim(ctx, "job-1", "tenant-a", now.Add(time.Minute), now)
	if err != nil || !ok || claimed.Attempts != 1 || claimed.Status != AnswerJobRunning {
		t.Fatalf("Claim = %+v, %v, %v", claimed, ok, err)
	}
	if _, ok, err := store.Claim(ctx, "job-1", "tenant-a", now.Add(time.Minute), now); err != nil || ok {
		t.Fatalf("second Claim = %v, %v; want held lease", ok, err)
	}
	if ok, err := store.Exists(ctx, "job-1", "tenant-a"); err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if ok, err := store.Exists(ctx, "job-1", "tenant-b"); err != nil || ok {
		t.Fatalf("cross-tenant Exists = %v, %v", ok, err)
	}
	if _, err := store.Load(ctx, "missing"); err == nil {
		t.Fatal("Load missing must fail")
	}
	if err := store.Update(ctx, "job-1", "tenant-a", map[string]any{"status": AnswerJobRunning, "error_code": "probe"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	loaded, err := store.Load(ctx, "job-1")
	if err != nil || loaded.ErrorCode != "probe" {
		t.Fatalf("Load = %+v, %v", loaded, err)
	}
	first, err := store.NextSequence(ctx, "job-1", "tenant-a")
	if err != nil || first != 1 {
		t.Fatalf("NextSequence = %d, %v", first, err)
	}
	second, err := store.NextSequence(ctx, "job-1", "tenant-a")
	if err != nil || second != 2 {
		t.Fatalf("NextSequence = %d, %v", second, err)
	}

	past := now.Add(-time.Minute)
	if err := store.Update(ctx, "job-1", "tenant-a", map[string]any{"lease_until": &past}); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	stale, err := store.SweepStale(ctx, now, 10)
	if err != nil || len(stale) != 1 || stale[0].ID != "job-1" {
		t.Fatalf("SweepStale = %+v, %v", stale, err)
	}
	loaded, err = store.Load(ctx, "job-1")
	if err != nil || loaded.Status != AnswerJobFailed || loaded.ErrorCode != CodeWorkerLost {
		t.Fatalf("swept job = %+v, %v", loaded, err)
	}

	if _, ok, err := store.Claim(ctx, "job-1", "tenant-a", now.Add(time.Minute), now); err != nil || ok {
		t.Fatalf("failed job must not be claimable: %v, %v", ok, err)
	}
}

func TestSessionStoreLifecycle(t *testing.T) {
	db := newTestConversationDB(t)
	store := NewPostgresSessionStore(db)
	ctx := context.Background()
	now := time.Now().UTC()
	conversations := []models.Conversation{
		{ID: "conv-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "user-a", Title: "One", CreatedAt: now, UpdatedAt: now},
		{ID: "conv-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-b", UserID: "user-a", Title: "Two", CreatedAt: now, UpdatedAt: now.Add(time.Minute)},
		{ID: "conv-3", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "user-b", Title: "Other", CreatedAt: now, UpdatedAt: now},
	}
	for index := range conversations {
		if err := store.Create(ctx, conversations[index]); err != nil {
			t.Fatalf("Create conversation: %v", err)
		}
	}
	rows, err := store.List(ctx, "tenant-a", "user-a", []string{"kb-a", "kb-b"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("List = %d, %v", len(rows), err)
	}
	rows, err = store.List(ctx, "tenant-a", "user-a", []string{"kb-a"})
	if err != nil || len(rows) != 1 || rows[0].ID != "conv-1" {
		t.Fatalf("filtered List = %+v, %v", rows, err)
	}
	if _, err := store.Load(ctx, "tenant-a", "user-b", "conv-1"); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-user Load = %v, want not found", err)
	}
	loaded, err := store.Load(ctx, "tenant-a", "user-a", "conv-1")
	if err != nil || loaded.Title != "One" {
		t.Fatalf("Load = %+v, %v", loaded, err)
	}

	messages := []models.Message{
		{ID: "msg-2", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: "conv-1", UserID: "user-a", Role: MessageRoleAssistant, Content: "second", Status: MessageStatusCompleted, CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute)},
		{ID: "msg-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: "conv-1", UserID: "user-a", Role: MessageRoleUser, Content: "first", Status: MessageStatusCompleted, CreatedAt: now, UpdatedAt: now},
	}
	for index := range messages {
		if err := db.Create(&messages[index]).Error; err != nil {
			t.Fatalf("seed message: %v", err)
		}
	}
	listed, err := store.Messages(ctx, "tenant-a", "conv-1")
	if err != nil || len(listed) != 2 || listed[0].ID != "msg-1" || listed[1].ID != "msg-2" {
		t.Fatalf("Messages = %+v, %v", listed, err)
	}
	if err := store.Touch(ctx, "tenant-a", "conv-1", map[string]any{"title": "Renamed"}); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	loaded, err = store.Load(ctx, "tenant-a", "user-a", "conv-1")
	if err != nil || loaded.Title != "Renamed" {
		t.Fatalf("touched conversation = %+v, %v", loaded, err)
	}
}

func TestConversationServiceSessionReads(t *testing.T) {
	service, db, _, _ := newAsyncFixture(t, "unused")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}

	if _, err := service.CreateConversation(ctx, principal, CreateConversationInput{}); err == nil {
		t.Fatal("empty knowledge base must be rejected")
	}
	if _, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-b"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("unauthorized knowledge base = %v, want forbidden", err)
	}
	conversation, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: strings.Repeat("t", 500)})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if len([]rune(conversation.Title)) > conversationTitleMaxRunes {
		t.Fatalf("title was not truncated: %d", len([]rune(conversation.Title)))
	}
	listed, err := service.ListConversations(ctx, principal)
	if err != nil || len(listed) != 1 || listed[0].ID != conversation.ID {
		t.Fatalf("ListConversations = %+v, %v", listed, err)
	}
	if _, err := service.ListConversations(ctx, authz.Principal{SubjectID: "ghost", TenantID: "tenant-a"}); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("ghost ListConversations = %v, want forbidden", err)
	}

	now := time.Now().UTC()
	if err := db.Create(&models.Message{
		ID: "msg-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: conversation.ID,
		UserID: "user-a", RequestID: "req-1", Role: MessageRoleUser, Content: "hello",
		Status: MessageStatusCompleted, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed message: %v", err)
	}
	versionID, chunkID := "ver-1", "chunk-1"
	if err := db.Create(&models.MessageCitation{
		ID: "cit-1", MessageID: "msg-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
		DocumentID: "doc-1", DocumentVersionID: &versionID, ChunkID: &chunkID,
		CitationIndex: 1, Rank: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed citation: %v", err)
	}
	views, err := service.ListMessages(ctx, principal, conversation.ID)
	if err != nil || len(views) != 1 || len(views[0].Citations) != 1 {
		t.Fatalf("ListMessages = %+v, %v", views, err)
	}
	if _, err := service.ListMessages(ctx, principal, ""); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("empty conversation id = %v, want not found", err)
	}
	if _, err := service.ListMessages(ctx, authz.Principal{SubjectID: "user-b", TenantID: "tenant-a"}, conversation.ID); !errors.Is(err, apperror.ErrNotFound) {
		t.Fatalf("cross-user messages = %v, want not found", err)
	}

	// Revoking a member's KB access must block reading historical messages/citations.
	member := authz.Principal{SubjectID: "member-a", TenantID: "tenant-a", CredentialType: "session"}
	if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "member-a", Role: "member"}).Error; err != nil {
		t.Fatalf("seed member: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "member-a", Role: "viewer"}).Error; err != nil {
		t.Fatalf("seed kb member: %v", err)
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump revision: %v", err)
	}
	memberConv, err := service.CreateConversation(ctx, member, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "member"})
	if err != nil {
		t.Fatalf("member CreateConversation: %v", err)
	}
	if err := db.Create(&models.Message{
		ID: "msg-member-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", ConversationID: memberConv.ID,
		UserID: "member-a", RequestID: "req-m1", Role: MessageRoleAssistant, Content: "secret [1]",
		Status: MessageStatusCompleted, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed member message: %v", err)
	}
	if views, err := service.ListMessages(ctx, member, memberConv.ID); err != nil || len(views) != 1 {
		t.Fatalf("member ListMessages before revocation = %+v, %v", views, err)
	}
	if err := db.Where("knowledge_base_id = ? AND user_id = ?", "kb-a", "member-a").Delete(&models.KnowledgeBaseMember{}).Error; err != nil {
		t.Fatalf("revoke kb membership: %v", err)
	}
	if err := service.authz.BumpRevision(ctx, "tenant-a"); err != nil {
		t.Fatalf("bump authz revision: %v", err)
	}
	if _, err := service.ListMessages(ctx, member, memberConv.ID); !errors.Is(err, apperror.ErrForbidden) {
		t.Fatalf("ListMessages after KB revocation = %v, want ErrForbidden", err)
	}
}

func TestFailAnswerJobIsTerminalAndIdempotent(t *testing.T) {
	service, db, _, _ := newAsyncFixture(t, "unused")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conversation, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "failure"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	prepared, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conversation.ID, Query: "question", RequestID: "req-fail",
	})
	if err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	var job models.AnswerJob
	if err := db.First(&job, "request_id = ?", prepared.RequestID).Error; err != nil {
		t.Fatalf("load job: %v", err)
	}
	if service.AsyncEnabled() != true {
		t.Fatal("async should be enabled in the fixture")
	}
	if err := service.FailAnswerJob(ctx, "", "code", "message"); err != nil {
		t.Fatalf("empty FailAnswerJob = %v", err)
	}
	if err := service.FailAnswerJob(ctx, "missing", "code", "message"); err == nil {
		t.Fatal("missing job must return the store error")
	}
	if err := service.FailAnswerJob(ctx, job.ID, CodeWorkerError, "boom"); err != nil {
		t.Fatalf("FailAnswerJob: %v", err)
	}
	if err := db.First(&job, "id = ?", job.ID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobFailed || job.ErrorCode != CodeWorkerError {
		t.Fatalf("failed job = %+v", job)
	}
	var events int64
	if err := db.Model(&models.StreamEvent{}).Where("request_id = ?", job.RequestID).Count(&events).Error; err != nil {
		t.Fatalf("count events: %v", err)
	}
	if events < 2 {
		t.Fatalf("terminal events = %d, want at least 2", events)
	}
	if err := service.FailAnswerJob(ctx, job.ID, CodeWorkerError, "again"); err != nil {
		t.Fatalf("second FailAnswerJob = %v", err)
	}
}

func TestRunAnswerIsIdempotentAfterCompletion(t *testing.T) {
	service, db, chat, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conversation, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "idempotent"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conversation.ID, Query: "What is the answer?", RequestID: "req-run",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]
	if err := service.RunAnswer(ctx, task); err != nil {
		t.Fatalf("RunAnswer: %v", err)
	}
	calls := chat.calls
	if err := service.RunAnswer(ctx, task); err != nil {
		t.Fatalf("repeat RunAnswer: %v", err)
	}
	if chat.calls != calls {
		t.Fatalf("repeat RunAnswer generated another answer: %d -> %d", calls, chat.calls)
	}
	var job models.AnswerJob
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("load job: %v", err)
	}
	if job.Status != AnswerJobCompleted {
		t.Fatalf("job status = %s, want completed", job.Status)
	}
	if err := service.RunAnswer(ctx, tasks.Answer{}); err == nil {
		t.Fatal("task without identity must be rejected")
	}
}

func TestSweepStaleAnswersFailsExpiredJobs(t *testing.T) {
	service, db, _, _ := newAsyncFixture(t, "unused")
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	job := models.AnswerJob{
		ID: "job-stale", TenantID: "tenant-a", UserID: "user-a", ConversationID: "conv-a",
		RequestID: "req-stale", Status: AnswerJobRunning, LeaseOwner: "worker", LeaseUntil: &past,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatalf("seed stale job: %v", err)
	}
	purged, err := service.SweepStaleAnswers(ctx, now, 10)
	if err != nil || purged != 1 {
		t.Fatalf("SweepStaleAnswers = %d, %v", purged, err)
	}
	if err := db.First(&job, "id = ?", "job-stale").Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobFailed || job.ErrorCode != CodeWorkerLost {
		t.Fatalf("swept job = %+v", job)
	}
}

func newTestConversationDB(t *testing.T) *gorm.DB {
	t.Helper()
	_, db, _, _ := newAsyncFixture(t, "unused")
	return db
}

type failingAnswerPublisher struct{ err error }

func (p failingAnswerPublisher) PublishAnswer(context.Context, tasks.Answer) error { return p.err }

func TestPrepareAnswerRequiresPublisherAndReportsQueueFailure(t *testing.T) {
	service, db, _, _ := newAsyncFixture(t, "unused")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conversation, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "publisher"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	noPublisher := NewService(Options{
		Stores: NewPostgresStores(db), Authz: service.authz, Retrieval: service.retrieval,
		Chat: service.chat, Prompts: service.prompts, Timeout: 5 * time.Second, AsyncEnabled: true,
	})
	if _, err := noPublisher.PrepareAnswer(ctx, principal, AskInput{ConversationID: conversation.ID, Query: "q", RequestID: "req-no-publisher"}); err == nil || !strings.Contains(err.Error(), "publisher is not configured") {
		t.Fatalf("PrepareAnswer without publisher = %v", err)
	}

	service.answers = failingAnswerPublisher{err: errors.New("queue down")}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{ConversationID: conversation.ID, Query: "q", RequestID: "req-queue-down"}); err == nil || !strings.Contains(err.Error(), "enqueue answer job") {
		t.Fatalf("PrepareAnswer with failing publisher = %v", err)
	}
	var failed models.AnswerJob
	if err := db.First(&failed, "request_id = ?", "req-queue-down").Error; err != nil {
		t.Fatalf("load failed job: %v", err)
	}
	if failed.Status != AnswerJobFailed || failed.ErrorCode != CodeQueueUnavailable {
		t.Fatalf("failed job = %+v", failed)
	}

	if purged, err := service.SweepStaleAnswers(ctx, time.Now().UTC(), 0); err != nil || purged != 0 {
		t.Fatalf("empty sweep = %d, %v", purged, err)
	}
}

func TestAsyncPreservesAPIKeyPrincipalScopeAndLegacyJSON(t *testing.T) {
	service, db, chat, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()

	// Seed a second KB kb-b that user-a can read via role, while the API key is
	// restricted strictly to kb-a.
	if err := db.Create(&models.KnowledgeBase{ID: "kb-b", TenantID: "tenant-a", Name: "KB B", OwnerID: "user-a"}).Error; err != nil {
		t.Fatalf("seed kb-b: %v", err)
	}
	if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-b", UserID: "user-a", Role: "viewer"}).Error; err != nil {
		t.Fatalf("seed kb-b member: %v", err)
	}

	apiKeyPrincipal := authz.Principal{
		SubjectID:              "user-a",
		TenantID:               "tenant-a",
		CredentialType:         "api_key",
		CredentialID:           "key-123",
		Capabilities:           []string{"knowledge_base:read", "chat"},
		APIKeyKnowledgeBaseIDs: []string{"kb-a"},
		APIKeyAllowedMCPTools:  []string{"search_kb"},
		RequestID:              "req-apikey-1",
	}
	conv, err := service.CreateConversation(ctx, apiKeyPrincipal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "apikey"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, apiKeyPrincipal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-apikey-1",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]
	var job models.AnswerJob
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("load job: %v", err)
	}
	stored, meta, err := decodeAuthorizationScope(job.ScopeJSON)
	if err != nil {
		t.Fatalf("decodeAuthorizationScope: %v", err)
	}
	if meta == nil || meta.CredentialType != "api_key" || meta.CredentialID != "key-123" ||
		len(meta.APIKeyKnowledgeBaseIDs) != 1 || meta.APIKeyKnowledgeBaseIDs[0] != "kb-a" ||
		len(meta.APIKeyAllowedMCPTools) != 1 || meta.APIKeyAllowedMCPTools[0] != "search_kb" {
		t.Fatalf("principal metadata not preserved in scope_json: %+v", meta)
	}
	if stored.EffectiveDepartmentIDs == nil || stored.EffectiveGroupIDs == nil {
		t.Fatalf("empty dept/group slices must round-trip explicitly: depts=%#v groups=%#v", stored.EffectiveDepartmentIDs, stored.EffectiveGroupIDs)
	}

	// Verify RunAnswer succeeds with restored API-key principal.
	if err := service.RunAnswer(ctx, task); err != nil {
		t.Fatalf("RunAnswer with api_key principal: %v", err)
	}
	if chat.calls != 1 {
		t.Fatalf("expected 1 chat call, got %d", chat.calls)
	}

	// Verify an API-key job whose stored principal denies the conversation KB is
	// rejected during RunAnswer (not widened to user-a's full session access!).
	convB, err := service.CreateConversation(ctx, authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "session"}, CreateConversationInput{KnowledgeBaseID: "kb-b", Title: "kb-b"})
	if err != nil {
		t.Fatalf("CreateConversation kb-b: %v", err)
	}
	// Craft a job with API-key principal scoped only to kb-a targeting convB (kb-b).
	restrictedScopeJSON, err := encodeAuthorizationScope(
		authz.AuthorizationScope{SubjectID: "user-a", TenantID: "tenant-a", KnowledgeBaseIDs: []string{"kb-b"}, Capabilities: []string{"knowledge_base:read", "chat"}},
		apiKeyPrincipal,
	)
	if err != nil {
		t.Fatalf("encode scope: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Create(&models.AnswerJob{
		ID: "job-denied-apikey", TenantID: "tenant-a", UserID: "user-a",
		ConversationID: convB.ID, RequestID: "req-denied-apikey",
		Status: AnswerJobQueued, ScopeJSON: &restrictedScopeJSON, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed denied apikey job: %v", err)
	}
	if err := service.RunAnswer(ctx, tasks.Answer{
		JobID: "job-denied-apikey", TenantID: "tenant-a", SubjectID: "user-a",
		ConversationID: convB.ID, RequestID: "req-denied-apikey",
	}); err != nil {
		t.Fatalf("RunAnswer denied apikey returned unexpected retryable err: %v", err)
	}
	var deniedJob models.AnswerJob
	if err := db.First(&deniedJob, "id = ?", "job-denied-apikey").Error; err != nil {
		t.Fatalf("load denied job: %v", err)
	}
	if deniedJob.Status != AnswerJobFailed || deniedJob.ErrorCode != CodeForbidden {
		t.Fatalf("API-key KB restriction must fail job with forbidden, got %+v", deniedJob)
	}
	if chat.calls != 1 {
		t.Fatalf("denied API-key job must not invoke chat, calls=%d", chat.calls)
	}

	// Backward compatibility: legacy JSON containing only AuthorizationScope still decodes cleanly.
	legacyJSON := `{"subjectId":"user-a","tenantId":"tenant-a","knowledgeBaseIds":["kb-a"],"capabilities":["knowledge_base:read"],"aclVersion":"v1"}`
	legacyScope, legacyMeta, err := decodeAuthorizationScope(&legacyJSON)
	if err != nil || legacyMeta != nil || len(legacyScope.KnowledgeBaseIDs) != 1 || legacyScope.KnowledgeBaseIDs[0] != "kb-a" {
		t.Fatalf("legacy scope decode failed: scope=%+v meta=%+v err=%v", legacyScope, legacyMeta, err)
	}
}

func TestAsyncLeaseTokenIsUniqueAndFencesStalledWorker(t *testing.T) {
	service, db, _, publisher := newAsyncFixture(t, "The answer is 42 [1].")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "fencing"})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-fence",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]

	// Worker 1 claims the job and receives a unique token distinct from static jobID.
	worker1Job, ok, err := service.claimAnswerJob(ctx, task)
	if err != nil || !ok {
		t.Fatalf("worker 1 claim: ok=%v err=%v", ok, err)
	}
	if worker1Job.LeaseOwner == task.JobID || !strings.HasPrefix(worker1Job.LeaseOwner, task.JobID+":") {
		t.Fatalf("expected unique claim token with jobID prefix, got %q", worker1Job.LeaseOwner)
	}

	// Expire worker 1's lease so worker 2 can reclaim with a different claim token.
	past := time.Now().Add(-time.Minute)
	if err := db.Model(&models.AnswerJob{}).Where("id = ?", task.JobID).Update("lease_until", past).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	worker2Job, ok, err := service.claimAnswerJob(ctx, task)
	if err != nil || !ok {
		t.Fatalf("worker 2 reclaim: ok=%v err=%v", ok, err)
	}
	if worker2Job.LeaseOwner == worker1Job.LeaseOwner {
		t.Fatalf("reclaim must mint a distinct claim token: %q", worker2Job.LeaseOwner)
	}

	// Stalled worker 1 tries to release, fail, complete, and emit fenced events:
	// NONE may affect worker 2's lease, and releaseAnswerJob must return nil on
	// lost lease so the queue does not trigger FailAnswerJob against worker 2!
	if relErr := service.releaseAnswerJob(ctx, &worker1Job, errors.New("stale transient error")); relErr != nil {
		t.Fatalf("releaseAnswerJob on lost lease = %v, want nil", relErr)
	}
	_ = service.failAnswerJob(ctx, &worker1Job, CodeModelError, errors.New("stale fatal error"))
	_ = service.completeAnswerJob(ctx, &worker1Job, AnswerCompleted, "")
	if emitErr := service.fencedJobEvents(ctx, &worker1Job, nil)(EventStatus, map[string]any{"state": AnswerRetrieving}); !errors.Is(emitErr, errAnswerLeaseLost) {
		t.Fatalf("stalled worker fencedJobEvents = %v, want errAnswerLeaseLost", emitErr)
	}
	// FailAnswerJob (e.g. from a stale retry exhaustion) must NOT kill worker 2's
	// active unexpired RUNNING lease!
	if err := service.FailAnswerJob(ctx, task.JobID, CodeWorkerLost, "stale retry exhausted"); err != nil {
		t.Fatalf("FailAnswerJob while worker 2 holds active lease: %v", err)
	}
	// RequeueIfFailed must NOT overwrite worker 2's active RUNNING job.
	requeued, err := service.requeueAnswerJob(ctx, &worker1Job, preparedAnswer{
		principal: principal,
		scope:     authz.AuthorizationScope{SubjectID: principal.SubjectID, TenantID: principal.TenantID, KnowledgeBaseIDs: []string{"kb-a"}},
	})
	if err != nil || requeued {
		t.Fatalf("requeueAnswerJob on RUNNING job = (%v, %v), want (false, nil)", requeued, err)
	}

	var reloaded models.AnswerJob
	if err := db.First(&reloaded, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if reloaded.Status != AnswerJobRunning || reloaded.LeaseOwner != worker2Job.LeaseOwner {
		t.Fatalf("stalled worker 1 clobbered worker 2 lease: %+v", reloaded)
	}

	// Stalled worker 1 entering finishAnswer must abort before writing a duplicate message.
	_, finishErr := service.finishAnswer(ctx, service.fencedJobEvents(ctx, &worker1Job, nil), finishInput{
		conversation: conv, principal: principal, requestID: task.RequestID,
		query: "What is the answer?", started: time.Now(),
		content: "stale answer [1]", status: AnswerCompleted, model: "chat",
		verifyLease: func(checkCtx context.Context) (bool, error) {
			return service.verifyAnswerJobLease(checkCtx, &worker1Job)
		},
	})
	if !errors.Is(finishErr, errAnswerLeaseLost) {
		t.Fatalf("stalled worker finishAnswer = %v, want errAnswerLeaseLost", finishErr)
	}
	var msgCount int64
	if err := db.Model(&models.Message{}).Where("request_id = ? AND role = ?", task.RequestID, MessageRoleAssistant).Count(&msgCount).Error; err != nil {
		t.Fatalf("count assistant messages: %v", err)
	}
	if msgCount != 0 {
		t.Fatalf("stalled worker must not persist assistant message, got %d", msgCount)
	}

	// Worker 2 completes cleanly; afterwards stalled worker 1 still cannot overwrite COMPLETED.
	if err := service.completeAnswerJob(ctx, &worker2Job, AnswerCompleted, ""); err != nil {
		t.Fatalf("worker 2 complete: %v", err)
	}
	_ = service.failAnswerJob(ctx, &worker1Job, CodeModelError, errors.New("late fail"))
	if err := db.First(&reloaded, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("reload completed job: %v", err)
	}
	if reloaded.Status != AnswerJobCompleted {
		t.Fatalf("completed job was overwritten by stalled worker: %+v", reloaded)
	}
}

func TestEvidenceChunkIDsDeduplicatesSharedBackingChunks(t *testing.T) {
	ids := evidenceChunkIDs(retrieval.EvidenceSet{
		Items: []retrieval.Candidate{
			{ChunkID: "c1"},
			{ChunkID: "c1", FusionKey: "relation:e1"},
			{ChunkID: ""},
			{ChunkID: "c2"},
			{ChunkID: "c1", FusionKey: "wiki:p1"},
		},
	})
	if len(ids) != 2 || ids[0] != "c1" || ids[1] != "c2" {
		t.Fatalf("evidenceChunkIDs = %v, want [c1 c2]", ids)
	}
}
