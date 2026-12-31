package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
)

// DefaultParserVersion must stay in sync with services/docreader/docreader_pkg/shared.py.
const DefaultParserVersion = "docreader-b42-v1"

type Config struct {
	APIAddr string
	// MetricsAddr enables the dedicated Prometheus listener in the api and worker
	// processes when non-empty. It serves only /metrics and is deliberately not
	// tenant authenticated, so it must bind an internal or loopback address.
	MetricsAddr string
	// WorkerHealthAddr enables an optional HTTP /healthz and /readyz listener in
	// cmd/worker for Kubernetes startup, liveness, and readiness probes (B2).
	// Empty keeps the worker headless without opening a health port.
	WorkerHealthAddr string
	// OTELExporterEndpoint enables OTLP/HTTP trace export when non-empty, for
	// example http://otel-collector:4318. Empty keeps tracing local/no-op.
	OTELExporterEndpoint string
	OTELServiceName      string
	AppEnv               string
	// Profile selects a deployment preset (dev/eval/on-prem/saas). It only
	// supplies defaults for unset variables; an explicit env variable always
	// wins, so adding a profile never changes an existing deployment.
	Profile     string
	LogLevel    string
	DatabaseURL string
	// MaintenanceDatabaseURL points at the BYPASSRLS maintenance role. The API
	// uses it for pre-tenant authentication lookups, and in enforce mode the
	// worker runs its cross-tenant jobs on it. Empty keeps DatabaseURL, which is
	// only safe while RLS policies are permissive.
	MaintenanceDatabaseURL string
	// AdminDatabaseURL is the table-owner role for migrate, seed and embedctl.
	// DDL and bulk maintenance must not depend on the runtime role's grants.
	AdminDatabaseURL string
	// Pool limits bound one process's share of PostgreSQL connections. They are
	// applied after opening the database, not through the DSN.
	DatabaseMaxOpenConns           int
	DatabaseMaxIdleConns           int
	DatabaseConnMaxLifetimeSeconds int
	RedisAddr                      string
	RedisPassword                  string
	RedisSentinelAddrs             []string
	RedisSentinelMaster            string
	RedisSentinelPassword          string
	DocreaderAddr                  string
	// TablehouseURL enables the columnar table copy and query backend. Empty
	// keeps block-only parsing and makes table queries return not_ready.
	TablehouseURL             string
	TablehouseAuthToken       string
	TablehousePrefix          string
	TablehouseQueryTimeoutSec int
	S3Endpoint                string
	// S3PublicEndpoint is the browser-reachable storage host used only to sign
	// upload part URLs. Empty means uploads flow through the API (proxy mode).
	S3PublicEndpoint      string
	S3Region              string
	S3Bucket              string
	S3AccessKey           string
	S3SecretKey           string
	S3UseTLS              bool
	S3ForcePathStyle      bool
	S3UseWorkloadIdentity bool
	MaxFileBytes          int64
	StreamChunkBytes      int64
	ParseTimeoutSeconds   int
	// Embedding chunk budgets guard large tables before they consume provider
	// quota. Warning only by default; a positive hard limit fails the document.
	EmbeddingChunkWarningThreshold int
	EmbeddingMaxChunksPerDocument  int
	UploadPartSizeBytes            int64
	UploadPresignTTLSeconds        int
	UploadSessionTTLSeconds        int
	UploadMaxActivePerTenant       int
	UploadMaxActivePerKB           int
	TaskTimeoutSeconds             int
	// HTTPReadTimeoutSeconds bounds request body reads. Upload parts are the
	// slowest caller; SSE responses are unaffected because the value only
	// applies while reading a request.
	HTTPReadTimeoutSeconds int
	// RequestTimeoutSeconds bounds one API handler's context so a stalled dependency cannot pin a request and its tenant transaction; SSE answers, uploads and file transfers keep their own budgets.
	RequestTimeoutSeconds int
	ParserSandbox         bool
	// ParserVersion identifies the bundled docreader parser. It is read-only
	// configuration in the workbench and must match services/docreader.
	ParserVersion    string
	SupportedFormats []string
	Embedding        EmbeddingConfig
	Chunk            ChunkConfig
	Retrieval        RetrievalConfig
	Chat             ChatConfig
	Answer           AnswerConfig
	Rerank           RerankConfig
	Auth             AuthConfig
	MCP              MCPConfig
	Limits           LimitsConfig
	Connector        ConnectorConfig
	Projection       ProjectionConfig
	Compliance       ComplianceConfig
	Search           SearchConfig
	ExternalParser   ExternalParserConfig
	WebPublicURL     string
	// PublicBaseURL is the externally reachable API base URL (from PUBLIC_BASE_URL
	// or API_PUBLIC_URL) used to build canonical resource Location URLs such as
	// SCIM meta.location instead of trusting raw Host headers.
	PublicBaseURL string
	// TrustedProxies lists the IPs or CIDRs of reverse proxies whose forwarded
	// client-IP headers may be trusted. Empty trusts no proxy: the audit IP is
	// the TCP peer, so a caller cannot choose it with X-Forwarded-For.
	TrustedProxies []string
	// RetrievalConfigFile is the YAML file holding the global retrieval
	// parameter defaults (the first tier of the override chain).
	RetrievalConfigFile         string
	retrievalConfigFileExplicit bool
	// RetrievalFileKeys records which retrieval keys the YAML file stated
	// explicitly. A key that is absent is reported as the schema default instead
	// of a deployment value that merely happens to equal it.
	RetrievalFileKeys map[string]bool
	// ChunkEnvKeys records which CHUNK_* variables were set explicitly, so the
	// workbench can tell an operator default from the safe schema default.
	ChunkEnvKeys map[string]bool
	// RetrievalFileHash is the SHA-256 of the retrieval YAML read at startup.
	// The configuration health check compares it with the file on disk to report
	// a deployment drift that needs a restart.
	RetrievalFileHash string
	// BackupDir points at the directory the backup scripts write to. The
	// configuration health check reports the age of the newest backup; empty
	// means the check is unknown rather than failing.
	BackupDir string
	// BackupMaxAgeHours is the staleness threshold for the newest backup.
	BackupMaxAgeHours int
	// LicenseExpiresAt is an optional RFC3339 date or date-only value. No license
	// issuer exists yet; when unset the health check reports "not configured".
	LicenseExpiresAt string
	// PromptTemplateDir holds the externalized prompt templates. Template wording
	// is configuration, so Go code must not carry prompt literals.
	PromptTemplateDir string
	// ConfigError reports a malformed configuration file discovered at load
	// time. Validate surfaces it so a bad file fails startup instead of being
	// silently replaced by code defaults.
	ConfigError error
	// TenantRLSMode selects how tenantdb marks the PostgreSQL session for
	// row-level security: off skips the app.tenant_id GUC, shadow (default)
	// sets it so triggers can audit writes, and enforce requires strict
	// policies. Enforcement is a deployment decision; the default never blocks.
	TenantRLSMode string
}

func Load() Config {
	cfg := LoadFrom(os.LookupEnv)
	if err := applyRetrievalDefaults(&cfg); err != nil {
		cfg.ConfigError = errors.Join(cfg.ConfigError, err)
	}
	return cfg
}

func LoadFrom(lookup Lookup) Config {
	appEnv := strings.ToLower(strings.TrimSpace(value(lookup, "APP_ENV", "development")))
	profile := strings.ToLower(strings.TrimSpace(value(lookup, "CONFIG_PROFILE", "dev")))
	publicBaseURL := strings.TrimSpace(value(lookup, "PUBLIC_BASE_URL", ""))
	if publicBaseURL == "" {
		if raw, ok := lookup("API_PUBLIC_URL"); ok && strings.TrimSpace(raw) != "" {
			publicBaseURL = strings.TrimSpace(raw)
		}
	}
	apiPublicURL := value(lookup, "API_PUBLIC_URL", "http://localhost:8082")
	signingKeys := splitValue(lookup, "JWT_SIGNING_KEYS", nil)
	signingKeysExplicit := len(signingKeys) > 0
	if len(signingKeys) == 0 {
		signingKeys = []string{"dev:" + value(lookup, "JWT_SIGNING_KEY", "local-development-signing-key-change-me")}
	}
	activeKeyID := value(lookup, "JWT_ACTIVE_KID", "")
	if activeKeyID == "" {
		if firstKid, _, ok := strings.Cut(signingKeys[0], ":"); ok {
			activeKeyID = firstKid
		}
	}
	reader := &envReader{lookup: lookup}
	retrievalConfigFileRaw, retrievalConfigFileSet := lookup("RETRIEVAL_CONFIG_FILE")
	retrievalConfigFileExplicit := retrievalConfigFileSet && strings.TrimSpace(retrievalConfigFileRaw) != ""
	rawS3WI, explicitS3WI := lookup("S3_USE_WORKLOAD_IDENTITY")
	s3UseWorkloadIdentity := reader.boolean("S3_USE_WORKLOAD_IDENTITY", false)
	explicitS3Access := strings.TrimSpace(value(lookup, "S3_ACCESS_KEY", value(lookup, "MINIO_ROOT_USER", "")))
	explicitS3Secret := strings.TrimSpace(value(lookup, "S3_SECRET_KEY", value(lookup, "MINIO_ROOT_PASSWORD", "")))
	hasAWSStaticEnv := strings.TrimSpace(value(lookup, "AWS_ACCESS_KEY_ID", "")) != "" &&
		strings.TrimSpace(value(lookup, "AWS_SECRET_ACCESS_KEY", "")) != ""
	if (!explicitS3WI || strings.TrimSpace(rawS3WI) == "") && !s3UseWorkloadIdentity && explicitS3Access == "" && explicitS3Secret == "" &&
		(strings.TrimSpace(value(lookup, "AWS_WEB_IDENTITY_TOKEN_FILE", "")) != "" ||
			strings.TrimSpace(value(lookup, "AWS_ROLE_ARN", "")) != "" ||
			strings.TrimSpace(value(lookup, "AWS_CONTAINER_CREDENTIALS_FULL_URI", "")) != "" ||
			strings.TrimSpace(value(lookup, "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")) != "" ||
			hasAWSStaticEnv) {
		s3UseWorkloadIdentity = true
	}
	s3AccessKey := explicitS3Access
	s3SecretKey := explicitS3Secret
	if !s3UseWorkloadIdentity && explicitS3Access == "" && explicitS3Secret == "" {
		s3AccessKey = "rag-local"
		s3SecretKey = "change-me-local-only"
	}

	cfg := Config{
		APIAddr:              value(lookup, "API_ADDR", ":8080"),
		MetricsAddr:          value(lookup, "METRICS_ADDR", ""),
		WorkerHealthAddr:     value(lookup, "WORKER_HEALTH_ADDR", ""),
		OTELExporterEndpoint: value(lookup, "OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		OTELServiceName:      value(lookup, "OTEL_SERVICE_NAME", "rag-platform"),
		AppEnv:               appEnv,
		Profile:              profile,
		WebPublicURL:         value(lookup, "WEB_PUBLIC_URL", "http://localhost:5173"),
		PublicBaseURL:        strings.TrimRight(publicBaseURL, "/"),
		TrustedProxies:       listValue(lookup, "HTTP_TRUSTED_PROXIES", nil),
		Auth: AuthConfig{
			SessionTTLSeconds:          int(reader.positive("AUTH_SESSION_TTL_SECONDS", 43200)),
			JWTIssuer:                  value(lookup, "JWT_ISSUER", "rag-platform"),
			JWTAudience:                value(lookup, "JWT_AUDIENCE", "rag-platform-api"),
			SigningKeys:                signingKeys,
			SigningKeysExplicit:        signingKeysExplicit,
			ActiveKeyID:                activeKeyID,
			CookieName:                 value(lookup, "AUTH_COOKIE_NAME", "rag_session"),
			CookieSecure:               reader.boolean("AUTH_COOKIE_SECURE", profileBoolDefault(profile, "AUTH_COOKIE_SECURE", appEnv == "production")),
			DevAuthEnabled:             reader.boolean("DEV_AUTH_ENABLED", profileBoolDefault(profile, "DEV_AUTH_ENABLED", appEnv != "production")),
			APIKeyPepper:               value(lookup, "API_KEY_PEPPER", "local-api-key-pepper-change-me"),
			MFARecoveryPepper:          strings.TrimSpace(value(lookup, "MFA_RECOVERY_PEPPER", "")),
			MFARecoveryPreviousPeppers: splitValue(lookup, "MFA_RECOVERY_PREVIOUS_PEPPERS", nil),
			MFA: MFAConfig{
				Issuer:              strings.TrimSpace(value(lookup, "AUTH_MFA_ISSUER", "RAG Platform")),
				ChallengeTTLSeconds: int(reader.positive("AUTH_MFA_CHALLENGE_TTL_SECONDS", 300)),
			},
			OIDC: OIDCConfig{
				Enabled:       reader.boolean("OIDC_ENABLED", false),
				Issuer:        strings.TrimSuffix(value(lookup, "OIDC_ISSUER", ""), "/"),
				ClientID:      value(lookup, "OIDC_CLIENT_ID", ""),
				ClientSecret:  value(lookup, "OIDC_CLIENT_SECRET", ""),
				RedirectURL:   value(lookup, "OIDC_REDIRECT_URL", apiPublicURL+"/api/v1/auth/callback"),
				Scopes:        listValue(lookup, "OIDC_SCOPES", []string{"openid", "email", "profile"}),
				TenantClaim:   value(lookup, "OIDC_TENANT_CLAIM", "tenant_id"),
				EmailClaim:    value(lookup, "OIDC_EMAIL_CLAIM", "email"),
				NameClaim:     value(lookup, "OIDC_NAME_CLAIM", "name"),
				GroupClaims:   listValue(lookup, "OIDC_GROUP_CLAIMS", []string{"groups", "roles", "realm_access.roles"}),
				AutoProvision: reader.boolean("OIDC_AUTO_PROVISION", false),
				DefaultTenant: value(lookup, "OIDC_DEFAULT_TENANT", ""),
				DefaultRole:   strings.TrimSpace(value(lookup, "OIDC_DEFAULT_ROLE", "")),
				GroupRoleMap:  value(lookup, "OIDC_GROUP_ROLE_MAP", ""),
			},
			LDAP: LDAPConfig{
				Enabled:             reader.boolean("LDAP_ENABLED", false),
				URL:                 strings.TrimSpace(value(lookup, "LDAP_URL", "")),
				StartTLS:            reader.boolean("LDAP_START_TLS", false),
				TLSSkipVerify:       reader.boolean("LDAP_TLS_SKIP_VERIFY", false),
				AllowInsecure:       reader.boolean("LDAP_ALLOW_INSECURE", false),
				BindDN:              strings.TrimSpace(value(lookup, "LDAP_BIND_DN", "")),
				BindPassword:        value(lookup, "LDAP_BIND_PASSWORD", ""),
				BaseDN:              strings.TrimSpace(value(lookup, "LDAP_BASE_DN", "")),
				UserFilter:          value(lookup, "LDAP_USER_FILTER", "(uid=%s)"),
				UserIDAttribute:     value(lookup, "LDAP_USER_ID_ATTRIBUTE", "uid"),
				EmailAttribute:      value(lookup, "LDAP_EMAIL_ATTRIBUTE", "mail"),
				NameAttribute:       value(lookup, "LDAP_NAME_ATTRIBUTE", "cn"),
				GroupAttribute:      value(lookup, "LDAP_GROUP_ATTRIBUTE", "memberOf"),
				GroupFilter:         value(lookup, "LDAP_GROUP_FILTER", ""),
				TenantID:            strings.TrimSpace(value(lookup, "LDAP_TENANT_ID", "")),
				AutoProvision:       reader.boolean("LDAP_AUTO_PROVISION", true),
				DefaultRole:         strings.TrimSpace(value(lookup, "LDAP_DEFAULT_ROLE", "")),
				GroupRoleMap:        value(lookup, "LDAP_GROUP_ROLE_MAP", ""),
				SyncUserFilter:      value(lookup, "LDAP_SYNC_USER_FILTER", "(objectClass=person)"),
				SyncIntervalSeconds: int(reader.positive("LDAP_SYNC_INTERVAL_SECONDS", 3600)),
				TimeoutSeconds:      int(reader.positive("LDAP_TIMEOUT_SECONDS", 10)),
			},
			SCIM: SCIMConfig{
				Enabled:      reader.boolean("SCIM_ENABLED", false),
				GroupRoleMap: value(lookup, "SCIM_GROUP_ROLE_MAP", ""),
				DefaultRole:  strings.TrimSpace(value(lookup, "SCIM_DEFAULT_ROLE", "")),
			},
			LocalAdmin: LocalAdminConfig{
				Enabled:            reader.boolean("LOCAL_ADMIN_LOGIN_ENABLED", false),
				MFARequired:        reader.boolean("LOCAL_ADMIN_MFA_REQUIRED", false),
				RateLimitPerMinute: int(reader.positive("LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE", 5)),
				PasswordMinLength:  int(reader.positive("LOCAL_ADMIN_PASSWORD_MIN_LENGTH", 12)),
			},
		},
		MCP: MCPConfig{
			RemoteEnabled:               reader.boolean("MCP_REMOTE_ENABLED", true),
			RemoteStateless:             reader.boolean("MCP_REMOTE_STATELESS", false),
			RemoteSessionTimeoutSeconds: int(reader.positive("MCP_REMOTE_SESSION_TIMEOUT_SECONDS", 1800)),
			RemoteMaxSessions:           int(reader.positive("MCP_REMOTE_MAX_SESSIONS", 256)),
			RemoteMaxSessionsPerTenant:  int(reader.positive("MCP_REMOTE_MAX_SESSIONS_PER_TENANT", 32)),
			RemoteToolTimeoutSeconds:    int(reader.positive("MCP_REMOTE_TOOL_TIMEOUT_SECONDS", 180)),
			WriteToolsEnabled:           reader.boolean("MCP_WRITE_TOOLS_ENABLED", false),
			WriteMaxUploadBytes:         reader.positive("MCP_WRITE_MAX_UPLOAD_KB", 512) * 1024,
		},
		Limits: LimitsConfig{
			// Zero disables the in-process limiter, so this is non-negative
			// rather than positive.
			RateLimitPerMinute:           int(reader.nonNegative("RATE_LIMIT_PER_MINUTE", 600)),
			RateLimitBackend:             strings.ToLower(strings.TrimSpace(value(lookup, "RATE_LIMIT_BACKEND", "memory"))),
			TenantMaxDocuments:           int(reader.nonNegative("TENANT_MAX_DOCUMENTS", 0)),
			TenantMaxStorageBytes:        reader.nonNegative("TENANT_MAX_STORAGE_MB", 0) * 1024 * 1024,
			TenantChatRequestsPerDay:     int(reader.nonNegative("TENANT_CHAT_REQUESTS_PER_DAY", 0)),
			TenantModelRequestsPerMinute: int(reader.nonNegative("TENANT_MODEL_REQUESTS_PER_MINUTE", 0)),
			DocumentRetentionDays:        int(reader.positive("DOCUMENT_RETENTION_DAYS", 30)),
			AuditRetentionDays:           int(reader.nonNegative("AUDIT_RETENTION_DAYS", 180)),
			StreamEventRetentionDays:     int(reader.nonNegative("STREAM_EVENT_RETENTION_DAYS", 7)),
			TaskHistoryRetentionDays:     int(reader.nonNegative("TASK_HISTORY_RETENTION_DAYS", 90)),
			UploadSessionRetentionDays:   int(reader.nonNegative("UPLOAD_SESSION_RETENTION_DAYS", 30)),
			EDiscoveryDownloadTTLSeconds: int(reader.positive("EDISCOVERY_DOWNLOAD_TTL_SECONDS", 300)),
			EDiscoveryExportTTLHours:     int(reader.positive("EDISCOVERY_EXPORT_TTL_HOURS", 24)),
			OutboxMaxAttempts:            int(reader.positive("OUTBOX_MAX_ATTEMPTS", 10)),
			OutboxBatchSize:              int(reader.positive("OUTBOX_BATCH_SIZE", 64)),
			ReconcileIntervalSeconds:     int(reader.positive("RECONCILE_INTERVAL_SECONDS", 60)),
			WorkerConcurrency:            int(reader.positive("WORKER_CONCURRENCY", 4)),
			ShutdownTimeoutSeconds:       int(reader.positive("SHUTDOWN_TIMEOUT_SECONDS", 10)),
		},
		Projection: ProjectionConfig{
			IncrementalEnabled: reader.boolean("PROJECTION_INCREMENTAL_ENABLED", true),
			// A unit is a handful of model calls, so its timeout is independent of
			// the ingestion stage budget. 600s covers four calls even at the 60s
			// per-call ceiling.
			UnitTimeoutSec: int(reader.positive("PROJECTION_UNIT_TIMEOUT_SECONDS", 600)),
			UnitChunks:     int(reader.positive("PROJECTION_UNIT_MAX_CHUNKS", 32)),
			// Relation extraction groups chunks by rune budget as well as the
			// 8-chunk cap; 1500 runes keeps one call well inside a 60s gateway.
			RelationCharsPerCall: int(reader.positive("PROJECTION_RELATION_CHARS_PER_CALL", 1500)),
			BatchQuietSeconds:    int(reader.nonNegative("PROJECTION_BATCH_QUIET_SECONDS", 60)),
			BatchMaxWaitSeconds:  int(reader.positive("PROJECTION_BATCH_MAX_WAIT_SECONDS", 1800)),
		},
		Connector: ConnectorConfig{
			EncryptionKey:        value(lookup, "CONNECTOR_ENCRYPTION_KEY", ""),
			EncryptionKeys:       value(lookup, "CONNECTOR_ENCRYPTION_KEYS", ""),
			ActiveKeyID:          value(lookup, "CONNECTOR_ENCRYPTION_ACTIVE_KID", ""),
			AllowPrivateNetworks: reader.boolean("CONNECTOR_ALLOW_PRIVATE_NETWORKS", false),
			RequestTimeoutSec:    int(reader.positive("CONNECTOR_REQUEST_TIMEOUT_SECONDS", 30)),
			MaxManifestBytes:     reader.positive("CONNECTOR_MAX_MANIFEST_BYTES", 2*1024*1024),
			DefaultRatePerSecond: reader.rate("CONNECTOR_REQUESTS_PER_SECOND", 2),
			PluginDir:            strings.TrimSpace(value(lookup, "CONNECTOR_PLUGIN_DIR", "")),
			PluginsJSON:          strings.TrimSpace(value(lookup, "CONNECTOR_PLUGINS_JSON", "")),
		},
		LogLevel:      value(lookup, "APP_LOG_LEVEL", "info"),
		TenantRLSMode: value(lookup, "TENANT_RLS_MODE", profileStringDefault(profile, "TENANT_RLS_MODE", "shadow")),
		DatabaseURL:   value(lookup, "DATABASE_URL", ""),
		// The role-split URLs have no default: an unset value means the process
		// keeps running on DATABASE_URL, which only enforce mode rejects.
		MaintenanceDatabaseURL: value(lookup, "MAINTENANCE_DATABASE_URL", ""),
		AdminDatabaseURL:       value(lookup, "ADMIN_DATABASE_URL", ""),
		// Pool limits keep one replica from exhausting PostgreSQL connections.
		DatabaseMaxOpenConns:           int(reader.positive("DATABASE_MAX_OPEN_CONNS", 20)),
		DatabaseMaxIdleConns:           int(reader.nonNegative("DATABASE_MAX_IDLE_CONNS", 10)),
		DatabaseConnMaxLifetimeSeconds: int(reader.positive("DATABASE_CONN_MAX_LIFETIME_SECONDS", 1800)),
		RedisAddr:                      value(lookup, "REDIS_ADDR", "redis:6379"),
		RedisPassword:                  value(lookup, "REDIS_PASSWORD", ""),
		RedisSentinelAddrs:             splitValue(lookup, "REDIS_SENTINEL_ADDRS", nil),
		RedisSentinelMaster:            strings.TrimSpace(value(lookup, "REDIS_SENTINEL_MASTER", "")),
		RedisSentinelPassword:          value(lookup, "REDIS_SENTINEL_PASSWORD", ""),
		DocreaderAddr:                  value(lookup, "DOCREADER_GRPC_ADDR", "docreader:50051"),
		TablehouseURL:                  strings.TrimSpace(value(lookup, "TABLEHOUSE_URL", "")),
		TablehouseAuthToken:            strings.TrimSpace(value(lookup, "TABLEHOUSE_AUTH_TOKEN", "")),
		TablehousePrefix:               value(lookup, "TABLEHOUSE_S3_PREFIX", "tablehouse"),
		TablehouseQueryTimeoutSec:      int(reader.positive("TABLEHOUSE_QUERY_TIMEOUT_SECONDS", 10)),
		S3Endpoint:                     value(lookup, "S3_ENDPOINT", "minio:9000"),
		S3PublicEndpoint:               strings.TrimSpace(value(lookup, "S3_PUBLIC_ENDPOINT", "")),
		S3Region:                       value(lookup, "S3_REGION", "us-east-1"),
		S3Bucket:                       value(lookup, "S3_BUCKET", "rag-platform-local"),
		S3AccessKey:                    s3AccessKey,
		S3SecretKey:                    s3SecretKey,
		S3UseTLS:                       reader.boolean("S3_USE_TLS", false),
		S3ForcePathStyle:               reader.boolean("S3_FORCE_PATH_STYLE", false),
		S3UseWorkloadIdentity:          s3UseWorkloadIdentity,
		MaxFileBytes:                   reader.positive("DOCREADER_MAX_FILE_MB", 150) * 1024 * 1024,
		StreamChunkBytes:               reader.positive("DOCREADER_STREAM_CHUNK_KB", 2048) * 1024,
		ParseTimeoutSeconds:            int(reader.positive("DOCREADER_PARSE_TIMEOUT_SECONDS", 300)),
		EmbeddingChunkWarningThreshold: int(reader.nonNegative("EMBEDDING_CHUNK_WARNING_THRESHOLD", 5000)),
		EmbeddingMaxChunksPerDocument:  int(reader.nonNegative("EMBEDDING_MAX_CHUNKS_PER_DOCUMENT", 0)),
		UploadPartSizeBytes:            reader.positive("UPLOAD_PART_SIZE_MB", 16) * 1024 * 1024,
		UploadPresignTTLSeconds:        int(reader.positive("UPLOAD_PRESIGN_TTL_SECONDS", 3600)),
		UploadSessionTTLSeconds:        int(reader.positive("UPLOAD_SESSION_TTL_SECONDS", 86400)),
		UploadMaxActivePerTenant:       int(reader.positive("UPLOAD_MAX_ACTIVE_PER_TENANT", 20)),
		UploadMaxActivePerKB:           int(reader.positive("UPLOAD_MAX_ACTIVE_PER_KB", 10)),
		HTTPReadTimeoutSeconds:         int(reader.positive("HTTP_READ_TIMEOUT_SECONDS", 900)),
		TaskTimeoutSeconds:             int(reader.positive("DOCREADER_TASK_TIMEOUT_SECONDS", 120)),
		RequestTimeoutSeconds:          int(reader.positive("HTTP_REQUEST_TIMEOUT_SECONDS", 60)),
		ParserSandbox:                  reader.boolean("PARSER_SANDBOX_ENABLED", true),
		ParserVersion:                  value(lookup, "PARSER_VERSION", DefaultParserVersion),
		SupportedFormats:               formats.Names(),
		RetrievalConfigFile:            value(lookup, "RETRIEVAL_CONFIG_FILE", "config/config.yaml"),
		retrievalConfigFileExplicit:    retrievalConfigFileExplicit,
		BackupDir:                      value(lookup, "BACKUP_DIR", ""),
		BackupMaxAgeHours:              int(reader.positive("BACKUP_MAX_AGE_HOURS", 24)),
		LicenseExpiresAt:               strings.TrimSpace(value(lookup, "LICENSE_EXPIRES_AT", "")),
		PromptTemplateDir:              value(lookup, "PROMPT_TEMPLATE_DIR", "config/prompt_templates"),
		Retrieval:                      defaultRetrievalConfig(),
		Chat: ChatConfig{
			Source:                 strings.ToLower(value(lookup, "CHAT_SOURCE", profileStringDefault(profile, "CHAT_SOURCE", "local"))),
			BaseURL:                value(lookup, "CHAT_BASE_URL", value(lookup, "LLM_BASE_URL", "")),
			APIKey:                 value(lookup, "CHAT_API_KEY", value(lookup, "LLM_API_KEY", "")),
			Model:                  value(lookup, "LLM_CHAT_MODEL", "local-extractive"),
			TimeoutSec:             int(reader.positive("CHAT_TIMEOUT_SECONDS", reader.positive("LLM_REQUEST_TIMEOUT_SECONDS", 60))),
			MaxTokens:              int(reader.positive("CHAT_MAX_TOKENS", 1024)),
			HealthURL:              value(lookup, "CHAT_HEALTH_URL", ""),
			Models:                 listValue(lookup, "CHAT_MODELS", nil),
			HistoryTurns:           int(reader.nonNegative("CHAT_HISTORY_TURNS", 3)),
			HistoryTokenLimit:      int(reader.nonNegative("CHAT_HISTORY_TOKEN_LIMIT", 1200)),
			QueryRewriteEnabled:    reader.boolean("CHAT_QUERY_REWRITE_ENABLED", true),
			QueryRewriteTimeoutSec: int(reader.positive("CHAT_QUERY_REWRITE_TIMEOUT_SECONDS", 8)),
			ToolsEnabled:           reader.boolean("CHAT_TOOLS_ENABLED", true),
			ToolMaxRounds:          int(reader.positive("CHAT_TOOL_MAX_ROUNDS", 3)),
			ToolMaxCalls:           int(reader.positive("CHAT_TOOL_MAX_CALLS", 8)),
			ToolTimeoutSec:         int(reader.positive("CHAT_TOOL_TIMEOUT_SECONDS", 20)),
			OCRVisionModel:         strings.TrimSpace(value(lookup, "OCR_VISION_MODEL", "")),
			OCROfflineMode:         strings.ToLower(strings.TrimSpace(value(lookup, "OCR_OFFLINE_MODE", "off"))),
			OCROfflineEngine:       strings.ToLower(strings.TrimSpace(value(lookup, "OCR_OFFLINE_ENGINE", "auto"))),
			OCROfflineLanguages:    strings.TrimSpace(value(lookup, "OCR_OFFLINE_LANGUAGES", "chi_sim+eng")),
			OCRPageTimeoutSec:      int(reader.nonNegative("OCR_PAGE_TIMEOUT_SECONDS", 30)),
			OCRDocumentTimeoutSec:  int(reader.nonNegative("OCR_DOCUMENT_TIMEOUT_SECONDS", 0)),
		},
		Answer: AnswerConfig{
			AsyncEnabled:   reader.boolean("ANSWER_ASYNC_ENABLED", profileBoolDefault(profile, "ANSWER_ASYNC_ENABLED", true)),
			TailTimeoutSec: int(reader.positive("ANSWER_TAIL_TIMEOUT_SECONDS", 180)),
			PollIntervalMS: int(reader.positive("ANSWER_ASYNC_POLL_INTERVAL_MS", 250)),
			LeaseSeconds:   int(reader.positive("ANSWER_ASYNC_LEASE_SECONDS", 300)),
		},
		Rerank: RerankConfig{
			Source:     strings.ToLower(value(lookup, "RERANK_SOURCE", "none")),
			BaseURL:    value(lookup, "RERANK_BASE_URL", value(lookup, "LLM_BASE_URL", "")),
			APIKey:     value(lookup, "RERANK_API_KEY", value(lookup, "LLM_API_KEY", "")),
			Model:      value(lookup, "LLM_RERANK_MODEL", ""),
			Protocol:   strings.ToLower(strings.TrimSpace(value(lookup, "RERANK_PROTOCOL", ""))),
			TimeoutSec: int(reader.positive("RERANK_TIMEOUT_SECONDS", reader.positive("LLM_REQUEST_TIMEOUT_SECONDS", 60))),
			HealthURL:  value(lookup, "RERANK_HEALTH_URL", ""),
			Models:     listValue(lookup, "RERANK_MODELS", nil),
		},
		Embedding: EmbeddingConfig{
			Source:           strings.ToLower(value(lookup, "EMBEDDING_SOURCE", profileStringDefault(profile, "EMBEDDING_SOURCE", "local"))),
			BaseURL:          value(lookup, "EMBEDDING_BASE_URL", value(lookup, "LLM_BASE_URL", "")),
			APIKey:           value(lookup, "EMBEDDING_API_KEY", value(lookup, "LLM_API_KEY", "")),
			Model:            value(lookup, "LLM_EMBEDDING_MODEL", "local-deterministic"),
			Dimension:        int(reader.positive("EMBEDDING_DIMENSION", 3)),
			BatchSize:        int(reader.positive("EMBEDDING_BATCH_SIZE", 32)),
			TimeoutSec:       int(reader.positive("EMBEDDING_TIMEOUT_SECONDS", 60)),
			BatchMaxTokens:   int(reader.nonNegative("EMBEDDING_BATCH_MAX_TOKENS", 0)),
			TPMBudget:        int64(reader.nonNegative("EMBEDDING_TPM_BUDGET", 0)),
			RetryAfterMaxSec: int(reader.nonNegative("EMBEDDING_RETRY_AFTER_MAX_SECONDS", 60)),
			StageTimeoutSec:  int(reader.nonNegative("EMBEDDING_STAGE_TIMEOUT_SECONDS", 1800)),
			CharsPerToken:    int(reader.positive("EMBEDDING_CHARS_PER_TOKEN", 2)),
			HealthURL:        value(lookup, "EMBEDDING_HEALTH_URL", ""),

			IndexLockTimeoutSec:      int(reader.nonNegative("EMBED_INDEX_LOCK_TIMEOUT_SECONDS", 10)),
			IndexStatementTimeoutSec: int(reader.nonNegative("EMBED_INDEX_STATEMENT_TIMEOUT_SECONDS", 0)),
		},
		Chunk: ChunkConfig{
			Strategy: strings.ToLower(strings.TrimSpace(value(lookup, "CHUNK_STRATEGY", configschema.StringDefault("strategy")))),
			Size:     int(reader.nonNegative("CHUNK_SIZE", int64(configschema.IntDefault("size")))),
			Overlap:  int(reader.nonNegative("CHUNK_OVERLAP", int64(configschema.IntDefault("overlap")))),
			Markers:  listValue(lookup, "CHUNK_SPLIT_MARKERS", configschema.StringsDefault("split_markers")),
			MinSize:  int(reader.nonNegative("CHUNK_MIN_SIZE", int64(configschema.IntDefault("min_size")))),
		},
		Search: SearchConfig{
			Backend:               strings.ToLower(strings.TrimSpace(value(lookup, "SEARCH_BACKEND", DefaultSearchBackend))),
			OpenSearchEndpoints:   splitValue(lookup, "OPENSEARCH_ENDPOINTS", nil),
			OpenSearchIndexPrefix: strings.TrimSpace(value(lookup, "OPENSEARCH_INDEX_PREFIX", DefaultOpenSearchIndexPrefix)),
			OpenSearchUsername:    strings.TrimSpace(value(lookup, "OPENSEARCH_USERNAME", "")),
			OpenSearchPassword:    value(lookup, "OPENSEARCH_PASSWORD", ""),
			OpenSearchAPIKey:      strings.TrimSpace(value(lookup, "OPENSEARCH_API_KEY", "")),
			OpenSearchTimeoutSec:  int(reader.positive("OPENSEARCH_TIMEOUT_SECONDS", DefaultOpenSearchTimeoutSec)),
		},
		ExternalParser: ExternalParserConfig{
			Provider:        strings.ToLower(strings.TrimSpace(value(lookup, "EXTERNAL_PARSER_PROVIDER", DefaultExternalParserProvider))),
			Endpoint:        strings.TrimSpace(value(lookup, "EXTERNAL_PARSER_ENDPOINT", "")),
			APIKey:          strings.TrimSpace(value(lookup, "EXTERNAL_PARSER_API_KEY", "")),
			AuthHeader:      strings.TrimSpace(value(lookup, "EXTERNAL_PARSER_AUTH_HEADER", "")),
			Extensions:      splitValue(lookup, "EXTERNAL_PARSER_EXTENSIONS", DefaultExternalParserExtensions()),
			TimeoutSec:      int(reader.positive("EXTERNAL_PARSER_TIMEOUT_SECONDS", DefaultExternalParserTimeoutSec)),
			MaxResponseMB:   reader.positive("EXTERNAL_PARSER_MAX_RESPONSE_MB", DefaultExternalParserMaxResponseMB),
			FallbackToLocal: reader.boolean("EXTERNAL_PARSER_FALLBACK_TO_LOCAL", true),
		},
		Compliance: func() ComplianceConfig {
			cryptoProfile := strings.ToLower(strings.TrimSpace(value(lookup, "CRYPTO_PROFILE", "standard")))
			defaultSSEMode := "none"
			if cryptoProfile == "sm" {
				defaultSSEMode = "sm4"
			}
			return ComplianceConfig{
				CryptoProfile:                cryptoProfile,
				CryptoSM2PrivateKey:          strings.TrimSpace(value(lookup, "CRYPTO_SM2_PRIVATE_KEY", "")),
				CryptoSM2PublicKey:           strings.TrimSpace(value(lookup, "CRYPTO_SM2_PUBLIC_KEY", "")),
				CryptoSM2KeyID:               strings.TrimSpace(value(lookup, "CRYPTO_SM2_KEY_ID", "sm2-v1")),
				CryptoSM2VerifyKeys:          strings.TrimSpace(value(lookup, "CRYPTO_SM2_VERIFY_KEYS", "")),
				CryptoSM2PreviousKeys:        strings.TrimSpace(value(lookup, "CRYPTO_SM2_PREVIOUS_KEYS", "")),
				KMSProvider:                  strings.ToLower(strings.TrimSpace(value(lookup, "KMS_PROVIDER", "local"))),
				KMSVaultAddr:                 strings.TrimSpace(value(lookup, "KMS_VAULT_ADDR", "")),
				KMSVaultToken:                strings.TrimSpace(value(lookup, "KMS_VAULT_TOKEN", "")),
				KMSVaultMount:                strings.TrimSpace(value(lookup, "KMS_VAULT_MOUNT", "transit")),
				KMSVaultKey:                  strings.TrimSpace(value(lookup, "KMS_VAULT_KEY", "")),
				KMSVaultDerived:              reader.boolean("KMS_VAULT_DERIVED", false),
				KMSVaultAllowedKeys:          splitValue(lookup, "KMS_VAULT_ALLOWED_KEYS", nil),
				KMSHTTPEndpoint:              strings.TrimSpace(value(lookup, "KMS_HTTP_ENDPOINT", "")),
				KMSHTTPToken:                 strings.TrimSpace(value(lookup, "KMS_HTTP_TOKEN", "")),
				KMSHTTPAllowedKeys:           splitValue(lookup, "KMS_HTTP_ALLOWED_KEYS", nil),
				KMSKeyID:                     strings.TrimSpace(value(lookup, "KMS_KEY_ID", "")),
				KMSTimeoutSec:                int(reader.positive("KMS_TIMEOUT_SECONDS", 5)),
				KMSDEKCacheSec:               int(reader.nonNegative("KMS_DEK_CACHE_TTL_SECONDS", 60)),
				S3SSEMode:                    strings.ToLower(strings.TrimSpace(value(lookup, "S3_SSE_MODE", defaultSSEMode))),
				S3SSEKMSKeyID:                strings.TrimSpace(value(lookup, "S3_SSE_KMS_KEY_ID", "")),
				AuditHMACKey:                 strings.TrimSpace(value(lookup, "AUDIT_HMAC_KEY", "")),
				AuditHMACKID:                 strings.TrimSpace(value(lookup, "AUDIT_HMAC_KID", "hmac-v1")),
				AuditHMACVerifyKeys:          strings.TrimSpace(value(lookup, "AUDIT_HMAC_VERIFY_KEYS", "")),
				AuditChainAllowUnkeyedLegacy: reader.boolean("AUDIT_CHAIN_ALLOW_UNKEYED_LEGACY", false),
				ModelEgressMode:              strings.ToLower(strings.TrimSpace(value(lookup, "MODEL_EGRESS_MODE", "off"))),
				ModelEgressAllowlist:         listValue(lookup, "MODEL_EGRESS_ALLOWLIST", nil),
				ModelEgressDenyPrivateIPs:    reader.boolean("MODEL_EGRESS_DENY_PRIVATE_IPS", false),
				ModelEgressRequireHTTPS:      reader.boolean("MODEL_EGRESS_REQUIRE_HTTPS", false),
			}
		}(),
	}
	for env, key := range map[string]string{
		"CHUNK_STRATEGY":      "strategy",
		"CHUNK_SIZE":          "size",
		"CHUNK_OVERLAP":       "overlap",
		"CHUNK_SPLIT_MARKERS": "split_markers",
		"CHUNK_MIN_SIZE":      "min_size",
	} {
		if _, ok := lookup(env); ok {
			if cfg.ChunkEnvKeys == nil {
				cfg.ChunkEnvKeys = map[string]bool{}
			}
			cfg.ChunkEnvKeys[key] = true
		}
	}
	cfg.ConfigError = reader.err
	return cfg
}

func (c Config) Validate(component string) error {
	if err := c.validateCoreFields(component); err != nil {
		return err
	}
	if err := c.validateComponentRequired(component); err != nil {
		return err
	}
	if err := c.validateRedis(component); err != nil {
		return err
	}
	if c.ConfigError != nil {
		return c.ConfigError
	}
	if err := c.validateProductionCredentials(component); err != nil {
		return err
	}
	if err := c.validateTenantRLS(component); err != nil {
		return err
	}
	if err := c.validateDatabasePool(); err != nil {
		return err
	}
	if err := c.validateMetricsAddr(component); err != nil {
		return err
	}
	if err := c.validateWorkerHealthAddr(component); err != nil {
		return err
	}
	return c.validateComponentSubsystems(component)
}

func (c Config) validateCoreFields(component string) error {
	switch c.Profile {
	case "dev", "eval", "on-prem", "saas":
	default:
		return fmt.Errorf("CONFIG_PROFILE must be one of dev, eval, on-prem, saas, got %q", c.Profile)
	}
	switch c.AppEnv {
	case "development", "test", "production":
	default:
		return fmt.Errorf("APP_ENV must be one of development, test, production, got %q", c.AppEnv)
	}
	if endpoint := strings.TrimSpace(c.OTELExporterEndpoint); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT must be a valid URL")
		}
	}
	if c.UploadPartSizeBytes < 5*1024*1024 {
		return fmt.Errorf("UPLOAD_PART_SIZE_MB must be at least 5")
	}
	if endpoint := strings.TrimSpace(c.S3PublicEndpoint); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("S3_PUBLIC_ENDPOINT must be an absolute http(s) URL")
		}
	}
	if (component == "api" || component == "worker") && strings.TrimSpace(c.OTELServiceName) == "" {
		return fmt.Errorf("OTEL_SERVICE_NAME must not be empty")
	}
	return nil
}

func (c Config) validateComponentRequired(component string) error {
	var required map[string]string
	switch component {
	case "api":
		required = map[string]string{
			"API_ADDR": c.APIAddr, "DATABASE_URL": c.DatabaseURL, "DOCREADER_GRPC_ADDR": c.DocreaderAddr,
			"S3_ENDPOINT": c.S3Endpoint, "S3_BUCKET": c.S3Bucket,
		}
		if !c.S3UseWorkloadIdentity {
			required["S3_ACCESS_KEY"] = c.S3AccessKey
			required["S3_SECRET_KEY"] = c.S3SecretKey
		}
	case "worker":
		required = map[string]string{
			"DATABASE_URL": c.DatabaseURL, "DOCREADER_GRPC_ADDR": c.DocreaderAddr,
			"S3_ENDPOINT": c.S3Endpoint, "S3_BUCKET": c.S3Bucket,
		}
		if !c.S3UseWorkloadIdentity {
			required["S3_ACCESS_KEY"] = c.S3AccessKey
			required["S3_SECRET_KEY"] = c.S3SecretKey
		}
	case "migrate", "seed", "embedctl", "adminctl":
		required = map[string]string{"DATABASE_URL": c.DatabaseURL}
	default:
		return fmt.Errorf("unknown configuration component %q", component)
	}
	for key, current := range required {
		if strings.TrimSpace(current) == "" {
			return fmt.Errorf("missing required configuration %s for %s", key, component)
		}
	}
	return nil
}

func (c Config) validateProductionCredentials(component string) error {
	if c.AppEnv != "production" {
		return nil
	}
	if component == "api" || component == "worker" {
		if (!c.S3UseWorkloadIdentity || strings.TrimSpace(c.S3AccessKey) != "") && isRepositoryDefaultSecret(c.S3AccessKey) {
			return fmt.Errorf("S3_ACCESS_KEY must not use a repository default value in production")
		}
		if (!c.S3UseWorkloadIdentity || strings.TrimSpace(c.S3SecretKey) != "") && isRepositoryDefaultSecret(c.S3SecretKey) {
			return fmt.Errorf("S3_SECRET_KEY must not use a repository default value in production")
		}
		if strings.TrimSpace(c.Connector.EncryptionKey) != "" && isRepositoryDefaultSecret(c.Connector.EncryptionKey) {
			return fmt.Errorf("CONNECTOR_ENCRYPTION_KEY must not use a repository default value in production")
		}
		if err := validateProductionConnectorKeyring(c.Connector.EncryptionKeys); err != nil {
			return err
		}
		if strings.TrimSpace(c.TablehouseAuthToken) != "" && isRepositoryDefaultSecret(c.TablehouseAuthToken) {
			return fmt.Errorf("TABLEHOUSE_AUTH_TOKEN must not use a repository default value in production")
		}
	}
	for _, candidate := range []struct {
		name string
		raw  string
	}{
		{"DATABASE_URL", c.DatabaseURL},
		{"MAINTENANCE_DATABASE_URL", c.MaintenanceDatabaseURL},
		{"ADMIN_DATABASE_URL", c.AdminDatabaseURL},
	} {
		if strings.TrimSpace(candidate.raw) == "" {
			continue
		}
		password, err := databaseURLPassword(candidate.raw)
		if err != nil {
			return fmt.Errorf("%s: %w", candidate.name, err)
		}
		if isRepositoryDefaultSecret(password) {
			return fmt.Errorf("%s must not use the repository default database password in production", candidate.name)
		}
	}
	return nil
}

func (c Config) validateTenantRLS(component string) error {
	if c.AppEnv == "production" && !strings.EqualFold(strings.TrimSpace(c.TenantRLSMode), "enforce") {
		return fmt.Errorf("TENANT_RLS_MODE must be enforce in production")
	}
	mode := strings.ToLower(strings.TrimSpace(c.TenantRLSMode))
	switch mode {
	case "off", "shadow", "enforce":
	default:
		return fmt.Errorf("TENANT_RLS_MODE must be one of off, shadow, enforce")
	}
	if mode != "enforce" {
		return nil
	}
	switch component {
	case "api", "worker":
		if strings.TrimSpace(c.MaintenanceDatabaseURL) == "" {
			return fmt.Errorf("MAINTENANCE_DATABASE_URL is required for %s when TENANT_RLS_MODE=enforce", component)
		}
		role, err := databaseURLRole(c.DatabaseURL)
		if err != nil {
			return err
		}
		if role != "rag_app" {
			return fmt.Errorf("DATABASE_URL must use the rag_app role when TENANT_RLS_MODE=enforce, got %q", role)
		}
		maintenanceRole, err := databaseURLRole(c.MaintenanceDatabaseURL)
		if err != nil {
			return fmt.Errorf("MAINTENANCE_DATABASE_URL: %w", err)
		}
		if maintenanceRole == role {
			return fmt.Errorf("MAINTENANCE_DATABASE_URL must use a different role than DATABASE_URL when TENANT_RLS_MODE=enforce")
		}
	case "migrate", "seed", "embedctl", "adminctl":
		if strings.TrimSpace(c.AdminDatabaseURL) == "" {
			return fmt.Errorf("ADMIN_DATABASE_URL is required for %s when TENANT_RLS_MODE=enforce", component)
		}
		if _, err := databaseURLRole(c.AdminDatabaseURL); err != nil {
			return fmt.Errorf("ADMIN_DATABASE_URL: %w", err)
		}
	}
	return nil
}

func (c Config) validateDatabasePool() error {
	// Pool limits apply to every process that opens the database, so validate
	// them before the component split.
	if c.DatabaseMaxOpenConns <= 0 {
		return fmt.Errorf("DATABASE_MAX_OPEN_CONNS must be positive")
	}
	if c.DatabaseMaxIdleConns < 0 || c.DatabaseMaxIdleConns > c.DatabaseMaxOpenConns {
		return fmt.Errorf("DATABASE_MAX_IDLE_CONNS must be between 0 and DATABASE_MAX_OPEN_CONNS")
	}
	if c.DatabaseConnMaxLifetimeSeconds <= 0 {
		return fmt.Errorf("DATABASE_CONN_MAX_LIFETIME_SECONDS must be positive")
	}
	return nil
}

func (c Config) validateMetricsAddr(component string) error {
	// Both the api and the worker can expose process metrics on a dedicated
	// listener; the port must be a real host:port in either process.
	if component != "api" && component != "worker" {
		return nil
	}
	metricsAddr := strings.TrimSpace(c.MetricsAddr)
	if metricsAddr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(metricsAddr)
	if err != nil {
		return fmt.Errorf("METRICS_ADDR must be a host:port listen address: %w", err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("METRICS_ADDR port must be a number between 1 and 65535")
	}
	if component == "api" && metricsAddr == strings.TrimSpace(c.APIAddr) {
		return fmt.Errorf("METRICS_ADDR must differ from API_ADDR")
	}
	if c.AppEnv == "production" && !isLoopbackOrPrivateHost(host) {
		return fmt.Errorf("METRICS_ADDR must bind to a loopback or private address in production, got %q", host)
	}
	return nil
}

func (c Config) validateWorkerHealthAddr(component string) error {
	if component != "worker" {
		return nil
	}
	healthAddr := strings.TrimSpace(c.WorkerHealthAddr)
	if healthAddr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(healthAddr)
	if err != nil {
		return fmt.Errorf("WORKER_HEALTH_ADDR must be a host:port listen address: %w", err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return fmt.Errorf("WORKER_HEALTH_ADDR port must be a number between 1 and 65535")
	}
	if metricsAddr := strings.TrimSpace(c.MetricsAddr); metricsAddr != "" && healthAddr == metricsAddr {
		return fmt.Errorf("WORKER_HEALTH_ADDR must differ from METRICS_ADDR")
	}
	if c.AppEnv == "production" && !isLoopbackOrPrivateHost(host) {
		return fmt.Errorf("WORKER_HEALTH_ADDR must bind to a loopback or private address in production, got %q", host)
	}
	return nil
}

func (c Config) validateComponentSubsystems(component string) error {
	switch component {
	case "api":
		parsed, err := url.Parse(c.DatabaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("DATABASE_URL must be a valid database URL")
		}
		if c.AppEnv == "production" && !c.ParserSandbox {
			return fmt.Errorf("PARSER_SANDBOX_ENABLED must be true in production")
		}
		for _, err := range []error{
			validateTrustedProxies(c.TrustedProxies),
			c.Embedding.Validate(c.AppEnv),
			c.Retrieval.Validate(),
			c.Chat.Validate(c.AppEnv),
			c.Answer.Validate(),
			c.Rerank.Validate(),
			c.MCP.Validate(),
			c.Projection.Validate(),
		} {
			if err != nil {
				return err
			}
		}
		if strings.TrimSpace(c.PromptTemplateDir) == "" {
			return fmt.Errorf("PROMPT_TEMPLATE_DIR is required")
		}
		return c.validateSharedRuntimePolicies(true)
	case "worker":
		for _, err := range []error{
			c.Embedding.Validate(c.AppEnv),
			c.Chat.Validate(c.AppEnv),
			c.Answer.Validate(),
			c.Rerank.Validate(),
			c.Chunk.Validate(),
			c.Projection.Validate(),
			c.Auth.validateSigningKeysForEnv(c.AppEnv),
			c.Auth.validateLDAP(c.AppEnv),
		} {
			if err != nil {
				return err
			}
		}
		return c.validateSharedRuntimePolicies(false)
	case "migrate":
		return c.Search.ValidateBackend()
	case "embedctl":
		return c.Embedding.Validate(c.AppEnv)
	case "adminctl":
		if err := c.Auth.validateLocalAdmin(); err != nil {
			return err
		}
		if err := c.Compliance.Validate(c.AppEnv, ChatConfig{}, EmbeddingConfig{}, RerankConfig{}); err != nil {
			return err
		}
		if c.AppEnv == "production" && strings.TrimSpace(c.Compliance.AuditHMACKey) == "" {
			return fmt.Errorf("AUDIT_HMAC_KEY is required for adminctl in production")
		}
		return nil
	}
	return nil
}

func (c Config) validateSharedRuntimePolicies(includeAuth bool) error {
	if includeAuth {
		if err := c.Auth.Validate(c.AppEnv); err != nil {
			return err
		}
	}
	if err := c.Limits.Validate(); err != nil {
		return err
	}
	if strings.EqualFold(c.Limits.RateLimitBackend, "redis") && !c.RedisTargetConfigured() {
		return fmt.Errorf("REDIS_ADDR or REDIS_SENTINEL_ADDRS/REDIS_SENTINEL_MASTER is required when RATE_LIMIT_BACKEND=redis")
	}
	if err := c.Search.Validate(); err != nil {
		return err
	}
	if err := c.ExternalParser.Validate(); err != nil {
		return err
	}
	if err := c.Compliance.Validate(c.AppEnv, c.Chat, c.Embedding, c.Rerank); err != nil {
		return err
	}
	if err := c.Compliance.ValidateExternalEgress(c.Search, c.ExternalParser); err != nil {
		return err
	}
	if includeAuth {
		if err := c.Compliance.ValidateOIDCEgress(c.Auth.OIDC); err != nil {
			return err
		}
	}
	return c.Connector.ValidateWithKMS(c.AppEnv, c.Compliance.KMSProvider)
}

func validateProductionConnectorKeyring(entriesCSV string) error {
	for _, entry := range strings.Split(entriesCSV, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		secret := entry
		if _, value, ok := strings.Cut(entry, ":"); ok {
			secret = value
		}
		if isRepositoryDefaultSecret(secret) {
			return fmt.Errorf("CONNECTOR_ENCRYPTION_KEYS must not use a repository default value in production")
		}
	}
	return nil
}

func (c Config) sentinelAddrs() []string {
	if len(c.RedisSentinelAddrs) == 0 {
		return nil
	}
	addrs := make([]string, 0, len(c.RedisSentinelAddrs))
	for _, raw := range c.RedisSentinelAddrs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			addrs = append(addrs, trimmed)
		}
	}
	return addrs
}

// HasRedisSentinel reports whether Redis Sentinel endpoints and master name are both configured.
func (c Config) HasRedisSentinel() bool {
	return len(c.sentinelAddrs()) > 0 && strings.TrimSpace(c.RedisSentinelMaster) != ""
}

// RedisTargetConfigured reports whether either direct REDIS_ADDR or Redis Sentinel is configured.
func (c Config) RedisTargetConfigured() bool {
	return c.HasRedisSentinel() || strings.TrimSpace(c.RedisAddr) != ""
}

// RedisProbeAddrs returns the ordered Redis or Sentinel host:port endpoints for readiness checks.
func (c Config) RedisProbeAddrs() []string {
	if c.HasRedisSentinel() {
		return c.sentinelAddrs()
	}
	if addr := strings.TrimSpace(c.RedisAddr); addr != "" {
		return []string{addr}
	}
	return nil
}

func (c Config) validateRedis(component string) error {
	addrs := c.sentinelAddrs()
	hasAddrs := len(addrs) > 0
	hasMaster := strings.TrimSpace(c.RedisSentinelMaster) != ""
	if hasAddrs != hasMaster {
		return fmt.Errorf("REDIS_SENTINEL_ADDRS and REDIS_SENTINEL_MASTER must both be set when Sentinel is enabled")
	}
	for _, addr := range addrs {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
			return fmt.Errorf("REDIS_SENTINEL_ADDRS entry %q must be host:port", addr)
		}
	}
	if (component == "api" || component == "worker") && !c.RedisTargetConfigured() {
		return fmt.Errorf("REDIS_ADDR or REDIS_SENTINEL_ADDRS/REDIS_SENTINEL_MASTER is required")
	}
	return nil
}

// isLoopbackOrPrivateHost accepts only addresses that a production metrics
// listener can bind without exposing the endpoint on a public interface. A
// hostname other than localhost is rejected because it cannot be verified
// without DNS resolution at startup.
func isLoopbackOrPrivateHost(host string) bool {
	if strings.EqualFold(strings.TrimSpace(host), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// profileStringDefault supplies a preset only when the operator did not set the
// variable; explicit environment values always win.
func profileStringDefault(profile, key, fallback string) string {
	switch key {
	case "CHAT_SOURCE", "EMBEDDING_SOURCE":
		if profile == "eval" {
			return "local"
		}
	case "TENANT_RLS_MODE":
		switch profile {
		case "eval":
			return "off"
		case "on-prem", "saas":
			return "enforce"
		}
	}
	return fallback
}

func profileBoolDefault(profile, key string, fallback bool) bool {
	switch key {
	case "DEV_AUTH_ENABLED":
		if profile == "on-prem" || profile == "saas" {
			return false
		}
	case "AUTH_COOKIE_SECURE":
		if profile == "saas" {
			return true
		}
	case "ANSWER_ASYNC_ENABLED":
		switch profile {
		case "eval":
			return false
		case "on-prem", "saas":
			return true
		}
	}
	return fallback
}
