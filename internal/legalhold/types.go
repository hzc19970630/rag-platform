package legalhold

import (
	"context"
	"io"
	"time"
)

const (
	ScopeTenant          = "tenant"
	ScopeKnowledgeBase   = "knowledge_base"
	ScopeDocument        = "document"
	ScopeDocumentVersion = "document_version"

	HoldStatusActive         = "ACTIVE"
	HoldStatusReleasePending = "RELEASE_PENDING"
	HoldStatusReleased       = "RELEASED"

	ExpiryActionDelete           = "delete"
	ExpiryActionKeepMetadataOnly = "keep_metadata_only"

	ExportStatusQueued    = "QUEUED"
	ExportStatusRunning   = "RUNNING"
	ExportStatusCompleted = "COMPLETED"
	ExportStatusFailed    = "FAILED"
	ExportStatusExpired   = "EXPIRED"

	DefaultDownloadTTL          = 5 * time.Minute
	DefaultExportTTL            = 24 * time.Hour
	MaxExportDocuments          = 1000
	DefaultMaxExportBundleBytes = 512 << 20 // 512 MiB cap per eDiscovery archive
)

// ObjectStore is the narrow storage port needed by eDiscovery export assembly
// and cleanup, plus the hold-guarded wrapper.
type ObjectStore interface {
	Put(ctx context.Context, key string, content []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
}

// ExportPublisher schedules asynchronous eDiscovery export jobs.
type ExportPublisher interface {
	EnqueueEDiscoveryExport(ctx context.Context, tenantID, exportID string) error
}

type Options struct {
	DownloadSigningKey                string
	DownloadVerifyKeys                []string
	RequireExplicitDownloadSigningKey bool
	DownloadTTL                       time.Duration
	ExportTTL                         time.Duration
	DefaultRetDays                    int
	MaxExportDocs                     int
	MaxExportBundleBytes              int64
}

type CreateHoldInput struct {
	ScopeType   string     `json:"scopeType"`
	ScopeID     string     `json:"scopeId,omitempty"`
	CaseNumber  string     `json:"caseNumber"`
	Reason      string     `json:"reason"`
	Custodian   string     `json:"custodian,omitempty"`
	StartsAt    *time.Time `json:"startsAt,omitempty"`
	EndsAt      *time.Time `json:"endsAt,omitempty"`
	DualControl *bool      `json:"dualControl,omitempty"`
}

type ReleaseHoldInput struct {
	Reason string `json:"reason"`
}

type HoldView struct {
	ID                   string     `json:"id"`
	TenantID             string     `json:"tenantId"`
	ScopeType            string     `json:"scopeType"`
	ScopeID              string     `json:"scopeId"`
	CaseNumber           string     `json:"caseNumber"`
	Reason               string     `json:"reason"`
	Custodian            string     `json:"custodian"`
	CreatedBy            string     `json:"createdBy"`
	StartsAt             time.Time  `json:"startsAt"`
	EndsAt               *time.Time `json:"endsAt,omitempty"`
	Status               string     `json:"status"`
	EffectiveActive      bool       `json:"effectiveActive"`
	DualControl          bool       `json:"dualControl"`
	ReleaseRequestedBy   string     `json:"releaseRequestedBy,omitempty"`
	ReleaseRequestedAt   *time.Time `json:"releaseRequestedAt,omitempty"`
	ReleaseRequestReason string     `json:"releaseRequestReason,omitempty"`
	ReleasedBy           string     `json:"releasedBy,omitempty"`
	ReleasedAt           *time.Time `json:"releasedAt,omitempty"`
	ReleaseReason        string     `json:"releaseReason,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

type HoldMatch struct {
	HoldID     string
	CaseNumber string
	ScopeType  string
	CreatedBy  string
}

type RetentionPolicyInput struct {
	KnowledgeBaseID    string `json:"knowledgeBaseId,omitempty"`
	RetentionDays      int    `json:"retentionDays"`
	ExpiryAction       string `json:"expiryAction"`
	AutoExpireDays     int    `json:"autoExpireDays"`
	DualControlRelease bool   `json:"dualControlRelease"`
}

type RetentionPolicyView struct {
	ID                     string    `json:"id,omitempty"`
	TenantID               string    `json:"tenantId"`
	KnowledgeBaseID        string    `json:"knowledgeBaseId"`
	RetentionDays          int       `json:"retentionDays"`
	EffectiveRetentionDays int       `json:"effectiveRetentionDays"`
	ExpiryAction           string    `json:"expiryAction"`
	AutoExpireDays         int       `json:"autoExpireDays"`
	DualControlRelease     bool      `json:"dualControlRelease"`
	Source                 string    `json:"source"`
	UpdatedBy              string    `json:"updatedBy,omitempty"`
	UpdatedAt              time.Time `json:"updatedAt,omitempty"`
}

type AutoExpirePolicy struct {
	TenantID                 string
	KnowledgeBaseID          string
	AutoExpireDays           int
	ExpiryAction             string
	ExcludedKnowledgeBaseIDs []string
}

type BlockedDeletionAudit struct {
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	RequestID    string
	IPAddress    string
	UserAgent    string
	Match        HoldMatch
	Source       string
}

type CreateExportInput struct {
	LegalHoldID     string     `json:"legalHoldId,omitempty"`
	CaseNumber      string     `json:"caseNumber,omitempty"`
	Custodian       string     `json:"custodian,omitempty"`
	KnowledgeBaseID string     `json:"knowledgeBaseId,omitempty"`
	DocumentIDs     []string   `json:"documentIds,omitempty"`
	DateFrom        *time.Time `json:"dateFrom,omitempty"`
	DateTo          *time.Time `json:"dateTo,omitempty"`
}

type ExportView struct {
	ID               string         `json:"id"`
	TenantID         string         `json:"tenantId"`
	LegalHoldID      string         `json:"legalHoldId,omitempty"`
	CaseNumber       string         `json:"caseNumber,omitempty"`
	Custodian        string         `json:"custodian,omitempty"`
	KnowledgeBaseID  string         `json:"knowledgeBaseId,omitempty"`
	DocumentIDs      []string       `json:"documentIds,omitempty"`
	DateFrom         *time.Time     `json:"dateFrom,omitempty"`
	DateTo           *time.Time     `json:"dateTo,omitempty"`
	Status           string         `json:"status"`
	ScopeDeclaration map[string]any `json:"scopeDeclaration,omitempty"`
	BundleSHA256     string         `json:"bundleSha256,omitempty"`
	ManifestSHA256   string         `json:"manifestSha256,omitempty"`
	BundleSizeBytes  int64          `json:"bundleSizeBytes"`
	DocumentCount    int            `json:"documentCount"`
	VersionCount     int            `json:"versionCount"`
	CitationCount    int            `json:"citationCount"`
	AuditEventCount  int            `json:"auditEventCount"`
	ErrorCode        string         `json:"errorCode,omitempty"`
	ErrorMessage     string         `json:"errorMessage,omitempty"`
	RequestedBy      string         `json:"requestedBy"`
	ExpiresAt        *time.Time     `json:"expiresAt,omitempty"`
	StartedAt        *time.Time     `json:"startedAt,omitempty"`
	CompletedAt      *time.Time     `json:"completedAt,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
	UpdatedAt        time.Time      `json:"updatedAt"`
}

type DownloadLinkView struct {
	ExportID       string    `json:"exportId"`
	DownloadURL    string    `json:"downloadUrl"`
	ExpiresAt      time.Time `json:"expiresAt"`
	BundleSHA256   string    `json:"bundleSha256"`
	ManifestSHA256 string    `json:"manifestSha256"`
	SizeBytes      int64     `json:"sizeBytes"`
}

type ExportDownload struct {
	Body         io.ReadCloser
	Filename     string
	SizeBytes    int64
	BundleSHA256 string
	DigestAlg    string
}
