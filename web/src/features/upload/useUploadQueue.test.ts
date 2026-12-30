import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  abortUploadSession,
  completeUploadSession,
  createUploadSession,
  refreshUploadPartURLs,
  uploadSessionPart,
} from "../../api/client";
import { createUploadJobs, resumeKey, summarizeJobs, useUploadQueue } from "./useUploadQueue";

vi.mock("../../api/client", () => ({
  createUploadSession: vi.fn(async (_kb: string, input: { filename: string; sizeBytes: number }) => ({
    id: `upl-${input.filename}`,
    knowledgeBaseId: "kb-1",
    documentId: `doc-${input.filename}`,
    filename: input.filename,
    sizeBytes: input.sizeBytes,
    partSize: input.sizeBytes,
    partCount: 1,
    transport: "proxy" as const,
    status: "pending",
    parts: [{ number: 1, sizeBytes: input.sizeBytes, uploaded: false }],
    expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    createdAt: new Date().toISOString(),
  })),
  getUploadSession: vi.fn(),
  refreshUploadPartURLs: vi.fn(),
  completeUploadSession: vi.fn(async () => ({})),
  abortUploadSession: vi.fn(async () => undefined),
  uploadSessionPart: vi.fn(async (_session: unknown, _part: unknown, _url: unknown, blob: Blob, onProgress?: (loaded: number, total: number) => void) => {
    await new Promise((resolve) => setTimeout(resolve, 5));
    onProgress?.(blob.size, blob.size);
  }),
}));

function makeFile(name: string, size: number, lastModified = 1_700_000_000_000): File {
  return new File([new Uint8Array(size)], name, { type: "text/plain", lastModified });
}

describe("upload queue helpers", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  it("creates queued jobs for a batch", () => {
    const jobs = createUploadJobs([makeFile("a.txt", 4), makeFile("b.txt", 6)]);
    expect(jobs).toHaveLength(2);
    expect(jobs.every((job) => job.status === "queued" && job.progress === 0 && job.error === "")).toBe(true);
    expect(jobs[0].name).toBe("a.txt");
    expect(jobs[1].size).toBe(6);
    expect(new Set(jobs.map((job) => job.id)).size).toBe(2);
  });

  it("summarizes done, failed and pending jobs", () => {
    const jobs = createUploadJobs([makeFile("a.txt", 1), makeFile("b.txt", 1), makeFile("c.txt", 1), makeFile("d.txt", 1)]);
    jobs[0].status = "done";
    jobs[1].status = "failed";
    jobs[2].status = "canceled";
    expect(summarizeJobs(jobs)).toEqual({ done: 1, failed: 2, pending: 1, total: 4 });
    expect(summarizeJobs([])).toEqual({ done: 0, failed: 0, pending: 0, total: 0 });
  });

  it("keys resume entries by knowledge base, name, size and modification time", () => {
    const first = resumeKey("kb-1", makeFile("a.txt", 4));
    expect(first).toContain("kb-1:a.txt:4:");
    expect(resumeKey("kb-2", makeFile("a.txt", 4))).not.toBe(first);
    expect(resumeKey("kb-1", makeFile("a.txt", 5))).not.toBe(first);
    expect(resumeKey("kb-1", makeFile("a.txt", 4, 1_700_000_000_001))).not.toBe(first);
  });

  it("keeps scheduling after the first concurrency wave finishes", async () => {
    const onUploaded = vi.fn();
    const { result } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded }));
    await act(async () => {
      result.current.enqueue([makeFile("a.txt", 4), makeFile("b.txt", 4), makeFile("c.txt", 4)]);
    });
    await waitFor(() => expect(result.current.summary.done).toBe(3), { timeout: 3000 });
    expect(result.current.summary.failed).toBe(0);
    expect(onUploaded).toHaveBeenCalledTimes(3);
  });

  it("aborts active upload controllers on unmount", async () => {
    let activeSignal: AbortSignal | undefined;
    vi.mocked(uploadSessionPart).mockImplementationOnce((_session, _part, _url, _blob, _onProgress, signal) => {
      activeSignal = signal;
      return new Promise((_resolve, reject) => {
        signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    });

    const { result, unmount } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded: vi.fn() }));
    await act(async () => {
      result.current.enqueue([makeFile("slow.pdf", 16)]);
    });

    await waitFor(() => expect(activeSignal).toBeDefined());
    expect(activeSignal?.aborted).toBe(false);

    unmount();
    expect(activeSignal?.aborted).toBe(true);
  });

  it("removes resumeKey from localStorage on cancel and allows discarding canceled jobs cleanly", async () => {
    vi.mocked(abortUploadSession).mockClear();
    vi.mocked(uploadSessionPart).mockImplementationOnce((_session, _part, _url, _blob, _onProgress, signal) => {
      return new Promise((_resolve, reject) => {
        signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    });

    const file = makeFile("cancel-me.pdf", 32);
    const key = resumeKey("kb-1", file);
    const { result } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded: vi.fn() }));

    await act(async () => {
      result.current.enqueue([file]);
    });

    await waitFor(() => expect(localStorage.getItem(key)).toBe("upl-cancel-me.pdf"));
    const jobId = result.current.jobs[0].id;

    await act(async () => {
      result.current.cancel(jobId);
    });

    expect(localStorage.getItem(key)).toBeNull();
    expect(vi.mocked(abortUploadSession)).toHaveBeenCalledWith("upl-cancel-me.pdf");
    await waitFor(() => expect(result.current.jobs[0]?.status).toBe("canceled"));

    // Calling cancel again (or remove) on a canceled job discards it from the queue.
    await act(async () => {
      result.current.cancel(jobId);
    });
    expect(result.current.jobs).toHaveLength(0);
  });

  it("forwards abort signal to completeUploadSession and does not mark a canceled job done", async () => {
    let completeSignal: AbortSignal | undefined;
    let resolveComplete!: () => void;
    vi.mocked(completeUploadSession).mockImplementationOnce((_id, signal) => {
      completeSignal = signal;
      return new Promise((resolve) => {
        resolveComplete = () => resolve({} as never);
      });
    });

    const onUploaded = vi.fn();
    const { result } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded }));
    await act(async () => {
      result.current.enqueue([makeFile("completing.pdf", 8)]);
    });

    await waitFor(() => expect(completeSignal).toBeDefined());
    const jobId = result.current.jobs[0].id;

    await act(async () => {
      result.current.cancel(jobId);
    });
    expect(completeSignal?.aborted).toBe(true);

    // Even if the in-flight complete call still resolves, the canceled job must stay canceled.
    await act(async () => {
      resolveComplete();
      await Promise.resolve();
    });
    expect(result.current.jobs[0]?.status).toBe("canceled");
    expect(onUploaded).not.toHaveBeenCalled();
  });

  it("scopes resumeKey by scopeKey and cleans up the originating KB when knowledgeBaseId changes", async () => {
    const file = makeFile("scoped.pdf", 24);
    expect(resumeKey("kb-1", file, undefined, "tenant-a:user-1"))
      .not.toBe(resumeKey("kb-1", file, undefined, "tenant-b:user-2"));

    vi.mocked(uploadSessionPart).mockImplementationOnce((_session, _part, _url, _blob, _onProgress, signal) => (
      new Promise((_resolve, reject) => {
        signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      })
    ));

    const { result, rerender } = renderHook(
      ({ kbId }: { kbId: string }) => useUploadQueue({
        knowledgeBaseId: kbId,
        folderId: "",
        scopeKey: "tenant-1:user-1",
        onUploaded: vi.fn(),
      }),
      { initialProps: { kbId: "kb-origin" } },
    );

    const originKey = resumeKey("kb-origin", file, undefined, "tenant-1:user-1");
    await act(async () => {
      result.current.enqueue([file]);
    });
    await waitFor(() => expect(localStorage.getItem(originKey)).toBe("upl-scoped.pdf"));

    // Navigate to a different knowledge base before canceling the job.
    rerender({ kbId: "kb-other" });
    const jobId = result.current.jobs[0].id;
    await act(async () => {
      result.current.cancel(jobId);
    });
    expect(localStorage.getItem(originKey)).toBeNull();
  });

  it("survives localStorage errors cleanly without failing uploads", async () => {
    const getSpy = vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    const setSpy = vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("quota", "QuotaExceededError");
    });
    const removeSpy = vi.spyOn(Storage.prototype, "removeItem").mockImplementation(() => {
      throw new DOMException("blocked", "SecurityError");
    });
    try {
      const onUploaded = vi.fn();
      const { result } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded }));
      await act(async () => {
        result.current.enqueue([makeFile("private-mode.txt", 4)]);
      });
      await waitFor(() => expect(result.current.summary.done).toBe(1));
      expect(result.current.summary.failed).toBe(0);
    } finally {
      getSpy.mockRestore();
      setSpy.mockRestore();
      removeSpy.mockRestore();
    }
  });

  it("only calls refreshUploadPartURLs on direct transport failures, never in proxy mode", async () => {
    vi.mocked(refreshUploadPartURLs).mockClear();
    vi.mocked(uploadSessionPart).mockRejectedValueOnce(new Error("proxy network error"));

    const { result } = renderHook(() => useUploadQueue({ knowledgeBaseId: "kb-1", folderId: "", onUploaded: vi.fn() }));
    await act(async () => {
      result.current.enqueue([makeFile("proxy-fail.pdf", 8)]);
    });
    await waitFor(() => expect(result.current.jobs[0]?.status).toBe("failed"));
    expect(vi.mocked(refreshUploadPartURLs)).not.toHaveBeenCalled();

    // Direct mode re-signs once and succeeds.
    vi.mocked(createUploadSession).mockResolvedValueOnce({
      id: "upl-direct",
      knowledgeBaseId: "kb-1",
      documentId: "doc-direct",
      filename: "direct.pdf",
      sizeBytes: 8,
      partSize: 8,
      partCount: 1,
      transport: "direct",
      status: "pending",
      parts: [{ number: 1, sizeBytes: 8, uploaded: false, url: "https://s3.example/expired" }],
      expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    });
    vi.mocked(uploadSessionPart)
      .mockRejectedValueOnce(new Error("403 presigned expired"))
      .mockResolvedValueOnce(undefined);
    vi.mocked(refreshUploadPartURLs).mockResolvedValueOnce({
      id: "upl-direct",
      knowledgeBaseId: "kb-1",
      documentId: "doc-direct",
      filename: "direct.pdf",
      sizeBytes: 8,
      partSize: 8,
      partCount: 1,
      transport: "direct",
      status: "uploading",
      parts: [{ number: 1, sizeBytes: 8, uploaded: false, url: "https://s3.example/fresh" }],
      expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    });

    await act(async () => {
      result.current.enqueue([makeFile("direct.pdf", 8)]);
    });
    await waitFor(() => expect(result.current.jobs.find((j) => j.name === "direct.pdf")?.status).toBe("done"));
    expect(vi.mocked(refreshUploadPartURLs)).toHaveBeenCalledTimes(1);
    expect(vi.mocked(refreshUploadPartURLs)).toHaveBeenCalledWith("upl-direct", expect.any(AbortSignal));
  });
});
