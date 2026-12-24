import {
  ApiOutlined,
  CloudSyncOutlined,
  DeleteOutlined,
  PlusOutlined,
  ReloadOutlined,
  WarningOutlined,
} from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Card,
  Checkbox,
  Col,
  Descriptions,
  Flex,
  Input,
  Modal,
  Row,
  Space,
  Table,
  Tabs,
  Tag,
  Typography,
  type TableColumnsType,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { LONG_REQUEST_TIMEOUT_MS, api, jsonInit } from "../api/client";
import { queryKeys, useAPIKeys, useDeadLetters, useOpsMetrics, useOpsQuality } from "../api/hooks";
import type { APIKeyView, DeadLetter } from "../api/types";
import { PageHeader } from "../components/PageHeader";
import { LoadingBlock, QueryFallback } from "../components/QueryFallback";
import { StatusBadge } from "../components/StatusBadge";
import { useRemainingTableHeight } from "../components/useRemainingTableHeight";
import { apiKeyStatusLabel, capabilityLabel, queueLabel } from "../utils/enums";
import { usePermissions } from "../session";
import { formatTime } from "../utils/format";

const capabilityOptions = [
  "knowledge_base:read",
  "knowledge_base:write",
  "knowledge_base:delete",
  "knowledge_base:manage_members",
  "chat",
];

export function OpsPage() {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const { canAdmin } = usePermissions();
  const metrics = useOpsMetrics();
  const deadLetters = useDeadLetters();
  const apiKeys = useAPIKeys();

  const [tab, setTab] = useState("runtime");
  const [reconciling, setReconciling] = useState(false);
  const [reconcileReport, setReconcileReport] = useState("");
  const [busyLetter, setBusyLetter] = useState(0);
  const [keyOpen, setKeyOpen] = useState(false);
  const [keyName, setKeyName] = useState("");
  const [selectedCapabilities, setSelectedCapabilities] = useState<string[]>([]);
  const [creatingKey, setCreatingKey] = useState(false);
  const [issuedToken, setIssuedToken] = useState("");
  const counterEntries = Object.entries(metrics.data?.counters ?? {});
  const timingEntries = Object.entries(metrics.data?.timings ?? {});
  const counterTable = useRemainingTableHeight({ active: canAdmin && tab === "runtime", minHeight: 200, deps: [counterEntries.length, Boolean(reconcileReport)] });
  const timingTable = useRemainingTableHeight({ active: canAdmin && tab === "runtime", minHeight: 200, deps: [timingEntries.length, Boolean(reconcileReport)] });
  const deadLettersTable = useRemainingTableHeight({ active: canAdmin && tab === "deadLetters", minHeight: 240, deps: [deadLetters.data?.length] });
  const apiKeysTable = useRemainingTableHeight({ active: canAdmin && tab === "apiKeys", minHeight: 240, deps: [apiKeys.data?.length] });

  if (!canAdmin) {
    return (
      <div className="page">
        <Alert type="error" showIcon title={t("common.noPermission")} description={t("ops.noPermission")} />
      </div>
    );
  }

  async function refreshAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.metrics }),
      queryClient.invalidateQueries({ queryKey: queryKeys.deadLetters }),
    ]);
  }

  async function reconcile() {
    setReconciling(true);
    try {
      const report = await api<Record<string, number>>("/ops/reconcile", { method: "POST", timeoutMs: LONG_REQUEST_TIMEOUT_MS });
      setReconcileReport(JSON.stringify(report, null, 2));
      message.success(t("ops.reconcileDone"));
      await refreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ops.reconcileFailed"));
    } finally {
      setReconciling(false);
    }
  }

  async function act(letter: DeadLetter, action: "retry" | "discard") {
    setBusyLetter(letter.id);
    try {
      await api(`/ops/dead-letters/${letter.id}/${action}`, { method: "POST" });
      message.success(action === "retry" ? t("ops.retried") : t("ops.discarded"));
      await refreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ops.actionFailed"));
    } finally {
      setBusyLetter(0);
    }
  }

  async function createKey() {
    if (!keyName.trim()) return;
    setCreatingKey(true);
    try {
      const result = await api<{ apiKey: APIKeyView; token: string }>("/api-keys", jsonInit({
        name: keyName.trim(),
        capabilities: selectedCapabilities,
      }));
      setIssuedToken(result.token);
      setKeyName("");
      setSelectedCapabilities([]);
      setKeyOpen(false);
      await queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ops.createKeyFailed"));
    } finally {
      setCreatingKey(false);
    }
  }

  function revoke(row: APIKeyView) {
    modal.confirm({
      title: t("ops.revokeConfirm", { name: row.name }),
      okText: t("ops.revoke"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        try {
          await api(`/api-keys/${row.id}`, { method: "DELETE" });
          message.success(t("ops.revokedDone"));
          await queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys });
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("ops.revokeFailed"));
        }
      },
    });
  }

  const deadLetterColumns: TableColumnsType<DeadLetter> = [
    {
      title: t("ops.task"),
      key: "task",
      width: 360,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.taskType}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.stage} · {row.idempotencyKey}</Typography.Text>
        </Flex>
      ),
    },
    { title: t("ops.attempts"), dataIndex: "attempts", key: "attempts", width: 100 },
    { title: t("document.status"), dataIndex: "status", key: "status", width: 130, render: (value: string) => <StatusBadge status={value} /> },
    {
      title: t("ops.lastError"),
      dataIndex: "lastError",
      key: "lastError",
      width: 320,
      render: (value?: string) => value ? <Typography.Text type="danger" className="mono-small">{value}</Typography.Text> : "-",
    },
    { title: t("common.createdAt"), dataIndex: "createdAt", key: "createdAt", width: 180, render: (value: string) => formatTime(value) },
    {
      title: t("common.actions"),
      key: "actions",
      width: 180,
      render: (_, row) => row.status === "RESOLVED" || row.status === "DISCARDED" ? null : (
        <Space>
          <Button size="small" loading={busyLetter === row.id} onClick={() => void act(row, "retry")}>{t("ops.retry")}</Button>
          <Button size="small" danger loading={busyLetter === row.id} onClick={() => void act(row, "discard")}>{t("ops.discard")}</Button>
        </Space>
      ),
    },
  ];

  const keyColumns: TableColumnsType<APIKeyView> = [
    {
      title: t("ops.keyName"),
      key: "name",
      width: 220,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.name}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.keyPrefix}…</Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("ops.capabilities"),
      key: "capabilities",
      width: 220,
      render: (_, row) => (
        <Space size={4} wrap>
          {row.capabilities.map((capability) => <Tag key={capability}>{capabilityLabel(t, capability)}</Tag>)}
        </Space>
      ),
    },
    {
      title: t("document.status"),
      key: "status",
      width: 110,
      render: (_, row) => row.revokedAt
        ? <Tag color="red">{apiKeyStatusLabel(t, "revoked")}</Tag>
        : row.expiresAt && new Date(row.expiresAt).getTime() <= Date.now()
          ? <Tag color="orange">{apiKeyStatusLabel(t, "expired")}</Tag>
          : <Tag color="green">{apiKeyStatusLabel(t, "active")}</Tag>,
    },
    {
      title: t("ops.expiresAt"),
      key: "expiresAt",
      width: 180,
      render: (_, row) => row.expiresAt ? formatTime(row.expiresAt) : t("ops.neverExpires"),
    },
    { title: t("ops.lastUsed"), dataIndex: "lastUsedAt", key: "lastUsedAt", width: 180, render: (value?: string) => value ? formatTime(value) : "-" },
    { title: t("common.createdAt"), dataIndex: "createdAt", key: "createdAt", width: 180, render: (value: string) => formatTime(value) },
    {
      title: t("common.actions"),
      key: "actions",
      width: 110,
      render: (_, row) => row.revokedAt ? null : (
        <Button size="small" danger icon={<DeleteOutlined />} onClick={() => revoke(row)}>{t("ops.revoke")}</Button>
      ),
    },
  ];

  const counterRows = counterEntries.map(([name, value]) => ({ name, value }));
  const timingRows = timingEntries.map(([name, timing]) => ({ name, ...timing }));

  const metricsContent = (
    <div className="ops-stack">
      <Card
        title={t("ops.metrics")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void refreshAll()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" type="primary" icon={<CloudSyncOutlined />} loading={reconciling} onClick={() => void reconcile()}>
              {t("ops.reconcile")}
            </Button>
          </Space>
        )}
      >
        {metrics.isLoading && <LoadingBlock />}
        {metrics.error && <QueryFallback error={metrics.error} retry={() => void metrics.refetch()} />}
        {metrics.data && (
          <div className="ops-stack">
            <Descriptions size="small" column={{ xs: 1, md: 3 }} bordered>
              <Descriptions.Item label={t("ops.startedAt")}>{formatTime(metrics.data.startedAt)}</Descriptions.Item>
              <Descriptions.Item label={t("ops.queues")}>{Object.keys(metrics.data.queues ?? {}).length}</Descriptions.Item>
              <Descriptions.Item label={t("ops.queueError")}>{metrics.data.queueError || t("common.none")}</Descriptions.Item>
            </Descriptions>

            <Typography.Title level={5}>{t("ops.queues")}</Typography.Title>
            {metrics.data.queues ? (
              <Row gutter={[12, 12]}>
                {Object.entries(metrics.data.queues).map(([name, depth]) => (
                  <Col xs={24} sm={12} xl={6} key={name}>
                    <Card size="small" title={queueLabel(t, name)}>
                      <Space size={4} wrap>
                        <Tag>{t("ops.pending")} {depth.pending ?? 0}</Tag>
                        <Tag color="processing">{t("ops.queueActive")} {depth.active ?? 0}</Tag>
                        <Tag color="warning">{t("ops.retry")} {depth.retry ?? 0}</Tag>
                        <Tag color="error">{t("ops.archived")} {depth.dead ?? depth.archived ?? 0}</Tag>
                      </Space>
                    </Card>
                  </Col>
                ))}
              </Row>
            ) : <Alert type="warning" showIcon title={metrics.data.queueError || t("ops.queueUnavailable")} />}

            <Row gutter={[12, 12]}>
              <Col xs={24} lg={12}>
                <div className="ops-table-heading">
                  <Typography.Title level={5}>{t("ops.counters")}</Typography.Title>
                  <Tag className="tabular-nums">{counterRows.length}</Tag>
                </div>
                <div ref={counterTable.ref} className="capped-table capped-table-metrics">
                  <Table
                    size="small"
                    rowKey="name"
                    pagination={false}
                    dataSource={counterRows}
                    scroll={{ x: 360, y: counterTable.maxHeight }}
                    columns={[
                      {
                        title: t("ops.metricName"),
                        dataIndex: "name",
                        key: "name",
                        ellipsis: { showTitle: false },
                        render: (value: string) => <Typography.Text ellipsis={{ tooltip: value }} className="mono-small">{value}</Typography.Text>,
                      },
                      {
                        title: t("ops.value"),
                        dataIndex: "value",
                        key: "value",
                        width: 100,
                        align: "right",
                        render: (value: number) => <span className="ops-metric-value">{value}</span>,
                      },
                    ]}
                  />
                </div>
              </Col>
              <Col xs={24} lg={12}>
                <div className="ops-table-heading">
                  <Typography.Title level={5}>{t("ops.timings")}</Typography.Title>
                  <Tag className="tabular-nums">{timingRows.length}</Tag>
                </div>
                <div ref={timingTable.ref} className="capped-table capped-table-metrics">
                  <Table
                    size="small"
                    rowKey="name"
                    pagination={false}
                    dataSource={timingRows}
                    scroll={{ x: 460, y: timingTable.maxHeight }}
                    columns={[
                      {
                        title: t("ops.metricName"),
                        dataIndex: "name",
                        key: "name",
                        ellipsis: { showTitle: false },
                        render: (value: string) => <Typography.Text ellipsis={{ tooltip: value }} className="mono-small">{value}</Typography.Text>,
                      },
                      {
                        title: t("ops.count"),
                        dataIndex: "count",
                        key: "count",
                        width: 68,
                        align: "right",
                        render: (value: number) => <span className="ops-metric-value">{value}</span>,
                      },
                      {
                        title: t("ops.avg"),
                        key: "avg",
                        width: 86,
                        align: "right",
                        render: (_, row) => <span className="ops-metric-value">{`${(row.avgMs ?? 0).toFixed(1)}ms`}</span>,
                      },
                      {
                        title: t("ops.max"),
                        dataIndex: "maxMs",
                        key: "maxMs",
                        width: 92,
                        align: "right",
                        render: (value: number) => <span className="ops-metric-value">{`${(value ?? 0).toFixed(1)}ms`}</span>,
                      },
                    ]}
                  />
                </div>
              </Col>
            </Row>

            {reconcileReport && (
              <>
                <Typography.Title level={5}>{t("ops.reconcileReport")}</Typography.Title>
                <pre className="ops-report">{reconcileReport}</pre>
              </>
            )}
          </div>
        )}
      </Card>
    </div>
  );

  const deadLetterContent = (
    <Card title={t("ops.deadLetters")} extra={<Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void deadLetters.refetch()}>{t("common.refresh")}</Button>}>
      {deadLetters.isLoading && <LoadingBlock />}
      {deadLetters.error && <QueryFallback error={deadLetters.error} retry={() => void deadLetters.refetch()} />}
      {deadLetters.data && deadLetters.data.length === 0 && <Alert type="success" showIcon title={t("ops.noDeadLetters")} />}
      {deadLetters.data && deadLetters.data.length > 0 && (
        <div ref={deadLettersTable.ref} className="capped-table capped-table-dead-letters">
          <Table<DeadLetter>
            size="middle"
            rowKey="id"
            columns={deadLetterColumns}
            dataSource={deadLetters.data}
            pagination={false}
            scroll={{ x: 1090, y: deadLettersTable.maxHeight }}
          />
        </div>
      )}
    </Card>
  );

  const keysContent = (
    <Card
      title={t("ops.apiKeys")}
      extra={<Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setKeyOpen(true)}>{t("ops.createKey")}</Button>}
    >
      <Alert type="info" showIcon title={t("ops.capabilityNote")} className="settings-alert" />
      {apiKeys.isLoading && <LoadingBlock />}
      {apiKeys.error && <QueryFallback error={apiKeys.error} retry={() => void apiKeys.refetch()} />}
      {apiKeys.data && apiKeys.data.length === 0 && <Alert type="info" showIcon title={t("ops.noKeys")} />}
      {apiKeys.data && apiKeys.data.length > 0 && (
        <div ref={apiKeysTable.ref} className="capped-table capped-table-api-keys">
          <Table<APIKeyView>
            size="middle"
            rowKey="id"
            columns={keyColumns}
            dataSource={apiKeys.data}
            pagination={false}
            scroll={{ x: 1180, y: apiKeysTable.maxHeight }}
          />
        </div>
      )}
    </Card>
  );

function QualityContent() {
  const { t } = useTranslation();
  const quality = useOpsQuality();
  if (quality.isLoading) return <LoadingBlock />;
  if (quality.error) return <QueryFallback error={quality.error} retry={() => void quality.refetch()} />;
  const data = quality.data;
  if (!data) return null;
  const statusColor = data.qualityStatus === "regressed" ? "red" : data.qualityStatus === "passed" ? "green" : "default";
  const statusLabelText = data.qualityStatus === "regressed"
    ? t("ops.qualityRegressed")
    : data.qualityStatus === "passed" ? t("ops.qualityPassed") : t("ops.qualityNoEval");
  return (
    <Card
      data-testid="ops-quality"
      title={t("ops.quality")}
      extra={<Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void quality.refetch()}>{t("common.refresh")}</Button>}
    >
      <Flex vertical gap={16}>
        <Space size={8} wrap>
          <Tag data-testid="ops-quality-status" color={statusColor}>{statusLabelText}</Tag>
          <Typography.Text type="secondary">{t("ops.qualityHint")}</Typography.Text>
        </Space>
        <Descriptions size="small" column={4}>
          <Descriptions.Item label={t("ops.qualityHelpful")}><span data-testid="ops-quality-helpful">{data.helpful}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityUnhelpful")}><span data-testid="ops-quality-unhelpful">{data.unhelpful}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityClicks")}><span data-testid="ops-quality-clicks">{data.citationClicks}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityRate")}>{`${Math.round(data.helpfulRate * 100)}%`}</Descriptions.Item>
        </Descriptions>
        {data.latestEval ? (
          <Descriptions size="small" column={3} title={t("ops.qualityLatestEval")}>
            <Descriptions.Item label="documentHitRate">{data.latestEval.metrics?.documentHitRate ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="recallAtK">{data.latestEval.metrics?.recallAtK ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="groundedness">{data.latestEval.metrics?.groundedness ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="citationAccuracy">{data.latestEval.metrics?.citationAccuracy ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="refusalRate">{data.latestEval.metrics?.refusalRate ?? "-"}</Descriptions.Item>
            <Descriptions.Item label={t("ops.qualityEvalStatus")}>{data.latestEval.status}</Descriptions.Item>
          </Descriptions>
        ) : (
          <Alert type="info" showIcon title={t("ops.qualityNoEvalHint")} />
        )}
        {data.topUnhelpful.length > 0 && (
          <div>
            <Typography.Text strong>{t("ops.qualityTopUnhelpful")}</Typography.Text>
            <ul>
              {data.topUnhelpful.map((item) => (
                <li key={item.chunkId}><Typography.Text code>{item.chunkId}</Typography.Text> · {item.count}</li>
              ))}
            </ul>
          </div>
        )}
      </Flex>
    </Card>
  );
}

  return (
    <div className="page">
      <PageHeader title={t("ops.title")} description={t("ops.description")} />
      <Tabs
        className="ops-tabs sticky-page-tabs"
        activeKey={tab}
        onChange={setTab}
        items={[
          { key: "runtime", label: t("ops.metrics"), icon: <ApiOutlined />, children: metricsContent },
          { key: "quality", label: t("ops.quality"), icon: <CloudSyncOutlined />, children: <QualityContent /> },
          { key: "deadLetters", label: t("ops.deadLetters"), icon: <WarningOutlined />, children: deadLetterContent },
          { key: "apiKeys", label: t("ops.apiKeys"), icon: <ApiOutlined />, children: keysContent },
        ]}
      />

      <Modal
        open={keyOpen}
        title={t("ops.createKey")}
        okText={t("ops.createKey")}
        cancelText={t("common.cancel")}
        confirmLoading={creatingKey}
        onCancel={() => setKeyOpen(false)}
        onOk={() => void createKey()}
        okButtonProps={{ disabled: !keyName.trim() }}
      >
        <Flex vertical gap={16}>
          <div>
            <Typography.Text strong>{t("ops.keyName")}</Typography.Text>
            <Input value={keyName} onChange={(event) => setKeyName(event.target.value)} placeholder={t("ops.keyNamePlaceholder")} />
          </div>
          <div>
            <Typography.Text strong>{t("ops.capabilities")}</Typography.Text>
            <Checkbox.Group
              className="capability-grid"
              value={selectedCapabilities}
              onChange={(values) => setSelectedCapabilities(values as string[])}
              options={capabilityOptions.map((capability) => ({ value: capability, label: capabilityLabel(t, capability) }))}
            />
          </div>
        </Flex>
      </Modal>

      <Modal
        open={Boolean(issuedToken)}
        title={t("ops.tokenTitle")}
        onCancel={() => setIssuedToken("")}
        onOk={() => setIssuedToken("")}
        okText={t("common.close")}
        cancelButtonProps={{ style: { display: "none" } }}
      >
        <Alert type="warning" showIcon title={t("ops.tokenOnce")} className="settings-alert" />
        <Typography.Paragraph className="token-box" copyable={{ text: issuedToken }}>
          <code>{issuedToken}</code>
        </Typography.Paragraph>
      </Modal>
    </div>
  );
}
