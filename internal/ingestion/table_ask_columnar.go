package ingestion

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

type rangeFilterKind int

const (
	rangeFilterInvalid rangeFilterKind = iota
	rangeFilterNumber
	rangeFilterDate
	rangeFilterTimestamp
)

var (
	isoDatePattern      = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	isoTimestampPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?$`)
)

func parseRangeFilterValue(raw string) (rangeFilterKind, float64, string) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return rangeFilterInvalid, 0, ""
	}
	if number, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(number) && !math.IsInf(number, 0) {
		return rangeFilterNumber, number, value
	}
	if isoDatePattern.MatchString(value) {
		if _, err := time.Parse("2006-01-02", value); err == nil {
			return rangeFilterDate, 0, value
		}
		return rangeFilterInvalid, 0, ""
	}
	if isoTimestampPattern.MatchString(value) {
		layout := "2006-01-02 15:04:05.999999"
		if value[10] == 'T' {
			layout = "2006-01-02T15:04:05.999999"
		}
		if _, err := time.Parse(layout, value); err == nil {
			return rangeFilterTimestamp, 0, value
		}
		return rangeFilterInvalid, 0, ""
	}
	return rangeFilterInvalid, 0, ""
}

func quoteSQL(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// numericSQL strips common currency symbols, thousands separators, percent
// signs, and whitespace (and normalizes accounting parentheses like "($1,234.50)"
// to "-1234.50") before TRY_CAST(... AS DOUBLE) so formatted numeric cells
// aggregate and sort accurately in DuckDB.
func numericSQL(quotedColumn string) string {
	cleaned := `REGEXP_REPLACE(CAST(` + quotedColumn + ` AS VARCHAR), '[$,，¥￥€£%元 \t\r\n]+', '', 'g')`
	signed := `REGEXP_REPLACE(` + cleaned + `, '^\(([0-9]+(?:\.[0-9]+)?)\)$', '-\1')`
	return "TRY_CAST(" + signed + " AS DOUBLE)"
}

func (s *Service) columnarTable(asset models.TableAsset) bool {
	return s != nil && s.tables != nil && strings.TrimSpace(asset.StorageURI) != ""
}

func escapeLikeValue(value string) string {
	replacer := strings.NewReplacer(`!`, `!!`, `%`, `!%`, `_`, `!_`)
	return replacer.Replace(value)
}

func resolveSQLColumn(header, sqlColumns []string, requested string) (string, bool) {
	if requested == "" {
		return "", false
	}
	for pos, raw := range header {
		if pos < len(sqlColumns) && raw == requested {
			return sqlColumns[pos], true
		}
	}
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		return "", false
	}
	for _, name := range sqlColumns {
		if strings.EqualFold(name, trimmed) {
			return name, true
		}
	}
	for pos, raw := range header {
		if pos < len(sqlColumns) && strings.EqualFold(strings.TrimSpace(raw), trimmed) {
			return sqlColumns[pos], true
		}
	}
	return "", false
}

func columnarWhere(header []string, filters []TableFilter) (string, []any, error) {
	columns := tableqa.SQLColumnNames(header)
	clauses := make([]string, 0, len(filters))
	params := make([]any, 0, len(filters))
	for _, filter := range filters {
		resolved, ok := resolveSQLColumn(header, columns, filter.Column)
		if !ok {
			return "", nil, fmt.Errorf("filter column %q is not in the table header", filter.Column)
		}
		column := quoteSQL(resolved)
		value := strings.TrimSpace(filter.Value)
		switch strings.ToLower(strings.TrimSpace(filter.Op)) {
		case "eq":
			clauses = append(clauses, "CAST("+column+" AS VARCHAR) = ?")
			params = append(params, value)
		case "ne":
			clauses = append(clauses, "CAST("+column+" AS VARCHAR) <> ?")
			params = append(params, value)
		case "contains":
			clauses = append(clauses, "LOWER(CAST("+column+" AS VARCHAR)) LIKE ? ESCAPE '!'")
			params = append(params, "%"+escapeLikeValue(strings.ToLower(value))+"%")
		case "gt", "gte", "lt", "lte":
			operator := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[strings.ToLower(strings.TrimSpace(filter.Op))]
			kind, number, normalized := parseRangeFilterValue(value)
			switch kind {
			case rangeFilterNumber:
				clauses = append(clauses, numericSQL(column)+" "+operator+" ?")
				params = append(params, number)
			case rangeFilterDate:
				clauses = append(clauses, "TRY_CAST(CAST("+column+" AS VARCHAR) AS DATE) "+operator+" CAST(? AS DATE)")
				params = append(params, normalized)
			case rangeFilterTimestamp:
				clauses = append(clauses, "TRY_CAST(CAST("+column+" AS VARCHAR) AS TIMESTAMP) "+operator+" CAST(? AS TIMESTAMP)")
				params = append(params, normalized)
			default:
				return "", nil, fmt.Errorf("range filter %q must be a finite number or ISO-8601 date/timestamp", value)
			}
		default:
			return "", nil, fmt.Errorf("unsupported filter op %q", filter.Op)
		}
	}
	return strings.Join(clauses, " AND "), params, nil
}

const maxColumnarConcatColumns = 128

func unusedSearchTextAlias(columns []string) string {
	used := make(map[string]struct{}, len(columns)+1)
	used["__row_number"] = struct{}{}
	for _, col := range columns {
		used[strings.ToLower(col)] = struct{}{}
	}
	candidate := "__rag_search_text"
	for suffix := 2; ; suffix++ {
		if _, exists := used[strings.ToLower(candidate)]; !exists {
			return candidate
		}
		candidate = fmt.Sprintf("__rag_search_text_%d", suffix)
	}
}

type columnarLookupPlan struct {
	LookupSQL   string
	LookupArgs  []any
	CountSQL    string
	CountArgs   []any
	CTEPrefix   string
	SourceTable string
	Where       string
	SearchAlias string
	ColumnCount int
}

func prioritizeLookupTokens(header, tokens []string, maxTokens int) []string {
	if maxTokens <= 0 || len(tokens) == 0 {
		return nil
	}
	exactHeaders := make(map[string]struct{}, len(header)*2)
	headerSegments := make(map[string]struct{}, len(header)*4)
	addHeader := func(raw string) {
		trimmed := strings.ToLower(strings.TrimSpace(raw))
		if trimmed == "" {
			return
		}
		exactHeaders[trimmed] = struct{}{}
		for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if len([]rune(seg)) >= 2 {
				headerSegments[seg] = struct{}{}
			}
		}
	}
	for _, h := range header {
		addHeader(h)
	}
	for _, col := range tableqa.SQLColumnNames(header) {
		addHeader(col)
	}
	matchesHeader := func(tok string) bool {
		norm := strings.ToLower(strings.TrimSpace(tok))
		if len([]rune(norm)) < 2 {
			return false
		}
		if _, ok := exactHeaders[norm]; ok {
			return true
		}
		if _, ok := headerSegments[norm]; ok {
			return true
		}
		return false
	}
	hasHan := func(tok string) bool {
		for _, r := range tok {
			if unicode.Is(unicode.Han, r) {
				return true
			}
		}
		return false
	}
	isIdentifier := func(tok string) bool {
		if hasHan(tok) {
			return false
		}
		norm := strings.ToLower(strings.TrimSpace(tok))
		if _, isExactHeader := exactHeaders[norm]; isExactHeader {
			return false
		}
		if strings.ContainsAny(norm, "-_") {
			return true
		}
		for _, r := range norm {
			if unicode.IsDigit(r) {
				return true
			}
		}
		return false
	}

	var (
		identBucket  []string
		alnumBucket  []string
		otherBucket  []string
		headerBucket []string
	)
	for _, tok := range tokens {
		switch {
		case isIdentifier(tok):
			identBucket = append(identBucket, tok)
		case matchesHeader(tok):
			headerBucket = append(headerBucket, tok)
		case !hasHan(tok):
			alnumBucket = append(alnumBucket, tok)
		default:
			otherBucket = append(otherBucket, tok)
		}
	}
	ordered := make([]string, 0, len(tokens))
	ordered = append(ordered, identBucket...)
	ordered = append(ordered, alnumBucket...)
	ordered = append(ordered, otherBucket...)
	ordered = append(ordered, headerBucket...)
	if len(ordered) > maxTokens {
		ordered = ordered[:maxTokens]
	}
	return ordered
}

func buildColumnarLookupPlan(header []string, question, whereFilters string, filterParams []any, maxTokens, limit int) columnarLookupPlan {
	plainWhere := combineWhere(whereFilters)
	plainPlan := func() columnarLookupPlan {
		return columnarLookupPlan{
			LookupSQL:   "SELECT * FROM t" + plainWhere + " ORDER BY __row_number LIMIT " + strconv.Itoa(limit),
			LookupArgs:  append([]any(nil), filterParams...),
			CountSQL:    "SELECT COUNT(*) AS value FROM t" + plainWhere,
			CountArgs:   append([]any(nil), filterParams...),
			SourceTable: "t",
			Where:       plainWhere,
		}
	}
	if maxTokens <= 0 {
		return plainPlan()
	}
	tokens := prioritizeLookupTokens(header, tableqa.Tokens(question), maxTokens)
	columns := tableqa.SQLColumnNames(header)
	if len(tokens) == 0 || len(columns) == 0 {
		return plainPlan()
	}

	searchAlias := unusedSearchTextAlias(columns)
	whereClauses := make([]string, 0, len(tokens))
	keywordParams := make([]any, 0, len(tokens))
	orderParts := make([]string, 0, len(tokens))
	scoreParams := make([]any, 0, len(tokens))
	for _, token := range tokens {
		pattern := "%" + escapeLikeValue(token) + "%"
		whereClauses = append(whereClauses, searchAlias+" LIKE ? ESCAPE '!'")
		keywordParams = append(keywordParams, pattern)
		orderParts = append(orderParts, "CASE WHEN "+searchAlias+" LIKE ? ESCAPE '!' THEN 1 ELSE 0 END")
		scoreParams = append(scoreParams, pattern)
	}
	whereKeyword := "(" + strings.Join(whereClauses, " OR ") + ")"
	scoreOrder := "(" + strings.Join(orderParts, " + ") + ") DESC"
	where := combineWhere(whereFilters, whereKeyword)
	order := scoreOrder + ", __row_number"

	cteOpen := "WITH __s AS (SELECT *, LOWER(concat_ws(' ', "
	cteClose := ")) AS " + searchAlias + " FROM t) "
	lookupTail := "SELECT * EXCLUDE (" + searchAlias + ") FROM __s" + where + " ORDER BY " + order + " LIMIT " + strconv.Itoa(limit)
	countTail := "SELECT COUNT(*) AS value FROM __s" + where
	maxTailLen := len(lookupTail)
	if len(countTail) > maxTailLen {
		maxTailLen = len(countTail)
	}
	colBudget := maxTableSQLLength - len(cteOpen) - len(cteClose) - maxTailLen

	var colList strings.Builder
	included := 0
	for _, column := range columns {
		if included >= maxColumnarConcatColumns {
			break
		}
		quoted := quoteSQL(column)
		addLen := len(quoted)
		if included > 0 {
			addLen += 2
		}
		if colList.Len()+addLen > colBudget {
			break
		}
		if included > 0 {
			colList.WriteString(", ")
		}
		colList.WriteString(quoted)
		included++
	}
	if included == 0 {
		return plainPlan()
	}

	ctePrefix := cteOpen + colList.String() + cteClose
	countArgs := append(append([]any{}, filterParams...), keywordParams...)
	lookupArgs := append(append([]any{}, countArgs...), scoreParams...)
	return columnarLookupPlan{
		LookupSQL:   ctePrefix + lookupTail,
		LookupArgs:  lookupArgs,
		CountSQL:    ctePrefix + countTail,
		CountArgs:   countArgs,
		CTEPrefix:   ctePrefix,
		SourceTable: "__s",
		Where:       where,
		SearchAlias: searchAlias,
		ColumnCount: included,
	}
}

func columnarKeywordClause(header []string, question string) (string, []any, string, []any) {
	return columnarKeywordClauseWithLimit(header, question, 8)
}

func columnarKeywordClauseWithLimit(header []string, question string, maxTokens int) (string, []any, string, []any) {
	if maxTokens <= 0 {
		return "", nil, "", nil
	}
	tokens := prioritizeLookupTokens(header, tableqa.Tokens(question), maxTokens)
	columns := tableqa.SQLColumnNames(header)
	if len(tokens) == 0 || len(columns) == 0 {
		return "", nil, "", nil
	}
	if len(columns) > maxColumnarConcatColumns {
		columns = columns[:maxColumnarConcatColumns]
	}
	quoted := make([]string, 0, len(columns))
	for _, column := range columns {
		quoted = append(quoted, quoteSQL(column))
	}
	expression := "LOWER(concat_ws(' ', " + strings.Join(quoted, ", ") + "))"
	whereClauses := make([]string, 0, len(tokens))
	whereParams := make([]any, 0, len(tokens))
	orderParts := make([]string, 0, len(tokens))
	orderParams := make([]any, 0, len(tokens))
	for _, token := range tokens {
		pattern := "%" + escapeLikeValue(token) + "%"
		whereClauses = append(whereClauses, expression+" LIKE ? ESCAPE '!'")
		whereParams = append(whereParams, pattern)
		orderParts = append(orderParts, "CASE WHEN "+expression+" LIKE ? ESCAPE '!' THEN 1 ELSE 0 END")
		orderParams = append(orderParams, pattern)
	}
	return "(" + strings.Join(whereClauses, " OR ") + ")", whereParams, "(" + strings.Join(orderParts, " + ") + ") DESC", orderParams
}

func combineWhere(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			kept = append(kept, part)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(kept, " AND ")
}

func (s *Service) columnarCount(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, where string, params []any) (int64, error) {
	return s.columnarCountSQL(ctx, principal, knowledgeBaseID, asset, "SELECT COUNT(*) AS value FROM t"+where, params)
}

func (s *Service) columnarCountSQL(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, sql string, params []any) (int64, error) {
	result, err := s.QueryTableSQL(ctx, principal, knowledgeBaseID, TableSQLQuery{
		AssetID: asset.ID, SQL: sql, Params: params, Limit: 1,
	})
	if err != nil {
		return 0, err
	}
	if len(result.Rows) > 0 && len(result.Rows[0]) > 0 {
		if value, ok := numericCell(result.Rows[0][0]); ok {
			return int64(value), nil
		}
	}
	return 0, nil
}

func (s *Service) executeColumnarSQL(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, sql string, params []any, preview bool, limit int) (TableSQLResult, error) {
	return s.QueryTableSQL(ctx, principal, knowledgeBaseID, TableSQLQuery{
		AssetID: asset.ID, SQL: sql, Params: params, Preview: preview, Limit: limit,
	})
}

func columnarRows(header []string, result TableSQLResult) []TableRowView {
	names := tableqa.SQLColumnNames(header)
	positions := make(map[string]int, len(result.Columns))
	for index, column := range result.Columns {
		positions[strings.ToLower(column.Name)] = index
	}
	rowNumberIndex, hasRowNumber := positions[strings.ToLower("__row_number")]
	cellsIndex := make([]int, len(header))
	for index, name := range names {
		cellsIndex[index] = -1
		if position, ok := positions[strings.ToLower(name)]; ok {
			cellsIndex[index] = position
		}
	}
	rows := make([]TableRowView, 0, len(result.Rows))
	for _, values := range result.Rows {
		cells := make(map[string]string, len(header))
		for index, column := range header {
			position := cellsIndex[index]
			if position < 0 || position >= len(values) {
				continue
			}
			if values[position] != nil {
				cells[column] = fmt.Sprint(values[position])
			}
		}
		rowNumber := 0
		if hasRowNumber && rowNumberIndex < len(values) {
			if parsed, ok := numericCell(values[rowNumberIndex]); ok {
				rowNumber = int(parsed)
			}
		}
		rows = append(rows, TableRowView{RowNumber: rowNumber, Cells: cells})
	}
	return rows
}

func numericCell(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func (s *Service) askTableColumnar(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, header []string, plan tableqa.Classification, input TableAskInput) (TableAskResult, error) {
	if plan.NeedsColumn {
		return TableAskResult{}, apperror.Invalidf("table_column_required: the question does not name a numeric column")
	}
	if plan.Operation == tableqa.OpRows {
		return s.lookupColumnar(ctx, principal, knowledgeBaseID, asset, header, input, plan)
	}
	columnar := TableAskSQLPlan{
		Operation: plan.Operation, Column: plan.Column, Filters: input.Filters,
		OrderBy: plan.Column, Desc: plan.Desc, Limit: plan.TopN, Confidence: 1,
	}
	return s.runColumnarPlan(ctx, principal, knowledgeBaseID, asset, header, columnar, nil)
}

func (s *Service) lookupColumnar(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, header []string, input TableAskInput, plan tableqa.Classification) (TableAskResult, error) {
	whereFilters, filterParams, err := columnarWhere(header, input.Filters)
	if err != nil {
		return TableAskResult{}, err
	}
	// Each keyword token contributes 2 SQL parameters (WHERE LIKE + ORDER BY score),
	// so cap tokens against remaining parameter budget to never exceed maxTableSQLParams.
	maxKeywordTokens := (maxTableSQLParams - len(filterParams)) / 2
	if maxKeywordTokens > 8 {
		maxKeywordTokens = 8
	}
	if maxKeywordTokens < 0 {
		maxKeywordTokens = 0
	}
	limit := normalizeLimit(input.Limit, 20, 200)
	lookup := buildColumnarLookupPlan(header, input.Question, whereFilters, filterParams, maxKeywordTokens, limit)
	result, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, lookup.LookupSQL, lookup.LookupArgs, false, limit)
	if err != nil {
		return TableAskResult{}, err
	}
	rows := columnarRows(header, result)
	tokens := tableqa.Tokens(input.Question)
	type scoredRow struct {
		row   TableRowView
		score int
	}
	scored := make([]scoredRow, 0, len(rows))
	for _, row := range rows {
		score := rowKeywordScore(tokens, row.Cells)
		if score > 0 {
			scored = append(scored, scoredRow{row: row, score: score})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].row.RowNumber < scored[j].row.RowNumber
	})
	answer := TableAskResult{
		Route: plan.Route, Operation: tableqa.OpRows, Confidence: plan.Confidence, MatchedRules: plan.MatchedRules,
		AssetID: asset.ID, DocumentID: asset.DocumentID, Sheet: asset.Sheet, Header: header,
		TotalRows: asset.RowCount, SourceRows: asset.TotalRows, IndexMode: asset.IndexMode,
		StorageMode: asset.StorageMode, ParseStatus: asset.ParseStatus, Truncated: asset.Truncated,
		Rows: []TableRowView{},
	}
	count, err := s.columnarCountSQL(ctx, principal, knowledgeBaseID, asset, lookup.CountSQL, lookup.CountArgs)
	if err != nil {
		return TableAskResult{}, err
	}
	answer.MatchedRows = int(count)
	for index, item := range scored {
		if index >= limit {
			break
		}
		answer.Rows = append(answer.Rows, item.row)
	}
	if len(answer.Rows) == 0 {
		actualRows := max(int64(asset.RowCount), asset.TotalRows, asset.MaterializedRows)
		if !asset.Truncated && actualRows > 0 && actualRows <= int64(limit) {
			var fallbackRows []TableRowView
			if lookup.SourceTable == "t" {
				fallbackRows = rows
			} else {
				var fbErr error
				fallbackRows, fbErr = s.columnarSampleRows(ctx, principal, knowledgeBaseID, asset, header, combineWhere(whereFilters), filterParams, limit)
				if fbErr != nil {
					return TableAskResult{}, fbErr
				}
			}
			if len(fallbackRows) > 0 {
				answer.Rows = fallbackRows
				answer.MatchedRows = len(fallbackRows)
				answer.Notes = append(answer.Notes, "no row matched the question keywords; returned all rows from small table for full context")
				return answer, nil
			}
		}
		answer.Notes = append(answer.Notes, "no row matched the question keywords")
	}
	return answer, nil
}

func (s *Service) columnarSampleRows(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, header []string, where string, params []any, limit int) ([]TableRowView, error) {
	if limit <= 0 {
		limit = 10
	}
	sql := "SELECT * FROM t" + where + " ORDER BY __row_number LIMIT " + strconv.Itoa(limit)
	result, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, sql, params, false, limit)
	if err != nil {
		return nil, err
	}
	return columnarRows(header, result), nil
}

func formatGroupedCellValue(value any) string {
	if value == nil {
		return ""
	}
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return ""
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case float32:
		v := float64(typed)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return ""
		}
		return strconv.FormatFloat(v, 'f', -1, 32)
	default:
		return fmt.Sprint(value)
	}
}

func groupedColumnarRows(header, groupBy []string, offset int, result TableSQLResult) []TableRowView {
	sqlCols := tableqa.SQLColumnNames(header)
	positions := make(map[string]int, len(result.Columns))
	for index, column := range result.Columns {
		positions[strings.ToLower(column.Name)] = index
	}
	groupIndexes := make([]int, len(groupBy))
	for i, rawGroup := range groupBy {
		groupIndexes[i] = -1
		if resolved, ok := resolveSQLColumn(header, sqlCols, rawGroup); ok {
			if pos, exists := positions[strings.ToLower(resolved)]; exists {
				groupIndexes[i] = pos
			}
		}
		if groupIndexes[i] < 0 && i < len(result.Columns) {
			groupIndexes[i] = i
		}
	}
	metricIdx, hasMetric := positions["metric_value"]
	rowCountIdx, hasRowCount := positions["row_count"]

	rows := make([]TableRowView, 0, len(result.Rows))
	for idx, values := range result.Rows {
		cells := make(map[string]string, len(groupBy)+2)
		for i, groupName := range groupBy {
			pos := groupIndexes[i]
			if pos >= 0 && pos < len(values) && values[pos] != nil {
				cells[groupName] = formatGroupedCellValue(values[pos])
			} else {
				cells[groupName] = ""
			}
		}
		if hasMetric && metricIdx < len(values) {
			cells["metric_value"] = formatGroupedCellValue(values[metricIdx])
		}
		if hasRowCount && rowCountIdx < len(values) {
			cells["row_count"] = formatGroupedCellValue(values[rowCountIdx])
		}
		rows = append(rows, TableRowView{RowNumber: offset + idx + 1, Cells: cells})
	}
	return rows
}

func (s *Service) runColumnarPlan(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, header []string, plan TableAskSQLPlan, precomputedCount *int64) (TableAskResult, error) {
	compiled, err := compileColumnarPlan(header, plan)
	if err != nil {
		return TableAskResult{}, err
	}
	answer := TableAskResult{
		Route: tableqa.RouteAggregate, Operation: plan.Operation, Confidence: plan.Confidence,
		MatchedRules: []string{"table_sql"}, AssetID: asset.ID, DocumentID: asset.DocumentID,
		Sheet: asset.Sheet, Header: header, Column: plan.Column,
		GroupBy: append([]string(nil), plan.GroupBy...), TopN: compiled.Limit, Offset: plan.Offset, Desc: plan.Desc,
		TotalRows: asset.RowCount, SourceRows: asset.TotalRows, IndexMode: asset.IndexMode,
		StorageMode: asset.StorageMode, ParseStatus: asset.ParseStatus, Truncated: asset.Truncated,
		Rows: []TableRowView{},
	}
	matchedCount := func() (int64, error) {
		if precomputedCount != nil {
			return *precomputedCount, nil
		}
		return s.columnarCount(ctx, principal, knowledgeBaseID, asset, compiled.Where, compiled.WhereParams)
	}
	if len(plan.GroupBy) > 0 {
		result, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, compiled.SQL, compiled.Params, false, compiled.Limit)
		if err != nil {
			return TableAskResult{}, err
		}
		answer.Header = append(append([]string(nil), plan.GroupBy...), "metric_value", "row_count")
		answer.Rows = groupedColumnarRows(header, plan.GroupBy, plan.Offset, result)
		matched, err := matchedCount()
		if err != nil {
			return TableAskResult{}, err
		}
		answer.MatchedRows = int(matched)
		if len(answer.Rows) == 0 {
			answer.Notes = append(answer.Notes, "no rows matched the generated filters")
			return answer, nil
		}
		order := "descending"
		if !plan.Desc {
			order = "ascending"
		}
		answer.Notes = append(answer.Notes, "grouped by "+strings.Join(plan.GroupBy, ", ")+", ordered by metric_value "+order)
		return answer, nil
	}
	if plan.Operation == tableqa.OpCount {
		if precomputedCount != nil {
			value := float64(*precomputedCount)
			answer.Value = &value
			answer.MatchedRows = int(*precomputedCount)
			sample, err := s.columnarSampleRows(ctx, principal, knowledgeBaseID, asset, header, compiled.Where, compiled.WhereParams, 10)
			if err != nil {
				return TableAskResult{}, err
			}
			answer.Rows = sample
			return answer, nil
		}
		result, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, compiled.SQL, compiled.Params, false, compiled.Limit)
		if err != nil {
			return TableAskResult{}, err
		}
		if len(result.Rows) > 0 && len(result.Rows[0]) > 0 {
			value, ok := numericCell(result.Rows[0][0])
			if !ok {
				return TableAskResult{}, fmt.Errorf("count result is not numeric")
			}
			answer.Value = &value
			answer.MatchedRows = int(value)
			sample, err := s.columnarSampleRows(ctx, principal, knowledgeBaseID, asset, header, compiled.Where, compiled.WhereParams, 10)
			if err != nil {
				return TableAskResult{}, err
			}
			answer.Rows = sample
		}
		return answer, nil
	}
	result, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, compiled.SQL, compiled.Params, false, compiled.Limit)
	if err != nil {
		return TableAskResult{}, err
	}
	if plan.Operation == tableqa.OpSum || plan.Operation == tableqa.OpAvg || plan.Operation == tableqa.OpMin || plan.Operation == tableqa.OpMax {
		if len(result.Rows) == 0 || len(result.Rows[0]) == 0 || result.Rows[0][0] == nil {
			answer.Notes = append(answer.Notes, "no rows matched the generated filters")
			return answer, nil
		}
		value, ok := numericCell(result.Rows[0][0])
		if !ok {
			return TableAskResult{}, fmt.Errorf("aggregate result is not numeric")
		}
		answer.Value = &value
		matched, err := matchedCount()
		if err != nil {
			return TableAskResult{}, err
		}
		answer.MatchedRows = int(matched)
		sample, err := s.columnarSampleRows(ctx, principal, knowledgeBaseID, asset, header, compiled.Where, compiled.WhereParams, 10)
		if err != nil {
			return TableAskResult{}, err
		}
		answer.Rows = sample
		return answer, nil
	}
	answer.Rows = columnarRows(header, result)
	matched, err := matchedCount()
	if err != nil {
		return TableAskResult{}, err
	}
	answer.MatchedRows = int(matched)
	order := "descending"
	if !plan.Desc {
		order = "ascending"
	}
	answer.Notes = append(answer.Notes, "ordered by "+plan.Column+" "+order)
	return answer, nil
}

type compiledColumnarPlan struct {
	SQL         string
	Where       string
	WhereParams []any
	Params      []any
	Limit       int
}

func compileColumnarPlan(header []string, plan TableAskSQLPlan) (compiledColumnarPlan, error) {
	whereFilters, filterParams, err := columnarWhere(header, plan.Filters)
	if err != nil {
		return compiledColumnarPlan{}, err
	}
	where := combineWhere(whereFilters)
	if plan.Offset < 0 || plan.Offset > tableAskSQLMaxOffset {
		return compiledColumnarPlan{}, fmt.Errorf("offset %d is out of range [0, %d]", plan.Offset, tableAskSQLMaxOffset)
	}
	columns := tableqa.SQLColumnNames(header)
	column := ""
	if plan.Column != "" {
		if resolved, ok := resolveSQLColumn(header, columns, plan.Column); ok {
			column = quoteSQL(resolved)
		}
	}
	if plan.Operation != tableqa.OpCount && column == "" {
		return compiledColumnarPlan{}, fmt.Errorf("column %q is not in the table header", plan.Column)
	}
	if len(plan.GroupBy) > 0 {
		var aggExpr string
		switch plan.Operation {
		case tableqa.OpCount:
			aggExpr = "COUNT(*)"
		case tableqa.OpSum:
			aggExpr = "SUM(" + numericSQL(column) + ")"
		case tableqa.OpAvg:
			aggExpr = "AVG(" + numericSQL(column) + ")"
		case tableqa.OpMin:
			aggExpr = "MIN(" + numericSQL(column) + ")"
		case tableqa.OpMax:
			aggExpr = "MAX(" + numericSQL(column) + ")"
		default:
			return compiledColumnarPlan{}, fmt.Errorf("groupBy is not supported for operation %q", plan.Operation)
		}
		groupExprs := make([]string, 0, len(plan.GroupBy))
		seenGroup := make(map[string]struct{}, len(plan.GroupBy))
		for _, rawGroup := range plan.GroupBy {
			resolved, ok := resolveSQLColumn(header, columns, rawGroup)
			if !ok {
				return compiledColumnarPlan{}, fmt.Errorf("groupBy column %q is not in the table header", rawGroup)
			}
			key := strings.ToLower(resolved)
			if _, dup := seenGroup[key]; dup {
				continue
			}
			seenGroup[key] = struct{}{}
			groupExprs = append(groupExprs, quoteSQL(resolved))
		}
		if len(groupExprs) == 0 {
			return compiledColumnarPlan{}, fmt.Errorf("groupBy requires at least one valid column")
		}
		if len(groupExprs) > tableAskSQLMaxGroupBy {
			return compiledColumnarPlan{}, fmt.Errorf("too many groupBy columns: %d (max %d)", len(groupExprs), tableAskSQLMaxGroupBy)
		}
		limit := plan.Limit
		if limit <= 0 {
			limit = 10
		}
		if limit > tableAskSQLMaxGroupLimit {
			limit = tableAskSQLMaxGroupLimit
		}
		order := "DESC"
		if !plan.Desc {
			order = "ASC"
		}
		groupCols := strings.Join(groupExprs, ", ")
		sql := "SELECT " + groupCols + ", " + aggExpr + " AS metric_value, COUNT(*) AS row_count FROM t" + where +
			" GROUP BY " + groupCols + " ORDER BY metric_value " + order + " NULLS LAST LIMIT ? OFFSET ?"
		params := append(append([]any{}, filterParams...), limit, plan.Offset)
		return compiledColumnarPlan{SQL: sql, Where: where, WhereParams: filterParams, Params: params, Limit: limit}, nil
	}
	limit := plan.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 500 {
		limit = 500
	}
	var (
		sql    string
		params = filterParams
	)
	switch plan.Operation {
	case tableqa.OpCount:
		sql = "SELECT COUNT(*) AS value FROM t" + where
		limit = 1
	case tableqa.OpSum:
		sql = "SELECT SUM(" + numericSQL(column) + ") AS value FROM t" + where
		limit = 1
	case tableqa.OpAvg:
		sql = "SELECT AVG(" + numericSQL(column) + ") AS value FROM t" + where
		limit = 1
	case tableqa.OpMin:
		sql = "SELECT MIN(" + numericSQL(column) + ") AS value FROM t" + where
		limit = 1
	case tableqa.OpMax:
		sql = "SELECT MAX(" + numericSQL(column) + ") AS value FROM t" + where
		limit = 1
	case tableqa.OpTop:
		order := "DESC"
		if !plan.Desc {
			order = "ASC"
		}
		orderColumn := column
		if strings.TrimSpace(plan.OrderBy) != "" {
			resolvedOrder, ok := resolveSQLColumn(header, columns, plan.OrderBy)
			if !ok {
				return compiledColumnarPlan{}, fmt.Errorf("order column %q is not in the table header", plan.OrderBy)
			}
			orderColumn = quoteSQL(resolvedOrder)
		}
		sql = "SELECT * FROM t" + where + " ORDER BY " + numericSQL(orderColumn) + " " + order + " NULLS LAST LIMIT ? OFFSET ?"
		params = append(append([]any{}, filterParams...), limit, plan.Offset)
	default:
		return compiledColumnarPlan{}, fmt.Errorf("unsupported operation %q", plan.Operation)
	}
	return compiledColumnarPlan{SQL: sql, Where: where, WhereParams: filterParams, Params: params, Limit: limit}, nil
}

func (s *Service) askTableSQLColumnar(ctx context.Context, principal authz.Principal, knowledgeBaseID string, asset models.TableAsset, header []string, plan TableAskSQLPlan, preview bool) (TableAskSQLResult, error) {
	compiled, err := compileColumnarPlan(header, plan)
	if err != nil {
		return TableAskSQLResult{}, err
	}
	estimated, err := s.columnarCount(ctx, principal, knowledgeBaseID, asset, compiled.Where, compiled.WhereParams)
	if err != nil {
		return TableAskSQLResult{}, err
	}
	result := TableAskSQLResult{Preview: preview, SQL: compiled.SQL, Plan: &plan, EstimatedRows: estimated}
	if preview {
		if _, err := s.executeColumnarSQL(ctx, principal, knowledgeBaseID, asset, compiled.SQL, compiled.Params, true, compiled.Limit); err != nil {
			return TableAskSQLResult{}, err
		}
		result.Notes = append(result.Notes, "preview only: no rows were returned")
		return result, nil
	}
	answer, err := s.runColumnarPlan(ctx, principal, knowledgeBaseID, asset, header, plan, &estimated)
	if err != nil {
		return TableAskSQLResult{}, err
	}
	result.Result = &answer
	result.MatchedRows = answer.MatchedRows
	result.Notes = append(result.Notes, "executed against the columnar table copy")
	return result, nil
}
