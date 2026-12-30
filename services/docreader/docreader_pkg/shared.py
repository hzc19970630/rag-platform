import base64
import hashlib
import io
import os
import posixpath
import re
import sys
import tempfile
import threading
import zipfile
import zlib
from datetime import date, timedelta
from xml.etree import ElementTree
from xml.parsers import expat

try:
    # Pillow can run independently for image normalization; pypdfium2 handles PDF page rasterization.
    from PIL import Image  # type: ignore

    Image.MAX_IMAGE_PIXELS = 40_000_000
    PIL_AVAILABLE = True
except Exception:  # noqa: BLE001
    Image = None
    PIL_AVAILABLE = False

try:
    import pypdfium2  # type: ignore

    PDFIUM_AVAILABLE = True
except Exception:  # noqa: BLE001
    pypdfium2 = None
    PDFIUM_AVAILABLE = False

RENDER_AVAILABLE = PIL_AVAILABLE and PDFIUM_AVAILABLE

sys.path.insert(0, "/app/generated")
import docreader_pb2  # type: ignore
import docreader_pb2_grpc  # type: ignore

def _env_int(name, default):
    raw = os.getenv(name, "").strip()
    if not raw:
        return default
    try:
        return int(raw)
    except ValueError:
        return default


PARSER_VERSION = os.getenv("PARSER_VERSION", "docreader-b42-v1")
SCHEMA_VERSION = "NormalizedDocumentV1"

WORD_MIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
SHEET_MIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
SLIDE_MIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
WPS_MIME = "application/kswps"
ET_MIME = "application/kset"
DPS_MIME = "application/ksdps"

NS_W = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
NS_SML = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
NS_PML = "http://schemas.openxmlformats.org/presentationml/2006/main"
NS_DML = "http://schemas.openxmlformats.org/drawingml/2006/main"
NS_C = "http://schemas.openxmlformats.org/drawingml/2006/chart"
NS_XDR = "http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing"
NS_DGM = "http://schemas.openxmlformats.org/drawingml/2006/diagram"
NS_OFFICE_REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
NS_PKG_REL = "http://schemas.openxmlformats.org/package/2006/relationships"
NS_VML = "urn:schemas-microsoft-com:vml"

MIB = 1024 * 1024
MAX_FILE_BYTES = _env_int("DOCREADER_MAX_FILE_MB", 150) * MIB
MAX_ARCHIVE_ENTRIES = _env_int("DOCREADER_MAX_ARCHIVE_ENTRIES", 2048)
MAX_PART_BYTES = _env_int("DOCREADER_MAX_PART_BYTES", 64 * MIB)
MAX_STREAM_PART_BYTES = _env_int("DOCREADER_MAX_STREAM_PART_BYTES", 512 * MIB)
MAX_ARCHIVE_BYTES = _env_int("DOCREADER_MAX_ARCHIVE_BYTES", 2048 * MIB)
_STREAM_WORKSHEET_RE = re.compile(r"^xl/worksheets/[^/]+\.xml$", re.IGNORECASE)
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
MAX_PDF_PAGES = max(1, _env_int("DOCREADER_MAX_PDF_PAGES", 2000))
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
# B7a/B7b: pages without a text layer and non-decorative embedded media are
# prepared for the worker's vision model. 0 (or unset/empty) disables the
# per-document page/image cap so full-file OCR runs across every page; a
# positive integer caps per-document OCR emissions and reports extra pages.
OCR_MAX_PAGES = max(0, _env_int("OCR_MAX_PAGES", 0))
OCR_RENDER_DPI = _env_int("OCR_RENDER_DPI", 170)
OCR_PAGE_MAX_BYTES = _env_int("OCR_PAGE_MAX_BYTES", 1536 * 1024)
OCR_RENDER_MAX_EDGE = _env_int("OCR_RENDER_MAX_EDGE", 1600)
OCR_JPEG_QUALITIES = (80, 65, 50)


def _ocr_budget_remaining(budget):
    """Return True when another OCR page/image may be emitted under OCR_MAX_PAGES."""
    return bool(budget.get("unlimited")) or OCR_MAX_PAGES <= 0 or budget["rendered"] < OCR_MAX_PAGES
# B7a-2 chart textization bounds: one line per series, bounded points.
CHART_MAX_SERIES = _env_int("CHART_MAX_SERIES", 4)
CHART_MAX_POINTS = _env_int("CHART_MAX_POINTS", 12)
IMAGE_PNG_MIME = "image/png"
IMAGE_JPEG_MIME = "image/jpeg"
IMAGE_WEBP_MIME = "image/webp"
IMAGE_BMP_MIME = "image/bmp"
IMAGE_GIF_MIME = "image/gif"
IMAGE_TIFF_MIME = "image/tiff"
SUPPORTED_UPLOAD_IMAGE_MIMES = (IMAGE_PNG_MIME, IMAGE_JPEG_MIME, IMAGE_WEBP_MIME, IMAGE_BMP_MIME)
OCR_MIN_EMBEDDED_DIM = 32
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


def _stats_add_ocr_pages(count=0):
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + max(0, int(count))


def _stats_add_ocr_skip(page_number, reason):
    if not hasattr(_STATS, "skipped_ocr_pages"):
        _STATS.skipped_ocr_pages = []
    _STATS.skipped_ocr_pages.append({"page_number": int(page_number), "reason": str(reason)})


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


def _source_path(source):
    """Return a filesystem path string if source is backed by a file path, else None.

    Supports str, os.PathLike (e.g. pathlib.Path), and spool objects exposing `.path`.
    """
    if isinstance(source, (bytes, bytearray, memoryview, io.IOBase)):
        return None
    if isinstance(source, (str, os.PathLike)):
        return os.fspath(source)
    path_attr = getattr(source, "path", None)
    if isinstance(path_attr, (str, os.PathLike)):
        return os.fspath(path_attr)
    return None


def _source_bytes(source):
    if isinstance(source, (bytes, bytearray, memoryview)):
        return bytes(source)
    if isinstance(source, io.BytesIO):
        return source.getvalue()
    if hasattr(source, "read"):
        pos = source.tell() if hasattr(source, "tell") else None
        try:
            if hasattr(source, "seek"):
                source.seek(0)
            return source.read()
        finally:
            if pos is not None and hasattr(source, "seek"):
                try:
                    source.seek(pos)
                except OSError:
                    pass
    path = _source_path(source)
    if path is not None:
        with open(path, "rb") as handle:
            return handle.read()
    with open(source, "rb") as handle:
        return handle.read()


DATA_URI_IMAGE_RE = re.compile(
    r"^data:(image/(?:png|jpeg|jpg|webp|bmp|gif|tiff));base64,([A-Za-z0-9+/=\s]+)$",
    re.IGNORECASE,
)


def _image_mime(payload):
    if payload.startswith(b"\x89PNG\r\n\x1a\n"):
        return IMAGE_PNG_MIME
    if payload.startswith(b"\xff\xd8\xff"):
        return IMAGE_JPEG_MIME
    if len(payload) >= 12 and payload[:4] == b"RIFF" and payload[8:12] == b"WEBP":
        return IMAGE_WEBP_MIME
    if payload.startswith(b"BM"):
        return IMAGE_BMP_MIME
    if payload.startswith((b"GIF87a", b"GIF89a")):
        return IMAGE_GIF_MIME
    if payload.startswith((b"II*\x00", b"MM\x00*")):
        return IMAGE_TIFF_MIME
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
        if mime_type == IMAGE_BMP_MIME and len(payload) >= 26:
            return int.from_bytes(payload[18:22], "little", signed=True), abs(int.from_bytes(payload[22:26], "little", signed=True))
        if mime_type == IMAGE_GIF_MIME and len(payload) >= 10:
            return int.from_bytes(payload[6:8], "little"), int.from_bytes(payload[8:10], "little")
        if PIL_AVAILABLE and Image is not None:
            with Image.open(io.BytesIO(payload)) as opened:
                return opened.size
    except Exception:  # noqa: BLE001 - dimensions are advisory only
        pass
    return 0, 0


def _is_tiny_decorative_image(width, height):
    return width > 0 and height > 0 and width < OCR_MIN_EMBEDDED_DIM and height < OCR_MIN_EMBEDDED_DIM


def _decode_data_uri_image(uri, max_encoded_chars=4 * MIB):
    match = DATA_URI_IMAGE_RE.match((uri or "").strip())
    if not match or len(match.group(2)) > max_encoded_chars:
        return None
    cleaned = re.sub(r"\s+", "", match.group(2))
    try:
        raw = base64.b64decode(cleaned, validate=True)
    except Exception:  # noqa: BLE001
        return None
    try:
        _image_mime(raw)
        return raw
    except ValueError:
        return None


def _open_flattened_pil_image(payload, max_edge=0, preserve_grayscale=False):
    """Open an image via Pillow, composite transparency onto white, and clamp max edge."""
    try:
        with Image.open(io.BytesIO(payload)) as opened:
            opened.seek(0)
            if opened.mode in ("RGBA", "LA") or (opened.mode == "P" and "transparency" in opened.info):
                rgba = opened.convert("RGBA")
                image = Image.new("RGB", rgba.size, (255, 255, 255))
                image.paste(rgba, mask=rgba.split()[-1])
            elif preserve_grayscale and opened.mode in ("RGB", "L"):
                image = opened.copy()
            else:
                image = opened.convert("RGB")
    except Exception as error:  # noqa: BLE001
        raise ValueError("unsupported_corrupt_document") from error
    if max_edge > 0 and max(image.size) > max_edge:
        ratio = max_edge / float(max(image.size))
        image = image.resize(
            (max(1, int(image.width * ratio)), max(1, int(image.height * ratio))),
            Image.LANCZOS,
        )
    return image


def _prepare_vision_image(payload, max_bytes=OCR_PAGE_MAX_BYTES):
    mime_type = _image_mime(payload)
    width, height = _image_size(payload, mime_type)
    if (
        mime_type in (IMAGE_PNG_MIME, IMAGE_JPEG_MIME)
        and len(payload) <= max_bytes
        and (max(width, height) == 0 or max(width, height) <= OCR_RENDER_MAX_EDGE)
    ):
        return payload, mime_type, width, height
    if not PIL_AVAILABLE or Image is None:
        if len(payload) > max_bytes:
            raise ValueError("page_too_large")
        raise ValueError("unsupported_mime_type")
    image = _open_flattened_pil_image(payload, max_edge=OCR_RENDER_MAX_EDGE, preserve_grayscale=False)
    for scale in (1.0, 0.75, 0.55):
        candidate = image
        if scale < 1.0:
            candidate = image.resize((max(1, int(image.width * scale)), max(1, int(image.height * scale))), Image.LANCZOS)
        for quality in OCR_JPEG_QUALITIES:
            buf = io.BytesIO()
            candidate.save(buf, format="JPEG", quality=quality, optimize=True)
            encoded = buf.getvalue()
            if len(encoded) <= max_bytes:
                return encoded, IMAGE_JPEG_MIME, candidate.width, candidate.height
    raise ValueError("page_too_large")


def _new_ocr_budget(unlimited=False):
    return {
        "rendered": 0, "seen": set(), "seen_hashes": set(),
        "skipped": [], "skipped_images": 0, "unlimited": unlimited,
    }


def _emit_media_ocr(
    ocr_sink,
    budget,
    page_number,
    payload,
    reason,
    vision_mode,
    source_path="",
    heading_path="",
):
    """Prepare and emit an embedded/page image to ocr_sink within the OCR budget.

    Returns "emitted", "ignored" (duplicate or tiny icon), or "skipped"
    (budget exhausted, too large, decode failure, or ocr_sink missing).
    """
    if source_path and source_path in budget["seen"]:
        return "ignored"
    digest = hashlib.sha256(payload).hexdigest()
    if digest in budget["seen_hashes"]:
        if source_path:
            budget["seen"].add(source_path)
        return "ignored"
    if ocr_sink is None:
        budget["skipped_images"] += 1
        if page_number > 0:
            budget["skipped"].append({"page_number": page_number, "reason": "ocr_not_requested"})
        return "skipped"
    try:
        mime = _image_mime(payload)
        width, height = _image_size(payload, mime)
    except ValueError:
        budget["skipped_images"] += 1
        return "skipped"
    if reason not in ("image_slide", "image_document", "scanned_pdf", "mixed_pdf_layout") and _is_tiny_decorative_image(width, height):
        return "ignored"
    if not _ocr_budget_remaining(budget):
        budget["skipped_images"] += 1
        if page_number > 0:
            budget["skipped"].append({"page_number": page_number, "reason": "ocr_budget_exhausted"})
        return "skipped"
    try:
        prepared, out_mime, out_w, out_h = _prepare_vision_image(payload)
    except ValueError as err:
        budget["skipped_images"] += 1
        if page_number > 0:
            code = str(err) if str(err) == "page_too_large" else "render_failed"
            budget["skipped"].append({"page_number": page_number, "reason": code})
        return "skipped"
    if source_path:
        budget["seen"].add(source_path)
    budget["seen_hashes"].add(digest)
    ocr_sink({
        "page_number": page_number,
        "mime_type": out_mime,
        "content": prepared,
        "width": out_w,
        "height": out_h,
        "reason": reason,
        "vision_mode": vision_mode,
        "source_path": source_path,
        "heading_path": heading_path,
    })
    budget["rendered"] += 1
    return "emitted"


def _clean(value):
    return CONTROL_CHARS.sub("", value or "")


def _collapse(value):
    return WHITESPACE.sub(" ", _clean(value)).strip()


class _BoundedZipStream:
    """File-like wrapper enforcing real decompressed byte caps per part and archive."""

    def __init__(self, raw_stream, archive, part_limit, archive_limit, count_total=True):
        self._raw = raw_stream
        self._archive = archive
        self._part_limit = part_limit
        self._archive_limit = archive_limit
        self._count_total = count_total
        self._part_read = 0

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False

    def close(self):
        self._raw.close()

    def readable(self):
        return True

    def _remaining(self):
        remaining_part = self._part_limit - self._part_read
        if not self._count_total:
            return remaining_part
        remaining_total = self._archive_limit - self._archive._actual_read_total
        return min(remaining_part, remaining_total)

    def _account(self, n):
        self._part_read += n
        if self._count_total:
            self._archive._actual_read_total += n
        if self._part_read > self._part_limit or (
            self._count_total and self._archive._actual_read_total > self._archive_limit
        ):
            raise ValueError("document_too_complex")

    def _read_raw(self, n):
        try:
            return self._raw.read(n)
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, zlib.error) as error:
            raise ValueError("unsupported_corrupt_document") from error

    def _readline_raw(self, n):
        try:
            return self._raw.readline(n)
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, zlib.error) as error:
            raise ValueError("unsupported_corrupt_document") from error

    def read(self, size=-1):
        allowed = self._remaining()
        if allowed < 0:
            raise ValueError("document_too_complex")
        chunk_cap = 65536
        if size is None or size < 0:
            chunks = []
            while True:
                to_read = min(chunk_cap, allowed + 1)
                data = self._read_raw(to_read)
                if not data:
                    break
                n = len(data)
                self._account(n)
                allowed -= n
                chunks.append(data)
            return b"".join(chunks)
        if size == 0:
            return b""
        to_read = min(size, allowed + 1)
        data = self._read_raw(to_read)
        if not data:
            return data
        self._account(len(data))
        return data

    def readline(self, size=-1):
        allowed = self._remaining()
        if allowed < 0:
            raise ValueError("document_too_complex")
        if size == 0:
            return b""
        to_read = allowed + 1 if (size is None or size < 0) else min(size, allowed + 1)
        data = self._readline_raw(to_read)
        if not data:
            return data
        self._account(len(data))
        return data


class _SafeXMLStream:
    """Wraps a binary stream so every chunk is validated by Expat with DTD/entity
    handlers forbidden before bytes reach ElementTree.iterparse."""

    def __init__(self, stream):
        self._stream = stream
        self._parser = _new_safe_expat_parser()
        self._finished = False

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False

    def close(self):
        self._stream.close()

    def readable(self):
        return True

    def _feed(self, data):
        if self._finished:
            return
        try:
            if data:
                self._parser.Parse(data, False)
            else:
                self._finished = True
                self._parser.Parse(b"", True)
        except expat.ExpatError as error:
            raise ValueError("unsupported_corrupt_document") from error

    def read(self, size=-1):
        data = self._stream.read(size)
        self._feed(data)
        return data

    def readline(self, size=-1):
        data = self._stream.readline(size)
        self._feed(data)
        return data


def _is_streamable_worksheet_part(name):
    return bool(_STREAM_WORKSHEET_RE.match((name or "").lstrip("/")))


def _part_byte_limit(name, *, streaming=False):
    if streaming and _is_streamable_worksheet_part(name):
        return max(MAX_PART_BYTES, MAX_STREAM_PART_BYTES)
    return MAX_PART_BYTES


class _OoxmlArchive:
    def __init__(self, source):
        try:
            path = _source_path(source)
            if path is not None:
                self._zip = zipfile.ZipFile(path)
            elif isinstance(source, (bytes, bytearray, memoryview)):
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
            part_cap = _part_byte_limit(info.filename, streaming=True)
            if info.file_size > part_cap:
                raise ValueError("document_too_complex")
            if info.file_size > 0 and info.file_size > max(info.compress_size, 1) * MAX_COMPRESSION_RATIO:
                raise ValueError("document_too_complex")
            declared += info.file_size
        if declared > MAX_ARCHIVE_BYTES:
            raise ValueError("document_too_complex")
        self.names = {info.filename for info in infos}
        self._read_total = 0
        self._actual_read_total = 0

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
            if self._read_total > MAX_READ_BYTES or self._read_total > MAX_ARCHIVE_BYTES:
                raise ValueError("document_too_complex")
        try:
            raw = self._zip.open(name)
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, zlib.error) as error:
            raise ValueError("unsupported_corrupt_document") from error
        return _BoundedZipStream(
            raw,
            self,
            part_limit=_part_byte_limit(name, streaming=True),
            archive_limit=min(MAX_ARCHIVE_BYTES, MAX_READ_BYTES),
            count_total=count,
        )

    def read(self, name):
        if name not in self.names:
            raise ValueError("unsupported_corrupt_document")
        info = self._zip.getinfo(name)
        self._read_total += info.file_size
        if self._read_total > MAX_ARCHIVE_BYTES:
            raise ValueError("document_too_complex")
        try:
            with self._zip.open(name) as raw:
                with _BoundedZipStream(
                    raw,
                    self,
                    part_limit=MAX_PART_BYTES,
                    archive_limit=MAX_ARCHIVE_BYTES,
                    count_total=True,
                ) as bounded:
                    return bounded.read()
        except (zipfile.BadZipFile, zipfile.LargeZipFile, RuntimeError, OSError, EOFError, zlib.error) as error:
            raise ValueError("unsupported_corrupt_document") from error

    def open_xml_stream(self, name, count=True):
        return _SafeXMLStream(self.open_stream(name, count=count))

    def read_xml(self, name):
        return _xml(self.read(name))


def _forbid_xml_dtd(*_args):
    raise ValueError("document_too_complex")


def _new_safe_expat_parser():
    parser = expat.ParserCreate()
    parser.StartDoctypeDeclHandler = _forbid_xml_dtd
    parser.EntityDeclHandler = _forbid_xml_dtd
    parser.UnparsedEntityDeclHandler = _forbid_xml_dtd
    parser.ExternalEntityRefHandler = _forbid_xml_dtd
    max_depth = MAX_XML_DEPTH
    depth = [0]

    def _on_start(_name, _attrs):
        depth[0] += 1
        if depth[0] > max_depth:
            raise ValueError("document_too_complex")

    def _on_end(_name):
        if depth[0] > 0:
            depth[0] -= 1

    parser.StartElementHandler = _on_start
    parser.EndElementHandler = _on_end
    return parser


def _assert_no_xml_dtd(blob):
    parser = _new_safe_expat_parser()
    try:
        parser.Parse(blob, True)
    except expat.ExpatError as error:
        raise ValueError("unsupported_corrupt_document") from error


def _xml(blob):
    if isinstance(blob, (bytes, bytearray)) and blob.startswith(b"\xef\xbb\xbf"):
        blob = blob[3:]
    _assert_no_xml_dtd(blob)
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
