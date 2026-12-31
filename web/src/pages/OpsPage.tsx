import { ApiOutlined, CloudSyncOutlined, FundOutlined, WarningOutlined } from "@ant-design/icons";
import { Alert, Tabs } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { Suspense, lazy, useCallback, useState } from "react";
import { useTranslation } from "react-i18next";
import { useInRouterContext, useSearchParams } from "react-router-dom";
import { queryKeys } from "../api/hooks";
import { PageHeader } from "../components/PageHeader";
import { LoadingBlock } from "../components/QueryFallback";
import { usePermissions } from "../session";

const OpsRuntimeTab = lazy(() => import("../features/ops/OpsRuntimeTab").then((m) => ({ default: m.OpsRuntimeTab })));
const OpsQualityTab = lazy(() => import("../features/ops/OpsQualityTab").then((m) => ({ default: m.OpsQualityTab })));
const OpsBudgetsTab = lazy(() => import("../features/ops/OpsBudgetsTab").then((m) => ({ default: m.OpsBudgetsTab })));
const OpsMcpTab = lazy(() => import("../features/ops/OpsMcpTab").then((m) => ({ default: m.OpsMcpTab })));
const OpsDeadLettersTab = lazy(() => import("../features/ops/OpsDeadLettersTab").then((m) => ({ default: m.OpsDeadLettersTab })));
const OpsApiKeysTab = lazy(() => import("../features/ops/OpsApiKeysTab").then((m) => ({ default: m.OpsApiKeysTab })));

const DEFAULT_OPS_TAB = "runtime";
const OPS_TAB_KEYS = new Set(["runtime", "quality", "budgets", "mcp", "deadLetters", "apiKeys"]);

function OpsPageContent({ tab, onTabChange }: { tab: string; onTabChange: (next: string) => void }) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { canAdmin } = usePermissions();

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
        onChange={onTabChange}
        items={[
          { key: "runtime", label: t("ops.metrics"), icon: <ApiOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsRuntimeTab active={canAdmin && tab === "runtime"} onRefreshAll={refreshAll} /></Suspense> },
          { key: "quality", label: t("ops.quality"), icon: <CloudSyncOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsQualityTab /></Suspense> },
          { key: "budgets", label: t("ops.modelBudgets"), icon: <FundOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsBudgetsTab active={canAdmin && tab === "budgets"} /></Suspense> },
          { key: "mcp", label: t("ops.mcpConnections"), icon: <ApiOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsMcpTab active={canAdmin && tab === "mcp"} /></Suspense> },
          { key: "deadLetters", label: t("ops.deadLetters"), icon: <WarningOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsDeadLettersTab active={canAdmin && tab === "deadLetters"} onRefreshAll={refreshAll} /></Suspense> },
          { key: "apiKeys", label: t("ops.apiKeys"), icon: <ApiOutlined />, children: <Suspense fallback={<LoadingBlock />}><OpsApiKeysTab active={canAdmin && tab === "apiKeys"} /></Suspense> },
        ]}
      />
    </div>
  );
}

function OpsPageRouted() {
  const [searchParams, setSearchParams] = useSearchParams();
  const rawTab = searchParams.get("tab") ?? "";
  const tab = OPS_TAB_KEYS.has(rawTab) ? rawTab : DEFAULT_OPS_TAB;
  const handleTabChange = useCallback((next: string) => {
    const params = new URLSearchParams(searchParams);
    if (next === DEFAULT_OPS_TAB) params.delete("tab");
    else params.set("tab", next);
    setSearchParams(params, { replace: true });
  }, [searchParams, setSearchParams]);
  return <OpsPageContent tab={tab} onTabChange={handleTabChange} />;
}

function OpsPageStandalone() {
  const [tab, setTab] = useState(DEFAULT_OPS_TAB);
  return <OpsPageContent tab={tab} onTabChange={setTab} />;
}

export function OpsPage() {
  return useInRouterContext() ? <OpsPageRouted /> : <OpsPageStandalone />;
}
