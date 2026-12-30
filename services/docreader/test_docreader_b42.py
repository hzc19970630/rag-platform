#!/usr/bin/env python3
"""Container-side test suite for B42 domestic WPS parsers (.wps/.et/.dps)
and pluggable offline CPU OCR (Tesseract 5, zero network access).
"""

import io
import math
import os
import struct
import sys
import unittest
import zipfile

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
if os.path.isdir("/app/generated") and "/app/generated" not in sys.path:
    sys.path.append("/app/generated")

from PIL import Image, ImageDraw, ImageFont  # type: ignore

import main as docreader_main  # type: ignore
from docreader_pkg import offline_ocr, shared  # type: ignore


def _zip_bytes(parts):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, content in parts.items():
            zf.writestr(name, content)
    return buf.getvalue()


def _png_bytes(size=(160, 80), text="", bg=(255, 255, 255), fg=(0, 0, 0)):
    img = Image.new("RGB", size, bg)
    draw = ImageDraw.Draw(img)
    if text:
        try:
            font = ImageFont.truetype("/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf", 36)
        except Exception:  # noqa: BLE001
            font = ImageFont.load_default(size=32) if hasattr(ImageFont, "load_default") else ImageFont.load_default()
        draw.text((20, 20), text, fill=fg, font=font)
    else:
        draw.rectangle((12, 12, size[0] - 12, size[1] - 12), outline=(40, 90, 160), width=3)
    buf = io.BytesIO()
    img.save(buf, format="PNG")
    return buf.getvalue()


def _build_ole2(streams):
    """Build a minimal valid OLE2 CFBF (v3, 512B sectors) container in pure Python.

    Pads every stream to >= 4096 bytes so all streams live in regular FAT sectors
    (avoiding MiniFAT indirection) and stay 100% compliant with olefile and xlrd.
    """
    sector_size = 512
    min_stream_cutoff = 4096
    entries = []
    # Sector 0 = FAT, Sector 1 = Directory, Sector 2+ = stream data sectors.
    next_sector = 2
    fat_entries = [0xFFFFFFFD, 0xFFFFFFFE]  # FATSECT, ENDOFCHAIN for Directory

    data_sectors = []
    for name, payload in streams.items():
        orig_len = len(payload)
        padded = payload
        if len(padded) < min_stream_cutoff:
            padded = padded + b"\x00" * (min_stream_cutoff - len(padded))
        sec_count = math.ceil(len(padded) / sector_size)
        padded = padded.ljust(sec_count * sector_size, b"\x00")
        start_sec = next_sector
        for i in range(sec_count):
            sec_id = start_sec + i
            fat_entries.append(sec_id + 1 if i + 1 < sec_count else 0xFFFFFFFE)
            data_sectors.append(padded[i * sector_size:(i + 1) * sector_size])
        next_sector += sec_count
        entries.append((name, start_sec, orig_len if orig_len >= min_stream_cutoff else len(padded)))

    # Expand FAT sector count if needed (128 entries per 512B sector).
    assert len(fat_entries) <= 128, "test helper supports up to 128 sectors"
    fat_sector = struct.pack("<128I", *(fat_entries + [0xFFFFFFFF] * (128 - len(fat_entries))))

    def dir_entry(name, obj_type, start_sec, size, left=0xFFFFFFFF, right=0xFFFFFFFF, child=0xFFFFFFFF):
        utf16 = name.encode("utf-16le") + b"\x00\x00"
        name_len = len(utf16)
        raw_name = utf16.ljust(64, b"\x00")
        return struct.pack(
            "<64sHBBIII16sIQQII4s",
            raw_name, name_len, obj_type, 1,  # color = black
            left, right, child,
            b"\x00" * 16, 0, 0, 0,
            start_sec, size, b"\x00" * 4,
        )

    # Build simple right-leaning binary tree of directory entries (Root = 0, children = 1..N).
    dir_records = [dir_entry("Root Entry", 5, 0xFFFFFFFE, 0, child=1 if entries else 0xFFFFFFFF)]
    for idx, (name, start_sec, size) in enumerate(entries, start=1):
        right = idx + 1 if idx < len(entries) else 0xFFFFFFFF
        dir_records.append(dir_entry(name, 2, start_sec, size, right=right))
    assert len(dir_records) <= 4, "test helper supports up to 3 streams"
    while len(dir_records) < 4:
        dir_records.append(b"\x00" * 128)
    dir_sector = b"".join(dir_records)

    # 512B CFBF v3 header: 8+16 + 5*2 + 6(reserved) + 9*4 + 109*4 = 512 bytes.
    difat = [0] + [0xFFFFFFFF] * 108
    header = struct.pack(
        "<8s16sHHHHH6sIIIIIIIII109I",
        b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1",
        b"\x00" * 16,
        0x003E, 0x0003, 0xFFFE,
        9, 6,
        b"\x00" * 6,
        0,          # num dir sectors (0 for v3)
        1,          # num FAT sectors
        1,          # first dir sector
        0,          # tx signature
        min_stream_cutoff,
        0xFFFFFFFE, 0,  # mini FAT
        0xFFFFFFFE, 0,  # DIFAT
        *difat,
    )
    assert len(header) == 512
    return header + fat_sector + dir_sector + b"".join(data_sectors)


def _build_legacy_word_wps(text, embedded_png=None):
    """Build an OLE2 MS-DOC/WPS binary file with a valid FIB + Clx/PlcPcd piece table."""
    text_offset = 0x400
    encoded = text.encode("utf-16le")
    word_doc = bytearray(text_offset + len(encoded))
    struct.pack_into("<H", word_doc, 0, 0xA5EC)       # wIdent
    struct.pack_into("<H", word_doc, 0x000A, 0x0200)  # fWhichTblStm = 1Table

    # Build Clx: clxt=0x02 + lcb=16 + CP[0]=0 + CP[1]=len(text) + 8-byte PCD (fc=text_offset)
    pcd = struct.pack("<HIH", 0, text_offset, 0)
    plc_pcd = struct.pack("<II", 0, len(text)) + pcd
    clx = bytes([0x02]) + struct.pack("<I", len(plc_pcd)) + plc_pcd
    struct.pack_into("<II", word_doc, 0x01A2, 0, len(clx))
    word_doc[text_offset:text_offset + len(encoded)] = encoded

    streams = {"WordDocument": bytes(word_doc), "1Table": clx}
    if embedded_png:
        streams["Data"] = b"\x00" * 64 + embedded_png + b"\x00" * 32
    return _build_ole2(streams)


def _biff_rec(rec_id, payload):
    return struct.pack("<HH", rec_id, len(payload)) + payload


def _build_legacy_biff8_et(sheet_name, rows):
    """Build a minimal valid BIFF8 OLE2 .et workbook readable by xlrd."""
    # Workbook Globals: BOF (0x0809), CODEPAGE (0x0042), BOUNDSHEET8 (0x0085), EOF (0x000A)
    bof_globals = _biff_rec(0x0809, struct.pack("<HHHHII", 0x0600, 0x0005, 0x0DBB, 0x07CC, 0, 0x0006))
    codepage = _biff_rec(0x0042, struct.pack("<H", 1200))  # UTF-16LE
    name_bytes = sheet_name.encode("utf-16le")
    boundsheet_placeholder = _biff_rec(
        0x0085,
        struct.pack("<IHBB", 0, 0, len(sheet_name), 1) + name_bytes,
    )
    eof = _biff_rec(0x000A, b"")
    globals_len = len(bof_globals) + len(codepage) + len(boundsheet_placeholder) + len(eof)
    boundsheet = _biff_rec(
        0x0085,
        struct.pack("<IHBB", globals_len, 0, len(sheet_name), 1) + name_bytes,
    )

    sheet_parts = [_biff_rec(0x0809, struct.pack("<HHHHII", 0x0600, 0x0010, 0x0DBB, 0x07CC, 0, 0x0006))]
    for r_idx, row in enumerate(rows):
        for c_idx, val in enumerate(row):
            if isinstance(val, (int, float)):
                sheet_parts.append(_biff_rec(0x0203, struct.pack("<HHHd", r_idx, c_idx, 0, float(val))))
            else:
                s = str(val)
                u16 = s.encode("utf-16le")
                sheet_parts.append(_biff_rec(0x0204, struct.pack("<HHHHB", r_idx, c_idx, 0, len(s), 1) + u16))
    sheet_parts.append(eof)
    workbook_stream = bof_globals + codepage + boundsheet + eof + b"".join(sheet_parts)
    return _build_ole2({"Workbook": workbook_stream})


def _ppt_rec(ver_inst, rec_type, body):
    return struct.pack("<HHI", ver_inst, rec_type, len(body)) + body


def _build_legacy_ole_dps(slide_texts, embedded_png=None):
    parts = []
    for lines in slide_texts:
        atoms = b"".join(
            _ppt_rec(0x0000, 0x0FA0, line.encode("utf-16le")) for line in lines
        )
        parts.append(_ppt_rec(0x000F, 0x03EE, atoms))
    streams = {"PowerPoint Document": b"".join(parts)}
    if embedded_png:
        streams["Pictures"] = b"\x00" * 32 + embedded_png
    return _build_ole2(streams)


class DocreaderB42Tests(unittest.TestCase):
    def setUp(self):
        shared._stats_reset()

    def test_ooxml_wps_et_dps_parse_and_dps_render(self):
        # 1) OOXML .wps
        wps_zip = _zip_bytes({
            "word/document.xml": (
                '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
                "<w:body><w:p><w:r><w:t>国产 WPS 制度文件正文</w:t></w:r></w:p></w:body></w:document>"
            ),
        })
        blocks, _ = docreader_main.parse_content("policy.wps", "application/kswps", wps_zip)
        self.assertTrue(any("国产 WPS 制度文件正文" in b.text for b in blocks))

        # 2) OOXML .et (streams table rows + SheetMeta)
        shared._stats_reset()
        et_zip = _zip_bytes({
            "xl/workbook.xml": (
                '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
                'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
                '<sheets><sheet name="预算表" sheetId="1" r:id="rId1"/></sheets></workbook>'
            ),
            "xl/_rels/workbook.xml.rels": (
                '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
                '<Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>'
            ),
            "xl/worksheets/sheet1.xml": (
                '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>'
                '<row r="1"><c r="A1" t="inlineStr"><is><t>部门</t></is></c><c r="B1" t="inlineStr"><is><t>预算</t></is></c></row>'
                '<row r="2"><c r="A2" t="inlineStr"><is><t>研发部</t></is></c><c r="B2"><v>4200</v></c></row>'
                "</sheetData></worksheet>"
            ),
        })
        batches = []
        blocks, _ = docreader_main.parse_content("budget.et", "application/kset", et_zip, row_sink=batches.append)
        self.assertTrue(any("研发部" in b.text and "4200" in b.text for b in blocks))
        self.assertEqual(len(batches), 1)
        self.assertEqual(batches[0]["sheet"], "预算表")

        # 3) OOXML .dps (slide text + RenderPage image slide)
        shared._stats_reset()
        slide_img = _png_bytes((200, 120))
        dps_zip = _zip_bytes({
            "ppt/presentation.xml": (
                '<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
                'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
                '<p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst></p:presentation>'
            ),
            "ppt/_rels/presentation.xml.rels": (
                '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
                '<Relationship Id="rId1" Target="slides/slide1.xml"/></Relationships>'
            ),
            "ppt/slides/slide1.xml": (
                '<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
                'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">'
                "<p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>信创汇报演示文稿</a:t></a:r></a:p></p:txBody></p:sp>"
                "</p:spTree></p:cSld></p:sld>"
            ),
            "ppt/media/image1.png": slide_img,
        })
        blocks, _ = docreader_main.parse_content("deck.dps", "application/ksdps", dps_zip)
        self.assertTrue(any("信创汇报演示文稿" in b.text for b in blocks))

    def test_legacy_ole2_wps_et_dps_extract_text_tables_and_embedded_images(self):
        # 1) Legacy OLE2 .wps with Chinese text + table + embedded PNG
        img = _png_bytes((140, 90))
        wps_text = "历史公文标题\r正文第一段说明\r项目\x07金额\x07\x07云原生\x078800\x07\x07\r结语"
        wps_ole = _build_legacy_word_wps(wps_text, embedded_png=img)
        ocr_pages = []
        row_batches = []
        blocks, _ = docreader_main.parse_content(
            "archive.wps", "application/kswps", wps_ole,
            row_sink=row_batches.append, ocr_sink=ocr_pages.append,
        )
        joined = "\n".join(b.text for b in blocks)
        self.assertIn("历史公文标题", joined)
        self.assertIn("云原生", joined)
        self.assertIn("8800", joined)
        self.assertEqual(len(row_batches), 1)
        self.assertEqual(len(ocr_pages), 1)
        self.assertEqual(ocr_pages[0]["source_path"], "wps:media:1")

        # 2) Legacy OLE2 BIFF8 .et spreadsheet
        shared._stats_reset()
        et_ole = _build_legacy_biff8_et("季度台账", [["产品", "销量"], ["星河知识库", 1280], ["离线引擎", 640]])
        et_batches = []
        blocks, _ = docreader_main.parse_content("ledger.et", "application/kset", et_ole, row_sink=et_batches.append)
        joined = "\n".join(b.text for b in blocks)
        self.assertIn("星河知识库", joined)
        self.assertIn("1280", joined)
        self.assertEqual(len(et_batches), 1)
        self.assertEqual(et_batches[0]["sheet"], "季度台账")

        # 3) Legacy OLE2 .dps presentation with 2 slides + embedded PNG
        shared._stats_reset()
        dps_ole = _build_legacy_ole_dps([["第一页主题", "核心要点甲"], ["第二页路线图", "离线 OCR 上线"]], embedded_png=img)
        dps_ocr = []
        blocks, _ = docreader_main.parse_content("slides.dps", "application/ksdps", dps_ole, ocr_sink=dps_ocr.append)
        joined = "\n".join(b.text for b in blocks)
        self.assertIn("第一页主题", joined)
        self.assertIn("离线 OCR 上线", joined)
        self.assertEqual(len(dps_ocr), 1)
        self.assertEqual(dps_ocr[0]["source_path"], "dps:media:1")

    def test_legacy_ole_dps_ignores_master_templates_and_kso_progtags(self):
        # Mirror a real Kingsoft WPS .dps file containing MainMaster (0x03F8),
        # Handout (0x0FC9), NotesMaster (0x03F0), Kingsoft ProgTags (0x1388 ->
        # 0x0FBA CString KSO_WM_UNIT_* / __WPP10_Linux), and an image-only Slide (0x03EE).
        prog_tag = _ppt_rec(
            0x000F, 0x1388,
            _ppt_rec(
                0x000F, 0x1389,
                _ppt_rec(0x0000, 0x0FBA, "KSO_WM_UNIT_HIGHLIGHT".encode("utf-16le"))
                + _ppt_rec(0x0000, 0x0FBA, "__WPP10_Linux".encode("utf-16le")),
            ),
        )
        master = _ppt_rec(
            0x000F, 0x03F8,
            _ppt_rec(0x0000, 0x0FA0, "单击此处编辑母版标题样式".encode("utf-16le")) + prog_tag,
        )
        handout = _ppt_rec(0x000F, 0x0FC9, _ppt_rec(0x0000, 0x0FA0, "*".encode("utf-16le")))
        notes = _ppt_rec(0x000F, 0x03F0, _ppt_rec(0x0000, 0x0FA0, "单击此处编辑母版文本样式".encode("utf-16le")))
        slide1 = _ppt_rec(0x000F, 0x03EE, prog_tag)  # image-only slide, only metadata tags inside
        doc_container = _ppt_rec(
            0x000F, 0x03E8,
            _ppt_rec(0x000F, 0x0FF0, _ppt_rec(0x0000, 0x03F3, struct.pack("<I", 256))) + prog_tag,
        )
        slide1_offset = len(doc_container) + len(master) + len(handout) + len(notes)
        persist_atom = _ppt_rec(
            0x0000, 0x1772,
            struct.pack("<II", (1 << 20) | 256, slide1_offset),
        )
        img = _png_bytes((240, 120), text="SLIDE IMG 42")
        dps_bytes = _build_ole2({
            "PowerPoint Document": doc_container + master + handout + notes + slide1 + persist_atom,
            "Pictures": b"\x00" * 24 + img,
        })
        ocr_pages = []
        blocks, _ = docreader_main.parse_content("demo.dps", "application/ksdps", dps_bytes, ocr_sink=ocr_pages.append)
        self.assertEqual(blocks, [], f"master/ProgTag noise leaked into blocks: {[b.text for b in blocks]}")
        self.assertEqual(len(ocr_pages), 1)
        self.assertEqual(ocr_pages[0]["page_number"], 1)
        self.assertEqual(ocr_pages[0]["reason"], "image_slide")

        # Verify render_dps_page works for OLE2 .dps so OcrReviewDrawer can preview/retry page 1.
        total_pages, rendered = docreader_main.render_page_content("demo.dps", "application/ksdps", dps_bytes, 1, purpose="preview")
        self.assertEqual(total_pages, 1)
        self.assertEqual(len(rendered), 1)
        self.assertEqual(rendered[0]["page_number"], 1)

    def test_rtf_wps_and_encrypted_ole_rejection(self):
        # RTF .wps with Unicode escape (\u27979? = 测, \u35797? = 试) + ASCII
        rtf = br"{\rtf1\ansi\uc1 {\fonttbl{\f0 SimSun;}} \u27979?\u35797? WPS RTF 2026\par }"
        blocks, _ = docreader_main.parse_content("legacy.wps", "application/kswps", rtf)
        joined = "\n".join(b.text for b in blocks)
        self.assertIn("测试 WPS RTF 2026", joined)

        # Encrypted OLE2 archive must be rejected with encrypted_document.
        enc_ole = _build_ole2({"EncryptedPackage": b"cipher" * 100})
        with self.assertRaises(ValueError) as ctx:
            docreader_main.parse_content("secret.wps", "application/kswps", enc_ole)
        self.assertEqual(str(ctx.exception), "encrypted_document")

    def test_offline_cpu_ocr_tesseract_and_grpc_servicer(self):
        self.assertTrue(offline_ocr.offline_ocr_available(), "tesseract must be installed in docreader image")
        self.assertIn("tesseract", offline_ocr.available_engines())

        # Render crisp high-contrast text image and recognize offline via Tesseract 5.
        img = _png_bytes((560, 140), text="INVOICE 2026-B42")
        reader = docreader_main.Reader()
        resp = reader.RecognizePage(
            shared.docreader_pb2.RecognizePageRequest(
                content=img, mime_type="image/png", engine="auto", languages="chi_sim+eng",
            ),
            None,
        )
        self.assertEqual(resp.error_code, "", f"unexpected ocr error: {resp.error_message}")
        self.assertEqual(resp.engine, "tesseract")
        self.assertIn("INVOICE", resp.text.upper())
        self.assertIn("2026", resp.text)

        # Invalid language strings must be rejected safely before invoking subprocess.
        bad_resp = reader.RecognizePage(
            shared.docreader_pb2.RecognizePageRequest(
                content=img, mime_type="image/png", engine="tesseract", languages="eng;id",
            ),
            None,
        )
        self.assertEqual(bad_resp.error_code, "invalid_ocr_languages")

        # Single-pass image scanner must extract multiple PNGs cleanly without JPEG rescanning.
        from docreader_pkg import wps_parsers  # type: ignore

        p1 = _png_bytes((100, 60))
        p2 = _png_bytes((120, 70))
        extracted_imgs = wps_parsers._extract_embedded_images_from_bytes(b"\x00" * 64 + p1 + b"\x00" * 128 + p2 + b"\x00" * 64)
        self.assertEqual(len(extracted_imgs), 2)
        self.assertEqual(extracted_imgs[0][1], p1)
        self.assertEqual(extracted_imgs[1][1], p2)


if __name__ == "__main__":
    unittest.main()
