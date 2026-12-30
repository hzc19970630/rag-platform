// Package dlp implements PII/DLP sensitive-data detection, masking, redaction,
// and blocking for ingestion, model egress queries, and retrieval/chat outputs.
//
// Complexity: every built-in and custom rule runs via Go's linear-time RE2
// regexp engine (immune to catastrophic backtracking). Per-rule matches are
// already sorted by start offset and are k-way merged via a bounded min-heap
// (k <= 38 active rules), resolving overlaps and rebuilding text in strict O(n).
package dlp

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	ModeAuditOnly = "audit_only"
	ModeMask      = "mask"
	ModeBlock     = "block"

	ActionMask   = "mask"
	ActionRedact = "redact"
	ActionBlock  = "block"

	MaxCustomRules      = 32
	MaxCustomPatternLen = 256
)

// BuiltinRuleID identifies a built-in financial compliance detector.
const (
	RuleCNIDCard    = "cn_id_card"
	RuleCNMobile    = "cn_mobile"
	RuleBankCard    = "bank_card"
	RuleEmail       = "email"
	RuleCNUSCC      = "cn_uscc"
	RuleSecretToken = "secret_token"
)

// BuiltinRuleConfig toggles and configures one built-in detector.
type BuiltinRuleConfig struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Action  string `json:"action"` // mask | redact | block
}

// CustomRuleConfig defines an administrator-supplied RE2 regex detector.
type CustomRuleConfig struct {
	Name        string `json:"name"`
	Pattern     string `json:"pattern"`
	Action      string `json:"action"` // mask | redact | block
	Replacement string `json:"replacement,omitempty"`
	Enabled     bool   `json:"enabled"`
}

// PolicySpec is the normalized, persisted DLP configuration for a tenant or KB.
type PolicySpec struct {
	Enabled       bool                `json:"enabled"`
	Mode          string              `json:"mode"`
	ApplyOnIngest bool                `json:"applyOnIngest"`
	ApplyOnQuery  bool                `json:"applyOnQuery"`
	ApplyOnOutput bool                `json:"applyOnOutput"`
	BuiltinRules  []BuiltinRuleConfig `json:"builtinRules"`
	CustomRules   []CustomRuleConfig  `json:"customRules"`
}

// DefaultBuiltinRules returns the standard financial minimum PII rule set.
func DefaultBuiltinRules() []BuiltinRuleConfig {
	return []BuiltinRuleConfig{
		{ID: RuleCNIDCard, Enabled: true, Action: ActionMask},
		{ID: RuleCNMobile, Enabled: true, Action: ActionMask},
		{ID: RuleBankCard, Enabled: true, Action: ActionMask},
		{ID: RuleEmail, Enabled: true, Action: ActionMask},
		{ID: RuleCNUSCC, Enabled: true, Action: ActionMask},
		{ID: RuleSecretToken, Enabled: true, Action: ActionRedact},
	}
}

// FindingCount summarizes detections per rule without ever storing raw PII.
type FindingCount struct {
	Rule   string `json:"rule"`
	Action string `json:"action"`
	Count  int    `json:"count"`
}

// Result holds the outcome of scanning/applying a policy to text.
type Result struct {
	Text     string
	Modified bool
	Blocked  bool
	Findings []FindingCount
	Total    int
}

type compiledRule struct {
	id              string
	re              *regexp.Regexp
	action          string
	replacement     string
	validate        func(string) bool
	mask            func(string) string
	boundary        bool // require non-digit neighbors for digit-only patterns
	trimTrailingSep bool // trim trailing space/hyphen captured by grouped card regex
}

// Engine is an immutable compiled DLP scanner safe for concurrent use.
type Engine struct {
	mode  string
	rules []compiledRule
}

var (
	reCNIDCard = regexp.MustCompile(`[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]`)
	reCNMobile = regexp.MustCompile(`1[3-9]\d{9}`)
	reBankCard = regexp.MustCompile(`(?:\d[ -]?){13,19}`)
	reEmail    = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reCNUSCC   = regexp.MustCompile(`[0-9A-HJ-NPQRTUWXY]{2}\d{6}[0-9A-HJ-NPQRTUWXY]{10}`)
	reSecret   = regexp.MustCompile(`(?:-----BEGIN [A-Z0-9 ]+ PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]+ PRIVATE KEY-----|(?:\b(?:sk-|rk_|scim_|ghp_|AKIA)[A-Za-z0-9_\-]{12,}))`)
)

// Compile validates spec and compiles its active rules once.
func Compile(spec PolicySpec) (*Engine, error) {
	mode := strings.ToLower(strings.TrimSpace(spec.Mode))
	if mode == "" {
		mode = ModeMask
	}
	switch mode {
	case ModeAuditOnly, ModeMask, ModeBlock:
	default:
		return nil, fmt.Errorf("invalid dlp mode %q", spec.Mode)
	}
	if len(spec.CustomRules) > MaxCustomRules {
		return nil, fmt.Errorf("too many custom dlp rules (max %d)", MaxCustomRules)
	}

	builtins := spec.BuiltinRules
	if len(builtins) == 0 {
		builtins = DefaultBuiltinRules()
	}

	rules := make([]compiledRule, 0, len(builtins)+len(spec.CustomRules))
	seenBuiltin := make(map[string]struct{}, len(builtins))
	for _, br := range builtins {
		id := strings.ToLower(strings.TrimSpace(br.ID))
		if _, dup := seenBuiltin[id]; dup {
			continue
		}
		seenBuiltin[id] = struct{}{}
		action, err := normalizeAction(br.Action, ActionMask)
		if err != nil {
			return nil, fmt.Errorf("builtin rule %q: %w", id, err)
		}
		cr, ok := buildBuiltinRule(id, action)
		if !ok {
			return nil, fmt.Errorf("unsupported builtin dlp rule %q", br.ID)
		}
		if br.Enabled {
			rules = append(rules, cr)
		}
	}

	seenCustom := make(map[string]struct{}, len(spec.CustomRules))
	for _, cr := range spec.CustomRules {
		name := strings.TrimSpace(cr.Name)
		if name == "" {
			return nil, fmt.Errorf("custom dlp rule name is required")
		}
		if _, dup := seenCustom[name]; dup {
			return nil, fmt.Errorf("duplicate custom dlp rule %q", name)
		}
		seenCustom[name] = struct{}{}
		pattern := strings.TrimSpace(cr.Pattern)
		if pattern == "" || len(pattern) > MaxCustomPatternLen {
			return nil, fmt.Errorf("custom dlp rule %q pattern must be 1-%d characters", name, MaxCustomPatternLen)
		}
		action, err := normalizeAction(cr.Action, ActionRedact)
		if err != nil {
			return nil, fmt.Errorf("custom rule %q: %w", name, err)
		}
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("custom dlp rule %q invalid regex: %w", name, err)
		}
		if !cr.Enabled {
			continue
		}
		repl := strings.TrimSpace(cr.Replacement)
		if repl == "" {
			repl = "[REDACTED:" + strings.ToUpper(name) + "]"
		}
		rules = append(rules, compiledRule{
			id:          "custom:" + name,
			re:          compiled,
			action:      action,
			replacement: repl,
		})
	}
	return &Engine{mode: mode, rules: rules}, nil
}

func normalizeAction(raw, fallback string) (string, error) {
	action := strings.ToLower(strings.TrimSpace(raw))
	if action == "" {
		return fallback, nil
	}
	switch action {
	case ActionMask, ActionRedact, ActionBlock:
		return action, nil
	default:
		return "", fmt.Errorf("invalid action %q (expected mask, redact, or block)", raw)
	}
}

func buildBuiltinRule(id, action string) (compiledRule, bool) {
	switch id {
	case RuleCNIDCard:
		return compiledRule{
			id:          RuleCNIDCard,
			re:          reCNIDCard,
			action:      action,
			replacement: "[REDACTED:CN_ID_CARD]",
			validate:    validCNIDCard,
			mask:        maskCNIDCard,
			boundary:    true,
		}, true
	case RuleCNMobile:
		return compiledRule{
			id:          RuleCNMobile,
			re:          reCNMobile,
			action:      action,
			replacement: "[REDACTED:CN_MOBILE]",
			mask:        maskCNMobile,
			boundary:    true,
		}, true
	case RuleBankCard:
		return compiledRule{
			id:              RuleBankCard,
			re:              reBankCard,
			action:          action,
			replacement:     "[REDACTED:BANK_CARD]",
			validate:        validBankCard,
			mask:            maskBankCard,
			boundary:        true,
			trimTrailingSep: true,
		}, true
	case RuleEmail:
		return compiledRule{
			id:          RuleEmail,
			re:          reEmail,
			action:      action,
			replacement: "[REDACTED:EMAIL]",
			mask:        maskEmail,
		}, true
	case RuleCNUSCC:
		return compiledRule{
			id:          RuleCNUSCC,
			re:          reCNUSCC,
			action:      action,
			replacement: "[REDACTED:CN_USCC]",
			validate:    validCNUSCC,
			mask:        maskCNUSCC,
			boundary:    true,
		}, true
	case RuleSecretToken:
		return compiledRule{
			id:          RuleSecretToken,
			re:          reSecret,
			action:      action,
			replacement: "[REDACTED:SECRET]",
			mask:        func(string) string { return "[REDACTED:SECRET]" },
		}, true
	default:
		return compiledRule{}, false
	}
}

type spanMatch struct {
	start       int
	end         int
	ruleID      string
	action      string
	replacement string
	priority    int
}

func spanMatchLess(a, b spanMatch) bool {
	if a.start != b.start {
		return a.start < b.start
	}
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	return (a.end - a.start) > (b.end - b.start)
}

// mergeAndResolveSpans resolves overlapping matches strictly by priority tier
// (block=3 > redact=2 > mask=1) in O(m log k) = O(m) time so an earlier-starting
// lower-priority span (e.g. email mask) can NEVER swallow an overlapping
// higher-priority span (e.g. secret_token block or redact). Within the same
// priority tier, matches are k-way min-heap merged by earliest start and longest
// span first.
func mergeAndResolveSpans(perRule [][]spanMatch) []spanMatch {
	if len(perRule) == 0 {
		return nil
	}
	if len(perRule) == 1 {
		return perRule[0]
	}

	// Partition start-sorted per-rule match slices by priority tier (3, 2, 1).
	var tiers [4][][]spanMatch
	for _, list := range perRule {
		if len(list) == 0 {
			continue
		}
		uniform := true
		firstPrio := normalizeSpanPriority(list[0].priority)
		for i := 1; i < len(list); i++ {
			if normalizeSpanPriority(list[i].priority) != firstPrio {
				uniform = false
				break
			}
		}
		if uniform {
			tiers[firstPrio] = append(tiers[firstPrio], list)
			continue
		}
		var split [4][]spanMatch
		for _, m := range list {
			p := normalizeSpanPriority(m.priority)
			split[p] = append(split[p], m)
		}
		for p := 1; p <= 3; p++ {
			if len(split[p]) > 0 {
				tiers[p] = append(tiers[p], split[p])
			}
		}
	}

	var accepted []spanMatch
	for prio := 3; prio >= 1; prio-- {
		if len(tiers[prio]) == 0 {
			continue
		}
		tierSpans := mergeSamePriorityTierAgainstAccepted(tiers[prio], accepted)
		accepted = mergeDisjointSortedSpans(accepted, tierSpans)
	}
	return accepted
}

func normalizeSpanPriority(p int) int {
	switch {
	case p >= 3:
		return 3
	case p == 2:
		return 2
	default:
		return 1
	}
}

// mergeSamePriorityTierAgainstAccepted performs a k-way min-heap merge across
// start-sorted slices of equal priority while discarding any candidate that
// overlaps an already-accepted higher-priority span BEFORE it can shadow
// subsequent non-overlapping matches in the same tier. Complexity is O(m log k + |accepted|).
func mergeSamePriorityTierAgainstAccepted(lists [][]spanMatch, accepted []spanMatch) []spanMatch {
	if len(lists) == 0 {
		return nil
	}
	if len(lists) == 1 && len(accepted) == 0 {
		return lists[0]
	}
	type cursor struct {
		list int
		idx  int
	}
	h := make([]cursor, 0, len(lists))
	total := 0
	for i, list := range lists {
		if len(list) == 0 {
			continue
		}
		h = append(h, cursor{list: i, idx: 0})
		total += len(list)
	}
	if len(h) == 0 {
		return nil
	}
	less := func(i, j int) bool {
		a := lists[h[i].list][h[i].idx]
		b := lists[h[j].list][h[j].idx]
		return spanMatchLess(a, b)
	}
	siftDown := func(root, n int) {
		for {
			left := 2*root + 1
			if left >= n {
				break
			}
			smallest := left
			if right := left + 1; right < n && less(right, left) {
				smallest = right
			}
			if !less(smallest, root) {
				break
			}
			h[root], h[smallest] = h[smallest], h[root]
			root = smallest
		}
	}
	for i := len(h)/2 - 1; i >= 0; i-- {
		siftDown(i, len(h))
	}

	resolved := make([]spanMatch, 0, total)
	ai := 0
	for len(h) > 0 {
		top := h[0]
		m := lists[top.list][top.idx]
		for ai < len(accepted) && accepted[ai].end <= m.start {
			ai++
		}
		overlapsHigher := ai < len(accepted) && m.end > accepted[ai].start
		if !overlapsHigher && (len(resolved) == 0 || m.start >= resolved[len(resolved)-1].end) {
			resolved = append(resolved, m)
		}
		top.idx++
		if top.idx < len(lists[top.list]) {
			h[0] = top
			siftDown(0, len(h))
		} else {
			last := len(h) - 1
			h[0] = h[last]
			h = h[:last]
			if len(h) > 0 {
				siftDown(0, len(h))
			}
		}
	}
	return resolved
}

// mergeDisjointSortedSpans merges two disjoint start-sorted slices in linear
// O(|accepted| + |candidates|) time.
func mergeDisjointSortedSpans(accepted, candidates []spanMatch) []spanMatch {
	if len(candidates) == 0 {
		return accepted
	}
	if len(accepted) == 0 {
		return candidates
	}
	out := make([]spanMatch, 0, len(accepted)+len(candidates))
	ai, ci := 0, 0
	for ai < len(accepted) && ci < len(candidates) {
		a := accepted[ai]
		c := candidates[ci]
		if c.end <= a.start {
			out = append(out, c)
			ci++
		} else if a.end <= c.start {
			out = append(out, a)
			ai++
		} else {
			// Defensive guard: higher-priority accepted span always wins.
			ci++
		}
	}
	for ai < len(accepted) {
		out = append(out, accepted[ai])
		ai++
	}
	for ci < len(candidates) {
		out = append(out, candidates[ci])
		ci++
	}
	return out
}

// Apply scans text and applies masking/redaction/blocking in strict O(n) time
// (bounded rule count R <= 38, RE2 linear scan, R-way heap merge, single-pass
// strings.Builder replacement).
func (e *Engine) Apply(text string) Result {
	if e == nil || len(e.rules) == 0 || text == "" {
		return Result{Text: text}
	}
	var perRule [][]spanMatch
	for _, rule := range e.rules {
		locs := rule.re.FindAllStringIndex(text, -1)
		if len(locs) == 0 {
			continue
		}
		var ruleMatches []spanMatch
		for _, loc := range locs {
			start, end := loc[0], loc[1]
			if rule.trimTrailingSep {
				// Trim trailing separator space/hyphen matched by bank card regex.
				for end > start && (text[end-1] == ' ' || text[end-1] == '-') {
					end--
				}
			}
			if end <= start {
				continue
			}
			if rule.boundary && !hasNonAlnumDigitBoundary(text, start, end) {
				continue
			}
			raw := text[start:end]
			if rule.validate != nil && !rule.validate(raw) {
				continue
			}
			effectiveAction := rule.action
			if e.mode == ModeBlock {
				effectiveAction = ActionBlock
			} else if e.mode == ModeAuditOnly {
				effectiveAction = ModeAuditOnly
			}
			repl := raw
			switch effectiveAction {
			case ActionMask:
				if rule.mask != nil {
					repl = rule.mask(raw)
				} else {
					repl = rule.replacement
				}
			case ActionRedact:
				repl = rule.replacement
			}
			prio := 1
			if effectiveAction == ActionBlock {
				prio = 3
			} else if effectiveAction == ActionRedact {
				prio = 2
			}
			ruleMatches = append(ruleMatches, spanMatch{
				start:       start,
				end:         end,
				ruleID:      rule.id,
				action:      effectiveAction,
				replacement: repl,
				priority:    prio,
			})
		}
		if len(ruleMatches) > 0 {
			perRule = append(perRule, ruleMatches)
		}
	}
	if len(perRule) == 0 {
		return Result{Text: text}
	}

	resolved := mergeAndResolveSpans(perRule)

	counts := make(map[string]*FindingCount, len(resolved))
	var order []string
	blocked := false
	for _, m := range resolved {
		if m.action == ActionBlock {
			blocked = true
		}
		key := m.ruleID + "|" + m.action
		fc, ok := counts[key]
		if !ok {
			fc = &FindingCount{Rule: m.ruleID, Action: m.action}
			counts[key] = fc
			order = append(order, key)
		}
		fc.Count++
	}
	findings := make([]FindingCount, 0, len(order))
	for _, k := range order {
		findings = append(findings, *counts[k])
	}

	if e.mode == ModeAuditOnly || blocked {
		return Result{
			Text:     text,
			Modified: false,
			Blocked:  blocked,
			Findings: findings,
			Total:    len(resolved),
		}
	}

	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for _, m := range resolved {
		b.WriteString(text[cursor:m.start])
		b.WriteString(m.replacement)
		cursor = m.end
	}
	b.WriteString(text[cursor:])
	out := b.String()
	return Result{
		Text:     out,
		Modified: out != text,
		Blocked:  false,
		Findings: findings,
		Total:    len(resolved),
	}
}

func hasNonAlnumDigitBoundary(text string, start, end int) bool {
	if start > 0 && isASCIIAlnum(text[start-1]) {
		return false
	}
	if end < len(text) && isASCIIAlnum(text[end]) {
		return false
	}
	return true
}

func isASCIIAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// validCNIDCard verifies the GB 11643-1999 weighted checksum in O(1).
func validCNIDCard(s string) bool {
	if len(s) != 18 {
		return false
	}
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	checkChars := "10X98765432"
	sum := 0
	for i := 0; i < 17; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		sum += int(s[i]-'0') * weights[i]
	}
	expected := checkChars[sum%11]
	last := s[17]
	if last == 'x' {
		last = 'X'
	}
	return last == expected
}

// validBankCard strips spaces/hyphens and verifies the Luhn checksum in O(1).
func validBankCard(s string) bool {
	var digits [19]byte
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		if c < '0' || c > '9' || n >= 19 {
			return false
		}
		digits[n] = c - '0'
		n++
	}
	if n < 13 || n > 19 {
		return false
	}
	// Reject trivial all-identical digit strings (e.g. 0000000000000000).
	allSame := true
	for i := 1; i < n; i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	sum := 0
	double := false
	for i := n - 1; i >= 0; i-- {
		d := int(digits[i])
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// validCNUSCC verifies the GB 32100-2015 check character in O(1).
func validCNUSCC(s string) bool {
	if len(s) != 18 {
		return false
	}
	const alphabet = "0123456789ABCDEFGHJKLMNPQRTUWXY"
	weights := [17]int{1, 3, 9, 27, 19, 26, 16, 17, 20, 29, 25, 13, 8, 24, 10, 30, 28}
	sum := 0
	for i := 0; i < 17; i++ {
		idx := strings.IndexByte(alphabet, s[i])
		if idx < 0 {
			return false
		}
		sum += idx * weights[i]
	}
	checkIdx := (31 - (sum % 31)) % 31
	return s[17] == alphabet[checkIdx]
}

func maskCNIDCard(s string) string {
	if len(s) < 8 {
		return "[REDACTED:CN_ID_CARD]"
	}
	return s[:4] + strings.Repeat("*", len(s)-8) + s[len(s)-4:]
}

func maskCNMobile(s string) string {
	if len(s) != 11 {
		return "[REDACTED:CN_MOBILE]"
	}
	return s[:3] + "****" + s[7:]
}

func maskBankCard(s string) string {
	digits := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			digits = append(digits, s[i])
		}
	}
	if len(digits) < 8 {
		return "[REDACTED:BANK_CARD]"
	}
	return string(digits[:4]) + " **** **** " + string(digits[len(digits)-4:])
}

func maskEmail(s string) string {
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" {
		return "[REDACTED:EMAIL]"
	}
	if len(local) <= 2 {
		return local[:1] + "***@" + domain
	}
	return local[:2] + "***@" + domain
}

func maskCNUSCC(s string) string {
	if len(s) != 18 {
		return "[REDACTED:CN_USCC]"
	}
	return s[:4] + "**********" + s[14:]
}
