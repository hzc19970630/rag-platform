// Package provenance implements B18 evidence-chain audit enhancement:
// W3C PROV-O (JSON-LD & RDF/Turtle) provenance export for answers and
// point-in-time evidence snapshot queries directly over existing PostgreSQL
// tables with strict O(n) batched reads and zero additional storage engines.
package provenance

import (
	"encoding/json"
	"time"
)

const (
	FormatJSON   = "json"
	FormatJSONLD = "jsonld"
	FormatTurtle = "turtle"

	ProvNamespace = "http://www.w3.org/ns/prov#"
	XSDNamespace  = "http://www.w3.org/2001/XMLSchema#"
	RAGNamespace  = "https://rag-platform.local/ns/provenance#"

	LifecycleActive       = "active"
	LifecycleSoftDeleted  = "soft_deleted"
	LifecycleMetadataOnly = "metadata_only"
	LifecyclePurged       = "purged"

	DriftUnchanged         = "unchanged"
	DriftChunkEdited       = "chunk_edited"
	DriftNewVersion        = "new_version_published"
	DriftDocumentDeleted   = "document_deleted"
	DriftContentPurged     = "content_purged"
	DriftSourcePurged      = "purged"
	defaultSnapshotLimit   = 50
	maxSnapshotLimit       = 200
	maxLinkedAuditAnchors  = 200
	maxBatchedINClauseSize = 500
)

// AnswerProvenance is the complete structured provenance chain for one
// assistant answer: answer -> citation -> chunk/table -> document version ->
// ingestion pipeline run (+ stages) -> document (+ connector origin, evidence
// package, and B8 tamper-evident audit anchors).
type AnswerProvenance struct {
	TenantID         string                `json:"tenantId"`
	KnowledgeBaseID  string                `json:"knowledgeBaseId"`
	ConversationID   string                `json:"conversationId"`
	DigestAlg        string                `json:"digestAlg,omitempty"`
	TextIncluded     bool                  `json:"textIncluded"`
	GeneratedAt      time.Time             `json:"generatedAt"`
	Answer           AnswerNode            `json:"answer"`
	Question         *QuestionNode         `json:"question,omitempty"`
	Generation       GenerationActivity    `json:"generation"`
	Citations        []CitationNode        `json:"citations"`
	Chunks           []ChunkNode           `json:"chunks"`
	TableSpans       []TableSpanNode       `json:"tableSpans"`
	DocumentVersions []DocumentVersionNode `json:"documentVersions"`
	PipelineRuns     []PipelineRunNode     `json:"pipelineRuns"`
	EvidencePackages []EvidencePackageNode `json:"evidencePackages"`
	Documents        []DocumentNode        `json:"documents"`
	ConnectorSources []ConnectorSourceNode `json:"connectorSources"`
	AuditAnchors     []AuditAnchorNode     `json:"auditAnchors"`
	Drift            DriftSummary          `json:"drift"`
}

type AnswerNode struct {
	MessageID                 string    `json:"messageId"`
	UserID                    string    `json:"userId"`
	Status                    string    `json:"status"`
	DigestAlg                 string    `json:"digestAlg,omitempty"`
	ContentSHA256             string    `json:"contentSha256"`
	ContentLength             int       `json:"contentLength"`
	Content                   string    `json:"content,omitempty"`
	AuthorizationScopeVersion string    `json:"authorizationScopeVersion,omitempty"`
	ErrorCode                 string    `json:"errorCode,omitempty"`
	CreatedAt                 time.Time `json:"createdAt"`
}

type QuestionNode struct {
	MessageID     string    `json:"messageId"`
	UserID        string    `json:"userId"`
	DigestAlg     string    `json:"digestAlg,omitempty"`
	ContentSHA256 string    `json:"contentSha256"`
	ContentLength int       `json:"contentLength"`
	Content       string    `json:"content,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

type GenerationActivity struct {
	ActivityID         string          `json:"activityId"`
	RequestID          string          `json:"requestId"`
	UserID             string          `json:"userId"`
	Model              string          `json:"model,omitempty"`
	LatencyMS          int64           `json:"latencyMs"`
	Status             string          `json:"status"`
	StartedAt          time.Time       `json:"startedAt"`
	EndedAt            time.Time       `json:"endedAt"`
	QueryPlan          json.RawMessage `json:"queryPlan,omitempty"`
	CitationValidation json.RawMessage `json:"citationValidation,omitempty"`
	TokenUsage         json.RawMessage `json:"tokenUsage,omitempty"`
}

type CitationNode struct {
	CitationID        string    `json:"citationId"`
	CitationIndex     int       `json:"citationIndex"`
	Rank              int       `json:"rank"`
	Score             float64   `json:"score"`
	DocumentID        string    `json:"documentId"`
	DocumentVersionID string    `json:"documentVersionId,omitempty"`
	ChunkID           string    `json:"chunkId,omitempty"`
	ChunkRevision     int       `json:"chunkRevision,omitempty"`
	TableAssetID      string    `json:"tableAssetId,omitempty"`
	Sheet             string    `json:"sheet,omitempty"`
	RowStart          int       `json:"rowStart,omitempty"`
	RowEnd            int       `json:"rowEnd,omitempty"`
	Quote             string    `json:"quote,omitempty"`
	DigestAlg         string    `json:"digestAlg,omitempty"`
	QuoteSHA256       string    `json:"quoteSha256,omitempty"`
	ContentPurged     bool      `json:"contentPurged,omitempty"`
	LifecycleStatus   string    `json:"lifecycleStatus"`
	DriftStatus       string    `json:"driftStatus"`
	CreatedAt         time.Time `json:"createdAt"`
}

type ChunkNode struct {
	ChunkID           string    `json:"chunkId"`
	DocumentID        string    `json:"documentId"`
	DocumentVersionID string    `json:"documentVersionId"`
	Ordinal           int       `json:"ordinal"`
	CitedRevision     int       `json:"citedRevision"`
	CurrentRevision   int       `json:"currentRevision"`
	ContentHash       string    `json:"contentHash,omitempty"`
	HeadingPath       string    `json:"headingPath,omitempty"`
	PageNumber        int       `json:"pageNumber,omitempty"`
	SourcePath        string    `json:"sourcePath,omitempty"`
	StartOffset       int       `json:"startOffset,omitempty"`
	EndOffset         int       `json:"endOffset,omitempty"`
	Editor            string    `json:"editor,omitempty"`
	EditReason        string    `json:"editReason,omitempty"`
	Content           string    `json:"content,omitempty"`
	ContentPurged     bool      `json:"contentPurged,omitempty"`
	Available         bool      `json:"available"`
	LifecycleStatus   string    `json:"lifecycleStatus"`
	DriftStatus       string    `json:"driftStatus"`
	CreatedAt         time.Time `json:"createdAt"`
}

type TableSpanNode struct {
	SpanID            string    `json:"spanId"`
	TableAssetID      string    `json:"tableAssetId"`
	DocumentID        string    `json:"documentId"`
	DocumentVersionID string    `json:"documentVersionId,omitempty"`
	Sheet             string    `json:"sheet"`
	RowStart          int       `json:"rowStart"`
	RowEnd            int       `json:"rowEnd"`
	RowCount          int64     `json:"rowCount,omitempty"`
	StorageMode       string    `json:"storageMode,omitempty"`
	Available         bool      `json:"available"`
	LifecycleStatus   string    `json:"lifecycleStatus"`
	CreatedAt         time.Time `json:"createdAt"`
}

type DocumentVersionNode struct {
	DocumentVersionID string    `json:"documentVersionId"`
	DocumentID        string    `json:"documentId"`
	Version           int       `json:"version"`
	ContentHash       string    `json:"contentHash,omitempty"`
	SizeBytes         int64     `json:"sizeBytes"`
	ACLVersion        int64     `json:"aclVersion"`
	Status            string    `json:"status"`
	IndexMode         string    `json:"indexMode,omitempty"`
	StorageMode       string    `json:"storageMode,omitempty"`
	ParseStatus       string    `json:"parseStatus,omitempty"`
	Available         bool      `json:"available"`
	LifecycleStatus   string    `json:"lifecycleStatus"`
	CreatedAt         time.Time `json:"createdAt"`
}

type StageRunNode struct {
	Stage       string     `json:"stage"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	ErrorCode   string     `json:"errorCode,omitempty"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

type PipelineRunNode struct {
	PipelineRunID     string         `json:"pipelineRunId"`
	PipelineType      string         `json:"pipelineType"`
	DocumentID        string         `json:"documentId"`
	DocumentVersionID string         `json:"documentVersionId"`
	RequestID         string         `json:"requestId,omitempty"`
	TraceID           string         `json:"traceId,omitempty"`
	Status            string         `json:"status"`
	ErrorCode         string         `json:"errorCode,omitempty"`
	Stages            []StageRunNode `json:"stages"`
	CreatedAt         time.Time      `json:"createdAt"`
	UpdatedAt         time.Time      `json:"updatedAt"`
}

type EvidencePackageNode struct {
	PackageID         string     `json:"packageId"`
	DocumentVersionID string     `json:"documentVersionId"`
	ContentHash       string     `json:"contentHash"`
	ACLVersion        int64      `json:"aclVersion"`
	Status            string     `json:"status"`
	PublishedAt       *time.Time `json:"publishedAt,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
}

type DocumentNode struct {
	DocumentID      string     `json:"documentId"`
	KnowledgeBaseID string     `json:"knowledgeBaseId"`
	Filename        string     `json:"filename,omitempty"`
	MimeType        string     `json:"mimeType,omitempty"`
	FolderID        string     `json:"folderId,omitempty"`
	OwnerID         string     `json:"ownerId,omitempty"`
	LatestVersionID string     `json:"latestVersionId,omitempty"`
	Status          string     `json:"status"`
	LifecycleStatus string     `json:"lifecycleStatus"`
	Available       bool       `json:"available"`
	MetadataOnly    bool       `json:"metadataOnly,omitempty"`
	DeletedAt       *time.Time `json:"deletedAt,omitempty"`
	DeletedBy       string     `json:"deletedBy,omitempty"`
	PurgeAfter      *time.Time `json:"purgeAfter,omitempty"`
	PurgedContentAt *time.Time `json:"purgedContentAt,omitempty"`
	CreatedAt       *time.Time `json:"createdAt,omitempty"`
}

type ConnectorSourceNode struct {
	ConnectorID       string     `json:"connectorId"`
	DocumentID        string     `json:"documentId"`
	DocumentVersionID string     `json:"documentVersionId,omitempty"`
	ExternalID        string     `json:"externalId"`
	RemotePath        string     `json:"remotePath,omitempty"`
	RemoteVersion     string     `json:"remoteVersion,omitempty"`
	ContentHash       string     `json:"contentHash,omitempty"`
	Status            string     `json:"status"`
	LastSyncedAt      *time.Time `json:"lastSyncedAt,omitempty"`
}

type AuditAnchorNode struct {
	AuditID      uint64    `json:"auditId"`
	ActorID      string    `json:"actorId"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resourceType"`
	ResourceID   string    `json:"resourceId"`
	Allowed      bool      `json:"allowed"`
	ChainSeq     int64     `json:"chainSeq,omitempty"`
	EntryHash    string    `json:"entryHash,omitempty"`
	HashAlg      string    `json:"hashAlg,omitempty"`
	HashKID      string    `json:"hashKid,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

type DriftSummary struct {
	HasDrift         bool `json:"hasDrift"`
	TotalCitations   int  `json:"totalCitations"`
	UnchangedCount   int  `json:"unchangedCount"`
	ChunkEditedCount int  `json:"chunkEditedCount"`
	NewVersionCount  int  `json:"newVersionCount"`
	DeletedCount     int  `json:"deletedCount"`
	PurgedCount      int  `json:"purgedCount"`
}

// PointInTimeQuery configures a point-in-time evidence snapshot lookup.
type PointInTimeQuery struct {
	KnowledgeBaseID string
	At              time.Time
	DocumentID      string
	Limit           int
	Offset          int
	IncludeText     bool
}

// PointInTimeSnapshot reconstructs the active searchable evidence state of a
// knowledge base (or a single document with chunk-level revisions) at timestamp At.
type PointInTimeSnapshot struct {
	TenantID          string             `json:"tenantId"`
	KnowledgeBaseID   string             `json:"knowledgeBaseId"`
	KnowledgeBaseName string             `json:"knowledgeBaseName"`
	SnapshotAt        time.Time          `json:"snapshotAt"`
	DocumentFilterID  string             `json:"documentId,omitempty"`
	TextIncluded      bool               `json:"textIncluded"`
	TotalDocuments    int64              `json:"totalDocuments"`
	Limit             int                `json:"limit"`
	Offset            int                `json:"offset"`
	Documents         []SnapshotDocument `json:"documents"`
	Chunks            []SnapshotChunk    `json:"chunks,omitempty"`
	GeneratedAt       time.Time          `json:"generatedAt"`
}

type SnapshotDocument struct {
	DocumentID             string     `json:"documentId"`
	Filename               string     `json:"filename"`
	MimeType               string     `json:"mimeType"`
	FolderID               string     `json:"folderId,omitempty"`
	OwnerID                string     `json:"ownerId,omitempty"`
	ActiveVersionID        string     `json:"activeVersionId,omitempty"`
	ActiveVersionNumber    int        `json:"activeVersionNumber,omitempty"`
	ActiveContentHash      string     `json:"activeContentHash,omitempty"`
	ActiveSizeBytes        int64      `json:"activeSizeBytes,omitempty"`
	ActiveACLVersion       int64      `json:"activeAclVersion,omitempty"`
	ActiveVersionCreatedAt *time.Time `json:"activeVersionCreatedAt,omitempty"`
	EvidencePackageID      string     `json:"evidencePackageId,omitempty"`
	EvidencePublishedAt    *time.Time `json:"evidencePublishedAt,omitempty"`
	PipelineRunID          string     `json:"pipelineRunId,omitempty"`
	PipelineStatus         string     `json:"pipelineStatus,omitempty"`
	CurrentLatestVersionID string     `json:"currentLatestVersionId,omitempty"`
	CurrentLifecycleStatus string     `json:"currentLifecycleStatus"`
	DriftStatus            string     `json:"driftStatus"`
	MetadataOnly           bool       `json:"metadataOnly,omitempty"`
	DeletedAt              *time.Time `json:"deletedAt,omitempty"`
	PurgedContentAt        *time.Time `json:"purgedContentAt,omitempty"`
	CreatedAt              time.Time  `json:"createdAt"`
}

type SnapshotChunk struct {
	ChunkID           string    `json:"chunkId"`
	DocumentID        string    `json:"documentId"`
	DocumentVersionID string    `json:"documentVersionId"`
	Ordinal           int       `json:"ordinal"`
	ActiveRevision    int       `json:"activeRevision"`
	CurrentRevision   int       `json:"currentRevision"`
	ContentHash       string    `json:"contentHash"`
	HeadingPath       string    `json:"headingPath,omitempty"`
	PageNumber        int       `json:"pageNumber,omitempty"`
	SourcePath        string    `json:"sourcePath,omitempty"`
	Editor            string    `json:"editor,omitempty"`
	Content           string    `json:"content,omitempty"`
	ContentPurged     bool      `json:"contentPurged,omitempty"`
	DriftStatus       string    `json:"driftStatus"`
	RevisionCreatedAt time.Time `json:"revisionCreatedAt"`
}

// ExportResult holds a rendered, signed provenance document ready for HTTP download.
type ExportResult struct {
	Format      string
	ContentType string
	Filename    string
	Body        []byte
	DigestAlg   string
	Digest      string
	SHA256      string
	Signature   string
	SignAlg     string
	SignKID     string
	NodeCount   int
	GeneratedAt time.Time
}
