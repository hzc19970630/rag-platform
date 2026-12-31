import { CloseOutlined, HistoryOutlined, PlusOutlined } from "@ant-design/icons";
import { App, Button, Drawer, Popover, Space, Tooltip, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { createConversation } from "../../api/conversations";
import { queryKeys, useConversations } from "../../api/hooks";
import { ChatConversation } from "../../components/ChatConversation";
import { EmptyState } from "../../components/EmptyState";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";

type KbChatSidebarProps = {
  knowledgeBaseId: string;
  open: boolean;
  wide: boolean;
  onClose: () => void;
};

export function KbChatSidebar({ knowledgeBaseId, open, wide, onClose }: KbChatSidebarProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const conversations = useConversations();
  const [historyOpen, setHistoryOpen] = useState(false);
  const [creatingSession, setCreatingSession] = useState(false);
  const [activeSessionId, setActiveSessionId] = useState("");

  const kbConversations = useMemo(
    () => (conversations.data ?? [])
      .filter((item) => item.knowledgeBaseId === knowledgeBaseId)
      .sort((left, right) => right.updatedAt.localeCompare(left.updatedAt)),
    [conversations.data, knowledgeBaseId],
  );
  const activeConversation = kbConversations.find((item) => item.id === activeSessionId) ?? kbConversations[0];

  async function startSession() {
    if (creatingSession) return;
    setCreatingSession(true);
    try {
      const created = await createConversation(knowledgeBaseId);
      setActiveSessionId(created.id);
      setHistoryOpen(false);
      await queryClient.invalidateQueries({ queryKey: queryKeys.conversations });
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("chat.createFailed"));
    } finally {
      setCreatingSession(false);
    }
  }

  const historyContent = (
    <div className="kb-chat-history" data-testid="kb-chat-history-list">
      {kbConversations.length === 0 && (
        <Typography.Text type="secondary">{t("chat.noConversations")}</Typography.Text>
      )}
      {kbConversations.map((conversation) => (
        <button
          key={conversation.id}
          type="button"
          className={conversation.id === activeConversation?.id ? "chat-session kb-chat-history-item active" : "chat-session kb-chat-history-item"}
          onClick={() => {
            setActiveSessionId(conversation.id);
            setHistoryOpen(false);
          }}
        >
          <Typography.Text ellipsis>{conversation.title || t("chat.untitled")}</Typography.Text>
        </button>
      ))}
    </div>
  );

  const chatBody = (
    <>
      <div className="kb-chat-head">
        <Typography.Text strong ellipsis className="kb-chat-title">
          {activeConversation ? activeConversation.title || t("chat.untitled") : t("knowledgeBase.chat")}
        </Typography.Text>
        <Space size={2}>
          <Tooltip title={t("chat.newConversation")}>
            <Button
              type="text"
              size="small"
              icon={<PlusOutlined />}
              loading={creatingSession}
              aria-label={t("chat.newConversation")}
              data-testid="kb-chat-new"
              onClick={() => void startSession()}
            />
          </Tooltip>
          <Popover
            trigger="click"
            placement="bottomRight"
            open={historyOpen}
            onOpenChange={setHistoryOpen}
            title={t("chat.history")}
            content={historyContent}
          >
            <Tooltip title={t("chat.history")}>
              <Button
                type="text"
                size="small"
                icon={<HistoryOutlined />}
                aria-label={t("chat.history")}
                data-testid="kb-chat-history"
              />
            </Tooltip>
          </Popover>
          <Tooltip title={t("chat.collapsePanel")}>
            <Button
              type="text"
              size="small"
              icon={<CloseOutlined />}
              aria-label={t("chat.collapsePanel")}
              onClick={onClose}
            />
          </Tooltip>
        </Space>
      </div>
      <div className="kb-chat-body">
        {conversations.isLoading ? <LoadingBlock /> : conversations.error ? (
          <QueryFallback error={conversations.error} retry={() => void conversations.refetch()} />
        ) : activeConversation ? (
          <ChatConversation key={activeConversation.id} conversation={activeConversation} compact />
        ) : (
          <div className="kb-chat-empty">
            <EmptyState
              compact
              description={t("chat.noConversations")}
              action={creatingSession ? undefined : () => void startSession()}
              actionLabel={t("chat.newConversation")}
            />
          </div>
        )}
      </div>
    </>
  );

  if (wide) {
    if (!open) return null;
    return (
      <aside className="kb-chat-panel" data-testid="kb-chat-panel" aria-label={t("knowledgeBase.chat")}>
        {chatBody}
      </aside>
    );
  }

  return (
    <Drawer
      open={open}
      onClose={onClose}
      placement="right"
      size={360}
      title={t("knowledgeBase.chat")}
      className="kb-chat-drawer"
      data-testid="kb-chat-drawer"
    >
      {chatBody}
    </Drawer>
  );
}
