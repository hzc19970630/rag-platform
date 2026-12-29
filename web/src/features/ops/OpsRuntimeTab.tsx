import { CloudSyncOutlined, ReloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Col, Descriptions, Row, Space, Table, Tag, Typography } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { LONG_REQUEST_TIMEOUT_MS, api } from "../../api/client";
import { useOpsMetrics } from "../../api/hooks";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { queueLabel } from "../../utils/enums";
import { formatTime } from "../../utils/format";

type OpsRuntimeTabProps = {
  active: boolean;
  onRefreshAll: () => Promise<void>;
};

export function OpsRuntimeTab({ active, onRefreshAll }: OpsRuntimeTabProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const metrics = useOpsMetrics();
  const [reconciling, setReconciling] = useState(false);
  const [reconcileReport, setReconcileReport] = useState("");

  const counterEntries = Object.entries(metrics.data?.counters ?? {});
  const timingEntries = Object.entries(metrics.data?.timings ?? {});
  const counterTable = useRemainingTableHeight({ active, minHeight: 200, deps: [counterEntries.length, Boolean(reconcileReport)] });
  const timingTable = useRemainingTableHeight({ active, minHeight: 200, deps: [timingEntries.length, Boolean(reconcileReport)] });

  async function reconcile() {
    setReconciling(true);
    try {
      const report = await api<Record<string, number>>("/ops/reconcile", { method: "POST", timeoutMs: LONG_REQUEST_TIMEOUT_MS });
      setReconcileReport(JSON.stringify(report, null, 2));
      message.success(t("ops.reconcileDone"));
      await onRefreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ops.reconcileFailed"));
    } finally {
      setReconciling(false);
    }
  }

  const counterRows = counterEntries.map(([name, value]) => ({ name, value }));
  const timingRows = timingEntries.map(([name, timing]) => ({ name, ...timing }));

  return (
    <div className="ops-stack">
      <Card
        title={t("ops.metrics")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void onRefreshAll()}>{t("common.refresh")}</Button>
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
}
