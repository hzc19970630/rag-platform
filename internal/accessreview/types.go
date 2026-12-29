package accessreview

import "time"

const (
	ScopeTenant        = "tenant"
	ScopeKnowledgeBase = "knowledge_base"

	CycleOneTime    = "one_time"
	CycleMonthly    = "monthly"
	CycleQuarterly  = "quarterly"
	CycleSemiannual = "semiannual"
	CycleAnnual     = "annual"

	CampaignStatusOpen      = "OPEN"
	CampaignStatusCompleted = "COMPLETED"
	CampaignStatusCancelled = "CANCELLED"

	DecisionPending   = "PENDING"
	DecisionConfirmed = "CONFIRMED"
	DecisionRevoked   = "REVOKED"
	DecisionException = "EXCEPTION"

	SubjectTenantMember = "tenant_member"
	SubjectKBMember     = "kb_member"
	SubjectFolderACL    = "folder_acl"
	SubjectAPIKey       = "api_key"
	SubjectSCIMToken    = "scim_token"

	FindingInactiveUser       = "inactive_user"
	FindingUnusedAPIKey       = "unused_api_key"
	FindingOwnerlessKB        = "ownerless_kb"
	FindingSingleOwnerTenant  = "single_owner_tenant"
	FindingOverprivilegedRole = "overprivileged_role"
	FindingOverprivilegedKey  = "overprivileged_api_key"

	DefaultStaleDays = 90
)

type CreateCampaignInput struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	ScopeType   string    `json:"scopeType"`
	ScopeID     string    `json:"scopeId,omitempty"`
	Cycle       string    `json:"cycle,omitempty"`
	ReviewerID  string    `json:"reviewerId,omitempty"`
	DueAt       time.Time `json:"dueAt"`
	StaleDays   int       `json:"staleDays,omitempty"`
}

type DecideItemInput struct {
	Decision           string     `json:"decision"`
	Reason             string     `json:"reason,omitempty"`
	ExceptionExpiresAt *time.Time `json:"exceptionExpiresAt,omitempty"`
}

type CampaignSummary struct {
	TotalItems     int `json:"totalItems"`
	PendingItems   int `json:"pendingItems"`
	ConfirmedItems int `json:"confirmedItems"`
	RevokedItems   int `json:"revokedItems"`
	ExceptionItems int `json:"exceptionItems"`
	RiskItems      int `json:"riskItems"`
}

type CampaignView struct {
	ID          string          `json:"id"`
	TenantID    string          `json:"tenantId"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	ScopeType   string          `json:"scopeType"`
	ScopeID     string          `json:"scopeId"`
	Cycle       string          `json:"cycle"`
	ReviewerID  string          `json:"reviewerId"`
	DueAt       time.Time       `json:"dueAt"`
	StaleDays   int             `json:"staleDays"`
	Status      string          `json:"status"`
	CreatedBy   string          `json:"createdBy"`
	CompletedBy string          `json:"completedBy,omitempty"`
	CompletedAt *time.Time      `json:"completedAt,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	Summary     CampaignSummary `json:"summary"`
}

type ItemSnapshot struct {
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

type ReviewItemView struct {
	ID                 string       `json:"id"`
	CampaignID         string       `json:"campaignId"`
	SubjectType        string       `json:"subjectType"`
	SubjectID          string       `json:"subjectId"`
	SubjectLabel       string       `json:"subjectLabel"`
	KnowledgeBaseID    string       `json:"knowledgeBaseId,omitempty"`
	FolderID           string       `json:"folderId,omitempty"`
	GrantedRole        string       `json:"grantedRole,omitempty"`
	Snapshot           ItemSnapshot `json:"snapshot"`
	RiskFlags          []string     `json:"riskFlags"`
	Decision           string       `json:"decision"`
	DecisionReason     string       `json:"decisionReason,omitempty"`
	ExceptionExpiresAt *time.Time   `json:"exceptionExpiresAt,omitempty"`
	DecidedBy          string       `json:"decidedBy,omitempty"`
	DecidedAt          *time.Time   `json:"decidedAt,omitempty"`
	CreatedAt          time.Time    `json:"createdAt"`
	UpdatedAt          time.Time    `json:"updatedAt"`
}

type FindingView struct {
	ID                string     `json:"id"`
	Category          string     `json:"category"`
	Severity          string     `json:"severity"`
	SubjectType       string     `json:"subjectType"`
	SubjectID         string     `json:"subjectId"`
	SubjectLabel      string     `json:"subjectLabel"`
	KnowledgeBaseID   string     `json:"knowledgeBaseId,omitempty"`
	Detail            string     `json:"detail"`
	LastActivityAt    *time.Time `json:"lastActivityAt,omitempty"`
	RecommendedAction string     `json:"recommendedAction"`
}

type FindingsReport struct {
	TenantID     string        `json:"tenantId"`
	GeneratedAt  time.Time     `json:"generatedAt"`
	InactiveDays int           `json:"inactiveDays"`
	Findings     []FindingView `json:"findings"`
}

type PermissionSnapshot struct {
	TenantID       string            `json:"tenantId"`
	GeneratedAt    time.Time         `json:"generatedAt"`
	InactiveDays   int               `json:"inactiveDays"`
	Campaign       *CampaignView     `json:"campaign,omitempty"`
	Items          []ReviewItemView  `json:"items,omitempty"`
	TenantMembers  []SnapshotMember  `json:"tenantMembers,omitempty"`
	KnowledgeBases []SnapshotKBGrant `json:"knowledgeBases,omitempty"`
	FolderACLs     []SnapshotFolder  `json:"folderAcls,omitempty"`
	APIKeys        []SnapshotAPIKey  `json:"apiKeys,omitempty"`
	SCIMTokens     []SnapshotToken   `json:"scimTokens,omitempty"`
	Findings       []FindingView     `json:"findings"`
}

type SnapshotMember struct {
	UserID      string     `json:"userId"`
	Email       string     `json:"email"`
	DisplayName string     `json:"displayName"`
	Role        string     `json:"role"`
	LastSeenAt  *time.Time `json:"lastSeenAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

type SnapshotKBGrant struct {
	KnowledgeBaseID   string    `json:"knowledgeBaseId"`
	KnowledgeBaseName string    `json:"knowledgeBaseName"`
	UserID            string    `json:"userId"`
	Email             string    `json:"email"`
	DisplayName       string    `json:"displayName"`
	Role              string    `json:"role"`
	IsOwner           bool      `json:"isOwner"`
	CreatedAt         time.Time `json:"createdAt"`
}

type SnapshotFolder struct {
	KnowledgeBaseID   string    `json:"knowledgeBaseId"`
	KnowledgeBaseName string    `json:"knowledgeBaseName"`
	FolderID          string    `json:"folderId"`
	FolderName        string    `json:"folderName"`
	FolderPath        string    `json:"folderPath"`
	UserID            string    `json:"userId"`
	Email             string    `json:"email"`
	DisplayName       string    `json:"displayName"`
	Role              string    `json:"role"`
	CreatedAt         time.Time `json:"createdAt"`
}

type SnapshotAPIKey struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	KeyPrefix          string     `json:"keyPrefix"`
	CreatedBy          string     `json:"createdBy"`
	Capabilities       []string   `json:"capabilities"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	Status             string     `json:"status"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	RevokedAt          *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
}

type SnapshotToken struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"tokenPrefix"`
	CreatedBy   string     `json:"createdBy"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

type ExportResult struct {
	ContentType string
	Filename    string
	Body        []byte
}
