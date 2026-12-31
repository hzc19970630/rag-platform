import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api, fetchDocumentPageImage } from "../../api/client";
import type { ChunkView, DocumentOCRReview } from "../../api/types";
import { OcrReviewDrawer } from "./OcrReviewDrawer";

const reviewData = vi.fn<() => DocumentOCRReview>();

vi.mock("../../api/hooks", () => ({
  queryKeys: {
    documentStatus: (id: string) => ["documents", id, "status"],
    documentVersions: (id: string) => ["documents", id, "versions"],
    chunks: (id: string) => ["documents", id, "chunks"],
    documentOCRReview: (id: string) => ["documents", id, "ocr-review"],
  },
  useDocumentStatus: () => ({
    data: {
      contentReady: true,
      version: { id: "ver-1", status: "EVIDENCE_READY" },
    },
  }),
  useDocumentOCRReview: (_docId: string, enabled: boolean) => ({
    data: enabled ? reviewData() : undefined,
    isLoading: false,
    error: null,
    refetch: vi.fn(),
  }),
}));

vi.mock("../../api/client", () => ({
  api: vi.fn(),
  fetchDocumentPageImage: vi.fn(),
  LONG_REQUEST_TIMEOUT_MS: 120_000,
}));

function wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return (
    <QueryClientProvider client={client}>
      <App>{children}</App>
    </QueryClientProvider>
  );
}

const chunkSample: ChunkView = {
  chunkId: "chunk-1",
  documentId: "doc-1",
  documentVersionId: "ver-1",
  knowledgeBaseId: "kb-1",
  parentId: "parent-1",
  ordinal: 1,
  content: "Page 1 indexed passage content",
  contentHash: "h1",
  headingPath: "Scan",
  pageNumber: 1,
  sourcePath: "pdf:1",
  startOffset: 0,
  endOffset: 30,
  status: "EVIDENCE_READY",
  currentRevision: 1,
  chunkRevision: 1,
  editable: true,
};

function reviewFixture(): DocumentOCRReview {
  return {
    documentId: "doc-1",
    documentVersionId: "ver-1",
    filename: "scan.pdf",
    mimeType: "application/pdf",
    versionStatus: "EVIDENCE_READY",
    renderable: true,
    totalPages: 2,
    activeVisionModel: "qwen4-max",
    pages: [
      {
        page: 1,
        source: "ocr",
        model: "qwen4-max",
        renderable: true,
        ocrText: "Page 1 cached OCR text",
        ocrModel: "qwen4-max",
        chunks: [chunkSample],
      },
      {
        page: 2,
        source: "media_skipped",
        reason: "ocr_timeout",
        renderable: true,
        ocrText: "",
        chunks: [],
      },
    ],
  };
}

describe("OcrReviewDrawer", () => {
  beforeEach(() => {
    reviewData.mockReturnValue(reviewFixture());
    vi.mocked(api).mockReset();
    vi.mocked(fetchDocumentPageImage).mockReset();
    vi.mocked(fetchDocumentPageImage).mockResolvedValue(new Blob(["jpeg"], { type: "image/jpeg" }));
    vi.stubGlobal("URL", {
      ...URL,
      createObjectURL: vi.fn(() => "blob:page-preview"),
      revokeObjectURL: vi.fn(),
    });
  });

  it("renders side-by-side page image, OCR transcript, editable chunks, and retries a skipped page", async () => {
    const onEditChunk = vi.fn();
    const onShowRevisions = vi.fn();
    vi.mocked(api).mockResolvedValue({
      documentId: "doc-1",
      documentVersionId: "ver-2",
      pipelineId: "pipe-2",
      page: 2,
      model: "qwen4-max",
      ocrText: "Recovered page 2 vision text",
      versionStatus: "STORED",
    });

    render(
      <OcrReviewDrawer
        open
        onClose={vi.fn()}
        documentId="doc-1"
        initialPage={1}
        canWrite
        onEditChunk={onEditChunk}
        onShowRevisions={onShowRevisions}
      />,
      { wrapper },
    );

    expect(await screen.findByText("Page 1 cached OCR text")).toBeInTheDocument();
    expect(screen.getByText("Page 1 indexed passage content")).toBeInTheDocument();
    await waitFor(() => expect(fetchDocumentPageImage).toHaveBeenCalledWith("doc-1", 1, expect.any(AbortSignal)));

    // Copy OCR transcript falls back cleanly even when navigator.clipboard is absent (plain HTTP LAN).
    Object.defineProperty(document, "execCommand", { value: vi.fn().mockReturnValue(true), configurable: true });
    vi.stubGlobal("navigator", { ...navigator, clipboard: undefined });
    fireEvent.click(screen.getByRole("button", { name: /复制识别文本/ }));
    expect(await screen.findByText("已复制识别文本")).toBeInTheDocument();

    // Triggering chunk edit / history delegates cleanly to parent callbacks.
    fireEvent.click(screen.getByRole("button", { name: /编辑片段/ }));
    expect(onEditChunk).toHaveBeenCalledWith(chunkSample);
    fireEvent.click(screen.getByRole("button", { name: /修订记录/ }));
    expect(onShowRevisions).toHaveBeenCalledWith(chunkSample);

    // Switching away from initialPage stays on page 2 (must not snap back to initialPage=1).
    fireEvent.click(screen.getByRole("option", { name: /第 2 页/ }));
    await waitFor(() => expect(fetchDocumentPageImage).toHaveBeenCalledWith("doc-1", 2, expect.any(AbortSignal)));
    expect(screen.getAllByText(/单页识别超时/).length).toBeGreaterThanOrEqual(2);

    fireEvent.click(screen.getByRole("button", { name: /重跑本页 OCR/ }));
    await waitFor(() =>
      expect(api).toHaveBeenCalledWith("/documents/doc-1/pages/2/ocr-retry", {
        method: "POST",
        timeoutMs: 120_000,
      }),
    );
    expect(await screen.findByText("Recovered page 2 vision text")).toBeInTheDocument();
  });

  it("does not trigger a redundant ocr-review invalidation double-fetch when opening", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const invalidateSpy = vi.spyOn(client, "invalidateQueries");
    render(
      <QueryClientProvider client={client}>
        <App>
          <OcrReviewDrawer
            open
            onClose={vi.fn()}
            documentId="doc-1"
            initialPage={1}
            canWrite
            onEditChunk={vi.fn()}
            onShowRevisions={vi.fn()}
          />
        </App>
      </QueryClientProvider>,
    );

    expect(await screen.findByText("Page 1 cached OCR text")).toBeInTheDocument();
    expect(invalidateSpy).not.toHaveBeenCalledWith({
      queryKey: ["documents", "doc-1", "ocr-review"],
    });
  });
});
