import io
import re

from pypdf import PdfReader

from .shared import (
    MAX_BLOCK_CHARS,
    MAX_TABLE_ROWS,
    MAX_TOTAL_BLOCKS,
    OCR_JPEG_QUALITIES,
    OCR_MAX_PAGES,
    OCR_PAGE_MAX_BYTES,
    OCR_RENDER_DPI,
    OCR_RENDER_MAX_EDGE,
    RENDER_AVAILABLE,
    _STATS,
    _collapse,
    _emit_media_ocr,
    _new_ocr_budget,
    _source_bytes,
    _stats_add_skipped,
    block,
    pypdfium2,
)
from .table_parsers import _emit_structured_table

WIDE_GAP_RE = re.compile(r" {4,}")
PIPE_ROW_RE = re.compile(r"^\s*\|.*\|\s*$")
PIPE_SEP_RE = re.compile(r"^\s*\|?(?:\s*:?-{2,}:?\s*\|)+\s*$")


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


def _extract_page_images(page, page_number, document, page_index, ocr_sink, ocr_budget):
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
        if document is not None and ocr_sink is not None and ocr_budget["rendered"] < OCR_MAX_PAGES:
            try:
                jpeg, width, height = _render_ocr_page(document, page_index)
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
        elif ocr_budget["rendered"] >= OCR_MAX_PAGES:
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
        elif status == "skipped" and ocr_sink is not None and not rendered_page_fallback and document is not None and ocr_budget["rendered"] < OCR_MAX_PAGES:
            # Rare PDF image filters (e.g. raw masked/JPX bytes) may fail direct sniff;
            # render the page cleanly once so visual content isn't lost.
            try:
                jpeg, width, height = _render_ocr_page(document, page_index)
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
    payload = _source_bytes(source)
    reader = PdfReader(io.BytesIO(payload))
    blocks = []
    ocr_budget = _new_ocr_budget()
    row_budget = [MAX_TABLE_ROWS]
    document = pypdfium2.PdfDocument(payload) if RENDER_AVAILABLE and pypdfium2 is not None else None
    try:
        for page_index, page in enumerate(reader.pages):
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
            page_number = page_index + 1
            plain_text = (page.extract_text() or "").strip()
            if plain_text:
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
                    page, page_number, document, page_index, ocr_sink, ocr_budget,
                )
                if (
                    not did_layout_vision
                    and ocr_sink is not None
                    and document is not None
                    and ocr_budget["rendered"] < OCR_MAX_PAGES
                    and _looks_like_complex_layout(plain_text, table_count)
                ):
                    try:
                        jpeg, width, height = _render_ocr_page(document, page_index)
                        _emit_media_ocr(
                            ocr_sink, ocr_budget, page_number, jpeg,
                            reason="mixed_pdf_layout", vision_mode="layout",
                            source_path=f"pdf:page:{page_number}:layout",
                        )
                    except ValueError:
                        ocr_budget["skipped"].append({"page_number": page_number, "reason": "page_too_large"})
                    except Exception:  # noqa: BLE001
                        ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
                continue

            if ocr_sink is None:
                ocr_budget["skipped"].append({"page_number": page_number, "reason": "ocr_not_requested"})
                continue
            if ocr_budget["rendered"] >= OCR_MAX_PAGES:
                ocr_budget["skipped"].append({"page_number": page_number, "reason": "ocr_budget_exhausted"})
                continue
            if document is None:
                ocr_budget["skipped"].append({"page_number": page_number, "reason": "render_failed"})
                continue
            try:
                jpeg, width, height = _render_ocr_page(document, page_index)
            except ValueError:
                ocr_budget["skipped"].append({"page_number": page_number, "reason": "page_too_large"})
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
        if document is not None:
            document.close()
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    _STATS.skipped_ocr_pages = getattr(_STATS, "skipped_ocr_pages", []) + ocr_budget["skipped"]
    if ocr_budget["skipped_images"]:
        _stats_add_skipped(images=ocr_budget["skipped_images"])
    if not blocks and ocr_budget["rendered"] == 0:
        raise ValueError("unsupported_scanned_pdf")
    return blocks, ""
