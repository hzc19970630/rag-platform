import { ReloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Descriptions, InputNumber, Space, Statistic, Tag, Typography } from "antd";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useTenantOverview, useTenantQuota } from "../../api/hooks";
import type { TenantQuota, TenantQuotaUpdateRequest } from "../../api/types";
import { useApiMutation } from "../../api/useApiMutation";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { roleLabel } from "../../utils/enums";
import { formatSize, formatTime } from "../../utils/format";

const megabyte = 1024 * 1024;

export type QuotaDraft = {
  maxDocuments: number | null;
  maxStorageMb: number | null;
  chatRequestsPerDay: number | null;
};

export function quotaDraftFrom(quota: TenantQuota): QuotaDraft {
  return {
    maxDocuments: quota.maxDocuments.source === "tenant" ? quota.maxDocuments.value : null,
    maxStorageMb: quota.maxStorageBytes.source === "tenant" ? Math.round(quota.maxStorageBytes.value / megabyte) : null,
    chatRequestsPerDay: quota.chatRequestsPerDay.source === "tenant" ? quota.chatRequestsPerDay.value : null,
  };
}

export function quotaPatchFrom(draft: QuotaDraft): TenantQuotaUpdateRequest {
  const patch: TenantQuotaUpdateRequest = {};
  if (draft.maxDocuments !== null) patch.maxDocuments = draft.maxDocuments;
  if (draft.maxStorageMb !== null) patch.maxStorageBytes = draft.maxStorageMb * megabyte;
  if (draft.chatRequestsPerDay !== null) patch.chatRequestsPerDay = draft.chatRequestsPerDay;
  return patch;
}

function formatQuotaValue(value: number, unlimited: string, formatter: (value: number) => string): string {
  return value <= 0 ? unlimited : formatter(value);
}

const quotaInvalidateKeys = [
  queryKeys.tenantOverview,
  queryKeys.tenantQuota,
  queryKeys.tenantMembers,
  ["audit"],
] as const;

export function TenantOverviewQuotaTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { modal } = App.useApp();
  const overview = useTenantOverview(active);
  const quota = useTenantQuota(active);
  const [draft, setDraft] = useState<QuotaDraft>({ maxDocuments: null, maxStorageMb: null, chatRequestsPerDay: null });
  const quotaDirtyRef = useRef(false);

  useEffect(() => {
    if (quota.data && !quotaDirtyRef.current) {
      setDraft(quotaDraftFrom(quota.data));
    }
  }, [quota.data]);

  const saveQuotaMutation = useApiMutation<TenantQuota, QuotaDraft>({
    mutationFn: (currentDraft) => api<TenantQuota>("/tenant/quota", jsonInit(quotaPatchFrom(currentDraft), "PATCH")),
    invalidateKeys: quotaInvalidateKeys,
    successMessage: t("admin.quota.saved"),
    errorMessage: t("admin.quota.saveFailed"),
    onSuccess: (saved) => {
      quotaDirtyRef.current = false;
      if (saved) setDraft(quotaDraftFrom(saved));
    },
  });

  const resetQuotaMutation = useApiMutation<TenantQuota, void>({
    mutationFn: () => api<TenantQuota>("/tenant/quota", jsonInit({}, "PATCH")),
    invalidateKeys: quotaInvalidateKeys,
    successMessage: t("admin.quota.resetDone"),
    errorMessage: t("admin.quota.resetFailed"),
    onSuccess: (reset) => {
      quotaDirtyRef.current = false;
      if (reset) setDraft(quotaDraftFrom(reset));
    },
  });

  async function refreshQuota() {
    quotaDirtyRef.current = false;
    const result = await quota.refetch();
    if (result.data && !quotaDirtyRef.current) {
      setDraft(quotaDraftFrom(result.data));
    }
  }

  function resetQuota() {
    modal.confirm({
      title: t("admin.quota.resetTitle"),
      content: t("admin.quota.resetConfirm"),
      okText: t("admin.quota.reset"),
      cancelText: t("common.cancel"),
      okButtonProps: { danger: true },
      onOk: () => resetQuotaMutation.mutateAsync().then(() => undefined).catch(() => undefined),
    });
  }

  const quotaFields = quota.data
    ? [
        {
          key: "maxDocuments",
          label: t("admin.quota.maxDocuments"),
          unit: t("admin.quota.unitDocuments"),
          field: quota.data.maxDocuments,
          input: (
            <InputNumber
              min={0}
              precision={0}
              controls={false}
              value={draft.maxDocuments}
              placeholder={t("admin.quota.inheritPlaceholder")}
              onChange={(value) => {
                quotaDirtyRef.current = true;
                setDraft((current) => ({ ...current, maxDocuments: typeof value === "number" ? value : null }));
              }}
            />
          ),
          effective: formatQuotaValue(quota.data.maxDocuments.value, t("admin.quota.unlimited"), String),
          defaultValue: formatQuotaValue(quota.data.maxDocuments.default, t("admin.quota.unlimited"), String),
        },
        {
          key: "maxStorageBytes",
          label: t("admin.quota.maxStorage"),
          unit: t("admin.quota.unitStorage"),
          field: quota.data.maxStorageBytes,
          input: (
            <InputNumber
              min={0}
              precision={0}
              controls={false}
              value={draft.maxStorageMb}
              placeholder={t("admin.quota.inheritPlaceholder")}
              onChange={(value) => {
                quotaDirtyRef.current = true;
                setDraft((current) => ({ ...current, maxStorageMb: typeof value === "number" ? value : null }));
              }}
            />
          ),
          effective: formatQuotaValue(quota.data.maxStorageBytes.value, t("admin.quota.unlimited"), formatSize),
          defaultValue: formatQuotaValue(quota.data.maxStorageBytes.default, t("admin.quota.unlimited"), formatSize),
        },
        {
          key: "chatRequestsPerDay",
          label: t("admin.quota.chatRequestsPerDay"),
          unit: t("admin.quota.unitRequests"),
          field: quota.data.chatRequestsPerDay,
          input: (
            <InputNumber
              min={0}
              precision={0}
              controls={false}
              value={draft.chatRequestsPerDay}
              placeholder={t("admin.quota.inheritPlaceholder")}
              onChange={(value) => {
                quotaDirtyRef.current = true;
                setDraft((current) => ({ ...current, chatRequestsPerDay: typeof value === "number" ? value : null }));
              }}
            />
          ),
          effective: formatQuotaValue(quota.data.chatRequestsPerDay.value, t("admin.quota.unlimited"), String),
          defaultValue: formatQuotaValue(quota.data.chatRequestsPerDay.default, t("admin.quota.unlimited"), String),
        },
      ]
    : [];

  return (
    <div className="admin-stack">
      {overview.isLoading && <LoadingBlock />}
      {overview.error && <QueryFallback error={overview.error} retry={() => void overview.refetch()} />}
      {overview.data && (
        <>
          <div className="admin-stats">
            <Card size="small" className="admin-stat"><Statistic title={t("admin.overview.knowledgeBases")} value={overview.data.knowledgeBases} /></Card>
            <Card size="small" className="admin-stat"><Statistic title={t("admin.overview.documents")} value={overview.data.documents} /></Card>
            <Card size="small" className="admin-stat"><Statistic title={t("admin.overview.storage")} value={formatSize(overview.data.storageBytes)} /></Card>
            <Card size="small" className="admin-stat"><Statistic title={t("admin.overview.chatToday")} value={overview.data.chatQuestionsToday} /></Card>
            <Card size="small" className="admin-stat"><Statistic title={t("admin.overview.members")} value={overview.data.members.total} /></Card>
          </div>
          <Card size="small" title={t("admin.overview.title")}>
            <Descriptions size="small" column={{ xs: 1, md: 2 }} bordered className="admin-overview-descriptions">
              <Descriptions.Item label={t("admin.overview.name")}>{overview.data.name || "-"}</Descriptions.Item>
              <Descriptions.Item label={t("admin.overview.id")}><span className="mono-small">{overview.data.id}</span></Descriptions.Item>
              <Descriptions.Item label={t("admin.overview.createdAt")}>{formatTime(overview.data.createdAt)}</Descriptions.Item>
              <Descriptions.Item label={t("admin.overview.members")}>
                <Space size={4} wrap>
                  <Tag>{roleLabel(t, "owner")} {overview.data.members.owners}</Tag>
                  <Tag>{roleLabel(t, "admin")} {overview.data.members.admins}</Tag>
                  <Tag>{roleLabel(t, "member")} {overview.data.members.members}</Tag>
                  <Tag>{roleLabel(t, "viewer")} {overview.data.members.viewers}</Tag>
                </Space>
              </Descriptions.Item>
            </Descriptions>
          </Card>
        </>
      )}

      <Card
        title={t("admin.quota.title")}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void refreshQuota()}>{t("common.refresh")}</Button>
            <Button size="small" shape="round" danger onClick={resetQuota}>{t("admin.quota.reset")}</Button>
            <Button size="small" shape="round" type="primary" loading={saveQuotaMutation.isPending} onClick={() => saveQuotaMutation.mutate(draft)}>{t("common.save")}</Button>
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.quota.description")}</Typography.Paragraph>
        {quota.isLoading && <LoadingBlock />}
        {quota.error && <QueryFallback error={quota.error} retry={() => void quota.refetch()} />}
        {quota.data && (
          <div className="admin-quota-grid">
            {quotaFields.map((item) => (
              <div className="admin-quota-field" key={item.key}>
                <div className="admin-quota-meta">
                  <Typography.Text strong>{item.label}</Typography.Text>
                  <Tag color={item.field.source === "tenant" ? "blue" : "default"}>
                    {item.field.source === "tenant" ? t("admin.quota.overridden") : t("admin.quota.inherited")}
                  </Tag>
                </div>
                {item.input}
                <Typography.Text type="secondary" className="settings-help">
                  {t("admin.quota.unitLabel", { unit: item.unit })} · {t("admin.quota.effective", { value: item.effective })} · {t("admin.quota.default", { value: item.defaultValue })}
                </Typography.Text>
              </div>
            ))}
          </div>
        )}
        <Alert className="settings-alert admin-quota-hint" type="info" showIcon title={t("admin.quota.hint")} />
      </Card>
    </div>
  );
}
