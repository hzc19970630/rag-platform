package retrieval

import (
	"context"
	"strings"
)

// EvidencePlanner is the default single-plan implementation: every resolved
// query becomes an evidence-only plan. History is recorded for diagnostics but
// does not rewrite the query; follow-up rewriting is a separate, opt-in plan.
type EvidencePlanner struct{}

func (EvidencePlanner) Plan(_ context.Context, input PlanInput) (QueryPlan, error) {
	var channels []string
	if input.Strategy.KeywordEnabled {
		channels = append(channels, ChannelKeyword)
	}
	if input.Strategy.VectorEnabled {
		channels = append(channels, ChannelVector)
	}
	profile := ClassifyQueryProfile(input.Query.Query)
	return QueryPlan{
		SchemaVersion:             SchemaQueryPlan,
		RequestID:                 input.Query.RequestID,
		TenantID:                  input.Scope.TenantID,
		KnowledgeBaseIDs:          input.TargetKnowledgeBaseIDs,
		AuthorizationScopeVersion: input.Scope.ACLVersion,
		Intent:                    IntentFact,
		Mode:                      ModeEvidence,
		Rewrite:                   input.Query.Query,
		TopK:                      input.Params.TopK,
		VectorEnabled:             input.Strategy.VectorEnabled,
		KeywordEnabled:            input.Strategy.KeywordEnabled,
		RerankEnabled:             input.Params.RerankEnabled,
		Channels:                  channels,
		Fusion:                    FusionRRF,
		QueryProfile:              profile,
		ChannelWeights:            AdaptiveWeights(profile),
		RequiredCapabilities:      input.Strategy.RequiredCapabilities,
		Params:                    input.Params,
		HistoryTurns:              len(input.History),
	}, nil
}

// AdaptivePlanner extends EvidencePlanner across the Knowledge Index and
// Relation Store planes when a knowledge base enables those projections and
// the query asks for high-level synthesis or multi-hop relationships. Factual
// lookups and knowledge bases without derived projections keep the exact
// EvidencePlanner channel set so M3/M7 baselines do not regress.
type AdaptivePlanner struct {
	Join KnowledgeJoin
}

func (p AdaptivePlanner) Plan(ctx context.Context, input PlanInput) (QueryPlan, error) {
	plan, err := (EvidencePlanner{}).Plan(ctx, input)
	if err != nil {
		return QueryPlan{}, err
	}
	if !input.Strategy.WikiEnabled && !input.Strategy.GraphEnabled {
		return plan, nil
	}
	// Derived wiki and relation projections are KB-scoped and do not carry
	// document-tag or D4 per-document source-ACL filters; stay on evidence-only
	// channels whenever tagIds or source ACLs narrow the query so restricted
	// documents cannot bypass access boundaries.
	if len(input.Query.TagIDs) > 0 || input.Scope.HasSourceACLRestriction(input.TargetKnowledgeBaseIDs) {
		return plan, nil
	}
	intent := classifyQueryIntent(input.Query.Query)
	if intent == IntentFact {
		return plan, nil
	}

	wikiReady := input.Strategy.WikiEnabled
	relationReady := input.Strategy.GraphEnabled
	if (p.Join != nil || len(input.CapabilityStatuses) > 0) && len(input.TargetKnowledgeBaseIDs) > 0 {
		wikiReady, relationReady = p.readyProjections(ctx, input.Scope.TenantID, input.TargetKnowledgeBaseIDs, input.Strategy, input.TargetStrategies, input.CapabilityStatuses)
	}

	switch intent {
	case IntentSummary:
		if wikiReady {
			plan.Channels = appendUniqueChannel(plan.Channels, ChannelWiki)
			plan.Intent = IntentSummary
			plan.Mode = ModeHybrid
		}
	case IntentRelation:
		added := false
		if relationReady {
			plan.Channels = appendUniqueChannel(plan.Channels, ChannelRelation)
			added = true
		}
		if wikiReady {
			plan.Channels = appendUniqueChannel(plan.Channels, ChannelWiki)
			added = true
		}
		if added {
			plan.Intent = IntentRelation
			plan.Mode = ModeHybrid
		}
	}
	return plan, nil
}

func (p AdaptivePlanner) readyProjections(ctx context.Context, tenantID string, kbIDs []string, strategy IndexingStrategy, targetStrategies map[string]IndexingStrategy, cached map[string]CapabilityStatus) (wikiReady, relationReady bool) {
	for _, kbID := range kbIDs {
		kbStrategy := strategy
		if len(targetStrategies) > 0 {
			if specific, ok := targetStrategies[kbID]; ok {
				kbStrategy = specific
			}
		}
		if !kbStrategy.WikiEnabled && !kbStrategy.GraphEnabled {
			continue
		}
		status, ok := cached[kbID]
		if !ok {
			if p.Join == nil {
				continue
			}
			var err error
			status, err = p.Join.CapabilityStatus(ctx, tenantID, kbID)
			if err != nil {
				continue
			}
		}
		if kbStrategy.WikiEnabled && status.WikiReady {
			wikiReady = true
		}
		if kbStrategy.GraphEnabled && status.RelationReady {
			relationReady = true
		}
		if (!strategy.WikiEnabled || wikiReady) && (!strategy.GraphEnabled || relationReady) {
			break
		}
	}
	return wikiReady, relationReady
}

var (
	relationIntentCues = []string{
		"关系", "联系", "关联", "影响", "依赖", "归属", "上下游",
		"relationship", "relation", "between", "connect", "connection", "depend", "impact", "affect",
	}
	summaryIntentCues = []string{
		"总结", "概览", "汇总", "全貌", "主题", "梳理", "综述",
		"overview", "summarize", "summary", "architecture", "roadmap",
	}
)

func classifyQueryIntent(query string) string {
	lowered := strings.ToLower(strings.TrimSpace(query))
	if lowered == "" {
		return IntentFact
	}
	for _, cue := range relationIntentCues {
		if strings.Contains(lowered, cue) {
			return IntentRelation
		}
	}
	for _, cue := range summaryIntentCues {
		if strings.Contains(lowered, cue) {
			return IntentSummary
		}
	}
	return IntentFact
}

func appendUniqueChannel(channels []string, channel string) []string {
	for _, existing := range channels {
		if existing == channel {
			return channels
		}
	}
	return append(channels, channel)
}
