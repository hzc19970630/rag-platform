import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import {
  ApiError,
  DEFAULT_REQUEST_TIMEOUT_MS,
  UPLOAD_TIMEOUT_MS,
  api,
  apiBlob,
  createUploadSession,
  devHeaders,
  downloadDocument,
  fetchDocumentPageImage,
  getUploadSession,
  isSafeInlinePreviewMime,
  openDocumentPreview,
  registerAuthExpiredHandler,
  resolveApiBase,
  streamGet,
  streamPost,
  uploadSessionPart,
  type UploadSession,
} from "./client";
import type { StreamEvent } from "./types";

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function hangingFetch(): ReturnType<typeof vi.fn> {
  return vi.fn((_url: string, init: RequestInit) => new Promise<Response>((_resolve, reject) => {
    init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
  }));
}

describe("api client", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("only sends development identity headers in development", () => {
    expect(devHeaders(false)).toEqual({});
    expect(devHeaders(true)).toEqual({
      "X-Dev-User-ID": "dev-user",
      "X-Dev-Tenant-ID": "dev-tenant",
    });
  });

  it("adapts loopback API base for LAN browser access without overriding explicit hosts", () => {
    expect(resolveApiBase("http://localhost:8082/api/v1", { hostname: "localhost", protocol: "http:" })).toBe("http://localhost:8082/api/v1");
    expect(resolveApiBase("http://localhost:8082/api/v1", { hostname: "192.168.6.45", protocol: "http:" })).toBe("http://192.168.6.45:8082/api/v1");
    expect(resolveApiBase("https://api.corp.internal/api/v1", { hostname: "192.168.6.45", protocol: "http:" })).toBe("https://api.corp.internal/api/v1");
  });

  it("refreshes the session once and retries the request", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401))
      .mockResolvedValueOnce(jsonResponse({ refreshed: true }))
      .mockResolvedValueOnce(jsonResponse({ value: "ok" }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(api<{ value: string }>("/me")).resolves.toEqual({ value: "ok" });
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(String(fetchMock.mock.calls[1][0])).toContain("/auth/refresh");
    expect(String(fetchMock.mock.calls[2][0])).toContain("/me");
  });

  it("does not loop when the refresh itself fails", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401))
      .mockResolvedValueOnce(jsonResponse({ error: "expired" }, 401));
    vi.stubGlobal("fetch", fetchMock);

    await expect(api("/me")).rejects.toBeInstanceOf(ApiError);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("does not try to refresh a 401 from the refresh endpoint", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(jsonResponse({ error: "expired" }, 401));
    vi.stubGlobal("fetch", fetchMock);

    await expect(api("/auth/refresh", { method: "POST" })).rejects.toBeInstanceOf(ApiError);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("rejects with a timeout error once the default budget elapses", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", hangingFetch());

    const pending = api("/slow");
    const assertion = expect(pending).rejects.toMatchObject({ status: 0, code: "request_timeout" });
    await vi.advanceTimersByTimeAsync(DEFAULT_REQUEST_TIMEOUT_MS);

    await assertion;
  });

  it("reports a caller abort as AbortError rather than a timeout", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", hangingFetch());

    const controller = new AbortController();
    const pending = api("/slow", { signal: controller.signal });
    controller.abort();

    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
  });

  it("skips the deadline when timeoutMs is 0 and forwards the caller signal", async () => {
    vi.useFakeTimers();
    const fetchMock = hangingFetch();
    vi.stubGlobal("fetch", fetchMock);

    const controller = new AbortController();
    const pending = api("/stream", { signal: controller.signal, timeoutMs: 0 });
    await vi.advanceTimersByTimeAsync(DEFAULT_REQUEST_TIMEOUT_MS * 4);

    expect(fetchMock.mock.calls[0][1].signal).toBe(controller.signal);
    const assertion = expect(pending).rejects.toMatchObject({ name: "AbortError" });
    controller.abort();
    await assertion;
  });

  it("extracts filename from Content-Disposition or falls back cleanly by option or Content-Type", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("a,b\n1,2\n", {
        status: 200,
        headers: {
          "Content-Type": "text/csv; charset=utf-8",
          "Content-Disposition": 'attachment; filename="permissions-dev-tenant-20261229.csv"',
        },
      }))
      .mockResolvedValueOnce(new Response("a,b\n1,2\n", {
        status: 200,
        headers: { "Content-Type": "text/csv; charset=utf-8" },
      }))
      .mockResolvedValueOnce(new Response("{}", {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }));
    vi.stubGlobal("fetch", fetchMock);

    const first = await apiBlob("/access-reviews/export?format=csv");
    expect(first.filename).toBe("permissions-dev-tenant-20261229.csv");

    const second = await apiBlob("/access-reviews/export?format=csv", { fallbackFilename: "permissions-snapshot.csv" });
    expect(second.filename).toBe("permissions-snapshot.csv");

    const third = await apiBlob("/access-reviews/export?format=json");
    expect(third.filename).toBe("export.json");
  });

  it("parses CRLF-delimited SSE frames and flushes trailing frames at EOF (R6)", async () => {
    const crlfFrame = `id: req-1:1\r\nevent: status\r\ndata: ${JSON.stringify({ request_id: "req-1", sequence: 1, type: "status", data: { state: "RETRIEVING" } })}\r\n\r\n`;
    const eofFrameWithoutSeparator = `id: req-1:2\r\nevent: complete\r\ndata: ${JSON.stringify({ request_id: "req-1", sequence: 2, type: "complete", data: { status: "COMPLETED" } })}`;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode(crlfFrame.slice(0, 20)));
        controller.enqueue(new TextEncoder().encode(crlfFrame.slice(20) + eofFrameWithoutSeparator));
        controller.close();
      },
    });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(
      new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } }),
    ));

    const events: StreamEvent[] = [];
    await streamGet("/requests/req-1/events", (event) => events.push(event));

    expect(events.map((event) => ({ seq: event.sequence, type: event.type }))).toEqual([
      { seq: 1, type: "status" },
      { seq: 2, type: "complete" },
    ]);
  });

  it("encodes path parameters with encodeURIComponent across client helpers (R6)", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ id: "u1" }))
      .mockResolvedValueOnce(jsonResponse({ id: "u1" }))
      .mockResolvedValueOnce(new Response("img", { status: 200, headers: { "Content-Type": "image/png" } }));
    vi.stubGlobal("fetch", fetchMock);

    await createUploadSession("kb/a?b#c", { filename: "a.pdf", sizeBytes: 10 }, "idem-1");
    await getUploadSession("up/1?x=2");
    await fetchDocumentPageImage("doc/1#frag", 3);

    expect(String(fetchMock.mock.calls[0][0])).toContain("/knowledge-bases/kb%2Fa%3Fb%23c/uploads");
    expect(String(fetchMock.mock.calls[1][0])).toContain("/uploads/up%2F1%3Fx%3D2");
    expect(String(fetchMock.mock.calls[2][0])).toContain("/documents/doc%2F1%23frag/pages/3/image");
  });

  it("forces safe attachment download for active MIME types (HTML/SVG/XHTML) and only opens allowlisted previews inline", async () => {
    expect(isSafeInlinePreviewMime("application/pdf")).toBe(true);
    expect(isSafeInlinePreviewMime("text/plain; charset=utf-8")).toBe(true);
    expect(isSafeInlinePreviewMime("text/html; charset=utf-8")).toBe(false);
    expect(isSafeInlinePreviewMime("image/svg+xml")).toBe(false);
    expect(isSafeInlinePreviewMime("application/xhtml+xml")).toBe(false);
    expect(isSafeInlinePreviewMime("text/plain; charset=utf-8, text/html")).toBe(false);
    expect(isSafeInlinePreviewMime("APPLICATION/PDF")).toBe(true);
    expect(isSafeInlinePreviewMime("")).toBe(false);

    const openSpy = vi.spyOn(window, "open").mockImplementation(() => null);
    const createdBlobs: Blob[] = [];
    const createUrlSpy = vi.spyOn(URL, "createObjectURL").mockImplementation((obj) => {
      createdBlobs.push(obj as Blob);
      return `blob:mock-${createdBlobs.length}`;
    });
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);

    const clickedDownloads: Array<{ href: string; download: string }> = [];
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      clickedDownloads.push({ href: this.href, download: this.download });
    });

    try {
      vi.stubGlobal("fetch", vi
        .fn()
        .mockResolvedValueOnce(new Response("<script>alert(1)</script>", {
          status: 200,
          headers: {
            "Content-Type": "text/html; charset=utf-8",
            "Content-Disposition": 'inline; filename="evil.html"',
          },
        }))
        .mockResolvedValueOnce(new Response("<svg onload=alert(1)></svg>", {
          status: 200,
          headers: {
            "Content-Type": "image/svg+xml",
            "Content-Disposition": 'inline; filename="diagram.svg"',
          },
        }))
        .mockResolvedValueOnce(new Response("<html xmlns='http://www.w3.org/1999/xhtml'/>", {
          status: 200,
          headers: { "Content-Type": "application/xhtml+xml" },
        }))
        .mockResolvedValueOnce(new Response("%PDF-1.7", {
          status: 200,
          headers: { "Content-Type": "application/pdf" },
        }))
        .mockResolvedValueOnce(new Response("中文纯文本内容", {
          status: 200,
          headers: { "Content-Type": "text/plain; charset=utf-8" },
        })));

      await openDocumentPreview("doc-html");
      await openDocumentPreview("doc-svg");
      await openDocumentPreview("doc-xhtml");

      expect(openSpy).not.toHaveBeenCalled();
      expect(clickedDownloads).toEqual([
        { href: "blob:mock-1", download: "evil.html" },
        { href: "blob:mock-2", download: "diagram.svg" },
        { href: "blob:mock-3", download: "document-doc-xhtml" },
      ]);
      expect(createdBlobs.slice(0, 3).map((b) => b.type)).toEqual([
        "application/octet-stream",
        "application/octet-stream",
        "application/octet-stream",
      ]);

      await openDocumentPreview("doc-pdf");
      await openDocumentPreview("doc-txt");
      expect(openSpy).toHaveBeenCalledTimes(2);
      expect(openSpy).toHaveBeenNthCalledWith(1, "blob:mock-4", "_blank", "noopener,noreferrer");
      expect(openSpy).toHaveBeenNthCalledWith(2, "blob:mock-5", "_blank", "noopener,noreferrer");
      expect(createdBlobs[3].type).toBe("application/pdf");
      expect(createdBlobs[4].type).toBe("text/plain;charset=utf-8");
      expect(createUrlSpy).toHaveBeenCalledTimes(5);
    } finally {
      openSpy.mockRestore();
      createUrlSpy.mockRestore();
      clickSpy.mockRestore();
    }
  });

  it("configures xhrPut with withCredentials, timeout, encoded URL, and cleans up abort listener (R6)", async () => {
    const instances: FakeXHR[] = [];
    class FakeXHR {
      method = "";
      url = "";
      withCredentials = false;
      timeout = 0;
      status = 200;
      headers: Record<string, string> = {};
      upload: { onprogress: ((ev: ProgressEvent) => void) | null } = { onprogress: null };
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      ontimeout: (() => void) | null = null;
      onabort: (() => void) | null = null;
      constructor() {
        instances.push(this);
      }
      open(method: string, url: string) {
        this.method = method;
        this.url = url;
      }
      setRequestHeader(k: string, v: string) {
        this.headers[k] = v;
      }
      abort() {
        this.onabort?.();
      }
      send() {
        queueMicrotask(() => this.onload?.());
      }
    }
    vi.stubGlobal("XMLHttpRequest", FakeXHR as unknown as typeof XMLHttpRequest);

    const controller = new AbortController();
    const removeSpy = vi.spyOn(controller.signal, "removeEventListener");
    const session: UploadSession = {
      id: "upl/a b",
      knowledgeBaseId: "kb-1",
      documentId: "doc-1",
      filename: "test.pdf",
      sizeBytes: 4,
      partSize: 4,
      partCount: 1,
      transport: "proxy",
      status: "pending",
      expiresAt: "2026-12-31T00:00:00Z",
    };

    await uploadSessionPart(
      session,
      { number: 1, sizeBytes: 4, uploaded: false },
      undefined,
      new Blob(["test"]),
      undefined,
      controller.signal,
    );

    expect(instances).toHaveLength(1);
    expect(instances[0].withCredentials).toBe(true);
    expect(instances[0].timeout).toBe(UPLOAD_TIMEOUT_MS);
    expect(instances[0].url).toContain("/uploads/upl%2Fa%20b/parts/1");
    expect(removeSpy).toHaveBeenCalledWith("abort", expect.any(Function));
  });

  it("forces safe attachment download when Content-Type header is comma-smuggled or missing", async () => {
    const openSpy = vi.spyOn(window, "open").mockImplementation(() => null);
    const createdBlobs: Blob[] = [];
    const createUrlSpy = vi.spyOn(URL, "createObjectURL").mockImplementation((obj) => {
      createdBlobs.push(obj as Blob);
      return `blob:mock-${createdBlobs.length}`;
    });
    vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => undefined);
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => undefined);

    try {
      vi.stubGlobal("fetch", vi
        .fn()
        .mockResolvedValueOnce(new Response("<script>alert(1)</script>", {
          status: 200,
          headers: { "Content-Type": "text/plain; charset=utf-8, text/html" },
        }))
        .mockResolvedValueOnce(new Response(new Uint8Array([0x50, 0x4b, 0x03, 0x04]), { status: 200 })));

      await openDocumentPreview("doc-smuggled");
      await openDocumentPreview("doc-missing-ct");

      expect(openSpy).not.toHaveBeenCalled();
      expect(createdBlobs.map((b) => b.type)).toEqual([
        "application/octet-stream",
        "application/octet-stream",
      ]);
    } finally {
      openSpy.mockRestore();
      createUrlSpy.mockRestore();
      clickSpy.mockRestore();
    }
  });

  it("cancels the SSE reader cleanly when aborted mid-stream", async () => {
    const cancelSpy = vi.fn().mockResolvedValue(undefined);
    const controller = new AbortController();
    const fakeBody = {
      getReader: () => ({
        read: vi.fn(async () => {
          controller.abort();
          return { done: false, value: new TextEncoder().encode("event: status\ndata: {\"sequence\":1,\"type\":\"status\",\"data\":{}}\n\n") };
        }),
        cancel: cancelSpy,
        releaseLock: vi.fn(),
      }),
    };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce({
      ok: true,
      status: 200,
      headers: new Headers({ "Content-Type": "text/event-stream" }),
      body: fakeBody,
    } as unknown as Response));

    await streamGet("/requests/req-cancel/events", () => undefined, { signal: controller.signal });
    expect(cancelSpy).toHaveBeenCalledTimes(1);
  });

  it("refreshes the session once and retries proxy-mode uploadSessionPart on HTTP 401", async () => {
    const statuses = [401, 200];
    let xhrCalls = 0;
    class RetryingFakeXHR {
      status = 200;
      withCredentials = false;
      timeout = 0;
      upload: { onprogress: ((ev: ProgressEvent) => void) | null } = { onprogress: null };
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      ontimeout: (() => void) | null = null;
      onabort: (() => void) | null = null;
      open() {}
      setRequestHeader() {}
      abort() {
        this.onabort?.();
      }
      send() {
        this.status = statuses[xhrCalls++] ?? 200;
        queueMicrotask(() => this.onload?.());
      }
    }
    vi.stubGlobal("XMLHttpRequest", RetryingFakeXHR as unknown as typeof XMLHttpRequest);
    const fetchMock = vi.fn().mockResolvedValueOnce(jsonResponse({ refreshed: true }, 200));
    vi.stubGlobal("fetch", fetchMock);

    const session: UploadSession = {
      id: "upl-401",
      knowledgeBaseId: "kb-1",
      documentId: "doc-1",
      filename: "large.pdf",
      sizeBytes: 4,
      partSize: 4,
      partCount: 1,
      transport: "proxy",
      status: "uploading",
      expiresAt: "2026-12-31T00:00:00Z",
    };

    await uploadSessionPart(
      session,
      { number: 1, sizeBytes: 4, uploaded: false },
      undefined,
      new Blob(["part"]),
    );

    expect(xhrCalls).toBe(2);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0][0])).toContain("/auth/refresh");
  });

  it("invokes registered auth-expired handler when 401 refresh fails and skips login/refresh endpoints", async () => {
    const onExpired = vi.fn();
    const unregister = registerAuthExpiredHandler(onExpired);
    try {
      const fetchMock = vi
        .fn()
        // 1) Normal API 401 + refresh 401 -> notifies handler
        .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401))
        .mockResolvedValueOnce(jsonResponse({ error: "expired" }, 401))
        // 2) Normal API 401 + refresh 200 -> retries, does NOT notify
        .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401))
        .mockResolvedValueOnce(jsonResponse({ ok: true }, 200))
        .mockResolvedValueOnce(jsonResponse({ ok: true }, 200))
        // 3) Local login 401 -> does NOT refresh or notify
        .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401));
      vi.stubGlobal("fetch", fetchMock);

      await expect(api("/knowledge-bases")).rejects.toBeInstanceOf(ApiError);
      expect(onExpired).toHaveBeenCalledTimes(1);

      await expect(api("/knowledge-bases")).resolves.toEqual({ ok: true });
      expect(onExpired).toHaveBeenCalledTimes(1);

      await expect(api("/auth/local/login", { method: "POST" })).rejects.toBeInstanceOf(ApiError);
      expect(onExpired).toHaveBeenCalledTimes(1);

      unregister();
      fetchMock
        .mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401))
        .mockResolvedValueOnce(jsonResponse({ error: "expired" }, 401));
      await expect(api("/knowledge-bases")).rejects.toBeInstanceOf(ApiError);
      expect(onExpired).toHaveBeenCalledTimes(1);
    } finally {
      unregister();
    }
  });

  it("forwards custom headers on streamPost and aborts stalled SSE streams on idle timeout", async () => {
    const cancelSpy = vi.fn().mockResolvedValue(undefined);
    const releaseLockSpy = vi.fn();
    const hangingReader = {
      read: vi.fn(() => new Promise<ReadableStreamReadResult<Uint8Array>>(() => undefined)),
      cancel: cancelSpy,
      releaseLock: releaseLockSpy,
    };
    const fetchMock = vi.fn().mockResolvedValueOnce({
      ok: true,
      status: 200,
      headers: new Headers({ "Content-Type": "text/event-stream" }),
      body: { getReader: () => hangingReader },
    } as unknown as Response);
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      streamPost(
        "/sessions/s1/messages",
        { query: "hi" },
        () => undefined,
        { headers: { "X-Request-Trace": "trace-123" }, idleTimeoutMs: 25 },
      ),
    ).rejects.toMatchObject({ status: 0, code: "stream_idle_timeout" });

    const sentHeaders = (fetchMock.mock.calls[0][1] as RequestInit).headers as Record<string, string>;
    expect(sentHeaders["X-Request-Trace"]).toBe("trace-123");
    expect(sentHeaders.Accept).toBe("text/event-stream");
    expect(cancelSpy).toHaveBeenCalledTimes(1);
    expect(releaseLockSpy).toHaveBeenCalledTimes(1);
  });

  it("throws a localized error when response.body streaming is unavailable", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce({
      ok: true,
      status: 200,
      headers: new Headers({ "Content-Type": "text/event-stream" }),
      body: null,
    } as unknown as Response));

    await expect(streamGet("/requests/req-no-body/events", () => undefined))
      .rejects.toThrow(i18n.t("errors.streamUnsupported"));
  });

  it("enforces SSE protocol headers after caller headers in streamPost and streamGet regardless of casing", async () => {
    const emptyStream = () => new Response(new ReadableStream<Uint8Array>({
      start(controller) {
        controller.close();
      },
    }), { status: 200, headers: { "Content-Type": "text/event-stream" } });

    const fetchMock = vi.fn()
      .mockResolvedValueOnce(emptyStream())
      .mockResolvedValueOnce(emptyStream());
    vi.stubGlobal("fetch", fetchMock);

    await streamPost(
      "/sessions/s1/messages",
      { query: "hi" },
      () => undefined,
      {
        headers: {
          accept: "application/json",
          "content-type": "text/plain",
          "X-Custom-Trace": "t-1",
        },
      },
    );

    const postRawHeaders = (fetchMock.mock.calls[0][1] as RequestInit).headers as Record<string, string>;
    expect("accept" in postRawHeaders).toBe(false);
    expect("content-type" in postRawHeaders).toBe(false);
    expect(postRawHeaders.Accept).toBe("text/event-stream");
    expect(postRawHeaders["Content-Type"]).toBe("application/json");
    expect(postRawHeaders["X-Custom-Trace"]).toBe("t-1");
    const postNormalized = new Headers(postRawHeaders);
    expect(postNormalized.get("accept")).toBe("text/event-stream");
    expect(postNormalized.get("content-type")).toBe("application/json");

    await streamGet(
      "/requests/req-2/events",
      () => undefined,
      {
        headers: new Headers({
          Accept: "application/xml",
          "Last-Event-ID": "req-2:5",
        }),
      },
    );

    const getRawHeaders = (fetchMock.mock.calls[1][1] as RequestInit).headers as Record<string, string>;
    const getNormalized = new Headers(getRawHeaders);
    expect(getNormalized.get("accept")).toBe("text/event-stream");
    expect(getNormalized.get("last-event-id")).toBe("req-2:5");
  });

  it("parses SSE per WHATWG spec: CR line endings, comments, single-space stripping, object-only JSON, and event: error priority", async () => {
    const encoder = new TextEncoder();
    const chunks = [
      // Comment line + standalone CR framing + extra leading space after data:
      ': keepalive\revent: delta\rdata:  {"sequence":1,"type":"delta","data":{"delta":"  indented"}}\r\r',
      // Non-object / array JSON frames must be ignored cleanly.
      'event: delta\ndata: null\n\n',
      'event: delta\ndata: [1, 2, 3]\n\n',
      'event: delta\ndata: "plain"\n\n',
      // CRLF split across chunk boundary (\r at end of chunk, \n at start of next)
      'event: error\r',
      '\ndata: {"sequence":0,"type":"rate_limit_error","message":"too fast"}\r\n\r\n',
    ];
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const c of chunks) controller.enqueue(encoder.encode(c));
        controller.close();
      },
    });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(
      new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } }),
    ));

    const events: StreamEvent[] = [];
    await streamGet("/requests/req-whatwg/events", (event) => events.push(event));

    expect(events).toHaveLength(2);
    expect(events[0].type).toBe("delta");
    expect(events[0].data).toEqual({ delta: "  indented" });
    expect(events[1].type).toBe("error");
    expect(events[1].data).toMatchObject({ code: "rate_limit_error", message: "too fast" });
  });

  it("does not refresh, retry, or trigger authExpiredHandler on 401 from auth and credential-confirmation endpoints (including query strings)", async () => {
    const onExpired = vi.fn();
    const unregister = registerAuthExpiredHandler(onExpired);
    const noRefreshPaths = [
      "/auth/refresh",
      "/auth/ldap/login",
      "/auth/local/login",
      "/auth/local/change-password",
      "/auth/dev-login",
      "/auth/logout",
      "/auth/mfa/verify",
      "/auth/mfa/verify?foo=1",
      "/auth/mfa/confirm",
      "/auth/mfa/disable",
      "/auth/mfa/recovery-codes/regenerate",
      "/auth/local/change-password?from=force",
    ];
    try {
      for (const path of noRefreshPaths) {
        const fetchMock = vi.fn().mockResolvedValueOnce(jsonResponse({ error: "unauthenticated" }, 401));
        vi.stubGlobal("fetch", fetchMock);

        await expect(api(path, { method: "POST" })).rejects.toBeInstanceOf(ApiError);
        expect(fetchMock).toHaveBeenCalledTimes(1);
        if (path !== "/auth/refresh") {
          expect(String(fetchMock.mock.calls[0][0])).not.toContain("/auth/refresh");
        }
        expect(onExpired).not.toHaveBeenCalled();
      }
    } finally {
      unregister();
    }
  });

  it("forwards AbortSignal in downloadDocument and skips triggering download when aborted mid-flight", async () => {
    const controller = new AbortController();
    let resolveBlob!: (blob: Blob) => void;
    let blobRequested = false;
    const fakeResponse = {
      ok: true,
      status: 200,
      blob: () => {
        blobRequested = true;
        return new Promise<Blob>((resolve) => {
          resolveBlob = resolve;
        });
      },
    } as unknown as Response;
    const fetchMock = vi.fn().mockResolvedValueOnce(fakeResponse);
    vi.stubGlobal("fetch", fetchMock);
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => undefined);
    const createUrlSpy = vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:aborted");

    try {
      const pending = downloadDocument("doc-1", "report.pdf", controller.signal);
      await vi.waitFor(() => expect(blobRequested).toBe(true));
      const sentSignal = (fetchMock.mock.calls[0][1] as RequestInit).signal;
      expect(sentSignal).toBeInstanceOf(AbortSignal);
      expect(sentSignal?.aborted).toBe(false);

      controller.abort();
      expect(sentSignal?.aborted).toBe(true);

      resolveBlob(new Blob(["pdf"]));
      await pending;
      expect(clickSpy).not.toHaveBeenCalled();
      expect(createUrlSpy).not.toHaveBeenCalled();
    } finally {
      clickSpy.mockRestore();
      createUrlSpy.mockRestore();
    }
  });

  it("validates Content-Type is text/event-stream in streamPost and streamGet, localizes message, preserves technical detail, and cancels non-SSE bodies", async () => {
    const expectedLocalizedMessage = i18n.t("errors.codes.invalid_content_type");
    for (const badContentType of ["text/html; charset=utf-8", "application/json", "", "text/event-stream, text/html"]) {
      let cancelled = false;
      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("<html>proxy login</html>"));
        },
        cancel() {
          cancelled = true;
        },
      });
      const headers = badContentType ? { "Content-Type": badContentType } : undefined;
      vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(new Response(body, { status: 200, headers })));

      const expectedDetail = badContentType
        ? `expected text/event-stream, got ${badContentType}`
        : "expected text/event-stream, got empty Content-Type";
      await expect(
        streamPost("/sessions/s1/messages", { query: "hi" }, () => undefined),
      ).rejects.toMatchObject({
        status: 200,
        code: "invalid_content_type",
        message: expectedLocalizedMessage,
        detail: expectedDetail,
      });
      expect(cancelled).toBe(true);
    }

    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(
      new Response('{"error":"proxy"}', { status: 200, headers: { "Content-Type": "application/json" } }),
    ));
    await expect(streamGet("/requests/r1/events", () => undefined)).rejects.toMatchObject({
      status: 200,
      code: "invalid_content_type",
      message: expectedLocalizedMessage,
      detail: "expected text/event-stream, got application/json",
    });

    // Case-insensitive text/event-stream with parameters succeeds.
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(
      new Response('event: complete\ndata: {"sequence":1,"type":"complete","data":{"status":"COMPLETED"}}\n\n', {
        status: 200,
        headers: { "Content-Type": "TEXT/EVENT-STREAM; charset=utf-8" },
      }),
    ));
    const events: StreamEvent[] = [];
    await streamGet("/requests/r1/events", (ev) => events.push(ev));
    expect(events).toHaveLength(1);
  });
});
