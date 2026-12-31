// Package httpapi owns the HTTP wire contracts: request bodies, response
// bodies and the route manifest. Transport code binds and emits these types;
// persistence rows never reach the wire, and api/openapi/openapi.yaml is
// generated from this package by cmd/openapi.
package httpapi

import (
	"encoding/json"
	"time"
)

// MCPJSONRPCMessage models a JSON-RPC 2.0 envelope exchanged over the hosted
// remote MCP Streamable HTTP (/api/v1/mcp) and legacy SSE (/api/v1/mcp/sse)
// transports.
type MCPJSONRPCMessage struct {
	JSONRPC string          `json:"jsonrpc" oa:"required"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// Error is the shared error body. Field names match apperror responses.
type Error struct {
	Error   string `json:"error" oa:"required"`
	Message string `json:"message,omitempty"`
}

// PrincipalView is the safe projection of an authenticated principal.
type PrincipalView struct {
	SubjectID          string   `json:"subjectId"`
	TenantID           string   `json:"tenantId"`
	Capabilities       []string `json:"capabilities,omitempty"`
	CredentialType     string   `json:"credentialType,omitempty"`
	CredentialID       string   `json:"credentialId,omitempty"`
	AllowedMCPTools    []string `json:"allowedMcpTools,omitempty"`
	AuthSource         string   `json:"authSource,omitempty"`
	MustChangePassword bool     `json:"mustChangePassword,omitempty"`
	MFAEnabled         bool     `json:"mfaEnabled,omitempty"`
	MFASetupRequired   bool     `json:"mfaSetupRequired,omitempty"`
}

// FolderAccessView describes the folder subtree grants inside one knowledge base.
type FolderAccessView struct {
	FolderIDs   []string `json:"folderIds"`
	FolderPaths []string `json:"folderPaths"`
}

// ScopeView is the authorized resource scope resolved for the current request.
type ScopeView struct {
	SubjectID         string                      `json:"subjectId"`
	TenantID          string                      `json:"tenantId"`
	KnowledgeBaseIDs  []string                    `json:"knowledgeBaseIds"`
	ResourceIDs       []string                    `json:"resourceIds"`
	Capabilities      []string                    `json:"capabilities"`
	ACLVersion        string                      `json:"aclVersion"`
	FolderScopes      map[string]FolderAccessView `json:"folderScopes,omitempty"`
	WritableFolderIDs map[string][]string         `json:"writableFolderIds,omitempty"`
}

type MCPFeatures struct {
	RemoteEnabled       bool  `json:"remoteEnabled"`
	RemoteStateless     bool  `json:"remoteStateless"`
	WriteToolsEnabled   bool  `json:"writeToolsEnabled"`
	WriteMaxUploadBytes int64 `json:"writeMaxUploadBytes"`
}

type MeResponse struct {
	Principal           PrincipalView `json:"principal"`
	Scope               ScopeView     `json:"scope"`
	DevelopmentIdentity bool          `json:"developmentIdentity"`
	MCP                 *MCPFeatures  `json:"mcp,omitempty"`
}

type AuthConfig struct {
	OIDCEnabled       bool   `json:"oidcEnabled" oa:"required"`
	OIDCIssuer        string `json:"oidcIssuer"`
	LDAPEnabled       bool   `json:"ldapEnabled" oa:"required"`
	SCIMEnabled       bool   `json:"scimEnabled" oa:"required"`
	LocalAdminEnabled bool   `json:"localAdminEnabled" oa:"required"`
	DevAuthEnabled    bool   `json:"devAuthEnabled" oa:"required"`
	SessionCookie     string `json:"sessionCookie" oa:"required"`
	SessionTTLHours   int    `json:"sessionTTLHours" oa:"required"`
}

type LDAPLoginRequest struct {
	Username string `json:"username" oa:"required"`
	Password string `json:"password" oa:"required"`
}

type LocalLoginRequest struct {
	Email    string `json:"email" binding:"required" oa:"required"`
	Password string `json:"password" binding:"required" oa:"required"`
	TenantID string `json:"tenantId,omitempty"`
}

type LocalPasswordChangeRequest struct {
	CurrentPassword string `json:"currentPassword" binding:"required" oa:"required"`
	NewPassword     string `json:"newPassword" binding:"required" oa:"required"`
}

type DevLoginRequest struct {
	UserID   string `json:"userId"`
	TenantID string `json:"tenantId"`
}

type User struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"displayName"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type DevLoginResponse struct {
	Token                 string        `json:"token" oa:"required"`
	ExpiresAt             time.Time     `json:"expiresAt" oa:"required"`
	User                  User          `json:"user" oa:"required"`
	Principal             PrincipalView `json:"principal" oa:"required"`
	MFARequired           bool          `json:"mfaRequired,omitempty"`
	MFAChallengeToken     string        `json:"mfaChallengeToken,omitempty"`
	MFAChallengeExpiresAt *time.Time    `json:"mfaChallengeExpiresAt,omitempty"`
}

type MFAStatusResponse struct {
	Enabled                bool       `json:"enabled" oa:"required"`
	EnrolledAt             *time.Time `json:"enrolledAt,omitempty"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining" oa:"required"`
	Required               bool       `json:"required" oa:"required"`
}

type MFASetupResponse struct {
	Secret      string `json:"secret" oa:"required"`
	OtpauthURI  string `json:"otpauthUri" oa:"required"`
	Issuer      string `json:"issuer" oa:"required"`
	AccountName string `json:"accountName" oa:"required"`
}

type MFAConfirmRequest struct {
	Code string `json:"code" binding:"required" oa:"required"`
}

type MFAConfirmResponse struct {
	Enabled                bool       `json:"enabled" oa:"required"`
	EnrolledAt             *time.Time `json:"enrolledAt,omitempty"`
	RecoveryCodes          []string   `json:"recoveryCodes" oa:"required"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining" oa:"required"`
}

type MFADisableRequest struct {
	Code            string `json:"code" binding:"required" oa:"required"`
	CurrentPassword string `json:"currentPassword,omitempty"`
}

type MFARecoveryCodesRegenerateRequest struct {
	Code string `json:"code" binding:"required" oa:"required"`
}

type MFARecoveryCodesResponse struct {
	RecoveryCodes          []string `json:"recoveryCodes" oa:"required"`
	RecoveryCodesRemaining int      `json:"recoveryCodesRemaining" oa:"required"`
}

type MFAVerifyRequest struct {
	ChallengeToken string `json:"challengeToken,omitempty"`
	Code           string `json:"code" binding:"required" oa:"required"`
}

type RefreshResponse struct {
	Token     string    `json:"token" oa:"required"`
	ExpiresAt time.Time `json:"expiresAt" oa:"required"`
}

type APIKeyCreateRequest struct {
	Name               string     `json:"name" oa:"required"`
	Capabilities       []string   `json:"capabilities"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt"`
}

type APIKey struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	KeyPrefix          string     `json:"keyPrefix"`
	Capabilities       []string   `json:"capabilities"`
	KnowledgeBaseIDs   []string   `json:"knowledgeBaseIds"`
	AllowedMCPTools    []string   `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute *int       `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt          *time.Time `json:"expiresAt,omitempty"`
	RevokedAt          *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
}

type APIKeyList struct {
	Items []APIKey `json:"items" oa:"required"`
}

type APIKeyCreateResponse struct {
	APIKey APIKey `json:"apiKey" oa:"required"`
	Token  string `json:"token" oa:"required"`
}

type TenantMember struct {
	UserID      string `json:"userId"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
}

type TenantMemberList struct {
	Items []TenantMember `json:"items" oa:"required"`
}

type TenantMemberCreateRequest struct {
	UserID string `json:"userId" binding:"required"`
	Role   string `json:"role" binding:"required"`
}

type TenantMemberUpdateRequest struct {
	Role string `json:"role" binding:"required"`
}

type TenantMemberCounts struct {
	Total   int64 `json:"total"`
	Owners  int64 `json:"owners"`
	Admins  int64 `json:"admins"`
	Members int64 `json:"members"`
	Viewers int64 `json:"viewers"`
}

// TenantOverview is the operator-facing tenant snapshot. Counts exclude
// soft-deleted documents and cover the caller's tenant only.
type TenantOverview struct {
	ID                 string             `json:"id"`
	Name               string             `json:"name"`
	CreatedAt          time.Time          `json:"createdAt"`
	Members            TenantMemberCounts `json:"members"`
	KnowledgeBases     int64              `json:"knowledgeBases"`
	Documents          int64              `json:"documents"`
	StorageBytes       int64              `json:"storageBytes"`
	ChatQuestionsToday int64              `json:"chatQuestionsToday"`
}

// TenantQuotaField carries the effective limit plus its origin. Unlimited is
// true when Value is zero; Source is "tenant" or "deployment".
type TenantQuotaField struct {
	Value     int64  `json:"value"`
	Default   int64  `json:"default"`
	Source    string `json:"source"`
	Unlimited bool   `json:"unlimited"`
}

type TenantQuota struct {
	MaxDocuments       TenantQuotaField `json:"maxDocuments"`
	MaxStorageBytes    TenantQuotaField `json:"maxStorageBytes"`
	ChatRequestsPerDay TenantQuotaField `json:"chatRequestsPerDay"`
}

// TenantQuotaUpdateRequest replaces the tenant override object. A null or
// omitted field inherits the deployment default; zero means explicitly
// unlimited. Negative values are rejected.
type TenantQuotaUpdateRequest struct {
	MaxDocuments       *int64 `json:"maxDocuments" oa:"min=0"`
	MaxStorageBytes    *int64 `json:"maxStorageBytes" oa:"min=0"`
	ChatRequestsPerDay *int64 `json:"chatRequestsPerDay" oa:"min=0"`
}

// ConfigFieldDefinition is one business configuration parameter. Values are raw
// JSON so the same contract covers int, float, bool and string-list fields
// without redeclaring them for every new parameter.
type ConfigFieldDefinition struct {
	Key            string          `json:"key" oa:"required"`
	Domain         string          `json:"domain" oa:"required"`
	Group          string          `json:"group"`
	Kind           string          `json:"kind" oa:"required"`
	Default        json.RawMessage `json:"default"`
	Min            *float64        `json:"min,omitempty"`
	Max            *float64        `json:"max,omitempty"`
	Step           *float64        `json:"step,omitempty"`
	Enum           []string        `json:"enum,omitempty"`
	UnitKey        string          `json:"unitKey,omitempty"`
	ApplyMode      string          `json:"applyMode" oa:"required"`
	Impact         string          `json:"impact" oa:"required"`
	RebuildScope   string          `json:"rebuildScope" oa:"required"`
	Risk           string          `json:"risk"`
	Sensitivity    string          `json:"sensitivity"`
	LabelKey       string          `json:"labelKey"`
	DescriptionKey string          `json:"descriptionKey,omitempty"`
}

// ConfigFieldState is one effective value plus the tier it came from.
type ConfigFieldState struct {
	Value      json.RawMessage `json:"value"`
	Default    json.RawMessage `json:"default"`
	Deployment json.RawMessage `json:"deployment,omitempty"`
	Source     string          `json:"source" oa:"required"`
	ApplyMode  string          `json:"applyMode" oa:"required"`
}

// ConfigDomain carries the schema plus every visible tier for one domain.
type ConfigDomain struct {
	Schema             []ConfigFieldDefinition     `json:"schema" oa:"required"`
	DeploymentDefaults map[string]json.RawMessage  `json:"deploymentDefaults"`
	TenantOverride     map[string]json.RawMessage  `json:"tenantOverride"`
	Effective          map[string]json.RawMessage  `json:"effective"`
	Fields             map[string]ConfigFieldState `json:"fields"`
}

type TenantConfiguration struct {
	SchemaVersion string       `json:"schemaVersion"`
	Retrieval     ConfigDomain `json:"retrieval"`
	Chunking      ConfigDomain `json:"chunking"`
}

// TenantConfigurationUpdateRequest replaces both tenant override objects.
// Omitted domains clear their tenant tier.
type TenantConfigurationUpdateRequest struct {
	Retrieval map[string]json.RawMessage `json:"retrieval"`
	Chunking  map[string]json.RawMessage `json:"chunking"`
}

// ConfigConnectionTestRequest names the capability to probe with the stored
// deployment or tenant provider, not with credentials from the request body.
type ConfigConnectionTestRequest struct {
	Capability string `json:"capability" binding:"required"`
	ProviderID string `json:"providerId,omitempty"`
}

type ConfigConnectionTestResult struct {
	Healthy   bool      `json:"healthy"`
	Error     string    `json:"error,omitempty"`
	Dimension int       `json:"dimension,omitempty"`
	CheckedAt time.Time `json:"checkedAt"`
}

// ConfigHealthCheck is one configuration verification. Status is
// ok|warning|error|unknown|skipped; Severity is info|warning|high.
type ConfigHealthCheck struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	Severity    string    `json:"severity"`
	Summary     string    `json:"summary"`
	Detail      string    `json:"detail,omitempty"`
	Remediation string    `json:"remediation,omitempty"`
	CheckedAt   time.Time `json:"checkedAt"`
}

type ConfigHealth struct {
	Status      string              `json:"status"`
	HighRisk    int                 `json:"highRisk"`
	Checks      []ConfigHealthCheck `json:"checks" oa:"required"`
	GeneratedAt time.Time           `json:"generatedAt"`
}

// ConfigChangePreviewRequest asks what a proposed configuration would change.
// Scope is tenant or knowledge_base; the server enforces the matching
// permission. Retrieval and chunking replace the current override documents.
type ConfigChangePreviewRequest struct {
	Scope              string                     `json:"scope" binding:"required" oa:"enum=tenant|knowledge_base"`
	KnowledgeBaseID    string                     `json:"knowledgeBaseId,omitempty"`
	Retrieval          map[string]json.RawMessage `json:"retrieval"`
	Chunking           map[string]json.RawMessage `json:"chunking"`
	EmbeddingModel     string                     `json:"embeddingModel,omitempty"`
	EmbeddingDimension *int                       `json:"embeddingDimension,omitempty"`
}

type ConfigChange struct {
	Domain       string          `json:"domain"`
	Key          string          `json:"key"`
	OldValue     json.RawMessage `json:"oldValue"`
	NewValue     json.RawMessage `json:"newValue"`
	Source       string          `json:"source"`
	ApplyMode    string          `json:"applyMode"`
	Impact       string          `json:"impact"`
	RebuildScope string          `json:"rebuildScope"`
	Risk         string          `json:"risk"`
}

type ConfigChangeBlocker struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Remediation string `json:"remediation"`
}

type ConfigChangeAffected struct {
	KnowledgeBases int64 `json:"knowledgeBases"`
	Documents      int64 `json:"documents"`
	Chunks         int64 `json:"chunks"`
}

type ConfigChangePreview struct {
	Scope                 string                `json:"scope"`
	KnowledgeBaseID       string                `json:"knowledgeBaseId,omitempty"`
	Changes               []ConfigChange        `json:"changes" oa:"required"`
	Impact                string                `json:"impact"`
	RebuildRequired       bool                  `json:"rebuildRequired"`
	RebuildOptional       bool                  `json:"rebuildOptional"`
	RestartRequired       bool                  `json:"restartRequired"`
	Blockers              []ConfigChangeBlocker `json:"blockers"`
	Affected              ConfigChangeAffected  `json:"affected"`
	EstimatedDurationTier string                `json:"estimatedDurationTier"`
	EstimatedCostTier     string                `json:"estimatedCostTier"`
	Actions               []string              `json:"actions"`
}

type AuditEvent struct {
	ID           uint64    `json:"id"`
	TenantID     string    `json:"tenantId"`
	ActorID      string    `json:"actorId"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resourceType"`
	ResourceID   string    `json:"resourceId"`
	Allowed      bool      `json:"allowed"`
	Reason       string    `json:"reason"`
	RequestID    string    `json:"requestId"`
	IPAddress    string    `json:"ipAddress"`
	UserAgent    string    `json:"userAgent"`
	ChainSeq     int64     `json:"chainSeq,omitempty"`
	PrevHash     string    `json:"prevHash,omitempty"`
	EntryHash    string    `json:"entryHash,omitempty"`
	HashAlg      string    `json:"hashAlg,omitempty"`
	HashKID      string    `json:"hashKid,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

type AuditEventList struct {
	Items  []AuditEvent `json:"items" oa:"required"`
	Total  int64        `json:"total"`
	Limit  int          `json:"limit"`
	Offset int          `json:"offset"`
}

type KnowledgeBase struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenantId"`
	OwnerID            string    `json:"ownerId"`
	Name               string    `json:"name"`
	Description        string    `json:"description"`
	EmbeddingModel     string    `json:"embeddingModel"`
	EmbeddingDimension int       `json:"embeddingDimension"`
	ACLVersion         int64     `json:"aclVersion"`
	RetrievalConfig    string    `json:"retrievalConfig"`
	IndexingStrategy   string    `json:"indexingStrategy"`
	TableQAEnabled     string    `json:"tableQaEnabled"`
	PresetName         string    `json:"presetName"`
	PresetVersion      string    `json:"presetVersion"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

type KnowledgeBaseList struct {
	Items []KnowledgeBase `json:"items"`
}

type KnowledgeBaseCreateRequest struct {
	Name          string `json:"name" binding:"required,min=1,max=255" oa:"maxLength=255"`
	PresetName    string `json:"presetName"`
	PresetVersion string `json:"presetVersion"`
	Description   string `json:"description"`
}

type KnowledgeBaseUpdateRequest struct {
	Name               *string                  `json:"name" oa:"maxLength=255"`
	Description        *string                  `json:"description"`
	RetrievalConfig    *RetrievalConfigOverride `json:"retrieval_config"`
	IndexingStrategy   *IndexingStrategy        `json:"indexing_strategy"`
	EmbeddingModel     *string                  `json:"embedding_model"`
	EmbeddingDimension *int                     `json:"embedding_dimension"`
	ChatModel          *string                  `json:"chat_model"`
	RerankModel        *string                  `json:"rerank_model"`
	ChatFallbackModels *[]string                `json:"chat_fallback_models"`
	OCRFallbackModels  *[]string                `json:"ocr_fallback_models"`
	TableQAEnabled     *string                  `json:"table_qa_enabled"`
}

type KnowledgeBaseMember struct {
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	UserID          string    `json:"userId"`
	Role            string    `json:"role"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type KnowledgeBaseMemberList struct {
	Items []KnowledgeBaseMember `json:"items"`
}

type KnowledgeBaseMemberCreateRequest struct {
	UserID string `json:"user_id" binding:"required"`
	Role   string `json:"role" binding:"required" oa:"enum=viewer|editor"`
}

type FolderACLEntry struct {
	TenantID        string    `json:"tenantId"`
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	FolderID        string    `json:"folderId"`
	PrincipalType   string    `json:"principalType"`
	PrincipalID     string    `json:"principalId"`
	PrincipalName   string    `json:"principalName,omitempty"`
	UserID          string    `json:"userId,omitempty"`
	Role            string    `json:"role"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type InheritedFolderACLEntry struct {
	SourceFolderID   string `json:"sourceFolderId"`
	SourceFolderName string `json:"sourceFolderName"`
	SourceFolderPath string `json:"sourceFolderPath"`
	PrincipalType    string `json:"principalType"`
	PrincipalID      string `json:"principalId"`
	PrincipalName    string `json:"principalName,omitempty"`
	UserID           string `json:"userId,omitempty"`
	Role             string `json:"role"`
}

type FolderACLEntryList struct {
	FolderID        string                    `json:"folderId"`
	KnowledgeBaseID string                    `json:"knowledgeBaseId"`
	Items           []FolderACLEntry          `json:"items"`
	Inherited       []InheritedFolderACLEntry `json:"inherited"`
}

type KnowledgeBaseFolderACLItem struct {
	Entry      FolderACLEntry `json:"entry"`
	FolderName string         `json:"folderName"`
	FolderPath string         `json:"folderPath"`
}

type KnowledgeBaseFolderACLList struct {
	Items []KnowledgeBaseFolderACLItem `json:"items"`
}

type FolderACLUpsertRequest struct {
	UserID        string `json:"user_id,omitempty"`
	PrincipalType string `json:"principal_type,omitempty" oa:"enum=user|department|group"`
	PrincipalID   string `json:"principal_id,omitempty"`
	Role          string `json:"role" binding:"required" oa:"enum=viewer|editor"`
}

type RetrievalConfigOverride struct {
	TopK                 *int     `json:"top_k,omitempty"`
	EmbeddingTopK        *int     `json:"embedding_top_k,omitempty"`
	KeywordTopK          *int     `json:"keyword_top_k,omitempty"`
	VectorThreshold      *float64 `json:"vector_threshold,omitempty"`
	KeywordThreshold     *float64 `json:"keyword_threshold,omitempty"`
	RerankEnabled        *bool    `json:"rerank_enabled,omitempty"`
	RerankTopK           *int     `json:"rerank_top_k,omitempty"`
	RerankThreshold      *float64 `json:"rerank_threshold,omitempty"`
	VectorEFSearch       *int     `json:"vector_ef_search,omitempty" oa:"min=0,max=1000"`
	VectorOversample     *int     `json:"vector_oversample,omitempty" oa:"min=1,max=20"`
	VectorIterativeScan  *bool    `json:"vector_iterative_scan,omitempty"`
	ContextTokenLimit    *int     `json:"context_token_limit,omitempty"`
	AdjacentExpansion    *int     `json:"adjacent_expansion,omitempty"`
	MaxAdjacentChunks    *int     `json:"max_adjacent_chunks,omitempty"`
	MaxPerDocument       *int     `json:"max_per_document,omitempty" oa:"min=0,max=50"`
	RRFK                 *int     `json:"rrf_k,omitempty"`
	ExpansionScoreFactor *float64 `json:"expansion_score_factor,omitempty"`
}

// IndexingStrategy mirrors IndexingStrategyV1. It is a contract type so the
// HTTP tier never binds a retrieval-domain struct directly.
type IndexingStrategy struct {
	VectorEnabled        bool     `json:"vector_enabled"`
	KeywordEnabled       bool     `json:"keyword_enabled"`
	WikiEnabled          bool     `json:"wiki_enabled"`
	GraphEnabled         bool     `json:"graph_enabled"`
	RequiredCapabilities []string `json:"required_capabilities"`
}

// RetrievalParams is the resolved retrieval parameter set. The snake_case
// names are the configuration API contract.
type RetrievalParams struct {
	TopK                 int     `json:"top_k"`
	EmbeddingTopK        int     `json:"embedding_top_k"`
	KeywordTopK          int     `json:"keyword_top_k"`
	VectorThreshold      float64 `json:"vector_threshold"`
	KeywordThreshold     float64 `json:"keyword_threshold"`
	RerankEnabled        bool    `json:"rerank_enabled"`
	RerankTopK           int     `json:"rerank_top_k"`
	RerankThreshold      float64 `json:"rerank_threshold"`
	VectorEFSearch       int     `json:"vector_ef_search"`
	VectorOversample     int     `json:"vector_oversample"`
	VectorIterativeScan  bool    `json:"vector_iterative_scan"`
	ContextTokenLimit    int     `json:"context_token_limit"`
	AdjacentExpansion    int     `json:"adjacent_expansion"`
	MaxAdjacentChunks    int     `json:"max_adjacent_chunks"`
	MaxPerDocument       int     `json:"max_per_document"`
	RRFK                 int     `json:"rrf_k"`
	ExpansionScoreFactor float64 `json:"expansion_score_factor"`
}

type RetrievalConfiguration struct {
	GlobalDefaults        RetrievalParams         `json:"globalDefaults"`
	TenantOverride        RetrievalConfigOverride `json:"tenantOverride"`
	KnowledgeBaseOverride RetrievalConfigOverride `json:"knowledgeBaseOverride"`
	Effective             RetrievalParams         `json:"effective"`
	Sources               map[string]string       `json:"sources"`
	// Schema and Fields drive the workbench form: a new parameter only changes
	// the server schema, not this contract.
	Schema []ConfigFieldDefinition     `json:"schema"`
	Fields map[string]ConfigFieldState `json:"fields"`
}

// RetrievalConfigUpdateRequest is a schema-keyed override document. Unknown keys
// are rejected by the server against configschema before decoding, so adding a
// parameter does not require a contract change.
type RetrievalConfigUpdateRequest map[string]json.RawMessage

type ReadOnlyEmbedding struct {
	Source    string `json:"source"`
	Model     string `json:"model"`
	Dimension int    `json:"dimension"`
}

type ReadOnlyChunking struct {
	Size         int    `json:"size"`
	Overlap      int    `json:"overlap"`
	SplitMarkers string `json:"splitMarkers"`
	MinSize      int    `json:"minSize"`
}

type ReadOnlyChat struct {
	Source string `json:"source"`
	Model  string `json:"model"`
}

type ReadOnlyRerank struct {
	Source string `json:"source"`
	Model  string `json:"model"`
}

type ReadOnlyParser struct {
	Version          string   `json:"version"`
	SupportedFormats []string `json:"supportedFormats"`
}

type ReadOnlySystemConfiguration struct {
	Embedding ReadOnlyEmbedding `json:"embedding"`
	Chunking  ReadOnlyChunking  `json:"chunking"`
	Chat      ReadOnlyChat      `json:"chat"`
	Rerank    ReadOnlyRerank    `json:"rerank"`
	Parser    ReadOnlyParser    `json:"parser"`
}

type KnowledgeBaseConfiguration struct {
	SchemaVersion    string                      `json:"schemaVersion"`
	KnowledgeBaseID  string                      `json:"knowledgeBaseId"`
	ACLVersion       int64                       `json:"aclVersion"`
	IndexingStrategy IndexingStrategy            `json:"indexingStrategy"`
	Retrieval        RetrievalConfiguration      `json:"retrieval"`
	ModelBinding     ModelBinding                `json:"modelBinding"`
	ReadOnly         ReadOnlySystemConfiguration `json:"readOnly"`
	PresetName       string                      `json:"presetName,omitempty"`
	PresetVersion    string                      `json:"presetVersion,omitempty"`
}

// ModelBinding reports the effective chat/rerank/embedding model of a
// knowledge base and whether it comes from a KB override or the deployment
// default. Embedding is reported as pinned; the vector contract only moves
// through the managed rebuild.
type ModelBinding struct {
	Chat                ModelBindingEntry `json:"chat"`
	Rerank              ModelBindingEntry `json:"rerank"`
	Embedding           ModelBindingEntry `json:"embedding"`
	EmbeddingDimension  int               `json:"embeddingDimension"`
	EmbeddingLocked     bool              `json:"embeddingLocked"`
	EmbeddingLockReason string            `json:"embeddingLockReason,omitempty"`
	ChatFallbacks       []string          `json:"chatFallbacks"`
	OCRFallbacks        []string          `json:"ocrFallbacks"`
}

type ModelBindingEntry struct {
	Model   string `json:"model"`
	Version string `json:"version"`
	Source  string `json:"source"`
}

type Document struct {
	ID              string     `json:"id"`
	TenantID        string     `json:"tenantId"`
	KnowledgeBaseID string     `json:"knowledgeBaseId"`
	OwnerID         string     `json:"ownerId"`
	Filename        string     `json:"filename"`
	MimeType        string     `json:"mimeType"`
	Status          string     `json:"status"`
	LatestVersionID string     `json:"latestVersionId"`
	IndexMode       string     `json:"indexMode"`
	FolderID        string     `json:"folderId"`
	DeletedAt       *time.Time `json:"deletedAt,omitempty"`
	DeletedBy       string     `json:"deletedBy,omitempty"`
	PurgeAfter      *time.Time `json:"purgeAfter,omitempty"`
	RestoredAt      *time.Time `json:"restoredAt,omitempty"`
	MetadataOnly    bool       `json:"metadataOnly"`
	PurgedContentAt *time.Time `json:"purgedContentAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

type DocumentVersion struct {
	ID              string `json:"id"`
	DocumentID      string `json:"documentId"`
	TenantID        string `json:"tenantId"`
	KnowledgeBaseID string `json:"knowledgeBaseId"`
	Version         int    `json:"version"`
	ContentHash     string `json:"contentHash"`
	SizeBytes       int64  `json:"sizeBytes"`
	Status          string `json:"status"`
	ACLVersion      int64  `json:"aclVersion"`
	IndexMode       string `json:"indexMode"`
	StorageMode     string `json:"storageMode"`
	ParseStatus     string `json:"parseStatus"`
	ParseTruncated  bool   `json:"parseTruncated"`
	ParsedSheets    int    `json:"parsedSheets"`
	ParsedRows      int64  `json:"parsedRows"`
	KeywordRows     int64  `json:"keywordRows"`
	CoverageKnown   bool   `json:"coverageKnown"`
	VectorRows      int64  `json:"vectorRows"`
	TotalRows       int64  `json:"totalRows"`
	VectorSheets    int    `json:"vectorSheets"`
	TotalSheets     int    `json:"totalSheets"`
	SkippedImages   int    `json:"skippedImages"`
	SkippedCharts   int    `json:"skippedCharts"`
	SkippedNotes    int    `json:"skippedNotes"`
	// PageCoverage is the raw B7a per-page manifest JSON.
	PageCoverage    string    `json:"pageCoverage"`
	VectorTokens    int64     `json:"vectorTokens"`
	EstimatedTokens int64     `json:"estimatedTokens"`
	ErrorCode       string    `json:"errorCode"`
	ErrorMessage    string    `json:"errorMessage"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type TableFilter struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

type TableAsset struct {
	ID                string     `json:"id"`
	DocumentID        string     `json:"documentId"`
	DocumentVersionID string     `json:"documentVersionId"`
	Sheet             string     `json:"sheet"`
	Header            []string   `json:"header"`
	SQLColumns        []string   `json:"sqlColumns"`
	ColumnTypes       []string   `json:"columnTypes"`
	RowStart          int        `json:"rowStart"`
	RowEnd            int        `json:"rowEnd"`
	RowCount          int        `json:"rowCount"`
	ColumnCount       int        `json:"columnCount"`
	IndexMode         string     `json:"indexMode"`
	StorageMode       string     `json:"storageMode"`
	ParseStatus       string     `json:"parseStatus"`
	Truncated         bool       `json:"truncated"`
	TotalRows         int64      `json:"totalRows"`
	ParsedRows        int64      `json:"parsedRows"`
	HeaderRow         int        `json:"headerRow"`
	MaterializeStatus string     `json:"materializeStatus"`
	MaterializeError  string     `json:"materializeError"`
	MaterializedRows  int64      `json:"materializedRows"`
	ByteSize          int64      `json:"byteSize"`
	MaterializedAt    *time.Time `json:"materializedAt,omitempty"`
}

type TableAssetList struct {
	Items []TableAsset `json:"items"`
}

type TableQueryRequest struct {
	AssetID string        `json:"assetId" binding:"required"`
	Filters []TableFilter `json:"filters"`
	OrderBy string        `json:"orderBy"`
	Desc    bool          `json:"desc"`
	Limit   int           `json:"limit"`
}

type TableRow struct {
	RowNumber int               `json:"rowNumber"`
	Cells     map[string]string `json:"cells"`
}

type TableSQLRequest struct {
	AssetID string `json:"assetId" binding:"required"`
	SQL     string `json:"sql" binding:"required"`
	Params  []any  `json:"params,omitempty"`
	Preview bool   `json:"preview,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type TableSQLColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type TableSQLResult struct {
	AssetID      string           `json:"assetId"`
	Sheet        string           `json:"sheet"`
	SQL          string           `json:"sql"`
	Preview      bool             `json:"preview"`
	Columns      []TableSQLColumn `json:"columns"`
	Rows         [][]any          `json:"rows"`
	RowCount     int              `json:"rowCount"`
	ReturnedRows int              `json:"returnedRows"`
	Truncated    bool             `json:"truncated"`
	ElapsedMs    int64            `json:"elapsedMs"`
}

type TableAskRequest struct {
	Question string        `json:"question" binding:"required"`
	AssetID  string        `json:"assetId"`
	Filters  []TableFilter `json:"filters"`
	Limit    int           `json:"limit"`
}

type TableAskResult struct {
	Route        string     `json:"route"`
	Operation    string     `json:"operation"`
	Confidence   float64    `json:"confidence"`
	MatchedRules []string   `json:"matchedRules"`
	AssetID      string     `json:"assetId"`
	DocumentID   string     `json:"documentId"`
	Sheet        string     `json:"sheet"`
	Header       []string   `json:"header"`
	Column       string     `json:"column,omitempty"`
	GroupBy      []string   `json:"groupBy,omitempty"`
	TopN         int        `json:"topN,omitempty"`
	Offset       int        `json:"offset,omitempty"`
	Desc         bool       `json:"desc,omitempty"`
	Value        *float64   `json:"value,omitempty"`
	Rows         []TableRow `json:"rows"`
	Sample       []string   `json:"sample,omitempty"`
	MatchedRows  int        `json:"matchedRows"`
	TotalRows    int        `json:"totalRows"`
	SourceRows   int64      `json:"sourceRows,omitempty"`
	IndexMode    string     `json:"indexMode,omitempty"`
	StorageMode  string     `json:"storageMode,omitempty"`
	ParseStatus  string     `json:"parseStatus,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
	NeedsColumn  bool       `json:"needsColumn,omitempty"`
	Notes        []string   `json:"notes,omitempty"`
}

type TableAskSQLRequest struct {
	Question string `json:"question" binding:"required"`
	AssetID  string `json:"assetId"`
	Preview  bool   `json:"preview"`
}

type TableAskSQLPlan struct {
	Operation  string        `json:"operation"`
	Column     string        `json:"column,omitempty"`
	Filters    []TableFilter `json:"filters,omitempty"`
	OrderBy    string        `json:"orderBy,omitempty"`
	Desc       bool          `json:"desc,omitempty"`
	Limit      int           `json:"limit,omitempty"`
	Confidence float64       `json:"confidence"`
}

type TableAskSQLResult struct {
	Preview        bool             `json:"preview"`
	SQL            string           `json:"sql"`
	Plan           *TableAskSQLPlan `json:"plan,omitempty"`
	EstimatedRows  int64            `json:"estimatedRows"`
	Fallback       bool             `json:"fallback"`
	FallbackReason string           `json:"fallbackReason,omitempty"`
	Result         *TableAskResult  `json:"result,omitempty"`
	MatchedRows    int              `json:"matchedRows"`
	ElapsedMs      int64            `json:"elapsedMs"`
	Notes          []string         `json:"notes,omitempty"`
}

type TableQueryResult struct {
	AssetID     string     `json:"assetId"`
	Sheet       string     `json:"sheet"`
	Header      []string   `json:"header"`
	TotalRows   int        `json:"totalRows"`
	MatchedRows int        `json:"matchedRows"`
	Rows        []TableRow `json:"rows"`
	SourceRows  int64      `json:"sourceRows,omitempty"`
	StorageMode string     `json:"storageMode,omitempty"`
	ParseStatus string     `json:"parseStatus,omitempty"`
	Truncated   bool       `json:"truncated,omitempty"`
}

type SheetCoverage struct {
	Sheet             string     `json:"sheet"`
	StorageMode       string     `json:"storageMode"`
	ParseStatus       string     `json:"parseStatus"`
	IndexMode         string     `json:"indexMode"`
	TotalRows         int64      `json:"totalRows"`
	ParsedRows        int64      `json:"parsedRows"`
	ColumnCount       int        `json:"columnCount"`
	Truncated         bool       `json:"truncated"`
	MaterializeStatus string     `json:"materializeStatus"`
	MaterializeError  string     `json:"materializeError"`
	MaterializedRows  int64      `json:"materializedRows"`
	ByteSize          int64      `json:"byteSize"`
	MaterializedAt    *time.Time `json:"materializedAt,omitempty"`
}

// PageCoverageEntry is one row of the B7a per-page manifest. source is
// text|chart|ocr|media_skipped; reason is set for skipped pages.
type PageCoverageEntry struct {
	Page   int    `json:"page"`
	Source string `json:"source"`
	Reason string `json:"reason,omitempty"`
	Model  string `json:"model,omitempty"`
}

type DocumentIndexEstimate struct {
	DocumentID               string              `json:"documentId"`
	DocumentVersionID        string              `json:"documentVersionId"`
	IndexMode                string              `json:"indexMode"`
	StorageMode              string              `json:"storageMode"`
	ParseStatus              string              `json:"parseStatus"`
	ParseTruncated           bool                `json:"parseTruncated"`
	CoverageKnown            bool                `json:"coverageKnown"`
	TableCount               int64               `json:"tableCount"`
	TotalRows                int64               `json:"totalRows"`
	ParsedRows               int64               `json:"parsedRows"`
	KeywordRows              int64               `json:"keywordRows"`
	VectorRows               int64               `json:"vectorRows"`
	TotalSheets              int                 `json:"totalSheets"`
	ParsedSheets             int                 `json:"parsedSheets"`
	VectorSheets             int                 `json:"vectorSheets"`
	SkippedImages            int                 `json:"skippedImages"`
	SkippedCharts            int                 `json:"skippedCharts"`
	SkippedNotes             int                 `json:"skippedNotes"`
	CurrentVectorTokens      int64               `json:"currentVectorTokens"`
	DeepEstimatedTokens      int64               `json:"deepEstimatedTokens"`
	DeepEstimatedMinutes     float64             `json:"deepEstimatedMinutes"`
	TPMBudget                int64               `json:"tpmBudget"`
	MaterializeReadySheets   int                 `json:"materializeReadySheets"`
	MaterializePartialSheets int                 `json:"materializePartialSheets"`
	MaterializeFailedSheets  int                 `json:"materializeFailedSheets"`
	MaterializeMissingSheets int                 `json:"materializeMissingSheets"`
	MaterializeRows          int64               `json:"materializeRows"`
	MaterializeBytes         int64               `json:"materializeBytes"`
	Sheets                   []SheetCoverage     `json:"sheets"`
	OCRPages                 int                 `json:"ocrPages"`
	SkippedPages             int                 `json:"skippedPages"`
	ChartPages               int                 `json:"chartPages"`
	PageCoverage             []PageCoverageEntry `json:"pageCoverage"`
}

type DocumentIndexModeRequest struct {
	Mode string `json:"mode" binding:"required"`
}

// OCRReviewPage combines B7a per-page coverage, cached vision text, and current
// indexed child chunks for page-by-page inspection.
type OCRReviewPage struct {
	Page       int     `json:"page"`
	Source     string  `json:"source"`
	Reason     string  `json:"reason,omitempty"`
	Model      string  `json:"model,omitempty"`
	Renderable bool    `json:"renderable"`
	OCRText    string  `json:"ocrText"`
	OCRModel   string  `json:"ocrModel,omitempty"`
	Chunks     []Chunk `json:"chunks"`
}

type DocumentOCRReview struct {
	DocumentID        string          `json:"documentId"`
	DocumentVersionID string          `json:"documentVersionId"`
	Filename          string          `json:"filename"`
	MimeType          string          `json:"mimeType"`
	VersionStatus     string          `json:"versionStatus"`
	Renderable        bool            `json:"renderable"`
	TotalPages        int             `json:"totalPages"`
	ActiveVisionModel string          `json:"activeVisionModel,omitempty"`
	Pages             []OCRReviewPage `json:"pages"`
}

type OCRPageRetryResult struct {
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	PipelineID        string `json:"pipelineId"`
	Page              int    `json:"page"`
	Model             string `json:"model"`
	OCRText           string `json:"ocrText"`
	VersionStatus     string `json:"versionStatus"`
}

type PipelineRun struct {
	ID                string    `json:"id"`
	PipelineType      string    `json:"pipelineType"`
	TenantID          string    `json:"tenantId"`
	KnowledgeBaseID   string    `json:"knowledgeBaseId"`
	DocumentID        string    `json:"documentId"`
	DocumentVersionID string    `json:"documentVersionId"`
	RequestID         string    `json:"requestId"`
	TraceID           string    `json:"traceId"`
	IdempotencyKey    string    `json:"idempotencyKey"`
	Status            string    `json:"status"`
	ErrorCode         string    `json:"errorCode"`
	ErrorMessage      string    `json:"errorMessage"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

type StageRun struct {
	ID             uint64     `json:"id"`
	PipelineRunID  string     `json:"pipelineRunId"`
	Stage          string     `json:"stage"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	IdempotencyKey string     `json:"idempotencyKey"`
	ErrorCode      string     `json:"errorCode"`
	ErrorMessage   string     `json:"errorMessage"`
	StartedAt      *time.Time `json:"startedAt"`
	CompletedAt    *time.Time `json:"completedAt"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type DocumentView struct {
	Document Document         `json:"document"`
	Version  DocumentVersion  `json:"version"`
	Pipeline PipelineRun      `json:"pipeline"`
	Stages   []StageRun       `json:"stages"`
	Tags     []DocumentTagRef `json:"tags,omitempty"`
}

type DocumentVersionSummary struct {
	ID           string `json:"id"`
	Version      int    `json:"version"`
	SizeBytes    int64  `json:"sizeBytes"`
	Status       string `json:"status"`
	ErrorCode    string `json:"errorCode"`
	ErrorMessage string `json:"errorMessage"`
}

type DocumentSummary struct {
	Document     Document               `json:"document"`
	Version      DocumentVersionSummary `json:"version"`
	ContentReady bool                   `json:"contentReady"`
	Previewable  bool                   `json:"previewable"`
	Tags         []DocumentTagRef       `json:"tags"`
}

type DocumentTagRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Folder struct {
	ID              string    `json:"id"`
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	ParentID        string    `json:"parentId"`
	Name            string    `json:"name"`
	Path            string    `json:"path"`
	Depth           int       `json:"depth"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type FolderList struct {
	Items []Folder `json:"items"`
}

type FolderCreateRequest struct {
	Name     string `json:"name" binding:"required" oa:"required,maxLength=255"`
	ParentID string `json:"parentId"`
}

type FolderUpdateRequest struct {
	Name     *string `json:"name" oa:"maxLength=255"`
	ParentID *string `json:"parentId"`
}

type Tag struct {
	ID              string    `json:"id"`
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	Name            string    `json:"name"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type TagList struct {
	Items []Tag `json:"items"`
}

type TagCreateRequest struct {
	Name string `json:"name" binding:"required" oa:"required,maxLength=64"`
}

type TagUpdateRequest struct {
	Name string `json:"name" binding:"required" oa:"required,maxLength=64"`
}

// BatchDocumentsRequest applies one action to up to 100 documents. A partial
// success is reported per item instead of failing the whole request.
type BatchDocumentsRequest struct {
	Action      string   `json:"action" binding:"required"`
	DocumentIDs []string `json:"documentIds" binding:"required"`
	FolderID    string   `json:"folderId"`
	TagIDs      []string `json:"tagIds"`
}

type BatchDocumentResult struct {
	DocumentID   string `json:"documentId"`
	OK           bool   `json:"ok"`
	ErrorCode    string `json:"errorCode,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
}

type BatchDocumentsResult struct {
	Items []BatchDocumentResult `json:"items"`
}

type DocumentPage struct {
	SchemaVersion   string            `json:"schemaVersion"`
	KnowledgeBaseID string            `json:"knowledgeBaseId"`
	Items           []DocumentSummary `json:"items"`
	NextCursor      string            `json:"nextCursor"`
	HasMore         bool              `json:"hasMore"`
}

type Chunk struct {
	ChunkID           string `json:"chunkId"`
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	KnowledgeBaseID   string `json:"knowledgeBaseId"`
	ParentID          string `json:"parentId,omitempty"`
	Ordinal           int    `json:"ordinal"`
	Content           string `json:"content"`
	ContentHash       string `json:"contentHash"`
	HeadingPath       string `json:"headingPath"`
	PageNumber        int    `json:"pageNumber"`
	SourcePath        string `json:"sourcePath"`
	StartOffset       int    `json:"startOffset"`
	EndOffset         int    `json:"endOffset"`
	Status            string `json:"status"`
	CurrentRevision   int    `json:"currentRevision"`
	ChunkRevision     int    `json:"chunkRevision"`
	Editable          bool   `json:"editable"`
}

type ChunkEditRequest struct {
	Content          string `json:"content" binding:"required"`
	Reason           string `json:"reason,omitempty"`
	ExpectedRevision *int   `json:"expectedRevision,omitempty"`
}

type ChunkRevision struct {
	ID          string    `json:"id"`
	ChunkID     string    `json:"chunkId"`
	Revision    int       `json:"revision"`
	Content     string    `json:"content"`
	ContentHash string    `json:"contentHash"`
	Editor      string    `json:"editor"`
	Reason      string    `json:"reason"`
	Current     bool      `json:"current"`
	CreatedAt   time.Time `json:"createdAt"`
}

type ChunkRevisionPage struct {
	SchemaVersion   string          `json:"schemaVersion"`
	ChunkID         string          `json:"chunkId"`
	CurrentRevision int             `json:"currentRevision"`
	Items           []ChunkRevision `json:"items"`
}

type ChunkPage struct {
	SchemaVersion string  `json:"schemaVersion"`
	DocumentID    string  `json:"documentId"`
	VersionID     string  `json:"versionId"`
	Status        string  `json:"status"`
	Items         []Chunk `json:"items"`
	NextCursor    int     `json:"nextCursor"`
	HasMore       bool    `json:"hasMore"`
}

type PreviewBlock struct {
	BlockID     string `json:"blockId"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	HeadingPath string `json:"headingPath"`
	PageNumber  int    `json:"pageNumber"`
	SourcePath  string `json:"sourcePath"`
	StartOffset int    `json:"startOffset"`
	EndOffset   int    `json:"endOffset"`
}

type DocumentPreview struct {
	SchemaVersion   string         `json:"schemaVersion"`
	DocumentID      string         `json:"documentId"`
	VersionID       string         `json:"versionId"`
	KnowledgeBaseID string         `json:"knowledgeBaseId"`
	Filename        string         `json:"filename"`
	MimeType        string         `json:"mimeType"`
	Status          string         `json:"status"`
	Title           string         `json:"title"`
	Language        string         `json:"language"`
	ParserVersion   string         `json:"parserVersion"`
	Blocks          []PreviewBlock `json:"blocks"`
	Visibility      string         `json:"visibility"`
	Truncated       bool           `json:"truncated"`
	TotalRows       int64          `json:"totalRows"`
	IndexedRows     int64          `json:"indexedRows"`
	TotalSheets     int            `json:"totalSheets"`
	IndexedSheets   int            `json:"indexedSheets"`
}

type DocumentStatus struct {
	Document     Document         `json:"document"`
	Version      DocumentVersion  `json:"version"`
	Pipeline     PipelineRun      `json:"pipeline"`
	Stages       []StageRun       `json:"stages"`
	ContentReady bool             `json:"contentReady"`
	Previewable  bool             `json:"previewable"`
	Tags         []DocumentTagRef `json:"tags,omitempty"`
}

type DocumentVersionView struct {
	ID           string    `json:"id"`
	Version      int       `json:"version"`
	ContentHash  string    `json:"contentHash"`
	SizeBytes    int64     `json:"sizeBytes"`
	Status       string    `json:"status"`
	ErrorCode    string    `json:"errorCode"`
	ErrorMessage string    `json:"errorMessage"`
	Current      bool      `json:"current"`
	ContentReady bool      `json:"contentReady"`
	Restorable   bool      `json:"restorable"`
	CreatedAt    time.Time `json:"createdAt"`
}

type DocumentVersionPage struct {
	SchemaVersion string                `json:"schemaVersion"`
	DocumentID    string                `json:"documentId"`
	CurrentID     string                `json:"currentVersionId"`
	Items         []DocumentVersionView `json:"items"`
}

type DocumentEnvelope struct {
	Document Document `json:"document" oa:"required"`
}

type DocumentUploadRequest struct {
	File       string `json:"file" binding:"required" oa:"binary"`
	DocumentID string `json:"document_id"`
	FolderID   string `json:"folder_id,omitempty"`
	TagIDs     string `json:"tag_ids,omitempty"`
	TagNames   string `json:"tag_names,omitempty"`
}

// UploadSessionCreateRequest opens one resumable upload. A batch upload creates
// one session per file; there is deliberately no server-side batch transaction
// endpoint, so a single file failing cannot roll back the others.
type UploadSessionCreateRequest struct {
	Filename  string `json:"filename" binding:"required"`
	SizeBytes int64  `json:"sizeBytes" binding:"required"`
	MimeType  string `json:"mimeType"`
	// DocumentID is set only when replacing the content of an existing document.
	DocumentID string   `json:"documentId"`
	FolderID   string   `json:"folderId"`
	TagIDs     []string `json:"tagIds,omitempty"`
	TagNames   []string `json:"tagNames,omitempty"`
}

// UploadPartView is one byte range of the session. URL is present for direct
// transport and absent for proxy transport, where the part is PUT to the API.
type UploadPartView struct {
	Number    int    `json:"number"`
	SizeBytes int64  `json:"sizeBytes"`
	Uploaded  bool   `json:"uploaded"`
	URL       string `json:"url,omitempty"`
}

type UploadSessionView struct {
	ID              string           `json:"id"`
	KnowledgeBaseID string           `json:"knowledgeBaseId"`
	DocumentID      string           `json:"documentId"`
	TagIDs          []string         `json:"tagIds,omitempty"`
	Filename        string           `json:"filename"`
	SizeBytes       int64            `json:"sizeBytes"`
	PartSize        int64            `json:"partSize"`
	PartCount       int              `json:"partCount"`
	Transport       string           `json:"transport"`
	Status          string           `json:"status"`
	Parts           []UploadPartView `json:"parts,omitempty"`
	ExpiresAt       time.Time        `json:"expiresAt"`
	CreatedAt       time.Time        `json:"createdAt"`
	CompletedAt     *time.Time       `json:"completedAt,omitempty"`
	ErrorCode       string           `json:"errorCode,omitempty"`
	ErrorMessage    string           `json:"errorMessage,omitempty"`
}

// QueryPlanParams is the resolved parameter block embedded in a query plan.
// The retrieval domain intentionally has no JSON tags on Params, so the wire
// names are exported Go field names; this contract preserves that shape.
type QueryPlanParams struct {
	TopK                 int     `json:"TopK"`
	EmbeddingTopK        int     `json:"EmbeddingTopK"`
	KeywordTopK          int     `json:"KeywordTopK"`
	VectorThreshold      float64 `json:"VectorThreshold"`
	KeywordThreshold     float64 `json:"KeywordThreshold"`
	RerankEnabled        bool    `json:"RerankEnabled"`
	RerankTopK           int     `json:"RerankTopK"`
	RerankThreshold      float64 `json:"RerankThreshold"`
	VectorEFSearch       int     `json:"VectorEFSearch"`
	VectorOversample     int     `json:"VectorOversample"`
	VectorIterativeScan  bool    `json:"VectorIterativeScan"`
	ContextTokenLimit    int     `json:"ContextTokenLimit"`
	AdjacentExpansion    int     `json:"AdjacentExpansion"`
	MaxAdjacentChunks    int     `json:"MaxAdjacentChunks"`
	MaxPerDocument       int     `json:"MaxPerDocument"`
	RRFK                 int     `json:"RRFK"`
	ExpansionScoreFactor float64 `json:"ExpansionScoreFactor"`
}

type QueryPlan struct {
	SchemaVersion             string          `json:"schemaVersion"`
	RequestID                 string          `json:"requestId"`
	TenantID                  string          `json:"tenantId"`
	KnowledgeBaseIDs          []string        `json:"knowledgeBaseIds"`
	AuthorizationScopeVersion string          `json:"authorizationScopeVersion"`
	Intent                    string          `json:"intent"`
	Mode                      string          `json:"mode"`
	Rewrite                   string          `json:"rewrite"`
	TopK                      int             `json:"topK"`
	VectorEnabled             bool            `json:"vectorEnabled"`
	KeywordEnabled            bool            `json:"keywordEnabled"`
	RerankEnabled             bool            `json:"rerankEnabled"`
	Channels                  []string        `json:"channels,omitempty"`
	Fusion                    string          `json:"fusion,omitempty"`
	RequiredCapabilities      []string        `json:"requiredCapabilities"`
	Params                    QueryPlanParams `json:"params"`
	HistoryTurns              int             `json:"historyTurns,omitempty"`
}

type EvidenceCandidate struct {
	ChunkID           string   `json:"chunkId"`
	ChunkRevision     int      `json:"chunkRevision,omitempty"`
	DocumentID        string   `json:"documentId"`
	DocumentVersionID string   `json:"documentVersionId"`
	KnowledgeBaseID   string   `json:"knowledgeBaseId"`
	ParentID          string   `json:"parentId,omitempty"`
	Ordinal           int      `json:"ordinal"`
	Content           string   `json:"content"`
	ContentHash       string   `json:"contentHash"`
	HeadingPath       string   `json:"headingPath"`
	PageNumber        int      `json:"pageNumber"`
	SourcePath        string   `json:"sourcePath"`
	Score             float64  `json:"score"`
	VectorRank        int      `json:"vectorRank,omitempty"`
	KeywordRank       int      `json:"keywordRank,omitempty"`
	VectorScore       float64  `json:"vectorScore,omitempty"`
	KeywordScore      float64  `json:"keywordScore,omitempty"`
	Channels          []string `json:"channels"`
	RerankScore       *float64 `json:"rerankScore,omitempty"`
	EvidenceKind      string   `json:"evidenceKind,omitempty"`
}

type EvidenceSet struct {
	SchemaVersion             string              `json:"schemaVersion"`
	RequestID                 string              `json:"requestId"`
	AuthorizationScopeVersion string              `json:"authorizationScopeVersion"`
	Query                     string              `json:"query"`
	Plan                      QueryPlan           `json:"plan"`
	Items                     []EvidenceCandidate `json:"items"`
	TokenEstimate             int                 `json:"tokenEstimate"`
	RecallLatencyMS           int64               `json:"recallLatencyMs"`
	RerankApplied             bool                `json:"rerankApplied"`
	DroppedByAuthorization    int                 `json:"droppedByAuthorization"`
	KnowledgeBaseCounts       map[string]int      `json:"knowledgeBaseCounts,omitempty"`
}

type SearchRequest struct {
	Query                      string   `json:"query"`
	KnowledgeBaseID            string   `json:"knowledgeBaseId"`
	KnowledgeBaseIDs           []string `json:"knowledgeBaseIds,omitempty"`
	SessionOverride            string   `json:"sessionOverride"`
	TagIDs                     []string `json:"tagIds"`
	TopK                       *int     `json:"topK,omitempty"`
	ContextTokenLimit          *int     `json:"contextTokenLimit,omitempty"`
	MaxPerKnowledgeBase        *int     `json:"maxPerKnowledgeBase,omitempty"`
	DedupeAcrossKnowledgeBases *bool    `json:"dedupeAcrossKnowledgeBases,omitempty"`
}

type ConversationCreateRequest struct {
	KnowledgeBaseID string `json:"knowledge_base_id" oa:"required"`
	Title           string `json:"title"`
}

type MessageCreateRequest struct {
	Query           string   `json:"query" binding:"required"`
	RequestID       string   `json:"requestId"`
	SessionOverride string   `json:"sessionOverride"`
	TagIDs          []string `json:"tagIds,omitempty"`
}

type Conversation struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenantId"`
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	UserID          string    `json:"userId"`
	Title           string    `json:"title"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type ConversationList struct {
	Items []Conversation `json:"items"`
}

type Message struct {
	ID                        string    `json:"id"`
	ConversationID            string    `json:"conversationId"`
	TenantID                  string    `json:"tenantId"`
	KnowledgeBaseID           string    `json:"knowledgeBaseId"`
	UserID                    string    `json:"userId"`
	RequestID                 string    `json:"requestId"`
	Role                      string    `json:"role"`
	Content                   string    `json:"content"`
	Status                    string    `json:"status"`
	AuthorizationScopeVersion string    `json:"authorizationScopeVersion"`
	Model                     string    `json:"model"`
	LatencyMS                 int64     `json:"latencyMs"`
	ErrorCode                 string    `json:"errorCode,omitempty"`
	ErrorMessage              string    `json:"errorMessage,omitempty"`
	CreatedAt                 time.Time `json:"createdAt"`
	UpdatedAt                 time.Time `json:"updatedAt"`
}

type Citation struct {
	Index             int     `json:"index"`
	ChunkID           string  `json:"chunkId"`
	ChunkRevision     int     `json:"chunkRevision,omitempty"`
	DocumentID        string  `json:"documentId"`
	DocumentVersionID string  `json:"documentVersionId"`
	KnowledgeBaseID   string  `json:"knowledgeBaseId"`
	HeadingPath       string  `json:"headingPath"`
	PageNumber        int     `json:"pageNumber"`
	SourcePath        string  `json:"sourcePath"`
	Quote             string  `json:"quote"`
	Rank              int     `json:"rank"`
	Score             float64 `json:"score"`
}

type MessageView struct {
	Message   Message    `json:"message"`
	Citations []Citation `json:"citations"`
}

type MessageList struct {
	Items []MessageView `json:"items"`
}

type StreamEvent struct {
	EventID   string         `json:"event_id"`
	RequestID string         `json:"request_id" oa:"required"`
	Sequence  int            `json:"sequence" oa:"required"`
	Type      string         `json:"type" oa:"required"`
	Data      map[string]any `json:"data,omitempty"`
}

type CancelAnswerResponse struct {
	RequestID       string `json:"requestId" oa:"required"`
	Status          string `json:"status" oa:"required"`
	AlreadyTerminal bool   `json:"alreadyTerminal" oa:"required"`
	CancelledLocal  bool   `json:"cancelledLocal,omitempty"`
}

type S3ConnectorConfig struct {
	Endpoint             string   `json:"endpoint"`
	Bucket               string   `json:"bucket"`
	Prefix               string   `json:"prefix,omitempty"`
	Region               string   `json:"region,omitempty"`
	UseTLS               bool     `json:"useTls"`
	ForcePathStyle       bool     `json:"forcePathStyle"`
	IncludeExtensions    []string `json:"includeExtensions,omitempty"`
	ExcludePrefixes      []string `json:"excludePrefixes,omitempty"`
	SkipUnsupportedFiles *bool    `json:"skipUnsupportedFiles,omitempty"`
}

type DMSFieldMap struct {
	ItemsPath           string `json:"itemsPath,omitempty"`
	IDField             string `json:"idField,omitempty"`
	NameField           string `json:"nameField,omitempty"`
	PathField           string `json:"pathField,omitempty"`
	VersionField        string `json:"versionField,omitempty"`
	ChecksumField       string `json:"checksumField,omitempty"`
	DownloadURLField    string `json:"downloadUrlField,omitempty"`
	DeletedField        string `json:"deletedField,omitempty"`
	NextCursorField     string `json:"nextCursorField,omitempty"`
	HasMoreField        string `json:"hasMoreField,omitempty"`
	ACLGroupsField      string `json:"aclGroupsField,omitempty"`
	ACLDepartmentsField string `json:"aclDepartmentsField,omitempty"`
	ACLUsersField       string `json:"aclUsersField,omitempty"`
	ACLPrincipalsField  string `json:"aclPrincipalsField,omitempty"`
}

type EnterpriseDMSConfig struct {
	Preset               string            `json:"preset,omitempty"`
	BaseURL              string            `json:"baseUrl"`
	ListPath             string            `json:"listPath"`
	DownloadURLTemplate  string            `json:"downloadUrlTemplate,omitempty"`
	PaginationMode       string            `json:"paginationMode,omitempty"`
	PageSize             int               `json:"pageSize,omitempty"`
	MaxPages             int               `json:"maxPages,omitempty"`
	PageParam            string            `json:"pageParam,omitempty"`
	PageSizeParam        string            `json:"pageSizeParam,omitempty"`
	CursorParam          string            `json:"cursorParam,omitempty"`
	OffsetParam          string            `json:"offsetParam,omitempty"`
	ExtraHeaders         map[string]string `json:"extraHeaders,omitempty"`
	FieldMap             DMSFieldMap       `json:"fieldMap,omitempty"`
	SkipUnsupportedFiles *bool             `json:"skipUnsupportedFiles,omitempty"`
}

type WebDAVConfig struct {
	BaseURL              string   `json:"baseUrl"`
	RootPath             string   `json:"rootPath,omitempty"`
	MaxDepth             int      `json:"maxDepth,omitempty"`
	IncludeExtensions    []string `json:"includeExtensions,omitempty"`
	ExcludePrefixes      []string `json:"excludePrefixes,omitempty"`
	SkipUnsupportedFiles *bool    `json:"skipUnsupportedFiles,omitempty"`
}

type ConnectorTestResult struct {
	OK          bool      `json:"ok"`
	Message     string    `json:"message"`
	SampleCount int       `json:"sampleCount"`
	LatencyMS   int64     `json:"latencyMs"`
	CheckedAt   time.Time `json:"checkedAt"`
}

type SourceACLPrincipal struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Role string `json:"role,omitempty"`
}

type ExternalACLRule struct {
	ExternalKey   string `json:"externalKey"`
	PrincipalType string `json:"principalType"`
	PrincipalID   string `json:"principalId"`
	Role          string `json:"role,omitempty"`
}

type PathACLRule struct {
	PathPrefix   string               `json:"pathPrefix"`
	ExternalKeys []string             `json:"externalKeys,omitempty"`
	Principals   []SourceACLPrincipal `json:"principals,omitempty"`
}

type ACLMappingConfig struct {
	DefaultRole           string            `json:"defaultRole,omitempty"`
	AutoMatchExternalKeys *bool             `json:"autoMatchExternalKeys,omitempty"`
	AllowEmailAutoMatch   bool              `json:"allowEmailAutoMatch,omitempty"`
	FallbackToDefaultACL  bool              `json:"fallbackToDefaultAcl,omitempty"`
	Rules                 []ExternalACLRule `json:"rules,omitempty"`
	PathRules             []PathACLRule     `json:"pathRules,omitempty"`
}

type ConnectorTypeInfo struct {
	Type                     string   `json:"type"`
	DisplayName              string   `json:"displayName"`
	Description              string   `json:"description,omitempty"`
	Builtin                  bool     `json:"builtin"`
	SupportedCredentialTypes []string `json:"supportedCredentialTypes"`
	SupportsSourceACL        bool     `json:"supportsSourceAcl"`
}

type ConnectorTypeList struct {
	Types []ConnectorTypeInfo `json:"types" oa:"required"`
}

type ConnectorConfig struct {
	ManifestURL       string               `json:"manifestUrl,omitempty"`
	RequestsPerSecond float64              `json:"requestsPerSecond,omitempty"`
	MaxItemsPerRun    int                  `json:"maxItemsPerRun"`
	ACLMode           string               `json:"aclMode"`
	ACLMapping        *ACLMappingConfig    `json:"aclMapping,omitempty"`
	TargetFolderID    string               `json:"targetFolderId,omitempty"`
	TargetTagNames    []string             `json:"targetTagNames,omitempty"`
	S3                *S3ConnectorConfig   `json:"s3,omitempty"`
	EnterpriseDMS     *EnterpriseDMSConfig `json:"enterpriseDms,omitempty"`
	WebDAV            *WebDAVConfig        `json:"webdav,omitempty"`
	PluginConfig      map[string]any       `json:"pluginConfig,omitempty"`
}

type CredentialInput struct {
	Type         string `json:"type"`
	Token        string `json:"token,omitempty"`
	Username     string `json:"username,omitempty"`
	Password     string `json:"password,omitempty"`
	HeaderName   string `json:"headerName,omitempty"`
	AccessKey    string `json:"accessKey,omitempty"`
	SecretKey    string `json:"secretKey,omitempty"`
	SessionToken string `json:"sessionToken,omitempty"`
}

type ConnectorCreateRequest struct {
	Name                string           `json:"name" oa:"required"`
	Type                string           `json:"type" oa:"required"`
	Config              ConnectorConfig  `json:"config"`
	Credential          *CredentialInput `json:"credential"`
	SyncIntervalSeconds int              `json:"syncIntervalSeconds"`
	Enabled             *bool            `json:"enabled"`
}

type ConnectorUpdateRequest struct {
	Name                *string          `json:"name"`
	Config              *ConnectorConfig `json:"config"`
	Credential          *CredentialInput `json:"credential"`
	SyncIntervalSeconds *int             `json:"syncIntervalSeconds"`
	Enabled             *bool            `json:"enabled"`
}

type Connector struct {
	ID                  string          `json:"id"`
	TenantID            string          `json:"tenantId"`
	KnowledgeBaseID     string          `json:"knowledgeBaseId"`
	Name                string          `json:"name"`
	Type                string          `json:"type"`
	Config              ConnectorConfig `json:"config"`
	Enabled             bool            `json:"enabled"`
	SyncIntervalSeconds int             `json:"syncIntervalSeconds"`
	NextSyncAt          *time.Time      `json:"nextSyncAt,omitempty"`
	LastSyncAt          *time.Time      `json:"lastSyncAt,omitempty"`
	HasCredential       bool            `json:"hasCredential"`
	CreatedBy           string          `json:"createdBy"`
	CreatedAt           time.Time       `json:"createdAt"`
	UpdatedAt           time.Time       `json:"updatedAt"`
}

type ConnectorList struct {
	Connectors []Connector `json:"connectors" oa:"required"`
}

type ConnectorRun struct {
	ID              string          `json:"id"`
	TenantID        string          `json:"tenantId"`
	ConnectorID     string          `json:"connectorId"`
	KnowledgeBaseID string          `json:"knowledgeBaseId"`
	Mode            string          `json:"mode"`
	Status          string          `json:"status"`
	Cursor          json.RawMessage `json:"cursor"`
	ResumeOfRunID   string          `json:"resumeOfRunId,omitempty"`
	TriggeredBy     string          `json:"triggeredBy"`
	ItemsTotal      int             `json:"itemsTotal"`
	ItemsCreated    int             `json:"itemsCreated"`
	ItemsUpdated    int             `json:"itemsUpdated"`
	ItemsDeleted    int             `json:"itemsDeleted"`
	ItemsSkipped    int             `json:"itemsSkipped"`
	ItemsFailed     int             `json:"itemsFailed"`
	ErrorSummary    string          `json:"errorSummary,omitempty"`
	CancelRequested bool            `json:"cancelRequested"`
	Attempts        int             `json:"attempts"`
	StartedAt       *time.Time      `json:"startedAt,omitempty"`
	FinishedAt      *time.Time      `json:"finishedAt,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`
}

type ConnectorRunList struct {
	Runs []ConnectorRun `json:"runs" oa:"required"`
}

type PermissionMember struct {
	UserID string `json:"userId"`
	Role   string `json:"role"`
}

type ManagedFolderGrant struct {
	FolderID      string `json:"folderId"`
	PrincipalType string `json:"principalType"`
	PrincipalID   string `json:"principalId"`
	PrincipalName string `json:"principalName,omitempty"`
	Role          string `json:"role"`
	ExternalKey   string `json:"externalKey,omitempty"`
}

type ItemACLSummary struct {
	EnforcedDocuments  int64 `json:"enforcedDocuments"`
	TotalGrants        int64 `json:"totalGrants"`
	UnmappedDocuments  int64 `json:"unmappedDocuments"`
	DistinctPrincipals int64 `json:"distinctPrincipals"`
}

type ConnectorPermissions struct {
	ConnectorID         string               `json:"connectorId"`
	KnowledgeBaseID     string               `json:"knowledgeBaseId"`
	SourceACL           string               `json:"sourceAcl"`
	EffectiveACL        string               `json:"effectiveAcl"`
	ACLMode             string               `json:"aclMode"`
	ACLVersion          int64                `json:"aclVersion"`
	TargetFolderID      string               `json:"targetFolderId,omitempty"`
	Members             []PermissionMember   `json:"members"`
	ManagedFolderGrants []ManagedFolderGrant `json:"managedFolderGrants,omitempty"`
	ItemACLSummary      *ItemACLSummary      `json:"itemAclSummary,omitempty"`
	UnmappedKeys        []string             `json:"unmappedKeys,omitempty"`
}

type CancelResult struct {
	Cancelled bool `json:"cancelled" oa:"required"`
}

type StartResult struct {
	Started int `json:"started" oa:"required"`
}

type ProjectionRun struct {
	ID                string     `json:"id"`
	TenantID          string     `json:"tenantId"`
	KnowledgeBaseID   string     `json:"knowledgeBaseId"`
	EvidencePackageID string     `json:"evidencePackageId"`
	ProjectionType    string     `json:"projectionType"`
	Status            string     `json:"status"`
	SourceHash        string     `json:"sourceHash"`
	ACLVersion        int64      `json:"aclVersion"`
	BaseEpoch         int64      `json:"baseEpoch"`
	TargetEpoch       int64      `json:"targetEpoch"`
	Model             string     `json:"model"`
	PromptVersion     string     `json:"promptVersion"`
	RetryOfRunID      *string    `json:"retryOfRunId,omitempty"`
	ErrorCode         string     `json:"errorCode,omitempty"`
	ErrorMessage      string     `json:"errorMessage,omitempty"`
	UnitTotal         int        `json:"unitTotal"`
	UnitSucceeded     int        `json:"unitSucceeded"`
	UnitFailed        int        `json:"unitFailed"`
	CompletedAt       *time.Time `json:"completedAt,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

type ProjectionStageRun struct {
	ID              uint64     `json:"id"`
	ProjectionRunID string     `json:"projectionRunId"`
	ProjectionType  string     `json:"projectionType"`
	Stage           string     `json:"stage"`
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	IdempotencyKey  string     `json:"idempotencyKey"`
	ErrorCode       string     `json:"errorCode,omitempty"`
	ErrorMessage    string     `json:"errorMessage,omitempty"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	CompletedAt     *time.Time `json:"completedAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

type PageCounts struct {
	Total         int64 `json:"total"`
	Published     int64 `json:"published"`
	PendingReview int64 `json:"pendingReview"`
	Stale         int64 `json:"stale"`
	Indexed       int64 `json:"indexed"`
}

type GraphCounts struct {
	Snapshots      int64  `json:"snapshots"`
	ActiveSnapshot string `json:"activeSnapshot,omitempty"`
	Entities       int64  `json:"entities"`
	Relations      int64  `json:"relations"`
	PendingReview  int64  `json:"pendingReview"`
}

type ProjectionState struct {
	KnowledgeBaseID      string          `json:"knowledgeBaseId"`
	JoinStatus           string          `json:"joinStatus"`
	WikiEnabled          bool            `json:"wikiEnabled"`
	GraphEnabled         bool            `json:"graphEnabled"`
	Runs                 []ProjectionRun `json:"runs"`
	RelationRuns         []ProjectionRun `json:"relationRuns"`
	Pages                PageCounts      `json:"pages"`
	Graph                GraphCounts     `json:"graph"`
	TargetEpoch          int64           `json:"targetEpoch"`
	WikiAppliedEpoch     int64           `json:"wikiAppliedEpoch"`
	RelationAppliedEpoch int64           `json:"relationAppliedEpoch"`
	PendingChanges       int64           `json:"pendingChanges"`
	Invalidated          bool            `json:"invalidated"`
	ActiveWikiGeneration string          `json:"activeWikiGeneration,omitempty"`
}

type WikiGenerationRollbackResult struct {
	GenerationID string `json:"generationId"`
	GenerationNo int    `json:"generationNo"`
	Status       string `json:"status"`
}

type WikiPage struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenantId"`
	KnowledgeBaseID    string    `json:"knowledgeBaseId"`
	DocumentID         *string   `json:"documentId,omitempty"`
	PageType           string    `json:"pageType"`
	Slug               string    `json:"slug"`
	Title              string    `json:"title"`
	Status             string    `json:"status"`
	CurrentVersionID   *string   `json:"currentVersionId,omitempty"`
	PublishedVersionID *string   `json:"publishedVersionId,omitempty"`
	ACLVersion         int64     `json:"aclVersion"`
	SourceHash         string    `json:"sourceHash"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

type WikiPageVersion struct {
	ID              string     `json:"id"`
	WikiPageID      string     `json:"wikiPageId"`
	TenantID        string     `json:"tenantId"`
	KnowledgeBaseID string     `json:"knowledgeBaseId"`
	Version         int        `json:"version"`
	Content         string     `json:"content"`
	SourceHash      string     `json:"sourceHash"`
	GenerationModel string     `json:"generationModel"`
	PromptVersion   string     `json:"promptVersion"`
	ReviewStatus    string     `json:"reviewStatus"`
	ReviewNote      string     `json:"reviewNote,omitempty"`
	ReviewedBy      string     `json:"reviewedBy,omitempty"`
	ReviewedAt      *time.Time `json:"reviewedAt,omitempty"`
	ACLVersion      int64      `json:"aclVersion"`
	CreatedBy       string     `json:"createdBy,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
}

type WikiBlock struct {
	HeadingPath    string   `json:"headingPath"`
	Content        string   `json:"content"`
	SourceChunkIDs []string `json:"sourceChunkIds"`
}

type WikiPageSource struct {
	TenantID          string `json:"tenantId"`
	KnowledgeBaseID   string `json:"knowledgeBaseId"`
	WikiPageVersionID string `json:"wikiPageVersionId"`
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	ChunkID           string `json:"chunkId"`
	SourcePath        string `json:"sourcePath"`
	HeadingPath       string `json:"headingPath"`
	PageNumber        int    `json:"pageNumber"`
}

type WikiPageSummary struct {
	Page             WikiPage         `json:"page"`
	CurrentVersion   *WikiPageVersion `json:"currentVersion,omitempty"`
	PublishedVersion *WikiPageVersion `json:"publishedVersion,omitempty"`
}

type WikiPageList struct {
	Pages []WikiPageSummary `json:"pages" oa:"required"`
}

type WikiPageDetail struct {
	Page    WikiPage         `json:"page"`
	Version *WikiPageVersion `json:"version,omitempty"`
	Blocks  []WikiBlock      `json:"blocks"`
	Sources []WikiPageSource `json:"sources"`
}

type WikiVersionList struct {
	Versions []WikiPageVersion `json:"versions" oa:"required"`
}

type WikiRunDetail struct {
	Run    ProjectionRun        `json:"run"`
	Stages []ProjectionStageRun `json:"stages"`
}

type WikiRunList struct {
	Runs []ProjectionRun `json:"runs" oa:"required"`
}

type WikiReviewRequest struct {
	Action string `json:"action" binding:"required"`
	Note   string `json:"note"`
}

type WikiRollbackRequest struct {
	VersionID string `json:"version_id" binding:"required"`
}

type KnowledgeHit struct {
	PageID          string           `json:"pageId"`
	VersionID       string           `json:"wikiPageVersionId"`
	KnowledgeBaseID string           `json:"knowledgeBaseId"`
	Title           string           `json:"title"`
	Content         string           `json:"content"`
	Score           float64          `json:"score"`
	Sources         []WikiPageSource `json:"sources"`
}

type KnowledgeSearchResult struct {
	Query  string         `json:"query"`
	Items  []KnowledgeHit `json:"items"`
	Joined bool           `json:"joined"`
}

type GraphSource struct {
	DocumentID        string `json:"documentId"`
	DocumentVersionID string `json:"documentVersionId"`
	ChunkID           string `json:"chunkId"`
	SourcePath        string `json:"sourcePath"`
	HeadingPath       string `json:"headingPath,omitempty"`
	PageNumber        int    `json:"pageNumber,omitempty"`
}

type GraphEntity struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Type       string            `json:"type,omitempty"`
	Properties map[string]string `json:"properties,omitempty"`
	Aliases    []string          `json:"aliases"`
	Sources    []GraphSource     `json:"sources"`
}

type GraphRelation struct {
	ID         string            `json:"id"`
	SubjectID  string            `json:"subjectId"`
	Subject    string            `json:"subject"`
	Predicate  string            `json:"predicate"`
	ObjectID   string            `json:"objectId"`
	Object     string            `json:"object"`
	Properties map[string]string `json:"properties,omitempty"`
	Confidence float64           `json:"confidence"`
	Sources    []GraphSource     `json:"sources"`
}

type GraphNode struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Type       string            `json:"type,omitempty"`
	Properties map[string]string `json:"properties,omitempty"`
	Aliases    []string          `json:"aliases,omitempty"`
	Sources    []GraphSource     `json:"sources,omitempty"`
	Depth      int               `json:"depth"`
}

type GraphPath struct {
	NodeIDs []string `json:"nodeIds"`
	EdgeIDs []string `json:"edgeIds"`
}

type GraphSnapshot struct {
	ID              string     `json:"id"`
	TenantID        string     `json:"tenantId"`
	KnowledgeBaseID string     `json:"knowledgeBaseId"`
	ProjectionRunID string     `json:"projectionRunId"`
	Version         int        `json:"version"`
	Status          string     `json:"status"`
	SourceHash      string     `json:"sourceHash"`
	ACLVersion      int64      `json:"aclVersion"`
	TargetEpoch     int64      `json:"targetEpoch"`
	Model           string     `json:"model"`
	PromptVersion   string     `json:"promptVersion"`
	Stats           string     `json:"stats"`
	ReviewNote      string     `json:"reviewNote,omitempty"`
	ReviewedBy      string     `json:"reviewedBy,omitempty"`
	ReviewedAt      *time.Time `json:"reviewedAt,omitempty"`
	ActivatedAt     *time.Time `json:"activatedAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

type GraphEntityAlias struct {
	TenantID        string    `json:"tenantId"`
	KnowledgeBaseID string    `json:"knowledgeBaseId"`
	EntityID        string    `json:"entityId"`
	Alias           string    `json:"alias"`
	Normalized      string    `json:"normalized"`
	Rule            string    `json:"rule"`
	MergedKey       string    `json:"mergedKey,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type GraphSnapshotDetail struct {
	Snapshot  GraphSnapshot      `json:"snapshot"`
	Entities  []GraphEntity      `json:"entities"`
	Relations []GraphRelation    `json:"relations"`
	Aliases   []GraphEntityAlias `json:"aliases"`
}

type GraphSnapshotList struct {
	Snapshots []GraphSnapshot `json:"snapshots" oa:"required"`
}

type GraphQueryResult struct {
	Query      string          `json:"query"`
	SnapshotID string          `json:"snapshotId,omitempty"`
	Depth      int             `json:"depth"`
	Nodes      []GraphNode     `json:"nodes"`
	Edges      []GraphRelation `json:"edges"`
	Paths      []GraphPath     `json:"paths"`
	Truncated  bool            `json:"truncated"`
	Joined     bool            `json:"joined"`
}

type GraphRunDetail struct {
	Run      ProjectionRun        `json:"run"`
	Stages   []ProjectionStageRun `json:"stages"`
	Snapshot *GraphSnapshot       `json:"snapshot,omitempty"`
}

type GraphRunList struct {
	Runs []ProjectionRun `json:"runs" oa:"required"`
}

type GraphReviewRequest struct {
	Action string `json:"action" binding:"required"`
	Note   string `json:"note"`
}

type TaskDeadLetter struct {
	ID                uint64     `json:"id"`
	IdempotencyKey    string     `json:"idempotencyKey"`
	TenantID          string     `json:"tenantId"`
	KnowledgeBaseID   string     `json:"knowledgeBaseId"`
	DocumentVersionID string     `json:"documentVersionId"`
	TaskType          string     `json:"taskType"`
	Stage             string     `json:"stage"`
	Attempts          int        `json:"attempts"`
	LastError         string     `json:"lastError"`
	Status            string     `json:"status"`
	ResolvedAt        *time.Time `json:"resolvedAt,omitempty"`
	ResolvedBy        string     `json:"resolvedBy,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

type DeadLetterList struct {
	Items []TaskDeadLetter `json:"items" oa:"required"`
}

type TaskInbox struct {
	IdempotencyKey string     `json:"idempotencyKey"`
	TaskType       string     `json:"taskType"`
	Status         string     `json:"status"`
	StageRunID     uint64     `json:"stageRunId"`
	TenantID       *string    `json:"tenantId,omitempty"`
	LeaseOwner     string     `json:"leaseOwner"`
	LeaseUntil     *time.Time `json:"leaseUntil"`
	ProcessedAt    *time.Time `json:"processedAt"`
	LastError      string     `json:"lastError"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type OutboxEvent struct {
	ID             uint64     `json:"id"`
	TenantID       string     `json:"tenantId"`
	AggregateType  string     `json:"aggregateType"`
	AggregateID    string     `json:"aggregateId"`
	EventType      string     `json:"eventType"`
	IdempotencyKey string     `json:"idempotencyKey"`
	Attempts       int        `json:"attempts"`
	NextAttemptAt  *time.Time `json:"nextAttemptAt,omitempty"`
	LastError      string     `json:"lastError,omitempty"`
	PublishedAt    *time.Time `json:"publishedAt"`
	CreatedAt      time.Time  `json:"createdAt"`
}

type MechanismState struct {
	Mechanism     string     `json:"mechanism"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts,omitempty"`
	LeaseUntil    *time.Time `json:"leaseUntil,omitempty"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	Detail        string     `json:"detail,omitempty"`
}

type TaskInspection struct {
	Task       any              `json:"task" oa:"required"`
	Kind       string           `json:"kind" oa:"required"`
	Mechanisms []MechanismState `json:"mechanisms" oa:"required"`
	Inbox      *TaskInbox       `json:"inbox,omitempty"`
	Pipeline   *PipelineRun     `json:"pipeline,omitempty"`
	Stage      *StageRun        `json:"stage,omitempty"`
	Outbox     []OutboxEvent    `json:"outbox" oa:"required"`
	DeadLetter *TaskDeadLetter  `json:"deadLetter,omitempty"`
}

type ReconcileReport struct {
	DocumentsRepaired   int64 `json:"documentsRepaired"`
	VersionsRepaired    int64 `json:"versionsRepaired"`
	StagesRequeued      int   `json:"stagesRequeued"`
	PipelinesCancelled  int   `json:"pipelinesCancelled"`
	InboxesExpired      int64 `json:"inboxesExpired"`
	InboxesAbandoned    int64 `json:"inboxesAbandoned"`
	DeadLettersResolved int64 `json:"deadLettersResolved"`
}

type OpsSnapshot struct {
	Stages           map[string]map[string]int64 `json:"stages"`
	ParseFailureRate float64                     `json:"parseFailureRate"`
	ModelErrors24h   int64                       `json:"modelErrors24h"`
	DeadLetters      map[string]int64            `json:"deadLetters"`
	OutboxBacklog    int64                       `json:"outboxBacklog"`
	OutboxParked     int64                       `json:"outboxParked"`
}

type OpsMetrics map[string]any

// B13 tenant model catalog. The admin surface manages providers; the catalog
// endpoint is the read-only merged view used by knowledge-base settings.
type ModelCatalogEntry struct {
	ID                      string  `json:"id"`
	ProviderID              string  `json:"providerId"`
	Provider                string  `json:"provider"`
	Model                   string  `json:"model"`
	DisplayName             string  `json:"displayName"`
	Capability              string  `json:"capability"`
	Version                 string  `json:"version"`
	Dimension               int     `json:"dimension"`
	Source                  string  `json:"source"`
	Enabled                 bool    `json:"enabled"`
	SupportsTools           bool    `json:"supportsTools"`
	SupportsVision          bool    `json:"supportsVision"`
	InputCostPerMillionUSD  float64 `json:"inputCostPerMillionUsd"`
	OutputCostPerMillionUSD float64 `json:"outputCostPerMillionUsd"`
}

type ModelCatalog struct {
	Items []ModelCatalogEntry `json:"items"`
}

type ModelProvider struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Kind           string              `json:"kind"`
	BaseURL        string              `json:"baseUrl"`
	APIKeySet      bool                `json:"apiKeySet"`
	HealthURL      string              `json:"healthUrl"`
	RerankProtocol string              `json:"rerankProtocol,omitempty"`
	Enabled        bool                `json:"enabled"`
	CreatedAt      time.Time           `json:"createdAt"`
	UpdatedAt      time.Time           `json:"updatedAt"`
	Models         []ModelCatalogEntry `json:"models"`
}

type ModelProviderList struct {
	Items []ModelProvider `json:"items"`
}

type ModelCatalogEntryRequest struct {
	Model                   string  `json:"model" binding:"required"`
	DisplayName             string  `json:"display_name"`
	Capability              string  `json:"capability" binding:"required"`
	Version                 string  `json:"version"`
	Dimension               int     `json:"dimension"`
	Enabled                 *bool   `json:"enabled"`
	SupportsTools           *bool   `json:"supports_tools"`
	SupportsVision          *bool   `json:"supports_vision"`
	InputCostPerMillionUSD  float64 `json:"input_cost_per_million_usd"`
	OutputCostPerMillionUSD float64 `json:"output_cost_per_million_usd"`
}

// ModelProviderUpsertRequest is a whole-provider write: Models replaces the
// entry list, and an absent api_key keeps the stored credential.
type ModelProviderUpsertRequest struct {
	Name           string                     `json:"name" binding:"required"`
	Kind           string                     `json:"kind" binding:"required"`
	BaseURL        string                     `json:"base_url" binding:"required"`
	APIKey         *string                    `json:"api_key"`
	HealthURL      string                     `json:"health_url"`
	RerankProtocol string                     `json:"rerank_protocol,omitempty"`
	Enabled        *bool                      `json:"enabled"`
	Models         []ModelCatalogEntryRequest `json:"models"`
}

type ModelProviderTestResult struct {
	Healthy   bool      `json:"healthy"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checkedAt"`
}

// VisionModelSetting describes how an organization selects the chat model used
// for document OCR and multimodal image parsing.
type VisionModelSetting struct {
	Mode            string `json:"mode"`
	Model           string `json:"model"`
	EffectiveModel  string `json:"effectiveModel"`
	EffectiveSource string `json:"effectiveSource"`
	DeploymentModel string `json:"deploymentModel"`
	OfflineMode     string `json:"offlineMode,omitempty"`
	OfflineEngine   string `json:"offlineEngine,omitempty"`
}

type VisionModelSettingUpdateRequest struct {
	Mode  string `json:"mode" binding:"required"`
	Model string `json:"model"`
}

// EmbeddingMigrationStartRequest names the target model. The dimension comes
// from the model catalog so a caller cannot declare an incompatible space.
type EmbeddingMigrationStartRequest struct {
	TargetModel string `json:"targetModel" binding:"required"`
}

// EmbeddingMigrationV1 is the operator view of a managed vector-space move.
type EmbeddingMigrationV1 struct {
	ID              string     `json:"id"`
	KnowledgeBaseID string     `json:"knowledgeBaseId"`
	Status          string     `json:"status"`
	SourceModel     string     `json:"sourceModel"`
	SourceDimension int        `json:"sourceDimension"`
	TargetModel     string     `json:"targetModel"`
	TargetDimension int        `json:"targetDimension"`
	TotalChunks     int64      `json:"totalChunks"`
	DoneChunks      int64      `json:"doneChunks"`
	CursorChunkID   string     `json:"cursorChunkId,omitempty"`
	ErrorCode       string     `json:"errorCode,omitempty"`
	ErrorMessage    string     `json:"errorMessage,omitempty"`
	CreatedBy       string     `json:"createdBy,omitempty"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	ReadyAt         *time.Time `json:"readyAt,omitempty"`
	CutoverAt       *time.Time `json:"cutoverAt,omitempty"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

// RetrievalFeedbackRequest records one answer rating or citation click.
type RetrievalFeedbackRequest struct {
	Kind       string `json:"kind" binding:"required"`
	CitationID string `json:"citationId"`
	ChunkID    string `json:"chunkId"`
}

type RetrievalQualityChunk struct {
	ChunkID string `json:"chunkId"`
	Count   int64  `json:"count"`
}

type RetrievalQualitySummary struct {
	Helpful        int64                   `json:"helpful"`
	Unhelpful      int64                   `json:"unhelpful"`
	CitationClicks int64                   `json:"citationClicks"`
	HelpfulRate    float64                 `json:"helpfulRate"`
	Messages       int64                   `json:"messages"`
	TopUnhelpful   []RetrievalQualityChunk `json:"topUnhelpful"`
	Since          time.Time               `json:"since"`
	QualityStatus  string                  `json:"qualityStatus"`
	LatestEval     *RetrievalEvalRun       `json:"latestEval,omitempty"`
}

type RetrievalEvalRunRequest struct {
	Kind            string             `json:"kind" binding:"required"`
	KnowledgeBaseID string             `json:"knowledgeBaseId"`
	Status          string             `json:"status" binding:"required"`
	ConfigHash      string             `json:"configHash"`
	Metrics         map[string]float64 `json:"metrics" binding:"required"`
	Report          json.RawMessage    `json:"report"`
}

type RetrievalEvalRun struct {
	ID              string             `json:"id"`
	KnowledgeBaseID string             `json:"knowledgeBaseId"`
	Kind            string             `json:"kind"`
	Status          string             `json:"status"`
	ConfigHash      string             `json:"configHash"`
	Metrics         map[string]float64 `json:"metrics,omitempty"`
	CreatedAt       time.Time          `json:"createdAt"`
}

type Preset struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	DisplayName string   `json:"displayName"`
	Description string   `json:"description"`
	Vertical    string   `json:"vertical"`
	Formats     []string `json:"formats"`
	Source      string   `json:"source"`
}

type PresetDetail struct {
	Source   string          `json:"source"`
	Manifest json.RawMessage `json:"manifest"`
}

type PresetWriteRequest struct {
	Manifest json.RawMessage `json:"manifest" binding:"required"`
}

type PresetCloneRequest struct {
	Name    string `json:"name" binding:"required"`
	Version string `json:"version" binding:"required"`
}

type PresetList struct {
	Items []Preset `json:"items"`
}

type MCPToolSummary struct {
	ToolName     string  `json:"toolName"`
	TotalCalls   int64   `json:"totalCalls"`
	SuccessCount int64   `json:"successCount"`
	ErrorCount   int64   `json:"errorCount"`
	AvgLatencyMS float64 `json:"avgLatencyMs"`
	P95LatencyMS float64 `json:"p95LatencyMs"`
}

type MCPConnectionSummary struct {
	APIKeyID            string           `json:"apiKeyId"`
	APIKeyName          string           `json:"apiKeyName"`
	KeyPrefix           string           `json:"keyPrefix"`
	Status              string           `json:"status"`
	Capabilities        []string         `json:"capabilities"`
	KnowledgeBaseIDs    []string         `json:"knowledgeBaseIds"`
	AllowedMCPTools     []string         `json:"allowedMcpTools,omitempty"`
	RateLimitPerMinute  *int             `json:"rateLimitPerMinute,omitempty"`
	ExpiresAt           *time.Time       `json:"expiresAt,omitempty"`
	RevokedAt           *time.Time       `json:"revokedAt,omitempty"`
	LastUsedAt          *time.Time       `json:"lastUsedAt,omitempty"`
	CreatedAt           time.Time        `json:"createdAt"`
	TotalCalls          int64            `json:"totalCalls"`
	SuccessCount        int64            `json:"successCount"`
	ErrorCount          int64            `json:"errorCount"`
	Denied403Count      int64            `json:"denied403Count"`
	RateLimited429Count int64            `json:"rateLimited429Count"`
	TimeoutCount        int64            `json:"timeoutCount"`
	SuccessRate         float64          `json:"successRate"`
	AvgLatencyMS        float64          `json:"avgLatencyMs"`
	P95LatencyMS        float64          `json:"p95LatencyMs"`
	LastCallAt          *time.Time       `json:"lastCallAt,omitempty"`
	LastErrorCode       string           `json:"lastErrorCode,omitempty"`
	LastErrorAt         *time.Time       `json:"lastErrorAt,omitempty"`
	LastClient          string           `json:"lastClient,omitempty"`
	Tools               []MCPToolSummary `json:"tools"`
}

type MCPConnectionTotals struct {
	TotalConnections    int     `json:"totalConnections"`
	ActiveConnections   int     `json:"activeConnections"`
	RevokedConnections  int     `json:"revokedConnections"`
	ExpiredConnections  int     `json:"expiredConnections"`
	TotalCalls          int64   `json:"totalCalls"`
	SuccessCount        int64   `json:"successCount"`
	ErrorCount          int64   `json:"errorCount"`
	Denied403Count      int64   `json:"denied403Count"`
	RateLimited429Count int64   `json:"rateLimited429Count"`
	TimeoutCount        int64   `json:"timeoutCount"`
	SuccessRate         float64 `json:"successRate"`
	AvgLatencyMS        float64 `json:"avgLatencyMs"`
	P95LatencyMS        float64 `json:"p95LatencyMs"`
}

type MCPConnectionsResponse struct {
	WindowDays  int                    `json:"windowDays"`
	Totals      MCPConnectionTotals    `json:"totals" oa:"required"`
	Connections []MCPConnectionSummary `json:"connections" oa:"required"`
}

type MCPInvocation struct {
	ID         uint64    `json:"id"`
	APIKeyID   string    `json:"apiKeyId"`
	ActorID    string    `json:"actorId"`
	ToolName   string    `json:"toolName"`
	ClientName string    `json:"clientName,omitempty"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	StatusCode int       `json:"statusCode"`
	Outcome    string    `json:"outcome"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	DurationMS int64     `json:"durationMs"`
	RequestID  string    `json:"requestId,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

type MCPInvocationPage struct {
	Items  []MCPInvocation `json:"items" oa:"required"`
	Total  int64           `json:"total"`
	Limit  int             `json:"limit"`
	Offset int             `json:"offset"`
}

// B41 model token/cost budget governance and usage summary DTOs.
type ModelBudgetPolicy struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenantId"`
	KnowledgeBaseID     string    `json:"knowledgeBaseId"`
	KnowledgeBaseName   string    `json:"knowledgeBaseName,omitempty"`
	DailyTokenWarn      int64     `json:"dailyTokenWarn"`
	DailyTokenLimit     int64     `json:"dailyTokenLimit"`
	MonthlyTokenWarn    int64     `json:"monthlyTokenWarn"`
	MonthlyTokenLimit   int64     `json:"monthlyTokenLimit"`
	DailyCostWarnUSD    float64   `json:"dailyCostWarnUsd"`
	DailyCostLimitUSD   float64   `json:"dailyCostLimitUsd"`
	MonthlyCostWarnUSD  float64   `json:"monthlyCostWarnUsd"`
	MonthlyCostLimitUSD float64   `json:"monthlyCostLimitUsd"`
	Enabled             bool      `json:"enabled"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type ModelBudgetPolicyList struct {
	Items []ModelBudgetPolicy `json:"items" oa:"required"`
}

type ModelBudgetPolicyUpsertRequest struct {
	KnowledgeBaseID     string  `json:"knowledge_base_id"`
	DailyTokenWarn      int64   `json:"daily_token_warn"`
	DailyTokenLimit     int64   `json:"daily_token_limit"`
	MonthlyTokenWarn    int64   `json:"monthly_token_warn"`
	MonthlyTokenLimit   int64   `json:"monthly_token_limit"`
	DailyCostWarnUSD    float64 `json:"daily_cost_warn_usd"`
	DailyCostLimitUSD   float64 `json:"daily_cost_limit_usd"`
	MonthlyCostWarnUSD  float64 `json:"monthly_cost_warn_usd"`
	MonthlyCostLimitUSD float64 `json:"monthly_cost_limit_usd"`
	Enabled             *bool   `json:"enabled"`
}

type ModelBudgetAlert struct {
	Scope           string  `json:"scope"`
	KnowledgeBaseID string  `json:"knowledgeBaseId,omitempty"`
	Window          string  `json:"window"`
	Metric          string  `json:"metric"`
	Level           string  `json:"level"`
	Current         float64 `json:"current"`
	Threshold       float64 `json:"threshold"`
}

type ModelUsageTotals struct {
	PromptTokens     int64   `json:"promptTokens"`
	CompletionTokens int64   `json:"completionTokens"`
	TotalTokens      int64   `json:"totalTokens"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd"`
	RequestCount     int64   `json:"requestCount"`
	FallbackCount    int64   `json:"fallbackCount"`
}

type KnowledgeBaseModelUsage struct {
	KnowledgeBaseID   string  `json:"knowledgeBaseId"`
	KnowledgeBaseName string  `json:"knowledgeBaseName"`
	DailyTokens       int64   `json:"dailyTokens"`
	MonthlyTokens     int64   `json:"monthlyTokens"`
	WindowTokens      int64   `json:"windowTokens"`
	DailyCostUSD      float64 `json:"dailyCostUsd"`
	MonthlyCostUSD    float64 `json:"monthlyCostUsd"`
	WindowCostUSD     float64 `json:"windowCostUsd"`
	RequestCount      int64   `json:"requestCount"`
	FallbackCount     int64   `json:"fallbackCount"`
}

type ModelUsageByModel struct {
	Model          string  `json:"model"`
	Provider       string  `json:"provider"`
	Operation      string  `json:"operation"`
	DailyTokens    int64   `json:"dailyTokens"`
	MonthlyTokens  int64   `json:"monthlyTokens"`
	WindowTokens   int64   `json:"windowTokens"`
	DailyCostUSD   float64 `json:"dailyCostUsd"`
	MonthlyCostUSD float64 `json:"monthlyCostUsd"`
	WindowCostUSD  float64 `json:"windowCostUsd"`
	RequestCount   int64   `json:"requestCount"`
	FallbackCount  int64   `json:"fallbackCount"`
}

type ModelBudgetStatus struct {
	Policy         ModelBudgetPolicy  `json:"policy" oa:"required"`
	DailyTokens    int64              `json:"dailyTokens"`
	MonthlyTokens  int64              `json:"monthlyTokens"`
	DailyCostUSD   float64            `json:"dailyCostUsd"`
	MonthlyCostUSD float64            `json:"monthlyCostUsd"`
	Status         string             `json:"status"`
	Alerts         []ModelBudgetAlert `json:"alerts" oa:"required"`
}

type ModelUsageSummaryResponse struct {
	WindowDays      int                       `json:"windowDays"`
	Today           ModelUsageTotals          `json:"today" oa:"required"`
	Month           ModelUsageTotals          `json:"month" oa:"required"`
	Window          ModelUsageTotals          `json:"window" oa:"required"`
	ByKnowledgeBase []KnowledgeBaseModelUsage `json:"byKnowledgeBase" oa:"required"`
	ByModel         []ModelUsageByModel       `json:"byModel" oa:"required"`
	BudgetStatuses  []ModelBudgetStatus       `json:"budgetStatuses" oa:"required"`
}
