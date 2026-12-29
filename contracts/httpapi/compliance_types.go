package httpapi

import "time"

// --- B33 Access Review & Permission Export DTOs ---

type AccessReviewCampaignCreateRequest struct {
	Name        string    `json:"name" binding:"required" oa:"required"`
	Description string    `json:"description,omitempty"`
	ScopeType   string    `json:"scopeType,omitempty"`
	ScopeID     string    `json:"scopeId,omitempty"`
	Cycle       string    `json:"cycle,omitempty"`
	ReviewerID  string    `json:"reviewerId,omitempty"`
	DueAt       time.Time `json:"dueAt" binding:"required" oa:"required"`
	StaleDays   int       `json:"staleDays,omitempty"`
}

type AccessReviewDecisionRequest struct {
	Decision           string     `json:"decision" binding:"required" oa:"required"`
	Reason             string     `json:"reason,omitempty"`
	ExceptionExpiresAt *time.Time `json:"exceptionExpiresAt,omitempty"`
}

type AccessReviewCampaignSummary struct {
	TotalItems     int `json:"totalItems" oa:"required"`
	PendingItems   int `json:"pendingItems" oa:"required"`
	ConfirmedItems int `json:"confirmedItems" oa:"required"`
	RevokedItems   int `json:"revokedItems" oa:"required"`
	ExceptionItems int `json:"exceptionItems" oa:"required"`
	RiskItems      int `json:"riskItems" oa:"required"`
}

type AccessReviewCampaign struct {
	ID          string                      `json:"id" oa:"required"`
	TenantID    string                      `json:"tenantId" oa:"required"`
	Name        string                      `json:"name" oa:"required"`
	Description string                      `json:"description" oa:"required"`
	ScopeType   string                      `json:"scopeType" oa:"required"`
	ScopeID     string                      `json:"scopeId" oa:"required"`
	Cycle       string                      `json:"cycle" oa:"required"`
	ReviewerID  string                      `json:"reviewerId" oa:"required"`
	DueAt       time.Time                   `json:"dueAt" oa:"required"`
	StaleDays   int                         `json:"staleDays" oa:"required"`
	Status      string                      `json:"status" oa:"required"`
	CreatedBy   string                      `json:"createdBy" oa:"required"`
	CompletedBy string                      `json:"completedBy,omitempty"`
	CompletedAt *time.Time                  `json:"completedAt,omitempty"`
	CreatedAt   time.Time                   `json:"createdAt" oa:"required"`
	UpdatedAt   time.Time                   `json:"updatedAt" oa:"required"`
	Summary     AccessReviewCampaignSummary `json:"summary" oa:"required"`
}

type AccessReviewCampaignList struct {
	Items []AccessReviewCampaign `json:"items" oa:"required"`
}

type AccessReviewItemSnapshot struct {
	Email              string     `json:"email,omitempty"`
	DisplayName        string     `json:"displayName,omitempty"`
	KnowledgeBaseName  string     `json:"knowledgeBaseName,omitempty"`
	FolderName         string     `json:"folderName,omitempty"`
	FolderPath         string     `json:"folderPath,omitempty"`
	IsOwner            bool       `json:"isOwner,omitempty"`
	KeyPrefix          string     `json:"keyPrefix,omitempty"`
	CreatedBy          string     `json:"createdBy,omitempty"`
	Capabilities       []string   `json:"capabilities,omitempty"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds,omitempty"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
	LastSeenAt         *time.Time `json:"lastSeenAt,omitempty"`
	Status             string     `json:"status,omitempty"`
}

type AccessReviewItem struct {
	ID                 string                   `json:"id" oa:"required"`
	CampaignID         string                   `json:"campaignId" oa:"required"`
	SubjectType        string                   `json:"subjectType" oa:"required"`
	SubjectID          string                   `json:"subjectId" oa:"required"`
	SubjectLabel       string                   `json:"subjectLabel" oa:"required"`
	KnowledgeBaseID    string                   `json:"knowledgeBaseId,omitempty"`
	FolderID           string                   `json:"folderId,omitempty"`
	GrantedRole        string                   `json:"grantedRole,omitempty"`
	Snapshot           AccessReviewItemSnapshot `json:"snapshot" oa:"required"`
	RiskFlags          []string                 `json:"riskFlags" oa:"required"`
	Decision           string                   `json:"decision" oa:"required"`
	DecisionReason     string                   `json:"decisionReason,omitempty"`
	ExceptionExpiresAt *time.Time               `json:"exceptionExpiresAt,omitempty"`
	DecidedBy          string                   `json:"decidedBy,omitempty"`
	DecidedAt          *time.Time               `json:"decidedAt,omitempty"`
	CreatedAt          time.Time                `json:"createdAt" oa:"required"`
	UpdatedAt          time.Time                `json:"updatedAt" oa:"required"`
}

type AccessReviewCampaignDetail struct {
	Campaign AccessReviewCampaign `json:"campaign" oa:"required"`
	Items    []AccessReviewItem   `json:"items" oa:"required"`
}

type AccessReviewFinding struct {
	ID                string     `json:"id" oa:"required"`
	Category          string     `json:"category" oa:"required"`
	Severity          string     `json:"severity" oa:"required"`
	SubjectType       string     `json:"subjectType" oa:"required"`
	SubjectID         string     `json:"subjectId" oa:"required"`
	SubjectLabel      string     `json:"subjectLabel" oa:"required"`
	KnowledgeBaseID   string     `json:"knowledgeBaseId,omitempty"`
	Detail            string     `json:"detail" oa:"required"`
	LastActivityAt    *time.Time `json:"lastActivityAt,omitempty"`
	RecommendedAction string     `json:"recommendedAction" oa:"required"`
}

type AccessReviewFindingsResponse struct {
	TenantID     string                `json:"tenantId" oa:"required"`
	GeneratedAt  time.Time             `json:"generatedAt" oa:"required"`
	InactiveDays int                   `json:"inactiveDays" oa:"required"`
	Findings     []AccessReviewFinding `json:"findings" oa:"required"`
}

// --- B32 Legal Hold, Retention Policy & eDiscovery DTOs ---

type LegalHoldCreateRequest struct {
	ScopeType   string     `json:"scopeType" binding:"required" oa:"required"`
	ScopeID     string     `json:"scopeId,omitempty"`
	CaseNumber  string     `json:"caseNumber" binding:"required" oa:"required"`
	Reason      string     `json:"reason" binding:"required" oa:"required"`
	Custodian   string     `json:"custodian,omitempty"`
	StartsAt    *time.Time `json:"startsAt,omitempty"`
	EndsAt      *time.Time `json:"endsAt,omitempty"`
	DualControl *bool      `json:"dualControl,omitempty"`
}

type LegalHoldReleaseRequest struct {
	Reason string `json:"reason" binding:"required" oa:"required"`
}

type LegalHold struct {
	ID                   string     `json:"id" oa:"required"`
	TenantID             string     `json:"tenantId" oa:"required"`
	ScopeType            string     `json:"scopeType" oa:"required"`
	ScopeID              string     `json:"scopeId" oa:"required"`
	CaseNumber           string     `json:"caseNumber" oa:"required"`
	Reason               string     `json:"reason" oa:"required"`
	Custodian            string     `json:"custodian" oa:"required"`
	CreatedBy            string     `json:"createdBy" oa:"required"`
	StartsAt             time.Time  `json:"startsAt" oa:"required"`
	EndsAt               *time.Time `json:"endsAt,omitempty"`
	Status               string     `json:"status" oa:"required"`
	EffectiveActive      bool       `json:"effectiveActive" oa:"required"`
	DualControl          bool       `json:"dualControl" oa:"required"`
	ReleaseRequestedBy   string     `json:"releaseRequestedBy,omitempty"`
	ReleaseRequestedAt   *time.Time `json:"releaseRequestedAt,omitempty"`
	ReleaseRequestReason string     `json:"releaseRequestReason,omitempty"`
	ReleasedBy           string     `json:"releasedBy,omitempty"`
	ReleasedAt           *time.Time `json:"releasedAt,omitempty"`
	ReleaseReason        string     `json:"releaseReason,omitempty"`
	CreatedAt            time.Time  `json:"createdAt" oa:"required"`
	UpdatedAt            time.Time  `json:"updatedAt" oa:"required"`
}

type LegalHoldList struct {
	Items []LegalHold `json:"items" oa:"required"`
}

type RetentionPolicyUpsertRequest struct {
	KnowledgeBaseID    string `json:"knowledgeBaseId,omitempty"`
	RetentionDays      int    `json:"retentionDays"`
	ExpiryAction       string `json:"expiryAction,omitempty"`
	AutoExpireDays     int    `json:"autoExpireDays"`
	DualControlRelease bool   `json:"dualControlRelease"`
}

type RetentionPolicy struct {
	ID                     string    `json:"id,omitempty"`
	TenantID               string    `json:"tenantId" oa:"required"`
	KnowledgeBaseID        string    `json:"knowledgeBaseId" oa:"required"`
	RetentionDays          int       `json:"retentionDays" oa:"required"`
	EffectiveRetentionDays int       `json:"effectiveRetentionDays" oa:"required"`
	ExpiryAction           string    `json:"expiryAction" oa:"required"`
	AutoExpireDays         int       `json:"autoExpireDays" oa:"required"`
	DualControlRelease     bool      `json:"dualControlRelease" oa:"required"`
	Source                 string    `json:"source" oa:"required"`
	UpdatedBy              string    `json:"updatedBy,omitempty"`
	UpdatedAt              time.Time `json:"updatedAt,omitempty"`
}

type RetentionPolicyList struct {
	Items []RetentionPolicy `json:"items" oa:"required"`
}

type EDiscoveryExportCreateRequest struct {
	LegalHoldID     string     `json:"legalHoldId,omitempty"`
	CaseNumber      string     `json:"caseNumber,omitempty"`
	Custodian       string     `json:"custodian,omitempty"`
	KnowledgeBaseID string     `json:"knowledgeBaseId,omitempty"`
	DocumentIDs     []string   `json:"documentIds,omitempty"`
	DateFrom        *time.Time `json:"dateFrom,omitempty"`
	DateTo          *time.Time `json:"dateTo,omitempty"`
}

type EDiscoveryExport struct {
	ID               string         `json:"id" oa:"required"`
	TenantID         string         `json:"tenantId" oa:"required"`
	LegalHoldID      string         `json:"legalHoldId,omitempty"`
	CaseNumber       string         `json:"caseNumber,omitempty"`
	Custodian        string         `json:"custodian,omitempty"`
	KnowledgeBaseID  string         `json:"knowledgeBaseId,omitempty"`
	DocumentIDs      []string       `json:"documentIds,omitempty"`
	DateFrom         *time.Time     `json:"dateFrom,omitempty"`
	DateTo           *time.Time     `json:"dateTo,omitempty"`
	Status           string         `json:"status" oa:"required"`
	ScopeDeclaration map[string]any `json:"scopeDeclaration,omitempty"`
	BundleSHA256     string         `json:"bundleSha256,omitempty"`
	ManifestSHA256   string         `json:"manifestSha256,omitempty"`
	BundleSizeBytes  int64          `json:"bundleSizeBytes" oa:"required"`
	DocumentCount    int            `json:"documentCount" oa:"required"`
	VersionCount     int            `json:"versionCount" oa:"required"`
	CitationCount    int            `json:"citationCount" oa:"required"`
	AuditEventCount  int            `json:"auditEventCount" oa:"required"`
	ErrorCode        string         `json:"errorCode,omitempty"`
	ErrorMessage     string         `json:"errorMessage,omitempty"`
	RequestedBy      string         `json:"requestedBy" oa:"required"`
	ExpiresAt        *time.Time     `json:"expiresAt,omitempty"`
	StartedAt        *time.Time     `json:"startedAt,omitempty"`
	CompletedAt      *time.Time     `json:"completedAt,omitempty"`
	CreatedAt        time.Time      `json:"createdAt" oa:"required"`
	UpdatedAt        time.Time      `json:"updatedAt" oa:"required"`
}

type EDiscoveryExportList struct {
	Items []EDiscoveryExport `json:"items" oa:"required"`
}

type EDiscoveryDownloadLink struct {
	ExportID       string    `json:"exportId" oa:"required"`
	DownloadURL    string    `json:"downloadUrl" oa:"required"`
	ExpiresAt      time.Time `json:"expiresAt" oa:"required"`
	BundleSHA256   string    `json:"bundleSha256" oa:"required"`
	ManifestSHA256 string    `json:"manifestSha256" oa:"required"`
	SizeBytes      int64     `json:"sizeBytes" oa:"required"`
}
