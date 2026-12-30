import html.parser
import io
import re

from . import shared as _shared
from .shared import (
    HTML_BLOCK_TAGS,
    HTML_HEADING_TAGS,
    HTML_SKIP_TAGS,
    MAX_HTML_BYTES,
    META_CHARSET,
    _STATS,
    _collapse,
    _decode_data_uri_image,
    _emit_media_ocr,
    _new_ocr_budget,
    _prepare_vision_image,
    _source_bytes,
    _stats_add_skipped,
    block,
)

MD_IMAGE_RE = re.compile(r"!\[([^\]]*)\]\(([^)\s]+(?:\s+\"[^\"]*\")?)\)")
HTML_IMG_RE = re.compile(r"<img\b[^>]*?>", re.IGNORECASE)
HTML_ATTR_SRC_RE = re.compile(r"""src\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))""", re.IGNORECASE)
HTML_ATTR_ALT_RE = re.compile(r"""alt\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))""", re.IGNORECASE)
FENCE_OPEN_RE = re.compile(r"^\s*(`{3,}|~{3,})(.*)$")


def _extract_attr(pattern, raw_tag):
    match = pattern.search(raw_tag)
    if not match:
        return ""
    return (match.group(1) or match.group(2) or match.group(3) or "").strip()


def _process_markdown_images(line, heading_path, ocr_sink, ocr_budget, image_counter):
    skipped = 0

    def handle_ref(alt, src):
        nonlocal skipped
        src_clean = src.strip()
        if src_clean.startswith("data:image/"):
            image_counter[0] += 1
            raw = _decode_data_uri_image(src_clean)
            if raw is None:
                skipped += 1
            else:
                _emit_media_ocr(
                    ocr_sink, ocr_budget, 0, raw,
                    reason="embedded_image", vision_mode="describe",
                    source_path=f"md:image:{image_counter[0]}", heading_path=heading_path,
                )
        elif src_clean:
            skipped += 1
        alt_clean = _collapse(alt)
        return f"[图片: {alt_clean}]" if alt_clean else ""

    def replace_md(match):
        alt = match.group(1)
        target = match.group(2).split()[0]
        return handle_ref(alt, target)

    def replace_html(match):
        tag = match.group(0)
        src = _extract_attr(HTML_ATTR_SRC_RE, tag)
        alt = _extract_attr(HTML_ATTR_ALT_RE, tag)
        return handle_ref(alt, src)

    cleaned = MD_IMAGE_RE.sub(replace_md, line)
    cleaned = HTML_IMG_RE.sub(replace_html, cleaned)
    return cleaned, skipped


def _max_total_blocks():
    return max(1, int(getattr(_shared, "MAX_TOTAL_BLOCKS", 20000)))


def _max_block_chars():
    return max(1, int(getattr(_shared, "MAX_BLOCK_CHARS", 8000)))


def _decode_text(content):
    if content.startswith((b"\xff\xfe", b"\xfe\xff")):
        try:
            return content.decode("utf-16")
        except UnicodeDecodeError:
            pass
    for encoding in ("utf-8-sig", "gb18030"):
        try:
            return content.decode(encoding)
        except UnicodeDecodeError:
            continue
    return content.decode("utf-8", errors="replace")


def _iter_lines(text):
    # Stream lines lazily via StringIO to avoid materializing millions of str
    # objects on newline-flood files before MAX_TOTAL_BLOCKS breaks the loop.
    stream = io.StringIO(text, newline="")
    while True:
        line = stream.readline()
        if not line:
            break
        yield line


def _is_closing_fence(line, fence_char, fence_len):
    stripped = line.strip()
    return len(stripped) >= fence_len and set(stripped) == {fence_char}


def parse_markdown(source, ocr_sink=None):
    content = _source_bytes(source)
    blocks, heading, offset = [], [], 0
    ocr_budget = _new_ocr_budget()
    image_counter = [0]
    external_skipped = 0
    in_fence = False
    fence_char = ""
    fence_len = 0
    fence_lines = []
    fence_chars = 0
    fence_truncated = False
    fence_start_index = 0
    fence_start_offset = 0
    fence_heading_path = ""
    truncated = False
    max_blocks = _max_total_blocks()
    max_chars = _max_block_chars()

    def flush_fence(end_offset):
        nonlocal in_fence, fence_char, fence_len, fence_lines, fence_chars, fence_truncated, truncated
        if not in_fence:
            return True
        in_fence = False
        code_text = "\n".join(fence_lines)
        was_cut = fence_truncated
        fence_char = ""
        fence_len = 0
        fence_lines = []
        fence_chars = 0
        fence_truncated = False
        if len(blocks) >= max_blocks:
            truncated = True
            return False
        if len(code_text) > max_chars:
            code_text = code_text[:max_chars]
            was_cut = True
        if was_cut:
            truncated = True
        blocks.append(block(
            f"block-{fence_start_index}", "code", code_text, fence_heading_path, 0,
            f"line:{fence_start_index + 1}", fence_start_offset, end_offset,
        ))
        return True

    for index, raw in enumerate(_iter_lines(_decode_text(content))):
        line = raw.rstrip("\r\n")
        if in_fence:
            if _is_closing_fence(line, fence_char, fence_len):
                closing = line.strip()
                if not fence_truncated:
                    fence_lines.append(closing)
                if not flush_fence(offset + len(line)):
                    break
                offset += len(raw)
                continue
            if not fence_truncated:
                if fence_chars + len(line) + 1 <= max_chars:
                    fence_lines.append(line)
                    fence_chars += len(line) + 1
                else:
                    remaining = max(0, max_chars - fence_chars)
                    if remaining > 0:
                        fence_lines.append(line[:remaining])
                        fence_chars += remaining
                    fence_truncated = True
            offset += len(raw)
            continue

        fence_match = FENCE_OPEN_RE.match(line)
        if fence_match:
            marker = fence_match.group(1)
            info = fence_match.group(2)
            # Per CommonMark, backtick fence info strings cannot contain backticks.
            if not (marker[0] == "`" and "`" in info):
                in_fence = True
                fence_char = marker[0]
                fence_len = len(marker)
                opening = line.strip()
                fence_lines = [opening[:max_chars]]
                fence_chars = len(fence_lines[0])
                fence_truncated = len(opening) > max_chars
                fence_start_index = index
                fence_start_offset = offset
                fence_heading_path = " / ".join(heading)
                offset += len(raw)
                continue

        heading_path = " / ".join(heading)
        match = re.match(r"^(#{1,6})\s+(.+?)\s*$", line)
        if match:
            if len(blocks) >= max_blocks:
                truncated = True
                break
            level = len(match.group(1))
            title_text = match.group(2)
            if len(title_text) > max_chars:
                title_text = title_text[:max_chars]
                truncated = True
            heading = heading[: level - 1] + [title_text]
            blocks.append(block(f"block-{index}", "heading", title_text, " / ".join(heading), 0, f"line:{index + 1}", offset, offset + len(line)))
            offset += len(raw)
            continue
        line, img_skipped = _process_markdown_images(line, heading_path, ocr_sink, ocr_budget, image_counter)
        external_skipped += img_skipped
        stripped = line.strip()
        if stripped:
            if len(blocks) >= max_blocks:
                truncated = True
                break
            if len(stripped) > max_chars:
                stripped = stripped[:max_chars]
                truncated = True
            blocks.append(block(f"block-{index}", "paragraph", stripped, heading_path, 0, f"line:{index + 1}", offset, offset + len(line)))
        offset += len(raw)
    if in_fence:
        flush_fence(offset)
    if truncated:
        _STATS.truncated = True
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    _stats_add_skipped(images=external_skipped + ocr_budget["skipped_images"])
    return blocks, heading[0] if heading else ""


def parse_text(source):
    content = _source_bytes(source)
    blocks, offset = [], 0
    truncated = False
    max_blocks = _max_total_blocks()
    max_chars = _max_block_chars()
    for index, raw in enumerate(_iter_lines(_decode_text(content))):
        line = raw.rstrip("\r\n")
        stripped = line.strip()
        if stripped:
            if len(blocks) >= max_blocks:
                truncated = True
                break
            if len(stripped) > max_chars:
                stripped = stripped[:max_chars]
                truncated = True
            blocks.append(block(f"block-{index}", "paragraph", stripped, "", 0, f"line:{index + 1}", offset, offset + len(line)))
        offset += len(raw)
    if truncated:
        _STATS.truncated = True
    return blocks, ""


def parse_image(source, ocr_sink=None):
    payload = _source_bytes(source)
    if ocr_sink is None:
        _prepare_vision_image(payload)
        raise ValueError("ocr_requires_streaming")
    prepared, mime_type, width, height = _prepare_vision_image(payload)
    ocr_sink({
        "page_number": 1, "mime_type": mime_type, "content": prepared,
        "width": width, "height": height, "reason": "image_document",
        "vision_mode": "describe", "source_path": "", "heading_path": "",
    })
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + 1
    return [], ""


def render_image_page(source, target_page):
    if target_page != 1:
        raise ValueError("page_out_of_range")
    pages = []
    parse_image(source, ocr_sink=pages.append)
    return 1, pages


def _decode_html(content):
    if len(content) > MAX_HTML_BYTES:
        raise ValueError("document_too_complex")
    try:
        return content.decode("utf-8-sig")
    except UnicodeDecodeError:
        pass
    match = META_CHARSET.search(content[:4096])
    if match:
        try:
            return content.decode(match.group(1).decode("ascii", "ignore"), errors="replace")
        except (LookupError, UnicodeDecodeError):
            pass
    return content.decode("utf-8", errors="replace")


class _HtmlExtractor(html.parser.HTMLParser):
    def __init__(self, ocr_sink=None):
        super().__init__(convert_charrefs=True)
        self.blocks = []
        self.title = ""
        self._title_parts = []
        self._in_title = False
        self._head_depth = 0
        self._skip_tag = ""
        self._skip_depth = 0
        self._pre_depth = 0
        self._heading_stack = []
        self._heading_level = 0
        self._heading_parts = []
        self._heading_line = 0
        self._buffer = []
        self._buffer_line = 0
        self._row_cells = None
        self._cell_parts = None
        self._truncated = False
        self._ocr_sink = ocr_sink
        self._ocr_budget = _new_ocr_budget()
        self._image_index = 0
        self.skipped_images = 0

    def _emit(self, kind, text, heading_path, line, pre=False):
        if self._truncated:
            return
        text = text.strip() if pre else _collapse(text)
        if not text:
            return
        if len(self.blocks) >= _max_total_blocks():
            self._truncated = True
            return
        max_chars = _max_block_chars()
        if len(text) > max_chars:
            text = text[:max_chars]
            self._truncated = True
        self.blocks.append(block(f"html-{len(self.blocks)}", kind, text, heading_path, 0, f"line:{max(line, 1)}"))

    def _append(self, data):
        if not data:
            return
        if self._in_title:
            self._title_parts.append(data)
            return
        if self._skip_tag or self._head_depth:
            return
        if self._heading_level:
            self._heading_parts.append(data)
            return
        if self._cell_parts is not None:
            self._cell_parts.append(data)
            return
        if not self._buffer:
            self._buffer_line = self.getpos()[0]
        self._buffer.append(data)

    def _flush(self):
        if self._heading_level or self._cell_parts is not None or not self._buffer:
            return
        text = "".join(self._buffer)
        line = self._buffer_line
        self._buffer = []
        self._buffer_line = 0
        self._emit("paragraph", text, " / ".join(self._heading_stack), line, pre=self._pre_depth > 0)

    def handle_starttag(self, tag, attrs):
        tag = tag.lower()
        if tag == "title":
            self._in_title = True
            return
        if self._in_title:
            return
        if self._skip_tag:
            if tag == self._skip_tag:
                self._skip_depth += 1
            return
        if tag == "head":
            self._head_depth += 1
            return
        if self._head_depth:
            return
        if tag in HTML_SKIP_TAGS:
            self._flush()
            self._skip_tag = tag
            self._skip_depth = 1
            return
        if tag in HTML_HEADING_TAGS:
            self._flush()
            self._heading_level = HTML_HEADING_TAGS[tag]
            self._heading_parts = []
            self._heading_line = self.getpos()[0]
            return
        if tag == "pre":
            self._flush()
            self._pre_depth += 1
            return
        if tag == "br":
            self._append("\n" if self._pre_depth else " ")
            return
        if tag == "tr":
            self._flush()
            self._row_cells = []
            self._cell_parts = None
            return
        if tag in ("td", "th"):
            if self._row_cells is None:
                self._row_cells = []
            self._cell_parts = []
            return
        if tag == "img":
            self._handle_img_tag(attrs)
            return
        if tag in HTML_BLOCK_TAGS:
            self._flush()

    def handle_endtag(self, tag):
        tag = tag.lower()
        if tag == "title":
            if self._in_title:
                self._in_title = False
                title = _collapse("".join(self._title_parts))
                if title and not self.title:
                    self.title = title
            return
        if self._in_title:
            return
        if self._skip_tag:
            if tag == self._skip_tag:
                self._skip_depth -= 1
                if self._skip_depth <= 0:
                    self._skip_tag = ""
                    self._skip_depth = 0
            return
        if tag == "head":
            if self._head_depth:
                self._head_depth -= 1
            return
        if self._head_depth:
            return
        if tag in HTML_HEADING_TAGS and self._heading_level == HTML_HEADING_TAGS[tag]:
            text = _collapse("".join(self._heading_parts))
            self._heading_parts = []
            level = self._heading_level
            self._heading_level = 0
            if text:
                self._heading_stack = self._heading_stack[: level - 1] + [text]
                self._emit("heading", text, " / ".join(self._heading_stack), self._heading_line)
            return
        if tag == "pre":
            if self._pre_depth:
                self._flush()
                self._pre_depth -= 1
            return
        if tag in ("td", "th"):
            if self._cell_parts is not None:
                if self._row_cells is None:
                    self._row_cells = []
                self._row_cells.append(_collapse("".join(self._cell_parts)))
                self._cell_parts = None
            return
        if tag == "tr":
            if self._row_cells is not None:
                cells = self._row_cells
                self._row_cells = None
                self._emit("paragraph", " | ".join(cell for cell in cells if cell), " / ".join(self._heading_stack), self.getpos()[0])
            self._flush()
            return
        if tag in HTML_BLOCK_TAGS:
            self._flush()

    def _handle_img_tag(self, attrs):
        attr_map = {k.lower(): (v or "").strip() for k, v in attrs}
        src = attr_map.get("src", "")
        alt = _collapse(attr_map.get("alt", ""))
        if src.startswith("data:image/"):
            self._image_index += 1
            raw = _decode_data_uri_image(src)
            if raw is None:
                self.skipped_images += 1
            else:
                _emit_media_ocr(
                    self._ocr_sink, self._ocr_budget, 0, raw,
                    reason="embedded_image", vision_mode="describe",
                    source_path=f"html:image:{self._image_index}",
                    heading_path=" / ".join(self._heading_stack),
                )
        elif src:
            self.skipped_images += 1
        if alt:
            self._append(f"[图片: {alt}]")

    def handle_data(self, data):
        self._append(data)

    def finish(self):
        if self._heading_level:
            text = _collapse("".join(self._heading_parts))
            self._heading_parts = []
            level = self._heading_level
            self._heading_level = 0
            if text:
                self._heading_stack = self._heading_stack[: level - 1] + [text]
                self._emit("heading", text, " / ".join(self._heading_stack), self._heading_line)
        if self._cell_parts is not None:
            if self._row_cells is None:
                self._row_cells = []
            self._row_cells.append(_collapse("".join(self._cell_parts)))
            self._cell_parts = None
        if self._row_cells is not None:
            cells = self._row_cells
            self._row_cells = None
            self._emit("paragraph", " | ".join(cell for cell in cells if cell), " / ".join(self._heading_stack), max(self._buffer_line, 1))
        self._flush()


def parse_html(source, filename, ocr_sink=None):
    content = _source_bytes(source)
    extractor = _HtmlExtractor(ocr_sink=ocr_sink)
    extractor.feed(_decode_html(content))
    extractor.close()
    extractor.finish()
    if extractor._truncated:
        _STATS.truncated = True
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + extractor._ocr_budget["rendered"]
    _stats_add_skipped(images=extractor.skipped_images + extractor._ocr_budget["skipped_images"])
    return extractor.blocks, extractor.title
