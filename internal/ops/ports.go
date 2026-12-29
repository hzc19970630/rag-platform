package ops

import (
	"context"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

// Store is the narrow read/write port the operator snapshot and MCP telemetry
// surface need. It is implemented by PostgreSQL today; a second storage shape
// can be added without changing the service or its HTTP transport.
type Store interface {
	Snapshot(ctx context.Context, tenantID string, since time.Time, outboxMaxAttempts int) (Snapshot, error)
	PlatformSnapshot(ctx context.Context, now time.Time, outboxMaxAttempts int) (PlatformSnapshot, error)
	RecordMCPInvocation(ctx context.Context, input MCPToolInvocationInput) error
	MCPConnections(ctx context.Context, tenantID string, now, since time.Time, windowDays int) (MCPConnectionsReport, error)
	ListMCPInvocations(ctx context.Context, tenantID string, query MCPInvocationsQuery) (MCPInvocationsPage, error)
	PurgeMCPInvocations(ctx context.Context, before time.Time, limit int) (int64, error)
}

type MCPToolInvocationInput struct {
	TenantID   string
	APIKeyID   string
	ActorID    string
	ToolName   string
	ClientName string
	Method     string
	Path       string
	StatusCode int
	Outcome    string
	ErrorCode  string
	DurationMS int64
	RequestID  string
	CreatedAt  time.Time
}

type MCPToolSummary struct {
	ToolName     string
	TotalCalls   int64
	SuccessCount int64
	ErrorCount   int64
	AvgLatencyMS float64
	P95LatencyMS float64
}

type MCPConnectionSummary struct {
	APIKeyID            string
	APIKeyName          string
	KeyPrefix           string
	Status              string
	Capabilities        []string
	KnowledgeBaseIDs    []string
	AllowedMCPTools     []string
	RateLimitPerMinute  *int
	ExpiresAt           *time.Time
	RevokedAt           *time.Time
	LastUsedAt          *time.Time
	CreatedAt           time.Time
	TotalCalls          int64
	SuccessCount        int64
	ErrorCount          int64
	Denied403Count      int64
	RateLimited429Count int64
	TimeoutCount        int64
	SuccessRate         float64
	AvgLatencyMS        float64
	P95LatencyMS        float64
	LastCallAt          *time.Time
	LastErrorCode       string
	LastErrorAt         *time.Time
	LastClient          string
	Tools               []MCPToolSummary
}

type MCPConnectionTotals struct {
	TotalConnections    int
	ActiveConnections   int
	RevokedConnections  int
	ExpiredConnections  int
	TotalCalls          int64
	SuccessCount        int64
	ErrorCount          int64
	Denied403Count      int64
	RateLimited429Count int64
	TimeoutCount        int64
	SuccessRate         float64
	AvgLatencyMS        float64
	P95LatencyMS        float64
}

type MCPConnectionsReport struct {
	WindowDays  int
	Totals      MCPConnectionTotals
	Connections []MCPConnectionSummary
}

type MCPInvocationsQuery struct {
	APIKeyID string
	ToolName string
	Outcome  string
	Limit    int
	Offset   int
}

type MCPInvocationsPage struct {
	Items  []models.MCPToolInvocation
	Total  int64
	Limit  int
	Offset int
}
