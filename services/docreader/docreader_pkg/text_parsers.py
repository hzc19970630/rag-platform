import html.parser
import io
import re

from pypdf import PdfReader

from .shared import (
    HTML_BLOCK_TAGS,
    HTML_HEADING_TAGS,
    HTML_SKIP_TAGS,
    IMAGE_JPEG_MIME,
    IMAGE_PNG_MIME,
    MAX_BLOCK_CHARS,
    MAX_HTML_BYTES,
    MAX_TOTAL_BLOCKS,
    META_CHARSET,
    OCR_JPEG_QUALITIES,
    OCR_MAX_PAGES,
    OCR_PAGE_MAX_BYTES,
    OCR_RENDER_DPI,
    OCR_RENDER_MAX_EDGE,
    RENDER_AVAILABLE,
    _STATS,
    _collapse,
    _image_mime,
    _image_size,
    _source_bytes,
    block,
    pypdfium2,
)

def parse_markdown(source):
    content = _source_bytes(source)
    blocks, heading, offset = [], [], 0
    for index, raw in enumerate(content.decode("utf-8-sig").splitlines(keepends=True)):
        line = raw.rstrip("\r\n")
        match = re.match(r"^(#{1,6})\s+(.+?)\s*$", line)
        if match:
            level = len(match.group(1))
            heading = heading[: level - 1] + [match.group(2)]
            blocks.append(block(f"block-{index}", "heading", match.group(2), " / ".join(heading), 0, f"line:{index + 1}", offset, offset + len(line)))
        elif line.strip():
            blocks.append(block(f"block-{index}", "paragraph", line.strip(), " / ".join(heading), 0, f"line:{index + 1}", offset, offset + len(line)))
        offset += len(raw)
    return blocks, heading[0] if heading else ""


def parse_text(source):
    content = _source_bytes(source)
    blocks, offset = [], 0
    for index, raw in enumerate(content.decode("utf-8-sig").splitlines(keepends=True)):
        line = raw.rstrip("\r\n")
        if line.strip():
            blocks.append(block(f"block-{index}", "paragraph", line.strip(), "", 0, f"line:{index + 1}", offset, offset + len(line)))
        offset += len(raw)
    return blocks, ""


def _render_ocr_page(document, page_index):
    page = document.get_page(page_index)
    bitmap = None
    try:
        width_points, height_points = page.get_size()
        scale = OCR_RENDER_DPI / 72.0
        longest = max(width_points, height_points) * scale
        if longest > OCR_RENDER_MAX_EDGE:
            scale *= OCR_RENDER_MAX_EDGE / longest
        bitmap = page.render(scale=scale)
        image = bitmap.to_pil().convert("RGB")
        width, height = image.size
        for quality in OCR_JPEG_QUALITIES:
            buffer = io.BytesIO()
            image.save(buffer, format="JPEG", quality=quality, optimize=True)
            payload = buffer.getvalue()
            if len(payload) <= OCR_PAGE_MAX_BYTES:
                return payload, width, height
        raise ValueError("page_too_large")
    finally:
        if bitmap is not None:
            bitmap.close()
        page.close()


def parse_pdf(source, ocr_sink=None):
    payload = _source_bytes(source)
    reader = PdfReader(io.BytesIO(payload))
    blocks = []
    rendered = 0
    skipped = []
    document = pypdfium2.PdfDocument(payload) if RENDER_AVAILABLE else None
    try:
        for page_index, page in enumerate(reader.pages):
            text = (page.extract_text() or "").strip()
            if text:
                blocks.append(block(f"page-{page_index + 1}", "paragraph", text, "", page_index + 1, f"page:{page_index + 1}"))
                continue
            page_number = page_index + 1
            if ocr_sink is None:
                # Unary clients and callers that did not ask for OCR have
                # nowhere to receive page bytes.
                skipped.append({"page_number": page_number, "reason": "ocr_not_requested"})
                continue
            if rendered >= OCR_MAX_PAGES:
                skipped.append({"page_number": page_number, "reason": "ocr_budget_exhausted"})
                continue
            try:
                jpeg, width, height = _render_ocr_page(document, page_index)
            except ValueError:
                skipped.append({"page_number": page_number, "reason": "page_too_large"})
                continue
            except Exception:  # noqa: BLE001 - one broken page must not fail the document
                skipped.append({"page_number": page_number, "reason": "render_failed"})
                continue
            ocr_sink({
                "page_number": page_number, "mime_type": "image/jpeg", "content": jpeg,
                "width": width, "height": height, "reason": "scanned_pdf",
            })
            rendered += 1
    finally:
        if document is not None:
            document.close()
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + rendered
    _STATS.skipped_ocr_pages = getattr(_STATS, "skipped_ocr_pages", []) + skipped
    if not blocks and rendered == 0:
        raise ValueError("unsupported_scanned_pdf")
    return blocks, ""


def parse_image(source, ocr_sink=None):
    payload = _source_bytes(source)
    mime_type = _image_mime(payload)
    if ocr_sink is None:
        raise ValueError("ocr_requires_streaming")
    if OCR_MAX_PAGES <= 0:
        raise ValueError("ocr_budget_exhausted")
    if len(payload) > OCR_PAGE_MAX_BYTES:
        raise ValueError("page_too_large")
    width, height = _image_size(payload, mime_type)
    ocr_sink({
        "page_number": 1, "mime_type": mime_type, "content": payload,
        "width": width, "height": height, "reason": "image_document",
    })
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + 1
    return [], ""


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
    def __init__(self):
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

    def _emit(self, kind, text, heading_path, line, pre=False):
        if self._truncated:
            return
        text = text.strip() if pre else _collapse(text)
        if not text:
            return
        if len(self.blocks) >= MAX_TOTAL_BLOCKS:
            self._truncated = True
            return
        self.blocks.append(block(f"html-{len(self.blocks)}", kind, text[:MAX_BLOCK_CHARS], heading_path, 0, f"line:{max(line, 1)}"))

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


def parse_html(source, filename):
    content = _source_bytes(source)
    extractor = _HtmlExtractor()
    extractor.feed(_decode_html(content))
    extractor.close()
    extractor.finish()
    return extractor.blocks, extractor.title
