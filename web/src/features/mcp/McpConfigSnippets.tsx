import { Alert, Flex, Input, Segmented, Select, Space, Tabs, Typography } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { apiBase } from "../../api/client";
import type { KnowledgeBase } from "../../api/types";
import { formatTime } from "../../utils/format";
import type { IssuedKey } from "./McpKeysCard";

export const mcpClients = ["qoder", "claude", "cursor", "generic"] as const;

export type McpClient = (typeof mcpClients)[number];

export type McpTransportMode = "remote_http" | "remote_sse" | "stdio";

export function mcpRemoteEndpointUrl(apiUrl: string, mode: "remote_http" | "remote_sse"): string {
  const base = apiUrl.trim().replace(/\/+$/, "") || "/api/v1";
  const resolved = base.startsWith("http://") || base.startsWith("https://")
    ? base
    : (typeof window !== "undefined" ? `${window.location.origin}${base.startsWith("/") ? "" : "/"}${base}` : base);
  return mode === "remote_sse" ? `${resolved}/mcp/sse` : `${resolved}/mcp`;
}

export function buildMcpRemoteConfig(input: {
  apiUrl: string;
  apiKey: string;
  transport: "remote_http" | "remote_sse";
}): string {
  const endpoint = mcpRemoteEndpointUrl(input.apiUrl, input.transport);
  return JSON.stringify(
    {
      mcpServers: {
        "rag-platform": {
          type: input.transport === "remote_sse" ? "sse" : "streamable-http",
          url: endpoint,
          headers: {
            Authorization: `Bearer ${input.apiKey}`,
          },
        },
      },
    },
    null,
    2,
  );
}

export function buildMcpClientConfig(input: {
  apiUrl: string;
  apiKey: string;
  command: string;
  defaultKnowledgeBaseId?: string;
}): string {
  const env: Record<string, string> = {
    RAG_API_URL: input.apiUrl,
    RAG_API_KEY: input.apiKey,
  };
  if (input.defaultKnowledgeBaseId?.trim()) {
    env.RAG_DEFAULT_KNOWLEDGE_BASE_ID = input.defaultKnowledgeBaseId.trim();
  }
  return JSON.stringify(
    {
      mcpServers: {
        "rag-platform": {
          command: input.command,
          env,
        },
      },
    },
    null,
    2,
  );
}

export type McpConfigSnippetsProps = {
  knowledgeBases: KnowledgeBase[];
  knowledgeBaseIds: string[];
  issued?: IssuedKey;
  remoteEnabledDefault: boolean;
};

export function McpConfigSnippets({
  knowledgeBases,
  knowledgeBaseIds,
  issued,
  remoteEnabledDefault,
}: McpConfigSnippetsProps) {
  const { t } = useTranslation();
  const [transportMode, setTransportMode] = useState<McpTransportMode>(remoteEnabledDefault ? "remote_http" : "stdio");
  const [apiUrl, setApiUrl] = useState(apiBase);
  const [command, setCommand] = useState("rag-mcp");
  const [defaultKnowledgeBaseId, setDefaultKnowledgeBaseId] = useState<string>("");

  const activeScopeIds = issued?.knowledgeBaseIds ?? knowledgeBaseIds;
  const effectiveDefaultKb = activeScopeIds.length > 1 && activeScopeIds.includes(defaultKnowledgeBaseId)
    ? defaultKnowledgeBaseId
    : "";
  const effectiveApiUrl = apiUrl.trim() || apiBase;
  const effectiveToken = issued?.token ?? "${RAG_API_KEY}";
  const remoteEndpoint = transportMode === "stdio"
    ? ""
    : mcpRemoteEndpointUrl(effectiveApiUrl, transportMode);
  const clientConfig = transportMode === "stdio"
    ? buildMcpClientConfig({
      apiUrl: effectiveApiUrl,
      apiKey: effectiveToken,
      command: command.trim() || "rag-mcp",
      defaultKnowledgeBaseId: effectiveDefaultKb,
    })
    : buildMcpRemoteConfig({
      apiUrl: effectiveApiUrl,
      apiKey: effectiveToken,
      transport: transportMode,
    });

  return (
    <>
      <div>
        <Typography.Text strong className="mcp-field-label">{t("mcp.transportMode")}</Typography.Text>
        <div>
          <Segmented
            value={transportMode}
            onChange={(value) => setTransportMode(value as McpTransportMode)}
            options={[
              { value: "remote_http", label: t("mcp.transportRemoteHttp") },
              { value: "remote_sse", label: t("mcp.transportRemoteSse") },
              { value: "stdio", label: t("mcp.transportStdio") },
            ]}
          />
        </div>
      </div>
      {transportMode !== "stdio" && (
        <Alert
          type="info"
          showIcon
          title={(
            <Space wrap>
              <span>{t("mcp.remoteEndpointLabel")}:</span>
              <Typography.Text code copyable>{remoteEndpoint}</Typography.Text>
            </Space>
          )}
          description={transportMode === "remote_sse" ? t("mcp.remoteSseNote") : t("mcp.remoteHttpNote")}
        />
      )}
      <Flex gap={16} wrap>
        <div className="mcp-inline-field">
          <Typography.Text strong>{t("mcp.apiUrl")}</Typography.Text>
          <Input value={apiUrl} onChange={(event) => setApiUrl(event.target.value)} />
        </div>
        {transportMode === "stdio" && (
          <div className="mcp-inline-field">
            <Typography.Text strong>{t("mcp.binaryPath")}</Typography.Text>
            <Input value={command} onChange={(event) => setCommand(event.target.value)} />
          </div>
        )}
      </Flex>
      {transportMode === "stdio" && (activeScopeIds.length > 1 ? (
        <div>
          <Typography.Text strong className="mcp-field-label">{t("mcp.defaultKbLabel")}</Typography.Text>
          <Select
            allowClear
            className="mcp-field"
            value={effectiveDefaultKb || undefined}
            placeholder={t("mcp.defaultKbAuto")}
            options={knowledgeBases
              .filter((kb) => activeScopeIds.includes(kb.id))
              .map((kb) => ({ value: kb.id, label: `${kb.name} (${kb.id})` }))}
            onChange={(value) => setDefaultKnowledgeBaseId(value ?? "")}
          />
        </div>
      ) : activeScopeIds.length === 1 && (
        <Alert type="info" showIcon title={t("mcp.defaultKbSingleHint")} />
      ))}
      {issued ? (
        <Alert
          type="success"
          showIcon
          title={t("mcp.keyIssued", { name: issued.name, scope: issued.knowledgeBaseNames.join(", ") })}
          description={[
            issued.expiresAt ? t("mcp.expiresAt", { days: issued.days, date: formatTime(issued.expiresAt) }) : t("mcp.neverExpires"),
            issued.allowedMcpTools.length > 0 ? t("mcp.tokenToolsScope", { tools: issued.allowedMcpTools.join(", ") }) : "",
          ].filter(Boolean).join(" ")}
        />
      ) : (
        <Alert type="warning" showIcon title={t("mcp.keyRequiredForConfig")} />
      )}
      <Typography.Paragraph className="token-box" copyable={{ text: clientConfig }}>
        <pre className="ops-report">{clientConfig}</pre>
      </Typography.Paragraph>
      <Tabs
        size="small"
        items={mcpClients.map((client) => ({
          key: client,
          label: t(`mcp.clients.${client}.label`),
          children: <Typography.Text type="secondary">{t(`mcp.clients.${client}.location`)}</Typography.Text>,
        }))}
      />
    </>
  );
}
