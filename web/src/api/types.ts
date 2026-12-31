import type { components } from "./generated";

// API DTOs come from the generated OpenAPI schema so a spec change breaks the
// TypeScript build (and `npm run codegen:check` catches the generated file).
// DeepRequired keeps the client's existing required-field ergonomics where the
// spec marks response fields optional.
type Schemas = components["schemas"];
type DeepRequired<T> = T extends (infer U)[]
  ? DeepRequired<U>[]
  : T extends object
    ? { [K in keyof T]-?: DeepRequired<T[K]> }
    : T;
type WithOptional<T, K extends keyof T> = Omit<T, K> & Partial<Pick<T, K>>;

export type FolderAccess = DeepRequired<Schemas["FolderAccessView"]>;

export type Scope = Omit<
  DeepRequired<NonNullable<Schemas["MeResponse"]["scope"]>>,
  "folderScopes" | "writableFolderIds"
> & {
  folderScopes?: Record<string, FolderAccess>;
  writableFolderIds?: Record<string, string[]>;
};

export type MeResponse = {
  principal: WithOptional<
    DeepRequired<NonNullable<Schemas["MeResponse"]["principal"]>>,
    | "allowedMcpTools"
    | "authSource"
    | "mustChangePassword"
    | "mfaEnabled"
    | "mfaSetupRequired"
  >;
  scope: Scope;
  developmentIdentity: boolean;
  mcp?: Schemas["MCPFeatures"];
};

export type AuthConfig = Schemas["AuthConfig"];

export type KnowledgeBase = DeepRequired<Schemas["KnowledgeBase"]>;

export type Member = DeepRequired<Schemas["KnowledgeBaseMember"]>;

export type TenantMember = DeepRequired<Schemas["TenantMember"]>;

export type TenantMemberCounts = DeepRequired<Schemas["TenantMemberCounts"]>;

export type TenantOverview = DeepRequired<Schemas["TenantOverview"]>;

export type TenantQuotaField = DeepRequired<Schemas["TenantQuotaField"]>;

export type TenantQuota = DeepRequired<Schemas["TenantQuota"]>;

export type TenantQuotaUpdateRequest = Schemas["TenantQuotaUpdateRequest"];

export type AuditEvent = WithOptional<
  DeepRequired<Schemas["AuditEvent"]>,
  "chainSeq" | "prevHash" | "entryHash" | "hashAlg" | "hashKid"
>;

export type ChunkView = DeepRequired<Schemas["Chunk"]>;

export type ChunkPage = DeepRequired<Schemas["ChunkPage"]>;

export type ChunkEditRequest = Schemas["ChunkEditRequest"];

export type ChunkRevisionView = DeepRequired<Schemas["ChunkRevision"]>;

export type ChunkRevisionPage = DeepRequired<Schemas["ChunkRevisionPage"]>;
export type TableAssetItem = Schemas["TableAsset"];

export type TableRowView = Schemas["TableRow"];

export type TableAskResult = Schemas["TableAskResult"];

export type TableAskSQLResult = Schemas["TableAskSQLResult"];


export type Conversation = DeepRequired<Schemas["Conversation"]>;

export type StreamEvent = Schemas["StreamEvent"];

export type APIKeyView = WithOptional<DeepRequired<Schemas["APIKey"]>, "rateLimitPerMinute" | "allowedMcpTools">;

export type APIKeyCreateRequest = Schemas["APIKeyCreateRequest"];

export type APIKeyCreateResponse = Schemas["APIKeyCreateResponse"];

export type SCIMTokenView = Schemas["SCIMToken"];

export type SCIMTokenCreateRequest = Schemas["SCIMTokenCreateRequest"];

export type SCIMTokenCreateResponse = Schemas["SCIMTokenCreateResponse"];

export type ACLMappingConfig = Schemas["ACLMappingConfig"];
export type ExternalACLRule = Schemas["ExternalACLRule"];
export type PathACLRule = Schemas["PathACLRule"];
export type SourceACLPrincipal = Schemas["SourceACLPrincipal"];
export type ManagedFolderGrant = WithOptional<DeepRequired<Schemas["ManagedFolderGrant"]>, "principalName" | "externalKey">;
export type ItemACLSummary = DeepRequired<Schemas["ItemACLSummary"]>;
export type ConnectorTypeInfo = WithOptional<DeepRequired<Schemas["ConnectorTypeInfo"]>, "description" | "supportedCredentialTypes">;
export type ConnectorPermissions = Schemas["ConnectorPermissions"];
export type ConnectorConfig = Schemas["ConnectorConfig"];
export type S3ConnectorConfig = Schemas["S3ConnectorConfig"];
export type EnterpriseDMSConfig = Schemas["EnterpriseDMSConfig"];
export type DMSFieldMap = Schemas["DMSFieldMap"];
export type WebDAVConfig = Schemas["WebDAVConfig"];
export type CredentialInput = Schemas["CredentialInput"];
export type ConnectorCreateRequest = Schemas["ConnectorCreateRequest"];
export type ConnectorUpdateRequest = Schemas["ConnectorUpdateRequest"];
export type ConnectorTestResult = WithOptional<DeepRequired<Schemas["ConnectorTestResult"]>, "message">;

export type Connector = Omit<DeepRequired<Schemas["Connector"]>, "config"> & {
  config: ConnectorConfig;
};

export type ConnectorRun = DeepRequired<Schemas["ConnectorRun"]>;

// API DTOs below are projected from OpenAPI-generated `Schemas` so spec drift
// fails `tsc -b` instead of silently diverging at runtime. Only `DocumentFilter`
// (UI state) and `OpsMetrics` (open OpenAPI map) define custom object shapes.
export type IndexingStrategy = DeepRequired<Schemas["IndexingStrategy"]>;

export type DocumentView = {
  document: Pick<DeepRequired<Schemas["Document"]>, "id" | "filename" | "status">;
  version: WithOptional<
    Pick<DeepRequired<Schemas["DocumentVersion"]>, "id" | "status" | "errorCode" | "errorMessage">,
    "errorCode" | "errorMessage"
  >;
  pipeline: WithOptional<
    Pick<DeepRequired<Schemas["PipelineRun"]>, "status" | "errorCode" | "errorMessage">,
    "errorCode" | "errorMessage"
  >;
};

type StageRun = WithOptional<
  Pick<DeepRequired<Schemas["StageRun"]>, "stage" | "status" | "attempts" | "errorCode">,
  "errorCode"
>;

export type DocumentIndexEstimate = DeepRequired<Schemas["DocumentIndexEstimate"]>;

export type DocumentStatus = Omit<
  DeepRequired<Schemas["DocumentStatus"]>,
  "document" | "version" | "pipeline" | "stages" | "tags"
> & {
  document: WithOptional<
    Pick<
      DeepRequired<Schemas["Document"]>,
      "id" | "knowledgeBaseId" | "filename" | "mimeType" | "status" | "folderId"
    >,
    "folderId"
  >;
  version: WithOptional<
    Pick<DeepRequired<Schemas["DocumentVersion"]>, "id" | "status" | "errorCode" | "errorMessage">,
    "errorCode" | "errorMessage"
  >;
  pipeline: WithOptional<
    Pick<DeepRequired<Schemas["PipelineRun"]>, "id" | "status" | "errorCode">,
    "errorCode"
  >;
  stages: StageRun[];
  tags?: Pick<DeepRequired<Schemas["DocumentTagRef"]>, "id" | "name">[];
};

export type DocumentSummary = Omit<
  DeepRequired<Schemas["DocumentSummary"]>,
  "document" | "version" | "tags"
> & {
  document: Pick<
    DeepRequired<Schemas["Document"]>,
    "id" | "filename" | "mimeType" | "status" | "latestVersionId" | "folderId" | "createdAt" | "updatedAt"
  >;
  version: WithOptional<
    Pick<
      DeepRequired<Schemas["DocumentVersionSummary"]>,
      "id" | "version" | "sizeBytes" | "status" | "errorCode" | "errorMessage"
    >,
    "errorCode" | "errorMessage"
  >;
  tags: Pick<DeepRequired<Schemas["DocumentTagRef"]>, "id" | "name">[];
};

export type Folder = DeepRequired<Schemas["Folder"]>;

export type FolderList = DeepRequired<Schemas["FolderList"]>;

export type FolderACLEntry = WithOptional<DeepRequired<Schemas["FolderACLEntry"]>, "principalName" | "userId">;

export type InheritedFolderACLEntry = WithOptional<DeepRequired<Schemas["InheritedFolderACLEntry"]>, "principalName" | "userId">;

export type FolderACLView = {
  folderId: string;
  knowledgeBaseId: string;
  items: FolderACLEntry[];
  inherited: InheritedFolderACLEntry[];
};

export type KnowledgeBaseFolderACLItem = {
  entry: FolderACLEntry;
  folderName: string;
  folderPath: string;
};

export type KnowledgeBaseFolderACLList = {
  items: KnowledgeBaseFolderACLItem[];
};

export type Tag = DeepRequired<Schemas["Tag"]>;

export type TagList = DeepRequired<Schemas["TagList"]>;

export type BatchDocumentResult = DeepRequired<Schemas["BatchDocumentResult"]>;

export type BatchDocumentsResult = DeepRequired<Schemas["BatchDocumentsResult"]>;

export type DocumentFilter = {
  folderId: string;
  tagIds: string[];
};

export type DocumentPage = Omit<DeepRequired<Schemas["DocumentPage"]>, "items"> & {
  items: DocumentSummary[];
};

export type DocumentVersionView = WithOptional<
  Pick<
    DeepRequired<Schemas["DocumentVersionView"]>,
    | "id"
    | "version"
    | "sizeBytes"
    | "status"
    | "errorCode"
    | "errorMessage"
    | "current"
    | "contentReady"
    | "restorable"
    | "createdAt"
  >,
  "errorCode" | "errorMessage"
>;

export type DocumentVersionPage = Omit<DeepRequired<Schemas["DocumentVersionPage"]>, "items"> & {
  items: DocumentVersionView[];
};

type PreviewBlock = Pick<
  DeepRequired<Schemas["PreviewBlock"]>,
  "blockId" | "kind" | "text" | "headingPath" | "pageNumber" | "sourcePath"
>;

export type DocumentPreview = WithOptional<
  Pick<
    DeepRequired<Schemas["DocumentPreview"]>,
    | "documentId"
    | "versionId"
    | "filename"
    | "status"
    | "title"
    | "language"
    | "truncated"
    | "totalRows"
    | "indexedRows"
    | "totalSheets"
    | "indexedSheets"
  >,
  "truncated" | "totalRows" | "indexedRows" | "totalSheets" | "indexedSheets"
> & {
  blocks: PreviewBlock[];
};

export type Citation = WithOptional<
  Pick<
    DeepRequired<Schemas["Citation"]>,
    | "index"
    | "chunkId"
    | "chunkRevision"
    | "documentId"
    | "documentVersionId"
    | "headingPath"
    | "pageNumber"
    | "quote"
    | "rank"
    | "score"
  >,
  "chunkRevision"
>;

export type MessageView = {
  message: WithOptional<
    Pick<
      DeepRequired<Schemas["Message"]>,
      "id" | "role" | "content" | "status" | "errorCode" | "errorMessage" | "createdAt"
    >,
    "errorCode" | "errorMessage"
  >;
  citations: Citation[];
};

export type DeadLetter = Pick<
  DeepRequired<Schemas["TaskDeadLetter"]>,
  "id" | "idempotencyKey" | "taskType" | "stage" | "attempts" | "lastError" | "status" | "createdAt"
>;

// OpenAPI models OpsMetrics as `{ [key: string]: unknown }`, so keep the nested shape explicit.
export type OpsMetrics = {
  startedAt: string;
  counters: Record<string, number>;
  timings: Record<string, { count: number; sumMs: number; maxMs: number; avgMs?: number }>;
  queues?: Record<string, Record<string, number>>;
  queueError?: string;
};

export type RetrievalParamsV1 = DeepRequired<Schemas["RetrievalParams"]>;

export type RetrievalOverride = Partial<RetrievalParamsV1>;

export type ConfigFieldKind = "int" | "float" | "bool" | "string" | "string_list";

export type ConfigFieldDefinition = WithOptional<
  Omit<
    DeepRequired<Schemas["ConfigFieldDefinition"]>,
    "kind" | "applyMode" | "impact" | "rebuildScope" | "risk" | "sensitivity"
  >,
  "min" | "max" | "step" | "unitKey" | "descriptionKey" | "enum"
> & {
  kind: ConfigFieldKind;
  applyMode: "next_retrieval" | "next_ingest" | string;
  impact: "hot" | "next_ingest" | "rebuild" | "restart" | string;
  rebuildScope: "none" | "index" | "rechunk" | "reembed" | "full" | string;
  risk: "normal" | "high" | string;
  sensitivity: "normal" | "high" | string;
};

export type ConfigFieldState = WithOptional<
  Omit<DeepRequired<Schemas["ConfigFieldState"]>, "source">,
  "deployment"
> & {
  source: "default" | "deployment" | "tenant" | "knowledge_base" | "session" | string;
};

export type ConfigDomain = Omit<DeepRequired<Schemas["ConfigDomain"]>, "schema" | "fields"> & {
  schema: ConfigFieldDefinition[];
  fields: Record<string, ConfigFieldState>;
};

export type TenantConfiguration = Omit<
  DeepRequired<Schemas["TenantConfiguration"]>,
  "retrieval" | "chunking"
> & {
  retrieval: ConfigDomain;
  chunking: ConfigDomain;
};

export type ConfigHealthCheck = WithOptional<
  Omit<DeepRequired<Schemas["ConfigHealthCheck"]>, "status" | "severity">,
  "detail" | "remediation"
> & {
  status: "ok" | "warning" | "error" | "unknown" | "skipped";
  severity: "info" | "warning" | "high";
};

export type ConfigHealth = Omit<DeepRequired<Schemas["ConfigHealth"]>, "checks" | "status"> & {
  status: "ok" | "warning" | "error" | string;
  checks: ConfigHealthCheck[];
};

export type ConfigConnectionTestResult = WithOptional<
  DeepRequired<Schemas["ConfigConnectionTestResult"]>,
  "error" | "dimension"
>;

export type ConfigChange = Omit<DeepRequired<Schemas["ConfigChange"]>, "impact"> & {
  impact: "hot" | "next_ingest" | "rebuild" | "restart" | string;
};

export type ConfigChangeBlocker = DeepRequired<Schemas["ConfigChangeBlocker"]>;

export type ConfigChangePreview = WithOptional<
  Omit<
    DeepRequired<Schemas["ConfigChangePreview"]>,
    "scope" | "impact" | "changes" | "blockers"
  >,
  "knowledgeBaseId"
> & {
  scope: "tenant" | "knowledge_base" | string;
  impact: "none" | "hot" | "next_ingest" | "rebuild" | "restart" | string;
  changes: ConfigChange[];
  blockers: ConfigChangeBlocker[];
};

export type ConfigChangePreviewRequest = Schemas["ConfigChangePreviewRequest"];

type RetrievalConfigurationV1 = Omit<
  DeepRequired<Schemas["RetrievalConfiguration"]>,
  "schema" | "fields" | "tenantOverride" | "knowledgeBaseOverride"
> & {
  tenantOverride: RetrievalOverride;
  knowledgeBaseOverride: RetrievalOverride;
  schema: ConfigFieldDefinition[];
  fields: Record<string, ConfigFieldState>;
};

type ModelBindingEntryV1 = Omit<DeepRequired<Schemas["ModelBindingEntry"]>, "source"> & {
  source: "deployment" | "knowledge_base";
};

type ModelBindingV1 = WithOptional<
  Omit<DeepRequired<Schemas["ModelBinding"]>, "chat" | "rerank" | "embedding">,
  "embeddingLockReason" | "chatFallbacks" | "ocrFallbacks"
> & {
  chat: ModelBindingEntryV1;
  rerank: ModelBindingEntryV1;
  embedding: ModelBindingEntryV1;
};

export type KnowledgeBaseConfigurationV1 = Omit<
  DeepRequired<Schemas["KnowledgeBaseConfiguration"]>,
  "presetName" | "presetVersion" | "retrieval" | "modelBinding" | "indexingStrategy"
> & {
  indexingStrategy: IndexingStrategy;
  retrieval: RetrievalConfigurationV1;
  modelBinding: ModelBindingV1;
};

export type ModelCatalogEntry = WithOptional<
  DeepRequired<Schemas["ModelCatalogEntry"]>,
  "supportsVision" | "inputCostPerMillionUsd" | "outputCostPerMillionUsd"
>;

export type ModelCatalog = Omit<DeepRequired<Schemas["ModelCatalog"]>, "items"> & {
  items: ModelCatalogEntry[];
};

export type ModelProvider = Omit<
  WithOptional<DeepRequired<Schemas["ModelProvider"]>, "rerankProtocol">,
  "models"
> & {
  models: ModelCatalogEntry[];
};

export type ModelProviderList = Omit<DeepRequired<Schemas["ModelProviderList"]>, "items"> & {
  items: ModelProvider[];
};

export type ModelProviderUpsertRequest = Omit<
  Schemas["ModelProviderUpsertRequest"],
  "kind" | "models"
> & {
  kind: "openai_compatible" | "ollama";
  models: Array<
    Omit<Schemas["ModelCatalogEntryRequest"], "capability"> & {
      capability: "chat" | "embedding" | "rerank";
    }
  >;
};

export type ModelProviderTestResult = WithOptional<
  DeepRequired<Schemas["ModelProviderTestResult"]>,
  "error"
>;

export type VisionModelMode = "inherit" | "model" | "offline" | "disabled";
export type VisionModelSource = "tenant" | "deployment" | "offline" | "none";

export type VisionModelSetting = Omit<
  WithOptional<DeepRequired<Schemas["VisionModelSetting"]>, "offlineMode" | "offlineEngine">,
  "mode" | "effectiveSource"
> & {
  mode: VisionModelMode;
  effectiveSource: VisionModelSource;
};

export type VisionModelSettingUpdateRequest = Omit<
  Schemas["VisionModelSettingUpdateRequest"],
  "mode"
> & {
  mode: VisionModelMode;
};

type PageCounts = DeepRequired<Schemas["PageCounts"]>;

type GraphCounts = WithOptional<DeepRequired<Schemas["GraphCounts"]>, "activeSnapshot">;

export type ProjectionRun = WithOptional<
  Pick<
    DeepRequired<Schemas["ProjectionRun"]>,
    | "id"
    | "projectionType"
    | "status"
    | "model"
    | "promptVersion"
    | "sourceHash"
    | "aclVersion"
    | "errorCode"
    | "errorMessage"
    | "unitTotal"
    | "unitSucceeded"
    | "unitFailed"
    | "createdAt"
    | "updatedAt"
  >,
  | "model"
  | "promptVersion"
  | "sourceHash"
  | "aclVersion"
  | "errorCode"
  | "errorMessage"
  | "unitTotal"
  | "unitSucceeded"
  | "unitFailed"
> & {
  attempts?: number;
};

export type ProjectionStatus = WithOptional<
  Omit<DeepRequired<Schemas["ProjectionState"]>, "runs" | "relationRuns" | "pages" | "graph">,
  | "targetEpoch"
  | "wikiAppliedEpoch"
  | "relationAppliedEpoch"
  | "pendingChanges"
  | "invalidated"
  | "activeWikiGeneration"
> & {
  runs: ProjectionRun[];
  relationRuns: ProjectionRun[];
  pages: PageCounts;
  graph: GraphCounts;
};

export type RetrievalQualitySummary = Omit<
  DeepRequired<Schemas["RetrievalQualitySummary"]>,
  "latestEval"
> & {
  latestEval?: WithOptional<
    Pick<
      DeepRequired<Schemas["RetrievalEvalRun"]>,
      "id" | "kind" | "status" | "configHash" | "metrics" | "createdAt"
    >,
    "metrics"
  >;
};

export type PresetSummary = DeepRequired<Schemas["Preset"]>;

export type PresetDetail = Omit<DeepRequired<Schemas["PresetDetail"]>, "manifest"> & {
  manifest: Record<string, unknown>;
};

export type OCRReviewPage = WithOptional<
  Omit<DeepRequired<Schemas["OCRReviewPage"]>, "chunks">,
  "reason" | "model" | "ocrModel"
> & {
  chunks: ChunkView[];
};

export type DocumentOCRReview = WithOptional<
  Omit<DeepRequired<Schemas["DocumentOCRReview"]>, "pages">,
  "activeVisionModel"
> & {
  pages: OCRReviewPage[];
};

export type OCRPageRetryResult = DeepRequired<Schemas["OCRPageRetryResult"]>;

export type MCPToolSummary = DeepRequired<Schemas["MCPToolSummary"]>;

export type MCPConnectionTotals = DeepRequired<Schemas["MCPConnectionTotals"]>;

export type MCPConnectionSummary = WithOptional<
  Omit<DeepRequired<Schemas["MCPConnectionSummary"]>, "tools">,
  "rateLimitPerMinute" | "allowedMcpTools" | "expiresAt" | "revokedAt" | "lastUsedAt" | "lastCallAt" | "lastErrorCode" | "lastErrorAt" | "lastClient"
> & {
  tools: MCPToolSummary[];
};

export type MCPConnectionsResponse = {
  windowDays: number;
  totals: MCPConnectionTotals;
  connections: MCPConnectionSummary[];
};

export type MCPInvocation = WithOptional<
  DeepRequired<Schemas["MCPInvocation"]>,
  "clientName" | "errorCode" | "requestId"
>;

export type MCPInvocationPage = {
  items: MCPInvocation[];
  total: number;
  limit: number;
  offset: number;
};

export type ModelBudgetPolicy = WithOptional<
  DeepRequired<Schemas["ModelBudgetPolicy"]>,
  "knowledgeBaseName"
>;

export type ModelBudgetPolicyList = {
  items: ModelBudgetPolicy[];
};

export type ModelBudgetPolicyUpsertRequest = Schemas["ModelBudgetPolicyUpsertRequest"];

export type ModelBudgetAlert = WithOptional<
  DeepRequired<Schemas["ModelBudgetAlert"]>,
  "knowledgeBaseId"
>;

export type ModelUsageTotals = DeepRequired<Schemas["ModelUsageTotals"]>;

export type KnowledgeBaseModelUsage = DeepRequired<Schemas["KnowledgeBaseModelUsage"]>;

export type ModelUsageByModel = DeepRequired<Schemas["ModelUsageByModel"]>;

export type ModelBudgetStatus = Omit<DeepRequired<Schemas["ModelBudgetStatus"]>, "policy" | "alerts"> & {
  policy: ModelBudgetPolicy;
  alerts: ModelBudgetAlert[];
};

export type ModelUsageSummaryResponse = Omit<
  DeepRequired<Schemas["ModelUsageSummaryResponse"]>,
  "budgetStatuses"
> & {
  budgetStatuses: ModelBudgetStatus[];
};

export type AccessReviewCampaignSummary = Schemas["AccessReviewCampaignSummary"];
export type AccessReviewCampaign = Schemas["AccessReviewCampaign"];
export type AccessReviewItem = Schemas["AccessReviewItem"];
export type AccessReviewCampaignDetail = Schemas["AccessReviewCampaignDetail"];
export type AccessReviewFinding = Schemas["AccessReviewFinding"];
export type AccessReviewFindingsResponse = Schemas["AccessReviewFindingsResponse"];

export type LegalHold = Schemas["LegalHold"];
export type RetentionPolicy = Schemas["RetentionPolicy"];
export type EDiscoveryExport = Schemas["EDiscoveryExport"];
export type EDiscoveryDownloadLink = Schemas["EDiscoveryDownloadLink"];

export type AuditChainSummary = Schemas["AuditChainSummary"];
export type AuditChainVerifyResponse = Schemas["AuditChainVerifyResponse"];
export type ComplianceStatus = Schemas["ComplianceStatus"];
export type KMSRotationReport = Schemas["KMSRotationReport"];
export type DLPBuiltinRule = Schemas["DLPBuiltinRule"];
export type DLPCustomRule = Schemas["DLPCustomRule"];
export type DLPPolicy = Schemas["DLPPolicy"];
export type DLPPolicyUpsertRequest = Schemas["DLPPolicyUpsertRequest"];
export type DLPFindingCount = Schemas["DLPFindingCount"];
export type DLPTestResponse = Schemas["DLPTestResponse"];
export type EgressPolicy = Schemas["EgressPolicy"];
export type EgressPolicyUpsertRequest = Schemas["EgressPolicyUpsertRequest"];
export type EgressCheckResponse = Schemas["EgressCheckResponse"];

export type AnswerProvenance = Schemas["AnswerProvenance"];
export type PointInTimeSnapshot = Schemas["PointInTimeSnapshot"];
export type ProvenanceSnapshotDocument = Schemas["ProvenanceSnapshotDocument"];
export type ProvenanceSnapshotChunk = Schemas["ProvenanceSnapshotChunk"];

export type Department = WithOptional<DeepRequired<Schemas["Department"]>, "parentId" | "externalGroupKey">;
export type DepartmentMember = DeepRequired<Schemas["DepartmentMember"]>;
export type IdentityGroup = WithOptional<DeepRequired<Schemas["IdentityGroup"]>, "externalId" | "linkedDepartmentId" | "linkedDepartmentName">;
