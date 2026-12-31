import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createEvent, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App } from "antd";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Citation, Conversation } from "../api/types";
import * as clipboard from "../utils/clipboard";
import { AnswerText, ChatConversation, CitationList } from "./ChatConversation";

// jsdom has no layout, so the virtualizer would render an empty viewport.
vi.mock("./VirtualMessageList", () => ({
  VirtualMessageList: <Row extends { key: string }>(props: { rows: Row[]; renderRow: (row: Row) => unknown }) => (
    <div>{props.rows.map((row) => <div key={row.key}>{props.renderRow(row) as never}</div>)}</div>
  ),
}));

const citation: Citation = {
  index: 1,
  chunkId: "chunk-1",
  documentId: "doc-1",
  documentVersionId: "version-1",
  headingPath: "验收标准",
  pageNumber: 3,
  quote: "回答需要引用可访问的原文片段。",
  rank: 1,
  score: 0.82,
};

describe("chat citations", () => {
  it("renders answer markers as buttons only when the citation is registered", () => {
    const onOpen = vi.fn();
    render(<AnswerText content="结论[1]，未注册[2]。" citations={[citation]} onOpen={onOpen} />);

    fireEvent.click(screen.getByRole("button", { name: /\[1\]/ }));
    expect(onOpen).toHaveBeenCalledWith(citation);
    expect(screen.queryByRole("button", { name: /\[2\]/ })).toBeNull();
  });

  it("shows the citation heading, page and quote", () => {
    const onOpen = vi.fn();
    render(<CitationList citations={[citation]} onOpen={onOpen} />);

    expect(screen.getByText(/验收标准/)).toBeInTheDocument();
    expect(screen.getByText(/第 3 页/)).toBeInTheDocument();
    expect(screen.getByText(/可访问的原文片段/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /验收标准/ }));
    expect(onOpen).toHaveBeenCalledWith(citation);
  });

  it("renders citations with empty or duplicate chunkIds without React key collisions", () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => undefined);
    try {
      render(
        <CitationList
          citations={[
            { ...citation, index: 1, chunkId: "" },
            { ...citation, index: 2, chunkId: "" },
          ]}
          onOpen={vi.fn()}
        />,
      );
      expect(screen.getAllByRole("listitem")).toHaveLength(2);
      const keyWarnings = errorSpy.mock.calls.filter(([msg]) => String(msg).includes("same key"));
      expect(keyWarnings).toHaveLength(0);
    } finally {
      errorSpy.mockRestore();
    }
  });
});

function LocationProbe() {
  const location = useLocation();
  return <div data-testid="nav-location">{location.pathname}{location.search}</div>;
}

describe("chat citation navigation", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("includes cited chunkRevision when navigating to a cited document chunk", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      if (url.includes("/sessions/conv-1/messages")) {
        return new Response(JSON.stringify({
          items: [{
            message: {
              id: "msg-1",
              conversationId: "conv-1",
              role: "assistant",
              content: "结论[1]",
              status: "COMPLETED",
              errorMessage: "",
              createdAt: "2026-12-23T00:00:00Z",
            },
            citations: [{ ...citation, chunkRevision: 2 }],
          }],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-1",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <Routes>
              <Route path="/chat" element={<ChatConversation conversation={conversation} />} />
              <Route path="/documents/:documentId" element={<LocationProbe />} />
            </Routes>
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const marker = await screen.findByRole("button", { name: /验收标准/ });
    fireEvent.click(marker);
    const dest = await screen.findByTestId("nav-location");
    expect(dest.textContent).toBe("/documents/doc-1?chunk=chunk-1&revision=2&from=kb-1");
  });

  it("ignores Enter during IME composition and submits on confirmed Enter", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-ime/messages") && init?.method === "POST") {
        return new Response(
          'event: complete\nid: req-1:1\ndata: {"type":"complete","sequence":1,"data":{"status":"COMPLETED"}}\n\n',
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      if (url.includes("/sessions/conv-ime/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-ime",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "IME Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "企业知识库" } });

    const postCalls = () => fetchSpy.mock.calls.filter(([url, init]) => String(url).includes("/sessions/conv-ime/messages") && init?.method === "POST");

    // Simulate active IME composition (Enter confirms candidate text, must not submit or preventDefault).
    const composingEvent = createEvent.keyDown(textarea, { key: "Enter", isComposing: true });
    fireEvent(textarea, composingEvent);
    expect(composingEvent.defaultPrevented).toBe(false);

    const keyCode229Event = createEvent.keyDown(textarea, { key: "Enter", keyCode: 229 });
    fireEvent(textarea, keyCode229Event);
    expect(keyCode229Event.defaultPrevented).toBe(false);
    expect(postCalls()).toHaveLength(0);

    // Shift+Enter keeps newline and must not submit.
    fireEvent.keyDown(textarea, { key: "Enter", shiftKey: true });
    expect(postCalls()).toHaveLength(0);

    // Confirmed Enter prevents newline and submits once.
    const confirmedEnter = createEvent.keyDown(textarea, { key: "Enter" });
    fireEvent(textarea, confirmedEnter);
    expect(confirmedEnter.defaultPrevented).toBe(true);
    expect(postCalls()).toHaveLength(1);
  });

  it("shows a stop button while streaming and aborts the active stream on click", async () => {
    let postSignal: AbortSignal | undefined;
    let submittedRequestId = "";
    const cancelCalls: Array<{ url: string; method?: string }> = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-stop/messages") && init?.method === "POST") {
        postSignal = init.signal ?? undefined;
        const parsed = JSON.parse(String(init.body ?? "{}")) as { requestId?: string };
        submittedRequestId = parsed.requestId ?? "";
        return await new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        cancelCalls.push({ url, method: init?.method });
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-stop/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-stop",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Stop Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "测试中断" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    const stopBtn = await screen.findByTestId("chat-stop-btn");
    expect(postSignal?.aborted).toBe(false);
    expect(submittedRequestId).not.toBe("");

    fireEvent.click(stopBtn);
    expect(postSignal?.aborted).toBe(true);
    await waitFor(() => expect(screen.queryByTestId("chat-stop-btn")).toBeNull());
    expect(screen.getByRole("button", { name: /提\s*问/ })).toBeInTheDocument();
    await waitFor(() => {
      expect(cancelCalls).toHaveLength(1);
    });
    expect(cancelCalls[0].method).toBe("POST");
    expect(cancelCalls[0].url).toContain(`/requests/${encodeURIComponent(submittedRequestId)}/cancel`);
  });

  it("ignores best-effort server cancel failures when stopping a stream", async () => {
    let submittedRequestId = "";
    const cancelSpy = vi.fn();
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-stop-fail/messages") && init?.method === "POST") {
        const parsed = JSON.parse(String(init.body ?? "{}")) as { requestId?: string };
        submittedRequestId = parsed.requestId ?? "";
        return await new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        cancelSpy(url, init?.method);
        return new Response(JSON.stringify({ error: "internal_error" }), { status: 500, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-stop-fail/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-stop-fail",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Stop Best-Effort Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "服务端取消失败容错" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    const stopBtn = await screen.findByTestId("chat-stop-btn");
    fireEvent.click(stopBtn);

    await waitFor(() => expect(screen.queryByTestId("chat-stop-btn")).toBeNull());
    await waitFor(() => expect(cancelSpy).toHaveBeenCalledTimes(1));
    expect(String(cancelSpy.mock.calls[0][0])).toContain(`/requests/${encodeURIComponent(submittedRequestId)}/cancel`);
    expect(cancelSpy.mock.calls[0][1]).toBe("POST");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("clears streamError when the refetched persisted message already carries the terminal error", async () => {
    let persistedFailed = false;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-err/messages") && init?.method === "POST") {
        persistedFailed = true;
        return new Response(
          'event: error\nid: req-err:0\ndata: {"type":"error","sequence":0,"data":{"code":"model_error","message":"provider unavailable"}}\n\n',
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      if (url.includes("/sessions/conv-err/messages")) {
        const items = persistedFailed
          ? [
            {
              message: {
                id: "msg-user-1",
                conversationId: "conv-err",
                role: "user",
                content: "触发错误",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:00:00Z",
              },
              citations: [],
            },
            {
              message: {
                id: "msg-err-1",
                conversationId: "conv-err",
                role: "assistant",
                content: "",
                status: "FAILED",
                errorCode: "model_error",
                errorMessage: "provider unavailable",
                createdAt: "2026-12-23T00:00:01Z",
              },
              citations: [],
            },
          ]
          : [];
        return new Response(JSON.stringify({ items }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-err",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Error Dedup Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "触发错误" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("模型服务暂时不可用，请稍后重试。")).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.queryByText("provider unavailable")).toBeNull();
    });
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  });

  it("renders progressive delta chunks in real time and replaces cleanly with final validated answer and citations", async () => {
    let streamController: ReadableStreamDefaultController<Uint8Array> | null = null;
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-stream:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-stream:${seq}`, request_id: "req-stream", sequence: seq, type, data })}\n\n`);

    let finalHistoryReady = false;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-delta/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            streamController = controller;
            controller.enqueue(sseFrame(1, "status", { state: "GENERATING" }));
            controller.enqueue(sseFrame(2, "delta", { delta: "流式草稿：" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/sessions/conv-delta/messages")) {
        const items = finalHistoryReady
          ? [
            {
              message: {
                id: "msg-final-1",
                conversationId: "conv-delta",
                role: "assistant",
                content: "流式草稿：最终校验结论[1]",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:00:01Z",
              },
              citations: [citation],
            },
          ]
          : [];
        return new Response(JSON.stringify({ items }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-delta",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Delta Stream Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "验收标准是什么？" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    // First delta appears progressively inside the live streaming bubble.
    expect(await screen.findByText("流式草稿：")).toBeInTheDocument();
    expect(screen.getByTestId("message-streaming")).toBeInTheDocument();

    // Second delta appends to the live bubble before answer arrives.
    streamController!.enqueue(sseFrame(3, "delta", { delta: "最终校验结论[1]" }));
    expect(await screen.findByText(/流式草稿：最终校验结论/)).toBeInTheDocument();
    expect(screen.queryByTestId("citation-list")).toBeNull();

    // Final validated answer replaces the provisional draft with clickable citations.
    streamController!.enqueue(sseFrame(4, "answer", {
      content: "流式草稿：最终校验结论[1]",
      citations: [citation],
      status: "COMPLETED",
    }));
    expect(await screen.findByTestId("citation-list")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^\[1\]$/ })).toBeInTheDocument();

    // Complete closes the stream and hands off to persisted history.
    finalHistoryReady = true;
    streamController!.enqueue(sseFrame(5, "complete", { status: "COMPLETED" }));
    streamController!.close();

    await waitFor(() => expect(screen.queryByTestId("message-streaming")).toBeNull());
    expect(await screen.findByTestId("message-assistant")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^\[1\]$/ })).toBeInTheDocument();
  });

  it("replaces provisional streamed deltas with refusal text when citation validation refuses the answer", async () => {
    let streamController: ReadableStreamDefaultController<Uint8Array> | null = null;
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-refuse:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-refuse:${seq}`, request_id: "req-refuse", sequence: seq, type, data })}\n\n`);

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-refuse/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            streamController = controller;
            controller.enqueue(sseFrame(1, "delta", { delta: "未经核实的回答 [99]" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/sessions/conv-refuse/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-refuse",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Delta Refuse Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "编造引用" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText(/未经核实的回答/)).toBeInTheDocument();

    // Server refuses after citation validation; provisional text must be replaced.
    streamController!.enqueue(sseFrame(2, "answer", {
      content: "根据当前已授权证据无法回答。",
      citations: [],
      status: "REFUSED",
    }));
    expect(await screen.findByText("根据当前已授权证据无法回答。")).toBeInTheDocument();
    expect(screen.queryByText(/未经核实的回答/)).toBeNull();

    streamController!.enqueue(sseFrame(3, "complete", { status: "REFUSED", code: "citation_rejected" }));
    streamController!.close();
    await waitFor(() => expect(screen.queryByTestId("message-streaming")).toBeNull());
  });

  it("immediately clears provisional streamed deltas on thinking revoked: true before refusal answer arrives", async () => {
    let streamController: ReadableStreamDefaultController<Uint8Array> | null = null;
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-revoke:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-revoke:${seq}`, request_id: "req-revoke", sequence: seq, type, data })}\n\n`);

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-revoke/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            streamController = controller;
            controller.enqueue(sseFrame(1, "delta", { delta: "待撤销的错误草稿 [99]" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/sessions/conv-revoke/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-revoke",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Delta Revoke Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "触发引用撤销" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText(/待撤销的错误草稿/)).toBeInTheDocument();

    // Wave 1-C revocation signal clears provisional text immediately BEFORE answer arrives.
    streamController!.enqueue(sseFrame(2, "thinking", { revoked: true, reason: "citation_rejected" }));
    await waitFor(() => {
      expect(screen.queryByText(/待撤销的错误草稿/)).toBeNull();
    });
    expect(screen.getByTestId("message-streaming")).toBeInTheDocument();

    // Refused replacement answer then arrives cleanly.
    streamController!.enqueue(sseFrame(3, "answer", {
      content: "引用未通过校验，已拒绝回答。",
      citations: [],
      status: "REFUSED",
    }));
    expect(await screen.findByText("引用未通过校验，已拒绝回答。")).toBeInTheDocument();

    streamController!.enqueue(sseFrame(4, "complete", { status: "REFUSED", code: "citation_rejected" }));
    streamController!.close();
    await waitFor(() => expect(screen.queryByTestId("message-streaming")).toBeNull());
  });

  it("cancels active server-side request on unmount and when switching conversation.id", async () => {
    const cancelledIds: string[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/messages") && init?.method === "POST") {
        return await new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        cancelledIds.push(url);
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const convA: Conversation = {
      id: "conv-a",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Conv A",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };
    const convB: Conversation = { ...convA, id: "conv-b", title: "Conv B" };

    const view = render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={convA} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "会话切换测试" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await screen.findByTestId("chat-stop-btn");

    // Switching conversation.id cancels the server request for conv-a.
    view.rerender(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={convB} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );
    await waitFor(() => expect(cancelledIds).toHaveLength(1));

    // Start another stream in conv-b, then unmount -> also cancels on server.
    const textareaB = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textareaB, { target: { value: "卸载测试" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await screen.findByTestId("chat-stop-btn");

    view.unmount();
    await waitFor(() => expect(cancelledIds).toHaveLength(2));
  });

  it("preserves partial streamed answer when stopped mid-stream and supports copying assistant answers", async () => {
    const copySpy = vi.spyOn(clipboard, "copyTextToClipboard").mockResolvedValue(true);
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-partial:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-partial:${seq}`, request_id: "req-partial", sequence: seq, type, data })}\n\n`);

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-partial/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(sseFrame(1, "delta", { delta: "已输出的一半内容" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-partial",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Partial Stop Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "保留半截内容" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("已输出的一半内容")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("chat-stop-btn"));

    const stoppedBubble = await screen.findByTestId("message-stopped");
    expect(stoppedBubble).toHaveTextContent("已输出的一半内容");
    expect(stoppedBubble).toHaveTextContent("已停止生成");

    fireEvent.click(screen.getByTestId("message-copy-btn"));
    expect(copySpy).toHaveBeenCalledWith("已输出的一半内容");
  });

  it("opens the in-chat citation evidence drawer on inline [1] click and navigates to document from the drawer", async () => {
    const copySpy = vi.spyOn(clipboard, "copyTextToClipboard").mockResolvedValue(true);
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = String(input);
      if (url.includes("/sessions/conv-drawer/messages")) {
        return new Response(JSON.stringify({
          items: [{
            message: {
              id: "msg-1",
              conversationId: "conv-drawer",
              role: "assistant",
              content: "结论见[1]",
              status: "COMPLETED",
              errorMessage: "",
              createdAt: "2026-12-23T00:00:00Z",
            },
            citations: [{ ...citation, chunkRevision: 2 }],
          }],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-drawer",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Drawer Citation Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <Routes>
              <Route path="/chat" element={<ChatConversation conversation={conversation} />} />
              <Route path="/documents/:documentId" element={<LocationProbe />} />
            </Routes>
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    // Copy answer button works on persisted assistant messages.
    fireEvent.click(await screen.findByTestId("message-copy-btn"));
    expect(copySpy).toHaveBeenCalledWith("结论见[1]");

    // Clicking inline [1] opens the in-chat citation drawer without navigating away.
    const inlineChip = await screen.findByRole("button", { name: /^\[1\]$/ });
    fireEvent.click(inlineChip);
    expect(screen.queryByTestId("nav-location")).toBeNull();
    const openDocBtn = await screen.findByTestId("citation-drawer-open-doc");
    fireEvent.click(openDocBtn);

    const dest = await screen.findByTestId("nav-location");
    expect(dest.textContent).toBe("/documents/doc-1?chunk=chunk-1&revision=2&from=kb-1");
  });

  it("keeps preserved partial stopped answer when refetched history only persists a CANCELLED tombstone", async () => {
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-tomb:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-tomb:${seq}`, request_id: "req-tomb", sequence: seq, type, data })}\n\n`);

    let cancelledPersisted = false;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-tomb/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(sseFrame(1, "delta", { delta: "同步取消前的部分输出" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        cancelledPersisted = true;
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-tomb/messages")) {
        const items = cancelledPersisted
          ? [
            {
              message: {
                id: "msg-u-cancel",
                conversationId: "conv-tomb",
                role: "user",
                content: "取消测试",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:00:00Z",
              },
              citations: [],
            },
            {
              message: {
                id: "msg-a-cancel",
                conversationId: "conv-tomb",
                role: "assistant",
                content: "",
                status: "CANCELLED",
                errorCode: "cancelled",
                createdAt: "2026-12-23T00:00:01Z",
              },
              citations: [],
            },
          ]
          : [];
        return new Response(JSON.stringify({ items }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-tomb",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Cancel Tombstone Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    // Wait for initial empty history fetch to complete before sending.
    await screen.findByText("还没有消息，提出第一个问题。");
    const textarea = screen.getByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "取消测试" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("同步取消前的部分输出")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("chat-stop-btn"));

    // Wait for refetched CANCELLED tombstone message to render in history.
    await screen.findByTestId("message-assistant");
    const stoppedBubble = screen.getByTestId("message-stopped");
    expect(stoppedBubble).toHaveTextContent("同步取消前的部分输出");
  });

  it("does not wipe stopped partial answer with pre-existing history when sent before history finishes loading", async () => {
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-early:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-early:${seq}`, request_id: "req-early", sequence: seq, type, data })}\n\n`);

    let resolveInitialHistory!: (response: Response) => void;
    let initialResolved = false;
    const preExistingHistory = {
      items: [
        {
          message: {
            id: "msg-old-user",
            conversationId: "conv-early",
            role: "user",
            content: "历史问题",
            status: "COMPLETED",
            createdAt: "2026-12-22T00:00:00Z",
          },
          citations: [],
        },
        {
          message: {
            id: "msg-old-assistant",
            conversationId: "conv-early",
            role: "assistant",
            content: "历史回答内容",
            status: "COMPLETED",
            createdAt: "2026-12-22T00:00:01Z",
          },
          citations: [],
        },
      ],
    };

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-early/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(sseFrame(1, "delta", { delta: "首屏加载中截断的草稿" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-early/messages")) {
        if (!initialResolved) {
          return await new Promise<Response>((resolve) => {
            resolveInitialHistory = (resp) => {
              initialResolved = true;
              resolve(resp);
            };
          });
        }
        return new Response(JSON.stringify(preExistingHistory), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-early",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Early Send Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    // Send immediately while initial messages query is still loading.
    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "抢先提问" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("首屏加载中截断的草稿")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("chat-stop-btn"));
    expect(await screen.findByTestId("message-stopped")).toHaveTextContent("首屏加载中截断的草稿");

    // Now pre-existing conversation history finishes loading; it must NOT wipe stoppedAnswer.
    resolveInitialHistory(
      new Response(JSON.stringify(preExistingHistory), { status: 200, headers: { "Content-Type": "application/json" } }),
    );
    expect(await screen.findByText("历史回答内容")).toBeInTheDocument();
    expect(screen.getByTestId("message-stopped")).toHaveTextContent("首屏加载中截断的草稿");
  });

  it("deduplicates stopped partial answer after empty loaded history refetches a persisted COMPLETED assistant message", async () => {
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-empty-stop:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-empty-stop:${seq}`, request_id: "req-empty-stop", sequence: seq, type, data })}\n\n`);

    let completedPersisted = false;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-empty-stop/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(sseFrame(1, "delta", { delta: "首轮截断前草稿" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        completedPersisted = true;
        return new Response(JSON.stringify({ status: "COMPLETED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-empty-stop/messages")) {
        const items = completedPersisted
          ? [
            {
              message: {
                id: "msg-u-1",
                conversationId: "conv-empty-stop",
                role: "user",
                content: "首轮问题",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:00:00Z",
              },
              citations: [],
            },
            {
              message: {
                id: "msg-a-1",
                conversationId: "conv-empty-stop",
                role: "assistant",
                content: "服务端已完成的最终回答",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:00:01Z",
              },
              citations: [],
            },
          ]
          : [];
        return new Response(JSON.stringify({ items }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-empty-stop",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Empty History Stop Dedup Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    // Wait for initial empty history fetch to complete (historyLoaded=true, baselineMessageId="").
    await screen.findByText("还没有消息，提出第一个问题。");
    const textarea = screen.getByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "首轮问题" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("首轮截断前草稿")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("chat-stop-btn"));

    // Once refetched persisted COMPLETED assistant message renders, stopped bubble must be deduplicated/removed.
    const persistedBubble = await screen.findByTestId("message-assistant");
    expect(persistedBubble).toHaveTextContent("服务端已完成的最终回答");
    await waitFor(() => {
      expect(screen.queryByTestId("message-stopped")).toBeNull();
    });
    expect(screen.getAllByTestId("message-assistant")).toHaveLength(1);
  });

  it("keeps stopped partial answer on non-empty history until a new COMPLETED assistant message appears after baseline", async () => {
    const encoder = new TextEncoder();
    const sseFrame = (seq: number, type: string, data: Record<string, unknown>) =>
      encoder.encode(`id: req-nonempty-stop:${seq}\nevent: ${type}\ndata: ${JSON.stringify({ event_id: `req-nonempty-stop:${seq}`, request_id: "req-nonempty-stop", sequence: seq, type, data })}\n\n`);

    const baselineItems = [
      {
        message: {
          id: "msg-old-user",
          conversationId: "conv-nonempty-stop",
          role: "user",
          content: "第一轮问题",
          status: "COMPLETED",
          createdAt: "2026-12-23T00:00:00Z",
        },
        citations: [],
      },
      {
        message: {
          id: "msg-old",
          conversationId: "conv-nonempty-stop",
          role: "assistant",
          content: "第一轮已落盘回答",
          status: "COMPLETED",
          createdAt: "2026-12-23T00:00:01Z",
        },
        citations: [],
      },
    ];
    let phase: "baseline" | "cancelled" | "completed" = "baseline";
    let historyFetches = 0;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-nonempty-stop/messages") && init?.method === "POST") {
        const body = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(sseFrame(1, "delta", { delta: "第二轮截断草稿" }));
          },
        });
        return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (url.includes("/requests/") && url.endsWith("/cancel")) {
        phase = "cancelled";
        return new Response(JSON.stringify({ status: "CANCELLED" }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/sessions/conv-nonempty-stop/messages")) {
        historyFetches += 1;
        if (phase === "baseline") {
          return new Response(JSON.stringify({ items: baselineItems }), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        if (phase === "cancelled") {
          return new Response(JSON.stringify({
            items: [
              ...baselineItems,
              {
                message: {
                  id: "msg-turn2-user",
                  conversationId: "conv-nonempty-stop",
                  role: "user",
                  content: "第二轮问题",
                  status: "COMPLETED",
                  createdAt: "2026-12-23T00:01:00Z",
                },
                citations: [],
              },
              {
                message: {
                  id: "msg-turn2-cancelled",
                  conversationId: "conv-nonempty-stop",
                  role: "assistant",
                  content: "",
                  status: "CANCELLED",
                  errorCode: "cancelled",
                  createdAt: "2026-12-23T00:01:01Z",
                },
                citations: [],
              },
            ],
          }), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        return new Response(JSON.stringify({
          items: [
            ...baselineItems,
            {
              message: {
                id: "msg-turn2-user",
                conversationId: "conv-nonempty-stop",
                role: "user",
                content: "第二轮问题",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:01:00Z",
              },
              citations: [],
            },
            {
              message: {
                id: "msg-turn2-completed",
                conversationId: "conv-nonempty-stop",
                role: "assistant",
                content: "第二轮最终持久化回答",
                status: "COMPLETED",
                createdAt: "2026-12-23T00:01:02Z",
              },
              citations: [],
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-nonempty-stop",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Non-Empty History Stop Dedup Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    // Wait for pre-existing assistant message (historyLoaded=true, baselineMessageId="msg-old").
    expect(await screen.findByText("第一轮已落盘回答")).toBeInTheDocument();
    const textarea = screen.getByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "第二轮问题" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByText("第二轮截断草稿")).toBeInTheDocument();
    const fetchesBeforeStop = historyFetches;
    fireEvent.click(screen.getByTestId("chat-stop-btn"));

    // First refetch after Stop has old history + CANCELLED tombstone -> stopped bubble must stay visible.
    await waitFor(() => expect(historyFetches).toBeGreaterThan(fetchesBeforeStop));
    expect(await screen.findByText("第二轮问题")).toBeInTheDocument();
    expect(screen.getByTestId("message-stopped")).toHaveTextContent("第二轮截断草稿");

    // Once refetch appends a new COMPLETED assistant message after msg-old, stopped bubble clears with zero duplicates.
    phase = "completed";
    await client.invalidateQueries({ queryKey: ["conversations", conversation.id, "messages"] });
    expect(await screen.findByText("第二轮最终持久化回答")).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.queryByTestId("message-stopped")).toBeNull();
    });
    expect(screen.getAllByTestId("message-assistant")).toHaveLength(2);
  });

  it("clears pendingUser when streaming throws an error so no phantom user bubble remains stranded", async () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.includes("/sessions/conv-throw/messages") && init?.method === "POST") {
        return new Response(
          JSON.stringify({ error: "rate_limited", message: "too many requests" }),
          { status: 429, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.includes("/sessions/conv-throw/messages")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const conversation: Conversation = {
      id: "conv-throw",
      knowledgeBaseId: "kb-1",
      tenantId: "tenant-1",
      userId: "user-1",
      title: "Throw Cleanup Test",
      createdAt: "2026-12-23T00:00:00Z",
      updatedAt: "2026-12-23T00:00:00Z",
    };

    render(
      <MemoryRouter initialEntries={["/chat"]}>
        <QueryClientProvider client={client}>
          <App>
            <ChatConversation conversation={conversation} />
          </App>
        </QueryClientProvider>
      </MemoryRouter>,
    );

    const textarea = await screen.findByRole("textbox", { name: "问题" });
    fireEvent.change(textarea, { target: { value: "限流失败的问题" } });
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));

    expect(await screen.findByRole("alert")).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.queryByTestId("message-user")).toBeNull();
    });
    expect(screen.queryByText("限流失败的问题")).toBeNull();
  });
});