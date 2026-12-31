package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/observability"
	"github.com/hzc19970630/rag-platform/internal/quality"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

func RegisterOperationsRoutes(protected *gin.RouterGroup, cfg config.Config, deps OperationsDeps, mw MiddlewareDeps, logger *slog.Logger) {
	// The command injects the process registry. A handler-only test that omits
	// it gets an isolated registry rather than silently reading global state.
	registry := deps.Metrics
	if registry == nil {
		registry = observability.New()
	}

	opsGroup := protected.Group("/ops")
	opsGroup.Use(requireOperator(mw))
	opsGroup.POST("/quality/eval-runs", func(c *gin.Context) {
		var input httpapi.RetrievalEvalRunRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		principal := accessContext(c).Principal
		run, err := deps.Quality.RecordEvalRun(c.Request.Context(), principal.TenantID, quality.EvalRunInput{
			Kind: input.Kind, KnowledgeBaseID: input.KnowledgeBaseID, Status: input.Status,
			ConfigHash: input.ConfigHash, Metrics: input.Metrics, Report: input.Report, CreatedBy: principal.SubjectID,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		if deps.Models != nil {
			promptTokens := evalMetricInt(input.Metrics, "promptTokens", "prompt_tokens")
			completionTokens := evalMetricInt(input.Metrics, "completionTokens", "completion_tokens")
			if promptTokens+completionTokens > 0 {
				evalModel := evalReportModel(input.Report)
				if evalModel == "" {
					evalModel = "eval"
				}
				_ = deps.Models.RecordUsage(c.Request.Context(), modelregistry.UsageRecordInput{
					TenantID:         principal.TenantID,
					KnowledgeBaseID:  input.KnowledgeBaseID,
					Operation:        "eval",
					Model:            evalModel,
					PromptTokens:     promptTokens,
					CompletionTokens: completionTokens,
					RequestID:        principal.RequestID,
					ActorID:          principal.SubjectID,
				})
			}
		}
		c.JSON(http.StatusCreated, views.RetrievalEvalRun(run))
	})
	opsGroup.GET("/quality", func(c *gin.Context) {
		days := intQuery(c, "days")
		if days <= 0 {
			days = 30
		}
		if days > 365 {
			days = 365
		}
		since := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		summary, err := deps.Quality.Summary(c.Request.Context(), accessContext(c).Principal.TenantID, c.Query("knowledgeBaseId"), since)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.RetrievalQualitySummary(summary))
	})
	opsGroup.GET("/mcp/connections", func(c *gin.Context) {
		days := intQuery(c, "days")
		report, err := deps.Ops.MCPConnections(c.Request.Context(), accessContext(c).Principal.TenantID, time.Now(), days)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MCPConnectionsResponse(report))
	})
	opsGroup.GET("/mcp/invocations", func(c *gin.Context) {
		page, err := deps.Ops.ListMCPInvocations(c.Request.Context(), accessContext(c).Principal.TenantID, ops.MCPInvocationsQuery{
			APIKeyID: c.Query("apiKeyId"),
			ToolName: c.Query("tool"),
			Outcome:  c.Query("outcome"),
			Limit:    intQuery(c, "limit"),
			Offset:   intQuery(c, "offset"),
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.MCPInvocationPage(page))
	})
	opsGroup.GET("/model-usage", func(c *gin.Context) {
		if deps.Models == nil {
			writeError(c, apperror.ErrNotReady)
			return
		}
		report, err := deps.Models.UsageSummary(c.Request.Context(), accessContext(c).Principal.TenantID, c.Query("knowledgeBaseId"), intQuery(c, "days"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ModelUsageSummaryResponse(report))
	})
	opsGroup.GET("/model-budgets", func(c *gin.Context) {
		if deps.Models == nil {
			writeError(c, apperror.ErrNotReady)
			return
		}
		items, err := deps.Models.ListBudgetPolicies(c.Request.Context(), accessContext(c).Principal.TenantID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.ModelBudgetPolicyList{Items: views.ModelBudgetPolicies(items)})
	})
	opsGroup.PUT("/model-budgets", func(c *gin.Context) {
		if deps.Models == nil {
			writeError(c, apperror.ErrNotReady)
			return
		}
		var input httpapi.ModelBudgetPolicyUpsertRequest
		if err := c.ShouldBindJSON(&input); err != nil {
			writeError(c, err)
			return
		}
		policy, err := deps.Models.UpsertBudgetPolicy(c.Request.Context(), accessContext(c).Principal.TenantID, modelActor(c), views.ModelBudgetPolicyInput(input))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ModelBudgetPolicy(policy))
	})
	opsGroup.DELETE("/model-budgets", func(c *gin.Context) {
		if deps.Models == nil {
			writeError(c, apperror.ErrNotReady)
			return
		}
		if err := deps.Models.DeleteBudgetPolicy(c.Request.Context(), accessContext(c).Principal.TenantID, modelActor(c), c.Query("knowledgeBaseId")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	opsGroup.GET("/tasks/:key", func(c *gin.Context) {
		inspection, err := deps.Tasks.Inspect(c.Request.Context(), accessContext(c).Principal, c.Param("key"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.TaskInspection(inspection))
	})
	opsGroup.GET("/dead-letters", func(c *gin.Context) {
		rows, err := deps.Tasks.ListDeadLetters(c.Request.Context(), accessContext(c).Principal, c.Query("status"), intQuery(c, "limit"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, httpapi.DeadLetterList{Items: views.TaskDeadLetters(rows)})
	})
	opsGroup.POST("/dead-letters/:id/retry", func(c *gin.Context) {
		id, err := strconv.ParseUint(c.Param("id"), 10, 64)
		if err != nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if err := deps.Tasks.RetryDeadLetter(c.Request.Context(), accessContext(c).Principal, id); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	opsGroup.POST("/dead-letters/:id/discard", func(c *gin.Context) {
		id, err := strconv.ParseUint(c.Param("id"), 10, 64)
		if err != nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if err := deps.Tasks.DiscardDeadLetter(c.Request.Context(), accessContext(c).Principal, id); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	opsGroup.POST("/pipelines/:id/cancel", func(c *gin.Context) {
		if err := deps.Tasks.CancelPipeline(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})
	opsGroup.POST("/reconcile", func(c *gin.Context) {
		staleAfter := 5 * time.Minute
		if seconds := intQuery(c, "staleAfterSeconds"); seconds > 0 {
			staleAfter = time.Duration(seconds) * time.Second
		}
		report, err := deps.Ingestion.ReconcileTenant(c.Request.Context(), accessContext(c).Principal.TenantID, staleAfter)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.ReconcileReport(report))
	})
	opsGroup.GET("/metrics", func(c *gin.Context) {
		snapshot := registry.Snapshot()
		if depth, err := deps.Queue.QueueDepth(c.Request.Context()); err != nil {
			snapshot["queueError"] = err.Error()
		} else {
			snapshot["queues"] = depth
		}
		report, err := deps.Ops.Snapshot(c.Request.Context(), accessContext(c).Principal.TenantID, time.Now().Add(-24*time.Hour), cfg.Limits.OutboxMaxAttempts)
		if err != nil {
			snapshot["operations"] = gin.H{"error": err.Error()}
		} else {
			snapshot["operations"] = views.OpsSnapshot(report)
		}
		// Provider health is probed lazily and cached by the catalog, so this
		// stays a diagnostics view rather than a request-path dependency.
		if deps.Models != nil {
			snapshot["modelHealth"] = deps.Models.Health(c.Request.Context())
		}
		c.JSON(http.StatusOK, snapshot)
	})
	opsGroup.GET("/metrics/prometheus", func(c *gin.Context) {
		var buf bytes.Buffer
		if err := registry.WritePrometheus(&buf); err != nil {
			writeError(c, err)
			return
		}
		if deps.Models != nil {
			if err := writeModelHealth(&buf, deps.Models.Health(c.Request.Context())); err != nil {
				writeError(c, err)
				return
			}
		}
		c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", buf.Bytes())
	})
}

// writeModelHealth appends one gauge per catalog model so a scrape can alert on
// a degraded provider without calling the JSON endpoint.
func writeModelHealth(writer io.Writer, statuses []modelregistry.HealthStatus) error {
	if len(statuses) == 0 {
		return nil
	}
	var builder strings.Builder
	builder.WriteString("# TYPE model_health gauge\n")
	for _, status := range statuses {
		value := 0
		if status.Healthy {
			value = 1
		}
		fmt.Fprintf(&builder, "model_health{model=\"%s\",provider=\"%s\",version=\"%s\"} %d\n",
			prometheusLabel(status.Model), prometheusLabel(status.Provider), prometheusLabel(status.Version), value)
	}
	_, err := io.WriteString(writer, builder.String())
	return err
}

func prometheusLabel(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return strings.ReplaceAll(value, "\n", `\n`)
}

func evalMetricInt(values map[string]float64, keys ...string) int {
	for _, key := range keys {
		if v, ok := values[key]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			if v >= float64(math.MaxInt32) {
				return math.MaxInt32
			}
			return int(math.Round(v))
		}
	}
	return 0
}

func evalReportModel(report json.RawMessage) string {
	if len(report) == 0 {
		return ""
	}
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(report, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Model)
}
