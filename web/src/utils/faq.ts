import type { ChunkView } from "../api/types";

export const FAQ_TAG_NAME = "faq";

export type ParsedFaqPair = {
  question: string;
  answer: string;
  similarQuestions: string;
  keywords: string;
  category: string;
  sourcePath: string;
};

export const FAQ_CSV_TEMPLATE =
  "\uFEFF问题,答案,相似问,关键词,分类\r\n" +
  "如何重置交易密码？,登录手机银行，在「安全中心 → 交易密码重置」完成实名核验即可重置。,忘记交易密码怎么办；找回交易密码,交易密码、安全中心,账户安全\r\n" +
  "个人单日转账限额是多少？,个人Ⅰ类户默认单日累计转账限额为 5 万元，如需调额可持本人有效身份证件前往柜面或手机银行申请。,转账上限；一天最多转多少,转账限额、Ⅰ类户,支付结算\r\n";

export const FAQ_MARKDOWN_TEMPLATE =
  "# 常见标准问答（FAQ）\n\n" +
  "## 账户安全\n\n" +
  "Q1: 如何重置交易密码？\n" +
  "相似问：忘记交易密码怎么办；找回交易密码\n" +
  "关键词：交易密码、安全中心\n" +
  "A1: 登录手机银行，在「安全中心 → 交易密码重置」完成实名核验即可重置。\n\n" +
  "## 支付结算\n\n" +
  "Q2: 个人单日转账限额是多少？\n" +
  "相似问：转账上限；一天最多转多少\n" +
  "关键词：转账限额、Ⅰ类户\n" +
  "A2: 个人Ⅰ类户默认单日累计转账限额为 5 万元，如需调额可持本人有效身份证件前往柜面或手机银行申请。\n";

export function isFaqChunk(chunk: Pick<ChunkView, "sourcePath">): boolean {
  return Boolean(chunk.sourcePath && chunk.sourcePath.startsWith("faq:"));
}

export function hasFaqTag(tags?: ReadonlyArray<{ name: string }>): boolean {
  return Boolean(tags?.some((tag) => tag.name.trim().toLowerCase() === FAQ_TAG_NAME));
}

// parseFaqChunkContent extracts structured fields from the canonical B26 FAQ
// chunk text in a single O(n) pass.
export function parseFaqChunkContent(
  content: string,
  headingPath = "",
  sourcePath = "",
): ParsedFaqPair | null {
  if (!content) return null;
  const lines = content.split(/\r?\n/);
  let question = "";
  let similarQuestions = "";
  let keywords = "";
  const answerLines: string[] = [];
  let inAnswer = false;

  for (const raw of lines) {
    if (inAnswer) {
      answerLines.push(raw);
      continue;
    }
    if (raw.startsWith("问题：")) {
      question = raw.slice("问题：".length).trim();
    } else if (raw.startsWith("相似问：")) {
      similarQuestions = raw.slice("相似问：".length).trim();
    } else if (raw.startsWith("关键词：")) {
      keywords = raw.slice("关键词：".length).trim();
    } else if (raw.startsWith("答案：")) {
      inAnswer = true;
      const first = raw.slice("答案：".length).trim();
      if (first) answerLines.push(first);
    }
  }
  const answer = answerLines.join("\n").trim();
  if (!question || !answer) return null;

  let category = "";
  if (headingPath) {
    const parts = headingPath.split(" / ").map((item) => item.trim()).filter(Boolean);
    if (parts.length > 1) {
      category = parts.slice(0, -1).join(" / ");
    }
  }
  return { question, answer, similarQuestions, keywords, category, sourcePath };
}

// collectFaqPairs collapses split long-answer parts (#part1, #part2...) back
// into single Q&A rows in strict O(n) while keeping insertion order.
export function collectFaqPairs(chunks: ReadonlyArray<ChunkView>): ParsedFaqPair[] {
  const byKey = new Map<string, { pair: ParsedFaqPair; answerParts: string[] }>();
  for (const chunk of chunks) {
    if (!chunk.parentId || !isFaqChunk(chunk)) continue;
    const parsed = parseFaqChunkContent(chunk.content, chunk.headingPath, chunk.sourcePath);
    if (!parsed) continue;
    const baseKey = chunk.sourcePath.split("#part")[0] || chunk.chunkId;
    const existing = byKey.get(baseKey);
    if (!existing) {
      byKey.set(baseKey, {
        pair: { ...parsed, sourcePath: baseKey },
        answerParts: [parsed.answer],
      });
    } else {
      existing.answerParts.push(parsed.answer);
    }
  }
  const result: ParsedFaqPair[] = [];
  for (const entry of byKey.values()) {
    result.push({
      ...entry.pair,
      answer: entry.answerParts.join("\n").trim(),
    });
  }
  return result;
}

export function escapeCsvCell(value: string): string {
  // Guard against spreadsheet formula injection when exported CSV is opened in Excel/WPS.
  const safe = /^[=+\-@\t\r]/.test(value) ? `'${value}` : value;
  if (/[",\r\n]/.test(safe)) {
    return `"${safe.replace(/"/g, "\"\"")}"`;
  }
  return safe;
}

export function buildFaqCsv(chunks: ReadonlyArray<ChunkView>): string {
  const pairs = collectFaqPairs(chunks);
  const rows: string[] = ["问题,答案,相似问,关键词,分类"];
  for (const pair of pairs) {
    rows.push([
      escapeCsvCell(pair.question),
      escapeCsvCell(pair.answer),
      escapeCsvCell(pair.similarQuestions),
      escapeCsvCell(pair.keywords),
      escapeCsvCell(pair.category),
    ].join(","));
  }
  return `\uFEFF${rows.join("\r\n")}\r\n`;
}

export function buildFaqMarkdown(chunks: ReadonlyArray<ChunkView>): string {
  const pairs = collectFaqPairs(chunks);
  const blocks: string[] = [];
  pairs.forEach((pair, index) => {
    const lines: string[] = [];
    if (pair.category) lines.push(`## ${pair.category}`);
    lines.push(`Q${index + 1}: ${pair.question}`);
    if (pair.similarQuestions) lines.push(`相似问：${pair.similarQuestions}`);
    if (pair.keywords) lines.push(`关键词：${pair.keywords}`);
    lines.push(`A${index + 1}: ${pair.answer}`);
    blocks.push(lines.join("\n"));
  });
  return `${blocks.join("\n\n")}\n`;
}

export function triggerTextDownload(filename: string, content: string, mimeType: string): void {
  const blob = new Blob([content], { type: mimeType });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
