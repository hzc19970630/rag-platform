import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Citation } from "../api/types";
import i18n from "../i18n";
import * as clipboard from "../utils/clipboard";
import { MarkdownAnswer, sanitizeHref } from "./MarkdownAnswer";

const citation1: Citation = {
  index: 1,
  chunkId: "chunk-1",
  documentId: "doc-1",
  documentVersionId: "ver-1",
  headingPath: "安全策略",
  pageNumber: 2,
  quote: "所有外发请求需经白名单校验。",
  rank: 1,
  score: 0.91,
};

const citation2: Citation = {
  index: 2,
  chunkId: "chunk-2",
  documentId: "doc-2",
  documentVersionId: "ver-2",
  headingPath: "审计规范",
  pageNumber: 5,
  quote: "审计日志保留 180 天。",
  rank: 2,
  score: 0.87,
};

describe("MarkdownAnswer", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders headings (#..####), paragraphs, line breaks, and inline formatting safely", () => {
    const content = [
      "# 一级标题",
      "## 二级标题 [1]",
      "### 三级标题",
      "#### 四级标题",
      "",
      "普通段落包含 **加粗**、*斜体*、`inline_code`、~~删除线~~ 与 snake_case_var。",
      "第二行换行内容。",
    ].join("\n");

    const onOpen = vi.fn();
    const { container } = render(
      <MarkdownAnswer content={content} citations={[citation1]} onOpen={onOpen} />,
    );

    expect(screen.getByRole("heading", { level: 1, name: "一级标题" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 2 })).toHaveTextContent("二级标题");
    expect(screen.getByRole("heading", { level: 3, name: "三级标题" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 4, name: "四级标题" })).toBeInTheDocument();

    expect(container.querySelector("strong")?.textContent).toBe("加粗");
    expect(container.querySelector("em")?.textContent).toBe("斜体");
    expect(container.querySelector("code.md-inline-code")?.textContent).toBe("inline_code");
    expect(container.querySelector("del")?.textContent).toBe("删除线");
    expect(container.textContent).toContain("snake_case_var");
    expect(container.querySelector("br")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: /^\[1\]$/ }));
    expect(onOpen).toHaveBeenCalledWith(citation1);
  });

  it("renders GFM pipe tables inside a horizontal scroll wrapper with alignment and inline citations", () => {
    const content = [
      "| 指标 | 目标值 | 说明 |",
      "| :--- | :---: | ---: |",
      "| 保留期 | **180天** | 参见 [2] |",
      "| 白名单 | `strict` | 转义 \\| 竖线 [1] |",
    ].join("\n");

    const onOpen = vi.fn();
    const { container } = render(
      <MarkdownAnswer content={content} citations={[citation1, citation2]} onOpen={onOpen} />,
    );

    expect(container.querySelector(".md-table-wrap table.md-table")).toBeTruthy();
    const headers = screen.getAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["指标", "目标值", "说明"]);
    expect(headers[1]).toHaveStyle({ textAlign: "center" });
    expect(headers[2]).toHaveStyle({ textAlign: "right" });

    expect(screen.getByText("180天").tagName).toBe("STRONG");
    expect(screen.getByText("strict").tagName).toBe("CODE");
    expect(container.textContent).toContain("转义 | 竖线");

    fireEvent.click(screen.getByRole("button", { name: /^\[2\]$/ }));
    expect(onOpen).toHaveBeenCalledWith(citation2);
    fireEvent.click(screen.getByRole("button", { name: /^\[1\]$/ }));
    expect(onOpen).toHaveBeenCalledWith(citation1);
  });

  it("renders fenced code blocks with language badge and one-click copy button", async () => {
    const copySpy = vi.spyOn(clipboard, "copyTextToClipboard").mockResolvedValue(true);
    const content = [
      "示例代码：",
      "```sql",
      "SELECT id, count(*) FROM documents GROUP BY id;",
      "```",
    ].join("\n");

    render(<MarkdownAnswer content={content} citations={[]} onOpen={vi.fn()} />);

    const block = screen.getByTestId("markdown-code-block");
    expect(block).toHaveTextContent("sql");
    expect(block).toHaveTextContent("SELECT id, count(*) FROM documents GROUP BY id;");

    const copyBtn = screen.getByRole("button", { name: i18n.t("chat.copyCode") });
    fireEvent.click(copyBtn);

    expect(copySpy).toHaveBeenCalledWith("SELECT id, count(*) FROM documents GROUP BY id;");
    await waitFor(() => {
      expect(screen.getByRole("button", { name: i18n.t("chat.codeCopied") })).toBeInTheDocument();
    });
  });

  it("renders unordered lists, ordered lists, nested items, and blockquotes", () => {
    const content = [
      "> 核心结论来自制度文件 [1]",
      "",
      "- 第一项",
      "  - 子项 A",
      "- 第二项",
      "",
      "1. 步骤一",
      "2. 步骤二 [2]",
    ].join("\n");

    const onOpen = vi.fn();
    const { container } = render(
      <MarkdownAnswer content={content} citations={[citation1, citation2]} onOpen={onOpen} />,
    );

    const quote = container.querySelector("blockquote.md-blockquote");
    expect(quote).toBeTruthy();
    expect(quote?.textContent).toContain("核心结论来自制度文件");

    expect(container.querySelectorAll("ul.md-ul").length).toBe(2);
    expect(container.querySelector("ol.md-ol")).toBeTruthy();
    expect(screen.getByText("子项 A")).toBeInTheDocument();
    expect(screen.getByText("步骤一")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /^\[2\]$/ }));
    expect(onOpen).toHaveBeenCalledWith(citation2);
  });

  it("renders both single [1] and multi-citation [1, 2] chips and leaves unknown indices as plain text", () => {
    const onOpen = vi.fn();
    render(
      <MarkdownAnswer
        content="综合依据 [1, 2]，补充参考 [1，9]，未知来源 [99]。"
        citations={[citation1, citation2]}
        onOpen={onOpen}
      />,
    );

    const btn1 = screen.getAllByRole("button", { name: /^\[1\]$/ });
    const btn2 = screen.getByRole("button", { name: /^\[2\]$/ });
    expect(btn1).toHaveLength(2);
    expect(btn2).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /\[9\]/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /\[99\]/ })).toBeNull();

    fireEvent.click(btn1[0]);
    expect(onOpen).toHaveBeenCalledWith(citation1);
    fireEvent.click(btn2);
    expect(onOpen).toHaveBeenCalledWith(citation2);
  });

  it("blocks raw HTML XSS payloads and dangerous javascript:/data: links while allowing http/https links", () => {
    const content = [
      '原始脚本：<script>window.__xss=1</script> <img src="x" onerror="alert(1)" /> <svg onload="alert(1)"></svg>',
      "",
      "危险链接：[点我1](javascript:alert(1))、[点我2](JaVaScRiPt:alert(2))、[点我3](data:text/html,<script>alert(3)</script>)、[点我4](vbscript:msgbox(4))",
      "",
      "安全链接：[官方文档](https://example.com/docs?q=1)",
    ].join("\n");

    const { container } = render(
      <MarkdownAnswer content={content} citations={[]} onOpen={vi.fn()} />,
    );

    // Zero raw HTML injection
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector("svg")).toBeNull();
    expect(container.textContent).toContain("<script>window.__xss=1</script>");

    // Only the safe https link is rendered as an anchor element
    const links = container.querySelectorAll("a");
    expect(links).toHaveLength(1);
    expect(links[0]).toHaveAttribute("href", "https://example.com/docs?q=1");
    expect(links[0]).toHaveAttribute("target", "_blank");
    expect(links[0]).toHaveAttribute("rel", "noopener noreferrer");
    expect(links[0].textContent).toBe("官方文档");

    // Dangerous link labels remain harmless plain text
    expect(container.textContent).toContain("点我1");
    expect(container.textContent).toContain("点我2");
    expect(container.textContent).toContain("点我3");
    expect(container.textContent).toContain("点我4");

    // Direct sanitizeHref checks
    expect(sanitizeHref("https://example.com/a")).toBe("https://example.com/a");
    expect(sanitizeHref("http://localhost:8080/x")).toBe("http://localhost:8080/x");
    expect(sanitizeHref("javascript:alert(1)")).toBeNull();
    expect(sanitizeHref("  java\tscript:alert(1)")).toBeNull();
    expect(sanitizeHref("data:text/html,<h1>hi</h1>")).toBeNull();
    expect(sanitizeHref("file:///etc/passwd")).toBeNull();
    expect(sanitizeHref("/relative/path")).toBeNull();
  });

  it("renders citation ranges [1-3] and full-width 【1】/【1-2】 citations cleanly", () => {
    const citation3: Citation = {
      ...citation2,
      index: 3,
      chunkId: "chunk-3",
      documentId: "doc-3",
      headingPath: "运维规范",
    };
    const onOpen = vi.fn();
    render(
      <MarkdownAnswer
        content="范围引用 [1-3]，全角单引 【1】，全角多引 【2，3】，未知范围 [9-11]。"
        citations={[citation1, citation2, citation3]}
        onOpen={onOpen}
      />,
    );

    const buttons1 = screen.getAllByRole("button", { name: /^\[1\]$/ });
    const buttons2 = screen.getAllByRole("button", { name: /^\[2\]$/ });
    const buttons3 = screen.getAllByRole("button", { name: /^\[3\]$/ });
    expect(buttons1).toHaveLength(2);
    expect(buttons2).toHaveLength(2);
    expect(buttons3).toHaveLength(2);
    expect(screen.queryByRole("button", { name: /^\[9\]$/ })).toBeNull();

    fireEvent.click(buttons3[0]);
    expect(onOpen).toHaveBeenCalledWith(citation3);
  });

  it("renders long streaming lines with thousands of unmatched delimiters in linear time", () => {
    const pathological = "*a _b ~c `d [e ".repeat(800);
    const start = performance.now();
    const { container } = render(
      <MarkdownAnswer content={pathological} citations={[]} onOpen={vi.fn()} />,
    );
    const elapsedMs = performance.now() - start;
    expect(container.textContent).toContain("*a _b ~c");
    expect(elapsedMs).toBeLessThan(1000);
  });

  it("keeps out-of-range and inverted numeric brackets intact instead of dropping part of the text", () => {
    const onOpen = vi.fn();
    const { container } = render(
      <MarkdownAnswer
        content="数值范围 [1-100]，反向范围 [3-1]，混合无效范围 [1, 1-100]，有效引用 [1]。"
        citations={[citation1, citation2]}
        onOpen={onOpen}
      />,
    );

    expect(container.textContent).toContain("[1-100]");
    expect(container.textContent).toContain("[3-1]");
    expect(container.textContent).toContain("[1, 1-100]");
    const citeButtons = screen.getAllByRole("button", { name: /^\[1\]$/ });
    expect(citeButtons).toHaveLength(1);
    fireEvent.click(citeButtons[0]);
    expect(onOpen).toHaveBeenCalledWith(citation1);
  });

  it("renders pathological unmatched bracket/paren and citation prefixes in linear time without backtracking", () => {
    const cases = [
      "[".repeat(20000) + "](",
      "[a](b".repeat(5000),
      "[".repeat(20000) + "](https://example.com/ok)",
      "[1".repeat(10000) + " 【2".repeat(5000) + " [1]",
    ];

    for (const payload of cases) {
      const start = performance.now();
      const { container, unmount } = render(
        <MarkdownAnswer content={payload} citations={[citation1]} onOpen={vi.fn()} />,
      );
      const elapsedMs = performance.now() - start;
      expect(elapsedMs).toBeLessThan(1000);
      if (payload.includes("https://example.com/ok")) {
        const link = container.querySelector("a.md-link");
        expect(link).toHaveAttribute("href", "https://example.com/ok");
      }
      if (payload.endsWith(" [1]")) {
        expect(screen.getByRole("button", { name: /^\[1\]$/ })).toBeInTheDocument();
      }
      unmount();
    }
  });
});
