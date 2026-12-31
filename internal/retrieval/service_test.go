package retrieval

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/circuitbreaker"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
)

type spyScopedRewriter struct {
	rewritten    string
	err          error
	scopedCalls  int
	plainCalls   int
	gotTenantID  string
	gotKBID      string
	gotRequestID string
	gotActorID   string
	gotQuery     string
}

func (s *spyScopedRewriter) Rewrite(_ context.Context, query string, _ []HistoryTurn) (string, error) {
	s.plainCalls++
	return query, nil
}

func (s *spyScopedRewriter) RewriteScoped(_ context.Context, tenantID, kbID, requestID, actorID, query string, _ []HistoryTurn) (string, error) {
	s.scopedCalls++
	s.gotTenantID = tenantID
	s.gotKBID = kbID
	s.gotRequestID = requestID
	s.gotActorID = actorID
	s.gotQuery = query
	if s.err != nil {
		return query, s.err
	}
	return s.rewritten, nil
}

type capturingKeywordChannel struct {
	lastQuery string
	hits      []Hit
}

func (c *capturingKeywordChannel) Name() string { return ChannelKeyword }

func (c *capturingKeywordChannel) Recall(_ context.Context, req RecallRequest, _ Params) ([]Hit, error) {
	c.lastQuery = req.Query
	return c.hits, nil
}

type stubRerankGovernance struct {
	resolvedModel string
	resolveErr    error

	checkErr      error
	reservationID string
	checkCalls    int
	lastCheckOp   string
	lastCheckReq  string
	lastCheckKB   string
	lastCheckUser string

	recordErr   error
	records     []modelregistry.UsageRecordInput
	releaseReqs []string
}

func (g *stubRerankGovernance) RerankModel(_ context.Context, _, _ string) (string, error) {
	if g.resolveErr != nil {
		return "", g.resolveErr
	}
	return g.resolvedModel, nil
}

func (g *stubRerankGovernance) CheckBudget(_ context.Context, _, kbID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error) {
	g.checkCalls++
	g.lastCheckOp = operation
	g.lastCheckReq = requestID
	g.lastCheckKB = kbID
	g.lastCheckUser = actorID
	if g.checkErr != nil {
		return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusExceeded}, g.checkErr
	}
	resID := g.reservationID
	if resID == "" {
		resID = requestID
	}
	return modelregistry.BudgetCheckResult{Status: modelregistry.BudgetStatusOK, ReservationID: resID}, nil
}

func (g *stubRerankGovernance) RecordUsage(_ context.Context, input modelregistry.UsageRecordInput) error {
	if g.recordErr != nil {
		return g.recordErr
	}
	g.records = append(g.records, input)
	return nil
}

func (g *stubRerankGovernance) ReleaseBudgetReservation(_ context.Context, _, _, requestID string) {
	g.releaseReqs = append(g.releaseReqs, requestID)
}

type usageSpyReranker struct {
	name         string
	usageToks    int
	err          error
	calls        int
	lastModel    string
	lastTenantID string
	reverseOut   bool
}

func (r *usageSpyReranker) Name() string { return r.name }

func (r *usageSpyReranker) Rerank(ctx context.Context, _ string, candidates []Candidate) ([]Candidate, error) {
	out, _, err := r.RerankWithUsage(ctx, "", "", candidates)
	return out, err
}

func (r *usageSpyReranker) RerankWithModel(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, error) {
	out, _, err := r.RerankWithUsage(ctx, model, query, candidates)
	return out, err
}

func (r *usageSpyReranker) RerankWithUsage(ctx context.Context, model, _ string, candidates []Candidate) ([]Candidate, int, error) {
	r.calls++
	r.lastModel = model
	r.lastTenantID, _ = tenantdb.TenantFrom(ctx)
	if r.err != nil {
		return nil, 0, r.err
	}
	out := append([]Candidate(nil), candidates...)
	if r.reverseOut && len(out) >= 2 {
		out[0], out[1] = out[1], out[0]
		s0, s1 := 0.95, 0.25
		out[0].RerankScore = &s0
		out[1].RerankScore = &s1
	}
	return out, r.usageToks, nil
}

func TestRetrieveUsesScopedRewriterAndDegradesOnBudgetExceeded(t *testing.T) {
	ch := &capturingKeywordChannel{hits: degradeHits()}
	rewriter := &spyScopedRewriter{rewritten: "standalone quarterly budget question"}
	svc := NewService(Options{
		Rewriter: rewriter,
		Channels: []RecallChannel{ch},
		Defaults: baseParams(),
	})

	scope := authz.AuthorizationScope{
		TenantID:         "tenant-1",
		SubjectID:        "user-42",
		KnowledgeBaseIDs: []string{"kb-1"},
		ACLVersion:       "1",
	}
	input := QueryInput{
		RequestID:       "req-rw-1",
		Query:           "what about it?",
		KnowledgeBaseID: "kb-1",
		History:         []HistoryTurn{{Role: "user", Content: "Tell me about Q4 budget"}},
	}

	if _, err := svc.Retrieve(context.Background(), scope, input); err != nil {
		t.Fatalf("retrieve with scoped rewrite: %v", err)
	}
	if rewriter.scopedCalls != 1 || rewriter.plainCalls != 0 {
		t.Fatalf("expected 1 RewriteScoped call and 0 Rewrite calls, got scoped=%d plain=%d", rewriter.scopedCalls, rewriter.plainCalls)
	}
	if rewriter.gotTenantID != "tenant-1" || rewriter.gotKBID != "kb-1" || rewriter.gotRequestID != "req-rw-1" || rewriter.gotActorID != "user-42" {
		t.Fatalf("unexpected scoped rewrite args: tenant=%q kb=%q req=%q actor=%q",
			rewriter.gotTenantID, rewriter.gotKBID, rewriter.gotRequestID, rewriter.gotActorID)
	}
	if ch.lastQuery != "standalone quarterly budget question" {
		t.Fatalf("expected rewritten query to reach recall channel, got %q", ch.lastQuery)
	}

	// Quota exceeded on query rewrite must degrade cleanly to the raw query.
	rewriter.err = apperror.ErrQuotaExceeded
	set, err := svc.Retrieve(context.Background(), scope, input)
	if err != nil {
		t.Fatalf("quota exceeded during rewrite must not fail retrieval: %v", err)
	}
	if ch.lastQuery != "what about it?" {
		t.Fatalf("expected fallback to raw query on quota exceeded, got %q", ch.lastQuery)
	}
	if len(set.Items) != 2 {
		t.Fatalf("expected evidence items to still be returned, got %d", len(set.Items))
	}
}

func TestRetrieveRoutesTenantRerankerWhenFallbackIsNoneAndSkipsWhenResolvedNone(t *testing.T) {
	// 1. Deployment fallback reports Name() == "none", wrapped in a ModelReranker,
	//    and the KB binds a tenant rerank model -> rerank MUST run.
	params := baseParams()
	params.RerankEnabled = true
	recorder := &recordingMetrics{}
	reranker := &usageSpyReranker{name: "none", usageToks: 120, reverseOut: true}
	gov := &stubRerankGovernance{resolvedModel: "tenant-bge-rerank"}
	svc := NewService(Options{
		Reranker:     reranker,
		RerankModels: gov,
		Metrics:      recorder,
		Channels:     []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:     params,
	})
	scope := authz.AuthorizationScope{TenantID: "tenant-1", SubjectID: "actor-1", KnowledgeBaseIDs: []string{"kb-1"}, ACLVersion: "1"}
	set, err := svc.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-1", Query: "budget", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("retrieve with tenant rerank: %v", err)
	}
	if !set.RerankApplied {
		t.Fatal("expected RerankApplied=true when tenant KB binding overrides none fallback")
	}
	if reranker.calls != 1 || reranker.lastModel != "tenant-bge-rerank" {
		t.Fatalf("expected reranker called once with tenant-bge-rerank, got calls=%d model=%q", reranker.calls, reranker.lastModel)
	}
	if len(set.Items) != 2 || set.Items[0].ChunkID != "chunk-b" {
		t.Fatalf("expected reranked order [chunk-b, chunk-a], got %+v", set.Items)
	}
	if gov.checkCalls != 1 || gov.lastCheckOp != "rerank" || gov.lastCheckReq != "req-1:rerank" {
		t.Fatalf("unexpected rerank budget check: calls=%d op=%q req=%q", gov.checkCalls, gov.lastCheckOp, gov.lastCheckReq)
	}
	if len(gov.records) != 1 || gov.records[0].Operation != "rerank" || gov.records[0].Model != "tenant-bge-rerank" || gov.records[0].PromptTokens != 120 {
		t.Fatalf("unexpected rerank usage records: %+v", gov.records)
	}

	// 2. When KB binding resolves empty (or "none") with a "none" fallback,
	//    rerank MUST be skipped cleanly without calling reranker, budget, or degrade metrics.
	reranker2 := &usageSpyReranker{name: "none"}
	gov2 := &stubRerankGovernance{resolvedModel: ""}
	recorder2 := &recordingMetrics{}
	svc2 := NewService(Options{
		Reranker:     reranker2,
		RerankModels: gov2,
		Metrics:      recorder2,
		Channels:     []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:     params,
	})
	set2, err := svc2.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-2", Query: "budget", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("retrieve with resolved none: %v", err)
	}
	if set2.RerankApplied {
		t.Fatal("expected RerankApplied=false when effective rerank model is none")
	}
	if reranker2.calls != 0 || gov2.checkCalls != 0 || len(gov2.records) != 0 {
		t.Fatalf("expected zero rerank/budget calls for none, got reranker=%d budget=%d records=%d",
			reranker2.calls, gov2.checkCalls, len(gov2.records))
	}
	if len(recorder2.records) != 0 {
		t.Fatalf("expected no degrade metrics when effective model is none, got %+v", recorder2.records)
	}
}

func TestRetrieveRerankBudgetEstimateFallbackReleaseAndQuotaDegrade(t *testing.T) {
	params := baseParams()
	params.RerankEnabled = true
	scope := authz.AuthorizationScope{TenantID: "tenant-1", SubjectID: "actor-9", KnowledgeBaseIDs: []string{"kb-1"}, ACLVersion: "1"}

	// 1. Token estimation fallback when reranker reports 0 usage tokens.
	reranker := &usageSpyReranker{name: "bge-reranker", usageToks: 0}
	gov := &stubRerankGovernance{resolvedModel: "bge-reranker"}
	svc := NewService(Options{
		Reranker:     reranker,
		RerankModels: gov,
		Channels:     []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:     params,
	})
	set, err := svc.Retrieve(context.Background(), scope, QueryInput{RequestID: "", Query: "budget policy", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("retrieve with token estimate fallback: %v", err)
	}
	if !set.RerankApplied || len(gov.records) != 1 {
		t.Fatalf("expected rerank applied and 1 usage record, got applied=%v records=%+v", set.RerankApplied, gov.records)
	}
	if gov.records[0].PromptTokens <= 0 {
		t.Fatalf("expected estimated prompt tokens > 0, got %d", gov.records[0].PromptTokens)
	}
	if !strings.HasPrefix(gov.lastCheckReq, "rerank:") {
		t.Fatalf("expected synthesized rerank request ID when input.RequestID is empty, got %q", gov.lastCheckReq)
	}

	// 2. Rerank provider failure must release the budget reservation.
	failReranker := &usageSpyReranker{name: "bge-reranker", err: errors.New("upstream 503")}
	failGov := &stubRerankGovernance{resolvedModel: "bge-reranker"}
	failSvc := NewService(Options{
		Reranker:     failReranker,
		RerankModels: failGov,
		Channels:     []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:     params,
	})
	setFail, err := failSvc.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-fail", Query: "budget", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("rerank failure must degrade without error: %v", err)
	}
	if setFail.RerankApplied {
		t.Fatal("expected RerankApplied=false on rerank error")
	}
	if len(failGov.releaseReqs) != 1 || failGov.releaseReqs[0] != "req-fail:rerank" {
		t.Fatalf("expected reservation req-fail:rerank released on error, got %+v", failGov.releaseReqs)
	}

	// 3. Budget quota exceeded degrades with reason=budget_exceeded and releases breaker probe slot.
	quotaReranker := &usageSpyReranker{name: "bge-reranker"}
	quotaGov := &stubRerankGovernance{resolvedModel: "bge-reranker", checkErr: apperror.ErrQuotaExceeded}
	recorder := &recordingMetrics{}
	breaker := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Cooldown: 0})
	quotaSvc := NewService(Options{
		Reranker:      quotaReranker,
		RerankModels:  quotaGov,
		RerankBreaker: breaker,
		Metrics:       recorder,
		Channels:      []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:      params,
	})
	setQuota, err := quotaSvc.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-quota", Query: "budget", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("rerank budget exceeded must degrade without error: %v", err)
	}
	if setQuota.RerankApplied || quotaReranker.calls != 0 {
		t.Fatalf("expected rerank skipped on quota exceeded, got applied=%v calls=%d", setQuota.RerankApplied, quotaReranker.calls)
	}
	assertFusedOrder(t, setQuota)
	if !recorder.has("rerank_degraded_total", "reason", "budget_exceeded") {
		t.Fatalf("expected rerank_degraded_total{reason=budget_exceeded}, got %+v", recorder.records)
	}

	// 4. Lexical offline reranker skips budget enforcement and usage recording.
	lexReranker := &usageSpyReranker{name: "lexical-overlap"}
	lexGov := &stubRerankGovernance{resolvedModel: ""}
	lexSvc := NewService(Options{
		Reranker:     lexReranker,
		RerankModels: lexGov,
		Channels:     []RecallChannel{fixedHitsChannel{name: ChannelKeyword, hits: degradeHits()}},
		Defaults:     params,
	})
	setLex, err := lexSvc.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-lex", Query: "budget", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("retrieve with lexical reranker: %v", err)
	}
	if !setLex.RerankApplied || lexReranker.calls != 1 {
		t.Fatalf("expected lexical reranker to run, got applied=%v calls=%d", setLex.RerankApplied, lexReranker.calls)
	}
	if lexGov.checkCalls != 0 || len(lexGov.records) != 0 {
		t.Fatalf("expected zero budget calls for lexical-overlap, got check=%d records=%d", lexGov.checkCalls, len(lexGov.records))
	}

	// 5. M4: Zero recall candidates skips rerank, model resolution, and budget metering completely.
	emptyReranker := &usageSpyReranker{name: "bge-reranker"}
	emptyGov := &stubRerankGovernance{resolvedModel: "bge-reranker"}
	emptySvc := NewService(Options{
		Reranker:     emptyReranker,
		RerankModels: emptyGov,
		Channels:     []RecallChannel{emptyKeywordChannel{}},
		Defaults:     params,
	})
	setEmpty, err := emptySvc.Retrieve(context.Background(), scope, QueryInput{RequestID: "req-empty", Query: "nothing", KnowledgeBaseID: "kb-1"})
	if err != nil {
		t.Fatalf("retrieve with 0 candidates: %v", err)
	}
	if setEmpty.RerankApplied || emptyReranker.calls != 0 || emptyGov.checkCalls != 0 || len(emptyGov.records) != 0 {
		t.Fatalf("0 candidates must skip rerank and budget metering: applied=%v calls=%d checks=%d records=%d",
			setEmpty.RerankApplied, emptyReranker.calls, emptyGov.checkCalls, len(emptyGov.records))
	}

	// 6. M4: Rerank context propagates scope.TenantID via tenantdb.WithTenant even when
	//    caller passed context.Background() without tenant metadata.
	if reranker.lastTenantID != "tenant-1" {
		t.Fatalf("expected tenantdb tenant-1 propagated to RerankWithUsage context, got %q", reranker.lastTenantID)
	}
}
