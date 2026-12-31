package conversation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/token"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

const queryRewriteMaxRunes = 400

// QueryRewriter turns a follow-up question into a standalone retrieval query.
// It is only used when history exists and a real generation adapter is wired;
// the deterministic local adapter would not produce a rewrite.
type QueryRewriter struct {
	chat       Chatter
	prompts    *prompts.Registry
	timeout    time.Duration
	metrics    metrics.Recorder
	governance ModelBudgetGovernance
}

func NewQueryRewriter(chat Chatter, registry *prompts.Registry, timeout time.Duration, recorder metrics.Recorder) *QueryRewriter {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	return &QueryRewriter{chat: chat, prompts: registry, timeout: timeout, metrics: recorder}
}

// SetGovernance attaches optional model budget enforcement and usage metering
// for query rewrite calls.
func (r *QueryRewriter) SetGovernance(gov ModelBudgetGovernance) {
	if r != nil {
		r.governance = gov
	}
}

func (r *QueryRewriter) Rewrite(ctx context.Context, query string, history []retrieval.HistoryTurn) (string, error) {
	return r.RewriteScoped(ctx, "", "", "", "", query, history)
}

// RewriteScoped rewrites a follow-up query under the caller's tenant/KB budget
// scope, recording token usage as operation="query_rewrite" and releasing its
// in-flight reservation on failure or cancellation.
func (r *QueryRewriter) RewriteScoped(ctx context.Context, tenantID, kbID, requestID, actorID, query string, history []retrieval.HistoryTurn) (string, error) {
	if r == nil || r.chat == nil || r.prompts == nil || len(history) == 0 || r.chat.Name() == localChatName {
		return query, nil
	}
	system, err := r.prompts.Render(prompts.QueryRewriteSystem, nil)
	if err != nil {
		return query, err
	}
	template, ok := r.prompts.Raw(prompts.QueryRewrite)
	if !ok {
		return query, fmt.Errorf("query rewrite template is not configured")
	}
	turns := make([]model.Turn, len(history))
	for index, turn := range history {
		turns[index] = model.Turn{Role: turn.Role, Content: turn.Content}
	}

	tenantID = strings.TrimSpace(tenantID)
	kbID = strings.TrimSpace(kbID)
	var (
		budgetReserved bool
		usageRecorded  bool
		rewriteReqID   string
	)
	if r.governance != nil && tenantID != "" {
		if base := strings.TrimSpace(requestID); base != "" {
			rewriteReqID = base + ":rewrite"
		} else {
			rewriteReqID = newRewriteBudgetRequestID()
		}
		checkRes, budgetErr := r.governance.CheckBudget(ctx, tenantID, kbID, "query_rewrite", rewriteReqID, actorID)
		if budgetErr != nil {
			r.metrics.Inc("query_rewrite_total", metrics.Labels("result", "budget_exceeded"))
			return query, budgetErr
		}
		if strings.TrimSpace(checkRes.ReservationID) != "" {
			rewriteReqID = checkRes.ReservationID
		}
		budgetReserved = true
		defer func() {
			if budgetReserved && !usageRecorded {
				if releaser, ok := r.governance.(ModelBudgetReleaser); ok {
					releaser.ReleaseBudgetReservation(context.WithoutCancel(ctx), tenantID, kbID, rewriteReqID)
				}
			}
		}()
	}

	rewriteCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	response, err := r.chat.Complete(rewriteCtx, model.ChatRequest{
		SystemInstruction: system,
		ContextTemplate:   template,
		Query:             query,
		History:           turns,
		MaxTokens:         128,
	})
	if err != nil {
		r.metrics.Inc("query_rewrite_total", metrics.Labels("result", "failure"))
		return query, err
	}
	if r.governance != nil && tenantID != "" {
		usedModel := strings.TrimSpace(response.Model)
		if usedModel == "" {
			usedModel = strings.TrimSpace(r.chat.Name())
		}
		promptTokens := response.PromptTokens
		completionTokens := response.CompletionTokens
		if promptTokens == 0 && completionTokens == 0 {
			promptTokens = token.Estimate(system) + token.Estimate(query)
			for _, turn := range history {
				promptTokens += token.Estimate(turn.Content)
			}
			completionTokens = token.Estimate(response.Text)
		}
		if recordErr := r.governance.RecordUsage(context.WithoutCancel(ctx), modelregistry.UsageRecordInput{
			TenantID:         tenantID,
			KnowledgeBaseID:  kbID,
			Operation:        "query_rewrite",
			Model:            usedModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			RequestID:        rewriteReqID,
			ActorID:          actorID,
		}); recordErr != nil {
			slog.Warn("query_rewrite_usage_record_failed", "tenant_id", tenantID, "knowledge_base_id", kbID, "model", usedModel, "error", recordErr)
		} else if usedModel != "" {
			usageRecorded = true
		}
	}
	rewritten := cleanRewrite(response.Text)
	if rewritten == "" || len([]rune(rewritten)) > queryRewriteMaxRunes {
		r.metrics.Inc("query_rewrite_total", metrics.Labels("result", "fallback"))
		return query, nil
	}
	r.metrics.Inc("query_rewrite_total", metrics.Labels("result", "success"))
	return rewritten, nil
}

func newRewriteBudgetRequestID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "rewrite:" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("rewrite:%d", time.Now().UTC().UnixNano())
}

// cleanRewrite keeps the rewriter's output to one query line and removes the
// quoting models commonly add around a single value.
func cleanRewrite(value string) string {
	value = strings.TrimSpace(value)
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		value = value[:index]
	}
	value = strings.Trim(value, " \t\"'`")
	return strings.Join(strings.Fields(value), " ")
}
