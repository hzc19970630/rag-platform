package retrieval

import (
	"context"
	"math"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/cjk"
)

// NoopReranker preserves the fused order. It is the default so that enabling
// rerank is an explicit, evaluated decision rather than an implicit dependency
// on a model that may not be configured.
type NoopReranker struct{}

func (NoopReranker) Name() string { return "none" }

func (NoopReranker) Rerank(_ context.Context, _ string, candidates []Candidate) ([]Candidate, error) {
	return candidates, nil
}

// LexicalReranker is a deterministic offline reranker: it scores candidates by
// the fraction of query terms they contain and orders by that score. It exists
// so the rerank capability can be exercised and evaluated without a provider. A
// model-based reranker can replace it behind the same port. The fused score is
// left untouched: callers report it, and only the ordering changes.
type LexicalReranker struct{}

func (LexicalReranker) Name() string { return "lexical-overlap" }

func (LexicalReranker) Rerank(_ context.Context, query string, candidates []Candidate) ([]Candidate, error) {
	terms := rerankTerms(query)
	if len(terms) == 0 {
		return candidates, nil
	}
	scored := make([]Candidate, len(candidates))
	copy(scored, candidates)
	for index := range scored {
		haystack := strings.ToLower(scored[index].Content + " " + scored[index].HeadingPath)
		matches := 0
		for _, term := range terms {
			if strings.Contains(haystack, term) {
				matches++
			}
		}
		// Normalized to 0-1 so rerank_threshold is comparable across adapters.
		value := float64(matches) / float64(len(terms))
		scored[index].RerankScore = &value
		if !contains(scored[index].Channels, ChannelReranked) {
			scored[index].Channels = append(scored[index].Channels, ChannelReranked)
		}
	}
	SortCandidates(scored)
	return scored, nil
}

// orderScore is the single ranking key for a candidate: once a reranker has
// scored it that score decides the order, otherwise the fused score does. Having
// one key means expansion and the final sort cannot silently undo rerank order,
// and it keeps the fused score meaningful for the caller that reports it.
//
// The two scales are not comparable, which is why a reranker must score every
// candidate it is handed: an unscored candidate would otherwise be compared
// against rerank scores on a different scale. Adapters reject an empty result,
// and an unscored survivor of a partial response sorts below every endorsed one.
func orderScore(candidate Candidate) float64 {
	if candidate.RerankScore != nil {
		return *candidate.RerankScore
	}
	return candidate.Score
}

// discountedRerankScore derives an expanded chunk's rerank-scale score from its
// anchor so expanded context stays on the same scale as reranked anchors
// (including zero scores and negative cross-encoder logits), always sorts
// strictly below its own anchor, and preserves anchor-to-anchor ordering.
func discountedRerankScore(anchor, scoreFactor float64) float64 {
	if math.IsNaN(anchor) || math.IsInf(anchor, 0) {
		return anchor
	}
	const minDelta = 1e-4
	factor := scoreFactor
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 || factor >= 1 {
		factor = 0.95
	}
	delta := math.Abs(anchor) * (1.0 - factor)
	if delta < minDelta {
		delta = minDelta
	}
	return anchor - delta
}

var rerankTermPattern = strings.NewReplacer(
	",", " ", ".", " ", "。", " ", "，", " ", "、", " ",
	"！", " ", "？", " ", "!", " ", "?", " ",
	":", " ", "：", " ", ";", " ", "；", " ",
	"(", " ", ")", " ", "（", " ", "）", " ",
	"[", " ", "]", " ", "【", " ", "】", " ",
	"“", " ", "”", " ", "《", " ", "》", " ",
	"\n", " ", "\t", " ",
)

func rerankTerms(query string) []string {
	normalized := rerankTermPattern.Replace(strings.ToLower(query))
	seen := map[string]bool{}
	var terms []string
	add := func(term string) {
		if len([]rune(term)) < 2 || seen[term] {
			return
		}
		seen[term] = true
		terms = append(terms, term)
	}
	for _, token := range strings.Fields(normalized) {
		if !cjk.Contains(token) {
			add(token)
			continue
		}
		for _, segment := range splitRerankScriptRuns(token) {
			if !cjk.Contains(segment) {
				add(segment)
				continue
			}
			for _, bigram := range cjk.Bigrams(segment) {
				add(bigram)
			}
		}
	}
	return terms
}

func splitRerankScriptRuns(value string) []string {
	var runs []string
	var buf strings.Builder
	inCJK := false
	hasRun := false
	for _, r := range value {
		rIsCJK := cjk.Contains(string(r))
		if hasRun && rIsCJK != inCJK {
			runs = append(runs, buf.String())
			buf.Reset()
		}
		inCJK = rIsCJK
		hasRun = true
		buf.WriteRune(r)
	}
	if buf.Len() > 0 {
		runs = append(runs, buf.String())
	}
	return runs
}
