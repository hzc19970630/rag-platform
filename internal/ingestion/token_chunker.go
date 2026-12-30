package ingestion

import (
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	StrategyMarkerAwareWindow = "marker_aware_window"
	StrategyTokenAware        = "token_aware"
	StrategyHierarchical      = "hierarchical"

	defaultTargetTokens        = 450
	defaultMaxBreadcrumbTokens = 32
)

var defaultTokenChunkMarkers = []string{
	"\n\n",
	"\n",
	"。",
	"！",
	"？",
	". ",
	"! ",
	"? ",
	"；",
	"; ",
}

// EstimateTokens estimates model token count for mixed CJK, Latin, numeric,
// and code text without external tokenizer dependencies.
//
// Calibration (consistent and monotonically non-decreasing):
//   - CJK ideographs / Kana / Hangul: ~1.5 tokens per rune
//   - Latin/identifier words: ~1.3 tokens per word (scaling up for long identifiers > 12 runes)
//   - Contiguous digit runs: ~1 token per 3 digits (minimum 1)
//   - Punctuation / code symbols: ~0.5 tokens per symbol
func EstimateTokens(text string) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	var (
		total        float64
		latinRunes   int
		digitRunes   int
		pendingSpace bool
	)
	flushLatin := func() {
		if latinRunes == 0 {
			return
		}
		if latinRunes > 12 {
			total += math.Max(1.3, float64(latinRunes)/4.0)
		} else {
			total += 1.3
		}
		latinRunes = 0
	}
	flushDigits := func() {
		if digitRunes == 0 {
			return
		}
		total += float64((digitRunes + 2) / 3)
		digitRunes = 0
	}

	for _, r := range text {
		switch {
		case isCJKTokenRune(r):
			flushLatin()
			flushDigits()
			pendingSpace = false
			total += 1.5
		case unicode.IsLetter(r):
			flushDigits()
			pendingSpace = false
			latinRunes++
		case unicode.IsDigit(r):
			flushLatin()
			pendingSpace = false
			digitRunes++
		case unicode.IsSpace(r):
			flushLatin()
			flushDigits()
			if r == '\n' && !pendingSpace {
				total += 0.25
				pendingSpace = true
			}
		default:
			flushLatin()
			flushDigits()
			pendingSpace = false
			total += 0.5
		}
	}
	flushLatin()
	flushDigits()

	estimated := int(math.Ceil(total))
	if estimated < 1 {
		return 1
	}
	return estimated
}

func isCJKTokenRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || // CJK Unified Ideographs
		(r >= 0x3400 && r <= 0x4DBF) || // CJK Extension A
		(r >= 0xF900 && r <= 0xFAFF) || // CJK Compatibility Ideographs
		(r >= 0x3040 && r <= 0x30FF) || // Hiragana & Katakana
		(r >= 0xAC00 && r <= 0xD7AF) || // Hangul Syllables
		(r >= 0x20000 && r <= 0x2A6DF) // CJK Extension B
}

// TokenAwareChunkerOptions configures structure- and token-aware hierarchical
// chunking. Either explicit token budgets (TargetTokens/OverlapTokens/MinTokens)
// or legacy rune-based policy fields (ChunkSize/OverlapRunes/MinRunes) may be
// supplied; when TargetTokens is unset, it is derived from ChunkSize.
type TokenAwareChunkerOptions struct {
	TargetTokens             int
	OverlapTokens            int
	MinTokens                int
	ChunkSize                int
	OverlapRunes             int
	MinRunes                 int
	Markers                  []string
	Strategy                 string
	DisableHeadingBreadcrumb bool
	MaxBreadcrumbTokens      int
}

// TokenAwareChunker implements Chunker, BlockChunker, TokenBudgetChunker,
// SizedChunker, and TableSplitter. It preserves fenced code blocks intact,
// splits oversized code blocks cleanly on line boundaries with fence context,
// and prepends compact heading breadcrumbs to split child chunks so dense
// embeddings retain hierarchical section context.
type TokenAwareChunker struct {
	targetTokens             int
	overlapTokens            int
	minTokens                int
	chunkSize                int
	markers                  []string
	strategy                 string
	disableHeadingBreadcrumb bool
	maxBreadcrumbTokens      int
}

func NewTokenAwareChunker(opts TokenAwareChunkerOptions) TokenAwareChunker {
	targetTokens := opts.TargetTokens
	chunkSize := opts.ChunkSize
	if targetTokens <= 0 {
		if chunkSize > 0 {
			targetTokens = max(8, chunkSize/2)
		} else {
			targetTokens = defaultTargetTokens
		}
	}
	if chunkSize <= 0 {
		chunkSize = targetTokens * 2
	}

	overlapTokens := opts.OverlapTokens
	if overlapTokens == 0 && opts.OverlapRunes > 0 {
		overlapTokens = opts.OverlapRunes / 2
	}
	if overlapTokens < 0 || overlapTokens >= targetTokens {
		overlapTokens = 0
	}

	minTokens := opts.MinTokens
	if minTokens == 0 && opts.MinRunes > 0 {
		minTokens = opts.MinRunes / 2
	}
	if minTokens < 0 || minTokens >= targetTokens {
		minTokens = 0
	}

	markers := make([]string, 0, len(opts.Markers))
	for _, m := range opts.Markers {
		if m != "" {
			markers = append(markers, m)
		}
	}
	if len(markers) == 0 {
		markers = append([]string(nil), defaultTokenChunkMarkers...)
	}

	strategy := StrategyTokenAware
	if strings.EqualFold(strings.TrimSpace(opts.Strategy), StrategyHierarchical) {
		strategy = StrategyHierarchical
	}

	maxBreadcrumb := opts.MaxBreadcrumbTokens
	if maxBreadcrumb <= 0 {
		maxBreadcrumb = defaultMaxBreadcrumbTokens
	}

	return TokenAwareChunker{
		targetTokens:             targetTokens,
		overlapTokens:            overlapTokens,
		minTokens:                minTokens,
		chunkSize:                chunkSize,
		markers:                  markers,
		strategy:                 strategy,
		disableHeadingBreadcrumb: opts.DisableHeadingBreadcrumb,
		maxBreadcrumbTokens:      maxBreadcrumb,
	}
}

// Strategy identifies the active chunking policy ("token_aware" or "hierarchical").
func (c TokenAwareChunker) Strategy() string { return c.strategy }

// TargetTokens reports the configured per-chunk token budget.
func (c TokenAwareChunker) TargetTokens() int { return c.targetTokens }

// ChunkSize reports the corresponding rune-scale budget for SizedChunker callers.
func (c TokenAwareChunker) ChunkSize() int { return c.chunkSize }

// SplitTable keeps table windows intact with their header line preserved.
func (c TokenAwareChunker) SplitTable(text string) []string {
	lines := cleanTableLines(text)
	if len(lines) == 0 {
		return nil
	}
	return []string{strings.Join(lines, "\n")}
}

// Split splits raw text into structure- and token-aware chunks while keeping
// fenced code blocks intact whenever possible.
func (c TokenAwareChunker) Split(block string) []string {
	normalized := normalizeNewlines(block)
	if strings.TrimSpace(normalized) == "" {
		return nil
	}
	return c.splitDocumentText(normalized, c.targetTokens)
}

// SplitBlock splits a normalized DocumentBlock using its structural metadata:
//   - Kind == "code" blocks stay intact unless exceeding TargetTokens, in which
//     case they split on line boundaries with preserved/reconstructed fences.
//   - Fenced code blocks embedded in prose are preserved intact.
//   - When a long section spans multiple child chunks, a compact HeadingPath
//     breadcrumb is prepended to each child chunk that does not already carry it.
func (c TokenAwareChunker) SplitBlock(block DocumentBlock) []string {
	normalized := normalizeNewlines(block.Text)
	if strings.TrimSpace(normalized) == "" {
		return nil
	}

	// Fast path: block fits cleanly within the token budget as a single chunk.
	if EstimateTokens(normalized) <= c.targetTokens {
		if block.Kind == "code" {
			return []string{trimOuterBlankLines(normalized)}
		}
		return []string{strings.TrimSpace(normalized)}
	}

	breadcrumb := ""
	breadcrumbHeader := ""
	effectiveBudget := c.targetTokens
	if !c.disableHeadingBreadcrumb {
		breadcrumb = compactHeadingBreadcrumb(block.HeadingPath, c.maxBreadcrumbTokens)
		if breadcrumb != "" {
			breadcrumbHeader = "## " + breadcrumb
			headerCost := EstimateTokens(breadcrumbHeader) + 1
			if headerCost < c.targetTokens/2 {
				effectiveBudget = max(8, c.targetTokens-headerCost)
			}
		}
	}

	var parts []string
	if block.Kind == "code" {
		parts = c.splitCodeBlock(normalized, effectiveBudget)
	} else {
		parts = c.splitDocumentText(normalized, effectiveBudget)
	}
	if len(parts) <= 1 || breadcrumb == "" {
		return parts
	}

	for i, part := range parts {
		if !hasHeadingBreadcrumb(part, breadcrumb) {
			parts[i] = breadcrumbHeader + "\n" + part
		}
	}
	return parts
}

type textSegment struct {
	isCode     bool
	text       string
	openFence  string
	closeFence string
	bodyLines  []string
}

func (c TokenAwareChunker) splitDocumentText(text string, budget int) []string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if EstimateTokens(trimmed) <= budget {
		return []string{trimmed}
	}

	segments := parseStructuralSegments(trimmed)
	chunks := make([]string, 0, len(segments)+1)
	var current string
	var lastFromOversizedCode bool

	flush := func() {
		if strings.TrimSpace(current) != "" {
			chunks = append(chunks, strings.TrimSpace(current))
			lastFromOversizedCode = false
		}
		current = ""
	}

	for _, seg := range segments {
		if seg.isCode {
			codeText := trimOuterBlankLines(seg.text)
			if codeText == "" {
				continue
			}
			if EstimateTokens(codeText) <= budget {
				if current != "" && EstimateTokens(current+"\n\n"+codeText) <= budget {
					current += "\n\n" + codeText
				} else {
					flush()
					current = codeText
				}
				continue
			}
			flush()
			splitCodes := c.splitFencedSegment(seg, budget)
			for _, part := range splitCodes {
				if strings.TrimSpace(part) != "" {
					chunks = append(chunks, part)
					lastFromOversizedCode = true
				}
			}
			continue
		}

		// Prose segment: split into paragraphs first so natural boundaries win.
		paragraphs := splitParagraphs(seg.text)
		for _, para := range paragraphs {
			para = strings.TrimSpace(para)
			if para == "" {
				continue
			}
			if EstimateTokens(para) <= budget {
				if current != "" && EstimateTokens(current+"\n\n"+para) <= budget {
					current += "\n\n" + para
				} else {
					flush()
					current = para
				}
				continue
			}
			flush()
			subParts := c.splitProseByTokens(para, budget)
			for _, part := range subParts {
				part = strings.TrimSpace(part)
				if part != "" {
					chunks = append(chunks, part)
					lastFromOversizedCode = false
				}
			}
		}
	}
	if current != "" {
		chunks = append(chunks, strings.TrimSpace(current))
	}

	if c.minTokens > 0 && len(chunks) > 1 && !lastFromOversizedCode {
		last := len(chunks) - 1
		if EstimateTokens(chunks[last]) < c.minTokens && !containsCodeFence(chunks[last]) {
			chunks[last-1] = chunks[last-1] + "\n\n" + chunks[last]
			chunks = chunks[:last]
		}
	}
	return chunks
}

func (c TokenAwareChunker) splitCodeBlock(text string, budget int) []string {
	trimmed := trimOuterBlankLines(text)
	if trimmed == "" {
		return nil
	}
	if EstimateTokens(trimmed) <= budget {
		return []string{trimmed}
	}
	// If already fenced, reuse its exact opening/closing fences (e.g. ```go / ```).
	segments := parseStructuralSegments(trimmed)
	if len(segments) == 1 && segments[0].isCode {
		return c.splitFencedSegment(segments[0], budget)
	}
	// Raw Kind=="code" block without fences: wrap split pieces with ``` fence
	// context on clean line boundaries.
	lines := strings.Split(trimmed, "\n")
	seg := textSegment{
		isCode:     true,
		text:       trimmed,
		openFence:  "```",
		closeFence: "```",
		bodyLines:  lines,
	}
	return c.splitFencedSegment(seg, budget)
}

func (c TokenAwareChunker) splitFencedSegment(seg textSegment, budget int) []string {
	openFence := seg.openFence
	closeFence := seg.closeFence
	if openFence == "" {
		openFence = "```"
	}
	if closeFence == "" {
		closeFence = "```"
	}
	wrap := func(lines []string) string {
		if len(lines) == 0 {
			return openFence + "\n" + closeFence
		}
		return openFence + "\n" + strings.Join(lines, "\n") + "\n" + closeFence
	}

	fenceCost := EstimateTokens(openFence) + EstimateTokens(closeFence) + 1
	bodyBudget := max(4, budget-fenceCost)

	if len(seg.bodyLines) == 0 {
		return []string{wrap(nil)}
	}

	var (
		out     []string
		current []string
	)
	flush := func() {
		if len(current) > 0 {
			out = append(out, wrap(current))
			current = nil
		}
	}

	for _, line := range seg.bodyLines {
		if EstimateTokens(line) > bodyBudget {
			flush()
			// Degenerate minified single line: split cleanly by token window.
			for _, piece := range c.splitLongLineByTokens(line, bodyBudget) {
				out = append(out, wrap([]string{piece}))
			}
			continue
		}
		candidate := append(current, line)
		if len(current) > 0 && EstimateTokens(strings.Join(candidate, "\n")) > bodyBudget {
			flush()
			current = []string{line}
			continue
		}
		current = candidate
	}
	flush()
	return out
}

func (c TokenAwareChunker) splitLongLineByTokens(line string, budget int) []string {
	runes := []rune(line)
	if len(runes) == 0 {
		return nil
	}
	var out []string
	start := 0
	for start < len(runes) {
		end := maxFittingRuneEnd(runes, start, budget)
		if end <= start {
			end = start + 1
		}
		if end < len(runes) {
			if ws := lastSpaceInRange(runes, start, end); ws > start+(end-start)/3 {
				end = ws
			}
		}
		piece := strings.TrimRight(string(runes[start:end]), " \t")
		if piece != "" {
			out = append(out, piece)
		}
		next := end
		for next < len(runes) && (runes[next] == ' ' || runes[next] == '\t') {
			next++
		}
		if next <= start {
			next = start + 1
		}
		start = next
	}
	return out
}

func (c TokenAwareChunker) splitProseByTokens(text string, budget int) []string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return nil
	}
	if EstimateTokens(string(runes)) <= budget {
		return []string{string(runes)}
	}

	var result []string
	start := 0
	for start < len(runes) {
		for start < len(runes) && unicode.IsSpace(runes[start]) {
			start++
		}
		if start >= len(runes) {
			break
		}
		maxEnd := maxFittingRuneEnd(runes, start, budget)
		if maxEnd >= len(runes) {
			tail := strings.TrimSpace(string(runes[start:]))
			if tail != "" {
				result = append(result, tail)
			}
			break
		}
		if maxEnd <= start {
			maxEnd = start + 1
		}

		boundary := c.findMarkerBoundary(runes, start, maxEnd)
		if boundary > start {
			chunk := strings.TrimSpace(string(runes[start:boundary]))
			if chunk != "" {
				result = append(result, chunk)
			}
			start = boundary
			continue
		}

		cut := maxEnd
		// Avoid splitting mid-ASCII-word when a whitespace boundary sits in the
		// upper portion of the window.
		if cut < len(runes) && isASCIIWordRune(runes[cut-1]) && isASCIIWordRune(runes[cut]) {
			if ws := lastSpaceInRange(runes, start, cut); ws > start+(cut-start)/2 {
				cut = ws
			}
		}
		chunk := strings.TrimSpace(string(runes[start:cut]))
		if chunk != "" {
			result = append(result, chunk)
		}

		nextStart := cut
		if c.overlapTokens > 0 {
			overlapped := stepBackByTokens(runes, start, cut, c.overlapTokens)
			if overlapped > start && overlapped < cut {
				nextStart = overlapped
			}
		}
		if nextStart <= start {
			nextStart = cut
		}
		start = nextStart
	}

	if c.minTokens > 0 && len(result) > 1 {
		last := len(result) - 1
		if EstimateTokens(result[last]) < c.minTokens {
			result[last-1] = result[last-1] + " " + result[last]
			result = result[:last]
		}
	}
	return result
}

func (c TokenAwareChunker) findMarkerBoundary(runes []rune, start, limit int) int {
	window := string(runes[start:limit])
	best := 0
	for _, marker := range c.markers {
		markerRunes := utf8.RuneCountInString(marker)
		if markerRunes == 0 || markerRunes >= limit-start {
			continue
		}
		idx := strings.LastIndex(window, marker)
		if idx <= 0 {
			continue
		}
		pos := utf8.RuneCountInString(window[:idx]) + markerRunes
		if pos > best {
			best = pos
		}
	}
	if best == 0 {
		return start
	}
	return start + best
}

// maxFittingRuneEnd returns the largest end in [start+1, len(runes)] such that
// EstimateTokens(string(runes[start:end])) <= budget.
func maxFittingRuneEnd(runes []rune, start, budget int) int {
	remaining := len(runes) - start
	if remaining <= 0 {
		return start
	}
	if EstimateTokens(string(runes[start:])) <= budget {
		return len(runes)
	}
	// sort.Search finds the smallest n in [1, remaining] where tokens > budget.
	firstExceed := sort.Search(remaining, func(i int) bool {
		length := i + 1
		return EstimateTokens(string(runes[start:start+length])) > budget
	})
	if firstExceed == 0 {
		return start + 1
	}
	return start + firstExceed
}

// stepBackByTokens walks backward from cut toward start to retain roughly
// overlapTokens of trailing context, aligned to a whitespace boundary when
// splitting ASCII text.
func stepBackByTokens(runes []rune, start, cut, overlapTokens int) int {
	if overlapTokens <= 0 || cut <= start+1 {
		return cut
	}
	span := cut - start - 1
	// Smallest offset from cut (largest start index) that still fits overlapTokens.
	// Walk backward via binary search on suffix length.
	suffixLen := sort.Search(span, func(i int) bool {
		length := i + 1
		return EstimateTokens(string(runes[cut-length:cut])) > overlapTokens
	})
	if suffixLen == 0 {
		return cut
	}
	candidate := cut - suffixLen
	if candidate <= start {
		return start + 1
	}
	// Advance to next word boundary if we landed inside an ASCII word.
	if candidate > start && isASCIIWordRune(runes[candidate-1]) && isASCIIWordRune(runes[candidate]) {
		for candidate < cut && !unicode.IsSpace(runes[candidate]) {
			candidate++
		}
		for candidate < cut && unicode.IsSpace(runes[candidate]) {
			candidate++
		}
	}
	if candidate <= start || candidate >= cut {
		return cut
	}
	return candidate
}

func lastSpaceInRange(runes []rune, start, end int) int {
	for i := end - 1; i > start; i-- {
		if unicode.IsSpace(runes[i]) {
			return i
		}
	}
	return start
}

func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

// parseStructuralSegments splits Markdown/text into alternating prose and
// fenced code block segments (supporting CommonMark ``` and ~~~ fences).
func parseStructuralSegments(text string) []textSegment {
	lines := strings.Split(text, "\n")
	var (
		segments  []textSegment
		proseBuf  []string
		codeBody  []string
		inFence   bool
		fenceChar byte
		fenceLen  int
		openFence string
	)
	flushProse := func() {
		if len(proseBuf) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(proseBuf, "\n"))
		proseBuf = nil
		if joined != "" {
			segments = append(segments, textSegment{isCode: false, text: joined})
		}
	}

	for _, line := range lines {
		if !inFence {
			if ch, count, ok := parseOpeningCodeFence(line); ok {
				flushProse()
				inFence = true
				fenceChar = ch
				fenceLen = count
				openFence = strings.TrimRight(line, " \t")
				codeBody = nil
				continue
			}
			proseBuf = append(proseBuf, line)
			continue
		}
		if isClosingCodeFence(line, fenceChar, fenceLen) {
			closeFence := strings.TrimRight(line, " \t")
			full := openFence + "\n"
			if len(codeBody) > 0 {
				full += strings.Join(codeBody, "\n") + "\n"
			}
			full += closeFence
			segments = append(segments, textSegment{
				isCode:     true,
				text:       full,
				openFence:  openFence,
				closeFence: closeFence,
				bodyLines:  append([]string(nil), codeBody...),
			})
			inFence = false
			fenceChar = 0
			fenceLen = 0
			openFence = ""
			codeBody = nil
			continue
		}
		codeBody = append(codeBody, line)
	}

	if inFence {
		closeFence := strings.Repeat(string(fenceChar), fenceLen)
		full := openFence
		if len(codeBody) > 0 {
			full += "\n" + strings.Join(codeBody, "\n")
		}
		segments = append(segments, textSegment{
			isCode:     true,
			text:       full,
			openFence:  openFence,
			closeFence: closeFence,
			bodyLines:  append([]string(nil), codeBody...),
		})
	} else {
		flushProse()
	}
	return segments
}

func parseOpeningCodeFence(line string) (byte, int, bool) {
	indent := 0
	for indent < len(line) && line[indent] == ' ' && indent < 3 {
		indent++
	}
	rest := line[indent:]
	if len(rest) < 3 {
		return 0, 0, false
	}
	ch := rest[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	count := 0
	for count < len(rest) && rest[count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, false
	}
	info := rest[count:]
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, false
	}
	return ch, count, true
}

func isClosingCodeFence(line string, fenceChar byte, minLen int) bool {
	indent := 0
	for indent < len(line) && line[indent] == ' ' && indent < 3 {
		indent++
	}
	rest := line[indent:]
	count := 0
	for count < len(rest) && rest[count] == fenceChar {
		count++
	}
	if count < minLen {
		return false
	}
	return strings.TrimSpace(rest[count:]) == ""
}

func containsCodeFence(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if _, _, ok := parseOpeningCodeFence(line); ok {
			return true
		}
	}
	return false
}

func splitParagraphs(text string) []string {
	raw := strings.Split(text, "\n\n")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeNewlines(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.ReplaceAll(value, "\r", "\n")
}

func trimOuterBlankLines(value string) string {
	lines := strings.Split(value, "\n")
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

func compactHeadingBreadcrumb(headingPath string, maxTokens int) string {
	cleaned := cleanText(headingPath)
	cleaned = strings.TrimLeft(cleaned, "# ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if maxTokens <= 0 || EstimateTokens(cleaned) <= maxTokens {
		return cleaned
	}
	// Prefer keeping the deepest (most specific) tail segments when a path is very long.
	for _, sep := range []string{" > ", " / "} {
		if strings.Contains(cleaned, sep) {
			parts := strings.Split(cleaned, sep)
			for len(parts) > 1 && EstimateTokens(strings.Join(parts, sep)) > maxTokens {
				parts = parts[1:]
			}
			joined := strings.TrimSpace(strings.Join(parts, sep))
			if joined != "" && EstimateTokens(joined) <= maxTokens {
				return joined
			}
			cleaned = joined
			break
		}
	}
	runes := []rune(cleaned)
	end := maxFittingRuneEnd(runes, 0, maxTokens)
	if end <= 0 {
		return ""
	}
	return strings.TrimSpace(string(runes[:end]))
}

func hasHeadingBreadcrumb(chunk, breadcrumb string) bool {
	if breadcrumb == "" {
		return true
	}
	firstLine := strings.TrimSpace(chunk)
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = strings.TrimSpace(firstLine[:nl])
	}
	firstLine = strings.TrimSpace(strings.TrimLeft(firstLine, "# "))
	return strings.EqualFold(firstLine, breadcrumb) || strings.Contains(strings.ToLower(firstLine), strings.ToLower(breadcrumb))
}
