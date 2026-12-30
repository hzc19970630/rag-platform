import assert from "node:assert/strict";
import { test } from "node:test";

import { RagApiError, RagClient, RagPlatformError } from "./client";

const sse = [
  'event: answer\ndata: {"request_id":"req-1","sequence":1,"type":"answer","data":{"content":"answer text","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}\n\n',
  'event: complete\ndata: {"request_id":"req-1","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\n\n',
].join("");

function fakeFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
  const auth = new Headers(init?.headers).get("Authorization");
  assert.equal(auth, "Bearer test-key");
  if (url.endsWith("/knowledge-bases")) {
    return Promise.resolve(Response.json({ items: [{ id: "kb1" }] }));
  }
  if (url.endsWith("/search")) {
    const body = JSON.parse(String(init?.body ?? "{}")) as { knowledgeBaseId?: string };
    if (body.knowledgeBaseId === "kb-forbidden") {
      return Promise.resolve(Response.json({ error: "forbidden", message: "outside scope" }, { status: 403 }));
    }
    return Promise.resolve(Response.json({ items: [{ chunkId: "c1" }] }));
  }
  if (url.endsWith("/sessions")) {
    return Promise.resolve(Response.json({ id: "s1" }, { status: 201 }));
  }
  if (url.endsWith("/sessions/s1/messages")) {
    return Promise.resolve(new Response(sse, { headers: { "content-type": "text/event-stream" } }));
  }
  if (url.endsWith("/chunks/c1")) {
    return Promise.resolve(Response.json({ chunkId: "c1", content: "hello", sourcePath: "doc.md" }));
  }
  if (url.endsWith("/documents/d1/status")) {
    return Promise.resolve(Response.json({ contentReady: true }));
  }
  return Promise.resolve(Response.json({ error: "not_found" }, { status: 404 }));
}

function client(fetchImpl: typeof fetch = fakeFetch as typeof fetch, extra: Partial<{ maxRetries: number; retryBaseDelayMs: number }> = {}): RagClient {
  return new RagClient({
    baseUrl: "http://test/api/v1",
    apiKey: "test-key",
    fetch: fetchImpl,
    retryBaseDelayMs: 1,
    ...extra,
  });
}

function chunkedSseResponse(chunks: string[]): Response {
  const encoder = new TextEncoder();
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(encoder.encode(chunk));
      }
      controller.close();
    },
  });
  return new Response(body, { headers: { "content-type": "text/event-stream" } });
}

test("search returns evidence and citation lookup works", async () => {
  const api = client();
  const evidence = await api.search({ query: "hello", knowledgeBaseId: "kb1" });
  assert.equal(evidence.items?.[0]?.chunkId, "c1");
  const chunk = await api.getCitation("c1");
  assert.equal(chunk.sourcePath, "doc.md");
  assert.equal((await api.getDocumentStatus("d1")).contentReady, true);
});

test("ask streams answer and citations", async () => {
  const result = await client().ask({ sessionId: "s1", question: "hello", requestId: "req-1" });
  assert.equal(result.content, "answer text");
  assert.equal(result.status, "COMPLETED");
  assert.equal(result.citations[0]?.chunkId, "c1");
});

test("ask creates a session when absent", async () => {
  const result = await client().ask({ knowledgeBaseId: "kb1", question: "hello", requestId: "req-1" });
  assert.equal(result.sessionId, "s1");
});

test("forbidden knowledge base becomes a typed error", async () => {
  await assert.rejects(
    () => client().search({ query: "hello", knowledgeBaseId: "kb-forbidden" }),
    (error: unknown) => error instanceof RagApiError && error.status === 403 && error.code === "forbidden",
  );
});

test("SSE parser handles CRLF framing even split across chunks", async () => {
  const crlfFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: answer\r\ndata: {"request_id":"req-crlf","sequence":1,"type":"answer","data":{"content":"crlf answer","citations":[],"status":"COMPLETED"}}\r',
        '\n\r\nevent: complete\r\ndata: {"request_id":"req-crlf","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\r\n\r\n',
      ]),
    )) as unknown as typeof fetch;

  const result = await client(crlfFetch).ask({ sessionId: "s1", question: "q", requestId: "req-crlf" });
  assert.equal(result.content, "crlf answer");
  assert.equal(result.status, "COMPLETED");
});

test("SSE parser flushes remaining buffer on stream EOF without trailing blank line", async () => {
  const eofFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: answer\ndata: {"request_id":"req-eof","sequence":1,"type":"answer","data":{"content":"eof answer","status":"COMPLETED"}}\n\n',
        'event: complete\ndata: {"request_id":"req-eof","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}',
      ]),
    )) as unknown as typeof fetch;

  const result = await client(eofFetch).ask({ sessionId: "s1", question: "q", requestId: "req-eof" });
  assert.equal(result.content, "eof answer");
  assert.equal(result.status, "COMPLETED");
});

test("SSE parser handles event: delta streaming and avoids duplication with final answer", async () => {
  const receivedDeltas: string[] = [];
  const deltaOnlyFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: delta\ndata: {"request_id":"req-d1","sequence":1,"data":{"delta":"Hello "}}\n\n',
        'event: delta\ndata: {"request_id":"req-d1","sequence":2,"type":"delta","data":{"text":"world"}}\n\n',
        'event: complete\ndata: {"request_id":"req-d1","sequence":3,"type":"complete","data":{"status":"COMPLETED"}}\n\n',
      ]),
    )) as unknown as typeof fetch;

  const res1 = await client(deltaOnlyFetch).ask({
    sessionId: "s1",
    question: "q",
    requestId: "req-d1",
    onDelta: (d) => receivedDeltas.push(d),
  });
  assert.equal(res1.content, "Hello world");
  assert.deepEqual(receivedDeltas, ["Hello ", "world"]);

  const deltaThenAnswerFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: delta\ndata: {"request_id":"req-d2","sequence":1,"type":"delta","data":{"delta":"Hello "}}\n\n',
        'event: answer\ndata: {"request_id":"req-d2","sequence":2,"type":"answer","data":{"content":"Hello world [1]","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}\n\n',
        'event: complete\ndata: {"request_id":"req-d2","sequence":3,"type":"complete","data":{"status":"COMPLETED"}}\n\n',
      ]),
    )) as unknown as typeof fetch;

  const res2 = await client(deltaThenAnswerFetch).ask({
    sessionId: "s1",
    question: "q",
    requestId: "req-d2",
  });
  assert.equal(res2.content, "Hello world [1]");
  assert.equal(res2.citations[0]?.chunkId, "c1");
});

test("SSE parser wraps invalid or non-object JSON in RagPlatformError", async () => {
  for (const frame of [
    "event: answer\ndata: {not valid json\n\n",
    "event: answer\ndata: null\n\n",
    "event: answer\ndata: [1, 2, 3]\n\n",
  ]) {
    const badJsonFetch = (() =>
      Promise.resolve(chunkedSseResponse([frame]))) as unknown as typeof fetch;

    await assert.rejects(
      () => client(badJsonFetch).ask({ sessionId: "s1", question: "q", requestId: "req-bad" }),
      (error: unknown) =>
        error instanceof RagPlatformError &&
        error instanceof RagApiError &&
        error.code === "invalid_sse_event",
    );
  }
});

test("toApiError guards against null and non-object JSON error payloads", async () => {
  for (const body of ["null", '["err"]', '"plain string"', "42"]) {
    const nullErrFetch = (() =>
      Promise.resolve(
        new Response(body, { status: 500, headers: { "content-type": "application/json" } }),
      )) as unknown as typeof fetch;

    await assert.rejects(
      () => client(nullErrFetch).listKnowledgeBases(),
      (error: unknown) => error instanceof RagApiError && error.status === 500 && error.code === "http_error",
    );
  }

  const nestedErrFetch = (() =>
    Promise.resolve(
      Response.json({ error: { code: "quota_exceeded", message: "daily limit" } }, { status: 400 }),
    )) as unknown as typeof fetch;

  await assert.rejects(
    () => client(nestedErrFetch).listKnowledgeBases(),
    (error: unknown) =>
      error instanceof RagApiError &&
      error.status === 400 &&
      error.code === "quota_exceeded" &&
      error.message.includes("daily limit"),
  );
});

test("transient 503 and 429 on safe GET retry with Retry-After and succeed", async () => {
  let calls = 0;
  const flakyFetch = (() => {
    calls++;
    if (calls === 1) {
      return Promise.resolve(
        Response.json({ error: "unavailable" }, { status: 503, headers: { "retry-after": "0" } }),
      );
    }
    if (calls === 2) {
      return Promise.resolve(
        Response.json({ error: "rate_limited" }, { status: 429, headers: { "retry-after": "0" } }),
      );
    }
    return Promise.resolve(Response.json({ items: [{ id: "kb-recovered" }] }));
  }) as unknown as typeof fetch;

  const list = await client(flakyFetch, { maxRetries: 2 }).listKnowledgeBases();
  assert.equal(calls, 3);
  assert.equal(list.items?.[0]?.id, "kb-recovered");
});

test("transient network error on GET retries, while non-idempotent POST does not retry", async () => {
  let getCalls = 0;
  const netErrGetFetch = (() => {
    getCalls++;
    if (getCalls === 1) {
      return Promise.reject(new TypeError("network reset"));
    }
    return Promise.resolve(Response.json({ contentReady: true }));
  }) as unknown as typeof fetch;

  const status = await client(netErrGetFetch, { maxRetries: 2 }).getDocumentStatus("d1");
  assert.equal(getCalls, 2);
  assert.equal(status.contentReady, true);

  let postCalls = 0;
  const post503Fetch = (() => {
    postCalls++;
    return Promise.resolve(Response.json({ error: "unavailable" }, { status: 503 }));
  }) as unknown as typeof fetch;

  await assert.rejects(
    () => client(post503Fetch, { maxRetries: 2 }).search({ query: "q", knowledgeBaseId: "kb1" }),
    (error: unknown) => error instanceof RagApiError && error.status === 503,
  );
  assert.equal(postCalls, 1);
});

test("retry respects AbortSignal during backoff delay", async () => {
  let calls = 0;
  const slowRetryFetch = (() => {
    calls++;
    return Promise.resolve(Response.json({ error: "unavailable" }, { status: 503 }));
  }) as unknown as typeof fetch;

  const controller = new AbortController();
  setTimeout(() => controller.abort(new Error("caller_aborted")), 25);

  await assert.rejects(
    () =>
      client(slowRetryFetch, { maxRetries: 3, retryBaseDelayMs: 5000 }).listKnowledgeBases(
        controller.signal,
      ),
    /caller_aborted/,
  );
  assert.equal(calls, 1);
});

test("stream cancels reader on SSE error event and ignores post-complete events", async () => {
  let cancelled = false;
  const errorBody = new ReadableStream<Uint8Array>({
    start(ctrl) {
      ctrl.enqueue(
        new TextEncoder().encode(
          'event: error\ndata: {"type":"error","sequence":1,"data":{"code":"boom","message":"failed"}}\n\n',
        ),
      );
    },
    cancel() {
      cancelled = true;
    },
  });
  const errFetch = (() =>
    Promise.resolve(
      new Response(errorBody, { status: 200, headers: { "content-type": "text/event-stream" } }),
    )) as unknown as typeof fetch;

  await assert.rejects(
    () => client(errFetch).ask({ sessionId: "s1", question: "q" }),
    (error: unknown) => error instanceof RagApiError && error.code === "boom",
  );
  assert.equal(cancelled, true);

  const seenDeltas: string[] = [];
  const trailingSse =
    'event: delta\ndata: {"type":"delta","sequence":1,"data":{"delta":"ok"}}\n\n' +
    'event: complete\ndata: {"type":"complete","sequence":2,"data":{"status":"COMPLETED"}}\n\n' +
    'event: delta\ndata: {"type":"delta","sequence":3,"data":{"delta":"-after-complete"}}\n\n';
  const okFetch = (() =>
    Promise.resolve(
      new Response(trailingSse, { status: 200, headers: { "content-type": "text/event-stream" } }),
    )) as unknown as typeof fetch;

  const res = await client(okFetch).ask({
    sessionId: "s1",
    question: "q",
    onDelta: (d) => seenDeltas.push(d),
  });
  assert.equal(res.content, "ok");
  assert.deepEqual(seenDeltas, ["ok"]);
});

test("GET requests omit Content-Type while POST requests with JSON body include it", async () => {
  const seen: Array<{ method: string; path: string; contentType: string | null }> = [];
  const inspectFetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    const headers = new Headers(init?.headers);
    seen.push({
      method: init?.method ?? "GET",
      path: new URL(url).pathname,
      contentType: headers.get("Content-Type"),
    });
    if (url.endsWith("/knowledge-bases")) {
      return Promise.resolve(Response.json({ items: [] }));
    }
    return Promise.resolve(Response.json({ items: [] }));
  }) as unknown as typeof fetch;

  const api = client(inspectFetch);
  await api.listKnowledgeBases();
  await api.search({ query: "hi", knowledgeBaseId: "kb1" });

  assert.equal(seen[0]?.method, "GET");
  assert.equal(seen[0]?.contentType, null);
  assert.equal(seen[1]?.method, "POST");
  assert.equal(seen[1]?.contentType, "application/json");
});
