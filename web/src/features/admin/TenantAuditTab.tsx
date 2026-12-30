import { DownloadOutlined, ReloadOutlined, SafetyOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Flex, Input, Select, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { LONG_REQUEST_TIMEOUT_MS, api, apiBlob, triggerBlobDownload } from "../../api/client";
import { queryKeys, useAuditEvents, type AuditFilters } from "../../api/hooks";
import type { AuditChainVerifyResponse, AuditEvent, TenantOverview } from "../../api/types";
import { useApiMutation } from "../../api/useApiMutation";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { usePermissions } from "../../session";
import { AUDIT_ACTION_VALUES, AUDIT_RESOURCE_VALUES, auditActionLabel, auditResourceLabel } from "../../utils/enums";
import { formatTime } from "../../utils/format";
import { ProvenanceAuditCard } from "./ProvenanceAuditCard";

const auditExportLimit = 500;

export function TenantAuditTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const { me } = usePermissions();

  const [auditDraft, setAuditDraft] = useState<{
    actorId: string;
    action: string;
    resourceType: string;
    allowed: "" | "true" | "false";
  }>({ actorId: "", action: "", resourceType: "", allowed: "" });
  const [auditFilters, setAuditFilters] = useState<AuditFilters>({});
  const [auditPage, setAuditPage] = useState(1);
  const [auditPageSize, setAuditPageSize] = useState(20);
  const [auditVerifyResult, setAuditVerifyResult] = useState<AuditChainVerifyResponse | null>(null);

  const appliedAuditFilters = useMemo<AuditFilters>(() => ({
    ...auditFilters,
    limit: auditPageSize,
    offset: (auditPage - 1) * auditPageSize,
  }), [auditFilters, auditPage, auditPageSize]);
  const audit = useAuditEvents(appliedAuditFilters, active);
  const auditRows = audit.data?.items ?? [];
  const auditTotal = audit.data?.total ?? 0;
  const auditTable = useRemainingTableHeight({
    active,
    minHeight: 200,
    deps: [auditRows.length, auditPage, auditPageSize],
  });

  const exportAuditMutation = useApiMutation<{ blob: Blob; filename: string }, "csv" | "jsonl">({
    mutationFn: (format) => {
      const params = new URLSearchParams();
      if (auditFilters.actorId) params.set("actorId", auditFilters.actorId);
      if (auditFilters.action) params.set("action", auditFilters.action);
      if (auditFilters.resourceType) params.set("resourceType", auditFilters.resourceType);
      if (auditFilters.allowed) params.set("allowed", auditFilters.allowed);
      params.set("format", format);
      return apiBlob(`/audit/export?${params.toString()}`, { timeoutMs: LONG_REQUEST_TIMEOUT_MS });
    },
    errorMessage: t("admin.audit.exportFailed"),
    onSuccess: ({ blob, filename }, format) => {
      const overview = queryClient.getQueryData<TenantOverview>(queryKeys.tenantOverview);
      triggerBlobDownload(blob, filename || `audit-${overview?.id ?? me.principal.tenantId}.${format}`);
    },
  });

  const verifyAuditChainMutation = useApiMutation<AuditChainVerifyResponse, void>({
    mutationFn: () => api<AuditChainVerifyResponse>("/audit/verify", { method: "POST", timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
    invalidateKeys: [["audit"]],
    successMessage: (res) => (res.valid ? t("admin.audit.verifyValid", { checked: res.checkedCount, lastSeq: res.lastSeq }) : null),
    errorMessage: t("admin.audit.verifyFailed"),
    onSuccess: (res) => {
      setAuditVerifyResult(res);
      if (!res.valid) {
        message.error(t("admin.audit.verifyBroken", { seq: res.brokenAtSeq ?? 0, reason: res.brokenReason ?? "" }));
      }
    },
  });

  function applyAuditFilters() {
    setAuditPage(1);
    setAuditFilters({
      actorId: auditDraft.actorId.trim() || undefined,
      action: auditDraft.action.trim() || undefined,
      resourceType: auditDraft.resourceType.trim() || undefined,
      allowed: auditDraft.allowed || undefined,
    });
  }

  function resetAuditFilters() {
    setAuditDraft({ actorId: "", action: "", resourceType: "", allowed: "" });
    setAuditFilters({});
    setAuditPage(1);
  }

  const auditColumns: TableColumnsType<AuditEvent> = [
    { title: t("admin.audit.time"), dataIndex: "createdAt", key: "createdAt", width: 180, render: (value: string) => formatTime(value) },
    {
      title: t("admin.audit.actor"),
      key: "actor",
      width: 190,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text>{row.actorId || "-"}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.ipAddress || "-"}</Typography.Text>
        </Flex>
      ),
    },
    { title: t("admin.audit.action"), dataIndex: "action", key: "action", width: 190, ellipsis: true, render: (value: string) => auditActionLabel(t, value) },
    {
      title: t("admin.audit.resource"),
      key: "resource",
      width: 220,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text>{row.resourceType ? auditResourceLabel(t, row.resourceType) : "-"}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.resourceId || "-"}</Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.audit.allowed"),
      key: "allowed",
      width: 100,
      render: (_, row) => (row.allowed ? <Tag color="green">{t("admin.audit.allow")}</Tag> : <Tag color="red">{t("admin.audit.deny")}</Tag>),
    },
    {
      title: t("admin.audit.reason"),
      dataIndex: "reason",
      key: "reason",
      width: 300,
      ellipsis: true,
      render: (value: string) => <Typography.Text ellipsis={{ tooltip: value }}>{value || "-"}</Typography.Text>,
    },
    { title: t("admin.audit.requestId"), dataIndex: "requestId", key: "requestId", width: 190, render: (value: string) => <span className="mono-small">{value || "-"}</span> },
  ];

  return (
    <div className="admin-stack">
      <Card
        title={t("admin.audit.title")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void audit.refetch()}>{t("common.refresh")}</Button>
            <Button
              size="small"
              shape="round"
              icon={<SafetyOutlined />}
              loading={verifyAuditChainMutation.isPending}
              onClick={() => verifyAuditChainMutation.mutate()}
            >
              {t("admin.audit.verifyChain")}
            </Button>
            <Button
              size="small"
              shape="round"
              icon={<DownloadOutlined />}
              disabled={auditTotal === 0}
              loading={exportAuditMutation.isPending}
              onClick={() => exportAuditMutation.mutate("jsonl")}
            >
              {t("admin.audit.exportJsonl")}
            </Button>
            <Button
              size="small"
              shape="round"
              type="primary"
              icon={<DownloadOutlined />}
              disabled={auditTotal === 0}
              loading={exportAuditMutation.isPending}
              onClick={() => exportAuditMutation.mutate("csv")}
            >
              {t("admin.audit.export")}
            </Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary" className="admin-audit-description">{t("admin.audit.description")}</Typography.Paragraph>
        <div className="admin-filters">
          <label className="admin-filter-field">
            <Typography.Text type="secondary">{t("admin.audit.actor")}</Typography.Text>
            <Input value={auditDraft.actorId} onChange={(event) => setAuditDraft((current) => ({ ...current, actorId: event.target.value }))} placeholder={t("admin.audit.actorPlaceholder")} />
          </label>
          <label className="admin-filter-field">
            <Typography.Text type="secondary">{t("admin.audit.action")}</Typography.Text>
            <Select
              allowClear
              showSearch
              optionFilterProp="label"
              value={auditDraft.action || undefined}
              placeholder={t("admin.audit.allActions")}
              options={AUDIT_ACTION_VALUES.map((value) => ({ value, label: auditActionLabel(t, value) }))}
              onChange={(value) => setAuditDraft((current) => ({ ...current, action: value ?? "" }))}
            />
          </label>
          <label className="admin-filter-field">
            <Typography.Text type="secondary">{t("admin.audit.resource")}</Typography.Text>
            <Select
              allowClear
              showSearch
              optionFilterProp="label"
              value={auditDraft.resourceType || undefined}
              placeholder={t("admin.audit.allResources")}
              options={AUDIT_RESOURCE_VALUES.map((value) => ({ value, label: auditResourceLabel(t, value) }))}
              onChange={(value) => setAuditDraft((current) => ({ ...current, resourceType: value ?? "" }))}
            />
          </label>
          <label className="admin-filter-field">
            <Typography.Text type="secondary">{t("admin.audit.allowed")}</Typography.Text>
            <Select
              allowClear
              value={auditDraft.allowed || undefined}
              placeholder={t("admin.audit.all")}
              options={[
                { value: "true", label: t("admin.audit.allow") },
                { value: "false", label: t("admin.audit.deny") },
              ]}
              onChange={(value) => setAuditDraft((current) => ({ ...current, allowed: (value as "true" | "false" | undefined) ?? "" }))}
            />
          </label>
          <Space wrap className="admin-filter-actions">
            <Button type="primary" onClick={applyAuditFilters}>{t("admin.audit.query")}</Button>
            <Button onClick={resetAuditFilters}>{t("admin.audit.reset")}</Button>
          </Space>
        </div>
        {auditVerifyResult && (
          <Alert
            className="settings-alert"
            type={auditVerifyResult.valid ? "success" : "error"}
            showIcon
            title={
              auditVerifyResult.valid
                ? t("admin.audit.verifyValid", { checked: auditVerifyResult.checkedCount, lastSeq: auditVerifyResult.lastSeq })
                : t("admin.audit.verifyBroken", { seq: auditVerifyResult.brokenAtSeq ?? 0, reason: auditVerifyResult.brokenReason ?? "" })
            }
            description={`alg=${auditVerifyResult.algorithm} · head=${auditVerifyResult.headHash.slice(0, 16)}… · legacy=${auditVerifyResult.legacyCount}`}
          />
        )}
        <Alert className="settings-alert admin-audit-hint" type="info" showIcon title={t("admin.audit.exportHint", { count: auditExportLimit })} />
        {audit.isLoading && <LoadingBlock />}
        {audit.error && <QueryFallback error={audit.error} retry={() => void audit.refetch()} />}
        {audit.data && auditTotal === 0 && <Alert type="info" showIcon title={t("admin.audit.empty")} />}
        {auditTotal > 0 && (
          <div ref={auditTable.ref} className="capped-table capped-table-audit">
            <Table<AuditEvent>
              size="middle"
              rowKey="id"
              columns={auditColumns}
              dataSource={auditRows}
              pagination={{
                current: auditPage,
                pageSize: auditPageSize,
                total: auditTotal,
                showTotal: (total) => t("admin.audit.total", { total }),
                showSizeChanger: true,
                pageSizeOptions: [20, 50, 100],
                onChange: (page, size) => {
                  setAuditPage(size === auditPageSize ? page : 1);
                  setAuditPageSize(size);
                },
              }}
              scroll={{ x: 1340, y: auditTable.maxHeight }}
            />
          </div>
        )}
      </Card>
      <ProvenanceAuditCard active={active} />
    </div>
  );
}
