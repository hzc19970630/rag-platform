import copy
import os
import posixpath
import re

from .shared import (
    MAX_BLOCK_CHARS,
    MAX_PPTX_SLIDES,
    MAX_SHAPE_PARAGRAPHS,
    MAX_SLIDE_SHAPES,
    MAX_TABLE_ROWS,
    MAX_TOTAL_BLOCKS,
    MAX_XLSX_COLUMNS,
    MAX_XLSX_ROWS,
    NS_C,
    NS_DML,
    NS_OFFICE_REL,
    NS_PKG_REL,
    NS_PML,
    NS_VML,
    NS_W,
    _OoxmlArchive,
    _STATS,
    _chart_text,
    _collapse,
    _emit_media_ocr,
    _image_mime,
    _image_size,
    _new_ocr_budget,
    _relationships,
    _resolve_target,
    _stats_add_skipped,
    block,
)
from .table_parsers import _emit_structured_table

def _docx_body_nodes(node):
    for child in node:
        if child.tag == f"{{{NS_W}}}sdt":
            content = child.find(f"{{{NS_W}}}sdtContent")
            if content is not None:
                yield from _docx_body_nodes(content)
        elif child.tag in (f"{{{NS_W}}}p", f"{{{NS_W}}}tbl"):
            yield child


def _docx_cell_text(cell):
    return _collapse("".join(node.text or "" for node in cell.iter(f"{{{NS_W}}}t")))


def _docx_row_values(row, previous):
    values = []
    column = 0
    for cell in row.findall(f"{{{NS_W}}}tc"):
        text = _docx_cell_text(cell)
        span = 1
        continued = False
        properties = cell.find(f"{{{NS_W}}}tcPr")
        if properties is not None:
            span_node = properties.find(f"{{{NS_W}}}gridSpan")
            if span_node is not None:
                raw = span_node.attrib.get(f"{{{NS_W}}}val") or span_node.attrib.get("val") or "1"
                try:
                    span = max(1, int(raw))
                except ValueError:
                    span = 1
            merge = properties.find(f"{{{NS_W}}}vMerge")
            if merge is not None:
                raw = merge.attrib.get(f"{{{NS_W}}}val") or merge.attrib.get("val") or "continue"
                continued = raw == "continue"
        if continued and column < len(previous):
            text = previous[column]
        for _ in range(span):
            if column >= MAX_XLSX_COLUMNS:
                break
            values.append(text)
            column += 1
    return values


def _docx_media_counts(archive, body):
    if body is None:
        return 0, 0, 0
    images = 0
    charts = 0
    for drawing in body.iter(f"{{{NS_W}}}drawing"):
        if drawing.find(f".//{{{NS_C}}}chart") is not None:
            charts += 1
        elif drawing.find(f".//{{{NS_W}}}txbxContent") is not None:
            # The box text becomes a textbox block; the drawing carries no media.
            continue
        else:
            images += 1
    for tag in ("pict", "object"):
        images += sum(1 for _ in body.iter(f"{{{NS_W}}}{tag}"))
    notes = 0
    for part, tag in (("word/footnotes.xml", "footnote"), ("word/endnotes.xml", "endnote")):
        if not archive.has(part):
            continue
        try:
            root = archive.read_xml(part)
        except ValueError:
            continue
        for note in root.findall(f"{{{NS_W}}}{tag}"):
            if note.attrib.get(f"{{{NS_W}}}id") in ("-1", "0"):
                continue
            if any((node.text or "").strip() for node in note.iter(f"{{{NS_W}}}t")):
                notes += 1
    if archive.has("word/comments.xml"):
        try:
            comments = archive.read_xml("word/comments.xml")
        except ValueError:
            comments = None
        if comments is not None:
            for comment in comments.findall(f"{{{NS_W}}}comment"):
                if any((node.text or "").strip() for node in comment.iter(f"{{{NS_W}}}t")):
                    notes += 1
    return images, charts, notes


def _strip_textboxes(node):
    """Remove text-box content before host paragraph text is read, so the box
    text is not glued onto the containing paragraph twice."""
    for parent in list(node.iter()):
        for child in list(parent):
            if child.tag == f"{{{NS_W}}}txbxContent":
                parent.remove(child)
    return node


def _docx_textbox_blocks(body, heading, stem):
    blocks = []
    seen = set()
    index = 0
    for textbox in body.iter(f"{{{NS_W}}}txbxContent"):
        paragraphs = []
        for paragraph in textbox.iter(f"{{{NS_W}}}p"):
            text = _collapse("".join(item.text or "" for item in paragraph.iter(f"{{{NS_W}}}t")))
            if text:
                paragraphs.append(text)
        joined = "\n".join(paragraphs).strip()
        # mc:Choice/mc:Fallback carry the same box twice; dedupe by text.
        if not joined or joined in seen:
            continue
        seen.add(joined)
        index += 1
        blocks.append(block(f"textbox-{index}", "paragraph", joined, heading or stem, 0, f"textbox:{index}"))
    return blocks


def _docx_emit_images(archive, node, rels, ocr_sink, ocr_budget, heading):
    """Emit embedded raster images inside a docx node when ocr_sink is active."""
    if not rels:
        return 0
    targets = []
    for blip in node.iter(f"{{{NS_DML}}}blip"):
        rel_id = blip.attrib.get(f"{{{NS_OFFICE_REL}}}embed", "")
        relation = rels.get(rel_id)
        if relation and relation[0].endswith("/image") and archive.has(relation[1]):
            targets.append(relation[1])
    for imagedata in node.iter(f"{{{NS_VML}}}imagedata"):
        rel_id = imagedata.attrib.get(f"{{{NS_OFFICE_REL}}}id", "")
        relation = rels.get(rel_id)
        if relation and relation[0].endswith("/image") and archive.has(relation[1]):
            targets.append(relation[1])
    emitted = 0
    for target in targets:
        payload = archive.read(target)
        if _emit_media_ocr(
            ocr_sink, ocr_budget, 0, payload,
            reason="embedded_image", vision_mode="describe",
            source_path=f"docx:{target}", heading_path=heading,
        ) == "emitted":
            emitted += 1
    return emitted


_DOCX_EN_HEADING_RE = re.compile(r"^heading[\s_-]*([1-6])$", re.IGNORECASE)
_DOCX_ZH_HEADING_RE = re.compile(r"^标题\s*([1-6])$")


def _docx_heading_level_from_name(name):
    cleaned = (name or "").strip()
    if not cleaned:
        return 0
    m_en = _DOCX_EN_HEADING_RE.match(cleaned)
    if m_en:
        return int(m_en.group(1))
    m_zh = _DOCX_ZH_HEADING_RE.match(cleaned)
    if m_zh:
        return int(m_zh.group(1))
    lower = cleaned.lower()
    if lower in ("heading", "title", "标题"):
        return 1
    if lower in ("subtitle", "副标题"):
        return 2
    if lower.startswith("heading"):
        return 1
    return 0


def _docx_outline_level(ppr):
    if ppr is None:
        return None
    outline = ppr.find(f"{{{NS_W}}}outlineLvl")
    if outline is None:
        return None
    raw = outline.attrib.get(f"{{{NS_W}}}val") or outline.attrib.get("val")
    if raw is None:
        return None
    try:
        val = int(str(raw).strip())
    except ValueError:
        return None
    if 0 <= val <= 5:
        return val + 1
    return 0


def _docx_style_heading_levels(archive):
    if not archive.has("word/styles.xml"):
        return {}
    try:
        root = archive.read_xml("word/styles.xml")
    except ValueError:
        return {}
    direct = {}
    based_on = {}
    for style in root.findall(f"{{{NS_W}}}style"):
        style_type = (style.attrib.get(f"{{{NS_W}}}type") or style.attrib.get("type") or "").strip().lower()
        if style_type and style_type != "paragraph":
            continue
        style_id = (style.attrib.get(f"{{{NS_W}}}styleId") or style.attrib.get("styleId") or "").strip()
        if not style_id:
            continue
        key = style_id.lower()
        lvl = _docx_outline_level(style.find(f"{{{NS_W}}}pPr"))
        if lvl is None:
            name_node = style.find(f"{{{NS_W}}}name")
            name_val = (name_node.attrib.get(f"{{{NS_W}}}val") or name_node.attrib.get("val") or "") if name_node is not None else ""
            name_lvl = _docx_heading_level_from_name(name_val) or _docx_heading_level_from_name(style_id)
            if name_lvl:
                lvl = name_lvl
        if lvl is not None:
            direct[key] = lvl
        parent = style.find(f"{{{NS_W}}}basedOn")
        if parent is not None:
            pval = (parent.attrib.get(f"{{{NS_W}}}val") or parent.attrib.get("val") or "").strip().lower()
            if pval:
                based_on[key] = pval

    resolved = {}
    for key in set(direct) | set(based_on):
        curr = key
        for _ in range(10):
            if curr in direct:
                if direct[curr] > 0:
                    resolved[key] = direct[curr]
                break
            curr = based_on.get(curr, "")
            if not curr:
                break
    return resolved


def _docx_paragraph_heading_level(node, style_levels):
    ppr = node.find(f"{{{NS_W}}}pPr")
    direct_outline = _docx_outline_level(ppr)
    if direct_outline is not None:
        return direct_outline
    if ppr is not None:
        style = ppr.find(f"{{{NS_W}}}pStyle")
        if style is not None:
            style_name = (style.attrib.get(f"{{{NS_W}}}val") or style.attrib.get("val") or "").strip()
            if style_name:
                by_name = _docx_heading_level_from_name(style_name)
                if by_name:
                    return by_name
                by_style = style_levels.get(style_name.lower(), 0)
                if by_style:
                    return by_style
    return 0


def _docx_footnote_blocks(archive, heading, stem):
    if not archive.has("word/footnotes.xml"):
        return []
    try:
        root = archive.read_xml("word/footnotes.xml")
    except ValueError:
        return []
    blocks = []
    for note in root.findall(f"{{{NS_W}}}footnote"):
        fn_id = (note.attrib.get(f"{{{NS_W}}}id") or note.attrib.get("id") or "").strip()
        fn_type = (note.attrib.get(f"{{{NS_W}}}type") or note.attrib.get("type") or "").strip().lower()
        if fn_id in ("-1", "0") or fn_type in ("separator", "continuationseparator", "continuationnotice"):
            continue
        paragraphs = []
        for paragraph in note.findall(f"{{{NS_W}}}p"):
            text = _collapse("".join(item.text or "" for item in paragraph.iter(f"{{{NS_W}}}t")))
            if text:
                paragraphs.append(text)
        if not paragraphs:
            fallback = _collapse("".join(item.text or "" for item in note.iter(f"{{{NS_W}}}t")))
            if fallback:
                paragraphs.append(fallback)
        joined = "\n".join(paragraphs).strip()
        if not joined:
            continue
        label_id = fn_id or str(len(blocks) + 1)
        blocks.append(block(
            f"footnote-{label_id}", "paragraph", joined[:MAX_BLOCK_CHARS],
            heading or stem, 0, f"footnote:{label_id}",
        ))
    return blocks


def parse_docx(source, filename="", row_sink=None, ocr_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "document"
    ocr_budget = _new_ocr_budget()
    blocks = []
    title = ""
    heading_stack = []
    last_heading = ""
    paragraph_index = 0
    table_index = 0
    row_budget = [MAX_TABLE_ROWS]
    with _OoxmlArchive(source) as archive:
        root = archive.read_xml("word/document.xml")
        body = root.find(f"{{{NS_W}}}body")
        images, charts, notes = _docx_media_counts(archive, body)
        style_levels = _docx_style_heading_levels(archive)
        word_rels = _relationships(archive, "word/document.xml", "word")
        chart_texts = []
        for name in sorted(archive.names):
            if not (name.startswith("word/charts/") and name.endswith(".xml")):
                continue
            chart = _chart_text(archive, name)
            if chart:
                chart_texts.append((name, chart))
        charts -= len(chart_texts)
        nodes = _docx_body_nodes(body) if body is not None else []
        for node in nodes:
            if node.tag == f"{{{NS_W}}}p":
                paragraph_index += 1
                heading_before = last_heading or stem
                stripped = _strip_textboxes(copy.deepcopy(node))
                text = "".join(item.text or "" for item in stripped.iter(f"{{{NS_W}}}t")).strip()
                if text:
                    heading_level = _docx_paragraph_heading_level(node, style_levels)
                    kind = "heading" if heading_level > 0 else "paragraph"
                    if kind == "heading":
                        heading_stack = heading_stack[: heading_level - 1] + [text]
                        last_heading = " / ".join(heading_stack)
                        if not title:
                            title = text
                    blocks.append(block(f"block-{paragraph_index}", kind, text, last_heading, 0, f"paragraph:{paragraph_index}"))
                if ocr_sink is not None:
                    _docx_emit_images(archive, node, word_rels, ocr_sink, ocr_budget, heading_before)
                if len(blocks) >= MAX_TOTAL_BLOCKS:
                    break
                continue
            if ocr_sink is not None:
                _docx_emit_images(archive, node, word_rels, ocr_sink, ocr_budget, last_heading or stem)
            table_index += 1
            rows = []
            previous = []
            truncated = False
            for row in node.findall(f"{{{NS_W}}}tr"):
                values = _docx_row_values(row, previous)
                previous = values
                if not any(value for value in values):
                    continue
                if len(rows) >= MAX_XLSX_ROWS:
                    truncated = True
                    break
                rows.append(values)
            if not rows:
                continue
            sheet = f"表格 {table_index}"
            table_blocks, _ = _emit_structured_table(
                row_sink, row_budget, sheet, last_heading or stem, rows[0], rows[1:],
                f"docx-table-{table_index}", truncated=truncated,
                block_budget=max(1, MAX_TOTAL_BLOCKS - len(blocks)),
            )
            blocks.extend(table_blocks)
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
        for index, (name, chart) in enumerate(chart_texts):
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
            blocks.append(block(f"chart-{index + 1}", "paragraph", chart[:MAX_BLOCK_CHARS], last_heading or stem, 0, f"chart:{name}"))
        if len(blocks) < MAX_TOTAL_BLOCKS and body is not None:
            blocks.extend(_docx_textbox_blocks(body, last_heading, stem)[: MAX_TOTAL_BLOCKS - len(blocks)])
        if len(blocks) < MAX_TOTAL_BLOCKS:
            footnote_blocks = _docx_footnote_blocks(archive, last_heading, stem)
            kept_footnotes = footnote_blocks[: MAX_TOTAL_BLOCKS - len(blocks)]
            blocks.extend(kept_footnotes)
            notes = max(notes - len(kept_footnotes), 0)
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    remaining_images = images if ocr_sink is None else ocr_budget["skipped_images"]
    _stats_add_skipped(images=remaining_images, charts=max(charts, 0), notes=notes)
    return blocks, title


def _smartart_text(archive, part):
    if not archive.has(part):
        return ""
    try:
        root = archive.read_xml(part)
    except ValueError:
        return ""
    texts, seen = [], set()
    for node in root.iter(f"{{{NS_DML}}}t"):
        value = _collapse(node.text or "")
        if value and value not in seen:
            seen.add(value)
            texts.append(value)
        if len(texts) >= 64:
            break
    return " / ".join(texts)


def _pptx_media_blocks(archive, part, page, heading, stem, state, relationships=None):
    """Chart/SmartArt text for one slide plus skipped-chart accounting."""
    blocks = []
    if relationships is None:
        relationships = _relationships(archive, part, posixpath.dirname(part))
    for rel_type, target in relationships.values():
        if rel_type.endswith("/chart"):
            if target in state["seen"]:
                continue
            state["seen"].add(target)
            chart = _chart_text(archive, target)
            if chart:
                state["extracted_charts"] += 1
                blocks.append(block(
                    f"slide-{page}-chart-{len(blocks)}", "paragraph", chart[:MAX_BLOCK_CHARS],
                    heading or stem, page, f"chart:{target}",
                ))
        elif rel_type.endswith("/diagramData"):
            if target in state["seen"]:
                continue
            state["seen"].add(target)
            smart = _smartart_text(archive, target)
            if smart:
                blocks.append(block(
                    f"slide-{page}-smartart-{len(blocks)}", "paragraph", smart[:MAX_BLOCK_CHARS],
                    heading or stem, page, f"smartart:{target}",
                ))
            else:
                state["skipped_smartart"] += 1
    return blocks


def _slide_paragraphs(tx_body):
    paragraphs = []
    for paragraph in tx_body.findall(f"{{{NS_DML}}}p"):
        text = _collapse("".join(node.text or "" for node in paragraph.iter(f"{{{NS_DML}}}t")))
        if text:
            paragraphs.append(text[:MAX_BLOCK_CHARS])
    return paragraphs


def _drawing_table(shape):
    table = shape.find(f".//{{{NS_DML}}}tbl")
    if table is None:
        return [], False
    rows = []
    previous = []
    truncated = False
    for row in table.findall(f"{{{NS_DML}}}tr"):
        if len(rows) >= MAX_XLSX_ROWS:
            truncated = True
            break
        values = []
        column = 0
        for cell in row.findall(f"{{{NS_DML}}}tc"):
            text = _collapse("".join(node.text or "" for node in cell.iter(f"{{{NS_DML}}}t")))
            span = 1
            continued = False
            properties = cell.find(f"{{{NS_DML}}}tcPr")
            if properties is not None:
                raw = properties.attrib.get("gridSpan", "1")
                try:
                    span = max(1, int(raw))
                except ValueError:
                    span = 1
                continued = (properties.attrib.get("vMerge", "0") or "0").lower() in ("1", "true")
            if continued and column < len(previous):
                text = previous[column]
            for _ in range(span):
                if column >= MAX_XLSX_COLUMNS:
                    break
                values.append(text)
                column += 1
        previous = values
        if any(value for value in values):
            rows.append(values)
    return rows, truncated


def _nested_shapes(parent, depth=0):
    for node in parent:
        if node.tag == f"{{{NS_PML}}}grpSp" and depth < 8:
            yield from _nested_shapes(node, depth + 1)
        elif node.tag in (f"{{{NS_PML}}}sp", f"{{{NS_PML}}}graphicFrame"):
            yield node


def _shape_name(shape):
    node = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}cNvPr")
    return node.attrib.get("name", "") if node is not None else ""


def _layout_title_placeholders(archive, slide_part, relationships=None, layout_cache=None):
    layout_part = ""
    if relationships is not None:
        for rel_type, target in relationships.values():
            if rel_type.endswith("/slideLayout"):
                layout_part = target
                break
    else:
        directory, name = posixpath.split(slide_part)
        rels_name = posixpath.join(directory, "_rels", name + ".rels")
        if not archive.has(rels_name):
            return set()
        root = archive.read_xml(rels_name)
        for rel in root.findall(f"{{{NS_PKG_REL}}}Relationship"):
            if rel.attrib.get("Type", "").endswith("/slideLayout"):
                layout_part = _resolve_target(directory, rel.attrib.get("Target", ""))
                break
    if not layout_part or not archive.has(layout_part):
        return set()
    if layout_cache is not None and layout_part in layout_cache:
        return layout_cache[layout_part]
    layout = archive.read_xml(layout_part)
    indices = set()
    for placeholder in layout.iter(f"{{{NS_PML}}}ph"):
        if placeholder.attrib.get("type", "") in ("title", "ctrTitle"):
            index = placeholder.attrib.get("idx", "")
            if index:
                indices.add(index)
    if layout_cache is not None:
        layout_cache[layout_part] = indices
    return indices


def _is_title_shape(shape, layout_titles):
    placeholder = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}nvPr/{{{NS_PML}}}ph")
    if placeholder is not None:
        if placeholder.attrib.get("type", "") in ("title", "ctrTitle"):
            return True
        index = placeholder.attrib.get("idx", "")
        return bool(layout_titles) and index in layout_titles
    return "title" in _shape_name(shape).lower()


def _slide_record(archive, part, root=None, relationships=None, layout_cache=None):
    if root is None:
        root = archive.read_xml(part)
    layout_titles = _layout_title_placeholders(
        archive, part, relationships=relationships, layout_cache=layout_cache,
    )
    tree = root.find(f"{{{NS_PML}}}cSld/{{{NS_PML}}}spTree")
    title_paragraphs, body_items = [], []
    if tree is not None:
        for shape in list(_nested_shapes(tree))[:MAX_SLIDE_SHAPES]:
            if shape.tag == f"{{{NS_PML}}}graphicFrame":
                rows, truncated = _drawing_table(shape)
                if rows:
                    body_items.append(("table", (rows, truncated)))
                continue
            tx_body = shape.find(f"{{{NS_PML}}}txBody")
            if tx_body is None:
                continue
            paragraphs = _slide_paragraphs(tx_body)[:MAX_SHAPE_PARAGRAPHS]
            if not paragraphs:
                continue
            if not title_paragraphs and _is_title_shape(shape, layout_titles):
                title_paragraphs = paragraphs
            else:
                body_items.extend(("paragraph", text) for text in paragraphs)
    items = [("heading", text) for text in title_paragraphs]
    items.extend(body_items)
    return (title_paragraphs[0] if title_paragraphs else ""), items


def _notes_text(root):
    paragraphs = []
    for shape in root.iter(f"{{{NS_PML}}}sp"):
        placeholder = shape.find(f"{{{NS_PML}}}nvSpPr/{{{NS_PML}}}nvPr/{{{NS_PML}}}ph")
        if placeholder is not None and placeholder.attrib.get("type") in ("sldNum", "hdr", "ftr", "dt"):
            continue
        tx_body = shape.find(f"{{{NS_PML}}}txBody")
        if tx_body is not None:
            paragraphs.extend(_slide_paragraphs(tx_body)[:MAX_SHAPE_PARAGRAPHS])
        else:
            fallback = _collapse("".join(node.text or "" for node in shape.iter(f"{{{NS_DML}}}t")))
            if fallback:
                paragraphs.append(fallback)
    return "\n".join(paragraphs).strip()


def _pptx_slide_notes(archive, part, relationships=None):
    if relationships is None:
        relationships = _relationships(archive, part, posixpath.dirname(part))
    for rel_type, target in relationships.values():
        if not rel_type.endswith("/notesSlide") or not archive.has(target):
            continue
        try:
            text = _notes_text(archive.read_xml(target))
        except ValueError:
            continue
        if text:
            return text
    return ""


def _pptx_media_counts(archive, parts):
    images = 0
    charts = 0
    notes = 0
    for part in parts:
        root = archive.read_xml(part)
        rels = _relationships(archive, part, posixpath.dirname(part))
        images += sum(1 for _ in root.iter(f"{{{NS_PML}}}pic"))
        charts += sum(1 for _ in root.iter(f"{{{NS_C}}}chart"))
        if _pptx_slide_notes(archive, part, relationships=rels):
            notes += 1
    return images, charts, notes


def _pptx_slide_size(presentation):
    size = presentation.find(f"{{{NS_PML}}}sldSz")
    try:
        return int(size.attrib.get("cx", "12192000")), int(size.attrib.get("cy", "6858000"))
    except (AttributeError, ValueError):
        return 12192000, 6858000


def _pptx_full_page_image(archive, part, slide_size, root=None, relationships=None):
    """Largest picture that covers at least half the slide, or None."""
    if root is None:
        try:
            root = archive.read_xml(part)
        except ValueError:
            return None
    if relationships is None:
        relationships = _relationships(archive, part, posixpath.dirname(part))
    slide_area = max(slide_size[0] * slide_size[1], 1)
    best = None
    for pic in root.iter(f"{{{NS_PML}}}pic"):
        blip = pic.find(f".//{{{NS_DML}}}blip")
        if blip is None:
            continue
        relation = relationships.get(blip.attrib.get(f"{{{NS_OFFICE_REL}}}embed", ""))
        if relation is None or not relation[0].endswith("/image") or not archive.has(relation[1]):
            continue
        extent = pic.find(f"{{{NS_PML}}}spPr/{{{NS_DML}}}xfrm/{{{NS_DML}}}ext")
        if extent is None:
            continue
        try:
            width = int(extent.attrib.get("cx", "0"))
            height = int(extent.attrib.get("cy", "0"))
        except ValueError:
            continue
        if width * height * 2 < slide_area:
            continue
        if best is None or width * height > best[0]:
            best = (width * height, relation[1])
    if best is None:
        return None
    target = best[1]
    payload = archive.read(target)
    try:
        mime_type = _image_mime(payload)
    except ValueError:
        return None
    width, height = _image_size(payload, mime_type)
    return target, payload, mime_type, width, height


def _pptx_ocr_pages(
    archive,
    part,
    page,
    slide_size,
    ocr_sink,
    budget,
    has_text=False,
    heading_path="",
    root=None,
    relationships=None,
):
    """Emit OcrPage events for full-page image slides and mixed slide pictures."""
    if root is None:
        try:
            root = archive.read_xml(part)
        except ValueError:
            return 0, 0
    if relationships is None:
        relationships = _relationships(archive, part, posixpath.dirname(part))
    if not has_text:
        image = _pptx_full_page_image(
            archive, part, slide_size, root=root, relationships=relationships,
        )
        if image is not None:
            target, payload, _, _, _ = image
            if ocr_sink is None or target in budget["seen"]:
                return 0, 0
            budget["seen"].add(target)
            emitted = 1 if _emit_media_ocr(
                ocr_sink, budget, page, payload,
                reason="image_slide", vision_mode="ocr",
                source_path="", heading_path=heading_path,
            ) == "emitted" else 0
            return emitted, 0
    if ocr_sink is None:
        return 0, 0
    emitted = 0
    for pic in root.iter(f"{{{NS_PML}}}pic"):
        blip = pic.find(f".//{{{NS_DML}}}blip")
        if blip is None:
            continue
        relation = relationships.get(blip.attrib.get(f"{{{NS_OFFICE_REL}}}embed", ""))
        if relation is None or not relation[0].endswith("/image") or not archive.has(relation[1]):
            continue
        target = relation[1]
        payload = archive.read(target)
        if _emit_media_ocr(
            ocr_sink, budget, page, payload,
            reason="embedded_image", vision_mode="describe",
            source_path=f"pptx:{page}:{target}", heading_path=heading_path,
        ) == "emitted":
            emitted += 1
    return emitted, 0


def parse_pptx(source, filename, row_sink=None, ocr_sink=None):
    stem = os.path.splitext(os.path.basename(filename))[0] or "presentation"
    row_budget = [MAX_TABLE_ROWS]
    with _OoxmlArchive(source) as archive:
        presentation = archive.read_xml("ppt/presentation.xml")
        slide_size = _pptx_slide_size(presentation)
        relationships = _relationships(archive, "ppt/presentation.xml", "ppt")
        parts = []
        for node in presentation.findall(f"{{{NS_PML}}}sldIdLst/{{{NS_PML}}}sldId"):
            target = relationships.get(node.attrib.get(f"{{{NS_OFFICE_REL}}}id", ""))
            if not target:
                raise ValueError("unsupported_corrupt_document")
            parts.append(target[1])

        # Parse each slide XML, its relationships, and its notes XML at most
        # ONCE and reuse the parsed trees across media counts, text/table
        # extraction, notes, and OCR passes.
        visible_parts = parts[:MAX_PPTX_SLIDES]
        layout_cache = {}
        images = 0
        charts = 0
        notes = 0
        records = []
        for page, part in enumerate(visible_parts, 1):
            slide_root = archive.read_xml(part)
            slide_rels = _relationships(archive, part, posixpath.dirname(part))
            images += sum(1 for _ in slide_root.iter(f"{{{NS_PML}}}pic"))
            charts += sum(1 for _ in slide_root.iter(f"{{{NS_C}}}chart"))
            note_text = _pptx_slide_notes(archive, part, relationships=slide_rels)
            if note_text:
                notes += 1
            record = _slide_record(
                archive, part, root=slide_root, relationships=slide_rels, layout_cache=layout_cache,
            )
            records.append((page, part, slide_root, slide_rels, note_text, record))

        deck_title = next((title for _, _, _, _, _, (title, _) in records if title), "")
        heading_root = deck_title or stem
        blocks = []
        media_state = {"seen": set(), "extracted_charts": 0, "skipped_smartart": 0}
        ocr_budget = _new_ocr_budget()
        extracted_notes = 0
        for page, part, slide_root, slide_rels, note_text, (title, items) in records:
            if len(blocks) >= MAX_TOTAL_BLOCKS:
                break
            heading_path = heading_root if not title or title == heading_root else f"{heading_root} / {title}"
            table_index = 0
            for kind, payload in items:
                if len(blocks) >= MAX_TOTAL_BLOCKS:
                    break
                if kind == "table":
                    table_index += 1
                    rows, truncated = payload
                    sheet = f"第{page}页 表格{table_index}"
                    table_blocks, _ = _emit_structured_table(
                        row_sink, row_budget, sheet, heading_path, rows[0], rows[1:],
                        f"pptx-{page}-{table_index}", truncated=truncated,
                        block_budget=max(1, MAX_TOTAL_BLOCKS - len(blocks)),
                    )
                    blocks.extend(table_blocks)
                    continue
                blocks.append(block(f"slide-{page}-{len(blocks)}", kind, payload, heading_path, page, f"slide:{page}"))
            if len(blocks) < MAX_TOTAL_BLOCKS:
                blocks.extend(
                    _pptx_media_blocks(archive, part, page, heading_path, stem, media_state, relationships=slide_rels)
                )
            if len(blocks) < MAX_TOTAL_BLOCKS and note_text:
                blocks.append(block(
                    f"slide-{page}-notes", "paragraph", note_text[:MAX_BLOCK_CHARS],
                    heading_path, page, f"slide:{page}:notes",
                ))
                extracted_notes += 1
            _pptx_ocr_pages(
                archive, part, page, slide_size, ocr_sink, ocr_budget,
                has_text=bool(items), heading_path=heading_path,
                root=slide_root, relationships=slide_rels,
            )
        charts = max(charts - media_state["extracted_charts"], 0) + media_state["skipped_smartart"]
        if len(parts) > len(records) or len(blocks) >= MAX_TOTAL_BLOCKS:
            blocks.append(block("slide-truncated", "paragraph", f"[truncated: {max(len(parts) - len(records), 1)} more slides]", heading_root, 0, "slide:truncated"))
    _STATS.ocr_pages = getattr(_STATS, "ocr_pages", 0) + ocr_budget["rendered"]
    _STATS.skipped_ocr_pages = getattr(_STATS, "skipped_ocr_pages", []) + ocr_budget["skipped"]
    remaining_images = images if ocr_sink is None else ocr_budget["skipped_images"]
    _stats_add_skipped(images=remaining_images, charts=charts, notes=max(notes - extracted_notes, 0))
    return blocks, deck_title


def render_pptx_page(source, filename, target_page, purpose="preview"):
    """Render one 1-based PPTX slide's raster image(s) for review or OCR retry."""
    stem = os.path.splitext(os.path.basename(filename))[0] or "presentation"
    with _OoxmlArchive(source) as archive:
        presentation = archive.read_xml("ppt/presentation.xml")
        slide_size = _pptx_slide_size(presentation)
        relationships = _relationships(archive, "ppt/presentation.xml", "ppt")
        parts = []
        for node in presentation.findall(f"{{{NS_PML}}}sldIdLst/{{{NS_PML}}}sldId"):
            target = relationships.get(node.attrib.get(f"{{{NS_OFFICE_REL}}}id", ""))
            if not target:
                raise ValueError("unsupported_corrupt_document")
            parts.append(target[1])
        visible_parts = parts[:MAX_PPTX_SLIDES]
        total_pages = len(visible_parts)
        if target_page < 1 or target_page > total_pages:
            raise ValueError("page_out_of_range")
        layout_cache = {}
        part = visible_parts[target_page - 1]
        slide_root = archive.read_xml(part)
        slide_rels = _relationships(archive, part, posixpath.dirname(part))
        title, items = _slide_record(
            archive, part, root=slide_root, relationships=slide_rels, layout_cache=layout_cache,
        )
        heading_root = title or stem
        for candidate_part in visible_parts:
            if candidate_part == part:
                candidate_title = title
            else:
                cand_rels = _relationships(archive, candidate_part, posixpath.dirname(candidate_part))
                candidate_title, _ = _slide_record(
                    archive, candidate_part, relationships=cand_rels, layout_cache=layout_cache,
                )
            if candidate_title:
                heading_root = candidate_title
                break
        heading_path = heading_root if not title or title == heading_root else f"{heading_root} / {title}"
        collected = []
        budget = _new_ocr_budget(unlimited=True)
        _pptx_ocr_pages(
            archive, part, target_page, slide_size, collected.append, budget,
            has_text=bool(items), heading_path=heading_path,
            root=slide_root, relationships=slide_rels,
        )
        if not collected and budget["skipped"]:
            raise ValueError(budget["skipped"][0]["reason"])
        if purpose == "preview" and not collected:
            raise ValueError("page_not_renderable")
        return total_pages, collected
