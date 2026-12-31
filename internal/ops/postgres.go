package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
	"gorm.io/gorm"
)

type PostgresStore struct {
	db            *gorm.DB
	maintenanceDB *gorm.DB
}

func NewPostgresStore(db *gorm.DB) *PostgresStore { return &PostgresStore{db: db} }

func (s *PostgresStore) SetMaintenanceDB(db *gorm.DB) {
	if s != nil {
		s.maintenanceDB = db
	}
}

func (s *PostgresStore) maintDB() *gorm.DB {
	if s != nil && s.maintenanceDB != nil {
		return s.maintenanceDB
	}
	return s.db
}

// Snapshot reports tenant-scoped signals the process-local registry cannot see.
// The caller supplies the window so an old incident does not alert forever.
func (s *PostgresStore) Snapshot(ctx context.Context, tenantID string, since time.Time, outboxMaxAttempts int) (Snapshot, error) {
	var stageRows []struct {
		Stage  string
		Status string
		Total  int64
	}
	var modelErrors int64
	var letterRows []struct {
		Status string
		Total  int64
	}
	var backlog int64
	var parked int64

	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tx.
			Table("stage_runs s").
			Select("s.stage, s.status, count(*) AS total").
			Joins("JOIN pipeline_runs p ON p.id = s.pipeline_run_id").
			Where("p.tenant_id = ? AND s.updated_at >= ?", tenantID, since).
			Group("s.stage, s.status").
			Scan(&stageRows).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Message{}).
			Where("role = ? AND status = ? AND created_at >= ?", "assistant", status.Failed, since).
			Count(&modelErrors).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).
			Table("task_dead_letters").
			Select("status, count(*) AS total").
			Where("status IN ?", []string{status.Pending, status.Retrying}).
			Group("status").
			Scan(&letterRows).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.OutboxEvent{}).
			Where("published_at IS NULL AND attempts < ?", outboxMaxAttempts).
			Count(&backlog).Error; err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.OutboxEvent{}).
			Where("published_at IS NULL AND attempts >= ?", outboxMaxAttempts).
			Count(&parked).Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	stages := map[string]map[string]int64{}
	for _, row := range stageRows {
		if stages[row.Stage] == nil {
			stages[row.Stage] = map[string]int64{}
		}
		stages[row.Stage][strings.ToLower(row.Status)] = row.Total
	}
	parse := stages["parse"]
	succeededKey := strings.ToLower(status.Succeeded)
	failedKey := strings.ToLower(status.Failed)
	denominator := parse[succeededKey] + parse[failedKey]
	failureRate := 0.0
	if denominator > 0 {
		failureRate = float64(parse[failedKey]) / float64(denominator)
	}

	deadLetters := map[string]int64{}
	for _, row := range letterRows {
		deadLetters[row.Status] = row.Total
	}

	return Snapshot{
		Stages:           stages,
		ParseFailureRate: failureRate,
		ModelErrors24h:   modelErrors,
		DeadLetters:      deadLetters,
		OutboxBacklog:    backlog,
		OutboxParked:     parked,
	}, nil
}

// PlatformSnapshot counts deployment-wide backlog. It is intentionally
// unscoped: the worker exposes these as gauges, and tenant-level lists remain
// on the authenticated operator routes.
func (s *PostgresStore) PlatformSnapshot(ctx context.Context, now time.Time, outboxMaxAttempts int) (PlatformSnapshot, error) {
	// Each query takes a fresh unscoped handle: GORM reuses the statement when a
	// handle is chained, and mixing models on one handle leaks the first table.
	unscoped := func() *gorm.DB {
		return tenantdb.Unscoped(s.maintDB().WithContext(ctx), "platform metrics: cross-tenant backlog")
	}
	snapshot := PlatformSnapshot{}
	if err := unscoped().Model(&models.OutboxEvent{}).
		Where("published_at IS NULL AND attempts < ?", outboxMaxAttempts).
		Count(&snapshot.OutboxBacklog).Error; err != nil {
		return PlatformSnapshot{}, fmt.Errorf("count outbox backlog: %w", err)
	}
	if err := unscoped().Model(&models.OutboxEvent{}).
		Where("published_at IS NULL AND attempts >= ?", outboxMaxAttempts).
		Count(&snapshot.OutboxParked).Error; err != nil {
		return PlatformSnapshot{}, fmt.Errorf("count parked outbox events: %w", err)
	}
	if err := unscoped().Model(&models.TaskInbox{}).
		Where("status = ? AND lease_until IS NOT NULL AND lease_until < ?", status.Processing, now).
		Count(&snapshot.InboxExpiredLeases).Error; err != nil {
		return PlatformSnapshot{}, fmt.Errorf("count expired inbox leases: %w", err)
	}
	terminal := []string{status.WikiReady, status.RelationReady, status.WikiFailed, status.RelationFailed, status.Cancelled, status.Superseded}
	if err := unscoped().Model(&models.ProjectionRun{}).
		Where("status NOT IN ?", terminal).
		Count(&snapshot.ProjectionPendingRuns).Error; err != nil {
		return PlatformSnapshot{}, fmt.Errorf("count pending projection runs: %w", err)
	}
	var oldest models.ProjectionRun
	if err := unscoped().Where("status NOT IN ?", terminal).Order("created_at").Limit(1).Find(&oldest).Error; err != nil {
		return PlatformSnapshot{}, fmt.Errorf("load oldest pending projection run: %w", err)
	}
	if !oldest.CreatedAt.IsZero() {
		snapshot.ProjectionOldestPendingSeconds = now.Sub(oldest.CreatedAt).Seconds()
	}
	return snapshot, nil
}

const maxMCPSampleRows = 20000

func (s *PostgresStore) RecordMCPInvocation(ctx context.Context, input MCPToolInvocationInput) error {
	if strings.TrimSpace(input.TenantID) == "" || strings.TrimSpace(input.APIKeyID) == "" || strings.TrimSpace(input.ToolName) == "" {
		return nil
	}
	createdAt := input.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	durationMS := input.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	row := models.MCPToolInvocation{
		TenantID:   sanitizeText(input.TenantID, 64),
		APIKeyID:   sanitizeText(input.APIKeyID, 64),
		ActorID:    sanitizeText(input.ActorID, 64),
		ToolName:   sanitizeText(input.ToolName, 64),
		ClientName: sanitizeText(input.ClientName, 128),
		Method:     sanitizeText(strings.ToUpper(input.Method), 16),
		Path:       sanitizeText(input.Path, 255),
		StatusCode: input.StatusCode,
		Outcome:    sanitizeText(input.Outcome, 32),
		ErrorCode:  sanitizeText(input.ErrorCode, 64),
		DurationMS: durationMS,
		RequestID:  sanitizeText(input.RequestID, 128),
		CreatedAt:  createdAt,
	}
	return tenantdb.InTx(ctx, s.db, row.TenantID, func(tx *gorm.DB) error {
		return tx.Create(&row).Error
	})
}

func (s *PostgresStore) MCPConnections(ctx context.Context, tenantID string, now, since time.Time, windowDays int) (MCPConnectionsReport, error) {
	type toolAggregateRow struct {
		APIKeyID            string `gorm:"column:api_key_id"`
		ToolName            string `gorm:"column:tool_name"`
		TotalCalls          int64  `gorm:"column:total_calls"`
		SuccessCount        int64  `gorm:"column:success_count"`
		ErrorCount          int64  `gorm:"column:error_count"`
		Denied403Count      int64  `gorm:"column:denied_403_count"`
		RateLimited429Count int64  `gorm:"column:rate_limited_429_count"`
		TimeoutCount        int64  `gorm:"column:timeout_count"`
		SumDurationMS       int64  `gorm:"column:sum_duration_ms"`
	}
	var keys []models.APIKey
	var aggs []toolAggregateRow
	var samples []models.MCPToolInvocation

	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.APIKey{}).Order("created_at DESC").Find(&keys).Error; err != nil {
			return fmt.Errorf("list tenant api keys: %w", err)
		}
		if err := tenantdb.MustScoped(tx, tenantID).
			Table("mcp_tool_invocations").
			Select(`api_key_id, tool_name,
				COUNT(*) AS total_calls,
				SUM(CASE WHEN outcome = 'ok' THEN 1 ELSE 0 END) AS success_count,
				SUM(CASE WHEN outcome <> 'ok' THEN 1 ELSE 0 END) AS error_count,
				SUM(CASE WHEN status_code = 403 THEN 1 ELSE 0 END) AS denied_403_count,
				SUM(CASE WHEN outcome = 'rate_limited' THEN 1 ELSE 0 END) AS rate_limited_429_count,
				SUM(CASE WHEN outcome = 'timeout' THEN 1 ELSE 0 END) AS timeout_count,
				COALESCE(SUM(duration_ms), 0) AS sum_duration_ms`).
			Where("created_at >= ?", since).
			Group("api_key_id, tool_name").
			Scan(&aggs).Error; err != nil {
			return fmt.Errorf("aggregate mcp tool invocations: %w", err)
		}
		if err := tenantdb.MustScoped(tx, tenantID).
			Model(&models.MCPToolInvocation{}).
			Select("id, api_key_id, tool_name, client_name, outcome, error_code, duration_ms, created_at").
			Where("created_at >= ?", since).
			Order("created_at DESC, id DESC").
			Limit(maxMCPSampleRows).
			Find(&samples).Error; err != nil {
			return fmt.Errorf("load recent mcp tool samples: %w", err)
		}
		return nil
	})
	if err != nil {
		return MCPConnectionsReport{}, err
	}

	type keyToolKey struct {
		keyID    string
		toolName string
	}
	keyDurations := map[string][]int64{}
	toolDurations := map[keyToolKey][]int64{}
	allDurations := make([]int64, 0, len(samples))

	type latestKeyState struct {
		lastCallAt    *time.Time
		lastClient    string
		lastErrorAt   *time.Time
		lastErrorCode string
	}
	latestByKey := map[string]*latestKeyState{}
	for _, sample := range samples {
		allDurations = append(allDurations, sample.DurationMS)
		keyDurations[sample.APIKeyID] = append(keyDurations[sample.APIKeyID], sample.DurationMS)
		tk := keyToolKey{keyID: sample.APIKeyID, toolName: sample.ToolName}
		toolDurations[tk] = append(toolDurations[tk], sample.DurationMS)

		state := latestByKey[sample.APIKeyID]
		if state == nil {
			state = &latestKeyState{}
			latestByKey[sample.APIKeyID] = state
		}
		if state.lastCallAt == nil {
			ts := sample.CreatedAt
			state.lastCallAt = &ts
			state.lastClient = sample.ClientName
		} else if state.lastClient == "" && sample.ClientName != "" {
			state.lastClient = sample.ClientName
		}
		if sample.Outcome != "ok" && state.lastErrorAt == nil {
			ts := sample.CreatedAt
			state.lastErrorAt = &ts
			if sample.ErrorCode != "" {
				state.lastErrorCode = sample.ErrorCode
			} else {
				state.lastErrorCode = sample.Outcome
			}
		}
	}

	aggsByKey := map[string][]toolAggregateRow{}
	for _, agg := range aggs {
		aggsByKey[agg.APIKeyID] = append(aggsByKey[agg.APIKeyID], agg)
	}

	connections := make([]MCPConnectionSummary, 0, len(keys))
	totals := MCPConnectionTotals{TotalConnections: len(keys)}
	var totalDurationSum int64

	for _, key := range keys {
		status := apiKeyStatus(key, now)
		switch status {
		case "revoked":
			totals.RevokedConnections++
		case "expired":
			totals.ExpiredConnections++
		default:
			totals.ActiveConnections++
		}

		var rateLimit *int
		if key.RateLimitPerMinute != nil && *key.RateLimitPerMinute > 0 {
			val := *key.RateLimitPerMinute
			rateLimit = &val
		}

		summary := MCPConnectionSummary{
			APIKeyID:           key.ID,
			APIKeyName:         key.Name,
			KeyPrefix:          key.KeyPrefix,
			Status:             status,
			Capabilities:       decodeJSONStrings(key.Capabilities),
			KnowledgeBaseIDs:   decodeJSONStrings(key.KnowledgeBaseIDs),
			AllowedMCPTools:    decodeJSONStrings(key.AllowedMCPTools),
			RateLimitPerMinute: rateLimit,
			ExpiresAt:          key.ExpiresAt,
			RevokedAt:          key.RevokedAt,
			LastUsedAt:         key.LastUsedAt,
			CreatedAt:          key.CreatedAt,
			Tools:              []MCPToolSummary{},
		}

		var keyDurationSum int64
		for _, agg := range aggsByKey[key.ID] {
			summary.TotalCalls += agg.TotalCalls
			summary.SuccessCount += agg.SuccessCount
			summary.ErrorCount += agg.ErrorCount
			summary.Denied403Count += agg.Denied403Count
			summary.RateLimited429Count += agg.RateLimited429Count
			summary.TimeoutCount += agg.TimeoutCount
			keyDurationSum += agg.SumDurationMS

			toolAvg := 0.0
			if agg.TotalCalls > 0 {
				toolAvg = roundMS(float64(agg.SumDurationMS) / float64(agg.TotalCalls))
			}
			summary.Tools = append(summary.Tools, MCPToolSummary{
				ToolName:     agg.ToolName,
				TotalCalls:   agg.TotalCalls,
				SuccessCount: agg.SuccessCount,
				ErrorCount:   agg.ErrorCount,
				AvgLatencyMS: toolAvg,
				P95LatencyMS: float64(percentile95(toolDurations[keyToolKey{keyID: key.ID, toolName: agg.ToolName}])),
			})
		}
		sort.Slice(summary.Tools, func(i, j int) bool {
			if summary.Tools[i].TotalCalls != summary.Tools[j].TotalCalls {
				return summary.Tools[i].TotalCalls > summary.Tools[j].TotalCalls
			}
			return summary.Tools[i].ToolName < summary.Tools[j].ToolName
		})

		if summary.TotalCalls > 0 {
			summary.SuccessRate = roundRate(float64(summary.SuccessCount) / float64(summary.TotalCalls))
			summary.AvgLatencyMS = roundMS(float64(keyDurationSum) / float64(summary.TotalCalls))
			summary.P95LatencyMS = float64(percentile95(keyDurations[key.ID]))
		}
		if state := latestByKey[key.ID]; state != nil {
			summary.LastCallAt = state.lastCallAt
			summary.LastClient = state.lastClient
			summary.LastErrorAt = state.lastErrorAt
			summary.LastErrorCode = state.lastErrorCode
		}

		totals.TotalCalls += summary.TotalCalls
		totals.SuccessCount += summary.SuccessCount
		totals.ErrorCount += summary.ErrorCount
		totals.Denied403Count += summary.Denied403Count
		totals.RateLimited429Count += summary.RateLimited429Count
		totals.TimeoutCount += summary.TimeoutCount
		totalDurationSum += keyDurationSum

		connections = append(connections, summary)
	}

	if totals.TotalCalls > 0 {
		totals.SuccessRate = roundRate(float64(totals.SuccessCount) / float64(totals.TotalCalls))
		totals.AvgLatencyMS = roundMS(float64(totalDurationSum) / float64(totals.TotalCalls))
		totals.P95LatencyMS = float64(percentile95(allDurations))
	}

	sort.SliceStable(connections, func(i, j int) bool {
		if connections[i].TotalCalls != connections[j].TotalCalls {
			return connections[i].TotalCalls > connections[j].TotalCalls
		}
		return connections[i].CreatedAt.After(connections[j].CreatedAt)
	})

	return MCPConnectionsReport{
		WindowDays:  windowDays,
		Totals:      totals,
		Connections: connections,
	}, nil
}

func (s *PostgresStore) ListMCPInvocations(ctx context.Context, tenantID string, query MCPInvocationsQuery) (MCPInvocationsPage, error) {
	limit := query.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}
	var items []models.MCPToolInvocation
	var total int64
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		q := tenantdb.MustScoped(tx, tenantID).Model(&models.MCPToolInvocation{})
		if strings.TrimSpace(query.APIKeyID) != "" {
			q = q.Where("api_key_id = ?", strings.TrimSpace(query.APIKeyID))
		}
		if strings.TrimSpace(query.ToolName) != "" {
			q = q.Where("tool_name = ?", strings.TrimSpace(query.ToolName))
		}
		if strings.TrimSpace(query.Outcome) != "" {
			q = q.Where("outcome = ?", strings.TrimSpace(query.Outcome))
		}
		if err := q.Count(&total).Error; err != nil {
			return fmt.Errorf("count mcp invocations: %w", err)
		}
		if err := q.Order("id DESC").Limit(limit).Offset(offset).Find(&items).Error; err != nil {
			return fmt.Errorf("list mcp invocations: %w", err)
		}
		return nil
	})
	if err != nil {
		return MCPInvocationsPage{}, err
	}
	return MCPInvocationsPage{Items: items, Total: total, Limit: limit, Offset: offset}, nil
}

func (s *PostgresStore) PurgeMCPInvocations(ctx context.Context, before time.Time, limit int) (int64, error) {
	if before.IsZero() {
		return 0, nil
	}
	if limit <= 0 {
		limit = 1000
	}
	result := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: purge expired mcp tool invocations across tenants").Exec(`
		DELETE FROM mcp_tool_invocations
		WHERE id IN (
			SELECT id FROM mcp_tool_invocations WHERE created_at < ? ORDER BY created_at, id LIMIT ?
		)`, before, limit)
	if result.Error != nil {
		return 0, fmt.Errorf("purge mcp invocations: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func sanitizeText(value string, maxRunes int) string {
	trimmed := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(value))
	if maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return trimmed
}

func decodeJSONStrings(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return []string{}
	}
	if values == nil {
		return []string{}
	}
	return values
}

func apiKeyStatus(key models.APIKey, now time.Time) string {
	if key.RevokedAt != nil {
		return "revoked"
	}
	if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
		return "expired"
	}
	return "active"
}

func percentile95(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func roundMS(value float64) float64 {
	return math.Round(value*10) / 10
}

func roundRate(value float64) float64 {
	return math.Round(value*10000) / 10000
}
