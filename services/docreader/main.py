import hashlib
import http.server
import json
import os
import queue
import sys
import tempfile
import threading
import time
from concurrent import futures

import grpc

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

from docreader_pkg.shared import (  # noqa: E402
    DOCREADER_BLOCK_BATCH,
    DPS_MIME,
    ET_MIME,
    MAX_FILE_BYTES,
    MIB,
    PARSER_VERSION,
    RENDER_AVAILABLE,
    SCHEMA_VERSION,
    SHEET_MIME,
    SLIDE_MIME,
    SUPPORTED_UPLOAD_IMAGE_MIMES,
    SPOOL_CONCURRENCY,
    SPOOL_DIR,
    SPOOL_MAX_BYTES,
    SPOOL_READY,
    SPOOL_SEMAPHORE,
    SPOOL_WAIT_SECONDS,
    WORD_MIME,
    WPS_MIME,
    _env_int,
    _spool_capacity_bytes,
    _spool_release,
    _spool_reserve,
    _stats_reset,
    _stats_snapshot,
    _validate_spool_budget,
    docreader_pb2,
    docreader_pb2_grpc,
)
from docreader_pkg.offline_ocr import (  # noqa: E402
    available_engines as offline_ocr_engines,
    offline_ocr_available,
    recognize_page_offline,
)
from docreader_pkg.office_parsers import parse_docx, parse_pptx, render_pptx_page  # noqa: E402
from docreader_pkg.pdf_parser import parse_pdf, render_pdf_page  # noqa: E402
from docreader_pkg.subprocess_worker import is_native_isolation_enabled  # noqa: E402
from docreader_pkg.table_parsers import (  # noqa: E402
    _ocr_page_message,
    _ocr_skip_message,
    _row_batch_message,
    parse_csv,
    parse_xlsx,
)
from docreader_pkg.text_parsers import (  # noqa: E402
    parse_html,
    parse_image,
    parse_markdown,
    parse_text,
    render_image_page,
)
from docreader_pkg.wps_parsers import parse_dps, parse_et, parse_wps, render_dps_page  # noqa: E402

PARSER_REGISTRY = {}
MIME_TO_EXT = {}
MIME_PARSER_REGISTRY = {}
RENDER_REGISTRY = {}
RENDER_MIME_TO_EXT = {}
MIME_RENDER_REGISTRY = {}
LEGACY_UNSUPPORTED_EXTS = frozenset({".xls", ".ppt"})
PRODUCER_DRAIN_TIMEOUT_SECONDS = 5.0
PARSE_TIMEOUT_SECONDS = max(1.0, float(_env_int("DOCREADER_PARSE_TIMEOUT_SECONDS", 300)))
MAX_STALLED_PRODUCERS = max(2, _env_int("DOCREADER_MAX_STALLED_PRODUCERS", max(4, SPOOL_CONCURRENCY * 2)))
_STALLED_LOCK = threading.Lock()
_STALLED_PRODUCERS = 0


def _stalled_producers_delta(delta):
    global _STALLED_PRODUCERS
    with _STALLED_LOCK:
        _STALLED_PRODUCERS = max(0, _STALLED_PRODUCERS + delta)
        return _STALLED_PRODUCERS


def _stalled_producers_count():
    with _STALLED_LOCK:
        return _STALLED_PRODUCERS


def _cleanup_orphaned_spool_files(spool_dir=None):
    target_dir = spool_dir or SPOOL_DIR
    if not target_dir or not os.path.isdir(target_dir):
        return 0
    removed = 0
    try:
        entries = os.listdir(target_dir)
    except OSError:
        return 0
    for name in entries:
        if not name.startswith("docreader-"):
            continue
        full_path = os.path.join(target_dir, name)
        try:
            if os.path.isfile(full_path) or os.path.islink(full_path):
                os.unlink(full_path)
                removed += 1
        except OSError:
            pass
    if removed:
        print(
            '{"level":"INFO","msg":"spool_orphans_cleaned","spool_dir":%s,"removed":%d}'
            % (json.dumps(target_dir), removed),
            flush=True,
        )
    return removed


def _normalize_ext(ext):
    cleaned = (ext or "").strip().lower()
    if cleaned and not cleaned.startswith("."):
        cleaned = "." + cleaned
    return cleaned


def _normalize_mime(mime_type):
    return (mime_type or "").split(";", 1)[0].strip().lower()


def register_parser(ext, fn, mime_types=()):
    """Register a parser callable for an extension and optional MIME types.

    Callables receive (source, filename, row_sink=None, ocr_sink=None) and
    return (blocks, title). External/future engines (e.g. MinerU, Docling,
    DeepDoc) can plug in or override formats without modifying parse_content.
    """
    key = _normalize_ext(ext)
    if not key:
        raise ValueError("extension is required")
    PARSER_REGISTRY[key] = fn
    for mime in mime_types:
        norm_mime = _normalize_mime(mime)
        if norm_mime:
            MIME_TO_EXT[norm_mime] = key
            MIME_PARSER_REGISTRY[norm_mime] = fn
    for norm_mime, mapped_ext in MIME_TO_EXT.items():
        if mapped_ext == key:
            MIME_PARSER_REGISTRY[norm_mime] = fn
    return fn


def get_parser(ext, mime_type=""):
    """Resolve a registered parser by file extension or fallback MIME type."""
    key = _normalize_ext(ext)
    if key and key in PARSER_REGISTRY:
        return PARSER_REGISTRY[key]
    norm_mime = _normalize_mime(mime_type)
    if norm_mime:
        mapped_ext = MIME_TO_EXT.get(norm_mime)
        if mapped_ext and mapped_ext in PARSER_REGISTRY:
            return PARSER_REGISTRY[mapped_ext]
        if norm_mime in MIME_PARSER_REGISTRY:
            return MIME_PARSER_REGISTRY[norm_mime]
        if norm_mime.startswith("text/"):
            return PARSER_REGISTRY.get(".txt")
    return None


def register_renderer(ext, fn, mime_types=()):
    """Register a single-page renderer callable for an extension and MIME types."""
    key = _normalize_ext(ext)
    if not key:
        raise ValueError("extension is required")
    RENDER_REGISTRY[key] = fn
    for mime in mime_types:
        norm_mime = _normalize_mime(mime)
        if norm_mime:
            RENDER_MIME_TO_EXT[norm_mime] = key
            MIME_RENDER_REGISTRY[norm_mime] = fn
    for norm_mime, mapped_ext in RENDER_MIME_TO_EXT.items():
        if mapped_ext == key:
            MIME_RENDER_REGISTRY[norm_mime] = fn
    return fn


def get_renderer(ext, mime_type=""):
    """Resolve a registered page renderer by file extension or fallback MIME type."""
    key = _normalize_ext(ext)
    if key and key in RENDER_REGISTRY:
        return RENDER_REGISTRY[key]
    norm_mime = _normalize_mime(mime_type)
    if norm_mime:
        mapped_ext = RENDER_MIME_TO_EXT.get(norm_mime)
        if mapped_ext and mapped_ext in RENDER_REGISTRY:
            return RENDER_REGISTRY[mapped_ext]
        if norm_mime in MIME_RENDER_REGISTRY:
            return MIME_RENDER_REGISTRY[norm_mime]
    return None


def _register_builtin_parsers():
    def _parse_img(source, filename="", row_sink=None, ocr_sink=None):
        return parse_image(source, ocr_sink=ocr_sink)

    def _parse_xlsx_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_xlsx(source, filename, row_sink=row_sink)

    def _parse_csv_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_csv(source, filename, row_sink=row_sink)

    def _parse_pptx_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_pptx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)

    def _parse_html_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_html(source, filename, ocr_sink=ocr_sink)

    def _parse_pdf_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_pdf(source, ocr_sink=ocr_sink, row_sink=row_sink)

    def _parse_docx_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_docx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)

    def _parse_wps_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_wps(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)

    def _parse_et_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_et(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)

    def _parse_dps_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_dps(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)

    def _parse_md_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_markdown(source, ocr_sink=ocr_sink)

    def _parse_txt_adapter(source, filename="", row_sink=None, ocr_sink=None):
        return parse_text(source)

    image_mimes = tuple(SUPPORTED_UPLOAD_IMAGE_MIMES) + ("image/x-ms-bmp",)
    for img_ext in (".png", ".jpg", ".jpeg", ".webp", ".bmp"):
        register_parser(img_ext, _parse_img, mime_types=image_mimes if img_ext == ".png" else ())
    register_parser(".xlsx", _parse_xlsx_adapter, mime_types=(SHEET_MIME,))
    register_parser(".csv", _parse_csv_adapter, mime_types=("text/csv", "application/csv"))
    register_parser(".pptx", _parse_pptx_adapter, mime_types=(SLIDE_MIME,))
    register_parser(".html", _parse_html_adapter, mime_types=("text/html", "application/xhtml+xml"))
    register_parser(".htm", _parse_html_adapter)
    register_parser(".pdf", _parse_pdf_adapter, mime_types=("application/pdf",))
    register_parser(".docx", _parse_docx_adapter, mime_types=(WORD_MIME,))
    register_parser(".wps", _parse_wps_adapter, mime_types=(WPS_MIME, "application/vnd.ms-works", "application/wps-office.wps"))
    register_parser(".et", _parse_et_adapter, mime_types=(ET_MIME, "application/et", "application/wps-office.et"))
    register_parser(".dps", _parse_dps_adapter, mime_types=(DPS_MIME, "application/dps", "application/wps-office.dps"))
    register_parser(".md", _parse_md_adapter, mime_types=("text/markdown", "text/x-markdown"))
    register_parser(".txt", _parse_txt_adapter)

    def _render_img(source, filename, target_page, purpose="preview"):
        return render_image_page(source, target_page)

    def _render_pdf(source, filename, target_page, purpose="preview"):
        return render_pdf_page(source, target_page, purpose=purpose)

    def _render_pptx(source, filename, target_page, purpose="preview"):
        return render_pptx_page(source, filename, target_page, purpose=purpose)

    def _render_dps(source, filename, target_page, purpose="preview"):
        return render_dps_page(source, filename, target_page, purpose=purpose)

    for img_ext in (".png", ".jpg", ".jpeg", ".webp", ".bmp"):
        register_renderer(img_ext, _render_img, mime_types=image_mimes if img_ext == ".png" else ())
    register_renderer(".pdf", _render_pdf, mime_types=("application/pdf",))
    register_renderer(".pptx", _render_pptx, mime_types=(SLIDE_MIME,))
    register_renderer(".dps", _render_dps, mime_types=(DPS_MIME, "application/dps", "application/wps-office.dps"))


_register_builtin_parsers()


def parse_content(filename, mime_type, source, row_sink=None, ocr_sink=None):
    ext = os.path.splitext((filename or "").strip().lower())[1]
    if ext in LEGACY_UNSUPPORTED_EXTS:
        raise ValueError("unsupported_legacy_office")
    parser = get_parser(ext, mime_type=mime_type)
    if parser is None:
        raise ValueError("unsupported_mime_type")
    return parser(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)


def render_page_content(filename, mime_type, source, target_page, purpose="preview"):
    ext = os.path.splitext((filename or "").strip().lower())[1]
    if ext in LEGACY_UNSUPPORTED_EXTS:
        raise ValueError("unsupported_legacy_office")
    renderer = get_renderer(ext, mime_type=mime_type)
    if renderer is None:
        raise ValueError("page_not_renderable")
    return renderer(source, filename, target_page, purpose=purpose)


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
        self._lock = threading.Lock()
        self.meta = None
        self.spool = None
        self.spool_path = ""
        self.hasher = hashlib.sha256()
        self.reserved = 0
        self.acquired = False
        self.want_ocr = False
        self.target_page = 0
        self.render_purpose = "preview"

    def response(self, code, message, version_id="", mime_type=""):
        return docreader_pb2.ParseDocumentResponse(
            schema_version=SCHEMA_VERSION,
            document_version_id=version_id or (self.meta[0] if self.meta else ""),
            content_hash=self.hasher.hexdigest(),
            mime_type=mime_type or (self.meta[2] if self.meta else ""),
            parser_version=PARSER_VERSION, error_code=code, error_message=message,
        )

    def release_slot(self):
        """Release the SPOOL_SEMAPHORE concurrency slot idempotently without
        unlinking the spool file (used when handing off a stalled producer)."""
        with self._lock:
            acquired = self.acquired
            self.acquired = False
        if acquired:
            SPOOL_SEMAPHORE.release()

    def close(self):
        with self._lock:
            spool = self.spool
            self.spool = None
            spool_path = self.spool_path
            self.spool_path = ""
            acquired = self.acquired
            self.acquired = False
            reserved = self.reserved
            self.reserved = 0
        if spool is not None:
            try:
                spool.close()
            except OSError:
                pass
        if spool_path:
            try:
                os.unlink(spool_path)
            except OSError:
                pass
        if acquired:
            SPOOL_SEMAPHORE.release()
        if reserved:
            _spool_release(reserved)


_SPOOL_WAITER_LIMIT = max(2, SPOOL_CONCURRENCY * 2)
_SPOOL_WAIT_SLOTS = threading.BoundedSemaphore(_SPOOL_WAITER_LIMIT)


def _grpc_max_workers():
    # Size the gRPC worker pool well above (SPOOL_CONCURRENCY + _SPOOL_WAITER_LIMIT)
    # so concurrent ParseDocumentBlocks uploads waiting on SPOOL_SEMAPHORE can
    # NEVER starve re-entrant RecognizePage calls made inside Go's onOCR callback.
    floor = max(16, SPOOL_CONCURRENCY * 4 + _SPOOL_WAITER_LIMIT + 4)
    raw = os.getenv("DOCREADER_GRPC_MAX_WORKERS", "").strip()
    if raw:
        try:
            return max(floor, int(raw))
        except ValueError:
            pass
    return floor


def _acquire_spool_slot(context=None):
    """Acquire a parse concurrency slot without pinning gRPC worker threads.

    Bounds concurrent waiters via _SPOOL_WAIT_SLOTS (fast-failing excess
    requests with parser_busy) and polls SPOOL_SEMAPHORE in short intervals so
    cancelled or expired RPCs release their wait slot promptly.
    """
    if not _SPOOL_WAIT_SLOTS.acquire(blocking=False):
        return False
    try:
        budget = float(SPOOL_WAIT_SECONDS)
        if context is not None and hasattr(context, "time_remaining"):
            try:
                remaining_rpc = context.time_remaining()
                if remaining_rpc is not None:
                    budget = min(budget, max(0.0, float(remaining_rpc)))
            except Exception:
                pass
        deadline = time.monotonic() + max(0.0, budget)
        while True:
            if context is not None and hasattr(context, "is_active"):
                try:
                    if not context.is_active():
                        return False
                except Exception:
                    pass
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return SPOOL_SEMAPHORE.acquire(blocking=False)
            if SPOOL_SEMAPHORE.acquire(timeout=min(0.25, remaining)):
                return True
    finally:
        _SPOOL_WAIT_SLOTS.release()


def _receive_spool_upload(request_iterator, context=None):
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
                state.target_page = int(getattr(frame, "target_page", 0) or 0)
                state.render_purpose = (getattr(frame, "render_purpose", "") or "preview").strip().lower()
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
                state.acquired = _acquire_spool_slot(context)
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


def _effective_parse_timeout(context):
    timeout = float(PARSE_TIMEOUT_SECONDS)
    if context is not None and hasattr(context, "time_remaining"):
        try:
            rem = context.time_remaining()
            if rem is not None and rem > 0:
                timeout = min(timeout, float(rem))
        except Exception:  # noqa: BLE001
            pass
    return max(0.05, timeout)


def _run_with_parse_timeout(filename, fn, context, *, on_release_slot, on_cleanup, timeout_error="document parse timed out"):
    """Execute a synchronous parse/render call in a daemon worker bounded by
    PARSE_TIMEOUT_SECONDS. On timeout, releases the concurrency slot promptly
    while deferring spool/memory cleanup until the background worker exits."""
    done = threading.Event()
    result = {}
    close_lock = threading.Lock()
    caller_done = False
    worker_done = False
    cleaned_up = False
    stalled = False

    def mark_done(is_caller, stalled_handoff=False):
        nonlocal caller_done, worker_done, cleaned_up, stalled
        should_cleanup = False
        should_release_slot = False
        stalled_logged = None
        with close_lock:
            if is_caller:
                caller_done = True
                if stalled_handoff and not worker_done and not stalled:
                    stalled = True
                    stalled_logged = _stalled_producers_delta(1)
                    should_release_slot = True
            else:
                worker_done = True
                if stalled:
                    stalled = False
                    _stalled_producers_delta(-1)
            if caller_done and worker_done and not cleaned_up:
                cleaned_up = True
                should_cleanup = True
        if stalled_logged is not None:
            print(
                '{"level":"WARN","msg":"parse_producer_stalled","filename":%s,"stalled_producers":%d}'
                % (json.dumps(filename), stalled_logged),
                flush=True,
            )
        if should_release_slot and on_release_slot is not None:
            on_release_slot()
        if should_cleanup and on_cleanup is not None:
            on_cleanup()

    def _run():
        _stats_reset()
        try:
            result["value"] = fn()
            result["stats"] = _stats_snapshot()
        except TimeoutError as error:
            result["error"] = ("parser_timeout", str(error)[:500])
        except ValueError as error:
            result["error"] = (str(error), str(error))
        except Exception as error:  # noqa: BLE001
            result["error"] = ("parser_error", str(error)[:500])
        finally:
            done.set()
            mark_done(is_caller=False)

    worker = threading.Thread(target=_run, name="parse-sync", daemon=True)
    try:
        worker.start()
    except Exception:
        if on_cleanup is not None:
            on_cleanup()
        raise

    deadline = time.monotonic() + _effective_parse_timeout(context)
    try:
        while not done.is_set():
            if context is not None and hasattr(context, "is_active") and not context.is_active():
                return None, None, ("cancelled", "client disconnected")
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None, None, ("parser_timeout", timeout_error)
            done.wait(timeout=min(0.1, remaining))
        worker.join(timeout=0.5)
        if "error" in result:
            return None, None, result["error"]
        return result["value"], result["stats"], None
    finally:
        mark_done(is_caller=True, stalled_handoff=worker.is_alive())


class Reader(docreader_pb2_grpc.DocumentReaderServicer):
    def ParseDocument(self, request, context):
        started = time.monotonic()
        if request.schema_version != "SourceObjectV1":
            return docreader_pb2.ParseDocumentResponse(schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id, error_code="schema_incompatible", error_message="unsupported source schema")
        content_len = len(request.content)
        if content_len > MAX_FILE_BYTES:
            return docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
                mime_type=request.mime_type, parser_version=PARSER_VERSION,
                error_code="file_too_large", error_message="file exceeds maximum size",
            )
        acquired = _acquire_spool_slot(context)
        if not acquired:
            return docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
                mime_type=request.mime_type, parser_version=PARSER_VERSION,
                error_code="parser_busy", error_message="too many concurrent parses",
            )
        reserved = content_len
        if reserved and not _spool_reserve(reserved):
            SPOOL_SEMAPHORE.release()
            return docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
                mime_type=request.mime_type, parser_version=PARSER_VERSION,
                error_code="parser_busy", error_message="parse spool is full",
            )

        res_lock = threading.Lock()
        slot_held = [True]
        bytes_held = [reserved]

        def _release_slot():
            with res_lock:
                should = slot_held[0]
                slot_held[0] = False
            if should:
                SPOOL_SEMAPHORE.release()

        def _cleanup():
            _release_slot()
            with res_lock:
                to_release = bytes_held[0]
                bytes_held[0] = 0
            if to_release:
                _spool_release(to_release)

        content_hash = hashlib.sha256(request.content).hexdigest()
        value, stats, error = _run_with_parse_timeout(
            request.filename,
            lambda: parse_content(request.filename, request.mime_type, request.content),
            context,
            on_release_slot=_release_slot,
            on_cleanup=_cleanup,
        )
        if error is not None:
            code, message = error
            return docreader_pb2.ParseDocumentResponse(
                schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
                content_hash=content_hash, mime_type=request.mime_type,
                parser_version=PARSER_VERSION, error_code=code, error_message=message,
            )
        blocks, title = value
        _log_parse(request.filename, started, blocks, stats)
        return docreader_pb2.ParseDocumentResponse(
            schema_version=SCHEMA_VERSION, document_version_id=request.document_version_id,
            content_hash=content_hash, mime_type=request.mime_type,
            title=title or request.filename, language="und", parser_version=PARSER_VERSION, blocks=blocks,
            truncated=stats["truncated"], total_rows=stats["total_rows"], indexed_rows=stats["indexed_rows"],
            total_sheets=stats["total_sheets"], indexed_sheets=stats["indexed_sheets"],
            sheets=stats["sheets"], storage_mode=stats["storage_mode"],
            skipped_images=stats["skipped_images"], skipped_charts=stats["skipped_charts"],
            skipped_notes=stats["skipped_notes"],
        )

    def ParseDocumentStream(self, request_iterator, context):
        started = time.monotonic()
        state, error_response = _receive_spool_upload(request_iterator, context)
        if error_response is not None:
            return error_response
        meta = state.meta
        value, stats, error = _run_with_parse_timeout(
            meta[1],
            lambda: parse_content(meta[1], meta[2], state.spool_path),
            context,
            on_release_slot=state.release_slot,
            on_cleanup=state.close,
        )
        if error is not None:
            code, message = error
            return state.response(code, message)
        blocks, title = value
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

    def ParseDocumentBlocks(self, request_iterator, context):
        started = time.monotonic()
        state, error_response = _receive_spool_upload(request_iterator, context)
        if error_response is not None:
            yield docreader_pb2.ParseDocumentEvent(summary=error_response)
            return
        meta = state.meta
        batches = queue.Queue(maxsize=4)
        cancelled = threading.Event()
        result = {}
        close_lock = threading.Lock()
        consumer_done = False
        producer_done = False
        state_closed = False
        producer_stalled = False

        def mark_done(is_consumer, stalled_handoff=False):
            nonlocal consumer_done, producer_done, state_closed, producer_stalled
            should_close = False
            should_release_slot = False
            stalled_logged = None
            with close_lock:
                if is_consumer:
                    consumer_done = True
                    if stalled_handoff and not producer_done and not producer_stalled:
                        producer_stalled = True
                        stalled_logged = _stalled_producers_delta(1)
                        should_release_slot = True
                else:
                    producer_done = True
                    if producer_stalled:
                        producer_stalled = False
                        _stalled_producers_delta(-1)
                if consumer_done and producer_done and not state_closed:
                    state_closed = True
                    should_close = True
            if stalled_logged is not None:
                print(
                    '{"level":"WARN","msg":"parse_producer_stalled","filename":%s,"stalled_producers":%d}'
                    % (json.dumps(meta[1]), stalled_logged),
                    flush=True,
                )
            if should_release_slot:
                state.release_slot()
            if should_close:
                state.close()

        def put_or_cancel(item):
            while True:
                if cancelled.is_set():
                    raise RuntimeError("client disconnected")
                try:
                    batches.put(item, timeout=0.2)
                    return
                except queue.Full:
                    continue

        def emit(batch):
            put_or_cancel(("rows", batch))

        def emit_ocr(page):
            put_or_cancel(("ocr", page))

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
            except TimeoutError as error:
                result["error"] = ("parser_timeout", str(error)[:500])
            except ValueError as error:
                result["error"] = (str(error), str(error))
            except Exception as error:  # noqa: BLE001 - surface parser failures to the client
                result["error"] = ("parser_error", str(error)[:500])
            finally:
                if not cancelled.is_set():
                    try:
                        batches.put(("done", None), timeout=0.5)
                    except queue.Full:
                        pass
                mark_done(is_consumer=False)

        producer = threading.Thread(target=produce, name="parse-blocks", daemon=True)
        try:
            producer.start()
        except Exception:
            state.close()
            raise
        parse_deadline = time.monotonic() + PARSE_TIMEOUT_SECONDS
        try:
            while True:
                if not context.is_active():
                    cancelled.set()
                    return
                if time.monotonic() >= parse_deadline:
                    cancelled.set()
                    yield docreader_pb2.ParseDocumentEvent(
                        summary=state.response("parser_timeout", "document parse timed out"),
                    )
                    return
                try:
                    kind, payload = batches.get(timeout=0.2)
                except queue.Empty:
                    if not producer.is_alive():
                        try:
                            kind, payload = batches.get_nowait()
                        except queue.Empty:
                            break
                    else:
                        continue
                if kind == "done":
                    break
                if kind == "ocr":
                    yield docreader_pb2.ParseDocumentEvent(ocr_pages=[_ocr_page_message(payload)])
                else:
                    yield docreader_pb2.ParseDocumentEvent(table_rows=[_row_batch_message(payload)])
            remaining_join = max(0.1, parse_deadline - time.monotonic())
            producer.join(timeout=remaining_join)
            if producer.is_alive():
                cancelled.set()
                yield docreader_pb2.ParseDocumentEvent(
                    summary=state.response("parser_timeout", "document parse timed out"),
                )
                return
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
            # Drain with a finite deadline so a stalled producer can never
            # wedge the gRPC worker thread indefinitely. If the producer is
            # still alive past the deadline, release the SPOOL_SEMAPHORE slot
            # (and record the stalled worker) so pathological files cannot
            # permanently starve new parses, while keeping the spool file
            # intact until the producer exits and finishes state.close().
            drain_deadline = time.monotonic() + PRODUCER_DRAIN_TIMEOUT_SECONDS
            while producer.is_alive() and time.monotonic() < drain_deadline:
                try:
                    batches.get(timeout=0.1)
                except queue.Empty:
                    continue
            if producer.is_alive():
                producer.join(timeout=0.1)
            mark_done(is_consumer=True, stalled_handoff=producer.is_alive())

    def RenderPage(self, request_iterator, context):
        state, error_response = _receive_spool_upload(request_iterator, context)
        if error_response is not None:
            return docreader_pb2.RenderPageResponse(
                error_code=error_response.error_code, error_message=error_response.error_message,
            )
        meta = state.meta
        purpose = state.render_purpose or "preview"
        if state.target_page < 1 or purpose not in ("preview", "ocr"):
            state.close()
            return docreader_pb2.RenderPageResponse(
                error_code="request_invalid",
                error_message="target_page >= 1 and valid render_purpose are required",
            )
        value, _, error = _run_with_parse_timeout(
            meta[1],
            lambda: render_page_content(
                meta[1], meta[2], state.spool_path, state.target_page, purpose=purpose,
            ),
            context,
            on_release_slot=state.release_slot,
            on_cleanup=state.close,
            timeout_error="document render timed out",
        )
        if error is not None:
            code, message = error
            return docreader_pb2.RenderPageResponse(error_code=code, error_message=message)
        total_pages, pages = value
        messages = [_ocr_page_message(item) for item in pages]
        return docreader_pb2.RenderPageResponse(
            total_pages=total_pages,
            page=messages[0] if messages else None,
            pages=messages,
        )

    def RecognizePage(self, request, context):
        try:
            timeout_sec = None
            if context is not None:
                rem = context.time_remaining()
                if rem is not None and rem > 0:
                    timeout_sec = min(float(rem), 300.0)
            text, used_engine, elapsed_ms = recognize_page_offline(
                request.content,
                engine=request.engine,
                languages=request.languages,
                timeout_sec=timeout_sec,
            )
            return docreader_pb2.RecognizePageResponse(
                text=text, engine=used_engine, elapsed_ms=elapsed_ms,
            )
        except TimeoutError as error:
            return docreader_pb2.RecognizePageResponse(
                error_code="ocr_timeout", error_message=str(error)[:500],
            )
        except ValueError as error:
            code = str(error).split(":", 1)[0].strip() or "ocr_error"
            return docreader_pb2.RecognizePageResponse(
                error_code=code, error_message=str(error)[:500],
            )
        except Exception as error:  # noqa: BLE001
            return docreader_pb2.RecognizePageResponse(
                error_code="ocr_error", error_message=str(error)[:500],
            )


class HealthHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path in ("/healthz", "/readyz"):
            spool_ok = bool(SPOOL_READY)
            stalled = _stalled_producers_count()
            is_readyz = self.path == "/readyz"
            if is_readyz:
                ready_ok = spool_ok and stalled < SPOOL_CONCURRENCY and stalled < MAX_STALLED_PRODUCERS
                status_code = 200 if ready_ok else 503
                status_text = "ok" if ready_ok else "not_ready"
            else:
                live_ok = stalled < MAX_STALLED_PRODUCERS
                status_code = 200 if live_ok else 503
                status_text = "ok" if live_ok else "unhealthy"
            payload_obj = {
                "status": status_text,
                "mode": "m2-grpc",
                "ocr": bool(RENDER_AVAILABLE),
                "offline_ocr": bool(offline_ocr_available()),
                "offline_ocr_engines": offline_ocr_engines(),
                "isolate_native_workers": bool(is_native_isolation_enabled()),
                "spool_ok": spool_ok,
                "spool_dir": SPOOL_DIR,
                "max_file_mb": MAX_FILE_BYTES // MIB,
                "spool_mb": min(SPOOL_MAX_BYTES, _spool_capacity_bytes()) // MIB,
                "spool_concurrency": SPOOL_CONCURRENCY,
                "stalled_producers": stalled,
            }
            payload = json.dumps(payload_obj, separators=(",", ":")).encode("utf-8")
            self.send_response(status_code)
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
    _cleanup_orphaned_spool_files()
    grpc_port = int(os.getenv("DOCREADER_GRPC_PORT", "50051"))
    health_port = int(os.getenv("DOCREADER_HEALTH_PORT", "8080"))
    server = grpc.server(
        futures.ThreadPoolExecutor(max_workers=_grpc_max_workers()),
        options=[
            # Unary clients keep the original 128MiB envelope; streaming frames
            # are bounded by the client at 2MiB, so this does not increase the
            # streaming memory footprint.
            ("grpc.max_receive_message_length", 128 * 1024 * 1024),
            ("grpc.max_send_message_length", 128 * 1024 * 1024),
            # Match the Go client's 30s keepalive pings with PermitWithoutStream
            # so headless-Service round_robin connections stay healthy without
            # triggering ENHANCE_YOUR_CALM / too_many_pings.
            ("grpc.keepalive_permit_without_calls", 1),
            ("grpc.http2.min_recv_ping_interval_without_data_ms", 15000),
            ("grpc.http2.max_pings_without_data", 0),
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
