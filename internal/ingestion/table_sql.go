package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/tableqa"
)

const (
	tableAskSQLDefaultMaxRows       = 200
	tableAskSQLDefaultMinConfidence = 0.7
	tableAskSQLDefaultTimeout       = 20 * time.Second
	tableAskSQLMaxFilters           = 5
	tableAskSQLMaxGroupBy           = 2
	tableAskSQLMaxGroupLimit        = 50
	tableAskSQLMaxOffset            = 5000
)

// TableAskSQLPlan is the only shape the model may return. The server compiles it
// into a read-only SELECT over the B39 columnar copy; the model never supplies
// SQL text.
type TableAskSQLPlan struct {
	Operation  string        `json:"operation"`
	Column     string        `json:"column,omitempty"`
	GroupBy    []string      `json:"groupBy,omitempty"`
	Filters    []TableFilter `json:"filters,omitempty"`
	OrderBy    string        `json:"orderBy,omitempty"`
	Desc       bool          `json:"desc,omitempty"`
	Limit      int           `json:"limit,omitempty"`
	Offset     int           `json:"offset,omitempty"`
	Confidence float64       `json:"confidence"`
}

// TableAskSQLInput is one natural-language aggregate/TopN question.
type TableAskSQLInput struct {
	Question string
	AssetID  string
	Preview  bool
}

// TableAskSQLResult reports the compiled SQL. Preview validates the statement
// and counts matching rows; execute fills Result with the answer and citations.
type TableAskSQLResult struct {
	Preview        bool             `json:"preview"`
	SQL            string           `json:"sql"`
	Plan           *TableAskSQLPlan `json:"plan,omitempty"`
	EstimatedRows  int64            `json:"estimatedRows"`
	Fallback       bool             `json:"fallback"`
	FallbackReason string           `json:"fallbackReason,omitempty"`
	Result         *TableAskResult  `json:"result,omitempty"`
	MatchedRows    int              `json:"matchedRows"`
	ElapsedMs      int64            `json:"elapsedMs"`
	Notes          []string         `json:"notes,omitempty"`
}

// TableChatModelResolver resolves the knowledge-base chat binding. The registry
// applies provider health, fallback and quota before returning a model name.
type TableChatModelResolver interface {
	ChatModel(ctx context.Context, tenantID, knowledgeBaseID string) (string, error)
}

// TableChatModelGovernance provides optional B41 fallback resolution, budget
// enforcement, and token usage recording for table SQL planner LLM calls.
type TableChatModelGovernance interface {
	ResolveChatChain(ctx context.Context, tenantID, knowledgeBaseID string) (modelregistry.ChatRoutePlan, error)
	CheckBudget(ctx context.Context, tenantID, knowledgeBaseID, operation, requestID, actorID string) (modelregistry.BudgetCheckResult, error)
	RecordUsage(ctx context.Context, input modelregistry.UsageRecordInput) error
	RecordFallbackAudit(ctx context.Context, tenantID, knowledgeBaseID, capability, fromModel, toModel, reason, requestID, actorID string)
}

// TableAskSQLOptions wires the optional SQL planner. A nil Chat keeps the
// endpoint on the deterministic fallback path instead of failing the request.
type TableAskSQLOptions struct {
	Chat          model.Chatter
	Models        TableChatModelResolver
	Governance    TableChatModelGovernance
	RenderPrompt  func(schema, question string) (string, error)
	MinConfidence float64
	MaxRows       int
	Timeout       time.Duration
}

func (s *Service) SetTableAskSQLOptions(options TableAskSQLOptions) {
	if options.MaxRows <= 0 {
		options.MaxRows = tableAskSQLDefaultMaxRows
	}
	if options.MinConfidence <= 0 {
		options.MinConfidence = tableAskSQLDefaultMinConfidence
	}
	if options.Timeout <= 0 {
		options.Timeout = tableAskSQLDefaultTimeout
	}
	s.tableSQL = options
}

// AskTableSQL turns an aggregate/TopN question into a constrained plan, compiles
// it to a read-only SELECT over the columnar copy, and previews or executes it.
// A rejected plan falls back to the deterministic AskTable path.
func (s *Service) AskTableSQL(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input TableAskSQLInput) (TableAskSQLResult, error) {
	started := time.Now()
	result, err := s.askTableSQL(ctx, principal, knowledgeBaseID, input)
	if s.metrics != nil {
		status := "ok"
		if err != nil {
			status = "error"
		}
		s.metrics.Inc("ingestion_table_sql_total", map[string]string{
			"preview": strconv.FormatBool(input.Preview), "fallback": strconv.FormatBool(result.Fallback), "status": status,
		})
		s.metrics.Observe("ingestion_table_sql_duration", time.Since(started), map[string]string{"preview": strconv.FormatBool(input.Preview)})
	}
	if err == nil {
		result.ElapsedMs = time.Since(started).Milliseconds()
	}
	return result, err
}

func (s *Service) askTableSQL(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input TableAskSQLInput) (TableAskSQLResult, error) {
	question := strings.TrimSpace(input.Question)
	if question == "" {
		return TableAskSQLResult{}, apperror.Invalidf("table_question_required: question must not be empty")
	}
	if len([]rune(question)) > 1000 {
		return TableAskSQLResult{}, apperror.Invalidf("table_question_too_long: question must be at most 1000 characters")
	}
	scope, _, err := s.authorizedKnowledgeBaseScope(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return TableAskSQLResult{}, err
	}
	asset, err := s.selectTableAsset(ctx, scope, principal, knowledgeBaseID, question, strings.TrimSpace(input.AssetID))
	if err != nil {
		return TableAskSQLResult{}, err
	}
	header := decodeHeader(asset.Header)
	if routing := tableqa.Classify(question); routing.Route != tableqa.RouteAggregate {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "route="+routing.Route+" is not aggregate/TopN")
	}
	if asset.MaterializeStatus == MaterializeStatusFailed {
		message := asset.MaterializeError
		if message == "" {
			message = "materialization failed"
		}
		return TableAskSQLResult{}, apperror.Invalidf("table_materialize_failed: sheet %s: %s", asset.Sheet, message)
	}
	if strings.TrimSpace(asset.StorageURI) == "" {
		return TableAskSQLResult{}, apperror.Invalidf("table_needs_reparse: sheet %s has no columnar copy; reparse the document", asset.Sheet)
	}
	if s.tableSQL.Chat == nil || s.tableSQL.RenderPrompt == nil {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "sql_planner_unavailable")
	}
	timeout := s.tableSQL.Timeout
	planCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reqID := newTableSQLBudgetRequestID(principal.RequestID)
	budgetReserved := false
	usageRecorded := false
	if s.tableSQL.Governance != nil {
		checkRes, err := s.tableSQL.Governance.CheckBudget(planCtx, principal.TenantID, knowledgeBaseID, "table_qa", reqID, principal.SubjectID)
		if err != nil {
			return TableAskSQLResult{}, err
		}
		if strings.TrimSpace(checkRes.ReservationID) != "" {
			reqID = checkRes.ReservationID
		}
		budgetReserved = true
		defer func() {
			if budgetReserved && !usageRecorded {
				releaseGovernanceBudget(context.WithoutCancel(ctx), s.tableSQL.Governance, principal.TenantID, knowledgeBaseID, reqID)
			}
		}()
	}
	candidates := []string{""}
	primaryModel := ""
	preFlightFrom := ""
	if s.tableSQL.Governance != nil {
		plan, err := s.tableSQL.Governance.ResolveChatChain(planCtx, principal.TenantID, knowledgeBaseID)
		if err != nil {
			return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "chat_model_unavailable: "+err.Error())
		}
		candidates = plan.Candidates
		primaryModel = plan.Primary
		preFlightFrom = plan.PreFlightFrom
		if plan.PreFlightFrom != "" && len(candidates) > 0 {
			s.tableSQL.Governance.RecordFallbackAudit(planCtx, principal.TenantID, knowledgeBaseID, "chat", plan.PreFlightFrom, candidates[0], plan.PreFlightReason, reqID, principal.SubjectID)
		}
	} else if s.tableSQL.Models != nil {
		resolved, err := s.tableSQL.Models.ChatModel(planCtx, principal.TenantID, knowledgeBaseID)
		if err != nil {
			return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "chat_model_unavailable: "+err.Error())
		}
		candidates = []string{resolved}
		primaryModel = resolved
	}
	systemPrompt, err := s.tableSQL.RenderPrompt(tableAssetSummary(asset), question)
	if err != nil {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "prompt_render_failed")
	}
	var (
		response  model.ChatResponse
		usedModel string
	)
	for idx, candidate := range candidates {
		response, err = s.tableSQL.Chat.Complete(planCtx, model.ChatRequest{
			SystemInstruction: systemPrompt, Query: question, MaxTokens: 512, Model: candidate,
		})
		if err == nil {
			usedModel = candidate
			if usedModel == "" {
				usedModel = response.Model
			}
			break
		}
		if idx+1 >= len(candidates) || ctx.Err() != nil {
			break
		}
		reason, eligible := resilience.FallbackReason(err)
		if !eligible {
			break
		}
		if s.tableSQL.Governance != nil {
			s.tableSQL.Governance.RecordFallbackAudit(planCtx, principal.TenantID, knowledgeBaseID, "chat", candidate, candidates[idx+1], reason, reqID, principal.SubjectID)
		}
	}
	if err != nil {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "model_error")
	}
	if s.tableSQL.Governance != nil {
		promptTokens := response.PromptTokens
		completionTokens := response.CompletionTokens
		if promptTokens <= 0 && completionTokens <= 0 {
			promptTokens = token.Estimate(systemPrompt + "\n" + question)
			completionTokens = token.Estimate(response.Text)
		}
		if recordErr := s.tableSQL.Governance.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
			TenantID:         principal.TenantID,
			KnowledgeBaseID:  knowledgeBaseID,
			Operation:        "table_qa",
			Model:            usedModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			FallbackUsed:     (primaryModel != "" && usedModel != primaryModel) || preFlightFrom != "",
			PrimaryModel:     primaryModel,
			RequestID:        reqID,
			ActorID:          principal.SubjectID,
		}); recordErr == nil && strings.TrimSpace(usedModel) != "" {
			usageRecorded = true
		}
	}
	plan, err := parseTableAskSQLPlan(response.Text, header, s.tableSQL.MaxRows)
	if err != nil {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "plan_invalid: "+err.Error())
	}
	if plan.Confidence < s.tableSQL.MinConfidence {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "low_confidence")
	}
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := s.askTableSQLColumnar(ctx, principal, knowledgeBaseID, asset, header, plan, input.Preview)
	if err != nil {
		return s.tableAskSQLFallback(ctx, principal, knowledgeBaseID, input, asset, "columnar_sql_failed: "+err.Error())
	}
	return result, nil
}

func (s *Service) tableAskSQLFallback(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input TableAskSQLInput, asset models.TableAsset, reason string) (TableAskSQLResult, error) {
	result := TableAskSQLResult{
		Preview: input.Preview, Fallback: true, FallbackReason: reason,
		Notes: []string{"fallback to deterministic table filtering: " + reason},
	}
	if !input.Preview {
		answer, err := s.askTable(ctx, principal, knowledgeBaseID, TableAskInput{Question: input.Question, AssetID: input.AssetID})
		if err != nil {
			return TableAskSQLResult{}, err
		}
		result.Result = &answer
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "table_query_fallback", "table_asset", asset.ID, reason); err != nil {
		return TableAskSQLResult{}, err
	}
	return result, nil
}

func parseTableAskSQLPlan(text string, header []string, maxRows int) (TableAskSQLPlan, error) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return TableAskSQLPlan{}, fmt.Errorf("model did not return a JSON object")
	}
	var plan TableAskSQLPlan
	if err := json.Unmarshal([]byte(text[start:end+1]), &plan); err != nil {
		return TableAskSQLPlan{}, fmt.Errorf("decode plan: %w", err)
	}
	plan.Operation = strings.ToLower(strings.TrimSpace(plan.Operation))
	switch plan.Operation {
	case tableqa.OpCount, tableqa.OpSum, tableqa.OpAvg, tableqa.OpMin, tableqa.OpMax, tableqa.OpTop:
	default:
		return TableAskSQLPlan{}, fmt.Errorf("unsupported operation %q", plan.Operation)
	}
	colMap := columnByLower(header)
	if column, ok := whitelistedColumn(colMap, plan.Column); ok {
		plan.Column = column
	} else if plan.Column != "" {
		return TableAskSQLPlan{}, fmt.Errorf("column %q is not in the table header", plan.Column)
	}
	if plan.Operation != tableqa.OpCount && plan.Column == "" {
		return TableAskSQLPlan{}, fmt.Errorf("operation %s requires a column", plan.Operation)
	}
	if plan.Offset < 0 || plan.Offset > tableAskSQLMaxOffset {
		return TableAskSQLPlan{}, fmt.Errorf("offset %d is out of range [0, %d]", plan.Offset, tableAskSQLMaxOffset)
	}
	if len(plan.GroupBy) > 0 {
		if plan.Operation == tableqa.OpTop {
			return TableAskSQLPlan{}, fmt.Errorf("groupBy is not supported for operation %s", plan.Operation)
		}
		deduped := make([]string, 0, len(plan.GroupBy))
		seenGroup := make(map[string]struct{}, len(plan.GroupBy))
		for _, rawGroup := range plan.GroupBy {
			groupCol, ok := whitelistedColumn(colMap, rawGroup)
			if !ok {
				return TableAskSQLPlan{}, fmt.Errorf("groupBy column %q is not in the table header", rawGroup)
			}
			key := strings.ToLower(strings.TrimSpace(groupCol))
			if _, dup := seenGroup[key]; dup {
				continue
			}
			seenGroup[key] = struct{}{}
			deduped = append(deduped, groupCol)
		}
		if len(deduped) > tableAskSQLMaxGroupBy {
			return TableAskSQLPlan{}, fmt.Errorf("too many groupBy columns: %d (max %d)", len(deduped), tableAskSQLMaxGroupBy)
		}
		plan.GroupBy = deduped
		if plan.Limit <= 0 {
			plan.Limit = 10
		}
		groupCap := tableAskSQLMaxGroupLimit
		if maxRows > 0 && maxRows < groupCap {
			groupCap = maxRows
		}
		if plan.Limit > groupCap {
			plan.Limit = groupCap
		}
	}
	if len(plan.Filters) > tableAskSQLMaxFilters {
		return TableAskSQLPlan{}, fmt.Errorf("too many filters: %d", len(plan.Filters))
	}
	for index := range plan.Filters {
		column, ok := whitelistedColumn(colMap, plan.Filters[index].Column)
		if !ok {
			return TableAskSQLPlan{}, fmt.Errorf("filter column %q is not in the table header", plan.Filters[index].Column)
		}
		plan.Filters[index].Column = column
		plan.Filters[index].Op = strings.ToLower(strings.TrimSpace(plan.Filters[index].Op))
		if strings.TrimSpace(plan.Filters[index].Value) == "" {
			return TableAskSQLPlan{}, fmt.Errorf("filter %q has an empty value", column)
		}
		switch plan.Filters[index].Op {
		case "eq", "ne", "contains":
		case "gt", "gte", "lt", "lte":
			kind, _, normalized := parseRangeFilterValue(plan.Filters[index].Value)
			if kind == rangeFilterInvalid {
				return TableAskSQLPlan{}, fmt.Errorf("range filter %q on column %q must be a finite number or ISO-8601 date/timestamp", plan.Filters[index].Value, column)
			}
			plan.Filters[index].Value = normalized
		default:
			return TableAskSQLPlan{}, fmt.Errorf("unsupported filter op %q", plan.Filters[index].Op)
		}
	}
	if plan.Operation == tableqa.OpTop {
		if plan.OrderBy == "" {
			plan.OrderBy = plan.Column
		}
		column, ok := whitelistedColumn(colMap, plan.OrderBy)
		if !ok {
			return TableAskSQLPlan{}, fmt.Errorf("order column %q is not in the table header", plan.OrderBy)
		}
		plan.OrderBy = column
		if plan.Limit <= 0 {
			plan.Limit = 10
		}
		if maxRows > 0 && plan.Limit > maxRows {
			plan.Limit = maxRows
		}
	}
	if plan.Confidence < 0 {
		plan.Confidence = 0
	}
	if plan.Confidence > 1 {
		plan.Confidence = 1
	}
	return plan, nil
}

func columnByLower(header []string) map[string]string {
	columns := make(map[string]string, len(header))
	for _, column := range header {
		columns[strings.ToLower(strings.TrimSpace(column))] = column
	}
	return columns
}

func whitelistedColumn(columns map[string]string, requested string) (string, bool) {
	column, ok := columns[strings.ToLower(strings.TrimSpace(requested))]
	return column, ok
}

func newTableSQLBudgetRequestID(parentRequestID string) string {
	unique := newBudgetRequestID("table_sql")
	if base := strings.TrimSpace(parentRequestID); base != "" {
		return base + ":" + unique
	}
	return unique
}
