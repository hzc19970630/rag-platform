import { PlusOutlined } from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Checkbox,
  Flex,
  Input,
  Modal,
  Select,
  Space,
  Switch,
  Typography,
} from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys } from "../../api/hooks";
import type { APIKeyCreateRequest, APIKeyCreateResponse, KnowledgeBase, MeResponse } from "../../api/types";
import { useApiMutation } from "../../api/useApiMutation";
import { QueryFallback } from "../../components/QueryFallback";
import { MCP_TOOLS } from "../../utils/enums";

export const mcpCapabilities = ["knowledge_base:read", "chat"] as const;

export const mcpExpiryOptions = [7, 30, 90, 0] as const;

export const mcpRateLimitOptions = [60, 120, 300, 0] as const;

export const mcpReadOnlySearchPreset = ["search", "list_documents", "get_citation"] as const;
export const mcpFederatedSearchPreset = ["search_federated", "list_knowledge_bases", "get_citation"] as const;

export type McpKeyWriteOptions = {
  writeEnabled?: boolean;
  manageFolderAcl?: boolean;
};

export type IssuedKey = {
  token: string;
  name: string;
  knowledgeBaseIds: string[];
  knowledgeBaseNames: string[];
  allowedMcpTools: string[];
  writeEnabled?: boolean;
  expiresAt?: string;
  days: number;
};

export function mcpExpiry(days: number, now = new Date()): string | undefined {
  if (days <= 0) return undefined;
  return new Date(now.getTime() + days * 24 * 60 * 60 * 1000).toISOString();
}

export function mcpDefaultKeyName(knowledgeBases: { name: string }[]): string {
  if (knowledgeBases.length === 0) return "";
  if (knowledgeBases.length === 1) return `mcp-${knowledgeBases[0].name}`;
  return `mcp-${knowledgeBases.length}-knowledge-bases`;
}

export function mcpKeyRequest(
  name: string,
  knowledgeBaseIds: string[],
  expiresAt?: string,
  rateLimitPerMinute?: number,
  allowedMcpTools?: string[],
  writeOptions?: McpKeyWriteOptions,
): APIKeyCreateRequest {
  const cleanedTools = (allowedMcpTools ?? []).map((item) => item.trim()).filter(Boolean);
  const capabilities: string[] = [...mcpCapabilities];
  if (writeOptions?.writeEnabled) {
    capabilities.push("knowledge_base:write", "mcp:write");
    if (writeOptions.manageFolderAcl) {
      capabilities.push("knowledge_base:manage_members");
    }
  }
  return {
    name,
    capabilities,
    knowledgeBaseIds,
    ...(expiresAt ? { expiresAt } : {}),
    ...(typeof rateLimitPerMinute === "number" && rateLimitPerMinute > 0 ? { rateLimitPerMinute } : {}),
    ...(cleanedTools.length > 0 ? { allowedMcpTools: cleanedTools } : {}),
  };
}

type CreateKeyVariables = {
  payload: APIKeyCreateRequest;
  name: string;
  knowledgeBaseIds: string[];
  knowledgeBaseNames: string[];
  allowedMcpTools: string[];
  writeEnabled: boolean;
  expiresAt?: string;
  days: number;
};

export type McpKeysCardProps = {
  knowledgeBases?: KnowledgeBase[];
  knowledgeBasesLoading: boolean;
  knowledgeBasesError: unknown;
  onRetryKnowledgeBases: () => void;
  knowledgeBaseIds: string[];
  onKnowledgeBaseIdsChange: (ids: string[]) => void;
  serverMcp?: MeResponse["mcp"];
  issued?: IssuedKey;
  onKeyIssued: (issued: IssuedKey) => void;
  onTokenSaved: () => void;
};

export function McpKeysCard({
  knowledgeBases,
  knowledgeBasesLoading,
  knowledgeBasesError,
  onRetryKnowledgeBases,
  knowledgeBaseIds,
  onKnowledgeBaseIdsChange,
  serverMcp,
  issued,
  onKeyIssued,
  onTokenSaved,
}: McpKeysCardProps) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const [keyName, setKeyName] = useState("");
  const [expiryDays, setExpiryDays] = useState(30);
  const [rateLimitPerMinute, setRateLimitPerMinute] = useState<number>(60);
  const [enableWriteTools, setEnableWriteTools] = useState(false);
  const [enableFolderAclWrite, setEnableFolderAclWrite] = useState(false);
  const [allowedMcpTools, setAllowedMcpTools] = useState<string[]>([]);
  const [tokenOpen, setTokenOpen] = useState(false);

  const createKeyMutation = useApiMutation<APIKeyCreateResponse, CreateKeyVariables>({
    mutationFn: ({ payload }) => api<APIKeyCreateResponse>("/api-keys", jsonInit(payload)),
    invalidateKeys: [queryKeys.apiKeys],
    errorMessage: t("mcp.createKeyFailed"),
    onSuccess: (result, vars) => {
      onKeyIssued({
        token: result.token,
        name: vars.name,
        knowledgeBaseIds: vars.knowledgeBaseIds,
        knowledgeBaseNames: vars.knowledgeBaseNames,
        allowedMcpTools: vars.allowedMcpTools,
        writeEnabled: vars.writeEnabled,
        expiresAt: vars.expiresAt,
        days: vars.days,
      });
      setTokenOpen(true);
    },
  });

  const kbList = knowledgeBases ?? [];
  const selectedKnowledgeBases = kbList.filter((kb) => knowledgeBaseIds.includes(kb.id));
  const effectiveName = keyName.trim() || mcpDefaultKeyName(selectedKnowledgeBases);
  const scopeNames = selectedKnowledgeBases.map((kb) => kb.name);
  const scopeLabel = scopeNames.join(", ");
  const knowledgeBaseOptions = kbList.map((kb) => ({ value: kb.id, label: kb.name }));

  function submitCreateKey(): Promise<void> {
    if (createKeyMutation.isPending) return Promise.resolve();
    const expiresAt = mcpExpiry(expiryDays);
    const payload = mcpKeyRequest(
      effectiveName,
      knowledgeBaseIds,
      expiresAt,
      rateLimitPerMinute,
      allowedMcpTools,
      enableWriteTools ? { writeEnabled: true, manageFolderAcl: enableFolderAclWrite } : undefined,
    );
    return createKeyMutation
      .mutateAsync({
        payload,
        name: effectiveName,
        knowledgeBaseIds: [...knowledgeBaseIds],
        knowledgeBaseNames: scopeNames,
        allowedMcpTools: [...allowedMcpTools],
        writeEnabled: enableWriteTools,
        expiresAt,
        days: expiryDays,
      })
      .then(() => undefined)
      .catch(() => undefined);
  }

  function requestCreate() {
    if (knowledgeBaseIds.length === 0) {
      message.warning(t("mcp.selectKnowledgeBaseFirst"));
      return;
    }
    if (enableWriteTools) {
      modal.confirm({
        title: t("mcp.writeConfirmTitle"),
        content: t("mcp.writeConfirmBody", { count: knowledgeBaseIds.length, scope: scopeLabel }),
        okText: t("mcp.createKey"),
        cancelText: t("common.cancel"),
        onOk: () => submitCreateKey(),
      });
      return;
    }
    if (knowledgeBaseIds.length === 1) {
      void submitCreateKey();
      return;
    }
    modal.confirm({
      title: t("mcp.multiConfirmTitle"),
      content: t("mcp.multiConfirmBody", { count: knowledgeBaseIds.length, scope: scopeLabel }),
      okText: t("mcp.createKey"),
      cancelText: t("common.cancel"),
      onOk: () => submitCreateKey(),
    });
  }

  function closeTokenModal() {
    setTokenOpen(false);
    onTokenSaved();
  }

  return (
    <>
      <Flex vertical gap={16} className="mcp-setup-panel">
        <div className="mcp-key-grid">
          <div className="mcp-field-full">
            <Typography.Text strong className="mcp-field-label">{t("mcp.knowledgeBases")}</Typography.Text>
            <Select
              className="mcp-field"
              mode="multiple"
              showSearch
              optionFilterProp="label"
              loading={knowledgeBasesLoading}
              value={knowledgeBaseIds}
              placeholder={t("mcp.knowledgeBasePlaceholder")}
              options={knowledgeBaseOptions}
              onChange={(values) => onKnowledgeBaseIdsChange(values)}
            />
          </div>
          <div className="mcp-field-full">
            <Typography.Text strong className="mcp-field-label">{t("mcp.keyName")}</Typography.Text>
            <Input
              className="mcp-field"
              value={keyName}
              placeholder={mcpDefaultKeyName(selectedKnowledgeBases) || t("mcp.keyNamePlaceholder")}
              onChange={(event) => setKeyName(event.target.value)}
            />
          </div>
          <div>
            <Typography.Text strong className="mcp-field-label">{t("mcp.expiry")}</Typography.Text>
            <Select
              className="mcp-field"
              value={expiryDays}
              onChange={setExpiryDays}
              options={mcpExpiryOptions.map((days) => ({
                value: days,
                label: days === 0 ? t("mcp.expiryNever") : t("mcp.expiryDays", { days }),
              }))}
            />
          </div>
          <div>
            <Typography.Text strong className="mcp-field-label">{t("mcp.rateLimit")}</Typography.Text>
            <Select
              className="mcp-field"
              value={rateLimitPerMinute}
              onChange={setRateLimitPerMinute}
              options={mcpRateLimitOptions.map((limit) => ({
                value: limit,
                label: limit === 0 ? t("mcp.rateLimitUnlimited") : t("mcp.rateLimitOption", { limit }),
              }))}
            />
          </div>
          <div className="mcp-field-full">
            <Flex justify="space-between" align="center" gap={8} wrap>
              <Typography.Text strong className="mcp-field-label">{t("mcp.allowedTools")}</Typography.Text>
              <Space size="small" wrap>
                <Button
                  size="small"
                  type="link"
                  style={{ paddingInline: 0 }}
                  onClick={() => setAllowedMcpTools([...mcpReadOnlySearchPreset])}
                >
                  {t("mcp.allowedToolsPresetSearchOnly")}
                </Button>
                <Button
                  size="small"
                  type="link"
                  style={{ paddingInline: 0 }}
                  onClick={() => setAllowedMcpTools([...mcpFederatedSearchPreset])}
                >
                  {t("mcp.allowedToolsPresetFederated")}
                </Button>
              </Space>
            </Flex>
            <Select
              className="mcp-field"
              mode="multiple"
              allowClear
              showSearch
              optionFilterProp="label"
              value={allowedMcpTools}
              placeholder={t("mcp.allowedToolsPlaceholder")}
              options={MCP_TOOLS
                .filter((tool) => {
                  if (tool.access !== "write") return true;
                  if (!enableWriteTools) return false;
                  return tool.name !== "set_folder_acl" || enableFolderAclWrite;
                })
                .map((tool) => ({
                  value: tool.name,
                  label: `${tool.name} (${t(`mcp.access.${tool.access}`)})`,
                }))}
              onChange={(values) => setAllowedMcpTools(values)}
            />
          </div>
          <div className="mcp-field-full">
            <Flex vertical gap={8}>
              <Flex align="center" gap={10} wrap>
                <Switch
                  checked={enableWriteTools}
                  onChange={(checked) => {
                    setEnableWriteTools(checked);
                    if (!checked) {
                      setEnableFolderAclWrite(false);
                      setAllowedMcpTools((prev) => prev.filter((name) => {
                        const spec = MCP_TOOLS.find((item) => item.name === name);
                        return spec?.access !== "write";
                      }));
                    }
                  }}
                />
                <Typography.Text strong>{t("mcp.writeOptInLabel")}</Typography.Text>
              </Flex>
              <Typography.Text type="secondary">{t("mcp.writeOptInHint")}</Typography.Text>
              {enableWriteTools && (
                <Checkbox
                  checked={enableFolderAclWrite}
                  onChange={(event) => {
                    const checked = event.target.checked;
                    setEnableFolderAclWrite(checked);
                    if (!checked) {
                      setAllowedMcpTools((prev) => prev.filter((name) => name !== "set_folder_acl"));
                    }
                  }}
                >
                  {t("mcp.writeAclOptInLabel")}
                </Checkbox>
              )}
              {enableWriteTools && serverMcp && !serverMcp.writeToolsEnabled && (
                <Alert type="warning" showIcon title={t("mcp.writeServerDisabledWarning")} />
              )}
            </Flex>
          </div>
        </div>
        {Boolean(knowledgeBasesError) && <QueryFallback error={knowledgeBasesError} retry={onRetryKnowledgeBases} />}
        {knowledgeBases && knowledgeBases.length === 0 && (
          <Alert type="warning" showIcon title={t("mcp.noKnowledgeBases")} />
        )}
        <div className="mcp-key-actions">
          <Button
            type="primary"
            icon={<PlusOutlined />}
            loading={createKeyMutation.isPending}
            disabled={knowledgeBaseIds.length === 0}
            onClick={requestCreate}
          >
            {t("mcp.createKey")}
          </Button>
        </div>
        <Alert
          type="info"
          showIcon
          title={t("mcp.scopeNote")}
          description={(
            <Flex vertical gap={4}>
              <span>
                {rateLimitPerMinute > 0
                  ? t("mcp.rateLimitNote", { limit: rateLimitPerMinute })
                  : t("mcp.rateLimitUnlimitedNote")}
              </span>
              <span>
                {allowedMcpTools.length > 0
                  ? t("mcp.allowedToolsScopedNote", { count: allowedMcpTools.length, tools: allowedMcpTools.join(", ") })
                  : t("mcp.allowedToolsAllNote")}
              </span>
            </Flex>
          )}
        />
      </Flex>

      <Modal
        open={tokenOpen}
        title={t("mcp.tokenTitle")}
        onCancel={closeTokenModal}
        onOk={closeTokenModal}
        okText={t("mcp.savedToken")}
        cancelButtonProps={{ style: { display: "none" } }}
      >
        <Alert type="warning" showIcon title={t("mcp.tokenOnce")} className="settings-alert" />
        <Typography.Paragraph className="token-box" copyable={{ text: issued?.token ?? "" }}>
          <code>{issued?.token}</code>
        </Typography.Paragraph>
        <Typography.Text type="secondary">
          {t("mcp.tokenScope", { scope: issued?.knowledgeBaseNames.join(", ") ?? "" })}
          {issued?.allowedMcpTools.length ? ` ${t("mcp.tokenToolsScope", { tools: issued.allowedMcpTools.join(", ") })}` : ""}
        </Typography.Text>
      </Modal>
    </>
  );
}
