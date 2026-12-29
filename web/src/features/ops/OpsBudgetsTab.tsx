import { DeleteOutlined, EditOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Col, Drawer, Flex, InputNumber, Row, Select, Space, Statistic, Switch, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useKnowledgeBases, useModelUsageSummary } from "../../api/hooks";
import type {
  KnowledgeBaseModelUsage,
  ModelBudgetPolicy,
  ModelBudgetPolicyUpsertRequest,
  ModelBudgetStatus,
  ModelUsageByModel,
} from "../../api/types";

type BudgetDraft = {
  knowledgeBaseId: string;
  dailyTokenWarn: number;
  dailyTokenLimit: number;
  monthlyTokenWarn: number;
  monthlyTokenLimit: number;
  dailyCostWarnUsd: number;
  dailyCostLimitUsd: number;
  monthlyCostWarnUsd: number;
  monthlyCostLimitUsd: number;
  enabled: boolean;
};

function emptyDraft(): BudgetDraft {
  return {
    knowledgeBaseId: "",
    dailyTokenWarn: 0,
    dailyTokenLimit: 0,
    monthlyTokenWarn: 0,
    monthlyTokenLimit: 0,
    dailyCostWarnUsd: 0,
    dailyCostLimitUsd: 0,
    monthlyCostWarnUsd: 0,
    monthlyCostLimitUsd: 0,
    enabled: true,
  };
}

function draftFromPolicy(policy: ModelBudgetPolicy): BudgetDraft {
  return {
    knowledgeBaseId: policy.knowledgeBaseId,
    dailyTokenWarn: policy.dailyTokenWarn,
    dailyTokenLimit: policy.dailyTokenLimit,
    monthlyTokenWarn: policy.monthlyTokenWarn,
    monthlyTokenLimit: policy.monthlyTokenLimit,
    dailyCostWarnUsd: policy.dailyCostWarnUsd,
    dailyCostLimitUsd: policy.dailyCostLimitUsd,
    monthlyCostWarnUsd: policy.monthlyCostWarnUsd,
    monthlyCostLimitUsd: policy.monthlyCostLimitUsd,
    enabled: policy.enabled,
  };
}

export function buildBudgetPolicyPayload(draft: BudgetDraft): ModelBudgetPolicyUpsertRequest {
  return {
    knowledge_base_id: draft.knowledgeBaseId.trim(),
    daily_token_warn: Math.max(0, Math.floor(draft.dailyTokenWarn || 0)),
    daily_token_limit: Math.max(0, Math.floor(draft.dailyTokenLimit || 0)),
    monthly_token_warn: Math.max(0, Math.floor(draft.monthlyTokenWarn || 0)),
    monthly_token_limit: Math.max(0, Math.floor(draft.monthlyTokenLimit || 0)),
    daily_cost_warn_usd: Math.max(0, Number(draft.dailyCostWarnUsd || 0)),
    daily_cost_limit_usd: Math.max(0, Number(draft.dailyCostLimitUsd || 0)),
    monthly_cost_warn_usd: Math.max(0, Number(draft.monthlyCostWarnUsd || 0)),
    monthly_cost_limit_usd: Math.max(0, Number(draft.monthlyCostLimitUsd || 0)),
    enabled: draft.enabled,
  };
}

function formatTokens(value: number): string {
  return value.toLocaleString();
}

function formatUSD(value: number): string {
  return `$${value.toFixed(4)}`;
}

function formatPair(warn: number, limit: number, format: (v: number) => string): string {
  const warnText = warn > 0 ? format(warn) : "—";
  const limitText = limit > 0 ? format(limit) : "—";
  return `${warnText} / ${limitText}`;
}

export function OpsBudgetsTab({ active = true }: { active?: boolean } = {}) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const [days, setDays] = useState(30);
  const [kbFilter, setKbFilter] = useState("");
  const usage = useModelUsageSummary(days, kbFilter, active);
  const knowledgeBases = useKnowledgeBases();

  const [drawerOpen, setDrawerOpen] = useState(false);
  const [editingScope, setEditingScope] = useState<string | null>(null);
  const [draft, setDraft] = useState<BudgetDraft>(emptyDraft);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  const kbOptions = useMemo(() => {
    return (knowledgeBases.data ?? []).map((kb) => ({ value: kb.id, label: kb.name }));
  }, [knowledgeBases.data]);

  function refresh() {
    void queryClient.invalidateQueries({ queryKey: queryKeys.modelUsage(days, kbFilter) });
    void queryClient.invalidateQueries({ queryKey: queryKeys.modelBudgets });
  }

  function startCreate() {
    setEditingScope(null);
    setDraft(emptyDraft());
    setError("");
    setDrawerOpen(true);
  }

  function startEdit(policy: ModelBudgetPolicy) {
    setEditingScope(policy.knowledgeBaseId);
    setDraft(draftFromPolicy(policy));
    setError("");
    setDrawerOpen(true);
  }

  async function savePolicy() {
    setSaving(true);
    setError("");
    try {
      await api<ModelBudgetPolicy>("/ops/model-budgets", jsonInit(buildBudgetPolicyPayload(draft), "PUT"));
      message.success(t("ops.budgetsSaved"));
      setDrawerOpen(false);
      refresh();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("ops.actionFailed"));
    } finally {
      setSaving(false);
    }
  }

  function removePolicy(policy: ModelBudgetPolicy) {
    modal.confirm({
      title: policy.knowledgeBaseId ? (policy.knowledgeBaseName || policy.knowledgeBaseId) : t("ops.budgetsScopeOrg"),
      content: t("ops.budgetsDeleteConfirm"),
      okButtonProps: { danger: true },
      onOk: async () => {
        try {
          const suffix = policy.knowledgeBaseId ? `?knowledgeBaseId=${encodeURIComponent(policy.knowledgeBaseId)}` : "";
          await api(`/ops/model-budgets${suffix}`, { method: "DELETE" });
          message.success(t("ops.budgetsDeleted"));
          refresh();
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("ops.actionFailed"));
        }
      },
    });
  }

  const budgetStatuses = usage.data?.budgetStatuses ?? [];
  const orgScopeLabel = t("ops.budgetsScopeOrg");
  const alertBanner = useMemo(() => {
    let hasExceeded = false;
    const parts: string[] = [];
    for (const item of usage.data?.budgetStatuses ?? []) {
      if (!item.policy.enabled || (item.status !== "warning" && item.status !== "exceeded")) continue;
      if (item.status === "exceeded") hasExceeded = true;
      const label = item.policy.knowledgeBaseId ? (item.policy.knowledgeBaseName || item.policy.knowledgeBaseId) : orgScopeLabel;
      const reasons = item.alerts.map((a) => `${a.window} ${a.metric} (${a.current} >= ${a.threshold})`).join(", ");
      parts.push(`${label}: ${reasons}`);
    }
    return {
      hasAlerts: parts.length > 0,
      hasExceeded,
      description: parts.join(" · "),
    };
  }, [usage.data?.budgetStatuses, orgScopeLabel]);

  const policyColumns: TableColumnsType<ModelBudgetStatus> = [
    {
      title: t("ops.budgetsScope"),
      key: "scope",
      width: 200,
      render: (_, row) => (
        row.policy.knowledgeBaseId ? (
          <Space orientation="vertical" size={0}>
            <Tag color="blue">{t("ops.budgetsScopeKb")}</Tag>
            <Typography.Text strong>{row.policy.knowledgeBaseName || row.policy.knowledgeBaseId}</Typography.Text>
          </Space>
        ) : (
          <Tag color="purple">{t("ops.budgetsScopeOrg")}</Tag>
        )
      ),
    },
    {
      title: t("ops.budgetsStatus"),
      key: "status",
      width: 130,
      render: (_, row) => {
        if (!row.policy.enabled) return <Tag>{t("ops.budgetsDisabled")}</Tag>;
        if (row.status === "exceeded") return <Tag color="red">{t("ops.budgetsStatusExceeded")}</Tag>;
        if (row.status === "warning") return <Tag color="orange">{t("ops.budgetsStatusWarning")}</Tag>;
        return <Tag color="green">{t("ops.budgetsStatusOk")}</Tag>;
      },
    },
    {
      title: t("ops.budgetsCurrentUsage"),
      key: "current",
      width: 220,
      render: (_, row) => (
        <Space orientation="vertical" size={0}>
          <Typography.Text>{formatTokens(row.dailyTokens)} / {formatTokens(row.monthlyTokens)} tok</Typography.Text>
          <Typography.Text type="secondary">{formatUSD(row.dailyCostUsd)} / {formatUSD(row.monthlyCostUsd)}</Typography.Text>
        </Space>
      ),
    },
    {
      title: t("ops.budgetsDailyTokens"),
      key: "dailyTokens",
      width: 170,
      render: (_, row) => formatPair(row.policy.dailyTokenWarn, row.policy.dailyTokenLimit, formatTokens),
    },
    {
      title: t("ops.budgetsMonthlyTokens"),
      key: "monthlyTokens",
      width: 170,
      render: (_, row) => formatPair(row.policy.monthlyTokenWarn, row.policy.monthlyTokenLimit, formatTokens),
    },
    {
      title: t("ops.budgetsDailyCost"),
      key: "dailyCost",
      width: 170,
      render: (_, row) => formatPair(row.policy.dailyCostWarnUsd, row.policy.dailyCostLimitUsd, formatUSD),
    },
    {
      title: t("ops.budgetsMonthlyCost"),
      key: "monthlyCost",
      width: 170,
      render: (_, row) => formatPair(row.policy.monthlyCostWarnUsd, row.policy.monthlyCostLimitUsd, formatUSD),
    },
    {
      title: t("admin.modelProviders.actions"),
      key: "actions",
      width: 160,
      render: (_, row) => (
        <Space size={6}>
          <Button size="small" icon={<EditOutlined />} onClick={() => startEdit(row.policy)}>{t("admin.modelProviders.edit")}</Button>
          <Button size="small" danger icon={<DeleteOutlined />} onClick={() => removePolicy(row.policy)}>{t("admin.modelProviders.delete")}</Button>
        </Space>
      ),
    },
  ];

  const kbUsageColumns: TableColumnsType<KnowledgeBaseModelUsage> = [
    {
      title: t("ops.budgetsColumnKb"),
      key: "kb",
      render: (_, row) => row.knowledgeBaseId ? (row.knowledgeBaseName || row.knowledgeBaseId) : t("ops.budgetsOrgUnscoped"),
    },
    {
      title: t("ops.budgetsColumnDaily"),
      key: "daily",
      render: (_, row) => `${formatTokens(row.dailyTokens)} · ${formatUSD(row.dailyCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnMonthly"),
      key: "monthly",
      render: (_, row) => `${formatTokens(row.monthlyTokens)} · ${formatUSD(row.monthlyCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnWindow"),
      key: "window",
      render: (_, row) => `${formatTokens(row.windowTokens)} · ${formatUSD(row.windowCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnRequests"),
      key: "requests",
      render: (_, row) => `${row.requestCount} / ${row.fallbackCount}`,
    },
  ];

  const modelUsageColumns: TableColumnsType<ModelUsageByModel> = [
    {
      title: t("ops.budgetsColumnModel"),
      key: "model",
      render: (_, row) => (
        <Space size={6}>
          <Typography.Text strong>{row.model}</Typography.Text>
          {row.provider ? <Typography.Text type="secondary">{row.provider}</Typography.Text> : null}
        </Space>
      ),
    },
    {
      title: t("ops.budgetsColumnOperation"),
      dataIndex: "operation",
      key: "operation",
      width: 110,
      render: (value: string) => <Tag>{value}</Tag>,
    },
    {
      title: t("ops.budgetsColumnDaily"),
      key: "daily",
      render: (_, row) => `${formatTokens(row.dailyTokens)} · ${formatUSD(row.dailyCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnMonthly"),
      key: "monthly",
      render: (_, row) => `${formatTokens(row.monthlyTokens)} · ${formatUSD(row.monthlyCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnWindow"),
      key: "window",
      render: (_, row) => `${formatTokens(row.windowTokens)} · ${formatUSD(row.windowCostUsd)}`,
    },
    {
      title: t("ops.budgetsColumnRequests"),
      key: "requests",
      render: (_, row) => `${row.requestCount} / ${row.fallbackCount}`,
    },
  ];

  return (
    <Flex vertical gap={16} className="ops-stack">
      <Flex justify="space-between" align="center" wrap gap={12}>
        <Typography.Text type="secondary">{t("ops.budgetsDisclaimer")}</Typography.Text>
        <Space wrap>
          <Select
            aria-label={t("ops.budgetsColumnKb")}
            style={{ width: 200 }}
            value={kbFilter}
            onChange={setKbFilter}
            options={[{ value: "", label: t("ops.budgetsAllKbs") }, ...kbOptions]}
          />
          <Select
            style={{ width: 130 }}
            value={days}
            onChange={setDays}
            options={[
              { value: 7, label: t("ops.budgetsWindow7") },
              { value: 30, label: t("ops.budgetsWindow30") },
              { value: 90, label: t("ops.budgetsWindow90") },
            ]}
          />
          <Button icon={<ReloadOutlined />} onClick={refresh}>{t("common.refresh")}</Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={startCreate}>{t("ops.budgetsAddPolicy")}</Button>
        </Space>
      </Flex>

      {usage.error ? <Alert type="error" showIcon title={usage.error.message} /> : null}

      {alertBanner.hasAlerts ? (
        <Alert
          type={alertBanner.hasExceeded ? "error" : "warning"}
          showIcon
          title={t("ops.budgetsActiveAlertTitle")}
          description={alertBanner.description}
        />
      ) : null}

      <Row gutter={[12, 12]}>
        <Col xs={12} md={4}>
          <Card size="small"><Statistic title={t("ops.budgetsTodayTokens")} value={usage.data?.today.totalTokens ?? 0} /></Card>
        </Col>
        <Col xs={12} md={5}>
          <Card size="small"><Statistic title={t("ops.budgetsTodayCost")} value={usage.data?.today.estimatedCostUsd ?? 0} precision={4} prefix="$" /></Card>
        </Col>
        <Col xs={12} md={5}>
          <Card size="small"><Statistic title={t("ops.budgetsMonthTokens")} value={usage.data?.month.totalTokens ?? 0} /></Card>
        </Col>
        <Col xs={12} md={5}>
          <Card size="small"><Statistic title={t("ops.budgetsMonthCost")} value={usage.data?.month.estimatedCostUsd ?? 0} precision={4} prefix="$" /></Card>
        </Col>
        <Col xs={24} md={5}>
          <Card size="small"><Statistic title={t("ops.budgetsWindowFallbacks")} value={usage.data?.window.fallbackCount ?? 0} /></Card>
        </Col>
      </Row>

      <Card title={t("ops.budgetsPoliciesTitle")}>
        <Table
          rowKey={(row) => row.policy.id || row.policy.knowledgeBaseId || "org"}
          size="middle"
          columns={policyColumns}
          dataSource={budgetStatuses}
          loading={usage.isLoading}
          pagination={false}
          scroll={{ x: 1100 }}
          locale={{ emptyText: t("ops.budgetsNoPolicies") }}
        />
      </Card>

      <Card title={t("ops.budgetsByKbTitle")}>
        <Table
          rowKey={(row) => row.knowledgeBaseId || "_org"}
          size="middle"
          columns={kbUsageColumns}
          dataSource={usage.data?.byKnowledgeBase ?? []}
          loading={usage.isLoading}
          pagination={false}
          scroll={{ x: 760 }}
          locale={{ emptyText: t("ops.budgetsNoUsage") }}
        />
      </Card>

      <Card title={t("ops.budgetsByModelTitle")}>
        <Table
          rowKey={(row) => `${row.model}:${row.provider}:${row.operation}`}
          size="middle"
          columns={modelUsageColumns}
          dataSource={usage.data?.byModel ?? []}
          loading={usage.isLoading}
          pagination={false}
          scroll={{ x: 760 }}
          locale={{ emptyText: t("ops.budgetsNoUsage") }}
        />
      </Card>

      <Drawer
        open={drawerOpen}
        onClose={() => setDrawerOpen(false)}
        size={480}
        title={editingScope !== null ? t("ops.budgetsEditPolicy") : t("ops.budgetsAddPolicy")}
        extra={<Button type="primary" loading={saving} onClick={() => void savePolicy()}>{t("admin.modelProviders.save")}</Button>}
      >
        <Flex vertical gap={12}>
          <label>
            <Typography.Text strong>{t("ops.budgetsScope")}</Typography.Text>
            <Select
              style={{ width: "100%" }}
              disabled={editingScope !== null}
              value={draft.knowledgeBaseId}
              onChange={(value) => setDraft((cur) => ({ ...cur, knowledgeBaseId: value }))}
              options={[{ value: "", label: t("ops.budgetsScopeOrg") }, ...kbOptions]}
            />
          </label>
          <Flex align="center" gap={8}>
            <Switch checked={draft.enabled} onChange={(checked) => setDraft((cur) => ({ ...cur, enabled: checked }))} />
            <Typography.Text>{t("ops.budgetsFieldEnabled")}</Typography.Text>
          </Flex>
          <label>
            <Typography.Text>{t("ops.budgetsFieldDailyTokenWarn")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} value={draft.dailyTokenWarn} onChange={(v) => setDraft((cur) => ({ ...cur, dailyTokenWarn: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldDailyTokenLimit")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} value={draft.dailyTokenLimit} onChange={(v) => setDraft((cur) => ({ ...cur, dailyTokenLimit: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldMonthlyTokenWarn")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} value={draft.monthlyTokenWarn} onChange={(v) => setDraft((cur) => ({ ...cur, monthlyTokenWarn: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldMonthlyTokenLimit")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} value={draft.monthlyTokenLimit} onChange={(v) => setDraft((cur) => ({ ...cur, monthlyTokenLimit: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldDailyCostWarn")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} step={0.1} precision={4} value={draft.dailyCostWarnUsd} onChange={(v) => setDraft((cur) => ({ ...cur, dailyCostWarnUsd: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldDailyCostLimit")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} step={0.1} precision={4} value={draft.dailyCostLimitUsd} onChange={(v) => setDraft((cur) => ({ ...cur, dailyCostLimitUsd: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldMonthlyCostWarn")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} step={1} precision={4} value={draft.monthlyCostWarnUsd} onChange={(v) => setDraft((cur) => ({ ...cur, monthlyCostWarnUsd: v ?? 0 }))} />
          </label>
          <label>
            <Typography.Text>{t("ops.budgetsFieldMonthlyCostLimit")}</Typography.Text>
            <InputNumber style={{ width: "100%" }} min={0} step={1} precision={4} value={draft.monthlyCostLimitUsd} onChange={(v) => setDraft((cur) => ({ ...cur, monthlyCostLimitUsd: v ?? 0 }))} />
          </label>
          {error ? <Alert type="error" showIcon title={error} /> : null}
        </Flex>
      </Drawer>
    </Flex>
  );
}
