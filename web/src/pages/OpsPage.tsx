import { ApiOutlined, CloudSyncOutlined, FundOutlined, WarningOutlined } from "@ant-design/icons";
import { Alert, Tabs } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { queryKeys } from "../api/hooks";
import { PageHeader } from "../components/PageHeader";
import { OpsApiKeysTab } from "../features/ops/OpsApiKeysTab";
import { OpsBudgetsTab } from "../features/ops/OpsBudgetsTab";
import { OpsDeadLettersTab } from "../features/ops/OpsDeadLettersTab";
import { OpsMcpTab } from "../features/ops/OpsMcpTab";
import { OpsQualityTab } from "../features/ops/OpsQualityTab";
import { OpsRuntimeTab } from "../features/ops/OpsRuntimeTab";
import { usePermissions } from "../session";

export function OpsPage() {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { canAdmin } = usePermissions();
  const [tab, setTab] = useState("runtime");

  if (!canAdmin) {
    return (
      <div className="page">
        <Alert type="error" showIcon title={t("common.noPermission")} description={t("ops.noPermission")} />
      </div>
    );
  }

  async function refreshAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.metrics }),
      queryClient.invalidateQueries({ queryKey: queryKeys.deadLetters }),
    ]);
  }

  return (
    <div className="page">
      <PageHeader title={t("ops.title")} description={t("ops.description")} />
      <Tabs
        className="ops-tabs sticky-page-tabs"
        activeKey={tab}
        onChange={setTab}
        items={[
          { key: "runtime", label: t("ops.metrics"), icon: <ApiOutlined />, children: <OpsRuntimeTab active={canAdmin && tab === "runtime"} onRefreshAll={refreshAll} /> },
          { key: "quality", label: t("ops.quality"), icon: <CloudSyncOutlined />, children: <OpsQualityTab /> },
          { key: "budgets", label: t("ops.modelBudgets"), icon: <FundOutlined />, children: <OpsBudgetsTab active={canAdmin && tab === "budgets"} /> },
          { key: "mcp", label: t("ops.mcpConnections"), icon: <ApiOutlined />, children: <OpsMcpTab active={canAdmin && tab === "mcp"} /> },
          { key: "deadLetters", label: t("ops.deadLetters"), icon: <WarningOutlined />, children: <OpsDeadLettersTab active={canAdmin && tab === "deadLetters"} onRefreshAll={refreshAll} /> },
          { key: "apiKeys", label: t("ops.apiKeys"), icon: <ApiOutlined />, children: <OpsApiKeysTab active={canAdmin && tab === "apiKeys"} /> },
        ]}
      />
    </div>
  );
}
