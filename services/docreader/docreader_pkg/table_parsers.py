import csv
import hashlib
import io
import json
import os
import posixpath
import re
import zipfile
from xml.etree import ElementTree

from .shared import (
    CELL_REF,
    MAX_BLOCK_CHARS,
    MAX_SHEET_BLOCKS,
    MAX_TABLE_ROWS,
    MAX_TABLE_WINDOW_ROWS,
    MAX_TOTAL_BLOCKS,
    MAX_XLSX_COLUMNS,
    MAX_XLSX_ROWS,
    MAX_XLSX_SHEETS,
    NS_OFFICE_REL,
    NS_SML,
    NS_XDR,
    STORAGE_FULL_MAX_ROWS,
    STORAGE_METADATA_MIN_ROWS,
    TABLE_ROW_BATCH_CHARS,
    TABLE_ROW_BATCH_ROWS,
    TABLE_SAMPLE_ROWS,
    _OoxmlArchive,
    _STATS,
    _cell_text,
    _chart_text,
    _collapse,
    _column_index,
    _column_letter,
    _infer_column_type,
    _normalize_table_headers,
    _relationships,
    _shared_strings,
    _source_bytes,
    _stats_add,
    _stats_add_sheet,
    _stats_add_skipped,
    _style_date_flags,
    _table_cell,
    _xml,
    block,
    docreader_pb2,
)

def _row_batch_message(batch):
    return docreader_pb2.TableRowBatch(
        sheet=batch["sheet"], header=batch["header"], column_types=batch["column_types"],
        row_start=batch["row_start"],
        rows=[docreader_pb2.TableRow(cells=row) for row in batch["rows"]],
        parsed_rows=batch["parsed_rows"], sheet_done=batch["sheet_done"],
        truncated=batch["truncated"], content_hash=batch["content_hash"],
    )


def _ocr_page_message(page):
    return docreader_pb2.OcrPage(
        page_number=page["page_number"], mime_type=page["mime_type"], content=page["content"],
        width=page["width"], height=page["height"], reason=page["reason"],
        vision_mode=page.get("vision_mode", ""),
        source_path=page.get("source_path", ""),
        heading_path=page.get("heading_path", ""),
    )


def _ocr_skip_message(skip):
    return docreader_pb2.OcrPageSkip(page_number=skip["page_number"], reason=skip["reason"])


class SheetRowSink:
    """Streams every parsed sheet row in bounded batches.

    The block/vector budgets stay unchanged: this channel exists so full rows
    reach the columnar copy without entering the normalized document.
    """

    def __init__(self, emit, sheet, budget=None):
        self.emit = emit
        self.sheet = sheet
        self.budget = budget if budget is not None else [MAX_TABLE_ROWS]
        self.header = []
        self.column_types = []
        self.pending = []
        self.pending_start = 0
        self.pending_chars = 0
        self.parsed = 0
        self.hasher = hashlib.sha256()

    def set_header(self, header):
        self.header = list(header)
        self.column_types = []
        self.hasher.update(("|".join(self.header) + "\n").encode("utf-8"))

    def add(self, row_number, row):
        """Queue one row. Returns False when the safety valve is exhausted."""
        if self.budget[0] <= 0:
            return False
        if not self.pending:
            self.pending_start = row_number
        self.pending.append(list(row))
        self.pending_chars += len(row) + sum(len(cell) for cell in row)
        self.parsed += 1
        self.budget[0] -= 1
        if len(self.pending) >= TABLE_ROW_BATCH_ROWS or self.pending_chars >= TABLE_ROW_BATCH_CHARS:
            self._flush(False, False)
        return True

    def finish(self, truncated):
        self._flush(True, truncated)

    def _flush(self, done, truncated):
        if not self.pending and not done:
            return
        if not self.header:
            self.pending = []
            self.pending_chars = 0
            return
        if not self.column_types:
            self.column_types = [
                _infer_column_type([row[index] if index < len(row) else "" for row in self.pending])
                for index in range(len(self.header))
            ] if self.pending else ["string"] * len(self.header)
        for row in self.pending:
            self.hasher.update(("\x1f".join(row) + "\n").encode("utf-8"))
        self.emit({
            "sheet": self.sheet,
            "header": self.header,
            "column_types": self.column_types,
            "row_start": self.pending_start,
            "rows": self.pending,
            "parsed_rows": self.parsed,
            "sheet_done": done,
            "truncated": truncated,
            "content_hash": self.hasher.hexdigest() if done else "",
        })
        self.pending = []
        self.pending_chars = 0


def _emit_table_blocks(prefix, heading, sheet, headers, rows, start_row, block_budget, page_number=0):
    blocks = []
    current = []
    header_line = " | ".join(headers)
    chars = len(header_line) + 1
    start = start_row
    end = start_row - 1
    index = 0

    def flush():
        nonlocal current, chars, index
        if not current:
            return
        text = "\n".join([header_line] + [" | ".join(row) for row in current])
        meta = docreader_pb2.TableMeta(
            sheet=sheet, header=headers, row_start=start, row_end=end,
            column_count=len(headers),
        )
        blocks.append(block(
            f"{prefix}-{index}", "table", text[:MAX_BLOCK_CHARS], heading, page_number,
            f"sheet:{sheet}!A{start}:{_column_letter(max(len(headers) - 1, 0))}{end}",
            table=meta,
        ))
        index += 1
        current = []
        chars = len(header_line) + 1

    for offset, row in enumerate(rows):
        line = " | ".join(row)
        row_number = start_row + offset
        if current and (len(current) >= MAX_TABLE_WINDOW_ROWS or chars + len(line) + 1 > MAX_BLOCK_CHARS):
            flush()
        if not current:
            start = row_number
        current.append(row)
        end = row_number
        chars += len(line) + 1
        if block_budget > 0 and len(blocks) >= block_budget:
            flush()
            blocks.append(block(f"{prefix}-truncated", "table", "[truncated: block limit reached]", heading, page_number, f"sheet:{sheet}!truncated"))
            return blocks
    flush()
    return blocks[:block_budget] if block_budget > 0 else blocks


def _pad_table_rows(header, rows):
    width = len(header)
    for row in rows:
        width = max(width, len(row))
    width = min(max(width, 1), MAX_XLSX_COLUMNS)
    padded_header = (list(header) + [""] * width)[:width]
    padded_rows = []
    for row in rows:
        values = (list(row) + [""] * width)[:width]
        if any(_collapse(value) for value in values):
            padded_rows.append(values)
    return padded_header, padded_rows


def _emit_structured_table(row_sink, row_budget, sheet_name, heading, header_values, rows, prefix, truncated=False, block_budget=None, page_number=0):
    """Emit one docx/pptx/pdf table as blocks, a sheet catalog entry and row batches."""
    header, data = _pad_table_rows(header_values, rows)
    headers = _normalize_table_headers(header)
    normalized = [[_table_cell(value) for value in row] for row in data]
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    if sink is not None:
        sink.set_header(headers)
        kept = []
        for offset, row in enumerate(normalized):
            if not sink.add(offset + 2, row):
                truncated = True
                break
            kept.append(row)
        sink.finish(truncated)
        normalized = kept
    if normalized:
        budget = MAX_SHEET_BLOCKS if block_budget is None else max(1, block_budget)
        blocks = _emit_table_blocks(prefix, heading, sheet_name, headers, normalized, 2, budget, page_number=page_number)
        if any("!truncated" in item.source_path for item in blocks):
            truncated = True
    else:
        blocks = [block(f"{prefix}-header", "table", " | ".join(headers), heading, page_number, f"table:{sheet_name}!A1")]
    declared = len(normalized) + 1
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers, declared_rows=declared, total_rows=declared,
        parsed_rows=sink.parsed if sink is not None else len(normalized),
        column_count=len(headers), header_row=1,
        parse_status="truncated" if truncated else "parsed", truncated=truncated,
        sample_rows=[" | ".join(row) for row in normalized[:TABLE_SAMPLE_ROWS]],
        source_path=f"table:{sheet_name}!A1",
        stats_source="scanned",
    )
    _stats_add_sheet(meta)
    return blocks, meta


def _iter_sheet_rows(archive, target, count=True):
    with archive.open_xml_stream(target, count=count) as stream:
        for _, element in ElementTree.iterparse(stream, events=("end",)):
            if element.tag != f"{{{NS_SML}}}row":
                continue
            try:
                row_number = int(element.attrib.get("r", "0"))
            except ValueError:
                row_number = 0
            cells = []
            for index, cell in enumerate(element.findall(f"{{{NS_SML}}}c")):
                reference = CELL_REF.match(cell.attrib.get("r", "").upper())
                column = _column_index(reference.group(1)) if reference else index
                if column >= MAX_XLSX_COLUMNS:
                    continue
                value = _cell_text(cell, archive.shared, archive.style_dates)
                if value:
                    cells.append((column, value))
            element.clear()
            yield row_number, cells


def _sheet_dimension(archive, target):
    """Read the cheap <dimension> header without scanning the whole sheet."""
    declared_rows = 0
    declared_columns = 0
    with archive.open_xml_stream(target, count=False) as stream:
        for event, element in ElementTree.iterparse(stream, events=("end",)):
            if element.tag == f"{{{NS_SML}}}dimension":
                match = re.match(r"^[A-Z]+([0-9]+)(?::[A-Z]+([0-9]+))?$", element.attrib.get("ref", "").upper())
                if match:
                    declared_rows = int(match.group(2) or match.group(1))
            if element.tag in (f"{{{NS_SML}}}dimension", f"{{{NS_SML}}}sheetData"):
                break
    return declared_rows, declared_columns


def _count_sheet_rows(archive, target, limit):
    """Count non-empty rows up to limit; dimension can include formatted blanks."""
    count = 0
    for _, cells in _iter_sheet_rows(archive, target, count=False):
        if cells:
            count += 1
        if count >= limit:
            break
    return count


def _classify_sheet(declared_rows):
    if declared_rows > STORAGE_METADATA_MIN_ROWS:
        return "metadata"
    if declared_rows > STORAGE_FULL_MAX_ROWS or declared_rows > MAX_XLSX_ROWS:
        return "sampled"
    return "full"


def _sheet_summary_block(prefix, heading, sheet_name, headers, samples, start_row, end_row, parse_status, declared_rows):
    lines = []
    if headers:
        lines.append(" | ".join(headers))
    lines.extend(" | ".join(row) for row in samples)
    if parse_status in ("sampled", "metadata", "skipped"):
        lines.append(
            "[sheet metadata: storage=%s, total_rows=%d, sample_rows=%d]" %
            (parse_status, declared_rows, len(samples))
        )
    if not lines:
        return None
    meta = docreader_pb2.TableMeta(
        sheet=sheet_name, header=headers, row_start=start_row, row_end=end_row,
        column_count=len(headers),
    )
    return block(
        f"{prefix}-summary", "table", "\n".join(lines)[:MAX_BLOCK_CHARS], heading, 0,
        f"sheet:{sheet_name}!summary", table=meta,
    )


def _sheet_summary(archive, heading_root, sheet_name, target, prefix, declared_rows, parse_status, row_sink=None, row_budget=None):
    heading = f"{heading_root} / {sheet_name}"
    headers = None
    samples = []
    indexed = 0
    start_row = 1
    truncated = False
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    for position, (row_number, cells) in enumerate(_iter_sheet_rows(archive, target)):
        row_number = row_number or position + 1
        if not cells:
            continue
        if headers is None:
            width = max(column for column, _ in cells) + 1
            header_values = [""] * width
            for column, value in cells:
                header_values[column] = value
            headers = _normalize_table_headers(header_values)
            start_row = row_number + 1
            if sink is not None:
                sink.set_header(headers)
            continue
        row = [""] * len(headers)
        for column, value in cells:
            if column < len(headers):
                row[column] = _table_cell(value)
        if len(samples) < TABLE_SAMPLE_ROWS:
            samples.append(row)
        indexed += 1
        if sink is not None:
            if not sink.add(row_number, row):
                truncated = True
                break
        elif indexed >= TABLE_SAMPLE_ROWS:
            break
    if sink is not None:
        sink.finish(truncated)
        indexed = sink.parsed
    else:
        # Without a row sink this path only reads the sample window. It is
        # truncated only when the sheet actually has more data rows than the
        # sample budget; a small sampled sheet is fully covered.
        data_rows = max(int(declared_rows or 0) - 1, 0)
        truncated = declared_rows <= 0 or indexed < data_rows
    end_row = start_row + len(samples) - 1
    sheet_block = _sheet_summary_block(
        prefix, heading, sheet_name, headers or [], samples, start_row, end_row, parse_status, declared_rows,
    )
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers or [], declared_rows=declared_rows, total_rows=declared_rows,
        parsed_rows=indexed, column_count=len(headers or []), header_row=max(start_row - 1, 0),
        parse_status=parse_status, truncated=truncated, sample_rows=[" | ".join(row) for row in samples],
        source_path=f"sheet:{sheet_name}!summary",
        stats_source="declared" if declared_rows else "sample",
    )
    return ([sheet_block] if sheet_block else []), meta


def _sheet_blocks(archive, heading_root, sheet_name, target, prefix, block_budget, declared_rows, row_sink=None, row_budget=None):
    heading = f"{heading_root} / {sheet_name}"
    headers = None
    rows = []
    indexed = 0
    total = 0
    start_row = 1
    truncated = False
    row_truncated = False
    blocks_open = True
    sink = SheetRowSink(row_sink, sheet_name, row_budget) if row_sink else None
    for position, (row_number, cells) in enumerate(_iter_sheet_rows(archive, target)):
        row_number = row_number or position + 1
        if not cells:
            continue
        total += 1
        if headers is None:
            width = max(column for column, _ in cells) + 1
            header_values = [""] * width
            for column, value in cells:
                header_values[column] = value
            headers = _normalize_table_headers(header_values)
            start_row = row_number + 1
            if sink is not None:
                sink.set_header(headers)
            continue
        row = [""] * len(headers)
        for column, value in cells:
            if column < len(headers):
                row[column] = _table_cell(value)
        if sink is not None and not sink.add(row_number, row):
            truncated = True
            row_truncated = True
            break
        if not blocks_open:
            continue
        rows.append(row)
        indexed += 1
        if indexed >= MAX_XLSX_ROWS or total >= MAX_TABLE_ROWS:
            truncated = True
            if sink is None:
                break
            blocks_open = False
    if sink is not None:
        sink.finish(row_truncated)
    blocks = []
    if headers is not None and not rows:
        blocks = [block(f"{prefix}-0", "table", " | ".join(headers), heading, 0, f"sheet:{sheet_name}!A{start_row}:A{start_row}")]
    elif headers is not None and rows:
        blocks = _emit_table_blocks(prefix, heading, sheet_name, headers, rows, start_row, block_budget)
        if any("!truncated" in item.source_path for item in blocks):
            truncated = True
    if truncated:
        blocks.append(block(f"{prefix}-truncated", "table", "[truncated: additional rows not indexed]", heading, 0, f"sheet:{sheet_name}!truncated"))
    samples = rows[:TABLE_SAMPLE_ROWS]
    meta = docreader_pb2.SheetMeta(
        name=sheet_name, header=headers or [], declared_rows=declared_rows,
        total_rows=declared_rows or total, parsed_rows=sink.parsed if sink is not None else indexed,
        column_count=len(headers or []), header_row=max(start_row - 1, 0),
        parse_status="truncated" if truncated else "parsed", truncated=truncated,
        sample_rows=[" | ".join(row) for row in samples],
        source_path=f"sheet:{sheet_name}!A{start_row}:{_column_letter(max(len(headers or []) - 1, 0))}{max(start_row + indexed - 1, start_row)}",
        stats_source="declared" if declared_rows else "scanned",
    )
    return blocks, meta


def _xlsx_media_counts(archive, sheet_targets):
    """Count spreadsheet images (xdr:pic) and charts referenced by drawings.
    Charts and pictures never become text here; the counts keep coverage
    honest without entering the block/vector budget."""
    images = 0
    charts = 0
    seen_drawings = set()
    for _, target in sheet_targets:
        relationships = _relationships(archive, target, posixpath.dirname(target))
        for rel_type, rel_target in relationships.values():
            if not rel_type.endswith("/drawing") or rel_target in seen_drawings:
                continue
            seen_drawings.add(rel_target)
            if not archive.has(rel_target):
                continue
            try:
                root = archive.read_xml(rel_target)
            except ValueError:
                continue
            images += sum(1 for _ in root.iter(f"{{{NS_XDR}}}pic"))
            drawing_rels = _relationships(archive, rel_target, posixpath.dirname(rel_target))
            charts += sum(1 for rel_type, _ in drawing_rels.values() if rel_type.endswith("/chart"))
    return images, charts


def parse_xlsx(source, filename, row_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "workbook"
    row_budget = [MAX_TABLE_ROWS]
    with _OoxmlArchive(source) as archive:
        workbook = archive.read_xml("xl/workbook.xml")
        relationships = _relationships(archive, "xl/workbook.xml", "xl")
        archive.shared = _shared_strings(archive)
        archive.style_dates = _style_date_flags(archive)
        sheets = []
        for node in workbook.findall(f"{{{NS_SML}}}sheets/{{{NS_SML}}}sheet"):
            name = node.attrib.get("name", "").strip()
            target = relationships.get(node.attrib.get(f"{{{NS_OFFICE_REL}}}id", ""))
            if not name or not target:
                raise ValueError("unsupported_corrupt_document")
            sheets.append((name, target[1]))

        images, charts = _xlsx_media_counts(archive, sheets)

        # Classify before parsing. A single huge sheet must not consume the
        # document budget or force every other sheet into keyword-only mode.
        planned = []
        for name, target in sheets[:MAX_XLSX_SHEETS]:
            declared_rows, _ = _sheet_dimension(archive, target)
            effective_rows = declared_rows
            if declared_rows > MAX_XLSX_ROWS:
                # A workbook dimension may include formatted-but-empty rows.
                # Only pay for a pre-scan when the declaration would otherwise
                # push the sheet into a lower storage tier.
                actual_rows = _count_sheet_rows(archive, target, MAX_XLSX_ROWS)
                effective_rows = actual_rows if actual_rows < MAX_XLSX_ROWS else max(declared_rows, actual_rows)
            planned.append({"name": name, "target": target, "declared": effective_rows, "mode": _classify_sheet(effective_rows)})
        full_rows = sum(item["declared"] for item in planned if item["mode"] == "full")
        for item in sorted([item for item in planned if item["mode"] == "full"], key=lambda value: value["declared"], reverse=True):
            if full_rows <= STORAGE_FULL_MAX_ROWS:
                break
            item["mode"] = "sampled"
            full_rows -= item["declared"]

        blocks = []
        index = 0
        parsed_total = 0
        for item in planned:
            name, target, mode = item["name"], item["target"], item["mode"]
            declared_rows = item["declared"]
            if mode == "full" and (len(blocks) >= MAX_TOTAL_BLOCKS or parsed_total >= MAX_TABLE_ROWS):
                mode = "metadata"
            if mode == "full":
                sheet_blocks, meta = _sheet_blocks(
                    archive, stem, name, target, f"sheet-{index}", MAX_SHEET_BLOCKS, declared_rows,
                    row_sink=row_sink, row_budget=row_budget,
                )
                if not sheet_blocks:
                    meta.parse_status = "metadata"
                    meta.truncated = True
            else:
                sheet_blocks, meta = _sheet_summary(
                    archive, stem, name, target, f"sheet-{index}", declared_rows, mode,
                    row_sink=row_sink, row_budget=row_budget,
                )
            blocks.extend(sheet_blocks)
            _stats_add_sheet(meta)
            parsed_total += min(int(meta.parsed_rows), MAX_XLSX_ROWS)
            index += 1
        for name, _ in sheets[MAX_XLSX_SHEETS:]:
            _stats_add_sheet(docreader_pb2.SheetMeta(
                name=name, parse_status="skipped", truncated=True, stats_source="skipped",
            ))
            _STATS.truncated = True
        if len(sheets) > MAX_XLSX_SHEETS:
            _STATS.truncated = True
        chart_index = 0
        for name in sorted(archive.names):
            if not (name.startswith("xl/charts/") and name.endswith(".xml")):
                continue
            chart = _chart_text(archive, name)
            if not chart:
                continue
            chart_index += 1
            blocks.append(block(f"chart-{chart_index}", "paragraph", chart[:MAX_BLOCK_CHARS], stem, 0, f"chart:{name}"))
        _stats_add_skipped(images=images, charts=max(charts - chart_index, 0))
    return blocks, ""


def _open_csv_text(source):
    if isinstance(source, (bytes, bytearray, memoryview)):
        stream = io.BytesIO(bytes(source))
    else:
        stream = open(source, "rb")
    head = stream.read(65536)
    try:
        head.decode("utf-8-sig")
        encoding = "utf-8-sig"
    except UnicodeDecodeError:
        encoding = "gb18030"
    sample = head.decode(encoding, errors="replace")
    try:
        delimiter = csv.Sniffer().sniff(sample, delimiters=",;\t|").delimiter
    except csv.Error:
        delimiter = ","
    stream.seek(0)
    return io.TextIOWrapper(stream, encoding=encoding, newline="", errors="replace"), delimiter


def parse_csv(source, filename, row_sink=None):
    text = None
    try:
        text, delimiter = _open_csv_text(source)
        reader = csv.reader(text, delimiter=delimiter)
        stem = os.path.splitext(os.path.basename(filename))[0] or "csv"
        headers = None
        window = []
        window_start = 2
        total = 0
        indexed = 0
        truncated = False
        row_truncated = False
        blocks_open = True
        sink = SheetRowSink(row_sink, stem) if row_sink else None
        blocks = []

        def flush():
            nonlocal window, blocks, truncated
            if not window:
                return
            budget = MAX_TOTAL_BLOCKS - len(blocks)
            if budget <= 0:
                truncated = True
                window = []
                return
            emitted = _emit_table_blocks("csv", stem, stem, headers, window, window_start, budget)
            blocks.extend(emitted)
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                truncated = True
            window = []

        try:
            for values in reader:
                if not any(value.strip() for value in values):
                    continue
                total += 1
                if headers is None:
                    headers = _normalize_table_headers(values)
                    if sink is not None:
                        sink.set_header(headers)
                    continue
                row = [_table_cell(values[index] if index < len(values) else "") for index in range(len(headers))]
                if sink is not None and not sink.add(total, row):
                    truncated = True
                    row_truncated = True
                    break
                if not blocks_open:
                    continue
                if indexed >= MAX_TABLE_ROWS:
                    truncated = True
                    if sink is None:
                        break
                    blocks_open = False
                    continue
                if not window:
                    window_start = 2 + indexed
                window.append(row)
                indexed += 1
                if len(window) >= MAX_TABLE_WINDOW_ROWS:
                    flush()
                    if truncated and sink is None:
                        break
        except csv.Error as error:
            raise ValueError("unsupported_corrupt_document") from error
        flush()
        if sink is not None:
            sink.finish(row_truncated)
            indexed = sink.parsed
        if headers is None:
            raise ValueError("empty_document")
        if not indexed:
            blocks = [block("csv-0", "table", " | ".join(headers), stem, 0, "csv:1:1")]
        if truncated and not any("truncated" in item.text for item in blocks):
            blocks.append(block("csv-truncated", "table", "[truncated: additional rows not indexed]", stem, 0, "csv:truncated"))
        _stats_add(total_rows=total, indexed_rows=indexed, total_sheets=1, indexed_sheets=1, truncated=truncated)
        return blocks, ""
    finally:
        if text is not None:
            text.close()
