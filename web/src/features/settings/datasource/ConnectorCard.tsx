import { Alert, Button, Card, Flex, List, Popconfirm, Space, Tag, Typography } from "antd";
import { useTranslation } from "react-i18next";
import { useConnectorRuns } from "../../../api/hooks";
import type { Connector, ConnectorRun, ConnectorTestResult, ConnectorTypeInfo } from "../../../api/types";
import { LoadingBlock } from "../../../components/QueryFallback";
import { StatusBadge } from "../../../components/StatusBadge";
import { aclModeLabel, connectorTypeLabel } from "../../../utils/enums";
import { formatTime } from "../../../utils/format";
import { connectorEndpointSummary, isExternalPluginType, normalizeACLMode } from "./types";

type ConnectorCardProps = {
  connector: Connector;
  typeInfo?: ConnectorTypeInfo;
  targetFolderName?: string;
  canOperate: boolean;
  syncing: boolean;
  testing: boolean;
  toggling: boolean;
  deleting: boolean;
  testResult?: ConnectorTestResult;
  onSync: () => void;
  onTest: () => void;
  onPermissions: () => void;
  onEdit: () => void;
  onToggle: () => void;
  onDelete: () => void;
};

export function ConnectorCard({
  connector,
  typeInfo,
  targetFolderName,
  canOperate,
  syncing,
  testing,
  toggling,
  deleting,
  testResult,
  onSync,
  onTest,
  onPermissions,
  onEdit,
  onToggle,
  onDelete,
}: ConnectorCardProps) {
  const { t } = useTranslation();
  const runs = useConnectorRuns(connector.id);
  const connectorRuns = runs.data ?? [];
  const dmsPreset = connector.type === "enterprise_dms" ? connector.config?.enterpriseDms?.preset : undefined;
  const isExternalPlugin = isExternalPluginType(connector.type, typeInfo);
  const typeLabel = isExternalPlugin
    ? (typeInfo?.displayName || connector.type)
    : connectorTypeLabel(t, connector.type);
  const aclMode = normalizeACLMode(connector.config?.aclMode);

  return (
    <Card size="small" className="connector-card">
      <Flex justify="space-between" align="flex-start" gap={12} wrap="wrap">
        <div>
          <Space size={8} wrap>
            <Typography.Text strong>{connector.name}</Typography.Text>
            <Tag>{typeLabel}</Tag>
            {isExternalPlugin && <Tag color="magenta">{t("dataSource.externalPluginBadge")}</Tag>}
            {dmsPreset && <Tag color="purple">{t(`dataSource.dmsPresets.${dmsPreset}`, { defaultValue: dmsPreset })}</Tag>}
            {aclMode !== "knowledge_base" && (
              <Tag color={aclMode === "source_item_acl" ? "volcano" : "cyan"}>
                {aclModeLabel(t, aclMode)}
              </Tag>
            )}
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
            {t("dataSource.url")}: <code>{connectorEndpointSummary(connector, typeInfo)}</code>
          </div>
          <div className="setting-help">
            {t("dataSource.lastSync")}: {formatTime(connector.lastSyncAt)} · {t("dataSource.interval")}: {connector.syncIntervalSeconds || 0}s
          </div>
        </div>
        {canOperate && (
          <Space wrap size={6}>
            <Button size="small" onClick={onPermissions}>{t("dataSource.permissions")}</Button>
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
