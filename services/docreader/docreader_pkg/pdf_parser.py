import io
import os
import re
import tempfile

from pypdf import PdfReader
from pypdf.errors import FileNotDecryptedError

from . import shared as _shared
from .shared import (
    MAX_BLOCK_CHARS,
    MAX_TABLE_ROWS,
    MAX_TOTAL_BLOCKS,
    OCR_JPEG_QUALITIES,
    OCR_PAGE_MAX_BYTES,
    OCR_RENDER_DPI,
    OCR_RENDER_MAX_EDGE,
    _STATS,
    _collapse,
    _emit_media_ocr,
    _image_mime,
    _image_size,
    _new_ocr_budget,
    _ocr_budget_remaining,
    _source_path,
    _stats_add_skipped,
    block,
)
from .subprocess_worker import (
    inspect_pdf_page_count_from_path,
    is_native_isolation_enabled,
    render_pdf_page_from_path,
)
from .table_parsers import _emit_structured_table

WIDE_GAP_RE = re.compile(r" {4,}")
PIPE_ROW_RE = re.compile(r"^\s*\|.*\|\s*$")
PIPE_SEP_RE = re.compile(r"^\s*\|?(?:\s*:?-{2,}:?\s*\|)+\s*$")
SCANNED_PAGE_MAX_TEXT_CHARS = 20
SCANNED_IMAGE_MIN_EDGE = 200
SCANNED_IMAGE_MIN_AREA = 40_000


def _xobject_has_large_image(resources, min_edge, min_area, depth=0, seen=None):
    if resources is None or depth > 4:
        return False
    if seen is None:
        seen = set()
    try:
        res_obj = resources.get_object() if hasattr(resources, "get_object") else resources
    except Exception:  # noqa: BLE001
        return False
    if not hasattr(res_obj, "get"):
        return False
    res_id = id(res_obj)
    if res_id in seen:
        return False
    seen.add(res_id)
    try:
        xobjects = res_obj.get("/XObject")
        if xobjects is None:
            return False
        xobjects = xobjects.get_object() if hasattr(xobjects, "get_object") else xobjects
        items = xobjects.values() if hasattr(xobjects, "values") else ()
    except Exception:  # noqa: BLE001
        return False
    for ref in items:
        try:
            obj = ref.get_object() if hasattr(ref, "get_object") else ref
            subtype = str(obj.get("/Subtype", ""))
            if subtype == "/Image":
                width = int(obj.get("/Width", 0) or 0)
                height = int(obj.get("/Height", 0) or 0)
                if max(width, height) >= min_edge and width * height >= min_area:
                    return True
            elif subtype == "/Form":
                if _xobject_has_large_image(obj.get("/Resources"), min_edge, min_area, depth + 1, seen):
                    return True
        except Exception:  # noqa: BLE001
            continue
    return False


def _page_has_large_image(page, min_edge=SCANNED_IMAGE_MIN_EDGE, min_area=SCANNED_IMAGE_MIN_AREA):
    """Return True when the PDF page embeds a large raster image (typical of scans)."""
    try:
        if hasattr(page, "get") and _xobject_has_large_image(page.get("/Resources"), min_edge, min_area):
            return True
    except Exception:  # noqa: BLE001
        pass
    try:
        raw_images = list(getattr(page, "images", []) or [])
    except Exception:  # noqa: BLE001
        raw_images = []
    for image_file in raw_images:
        pil_img = getattr(image_file, "image", None)
        if pil_img is not None and hasattr(pil_img, "size"):
            width, height = pil_img.size
            if max(width, height) >= min_edge and width * height >= min_area:
                return True
        data = getattr(image_file, "data", b"") or b""
        if not data:
            continue
        try:
            mime = _image_mime(data)
            width, height = _image_size(data, mime)
            if max(width, height) >= min_edge and width * height >= min_area:
                return True
        except ValueError:
            continue
    return False


def _is_scanned_pdf_page(page, plain_text):
    """Treat pages with no text OR only tiny watermark/page-number artifacts plus
    a large embedded image as scanned pages requiring full-page OCR."""
    compact = re.sub(r"\s+", "", plain_text or "")
    if not compact:
        return True
    return len(compact) < SCANNED_PAGE_MAX_TEXT_CHARS and _page_has_large_image(page)


def _ensure_pdf_decrypted(reader):
    """Detect password-protected PDFs and raise terminal ValueError('encrypted_document')."""
    if not getattr(reader, "is_encrypted", False):
        return
    try:
        decrypted = reader.decrypt("")
    except Exception as error:  # noqa: BLE001
        raise ValueError("encrypted_document") from error
    if not decrypted:
        raise ValueError("encrypted_document")


def _open_pdf_reader(source):
    """Open a PdfReader streaming directly from disk when source is path-backed.

    Passing an open binary file handle avoids both `_source_bytes()` and pypdf's
    internal `BytesIO(fh.read())` copy when given a str/Path, while preserving
    in-memory `bytes`/`BytesIO` support seamlessly.
    """
    path = _source_path(source)
    if path is not None:
        handle = open(path, "rb")
        try:
            reader = PdfReader(handle)
            _ensure_pdf_decrypted(reader)
            return reader, handle
        except FileNotDecryptedError as error:
            handle.close()
            raise ValueError("encrypted_document") from error
        except Exception:
            handle.close()
            raise
    try:
        if isinstance(source, (bytes, bytearray, memoryview)):
            reader = PdfReader(io.BytesIO(source))
        elif isinstance(source, io.BytesIO):
            source.seek(0)
            reader = PdfReader(source)
        elif hasattr(source, "read") and hasattr(source, "seek"):
            source.seek(0)
            reader = PdfReader(source)
        else:
            reader = PdfReader(io.BytesIO(_shared._source_bytes(source)))
        _ensure_pdf_decrypted(reader)
        return reader, None
    except FileNotDecryptedError as error:
        raise ValueError("encrypted_document") from error


class _PdfPageRenderer:
    """Lazy, disk-path-first PDFium renderer with optional subprocess isolation."""

    def __init__(self, source):
        self._source = source
        self._disk_path = _source_path(source)
        self._temp_path = ""
        self._document = None

    def available(self):
        return bool(_shared.RENDER_AVAILABLE and _shared.pypdfium2 is not None)

    def _ensure_disk_path(self):
        if self._disk_path is not None:
            return self._disk_path
        if self._temp_path:
            return self._temp_path
        spool_dir = _shared.SPOOL_DIR if (_shared.SPOOL_READY and os.path.isdir(_shared.SPOOL_DIR)) else None
        fd, tmp_path = tempfile.mkstemp(prefix="docreader-pdf-", suffix=".pdf", dir=spool_dir)
        try:
            raw = _shared._source_bytes(self._source)
            with os.fdopen(fd, "wb") as handle:
                handle.write(raw)
            self._temp_path = tmp_path
            return tmp_path
        except Exception:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass
            raise

    def _ensure_inprocess_document(self):
        if self._document is None:
            if not self.available():
                raise ValueError("render_failed")
            try:
                if self._disk_path is not None:
                    self._document = _shared.pypdfium2.PdfDocument(self._disk_path)
                else:
                    self._document = _shared.pypdfium2.PdfDocument(_shared._source_bytes(self._source))
            except Exception as error:  # noqa: BLE001
                if "password" in str(error).lower():
                    raise ValueError("encrypted_document") from error
                raise
        return self._document

    def inspect_page_count(self):
        if not self.available():
            raise ValueError("render_failed")
        if is_native_isolation_enabled():
            return inspect_pdf_page_count_from_path(self._ensure_disk_path())
        return len(self._ensure_inprocess_document())

    def render_page(self, page_index):
        if not self.available():
            raise ValueError("render_failed")
        if is_native_isolation_enabled():
            return render_pdf_page_from_path(
                self._ensure_disk_path(),
                page_index,
                dpi=OCR_RENDER_DPI,
                max_edge=OCR_RENDER_MAX_EDGE,
                max_bytes=OCR_PAGE_MAX_BYTES,
                jpeg_qualities=OCR_JPEG_QUALITIES,
            )
        return _render_ocr_page(self._ensure_inprocess_document(), page_index)

    def close(self):
        if self._document is not None:
            try:
                self._document.close()
            finally:
                self._document = None
        if self._temp_path:
            try:
                os.unlink(self._temp_path)
            except OSError:
                pass
            self._temp_path = ""

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False


def _render_ocr_page(document, page_index):
    page = document.get_page(page_index)
    bitmap = None
    try:
        width_points, height_points = page.get_size()
        scale = OCR_RENDER_DPI / 72.0
        longest = max(width_points, height_points) * scale
        if longest > OCR_RENDER_MAX_EDGE:
            scale *= OCR_RENDER_MAX_EDGE / longest
        bitmap = page.render(scale=scale)
        image = bitmap.to_pil().convert("RGB")
        width, height = image.size
        for quality in OCR_JPEG_QUALITIES:
            buffer = io.BytesIO()
            image.save(buffer, format="JPEG", quality=quality, optimize=True)
            payload = buffer.getvalue()
            if len(payload) <= OCR_PAGE_MAX_BYTES:
                return payload, width, height
        raise ValueError("page_too_large")
    finally:
        if bitmap is not None:
            bitmap.close()
        page.close()


def _split_bands(layout_text):
    bands = []
    current = []
    for raw in layout_text.splitlines():
        if raw.strip():
            current.append(raw.rstrip())
        elif current:
            bands.append(current)
            current = []
    if current:
        bands.append(current)
    return bands


def _try_parse_pipe_table(lines):
    if len(lines) < 2 or not all(PIPE_ROW_RE.match(line) for line in lines):
        return None
    rows = []
    for line in lines:
        if PIPE_SEP_RE.match(line):
            continue
        cells = [_collapse(cell) for cell in line.strip().strip("|").split("|")]
        if any(cells):
            rows.append(cells)
    if len(rows) < 2 or len(rows[0]) < 2:
        return None
    return rows


def _line_spans(line):
    spans = []
    for match in re.finditer(r"\S+(?: {1,2}\S+)*", line):
        spans.append((match.start(), match.end(), _collapse(match.group(0))))
    return spans


def _try_parse_spaced_table(lines):
    """Detect tabular bands (>=2 lines, >=3 aligned columns, concise cells)."""
    if len(lines) < 2:
        return None
    parsed_spans = [_line_spans(line) for line in lines]
    counts = [len(item) for item in parsed_spans]
    if max(counts) < 3:
        return None
    multi_col_lines = sum(1 for count in counts if count >= 3)
    if multi_col_lines * 2 < len(lines):
        return None
    # Reject multi-column prose where fragments read like wrapped sentences.
    all_cells = [text for row in parsed_spans for _, _, text in row]
    if not all_cells:
        return None
    avg_len = sum(len(cell) for cell in all_cells) / float(len(all_cells))
    if avg_len > 48:
        return None

    # Cluster column start offsets from rows that contain the modal/max column count.
    anchor_row = max(parsed_spans, key=len)
    col_starts = [start for start, _, _ in anchor_row]
    col_count = len(col_starts)
    rows = []
    for spans in parsed_spans:
        if not spans:
            continue
        row = [""] * col_count
        for start, _, text in spans:
            best_idx = min(range(col_count), key=lambda idx: abs(col_starts[idx] - start))
            if row[best_idx]:
                row[best_idx] = f"{row[best_idx]} {text}".strip()
            else:
                row[best_idx] = text
        if any(row):
            rows.append(row)
    if len(rows) < 2:
        return None
    return rows


def _try_split_two_columns(lines):
    """Reorder 2-column prose bands so left column precedes right column."""
    if len(lines) < 3:
        return None
    max_width = max(len(line) for line in lines)
    if max_width < 45:
        return None
    splits = []
    for line in lines:
        best = None
        best_dist = max_width
        for match in WIDE_GAP_RE.finditer(line):
            mid = (match.start() + match.end()) / 2.0
            ratio = mid / float(max_width)
            if 0.25 <= ratio <= 0.75 and line[: match.start()].strip() and line[match.end() :].strip():
                dist = abs(ratio - 0.5)
                if dist < best_dist:
                    best = (match.start(), match.end(), mid)
                    best_dist = dist
        if best is not None:
            splits.append((line, best))
    if len(splits) < max(3, int(len(lines) * 0.7)):
        return None
    mids = sorted(item[1][2] for item in splits)
    median_mid = mids[len(mids) // 2]
    if any(abs(item[1][2] - median_mid) > 14 for item in splits):
        return None

    left_lines, right_lines = [], []
    split_lookup = {id(line): bounds for line, bounds in splits}
    for line in lines:
        bounds = split_lookup.get(id(line))
        if bounds is not None:
            left = _collapse(line[: bounds[0]])
            right = _collapse(line[bounds[1] :])
            if left:
                left_lines.append(left)
            if right:
                right_lines.append(right)
        else:
            stripped = _collapse(line)
            if not stripped:
                continue
            indent = len(line) - len(line.lstrip())
            if indent >= median_mid - 4:
                right_lines.append(stripped)
            else:
                left_lines.append(stripped)
    if len(left_lines) < 2 or len(right_lines) < 2:
        return None
    return ["\n".join(left_lines), "\n".join(right_lines)]


def _looks_like_complex_layout(plain_text, extracted_tables):
    """Detect encoding corruption or complex dense fragmented layout needing vision help."""
    if not plain_text:
        return False
    bad_chars = plain_text.count("\ufffd")
    if bad_chars >= 5 and bad_chars / float(max(len(plain_text), 1)) > 0.02:
        return True
    lines = [line.strip() for line in plain_text.splitlines() if line.strip()]
    if len(lines) >= 14 and not extracted_tables:
        short_lines = sum(1 for line in lines if len(line) <= 16)
        if short_lines / float(len(lines)) >= 0.78:
            return True
    return False


def _extract_page_images(page, page_number, renderer, page_index, ocr_sink, ocr_budget):
    """Emit substantial embedded PDF images; falls back to mixed-page render if needed."""
    emitted = 0
    try:
        raw_images = list(getattr(page, "images", []) or [])
    except Exception:  # noqa: BLE001
        raw_images = []
    if not raw_images:
        return 0, False

    if len(raw_images) > 4:
        # Pages composed of many clipped bitmap fragments render much more
        # reliably as one composite page than as dozens of sliced pieces.
        if renderer is not None and renderer.available() and ocr_sink is not None and _ocr_budget_remaining(ocr_budget):
            try:
                jpeg, width, height = renderer.render_page(page_index)
                if _emit_media_ocr(
                    ocr_sink, ocr_budget, page_number, jpeg,
                    reason="mixed_pdf_layout", vision_mode="layout",
                    source_path=f"pdf:page:{page_number}:layout",
                ) == "emitted":
                    return 1, True
            except Exception:  # noqa: BLE001
                ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
        elif ocr_sink is None:
            ocr_budget["skipped_images"] += 1
        elif not _ocr_budget_remaining(ocr_budget):
            ocr_budget["skipped"].append({"page_number": page_number, "reason": "ocr_budget_exhausted"})
        return 0, False

    rendered_page_fallback = False
    for img_idx, image_file in enumerate(raw_images, start=1):
        data = getattr(image_file, "data", b"") or b""
        if not data:
            continue
        status = _emit_media_ocr(
            ocr_sink, ocr_budget, page_number, data,
            reason="embedded_image", vision_mode="describe",
            source_path=f"pdf:page:{page_number}:image:{img_idx}",
        )
        if status == "emitted":
            emitted += 1
        elif (
            status == "skipped"
            and ocr_sink is not None
            and not rendered_page_fallback
            and renderer is not None
            and renderer.available()
            and _ocr_budget_remaining(ocr_budget)
        ):
            # Rare PDF image filters (e.g. raw masked/JPX bytes) may fail direct sniff;
            # render the page cleanly once so visual content isn't lost.
            try:
                jpeg, width, height = renderer.render_page(page_index)
                if _emit_media_ocr(
                    ocr_sink, ocr_budget, page_number, jpeg,
                    reason="mixed_pdf_layout", vision_mode="layout",
                    source_path=f"pdf:page:{page_number}:layout",
                ) == "emitted":
                    emitted += 1
                    rendered_page_fallback = True
            except Exception:  # noqa: BLE001
                pass
    return emitted, rendered_page_fallback


def _emit_pdf_page_text_blocks(page_number, plain_text, layout_text, row_sink, row_budget, blocks_budget):
    blocks = []
    table_count = 0
    if not layout_text.strip():
        blocks.append(block(f"page-{page_number}", "paragraph", plain_text, "", page_number, f"page:{page_number}"))
        return blocks, table_count

    bands = _split_bands(layout_text)
    if not bands:
        blocks.append(block(f"page-{page_number}", "paragraph", plain_text, "", page_number, f"page:{page_number}"))
        return blocks, table_count

    for band_idx, band in enumerate(bands, start=1):
        if len(blocks) >= blocks_budget:
            break
        table_rows = _try_parse_pipe_table(band) or _try_parse_spaced_table(band)
        if table_rows and len(table_rows) >= 2:
            table_count += 1
            sheet = f"第{page_number}页 表格{table_count}"
            table_blocks, _ = _emit_structured_table(
                row_sink, row_budget, sheet, "", table_rows[0], table_rows[1:],
                f"pdf-{page_number}-{table_count}",
                block_budget=max(1, blocks_budget - len(blocks)),
                page_number=page_number,
            )
            blocks.extend(table_blocks)
            continue
        columns = _try_split_two_columns(band)
        if columns:
            for col_idx, col_text in enumerate(columns, start=1):
                if len(blocks) >= blocks_budget:
                    break
                blocks.append(block(
                    f"page-{page_number}-b{band_idx}-c{col_idx}", "paragraph",
                    col_text[:MAX_BLOCK_CHARS], "", page_number, f"page:{page_number}",
                ))
            continue
        cleaned = _collapse(" ".join(line.strip() for line in band))
        if cleaned:
            blocks.append(block(
                f"page-{page_number}-b{band_idx}", "paragraph",
                cleaned[:MAX_BLOCK_CHARS], "", page_number, f"page:{page_number}",
            ))
    if not blocks:
        blocks.append(block(f"page-{page_number}", "paragraph", plain_text[:MAX_BLOCK_CHARS], "", page_number, f"page:{page_number}"))
    return blocks, table_count


def parse_pdf(source, ocr_sink=None, row_sink=None):
    reader, pdf_handle = _open_pdf_reader(source)
    blocks = []
    ocr_budget = _new_ocr_budget()
    row_budget = [MAX_TABLE_ROWS]
    max_pages = max(1, int(getattr(_shared, "MAX_PDF_PAGES", 2000)))
    pages_truncated = False
    try:
        try:
            total_pdf_pages = len(reader.pages)
        except FileNotDecryptedError as error:
            raise ValueError("encrypted_document") from error
        with _PdfPageRenderer(source) as renderer:
            for page_index, page in enumerate(reader.pages):
                if page_index >= max_pages:
                    pages_truncated = True
                    break
                if len(blocks) >= MAX_TOTAL_BLOCKS:
                    break
                page_number = page_index + 1
                try:
                    plain_text = (page.extract_text() or "").strip()
                except FileNotDecryptedError as error:
                    raise ValueError("encrypted_document") from error
                if plain_text and not _is_scanned_pdf_page(page, plain_text):
                    try:
                        layout_text = page.extract_text(extraction_mode="layout") or ""
                    except Exception:  # noqa: BLE001
                        layout_text = ""
                    page_blocks, table_count = _emit_pdf_page_text_blocks(
                        page_number, plain_text, layout_text,
                        row_sink, row_budget, max(1, MAX_TOTAL_BLOCKS - len(blocks)),
                    )
                    blocks.extend(page_blocks)
                    _, did_layout_vision = _extract_page_images(
                        page, page_number, renderer, page_index, ocr_sink, ocr_budget,
                    )
                    if (
                        not did_layout_vision
                        and ocr_sink is not None
                        and renderer.available()
                        and _ocr_budget_remaining(ocr_budget)
                        and _looks_like_complex_layout(plain_text, table_count)
                    ):
                        try:
                            jpeg, width, height = renderer.render_page(page_index)
                            _emit_media_ocr(
                                ocr_sink, ocr_budget, page_number, jpeg,
                                reason="mixed_pdf_layout", vision_mode="layout",
                                source_path=f"pdf:page:{page_number}:layout",
                            )
                        except ValueError as err:
                            reason = "page_too_large" if str(err) == "page_too_large" else "render_failed"
                            ocr_budget["skipped"].append({"page_number": page_number, "reason": reason})
                        except Exception:  # noqa: BLE001
                            ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
                    continue

                if ocr_sink is None:
                    ocr_budget["skipped"].append({"page_number": page_number, "reason": "ocr_not_requested"})
                    continue
                if not _ocr_budget_remaining(ocr_budget):
                    ocr_budget["skipped"].append({"page_number": page_number, "reason": "ocr_budget_exhausted"})
                    continue
                if not renderer.available():
                    ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
                    continue
                try:
                    jpeg, width, height = renderer.render_page(page_index)
                except ValueError as err:
                    reason = "page_too_large" if str(err) == "page_too_large" else "render_failed"
                    ocr_budget["skipped"].append({"page_number": page_number, "reason": reason})
                    continue
                except Exception:  # noqa: BLE001
                    ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
                    continue
                ocr_sink({
                    "page_number": page_number, "mime_type": "image/jpeg", "content": jpeg,
                    "width": width, "height": height, "reason": "scanned_pdf",
                    "vision_mode": "ocr", "source_path": "", "heading_path": "",
                })
                ocr_budget["rendered"] += 1
    finally:
        if pdf_handle is not None:
            pdf_handle.close()
    if pages_truncated:
        _STATS.truncated = True
        if blocks:
            blocks.append(block(
                "pdf-truncated",
                "paragraph",
                f"[truncated: {max(total_pdf_pages - max_pages, 1)} more pages]",
                "",
                0,
                "page:truncated",
            ))
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    _STATS.skipped_ocr_pages = getattr(_STATS, "skipped_ocr_pages", []) + ocr_budget["skipped"]
    if ocr_budget["skipped_images"]:
        _stats_add_skipped(images=ocr_budget["skipped_images"])
    if not blocks and ocr_budget["rendered"] == 0:
        raise ValueError("unsupported_scanned_pdf")
    return blocks, ""


def render_pdf_page(source, target_page, purpose="preview"):
    """Render one 1-based PDF page for preview inspection or single-page OCR retry."""
    if target_page < 1:
        raise ValueError("page_out_of_range")
    page_index = target_page - 1
    with _PdfPageRenderer(source) as renderer:
        if purpose == "preview":
            if not renderer.available():
                reader, pdf_handle = _open_pdf_reader(source)
                try:
                    if target_page > len(reader.pages):
                        raise ValueError("page_out_of_range")
                finally:
                    if pdf_handle is not None:
                        pdf_handle.close()
                raise ValueError("render_failed")
            try:
                total_pages = renderer.inspect_page_count()
            except ValueError:
                raise
            except TimeoutError:
                raise
            except Exception as error:  # noqa: BLE001
                if "password" in str(error).lower():
                    raise ValueError("encrypted_document") from error
                raise ValueError("render_failed") from error
            if target_page > total_pages:
                raise ValueError("page_out_of_range")
            try:
                jpeg, width, height = renderer.render_page(page_index)
            except ValueError:
                raise
            except TimeoutError:
                raise
            except Exception as error:  # noqa: BLE001
                if "password" in str(error).lower():
                    raise ValueError("encrypted_document") from error
                raise ValueError("render_failed") from error
            return total_pages, [{
                "page_number": target_page, "mime_type": "image/jpeg", "content": jpeg,
                "width": width, "height": height, "reason": "preview",
                "vision_mode": "", "source_path": "", "heading_path": "",
            }]

        reader, pdf_handle = _open_pdf_reader(source)
        try:
            total_pages = len(reader.pages)
            if target_page > total_pages:
                raise ValueError("page_out_of_range")
            page = reader.pages[page_index]
            plain_text = (page.extract_text() or "").strip()
            if _is_scanned_pdf_page(page, plain_text):
                if not renderer.available():
                    raise ValueError("render_failed")
                try:
                    jpeg, width, height = renderer.render_page(page_index)
                except ValueError:
                    raise
                except TimeoutError:
                    raise
                except Exception as error:  # noqa: BLE001
                    raise ValueError("render_failed") from error
                return total_pages, [{
                    "page_number": target_page, "mime_type": "image/jpeg", "content": jpeg,
                    "width": width, "height": height, "reason": "scanned_pdf",
                    "vision_mode": "ocr", "source_path": "", "heading_path": "",
                }]

            try:
                layout_text = page.extract_text(extraction_mode="layout") or ""
            except Exception:  # noqa: BLE001
                layout_text = ""
            _, table_count = _emit_pdf_page_text_blocks(
                target_page, plain_text, layout_text, None, [MAX_TABLE_ROWS], MAX_TOTAL_BLOCKS,
            )
            ocr_budget = _new_ocr_budget(unlimited=True)
            collected = []
            _, did_layout_vision = _extract_page_images(
                page, target_page, renderer, page_index, collected.append, ocr_budget,
            )
            if (
                not did_layout_vision
                and renderer.available()
                and _looks_like_complex_layout(plain_text, table_count)
            ):
                try:
                    jpeg, _, _ = renderer.render_page(page_index)
                    _emit_media_ocr(
                        collected.append, ocr_budget, target_page, jpeg,
                        reason="mixed_pdf_layout", vision_mode="layout",
                        source_path=f"pdf:page:{target_page}:layout",
                    )
                except ValueError:
                    raise
                except TimeoutError:
                    raise
                except Exception as error:  # noqa: BLE001
                    raise ValueError("render_failed") from error
            if not collected and ocr_budget["skipped"]:
                raise ValueError(ocr_budget["skipped"][0]["reason"])
            return total_pages, collected
        finally:
            if pdf_handle is not None:
                pdf_handle.close()
