import {
  CheckCircleOutlined,
  DownloadOutlined,
  ExclamationCircleOutlined,
  PlusOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
} from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Card,
  Drawer,
  Flex,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Table,
  Tag,
  Typography,
  type TableColumnsType,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, apiBlob, jsonInit, triggerBlobDownload } from "../../api/client";
import {
  queryKeys,
  useAccessReviewCampaignDetail,
  useAccessReviewCampaigns,
  useAccessReviewFindings,
  useKnowledgeBases,
  useTenantMembers,
} from "../../api/hooks";
import type { AccessReviewCampaign, AccessReviewFinding, AccessReviewItem } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import {
  ACCESS_REVIEW_CYCLE_VALUES,
  accessReviewActionLabel,
  accessReviewCycleLabel,
  accessReviewDecisionLabel,
  accessReviewFindingLabel,
  accessReviewGrantRoleLabel,
  accessReviewSeverityLabel,
  accessReviewStatusLabel,
  accessReviewSubjectTypeLabel,
  roleLabel,
} from "../../utils/enums";
import { formatTime } from "../../utils/format";

export function AccessReviewsTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();

  const [inactiveDays, setInactiveDays] = useState(90);
  const [createOpen, setCreateOpen] = useState(false);
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState("");
  const [scopeType, setScopeType] = useState<"tenant" | "knowledge_base">("tenant");
  const [scopeId, setScopeId] = useState("");
  const [cycle, setCycle] = useState("quarterly");
  const [reviewerId, setReviewerId] = useState<string | undefined>(undefined);
  const [dueDays, setDueDays] = useState(14);
  const [selectedCampaignId, setSelectedCampaignId] = useState<string | null>(null);
  const [exporting, setExporting] = useState(false);
  const [busyItemId, setBusyItemId] = useState("");
  const [exceptionItem, setExceptionItem] = useState<AccessReviewItem | null>(null);
  const [exceptionReason, setExceptionReason] = useState("");
  const [exceptionDays, setExceptionDays] = useState(30);

  const findings = useAccessReviewFindings(inactiveDays, active);
  const campaigns = useAccessReviewCampaigns(active);
  const detail = useAccessReviewCampaignDetail(selectedCampaignId, active && Boolean(selectedCampaignId));
  const members = useTenantMembers(active);
  const knowledgeBases = useKnowledgeBases(active);
  const kbNames = useMemo(
    () => new Map((knowledgeBases.data ?? []).map((kb) => [kb.id, kb.name])),
    [knowledgeBases.data],
  );
  const kbOptions = useMemo(
    () => (knowledgeBases.data ?? []).map((kb) => ({ value: kb.id, label: kb.name })),
    [knowledgeBases.data],
  );
  const memberNames = useMemo(
    () => new Map((members.data ?? []).map((m) => [m.userId, m.displayName || m.email || m.userId])),
    [members.data],
  );
  const memberOptions = useMemo(
    () => (members.data ?? []).map((m) => ({ value: m.userId, label: `${m.displayName || m.email || m.userId} (${roleLabel(t, m.role)})` })),
    [members.data, t],
  );

  async function refreshAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ["access-reviews"] }),
      queryClient.invalidateQueries({ queryKey: ["audit"] }),
    ]);
  }

  async function createCampaign() {
    if (!name.trim()) return;
    if (scopeType === "knowledge_base" && !scopeId) return;
    setCreating(true);
    try {
      const dueAt = new Date(Date.now() + Math.max(1, dueDays) * 24 * 60 * 60 * 1000).toISOString();
      const created = await api<AccessReviewCampaign>("/access-reviews", jsonInit({
        name: name.trim(),
        scopeType,
        ...(scopeType === "knowledge_base" ? { scopeId } : {}),
        cycle,
        ...(reviewerId ? { reviewerId } : {}),
        dueAt,
        staleDays: inactiveDays,
      }));
      message.success(t("admin.accessReviews.created"));
      setCreateOpen(false);
      setName("");
      setScopeType("tenant");
      setScopeId("");
      setSelectedCampaignId(created.id);
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setCreating(false);
    }
  }

  async function exportReport(format: "json" | "csv", campaignId?: string) {
    setExporting(true);
    try {
      const params = new URLSearchParams({ format, inactiveDays: String(inactiveDays) });
      if (campaignId) params.set("campaignId", campaignId);
      const fallbackFilename = campaignId ? `access-review-${campaignId}.${format}` : `permissions-snapshot.${format}`;
      const { blob, filename } = await apiBlob(`/access-reviews/export?${params.toString()}`, { fallbackFilename });
      triggerBlobDownload(blob, filename);
      message.success(t("admin.accessReviews.exported"));
      await queryClient.invalidateQueries({ queryKey: ["audit"] });
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setExporting(false);
    }
  }

  async function submitDecision(campaignId: string, item: AccessReviewItem, decision: "confirm" | "revoke" | "exception", reason = "", exceptionExpiresAt?: string): Promise<boolean> {
    setBusyItemId(item.id);
    try {
      await api(`/access-reviews/${encodeURIComponent(campaignId)}/items/${encodeURIComponent(item.id)}/decision`, jsonInit({
        decision,
        ...(reason ? { reason } : {}),
        ...(exceptionExpiresAt ? { exceptionExpiresAt } : {}),
      }));
      message.success(t("admin.accessReviews.decided"));
      await refreshAll();
      await queryClient.invalidateQueries({ queryKey: queryKeys.tenantMembers });
      await queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys });
      return true;
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
      return false;
    } finally {
      setBusyItemId("");
    }
  }

  function confirmRevoke(campaignId: string, item: AccessReviewItem) {
    modal.confirm({
      title: t("admin.accessReviews.revokeConfirmTitle", { label: item.subjectLabel || item.subjectId }),
      content: t("admin.accessReviews.revokeConfirmBody"),
      okText: t("admin.accessReviews.revoke"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        await submitDecision(campaignId, item, "revoke", t("admin.accessReviews.defaultRevokeReason"));
      },
    });
  }

  async function submitException() {
    if (!exceptionItem || !selectedCampaignId || !exceptionReason.trim()) return;
    const expiresAt = new Date(Date.now() + Math.max(1, exceptionDays) * 24 * 60 * 60 * 1000).toISOString();
    const ok = await submitDecision(selectedCampaignId, exceptionItem, "exception", exceptionReason.trim(), expiresAt);
    if (!ok) return;
    setExceptionItem(null);
    setExceptionReason("");
    setExceptionDays(30);
  }

  async function completeCampaign(id: string) {
    try {
      await api(`/access-reviews/${encodeURIComponent(id)}/complete`, { method: "POST" });
      message.success(t("admin.accessReviews.completed"));
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    }
  }

  async function cancelCampaign(id: string) {
    try {
      await api(`/access-reviews/${encodeURIComponent(id)}/cancel`, { method: "POST" });
      message.success(t("admin.accessReviews.cancelled"));
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    }
  }

  const findingColumns: TableColumnsType<AccessReviewFinding> = [
    {
      title: t("admin.accessReviews.findingSeverity"),
      dataIndex: "severity",
      key: "severity",
      width: 100,
      render: (sev: string) => (
        <Tag color={sev === "high" ? "red" : sev === "medium" ? "orange" : "default"}>
          {accessReviewSeverityLabel(t, sev)}
        </Tag>
      ),
    },
    {
      title: t("admin.accessReviews.findingCategory"),
      dataIndex: "category",
      key: "category",
      width: 180,
      render: (v: string) => <Tag>{accessReviewFindingLabel(t, v)}</Tag>,
    },
    {
      title: t("admin.accessReviews.findingTarget"),
      key: "target",
      width: 240,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.subjectLabel}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">
            {accessReviewSubjectTypeLabel(t, row.subjectType)} · {row.subjectId}
          </Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.accessReviews.findingRecommendation"),
      dataIndex: "recommendedAction",
      key: "recommendedAction",
      width: 190,
      render: (action: string) => <Tag color="blue">{accessReviewActionLabel(t, action)}</Tag>,
    },
    { title: t("admin.accessReviews.findingDetail"), dataIndex: "detail", key: "detail" },
  ];

  const campaignColumns: TableColumnsType<AccessReviewCampaign> = [
    {
      title: t("admin.accessReviews.colName"),
      key: "name",
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.name}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.id}</Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.accessReviews.colScope"),
      key: "scope",
      width: 170,
      render: (_, row) => row.scopeType === "knowledge_base"
        ? <Tag color="purple">{kbNames.get(row.scopeId) ?? row.scopeId}</Tag>
        : <Tag color="blue">{t("admin.accessReviews.scopeTenant")}</Tag>,
    },
    {
      title: t("admin.accessReviews.colCycle"),
      dataIndex: "cycle",
      key: "cycle",
      width: 110,
      render: (v: string) => accessReviewCycleLabel(t, v),
    },
    {
      title: t("admin.accessReviews.colReviewer"),
      dataIndex: "reviewerId",
      key: "reviewerId",
      width: 160,
      render: (v: string) => memberNames.get(v) ?? <span className="mono-small">{v}</span>,
    },
    {
      title: t("admin.accessReviews.colProgress"),
      key: "progress",
      width: 220,
      render: (_, row) => (
        <Space size={4} wrap>
          <Tag>{row.summary.totalItems - row.summary.pendingItems}/{row.summary.totalItems}</Tag>
          {row.summary.revokedItems > 0 && <Tag color="red">{accessReviewDecisionLabel(t, "REVOKED")} {row.summary.revokedItems}</Tag>}
          {row.summary.exceptionItems > 0 && <Tag color="orange">{accessReviewDecisionLabel(t, "EXCEPTION")} {row.summary.exceptionItems}</Tag>}
        </Space>
      ),
    },
    { title: t("admin.accessReviews.colDueAt"), dataIndex: "dueAt", key: "dueAt", width: 165, render: (v: string) => formatTime(v) },
    {
      title: t("admin.accessReviews.colStatus"),
      dataIndex: "status",
      key: "status",
      width: 110,
      render: (status: string) => {
        const color = status === "COMPLETED" ? "green" : status === "CANCELLED" ? undefined : "processing";
        return <Tag color={color}>{accessReviewStatusLabel(t, status)}</Tag>;
      },
    },
    {
      title: t("admin.accessReviews.colActions"),
      key: "actions",
      width: 260,
      render: (_, row) => (
        <Space size={4} wrap>
          <Button size="small" type="link" onClick={() => setSelectedCampaignId(row.id)}>{t("admin.accessReviews.openDrawer")}</Button>
          <Button size="small" type="link" onClick={() => void exportReport("csv", row.id)}>{t("admin.accessReviews.exportCampaignCsv")}</Button>
          {row.status === "OPEN" && (
            <Button size="small" type="link" danger onClick={() => void cancelCampaign(row.id)}>{t("admin.accessReviews.cancel")}</Button>
          )}
        </Space>
      ),
    },
  ];

  const itemColumns: TableColumnsType<AccessReviewItem> = [
    {
      title: t("admin.accessReviews.colSubject"),
      key: "subject",
      width: 230,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.subjectLabel || row.subjectId}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">
            {accessReviewSubjectTypeLabel(t, row.subjectType)} · {row.subjectId}
          </Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.accessReviews.colGrant"),
      key: "grant",
      width: 240,
      render: (_, row) => (
        <Space size={4} wrap>
          {row.grantedRole && <Tag color="blue">{accessReviewGrantRoleLabel(t, row.grantedRole)}</Tag>}
          {row.snapshot.keyPrefix && <Tag className="mono-small">{row.snapshot.keyPrefix}</Tag>}
          {row.snapshot.knowledgeBaseName && <Tag color="purple">{row.snapshot.knowledgeBaseName}</Tag>}
          {row.snapshot.folderName && <Tag>{row.snapshot.folderName}</Tag>}
          {row.snapshot.capabilities && row.snapshot.capabilities.length > 0 && (
            <Tag>{t("admin.accessReviews.capsCount", { count: row.snapshot.capabilities.length })}</Tag>
          )}
          {row.snapshot.expiresAt && (
            <Tag color="geekblue">{t("admin.accessReviews.expiresTag", { time: formatTime(row.snapshot.expiresAt) })}</Tag>
          )}
        </Space>
      ),
    },
    {
      title: t("admin.accessReviews.colRisk"),
      key: "riskFlags",
      width: 180,
      render: (_, row) => row.riskFlags.length > 0
        ? <Space size={4} wrap>{row.riskFlags.map((flag) => <Tag color="warning" key={flag}>{accessReviewFindingLabel(t, flag)}</Tag>)}</Space>
        : <Typography.Text type="secondary">-</Typography.Text>,
    },
    {
      title: t("admin.accessReviews.colDecision"),
      key: "decision",
      width: 190,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Tag color={row.decision === "CONFIRMED" ? "green" : row.decision === "REVOKED" ? "red" : row.decision === "EXCEPTION" ? "orange" : "default"}>
            {accessReviewDecisionLabel(t, row.decision)}
          </Tag>
          {row.decisionReason && <Typography.Text type="secondary" className="mono-small">{row.decisionReason}</Typography.Text>}
          {row.exceptionExpiresAt && <Typography.Text type="secondary" className="mono-small">→ {formatTime(row.exceptionExpiresAt)}</Typography.Text>}
        </Flex>
      ),
    },
    {
      title: t("admin.accessReviews.colActions"),
      key: "actions",
      width: 220,
      render: (_, row) => {
        if (!detail.data || detail.data.campaign.status !== "OPEN" || row.decision === "REVOKED") return null;
        return (
          <Space size={4} wrap>
            <Button
              size="small"
              icon={<CheckCircleOutlined />}
              loading={busyItemId === row.id}
              onClick={() => void submitDecision(detail.data.campaign.id, row, "confirm")}
            >
              {t("admin.accessReviews.confirm")}
            </Button>
            <Button
              size="small"
              icon={<ExclamationCircleOutlined />}
              loading={busyItemId === row.id}
              onClick={() => { setExceptionItem(row); setExceptionReason(row.decisionReason ?? ""); }}
            >
              {t("admin.accessReviews.exception")}
            </Button>
            <Button
              size="small"
              danger
              icon={<StopOutlined />}
              loading={busyItemId === row.id}
              onClick={() => confirmRevoke(detail.data.campaign.id, row)}
            >
              {t("admin.accessReviews.revoke")}
            </Button>
          </Space>
        );
      },
    },
  ];

  return (
    <div className="admin-stack" data-testid="admin-tab-access-reviews">
      <Card
        title={(
          <Space>
            <SafetyCertificateOutlined />
            <span>{t("admin.accessReviews.findingsTitle")}</span>
          </Space>
        )}
        extra={(
          <Space wrap>
            <span>{t("admin.accessReviews.inactiveDays")}</span>
            <InputNumber size="small" min={1} max={3650} value={inactiveDays} onChange={(v) => setInactiveDays(typeof v === "number" && v > 0 ? v : 90)} />
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void findings.refetch()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" icon={<DownloadOutlined />} loading={exporting} onClick={() => void exportReport("csv")}>{t("admin.accessReviews.exportCsv")}</Button>
            <Button size="small" shape="round" icon={<DownloadOutlined />} loading={exporting} onClick={() => void exportReport("json")}>{t("admin.accessReviews.exportJson")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.accessReviews.findingsHint")}</Typography.Paragraph>
        {findings.isLoading && <LoadingBlock />}
        {findings.error && <QueryFallback error={findings.error} retry={() => void findings.refetch()} />}
        {findings.data && findings.data.findings.length === 0 && <Alert type="success" showIcon title={t("admin.accessReviews.noFindings")} />}
        {findings.data && findings.data.findings.length > 0 && (
          <Table<AccessReviewFinding>
            size="small"
            rowKey="id"
            columns={findingColumns}
            dataSource={findings.data.findings}
            pagination={{ pageSize: 8 }}
            scroll={{ x: 980 }}
          />
        )}
      </Card>

      <Card
        title={t("admin.accessReviews.title")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void campaigns.refetch()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>{t("admin.accessReviews.createCampaign")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.accessReviews.description")}</Typography.Paragraph>
        {campaigns.isLoading && <LoadingBlock />}
        {campaigns.error && <QueryFallback error={campaigns.error} retry={() => void campaigns.refetch()} />}
        {campaigns.data && campaigns.data.length === 0 && <Alert type="info" showIcon title={t("admin.accessReviews.empty")} />}
        {campaigns.data && campaigns.data.length > 0 && (
          <Table<AccessReviewCampaign>
            size="middle"
            rowKey="id"
            columns={campaignColumns}
            dataSource={campaigns.data}
            pagination={{ pageSize: 10 }}
            scroll={{ x: 1120 }}
          />
        )}
      </Card>

      <Modal
        open={createOpen}
        title={t("admin.accessReviews.modalTitle")}
        okText={t("admin.accessReviews.createCampaign")}
        cancelText={t("common.cancel")}
        confirmLoading={creating}
        onCancel={() => setCreateOpen(false)}
        onOk={() => void createCampaign()}
        okButtonProps={{ disabled: !name.trim() || (scopeType === "knowledge_base" && !scopeId) }}
      >
        <Flex vertical gap={14}>
          <label className="field-label">
            {t("admin.accessReviews.nameLabel")}
            <Input value={name} onChange={(e) => setName(e.target.value)} placeholder={t("admin.accessReviews.namePlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.accessReviews.scopeTypeLabel")}
            <Select
              value={scopeType}
              style={{ width: "100%" }}
              options={[
                { value: "tenant", label: t("admin.accessReviews.scopeTenant") },
                { value: "knowledge_base", label: t("admin.accessReviews.scopeKb") },
              ]}
              onChange={(val) => setScopeType(val)}
            />
          </label>
          {scopeType === "knowledge_base" && (
            <label className="field-label">
              {t("admin.accessReviews.kbLabel")}
              <Select
                value={scopeId || undefined}
                style={{ width: "100%" }}
                options={kbOptions}
                onChange={(val) => setScopeId(val)}
              />
            </label>
          )}
          <label className="field-label">
            {t("admin.accessReviews.cycleLabel")}
            <Select
              value={cycle}
              style={{ width: "100%" }}
              options={ACCESS_REVIEW_CYCLE_VALUES.map((val) => ({ value: val, label: accessReviewCycleLabel(t, val) }))}
              onChange={setCycle}
            />
          </label>
          <label className="field-label">
            {t("admin.accessReviews.reviewerLabel")}
            <Select
              allowClear
              value={reviewerId}
              style={{ width: "100%" }}
              options={memberOptions}
              onChange={(val) => setReviewerId(val)}
            />
          </label>
          <label className="field-label">
            {t("admin.accessReviews.dueDaysLabel")}
            <InputNumber style={{ width: "100%" }} min={1} max={365} value={dueDays} onChange={(v) => setDueDays(typeof v === "number" ? v : 14)} />
          </label>
        </Flex>
      </Modal>

      <Drawer
        open={Boolean(selectedCampaignId)}
        width={980}
        title={detail.data ? t("admin.accessReviews.drawerTitle", { name: detail.data.campaign.name }) : t("admin.accessReviews.openDrawer")}
        onClose={() => setSelectedCampaignId(null)}
        extra={detail.data && (
          <Space wrap>
            <Button size="small" icon={<DownloadOutlined />} onClick={() => void exportReport("json", detail.data.campaign.id)}>
              {t("admin.accessReviews.exportCampaignJson")}
            </Button>
            {detail.data.campaign.status === "OPEN" && (
              <Button
                size="small"
                type="primary"
                disabled={detail.data.campaign.summary.pendingItems > 0}
                onClick={() => void completeCampaign(detail.data.campaign.id)}
              >
                {t("admin.accessReviews.complete")}
              </Button>
            )}
          </Space>
        )}
      >
        {detail.isLoading && <LoadingBlock />}
        {detail.error && <QueryFallback error={detail.error} retry={() => void detail.refetch()} />}
        {detail.data && (
          <Flex vertical gap={12}>
            {detail.data.campaign.status === "OPEN" && detail.data.campaign.summary.pendingItems > 0 && (
              <Alert type="warning" showIcon title={t("admin.accessReviews.noPendingWarning", { count: detail.data.campaign.summary.pendingItems })} />
            )}
            <Table<AccessReviewItem>
              size="small"
              rowKey="id"
              columns={itemColumns}
              dataSource={detail.data.items}
              pagination={{ pageSize: 15 }}
              scroll={{ x: 920 }}
            />
          </Flex>
        )}
      </Drawer>

      <Modal
        open={Boolean(exceptionItem)}
        title={exceptionItem ? t("admin.accessReviews.exceptionTitle", { label: exceptionItem.subjectLabel || exceptionItem.subjectId }) : ""}
        okText={t("admin.accessReviews.exception")}
        cancelText={t("common.cancel")}
        onCancel={() => setExceptionItem(null)}
        onOk={() => void submitException()}
        okButtonProps={{ disabled: !exceptionReason.trim() || exceptionDays <= 0 }}
      >
        <Flex vertical gap={14}>
          <label className="field-label">
            {t("admin.accessReviews.exceptionReasonLabel")}
            <Input.TextArea rows={3} value={exceptionReason} onChange={(e) => setExceptionReason(e.target.value)} placeholder={t("admin.accessReviews.exceptionReasonPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.accessReviews.exceptionDaysLabel")}
            <InputNumber style={{ width: "100%" }} min={1} max={365} value={exceptionDays} onChange={(v) => setExceptionDays(typeof v === "number" ? v : 30)} />
          </label>
        </Flex>
      </Modal>
    </div>
  );
}
