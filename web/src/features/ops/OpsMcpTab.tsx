import { ReloadOutlined } from "@ant-design/icons";
import { Alert, Button, Card, Descriptions, Flex, Input, Segmented, Select, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { useMCPConnections, useMCPInvocations } from "../../api/hooks";
import type { MCPConnectionSummary, MCPInvocation } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { MCP_OUTCOME_VALUES, apiKeyStatusLabel, mcpOutcomeLabel, mcpOutcomeTone, toneColor } from "../../utils/enums";
import { formatTime } from "../../utils/format";

type OpsMcpTabProps = {
  active: boolean;
};

export function OpsMcpTab({ active }: OpsMcpTabProps) {
  const { t } = useTranslation();
  const [mcpDays, setMcpDays] = useState(30);
  const [mcpSubView, setMcpSubView] = useState<"summary" | "invocations">("summary");
  const [mcpKeyFilter, setMcpKeyFilter] = useState("");
  const [mcpOutcomeFilter, setMcpOutcomeFilter] = useState("");
  const [mcpToolFilter, setMcpToolFilter] = useState("");
  const [mcpInvPage, setMcpInvPage] = useState(0);

  const mcpConnections = useMCPConnections(mcpDays, active);
  const mcpInvocations = useMCPInvocations({
    apiKeyId: mcpKeyFilter || undefined,
    outcome: mcpOutcomeFilter || undefined,
    tool: mcpToolFilter.trim() || undefined,
    limit: 30,
    offset: mcpInvPage * 30,
  }, active && mcpSubView === "invocations");

  const mcpConnectionsTable = useRemainingTableHeight({
    active: active && mcpSubView === "summary",
    minHeight: 220,
    deps: [mcpConnections.data?.connections.length, mcpDays],
  });
  const mcpInvocationsTable = useRemainingTableHeight({
    active: active && mcpSubView === "invocations",
    minHeight: 220,
    deps: [mcpInvocations.data?.items.length, mcpKeyFilter, mcpOutcomeFilter, mcpToolFilter, mcpInvPage],
  });

  const mcpConnectionColumns: TableColumnsType<MCPConnectionSummary> = [
    {
      title: t("ops.mcpColumnConnection"),
      key: "name",
      width: 220,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Space size={6} wrap>
            <Typography.Text strong>{row.apiKeyName}</Typography.Text>
            <Tag color={row.status === "revoked" ? "red" : row.status === "expired" ? "orange" : "green"}>
              {apiKeyStatusLabel(t, row.status)}
            </Tag>
            {row.allowedMcpTools && row.allowedMcpTools.length > 0 && (
              <Tag color="blue" title={row.allowedMcpTools.join(", ")}>
                {t("ops.mcpToolWhitelistCount", { count: row.allowedMcpTools.length })}
              </Tag>
            )}
          </Space>
          <Typography.Text type="secondary" className="mono-small">
            {row.keyPrefix}…
            {row.rateLimitPerMinute ? ` · ${t("ops.rateLimitPerMinute", { count: row.rateLimitPerMinute })}` : ""}
          </Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("ops.mcpColumnCalls"),
      key: "totalCalls",
      width: 90,
      align: "right",
      render: (_, row) => <span className="ops-metric-value">{row.totalCalls}</span>,
    },
    {
      title: t("ops.mcpColumnSuccessRate"),
      key: "successRate",
      width: 96,
      align: "right",
      render: (_, row) => <span className="ops-metric-value">{row.totalCalls > 0 ? `${Math.round(row.successRate * 100)}%` : "-"}</span>,
    },
    {
      title: t("ops.mcpColumnLatency"),
      key: "latency",
      width: 140,
      align: "right",
      render: (_, row) => (
        <span className="ops-metric-value">
          {row.totalCalls > 0 ? `${row.p95LatencyMs.toFixed(0)}ms / ${row.avgLatencyMs.toFixed(0)}ms` : "-"}
        </span>
      ),
    },
    {
      title: t("ops.mcpColumnAnomalies"),
      key: "anomalies",
      width: 170,
      render: (_, row) => (
        <Space size={4} wrap>
          <Tag color={row.denied403Count > 0 ? "red" : "default"}>403: {row.denied403Count}</Tag>
          <Tag color={row.rateLimited429Count > 0 ? "orange" : "default"}>429: {row.rateLimited429Count}</Tag>
          <Tag color={row.timeoutCount > 0 ? "red" : "default"}>TO: {row.timeoutCount}</Tag>
        </Space>
      ),
    },
    {
      title: t("ops.mcpColumnLastClient"),
      dataIndex: "lastClient",
      key: "lastClient",
      width: 150,
      render: (value?: string) => value ? <Typography.Text className="mono-small">{value}</Typography.Text> : "-",
    },
    {
      title: t("ops.mcpColumnLastError"),
      key: "lastError",
      width: 160,
      render: (_, row) => row.lastErrorCode
        ? <Tag color="red">{row.lastErrorCode}</Tag>
        : "-",
    },
    {
      title: t("ops.mcpColumnLastCall"),
      key: "lastCallAt",
      width: 170,
      render: (_, row) => row.lastCallAt ? formatTime(row.lastCallAt) : "-",
    },
    {
      title: t("common.actions"),
      key: "actions",
      width: 90,
      render: (_, row) => (
        <Button
          size="small"
          onClick={() => {
            setMcpKeyFilter(row.apiKeyId);
            setMcpInvPage(0);
            setMcpSubView("invocations");
          }}
        >
          {t("ops.mcpInspectInvocations")}
        </Button>
      ),
    },
  ];

  const mcpConnectionNames = new Map(
    (mcpConnections.data?.connections ?? []).map((item) => [item.apiKeyId, item.apiKeyName]),
  );

  const mcpInvocationColumns: TableColumnsType<MCPInvocation> = [
    {
      title: t("ops.mcpInvTime"),
      dataIndex: "createdAt",
      key: "createdAt",
      width: 175,
      render: (value: string) => formatTime(value),
    },
    {
      title: t("ops.mcpInvKey"),
      dataIndex: "apiKeyId",
      key: "apiKeyId",
      width: 160,
      render: (value: string) => mcpConnectionNames.get(value) ?? value,
    },
    {
      title: t("ops.mcpInvTool"),
      dataIndex: "toolName",
      key: "toolName",
      width: 170,
      render: (value: string) => <Typography.Text className="mono-small">{value}</Typography.Text>,
    },
    {
      title: t("ops.mcpInvClient"),
      dataIndex: "clientName",
      key: "clientName",
      width: 150,
      render: (value?: string) => value || "-",
    },
    {
      title: t("ops.mcpInvStatus"),
      dataIndex: "statusCode",
      key: "statusCode",
      width: 85,
      align: "right",
      render: (value: number) => <span className="ops-metric-value">{value}</span>,
    },
    {
      title: t("ops.mcpInvOutcome"),
      dataIndex: "outcome",
      key: "outcome",
      width: 110,
      render: (value: string) => <Tag color={toneColor(mcpOutcomeTone(value))}>{mcpOutcomeLabel(t, value)}</Tag>,
    },
    {
      title: t("ops.mcpInvError"),
      dataIndex: "errorCode",
      key: "errorCode",
      width: 140,
      render: (value?: string) => value ? <Typography.Text type="danger" className="mono-small">{value}</Typography.Text> : "-",
    },
    {
      title: t("ops.mcpInvDuration"),
      dataIndex: "durationMs",
      key: "durationMs",
      width: 90,
      align: "right",
      render: (value: number) => <span className="ops-metric-value">{`${value}ms`}</span>,
    },
  ];

  return (
    <Card
      title={t("ops.mcpConnections")}
      extra={(
        <Space wrap>
          <Segmented
            size="small"
            value={mcpSubView}
            onChange={(val) => setMcpSubView(val as "summary" | "invocations")}
            options={[
              { value: "summary", label: t("ops.mcpViewSummary") },
              { value: "invocations", label: t("ops.mcpViewInvocations") },
            ]}
          />
          <Select
            size="small"
            value={mcpDays}
            onChange={setMcpDays}
            options={[
              { value: 7, label: t("ops.mcpWindow7") },
              { value: 30, label: t("ops.mcpWindow30") },
            ]}
          />
          <Button
            size="small"
            shape="round"
            icon={<ReloadOutlined />}
            onClick={() => void Promise.all([mcpConnections.refetch(), mcpInvocations.refetch()])}
          >
            {t("common.refresh")}
          </Button>
          <Link to="/mcp">
            <Button size="small" shape="round" type="primary">{t("ops.mcpOpenAccess")}</Button>
          </Link>
        </Space>
      )}
    >
      <div className="ops-stack">
        {mcpSubView === "summary" ? (
          <>
            {mcpConnections.isLoading && <LoadingBlock />}
            {mcpConnections.error && <QueryFallback error={mcpConnections.error} retry={() => void mcpConnections.refetch()} />}
            {mcpConnections.data && (
              <>
                <Descriptions size="small" column={{ xs: 2, md: 4, xl: 7 }} bordered>
                  <Descriptions.Item label={t("ops.mcpTotalsActive")}>
                    <span className="ops-metric-value">
                      {mcpConnections.data.totals.activeConnections} / {mcpConnections.data.totals.totalConnections}
                    </span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsCalls")}>
                    <span className="ops-metric-value">{mcpConnections.data.totals.totalCalls}</span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsSuccessRate")}>
                    <span className="ops-metric-value">
                      {mcpConnections.data.totals.totalCalls > 0
                        ? `${Math.round(mcpConnections.data.totals.successRate * 100)}%`
                        : "-"}
                    </span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsDenied")}>
                    <span className="ops-metric-value">{mcpConnections.data.totals.denied403Count}</span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsRateLimited")}>
                    <span className="ops-metric-value">{mcpConnections.data.totals.rateLimited429Count}</span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsTimeouts")}>
                    <span className="ops-metric-value">{mcpConnections.data.totals.timeoutCount}</span>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("ops.mcpTotalsP95")}>
                    <span className="ops-metric-value">
                      {mcpConnections.data.totals.totalCalls > 0
                        ? `${mcpConnections.data.totals.p95LatencyMs.toFixed(0)}ms`
                        : "-"}
                    </span>
                  </Descriptions.Item>
                </Descriptions>
                {mcpConnections.data.connections.length === 0 ? (
                  <Alert type="info" showIcon title={t("ops.mcpNoConnections")} />
                ) : (
                  <div ref={mcpConnectionsTable.ref} className="capped-table capped-table-mcp">
                    <Table<MCPConnectionSummary>
                      size="middle"
                      rowKey="apiKeyId"
                      columns={mcpConnectionColumns}
                      dataSource={mcpConnections.data.connections}
                      pagination={false}
                      scroll={{ x: 1280, y: mcpConnectionsTable.maxHeight }}
                    />
                  </div>
                )}
              </>
            )}
          </>
        ) : (
          <>
            <Flex gap={8} wrap>
              <Select
                allowClear
                style={{ minWidth: 200 }}
                value={mcpKeyFilter || undefined}
                placeholder={t("ops.mcpAllKeys")}
                options={(mcpConnections.data?.connections ?? []).map((item) => ({
                  value: item.apiKeyId,
                  label: `${item.apiKeyName} (${item.keyPrefix}…)`,
                }))}
                onChange={(value) => {
                  setMcpKeyFilter(value ?? "");
                  setMcpInvPage(0);
                }}
              />
              <Select
                allowClear
                style={{ minWidth: 150 }}
                value={mcpOutcomeFilter || undefined}
                placeholder={t("ops.mcpAllOutcomes")}
                options={MCP_OUTCOME_VALUES.map((outcome) => ({
                  value: outcome,
                  label: mcpOutcomeLabel(t, outcome),
                }))}
                onChange={(value) => {
                  setMcpOutcomeFilter(value ?? "");
                  setMcpInvPage(0);
                }}
              />
              <Input
                allowClear
                style={{ width: 220 }}
                value={mcpToolFilter}
                placeholder={t("ops.mcpFilterToolPlaceholder")}
                onChange={(event) => {
                  setMcpToolFilter(event.target.value);
                  setMcpInvPage(0);
                }}
              />
            </Flex>
            {mcpInvocations.isLoading && <LoadingBlock />}
            {mcpInvocations.error && <QueryFallback error={mcpInvocations.error} retry={() => void mcpInvocations.refetch()} />}
            {mcpInvocations.data && mcpInvocations.data.items.length === 0 ? (
              <Alert type="info" showIcon title={t("ops.mcpNoInvocations")} />
            ) : mcpInvocations.data && (
              <div ref={mcpInvocationsTable.ref} className="capped-table capped-table-mcp-invocations">
                <Table<MCPInvocation>
                  size="middle"
                  rowKey="id"
                  columns={mcpInvocationColumns}
                  dataSource={mcpInvocations.data.items}
                  scroll={{ x: 960, y: mcpInvocationsTable.maxHeight }}
                  pagination={{
                    current: mcpInvPage + 1,
                    pageSize: 30,
                    total: mcpInvocations.data.total,
                    onChange: (page) => setMcpInvPage(page - 1),
                    showSizeChanger: false,
                  }}
                />
              </div>
            )}
          </>
        )}
      </div>
    </Card>
  );
}
