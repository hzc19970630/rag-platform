import {
  Alert, App, AutoComplete, Button, Card, Descriptions, Divider, Empty, Flex, Form, Input, InputNumber,
  List, Modal, Popconfirm, Select, Space, Switch, Tag, Typography,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../api/client";
import {
  queryKeys,
  useConnectorPermissions,
  useConnectorRuns,
  useConnectors,
  useConnectorTypes,
  useDepartments,
  useFolders,
  useIdentityGroups,
  useTenantMembers,
} from "../../api/hooks";
import type {
  ACLMappingConfig,
  Connector,
  ConnectorConfig,
  ConnectorCreateRequest,
  ConnectorRun,
  ConnectorTestResult,
  ConnectorTypeInfo,
  ConnectorUpdateRequest,
  CredentialInput,
  ExternalACLRule,
  Folder,
  ManagedFolderGrant,
  PathACLRule,
} from "../../api/types";
import { FOLDER_ROOT } from "../../components/FolderTree";
import { FolderTreeSelect } from "../../components/FolderTreeSelect";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { StatusBadge } from "../../components/StatusBadge";
import { usePermissions } from "../../session";
import {
  ACL_MODE_VALUES,
  CONNECTOR_TYPE_VALUES,
  aclModeLabel,
  connectorTypeLabel,
  roleLabel,
} from "../../utils/enums";
import { formatTime } from "../../utils/format";

type Props = {
  knowledgeBaseId: string;
  knowledgeBaseName?: string;
  canOperate: boolean;
};

type ACLMode = (typeof ACL_MODE_VALUES)[number];
type DMSPreset = "generic_rest" | "weaver_oa" | "landray_oa" | "documentum_rest";
type CredentialChoice = "keep" | "none" | "bearer" | "basic" | "header" | "s3_static";
type PrincipalType = "user" | "department" | "group";

const BUILTIN_CONNECTOR_SET = new Set<string>(CONNECTOR_TYPE_VALUES);
const DMS_PRESETS: DMSPreset[] = ["generic_rest", "weaver_oa", "landray_oa", "documentum_rest"];
const CREDENTIAL_ORDER: CredentialChoice[] = ["none", "bearer", "basic", "header", "s3_static"];

type ACLRuleFormRow = {
  externalKey?: string;
  principalType?: PrincipalType;
  principalId?: string;
  role?: "viewer" | "editor";
};

type PathRuleFormRow = {
  pathPrefix?: string;
  externalKeysCsv?: string;
};

type FormState = {
  name: string;
  type: string;
  enabled: boolean;
  syncIntervalSeconds: number;
  requestsPerSecond: number;
  maxItemsPerRun: number;
  targetFolderId: string;
  targetTagNames: string;
  // http_manifest
  manifestUrl: string;
  // s3
  s3Endpoint: string;
  s3Region: string;
  s3Bucket: string;
  s3Prefix: string;
  s3UseTls: boolean;
  s3ForcePathStyle: boolean;
  s3IncludeExtensions: string;
  s3ExcludePrefixes: string;
  s3SkipUnsupportedFiles: boolean;
  // enterprise_dms
  dmsPreset: DMSPreset;
  dmsBaseUrl: string;
  dmsListPath: string;
  dmsPaginationMode: string;
  dmsPageSize: number;
  dmsMaxPages: number;
  dmsDownloadUrlTemplate: string;
  // webdav
  webdavBaseUrl: string;
  webdavRootPath: string;
  webdavMaxDepth: number;
  webdavIncludeExtensions: string;
  webdavExcludePrefixes: string;
  webdavSkipUnsupportedFiles: boolean;
  // external plugin
  pluginConfigJson: string;
  // D4 ACL mapping
  aclMode: ACLMode;
  aclDefaultRole: "viewer" | "editor";
  aclAutoMatchExternalKeys: boolean;
  aclAllowEmailAutoMatch: boolean;
  aclFallbackToDefaultAcl: boolean;
  aclRules: ACLRuleFormRow[];
  aclPathRules: PathRuleFormRow[];
  // write-only credential
  credentialChoice: CredentialChoice;
  credToken: string;
  credUsername: string;
  credPassword: string;
  credHeaderName: string;
  credAccessKey: string;
  credSecretKey: string;
  credSessionToken: string;
};

function parseCSVList(raw?: string): string[] | undefined {
  if (!raw) return undefined;
  const items = raw
    .split(",")
    .map((entry) => entry.trim())
    .filter(Boolean);
  return items.length > 0 ? items : undefined;
}

function joinCSVList(items?: string[]): string {
  return items && items.length > 0 ? items.join(", ") : "";
}

function parsePluginConfigObject(raw?: string): Record<string, unknown> | undefined {
  const trimmed = (raw ?? "").trim();
  if (!trimmed) return undefined;
  const parsed: unknown = JSON.parse(trimmed);
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("pluginConfig must be a JSON object");
  }
  return parsed as Record<string, unknown>;
}

function normalizeACLMode(raw?: string): ACLMode {
  if (raw === "external_group_mapping" || raw === "source_item_acl") return raw;
  return "knowledge_base";
}

function defaultFormState(connector?: Connector): FormState {
  const cfg = connector?.config;
  const type = connector?.type || "http_manifest";
  const defaultCred: CredentialChoice = connector
    ? (connector.hasCredential ? "keep" : "none")
    : (type === "s3" ? "s3_static" : "none");
  const aclMapping = cfg?.aclMapping;

  return {
    name: connector?.name ?? "",
    type,
    enabled: connector?.enabled ?? true,
    syncIntervalSeconds: connector?.syncIntervalSeconds ?? 3600,
    requestsPerSecond: cfg?.requestsPerSecond ?? 5,
    maxItemsPerRun: cfg?.maxItemsPerRun ?? 1000,
    targetFolderId: cfg?.targetFolderId || FOLDER_ROOT,
    targetTagNames: joinCSVList(cfg?.targetTagNames),
    manifestUrl: cfg?.manifestUrl ?? "",
    s3Endpoint: cfg?.s3?.endpoint ?? "",
    s3Region: cfg?.s3?.region ?? "us-east-1",
    s3Bucket: cfg?.s3?.bucket ?? "",
    s3Prefix: cfg?.s3?.prefix ?? "",
    s3UseTls: cfg?.s3?.useTls ?? true,
    s3ForcePathStyle: cfg?.s3?.forcePathStyle ?? true,
    s3IncludeExtensions: joinCSVList(cfg?.s3?.includeExtensions),
    s3ExcludePrefixes: joinCSVList(cfg?.s3?.excludePrefixes),
    s3SkipUnsupportedFiles: cfg?.s3?.skipUnsupportedFiles ?? true,
    dmsPreset: (cfg?.enterpriseDms?.preset as DMSPreset) || "generic_rest",
    dmsBaseUrl: cfg?.enterpriseDms?.baseUrl ?? "",
    dmsListPath: cfg?.enterpriseDms?.listPath ?? "/api/documents",
    dmsPaginationMode: cfg?.enterpriseDms?.paginationMode ?? "cursor",
    dmsPageSize: cfg?.enterpriseDms?.pageSize ?? 100,
    dmsMaxPages: cfg?.enterpriseDms?.maxPages ?? 50,
    dmsDownloadUrlTemplate: cfg?.enterpriseDms?.downloadUrlTemplate ?? "",
    webdavBaseUrl: cfg?.webdav?.baseUrl ?? "",
    webdavRootPath: cfg?.webdav?.rootPath ?? "/",
    webdavMaxDepth: cfg?.webdav?.maxDepth ?? 8,
    webdavIncludeExtensions: joinCSVList(cfg?.webdav?.includeExtensions),
    webdavExcludePrefixes: joinCSVList(cfg?.webdav?.excludePrefixes),
    webdavSkipUnsupportedFiles: cfg?.webdav?.skipUnsupportedFiles ?? true,
    pluginConfigJson: cfg?.pluginConfig && Object.keys(cfg.pluginConfig).length > 0
      ? JSON.stringify(cfg.pluginConfig, null, 2)
      : "",
    aclMode: normalizeACLMode(cfg?.aclMode),
    aclDefaultRole: aclMapping?.defaultRole === "editor" ? "editor" : "viewer",
    aclAutoMatchExternalKeys: aclMapping?.autoMatchExternalKeys ?? true,
    aclAllowEmailAutoMatch: aclMapping?.allowEmailAutoMatch ?? false,
    aclFallbackToDefaultAcl: aclMapping?.fallbackToDefaultAcl ?? false,
    aclRules: (aclMapping?.rules ?? []).map((rule) => ({
      externalKey: rule.externalKey ?? "",
      principalType: (rule.principalType as PrincipalType) || "department",
      principalId: rule.principalId ?? "",
      role: rule.role === "editor" ? "editor" : "viewer",
    })),
    aclPathRules: (aclMapping?.pathRules ?? []).map((rule) => ({
      pathPrefix: rule.pathPrefix ?? "",
      externalKeysCsv: joinCSVList(rule.externalKeys),
    })),
    credentialChoice: defaultCred,
    credToken: "",
    credUsername: "",
    credPassword: "",
    credHeaderName: "X-API-Key",
    credAccessKey: "",
    credSecretKey: "",
    credSessionToken: "",
  };
}

function buildACLMapping(values: FormState): ACLMappingConfig | undefined {
  if (values.aclMode === "knowledge_base") return undefined;
  const rules: ExternalACLRule[] = (values.aclRules ?? [])
    .map((row) => ({
      externalKey: (row.externalKey ?? "").trim(),
      principalType: (row.principalType || "department") as PrincipalType,
      principalId: (row.principalId ?? "").trim(),
      ...(values.aclMode === "external_group_mapping" ? { role: row.role || "viewer" } : {}),
    }))
    .filter((row) => row.externalKey.length > 0 && row.principalId.length > 0);

  const pathRules: PathACLRule[] = (values.aclPathRules ?? [])
    .map((row) => ({
      pathPrefix: (row.pathPrefix ?? "").trim(),
      externalKeys: parseCSVList(row.externalKeysCsv),
    }))
    .filter((row) => row.pathPrefix.length > 0 && (row.externalKeys?.length ?? 0) > 0);

  return {
    ...(values.aclMode === "external_group_mapping" ? { defaultRole: values.aclDefaultRole } : {}),
    autoMatchExternalKeys: values.aclAutoMatchExternalKeys,
    allowEmailAutoMatch: values.aclAllowEmailAutoMatch,
    fallbackToDefaultAcl: values.aclFallbackToDefaultAcl,
    ...(rules.length > 0 ? { rules } : {}),
    ...(pathRules.length > 0 ? { pathRules } : {}),
  };
}

function buildConnectorConfig(values: FormState): ConnectorConfig {
  const targetFolderId = values.targetFolderId && values.targetFolderId !== FOLDER_ROOT
    ? values.targetFolderId
    : undefined;
  const targetTagNames = parseCSVList(values.targetTagNames);
  const aclMapping = buildACLMapping(values);
  const base: ConnectorConfig = {
    requestsPerSecond: values.requestsPerSecond || undefined,
    maxItemsPerRun: values.maxItemsPerRun || undefined,
    targetFolderId,
    targetTagNames: targetTagNames && targetTagNames.length > 0 ? targetTagNames : undefined,
    aclMode: values.aclMode,
    ...(aclMapping ? { aclMapping } : {}),
  };
  switch (values.type) {
    case "http_manifest":
      return {
        ...base,
        manifestUrl: values.manifestUrl.trim(),
      };
    case "s3":
      return {
        ...base,
        s3: {
          endpoint: values.s3Endpoint.trim(),
          region: values.s3Region.trim() || undefined,
          bucket: values.s3Bucket.trim(),
          prefix: values.s3Prefix.trim() || undefined,
          useTls: values.s3UseTls,
          forcePathStyle: values.s3ForcePathStyle,
          includeExtensions: parseCSVList(values.s3IncludeExtensions),
          excludePrefixes: parseCSVList(values.s3ExcludePrefixes),
          skipUnsupportedFiles: values.s3SkipUnsupportedFiles,
        },
      };
    case "enterprise_dms":
      return {
        ...base,
        enterpriseDms: {
          preset: values.dmsPreset,
          baseUrl: values.dmsBaseUrl.trim(),
          listPath: values.dmsListPath.trim() || undefined,
          paginationMode: values.dmsPaginationMode || undefined,
          pageSize: values.dmsPageSize || undefined,
          maxPages: values.dmsMaxPages || undefined,
          downloadUrlTemplate: values.dmsDownloadUrlTemplate.trim() || undefined,
        },
      };
    case "webdav":
      return {
        ...base,
        webdav: {
          baseUrl: values.webdavBaseUrl.trim(),
          rootPath: values.webdavRootPath.trim() || "/",
          maxDepth: values.webdavMaxDepth || undefined,
          includeExtensions: parseCSVList(values.webdavIncludeExtensions),
          excludePrefixes: parseCSVList(values.webdavExcludePrefixes),
          skipUnsupportedFiles: values.webdavSkipUnsupportedFiles,
        },
      };
    default: {
      const pluginConfig = parsePluginConfigObject(values.pluginConfigJson);
      return {
        ...base,
        ...(pluginConfig ? { pluginConfig } : {}),
      };
    }
  }
}

function buildCredentialInput(values: FormState): CredentialInput | undefined {
  switch (values.credentialChoice) {
    case "keep":
      return undefined;
    case "none":
      return { type: "none" };
    case "bearer":
      return { type: "bearer", token: values.credToken.trim() };
    case "basic":
      return { type: "basic", username: values.credUsername.trim(), password: values.credPassword };
    case "header":
      return { type: "header", headerName: values.credHeaderName.trim(), token: values.credToken.trim() };
    case "s3_static":
      return {
        type: "s3_static",
        accessKey: values.credAccessKey.trim(),
        secretKey: values.credSecretKey,
        sessionToken: values.credSessionToken.trim() || undefined,
      };
    default:
      return undefined;
  }
}

function connectorEndpointSummary(connector: Connector, typeInfo?: ConnectorTypeInfo): string {
  const cfg = connector.config;
  switch (connector.type) {
    case "http_manifest":
      return cfg?.manifestUrl || "-";
    case "s3": {
      const s3 = cfg?.s3;
      if (!s3) return "-";
      const prefix = s3.prefix ? `/${s3.prefix.replace(/^\/+/, "")}` : "";
      return `s3://${s3.bucket ?? ""}${prefix} (${s3.endpoint ?? ""})`;
    }
    case "enterprise_dms": {
      const dms = cfg?.enterpriseDms;
      if (!dms) return "-";
      const base = (dms.baseUrl ?? "").replace(/\/+$/, "");
      const path = dms.listPath ?? "";
      return `${base}${path}`;
    }
    case "webdav": {
      const dav = cfg?.webdav;
      if (!dav) return "-";
      const base = (dav.baseUrl ?? "").replace(/\/+$/, "");
      const root = dav.rootPath ?? "/";
      return `${base}${root}`;
    }
    default: {
      if (cfg?.pluginConfig && Object.keys(cfg.pluginConfig).length > 0) {
        const serialized = JSON.stringify(cfg.pluginConfig);
        return serialized.length > 120 ? `${serialized.slice(0, 117)}...` : serialized;
      }
      return typeInfo?.displayName || connector.type;
    }
  }
}

export function DataSourceSettings({ knowledgeBaseId, knowledgeBaseName, canOperate }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const connectors = useConnectors(knowledgeBaseId);
  const connectorTypesQuery = useConnectorTypes();
  const foldersQuery = useFolders(knowledgeBaseId);
  const folders = foldersQuery.data ?? [];

  const [syncing, setSyncing] = useState("");
  const [testing, setTesting] = useState("");
  const [toggling, setToggling] = useState("");
  const [deleting, setDeleting] = useState("");
  const [testResults, setTestResults] = useState<Record<string, ConnectorTestResult>>({});
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Connector | undefined>(undefined);
  const [permissionsTarget, setPermissionsTarget] = useState<Connector | undefined>(undefined);

  // Synthesize built-in fallback list so offline mocks or transient errors never hide built-ins.
  const connectorTypes = useMemo<ConnectorTypeInfo[]>(() => {
    const remote = connectorTypesQuery.data ?? [];
    if (remote.length > 0) return remote;
    return CONNECTOR_TYPE_VALUES.map((type) => ({
      type,
      displayName: connectorTypeLabel(t, type),
      builtin: true,
      supportsSourceAcl: true,
      supportedCredentialTypes: type === "s3" ? ["none", "s3_static"] : ["none", "bearer", "basic", "header"],
    }));
  }, [connectorTypesQuery.data, t]);

  // O(T) lookup map so rendering N cards is O(N + T).
  const typeInfoByKey = useMemo(() => {
    const map = new Map<string, ConnectorTypeInfo>();
    for (const info of connectorTypes) {
      map.set(info.type, info);
    }
    return map;
  }, [connectorTypes]);

  // Build folder name lookup once in O(F) so rendering N connector cards is O(N + F).
  const folderNameById = useMemo(() => {
    const map = new Map<string, string>();
    for (const folder of folders) {
      map.set(folder.id, folder.name);
    }
    return map;
  }, [folders]);

  if (connectors.isLoading) return <LoadingBlock />;
  if (connectors.error) return <QueryFallback error={connectors.error} retry={() => void connectors.refetch()} />;
  const rows = connectors.data ?? [];

  async function sync(connector: Connector) {
    if (syncing) return;
    setSyncing(connector.id);
    try {
      await api(`/connectors/${connector.id}/sync`, { method: "POST" });
      message.success(t("dataSource.syncStarted"));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.connectorRuns(connector.id) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.connectorPermissions(connector.id) }),
      ]);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.syncFailed"));
    } finally {
      setSyncing("");
    }
  }

  async function testConnection(connector: Connector) {
    if (testing) return;
    setTesting(connector.id);
    try {
      const result = await api<ConnectorTestResult>(`/connectors/${connector.id}/test`, { method: "POST" });
      setTestResults((prev) => ({ ...prev, [connector.id]: result }));
      if (result.ok) {
        message.success(t("dataSource.testPassed", { latency: result.latencyMs, count: result.sampleCount }));
      } else {
        message.error(t("dataSource.testFailed", { message: result.message || "-" }));
      }
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.testRequestFailed"));
    } finally {
      setTesting("");
    }
  }

  async function toggleEnabled(connector: Connector) {
    if (toggling) return;
    setToggling(connector.id);
    try {
      const payload: ConnectorUpdateRequest = { enabled: !connector.enabled };
      await api(`/connectors/${connector.id}`, { method: "PATCH", body: JSON.stringify(payload) });
      message.success(t("dataSource.toggleSuccess"));
      await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.toggleFailed"));
    } finally {
      setToggling("");
    }
  }

  async function removeConnector(connector: Connector) {
    if (deleting) return;
    setDeleting(connector.id);
    try {
      await api(`/connectors/${connector.id}`, { method: "DELETE" });
      message.success(t("dataSource.deleteSuccess"));
      await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.deleteFailed"));
    } finally {
      setDeleting("");
    }
  }

  function openCreate() {
    setEditing(undefined);
    setModalOpen(true);
  }

  function openEdit(connector: Connector) {
    setEditing(connector);
    setModalOpen(true);
  }

  return (
    <div className="settings-section">
      {!canOperate && <Alert type="info" showIcon message={t("dataSource.readOnlyHint")} className="settings-alert" />}
      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("dataSource.title")}</Typography.Title>
            <Typography.Text type="secondary">{t("dataSource.hint")}</Typography.Text>
          </div>
          <Space>
            {canOperate && (
              <Button type="primary" size="small" onClick={openCreate}>
                {t("dataSource.add")}
              </Button>
            )}
            <Button size="small" loading={connectors.isFetching} onClick={() => void connectors.refetch()}>
              {t("common.refresh")}
            </Button>
          </Space>
        </header>
        {rows.length === 0
          ? <Empty description={t("dataSource.empty")} />
          : (
            <Flex vertical gap={12}>
              {rows.map((connector) => (
                <ConnectorCard
                  key={connector.id}
                  connector={connector}
                  typeInfo={typeInfoByKey.get(connector.type)}
                  targetFolderName={connector.config?.targetFolderId ? folderNameById.get(connector.config.targetFolderId) : undefined}
                  canOperate={canOperate}
                  syncing={syncing === connector.id}
                  testing={testing === connector.id}
                  toggling={toggling === connector.id}
                  deleting={deleting === connector.id}
                  testResult={testResults[connector.id]}
                  onSync={() => void sync(connector)}
                  onTest={() => void testConnection(connector)}
                  onPermissions={() => setPermissionsTarget(connector)}
                  onEdit={() => openEdit(connector)}
                  onToggle={() => void toggleEnabled(connector)}
                  onDelete={() => void removeConnector(connector)}
                />
              ))}
            </Flex>
          )}
      </section>

      <ConnectorFormModal
        open={modalOpen}
        knowledgeBaseId={knowledgeBaseId}
        knowledgeBaseName={knowledgeBaseName || t("dataSource.targetFolderRoot")}
        folders={folders}
        connectorTypes={connectorTypes}
        typeInfoByKey={typeInfoByKey}
        connector={editing}
        onClose={() => setModalOpen(false)}
        onSaved={async () => {
          setModalOpen(false);
          await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
          if (editing) {
            await queryClient.invalidateQueries({ queryKey: queryKeys.connectorPermissions(editing.id) });
          }
        }}
      />

      <ConnectorPermissionsModal
        connector={permissionsTarget}
        folderNameById={folderNameById}
        onClose={() => setPermissionsTarget(undefined)}
      />
    </div>
  );
}

type CardProps = {
  connector: Connector;
  typeInfo?: ConnectorTypeInfo;
  targetFolderName?: string;
  canOperate: boolean;
  syncing: boolean;
  testing: boolean;
  toggling: boolean;
  deleting: boolean;
  testResult?: ConnectorTestResult;
  onSync: () => void;
  onTest: () => void;
  onPermissions: () => void;
  onEdit: () => void;
  onToggle: () => void;
  onDelete: () => void;
};

function ConnectorCard({
  connector,
  typeInfo,
  targetFolderName,
  canOperate,
  syncing,
  testing,
  toggling,
  deleting,
  testResult,
  onSync,
  onTest,
  onPermissions,
  onEdit,
  onToggle,
  onDelete,
}: CardProps) {
  const { t } = useTranslation();
  const runs = useConnectorRuns(connector.id);
  const connectorRuns = runs.data ?? [];
  const dmsPreset = connector.type === "enterprise_dms" ? connector.config?.enterpriseDms?.preset : undefined;
  const isExternalPlugin = typeInfo ? !typeInfo.builtin : !BUILTIN_CONNECTOR_SET.has(connector.type);
  const typeLabel = isExternalPlugin
    ? (typeInfo?.displayName || connector.type)
    : connectorTypeLabel(t, connector.type);
  const aclMode = normalizeACLMode(connector.config?.aclMode);

  return (
    <Card size="small" className="connector-card">
      <Flex justify="space-between" align="flex-start" gap={12} wrap="wrap">
        <div>
          <Space size={8} wrap>
            <Typography.Text strong>{connector.name}</Typography.Text>
            <Tag>{typeLabel}</Tag>
            {isExternalPlugin && <Tag color="magenta">{t("dataSource.externalPluginBadge")}</Tag>}
            {dmsPreset && <Tag color="purple">{t(`dataSource.dmsPresets.${dmsPreset}`, { defaultValue: dmsPreset })}</Tag>}
            {aclMode !== "knowledge_base" && (
              <Tag color={aclMode === "source_item_acl" ? "volcano" : "cyan"}>
                {aclModeLabel(t, aclMode)}
              </Tag>
            )}
            <Tag color={connector.enabled ? "green" : "default"}>{connector.enabled ? t("common.enabled") : t("common.disabled")}</Tag>
            {connector.hasCredential && <Tag color="blue">{t("dataSource.credential")}</Tag>}
            {connector.config?.targetFolderId && (
              <Tag color="geekblue">{targetFolderName || connector.config.targetFolderId}</Tag>
            )}
            {(connector.config?.targetTagNames ?? []).map((tagName) => (
              <Tag key={tagName} color="purple">{tagName}</Tag>
            ))}
          </Space>
          <div className="setting-help">
            {t("dataSource.url")}: <code>{connectorEndpointSummary(connector, typeInfo)}</code>
          </div>
          <div className="setting-help">
            {t("dataSource.lastSync")}: {formatTime(connector.lastSyncAt)} · {t("dataSource.interval")}: {connector.syncIntervalSeconds || 0}s
          </div>
        </div>
        <Space wrap size={6}>
          <Button size="small" onClick={onPermissions}>{t("dataSource.permissions")}</Button>
          {canOperate && (
            <>
              <Button size="small" onClick={onTest} loading={testing}>{t("dataSource.test")}</Button>
              <Button size="small" type="primary" onClick={onSync} loading={syncing} disabled={!connector.enabled || syncing}>
                {t("dataSource.sync")}
              </Button>
              <Button size="small" onClick={onEdit}>{t("dataSource.edit")}</Button>
              <Button size="small" onClick={onToggle} loading={toggling}>
                {connector.enabled ? t("dataSource.disable") : t("dataSource.enable")}
              </Button>
              <Popconfirm title={t("dataSource.deleteConfirm")} onConfirm={onDelete}>
                <Button size="small" danger loading={deleting}>{t("dataSource.delete")}</Button>
              </Popconfirm>
            </>
          )}
        </Space>
      </Flex>

      {testResult && (
        <Alert
          style={{ marginTop: 8, marginBottom: 8 }}
          type={testResult.ok ? "success" : "error"}
          showIcon
          message={
            testResult.ok
              ? t("dataSource.testPassed", { latency: testResult.latencyMs, count: testResult.sampleCount })
              : t("dataSource.testFailed", { message: testResult.message || "-" })
          }
        />
      )}

      {runs.error && <Typography.Text type="danger">{runs.error instanceof Error ? runs.error.message : t("common.networkError")}</Typography.Text>}
      {runs.isLoading && <LoadingBlock />}
      {!runs.isLoading && connectorRuns.length === 0 && <Typography.Text type="secondary">{t("dataSource.noRuns")}</Typography.Text>}
      {connectorRuns.length > 0 && (
        <List
          size="small"
          className="connector-runs"
          dataSource={connectorRuns}
          renderItem={(run: ConnectorRun) => (
            <List.Item>
              <Flex justify="space-between" align="center" gap={12} wrap="wrap" className="connector-run-row">
                <Space size={8} wrap>
                  <StatusBadge status={run.status} />
                  <span>{formatTime(run.createdAt)}</span>
                  <span>{t("dataSource.items")}: {run.itemsTotal}</span>
                  {run.itemsCreated > 0 && <Tag color="green">{t("dataSource.created", { count: run.itemsCreated })}</Tag>}
                  {run.itemsUpdated > 0 && <Tag color="blue">{t("dataSource.updated", { count: run.itemsUpdated })}</Tag>}
                  {run.itemsDeleted > 0 && <Tag color="orange">{t("dataSource.deleted", { count: run.itemsDeleted })}</Tag>}
                  {run.itemsSkipped > 0 && <Tag>{t("dataSource.skipped", { count: run.itemsSkipped })}</Tag>}
                  {run.itemsFailed > 0 && <span className="doc-error">{t("dataSource.failed", { count: run.itemsFailed })}</span>}
                </Space>
                {run.errorSummary && <Typography.Text type="danger" className="connector-run-error">{run.errorSummary}</Typography.Text>}
              </Flex>
            </List.Item>
          )}
        />
      )}
    </Card>
  );
}

type PermissionsModalProps = {
  connector?: Connector;
  folderNameById: Map<string, string>;
  onClose: () => void;
};

function ConnectorPermissionsModal({ connector, folderNameById, onClose }: PermissionsModalProps) {
  const { t } = useTranslation();
  const open = Boolean(connector);
  const query = useConnectorPermissions(connector?.id, open);
  const data = query.data;
  const aclMode = normalizeACLMode(data?.aclMode ?? connector?.config?.aclMode);
  const unmappedKeys = data?.unmappedKeys ?? [];
  const managedGrants = (data?.managedFolderGrants ?? []) as ManagedFolderGrant[];
  const itemSummary = data?.itemAclSummary;

  function principalBadge(type?: string) {
    if (type === "department") return <Tag color="purple">{t("folder.aclPrincipalDepartment")}</Tag>;
    if (type === "group") return <Tag color="geekblue">{t("folder.aclPrincipalGroup")}</Tag>;
    return <Tag>{t("folder.aclPrincipalUser")}</Tag>;
  }

  return (
    <Modal
      open={open}
      title={connector ? t("dataSource.permissionsTitle", { name: connector.name }) : t("dataSource.permissions")}
      onCancel={onClose}
      footer={null}
      width={660}
      destroyOnHidden
    >
      {query.isLoading && <LoadingBlock />}
      {query.error && <QueryFallback error={query.error} retry={() => void query.refetch()} />}
      {data && (
        <Flex vertical gap={14}>
          <Descriptions size="small" column={2} bordered>
            <Descriptions.Item label={t("dataSource.aclMode")}>
              <Tag color={aclMode === "source_item_acl" ? "volcano" : aclMode === "external_group_mapping" ? "cyan" : "default"}>
                {aclModeLabel(t, aclMode)}
              </Tag>
            </Descriptions.Item>
            <Descriptions.Item label={t("dataSource.permissionsAclVersion")}>
              {data.aclVersion ?? 0}
            </Descriptions.Item>
            <Descriptions.Item label={t("dataSource.permissionsEffective")} span={2}>
              {data.effectiveAcl || "-"}
            </Descriptions.Item>
            {data.targetFolderId && (
              <Descriptions.Item label={t("dataSource.targetFolder")} span={2}>
                {folderNameById.get(data.targetFolderId) || data.targetFolderId}
              </Descriptions.Item>
            )}
          </Descriptions>

          {unmappedKeys.length > 0 && (
            <Alert
              type="warning"
              showIcon
              message={t("dataSource.permissionsUnmappedKeysTitle")}
              description={
                <Flex vertical gap={8}>
                  <span>{t("dataSource.permissionsUnmappedKeysHint")}</span>
                  <Space wrap size={4}>
                    {unmappedKeys.map((key) => (
                      <Tag key={key} color="warning">{key}</Tag>
                    ))}
                  </Space>
                </Flex>
              }
            />
          )}

          {aclMode !== "knowledge_base" && unmappedKeys.length === 0 && (
            <Alert type="success" showIcon message={t("dataSource.permissionsNoUnmappedKeys")} />
          )}

          {(aclMode === "external_group_mapping" || managedGrants.length > 0) && (
            <div>
              <Typography.Text strong>{t("dataSource.permissionsManagedGrants")}</Typography.Text>
              {managedGrants.length === 0 ? (
                <div className="setting-help" style={{ marginTop: 6 }}>
                  {t("dataSource.permissionsNoManagedGrants")}
                </div>
              ) : (
                <List
                  size="small"
                  style={{ marginTop: 8 }}
                  bordered
                  dataSource={managedGrants}
                  renderItem={(grant) => (
                    <List.Item>
                      <Flex justify="space-between" align="center" style={{ width: "100%" }} gap={8} wrap="wrap">
                        <Space size={6} wrap>
                          {principalBadge(grant.principalType)}
                          <span>{grant.principalName ? `${grant.principalName} (${grant.principalId})` : grant.principalId}</span>
                          {grant.externalKey && <Tag>← {grant.externalKey}</Tag>}
                        </Space>
                        <Tag color="blue">{roleLabel(t, grant.role)}</Tag>
                      </Flex>
                    </List.Item>
                  )}
                />
              )}
            </div>
          )}

          {(aclMode === "source_item_acl" || itemSummary) && itemSummary && (
            <div>
              <Typography.Text strong>{t("dataSource.permissionsItemSummary")}</Typography.Text>
              <Descriptions size="small" column={2} bordered style={{ marginTop: 8 }}>
                <Descriptions.Item label={t("dataSource.permissionsEnforcedDocs")}>
                  {itemSummary.enforcedDocuments ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsTotalGrants")}>
                  {itemSummary.totalGrants ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsDistinctPrincipals")}>
                  {itemSummary.distinctPrincipals ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsUnmappedDocs")}>
                  <Typography.Text type={(itemSummary.unmappedDocuments ?? 0) > 0 ? "warning" : undefined}>
                    {itemSummary.unmappedDocuments ?? 0}
                  </Typography.Text>
                </Descriptions.Item>
              </Descriptions>
            </div>
          )}
        </Flex>
      )}
    </Modal>
  );
}

type ModalProps = {
  open: boolean;
  knowledgeBaseId: string;
  knowledgeBaseName: string;
  folders: Folder[];
  connectorTypes: ConnectorTypeInfo[];
  typeInfoByKey: Map<string, ConnectorTypeInfo>;
  connector?: Connector;
  onClose: () => void;
  onSaved: () => Promise<void>;
};

function ConnectorFormModal({
  open,
  knowledgeBaseId,
  knowledgeBaseName,
  folders,
  connectorTypes,
  typeInfoByKey,
  connector,
  onClose,
  onSaved,
}: ModalProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const { canAdmin } = usePermissions();
  const [form] = Form.useForm<FormState>();
  const [saving, setSaving] = useState(false);

  const selectedType = Form.useWatch("type", form) ?? "http_manifest";
  const credentialChoice = Form.useWatch("credentialChoice", form) ?? "none";
  const selectedACLMode = Form.useWatch("aclMode", form) ?? "knowledge_base";

  const departmentsQuery = useDepartments(open && selectedACLMode !== "knowledge_base");
  const identityGroupsQuery = useIdentityGroups(open && selectedACLMode !== "knowledge_base");
  const tenantMembersQuery = useTenantMembers(open && canAdmin && selectedACLMode !== "knowledge_base");

  const departmentOptions = useMemo(() => (
    (departmentsQuery.data ?? []).map((dept) => ({
      value: dept.id,
      label: `${"  ".repeat(Math.max(0, dept.depth - 1))}${dept.name} (${dept.memberCount})`,
    }))
  ), [departmentsQuery.data]);

  const groupOptions = useMemo(() => (
    (identityGroupsQuery.data ?? []).map((grp) => ({
      value: grp.id,
      label: `${grp.displayName} (${grp.memberCount})`,
    }))
  ), [identityGroupsQuery.data]);

  const memberOptions = useMemo(() => (
    (tenantMembersQuery.data ?? []).map((member) => ({
      value: member.userId,
      label: member.displayName ? `${member.userId} · ${member.displayName}` : member.userId,
    }))
  ), [tenantMembersQuery.data]);

  const selectedTypeInfo = typeInfoByKey.get(selectedType);
  const isExternalPlugin = !BUILTIN_CONNECTOR_SET.has(selectedType);

  useEffect(() => {
    if (open) {
      form.setFieldsValue(defaultFormState(connector));
    }
  }, [open, connector, form]);

  const typeSelectOptions = useMemo(() => {
    const opts = connectorTypes.map((info) => ({
      value: info.type,
      label: info.builtin
        ? connectorTypeLabel(t, info.type)
        : `${info.displayName || info.type} (${t("dataSource.externalPluginBadge")})`,
    }));
    // Preserve an existing connector's custom type even if its plugin is currently unloaded.
    if (connector && !typeInfoByKey.has(connector.type)) {
      opts.push({
        value: connector.type,
        label: `${connector.type} (${t("dataSource.externalPluginBadge")})`,
      });
    }
    return opts;
  }, [connector, connectorTypes, typeInfoByKey, t]);

  const credentialOptions = useMemo(() => {
    const opts: Array<{ value: CredentialChoice; label: string }> = [];
    if (connector?.hasCredential) {
      opts.push({ value: "keep", label: t("dataSource.credentialTypes.keep") });
    }
    const supported = selectedTypeInfo?.supportedCredentialTypes;
    const allowedSet = supported && supported.length > 0
      ? new Set(supported)
      : new Set(selectedType === "s3" ? ["none", "s3_static"] : ["none", "bearer", "basic", "header"]);
    for (const choice of CREDENTIAL_ORDER) {
      if (allowedSet.has(choice)) {
        opts.push({ value: choice, label: t(`dataSource.credentialTypes.${choice}`) });
      }
    }
    if (opts.length === 0) {
      opts.push({ value: "none", label: t("dataSource.credentialTypes.none") });
    }
    return opts;
  }, [connector?.hasCredential, selectedType, selectedTypeInfo?.supportedCredentialTypes, t]);

  async function handleSubmit() {
    let values: FormState;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    setSaving(true);
    try {
      const config = buildConnectorConfig(values);
      const credential = buildCredentialInput(values);
      if (connector) {
        const body: ConnectorUpdateRequest = {
          name: values.name.trim(),
          enabled: values.enabled,
          syncIntervalSeconds: values.syncIntervalSeconds,
          config,
          ...(credential ? { credential } : {}),
        };
        await api(`/connectors/${connector.id}`, { method: "PATCH", body: JSON.stringify(body) });
      } else {
        const body: ConnectorCreateRequest = {
          name: values.name.trim(),
          type: values.type,
          enabled: values.enabled,
          syncIntervalSeconds: values.syncIntervalSeconds,
          config,
          ...(credential ? { credential } : {}),
        };
        await api(`/knowledge-bases/${knowledgeBaseId}/connectors`, { method: "POST", body: JSON.stringify(body) });
      }
      message.success(t("dataSource.saveSuccess"));
      await onSaved();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.saveFailed"));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Modal
      open={open}
      title={connector ? t("dataSource.editTitle") : t("dataSource.createTitle")}
      onCancel={onClose}
      onOk={() => void handleSubmit()}
      confirmLoading={saving}
      width={720}
      destroyOnHidden
    >
      <Form<FormState>
        form={form}
        layout="vertical"
        initialValues={defaultFormState(connector)}
      >
        <Flex gap={12}>
          <Form.Item
            name="name"
            label={t("dataSource.name")}
            rules={[{ required: true, message: t("dataSource.nameRequired") }]}
            style={{ flex: 2 }}
          >
            <Input placeholder={t("dataSource.namePlaceholder")} />
          </Form.Item>
          <Form.Item name="type" label={t("dataSource.type")} style={{ flex: 1 }}>
            <Select
              disabled={Boolean(connector)}
              options={typeSelectOptions}
              onChange={(nextType: string) => {
                if (!connector) {
                  const nextInfo = typeInfoByKey.get(nextType);
                  const supported = nextInfo?.supportedCredentialTypes ?? [];
                  let nextCred: CredentialChoice = nextType === "s3" ? "s3_static" : "none";
                  if (supported.length > 0 && !supported.includes(nextCred)) {
                    nextCred = (supported[0] as CredentialChoice) || "none";
                  }
                  form.setFieldValue("credentialChoice", nextCred);
                }
              }}
            />
          </Form.Item>
        </Flex>

        {selectedType === "http_manifest" && (
          <Form.Item
            name="manifestUrl"
            label={t("dataSource.manifestUrl")}
            rules={[{ required: true }]}
          >
            <Input placeholder="https://docs.example.com/manifest.json" />
          </Form.Item>
        )}

        {selectedType === "s3" && (
          <>
            <Flex gap={12}>
              <Form.Item name="s3Endpoint" label={t("dataSource.s3Endpoint")} rules={[{ required: true }]} style={{ flex: 2 }}>
                <Input placeholder="https://minio.internal:9000" />
              </Form.Item>
              <Form.Item name="s3Region" label={t("dataSource.s3Region")} style={{ flex: 1 }}>
                <Input placeholder="us-east-1" />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="s3Bucket" label={t("dataSource.s3Bucket")} rules={[{ required: true }]} style={{ flex: 1 }}>
                <Input placeholder="compliance-archive" />
              </Form.Item>
              <Form.Item name="s3Prefix" label={t("dataSource.s3Prefix")} style={{ flex: 1 }}>
                <Input placeholder="policies/2026/" />
              </Form.Item>
            </Flex>
            <Flex gap={24}>
              <Form.Item name="s3UseTls" label={t("dataSource.s3UseTls")} valuePropName="checked">
                <Switch />
              </Form.Item>
              <Form.Item name="s3ForcePathStyle" label={t("dataSource.s3ForcePathStyle")} valuePropName="checked">
                <Switch />
              </Form.Item>
              <Form.Item name="s3SkipUnsupportedFiles" label={t("dataSource.skipUnsupportedFiles")} valuePropName="checked">
                <Switch />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="s3IncludeExtensions" label={t("dataSource.includeExtensions")} style={{ flex: 1 }}>
                <Input placeholder=".pdf, .docx, .md, .txt" />
              </Form.Item>
              <Form.Item name="s3ExcludePrefixes" label={t("dataSource.excludePrefixes")} style={{ flex: 1 }}>
                <Input placeholder="tmp/, archive/old/" />
              </Form.Item>
            </Flex>
          </>
        )}

        {selectedType === "enterprise_dms" && (
          <>
            <Flex gap={12}>
              <Form.Item name="dmsPreset" label={t("dataSource.dmsPreset")} style={{ flex: 1 }}>
                <Select
                  options={DMS_PRESETS.map((preset) => ({
                    value: preset,
                    label: t(`dataSource.dmsPresets.${preset}`),
                  }))}
                />
              </Form.Item>
              <Form.Item name="dmsPaginationMode" label={t("dataSource.dmsPaginationMode")} style={{ flex: 1 }}>
                <Select
                  options={[
                    { value: "cursor", label: "Cursor" },
                    { value: "page", label: "Page" },
                    { value: "offset", label: "Offset" },
                  ]}
                />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="dmsBaseUrl" label={t("dataSource.dmsBaseUrl")} rules={[{ required: true }]} style={{ flex: 2 }}>
                <Input placeholder="https://oa.corp.internal" />
              </Form.Item>
              <Form.Item name="dmsListPath" label={t("dataSource.dmsListPath")} style={{ flex: 1 }}>
                <Input placeholder="/api/documents" />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="dmsPageSize" label={t("dataSource.dmsPageSize")} style={{ flex: 1 }}>
                <InputNumber min={1} max={200} style={{ width: "100%" }} />
              </Form.Item>
              <Form.Item name="dmsMaxPages" label={t("dataSource.dmsMaxPages")} style={{ flex: 1 }}>
                <InputNumber min={1} max={200} style={{ width: "100%" }} />
              </Form.Item>
              <Form.Item name="dmsDownloadUrlTemplate" label={t("dataSource.dmsDownloadTemplate")} style={{ flex: 2 }}>
                <Input placeholder="/api/documents/{id}/download" />
              </Form.Item>
            </Flex>
          </>
        )}

        {selectedType === "webdav" && (
          <>
            <Flex gap={12}>
              <Form.Item name="webdavBaseUrl" label={t("dataSource.webdavBaseUrl")} rules={[{ required: true }]} style={{ flex: 2 }}>
                <Input placeholder="https://drive.corp.internal/remote.php/dav/files/bot" />
              </Form.Item>
              <Form.Item name="webdavRootPath" label={t("dataSource.webdavRootPath")} style={{ flex: 1 }}>
                <Input placeholder="/" />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="webdavMaxDepth" label={t("dataSource.webdavMaxDepth")} style={{ flex: 1 }}>
                <InputNumber min={1} max={32} style={{ width: "100%" }} />
              </Form.Item>
              <Form.Item name="webdavSkipUnsupportedFiles" label={t("dataSource.skipUnsupportedFiles")} valuePropName="checked" style={{ flex: 1 }}>
                <Switch />
              </Form.Item>
            </Flex>
            <Flex gap={12}>
              <Form.Item name="webdavIncludeExtensions" label={t("dataSource.includeExtensions")} style={{ flex: 1 }}>
                <Input placeholder=".pdf, .docx, .md, .txt" />
              </Form.Item>
              <Form.Item name="webdavExcludePrefixes" label={t("dataSource.excludePrefixes")} style={{ flex: 1 }}>
                <Input placeholder="Trash/, .cache/" />
              </Form.Item>
            </Flex>
          </>
        )}

        {isExternalPlugin && (
          <>
            {selectedTypeInfo?.description && (
              <Alert type="info" showIcon message={selectedTypeInfo.description} style={{ marginBottom: 12 }} />
            )}
            <Form.Item
              name="pluginConfigJson"
              label={t("dataSource.pluginConfig")}
              extra={t("dataSource.pluginConfigHint")}
              rules={[
                {
                  validator: async (_, val?: string) => {
                    if (!val || !val.trim()) return;
                    try {
                      parsePluginConfigObject(val);
                    } catch {
                      throw new Error(t("dataSource.pluginConfigInvalid"));
                    }
                  },
                },
              ]}
            >
              <Input.TextArea rows={3} placeholder='{"space": "compliance", "includeArchived": false}' />
            </Form.Item>
          </>
        )}

        <Form.Item
          name="targetFolderId"
          label={t("dataSource.targetFolder")}
          extra={t("dataSource.targetFolderHint")}
          dependencies={["aclMode"]}
          rules={[
            {
              validator: async (_, val?: string) => {
                if (form.getFieldValue("aclMode") === "external_group_mapping" && (!val || val === FOLDER_ROOT)) {
                  throw new Error(t("dataSource.targetFolderRequiredForGroupAcl"));
                }
              },
            },
          ]}
        >
          <FolderTreeSelect
            folders={folders}
            knowledgeBaseName={knowledgeBaseName}
            onChange={(val) => form.setFieldValue("targetFolderId", val)}
            ariaLabel={t("dataSource.targetFolder")}
            style={{ width: "100%" }}
          />
        </Form.Item>

        <Form.Item
          name="targetTagNames"
          label={t("dataSource.targetTags")}
          extra={t("dataSource.targetTagsHint")}
        >
          <Input placeholder="faq" aria-label={t("dataSource.targetTags")} />
        </Form.Item>

        <Flex gap={12}>
          <Form.Item name="syncIntervalSeconds" label={t("dataSource.interval")} style={{ flex: 1 }}>
            <InputNumber min={0} max={86400 * 7} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="requestsPerSecond" label={t("dataSource.rps")} style={{ flex: 1 }}>
            <InputNumber min={0.1} max={50} step={0.5} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="maxItemsPerRun" label={t("dataSource.maxItems")} style={{ flex: 1 }}>
            <InputNumber min={1} max={10000} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="enabled" label={t("dataSource.enabled")} valuePropName="checked">
            <Switch />
          </Form.Item>
        </Flex>

        <Divider titlePlacement="start" plain>{t("dataSource.aclSection")}</Divider>
        <Flex gap={12}>
          <Form.Item name="aclMode" label={t("dataSource.aclMode")} style={{ flex: 2 }}>
            <Select
              options={ACL_MODE_VALUES.map((mode) => ({
                value: mode,
                label: aclModeLabel(t, mode),
              }))}
            />
          </Form.Item>
          {selectedACLMode === "external_group_mapping" && (
            <Form.Item name="aclDefaultRole" label={t("dataSource.aclDefaultRole")} style={{ flex: 1 }}>
              <Select
                options={[
                  { value: "viewer", label: roleLabel(t, "viewer") },
                  { value: "editor", label: roleLabel(t, "editor") },
                ]}
              />
            </Form.Item>
          )}
        </Flex>

        <Alert
          type={selectedACLMode === "source_item_acl" ? "warning" : "info"}
          showIcon
          style={{ marginBottom: 12 }}
          message={
            selectedACLMode === "source_item_acl"
              ? t("dataSource.aclModeHintItem")
              : selectedACLMode === "external_group_mapping"
                ? t("dataSource.aclModeHintGroup")
                : t("dataSource.aclModeHintKb")
          }
        />

        {selectedACLMode !== "knowledge_base" && (
          <>
            <Flex gap={20} wrap="wrap">
              <Form.Item name="aclAutoMatchExternalKeys" label={t("dataSource.aclAutoMatch")} valuePropName="checked">
                <Switch />
              </Form.Item>
              <Form.Item name="aclAllowEmailAutoMatch" label={t("dataSource.aclAllowEmail")} valuePropName="checked">
                <Switch />
              </Form.Item>
              <Form.Item name="aclFallbackToDefaultAcl" label={t("dataSource.aclFallbackDefault")} valuePropName="checked">
                <Switch />
              </Form.Item>
            </Flex>

            <Form.Item label={t("dataSource.aclRules")}>
              <Form.List name="aclRules">
                {(fields, { add, remove }) => (
                  <Flex vertical gap={8}>
                    {fields.map((field) => (
                      <ACLRuleRow
                        key={field.key}
                        fieldName={field.name}
                        aclMode={selectedACLMode}
                        departmentOptions={departmentOptions}
                        groupOptions={groupOptions}
                        memberOptions={memberOptions}
                        onRemove={() => remove(field.name)}
                      />
                    ))}
                    <Button
                      size="small"
                      type="dashed"
                      onClick={() => add({ externalKey: "", principalType: "department", principalId: "", role: "viewer" })}
                    >
                      {t("dataSource.aclRulesAdd")}
                    </Button>
                  </Flex>
                )}
              </Form.List>
            </Form.Item>

            <Form.Item label={t("dataSource.aclPathRules")}>
              <Form.List name="aclPathRules">
                {(fields, { add, remove }) => (
                  <Flex vertical gap={8}>
                    {fields.map((field) => (
                      <Flex key={field.key} gap={8} align="center">
                        <Form.Item name={[field.name, "pathPrefix"]} noStyle>
                          <Input placeholder={t("dataSource.aclPathPrefix")} style={{ flex: 1 }} />
                        </Form.Item>
                        <Form.Item name={[field.name, "externalKeysCsv"]} noStyle>
                          <Input placeholder={t("dataSource.aclPathExternalKeys")} style={{ flex: 2 }} />
                        </Form.Item>
                        <Button size="small" danger onClick={() => remove(field.name)}>
                          {t("dataSource.delete")}
                        </Button>
                      </Flex>
                    ))}
                    <Button
                      size="small"
                      type="dashed"
                      onClick={() => add({ pathPrefix: "", externalKeysCsv: "" })}
                    >
                      {t("dataSource.aclPathRulesAdd")}
                    </Button>
                  </Flex>
                )}
              </Form.List>
            </Form.Item>
          </>
        )}

        <Divider titlePlacement="start" plain>{t("dataSource.credentialSection")}</Divider>
        <Form.Item name="credentialChoice" label={t("dataSource.credentialType")}>
          <Select options={credentialOptions} />
        </Form.Item>

        {credentialChoice === "bearer" && (
          <Form.Item name="credToken" label={t("dataSource.credToken")} rules={[{ required: true }]}>
            <Input.Password autoComplete="off" />
          </Form.Item>
        )}
        {credentialChoice === "basic" && (
          <Flex gap={12}>
            <Form.Item name="credUsername" label={t("dataSource.credUsername")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input autoComplete="off" />
            </Form.Item>
            <Form.Item name="credPassword" label={t("dataSource.credPassword")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </Flex>
        )}
        {credentialChoice === "header" && (
          <Flex gap={12}>
            <Form.Item name="credHeaderName" label={t("dataSource.credHeaderName")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input placeholder="X-API-Key" autoComplete="off" />
            </Form.Item>
            <Form.Item name="credToken" label={t("dataSource.credToken")} rules={[{ required: true }]} style={{ flex: 2 }}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </Flex>
        )}
        {credentialChoice === "s3_static" && (
          <>
            <Flex gap={12}>
              <Form.Item name="credAccessKey" label={t("dataSource.credAccessKey")} rules={[{ required: true }]} style={{ flex: 1 }}>
                <Input autoComplete="off" />
              </Form.Item>
              <Form.Item name="credSecretKey" label={t("dataSource.credSecretKey")} rules={[{ required: true }]} style={{ flex: 1 }}>
                <Input.Password autoComplete="off" />
              </Form.Item>
            </Flex>
            <Form.Item name="credSessionToken" label={t("dataSource.credSessionToken")}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </>
        )}
      </Form>
    </Modal>
  );
}

type ACLRuleRowProps = {
  fieldName: number;
  aclMode: ACLMode;
  departmentOptions: Array<{ value: string; label: string }>;
  groupOptions: Array<{ value: string; label: string }>;
  memberOptions: Array<{ value: string; label: string }>;
  onRemove: () => void;
};

function ACLRuleRow({
  fieldName,
  aclMode,
  departmentOptions,
  groupOptions,
  memberOptions,
  onRemove,
}: ACLRuleRowProps) {
  const { t } = useTranslation();
  const form = Form.useFormInstance<FormState>();
  const principalType = (Form.useWatch(["aclRules", fieldName, "principalType"], form) as PrincipalType | undefined) ?? "department";

  const principalOptions = principalType === "department"
    ? departmentOptions
    : principalType === "group"
      ? groupOptions
      : memberOptions;

  return (
    <Flex gap={8} align="center" wrap="wrap">
      <Form.Item name={[fieldName, "externalKey"]} noStyle>
        <Input placeholder={t("dataSource.aclExternalKey")} style={{ flex: 1.3, minWidth: 140 }} />
      </Form.Item>
      <Form.Item name={[fieldName, "principalType"]} noStyle>
        <Select
          style={{ width: 112 }}
          options={[
            { value: "department", label: t("folder.aclPrincipalDepartment") },
            { value: "group", label: t("folder.aclPrincipalGroup") },
            { value: "user", label: t("folder.aclPrincipalUser") },
          ]}
          onChange={() => form.setFieldValue(["aclRules", fieldName, "principalId"], "")}
        />
      </Form.Item>
      <Form.Item name={[fieldName, "principalId"]} noStyle>
        {principalType === "user" || principalOptions.length === 0 ? (
          <AutoComplete
            options={principalOptions}
            placeholder={t("dataSource.aclPrincipalId")}
            style={{ flex: 1.5, minWidth: 150 }}
            filterOption={(inputValue, option) =>
              String(option?.label ?? "").toLowerCase().includes(inputValue.toLowerCase())
              || String(option?.value ?? "").toLowerCase().includes(inputValue.toLowerCase())
            }
          />
        ) : (
          <Select
            showSearch
            optionFilterProp="label"
            options={principalOptions}
            placeholder={t("dataSource.aclPrincipalId")}
            style={{ flex: 1.5, minWidth: 150 }}
          />
        )}
      </Form.Item>
      {aclMode === "external_group_mapping" && (
        <Form.Item name={[fieldName, "role"]} noStyle>
          <Select
            style={{ width: 96 }}
            options={[
              { value: "viewer", label: roleLabel(t, "viewer") },
              { value: "editor", label: roleLabel(t, "editor") },
            ]}
          />
        </Form.Item>
      )}
      <Button size="small" danger onClick={onRemove}>
        {t("dataSource.delete")}
      </Button>
    </Flex>
  );
}
