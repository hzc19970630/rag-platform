import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "./client";
import { streamAnswer, type AnswerStreamPhase } from "./answerStream";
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
});
