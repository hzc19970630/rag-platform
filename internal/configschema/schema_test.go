package configschema

import (
	"encoding/json"
	"strings"
	"testing"
)

func rawMap(t *testing.T, values map[string]any) map[string]json.RawMessage {
	t.Helper()
	result := map[string]json.RawMessage{}
	for key, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode %s: %v", key, err)
		}
		result[key] = encoded
	}
	return result
}

func TestDefaultsComeFromSchema(t *testing.T) {
	if got := IntDefault("top_k"); got != 8 {
		t.Fatalf("top_k default = %d", got)
	}
	if got := IntDefault("size"); got != 900 {
		t.Fatalf("chunk size default = %d", got)
	}
	if got := BoolDefault("vector_iterative_scan"); !got {
		t.Fatal("vector_iterative_scan should default to true")
	}
	if got := len(StringsDefault("split_markers")); got != 8 {
		t.Fatalf("split marker count = %d", got)
	}
	if got := len(FieldsFor(DomainRetrieval)); got != 17 {
		t.Fatalf("retrieval field count = %d", got)
	}
	if got := len(FieldsFor(DomainChunking)); got != 5 {
		t.Fatalf("chunking field count = %d", got)
	}
	if got := StringDefault("strategy"); got != ChunkStrategyMarkerAwareWindow {
		t.Fatalf("chunking strategy default = %q, want %q", got, ChunkStrategyMarkerAwareWindow)
	}
	strategyField, ok := FieldByKey(DomainChunking, "strategy")
	if !ok || strategyField.Kind != KindString || len(strategyField.Enum) != 3 {
		t.Fatalf("strategy field metadata = %+v, ok=%v", strategyField, ok)
	}
	topK, _ := FieldByKey(DomainRetrieval, "top_k")
	if topK.Impact != ImpactHot || topK.RebuildScope != RebuildNone || topK.Risk != RiskNormal {
		t.Fatalf("top_k impact metadata = %+v", topK)
	}
	size, _ := FieldByKey(DomainChunking, "size")
	if size.Impact != ImpactNextIngest || size.RebuildScope != RebuildRechunk || size.Risk != RiskNormal {
		t.Fatalf("size impact metadata = %+v", size)
	}
}

func TestValidateRetrievalAcceptsPartialTier(t *testing.T) {
	if err := Validate(DomainRetrieval, rawMap(t, map[string]any{"top_k": 12, "rerank_enabled": true})); err != nil {
		t.Fatalf("partial tier rejected: %v", err)
	}
}

func TestValidateRetrievalRejectsUnknownAndOutOfRange(t *testing.T) {
	err := Validate(DomainRetrieval, rawMap(t, map[string]any{"unknown_key": 1}))
	if err == nil || !strings.Contains(err.Error(), "unknown retrieval parameter") {
		t.Fatalf("unknown key error = %v", err)
	}
	err = Validate(DomainRetrieval, rawMap(t, map[string]any{"top_k": 900}))
	if err == nil || !strings.Contains(err.Error(), "top_k must be between 0 and 200, got 900") {
		t.Fatalf("range error = %v", err)
	}
	err = Validate(DomainRetrieval, rawMap(t, map[string]any{"vector_threshold": 1.5}))
	if err == nil || !strings.Contains(err.Error(), "vector_threshold must be between 0 and 1, got 1.5") {
		t.Fatalf("threshold error = %v", err)
	}
	err = Validate(DomainRetrieval, rawMap(t, map[string]any{"adjacent_expansion": -1}))
	if err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("negative error = %v", err)
	}
}

func TestValidateChunkingRejectsRelations(t *testing.T) {
	if err := Validate(DomainChunking, rawMap(t, map[string]any{"size": 100, "overlap": 20})); err != nil {
		t.Fatalf("valid chunking rejected: %v", err)
	}
	err := Validate(DomainChunking, rawMap(t, map[string]any{"size": 100, "overlap": 100}))
	if err == nil || !strings.Contains(err.Error(), "overlap must be smaller than size") {
		t.Fatalf("overlap relation error = %v", err)
	}
	err = Validate(DomainChunking, rawMap(t, map[string]any{"size": 100, "min_size": 150}))
	if err == nil || !strings.Contains(err.Error(), "min_size must be smaller than size") {
		t.Fatalf("min_size relation error = %v", err)
	}
	// Partial overlap/min_size updates without explicit size must validate against default effective size (900).
	if err := Validate(DomainChunking, rawMap(t, map[string]any{"overlap": 200})); err != nil {
		t.Fatalf("valid partial overlap rejected: %v", err)
	}
	for _, badOverlap := range []int{900, 1200} {
		err := Validate(DomainChunking, rawMap(t, map[string]any{"overlap": badOverlap}))
		if err == nil || !strings.Contains(err.Error(), "overlap must be smaller than size") {
			t.Fatalf("partial overlap=%d must be rejected against default size 900, got %v", badOverlap, err)
		}
	}
	if err := Validate(DomainChunking, rawMap(t, map[string]any{"min_size": 900})); err == nil || !strings.Contains(err.Error(), "min_size must be smaller than size") {
		t.Fatalf("partial min_size=900 must be rejected against default size 900, got %v", err)
	}
	for _, validStrategy := range []string{ChunkStrategyMarkerAwareWindow, ChunkStrategyTokenAware, ChunkStrategyHierarchical} {
		if err := Validate(DomainChunking, rawMap(t, map[string]any{"strategy": validStrategy})); err != nil {
			t.Fatalf("strategy %q rejected: %v", validStrategy, err)
		}
	}
	if err := Validate(DomainChunking, rawMap(t, map[string]any{"strategy": "unknown_strategy"})); err == nil || !strings.Contains(err.Error(), "strategy must be one of") {
		t.Fatalf("unknown strategy error = %v", err)
	}
	if err := Validate(DomainChunking, rawMap(t, map[string]any{"strategy": 42})); err == nil || !strings.Contains(err.Error(), "strategy must be a string") {
		t.Fatalf("non-string strategy error = %v", err)
	}
	if defaults := DefaultValuesFor(DomainChunking); defaults["strategy"] != ChunkStrategyMarkerAwareWindow {
		t.Fatalf("DefaultValuesFor(chunking)[strategy] = %v", defaults["strategy"])
	}
}

func TestResolveReportsSourceAndApplyMode(t *testing.T) {
	deployment := NewTier(map[string]any{"top_k": 10, "rrf_k": 60}, map[string]bool{"top_k": true})
	tenant := rawMap(t, map[string]any{"rrf_k": 30})
	knowledgeBase := rawMap(t, map[string]any{"top_k": 4})
	session := rawMap(t, map[string]any{"top_k": 2})

	states := Resolve(DomainRetrieval, deployment, tenant, knowledgeBase, session)
	if states["top_k"].Source != SourceSession || string(states["top_k"].Value) != "2" {
		t.Fatalf("top_k state = %+v", states["top_k"])
	}
	if states["rrf_k"].Source != SourceTenant || string(states["rrf_k"].Value) != "30" {
		t.Fatalf("rrf_k state = %+v", states["rrf_k"])
	}
	if states["keyword_top_k"].Source != SourceDefault {
		t.Fatalf("keyword_top_k state = %+v", states["keyword_top_k"])
	}
	if string(states["keyword_top_k"].Value) != "20" || string(states["keyword_top_k"].Default) != "20" {
		t.Fatalf("keyword_top_k values = %+v", states["keyword_top_k"])
	}
	if states["top_k"].ApplyMode != ApplyNextRetrieval {
		t.Fatalf("apply mode = %q", states["top_k"].ApplyMode)
	}

	chunking := Resolve(DomainChunking, NewTier(map[string]any{"size": 900}, nil), nil, nil, nil)
	if chunking["size"].Source != SourceDeployment {
		t.Fatalf("chunking source = %+v", chunking["size"])
	}
	if chunking["size"].ApplyMode != ApplyNextIngest {
		t.Fatalf("chunking apply mode = %q", chunking["size"].ApplyMode)
	}
}

func TestNewTierRespectsExplicitSet(t *testing.T) {
	tier := NewTier(map[string]any{"top_k": 8, "rrf_k": 60}, map[string]bool{"rrf_k": true})
	if !tier.Explicit["rrf_k"] {
		t.Fatal("rrf_k should be explicit")
	}
	if tier.Explicit["top_k"] {
		t.Fatal("top_k should not be explicit when it equals the default and was not stated")
	}
}

func TestDefaultRetrievalValuesAndSpecsAreCanonical(t *testing.T) {
	specs := DefaultRetrievalSpecs()
	if len(specs) != 17 {
		t.Fatalf("DefaultRetrievalSpecs count = %d, want 17", len(specs))
	}
	values := DefaultRetrievalValues()
	if len(values) != len(specs) {
		t.Fatalf("DefaultRetrievalValues count = %d, want %d", len(values), len(specs))
	}
	if err := ValidateNative(DomainRetrieval, values); err != nil {
		t.Fatalf("canonical retrieval defaults failed validation: %v", err)
	}
	for _, spec := range specs {
		got, ok := values[spec.Key]
		if !ok {
			t.Fatalf("missing default value for key %q", spec.Key)
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal default %q: %v", spec.Key, err)
		}
		if string(encoded) != string(spec.Default) {
			t.Fatalf("default for %q = %s, want %s", spec.Key, string(encoded), string(spec.Default))
		}
	}
	// Returned map must be isolated per caller.
	values["top_k"] = 999
	if DefaultRetrievalValues()["top_k"] != IntDefault("top_k") {
		t.Fatal("mutating DefaultRetrievalValues must not affect subsequent calls")
	}
}
