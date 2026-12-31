package models

import (
	"time"

	"gorm.io/gorm"
)

const (
	AuthSourceExternal = "external"
	AuthSourceLocal    = "local"
)

type User struct {
	ID                    string     `gorm:"primaryKey;size:64" json:"id"`
	Email                 string     `gorm:"size:255;not null" json:"email"`
	DisplayName           string     `gorm:"size:255;not null" json:"displayName"`
	OIDCIssuer            string     `gorm:"column:oidc_issuer;size:512;not null;default:''" json:"-"`
	OIDCSubject           string     `gorm:"column:oidc_subject;size:255;not null;default:''" json:"-"`
	LDAPDN                string     `gorm:"column:ldap_dn;size:512;not null;default:''" json:"-"`
	AuthSource            string     `gorm:"column:auth_source;size:32;not null;default:'external'" json:"authSource,omitempty"`
	PasswordHash          string     `gorm:"column:password_hash;type:text;not null;default:''" json:"-"`
	MustChangePassword    bool       `gorm:"column:must_change_password;not null;default:false" json:"mustChangePassword,omitempty"`
	PasswordUpdatedAt     *time.Time `gorm:"column:password_updated_at" json:"-"`
	MFAEnabled            bool       `gorm:"column:mfa_enabled;not null;default:false" json:"mfaEnabled,omitempty"`
	MFATOTPSecretCipher   string     `gorm:"column:mfa_totp_secret_cipher;type:text;not null;default:''" json:"-"`
	MFATOTPPendingCipher  string     `gorm:"column:mfa_totp_pending_cipher;type:text;not null;default:''" json:"-"`
	MFARecoveryCodeHashes string     `gorm:"column:mfa_recovery_code_hashes;type:jsonb;not null;default:'[]'" json:"-"`
	MFAEnrolledAt         *time.Time `gorm:"column:mfa_enrolled_at" json:"-"`
	MFALastTOTPStep       int64      `gorm:"column:mfa_last_totp_step;not null;default:0" json:"-"`
	CreatedAt             time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt             time.Time  `gorm:"not null" json:"updatedAt"`
}

func (User) TableName() string { return "users" }

func (u *User) BeforeCreate(_ *gorm.DB) error {
	if u.MFARecoveryCodeHashes == "" {
		u.MFARecoveryCodeHashes = "[]"
	}
	return nil
}

type Tenant struct {
	ID    string `gorm:"primaryKey;size:64" json:"id"`
	Name  string `gorm:"size:255;not null" json:"name"`
	Quota string `gorm:"type:jsonb;not null;default:'{}'" json:"quota"`
	// RetrievalConfig and ChunkingConfig are the tenant tier of the business
	// configuration chain. They are business policy, so they live in the
	// database rather than env; deployment connection settings stay in config.
	RetrievalConfig string    `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	ChunkingConfig  string    `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	OCRVisionModel  string    `gorm:"column:ocr_vision_model;size:128;not null;default:''" json:"-"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (Tenant) TableName() string { return "tenants" }

// AuthSession is the server-side half of a signed session token. The JWT alone
// is not enough to authenticate: logout and key rotation revoke the row, so a
// stolen token stops working immediately instead of when it expires.
type AuthSession struct {
	ID         string     `gorm:"primaryKey;size:64" json:"id"`
	UserID     string     `gorm:"size:64;not null;index" json:"userId"`
	TenantID   string     `gorm:"size:64;not null;index" json:"tenantId"`
	TokenID    string     `gorm:"size:64;not null;uniqueIndex" json:"-"`
	ExpiresAt  time.Time  `gorm:"not null" json:"expiresAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	LastSeenAt time.Time  `gorm:"not null" json:"lastSeenAt"`
	UserAgent  string     `gorm:"size:512;not null;default:''" json:"userAgent"`
	IPAddress  string     `gorm:"size:128;not null;default:''" json:"ipAddress"`
	CreatedAt  time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt  time.Time  `gorm:"not null" json:"updatedAt"`
}

func (AuthSession) TableName() string { return "auth_sessions" }

// APIKey stores only the hash. The raw key is returned once at creation, and
// the prefix is a non-secret lookup handle so authentication does not scan every
// row.
type APIKey struct {
	ID                 string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID           string     `gorm:"size:64;not null;index" json:"tenantId"`
	CreatedBy          string     `gorm:"size:64;not null" json:"createdBy"`
	Name               string     `gorm:"size:255;not null" json:"name"`
	KeyPrefix          string     `gorm:"size:32;not null;uniqueIndex" json:"keyPrefix"`
	KeyHash            string     `gorm:"size:128;not null;uniqueIndex" json:"-"`
	Capabilities       string     `gorm:"type:jsonb;not null;default:'[]'" json:"capabilities"`
	KnowledgeBaseIDs   string     `gorm:"type:jsonb;not null;default:'[]'" json:"knowledgeBaseIds"`
	AllowedMCPTools    string     `gorm:"column:allowed_mcp_tools;type:jsonb;not null;default:'[]'" json:"allowedMcpTools"`
	RateLimitPerMinute *int       `gorm:"column:rate_limit_per_minute" json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	RevokedAt          *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt          time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt          time.Time  `gorm:"not null" json:"updatedAt"`
}

func (APIKey) TableName() string { return "api_keys" }

// MCPToolInvocation records one authenticated API-key request carrying X-MCP-Tool.
type MCPToolInvocation struct {
	ID         uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	TenantID   string    `gorm:"size:64;not null;index" json:"tenantId"`
	APIKeyID   string    `gorm:"column:api_key_id;size:64;not null;index" json:"apiKeyId"`
	ActorID    string    `gorm:"column:actor_id;size:64;not null" json:"actorId"`
	ToolName   string    `gorm:"column:tool_name;size:64;not null" json:"toolName"`
	ClientName string    `gorm:"column:client_name;size:128;not null;default:''" json:"clientName"`
	Method     string    `gorm:"size:16;not null" json:"method"`
	Path       string    `gorm:"size:255;not null" json:"path"`
	StatusCode int       `gorm:"column:status_code;not null" json:"statusCode"`
	Outcome    string    `gorm:"size:32;not null" json:"outcome"`
	ErrorCode  string    `gorm:"column:error_code;size:64;not null;default:''" json:"errorCode"`
	DurationMS int64     `gorm:"column:duration_ms;not null;default:0" json:"durationMs"`
	RequestID  string    `gorm:"column:request_id;size:128;not null;default:''" json:"requestId"`
	CreatedAt  time.Time `gorm:"not null" json:"createdAt"`
}

func (MCPToolInvocation) TableName() string { return "mcp_tool_invocations" }

type AuthorizationRevision struct {
	TenantID  string    `gorm:"primaryKey;size:64" json:"tenantId"`
	Revision  int64     `gorm:"not null;default:1" json:"revision"`
	UpdatedAt time.Time `gorm:"not null" json:"updatedAt"`
}

func (AuthorizationRevision) TableName() string { return "authorization_revisions" }

type Membership struct {
	TenantID  string    `gorm:"primaryKey;size:64" json:"tenantId"`
	UserID    string    `gorm:"primaryKey;size:64" json:"userId"`
	Role      string    `gorm:"size:32;not null" json:"role"`
	CreatedAt time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt time.Time `gorm:"not null" json:"updatedAt"`
}

func (Membership) TableName() string { return "memberships" }

type KnowledgeBase struct {
	ID          string `gorm:"primaryKey;size:64" json:"id"`
	TenantID    string `gorm:"size:64;not null;index" json:"tenantId"`
	OwnerID     string `gorm:"size:64;not null" json:"ownerId"`
	Name        string `gorm:"size:255;not null" json:"name"`
	Description string `gorm:"type:text;not null;default:''" json:"description"`
	// EmbeddingModel and EmbeddingDimension pin the vector space this knowledge
	// base is written and queried in. The binding is set at creation and cannot
	// be changed once documents exist; the managed rebuild moves both together.
	EmbeddingModel     string `gorm:"size:128;not null;default:''" json:"embeddingModel"`
	EmbeddingDimension int    `gorm:"not null;default:0" json:"embeddingDimension"`
	// PresetName/Version record the B23 pack this knowledge base was created
	// from. ChunkingConfig keeps the pack defaults local to this knowledge base.
	PresetName     string `gorm:"size:64;not null;default:''" json:"presetName"`
	PresetVersion  string `gorm:"size:32;not null;default:''" json:"presetVersion"`
	ChunkingConfig string `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	// ChatModel and RerankModel are runtime bindings resolved through the model
	// registry. Empty means inherit the deployment default. The version columns
	// make an in-place provider upgrade visible in the binding audit.
	ChatModel          string `gorm:"size:128;not null;default:''" json:"-"`
	ChatModelVersion   string `gorm:"size:64;not null;default:''" json:"-"`
	RerankModel        string `gorm:"size:128;not null;default:''" json:"-"`
	RerankModelVersion string `gorm:"size:64;not null;default:''" json:"-"`
	// ChatFallbackModels and OCRFallbackModels store ordered JSON arrays of
	// backup model names used when the primary provider returns 429, pre-first-byte
	// 5xx, or fails pre-flight health checks (B41).
	ChatFallbackModels string `gorm:"column:chat_fallback_models;type:jsonb;not null;default:'[]'" json:"-"`
	OCRFallbackModels  string `gorm:"column:ocr_fallback_models;type:jsonb;not null;default:'[]'" json:"-"`
	ACLVersion         int64  `gorm:"not null;default:1" json:"aclVersion"`
	// RetrievalConfig is the knowledge-base tier of the retrieval parameter
	// override chain (YAML defaults -> knowledge base -> session). Stored in the
	// database because it is tenant-scoped, runtime-changeable and auditable.
	RetrievalConfig string `gorm:"type:jsonb;not null;default:'{}'" json:"retrievalConfig"`
	// IndexingStrategy holds the vector/keyword/wiki/graph capability switches.
	IndexingStrategy string `gorm:"type:jsonb;not null;default:'{}'" json:"indexingStrategy"`
	// TableQAEnabled is auto|on|off. auto enables the tool layer only when the
	// knowledge base currently has a ready table asset.
	TableQAEnabled string    `gorm:"column:table_qa_enabled;size:16;not null;default:'auto'" json:"tableQaEnabled"`
	CreatedAt      time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"not null" json:"updatedAt"`
}

func (KnowledgeBase) TableName() string { return "knowledge_bases" }

type KnowledgeBaseMember struct {
	KnowledgeBaseID string    `gorm:"primaryKey;size:64" json:"knowledgeBaseId"`
	UserID          string    `gorm:"primaryKey;size:64" json:"userId"`
	Role            string    `gorm:"size:32;not null" json:"role"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (KnowledgeBaseMember) TableName() string { return "knowledge_base_members" }

type AuditLog struct {
	ID           uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	TenantID     string    `gorm:"size:64;not null;index" json:"tenantId"`
	ActorID      string    `gorm:"size:64;not null" json:"actorId"`
	Action       string    `gorm:"size:64;not null" json:"action"`
	ResourceType string    `gorm:"size:64;not null" json:"resourceType"`
	ResourceID   string    `gorm:"size:128;not null" json:"resourceId"`
	Allowed      bool      `gorm:"not null" json:"allowed"`
	Reason       string    `gorm:"type:text;not null;default:''" json:"reason"`
	RequestID    string    `gorm:"size:128;not null;default:''" json:"requestId"`
	IPAddress    string    `gorm:"size:128;not null;default:''" json:"ipAddress"`
	UserAgent    string    `gorm:"size:512;not null;default:''" json:"userAgent"`
	ChainSeq     int64     `gorm:"column:chain_seq;not null;default:0" json:"chainSeq,omitempty"`
	PrevHash     string    `gorm:"column:prev_hash;size:64;not null;default:''" json:"prevHash,omitempty"`
	EntryHash    string    `gorm:"column:entry_hash;size:64;not null;default:''" json:"entryHash,omitempty"`
	HashAlg      string    `gorm:"column:hash_alg;size:32;not null;default:'legacy'" json:"hashAlg,omitempty"`
	HashKID      string    `gorm:"column:hash_kid;size:64;not null;default:''" json:"hashKid,omitempty"`
	CreatedAt    time.Time `gorm:"not null" json:"createdAt"`
}

func (AuditLog) TableName() string { return "audit_logs" }

type Document struct {
	ID                string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID          string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string     `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	OwnerID           string     `gorm:"size:64;not null" json:"ownerId"`
	Filename          string     `gorm:"size:512;not null" json:"filename"`
	MimeType          string     `gorm:"size:128;not null" json:"mimeType"`
	Status            string     `gorm:"size:32;not null" json:"status"`
	LatestVersionID   string     `gorm:"size:64" json:"latestVersionId"`
	IndexMode         string     `gorm:"size:16;not null;default:''" json:"indexMode"`
	FolderID          string     `gorm:"size:64;default:null" json:"folderId"`
	DeletedAt         *time.Time `json:"deletedAt,omitempty"`
	DeletedBy         string     `gorm:"size:64;not null;default:''" json:"deletedBy,omitempty"`
	PurgeAfter        *time.Time `json:"purgeAfter,omitempty"`
	RestoredAt        *time.Time `json:"restoredAt,omitempty"`
	MetadataOnly      bool       `gorm:"column:metadata_only;not null" json:"metadataOnly"`
	PurgedContentAt   *time.Time `gorm:"column:purged_content_at" json:"purgedContentAt,omitempty"`
	SourceACLEnforced bool       `gorm:"column:source_acl_enforced;not null;default:false" json:"sourceAclEnforced,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updatedAt"`
}

func (Document) TableName() string { return "documents" }

// Folder is one node of the knowledge-space folder tree. Path is the
// materialized chain of folder ids used for subtree queries and future
// authorization prefixes; depth counts from 1 at the root level.
type Folder struct {
	ID              string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	ParentID        *string   `gorm:"size:64" json:"parentId"`
	Name            string    `gorm:"size:255;not null" json:"name"`
	Path            string    `gorm:"size:4096;not null" json:"path"`
	Depth           int       `gorm:"not null" json:"depth"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (Folder) TableName() string { return "folders" }

// FolderACLEntry grants additive viewer/editor permission on one folder and
// its subtree (folders.path prefix inheritance) without introducing deny rules.
// PrincipalType is "user" (default, B6-c compatible), "department" (subtree
// inheritance along departments.path), or "group" (SCIM group).
type FolderACLEntry struct {
	TenantID          string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	FolderID          string    `gorm:"primaryKey;size:64" json:"folderId"`
	PrincipalType     string    `gorm:"primaryKey;size:32;not null;default:'user'" json:"principalType"`
	PrincipalID       string    `gorm:"primaryKey;size:64;not null;default:''" json:"principalId"`
	UserID            string    `gorm:"size:64;index" json:"userId,omitempty"`
	Role              string    `gorm:"size:32;not null" json:"role"`
	SourceConnectorID string    `gorm:"column:source_connector_id;size:64;not null;default:''" json:"sourceConnectorId,omitempty"`
	ExternalKey       string    `gorm:"column:external_key;size:255;not null;default:''" json:"externalKey,omitempty"`
	CreatedAt         time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time `gorm:"not null" json:"updatedAt"`
}

func (FolderACLEntry) TableName() string { return "folder_acl_entries" }

func (e *FolderACLEntry) EffectivePrincipalType() string {
	if e.PrincipalType == "" {
		return FolderACLPrincipalUser
	}
	return e.PrincipalType
}

func (e *FolderACLEntry) EffectivePrincipalID() string {
	if e.PrincipalID != "" {
		return e.PrincipalID
	}
	return e.UserID
}

func (e *FolderACLEntry) BeforeCreate(_ *gorm.DB) error {
	e.normalizePrincipal()
	return nil
}

func (e *FolderACLEntry) BeforeSave(_ *gorm.DB) error {
	e.normalizePrincipal()
	return nil
}

func (e *FolderACLEntry) normalizePrincipal() {
	if e.PrincipalType == "" {
		e.PrincipalType = FolderACLPrincipalUser
	}
	if e.PrincipalType == FolderACLPrincipalUser {
		if e.PrincipalID == "" {
			e.PrincipalID = e.UserID
		}
		if e.UserID == "" {
			e.UserID = e.PrincipalID
		}
	} else {
		e.UserID = ""
	}
}

// UploadSession is one resumable upload: bytes live in object storage while
// this row tracks the multipart upload, quota reservation and completion
// result. A batch upload is N rows; there is no batch parent row.
type UploadSession struct {
	ID                string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID          string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string     `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentID        string     `gorm:"size:64;not null" json:"documentId"`
	VersionID         string     `gorm:"size:64;not null" json:"versionId"`
	FolderID          string     `gorm:"size:64" json:"folderId,omitempty"`
	TagIDs            string     `gorm:"column:tag_ids;type:jsonb;not null;default:'[]'" json:"-"`
	Filename          string     `gorm:"size:512;not null" json:"filename"`
	MimeType          string     `gorm:"size:128;not null" json:"mimeType"`
	SizeBytes         int64      `gorm:"not null" json:"sizeBytes"`
	PartSize          int64      `gorm:"not null" json:"partSize"`
	PartCount         int        `gorm:"not null" json:"partCount"`
	ObjectKey         string     `gorm:"size:1024;not null" json:"objectKey"`
	MultipartUploadID string     `gorm:"size:512;not null;default:''" json:"multipartUploadId"`
	Transport         string     `gorm:"size:16;not null" json:"transport"`
	Status            string     `gorm:"size:16;not null" json:"status"`
	ReservedBytes     int64      `gorm:"not null;default:0" json:"reservedBytes"`
	IdempotencyKey    string     `gorm:"size:255;not null" json:"idempotencyKey"`
	CreatedBy         string     `gorm:"size:64;not null" json:"createdBy"`
	ResultDocumentID  string     `gorm:"size:64;not null;default:''" json:"resultDocumentId,omitempty"`
	ResultVersionID   string     `gorm:"size:64;not null;default:''" json:"resultVersionId,omitempty"`
	ResultPipelineID  string     `gorm:"size:64;not null;default:''" json:"resultPipelineId,omitempty"`
	ErrorCode         string     `gorm:"size:128;not null;default:''" json:"errorCode,omitempty"`
	ErrorMessage      string     `gorm:"type:text;not null;default:''" json:"errorMessage,omitempty"`
	ExpiresAt         time.Time  `gorm:"not null" json:"expiresAt"`
	CompletedAt       *time.Time `json:"completedAt,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updatedAt"`
}

func (UploadSession) TableName() string { return "upload_sessions" }

// Tag is a manual, knowledge-base-scoped label. Tags only narrow lists and
// retrieval; they never grant access.
type Tag struct {
	ID              string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	Name            string    `gorm:"size:64;not null" json:"name"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (Tag) TableName() string { return "tags" }

type DocumentTag struct {
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentID      string    `gorm:"primaryKey;size:64" json:"documentId"`
	TagID           string    `gorm:"primaryKey;size:64" json:"tagId"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
}

func (DocumentTag) TableName() string { return "document_tags" }

// DocumentVersion is one immutable parse of a document. Its object storage
// locations stay server side: SourceObjectKey and NormalizedKey are deliberately
// not serialized, so API responses describe versions without handing out object
// addresses or credentials.
type DocumentVersion struct {
	ID              string `gorm:"primaryKey;size:64" json:"id"`
	DocumentID      string `gorm:"size:64;not null;index" json:"documentId"`
	TenantID        string `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	Version         int    `gorm:"not null" json:"version"`
	ContentHash     string `gorm:"size:64;not null" json:"contentHash"`
	SizeBytes       int64  `gorm:"not null" json:"sizeBytes"`
	SourceObjectKey string `gorm:"size:1024;not null" json:"-"`
	NormalizedKey   string `gorm:"size:1024" json:"-"`
	Filename        string `gorm:"column:filename;type:text;not null;default:''" json:"filename,omitempty"`
	MimeType        string `gorm:"column:mime_type;type:text;not null;default:''" json:"mimeType,omitempty"`
	Status          string `gorm:"size:32;not null" json:"status"`
	ACLVersion      int64  `gorm:"not null" json:"aclVersion"`
	IndexMode       string `gorm:"size:16;not null;default:''" json:"indexMode"`
	StorageMode     string `gorm:"size:16;not null;default:'full'" json:"storageMode"`
	ParseStatus     string `gorm:"size:16;not null;default:''" json:"parseStatus"`
	ParseTruncated  bool   `gorm:"not null;default:false" json:"parseTruncated"`
	ParsedSheets    int    `gorm:"not null;default:0" json:"parsedSheets"`
	ParsedRows      int64  `gorm:"not null;default:0" json:"parsedRows"`
	KeywordRows     int64  `gorm:"not null;default:0" json:"keywordRows"`
	CoverageKnown   bool   `gorm:"not null;default:false" json:"coverageKnown"`
	VectorRows      int64  `gorm:"not null;default:0" json:"vectorRows"`
	TotalRows       int64  `gorm:"not null;default:0" json:"totalRows"`
	VectorSheets    int    `gorm:"not null;default:0" json:"vectorSheets"`
	TotalSheets     int    `gorm:"not null;default:0" json:"totalSheets"`
	SkippedImages   int    `gorm:"not null;default:0" json:"skippedImages"`
	SkippedCharts   int    `gorm:"not null;default:0" json:"skippedCharts"`
	SkippedNotes    int    `gorm:"not null;default:0" json:"skippedNotes"`
	// PageCoverage is the B7a per-page manifest (text/chart/ocr/media_skipped).
	PageCoverage    string    `gorm:"column:page_coverage;type:jsonb;not null;default:'[]'" json:"pageCoverage"`
	VectorTokens    int64     `gorm:"not null;default:0" json:"vectorTokens"`
	EstimatedTokens int64     `gorm:"not null;default:0" json:"estimatedTokens"`
	ErrorCode       string    `gorm:"size:128" json:"errorCode"`
	ErrorMessage    string    `gorm:"type:text" json:"errorMessage"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (DocumentVersion) TableName() string { return "document_versions" }

type PipelineRun struct {
	ID                string    `gorm:"primaryKey;size:64" json:"id"`
	PipelineType      string    `gorm:"size:32;not null" json:"pipelineType"`
	TenantID          string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentID        string    `gorm:"size:64;not null" json:"documentId"`
	DocumentVersionID string    `gorm:"size:64;not null;index" json:"documentVersionId"`
	RequestID         string    `gorm:"size:128;not null" json:"requestId"`
	TraceID           string    `gorm:"size:128;not null" json:"traceId"`
	IdempotencyKey    string    `gorm:"size:255;not null;uniqueIndex" json:"idempotencyKey"`
	Status            string    `gorm:"size:32;not null" json:"status"`
	ErrorCode         string    `gorm:"size:128" json:"errorCode"`
	ErrorMessage      string    `gorm:"type:text" json:"errorMessage"`
	CreatedAt         time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time `gorm:"not null" json:"updatedAt"`
}

func (PipelineRun) TableName() string { return "pipeline_runs" }

type StageRun struct {
	ID             uint64     `gorm:"primaryKey;autoIncrement" json:"id"`
	PipelineRunID  string     `gorm:"size:64;not null;index" json:"pipelineRunId"`
	Stage          string     `gorm:"size:32;not null" json:"stage"`
	Status         string     `gorm:"size:32;not null" json:"status"`
	Attempts       int        `gorm:"not null;default:0" json:"attempts"`
	IdempotencyKey string     `gorm:"size:255;not null;uniqueIndex" json:"idempotencyKey"`
	ErrorCode      string     `gorm:"size:128" json:"errorCode"`
	ErrorMessage   string     `gorm:"type:text" json:"errorMessage"`
	StartedAt      *time.Time `json:"startedAt"`
	CompletedAt    *time.Time `json:"completedAt"`
	CreatedAt      time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt      time.Time  `gorm:"not null" json:"updatedAt"`
}

func (StageRun) TableName() string { return "stage_runs" }

type Chunk struct {
	ID                 string    `gorm:"primaryKey;size:96" json:"id"`
	TenantID           string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID    string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentVersionID  string    `gorm:"size:64;not null;index" json:"documentVersionId"`
	ParentID           string    `gorm:"size:96" json:"parentId"`
	Ordinal            int       `gorm:"not null" json:"ordinal"`
	Content            string    `gorm:"type:text;not null" json:"content"`
	ContentHash        string    `gorm:"size:64;not null" json:"contentHash"`
	HeadingPath        string    `gorm:"type:text" json:"headingPath"`
	PageNumber         int       `json:"pageNumber"`
	SourcePath         string    `gorm:"size:512" json:"sourcePath"`
	StartOffset        int       `json:"startOffset"`
	EndOffset          int       `json:"endOffset"`
	Embedding          string    `gorm:"type:halfvec" json:"-"`
	IndexRole          string    `gorm:"size:16;not null;default:'both'" json:"indexRole"`
	TableAssetID       *string   `gorm:"size:64" json:"tableAssetId,omitempty"`
	EmbeddingDimension int       `gorm:"not null;default:0" json:"embeddingDimension"`
	CurrentRevision    int       `gorm:"column:current_revision;not null;default:1" json:"currentRevision"`
	Status             string    `gorm:"size:32;not null" json:"status"`
	CreatedAt          time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt          time.Time `gorm:"not null" json:"updatedAt"`
}

func (Chunk) TableName() string { return "chunks" }

// ChunkEmbedding is one vector in one space. A chunk keeps one row per model it
// has been embedded with, so a migration can build the target space while the
// source space remains searchable.
type ChunkEmbedding struct {
	ChunkID         string    `gorm:"primaryKey;size:96" json:"chunkId"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:96;not null;index" json:"knowledgeBaseId"`
	Model           string    `gorm:"primaryKey;size:128" json:"model"`
	Dimension       int       `gorm:"not null" json:"dimension"`
	Embedding       string    `gorm:"type:halfvec" json:"-"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (ChunkEmbedding) TableName() string { return "chunk_embeddings" }

// EmbeddingMigration is the persisted state of one managed vector-space move.
// Status is the state machine the worker and the API share.
type EmbeddingMigration struct {
	ID              string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string     `gorm:"size:96;not null;index" json:"knowledgeBaseId"`
	Status          string     `gorm:"size:32;not null" json:"status"`
	SourceModel     string     `gorm:"size:128;not null;default:''" json:"sourceModel"`
	SourceDimension int        `gorm:"not null;default:0" json:"sourceDimension"`
	TargetModel     string     `gorm:"size:128;not null" json:"targetModel"`
	TargetDimension int        `gorm:"not null" json:"targetDimension"`
	TotalChunks     int64      `gorm:"not null;default:0" json:"totalChunks"`
	DoneChunks      int64      `gorm:"not null;default:0" json:"doneChunks"`
	CursorChunkID   string     `gorm:"size:96;not null;default:''" json:"cursorChunkId"`
	ErrorCode       string     `gorm:"size:128;not null;default:''" json:"errorCode"`
	ErrorMessage    string     `gorm:"type:text;not null;default:''" json:"errorMessage"`
	CreatedBy       string     `gorm:"size:64;not null;default:''" json:"createdBy"`
	StartedAt       *time.Time `json:"startedAt"`
	ReadyAt         *time.Time `json:"readyAt"`
	CutoverAt       *time.Time `json:"cutoverAt"`
	FinishedAt      *time.Time `json:"finishedAt"`
	CreatedAt       time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time  `gorm:"not null" json:"updatedAt"`
}

func (EmbeddingMigration) TableName() string { return "embedding_migrations" }

type EvidencePackage struct {
	ID                string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID          string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string     `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentVersionID string     `gorm:"size:64;not null;uniqueIndex" json:"documentVersionId"`
	ContentHash       string     `gorm:"size:64;not null" json:"contentHash"`
	ACLVersion        int64      `gorm:"not null" json:"aclVersion"`
	Status            string     `gorm:"size:32;not null" json:"status"`
	PackageJSON       string     `gorm:"type:jsonb;not null" json:"-"`
	PublishedAt       *time.Time `json:"publishedAt"`
	CreatedAt         time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updatedAt"`
}

func (EvidencePackage) TableName() string { return "evidence_packages" }

type OutboxEvent struct {
	ID             uint64     `gorm:"primaryKey;autoIncrement" json:"id"`
	TenantID       string     `gorm:"size:64;not null;index" json:"tenantId"`
	AggregateType  string     `gorm:"size:64;not null" json:"aggregateType"`
	AggregateID    string     `gorm:"size:128;not null" json:"aggregateId"`
	EventType      string     `gorm:"size:128;not null" json:"eventType"`
	IdempotencyKey string     `gorm:"size:255;not null;uniqueIndex" json:"idempotencyKey"`
	Payload        string     `gorm:"type:jsonb;not null" json:"-"`
	Attempts       int        `gorm:"not null;default:0" json:"attempts"`
	NextAttemptAt  *time.Time `json:"nextAttemptAt,omitempty"`
	LastError      string     `gorm:"type:text;not null;default:''" json:"lastError,omitempty"`
	PublishedAt    *time.Time `json:"publishedAt"`
	CreatedAt      time.Time  `gorm:"not null" json:"createdAt"`
}

func (OutboxEvent) TableName() string { return "outbox_events" }

// TaskDeadLetter is an ingestion task whose retries were exhausted. It keeps
// the original payload so an operator can retry it without asking the user to
// re-upload, and a status so retry/discard decisions are auditable.
type TaskDeadLetter struct {
	ID                uint64     `gorm:"primaryKey;autoIncrement" json:"id"`
	IdempotencyKey    string     `gorm:"size:255;not null;uniqueIndex" json:"idempotencyKey"`
	TenantID          string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID   string     `gorm:"size:64;not null" json:"knowledgeBaseId"`
	DocumentVersionID string     `gorm:"size:64;not null" json:"documentVersionId"`
	TaskType          string     `gorm:"size:128;not null" json:"taskType"`
	Stage             string     `gorm:"size:32;not null" json:"stage"`
	Attempts          int        `gorm:"not null" json:"attempts"`
	LastError         string     `gorm:"type:text;not null" json:"lastError"`
	Payload           string     `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	Status            string     `gorm:"size:32;not null;default:'PENDING'" json:"status"`
	ResolvedAt        *time.Time `json:"resolvedAt,omitempty"`
	ResolvedBy        string     `gorm:"size:64;not null;default:''" json:"resolvedBy,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updatedAt"`
}

func (TaskDeadLetter) TableName() string { return "task_dead_letters" }

type TaskInbox struct {
	IdempotencyKey string `gorm:"primaryKey;size:255" json:"idempotencyKey"`
	TaskType       string `gorm:"size:128;not null" json:"taskType"`
	Status         string `gorm:"size:32;not null" json:"status"`
	StageRunID     uint64 `json:"stageRunId"`
	// TenantID mirrors the owning pipeline or projection run so RLS can scope
	// the inbox without a join. It stays NULL only for rows whose key does not
	// resolve to a run.
	TenantID *string `gorm:"size:64" json:"tenantId,omitempty"`
	// LeaseOwner identifies the worker executing the task. A row with a live
	// lease must never be claimed by a second worker; only the owner may renew
	// or release it.
	LeaseOwner  string     `gorm:"size:128;not null;default:''" json:"leaseOwner"`
	LeaseUntil  *time.Time `json:"leaseUntil"`
	ProcessedAt *time.Time `json:"processedAt"`
	LastError   string     `gorm:"type:text" json:"lastError"`
	CreatedAt   time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt   time.Time  `gorm:"not null" json:"updatedAt"`
}

func (TaskInbox) TableName() string { return "task_inbox" }

// Connector binds one external source to one knowledge base. CredentialRef is
// an AES-GCM envelope and is never serialized; config holds only non-secret
// settings. The connector does not own an index: every synced item becomes a
// regular DocumentVersion that the existing ingestion pipeline processes.
type Connector struct {
	ID                  string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID            string     `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID     string     `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	Name                string     `gorm:"size:255;not null" json:"name"`
	Type                string     `gorm:"size:64;not null" json:"type"`
	Config              string     `gorm:"type:jsonb;not null;default:'{}'" json:"config"`
	CredentialRef       string     `gorm:"column:credential_ref;type:text;not null;default:''" json:"-"`
	Enabled             bool       `gorm:"not null;default:true" json:"enabled"`
	SyncIntervalSeconds int        `gorm:"not null;default:0" json:"syncIntervalSeconds"`
	NextSyncAt          *time.Time `json:"nextSyncAt,omitempty"`
	LastSyncAt          *time.Time `json:"lastSyncAt,omitempty"`
	CreatedBy           string     `gorm:"size:64;not null" json:"createdBy"`
	CreatedAt           time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt           time.Time  `gorm:"not null" json:"updatedAt"`
}

func (Connector) TableName() string { return "connectors" }

// ConnectorItem maps one remote item to one document. ExternalID is the stable
// identity; DocumentID is derived from connector + external id so reruns update
// the same document instead of creating duplicates.
type ConnectorItem struct {
	ID                uint64     `gorm:"primaryKey;autoIncrement" json:"-"`
	TenantID          string     `gorm:"size:64;not null;index" json:"tenantId"`
	ConnectorID       string     `gorm:"size:64;not null;index" json:"connectorId"`
	ExternalID        string     `gorm:"size:512;not null" json:"externalId"`
	RemotePath        string     `gorm:"size:1024;not null;default:''" json:"remotePath"`
	RemoteVersion     string     `gorm:"size:255;not null;default:''" json:"remoteVersion"`
	ContentHash       string     `gorm:"size:64;not null;default:''" json:"contentHash"`
	ACLHash           string     `gorm:"column:acl_hash;size:64;not null;default:''" json:"aclHash,omitempty"`
	DocumentID        *string    `gorm:"size:64" json:"documentId,omitempty"`
	DocumentVersionID *string    `gorm:"size:64" json:"documentVersionId,omitempty"`
	Status            string     `gorm:"size:32;not null;default:'ACTIVE'" json:"status"`
	LastSyncedAt      *time.Time `json:"lastSyncedAt,omitempty"`
	TombstonedAt      *time.Time `json:"tombstonedAt,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updatedAt"`
}

func (ConnectorItem) TableName() string { return "connector_items" }

// DocumentSourceACL stores one connector-managed principal grant on a
// source-ACL-enforced document (D4). It is enforced fail-closed across
// retrieval, conversation, ingestion, and projections without exposing a
// manual per-document ACL editor.
type DocumentSourceACL struct {
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentID      string    `gorm:"primaryKey;size:64" json:"documentId"`
	ConnectorID     string    `gorm:"size:64;not null;default:''" json:"connectorId,omitempty"`
	PrincipalType   string    `gorm:"primaryKey;size:32;not null" json:"principalType"`
	PrincipalID     string    `gorm:"primaryKey;size:64;not null" json:"principalId"`
	ExternalKey     string    `gorm:"size:255;not null;default:''" json:"externalKey,omitempty"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
}

func (DocumentSourceACL) TableName() string { return "document_source_acls" }

type SyncRun struct {
	ID              string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string     `gorm:"size:64;not null;index" json:"tenantId"`
	ConnectorID     string     `gorm:"size:64;not null;index" json:"connectorId"`
	KnowledgeBaseID string     `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	Mode            string     `gorm:"size:16;not null" json:"mode"`
	Status          string     `gorm:"size:32;not null" json:"status"`
	Cursor          string     `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	ResumeOfRunID   *string    `gorm:"size:64" json:"resumeOfRunId,omitempty"`
	TriggeredBy     string     `gorm:"size:64;not null;default:''" json:"triggeredBy"`
	ItemsTotal      int        `gorm:"not null;default:0" json:"itemsTotal"`
	ItemsCreated    int        `gorm:"not null;default:0" json:"itemsCreated"`
	ItemsUpdated    int        `gorm:"not null;default:0" json:"itemsUpdated"`
	ItemsDeleted    int        `gorm:"not null;default:0" json:"itemsDeleted"`
	ItemsSkipped    int        `gorm:"not null;default:0" json:"itemsSkipped"`
	ItemsFailed     int        `gorm:"not null;default:0" json:"itemsFailed"`
	ErrorSummary    string     `gorm:"type:text;not null;default:''" json:"errorSummary,omitempty"`
	CancelRequested bool       `gorm:"not null;default:false" json:"cancelRequested"`
	Attempts        int        `gorm:"not null;default:0" json:"attempts"`
	LeaseUntil      *time.Time `json:"-"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
	CreatedAt       time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time  `gorm:"not null" json:"updatedAt"`
}

func (SyncRun) TableName() string { return "sync_runs" }

type Conversation struct {
	ID              string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	UserID          string    `gorm:"size:64;not null" json:"userId"`
	Title           string    `gorm:"size:255;not null;default:''" json:"title"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (Conversation) TableName() string { return "conversations" }

type Message struct {
	ID              string `gorm:"primaryKey;size:64" json:"id"`
	ConversationID  string `gorm:"size:64;not null;index" json:"conversationId"`
	TenantID        string `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	UserID          string `gorm:"size:64;not null" json:"userId"`
	RequestID       string `gorm:"size:128;not null" json:"requestId"`
	Role            string `gorm:"size:16;not null" json:"role"`
	Content         string `gorm:"type:text;not null;default:''" json:"content"`
	Status          string `gorm:"size:32;not null" json:"status"`
	// Answer provenance: nullable because a user message has none of it, and an
	// empty string is not a valid jsonb literal.
	QueryPlan                 *string   `gorm:"type:jsonb" json:"-"`
	EvidenceSet               *string   `gorm:"type:jsonb" json:"-"`
	CitationValidation        *string   `gorm:"type:jsonb" json:"-"`
	AuthorizationScopeVersion string    `gorm:"size:128;not null;default:''" json:"authorizationScopeVersion"`
	Model                     string    `gorm:"size:128;not null;default:''" json:"model"`
	TokenUsage                *string   `gorm:"type:jsonb" json:"-"`
	LatencyMS                 int64     `gorm:"not null;default:0" json:"latencyMs"`
	ErrorCode                 string    `gorm:"size:128" json:"errorCode,omitempty"`
	ErrorMessage              string    `gorm:"type:text" json:"errorMessage,omitempty"`
	CreatedAt                 time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt                 time.Time `gorm:"not null" json:"updatedAt"`
}

func (Message) TableName() string { return "messages" }

type MessageCitation struct {
	ID              string `gorm:"primaryKey;size:96" json:"id"`
	MessageID       string `gorm:"size:64;not null;index" json:"messageId"`
	TenantID        string `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string `gorm:"size:64;not null;index" json:"knowledgeBaseId"`
	DocumentID      string `gorm:"size:64;not null" json:"documentId"`
	// Table-row citations come from the read-only tools: they have no chunk or
	// single document version, so those columns stay NULL and the locator is
	// carried by the table fields below (migration 0046).
	DocumentVersionID *string   `gorm:"size:64" json:"documentVersionId"`
	ChunkID           *string   `gorm:"size:96;index" json:"chunkId"`
	ChunkRevision     *int      `gorm:"column:chunk_revision" json:"chunkRevision,omitempty"`
	TableAssetID      string    `gorm:"size:64;index" json:"tableAssetId,omitempty"`
	Sheet             string    `gorm:"size:255" json:"sheet,omitempty"`
	RowStart          int       `gorm:"column:row_start;not null;default:0" json:"rowStart,omitempty"`
	RowEnd            int       `gorm:"column:row_end;not null;default:0" json:"rowEnd,omitempty"`
	CitationIndex     int       `gorm:"not null" json:"citationIndex"`
	Rank              int       `gorm:"not null" json:"rank"`
	Score             float64   `gorm:"not null;default:0" json:"score"`
	Quote             string    `gorm:"type:text;not null;default:''" json:"quote"`
	CreatedAt         time.Time `gorm:"not null" json:"createdAt"`
}

func (MessageCitation) TableName() string { return "message_citations" }

type RetrievalFeedback struct {
	ID              string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:96;not null;index" json:"knowledgeBaseId"`
	ConversationID  string    `gorm:"size:64;not null" json:"conversationId"`
	MessageID       string    `gorm:"size:64;not null;index" json:"messageId"`
	CitationID      string    `gorm:"size:96;not null;default:''" json:"citationId"`
	ChunkID         string    `gorm:"size:96;not null;default:''" json:"chunkId"`
	Kind            string    `gorm:"size:32;not null" json:"kind"`
	ActorID         string    `gorm:"size:64;not null" json:"actorId"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt       time.Time `gorm:"not null" json:"updatedAt"`
}

func (RetrievalFeedback) TableName() string { return "retrieval_feedback" }

type RetrievalEvalRun struct {
	ID              string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID        string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID string    `gorm:"size:96;not null;default:''" json:"knowledgeBaseId"`
	Kind            string    `gorm:"size:32;not null" json:"kind"`
	Status          string    `gorm:"size:32;not null" json:"status"`
	ConfigHash      string    `gorm:"size:128;not null;default:''" json:"configHash"`
	Metrics         string    `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	Report          string    `gorm:"type:jsonb;not null;default:'{}'" json:"-"`
	CreatedBy       string    `gorm:"size:64;not null;default:''" json:"createdBy"`
	CreatedAt       time.Time `gorm:"not null" json:"createdAt"`
}

func (RetrievalEvalRun) TableName() string { return "retrieval_eval_runs" }

type TenantPreset struct {
	ID        string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID  string    `gorm:"size:64;not null;uniqueIndex:tenant_presets_unique" json:"tenantId"`
	Name      string    `gorm:"size:64;not null;uniqueIndex:tenant_presets_unique" json:"name"`
	Version   string    `gorm:"size:32;not null;uniqueIndex:tenant_presets_unique" json:"version"`
	Manifest  string    `gorm:"type:jsonb;not null" json:"-"`
	CreatedBy string    `gorm:"size:64;not null;default:''" json:"createdBy"`
	CreatedAt time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt time.Time `gorm:"not null" json:"updatedAt"`
}

func (TenantPreset) TableName() string { return "tenant_presets" }

type StreamEvent struct {
	ID        uint64    `gorm:"primaryKey;autoIncrement" json:"-"`
	RequestID string    `gorm:"size:128;not null;index" json:"requestId"`
	TenantID  string    `gorm:"size:64;not null;index" json:"tenantId"`
	UserID    string    `gorm:"size:64;not null;default:''" json:"userId"`
	Sequence  int       `gorm:"not null" json:"sequence"`
	EventType string    `gorm:"size:32;not null" json:"eventType"`
	Payload   string    `gorm:"type:jsonb;not null" json:"-"`
	CreatedAt time.Time `gorm:"not null" json:"createdAt"`
}

func (StreamEvent) TableName() string { return "stream_events" }

// AnswerJob is the durable hand-off between the API request that accepted a
// question and the worker that generates the answer. It also owns the stream
// event sequence, so both processes append without colliding after a restart.
type AnswerJob struct {
	ID             string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID       string     `gorm:"size:64;not null;index;uniqueIndex:answer_jobs_request_unique" json:"tenantId"`
	UserID         string     `gorm:"size:64;not null;uniqueIndex:answer_jobs_request_unique" json:"userId"`
	ConversationID string     `gorm:"size:64;not null;uniqueIndex:answer_jobs_request_unique" json:"conversationId"`
	RequestID      string     `gorm:"size:128;not null;uniqueIndex:answer_jobs_request_unique" json:"requestId"`
	Status         string     `gorm:"size:16;not null;index" json:"status"`
	Attempts       int        `gorm:"not null;default:0" json:"attempts"`
	LeaseOwner     string     `gorm:"size:128;not null;default:''" json:"leaseOwner"`
	LeaseUntil     *time.Time `json:"leaseUntil,omitempty"`
	NextSequence   int        `gorm:"not null;default:0" json:"nextSequence"`
	ScopeJSON      *string    `gorm:"type:jsonb" json:"-"`
	ErrorCode      string     `gorm:"size:64;not null;default:''" json:"errorCode"`
	CreatedAt      time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt      time.Time  `gorm:"not null" json:"updatedAt"`
}

func (AnswerJob) TableName() string { return "answer_jobs" }

// ModelProvider is one tenant-managed inference endpoint. APIKeyCipher holds
// the encrypted credential; the service layer never returns it and never logs
// it. Kind selects the wire dialect (OpenAI-compatible or Ollama).
type ModelProvider struct {
	ID             string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID       string    `gorm:"size:64;not null;index" json:"tenantId"`
	Name           string    `gorm:"size:128;not null" json:"name"`
	Kind           string    `gorm:"size:32;not null" json:"kind"`
	BaseURL        string    `gorm:"column:base_url;size:512;not null" json:"baseUrl"`
	APIKeyCipher   string    `gorm:"column:api_key_cipher;type:text;not null;default:''" json:"-"`
	HealthURL      string    `gorm:"column:health_url;size:512;not null;default:''" json:"healthUrl"`
	RerankProtocol string    `gorm:"column:rerank_protocol;size:32;not null;default:''" json:"rerankProtocol,omitempty"`
	Enabled        bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt      time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"not null" json:"updatedAt"`
}

func (ModelProvider) TableName() string { return "model_providers" }

// ModelCatalogEntry is one routable model served by a provider. A knowledge
// base binding stores only Model, so names are unique per tenant. Dimension is
// meaningful only for embedding entries.
type ModelCatalogEntry struct {
	ID          string `gorm:"primaryKey;size:64" json:"id"`
	TenantID    string `gorm:"size:64;not null;index" json:"tenantId"`
	ProviderID  string `gorm:"column:provider_id;size:64;not null;index" json:"providerId"`
	Model       string `gorm:"size:128;not null" json:"model"`
	DisplayName string `gorm:"column:display_name;size:128;not null;default:''" json:"displayName"`
	Capability  string `gorm:"size:16;not null" json:"capability"`
	Version     string `gorm:"size:64;not null;default:'deployment'" json:"version"`
	Dimension   int    `gorm:"not null;default:0" json:"dimension"`
	Enabled     bool   `gorm:"not null;default:true" json:"enabled"`
	// SupportsTools is meaningful only for chat entries. It is ignored for
	// embedding and rerank models.
	SupportsTools bool `gorm:"column:supports_tools;not null;default:true" json:"supportsTools"`
	// SupportsVision declares the chat model accepts image parts. Vision OCR
	// only calls entries that opt in.
	SupportsVision bool `gorm:"column:supports_vision;not null;default:false" json:"supportsVision"`
	// InputCostPerMillionUSD and OutputCostPerMillionUSD are optional unit-cost
	// hints for internal cost estimation and budget alerting (non-billing).
	InputCostPerMillionUSD  float64   `gorm:"column:input_cost_per_million_usd;not null;default:0" json:"inputCostPerMillionUsd"`
	OutputCostPerMillionUSD float64   `gorm:"column:output_cost_per_million_usd;not null;default:0" json:"outputCostPerMillionUsd"`
	CreatedAt               time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt               time.Time `gorm:"not null" json:"updatedAt"`
}

func (ModelCatalogEntry) TableName() string { return "model_catalog_entries" }

// ModelBudgetPolicy defines daily/monthly token and estimated USD cost alert
// thresholds and optional hard limits for either a tenant (KnowledgeBaseID="")
// or a specific knowledge base (B41). Used solely for cost governance, never billing.
type ModelBudgetPolicy struct {
	ID                  string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID            string    `gorm:"size:64;not null;index;uniqueIndex:model_budget_policies_scope_unique" json:"tenantId"`
	KnowledgeBaseID     string    `gorm:"column:knowledge_base_id;size:64;not null;default:'';uniqueIndex:model_budget_policies_scope_unique" json:"knowledgeBaseId"`
	DailyTokenWarn      int64     `gorm:"column:daily_token_warn;not null;default:0" json:"dailyTokenWarn"`
	DailyTokenLimit     int64     `gorm:"column:daily_token_limit;not null;default:0" json:"dailyTokenLimit"`
	MonthlyTokenWarn    int64     `gorm:"column:monthly_token_warn;not null;default:0" json:"monthlyTokenWarn"`
	MonthlyTokenLimit   int64     `gorm:"column:monthly_token_limit;not null;default:0" json:"monthlyTokenLimit"`
	DailyCostWarnUSD    float64   `gorm:"column:daily_cost_warn_usd;not null;default:0" json:"dailyCostWarnUsd"`
	DailyCostLimitUSD   float64   `gorm:"column:daily_cost_limit_usd;not null;default:0" json:"dailyCostLimitUsd"`
	MonthlyCostWarnUSD  float64   `gorm:"column:monthly_cost_warn_usd;not null;default:0" json:"monthlyCostWarnUsd"`
	MonthlyCostLimitUSD float64   `gorm:"column:monthly_cost_limit_usd;not null;default:0" json:"monthlyCostLimitUsd"`
	Enabled             bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt           time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt           time.Time `gorm:"not null" json:"updatedAt"`
}

func (ModelBudgetPolicy) TableName() string { return "model_budget_policies" }

// ModelUsageEvent records one model invocation's token consumption and estimated
// cost across chat, OCR, table QA, and eval (B41).
type ModelUsageEvent struct {
	ID               uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	TenantID         string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID  string    `gorm:"column:knowledge_base_id;size:64;not null;default:'';index" json:"knowledgeBaseId"`
	Operation        string    `gorm:"size:32;not null" json:"operation"`
	Model            string    `gorm:"size:128;not null" json:"model"`
	Provider         string    `gorm:"size:128;not null;default:''" json:"provider"`
	PromptTokens     int       `gorm:"column:prompt_tokens;not null;default:0" json:"promptTokens"`
	CompletionTokens int       `gorm:"column:completion_tokens;not null;default:0" json:"completionTokens"`
	TotalTokens      int       `gorm:"column:total_tokens;not null;default:0" json:"totalTokens"`
	EstimatedCostUSD float64   `gorm:"column:estimated_cost_usd;not null;default:0" json:"estimatedCostUsd"`
	FallbackUsed     bool      `gorm:"column:fallback_used;not null;default:false" json:"fallbackUsed"`
	PrimaryModel     string    `gorm:"column:primary_model;size:128;not null;default:''" json:"primaryModel"`
	RequestID        string    `gorm:"column:request_id;size:128;not null;default:''" json:"requestId"`
	CreatedAt        time.Time `gorm:"not null" json:"createdAt"`
}

func (ModelUsageEvent) TableName() string { return "model_usage_events" }
