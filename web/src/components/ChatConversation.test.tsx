import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { App } from "antd";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Citation, Conversation } from "../api/types";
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
});