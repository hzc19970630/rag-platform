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

// --- B8 Financial Minimum Compliance Hardening DTOs ---

type AuditChainSummary struct {
	Algorithm          string     `json:"algorithm" oa:"required"`
	HMACConfigured     bool       `json:"hmacConfigured" oa:"required"`
	KeyID              string     `json:"keyId,omitempty"`
	LastSeq            int64      `json:"lastSeq" oa:"required"`
	LastHash           string     `json:"lastHash" oa:"required"`
	AnchorSeq          int64      `json:"anchorSeq" oa:"required"`
	LastVerifiedSeq    int64      `json:"lastVerifiedSeq" oa:"required"`
	LastVerifiedAt     *time.Time `json:"lastVerifiedAt,omitempty"`
	LastVerifiedValid  *bool      `json:"lastVerifiedValid,omitempty"`
	HeadSignature      string     `json:"headSignature,omitempty"`
	HeadSignatureAlg   string     `json:"headSignatureAlg,omitempty"`
	HeadSignatureKeyID string     `json:"headSignatureKeyId,omitempty"`
}

type AuditChainVerifyResponse struct {
	TenantID           string    `json:"tenantId" oa:"required"`
	Valid              bool      `json:"valid" oa:"required"`
	Algorithm          string    `json:"algorithm" oa:"required"`
	KeyID              string    `json:"keyId,omitempty"`
	CheckedCount       int64     `json:"checkedCount" oa:"required"`
	LegacyCount        int64     `json:"legacyCount" oa:"required"`
	AnchorSeq          int64     `json:"anchorSeq" oa:"required"`
	FirstSeq           int64     `json:"firstSeq" oa:"required"`
	LastSeq            int64     `json:"lastSeq" oa:"required"`
	HeadHash           string    `json:"headHash" oa:"required"`
	HeadSignature      string    `json:"headSignature,omitempty"`
	HeadSignatureAlg   string    `json:"headSignatureAlg,omitempty"`
	HeadSignatureKeyID string    `json:"headSignatureKeyId,omitempty"`
	BrokenAtSeq        int64     `json:"brokenAtSeq,omitempty"`
	BrokenReason       string    `json:"brokenReason,omitempty"`
	VerifiedAt         time.Time `json:"verifiedAt" oa:"required"`
}

type ComplianceStatus struct {
	TenantID                string            `json:"tenantId" oa:"required"`
	RLSMode                 string            `json:"rlsMode" oa:"required"`
	CryptoProfile           string            `json:"cryptoProfile" oa:"required"`
	CredentialCipher        string            `json:"credentialCipher" oa:"required"`
	ObjectCipher            string            `json:"objectCipher" oa:"required"`
	SM2SigningEnabled       bool              `json:"sm2SigningEnabled" oa:"required"`
	SM2KeyID                string            `json:"sm2KeyId,omitempty"`
	SM2PublicKeyFingerprint string            `json:"sm2PublicKeyFingerprint,omitempty"`
	KMSProvider             string            `json:"kmsProvider" oa:"required"`
	KMSKeyID                string            `json:"kmsKeyId" oa:"required"`
	KMSHealthy              bool              `json:"kmsHealthy" oa:"required"`
	KMSError                string            `json:"kmsError,omitempty"`
	S3SSEMode               string            `json:"s3SseMode" oa:"required"`
	S3SSEKMSKeyID           string            `json:"s3SseKmsKeyId,omitempty"`
	AuditChain              AuditChainSummary `json:"auditChain" oa:"required"`
	EgressMode              string            `json:"egressMode" oa:"required"`
	EgressDeployHosts       []string          `json:"egressDeployHosts" oa:"required"`
	EgressTenantHosts       []string          `json:"egressTenantHosts" oa:"required"`
	EgressDenyPrivate       bool              `json:"egressDenyPrivate" oa:"required"`
	EgressRequireTLS        bool              `json:"egressRequireTls" oa:"required"`
	DLPEnabled              bool              `json:"dlpEnabled" oa:"required"`
	DLPMode                 string            `json:"dlpMode" oa:"required"`
	DLPKBOverrides          int               `json:"dlpKbOverrides" oa:"required"`
	GeneratedAt             time.Time         `json:"generatedAt" oa:"required"`
}

type KMSRotationReport struct {
	Provider            string    `json:"provider" oa:"required"`
	KeyID               string    `json:"keyId" oa:"required"`
	RotatedConnectors   int       `json:"rotatedConnectors" oa:"required"`
	RotatedProviders    int       `json:"rotatedProviders" oa:"required"`
	RotatedMFASecrets   int       `json:"rotatedMfaSecrets,omitempty"`
	SkippedAlreadyFresh int       `json:"skippedAlreadyFresh" oa:"required"`
	CompletedAt         time.Time `json:"completedAt" oa:"required"`
}

type DLPBuiltinRule struct {
	ID      string `json:"id" oa:"required"`
	Enabled bool   `json:"enabled" oa:"required"`
	Action  string `json:"action" oa:"required"`
}

type DLPCustomRule struct {
	Name        string `json:"name" oa:"required"`
	Pattern     string `json:"pattern" oa:"required"`
	Action      string `json:"action" oa:"required"`
	Replacement string `json:"replacement,omitempty"`
	Enabled     bool   `json:"enabled" oa:"required"`
}

type DLPPolicy struct {
	ID              string           `json:"id" oa:"required"`
	TenantID        string           `json:"tenantId" oa:"required"`
	KnowledgeBaseID string           `json:"knowledgeBaseId" oa:"required"`
	Enabled         bool             `json:"enabled" oa:"required"`
	Mode            string           `json:"mode" oa:"required"`
	ApplyOnIngest   bool             `json:"applyOnIngest" oa:"required"`
	ApplyOnQuery    bool             `json:"applyOnQuery" oa:"required"`
	ApplyOnOutput   bool             `json:"applyOnOutput" oa:"required"`
	BuiltinRules    []DLPBuiltinRule `json:"builtinRules" oa:"required"`
	CustomRules     []DLPCustomRule  `json:"customRules" oa:"required"`
	UpdatedBy       string           `json:"updatedBy" oa:"required"`
	CreatedAt       time.Time        `json:"createdAt" oa:"required"`
	UpdatedAt       time.Time        `json:"updatedAt" oa:"required"`
}

type DLPPolicyList struct {
	Items []DLPPolicy `json:"items" oa:"required"`
}

type DLPPolicyUpsertRequest struct {
	KnowledgeBaseID string           `json:"knowledgeBaseId,omitempty"`
	Enabled         bool             `json:"enabled"`
	Mode            string           `json:"mode,omitempty"`
	ApplyOnIngest   bool             `json:"applyOnIngest"`
	ApplyOnQuery    bool             `json:"applyOnQuery"`
	ApplyOnOutput   bool             `json:"applyOnOutput"`
	BuiltinRules    []DLPBuiltinRule `json:"builtinRules,omitempty"`
	CustomRules     *[]DLPCustomRule `json:"customRules,omitempty"`
}

type DLPTestRequest struct {
	KnowledgeBaseID string                  `json:"knowledgeBaseId,omitempty"`
	Text            string                  `json:"text" binding:"required" oa:"required"`
	Policy          *DLPPolicyUpsertRequest `json:"policy,omitempty"`
}

type DLPFindingCount struct {
	Rule   string `json:"rule" oa:"required"`
	Action string `json:"action" oa:"required"`
	Count  int    `json:"count" oa:"required"`
}

type DLPTestResponse struct {
	Text     string            `json:"text" oa:"required"`
	Modified bool              `json:"modified" oa:"required"`
	Blocked  bool              `json:"blocked" oa:"required"`
	Total    int               `json:"total" oa:"required"`
	Findings []DLPFindingCount `json:"findings" oa:"required"`
}

type EgressPolicy struct {
	DeploymentMode        string     `json:"deploymentMode" oa:"required"`
	DeploymentAllowlist   []string   `json:"deploymentAllowlist" oa:"required"`
	DeploymentDenyPrivate bool       `json:"deploymentDenyPrivate" oa:"required"`
	DeploymentRequireTLS  bool       `json:"deploymentRequireTls" oa:"required"`
	TenantEnabled         bool       `json:"tenantEnabled" oa:"required"`
	TenantAllowedHosts    []string   `json:"tenantAllowedHosts" oa:"required"`
	TenantDenyPrivate     bool       `json:"tenantDenyPrivate" oa:"required"`
	TenantRequireTLS      bool       `json:"tenantRequireTls" oa:"required"`
	UpdatedBy             string     `json:"updatedBy,omitempty"`
	UpdatedAt             *time.Time `json:"updatedAt,omitempty"`
}

type EgressPolicyUpsertRequest struct {
	Enabled        bool     `json:"enabled"`
	AllowedHosts   []string `json:"allowedHosts,omitempty"`
	DenyPrivateIPs bool     `json:"denyPrivateIps"`
	RequireHTTPS   bool     `json:"requireHttps"`
}

type EgressCheckRequest struct {
	URL string `json:"url" binding:"required" oa:"required"`
}

type EgressCheckResponse struct {
	Allowed bool   `json:"allowed" oa:"required"`
	Audited bool   `json:"audited" oa:"required"`
	Mode    string `json:"mode" oa:"required"`
	Host    string `json:"host" oa:"required"`
	Reason  string `json:"reason" oa:"required"`
}
