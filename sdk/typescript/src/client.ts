import type { components } from "./generated";

type EvidenceSet = components["schemas"]["EvidenceSet"];
type Citation = components["schemas"]["Citation"];
type Chunk = components["schemas"]["Chunk"];
type Conversation = components["schemas"]["Conversation"];
type DocumentStatus = components["schemas"]["DocumentStatus"];
type KnowledgeBaseList = components["schemas"]["KnowledgeBaseList"];
type StreamEvent = components["schemas"]["StreamEvent"];

const DEFAULT_TIMEOUT_MS = 180_000;
const DEFAULT_MAX_RETRIES = 2;
const DEFAULT_RETRY_BASE_DELAY_MS = 250;
const MAX_RETRY_DELAY_MS = 30_000;
const RETRYABLE_METHODS = new Set(["GET", "HEAD", "OPTIONS"]);
const RETRYABLE_STATUSES = new Set([429, 502, 503, 504]);

export type RagClientOptions = {
  /** API base URL, including /api/v1, e.g. http://localhost:8082/api/v1 */
  baseUrl: string;
  /** API key created with knowledge_base:read and chat capabilities. */
  apiKey: string;
  /** Whole-request timeout in milliseconds (default 180000). */
  timeoutMs?: number;
  /** Maximum retry attempts for safe/idempotent transient failures (default 2). */
  maxRetries?: number;
  /** Base exponential backoff delay in milliseconds before jitter (default 250). */
  retryBaseDelayMs?: number;
  /** Injectable fetch for tests/proxies. */
  fetch?: typeof fetch;
};

export type SearchInput = {
  query: string;
  knowledgeBaseId: string;
  sessionOverride?: string;
};

export type AskInput = {
  question: string;
  knowledgeBaseId?: string;
  sessionId?: string;
  title?: string;
  requestId?: string;
  signal?: AbortSignal;
  /** Optional callback invoked as streaming delta chunks arrive. */
  onDelta?: (delta: string) => void;
};

export type AskResult = {
  sessionId: string;
  requestId: string;
  content: string;
  status: string;
  citations: Citation[];
};

export class RagApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message?: string) {
    super(message ? `${code}: ${message}` : code);
    this.name = "RagApiError";
    this.status = status;
    this.code = code;
  }
}

export const RagPlatformError = RagApiError;
export type RagPlatformError = RagApiError;

export class RagClient {
  private readonly baseUrl: string;
  private readonly apiKey: string;
  private readonly timeoutMs: number;
  private readonly maxRetries: number;
  private readonly retryBaseDelayMs: number;
  private readonly fetchImpl: typeof fetch;

  constructor(options: RagClientOptions) {
    this.baseUrl = options.baseUrl.replace(/\/+$/, "");
    this.apiKey = options.apiKey;
    this.timeoutMs = options.timeoutMs ?? DEFAULT_TIMEOUT_MS;
    this.maxRetries = Math.max(0, Math.floor(options.maxRetries ?? DEFAULT_MAX_RETRIES));
    this.retryBaseDelayMs = Math.max(0, options.retryBaseDelayMs ?? DEFAULT_RETRY_BASE_DELAY_MS);
    this.fetchImpl = options.fetch ?? globalThis.fetch;
  }

  async listKnowledgeBases(signal?: AbortSignal): Promise<KnowledgeBaseList> {
    return this.request<KnowledgeBaseList>("GET", "/knowledge-bases", undefined, signal);
  }

  async search(input: SearchInput, signal?: AbortSignal): Promise<EvidenceSet> {
    return this.request<EvidenceSet>("POST", "/search", input, signal);
  }

  async getDocumentStatus(documentId: string, signal?: AbortSignal): Promise<DocumentStatus> {
    return this.request<DocumentStatus>(
      "GET",
      `/documents/${encodeURIComponent(documentId)}/status`,
      undefined,
      signal,
    );
  }

  async getCitation(chunkId: string, signal?: AbortSignal): Promise<Chunk> {
    return this.request<Chunk>("GET", `/chunks/${encodeURIComponent(chunkId)}`, undefined, signal);
  }

  async ask(input: AskInput): Promise<AskResult> {
    let sessionId = input.sessionId;
    if (!sessionId) {
      if (!input.knowledgeBaseId) {
        throw new Error("knowledgeBaseId is required when sessionId is absent");
      }
      const conversation = await this.request<Conversation>(
        "POST",
        "/sessions",
        { knowledge_base_id: input.knowledgeBaseId, title: input.title },
        input.signal,
      );
      if (!conversation.id) throw new Error("session creation returned no id");
      sessionId = conversation.id;
    }
    const requestId = input.requestId ?? `sdk-${globalThis.crypto.randomUUID()}`;
    let content = "";
    let hasFinalAnswer = false;
    let status = "";
    let code = "";
    let citations: Citation[] = [];
    let lastSequence = 0;
    let complete = false;
    let tailTimeout = false;

    const handle = (event: StreamEvent) => {
      if (complete) return;
      const sequence = typeof event.sequence === "number" && Number.isFinite(event.sequence) ? event.sequence : 0;
      if (event.type !== "error" && sequence > 0 && sequence <= lastSequence) {
        return;
      }
      if (sequence > lastSequence) lastSequence = sequence;
      const data =
        event.data !== null && typeof event.data === "object" && !Array.isArray(event.data)
          ? (event.data as Record<string, unknown>)
          : {};
      switch (event.type) {
        case "delta": {
          const chunk =
            typeof data.delta === "string"
              ? data.delta
              : typeof data.content === "string"
                ? data.content
                : typeof data.text === "string"
                  ? data.text
                  : "";
          if (chunk !== "") {
            if (!hasFinalAnswer) content += chunk;
            input.onDelta?.(chunk);
          }
          break;
        }
        case "answer":
          if (typeof data.content === "string") {
            content = data.content;
            hasFinalAnswer = true;
          }
          status = typeof data.status === "string" ? data.status : status;
          if (Array.isArray(data.citations)) citations = data.citations as Citation[];
          break;
        case "complete":
          status = typeof data.status === "string" ? data.status : status;
          code = typeof data.code === "string" ? data.code : code;
          complete = true;
          break;
        case "error": {
          const errorCode = typeof data.code === "string" ? data.code : "error";
          if (errorCode === "tail_timeout") {
            tailTimeout = true;
            break;
          }
          throw new RagApiError(0, errorCode, typeof data.message === "string" ? data.message : "");
        }
      }
    };

    await this.stream(
      "POST",
      `/sessions/${encodeURIComponent(sessionId)}/messages`,
      { query: input.question, requestId },
      handle,
      input.signal,
    );
    for (let attempt = 0; attempt < 3 && !complete; attempt++) {
      if (!tailTimeout && lastSequence === 0) break;
      tailTimeout = false;
      await delay(250 * (attempt + 1), input.signal);
      await this.stream(
        "GET",
        `/requests/${encodeURIComponent(requestId)}/events?stream=1&after=${lastSequence}`,
        undefined,
        handle,
        input.signal,
      );
    }
    if (!complete) {
      throw new Error(`answer stream ended before a terminal event (request ${requestId})`);
    }
    if (status === "FAILED" || status === "TIMEOUT" || status === "CANCELLED") {
      throw new RagApiError(0, code || status.toLowerCase(), `answer finished with status ${status}`);
    }
    return { sessionId, requestId, content, status, citations };
  }

  private async request<T>(
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
  ): Promise<T> {
    const response = await this.fetchWithRetry(method, path, "application/json", body, signal);
    return (await response.json()) as T;
  }

  private async stream(
    method: string,
    path: string,
    body: unknown,
    onEvent: (event: StreamEvent) => void,
    signal?: AbortSignal,
  ): Promise<void> {
    const response = await this.fetchWithRetry(method, path, "text/event-stream", body, signal);
    if (!(response.headers.get("content-type") ?? "").includes("text/event-stream")) {
      throw new Error(`expected an event stream, got ${response.headers.get("content-type")}`);
    }
    if (!response.body) throw new Error("event stream has no body");
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let finished = false;
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) {
          finished = true;
          break;
        }
        buffer += decoder.decode(value, { stream: true });
        // Normalize CRLF and non-trailing CR to LF so \r\n\r\n proxy framing works
        // without creating false boundaries when \r\n splits across chunks.
        buffer = buffer.replace(/\r\n/g, "\n").replace(/\r(?!$)/g, "\n");
        buffer = drainSseBuffer(buffer, onEvent, false);
      }
      buffer += decoder.decode();
      buffer = buffer.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
      drainSseBuffer(buffer, onEvent, true);
    } finally {
      if (!finished) {
        await reader.cancel().catch(() => {});
      }
      reader.releaseLock();
    }
  }

  private async fetchWithRetry(
    method: string,
    path: string,
    accept: string,
    body: unknown,
    signal?: AbortSignal,
  ): Promise<Response> {
    const normalizedMethod = method.toUpperCase();
    const retryable = RETRYABLE_METHODS.has(normalizedMethod);
    const maxAttempts = retryable ? this.maxRetries + 1 : 1;
    const effectiveSignal = this.combinedSignal(signal);
    const url = `${this.baseUrl}${path}`;
    const hasBody = body !== undefined && normalizedMethod !== "GET" && normalizedMethod !== "HEAD";
    const headers = this.headers(accept, hasBody);
    const serializedBody = hasBody ? JSON.stringify(body) : undefined;

    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      let response: Response;
      try {
        response = await this.fetchImpl(url, {
          method,
          headers,
          body: serializedBody,
          signal: effectiveSignal,
        });
      } catch (err) {
        if (!retryable || attempt >= maxAttempts - 1 || effectiveSignal.aborted) {
          throw err;
        }
        const waitMs = computeBackoffMs(attempt, this.retryBaseDelayMs);
        await delay(waitMs, effectiveSignal);
        continue;
      }

      if (response.ok) {
        return response;
      }

      if (retryable && RETRYABLE_STATUSES.has(response.status) && attempt < maxAttempts - 1) {
        const retryAfterMs = parseRetryAfterMs(response.headers.get("retry-after"));
        await response.body?.cancel().catch(() => {});
        const waitMs = retryAfterMs ?? computeBackoffMs(attempt, this.retryBaseDelayMs);
        await delay(waitMs, effectiveSignal);
        continue;
      }

      throw await toApiError(response);
    }

    throw new RagApiError(0, "retry_exhausted", "request failed after retries");
  }

  private headers(accept: string, hasBody: boolean): Record<string, string> {
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.apiKey}`,
      Accept: accept,
    };
    if (hasBody) {
      headers["Content-Type"] = "application/json";
    }
    return headers;
  }

  private combinedSignal(signal?: AbortSignal): AbortSignal {
    const timeout = AbortSignal.timeout(this.timeoutMs);
    if (!signal) return timeout;
    return AbortSignal.any([signal, timeout]);
  }
}

function drainSseBuffer(
  buffer: string,
  onEvent: (event: StreamEvent) => void,
  flushEof: boolean,
): string {
  let remaining = buffer;
  let separator = remaining.indexOf("\n\n");
  while (separator >= 0) {
    const block = remaining.slice(0, separator);
    remaining = remaining.slice(separator + 2);
    const event = parseSseBlock(block);
    if (event) onEvent(event);
    separator = remaining.indexOf("\n\n");
  }
  if (flushEof && remaining.trim() !== "") {
    const event = parseSseBlock(remaining);
    if (event) onEvent(event);
    return "";
  }
  return remaining;
}

function stripSingleLeadingSpace(value: string): string {
  return value.startsWith(" ") ? value.slice(1) : value;
}

function parseSseBlock(block: string): StreamEvent | null {
  let eventType = "";
  let eventId = "";
  const dataLines: string[] = [];
  for (const line of block.split("\n")) {
    if (line === "" || line.startsWith(":")) continue;
    if (line.startsWith("event:")) {
      eventType = stripSingleLeadingSpace(line.slice(6)).trim();
    } else if (line.startsWith("id:")) {
      eventId = stripSingleLeadingSpace(line.slice(3)).trim();
    } else if (line.startsWith("data:")) {
      dataLines.push(stripSingleLeadingSpace(line.slice(5)));
    }
  }
  if (dataLines.length === 0) return null;
  const payload = dataLines.join("\n");
  if (payload.trim() === "") return null;

  let parsed: unknown;
  try {
    parsed = JSON.parse(payload);
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new RagPlatformError(0, "invalid_sse_event", `failed to parse SSE event JSON: ${detail}`);
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new RagPlatformError(0, "invalid_sse_event", "SSE event JSON payload must be an object");
  }
  const event = parsed as StreamEvent;
  if (!event.type && eventType) {
    event.type = eventType;
  }
  if (!event.event_id && eventId) {
    event.event_id = eventId;
  }
  return event;
}

async function toApiError(response: Response): Promise<RagApiError> {
  let code = "http_error";
  let message = "";
  try {
    const payload: unknown = await response.json();
    if (payload !== null && typeof payload === "object" && !Array.isArray(payload)) {
      const record = payload as Record<string, unknown>;
      if (typeof record.error === "string" && record.error) {
        code = record.error;
      } else if (
        record.error !== null &&
        typeof record.error === "object" &&
        !Array.isArray(record.error)
      ) {
        const nested = record.error as Record<string, unknown>;
        if (typeof nested.code === "string" && nested.code) code = nested.code;
        if (typeof nested.message === "string" && nested.message) message = nested.message;
      }
      if (typeof record.message === "string" && record.message) {
        message = record.message;
      }
    }
  } catch {
    // keep the defaults
  }
  return new RagApiError(response.status, code, message);
}

function parseRetryAfterMs(header: string | null): number | undefined {
  if (!header) return undefined;
  const trimmed = header.trim();
  if (!trimmed) return undefined;
  if (/^\d+(\.\d+)?$/.test(trimmed)) {
    const seconds = Number(trimmed);
    if (Number.isFinite(seconds) && seconds >= 0) {
      return Math.min(Math.round(seconds * 1000), MAX_RETRY_DELAY_MS);
    }
    return undefined;
  }
  const dateMs = Date.parse(trimmed);
  if (Number.isFinite(dateMs)) {
    return Math.min(Math.max(0, dateMs - Date.now()), MAX_RETRY_DELAY_MS);
  }
  return undefined;
}

function computeBackoffMs(attempt: number, baseDelayMs: number): number {
  const exp = Math.min(baseDelayMs * 2 ** attempt, MAX_RETRY_DELAY_MS);
  return Math.round(exp * (0.5 + Math.random() * 0.5));
}

function delay(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(signal.reason);
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason);
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}
