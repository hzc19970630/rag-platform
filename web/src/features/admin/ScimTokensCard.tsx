import { CopyOutlined, KeyOutlined, PlusOutlined, ReloadOutlined, StopOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Flex, Input, Modal, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useAuthConfig, useSCIMTokens } from "../../api/hooks";
import type { SCIMTokenCreateResponse, SCIMTokenView } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { copyTextToClipboard } from "../../utils/clipboard";
import { apiKeyStatusLabel } from "../../utils/enums";
import { formatTime } from "../../utils/format";

function tokenStatus(row: SCIMTokenView): "active" | "expired" | "revoked" {
  if (row.revokedAt) return "revoked";
  if (row.expiresAt && new Date(row.expiresAt).getTime() <= Date.now()) return "expired";
  return "active";
}

export function ScimTokensCard({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const authConfig = useAuthConfig();
  const tokens = useSCIMTokens(active);

  const [createOpen, setCreateOpen] = useState(false);
  const [name, setName] = useState("");
  const [creating, setCreating] = useState(false);
  const [issuedSecret, setIssuedSecret] = useState<string | null>(null);
  const [revokingId, setRevokingId] = useState<string | null>(null);

  const scimBaseUrl = useMemo(() => {
    if (typeof window === "undefined") return "/api/v1/scim/v2";
    return `${window.location.origin}/api/v1/scim/v2`;
  }, []);

  async function copyValue(value: string) {
    const ok = await copyTextToClipboard(value);
    if (ok) {
      message.success(t("admin.scim.copied"));
    } else {
      message.warning(t("admin.scim.copyFailed"));
    }
  }

  async function createToken() {
    const trimmed = name.trim();
    if (!trimmed) return;
    setCreating(true);
    try {
      const response = await api<SCIMTokenCreateResponse>("/scim/tokens", jsonInit({ name: trimmed }));
      setIssuedSecret(response.token);
      setName("");
      setCreateOpen(false);
      await queryClient.invalidateQueries({ queryKey: queryKeys.scimTokens });
    } catch (err) {
      message.error(err instanceof Error ? err.message : t("common.requestFailed"));
    } finally {
      setCreating(false);
    }
  }

  function confirmRevoke(row: SCIMTokenView) {
    modal.confirm({
      title: t("admin.scim.revokeTitle", { name: row.name }),
      content: t("admin.scim.revokeConfirm"),
      okText: t("admin.scim.revoke"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        setRevokingId(row.id);
        try {
          await api(`/scim/tokens/${encodeURIComponent(row.id)}`, { method: "DELETE" });
          message.success(t("admin.scim.revoked"));
          await queryClient.invalidateQueries({ queryKey: queryKeys.scimTokens });
        } catch (err) {
          message.error(err instanceof Error ? err.message : t("common.requestFailed"));
        } finally {
          setRevokingId(null);
        }
      },
    });
  }

  const columns: TableColumnsType<SCIMTokenView> = [
    { title: t("admin.scim.colName"), dataIndex: "name", key: "name" },
    {
      title: t("admin.scim.colPrefix"),
      dataIndex: "tokenPrefix",
      key: "tokenPrefix",
      render: (value: string) => <span className="mono-small">{value}</span>,
    },
    {
      title: t("admin.scim.colStatus"),
      key: "status",
      render: (_: unknown, row: SCIMTokenView) => {
        const status = tokenStatus(row);
        const color = status === "active" ? "green" : status === "expired" ? "orange" : "default";
        return <Tag color={color}>{apiKeyStatusLabel(t, status)}</Tag>;
      },
    },
    {
      title: t("admin.scim.colLastUsed"),
      dataIndex: "lastUsedAt",
      key: "lastUsedAt",
      render: (value?: string) => (value ? formatTime(value) : t("admin.scim.neverUsed")),
    },
    {
      title: t("admin.scim.colCreated"),
      dataIndex: "createdAt",
      key: "createdAt",
      render: (value: string) => formatTime(value),
    },
    {
      title: t("admin.scim.colActions"),
      key: "actions",
      width: 110,
      render: (_: unknown, row: SCIMTokenView) => (
        <Button
          size="small"
          danger
          icon={<StopOutlined />}
          disabled={tokenStatus(row) !== "active"}
          loading={revokingId === row.id}
          onClick={() => confirmRevoke(row)}
        >
          {t("admin.scim.revoke")}
        </Button>
      ),
    },
  ];

  const scimEnabled = authConfig.data?.scimEnabled === true;

  return (
    <Card
      title={(
        <Space size={8} wrap>
          <KeyOutlined />
          <span>{t("admin.scim.title")}</span>
          {authConfig.data && (
            <Tag color={scimEnabled ? "green" : "default"}>
              {scimEnabled ? t("admin.scim.enabledTag") : t("admin.scim.disabledTag")}
            </Tag>
          )}
        </Space>
      )}
      extra={(
        <Space wrap>
          <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void tokens.refetch()}>
            {t("common.refresh")}
          </Button>
          <Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>
            {t("admin.scim.issue")}
          </Button>
        </Space>
      )}
    >
      <Flex vertical gap={12}>
        <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
          {t("admin.scim.description")}
        </Typography.Paragraph>
        {authConfig.data && !scimEnabled && (
          <Alert type="warning" showIcon title={t("admin.scim.disabledHint")} />
        )}
        <Flex align="center" gap={8} wrap="wrap">
          <Typography.Text type="secondary">{t("admin.scim.endpointLabel")}:</Typography.Text>
          <Typography.Text code>{scimBaseUrl}</Typography.Text>
          <Button size="small" icon={<CopyOutlined />} onClick={() => void copyValue(scimBaseUrl)}>
            {t("admin.scim.copyEndpoint")}
          </Button>
        </Flex>
        {issuedSecret && (
          <Alert
            type="success"
            showIcon
            closable
            onClose={() => setIssuedSecret(null)}
            title={t("admin.scim.issuedTitle")}
            description={(
              <Flex vertical gap={8}>
                <Typography.Text>{t("admin.scim.issuedHint")}</Typography.Text>
                <Flex align="center" gap={8} wrap="wrap">
                  <Typography.Text code>{issuedSecret}</Typography.Text>
                  <Button size="small" type="primary" icon={<CopyOutlined />} onClick={() => void copyValue(issuedSecret)}>
                    {t("admin.scim.copyToken")}
                  </Button>
                </Flex>
              </Flex>
            )}
          />
        )}
        {tokens.isLoading && <LoadingBlock />}
        {tokens.error && <QueryFallback error={tokens.error} retry={() => void tokens.refetch()} />}
        {tokens.data && tokens.data.length === 0 && <Alert type="info" showIcon title={t("admin.scim.empty")} />}
        {tokens.data && tokens.data.length > 0 && (
          <Table<SCIMTokenView>
            size="middle"
            rowKey="id"
            columns={columns}
            dataSource={tokens.data}
            pagination={false}
            scroll={{ x: 760 }}
          />
        )}
      </Flex>

      <Modal
        open={createOpen}
        title={t("admin.scim.issueTitle")}
        okText={t("admin.scim.issue")}
        cancelText={t("common.cancel")}
        confirmLoading={creating}
        onCancel={() => setCreateOpen(false)}
        onOk={() => void createToken()}
        okButtonProps={{ disabled: !name.trim() }}
      >
        <label className="field-label">
          {t("admin.scim.nameLabel")}
          <Input
            value={name}
            maxLength={255}
            onChange={(event) => setName(event.target.value)}
            placeholder={t("admin.scim.namePlaceholder")}
          />
        </label>
      </Modal>
    </Card>
  );
}
