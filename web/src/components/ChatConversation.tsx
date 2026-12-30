import {
  AuditOutlined,
  DislikeOutlined,
  FileTextOutlined,
  LikeOutlined,
  SendOutlined,
  StopOutlined,
} from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Drawer,
  Empty,
  Flex,
  Input,
  Select,
  Space,
  Spin,
  Tag,
  Typography,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type UIEvent } from "react";
import { useTranslation } from "react-i18next";
import { randomUUID } from "../utils/uuid";
import { useNavigate } from "react-router-dom";
import { streamAnswer, type AnswerStreamPhase } from "../api/answerStream";
import { api, jsonInit } from "../api/client";
import { queryKeys, useMessages, useTags } from "../api/hooks";
import type { Citation, Conversation, MessageView, StreamEvent } from "../api/types";
import { answerFailureText, statusLabel } from "../utils/enums";
import { formatTime } from "../utils/format";
import { ProvenanceDrawer } from "./ProvenanceDrawer";
import { LoadingBlock, QueryFallback } from "./QueryFallback";
import { VirtualMessageList } from "./VirtualMessageList";

type StreamedAnswer = {
  content: string;
  citations: Citation[];
  status: string;
};

type ToolCallView = {
  callId: string;
  name: string;
  state: "running" | "done" | "error";
  evidence?: number;
  truncated?: boolean;
};

type StreamErrorState = {
  message: string;
  code?: string;
  baselineMessageId: string;
};

type ChatRow =
  | { key: string; kind: "loading" }
  | { key: string; kind: "error"; error: unknown }
  | { key: string; kind: "empty" }
  | { key: string; kind: "message"; item: MessageView }
  | { key: string; kind: "pending"; content: string }
  | { key: string; kind: "asking" }
  | { key: string; kind: "stream-error"; message: string };

const noMessages: MessageView[] = [];

export function ChatConversation(props: { conversation: Conversation; compact?: boolean }) {
  const { conversation, compact } = props;
  const { t } = useTranslation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const messages = useMessages(conversation.id);
  const tagsQuery = useTags(conversation.knowledgeBaseId);
  const kbTags = tagsQuery.data ?? [];
  const [question, setQuestion] = useState("");
  const [selectedTagIds, setSelectedTagIds] = useState<string[]>([]);
  const kbTagIdSet = new Set(kbTags.map((tag) => tag.id));
  const validSelectedTagIds = kbTagIdSet.size > 0
    ? selectedTagIds.filter((id) => kbTagIdSet.has(id))
    : [];
  const [asking, setAsking] = useState(false);
  const [states, setStates] = useState<string[]>([]);
  const [pendingUser, setPendingUser] = useState("");
  const [streamed, setStreamed] = useState<StreamedAnswer>();
  const [toolCalls, setToolCalls] = useState<ToolCallView[]>([]);
  const [streamError, setStreamError] = useState<StreamErrorState | null>(null);
  const [streamPhase, setStreamPhase] = useState<AnswerStreamPhase>();
  const [citationDrawer, setCitationDrawer] = useState<{ title: string; citations: Citation[] }>();
  const [provenanceMessageId, setProvenanceMessageId] = useState<string | undefined>(undefined);
  const mounted = useRef(true);
  const activeStream = useRef<AbortController | null>(null);
  const pinnedToBottomRef = useRef(true);
  const history = messages.data ?? noMessages;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      activeStream.current?.abort();
    };
  }, []);

  useEffect(() => {
    setSelectedTagIds([]);
  }, [conversation.knowledgeBaseId]);

  useEffect(() => {
    activeStream.current?.abort();
    activeStream.current = null;
    pinnedToBottomRef.current = true;
    setAsking(false);
    setPendingUser("");
    setStates([]);
    setStreamed(undefined);
    setToolCalls([]);
    setStreamError(null);
    setStreamPhase(undefined);
  }, [conversation.id]);

  const streamErrorCoveredByHistory = useMemo(() => {
    if (!streamError) return false;
    let newItems = history;
    if (streamError.baselineMessageId) {
      const baseIndex = history.findIndex((item) => item.message.id === streamError.baselineMessageId);
      if (baseIndex < 0) return false;
      newItems = history.slice(baseIndex + 1);
    }
    for (let i = newItems.length - 1; i >= 0; i -= 1) {
      const msg = newItems[i].message;
      if (msg.role === "assistant" && msg.errorCode) {
        if (!streamError.code || msg.errorCode === streamError.code || msg.status === "FAILED") {
          return true;
        }
      }
    }
    return false;
  }, [history, streamError]);

  useEffect(() => {
    if (streamErrorCoveredByHistory) {
      setStreamError(null);
    }
  }, [streamErrorCoveredByHistory]);

  function stop() {
    activeStream.current?.abort();
    activeStream.current = null;
    setAsking(false);
    setPendingUser("");
    setStates([]);
    setStreamed(undefined);
    setToolCalls([]);
    setStreamPhase(undefined);
    void queryClient.invalidateQueries({ queryKey: queryKeys.messages(conversation.id) });
  }

  async function send() {
    const query = question.trim();
    if (!query || asking) return;
    const baselineMessageId = history.length > 0 ? history[history.length - 1].message.id : "";
    const controller = new AbortController();
    activeStream.current?.abort();
    activeStream.current = controller;
    pinnedToBottomRef.current = true;
    setQuestion("");
    setAsking(true);
    setStates([]);
    setStreamed(undefined);
    setToolCalls([]);
    setStreamError(null);
    setPendingUser(query);
    const isActive = () => mounted.current && !controller.signal.aborted && activeStream.current === controller;
    try {
      await streamAnswer({
        conversationId: conversation.id,
        query,
        requestId: randomUUID(),
        tagIds: validSelectedTagIds.length > 0 ? validSelectedTagIds : undefined,
        signal: controller.signal,
        onStatus: (phase) => {
          if (!isActive()) return;
          setStreamPhase(phase);
        },
        onEvent: (event: StreamEvent) => {
          if (!isActive()) return;
          if (event.type === "status") {
            const state = String(event.data?.state ?? "");
            if (state) setStates((existing) => (existing.includes(state) ? existing : [...existing, state]));
          } else if (event.type === "tool_call") {
            const callId = String(event.data?.callId ?? "");
            const name = String(event.data?.tool ?? "");
            if (callId && name) {
              setToolCalls((existing) => [...existing, { callId, name, state: "running" }]);
            }
          } else if (event.type === "tool_result") {
            const callId = String(event.data?.callId ?? "");
            setToolCalls((existing) => existing.map((call) => call.callId === callId
              ? {
                ...call,
                state: event.data?.isError ? "error" : "done",
                evidence: Number(event.data?.evidence ?? 0),
                truncated: Boolean(event.data?.truncated),
              }
              : call));
          } else if (event.type === "delta") {
            const rawDelta = event.data?.delta ?? event.data?.content ?? event.data?.text;
            const delta = typeof rawDelta === "string" ? rawDelta : "";
            if (delta) {
              setStreamed((existing) => ({
                content: (existing?.content ?? "") + delta,
                citations: existing?.citations ?? [],
                status: existing?.status ?? "GENERATING",
              }));
            }
          } else if (event.type === "answer") {
            setStreamed({
              content: String(event.data?.content ?? ""),
              citations: (event.data?.citations as Citation[] | undefined) ?? [],
              status: String(event.data?.status ?? "COMPLETED"),
            });
          } else if (event.type === "complete") {
            setStreamed((existing) => existing
              ? { ...existing, status: String(event.data?.status ?? existing.status) }
              : existing);
          } else if (event.type === "error") {
            const code = typeof event.data?.code === "string" && event.data.code ? event.data.code : undefined;
            setStreamed(undefined);
            setStreamError({
              message: String(event.data?.message ?? event.data?.code ?? t("chat.failed")),
              code,
              baselineMessageId,
            });
          }
        },
      });
      if (!isActive()) return;
      setPendingUser("");
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.messages(conversation.id) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.conversations }),
      ]);
      if (!isActive()) return;
      setStreamed(undefined);
      setStates([]);
    } catch (cause) {
      if (!isActive()) return;
      setStreamed(undefined);
      setStreamError({
        message: cause instanceof Error ? cause.message : t("chat.failed"),
        baselineMessageId,
      });
    } finally {
      if (activeStream.current === controller) {
        activeStream.current = null;
        if (mounted.current) {
          setAsking(false);
          setStreamPhase(undefined);
        }
      }
    }
  }

  function openCitation(citation: Citation) {
    const rev = citation.chunkRevision && citation.chunkRevision > 0 ? `&revision=${encodeURIComponent(String(citation.chunkRevision))}` : "";
    const from = conversation.knowledgeBaseId ? `&from=${encodeURIComponent(conversation.knowledgeBaseId)}` : "";
    navigate(`/documents/${citation.documentId}?chunk=${encodeURIComponent(citation.chunkId)}${rev}${from}`);
  }

  function handleScrollCapture(event: UIEvent<HTMLDivElement>) {
    const target = event.target;
    if (!(target instanceof HTMLElement) || !target.classList.contains("chat-scroll")) return;
    const distanceFromBottom = target.scrollHeight - target.scrollTop - target.clientHeight;
    pinnedToBottomRef.current = distanceFromBottom <= 64;
  }

  const streamedLengthBucket = streamed?.content ? Math.floor(streamed.content.length / 80) + 1 : 0;
  const candidateScrollKey = `${history.length}:${pendingUser}:${asking}:${states.length}:${streamedLengthBucket}`;
  const [autoScrollKey, setAutoScrollKey] = useState(candidateScrollKey);
  useEffect(() => {
    if (pinnedToBottomRef.current) {
      setAutoScrollKey(candidateScrollKey);
    }
  }, [candidateScrollKey]);

  const messageRows = useMemo<ChatRow[]>(() => {
    const rows: ChatRow[] = [];
    if (messages.isLoading) rows.push({ key: "loading", kind: "loading" });
    if (messages.error) rows.push({ key: "error", kind: "error", error: messages.error });
    if (!messages.isLoading && history.length === 0 && !pendingUser) rows.push({ key: "empty", kind: "empty" });
    for (const item of history) rows.push({ key: `message:${item.message.id}`, kind: "message", item });
    if (pendingUser) rows.push({ key: "pending", kind: "pending", content: pendingUser });
    if (asking) rows.push({ key: "asking", kind: "asking" });
    if (streamError && !streamErrorCoveredByHistory) rows.push({ key: "stream-error", kind: "stream-error", message: streamError.message });
    return rows;
  }, [messages.isLoading, messages.error, history, pendingUser, asking, streamError, streamErrorCoveredByHistory]);

  return (
    <div
      className={compact ? "chat-conversation compact" : "chat-conversation"}
      onScrollCapture={handleScrollCapture}
    >
      <VirtualMessageList
        rows={messageRows}
        autoScrollKey={autoScrollKey}
        renderRow={(row) => {
          switch (row.kind) {
            case "loading":
              return <LoadingBlock />;
            case "error":
              return <QueryFallback error={row.error} retry={() => void messages.refetch()} />;
            case "empty":
              return <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("chat.noMessages")} />;
            case "message":
              return (
                <MessageBubble
                  item={row.item}
                  conversationId={conversation.id}
                  onOpenCitation={openCitation}
                  onShowCitations={(citations) => setCitationDrawer({ title: conversation.title || t("chat.untitled"), citations })}
                  onShowProvenance={(messageId) => setProvenanceMessageId(messageId)}
                />
              );
            case "pending":
              return (
                <div className="message-row user" data-testid="message-user">
                  <div className="chat-bubble user">
                    <Typography.Paragraph>{row.content}</Typography.Paragraph>
                  </div>
                </div>
              );
            case "asking":
              return (
                <div className="message-row assistant" data-testid="message-streaming">
                  <div className="chat-bubble assistant">
                    <Flex align="center" gap={8} className="chat-progress">
                      <Spin size="small" />
                      <Typography.Text type="secondary">
                        {streamPhase === "reconnecting"
                          ? t("chat.reconnecting")
                          : states.length > 0 ? states.join(" → ") : t("chat.processing")}
                      </Typography.Text>
                    </Flex>
                    {toolCalls.length > 0 && (
                      <Space orientation="vertical" size={2} className="chat-tool-calls">
                        {toolCalls.map((call) => (
                          <Tag key={call.callId} color={call.state === "error" ? "red" : call.state === "done" ? "green" : "blue"}>
                            {call.name} · {call.state === "running"
                              ? t("chat.toolRunning")
                              : call.state === "error"
                                ? t("chat.toolFailed")
                                : t("chat.toolDone", { count: call.evidence ?? 0 })}
                            {call.truncated ? ` · ${t("chat.toolTruncated")}` : ""}
                          </Tag>
                        ))}
                      </Space>
                    )}
                    {streamed && (
                      <AnswerText content={streamed.content} citations={streamed.citations} onOpen={openCitation} />
                    )}
                    {streamed && streamed.citations.length > 0 && (
                      <CitationList citations={streamed.citations} onOpen={openCitation} />
                    )}
                  </div>
                </div>
              );
            case "stream-error":
              return <Alert type="error" showIcon title={row.message} className="chat-error" />;
          }
        }}
      />

      <div className="chat-composer-shell">
        <div className="chat-composer" data-testid="chat-composer">
          <Input.TextArea
            value={question}
            onChange={(event) => setQuestion(event.target.value)}
            onKeyDown={(event) => {
              if (event.key !== "Enter" || event.shiftKey || event.ctrlKey || event.metaKey || event.altKey) return;
              if (event.nativeEvent.isComposing || event.keyCode === 229) return;
              event.preventDefault();
              if (!event.repeat) void send();
            }}
            autoSize={{ minRows: 2, maxRows: 6 }}
            placeholder={t("chat.placeholder")}
            aria-label={t("chat.question")}
            disabled={asking}
          />
          {asking ? (
            <Button
              danger
              icon={<StopOutlined />}
              onClick={stop}
              data-testid="chat-stop-btn"
            >
              {t("chat.stop")}
            </Button>
          ) : (
            <Button
              type="primary"
              icon={<SendOutlined />}
              disabled={!question.trim()}
              onClick={() => void send()}
            >
              {t("chat.ask")}
            </Button>
          )}
        </div>
        <div className="chat-composer-hint" style={{ display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8, flexWrap: "wrap" }}>
          <span>{t("chat.composerHint", { defaultValue: "Enter 发送 · Shift+Enter 换行" })}</span>
          {kbTags.length > 0 && (
            <Select
              mode="multiple"
              allowClear
              size="small"
              maxTagCount="responsive"
              style={{ minWidth: 168, maxWidth: 280 }}
              placeholder={t("chat.tagScopePlaceholder")}
              aria-label={t("chat.tagScopePlaceholder")}
              value={validSelectedTagIds}
              onChange={(values) => setSelectedTagIds(values.slice(0, 20))}
              options={kbTags.map((tag) => ({ value: tag.id, label: tag.name }))}
              disabled={asking}
              data-testid="chat-tag-filter"
            />
          )}
        </div>
      </div>

      <Drawer
        open={Boolean(citationDrawer)}
        onClose={() => setCitationDrawer(undefined)}
        title={t("chat.citations")}
        size={480}
      >
        {citationDrawer && citationDrawer.citations.length === 0 && <Empty description={t("chat.noCitations")} />}
        {citationDrawer && citationDrawer.citations.length > 0 && (
          <ul className="citation-list" style={{ borderTop: 0, paddingTop: 0, marginTop: 0 }}>
            {citationDrawer.citations.map((citation, idx) => (
              <li key={`${citation.index}-${citation.chunkId || citation.documentId || "ref"}-${idx}`}>
                <Flex vertical gap={6} className="citation-drawer-item">
                  <Space size={8} wrap>
                    <Tag>[{citation.index}]</Tag>
                    <Button type="link" icon={<FileTextOutlined />} onClick={() => openCitation(citation)}>
                      {citation.headingPath || t("document.citation")}
                    </Button>
                  </Space>
                  <Typography.Text type="secondary">
                    {t("document.position", { page: citation.pageNumber })}
                  </Typography.Text>
                  <Typography.Paragraph className="quote">{citation.quote}</Typography.Paragraph>
                </Flex>
              </li>
            ))}
          </ul>
        )}
      </Drawer>

      <ProvenanceDrawer
        messageId={provenanceMessageId}
        onClose={() => setProvenanceMessageId(undefined)}
      />
    </div>
  );
}

function MessageBubble(props: {
  item: MessageView;
  conversationId: string;
  onOpenCitation: (citation: Citation) => void;
  onShowCitations: (citations: Citation[]) => void;
  onShowProvenance: (messageId: string) => void;
}) {
  const { item, conversationId, onOpenCitation, onShowCitations, onShowProvenance } = props;
  const { t } = useTranslation();
  const { message: toast } = App.useApp();
  const [rating, setRating] = useState("");
  const [ratingBusy, setRatingBusy] = useState(false);
  const isUser = item.message.role === "user";

  async function submitRating(kind: "helpful" | "unhelpful") {
    setRatingBusy(true);
    try {
      await api(`/sessions/${conversationId}/messages/${item.message.id}/feedback`, jsonInit({ kind }));
      setRating(kind);
      toast.success(t("chat.feedbackThanks"));
    } catch {
      toast.error(t("chat.feedbackFailed"));
    } finally {
      setRatingBusy(false);
    }
  }

  function openCitation(citation: Citation) {
    void api(`/sessions/${conversationId}/messages/${item.message.id}/feedback`, {
      ...jsonInit({
        kind: "citation_click",
        chunkId: citation.chunkId,
      }),
      keepalive: true,
    }).catch(() => undefined);
    onOpenCitation(citation);
  }
  return (
    <div className={`message-row ${isUser ? "user" : "assistant"}`} data-testid={isUser ? "message-user" : "message-assistant"}>
      <div className={`chat-bubble ${isUser ? "user" : "assistant"}`}>
        <Flex justify="space-between" align="center" gap={8} className="chat-bubble-meta">
          <Tag color={isUser ? "default" : "green"}>{isUser ? t("chat.me") : t("chat.answer")}</Tag>
          <Space size={8}>
            <Typography.Text type="secondary" className="chat-message-status">
              {statusLabel(t, item.message.status)}
            </Typography.Text>
            <Typography.Text type="secondary" className="chat-message-status">{formatTime(item.message.createdAt)}</Typography.Text>
          </Space>
        </Flex>
        {isUser
          ? <Typography.Paragraph>{item.message.content}</Typography.Paragraph>
          : <AnswerText content={item.message.content} citations={item.citations} onOpen={openCitation} />}
        {item.message.errorCode && (
          <Alert type="error" showIcon title={answerFailureText(t, item.message.errorCode)} />
        )}
        {item.citations.length > 0 && (
          <>
            <CitationList citations={item.citations} onOpen={openCitation} />
            <Button type="link" size="small" onClick={() => onShowCitations(item.citations)}>
              {t("chat.viewCitations", { count: item.citations.length })}
            </Button>
          </>
        )}
        {!isUser && item.message.status !== "FAILED" && (
          <Space size={4} wrap className="chat-feedback">
            <Typography.Text type="secondary" className="chat-feedback-prompt">{t("chat.feedbackPrompt")}</Typography.Text>
            <Button
              data-testid="message-feedback-helpful"
              size="small"
              type={rating === "helpful" ? "primary" : "text"}
              icon={<LikeOutlined />}
              loading={ratingBusy}
              onClick={() => void submitRating("helpful")}
            >
              {t("chat.feedbackHelpful")}
            </Button>
            <Button
              data-testid="message-feedback-unhelpful"
              size="small"
              type={rating === "unhelpful" ? "primary" : "text"}
              icon={<DislikeOutlined />}
              loading={ratingBusy}
              onClick={() => void submitRating("unhelpful")}
            >
              {t("chat.feedbackUnhelpful")}
            </Button>
            <Button
              data-testid="message-provenance-btn"
              size="small"
              type="text"
              icon={<AuditOutlined />}
              onClick={() => onShowProvenance(item.message.id)}
            >
              {t("provenance.viewChain")}
            </Button>
          </Space>
        )}
      </div>
    </div>
  );
}

export function CitationList(props: { citations: Citation[]; onOpen: (citation: Citation) => void }) {
  const { t } = useTranslation();
  return (
    <ul className="citation-list" data-testid="citation-list">
      {props.citations.map((citation, idx) => (
        <li key={`${citation.index}-${citation.chunkId || citation.documentId || "ref"}-${idx}`}>
          <Button type="link" className="citation-link" onClick={() => props.onOpen(citation)}>
            [{citation.index}] {citation.headingPath || t("chat.citationFallback")}
          </Button>
          <Typography.Text type="secondary" className="citation-meta">
            {t("document.position", { page: citation.pageNumber })}
          </Typography.Text>
          <Typography.Paragraph className="citation-quote">{citation.quote}</Typography.Paragraph>
        </li>
      ))}
    </ul>
  );
}

// Answer markers such as [1] become the same navigation target as the
// citation list, so a citation always opens its chunk in document detail.
export function AnswerText(props: { content: string; citations: Citation[]; onOpen: (citation: Citation) => void }) {
  const { t } = useTranslation();
  const byIndex = useMemo(() => {
    const map = new Map<number, Citation>();
    for (const citation of props.citations) map.set(citation.index, citation);
    return map;
  }, [props.citations]);
  const parts = props.content.split(/(\[\d{1,3}\])/g);
  return (
    <Typography.Paragraph className="answer">
      {parts.map((part, index) => {
        const match = /^\[(\d{1,3})\]$/.exec(part);
        const citation = match ? byIndex.get(Number(match[1])) : undefined;
        if (!citation) return <span key={index}>{part}</span>;
        return (
          <Button
            key={index}
            size="small"
            className="citation-chip"
            title={citation.headingPath || t("chat.citationFallback")}
            onClick={() => props.onOpen(citation)}
          >
            {part}
          </Button>
        );
      })}
    </Typography.Paragraph>
  );
}