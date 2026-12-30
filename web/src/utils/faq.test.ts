import { describe, expect, it } from "vitest";
import type { ChunkView } from "../api/types";
import {
  buildFaqCsv,
  buildFaqMarkdown,
  collectFaqPairs,
  hasFaqTag,
  isFaqChunk,
  parseFaqChunkContent,
} from "./faq";

function makeChunk(overrides: Partial<ChunkView>): ChunkView {
  return {
    chunkId: "chk-1",
    documentId: "doc-1",
    documentVersionId: "ver-1",
    knowledgeBaseId: "kb-1",
    parentId: "par-1",
    ordinal: 0,
    content: "",
    contentHash: "h1",
    headingPath: "账户安全 / 如何重置交易密码？",
    pageNumber: 0,
    sourcePath: "faq:pair:1!sheet:FAQ!row:2",
    startOffset: 0,
    endOffset: 0,
    status: "EVIDENCE_READY",
    currentRevision: 1,
    chunkRevision: 1,
    editable: true,
    ...overrides,
  };
}

describe("faq utilities", () => {
  it("detects faq chunks and tags case-insensitively", () => {
    expect(isFaqChunk({ sourcePath: "faq:pair:1" })).toBe(true);
    expect(isFaqChunk({ sourcePath: "sheet:FAQ!A2:B3" })).toBe(false);
    expect(hasFaqTag([{ name: "FAQ" }])).toBe(true);
    expect(hasFaqTag([{ name: "policy" }])).toBe(false);
  });

  it("parses canonical FAQ chunk content and merges multi-part splits", () => {
    const c1 = makeChunk({
      chunkId: "chk-1",
      sourcePath: "faq:pair:1!line:2#part1",
      content: "问题：如何重置密码？\n相似问：忘记密码怎么办\n关键词：密码、重置\n答案：第一段说明。",
    });
    const c2 = makeChunk({
      chunkId: "chk-2",
      ordinal: 1,
      sourcePath: "faq:pair:1!line:2#part2",
      content: "问题：如何重置密码？\n相似问：忘记密码怎么办\n关键词：密码、重置\n答案：第二段说明。",
    });
    const parent = makeChunk({
      chunkId: "par-1",
      parentId: "",
      sourcePath: "faq:pair:1!line:2",
      content: "问题：如何重置密码？\n答案：完整。",
    });

    const parsed = parseFaqChunkContent(c1.content, c1.headingPath, c1.sourcePath);
    expect(parsed?.question).toBe("如何重置密码？");
    expect(parsed?.similarQuestions).toBe("忘记密码怎么办");
    expect(parsed?.keywords).toBe("密码、重置");
    expect(parsed?.category).toBe("账户安全");

    const pairs = collectFaqPairs([parent, c1, c2]);
    expect(pairs).toHaveLength(1);
    expect(pairs[0].answer).toBe("第一段说明。\n第二段说明。");
  });

  it("exports UTF-8 BOM RFC-4180 CSV and Markdown cleanly", () => {
    const chunk = makeChunk({
      content: "问题：含逗号,与\"引号\"的问题？\n相似问：别名A\n关键词：K1\n答案：第一行\n第二行",
    });
    const csv = buildFaqCsv([chunk]);
    expect(csv.startsWith("\uFEFF问题,答案,相似问,关键词,分类\r\n")).toBe(true);
    expect(csv).toContain("\"含逗号,与\"\"引号\"\"的问题？\"");
    expect(csv).toContain("\"第一行\n第二行\"");

    const md = buildFaqMarkdown([chunk]);
    expect(md).toContain("Q1: 含逗号,与\"引号\"的问题？");
    expect(md).toContain("A1: 第一行\n第二行");
  });

  it("neutralizes spreadsheet formula prefixes in exported CSV cells", () => {
    const chunk = makeChunk({
      content: "问题：=HYPERLINK(\"http://evil.example\")\n答案：+100",
    });
    const csv = buildFaqCsv([chunk]);
    expect(csv).toContain("\"'=HYPERLINK(\"\"http://evil.example\"\")\"");
    expect(csv).toContain("'+100");
  });
});
