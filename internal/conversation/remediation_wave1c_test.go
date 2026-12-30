package conversation

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

func TestSyncAndAsyncStreamingNeverPersistRejectedOrUnauthorizedDeltas(t *testing.T) {
	t.Run("sync rejected citation never persists EventDelta in stream_events", func(t *testing.T) {
		service, db, _ := newAskFixture(t, "unused")
		service.chat = &streamingFixtureChatter{
			chunks: []string{"UNVALIDATED_LEAK ", "body [99]."},
			model:  "stream-model",
		}
		principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
		conv, err := service.CreateConversation(context.Background(), principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "sync-reject"})
		if err != nil {
			t.Fatalf("create conversation: %v", err)
		}

		var liveEvents []Event
		res, err := service.Ask(context.Background(), principal, AskInput{
			ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-sync-reject",
		}, func(e Event) error {
			liveEvents = append(liveEvents, e)
			return nil
		})
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		if res.Status != AnswerRefused || res.ErrorCode != CodeCitationRejected {
			t.Fatalf("expected citation refusal, got status=%s code=%s", res.Status, res.ErrorCode)
		}
		if strings.Contains(res.Content, "UNVALIDATED_LEAK") {
			t.Fatalf("refused result must not contain unvalidated text: %q", res.Content)
		}
		// Must emit an explicit revocation event on live stream.
		revokedLive := false
		for _, ev := range liveEvents {
			if ev.Type == EventThinking && ev.Data["revoked"] == true {
				revokedLive = true
			}
		}
		if !revokedLive {
			t.Fatalf("expected explicit revoked thinking event on live stream, got %+v", liveEvents)
		}

		// ReplayEvents (durable stream_events) must NEVER contain EventDelta or rejected text.
		replayed, err := service.ReplayEvents(context.Background(), principal, "req-sync-reject", 0)
		if err != nil {
			t.Fatalf("ReplayEvents: %v", err)
		}
		for _, ev := range replayed {
			if ev.Type == EventDelta {
				t.Fatalf("unvalidated EventDelta persisted in stream_events: %+v", ev)
			}
			encoded, _ := json.Marshal(ev.Data)
			if strings.Contains(string(encoded), "UNVALIDATED_LEAK") {
				t.Fatalf("rejected answer text persisted in stream_events: %s", string(encoded))
			}
		}
		var assistant models.Message
		if err := db.Where("conversation_id = ? AND role = ?", conv.ID, MessageRoleAssistant).First(&assistant).Error; err != nil {
			t.Fatalf("load assistant message: %v", err)
		}
		if strings.Contains(assistant.Content, "UNVALIDATED_LEAK") {
			t.Fatalf("rejected text persisted in messages: %q", assistant.Content)
		}
	})

	t.Run("async rejected citation and mid-flight ACL-revoked citation never persist deltas", func(t *testing.T) {
		t.Run("rejected_citation", func(t *testing.T) {
			service, db, _, publisher := newAsyncFixture(t, "unused")
			service.chat = &streamingFixtureChatter{
				chunks: []string{"ASYNC_REJECTED_SECRET ", "[0]"},
				model:  "stream-model",
			}
			ctx := context.Background()
			principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
			conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "async-reject"})
			if err != nil {
				t.Fatalf("create conversation: %v", err)
			}
			reqID := "req-async-rejected-citation"
			if _, err := service.PrepareAnswer(ctx, principal, AskInput{
				ConversationID: conv.ID, Query: "Tell me secret", RequestID: reqID,
			}); err != nil {
				t.Fatalf("PrepareAnswer: %v", err)
			}
			if err := service.RunAnswer(ctx, publisher.tasks[0]); err != nil {
				t.Fatalf("RunAnswer: %v", err)
			}

			replayed, err := service.ReplayEvents(ctx, principal, reqID, 0)
			if err != nil {
				t.Fatalf("ReplayEvents: %v", err)
			}
			sawRevoked := false
			for _, ev := range replayed {
				if ev.Type == EventDelta {
					t.Fatalf("unvalidated EventDelta persisted in stream_events: %+v", ev)
				}
				if ev.Type == EventThinking && ev.Data["revoked"] == true {
					sawRevoked = true
				}
				encoded, _ := json.Marshal(ev.Data)
				if strings.Contains(string(encoded), "ASYNC_REJECTED_SECRET") {
					t.Fatalf("secret leaked into durable stream_events: %s", string(encoded))
				}
			}
			if !sawRevoked {
				t.Fatalf("expected explicit revoked thinking event in stream_events, got %+v", replayed)
			}

			var assistant models.Message
			if err := db.Where("conversation_id = ? AND role = ?", conv.ID, MessageRoleAssistant).First(&assistant).Error; err != nil {
				t.Fatalf("load assistant message: %v", err)
			}
			if assistant.Status != AnswerRefused || assistant.ErrorCode != CodeCitationRejected {
				t.Fatalf("assistant status/code = %s/%s, want %s/%s", assistant.Status, assistant.ErrorCode, AnswerRefused, CodeCitationRejected)
			}
			if strings.Contains(assistant.Content, "ASYNC_REJECTED_SECRET") {
				t.Fatalf("secret leaked into messages table: %q", assistant.Content)
			}
		})

		t.Run("mid_flight_acl_revocation", func(t *testing.T) {
			service, db, _, publisher := newAsyncFixture(t, "unused")
			if err := db.AutoMigrate(
				&models.Folder{}, &models.FolderACLEntry{},
				&models.Department{}, &models.DepartmentMember{},
				&models.SCIMGroup{}, &models.SCIMGroupMember{},
				&models.Document{}, &models.DocumentVersion{}, &models.Chunk{}, &models.DocumentSourceACL{},
			); err != nil {
				t.Fatalf("migrate source acl tables: %v", err)
			}
			// Seed a non-owner member with live D4 source ACL access on doc-1/chunk-1.
			if err := db.Create(&models.Membership{TenantID: "tenant-a", UserID: "user-b", Role: "member"}).Error; err != nil {
				t.Fatalf("seed member: %v", err)
			}
			if err := db.Create(&models.KnowledgeBaseMember{KnowledgeBaseID: "kb-a", UserID: "user-b", Role: "viewer"}).Error; err != nil {
				t.Fatalf("seed kb member: %v", err)
			}
			if err := db.Create(&models.Document{
				ID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", OwnerID: "user-a",
				Filename: "secret.md", MimeType: "text/markdown", Status: "EVIDENCE_READY",
				LatestVersionID: "ver-1", SourceACLEnforced: true,
			}).Error; err != nil {
				t.Fatalf("seed doc: %v", err)
			}
			if err := db.Create(&models.DocumentVersion{
				ID: "ver-1", DocumentID: "doc-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a",
				Version: 1, ContentHash: "h1", SourceObjectKey: "obj/1", Status: "EVIDENCE_READY",
			}).Error; err != nil {
				t.Fatalf("seed doc version: %v", err)
			}
			if err := db.Create(&models.Chunk{
				ID: "chunk-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentVersionID: "ver-1",
				Ordinal: 1, Content: "The answer is 42.", ContentHash: "hc1", Status: "EVIDENCE_READY",
			}).Error; err != nil {
				t.Fatalf("seed chunk: %v", err)
			}
			if err := db.Create(&models.DocumentSourceACL{
				TenantID: "tenant-a", KnowledgeBaseID: "kb-a", DocumentID: "doc-1",
				PrincipalType: "user", PrincipalID: "user-b",
			}).Error; err != nil {
				t.Fatalf("seed source acl: %v", err)
			}

			// Stream deltas while user-b is authorized, then revoke doc-1 source ACL
			// mid-flight BEFORE resolveCitations re-checks FilterReadable!
			service.chat = &callbackStreamingChatter{
				chunks: []string{"ACL_REVOKED_SECRET ", "[1]"},
				model:  "stream-model",
				afterEmit: func() {
					_ = db.Where("document_id = ? AND principal_id = ?", "doc-1", "user-b").
						Delete(&models.DocumentSourceACL{}).Error
				},
			}

			ctx := context.Background()
			principal := authz.Principal{SubjectID: "user-b", TenantID: "tenant-a", CredentialType: "dev"}
			conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "acl-revoke"})
			if err != nil {
				t.Fatalf("create conversation: %v", err)
			}
			reqID := "req-async-acl-revoked"
			if _, err := service.PrepareAnswer(ctx, principal, AskInput{
				ConversationID: conv.ID, Query: "Tell me secret", RequestID: reqID,
			}); err != nil {
				t.Fatalf("PrepareAnswer: %v", err)
			}
			if err := service.RunAnswer(ctx, publisher.tasks[0]); err != nil {
				t.Fatalf("RunAnswer: %v", err)
			}

			replayed, err := service.ReplayEvents(ctx, principal, reqID, 0)
			if err != nil {
				t.Fatalf("ReplayEvents: %v", err)
			}
			sawRevoked := false
			for _, ev := range replayed {
				if ev.Type == EventDelta {
					t.Fatalf("mid-flight ACL-revoked EventDelta persisted in stream_events: %+v", ev)
				}
				if ev.Type == EventThinking && ev.Data["revoked"] == true {
					sawRevoked = true
				}
				encoded, _ := json.Marshal(ev.Data)
				if strings.Contains(string(encoded), "ACL_REVOKED_SECRET") {
					t.Fatalf("ACL-revoked secret leaked into durable stream_events: %s", string(encoded))
				}
			}
			if !sawRevoked {
				t.Fatalf("expected explicit revoked thinking event in stream_events, got %+v", replayed)
			}

			var assistant models.Message
			if err := db.Where("conversation_id = ? AND role = ?", conv.ID, MessageRoleAssistant).First(&assistant).Error; err != nil {
				t.Fatalf("load assistant message: %v", err)
			}
			if assistant.Status != AnswerRefused || assistant.ErrorCode != CodeCitationRejected {
				t.Fatalf("assistant status/code = %s/%s, want %s/%s", assistant.Status, assistant.ErrorCode, AnswerRefused, CodeCitationRejected)
			}
			if strings.Contains(assistant.Content, "ACL_REVOKED_SECRET") {
				t.Fatalf("ACL-revoked secret leaked into messages table: %q", assistant.Content)
			}
		})
	})
}

type callbackStreamingChatter struct {
	chunks    []string
	model     string
	afterEmit func()
}

func (c *callbackStreamingChatter) Name() string { return c.model }

func (c *callbackStreamingChatter) Complete(_ context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	if c.afterEmit != nil {
		c.afterEmit()
	}
	return model.ChatResponse{Text: strings.Join(c.chunks, ""), Model: c.model}, nil
}

func (c *callbackStreamingChatter) StreamComplete(_ context.Context, _ model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	for _, chunk := range c.chunks {
		if onDelta != nil {
			if err := onDelta(chunk); err != nil {
				return model.ChatResponse{}, err
			}
		}
	}
	if c.afterEmit != nil {
		c.afterEmit()
	}
	return model.ChatResponse{Text: strings.Join(c.chunks, ""), Model: c.model}, nil
}

type countingDLPGuard struct {
	mu           sync.Mutex
	queryCalls   int
	outputCalls  int
	outputInputs []string
	blockToken   string
}

func (g *countingDLPGuard) ProcessQuery(_ context.Context, _, _, _, text string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queryCalls++
	return text, nil
}

func (g *countingDLPGuard) ProcessOutput(_ context.Context, _, _, _, text string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.outputCalls++
	g.outputInputs = append(g.outputInputs, text)
	if g.blockToken != "" && strings.Contains(text, g.blockToken) {
		return "", apperror.ErrDLPBlocked
	}
	return strings.ReplaceAll(text, "13800138000", "[REDACTED_PHONE]"), nil
}

func TestAskRunsQueryDLPOnceAcrossConversationAndRetrieval(t *testing.T) {
	service, db, _ := newAskFixture(t, "The answer is 42 [1].")
	guard := &countingDLPGuard{}
	service.dlp = guard
	service.retrieval = retrieval.NewService(retrieval.Options{
		DB:    db,
		Authz: service.authz,
		Keyword: fixedKeywordSearcher{hits: []retrieval.Hit{{
			ChunkID: "chunk-1", DocumentID: "doc-1", DocumentVersionID: "ver-1", KnowledgeBaseID: "kb-a",
			Content: "The answer is 42.", Score: 0.9, Rank: 1,
		}}},
		Defaults: retrieval.Params{
			TopK: 5, EmbeddingTopK: 5, KeywordTopK: 5,
			ContextTokenLimit: 2000, RRFK: 60, ExpansionScoreFactor: 0.5,
		},
	})
	service.retrieval.SetDLPGuard(guard)

	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(context.Background(), principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "dlp-once"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	res, err := service.Ask(context.Background(), principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-dlp-once",
	}, func(Event) error { return nil })
	if err != nil || res.Status != AnswerCompleted {
		t.Fatalf("Ask failed: res=%+v err=%v", res, err)
	}
	if guard.queryCalls != 1 {
		t.Fatalf("ProcessQuery called %d times, want 1 (must not double-fire across conversation and retrieval)", guard.queryCalls)
	}
}

func TestToolCallArgumentsAreScreenedThroughOutputDLP(t *testing.T) {
	service, _, _ := newAskFixture(t, "unused")
	guard := &countingDLPGuard{}
	service.dlp = guard
	chatter := &scriptedChatter{
		supports: true,
		responses: []model.ChatResponse{
			{ToolCalls: []model.ToolCall{{ID: "call-1", Name: "table_query", Arguments: `{"question":"customer phone 13800138000 total"}`}}},
			{Text: "合计是 300 [1]"},
		},
	}
	service.chat = chatter
	service.tools = &fakeRuntime{registry: toolRegistry(t), enabled: true}
	service.toolRounds = 3
	service.toolCalls = 8

	var emittedArgs string
	_, _, err := service.generateWithTools(
		context.Background(), "表格中 13800138000 的合计", NewRegistry(retrieval.EvidenceSet{}), retrieval.EvidenceSet{},
		nil, "scripted",
		authz.Principal{SubjectID: "user-a", TenantID: "tenant-a"},
		authz.AuthorizationScope{TenantID: "tenant-a", SubjectID: "user-a"}, "kb-a",
		func(eventType string, data map[string]any) error {
			if eventType == EventToolCall {
				emittedArgs, _ = data["arguments"].(string)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("generateWithTools: %v", err)
	}
	if strings.Contains(emittedArgs, "13800138000") || !strings.Contains(emittedArgs, "[REDACTED_PHONE]") {
		t.Fatalf("EventToolCall arguments were not screened by output DLP: %q", emittedArgs)
	}
}

func TestTitleForConversationRendersMaxCharsAndScreensOutputDLP(t *testing.T) {
	service, _, _ := newAskFixture(t, "unused")
	guard := &countingDLPGuard{}
	service.dlp = guard
	chatter := &scriptedChatter{
		responses: []model.ChatResponse{
			{Text: "客户 13800138000 费用汇总"},
		},
	}
	service.chat = chatter

	conv := models.Conversation{ID: "conv-1", TenantID: "tenant-a", KnowledgeBaseID: "kb-a", UserID: "user-a"}
	title := service.titleForConversation(context.Background(), conv, "请汇总客户费用")
	if len(chatter.requests) != 1 {
		t.Fatalf("expected 1 title LLM call, got %d", len(chatter.requests))
	}
	if strings.Contains(chatter.requests[0].ContextTemplate, "{{max_chars}}") {
		t.Fatalf("unrendered {{max_chars}} placeholder sent to LLM: %q", chatter.requests[0].ContextTemplate)
	}
	wantMaxChars := strconv.Itoa(conversationTitleMaxRunes)
	if !strings.Contains(chatter.requests[0].ContextTemplate, wantMaxChars) {
		t.Fatalf("expected rendered max_chars=%s in title prompt template, got %q", wantMaxChars, chatter.requests[0].ContextTemplate)
	}
	if strings.Contains(title, "13800138000") || !strings.Contains(title, "[REDACTED_PHONE]") {
		t.Fatalf("generated title was not screened by output DLP: %q", title)
	}

	// Blocked title must drop cleanly to empty string.
	guard.blockToken = "SECRET"
	chatter.requests = nil
	chatter.responses = []model.ChatResponse{{Text: "SECRET project title"}}
	conv.ID = "conv-2"
	blocked := service.titleForConversation(context.Background(), conv, "SECRET query")
	if blocked != "" {
		t.Fatalf("DLP-blocked title must be dropped to empty string, got %q", blocked)
	}
}

func TestInsufficientEvidenceRefusalRecordsAnswerModel(t *testing.T) {
	service, db, _ := newAskFixture(t, "unused")
	// Empty keyword hits -> insufficient evidence refusal.
	service.retrieval = retrieval.NewService(retrieval.Options{
		DB:      db,
		Authz:   service.authz,
		Keyword: fixedKeywordSearcher{hits: nil},
		Defaults: retrieval.Params{
			TopK: 5, EmbeddingTopK: 5, KeywordTopK: 5,
			ContextTokenLimit: 2000, RRFK: 60, ExpansionScoreFactor: 0.5,
		},
	})
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(context.Background(), principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "no-ev"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	res, err := service.Ask(context.Background(), principal, AskInput{
		ConversationID: conv.ID, Query: "Unknown topic", RequestID: "req-no-ev",
	}, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if res.Status != AnswerRefused || res.ErrorCode != CodeInsufficientEvidence {
		t.Fatalf("expected insufficient_evidence refusal, got %+v", res)
	}
	if res.Model != "fake-chat" {
		t.Fatalf("refusal result.Model = %q, want fake-chat", res.Model)
	}
	var assistant models.Message
	if err := db.Where("conversation_id = ? AND role = ?", conv.ID, MessageRoleAssistant).First(&assistant).Error; err != nil {
		t.Fatalf("load assistant message: %v", err)
	}
	if assistant.Model != "fake-chat" {
		t.Fatalf("persisted refusal message.Model = %q, want fake-chat", assistant.Model)
	}
}

type leaseStealingChatter struct {
	onCall func()
	text   string
}

func (c *leaseStealingChatter) Name() string { return "lease-steal-chat" }

func (c *leaseStealingChatter) Complete(_ context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	if c.onCall != nil {
		c.onCall()
	}
	return model.ChatResponse{Text: c.text, Model: "lease-steal-chat"}, nil
}

func TestAsyncFinishAnswerLeaseFencingAbortsOnLostLease(t *testing.T) {
	service, db, _, publisher := newAsyncFixture(t, "unused")
	ctx := context.Background()
	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(ctx, principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "fenced"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if _, err := service.PrepareAnswer(ctx, principal, AskInput{
		ConversationID: conv.ID, Query: "What is the answer?", RequestID: "req-fenced",
	}); err != nil {
		t.Fatalf("PrepareAnswer: %v", err)
	}
	task := publisher.tasks[0]

	// Mid-flight during LLM generation, another worker steals the lease.
	service.chat = &leaseStealingChatter{
		text: "Stale worker answer [1].",
		onCall: func() {
			_ = db.Model(&models.AnswerJob{}).Where("id = ?", task.JobID).
				Update("lease_owner", "other-worker-owner").Error
		},
	}

	// RunAnswer acknowledges a fenced lease loss cleanly (returns nil so the
	// queue does not redeliver over the new lease owner), while atomically
	// aborting finishAnswer so NO message, citation, or terminal event is written!
	if err := service.RunAnswer(ctx, task); err != nil {
		t.Fatalf("RunAnswer after lease loss should acknowledge cleanly, got %v", err)
	}
	var job models.AnswerJob
	if err := db.First(&job, "id = ?", task.JobID).Error; err != nil {
		t.Fatalf("reload job: %v", err)
	}
	if job.Status != AnswerJobRunning || job.LeaseOwner != "other-worker-owner" {
		t.Fatalf("fenced worker clobbered new owner's job row: %+v", job)
	}

	// Because finishAnswer is fenced atomically with lease verification, NO
	// assistant message, citation, or terminal EventAnswer/EventComplete may be written!
	var assistantCount int64
	if err := db.Model(&models.Message{}).Where("conversation_id = ? AND role = ?", conv.ID, MessageRoleAssistant).Count(&assistantCount).Error; err != nil {
		t.Fatalf("count assistant messages: %v", err)
	}
	if assistantCount != 0 {
		t.Fatalf("fenced worker persisted %d assistant message(s) after losing lease", assistantCount)
	}
	events, err := service.ReplayEvents(ctx, principal, "req-fenced", 0)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	for _, ev := range events {
		if ev.Type == EventAnswer || ev.Type == EventComplete {
			t.Fatalf("fenced worker persisted terminal event %s after losing lease", ev.Type)
		}
	}
}

type streamingToolsChatter struct {
	streamCalls atomic.Int32
	completeReq []model.ChatRequest
}

func (c *streamingToolsChatter) Name() string        { return "stream-tools" }
func (c *streamingToolsChatter) SupportsTools() bool { return true }

func (c *streamingToolsChatter) Complete(_ context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	c.completeReq = append(c.completeReq, req)
	return model.ChatResponse{Text: "Non-streamed [1].", Model: "stream-tools"}, nil
}

func (c *streamingToolsChatter) StreamComplete(_ context.Context, _ model.ChatRequest, onDelta func(string) error) (model.ChatResponse, error) {
	c.streamCalls.Add(1)
	chunks := []string{"Prose ", "answer [1]."}
	for _, ch := range chunks {
		if onDelta != nil {
			if err := onDelta(ch); err != nil {
				return model.ChatResponse{}, err
			}
		}
	}
	return model.ChatResponse{Text: strings.Join(chunks, ""), Model: "stream-tools"}, nil
}

func TestProseQueryInKBWithToolsStreamsWithoutForcingToolChoice(t *testing.T) {
	service, _, _ := newAskFixture(t, "unused")
	chatter := &streamingToolsChatter{}
	service.chat = chatter
	service.tools = &fakeRuntime{registry: toolRegistry(t), enabled: true}
	service.toolRounds = 3
	service.toolCalls = 8

	principal := authz.Principal{SubjectID: "user-a", TenantID: "tenant-a", CredentialType: "dev"}
	conv, err := service.CreateConversation(context.Background(), principal, CreateConversationInput{KnowledgeBaseID: "kb-a", Title: "prose-stream"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	var deltaCount int
	res, err := service.Ask(context.Background(), principal, AskInput{
		ConversationID: conv.ID, Query: "谁负责审批发布流程？", RequestID: "req-prose-stream",
	}, func(e Event) error {
		if e.Type == EventDelta {
			deltaCount++
		}
		return nil
	})
	if err != nil || res.Status != AnswerCompleted {
		t.Fatalf("Ask failed: res=%+v err=%v", res, err)
	}
	if chatter.streamCalls.Load() != 1 || deltaCount < 2 {
		t.Fatalf("ordinary prose query in KB with tools must stream deltas, streamCalls=%d deltas=%d", chatter.streamCalls.Load(), deltaCount)
	}
	if len(chatter.completeReq) != 0 {
		t.Fatalf("ordinary prose query should not fall back to non-streaming tool loop, completeCalls=%d", len(chatter.completeReq))
	}

	// Verify tableqa.ShouldForceTool does not force "required" on prose queries,
	// while forcing "required" on explicit tabular/aggregate queries.
	if tableqa.ShouldForceTool("who owns the runbook?") {
		t.Fatal("ShouldForceTool(prose) = true, want false")
	}
	if !tableqa.ShouldForceTool("各产品的数量总和是多少") {
		t.Fatal("ShouldForceTool(aggregate) = false, want true")
	}

	// Also verify generateWithTools sends ToolChoice="auto" for a prose query
	// when invoked directly, and ToolChoice="required" for an aggregate query.
	probeChat := &scriptedChatter{
		supports:  true,
		responses: []model.ChatResponse{{Text: "Prose [1]."}, {Text: "Sum [1]."}},
	}
	service.chat = probeChat
	ev := retrieval.EvidenceSet{Items: []retrieval.Candidate{{ChunkID: "c1", Content: "info"}}}
	if _, _, err := service.generateWithTools(context.Background(), "who owns the runbook?", NewRegistry(ev), ev, nil, "scripted", principal, authz.AuthorizationScope{TenantID: "tenant-a", SubjectID: "user-a"}, "kb-a", func(string, map[string]any) error { return nil }); err != nil {
		t.Fatalf("generateWithTools prose: %v", err)
	}
	if _, _, err := service.generateWithTools(context.Background(), "各产品的数量总和是多少", NewRegistry(ev), ev, nil, "scripted", principal, authz.AuthorizationScope{TenantID: "tenant-a", SubjectID: "user-a"}, "kb-a", func(string, map[string]any) error { return nil }); err != nil {
		t.Fatalf("generateWithTools aggregate: %v", err)
	}
	if len(probeChat.requests) != 2 || probeChat.requests[0].ToolChoice != "auto" || probeChat.requests[1].ToolChoice != "required" {
		t.Fatalf("unexpected ToolChoice values: %+v", probeChat.requests)
	}
}
