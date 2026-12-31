import i18n from "../i18n";
import {
  apiErrorDetail,
  friendlyApiMessage,
  friendlyStatusMessage,
  friendlyStreamUnsupportedMessage,
  friendlyTimeoutMessage,
} from "./errorMessages";
import type { DocumentView, StreamEvent } from "./types";
import { randomUUID } from "../utils/uuid";

function isLoopbackHost(hostname: string): boolean {
  return hostname === "localhost" || hostname === "127.0.0.1" || hostname === "::1" || hostname === "[::1]";
}

// resolveApiBase adapts a loopback Vite API base (localhost:8082) to the
// current browser hostname when accessed from another LAN device while keeping
// explicit non-loopback deployment URLs unchanged.
export function resolveApiBase(
  configured = import.meta.env.VITE_API_BASE_URL ?? "http://localhost:8082/api/v1",
  loc: Pick<Location, "hostname" | "protocol"> | undefined = typeof window !== "undefined" ? window.location : undefined,
): string {
  const trimmed = configured.replace(/\/$/, "");
  if (!loc?.hostname || isLoopbackHost(loc.hostname)) {
    return trimmed;
  }
  try {
    const url = new URL(trimmed);
    if (isLoopbackHost(url.hostname)) {
      url.hostname = loc.hostname;
      if (loc.protocol === "http:" || loc.protocol === "https:") {
        url.protocol = loc.protocol;
      }
      return url.toString().replace(/\/$/, "");
    }
  } catch {
    return trimmed;
  }
  return trimmed;
}

export const apiBase = resolveApiBase();

// Plain fetch has no deadline, so a stalled connection can leave action buttons
// spinning forever. JSON calls get a default budget; slow operations opt into a
// longer one, and streams/uploads/previews opt out or extend it explicitly.
export const DEFAULT_REQUEST_TIMEOUT_MS = 30_000;
export const LONG_REQUEST_TIMEOUT_MS = 120_000;
export const UPLOAD_TIMEOUT_MS = 5 * 60_000;
export const SSE_IDLE_TIMEOUT_MS = 60_000;

export type ApiInit = RequestInit & { timeoutMs?: number };

// Development identity headers must never ship in a production build.
export function devHeaders(dev = import.meta.env.DEV): Record<string, string> {
  return dev ? { "X-Dev-User-ID": "dev-user", "X-Dev-Tenant-ID": "dev-tenant" } : {};
}

export class ApiError extends Error {
  status: number;
  code: string;
  detail: string;

  constructor(status: number, message: string, code = "", detail = "") {
    super(message);
    this.status = status;
    this.code = code;
    this.detail = detail;
  }
}

async function toApiError(response: Response): Promise<ApiError> {
  let body: { error?: string; message?: string } = {};
  try {
    body = (await response.clone().json()) as { error?: string; message?: string };
  } catch {
    return new ApiError(response.status, friendlyStatusMessage(response.status), "", response.statusText);
  }
  const code = body.error ?? "";
  const message = body.error || body.message
    ? friendlyApiMessage(code, body.message ?? "")
    : friendlyStatusMessage(response.status);
  return new ApiError(response.status, message, code, apiErrorDetail(code, body.message ?? ""));
}

let refreshPromise: Promise<boolean> | null = null;
let authExpiredHandler: (() => void) | null = null;

// registerAuthExpiredHandler lets the app shell react immediately when a 401
// cannot be recovered via /auth/refresh (for example by clearing stale session
// cache and redirecting to /login).
export function registerAuthExpiredHandler(handler: (() => void) | null): () => void {
  authExpiredHandler = handler;
  return () => {
    if (authExpiredHandler === handler) {
      authExpiredHandler = null;
    }
  };
}

function notifyAuthExpired(): void {
  try {
    authExpiredHandler?.();
  } catch {
    // Never mask the original HTTP 401 response if a listener throws.
  }
}

// Auth/credential-confirmation endpoints whose 401 represents an invalid
// password/TOTP/recovery code or an unauthenticated session lifecycle call,
// so they must never trigger /auth/refresh (which would fail 403 during forced
// password change / MFA setup, double-submit wrong credentials against rate
// limits and audit logs, or invoke notifyAuthExpired()).
const AUTH_NO_REFRESH_PATHS = new Set([
  "/auth/refresh",
  "/auth/ldap/login",
  "/auth/local/login",
  "/auth/local/change-password",
  "/auth/dev-login",
  "/auth/logout",
  "/auth/mfa/verify",
  "/auth/mfa/confirm",
  "/auth/mfa/disable",
  "/auth/mfa/recovery-codes/regenerate",
]);

// refreshSession is single-flight: a burst of 401s shares one refresh call and
// the next request retries against the rotated cookie.
function refreshSession(): Promise<boolean> {
  if (!refreshPromise) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), DEFAULT_REQUEST_TIMEOUT_MS);
    refreshPromise = fetch(`${apiBase}/auth/refresh`, {
      method: "POST",
      credentials: "include",
      headers: devHeaders(),
      signal: controller.signal,
    })
      .then((response) => response.ok)
      .catch(() => false)
      .finally(() => {
        clearTimeout(timer);
        refreshPromise = null;
      });
  }
  return refreshPromise;
}

async function rawFetch(path: string, init: RequestInit): Promise<Response> {
  return fetch(`${apiBase}${path}`, {
    ...init,
    credentials: "include",
    headers: { ...devHeaders(), ...init.headers },
  });
}

type TimedRequest = { init: RequestInit; timedOut: () => boolean; done: () => void };

function withTimeout({ timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS, ...init }: ApiInit): TimedRequest {
  if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
    return { init, timedOut: () => false, done: () => {} };
  }
  const controller = new AbortController();
  let timedOut = false;
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  const caller = init.signal;
  const forwardAbort = () => controller.abort();
  if (caller) {
    if (caller.aborted) controller.abort();
    else caller.addEventListener("abort", forwardAbort, { once: true });
  }
  return {
    init: { ...init, signal: controller.signal },
    timedOut: () => timedOut,
    done: () => {
      clearTimeout(timer);
      caller?.removeEventListener("abort", forwardAbort);
    },
  };
}

async function request(path: string, init: RequestInit = {}): Promise<Response> {
  const response = await rawFetch(path, init);
  const pathname = path.split("?", 1)[0];
  if (response.status !== 401 || AUTH_NO_REFRESH_PATHS.has(pathname)) {
    return response;
  }
  if (!(await refreshSession())) {
    notifyAuthExpired();
    return response;
  }
  return rawFetch(path, init);
}

// The deadline wraps the whole exchange, including body reads: a response whose
// headers arrive but body stalls would otherwise leave the caller pending.
async function withDeadline<T>(init: ApiInit, run: (init: RequestInit) => Promise<T>): Promise<T> {
  const timed = withTimeout(init);
  try {
    return await run(timed.init);
  } catch (cause) {
    if (timed.timedOut()) throw new ApiError(0, friendlyTimeoutMessage(), "request_timeout");
    throw cause;
  } finally {
    timed.done();
  }
}

export function api<T>(path: string, init: ApiInit = {}): Promise<T> {
  return withDeadline(init, async (timedInit) => {
    const response = await request(path, timedInit);
    if (!response.ok) throw await toApiError(response);
    if (response.status === 204) return undefined as T;
    return (await response.json()) as T;
  });
}

function parseContentDispositionFilename(disposition: string): string | null {
  if (!disposition) return null;
  const starMatch = /filename\*\s*=\s*(?:UTF-8''|utf-8'')?([^;\r\n]+)/i.exec(disposition);
  if (starMatch?.[1]) {
    try {
      return decodeURIComponent(starMatch[1].trim().replace(/^"(.*)"$/, "$1"));
    } catch {
      return starMatch[1].trim().replace(/^"(.*)"$/, "$1");
    }
  }
  const quotedMatch = /filename\s*=\s*"([^"]+)"/i.exec(disposition);
  if (quotedMatch?.[1]) return quotedMatch[1];
  const bareMatch = /filename\s*=\s*([^;\r\n]+)/i.exec(disposition);
  return bareMatch?.[1]?.trim() || null;
}

function inferDownloadFilename(contentType: string, fallbackFilename?: string): string {
  if (fallbackFilename) return fallbackFilename;
  const mime = contentType.split(";")[0].trim().toLowerCase();
  switch (mime) {
    case "text/csv":
      return "export.csv";
    case "application/json":
      return "export.json";
    case "application/zip":
      return "export.zip";
    case "text/plain":
      return "export.txt";
    default:
      return "download.bin";
  }
}

export function apiBlob(path: string, init: ApiInit & { fallbackFilename?: string } = {}): Promise<{ blob: Blob; filename: string }> {
  const { fallbackFilename, ...restInit } = init;
  return withDeadline({ timeoutMs: LONG_REQUEST_TIMEOUT_MS, ...restInit }, async (timedInit) => {
    const response = await request(path, timedInit);
    if (!response.ok) throw await toApiError(response);
    const disposition = response.headers.get("Content-Disposition") ?? "";
    const contentType = response.headers.get("Content-Type") ?? "";
    const filename = parseContentDispositionFilename(disposition) ?? inferDownloadFilename(contentType, fallbackFilename);
    return {
      blob: await response.blob(),
      filename,
    };
  });
}

export function triggerBlobDownload(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function jsonInit(body: unknown, method = "POST"): RequestInit {
  return { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) };
}

export function uploadDocument(knowledgeBaseId: string, file: File, documentId?: string, folderId?: string): Promise<DocumentView> {
  const form = new FormData();
  form.append("file", file);
  if (documentId) form.append("document_id", documentId);
  if (folderId) form.append("folder_id", folderId);
  return api<DocumentView>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents`, {
    method: "POST",
    headers: { "Idempotency-Key": `web-${randomUUID()}` },
    body: form,
    timeoutMs: UPLOAD_TIMEOUT_MS,
  });
}

export type UploadPart = {
  number: number;
  sizeBytes: number;
  uploaded: boolean;
  url?: string;
};

export type UploadSession = {
  id: string;
  knowledgeBaseId: string;
  documentId: string;
  tagIds?: string[];
  filename: string;
  sizeBytes: number;
  partSize: number;
  partCount: number;
  transport: "direct" | "proxy";
  status: string;
  parts?: UploadPart[];
  expiresAt: string;
  completedAt?: string;
  errorCode?: string;
  errorMessage?: string;
};

export type UploadSessionInput = {
  filename: string;
  sizeBytes: number;
  mimeType?: string;
  documentId?: string;
  folderId?: string;
  tagIds?: string[];
  tagNames?: string[];
};

export function createUploadSession(
  knowledgeBaseId: string,
  input: UploadSessionInput,
  idempotencyKey: string,
  signal?: AbortSignal,
): Promise<UploadSession> {
  return api<UploadSession>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/uploads`, {
    method: "POST",
    headers: { "Content-Type": "application/json", "Idempotency-Key": idempotencyKey },
    body: JSON.stringify(input),
    timeoutMs: LONG_REQUEST_TIMEOUT_MS,
    signal,
  });
}

export function getUploadSession(uploadId: string, signal?: AbortSignal): Promise<UploadSession> {
  return api<UploadSession>(`/uploads/${encodeURIComponent(uploadId)}`, {
    timeoutMs: LONG_REQUEST_TIMEOUT_MS,
    signal,
  });
}

export function refreshUploadPartURLs(uploadId: string, signal?: AbortSignal): Promise<UploadSession> {
  return api<UploadSession>(`/uploads/${encodeURIComponent(uploadId)}/urls`, {
    method: "POST",
    timeoutMs: LONG_REQUEST_TIMEOUT_MS,
    signal,
  });
}

export function completeUploadSession(uploadId: string, signal?: AbortSignal): Promise<DocumentView> {
  return api<DocumentView>(`/uploads/${encodeURIComponent(uploadId)}/complete`, {
    method: "POST",
    timeoutMs: UPLOAD_TIMEOUT_MS,
    signal,
  });
}

export function abortUploadSession(uploadId: string): Promise<void> {
  return api<void>(`/uploads/${encodeURIComponent(uploadId)}`, { method: "DELETE" });
}

function xhrPut(
  url: string,
  blob: Blob,
  headers: Record<string, string>,
  onProgress?: (loaded: number, total: number) => void,
  signal?: AbortSignal,
  options: { withCredentials?: boolean; timeoutMs?: number } = {},
): Promise<void> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", url);
    xhr.withCredentials = options.withCredentials ?? true;
    xhr.timeout = options.timeoutMs ?? UPLOAD_TIMEOUT_MS;
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    for (const [key, value] of Object.entries(headers)) xhr.setRequestHeader(key, value);

    const onAbort = () => xhr.abort();
    const cleanup = () => {
      signal?.removeEventListener("abort", onAbort);
    };

    xhr.upload.onprogress = (event) => {
      if (event.lengthComputable) onProgress?.(event.loaded, event.total);
    };
    xhr.onload = () => {
      cleanup();
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve();
        return;
      }
      reject(new ApiError(xhr.status, friendlyStatusMessage(xhr.status)));
    };
    xhr.onerror = () => {
      cleanup();
      reject(new ApiError(0, friendlyStatusMessage(0)));
    };
    xhr.ontimeout = () => {
      cleanup();
      reject(new ApiError(0, friendlyTimeoutMessage(), "request_timeout"));
    };
    xhr.onabort = () => {
      cleanup();
      reject(new DOMException("upload aborted", "AbortError"));
    };
    if (signal) {
      if (signal.aborted) {
        cleanup();
        reject(new DOMException("upload aborted", "AbortError"));
        return;
      }
      signal.addEventListener("abort", onAbort, { once: true });
    }
    xhr.send(blob);
  });
}

// uploadSessionPart sends one part through the transport the session selected.
// Direct parts go to the presigned storage URL with no application headers or cookies;
// proxy parts go to the API with credentials and development identity headers,
// refreshing the session once on HTTP 401 before retrying.
export async function uploadSessionPart(
  session: UploadSession,
  part: UploadPart,
  url: string | undefined,
  blob: Blob,
  onProgress?: (loaded: number, total: number) => void,
  signal?: AbortSignal,
): Promise<void> {
  if (session.transport === "direct") {
    if (!url) throw new ApiError(0, "upload part URL is missing");
    return xhrPut(url, blob, {}, onProgress, signal, { withCredentials: false });
  }
  const partUrl = `${apiBase}/uploads/${encodeURIComponent(session.id)}/parts/${encodeURIComponent(String(part.number))}`;
  try {
    await xhrPut(partUrl, blob, devHeaders(), onProgress, signal, { withCredentials: true });
  } catch (cause) {
    if (cause instanceof ApiError && cause.status === 401 && !signal?.aborted) {
      const refreshed = await refreshSession();
      if (refreshed && !signal?.aborted) {
        await xhrPut(partUrl, blob, devHeaders(), onProgress, signal, { withCredentials: true });
        return;
      }
      if (!refreshed) {
        notifyAuthExpired();
      }
    }
    throw cause;
  }
}

const SAFE_INLINE_PREVIEW_MIMES = new Set([
  "application/pdf",
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/bmp",
  "text/plain",
]);

function normalizeMimeType(raw: string): string {
  // Reject multi-value Content-Type headers (e.g. "text/plain; charset=utf-8, text/html")
  // so header-smuggling proxies cannot spoof an allowlisted MIME prefix.
  if (raw.includes(",")) return "";
  return raw.split(";")[0].trim().toLowerCase();
}

export function isSafeInlinePreviewMime(mimeType: string): boolean {
  return SAFE_INLINE_PREVIEW_MIMES.has(normalizeMimeType(mimeType));
}

function sanitizeDownloadFilename(name: string): string {
  return name.replace(/[/\\]/g, "_").trim() || "download.bin";
}

function canonicalInlinePreviewMime(effectiveMime: string, rawHeader: string): string {
  if (effectiveMime === "text/plain") {
    const charsetMatch = /;\s*charset\s*=\s*"?([a-zA-Z0-9._-]+)"?/i.exec(rawHeader);
    if (charsetMatch?.[1]) {
      return `text/plain;charset=${charsetMatch[1].toLowerCase()}`;
    }
  }
  return effectiveMime;
}

export function openDocumentPreview(documentId: string): Promise<void> {
  return withDeadline({ timeoutMs: LONG_REQUEST_TIMEOUT_MS }, async (timedInit) => {
    const response = await request(`/documents/${encodeURIComponent(documentId)}/preview`, timedInit);
    if (!response.ok) throw await toApiError(response);
    const blob = await response.blob();
    const rawHeader = response.headers.get("Content-Type") ?? "";
    const headerHasComma = rawHeader.includes(",");
    const headerMime = normalizeMimeType(rawHeader);
    const blobMime = normalizeMimeType(blob.type ?? "");
    const effectiveMime = headerHasComma ? "" : (blobMime || headerMime);
    const mimeMismatch = Boolean(blobMime && headerMime && blobMime !== headerMime);
    if (!effectiveMime || mimeMismatch || !SAFE_INLINE_PREVIEW_MIMES.has(effectiveMime)) {
      const disposition = response.headers.get("Content-Disposition") ?? "";
      const safeId = documentId.replace(/[^a-zA-Z0-9._-]/g, "_") || "document";
      const filename = sanitizeDownloadFilename(
        parseContentDispositionFilename(disposition) ?? inferDownloadFilename(effectiveMime, `document-${safeId}`),
      );
      // Force application/octet-stream attachment download so active document types
      // (such as HTML, XHTML, and SVG) can never execute scripts on the app origin.
      const safeBlob = blob.slice(0, blob.size, "application/octet-stream");
      triggerBlobDownload(safeBlob, filename);
      return;
    }
    const targetMime = canonicalInlinePreviewMime(effectiveMime, rawHeader || blob.type || "");
    const inlineBlob = blob.type === targetMime
      ? blob
      : blob.slice(0, blob.size, targetMime);
    const url = URL.createObjectURL(inlineBlob);
    window.open(url, "_blank", "noopener,noreferrer");
    window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
  });
}

export function fetchDocumentPageImage(documentId: string, page: number, signal?: AbortSignal): Promise<Blob> {
  return withDeadline({ timeoutMs: LONG_REQUEST_TIMEOUT_MS, signal }, async (timedInit) => {
    const response = await request(`/documents/${encodeURIComponent(documentId)}/pages/${encodeURIComponent(String(page))}/image`, timedInit);
    if (!response.ok) throw await toApiError(response);
    return response.blob();
  });
}

// downloadDocument saves the original file instead of opening a tab. The preview
// endpoint already enforces document permissions, so this adds no new surface.
export function downloadDocument(documentId: string, filename: string, signal?: AbortSignal): Promise<void> {
  return withDeadline({ timeoutMs: LONG_REQUEST_TIMEOUT_MS, signal }, async (timedInit) => {
    const response = await request(`/documents/${encodeURIComponent(documentId)}/preview`, timedInit);
    if (!response.ok) throw await toApiError(response);
    const blob = await response.blob();
    if (signal?.aborted) return;
    const safeBlob = blob.slice(0, blob.size, "application/octet-stream");
    const url = URL.createObjectURL(safeBlob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = sanitizeDownloadFilename(filename);
    document.body.append(anchor);
    anchor.click();
    anchor.remove();
    window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
  });
}

function stripSingleLeadingSpace(value: string): string {
  return value.startsWith(" ") ? value.slice(1) : value;
}

function normalizeSSELineEndings(value: string, flushEOF: boolean): string {
  const normalized = value.replace(/\r\n/g, "\n");
  return flushEOF ? normalized.replace(/\r/g, "\n") : normalized.replace(/\r(?!$)/g, "\n");
}

function parseSSEBlock(raw: string): StreamEvent | undefined {
  let eventType = "";
  let eventId = "";
  const dataLines: string[] = [];
  for (const line of raw.replace(/\r\n/g, "\n").replace(/\r/g, "\n").split("\n")) {
    if (line === "" || line.startsWith(":")) continue;
    if (line.startsWith("event:")) eventType = stripSingleLeadingSpace(line.slice(6)).trim();
    else if (line.startsWith("id:")) eventId = stripSingleLeadingSpace(line.slice(3)).trim();
    else if (line.startsWith("data:")) dataLines.push(stripSingleLeadingSpace(line.slice(5)));
  }
  if (dataLines.length === 0) return undefined;
  const payload = dataLines.join("\n");
  if (payload.trim() === "") return undefined;
  try {
    const parsed: unknown = JSON.parse(payload);
    if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
      return undefined;
    }
    const record = parsed as Record<string, unknown>;
    const rawType = typeof record.type === "string" ? record.type : "";
    const resolvedType = eventType === "error" ? "error" : rawType || eventType || "message";
    const result: Record<string, unknown> = {
      ...record,
      type: resolvedType,
      event_id: (typeof record.event_id === "string" && record.event_id) || eventId,
    };
    if (eventType === "error") {
      const existingData =
        record.data !== null && typeof record.data === "object" && !Array.isArray(record.data)
          ? (record.data as Record<string, unknown>)
          : undefined;
      const fallbackCode =
        (typeof existingData?.code === "string" && existingData.code) ||
        (typeof record.code === "string" && record.code) ||
        (rawType && rawType !== "error" ? rawType : "");
      const fallbackMessage =
        (typeof existingData?.message === "string" && existingData.message) ||
        (typeof record.message === "string" && record.message) ||
        "";
      if (fallbackCode || fallbackMessage) {
        result.data = {
          ...(existingData ?? {}),
          ...(fallbackCode ? { code: fallbackCode } : {}),
          ...(fallbackMessage ? { message: fallbackMessage } : {}),
        };
      }
    }
    return result as StreamEvent;
  } catch {
    return undefined;
  }
}

function drainSSEBuffer(buffer: string, onEvent: (event: StreamEvent) => void, flushEOF: boolean): string {
  let remaining = normalizeSSELineEndings(buffer, flushEOF);
  for (;;) {
    const separator = remaining.indexOf("\n\n");
    if (separator < 0) break;
    const block = remaining.slice(0, separator);
    remaining = remaining.slice(separator + 2);
    const event = parseSSEBlock(block);
    if (event) onEvent(event);
  }
  if (flushEOF && remaining.trim().length > 0) {
    const event = parseSSEBlock(remaining);
    if (event) onEvent(event);
    return "";
  }
  return remaining;
}

export type StreamOptions = {
  signal?: AbortSignal;
  headers?: HeadersInit;
  idleTimeoutMs?: number;
};

function buildStreamHeaders(
  callerHeaders: HeadersInit | undefined,
  required: Record<string, string>,
): Record<string, string> {
  const normalized = new Headers(callerHeaders);
  for (const [key, value] of Object.entries(required)) {
    normalized.set(key, value);
  }
  const requiredLower = new Set(Object.keys(required).map((key) => key.toLowerCase()));
  const merged: Record<string, string> = {};
  if (callerHeaders instanceof Headers) {
    normalized.forEach((value, key) => {
      if (!requiredLower.has(key.toLowerCase())) {
        merged[key] = value;
      }
    });
  } else if (Array.isArray(callerHeaders)) {
    const seen = new Set<string>();
    for (const [key] of callerHeaders) {
      const lower = key.toLowerCase();
      if (requiredLower.has(lower) || seen.has(lower)) continue;
      seen.add(lower);
      const value = normalized.get(lower);
      if (value !== null) merged[key] = value;
    }
  } else if (callerHeaders) {
    const seen = new Set<string>();
    for (const key of Object.keys(callerHeaders)) {
      const lower = key.toLowerCase();
      if (requiredLower.has(lower) || seen.has(lower)) continue;
      seen.add(lower);
      const value = normalized.get(lower);
      if (value !== null) merged[key] = value;
    }
  }
  for (const [key, value] of Object.entries(required)) {
    merged[key] = normalized.get(key) ?? value;
  }
  return merged;
}

async function readChunkWithIdleTimeout(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  idleTimeoutMs: number,
  signal?: AbortSignal,
): Promise<ReadableStreamReadResult<Uint8Array> | null> {
  if (!Number.isFinite(idleTimeoutMs) || idleTimeoutMs <= 0) {
    return reader.read();
  }
  let timer: ReturnType<typeof setTimeout> | undefined;
  let onAbort: (() => void) | undefined;
  try {
    return await new Promise<ReadableStreamReadResult<Uint8Array> | null>((resolve, reject) => {
      if (signal?.aborted) {
        resolve(null);
        return;
      }
      timer = setTimeout(() => {
        reject(new ApiError(0, friendlyTimeoutMessage(), "stream_idle_timeout"));
      }, idleTimeoutMs);
      onAbort = () => {
        resolve(null);
      };
      signal?.addEventListener("abort", onAbort, { once: true });
      reader.read().then(resolve, reject);
    });
  } finally {
    if (timer !== undefined) clearTimeout(timer);
    if (signal && onAbort) signal.removeEventListener("abort", onAbort);
  }
}

function friendlyInvalidContentTypeMessage(): string {
  const key = "errors.codes.invalid_content_type";
  const translated = i18n.t(key);
  return translated && translated !== key ? translated : friendlyApiMessage("invalid_content_type", "");
}

async function consumeSSE(
  response: Response,
  onEvent: (event: StreamEvent) => void,
  signal?: AbortSignal,
  idleTimeoutMs = SSE_IDLE_TIMEOUT_MS,
): Promise<void> {
  const contentType = response.headers?.get("Content-Type") ?? "";
  if (normalizeMimeType(contentType) !== "text/event-stream") {
    await response.body?.cancel?.().catch(() => undefined);
    const detail = contentType
      ? `expected text/event-stream, got ${contentType}`
      : "expected text/event-stream, got empty Content-Type";
    throw new ApiError(response.status, friendlyInvalidContentTypeMessage(), "invalid_content_type", detail);
  }
  const reader = response.body?.getReader();
  if (!reader) throw new Error(friendlyStreamUnsupportedMessage());
  const decoder = new TextDecoder();
  let buffer = "";
  let finished = false;
  try {
    for (;;) {
      if (signal?.aborted) return;
      const chunk = await readChunkWithIdleTimeout(reader, idleTimeoutMs, signal);
      if (!chunk || signal?.aborted) return;
      if (chunk.done) {
        finished = true;
        break;
      }
      buffer += decoder.decode(chunk.value, { stream: true });
      buffer = drainSSEBuffer(buffer, onEvent, false);
    }
    if (!signal?.aborted) {
      buffer += decoder.decode();
      drainSSEBuffer(buffer, onEvent, true);
    }
  } finally {
    if (!finished) {
      await reader.cancel().catch(() => undefined);
    }
    reader.releaseLock();
  }
}

// EventSource cannot attach the development identity headers, so the answer
// stream is consumed from fetch with the same headers as every other call.
export async function streamPost(
  path: string,
  body: unknown,
  onEvent: (event: StreamEvent) => void,
  options: StreamOptions = {},
): Promise<void> {
  // Streams bypass withDeadline: answers have a server-side tail timeout and a
  // user-facing cancel, so a fixed client deadline would cut healthy generations.
  const response = await request(path, {
    method: "POST",
    headers: buildStreamHeaders(options.headers, {
      "Content-Type": "application/json",
      Accept: "text/event-stream",
    }),
    body: JSON.stringify(body),
    signal: options.signal,
  });
  if (!response.ok) throw await toApiError(response);
  await consumeSSE(response, onEvent, options.signal, options.idleTimeoutMs);
}

export async function streamGet(
  path: string,
  onEvent: (event: StreamEvent) => void,
  options: StreamOptions = {},
): Promise<void> {
  const response = await request(path, {
    method: "GET",
    headers: buildStreamHeaders(options.headers, {
      Accept: "text/event-stream",
    }),
    signal: options.signal,
  });
  if (!response.ok) throw await toApiError(response);
  await consumeSSE(response, onEvent, options.signal, options.idleTimeoutMs);
}
