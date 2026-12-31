import { ArrowLeftOutlined, CopyOutlined, DownloadOutlined, EditOutlined, EyeOutlined, FileSearchOutlined, HistoryOutlined, ReloadOutlined, SyncOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Collapse, Drawer, Flex, Input, Modal, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { startTransition, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useParams, useSearchParams } from "react-router-dom";
import { ApiError, api, jsonInit, openDocumentPreview } from "../api/client";
import {
  queryKeys,
  useChunk,
  useChunkRevisions,
  useChunks,
  useDocumentContent,
  useDocumentStatus,
  useDocumentVersions,
} from "../api/hooks";
import type { ChunkPage, ChunkView, DocumentVersionView } from "../api/types";
import { PageHeader } from "../components/PageHeader";
import { IndexCoverageCard } from "../features/documents/IndexCoverageCard";
import { OcrReviewDrawer } from "../features/documents/OcrReviewDrawer";
import { LoadingBlock, QueryFallback } from "../components/QueryFallback";
import { DocumentStatusBadge } from "../components/DocumentStatusBadge";
import { StatusBadge } from "../components/StatusBadge";
import { usePermissions } from "../session";
import { copyTextToClipboard } from "../utils/clipboard";
import { documentFailureText, documentStageLabel, documentStatusLabel } from "../utils/enums";
import { buildFaqCsv, buildFaqMarkdown, hasFaqTag, isFaqChunk, parseFaqChunkContent, triggerTextDownload } from "../utils/faq";
import { formatSize, formatTime } from "../utils/format";

export function DocumentPage() {
  const { documentId = "" } = useParams();
  const [searchParams] = useSearchParams();
  const from = searchParams.get("from") ?? "";
  const chunkId = searchParams.get("chunk") ?? "";
  const rawRevision = Number(searchParams.get("revision") ?? "");
  const revisionParam = Number.isInteger(rawRevision) && rawRevision > 0 ? rawRevision : undefined;
  const { t } = useTranslation();
  const { message } = App.useApp();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { canWriteInFolder } = usePermissions();
  const status = useDocumentStatus(documentId);
  const versions = useDocumentVersions(documentId);
  const contentReady = Boolean(status.data && status.data.document.id === documentId && status.data.contentReady);
  const [contentOpen, setContentOpen] = useState(false);
  const [visibleBlocks, setVisibleBlocks] = useState(40);
  const [ocrReviewOpen, setOcrReviewOpen] = useState(false);
  const [ocrReviewPage, setOcrReviewPage] = useState<number | undefined>(undefined);

  useEffect(() => {
    setContentOpen(false);
    setVisibleBlocks(40);
    setOcrReviewOpen(false);
    setOcrReviewPage(undefined);
  }, [documentId]);
  const content = useDocumentContent(documentId, contentReady && contentOpen);
  const chunks = useChunks(documentId, contentReady);
  const focused = useChunk(chunkId || undefined, revisionParam);
  const [editingChunk, setEditingChunk] = useState<ChunkView | null>(null);
  const [editContent, setEditContent] = useState("");
  const [editReason, setEditReason] = useState("");
  const [savingEdit, setSavingEdit] = useState(false);
  const [historyChunk, setHistoryChunk] = useState<ChunkView | null>(null);
  const chunkRevisions = useChunkRevisions(historyChunk?.chunkId, Boolean(historyChunk));

  useEffect(() => {
    setEditingChunk(null);
    setEditContent("");
    setEditReason("");
    setHistoryChunk(null);
  }, [documentId]);

  function openEditModal(chunk: ChunkView) {
    setEditingChunk(chunk);
    setEditContent(chunk.content);
    setEditReason("");
  }

  function closeEditModal() {
    if (savingEdit) return;
    setEditingChunk(null);
    setEditContent("");
    setEditReason("");
  }

  const editByteLength = new TextEncoder().encode(editContent).length;
  const maxEditBytes = 64 * 1024;
  const editReasonRunes = Array.from(editReason.trim()).length;
  const maxEditReasonRunes = 500;
  const overEditLimit = editByteLength > maxEditBytes || editReasonRunes > maxEditReasonRunes;

  async function copyRevisionContent(contentText: string) {
    const ok = await copyTextToClipboard(contentText);
    if (ok) {
      message.success(t("document.copied", { defaultValue: "已复制片段内容" }));
    } else {
      message.error(t("document.copyFailed", { defaultValue: "无法写入剪贴板" }));
    }
  }

  async function saveChunkEdit() {
    if (!editingChunk || savingEdit || overEditLimit) return;
    const trimmed = editContent.trim();
    if (!trimmed || editContent === editingChunk.content) return;
    setSavingEdit(true);
    try {
      const updated = await api<ChunkView>(
        `/chunks/${encodeURIComponent(editingChunk.chunkId)}/revisions`,
        jsonInit({
          content: editContent,
          reason: editReason.trim() || undefined,
          expectedRevision: editingChunk.currentRevision || 1,
        }),
      );
      message.success(t("document.revisionSaved", { revision: updated.currentRevision || updated.chunkRevision || 1 }));
      setEditingChunk(null);
      setEditContent("");
      setEditReason("");
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.chunks(documentId) }),
        queryClient.invalidateQueries({ queryKey: ["chunks", editingChunk.chunkId] }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentStatus(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentOCRReview(documentId) }),
      ]);
    } catch (cause) {
      if (cause instanceof ApiError && cause.status === 409) {
        void Promise.all([
          queryClient.invalidateQueries({ queryKey: queryKeys.chunks(documentId) }),
          queryClient.invalidateQueries({ queryKey: ["chunks", editingChunk.chunkId] }),
        ]);
      }
      message.error(cause instanceof Error ? cause.message : t("document.revisionSaveFailed"));
    } finally {
      setSavingEdit(false);
    }
  }
  const [restoring, setRestoring] = useState("");
  const [reparsing, setReparsing] = useState(false);
  const [exportingFaq, setExportingFaq] = useState<"" | "csv" | "md">("");
  const mounted = useRef(true);
  const faqExportController = useRef<AbortController | null>(null);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      faqExportController.current?.abort();
      faqExportController.current = null;
    };
  }, []);

  useEffect(() => {
    faqExportController.current?.abort();
    faqExportController.current = null;
    setExportingFaq("");
  }, [documentId]);

  async function exportFaq(format: "csv" | "md") {
    if (!documentId || exportingFaq) return;
    faqExportController.current?.abort();
    const controller = new AbortController();
    faqExportController.current = controller;
    setExportingFaq(format);
    try {
      const allChunks: ChunkView[] = [];
      let cursor = 0;
      let hasMore = true;
      let guard = 0;
      while (hasMore && guard < 100) {
        if (controller.signal.aborted) return;
        guard += 1;
        const page = await api<ChunkPage>(
          `/documents/${encodeURIComponent(documentId)}/chunks?cursor=${cursor}&limit=200`,
          { signal: controller.signal },
        );
        if (controller.signal.aborted) return;
        allChunks.push(...page.items);
        hasMore = Boolean(page.hasMore && page.nextCursor > cursor);
        cursor = page.nextCursor;
      }
      if (controller.signal.aborted || !mounted.current) return;
      const stem = (status.data?.document.filename || "faq").replace(/\.[^.]+$/, "");
      if (format === "csv") {
        triggerTextDownload(`${stem}-faq.csv`, buildFaqCsv(allChunks), "text/csv;charset=utf-8");
      } else {
        triggerTextDownload(`${stem}-faq.md`, buildFaqMarkdown(allChunks), "text/markdown;charset=utf-8");
      }
      message.success(t("document.faqExportSuccess"));
    } catch (cause) {
      if (controller.signal.aborted || (cause instanceof DOMException && cause.name === "AbortError")) return;
      if (mounted.current) {
        message.error(cause instanceof Error ? cause.message : t("document.faqExportFailed"));
      }
    } finally {
      if (faqExportController.current === controller) {
        faqExportController.current = null;
        if (mounted.current) setExportingFaq("");
      }
    }
  }

  if (status.isLoading) return <LoadingBlock variant="detail" />;
  if (status.error) return <QueryFallback error={status.error} retry={() => void status.refetch()} />;
  const data = status.data;
  if (!data) return null;
  const canWrite = canWriteInFolder(data.document.knowledgeBaseId, data.document.folderId ?? "");

  function back() {
    navigate(from ? `/knowledge-bases/${encodeURIComponent(from)}` : "/knowledge-bases");
  }

  async function reparse() {
    setReparsing(true);
    try {
      await api(`/documents/${encodeURIComponent(documentId)}/reparse`, { method: "POST" });
      message.success(t("document.reparseStarted"));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.documentStatus(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentVersions(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentContent(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.chunks(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentIndexEstimate(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentOCRReview(documentId) }),
      ]);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("document.reparseFailed"));
    } finally {
      setReparsing(false);
    }
  }

  async function activate(version: DocumentVersionView) {
    setRestoring(version.id);
    try {
      await api(`/documents/${encodeURIComponent(documentId)}/versions/${encodeURIComponent(version.id)}/activate`, { method: "POST" });
      message.success(t("document.restoreStarted", { version: version.version }));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.documentStatus(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentVersions(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentContent(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.chunks(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentIndexEstimate(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentOCRReview(documentId) }),
      ]);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("document.restoreFailed"));
    } finally {
      setRestoring("");
    }
  }

  async function preview() {
    try {
      await openDocumentPreview(documentId);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("document.previewFailed"));
    }
  }

  const versionColumns: TableColumnsType<DocumentVersionView> = [
    {
      title: t("document.version"),
      key: "version",
      width: 280,
      render: (_, version) => (
        <Space size={8} wrap>
          <Typography.Text strong>v{version.version}</Typography.Text>
          {version.current && <Tag color="green">{t("document.current")}</Tag>}
          <DocumentStatusBadge status={version.current ? "ACTIVE" : version.status} />
        </Space>
      ),
    },
    { title: t("document.size"), key: "size", width: 110, render: (_, version) => formatSize(version.sizeBytes) },
    { title: t("common.createdAt"), key: "createdAt", width: 190, render: (_, version) => formatTime(version.createdAt) },
    {
      title: t("common.actions"),
      key: "actions",
      width: 180,
      render: (_, version) => canWrite && !version.current && version.restorable
        ? <Button size="small" loading={restoring === version.id} onClick={() => void activate(version)}>{t("document.restore")}</Button>
        : null,
    },
  ];

  const chunkItems = chunks.data?.pages.flatMap((page) => page.items) ?? [];
  const hasFaqChunks = chunkItems.some(isFaqChunk);
  const currentVersion = versions.data?.items.find((version) => version.current);
  const supportsOcrReview = isVisualPagedDocument(data.document.filename, data.document.mimeType);

  function openOcrReview(page?: number) {
    setOcrReviewPage(page);
    setOcrReviewOpen(true);
  }

  return (
    <div className="page">
      <PageHeader
        breadcrumbs={[
          { title: t("knowledgeBase.title"), to: "/knowledge-bases" },
          ...(from ? [{ title: t("knowledgeBase.tabs.documents"), to: `/knowledge-bases/${encodeURIComponent(from)}` }] : []),
          { title: data.document.filename },
        ]}
        title={data.document.filename}
        description={[currentVersion ? `v${currentVersion.version}` : "", documentStatusLabel(t, data.version.status)].filter(Boolean).join(" · ")}
        extra={(
          <Space wrap size={8}>
            <Button shape="round" icon={<ArrowLeftOutlined />} onClick={back}>{t("common.back")}</Button>
            {canWrite && <Button shape="round" icon={<ReloadOutlined />} loading={reparsing} onClick={() => void reparse()}>{t("document.reparse")}</Button>}
            {supportsOcrReview && data.version.status !== "CANCELLED" && (
              <Button shape="round" icon={<EyeOutlined />} onClick={() => openOcrReview()}>
                {t("ocrReview.button")}
              </Button>
            )}
            {data.previewable && <Button shape="round" icon={<FileSearchOutlined />} onClick={() => void preview()}>{t("document.original")}</Button>}
          </Space>
        )}
      />

      <Card className="detail-card" title={t("document.status")}>
        <Space size={8} wrap>
          <DocumentStatusBadge status={data.version.status} />
          {(data.tags ?? []).map((tag) => (
            <Tag key={tag.id} color={tag.name.trim().toLowerCase() === "faq" ? "purple" : "blue"}>
              {tag.name}
            </Tag>
          ))}
          {!data.contentReady && data.version.status !== "FAILED" && (
            <Typography.Text type="secondary">{t("document.processing")}</Typography.Text>
          )}
        </Space>
        {!data.contentReady && (
          <Alert
            className="settings-alert"
            type={data.version.status === "FAILED" ? "error" : "info"}
            showIcon
            title={data.version.status === "FAILED" ? documentFailureText(t, data.version.errorCode) : t("document.processing")}
            action={canWrite && data.version.status === "FAILED" ? (
              <Button size="small" loading={reparsing} onClick={() => void reparse()}>
                {t("document.reparse")}
              </Button>
            ) : undefined}
          />
        )}
        <Collapse
          ghost
          items={[{
            key: "detail",
            label: t("document.stages"),
            children: (
              <ol className="stage-list">
                {data.stages.map((stage) => (
                  <li key={stage.stage}>
                    <span className="stage-name">{documentStageLabel(t, stage.stage)}</span>
                    <StatusBadge status={stage.status} />
                    <span className="stage-attempts">{t("document.attempts", { count: stage.attempts })}</span>
                    {stage.errorCode && <Typography.Text type="danger">{t("document.errorCode")}: {stage.errorCode}</Typography.Text>}
                  </li>
                ))}
              </ol>
            ),
          }]}
        />
      </Card>

      {focused.data && (
        <Card
          className="detail-card highlight"
          title={t("document.citation")}
          extra={<Tag>{t("document.revisionTag", { revision: focused.data.chunkRevision || focused.data.currentRevision || 1 })}</Tag>}
        >
          {focused.data.chunkRevision > 0 && focused.data.currentRevision > 0 && focused.data.chunkRevision !== focused.data.currentRevision && (
            <Alert
              type="info"
              showIcon
              style={{ marginBottom: 12 }}
              title={t("document.historicalRevisionHint", {
                shown: focused.data.chunkRevision,
                current: focused.data.currentRevision,
              })}
            />
          )}
          <Typography.Text type="secondary">
            {focused.data.headingPath || t("document.noHeading")} · {t("document.position", { page: focused.data.pageNumber })} · {focused.data.sourcePath || t("document.noSource")}
          </Typography.Text>
          <Typography.Paragraph className="quote">{focused.data.content}</Typography.Paragraph>
        </Card>
      )}
      {focused.error && <Alert type="warning" showIcon title={t("document.citationLoadFailed")} />}

      <IndexCoverageCard
        documentId={documentId}
        knowledgeBaseId={data.document.knowledgeBaseId}
        canWrite={canWrite}
        onOpenPageReview={supportsOcrReview ? openOcrReview : undefined}
      />

      <Card className="detail-card" title={t("document.versions")} extra={<Tag>{versions.data?.items.length ?? 0}</Tag>}>
        {versions.isLoading && <LoadingBlock />}
        {versions.error && <QueryFallback error={versions.error} retry={() => void versions.refetch()} />}
        {versions.data && (
          <Table<DocumentVersionView>
            rowKey="id"
            size="small"
            pagination={false}
            columns={versionColumns}
            dataSource={versions.data.items}
            scroll={{ x: 760 }}
          />
        )}
      </Card>

      {contentReady && (
        <>
          <Card
            className="detail-card"
            title={t("document.content")}
            extra={contentOpen && content.data ? <Tag>{t("document.blockCount", { count: content.data.blocks.length })}</Tag> : undefined}
          >
            {!contentOpen ? (
              <Space orientation="vertical" size={8}>
                <Typography.Text type="secondary">{t("document.contentLazyHint")}</Typography.Text>
                <Button onClick={() => setContentOpen(true)}>{t("document.loadContent")}</Button>
              </Space>
            ) : (
              <>
                {content.isLoading && <LoadingBlock />}
                {content.error && <QueryFallback error={content.error} retry={() => void content.refetch()} />}
                {content.data && (
                  <>
                    {content.data.title && (
                      <Typography.Paragraph type="secondary">
                        {t("document.title")}: {content.data.title} · {t("document.language")}: {content.data.language || t("document.unknown")}
                      </Typography.Paragraph>
                    )}
                    {content.data.truncated && (
                      <Alert
                        type="warning"
                        showIcon
                        title={t("document.truncatedWarning", {
                          indexedRows: content.data.indexedRows ?? 0,
                          totalRows: content.data.totalRows ?? 0,
                          indexedSheets: content.data.indexedSheets ?? 0,
                          totalSheets: content.data.totalSheets ?? 0,
                        })}
                        className="settings-alert"
                      />
                    )}
                    {((content.data.totalRows ?? 0) > 0 || (content.data.totalSheets ?? 0) > 0) && (
                      <Typography.Paragraph type="secondary">
                        {t("document.parseStats", {
                          indexedRows: content.data.indexedRows ?? 0,
                          totalRows: content.data.totalRows ?? 0,
                          indexedSheets: content.data.indexedSheets ?? 0,
                          totalSheets: content.data.totalSheets ?? 0,
                        })}
                        {content.data.truncated ? ` · ${t("document.truncatedHint")}` : ""}
                      </Typography.Paragraph>
                    )}
                    <div className="blocks">
                      {content.data.blocks.slice(0, visibleBlocks).map((block) => (
                        <div className="block" key={block.blockId}>
                          <Typography.Text type="secondary">
                            {block.headingPath || t("document.noHeading")} · {t("document.position", { page: block.pageNumber })} · {t(`document.blockKinds.${block.kind}`, { defaultValue: block.kind })}
                          </Typography.Text>
                          <Typography.Paragraph>{block.text}</Typography.Paragraph>
                        </div>
                      ))}
                    </div>
                    {content.data.blocks.length > visibleBlocks && (
                      <Flex justify="center" className="load-more">
                        <Button
                          onClick={() => startTransition(() => setVisibleBlocks((current) => Math.min(current + 40, content.data!.blocks.length)))}
                        >
                          {t("document.loadMoreBlocks", { shown: visibleBlocks, total: content.data.blocks.length })}
                        </Button>
                      </Flex>
                    )}
                  </>
                )}
              </>
            )}
          </Card>

          <Card
            className="detail-card"
            title={hasFaqChunks ? t("document.faqEntries") : t("document.chunks")}
            extra={(
              <Space size={6} wrap>
                {hasFaqChunks && (
                  <>
                    <Button
                      size="small"
                      icon={<DownloadOutlined />}
                      loading={exportingFaq === "csv"}
                      onClick={() => void exportFaq("csv")}
                      data-testid="export-faq-csv-btn"
                    >
                      {t("document.exportFaqCsv")}
                    </Button>
                    <Button
                      size="small"
                      icon={<DownloadOutlined />}
                      loading={exportingFaq === "md"}
                      onClick={() => void exportFaq("md")}
                      data-testid="export-faq-md-btn"
                    >
                      {t("document.exportFaqMd")}
                    </Button>
                  </>
                )}
                <Tag className="tabular-nums">{t("document.chunkCount", { count: chunkItems.length })}</Tag>
              </Space>
            )}
          >
            {hasFaqTag(data.tags) && !chunks.isLoading && chunkItems.length > 0 && !hasFaqChunks && (
              <Alert
                type="info"
                showIcon
                style={{ marginBottom: 12 }}
                title={t("document.faqReparseHint")}
                action={canWrite ? (
                  <Button size="small" loading={reparsing} onClick={() => void reparse()}>
                    {t("document.reparse")}
                  </Button>
                ) : undefined}
              />
            )}
            {chunks.isLoading && <LoadingBlock variant="list" />}
            {chunks.error && <QueryFallback error={chunks.error} retry={() => void chunks.refetch()} />}
            {!chunks.isLoading && chunkItems.length === 0 && <Alert type="info" showIcon title={t("document.noChunks")} />}
            {chunkItems.length > 0 && (
              <ul className="chunk-list">
                {chunkItems.map((chunk) => {
                  const isParent = chunk.parentId === "";
                  const rev = chunk.currentRevision || chunk.chunkRevision || 1;
                  const faqParsed = isFaqChunk(chunk) ? parseFaqChunkContent(chunk.content, chunk.headingPath, chunk.sourcePath) : null;
                  const itemClass = [
                    "chunk",
                    isParent ? "chunk-parent" : "chunk-child",
                    chunk.chunkId === chunkId ? "focused" : "",
                  ].filter(Boolean).join(" ");
                  return (
                    <li key={chunk.chunkId} className={itemClass}>
                      <div className="chunk-body" style={{ width: "100%" }}>
                        <Flex justify="space-between" align="center" gap={8} wrap="wrap">
                          <Space size={8} wrap className="chunk-meta-row">
                            <span className="chunk-ordinal">#{chunk.ordinal}</span>
                            {faqParsed && <Tag color="purple">{t("document.faqBadge")}</Tag>}
                            <Typography.Text type="secondary">
                              {faqParsed
                                ? (faqParsed.category || chunk.sourcePath)
                                : `${t("document.position", { page: chunk.pageNumber })} · ${chunk.headingPath || t("document.noHeading")}`}
                            </Typography.Text>
                            <Tag color={isParent ? undefined : rev > 1 ? "blue" : undefined} className="tabular-nums">
                              {t("document.revisionTag", { revision: rev })}
                            </Tag>
                            {isParent && (
                              <Tag>{t("document.chunkKindParent", { defaultValue: "父结构块" })}</Tag>
                            )}
                          </Space>
                          <Space size={4}>
                            {!isParent && (
                              <Button size="small" icon={<HistoryOutlined />} onClick={() => setHistoryChunk(chunk)}>
                                {t("document.revisionHistory")}
                              </Button>
                            )}
                            {canWrite && chunk.editable && (
                              <Button size="small" icon={<EditOutlined />} onClick={() => openEditModal(chunk)}>
                                {t("document.editChunk")}
                              </Button>
                            )}
                          </Space>
                        </Flex>
                        {faqParsed ? (
                          <div style={{ marginTop: 8 }}>
                            <Typography.Text strong style={{ display: "block", marginBottom: 4 }}>
                              {`Q: ${faqParsed.question}`}
                            </Typography.Text>
                            {(faqParsed.similarQuestions || faqParsed.keywords) && (
                              <Space size={6} wrap style={{ marginBottom: 6 }}>
                                {faqParsed.similarQuestions && (
                                  <Typography.Text type="secondary" style={{ fontSize: "0.85em" }}>
                                    {`${t("document.faqSimilarQuestions")}: ${faqParsed.similarQuestions}`}
                                  </Typography.Text>
                                )}
                                {faqParsed.keywords && (
                                  <Typography.Text type="secondary" style={{ fontSize: "0.85em" }}>
                                    {`${t("document.faqKeywords")}: ${faqParsed.keywords}`}
                                  </Typography.Text>
                                )}
                              </Space>
                            )}
                            <Typography.Paragraph className="chunk-text" style={{ marginBottom: 0 }}>
                              {faqParsed.answer}
                            </Typography.Paragraph>
                          </div>
                        ) : (
                          <Typography.Paragraph className="chunk-text">{chunk.content}</Typography.Paragraph>
                        )}
                      </div>
                    </li>
                  );
                })}
              </ul>
            )}
            {chunks.hasNextPage && (
              <Flex justify="center" className="load-more">
                <Button loading={chunks.isFetchingNextPage} onClick={() => void chunks.fetchNextPage()}>{t("document.loadMore")}</Button>
              </Flex>
            )}
          </Card>
          <Modal
            open={Boolean(editingChunk)}
            title={editingChunk ? t("document.editChunkTitle", { ordinal: editingChunk.ordinal }) : undefined}
            cancelText={t("common.cancel")}
            onCancel={closeEditModal}
            onOk={() => void saveChunkEdit()}
            okText={t("document.saveRevision")}
            confirmLoading={savingEdit}
            okButtonProps={{
              disabled: !editingChunk || !editContent.trim() || editContent === editingChunk.content || overEditLimit,
            }}
          >
            <Space orientation="vertical" size={12} style={{ width: "100%" }}>
              {editingChunk && (
                <div className="chunk-edit-hint">
                  {t("document.chunkEditImpactHint", {
                    defaultValue: "保存将生成不可变修订 r{{next}}，仅对当前片段重新向量化并标记知识页/图谱待更新，不影响其他片段。",
                    next: (editingChunk.currentRevision || 1) + 1,
                  })}
                </div>
              )}
              <div>
                <Flex justify="space-between" align="center" gap={8} style={{ marginBottom: 4 }}>
                  <label htmlFor="chunk-edit-content" className="login-field-label">{t("document.chunkContent")}</label>
                  <span className={editByteLength > maxEditBytes ? "chunk-edit-meter chunk-edit-meter-over" : "chunk-edit-meter"}>
                    {`${editByteLength} / 64 KB`}
                  </span>
                </Flex>
                <Input.TextArea
                  id="chunk-edit-content"
                  aria-label={t("document.chunkContent")}
                  rows={6}
                  value={editContent}
                  onChange={(event) => setEditContent(event.target.value)}
                />
              </div>
              <div>
                <Flex justify="space-between" align="center" gap={8} style={{ marginBottom: 4 }}>
                  <label htmlFor="chunk-edit-reason" className="login-field-label">{t("document.editReason")}</label>
                  <span className={editReasonRunes > maxEditReasonRunes ? "chunk-edit-meter chunk-edit-meter-over" : "chunk-edit-meter"}>
                    {`${editReasonRunes} / 500`}
                  </span>
                </Flex>
                <Input
                  id="chunk-edit-reason"
                  aria-label={t("document.editReason")}
                  placeholder={t("document.editReasonPlaceholder")}
                  value={editReason}
                  onChange={(event) => setEditReason(event.target.value)}
                />
              </div>
            </Space>
          </Modal>
          <Drawer
            open={Boolean(historyChunk)}
            placement="right"
            size={520}
            title={historyChunk ? `${t("document.revisionHistory")} · #${historyChunk.ordinal}` : t("document.revisionHistory")}
            onClose={() => setHistoryChunk(null)}
          >
            {chunkRevisions.isLoading && <LoadingBlock variant="list" />}
            {chunkRevisions.error && <QueryFallback error={chunkRevisions.error} retry={() => void chunkRevisions.refetch()} />}
            {!chunkRevisions.isLoading && !chunkRevisions.error && (chunkRevisions.data?.items?.length ?? 0) === 0 && (
              <Alert type="info" showIcon title={t("document.noRevisions")} />
            )}
            {(chunkRevisions.data?.items?.length ?? 0) > 0 && (
              <ul className="revision-list">
                {(chunkRevisions.data?.items ?? []).map((item) => (
                  <li key={item.id}>
                    <div className={item.current ? "revision-entry current" : "revision-entry"}>
                      <Space orientation="vertical" size={6} style={{ width: "100%" }}>
                        <Flex justify="space-between" align="flex-start" gap={8} wrap="nowrap">
                          <Space size={6} wrap style={{ flex: 1, minWidth: 0 }}>
                            <Tag color={item.current ? "green" : undefined} className="tabular-nums">
                              {item.current
                                ? t("document.currentRevisionTag", { revision: item.revision })
                                : t("document.revisionTag", { revision: item.revision })}
                            </Tag>
                            {item.editor && (
                              <Typography.Text type="secondary">
                                {t("document.editorLabel")}: {item.editor}
                              </Typography.Text>
                            )}
                            <Typography.Text type="secondary" className="tabular-nums">{formatTime(item.createdAt)}</Typography.Text>
                          </Space>
                          <Button
                            size="small"
                            type="text"
                            style={{ flexShrink: 0 }}
                            icon={<CopyOutlined />}
                            aria-label={`${t("document.copyContent", { defaultValue: "复制内容" })} r${item.revision}`}
                            onClick={() => void copyRevisionContent(item.content)}
                          >
                            {t("document.copyContent", { defaultValue: "复制内容" })}
                          </Button>
                        </Flex>
                        {item.reason && <div className="revision-reason">{item.reason}</div>}
                        <Typography.Paragraph className="chunk-text" style={{ marginBottom: 0 }}>
                          {item.content}
                        </Typography.Paragraph>
                      </Space>
                    </div>
                  </li>
                ))}
              </ul>
            )}
          </Drawer>
        </>
      )}
      {!data.contentReady && data.version.status !== "FAILED" && (
        <Card className="detail-card">
          <Flex align="center" gap={8}><SyncOutlined spin /> <Typography.Text type="secondary">{t("document.processing")}</Typography.Text></Flex>
        </Card>
      )}
      <OcrReviewDrawer
        open={ocrReviewOpen}
        onClose={() => setOcrReviewOpen(false)}
        documentId={documentId}
        initialPage={ocrReviewPage}
        canWrite={canWrite}
        onEditChunk={(chunk) => openEditModal(chunk)}
        onShowRevisions={(chunk) => setHistoryChunk(chunk)}
      />
    </div>
  );
}

function isVisualPagedDocument(filename?: string, mimeType?: string): boolean {
  const name = (filename ?? "").toLowerCase().trim();
  const mime = (mimeType ?? "").toLowerCase().trim();
  return (
    name.endsWith(".pdf")
    || name.endsWith(".pptx")
    || name.endsWith(".png")
    || name.endsWith(".jpg")
    || name.endsWith(".jpeg")
    || name.endsWith(".webp")
    || name.endsWith(".bmp")
    || mime === "application/pdf"
    || mime === "application/vnd.openxmlformats-officedocument.presentationml.presentation"
    || mime.startsWith("image/")
  );
}
