#!/usr/bin/env python3
"""Host probe for B7a-2 Office media extraction (no grpc/docreader needed).

Mirrors scripts/b40_docreader_tables.py: it registers stand-ins for the docreader
grpc/pypdf imports, then drives the real parse_docx/parse_xlsx/parse_pptx code.
"""

import importlib.util
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))


def load_docreader():
    path = os.path.join(ROOT, "scripts", "b40_docreader_tables.py")
    spec = importlib.util.spec_from_file_location("b40fixtures", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.load_docreader()


def load_office_fixtures():
    path = os.path.join(ROOT, "scripts", "b7a_office_fixtures.py")
    spec = importlib.util.spec_from_file_location("b7aoffice", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


WORD_MIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
SHEET_MIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
SLIDE_MIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"


def tiny_jpeg(width=80, height=100):
    sof = b"\xff\xc0\x00\x11\x08" + height.to_bytes(2, "big") + width.to_bytes(2, "big")
    sof += b"\x03\x01\x11\x00\x02\x11\x01\x03\x11\x01"
    return b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00" + sof + b"\xff\xd9"


def main():
    module = load_docreader()
    fixtures = load_office_fixtures()
    marker = "Boxed approval code is ZX-77"

    module._stats_reset()
    blocks, _ = module.parse_content("textbox.docx", WORD_MIME, fixtures.textbox_docx(marker))
    stats = module._stats_snapshot()
    texts = [item.text for item in blocks]
    assert marker in texts, f"textbox block missing: {texts}"
    assert stats["skipped_images"] == 0, f"text-only drawing counted as image: {stats}"
    assert not any(marker in text for text in texts if text != marker), "textbox duplicated into body"

    module._stats_reset()
    blocks, _ = module.parse_content("media.xlsx", SHEET_MIME, fixtures.media_xlsx())
    stats = module._stats_snapshot()
    assert stats["skipped_images"] == 1 and stats["skipped_charts"] == 0, stats
    chart_blocks = [item for item in blocks if item.source_path.startswith("chart:")]
    assert chart_blocks and "Revenue: Q1=120, Q2=150" in chart_blocks[0].text, chart_blocks
    assert any("华东" in item.text for item in blocks), "worksheet rows missing"

    module._stats_reset()
    blocks, _ = module.parse_content("chart.pptx", SLIDE_MIME, fixtures.chart_pptx())
    chart_blocks = [item for item in blocks if item.source_path.startswith("chart:")]
    assert chart_blocks and "Revenue" in chart_blocks[0].text, [item.text for item in blocks]
    assert chart_blocks[0].page_number == 1, chart_blocks[0].page_number
    assert module._stats_snapshot()["skipped_charts"] == 0, "textized chart still counted skipped"

    module._stats_reset()
    blocks, _ = module.parse_content("smartart.pptx", SLIDE_MIME, fixtures.smartart_pptx())
    smart = [item for item in blocks if item.source_path.startswith("smartart:")]
    assert smart and "Risk review" in smart[0].text, [item.text for item in blocks]
    assert module._stats_snapshot()["skipped_charts"] == 0, "textized SmartArt still counted skipped"

    image_bytes = tiny_jpeg()
    pages = []
    module._stats_reset()
    module.parse_content("image-slide.pptx", SLIDE_MIME, fixtures.image_slide_pptx(image_bytes),
                         ocr_sink=pages.append)
    assert len(pages) == 1, pages
    page = pages[0]
    assert page["page_number"] == 1 and page["reason"] == "image_slide" and page["mime_type"] == "image/jpeg", page
    assert page["content"] == image_bytes and page["width"] == 80 and page["height"] == 100, page
    assert module._stats_snapshot()["ocr_pages"] == 1, module._stats_snapshot()

    no_sink = []
    module._stats_reset()
    module.parse_content("image-slide.pptx", SLIDE_MIME, fixtures.image_slide_pptx(image_bytes), ocr_sink=None)
    stats = module._stats_snapshot()
    assert not no_sink and stats["ocr_pages"] == 0 and stats["skipped_images"] == 1, stats

    print("b7a office probe: ok")


if __name__ == "__main__":
    sys.exit(main())
