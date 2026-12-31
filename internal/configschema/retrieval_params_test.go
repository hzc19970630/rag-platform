package configschema

import (
	"reflect"
	"testing"
)

func TestDefaultRetrievalParamsMatchesCanonicalValues(t *testing.T) {
	params := DefaultRetrievalParams()
	values := params.ToValues()
	want := DefaultRetrievalValues()

	if len(values) != len(DefaultRetrievalSpecs()) {
		t.Fatalf("ToValues count = %d, want %d", len(values), len(DefaultRetrievalSpecs()))
	}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("DefaultRetrievalParams().ToValues() = %+v, want %+v", values, want)
	}
	if err := ValidateNative(DomainRetrieval, values); err != nil {
		t.Fatalf("DefaultRetrievalParams failed validation: %v", err)
	}
}

func TestRetrievalParamsToValuesMapsAllFields(t *testing.T) {
	custom := RetrievalParams{
		TopK:                 12,
		EmbeddingTopK:        30,
		KeywordTopK:          25,
		VectorThreshold:      0.35,
		KeywordThreshold:     0.15,
		RerankEnabled:        true,
		RerankTopK:           6,
		RerankThreshold:      1.25,
		VectorEFSearch:       128,
		VectorOversample:     4,
		VectorIterativeScan:  false,
		ContextTokenLimit:    4096,
		AdjacentExpansion:    2,
		MaxAdjacentChunks:    5,
		MaxPerDocument:       7,
		RRFK:                 45,
		ExpansionScoreFactor: 0.75,
	}
	want := map[string]any{
		"top_k":                  12,
		"embedding_top_k":        30,
		"keyword_top_k":          25,
		"vector_threshold":       0.35,
		"keyword_threshold":      0.15,
		"rerank_enabled":         true,
		"rerank_top_k":           6,
		"rerank_threshold":       1.25,
		"vector_ef_search":       128,
		"vector_oversample":      4,
		"vector_iterative_scan":  false,
		"context_token_limit":    4096,
		"adjacent_expansion":     2,
		"max_adjacent_chunks":    5,
		"max_per_document":       7,
		"rrf_k":                  45,
		"expansion_score_factor": 0.75,
	}
	got := custom.ToValues()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("custom.ToValues() = %+v, want %+v", got, want)
	}
	if err := ValidateNative(DomainRetrieval, got); err != nil {
		t.Fatalf("custom.ToValues() failed validation: %v", err)
	}
}
