#!/usr/bin/env python3
"""Regression & hardening tests for Wave 1-C docreader fixes."""

import ast
import io
import os
import pathlib
import signal
import struct
import sys
import tempfile
import threading
import time
import unittest
import zipfile

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
if os.path.isdir("/app/generated") and "/app/generated" not in sys.path:
    sys.path.insert(0, "/app/generated")

from PIL import Image  # type: ignore
from pypdf import PdfReader, PdfWriter  # type: ignore

import main as docreader_main  # noqa: E402
from docreader_pkg import offline_ocr, pdf_parser, shared, subprocess_worker, wps_parsers  # noqa: E402


def _worker_echo_ok(payload):
    return {"pid": os.getpid()}, payload


def _worker_sigsegv():
    os.kill(os.getpid(), signal.SIGSEGV)
    return {}, b""


def _worker_oom_exit():
    os._exit(137)


def _worker_hang_ignore_sigterm(pid_file):
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    with open(pid_file, "w", encoding="utf-8") as fh:
        fh.write(str(os.getpid()))
    time.sleep(60.0)
    return {}, b""


def _worker_oversized_payload(size):
    return {"size": size}, b"X" * size


def _worker_report_rlimits():
    import resource

    return {
        "pid": os.getpid(),
        "as": list(resource.getrlimit(resource.RLIMIT_AS)),
        "cpu": list(resource.getrlimit(resource.RLIMIT_CPU)),
        "fsize": list(resource.getrlimit(resource.RLIMIT_FSIZE)),
    }, b"ok"


def _worker_raise_value_error(msg):
    raise ValueError(msg)


def _worker_report_hardened_env():
    return {
        "pid": os.getpid(),
        "malloc_arena_max": os.environ.get("MALLOC_ARENA_MAX", ""),
        "omp_num_threads": os.environ.get("OMP_NUM_THREADS", ""),
    }, b"env-ok"


def _worker_slow_atexit_ok(payload):
    import atexit as _atexit

    def _slow_teardown():
        time.sleep(2.0)

    _atexit.register(_slow_teardown)
    return {"pid": os.getpid()}, payload


def _worker_burn_cpu_briefly(target_seconds):
    start = time.process_time()
    acc = 0
    while (time.process_time() - start) < float(target_seconds):
        for i in range(10000):
            acc += i * i
    return {"pid": os.getpid(), "cpu": time.process_time(), "acc": acc % 97}, b"burned"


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
            self.assertIn("isolate_native_workers", body)
            self.assertIsInstance(body["isolate_native_workers"], bool)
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

    def test_markdown_fenced_code_blocks_preserved_as_single_coherent_block(self):
        md = (
            "# API Guide\n\n"
            "Intro line.\n\n"
            "```python\n"
            "def greet(name):\n"
            "    # inner comment not heading\n"
            "    if name:\n"
            "        return f'hi {name}'\n"
            "\n"
            "    return 'hi'\n"
            "```\n\n"
            "~~~markdown\n"
            "```nested\n"
            "  indented line\n"
            "```\n"
            "~~~\n\n"
            "Closing paragraph.\n"
        ).encode("utf-8")
        blocks, title = docreader_main.parse_content("guide.md", "text/markdown", md)
        self.assertEqual(title, "API Guide")
        code_blocks = [b for b in blocks if b.kind == "code"]
        self.assertEqual(len(code_blocks), 2)
        self.assertIn("```python\ndef greet(name):\n    # inner comment not heading\n    if name:\n        return f'hi {name}'\n\n    return 'hi'\n```", code_blocks[0].text)
        self.assertEqual(code_blocks[0].heading_path, "API Guide")
        self.assertIn("~~~markdown\n```nested\n  indented line\n```\n~~~", code_blocks[1].text)
        # Ensure inner `# inner comment not heading` did not become a heading block.
        headings = [b.text for b in blocks if b.kind == "heading"]
        self.assertEqual(headings, ["API Guide"])
        paras = [b.text for b in blocks if b.kind == "paragraph"]
        self.assertEqual(paras, ["Intro line.", "Closing paragraph."])

    def test_docx_outline_levels_chinese_headings_footnotes_and_pptx_notes(self):
        def _zip_bytes(parts):
            buf = io.BytesIO()
            with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
                for name, content in parts.items():
                    zf.writestr(name, content)
            return buf.getvalue()

        # 1. DOCX with Chinese style ("标题 1"), outlineLvl=1, styles.xml custom heading style,
        #    outlineLvl=9 (body text), and footnotes.xml (including separator to ignore).
        doc_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
            "<w:body>"
            '<w:p><w:pPr><w:pStyle w:val="标题 1"/></w:pPr><w:r><w:t>第一章 总则</w:t></w:r></w:p>'
            '<w:p><w:pPr><w:outlineLvl w:val="1"/></w:pPr><w:r><w:t>1.1 适用范围</w:t></w:r></w:p>'
            '<w:p><w:pPr><w:pStyle w:val="CustomH2"/></w:pPr><w:r><w:t>1.2 术语定义</w:t></w:r></w:p>'
            '<w:p><w:pPr><w:outlineLvl w:val="9"/></w:pPr><w:r><w:t>普通正文段落。</w:t></w:r></w:p>'
            "</w:body></w:document>"
        )
        styles_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
            '<w:style w:type="paragraph" w:styleId="CustomH2">'
            '<w:name w:val="heading 2"/>'
            "</w:style>"
            "</w:styles>"
        )
        footnotes_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<w:footnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
            '<w:footnote w:type="separator" w:id="-1"><w:p><w:r><w:t>---</w:t></w:r></w:p></w:footnote>'
            '<w:footnote w:id="1"><w:p><w:r><w:t>脚注一：参见国标 GB/T 22239。</w:t></w:r></w:p></w:footnote>'
            "</w:footnotes>"
        )
        docx_bytes = _zip_bytes({
            "word/document.xml": doc_xml,
            "word/styles.xml": styles_xml,
            "word/footnotes.xml": footnotes_xml,
        })
        shared._stats_reset()
        blocks, title = docreader_main.parse_content("policy.docx", shared.WORD_MIME, docx_bytes)
        stats = shared._stats_snapshot()
        self.assertEqual(title, "第一章 总则")
        headings = [(b.text, b.heading_path) for b in blocks if b.kind == "heading"]
        self.assertEqual(
            headings,
            [
                ("第一章 总则", "第一章 总则"),
                ("1.1 适用范围", "第一章 总则 / 1.1 适用范围"),
                ("1.2 术语定义", "第一章 总则 / 1.2 术语定义"),
            ],
        )
        self.assertTrue(any(b.kind == "paragraph" and "普通正文段落" in b.text for b in blocks))
        fn_blocks = [b for b in blocks if b.source_path == "footnote:1"]
        self.assertEqual(len(fn_blocks), 1)
        self.assertIn("GB/T 22239", fn_blocks[0].text)
        self.assertEqual(stats["skipped_notes"], 0)

        # 2. PPTX with speaker notes extracted cleanly and skipped_notes decremented to 0.
        pres_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
            '<p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst>'
            '<p:sldSz cx="12192000" cy="6858000"/></p:presentation>'
        )
        pres_rels = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>'
            "</Relationships>"
        )
        slide_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">'
            '<p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="1" name="Title 1"/><p:cNvSpPr/>'
            '<p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>'
            "<p:txBody><a:p><a:r><a:t>Q4 Strategy</a:t></a:r></a:p></p:txBody></p:sp>"
            "</p:spTree></p:cSld></p:sld>"
        )
        slide_rels = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rIdNotes" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide1.xml"/>'
            "</Relationships>"
        )
        notes_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">'
            "<p:cSld><p:spTree>"
            '<p:sp><p:nvSpPr><p:cNvPr id="2" name="Notes"/><p:cNvSpPr/><p:nvPr><p:ph type="body"/></p:nvPr></p:nvSpPr>'
            "<p:txBody><a:p><a:r><a:t>Speaker note line one.</a:t></a:r></a:p>"
            "<a:p><a:r><a:t>Speaker note line two.</a:t></a:r></a:p></p:txBody></p:sp>"
            '<p:sp><p:nvSpPr><p:cNvPr id="3" name="Slide Number"/><p:cNvSpPr/><p:nvPr><p:ph type="sldNum"/></p:nvPr></p:nvSpPr>'
            "<p:txBody><a:p><a:r><a:t>1</a:t></a:r></a:p></p:txBody></p:sp>"
            "</p:spTree></p:cSld></p:notes>"
        )
        pptx_bytes = _zip_bytes({
            "ppt/presentation.xml": pres_xml,
            "ppt/_rels/presentation.xml.rels": pres_rels,
            "ppt/slides/slide1.xml": slide_xml,
            "ppt/slides/_rels/slide1.xml.rels": slide_rels,
            "ppt/notesSlides/notesSlide1.xml": notes_xml,
        })
        shared._stats_reset()
        p_blocks, p_title = docreader_main.parse_content("deck.pptx", shared.SLIDE_MIME, pptx_bytes)
        p_stats = shared._stats_snapshot()
        self.assertEqual(p_title, "Q4 Strategy")
        note_blocks = [b for b in p_blocks if b.source_path == "slide:1:notes"]
        self.assertEqual(len(note_blocks), 1)
        self.assertEqual(note_blocks[0].page_number, 1)
        self.assertEqual(note_blocks[0].text, "Speaker note line one.\nSpeaker note line two.")
        self.assertEqual(p_stats["skipped_notes"], 0)

    def test_wps_ole_jpeg_carving_skips_exif_thumbnail_eoi(self):
        # Build a valid outer 120x90 JPEG and a tiny 24x24 thumbnail JPEG,
        # inject thumbnail inside an APP1 (EXIF) segment right after outer SOI.
        outer_buf = io.BytesIO()
        Image.new("RGB", (120, 90), (20, 110, 200)).save(outer_buf, format="JPEG", quality=85)
        outer_jpg = outer_buf.getvalue()

        thumb_buf = io.BytesIO()
        Image.new("RGB", (24, 24), (200, 50, 50)).save(thumb_buf, format="JPEG", quality=70)
        thumb_jpg = thumb_buf.getvalue()
        self.assertIn(b"\xff\xd9", thumb_jpg)

        app1_payload = b"Exif\x00\x00" + thumb_jpg
        app1_segment = b"\xff\xe1" + struct.pack(">H", len(app1_payload) + 2) + app1_payload
        exif_jpg = outer_jpg[:2] + app1_segment + outer_jpg[2:]

        # Embed inside noisy OLE stream bytes.
        blob = b"\x00" * 48 + exif_jpg + b"\xab\xcd" * 32
        extracted = wps_parsers._extract_embedded_images_from_bytes(blob)
        self.assertEqual(len(extracted), 1)
        mime, carved = extracted[0]
        self.assertEqual(mime, shared.IMAGE_JPEG_MIME)
        self.assertEqual(carved, exif_jpg)
        with Image.open(io.BytesIO(carved)) as decoded:
            self.assertEqual(decoded.size, (120, 90))

    def test_safe_xml_stream_depth_limit_and_large_worksheet_streaming_cap(self):
        def _zip_bytes(parts):
            buf = io.BytesIO()
            with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
                for name, content in parts.items():
                    zf.writestr(name, content)
            return buf.getvalue()

        # 1. _SafeXMLStream enforces MAX_XML_DEPTH during streaming reads.
        depth = shared.MAX_XML_DEPTH + 5
        deep_xml = ("<a>" * depth + "x" + "</a>" * depth).encode("utf-8")
        deep_zip = _zip_bytes({"xl/worksheets/sheet1.xml": deep_xml})
        with shared._OoxmlArchive(deep_zip) as archive:
            with self.assertRaises(ValueError) as ctx:
                with archive.open_xml_stream("xl/worksheets/sheet1.xml") as stream:
                    while stream.read(256):
                        pass
            self.assertEqual(str(ctx.exception), "document_too_complex")

        # 2. Streaming worksheet XML bypasses MAX_PART_BYTES up to MAX_STREAM_PART_BYTES,
        #    while non-worksheet parts and buffered archive.read() still enforce MAX_PART_BYTES.
        rows_xml = [
            '<row r="1"><c r="A1" t="inlineStr"><is><t>id</t></is></c><c r="B1" t="inlineStr"><is><t>val</t></is></c></row>'
        ]
        for idx in range(2, 220):
            rows_xml.append(
                f'<row r="{idx}"><c r="A{idx}"><v>{idx}</v></c><c r="B{idx}" t="inlineStr"><is><t>payload-{idx:04d}</t></is></c></row>'
            )
        big_sheet_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">'
            f'<dimension ref="A1:B219"/><sheetData>{"".join(rows_xml)}</sheetData></worksheet>'
        ).encode("utf-8")
        self.assertGreater(len(big_sheet_xml), 12000)

        workbook_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
            'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
            '<sheets><sheet name="BigSheet" sheetId="1" r:id="rId1"/></sheets></workbook>'
        )
        rels_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>'
            "</Relationships>"
        )
        xlsx_bytes = _zip_bytes({
            "xl/workbook.xml": workbook_xml,
            "xl/_rels/workbook.xml.rels": rels_xml,
            "xl/worksheets/sheet1.xml": big_sheet_xml,
        })
        big_docx_bytes = _zip_bytes({"word/document.xml": b"<root>" + (b"x" * 12000) + b"</root>"})

        prev_part = shared.MAX_PART_BYTES
        prev_stream_part = shared.MAX_STREAM_PART_BYTES
        try:
            shared.MAX_PART_BYTES = 4096
            shared.MAX_STREAM_PART_BYTES = 65536
            shared._stats_reset()
            batches = []
            blocks, _ = docreader_main.parse_content("big.xlsx", shared.SHEET_MIME, xlsx_bytes, row_sink=batches.append)
            self.assertGreater(len(blocks), 0)
            self.assertEqual(sum(len(b["rows"]) for b in batches), 218)

            # Buffered archive.read() on worksheet MUST still enforce MAX_PART_BYTES.
            with shared._OoxmlArchive(xlsx_bytes) as archive:
                with self.assertRaises(ValueError) as read_ctx:
                    archive.read("xl/worksheets/sheet1.xml")
                self.assertEqual(str(read_ctx.exception), "document_too_complex")

            # Non-worksheet part exceeding MAX_PART_BYTES MUST still be rejected.
            with self.assertRaises(ValueError) as docx_ctx:
                shared._OoxmlArchive(big_docx_bytes)
            self.assertEqual(str(docx_ctx.exception), "document_too_complex")
        finally:
            shared.MAX_PART_BYTES = prev_part
            shared.MAX_STREAM_PART_BYTES = prev_stream_part

    def test_sync_rpcs_enforce_parse_timeout_and_spool_reservation(self):
        unblock = threading.Event()
        orig_parse = docreader_main.parse_content
        orig_render = docreader_main.render_page_content
        orig_timeout = docreader_main.PARSE_TIMEOUT_SECONDS
        orig_spool_max = shared.SPOOL_MAX_BYTES

        def hung_parse(*_args, **_kwargs):
            unblock.wait(timeout=3.0)
            return [], ""

        def hung_render(*_args, **_kwargs):
            unblock.wait(timeout=3.0)
            return 1, []

        reader = docreader_main.Reader()
        try:
            # 1. Unary ParseDocument enforces spool reservation when spool is full.
            shared.SPOOL_MAX_BYTES = 8
            resp_full = reader.ParseDocument(
                shared.docreader_pb2.ParseDocumentRequest(
                    schema_version="SourceObjectV1",
                    document_version_id="v-full",
                    filename="full.txt",
                    mime_type="text/plain",
                    content=b"0123456789abcdef",
                ),
                None,
            )
            self.assertEqual(resp_full.error_code, "parser_busy")
            shared.SPOOL_MAX_BYTES = orig_spool_max

            # 2. ParseDocument, ParseDocumentStream, and RenderPage all enforce PARSE_TIMEOUT_SECONDS.
            docreader_main.PARSE_TIMEOUT_SECONDS = 0.15
            docreader_main.parse_content = hung_parse
            docreader_main.render_page_content = hung_render

            r1 = reader.ParseDocument(
                shared.docreader_pb2.ParseDocumentRequest(
                    schema_version="SourceObjectV1",
                    document_version_id="v-u",
                    filename="hung-unary.txt",
                    mime_type="text/plain",
                    content=b"hello",
                ),
                None,
            )
            self.assertEqual(r1.error_code, "parser_timeout")

            r2 = reader.ParseDocumentStream(
                iter([shared.docreader_pb2.ParseDocumentChunk(
                    schema_version="SourceObjectV1",
                    document_version_id="v-s",
                    filename="hung-stream.txt",
                    mime_type="text/plain",
                    content=b"hello",
                )]),
                None,
            )
            self.assertEqual(r2.error_code, "parser_timeout")

            r3 = reader.RenderPage(
                iter([shared.docreader_pb2.ParseDocumentChunk(
                    schema_version="SourceObjectV1",
                    document_version_id="v-r",
                    filename="hung.pdf",
                    mime_type="application/pdf",
                    content=b"%PDF-1.4\n",
                    target_page=1,
                    render_purpose="preview",
                )]),
                None,
            )
            self.assertEqual(r3.error_code, "parser_timeout")

            # After timeouts, healthy ParseDocument must NOT be starved of SPOOL_SEMAPHORE!
            docreader_main.parse_content = orig_parse
            docreader_main.PARSE_TIMEOUT_SECONDS = 5.0
            r_ok = reader.ParseDocument(
                shared.docreader_pb2.ParseDocumentRequest(
                    schema_version="SourceObjectV1",
                    document_version_id="v-ok",
                    filename="ok.txt",
                    mime_type="text/plain",
                    content=b"still responsive",
                ),
                None,
            )
            self.assertEqual(r_ok.error_code, "")
            self.assertEqual([b.text for b in r_ok.blocks], ["still responsive"])
        finally:
            unblock.set()
            deadline = time.monotonic() + 2.0
            while docreader_main._stalled_producers_count() > 0 and time.monotonic() < deadline:
                time.sleep(0.02)
            docreader_main.parse_content = orig_parse
            docreader_main.render_page_content = orig_render
            docreader_main.PARSE_TIMEOUT_SECONDS = orig_timeout
            shared.SPOOL_MAX_BYTES = orig_spool_max
        self.assertEqual(docreader_main._stalled_producers_count(), 0)

    def test_offline_ocr_auto_falls_back_to_tesseract_when_rapidocr_stalled(self):
        release_slow = threading.Event()
        orig_installed = offline_ocr._rapidocr_installed
        orig_get = offline_ocr._get_rapidocr
        orig_tess = offline_ocr._run_tesseract
        orig_find_tess = offline_ocr._find_tesseract_bin

        def stuck_rapidocr(_payload):
            release_slow.wait(timeout=2.0)
            return [], None

        try:
            offline_ocr._rapidocr_installed = lambda: True
            offline_ocr._get_rapidocr = lambda: stuck_rapidocr
            offline_ocr._find_tesseract_bin = lambda: "/usr/bin/tesseract"
            offline_ocr._run_tesseract = lambda _png, _lang, _timeout: "TESSERACT FALLBACK OK"

            with self.assertRaises(TimeoutError):
                offline_ocr._run_rapidocr(b"slow", timeout_sec=0.12)
            self.assertGreaterEqual(offline_ocr._rapidocr_stalled_count(), 1)

            # While RapidOCR worker is stalled, engine="auto" falls back cleanly to Tesseract.
            buf = io.BytesIO()
            Image.new("RGB", (64, 64), (255, 255, 255)).save(buf, format="PNG")
            text, used_engine, _ = offline_ocr.recognize_page_offline(
                buf.getvalue(), engine="auto", languages="eng", timeout_sec=2.0,
            )
            self.assertEqual(used_engine, "tesseract")
            self.assertEqual(text, "TESSERACT FALLBACK OK")
        finally:
            release_slow.set()
            deadline = time.monotonic() + 2.0
            while offline_ocr._rapidocr_stalled_count() > 0 and time.monotonic() < deadline:
                time.sleep(0.02)
            offline_ocr._rapidocr_installed = orig_installed
            offline_ocr._get_rapidocr = orig_get
            offline_ocr._run_tesseract = orig_tess
            offline_ocr._find_tesseract_bin = orig_find_tess
        self.assertEqual(offline_ocr._rapidocr_stalled_count(), 0)

    def test_subprocess_worker_crash_isolation_and_survival(self):
        # 1. Isolated worker genuinely executes in a distinct child PID.
        meta, payload = subprocess_worker.run_isolated(_worker_echo_ok, (b"ping-ok",), timeout_sec=5.0)
        self.assertEqual(payload, b"ping-ok")
        self.assertNotEqual(meta["pid"], os.getpid())

        # 2. Native C++ SIGSEGV (-11) converts cleanly to structured RuntimeError without killing server.
        with self.assertRaises(RuntimeError) as segv_ctx:
            subprocess_worker.run_isolated(_worker_sigsegv, (), timeout_sec=5.0)
        self.assertIn("isolated native worker crashed (exitcode=", str(segv_ctx.exception))

        # 3. OOM-kill / non-zero abrupt exit (137) converts cleanly to RuntimeError with exitcode.
        with self.assertRaises(RuntimeError) as oom_ctx:
            subprocess_worker.run_isolated(_worker_oom_exit, (), timeout_sec=5.0)
        self.assertIn("isolated native worker crashed (exitcode=137)", str(oom_ctx.exception))

        # 4. Bounded IPC response rejects oversized payloads cleanly.
        with self.assertRaises(ValueError) as cap_ctx:
            subprocess_worker.run_isolated(_worker_oversized_payload, (64 * 1024,), timeout_sec=5.0, max_response_bytes=4096)
        self.assertEqual(str(cap_ctx.exception), "page_too_large")

        # 5. Server & concurrent healthy parses remain completely unaffected after crashes.
        reader = docreader_main.Reader()
        ok_resp = reader.ParseDocument(
            shared.docreader_pb2.ParseDocumentRequest(
                schema_version="SourceObjectV1",
                document_version_id="v-post-crash",
                filename="healthy.txt",
                mime_type="text/plain",
                content=b"still alive after sigsegv",
            ),
            None,
        )
        self.assertEqual(ok_resp.error_code, "")
        self.assertEqual([b.text for b in ok_resp.blocks], ["still alive after sigsegv"])

    def test_subprocess_worker_timeout_kills_child_without_lock_leak(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            pid_file = os.path.join(tmpdir, "hung.pid")
            t0 = time.monotonic()
            with self.assertRaises(TimeoutError):
                subprocess_worker.run_isolated(
                    _worker_hang_ignore_sigterm,
                    (pid_file,),
                    timeout_sec=1.2,
                    grace_seconds=0.5,
                )
            elapsed = time.monotonic() - t0
            self.assertGreaterEqual(elapsed, 1.5, "expected timeout + 0.5s SIGTERM grace before SIGKILL")
            self.assertLess(elapsed, 4.0, f"timeout + SIGTERM grace + SIGKILL took too long: {elapsed:.2f}s")
            self.assertTrue(os.path.exists(pid_file), "child did not start before timeout")
            with open(pid_file, "r", encoding="utf-8") as fh:
                child_pid = int(fh.read().strip())
            # Child ignoring SIGTERM must be forcibly killed (SIGKILL) and reaped cleanly.
            with self.assertRaises(ProcessLookupError):
                os.kill(child_pid, 0)

        # Follow-up isolated work succeeds immediately with zero lock/semaphore leaks.
        meta, payload = subprocess_worker.run_isolated(_worker_echo_ok, (b"recovered",), timeout_sec=5.0)
        self.assertEqual(payload, b"recovered")
        self.assertNotEqual(meta["pid"], os.getpid())

    def test_disk_path_pdf_parsing_and_rendering_avoids_source_bytes_duplication(self):
        # Build a 2-page PDF: page 1 digital text + page 2 blank scanned page needing PDFium render.
        text_pdf = _text_pdf_from_stream(b"BT /F1 14 Tf 1 0 0 1 72 720 Tm (Disk Streamed Page One) Tj ET")
        writer = PdfWriter()
        writer.add_page(PdfReader(io.BytesIO(text_pdf)).pages[0])
        writer.add_blank_page(width=240, height=180)
        pdf_buf = io.BytesIO()
        writer.write(pdf_buf)
        pdf_bytes = pdf_buf.getvalue()

        class _SpoolHandle:
            def __init__(self, path):
                self.path = path

        prev_env = os.environ.get("DOCREADER_ISOLATE_NATIVE_WORKERS")
        orig_source_bytes = shared._source_bytes
        try:
            with tempfile.TemporaryDirectory() as tmpdir:
                pdf_file = os.path.join(tmpdir, "sample_stream.pdf")
                with open(pdf_file, "wb") as fh:
                    fh.write(pdf_bytes)

                def _forbid_source_bytes(_src):
                    raise AssertionError("_source_bytes must not be called for disk-backed PDF sources")

                shared._source_bytes = _forbid_source_bytes

                for isolate_val in ("true", "false"):
                    os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = isolate_val
                    for source_obj in (pdf_file, pathlib.Path(pdf_file), _SpoolHandle(pdf_file)):
                        shared._stats_reset()
                        ocr_pages = []
                        blocks, _ = pdf_parser.parse_pdf(source_obj, ocr_sink=ocr_pages.append)
                        self.assertTrue(
                            any("Disk Streamed Page One" in b.text for b in blocks),
                            f"missing text block for {type(source_obj).__name__} isolate={isolate_val}",
                        )
                        self.assertEqual(len(ocr_pages), 1)
                        self.assertEqual(ocr_pages[0]["page_number"], 2)
                        self.assertEqual(ocr_pages[0]["mime_type"], "image/jpeg")
                        self.assertTrue(ocr_pages[0]["content"].startswith(b"\xff\xd8\xff"))

                        total_prev, prev_pages = pdf_parser.render_pdf_page(source_obj, 2, purpose="preview")
                        self.assertEqual(total_prev, 2)
                        self.assertEqual(len(prev_pages), 1)
                        self.assertEqual(prev_pages[0]["reason"], "preview")
                        self.assertTrue(prev_pages[0]["content"].startswith(b"\xff\xd8\xff"))

                        total_ocr, retry_pages = pdf_parser.render_pdf_page(source_obj, 2, purpose="ocr")
                        self.assertEqual(total_ocr, 2)
                        self.assertEqual(len(retry_pages), 1)
                        self.assertEqual(retry_pages[0]["reason"], "scanned_pdf")

                # Verify in-memory bytes and BytesIO fallbacks still work cleanly.
                shared._source_bytes = orig_source_bytes
                os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = "true"
                for mem_src in (pdf_bytes, io.BytesIO(pdf_bytes)):
                    shared._stats_reset()
                    mem_pages = []
                    mem_blocks, _ = pdf_parser.parse_pdf(mem_src, ocr_sink=mem_pages.append)
                    self.assertTrue(any("Disk Streamed Page One" in b.text for b in mem_blocks))
                    self.assertEqual(len(mem_pages), 1)
                    mem_total, mem_preview = pdf_parser.render_pdf_page(mem_src, 2, purpose="preview")
                    self.assertEqual(mem_total, 2)
                    self.assertEqual(len(mem_preview), 1)
        finally:
            shared._source_bytes = orig_source_bytes
            if prev_env is None:
                os.environ.pop("DOCREADER_ISOLATE_NATIVE_WORKERS", None)
            else:
                os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = prev_env

    def test_isolated_rapidocr_crash_and_timeout_falls_back_to_tesseract(self):
        orig_installed = offline_ocr._rapidocr_installed
        orig_rapid_isolated = subprocess_worker.rapidocr_recognize_bytes
        orig_tess = offline_ocr._run_tesseract
        orig_find_tess = offline_ocr._find_tesseract_bin
        prev_env = os.environ.get("DOCREADER_ISOLATE_NATIVE_WORKERS")
        buf = io.BytesIO()
        Image.new("RGB", (96, 48), (255, 255, 255)).save(buf, format="PNG")
        png_payload = buf.getvalue()

        try:
            os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = "true"
            offline_ocr._rapidocr_installed = lambda: True
            offline_ocr._find_tesseract_bin = lambda: "/usr/bin/tesseract"
            offline_ocr._run_tesseract = lambda _png, _lang, _timeout: "TESSERACT ISOLATED FALLBACK"

            # 1. Isolated RapidOCR crash (SIGSEGV) -> auto mode falls back cleanly to Tesseract.
            def _crashing_rapidocr(*_args, **_kwargs):
                raise RuntimeError("isolated native worker crashed (exitcode=-11)")

            subprocess_worker.rapidocr_recognize_bytes = _crashing_rapidocr
            text, used_engine, _ = offline_ocr.recognize_page_offline(
                png_payload, engine="auto", languages="eng", timeout_sec=5.0,
            )
            self.assertEqual(used_engine, "tesseract")
            self.assertEqual(text, "TESSERACT ISOLATED FALLBACK")

            # Explicit engine="rapidocr" must surface the crash instead of silently switching.
            with self.assertRaises(RuntimeError) as explicit_ctx:
                offline_ocr.recognize_page_offline(
                    png_payload, engine="rapidocr", languages="eng", timeout_sec=5.0,
                )
            self.assertIn("exitcode=-11", str(explicit_ctx.exception))

            # 2. Isolated RapidOCR timeout -> auto mode falls back cleanly to Tesseract.
            def _timeout_rapidocr(*_args, **_kwargs):
                raise TimeoutError("isolated native worker timed out")

            subprocess_worker.rapidocr_recognize_bytes = _timeout_rapidocr
            text2, used_engine2, _ = offline_ocr.recognize_page_offline(
                png_payload, engine="auto", languages="eng", timeout_sec=5.0,
            )
            self.assertEqual(used_engine2, "tesseract")
            self.assertEqual(text2, "TESSERACT ISOLATED FALLBACK")

            # 3. Verify DOCREADER_ISOLATE_NATIVE_WORKERS flag parsing.
            os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = "false"
            self.assertFalse(subprocess_worker.is_native_isolation_enabled())
            os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = "true"
            self.assertTrue(subprocess_worker.is_native_isolation_enabled())
        finally:
            offline_ocr._rapidocr_installed = orig_installed
            offline_ocr._find_tesseract_bin = orig_find_tess
            subprocess_worker.rapidocr_recognize_bytes = orig_rapid_isolated
            offline_ocr._run_tesseract = orig_tess
            if prev_env is None:
                os.environ.pop("DOCREADER_ISOLATE_NATIVE_WORKERS", None)
            else:
                os.environ["DOCREADER_ISOLATE_NATIVE_WORKERS"] = prev_env

    def test_warm_worker_pool_reuses_recycles_and_applies_rlimits(self):
        prev_max_tasks = os.environ.get("DOCREADER_NATIVE_WORKER_MAX_TASKS")
        prev_mem = os.environ.get("DOCREADER_NATIVE_WORKER_MAX_MEMORY_MB")
        prev_cpu = os.environ.get("DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS")
        prev_fsize = os.environ.get("DOCREADER_NATIVE_WORKER_MAX_FSIZE_MB")
        subprocess_worker.shutdown_worker_pool()
        try:
            os.environ["DOCREADER_NATIVE_WORKER_MAX_TASKS"] = "3"
            os.environ["DOCREADER_NATIVE_WORKER_MAX_MEMORY_MB"] = "1536"
            os.environ["DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS"] = "90"
            os.environ["DOCREADER_NATIVE_WORKER_MAX_FSIZE_MB"] = "32"

            # 1. Warm worker is reused across consecutive calls up to MAX_TASKS_PER_WORKER=3.
            m1, p1 = subprocess_worker.run_isolated(_worker_echo_ok, (b"one",), timeout_sec=5.0)
            m2, p2 = subprocess_worker.run_isolated(_worker_echo_ok, (b"two",), timeout_sec=5.0)
            m3, p3 = subprocess_worker.run_isolated(_worker_echo_ok, (b"three",), timeout_sec=5.0)
            self.assertEqual((p1, p2, p3), (b"one", b"two", b"three"))
            self.assertEqual(m1["pid"], m2["pid"])
            self.assertEqual(m2["pid"], m3["pid"])
            self.assertNotEqual(m1["pid"], os.getpid())

            # 2. Fourth call spawns a fresh recycled child PID!
            m4, _ = subprocess_worker.run_isolated(_worker_echo_ok, (b"four",), timeout_sec=5.0)
            self.assertNotEqual(m4["pid"], m1["pid"])

            # 3. Error immediately recycles the child worker so tainted state never carries over.
            with self.assertRaises(ValueError):
                subprocess_worker.run_isolated(_worker_raise_value_error, ("bad_input",), timeout_sec=5.0)
            m5, _ = subprocess_worker.run_isolated(_worker_echo_ok, (b"five",), timeout_sec=5.0)
            self.assertNotEqual(m5["pid"], m4["pid"])

            # 4. OS rlimits (RLIMIT_AS, RLIMIT_CPU, RLIMIT_FSIZE) are applied inside Unix children.
            if subprocess_worker.resource is not None:
                rmeta, rpay = subprocess_worker.run_isolated(_worker_report_rlimits, (), timeout_sec=5.0)
                self.assertEqual(rpay, b"ok")
                self.assertLessEqual(rmeta["as"][0], 1536 * 1024 * 1024)
                self.assertGreater(rmeta["as"][0], 0)
                self.assertLessEqual(rmeta["cpu"][0], 90)
                self.assertGreater(rmeta["cpu"][0], 0)
                self.assertLessEqual(rmeta["fsize"][0], 32 * 1024 * 1024)
                self.assertGreater(rmeta["fsize"][0], 0)
        finally:
            subprocess_worker.shutdown_worker_pool()
            for key, prev in (
                ("DOCREADER_NATIVE_WORKER_MAX_TASKS", prev_max_tasks),
                ("DOCREADER_NATIVE_WORKER_MAX_MEMORY_MB", prev_mem),
                ("DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS", prev_cpu),
                ("DOCREADER_NATIVE_WORKER_MAX_FSIZE_MB", prev_fsize),
            ):
                if prev is None:
                    os.environ.pop(key, None)
                else:
                    os.environ[key] = prev

    def test_encrypted_pdf_raises_terminal_encrypted_document(self):
        text_pdf = _text_pdf_from_stream(b"BT /F1 14 Tf 1 0 0 1 72 720 Tm (Secret) Tj ET")
        writer = PdfWriter()
        writer.add_page(PdfReader(io.BytesIO(text_pdf)).pages[0])
        writer.encrypt("top-secret-password")
        enc_buf = io.BytesIO()
        writer.write(enc_buf)
        enc_bytes = enc_buf.getvalue()

        with self.assertRaises(ValueError) as parse_ctx:
            docreader_main.parse_content("locked.pdf", "application/pdf", enc_bytes)
        self.assertEqual(str(parse_ctx.exception), "encrypted_document")

        with self.assertRaises(ValueError) as render_ctx:
            pdf_parser.render_pdf_page(enc_bytes, 1, purpose="preview")
        self.assertEqual(str(render_ctx.exception), "encrypted_document")

        # Also verify disk-backed encrypted PDF closes handle cleanly and returns encrypted_document via gRPC.
        reader = docreader_main.Reader()
        resp = reader.ParseDocument(
            shared.docreader_pb2.ParseDocumentRequest(
                schema_version="SourceObjectV1",
                document_version_id="v-enc-pdf",
                filename="locked.pdf",
                mime_type="application/pdf",
                content=enc_bytes,
            ),
            None,
        )
        self.assertEqual(resp.error_code, "encrypted_document")

    def test_pptx_parses_each_slide_xml_once(self):
        def _zip_bytes(parts):
            buf = io.BytesIO()
            with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
                for name, content in parts.items():
                    zf.writestr(name, content)
            return buf.getvalue()

        pres_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
            '<p:sldIdLst><p:sldId id="256" r:id="rId1"/><p:sldId id="257" r:id="rId2"/></p:sldIdLst>'
            '<p:sldSz cx="12192000" cy="6858000"/></p:presentation>'
        )
        pres_rels = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>'
            '<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide2.xml"/>'
            "</Relationships>"
        )
        slide_tpl = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">'
            '<p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="1" name="Title 1"/><p:cNvSpPr/>'
            '<p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>'
            '<p:txBody><a:p><a:r><a:t>Slide %d</a:t></a:r></a:p></p:txBody></p:sp>'
            "</p:spTree></p:cSld></p:sld>"
        )
        slide_rels = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
            '<Relationship Id="rIdLayout" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>'
            '<Relationship Id="rIdNotes" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide1.xml"/>'
            "</Relationships>"
        )
        layout_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:sldLayout xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">'
            '<p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="1" name="Title"/><p:cNvSpPr/>'
            '<p:nvPr><p:ph type="title" idx="0"/></p:nvPr></p:nvSpPr></p:sp></p:spTree></p:cSld></p:sldLayout>'
        )
        notes_xml = (
            '<?xml version="1.0" encoding="UTF-8"?>'
            '<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">'
            '<p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="2" name="Notes"/><p:cNvSpPr/><p:nvPr><p:ph type="body"/></p:nvPr></p:nvSpPr>'
            '<p:txBody><a:p><a:r><a:t>Cached note</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:notes>'
        )
        pptx_bytes = _zip_bytes({
            "ppt/presentation.xml": pres_xml,
            "ppt/_rels/presentation.xml.rels": pres_rels,
            "ppt/slides/slide1.xml": slide_tpl % 1,
            "ppt/slides/slide2.xml": slide_tpl % 2,
            "ppt/slides/_rels/slide1.xml.rels": slide_rels,
            "ppt/slides/_rels/slide2.xml.rels": slide_rels,
            "ppt/slideLayouts/slideLayout1.xml": layout_xml,
            "ppt/notesSlides/notesSlide1.xml": notes_xml,
        })

        read_counts = {}
        orig_read_xml = shared._OoxmlArchive.read_xml

        def _counting_read_xml(self_arch, name):
            read_counts[name] = read_counts.get(name, 0) + 1
            return orig_read_xml(self_arch, name)

        shared._OoxmlArchive.read_xml = _counting_read_xml
        try:
            blocks, title = docreader_main.parse_content(
                "cached.pptx", shared.SLIDE_MIME, pptx_bytes, ocr_sink=lambda _p: None,
            )
            self.assertEqual(title, "Slide 1")
            self.assertTrue(any(b.text == "Cached note" for b in blocks))
            self.assertEqual(read_counts.get("ppt/slides/slide1.xml"), 1)
            self.assertEqual(read_counts.get("ppt/slides/slide2.xml"), 1)
            self.assertEqual(read_counts.get("ppt/slides/_rels/slide1.xml.rels"), 1)
            self.assertEqual(read_counts.get("ppt/slides/_rels/slide2.xml.rels"), 1)
            # Shared slideLayout1.xml parsed only once across both slides.
            self.assertEqual(read_counts.get("ppt/slideLayouts/slideLayout1.xml"), 1)
        finally:
            shared._OoxmlArchive.read_xml = orig_read_xml

    def test_wps_rtf_depth_limit_and_ole_et_size_guard(self):
        # 1. Excessively nested RTF braces fail closed with document_too_complex.
        deep_rtf = b"{\\rtf1" + (b"{" * (wps_parsers._MAX_RTF_DEPTH + 10)) + b"boom" + (b"}" * (wps_parsers._MAX_RTF_DEPTH + 11))
        with self.assertRaises(ValueError) as rtf_ctx:
            wps_parsers.parse_wps(deep_rtf, "deep.wps")
        self.assertEqual(str(rtf_ctx.exception), "document_too_complex")

        # Valid shallow RTF still parses cleanly.
        ok_rtf = b"{\\rtf1\\ansi Hello {\\b WPS} World\\par}"
        blocks, _ = wps_parsers.parse_wps(ok_rtf, "ok.wps")
        self.assertTrue(any("Hello WPS World" in b.text for b in blocks))

        # 2. Oversized OLE .et file is rejected before loading into xlrd.
        prev_et_cap = wps_parsers._MAX_OLE_ET_BYTES
        try:
            wps_parsers._MAX_OLE_ET_BYTES = 128
            oversized_et = wps_parsers._OLE2_MAGIC + (b"\x00" * 256)
            with self.assertRaises(ValueError) as et_ctx:
                wps_parsers.parse_et(oversized_et, "huge.et")
            self.assertEqual(str(et_ctx.exception), "document_too_complex")
        finally:
            wps_parsers._MAX_OLE_ET_BYTES = prev_et_cap

    def test_subprocess_worker_hardening_defaults_soft_cpu_recycle_and_final_task_return(self):
        import types

        # 1. Default VSZ cap raised to 4096 MiB and RLIMIT_CPU scales with max_tasks.
        self.assertEqual(subprocess_worker.DEFAULT_WORKER_MAX_MEMORY_MB, 4096)
        env_keys = (
            "DOCREADER_NATIVE_WORKER_MAX_TASKS",
            "DOCREADER_NATIVE_WORKER_MAX_MEMORY_MB",
            "DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS",
            "DOCREADER_NATIVE_WORKER_SOFT_CPU_SECONDS",
            "MALLOC_ARENA_MAX",
        )
        saved_env = {k: os.environ.get(k) for k in env_keys}
        subprocess_worker.shutdown_worker_pool()
        try:
            for k in env_keys:
                os.environ.pop(k, None)
            mem_bytes, cpu_sec, _ = subprocess_worker.configured_worker_rlimits()
            self.assertEqual(mem_bytes, 4096 * 1024 * 1024)
            self.assertGreaterEqual(cpu_sec, max(600, subprocess_worker.DEFAULT_MAX_TASKS_PER_WORKER * 30))

            os.environ["DOCREADER_NATIVE_WORKER_MAX_TASKS"] = "40"
            _, scaled_cpu, _ = subprocess_worker.configured_worker_rlimits()
            self.assertEqual(scaled_cpu, 40 * 30)

            # 2. _harden_child_env sets MALLOC_ARENA_MAX=2 via setdefault and child observes it.
            os.environ.pop("MALLOC_ARENA_MAX", None)
            subprocess_worker._harden_child_env()
            self.assertEqual(os.environ.get("MALLOC_ARENA_MAX"), "2")
            os.environ["MALLOC_ARENA_MAX"] = "4"
            subprocess_worker._harden_child_env()
            self.assertEqual(os.environ.get("MALLOC_ARENA_MAX"), "4")
            os.environ.pop("MALLOC_ARENA_MAX", None)

            os.environ["DOCREADER_NATIVE_WORKER_MAX_TASKS"] = "5"
            env_meta, env_payload = subprocess_worker.run_isolated(_worker_report_hardened_env, (), timeout_sec=5.0)
            self.assertEqual(env_payload, b"env-ok")
            self.assertEqual(env_meta["malloc_arena_max"], "2")
            self.assertEqual(env_meta["omp_num_threads"], "1")

            # 3. _op_rapidocr_recognize passes single-threaded ONNX kwargs and falls back on TypeError.
            calls = []

            class _KwargsRapidOCR:
                def __init__(self, **kwargs):
                    calls.append(kwargs)

                def __call__(self, _payload):
                    return [([[0, 0], [10, 0], [10, 10], [0, 10]], "hello", 0.99)], None

            class _NoKwargsRapidOCR:
                def __init__(self):
                    calls.append("fallback-no-kwargs")

                def __call__(self, _payload):
                    return [([[0, 0], [10, 0], [10, 10], [0, 10]], "fallback", 0.99)], None

            orig_mod = sys.modules.get("rapidocr_onnxruntime")
            orig_engine = subprocess_worker._CHILD_RAPIDOCR_ENGINE
            try:
                fake_mod = types.ModuleType("rapidocr_onnxruntime")
                fake_mod.RapidOCR = _KwargsRapidOCR
                sys.modules["rapidocr_onnxruntime"] = fake_mod
                subprocess_worker._CHILD_RAPIDOCR_ENGINE = None
                _, out1 = subprocess_worker._op_rapidocr_recognize("bytes", b"img")
                self.assertEqual(out1, b"hello")
                self.assertEqual(calls[0], {"intra_op_num_threads": 1, "inter_op_num_threads": 1})

                fake_mod.RapidOCR = _NoKwargsRapidOCR
                subprocess_worker._CHILD_RAPIDOCR_ENGINE = None
                _, out2 = subprocess_worker._op_rapidocr_recognize("bytes", b"img")
                self.assertEqual(out2, b"fallback")
                self.assertEqual(calls[1], "fallback-no-kwargs")
            finally:
                subprocess_worker._CHILD_RAPIDOCR_ENGINE = orig_engine
                if orig_mod is None:
                    sys.modules.pop("rapidocr_onnxruntime", None)
                else:
                    sys.modules["rapidocr_onnxruntime"] = orig_mod

            # 4. Final task (max_tasks reached) ALWAYS returns completed payload even on slow teardown.
            subprocess_worker.shutdown_worker_pool()
            os.environ["DOCREADER_NATIVE_WORKER_MAX_TASKS"] = "1"
            meta_final, payload_final = subprocess_worker.run_isolated(
                _worker_slow_atexit_ok,
                (b"completed-25th-page",),
                timeout_sec=5.0,
                grace_seconds=0.1,
            )
            self.assertEqual(payload_final, b"completed-25th-page")
            self.assertNotEqual(meta_final["pid"], os.getpid())

            # 5. Soft CPU process_time check recycles warm worker cleanly between tasks (new PID, no error).
            subprocess_worker.shutdown_worker_pool()
            os.environ["DOCREADER_NATIVE_WORKER_MAX_TASKS"] = "10"
            os.environ["DOCREADER_NATIVE_WORKER_SOFT_CPU_SECONDS"] = "0.05"
            m_cpu1, p_cpu1 = subprocess_worker.run_isolated(_worker_burn_cpu_briefly, (0.08,), timeout_sec=5.0)
            self.assertEqual(p_cpu1, b"burned")
            m_cpu2, p_cpu2 = subprocess_worker.run_isolated(_worker_echo_ok, (b"after-soft-recycle",), timeout_sec=5.0)
            self.assertEqual(p_cpu2, b"after-soft-recycle")
            self.assertNotEqual(m_cpu1["pid"], m_cpu2["pid"])
        finally:
            subprocess_worker.shutdown_worker_pool()
            for k, prev in saved_env.items():
                if prev is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = prev

    def test_p0_5_grpc_pool_sized_above_spool_waiters_and_fast_fails_overflow(self):
        # gRPC ThreadPoolExecutor must exceed SPOOL_CONCURRENCY + _SPOOL_WAITER_LIMIT
        # so queued ParseDocumentBlocks uploads can never deadlock re-entrant RecognizePage calls.
        self.assertGreaterEqual(
            docreader_main._grpc_max_workers(),
            shared.SPOOL_CONCURRENCY + docreader_main._SPOOL_WAITER_LIMIT + 4,
        )

        # Saturating SPOOL_SEMAPHORE + _SPOOL_WAIT_SLOTS must fast-fail an extra upload
        # immediately with parser_busy instead of blocking a gRPC thread for SPOOL_WAIT_SECONDS.
        held_spool = []
        held_waiters = []
        while shared.SPOOL_SEMAPHORE.acquire(blocking=False):
            held_spool.append(True)
        while docreader_main._SPOOL_WAIT_SLOTS.acquire(blocking=False):
            held_waiters.append(True)
        try:
            t0 = time.monotonic()
            state, err_resp = docreader_main._receive_spool_upload(iter([
                shared.docreader_pb2.ParseDocumentChunk(
                    schema_version="SourceObjectV1",
                    document_version_id="v-overflow",
                    filename="overflow.txt",
                    mime_type="text/plain",
                    content=b"overflow",
                ),
            ]))
            elapsed = time.monotonic() - t0
            self.assertIsNone(state)
            self.assertIsNotNone(err_resp)
            self.assertEqual(err_resp.error_code, "parser_busy")
            self.assertLess(elapsed, 2.0, "overflow waiter must fast-fail without sleeping SPOOL_WAIT_SECONDS")
        finally:
            for _ in held_waiters:
                docreader_main._SPOOL_WAIT_SLOTS.release()
            for _ in held_spool:
                shared.SPOOL_SEMAPHORE.release()

    def test_healthz_and_readyz_reflect_stalled_producers(self):
        import json as _json
        import urllib.error
        import urllib.request

        server = docreader_main.http.server.ThreadingHTTPServer(("127.0.0.1", 0), docreader_main.HealthHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        prev_stalled = docreader_main._STALLED_PRODUCERS
        try:
            port = server.server_address[1]
            # Saturating SPOOL_CONCURRENCY makes /readyz return 503 while /healthz stays 200.
            with docreader_main._STALLED_LOCK:
                docreader_main._STALLED_PRODUCERS = docreader_main.SPOOL_CONCURRENCY
            with self.assertRaises(urllib.error.HTTPError) as ready_err:
                urllib.request.urlopen(f"http://127.0.0.1:{port}/readyz", timeout=3)
            self.assertEqual(ready_err.exception.code, 503)
            self.assertEqual(_json.loads(ready_err.exception.read().decode("utf-8"))["status"], "not_ready")

            with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=3) as resp:
                self.assertEqual(resp.status, 200)

            # Reaching MAX_STALLED_PRODUCERS makes /healthz return 503 unhealthy so K8s restarts the pod.
            with docreader_main._STALLED_LOCK:
                docreader_main._STALLED_PRODUCERS = docreader_main.MAX_STALLED_PRODUCERS
            with self.assertRaises(urllib.error.HTTPError) as live_err:
                urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=3)
            self.assertEqual(live_err.exception.code, 503)
            self.assertEqual(_json.loads(live_err.exception.read().decode("utf-8"))["status"], "unhealthy")
        finally:
            with docreader_main._STALLED_LOCK:
                docreader_main._STALLED_PRODUCERS = prev_stalled
            server.shutdown()
            server.server_close()
            thread.join(timeout=3)


if __name__ == "__main__":
    unittest.main(verbosity=2)
