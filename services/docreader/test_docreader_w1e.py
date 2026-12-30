#!/usr/bin/env python3
"""Regression tests for Wave 1-E docreader fixes (R5, S9, parser registry)."""

import http.client
import http.server
import io
import json
import os
import struct
import sys
import threading
import time
import unittest
import zipfile

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
_GEN = os.path.join(_HERE, "generated")
if os.path.isdir(_GEN) and _GEN not in sys.path:
    sys.path.insert(0, _GEN)
if os.path.isdir("/app/generated") and "/app/generated" not in sys.path:
    sys.path.insert(0, "/app/generated")

import main as docreader_main  # noqa: E402
from docreader_pkg import offline_ocr, shared  # noqa: E402


def _zip_bytes(parts):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, content in parts.items():
            zf.writestr(name, content)
    return buf.getvalue()


def _minimal_png():
    # Minimal valid 64x64 solid PNG built with stdlib zlib (no Pillow required).
    import zlib

    width, height = 64, 64

    def chunk(tag, data):
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)

    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    raw_rows = b"".join(b"\x00" + b"\x20\x60\xa0" * width for _ in range(height))
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(raw_rows)) + chunk(b"IEND", b"")


def _forge_zip_header_uncompressed_size(zip_blob, fake_size=16):
    """Rewrite uncompressed size fields in local + central headers to simulate a forged ZIP bomb."""
    data = bytearray(zip_blob)
    # Local file header signature PK\x03\x04: uncompressed size at offset +22 (4 bytes LE)
    pos = data.find(b"PK\x03\x04")
    assert pos >= 0
    struct.pack_into("<I", data, pos + 22, fake_size)
    # Central directory header signature PK\x01\x02: uncompressed size at offset +24 (4 bytes LE)
    cpos = data.find(b"PK\x01\x02")
    assert cpos >= 0
    struct.pack_into("<I", data, cpos + 24, fake_size)
    return bytes(data)


class DocreaderW1ERemediationTests(unittest.TestCase):
    def setUp(self):
        shared._stats_reset()

    def test_xml_rejects_doctype_and_entity_beyond_8kb_padding(self):
        padding = b"<!-- " + (b"A" * 10000) + b" -->\n"
        xxe_blob = b'<?xml version="1.0"?>\n' + padding + b'<!DOCTYPE foo [<!ENTITY x "boom">]><root>&x;</root>'
        with self.assertRaises(ValueError) as ctx:
            shared._xml(xxe_blob)
        self.assertEqual(str(ctx.exception), "document_too_complex")

    def test_xml_blocks_utf16_dtd_and_allows_benign_comments_and_cdata(self):
        # UTF-16LE and UTF-16BE DTD declarations must be blocked by Expat.
        dtd_xml = '<?xml version="1.0" encoding="UTF-16"?><!DOCTYPE foo [<!ENTITY x "boom">]><root>&x;</root>'
        for encoding in ("utf-16", "utf-16-le", "utf-16-be"):
            with self.assertRaises(ValueError) as ctx:
                shared._xml(dtd_xml.encode(encoding))
            self.assertEqual(str(ctx.exception), "document_too_complex", f"encoding={encoding}")

        # Benign XML comments and CDATA mentioning <!DOCTYPE / <!ENTITY must NOT false-positive.
        benign = (
            b'<?xml version="1.0" encoding="UTF-8"?>'
            b"<!-- <!DOCTYPE example> <!ENTITY safe> -->"
            b"<root><![CDATA[<!DOCTYPE literal> <!ENTITY literal>]]></root>"
        )
        root = shared._xml(benign)
        self.assertEqual(root.tag, "root")
        self.assertIn("<!DOCTYPE literal>", root.text or "")

        # Malformed XML translates ExpatError -> unsupported_corrupt_document.
        with self.assertRaises(ValueError) as bad_ctx:
            shared._xml(b"<root><unclosed></root>")
        self.assertEqual(str(bad_ctx.exception), "unsupported_corrupt_document")

    def test_xlsx_streaming_iterparse_blocks_dtd_via_open_xml_stream(self):
        # Sheet XML containing a UTF-16 DTD must be rejected during XLSX streaming parse.
        workbook_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
            'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
            '<sheets><sheet name="S1" sheetId="1" r:id="rId1"/></sheets></workbook>'
        )
        rels_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>'
            '</Relationships>'
        )
        evil_sheet = (
            '<?xml version="1.0" encoding="UTF-16"?>'
            '<!DOCTYPE worksheet [<!ENTITY x "boom">]>'
            '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">'
            '<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>&x;</t></is></c></row></sheetData>'
            '</worksheet>'
        ).encode("utf-16")
        xlsx = _zip_bytes({
            "xl/workbook.xml": workbook_xml,
            "xl/_rels/workbook.xml.rels": rels_xml,
            "xl/worksheets/sheet1.xml": evil_sheet,
        })
        with self.assertRaises(ValueError) as ctx:
            docreader_main.parse_content("evil.xlsx", shared.SHEET_MIME, xlsx)
        self.assertEqual(str(ctx.exception), "document_too_complex")

    def test_bounded_zip_stream_readline_and_corrupt_zlib_translation(self):
        import zlib

        small_zip = _zip_bytes({"word/document.xml": b"a\n"})
        prev_part = shared.MAX_PART_BYTES
        prev_archive = shared.MAX_ARCHIVE_BYTES
        prev_read = shared.MAX_READ_BYTES
        try:
            shared.MAX_PART_BYTES = 10
            shared.MAX_ARCHIVE_BYTES = 10
            shared.MAX_READ_BYTES = 10
            with shared._OoxmlArchive(small_zip) as archive:
                archive._zip.open = lambda _name: io.BytesIO(b"123456\n789012345\n")  # type: ignore[method-assign]
                with archive.open_stream("word/document.xml") as stream:
                    self.assertTrue(stream.readable())
                    self.assertEqual(stream.readline(), b"123456\n")
                    with self.assertRaises(ValueError) as ctx:
                        stream.readline()
                    self.assertEqual(str(ctx.exception), "document_too_complex")

            class _CorruptStream:
                def read(self, _size=-1):
                    raise zlib.error("Error -3 while decompressing data: invalid block type")

                def close(self):
                    pass

            with shared._OoxmlArchive(small_zip) as archive:
                archive._zip.open = lambda _name: _CorruptStream()  # type: ignore[method-assign]
                with archive.open_stream("word/document.xml") as stream:
                    with self.assertRaises(ValueError) as ctx:
                        stream.read(16)
                    self.assertEqual(str(ctx.exception), "unsupported_corrupt_document")
        finally:
            shared.MAX_PART_BYTES = prev_part
            shared.MAX_ARCHIVE_BYTES = prev_archive
            shared.MAX_READ_BYTES = prev_read

    def test_parse_docx_uses_hardened_read_xml_guard(self):
        padding = "<!-- " + ("B" * 10000) + " -->"
        malicious_doc = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            f"{padding}"
            '<!DOCTYPE w:document [<!ENTITY bomb "xxxx">]>'
            '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
            "<w:body><w:p><w:r><w:t>&bomb;</w:t></w:r></w:p></w:body></w:document>"
        )
        docx = _zip_bytes({"word/document.xml": malicious_doc})
        with self.assertRaises(ValueError) as ctx:
            docreader_main.parse_content(
                "xxe.docx",
                shared.WORD_MIME,
                docx,
            )
        self.assertEqual(str(ctx.exception), "document_too_complex")

    def test_ooxml_archive_enforces_actual_decompressed_bytes_on_forged_headers(self):
        # 1. Forged ZIP header file_size=16 on a larger compressed payload is rejected.
        raw_zip = _zip_bytes({"word/document.xml": b"A" * (32 * 1024)})
        forged = _forge_zip_header_uncompressed_size(raw_zip, fake_size=16)
        with shared._OoxmlArchive(forged) as archive:
            with self.assertRaises(ValueError):
                archive.read("word/document.xml")

        # 2. Even when the underlying ZIP stream emits far more decompressed bytes than
        # the declared header file_size=16, _BoundedZipStream enforces MAX_ARCHIVE_BYTES /
        # MAX_PART_BYTES on actual bytes read without buffering the full stream.
        small_zip = _zip_bytes({"word/document.xml": b"0123456789abcdef"})
        prev_part = shared.MAX_PART_BYTES
        prev_archive = shared.MAX_ARCHIVE_BYTES
        prev_read = shared.MAX_READ_BYTES
        class _CountingStream(io.BytesIO):
            def __init__(self, data):
                super().__init__(data)
                self.bytes_read = 0

            def read(self, size=-1):
                chunk = super().read(size)
                self.bytes_read += len(chunk)
                return chunk

        try:
            shared.MAX_PART_BYTES = 8 * 1024
            shared.MAX_ARCHIVE_BYTES = 8 * 1024
            shared.MAX_READ_BYTES = 8 * 1024

            with shared._OoxmlArchive(small_zip) as archive:
                bomb_stream = _CountingStream(b"X" * (64 * 1024))
                archive._zip.open = lambda _name: bomb_stream  # type: ignore[method-assign]
                with self.assertRaises(ValueError) as ctx:
                    archive.read("word/document.xml")
                self.assertEqual(str(ctx.exception), "document_too_complex")
                # Must stop right past the 8 KiB limit without decompressing all 64 KiB.
                self.assertLessEqual(bomb_stream.bytes_read, 8 * 1024 + 1)

            with shared._OoxmlArchive(small_zip) as archive:
                bomb_stream2 = _CountingStream(b"Y" * (64 * 1024))
                archive._zip.open = lambda _name: bomb_stream2  # type: ignore[method-assign]
                with self.assertRaises(ValueError) as ctx2:
                    with archive.open_stream("word/document.xml") as stream:
                        while stream.read(2048):
                            pass
                self.assertEqual(str(ctx2.exception), "document_too_complex")
                self.assertLessEqual(bomb_stream2.bytes_read, 8 * 1024 + 2048)
        finally:
            shared.MAX_PART_BYTES = prev_part
            shared.MAX_ARCHIVE_BYTES = prev_archive
            shared.MAX_READ_BYTES = prev_read

    def test_ole_dps_ocr_skip_does_not_crash_and_tracks_ocr_pages(self):
        from docreader_pkg import wps_parsers

        if not wps_parsers.OLEFILE_AVAILABLE:
            self.skipTest("olefile not installed in host python")
        from test_docreader_b42 import _build_legacy_ole_dps, _build_legacy_word_wps

        img = _minimal_png()
        dps_ole = _build_legacy_ole_dps([["封面标题"]], embedded_png=img)

        # Without ocr_sink: previously crashed with ImportError: _stats_add_ocr_skip!
        shared._stats_reset()
        blocks, _ = docreader_main.parse_content("deck.dps", shared.DPS_MIME, dps_ole, ocr_sink=None)
        stats = shared._stats_snapshot()
        self.assertTrue(any("封面标题" in b.text for b in blocks))
        self.assertEqual(stats["ocr_pages"], 0)
        self.assertEqual(len(stats["skipped_ocr_pages"]), 1)
        self.assertEqual(stats["skipped_ocr_pages"][0]["reason"], "ocr_not_requested")

        # With ocr_sink: increments _STATS.ocr_pages in _parse_ole_dps.
        shared._stats_reset()
        emitted = []
        docreader_main.parse_content("deck.dps", shared.DPS_MIME, dps_ole, ocr_sink=emitted.append)
        stats = shared._stats_snapshot()
        self.assertEqual(len(emitted), 1)
        self.assertEqual(stats["ocr_pages"], 1)

        # With ocr_sink on legacy .wps: increments _STATS.ocr_pages in _emit_ole_embedded_images.
        shared._stats_reset()
        wps_ole = _build_legacy_word_wps("公文正文内容", embedded_png=img)
        wps_emitted = []
        docreader_main.parse_content("doc.wps", shared.WPS_MIME, wps_ole, ocr_sink=wps_emitted.append)
        wps_stats = shared._stats_snapshot()
        self.assertEqual(len(wps_emitted), 1)
        self.assertEqual(wps_stats["ocr_pages"], 1)

    def test_max_pdf_pages_cap_truncates_large_pdf(self):
        from pypdf import PdfWriter

        writer = PdfWriter()
        for _ in range(7):
            writer.add_blank_page(width=200, height=200)
        buf = io.BytesIO()
        writer.write(buf)
        pdf_bytes = buf.getvalue()

        prev_cap = shared.MAX_PDF_PAGES
        prev_ocr_max = shared.OCR_MAX_PAGES
        try:
            shared.MAX_PDF_PAGES = 3
            shared.OCR_MAX_PAGES = 0
            shared._stats_reset()
            pages = []
            if shared.RENDER_AVAILABLE:
                docreader_main.parse_content("huge_scan.pdf", "application/pdf", pdf_bytes, ocr_sink=pages.append)
                stats = shared._stats_snapshot()
                self.assertEqual(len(pages), 3)
                self.assertTrue(stats["truncated"])
            else:
                with self.assertRaises(ValueError) as ctx:
                    docreader_main.parse_content("huge_scan.pdf", "application/pdf", pdf_bytes, ocr_sink=None)
                self.assertEqual(str(ctx.exception), "unsupported_scanned_pdf")
                stats = shared._stats_snapshot()
                self.assertTrue(stats["truncated"])
                self.assertEqual(len(stats["skipped_ocr_pages"]), 3)
        finally:
            shared.MAX_PDF_PAGES = prev_cap
            shared.OCR_MAX_PAGES = prev_ocr_max

    def test_rapidocr_inference_is_lock_serialized_and_respects_timeout(self):
        active = 0
        max_active = 0
        counter_lock = threading.Lock()
        release_slow = threading.Event()

        def fake_engine(payload):
            nonlocal active, max_active
            with counter_lock:
                active += 1
                max_active = max(max_active, active)
            try:
                if payload == b"slow":
                    release_slow.wait(timeout=2.0)
                else:
                    time.sleep(0.05)
                return [([[0, 0]], "HELLO OCR", 0.99)], None
            finally:
                with counter_lock:
                    active -= 1

        orig_installed = offline_ocr._rapidocr_installed
        orig_get = offline_ocr._get_rapidocr
        try:
            offline_ocr._rapidocr_installed = lambda: True
            offline_ocr._get_rapidocr = lambda: fake_engine

            # 1. Concurrent inference calls must be strictly serialized (max_active == 1).
            results = []
            errors = []

            def run_one():
                try:
                    results.append(offline_ocr._run_rapidocr(b"fast", timeout_sec=2.0))
                except Exception as exc:  # noqa: BLE001
                    errors.append(exc)

            threads = [threading.Thread(target=run_one) for _ in range(3)]
            for t in threads:
                t.start()
            for t in threads:
                t.join()
            self.assertEqual(errors, [])
            self.assertEqual(results, ["HELLO OCR", "HELLO OCR", "HELLO OCR"])
            self.assertEqual(max_active, 1)

            # 2. Slow inference exceeding timeout_sec raises TimeoutError("ocr_timeout") promptly.
            t0 = time.monotonic()
            with self.assertRaises(TimeoutError):
                offline_ocr._run_rapidocr(b"slow", timeout_sec=0.15)
            elapsed = time.monotonic() - t0
            self.assertLess(elapsed, 1.0)
        finally:
            release_slow.set()
            # Wait briefly so background thread releases _RAPIDOCR_INFER_LOCK cleanly.
            time.sleep(0.05)
            offline_ocr._rapidocr_installed = orig_installed
            offline_ocr._get_rapidocr = orig_get

    def test_rapidocr_releases_lock_if_worker_thread_start_fails(self):
        orig_installed = offline_ocr._rapidocr_installed
        orig_thread = offline_ocr.threading.Thread

        class _FailingThread:
            def __init__(self, *args, **kwargs):
                pass

            def start(self):
                raise RuntimeError("can't start new thread")

        try:
            offline_ocr._rapidocr_installed = lambda: True
            offline_ocr.threading.Thread = _FailingThread  # type: ignore[misc]
            with self.assertRaises(RuntimeError):
                offline_ocr._run_rapidocr(b"img", timeout_sec=1.0)
            # Lock must NOT remain stuck after Thread.start() fails.
            acquired = offline_ocr._RAPIDOCR_INFER_LOCK.acquire(blocking=False)
            self.assertTrue(acquired, "_RAPIDOCR_INFER_LOCK leaked when worker.start() raised")
            offline_ocr._RAPIDOCR_INFER_LOCK.release()
        finally:
            offline_ocr.threading.Thread = orig_thread
            offline_ocr._rapidocr_installed = orig_installed

    def test_readyz_returns_503_when_spool_not_ready(self):
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), docreader_main.HealthHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(srv.shutdown)
        self.addCleanup(srv.server_close)
        port = srv.server_address[1]

        prev_ready = docreader_main.SPOOL_READY
        try:
            docreader_main.SPOOL_READY = False
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
            conn.request("GET", "/readyz")
            resp = conn.getresponse()
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 503)
            self.assertEqual(body["status"], "not_ready")
            self.assertFalse(body["spool_ok"])

            conn.request("GET", "/healthz")
            resp_h = conn.getresponse()
            body_h = json.loads(resp_h.read().decode("utf-8"))
            self.assertEqual(resp_h.status, 200)
            self.assertEqual(body_h["status"], "ok")
            conn.close()
        finally:
            docreader_main.SPOOL_READY = prev_ready

    def test_parser_registry_allows_pluggable_external_parsers(self):
        def custom_mineru_parser(source, filename="", row_sink=None, ocr_sink=None):
            return [shared.block("mineru-1", "paragraph", f"custom:{filename}")], "MinerU Title"

        try:
            docreader_main.register_parser(".mineru", custom_mineru_parser, mime_types=("application/x-mineru",))
            self.assertIs(docreader_main.get_parser(".mineru"), custom_mineru_parser)
            self.assertIs(docreader_main.get_parser("MINERU"), custom_mineru_parser)
            self.assertIs(docreader_main.get_parser("", mime_type="application/x-mineru"), custom_mineru_parser)
            # MIME parameters like "; charset=utf-8" must be stripped cleanly.
            self.assertIs(
                docreader_main.get_parser("", mime_type="application/x-mineru; charset=utf-8"),
                custom_mineru_parser,
            )
            self.assertIs(
                docreader_main.get_parser("", mime_type="text/csv; charset=utf-8"),
                docreader_main.PARSER_REGISTRY[".csv"],
            )

            # Single-arg override of an existing extension also overrides its MIME resolution.
            orig_pdf = docreader_main.PARSER_REGISTRY[".pdf"]
            try:
                docreader_main.register_parser(".pdf", custom_mineru_parser)
                self.assertIs(docreader_main.get_parser("", mime_type="application/pdf"), custom_mineru_parser)
                self.assertIs(docreader_main.MIME_PARSER_REGISTRY["application/pdf"], custom_mineru_parser)
            finally:
                docreader_main.register_parser(".pdf", orig_pdf)

            # Filenames with trailing whitespace still reject legacy Office formats.
            with self.assertRaises(ValueError) as legacy_ctx:
                docreader_main.parse_content("legacy.xls ", "application/vnd.ms-excel", b"x")
            self.assertEqual(str(legacy_ctx.exception), "unsupported_legacy_office")

            blocks, title = docreader_main.parse_content("paper.mineru", "application/octet-stream", b"raw")
            self.assertEqual(title, "MinerU Title")
            self.assertEqual(len(blocks), 1)
            self.assertEqual(blocks[0].text, "custom:paper.mineru")
        finally:
            docreader_main.PARSER_REGISTRY.pop(".mineru", None)
            docreader_main.MIME_TO_EXT.pop("application/x-mineru", None)
            docreader_main.MIME_PARSER_REGISTRY.pop("application/x-mineru", None)

    def test_parse_document_blocks_cleanup_respects_finite_drain_deadline(self):
        unblock = threading.Event()
        orig_parse = docreader_main.parse_content
        orig_timeout = docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS

        class FakeContext:
            def __init__(self):
                self.calls = 0

            def is_active(self):
                self.calls += 1
                return False

        def hung_parser(filename, mime_type, source, row_sink=None, ocr_sink=None):
            if row_sink is not None:
                row_sink({
                    "sheet": "s",
                    "header": ["a"],
                    "column_types": ["string"],
                    "rows": [["1"]],
                    "row_start": 1,
                    "parsed_rows": 1,
                    "sheet_done": False,
                    "truncated": False,
                    "content_hash": "h",
                })
            # Simulate a stuck C/native parser ignoring cancellation.
            unblock.wait(timeout=3.0)
            return [], ""

        try:
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = 0.25
            docreader_main.parse_content = hung_parser
            reader = docreader_main.Reader()
            req = shared.docreader_pb2.ParseDocumentChunk(
                schema_version="SourceObjectV1",
                document_version_id="v1",
                filename="hang.txt",
                mime_type="text/plain",
                content=b"hello",
            )
            gen = reader.ParseDocumentBlocks(iter([req]), FakeContext())
            t0 = time.monotonic()
            gen.close()
            # Trigger generator start then early abort to run finally block!
            gen2 = reader.ParseDocumentBlocks(iter([req]), FakeContext())
            # Actually consume until client disconnect breaks/finishes or close early.
            # Yield won't happen since is_active()=False, so test closing after first queue item via close() on active stream:
            class DisconnectAfterFirstContext:
                def is_active(self):
                    return True

            gen3 = reader.ParseDocumentBlocks(iter([req]), DisconnectAfterFirstContext())
            t0 = time.monotonic()
            first = next(gen3)
            self.assertIsNotNone(first)
            gen3.close()  # Triggers finally with hung producer!
            elapsed = time.monotonic() - t0
            self.assertLess(elapsed, 1.5, f"cleanup loop hung for {elapsed:.2f}s")
            gen2.close()
        finally:
            unblock.set()
            time.sleep(0.05)
            docreader_main.parse_content = orig_parse
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = orig_timeout

    def test_parse_document_blocks_defers_spool_close_and_unblocks_full_queue_producer(self):
        unblock = threading.Event()
        producer_exited = threading.Event()
        spool_path_seen = []
        spool_existed_at_producer_end = []
        orig_parse = docreader_main.parse_content
        orig_timeout = docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS

        class ActiveCtx:
            def is_active(self):
                return True

        def sample_batch(idx):
            return {
                "sheet": "s",
                "header": ["a"],
                "column_types": ["string"],
                "rows": [[str(idx)]],
                "row_start": idx,
                "parsed_rows": idx,
                "sheet_done": False,
                "truncated": False,
                "content_hash": "h",
            }

        # 1. Producer blocked trying to fill queue > maxsize=4 must exit promptly on cancel (no deadlock).
        full_queue_exited = threading.Event()

        def flooding_parser(filename, mime_type, source, row_sink=None, ocr_sink=None):
            try:
                for i in range(1, 20):
                    row_sink(sample_batch(i))
            finally:
                full_queue_exited.set()
            return [], ""

        try:
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = 0.2
            docreader_main.parse_content = flooding_parser
            reader = docreader_main.Reader()
            req = shared.docreader_pb2.ParseDocumentChunk(
                schema_version="SourceObjectV1",
                document_version_id="v-flood",
                filename="flood.csv",
                mime_type="text/csv",
                content=b"a\n1\n",
            )
            gen = reader.ParseDocumentBlocks(iter([req]), ActiveCtx())
            next(gen)
            time.sleep(0.05)  # Let producer fill queue(maxsize=4) and block in put_or_cancel.
            gen.close()
            self.assertTrue(full_queue_exited.wait(timeout=1.5), "producer deadlocked on full queue after cancel")

            # 2. When drain times out while producer is still alive, spool file stays alive until
            # producer exits, and is deleted immediately once producer finishes.
            def slow_parser(filename, mime_type, source, row_sink=None, ocr_sink=None):
                spool_path_seen.append(source)
                row_sink(sample_batch(1))
                unblock.wait(timeout=3.0)
                spool_existed_at_producer_end.append(os.path.exists(source))
                producer_exited.set()
                return [], ""

            docreader_main.parse_content = slow_parser
            gen2 = reader.ParseDocumentBlocks(iter([req]), ActiveCtx())
            next(gen2)
            gen2.close()  # Drain times out (~0.2s); producer is still waiting on unblock.
            self.assertEqual(len(spool_path_seen), 1)
            self.assertTrue(
                os.path.exists(spool_path_seen[0]),
                "spool file was closed/deleted prematurely while producer was still running",
            )
            unblock.set()
            self.assertTrue(producer_exited.wait(timeout=2.0), "producer did not exit cleanly after unblock")
            # Wait briefly for producer's finally mark_done() to close & unlink spool.
            deadline = time.monotonic() + 1.0
            while os.path.exists(spool_path_seen[0]) and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(spool_existed_at_producer_end, [True])
            self.assertFalse(os.path.exists(spool_path_seen[0]), "spool file leaked after deferred producer exit")
        finally:
            unblock.set()
            docreader_main.parse_content = orig_parse
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = orig_timeout


if __name__ == "__main__":
    unittest.main(verbosity=2)
