import { DeleteOutlined, EditOutlined, ExperimentOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Drawer, Flex, Grid, Input, InputNumber, List, Select, Space, Switch, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useModelCatalog, useModelProviders, useVisionModelSetting } from "../../api/hooks";
import type {
  ModelCatalogEntry,
  ModelProvider,
  ModelProviderTestResult,
  ModelProviderUpsertRequest,
  VisionModelSetting,
  VisionModelSettingUpdateRequest,
} from "../../api/types";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { capabilityLabel, providerKindLabel } from "../../utils/enums";

export type DraftModel = {
  model: string;
  displayName: string;
  capability: "chat" | "embedding" | "rerank";
  version: string;
  dimension: number;
  enabled: boolean;
  supportsTools: boolean;
  supportsVision: boolean;
  inputCostPerMillionUsd?: number;
  outputCostPerMillionUsd?: number;
};

export type Draft = {
  name: string;
  kind: "openai_compatible" | "ollama";
  baseUrl: string;
  apiKey: string;
  apiKeySet: boolean;
  healthUrl: string;
  rerankProtocol: string;
  enabled: boolean;
  models: DraftModel[];
};

function emptyDraft(): Draft {
  return {
    name: "", kind: "openai_compatible", baseUrl: "", apiKey: "", apiKeySet: false,
    healthUrl: "", rerankProtocol: "", enabled: true, models: [{ model: "", displayName: "", capability: "chat", version: "", dimension: 0, enabled: true, supportsTools: true, supportsVision: false, inputCostPerMillionUsd: 0, outputCostPerMillionUsd: 0 }],
  };
}

export function draftFrom(provider: ModelProvider): Draft {
  return {
    name: provider.name, kind: provider.kind === "ollama" ? "ollama" : "openai_compatible",
    baseUrl: provider.baseUrl, apiKey: "", apiKeySet: provider.apiKeySet, healthUrl: provider.healthUrl,
    rerankProtocol: provider.rerankProtocol ?? "",
    enabled: provider.enabled,
    models: provider.models.map((entry) => ({
      model: entry.model, displayName: entry.displayName,
      capability: (entry.capability as DraftModel["capability"]) ?? "chat",
      version: entry.version, dimension: entry.dimension, enabled: entry.enabled,
      supportsTools: entry.supportsTools ?? entry.capability === "chat",
      supportsVision: entry.supportsVision ?? false,
      inputCostPerMillionUsd: entry.inputCostPerMillionUsd ?? 0,
      outputCostPerMillionUsd: entry.outputCostPerMillionUsd ?? 0,
    })),
  };
}

// buildProviderRequest keeps the wire shape in one testable place: a blank key
// means "keep the stored one", and only embedding entries carry a dimension.
export function buildProviderRequest(draft: Draft): ModelProviderUpsertRequest {
  const rerankProtocol = draft.rerankProtocol.trim();
  return {
    name: draft.name.trim(),
    kind: draft.kind,
    base_url: draft.baseUrl.trim(),
    api_key: draft.apiKey === "" ? undefined : draft.apiKey,
    health_url: draft.healthUrl.trim(),
    ...(rerankProtocol ? { rerank_protocol: rerankProtocol } : {}),
    enabled: draft.enabled,
    models: draft.models
      .filter((entry) => entry.model.trim() !== "")
      .map((entry) => ({
        model: entry.model.trim(), display_name: entry.displayName.trim(),
        capability: entry.capability, version: entry.version.trim(),
        dimension: entry.capability === "embedding" ? entry.dimension : 0, enabled: entry.enabled,
        supports_tools: entry.capability === "chat" ? entry.supportsTools : false,
        supports_vision: entry.capability === "chat" ? entry.supportsVision : false,
        ...(typeof entry.inputCostPerMillionUsd === "number" ? { input_cost_per_million_usd: entry.inputCostPerMillionUsd } : {}),
        ...(typeof entry.outputCostPerMillionUsd === "number" ? { output_cost_per_million_usd: entry.outputCostPerMillionUsd } : {}),
      })),
  };
}

// deploymentCatalog exposes only the models registered from env/YAML. They are
// merged into the catalog so knowledge bases can inherit them, but they are not
// tenant provider rows and must not be editable from the provider page.
export function deploymentCatalog(items: ModelCatalogEntry[]): ModelCatalogEntry[] {
  return items.filter((entry) => entry.source === "deployment");
}

// visionModelCandidates lists active chat models that accept image input so the
// organization vision OCR selector matches backend validation rules.
export function visionModelCandidates(items: ModelCatalogEntry[]): ModelCatalogEntry[] {
  const seen = new Set<string>();
  const candidates: ModelCatalogEntry[] = [];
  for (const entry of items) {
    if (entry.capability !== "chat" || !entry.supportsVision || entry.enabled === false) continue;
    if (seen.has(entry.model)) continue;
    seen.add(entry.model);
    candidates.push(entry);
  }
  return candidates;
}

export function visionSelectionKey(setting?: Pick<VisionModelSetting, "mode" | "model">): string {
  if (setting?.mode === "model" && setting.model) return `model:${setting.model}`;
  if (setting?.mode === "offline") return "offline";
  if (setting?.mode === "disabled") return "disabled";
  return "inherit";
}

export function visionUpdatePayloadFromKey(key: string): VisionModelSettingUpdateRequest {
  if (key === "disabled") return { mode: "disabled" };
  if (key === "offline") return { mode: "offline" };
  if (key.startsWith("model:")) return { mode: "model", model: key.slice("model:".length) };
  return { mode: "inherit" };
}

type ProviderCatalogLabels = {
  deploymentSource: string;
  inheritWithEnv: string;
  inheritUnset: string;
  offline?: string;
  disabled: string;
  missingModel: string;
};

// summarizeProviderCatalog extracts deployment models and deduplicated vision
// options in a single O(n) pass over the merged catalog.
export function summarizeProviderCatalog(
  items: ModelCatalogEntry[],
  visionSetting: VisionModelSetting | undefined,
  catalogLoading: boolean,
  labels: ProviderCatalogLabels,
) {
  const deploymentModels: ModelCatalogEntry[] = [];
  const visionCandidates: ModelCatalogEntry[] = [];
  const seenVision = new Set<string>();

  for (const entry of items) {
    if (entry.source === "deployment") {
      deploymentModels.push(entry);
    }
    if (entry.capability === "chat" && entry.supportsVision && entry.enabled !== false && !seenVision.has(entry.model)) {
      seenVision.add(entry.model);
      visionCandidates.push(entry);
    }
  }

  const deploymentVisionModel = visionSetting?.deploymentModel ?? "";
  const hasDeploymentInCandidates = Boolean(deploymentVisionModel) && seenVision.has(deploymentVisionModel);
  const configuredVisionModel = visionSetting?.mode === "model" ? visionSetting.model : "";
  const missingConfiguredVision =
    Boolean(configuredVisionModel) && !catalogLoading && !seenVision.has(configuredVisionModel);

  const visionOptions: { value: string; label: string }[] = [];
  if (!hasDeploymentInCandidates) {
    visionOptions.push({
      value: "inherit",
      label: deploymentVisionModel ? labels.inheritWithEnv : labels.inheritUnset,
    });
  }
  for (const entry of visionCandidates) {
    const baseName = entry.displayName && entry.displayName !== entry.model ? `${entry.displayName} (${entry.model})` : entry.model;
    const sourceLabel = entry.source === "deployment" ? labels.deploymentSource : entry.provider;
    const label = entry.model === deploymentVisionModel && entry.source !== "deployment"
      ? `${baseName} · ${sourceLabel} · ${labels.deploymentSource}`
      : `${baseName} · ${sourceLabel}`;
    visionOptions.push({ value: `model:${entry.model}`, label });
  }
  if (missingConfiguredVision) {
    visionOptions.push({
      value: `model:${configuredVisionModel}`,
      label: labels.missingModel,
    });
  }
  if (labels.offline) {
    visionOptions.push({
      value: "offline",
      label: labels.offline,
    });
  }
  visionOptions.push({
    value: "disabled",
    label: labels.disabled,
  });

  const savedVisionKey =
    hasDeploymentInCandidates && visionSetting?.mode === "inherit"
      ? `model:${deploymentVisionModel}`
      : visionSelectionKey(visionSetting);

  return { deploymentModels, visionCandidates, visionOptions, savedVisionKey, missingConfiguredVision };
}

function visionSourceTagColor(source?: VisionModelSetting["effectiveSource"]): string {
  if (source === "tenant") return "green";
  if (source === "deployment") return "blue";
  if (source === "offline") return "cyan";
  return "default";
}

function visionStatusLabel(
  t: (key: string, options?: Record<string, string>) => string,
  setting?: VisionModelSetting,
): string {
  if (!setting || !setting.effectiveModel || setting.effectiveSource === "none") {
    return t("admin.modelProviders.visionSourceNone");
  }
  if (setting.effectiveSource === "tenant") {
    return t("admin.modelProviders.visionSourceTenant", { model: setting.effectiveModel });
  }
  if (setting.effectiveSource === "offline") {
    return t("admin.modelProviders.visionSourceOffline", { model: setting.effectiveModel });
  }
  return t("admin.modelProviders.visionSourceDeployment", { model: setting.effectiveModel });
}

export function ModelProvidersTab({ active = true }: { active?: boolean } = {}) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const providers = useModelProviders();
  const catalog = useModelCatalog();
  const vision = useVisionModelSetting();
  const screens = Grid.useBreakpoint();
  const [open, setOpen] = useState(false);
  const [editingId, setEditingId] = useState("");
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [testingId, setTestingId] = useState("");
  const [draftVisionKey, setDraftVisionKey] = useState<string | null>(null);
  const [savingVision, setSavingVision] = useState(false);
  const [visionError, setVisionError] = useState("");
  const providersTable = useRemainingTableHeight({
    active,
    minHeight: 136,
    deps: [
      providers.data?.length,
      catalog.data?.length,
      vision.data?.mode,
      vision.data?.effectiveModel,
      Boolean(visionError || vision.error),
    ],
  });

  function refresh() {
    void queryClient.invalidateQueries({ queryKey: queryKeys.modelProviders });
    void queryClient.invalidateQueries({ queryKey: queryKeys.modelCatalog });
    void queryClient.invalidateQueries({ queryKey: queryKeys.visionModel });
  }

  function startCreate() {
    setEditingId("");
    setDraft(emptyDraft());
    setError("");
    setOpen(true);
  }

  function startEdit(provider: ModelProvider) {
    setEditingId(provider.id);
    setDraft(draftFrom(provider));
    setError("");
    setOpen(true);
  }

  function patchDraft(patch: Partial<Draft>) {
    setDraft((current) => ({ ...current, ...patch }));
  }

  function patchModel(index: number, patch: Partial<DraftModel>) {
    setDraft((current) => ({
      ...current,
      models: current.models.map((entry, position) => (position === index ? { ...entry, ...patch } : entry)),
    }));
  }

  async function save() {
    setSaving(true);
    setError("");
    const payload = buildProviderRequest(draft);
    try {
      if (editingId) {
        await api(`/models/providers/${encodeURIComponent(editingId)}`, jsonInit(payload, "PATCH"));
      } else {
        await api("/models/providers", jsonInit(payload));
      }
      message.success(t("admin.modelProviders.saved"));
      setOpen(false);
      refresh();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("settings.saveFailed"));
    } finally {
      setSaving(false);
    }
  }

  async function test(provider: ModelProvider) {
    setTestingId(provider.id);
    try {
      const result = await api<ModelProviderTestResult>(`/models/providers/${encodeURIComponent(provider.id)}/test`, jsonInit({}));
      if (result.healthy) message.success(t("admin.modelProviders.testOk"));
      else message.error(`${t("admin.modelProviders.testFailed")}: ${result.error ?? ""}`);
      refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("admin.modelProviders.testFailed"));
    } finally {
      setTestingId("");
    }
  }

  function remove(provider: ModelProvider) {
    modal.confirm({
      title: t("admin.modelProviders.deleteTitle", { name: provider.name }),
      content: t("admin.modelProviders.deleteConfirm"),
      okButtonProps: { danger: true },
      onOk: async () => {
        try {
          await api(`/models/providers/${encodeURIComponent(provider.id)}`, { method: "DELETE" });
          message.success(t("admin.modelProviders.deleted"));
          refresh();
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("admin.modelProviders.deleteFailed"));
        }
      },
    });
  }

  const deploymentVisionModel = vision.data?.deploymentModel ?? "";
  const configuredVisionModel = vision.data?.mode === "model" ? vision.data.model : "";
  const deploymentSourceLabel = t("admin.modelProviders.deploymentSource");
  const inheritWithEnvLabel = t("admin.modelProviders.visionInheritWithEnv", { model: deploymentVisionModel });
  const inheritUnsetLabel = t("admin.modelProviders.visionInheritUnset");
  const offlineLabel = t("admin.modelProviders.visionOffline");
  const disabledLabel = t("admin.modelProviders.visionDisabled");
  const missingModelLabel = t("admin.modelProviders.visionMissingModel", { model: configuredVisionModel });

  const {
    deploymentModels,
    visionCandidates,
    visionOptions,
    savedVisionKey,
    missingConfiguredVision,
  } = useMemo(
    () => summarizeProviderCatalog(catalog.data ?? [], vision.data, catalog.isLoading, {
      deploymentSource: deploymentSourceLabel,
      inheritWithEnv: inheritWithEnvLabel,
      inheritUnset: inheritUnsetLabel,
      offline: offlineLabel,
      disabled: disabledLabel,
      missingModel: missingModelLabel,
    }),
    [
      catalog.data,
      catalog.isLoading,
      vision.data,
      deploymentSourceLabel,
      inheritWithEnvLabel,
      inheritUnsetLabel,
      offlineLabel,
      disabledLabel,
      missingModelLabel,
    ],
  );
  const currentVisionKey = draftVisionKey ?? savedVisionKey;
  const visionDirty = Boolean(vision.data) && currentVisionKey !== savedVisionKey;

  async function saveVision() {
    setSavingVision(true);
    setVisionError("");
    try {
      const updated = await api<VisionModelSetting>("/models/vision", jsonInit(visionUpdatePayloadFromKey(currentVisionKey), "PUT"));
      queryClient.setQueryData(queryKeys.visionModel, updated);
      setDraftVisionKey(null);
      message.success(t("admin.modelProviders.visionSaved"));
    } catch (cause) {
      setVisionError(cause instanceof Error ? cause.message : t("settings.saveFailed"));
    } finally {
      setSavingVision(false);
    }
  }
  const deploymentColumns: TableColumnsType<ModelCatalogEntry> = [
    {
      title: t("admin.modelProviders.capability"), dataIndex: "capability", key: "capability", width: 110,
      render: (value: string) => <Tag>{capabilityLabel(t, value)}</Tag>,
    },
    {
      title: t("admin.modelProviders.model"), key: "model", width: 260,
      render: (_, entry) => (
        <Flex align="baseline" gap={8} className="deployment-model-cell">
          <Typography.Text strong className="deployment-model-name">{entry.model}</Typography.Text>
          <Typography.Text type="secondary" ellipsis>{entry.provider}</Typography.Text>
        </Flex>
      ),
    },
    { title: t("admin.modelProviders.version"), dataIndex: "version", key: "version", width: 120, render: (value: string) => value || "deployment" },
    {
      title: t("admin.modelProviders.dimension"), dataIndex: "dimension", key: "dimension", width: 90,
      render: (value: number, entry) => (entry.capability === "embedding" && value > 0 ? value : "—"),
    },
    {
      title: t("admin.modelProviders.status"), key: "status", width: 110,
      render: () => <Tag color="blue">{t("admin.modelProviders.deploymentSource")}</Tag>,
    },
  ];

  const columns: TableColumnsType<ModelProvider> = [
    { title: t("admin.modelProviders.name"), dataIndex: "name", key: "name", ellipsis: true },
    {
      title: t("admin.modelProviders.kind"), dataIndex: "kind", key: "kind", width: 150,
      render: (value: string) => <Tag>{providerKindLabel(t, value)}</Tag>,
    },
    { title: t("admin.modelProviders.baseUrl"), dataIndex: "baseUrl", key: "baseUrl", ellipsis: true, render: (value: string) => <span className="mono-small">{value}</span> },
    {
      title: t("admin.modelProviders.models"), key: "models", width: 120,
      render: (_, provider) => provider.models.map((entry) => <Tag key={entry.id || entry.model}>{entry.model}</Tag>),
    },
    {
      title: t("admin.modelProviders.status"), dataIndex: "enabled", key: "enabled", width: 100,
      render: (value: boolean) => <Tag color={value ? "green" : "default"}>{value ? t("admin.modelProviders.enabled") : t("admin.modelProviders.disabled")}</Tag>,
    },
    {
      title: t("admin.modelProviders.actions"), key: "actions", width: 260,
      render: (_, provider) => (
        <Flex gap={8}>
          <Button size="small" icon={<EditOutlined />} onClick={() => startEdit(provider)}>{t("admin.modelProviders.edit")}</Button>
          <Button size="small" icon={<ExperimentOutlined />} loading={testingId === provider.id} onClick={() => void test(provider)}>{t("admin.modelProviders.test")}</Button>
          <Button size="small" danger icon={<DeleteOutlined />} onClick={() => remove(provider)}>{t("admin.modelProviders.delete")}</Button>
        </Flex>
      ),
    },
  ];

  return (
    <div className="admin-section admin-stack model-services-stack">
      <Card
        className="deployment-models-card"
        title={(
          <Space size={8} wrap>
            <span>{t("admin.modelProviders.deploymentTitle")}</span>
            <Tag color="blue">{t("admin.modelProviders.deploymentReadOnly")}</Tag>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary" className="admin-card-description">{t("admin.modelProviders.deploymentHint")}</Typography.Paragraph>
        {catalog.error && <Alert type="error" showIcon title={t("admin.modelProviders.deploymentLoadFailed")} description={catalog.error.message} style={{ marginBottom: 12 }} />}
        {screens.md ? (
          <div className="capped-table">
            <Table
              rowKey={(entry) => `${entry.model}:${entry.capability}`}
              size="middle"
              columns={deploymentColumns}
              dataSource={deploymentModels}
              loading={catalog.isLoading}
              pagination={false}
              scroll={{ x: 700 }}
              locale={{ emptyText: t("admin.modelProviders.deploymentEmpty") }}
            />
          </div>
        ) : (
          <List
            size="small"
            dataSource={deploymentModels}
            loading={catalog.isLoading}
            locale={{ emptyText: t("admin.modelProviders.deploymentEmpty") }}
            renderItem={(entry) => (
              <List.Item>
                <Flex vertical gap={4} style={{ width: "100%" }}>
                  <Flex justify="space-between" align="center" gap={8} wrap>
                    <Typography.Text strong className="deployment-model-name">{entry.model}</Typography.Text>
                    <Tag color="blue">{t("admin.modelProviders.deploymentSource")}</Tag>
                  </Flex>
                  <Space size={4} wrap>
                    <Tag>{capabilityLabel(t, entry.capability)}</Tag>
                    <Typography.Text type="secondary">
                      {entry.provider} · {entry.version || "deployment"}
                      {entry.capability === "embedding" && entry.dimension > 0 ? ` · ${entry.dimension}` : ""}
                    </Typography.Text>
                  </Space>
                </Flex>
              </List.Item>
            )}
          />
        )}
      </Card>

      <Card className="vision-model-card">
        <div className="vision-model-row">
          <div className="vision-model-info">
            <Flex align="center" gap={8} wrap>
              <Typography.Text strong className="vision-model-title">{t("admin.modelProviders.visionTitle")}</Typography.Text>
              <Tag color={visionSourceTagColor(vision.data?.effectiveSource)}>
                {visionStatusLabel(t, vision.data)}
              </Tag>
            </Flex>
            <Typography.Text type="secondary" className="vision-model-hint">
              {visionCandidates.length === 0 && !vision.data?.deploymentModel && !catalog.isLoading
                ? t("admin.modelProviders.visionNoCandidatesHint")
                : t("admin.modelProviders.visionHint")}
            </Typography.Text>
          </div>
          <div className="vision-model-controls">
            <Select
              className="vision-model-select"
              aria-label={t("admin.modelProviders.visionTitle")}
              placeholder={t("admin.modelProviders.visionPlaceholder")}
              loading={vision.isLoading}
              value={vision.data ? currentVisionKey : undefined}
              options={visionOptions}
              onChange={(value) => {
                setVisionError("");
                setDraftVisionKey(value);
              }}
            />
            <Button
              type="primary"
              loading={savingVision}
              disabled={!visionDirty || savingVision}
              onClick={() => void saveVision()}
            >
              {t("admin.modelProviders.save")}
            </Button>
          </div>
        </div>
        {(vision.error || visionError) && (
          <Alert
            className="vision-model-alert"
            type="error"
            showIcon
            title={t("admin.modelProviders.visionLoadFailed")}
            description={visionError || vision.error?.message}
          />
        )}
        {missingConfiguredVision && !visionError && !vision.error && (
          <Alert
            className="vision-model-alert"
            type="warning"
            showIcon
            title={t("admin.modelProviders.visionUnavailableWarning", { model: configuredVisionModel })}
          />
        )}
      </Card>

      <Card
        className="model-providers-card"
        title={t("admin.modelProviders.title")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={refresh}>{t("admin.modelProviders.refresh")}</Button>
            <Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={startCreate}>{t("admin.modelProviders.add")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary" className="admin-card-description">{t("admin.modelProviders.hint")}</Typography.Paragraph>
        <div ref={providersTable.ref} className="capped-table capped-table-providers">
          <Table
            rowKey="id"
            size="middle"
            columns={columns}
            dataSource={providers.data ?? []}
            loading={providers.isLoading}
            pagination={false}
            scroll={{ x: 900, y: providersTable.maxHeight }}
            locale={{ emptyText: t("admin.modelProviders.empty") }}
          />
        </div>
      </Card>

      <Drawer
        open={open}
        onClose={() => setOpen(false)}
        size={screens.md ? 720 : "100%"}
        title={editingId ? t("admin.modelProviders.editTitle") : t("admin.modelProviders.addTitle")}
        extra={<Button type="primary" loading={saving} onClick={() => void save()}>{t("admin.modelProviders.save")}</Button>}
      >
        <Flex vertical gap={12} className="model-provider-form">
          <label>
            <Typography.Text strong>{t("admin.modelProviders.name")}</Typography.Text>
            <Input value={draft.name} onChange={(event) => patchDraft({ name: event.target.value })} />
          </label>
          <label>
            <Typography.Text strong>{t("admin.modelProviders.kind")}</Typography.Text>
            <Select
              value={draft.kind}
              style={{ width: "100%" }}
              onChange={(value) => patchDraft({ kind: value })}
              options={[
                { value: "openai_compatible", label: providerKindLabel(t, "openai_compatible") },
                { value: "ollama", label: providerKindLabel(t, "ollama") },
              ]}
            />
          </label>
          <label>
            <Typography.Text strong>{t("admin.modelProviders.baseUrl")}</Typography.Text>
            <Input value={draft.baseUrl} placeholder="https://api.example.com/v1" onChange={(event) => patchDraft({ baseUrl: event.target.value })} />
          </label>
          <label>
            <Typography.Text strong>{t("admin.modelProviders.apiKey")}</Typography.Text>
            <Input.Password
              value={draft.apiKey}
              placeholder={draft.apiKeySet ? t("admin.modelProviders.apiKeySet") : ""}
              onChange={(event) => patchDraft({ apiKey: event.target.value })}
            />
            <Typography.Text type="secondary">{t("admin.modelProviders.apiKeyHint")}</Typography.Text>
          </label>
          <label>
            <Typography.Text strong>{t("admin.modelProviders.healthUrl")}</Typography.Text>
            <Input value={draft.healthUrl} onChange={(event) => patchDraft({ healthUrl: event.target.value })} />
          </label>
          {(draft.models.some((entry) => entry.capability === "rerank") || Boolean(draft.rerankProtocol)) && (
            <label>
              <Typography.Text strong>{t("admin.modelProviders.rerankProtocol")}</Typography.Text>
              <Select
                aria-label={t("admin.modelProviders.rerankProtocol")}
                value={draft.rerankProtocol || "auto"}
                style={{ width: "100%" }}
                onChange={(value) => patchDraft({ rerankProtocol: value })}
                options={[
                  { value: "auto", label: t("admin.modelProviders.rerankProtocols.auto") },
                  { value: "standard", label: t("admin.modelProviders.rerankProtocols.standard") },
                  { value: "dashscope", label: t("admin.modelProviders.rerankProtocols.dashscope") },
                  { value: "cohere_v2", label: t("admin.modelProviders.rerankProtocols.cohere_v2") },
                  { value: "cohere_v1", label: t("admin.modelProviders.rerankProtocols.cohere_v1") },
                  { value: "tei", label: t("admin.modelProviders.rerankProtocols.tei") },
                ]}
              />
              <Typography.Text type="secondary">{t("admin.modelProviders.rerankProtocolHint")}</Typography.Text>
            </label>
          )}
          <Flex align="center" gap={8}>
            <Switch checked={draft.enabled} onChange={(checked) => patchDraft({ enabled: checked })} />
            <Typography.Text>{t("admin.modelProviders.enabled")}</Typography.Text>
          </Flex>

          <Typography.Title level={5}>{t("admin.modelProviders.models")}</Typography.Title>
          {draft.models.map((entry: DraftModel, index: number) => (
            <Flex key={index} gap={8} align="end" wrap className="model-row">
              <label className="model-field model-field-model">
                <Typography.Text type="secondary">{t("admin.modelProviders.model")}</Typography.Text>
                <Input value={entry.model} onChange={(event) => patchModel(index, { model: event.target.value })} />
              </label>
              <label className="model-field model-field-capability">
                <Typography.Text type="secondary">{t("admin.modelProviders.capability")}</Typography.Text>
                <Select
                  value={entry.capability}
                  onChange={(value) => patchModel(index, { capability: value })}
                  options={[
                    { value: "chat", label: capabilityLabel(t, "chat") },
                    { value: "embedding", label: capabilityLabel(t, "embedding") },
                    { value: "rerank", label: capabilityLabel(t, "rerank") },
                  ]}
                />
              </label>
              <label className="model-field model-field-version">
                <Typography.Text type="secondary">{t("admin.modelProviders.version")}</Typography.Text>
                <Input value={entry.version} onChange={(event) => patchModel(index, { version: event.target.value })} />
              </label>
              <label className="model-field model-field-dimension">
                <Typography.Text type="secondary">{t("admin.modelProviders.dimension")}</Typography.Text>
                <InputNumber
                  min={1}
                  value={entry.capability === "embedding" ? entry.dimension || null : null}
                  placeholder="—"
                  disabled={entry.capability !== "embedding"}
                  onChange={(value) => patchModel(index, { dimension: value ?? 0 })}
                />
              </label>
              <label className="model-field model-field-tools">
                <Typography.Text type="secondary">{t("admin.modelProviders.supportsTools")}</Typography.Text>
                <Switch
                  size="small"
                  checked={entry.capability === "chat" && entry.supportsTools}
                  disabled={entry.capability !== "chat"}
                  onChange={(checked) => patchModel(index, { supportsTools: checked })}
                />
              </label>
              <label className="model-field model-field-vision">
                <Typography.Text type="secondary">{t("admin.modelProviders.supportsVision")}</Typography.Text>
                <Switch
                  size="small"
                  checked={entry.capability === "chat" && entry.supportsVision}
                  disabled={entry.capability !== "chat"}
                  onChange={(checked) => patchModel(index, { supportsVision: checked })}
                />
              </label>
              <label className="model-field model-field-dimension">
                <Typography.Text type="secondary">{t("admin.modelProviders.inputCostPerMillion")}</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.01}
                  precision={4}
                  value={entry.inputCostPerMillionUsd ?? 0}
                  onChange={(value) => patchModel(index, { inputCostPerMillionUsd: value ?? 0 })}
                />
              </label>
              <label className="model-field model-field-dimension">
                <Typography.Text type="secondary">{t("admin.modelProviders.outputCostPerMillion")}</Typography.Text>
                <InputNumber
                  min={0}
                  step={0.01}
                  precision={4}
                  value={entry.outputCostPerMillionUsd ?? 0}
                  onChange={(value) => patchModel(index, { outputCostPerMillionUsd: value ?? 0 })}
                />
              </label>
              <Button
                danger
                disabled={draft.models.length <= 1}
                onClick={() => patchDraft({ models: draft.models.filter((_, position) => position !== index) })}
              >
                {t("admin.modelProviders.removeModel")}
              </Button>
            </Flex>
          ))}
          <Button onClick={() => patchDraft({ models: [...draft.models, { model: "", displayName: "", capability: "chat", version: "", dimension: 0, enabled: true, supportsTools: true, supportsVision: false, inputCostPerMillionUsd: 0, outputCostPerMillionUsd: 0 }] })}>
            {t("admin.modelProviders.addModel")}
          </Button>
          <Typography.Text type="secondary">{t("admin.modelProviders.embeddingHint")}</Typography.Text>
          <Typography.Text type="secondary">{t("admin.modelProviders.supportsToolsHint")}</Typography.Text>
          <Typography.Text type="secondary">{t("admin.modelProviders.supportsVisionHint")}</Typography.Text>
          <Typography.Text type="secondary">{t("admin.modelProviders.costHint")}</Typography.Text>
          {error ? <Alert type="error" showIcon title={error} /> : null}
        </Flex>
      </Drawer>
    </div>
  );
}