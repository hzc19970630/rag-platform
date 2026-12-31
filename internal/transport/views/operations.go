package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/ops"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TaskInspection(view ingestion.TaskInspection) httpapi.TaskInspection {
	result := httpapi.TaskInspection{
		Task:       view.Task,
		Kind:       view.Kind,
		Mechanisms: MechanismStates(view.Mechanisms),
		Outbox:     OutboxEvents(view.Outbox),
	}
	if view.Inbox != nil {
		inbox := TaskInbox(*view.Inbox)
		result.Inbox = &inbox
	}
	if view.Pipeline != nil {
		pipeline := PipelineRun(*view.Pipeline)
		result.Pipeline = &pipeline
	}
	if view.Stage != nil {
		stage := StageRun(*view.Stage)
		result.Stage = &stage
	}
	if view.DeadLetter != nil {
		deadLetter := TaskDeadLetter(*view.DeadLetter)
		result.DeadLetter = &deadLetter
	}
	return result
}

func MechanismStates(rows []ingestion.MechanismState) []httpapi.MechanismState {
	states := make([]httpapi.MechanismState, 0, len(rows))
	for _, row := range rows {
		states = append(states, httpapi.MechanismState{
			Mechanism:     row.Mechanism,
			Status:        row.Status,
			Attempts:      row.Attempts,
			LeaseUntil:    row.LeaseUntil,
			NextAttemptAt: row.NextAttemptAt,
			LastError:     row.LastError,
			Detail:        row.Detail,
		})
	}
	return states
}

func TaskInbox(row models.TaskInbox) httpapi.TaskInbox {
	return httpapi.TaskInbox{
		IdempotencyKey: row.IdempotencyKey,
		TaskType:       row.TaskType,
		Status:         row.Status,
		StageRunID:     row.StageRunID,
		TenantID:       row.TenantID,
		LeaseOwner:     row.LeaseOwner,
		LeaseUntil:     row.LeaseUntil,
		ProcessedAt:    row.ProcessedAt,
		LastError:      row.LastError,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
}

func OutboxEvent(row models.OutboxEvent) httpapi.OutboxEvent {
	return httpapi.OutboxEvent{
		ID:             row.ID,
		TenantID:       row.TenantID,
		AggregateType:  row.AggregateType,
		AggregateID:    row.AggregateID,
		EventType:      row.EventType,
		IdempotencyKey: row.IdempotencyKey,
		Attempts:       row.Attempts,
		NextAttemptAt:  row.NextAttemptAt,
		LastError:      row.LastError,
		PublishedAt:    row.PublishedAt,
		CreatedAt:      row.CreatedAt,
	}
}

func OutboxEvents(rows []models.OutboxEvent) []httpapi.OutboxEvent {
	items := make([]httpapi.OutboxEvent, 0, len(rows))
	for _, row := range rows {
		items = append(items, OutboxEvent(row))
	}
	return items
}

func TaskDeadLetter(row models.TaskDeadLetter) httpapi.TaskDeadLetter {
	return httpapi.TaskDeadLetter{
		ID:                row.ID,
		IdempotencyKey:    row.IdempotencyKey,
		TenantID:          row.TenantID,
		KnowledgeBaseID:   row.KnowledgeBaseID,
		DocumentVersionID: row.DocumentVersionID,
		TaskType:          row.TaskType,
		Stage:             row.Stage,
		Attempts:          row.Attempts,
		LastError:         row.LastError,
		Status:            row.Status,
		ResolvedAt:        row.ResolvedAt,
		ResolvedBy:        row.ResolvedBy,
		CreatedAt:         row.CreatedAt,
		UpdatedAt:         row.UpdatedAt,
	}
}

func TaskDeadLetters(rows []models.TaskDeadLetter) []httpapi.TaskDeadLetter {
	items := make([]httpapi.TaskDeadLetter, 0, len(rows))
	for _, row := range rows {
		items = append(items, TaskDeadLetter(row))
	}
	return items
}

func ReconcileReport(view ingestion.ReconcileReport) httpapi.ReconcileReport {
	return httpapi.ReconcileReport{
		DocumentsRepaired:   view.DocumentsRepaired,
		VersionsRepaired:    view.VersionsRepaired,
		StagesRequeued:      view.StagesRequeued,
		PipelinesCancelled:  view.PipelinesCancelled,
		InboxesExpired:      view.InboxesExpired,
		InboxesAbandoned:    view.InboxesAbandoned,
		DeadLettersResolved: view.DeadLettersResolved,
	}
}

func OpsSnapshot(report ops.Snapshot) httpapi.OpsSnapshot {
	return httpapi.OpsSnapshot{
		Stages:           report.Stages,
		ParseFailureRate: report.ParseFailureRate,
		ModelErrors24h:   report.ModelErrors24h,
		DeadLetters:      report.DeadLetters,
		OutboxBacklog:    report.OutboxBacklog,
		OutboxParked:     report.OutboxParked,
	}
}

func MCPConnectionsResponse(report ops.MCPConnectionsReport) httpapi.MCPConnectionsResponse {
	connections := make([]httpapi.MCPConnectionSummary, 0, len(report.Connections))
	for _, item := range report.Connections {
		tools := make([]httpapi.MCPToolSummary, 0, len(item.Tools))
		for _, tool := range item.Tools {
			tools = append(tools, httpapi.MCPToolSummary{
				ToolName:     tool.ToolName,
				TotalCalls:   tool.TotalCalls,
				SuccessCount: tool.SuccessCount,
				ErrorCount:   tool.ErrorCount,
				AvgLatencyMS: tool.AvgLatencyMS,
				P95LatencyMS: tool.P95LatencyMS,
			})
		}
		caps := append([]string{}, item.Capabilities...)
		kbs := append([]string{}, item.KnowledgeBaseIDs...)
		var allowedTools []string
		if len(item.AllowedMCPTools) > 0 {
			allowedTools = append([]string{}, item.AllowedMCPTools...)
		}
		connections = append(connections, httpapi.MCPConnectionSummary{
			APIKeyID:            item.APIKeyID,
			APIKeyName:          item.APIKeyName,
			KeyPrefix:           item.KeyPrefix,
			Status:              item.Status,
			Capabilities:        caps,
			KnowledgeBaseIDs:    kbs,
			AllowedMCPTools:     allowedTools,
			RateLimitPerMinute:  item.RateLimitPerMinute,
			ExpiresAt:           item.ExpiresAt,
			RevokedAt:           item.RevokedAt,
			LastUsedAt:          item.LastUsedAt,
			CreatedAt:           item.CreatedAt,
			TotalCalls:          item.TotalCalls,
			SuccessCount:        item.SuccessCount,
			ErrorCount:          item.ErrorCount,
			Denied403Count:      item.Denied403Count,
			RateLimited429Count: item.RateLimited429Count,
			TimeoutCount:        item.TimeoutCount,
			SuccessRate:         item.SuccessRate,
			AvgLatencyMS:        item.AvgLatencyMS,
			P95LatencyMS:        item.P95LatencyMS,
			LastCallAt:          item.LastCallAt,
			LastErrorCode:       item.LastErrorCode,
			LastErrorAt:         item.LastErrorAt,
			LastClient:          item.LastClient,
			Tools:               tools,
		})
	}
	return httpapi.MCPConnectionsResponse{
		WindowDays: report.WindowDays,
		Totals: httpapi.MCPConnectionTotals{
			TotalConnections:    report.Totals.TotalConnections,
			ActiveConnections:   report.Totals.ActiveConnections,
			RevokedConnections:  report.Totals.RevokedConnections,
			ExpiredConnections:  report.Totals.ExpiredConnections,
			TotalCalls:          report.Totals.TotalCalls,
			SuccessCount:        report.Totals.SuccessCount,
			ErrorCount:          report.Totals.ErrorCount,
			Denied403Count:      report.Totals.Denied403Count,
			RateLimited429Count: report.Totals.RateLimited429Count,
			TimeoutCount:        report.Totals.TimeoutCount,
			SuccessRate:         report.Totals.SuccessRate,
			AvgLatencyMS:        report.Totals.AvgLatencyMS,
			P95LatencyMS:        report.Totals.P95LatencyMS,
		},
		Connections: connections,
	}
}

func MCPInvocationPage(page ops.MCPInvocationsPage) httpapi.MCPInvocationPage {
	items := make([]httpapi.MCPInvocation, 0, len(page.Items))
	for _, row := range page.Items {
		items = append(items, httpapi.MCPInvocation{
			ID:         row.ID,
			APIKeyID:   row.APIKeyID,
			ActorID:    row.ActorID,
			ToolName:   row.ToolName,
			ClientName: row.ClientName,
			Method:     row.Method,
			Path:       row.Path,
			StatusCode: row.StatusCode,
			Outcome:    row.Outcome,
			ErrorCode:  row.ErrorCode,
			DurationMS: row.DurationMS,
			RequestID:  row.RequestID,
			CreatedAt:  row.CreatedAt,
		})
	}
	return httpapi.MCPInvocationPage{
		Items:  items,
		Total:  page.Total,
		Limit:  page.Limit,
		Offset: page.Offset,
	}
}
