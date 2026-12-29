package models

import "time"

// LegalHold prevents soft-deletion, retention purge, and object-storage deletion
// across its tenant, knowledge base, document, or document version scope (B32).
type LegalHold struct {
	ID                   string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID             string     `gorm:"size:64;not null;index" json:"tenantId"`
	ScopeType            string     `gorm:"column:scope_type;size:32;not null" json:"scopeType"`
	ScopeID              string     `gorm:"column:scope_id;size:64;not null;default:''" json:"scopeId"`
	CaseNumber           string     `gorm:"column:case_number;size:128;not null" json:"caseNumber"`
	Reason               string     `gorm:"type:text;not null" json:"reason"`
	Custodian            string     `gorm:"size:255;not null;default:''" json:"custodian"`
	CreatedBy            string     `gorm:"column:created_by;size:64;not null" json:"createdBy"`
	StartsAt             time.Time  `gorm:"column:starts_at;not null" json:"startsAt"`
	EndsAt               *time.Time `gorm:"column:ends_at" json:"endsAt,omitempty"`
	Status               string     `gorm:"size:32;not null;default:'ACTIVE'" json:"status"`
	DualControl          bool       `gorm:"column:dual_control;not null" json:"dualControl"`
	ReleaseRequestedBy   *string    `gorm:"column:release_requested_by;size:64" json:"releaseRequestedBy,omitempty"`
	ReleaseRequestedAt   *time.Time `gorm:"column:release_requested_at" json:"releaseRequestedAt,omitempty"`
	ReleaseRequestReason string     `gorm:"column:release_request_reason;type:text;not null;default:''" json:"releaseRequestReason"`
	ReleasedBy           *string    `gorm:"column:released_by;size:64" json:"releasedBy,omitempty"`
	ReleasedAt           *time.Time `gorm:"column:released_at" json:"releasedAt,omitempty"`
	ReleaseReason        string     `gorm:"column:release_reason;type:text;not null;default:''" json:"releaseReason"`
	CreatedAt            time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt            time.Time  `gorm:"not null" json:"updatedAt"`
}

func (LegalHold) TableName() string { return "legal_holds" }

// RetentionPolicy configures tenant-wide (KnowledgeBaseID == "") or per-KB
// retention windows, expiry behavior (delete vs keep_metadata_only), and
// default dual-control requirement for legal hold releases (B32).
type RetentionPolicy struct {
	ID                 string    `gorm:"primaryKey;size:64" json:"id"`
	TenantID           string    `gorm:"size:64;not null;index" json:"tenantId"`
	KnowledgeBaseID    string    `gorm:"column:knowledge_base_id;size:64;not null;default:''" json:"knowledgeBaseId"`
	RetentionDays      int       `gorm:"column:retention_days;not null;default:0" json:"retentionDays"`
	ExpiryAction       string    `gorm:"column:expiry_action;size:32;not null;default:'delete'" json:"expiryAction"`
	AutoExpireDays     int       `gorm:"column:auto_expire_days;not null;default:0" json:"autoExpireDays"`
	DualControlRelease bool      `gorm:"column:dual_control_release;not null" json:"dualControlRelease"`
	UpdatedBy          string    `gorm:"column:updated_by;size:64;not null" json:"updatedBy"`
	CreatedAt          time.Time `gorm:"not null" json:"createdAt"`
	UpdatedAt          time.Time `gorm:"not null" json:"updatedAt"`
}

func (RetentionPolicy) TableName() string { return "retention_policies" }

// EDiscoveryExport tracks an asynchronous tenant-scoped eDiscovery bundle job
// stored in object storage (ObjectKey is server-side only).
type EDiscoveryExport struct {
	ID               string     `gorm:"primaryKey;size:64" json:"id"`
	TenantID         string     `gorm:"size:64;not null;index" json:"tenantId"`
	LegalHoldID      string     `gorm:"column:legal_hold_id;size:64;not null;default:''" json:"legalHoldId"`
	CaseNumber       string     `gorm:"column:case_number;size:128;not null;default:''" json:"caseNumber"`
	Custodian        string     `gorm:"size:255;not null;default:''" json:"custodian"`
	KnowledgeBaseID  string     `gorm:"column:knowledge_base_id;size:64;not null;default:''" json:"knowledgeBaseId"`
	DocumentIDs      string     `gorm:"column:document_ids;type:jsonb;not null;default:'[]'" json:"documentIds"`
	DateFrom         *time.Time `gorm:"column:date_from" json:"dateFrom,omitempty"`
	DateTo           *time.Time `gorm:"column:date_to" json:"dateTo,omitempty"`
	Status           string     `gorm:"size:32;not null;default:'QUEUED'" json:"status"`
	ScopeDeclaration string     `gorm:"column:scope_declaration;type:jsonb;not null;default:'{}'" json:"scopeDeclaration"`
	ObjectKey        string     `gorm:"column:object_key;size:1024;not null;default:''" json:"-"`
	BundleSHA256     string     `gorm:"column:bundle_sha256;size:64;not null;default:''" json:"bundleSha256"`
	ManifestSHA256   string     `gorm:"column:manifest_sha256;size:64;not null;default:''" json:"manifestSha256"`
	BundleSizeBytes  int64      `gorm:"column:bundle_size_bytes;not null;default:0" json:"bundleSizeBytes"`
	DocumentCount    int        `gorm:"column:document_count;not null;default:0" json:"documentCount"`
	VersionCount     int        `gorm:"column:version_count;not null;default:0" json:"versionCount"`
	CitationCount    int        `gorm:"column:citation_count;not null;default:0" json:"citationCount"`
	AuditEventCount  int        `gorm:"column:audit_event_count;not null;default:0" json:"auditEventCount"`
	ErrorCode        string     `gorm:"column:error_code;size:128;not null;default:''" json:"errorCode"`
	ErrorMessage     string     `gorm:"column:error_message;type:text;not null;default:''" json:"errorMessage"`
	RequestedBy      string     `gorm:"column:requested_by;size:64;not null" json:"requestedBy"`
	ExpiresAt        *time.Time `gorm:"column:expires_at" json:"expiresAt,omitempty"`
	StartedAt        *time.Time `gorm:"column:started_at" json:"startedAt,omitempty"`
	CompletedAt      *time.Time `gorm:"column:completed_at" json:"completedAt,omitempty"`
	CreatedAt        time.Time  `gorm:"not null" json:"createdAt"`
	UpdatedAt        time.Time  `gorm:"not null" json:"updatedAt"`
}

func (EDiscoveryExport) TableName() string { return "ediscovery_exports" }
