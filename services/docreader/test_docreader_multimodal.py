#!/usr/bin/env python3
"""Container-side test suite for enhanced docreader multimodal & PDF parsing.

Exercises real pypdf, pypdfium2, Pillow, and compiled docreader_pb2 stubs inside
the docreader image (without calling an external vision API).
"""

import base64
import io
import os
import sys
import unittest
import zipfile

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
if os.path.isdir("/app/generated") and "/app/generated" not in sys.path:
    sys.path.append("/app/generated")

from PIL import Image, ImageDraw  # type: ignore
from pypdf import PdfReader, PdfWriter  # type: ignore

import main as docreader_main  # type: ignore
from docreader_pkg import shared  # type: ignore


def _image_bytes(fmt, size=(120, 90), color=(40, 120, 80)):
    buf = io.BytesIO()
    img = Image.new("RGB", size, color)
    if min(size) > 24:
        draw = ImageDraw.Draw(img)
        draw.rectangle((10, 10, size[0] - 10, size[1] - 10), outline=(255, 255, 255), width=2)
    img.save(buf, format=fmt)
    return buf.getvalue()


def _zip_bytes(parts):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for k, v in parts.items():
            zf.writestr(k, v)
    return buf.getvalue()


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


class DocreaderMultimodalTests(unittest.TestCase):
    def setUp(self):
        shared._stats_reset()

    def test_webp_and_bmp_images_normalize_for_vision(self):
        for ext, fmt, mime in (
            ("arch.webp", "WEBP", "image/webp"),
            ("scan.bmp", "BMP", "image/bmp"),
        ):
            shared._stats_reset()
            pages = []
            blocks, _ = docreader_main.parse_content(ext, mime, _image_bytes(fmt, (160, 100)), ocr_sink=pages.append)
            self.assertEqual(blocks, [])
            self.assertEqual(len(pages), 1)
            self.assertEqual(pages[0]["mime_type"], "image/jpeg")
            self.assertEqual(pages[0]["reason"], "image_document")
            self.assertEqual(pages[0]["vision_mode"], "describe")
            self.assertEqual((pages[0]["width"], pages[0]["height"]), (160, 100))

    def test_markdown_extracts_data_uri_images_and_strips_base64_blob(self):
        webp_b64 = base64.b64encode(_image_bytes("WEBP", (120, 80))).decode("ascii")
        png_b64 = base64.b64encode(_image_bytes("PNG", (100, 70))).decode("ascii")
        md = (
            "# System Design\n\n"
            f"![Architecture Topology](data:image/webp;base64,{webp_b64})\n\n"
            f'<img src="data:image/png;base64,{png_b64}" alt="API Sequence" />\n\n'
            "External ref: ![ext](https://example.com/diagram.png)\n\n"
            "```markdown\n"
            f"![ignore in code](data:image/png;base64,{png_b64})\n"
            "```\n"
        ).encode("utf-8")
        pages = []
        blocks, title = docreader_main.parse_content("design.md", "text/markdown", md, ocr_sink=pages.append)
        stats = shared._stats_snapshot()
        self.assertEqual(title, "System Design")
        self.assertEqual(len(pages), 2)
        self.assertEqual(pages[0]["heading_path"], "System Design")
        self.assertEqual(pages[0]["vision_mode"], "describe")
        self.assertEqual(pages[0]["source_path"], "md:image:1")
        self.assertEqual(pages[1]["source_path"], "md:image:2")
        self.assertEqual(stats["skipped_images"], 1)  # external https URL only
        joined = "\n".join(b.text for b in blocks)
        outside_fence = joined.split("```markdown", 1)[0]
        self.assertNotIn("base64,", outside_fence)
        self.assertIn("ignore in code", joined)
        self.assertIn("[图片: Architecture Topology]", joined)
        self.assertIn("[图片: API Sequence]", joined)

    def test_html_extracts_data_uri_images_and_counts_external(self):
        png_b64 = base64.b64encode(_image_bytes("PNG", (110, 80))).decode("ascii")
        html_doc = (
            "<html><head><title>Ops Guide</title></head><body>"
            "<h1>Deployment</h1>"
            f'<p>See flow: <img src="data:image/png;base64,{png_b64}" alt="Deploy Graph"></img></p>'
            '<p><img src="/assets/logo.png" alt="Logo" /></p>'
            "</body></html>"
        ).encode("utf-8")
        pages = []
        blocks, title = docreader_main.parse_content("guide.html", "text/html", html_doc, ocr_sink=pages.append)
        stats = shared._stats_snapshot()
        self.assertEqual(title, "Ops Guide")
        self.assertEqual(len(pages), 1)
        self.assertEqual(pages[0]["source_path"], "html:image:1")
        self.assertEqual(pages[0]["heading_path"], "Deployment")
        self.assertEqual(stats["skipped_images"], 1)
        self.assertTrue(any("[图片: Deploy Graph]" in b.text for b in blocks))

    def test_docx_extracts_embedded_images_deduped_and_skips_tiny_icons(self):
        diagram = _image_bytes("PNG", (240, 140), (20, 60, 180))
        icon = _image_bytes("PNG", (16, 16), (0, 0, 0))
        doc_xml = """<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"
            xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"
            xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"
            xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Architecture</w:t></w:r></w:p>
    <w:p><w:r><w:t>Below is the core topology.</w:t></w:r></w:p>
    <w:p><w:r><w:drawing><wp:inline><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/picture"><a:blip r:embed="rIdImg1"/></a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>
    <w:p><w:r><w:drawing><wp:inline><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/picture"><a:blip r:embed="rIdImg1"/></a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>
    <w:p><w:r><w:drawing><wp:inline><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/picture"><a:blip r:embed="rIdIcon"/></a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>
  </w:body>
</w:document>"""
        doc_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rIdImg1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/image1.png"/>
  <Relationship Id="rIdIcon" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/icon.png"/>
</Relationships>"""
        docx = _zip_bytes({
            "[Content_Types].xml": "<Types xmlns=\"http://schemas.openxmlformats.org/package/2006/content-types\"/>",
            "word/document.xml": doc_xml,
            "word/_rels/document.xml.rels": doc_rels,
            "word/media/image1.png": diagram,
            "word/media/icon.png": icon,
        })
        pages = []
        blocks, title = docreader_main.parse_content(
            "manual.docx",
            "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
            docx,
            ocr_sink=pages.append,
        )
        stats = shared._stats_snapshot()
        self.assertEqual(title, "Architecture")
        self.assertEqual(len(pages), 1)  # icon skipped, duplicate deduped
        self.assertEqual(pages[0]["source_path"], "docx:word/media/image1.png")
        self.assertEqual(pages[0]["heading_path"], "Architecture")
        self.assertEqual(pages[0]["vision_mode"], "describe")
        self.assertEqual(stats["skipped_images"], 0)
        self.assertEqual(stats["ocr_pages"], 1)

    def test_mixed_pptx_extracts_images_on_text_slides(self):
        shot = _image_bytes("PNG", (300, 180), (180, 90, 20))
        pres = """<?xml version="1.0" encoding="UTF-8"?>
<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
                xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst>
  <p:sldSz cx="12192000" cy="6858000"/>
</p:presentation>"""
        pres_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>
</Relationships>"""
        slide = """<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
       xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"
       xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <p:cSld><p:spTree>
    <p:sp><p:nvSpPr><p:cNvPr id="1" name="Title 1"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>Console Overview</a:t></a:r></a:p></p:txBody></p:sp>
    <p:pic><p:nvPicPr><p:cNvPr id="2" name="Picture"/><p:cNvPicPr/><p:nvPr/></p:nvPicPr><p:blipFill><a:blip r:embed="rId2"/></p:blipFill><p:spPr><a:xfrm><a:ext cx="2000000" cy="1200000"/></a:xfrm></p:spPr></p:pic>
  </p:spTree></p:cSld>
</p:sld>"""
        slide_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="../media/shot1.png"/>
</Relationships>"""
        pptx = _zip_bytes({
            "[Content_Types].xml": "<Types xmlns=\"http://schemas.openxmlformats.org/package/2006/content-types\"/>",
            "ppt/presentation.xml": pres,
            "ppt/_rels/presentation.xml.rels": pres_rels,
            "ppt/slides/slide1.xml": slide,
            "ppt/slides/_rels/slide1.xml.rels": slide_rels,
            "ppt/media/shot1.png": shot,
        })
        pages = []
        blocks, title = docreader_main.parse_content(
            "deck.pptx",
            "application/vnd.openxmlformats-officedocument.presentationml.presentation",
            pptx,
            ocr_sink=pages.append,
        )
        self.assertEqual(title, "Console Overview")
        self.assertEqual(len(pages), 1)
        self.assertEqual(pages[0]["page_number"], 1)
        self.assertEqual(pages[0]["vision_mode"], "describe")
        self.assertEqual(pages[0]["source_path"], "pptx:1:ppt/media/shot1.png")
        self.assertEqual(shared._stats_snapshot()["skipped_images"], 0)
        self.assertTrue(any("Console Overview" in b.text for b in blocks))

    def test_pdf_multicolumn_and_table_and_mixed_embedded_image(self):
        stream = b"""BT
/F1 12 Tf
1 0 0 1 50 760 Tm (Left Column Intro) Tj
1 0 0 1 320 760 Tm (Right Column Intro) Tj
1 0 0 1 50 740 Tm (Left paragraph line one here.) Tj
1 0 0 1 320 740 Tm (Right paragraph line one here.) Tj
1 0 0 1 50 720 Tm (Left paragraph line two here.) Tj
1 0 0 1 320 720 Tm (Right paragraph line two here.) Tj
1 0 0 1 50 660 Tm (Name) Tj
1 0 0 1 180 660 Tm (Dept) Tj
1 0 0 1 320 660 Tm (Budget) Tj
1 0 0 1 50 640 Tm (Alice) Tj
1 0 0 1 180 640 Tm (Platform) Tj
1 0 0 1 320 640 Tm (12000) Tj
1 0 0 1 50 620 Tm (Bob) Tj
1 0 0 1 180 620 Tm (Ops) Tj
1 0 0 1 320 620 Tm (8500) Tj
ET"""
        pdf_bytes = _text_pdf_from_stream(stream)
        batches = []
        pages = []
        blocks, _ = docreader_main.parse_content(
            "report.pdf", "application/pdf", pdf_bytes,
            row_sink=batches.append, ocr_sink=pages.append,
        )
        # No false vision trigger on digital table/2-column PDF!
        self.assertEqual(pages, [])
        table_blocks = [b for b in blocks if b.kind == "table"]
        self.assertEqual(len(table_blocks), 1)
        self.assertEqual(table_blocks[0].page_number, 1)
        self.assertIn("Alice | Platform | 12000", table_blocks[0].text)
        self.assertEqual(len(batches), 1)
        self.assertEqual(batches[0]["header"], ["Name", "Dept", "Budget"])
        para_texts = [b.text for b in blocks if b.kind != "table"]
        full_prose = "\n".join(para_texts)
        self.assertLess(full_prose.index("Left paragraph line two"), full_prose.index("Right paragraph line one"))

        # Mixed PDF: digital text + embedded raster image page!
        img_pdf_buf = io.BytesIO()
        Image.new("RGB", (200, 120), (30, 150, 90)).save(img_pdf_buf, format="PDF", resolution=100)
        img_pdf_reader = PdfReader(io.BytesIO(img_pdf_buf.getvalue()))
        text_reader = PdfReader(io.BytesIO(pdf_bytes))
        writer = PdfWriter()
        page_text = writer.add_page(text_reader.pages[0])
        # Embed image object onto page 1
        img_page = img_pdf_reader.pages[0]
        page_text.merge_page(img_page)
        mixed_buf = io.BytesIO()
        writer.write(mixed_buf)

        shared._stats_reset()
        mixed_pages = []
        mixed_blocks, _ = docreader_main.parse_content(
            "mixed_with_img.pdf", "application/pdf", mixed_buf.getvalue(),
            ocr_sink=mixed_pages.append,
        )
        self.assertGreaterEqual(len(mixed_pages), 1)
        self.assertEqual(mixed_pages[0]["page_number"], 1)
        self.assertEqual(mixed_pages[0]["vision_mode"], "describe")
        self.assertEqual(mixed_pages[0]["reason"], "embedded_image")
        self.assertTrue(any(b.page_number == 1 for b in mixed_blocks))

    def test_ocr_max_pages_unlimited_by_default_and_caps_when_positive(self):
        writer = PdfWriter()
        for _ in range(12):
            writer.add_blank_page(width=200, height=200)
        pdf_buf = io.BytesIO()
        writer.write(pdf_buf)
        pdf_bytes = pdf_buf.getvalue()

        prev_env = os.environ.get("OCR_MAX_PAGES")
        prev_max = shared.OCR_MAX_PAGES
        try:
            os.environ.pop("OCR_MAX_PAGES", None)
            self.assertEqual(shared._env_int("OCR_MAX_PAGES", 0), 0)
            os.environ["OCR_MAX_PAGES"] = ""
            self.assertEqual(shared._env_int("OCR_MAX_PAGES", 0), 0)
            os.environ["OCR_MAX_PAGES"] = "25"
            self.assertEqual(shared._env_int("OCR_MAX_PAGES", 0), 25)

            # Unset / 0 means full-document OCR across all pages and standalone images.
            shared.OCR_MAX_PAGES = 0
            shared._stats_reset()
            all_pages = []
            docreader_main.parse_content(
                "full_scan.pdf", "application/pdf", pdf_bytes, ocr_sink=all_pages.append
            )
            stats = shared._stats_snapshot()
            self.assertEqual(len(all_pages), 12)
            self.assertEqual([p["page_number"] for p in all_pages], list(range(1, 13)))
            self.assertEqual(stats["ocr_pages"], 12)
            self.assertEqual(stats["skipped_ocr_pages"], [])

            shared._stats_reset()
            single_pages = []
            docreader_main.parse_content(
                "single.png", "image/png", _image_bytes("PNG", (120, 90)), ocr_sink=single_pages.append
            )
            self.assertEqual(len(single_pages), 1)

            # Positive cap still bounds emissions and reports skipped pages with reason.
            shared.OCR_MAX_PAGES = 3
            shared._stats_reset()
            capped_pages = []
            docreader_main.parse_content(
                "capped_scan.pdf", "application/pdf", pdf_bytes, ocr_sink=capped_pages.append
            )
            capped_stats = shared._stats_snapshot()
            self.assertEqual(len(capped_pages), 3)
            self.assertEqual([p["page_number"] for p in capped_pages], [1, 2, 3])
            self.assertEqual(capped_stats["ocr_pages"], 3)
            self.assertEqual(len(capped_stats["skipped_ocr_pages"]), 9)
            self.assertEqual(
                [item["page_number"] for item in capped_stats["skipped_ocr_pages"]],
                list(range(4, 13)),
            )
            self.assertTrue(
                all(item["reason"] == "ocr_budget_exhausted" for item in capped_stats["skipped_ocr_pages"])
            )
        finally:
            if prev_env is None:
                os.environ.pop("OCR_MAX_PAGES", None)
            else:
                os.environ["OCR_MAX_PAGES"] = prev_env
            shared.OCR_MAX_PAGES = prev_max

    def test_render_page_preview_and_ocr_retry(self):
        # Multi-page scanned PDF: page 5 preview and ocr modes both bypass OCR_MAX_PAGES.
        writer = PdfWriter()
        for _ in range(5):
            writer.add_blank_page(width=240, height=180)
        pdf_buf = io.BytesIO()
        writer.write(pdf_buf)
        pdf_bytes = pdf_buf.getvalue()

        prev_max = shared.OCR_MAX_PAGES
        try:
            shared.OCR_MAX_PAGES = 1
            total, pages = docreader_main.render_page_content(
                "scan.pdf", "application/pdf", pdf_bytes, 5, purpose="preview",
            )
            self.assertEqual(total, 5)
            self.assertEqual(len(pages), 1)
            self.assertEqual(pages[0]["mime_type"], "image/jpeg")
            self.assertEqual(pages[0]["page_number"], 5)
            self.assertEqual(pages[0]["reason"], "preview")

            total_ocr, ocr_pages = docreader_main.render_page_content(
                "scan.pdf", "application/pdf", pdf_bytes, 5, purpose="ocr",
            )
            self.assertEqual(total_ocr, 5)
            self.assertEqual(ocr_pages[0]["reason"], "scanned_pdf")
            self.assertEqual(ocr_pages[0]["vision_mode"], "ocr")
            self.assertEqual(ocr_pages[0]["source_path"], "")

            with self.assertRaises(ValueError) as ctx:
                docreader_main.render_page_content("scan.pdf", "application/pdf", pdf_bytes, 6, purpose="preview")
            self.assertEqual(str(ctx.exception), "page_out_of_range")

            # Standalone image supports page 1 and rejects page 2.
            total_img, img_pages = docreader_main.render_page_content(
                "shot.png", "image/png", _image_bytes("PNG", (120, 90)), 1, purpose="preview",
            )
            self.assertEqual(total_img, 1)
            self.assertEqual(img_pages[0]["reason"], "image_document")
            with self.assertRaises(ValueError):
                docreader_main.render_page_content("shot.png", "image/png", _image_bytes("PNG", (120, 90)), 2, purpose="preview")
        finally:
            shared.OCR_MAX_PAGES = prev_max


if __name__ == "__main__":
    unittest.main(verbosity=2)
