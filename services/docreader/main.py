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
    _STATS,
    _spool_capacity_bytes,
    _spool_release,
    _spool_reserve,
    _stats_reset,
    _stats_snapshot,
    _table_cell,
    _validate_spool_budget,
    block,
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
from docreader_pkg.table_parsers import (  # noqa: E402
    SheetRowSink,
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

def parse_content(filename, mime_type, source, row_sink=None, ocr_sink=None):
    lowered = filename.lower()
    mime_type = (mime_type or "").lower()
    if lowered.endswith(".xls") or lowered.endswith(".ppt"):
        raise ValueError("unsupported_legacy_office")
    if lowered.endswith((".png", ".jpg", ".jpeg", ".webp", ".bmp")) or mime_type in SUPPORTED_UPLOAD_IMAGE_MIMES or mime_type == "image/x-ms-bmp":
        return parse_image(source, ocr_sink=ocr_sink)
    if lowered.endswith(".xlsx") or mime_type == SHEET_MIME:
        return parse_xlsx(source, filename, row_sink=row_sink)
    if lowered.endswith(".csv") or mime_type in ("text/csv", "application/csv"):
        return parse_csv(source, filename, row_sink=row_sink)
    if lowered.endswith(".pptx") or mime_type == SLIDE_MIME:
        return parse_pptx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".html") or lowered.endswith(".htm") or mime_type in ("text/html", "application/xhtml+xml"):
        return parse_html(source, filename, ocr_sink=ocr_sink)
    if lowered.endswith(".pdf") or mime_type == "application/pdf":
        return parse_pdf(source, ocr_sink=ocr_sink, row_sink=row_sink)
    if lowered.endswith(".docx") or mime_type == WORD_MIME:
        return parse_docx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".wps") or mime_type in (WPS_MIME, "application/vnd.ms-works", "application/wps-office.wps"):
        return parse_wps(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".et") or mime_type in (ET_MIME, "application/et", "application/wps-office.et"):
        return parse_et(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".dps") or mime_type in (DPS_MIME, "application/dps", "application/wps-office.dps"):
        return parse_dps(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if lowered.endswith(".md") or mime_type in ("text/markdown", "text/x-markdown"):
        return parse_markdown(source, ocr_sink=ocr_sink)
    if lowered.endswith(".txt") or mime_type.startswith("text/"):
        return parse_text(source)
    raise ValueError("unsupported_mime_type")


def render_page_content(filename, mime_type, source, target_page, purpose="preview"):
    lowered = filename.lower()
    mime_type = (mime_type or "").lower()
    if lowered.endswith(".xls") or lowered.endswith(".ppt"):
        raise ValueError("unsupported_legacy_office")
    if lowered.endswith((".png", ".jpg", ".jpeg", ".webp", ".bmp")) or mime_type in SUPPORTED_UPLOAD_IMAGE_MIMES or mime_type == "image/x-ms-bmp":
        return render_image_page(source, target_page)
    if lowered.endswith(".pdf") or mime_type == "application/pdf":
        return render_pdf_page(source, target_page, purpose=purpose)
    if lowered.endswith(".pptx") or mime_type == SLIDE_MIME:
        return render_pptx_page(source, filename, target_page, purpose=purpose)
    if lowered.endswith(".dps") or mime_type in (DPS_MIME, "application/dps", "application/wps-office.dps"):
        return render_dps_page(source, filename, target_page, purpose=purpose)
    raise ValueError("page_not_renderable")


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

    def RenderPage(self, request_iterator, context):
        state, error_response = _receive_spool_upload(request_iterator)
        if error_response is not None:
            return docreader_pb2.RenderPageResponse(
                error_code=error_response.error_code, error_message=error_response.error_message,
            )
        try:
            meta = state.meta
            purpose = state.render_purpose or "preview"
            if state.target_page < 1 or purpose not in ("preview", "ocr"):
                return docreader_pb2.RenderPageResponse(
                    error_code="request_invalid",
                    error_message="target_page >= 1 and valid render_purpose are required",
                )
            _stats_reset()
            try:
                total_pages, pages = render_page_content(
                    meta[1], meta[2], state.spool_path, state.target_page, purpose=purpose,
                )
            except ValueError as error:
                code = str(error)
                return docreader_pb2.RenderPageResponse(error_code=code, error_message=code)
            except Exception as error:  # noqa: BLE001
                return docreader_pb2.RenderPageResponse(error_code="parser_error", error_message=str(error)[:500])
            messages = [_ocr_page_message(item) for item in pages]
            return docreader_pb2.RenderPageResponse(
                total_pages=total_pages,
                page=messages[0] if messages else None,
                pages=messages,
            )
        finally:
            state.close()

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
            engines_json = json.dumps(offline_ocr_engines())
            payload = ('{"status":"ok","mode":"m2-grpc","ocr":%s,"offline_ocr":%s,'
                       '"offline_ocr_engines":%s,"spool_ok":%s,"spool_dir":"%s",'
                       '"max_file_mb":%d,"spool_mb":%d,"spool_concurrency":%d}') % (
                "true" if RENDER_AVAILABLE else "false",
                "true" if offline_ocr_available() else "false",
                engines_json,
                "true" if SPOOL_READY else "false", SPOOL_DIR,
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
