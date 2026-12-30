package retrieval

import (
	"context"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
)

// RecallRequest is the scope-bearing recall query. Authorization filters are
// part of the request, not a post-processing step, so a recall query can never
// return rows outside the caller's scope.
type RecallRequest struct {
	TenantID         string
	KnowledgeBaseIDs []string
	Scope            authz.AuthorizationScope
	Query            string
	// TagIDs restricts recall to documents carrying every listed tag.
	TagIDs []string
	// EmbeddingModel is the model that produced the query vector. Vector recall
	// filters on it so a chunk embedded by another model is never compared.
	EmbeddingModel string
	TopK           int
	Threshold      float64
	// EFSearch, Oversample and IterativeScan are vector-adapter hints. Other
	// recall adapters may ignore them; the vector adapter applies them to
	// pgvector.
	EFSearch      int
	Oversample    int
	IterativeScan bool
}

// Rewriter turns a follow-up question into a standalone retrieval query using
// prior conversation turns. An error or empty result means the caller keeps the
// original question.
type Rewriter interface {
	Rewrite(ctx context.Context, query string, history []HistoryTurn) (string, error)
}

// IdentityRewriter keeps the original query. It is the default so retrieval
// never depends on a model unless a rewriter is explicitly wired.
type IdentityRewriter struct{}

func (IdentityRewriter) Rewrite(_ context.Context, query string, _ []HistoryTurn) (string, error) {
	return query, nil
}

// Planner turns a resolved query into an executable plan. The default planner
// builds the evidence-only plan; a future planner can add Wiki/relation steps
// without changing the recall and authorization stages.
type Planner interface {
	Plan(ctx context.Context, input PlanInput) (QueryPlan, error)
}

// PlanInput is everything the planner may consider. Strategy and Params are
// already resolved by the caller, so the planner does not re-read configuration.
type PlanInput struct {
	Scope                  authz.AuthorizationScope
	Query                  QueryInput
	TargetKnowledgeBaseIDs []string
	Strategy               IndexingStrategy
	Params                 Params
	History                []HistoryTurn
	// CapabilityStatuses optionally carries per-KB readiness already fetched
	// during capability enforcement so AdaptivePlanner avoids duplicate calls.
	CapabilityStatuses map[string]CapabilityStatus
	// TargetStrategies optionally carries per-KB indexing strategies loaded
	// during federated configuration resolution.
	TargetStrategies map[string]IndexingStrategy
}

// KeywordSearcher performs BM25 recall over the Evidence Index.
type KeywordSearcher interface {
	SearchKeyword(ctx context.Context, request RecallRequest) ([]Hit, error)
}

// VectorSearcher performs cosine recall over the Evidence Index.
type VectorSearcher interface {
	SearchVector(ctx context.Context, request RecallRequest, embedding []float32) ([]Hit, error)
}

// ExpansionOptions is the resolved expansion policy for one query. Parents are
// always completed when an expander is wired; the counters bound sibling
// neighbours only.
type ExpansionOptions struct {
	// PerSide is how many sibling neighbours are added on each side of a
	// selected chunk.
	PerSide int
	// MaxTotal caps how many neighbour chunks may be added in total, across all
	// documents. Zero or less disables neighbours entirely, which is the
	// explicit way to keep parent completion while turning sibling expansion off.
	MaxTotal int
	// ScoreFactor discounts the anchor score an expanded chunk inherits, so
	// expanded context never outranks the chunk that pulled it in.
	ScoreFactor float64
}

// ChunkExpander loads parent chunks and sibling neighbours for context
// completion. Implementations must apply the same scope filtering as recall.
type ChunkExpander interface {
	Expand(ctx context.Context, request RecallRequest, selected []Candidate, options ExpansionOptions) ([]Candidate, error)
}

// Reranker reorders candidates. The default implementation is a pass-through so
// rerank stays a configurable capability rather than a required dependency.
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []Candidate) ([]Candidate, error)
	Name() string
}

// ModelReranker is implemented by rerankers that can call a model selected at
// request time. Adapters that ignore the model (offline lexical) implement only
// Reranker; retrieval then falls back to Rerank.
type ModelReranker interface {
	Reranker
	RerankWithModel(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, error)
}

// RerankModelResolver reports the rerank model bound to a knowledge base. An
// empty knowledge-base id (cross-KB query) skips resolution.
type RerankModelResolver interface {
	RerankModel(ctx context.Context, tenantID, knowledgeBaseID string) (string, error)
}

// Embedder is the shared model port: ingestion writes and retrieval queries
// through the same contract, so the configured model cannot drift between them.
type Embedder = embedding.Embedder

// EmbeddingBinding is the vector space a knowledge base is pinned to.
type EmbeddingBinding = embedding.Binding

// EmbeddingResolver resolves the exact vector space for one knowledge base.
// Retrieval groups targets by binding and never compares cross-space scores.
type EmbeddingResolver interface {
	ResolveEmbedding(ctx context.Context, tenantID, knowledgeBaseID string) (EmbeddingBinding, Embedder, error)
}

// Authorizer re-checks the final evidence set against the authorization scope.
// A scope can change between recall and delivery, so the evidence set is
// filtered once more before it is handed to generation.
type Authorizer interface {
	FilterReadable(ctx context.Context, scope authz.AuthorizationScope, refs []authz.ResourceRef) ([]authz.ResourceRef, error)
}

// CapabilityStatus reports each projection's readiness independently. A query
// is gated only by the capabilities it declares, so a failed relation run never
// fails a wiki-only or evidence-only query. A disabled projection is vacuously
// ready; the aggregate join status is reported elsewhere for display.
type CapabilityStatus struct {
	WikiReady     bool
	RelationReady bool
}

// KnowledgeJoin reports per-projection readiness for the ProjectionJoin gate.
type KnowledgeJoin interface {
	CapabilityStatus(ctx context.Context, tenantID, knowledgeBaseID string) (CapabilityStatus, error)
}

// FolderSQLFilter returns a parameterized SQL predicate narrowing document rows
// (identified by tableAlias) to folders and D4 per-document source ACLs
// readable in scope. When scope places neither folder nor source-ACL
// restrictions on any target knowledge base, it returns empty strings and
// denyAll=false so callers incur zero overhead.
func FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string, scope authz.AuthorizationScope) (clause string, args []any, denyAll bool) {
	if len(knowledgeBaseIDs) == 0 {
		return "", nil, false
	}
	hasFolderRestricted := false
	hasSourceRestricted := false
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := scope.FolderScopes[kbID]; restricted {
			hasFolderRestricted = true
		}
		if !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID]) {
			hasSourceRestricted = true
		}
	}
	if !hasFolderRestricted && !hasSourceRestricted {
		return "", nil, false
	}
	var (
		fullKBs   []string
		predParts []string
	)
	for _, kbID := range knowledgeBaseIDs {
		kbSourceRestricted := !scope.BypassSourceACL && (scope.SourceACLRestrictedKBs[kbID] || scope.SourceACLOnlyKBs[kbID])
		_, kbFolderRestricted := scope.FolderScopes[kbID]
		if kbSourceRestricted {
			subClause, subArgs, subDeny := scope.SingleKBDocumentAccessSQL(tableAlias, kbID)
			if subDeny {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+subClause+")")
			args = append(args, kbID)
			args = append(args, subArgs...)
			continue
		}
		if kbFolderRestricted {
			access := scope.FolderScopes[kbID]
			if len(access.FolderIDs) == 0 {
				continue
			}
			predParts = append(predParts, "("+tableAlias+".knowledge_base_id = ? AND "+tableAlias+".folder_id IN ?)")
			args = append(args, kbID, access.FolderIDs)
			continue
		}
		fullKBs = append(fullKBs, kbID)
	}
	if len(fullKBs) > 0 {
		predParts = append([]string{tableAlias + ".knowledge_base_id IN ?"}, predParts...)
		args = append([]any{fullKBs}, args...)
	}
	if len(predParts) == 0 {
		return "", nil, true
	}
	return "(" + strings.Join(predParts, " OR ") + ")", args, false
}

// HasRestrictedFolders reports whether any requested knowledge base is subject
// to folder-level or D4 per-document source-ACL narrowing in scope.
func HasRestrictedFolders(knowledgeBaseIDs []string, scope authz.AuthorizationScope) bool {
	if scope.HasSourceACLRestriction(knowledgeBaseIDs) {
		return true
	}
	if len(scope.FolderScopes) == 0 {
		return false
	}
	for _, kbID := range knowledgeBaseIDs {
		if _, restricted := scope.FolderScopes[kbID]; restricted {
			return true
		}
	}
	return false
}
