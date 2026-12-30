package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

func EvidenceSet(view retrieval.EvidenceSet) httpapi.EvidenceSet {
	items := make([]httpapi.EvidenceCandidate, 0, len(view.Items))
	for _, item := range view.Items {
		items = append(items, EvidenceCandidate(item))
	}
	var kbCounts map[string]int
	if len(view.KnowledgeBaseCounts) > 0 {
		kbCounts = make(map[string]int, len(view.KnowledgeBaseCounts))
		for kbID, count := range view.KnowledgeBaseCounts {
			kbCounts[kbID] = count
		}
	}
	return httpapi.EvidenceSet{
		SchemaVersion:             view.SchemaVersion,
		RequestID:                 view.RequestID,
		AuthorizationScopeVersion: view.AuthorizationScopeVersion,
		Query:                     view.Query,
		Plan:                      QueryPlan(view.Plan),
		Items:                     items,
		TokenEstimate:             view.TokenEstimate,
		RecallLatencyMS:           view.RecallLatencyMS,
		RerankApplied:             view.RerankApplied,
		DroppedByAuthorization:    view.DroppedByAuthorization,
		KnowledgeBaseCounts:       kbCounts,
	}
}

func QueryPlan(view retrieval.QueryPlan) httpapi.QueryPlan {
	return httpapi.QueryPlan{
		SchemaVersion:             view.SchemaVersion,
		RequestID:                 view.RequestID,
		TenantID:                  view.TenantID,
		KnowledgeBaseIDs:          cloneStrings(view.KnowledgeBaseIDs),
		AuthorizationScopeVersion: view.AuthorizationScopeVersion,
		Intent:                    view.Intent,
		Mode:                      view.Mode,
		Rewrite:                   view.Rewrite,
		TopK:                      view.TopK,
		VectorEnabled:             view.VectorEnabled,
		KeywordEnabled:            view.KeywordEnabled,
		RerankEnabled:             view.RerankEnabled,
		Channels:                  cloneStrings(view.Channels),
		Fusion:                    view.Fusion,
		RequiredCapabilities:      cloneStrings(view.RequiredCapabilities),
		Params:                    QueryPlanParams(view.Params),
		HistoryTurns:              view.HistoryTurns,
	}
}

func retrievalParamsDTO(params retrieval.Params) httpapi.RetrievalParams {
	return httpapi.RetrievalParams{
		TopK:                 params.TopK,
		EmbeddingTopK:        params.EmbeddingTopK,
		KeywordTopK:          params.KeywordTopK,
		VectorThreshold:      params.VectorThreshold,
		KeywordThreshold:     params.KeywordThreshold,
		RerankEnabled:        params.RerankEnabled,
		RerankTopK:           params.RerankTopK,
		RerankThreshold:      params.RerankThreshold,
		VectorEFSearch:       params.VectorEFSearch,
		VectorOversample:     params.VectorOversample,
		VectorIterativeScan:  params.VectorIterativeScan,
		ContextTokenLimit:    params.ContextTokenLimit,
		AdjacentExpansion:    params.AdjacentExpansion,
		MaxAdjacentChunks:    params.MaxAdjacentChunks,
		MaxPerDocument:       params.MaxPerDocument,
		RRFK:                 params.RRFK,
		ExpansionScoreFactor: params.ExpansionScoreFactor,
	}
}

func retrievalConfigOverrideDTO(override retrieval.ParamsOverride) httpapi.RetrievalConfigOverride {
	return httpapi.RetrievalConfigOverride(override)
}

func QueryPlanParams(view retrieval.Params) httpapi.QueryPlanParams {
	return httpapi.QueryPlanParams(retrievalParamsDTO(view))
}

func EvidenceCandidate(view retrieval.Candidate) httpapi.EvidenceCandidate {
	return httpapi.EvidenceCandidate{
		ChunkID:           view.ChunkID,
		ChunkRevision:     view.ChunkRevision,
		DocumentID:        view.DocumentID,
		DocumentVersionID: view.DocumentVersionID,
		KnowledgeBaseID:   view.KnowledgeBaseID,
		ParentID:          view.ParentID,
		Ordinal:           view.Ordinal,
		Content:           view.Content,
		ContentHash:       view.ContentHash,
		HeadingPath:       view.HeadingPath,
		PageNumber:        view.PageNumber,
		SourcePath:        view.SourcePath,
		Score:             view.Score,
		VectorRank:        view.VectorRank,
		KeywordRank:       view.KeywordRank,
		VectorScore:       view.VectorScore,
		KeywordScore:      view.KeywordScore,
		Channels:          cloneStrings(view.Channels),
		RerankScore:       view.RerankScore,
		EvidenceKind:      view.EvidenceKind,
	}
}
