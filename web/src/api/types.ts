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

export type Scope = DeepRequired<NonNullable<Schemas["MeResponse"]["scope"]>>;

export type MeResponse = {
  principal: DeepRequired<NonNullable<Schemas["MeResponse"]["principal"]>>;
  scope: Scope;
  developmentIdentity: boolean;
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

export type AuditEvent = DeepRequired<Schemas["AuditEvent"]>;

export type ChunkView = DeepRequired<Schemas["Chunk"]>;

export type ChunkPage = DeepRequired<Schemas["ChunkPage"]>;
export type TableAssetItem = Schemas["TableAsset"];

export type TableRowView = Schemas["TableRow"];

export type TableAskResult = Schemas["TableAskResult"];

export type TableAskSQLResult = Schemas["TableAskSQLResult"];


export type Conversation = DeepRequired<Schemas["Conversation"]>;

export type StreamEvent = Schemas["StreamEvent"];

export type APIKeyView = DeepRequired<Schemas["APIKey"]>;

export type APIKeyCreateRequest = Schemas["APIKeyCreateRequest"];

export type APIKeyCreateResponse = Schemas["APIKeyCreateResponse"];

export type Connector = DeepRequired<Schemas["Connector"]>;

export type ConnectorRun = DeepRequired<Schemas["ConnectorRun"]>;

// The schemas below are intentionally generic or inline in the OpenAPI spec
// (additionalProperties maps), so the typed view models stay hand-written.
export type IndexingStrategy = {
  vector_enabled: boolean;
  keyword_enabled: boolean;
  wiki_enabled: boolean;
  graph_enabled: boolean;
  required_capabilities: string[];
};

export type DocumentView = {
  document: { id: string; filename: string; status: string };
  version: { id: string; status: string; errorCode?: string; errorMessage?: string };
  pipeline: { status: string; errorCode?: string; errorMessage?: string };
};

type StageRun = {
  stage: string;
  status: string;
  attempts: number;
  errorCode?: string;
};

export type DocumentIndexEstimate = DeepRequired<Schemas["DocumentIndexEstimate"]>;

export type DocumentStatus = {
  document: { id: string; knowledgeBaseId: string; filename: string; mimeType: string; status: string };
  version: { id: string; status: string; errorCode?: string; errorMessage?: string };
  pipeline: { id: string; status: string; errorCode?: string };
  stages: StageRun[];
  contentReady: boolean;
  previewable: boolean;
};

export type DocumentSummary = {
  document: {
    id: string;
    filename: string;
    mimeType: string;
    status: string;
    latestVersionId: string;
    folderId: string;
    createdAt: string;
    updatedAt: string;
  };
  version: {
    id: string;
    version: number;
    sizeBytes: number;
    status: string;
    errorCode?: string;
    errorMessage?: string;
  };
  contentReady: boolean;
  previewable: boolean;
  tags: { id: string; name: string }[];
};

export type Folder = DeepRequired<Schemas["Folder"]>;

export type FolderList = { items: Folder[] };

export type Tag = DeepRequired<Schemas["Tag"]>;

export type TagList = { items: Tag[] };

export type BatchDocumentResult = DeepRequired<Schemas["BatchDocumentResult"]>;

export type BatchDocumentsResult = { items: BatchDocumentResult[] };

export type DocumentFilter = {
  folderId: string;
  tagIds: string[];
};

export type DocumentPage = {
  schemaVersion: string;
  knowledgeBaseId: string;
  items: DocumentSummary[];
  nextCursor: string;
  hasMore: boolean;
};

export type DocumentVersionView = {
  id: string;
  version: number;
  sizeBytes: number;
  status: string;
  errorCode?: string;
  errorMessage?: string;
  current: boolean;
  contentReady: boolean;
  restorable: boolean;
  createdAt: string;
};

export type DocumentVersionPage = {
  schemaVersion: string;
  documentId: string;
  currentVersionId: string;
  items: DocumentVersionView[];
};

type PreviewBlock = {
  blockId: string;
  kind: string;
  text: string;
  headingPath: string;
  pageNumber: number;
  sourcePath: string;
};

export type DocumentPreview = {
  documentId: string;
  versionId: string;
  filename: string;
  status: string;
  title: string;
  language: string;
  blocks: PreviewBlock[];
  truncated?: boolean;
  totalRows?: number;
  indexedRows?: number;
  totalSheets?: number;
  indexedSheets?: number;
};

export type Citation = {
  index: number;
  chunkId: string;
  documentId: string;
  documentVersionId: string;
  headingPath: string;
  pageNumber: number;
  quote: string;
  rank: number;
  score: number;
};

export type MessageView = {
  message: {
    id: string;
    role: string;
    content: string;
    status: string;
    errorCode?: string;
    errorMessage?: string;
    createdAt: string;
  };
  citations: Citation[];
};

export type DeadLetter = {
  id: number;
  idempotencyKey: string;
  taskType: string;
  stage: string;
  attempts: number;
  lastError: string;
  status: string;
  createdAt: string;
};

export type OpsMetrics = {
  startedAt: string;
  counters: Record<string, number>;
  timings: Record<string, { count: number; sumMs: number; maxMs: number; avgMs?: number }>;
  queues?: Record<string, Record<string, number>>;
  queueError?: string;
};

export type RetrievalParamsV1 = {
  top_k: number;
  embedding_top_k: number;
  keyword_top_k: number;
  vector_threshold: number;
  keyword_threshold: number;
  rerank_enabled: boolean;
  rerank_top_k: number;
  rerank_threshold: number;
  vector_ef_search: number;
  vector_oversample: number;
  vector_iterative_scan: boolean;
  context_token_limit: number;
  adjacent_expansion: number;
  max_adjacent_chunks: number;
  max_per_document: number;
  rrf_k: number;
  expansion_score_factor: number;
};

export type RetrievalOverride = Partial<RetrievalParamsV1>;

export type ConfigFieldKind = "int" | "float" | "bool" | "string_list";

export type ConfigFieldDefinition = {
  key: string;
  domain: string;
  group: string;
  kind: ConfigFieldKind;
  default: unknown;
  min?: number;
  max?: number;
  step?: number;
  unitKey?: string;
  applyMode: "next_retrieval" | "next_ingest" | string;
  impact: "hot" | "next_ingest" | "rebuild" | "restart" | string;
  rebuildScope: "none" | "index" | "rechunk" | "reembed" | "full" | string;
  risk: "normal" | "high" | string;
  sensitivity: "normal" | "high" | string;
  labelKey: string;
  descriptionKey?: string;
};

export type ConfigFieldState = {
  value: unknown;
  default: unknown;
  deployment?: unknown;
  source: "default" | "deployment" | "tenant" | "knowledge_base" | "session" | string;
  applyMode: string;
};

export type ConfigDomain = {
  schema: ConfigFieldDefinition[];
  deploymentDefaults: Record<string, unknown>;
  tenantOverride: Record<string, unknown>;
  effective: Record<string, unknown>;
  fields: Record<string, ConfigFieldState>;
};

export type TenantConfiguration = {
  schemaVersion: string;
  retrieval: ConfigDomain;
  chunking: ConfigDomain;
};

export type ConfigHealthCheck = {
  id: string;
  status: "ok" | "warning" | "error" | "unknown" | "skipped";
  severity: "info" | "warning" | "high";
  summary: string;
  detail?: string;
  remediation?: string;
  checkedAt: string;
};

export type ConfigHealth = {
  status: "ok" | "warning" | "error" | string;
  highRisk: number;
  checks: ConfigHealthCheck[];
  generatedAt: string;
};

export type ConfigConnectionTestResult = {
  healthy: boolean;
  error?: string;
  dimension?: number;
  checkedAt: string;
};

export type ConfigChange = {
  domain: string;
  key: string;
  oldValue: unknown;
  newValue: unknown;
  source: string;
  applyMode: string;
  impact: "hot" | "next_ingest" | "rebuild" | "restart" | string;
  rebuildScope: string;
  risk: string;
};

export type ConfigChangeBlocker = {
  code: string;
  message: string;
  remediation: string;
};

export type ConfigChangePreview = {
  scope: "tenant" | "knowledge_base" | string;
  knowledgeBaseId?: string;
  changes: ConfigChange[];
  impact: "none" | "hot" | "next_ingest" | "rebuild" | "restart" | string;
  rebuildRequired: boolean;
  rebuildOptional: boolean;
  restartRequired: boolean;
  blockers: ConfigChangeBlocker[];
  affected: { knowledgeBases: number; documents: number; chunks: number };
  estimatedDurationTier: string;
  estimatedCostTier: string;
  actions: string[];
};

export type ConfigChangePreviewRequest = {
  scope: "tenant" | "knowledge_base";
  knowledgeBaseId?: string;
  retrieval?: Record<string, unknown>;
  chunking?: Record<string, unknown>;
  embeddingModel?: string;
  embeddingDimension?: number;
};

type RetrievalConfigurationV1 = {
  globalDefaults: RetrievalParamsV1;
  tenantOverride: RetrievalOverride;
  knowledgeBaseOverride: RetrievalOverride;
  effective: RetrievalParamsV1;
  sources: Record<string, string>;
  schema: ConfigFieldDefinition[];
  fields: Record<string, ConfigFieldState>;
};

type ModelBindingEntryV1 = {
  model: string;
  version: string;
  source: "deployment" | "knowledge_base";
};

type ModelBindingV1 = {
  chat: ModelBindingEntryV1;
  rerank: ModelBindingEntryV1;
  embedding: ModelBindingEntryV1;
  embeddingDimension: number;
  embeddingLocked: boolean;
  embeddingLockReason?: string;
};

export type KnowledgeBaseConfigurationV1 = {
  schemaVersion: string;
  knowledgeBaseId: string;
  aclVersion: number;
  indexingStrategy: IndexingStrategy;
  retrieval: RetrievalConfigurationV1;
  modelBinding: ModelBindingV1;
  readOnly: {
    embedding: { source: string; model: string; dimension: number };
    chunking: { size: number; overlap: number; splitMarkers: string; minSize: number };
    chat: { source: string; model: string };
    rerank: { source: string; model: string };
    parser: { version: string; supportedFormats: string[] };
  };
};

// B13 model catalog DTOs, mirroring the OpenAPI schemas. These are hand-written
// like the other response types here; `npm run codegen:check` only guards
// generated.ts, so update both when a contract changes.
export type ModelCatalogEntry = {
  id: string;
  providerId: string;
  provider: string;
  model: string;
  displayName: string;
  capability: string;
  version: string;
  dimension: number;
  source: string;
  enabled: boolean;
  supportsTools: boolean;
  supportsVision?: boolean;
};

export type ModelCatalog = { items: ModelCatalogEntry[] };

export type ModelProvider = {
  id: string;
  name: string;
  kind: string;
  baseUrl: string;
  apiKeySet: boolean;
  healthUrl: string;
  enabled: boolean;
  createdAt: string;
  updatedAt: string;
  models: ModelCatalogEntry[];
};

export type ModelProviderList = { items: ModelProvider[] };

export type ModelProviderUpsertRequest = {
  name: string;
  kind: "openai_compatible" | "ollama";
  base_url: string;
  api_key?: string;
  health_url?: string;
  enabled?: boolean;
  models: Array<{
    model: string;
    display_name?: string;
    capability: "chat" | "embedding" | "rerank";
    version?: string;
    dimension?: number;
    enabled?: boolean;
    supports_tools?: boolean;
    supports_vision?: boolean;
  }>;
};

export type ModelProviderTestResult = { healthy: boolean; error?: string; checkedAt: string };

type PageCounts = {
  total: number;
  published: number;
  pendingReview: number;
  stale: number;
  indexed: number;
};

type GraphCounts = {
  snapshots: number;
  activeSnapshot?: string;
  entities: number;
  relations: number;
  pendingReview: number;
};

export type ProjectionRun = {
  id: string;
  projectionType: string;
  status: string;
  model?: string;
  promptVersion?: string;
  sourceHash?: string;
  aclVersion?: number;
  errorCode?: string;
  errorMessage?: string;
  attempts?: number;
  unitTotal?: number;
  unitSucceeded?: number;
  unitFailed?: number;
  createdAt: string;
  updatedAt: string;
};

export type ProjectionStatus = {
  knowledgeBaseId: string;
  joinStatus: string;
  wikiEnabled: boolean;
  graphEnabled: boolean;
  runs: ProjectionRun[];
  relationRuns: ProjectionRun[];
  pages: PageCounts;
  graph: GraphCounts;
  targetEpoch?: number;
  wikiAppliedEpoch?: number;
  relationAppliedEpoch?: number;
  pendingChanges?: number;
  invalidated?: boolean;
  activeWikiGeneration?: string;
};

export type RetrievalQualitySummary = {
  helpful: number;
  unhelpful: number;
  citationClicks: number;
  helpfulRate: number;
  messages: number;
  topUnhelpful: Array<{ chunkId: string; count: number }>;
  since: string;
  qualityStatus: string;
  latestEval?: {
    id: string;
    kind: string;
    status: string;
    configHash: string;
    metrics?: Record<string, number>;
    createdAt: string;
  };
};

export type PresetSummary = {
  name: string;
  version: string;
  displayName: string;
  description: string;
  vertical: string;
  formats: string[];
  source: string;
};

export type PresetDetail = {
  source: string;
  manifest: Record<string, unknown>;
};
