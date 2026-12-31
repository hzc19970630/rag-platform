package retrieval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/circuitbreaker"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gorm"
)

// QueryInput is one online query. When both KnowledgeBaseID and
// KnowledgeBaseIDs are empty, the query runs across every knowledge base in
// the authorization scope (up to MaxFederatedKnowledgeBases).
type QueryInput struct {
	RequestID       string
	Query           string
	KnowledgeBaseID string
	// KnowledgeBaseIDs targets an explicit subset of authorized knowledge bases
	// for federated search. Mutually exclusive with KnowledgeBaseID.
	KnowledgeBaseIDs []string
	// MaxPerKnowledgeBase optionally caps how many evidence items a single
	// knowledge base may contribute during federated search (0 disables).
	MaxPerKnowledgeBase int
	// DedupeAcrossKnowledgeBases collapses identical content hashes across
	// distinct knowledge bases when true.
	DedupeAcrossKnowledgeBases bool
	// SessionOverride is the third parameter tier, supplied per request.
	SessionOverride string
	// TagIDs narrows evidence to documents carrying every listed tag. Tags
	// never grant access; authorization still comes from the scope.
	TagIDs []string
	// History is the recent conversation context. The default planner records
	// only its size; a future planner can use it for follow-up rewriting.
	History []HistoryTurn
	// QueryDLPScreened indicates the caller (e.g. conversation.Service) already
	// screened input.Query through DLP so retrieval should not double-fire
	// query DLP audit logs and metrics.
	QueryDLPScreened bool
}

// HistoryTurn is one prior user or assistant message. Only completed answers
// are supplied by the conversation service.
type HistoryTurn struct {
	Role    string
	Content string
}

type Service struct {
	db            *gorm.DB
	keyword       KeywordSearcher
	vector        VectorSearcher
	expander      ChunkExpander
	reranker      Reranker
	rerankModels  RerankModelResolver
	rerankBreaker *circuitbreaker.Breaker
	authz         Authorizer
	join          KnowledgeJoin
	defaults      Params
	tenantParams  TenantParamsResolver
	planner       Planner
	rewriter      Rewriter
	executor      *PlanExecutor
	metrics       metrics.Recorder
	dlp           DLPGuard
}

// DLPGuard optionally masks or blocks sensitive data on retrieval queries and
// returned evidence snippets without coupling retrieval to internal/dlp.
type DLPGuard interface {
	ProcessQuery(ctx context.Context, tenantID, kbID, actorID, text string) (string, error)
	ProcessOutput(ctx context.Context, tenantID, kbID, actorID, text string) (string, error)
}

func (s *Service) SetDLPGuard(guard DLPGuard) {
	s.dlp = guard
}

// SetChannelTimeout configures an optional per-channel soft timeout on the
// underlying PlanExecutor so slow secondary channels degrade gracefully.
func (s *Service) SetChannelTimeout(channel string, timeout time.Duration) {
	if s.executor != nil {
		s.executor.SetChannelTimeout(channel, timeout)
	}
}

// SetDefaultChannelTimeout configures an optional default per-channel soft
// timeout on the underlying PlanExecutor.
func (s *Service) SetDefaultChannelTimeout(timeout time.Duration) {
	if s.executor != nil {
		s.executor.SetDefaultChannelTimeout(timeout)
	}
}

// TenantParamsResolver loads the tenant tier of the retrieval override chain.
// It is optional: tests and single-tenant fixtures keep the deployment tier.
type TenantParamsResolver interface {
	TenantRetrievalOverride(ctx context.Context, tenantID string) (string, error)
}

type Options struct {
	DB       *gorm.DB
	Keyword  KeywordSearcher
	Vector   VectorSearcher
	Embedder Embedder
	// EmbeddingResolver resolves one vector space per target knowledge base.
	// Nil keeps the single deployment Embedder, which is what unit tests and
	// single-space fixtures use.
	EmbeddingResolver EmbeddingResolver
	Expander          ChunkExpander
	Reranker          Reranker
	// RerankModels resolves the knowledge-base rerank binding. Nil keeps the
	// adapter's configured model.
	RerankModels RerankModelResolver
	// RerankBreaker optionally layers an outer circuit breaker around the
	// rerank call. When nil, remote rerankers rely solely on their own internal
	// resilience.Guard breaker without double-breaking.
	RerankBreaker *circuitbreaker.Breaker
	Authz         Authorizer
	Join          KnowledgeJoin
	Defaults      Params
	// TenantParams resolves the tenant tier. Nil leaves the deployment plus
	// knowledge-base tiers, which is what unit tests and fixtures use.
	TenantParams TenantParamsResolver
	Planner      Planner
	Rewriter     Rewriter
	Metrics      metrics.Recorder
	// Channels and Fusions extend the default keyword/vector + RRF setup. The
	// retrieval service only registers them; the plan chooses what runs.
	Channels []RecallChannel
	Fusions  []FusionStrategy
}

func NewService(options Options) *Service {
	reranker := options.Reranker
	if reranker == nil {
		reranker = NoopReranker{}
	}
	planner := options.Planner
	if planner == nil {
		planner = EvidencePlanner{}
	}
	rewriter := options.Rewriter
	if rewriter == nil {
		rewriter = IdentityRewriter{}
	}
	recorder := options.Metrics
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	service := &Service{
		db:            options.DB,
		keyword:       options.Keyword,
		vector:        options.Vector,
		expander:      options.Expander,
		reranker:      reranker,
		rerankModels:  options.RerankModels,
		rerankBreaker: options.RerankBreaker,
		authz:         options.Authz,
		join:          options.Join,
		defaults:      options.Defaults,
		tenantParams:  options.TenantParams,
		planner:       planner,
		rewriter:      rewriter,
		metrics:       recorder,
	}
	channels := append([]RecallChannel{}, options.Channels...)
	if options.Keyword != nil {
		channels = append(channels, KeywordChannel{Searcher: options.Keyword})
	}
	if options.Vector != nil && (options.EmbeddingResolver != nil || options.Embedder != nil) {
		channels = append(channels, VectorChannel{
			Searcher: options.Vector, Embedder: options.Embedder, Resolver: options.EmbeddingResolver, Metrics: service.metrics,
		})
	}
	service.executor = NewPlanExecutor(channels, options.Fusions)
	service.executor.SetMetrics(service.metrics)
	return service
}

// Retrieve runs the fixed first-phase plan: normalize, resolve parameters,
// recall from both channels in parallel, fuse, expand, trim and re-check
// authorization.
func (s *Service) Retrieve(ctx context.Context, scope authz.AuthorizationScope, input QueryInput) (EvidenceSet, error) {
	started := time.Now()
	defer func() { s.metrics.Observe("retrieval_duration_ms", time.Since(started), nil) }()
	ctx, span := observability.StartSpan(ctx, "retrieval.retrieve",
		attribute.String("request.id", input.RequestID),
		attribute.String("tenant.id", scope.TenantID),
	)
	defer span.End()
	query := normalizeQuery(input.Query)
	if query == "" {
		return EvidenceSet{}, apperror.Invalidf("query is required")
	}
	if strings.TrimSpace(scope.TenantID) == "" {
		return EvidenceSet{}, apperror.Invalidf("authorization scope is required")
	}
	if input.MaxPerKnowledgeBase < 0 || input.MaxPerKnowledgeBase > 50 {
		return EvidenceSet{}, apperror.Invalidf("maxPerKnowledgeBase must be between 0 and 50")
	}
	singleKBID := strings.TrimSpace(input.KnowledgeBaseID)
	if singleKBID != "" && len(input.KnowledgeBaseIDs) > 0 {
		return EvidenceSet{}, apperror.Invalidf("knowledgeBaseId and knowledgeBaseIds are mutually exclusive")
	}
	scopeSet := make(map[string]struct{}, len(scope.KnowledgeBaseIDs))
	for _, id := range scope.KnowledgeBaseIDs {
		scopeSet[id] = struct{}{}
	}
	var targetIDs []string
	switch {
	case singleKBID != "":
		if _, ok := scopeSet[singleKBID]; !ok {
			return EvidenceSet{}, apperror.ErrForbidden
		}
		targetIDs = []string{singleKBID}
	case len(input.KnowledgeBaseIDs) > 0:
		normalized, err := normalizeKnowledgeBaseIDs(input.KnowledgeBaseIDs)
		if err != nil {
			return EvidenceSet{}, err
		}
		for _, id := range normalized {
			if _, ok := scopeSet[id]; !ok {
				return EvidenceSet{}, apperror.ErrForbidden
			}
		}
		targetIDs = normalized
		if len(targetIDs) == 1 {
			singleKBID = targetIDs[0]
		}
	default:
		if len(scope.KnowledgeBaseIDs) > MaxFederatedKnowledgeBases {
			return EvidenceSet{}, apperror.Invalidf("federated search supports at most %d knowledge bases; pass knowledgeBaseIds to narrow scope", MaxFederatedKnowledgeBases)
		}
		targetIDs = scope.KnowledgeBaseIDs
		if len(targetIDs) == 1 {
			singleKBID = targetIDs[0]
		}
	}
	if len(targetIDs) == 0 {
		return EvidenceSet{}, nil
	}

	if s.dlp != nil && !input.QueryDLPScreened {
		maskedQuery, dlpErr := s.dlp.ProcessQuery(ctx, scope.TenantID, singleKBID, scope.SubjectID, query)
		if dlpErr != nil {
			return EvidenceSet{}, dlpErr
		}
		query = maskedQuery
	}
	retrievalQuery := query
	if len(input.History) > 0 {
		var (
			rewritten string
			err       error
		)
		if scoped, ok := s.rewriter.(scopedRewriter); ok {
			rewritten, err = scoped.RewriteScoped(ctx, scope.TenantID, singleKBID, input.RequestID, scope.SubjectID, query, input.History)
		} else {
			rewritten, err = s.rewriter.Rewrite(ctx, query, input.History)
		}
		switch {
		case errors.Is(err, apperror.ErrQuotaExceeded):
			slog.Warn("query_rewrite_degraded_budget_exceeded",
				"tenant_id", scope.TenantID,
				"knowledge_base_id", singleKBID,
				"request_id", input.RequestID,
				"error", err,
			)
			span.SetAttributes(
				attribute.Bool("query.rewrite_budget_exceeded", true),
				attribute.String("query.rewrite_error", err.Error()),
			)
		case err != nil:
			span.SetAttributes(attribute.String("query.rewrite_error", err.Error()))
		case strings.TrimSpace(rewritten) != "":
			retrievalQuery = normalizeQuery(rewritten)
			span.SetAttributes(attribute.Bool("query.rewrite_applied", retrievalQuery != query))
		}
	}

	effectiveInput := input
	effectiveInput.KnowledgeBaseID = singleKBID
	strategy, params, targetStrategies, err := s.resolveTargetConfig(ctx, scope, effectiveInput, targetIDs)
	if err != nil {
		return EvidenceSet{}, err
	}
	capabilityStatuses, err := s.enforceCapabilitiesWithStatus(ctx, scope, targetIDs, strategy, singleKBID, targetStrategies)
	if err != nil {
		return EvidenceSet{}, err
	}
	if len(targetIDs) > 1 && input.MaxPerKnowledgeBase > 0 {
		if params.KeywordTopK > 0 {
			oversampled := params.KeywordTopK * 2
			if oversampled > 100 {
				oversampled = 100
			}
			if oversampled > params.KeywordTopK {
				params.KeywordTopK = oversampled
			}
		}
		if params.EmbeddingTopK > 0 {
			oversampled := params.EmbeddingTopK * 2
			if oversampled > 100 {
				oversampled = 100
			}
			if oversampled > params.EmbeddingTopK {
				params.EmbeddingTopK = oversampled
			}
		}
	}

	recall := RecallRequest{TenantID: scope.TenantID, KnowledgeBaseIDs: targetIDs, Scope: scope, Query: retrievalQuery, TagIDs: normalizeTagIDs(input.TagIDs)}
	if len(recall.TagIDs) > maxRecallTagFilters {
		return EvidenceSet{}, apperror.Invalidf("too many tag filters")
	}
	planQuery := effectiveInput
	planQuery.Query = retrievalQuery
	plan, err := s.planner.Plan(ctx, PlanInput{
		Scope: scope, Query: planQuery, TargetKnowledgeBaseIDs: targetIDs,
		Strategy: strategy, Params: params, History: input.History,
		CapabilityStatuses: capabilityStatuses, TargetStrategies: targetStrategies,
	})
	if err != nil {
		return EvidenceSet{}, fmt.Errorf("build query plan: %w", err)
	}

	candidates, err := s.executor.Execute(ctx, plan, params, recall)
	if err != nil {
		return EvidenceSet{}, err
	}
	deduped := dedupe(candidates)

	rerankApplied := false
	_, perRequestModel := s.reranker.(ModelReranker)
	canResolveTenantRerank := perRequestModel && s.rerankModels != nil && singleKBID != ""
	if plan.RerankEnabled && len(deduped) > 0 && s.reranker != nil && (s.reranker.Name() != "none" || canResolveTenantRerank) {
		// The binding only applies to a single knowledge base; a cross-KB query
		// has no one binding and keeps the adapter's configured model. Offline
		// rerankers ignore the model unless wrapped in a routing reranker with
		// a tenant KB binding.
		rerankModel := ""
		degradeReason := ""
		if canResolveTenantRerank {
			resolved, err := s.rerankModels.RerankModel(ctx, scope.TenantID, singleKBID)
			if err != nil {
				degradeReason = "resolve"
				s.metrics.Inc("model_errors_total", metrics.Labels("model", "rerank", "stage", "resolve"))
				slog.Warn("rerank_degraded", "reason", degradeReason, "knowledge_base_id", singleKBID, "error", err)
			} else {
				rerankModel = strings.TrimSpace(resolved)
			}
		}
		effectiveModel := rerankModel
		if effectiveModel == "" {
			effectiveModel = strings.TrimSpace(s.reranker.Name())
		}
		skipRerank := degradeReason == "" && (effectiveModel == "" || effectiveModel == "none")

		// Rerank never fails the query: recall and fusion already produced a
		// usable evidence set, so an outage or budget cap only loses the reordering.
		breakerAcquired := false
		if !skipRerank && degradeReason == "" && s.rerankBreaker != nil {
			if !s.rerankBreaker.Allow() {
				degradeReason = "breaker_open"
				slog.Warn("rerank_degraded", "reason", degradeReason, "knowledge_base_id", singleKBID)
			} else {
				breakerAcquired = true
			}
		}
		var (
			rerankGov      rerankBudgetGovernance
			rerankReqID    string
			budgetReserved bool
		)
		if !skipRerank && degradeReason == "" && effectiveModel != "lexical-overlap" && s.rerankModels != nil {
			if gov, ok := s.rerankModels.(rerankBudgetGovernance); ok {
				rerankGov = gov
				if base := strings.TrimSpace(input.RequestID); base != "" {
					rerankReqID = base + ":rerank"
				} else {
					rerankReqID = newRerankBudgetRequestID()
				}
				checkRes, budgetErr := gov.CheckBudget(ctx, scope.TenantID, singleKBID, "rerank", rerankReqID, scope.SubjectID)
				if budgetErr != nil {
					if breakerAcquired {
						s.rerankBreaker.Release()
						breakerAcquired = false
					}
					if errors.Is(budgetErr, apperror.ErrQuotaExceeded) {
						degradeReason = "budget_exceeded"
					} else {
						degradeReason = "error"
					}
					slog.Warn("rerank_degraded", "reason", degradeReason, "model", effectiveModel, "knowledge_base_id", singleKBID, "error", budgetErr)
				} else {
					if strings.TrimSpace(checkRes.ReservationID) != "" {
						rerankReqID = checkRes.ReservationID
					}
					budgetReserved = true
				}
			}
		}
		if !skipRerank && degradeReason == "" {
			rerankCtx := ctx
			if _, hasTenant := tenantdb.TenantFrom(rerankCtx); !hasTenant && scope.TenantID != "" {
				rerankCtx = tenantdb.WithTenant(rerankCtx, scope.TenantID)
			}
			reranked, usedTokens, err := s.rerankWithUsage(rerankCtx, rerankModel, retrievalQuery, deduped)
			if err != nil {
				if budgetReserved && rerankGov != nil {
					rerankGov.ReleaseBudgetReservation(context.WithoutCancel(ctx), scope.TenantID, singleKBID, rerankReqID)
				}
				modelLabel := effectiveModel
				if modelLabel == "" {
					modelLabel = s.reranker.Name()
				}
				if errors.Is(err, resilience.ErrCircuitOpen) {
					degradeReason = "breaker_open"
					if breakerAcquired {
						s.rerankBreaker.Release()
					}
				} else {
					degradeReason = "error"
					s.metrics.Inc("model_errors_total", metrics.Labels("model", modelLabel, "stage", "rerank"))
					if breakerAcquired {
						if ctx.Err() != nil {
							s.rerankBreaker.Release()
						} else {
							s.rerankBreaker.Failure()
						}
					}
				}
				slog.Warn("rerank_degraded", "reason", degradeReason, "model", modelLabel, "knowledge_base_id", singleKBID, "error", err)
			} else {
				if breakerAcquired {
					s.rerankBreaker.Success()
				}
				if budgetReserved && rerankGov != nil {
					if usedTokens <= 0 && len(deduped) > 0 {
						usedTokens = estimateRerankTokens(retrievalQuery, deduped)
					}
					if recordErr := rerankGov.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
						TenantID:        scope.TenantID,
						KnowledgeBaseID: singleKBID,
						Operation:       "rerank",
						Model:           effectiveModel,
						PromptTokens:    usedTokens,
						RequestID:       rerankReqID,
						ActorID:         scope.SubjectID,
					}); recordErr != nil {
						rerankGov.ReleaseBudgetReservation(context.WithoutCancel(ctx), scope.TenantID, singleKBID, rerankReqID)
						slog.Warn("rerank_usage_record_failed", "tenant_id", scope.TenantID, "knowledge_base_id", singleKBID, "model", effectiveModel, "error", recordErr)
					}
				}
				// rerank_threshold and rerank_top_k bound the reranked candidate set that
				// goes on to context expansion. They only apply while rerank is actually
				// running; top_k still bounds the final evidence list below.
				reranked = aboveRerankThreshold(reranked, params.RerankThreshold)
				reranked = truncateReranked(reranked, params.RerankTopK)
				deduped = reranked
				rerankApplied = true
			}
		}
		if degradeReason != "" {
			s.metrics.Inc("rerank_degraded_total", metrics.Labels("reason", degradeReason))
			span.SetAttributes(attribute.String("rerank.degraded_reason", degradeReason))
		}
	}

	expanded := deduped
	// Parent chunks are always completed when an expander is wired: the two
	// counters govern sibling neighbours only, so zeroing them must not drop the
	// parent context as well.
	if s.expander != nil {
		anchors := captureRerankAnchors(deduped)
		var expandErr error
		expanded, expandErr = s.expander.Expand(ctx, recall, deduped, ExpansionOptions{
			PerSide:     params.AdjacentExpansion,
			MaxTotal:    params.MaxAdjacentChunks,
			ScoreFactor: params.ExpansionScoreFactor,
		})
		if expandErr != nil {
			slog.Warn("chunk_expansion_degraded", "knowledge_base_id", singleKBID, "error", expandErr)
			span.SetAttributes(attribute.String("expansion.degraded_error", expandErr.Error()))
			expanded = deduped
		} else if anchors.hasScores {
			propagateExpandedRerankScores(expanded, anchors, params.ExpansionScoreFactor)
		}
	}
	expanded = dedupe(expanded)
	SortCandidates(expanded)
	// Re-check authorization BEFORE per-document/KB quotas, cross-KB dedupe,
	// top_k truncation, and token budgeting so revoked candidates backfill
	// cleanly from ranks TopK+1..N instead of starving authorized evidence.
	expanded, dropped, err := s.recheckAuthorization(ctx, scope, expanded)
	if err != nil {
		return EvidenceSet{}, err
	}
	// Repeated pages or copied blocks inside one document add no information but
	// consume evidence slots, so collapse them before the quota and the top_k
	// cut. Identical text in *different* documents is kept: separate files
	// stating the same thing is a source signal, not noise.
	var duplicates, crossKBDupes, capped, kbCapped int
	expanded, duplicates = dedupeWithinDocument(expanded)
	if input.DedupeAcrossKnowledgeBases && len(targetIDs) > 1 {
		expanded, crossKBDupes = dedupeAcrossKnowledgeBases(expanded)
	}
	expanded, capped = capPerDocument(expanded, params.MaxPerDocument)
	if input.MaxPerKnowledgeBase > 0 && len(targetIDs) > 1 {
		expanded, kbCapped = capPerKnowledgeBase(expanded, input.MaxPerKnowledgeBase)
	}

	if plan.TopK >= 0 && len(expanded) > plan.TopK {
		expanded = expanded[:plan.TopK]
	}
	authorized, tokens := applyTokenLimit(expanded, params.ContextTokenLimit)
	kbCounts := make(map[string]int, len(targetIDs))
	for index := range authorized {
		authorized[index].EvidenceKind = evidenceKind(authorized[index].SourcePath)
		if s.dlp != nil && authorized[index].Content != "" {
			masked, dlpErr := s.dlp.ProcessOutput(ctx, scope.TenantID, authorized[index].KnowledgeBaseID, scope.SubjectID, authorized[index].Content)
			if dlpErr != nil {
				return EvidenceSet{}, dlpErr
			}
			authorized[index].Content = masked
		}
		if authorized[index].KnowledgeBaseID != "" {
			kbCounts[authorized[index].KnowledgeBaseID]++
		}
	}
	if len(kbCounts) == 0 {
		kbCounts = nil
	}
	coverage := s.coverageNotices(ctx, scope, targetIDs)

	if duplicates > 0 {
		s.metrics.Inc("evidence_dropped_total", metrics.Labels("reason", "duplicate_in_document"))
	}
	if crossKBDupes > 0 {
		s.metrics.Inc("evidence_dropped_total", metrics.Labels("reason", "duplicate_cross_kb"))
	}
	if capped > 0 {
		s.metrics.Inc("evidence_dropped_total", metrics.Labels("reason", "document_quota"))
	}
	if kbCapped > 0 {
		s.metrics.Inc("evidence_dropped_total", metrics.Labels("reason", "knowledge_base_quota"))
	}

	span.SetAttributes(
		attribute.String("query.profile", string(plan.QueryProfile)),
		attribute.Int("evidence.count", len(authorized)),
		attribute.Int("evidence.dropped_by_authorization", dropped),
		attribute.Int("evidence.dropped_duplicate_in_document", duplicates),
		attribute.Int("evidence.dropped_duplicate_cross_kb", crossKBDupes),
		attribute.Int("evidence.dropped_by_document_quota", capped),
		attribute.Int("evidence.dropped_by_kb_quota", kbCapped),
		attribute.Bool("rerank.applied", rerankApplied),
		attribute.Int("context.token_estimate", tokens),
	)
	return EvidenceSet{
		SchemaVersion:             SchemaEvidenceSet,
		RequestID:                 input.RequestID,
		AuthorizationScopeVersion: scope.ACLVersion,
		Query:                     query,
		Plan:                      plan,
		Items:                     authorized,
		TokenEstimate:             tokens,
		RecallLatencyMS:           time.Since(started).Milliseconds(),
		RerankApplied:             rerankApplied,
		DroppedByAuthorization:    dropped,
		KnowledgeBaseCounts:       kbCounts,
		Coverage:                  coverage,
	}, nil
}

func evidenceKind(sourcePath string) string {
	switch {
	case strings.HasPrefix(sourcePath, "faq:"):
		return EvidenceKindFAQ
	case strings.Contains(sourcePath, "!summary"):
		return EvidenceKindSummary
	case strings.Contains(sourcePath, "!truncated"):
		return EvidenceKindCoverage
	case strings.HasPrefix(sourcePath, "sheet:"):
		return EvidenceKindRow
	default:
		return ""
	}
}

// coverageNotices keeps the answer honest when some sheets are sampled or
// metadata-only. It is scoped by the caller's tenant and bounded to recent
// versions across target knowledge bases in one query.
func (s *Service) coverageNotices(ctx context.Context, scope authz.AuthorizationScope, knowledgeBaseIDs []string) []CoverageNotice {
	if s.db == nil || len(knowledgeBaseIDs) == 0 {
		return nil
	}
	filterClause, filterArgs, denyAll := FolderSQLFilter("d", knowledgeBaseIDs, scope)
	if denyAll {
		return nil
	}
	var versions []models.DocumentVersion
	if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
		query := tenantdb.MustScoped(tx, scope.TenantID).
			Where("knowledge_base_id IN ? AND status = ? AND (storage_mode <> ? OR parse_truncated = ? OR skipped_images > 0 OR skipped_charts > 0 OR skipped_notes > 0)",
				knowledgeBaseIDs, "EVIDENCE_READY", "full", true)
		if filterClause != "" {
			existsSQL := "EXISTS (SELECT 1 FROM documents d WHERE d.id = document_versions.document_id AND d.tenant_id = ? AND d.deleted_at IS NULL AND d.latest_version_id = document_versions.id AND " + filterClause + ")"
			args := append([]any{scope.TenantID}, filterArgs...)
			query = query.Where(existsSQL, args...)
		} else {
			query = query.Where("EXISTS (SELECT 1 FROM documents d WHERE d.id = document_versions.document_id AND d.tenant_id = ? AND d.deleted_at IS NULL AND d.latest_version_id = document_versions.id)", scope.TenantID)
		}
		return query.Order("updated_at DESC").Limit(20).Find(&versions).Error
	}); err != nil {
		return nil
	}
	notices := make([]CoverageNotice, 0, len(versions))
	for _, version := range versions {
		notices = append(notices, CoverageNotice{
			DocumentID: version.DocumentID, StorageMode: version.StorageMode,
			ParseTruncated: version.ParseTruncated, ParsedSheets: version.ParsedSheets,
			TotalSheets: version.TotalSheets, ParsedRows: version.ParsedRows, TotalRows: version.TotalRows,
			SkippedImages: version.SkippedImages, SkippedCharts: version.SkippedCharts, SkippedNotes: version.SkippedNotes,
		})
	}
	return notices
}

type scopedRewriter interface {
	RewriteScoped(ctx context.Context, tenantID, kbID, requestID, actorID, query string, history []HistoryTurn) (string, error)
}

type rerankBudgetGovernance interface {
	CheckBudget(ctx context.Context, tenantID, kbID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
	ReleaseBudgetReservation(ctx context.Context, tenantID, kbID, requestID string)
}

type usageReportingReranker interface {
	RerankWithUsage(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, int, error)
}

// rerank applies the resolved model when the adapter supports per-request model
// selection; otherwise it keeps the adapter's configured behavior.
func (s *Service) rerank(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, error) {
	if model != "" {
		if modelReranker, ok := s.reranker.(ModelReranker); ok {
			return modelReranker.RerankWithModel(ctx, model, query, candidates)
		}
	}
	return s.reranker.Rerank(ctx, query, candidates)
}

func (s *Service) rerankWithUsage(ctx context.Context, model, query string, candidates []Candidate) ([]Candidate, int, error) {
	if usageReranker, ok := s.reranker.(usageReportingReranker); ok {
		return usageReranker.RerankWithUsage(ctx, model, query, candidates)
	}
	reranked, err := s.rerank(ctx, model, query, candidates)
	return reranked, 0, err
}

func estimateRerankTokens(query string, candidates []Candidate) int {
	total := token.Estimate(query)
	for _, candidate := range candidates {
		if candidate.HeadingPath != "" {
			total += token.Estimate(candidate.HeadingPath)
		}
		if candidate.Content != "" {
			total += token.Estimate(candidate.Content)
		}
	}
	if total <= 0 && (strings.TrimSpace(query) != "" || len(candidates) > 0) {
		return 1
	}
	return total
}

func newRerankBudgetRequestID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "rerank:" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("rerank:%d", time.Now().UTC().UnixNano())
}

// fuseFRL keeps the two-channel call shape for callers that do not build a
// plan. It delegates to the default RRF fusion strategy.
func fuseFRL(vectorHits, keywordHits []Hit, rrfK int) []Candidate {
	return RRFusion{}.Fuse(map[string][]Hit{
		ChannelVector:  vectorHits,
		ChannelKeyword: keywordHits,
	}, Params{RRFK: rrfK})
}

func candidateDedupKey(candidate Candidate) string {
	if candidate.FusionKey != "" {
		return candidate.FusionKey
	}
	return candidate.ChunkID
}

func dedupe(candidates []Candidate) []Candidate {
	seen := map[string]bool{}
	result := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		key := candidateDedupKey(candidate)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, candidate)
	}
	return result
}

// aboveRerankThreshold drops candidates the reranker scored below the floor
// (including NaN scores). Candidates without a rerank score are kept: only the
// reranker's own verdict can exclude a candidate, not the absence of one.
func aboveRerankThreshold(candidates []Candidate, threshold float64) []Candidate {
	kept := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.RerankScore != nil && (math.IsNaN(*candidate.RerankScore) || *candidate.RerankScore < threshold) {
			continue
		}
		kept = append(kept, candidate)
	}
	return kept
}

// truncateReranked keeps the highest ranked rerank_top_k candidates. A limit of
// 0 or less means "do not truncate", so the default cannot silently narrow the
// candidate set.
func truncateReranked(candidates []Candidate, limit int) []Candidate {
	if limit <= 0 || len(candidates) <= limit {
		return candidates
	}
	return candidates[:limit]
}

type rerankAnchorIndex struct {
	hasScores    bool
	preExpandKey map[string]bool
	byKey        map[string]float64
	byChunk      map[string]float64
	byParent     map[string]float64
	byDocVersion map[string]float64
	byDocument   map[string]float64
	minScore     float64
}

func captureRerankAnchors(candidates []Candidate) rerankAnchorIndex {
	idx := rerankAnchorIndex{
		preExpandKey: make(map[string]bool, len(candidates)),
		byKey:        make(map[string]float64, len(candidates)),
		byChunk:      make(map[string]float64, len(candidates)),
		byParent:     make(map[string]float64, len(candidates)),
		byDocVersion: make(map[string]float64, len(candidates)),
		byDocument:   make(map[string]float64, len(candidates)),
	}
	setMax := func(m map[string]float64, k string, v float64) {
		if k == "" {
			return
		}
		if prev, ok := m[k]; !ok || v > prev {
			m[k] = v
		}
	}
	for _, candidate := range candidates {
		key := candidateDedupKey(candidate)
		if key != "" {
			idx.preExpandKey[key] = true
		}
		if candidate.RerankScore == nil {
			continue
		}
		score := *candidate.RerankScore
		if math.IsNaN(score) || math.IsInf(score, 0) {
			continue
		}
		if !idx.hasScores || score < idx.minScore {
			idx.minScore = score
		}
		idx.hasScores = true
		setMax(idx.byKey, key, score)
		setMax(idx.byChunk, candidate.ChunkID, score)
		setMax(idx.byParent, candidate.ParentID, score)
		setMax(idx.byDocVersion, candidate.DocumentVersionID, score)
		setMax(idx.byDocument, candidate.DocumentID, score)
	}
	return idx
}

func propagateExpandedRerankScores(expanded []Candidate, anchors rerankAnchorIndex, scoreFactor float64) {
	if !anchors.hasScores {
		return
	}
	for i := range expanded {
		if expanded[i].RerankScore != nil {
			continue
		}
		key := candidateDedupKey(expanded[i])
		if anchors.preExpandKey[key] {
			if orig, ok := anchors.byKey[key]; ok {
				v := orig
				expanded[i].RerankScore = &v
			}
			continue
		}
		var (
			anchor float64
			ok     bool
		)
		switch {
		case expanded[i].ChunkID != "" && hasFloat(anchors.byChunk, expanded[i].ChunkID):
			anchor = anchors.byChunk[expanded[i].ChunkID]
			ok = true
		case expanded[i].ChunkID != "" && hasFloat(anchors.byParent, expanded[i].ChunkID):
			anchor = anchors.byParent[expanded[i].ChunkID]
			ok = true
		case expanded[i].ParentID != "" && hasFloat(anchors.byParent, expanded[i].ParentID):
			anchor = anchors.byParent[expanded[i].ParentID]
			ok = true
		case expanded[i].DocumentVersionID != "" && hasFloat(anchors.byDocVersion, expanded[i].DocumentVersionID):
			anchor = anchors.byDocVersion[expanded[i].DocumentVersionID]
			ok = true
		case expanded[i].DocumentID != "" && hasFloat(anchors.byDocument, expanded[i].DocumentID):
			anchor = anchors.byDocument[expanded[i].DocumentID]
			ok = true
		default:
			anchor = anchors.minScore
			ok = true
		}
		if ok {
			v := discountedRerankScore(anchor, scoreFactor)
			expanded[i].RerankScore = &v
		}
	}
}

func hasFloat(m map[string]float64, key string) bool {
	_, ok := m[key]
	return ok
}

// SortCandidates orders candidates by the single ranking key: a reranker's
// score when it has one, the fused score otherwise. Reranker adapters outside
// this package call it so their output ordering matches the service's, and the
// service re-applies it after expansion instead of letting the final sort undo
// the reranker's decision. Scored candidates always rank above unscored ones
// so negative reranker logits cannot be outranked by RRF-scale fallback scores.
func SortCandidates(candidates []Candidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		leftScored, rightScored := candidates[i].RerankScore != nil, candidates[j].RerankScore != nil
		if leftScored != rightScored {
			return leftScored
		}
		left, right := orderScore(candidates[i]), orderScore(candidates[j])
		leftNaN, rightNaN := math.IsNaN(left), math.IsNaN(right)
		if leftNaN != rightNaN {
			return !leftNaN
		}
		if !leftNaN && left != right {
			return left > right
		}
		if candidates[i].ChunkID != candidates[j].ChunkID {
			return candidates[i].ChunkID < candidates[j].ChunkID
		}
		return candidates[i].FusionKey < candidates[j].FusionKey
	})
}

// applyTokenLimit fills the ranked evidence budget while skipping individual
// oversized chunks so subsequent smaller chunks that still fit within limit
// are not discarded prematurely.
func applyTokenLimit(candidates []Candidate, limit int) ([]Candidate, int) {
	if limit <= 0 {
		return candidates, estimateTokens(candidates)
	}
	used := 0
	kept := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		cost := token.Estimate(candidate.Content) + token.Estimate(candidate.HeadingPath)
		if used+cost > limit && len(kept) > 0 {
			continue
		}
		used += cost
		kept = append(kept, candidate)
	}
	return kept, used
}

// estimateTokens is an approximation: one token per two runes. It is documented
// as approximate so the limit is a safety bound, not an exact model count.
func estimateTokens(candidates []Candidate) int {
	total := 0
	for _, candidate := range candidates {
		total += token.Estimate(candidate.Content) + token.Estimate(candidate.HeadingPath)
	}
	return total
}

// recheckAuthorization filters the evidence set once more. A scope or ACL
// version can change between recall and delivery. Candidates synthesized from
// multiple source chunks (such as derived wiki or relation hits) require every
// backing source chunk to remain readable.
func (s *Service) recheckAuthorization(ctx context.Context, scope authz.AuthorizationScope, candidates []Candidate) ([]Candidate, int, error) {
	if s.authz == nil || len(candidates) == 0 {
		return candidates, 0, nil
	}
	refs := make([]authz.ResourceRef, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	addRef := func(kbID, chunkID string) {
		if chunkID == "" {
			return
		}
		key := kbID + "\x00" + chunkID
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		refs = append(refs, authz.ResourceRef{TenantID: scope.TenantID, KnowledgeBaseID: kbID, ResourceID: chunkID, ResourceType: "chunk"})
	}
	for _, candidate := range candidates {
		addRef(candidate.KnowledgeBaseID, candidate.ChunkID)
		for _, sourceID := range candidate.SourceChunkIDs {
			addRef(candidate.KnowledgeBaseID, sourceID)
		}
	}
	readable, err := s.authz.FilterReadable(ctx, scope, refs)
	if err != nil {
		return nil, 0, err
	}
	allowed := make(map[string]bool, len(readable))
	allowedAnyKB := make(map[string]bool)
	for _, ref := range readable {
		if ref.KnowledgeBaseID != "" {
			allowed[ref.KnowledgeBaseID+"\x00"+ref.ResourceID] = true
		} else {
			allowedAnyKB[ref.ResourceID] = true
		}
	}
	isAllowed := func(kbID, chunkID string) bool {
		if chunkID == "" {
			return false
		}
		if allowed[kbID+"\x00"+chunkID] {
			return true
		}
		return allowedAnyKB[chunkID]
	}
	kept := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if !isAllowed(candidate.KnowledgeBaseID, candidate.ChunkID) {
			continue
		}
		allSourcesAllowed := true
		for _, sourceID := range candidate.SourceChunkIDs {
			if sourceID != "" && !isAllowed(candidate.KnowledgeBaseID, sourceID) {
				allSourcesAllowed = false
				break
			}
		}
		if allSourcesAllowed {
			kept = append(kept, candidate)
		}
	}
	return kept, len(candidates) - len(kept), nil
}

func (s *Service) resolveConfig(ctx context.Context, scope authz.AuthorizationScope, input QueryInput) (IndexingStrategy, Params, error) {
	var targetIDs []string
	if input.KnowledgeBaseID != "" {
		targetIDs = []string{input.KnowledgeBaseID}
	}
	strategy, params, _, err := s.resolveTargetConfig(ctx, scope, input, targetIDs)
	return strategy, params, err
}

func (s *Service) resolveTargetConfig(ctx context.Context, scope authz.AuthorizationScope, input QueryInput, targetIDs []string) (IndexingStrategy, Params, map[string]IndexingStrategy, error) {
	strategy := DefaultIndexingStrategy()
	var (
		knowledgeBaseRaw string
		federatedKB      *ParamsOverride
		strategiesByKB   map[string]IndexingStrategy
	)
	if input.KnowledgeBaseID != "" && s.db != nil {
		var knowledgeBase models.KnowledgeBase
		if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, scope.TenantID).Where("id = ?", input.KnowledgeBaseID).First(&knowledgeBase).Error
		}); err != nil {
			return IndexingStrategy{}, Params{}, nil, fmt.Errorf("load knowledge base retrieval config: %w", err)
		}
		knowledgeBaseRaw = knowledgeBase.RetrievalConfig
		parsed, err := ParseIndexingStrategy(knowledgeBase.IndexingStrategy)
		if err != nil {
			return IndexingStrategy{}, Params{}, nil, err
		}
		strategy = parsed
		strategiesByKB = map[string]IndexingStrategy{knowledgeBase.ID: parsed}
	} else if len(targetIDs) > 1 && s.db != nil {
		var rows []models.KnowledgeBase
		if err := tenantdb.InTx(ctx, s.db, scope.TenantID, func(tx *gorm.DB) error {
			return tenantdb.MustScoped(tx, scope.TenantID).Where("id IN ?", targetIDs).Find(&rows).Error
		}); err != nil {
			return IndexingStrategy{}, Params{}, nil, fmt.Errorf("load federated knowledge base config: %w", err)
		}
		if len(rows) > 0 {
			strategiesByKB = make(map[string]IndexingStrategy, len(rows))
			var (
				aggStrategy IndexingStrategy
				capSeen     = map[string]struct{}{}
				merged      ParamsOverride
				hasOverride bool
			)
			for _, row := range rows {
				parsed, err := ParseIndexingStrategy(row.IndexingStrategy)
				if err != nil {
					return IndexingStrategy{}, Params{}, nil, err
				}
				strategiesByKB[row.ID] = parsed
				aggStrategy.VectorEnabled = aggStrategy.VectorEnabled || parsed.VectorEnabled
				aggStrategy.KeywordEnabled = aggStrategy.KeywordEnabled || parsed.KeywordEnabled
				aggStrategy.WikiEnabled = aggStrategy.WikiEnabled || parsed.WikiEnabled
				aggStrategy.GraphEnabled = aggStrategy.GraphEnabled || parsed.GraphEnabled
				for _, capName := range parsed.RequiredCapabilities {
					trimmed := strings.TrimSpace(capName)
					if trimmed == "" {
						continue
					}
					if _, ok := capSeen[trimmed]; !ok {
						capSeen[trimmed] = struct{}{}
						aggStrategy.RequiredCapabilities = append(aggStrategy.RequiredCapabilities, trimmed)
					}
				}
				override, err := ParseOverride(row.RetrievalConfig)
				if err != nil {
					return IndexingStrategy{}, Params{}, nil, fmt.Errorf("knowledge base %s retrieval config: %w", row.ID, err)
				}
				if mergeFederatedOverride(&merged, override) {
					hasOverride = true
				}
			}
			if len(aggStrategy.RequiredCapabilities) == 0 {
				aggStrategy.RequiredCapabilities = []string{CapabilityEvidence}
			}
			sort.Strings(aggStrategy.RequiredCapabilities)
			strategy = aggStrategy
			if hasOverride {
				federatedKB = &merged
			}
		}
	}
	tenantRaw := ""
	if s.tenantParams != nil {
		raw, err := s.tenantParams.TenantRetrievalOverride(ctx, scope.TenantID)
		if err != nil {
			return IndexingStrategy{}, Params{}, nil, err
		}
		tenantRaw = raw
	}
	if federatedKB != nil {
		resolved := s.defaults
		tenantOverride, err := ParseOverride(tenantRaw)
		if err != nil {
			return IndexingStrategy{}, Params{}, nil, fmt.Errorf("tenant retrieval config: %w", err)
		}
		resolved = tenantOverride.Apply(resolved)
		resolved = federatedKB.Apply(resolved)
		sessionOverride, err := ParseOverride(input.SessionOverride)
		if err != nil {
			return IndexingStrategy{}, Params{}, nil, err
		}
		resolved = sessionOverride.Apply(resolved)
		if err := resolved.Validate(); err != nil {
			return IndexingStrategy{}, Params{}, nil, err
		}
		return strategy, resolved, strategiesByKB, nil
	}
	params, err := ResolveParamsWithTenant(s.defaults, tenantRaw, knowledgeBaseRaw, input.SessionOverride)
	if err != nil {
		return IndexingStrategy{}, Params{}, nil, err
	}
	return strategy, params, strategiesByKB, nil
}

// mergeFederatedOverride combines explicit per-KB retrieval overrides across
// federated targets without dropping a target's recall budget or projection
// settings: count/budget fields take the max, threshold floors take the min,
// and boolean enhancements enable when any target enables them.
func mergeFederatedOverride(dst *ParamsOverride, src ParamsOverride) bool {
	changed := false
	maxInt := func(target **int, val *int) {
		if val == nil {
			return
		}
		changed = true
		if *target == nil || *val > **target {
			v := *val
			*target = &v
		}
	}
	minFloat := func(target **float64, val *float64) {
		if val == nil {
			return
		}
		changed = true
		if *target == nil || *val < **target {
			v := *val
			*target = &v
		}
	}
	maxFloat := func(target **float64, val *float64) {
		if val == nil {
			return
		}
		changed = true
		if *target == nil || *val > **target {
			v := *val
			*target = &v
		}
	}
	orBool := func(target **bool, val *bool) {
		if val == nil {
			return
		}
		changed = true
		if *target == nil || (!**target && *val) {
			v := *val
			*target = &v
		}
	}
	maxInt(&dst.TopK, src.TopK)
	maxInt(&dst.EmbeddingTopK, src.EmbeddingTopK)
	maxInt(&dst.KeywordTopK, src.KeywordTopK)
	minFloat(&dst.VectorThreshold, src.VectorThreshold)
	minFloat(&dst.KeywordThreshold, src.KeywordThreshold)
	orBool(&dst.RerankEnabled, src.RerankEnabled)
	maxInt(&dst.RerankTopK, src.RerankTopK)
	minFloat(&dst.RerankThreshold, src.RerankThreshold)
	maxInt(&dst.VectorEFSearch, src.VectorEFSearch)
	maxInt(&dst.VectorOversample, src.VectorOversample)
	orBool(&dst.VectorIterativeScan, src.VectorIterativeScan)
	maxInt(&dst.ContextTokenLimit, src.ContextTokenLimit)
	maxInt(&dst.AdjacentExpansion, src.AdjacentExpansion)
	maxInt(&dst.MaxAdjacentChunks, src.MaxAdjacentChunks)
	maxInt(&dst.MaxPerDocument, src.MaxPerDocument)
	maxInt(&dst.RRFK, src.RRFK)
	maxFloat(&dst.ExpansionScoreFactor, src.ExpansionScoreFactor)
	return changed
}

func normalizeQuery(query string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(query)), " ")
}

func contains(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func normalizeKnowledgeBaseIDs(values []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil, apperror.Invalidf("knowledgeBaseIds must not contain empty ids")
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
		if len(out) > MaxFederatedKnowledgeBases {
			return nil, apperror.Invalidf("at most %d knowledge bases per federated search", MaxFederatedKnowledgeBases)
		}
	}
	return out, nil
}

const maxRecallTagFilters = 20

func normalizeTagIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
