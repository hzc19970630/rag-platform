import { App } from "antd";
import { createEvent, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "../../api/client";
import type { TableAskResult, TableAskSQLResult } from "../../api/types";
import i18n from "../../i18n";
import { TableQaDrawer } from "./TableQaDrawer";

vi.mock("../../api/client", () => ({
  api: vi.fn(),
  jsonInit: (body: unknown) => ({ body: JSON.stringify(body) }),
}));

vi.mock("../../api/hooks", () => ({
  useTableAssets: () => ({
    data: [{ id: "asset-1", sheet: "Sheet1", rowCount: 3 }],
    isLoading: false,
  }),
}));

const answer: TableAskResult = {
  route: "aggregate",
  operation: "sum",
  confidence: 0.92,
  matchedRules: ["aggregate.sum"],
  assetId: "asset-1",
  documentId: "doc-a",
  sheet: "Sheet1",
  header: ["订单号", "客户", "数量"],
  column: "数量",
  rows: [
    { rowNumber: 2, cells: { 订单号: "A-100", 客户: "张三", 数量: "2" } },
    { rowNumber: 4, cells: { 订单号: "A-102", 客户: "张三", 数量: "3" } },
  ],
  matchedRows: 2,
  totalRows: 3,
  value: 5,
  notes: [],
};

const preview: TableAskSQLResult = {
  preview: true,
  sql: "SELECT row_number, cells FROM table_rows WHERE table_asset_id = 'asset-1' LIMIT 200",
  plan: {
    operation: "sum",
    column: "数量",
    filters: [{ column: "客户", op: "eq", value: "张三" }],
    confidence: 0.9,
  },
  estimatedRows: 2,
  fallback: false,
  matchedRows: 0,
  elapsedMs: 4,
  notes: [],
};

const executed: TableAskSQLResult = {
  ...preview,
  preview: false,
  result: { ...answer, value: 5 },
  matchedRows: 2,
  elapsedMs: 12,
};

const fallbackPreview: TableAskSQLResult = {
  preview: true,
  sql: "",
  estimatedRows: 0,
  fallback: true,
  fallbackReason: "low_confidence",
  matchedRows: 0,
  elapsedMs: 3,
  notes: ["fallback to deterministic table filtering: low_confidence"],
};

function renderDrawer() {
  return render(
    <App>
      <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-a" />
    </App>,
  );
}

function ask(question: string) {
  fireEvent.change(screen.getByPlaceholderText(/例如/), { target: { value: question } });
}

describe("TableQaDrawer", () => {
  const mocked = vi.mocked(api);
  beforeEach(() => mocked.mockReset());

  it("shows deterministic answers with sheet and row citations", async () => {
    mocked.mockResolvedValue(answer);
    renderDrawer();
    ask("张三的数量总和是多少");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    expect(await screen.findByText("A-100")).toBeInTheDocument();
    expect(screen.getAllByText("张三")).toHaveLength(2);
    expect(screen.getAllByText("Sheet1 · 行号").length).toBeGreaterThan(0);
    expect(screen.getByText("#2")).toBeInTheDocument();
    expect(screen.getByText("5")).toBeInTheDocument();
  });

  it("previews SQL and executes it on demand", async () => {
    mocked.mockImplementation((async (...args: unknown[]) => {
      const [path, init] = args as [string, RequestInit | undefined];
      if (String(path).endsWith("/tables/ask/sql")) {
        const body = JSON.parse(String(init?.body ?? "{}")) as { preview?: boolean };
        return body.preview ? preview : executed;
      }
      return answer;
    }) as never);
    renderDrawer();
    ask("张三的数量总和是多少");
    fireEvent.click(screen.getByRole("button", { name: /预览 SQL/ }));
    expect(await screen.findByText(/SELECT row_number/)).toBeInTheDocument();
    expect(screen.getByText("预计影响行数")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /执行 SQL/ }));
    await waitFor(() => expect(screen.getByText(/#4/)).toBeInTheDocument());
    expect(screen.getByText("A-102")).toBeInTheDocument();
  });

  it("marks a rejected plan as a deterministic fallback without an execute action", async () => {
    mocked.mockResolvedValue(fallbackPreview);
    renderDrawer();
    ask("张三的数量总和是多少");
    fireEvent.click(screen.getByRole("button", { name: /预览 SQL/ }));
    expect(await screen.findByText("已回退到确定性筛选")).toBeInTheDocument();
    expect(screen.getByText(/low_confidence/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /执行 SQL/ })).not.toBeInTheDocument();
  });

  it("ignores Enter during CJK IME composition and submits on confirmed Enter", async () => {
    mocked.mockResolvedValue(answer);
    renderDrawer();
    const textarea = screen.getByPlaceholderText(/例如/);
    fireEvent.change(textarea, { target: { value: "张三的数量总和" } });

    const composingEnter = createEvent.keyDown(textarea, { key: "Enter", isComposing: true });
    fireEvent(textarea, composingEnter);
    expect(composingEnter.defaultPrevented).toBe(false);

    const keyCode229Enter = createEvent.keyDown(textarea, { key: "Enter", keyCode: 229 });
    fireEvent(textarea, keyCode229Enter);
    expect(keyCode229Enter.defaultPrevented).toBe(false);
    expect(mocked).not.toHaveBeenCalled();

    const confirmedEnter = createEvent.keyDown(textarea, { key: "Enter" });
    fireEvent(textarea, confirmedEnter);
    expect(confirmedEnter.defaultPrevented).toBe(true);
    await waitFor(() => expect(mocked).toHaveBeenCalledTimes(1));
  });

  it("aborts in-flight requests on unmount and resets state when knowledgeBaseId changes", async () => {
    let activeSignal: AbortSignal | undefined;
    mocked.mockImplementationOnce(((_path: string, init?: RequestInit) => {
      activeSignal = init?.signal ?? undefined;
      return new Promise((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }) as never);

    const view = render(
      <App>
        <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-a" />
      </App>,
    );
    ask("未完成的提问");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await waitFor(() => expect(activeSignal).toBeDefined());
    expect(activeSignal?.aborted).toBe(false);

    // Switching knowledgeBaseId aborts in-flight request and clears question/results.
    view.rerender(
      <App>
        <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-b" />
      </App>,
    );
    expect(activeSignal?.aborted).toBe(true);
    expect((screen.getByPlaceholderText(/例如/) as HTMLTextAreaElement).value).toBe("");

    // Unmounting also aborts an active request.
    let secondSignal: AbortSignal | undefined;
    mocked.mockImplementationOnce(((_path: string, init?: RequestInit) => {
      secondSignal = init?.signal ?? undefined;
      return new Promise((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }) as never);
    ask("卸载中止测试");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await waitFor(() => expect(secondSignal).toBeDefined());
    view.unmount();
    expect(secondSignal?.aborted).toBe(true);
  });

  it("shows cancelled toast only on explicit cancel and ignores stale aborts or errors after KB/asset reset", async () => {
    let rejectFirst!: (reason?: unknown) => void;
    mocked.mockImplementationOnce(((_path: string, init?: RequestInit) => {
      return new Promise((_resolve, reject) => {
        rejectFirst = reject;
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }) as never);

    const view = render(
      <App>
        <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-a" />
      </App>,
    );
    ask("切换知识库测试");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await waitFor(() => expect(mocked).toHaveBeenCalledTimes(1));

    // Switching knowledgeBaseId aborts in-flight request silently without cancelled toast.
    view.rerender(
      <App>
        <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-b" />
      </App>,
    );
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText(i18n.t("tableQa.cancelled"))).toBeNull();

    // Non-abort rejection from a superseded epoch after initialAssetId change must not set error state.
    mocked.mockImplementationOnce((() => new Promise((_resolve, reject) => {
      rejectFirst = reject;
    })) as never);
    ask("旧请求迟到错误");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    await waitFor(() => expect(mocked).toHaveBeenCalledTimes(2));

    view.rerender(
      <App>
        <TableQaDrawer open onClose={() => undefined} knowledgeBaseId="kb-b" initialAssetId="asset-2" />
      </App>,
    );
    rejectFirst(new Error("stale backend error"));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText("stale backend error")).toBeNull();

    // Explicit user click on Cancel button shows the cancelled toast.
    mocked.mockImplementationOnce(((_path: string, init?: RequestInit) => {
      return new Promise((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }) as never);
    ask("手动取消测试");
    fireEvent.click(screen.getByRole("button", { name: /提\s*问/ }));
    const cancelBtn = await screen.findByRole("button", { name: /取\s*消/ });
    fireEvent.click(cancelBtn);
    expect(await screen.findByText(i18n.t("tableQa.cancelled"))).toBeInTheDocument();
  });
});
