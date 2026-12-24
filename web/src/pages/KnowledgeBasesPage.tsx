import {
  AppstoreOutlined,
  BarsOutlined,
  DeleteOutlined,
  FileTextOutlined,
  MessageOutlined,
  MoreOutlined,
  PlusOutlined,
  RightOutlined,
  SearchOutlined,
  SettingOutlined,
} from "@ant-design/icons";
import { Alert, App, Button, Card, Dropdown, Form, Input, Modal, Segmented, Select, Space, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useSearchParams } from "react-router-dom";
import { api, jsonInit } from "../api/client";
import { queryKeys, useKnowledgeBases, usePresets } from "../api/hooks";
import type { KnowledgeBase } from "../api/types";
import { EmptyState } from "../components/EmptyState";
import { PageHeader } from "../components/PageHeader";
import { LoadingBlock, QueryFallback } from "../components/QueryFallback";
import { SetupWizard } from "../features/onboarding/SetupWizard";
import { usePermissions } from "../session";
import { formatTime, parseIndexingStrategy } from "../utils/format";

type SortKey = "updated" | "name";
type ViewMode = "grid" | "list";

export function KnowledgeBasesPage() {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const navigate = useNavigate();
  const [params] = useSearchParams();
  const queryClient = useQueryClient();
  const knowledgeBases = useKnowledgeBases();
  const presets = usePresets();
  const { canWrite, canDelete, canChat } = usePermissions();
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState<SortKey>("updated");
  const [viewMode, setViewMode] = useState<ViewMode>("grid");
  const [createOpen, setCreateOpen] = useState(params.get("new") === "1");
  const [wizardOpen, setWizardOpen] = useState(params.get("setup") === "1");
  const [creating, setCreating] = useState(false);
  const [presetInfo, setPresetInfo] = useState<import("../api/types").PresetSummary | null>(null);
  const [presetValue, setPresetValue] = useState("");
  const [form] = Form.useForm<{ name: string; description?: string; preset?: string }>();

  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return [...(knowledgeBases.data ?? [])]
      .filter((kb) => !needle || kb.name.toLowerCase().includes(needle) || kb.description.toLowerCase().includes(needle))
      .sort((left, right) => {
        if (sort === "name") return left.name.localeCompare(right.name);
        return new Date(right.updatedAt).getTime() - new Date(left.updatedAt).getTime();
      });
  }, [knowledgeBases.data, search, sort]);

  async function create(values: { name: string; description?: string; preset?: string }) {
    if (creating) return;
    setCreating(true);
    try {
      const [presetName, presetVersion] = (values.preset ?? "").split("@");
      const created = await api<KnowledgeBase>("/knowledge-bases", jsonInit({
        name: values.name.trim(),
        description: values.description ?? "",
        presetName: presetName ?? "",
        presetVersion: presetVersion ?? "",
      }));
      message.success(t("knowledgeBase.created"));
      setCreateOpen(false);
      form.resetFields();
      setPresetInfo(null);
      setPresetValue("");
      await queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBases });
      if (created?.id) navigate(`/knowledge-bases/${created.id}`);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("knowledgeBase.createFailed"));
    } finally {
      setCreating(false);
    }
  }

  function remove(kb: KnowledgeBase) {
    modal.confirm({
      title: t("settings.deleteTitle", { name: kb.name }),
      content: t("knowledgeBase.deleteConfirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        try {
          await api(`/knowledge-bases/${kb.id}`, { method: "DELETE" });
          message.success(t("settings.deleted"));
          await queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBases });
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("knowledgeBase.deleteFailed"));
        }
      },
    });
  }

  function buildKbMenu(kb: KnowledgeBase) {
    return {
      items: [
        { key: "open", label: t("knowledgeBase.details"), icon: <FileTextOutlined /> },
        { key: "settings", label: t("knowledgeBase.settings"), icon: <SettingOutlined /> },
        ...(canChat ? [{ key: "chat", label: t("knowledgeBase.chat"), icon: <MessageOutlined /> }] : []),
        ...(canDelete ? [{ key: "delete", label: t("common.delete"), icon: <DeleteOutlined />, danger: true }] : []),
      ],
      onClick: ({ key, domEvent }: { key: string; domEvent: { stopPropagation: () => void } }) => {
        domEvent.stopPropagation();
        if (key === "open") navigate(`/knowledge-bases/${kb.id}`);
        if (key === "settings") navigate(`/knowledge-bases/${kb.id}?settings=1`);
        if (key === "chat") navigate(`/chat?kb=${encodeURIComponent(kb.id)}`);
        if (key === "delete") remove(kb);
      },
    };
  }

  function buildKbMeta(kb: KnowledgeBase) {
    const strategy = parseIndexingStrategy(kb.indexingStrategy);
    const capabilities = strategy
      ? ([
          strategy.vector_enabled && t("knowledgeBase.vector"),
          strategy.keyword_enabled && t("knowledgeBase.keyword"),
          strategy.wiki_enabled && t("knowledgeBase.wiki"),
          strategy.graph_enabled && t("knowledgeBase.graph"),
        ].filter(Boolean) as string[])
      : [];
    const emblem = kb.name.trim()[0]?.toUpperCase() || "K";
    const openButton = (
      <Button
        type="text"
        className="kb-open-btn"
        aria-label={`${t("knowledgeBase.open")} · ${kb.name}`}
        onClick={(event) => {
          event.stopPropagation();
          navigate(`/knowledge-bases/${kb.id}`);
        }}
      >
        <span>{t("knowledgeBase.open")}</span>
        <RightOutlined className="kb-open-arrow" aria-hidden="true" />
      </Button>
    );
    const moreMenu = (
      <Dropdown menu={buildKbMenu(kb)} trigger={["click"]}>
        <Button
          type="text"
          size="small"
          className="kb-card-more"
          icon={<MoreOutlined />}
          aria-label={`${t("common.more")} · ${kb.name}`}
          onClick={(event) => event.stopPropagation()}
        />
      </Dropdown>
    );
    const capabilityPills = capabilities.length > 0
      ? capabilities.map((label) => <span key={label} className="kb-cap-pill">{label}</span>)
      : <span className="kb-cap-pill kb-cap-pill-muted">{t("knowledgeBase.noCapability")}</span>;
    return { emblem, openButton, moreMenu, capabilityPills };
  }

  const headerActions = canWrite ? (
    <Space wrap size={10}>
      <Button shape="round" onClick={() => setWizardOpen(true)}>{t("setup.open")}</Button>
      <Button data-testid="kb-create-open" type="primary" shape="round" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>
        {t("knowledgeBase.new")}
      </Button>
    </Space>
  ) : undefined;

  return (
    <div className="page">
      <PageHeader title={t("knowledgeBase.title")} description={t("knowledgeBase.description")} extra={headerActions} />
      <div className="kb-workspace-bar">
        <div className="kb-workspace-controls">
          <Input
            allowClear
            className="recessed-input kb-search-input"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            prefix={<SearchOutlined />}
            placeholder={t("knowledgeBase.searchPlaceholder")}
            aria-label={t("knowledgeBase.searchPlaceholder")}
          />
          <Select<SortKey>
            className="recessed-select kb-sort-select"
            value={sort}
            onChange={setSort}
            aria-label={t("knowledgeBase.sort")}
            options={[
              { value: "updated", label: t("knowledgeBase.sortUpdated") },
              { value: "name", label: t("knowledgeBase.sortName") },
            ]}
          />
          {rows.length > 0 && (
            <span className="kb-count-pill">
              {t("knowledgeBase.count", { defaultValue: "共 {{count}} 个知识库", count: rows.length })}
            </span>
          )}
        </div>
        {rows.length > 0 && (
          <Segmented<ViewMode>
            value={viewMode}
            onChange={setViewMode}
            options={[
              {
                value: "grid",
                icon: <AppstoreOutlined aria-hidden="true" />,
                label: t("knowledgeBase.viewGrid", { defaultValue: "卡片视图" }),
              },
              {
                value: "list",
                icon: <BarsOutlined aria-hidden="true" />,
                label: t("knowledgeBase.viewList", { defaultValue: "列表视图" }),
              },
            ]}
          />
        )}
      </div>
      {knowledgeBases.isLoading && <LoadingBlock variant="cards" />}
      {knowledgeBases.error && <QueryFallback error={knowledgeBases.error} retry={() => void knowledgeBases.refetch()} />}
      {knowledgeBases.data && rows.length === 0 && (
        <EmptyState
          description={search ? t("knowledgeBase.noMatch") : t("knowledgeBase.empty")}
          action={search ? () => setSearch("") : canWrite ? () => setCreateOpen(true) : undefined}
          actionLabel={search ? t("knowledgeBase.clearFilters", { defaultValue: "清除筛选" }) : canWrite ? t("knowledgeBase.emptyAction") : undefined}
        />
      )}

      {rows.length > 0 && viewMode === "grid" && (
        <div className="kb-grid">
          {rows.map((kb) => {
            const { emblem, openButton, moreMenu, capabilityPills } = buildKbMeta(kb);
            return (
              <Card
                key={kb.id}
                className="kb-card"
                onClick={() => navigate(`/knowledge-bases/${kb.id}`)}
              >
                <div className="kb-card-body">
                  <div className="kb-card-head">
                    <div className="kb-card-title-group">
                      <span className="kb-card-emblem" aria-hidden="true">{emblem}</span>
                      <div className="kb-card-heading">
                        <Typography.Title level={4} ellipsis={{ tooltip: kb.name }}>{kb.name}</Typography.Title>
                        <span className="kb-access-dot">{t("knowledgeBase.readable")}</span>
                      </div>
                    </div>
                    {moreMenu}
                  </div>
                  <Typography.Paragraph ellipsis={{ rows: 2, tooltip: kb.description || undefined }} className="kb-description">
                    {kb.description || t("knowledgeBase.noDescription")}
                  </Typography.Paragraph>
                  <div className="kb-capabilities">{capabilityPills}</div>
                  <div className="kb-card-foot">
                    <span className="kb-meta">
                      {t("common.updatedAt")} {formatTime(kb.updatedAt)}
                    </span>
                    {openButton}
                  </div>
                </div>
              </Card>
            );
          })}
        </div>
      )}

      {rows.length > 0 && viewMode === "list" && (
        <div className="kb-list-shell">
          {rows.map((kb) => {
            const { emblem, openButton, moreMenu, capabilityPills } = buildKbMeta(kb);
            return (
              <div
                key={kb.id}
                className="kb-list-row"
                onClick={() => navigate(`/knowledge-bases/${kb.id}`)}
              >
                <div className="kb-list-identity">
                  <span className="kb-card-emblem" aria-hidden="true">{emblem}</span>
                  <div className="kb-list-text">
                    <span className="kb-list-name" title={kb.name}>{kb.name}</span>
                    <span className="kb-list-desc" title={kb.description || t("knowledgeBase.noDescription")}>{kb.description || t("knowledgeBase.noDescription")}</span>
                  </div>
                </div>
                <div className="kb-capabilities kb-list-caps">{capabilityPills}</div>
                <span className="kb-meta kb-list-time">{formatTime(kb.updatedAt)}</span>
                <div className="kb-list-actions" onClick={(event) => event.stopPropagation()}>
                  {openButton}
                  {moreMenu}
                </div>
              </div>
            );
          })}
        </div>
      )}

      <Modal
        open={createOpen}
        title={t("knowledgeBase.new")}
        okText={t("common.create")}
        cancelText={t("common.cancel")}
        confirmLoading={creating}
        onCancel={() => { setCreateOpen(false); form.resetFields(); setPresetInfo(null); setPresetValue(""); }}
        onOk={() => form.submit()}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" onFinish={(values) => void create(values)}>
          <Form.Item label={t("knowledgeBase.name")} name="name" rules={[{ required: true, message: t("knowledgeBase.nameRequired") }]}>
            <Input data-testid="kb-name-input" maxLength={255} placeholder={t("knowledgeBase.namePlaceholder")} autoFocus />
          </Form.Item>
          <Form.Item label={t("knowledgeBase.descriptionField")} name="description">
            <Input.TextArea rows={3} placeholder={t("knowledgeBase.descriptionPlaceholder")} />
          </Form.Item>
          <Form.Item label={t("knowledgeBase.preset")} name="preset" extra={t("knowledgeBase.presetHint")} className="preset-field">
            <Select
              data-testid="kb-preset-select"
              allowClear
              placeholder={t("knowledgeBase.presetNone")}
              loading={presets.isLoading}
              value={presetValue || undefined}
              onChange={(value: string) => {
                setPresetValue(value ?? "");
                setPresetInfo((presets.data?.items ?? []).find((preset) => `${preset.name}@${preset.version}` === value) ?? null);
              }}
              options={(presets.data?.items ?? []).map((preset) => ({
                value: `${preset.name}@${preset.version}`,
                label: `${preset.displayName} · ${preset.version}${preset.source === "tenant" ? ` · ${preset.name}` : ""}`,
              }))}
            />
            {presetInfo ? (
              <Alert
                data-testid="kb-preset-info"
                className="preset-info"
                type="info"
                showIcon
                title={presetInfo.description || presetInfo.displayName}
                description={`${t("knowledgeBase.presetFormats")}: ${presetInfo.formats.join(", ")}`}
              />
            ) : null}
          </Form.Item>
        </Form>
      </Modal>
      <SetupWizard open={wizardOpen} onClose={() => setWizardOpen(false)} />
    </div>
  );
}
