import {
  Alert, App, Button, Card, Divider, Empty, Flex, Form, Input, InputNumber,
  List, Modal, Popconfirm, Select, Space, Switch, Tag, Typography,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../api/client";
import { queryKeys, useConnectorRuns, useConnectors, useFolders } from "../../api/hooks";
import type {
  Connector,
  ConnectorConfig,
  ConnectorCreateRequest,
  ConnectorRun,
  ConnectorTestResult,
  ConnectorUpdateRequest,
  CredentialInput,
  Folder,
} from "../../api/types";
import { FOLDER_ROOT } from "../../components/FolderTree";
import { FolderTreeSelect } from "../../components/FolderTreeSelect";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { StatusBadge } from "../../components/StatusBadge";
import { CONNECTOR_TYPE_VALUES, connectorTypeLabel } from "../../utils/enums";
import { formatTime } from "../../utils/format";

type Props = {
  knowledgeBaseId: string;
  knowledgeBaseName?: string;
  canOperate: boolean;
};

type ConnectorType = (typeof CONNECTOR_TYPE_VALUES)[number];
type DMSPreset = "generic_rest" | "weaver_oa" | "landray_oa" | "documentum_rest";
type CredentialChoice = "keep" | "none" | "bearer" | "basic" | "header" | "s3_static";

const DMS_PRESETS: DMSPreset[] = ["generic_rest", "weaver_oa", "landray_oa", "documentum_rest"];

type FormState = {
  name: string;
  type: ConnectorType;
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

function defaultFormState(connector?: Connector): FormState {
  const cfg = connector?.config;
  const rawType = (connector?.type ?? "http_manifest") as ConnectorType;
  const type: ConnectorType = CONNECTOR_TYPE_VALUES.includes(rawType) ? rawType : "http_manifest";
  const defaultCred: CredentialChoice = connector
    ? (connector.hasCredential ? "keep" : "none")
    : (type === "s3" ? "s3_static" : "none");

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

function buildConnectorConfig(values: FormState): ConnectorConfig {
  const targetFolderId = values.targetFolderId && values.targetFolderId !== FOLDER_ROOT
    ? values.targetFolderId
    : undefined;
  const targetTagNames = parseCSVList(values.targetTagNames);
  const base: ConnectorConfig = {
    requestsPerSecond: values.requestsPerSecond || undefined,
    maxItemsPerRun: values.maxItemsPerRun || undefined,
    targetFolderId,
    targetTagNames: targetTagNames && targetTagNames.length > 0 ? targetTagNames : undefined,
  };
  switch (values.type) {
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
    default:
      return {
        ...base,
        manifestUrl: values.manifestUrl.trim(),
      };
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

function connectorEndpointSummary(connector: Connector): string {
  const cfg = connector.config;
  switch (connector.type) {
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
    default:
      return cfg?.manifestUrl || "-";
  }
}

export function DataSourceSettings({ knowledgeBaseId, knowledgeBaseName, canOperate }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const connectors = useConnectors(knowledgeBaseId);
  const foldersQuery = useFolders(knowledgeBaseId);
  const folders = foldersQuery.data ?? [];

  const [syncing, setSyncing] = useState("");
  const [testing, setTesting] = useState("");
  const [toggling, setToggling] = useState("");
  const [deleting, setDeleting] = useState("");
  const [testResults, setTestResults] = useState<Record<string, ConnectorTestResult>>({});
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Connector | undefined>(undefined);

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
                  targetFolderName={connector.config?.targetFolderId ? folderNameById.get(connector.config.targetFolderId) : undefined}
                  canOperate={canOperate}
                  syncing={syncing === connector.id}
                  testing={testing === connector.id}
                  toggling={toggling === connector.id}
                  deleting={deleting === connector.id}
                  testResult={testResults[connector.id]}
                  onSync={() => void sync(connector)}
                  onTest={() => void testConnection(connector)}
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
        connector={editing}
        onClose={() => setModalOpen(false)}
        onSaved={async () => {
          setModalOpen(false);
          await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
        }}
      />
    </div>
  );
}

type CardProps = {
  connector: Connector;
  targetFolderName?: string;
  canOperate: boolean;
  syncing: boolean;
  testing: boolean;
  toggling: boolean;
  deleting: boolean;
  testResult?: ConnectorTestResult;
  onSync: () => void;
  onTest: () => void;
  onEdit: () => void;
  onToggle: () => void;
  onDelete: () => void;
};

function ConnectorCard({
  connector,
  targetFolderName,
  canOperate,
  syncing,
  testing,
  toggling,
  deleting,
  testResult,
  onSync,
  onTest,
  onEdit,
  onToggle,
  onDelete,
}: CardProps) {
  const { t } = useTranslation();
  const runs = useConnectorRuns(connector.id);
  const connectorRuns = runs.data ?? [];
  const dmsPreset = connector.type === "enterprise_dms" ? connector.config?.enterpriseDms?.preset : undefined;

  return (
    <Card size="small" className="connector-card">
      <Flex justify="space-between" align="flex-start" gap={12} wrap="wrap">
        <div>
          <Space size={8} wrap>
            <Typography.Text strong>{connector.name}</Typography.Text>
            <Tag>{connectorTypeLabel(t, connector.type)}</Tag>
            {dmsPreset && <Tag color="purple">{t(`dataSource.dmsPresets.${dmsPreset}`, { defaultValue: dmsPreset })}</Tag>}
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
            {t("dataSource.url")}: <code>{connectorEndpointSummary(connector)}</code>
          </div>
          <div className="setting-help">
            {t("dataSource.lastSync")}: {formatTime(connector.lastSyncAt)} · {t("dataSource.interval")}: {connector.syncIntervalSeconds || 0}s
          </div>
        </div>
        {canOperate && (
          <Space wrap size={6}>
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
          </Space>
        )}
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

type ModalProps = {
  open: boolean;
  knowledgeBaseId: string;
  knowledgeBaseName: string;
  folders: Folder[];
  connector?: Connector;
  onClose: () => void;
  onSaved: () => Promise<void>;
};

function ConnectorFormModal({
  open,
  knowledgeBaseId,
  knowledgeBaseName,
  folders,
  connector,
  onClose,
  onSaved,
}: ModalProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const [form] = Form.useForm<FormState>();
  const [saving, setSaving] = useState(false);

  const selectedType = Form.useWatch("type", form) ?? "http_manifest";
  const credentialChoice = Form.useWatch("credentialChoice", form) ?? "none";

  useEffect(() => {
    if (open) {
      form.setFieldsValue(defaultFormState(connector));
    }
  }, [open, connector, form]);

  const credentialOptions = useMemo(() => {
    const opts: Array<{ value: CredentialChoice; label: string }> = [];
    if (connector?.hasCredential) {
      opts.push({ value: "keep", label: t("dataSource.credentialTypes.keep") });
    }
    opts.push({ value: "none", label: t("dataSource.credentialTypes.none") });
    if (selectedType === "s3") {
      opts.push({ value: "s3_static", label: t("dataSource.credentialTypes.s3_static") });
    } else {
      opts.push({ value: "bearer", label: t("dataSource.credentialTypes.bearer") });
      opts.push({ value: "basic", label: t("dataSource.credentialTypes.basic") });
      opts.push({ value: "header", label: t("dataSource.credentialTypes.header") });
    }
    return opts;
  }, [connector?.hasCredential, selectedType, t]);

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
      width={680}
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
              options={CONNECTOR_TYPE_VALUES.map((type) => ({
                value: type,
                label: connectorTypeLabel(t, type),
              }))}
              onChange={(nextType: ConnectorType) => {
                if (!connector) {
                  form.setFieldValue("credentialChoice", nextType === "s3" ? "s3_static" : "none");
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

        <Form.Item
          name="targetFolderId"
          label={t("dataSource.targetFolder")}
          extra={t("dataSource.targetFolderHint")}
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
