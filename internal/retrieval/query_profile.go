package retrieval

import (
	"regexp"
	"strings"
)

// QueryProfile characterizes the lexical vs. semantic emphasis of a query so
// hybrid RRF fusion can weight recall channels adaptively.
type QueryProfile string

const (
	QueryProfileBalanced QueryProfile = "balanced"
	QueryProfileExact    QueryProfile = "exact"
	QueryProfileSemantic QueryProfile = "semantic"
)

var (
	// Quoted phrases: "...", “...”, `...`
	exactQuotedPattern = regexp.MustCompile(`"[^"\s][^"]*"|“[^”\s][^”]*”|` + "`[^`\\s][^`]*`")
	// Hyphenated/slashed error codes, ticket IDs, standards, SKUs (e.g. ERR-404, ISO-27001, INC-2025-0914, SM4-GCM-128).
	exactCodeDashPattern = regexp.MustCompile(`\b[A-Za-z]{2,12}[-/][A-Za-z0-9-]*\d[A-Za-z0-9.-]*\b`)
	// Space-separated standards/codes (e.g. GB 11643, GB/T 22239, ISO 27001, RFC 9110, HTTP 503).
	exactStandardSpacePattern = regexp.MustCompile(`(?i)\b(?:GB(?:/T)?|ISO|IEC|RFC|IEEE|ANSI|NIST|HTTP|ERR|ERROR|CODE|SKU|CVE|CWE|INC|SEC|SQLSTATE)\s+\d[\dA-Za-z.-]*\b`)
	// Compact uppercase+digit identifiers (e.g. B31, M14, B7a, SM4, E404) while
	// avoiding fiscal quarter/half labels like Q1-Q4 or H1-H2.
	exactCompactIDPattern = regexp.MustCompile(`\b(?:[A-Z]{1,4}\d{2,}[A-Za-z0-9]*|[A-Z]{2,4}\d[A-Za-z0-9]*|[A-Z]\d[a-z])\b`)
	// Semantic version strings (e.g. v0.17.0, v4.4, v2.1.0-rc1).
	exactVersionPattern = regexp.MustCompile(`(?i)\bv\d+\.\d+(?:\.\d+)?(?:[-+][A-Za-z0-9.-]+)?\b`)
	// Technical identifiers: snake_case, camelCase, and multi-segment kebab-case service names.
	exactSnakeCasePattern = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*_[A-Za-z0-9_]+\b`)
	exactCamelCasePattern = regexp.MustCompile(`\b[a-z][a-z0-9]*[A-Z][A-Za-z0-9]*\b`)
	exactKebabIDPattern   = regexp.MustCompile(`\b[a-z]{2,}(?:-[a-z0-9]+){2,}\b`)
	// URLs, API/Unix paths, Windows paths, and source/config file names.
	exactURLPattern      = regexp.MustCompile(`(?i)https?://\S+`)
	exactPathPattern     = regexp.MustCompile(`(?:^|[\s(\['"])/[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)+|[A-Za-z]:\\[^\s]+`)
	exactFilenamePattern = regexp.MustCompile(`(?i)\b[A-Za-z0-9_-]+\.(?:go|py|ts|tsx|js|jsx|sql|yaml|yml|json|toml|md|csv|txt|sh|conf|ini|xml|proto)\b`)
)

var (
	semanticEnglishCues = []string{
		"how does", "how do", "how can", "how should", "how is", "how are", "how to",
		"explain", "describe", "compare", "comparison", "difference between", "differences between",
		"versus", " vs ", "pros and cons", "trade-off", "tradeoff", "overview", "summarize",
		"summary", "architecture", "concept", "principle", "relationship", "best practice",
		"recommend", "what causes", "benefits of", "risks of", "impact of",
	}
	semanticEnglishPrefixes = []string{
		"why ", "how ",
	}
	semanticCJKCues = []string{
		"为什么", "为何", "如何", "怎么", "原理", "机制", "区别", "差异", "对比", "比较",
		"优缺点", "权衡", "总结", "概览", "梳理", "综述", "架构", "设计思路", "最佳实践",
		"影响", "原因", "含义", "解释", "介绍",
	}
)

// ClassifyQueryProfile inspects a query for lexical/exact-match signals versus
// open-ended conceptual/explanatory signals.
//
// Precedence:
//  1. Exact-match cues (codes/IDs/SKUs, quoted phrases, technical identifiers,
//     URLs/paths, version strings) -> QueryProfileExact.
//  2. Open-ended explanatory/comparative cues without exact identifiers ->
//     QueryProfileSemantic.
//  3. Otherwise -> QueryProfileBalanced.
func ClassifyQueryProfile(query string) QueryProfile {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return QueryProfileBalanced
	}
	if hasExactQueryCue(trimmed) {
		return QueryProfileExact
	}
	if hasSemanticQueryCue(trimmed) {
		return QueryProfileSemantic
	}
	return QueryProfileBalanced
}

func hasExactQueryCue(query string) bool {
	return exactQuotedPattern.MatchString(query) ||
		exactCodeDashPattern.MatchString(query) ||
		exactStandardSpacePattern.MatchString(query) ||
		exactCompactIDPattern.MatchString(query) ||
		exactVersionPattern.MatchString(query) ||
		exactSnakeCasePattern.MatchString(query) ||
		exactCamelCasePattern.MatchString(query) ||
		exactKebabIDPattern.MatchString(query) ||
		exactURLPattern.MatchString(query) ||
		exactPathPattern.MatchString(query) ||
		exactFilenamePattern.MatchString(query)
}

func hasSemanticQueryCue(query string) bool {
	lowered := strings.ToLower(query)
	for _, prefix := range semanticEnglishPrefixes {
		if strings.HasPrefix(lowered, prefix) {
			return true
		}
	}
	for _, cue := range semanticEnglishCues {
		if strings.Contains(lowered, cue) {
			return true
		}
	}
	for _, cue := range semanticCJKCues {
		if strings.Contains(query, cue) {
			return true
		}
	}
	return false
}

// AdaptiveWeights returns per-channel RRF weights calibrated for a QueryProfile.
// Any channel absent from the returned map (e.g. wiki, relation) keeps weight 1.0.
func AdaptiveWeights(profile QueryProfile) map[string]float64 {
	switch profile {
	case QueryProfileExact:
		return map[string]float64{
			ChannelKeyword: 1.35,
			ChannelVector:  0.85,
		}
	case QueryProfileSemantic:
		return map[string]float64{
			ChannelVector:  1.25,
			ChannelKeyword: 0.90,
		}
	default:
		return map[string]float64{
			ChannelKeyword: 1.0,
			ChannelVector:  1.0,
		}
	}
}
