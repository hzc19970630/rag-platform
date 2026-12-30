import { KeyOutlined, SettingOutlined } from "@ant-design/icons";
import { Alert, Card, Divider, Flex, Space, Tabs, Tag } from "antd";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useKnowledgeBases } from "../api/hooks";
import { PageHeader } from "../components/PageHeader";
import { McpCatalogCard } from "../features/mcp/McpCatalogCard";
import { McpConfigSnippets } from "../features/mcp/McpConfigSnippets";
import { McpDiagnosticsCard } from "../features/mcp/McpDiagnosticsCard";
import { McpKeysCard, type IssuedKey } from "../features/mcp/McpKeysCard";
import { usePermissions } from "../session";

export {
  mcpPrompts,
  mcpReleaseUrl,
  mcpResources,
  mcpTools,
  type McpTool,
} from "../features/mcp/McpCatalogCard";
export {
  buildMcpClientConfig,
  buildMcpRemoteConfig,
  mcpClients,
  mcpRemoteEndpointUrl,
  type McpClient,
  type McpTransportMode,
} from "../features/mcp/McpConfigSnippets";
export {
  evidenceCount,
  MCP_PROBE_TIMEOUT_MS,
} from "../features/mcp/McpDiagnosticsCard";
export {
  mcpCapabilities,
  mcpDefaultKeyName,
  mcpExpiry,
  mcpExpiryOptions,
  mcpFederatedSearchPreset,
  mcpKeyRequest,
  mcpRateLimitOptions,
  mcpReadOnlySearchPreset,
  type McpKeyWriteOptions,
} from "../features/mcp/McpKeysCard";

type SetupTab = "key" | "config";

export function McpPage() {
  const { t } = useTranslation();
  const { canAdmin, me } = usePermissions();
  const knowledgeBases = useKnowledgeBases();
  const serverMcp = me.mcp;

  const [knowledgeBaseIds, setKnowledgeBaseIds] = useState<string[]>([]);
  const [setupTab, setSetupTab] = useState<SetupTab>("key");
  const [issued, setIssued] = useState<IssuedKey>();
  const firstKnowledgeBaseId = knowledgeBases.data?.[0]?.id;

  useEffect(() => {
    if (knowledgeBaseIds.length === 0 && firstKnowledgeBaseId) {
      setKnowledgeBaseIds([firstKnowledgeBaseId]);
    }
  }, [knowledgeBaseIds.length, firstKnowledgeBaseId]);

  if (!canAdmin) {
    return (
      <div className="page">
        <Alert type="error" showIcon title={t("common.noPermission")} description={t("mcp.noPermission")} />
      </div>
    );
  }

  const kbList = knowledgeBases.data ?? [];

  return (
    <div className="page">
      <PageHeader title={t("mcp.title")} description={t("mcp.description")} />

      <div className="ops-stack">
        <Alert
          type="info"
          showIcon
          title={t("mcp.boundary")}
          description={serverMcp ? (
            <Space wrap style={{ marginTop: 6 }}>
              <Tag color={serverMcp.remoteEnabled ? "green" : "default"}>
                {serverMcp.remoteEnabled
                  ? (serverMcp.remoteStateless ? t("mcp.statusRemoteStateless") : t("mcp.statusRemoteOn"))
                  : t("mcp.statusRemoteOff")}
              </Tag>
              <Tag color={serverMcp.writeToolsEnabled ? "volcano" : "default"}>
                {serverMcp.writeToolsEnabled ? t("mcp.statusWriteOn") : t("mcp.statusWriteOff")}
              </Tag>
            </Space>
          ) : undefined}
        />

        <Card className="mcp-setup-card">
          <Tabs
            className="mcp-setup-tabs"
            activeKey={setupTab}
            onChange={(key) => setSetupTab(key as SetupTab)}
            tabBarExtraContent={issued ? <Tag color="green">{issued.name}</Tag> : undefined}
            items={[
              {
                key: "key",
                label: t("mcp.keyStepTitle"),
                icon: <KeyOutlined />,
                children: (
                  <McpKeysCard
                    knowledgeBases={knowledgeBases.data}
                    knowledgeBasesLoading={knowledgeBases.isLoading}
                    knowledgeBasesError={knowledgeBases.error}
                    onRetryKnowledgeBases={() => void knowledgeBases.refetch()}
                    knowledgeBaseIds={knowledgeBaseIds}
                    onKnowledgeBaseIdsChange={setKnowledgeBaseIds}
                    serverMcp={serverMcp}
                    issued={issued}
                    onKeyIssued={setIssued}
                    onTokenSaved={() => setSetupTab("config")}
                  />
                ),
              },
              {
                key: "config",
                label: t("mcp.configStepTitle"),
                icon: <SettingOutlined />,
                children: (
                  <Flex vertical gap={16} className="mcp-setup-panel">
                    <McpConfigSnippets
                      knowledgeBases={kbList}
                      knowledgeBaseIds={knowledgeBaseIds}
                      issued={issued}
                      remoteEnabledDefault={Boolean(serverMcp?.remoteEnabled)}
                    />
                    <Divider style={{ margin: 0 }} />
                    <McpDiagnosticsCard
                      knowledgeBases={kbList}
                      knowledgeBaseIds={knowledgeBaseIds}
                      issued={issued}
                    />
                  </Flex>
                ),
              },
            ]}
          />
        </Card>

        <McpCatalogCard />
      </div>
    </div>
  );
}
