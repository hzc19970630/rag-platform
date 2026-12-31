import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { ApiError } from "./client";
import { cancelAnswerRequest, jitterDelayMs, streamAnswer, type AnswerStreamPhase } from "./answerStream";
import type { StreamEvent } from "./types";

function eventBlock(sequence: number, type: string, data: Record<string, unknown>): string {
  const payload = { event_id: `req-1:${sequence}`, request_id: "req-1", sequence, type, data };
  return `id: req-1:${sequence}\nevent: ${type}\ndata: ${JSON.stringify(payload)}\n\n`;
}

function sseResponse(blocks: string[]): Response {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const block of blocks) controller.enqueue(new TextEncoder().encode(block));
      controller.close();
    },
  });
  return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
}

describe("streamAnswer", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("resumes from the last sequence after the POST stream ends early", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "status", { state: "RETRIEVING" }),
          eventBlock(2, "answer", { content: "partial", status: "COMPLETED" }),
        ]),
      )
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(2, "answer", { content: "partial", status: "COMPLETED" }),
          eventBlock(3, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const phases: AnswerStreamPhase[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0],
      onEvent: (event) => events.push(event),
      onStatus: (phase) => phases.push(phase),
    });

    expect(events.map((event) => event.sequence)).toEqual([1, 2, 3]);
    expect(phases).toContain("reconnecting");
    expect(fetchMock).toHaveBeenCalledTimes(2);
    const resumeURL = String(fetchMock.mock.calls[1][0]);
    expect(resumeURL).toContain("/requests/req-1/events?stream=1&after=2");
    const resumeInit = fetchMock.mock.calls[1][1] as RequestInit;
    expect((resumeInit.headers as Record<string, string>)["Last-Event-ID"]).toBe("req-1:2");
  });

  it("stops without reconnecting when the POST stream completes", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      sseResponse([
        eventBlock(1, "answer", { content: "answer", status: "COMPLETED" }),
        eventBlock(2, "complete", { status: "COMPLETED" }),
      ]),
    );
    vi.stubGlobal("fetch", fetchMock);

    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      onEvent: () => undefined,
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("propagates an aborted stream without reconnecting", async () => {
    const controller = new AbortController();
    controller.abort();
    const fetchMock = vi.fn().mockImplementation((_url: string, init: RequestInit) => {
      if (init.signal?.aborted) {
        return Promise.reject(new DOMException("aborted", "AbortError"));
      }
      return Promise.resolve(sseResponse([]));
    });
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-1",
        signal: controller.signal,
        onEvent: () => undefined,
      }),
    ).rejects.toMatchObject({ name: "AbortError" });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("ignores replayed events at or below the last sequence", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(sseResponse([eventBlock(1, "status", { state: "RECEIVED" })]))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "status", { state: "RECEIVED" }),
          eventBlock(2, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const sequences: number[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: (event) => sequences.push(event.sequence),
    });

    expect(sequences).toEqual([1, 2]);
  });

  it("delivers sequence=0 error events and terminates without reconnecting (R6)", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      sseResponse([
        eventBlock(0, "error", { code: "model_error", message: "provider unavailable" }),
      ]),
    );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const phases: AnswerStreamPhase[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0, 0],
      onEvent: (event) => events.push(event),
      onStatus: (phase) => phases.push(phase),
    });

    expect(events).toHaveLength(1);
    expect(events[0].type).toBe("error");
    expect(events[0].data?.message).toBe("provider unavailable");
    expect(phases).not.toContain("reconnecting");
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("delivers terminal error frames with sequence <= lastSequence after status frames without reconnecting (R6)", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      sseResponse([
        eventBlock(1, "status", { state: "RETRIEVING" }),
        eventBlock(0, "error", { code: "timeout", message: "stream timed out" }),
      ]),
    );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0],
      onEvent: (event) => events.push(event),
    });

    expect(events.map((event) => event.type)).toEqual(["status", "error"]);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("ignores non-terminal tail_timeout error frames (sequence=0) and resumes via replay reconnect", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "status", { state: "RETRIEVING" }),
          eventBlock(0, "error", {
            code: "tail_timeout",
            message: "the answer is still running; reconnect to /api/v1/requests/req-1/events",
          }),
        ]),
      )
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(2, "answer", { content: "final answer", status: "COMPLETED" }),
          eventBlock(3, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const phases: AnswerStreamPhase[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: (event) => events.push(event),
      onStatus: (phase) => phases.push(phase),
    });

    expect(events.map((event) => ({ seq: event.sequence, type: event.type }))).toEqual([
      { seq: 1, type: "status" },
      { seq: 2, type: "answer" },
      { seq: 3, type: "complete" },
    ]);
    expect(phases).toContain("reconnecting");
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(String(fetchMock.mock.calls[1][0])).toContain("/requests/req-1/events?stream=1&after=1");
  });

  it("throws immediately on structured API 5xx during POST without probing replay", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(JSON.stringify({ error: "queue_unavailable", message: "queue down" }), {
        status: 503,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-1",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0],
        onEvent: () => undefined,
      }),
    ).rejects.toMatchObject({ status: 503, code: "queue_unavailable" });

    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("re-throws the original gateway 502 error instead of masking it as 404 when replay returns 404 on sequence 0", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("Bad Gateway", { status: 502, statusText: "Bad Gateway" }))
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: "not_found", message: "request not found" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const err = await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: () => undefined,
    }).catch((cause: unknown) => cause);

    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(502);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("re-throws the original network error when POST fails with a network drop and replay returns 404", async () => {
    const networkErr = new TypeError("Failed to fetch");
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(networkErr)
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: "not_found", message: "request not found" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-1",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0],
        onEvent: () => undefined,
      }),
    ).rejects.toBe(networkErr);

    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("recovers via replay when POST fails with a network drop after backend persisted the request", async () => {
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new TypeError("connection reset"))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "answer", { content: "recovered", status: "COMPLETED" }),
          eventBlock(2, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: (event) => events.push(event),
    });

    expect(events.map((event) => event.type)).toEqual(["answer", "complete"]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("delivers incremental delta events with accumulated text and deduplicates across reconnect", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "status", { state: "GENERATING" }),
          eventBlock(2, "delta", { delta: "Hello " }),
          eventBlock(3, "delta", { delta: "" }),
        ]),
      )
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(2, "delta", { delta: "Hello " }),
          eventBlock(4, "delta", { delta: "world [1]." }),
          eventBlock(5, "answer", { content: "Hello world [1].", citations: [], status: "COMPLETED" }),
          eventBlock(6, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const phases: AnswerStreamPhase[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-1",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: (event) => events.push(event),
      onStatus: (phase) => phases.push(phase),
    });

    expect(events.map((event) => ({ seq: event.sequence, type: event.type }))).toEqual([
      { seq: 1, type: "status" },
      { seq: 2, type: "delta" },
      { seq: 4, type: "delta" },
      { seq: 5, type: "answer" },
      { seq: 6, type: "complete" },
    ]);
    expect(events[1].data).toMatchObject({ delta: "Hello ", accumulated: "Hello " });
    expect(events[2].data).toMatchObject({ delta: "world [1].", accumulated: "Hello world [1]." });
    expect(phases).toContain("streaming");
    expect(phases).toContain("reconnecting");
    expect(String(fetchMock.mock.calls[1][0])).toContain("/requests/req-1/events?stream=1&after=3");
  });

  it("ignores trailing events after complete and throws AbortError even with empty reconnectDelaysMs", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      sseResponse([
        eventBlock(1, "answer", { content: "done", status: "COMPLETED" }),
        eventBlock(2, "complete", { status: "COMPLETED" }),
        eventBlock(3, "delta", { delta: "trailing-noise" }),
      ]),
    );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-post-complete",
      signal: new AbortController().signal,
      onEvent: (event) => events.push(event),
    });
    expect(events.map((e) => e.type)).toEqual(["answer", "complete"]);

    const controller = new AbortController();
    vi.stubGlobal("fetch", vi.fn().mockResolvedValueOnce(
      new Response(new ReadableStream<Uint8Array>({
        start(streamCtrl) {
          controller.abort();
          streamCtrl.enqueue(new TextEncoder().encode(eventBlock(1, "status", { state: "RETRIEVING" })));
          streamCtrl.close();
        },
      }), { status: 200, headers: { "Content-Type": "text/event-stream" } }),
    ));

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-abort-no-delay",
        signal: controller.signal,
        reconnectDelaysMs: [],
        onEvent: () => undefined,
      }),
    ).rejects.toMatchObject({ name: "AbortError" });
  });

  it("resets reconnect attempt budget whenever forward progress advances lastSequence", async () => {
    // 5 reconnects with only 2 delay slots: every reconnect advances sequence, so generation finishes cleanly.
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(sseResponse([eventBlock(1, "status", { state: "RETRIEVING" })]))
      .mockResolvedValueOnce(sseResponse([eventBlock(2, "delta", { delta: "A" })]))
      .mockResolvedValueOnce(sseResponse([eventBlock(3, "delta", { delta: "B" })]))
      .mockResolvedValueOnce(sseResponse([eventBlock(4, "delta", { delta: "C" })]))
      .mockResolvedValueOnce(sseResponse([eventBlock(5, "delta", { delta: "D" })]))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(6, "answer", { content: "ABCD", citations: [], status: "COMPLETED" }),
          eventBlock(7, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "long generation",
      requestId: "req-long",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0],
      onEvent: (event) => events.push(event),
    });

    expect(fetchMock).toHaveBeenCalledTimes(6);
    expect(events.map((e) => e.sequence)).toEqual([1, 2, 3, 4, 5, 6, 7]);
  });

  it("terminates after consecutive reconnect failures without progress and honors outer safety cap", async () => {
    // 1) No progress across reconnectDelaysMs.length consecutive reconnects -> stops after 2 retries.
    const stalledFetch = vi
      .fn()
      .mockResolvedValueOnce(sseResponse([eventBlock(1, "status", { state: "RETRIEVING" })]))
      .mockResolvedValueOnce(sseResponse([]))
      .mockResolvedValueOnce(sseResponse([]));
    vi.stubGlobal("fetch", stalledFetch);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "stalled",
        requestId: "req-stalled",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0, 0],
        onEvent: () => undefined,
      }),
    ).rejects.toThrow(i18n.t("errors.streamIncomplete"));
    expect(stalledFetch).toHaveBeenCalledTimes(3);

    // 2) Infinite non-terminal stream -> bounded by maxTotalReconnects outer safety cap.
    let seq = 1;
    const endlessFetch = vi.fn().mockImplementation(async () =>
      sseResponse([eventBlock(seq++, "status", { state: "GENERATING" })]),
    );
    vi.stubGlobal("fetch", endlessFetch);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "endless",
        requestId: "req-endless",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0, 0],
        maxTotalReconnects: 4,
        onEvent: () => undefined,
      }),
    ).rejects.toThrow(i18n.t("errors.streamIncomplete"));
    // 1 POST + 4 reconnect GETs
    expect(endlessFetch).toHaveBeenCalledTimes(5);
  });

  it("applies ±25% randomized jitter to reconnect backoff delays", () => {
    expect(jitterDelayMs(0)).toBe(0);
    expect(jitterDelayMs(-100)).toBe(0);
    expect(jitterDelayMs(1000, () => 0)).toBe(750);
    expect(jitterDelayMs(1000, () => 0.5)).toBe(1000);
    expect(jitterDelayMs(1000, () => 1)).toBe(1250);
    for (let i = 0; i < 20; i += 1) {
      const value = jitterDelayMs(400);
      expect(value).toBeGreaterThanOrEqual(300);
      expect(value).toBeLessThanOrEqual(500);
    }
  });

  it("reconnects via replay when the POST stream rejects with a status-0 idle timeout", async () => {
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new ApiError(0, "timed out", "stream_idle_timeout"))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(1, "answer", { content: "after idle timeout", status: "COMPLETED" }),
          eventBlock(2, "complete", { status: "COMPLETED" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-idle",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0],
      onEvent: (event) => events.push(event),
    });

    expect(events.map((e) => e.type)).toEqual(["answer", "complete"]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("posts server-side cancel with URL-encoded requestId", async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(JSON.stringify({ status: "CANCELLED" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await cancelAnswerRequest("req/123?x=1");

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0][0])).toContain("/requests/req%2F123%3Fx%3D1/cancel");
    expect((fetchMock.mock.calls[0][1] as RequestInit).method).toBe("POST");
  });

  it("re-throws postError without emitting not_found when replay returns an SSE error(not_found) frame at sequence 0", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("Bad Gateway", { status: 502, statusText: "Bad Gateway" }))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(0, "error", { code: "not_found", message: "request not found" }),
        ]),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const err = await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-sse-404",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0],
      onEvent: (event) => events.push(event),
    }).catch((cause: unknown) => cause);

    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(502);
    expect(events).toEqual([]);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("delivers non-error events with sequence=0 and clears postError after forward progress", async () => {
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new TypeError("transient drop"))
      .mockResolvedValueOnce(
        sseResponse([
          eventBlock(0, "status", { state: "QUEUED" }),
          eventBlock(1, "delta", { delta: "Hello" }),
        ]),
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: "not_found", message: "evicted" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const events: StreamEvent[] = [];
    const err = await streamAnswer({
      conversationId: "conv-1",
      query: "question",
      requestId: "req-seq0",
      signal: new AbortController().signal,
      reconnectDelaysMs: [0, 0],
      onEvent: (event) => events.push(event),
    }).catch((cause: unknown) => cause);

    // sequence=0 status event was NOT dropped, and because sequence advanced to 1,
    // postError was cleared so the later 404 surfaces as 404 (not the old TypeError).
    expect(events.map((e) => ({ seq: e.sequence, type: e.type }))).toEqual([
      { seq: 0, type: "status" },
      { seq: 1, type: "delta" },
    ]);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(404);
  });

  it("fails fast without retrying when POST or reconnect replay returns non-SSE Content-Type (invalid_content_type)", async () => {
    // 1) Initial POST returns 200 text/html (e.g. proxy login page) -> throws immediately without reconnect.
    const postHtmlFetch = vi.fn().mockResolvedValueOnce(
      new Response("<html><body>Sign in</body></html>", {
        status: 200,
        headers: { "Content-Type": "text/html; charset=utf-8" },
      }),
    );
    vi.stubGlobal("fetch", postHtmlFetch);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-html-post",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0, 0, 0, 0, 0],
        onEvent: () => undefined,
      }),
    ).rejects.toMatchObject({ status: 200, code: "invalid_content_type" });
    expect(postHtmlFetch).toHaveBeenCalledTimes(1);

    // 2) Initial POST emits one event then ends; reconnect GET returns 200 text/html -> fails fast on first replay.
    const replayHtmlFetch = vi
      .fn()
      .mockResolvedValueOnce(sseResponse([eventBlock(1, "status", { state: "RETRIEVING" })]))
      .mockResolvedValueOnce(
        new Response("<html><body>Proxy Error</body></html>", {
          status: 200,
          headers: { "Content-Type": "text/html; charset=utf-8" },
        }),
      );
    vi.stubGlobal("fetch", replayHtmlFetch);

    await expect(
      streamAnswer({
        conversationId: "conv-1",
        query: "question",
        requestId: "req-html-replay",
        signal: new AbortController().signal,
        reconnectDelaysMs: [0, 0, 0, 0, 0],
        onEvent: () => undefined,
      }),
    ).rejects.toMatchObject({ status: 200, code: "invalid_content_type" });
    expect(replayHtmlFetch).toHaveBeenCalledTimes(2);
  });
});
