import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { api } from "./client";
import type {
  APIKeyView,
  AuditEvent,
  AuthConfig,
  ChunkPage,
  ChunkRevisionPage,
  ChunkView,
  Connector,
  ConnectorPermissions,
  ConnectorRun,
  ConnectorTypeInfo,
  Conversation,
  DeadLetter,
  DocumentPage,
  DocumentPreview,
  DocumentStatus,
  DocumentIndexEstimate,
  DocumentOCRReview,
  DocumentVersionPage,
  DocumentFilter,
  FolderACLView,
  FolderList,
  MCPConnectionsResponse,
  MCPInvocationPage,
  TagList,
  KnowledgeBase,
  KnowledgeBaseConfigurationV1,
  KnowledgeBaseFolderACLList,
  MeResponse,
  Member,
  MessageView,
  ModelBudgetPolicyList,
  ModelCatalog,
  ModelProviderList,
  ModelUsageSummaryResponse,
  VisionModelSetting,
  OpsMetrics,
  PresetSummary,
  ProjectionStatus,
  RetrievalQualitySummary,
  SCIMTokenView,
  TenantMember,
  TenantOverview,
  TenantQuota,
  TenantConfiguration,
  ConfigHealth,
  TableAssetItem,
  AccessReviewCampaign,
  AccessReviewCampaignDetail,
  AccessReviewFindingsResponse,
  LegalHold,
  RetentionPolicy,
  EDiscoveryExport,
  ComplianceStatus,
  DLPPolicy,
  EgressPolicy,
  Department,
  DepartmentMember,
  IdentityGroup,
} from "./types";

export const queryKeys = {
  authConfig: ["auth", "config"] as const,
  me: ["auth", "me"] as const,
  knowledgeBases: ["knowledge-bases"] as const,
  knowledgeBase: (id: string) => ["knowledge-bases", id] as const,
  documents: (id: string, filter?: DocumentFilter) => filter
    ? ["knowledge-bases", id, "documents", filter.folderId, filter.tagIds.join(",")] as const
    : ["knowledge-bases", id, "documents"] as const,
  folders: (id: string) => ["knowledge-bases", id, "folders"] as const,
  folderACL: (folderId: string) => ["folders", folderId, "acl"] as const,
  kbFolderACLs: (id: string) => ["knowledge-bases", id, "folder-acls"] as const,
  departments: ["departments"] as const,
  departmentMembers: (id: string) => ["departments", id, "members"] as const,
  identityGroups: ["identity", "groups"] as const,
  tags: (id: string) => ["knowledge-bases", id, "tags"] as const,
  tables: (id: string) => ["knowledge-bases", id, "tables"] as const,
  members: (id: string) => ["knowledge-bases", id, "members"] as const,
  configuration: (id: string) => ["knowledge-bases", id, "configuration"] as const,
  projection: (id: string) => ["knowledge-bases", id, "projection"] as const,
  connectors: (id: string) => ["knowledge-bases", id, "connectors"] as const,
  connectorTypes: ["connector-types"] as const,
  connectorRuns: (id: string) => ["connectors", id, "runs"] as const,
  connectorPermissions: (id: string) => ["connectors", id, "permissions"] as const,
  documentStatus: (id: string) => ["documents", id, "status"] as const,
  documentVersions: (id: string) => ["documents", id, "versions"] as const,
  documentIndexEstimate: (id: string) => ["document-index-estimate", id] as const,
  documentContent: (id: string) => ["documents", id, "content"] as const,
  documentOCRReview: (id: string) => ["documents", id, "ocr-review"] as const,
  chunks: (id: string) => ["documents", id, "chunks"] as const,
  chunk: (id: string, revision?: number) => (revision && revision > 0
    ? ["chunks", id, "rev", revision] as const
    : ["chunks", id] as const),
  chunkRevisions: (id: string) => ["chunks", id, "revisions"] as const,
  conversations: ["conversations"] as const,
  messages: (id: string) => ["conversations", id, "messages"] as const,
  apiKeys: ["api-keys"] as const,
  scimTokens: ["scim", "tokens"] as const,
  mcpConnections: (days: number) => ["ops", "mcp", "connections", days] as const,
  mcpInvocations: (filters: MCPInvocationFilters) => ["ops", "mcp", "invocations", filters] as const,
  modelUsage: (days: number, knowledgeBaseId: string) => ["ops", "model-usage", days, knowledgeBaseId] as const,
  modelBudgets: ["ops", "model-budgets"] as const,
  deadLetters: ["ops", "dead-letters"] as const,
  metrics: ["ops", "metrics"] as const,
  quality: ["ops", "quality"] as const,
  presets: ["presets"] as const,
  tenantOverview: ["tenant", "overview"] as const,
  tenantQuota: ["tenant", "quota"] as const,
  tenantMembers: ["tenant", "members"] as const,
  tenantConfig: ["tenant", "config"] as const,
  configHealth: ["tenant", "config", "health"] as const,
  modelCatalog: ["models", "catalog"] as const,
  modelProviders: ["models", "providers"] as const,
  visionModel: ["models", "vision"] as const,
  audit: (filters: AuditFilters) => ["audit", filters] as const,
  accessReviewFindings: (inactiveDays: number) => ["access-reviews", "findings", inactiveDays] as const,
  accessReviewCampaigns: ["access-reviews", "campaigns"] as const,
  accessReviewCampaign: (id: string) => ["access-reviews", "campaigns", id] as const,
  legalHolds: ["legal-holds"] as const,
  retentionPolicies: ["retention-policies"] as const,
  ediscoveryExports: ["ediscovery", "exports"] as const,
  complianceStatus: ["compliance", "status"] as const,
  dlpPolicies: ["compliance", "dlp-policies"] as const,
  egressPolicy: ["compliance", "egress-policy"] as const,
};

export type AuditFilters = {
  actorId?: string;
  action?: string;
  resourceType?: string;
  allowed?: "true" | "false";
  limit?: number;
  offset?: number;
};

export type MCPInvocationFilters = {
  apiKeyId?: string;
  tool?: string;
  outcome?: string;
  limit?: number;
  offset?: number;
};

export const terminalVersionStatuses = new Set(["EVIDENCE_READY", "FAILED", "CANCELLED"]);

export function useAuthConfig() {
  return useQuery({ queryKey: queryKeys.authConfig, queryFn: () => api<AuthConfig>("/auth/config"), staleTime: 60_000 });
}

export function useMe() {
  return useQuery({ queryKey: queryKeys.me, queryFn: () => api<MeResponse>("/me"), retry: false });
}

export function useKnowledgeBases(enabled = true) {
  return useQuery({
    queryKey: queryKeys.knowledgeBases,
    queryFn: () => api<{ items: KnowledgeBase[] }>("/knowledge-bases"),
    select: (data) => data.items,
    enabled,
  });
}

export function useKnowledgeBase(id: string | undefined) {
  return useQuery({
    queryKey: queryKeys.knowledgeBase(id ?? ""),
    queryFn: () => api<KnowledgeBase>(`/knowledge-bases/${encodeURIComponent(id ?? "")}`),
    enabled: Boolean(id),
  });
}

export function useMembers(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.members(id),
    queryFn: () => api<{ items: Member[] }>(`/knowledge-bases/${encodeURIComponent(id)}/members`),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useKnowledgeBaseFolderACLs(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.kbFolderACLs(id),
    queryFn: () => api<KnowledgeBaseFolderACLList>(`/knowledge-bases/${encodeURIComponent(id)}/folder-acls`),
    select: (data) => data.items ?? [],
    enabled: Boolean(id) && enabled,
  });
}

export function useFolderACL(folderId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: queryKeys.folderACL(folderId ?? ""),
    queryFn: () => api<FolderACLView>(`/folders/${encodeURIComponent(folderId ?? "")}/acl`),
    select: (data) => ({
      ...data,
      items: data.items ?? [],
      inherited: data.inherited ?? [],
    }),
    enabled: Boolean(folderId) && enabled,
  });
}

export function useDepartments(enabled = true) {
  return useQuery({
    queryKey: queryKeys.departments,
    queryFn: () => api<{ items: Department[] }>("/departments"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useDepartmentMembers(departmentId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: queryKeys.departmentMembers(departmentId ?? ""),
    queryFn: () => api<{ items: DepartmentMember[] }>(`/departments/${encodeURIComponent(departmentId ?? "")}/members`),
    select: (data) => data.items ?? [],
    enabled: Boolean(departmentId) && enabled,
  });
}

export function useIdentityGroups(enabled = true) {
  return useQuery({
    queryKey: queryKeys.identityGroups,
    queryFn: () => api<{ items: IdentityGroup[] }>("/identity/groups"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useTableAssets(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.tables(id),
    queryFn: () => api<{ items: TableAssetItem[] }>(`/knowledge-bases/${encodeURIComponent(id)}/tables`),
    select: (data) => data.items,
    enabled: Boolean(id) && enabled,
  });
}

export function useConfiguration(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.configuration(id),
    queryFn: () => api<KnowledgeBaseConfigurationV1>(`/knowledge-bases/${encodeURIComponent(id)}/configuration`),
    enabled,
  });
}

export function useProjectionStatus(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.projection(id),
    queryFn: () => api<ProjectionStatus>(`/knowledge-bases/${encodeURIComponent(id)}/projection`),
    enabled,
    refetchInterval: (query) => {
      const status = query.state.data;
      if (!status) return false;
      const running = [...status.runs, ...status.relationRuns].some((run) =>
        ["RUNNING", "PENDING", "BUILDING", "EXTRACTING", "GENERATING", "RETRY"].some((marker) => run.status.includes(marker)),
      );
      return running ? 2500 : false;
    },
  });
}

export function useConnectors(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.connectors(id),
    queryFn: () => api<{ connectors: Connector[] }>(`/knowledge-bases/${encodeURIComponent(id)}/connectors`),
    select: (data) => data.connectors,
    enabled,
  });
}

export function useConnectorTypes(enabled = true) {
  return useQuery({
    queryKey: queryKeys.connectorTypes,
    queryFn: () => api<{ types: ConnectorTypeInfo[] }>("/connector-types"),
    select: (data) => data.types ?? [],
    staleTime: 60_000,
    enabled,
  });
}

export function useConnectorRuns(id: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.connectorRuns(id),
    queryFn: () => api<{ runs: ConnectorRun[] }>(`/connectors/${encodeURIComponent(id)}/runs?limit=10`),
    select: (data) => data.runs,
    enabled,
  });
}

export function useConnectorPermissions(id: string | undefined, enabled = true) {
  return useQuery({
    queryKey: queryKeys.connectorPermissions(id ?? ""),
    queryFn: () => api<ConnectorPermissions>(`/connectors/${encodeURIComponent(id ?? "")}/permissions`),
    enabled: Boolean(id) && enabled,
  });
}

export function useDocuments(knowledgeBaseId: string, filter?: DocumentFilter) {
  const folderId = filter?.folderId ?? "";
  const tagIds = filter?.tagIds ?? [];
  return useInfiniteQuery({
    queryKey: queryKeys.documents(knowledgeBaseId, filter),
    queryFn: ({ pageParam }) => {
      const params = new URLSearchParams({ limit: "50" });
      if (folderId) params.set("folder_id", folderId);
      if (tagIds.length > 0) params.set("tag_ids", tagIds.join(","));
      if (pageParam) params.set("cursor", pageParam);
      return api<DocumentPage>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents?${params.toString()}`);
    },
    initialPageParam: "",
    getNextPageParam: (last) => (last.hasMore ? last.nextCursor : undefined),
    refetchInterval: (query) => {
      const items = query.state.data?.pages.flatMap((page) => page.items) ?? [];
      return items.some((item) => !terminalVersionStatuses.has(item.version.status)) ? 1500 : false;
    },
  });
}

export function useFolders(knowledgeBaseId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.folders(knowledgeBaseId),
    queryFn: () => api<FolderList>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/folders`),
    select: (data) => data.items ?? [],
    enabled: Boolean(knowledgeBaseId) && enabled,
  });
}

export function useTags(knowledgeBaseId: string) {
  return useQuery({
    queryKey: queryKeys.tags(knowledgeBaseId),
    queryFn: () => api<TagList>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tags`),
    select: (data) => data.items,
    enabled: Boolean(knowledgeBaseId),
  });
}

export function useDocumentStatus(documentId: string | undefined) {
  return useQuery({
    queryKey: queryKeys.documentStatus(documentId ?? ""),
    queryFn: () => api<DocumentStatus>(`/documents/${encodeURIComponent(documentId ?? "")}/status`),
    enabled: Boolean(documentId),
    refetchInterval: (query) => {
      const status = query.state.data;
      if (!status || status.contentReady || status.version.status === "FAILED" || status.version.status === "CANCELLED") return false;
      return 1500;
    },
  });
}

export function useDocumentVersions(documentId: string | undefined) {
  return useQuery({
    queryKey: queryKeys.documentVersions(documentId ?? ""),
    queryFn: () => api<DocumentVersionPage>(`/documents/${encodeURIComponent(documentId ?? "")}/versions`),
    enabled: Boolean(documentId),
  });
}

export function useDocumentIndexEstimate(documentId: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.documentIndexEstimate(documentId ?? ""),
    queryFn: () => api<DocumentIndexEstimate>(`/documents/${encodeURIComponent(documentId ?? "")}/index-estimate`),
    enabled: Boolean(documentId) && enabled,
  });
}

export function useDocumentOCRReview(documentId: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.documentOCRReview(documentId ?? ""),
    queryFn: () => api<DocumentOCRReview>(`/documents/${encodeURIComponent(documentId ?? "")}/ocr-review`),
    enabled: Boolean(documentId) && enabled,
  });
}

export function useDocumentContent(documentId: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.documentContent(documentId ?? ""),
    queryFn: () => api<DocumentPreview>(`/documents/${encodeURIComponent(documentId ?? "")}/content`),
    enabled: Boolean(documentId) && enabled,
  });
}

export function useChunks(documentId: string | undefined, enabled: boolean) {
  return useInfiniteQuery({
    queryKey: queryKeys.chunks(documentId ?? ""),
    queryFn: ({ pageParam }) => api<ChunkPage>(`/documents/${encodeURIComponent(documentId ?? "")}/chunks?limit=50${pageParam > 0 ? `&cursor=${encodeURIComponent(String(pageParam))}` : ""}`),
    initialPageParam: 0,
    getNextPageParam: (last) => (last.hasMore ? last.nextCursor : undefined),
    enabled: Boolean(documentId) && enabled,
  });
}

export function useChunk(chunkId: string | undefined, revision?: number) {
  const rev = revision && revision > 0 ? revision : undefined;
  return useQuery({
    queryKey: queryKeys.chunk(chunkId ?? "", rev),
    queryFn: () => api<ChunkView>(`/chunks/${encodeURIComponent(chunkId ?? "")}${rev ? `?revision=${encodeURIComponent(String(rev))}` : ""}`),
    enabled: Boolean(chunkId),
  });
}

export function useChunkRevisions(chunkId: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: queryKeys.chunkRevisions(chunkId ?? ""),
    queryFn: () => api<ChunkRevisionPage>(`/chunks/${encodeURIComponent(chunkId ?? "")}/revisions`),
    enabled: Boolean(chunkId) && enabled,
  });
}

export function useConversations() {
  return useQuery({
    queryKey: queryKeys.conversations,
    queryFn: () => api<{ items: Conversation[] }>("/sessions"),
    select: (data) => data.items,
  });
}

export function useMessages(conversationId: string | undefined) {
  return useQuery({
    queryKey: queryKeys.messages(conversationId ?? ""),
    queryFn: () => api<{ items: MessageView[] }>(`/sessions/${encodeURIComponent(conversationId ?? "")}/messages`),
    select: (data) => data.items,
    enabled: Boolean(conversationId),
  });
}

export function useAPIKeys() {
  return useQuery({
    queryKey: queryKeys.apiKeys,
    queryFn: () => api<{ items: APIKeyView[] }>("/api-keys"),
    select: (data) => data.items,
  });
}

export function useDeadLetters() {
  return useQuery({
    queryKey: queryKeys.deadLetters,
    queryFn: () => api<{ items: DeadLetter[] }>("/ops/dead-letters?limit=20"),
    select: (data) => data.items,
  });
}

export function useOpsMetrics() {
  return useQuery({ queryKey: queryKeys.metrics, queryFn: () => api<OpsMetrics>("/ops/metrics") });
}

export function usePresets() {
  return useQuery({ queryKey: queryKeys.presets, queryFn: () => api<{ items: PresetSummary[] }>("/presets") });
}

export function useOpsQuality() {
  return useQuery({ queryKey: queryKeys.quality, queryFn: () => api<RetrievalQualitySummary>("/ops/quality?days=30") });
}

export function useTenantOverview(enabled = true) {
  return useQuery({
    queryKey: queryKeys.tenantOverview,
    queryFn: () => api<TenantOverview>("/tenant"),
    enabled,
  });
}

export function useTenantQuota(enabled = true) {
  return useQuery({
    queryKey: queryKeys.tenantQuota,
    queryFn: () => api<TenantQuota>("/tenant/quota"),
    enabled,
  });
}

export function useTenantConfiguration(enabled = true) {
  return useQuery({
    queryKey: queryKeys.tenantConfig,
    queryFn: () => api<TenantConfiguration>("/tenant/config"),
    enabled,
  });
}

// The health endpoint probes model endpoints, so it is fetched on demand and
// refreshed explicitly rather than on a short polling interval.
export function useConfigHealth(enabled = true) {
  return useQuery({
    queryKey: queryKeys.configHealth,
    queryFn: () => api<ConfigHealth>("/tenant/config/health"),
    enabled,
    staleTime: 0,
  });
}

export function useTenantMembers(enabled = true) {
  return useQuery({
    queryKey: queryKeys.tenantMembers,
    queryFn: () => api<{ items: TenantMember[] }>("/tenant/members"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useAuditEvents(filters: AuditFilters, enabled = true) {
  return useQuery({
    queryKey: queryKeys.audit(filters),
    queryFn: () => {
      const params = new URLSearchParams();
      if (filters.actorId) params.set("actorId", filters.actorId);
      if (filters.action) params.set("action", filters.action);
      if (filters.resourceType) params.set("resourceType", filters.resourceType);
      if (filters.allowed) params.set("allowed", filters.allowed);
      params.set("limit", String(filters.limit ?? 20));
      params.set("offset", String(filters.offset ?? 0));
      return api<{ items: AuditEvent[]; total: number; limit: number; offset: number }>(`/audit?${params.toString()}`);
    },
    enabled,
  });
}

// B13 model catalog: the merged view feeds knowledge-base settings, the
// provider list feeds the tenant admin surface.
export function useModelCatalog(enabled = true) {
  return useQuery({
    queryKey: queryKeys.modelCatalog,
    queryFn: () => api<ModelCatalog>("/models/catalog"),
    select: (data) => data.items,
    enabled,
  });
}

export function useModelProviders(enabled = true) {
  return useQuery({
    queryKey: queryKeys.modelProviders,
    queryFn: () => api<ModelProviderList>("/models/providers"),
    select: (data) => data.items,
    enabled,
  });
}

export function useVisionModelSetting(enabled = true) {
  return useQuery({
    queryKey: queryKeys.visionModel,
    queryFn: () => api<VisionModelSetting>("/models/vision"),
    enabled,
  });
}

export function useSCIMTokens(enabled = true) {
  return useQuery({
    queryKey: queryKeys.scimTokens,
    queryFn: () => api<{ items: SCIMTokenView[] }>("/scim/tokens"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useMCPConnections(days = 30, enabled = true) {
  return useQuery({
    queryKey: queryKeys.mcpConnections(days),
    queryFn: () => api<MCPConnectionsResponse>(`/ops/mcp/connections?days=${encodeURIComponent(String(days))}`),
    enabled,
  });
}

export function useModelUsageSummary(days = 30, knowledgeBaseId = "", enabled = true) {
  return useQuery({
    queryKey: queryKeys.modelUsage(days, knowledgeBaseId),
    queryFn: () => {
      const params = new URLSearchParams();
      params.set("days", String(days));
      if (knowledgeBaseId) params.set("knowledgeBaseId", knowledgeBaseId);
      return api<ModelUsageSummaryResponse>(`/ops/model-usage?${params.toString()}`);
    },
    enabled,
  });
}

export function useModelBudgets(enabled = true) {
  return useQuery({
    queryKey: queryKeys.modelBudgets,
    queryFn: () => api<ModelBudgetPolicyList>("/ops/model-budgets"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useMCPInvocations(filters: MCPInvocationFilters, enabled = true) {
  return useQuery({
    queryKey: queryKeys.mcpInvocations(filters),
    queryFn: () => {
      const params = new URLSearchParams();
      if (filters.apiKeyId) params.set("apiKeyId", filters.apiKeyId);
      if (filters.tool) params.set("tool", filters.tool);
      if (filters.outcome) params.set("outcome", filters.outcome);
      params.set("limit", String(filters.limit ?? 30));
      params.set("offset", String(filters.offset ?? 0));
      return api<MCPInvocationPage>(`/ops/mcp/invocations?${params.toString()}`);
    },
    enabled,
  });
}

export function useAccessReviewFindings(inactiveDays = 90, enabled = true) {
  return useQuery({
    queryKey: queryKeys.accessReviewFindings(inactiveDays),
    queryFn: () => api<AccessReviewFindingsResponse>(`/access-reviews/findings?inactiveDays=${encodeURIComponent(String(inactiveDays))}`),
    enabled,
  });
}

export function useAccessReviewCampaigns(enabled = true) {
  return useQuery({
    queryKey: queryKeys.accessReviewCampaigns,
    queryFn: () => api<{ items: AccessReviewCampaign[] }>("/access-reviews"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useAccessReviewCampaignDetail(id: string | null, enabled = true) {
  return useQuery({
    queryKey: queryKeys.accessReviewCampaign(id ?? ""),
    queryFn: () => api<AccessReviewCampaignDetail>(`/access-reviews/${encodeURIComponent(id ?? "")}`),
    enabled: Boolean(id) && enabled,
  });
}

export function useLegalHolds(enabled = true) {
  return useQuery({
    queryKey: queryKeys.legalHolds,
    queryFn: () => api<{ items: LegalHold[] }>("/legal-holds"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useRetentionPolicies(enabled = true) {
  return useQuery({
    queryKey: queryKeys.retentionPolicies,
    queryFn: () => api<{ items: RetentionPolicy[] }>("/retention-policies"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useEDiscoveryExports(enabled = true) {
  return useQuery({
    queryKey: queryKeys.ediscoveryExports,
    queryFn: () => api<{ items: EDiscoveryExport[] }>("/ediscovery/exports"),
    select: (data) => data.items ?? [],
    enabled,
    refetchInterval: (query) => {
      const rows = query.state.data?.items ?? [];
      return rows.some((row) => row.status === "QUEUED" || row.status === "RUNNING") ? 2500 : false;
    },
  });
}

export function useComplianceStatus(enabled = true) {
  return useQuery({
    queryKey: queryKeys.complianceStatus,
    queryFn: () => api<ComplianceStatus>("/compliance/status"),
    enabled,
  });
}

export function useDLPPolicies(enabled = true) {
  return useQuery({
    queryKey: queryKeys.dlpPolicies,
    queryFn: () => api<{ items: DLPPolicy[] }>("/compliance/dlp-policies"),
    select: (data) => data.items ?? [],
    enabled,
  });
}

export function useEgressPolicy(enabled = true) {
  return useQuery({
    queryKey: queryKeys.egressPolicy,
    queryFn: () => api<EgressPolicy>("/compliance/egress-policy"),
    enabled,
  });
}
