import { CheckOutlined, CopyOutlined } from "@ant-design/icons";
import { Button } from "antd";
import { Fragment, memo, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { Citation } from "../api/types";
import { copyTextToClipboard } from "../utils/clipboard";

export type MarkdownAnswerProps = {
  content: string;
  citations: Citation[];
  onOpen: (citation: Citation) => void;
};

type TableAlign = "left" | "center" | "right" | undefined;

type MdListItem = {
  text: string;
  children?: MdBlock[];
};

type MdBlock =
  | { type: "heading"; level: 1 | 2 | 3 | 4; text: string }
  | { type: "code"; lang: string; code: string }
  | { type: "table"; headers: string[]; alignments: TableAlign[]; rows: string[][] }
  | { type: "blockquote"; children: MdBlock[] }
  | { type: "list"; ordered: boolean; start: number; items: MdListItem[] }
  | { type: "hr" }
  | { type: "paragraph"; lines: string[] };

type InlineContext = {
  byIndex: Map<number, Citation>;
  fallbackTitle: string;
  onOpen: (citation: Citation) => void;
  insideLink?: boolean;
};

const FENCE_OPEN_RE = /^ {0,3}(`{3,}|~{3,})([^\n]*)$/;
const HEADING_RE = /^ {0,3}(#{1,6})(?:\s+(.*)|$)$/;
const HR_RE = /^ {0,3}(?:(?:\*\s*){3,}|(?:-\s*){3,}|(?:_\s*){3,})$/;
const BLOCKQUOTE_RE = /^ {0,3}>\s?(.*)$/;
const UL_ITEM_RE = /^(\s*)([-*+])\s+(.*)$/;
const OL_ITEM_RE = /^(\s*)(\d{1,9})[.)]\s+(.*)$/;
const TABLE_ALIGN_CELL_RE = /^:?-+:?$/;
const CITATION_ITEM_PATTERN = "\\d{1,3}(?:\\s*[-–—~]\\s*\\d{1,3})?";
const CITATION_LIST_PATTERN = `${CITATION_ITEM_PATTERN}(?:\\s*[,，、]\\s*${CITATION_ITEM_PATTERN})*`;
const CITATION_RE = new RegExp(`\\[(${CITATION_LIST_PATTERN})\\]`, "y");
const FULL_WIDTH_CITATION_RE = new RegExp(`【(${CITATION_LIST_PATTERN})】`, "y");
const CITATION_RANGE_RE = /^(\d{1,3})\s*[-–—~]\s*(\d{1,3})$/;
const MAX_CITATION_RANGE_SPAN = 50;
const WORD_BOUNDARY_BEFORE = /[\s([{"'“‘（【—–-]/;
const WORD_BOUNDARY_AFTER = /[\s)\].,!?;:"'”’）】—–-]/;

function expandCitationSpec(spec: string): number[] {
  const result: number[] = [];
  const seen = new Set<number>();
  for (const rawPart of spec.split(/\s*[,，、]\s*/)) {
    const part = rawPart.trim();
    if (!part) continue;
    const rangeMatch = CITATION_RANGE_RE.exec(part);
    if (rangeMatch) {
      const start = Number(rangeMatch[1]);
      const end = Number(rangeMatch[2]);
      if (end < start || end - start > MAX_CITATION_RANGE_SPAN) {
        return [];
      }
      for (let num = start; num <= end; num += 1) {
        if (!seen.has(num)) {
          seen.add(num);
          result.push(num);
        }
      }
      continue;
    }
    const num = Number(part);
    if (Number.isInteger(num) && !seen.has(num)) {
      seen.add(num);
      result.push(num);
    }
  }
  return result;
}

export function sanitizeHref(raw: string): string | null {
  const cleaned = raw.replace(/[\u0000-\u001f\u007f]/g, "").trim();
  if (!cleaned) return null;
  try {
    const parsed = new URL(cleaned);
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

function isFenceOpen(line: string): { char: string; len: number; lang: string } | null {
  const match = FENCE_OPEN_RE.exec(line);
  if (!match) return null;
  const fence = match[1];
  const info = match[2];
  // CommonMark: backtick fence info strings cannot contain backticks (prevents mistaking inline code for a fence).
  if (fence[0] === "`" && info.includes("`")) return null;
  const lang = info.trim().split(/\s+/)[0] ?? "";
  return { char: fence[0], len: fence.length, lang };
}

function isFenceClose(line: string, char: string, len: number): boolean {
  const trimmed = line.replace(/^ {0,3}/, "").trimEnd();
  if (trimmed.length < len) return false;
  for (let i = 0; i < trimmed.length; i += 1) {
    if (trimmed[i] !== char) return false;
  }
  return true;
}

function splitTableRow(line: string): string[] {
  let trimmed = line.trim();
  if (trimmed.startsWith("|")) trimmed = trimmed.slice(1);
  if (trimmed.endsWith("|") && !trimmed.endsWith("\\|")) trimmed = trimmed.slice(0, -1);

  const cells: string[] = [];
  let current = "";
  for (let i = 0; i < trimmed.length; i += 1) {
    if (trimmed[i] === "\\" && i + 1 < trimmed.length && trimmed[i + 1] === "|") {
      current += "|";
      i += 1;
      continue;
    }
    if (trimmed[i] === "|") {
      cells.push(current.trim());
      current = "";
      continue;
    }
    current += trimmed[i];
  }
  cells.push(current.trim());
  return cells;
}

function parseTableSeparator(line: string): TableAlign[] | null {
  if (!line.includes("|")) return null;
  const cells = splitTableRow(line);
  if (cells.length === 0) return null;
  const alignments: TableAlign[] = [];
  for (const cell of cells) {
    if (!TABLE_ALIGN_CELL_RE.test(cell)) return null;
    const left = cell.startsWith(":");
    const right = cell.endsWith(":");
    if (left && right) alignments.push("center");
    else if (right) alignments.push("right");
    else if (left) alignments.push("left");
    else alignments.push(undefined);
  }
  return alignments;
}

function isTableStart(lines: string[], index: number): { headers: string[]; alignments: TableAlign[] } | null {
  if (index + 1 >= lines.length) return null;
  const headerLine = lines[index];
  const sepLine = lines[index + 1];
  if (!headerLine.includes("|")) return null;
  const alignments = parseTableSeparator(sepLine);
  if (!alignments) return null;
  const headers = splitTableRow(headerLine);
  if (headers.length === 0 || headers.length !== alignments.length) return null;
  return { headers, alignments };
}

function matchListItem(line: string): { indent: number; ordered: boolean; start: number; text: string } | null {
  const ul = UL_ITEM_RE.exec(line);
  if (ul) {
    return { indent: ul[1].length, ordered: false, start: 1, text: ul[3] };
  }
  const ol = OL_ITEM_RE.exec(line);
  if (ol) {
    return { indent: ol[1].length, ordered: true, start: Number(ol[2]) || 1, text: ol[3] };
  }
  return null;
}

function isBlockStart(lines: string[], index: number): boolean {
  const line = lines[index];
  if (line.trim() === "") return true;
  if (isFenceOpen(line)) return true;
  if (HEADING_RE.test(line)) return true;
  if (HR_RE.test(line)) return true;
  if (BLOCKQUOTE_RE.test(line)) return true;
  if (isTableStart(lines, index)) return true;
  if (matchListItem(line)) return true;
  return false;
}

function parseBlocks(markdown: string, depth = 0): MdBlock[] {
  if (depth > 8) {
    return markdown ? [{ type: "paragraph", lines: markdown.split("\n") }] : [];
  }
  const normalized = markdown.replace(/\r\n?/g, "\n");
  const lines = normalized.split("\n");
  const blocks: MdBlock[] = [];
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];

    // Skip blank lines
    if (line.trim() === "") {
      i += 1;
      continue;
    }

    // Fenced code block
    const fence = isFenceOpen(line);
    if (fence) {
      i += 1;
      const codeLines: string[] = [];
      while (i < lines.length && !isFenceClose(lines[i], fence.char, fence.len)) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length && isFenceClose(lines[i], fence.char, fence.len)) {
        i += 1;
      }
      blocks.push({ type: "code", lang: fence.lang, code: codeLines.join("\n") });
      continue;
    }

    // Heading (#..####; #####/###### clamp cleanly to h4)
    const heading = HEADING_RE.exec(line);
    if (heading) {
      const level = Math.min(heading[1].length, 4) as 1 | 2 | 3 | 4;
      let rawText = (heading[2] ?? "").trimEnd();
      let end = rawText.length;
      while (end > 0 && rawText[end - 1] === "#") {
        end -= 1;
      }
      if (end < rawText.length && (end === 0 || /\s/.test(rawText[end - 1]))) {
        rawText = rawText.slice(0, end).trimEnd();
      }
      rawText = rawText.trim();
      blocks.push({ type: "heading", level, text: rawText });
      i += 1;
      continue;
    }

    // GFM Pipe Table
    const tableHead = isTableStart(lines, i);
    if (tableHead) {
      i += 2;
      const rows: string[][] = [];
      while (i < lines.length) {
        const rowLine = lines[i];
        if (rowLine.trim() === "" || !rowLine.includes("|")) break;
        if (!rowLine.trimStart().startsWith("|") && (isFenceOpen(rowLine) || HEADING_RE.test(rowLine) || BLOCKQUOTE_RE.test(rowLine))) {
          break;
        }
        const cells = splitTableRow(rowLine);
        const normalizedRow = Array.from({ length: tableHead.headers.length }, (_, col) => cells[col] ?? "");
        rows.push(normalizedRow);
        i += 1;
      }
      blocks.push({
        type: "table",
        headers: tableHead.headers,
        alignments: tableHead.alignments,
        rows,
      });
      continue;
    }

    // Horizontal rule (check before unordered list so `---` / `* * *` are rules)
    if (HR_RE.test(line)) {
      blocks.push({ type: "hr" });
      i += 1;
      continue;
    }

    // Blockquote
    if (BLOCKQUOTE_RE.test(line)) {
      const quoteLines: string[] = [];
      while (i < lines.length) {
        const qm = BLOCKQUOTE_RE.exec(lines[i]);
        if (!qm) break;
        quoteLines.push(qm[1]);
        i += 1;
      }
      blocks.push({
        type: "blockquote",
        children: parseBlocks(quoteLines.join("\n"), depth + 1),
      });
      continue;
    }

    // Unordered / Ordered list (with nested child blocks)
    const firstItem = matchListItem(line);
    if (firstItem) {
      const baseIndent = firstItem.indent;
      const ordered = firstItem.ordered;
      const start = firstItem.start;
      const items: MdListItem[] = [];

      while (i < lines.length) {
        const itemMatch = matchListItem(lines[i]);
        if (!itemMatch || itemMatch.indent !== baseIndent || itemMatch.ordered !== ordered) {
          break;
        }
        const textLines = [itemMatch.text];
        const nestedLines: string[] = [];
        i += 1;

        while (i < lines.length) {
          const next = lines[i];
          if (next.trim() === "") {
            // Look ahead: stay in list only if the next non-blank line continues this list or nests under it.
            let look = i + 1;
            while (look < lines.length && lines[look].trim() === "") look += 1;
            if (look >= lines.length) break;
            const afterBlank = lines[look];
            const afterIndent = afterBlank.length - afterBlank.trimStart().length;
            const afterItem = matchListItem(afterBlank);
            if (afterIndent > baseIndent) {
              nestedLines.push("");
              i += 1;
              continue;
            }
            if (afterItem && afterItem.indent === baseIndent && afterItem.ordered === ordered) {
              i = look;
            }
            break;
          }

          const nextIndent = next.length - next.trimStart().length;
          const nextItem = matchListItem(next);
          if (nextItem && nextItem.indent === baseIndent) {
            break;
          }
          if (nextIndent > baseIndent) {
            if (nestedLines.length > 0 || nextItem || BLOCKQUOTE_RE.test(next.trimStart()) || isFenceOpen(next.trimStart())) {
              nestedLines.push(next);
            } else {
              textLines.push(next.trim());
            }
            i += 1;
            continue;
          }
          if (isBlockStart(lines, i)) {
            break;
          }
          textLines.push(next.trim());
          i += 1;
        }

        let children: MdBlock[] | undefined;
        if (nestedLines.length > 0) {
          const nonBlankIndents = nestedLines
            .filter((entry) => entry.trim() !== "")
            .map((entry) => entry.length - entry.trimStart().length);
          const dedent = nonBlankIndents.length > 0 ? Math.min(...nonBlankIndents) : 0;
          const dedented = nestedLines.map((entry) => (entry.trim() === "" ? "" : entry.slice(dedent))).join("\n");
          children = parseBlocks(dedented, depth + 1);
        }
        items.push({ text: textLines.join("\n"), children });
      }

      blocks.push({ type: "list", ordered, start, items });
      continue;
    }

    // Paragraph
    const paragraphLines: string[] = [line];
    i += 1;
    while (i < lines.length && !isBlockStart(lines, i)) {
      paragraphLines.push(lines[i]);
      i += 1;
    }
    blocks.push({ type: "paragraph", lines: paragraphLines });
  }

  return blocks;
}

function findMatchingDelimiter(text: string, start: number, delim: string): number {
  const len = delim.length;
  for (let i = start; i <= text.length - len; i += 1) {
    if (text[i] === "\\") {
      i += 1;
      continue;
    }
    if (text[i] === "`") {
      // Skip inline code spans when looking for closing emphasis delimiters.
      let ticks = 1;
      while (i + ticks < text.length && text[i + ticks] === "`") ticks += 1;
      const closeCode = text.indexOf("`".repeat(ticks), i + ticks);
      if (closeCode >= 0) {
        i = closeCode + ticks - 1;
        continue;
      }
    }
    if (text.startsWith(delim, i)) {
      // Don't match `**` when looking for single `*`, or `__` when looking for single `_`.
      if (len === 1 && (text[i + 1] === delim || (i > start && text[i - 1] === delim))) {
        continue;
      }
      if (i > start && !/\s/.test(text[i - 1])) {
        return i;
      }
    }
  }
  return -1;
}

type LinkIndex = {
  closeBracket: Map<number, number>;
  closeParen: Map<number, number>;
};

function buildLinkIndex(text: string): LinkIndex {
  const closeBracket = new Map<number, number>();
  const closeParen = new Map<number, number>();
  const bracketStack: number[] = [];
  const parenStack: number[] = [];
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    if (ch === "\\") {
      i += 1;
      continue;
    }
    if (ch === "[") {
      bracketStack.push(i);
    } else if (ch === "]") {
      const openIdx = bracketStack.pop();
      if (openIdx !== undefined && text[i + 1] === "(") {
        closeBracket.set(openIdx, i);
      }
    } else if (ch === "(") {
      parenStack.push(i);
    } else if (ch === ")") {
      const openIdx = parenStack.pop();
      if (openIdx !== undefined && openIdx > 0 && text[openIdx - 1] === "]") {
        closeParen.set(openIdx, i);
      }
    }
  }
  return { closeBracket, closeParen };
}

function parseMarkdownLink(
  text: string,
  start: number,
  index: LinkIndex,
): { label: string; url: string; end: number } | null {
  if (text[start] !== "[") return null;
  const labelEnd = index.closeBracket.get(start);
  if (labelEnd === undefined || text[labelEnd + 1] !== "(") return null;
  const urlEnd = index.closeParen.get(labelEnd + 1);
  if (urlEnd === undefined) return null;

  const label = text.slice(start + 1, labelEnd);
  let url = text.slice(labelEnd + 2, urlEnd).trim();
  // Strip optional angle brackets <https://...> or title `url "title"`.
  if (url.startsWith("<") && url.endsWith(">")) {
    url = url.slice(1, -1).trim();
  } else {
    const spaceIdx = url.search(/\s/);
    if (spaceIdx > 0) {
      url = url.slice(0, spaceIdx);
    }
  }
  return { label, url, end: urlEnd + 1 };
}

function renderInline(text: string, ctx: InlineContext, depth = 0): ReactNode[] {
  if (depth > 8) return [text];
  const nodes: ReactNode[] = [];
  let plain = "";
  let keyCounter = 0;
  const nextKey = (prefix: string) => `${prefix}-${keyCounter++}`;
  // Per-line caches prevent O(N^2) rescans when streaming text contains many
  // unmatched emphasis delimiters, backticks, or opening brackets/parentheses.
  const unmatchedDelims = new Set<string>();
  const unmatchedCodeTicks = new Set<number>();
  let linkIndex: LinkIndex | null | undefined;

  const getLinkIndex = (): LinkIndex | null => {
    if (linkIndex === undefined) {
      if (!text.includes("](")) {
        linkIndex = null;
      } else {
        const built = buildLinkIndex(text);
        linkIndex = built.closeBracket.size > 0 && built.closeParen.size > 0 ? built : null;
      }
    }
    return linkIndex;
  };

  const findClosing = (start: number, delim: string): number => {
    if (unmatchedDelims.has(delim)) return -1;
    const found = findMatchingDelimiter(text, start, delim);
    if (found < 0) unmatchedDelims.add(delim);
    return found;
  };

  const flushPlain = () => {
    if (plain) {
      nodes.push(plain);
      plain = "";
    }
  };

  const tryRenderCitations = (match: RegExpExecArray | null): number => {
    if (!match) return 0;
    const indices = expandCitationSpec(match[1]);
    const hasAnyKnown = indices.some((num) => ctx.byIndex.has(num));
    if (!hasAnyKnown) return 0;
    flushPlain();
    for (const num of indices) {
      const citation = ctx.byIndex.get(num);
      if (citation) {
        nodes.push(
          <Button
            key={nextKey(`cite-${num}`)}
            size="small"
            className="citation-chip"
            title={citation.headingPath || ctx.fallbackTitle}
            onClick={() => ctx.onOpen(citation)}
          >
            {`[${num}]`}
          </Button>,
        );
      } else {
        nodes.push(`[${num}]`);
      }
    }
    return match[0].length;
  };

  let i = 0;
  while (i < text.length) {
    const ch = text[i];

    // Backslash escape for punctuation
    if (ch === "\\" && i + 1 < text.length && /[\\`*_{}[\]()#+\-.!~|]/.test(text[i + 1])) {
      plain += text[i + 1];
      i += 2;
      continue;
    }

    // Inline code span (`...` or ``...``)
    if (ch === "`") {
      let ticks = 1;
      while (i + ticks < text.length && text[i + ticks] === "`") ticks += 1;
      const delim = "`".repeat(ticks);
      const closeIdx = unmatchedCodeTicks.has(ticks) ? -1 : text.indexOf(delim, i + ticks);
      if (closeIdx > i + ticks) {
        flushPlain();
        const codeContent = text.slice(i + ticks, closeIdx).replace(/^ (.*) $/, "$1");
        nodes.push(
          <code key={nextKey("code")} className="md-inline-code">
            {codeContent}
          </code>,
        );
        i = closeIdx + ticks;
        continue;
      }
      if (closeIdx < 0) unmatchedCodeTicks.add(ticks);
      plain += delim;
      i += ticks;
      continue;
    }

    // Image syntax ![alt](url): never load external/untrusted image URLs in answers; render alt text safely.
    if (ch === "!" && text[i + 1] === "[") {
      const idx = getLinkIndex();
      if (idx) {
        const img = parseMarkdownLink(text, i + 1, idx);
        if (img) {
          flushPlain();
          if (img.label) nodes.push(img.label);
          i = img.end;
          continue;
        }
      }
    }

    // Full-width citation marker 【n】 / 【1, 2】 / 【1-3】
    if (ch === "【" && !ctx.insideLink) {
      FULL_WIDTH_CITATION_RE.lastIndex = i;
      const consumed = tryRenderCitations(FULL_WIDTH_CITATION_RE.exec(text));
      if (consumed > 0) {
        i += consumed;
        continue;
      }
    }

    // Markdown link [label](url) OR citation marker [n] / [1, 2] / [1-3]
    if (ch === "[") {
      const idx = getLinkIndex();
      if (idx) {
        const link = parseMarkdownLink(text, i, idx);
        if (link) {
          flushPlain();
          const safeUrl = sanitizeHref(link.url);
          if (safeUrl && !ctx.insideLink) {
            nodes.push(
              <a
                key={nextKey("link")}
                href={safeUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="md-link"
              >
                {renderInline(link.label || safeUrl, { ...ctx, insideLink: true }, depth + 1)}
              </a>,
            );
          } else {
            // Blocked unsafe scheme (javascript:, data:, vbscript:, etc.) or nested link: render safe text only.
            nodes.push(...renderInline(link.label, ctx, depth + 1));
          }
          i = link.end;
          continue;
        }
      }

      if (!ctx.insideLink) {
        CITATION_RE.lastIndex = i;
        const consumed = tryRenderCitations(CITATION_RE.exec(text));
        if (consumed > 0) {
          i += consumed;
          continue;
        }
      }
    }

    // Bold + Italic (***text***)
    if (text.startsWith("***", i) && i + 3 < text.length && !/\s/.test(text[i + 3])) {
      const closeIdx = findClosing(i + 3, "***");
      if (closeIdx > i + 3) {
        flushPlain();
        nodes.push(
          <strong key={nextKey("bi")}>
            <em>{renderInline(text.slice(i + 3, closeIdx), ctx, depth + 1)}</em>
          </strong>,
        );
        i = closeIdx + 3;
        continue;
      }
    }

    // Bold (**text**)
    if (text.startsWith("**", i) && i + 2 < text.length && !/\s/.test(text[i + 2])) {
      const closeIdx = findClosing(i + 2, "**");
      if (closeIdx > i + 2) {
        flushPlain();
        nodes.push(
          <strong key={nextKey("b")}>
            {renderInline(text.slice(i + 2, closeIdx), ctx, depth + 1)}
          </strong>,
        );
        i = closeIdx + 2;
        continue;
      }
    }

    // Bold (__text__) only on word boundaries so identifiers like foo__bar__baz stay literal
    if (
      text.startsWith("__", i)
      && i + 2 < text.length
      && !/\s/.test(text[i + 2])
      && (i === 0 || WORD_BOUNDARY_BEFORE.test(text[i - 1]))
    ) {
      const closeIdx = findClosing(i + 2, "__");
      if (closeIdx > i + 2 && (closeIdx + 2 >= text.length || WORD_BOUNDARY_AFTER.test(text[closeIdx + 2]))) {
        flushPlain();
        nodes.push(
          <strong key={nextKey("bu")}>
            {renderInline(text.slice(i + 2, closeIdx), ctx, depth + 1)}
          </strong>,
        );
        i = closeIdx + 2;
        continue;
      }
    }

    // Strikethrough (~~text~~)
    if (text.startsWith("~~", i) && i + 2 < text.length && !/\s/.test(text[i + 2])) {
      const closeIdx = findClosing(i + 2, "~~");
      if (closeIdx > i + 2) {
        flushPlain();
        nodes.push(
          <del key={nextKey("del")}>
            {renderInline(text.slice(i + 2, closeIdx), ctx, depth + 1)}
          </del>,
        );
        i = closeIdx + 2;
        continue;
      }
    }

    // Italic (*text*)
    if (ch === "*" && text[i + 1] !== "*" && i + 1 < text.length && !/\s/.test(text[i + 1])) {
      const closeIdx = findClosing(i + 1, "*");
      if (closeIdx > i + 1) {
        flushPlain();
        nodes.push(
          <em key={nextKey("em")}>
            {renderInline(text.slice(i + 1, closeIdx), ctx, depth + 1)}
          </em>,
        );
        i = closeIdx + 1;
        continue;
      }
    }

    // Italic (_text_) only on word boundaries so snake_case_identifiers stay literal
    if (
      ch === "_"
      && text[i + 1] !== "_"
      && i + 1 < text.length
      && !/\s/.test(text[i + 1])
      && (i === 0 || WORD_BOUNDARY_BEFORE.test(text[i - 1]))
    ) {
      const closeIdx = findClosing(i + 1, "_");
      if (closeIdx > i + 1 && (closeIdx + 1 >= text.length || WORD_BOUNDARY_AFTER.test(text[closeIdx + 1]))) {
        flushPlain();
        nodes.push(
          <em key={nextKey("emu")}>
            {renderInline(text.slice(i + 1, closeIdx), ctx, depth + 1)}
          </em>,
        );
        i = closeIdx + 1;
        continue;
      }
    }

    plain += ch;
    i += 1;
  }

  flushPlain();
  return nodes;
}

function renderLinesWithBreaks(lines: string[], ctx: InlineContext): ReactNode[] {
  return lines.map((line, index) => (
    <Fragment key={index}>
      {index > 0 && <br />}
      {renderInline(line, ctx)}
    </Fragment>
  ));
}

const CodeBlock = memo(function CodeBlock({ lang, code }: { lang: string; code: string }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);
  const safeLang = lang.replace(/[^a-zA-Z0-9_+-]/g, "");

  useEffect(() => () => {
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current);
    }
  }, []);

  async function handleCopy() {
    const ok = await copyTextToClipboard(code);
    if (!ok) return;
    setCopied(true);
    if (timerRef.current !== null) window.clearTimeout(timerRef.current);
    timerRef.current = window.setTimeout(() => setCopied(false), 1800);
  }

  return (
    <div className="md-code-block" data-testid="markdown-code-block">
      <div className="md-code-header">
        <span className="md-code-lang">{safeLang || "text"}</span>
        <Button
          size="small"
          type="text"
          className="md-code-copy"
          icon={copied ? <CheckOutlined /> : <CopyOutlined />}
          onClick={() => void handleCopy()}
          aria-label={copied ? t("chat.codeCopied") : t("chat.copyCode")}
        >
          {copied ? t("chat.codeCopied") : t("chat.copyCode")}
        </Button>
      </div>
      <pre className="md-code-pre">
        <code className={safeLang ? `language-${safeLang}` : undefined}>{code}</code>
      </pre>
    </div>
  );
});

function renderBlocks(blocks: MdBlock[], ctx: InlineContext, keyPrefix = "b"): ReactNode[] {
  return blocks.map((block, index) => {
    const key = `${keyPrefix}-${index}`;
    switch (block.type) {
      case "heading": {
        const HeadingTag = `h${block.level}` as "h1" | "h2" | "h3" | "h4";
        return (
          <HeadingTag key={key} className={`md-heading md-h${block.level}`}>
            {renderInline(block.text, ctx)}
          </HeadingTag>
        );
      }
      case "code":
        return <CodeBlock key={key} lang={block.lang} code={block.code} />;
      case "table":
        return (
          <div key={key} className="md-table-wrap">
            <table className="md-table">
              <thead>
                <tr>
                  {block.headers.map((header, colIdx) => (
                    <th key={colIdx} style={block.alignments[colIdx] ? { textAlign: block.alignments[colIdx] } : undefined}>
                      {renderInline(header, ctx)}
                    </th>
                  ))}
                </tr>
              </thead>
              {block.rows.length > 0 && (
                <tbody>
                  {block.rows.map((row, rowIdx) => (
                    <tr key={rowIdx}>
                      {row.map((cell, colIdx) => (
                        <td key={colIdx} style={block.alignments[colIdx] ? { textAlign: block.alignments[colIdx] } : undefined}>
                          {renderInline(cell, ctx)}
                        </td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              )}
            </table>
          </div>
        );
      case "blockquote":
        return (
          <blockquote key={key} className="md-blockquote">
            {renderBlocks(block.children, ctx, `${key}-q`)}
          </blockquote>
        );
      case "list": {
        const ListTag = block.ordered ? "ol" : "ul";
        return (
          <ListTag
            key={key}
            className={block.ordered ? "md-list md-ol" : "md-list md-ul"}
            start={block.ordered && block.start !== 1 ? block.start : undefined}
          >
            {block.items.map((item, itemIdx) => (
              <li key={itemIdx}>
                {renderLinesWithBreaks(item.text.split("\n"), ctx)}
                {item.children && item.children.length > 0 && (
                  <div className="md-list-nested">
                    {renderBlocks(item.children, ctx, `${key}-li-${itemIdx}`)}
                  </div>
                )}
              </li>
            ))}
          </ListTag>
        );
      }
      case "hr":
        return <hr key={key} className="md-hr" />;
      case "paragraph":
        return (
          <p key={key} className="md-paragraph">
            {renderLinesWithBreaks(block.lines, ctx)}
          </p>
        );
    }
  });
}

// Renders assistant answers with safe Markdown (headings, tables, fenced code,
// lists, blockquotes, inline formatting) and clickable [n] / [1, 2] / [1-3] / 【1】 citation chips.
// Strictly uses React elements with zero dangerouslySetInnerHTML / raw HTML injection.
export const MarkdownAnswer = memo(function MarkdownAnswer({ content, citations, onOpen }: MarkdownAnswerProps) {
  const { t } = useTranslation();
  const fallbackTitle = t("chat.citationFallback");
  const byIndex = useMemo(() => {
    const map = new Map<number, Citation>();
    for (const citation of citations) {
      map.set(citation.index, citation);
    }
    return map;
  }, [citations]);

  const blocks = useMemo(() => parseBlocks(content), [content]);
  const rendered = useMemo(() => {
    const ctx: InlineContext = {
      byIndex,
      fallbackTitle,
      onOpen,
    };
    return renderBlocks(blocks, ctx);
  }, [blocks, byIndex, fallbackTitle, onOpen]);

  return (
    <div className="answer md-answer">
      {rendered}
    </div>
  );
});
