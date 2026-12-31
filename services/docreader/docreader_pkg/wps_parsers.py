"""Domestic Kingsoft WPS Office parsers (.wps, .et, .dps) for B42.

Supports both modern ZIP/OOXML-based WPS containers (delegating through the
hardened _OoxmlArchive / docx / xlsx / pptx parsers with full bomb protection)
and legacy OLE2 Compound Binary File (CFBF) / RTF / HTML-wrapped WPS archives
using pure-Python BSD libraries (olefile, xlrd) inside the read-only sandbox.
"""

import io
import os
import re
import struct
from datetime import datetime

try:
    import olefile  # type: ignore

    OLEFILE_AVAILABLE = True
except Exception:  # noqa: BLE001
    olefile = None
    OLEFILE_AVAILABLE = False

try:
    import xlrd  # type: ignore

    XLRD_AVAILABLE = True
except Exception:  # noqa: BLE001
    xlrd = None
    XLRD_AVAILABLE = False

from .office_parsers import parse_docx, parse_pptx, render_pptx_page
from .shared import (
    IMAGE_JPEG_MIME,
    IMAGE_PNG_MIME,
    MAX_BLOCK_CHARS,
    MAX_PART_BYTES,
    MAX_PPTX_SLIDES,
    MAX_TABLE_ROWS,
    MAX_TOTAL_BLOCKS,
    MAX_XLSX_COLUMNS,
    MAX_XLSX_ROWS,
    MAX_XLSX_SHEETS,
    STORAGE_FULL_MAX_ROWS,
    STORAGE_METADATA_MIN_ROWS,
    TABLE_SAMPLE_ROWS,
    _OoxmlArchive,
    _collapse,
    _emit_media_ocr,
    _new_ocr_budget,
    _source_bytes,
    _stats_add_ocr_pages,
    _stats_add_ocr_skip,
    _stats_add_sheet,
    _stats_add_skipped,
    _table_cell,
    block,
    docreader_pb2,
)
from .table_parsers import (
    SheetRowSink,
    _emit_structured_table,
    _emit_table_blocks,
    _normalize_table_headers,
    parse_csv,
    parse_xlsx,
)
from .text_parsers import parse_html, parse_text

_OLE2_MAGIC = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"
_ZIP_MAGIC = b"PK\x03\x04"
_PNG_SIG = b"\x89PNG\r\n\x1a\n"
_PNG_END = b"IEND\xaeB`\x82"
_JPEG_SIG = b"\xff\xd8\xff"
_MAX_OLE_IMAGES = 64
_MAX_SINGLE_EMBED_IMAGE = 8 * 1024 * 1024
_MAX_RTF_DEPTH = 256
_MAX_RTF_BYTES = MAX_PART_BYTES
_MAX_OLE_ET_BYTES = MAX_PART_BYTES

_WPS_HTML_SNIFF_RE = re.compile(rb"^\s*(?:<!doctype\s+html|<html|<table|mime-version:)", re.IGNORECASE)
_UTF16_RUN_RE = re.compile(rb"(?:[\x20-\x7e\x09\x0a\x0d]\x00|[\x00-\xff][\x4e-\x9f\x30-\x30\xff-\xff]){4,}")
_PRINTABLE_FILTER_RE = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
_WPS_METADATA_PREFIXES = ("KSO_", "__WPP", "___PPT", "Root Entry")


def _peek_header(source, size=64):
    if isinstance(source, (bytes, bytearray, memoryview)):
        return bytes(source[:size])
    with open(source, "rb") as handle:
        return handle.read(size)


def _open_ole(source):
    if not OLEFILE_AVAILABLE or olefile is None:
        raise ValueError("unsupported_wps_binary")
    if isinstance(source, (bytes, bytearray, memoryview)):
        return olefile.OleFileIO(io.BytesIO(source))
    return olefile.OleFileIO(source)


def _read_ole_stream(ole, name, max_bytes=MAX_PART_BYTES):
    if not ole.exists(name):
        return None
    size = ole.get_size(name)
    if size > max_bytes:
        raise ValueError("document_too_complex")
    with ole.openstream(name) as stream:
        data = stream.read(max_bytes + 1)
    if len(data) > max_bytes:
        raise ValueError("document_too_complex")
    return data


def _check_ole_not_encrypted(ole):
    if ole.exists("EncryptedPackage") or ole.exists("EncryptionInfo"):
        raise ValueError("encrypted_document")


def _find_jpeg_end(blob, start, limit_end):
    """Walk JPEG segment headers (skipping APP/EXIF payloads and entropy scan data)
    to locate the true outer EOI (0xFF 0xD9) without stopping inside an EXIF thumbnail."""
    pos = start + 2  # skip SOI (0xFF 0xD8)
    while pos + 1 < limit_end:
        if blob[pos] != 0xFF:
            return -1
        while pos < limit_end and blob[pos] == 0xFF:
            pos += 1
        if pos >= limit_end:
            return -1
        marker = blob[pos]
        pos += 1
        if marker == 0xD9:  # EOI
            return pos
        if marker == 0xD8 or marker == 0x00:  # unexpected nested SOI or stuffed byte
            return -1
        if marker == 0x01 or 0xD0 <= marker <= 0xD7:  # TEM / RST0..RST7 (no length)
            continue
        # Variable-length segment (APP0..APP15, DQT, DHT, SOFn, SOS, COM, etc.)
        if pos + 2 > limit_end:
            return -1
        seg_len = (blob[pos] << 8) | blob[pos + 1]
        if seg_len < 2 or pos + seg_len > limit_end:
            return -1
        pos += seg_len
        if marker == 0xDA:  # Start of Scan (SOS): skip entropy-coded data
            found_marker = False
            while pos < limit_end:
                ff = blob.find(b"\xff", pos, limit_end)
                if ff < 0 or ff + 1 >= limit_end:
                    return -1
                nxt = blob[ff + 1]
                if nxt == 0x00 or 0xD0 <= nxt <= 0xD7:
                    pos = ff + 2
                    continue
                if nxt == 0xFF:
                    pos = ff + 1
                    continue
                pos = ff
                found_marker = True
                break
            if not found_marker:
                return -1
    return -1


def _extract_embedded_images_from_bytes(blob, limit=_MAX_OLE_IMAGES):
    """Strict single-pass O(n) bounded scanner extracting PNG/JPEG images from OLE streams."""
    images = []
    if not blob or len(blob) < 32:
        return images
    pos = 0
    total = len(blob)
    png_idx = blob.find(_PNG_SIG, 0)
    jpg_idx = blob.find(_JPEG_SIG, 0)
    while pos < total and len(images) < limit:
        if png_idx != -1 and png_idx < pos:
            png_idx = blob.find(_PNG_SIG, pos)
        if jpg_idx != -1 and jpg_idx < pos:
            jpg_idx = blob.find(_JPEG_SIG, pos)
        if png_idx < 0 and jpg_idx < 0:
            break
        if png_idx >= 0 and (jpg_idx < 0 or png_idx < jpg_idx):
            end_idx = blob.find(_PNG_END, png_idx + len(_PNG_SIG))
            if end_idx < 0:
                pos = png_idx + len(_PNG_SIG)
                continue
            end_pos = end_idx + len(_PNG_END)
            if 64 <= end_pos - png_idx <= _MAX_SINGLE_EMBED_IMAGE:
                images.append((IMAGE_PNG_MIME, blob[png_idx:end_pos]))
            pos = end_pos
        else:
            # Walk JPEG segments bounded by _MAX_SINGLE_EMBED_IMAGE so EXIF
            # thumbnails' internal 0xFF 0xD9 markers do not truncate the image.
            search_end = min(total, jpg_idx + _MAX_SINGLE_EMBED_IMAGE)
            end_pos = _find_jpeg_end(blob, jpg_idx, search_end)
            if end_pos < 0:
                pos = jpg_idx + len(_JPEG_SIG)
                continue
            if 64 <= end_pos - jpg_idx <= _MAX_SINGLE_EMBED_IMAGE:
                images.append((IMAGE_JPEG_MIME, blob[jpg_idx:end_pos]))
            pos = end_pos
    return images


def _emit_ole_embedded_images(ole, prefix, ocr_sink, stream_candidates=("Data", "Pictures", "1Table", "0Table")):
    budget = _new_ocr_budget()
    seen_streams = set()
    img_idx = 0
    for name in stream_candidates:
        if name in seen_streams or not ole.exists(name):
            continue
        seen_streams.add(name)
        try:
            data = _read_ole_stream(ole, name)
        except ValueError:
            continue
        if not data:
            continue
        for _, payload in _extract_embedded_images_from_bytes(data):
            img_idx += 1
            _emit_media_ocr(
                ocr_sink,
                budget,
                0,
                payload,
                reason="embedded_image",
                vision_mode="describe",
                source_path=f"{prefix}:media:{img_idx}",
                heading_path="",
            )
    if budget["rendered"]:
        _stats_add_ocr_pages(budget["rendered"])
    if budget["skipped_images"]:
        _stats_add_skipped(images=budget["skipped_images"])
    for item in budget["skipped"]:
        _stats_add_ocr_skip(item["page_number"], item["reason"])


def _ooxml_kind(source):
    """Inspect a ZIP archive safely through _OoxmlArchive to detect OOXML kind."""
    with _OoxmlArchive(source) as archive:
        if archive.has("word/document.xml"):
            return "docx"
        if archive.has("xl/workbook.xml"):
            return "xlsx"
        if archive.has("ppt/presentation.xml"):
            return "pptx"
    return ""


def _parse_ooxml_wps(source, filename, default_kind, row_sink=None, ocr_sink=None):
    kind = _ooxml_kind(source) or default_kind
    if kind == "docx":
        return parse_docx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if kind == "xlsx":
        return parse_xlsx(source, filename, row_sink=row_sink)
    if kind == "pptx":
        return parse_pptx(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    raise ValueError("invalid_archive")


# ---------------------------------------------------------------------------
# RTF parser (single-pass O(n), supports Chinese CP936/GB18030 & \uN escapes)
# ---------------------------------------------------------------------------

_RTF_SKIP_DESTS = {
    "fonttbl", "colortbl", "stylesheet", "info", "pict", "object",
    "header", "footer", "headerl", "headerr", "headerf",
    "footerl", "footerr", "footerf", "listtable", "listoverridetable",
    "rsidtbl", "generator", "xmlnstbl", "datastore", "themedata",
    "colorschememapping", "latentstyles", "mmathPr",
}


def _source_size_bytes(source):
    if isinstance(source, (bytes, bytearray, memoryview)):
        return len(source)
    if isinstance(source, (str, os.PathLike)):
        return os.path.getsize(source)
    if hasattr(source, "seek") and hasattr(source, "tell"):
        pos = source.tell()
        try:
            source.seek(0, io.SEEK_END)
            return source.tell()
        finally:
            source.seek(pos)
    return -1


def _parse_rtf_document(raw_bytes, filename, row_sink=None):
    if len(raw_bytes) > _MAX_RTF_BYTES:
        raise ValueError("document_too_complex")
    text = raw_bytes.decode("latin-1", errors="ignore")
    n = len(text)
    i = 0
    stack = []
    skip_group = False
    uc_skip = 1
    out_chars = []
    max_out_chars = MAX_TOTAL_BLOCKS * 256
    hex_buf = bytearray()

    def flush_hex():
        if not hex_buf:
            return
        try:
            decoded = bytes(hex_buf).decode("gb18030")
        except UnicodeDecodeError:
            decoded = bytes(hex_buf).decode("cp1252", errors="ignore")
        out_chars.append(decoded)
        hex_buf.clear()

    while i < n and len(out_chars) < max_out_chars:
        ch = text[i]
        if ch == "{":
            flush_hex()
            if len(stack) >= _MAX_RTF_DEPTH:
                raise ValueError("document_too_complex")
            stack.append((skip_group, uc_skip))
            i += 1
            continue
        if ch == "}":
            flush_hex()
            if stack:
                skip_group, uc_skip = stack.pop()
            i += 1
            continue
        if ch in ("\r", "\n"):
            i += 1
            continue
        if ch == "\\":
            i += 1
            if i >= n:
                break
            nxt = text[i]
            if nxt in ("\\", "{", "}"):
                flush_hex()
                if not skip_group:
                    out_chars.append(nxt)
                i += 1
                continue
            if nxt == "*":
                flush_hex()
                skip_group = True
                i += 1
                continue
            if nxt == "'":
                if i + 2 < n:
                    try:
                        b = int(text[i + 1:i + 3], 16)
                        if not skip_group:
                            hex_buf.append(b)
                    except ValueError:
                        pass
                    i += 3
                else:
                    i += 1
                continue
            if nxt == "~":
                flush_hex()
                if not skip_group:
                    out_chars.append(" ")
                i += 1
                continue
            if nxt in ("\r", "\n"):
                flush_hex()
                if not skip_group:
                    out_chars.append("\n")
                i += 1
                continue
            # Control word: letters + optional signed integer + optional single space.
            word_start = i
            while i < n and text[i].isalpha():
                i += 1
            word = text[word_start:i]
            num_start = i
            if i < n and text[i] == "-":
                i += 1
            while i < n and text[i].isdigit():
                i += 1
            param = text[num_start:i]
            if i < n and text[i] == " ":
                i += 1
            if not word:
                i += 1
                continue
            if word in _RTF_SKIP_DESTS:
                flush_hex()
                skip_group = True
                continue
            if skip_group:
                continue
            if word == "uc" and param:
                try:
                    uc_skip = max(0, int(param))
                except ValueError:
                    pass
                continue
            if word == "u" and param:
                flush_hex()
                try:
                    code = int(param)
                    if code < 0:
                        code += 65536
                    if 0 <= code <= 0x10FFFF:
                        out_chars.append(chr(code))
                except ValueError:
                    pass
                # Skip uc_skip fallback ANSI characters (each \'xx counts as 1 char).
                skipped = 0
                while skipped < uc_skip and i < n:
                    if text[i] == "\\" and i + 3 < n and text[i + 1] == "'":
                        i += 4
                        skipped += 1
                    elif text[i] in ("{", "}"):
                        break
                    else:
                        i += 1
                        skipped += 1
                continue
            flush_hex()
            if word in ("par", "line"):
                out_chars.append("\n")
            elif word == "tab":
                out_chars.append("\t")
            elif word == "cell":
                out_chars.append("\x07")
            elif word == "row":
                out_chars.append("\x07\x07\n")
            continue
        if not skip_group:
            flush_hex()
            out_chars.append(ch)
        i += 1

    flush_hex()
    full_text = "".join(out_chars)
    return _blocks_from_wps_text(full_text, filename, row_sink=row_sink)


# ---------------------------------------------------------------------------
# OLE2 legacy .wps parser (Word 97-2003 FIB + Clx/PlcPcd + WPS fallback)
# ---------------------------------------------------------------------------

def _extract_word_fib_piece_text(word_doc, table_stream):
    """Extract ordered text from Word/WPS binary WordDocument + Table streams.

    Implements MS-DOC FIB + Clx (PlcPcd) piece-table decoding in O(n) single pass.
    Returns extracted text string (preserving \\r paragraph breaks and \\x07
    table cell markers) or empty string if the stream does not contain a valid FIB.
    """
    if not word_doc or len(word_doc) < 0x200:
        return ""
    w_ident = struct.unpack_from("<H", word_doc, 0)[0]
    if w_ident != 0xA5EC:
        return ""
    flags = struct.unpack_from("<H", word_doc, 0x000A)[0]
    if flags & 0x0100:  # fEncrypted
        raise ValueError("encrypted_document")
    if not table_stream:
        return ""
    # In Word 97+ FIB: FibRgFcLcb97 starts at offset 0x009A (after FibBase 32B +
    # csw 2B + FibRgW97 28B + cslw 2B + FibRgLw97 88B + cbRgFcLcb 2B = 154 = 0x9A).
    # fcClx is entry index 33 (offset 0x01A2), lcbClx is at 0x01A6.
    if len(word_doc) < 0x01AA:
        return ""
    fc_clx, lcb_clx = struct.unpack_from("<II", word_doc, 0x01A2)
    if lcb_clx == 0 or fc_clx + lcb_clx > len(table_stream):
        return ""
    clx = table_stream[fc_clx:fc_clx + lcb_clx]
    pos = 0
    clx_len = len(clx)
    # Skip optional Prc entries (clxt == 0x01).
    while pos < clx_len and clx[pos] == 0x01:
        if pos + 3 > clx_len:
            return ""
        cb_grpprl = struct.unpack_from("<H", clx, pos + 1)[0]
        pos += 3 + cb_grpprl
    if pos + 5 > clx_len or clx[pos] != 0x02:
        return ""
    lcb_pcd = struct.unpack_from("<I", clx, pos + 1)[0]
    plc_start = pos + 5
    if plc_start + lcb_pcd > clx_len or lcb_pcd < 12:
        return ""
    # PlcPcd layout: (n + 1) uint32 CPs followed by n 8-byte PCD structs.
    # Total bytes: 4*(n+1) + 8*n = 12*n + 4 => n = (lcb_pcd - 4) // 12.
    if (lcb_pcd - 4) % 12 != 0:
        return ""
    piece_count = (lcb_pcd - 4) // 12
    cp_array_len = (piece_count + 1) * 4
    # MS-DOC FibRgLw97 character counts at 0x004C..0x006B (ccpText..ccpHdrTxbx).
    # When populated (real Word/WPS binary files), clamp total CPs to the sum of
    # document stories so trailing scratch/metadata pieces are never indexed.
    max_cp_limit = 0
    if len(word_doc) >= 0x006C:
        ccp_values = struct.unpack_from("<8I", word_doc, 0x004C)
        if 0 < ccp_values[0] <= 20_000_000:
            max_cp_limit = sum(v for v in ccp_values if v <= 20_000_000)
    parts = []
    total_chars = 0
    max_total_chars = MAX_TOTAL_BLOCKS * 256
    for idx in range(piece_count):
        cp_start, cp_end = struct.unpack_from("<II", clx, plc_start + idx * 4)
        if max_cp_limit > 0:
            if cp_start >= max_cp_limit:
                break
            cp_end = min(cp_end, max_cp_limit)
        char_count = cp_end - cp_start
        if char_count <= 0 or char_count > 10_000_000:
            continue
        pcd_off = plc_start + cp_array_len + idx * 8
        fc_compressed = struct.unpack_from("<I", clx, pcd_off + 2)[0]
        is_ansi = bool(fc_compressed & 0x40000000)
        if is_ansi:
            byte_off = (fc_compressed & 0x3FFFFFFF) // 2
            byte_len = char_count
            if byte_off + byte_len > len(word_doc):
                continue
            chunk = word_doc[byte_off:byte_off + byte_len]
            try:
                piece_text = chunk.decode("gb18030")
            except UnicodeDecodeError:
                piece_text = chunk.decode("cp1252", errors="ignore")
        else:
            byte_off = fc_compressed & 0x3FFFFFFF
            byte_len = char_count * 2
            if byte_off + byte_len > len(word_doc):
                continue
            piece_text = word_doc[byte_off:byte_off + byte_len].decode("utf-16le", errors="ignore")
        parts.append(piece_text)
        total_chars += len(piece_text)
        if total_chars >= max_total_chars:
            break
    return "".join(parts)


def _extract_wps_fallback_utf16(blob):
    """Fallback extractor for non-FIB native Kingsoft WPS binary streams."""
    lines = []
    for match in _UTF16_RUN_RE.finditer(blob):
        raw = match.group(0)
        if len(raw) % 2 != 0:
            raw = raw[:-1]
        decoded = raw.decode("utf-16le", errors="ignore")
        cleaned = _collapse(_PRINTABLE_FILTER_RE.sub(" ", decoded))
        if len(cleaned) >= 2 and not cleaned.startswith(_WPS_METADATA_PREFIXES):
            lines.append(cleaned)
            if len(lines) >= MAX_TOTAL_BLOCKS:
                break
    return "\n".join(lines)


def _blocks_from_wps_text(raw_text, filename, row_sink=None):
    """Split extracted WPS text (with \\x07 table cell markers) into paragraph & table blocks."""
    # Strip nested Word/WPS field code instructions (\x13 .. \x14 .. \x15) in O(n),
    # keeping only visible display text outside instruction spans.
    cleaned_chars = []
    field_stack = []  # True while reading instruction (before \x14), False for visible result
    instr_depth = 0
    for ch in raw_text:
        if ch == "\x13":
            field_stack.append(True)
            instr_depth += 1
            continue
        if ch == "\x14":
            if field_stack and field_stack[-1]:
                field_stack[-1] = False
                instr_depth -= 1
            continue
        if ch == "\x15":
            if field_stack and field_stack.pop():
                instr_depth -= 1
            continue
        if instr_depth == 0:
            cleaned_chars.append(ch)
    text = "".join(cleaned_chars).replace("\r\n", "\n").replace("\r", "\n")

    blocks = []
    title = os.path.splitext(os.path.basename(filename))[0]
    row_budget = [MAX_TABLE_ROWS]
    table_index = 0
    pending_table_rows = []
    current_row = []

    def flush_table():
        nonlocal table_index, pending_table_rows, current_row
        if current_row:
            pending_table_rows.append(current_row)
            current_row = []
        if not pending_table_rows:
            return
        table_index += 1
        header = pending_table_rows[0]
        data_rows = pending_table_rows[1:]
        sheet_name = f"表格{table_index}"
        table_blocks, _ = _emit_structured_table(
            row_sink, row_budget, sheet_name, "", header, data_rows, f"wps-tbl-{table_index}",
        )
        blocks.extend(table_blocks)
        pending_table_rows = []

    # Process line by line; lines containing \x07 represent Word/WPS table cells & rows.
    for raw_line in text.split("\n"):
        if "\x07" in raw_line:
            segments = raw_line.split("\x07")
            # A row terminator in Word/WPS binary appears as trailing empty cell after last cell (\x07\x07).
            idx = 0
            while idx < len(segments):
                seg = _collapse(_PRINTABLE_FILTER_RE.sub(" ", segments[idx]))
                if idx == len(segments) - 1:
                    if seg:
                        current_row.append(seg)
                else:
                    if seg == "" and current_row:
                        pending_table_rows.append(current_row)
                        current_row = []
                    elif seg != "":
                        current_row.append(seg)
                idx += 1
            if current_row and raw_line.endswith("\x07\x07"):
                pending_table_rows.append(current_row)
                current_row = []
            continue
        if pending_table_rows or current_row:
            flush_table()
        paragraph = _collapse(_PRINTABLE_FILTER_RE.sub(" ", raw_line))
        if not paragraph:
            continue
        if not blocks:
            title = paragraph[:120]
        blocks.append(block(
            f"wps-p-{len(blocks)}", "paragraph", paragraph[:MAX_BLOCK_CHARS],
            "", 0, f"wps:p:{len(blocks) + 1}",
        ))
        if len(blocks) >= MAX_TOTAL_BLOCKS:
            break

    if pending_table_rows or current_row:
        flush_table()
    return blocks, title


def _parse_ole_wps(source, filename, row_sink=None, ocr_sink=None):
    with _open_ole(source) as ole:
        _check_ole_not_encrypted(ole)
        extracted = ""
        word_doc = _read_ole_stream(ole, "WordDocument")
        if word_doc:
            flags = struct.unpack_from("<H", word_doc, 0x000A)[0] if len(word_doc) >= 12 else 0
            table_name = "1Table" if (flags & 0x0200) else "0Table"
            alt_table_name = "0Table" if table_name == "1Table" else "1Table"
            table_stream = _read_ole_stream(ole, table_name)
            if not table_stream:
                table_stream = _read_ole_stream(ole, alt_table_name)
            extracted = _extract_word_fib_piece_text(word_doc, table_stream)
            if not extracted:
                extracted = _extract_wps_fallback_utf16(word_doc)
        if not extracted:
            # Native older Kingsoft WPS stream names ("Contents", "Content", "Text").
            for candidate in ("Contents", "Content", "Text"):
                stream_bytes = _read_ole_stream(ole, candidate)
                if stream_bytes:
                    extracted = _extract_wps_fallback_utf16(stream_bytes)
                    if extracted:
                        break
        _emit_ole_embedded_images(ole, "wps", ocr_sink, ("Data", "Pictures", "WordDocument"))
        if not extracted.strip():
            return [], os.path.splitext(os.path.basename(filename))[0]
        return _blocks_from_wps_text(extracted, filename, row_sink=row_sink)


def parse_wps(source, filename, row_sink=None, ocr_sink=None):
    header = _peek_header(source)
    if header.startswith(_ZIP_MAGIC):
        return _parse_ooxml_wps(source, filename, "docx", row_sink=row_sink, ocr_sink=ocr_sink)
    if header.startswith(_OLE2_MAGIC):
        return _parse_ole_wps(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if header.lstrip().startswith(b"{\\rtf"):
        return _parse_rtf_document(_source_bytes(source), filename, row_sink=row_sink)
    if _WPS_HTML_SNIFF_RE.match(header):
        return parse_html(source, filename, ocr_sink=ocr_sink)
    raw = _source_bytes(source)
    # Plain text saved with .wps extension (UTF-8 / GB18030 without null bytes).
    if b"\x00" not in raw[:4096]:
        return parse_text(raw)
    raise ValueError("unsupported_wps_binary")


# ---------------------------------------------------------------------------
# OLE2 legacy .et parser (BIFF8 Workbook via BSD xlrd -> unified Table pipeline)
# ---------------------------------------------------------------------------

def _format_xlrd_cell(cell, datemode):
    ctype = cell.ctype
    val = cell.value
    if ctype == xlrd.XL_CELL_EMPTY or ctype == xlrd.XL_CELL_BLANK:
        return ""
    if ctype == xlrd.XL_CELL_TEXT:
        return _table_cell(str(val))
    if ctype == xlrd.XL_CELL_NUMBER:
        if isinstance(val, float) and val.is_integer():
            return str(int(val))
        return f"{val:g}"
    if ctype == xlrd.XL_CELL_DATE:
        try:
            dt = xlrd.xldate_as_tuple(val, datemode)
            if dt[3] == 0 and dt[4] == 0 and dt[5] == 0:
                return f"{dt[0]:04d}-{dt[1]:02d}-{dt[2]:02d}"
            return datetime(*dt).strftime("%Y-%m-%d %H:%M:%S")
        except Exception:  # noqa: BLE001
            return str(val)
    if ctype == xlrd.XL_CELL_BOOLEAN:
        return "TRUE" if val else "FALSE"
    return _table_cell(str(val))


def _parse_ole_et(source, filename, row_sink=None, ocr_sink=None):
    if not XLRD_AVAILABLE or xlrd is None:
        raise ValueError("unsupported_wps_binary")
    src_size = _source_size_bytes(source)
    if src_size > _MAX_OLE_ET_BYTES:
        raise ValueError("document_too_complex")
    is_path = isinstance(source, (str, os.PathLike))
    raw = None if is_path else _source_bytes(source)
    if raw is not None and len(raw) > _MAX_OLE_ET_BYTES:
        raise ValueError("document_too_complex")
    ole_target = source if is_path else raw
    if OLEFILE_AVAILABLE and olefile is not None:
        with _open_ole(ole_target) as ole:
            _check_ole_not_encrypted(ole)
            for wb_stream in ("Workbook", "Book"):
                if ole.exists(wb_stream) and ole.get_size(wb_stream) > _MAX_OLE_ET_BYTES:
                    raise ValueError("document_too_complex")
            _emit_ole_embedded_images(ole, "et", ocr_sink, ("Pictures", "Workbook", "Book"))
    try:
        if is_path:
            wb = xlrd.open_workbook(filename=os.fspath(source), on_demand=True)
        else:
            wb = xlrd.open_workbook(file_contents=raw, on_demand=True)
    except xlrd.biffh.XLRDError as error:
        if "encrypted" in str(error).lower():
            raise ValueError("encrypted_document") from error
        raise ValueError("unsupported_wps_binary") from error

    blocks = []
    title = os.path.splitext(os.path.basename(filename))[0]
    row_budget = [MAX_TABLE_ROWS]
    total_sheets = wb.nsheets
    try:
        for sheet_idx in range(min(total_sheets, MAX_XLSX_SHEETS)):
            sheet = wb.sheet_by_index(sheet_idx)
            try:
                sheet_name = sheet.name or f"Sheet{sheet_idx + 1}"
                ncols = min(sheet.ncols, MAX_XLSX_COLUMNS)
                nrows = sheet.nrows
                if nrows == 0 or ncols == 0:
                    continue
                header_row_idx = -1
                header_values = []
                for r in range(min(nrows, 20)):
                    vals = [_format_xlrd_cell(sheet.cell(r, c), wb.datemode) for c in range(ncols)]
                    if any(vals):
                        header_row_idx = r
                        header_values = vals
                        break
                if header_row_idx < 0:
                    continue
                headers = _normalize_table_headers(header_values)
                data_row_count = max(0, nrows - header_row_idx - 1)
                metadata_only = data_row_count >= STORAGE_METADATA_MIN_ROWS
                sampled_only = (not metadata_only) and data_row_count > STORAGE_FULL_MAX_ROWS

                sink = SheetRowSink(row_sink, sheet_name, row_budget) if (row_sink and not metadata_only) else None
                if sink is not None:
                    sink.set_header(headers)

                indexed_rows = []
                sample_rows = []
                truncated = False
                parsed_count = 0
                for r in range(header_row_idx + 1, nrows):
                    row_vals = [_format_xlrd_cell(sheet.cell(r, c), wb.datemode) for c in range(ncols)]
                    if not any(row_vals):
                        continue
                    parsed_count += 1
                    if len(sample_rows) < TABLE_SAMPLE_ROWS:
                        sample_rows.append(" | ".join(row_vals))
                    if sink is not None:
                        if not sink.add(r + 1, row_vals):
                            truncated = True
                            break
                    if not metadata_only and not sampled_only:
                        if len(indexed_rows) < MAX_XLSX_ROWS:
                            indexed_rows.append(row_vals)
                        else:
                            truncated = True
                    elif sampled_only and len(indexed_rows) < TABLE_SAMPLE_ROWS:
                        indexed_rows.append(row_vals)
                if sink is not None:
                    sink.finish(truncated)

                if indexed_rows:
                    sheet_blocks = _emit_table_blocks(
                        f"et-{sheet_idx}", sheet_name, sheet_name, headers, indexed_rows,
                        header_row_idx + 2, max(1, MAX_TOTAL_BLOCKS - len(blocks)),
                    )
                    blocks.extend(sheet_blocks)
                else:
                    blocks.append(block(
                        f"et-{sheet_idx}-header", "table", " | ".join(headers),
                        sheet_name, 0, f"sheet:{sheet_name}!A1",
                    ))

                parse_status = "metadata" if metadata_only else ("sampled" if sampled_only else ("truncated" if truncated else "parsed"))
                meta = docreader_pb2.SheetMeta(
                    name=sheet_name, header=headers, declared_rows=nrows, total_rows=nrows,
                    parsed_rows=sink.parsed if sink is not None else len(indexed_rows),
                    column_count=len(headers), header_row=header_row_idx + 1,
                    parse_status=parse_status, truncated=truncated or sampled_only,
                    sample_rows=sample_rows, source_path=f"sheet:{sheet_name}!A1",
                    stats_source="scanned",
                )
                _stats_add_sheet(meta)
                if len(blocks) >= MAX_TOTAL_BLOCKS:
                    break
            finally:
                wb.unload_sheet(sheet_idx)
    finally:
        wb.release_resources()
    return blocks, title


def parse_et(source, filename, row_sink=None, ocr_sink=None):
    header = _peek_header(source)
    if header.startswith(_ZIP_MAGIC):
        return _parse_ooxml_wps(source, filename, "xlsx", row_sink=row_sink, ocr_sink=ocr_sink)
    if header.startswith(_OLE2_MAGIC):
        return _parse_ole_et(source, filename, row_sink=row_sink, ocr_sink=ocr_sink)
    if _WPS_HTML_SNIFF_RE.match(header):
        return parse_html(source, filename, ocr_sink=ocr_sink)
    raw = _source_bytes(source)
    if b"\x00" not in raw[:4096]:
        return parse_csv(raw, filename, row_sink=row_sink)
    raise ValueError("unsupported_wps_binary")


# ---------------------------------------------------------------------------
# OLE2 legacy .dps parser (PowerPoint / WPS binary record tree + Pictures)
# ---------------------------------------------------------------------------

_RT_DOCUMENT_CONTAINER = 0x03E8
_RT_SLIDE_CONTAINER = 0x03EE
_RT_NOTES_CONTAINER = 0x03F0
_RT_SLIDE_PERSIST_ATOM = 0x03F3
_RT_MAIN_MASTER_CONTAINER = 0x03F8
_RT_HANDOUT_CONTAINER = 0x0FC9
_RT_SLIDE_LIST_WITH_TEXT = 0x0FF0
_RT_TEXT_CHARS_ATOM = 0x0FA0
_RT_TEXT_BYTES_ATOM = 0x0FA8
_RT_PROG_TAGS = 0x1388
_RT_PROG_STRING_TAG = 0x1389
_RT_PROG_BINARY_TAG = 0x138A
_RT_PERSIST_DIRECTORY_ATOM = 0x1772

# Containers that hold template masters, notes masters, or internal Kingsoft/MS
# metadata (CString ProgTags such as KSO_WM_UNIT_* / __WPP10_Linux) and must
# never be indexed as slide body content.
_RT_SKIP_CONTAINERS = {
    _RT_MAIN_MASTER_CONTAINER,
    _RT_HANDOUT_CONTAINER,
    _RT_NOTES_CONTAINER,
    _RT_PROG_TAGS,
    _RT_PROG_STRING_TAG,
    _RT_PROG_BINARY_TAG,
}


def _decode_ppt_text_atom(rec_type, raw_bytes):
    if rec_type == _RT_TEXT_CHARS_ATOM:
        return raw_bytes.decode("utf-16le", errors="ignore")
    try:
        return raw_bytes.decode("gb18030")
    except UnicodeDecodeError:
        return raw_bytes.decode("latin-1", errors="ignore")


def _clean_ppt_lines(raw_text):
    lines = []
    for line in raw_text.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        cleaned = _collapse(_PRINTABLE_FILTER_RE.sub(" ", line))
        if cleaned:
            lines.append(cleaned)
    return lines


def _extract_slide_text_atoms(data, start, end, out_lines, depth=0):
    """Single-pass O(n) extractor for TextCharsAtom/TextBytesAtom inside one SlideContainer."""
    if depth > 24:
        return
    pos = start
    while pos + 8 <= end:
        ver_inst, rec_type, rec_len = struct.unpack_from("<HHI", data, pos)
        body_start = pos + 8
        body_end = body_start + rec_len
        if body_end > end:
            break
        if rec_type in _RT_SKIP_CONTAINERS:
            pos = body_end
            continue
        rec_ver = ver_inst & 0x000F
        if rec_type in (_RT_TEXT_CHARS_ATOM, _RT_TEXT_BYTES_ATOM):
            out_lines.extend(_clean_ppt_lines(_decode_ppt_text_atom(rec_type, data[body_start:body_end])))
        elif rec_ver == 0x0F:
            _extract_slide_text_atoms(data, body_start, body_end, out_lines, depth + 1)
        pos = body_end


def _parse_persist_directory(data, start, end, persist_map):
    """Decode PersistDirectoryAtom (0x1772): maps persist_id -> stream offset."""
    pos = start
    while pos + 4 <= end:
        entry = struct.unpack_from("<I", data, pos)[0]
        pos += 4
        persist_id = entry & 0x000FFFFF
        count = (entry >> 20) & 0x00000FFF
        if pos + count * 4 > end:
            break
        for i in range(count):
            offset = struct.unpack_from("<I", data, pos + i * 4)[0]
            persist_map[persist_id + i] = offset
        pos += count * 4


def _parse_slide_list_with_text(data, start, end):
    """Extract ordered [(persist_id, inline_lines)] from DocumentContainer's SlideListWithText(inst=0)."""
    entries = []
    pos = start
    while pos + 8 <= end and len(entries) <= MAX_PPTX_SLIDES:
        ver_inst, rec_type, rec_len = struct.unpack_from("<HHI", data, pos)
        body_start = pos + 8
        body_end = body_start + rec_len
        if body_end > end:
            break
        if rec_type == _RT_SLIDE_PERSIST_ATOM and rec_len >= 4:
            persist_id = struct.unpack_from("<I", data, body_start)[0]
            entries.append([persist_id, []])
        elif rec_type in (_RT_TEXT_CHARS_ATOM, _RT_TEXT_BYTES_ATOM) and entries:
            entries[-1][1].extend(_clean_ppt_lines(_decode_ppt_text_atom(rec_type, data[body_start:body_end])))
        pos = body_end
    return entries


def _extract_ppt_slides(ppt_stream):
    """Single-pass O(n) active slide text extractor for OLE2 .dps / PPT streams.

    Only reads actual SlideContainer (0x03EE) and DocumentContainer's
    SlideListWithText(inst=0) — ignoring MainMaster (0x03F8), Handout (0x0FC9),
    NotesMaster (0x03F0), ProgTags (0x1388), and CString (0x0FBA) metadata.
    """
    n = len(ppt_stream)
    pos = 0
    persist_map = {}
    slide_list_entries = None
    slide_containers_by_offset = {}
    slide_containers_order = []

    while pos + 8 <= n:
        ver_inst, rec_type, rec_len = struct.unpack_from("<HHI", ppt_stream, pos)
        body_start = pos + 8
        body_end = body_start + rec_len
        if body_end > n:
            break
        if rec_type == _RT_PERSIST_DIRECTORY_ATOM:
            _parse_persist_directory(ppt_stream, body_start, body_end, persist_map)
        elif rec_type == _RT_SLIDE_CONTAINER:
            slide_containers_by_offset[pos] = (body_start, body_end)
            slide_containers_order.append((body_start, body_end))
        elif rec_type == _RT_DOCUMENT_CONTAINER and (ver_inst & 0x000F) == 0x0F:
            # Scan immediate children of DocumentContainer for SlideListWithText(inst=0).
            dpos = body_start
            while dpos + 8 <= body_end:
                d_vi, d_rt, d_rl = struct.unpack_from("<HHI", ppt_stream, dpos)
                d_bs = dpos + 8
                d_be = d_bs + d_rl
                if d_be > body_end:
                    break
                if d_rt == _RT_SLIDE_LIST_WITH_TEXT and (d_vi >> 4) == 0:
                    slide_list_entries = _parse_slide_list_with_text(ppt_stream, d_bs, d_be)
                dpos = d_be
        pos = body_end

    slides = []
    if slide_list_entries is not None:
        for persist_id, inline_lines in slide_list_entries[:MAX_PPTX_SLIDES]:
            lines = list(inline_lines)
            seen = set(lines)
            offset = persist_map.get(persist_id)
            if offset is not None and offset in slide_containers_by_offset:
                bs, be = slide_containers_by_offset[offset]
                container_lines = []
                _extract_slide_text_atoms(ppt_stream, bs, be, container_lines)
                for line in container_lines:
                    if line not in seen:
                        seen.add(line)
                        lines.append(line)
            slides.append(lines)
        return slides

    # Fallback for simplified PPT streams without DocumentContainer/PersistDirectory.
    for bs, be in slide_containers_order[:MAX_PPTX_SLIDES]:
        lines = []
        _extract_slide_text_atoms(ppt_stream, bs, be, lines)
        slides.append(lines)
    return slides


def _extract_ole_dps_images(ole):
    if not ole.exists("Pictures"):
        return []
    try:
        data = _read_ole_stream(ole, "Pictures")
    except ValueError:
        return []
    return _extract_embedded_images_from_bytes(data)


def _parse_ole_dps(source, filename, ocr_sink=None):
    with _open_ole(source) as ole:
        _check_ole_not_encrypted(ole)
        ppt_stream = _read_ole_stream(ole, "PowerPoint Document")
        slides = _extract_ppt_slides(ppt_stream) if ppt_stream else []
        pictures = _extract_ole_dps_images(ole)

    blocks = []
    title = os.path.splitext(os.path.basename(filename))[0]
    for idx, texts in enumerate(slides, start=1):
        if not texts:
            continue
        heading = texts[0][:120]
        if idx == 1 and heading:
            title = heading
        for line_idx, line in enumerate(texts):
            blocks.append(block(
                f"dps-s{idx}-{line_idx}",
                "heading" if line_idx == 0 else "paragraph",
                line[:MAX_BLOCK_CHARS],
                heading,
                idx,
                f"dps:slide:{idx}",
            ))
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
        if len(blocks) >= MAX_TOTAL_BLOCKS:
            break

    budget = _new_ocr_budget()
    slide_count = max(len(slides), 1)
    for img_idx, (_, payload) in enumerate(pictures, start=1):
        page_num = img_idx if img_idx <= slide_count else slide_count
        slide_has_text = (page_num - 1) < len(slides) and bool(slides[page_num - 1])
        use_media_path = slide_has_text or (img_idx > slide_count)
        reason = "embedded_image" if use_media_path else "image_slide"
        vision_mode = "describe" if use_media_path else "ocr"
        source_path = f"dps:media:{img_idx}" if use_media_path else ""
        heading = slides[page_num - 1][0][:120] if slide_has_text else ""
        _emit_media_ocr(
            ocr_sink,
            budget,
            page_num,
            payload,
            reason=reason,
            vision_mode=vision_mode,
            source_path=source_path,
            heading_path=heading,
        )
    if budget["rendered"]:
        _stats_add_ocr_pages(budget["rendered"])
    if budget["skipped_images"]:
        _stats_add_skipped(images=budget["skipped_images"])
    for item in budget["skipped"]:
        _stats_add_ocr_skip(item["page_number"], item["reason"])
    return blocks, title


def parse_dps(source, filename, row_sink=None, ocr_sink=None):
    header = _peek_header(source)
    if header.startswith(_ZIP_MAGIC):
        return _parse_ooxml_wps(source, filename, "pptx", row_sink=row_sink, ocr_sink=ocr_sink)
    if header.startswith(_OLE2_MAGIC):
        return _parse_ole_dps(source, filename, ocr_sink=ocr_sink)
    if _WPS_HTML_SNIFF_RE.match(header):
        return parse_html(source, filename, ocr_sink=ocr_sink)
    raise ValueError("unsupported_wps_binary")


def render_dps_page(source, filename, target_page, purpose="preview"):
    header = _peek_header(source)
    if header.startswith(_ZIP_MAGIC):
        return render_pptx_page(source, filename, target_page, purpose=purpose)
    if header.startswith(_OLE2_MAGIC):
        from .shared import _prepare_vision_image

        with _open_ole(source) as ole:
            _check_ole_not_encrypted(ole)
            pictures = _extract_ole_dps_images(ole)
            ppt_stream = _read_ole_stream(ole, "PowerPoint Document")
            slides = _extract_ppt_slides(ppt_stream) if ppt_stream else []
        total_pages = max(len(slides), len(pictures))
        if total_pages == 0 or target_page < 1 or target_page > total_pages:
            raise ValueError("page_out_of_range")
        if target_page > len(pictures):
            raise ValueError("page_not_renderable")
        _, raw_payload = pictures[target_page - 1]
        img_bytes, mime, width, height = _prepare_vision_image(raw_payload)
        slide_has_text = (target_page - 1) < len(slides) and bool(slides[target_page - 1])
        use_media_path = slide_has_text or (target_page > max(len(slides), 1))
        page = {
            "page_number": target_page,
            "mime_type": mime,
            "content": img_bytes,
            "width": width,
            "height": height,
            "reason": "embedded_image" if use_media_path else "image_slide",
            "vision_mode": "describe" if use_media_path else "ocr",
            "source_path": f"dps:media:{target_page}" if use_media_path else "",
            "heading_path": slides[target_page - 1][0][:120] if slide_has_text else "",
        }
        return total_pages, [page]
    raise ValueError("page_not_renderable")
