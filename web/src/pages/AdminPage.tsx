import {
  ApartmentOutlined,
  CloudServerOutlined,
  DashboardOutlined,
  FileSearchOutlined,
  LockOutlined,
  SafetyCertificateOutlined,
  SafetyOutlined,
  SettingOutlined,
  TeamOutlined,
} from "@ant-design/icons";
import { Alert, Grid, Tabs } from "antd";
import { Suspense, lazy, useCallback, useState } from "react";
import { useTranslation } from "react-i18next";
import { useInRouterContext, useSearchParams } from "react-router-dom";
import { PageHeader } from "../components/PageHeader";
import { LoadingBlock } from "../components/QueryFallback";
import { TenantOverviewQuotaTab } from "../features/admin/TenantOverviewQuotaTab";
import { usePermissions } from "../session";

const AccessReviewsTab = lazy(() => import("../features/admin/AccessReviewsTab").then((m) => ({ default: m.AccessReviewsTab })));
const ComplianceHardeningTab = lazy(() => import("../features/admin/ComplianceHardeningTab").then((m) => ({ default: m.ComplianceHardeningTab })));
const DepartmentsTab = lazy(() => import("../features/admin/DepartmentsTab").then((m) => ({ default: m.DepartmentsTab })));
const LegalHoldsTab = lazy(() => import("../features/admin/LegalHoldsTab").then((m) => ({ default: m.LegalHoldsTab })));
const TenantAuditTab = lazy(() => import("../features/admin/TenantAuditTab").then((m) => ({ default: m.TenantAuditTab })));
const TenantMembersTab = lazy(() => import("../features/admin/TenantMembersTab").then((m) => ({ default: m.TenantMembersTab })));
const ModelProvidersTab = lazy(() => import("../features/models/ModelProvidersTab").then((m) => ({ default: m.ModelProvidersTab })));
const PresetTab = lazy(() => import("../features/settings/PresetTab").then((m) => ({ default: m.PresetTab })));
const TenantConfigurationTab = lazy(() => import("../features/settings/TenantConfigurationTab").then((m) => ({ default: m.TenantConfigurationTab })));

const DEFAULT_ADMIN_TAB = "overview";
const ADMIN_TAB_KEYS = new Set([
  "overview",
  "members",
  "departments",
  "access-reviews",
  "legal-holds",
  "compliance",
  "audit",
  "models",
  "configuration",
  "presets",
]);

export {
  quotaDraftFrom,
  quotaPatchFrom,
  type QuotaDraft,
} from "../features/admin/TenantOverviewQuotaTab";

function AdminPageContent({ tab, onTabChange }: { tab: string; onTabChange: (next: string) => void }) {
  const { t } = useTranslation();
  const { canAdmin } = usePermissions();
  const screens = Grid.useBreakpoint();

  if (!canAdmin) {
    return (
      <div className="page">
        <Alert type="error" showIcon title={t("common.noPermission")} description={t("admin.noPermission")} />
      </div>
    );
  }

  return (
    <div className="page">
      <PageHeader title={t("admin.title")} description={t("admin.description")} />
      <Tabs
        className="admin-tabs sticky-page-tabs"
        activeKey={tab}
        onChange={onTabChange}
        tabBarGutter={screens.xl ? 12 : 4}
        items={[
          { key: "overview", label: t("admin.tabs.overview"), icon: <DashboardOutlined />, children: <TenantOverviewQuotaTab active={canAdmin && tab === "overview"} /> },
          { key: "members", label: t("admin.tabs.members"), icon: <TeamOutlined />, children: <Suspense fallback={<LoadingBlock />}><TenantMembersTab active={canAdmin && tab === "members"} /></Suspense> },
          { key: "departments", label: t("admin.tabs.departments"), icon: <ApartmentOutlined />, children: <Suspense fallback={<LoadingBlock />}><DepartmentsTab active={canAdmin && tab === "departments"} /></Suspense> },
          { key: "access-reviews", label: t("admin.tabs.accessReviews"), icon: <SafetyCertificateOutlined />, children: <Suspense fallback={<LoadingBlock />}><AccessReviewsTab active={canAdmin && tab === "access-reviews"} /></Suspense> },
          { key: "legal-holds", label: t("admin.tabs.legalHolds"), icon: <LockOutlined />, children: <Suspense fallback={<LoadingBlock />}><LegalHoldsTab active={canAdmin && tab === "legal-holds"} /></Suspense> },
          { key: "compliance", label: t("admin.tabs.compliance"), icon: <SafetyOutlined />, children: <Suspense fallback={<LoadingBlock />}><ComplianceHardeningTab active={canAdmin && tab === "compliance"} /></Suspense> },
          { key: "audit", label: t("admin.tabs.audit"), icon: <FileSearchOutlined />, children: <Suspense fallback={<LoadingBlock />}><TenantAuditTab active={canAdmin && tab === "audit"} /></Suspense> },
          { key: "models", label: t("admin.tabs.models"), icon: <CloudServerOutlined />, children: <Suspense fallback={<LoadingBlock />}><ModelProvidersTab active={tab === "models"} /></Suspense> },
          { key: "configuration", label: t("admin.tabs.configuration"), icon: <SettingOutlined />, children: <Suspense fallback={<LoadingBlock />}><TenantConfigurationTab /></Suspense> },
          { key: "presets", label: t("admin.tabs.presets"), icon: <CloudServerOutlined />, children: <Suspense fallback={<LoadingBlock />}><PresetTab active={tab === "presets"} /></Suspense> },
        ]}
      />
    </div>
  );
}

function AdminPageRouted() {
  const [searchParams, setSearchParams] = useSearchParams();
  const rawTab = searchParams.get("tab") ?? "";
  const tab = ADMIN_TAB_KEYS.has(rawTab) ? rawTab : DEFAULT_ADMIN_TAB;
  const handleTabChange = useCallback((next: string) => {
    const params = new URLSearchParams(searchParams);
    if (next === DEFAULT_ADMIN_TAB) params.delete("tab");
    else params.set("tab", next);
    setSearchParams(params, { replace: true });
  }, [searchParams, setSearchParams]);
  return <AdminPageContent tab={tab} onTabChange={handleTabChange} />;
}

function AdminPageStandalone() {
  const [tab, setTab] = useState(DEFAULT_ADMIN_TAB);
  return <AdminPageContent tab={tab} onTabChange={setTab} />;
}

export function AdminPage() {
  return useInRouterContext() ? <AdminPageRouted /> : <AdminPageStandalone />;
}
