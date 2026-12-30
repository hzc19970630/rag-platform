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
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { PageHeader } from "../components/PageHeader";
import { AccessReviewsTab } from "../features/admin/AccessReviewsTab";
import { ComplianceHardeningTab } from "../features/admin/ComplianceHardeningTab";
import { DepartmentsTab } from "../features/admin/DepartmentsTab";
import { LegalHoldsTab } from "../features/admin/LegalHoldsTab";
import { TenantAuditTab } from "../features/admin/TenantAuditTab";
import { TenantMembersTab } from "../features/admin/TenantMembersTab";
import { TenantOverviewQuotaTab } from "../features/admin/TenantOverviewQuotaTab";
import { ModelProvidersTab } from "../features/models/ModelProvidersTab";
import { PresetTab } from "../features/settings/PresetTab";
import { TenantConfigurationTab } from "../features/settings/TenantConfigurationTab";
import { usePermissions } from "../session";

export {
  quotaDraftFrom,
  quotaPatchFrom,
  type QuotaDraft,
} from "../features/admin/TenantOverviewQuotaTab";

export function AdminPage() {
  const { t } = useTranslation();
  const { canAdmin } = usePermissions();
  const screens = Grid.useBreakpoint();
  const [tab, setTab] = useState("overview");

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
        onChange={setTab}
        tabBarGutter={screens.xl ? 12 : 4}
        items={[
          { key: "overview", label: t("admin.tabs.overview"), icon: <DashboardOutlined />, children: <TenantOverviewQuotaTab active={canAdmin && tab === "overview"} /> },
          { key: "members", label: t("admin.tabs.members"), icon: <TeamOutlined />, children: <TenantMembersTab active={canAdmin && tab === "members"} /> },
          { key: "departments", label: t("admin.tabs.departments"), icon: <ApartmentOutlined />, children: <DepartmentsTab active={canAdmin && tab === "departments"} /> },
          { key: "access-reviews", label: t("admin.tabs.accessReviews"), icon: <SafetyCertificateOutlined />, children: <AccessReviewsTab active={canAdmin && tab === "access-reviews"} /> },
          { key: "legal-holds", label: t("admin.tabs.legalHolds"), icon: <LockOutlined />, children: <LegalHoldsTab active={canAdmin && tab === "legal-holds"} /> },
          { key: "compliance", label: t("admin.tabs.compliance"), icon: <SafetyOutlined />, children: <ComplianceHardeningTab active={canAdmin && tab === "compliance"} /> },
          { key: "audit", label: t("admin.tabs.audit"), icon: <FileSearchOutlined />, children: <TenantAuditTab active={canAdmin && tab === "audit"} /> },
          { key: "models", label: t("admin.tabs.models"), icon: <CloudServerOutlined />, children: <ModelProvidersTab active={tab === "models"} /> },
          { key: "configuration", label: t("admin.tabs.configuration"), icon: <SettingOutlined />, children: <TenantConfigurationTab /> },
          { key: "presets", label: t("admin.tabs.presets"), icon: <CloudServerOutlined />, children: <PresetTab active={tab === "presets"} /> },
        ]}
      />
    </div>
  );
}
