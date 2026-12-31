import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "../api/client";
import { SessionProvider } from "../session";
import { configurationFixture, meWith } from "../test/fixtures";
import { AdminPage } from "./AdminPage";
import { DocumentPage } from "./DocumentPage";
import { KnowledgeBasePage } from "./KnowledgeBasePage";
import { KnowledgeBasesPage } from "./KnowledgeBasesPage";
import { OpsPage } from "./OpsPage";
import { App } from "../App";
import i18n from "../i18n";

const knowledgeBase = {
  id: "kb-1",
  tenantId: "tenant-1",
  ownerId: "user-1",
  name: "Test KB",
  description: "Description",
  embeddingModel: "bge-m3",
  embeddingDimension: 1024,
  aclVersion: 3,
  retrievalConfig: {},
  indexingStrategy: {},
  createdAt: "2026-11-01T00:00:00Z",
  updatedAt: "2026-11-01T00:00:00Z",
};

const projectionStatus = {
  knowledgeBaseId: "kb-1",
  joinStatus: "KNOWLEDGE_PARTIAL",
  wikiEnabled: true,
  graphEnabled: false,
  runs: [],
  relationRuns: [],
  pages: { total: 0, published: 0, pendingReview: 0, stale: 0, indexed: 0 },
  graph: { snapshots: 0, activeSnapshot: "", entities: 0, relations: 0, pendingReview: 0 },
};

function pageData(url: string): unknown {
  if (url.includes("/knowledge-bases/kb-1/configuration")) return configurationFixture();
  if (url.includes("/knowledge-bases/kb-1/projection")) return projectionStatus;
  if (url.includes("/knowledge-bases/kb-1/documents")) return { items: [], hasMore: false };
  if (url.includes("/knowledge-bases/kb-1/members")) return { items: [] };
  if (url.includes("/knowledge-bases/kb-1/connectors")) return { connectors: [] };
  if (url.endsWith("/knowledge-bases/kb-1")) return knowledgeBase;
  if (url.endsWith("/knowledge-bases")) return { items: [knowledgeBase] };
  if (url.includes("/documents/doc-1/status")) {
    return {
      document: { id: "doc-1", filename: "doc.md", status: "EVIDENCE_READY", knowledgeBaseId: "kb-1" },
      version: { id: "ver-1", status: "EVIDENCE_READY", version: 1, sizeBytes: 10 },
      contentReady: true,
      stages: [],
      pipeline: { id: "pipe-1", status: "EVIDENCE_READY" },
    };
  }
  if (url.includes("/documents/doc-1/versions")) return { items: [{ id: "ver-1", version: 1, status: "EVIDENCE_READY" }] };
  if (url.includes("/documents/doc-1/index-estimate")) return { tableCount: 0, sheets: [] };
  if (url.includes("/documents/doc-1/content")) return { blocks: [{ blockId: "b-1", kind: "text", text: "hello content", headingPath: "", pageNumber: 0, sourcePath: "" }], title: "", language: "", truncated: false };
  if (url.includes("/documents/doc-1/chunks")) return { items: [], hasMore: false };
  if (url.includes("/ops/metrics")) return { counters: {}, gauges: {}, timings: {}, queues: {}, operations: { outboxBacklog: 0 } };
  if (url.includes("/ops/dead-letters")) return { items: [] };
  if (url.endsWith("/api-keys")) return { items: [] };
  return {};
}

function stubFetch(handler: (url: string, init?: RequestInit) => { status?: number; body: unknown } = (url) => ({ body: pageData(url) })) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const response = handler(String(input), init);
    return new Response(JSON.stringify(response.body ?? {}), {
      status: response.status ?? 200,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function renderPage(node: ReactNode, path: string, capabilities = [
  "knowledge_base:read", "knowledge_base:write", "knowledge_base:delete",
  "knowledge_base:manage_members", "chat", "tenant:admin",
]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <SessionProvider value={meWith(capabilities)}>
          <MemoryRouter initialEntries={[path]}>
            <Routes>
              <Route path="/knowledge-bases" element={<KnowledgeBasesPage />} />
              <Route path="/knowledge-bases/:knowledgeBaseId" element={<KnowledgeBasePage />} />
              <Route path="/documents/:documentId" element={<DocumentPage />} />
              <Route path="/ops" element={<OpsPage />} />
              <Route path="*" element={node} />
            </Routes>
          </MemoryRouter>
        </SessionProvider>
      </AntdApp>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.pushState({}, "", "/");
});

describe("page smoke tests", () => {
  it("renders the knowledge base list", async () => {
    stubFetch();
    renderPage(<KnowledgeBasesPage />, "/knowledge-bases");
    expect(await screen.findByText("Test KB")).toBeInTheDocument();
  });

  it("renders a knowledge base detail page", async () => {
    stubFetch();
    const page = renderPage(<KnowledgeBasePage />, "/knowledge-bases/kb-1");
    await waitFor(() => expect(page.container.textContent).toContain("Test KB"));
  });

  it("opens the knowledge base chat with a history entry", async () => {
    stubFetch();
    const page = renderPage(<KnowledgeBasePage />, "/knowledge-bases/kb-1");
    await waitFor(() => expect(page.container.textContent).toContain("Test KB"));
    fireEvent.click(screen.getByTestId("kb-chat-toggle"));
    expect(await screen.findByTestId("kb-chat-history")).toBeInTheDocument();
    expect(await screen.findByText(i18n.t("chat.noConversations"))).toBeInTheDocument();
  });

  it("filters documents by folder and shows tags", async () => {
    const calls: string[] = [];
    stubFetch((url) => {
      calls.push(url);
      if (url.includes("/knowledge-bases/kb-1/folders")) {
        return {
          body: {
            items: [{
              id: "fld-1", knowledgeBaseId: "kb-1", parentId: "", name: "Contracts",
              path: "/fld-1/", depth: 1, createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
            }],
          },
        };
      }
      if (url.includes("/knowledge-bases/kb-1/tags")) {
        return { body: { items: [{ id: "tag-1", knowledgeBaseId: "kb-1", name: "Finance", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z" }] } };
      }
      if (url.includes("/knowledge-bases/kb-1/documents")) {
        return {
          body: {
            items: [{
              document: {
                id: "doc-1", filename: "contract.pdf", mimeType: "application/pdf", status: "EVIDENCE_READY",
                latestVersionId: "ver-1", folderId: "", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
              },
              version: { id: "ver-1", version: 1, sizeBytes: 10, status: "EVIDENCE_READY" },
              contentReady: true,
              previewable: true,
              tags: [{ id: "tag-1", name: "Finance" }],
            }],
            nextCursor: "",
            hasMore: false,
          },
        };
      }
      return { body: pageData(url) };
    });
    renderPage(<KnowledgeBasePage />, "/knowledge-bases/kb-1");
    await screen.findByText("Finance");
    fireEvent.click(screen.getByText("Contracts"));
    await waitFor(() => expect(calls.some((url) => url.includes("folder_id=fld-1"))).toBe(true));

    const search = screen.getByPlaceholderText("搜索文件夹");
    fireEvent.change(search, { target: { value: "zzz" } });
    expect(await screen.findByText("没有匹配的文件夹。")).toBeInTheDocument();
    fireEvent.change(search, { target: { value: "" } });
    expect(await screen.findByText("Contracts")).toBeInTheDocument();

  });

  it("submits a batch move for selected documents", async () => {
    const bodies: string[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/knowledge-bases/kb-1/documents/batch")) {
        bodies.push(String(init?.body ?? ""));
        return { body: { items: [{ documentId: "doc-1", ok: true }] } };
      }
      if (url.includes("/knowledge-bases/kb-1/documents")) {
        return {
          body: {
            items: [{
              document: {
                id: "doc-1", filename: "contract.pdf", mimeType: "application/pdf", status: "EVIDENCE_READY",
                latestVersionId: "ver-1", folderId: "", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
              },
              version: { id: "ver-1", version: 1, sizeBytes: 10, status: "EVIDENCE_READY" },
              contentReady: true,
              previewable: true,
              tags: [],
            }],
            nextCursor: "",
            hasMore: false,
          },
        };
      }
      return { body: pageData(url) };
    });
    const page = renderPage(<KnowledgeBasePage />, "/knowledge-bases/kb-1");
    await screen.findByText("contract.pdf");
    const checkbox = page.container.querySelector(".ant-table-tbody .ant-checkbox-input") as HTMLInputElement;
    expect(checkbox).toBeTruthy();
    fireEvent.click(checkbox);
    await screen.findByText(/已选 1 项/);
    fireEvent.click(screen.getByRole("button", { name: /移\s*动/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^确\s*认$/ }));
    await waitFor(() => expect(bodies.length).toBeGreaterThan(0));
    expect(JSON.parse(bodies[0])).toMatchObject({ action: "move", documentIds: ["doc-1"], folderId: "" });
  });

  it("renders a document detail page", async () => {
    stubFetch();
    const page = renderPage(<DocumentPage />, "/documents/doc-1");
    await waitFor(() => expect(page.container.textContent).toContain("doc.md"));
  });

  it("lazy loads document content on demand", async () => {
    const urls: string[] = [];
    stubFetch((url) => {
      urls.push(url);
      return { body: pageData(url) };
    });
    const page = renderPage(<DocumentPage />, "/documents/doc-1");
    await waitFor(() => expect(page.container.textContent).toContain("doc.md"));
    expect(urls.some((url) => url.includes("/documents/doc-1/content"))).toBe(false);

    fireEvent.click(await screen.findByRole("button", { name: "加载内容预览" }));
    await waitFor(() => expect(urls.some((url) => url.includes("/documents/doc-1/content"))).toBe(true));
    expect(await screen.findByText("hello content")).toBeInTheDocument();
  });

  it("shows historical citation hint when cited chunk revision differs from current revision", async () => {
    const urls: string[] = [];
    stubFetch((url) => {
      urls.push(url);
      if (url.includes("/chunks/chunk-1")) {
        return {
          body: {
            chunkId: "chunk-1",
            content: "historical cited passage",
            contentHash: "h1",
            documentId: "doc-1",
            documentVersionId: "ver-1",
            endOffset: 24,
            headingPath: "Section 1",
            knowledgeBaseId: "kb-1",
            ordinal: 0,
            pageNumber: 1,
            parentId: "p-1",
            sourcePath: "doc.md",
            startOffset: 0,
            status: "EVIDENCE_READY",
            currentRevision: 2,
            chunkRevision: 1,
            editable: true,
          },
        };
      }
      return { body: pageData(url) };
    });

    renderPage(<DocumentPage />, "/documents/doc-1?chunk=chunk-1&revision=1");
    expect(await screen.findByText("historical cited passage")).toBeInTheDocument();
    expect(await screen.findByText(i18n.t("document.historicalRevisionHint", { shown: 1, current: 2 }))).toBeInTheDocument();
    expect(urls.some((url) => url.endsWith("/chunks/chunk-1?revision=1"))).toBe(true);
  });

  it("edits an editable chunk and opens the read-only revision history drawer", async () => {
    const revisionBodies: string[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/chunks/chunk-1/revisions") && init?.method === "POST") {
        revisionBodies.push(String(init?.body ?? ""));
        return {
          body: {
            chunkId: "chunk-1",
            content: "after edit",
            contentHash: "h2",
            documentId: "doc-1",
            documentVersionId: "ver-1",
            endOffset: 10,
            headingPath: "Section 1",
            knowledgeBaseId: "kb-1",
            ordinal: 0,
            pageNumber: 1,
            parentId: "p-1",
            sourcePath: "doc.md",
            startOffset: 0,
            status: "EVIDENCE_READY",
            currentRevision: 2,
            chunkRevision: 2,
            editable: true,
          },
        };
      }
      if (url.endsWith("/chunks/chunk-1/revisions")) {
        return {
          body: {
            chunkId: "chunk-1",
            currentRevision: 2,
            items: [
              {
                id: "rev-2",
                chunkId: "chunk-1",
                revision: 2,
                content: "after edit",
                contentHash: "h2",
                editor: "dev-user",
                reason: "fix typo",
                current: true,
                createdAt: "2026-12-23T00:00:00Z",
              },
              {
                id: "rev-1",
                chunkId: "chunk-1",
                revision: 1,
                content: "before edit",
                contentHash: "h1",
                editor: "",
                reason: "",
                current: false,
                createdAt: "2026-12-22T00:00:00Z",
              },
            ],
          },
        };
      }
      if (url.includes("/documents/doc-1/chunks")) {
        return {
          body: {
            documentId: "doc-1",
            documentVersionId: "ver-1",
            items: [
              {
                chunkId: "chunk-1",
                content: "before edit",
                contentHash: "h1",
                documentId: "doc-1",
                documentVersionId: "ver-1",
                endOffset: 11,
                headingPath: "Section 1",
                knowledgeBaseId: "kb-1",
                ordinal: 0,
                pageNumber: 1,
                parentId: "p-1",
                sourcePath: "doc.md",
                startOffset: 0,
                status: "EVIDENCE_READY",
                currentRevision: 1,
                chunkRevision: 1,
                editable: true,
              },
              {
                chunkId: "chunk-2",
                content: "table row",
                contentHash: "ht",
                documentId: "doc-1",
                documentVersionId: "ver-1",
                endOffset: 9,
                headingPath: "Table",
                knowledgeBaseId: "kb-1",
                ordinal: 1,
                pageNumber: 1,
                parentId: "p-1",
                sourcePath: "doc.md",
                startOffset: 12,
                status: "EVIDENCE_READY",
                currentRevision: 1,
                chunkRevision: 1,
                editable: false,
              },
            ],
            hasMore: false,
          },
        };
      }
      return { body: pageData(url) };
    });

    renderPage(<DocumentPage />, "/documents/doc-1");
    fireEvent.click(await screen.findByRole("button", { name: "加载内容预览" }));
    expect(await screen.findByText("before edit")).toBeInTheDocument();
    const editButtons = await screen.findAllByRole("button", { name: /编辑片段/ });
    expect(editButtons).toHaveLength(1);

    fireEvent.click(editButtons[0]);
    const contentInput = await screen.findByLabelText(i18n.t("document.chunkContent"));
    const reasonInput = await screen.findByLabelText(i18n.t("document.editReason"));
    fireEvent.change(contentInput, { target: { value: "after edit" } });
    fireEvent.change(reasonInput, { target: { value: "fix typo" } });
    fireEvent.click(await screen.findByRole("button", { name: /保存修订/ }));

    await waitFor(() => expect(revisionBodies).toHaveLength(1));
    expect(JSON.parse(revisionBodies[0])).toEqual({
      content: "after edit",
      reason: "fix typo",
      expectedRevision: 1,
    });

    const historyButtons = await screen.findAllByRole("button", { name: /修订记录/ });
    fireEvent.click(historyButtons[0]);
    expect(await screen.findByText("fix typo")).toBeInTheDocument();
    expect(await screen.findByText(/dev-user/)).toBeInTheDocument();
    expect(await screen.findByText(i18n.t("document.currentRevisionTag", { revision: 2 }))).toBeInTheDocument();
  });

  it("hides chunk revision controls on parent chunks and read-only viewers, and refreshes on 409 conflict", async () => {
    let chunkReads = 0;
    stubFetch((url, init) => {
      if (url.endsWith("/chunks/chunk-1/revisions") && init?.method === "POST") {
        return { status: 409, body: { error: "conflict", message: "expected chunk revision 1, current is 2" } };
      }
      if (url.includes("/documents/doc-1/chunks")) {
        chunkReads += 1;
        return {
          body: {
            documentId: "doc-1",
            documentVersionId: "ver-1",
            items: [
              {
                chunkId: "parent-1",
                content: "parent body",
                contentHash: "hp",
                documentId: "doc-1",
                documentVersionId: "ver-1",
                endOffset: 11,
                headingPath: "Parent",
                knowledgeBaseId: "kb-1",
                ordinal: 0,
                pageNumber: 1,
                parentId: "",
                sourcePath: "doc.md",
                startOffset: 0,
                status: "PARENT",
                currentRevision: 1,
                chunkRevision: 1,
                editable: false,
              },
              {
                chunkId: "chunk-1",
                content: chunkReads > 1 ? "server r2" : "local r1",
                contentHash: "h1",
                documentId: "doc-1",
                documentVersionId: "ver-1",
                endOffset: 8,
                headingPath: "Child",
                knowledgeBaseId: "kb-1",
                ordinal: 1,
                pageNumber: 1,
                parentId: "parent-1",
                sourcePath: "doc.md",
                startOffset: 12,
                status: "EVIDENCE_READY",
                currentRevision: chunkReads > 1 ? 2 : 1,
                chunkRevision: chunkReads > 1 ? 2 : 1,
                editable: true,
              },
            ],
            hasMore: false,
          },
        };
      }
      return { body: pageData(url) };
    });

    // Read-only viewer sees revision history for child chunk only (not parent), and no edit button.
    renderPage(<DocumentPage />, "/documents/doc-1", ["knowledge_base:read"]);
    fireEvent.click(await screen.findByRole("button", { name: "加载内容预览" }));
    expect(await screen.findByText("local r1")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /编辑片段/ })).toBeNull();
    expect(screen.getAllByRole("button", { name: /修订记录/ })).toHaveLength(1);

    // Writer hits 409 conflict on save -> chunks automatically refetch latest server revision.
    renderPage(<DocumentPage />, "/documents/doc-1");
    const previews = await screen.findAllByRole("button", { name: "加载内容预览" });
    fireEvent.click(previews[previews.length - 1]);
    fireEvent.click(await screen.findByRole("button", { name: /编辑片段/ }));
    fireEvent.change(await screen.findByLabelText(i18n.t("document.chunkContent")), { target: { value: "stale attempt" } });
    fireEvent.click(await screen.findByRole("button", { name: /保存修订/ }));
    expect(await screen.findByText("server r2")).toBeInTheDocument();
  });

  it("renders the operations page for administrators", async () => {
    stubFetch();
    const page = renderPage(<OpsPage />, "/ops");
    await waitFor(() => expect(page.container.textContent).toContain("失败任务"));
  });

  it("hides the operations page from non-administrators", async () => {
    stubFetch();
    renderPage(<OpsPage />, "/ops", ["knowledge_base:read"]);
    expect(await screen.findByText(i18n.t("common.noPermission"))).toBeInTheDocument();
  });
});

describe("App routing", () => {
  it("redirects an unauthenticated session to login", async () => {
    stubFetch((url) => {
      if (url.endsWith("/me")) return { status: 401, body: { error: "unauthenticated" } };
      if (url.endsWith("/auth/config")) return { body: { oidcEnabled: false, ldapEnabled: false, devAuthEnabled: true } };
      return { body: {} };
    });
    window.history.pushState({}, "", "/knowledge-bases");
    render(<App />);
    expect((await screen.findAllByText(/登录|Login|sign in/i)).length).toBeGreaterThan(0);
  });

  it("shows a retryable error for server failures", async () => {
    stubFetch((url) => {
      if (url.endsWith("/me")) return { status: 400, body: { error: "bad_request" } };
      return { body: {} };
    });
    window.history.pushState({}, "", "/knowledge-bases");
    render(<App />);
    expect(await screen.findByRole("button", { name: /重\s*试|Retry/i })).toBeInTheDocument();
  });

  it("renders the protected shell for an authenticated session", async () => {
    stubFetch((url) => {
      if (url.endsWith("/me")) return { body: meWith(["knowledge_base:read"]) };
      return { body: pageData(url) };
    });
    window.history.pushState({}, "", "/knowledge-bases");
    render(<App />);
    expect(await screen.findByText("Test KB")).toBeInTheDocument();
  });

  it("gates upload until a writable folder is selected under folder ACLs", async () => {
    stubFetch((url) => {
      if (url.includes("/knowledge-bases/kb-1/folders")) {
        return {
          body: {
            items: [{
              id: "fld-sub", knowledgeBaseId: "kb-1", parentId: "fld-hidden",
              name: "WritableSub", path: "/Public/WritableSub/", depth: 2,
              createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
            }],
          },
        };
      }
      return { body: pageData(url) };
    });
    const baseMe = meWith(["knowledge_base:read", "knowledge_base:write"]);
    const scopedMe = {
      ...baseMe,
      scope: {
        ...baseMe.scope,
        folderScopes: { "kb-1": { folderIds: ["fld-sub"], folderPaths: ["/Public/WritableSub/"] } },
        writableFolderIds: { "kb-1": ["fld-sub"] },
      },
    };
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={scopedMe}>
            <MemoryRouter initialEntries={["/knowledge-bases/kb-1"]}>
              <Routes>
                <Route path="/knowledge-bases/:knowledgeBaseId" element={<KnowledgeBasePage />} />
              </Routes>
            </MemoryRouter>
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );
    expect(await screen.findByText("WritableSub")).toBeInTheDocument();
    const uploadBtn = screen.getByRole("button", { name: /上传文档/ });
    expect(uploadBtn).toBeDisabled();
    fireEvent.click(screen.getByText("WritableSub"));
    await waitFor(() => expect(screen.getByRole("button", { name: /上传文档/ })).not.toBeDisabled());
  });

  it("blocks /admin, /ops, and /mcp at the route guard for non-admin users", async () => {
    stubFetch((url) => {
      if (url.endsWith("/me")) return { body: meWith(["knowledge_base:read"]) };
      return { body: pageData(url) };
    });

    for (const [path, descKey] of [
      ["/admin", "admin.noPermission"],
      ["/ops", "ops.noPermission"],
      ["/mcp", "mcp.noPermission"],
    ] as const) {
      window.history.pushState({}, "", path);
      const view = render(<App />);
      expect(await screen.findByText(i18n.t(descKey))).toBeInTheDocument();
      view.unmount();
    }
  });

  it("aborts in-flight exportFaq requests when DocumentPage unmounts", async () => {
    let exportSignal: AbortSignal | undefined;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/documents/doc-1/chunks?cursor=0&limit=200")) {
        exportSignal = init?.signal ?? undefined;
        return await new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        });
      }
      if (url.includes("/documents/doc-1/chunks")) {
        return new Response(JSON.stringify({
          items: [{
            chunkId: "faq-1",
            content: "问题：测试问题？\n答案：测试回答。",
            contentHash: "h1",
            documentId: "doc-1",
            documentVersionId: "ver-1",
            endOffset: 20,
            headingPath: "FAQ",
            knowledgeBaseId: "kb-1",
            ordinal: 0,
            pageNumber: 1,
            parentId: "p-1",
            sourcePath: "faq:row-1",
            startOffset: 0,
            status: "EVIDENCE_READY",
            currentRevision: 1,
            chunkRevision: 1,
            editable: true,
          }],
          hasMore: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify(pageData(url)), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }));

    const view = renderPage(<DocumentPage />, "/documents/doc-1");
    const exportBtn = await screen.findByTestId("export-faq-csv-btn");
    fireEvent.click(exportBtn);

    await waitFor(() => expect(exportSignal).toBeDefined());
    expect(exportSignal?.aborted).toBe(false);

    view.unmount();
    expect(exportSignal?.aborted).toBe(true);
  });

  it("redirects immediately to /login when a mid-session API 401 fails refresh", async () => {
    let sessionExpired = false;
    stubFetch((url) => {
      if (url.endsWith("/auth/refresh")) return { status: 401, body: { error: "expired" } };
      if (url.endsWith("/auth/config")) return { body: { oidcEnabled: false, ldapEnabled: false, devAuthEnabled: true } };
      if (url.endsWith("/me")) {
        if (sessionExpired) return { status: 401, body: { error: "unauthenticated" } };
        return { body: meWith(["knowledge_base:read"]) };
      }
      if (url.endsWith("/protected-action")) {
        return { status: 401, body: { error: "unauthenticated" } };
      }
      return { body: pageData(url) };
    });

    window.history.pushState({}, "", "/knowledge-bases");
    const view = render(<App />);
    expect(await screen.findByText("Test KB")).toBeInTheDocument();

    sessionExpired = true;
    await expect(api("/protected-action")).rejects.toThrow();

    expect((await screen.findAllByText(/登录|Login|sign in/i)).length).toBeGreaterThan(0);
    view.unmount();
  });

  it("filters documents client-side by filename in KbDocumentsTab", async () => {
    stubFetch((url) => {
      if (url.includes("/knowledge-bases/kb-1/documents")) {
        return {
          body: {
            items: [
              {
                document: {
                  id: "doc-1", filename: "alpha-contract.pdf", mimeType: "application/pdf", status: "EVIDENCE_READY",
                  latestVersionId: "ver-1", folderId: "", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
                },
                version: { id: "ver-1", version: 1, sizeBytes: 10, status: "EVIDENCE_READY" },
                contentReady: true,
                previewable: true,
                tags: [],
              },
              {
                document: {
                  id: "doc-2", filename: "beta-handbook.md", mimeType: "text/markdown", status: "EVIDENCE_READY",
                  latestVersionId: "ver-2", folderId: "", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
                },
                version: { id: "ver-2", version: 1, sizeBytes: 20, status: "EVIDENCE_READY" },
                contentReady: true,
                previewable: true,
                tags: [],
              },
            ],
            nextCursor: "",
            hasMore: false,
          },
        };
      }
      return { body: pageData(url) };
    });

    renderPage(<KnowledgeBasePage />, "/knowledge-bases/kb-1");
    expect(await screen.findByText("alpha-contract.pdf")).toBeInTheDocument();
    expect(screen.getByText("beta-handbook.md")).toBeInTheDocument();

    const searchInput = screen.getByTestId("document-search-input");
    fireEvent.change(searchInput, { target: { value: "handbook" } });
    expect(screen.queryByText("alpha-contract.pdf")).toBeNull();
    expect(screen.getByText("beta-handbook.md")).toBeInTheDocument();
  });

  it("syncs active tab to ?tab= in KnowledgeBasePage, AdminPage, and OpsPage", async () => {
    function SearchProbe() {
      const loc = useLocation();
      return <span data-testid="search-probe">{loc.search}</span>;
    }
    stubFetch((url) => {
      if (url.endsWith("/tenant")) {
        return {
          body: {
            id: "t1", name: "Acme", knowledgeBases: 1, documents: 1, storageBytes: 10,
            chatQuestionsToday: 0, members: { total: 1, owners: 1, admins: 0, members: 0, viewers: 0 },
            createdAt: "2026-12-01T00:00:00Z",
          },
        };
      }
      if (url.endsWith("/tenant/members")) return { body: { items: [] } };
      if (url.endsWith("/ops/quality")) return { body: { helpful: 0, unhelpful: 0, citationClicks: 0 } };
      return { body: pageData(url) };
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const kbView = render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={meWith(["knowledge_base:read", "knowledge_base:manage_members", "tenant:admin"])}>
            <MemoryRouter initialEntries={["/knowledge-bases/kb-1?tab=members"]}>
              <Routes>
                <Route path="/knowledge-bases/:knowledgeBaseId" element={<><KnowledgeBasePage /><SearchProbe /></>} />
              </Routes>
            </MemoryRouter>
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );
    expect(await screen.findByText(i18n.t("members.title"))).toBeInTheDocument();
    expect(screen.getByTestId("search-probe").textContent).toBe("?tab=members");
    kbView.unmount();

    const adminView = render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={meWith(["knowledge_base:read", "tenant:admin"])}>
            <MemoryRouter initialEntries={["/admin?tab=members"]}>
              <Routes>
                <Route path="/admin" element={<><AdminPage /><SearchProbe /></>} />
              </Routes>
            </MemoryRouter>
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );
    expect(await screen.findByRole("tab", { name: new RegExp(i18n.t("admin.tabs.members")), selected: true })).toBeInTheDocument();
    expect(screen.getByTestId("search-probe").textContent).toBe("?tab=members");
    adminView.unmount();

    const opsView = render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={meWith(["knowledge_base:read", "tenant:admin"])}>
            <MemoryRouter initialEntries={["/ops"]}>
              <Routes>
                <Route path="/ops" element={<><OpsPage /><SearchProbe /></>} />
              </Routes>
            </MemoryRouter>
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("tab", { name: new RegExp(i18n.t("ops.deadLetters")) }));
    await waitFor(() => expect(screen.getByTestId("search-probe").textContent).toBe("?tab=deadLetters"));
    opsView.unmount();
  });

  it("keeps preset Select bound in rc-field-form after selecting a preset in KnowledgeBasesPage create modal", async () => {
    const createdBodies: Array<Record<string, unknown>> = [];
    stubFetch((url, init) => {
      if (url.endsWith("/presets")) {
        return {
          body: {
            items: [{
              name: "general-enterprise",
              version: "1.0.0",
              displayName: "企业通用包",
              description: "默认检索与分段配置",
              vertical: "general",
              source: "builtin",
              formats: ["pdf", "markdown"],
            }],
          },
        };
      }
      if (url.endsWith("/knowledge-bases") && init?.method === "POST") {
        createdBodies.push(JSON.parse(String(init.body ?? "{}")) as Record<string, unknown>);
        return { body: { ...knowledgeBase, id: "kb-created" } };
      }
      return { body: pageData(url) };
    });

    renderPage(<KnowledgeBasesPage />, "/knowledge-bases");
    fireEvent.click(await screen.findByTestId("kb-create-open"));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(screen.getByTestId("kb-name-input"), { target: { value: "Preset Bound KB" } });

    const presetCombobox = dialog.querySelector('[data-testid="kb-preset-select"] input, [data-testid="kb-preset-select"] [role="combobox"]') as HTMLElement
      ?? screen.getByTestId("kb-preset-select");
    fireEvent.mouseDown(presetCombobox);
    const option = await screen.findByText(/企业通用包/);
    fireEvent.click(option);

    expect(await screen.findByTestId("kb-preset-info")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /创\s*建/ }));

    await waitFor(() => expect(createdBodies).toHaveLength(1));
    expect(createdBodies[0]).toMatchObject({
      name: "Preset Bound KB",
      presetName: "general-enterprise",
      presetVersion: "1.0.0",
    });
  });
});
