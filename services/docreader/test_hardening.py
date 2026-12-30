#!/usr/bin/env python3
"""Regression & hardening tests for Wave 1-C docreader fixes."""

import ast
import io
import os
import sys
import tempfile
import threading
import time
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
if os.path.isdir("/app/generated") and "/app/generated" not in sys.path:
    sys.path.insert(0, "/app/generated")

from PIL import Image  # type: ignore
from pypdf import PdfReader, PdfWriter  # type: ignore

import main as docreader_main  # noqa: E402
from docreader_pkg import offline_ocr, shared, wps_parsers  # noqa: E402


def _text_pdf_from_stream(stream_bytes):
    objs = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
        b"<< /Length " + str(len(stream_bytes)).encode() + b" >>\nstream\n" + stream_bytes + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    buf = io.BytesIO()
    buf.write(b"%PDF-1.4\n")
    offs = [0]
    for i, obj in enumerate(objs, 1):
        offs.append(buf.tell())
        buf.write(f"{i} 0 obj\n".encode() + obj + b"\nendobj\n")
    xref = buf.tell()
    buf.write(f"xref\n0 {len(objs) + 1}\n0000000000 65535 f \n".encode())
    for off in offs[1:]:
        buf.write(f"{off:010d} 00000 n \n".encode())
    buf.write(f"trailer\n<< /Size {len(objs) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n".encode())
    return buf.getvalue()


class DocreaderHardeningTests(unittest.TestCase):
    def setUp(self):
        shared._stats_reset()

    def test_text_and_markdown_gb18030_decoding_and_replace_fallback(self):
        gbk_txt = "第一行：中文 GBK 编码文档\n第二行：测试系统正常解析\n".encode("gb18030")
        blocks, _ = docreader_main.parse_content("notes.txt", "text/plain", gbk_txt)
        self.assertEqual([b.text for b in blocks], ["第一行：中文 GBK 编码文档", "第二行：测试系统正常解析"])

        gbk_md = "# 中文标题\n\n正文内容：支持 GB18030 编码。\n".encode("gb18030")
        md_blocks, title = docreader_main.parse_content("doc.md", "text/markdown", gbk_md)
        self.assertEqual(title, "中文标题")
        self.assertEqual([b.text for b in md_blocks], ["中文标题", "正文内容：支持 GB18030 编码。"])

        # Arbitrary invalid bytes neither UTF-8 nor valid GB18030 fall back cleanly without raising.
        garbled = b"prefix \xff\xfe\x80\xff suffix\n"
        fb_blocks, _ = docreader_main.parse_content("raw.txt", "text/plain", garbled)
        self.assertEqual(len(fb_blocks), 1)
        self.assertIn("prefix", fb_blocks[0].text)
        self.assertIn("suffix", fb_blocks[0].text)

        # UTF-16 BOM text files (common on Windows Notepad) decode cleanly.
        utf16_txt = "UTF16 第一行\nSecond Line\n".encode("utf-16")
        u16_blocks, _ = docreader_main.parse_content("win.txt", "text/plain", utf16_txt)
        self.assertEqual([b.text for b in u16_blocks], ["UTF16 第一行", "Second Line"])

    def test_health_handler_escapes_backslashes_in_spool_dir(self):
        import json as _json
        import urllib.request

        prev_dir = docreader_main.SPOOL_DIR
        server = docreader_main.http.server.ThreadingHTTPServer(("127.0.0.1", 0), docreader_main.HealthHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            docreader_main.SPOOL_DIR = r"C:\Temp\docreader\spool"
            port = server.server_address[1]
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=3) as resp:
                body = _json.loads(resp.read().decode("utf-8"))
            self.assertEqual(body["status"], "ok")
            self.assertEqual(body["spool_dir"], r"C:\Temp\docreader\spool")
        finally:
            docreader_main.SPOOL_DIR = prev_dir
            server.shutdown()
            server.server_close()
            thread.join(timeout=3)

    def test_text_and_markdown_enforce_max_total_blocks_and_max_block_chars(self):
        prev_blocks = shared.MAX_TOTAL_BLOCKS
        prev_chars = shared.MAX_BLOCK_CHARS
        try:
            shared.MAX_TOTAL_BLOCKS = 3
            shared.MAX_BLOCK_CHARS = 12

            # parse_text: caps blocks and chars, records truncation in _STATS.
            shared._stats_reset()
            raw_txt = ("A" * 30 + "\nline2\nline3\nline4\nline5\n").encode("utf-8")
            blocks, _ = docreader_main.parse_content("big.txt", "text/plain", raw_txt)
            stats = shared._stats_snapshot()
            self.assertEqual(len(blocks), 3)
            self.assertEqual(len(blocks[0].text), 12)
            self.assertTrue(stats["truncated"])

            # parse_markdown: caps blocks and chars across headings, fences, paragraphs.
            shared._stats_reset()
            raw_md = ("# " + ("H" * 30) + "\n\n" + ("B" * 25) + "\n\nline3\n\nline4\n").encode("utf-8")
            md_blocks, md_title = docreader_main.parse_content("big.md", "text/markdown", raw_md)
            md_stats = shared._stats_snapshot()
            self.assertEqual(len(md_blocks), 3)
            self.assertEqual(len(md_title), 12)
            self.assertEqual(len(md_blocks[1].text), 12)
            self.assertTrue(md_stats["truncated"])
        finally:
            shared.MAX_TOTAL_BLOCKS = prev_blocks
            shared.MAX_BLOCK_CHARS = prev_chars

    def test_unary_parse_document_enforces_max_file_bytes_and_semaphore(self):
        reader = docreader_main.Reader()
        prev_max = docreader_main.MAX_FILE_BYTES
        prev_wait = docreader_main.SPOOL_WAIT_SECONDS
        try:
            docreader_main.MAX_FILE_BYTES = 16
            oversized_req = shared.docreader_pb2.ParseDocumentRequest(
                schema_version="SourceObjectV1",
                document_version_id="v-big",
                filename="big.txt",
                mime_type="text/plain",
                content=b"X" * 32,
            )
            resp = reader.ParseDocument(oversized_req, None)
            self.assertEqual(resp.error_code, "file_too_large")

            # Exhaust SPOOL_SEMAPHORE -> unary ParseDocument must return parser_busy.
            docreader_main.MAX_FILE_BYTES = 1024
            docreader_main.SPOOL_WAIT_SECONDS = 0.05
            held = []
            while docreader_main.SPOOL_SEMAPHORE.acquire(blocking=False):
                held.append(True)
            try:
                ok_req = shared.docreader_pb2.ParseDocumentRequest(
                    schema_version="SourceObjectV1",
                    document_version_id="v-busy",
                    filename="ok.txt",
                    mime_type="text/plain",
                    content=b"hello world",
                )
                busy_resp = reader.ParseDocument(ok_req, None)
                self.assertEqual(busy_resp.error_code, "parser_busy")
            finally:
                for _ in held:
                    docreader_main.SPOOL_SEMAPHORE.release()

            # Once semaphore is free, unary ParseDocument succeeds and releases its slot.
            ok_resp = reader.ParseDocument(ok_req, None)
            self.assertEqual(ok_resp.error_code, "")
            self.assertEqual(len(ok_resp.blocks), 1)
            self.assertEqual(ok_resp.blocks[0].text, "hello world")
            # Confirm all slots are back.
            reacquired = []
            while docreader_main.SPOOL_SEMAPHORE.acquire(blocking=False):
                reacquired.append(True)
            for _ in reacquired:
                docreader_main.SPOOL_SEMAPHORE.release()
            self.assertEqual(len(reacquired), docreader_main.SPOOL_CONCURRENCY)
        finally:
            docreader_main.MAX_FILE_BYTES = prev_max
            docreader_main.SPOOL_WAIT_SECONDS = prev_wait

    def test_stalled_producers_do_not_starve_spool_semaphore_and_respect_parse_timeout(self):
        unblock = threading.Event()
        exited = []
        exited_lock = threading.Lock()
        orig_parse = docreader_main.parse_content
        orig_drain = docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS
        orig_parse_timeout = docreader_main.PARSE_TIMEOUT_SECONDS

        class ActiveCtx:
            def is_active(self):
                return True

        def stuck_pdf(filename, mime_type, source, row_sink=None, ocr_sink=None):
            unblock.wait(timeout=4.0)
            with exited_lock:
                exited.append(filename)
            return [], ""

        try:
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = 0.1
            docreader_main.PARSE_TIMEOUT_SECONDS = 0.2
            docreader_main.parse_content = stuck_pdf
            reader = docreader_main.Reader()

            # Trigger SPOOL_CONCURRENCY stalled parses sequentially (e.g. 2 pathological PDFs).
            for idx in range(docreader_main.SPOOL_CONCURRENCY):
                req = shared.docreader_pb2.ParseDocumentChunk(
                    schema_version="SourceObjectV1",
                    document_version_id=f"v-stuck-{idx}",
                    filename=f"stuck-{idx}.pdf",
                    mime_type="application/pdf",
                    content=b"%PDF-1.4\n",
                )
                events = list(reader.ParseDocumentBlocks(iter([req]), ActiveCtx()))
                self.assertEqual(len(events), 1)
                self.assertEqual(events[0].summary.error_code, "parser_timeout")

            # Server must NOT be wedged! A healthy third parse must acquire a slot immediately.
            docreader_main.parse_content = orig_parse
            docreader_main.PARSE_TIMEOUT_SECONDS = 5.0
            good_req = shared.docreader_pb2.ParseDocumentChunk(
                schema_version="SourceObjectV1",
                document_version_id="v-good",
                filename="good.txt",
                mime_type="text/plain",
                content=b"healthy content",
            )
            good_events = list(reader.ParseDocumentBlocks(iter([good_req]), ActiveCtx()))
            self.assertEqual(good_events[-1].summary.error_code, "")
            self.assertTrue(any(b.text == "healthy content" for ev in good_events for b in ev.blocks))
        finally:
            unblock.set()
            deadline = time.monotonic() + 2.0
            while docreader_main._stalled_producers_count() > 0 and time.monotonic() < deadline:
                time.sleep(0.02)
            docreader_main.parse_content = orig_parse
            docreader_main.PRODUCER_DRAIN_TIMEOUT_SECONDS = orig_drain
            docreader_main.PARSE_TIMEOUT_SECONDS = orig_parse_timeout
        self.assertEqual(docreader_main._stalled_producers_count(), 0)

    def test_cleanup_orphaned_spool_files_only_removes_docreader_prefixes(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            orphan1 = os.path.join(tmpdir, "docreader-abc123")
            orphan2 = os.path.join(tmpdir, "docreader-xyz999")
            keep = os.path.join(tmpdir, "other-app.tmp")
            keep_dir = os.path.join(tmpdir, "docreader-dir")
            for p in (orphan1, orphan2, keep):
                with open(p, "wb") as f:
                    f.write(b"data")
            os.mkdir(keep_dir)

            removed = docreader_main._cleanup_orphaned_spool_files(tmpdir)
            self.assertEqual(removed, 2)
            self.assertFalse(os.path.exists(orphan1))
            self.assertFalse(os.path.exists(orphan2))
            self.assertTrue(os.path.exists(keep))
            self.assertTrue(os.path.isdir(keep_dir))

    def test_read_ole_stream_enforces_max_bytes_on_actual_read(self):
        class ForgedSizeOle:
            def exists(self, name):
                return name == "WordDocument"

            def get_size(self, name):
                return 8  # Forged tiny header size

            def openstream(self, name):
                return io.BytesIO(b"A" * 64)

        with self.assertRaises(ValueError) as ctx:
            wps_parsers._read_ole_stream(ForgedSizeOle(), "WordDocument", max_bytes=16)
        self.assertEqual(str(ctx.exception), "document_too_complex")

        class ExactSizeOle:
            def exists(self, name):
                return name == "WordDocument"

            def get_size(self, name):
                return 16

            def openstream(self, name):
                return io.BytesIO(b"B" * 16)

        self.assertEqual(wps_parsers._read_ole_stream(ExactSizeOle(), "WordDocument", max_bytes=16), b"B" * 16)

    def test_scanned_pdf_with_tiny_watermark_and_large_image_triggers_ocr(self):
        # 1. Tiny watermark ("- 1 -") + large embedded 400x600 scan image -> triggers scanned_pdf OCR!
        watermark_pdf = _text_pdf_from_stream(b"BT /F1 10 Tf 1 0 0 1 280 20 Tm (- 1 -) Tj ET")
        img_pdf_buf = io.BytesIO()
        Image.new("RGB", (400, 600), (240, 240, 240)).save(img_pdf_buf, format="PDF", resolution=100)
        writer = PdfWriter()
        p = writer.add_page(PdfReader(io.BytesIO(watermark_pdf)).pages[0])
        p.merge_page(PdfReader(io.BytesIO(img_pdf_buf.getvalue())).pages[0])
        merged_buf = io.BytesIO()
        writer.write(merged_buf)

        pages = []
        blocks, _ = docreader_main.parse_content(
            "scanned_watermarked.pdf", "application/pdf", merged_buf.getvalue(), ocr_sink=pages.append,
        )
        self.assertEqual(blocks, [])
        self.assertEqual(len(pages), 1)
        self.assertEqual(pages[0]["reason"], "scanned_pdf")
        self.assertEqual(pages[0]["vision_mode"], "ocr")

        # 2. Pure digital page with short text ("Chapter 1") and NO embedded image must NOT trigger OCR.
        shared._stats_reset()
        digital_short = _text_pdf_from_stream(b"BT /F1 18 Tf 1 0 0 1 72 720 Tm (Chapter 1) Tj ET")
        digital_pages = []
        digital_blocks, _ = docreader_main.parse_content(
            "chapter.pdf", "application/pdf", digital_short, ocr_sink=digital_pages.append,
        )
        self.assertEqual(digital_pages, [])
        self.assertTrue(any("Chapter 1" in b.text for b in digital_blocks))

    def test_rapidocr_reading_order_sort_and_timeout_lock_recovery(self):
        # 1. Reading-order sort: top-to-bottom, left-to-right (even with slight y-skew on same line).
        unsorted_boxes = [
            ([[20, 80], [120, 80], [120, 100], [20, 100]], "Row2-Left", 0.99),
            ([[160, 10], [260, 10], [260, 30], [160, 30]], "Row1-Right", 0.98),
            ([[20, 13], [120, 13], [120, 33], [20, 33]], "Row1-Left", 0.99),
            ([[160, 82], [260, 82], [260, 102], [160, 102]], "Row2-Right", 0.97),
        ]
        ordered = offline_ocr._sort_rapidocr_lines(unsorted_boxes)
        self.assertEqual(ordered, ["Row1-Left", "Row1-Right", "Row2-Left", "Row2-Right"])

        # 2. Timeout recovery: call 1 times out while worker holds lock, call 2 times out cleanly
        #    without deadlocking, and once worker exits, call 3 acquires lock and succeeds.
        release_slow = threading.Event()

        def fake_engine(payload):
            if payload == b"slow":
                release_slow.wait(timeout=2.0)
                return [([[0, 0]], "SLOW", 0.9)], None
            return unsorted_boxes, None

        orig_installed = offline_ocr._rapidocr_installed
        orig_get = offline_ocr._get_rapidocr
        try:
            offline_ocr._rapidocr_installed = lambda: True
            offline_ocr._get_rapidocr = lambda: fake_engine

            with self.assertRaises(TimeoutError):
                offline_ocr._run_rapidocr(b"slow", timeout_sec=0.12)

            # Second call while first worker is still running must respect its timeout promptly.
            t0 = time.monotonic()
            with self.assertRaises(TimeoutError):
                offline_ocr._run_rapidocr(b"fast", timeout_sec=0.12)
            self.assertLess(time.monotonic() - t0, 0.8)

            # Release slow worker -> lock is released cleanly -> next call succeeds with sorted text!
            release_slow.set()
            text = offline_ocr._run_rapidocr(b"fast", timeout_sec=1.5)
            self.assertEqual(text, "Row1-Left\nRow1-Right\nRow2-Left\nRow2-Right")
        finally:
            release_slow.set()
            time.sleep(0.05)
            offline_ocr._rapidocr_installed = orig_installed
            offline_ocr._get_rapidocr = orig_get

    def test_no_unused_dead_imports_in_docreader_sources(self):
        # Intentional re-exports or availability probes allowed by module design.
        allowed_reexports = {
            ("shared.py", "pypdfium2"),
            ("shared.py", "docreader_pb2_grpc"),
            ("offline_ocr.py", "rapidocr_onnxruntime"),
        }
        targets = [os.path.join(_HERE, "main.py")]
        pkg_dir = os.path.join(_HERE, "docreader_pkg")
        for fname in sorted(os.listdir(pkg_dir)):
            if fname.endswith(".py"):
                targets.append(os.path.join(pkg_dir, fname))

        for path in targets:
            with open(path, "r", encoding="utf-8") as fh:
                tree = ast.parse(fh.read(), filename=path)
            used = set()
            for node in ast.walk(tree):
                if isinstance(node, ast.Name) and isinstance(node.ctx, ast.Load):
                    used.add(node.id)
            base = os.path.basename(path)
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    for alias in node.names:
                        bound = alias.asname or alias.name.split(".")[0]
                        if (base, bound) not in allowed_reexports:
                            self.assertIn(bound, used, f"unused import '{bound}' in {base}:{node.lineno}")
                elif isinstance(node, ast.ImportFrom):
                    for alias in node.names:
                        if alias.name == "*":
                            continue
                        bound = alias.asname or alias.name
                        if (base, bound) not in allowed_reexports:
                            self.assertIn(bound, used, f"unused import '{bound}' in {base}:{node.lineno}")


if __name__ == "__main__":
    unittest.main(verbosity=2)
