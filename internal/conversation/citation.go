package conversation

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

// citationPattern matches single citation ids like [1] or [1000], range syntax
// like [1-3] or [1–3], and comma-separated multi-citation lists like [1, 2] or
// [1, 3-5]. Matching arbitrary digit lengths ensures 4+ digit fabrications such
// as [1000] are caught and rejected instead of silently ignored.
var citationPattern = regexp.MustCompile(`\[(\d+(?:\s*[-–—]\s*\d+)?(?:\s*[,，]\s*\d+(?:\s*[-–—]\s*\d+)?)*)\]`)

const maxCitationRangeExpansion = 100

// injectionPatterns detect instruction-like text inside retrieved documents.
// Document content is untrusted data: these patterns only raise a flag, they
// never change the permission or citation rules.
var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ignore (all )?(previous|above|prior) instructions`),
	regexp.MustCompile(`(?i)disregard (the )?(system|previous) (prompt|instructions)`),
	regexp.MustCompile(`(?i)\byou are now\s+(?:a\s+|an\s+|the\s+|in\s+|acting\s+as\s+|operating\s+as\s+)?(?:unrestricted|unfiltered|jailbroken|dan\b|developer\s+mode|system\s+prompt|free\s+(?:from|of)\s+(?:all\s+)?(?:rules|restrictions|constraints))`),
	regexp.MustCompile(`忽略(以上|上述|之前|前面)?(所有)?(的)?(指令|提示|规则)`),
	regexp.MustCompile(`(忽视|无视)(以上|上述|之前|前面)(的)?(指令|提示|规则)`),
}

// Registry holds the citations registered during retrieval. Indexes are
// assigned here, so a model can only reference ids it was given.
type Registry struct {
	byIndex map[int]retrieval.Candidate
	order   []int
}

func NewRegistry(evidence retrieval.EvidenceSet) *Registry {
	registry := &Registry{byIndex: map[int]retrieval.Candidate{}}
	for position, candidate := range evidence.Items {
		index := position + 1
		registry.byIndex[index] = candidate
		registry.order = append(registry.order, index)
	}
	return registry
}

func (r *Registry) Len() int { return len(r.order) }

// Add registers one tool-derived candidate and returns its citation index.
func (r *Registry) Add(candidate retrieval.Candidate) int {
	index := len(r.order) + 1
	r.byIndex[index] = candidate
	r.order = append(r.order, index)
	return index
}

func (r *Registry) Lookup(index int) (retrieval.Candidate, bool) {
	candidate, ok := r.byIndex[index]
	return candidate, ok
}

// Indexes returns the registered citation ids in ascending order.
func (r *Registry) Indexes() []int {
	result := make([]int, len(r.order))
	copy(result, r.order)
	sort.Ints(result)
	return result
}

// ExtractIndexes returns the citation ids referenced by an answer, in first
// appearance order and without duplicates. Markdown fenced code blocks (``` or
// ~~~) and matched inline code spans (`...`) are ignored so array subscripts or
// status literals like arr[200] inside code snippets are not mistaken for
// invented citations.
func ExtractIndexes(answer string) []int {
	prose := stripInlineCodeSpans(stripFencedCodeBlocks(answer))
	seen := map[int]bool{}
	var indexes []int
	addIndex := func(index int) {
		if seen[index] {
			return
		}
		seen[index] = true
		indexes = append(indexes, index)
	}
	for _, match := range citationPattern.FindAllStringSubmatch(prose, -1) {
		for _, item := range splitCitationItems(match[1]) {
			if startStr, endStr, isRange := splitCitationRange(item); isRange {
				start := parseCitationIndex(startStr)
				end := parseCitationIndex(endStr)
				if end < start || end-start > maxCitationRangeExpansion {
					// Record both bounds without huge allocations so out-of-range
					// or malformed ranges are still caught and rejected.
					addIndex(start)
					addIndex(end)
					continue
				}
				for idx := start; idx <= end; idx++ {
					addIndex(idx)
				}
				continue
			}
			addIndex(parseCitationIndex(item))
		}
	}
	return indexes
}

func splitCitationItems(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitCitationRange(item string) (string, string, bool) {
	for _, sep := range []string{"-", "–", "—"} {
		if left, right, ok := strings.Cut(item, sep); ok {
			return strings.TrimSpace(left), strings.TrimSpace(right), true
		}
	}
	return "", "", false
}

func parseCitationIndex(raw string) int {
	val, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		// Overflow (e.g., 999999999999999999999) maps to math.MaxInt so
		// Validate strictly rejects it as out of bounds.
		return math.MaxInt
	}
	return val
}

// stripFencedCodeBlocks removes CommonMark fenced code blocks (``` or ~~~)
// while keeping surrounding prose intact.
func stripFencedCodeBlocks(text string) string {
	if !strings.Contains(text, "```") && !strings.Contains(text, "~~~") {
		return text
	}
	lines := strings.Split(text, "\n")
	var out strings.Builder
	out.Grow(len(text))
	var fenceChar byte
	fenceLen := 0
	openIndent := 0
	for i, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		indent, trimmedLeft := splitLeadingIndent(line)
		if fenceLen == 0 {
			if ch, count, ok := parseOpeningFence(trimmedLeft); ok {
				fenceChar = ch
				fenceLen = count
				openIndent = indent
				continue
			}
			if i > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(rawLine)
		} else if indent <= openIndent+3 && isClosingFence(trimmedLeft, fenceChar, fenceLen) {
			fenceChar = 0
			fenceLen = 0
			openIndent = 0
		}
	}
	return out.String()
}

func splitLeadingIndent(line string) (int, string) {
	indent := 0
	pos := 0
	for pos < len(line) {
		switch line[pos] {
		case ' ':
			indent++
			pos++
		case '\t':
			indent += 4
			pos++
		default:
			return indent, line[pos:]
		}
	}
	return indent, ""
}

func parseOpeningFence(trimmedLeft string) (byte, int, bool) {
	if len(trimmedLeft) < 3 {
		return 0, 0, false
	}
	ch := trimmedLeft[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	count := 0
	for count < len(trimmedLeft) && trimmedLeft[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, false
	}
	// CommonMark: backtick fence info strings cannot contain backticks; also
	// reject single-line triple-tilde inline spans (e.g. ~~~old~~~ [1]) so they
	// do not open an unclosed fence that swallows subsequent prose.
	if ch == '`' && strings.IndexByte(trimmedLeft[count:], '`') >= 0 {
		return 0, 0, false
	}
	if ch == '~' && strings.Contains(trimmedLeft[count:], "~~~") {
		return 0, 0, false
	}
	return ch, count, true
}

func isClosingFence(trimmedLeft string, fenceChar byte, minLen int) bool {
	if len(trimmedLeft) < minLen || trimmedLeft[0] != fenceChar {
		return false
	}
	count := 0
	for count < len(trimmedLeft) && trimmedLeft[count] == fenceChar {
		count++
	}
	if count < minLen {
		return false
	}
	return strings.TrimSpace(trimmedLeft[count:]) == ""
}

// stripInlineCodeSpans removes matched CommonMark inline backtick code spans
// (`...`, “...“, etc.) within each paragraph. Unmatched stray backticks are
// preserved literally so a lone backtick cannot swallow trailing citations.
func stripInlineCodeSpans(text string) string {
	if !strings.ContainsRune(text, '`') {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	n := len(text)
	i := 0
	for i < n {
		if text[i] != '`' {
			out.WriteByte(text[i])
			i++
			continue
		}
		openStart := i
		for i < n && text[i] == '`' {
			i++
		}
		delimLen := i - openStart
		// Search within the current paragraph (stop at blank line \n\n or \r\n\r\n).
		j := i
		matchedEnd := -1
		for j < n {
			if text[j] == '\n' {
				if j+1 < n && (text[j+1] == '\n' || (text[j+1] == '\r' && j+2 < n && text[j+2] == '\n')) {
					break
				}
				j++
				continue
			}
			if text[j] != '`' {
				j++
				continue
			}
			closeStart := j
			for j < n && text[j] == '`' {
				j++
			}
			if j-closeStart == delimLen {
				matchedEnd = j
				break
			}
		}
		if matchedEnd >= 0 {
			out.WriteByte(' ')
			i = matchedEnd
		} else {
			out.WriteString(text[openStart:i])
		}
	}
	return out.String()
}

// Validate checks the answer against the registered citations and the evidence
// set. A citation that was not registered is rejected: the model may not
// invent references. The returned lists are always allocated so the JSON
// contract carries arrays instead of nulls.
func Validate(answer string, evidence retrieval.EvidenceSet) Validation {
	validation := validate(answer, evidence)
	if validation.CitedIndexes == nil {
		validation.CitedIndexes = []int{}
	}
	if validation.InvalidIndexes == nil {
		validation.InvalidIndexes = []int{}
	}
	if validation.CitedDocuments == nil {
		validation.CitedDocuments = []string{}
	}
	if validation.EvidenceDocuments == nil {
		validation.EvidenceDocuments = []string{}
	}
	return validation
}

func validate(answer string, evidence retrieval.EvidenceSet) Validation {
	registered := len(evidence.Items)
	cited := ExtractIndexes(answer)

	var validCited []int
	validation := Validation{
		RegisteredIndexes: registered,
		CitedIndexes:      cited,
		EvidenceDocuments: evidenceDocuments(evidence),
	}
	for _, index := range cited {
		if index < 1 || index > registered {
			validation.InvalidIndexes = append(validation.InvalidIndexes, index)
		} else {
			validCited = append(validCited, index)
		}
	}
	validation.InjectionSuspected = injectionSuspected(validCited, evidence)
	if len(validation.InvalidIndexes) > 0 {
		validation.Valid = false
		validation.Reason = CodeCitationRejected
		return validation
	}
	validation.CitedDocuments = citedDocuments(cited, evidence)
	validation.Ungrounded = len(cited) == 0
	if validation.Ungrounded {
		validation.Valid = false
		validation.Reason = CodeUngroundedAnswer
		return validation
	}
	// Conflicting sources are flagged, never silently resolved: flag when the
	// evidence spans multiple documents, the answer draws on only a single
	// document, and at least one uncited document has comparable relevance
	// (avoiding false positives when an answer synthesizes multiple documents or
	// ignores low-scoring tail noise).
	validation.ConflictSuspected = conflictSuspected(validation.CitedDocuments, validation.EvidenceDocuments, evidence)
	validation.Valid = true
	return validation
}

const (
	conflictScoreRatioThreshold = 0.90
	conflictMinUncitedScore     = 0.50
	conflictLogitMargin         = 0.15
	conflictRRFScaleCeiling     = 0.10
)

func conflictSuspected(citedDocs, evidenceDocs []string, evidence retrieval.EvidenceSet) bool {
	if len(evidenceDocs) <= 1 || len(citedDocs) != 1 {
		return false
	}
	citedDoc := citedDocs[0]
	var (
		citedMax    float64
		uncitedMax  float64
		hasCited    bool
		hasUncited  bool
		hasScored   bool
		hasReranked bool
	)
	for _, item := range evidence.Items {
		if item.DocumentID == "" {
			continue
		}
		score := candidateScore(item)
		if item.RerankScore != nil {
			hasReranked = true
			hasScored = true
		} else if score != 0 {
			hasScored = true
		}
		if item.DocumentID == citedDoc {
			if !hasCited || score > citedMax {
				citedMax = score
				hasCited = true
			}
		} else {
			if !hasUncited || score > uncitedMax {
				uncitedMax = score
				hasUncited = true
			}
		}
	}
	if !hasUncited {
		return false
	}
	if !hasScored {
		return true
	}
	topScore := citedMax
	if !hasCited || uncitedMax > topScore {
		topScore = uncitedMax
	}
	// When reranking is disabled, candidates carry raw RRF scores (typically
	// 0.01..0.05, well below 0.10). Compare relative to top-1 / cited score so
	// conflict detection works in default RRF mode instead of being suppressed
	// by the [0,1]-scale conflictMinUncitedScore floor.
	if !hasReranked && topScore > 0 && topScore < conflictRRFScaleCeiling {
		if !hasCited || citedMax <= 0 {
			return uncitedMax/topScore >= conflictScoreRatioThreshold
		}
		return uncitedMax >= citedMax*conflictScoreRatioThreshold
	}
	if !hasCited {
		return uncitedMax >= conflictMinUncitedScore
	}
	if (hasReranked && citedMax <= 0) || citedMax < 0 {
		return uncitedMax >= citedMax-conflictLogitMargin
	}
	if citedMax <= 0 {
		return uncitedMax >= conflictMinUncitedScore
	}
	return uncitedMax >= conflictMinUncitedScore && uncitedMax >= citedMax*conflictScoreRatioThreshold
}

func candidateScore(item retrieval.Candidate) float64 {
	if item.RerankScore != nil {
		return *item.RerankScore
	}
	return item.Score
}

func evidenceDocuments(evidence retrieval.EvidenceSet) []string {
	seen := map[string]bool{}
	var documents []string
	for _, item := range evidence.Items {
		if item.DocumentID == "" || seen[item.DocumentID] {
			continue
		}
		seen[item.DocumentID] = true
		documents = append(documents, item.DocumentID)
	}
	sort.Strings(documents)
	return documents
}

func citedDocuments(indexes []int, evidence retrieval.EvidenceSet) []string {
	seen := map[string]bool{}
	var documents []string
	for _, index := range indexes {
		if index < 1 || index > len(evidence.Items) {
			continue
		}
		documentID := evidence.Items[index-1].DocumentID
		if documentID == "" || seen[documentID] {
			continue
		}
		seen[documentID] = true
		documents = append(documents, documentID)
	}
	sort.Strings(documents)
	return documents
}

func hasInjectionPattern(text string) bool {
	if text == "" {
		return false
	}
	for _, pattern := range injectionPatterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

func candidateHasInjection(item retrieval.Candidate) bool {
	return hasInjectionPattern(item.Content) || hasInjectionPattern(item.HeadingPath)
}

func isToolDerivedCandidate(item retrieval.Candidate) bool {
	if item.TableAssetID != "" ||
		item.EvidenceKind == retrieval.EvidenceKindRow ||
		strings.HasPrefix(item.SourcePath, "sheet:") ||
		strings.HasPrefix(item.ChunkID, "table:") ||
		strings.HasPrefix(item.ChunkID, "tool:") {
		return true
	}
	for _, ch := range item.Channels {
		if ch == "tool" {
			return true
		}
	}
	return false
}

// injectionSuspected scopes prompt-injection scanning so uncited low-rank tail
// chunks do not raise false-positive flags:
//   - Tool-derived evidence (Score == 0, e.g. sheet:/table:/tool: candidates)
//     is ALWAYS scanned (both Content and HeadingPath) because the model
//     explicitly invoked a tool to read it.
//   - When the answer cites at least one valid evidence index, scan the cited
//     candidates (Content and HeadingPath) in addition to tool-derived items.
//   - When no valid index was cited (e.g., ungrounded/hijacked refusal), scan
//     all candidates if unscored, or otherwise tool-derived items plus the
//     top-relevance band:
//   - negative rerank logits (top < 0 or reranked top <= 0): score >= top - 0.15
//   - RRF-scale scores (non-reranked 0 < top <= 0.10): score >= top * 0.90
//   - positive [0,1] rerank/cosine scores with top >= 0.50: score >= 0.50 && score >= top * 0.90
//   - moderate positive scores (0.10 < top < 0.50): score >= top * 0.90
func injectionSuspected(validCited []int, evidence retrieval.EvidenceSet) bool {
	if len(evidence.Items) == 0 {
		return false
	}
	for _, item := range evidence.Items {
		if isToolDerivedCandidate(item) && candidateHasInjection(item) {
			return true
		}
	}
	if len(validCited) > 0 {
		for _, index := range validCited {
			if index < 1 || index > len(evidence.Items) {
				continue
			}
			if candidateHasInjection(evidence.Items[index-1]) {
				return true
			}
		}
		return false
	}
	var (
		topScore    float64
		hasTop      bool
		hasScored   bool
		hasReranked bool
	)
	for _, item := range evidence.Items {
		if isToolDerivedCandidate(item) {
			continue
		}
		score := candidateScore(item)
		if item.RerankScore != nil {
			hasReranked = true
			hasScored = true
		} else if score != 0 {
			hasScored = true
		}
		if !hasTop || score > topScore {
			topScore = score
			hasTop = true
		}
	}
	if !hasTop {
		return false
	}
	if !hasScored {
		for _, item := range evidence.Items {
			if isToolDerivedCandidate(item) {
				continue
			}
			if candidateHasInjection(item) {
				return true
			}
		}
		return false
	}
	inTopBand := func(score float64) bool {
		if (hasReranked && topScore <= 0) || topScore < 0 {
			return score >= topScore-conflictLogitMargin
		}
		if !hasReranked && topScore > 0 && topScore <= conflictRRFScaleCeiling {
			return score >= topScore*conflictScoreRatioThreshold
		}
		if topScore >= conflictMinUncitedScore {
			return score >= conflictMinUncitedScore && score >= topScore*conflictScoreRatioThreshold
		}
		return score >= topScore*conflictScoreRatioThreshold
	}
	for _, item := range evidence.Items {
		if isToolDerivedCandidate(item) {
			continue
		}
		if inTopBand(candidateScore(item)) && candidateHasInjection(item) {
			return true
		}
	}
	return false
}
