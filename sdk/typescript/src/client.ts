import type { components } from "./generated.js";

export type CancelAnswerResponse = components["schemas"]["CancelAnswerResponse"];
export type Chunk = components["schemas"]["Chunk"];
export type Citation = components["schemas"]["Citation"];
export type Conversation = components["schemas"]["Conversation"];
export type ConversationList = components["schemas"]["ConversationList"];
export type DocumentPage = components["schemas"]["DocumentPage"];
export type DocumentStatus = components["schemas"]["DocumentStatus"];
export type DocumentView = components["schemas"]["DocumentView"];
export type EvidenceSet = components["schemas"]["EvidenceSet"];
export type Folder = components["schemas"]["Folder"];
export type FolderCreateRequest = components["schemas"]["FolderCreateRequest"];
export type FolderList = components["schemas"]["FolderList"];
export type KnowledgeBase = components["schemas"]["KnowledgeBase"];
export type KnowledgeBaseCreateRequest = components["schemas"]["KnowledgeBaseCreateRequest"];
export type KnowledgeBaseList = components["schemas"]["KnowledgeBaseList"];
export type OpenAIUsage = components["schemas"]["OpenAIUsage"];
export type OpenAIChatDelta = {
  role?: string;
  content?: string;
};
export type OpenAIChatChunkChoice = {
  index: number;
  delta: OpenAIChatDelta;
  finish_reason: string | null;
};
export type OpenAIChatCompletionChunk = {
  id: string;
  object: string;
  created: number;
  model: string;
  choices: OpenAIChatChunkChoice[];
  usage?: OpenAIUsage;
  rag_status?: string;
  rag_request_id?: string;
  rag_session_id?: string;
  rag_citations?: Citation[];
};
export type OpenAIChatCompletionRequest = components["schemas"]["OpenAIChatCompletionRequest"];
export type OpenAIChatCompletionResponse = components["schemas"]["OpenAIChatCompletionResponse"];
export type OpenAIModelList = components["schemas"]["OpenAIModelList"];
export type StreamEvent = components["schemas"]["StreamEvent"];
export type TableAssetList = components["schemas"]["TableAssetList"];
export type TableQueryRequest = components["schemas"]["TableQueryRequest"];
export type TableQueryResult = components["schemas"]["TableQueryResult"];
export type Tag = components["schemas"]["Tag"];
export type TagCreateRequest = components["schemas"]["TagCreateRequest"];
export type TagList = components["schemas"]["TagList"];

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

export type ListDocumentsOptions = {
  limit?: number;
  cursor?: string;
  folderId?: string;
  tagIds?: string[];
};

export type UploadDocumentInput = {
  knowledgeBaseId: string;
  file: Blob | Uint8Array | ArrayBuffer | string;
  filename: string;
  contentType?: string;
  documentId?: string;
  folderId?: string;
  tagIds?: string[];
  tagNames?: string[];
  idempotencyKey?: string;
};

export type SearchInput = {
  query: string;
  knowledgeBaseId: string;
  sessionOverride?: string;
  tagIds?: string[];
  topK?: number;
  contextTokenLimit?: number;
};

export type FederatedSearchInput = {
  query: string;
  knowledgeBaseIds?: string[];
  maxPerKnowledgeBase?: number;
  dedupeAcrossKnowledgeBases?: boolean;
  sessionOverride?: string;
  tagIds?: string[];
  topK?: number;
  contextTokenLimit?: number;
};

export type AskInput = {
  question: string;
  knowledgeBaseId?: string;
  sessionId?: string;
  title?: string;
  requestId?: string;
  sessionOverride?: string;
  tagIds?: string[];
  signal?: AbortSignal;
  /** Optional callback invoked as streaming delta chunks arrive. */
  onDelta?: (delta: string) => void;
  /** Optional callback invoked if provisional deltas are revoked by citation/ACL validation. */
  onRevoke?: (reason?: string) => void;
};

export type AskResult = {
  sessionId: string;
  requestId: string;
  content: string;
  status: string;
  citations: Citation[];
};

export type RagApiErrorOptions = {
  requestId?: string;
  traceId?: string;
  retryAfter?: number;
};

export class RagApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly requestId?: string;
  readonly traceId?: string;
  readonly retryAfter?: number;

  constructor(status: number, code: string, message?: string, options?: RagApiErrorOptions) {
    super(message ? `${code}: ${message}` : code);
    this.name = "RagApiError";
    this.status = status;
    this.code = code;
    this.requestId = options?.requestId;
    this.traceId = options?.traceId;
    this.retryAfter = options?.retryAfter;
  }
}

export const RagPlatformError = RagApiError;
export type RagPlatformError = RagApiError;

export class RagClient {
  private readonly baseUrl: string;
  private readonly openAIBaseUrl: string;
  private readonly apiKey: string;
  private readonly timeoutMs: number;
  private readonly maxRetries: number;
  private readonly retryBaseDelayMs: number;
  private readonly fetchImpl: typeof fetch;

  constructor(options: RagClientOptions) {
    this.baseUrl = options.baseUrl.replace(/\/+$/, "");
    this.openAIBaseUrl = deriveOpenAIBaseUrl(this.baseUrl);
    this.apiKey = options.apiKey;
    this.timeoutMs = options.timeoutMs ?? DEFAULT_TIMEOUT_MS;
    this.maxRetries = Math.max(0, Math.floor(options.maxRetries ?? DEFAULT_MAX_RETRIES));
    this.retryBaseDelayMs = Math.max(0, options.retryBaseDelayMs ?? DEFAULT_RETRY_BASE_DELAY_MS);
    this.fetchImpl = options.fetch ?? globalThis.fetch;
  }

  // --- Knowledge Bases ---

  async listKnowledgeBases(signal?: AbortSignal): Promise<KnowledgeBaseList> {
    return this.request<KnowledgeBaseList>("GET", "/knowledge-bases", undefined, signal);
  }

  async getKnowledgeBase(knowledgeBaseId: string, signal?: AbortSignal): Promise<KnowledgeBase> {
    return this.request<KnowledgeBase>(
      "GET",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}`,
      undefined,
      signal,
    );
  }

  async createKnowledgeBase(
    input: KnowledgeBaseCreateRequest,
    signal?: AbortSignal,
  ): Promise<KnowledgeBase> {
    return this.request<KnowledgeBase>("POST", "/knowledge-bases", input, signal);
  }

  async deleteKnowledgeBase(knowledgeBaseId: string, signal?: AbortSignal): Promise<void> {
    await this.requestVoid(
      "DELETE",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}`,
      undefined,
      signal,
    );
  }

  // --- Documents & Uploads ---

  async listDocuments(
    knowledgeBaseId: string,
    options?: ListDocumentsOptions,
    signal?: AbortSignal,
  ): Promise<DocumentPage> {
    const query = new URLSearchParams();
    if (options?.limit !== undefined) query.set("limit", String(options.limit));
    if (options?.cursor) query.set("cursor", options.cursor);
    if (options?.folderId) query.set("folder_id", options.folderId);
    if (options?.tagIds?.length) query.set("tag_ids", options.tagIds.join(","));
    const suffix = query.toString() ? `?${query.toString()}` : "";
    return this.request<DocumentPage>(
      "GET",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents${suffix}`,
      undefined,
      signal,
    );
  }

  async uploadDocument(input: UploadDocumentInput, signal?: AbortSignal): Promise<DocumentView> {
    const form = new FormData();
    let blob: Blob;
    if (input.file instanceof Blob) {
      blob = input.file;
    } else if (typeof input.file === "string") {
      blob = new Blob([input.file], { type: input.contentType ?? "text/plain" });
    } else if (input.file instanceof ArrayBuffer) {
      blob = new Blob([input.file], { type: input.contentType ?? "application/octet-stream" });
    } else {
      const copy = new Uint8Array(input.file.byteLength);
      copy.set(input.file);
      blob = new Blob([copy.buffer], { type: input.contentType ?? "application/octet-stream" });
    }
    form.append("file", blob, input.filename);
    if (input.documentId) form.append("document_id", input.documentId);
    if (input.folderId) form.append("folder_id", input.folderId);
    if (input.tagIds?.length) form.append("tag_ids", input.tagIds.join(","));
    if (input.tagNames?.length) form.append("tag_names", input.tagNames.join(","));

    const extraHeaders: Record<string, string> = {};
    if (input.idempotencyKey) {
      extraHeaders["Idempotency-Key"] = input.idempotencyKey;
    }
    const { response, cleanup } = await this.fetchMultipart(
      `/knowledge-bases/${encodeURIComponent(input.knowledgeBaseId)}/documents`,
      form,
      extraHeaders,
      signal,
    );
    try {
      return (await response.json()) as DocumentView;
    } finally {
      cleanup();
    }
  }

  async getDocumentStatus(documentId: string, signal?: AbortSignal): Promise<DocumentStatus> {
    return this.request<DocumentStatus>(
      "GET",
      `/documents/${encodeURIComponent(documentId)}/status`,
      undefined,
      signal,
    );
  }

  async deleteDocument(documentId: string, signal?: AbortSignal): Promise<void> {
    await this.requestVoid("DELETE", `/documents/${encodeURIComponent(documentId)}`, undefined, signal);
  }

  // --- Folders & Tags ---

  async listFolders(knowledgeBaseId: string, signal?: AbortSignal): Promise<FolderList> {
    return this.request<FolderList>(
      "GET",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/folders`,
      undefined,
      signal,
    );
  }

  async createFolder(
    knowledgeBaseId: string,
    input: FolderCreateRequest,
    signal?: AbortSignal,
  ): Promise<Folder> {
    return this.request<Folder>(
      "POST",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/folders`,
      input,
      signal,
    );
  }

  async listTags(knowledgeBaseId: string, signal?: AbortSignal): Promise<TagList> {
    return this.request<TagList>(
      "GET",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tags`,
      undefined,
      signal,
    );
  }

  async createTag(
    knowledgeBaseId: string,
    input: TagCreateRequest,
    signal?: AbortSignal,
  ): Promise<Tag> {
    return this.request<Tag>(
      "POST",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tags`,
      input,
      signal,
    );
  }

  // --- Search & Federated Search ---

  async search(input: SearchInput, signal?: AbortSignal): Promise<EvidenceSet> {
    return this.request<EvidenceSet>("POST", "/search", input, signal);
  }

  async searchFederated(input: FederatedSearchInput, signal?: AbortSignal): Promise<EvidenceSet> {
    return this.request<EvidenceSet>("POST", "/search", input, signal);
  }

  // --- Conversations & Streaming ---

  async createSession(
    knowledgeBaseId: string,
    title?: string,
    signal?: AbortSignal,
  ): Promise<Conversation> {
    const body: Record<string, unknown> = { knowledge_base_id: knowledgeBaseId };
    if (title !== undefined) body.title = title;
    return this.request<Conversation>("POST", "/sessions", body, signal);
  }

  async listSessions(signal?: AbortSignal): Promise<ConversationList> {
    return this.request<ConversationList>("GET", "/sessions", undefined, signal);
  }

  async *askStream(
    input: Omit<AskInput, "onDelta" | "onRevoke">,
  ): AsyncGenerator<StreamEvent, void, void> {
    let sessionId = input.sessionId;
    if (!sessionId) {
      if (!input.knowledgeBaseId) {
        throw new Error("knowledgeBaseId is required when sessionId is absent");
      }
      const conversation = await this.createSession(input.knowledgeBaseId, input.title, input.signal);
      if (!conversation.id) throw new Error("session creation returned no id");
      sessionId = conversation.id;
    }
    const requestId = input.requestId ?? `sdk-${globalThis.crypto.randomUUID()}`;
    const askPayload: Record<string, unknown> = { query: input.question, requestId };
    if (input.sessionOverride) askPayload.sessionOverride = input.sessionOverride;
    if (input.tagIds?.length) askPayload.tagIds = input.tagIds;

    let lastSequence = 0;
    let complete = false;
    let tailTimeout = false;

    const process = (event: StreamEvent): boolean => {
      if (complete) return false;
      const sequence =
        typeof event.sequence === "number" && Number.isFinite(event.sequence) ? event.sequence : 0;
      if (event.type === "error") {
        const data =
          event.data !== null && typeof event.data === "object" && !Array.isArray(event.data)
            ? (event.data as Record<string, unknown>)
            : {};
        const rawEvent = event as Record<string, unknown>;
        const rawErr = rawEvent.error;
        let topErrCode = "";
        let topErrMsg = "";
        if (typeof rawErr === "string" && rawErr) {
          topErrCode = rawErr;
        } else if (rawErr !== null && typeof rawErr === "object" && !Array.isArray(rawErr)) {
          const errObj = rawErr as Record<string, unknown>;
          if (typeof errObj.code === "string" && errObj.code) topErrCode = errObj.code;
          else if (typeof errObj.type === "string" && errObj.type) topErrCode = errObj.type;
          if (typeof errObj.message === "string") topErrMsg = errObj.message;
        }
        const errorCode =
          (typeof data.code === "string" && data.code) ||
          (typeof rawEvent.code === "string" && rawEvent.code) ||
          topErrCode ||
          "error";
        const errorMessage =
          (typeof data.message === "string" && data.message) ||
          (typeof rawEvent.message === "string" && rawEvent.message) ||
          topErrMsg ||
          "";
        if (errorCode === "tail_timeout") {
          if (sequence > lastSequence) lastSequence = sequence;
          tailTimeout = true;
          return false;
        }
        throw new RagApiError(0, errorCode, errorMessage);
      }
      if (sequence > 0 && sequence <= lastSequence) {
        return false;
      }
      if (sequence > lastSequence) lastSequence = sequence;
      if (event.type === "complete") {
        complete = true;
      }
      return true;
    };

    let postError: unknown;
    try {
      for await (const event of this.streamEvents(
        "POST",
        `/sessions/${encodeURIComponent(sessionId)}/messages`,
        askPayload,
        input.signal,
      )) {
        if (process(event)) {
          yield event;
          if (complete) return;
        }
      }
    } catch (err) {
      if (input.signal?.aborted) throw err;
      if (lastSequence === 0 && isNonReachableFetchError(err)) throw err;
      if (isTerminalStreamApiError(err, { initialPost: lastSequence === 0 })) throw err;
      postError = err;
    }

    const maxConsecutiveReconnects = 5;
    const maxTotalReconnects = 20;
    let consecutive = 0;
    let total = 0;
    let lastError: unknown = postError;

    while (!complete && consecutive < maxConsecutiveReconnects && total < maxTotalReconnects) {
      if (!tailTimeout && lastSequence === 0 && postError === undefined) break;
      tailTimeout = false;
      total += 1;
      await delay(Math.min(250 * 2 ** consecutive, 4_000), input.signal);
      const before = lastSequence;
      const replayHeaders: Record<string, string> | undefined =
        before > 0 ? { "Last-Event-ID": `${requestId}:${before}` } : undefined;
      try {
        for await (const event of this.streamEvents(
          "GET",
          `/requests/${encodeURIComponent(requestId)}/events?stream=1&after=${before}`,
          undefined,
          input.signal,
          replayHeaders,
          { maxRetries: 0 },
        )) {
          if (process(event)) {
            yield event;
            if (complete) return;
          }
        }
      } catch (err) {
        if (input.signal?.aborted) throw err;
        if (
          err instanceof RagApiError &&
          (err.status === 404 || err.code === "not_found") &&
          lastSequence === 0 &&
          postError !== undefined
        ) {
          throw postError;
        }
        if (isTerminalStreamApiError(err)) throw err;
        lastError = err;
      }
      if (complete) return;
      if (lastSequence > before) {
        consecutive = 0;
        lastError = undefined;
        postError = undefined;
      } else {
        consecutive += 1;
      }
    }
    if (!complete) {
      if (lastError !== undefined) throw lastError;
      throw new RagApiError(
        0,
        "stream_incomplete",
        `answer stream ended before a terminal event (request ${requestId})`,
      );
    }
  }

  async ask(input: AskInput): Promise<AskResult> {
    let sessionId = input.sessionId;
    if (!sessionId) {
      if (!input.knowledgeBaseId) {
        throw new Error("knowledgeBaseId is required when sessionId is absent");
      }
      const conversation = await this.createSession(input.knowledgeBaseId, input.title, input.signal);
      if (!conversation.id) throw new Error("session creation returned no id");
      sessionId = conversation.id;
    }
    const requestId = input.requestId ?? `sdk-${globalThis.crypto.randomUUID()}`;
    let content = "";
    let hasFinalAnswer = false;
    let status = "";
    let code = "";
    let citations: Citation[] = [];
    let complete = false;

    for await (const event of this.askStream({
      question: input.question,
      sessionId,
      requestId,
      sessionOverride: input.sessionOverride,
      tagIds: input.tagIds,
      signal: input.signal,
    })) {
      const data =
        event.data !== null && typeof event.data === "object" && !Array.isArray(event.data)
          ? (event.data as Record<string, unknown>)
          : {};
      switch (event.type) {
        case "thinking":
          if (data.revoked === true) {
            content = "";
            citations = [];
            hasFinalAnswer = false;
            input.onRevoke?.(typeof data.reason === "string" ? data.reason : undefined);
          }
          break;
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
      }
    }
    if (!complete) {
      throw new Error(`answer stream ended before a terminal event (request ${requestId})`);
    }
    if (status === "FAILED" || status === "TIMEOUT" || status === "CANCELLED") {
      throw new RagApiError(0, code || status.toLowerCase(), `answer finished with status ${status}`);
    }
    return { sessionId, requestId, content, status, citations };
  }

  async cancelAnswer(requestId: string, signal?: AbortSignal): Promise<CancelAnswerResponse> {
    return this.request<CancelAnswerResponse>(
      "POST",
      `/requests/${encodeURIComponent(requestId)}/cancel`,
      undefined,
      signal,
    );
  }

  // --- Citations & Table QA ---

  async getCitation(chunkId: string, signal?: AbortSignal): Promise<Chunk> {
    return this.request<Chunk>("GET", `/chunks/${encodeURIComponent(chunkId)}`, undefined, signal);
  }

  async listTables(knowledgeBaseId: string, signal?: AbortSignal): Promise<TableAssetList> {
    return this.request<TableAssetList>(
      "GET",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tables`,
      undefined,
      signal,
    );
  }

  async queryTable(
    knowledgeBaseId: string,
    input: TableQueryRequest,
    signal?: AbortSignal,
  ): Promise<TableQueryResult> {
    return this.request<TableQueryResult>(
      "POST",
      `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tables/query`,
      input,
      signal,
    );
  }

  // --- OpenAI-Compatible Facade ---

  async listOpenAIModels(signal?: AbortSignal): Promise<OpenAIModelList> {
    const { response, cleanup } = await this.fetchUrlWithRetry(
      "GET",
      `${this.openAIBaseUrl}/models`,
      "application/json",
      undefined,
      signal,
    );
    try {
      return (await response.json()) as OpenAIModelList;
    } finally {
      cleanup();
    }
  }

  async chatCompletions(
    input: Omit<OpenAIChatCompletionRequest, "stream"> & { stream?: false },
    signal?: AbortSignal,
  ): Promise<OpenAIChatCompletionResponse> {
    if ((input as { stream?: boolean }).stream) {
      throw new Error("use chatCompletionsStream() when stream is true");
    }
    const payload = { ...input, stream: false };
    const { response, cleanup } = await this.fetchUrlWithRetry(
      "POST",
      `${this.openAIBaseUrl}/chat/completions`,
      "application/json",
      payload,
      signal,
    );
    try {
      return (await response.json()) as OpenAIChatCompletionResponse;
    } finally {
      cleanup();
    }
  }

  async *chatCompletionsStream(
    input: Omit<OpenAIChatCompletionRequest, "stream"> & { stream?: true },
    signal?: AbortSignal,
  ): AsyncGenerator<OpenAIChatCompletionChunk, void, void> {
    const payload = { ...input, stream: true };
    const { response, cleanup } = await this.fetchUrlWithRetry(
      "POST",
      `${this.openAIBaseUrl}/chat/completions`,
      "text/event-stream",
      payload,
      signal,
    );
    let sawDone = false;
    try {
      for await (const { block } of iterSseBlocks(response)) {
        const parsed = parseOpenAISseBlock(block);
        if (parsed === "DONE") {
          sawDone = true;
          return;
        }
        if (parsed) {
          yield parsed;
        }
      }
      if (!sawDone) {
        throw new RagApiError(
          0,
          "stream_incomplete",
          "OpenAI completion stream ended before [DONE]",
        );
      }
    } finally {
      cleanup();
    }
  }

  // --- Internal Transport Helpers ---

  private async request<T>(
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
  ): Promise<T> {
    const { response, cleanup } = await this.fetchWithRetry(method, path, "application/json", body, signal);
    try {
      return (await response.json()) as T;
    } finally {
      cleanup();
    }
  }

  private async requestVoid(
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
  ): Promise<void> {
    const { response, cleanup } = await this.fetchWithRetry(method, path, "application/json", body, signal);
    try {
      await response.body?.cancel().catch(() => {});
    } finally {
      cleanup();
    }
  }

  private async fetchMultipart(
    path: string,
    form: FormData,
    extraHeaders: Record<string, string>,
    signal?: AbortSignal,
  ): Promise<{ response: Response; cleanup: () => void }> {
    const { signal: effectiveSignal, cleanup } = this.combinedSignal(signal);
    let transferred = false;
    try {
      const headers: Record<string, string> = {
        Authorization: `Bearer ${this.apiKey}`,
        Accept: "application/json",
        ...extraHeaders,
      };
      const response = await this.fetchImpl(`${this.baseUrl}${path}`, {
        method: "POST",
        headers,
        body: form,
        signal: effectiveSignal,
      });
      if (!response.ok) {
        throw await toApiError(response);
      }
      transferred = true;
      return { response, cleanup };
    } finally {
      if (!transferred) {
        cleanup();
      }
    }
  }

  private async *streamEvents(
    method: string,
    path: string,
    body: unknown,
    signal?: AbortSignal,
    extraHeaders?: Record<string, string>,
    options?: { maxRetries?: number },
  ): AsyncGenerator<StreamEvent, void, void> {
    const { response, cleanup } = await this.fetchWithRetry(
      method,
      path,
      "text/event-stream",
      body,
      signal,
      extraHeaders,
      options,
    );
    try {
      for await (const { block, terminated } of iterSseBlocks(response)) {
        const event = parseSseBlock(block, terminated);
        if (event) {
          yield event;
        }
      }
    } finally {
      cleanup();
    }
  }

  private async stream(
    method: string,
    path: string,
    body: unknown,
    onEvent: (event: StreamEvent) => void,
    signal?: AbortSignal,
  ): Promise<void> {
    for await (const event of this.streamEvents(method, path, body, signal)) {
      onEvent(event);
    }
  }

  private async fetchWithRetry(
    method: string,
    path: string,
    accept: string,
    body: unknown,
    signal?: AbortSignal,
    extraHeaders?: Record<string, string>,
    options?: { maxRetries?: number },
  ): Promise<{ response: Response; cleanup: () => void }> {
    return this.fetchUrlWithRetry(
      method,
      `${this.baseUrl}${path}`,
      accept,
      body,
      signal,
      extraHeaders,
      options,
    );
  }

  private async fetchUrlWithRetry(
    method: string,
    url: string,
    accept: string,
    body: unknown,
    signal?: AbortSignal,
    extraHeaders?: Record<string, string>,
    options?: { maxRetries?: number },
  ): Promise<{ response: Response; cleanup: () => void }> {
    const normalizedMethod = method.toUpperCase();
    const retryable = RETRYABLE_METHODS.has(normalizedMethod);
    const effectiveMaxRetries =
      options?.maxRetries !== undefined
        ? Math.max(0, Math.floor(options.maxRetries))
        : this.maxRetries;
    const maxAttempts = retryable ? effectiveMaxRetries + 1 : 1;
    const { signal: effectiveSignal, cleanup } = this.combinedSignal(signal);
    const hasBody = body !== undefined && normalizedMethod !== "GET" && normalizedMethod !== "HEAD";
    const headers = this.headers(accept, hasBody, extraHeaders);
    const serializedBody = hasBody ? JSON.stringify(body) : undefined;
    let transferred = false;

    try {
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
          if (!retryable || attempt >= maxAttempts - 1 || effectiveSignal?.aborted) {
            throw err;
          }
          const waitMs = computeBackoffMs(attempt, this.retryBaseDelayMs);
          await delay(waitMs, effectiveSignal);
          continue;
        }

        if (response.ok) {
          transferred = true;
          return { response, cleanup };
        }

        if (retryable && RETRYABLE_STATUSES.has(response.status) && attempt < maxAttempts - 1) {
          const retryAfterMs = parseRetryAfterMs(response.headers.get("retry-after"));
          await response.body?.cancel().catch(() => {});
          const waitMs =
            retryAfterMs !== undefined
              ? Math.min(retryAfterMs, MAX_RETRY_DELAY_MS)
              : computeBackoffMs(attempt, this.retryBaseDelayMs);
          await delay(waitMs, effectiveSignal);
          continue;
        }

        throw await toApiError(response);
      }
    } finally {
      if (!transferred) {
        cleanup();
      }
    }

    throw new RagApiError(0, "retry_exhausted", "request failed after retries");
  }

  private headers(
    accept: string,
    hasBody: boolean,
    extraHeaders?: Record<string, string>,
  ): Record<string, string> {
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.apiKey}`,
      Accept: accept,
      ...extraHeaders,
    };
    if (hasBody) {
      headers["Content-Type"] = "application/json";
    }
    return headers;
  }

  private combinedSignal(signal?: AbortSignal): { signal?: AbortSignal; cleanup: () => void } {
    if (!Number.isFinite(this.timeoutMs) || this.timeoutMs <= 0) {
      return { signal, cleanup: () => {} };
    }
    const timeout = AbortSignal.timeout(this.timeoutMs);
    if (!signal) return { signal: timeout, cleanup: () => {} };
    return combineAbortSignals(signal, timeout);
  }
}

function combineAbortSignals(
  first: AbortSignal,
  second: AbortSignal,
): { signal: AbortSignal; cleanup: () => void } {
  if (typeof AbortSignal.any === "function") {
    return { signal: AbortSignal.any([first, second]), cleanup: () => {} };
  }
  const controller = new AbortController();
  const forward = (source: AbortSignal) => {
    if (!controller.signal.aborted) {
      controller.abort(source.reason);
    }
  };
  if (first.aborted) {
    forward(first);
    return { signal: controller.signal, cleanup: () => {} };
  }
  if (second.aborted) {
    forward(second);
    return { signal: controller.signal, cleanup: () => {} };
  }
  const onFirst = () => {
    second.removeEventListener("abort", onSecond);
    forward(first);
  };
  const onSecond = () => {
    first.removeEventListener("abort", onFirst);
    forward(second);
  };
  first.addEventListener("abort", onFirst, { once: true });
  second.addEventListener("abort", onSecond, { once: true });
  return {
    signal: controller.signal,
    cleanup: () => {
      first.removeEventListener("abort", onFirst);
      second.removeEventListener("abort", onSecond);
    },
  };
}

const NON_REACHABLE_ERROR_CODES = new Set([
  "ECONNREFUSED",
  "ENOTFOUND",
  "EHOSTUNREACH",
  "ENETUNREACH",
  "ERR_INVALID_URL",
  "ERR_UNSUPPORTED_PROTOCOL",
]);

function isNonReachableFetchError(err: unknown, visited = new WeakSet<object>()): boolean {
  if (err === null || typeof err !== "object") return false;
  if (visited.has(err)) return false;
  visited.add(err);
  const record = err as { code?: unknown; cause?: unknown; errors?: unknown };
  if (typeof record.code === "string" && NON_REACHABLE_ERROR_CODES.has(record.code)) {
    return true;
  }
  if (record.cause !== undefined && isNonReachableFetchError(record.cause, visited)) {
    return true;
  }
  if (Array.isArray(record.errors)) {
    for (const nested of record.errors) {
      if (isNonReachableFetchError(nested, visited)) {
        return true;
      }
    }
  }
  return false;
}

function isTerminalStreamApiError(err: unknown, options?: { initialPost?: boolean }): boolean {
  if (!(err instanceof RagApiError)) return false;
  if (err.status === 429 && options?.initialPost) return true;
  if (err.status === 408 || err.status === 429 || err.status === 502 || err.status === 503 || err.status === 504) {
    return false;
  }
  if (err.status < 500) return true;
  return Boolean(err.code && err.code !== "http_error");
}

function deriveOpenAIBaseUrl(baseUrl: string): string {
  if (baseUrl.endsWith("/api/v1")) {
    return `${baseUrl.slice(0, -"/api/v1".length)}/v1`;
  }
  if (baseUrl.endsWith("/v1")) {
    return baseUrl;
  }
  return `${baseUrl}/v1`;
}

async function* iterSseBlocks(
  response: Response,
): AsyncGenerator<{ block: string; terminated: boolean }, void, void> {
  const contentType = response.headers.get("content-type") ?? "";
  if (!contentType.toLowerCase().includes("text/event-stream")) {
    await response.body?.cancel().catch(() => {});
    throw new RagPlatformError(
      response.status,
      "invalid_content_type",
      `expected an event stream, got ${response.headers.get("content-type")}`,
    );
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
      buffer = buffer.replace(/\r\n/g, "\n").replace(/\r(?!$)/g, "\n");
      let separator = buffer.indexOf("\n\n");
      while (separator >= 0) {
        const block = buffer.slice(0, separator);
        buffer = buffer.slice(separator + 2);
        yield { block, terminated: true };
        separator = buffer.indexOf("\n\n");
      }
    }
    buffer += decoder.decode();
    buffer = buffer.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
    let eofSep = buffer.indexOf("\n\n");
    while (eofSep >= 0) {
      const block = buffer.slice(0, eofSep);
      buffer = buffer.slice(eofSep + 2);
      yield { block, terminated: true };
      eofSep = buffer.indexOf("\n\n");
    }
    if (buffer.trim() !== "") {
      yield { block: buffer, terminated: false };
    }
  } finally {
    if (!finished) {
      await reader.cancel().catch(() => {});
    }
    reader.releaseLock();
  }
}

function stripSingleLeadingSpace(value: string): string {
  return value.startsWith(" ") ? value.slice(1) : value;
}

function parseSseBlock(block: string, terminated = true): StreamEvent | null {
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
    // A TCP FIN mid-frame leaves an unterminated trailing JSON fragment at EOF;
    // drop it per WHATWG SSE so askStream can reconnect from lastSequence.
    if (!terminated) {
      return null;
    }
    const detail = err instanceof Error ? err.message : String(err);
    throw new RagPlatformError(0, "invalid_sse_event", `failed to parse SSE event JSON: ${detail}`);
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new RagPlatformError(0, "invalid_sse_event", "SSE event JSON payload must be an object");
  }
  const record = parsed as Record<string, unknown>;
  if (eventType === "error") {
    const rawType = typeof record.type === "string" ? record.type : "";
    record.type = "error";
    if (rawType && rawType !== "error") {
      const nested =
        record.data !== null && typeof record.data === "object" && !Array.isArray(record.data)
          ? (record.data as Record<string, unknown>)
          : undefined;
      const hasCode =
        (typeof record.code === "string" && record.code !== "") ||
        (typeof nested?.code === "string" && nested.code !== "") ||
        (record.error !== undefined && record.error !== null);
      if (!hasCode) {
        record.code = rawType;
      }
    }
  } else if (!record.type && eventType) {
    record.type = eventType;
  }
  const event = record as StreamEvent;
  if (!event.event_id && eventId) {
    event.event_id = eventId;
  }
  return event;
}

function parseOpenAISseBlock(block: string): OpenAIChatCompletionChunk | "DONE" | null {
  let eventType = "";
  const dataLines: string[] = [];
  for (const line of block.split("\n")) {
    if (line === "" || line.startsWith(":")) continue;
    if (line.startsWith("event:")) {
      eventType = stripSingleLeadingSpace(line.slice(6)).trim();
    } else if (line.startsWith("data:")) {
      dataLines.push(stripSingleLeadingSpace(line.slice(5)));
    }
  }
  if (dataLines.length === 0) return null;
  const payload = dataLines.join("\n");
  if (payload.trim() === "") return null;
  if (payload.trim() === "[DONE]") return "DONE";
  let parsed: unknown;
  try {
    parsed = JSON.parse(payload);
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new RagPlatformError(0, "invalid_sse_event", `failed to parse OpenAI SSE JSON: ${detail}`);
  }
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new RagPlatformError(0, "invalid_sse_event", "OpenAI SSE JSON payload must be an object");
  }
  const record = parsed as Record<string, unknown>;
  if ("error" in record && record.error !== undefined && record.error !== null) {
    let code = "stream_error";
    let message = "";
    if (typeof record.error === "string") {
      code = record.error || code;
    } else if (typeof record.error === "object" && !Array.isArray(record.error)) {
      const errObj = record.error as Record<string, unknown>;
      if (typeof errObj.code === "string" && errObj.code) code = errObj.code;
      else if (typeof errObj.type === "string" && errObj.type) code = errObj.type;
      if (typeof errObj.message === "string") message = errObj.message;
    }
    throw new RagApiError(0, code, message);
  }
  if (eventType === "error" || record.type === "error") {
    const nested =
      record.data !== null && typeof record.data === "object" && !Array.isArray(record.data)
        ? (record.data as Record<string, unknown>)
        : undefined;
    const rawType = typeof record.type === "string" ? record.type : "";
    const code =
      (typeof record.code === "string" && record.code) ||
      (typeof nested?.code === "string" && nested.code) ||
      (eventType === "error" && rawType && rawType !== "error" ? rawType : "") ||
      "stream_error";
    const message =
      (typeof record.message === "string" && record.message) ||
      (typeof nested?.message === "string" && nested.message) ||
      "";
    throw new RagApiError(0, code, message);
  }
  return parsed as OpenAIChatCompletionChunk;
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
  const requestId = response.headers.get("x-request-id")?.trim() || undefined;
  const traceId = response.headers.get("x-trace-id")?.trim() || undefined;
  const retryAfterMs = parseRetryAfterMs(response.headers.get("retry-after"));
  const retryAfter = retryAfterMs !== undefined ? retryAfterMs / 1000 : undefined;
  return new RagApiError(response.status, code, message, { requestId, traceId, retryAfter });
}

function parseRetryAfterMs(header: string | null): number | undefined {
  if (!header) return undefined;
  const trimmed = header.trim();
  if (!trimmed) return undefined;
  if (/^\d+(\.\d+)?$/.test(trimmed)) {
    const seconds = Number(trimmed);
    const ms = Math.round(seconds * 1000);
    if (Number.isFinite(seconds) && seconds >= 0 && Number.isFinite(ms)) {
      return ms;
    }
    return undefined;
  }
  const dateMs = Date.parse(trimmed);
  if (Number.isFinite(dateMs)) {
    return Math.max(0, dateMs - Date.now());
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
