package retrieval

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/authz"
)

func TestClassifyQueryProfile(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  QueryProfile
	}{
		// Exact-match / lexical-heavy cues
		{name: "error code hyphen", query: "What causes ERR-404 on gateway?", want: QueryProfileExact},
		{name: "compact id B31", query: "Explain B31 compliance requirements", want: QueryProfileExact},
		{name: "ISO standard hyphen", query: "ISO-27001 audit evidence checklist", want: QueryProfileExact},
		{name: "GB standard space", query: "GB 11643 identity validation rule", want: QueryProfileExact},
		{name: "GB/T standard", query: "GB/T 22239 等保三级要求", want: QueryProfileExact},
		{name: "incident ID", query: "Root cause of INC-2025-0914", want: QueryProfileExact},
		{name: "quoted phrase ascii", query: `Where is "unsupported_scanned_pdf" returned?`, want: QueryProfileExact},
		{name: "quoted phrase cjk", query: "文档中的“只读本地缓存”策略是什么", want: QueryProfileExact},
		{name: "backtick code", query: "What does `citation_rejected` mean?", want: QueryProfileExact},
		{name: "snake_case identifier", query: "How is embedding_top_k resolved?", want: QueryProfileExact},
		{name: "camelCase identifier", query: "Where is queryProfile recorded?", want: QueryProfileExact},
		{name: "kebab service id", query: "How does svc-kms-gateway degrade?", want: QueryProfileExact},
		{name: "version string", query: "Release notes for v0.17.0", want: QueryProfileExact},
		{name: "api path", query: "Replacement for /api/v1/legacy-search", want: QueryProfileExact},
		{name: "url", query: "Check https://docs.example.com/sla", want: QueryProfileExact},
		{name: "filename", query: "What does postgres_fts.go do?", want: QueryProfileExact},

		// Semantic / conceptual cues (without exact identifiers)
		{name: "english explanatory why", query: "Why does hybrid retrieval combine lexical and dense search?", want: QueryProfileSemantic},
		{name: "english how does", query: "How does multi-tenant isolation prevent cross-tenant reads?", want: QueryProfileSemantic},
		{name: "english comparison", query: "Compare the difference between owner and editor roles", want: QueryProfileSemantic},
		{name: "english overview", query: "Summarize the enterprise privacy retention policy overview", want: QueryProfileSemantic},
		{name: "chinese explanatory", query: "为什么需要在长章节切分时保留标题上下文？", want: QueryProfileSemantic},
		{name: "chinese comparison", query: "向量检索和关键词检索的区别是什么", want: QueryProfileSemantic},
		{name: "chinese how", query: "员工跨年度差旅费用如何提交报销", want: QueryProfileSemantic},

		// Balanced / neutral cues
		{name: "empty", query: "   ", want: QueryProfileBalanced},
		{name: "neutral short english", query: "fixed query", want: QueryProfileBalanced},
		{name: "neutral factual english", query: "Singapore hotel reimbursement cap", want: QueryProfileBalanced},
		{name: "neutral factual chinese", query: "2025年Q3总营业收入", want: QueryProfileBalanced},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyQueryProfile(tc.query); got != tc.want {
				t.Fatalf("ClassifyQueryProfile(%q) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
}

func TestAdaptiveWeightsCalibration(t *testing.T) {
	exact := AdaptiveWeights(QueryProfileExact)
	if exact[ChannelKeyword] != 1.35 || exact[ChannelVector] != 0.85 {
		t.Fatalf("exact weights = %+v, want keyword=1.35 vector=0.85", exact)
	}
	semantic := AdaptiveWeights(QueryProfileSemantic)
	if semantic[ChannelVector] != 1.25 || semantic[ChannelKeyword] != 0.90 {
		t.Fatalf("semantic weights = %+v, want vector=1.25 keyword=0.90", semantic)
	}
	balanced := AdaptiveWeights(QueryProfileBalanced)
	if balanced[ChannelKeyword] != 1.0 || balanced[ChannelVector] != 1.0 {
		t.Fatalf("balanced weights = %+v, want keyword=1.0 vector=1.0", balanced)
	}
	unknown := AdaptiveWeights(QueryProfile("unknown"))
	if unknown[ChannelKeyword] != 1.0 || unknown[ChannelVector] != 1.0 {
		t.Fatalf("unknown profile weights = %+v, want equal 1.0", unknown)
	}
}

func TestWeightedRRFusionRanksAdaptivelyAndPreservesDefaultCompatibility(t *testing.T) {
	channels := map[string][]Hit{
		ChannelKeyword: {{ChunkID: "kw-top", Score: 10, Rank: 1}},
		ChannelVector:  {{ChunkID: "vec-top", Score: 0.95, Rank: 1}},
		ChannelWiki:    {{ChunkID: "wiki-top", Score: 0.9, Rank: 1}},
	}
	params := Params{RRFK: 60}

	// Default RRFusion{} with nil ChannelWeights keeps all weights at 1.0.
	unweighted := (RRFusion{}).Fuse(channels, params)
	wantBase := 1.0 / 61.0
	for _, c := range unweighted {
		if math.Abs(c.Score-wantBase) > 1e-12 {
			t.Fatalf("unweighted %s score = %.15f, want %.15f", c.ChunkID, c.Score, wantBase)
		}
	}

	// Explicit ChannelWeights overrides defaults, with unlisted or non-positive channels defaulting to 1.0.
	explicit := (RRFusion{
		ChannelWeights: map[string]float64{
			ChannelKeyword: 1.5,
			ChannelVector:  0.5,
			"invalid":      -2.0,
		},
	}).Fuse(channels, params)
	if explicit[0].ChunkID != "kw-top" || math.Abs(explicit[0].Score-1.5/61.0) > 1e-12 {
		t.Fatalf("explicit top = %+v, want kw-top at 1.5/61", explicit[0])
	}
	if explicit[1].ChunkID != "wiki-top" || math.Abs(explicit[1].Score-1.0/61.0) > 1e-12 {
		t.Fatalf("unlisted channel should keep 1.0 weight, got %+v", explicit[1])
	}
	if explicit[2].ChunkID != "vec-top" || math.Abs(explicit[2].Score-0.5/61.0) > 1e-12 {
		t.Fatalf("explicit vec = %+v, want vec-top at 0.5/61", explicit[2])
	}

	// FuseWithPlan adapts to QueryProfileExact (keyword 1.35 > wiki 1.0 > vector 0.85).
	exactPlan := QueryPlan{QueryProfile: QueryProfileExact}
	exactRes := (RRFusion{}).FuseWithPlan(channels, params, exactPlan)
	if exactRes[0].ChunkID != "kw-top" || exactRes[1].ChunkID != "wiki-top" || exactRes[2].ChunkID != "vec-top" {
		t.Fatalf("exact profile order = %+v, want [kw-top, wiki-top, vec-top]", exactRes)
	}
	if math.Abs(exactRes[0].Score-1.35/61.0) > 1e-12 || math.Abs(exactRes[2].Score-0.85/61.0) > 1e-12 {
		t.Fatalf("exact profile scores unexpected: kw=%.12f vec=%.12f", exactRes[0].Score, exactRes[2].Score)
	}

	// FuseWithPlan adapts to QueryProfileSemantic (vector 1.25 > wiki 1.0 > keyword 0.90).
	semPlan := QueryPlan{QueryProfile: QueryProfileSemantic}
	semRes := (RRFusion{}).FuseWithPlan(channels, params, semPlan)
	if semRes[0].ChunkID != "vec-top" || semRes[1].ChunkID != "wiki-top" || semRes[2].ChunkID != "kw-top" {
		t.Fatalf("semantic profile order = %+v, want [vec-top, wiki-top, kw-top]", semRes)
	}
	if math.Abs(semRes[0].Score-1.25/61.0) > 1e-12 || math.Abs(semRes[2].Score-0.90/61.0) > 1e-12 {
		t.Fatalf("semantic profile scores unexpected: vec=%.12f kw=%.12f", semRes[0].Score, semRes[2].Score)
	}
}

func TestPlannerAndServiceRecordQueryProfileAndApplyAdaptiveRRF(t *testing.T) {
	keyword := &fakeChannel{
		name: ChannelKeyword,
		hits: []Hit{{ChunkID: "kw-1", DocumentID: "d1", KnowledgeBaseID: "kb1", Content: "ERR-404 troubleshooting", Score: 5.0, Rank: 1}},
	}
	vector := &fakeChannel{
		name: ChannelVector,
		hits: []Hit{{ChunkID: "vec-1", DocumentID: "d2", KnowledgeBaseID: "kb1", Content: "conceptual overview of error handling", Score: 0.9, Rank: 1}},
	}
	svc := NewService(Options{
		Defaults: DefaultParams(),
		Channels: []RecallChannel{keyword, vector},
	})
	scope := authz.AuthorizationScope{TenantID: "t1", KnowledgeBaseIDs: []string{"kb1"}}

	// Exact query boosts keyword hit above vector hit and records profile in plan JSON.
	exactEvidence, err := svc.Retrieve(context.Background(), scope, QueryInput{
		RequestID:       "req-exact",
		KnowledgeBaseID: "kb1",
		Query:           "What causes ERR-404 in v0.17.0?",
	})
	if err != nil {
		t.Fatalf("exact retrieve: %v", err)
	}
	if exactEvidence.Plan.QueryProfile != QueryProfileExact {
		t.Fatalf("exact plan.QueryProfile = %q, want %q", exactEvidence.Plan.QueryProfile, QueryProfileExact)
	}
	if len(exactEvidence.Items) != 2 || exactEvidence.Items[0].ChunkID != "kw-1" {
		t.Fatalf("exact query should rank kw-1 first, got %+v", exactEvidence.Items)
	}
	encoded, err := json.Marshal(exactEvidence.Plan)
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if !strings.Contains(string(encoded), `"queryProfile":"exact"`) || !strings.Contains(string(encoded), `"channelWeights"`) {
		t.Fatalf("plan JSON missing queryProfile/channelWeights: %s", encoded)
	}

	// Semantic query boosts vector hit above keyword hit.
	semEvidence, err := svc.Retrieve(context.Background(), scope, QueryInput{
		RequestID:       "req-semantic",
		KnowledgeBaseID: "kb1",
		Query:           "Explain the architectural difference between lexical and semantic recall",
	})
	if err != nil {
		t.Fatalf("semantic retrieve: %v", err)
	}
	if semEvidence.Plan.QueryProfile != QueryProfileSemantic {
		t.Fatalf("semantic plan.QueryProfile = %q, want %q", semEvidence.Plan.QueryProfile, QueryProfileSemantic)
	}
	if len(semEvidence.Items) != 2 || semEvidence.Items[0].ChunkID != "vec-1" {
		t.Fatalf("semantic query should rank vec-1 first, got %+v", semEvidence.Items)
	}
}
