package ingestion

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

// TableAskInput is a natural-language table question. Filters and Limit are
// optional deterministic constraints; question routing never depends on them.
type TableAskInput struct {
	Question string
	AssetID  string
	Filters  []TableFilter
	Limit    int
}

// TableAskResult reports the route and the deterministic answer. Value is set
// for counted and numeric aggregates; Rows carries row-level evidence for
// citations. Notes state coverage and ordering caveats in user-facing text.
type TableAskResult struct {
	Route        string         `json:"route"`
	Operation    string         `json:"operation"`
	Confidence   float64        `json:"confidence"`
	MatchedRules []string       `json:"matchedRules"`
	AssetID      string         `json:"assetId"`
	DocumentID   string         `json:"documentId"`
	Sheet        string         `json:"sheet"`
	Header       []string       `json:"header"`
	Column       string         `json:"column,omitempty"`
	GroupBy      []string       `json:"groupBy,omitempty"`
	TopN         int            `json:"topN,omitempty"`
	Offset       int            `json:"offset,omitempty"`
	Desc         bool           `json:"desc,omitempty"`
	Value        *float64       `json:"value,omitempty"`
	Rows         []TableRowView `json:"rows"`
	Sample       []string       `json:"sample,omitempty"`
	MatchedRows  int            `json:"matchedRows"`
	TotalRows    int            `json:"totalRows"`
	SourceRows   int64          `json:"sourceRows,omitempty"`
	IndexMode    string         `json:"indexMode,omitempty"`
	StorageMode  string         `json:"storageMode,omitempty"`
	ParseStatus  string         `json:"parseStatus,omitempty"`
	Truncated    bool           `json:"truncated,omitempty"`
	NeedsColumn  bool           `json:"needsColumn,omitempty"`
	Notes        []string       `json:"notes,omitempty"`
}

// AskTable classifies a table question and executes it over the B39 columnar
// copy: lookup filters rows, aggregate counts or computes one column, and
// explain returns table metadata without scanning rows.
func (s *Service) AskTable(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input TableAskInput) (TableAskResult, error) {
	started := time.Now()
	result, err := s.askTable(ctx, principal, knowledgeBaseID, input)
	if s.metrics != nil {
		status := "ok"
		if err != nil {
			status = "error"
		}
		route := result.Route
		if route == "" {
			route = "unknown"
		}
		s.metrics.Inc("ingestion_table_ask_total", map[string]string{"route": route, "status": status})
		s.metrics.Observe("ingestion_table_ask_duration", time.Since(started), map[string]string{"route": route})
	}
	return result, err
}

func (s *Service) askTable(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input TableAskInput) (TableAskResult, error) {
	question := strings.TrimSpace(input.Question)
	if question == "" {
		return TableAskResult{}, apperror.Invalidf("table_question_required: question must not be empty")
	}
	if len([]rune(question)) > 1000 {
		return TableAskResult{}, apperror.Invalidf("table_question_too_long: question must be at most 1000 characters")
	}
	scope, _, err := s.authorizedKnowledgeBaseScope(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return TableAskResult{}, err
	}
	asset, err := s.selectTableAsset(ctx, scope, principal, knowledgeBaseID, question, strings.TrimSpace(input.AssetID))
	if err != nil {
		return TableAskResult{}, err
	}
	header := decodeHeader(asset.Header)
	plan := tableqa.Resolve(question, header)
	result := TableAskResult{
		Route: plan.Route, Operation: plan.Operation, Confidence: plan.Confidence,
		MatchedRules: plan.MatchedRules, AssetID: asset.ID, DocumentID: asset.DocumentID,
		Sheet: asset.Sheet, Header: header, Column: plan.Column, TopN: plan.TopN, Desc: plan.Desc,
		TotalRows: asset.RowCount, SourceRows: asset.TotalRows, IndexMode: asset.IndexMode,
		StorageMode: asset.StorageMode, ParseStatus: asset.ParseStatus, Truncated: asset.Truncated,
		NeedsColumn: plan.NeedsColumn,
		Rows:        []TableRowView{},
	}
	if result.Route == tableqa.RouteExplain {
		return s.explainTable(asset, result)
	}
	if asset.MaterializeStatus == MaterializeStatusFailed {
		message := asset.MaterializeError
		if message == "" {
			message = "materialization failed"
		}
		return TableAskResult{}, apperror.Invalidf("table_materialize_failed: sheet %s: %s", asset.Sheet, message)
	}
	if strings.TrimSpace(asset.StorageURI) == "" {
		return TableAskResult{}, apperror.Invalidf("table_needs_reparse: sheet %s has no columnar copy; reparse the document", asset.Sheet)
	}
	return s.askTableColumnar(ctx, principal, knowledgeBaseID, asset, header, plan, input)
}

func (s *Service) selectTableAsset(ctx context.Context, scope authz.AuthorizationScope, principal authz.Principal, knowledgeBaseID, question, assetID string) (models.TableAsset, error) {
	var assets []models.TableAsset
	query := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ?", knowledgeBaseID)
	if assetID != "" {
		query = query.Where("id = ?", assetID)
	}
	if err := query.Order("sheet, row_start, id").Find(&assets).Error; err != nil {
		return models.TableAsset{}, err
	}
	assets, err := s.currentVersionAssets(ctx, scope, principal.TenantID, knowledgeBaseID, assets, assetID != "")
	if err != nil {
		return models.TableAsset{}, err
	}
	if len(assets) == 0 {
		return models.TableAsset{}, apperror.ErrNotFound
	}
	if assetID != "" || len(assets) == 1 {
		return assets[0], nil
	}
	text := strings.ToLower(question)
	bestScore := 0
	var best []models.TableAsset
	for _, asset := range assets {
		score := 0
		if sheet := strings.ToLower(strings.TrimSpace(asset.Sheet)); sheet != "" && strings.Contains(text, sheet) {
			score += 10
		}
		header := decodeHeader(asset.Header)
		score += 2 * len(tableqa.MatchColumns(question, header))
		switch {
		case score > bestScore:
			bestScore, best = score, []models.TableAsset{asset}
		case score > 0 && score == bestScore:
			best = append(best, asset)
		}
	}
	switch {
	case bestScore == 0:
		return models.TableAsset{}, apperror.Invalidf("table_asset_required: the question does not name a table; pass assetId or mention a sheet or column")
	case len(best) > 1:
		return models.TableAsset{}, apperror.Invalidf("table_asset_ambiguous: the question matches %d tables; pass assetId", len(best))
	default:
		return best[0], nil
	}
}

// currentVersionAssets drops assets left behind by an earlier document version,
// soft-deleted documents, or documents outside the caller's folder ACL scope.
func (s *Service) currentVersionAssets(ctx context.Context, scope authz.AuthorizationScope, tenantID, knowledgeBaseID string, assets []models.TableAsset, explicitID bool) ([]models.TableAsset, error) {
	if len(assets) == 0 {
		return []models.TableAsset{}, nil
	}
	docIDs := make([]string, 0, len(assets))
	seenDocIDs := make(map[string]struct{}, len(assets))
	for _, asset := range assets {
		if asset.DocumentID == "" {
			continue
		}
		if _, dup := seenDocIDs[asset.DocumentID]; dup {
			continue
		}
		seenDocIDs[asset.DocumentID] = struct{}{}
		docIDs = append(docIDs, asset.DocumentID)
	}
	if len(docIDs) == 0 {
		return []models.TableAsset{}, nil
	}
	accessSQL, accessArgs, denyAll := scope.SingleKBDocumentAccessSQL("documents", knowledgeBaseID)
	if denyAll {
		if explicitID {
			return nil, apperror.ErrForbidden
		}
		return []models.TableAsset{}, nil
	}
	const docQueryBatchSize = 1000
	docsByID := make(map[string]models.Document, len(docIDs))
	for start := 0; start < len(docIDs); start += docQueryBatchSize {
		end := start + docQueryBatchSize
		if end > len(docIDs) {
			end = len(docIDs)
		}
		docQuery := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
			Select("id, latest_version_id").
			Where("knowledge_base_id = ? AND deleted_at IS NULL AND id IN ?", knowledgeBaseID, docIDs[start:end])
		if accessSQL != "" {
			docQuery = docQuery.Where(accessSQL, accessArgs...)
		}
		var batch []models.Document
		if err := docQuery.Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, document := range batch {
			docsByID[document.ID] = document
		}
	}
	filtered := make([]models.TableAsset, 0, len(assets))
	for _, asset := range assets {
		doc, known := docsByID[asset.DocumentID]
		if !known {
			if explicitID {
				return nil, apperror.ErrForbidden
			}
			continue
		}
		if doc.LatestVersionID != "" && asset.DocumentVersionID != doc.LatestVersionID {
			continue
		}
		filtered = append(filtered, asset)
	}
	return filtered, nil
}

func decodeHeader(raw string) []string {
	var header []string
	_ = json.Unmarshal([]byte(raw), &header)
	return header
}

func (s *Service) explainTable(asset models.TableAsset, result TableAskResult) (TableAskResult, error) {
	result.MatchedRows = int(asset.ParsedRows)
	if result.MatchedRows == 0 {
		result.MatchedRows = asset.RowCount
	}
	var sample []string
	_ = json.Unmarshal([]byte(asset.SampleRows), &sample)
	if len(sample) > 5 {
		sample = sample[:5]
	}
	result.Sample = sample
	if asset.Truncated {
		result.Notes = append(result.Notes, "the sheet was truncated during parsing")
	}
	if result.MatchedRows == 0 && len(result.Sample) == 0 {
		result.Notes = append(result.Notes, "no rows have been indexed for this sheet yet")
	}
	return result, nil
}

func rowKeywordScore(tokens []string, cells map[string]string) int {
	score := 0
	for _, token := range tokens {
		weight := len([]rune(token))
		for _, value := range cells {
			if strings.Contains(strings.ToLower(value), token) {
				score += weight
				break
			}
		}
	}
	return score
}

func normalizeLimit(limit, fallback, maximum int) int {
	if limit <= 0 {
		limit = fallback
	}
	if limit > maximum {
		limit = maximum
	}
	return limit
}
