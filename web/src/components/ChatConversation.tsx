import {
  AuditOutlined,
  CheckOutlined,
  CopyOutlined,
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
import { memo, useCallback, useEffect, useMemo, useRef, useState, type UIEvent } from "react";
import { useTranslation } from "react-i18next";
import { copyTextToClipboard } from "../utils/clipboard";
import { randomUUID } from "../utils/uuid";
import { useNavigate } from "react-router-dom";
import { streamAnswer, cancelAnswerRequest, type AnswerStreamPhase } from "../api/answerStream";
import { api, jsonInit } from "../api/client";
import { queryKeys, useMessages, useTags } from "../api/hooks";
import type { Citation, Conversation, MessageView, StreamEvent } from "../api/types";
import { answerFailureText, statusLabel } from "../utils/enums";
import { formatTime } from "../utils/format";
import { MarkdownAnswer } from "./MarkdownAnswer";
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

type StoppedAnswerState = {
  content: string;
  citations: Citation[];
  baselineMessageId: string;
  historyLoaded: boolean;
};

type CitationDrawerState = {
  title: string;
  citations: Citation[];
  activeIndex?: number;
};

type ChatRow =
  | { key: string; kind: "loading" }
  | { key: string; kind: "error"; error: unknown }
  | { key: string; kind: "empty" }
  | { key: string; kind: "message"; item: MessageView }
  | { key: string; kind: "pending"; content: string }
  | { key: string; kind: "asking" }
  | { key: string; kind: "stopped"; answer: StoppedAnswerState }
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
  const [stoppedAnswer, setStoppedAnswer] = useState<StoppedAnswerState | null>(null);
  const [toolCalls, setToolCalls] = useState<ToolCallView[]>([]);
  const [streamError, setStreamError] = useState<StreamErrorState | null>(null);
  const [streamPhase, setStreamPhase] = useState<AnswerStreamPhase>();
  const [citationDrawer, setCitationDrawer] = useState<CitationDrawerState>();
  const [provenanceMessageId, setProvenanceMessageId] = useState<string | undefined>(undefined);
  const mounted = useRef(true);
  const activeStream = useRef<AbortController | null>(null);
  const activeRequestIdRef = useRef<string | null>(null);
  const activeBaselineMessageIdRef = useRef("");
  const activeHistoryLoadedRef = useRef(false);
  const streamedRef = useRef<StreamedAnswer | undefined>(undefined);
  streamedRef.current = streamed;
  const pinnedToBottomRef = useRef(true);
  const history = messages.data ?? noMessages;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      const requestId = activeRequestIdRef.current;
      activeRequestIdRef.current = null;
      activeBaselineMessageIdRef.current = "";
      activeHistoryLoadedRef.current = false;
      activeStream.current?.abort();
      activeStream.current = null;
      if (requestId) {
        void cancelAnswerRequest(requestId).catch(() => undefined);
      }
    };
  }, []);

  useEffect(() => {
    setSelectedTagIds([]);
  }, [conversation.knowledgeBaseId]);

  useEffect(() => {
    const requestId = activeRequestIdRef.current;
    activeRequestIdRef.current = null;
    activeBaselineMessageIdRef.current = "";
    activeHistoryLoadedRef.current = false;
    activeStream.current?.abort();
    activeStream.current = null;
    if (requestId) {
      void cancelAnswerRequest(requestId).catch(() => undefined);
    }
    pinnedToBottomRef.current = true;
    setAsking(false);
    setPendingUser("");
    setStates([]);
    setStreamed(undefined);
    setStoppedAnswer(null);
    setToolCalls([]);
    setStreamError(null);
    setStreamPhase(undefined);
    setCitationDrawer(undefined);
    setProvenanceMessageId(undefined);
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

  const stoppedAnswerCoveredByHistory = useMemo(() => {
    if (!stoppedAnswer) return false;
    let newItems = history;
    if (stoppedAnswer.baselineMessageId) {
      const baseIndex = history.findIndex((item) => item.message.id === stoppedAnswer.baselineMessageId);
      if (baseIndex < 0) return false;
      newItems = history.slice(baseIndex + 1);
    } else if (!stoppedAnswer.historyLoaded) {
      return false;
    }
    return newItems.some(
      (item) =>
        item.message.role === "assistant" &&
        item.message.status !== "CANCELLED" &&
        item.message.errorCode !== "cancelled",
    );
  }, [history, stoppedAnswer]);

  useEffect(() => {
    if (stoppedAnswerCoveredByHistory) {
      setStoppedAnswer(null);
    }
  }, [stoppedAnswerCoveredByHistory]);

  function stop() {
    const requestId = activeRequestIdRef.current;
    const baselineMessageId = activeBaselineMessageIdRef.current;
    const historyLoaded = activeHistoryLoadedRef.current;
    activeRequestIdRef.current = null;
    activeBaselineMessageIdRef.current = "";
    activeHistoryLoadedRef.current = false;
    activeStream.current?.abort();
    activeStream.current = null;
    const partial = streamedRef.current;
    if (partial && partial.content.trim().length > 0) {
      setStoppedAnswer({
        content: partial.content,
        citations: partial.citations,
        baselineMessageId,
        historyLoaded,
      });
    } else {
      setStoppedAnswer(null);
    }
    setAsking(false);
    setPendingUser("");
    setStates([]);
    setStreamed(undefined);
    setToolCalls([]);
    setStreamPhase(undefined);
    const invalidate = () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.messages(conversation.id) });
    };
    if (requestId) {
      void cancelAnswerRequest(requestId).catch(() => undefined).finally(invalidate);
    } else {
      invalidate();
    }
  }

  async function send() {
    const query = question.trim();
    if (!query || asking) return;
    const historyLoaded = !messages.isLoading && messages.data !== undefined;
    const baselineMessageId = history.length > 0 ? history[history.length - 1].message.id : "";
    const requestId = randomUUID();
    const controller = new AbortController();
    activeStream.current?.abort();
    activeStream.current = controller;
    activeRequestIdRef.current = requestId;
    activeBaselineMessageIdRef.current = baselineMessageId;
    activeHistoryLoadedRef.current = historyLoaded;
    pinnedToBottomRef.current = true;
    setQuestion("");
    setAsking(true);
    setStates([]);
    setStreamed(undefined);
    setStoppedAnswer(null);
    setToolCalls([]);
    setStreamError(null);
    setPendingUser(query);
    const isActive = () => mounted.current && !controller.signal.aborted && activeStream.current === controller;
    try {
      await streamAnswer({
        conversationId: conversation.id,
        query,
        requestId,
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
          } else if (event.type === "thinking") {
            if (event.data?.revoked === true) {
              setStreamed(undefined);
            }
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
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.messages(conversation.id) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.conversations }),
      ]);
      if (!isActive()) return;
      setPendingUser("");
      setStreamed(undefined);
      setStates([]);
    } catch (cause) {
      if (!isActive()) return;
      setPendingUser("");
      setStreamed(undefined);
      setStates([]);
      setStreamError({
        message: cause instanceof Error ? cause.message : t("chat.failed"),
        baselineMessageId,
      });
    } finally {
      if (activeStream.current === controller) {
        activeStream.current = null;
        activeRequestIdRef.current = null;
        activeBaselineMessageIdRef.current = "";
        activeHistoryLoadedRef.current = false;
        if (mounted.current) {
          setAsking(false);
          setStreamPhase(undefined);
        }
      }
    }
  }

  const openCitationDocument = useCallback((citation: Citation) => {
    const rev = citation.chunkRevision && citation.chunkRevision > 0 ? `&revision=${encodeURIComponent(String(citation.chunkRevision))}` : "";
    const from = conversation.knowledgeBaseId ? `&from=${encodeURIComponent(conversation.knowledgeBaseId)}` : "";
    navigate(`/documents/${encodeURIComponent(citation.documentId)}?chunk=${encodeURIComponent(citation.chunkId)}${rev}${from}`);
  }, [conversation.knowledgeBaseId, navigate]);

  const drawerTitle = conversation.title || t("chat.untitled");

  const openCitationDrawer = useCallback((citations: Citation[], activeIndex?: number) => {
    setCitationDrawer({ title: drawerTitle, citations, activeIndex });
  }, [drawerTitle]);

  const openInlineCitation = useCallback((citation: Citation, allCitations: Citation[]) => {
    const citations = allCitations.length > 0 ? allCitations : [citation];
    openCitationDrawer(citations, citation.index);
  }, [openCitationDrawer]);

  const handleShowProvenance = useCallback((messageId: string) => {
    setProvenanceMessageId(messageId);
  }, []);

  const openStreamedInlineCitation = useCallback((citation: Citation) => {
    openInlineCitation(citation, streamedRef.current?.citations ?? [citation]);
  }, [openInlineCitation]);

  const openStoppedInlineCitation = useCallback((citation: Citation) => {
    openInlineCitation(citation, stoppedAnswer?.citations ?? [citation]);
  }, [openInlineCitation, stoppedAnswer?.citations]);

  function handleScrollCapture(event: UIEvent<HTMLDivElement>) {
    const target = event.target;
    if (!(target instanceof HTMLElement) || !target.classList.contains("chat-scroll")) return;
    const distanceFromBottom = target.scrollHeight - target.scrollTop - target.clientHeight;
    pinnedToBottomRef.current = distanceFromBottom <= 64;
  }

  const streamedLengthBucket = streamed?.content ? Math.floor(streamed.content.length / 80) + 1 : 0;
  const candidateScrollKey = `${history.length}:${pendingUser}:${asking}:${Boolean(stoppedAnswer)}:${states.length}:${streamedLengthBucket}`;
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
    if (!messages.isLoading && history.length === 0 && !pendingUser && !stoppedAnswer) rows.push({ key: "empty", kind: "empty" });
    for (const item of history) rows.push({ key: `message:${item.message.id}`, kind: "message", item });
    if (pendingUser) rows.push({ key: "pending", kind: "pending", content: pendingUser });
    if (asking) rows.push({ key: "asking", kind: "asking" });
    if (stoppedAnswer && !stoppedAnswerCoveredByHistory) rows.push({ key: "stopped", kind: "stopped", answer: stoppedAnswer });
    if (streamError && !streamErrorCoveredByHistory) rows.push({ key: "stream-error", kind: "stream-error", message: streamError.message });
    return rows;
  }, [messages.isLoading, messages.error, history, pendingUser, asking, stoppedAnswer, stoppedAnswerCoveredByHistory, streamError, streamErrorCoveredByHistory]);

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
                  onOpenCitation={openCitationDocument}
                  onInspectCitation={openInlineCitation}
                  onShowCitations={openCitationDrawer}
                  onShowProvenance={handleShowProvenance}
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
                      <AnswerText content={streamed.content} citations={streamed.citations} onOpen={openStreamedInlineCitation} />
                    )}
                    {streamed && streamed.citations.length > 0 && (
                      <CitationList citations={streamed.citations} onOpen={openCitationDocument} />
                    )}
                  </div>
                </div>
              );
            case "stopped":
              return (
                <div className="message-row assistant" data-testid="message-stopped">
                  <div className="chat-bubble assistant">
                    <Flex justify="space-between" align="center" gap={8} className="chat-bubble-meta">
                      <Tag color="orange">{t("chat.stopped")}</Tag>
                      <CopyAnswerButton content={row.answer.content} />
                    </Flex>
                    <AnswerText content={row.answer.content} citations={row.answer.citations} onOpen={openStoppedInlineCitation} />
                    {row.answer.citations.length > 0 && (
                      <CitationList citations={row.answer.citations} onOpen={openCitationDocument} />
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
        data-testid="citation-drawer"
      >
        {citationDrawer && citationDrawer.citations.length === 0 && <Empty description={t("chat.noCitations")} />}
        {citationDrawer && citationDrawer.citations.length > 0 && (
          <ul className="citation-list" style={{ borderTop: 0, paddingTop: 0, marginTop: 0 }}>
            {citationDrawer.citations.map((citation, idx) => {
              const isHighlighted = citationDrawer.activeIndex === citation.index;
              return (
                <li
                  key={`${citation.index}-${citation.chunkId || citation.documentId || "ref"}-${idx}`}
                  data-active-citation={isHighlighted ? "true" : undefined}
                  style={isHighlighted ? { background: "var(--ant-color-primary-bg, rgba(22, 119, 255, 0.08))", borderRadius: 8, padding: 10 } : undefined}
                >
                  <Flex vertical gap={6} className="citation-drawer-item">
                    <Flex justify="space-between" align="center" gap={8} wrap="wrap">
                      <Space size={8} wrap>
                        <Tag color={isHighlighted ? "blue" : undefined}>[{citation.index}]</Tag>
                        <Button
                          type="link"
                          icon={<FileTextOutlined />}
                          onClick={() => openCitationDocument(citation)}
                        >
                          {citation.headingPath || t("document.citation")}
                        </Button>
                      </Space>
                      <Button
                        size="small"
                        type="link"
                        data-testid="citation-drawer-open-doc"
                        onClick={() => openCitationDocument(citation)}
                      >
                        {t("chat.openDocument")}
                      </Button>
                    </Flex>
                    <Typography.Text type="secondary">
                      {t("document.position", { page: citation.pageNumber })}
                    </Typography.Text>
                    <Typography.Paragraph className="quote">{citation.quote}</Typography.Paragraph>
                  </Flex>
                </li>
              );
            })}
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

const CopyAnswerButton = memo(function CopyAnswerButton({ content }: { content: string }) {
  const { t } = useTranslation();
  const { message: toast } = App.useApp();
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => () => {
    if (timerRef.current !== null) window.clearTimeout(timerRef.current);
  }, []);

  async function handleCopy() {
    const ok = await copyTextToClipboard(content);
    if (!ok) {
      toast.error(t("chat.copyAnswerFailed"));
      return;
    }
    setCopied(true);
    if (timerRef.current !== null) window.clearTimeout(timerRef.current);
    timerRef.current = window.setTimeout(() => setCopied(false), 1800);
  }

  return (
    <Button
      data-testid="message-copy-btn"
      size="small"
      type="text"
      icon={copied ? <CheckOutlined /> : <CopyOutlined />}
      onClick={() => void handleCopy()}
      aria-label={copied ? t("chat.answerCopied") : t("chat.copyAnswer")}
    >
      {copied ? t("chat.answerCopied") : t("chat.copyAnswer")}
    </Button>
  );
});

const MessageBubble = memo(function MessageBubble(props: {
  item: MessageView;
  conversationId: string;
  onOpenCitation: (citation: Citation) => void;
  onInspectCitation: (citation: Citation, allCitations: Citation[]) => void;
  onShowCitations: (citations: Citation[], activeIndex?: number) => void;
  onShowProvenance: (messageId: string) => void;
}) {
  const { item, conversationId, onOpenCitation, onInspectCitation, onShowCitations, onShowProvenance } = props;
  const { t } = useTranslation();
  const { message: toast } = App.useApp();
  const [rating, setRating] = useState("");
  const [ratingBusy, setRatingBusy] = useState(false);
  const isUser = item.message.role === "user";
  const feedbackPath = `/sessions/${encodeURIComponent(conversationId)}/messages/${encodeURIComponent(item.message.id)}/feedback`;

  async function submitRating(kind: "helpful" | "unhelpful") {
    setRatingBusy(true);
    try {
      await api(feedbackPath, jsonInit({ kind }));
      setRating(kind);
      toast.success(t("chat.feedbackThanks"));
    } catch {
      toast.error(t("chat.feedbackFailed"));
    } finally {
      setRatingBusy(false);
    }
  }

  const recordCitationClick = useCallback((citation: Citation) => {
    void api(feedbackPath, {
      ...jsonInit({
        kind: "citation_click",
        chunkId: citation.chunkId,
      }),
      keepalive: true,
    }).catch(() => undefined);
  }, [feedbackPath]);

  const openCitationDirect = useCallback((citation: Citation) => {
    recordCitationClick(citation);
    onOpenCitation(citation);
  }, [recordCitationClick, onOpenCitation]);

  const inspectInlineCitation = useCallback((citation: Citation) => {
    recordCitationClick(citation);
    onInspectCitation(citation, item.citations);
  }, [recordCitationClick, onInspectCitation, item.citations]);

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
          : <AnswerText content={item.message.content} citations={item.citations} onOpen={inspectInlineCitation} />}
        {item.message.errorCode && (
          <Alert type="error" showIcon title={answerFailureText(t, item.message.errorCode)} />
        )}
        {item.citations.length > 0 && (
          <>
            <CitationList citations={item.citations} onOpen={openCitationDirect} />
            <Button type="link" size="small" onClick={() => onShowCitations(item.citations)}>
              {t("chat.viewCitations", { count: item.citations.length })}
            </Button>
          </>
        )}
        {!isUser && item.message.status !== "FAILED" && (
          <Space size={4} wrap className="chat-feedback">
            {item.message.content && <CopyAnswerButton content={item.message.content} />}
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
});

export const CitationList = memo(function CitationList(props: { citations: Citation[]; onOpen: (citation: Citation) => void }) {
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
});

// Answer markers such as [1], [1, 2], [1-3], and 【1】 open the citation drawer or
// navigation target, rendered inside safe Markdown without raw HTML injection.
export const AnswerText = memo(function AnswerText(props: { content: string; citations: Citation[]; onOpen: (citation: Citation) => void }) {
  return <MarkdownAnswer content={props.content} citations={props.citations} onOpen={props.onOpen} />;
});