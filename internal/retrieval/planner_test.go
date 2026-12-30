package retrieval

import (
	"context"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

func TestEvidencePlannerMatchesLegacyPlan(t *testing.T) {
	params := Params{TopK: 8, RerankEnabled: true}
	strategy := IndexingStrategy{VectorEnabled: true, KeywordEnabled: true, RequiredCapabilities: []string{CapabilityEvidence}}
	scope := authz.AuthorizationScope{TenantID: "tenant-a", ACLVersion: "tenant:tenant-a:3"}
	input := PlanInput{
		Scope:                  scope,
		Query:                  QueryInput{RequestID: "req-a", Query: "how does it work"},
		TargetKnowledgeBaseIDs: []string{"kb-a"},
		Strategy:               strategy,
		Params:                 params,
		History:                []HistoryTurn{{Role: "user", Content: "q1"}, {Role: "assistant", Content: "a1"}},
	}
	plan, err := (EvidencePlanner{}).Plan(context.Background(), input)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.SchemaVersion != SchemaQueryPlan || plan.Intent != IntentFact || plan.Mode != ModeEvidence {
		t.Fatalf("plan identity = %+v", plan)
	}
	if plan.RequestID != "req-a" || plan.TenantID != "tenant-a" || plan.AuthorizationScopeVersion != "tenant:tenant-a:3" {
		t.Fatalf("plan scope = %+v", plan)
	}
	if plan.Rewrite != "how does it work" || plan.TopK != 8 || !plan.VectorEnabled || !plan.KeywordEnabled || !plan.RerankEnabled {
		t.Fatalf("plan switches = %+v", plan)
	}
	if len(plan.KnowledgeBaseIDs) != 1 || plan.KnowledgeBaseIDs[0] != "kb-a" {
		t.Fatalf("plan knowledge bases = %+v", plan.KnowledgeBaseIDs)
	}
	if plan.HistoryTurns != 2 {
		t.Fatalf("history turns = %d, want 2", plan.HistoryTurns)
	}
}

func TestServiceUsesInjectedPlanner(t *testing.T) {
	service := NewService(Options{Planner: stubPlanner{plan: QueryPlan{Intent: "custom"}}})
	if service.planner == nil {
		t.Fatalf("default planner must be installed")
	}
	plan, err := service.planner.Plan(context.Background(), PlanInput{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Intent != "custom" {
		t.Fatalf("injected planner was not used: %+v", plan)
	}
}

type stubPlanner struct{ plan QueryPlan }

func (s stubPlanner) Plan(context.Context, PlanInput) (QueryPlan, error) { return s.plan, nil }

type stubJoinStatus struct {
	status CapabilityStatus
	err    error
}

func (s stubJoinStatus) CapabilityStatus(context.Context, string, string) (CapabilityStatus, error) {
	return s.status, s.err
}

func TestAdaptivePlannerRoutesDerivedPlanesWhenReady(t *testing.T) {
	base := PlanInput{
		Scope:                  authz.AuthorizationScope{TenantID: "tenant-a", ACLVersion: "tenant:tenant-a:1"},
		TargetKnowledgeBaseIDs: []string{"kb-a"},
		Strategy:               IndexingStrategy{VectorEnabled: true, KeywordEnabled: true, WikiEnabled: true, GraphEnabled: true},
		Params:                 Params{TopK: 6},
	}

	// Factual query stays on pure EvidencePlanner channels even when derived planes are enabled.
	factInput := base
	factInput.Query = QueryInput{Query: "What is the API timeout in seconds?"}
	factPlan, err := (AdaptivePlanner{Join: stubJoinStatus{status: CapabilityStatus{WikiReady: true, RelationReady: true}}}).Plan(context.Background(), factInput)
	if err != nil {
		t.Fatalf("fact plan: %v", err)
	}
	if factPlan.Intent != IntentFact || factPlan.Mode != ModeEvidence || len(factPlan.Channels) != 2 {
		t.Fatalf("unexpected fact plan: %+v", factPlan)
	}

	// Summary query activates ChannelWiki when WikiReady is true.
	sumInput := base
	sumInput.Query = QueryInput{Query: "请总结系统整体架构概览"}
	sumPlan, err := (AdaptivePlanner{Join: stubJoinStatus{status: CapabilityStatus{WikiReady: true, RelationReady: false}}}).Plan(context.Background(), sumInput)
	if err != nil {
		t.Fatalf("summary plan: %v", err)
	}
	if sumPlan.Intent != IntentSummary || sumPlan.Mode != ModeHybrid || len(sumPlan.Channels) != 3 || sumPlan.Channels[2] != ChannelWiki {
		t.Fatalf("unexpected summary plan: %+v", sumPlan)
	}

	// Relation query activates ChannelRelation + ChannelWiki when both are ready.
	relInput := base
	relInput.Query = QueryInput{Query: "模块 A 和模块 B 之间的依赖关系是什么"}
	relPlan, err := (AdaptivePlanner{Join: stubJoinStatus{status: CapabilityStatus{WikiReady: true, RelationReady: true}}}).Plan(context.Background(), relInput)
	if err != nil {
		t.Fatalf("relation plan: %v", err)
	}
	if relPlan.Intent != IntentRelation || relPlan.Mode != ModeHybrid || len(relPlan.Channels) != 4 {
		t.Fatalf("unexpected relation plan: %+v", relPlan)
	}

	// Unready projections stay on evidence channels without failing the query.
	unreadyPlan, err := (AdaptivePlanner{Join: stubJoinStatus{status: CapabilityStatus{WikiReady: false, RelationReady: false}}}).Plan(context.Background(), relInput)
	if err != nil {
		t.Fatalf("unready plan: %v", err)
	}
	if unreadyPlan.Intent != IntentFact || unreadyPlan.Mode != ModeEvidence || len(unreadyPlan.Channels) != 2 {
		t.Fatalf("unready projections should stay on evidence plan: %+v", unreadyPlan)
	}

	// Tag-filtered queries must stay on evidence channels so untagged wiki/graph
	// projections never bypass document_tags filtering.
	taggedInput := relInput
	taggedInput.Query.TagIDs = []string{"tag-faq"}
	taggedPlan, err := (AdaptivePlanner{Join: stubJoinStatus{status: CapabilityStatus{WikiReady: true, RelationReady: true}}}).Plan(context.Background(), taggedInput)
	if err != nil {
		t.Fatalf("tagged plan: %v", err)
	}
	if taggedPlan.Intent != IntentFact || taggedPlan.Mode != ModeEvidence || len(taggedPlan.Channels) != 2 {
		t.Fatalf("tag-filtered query must stay on evidence-only plan, got: %+v", taggedPlan)
	}
}
