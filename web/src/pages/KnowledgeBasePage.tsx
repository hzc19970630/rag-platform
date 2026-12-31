import { ArrowLeftOutlined, MessageOutlined, SettingOutlined } from "@ant-design/icons";
import { Alert, Button, Space, Tabs, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { queryKeys, useConfiguration, useKnowledgeBase } from "../api/hooks";
import { PageHeader } from "../components/PageHeader";
import { LoadingBlock, QueryFallback } from "../components/QueryFallback";
import { KbDocumentsTab } from "../features/documents/KbDocumentsTab";
import { KbChatSidebar } from "../features/knowledgebase/KbChatSidebar";
import { MembersSettings } from "../features/settings/MembersSettings";
import { ProjectionPanel } from "../features/settings/ProjectionPanel";
import { SettingsDrawer } from "../features/settings/SettingsDrawer";
import { usePermissions } from "../session";
import { formatTime } from "../utils/format";

const CHAT_PANEL_QUERY = "(min-width: 1101px)";

function useMinWidth(query: string) {
  const [matches, setMatches] = useState(() => window.matchMedia?.(query).matches ?? true);
  useEffect(() => {
    const media = window.matchMedia?.(query);
    if (!media) return;
    const onChange = () => setMatches(media.matches);
    media.addEventListener?.("change", onChange);
    return () => media.removeEventListener?.("change", onChange);
  }, [query]);
  return matches;
}

export function KnowledgeBasePage() {
  const { knowledgeBaseId = "" } = useParams();
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const knowledgeBase = useKnowledgeBase(knowledgeBaseId);
  const configuration = useConfiguration(knowledgeBaseId, Boolean(knowledgeBaseId));
  const rawTab = searchParams.get("tab") ?? "";
  const tab = rawTab === "members" || rawTab === "projection" || rawTab === "documents" ? rawTab : "documents";
  const { canWrite, canManage, canDelete, canChat, canAdmin } = usePermissions();
  const queryClient = useQueryClient();
  const settingsOpen = searchParams.get("settings") === "1";
  const wideChat = useMinWidth(CHAT_PANEL_QUERY);
  const [chatOpen, setChatOpen] = useState(false);

  if (knowledgeBase.isLoading) return <LoadingBlock variant="detail" />;
  if (knowledgeBase.error) return <QueryFallback error={knowledgeBase.error} retry={() => void knowledgeBase.refetch()} />;
  const kb = knowledgeBase.data;
  if (!kb) return null;

  function handleTabChange(next: string) {
    const params = new URLSearchParams(searchParams);
    if (next === "documents") params.delete("tab");
    else params.set("tab", next);
    setSearchParams(params, { replace: true });
  }

  function openSettings() {
    const next = new URLSearchParams(searchParams);
    next.set("settings", "1");
    setSearchParams(next, { replace: true });
  }

  function closeSettings() {
    const next = new URLSearchParams(searchParams);
    next.delete("settings");
    setSearchParams(next, { replace: true });
  }

  function changed() {
    void Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.configuration(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBase(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBases }),
      queryClient.invalidateQueries({ queryKey: queryKeys.projection(knowledgeBaseId) }),
    ]);
  }

  const strategy = configuration.data?.indexingStrategy;
  const projectionEnabled = Boolean(strategy?.wiki_enabled || strategy?.graph_enabled);
  const activeTab = tab === "members" && !canManage ? "documents" : tab === "projection" && !projectionEnabled ? "documents" : tab;

  const tabItems = [
    {
      key: "documents",
      label: t("knowledgeBase.tabs.documents"),
      children: (
        <KbDocumentsTab
          key={knowledgeBaseId}
          knowledgeBaseId={knowledgeBaseId}
          knowledgeBaseName={kb.name}
          ownerId={kb.ownerId}
          canWrite={canWrite}
          canManage={canManage}
          canDelete={canDelete}
        />
      ),
    },
    ...(canManage ? [{
      key: "members",
      label: t("knowledgeBase.tabs.members"),
      children: (
        <div className="tab-panel kb-settings-tab">
          <MembersSettings
            knowledgeBaseId={knowledgeBaseId}
            ownerId={kb.ownerId}
            canManage={canManage}
            onChanged={changed}
          />
        </div>
      ),
    }] : []),
    ...(projectionEnabled ? [{
      key: "projection",
      label: t("knowledgeBase.tabs.projection"),
      children: (
        <div className="tab-panel kb-settings-tab">
          <ProjectionPanel knowledgeBaseId={knowledgeBaseId} canWrite={canWrite} embedded />
        </div>
      ),
    }] : []),
  ];

  return (
    <div className="page kb-detail-page">
      <PageHeader
        breadcrumbs={[{ title: t("knowledgeBase.title"), to: "/knowledge-bases" }, { title: kb.name }]}
        title={kb.name}
        description={kb.description || t("knowledgeBase.noDescription")}
        extra={(
          <Space wrap size={8}>
            <Button shape="round" icon={<ArrowLeftOutlined />} onClick={() => navigate("/knowledge-bases")}>{t("common.back")}</Button>
            {canChat && (
              <Button
                shape="round"
                type={chatOpen ? "primary" : "default"}
                icon={<MessageOutlined />}
                data-testid="kb-chat-toggle"
                aria-expanded={chatOpen}
                onClick={() => setChatOpen((open) => !open)}
              >
                {t("knowledgeBase.chat")}
              </Button>
            )}
            <Button shape="round" icon={<SettingOutlined />} onClick={openSettings} disabled={!configuration.data}>{t("knowledgeBase.settings")}</Button>
          </Space>
        )}
      />
      <div className="kb-summary">
        {strategy?.vector_enabled && <span className="kb-meta-chip">{t("knowledgeBase.vector")}</span>}
        {strategy?.keyword_enabled && <span className="kb-meta-chip">{t("knowledgeBase.keyword")}</span>}
        {strategy?.wiki_enabled && <span className="kb-meta-chip">{t("knowledgeBase.wiki")}</span>}
        {strategy?.graph_enabled && <span className="kb-meta-chip">{t("knowledgeBase.graph")}</span>}
        {kb.embeddingModel && <span className="kb-meta-chip mono-small">{kb.embeddingModel}</span>}
        <Typography.Text type="secondary" className="tabular-nums">{t("knowledgeBase.updated")} {formatTime(kb.updatedAt)}</Typography.Text>
      </div>
      {configuration.error && <Alert type="error" showIcon title={t("settings.configLoadFailed")} description={configuration.error instanceof Error ? configuration.error.message : undefined} className="settings-alert" />}
      <div className="kb-detail-body">
        <Tabs activeKey={activeTab} onChange={handleTabChange} items={tabItems} className="kb-tabs" />
        {canChat && (
          <KbChatSidebar
            knowledgeBaseId={knowledgeBaseId}
            open={chatOpen}
            wide={wideChat}
            onClose={() => setChatOpen(false)}
          />
        )}
      </div>
      {configuration.data && (
        <SettingsDrawer
          open={settingsOpen}
          onClose={closeSettings}
          knowledgeBase={kb}
          configuration={configuration.data}
          canWrite={canWrite}
          canManage={canManage}
          canDelete={canDelete}
          canOperate={canAdmin}
          onChanged={changed}
        />
      )}
    </div>
  );
}
