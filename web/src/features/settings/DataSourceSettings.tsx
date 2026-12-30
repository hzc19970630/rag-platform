import { Alert, App, Button, Empty, Flex, Space, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../api/client";
import { queryKeys, useConnectors, useConnectorTypes, useFolders } from "../../api/hooks";
import type { Connector, ConnectorTestResult, ConnectorTypeInfo, ConnectorUpdateRequest } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { CONNECTOR_TYPE_VALUES, connectorTypeLabel } from "../../utils/enums";
import { ConnectorCard } from "./datasource/ConnectorCard";
import { ConnectorFormModal } from "./datasource/ConnectorFormModal";
import { ConnectorPermissionsModal } from "./datasource/ConnectorPermissionsModal";
import type { DataSourceSettingsProps } from "./datasource/types";

export function DataSourceSettings({ knowledgeBaseId, knowledgeBaseName, canOperate }: DataSourceSettingsProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const connectors = useConnectors(knowledgeBaseId, canOperate);
  const connectorTypesQuery = useConnectorTypes(canOperate);
  const foldersQuery = useFolders(knowledgeBaseId, canOperate);
  const folders = foldersQuery.data ?? [];

  const [syncing, setSyncing] = useState("");
  const [testing, setTesting] = useState("");
  const [toggling, setToggling] = useState("");
  const [deleting, setDeleting] = useState("");
  const [testResults, setTestResults] = useState<Record<string, ConnectorTestResult>>({});
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Connector | undefined>(undefined);
  const [permissionsTarget, setPermissionsTarget] = useState<Connector | undefined>(undefined);

  // Synthesize built-in fallback list so offline mocks or transient errors never hide built-ins.
  const connectorTypes = useMemo<ConnectorTypeInfo[]>(() => {
    const remote = connectorTypesQuery.data ?? [];
    if (remote.length > 0) return remote;
    return CONNECTOR_TYPE_VALUES.map((type) => ({
      type,
      displayName: connectorTypeLabel(t, type),
      builtin: true,
      supportsSourceAcl: true,
      supportedCredentialTypes: type === "s3" ? ["none", "s3_static"] : ["none", "bearer", "basic", "header"],
    }));
  }, [connectorTypesQuery.data, t]);

  const typeInfoByKey = useMemo(() => {
    const map = new Map<string, ConnectorTypeInfo>();
    for (const info of connectorTypes) {
      map.set(info.type, info);
    }
    return map;
  }, [connectorTypes]);

  const folderNameById = useMemo(() => {
    const map = new Map<string, string>();
    for (const folder of folders) {
      map.set(folder.id, folder.name);
    }
    return map;
  }, [folders]);

  if (!canOperate) {
    return (
      <div className="settings-section">
        <Alert type="info" showIcon message={t("dataSource.readOnlyHint")} className="settings-alert" />
      </div>
    );
  }
  if (connectors.isLoading) return <LoadingBlock />;
  if (connectors.error) return <QueryFallback error={connectors.error} retry={() => void connectors.refetch()} />;
  const rows = connectors.data ?? [];

  async function sync(connector: Connector) {
    if (syncing) return;
    setSyncing(connector.id);
    try {
      await api(`/connectors/${encodeURIComponent(connector.id)}/sync`, { method: "POST" });
      message.success(t("dataSource.syncStarted"));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.connectorRuns(connector.id) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.connectorPermissions(connector.id) }),
      ]);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.syncFailed"));
    } finally {
      setSyncing("");
    }
  }

  async function testConnection(connector: Connector) {
    if (testing) return;
    setTesting(connector.id);
    try {
      const result = await api<ConnectorTestResult>(`/connectors/${encodeURIComponent(connector.id)}/test`, { method: "POST" });
      setTestResults((prev) => ({ ...prev, [connector.id]: result }));
      if (result.ok) {
        message.success(t("dataSource.testPassed", { latency: result.latencyMs, count: result.sampleCount }));
      } else {
        message.error(t("dataSource.testFailed", { message: result.message || "-" }));
      }
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.testRequestFailed"));
    } finally {
      setTesting("");
    }
  }

  async function toggleEnabled(connector: Connector) {
    if (toggling) return;
    setToggling(connector.id);
    try {
      const payload: ConnectorUpdateRequest = { enabled: !connector.enabled };
      await api(`/connectors/${encodeURIComponent(connector.id)}`, { method: "PATCH", body: JSON.stringify(payload) });
      message.success(t("dataSource.toggleSuccess"));
      await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.toggleFailed"));
    } finally {
      setToggling("");
    }
  }

  async function removeConnector(connector: Connector) {
    if (deleting) return;
    setDeleting(connector.id);
    try {
      await api(`/connectors/${encodeURIComponent(connector.id)}`, { method: "DELETE" });
      message.success(t("dataSource.deleteSuccess"));
      await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.deleteFailed"));
    } finally {
      setDeleting("");
    }
  }

  function openCreate() {
    setEditing(undefined);
    setModalOpen(true);
  }

  function openEdit(connector: Connector) {
    setEditing(connector);
    setModalOpen(true);
  }

  return (
    <div className="settings-section">
      {!canOperate && <Alert type="info" showIcon message={t("dataSource.readOnlyHint")} className="settings-alert" />}
      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("dataSource.title")}</Typography.Title>
            <Typography.Text type="secondary">{t("dataSource.hint")}</Typography.Text>
          </div>
          <Space>
            {canOperate && (
              <Button type="primary" size="small" onClick={openCreate}>
                {t("dataSource.add")}
              </Button>
            )}
            <Button size="small" loading={connectors.isFetching} onClick={() => void connectors.refetch()}>
              {t("common.refresh")}
            </Button>
          </Space>
        </header>
        {rows.length === 0
          ? <Empty description={t("dataSource.empty")} />
          : (
            <Flex vertical gap={12}>
              {rows.map((connector) => (
                <ConnectorCard
                  key={connector.id}
                  connector={connector}
                  typeInfo={typeInfoByKey.get(connector.type)}
                  targetFolderName={connector.config?.targetFolderId ? folderNameById.get(connector.config.targetFolderId) : undefined}
                  canOperate={canOperate}
                  syncing={syncing === connector.id}
                  testing={testing === connector.id}
                  toggling={toggling === connector.id}
                  deleting={deleting === connector.id}
                  testResult={testResults[connector.id]}
                  onSync={() => void sync(connector)}
                  onTest={() => void testConnection(connector)}
                  onPermissions={() => setPermissionsTarget(connector)}
                  onEdit={() => openEdit(connector)}
                  onToggle={() => void toggleEnabled(connector)}
                  onDelete={() => void removeConnector(connector)}
                />
              ))}
            </Flex>
          )}
      </section>

      <ConnectorFormModal
        open={modalOpen}
        knowledgeBaseId={knowledgeBaseId}
        knowledgeBaseName={knowledgeBaseName || t("dataSource.targetFolderRoot")}
        folders={folders}
        connectorTypes={connectorTypes}
        typeInfoByKey={typeInfoByKey}
        connector={editing}
        onClose={() => setModalOpen(false)}
        onSaved={async () => {
          setModalOpen(false);
          await queryClient.invalidateQueries({ queryKey: queryKeys.connectors(knowledgeBaseId) });
          if (editing) {
            await queryClient.invalidateQueries({ queryKey: queryKeys.connectorPermissions(editing.id) });
          }
        }}
      />

      <ConnectorPermissionsModal
        connector={permissionsTarget}
        folderNameById={folderNameById}
        onClose={() => setPermissionsTarget(undefined)}
      />
    </div>
  );
}
