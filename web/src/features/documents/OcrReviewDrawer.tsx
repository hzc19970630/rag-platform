import {
  CopyOutlined,
  EditOutlined,
  HistoryOutlined,
  LeftOutlined,
  RedoOutlined,
  RightOutlined,
  ZoomInOutlined,
  ZoomOutOutlined,
} from "@ant-design/icons";
import { Alert, App, Button, Drawer, Empty, Flex, Segmented, Space, Spin, Tag, Typography } from "antd";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useQueryClient } from "@tanstack/react-query";
import { api, fetchDocumentPageImage, LONG_REQUEST_TIMEOUT_MS } from "../../api/client";
import { queryKeys, useDocumentOCRReview, useDocumentStatus } from "../../api/hooks";
import type { ChunkView, OCRPageRetryResult, OCRReviewPage } from "../../api/types";
import { QueryFallback } from "../../components/QueryFallback";
import { copyTextToClipboard } from "../../utils/clipboard";
import { ocrSkipReasonLabel } from "../../utils/enums";

type PageFilter = "all" | "ocr" | "skipped";

function pageSourceTone(source: string): string {
  switch (source) {
    case "ocr":
      return "blue";
    case "text":
      return "green";
    case "chart":
      return "cyan";
    default:
      return "orange";
  }
}

export function OcrReviewDrawer({
  open,
  onClose,
  documentId,
  initialPage,
  canWrite,
  onEditChunk,
  onShowRevisions,
}: {
  open: boolean;
  onClose: () => void;
  documentId: string;
  initialPage?: number;
  canWrite: boolean;
  onEditChunk: (chunk: ChunkView) => void;
  onShowRevisions: (chunk: ChunkView) => void;
}) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();

  const status = useDocumentStatus(documentId);
  const review = useDocumentOCRReview(documentId, open);
  const [filter, setFilter] = useState<PageFilter>("all");
  const [selectedPage, setSelectedPage] = useState<number>(initialPage || 1);
  const [zoomActual, setZoomActual] = useState(false);
  const [retryingPage, setRetryingPage] = useState<number | null>(null);
  const [freshRetries, setFreshRetries] = useState<Record<number, { text: string; model: string }>>({});
  const [imageUrl, setImageUrl] = useState("");
  const [imageLoading, setImageLoading] = useState(false);
  const [imageError, setImageError] = useState(false);

  const pages = review.data?.pages ?? [];
  const ocrPages = pages.filter((p) => p.source === "ocr");
  const skippedPages = pages.filter((p) => p.source === "media_skipped");

  const filteredPages = pages.filter((p) => {
    if (filter === "ocr") return p.source === "ocr";
    if (filter === "skipped") return p.source === "media_skipped";
    return true;
  });

  useEffect(() => {
    if (!open) return;
    setFilter("all");
    if (initialPage && initialPage > 0) {
      setSelectedPage(initialPage);
    } else {
      setSelectedPage((prev) => (prev > 0 ? prev : 1));
    }
  }, [open, initialPage]);

  useEffect(() => {
    if (!open || filteredPages.length === 0) return;
    if (!filteredPages.some((p) => p.page === selectedPage)) {
      setSelectedPage(filteredPages[0].page);
    }
  }, [open, filteredPages, selectedPage]);

  // Reset local retry preview state when switching documents.
  useEffect(() => {
    setFreshRetries({});
    setFilter("all");
    setZoomActual(false);
  }, [documentId]);

  // Refresh OCR review automatically when the document version finishes rebuilding,
  // without triggering a redundant double-fetch when the drawer first opens.
  const currentVersionId = status.data?.version.id ?? "";
  const currentVersionStatus = status.data?.version.status ?? "";
  const lastVersionSigRef = useRef<string | null>(null);
  useEffect(() => {
    if (!open || !documentId || !currentVersionId) {
      lastVersionSigRef.current = null;
      return;
    }
    const nextSig = `${documentId}:${currentVersionId}:${currentVersionStatus}`;
    if (lastVersionSigRef.current === null) {
      lastVersionSigRef.current = nextSig;
      return;
    }
    if (lastVersionSigRef.current !== nextSig) {
      lastVersionSigRef.current = nextSig;
      void queryClient.invalidateQueries({ queryKey: queryKeys.documentOCRReview(documentId) });
    }
  }, [open, documentId, currentVersionId, currentVersionStatus, queryClient]);

  const activePage: OCRReviewPage | undefined =
    filteredPages.find((p) => p.page === selectedPage)
    ?? filteredPages[0]
    ?? pages.find((p) => p.page === selectedPage)
    ?? pages[0];

  const activePageNumber = activePage?.page ?? 0;
  const activePageRenderable = Boolean(activePage?.renderable);
  const reviewVersionId = review.data?.documentVersionId ?? "";

  useEffect(() => {
    if (!open || !documentId || activePageNumber <= 0 || !activePageRenderable) {
      setImageUrl("");
      setImageError(false);
      setImageLoading(false);
      return;
    }
    const controller = new AbortController();
    let createdUrl = "";
    setImageLoading(true);
    setImageError(false);
    fetchDocumentPageImage(documentId, activePageNumber, controller.signal)
      .then((blob) => {
        if (controller.signal.aborted) return;
        createdUrl = URL.createObjectURL(blob);
        setImageUrl(createdUrl);
        setImageLoading(false);
      })
      .catch(() => {
        if (controller.signal.aborted) return;
        setImageUrl("");
        setImageError(true);
        setImageLoading(false);
      });
    return () => {
      controller.abort();
      if (createdUrl) URL.revokeObjectURL(createdUrl);
    };
  }, [open, documentId, activePageNumber, activePageRenderable, reviewVersionId]);

  const activeIdx = filteredPages.findIndex((p) => p.page === activePageNumber);
  const isRebuilding = Boolean(
    status.data && !status.data.contentReady && status.data.version.status !== "FAILED" && status.data.version.status !== "CANCELLED",
  );

  async function retryPage(pageNumber: number) {
    if (!documentId || retryingPage !== null) return;
    setRetryingPage(pageNumber);
    try {
      const result = await api<OCRPageRetryResult>(
        `/documents/${encodeURIComponent(documentId)}/pages/${encodeURIComponent(String(pageNumber))}/ocr-retry`,
        { method: "POST", timeoutMs: LONG_REQUEST_TIMEOUT_MS },
      );
      setFreshRetries((prev) => ({
        ...prev,
        [pageNumber]: { text: result.ocrText, model: result.model },
      }));
      message.success(t("ocrReview.retrySuccess", { page: pageNumber }));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.documentStatus(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentVersions(documentId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.chunks(documentId) }),
        queryClient.invalidateQueries({ queryKey: ["document-index-estimate", documentId] }),
        queryClient.invalidateQueries({ queryKey: queryKeys.documentOCRReview(documentId) }),
      ]);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ocrReview.retryFailed"));
    } finally {
      setRetryingPage(null);
    }
  }

  async function copyText(text: string) {
    const ok = await copyTextToClipboard(text);
    if (ok) {
      message.success(t("ocrReview.ocrCopied"));
    } else {
      message.error(t("document.copyFailed"));
    }
  }

  const freshRetry = activePage ? freshRetries[activePage.page] : undefined;
  const displayedOcrText = freshRetry ? freshRetry.text : (activePage?.ocrText ?? "");
  const displayedOcrModel = freshRetry?.model || activePage?.ocrModel || activePage?.model || "";
  const canRetryCurrent = Boolean(
    canWrite
    && activePage
    && review.data?.activeVisionModel
    && activePage.renderable
    && !isRebuilding
    && activePage.source !== "text",
  );

  return (
    <Drawer
      rootClassName="ocr-review-drawer"
      open={open}
      placement="right"
      size={1140}
      styles={{ wrapper: { maxWidth: "100vw" } }}
      onClose={onClose}
      title={review.data ? `${t("ocrReview.title")} · ${review.data.filename}` : t("ocrReview.title")}
    >
      <Typography.Text type="secondary">{t("ocrReview.subtitle")}</Typography.Text>

      {isRebuilding && (
        <Alert
          type="info"
          showIcon
          title={t("ocrReview.reprocessingHint", { status: status.data?.version.status ?? "PARSING" })}
        />
      )}

      {review.isLoading && (
        <Flex justify="center" align="center" style={{ padding: 48 }}>
          <Spin />
        </Flex>
      )}
      {review.error && <QueryFallback error={review.error} retry={() => void review.refetch()} />}

      {review.data && (
        <>
          <div className="ocr-review-summary">
            <Space wrap size={8}>
              <Tag className="tabular-nums">
                {t("ocrReview.summary", {
                  total: review.data.totalPages || pages.length,
                  ocr: ocrPages.length,
                  skipped: skippedPages.length,
                })}
              </Tag>
              {review.data.activeVisionModel ? (
                <Tag color="blue">{t("ocrReview.activeModel", { model: review.data.activeVisionModel })}</Tag>
              ) : (
                <Tag color="warning">{t("ocrReview.noActiveModel")}</Tag>
              )}
            </Space>
            <Segmented<PageFilter>
              size="small"
              value={filter}
              onChange={(value) => setFilter(value)}
              options={[
                { label: t("ocrReview.filterAll", { count: pages.length }), value: "all" },
                { label: t("ocrReview.filterOcr", { count: ocrPages.length }), value: "ocr" },
                { label: t("ocrReview.filterSkipped", { count: skippedPages.length }), value: "skipped" },
              ]}
            />
          </div>

          {!review.data.renderable && pages.length === 0 && (
            <Alert type="info" showIcon title={t("ocrReview.noVisualPages")} />
          )}

          {pages.length > 0 && filteredPages.length === 0 && (
            <Empty description={t("ocrReview.emptyPages")} />
          )}

          {filteredPages.length > 0 && activePage && (
            <div className="ocr-review-layout">
              <div className="ocr-review-sidebar" role="listbox" aria-label={t("ocrReview.title")}>
                {filteredPages.map((page) => {
                  const isActive = page.page === activePage.page;
                  return (
                    <button
                      key={page.page}
                      type="button"
                      role="option"
                      aria-selected={isActive}
                      className={isActive ? "ocr-review-page-btn active" : "ocr-review-page-btn"}
                      onClick={() => setSelectedPage(page.page)}
                    >
                      <Flex justify="space-between" align="center" gap={6}>
                        <Typography.Text strong className="tabular-nums">
                          {t("ocrReview.pageNumber", { page: page.page })}
                        </Typography.Text>
                        <Tag color={pageSourceTone(page.source)} style={{ marginInlineEnd: 0 }}>
                          {t(`indexCoverage.pageSource_${page.source}`)}
                        </Tag>
                      </Flex>
                      {page.source === "media_skipped" && (
                        <span className="ocr-review-page-reason">
                          {ocrSkipReasonLabel(t, page.reason)}
                        </span>
                      )}
                      <Flex justify="space-between" align="center" gap={6}>
                        <Typography.Text type="secondary" style={{ fontSize: "0.74rem" }}>
                          {t("ocrReview.chunkCount", { count: page.chunks.length })}
                        </Typography.Text>
                        {freshRetries[page.page] && (
                          <Tag color="green" style={{ marginInlineEnd: 0 }}>{t("ocrReview.freshRetryTag")}</Tag>
                        )}
                      </Flex>
                    </button>
                  );
                })}
              </div>

              <div className="ocr-review-workspace">
                <div className="ocr-review-toolbar">
                  <Space wrap size={8}>
                    <Typography.Text strong style={{ fontSize: "1rem" }} className="tabular-nums">
                      {t("ocrReview.pageNumber", { page: activePage.page })}
                    </Typography.Text>
                    <Tag color={pageSourceTone(activePage.source)}>
                      {t(`indexCoverage.pageSource_${activePage.source}`)}
                    </Tag>
                    {activePage.source === "media_skipped" && (
                      <Tag color="warning">{ocrSkipReasonLabel(t, activePage.reason)}</Tag>
                    )}
                    {displayedOcrModel && (
                      <Tag>{t("ocrReview.modelTag", { model: displayedOcrModel })}</Tag>
                    )}
                  </Space>

                  <Space wrap size={8}>
                    <Button
                      size="small"
                      icon={<LeftOutlined />}
                      disabled={activeIdx <= 0}
                      onClick={() => activeIdx > 0 && setSelectedPage(filteredPages[activeIdx - 1].page)}
                    >
                      {t("ocrReview.prevPage")}
                    </Button>
                    <Button
                      size="small"
                      icon={<RightOutlined />}
                      disabled={activeIdx < 0 || activeIdx >= filteredPages.length - 1}
                      onClick={() => activeIdx >= 0 && activeIdx < filteredPages.length - 1 && setSelectedPage(filteredPages[activeIdx + 1].page)}
                    >
                      {t("ocrReview.nextPage")}
                    </Button>
                    {activePage.renderable && (
                      <Button
                        size="small"
                        icon={zoomActual ? <ZoomOutOutlined /> : <ZoomInOutlined />}
                        onClick={() => setZoomActual((v) => !v)}
                      >
                        {zoomActual ? t("ocrReview.zoomFit") : t("ocrReview.zoomActual")}
                      </Button>
                    )}
                    {canRetryCurrent && (
                      <Button
                        type="primary"
                        size="small"
                        icon={<RedoOutlined />}
                        loading={retryingPage === activePage.page}
                        onClick={() => void retryPage(activePage.page)}
                      >
                        {retryingPage === activePage.page
                          ? t("ocrReview.retryingPage", { page: activePage.page })
                          : t("ocrReview.retryPage")}
                      </Button>
                    )}
                  </Space>
                </div>

                <div className="ocr-review-panes">
                  <div className="ocr-review-pane">
                    <Typography.Text strong>{t("ocrReview.originalPaneTitle")}</Typography.Text>
                    {!activePage.renderable ? (
                      <Alert type="info" showIcon title={t("ocrReview.notRenderablePage")} />
                    ) : imageLoading ? (
                      <div className="ocr-review-image-frame fit">
                        <Flex align="center" justify="center" style={{ minHeight: 280 }}>
                          <Spin />
                        </Flex>
                      </div>
                    ) : imageError || !imageUrl ? (
                      <Alert type="warning" showIcon title={t("ocrReview.imageLoadFailed")} />
                    ) : (
                      <div className={zoomActual ? "ocr-review-image-frame actual" : "ocr-review-image-frame fit"}>
                        <img src={imageUrl} alt={t("ocrReview.imageAlt", { page: activePage.page })} />
                      </div>
                    )}
                  </div>

                  <div className="ocr-review-pane">
                    <Flex justify="space-between" align="center" gap={8} wrap="wrap">
                      <Space size={6}>
                        <Typography.Text strong>{t("ocrReview.transcriptPaneTitle")}</Typography.Text>
                        {freshRetry && <Tag color="green">{t("ocrReview.freshRetryTag")}</Tag>}
                      </Space>
                      {displayedOcrText && (
                        <Button
                          size="small"
                          type="text"
                          icon={<CopyOutlined />}
                          onClick={() => void copyText(displayedOcrText)}
                        >
                          {t("ocrReview.copyOcr")}
                        </Button>
                      )}
                    </Flex>

                    {displayedOcrText ? (
                      <Typography.Paragraph className="ocr-review-transcript">
                        {displayedOcrText}
                      </Typography.Paragraph>
                    ) : (
                      <Alert
                        type={activePage.source === "media_skipped" ? "warning" : "info"}
                        showIcon
                        title={t("ocrReview.noOcrText")}
                        description={
                          activePage.source === "media_skipped"
                            ? t("ocrReview.noOcrSkippedHint", { reason: ocrSkipReasonLabel(t, activePage.reason) })
                            : t("ocrReview.noOcrTextLayerHint")
                        }
                      />
                    )}

                    <Typography.Text strong style={{ marginTop: 4 }}>
                      {t("ocrReview.chunksPaneTitle", { count: activePage.chunks.length })}
                    </Typography.Text>

                    {activePage.chunks.length === 0 ? (
                      <Alert type="info" showIcon title={t("ocrReview.noChunksForPage")} />
                    ) : (
                      <ul className="ocr-review-chunks chunk-list">
                        {activePage.chunks.map((chunk) => {
                          const rev = chunk.currentRevision || chunk.chunkRevision || 1;
                          return (
                            <li key={chunk.chunkId} className="chunk chunk-child">
                              <div className="chunk-body" style={{ width: "100%" }}>
                                <Flex justify="space-between" align="center" gap={8} wrap="wrap">
                                  <Space size={6} wrap className="chunk-meta-row">
                                    <span className="chunk-ordinal">#{chunk.ordinal}</span>
                                    <Tag color={rev > 1 ? "blue" : undefined} className="tabular-nums">
                                      {t("document.revisionTag", { revision: rev })}
                                    </Tag>
                                  </Space>
                                  <Space size={4}>
                                    <Button
                                      size="small"
                                      icon={<HistoryOutlined />}
                                      onClick={() => onShowRevisions(chunk)}
                                    >
                                      {t("document.revisionHistory")}
                                    </Button>
                                    {canWrite && chunk.editable && (
                                      <Button
                                        size="small"
                                        icon={<EditOutlined />}
                                        onClick={() => onEditChunk(chunk)}
                                      >
                                        {t("document.editChunk")}
                                      </Button>
                                    )}
                                  </Space>
                                </Flex>
                                <Typography.Paragraph className="chunk-text">
                                  {chunk.content}
                                </Typography.Paragraph>
                              </div>
                            </li>
                          );
                        })}
                      </ul>
                    )}
                  </div>
                </div>
              </div>
            </div>
          )}
        </>
      )}
    </Drawer>
  );
}
