package search

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/cjk"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

// PostgresFTSSearcher runs zero-AGPL keyword recall using standard SQL full-text
// search primitives available across vanilla PostgreSQL, AWS RDS/Aurora
// PostgreSQL, openGauss, and KingbaseES without ParadeDB pg_search.
//
// Latin/alphanumeric terms use `to_tsvector('simple', ...) @@ to_tsquery('simple', ?)`
// with `ts_rank_cd(...)` (backed by the GIN expression indexes in migration 0063).
// CJK runs, which PostgreSQL's built-in `'simple'` tokenizer does not segment,
// are matched on PostgreSQL via GIN-indexed 2-char bigram array overlap
// (`rag_cjk_bigrams(...) && ARRAY[?,?,...]::text[]`, migration 0069) and ranked
// via weighted `lower(...) LIKE ? ESCAPE '\'` scoring over bounded runs,
// trigrams, and bigrams (portable to SQLite tests).
type PostgresFTSSearcher struct {
	db *gorm.DB
}

func NewPostgresFTSSearcher(db *gorm.DB) *PostgresFTSSearcher {
	return &PostgresFTSSearcher{db: db}
}

func (s *PostgresFTSSearcher) isPostgres() bool {
	return s != nil && s.db != nil && s.db.Dialector != nil && s.db.Dialector.Name() == "postgres"
}

const postgresFTSChunkQueryTemplate = `
SELECT c.id AS chunk_id,
       COALESCE(c.current_revision, 1) AS chunk_revision,
       dv.document_id AS document_id,
       c.document_version_id AS document_version_id,
       c.knowledge_base_id AS knowledge_base_id,
       COALESCE(c.parent_id, '') AS parent_id,
       c.ordinal AS ordinal,
       c.content AS content,
       c.content_hash AS content_hash,
       c.heading_path AS heading_path,
       c.page_number AS page_number,
       c.source_path AS source_path,
       %s AS score
FROM chunks c
JOIN document_versions dv ON dv.id = c.document_version_id
JOIN documents d ON d.id = dv.document_id
WHERE c.tenant_id = ?
  AND c.knowledge_base_id IN ?
  AND c.status = ?
  AND c.parent_id IS NOT NULL
  AND d.latest_version_id = c.document_version_id
  AND d.status = ?
  AND d.deleted_at IS NULL
  AND (%s)%s
ORDER BY score DESC, c.id ASC
LIMIT ?`

const postgresFTSKnowledgeQueryTemplate = `
SELECT k.wiki_page_id AS page_id,
       k.wiki_page_version_id AS version_id,
       k.knowledge_base_id AS knowledge_base_id,
       k.title AS title,
       k.content AS content,
       %s AS score
FROM knowledge_index_records k
JOIN knowledge_bases kb ON kb.id = k.knowledge_base_id
JOIN wiki_pages p ON p.id = k.wiki_page_id
WHERE k.tenant_id = ?
  AND k.knowledge_base_id = ?
  AND k.status = 'ACTIVE'
  AND kb.acl_version = k.acl_version
  AND p.status = ?
  AND p.published_version_id = k.wiki_page_version_id
  AND (%s)
ORDER BY score DESC, k.wiki_page_id ASC
LIMIT ?`

const postgresFTSTagFilter = "\n  AND (SELECT count(*) FROM document_tags dt WHERE dt.document_id = d.id AND dt.tenant_id = ? AND dt.tag_id IN ?) = ?"

func (s *PostgresFTSSearcher) SearchKeyword(ctx context.Context, request ports.RecallRequest) ([]ports.Hit, error) {
	latinTerms, cjkTerms, mixedLatinTerms := extractFTSTermsWithMixed(request.Query)
	kbIDs := uniqueNonEmptyStrings(request.KnowledgeBaseIDs)
	if (len(latinTerms) == 0 && len(cjkTerms) == 0) || request.TopK <= 0 || len(kbIDs) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(request.TenantID) == "" {
		return nil, fmt.Errorf("postgres_fts recall: tenant id is required")
	}
	if s.db == nil {
		return nil, fmt.Errorf("postgres_fts recall: database is not configured")
	}
	folderClause, folderArgs, denyAll := FolderSQLFilter("d", kbIDs, request.Scope)
	if denyAll {
		return nil, nil
	}

	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatchForDialectWithMixed("c.content", latinTerms, cjkTerms, mixedLatinTerms, s.isPostgres())

	var extraFilters strings.Builder
	args := make([]any, 0, len(scoreArgs)+len(matchArgs)+len(folderArgs)+8)
	args = append(args, scoreArgs...)
	args = append(args, request.TenantID, kbIDs, status.EvidenceReady, status.EvidenceReady)
	args = append(args, matchArgs...)

	if folderClause != "" {
		extraFilters.WriteString("\n  AND ")
		extraFilters.WriteString(folderClause)
		args = append(args, folderArgs...)
	}
	tagIDs := uniqueNonEmptyStrings(request.TagIDs)
	if len(tagIDs) > 0 {
		extraFilters.WriteString(postgresFTSTagFilter)
		args = append(args, request.TenantID, tagIDs, len(tagIDs))
	}
	args = append(args, request.TopK)

	query := fmt.Sprintf(postgresFTSChunkQueryTemplate, scoreExpr, matchExpr, extraFilters.String())

	var hits []ports.Hit
	err := tenantdb.InTx(ctx, s.db, request.TenantID, func(tx *gorm.DB) error {
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return fmt.Errorf("postgres_fts recall: %w", err)
		}
		defer rows.Close()

		rank := 0
		for rows.Next() {
			var hit ports.Hit
			if err := rows.Scan(
				&hit.ChunkID,
				&hit.ChunkRevision,
				&hit.DocumentID,
				&hit.DocumentVersionID,
				&hit.KnowledgeBaseID,
				&hit.ParentID,
				&hit.Ordinal,
				&hit.Content,
				&hit.ContentHash,
				&hit.HeadingPath,
				&hit.PageNumber,
				&hit.SourcePath,
				&hit.Score,
			); err != nil {
				return fmt.Errorf("scan postgres_fts hit: %w", err)
			}
			if request.Threshold > 0 && hit.Score < request.Threshold {
				continue
			}
			rank++
			hit.Rank = rank
			hit.Channel = ports.ChannelKeyword
			hits = append(hits, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

// SearchKnowledgeKeyword runs standard PostgreSQL/openGauss/KingbaseES FTS and
// CJK recall over published Knowledge Index records inside tenantdb.InTx.
func (s *PostgresFTSSearcher) SearchKnowledgeKeyword(ctx context.Context, tenantID, kbID, query string, limit int) ([]KnowledgeKeywordHit, error) {
	latinTerms, cjkTerms, mixedLatinTerms := extractFTSTermsWithMixed(query)
	if (len(latinTerms) == 0 && len(cjkTerms) == 0) || strings.TrimSpace(kbID) == "" || limit <= 0 {
		return nil, nil
	}
	if strings.TrimSpace(tenantID) == "" {
		return nil, fmt.Errorf("knowledge postgres_fts recall: tenant id is required")
	}
	if s.db == nil {
		return nil, fmt.Errorf("knowledge postgres_fts recall: database is not configured")
	}

	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatchForDialectWithMixed("k.content", latinTerms, cjkTerms, mixedLatinTerms, s.isPostgres())

	args := make([]any, 0, len(scoreArgs)+len(matchArgs)+5)
	args = append(args, scoreArgs...)
	args = append(args, tenantID, kbID, status.Published)
	args = append(args, matchArgs...)
	args = append(args, limit)

	sqlQuery := fmt.Sprintf(postgresFTSKnowledgeQueryTemplate, scoreExpr, matchExpr)

	var hits []KnowledgeKeywordHit
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		rows, err := tx.Raw(sqlQuery, args...).Rows()
		if err != nil {
			return fmt.Errorf("knowledge postgres_fts recall: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var hit KnowledgeKeywordHit
			if err := rows.Scan(&hit.PageID, &hit.VersionID, &hit.KnowledgeBaseID, &hit.Title, &hit.Content, &hit.Score); err != nil {
				return fmt.Errorf("scan knowledge postgres_fts hit: %w", err)
			}
			hits = append(hits, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

// cjkSplitParticles is the narrow set of pure structural Chinese particles
// safe to split contiguous CJK runs on without shattering common multi-char
// enterprise terms (such as "个人", "上线", "会议", "人工", "人工智能", "上海分公司").
var cjkSplitParticles = map[rune]bool{
	'的': true,
	'了': true,
	'吗': true,
	'呢': true,
	'吧': true,
	'啊': true,
	'嘛': true,
}

// splitCJKStopwords splits a contiguous CJK run on pure structural particles
// (for example "今年的预算审批" -> ["今年", "预算审批"]). If splitting a
// >=2-rune segment leaves only <2-rune fragments (or empty), the original
// unsplit segment is retained so valid 2-char terms (e.g. "标的", "了解") stay
// on the GIN bigram index instead of degrading to a 1-char LIKE scan.
func splitCJKStopwords(segment string) []string {
	var parts []string
	var buf strings.Builder
	hasMultiCharPart := false
	for _, r := range segment {
		if cjkSplitParticles[r] {
			if buf.Len() > 0 {
				part := buf.String()
				if utf8.RuneCountInString(part) >= 2 {
					hasMultiCharPart = true
				}
				parts = append(parts, part)
				buf.Reset()
			}
			continue
		}
		buf.WriteRune(r)
	}
	if buf.Len() > 0 {
		part := buf.String()
		if utf8.RuneCountInString(part) >= 2 {
			hasMultiCharPart = true
		}
		parts = append(parts, part)
	}
	if utf8.RuneCountInString(segment) >= 2 && !hasMultiCharPart {
		return []string{segment}
	}
	return parts
}

// extractFTSTerms partitions user input into sanitized Latin/alphanumeric terms
// (suitable for PostgreSQL `to_tsquery('simple', ...)`) and CJK runs, trigrams,
// and bigrams (after splitting CJK runs on single-character stopwords). Mixed
// tokens such as "PostgreSQL数据库" are split along script boundaries so Latin
// words are never fragmented into 2-character ASCII bigrams. Whole runs across
// the entire query are emitted first so trailing short words (e.g. "预算") are
// never starved by n-gram expansion of earlier long runs.
func extractFTSTerms(query string) (latinTerms, cjkTerms []string) {
	latinTerms, cjkTerms, _ = extractFTSTermsWithMixed(query)
	return latinTerms, cjkTerms
}

func extractFTSTermsWithMixed(query string) (latinTerms, cjkTerms, mixedLatinTerms []string) {
	seen := make(map[string]bool)
	seenMixedLatin := make(map[string]bool)
	total := 0

	addLatin := func(term string, fromMixed bool) bool {
		if total >= maxBM25QueryTerms {
			return false
		}
		clean := sanitizeTSQueryLexeme(term)
		if clean == "" || bm25Reserved[clean] || bm25Stopwords[clean] {
			return true
		}
		if fromMixed && !seenMixedLatin[clean] {
			seenMixedLatin[clean] = true
			mixedLatinTerms = append(mixedLatinTerms, clean)
		}
		if seen[clean] {
			return true
		}
		seen[clean] = true
		latinTerms = append(latinTerms, clean)
		total++
		return total < maxBM25QueryTerms
	}

	addCJK := func(term string) bool {
		if total >= maxBM25QueryTerms {
			return false
		}
		if term == "" || bm25Reserved[term] || bm25Stopwords[term] || seen[term] {
			return true
		}
		seen[term] = true
		cjkTerms = append(cjkTerms, term)
		total++
		return total < maxBM25QueryTerms
	}

	var cjkSubRuns []string
	for _, token := range bm25TokenPattern.FindAllString(query, -1) {
		if total >= maxBM25QueryTerms {
			break
		}
		lowered := strings.ToLower(token)
		if !cjk.Contains(lowered) {
			if !addLatin(lowered, false) {
				break
			}
			continue
		}
		segments := splitScriptRuns(lowered)
		isMixedToken := len(segments) > 1
		for _, segment := range segments {
			if total >= maxBM25QueryTerms {
				break
			}
			if !cjk.Contains(segment) {
				if !addLatin(segment, isMixedToken) {
					break
				}
				continue
			}
			for _, sub := range splitCJKStopwords(segment) {
				if total >= maxBM25QueryTerms {
					break
				}
				cjkSubRuns = append(cjkSubRuns, sub)
				if !addCJK(sub) {
					break
				}
			}
		}
	}

	// Pass 2: emit 2-char bigrams across all CJK sub-runs (skipping 2-char
	// stopwords via addCJK) before trigrams so 2-char natural Chinese words are
	// never crowded out by trigram expansion on long queries.
	for _, sub := range cjkSubRuns {
		if total >= maxBM25QueryTerms {
			break
		}
		if utf8.RuneCountInString(sub) < 2 {
			continue
		}
		for _, bigram := range cjk.Bigrams(sub) {
			if !addCJK(bigram) {
				break
			}
		}
	}

	// Pass 3: emit 3-char trigrams for >=4-rune sub-runs to sharpen exact phrase
	// ranking alongside bigrams.
	for _, sub := range cjkSubRuns {
		if total >= maxBM25QueryTerms {
			break
		}
		if utf8.RuneCountInString(sub) < 4 {
			continue
		}
		for _, trigram := range cjkTrigrams(sub) {
			if !addCJK(trigram) {
				break
			}
		}
	}
	return latinTerms, cjkTerms, mixedLatinTerms
}

// cjkTrigrams returns every 3-rune sliding window over value. PostgreSQL
// pg_trgm requires >=3 characters to extract at least one trigram for GIN
// index lookups (migration 0064); 2-char LIKE patterns yield 0 trigrams and
// disable the GIN index for the entire OR disjunction.
func cjkTrigrams(value string) []string {
	runes := []rune(value)
	if len(runes) < 3 {
		return nil
	}
	result := make([]string, 0, len(runes)-2)
	for i := 0; i+3 <= len(runes); i++ {
		result = append(result, string(runes[i:i+3]))
	}
	return result
}

// splitScriptRuns splits a mixed token into contiguous CJK vs non-CJK runs so
// expressions like "PostgreSQL数据库" yield ["postgresql", "数据库"].
func splitScriptRuns(value string) []string {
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

// sanitizeTSQueryLexeme strips any character outside Unicode letters and digits
// so tsquery operators (&, |, !, :, *, (), ', whitespace) can never reach
// PostgreSQL's to_tsquery parser.
func sanitizeTSQueryLexeme(term string) string {
	var b strings.Builder
	b.Grow(len(term))
	for _, r := range term {
		if (unicode.IsLetter(r) || unicode.IsDigit(r)) && !cjk.Contains(string(r)) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

const (
	maxPostgresFTSCJKTerms        = 16
	maxPostgresFTSBigramArray     = 32
	maxPostgresFTSMixedLatinTerms = 8
)

// spreadSelect picks up to quota evenly distributed entries from items while
// always including both the start and end of items when quota >= 2.
func spreadSelect(items []string, quota int) []string {
	if quota <= 0 || len(items) == 0 {
		return nil
	}
	if len(items) <= quota {
		out := make([]string, len(items))
		copy(out, items)
		return out
	}
	if quota == 1 {
		return []string{items[0]}
	}
	out := make([]string, 0, quota)
	for i := 0; i < quota; i++ {
		idx := (i * (len(items) - 1)) / (quota - 1)
		out = append(out, items[idx])
	}
	return out
}

// boundFTSCJKTerms caps the number of CJK scoring/LIKE predicates emitted into
// SQL using balanced slot allocation so 2-char standalone words and bigrams are
// never starved behind longer runs and trigrams. Whole runs (> 3 runes) are
// still placed first so exact phrase matches keep top priority.
func boundFTSCJKTerms(cjkTerms []string, limit int) []string {
	if limit <= 0 || len(cjkTerms) <= limit {
		return cjkTerms
	}
	var (
		runs     []string
		trigrams []string
		shorts   []string
	)
	dedup := make(map[string]struct{}, len(cjkTerms))
	for _, term := range cjkTerms {
		if _, dup := dedup[term]; dup {
			continue
		}
		dedup[term] = struct{}{}
		n := utf8.RuneCountInString(term)
		switch {
		case n > 3:
			runs = append(runs, term)
		case n == 3:
			trigrams = append(trigrams, term)
		default:
			shorts = append(shorts, term)
		}
	}
	if len(runs)+len(trigrams)+len(shorts) <= limit {
		out := make([]string, 0, len(runs)+len(trigrams)+len(shorts))
		out = append(out, runs...)
		out = append(out, trigrams...)
		out = append(out, shorts...)
		return out
	}

	// Prioritize standalone short terms (not substrings of any >=3-rune term,
	// e.g. "预算" in a long mixed query) ahead of derived bigrams.
	standaloneSet := make(map[string]struct{})
	for _, s := range standaloneShortCJKTerms(cjkTerms) {
		standaloneSet[s] = struct{}{}
	}
	var standaloneShorts, derivedShorts []string
	for _, s := range shorts {
		if _, ok := standaloneSet[s]; ok {
			standaloneShorts = append(standaloneShorts, s)
		} else {
			derivedShorts = append(derivedShorts, s)
		}
	}

	runWant, trigramWant, shortWant := len(runs), len(trigrams), len(shorts)
	runQuota := min(runWant, max(1, limit/4))
	if runWant == 0 {
		runQuota = 0
	}
	shortQuota := min(shortWant, (limit+1)/2)
	trigramQuota := min(trigramWant, limit-runQuota-shortQuota)

	leftover := limit - (runQuota + shortQuota + trigramQuota)
	if leftover > 0 && shortQuota < shortWant {
		add := min(leftover, shortWant-shortQuota)
		shortQuota += add
		leftover -= add
	}
	if leftover > 0 && runQuota < runWant {
		add := min(leftover, runWant-runQuota)
		runQuota += add
		leftover -= add
	}
	if leftover > 0 && trigramQuota < trigramWant {
		add := min(leftover, trigramWant-trigramQuota)
		trigramQuota += add
	}

	selected := make([]string, 0, limit)
	seen := make(map[string]struct{}, limit)
	add := func(term string) {
		if len(selected) >= limit {
			return
		}
		if _, dup := seen[term]; dup {
			return
		}
		seen[term] = struct{}{}
		selected = append(selected, term)
	}
	for _, run := range spreadSelect(runs, runQuota) {
		add(run)
	}
	for _, tri := range spreadSelect(trigrams, trigramQuota) {
		add(tri)
	}
	// Allocate shortQuota to standalone short terms first, then evenly spread
	// derived bigrams across the remaining short slots.
	standaloneQuota := min(len(standaloneShorts), shortQuota)
	for _, s := range spreadSelect(standaloneShorts, standaloneQuota) {
		add(s)
	}
	derivedQuota := shortQuota - standaloneQuota
	for _, s := range spreadSelect(derivedShorts, derivedQuota) {
		add(s)
	}
	return selected
}

// extractCJKBigramArray extracts up to limit unique 2-character CJK bigrams
// suitable for PostgreSQL's `rag_cjk_bigrams(col) && ARRAY[?,?,...]::text[]`
// GIN index lookup. Standalone 2-char terms are prioritized before spread
// derived bigrams so short keywords are never truncated on long queries.
func extractCJKBigramArray(cjkTerms []string, limit int) []string {
	if limit <= 0 || len(cjkTerms) == 0 {
		return nil
	}
	standaloneSet := make(map[string]struct{})
	for _, s := range standaloneShortCJKTerms(cjkTerms) {
		if utf8.RuneCountInString(s) == 2 {
			standaloneSet[s] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(cjkTerms))
	var standaloneBigrams, derivedBigrams []string
	addBigram := func(bg string, isStandalone bool) {
		if utf8.RuneCountInString(bg) != 2 || bm25Stopwords[bg] {
			return
		}
		if _, dup := seen[bg]; dup {
			return
		}
		seen[bg] = struct{}{}
		if isStandalone {
			standaloneBigrams = append(standaloneBigrams, bg)
		} else {
			derivedBigrams = append(derivedBigrams, bg)
		}
	}
	for _, term := range cjkTerms {
		for _, seg := range splitScriptRuns(strings.ToLower(term)) {
			if !cjk.Contains(seg) {
				continue
			}
			n := utf8.RuneCountInString(seg)
			if n < 2 {
				continue
			}
			if n == 2 {
				_, isStandalone := standaloneSet[seg]
				addBigram(seg, isStandalone)
				continue
			}
			for _, bg := range cjk.Bigrams(seg) {
				addBigram(bg, false)
			}
		}
	}
	if len(standaloneBigrams)+len(derivedBigrams) <= limit {
		return append(standaloneBigrams, derivedBigrams...)
	}
	standaloneQuota := min(len(standaloneBigrams), limit)
	out := make([]string, 0, limit)
	out = append(out, spreadSelect(standaloneBigrams, standaloneQuota)...)
	out = append(out, spreadSelect(derivedBigrams, limit-len(out))...)
	return out
}

// escapeLikeContains wraps term in SQL LIKE substring wildcards (`%term%`)
// while escaping literal backslash, percent, and underscore characters for use
// with `ESCAPE '\'`.
func escapeLikeContains(term string) string {
	var b strings.Builder
	b.Grow(len(term) + 2)
	b.WriteByte('%')
	for _, r := range term {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('%')
	return b.String()
}

// buildFTSScoreAndMatch builds portable parameterized score and WHERE predicate
// SQL fragments using LIKE disjunctions for CJK terms (compatible with SQLite
// tests). PostgreSQL runtime queries use buildFTSScoreAndMatchForDialect with
// useBigramGIN=true to leverage migration 0069's GIN bigram array index.
func buildFTSScoreAndMatch(contentCol string, latinTerms, cjkTerms []string) (scoreExpr string, scoreArgs []any, matchExpr string, matchArgs []any) {
	return buildFTSScoreAndMatchForDialect(contentCol, latinTerms, cjkTerms, false)
}

func buildFTSScoreAndMatchForDialect(contentCol string, latinTerms, cjkTerms []string, useBigramGIN bool) (scoreExpr string, scoreArgs []any, matchExpr string, matchArgs []any) {
	return buildFTSScoreAndMatchForDialectWithMixed(contentCol, latinTerms, cjkTerms, nil, useBigramGIN)
}

func buildFTSScoreAndMatchForDialectWithMixed(contentCol string, latinTerms, cjkTerms, mixedLatinTerms []string, useBigramGIN bool) (scoreExpr string, scoreArgs []any, matchExpr string, matchArgs []any) {
	scoreCJK := boundFTSCJKTerms(cjkTerms, maxPostgresFTSCJKTerms)
	var (
		scoreParts []string
		matchParts []string
	)
	if len(latinTerms) > 0 {
		tsQuery := strings.Join(latinTerms, " | ")
		scoreParts = append(scoreParts, fmt.Sprintf("COALESCE(CAST(ts_rank_cd(to_tsvector('simple', %s), to_tsquery('simple', ?)) AS DOUBLE PRECISION), 0.0)", contentCol))
		scoreArgs = append(scoreArgs, tsQuery)

		matchParts = append(matchParts, fmt.Sprintf("to_tsvector('simple', %s) @@ to_tsquery('simple', ?)", contentCol))
		matchArgs = append(matchArgs, tsQuery)
	}

	// Unspaced mixed Latin+CJK tokens (e.g. "PostgreSQL数据库") may appear
	// adjacent to CJK characters in indexed documents where PostgreSQL's
	// 'simple' tokenizer keeps the entire run as one lexeme. Add bounded LIKE
	// substring predicates (indexed by pg_trgm for >=3-char terms) alongside
	// to_tsvector and CJK bigrams so the Latin token matches and scores cleanly.
	// On PostgreSQL (useBigramGIN=true), <3-char Latin terms yield 0 pg_trgm
	// trigrams and would defeat all GIN indexes if OR'd into WHERE; keep them
	// in scoreParts only (falling back to WHERE only if no other predicate exists).
	var fallbackMixedLatin []string
	if len(mixedLatinTerms) > 0 {
		capped := mixedLatinTerms
		if len(capped) > maxPostgresFTSMixedLatinTerms {
			capped = capped[:maxPostgresFTSMixedLatinTerms]
		}
		mixedScoreParts := make([]string, 0, len(capped))
		for _, term := range capped {
			pattern := escapeLikeContains(term)
			mixedScoreParts = append(mixedScoreParts, fmt.Sprintf(`CASE WHEN lower(%s) LIKE ? ESCAPE '\' THEN 1.0 ELSE 0.0 END`, contentCol))
			scoreArgs = append(scoreArgs, pattern)

			if !useBigramGIN || utf8.RuneCountInString(term) >= 3 {
				matchParts = append(matchParts, fmt.Sprintf(`lower(%s) LIKE ? ESCAPE '\'`, contentCol))
				matchArgs = append(matchArgs, pattern)
			} else {
				fallbackMixedLatin = append(fallbackMixedLatin, pattern)
			}
		}
		scoreParts = append(scoreParts, fmt.Sprintf("((%s) / %.1f)", strings.Join(mixedScoreParts, " + "), float64(len(capped))))
	}

	if len(scoreCJK) > 0 {
		hasShortCJK := false
		for _, term := range scoreCJK {
			if utf8.RuneCountInString(term) < 3 {
				hasShortCJK = true
				break
			}
		}

		cjkCaseParts := make([]string, 0, len(scoreCJK))
		totalWeight := 0.0
		for _, term := range scoreCJK {
			n := utf8.RuneCountInString(term)
			weight := 1.0
			if n > 3 || (n == 3 && hasShortCJK) {
				weight = 2.0
			}
			totalWeight += weight
			pattern := escapeLikeContains(term)
			cjkCaseParts = append(cjkCaseParts, fmt.Sprintf(`CASE WHEN lower(%s) LIKE ? ESCAPE '\' THEN %.1f ELSE 0.0 END`, contentCol, weight))
			scoreArgs = append(scoreArgs, pattern)
		}

		if useBigramGIN {
			bigrams := extractCJKBigramArray(cjkTerms, maxPostgresFTSBigramArray)
			if len(bigrams) > 0 {
				placeholders := strings.Repeat("?,", len(bigrams)-1) + "?"
				matchParts = append(matchParts, fmt.Sprintf("rag_cjk_bigrams(%s) && ARRAY[%s]::text[]", contentCol, placeholders))
				for _, bg := range bigrams {
					matchArgs = append(matchArgs, bg)
				}
				// Ensure every bigram accepted by the GIN WHERE predicate also
				// contributes a non-zero base score so long-query GIN matches
				// outside the 16-slot LIKE scoring list never score 0.0 and
				// get dropped under Threshold > 0.
				baseWeight := 1.0
				totalWeight += baseWeight
				cjkCaseParts = append(cjkCaseParts, fmt.Sprintf("CASE WHEN rag_cjk_bigrams(%s) && ARRAY[%s]::text[] THEN %.1f ELSE 0.0 END", contentCol, placeholders, baseWeight))
				for _, bg := range bigrams {
					scoreArgs = append(scoreArgs, bg)
				}
			} else if len(matchParts) == 0 {
				// Strictly 1-character CJK query with 0 bigrams and no other
				// GIN-indexable predicates falls back to LIKE.
				for _, term := range scoreCJK {
					matchParts = append(matchParts, fmt.Sprintf(`lower(%s) LIKE ? ESCAPE '\'`, contentCol))
					matchArgs = append(matchArgs, escapeLikeContains(term))
				}
			}
		} else {
			for _, term := range scoreCJK {
				matchParts = append(matchParts, fmt.Sprintf(`lower(%s) LIKE ? ESCAPE '\'`, contentCol))
				matchArgs = append(matchArgs, escapeLikeContains(term))
			}
		}
		scoreParts = append(scoreParts, fmt.Sprintf("((%s) / %.1f)", strings.Join(cjkCaseParts, " + "), totalWeight))
	}

	if len(matchParts) == 0 && len(fallbackMixedLatin) > 0 {
		for _, pattern := range fallbackMixedLatin {
			matchParts = append(matchParts, fmt.Sprintf(`lower(%s) LIKE ? ESCAPE '\'`, contentCol))
			matchArgs = append(matchArgs, pattern)
		}
	}

	if len(scoreParts) == 1 {
		scoreExpr = scoreParts[0]
	} else {
		scoreExpr = "(" + strings.Join(scoreParts, " + ") + ")"
	}
	matchExpr = strings.Join(matchParts, " OR ")
	return scoreExpr, scoreArgs, matchExpr, matchArgs
}

func uniqueNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// standaloneShortCJKTerms returns <3-rune CJK terms that were omitted from the
// primary pg_trgm WHERE clause because at least one >=3-rune CJK term was also
// present, excluding short terms that are already substrings of a >=3-rune term.
func standaloneShortCJKTerms(cjkTerms []string) []string {
	var indexable, short []string
	for _, term := range cjkTerms {
		if utf8.RuneCountInString(term) >= 3 {
			indexable = append(indexable, term)
		} else {
			short = append(short, term)
		}
	}
	if len(indexable) == 0 || len(short) == 0 {
		return nil
	}
	var standalone []string
	for _, s := range short {
		covered := false
		for _, longTerm := range indexable {
			if strings.Contains(longTerm, s) {
				covered = true
				break
			}
		}
		if !covered {
			standalone = append(standalone, s)
		}
	}
	return standalone
}
