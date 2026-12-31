package search

import (
	"context"
	"fmt"
	"sort"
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
// are matched and scored via weighted `lower(...) LIKE ? ESCAPE '\'` disjunctions
// over the whole run and its bigrams (accelerated by the `pg_trgm` GIN indexes
// in migration 0064 and portable to SQLite tests).
type PostgresFTSSearcher struct {
	db *gorm.DB
}

func NewPostgresFTSSearcher(db *gorm.DB) *PostgresFTSSearcher {
	return &PostgresFTSSearcher{db: db}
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
	latinTerms, cjkTerms := extractFTSTerms(request.Query)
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

	cjkTerms = boundFTSCJKTerms(cjkTerms, maxPostgresFTSCJKTerms)
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("c.content", latinTerms, cjkTerms)

	runChunkQuery := func(whereExpr string, whereArgs []any) ([]ports.Hit, error) {
		var extraFilters strings.Builder
		args := make([]any, 0, len(scoreArgs)+len(whereArgs)+len(folderArgs)+8)
		args = append(args, scoreArgs...)
		args = append(args, request.TenantID, kbIDs, status.EvidenceReady, status.EvidenceReady)
		args = append(args, whereArgs...)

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

		query := fmt.Sprintf(postgresFTSChunkQueryTemplate, scoreExpr, whereExpr, extraFilters.String())

		var out []ports.Hit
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
				out = append(out, hit)
			}
			return rows.Err()
		})
		return out, err
	}

	hits, err := runChunkQuery(matchExpr, matchArgs)
	if err != nil {
		return nil, err
	}
	// Primary query omits 2-char CJK LIKE terms from WHERE whenever any >=3-rune
	// CJK term is present so PostgreSQL stays on the pg_trgm GIN index. When the
	// primary recall underfills TopK and independent 2-char CJK words (not
	// substrings of any >=3-rune term, e.g. "预算" in "预算 知识库架构") were
	// dropped, run one bounded fallback scoped to the same tenant/KB/ACL/tags
	// and merge by exact full-query score.
	if len(hits) < request.TopK {
		if shortFallback := standaloneShortCJKTerms(cjkTerms); len(shortFallback) > 0 {
			_, _, fbMatchExpr, fbMatchArgs := buildFTSScoreAndMatch("c.content", nil, shortFallback)
			fbHits, fbErr := runChunkQuery(fbMatchExpr, fbMatchArgs)
			if fbErr != nil {
				return nil, fbErr
			}
			hits = mergeChunkHits(hits, fbHits, request.TopK)
		}
	}
	return hits, nil
}

// SearchKnowledgeKeyword runs standard PostgreSQL/openGauss/KingbaseES FTS and
// CJK recall over published Knowledge Index records inside tenantdb.InTx.
func (s *PostgresFTSSearcher) SearchKnowledgeKeyword(ctx context.Context, tenantID, kbID, query string, limit int) ([]KnowledgeKeywordHit, error) {
	latinTerms, cjkTerms := extractFTSTerms(query)
	if (len(latinTerms) == 0 && len(cjkTerms) == 0) || strings.TrimSpace(kbID) == "" || limit <= 0 {
		return nil, nil
	}
	if strings.TrimSpace(tenantID) == "" {
		return nil, fmt.Errorf("knowledge postgres_fts recall: tenant id is required")
	}
	if s.db == nil {
		return nil, fmt.Errorf("knowledge postgres_fts recall: database is not configured")
	}

	cjkTerms = boundFTSCJKTerms(cjkTerms, maxPostgresFTSCJKTerms)
	scoreExpr, scoreArgs, matchExpr, matchArgs := buildFTSScoreAndMatch("k.content", latinTerms, cjkTerms)

	runKnowledgeQuery := func(whereExpr string, whereArgs []any) ([]KnowledgeKeywordHit, error) {
		args := make([]any, 0, len(scoreArgs)+len(whereArgs)+5)
		args = append(args, scoreArgs...)
		args = append(args, tenantID, kbID, status.Published)
		args = append(args, whereArgs...)
		args = append(args, limit)

		sqlQuery := fmt.Sprintf(postgresFTSKnowledgeQueryTemplate, scoreExpr, whereExpr)

		var out []KnowledgeKeywordHit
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
				out = append(out, hit)
			}
			return rows.Err()
		})
		return out, err
	}

	hits, err := runKnowledgeQuery(matchExpr, matchArgs)
	if err != nil {
		return nil, err
	}
	if len(hits) < limit {
		if shortFallback := standaloneShortCJKTerms(cjkTerms); len(shortFallback) > 0 {
			_, _, fbMatchExpr, fbMatchArgs := buildFTSScoreAndMatch("k.content", nil, shortFallback)
			fbHits, fbErr := runKnowledgeQuery(fbMatchExpr, fbMatchArgs)
			if fbErr != nil {
				return nil, fbErr
			}
			hits = mergeKnowledgeHits(hits, fbHits, limit)
		}
	}
	return hits, nil
}

// extractFTSTerms partitions user input into sanitized Latin/alphanumeric terms
// (suitable for PostgreSQL `to_tsquery('simple', ...)`) and CJK runs/bigrams
// (suitable for `lower(...) LIKE ? ESCAPE '\'`). Mixed tokens such as "PostgreSQL数据库"
// are split along script boundaries so Latin words are never fragmented into
// 2-character ASCII bigrams.
func extractFTSTerms(query string) (latinTerms, cjkTerms []string) {
	seen := make(map[string]bool)
	total := 0

	addLatin := func(term string) bool {
		if total >= maxBM25QueryTerms {
			return false
		}
		clean := sanitizeTSQueryLexeme(term)
		if clean == "" || bm25Reserved[clean] || bm25Stopwords[clean] || seen[clean] {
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

	for _, token := range bm25TokenPattern.FindAllString(query, -1) {
		if total >= maxBM25QueryTerms {
			break
		}
		lowered := strings.ToLower(token)
		if !cjk.Contains(lowered) {
			if !addLatin(lowered) {
				break
			}
			continue
		}
		for _, segment := range splitScriptRuns(lowered) {
			if total >= maxBM25QueryTerms {
				break
			}
			if !cjk.Contains(segment) {
				if !addLatin(segment) {
					break
				}
				continue
			}
			if !addCJK(segment) {
				break
			}
			for _, trigram := range cjkTrigrams(segment) {
				if !addCJK(trigram) {
					break
				}
			}
		}
	}
	return latinTerms, cjkTerms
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

const maxPostgresFTSCJKTerms = 16

// boundFTSCJKTerms caps the number of CJK LIKE predicates emitted into SQL
// so long CJK queries do not evaluate 64 redundant substring scans per row.
// Whole CJK runs (> 3 runes, 2x weight) are kept first, followed by evenly
// distributed 3-char pg_trgm-indexable trigrams, then strictly short (<=2 rune)
// terms.
func boundFTSCJKTerms(cjkTerms []string, limit int) []string {
	if limit <= 0 || len(cjkTerms) <= limit {
		return cjkTerms
	}
	var (
		runs     []string
		trigrams []string
		shorts   []string
	)
	for _, term := range cjkTerms {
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
	for _, run := range runs {
		add(run)
	}
	addSpread := func(items []string) {
		remaining := limit - len(selected)
		if remaining <= 0 || len(items) == 0 {
			return
		}
		if len(items) <= remaining {
			for _, item := range items {
				add(item)
			}
			return
		}
		for i := 0; i < remaining; i++ {
			idx := (i * len(items)) / remaining
			add(items[idx])
		}
	}
	addSpread(trigrams)
	addSpread(shorts)
	return selected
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

// buildFTSScoreAndMatch builds parameterized score and WHERE predicate SQL
// fragments for contentCol (strictly a trusted internal column reference such
// as "c.content" or "k.content").
func buildFTSScoreAndMatch(contentCol string, latinTerms, cjkTerms []string) (scoreExpr string, scoreArgs []any, matchExpr string, matchArgs []any) {
	cjkTerms = boundFTSCJKTerms(cjkTerms, maxPostgresFTSCJKTerms)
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

	if len(cjkTerms) > 0 {
		var indexableCJK, shortCJK []string
		for _, term := range cjkTerms {
			if utf8.RuneCountInString(term) >= 3 {
				indexableCJK = append(indexableCJK, term)
			} else {
				shortCJK = append(shortCJK, term)
			}
		}
		// Keep pg_trgm GIN index active: whenever any >=3-rune CJK term exists,
		// emit ONLY >=3-rune patterns into the WHERE OR disjunction so a 2-char
		// LIKE cannot force a full-table Seq Scan. Fall back to 2-char LIKE in
		// WHERE only when the CJK query has strictly <3-rune segments (e.g. "预算").
		matchCJK := indexableCJK
		if len(matchCJK) == 0 {
			matchCJK = shortCJK
		}

		cjkCaseParts := make([]string, 0, len(cjkTerms))
		totalWeight := 0.0
		for _, term := range cjkTerms {
			n := utf8.RuneCountInString(term)
			weight := 1.0
			if n > 3 || (n == 3 && len(shortCJK) > 0) {
				weight = 2.0
			}
			totalWeight += weight
			pattern := escapeLikeContains(term)
			cjkCaseParts = append(cjkCaseParts, fmt.Sprintf(`CASE WHEN lower(%s) LIKE ? ESCAPE '\' THEN %.1f ELSE 0.0 END`, contentCol, weight))
			scoreArgs = append(scoreArgs, pattern)
		}
		for _, term := range matchCJK {
			pattern := escapeLikeContains(term)
			matchParts = append(matchParts, fmt.Sprintf(`lower(%s) LIKE ? ESCAPE '\'`, contentCol))
			matchArgs = append(matchArgs, pattern)
		}
		scoreParts = append(scoreParts, fmt.Sprintf("((%s) / %.1f)", strings.Join(cjkCaseParts, " + "), totalWeight))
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

func mergeChunkHits(primary, fallback []ports.Hit, limit int) []ports.Hit {
	if len(fallback) == 0 {
		return primary
	}
	seen := make(map[string]struct{}, len(primary)+len(fallback))
	merged := make([]ports.Hit, 0, len(primary)+len(fallback))
	for _, h := range primary {
		seen[h.ChunkID] = struct{}{}
		merged = append(merged, h)
	}
	for _, h := range fallback {
		if _, dup := seen[h.ChunkID]; dup {
			continue
		}
		seen[h.ChunkID] = struct{}{}
		merged = append(merged, h)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		return merged[i].ChunkID < merged[j].ChunkID
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	for i := range merged {
		merged[i].Rank = i + 1
	}
	return merged
}

func mergeKnowledgeHits(primary, fallback []KnowledgeKeywordHit, limit int) []KnowledgeKeywordHit {
	if len(fallback) == 0 {
		return primary
	}
	seen := make(map[string]struct{}, len(primary)+len(fallback))
	merged := make([]KnowledgeKeywordHit, 0, len(primary)+len(fallback))
	for _, h := range primary {
		seen[h.PageID] = struct{}{}
		merged = append(merged, h)
	}
	for _, h := range fallback {
		if _, dup := seen[h.PageID]; dup {
			continue
		}
		seen[h.PageID] = struct{}{}
		merged = append(merged, h)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		return merged[i].PageID < merged[j].PageID
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}
