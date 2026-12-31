import {
  DownloadOutlined,
  LockOutlined,
  PlusOutlined,
  ReloadOutlined,
  UnlockOutlined,
} from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Card,
  Flex,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Typography,
  type TableColumnsType,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, apiBlob, jsonInit, triggerBlobDownload } from "../../api/client";
import {
  useEDiscoveryExports,
  useKnowledgeBases,
  useLegalHolds,
  useRetentionPolicies,
} from "../../api/hooks";
import type { EDiscoveryDownloadLink, EDiscoveryExport, LegalHold } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import {
  LEGAL_HOLD_SCOPE_VALUES,
  ediscoveryStatusLabel,
  legalHoldScopeLabel,
  legalHoldStatusLabel,
} from "../../utils/enums";
import { formatSize, formatTime } from "../../utils/format";

export function LegalHoldsTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();

  const holds = useLegalHolds(active);
  const policies = useRetentionPolicies(active);
  const exportsQuery = useEDiscoveryExports(active);
  const knowledgeBases = useKnowledgeBases(active);
  const kbNames = useMemo(
    () => new Map((knowledgeBases.data ?? []).map((kb) => [kb.id, kb.name])),
    [knowledgeBases.data],
  );
  const kbOptions = useMemo(
    () => (knowledgeBases.data ?? []).map((kb) => ({ value: kb.id, label: kb.name })),
    [knowledgeBases.data],
  );
  const kbIdOptions = useMemo(
    () => (knowledgeBases.data ?? []).map((kb) => ({ value: kb.id, label: `${kb.name} (${kb.id})` })),
    [knowledgeBases.data],
  );
  const holdOptions = useMemo(
    () => (holds.data ?? []).map((h) => ({
      value: h.id,
      label: `${h.caseNumber} (${legalHoldScopeLabel(t, h.scopeType)}${h.scopeId ? `: ${h.scopeId}` : ""})`,
    })),
    [holds.data, t],
  );

  // Hold modal state.
  const [holdOpen, setHoldOpen] = useState(false);
  const [creatingHold, setCreatingHold] = useState(false);
  const [scopeType, setScopeType] = useState<"tenant" | "knowledge_base" | "document" | "document_version">("document");
  const [scopeId, setScopeId] = useState("");
  const [caseNumber, setCaseNumber] = useState("");
  const [custodian, setCustodian] = useState("");
  const [reason, setReason] = useState("");
  const [dualControl, setDualControl] = useState(false);

  // Release modal state.
  const [releaseTarget, setReleaseTarget] = useState<LegalHold | null>(null);
  const [releaseReason, setReleaseReason] = useState("");
  const [releasing, setReleasing] = useState(false);

  // Retention policy editor state.
  const [policyKbId, setPolicyKbId] = useState("");
  const [retentionDays, setRetentionDays] = useState(0);
  const [autoExpireDays, setAutoExpireDays] = useState(0);
  const [expiryAction, setExpiryAction] = useState<"delete" | "keep_metadata_only">("delete");
  const [policyDualControl, setPolicyDualControl] = useState(false);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const policyDirtyRef = useRef(false);
  const lastSyncedPolicyKbId = useRef<string | null>(null);

  // eDiscovery export modal state.
  const [exportOpen, setExportOpen] = useState(false);
  const [creatingExport, setCreatingExport] = useState(false);
  const [expHoldId, setExpHoldId] = useState<string | undefined>(undefined);
  const [expCaseNumber, setExpCaseNumber] = useState("");
  const [expCustodian, setExpCustodian] = useState("");
  const [expKbId, setExpKbId] = useState<string | undefined>(undefined);
  const [expDocIds, setExpDocIds] = useState("");
  const [downloadingId, setDownloadingId] = useState("");

  useEffect(() => {
    const scopeChanged = lastSyncedPolicyKbId.current !== policyKbId;
    if (!scopeChanged && policyDirtyRef.current) return;
    if (!policies.data && !scopeChanged) return;
    lastSyncedPolicyKbId.current = policyKbId;
    policyDirtyRef.current = false;
    const matched = (policies.data ?? []).find((p) => p.knowledgeBaseId === policyKbId);
    if (matched) {
      setRetentionDays(matched.retentionDays);
      setAutoExpireDays(matched.autoExpireDays);
      setExpiryAction(matched.expiryAction === "keep_metadata_only" ? "keep_metadata_only" : "delete");
      setPolicyDualControl(matched.dualControlRelease);
    } else {
      setRetentionDays(0);
      setAutoExpireDays(0);
      setExpiryAction("delete");
      setPolicyDualControl(false);
    }
  }, [policies.data, policyKbId]);

  async function refreshAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: ["legal-holds"] }),
      queryClient.invalidateQueries({ queryKey: ["retention-policies"] }),
      queryClient.invalidateQueries({ queryKey: ["ediscovery"] }),
      queryClient.invalidateQueries({ queryKey: ["audit"] }),
    ]);
  }

  async function createHold() {
    if (!caseNumber.trim() || !reason.trim()) return;
    if (scopeType !== "tenant" && !scopeId.trim()) return;
    setCreatingHold(true);
    try {
      await api("/legal-holds", jsonInit({
        scopeType,
        ...(scopeType !== "tenant" ? { scopeId: scopeId.trim() } : {}),
        caseNumber: caseNumber.trim(),
        reason: reason.trim(),
        ...(custodian.trim() ? { custodian: custodian.trim() } : {}),
        dualControl,
      }));
      message.success(t("admin.legalHolds.holdCreated"));
      setHoldOpen(false);
      setScopeId("");
      setCaseNumber("");
      setCustodian("");
      setReason("");
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setCreatingHold(false);
    }
  }

  async function releaseHold() {
    if (!releaseTarget || !releaseReason.trim()) return;
    setReleasing(true);
    try {
      const updated = await api<LegalHold>(`/legal-holds/${encodeURIComponent(releaseTarget.id)}/release`, jsonInit({
        reason: releaseReason.trim(),
      }));
      message.success(
        updated.status === "RELEASE_PENDING"
          ? t("admin.legalHolds.holdReleaseRequested")
          : t("admin.legalHolds.holdReleased"),
      );
      setReleaseTarget(null);
      setReleaseReason("");
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setReleasing(false);
    }
  }

  async function saveRetentionPolicy() {
    if (!policies.isSuccess || policies.isError || savingPolicy) return;
    setSavingPolicy(true);
    try {
      await api("/retention-policies", jsonInit({
        knowledgeBaseId: policyKbId,
        retentionDays,
        autoExpireDays,
        expiryAction,
        dualControlRelease: policyDualControl,
      }, "PUT"));
      policyDirtyRef.current = false;
      message.success(t("admin.legalHolds.policySaved"));
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setSavingPolicy(false);
    }
  }

  async function createExport() {
    const documentIds = expDocIds
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    setCreatingExport(true);
    try {
      await api("/ediscovery/exports", jsonInit({
        ...(expHoldId ? { legalHoldId: expHoldId } : {}),
        ...(expCaseNumber.trim() ? { caseNumber: expCaseNumber.trim() } : {}),
        ...(expCustodian.trim() ? { custodian: expCustodian.trim() } : {}),
        ...(expKbId ? { knowledgeBaseId: expKbId } : {}),
        ...(documentIds.length > 0 ? { documentIds } : {}),
      }));
      message.success(t("admin.legalHolds.exportQueued"));
      setExportOpen(false);
      setExpHoldId(undefined);
      setExpCaseNumber("");
      setExpCustodian("");
      setExpKbId(undefined);
      setExpDocIds("");
      await refreshAll();
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setCreatingExport(false);
    }
  }

  async function downloadExport(row: EDiscoveryExport) {
    setDownloadingId(row.id);
    try {
      const link = await api<EDiscoveryDownloadLink>(`/ediscovery/exports/${encodeURIComponent(row.id)}/download-link`, { method: "POST" });
      const relative = link.downloadUrl.replace(/^\/api\/v1/, "");
      const { blob, filename } = await apiBlob(relative, { fallbackFilename: `ediscovery-${row.id}.zip` });
      triggerBlobDownload(blob, filename);
      message.success(t("admin.legalHolds.downloaded"));
      await queryClient.invalidateQueries({ queryKey: ["audit"] });
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setDownloadingId("");
    }
  }

  const holdColumns: TableColumnsType<LegalHold> = [
    {
      title: t("admin.legalHolds.colCase"),
      key: "case",
      width: 190,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.caseNumber}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.id}</Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.legalHolds.colScope"),
      key: "scope",
      width: 210,
      render: (_, row) => (
        <Space size={4} wrap>
          <Tag color="purple">{legalHoldScopeLabel(t, row.scopeType)}</Tag>
          {row.scopeId && (
            <span className="mono-small">
              {row.scopeType === "knowledge_base" ? (kbNames.get(row.scopeId) ?? row.scopeId) : row.scopeId}
            </span>
          )}
        </Space>
      ),
    },
    { title: t("admin.legalHolds.colCustodian"), dataIndex: "custodian", key: "custodian", width: 140, render: (v: string) => v || "-" },
    { title: t("admin.legalHolds.colReason"), dataIndex: "reason", key: "reason", ellipsis: true },
    {
      title: t("admin.legalHolds.colDualControl"),
      key: "dualControl",
      width: 120,
      render: (_, row) => row.dualControl
        ? <Tag color="geekblue">{t("admin.legalHolds.dualControlOn")}</Tag>
        : <Tag>{t("admin.legalHolds.dualControlOff")}</Tag>,
    },
    {
      title: t("admin.legalHolds.colStatus"),
      key: "status",
      width: 150,
      render: (_, row) => {
        const color = row.status === "RELEASED" ? undefined : row.status === "RELEASE_PENDING" ? "orange" : "red";
        return <Tag color={color}>{legalHoldStatusLabel(t, row.status)}</Tag>;
      },
    },
    {
      title: t("admin.legalHolds.colActions"),
      key: "actions",
      width: 160,
      render: (_, row) => row.status === "RELEASED" ? null : (
        <Button
          size="small"
          icon={<UnlockOutlined />}
          onClick={() => {
            setReleaseReason("");
            setReleaseTarget(row);
          }}
        >
          {row.status === "RELEASE_PENDING" ? t("admin.legalHolds.approveRelease") : t("admin.legalHolds.release")}
        </Button>
      ),
    },
  ];

  const exportColumns: TableColumnsType<EDiscoveryExport> = [
    {
      title: t("admin.legalHolds.colExportId"),
      key: "id",
      width: 210,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <span className="mono-small">{row.id}</span>
          <Typography.Text type="secondary" className="mono-small">{row.caseNumber || row.legalHoldId || row.knowledgeBaseId || "-"}</Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.legalHolds.colStatus"),
      dataIndex: "status",
      key: "status",
      width: 120,
      render: (status: string) => (
        <Tag color={status === "COMPLETED" ? "green" : status === "FAILED" ? "red" : status === "EXPIRED" ? "default" : "processing"}>
          {ediscoveryStatusLabel(t, status)}
        </Tag>
      ),
    },
    {
      title: t("admin.legalHolds.colCounts"),
      key: "counts",
      width: 260,
      render: (_, row) => (
        <Space size={4} wrap>
          <Tag>{t("admin.legalHolds.countDocs", { count: row.documentCount })}</Tag>
          <Tag>{t("admin.legalHolds.countVersions", { count: row.versionCount })}</Tag>
          <Tag>{t("admin.legalHolds.countCitations", { count: row.citationCount })}</Tag>
          <Tag>{t("admin.legalHolds.countAudits", { count: row.auditEventCount })}</Tag>
          {row.bundleSizeBytes > 0 && <Tag>{formatSize(row.bundleSizeBytes)}</Tag>}
        </Space>
      ),
    },
    {
      title: t("admin.legalHolds.colHash"),
      dataIndex: "bundleSha256",
      key: "bundleSha256",
      width: 200,
      render: (v?: string) => v ? <Typography.Text className="mono-small" copyable={{ text: v }}>{v.slice(0, 16)}…</Typography.Text> : "-",
    },
    { title: t("admin.legalHolds.colExpires"), dataIndex: "expiresAt", key: "expiresAt", width: 165, render: (v?: string) => v ? formatTime(v) : "-" },
    {
      title: t("admin.legalHolds.colActions"),
      key: "actions",
      width: 180,
      render: (_, row) => row.status === "COMPLETED" ? (
        <Button size="small" type="primary" icon={<DownloadOutlined />} loading={downloadingId === row.id} onClick={() => void downloadExport(row)}>
          {t("admin.legalHolds.downloadBundle")}
        </Button>
      ) : null,
    },
  ];

  return (
    <div className="admin-stack" data-testid="admin-tab-legal-holds">
      <Card
        title={(
          <Space>
            <LockOutlined />
            <span>{t("admin.legalHolds.title")}</span>
          </Space>
        )}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void holds.refetch()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setHoldOpen(true)}>{t("admin.legalHolds.createHold")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.legalHolds.description")}</Typography.Paragraph>
        {holds.isLoading && <LoadingBlock />}
        {holds.error && <QueryFallback error={holds.error} retry={() => void holds.refetch()} />}
        {holds.data && holds.data.length === 0 && <Alert type="info" showIcon title={t("admin.legalHolds.emptyHolds")} />}
        {holds.data && holds.data.length > 0 && (
          <Table<LegalHold>
            size="middle"
            rowKey="id"
            columns={holdColumns}
            dataSource={holds.data}
            pagination={{ pageSize: 8 }}
            scroll={{ x: 1060 }}
          />
        )}
      </Card>

      <Card
        title={t("admin.legalHolds.retentionTitle")}
        extra={(
          <Button
            size="small"
            shape="round"
            type="primary"
            loading={savingPolicy}
            disabled={!policies.isSuccess || policies.isError || policies.isLoading}
            onClick={() => void saveRetentionPolicy()}
          >
            {t("admin.legalHolds.savePolicy")}
          </Button>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.legalHolds.retentionDescription")}</Typography.Paragraph>
        {policies.isLoading && <LoadingBlock />}
        {policies.error && <QueryFallback error={policies.error} retry={() => void policies.refetch()} />}
        {policies.data && (
          <Flex gap={16} wrap>
            <label className="field-label" style={{ minWidth: 220 }}>
              {t("admin.legalHolds.retentionScopeLabel")}
              <Select
                value={policyKbId}
                style={{ width: "100%" }}
                options={[
                  { value: "", label: t("admin.legalHolds.retentionTenantDefault") },
                  ...kbOptions,
                ]}
                onChange={(nextKbId) => {
                  policyDirtyRef.current = false;
                  setPolicyKbId(nextKbId);
                }}
              />
            </label>
            <label className="field-label" style={{ minWidth: 200 }}>
              {t("admin.legalHolds.retentionDaysLabel")}
              <InputNumber
                style={{ width: "100%" }}
                min={0}
                max={36500}
                value={retentionDays}
                onChange={(v) => {
                  policyDirtyRef.current = true;
                  setRetentionDays(typeof v === "number" ? v : 0);
                }}
              />
            </label>
            <label className="field-label" style={{ minWidth: 200 }}>
              {t("admin.legalHolds.autoExpireDaysLabel")}
              <InputNumber
                style={{ width: "100%" }}
                min={0}
                max={36500}
                value={autoExpireDays}
                onChange={(v) => {
                  policyDirtyRef.current = true;
                  setAutoExpireDays(typeof v === "number" ? v : 0);
                }}
              />
            </label>
            <label className="field-label" style={{ minWidth: 260 }}>
              {t("admin.legalHolds.expiryActionLabel")}
              <Select
                value={expiryAction}
                style={{ width: "100%" }}
                options={[
                  { value: "delete", label: t("admin.legalHolds.expiryDelete") },
                  { value: "keep_metadata_only", label: t("admin.legalHolds.expiryKeepMetadata") },
                ]}
                onChange={(v) => {
                  policyDirtyRef.current = true;
                  setExpiryAction(v);
                }}
              />
            </label>
            <Flex align="center" gap={8} style={{ paddingTop: 22 }}>
              <Switch
                checked={policyDualControl}
                onChange={(checked) => {
                  policyDirtyRef.current = true;
                  setPolicyDualControl(checked);
                }}
              />
              <Typography.Text>{t("admin.legalHolds.dualControlLabel")}</Typography.Text>
            </Flex>
          </Flex>
        )}
      </Card>

      <Card
        title={t("admin.legalHolds.ediscoveryTitle")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void exportsQuery.refetch()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setExportOpen(true)}>{t("admin.legalHolds.createExport")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.legalHolds.ediscoveryDescription")}</Typography.Paragraph>
        {exportsQuery.isLoading && <LoadingBlock />}
        {exportsQuery.error && <QueryFallback error={exportsQuery.error} retry={() => void exportsQuery.refetch()} />}
        {exportsQuery.data && exportsQuery.data.length === 0 && <Alert type="info" showIcon title={t("admin.legalHolds.emptyExports")} />}
        {exportsQuery.data && exportsQuery.data.length > 0 && (
          <Table<EDiscoveryExport>
            size="middle"
            rowKey="id"
            columns={exportColumns}
            dataSource={exportsQuery.data}
            pagination={{ pageSize: 8 }}
            scroll={{ x: 1080 }}
          />
        )}
      </Card>

      <Modal
        open={holdOpen}
        title={t("admin.legalHolds.holdModalTitle")}
        okText={t("admin.legalHolds.createHold")}
        cancelText={t("common.cancel")}
        confirmLoading={creatingHold}
        onCancel={() => setHoldOpen(false)}
        onOk={() => void createHold()}
        okButtonProps={{ disabled: !caseNumber.trim() || !reason.trim() || (scopeType !== "tenant" && !scopeId.trim()) }}
      >
        <Flex vertical gap={14}>
          <label className="field-label">
            {t("admin.legalHolds.scopeTypeLabel")}
            <Select
              value={scopeType}
              style={{ width: "100%" }}
              options={LEGAL_HOLD_SCOPE_VALUES.map((val) => ({ value: val, label: legalHoldScopeLabel(t, val) }))}
              onChange={(val) => {
                setScopeType(val);
                setScopeId("");
              }}
            />
          </label>
          {scopeType !== "tenant" && (
            <label className="field-label">
              {t("admin.legalHolds.scopeIdLabel")}
              {scopeType === "knowledge_base" ? (
                <Select
                  value={scopeId || undefined}
                  style={{ width: "100%" }}
                  options={kbIdOptions}
                  onChange={setScopeId}
                />
              ) : (
                <Input value={scopeId} onChange={(e) => setScopeId(e.target.value)} placeholder="doc-... / ver-..." />
              )}
            </label>
          )}
          <label className="field-label">
            {t("admin.legalHolds.caseNumberLabel")}
            <Input value={caseNumber} onChange={(e) => setCaseNumber(e.target.value)} placeholder={t("admin.legalHolds.caseNumberPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.custodianLabel")}
            <Input value={custodian} onChange={(e) => setCustodian(e.target.value)} placeholder={t("admin.legalHolds.custodianPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.reasonLabel")}
            <Input.TextArea rows={3} value={reason} onChange={(e) => setReason(e.target.value)} placeholder={t("admin.legalHolds.reasonPlaceholder")} />
          </label>
          <Flex align="center" gap={8}>
            <Switch checked={dualControl} onChange={setDualControl} />
            <Typography.Text>{t("admin.legalHolds.dualControlLabel")}</Typography.Text>
          </Flex>
        </Flex>
      </Modal>

      <Modal
        open={Boolean(releaseTarget)}
        title={releaseTarget ? t("admin.legalHolds.releaseModalTitle", { caseNumber: releaseTarget.caseNumber }) : ""}
        okText={releaseTarget?.status === "RELEASE_PENDING" ? t("admin.legalHolds.approveRelease") : t("admin.legalHolds.release")}
        cancelText={t("common.cancel")}
        confirmLoading={releasing}
        onCancel={() => {
          setReleaseTarget(null);
          setReleaseReason("");
        }}
        onOk={() => void releaseHold()}
        okButtonProps={{ danger: true, disabled: !releaseReason.trim() }}
      >
        <label className="field-label">
          {t("admin.legalHolds.releaseReasonLabel")}
          <Input.TextArea rows={3} value={releaseReason} onChange={(e) => setReleaseReason(e.target.value)} placeholder={t("admin.legalHolds.releaseReasonPlaceholder")} />
        </label>
      </Modal>

      <Modal
        open={exportOpen}
        title={t("admin.legalHolds.exportModalTitle")}
        okText={t("admin.legalHolds.createExport")}
        cancelText={t("common.cancel")}
        confirmLoading={creatingExport}
        onCancel={() => setExportOpen(false)}
        onOk={() => void createExport()}
        okButtonProps={{ disabled: !expHoldId && !expCaseNumber.trim() && !expCustodian.trim() && !expKbId && !expDocIds.trim() }}
      >
        <Flex vertical gap={14}>
          <label className="field-label">
            {t("admin.legalHolds.exportHoldLabel")}
            <Select
              allowClear
              value={expHoldId}
              style={{ width: "100%" }}
              options={holdOptions}
              onChange={(v) => setExpHoldId(v)}
            />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.exportCaseLabel")}
            <Input value={expCaseNumber} onChange={(e) => setExpCaseNumber(e.target.value)} placeholder={t("admin.legalHolds.caseNumberPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.exportCustodianLabel")}
            <Input value={expCustodian} onChange={(e) => setExpCustodian(e.target.value)} placeholder={t("admin.legalHolds.custodianPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.exportKbLabel")}
            <Select
              allowClear
              value={expKbId}
              style={{ width: "100%" }}
              options={kbOptions}
              onChange={(v) => setExpKbId(v)}
            />
          </label>
          <label className="field-label">
            {t("admin.legalHolds.exportDocIdsLabel")}
            <Input value={expDocIds} onChange={(e) => setExpDocIds(e.target.value)} placeholder="doc-1, doc-2" />
          </label>
        </Flex>
      </Modal>
    </div>
  );
}
