package configschema

// RetrievalParams is the canonical 17-field retrieval parameter layout shared
// between the global YAML configuration (internal/config) and the retrieval
// domain (internal/retrieval). Keeping the field order and types identical
// allows zero-copy type conversions without creating a config -> domain edge.
type RetrievalParams struct {
	TopK                 int
	EmbeddingTopK        int
	KeywordTopK          int
	VectorThreshold      float64
	KeywordThreshold     float64
	RerankEnabled        bool
	RerankTopK           int
	RerankThreshold      float64
	VectorEFSearch       int
	VectorOversample     int
	VectorIterativeScan  bool
	ContextTokenLimit    int
	AdjacentExpansion    int
	MaxAdjacentChunks    int
	MaxPerDocument       int
	RRFK                 int
	ExpansionScoreFactor float64
}

// DefaultRetrievalParams returns the canonical retrieval parameter defaults
// declared in this package so config and retrieval share one source of truth.
func DefaultRetrievalParams() RetrievalParams {
	return RetrievalParams{
		TopK:                 IntDefault("top_k"),
		EmbeddingTopK:        IntDefault("embedding_top_k"),
		KeywordTopK:          IntDefault("keyword_top_k"),
		VectorThreshold:      FloatDefault("vector_threshold"),
		KeywordThreshold:     FloatDefault("keyword_threshold"),
		RerankEnabled:        BoolDefault("rerank_enabled"),
		RerankTopK:           IntDefault("rerank_top_k"),
		RerankThreshold:      FloatDefault("rerank_threshold"),
		VectorEFSearch:       IntDefault("vector_ef_search"),
		VectorOversample:     IntDefault("vector_oversample"),
		VectorIterativeScan:  BoolDefault("vector_iterative_scan"),
		ContextTokenLimit:    IntDefault("context_token_limit"),
		AdjacentExpansion:    IntDefault("adjacent_expansion"),
		MaxAdjacentChunks:    IntDefault("max_adjacent_chunks"),
		MaxPerDocument:       IntDefault("max_per_document"),
		RRFK:                 IntDefault("rrf_k"),
		ExpansionScoreFactor: FloatDefault("expansion_score_factor"),
	}
}

// ToValues returns the parameter set keyed by canonical configschema names.
func (p RetrievalParams) ToValues() map[string]any {
	return map[string]any{
		"top_k":                  p.TopK,
		"embedding_top_k":        p.EmbeddingTopK,
		"keyword_top_k":          p.KeywordTopK,
		"vector_threshold":       p.VectorThreshold,
		"keyword_threshold":      p.KeywordThreshold,
		"rerank_enabled":         p.RerankEnabled,
		"rerank_top_k":           p.RerankTopK,
		"rerank_threshold":       p.RerankThreshold,
		"vector_ef_search":       p.VectorEFSearch,
		"vector_oversample":      p.VectorOversample,
		"vector_iterative_scan":  p.VectorIterativeScan,
		"context_token_limit":    p.ContextTokenLimit,
		"adjacent_expansion":     p.AdjacentExpansion,
		"max_adjacent_chunks":    p.MaxAdjacentChunks,
		"max_per_document":       p.MaxPerDocument,
		"rrf_k":                  p.RRFK,
		"expansion_score_factor": p.ExpansionScoreFactor,
	}
}
