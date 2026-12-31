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

test("enterprise KB, document upload, folders, tags, federated search, sessions, cancel, tables and OpenAI methods", async () => {
  const recorded: Array<{ method: string; url: string; body?: unknown; headers: Headers }> = [];
  const fullFetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    const method = (init?.method ?? "GET").toUpperCase();
    const headers = new Headers(init?.headers);
    recorded.push({ method, url, body: init?.body, headers });
    const parsed = new URL(url);
    const p = parsed.pathname;

    if (method === "GET" && p === "/api/v1/knowledge-bases/kb1") {
      return Promise.resolve(Response.json({ id: "kb1", name: "Docs" }));
    }
    if (method === "POST" && p === "/api/v1/knowledge-bases") {
      return Promise.resolve(Response.json({ id: "kb-new", name: "New KB" }, { status: 201 }));
    }
    if (method === "DELETE" && p === "/api/v1/knowledge-bases/kb-new") {
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (method === "GET" && p === "/api/v1/knowledge-bases/kb1/documents") {
      assert.equal(parsed.searchParams.get("limit"), "10");
      assert.equal(parsed.searchParams.get("cursor"), "cur-1");
      assert.equal(parsed.searchParams.get("folder_id"), "fld-1");
      assert.equal(parsed.searchParams.get("tag_ids"), "t1,t2");
      return Promise.resolve(Response.json({ items: [], hasMore: false }));
    }
    if (method === "POST" && p === "/api/v1/knowledge-bases/kb1/documents") {
      assert.equal(headers.get("Idempotency-Key"), "idem-1");
      assert.ok(init?.body instanceof FormData);
      const fd = init.body as FormData;
      assert.equal(fd.get("folder_id"), "fld-1");
      assert.equal(fd.get("tag_ids"), "t1,t2");
      return Promise.resolve(Response.json({ document: { id: "doc-new" } }, { status: 202 }));
    }
    if (method === "DELETE" && p === "/api/v1/documents/doc-new") {
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (method === "GET" && p === "/api/v1/knowledge-bases/kb1/folders") {
      return Promise.resolve(Response.json({ items: [{ id: "fld-1", name: "Policies" }] }));
    }
    if (method === "POST" && p === "/api/v1/knowledge-bases/kb1/folders") {
      return Promise.resolve(Response.json({ id: "fld-2", name: "HR" }, { status: 201 }));
    }
    if (method === "GET" && p === "/api/v1/knowledge-bases/kb1/tags") {
      return Promise.resolve(Response.json({ items: [{ id: "t1", name: "public" }] }));
    }
    if (method === "POST" && p === "/api/v1/knowledge-bases/kb1/tags") {
      return Promise.resolve(Response.json({ id: "t2", name: "2026" }, { status: 201 }));
    }
    if (method === "POST" && p === "/api/v1/search") {
      return Promise.resolve(Response.json({ items: [{ chunkId: "c-fed" }] }));
    }
    if (method === "GET" && p === "/api/v1/sessions") {
      return Promise.resolve(Response.json({ items: [{ id: "s1" }] }));
    }
    if (method === "POST" && p === "/api/v1/sessions") {
      return Promise.resolve(Response.json({ id: "s2" }, { status: 201 }));
    }
    if (method === "POST" && p === "/api/v1/requests/req-cancel/cancel") {
      return Promise.resolve(
        Response.json({
          requestId: "req-cancel",
          status: "CANCELLED",
          alreadyTerminal: false,
          cancelledLocal: true,
        }),
      );
    }
    if (method === "GET" && p === "/api/v1/knowledge-bases/kb1/tables") {
      return Promise.resolve(Response.json({ items: [{ id: "tbl-1", sheet: "Summary" }] }));
    }
    if (method === "POST" && p === "/api/v1/knowledge-bases/kb1/tables/query") {
      return Promise.resolve(Response.json({ assetId: "tbl-1", matchedRows: 2, rows: [] }));
    }
    if (method === "GET" && p === "/v1/models") {
      return Promise.resolve(Response.json({ object: "list", data: [{ id: "kb:kb1", object: "model", created: 1, owned_by: "t1" }] }));
    }
    if (method === "POST" && p === "/v1/chat/completions") {
      const reqBody = JSON.parse(String(init?.body ?? "{}")) as { stream?: boolean };
      if (reqBody.stream) {
        const sse =
          'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"role":"assistant"}}]}\n\n' +
          'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"content":"hi [1]"}}]}\n\n' +
          'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"rag_status":"COMPLETED"}\n\n' +
          "data: [DONE]\n\n";
        return Promise.resolve(
          new Response(sse, { status: 200, headers: { "content-type": "text/event-stream" } }),
        );
      }
      return Promise.resolve(
        Response.json({
          id: "chatcmpl-1",
          object: "chat.completion",
          created: 1,
          model: "kb:kb1",
          choices: [{ index: 0, message: { role: "assistant", content: "hi [1]" }, finish_reason: "stop" }],
          usage: { prompt_tokens: 5, completion_tokens: 3, total_tokens: 8 },
          rag_status: "COMPLETED",
        }),
      );
    }
    return Promise.resolve(Response.json({ error: "not_found" }, { status: 404 }));
  }) as unknown as typeof fetch;

  const api = client(fullFetch);

  assert.equal((await api.getKnowledgeBase("kb1")).name, "Docs");
  assert.equal((await api.createKnowledgeBase({ name: "New KB" })).id, "kb-new");
  await api.deleteKnowledgeBase("kb-new");

  await api.listDocuments("kb1", { limit: 10, cursor: "cur-1", folderId: "fld-1", tagIds: ["t1", "t2"] });
  const uploaded = await api.uploadDocument({
    knowledgeBaseId: "kb1",
    file: new Uint8Array([104, 105]),
    filename: "hello.txt",
    folderId: "fld-1",
    tagIds: ["t1", "t2"],
    idempotencyKey: "idem-1",
  });
  assert.equal(uploaded.document?.id, "doc-new");
  await api.deleteDocument("doc-new");

  assert.equal((await api.listFolders("kb1")).items?.[0]?.id, "fld-1");
  assert.equal((await api.createFolder("kb1", { name: "HR" })).id, "fld-2");
  assert.equal((await api.listTags("kb1")).items?.[0]?.id, "t1");
  assert.equal((await api.createTag("kb1", { name: "2026" })).id, "t2");

  const fed = await api.searchFederated({
    query: "budget",
    knowledgeBaseIds: ["kb1", "kb2"],
    maxPerKnowledgeBase: 3,
    dedupeAcrossKnowledgeBases: true,
  });
  assert.equal(fed.items?.[0]?.chunkId, "c-fed");

  assert.equal((await api.createSession("kb1", "Thread")).id, "s2");
  assert.equal((await api.listSessions()).items?.[0]?.id, "s1");

  const cancel = await api.cancelAnswer("req-cancel");
  assert.equal(cancel.status, "CANCELLED");
  assert.equal(cancel.alreadyTerminal, false);

  assert.equal((await api.listTables("kb1")).items?.[0]?.id, "tbl-1");
  assert.equal((await api.queryTable("kb1", { assetId: "tbl-1", limit: 5 })).matchedRows, 2);

  const models = await api.listOpenAIModels();
  assert.equal(models.data[0]?.id, "kb:kb1");
  const completion = await api.chatCompletions({
    model: "kb:kb1",
    messages: [{ role: "user", content: "hello" }],
  });
  assert.equal(completion.choices[0]?.message.content, "hi [1]");
  assert.equal(completion.rag_status, "COMPLETED");

  await assert.rejects(
    () =>
      api.chatCompletions({
        model: "kb:kb1",
        messages: [{ role: "user", content: "hello" }],
        stream: true as unknown as false,
      }),
    /chatCompletionsStream/,
  );

  const chunks = [];
  for await (const chunk of api.chatCompletionsStream({
    model: "kb:kb1",
    messages: [{ role: "user", content: "hello" }],
  })) {
    chunks.push(chunk);
  }
  assert.equal(chunks.length, 3);
  assert.equal(chunks[1]?.choices[0]?.delta.content, "hi [1]");
  assert.equal(chunks[2]?.rag_status, "COMPLETED");
});

test("RagApiError exposes requestId, traceId and retryAfter from response headers", async () => {
  const errFetch = (() =>
    Promise.resolve(
      Response.json(
        { error: "rate_limited", message: "too many requests" },
        {
          status: 429,
          headers: {
            "x-request-id": "req-abc-123",
            "x-trace-id": "trace-xyz-789",
            "retry-after": "120",
          },
        },
      ),
    )) as unknown as typeof fetch;

  await assert.rejects(
    () => client(errFetch, { maxRetries: 0 }).search({ query: "q", knowledgeBaseId: "kb1" }),
    (error: unknown) =>
      error instanceof RagApiError &&
      error.status === 429 &&
      error.code === "rate_limited" &&
      error.requestId === "req-abc-123" &&
      error.traceId === "trace-xyz-789" &&
      error.retryAfter === 120,
  );
});

test("auto-retry clamps internal Retry-After sleep to 30s without clamping RagApiError.retryAfter", async () => {
  const recordedDelays: number[] = [];
  const originalSetTimeout = globalThis.setTimeout;
  let calls = 0;
  const retryFetch = (() => {
    calls++;
    if (calls === 1) {
      return Promise.resolve(
        Response.json({ error: "rate_limited" }, { status: 429, headers: { "retry-after": "120" } }),
      );
    }
    return Promise.resolve(Response.json({ items: [{ id: "kb-clamped" }] }));
  }) as unknown as typeof fetch;

  globalThis.setTimeout = ((cb: (...args: unknown[]) => void, ms?: number, ...args: unknown[]) => {
    recordedDelays.push(ms ?? 0);
    return originalSetTimeout(cb, 0, ...args);
  }) as typeof setTimeout;
  try {
    const res = await client(retryFetch, { maxRetries: 1 }).listKnowledgeBases();
    assert.equal(calls, 2);
    assert.equal(res.items?.[0]?.id, "kb-clamped");
    assert.deepEqual(recordedDelays, [30_000]);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }
});

test("SSE stream checks content-type case-insensitively and cancels body on invalid content-type", async () => {
  const upperCtFetch = (() =>
    Promise.resolve(
      new Response(sse, { status: 200, headers: { "content-type": "TEXT/EVENT-STREAM; charset=utf-8" } }),
    )) as unknown as typeof fetch;

  const ok = await client(upperCtFetch).ask({ sessionId: "s1", question: "q", requestId: "req-1" });
  assert.equal(ok.content, "answer text");

  let bodyCancelled = false;
  const htmlBody = new ReadableStream<Uint8Array>({
    start(ctrl) {
      ctrl.enqueue(new TextEncoder().encode("<html>bad gateway</html>"));
    },
    cancel() {
      bodyCancelled = true;
    },
  });
  const htmlFetch = (() =>
    Promise.resolve(
      new Response(htmlBody, { status: 200, headers: { "content-type": "text/html" } }),
    )) as unknown as typeof fetch;

  await assert.rejects(
    () => client(htmlFetch).ask({ sessionId: "s1", question: "q", requestId: "req-1" }),
    (error: unknown) => error instanceof RagPlatformError && error.code === "invalid_content_type",
  );
  assert.equal(bodyCancelled, true);
});

test("askStream yields StreamEvents and reconnects on tail_timeout", async () => {
  let calls = 0;
  const streamFetch = ((input: RequestInfo | URL) => {
    calls++;
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url.includes("/sessions/s1/messages")) {
      return Promise.resolve(
        chunkedSseResponse([
          'event: delta\ndata: {"request_id":"req-st","sequence":1,"type":"delta","data":{"delta":"Part 1 "}}\n\n',
          'event: error\ndata: {"request_id":"req-st","sequence":2,"type":"error","data":{"code":"tail_timeout","message":"still running"}}\n\n',
        ]),
      );
    }
    if (url.includes("/requests/req-st/events?stream=1&after=2")) {
      return Promise.resolve(
        chunkedSseResponse([
          'event: delta\ndata: {"request_id":"req-st","sequence":3,"type":"delta","data":{"delta":"Part 2"}}\n\n',
          'event: answer\ndata: {"request_id":"req-st","sequence":4,"type":"answer","data":{"content":"Part 1 Part 2","status":"COMPLETED"}}\n\n',
          'event: complete\ndata: {"request_id":"req-st","sequence":5,"type":"complete","data":{"status":"COMPLETED"}}\n\n',
        ]),
      );
    }
    return Promise.resolve(Response.json({ error: "not_found" }, { status: 404 }));
  }) as unknown as typeof fetch;

  const events = [];
  for await (const ev of client(streamFetch).askStream({
    sessionId: "s1",
    question: "hello",
    requestId: "req-st",
  })) {
    events.push(ev);
  }
  assert.equal(calls, 2);
  assert.deepEqual(
    events.map((e) => e.type),
    ["delta", "delta", "answer", "complete"],
  );
});

test("P0-7: ask resets deltas on thinking.revoked, sends Last-Event-ID across >3 progress reconnects, rejects OpenAI error frames, and handles timeoutMs<=0", async () => {
  // 1. thinking.revoked resets provisional deltas and invokes onRevoke.
  const revokedReasons: Array<string | undefined> = [];
  const revokeFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: delta\ndata: {"request_id":"req-rv","sequence":1,"type":"delta","data":{"delta":"Unverified claim"}}\n\n',
        'event: thinking\ndata: {"request_id":"req-rv","sequence":2,"type":"thinking","data":{"revoked":true,"reason":"citation_rejected"}}\n\n',
        'event: answer\ndata: {"request_id":"req-rv","sequence":3,"type":"answer","data":{"content":"Refused.","status":"REFUSED"}}\n\n',
        'event: complete\ndata: {"request_id":"req-rv","sequence":4,"type":"complete","data":{"status":"REFUSED"}}\n\n',
      ]),
    )) as unknown as typeof fetch;

  const revokedRes = await client(revokeFetch).ask({
    sessionId: "s1",
    question: "q",
    requestId: "req-rv",
    onRevoke: (reason) => revokedReasons.push(reason),
  });
  assert.equal(revokedRes.content, "Refused.");
  assert.equal(revokedRes.status, "REFUSED");
  assert.deepEqual(revokedReasons, ["citation_rejected"]);

  // 2. Progress-resetting reconnects succeed across 6 windows (> old cap of 3) and send Last-Event-ID.
  const seenLastEventIDs: Array<string | null> = [];
  let replayStep = 0;
  const multiWindowFetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    const headers = new Headers(init?.headers);
    if (url.includes("/sessions/s1/messages")) {
      return Promise.resolve(
        chunkedSseResponse([
          'event: delta\ndata: {"request_id":"req-mw","sequence":1,"type":"delta","data":{"delta":"w0-"}}\n\n',
          'event: error\ndata: {"request_id":"req-mw","sequence":0,"type":"error","data":{"code":"tail_timeout"}}\n\n',
        ]),
      );
    }
    seenLastEventIDs.push(headers.get("Last-Event-ID"));
    replayStep += 1;
    const seq = replayStep + 1;
    if (replayStep < 6) {
      return Promise.resolve(
        chunkedSseResponse([
          `event: delta\ndata: {"request_id":"req-mw","sequence":${seq},"type":"delta","data":{"delta":"w${replayStep}-"}}\n\n`,
          'event: error\ndata: {"request_id":"req-mw","sequence":0,"type":"error","data":{"code":"tail_timeout"}}\n\n',
        ]),
      );
    }
    return Promise.resolve(
      chunkedSseResponse([
        `event: complete\ndata: {"request_id":"req-mw","sequence":${seq},"type":"complete","data":{"status":"COMPLETED"}}\n\n`,
      ]),
    );
  }) as unknown as typeof fetch;

  const originalSetTimeout = globalThis.setTimeout;
  globalThis.setTimeout = ((cb: (...args: unknown[]) => void, _ms?: number, ...args: unknown[]) =>
    originalSetTimeout(cb, 0, ...args)) as typeof setTimeout;
  try {
    const mwRes = await client(multiWindowFetch).ask({
      sessionId: "s1",
      question: "long query",
      requestId: "req-mw",
    });
    assert.equal(mwRes.status, "COMPLETED");
    assert.equal(mwRes.content, "w0-w1-w2-w3-w4-w5-");
    assert.deepEqual(seenLastEventIDs, [
      "req-mw:1",
      "req-mw:2",
      "req-mw:3",
      "req-mw:4",
      "req-mw:5",
      "req-mw:6",
    ]);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }

  // 3. Premature EOF without complete raises RagApiError(stream_incomplete) from askStream.
  const truncatedFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: delta\ndata: {"request_id":"req-trunc","sequence":1,"type":"delta","data":{"delta":"partial"}}\n\n',
      ]),
    )) as unknown as typeof fetch;

  globalThis.setTimeout = ((cb: (...args: unknown[]) => void, _ms?: number, ...args: unknown[]) =>
    originalSetTimeout(cb, 0, ...args)) as typeof setTimeout;
  try {
    await assert.rejects(async () => {
      for await (const _ of client(truncatedFetch).askStream({
        sessionId: "s1",
        question: "q",
        requestId: "req-trunc",
      })) {
        // drain
      }
    }, (err: unknown) => err instanceof RagApiError && err.code === "stream_incomplete");
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }

  // 4. OpenAI chatCompletionsStream throws RagApiError on mid-stream error frame.
  const openaiErrFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"role":"assistant"}}]}\n\n',
        'data: {"error":{"code":"model_error","type":"server_error","message":"upstream failed"}}\n\n',
        "data: [DONE]\n\n",
      ]),
    )) as unknown as typeof fetch;

  await assert.rejects(async () => {
    for await (const _ of client(openaiErrFetch).chatCompletionsStream({
      model: "kb:kb1",
      messages: [{ role: "user", content: "hi" }],
    })) {
      // drain
    }
  }, (err: unknown) => err instanceof RagApiError && err.code === "model_error" && err.message.includes("upstream failed"));

  // 5. timeoutMs <= 0 / Infinity disables timeout cleanly without TypeError.
  for (const timeoutMs of [0, -1, Number.POSITIVE_INFINITY]) {
    const noTimeoutClient = new RagClient({
      baseUrl: "http://test/api/v1",
      apiKey: "test-key",
      timeoutMs,
      fetch: fakeFetch as typeof fetch,
    });
    const list = await noTimeoutClient.listKnowledgeBases();
    assert.equal(list.items?.[0]?.id, "kb1");
  }
});

test("P1-19: Node 20.0-20.2 fallback (AbortSignal.any=undefined) preserves caller abort and timeout through body and stream consumption", async () => {
  const originalAny = AbortSignal.any;
  Object.defineProperty(AbortSignal, "any", {
    value: undefined,
    writable: true,
    configurable: true,
  });
  try {
    // 1. Mid-stream caller abort still aborts effectiveSignal after fetch resolves response.ok.
    let streamEffectiveSignal: AbortSignal | undefined;
    const caller1 = new AbortController();
    let activeListeners = 0;
    const origAdd = caller1.signal.addEventListener.bind(caller1.signal);
    const origRemove = caller1.signal.removeEventListener.bind(caller1.signal);
    caller1.signal.addEventListener = ((...args: Parameters<AbortSignal["addEventListener"]>) => {
      activeListeners += 1;
      return origAdd(...args);
    }) as AbortSignal["addEventListener"];
    caller1.signal.removeEventListener = ((...args: Parameters<AbortSignal["removeEventListener"]>) => {
      activeListeners = Math.max(0, activeListeners - 1);
      return origRemove(...args);
    }) as AbortSignal["removeEventListener"];

    const abortableStreamFetch = ((_input: RequestInfo | URL, init?: RequestInit) => {
      streamEffectiveSignal = init?.signal ?? undefined;
      const body = new ReadableStream<Uint8Array>({
        start(ctrl) {
          ctrl.enqueue(
            new TextEncoder().encode(
              'event: delta\ndata: {"request_id":"req-p119","sequence":1,"type":"delta","data":{"delta":"first"}}\n\n',
            ),
          );
          init?.signal?.addEventListener("abort", () => {
            ctrl.error(init.signal?.reason ?? new Error("stream_aborted"));
          });
        },
      });
      return Promise.resolve(
        new Response(body, { status: 200, headers: { "content-type": "text/event-stream" } }),
      );
    }) as unknown as typeof fetch;

    const api1 = new RagClient({
      baseUrl: "http://test/api/v1",
      apiKey: "test-key",
      timeoutMs: 30_000,
      fetch: abortableStreamFetch,
    });
    const received: string[] = [];
    await assert.rejects(async () => {
      for await (const ev of api1.askStream({
        sessionId: "s1",
        question: "q",
        requestId: "req-p119",
        signal: caller1.signal,
      })) {
        received.push(ev.type ?? "");
        // Listener MUST still be attached while consuming the stream.
        assert.ok(activeListeners > 0);
        caller1.abort(new Error("mid_stream_cancel"));
      }
    }, /mid_stream_cancel/);
    assert.deepEqual(received, ["delta"]);
    assert.equal(streamEffectiveSignal?.aborted, true);
    assert.equal(activeListeners, 0);

    // 2. Mid-body timeout still fires on JSON response (uploadDocument & request) after headers resolve.
    const caller2 = new AbortController();
    const slowBodyFetch = ((_input: RequestInfo | URL, init?: RequestInit) => {
      const body = new ReadableStream<Uint8Array>({
        start(ctrl) {
          // Simulate an open socket keeping the event loop alive while AbortSignal.timeout fires.
          const keepAlive = setTimeout(() => {}, 5_000);
          init?.signal?.addEventListener("abort", () => {
            clearTimeout(keepAlive);
            ctrl.error(init.signal?.reason ?? new Error("body_timeout"));
          });
        },
      });
      return Promise.resolve(
        new Response(body, { status: 200, headers: { "content-type": "application/json" } }),
      );
    }) as unknown as typeof fetch;

    const api2 = new RagClient({
      baseUrl: "http://test/api/v1",
      apiKey: "test-key",
      timeoutMs: 30,
      maxRetries: 0,
      fetch: slowBodyFetch,
    });
    await assert.rejects(() => api2.listKnowledgeBases(caller2.signal));
    await assert.rejects(() =>
      api2.uploadDocument(
        { knowledgeBaseId: "kb1", file: "hello", filename: "a.txt" },
        caller2.signal,
      ),
    );

    // 3. Normal JSON completion cleans up listener after response.json() resolves.
    const caller3 = new AbortController();
    let listeners3 = 0;
    const origAdd3 = caller3.signal.addEventListener.bind(caller3.signal);
    const origRemove3 = caller3.signal.removeEventListener.bind(caller3.signal);
    caller3.signal.addEventListener = ((...args: Parameters<AbortSignal["addEventListener"]>) => {
      listeners3 += 1;
      return origAdd3(...args);
    }) as AbortSignal["addEventListener"];
    caller3.signal.removeEventListener = ((...args: Parameters<AbortSignal["removeEventListener"]>) => {
      listeners3 = Math.max(0, listeners3 - 1);
      return origRemove3(...args);
    }) as AbortSignal["removeEventListener"];

    const api3 = new RagClient({
      baseUrl: "http://test/api/v1",
      apiKey: "test-key",
      timeoutMs: 30_000,
      fetch: fakeFetch as typeof fetch,
    });
    const list = await api3.listKnowledgeBases(caller3.signal);
    assert.equal(list.items?.[0]?.id, "kb1");
    assert.equal(listeners3, 0);
  } finally {
    Object.defineProperty(AbortSignal, "any", {
      value: originalAny,
      writable: true,
      configurable: true,
    });
  }
});

test("P1-20: OpenAI EOF truncation, event: error priority, replay maxRetries=0 cap, and non-reachable fast-fail", async () => {
  // 1. OpenAI chatCompletionsStream throws stream_incomplete on EOF before [DONE].
  const truncatedOpenAIFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"content":"partial"}}]}\n\n',
      ]),
    )) as unknown as typeof fetch;

  const yieldedChunks = [];
  await assert.rejects(async () => {
    for await (const chunk of client(truncatedOpenAIFetch).chatCompletionsStream({
      model: "kb:kb1",
      messages: [{ role: "user", content: "hi" }],
    })) {
      yieldedChunks.push(chunk);
    }
  }, (err: unknown) => err instanceof RagApiError && err.code === "stream_incomplete");
  assert.equal(yieldedChunks.length, 1);

  // 2. event: error overrides JSON type and preserves non-'error' type as code fallback in both SSE parsers.
  const eventErrorOverrideFetch = (() =>
    Promise.resolve(
      chunkedSseResponse([
        'event: error\ndata: {"type":"rate_limit_error","message":"too many requests"}\n\n',
      ]),
    )) as unknown as typeof fetch;

  await assert.rejects(async () => {
    for await (const _ of client(eventErrorOverrideFetch).askStream({
      sessionId: "s1",
      question: "q",
      requestId: "req-err-override",
    })) {
      // drain
    }
  }, (err: unknown) =>
    err instanceof RagApiError &&
    err.code === "rate_limit_error" &&
    err.message.includes("too many requests"),
  );

  await assert.rejects(async () => {
    for await (const _ of client(eventErrorOverrideFetch).chatCompletionsStream({
      model: "kb:kb1",
      messages: [{ role: "user", content: "hi" }],
    })) {
      // drain
    }
  }, (err: unknown) =>
    err instanceof RagApiError &&
    err.code === "rate_limit_error" &&
    err.message.includes("too many requests"),
  );

  // 3. askStream reconnect loop passes maxRetries=0 so 503s do NOT amplify retries.
  let postCalls = 0;
  let replayCalls = 0;
  const flakyReplayFetch = ((input: RequestInfo | URL) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url.includes("/sessions/s1/messages")) {
      postCalls += 1;
      return Promise.resolve(
        chunkedSseResponse([
          'event: delta\ndata: {"request_id":"req-amp","sequence":1,"type":"delta","data":{"delta":"ok"}}\n\n',
        ]),
      );
    }
    replayCalls += 1;
    return Promise.resolve(Response.json({ error: "unavailable" }, { status: 503 }));
  }) as unknown as typeof fetch;

  const originalSetTimeout = globalThis.setTimeout;
  globalThis.setTimeout = ((cb: (...args: unknown[]) => void, _ms?: number, ...args: unknown[]) =>
    originalSetTimeout(cb, 0, ...args)) as typeof setTimeout;
  try {
    await assert.rejects(async () => {
      for await (const _ of client(flakyReplayFetch, { maxRetries: 3 }).askStream({
        sessionId: "s1",
        question: "q",
        requestId: "req-amp",
      })) {
        // drain
      }
    }, (err: unknown) => err instanceof RagApiError && err.status === 503);
    assert.equal(postCalls, 1);
    assert.equal(replayCalls, 5);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }

  // 4. Non-reachable fetch errors (cause, AggregateError, direct code) fast-fail when lastSequence === 0.
  const connRefusedErr = Object.assign(new Error("connect ECONNREFUSED"), { code: "ECONNREFUSED" });
  const aggErr = new AggregateError([connRefusedErr], "All addresses refused");
  const wrappedAggFetchErr = Object.assign(new TypeError("fetch failed"), { cause: aggErr });
  const dnsErr = Object.assign(new TypeError("fetch failed"), {
    cause: Object.assign(new Error("getaddrinfo ENOTFOUND"), { code: "ENOTFOUND" }),
  });
  const invalidUrlErr = Object.assign(new TypeError("Invalid URL"), { code: "ERR_INVALID_URL" });

  for (const nonReachable of [wrappedAggFetchErr, dnsErr, invalidUrlErr]) {
    let calls = 0;
    const failingFetch = (() => {
      calls += 1;
      return Promise.reject(nonReachable);
    }) as unknown as typeof fetch;

    await assert.rejects(async () => {
      for await (const _ of client(failingFetch).askStream({
        sessionId: "s1",
        question: "q",
        requestId: "req-fastfail",
      })) {
        // drain
      }
    }, (err: unknown) => err === nonReachable);
    assert.equal(calls, 1);
  }
});

test("askStream treats HTTP 429 on initial POST (lastSequence === 0) as terminal with 0 /events calls", async () => {
  const seenUrls: string[] = [];
  const rateLimitedPostFetch = ((input: RequestInfo | URL) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    seenUrls.push(url);
    return Promise.resolve(
      Response.json(
        { error: "rate_limited", message: "too many requests" },
        { status: 429, headers: { "retry-after": "10" } },
      ),
    );
  }) as unknown as typeof fetch;

  await assert.rejects(async () => {
    for await (const _ of client(rateLimitedPostFetch).askStream({
      sessionId: "s1",
      question: "hello",
      requestId: "req-429-init",
    })) {
      // drain
    }
  }, (err: unknown) =>
    err instanceof RagApiError &&
    err.status === 429 &&
    err.code === "rate_limited" &&
    err.retryAfter === 10,
  );
  assert.equal(seenUrls.length, 1);
  assert.ok(seenUrls[0]?.endsWith("/sessions/s1/messages"));
  assert.equal(seenUrls.some((u) => u.includes("/events")), false);

  // Confirm HTTP 429 on /events replay AFTER lastSequence > 0 still retries and recovers.
  let replayAttempts = 0;
  const replay429Fetch = ((input: RequestInfo | URL) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url.includes("/sessions/s1/messages")) {
      return Promise.resolve(
        chunkedSseResponse([
          'event: delta\ndata: {"request_id":"req-429-replay","sequence":1,"type":"delta","data":{"delta":"part1"}}\n\n',
        ]),
      );
    }
    replayAttempts += 1;
    if (replayAttempts === 1) {
      return Promise.resolve(Response.json({ error: "rate_limited" }, { status: 429 }));
    }
    return Promise.resolve(
      chunkedSseResponse([
        'event: complete\ndata: {"request_id":"req-429-replay","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\n\n',
      ]),
    );
  }) as unknown as typeof fetch;

  const originalSetTimeout = globalThis.setTimeout;
  globalThis.setTimeout = ((cb: (...args: unknown[]) => void, _ms?: number, ...args: unknown[]) =>
    originalSetTimeout(cb, 0, ...args)) as typeof setTimeout;
  try {
    const res = await client(replay429Fetch).ask({
      sessionId: "s1",
      question: "hello",
      requestId: "req-429-replay",
    });
    assert.equal(res.content, "part1");
    assert.equal(res.status, "COMPLETED");
    assert.equal(replayAttempts, 2);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }
});
