import { ApiError, api, streamGet, streamPost } from "./client";
import { friendlyStreamIncompleteMessage } from "./errorMessages";
import type { StreamEvent } from "./types";

export type AnswerStreamPhase = "connecting" | "streaming" | "reconnecting";

export type AnswerStreamOptions = {
  conversationId: string;
  query: string;
  requestId: string;
  tagIds?: string[];
  signal: AbortSignal;
  onEvent: (event: StreamEvent) => void;
  onStatus?: (phase: AnswerStreamPhase) => void;
  reconnectDelaysMs?: number[];
  maxTotalReconnects?: number;
};

// The POST stream can end at the tail timeout without reaching a terminal
// event. Reconnect against the persisted replay endpoint from the last sequence
// the client saw; the server keeps polling until the answer is terminal.
const defaultReconnectDelays = [250, 500, 1000, 2000, 4000];
const DEFAULT_MAX_TOTAL_RECONNECTS = 60;

export function jitterDelayMs(baseDelayMs: number, random: () => number = Math.random): number {
  if (!Number.isFinite(baseDelayMs) || baseDelayMs <= 0) return 0;
  // Apply ±25% randomized jitter to prevent reconnect thundering herds across clients.
  const factor = 0.75 + random() * 0.5;
  return Math.max(0, Math.round(baseDelayMs * factor));
}

export function cancelAnswerRequest(requestId: string): Promise<void> {
  return api<void>(`/requests/${encodeURIComponent(requestId)}/cancel`, { method: "POST" });
}

export async function streamAnswer(options: AnswerStreamOptions): Promise<void> {
  let lastSequence = 0;
  let complete = false;
  let accumulatedDelta = "";
  let postError: unknown;
  let notFoundDuringPostRecovery = false;

  const handle = (event: StreamEvent) => {
    if (options.signal.aborted || complete) return;
    const isError = event.type === "error";
    // tail_timeout is a non-terminal transport hint emitted with sequence=0 when
    // the server-side SSE tail budget expires; ignore it so the reconnect loop
    // resumes cleanly from lastSequence without surfacing a false error.
    if (isError && event.data?.code === "tail_timeout") return;
    if (
      isError &&
      event.data?.code === "not_found" &&
      lastSequence === 0 &&
      postError !== undefined
    ) {
      notFoundDuringPostRecovery = true;
      return;
    }
    const seq = typeof event.sequence === "number" && Number.isFinite(event.sequence) ? event.sequence : 0;
    if (!isError && seq > 0 && seq <= lastSequence) return;
    if (seq > lastSequence) {
      lastSequence = seq;
    }
    if (event.type === "thinking" && event.data?.revoked === true) {
      accumulatedDelta = "";
      options.onStatus?.("streaming");
      options.onEvent(event);
      return;
    }
    if (event.type === "delta") {
      const rawDelta = event.data?.delta ?? event.data?.content ?? event.data?.text;
      const delta = typeof rawDelta === "string" ? rawDelta : "";
      options.onStatus?.("streaming");
      if (!delta) return;
      accumulatedDelta += delta;
      options.onEvent({
        ...event,
        data: {
          ...event.data,
          delta,
          accumulated: accumulatedDelta,
        },
      });
      return;
    }
    if (event.type === "complete" || isError) {
      complete = true;
    } else {
      options.onStatus?.("streaming");
    }
    options.onEvent(event);
  };

  options.onStatus?.("connecting");
  try {
    await streamPost(
      `/sessions/${encodeURIComponent(options.conversationId)}/messages`,
      {
        query: options.query,
        requestId: options.requestId,
        ...(options.tagIds && options.tagIds.length > 0 ? { tagIds: options.tagIds } : {}),
      },
      handle,
      { signal: options.signal },
    );
  } catch (cause) {
    if (options.signal.aborted) throw cause;
    if (isNonRetryableError(cause)) throw cause;
    // Before any event has arrived, only attempt replay if the failure could
    // have occurred after the backend persisted the request (network drop or
    // proxy/unstructured 5xx). A structured API 5xx response means the handler
    // rejected the request before starting the stream.
    if (lastSequence === 0 && !couldHavePersisted(cause)) throw cause;
    postError = cause;
  }
  if (complete) return;
  if (options.signal.aborted) throw abortError();

  const delays = options.reconnectDelaysMs ?? defaultReconnectDelays;
  const maxTotalReconnects = options.maxTotalReconnects ?? DEFAULT_MAX_TOTAL_RECONNECTS;
  let lastError: unknown;
  let attempt = 0;
  let totalReconnects = 0;
  while (attempt < delays.length && totalReconnects < maxTotalReconnects) {
    if (options.signal.aborted) throw abortError();
    const delay = jitterDelayMs(delays[attempt]);
    totalReconnects += 1;
    options.onStatus?.("reconnecting");
    await sleep(delay, options.signal);
    const after = lastSequence;
    const path = `/requests/${encodeURIComponent(options.requestId)}/events?stream=1&after=${after}`;
    notFoundDuringPostRecovery = false;
    try {
      await streamGet(path, handle, {
        signal: options.signal,
        headers: after > 0 ? { "Last-Event-ID": `${options.requestId}:${after}` } : {},
      });
    } catch (cause) {
      if (options.signal.aborted) throw cause;
      if (
        cause instanceof ApiError &&
        (cause.status === 404 || cause.code === "not_found") &&
        lastSequence === 0 &&
        postError !== undefined
      ) {
        throw postError;
      }
      if (isNonRetryableError(cause)) throw cause;
      lastError = cause;
    }
    if (notFoundDuringPostRecovery) throw postError;
    if (complete) return;
    // Reset backoff & consecutive-failure budget whenever forward progress arrived
    // so long healthy generations across multiple server tail windows never terminate early.
    if (lastSequence > after) {
      attempt = 0;
      lastError = undefined;
      postError = undefined;
    } else {
      attempt += 1;
    }
  }
  if (lastError !== undefined) throw lastError;
  if (postError !== undefined) throw postError;
  throw new Error(friendlyStreamIncompleteMessage());
}

function isNonRetryableError(cause: unknown): boolean {
  if (!(cause instanceof ApiError)) return false;
  return (cause.status >= 400 && cause.status < 500) || cause.code === "invalid_content_type";
}

function couldHavePersisted(cause: unknown): boolean {
  if (!(cause instanceof ApiError)) return true;
  if (cause.status === 0 || cause.status === 502 || cause.status === 504) return true;
  return cause.status >= 500 && !cause.code;
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(abortError());
      return;
    }
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

function abortError(): Error {
  return new DOMException("The answer stream was aborted", "AbortError");
}
