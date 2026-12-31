package retrieval

import (
	"context"

	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/embedding"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
)

// RecallRequest is the scope-bearing recall query. Authorization filters are
// part of the request, not a post-processing step, so a recall query can never
// return rows outside the caller's scope.
type RecallRequest = ports.RecallRequest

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
type KeywordSearcher = ports.KeywordSearcher

// VectorSearcher performs cosine recall over the Evidence Index.
type VectorSearcher = ports.VectorSearcher

// ExpansionOptions is the resolved expansion policy for one query. Parents are
// always completed when an expander is wired; the counters bound sibling
// neighbours only.
type ExpansionOptions = ports.ExpansionOptions

// ChunkExpander loads parent chunks and sibling neighbours for context
// completion. Implementations must apply the same scope filtering as recall.
type ChunkExpander = ports.ChunkExpander

// Reranker reorders candidates. The default implementation is a pass-through so
// rerank stays a configurable capability rather than a required dependency.
type Reranker = ports.Reranker

// ModelReranker is implemented by rerankers that can call a model selected at
// request time. Adapters that ignore the model (offline lexical) implement only
// Reranker; retrieval then falls back to Rerank.
type ModelReranker = ports.ModelReranker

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
// readable in scope.
func FolderSQLFilter(tableAlias string, knowledgeBaseIDs []string, scope authz.AuthorizationScope) (clause string, args []any, denyAll bool) {
	return search.FolderSQLFilter(tableAlias, knowledgeBaseIDs, scope)
}

// HasRestrictedFolders reports whether any requested knowledge base is subject
// to folder-level or D4 per-document source-ACL narrowing in scope.
func HasRestrictedFolders(knowledgeBaseIDs []string, scope authz.AuthorizationScope) bool {
	return ports.HasRestrictedFolders(knowledgeBaseIDs, scope)
}
