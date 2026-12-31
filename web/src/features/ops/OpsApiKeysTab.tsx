import { DeleteOutlined, PlusOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Checkbox, Flex, Input, InputNumber, Modal, Select, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useAPIKeys, useKnowledgeBases } from "../../api/hooks";
import type { APIKeyView } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { MCP_TOOLS, apiKeyStatusLabel, capabilityLabel } from "../../utils/enums";
import { formatTime } from "../../utils/format";

const capabilityOptions = [
  "knowledge_base:read",
  "knowledge_base:write",
  "knowledge_base:delete",
  "knowledge_base:manage_members",
  "chat",
];

type OpsApiKeysTabProps = {
  active: boolean;
};

export function OpsApiKeysTab({ active }: OpsApiKeysTabProps) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const apiKeys = useAPIKeys();
  const knowledgeBases = useKnowledgeBases();
  const kbNames = useMemo(
    () => new Map((knowledgeBases.data ?? []).map((kb) => [kb.id, kb.name])),
    [knowledgeBases.data],
  );
  const kbOptions = useMemo(
    () => (knowledgeBases.data ?? []).map((kb) => ({ value: kb.id, label: kb.name })),
    [knowledgeBases.data],
  );
  const [keyOpen, setKeyOpen] = useState(false);
  const [keyName, setKeyName] = useState("");
  const [selectedCapabilities, setSelectedCapabilities] = useState<string[]>([]);
  const [selectedKnowledgeBaseIds, setSelectedKnowledgeBaseIds] = useState<string[]>([]);
  const [keyExpiresInDays, setKeyExpiresInDays] = useState<number | null>(null);
  const [keyRateLimit, setKeyRateLimit] = useState<number | null>(null);
  const [selectedAllowedMcpTools, setSelectedAllowedMcpTools] = useState<string[]>([]);
  const [creatingKey, setCreatingKey] = useState(false);
  const [issuedToken, setIssuedToken] = useState("");
  const apiKeysTable = useRemainingTableHeight({ active, minHeight: 240, deps: [apiKeys.data?.length] });

  async function createKey() {
    if (!keyName.trim()) return;
    setCreatingKey(true);
    try {
      const expiresAt = typeof keyExpiresInDays === "number" && keyExpiresInDays > 0
        ? new Date(Date.now() + keyExpiresInDays * 24 * 60 * 60 * 1000).toISOString()
        : undefined;
      const result = await api<{ apiKey: APIKeyView; token: string }>("/api-keys", jsonInit({
        name: keyName.trim(),
        capabilities: selectedCapabilities,
        ...(selectedKnowledgeBaseIds.length > 0 ? { knowledgeBaseIds: selectedKnowledgeBaseIds } : {}),
        ...(expiresAt ? { expiresAt } : {}),
        ...(selectedAllowedMcpTools.length > 0 ? { allowedMcpTools: selectedAllowedMcpTools } : {}),
        ...(typeof keyRateLimit === "number" && keyRateLimit > 0 ? { rateLimitPerMinute: keyRateLimit } : {}),
      }));
      setIssuedToken(result.token);
      setKeyName("");
      setSelectedCapabilities([]);
      setSelectedKnowledgeBaseIds([]);
      setKeyExpiresInDays(null);
      setSelectedAllowedMcpTools([]);
      setKeyRateLimit(null);
      setKeyOpen(false);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys }),
        queryClient.invalidateQueries({ queryKey: ["ops", "mcp"] }),
      ]);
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
          await api(`/api-keys/${encodeURIComponent(row.id)}`, { method: "DELETE" });
          message.success(t("ops.revokedDone"));
          await Promise.all([
            queryClient.invalidateQueries({ queryKey: queryKeys.apiKeys }),
            queryClient.invalidateQueries({ queryKey: ["ops", "mcp"] }),
          ]);
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("ops.revokeFailed"));
        }
      },
    });
  }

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
      title: t("ops.kbScope"),
      key: "knowledgeBaseIds",
      width: 200,
      render: (_, row) => row.knowledgeBaseIds && row.knowledgeBaseIds.length > 0 ? (
        <Space size={4} wrap>
          {row.knowledgeBaseIds.map((kbId) => (
            <Tag key={kbId} color="purple">{kbNames.get(kbId) ?? kbId}</Tag>
          ))}
        </Space>
      ) : (
        <Tag>{t("ops.allKbs")}</Tag>
      ),
    },
    {
      title: t("ops.allowedMcpTools"),
      key: "allowedMcpTools",
      width: 210,
      render: (_, row) => row.allowedMcpTools && row.allowedMcpTools.length > 0 ? (
        <Space size={4} wrap>
          {row.allowedMcpTools.map((tool) => <Tag key={tool} color="blue" className="mono-small">{tool}</Tag>)}
        </Space>
      ) : (
        <Tag>{t("ops.allMcpTools")}</Tag>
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
      title: t("ops.rateLimit"),
      key: "rateLimitPerMinute",
      width: 130,
      render: (_, row) => row.rateLimitPerMinute && row.rateLimitPerMinute > 0
        ? t("ops.rateLimitPerMinute", { count: row.rateLimitPerMinute })
        : t("ops.rateLimitUnlimited"),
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

  return (
    <>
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
              scroll={{ x: 1720, y: apiKeysTable.maxHeight }}
            />
          </div>
        )}
      </Card>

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
          <div>
            <Typography.Text strong>{t("ops.kbScopeInputLabel")}</Typography.Text>
            <Select
              style={{ width: "100%", marginTop: 6 }}
              mode="multiple"
              allowClear
              showSearch
              optionFilterProp="label"
              value={selectedKnowledgeBaseIds}
              placeholder={t("ops.kbScopeInputPlaceholder")}
              options={kbOptions}
              onChange={(values) => setSelectedKnowledgeBaseIds(values)}
            />
          </div>
          <div>
            <Typography.Text strong>{t("ops.expiresInDaysLabel")}</Typography.Text>
            <InputNumber
              style={{ width: "100%", marginTop: 6 }}
              min={0}
              max={3650}
              value={keyExpiresInDays}
              placeholder={t("ops.expiresInDaysPlaceholder")}
              onChange={(value) => setKeyExpiresInDays(typeof value === "number" ? value : null)}
            />
          </div>
          <div>
            <Typography.Text strong>{t("ops.rateLimitInputLabel")}</Typography.Text>
            <InputNumber
              style={{ width: "100%", marginTop: 6 }}
              min={0}
              max={10000}
              value={keyRateLimit}
              placeholder={t("ops.rateLimitInputPlaceholder")}
              onChange={(value) => setKeyRateLimit(typeof value === "number" ? value : null)}
            />
          </div>
          <div>
            <Typography.Text strong>{t("ops.allowedMcpToolsInputLabel")}</Typography.Text>
            <Select
              style={{ width: "100%", marginTop: 6 }}
              mode="multiple"
              allowClear
              showSearch
              value={selectedAllowedMcpTools}
              placeholder={t("ops.allowedMcpToolsInputPlaceholder")}
              options={MCP_TOOLS.map((tool) => ({ value: tool.name, label: tool.name }))}
              onChange={(values) => setSelectedAllowedMcpTools(values)}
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
    </>
  );
}
