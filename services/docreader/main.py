import copy
import csv
import hashlib
import html.parser
import http.server
import io
import json
import os
import posixpath
import queue
import re
import sys
import tempfile
import threading
import time
import zipfile
from concurrent import futures
from datetime import date, timedelta
from xml.etree import ElementTree

import grpc
from pypdf import PdfReader

try:
    # OCR rendering is optional at import time so host-side fixture tests run
    # without native wheels; the docreader image installs both packages.
    import pypdfium2  # type: ignore
    from PIL import Image  # type: ignore

    RENDER_AVAILABLE = True
except Exception:  # noqa: BLE001 - degrade to text-only parsing
    pypdfium2 = None
    Image = None
    RENDER_AVAILABLE = False

sys.path.insert(0, "/app/generated")
import docreader_pb2  # type: ignore
import docreader_pb2_grpc  # type: ignore

def _env_int(name, default):
    try:
        return int(os.getenv(name, str(default)))
    except ValueError:
        return default


PARSER_VERSION = os.getenv("PARSER_VERSION", "docreader-b7a2-v1")
SCHEMA_VERSION = "NormalizedDocumentV1"

WORD_MIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
SHEET_MIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
SLIDE_MIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

NS_W = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
NS_SML = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
NS_PML = "http://schemas.openxmlformats.org/presentationml/2006/main"
NS_DML = "http://schemas.openxmlformats.org/drawingml/2006/main"
NS_C = "http://schemas.openxmlformats.org/drawingml/2006/chart"
NS_XDR = "http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing"
NS_DGM = "http://schemas.openxmlformats.org/drawingml/2006/diagram"
NS_OFFICE_REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
NS_PKG_REL = "http://schemas.openxmlformats.org/package/2006/relationships"

MIB = 1024 * 1024
MAX_FILE_BYTES = _env_int("DOCREADER_MAX_FILE_MB", 150) * MIB
MAX_ARCHIVE_ENTRIES = _env_int("DOCREADER_MAX_ARCHIVE_ENTRIES", 2048)
MAX_PART_BYTES = _env_int("DOCREADER_MAX_PART_BYTES", 64 * MIB)
MAX_ARCHIVE_BYTES = _env_int("DOCREADER_MAX_ARCHIVE_BYTES", 2048 * MIB)
MAX_READ_BYTES = _env_int("DOCREADER_MAX_READ_BYTES", 2048 * MIB)
MAX_COMPRESSION_RATIO = _env_int("DOCREADER_MAX_COMPRESSION_RATIO", 1000)
MAX_XML_DEPTH = 64
MAX_TOTAL_BLOCKS = _env_int("DOCREADER_MAX_TABLE_BLOCKS", 20000)
MAX_SHEET_BLOCKS = _env_int("DOCREADER_MAX_SHEET_BLOCKS", 2000)
MAX_BLOCK_CHARS = 8000
MAX_XLSX_SHEETS = _env_int("DOCREADER_MAX_TABLE_SHEETS", 256)
MAX_XLSX_ROWS = _env_int("DOCREADER_MAX_TABLE_ROWS_PER_SHEET", 50000)
MAX_TABLE_ROWS = _env_int("DOCREADER_MAX_TABLE_ROWS", 2000000)
TABLE_ROW_BATCH_ROWS = max(1, _env_int("DOCREADER_TABLE_ROW_BATCH_ROWS", 5000))
TABLE_ROW_BATCH_CHARS = 4 * MIB
MAX_TABLE_WINDOW_ROWS = max(10, min(_env_int("DOCREADER_TABLE_WINDOW_ROWS", 50), 50))
TABLE_SAMPLE_ROWS = max(1, min(_env_int("DOCREADER_TABLE_SAMPLE_ROWS", 50), 50))
STORAGE_FULL_MAX_ROWS = _env_int("DOCREADER_TABLE_STORAGE_FULL_MAX_ROWS", 200000)
STORAGE_METADATA_MIN_ROWS = _env_int("DOCREADER_TABLE_STORAGE_METADATA_MIN_ROWS", 5000000)
MAX_XLSX_COLUMNS = 128
MAX_CELL_CHARS = 4096
MAX_PPTX_SLIDES = 500
MAX_SLIDE_SHAPES = 200
MAX_SHAPE_PARAGRAPHS = 200
MAX_HTML_BYTES = 16 * MIB

def _spool_writable(path):
    if not os.path.isdir(path):
        return False
    try:
        fd, probe = tempfile.mkstemp(prefix="spool-probe-", dir=path)
        os.close(fd)
        os.unlink(probe)
        return True
    except OSError:
        return False


def _select_spool_dir():
    candidates = []
    configured = os.getenv("DOCREADER_SPOOL_DIR", "/spool")
    if configured:
        candidates.append(configured)
    candidates.append(tempfile.gettempdir())
    for candidate in candidates:
        if _spool_writable(candidate):
            return candidate, True
    return tempfile.gettempdir(), False


SPOOL_DIR, SPOOL_READY = _select_spool_dir()
SPOOL_MAX_BYTES = _env_int("DOCREADER_SPOOL_MB", 384) * MIB
SPOOL_CONCURRENCY = _env_int("DOCREADER_SPOOL_CONCURRENCY", 2)
SPOOL_SEMAPHORE = threading.BoundedSemaphore(SPOOL_CONCURRENCY)
SPOOL_WAIT_SECONDS = _env_int("DOCREADER_SPOOL_WAIT_SECONDS", 60)
DOCREADER_BLOCK_BATCH = _env_int("DOCREADER_BLOCK_BATCH", 200)
# B7a: pages without a text layer are rendered to JPEG for the worker's vision
# model. Budgets are enforced per document so a 200-page scan cannot pin the
# parser; the unrendered pages are reported with a reason, never dropped.
OCR_MAX_PAGES = _env_int("OCR_MAX_PAGES", 10)
OCR_RENDER_DPI = _env_int("OCR_RENDER_DPI", 170)
OCR_PAGE_MAX_BYTES = _env_int("OCR_PAGE_MAX_BYTES", 1536 * 1024)
OCR_RENDER_MAX_EDGE = _env_int("OCR_RENDER_MAX_EDGE", 1600)
OCR_JPEG_QUALITIES = (80, 65, 50)
# B7a-2 chart textization bounds: one line per series, bounded points.
CHART_MAX_SERIES = _env_int("CHART_MAX_SERIES", 4)
CHART_MAX_POINTS = _env_int("CHART_MAX_POINTS", 12)
IMAGE_PNG_MIME = "image/png"
IMAGE_JPEG_MIME = "image/jpeg"
_SPOOL_LOCK = threading.Lock()
_SPOOL_USED = 0
_STATS = threading.local()


def _spool_capacity_bytes():
    try:
        info = os.statvfs(SPOOL_DIR)
        return info.f_blocks * info.f_frsize
    except OSError:
        return SPOOL_MAX_BYTES


def _validate_spool_budget():
    required = MAX_FILE_BYTES * SPOOL_CONCURRENCY
    capacity = min(SPOOL_MAX_BYTES, _spool_capacity_bytes())
    if capacity < required:
        raise SystemExit(
            "docreader spool budget too small: %d MiB available, %d MiB required "
            "(DOCREADER_MAX_FILE_MB=%d x DOCREADER_SPOOL_CONCURRENCY=%d); "
            "raise DOCREADER_SPOOL_MB or lower DOCREADER_MAX_FILE_MB"
            % (capacity // MIB, required // MIB, MAX_FILE_BYTES // MIB, SPOOL_CONCURRENCY)
        )


def _stats_reset():
    _STATS.truncated = False
    _STATS.total_rows = 0
    _STATS.indexed_rows = 0
    _STATS.total_sheets = 0
    _STATS.indexed_sheets = 0
    _STATS.sheets = []
    _STATS.storage_mode = "full"
    _STATS.skipped_images = 0
    _STATS.skipped_charts = 0
    _STATS.skipped_notes = 0
    _STATS.ocr_pages = 0
    _STATS.skipped_ocr_pages = []


def _stats_add_skipped(images=0, charts=0, notes=0):
    _STATS.skipped_images = getattr(_STATS, "skipped_images", 0) + max(0, int(images))
    _STATS.skipped_charts = getattr(_STATS, "skipped_charts", 0) + max(0, int(charts))
    _STATS.skipped_notes = getattr(_STATS, "skipped_notes", 0) + max(0, int(notes))


def _stats_add(total_rows=0, indexed_rows=0, total_sheets=0, indexed_sheets=0, truncated=False):
    _STATS.total_rows = getattr(_STATS, "total_rows", 0) + total_rows
    _STATS.indexed_rows = getattr(_STATS, "indexed_rows", 0) + indexed_rows
    _STATS.total_sheets = getattr(_STATS, "total_sheets", 0) + total_sheets
    _STATS.indexed_sheets = getattr(_STATS, "indexed_sheets", 0) + indexed_sheets
    _STATS.truncated = getattr(_STATS, "truncated", False) or truncated


def _ensure_sheet_stats():
    if not hasattr(_STATS, "sheets"):
        _stats_reset()


def _stats_add_sheet(sheet):
    _ensure_sheet_stats()
    _STATS.sheets.append(sheet)
    _STATS.total_rows = getattr(_STATS, "total_rows", 0) + int(sheet.total_rows)
    _STATS.indexed_rows = getattr(_STATS, "indexed_rows", 0) + int(sheet.parsed_rows)
    _STATS.total_sheets = getattr(_STATS, "total_sheets", 0) + 1
    if sheet.parse_status in ("parsed", "truncated", "sampled", "metadata"):
        _STATS.indexed_sheets = getattr(_STATS, "indexed_sheets", 0) + 1
    _STATS.truncated = getattr(_STATS, "truncated", False) or bool(sheet.truncated)
    _STATS.storage_mode = _merge_storage_mode(getattr(_STATS, "storage_mode", "full"), _sheet_storage_mode(sheet))


def _stats_snapshot():
    return {
        "truncated": getattr(_STATS, "truncated", False),
        "total_rows": getattr(_STATS, "total_rows", 0),
        "indexed_rows": getattr(_STATS, "indexed_rows", 0),
        "total_sheets": getattr(_STATS, "total_sheets", 0),
        "indexed_sheets": getattr(_STATS, "indexed_sheets", 0),
        "sheets": list(getattr(_STATS, "sheets", [])),
        "storage_mode": getattr(_STATS, "storage_mode", "full"),
        "skipped_images": getattr(_STATS, "skipped_images", 0),
        "skipped_charts": getattr(_STATS, "skipped_charts", 0),
        "skipped_notes": getattr(_STATS, "skipped_notes", 0),
        "ocr_pages": getattr(_STATS, "ocr_pages", 0),
        "skipped_ocr_pages": list(getattr(_STATS, "skipped_ocr_pages", [])),
    }


def _merge_storage_mode(current, candidate):
    rank = {"full": 0, "sampled": 1, "metadata": 2}
    return candidate if rank.get(candidate, 0) > rank.get(current, 0) else current


def _sheet_storage_mode(sheet):
    if sheet.parse_status == "metadata":
        return "metadata"
    if sheet.parse_status == "sampled" or sheet.truncated:
        return "sampled"
    return "full"

CONTROL_CHARS = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
WHITESPACE = re.compile(r"\s+")
CELL_REF = re.compile(r"^([A-Z]+)([0-9]+)$")
META_CHARSET = re.compile(rb"""<meta[^>]+charset=["']?([A-Za-z0-9_.:-]+)""", re.IGNORECASE)

BUILTIN_DATE_FORMATS = {14, 15, 16, 17, 22}
DATE_TOKENS = re.compile(r"[yYmMdDhHsS]")
QUOTED_LITERAL = re.compile(r'"[^"]*"')
BRACKET_SECTION = re.compile(r"\[[^\]]*\]")
EXCEL_EPOCH = date(1899, 12, 30)

HTML_SKIP_TAGS = {
    "script", "style", "noscript", "template", "svg", "canvas", "iframe",
    "object", "embed", "form", "select", "textarea", "button",
}
HTML_HEADING_TAGS = {"h1": 1, "h2": 2, "h3": 3, "h4": 4, "h5": 5, "h6": 6}
HTML_BLOCK_TAGS = {
    "p", "li", "div", "section", "article", "header", "footer", "blockquote",
    "dd", "dt", "figcaption", "nav", "aside", "main", "ul", "ol", "dl", "table",
}


def block(block_id, kind, text, heading_path="", page_number=0, source_path="", start=0, end=0, table=None):
    return docreader_pb2.DocumentBlock(
        block_id=block_id, kind=kind, text=text, heading_path=heading_path,
        page_number=page_number, source_path=source_path,
        start_offset=start, end_offset=end, table=table,
    )


def _source_bytes(source):
    if isinstance(source, (bytes, bytearray, memoryview)):
        return bytes(source)
    with open(source, "rb") as handle:
        return handle.read()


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


def _docx_body_nodes(node):
    for child in node:
        if child.tag == f"{{{NS_W}}}sdt":
            content = child.find(f"{{{NS_W}}}sdtContent")
            if content is not None:
                yield from _docx_body_nodes(content)
        elif child.tag in (f"{{{NS_W}}}p", f"{{{NS_W}}}tbl"):
            yield child


def _docx_cell_text(cell):
    return _collapse("".join(node.text or "" for node in cell.iter(f"{{{NS_W}}}t")))


def _docx_row_values(row, previous):
    values = []
    column = 0
    for cell in row.findall(f"{{{NS_W}}}tc"):
        text = _docx_cell_text(cell)
        span = 1
        continued = False
        properties = cell.find(f"{{{NS_W}}}tcPr")
        if properties is not None:
            span_node = properties.find(f"{{{NS_W}}}gridSpan")
            if span_node is not None:
                raw = span_node.attrib.get(f"{{{NS_W}}}val") or span_node.attrib.get("val") or "1"
                try:
                    span = max(1, int(raw))
                except ValueError:
                    span = 1
            merge = properties.find(f"{{{NS_W}}}vMerge")
            if merge is not None:
                raw = merge.attrib.get(f"{{{NS_W}}}val") or merge.attrib.get("val") or "continue"
                continued = raw == "continue"
        if continued and column < len(previous):
            text = previous[column]
        for _ in range(span):
            if column >= MAX_XLSX_COLUMNS:
                break
            values.append(text)
            column += 1
    return values


def _docx_media_counts(archive, body):
    if body is None:
        return 0, 0, 0
    images = 0
    charts = 0
    for drawing in body.iter(f"{{{NS_W}}}drawing"):
        if drawing.find(f".//{{{NS_C}}}chart") is not None:
            charts += 1
        elif drawing.find(f".//{{{NS_W}}}txbxContent") is not None:
            # The box text becomes a textbox block; the drawing carries no media.
            continue
        else:
            images += 1
    for tag in ("pict", "object"):
        images += sum(1 for _ in body.iter(f"{{{NS_W}}}{tag}"))
    notes = 0
    for part, tag in (("word/footnotes.xml", "footnote"), ("word/endnotes.xml", "endnote")):
        if not archive.has(part):
            continue
        try:
            root = archive.read_xml(part)
        except ValueError:
            continue
        for note in root.findall(f"{{{NS_W}}}{tag}"):
            if note.attrib.get(f"{{{NS_W}}}id") in ("-1", "0"):
                continue
            if any((node.text or "").strip() for node in note.iter(f"{{{NS_W}}}t")):
                notes += 1
    if archive.has("word/comments.xml"):
        try:
            comments = archive.read_xml("word/comments.xml")
        except ValueError:
            comments = None
        if comments is not None:
            for comment in comments.findall(f"{{{NS_W}}}comment"):
                if any((node.text or "").strip() for node in comment.iter(f"{{{NS_W}}}t")):
                    notes += 1
    return images, charts, notes


def _strip_textboxes(node):
    """Remove text-box content before host paragraph text is read, so the box
    text is not glued onto the containing paragraph twice."""
    for parent in list(node.iter()):
        for child in list(parent):
            if child.tag == f"{{{NS_W}}}txbxContent":
                parent.remove(child)
    return node


def _docx_textbox_blocks(body, heading, stem):
    blocks = []
    seen = set()
    index = 0
    for textbox in body.iter(f"{{{NS_W}}}txbxContent"):
        paragraphs = []
        for paragraph in textbox.iter(f"{{{NS_W}}}p"):
            text = _collapse("".join(item.text or "" for item in paragraph.iter(f"{{{NS_W}}}t")))
            if text:
                paragraphs.append(text)
        joined = "\n".join(paragraphs).strip()
        # mc:Choice/mc:Fallback carry the same box twice; dedupe by text.
        if not joined or joined in seen:
            continue
        seen.add(joined)
        index += 1
        blocks.append(block(f"textbox-{index}", "paragraph", joined, heading or stem, 0, f"textbox:{index}"))
    return blocks


def parse_docx(source, filename="", row_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "document"
    with _OoxmlArchive(source) as archive:
        xml = archive.read("word/document.xml")
        root = ElementTree.fromstring(xml)
        body = root.find(f"{{{NS_W}}}body")
        images, charts, notes = _docx_media_counts(archive, body)
        chart_texts = []
        for name in sorted(archive.names):
            if not (name.startswith("word/charts/") and name.endswith(".xml")):
                continue
            chart = _chart_text(archive, name)
            if chart:
                chart_texts.append((name, chart))
    charts -= len(chart_texts)
    _stats_add_skipped(images=images, charts=max(charts, 0), notes=notes)
    blocks = []
    title = ""
    last_heading = ""
    paragraph_index = 0
    table_index = 0
    row_budget = [MAX_TABLE_ROWS]
    nodes = _docx_body_nodes(body) if body is not None else []
    for node in nodes:
        if node.tag == f"{{{NS_W}}}p":
            paragraph_index += 1
            stripped = _strip_textboxes(copy.deepcopy(node))
            text = "".join(item.text or "" for item in stripped.iter(f"{{{NS_W}}}t")).strip()
            if not text:
                continue
            style = node.find(f"{{{NS_W}}}pPr/{{{NS_W}}}pStyle")
            style_name = ""
            if style is not None:
                style_name = style.attrib.get(f"{{{NS_W}}}val") or style.attrib.get("val") or ""
            kind = "heading" if style_name.lower().startswith("heading") else "paragraph"
            if kind == "heading":
                last_heading = text
                if not title:
                    title = text
            blocks.append(block(f"block-{paragraph_index}", kind, text, "", 0, f"paragraph:{paragraph_index}"))
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
            continue
        table_index += 1
        rows = []
        previous = []
        truncated = False
        for row in node.findall(f"{{{NS_W}}}tr"):
            values = _docx_row_values(row, previous)
            previous = values
            if not any(value for value in values):
                continue
            if len(rows) >= MAX_XLSX_ROWS:
                truncated = True
                break
            rows.append(values)
        if not rows:
            continue
        sheet = f"表格 {table_index}"
        table_blocks, _ = _emit_structured_table(
            row_sink, row_budget, sheet, last_heading or stem, rows[0], rows[1:],
            f"docx-table-{table_index}", truncated=truncated,
            block_budget=max(1, MAX_TOTAL_BLOCKS - len(blocks)),
        )
        blocks.extend(table_blocks)
        if len(blocks) >= MAX_TOTAL_BLOCKS:
            break
    for index, (name, chart) in enumerate(chart_texts):
        if len(blocks) >= MAX_TOTAL_BLOCKS:
            break
        blocks.append(block(f"chart-{index + 1}", "paragraph", chart[:MAX_BLOCK_CHARS], last_heading or stem, 0, f"chart:{name}"))
    if len(blocks) < MAX_TOTAL_BLOCKS:
        blocks.extend(_docx_textbox_blocks(body, last_heading, stem)[: MAX_TOTAL_BLOCKS - len(blocks)])
    return blocks, title


def _image_mime(payload):
    if payload.startswith(b"\x89PNG\r\n\x1a\n"):
        return IMAGE_PNG_MIME
    if payload.startswith(b"\xff\xd8\xff"):
        return IMAGE_JPEG_MIME
    raise ValueError("unsupported_mime_type")


def _image_size(payload, mime_type):
    try:
        if mime_type == IMAGE_PNG_MIME and len(payload) >= 24:
            return int.from_bytes(payload[16:20], "big"), int.from_bytes(payload[20:24], "big")
        if mime_type == IMAGE_JPEG_MIME:
            index = 2
            while index + 9 < len(payload):
                if payload[index] != 0xFF:
                    index += 1
                    continue
                marker = payload[index + 1]
                if marker in (0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF):
                    height = int.from_bytes(payload[index + 5:index + 7], "big")
                    width = int.from_bytes(payload[index + 7:index + 9], "big")
                    return width, height
                length = int.from_bytes(payload[index + 2:index + 4], "big")
                index += 2 + max(2, length)
    except Exception:  # noqa: BLE001 - dimensions are advisory only
        pass
    return 0, 0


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


def _clean(value):
    return CONTROL_CHARS.sub("", value or "")


def _collapse(value):
    return WHITESPACE.sub(" ", _clean(value)).strip()


class _OoxmlArchive:
    def __init__(self, source):
        try:
            if isinstance(source, (bytes, bytearray, memoryview)):
                self._zip = zipfile.ZipFile(io.BytesIO(source))
            else:
                self._zip = zipfile.ZipFile(source)
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, ValueError) as error:
            raise ValueError("unsupported_corrupt_document") from error
        infos = self._zip.infolist()
        if len(infos) > MAX_ARCHIVE_ENTRIES:
            raise ValueError("document_too_complex")
        declared = 0
        for info in infos:
            if info.file_size > MAX_PART_BYTES:
                raise ValueError("document_too_complex")
            if info.file_size > 0 and info.file_size > max(info.compress_size, 1) * MAX_COMPRESSION_RATIO:
                raise ValueError("document_too_complex")
            declared += info.file_size
        if declared > MAX_ARCHIVE_BYTES:
            raise ValueError("document_too_complex")
        self.names = {info.filename for info in infos}
        self._read_total = 0

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self._zip.close()
        return False

    def has(self, name):
        return name in self.names

    def open_stream(self, name, count=True):
        if name not in self.names:
            raise ValueError("unsupported_corrupt_document")
        info = self._zip.getinfo(name)
        if count:
            self._read_total += info.file_size
            if self._read_total > MAX_READ_BYTES:
                raise ValueError("document_too_complex")
        return self._zip.open(name)

    def read(self, name):
        if name not in self.names:
            raise ValueError("unsupported_corrupt_document")
        info = self._zip.getinfo(name)
        self._read_total += info.file_size
        if self._read_total > MAX_ARCHIVE_BYTES:
            raise ValueError("document_too_complex")
        try:
            return self._zip.read(name)
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, ValueError) as error:
            raise ValueError("unsupported_corrupt_document") from error

    def read_xml(self, name):
        return _xml(self.read(name))


def _xml(blob):
    head = blob[:8192].lower()
    if b"<!doctype" in head or b"<!entity" in head:
        raise ValueError("document_too_complex")
    if blob.startswith(b"\xef\xbb\xbf"):
        blob = blob[3:]
    try:
        root = ElementTree.fromstring(blob)
    except ElementTree.ParseError as error:
        raise ValueError("unsupported_corrupt_document") from error
    stack = [(root, 1)]
    while stack:
        node, depth = stack.pop()
        if depth > MAX_XML_DEPTH:
            raise ValueError("document_too_complex")
        for child in node:
            stack.append((child, depth + 1))
    return root


def _resolve_target(base_dir, target):
    if target.startswith("/"):
        return posixpath.normpath(target.lstrip("/"))
    return posixpath.normpath(posixpath.join(base_dir, target))


def _relationships(archive, part_name, base_dir):
    directory, name = posixpath.split(part_name)
    rels_name = posixpath.join(directory, "_rels", name + ".rels")
    if not archive.has(rels_name):
        return {}
    root = archive.read_xml(rels_name)
    mapping = {}
    for rel in root.findall(f"{{{NS_PKG_REL}}}Relationship"):
        rel_id = rel.attrib.get("Id", "")
        target = rel.attrib.get("Target", "")
        if not rel_id or not target or rel.attrib.get("TargetMode") == "External":
            continue
        mapping[rel_id] = (rel.attrib.get("Type", ""), _resolve_target(base_dir, target))
    return mapping


def _rich_text(node):
    parts = []
    for child in node:
        if child.tag == f"{{{NS_SML}}}t":
            parts.append(child.text or "")
        elif child.tag == f"{{{NS_SML}}}r":
            parts.extend(part.text or "" for part in child.iter(f"{{{NS_SML}}}t"))
    return _clean("".join(parts))


def _shared_strings(archive):
    if not archive.has("xl/sharedStrings.xml"):
        return []
    root = archive.read_xml("xl/sharedStrings.xml")
    return [_rich_text(node) for node in root.findall(f"{{{NS_SML}}}si")]


def _style_date_flags(archive):
    if not archive.has("xl/styles.xml"):
        return []
    root = archive.read_xml("xl/styles.xml")
    custom = {}
    for fmt in root.findall(f"{{{NS_SML}}}numFmts/{{{NS_SML}}}numFmt"):
        try:
            fmt_id = int(fmt.attrib.get("numFmtId", ""))
        except ValueError:
            continue
        code = BRACKET_SECTION.sub("", fmt.attrib.get("formatCode", ""))
        custom[fmt_id] = bool(DATE_TOKENS.search(QUOTED_LITERAL.sub("", code)))
    flags = []
    for xf in root.findall(f"{{{NS_SML}}}cellXfs/{{{NS_SML}}}xf"):
        try:
            fmt_id = int(xf.attrib.get("numFmtId", "0"))
        except ValueError:
            fmt_id = 0
        flags.append(fmt_id in BUILTIN_DATE_FORMATS or custom.get(fmt_id, False))
    return flags


def _format_serial(serial):
    try:
        value = float(serial)
    except (TypeError, ValueError):
        return None
    if value < 0 or value >= 2958466:
        return None
    days = int(value)
    minutes = int(round((value - days) * 1440))
    if minutes >= 1440:
        days += 1
        minutes -= 1440
    try:
        day = EXCEL_EPOCH + timedelta(days=days)
    except OverflowError:
        return None
    if days == 0:
        return f"{minutes // 60:02d}:{minutes % 60:02d}" if minutes else None
    if minutes:
        return f"{day.isoformat()} {minutes // 60:02d}:{minutes % 60:02d}"
    return day.isoformat()


def _column_letter(index):
    letters = ""
    index += 1
    while index:
        index, remainder = divmod(index - 1, 26)
        letters = chr(65 + remainder) + letters
    return letters


def _column_index(letters):
    value = 0
    for char in letters:
        value = value * 26 + (ord(char) - 64)
    return value - 1


def _cell_text(cell, shared, style_dates):
    cell_type = cell.attrib.get("t", "n")
    value_node = cell.find(f"{{{NS_SML}}}v")
    raw = value_node.text if value_node is not None else None
    if cell_type == "s":
        try:
            index = int(raw)
        except (TypeError, ValueError):
            raise ValueError("unsupported_corrupt_document")
        if index < 0 or index >= len(shared):
            raise ValueError("unsupported_corrupt_document")
        return shared[index]
    if cell_type == "inlineStr":
        node = cell.find(f"{{{NS_SML}}}is")
        return _rich_text(node) if node is not None else ""
    if cell_type in ("str", "e", "d"):
        return _clean(raw or "").strip()
    if cell_type == "b":
        return "TRUE" if (raw or "").strip() == "1" else "FALSE"
    if raw is None:
        formula = cell.find(f"{{{NS_SML}}}f")
        if formula is not None and formula.text:
            return "=" + formula.text.strip()
        return ""
    text = _clean(raw).strip()
    try:
        style_index = int(cell.attrib.get("s", "0"))
    except ValueError:
        style_index = 0
    if 0 <= style_index < len(style_dates) and style_dates[style_index]:
        converted = _format_serial(text)
        if converted is not None:
            return converted
    return text


def _table_cell(value):
    text = _collapse(value or "").replace("|", "\\|")
    return text[:MAX_CELL_CHARS]


def _normalize_table_headers(values):
    headers = []
    seen = {}
    for index, value in enumerate(values):
        name = _table_cell(value) or _column_letter(index)
        count = seen.get(name, 0) + 1
        seen[name] = count
        headers.append(name if count == 1 else f"{name}_{count}")
    return headers


_ROW_INT = re.compile(r"^[+-]?\d+$")
_ROW_DATE = re.compile(r"^\d{4}-\d{2}-\d{2}(?:[ T]\d{2}:\d{2}(?::\d{2})?)?$")


def _row_float(value):
    try:
        float(value)
        return True
    except (TypeError, ValueError):
        return False


def _infer_column_type(values):
    """Infer a logical type from the first row batch of one sheet.

    Rows are stored as text so displayed values stay byte-identical; the type
    only drives numeric/date comparison and manifest metadata.
    """
    non_empty = [value for value in values if value]
    if not non_empty:
        return "string"
    if all(_ROW_INT.match(value) for value in non_empty):
        return "int"
    if all(_row_float(value) for value in non_empty):
        return "float"
    if all(_ROW_DATE.match(value) for value in non_empty):
        return "date"
    if all(value.upper() in ("TRUE", "FALSE") for value in non_empty):
        return "bool"
    return "string"


def _row_batch_message(batch):
    return docreader_pb2.TableRowBatch(
        sheet=batch["sheet"], header=batch["header"], column_types=batch["column_types"],
        row_start=batch["row_start"],
        rows=[docreader_pb2.TableRow(cells=row) for row in batch["rows"]],
        parsed_rows=batch["parsed_rows"], sheet_done=batch["sheet_done"],
        truncated=batch["truncated"], content_hash=batch["content_hash"],
    )


def _ocr_page_message(page):
    return docreader_pb2.OcrPage(
        page_number=page["page_number"], mime_type=page["mime_type"], content=page["content"],
        width=page["width"], height=page["height"], reason=page["reason"],
    )


def _ocr_skip_message(skip):
    return docreader_pb2.OcrPageSkip(page_number=skip["page_number"], reason=skip["reason"])


class SheetRowSink:
    """Streams every parsed sheet row in bounded batches.

    The block/vector budgets stay unchanged: this channel exists so full rows
    reach the columnar copy without entering the normalized document.
    """

    def __init__(self, emit, sheet, budget=None):
        self.emit = emit
        self.sheet = sheet
        self.budget = budget if budget is not None else [MAX_TABLE_ROWS]
        self.header = []
        self.column_types = []
        self.pending = []
        self.pending_start = 0
        self.pending_chars = 0
        self.parsed = 0
        self.hasher = hashlib.sha256()

    def set_header(self, header):
        self.header = list(header)
        self.column_types = []
        self.hasher.update(("|".join(self.header) + "\n").encode("utf-8"))

    def add(self, row_number, row):
        """Queue one row. Returns False when the safety valve is exhausted."""
        if self.budget[0] <= 0:
            return False
        if not self.pending:
            self.pending_start = row_number
        self.pending.append(list(row))
        self.pending_chars += len(row) + sum(len(cell) for cell in row)
        self.parsed += 1
        self.budget[0] -= 1
        if len(self.pending) >= TABLE_ROW_BATCH_ROWS or self.pending_chars >= TABLE_ROW_BATCH_CHARS:
            self._flush(False, False)
        return True

    def finish(self, truncated):
        self._flush(True, truncated)

    def _flush(self, done, truncated):
        if not self.pending and not done:
            return
        if not self.header:
            self.pending = []
            self.pending_chars = 0
            return
        if not self.column_types:
            self.column_types = [
                _infer_column_type([row[index] if index < len(row) else "" for row in self.pending])
                for index in range(len(self.header))
            ] if self.pending else ["string"] * len(self.header)
        for row in self.pending:
            self.hasher.update(("\x1f".join(row) + "\n").encode("utf-8"))
        self.emit({
            "sheet": self.sheet,
            "header": self.header,
            "column_types": self.column_types,
            "row_start": self.pending_start,
            "rows": self.pending,
            "parsed_rows": self.parsed,
            "sheet_done": done,
            "truncated": truncated,
            "content_hash": self.hasher.hexdigest() if done else "",
        })
        self.pending = []
        self.pending_chars = 0


def _emit_table_blocks(prefix, heading, sheet, headers, rows, start_row, block_budget):
    blocks = []
    current = []
    header_line = " | ".join(headers)
    chars = len(header_line) + 1
    start = start_row
    end = start_row - 1
    index = 0

    def flush():
        nonlocal current, chars, index
        if not current:
            return
        text = "\n".join([header_line] + [" | ".join(row) for row in current])
        meta = docreader_pb2.TableMeta(
            sheet=sheet, header=headers, row_start=start, row_end=end,
            column_count=len(headers),
        )
        blocks.append(block(
            f"{prefix}-{index}", "table", text[:MAX_BLOCK_CHARS], heading, 0,
            f"sheet:{sheet}!A{start}:{_column_letter(max(len(headers) - 1, 0))}{end}",
            table=meta,
        ))
        index += 1
        current = []
        chars = len(header_line) + 1

    for offset, row in enumerate(rows):
        line = " | ".join(row)
        row_number = start_row + offset
        if current and (len(current) >= MAX_TABLE_WINDOW_ROWS or chars + len(line) + 1 > MAX_BLOCK_CHARS):
            flush()
        if not current:
            start = row_number
        current.append(row)
        end = row_number
        chars += len(line) + 1
        if block_budget > 0 and len(blocks) >= block_budget:
            flush()
            blocks.append(block(f"{prefix}-truncated", "table", "[truncated: block limit reached]", heading, 0, f"sheet:{sheet}!truncated"))
            return blocks
    flush()
    return blocks[:block_budget] if block_budget > 0 else blocks


def _pad_table_rows(header, rows):
    width = len(header)
    for row in rows:
        width = max(width, len(row))
    width = min(max(width, 1), MAX_XLSX_COLUMNS)
    padded_header = (list(header) + [""] * width)[:width]
    padded_rows = []
    for row in rows:
        values = (list(row) + [""] * width)[:width]
        if any(_collapse(value) for value in values):
            padded_rows.append(values)
    return padded_header, padded_rows


def _emit_structured_table(row_sink, row_budget, sheet_name, heading, header_values, rows, prefix, truncated=False, block_budget=None):
    """Emit one docx/pptx table as blocks, a sheet catalog entry and row batches."""
    header, data = _pad_table_rows(header_values, rows)
    headers = _normalize_table_headers(header)
    normalized = [[_table_cell(value) for value in row] for row in data]
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    if sink is not None:
        sink.set_header(headers)
        kept = []
        for offset, row in enumerate(normalized):
            if not sink.add(offset + 2, row):
                truncated = True
                break
            kept.append(row)
        sink.finish(truncated)
        normalized = kept
    if normalized:
        budget = MAX_SHEET_BLOCKS if block_budget is None else max(1, block_budget)
        blocks = _emit_table_blocks(prefix, heading, sheet_name, headers, normalized, 2, budget)
        if any("!truncated" in item.source_path for item in blocks):
            truncated = True
    else:
        blocks = [block(f"{prefix}-header", "table", " | ".join(headers), heading, 0, f"table:{sheet_name}!A1")]
    declared = len(normalized) + 1
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers, declared_rows=declared, total_rows=declared,
        parsed_rows=sink.parsed if sink is not None else len(normalized),
        column_count=len(headers), header_row=1,
        parse_status="truncated" if truncated else "parsed", truncated=truncated,
        sample_rows=[" | ".join(row) for row in normalized[:TABLE_SAMPLE_ROWS]],
        source_path=f"table:{sheet_name}!A1",
        stats_source="scanned",
    )
    _stats_add_sheet(meta)
    return blocks, meta


def _iter_sheet_rows(archive, target, count=True):
    with archive.open_stream(target, count=count) as stream:
        for _, element in ElementTree.iterparse(stream, events=("end",)):
            if element.tag != f"{{{NS_SML}}}row":
                continue
            try:
                row_number = int(element.attrib.get("r", "0"))
            except ValueError:
                row_number = 0
            cells = []
            for index, cell in enumerate(element.findall(f"{{{NS_SML}}}c")):
                reference = CELL_REF.match(cell.attrib.get("r", "").upper())
                column = _column_index(reference.group(1)) if reference else index
                if column >= MAX_XLSX_COLUMNS:
                    continue
                value = _cell_text(cell, archive.shared, archive.style_dates)
                if value:
                    cells.append((column, value))
            element.clear()
            yield row_number, cells


def _sheet_dimension(archive, target):
    """Read the cheap <dimension> header without scanning the whole sheet."""
    declared_rows = 0
    declared_columns = 0
    with archive.open_stream(target, count=False) as stream:
        for event, element in ElementTree.iterparse(stream, events=("end",)):
            if element.tag == f"{{{NS_SML}}}dimension":
                match = re.match(r"^[A-Z]+([0-9]+)(?::[A-Z]+([0-9]+))?$", element.attrib.get("ref", "").upper())
                if match:
                    declared_rows = int(match.group(2) or match.group(1))
            if element.tag in (f"{{{NS_SML}}}dimension", f"{{{NS_SML}}}sheetData"):
                break
    return declared_rows, declared_columns


def _count_sheet_rows(archive, target, limit):
    """Count non-empty rows up to limit; dimension can include formatted blanks."""
    count = 0
    for _, cells in _iter_sheet_rows(archive, target, count=False):
        if cells:
            count += 1
        if count >= limit:
            break
    return count


def _classify_sheet(declared_rows):
    if declared_rows > STORAGE_METADATA_MIN_ROWS:
        return "metadata"
    if declared_rows > STORAGE_FULL_MAX_ROWS or declared_rows > MAX_XLSX_ROWS:
        return "sampled"
    return "full"


def _sheet_summary_block(prefix, heading, sheet_name, headers, samples, start_row, end_row, parse_status, declared_rows):
    lines = []
    if headers:
        lines.append(" | ".join(headers))
    lines.extend(" | ".join(row) for row in samples)
    if parse_status in ("sampled", "metadata", "skipped"):
        lines.append(
            "[sheet metadata: storage=%s, total_rows=%d, sample_rows=%d]" %
            (parse_status, declared_rows, len(samples))
        )
    if not lines:
        return None
    meta = docreader_pb2.TableMeta(
        sheet=sheet_name, header=headers, row_start=start_row, row_end=end_row,
        column_count=len(headers),
    )
    return block(
        f"{prefix}-summary", "table", "\n".join(lines)[:MAX_BLOCK_CHARS], heading, 0,
        f"sheet:{sheet_name}!summary", table=meta,
    )


def _sheet_summary(archive, heading_root, sheet_name, target, prefix, declared_rows, parse_status, row_sink=None, row_budget=None):
    heading = f"{heading_root} / {sheet_name}"
    headers = None
    samples = []
    indexed = 0
    start_row = 1
    truncated = False
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    for position, (row_number, cells) in enumerate(_iter_sheet_rows(archive, target)):
        row_number = row_number or position + 1
        if not cells:
            continue
        if headers is None:
            width = max(column for column, _ in cells) + 1
            header_values = [""] * width
            for column, value in cells:
                header_values[column] = value
            headers = _normalize_table_headers(header_values)
            start_row = row_number + 1
            if sink is not None:
                sink.set_header(headers)
            continue
        row = [""] * len(headers)
        for column, value in cells:
            if column < len(headers):
                row[column] = _table_cell(value)
        if len(samples) < TABLE_SAMPLE_ROWS:
            samples.append(row)
        indexed += 1
        if sink is not None:
            if not sink.add(row_number, row):
                truncated = True
                break
        elif indexed >= TABLE_SAMPLE_ROWS:
            break
    if sink is not None:
        sink.finish(truncated)
        indexed = sink.parsed
    else:
        # Without a row sink this path only reads the sample window. It is
        # truncated only when the sheet actually has more data rows than the
        # sample budget; a small sampled sheet is fully covered.
        data_rows = max(int(declared_rows or 0) - 1, 0)
        truncated = declared_rows <= 0 or indexed < data_rows
    end_row = start_row + len(samples) - 1
    sheet_block = _sheet_summary_block(
        prefix, heading, sheet_name, headers or [], samples, start_row, end_row, parse_status, declared_rows,
    )
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers or [], declared_rows=declared_rows, total_rows=declared_rows,
        parsed_rows=indexed, column_count=len(headers or []), header_row=max(start_row - 1, 0),
        parse_status=parse_status, truncated=truncated, sample_rows=[" | ".join(row) for row in samples],
        source_path=f"sheet:{sheet_name}!summary",
        stats_source="declared" if declared_rows else "sample",
    )
    return ([sheet_block] if sheet_block else []), meta


def _sheet_blocks(archive, heading_root, sheet_name, target, prefix, block_budget, declared_rows, row_sink=None, row_budget=None):
    heading = f"{heading_root} / {sheet_name}"
    headers = None
    rows = []
    indexed = 0
    total = 0
    start_row = 1
    truncated = False
    row_truncated = False
    blocks_open = True
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    for position, (row_number, cells) in enumerate(_iter_sheet_rows(archive, target)):
        row_number = row_number or position + 1
        if not cells:
            continue
        total += 1
        if headers is None:
            width = max(column for column, _ in cells) + 1
            header_values = [""] * width
            for column, value in cells:
                header_values[column] = value
            headers = _normalize_table_headers(header_values)
            start_row = row_number + 1
            if sink is not None:
                sink.set_header(headers)
            continue
        row = [""] * len(headers)
        for column, value in cells:
            if column < len(headers):
                row[column] = _table_cell(value)
        if sink is not None and not sink.add(row_number, row):
            truncated = True
            row_truncated = True
            break
        if not blocks_open:
            continue
        rows.append(row)
        indexed += 1
        if indexed >= MAX_XLSX_ROWS or total >= MAX_TABLE_ROWS:
            truncated = True
            if sink is None:
                break
            blocks_open = False
    if sink is not None:
        sink.finish(row_truncated)
    blocks = []
    if headers is not None and not rows:
        blocks = [block(f"{prefix}-0", "table", " | ".join(headers), heading, 0, f"sheet:{sheet_name}!A{start_row}:A{start_row}")]
    elif headers is not None and rows:
        blocks = _emit_table_blocks(prefix, heading, sheet_name, headers, rows, start_row, block_budget)
        if any("!truncated" in item.source_path for item in blocks):
            truncated = True
    if truncated:
        blocks.append(block(f"{prefix}-truncated", "table", "[truncated: additional rows not indexed]", heading, 0, f"sheet:{sheet_name}!truncated"))
    samples = rows[:TABLE_SAMPLE_ROWS]
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers or [], declared_rows=declared_rows,
        total_rows=declared_rows or total, parsed_rows=sink.parsed if sink is not None else indexed,
        column_count=len(headers or []), header_row=max(start_row - 1, 0),
        parse_status="truncated" if truncated else "parsed", truncated=truncated,
        sample_rows=[" | ".join(row) for row in samples],
        source_path=f"sheet:{sheet_name}!A{start_row}:{_column_letter(max(len(headers or []) - 1, 0))}{max(start_row + indexed - 1, start_row)}",
        stats_source="declared" if declared_rows else "scanned",
    )
    return blocks, meta


def _xlsx_media_counts(archive, sheet_targets):
    """Count spreadsheet images (xdr:pic) and charts referenced by drawings.
    Charts and pictures never become text here; the counts keep coverage
    honest without entering the block/vector budget."""
    images = 0
    charts = 0
    seen_drawings = set()
    for _, target in sheet_targets:
        relationships = _relationships(archive, target, posixpath.dirname(target))
        for rel_type, rel_target in relationships.values():
            if not rel_type.endswith("/drawing") or rel_target in seen_drawings:
                continue
            seen_drawings.add(rel_target)
            if not archive.has(rel_target):
                continue
            try:
                root = archive.read_xml(rel_target)
            except ValueError:
                continue
            images += sum(1 for _ in root.iter(f"{{{NS_XDR}}}pic"))
            drawing_rels = _relationships(archive, rel_target, posixpath.dirname(rel_target))
            charts += sum(1 for rel_type, _ in drawing_rels.values() if rel_type.endswith("/chart"))
    return images, charts


def parse_xlsx(source, filename, row_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "workbook"
    row_budget = [MAX_TABLE_ROWS]
    with _OoxmlArchive(source) as archive:
        workbook = archive.read_xml("xl/workbook.xml")
        relationships = _relationships(archive, "xl/workbook.xml", "xl")
        archive.shared = _shared_strings(archive)
        archive.style_dates = _style_date_flags(archive)
        sheets = []
        for node in workbook.findall(f"{{{NS_SML}}}sheets/{{{NS_SML}}}sheet"):
            name = node.attrib.get("name", "").strip()
            target = relationships.get(node.attrib.get(f"{{{NS_OFFICE_REL}}}id", ""))
            if not name or not target:
                raise ValueError("unsupported_corrupt_document")
            sheets.append((name, target[1]))

        images, charts = _xlsx_media_counts(archive, sheets)

        # Classify before parsing. A single huge sheet must not consume the
        # document budget or force every other sheet into keyword-only mode.
        planned = []
        for name, target in sheets[:MAX_XLSX_SHEETS]:
            declared_rows, _ = _sheet_dimension(archive, target)
            effective_rows = declared_rows
            if declared_rows > MAX_XLSX_ROWS:
                # A workbook dimension may include formatted-but-empty rows.
                # Only pay for a pre-scan when the declaration would otherwise
                # push the sheet into a lower storage tier.
                actual_rows = _count_sheet_rows(archive, target, MAX_XLSX_ROWS)
                effective_rows = actual_rows if actual_rows < MAX_XLSX_ROWS else max(declared_rows, actual_rows)
            planned.append({"name": name, "target": target, "declared": effective_rows, "mode": _classify_sheet(effective_rows)})
        full_rows = sum(item["declared"] for item in planned if item["mode"] == "full")
        for item in sorted([item for item in planned if item["mode"] == "full"], key=lambda value: value["declared"], reverse=True):
            if full_rows <= STORAGE_FULL_MAX_ROWS:
                break
            item["mode"] = "sampled"
            full_rows -= item["declared"]

        blocks = []
        index = 0
        parsed_total = 0
        for item in planned:
            name, target, mode = item["name"], item["target"], item["mode"]
            declared_rows = item["declared"]
            if mode == "full" and (len(blocks) >= MAX_TOTAL_BLOCKS or parsed_total >= MAX_TABLE_ROWS):
                mode = "metadata"
            if mode == "full":
                sheet_blocks, meta = _sheet_blocks(
                    archive, stem, name, target, f"sheet-{index}", MAX_SHEET_BLOCKS, declared_rows,
                    row_sink=row_sink, row_budget=row_budget,
                )
                if not sheet_blocks:
                    meta.parse_status = "metadata"
                    meta.truncated = True
            else:
                sheet_blocks, meta = _sheet_summary(
                    archive, stem, name, target, f"sheet-{index}", declared_rows, mode,
                    row_sink=row_sink, row_budget=row_budget,
                )
            blocks.extend(sheet_blocks)
            _stats_add_sheet(meta)
            parsed_total += min(int(meta.parsed_rows), MAX_XLSX_ROWS)
            index += 1
        for name, _ in sheets[MAX_XLSX_SHEETS:]:
            _stats_add_sheet(docreader_pb2.SheetMeta(
                name=name, parse_status="skipped", truncated=True, stats_source="skipped",
            ))
            _STATS.truncated = True
        if len(sheets) > MAX_XLSX_SHEETS:
            _STATS.truncated = True
        chart_index = 0
        for name in sorted(archive.names):
            if not (name.startswith("xl/charts/") and name.endswith(".xml")):
                continue
            chart = _chart_text(archive, name)
            if not chart:
                continue
            chart_index += 1
            blocks.append(block(f"chart-{chart_index}", "paragraph", chart[:MAX_BLOCK_CHARS], stem, 0, f"chart:{name}"))
        _stats_add_skipped(images=images, charts=max(charts - chart_index, 0))
    return blocks, ""


def _open_csv_text(source):
    if isinstance(source, (bytes, bytearray, memoryview)):
        stream = io.BytesIO(bytes(source))
    else:
        stream = open(source, "rb")
    head = stream.read(65536)
    try:
        head.decode("utf-8-sig")
        encoding = "utf-8-sig"
    except UnicodeDecodeError:
        encoding = "gb18030"
    sample = head.decode(encoding, errors="replace")
    try:
        delimiter = csv.Sniffer().sniff(sample, delimiters=",;\t|").delimiter
    except csv.Error:
        delimiter = ","
    stream.seek(0)
    return io.TextIOWrapper(stream, encoding=encoding, newline="", errors="replace"), delimiter


def parse_csv(source, filename, row_sink=None):
    text = None
    try:
        text, delimiter = _open_csv_text(source)
        reader = csv.reader(text, delimiter=delimiter)
        stem = os.path.splitext(os.path.basename(filename))[0] or "csv"
        headers = None
        window = []
        window_start = 2
        total = 0
        indexed = 0
        truncated = False
        row_truncated = False
        blocks_open = True
        sink = SheetRowSink(row_sink, stem) if row_sink else None
        blocks = []

        def flush():
            nonlocal window, blocks, truncated
            if not window:
                return
            budget = MAX_TOTAL_BLOCKS - len(blocks)
            if budget <= 0:
                truncated = True
                window = []
                return
            emitted = _emit_table_blocks("csv", stem, stem, headers, window, window_start, budget)
            blocks.extend(emitted)
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                truncated = True
            window = []

        try:
            for values in reader:
                if not any(value.strip() for value in values):
                    continue
                total += 1
                if headers is None:
                    headers = _normalize_table_headers(values)
                    if sink is not None:
                        sink.set_header(headers)
                    continue
                row = [_table_cell(values[index] if index < len(values) else "") for index in range(len(headers))]
                if sink is not None and not sink.add(total, row):
                    truncated = True
                    row_truncated = True
                    break
                if not blocks_open:
                    continue
                if indexed >= MAX_TABLE_ROWS:
                    truncated = True
                    if sink is None:
                        break
                    blocks_open = False
                    continue
                if not window:
                    window_start = 2 + indexed
                window.append(row)
                indexed += 1
                if len(window) >= MAX_TABLE_WINDOW_ROWS:
                    flush()
                    if truncated and sink is None:
                        break
        except csv.Error as error:
            raise ValueError("unsupported_corrupt_document") from error
        flush()
        if sink is not None:
            sink.finish(row_truncated)
            indexed = sink.parsed
        if headers is None:
            raise ValueError("empty_document")
        if not indexed:
            blocks = [block("csv-0", "table", " | ".join(headers), stem, 0, "csv:1:1")]
        if truncated and not any("truncated" in item.text for item in blocks):
            blocks.append(block("csv-truncated", "table", "[truncated: additional rows not indexed]", stem, 0, "csv:truncated"))
        _stats_add(total_rows=total, indexed_rows=indexed, total_sheets=1, indexed_sheets=1, truncated=truncated)
        return blocks, ""
    finally:
        if text is not None:
            text.close()


def _chart_text(archive, part):
    """One line per series: `Series: cat=value, ...`. Empty means no data."""
    if not archive.has(part):
        return ""
    try:
        root = archive.read_xml(part)
    except ValueError:
        return ""
    lines = []
    for series in root.iter(f"{{{NS_C}}}ser"):
        name = ""
        tx = series.find(f"{{{NS_C}}}tx")
        if tx is not None:
            name = _collapse("".join(node.text or "" for node in tx.iter(f"{{{NS_C}}}v")))
        categories = []
        cat = series.find(f"{{{NS_C}}}cat")
        if cat is not None:
            categories = [_collapse(node.text or "") for node in cat.iter(f"{{{NS_C}}}v")]
        values = []
        val = series.find(f"{{{NS_C}}}val")
        if val is not None:
            values = [_collapse(node.text or "") for node in val.iter(f"{{{NS_C}}}v")]
        pairs = []
        for index, value in enumerate(values[:CHART_MAX_POINTS]):
            if value == "":
                continue
            category = categories[index] if index < len(categories) else str(index + 1)
            pairs.append(f"{category}={value}")
        if not pairs:
            continue
        lines.append(f"{name or f'series{len(lines) + 1}'}: " + ", ".join(pairs))
        if len(lines) >= CHART_MAX_SERIES:
            break
    if not lines:
        return ""
    title = ""
    title_node = root.find(f"{{{NS_C}}}chart/{{{NS_C}}}title")
    if title_node is not None:
        title = _collapse("".join(node.text or "" for node in title_node.iter(f"{{{NS_DML}}}t")))
    return (title + "\n" if title else "") + "\n".join(lines)


def _smartart_text(archive, part):
    if not archive.has(part):
        return ""
    try:
        root = archive.read_xml(part)
    except ValueError:
        return ""
    texts, seen = [], set()
    for node in root.iter(f"{{{NS_DML}}}t"):
        value = _collapse(node.text or "")
        if value and value not in seen:
            seen.add(value)
            texts.append(value)
        if len(texts) >= 64:
            break
    return " / ".join(texts)


def _pptx_media_blocks(archive, part, page, heading, stem, state):
    """Chart/SmartArt text for one slide plus skipped-chart accounting."""
    blocks = []
    relationships = _relationships(archive, part, posixpath.dirname(part))
    for rel_type, target in relationships.values():
        if rel_type.endswith("/chart"):
            if target in state["seen"]:
                continue
            state["seen"].add(target)
            chart = _chart_text(archive, target)
            if chart:
                state["extracted_charts"] += 1
                blocks.append(block(
                    f"slide-{page}-chart-{len(blocks)}", "paragraph", chart[:MAX_BLOCK_CHARS],
                    heading or stem, page, f"chart:{target}",
                ))
        elif rel_type.endswith("/diagramData"):
            if target in state["seen"]:
                continue
            state["seen"].add(target)
            smart = _smartart_text(archive, target)
            if smart:
                blocks.append(block(
                    f"slide-{page}-smartart-{len(blocks)}", "paragraph", smart[:MAX_BLOCK_CHARS],
                    heading or stem, page, f"smartart:{target}",
                ))
            else:
                state["skipped_smartart"] += 1
    return blocks


def _slide_paragraphs(tx_body):
    paragraphs = []
    for paragraph in tx_body.findall(f"{{{NS_DML}}}p"):
        text = _collapse("".join(node.text or "" for node in paragraph.iter(f"{{{NS_DML}}}t")))
        if text:
            paragraphs.append(text[:MAX_BLOCK_CHARS])
    return paragraphs


def _drawing_table(shape):
    table = shape.find(f".//{{{NS_DML}}}tbl")
    if table is None:
        return [], False
    rows = []
    previous = []
    truncated = False
    for row in table.findall(f"{{{NS_DML}}}tr"):
        if len(rows) >= MAX_XLSX_ROWS:
            truncated = True
            break
        values = []
        column = 0
        for cell in row.findall(f"{{{NS_DML}}}tc"):
            text = _collapse("".join(node.text or "" for node in cell.iter(f"{{{NS_DML}}}t")))
            span = 1
            continued = False
            properties = cell.find(f"{{{NS_DML}}}tcPr")
            if properties is not None:
                raw = properties.attrib.get("gridSpan", "1")
                try:
                    span = max(1, int(raw))
                except ValueError:
                    span = 1
                continued = (properties.attrib.get("vMerge", "0") or "0").lower() in ("1", "true")
            if continued and column < len(previous):
                text = previous[column]
            for _ in range(span):
                if column >= MAX_XLSX_COLUMNS:
                    break
                values.append(text)
                column += 1
        previous = values
        if any(value for value in values):
            rows.append(values)
    return rows, truncated


def _nested_shapes(parent, depth=0):
    for node in parent:
        if node.tag == f"{{{NS_PML}}}grpSp" and depth < 8:
            yield from _nested_shapes(node, depth + 1)
        elif node.tag in (f"{{{NS_PML}}}sp", f"{{{NS_PML}}}graphicFrame"):
            yield node


def _shape_name(shape):
    node = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}cNvPr")
    return node.attrib.get("name", "") if node is not None else ""


def _layout_title_placeholders(archive, slide_part):
    directory, name = posixpath.split(slide_part)
    rels_name = posixpath.join(directory, "_rels", name + ".rels")
    if not archive.has(rels_name):
        return set()
    root = archive.read_xml(rels_name)
    layout_part = ""
    for rel in root.findall(f"{{{NS_PKG_REL}}}Relationship"):
        if rel.attrib.get("Type", "").endswith("/slideLayout"):
            layout_part = _resolve_target(directory, rel.attrib.get("Target", ""))
            break
    if not layout_part or not archive.has(layout_part):
        return set()
    layout = archive.read_xml(layout_part)
    indices = set()
    for placeholder in layout.iter(f"{{{NS_PML}}}ph"):
        if placeholder.attrib.get("type", "") in ("title", "ctrTitle"):
            index = placeholder.attrib.get("idx", "")
            if index:
                indices.add(index)
    return indices


def _is_title_shape(shape, layout_titles):
    placeholder = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}nvPr/{{{NS_PML}}}ph")
    if placeholder is not None:
        if placeholder.attrib.get("type", "") in ("title", "ctrTitle"):
            return True
        index = placeholder.attrib.get("idx", "")
        return bool(layout_titles) and index in layout_titles
    return "title" in _shape_name(shape).lower()


def _slide_record(archive, part):
    root = archive.read_xml(part)
    layout_titles = _layout_title_placeholders(archive, part)
    tree = root.find(f"{{{NS_PML}}}cSld/{{{NS_PML}}}spTree")
    title_paragraphs, body_items = [], []
    if tree is not None:
        for shape in list(_nested_shapes(tree))[:MAX_SLIDE_SHAPES]:
            if shape.tag == f"{{{NS_PML}}}graphicFrame":
                rows, truncated = _drawing_table(shape)
                if rows:
                    body_items.append(("table", (rows, truncated)))
                continue
            tx_body = shape.find(f"{{{NS_PML}}}txBody")
            if tx_body is None:
                continue
            paragraphs = _slide_paragraphs(tx_body)[:MAX_SHAPE_PARAGRAPHS]
            if not paragraphs:
                continue
            if not title_paragraphs and _is_title_shape(shape, layout_titles):
                title_paragraphs = paragraphs
            else:
                body_items.extend(("paragraph", text) for text in paragraphs)
    items = [("heading", text) for text in title_paragraphs]
    items.extend(body_items)
    return (title_paragraphs[0] if title_paragraphs else ""), items


def _notes_text(root):
    texts = []
    for shape in root.iter(f"{{{NS_PML}}}sp"):
        placeholder = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}nvPr/{{{NS_PML}}}ph")
        if placeholder is not None and placeholder.attrib.get("type") in ("sldNum", "hdr", "ftr", "dt"):
            continue
        texts.extend(node.text or "" for node in shape.iter(f"{{{NS_DML}}}t"))
    return "".join(texts).strip()


def _pptx_media_counts(archive, parts):
    images = 0
    charts = 0
    notes = 0
    for part in parts:
        root = archive.read_xml(part)
        images += sum(1 for _ in root.iter(f"{{{NS_PML}}}pic"))
        charts += sum(1 for _ in root.iter(f"{{{NS_C}}}chart"))
        for rel_type, target in _relationships(archive, part, posixpath.dirname(part)).values():
            if not rel_type.endswith("/notesSlide") or not archive.has(target):
                continue
            if _notes_text(archive.read_xml(target)):
                notes += 1
    return images, charts, notes


def _pptx_slide_size(presentation):
    size = presentation.find(f"{{{NS_PML}}}sldSz")
    try:
        return int(size.attrib.get("cx", "12192000")), int(size.attrib.get("cy", "6858000"))
    except (AttributeError, ValueError):
        return 12192000, 6858000


def _pptx_full_page_image(archive, part, slide_size):
    """Largest picture that covers at least half the slide, or None."""
    try:
        root = archive.read_xml(part)
    except ValueError:
        return None
    relationships = _relationships(archive, part, posixpath.dirname(part))
    slide_area = max(slide_size[0] * slide_size[1], 1)
    best = None
    for pic in root.iter(f"{{{NS_PML}}}pic"):
        blip = pic.find(f".//{{{NS_DML}}}blip")
        if blip is None:
            continue
        relation = relationships.get(blip.attrib.get(f"{{{NS_OFFICE_REL}}}embed", ""))
        if relation is None or not relation[0].endswith("/image") or not archive.has(relation[1]):
            continue
        extent = pic.find(f"{{{NS_PML}}}spPr/{{{NS_DML}}}xfrm/{{{NS_DML}}}ext")
        if extent is None:
            continue
        try:
            width = int(extent.attrib.get("cx", "0"))
            height = int(extent.attrib.get("cy", "0"))
        except ValueError:
            continue
        if width * height * 2 < slide_area:
            continue
        if best is None or width * height > best[0]:
            best = (width * height, relation[1])
    if best is None:
        return None
    target = best[1]
    payload = archive.read(target)
    try:
        mime_type = _image_mime(payload)
    except ValueError:
        return None
    width, height = _image_size(payload, mime_type)
    return target, payload, mime_type, width, height


def _pptx_ocr_pages(archive, part, page, slide_size, ocr_sink, budget):
    """Emit one OcrPage for a text-less slide covered by one image."""
    if ocr_sink is None:
        return 0, 0
    try:
        root = archive.read_xml(part)
    except ValueError:
        return 0, 0
    tree = root.find(f"{{{NS_PML}}}cSld/{{{NS_PML}}}spTree")
    if tree is not None and any(
        (node.text or "").strip() for node in tree.iter(f"{{{NS_DML}}}t")
    ):
        return 0, 0
    image = _pptx_full_page_image(archive, part, slide_size)
    if image is None:
        return 0, 0
    target, payload, mime_type, width, height = image
    if budget["rendered"] >= OCR_MAX_PAGES:
        budget["skipped"].append({"page_number": page, "reason": "ocr_budget_exhausted"})
        return 0, 0
    if len(payload) > OCR_PAGE_MAX_BYTES:
        budget["skipped"].append({"page_number": page, "reason": "page_too_large"})
        return 0, 0
    key = target
    if key in budget["seen"]:
        return 0, 0
    budget["seen"].add(key)
    ocr_sink({
        "page_number": page, "mime_type": mime_type, "content": payload,
        "width": width, "height": height, "reason": "image_slide",
    })
    budget["rendered"] += 1
    return 1, 0


def parse_pptx(source, filename, row_sink=None, ocr_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "presentation"
    row_budget = [MAX_TABLE_ROWS]
    with _OoxmlArchive(source) as archive:
        presentation = archive.read_xml("ppt/presentation.xml")
        slide_size = _pptx_slide_size(presentation)
        relationships = _relationships(archive, "ppt/presentation.xml", "ppt")
        parts = []
        for node in presentation.findall(f"{{{NS_PML}}}sldIdLst/{{{NS_PML}}}sldId"):
            target = relationships.get(node.attrib.get(f"{{{NS_OFFICE_REL}}}id", ""))
            if not target:
                raise ValueError("unsupported_corrupt_document")
            parts.append(target[1])
        images, charts, notes = _pptx_media_counts(archive, parts[:MAX_PPTX_SLIDES])
        records = [(page, part, _slide_record(archive, part)) for page, part in enumerate(parts[:MAX_PPTX_SLIDES], 1)]
        deck_title = next((title for _, _, (title, _) in records if title), "")
        heading_root = deck_title or stem
        blocks = []
        media_state = {"seen": set(), "extracted_charts": 0, "skipped_smartart": 0}
        ocr_budget = {"rendered": 0, "seen": set(), "skipped": []}
        for page, part, (title, items) in records:
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
            heading_path = heading_root if not title or title == heading_root else f"{heading_root} / {title}"
            table_index = 0
            for kind, payload in items:
                if len(blocks) >= MAX_TOTAL_BLOCKS:
                    break
                if kind == "table":
                    table_index += 1
                    rows, truncated = payload
                    sheet = f"第{page}页 表格{table_index}"
                    table_blocks, _ = _emit_structured_table(
                        row_sink, row_budget, sheet, heading_path, rows[0], rows[1:],
                        f"pptx-{page}-{table_index}", truncated=truncated,
                        block_budget=max(1, MAX_TOTAL_BLOCKS - len(blocks)),
                    )
                    blocks.extend(table_blocks)
                    continue
                blocks.append(block(f"slide-{page}-{len(blocks)}", kind, payload, heading_path, page, f"slide:{page}"))
            if len(blocks) < MAX_TOTAL_BLOCKS:
                blocks.extend(_pptx_media_blocks(archive, part, page, heading_path, stem, media_state))
            if not items:
                _pptx_ocr_pages(archive, part, page, slide_size, ocr_sink, ocr_budget)
        charts = max(charts - media_state["extracted_charts"], 0) + media_state["skipped_smartart"]
        if len(parts) > len(records) or len(blocks) >= MAX_TOTAL_BLOCKS:
            blocks.append(block("slide-truncated", "paragraph", f"[truncated: {max(len(parts) - len(records), 1)} more slides]", heading_root, 0, "slide:truncated"))
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    _STATS.skipped_ocr_pages = getattr(_STATS, "skipped_ocr_pages", []) + ocr_budget["skipped"]
    _stats_add_skipped(images=images, charts=charts, notes=notes)
    return blocks, deck_title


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


def parse_content(filename, mime_type, source, row_sink=None, ocr_sink=None):
    lowered = filename.lower()
    mime_type = (mime_type or "").lower()
    if lowered.endswith(".xls") or lowered.endswith(".ppt"):
        raise ValueError("unsupported_legacy_office")
    if lowered.endswith((".png", ".jpg", ".jpeg")) or mime_type in (IMAGE_PNG_MIME, IMAGE_JPEG_MIME):
        return parse_image(source, ocr_sink=ocr_sink)
    if lowered.endswith(".xlsx") or mime_type == SHEET_MIME:
        return parse_xlsx(source, filename, row_sink=row_sink)
    if lowered.endswith(".csv") or mime_type in ("text/csv", "application/csv"):
        return parse_csv(source, filename, row_sink=row_sink)
    if lowered.endswith(".pptx") or mime_type == SLIDE_MIME:
        return parse_pptx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".html") or lowered.endswith(".htm") or mime_type in ("text/html", "application/xhtml+xml"):
        return parse_html(source, filename)
    if lowered.endswith(".pdf") or mime_type == "application/pdf":
        return parse_pdf(source, ocr_sink=ocr_sink)
    if lowered.endswith(".docx") or mime_type == WORD_MIME:
        return parse_docx(source, filename, row_sink=row_sink)
    if lowered.endswith(".md") or mime_type in ("text/markdown", "text/x-markdown"):
        return parse_markdown(source)
    if lowered.endswith(".txt") or mime_type.startswith("text/"):
        return parse_text(source)
    raise ValueError("unsupported_mime_type")


def _spool_reserve(size):
    global _SPOOL_USED
    with _SPOOL_LOCK:
        if _SPOOL_USED + size > SPOOL_MAX_BYTES:
            return False
        _SPOOL_USED += size
        return True


def _spool_release(size):
    global _SPOOL_USED
    with _SPOOL_LOCK:
        _SPOOL_USED = max(0, _SPOOL_USED - size)


def _log_parse(filename, started, blocks, stats, error_code=""):
    print(
        '{"level":"%s","msg":"parse_complete","filename":%s,"blocks":%d,"truncated":%s,'
        '"total_rows":%d,"indexed_rows":%d,"total_sheets":%d,"indexed_sheets":%d,"ocr_pages":%d,"elapsed_ms":%d,"error_code":"%s"}'
        % (
            "ERROR" if error_code else "INFO", json.dumps(filename), len(blocks), str(stats["truncated"]).lower(),
            stats["total_rows"], stats["indexed_rows"], stats["total_sheets"], stats["indexed_sheets"],
            stats["ocr_pages"], int((time.monotonic() - started) * 1000), error_code,
        ),
        flush=True,
    )


class _SpoolUpload:
    def __init__(self):
        self.meta = None
        self.spool = None
        self.spool_path = ""
        self.hasher = hashlib.sha256()
        self.reserved = 0
        self.acquired = False
        self.want_ocr = False

    def response(self, code, message, version_id="", mime_type=""):
        return docreader_pb2.ParseDocumentResponse(
            schema_version=SCHEMA_VERSION,
            document_version_id=version_id or (self.meta[0] if self.meta else ""),
            content_hash=self.hasher.hexdigest(),
            mime_type=mime_type or (self.meta[2] if self.meta else ""),
            parser_version=PARSER_VERSION, error_code=code, error_message=message,
        )

    def close(self):
        if self.spool is not None:
            try:
                self.spool.close()
            except OSError:
                pass
            self.spool = None
        if self.spool_path:
            try:
                os.unlink(self.spool_path)
            except OSError:
                pass
            self.spool_path = ""
        if self.acquired:
            SPOOL_SEMAPHORE.release()
            self.acquired = False
        if self.reserved:
            _spool_release(self.reserved)
            self.reserved = 0


def _receive_spool_upload(request_iterator):
    state = _SpoolUpload()
    try:
        for frame in request_iterator:
            if state.meta is None:
                if frame.schema_version != "SourceObjectV1":
                    state.close()
                    return None, docreader_pb2.ParseDocumentResponse(
                        schema_version=SCHEMA_VERSION, document_version_id=frame.document_version_id,
                        error_code="schema_incompatible", error_message="unsupported source schema",
                    )
                state.meta = (frame.document_version_id, frame.filename, frame.mime_type)
                state.want_ocr = bool(frame.want_ocr)
            if not frame.content:
                continue
            if not SPOOL_READY:
                state.close()
                return None, state.response("spool_unavailable", "parse spool is not writable")
            state.hasher.update(frame.content)
            if state.reserved + len(frame.content) > MAX_FILE_BYTES:
                state.close()
                return None, state.response("file_too_large", "file exceeds maximum size")
            if not state.acquired:
                state.acquired = SPOOL_SEMAPHORE.acquire(timeout=SPOOL_WAIT_SECONDS)
                if not state.acquired:
                    state.close()
                    return None, state.response("parser_busy", "too many concurrent parses")
            if state.spool is None:
                fd, state.spool_path = tempfile.mkstemp(prefix="docreader-", dir=SPOOL_DIR)
                state.spool = os.fdopen(fd, "wb")
            if not _spool_reserve(len(frame.content)):
                state.close()
                return None, state.response("parser_busy", "parse spool is full")
            state.reserved += len(frame.content)
            state.spool.write(frame.content)
        if state.meta is None:
            state.close()
            return None, docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, error_code="request_invalid", error_message="stream metadata is required",
            )
        if state.spool is None:
            state.close()
            return None, state.response("empty_document", "stream had no content")
        state.spool.close()
        state.spool = None
        return state, None
    except Exception:
        state.close()
        raise


class Reader(docreader_pb2_grpc.DocumentReaderServicer):
    def ParseDocument(self, request, context):
        _stats_reset()
        started = time.monotonic()
        if request.schema_version != "SourceObjectV1":
            return docreader_pb2.ParseDocumentResponse(schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id, error_code="schema_incompatible", error_message="unsupported source schema")
        try:
            blocks, title = parse_content(request.filename, request.mime_type, request.content)
        except ValueError as error:
            code = str(error)
            return docreader_pb2.ParseDocumentResponse(schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id, content_hash=hashlib.sha256(request.content).hexdigest(), mime_type=request.mime_type, parser_version=PARSER_VERSION, error_code=code, error_message=code)
        except Exception as error:
            return docreader_pb2.ParseDocumentResponse(schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id, content_hash=hashlib.sha256(request.content).hexdigest(), mime_type=request.mime_type, parser_version=PARSER_VERSION, error_code="parser_error", error_message=str(error)[:500])
        stats = _stats_snapshot()
        _log_parse(request.filename, started, blocks, stats)
        return docreader_pb2.ParseDocumentResponse(
            schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
            content_hash=hashlib.sha256(request.content).hexdigest(), mime_type=request.mime_type,
            title=title or request.filename, language="und", parser_version=PARSER_VERSION, blocks=blocks,
            truncated=stats["truncated"], total_rows=stats["total_rows"], indexed_rows=stats["indexed_rows"],
            total_sheets=stats["total_sheets"], indexed_sheets=stats["indexed_sheets"],
            sheets=stats["sheets"], storage_mode=stats["storage_mode"],
            skipped_images=stats["skipped_images"], skipped_charts=stats["skipped_charts"],
            skipped_notes=stats["skipped_notes"],
        )

    def ParseDocumentStream(self, request_iterator, context):
        _stats_reset()
        started = time.monotonic()
        state, error_response = _receive_spool_upload(request_iterator)
        if error_response is not None:
            return error_response
        try:
            meta = state.meta
            try:
                blocks, title = parse_content(meta[1], meta[2], state.spool_path)
            except ValueError as error:
                code = str(error)
                return state.response(code, code)
            except Exception as error:
                return state.response("parser_error", str(error)[:500])
            stats = _stats_snapshot()
            _log_parse(meta[1], started, blocks, stats)
            return docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=meta[0], content_hash=state.hasher.hexdigest(),
                mime_type=meta[2], title=title or meta[1], language="und", parser_version=PARSER_VERSION, blocks=blocks,
                truncated=stats["truncated"], total_rows=stats["total_rows"], indexed_rows=stats["indexed_rows"],
                total_sheets=stats["total_sheets"], indexed_sheets=stats["indexed_sheets"],
                sheets=stats["sheets"], storage_mode=stats["storage_mode"],
                skipped_images=stats["skipped_images"], skipped_charts=stats["skipped_charts"],
                skipped_notes=stats["skipped_notes"],
            )
        finally:
            state.close()

    def ParseDocumentBlocks(self, request_iterator, context):
        started = time.monotonic()
        state, error_response = _receive_spool_upload(request_iterator)
        if error_response is not None:
            yield docreader_pb2.ParseDocumentEvent(summary=error_response)
            return
        meta = state.meta
        batches = queue.Queue(maxsize=4)
        cancelled = threading.Event()
        result = {}

        def emit(batch):
            if cancelled.is_set():
                raise RuntimeError("client disconnected")
            batches.put(("rows", batch))

        def emit_ocr(page):
            if cancelled.is_set():
                raise RuntimeError("client disconnected")
            batches.put(("ocr", page))

        def produce():
            # Stats are thread-local, so reset and snapshot inside this thread.
            _stats_reset()
            try:
                blocks, title = parse_content(
                    meta[1], meta[2], state.spool_path,
                    row_sink=emit, ocr_sink=emit_ocr if state.want_ocr else None,
                )
                result["blocks"] = blocks
                result["title"] = title
                result["stats"] = _stats_snapshot()
            except ValueError as error:
                result["error"] = (str(error), str(error))
            except Exception as error:  # noqa: BLE001 - surface parser failures to the client
                result["error"] = ("parser_error", str(error)[:500])
            finally:
                batches.put(("done", None))

        producer = threading.Thread(target=produce, name="parse-blocks", daemon=True)
        producer.start()
        try:
            while True:
                kind, payload = batches.get()
                if kind == "done":
                    break
                if not context.is_active():
                    cancelled.set()
                    continue
                if kind == "ocr":
                    yield docreader_pb2.ParseDocumentEvent(ocr_pages=[_ocr_page_message(payload)])
                else:
                    yield docreader_pb2.ParseDocumentEvent(table_rows=[_row_batch_message(payload)])
            producer.join()
            if "error" in result:
                code, message = result["error"]
                yield docreader_pb2.ParseDocumentEvent(summary=state.response(code, message))
                return
            blocks = result["blocks"]
            title = result["title"]
            stats = result["stats"]
            _log_parse(meta[1], started, blocks, stats)
            batch = max(1, DOCREADER_BLOCK_BATCH)
            for start in range(0, len(blocks), batch):
                yield docreader_pb2.ParseDocumentEvent(blocks=blocks[start:start + batch])
            yield docreader_pb2.ParseDocumentEvent(summary=docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=meta[0], content_hash=state.hasher.hexdigest(),
                mime_type=meta[2], title=title or meta[1], language="und", parser_version=PARSER_VERSION,
                truncated=stats["truncated"], total_rows=stats["total_rows"], indexed_rows=stats["indexed_rows"],
                total_sheets=stats["total_sheets"], indexed_sheets=stats["indexed_sheets"],
                sheets=stats["sheets"], storage_mode=stats["storage_mode"],
                skipped_images=stats["skipped_images"], skipped_charts=stats["skipped_charts"],
                skipped_notes=stats["skipped_notes"],
                skipped_ocr_pages=[_ocr_skip_message(item) for item in stats["skipped_ocr_pages"]],
            ))
        finally:
            cancelled.set()
            # Drain so a producer blocked on a full queue can observe the
            # cancellation and exit before the spool file is closed.
            while producer.is_alive():
                try:
                    batches.get(timeout=0.2)
                except queue.Empty:
                    continue
            state.close()


class HealthHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path in ("/healthz", "/readyz"):
            payload = ('{"status":"ok","mode":"m2-grpc","ocr":%s,"spool_ok":%s,"spool_dir":"%s",'
                       '"max_file_mb":%d,"spool_mb":%d,"spool_concurrency":%d}') % (
                "true" if RENDER_AVAILABLE else "false", "true" if SPOOL_READY else "false", SPOOL_DIR,
                MAX_FILE_BYTES // MIB, min(SPOOL_MAX_BYTES, _spool_capacity_bytes()) // MIB, SPOOL_CONCURRENCY,
            )
            payload = payload.encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
            return
        self.send_response(404)
        self.end_headers()

    def log_message(self, fmt, *args):
        print('{"level":"INFO","msg":"health_request"}', flush=True)


def serve():
    _validate_spool_budget()
    grpc_port = int(os.getenv("DOCREADER_GRPC_PORT", "50051"))
    health_port = int(os.getenv("DOCREADER_HEALTH_PORT", "8080"))
    server = grpc.server(
        futures.ThreadPoolExecutor(max_workers=4),
        options=[
            # Unary clients keep the original 128MiB envelope; streaming frames
            # are bounded by the client at 2MiB, so this does not increase the
            # streaming memory footprint.
            ("grpc.max_receive_message_length", 128 * 1024 * 1024),
            ("grpc.max_send_message_length", 128 * 1024 * 1024),
        ],
    )
    docreader_pb2_grpc.add_DocumentReaderServicer_to_server(Reader(), server)
    server.add_insecure_port(f"[::]:{grpc_port}")
    server.start()
    health = http.server.ThreadingHTTPServer(("0.0.0.0", health_port), HealthHandler)
    threading.Thread(target=health.serve_forever, daemon=True).start()
    server.wait_for_termination()


if __name__ == "__main__":
    serve()
