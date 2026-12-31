// Package tasks owns the versioned payloads exchanged between the outbox,
// the queue adapter and workers. Transport code depends on this package instead
// of importing domain packages, so the queue layer cannot drift with a domain
// refactor.
package tasks

import (
	"strconv"
	"time"
)

const (
	TypeIngestion = "document.ingestion.v1"
	TypeSync      = "connector.sync.v1"
	TypeWiki      = "knowledge.projection.wiki.v1"
	TypeRelation  = "knowledge.projection.relation.v1"
	TypeAnswer    = "answer.generate.v1"
	// TypeEmbeddingMigration carries one batch step of a managed vector-space
	// move. The durable row owns progress; the task only names it.
	TypeEmbeddingMigration = "embedding.migration.v1"
	// TypeEDiscoveryExport carries one asynchronous eDiscovery bundle export job.
	TypeEDiscoveryExport = "compliance.ediscovery.export.v1"

	SchemaIngestion          = "IngestionTaskV1"
	SchemaSync               = "connector.sync.v1"
	SchemaWiki               = "WikiProjectionTaskV1"
	SchemaRelation           = "RelationProjectionTaskV1"
	SchemaAnswer             = "AnswerTaskV1"
	SchemaEmbeddingMigration = "EmbeddingMigrationTaskV1"
	SchemaEDiscoveryExport   = "EDiscoveryExportTaskV1"
)

// Ingestion is one Evidence pipeline stage. It carries ids and an object key,
// never document content.
type Ingestion struct {
	SchemaVersion     string    `json:"schema_version"`
	TenantID          string    `json:"tenant_id"`
	KnowledgeBaseID   string    `json:"knowledge_base_id"`
	DocumentID        string    `json:"document_id"`
	DocumentVersionID string    `json:"document_version_id"`
	PipelineRunID     string    `json:"pipeline_run_id"`
	StageRunID        string    `json:"stage_run_id"`
	TraceID           string    `json:"trace_id"`
	RequestID         string    `json:"request_id"`
	ActorID           string    `json:"actor_id"`
	IdempotencyKey    string    `json:"idempotency_key"`
	ContentHash       string    `json:"content_hash"`
	CreatedAt         time.Time `json:"created_at"`
	TaskType          string    `json:"task_type"`
	Stage             string    `json:"stage"`
	ObjectKey         string    `json:"object_key,omitempty"`
	PackageID         string    `json:"package_id,omitempty"`
	// Queue selects the worker pool. Empty means the ingestion pool; operator
	// retries use the interactive pool so they are not stuck behind bulk work.
	Queue string `json:"queue,omitempty"`
	// TraceParent is the W3C traceparent of the span that created the stage.
	// Workers use it to continue the HTTP trace instead of starting a new one.
	TraceParent string `json:"trace_parent,omitempty"`
}

// Sync names a connector sync run that already exists in PostgreSQL, so a lost
// or duplicated message can never start work the run history does not describe.
type Sync struct {
	SchemaVersion  string    `json:"schemaVersion"`
	TenantID       string    `json:"tenantId"`
	ConnectorID    string    `json:"connectorId"`
	SyncRunID      string    `json:"syncRunId"`
	IdempotencyKey string    `json:"idempotencyKey"`
	Queue          string    `json:"queue"`
	CreatedAt      time.Time `json:"createdAt"`
	TraceParent    string    `json:"trace_parent,omitempty"`
}

// Projection is one Wiki or relation projection stage. It carries ids and a
// stage, never page content or object keys.
type Projection struct {
	SchemaVersion     string `json:"schema_version"`
	TenantID          string `json:"tenant_id"`
	KnowledgeBaseID   string `json:"knowledge_base_id"`
	EvidencePackageID string `json:"evidence_package_id"`
	ProjectionRunID   string `json:"projection_run_id"`
	ProjectionType    string `json:"projection_type"`
	Stage             string `json:"stage"`
	// UnitID names one extraction work unit. Empty means the task runs a stage
	// handler; relation EXTRACT units carry the unit's idempotency key.
	UnitID         string `json:"unit_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
	// Attempt distinguishes queue task ids across independent retries while the
	// stage row keeps the same idempotency key.
	Attempt     int    `json:"attempt"`
	TraceParent string `json:"trace_parent,omitempty"`
}

func (t Projection) QueueID() string {
	return t.IdempotencyKey + ":" + strconv.Itoa(t.Attempt)
}

// Answer asks a worker to generate one recorded question. It carries the
// durable job id and identity ids only: credentials, the principal and the
// authorization scope stay in PostgreSQL (answer_jobs.scope_json), so a queue
// message cannot be replayed into a wider scope. JobID doubles as the Asynq
// task id, which makes redelivery idempotent without colliding on a
// client-supplied request id.
type Answer struct {
	SchemaVersion   string   `json:"schema_version"`
	JobID           string   `json:"job_id"`
	TenantID        string   `json:"tenant_id"`
	SubjectID       string   `json:"subject_id"`
	ConversationID  string   `json:"conversation_id"`
	RequestID       string   `json:"request_id"`
	SessionOverride string   `json:"session_override,omitempty"`
	TagIDs          []string `json:"tag_ids,omitempty"`
	TimeoutSeconds  int      `json:"timeout_seconds,omitempty"`
	TraceParent     string   `json:"trace_parent,omitempty"`
}

// EmbeddingMigration asks a worker to advance one managed embedding migration.
// Progress lives in embedding_migrations; Attempt only separates queue task ids
// so a retried batch is not deduplicated away.
type EmbeddingMigration struct {
	SchemaVersion string    `json:"schema_version"`
	TenantID      string    `json:"tenant_id"`
	MigrationID   string    `json:"migration_id"`
	Attempt       int       `json:"attempt"`
	CreatedAt     time.Time `json:"created_at"`
	TraceParent   string    `json:"trace_parent,omitempty"`
}

func (t EmbeddingMigration) QueueID() string {
	return t.MigrationID + ":" + strconv.Itoa(t.Attempt)
}

// EDiscoveryExport asks a worker to assemble one tenant-scoped eDiscovery ZIP
// archive with a SHA-256 manifest in object storage.
type EDiscoveryExport struct {
	SchemaVersion string    `json:"schema_version"`
	TenantID      string    `json:"tenant_id"`
	ExportID      string    `json:"export_id"`
	CreatedAt     time.Time `json:"created_at"`
	TraceParent   string    `json:"trace_parent,omitempty"`
}
