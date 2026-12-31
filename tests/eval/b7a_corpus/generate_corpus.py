#!/usr/bin/env python3
"""Deterministic pure-stdlib generator for the B7a multi-format binary corpus.

Generates compact, real binary documents (zero external dependencies) in
tests/eval/b7a_corpus/ along with corpus_manifest.json:

  1. digital_financial_report.pdf  - 2-page born-digital PDF (Base-14 Courier/Helvetica)
                                     with prose + aligned spaced-column financial tables
                                     exercising docreader pdf_parser._try_parse_spaced_table.
  2. scanned_invoice_ocr.pdf       - 1-page image-only scanned PDF (ZERO /Type1 font or
                                     Tj text operators) rendered with an anti-aliased
                                     pure-stdlib vector-stroke rasterizer at 200 DPI so
                                     Tesseract 5 reads it with low CER.
  3. governance_policy_table.docx  - Real OOXML .docx with Heading1/Heading2, paragraphs,
                                     and a structured table using w:gridSpan & w:vMerge.
  4. regional_ledger.xlsx          - Real OOXML .xlsx with 2 sheets (FinancialSummary and
                                     SLAMetrics) exercising multi-table extraction & TEDS.

Usage:
    python3 tests/eval/b7a_corpus/generate_corpus.py
"""

from __future__ import annotations

import html
import io
import json
import math
from pathlib import Path
from typing import Dict, List, Sequence, Tuple
import zipfile
import zlib

CORPUS_DIR = Path(__file__).resolve().parent
FIXED_ZIP_DATE = (2025, 1, 1, 0, 0, 0)

# Clean anti-aliased sans-serif stroke font in normalized (0..6, 0..10) coords.
# Uppercase spans y=0..8, lowercase x-height y=2.8..8, descenders y=8..10.2.
_VECTOR_GLYPHS: Dict[str, List[List[Tuple[float, float]]]] = {
    " ": [],
    "A": [[(0.0, 8.0), (3.0, 0.0), (6.0, 8.0)], [(1.2, 5.3), (4.8, 5.3)]],
    "B": [
        [(0.0, 0.0), (0.0, 8.0), (4.2, 8.0), (5.5, 7.0), (5.5, 5.0), (4.2, 4.0), (0.0, 4.0)],
        [(0.0, 0.0), (3.8, 0.0), (5.0, 1.0), (5.0, 3.0), (3.8, 4.0)],
    ],
    "C": [[(5.8, 1.5), (4.5, 0.0), (1.8, 0.0), (0.3, 1.8), (0.3, 6.2), (1.8, 8.0), (4.5, 8.0), (5.8, 6.5)]],
    "D": [[(0.0, 0.0), (0.0, 8.0), (3.6, 8.0), (5.5, 6.2), (5.5, 1.8), (3.6, 0.0), (0.0, 0.0)]],
    "E": [[(5.5, 0.0), (0.0, 0.0), (0.0, 8.0), (5.5, 8.0)], [(0.0, 4.0), (4.5, 4.0)]],
    "F": [[(5.5, 0.0), (0.0, 0.0), (0.0, 8.0)], [(0.0, 4.0), (4.5, 4.0)]],
    "G": [[(5.8, 1.5), (4.5, 0.0), (1.8, 0.0), (0.3, 1.8), (0.3, 6.2), (1.8, 8.0), (4.8, 8.0), (5.8, 6.5), (5.8, 4.3), (3.3, 4.3)]],
    "H": [[(0.0, 0.0), (0.0, 8.0)], [(5.6, 0.0), (5.6, 8.0)], [(0.0, 4.0), (5.6, 4.0)]],
    "I": [[(1.2, 0.0), (4.8, 0.0)], [(3.0, 0.0), (3.0, 8.0)], [(1.2, 8.0), (4.8, 8.0)]],
    "J": [[(4.8, 0.0), (4.8, 6.2), (3.6, 8.0), (1.5, 8.0), (0.4, 6.6)]],
    "K": [[(0.0, 0.0), (0.0, 8.0)], [(5.6, 0.0), (0.3, 4.5)], [(1.8, 3.4), (5.8, 8.0)]],
    "L": [[(0.0, 0.0), (0.0, 8.0), (5.5, 8.0)]],
    "M": [[(0.0, 8.0), (0.0, 0.0), (3.0, 5.2), (6.0, 0.0), (6.0, 8.0)]],
    "N": [[(0.0, 8.0), (0.0, 0.0), (5.6, 8.0), (5.6, 0.0)]],
    "O": [[(1.8, 0.0), (4.2, 0.0), (5.7, 1.8), (5.7, 6.2), (4.2, 8.0), (1.8, 8.0), (0.3, 6.2), (0.3, 1.8), (1.8, 0.0)]],
    "P": [[(0.0, 8.0), (0.0, 0.0), (4.0, 0.0), (5.5, 1.2), (5.5, 3.2), (4.0, 4.4), (0.0, 4.4)]],
    "Q": [
        [(1.8, 0.0), (4.2, 0.0), (5.7, 1.8), (5.7, 6.2), (4.2, 8.0), (1.8, 8.0), (0.3, 6.2), (0.3, 1.8), (1.8, 0.0)],
        [(3.6, 5.8), (5.9, 8.4)],
    ],
    "R": [
        [(0.0, 8.0), (0.0, 0.0), (4.0, 0.0), (5.5, 1.2), (5.5, 3.0), (4.0, 4.2), (0.0, 4.2)],
        [(3.4, 4.2), (5.6, 8.0)],
    ],
    "S": [[(5.5, 1.4), (4.2, 0.0), (1.6, 0.0), (0.4, 1.2), (0.4, 2.8), (1.6, 3.8), (4.4, 4.4), (5.7, 5.4), (5.7, 6.8), (4.4, 8.0), (1.5, 8.0), (0.2, 6.6)]],
    "T": [[(0.0, 0.0), (6.0, 0.0)], [(3.0, 0.0), (3.0, 8.0)]],
    "U": [[(0.3, 0.0), (0.3, 6.2), (1.8, 8.0), (4.2, 8.0), (5.7, 6.2), (5.7, 0.0)]],
    "V": [[(0.0, 0.0), (3.0, 8.0), (6.0, 0.0)]],
    "W": [[(0.0, 0.0), (1.3, 8.0), (3.0, 3.0), (4.7, 8.0), (6.0, 0.0)]],
    "X": [[(0.2, 0.0), (5.8, 8.0)], [(5.8, 0.0), (0.2, 8.0)]],
    "Y": [[(0.0, 0.0), (3.0, 4.2), (6.0, 0.0)], [(3.0, 4.2), (3.0, 8.0)]],
    "Z": [[(0.2, 0.0), (5.8, 0.0), (0.2, 8.0), (5.8, 8.0)]],
    "a": [
        [(0.8, 3.6), (2.2, 2.8), (4.2, 2.8), (5.2, 3.8), (5.2, 8.0)],
        [(5.2, 5.0), (1.8, 5.0), (0.5, 5.9), (0.5, 7.2), (1.8, 8.0), (3.9, 8.0), (5.2, 6.9)],
    ],
    "b": [[(0.5, 0.0), (0.5, 8.0)], [(0.5, 4.2), (1.8, 2.8), (4.2, 2.8), (5.4, 4.2), (5.4, 6.6), (4.2, 8.0), (1.8, 8.0), (0.5, 6.6)]],
    "c": [[(5.2, 3.8), (4.0, 2.8), (1.8, 2.8), (0.5, 4.2), (0.5, 6.6), (1.8, 8.0), (4.0, 8.0), (5.2, 7.0)]],
    "d": [[(5.4, 0.0), (5.4, 8.0)], [(5.4, 4.2), (4.1, 2.8), (1.7, 2.8), (0.5, 4.2), (0.5, 6.6), (1.7, 8.0), (4.1, 8.0), (5.4, 6.6)]],
    "e": [[(0.5, 5.4), (5.4, 5.4), (5.4, 4.1), (4.1, 2.8), (1.8, 2.8), (0.5, 4.1), (0.5, 6.7), (1.8, 8.0), (4.4, 8.0), (5.3, 7.2)]],
    "f": [[(4.8, 0.4), (3.6, 0.0), (2.4, 0.8), (2.4, 8.0)], [(0.8, 3.1), (4.6, 3.1)]],
    "g": [
        [(5.3, 2.8), (5.3, 8.8), (4.0, 10.2), (1.6, 10.2), (0.6, 9.4)],
        [(5.3, 4.1), (4.0, 2.8), (1.7, 2.8), (0.5, 4.1), (0.5, 6.5), (1.7, 7.8), (4.0, 7.8), (5.3, 6.5)],
    ],
    "h": [[(0.5, 0.0), (0.5, 8.0)], [(0.5, 4.4), (1.9, 2.8), (4.1, 2.8), (5.3, 4.0), (5.3, 8.0)]],
    "i": [[(3.0, 0.6), (3.0, 1.1)], [(3.0, 2.9), (3.0, 8.0)]],
    "j": [[(3.6, 0.6), (3.6, 1.1)], [(3.6, 2.9), (3.6, 8.9), (2.6, 10.2), (1.2, 10.2)]],
    "k": [[(0.6, 0.0), (0.6, 8.0)], [(5.2, 2.8), (0.8, 5.8)], [(2.2, 5.0), (5.4, 8.0)]],
    "l": [[(3.0, 0.0), (3.0, 7.4), (3.8, 8.0)]],
    "m": [
        [(0.3, 2.8), (0.3, 8.0)],
        [(0.3, 4.2), (1.4, 2.8), (2.4, 2.8), (3.1, 4.0), (3.1, 8.0)],
        [(3.1, 4.2), (4.1, 2.8), (5.1, 2.8), (5.8, 4.0), (5.8, 8.0)],
    ],
    "n": [[(0.6, 2.8), (0.6, 8.0)], [(0.6, 4.4), (1.9, 2.8), (4.1, 2.8), (5.3, 4.0), (5.3, 8.0)]],
    "o": [[(1.8, 2.8), (4.2, 2.8), (5.4, 4.2), (5.4, 6.6), (4.2, 8.0), (1.8, 8.0), (0.6, 6.6), (0.6, 4.2), (1.8, 2.8)]],
    "p": [[(0.6, 2.8), (0.6, 10.2)], [(0.6, 4.2), (1.9, 2.8), (4.1, 2.8), (5.4, 4.2), (5.4, 6.6), (4.1, 8.0), (1.9, 8.0), (0.6, 6.6)]],
    "q": [[(5.4, 2.8), (5.4, 10.2)], [(5.4, 4.2), (4.1, 2.8), (1.9, 2.8), (0.6, 4.2), (0.6, 6.6), (1.9, 8.0), (4.1, 8.0), (5.4, 6.6)]],
    "r": [[(1.0, 2.8), (1.0, 8.0)], [(1.0, 4.6), (2.2, 3.0), (3.8, 2.8), (5.0, 3.2)]],
    "s": [[(5.1, 3.7), (4.0, 2.8), (1.8, 2.8), (0.7, 3.6), (0.7, 4.7), (1.8, 5.3), (4.1, 5.7), (5.2, 6.4), (5.2, 7.2), (4.0, 8.0), (1.6, 8.0), (0.5, 7.1)]],
    "t": [[(2.6, 0.6), (2.6, 7.1), (3.6, 8.0), (4.8, 7.8)], [(1.0, 2.9), (4.6, 2.9)]],
    "u": [[(0.6, 2.8), (0.6, 6.6), (1.8, 8.0), (3.9, 8.0), (5.3, 6.6)], [(5.3, 2.8), (5.3, 8.0)]],
    "v": [[(0.4, 2.8), (3.0, 8.0), (5.6, 2.8)]],
    "w": [[(0.2, 2.8), (1.5, 8.0), (3.0, 4.2), (4.5, 8.0), (5.8, 2.8)]],
    "x": [[(0.6, 2.8), (5.4, 8.0)], [(5.4, 2.8), (0.6, 8.0)]],
    "y": [[(0.6, 2.8), (3.0, 7.8)], [(5.4, 2.8), (2.0, 10.2), (0.8, 10.2)]],
    "z": [[(0.6, 2.8), (5.4, 2.8), (0.6, 8.0), (5.4, 8.0)]],
    "0": [[(1.8, 0.0), (4.2, 0.0), (5.5, 1.6), (5.5, 6.4), (4.2, 8.0), (1.8, 8.0), (0.5, 6.4), (0.5, 1.6), (1.8, 0.0)]],
    "1": [[(1.4, 1.6), (3.2, 0.0), (3.2, 8.0)], [(1.2, 8.0), (5.2, 8.0)]],
    "2": [[(0.6, 1.8), (1.8, 0.0), (4.2, 0.0), (5.5, 1.4), (5.5, 3.0), (0.5, 8.0), (5.6, 8.0)]],
    "3": [
        [(0.6, 1.4), (1.8, 0.0), (4.2, 0.0), (5.4, 1.2), (5.4, 2.8), (4.0, 3.8), (2.4, 3.8)],
        [(4.0, 3.8), (5.6, 5.0), (5.6, 6.8), (4.2, 8.0), (1.7, 8.0), (0.5, 6.8)],
    ],
    "4": [[(4.4, 8.0), (4.4, 0.0), (0.4, 5.4), (5.8, 5.4)]],
    "5": [[(5.2, 0.0), (0.8, 0.0), (0.6, 3.6), (3.8, 3.6), (5.5, 4.8), (5.5, 6.8), (4.2, 8.0), (1.6, 8.0), (0.5, 6.8)]],
    "6": [[(5.0, 1.2), (3.8, 0.0), (1.8, 0.0), (0.5, 1.8), (0.5, 6.4), (1.8, 8.0), (4.2, 8.0), (5.5, 6.6), (5.5, 4.8), (4.2, 3.6), (1.6, 3.6), (0.5, 4.8)]],
    "7": [[(0.4, 0.0), (5.6, 0.0), (2.2, 8.0)]],
    "8": [[(1.8, 3.8), (0.6, 2.8), (0.6, 1.2), (1.8, 0.0), (4.2, 0.0), (5.4, 1.2), (5.4, 2.8), (4.2, 3.8), (1.8, 3.8), (0.4, 5.0), (0.4, 6.8), (1.8, 8.0), (4.2, 8.0), (5.6, 6.8), (5.6, 5.0), (4.2, 3.8)]],
    "9": [[(5.5, 3.2), (4.2, 4.4), (1.8, 4.4), (0.5, 3.2), (0.5, 1.4), (1.8, 0.0), (4.2, 0.0), (5.5, 1.6), (5.5, 6.2), (4.2, 8.0), (2.0, 8.0), (0.8, 7.0)]],
    ".": [[(2.6, 7.4), (3.2, 7.4), (3.2, 8.0), (2.6, 8.0), (2.6, 7.4)]],
    ",": [[(3.2, 7.3), (2.6, 9.2)]],
    ":": [[(2.7, 2.8), (3.2, 2.8)], [(2.7, 7.5), (3.2, 7.5)]],
    ";": [[(2.7, 2.8), (3.2, 2.8)], [(3.2, 7.3), (2.5, 9.2)]],
    "-": [[(1.0, 4.5), (5.0, 4.5)]],
    "_": [[(0.4, 8.6), (5.6, 8.6)]],
    "+": [[(3.0, 2.2), (3.0, 6.6)], [(0.8, 4.4), (5.2, 4.4)]],
    "=": [[(0.8, 3.2), (5.2, 3.2)], [(0.8, 5.6), (5.2, 5.6)]],
    "/": [[(5.2, 0.0), (0.8, 8.0)]],
    "%": [
        [(5.2, 0.2), (0.8, 7.8)],
        [(1.2, 0.4), (2.2, 0.4), (2.2, 1.8), (1.2, 1.8), (1.2, 0.4)],
        [(3.8, 6.2), (4.8, 6.2), (4.8, 7.6), (3.8, 7.6), (3.8, 6.2)],
    ],
    "$": [
        [(3.0, -0.6), (3.0, 8.6)],
        [(5.2, 1.6), (4.0, 0.4), (1.8, 0.4), (0.8, 1.4), (0.8, 2.8), (1.8, 3.7), (4.2, 4.3), (5.2, 5.2), (5.2, 6.6), (4.0, 7.6), (1.8, 7.6), (0.6, 6.4)],
    ],
    "(": [[(4.2, 0.0), (2.4, 2.0), (2.0, 4.0), (2.4, 6.0), (4.2, 8.0)]],
    ")": [[(1.8, 0.0), (3.6, 2.0), (4.0, 4.0), (3.6, 6.0), (1.8, 8.0)]],
    "|": [[(3.0, -1.0), (3.0, 9.5)]],
    "#": [[(2.0, 0.5), (1.4, 7.5)], [(4.4, 0.5), (3.8, 7.5)], [(0.4, 2.8), (5.6, 2.8)], [(0.2, 5.4), (5.4, 5.4)]],
    "&": [[(5.4, 8.0), (1.2, 3.2), (1.2, 1.2), (2.4, 0.0), (3.8, 0.0), (4.6, 1.0), (4.6, 2.2), (0.6, 5.4), (0.6, 7.0), (1.8, 8.0), (3.6, 8.0), (5.4, 5.4)]],
    "!": [[(3.0, 0.0), (3.0, 5.6)], [(3.0, 7.5), (3.0, 8.0)]],
    "?": [[(1.0, 1.6), (2.2, 0.0), (4.2, 0.0), (5.2, 1.2), (5.2, 2.6), (3.0, 4.2), (3.0, 5.8)], [(3.0, 7.5), (3.0, 8.0)]],
    "[": [[(4.2, 0.0), (1.8, 0.0), (1.8, 8.0), (4.2, 8.0)]],
    "]": [[(1.8, 0.0), (4.2, 0.0), (4.2, 8.0), (1.8, 8.0)]],
    "<": [[(4.8, 1.5), (1.0, 4.2), (4.8, 6.9)]],
    ">": [[(1.2, 1.5), (5.0, 4.2), (1.2, 6.9)]],
    "'": [[(3.0, 0.0), (3.0, 2.2)]],
    '"': [[(2.0, 0.0), (2.0, 2.2)], [(4.0, 0.0), (4.0, 2.2)]],
}


def _escape_pdf_text(text: str) -> str:
    return text.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")


def build_digital_pdf(pages_lines: Sequence[Sequence[Tuple[int, int, str, str, int]]]) -> bytes:
    """Build a multi-page born-digital PDF using Base-14 Courier & Helvetica fonts.

    Each page entry is a sequence of (x_pt, y_pt, text, font_key, font_size) tuples
    where font_key is 'F1' (Helvetica) or 'F2' (Courier).
    """
    num_pages = len(pages_lines)
    # Obj 1: Catalog, Obj 2: Pages, Obj 3: Helvetica, Obj 4: Courier
    # Page i: Page obj = 5 + 2*i, Content obj = 6 + 2*i
    page_refs = " ".join(f"{5 + 2 * i} 0 R" for i in range(num_pages))
    objs: List[bytes] = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        f"<< /Type /Pages /Kids [{page_refs}] /Count {num_pages} >>".encode("ascii"),
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>",
    ]
    for idx, items in enumerate(pages_lines):
        stream_cmds = ["BT"]
        for x_pt, y_pt, text, font_key, font_size in items:
            stream_cmds.append(f"/{font_key} {font_size} Tf")
            stream_cmds.append(f"1 0 0 1 {x_pt} {y_pt} Tm")
            stream_cmds.append(f"({_escape_pdf_text(text)}) Tj")
        stream_cmds.append("ET")
        stream = ("\n".join(stream_cmds) + "\n").encode("ascii")
        content_num = 6 + 2 * idx
        page_obj = (
            f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
            f"/Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> "
            f"/Contents {content_num} 0 R >>"
        ).encode("ascii")
        content_obj = (
            f"<< /Length {len(stream)} >>\nstream\n".encode("ascii")
            + stream
            + b"endstream"
        )
        objs.append(page_obj)
        objs.append(content_obj)

    out = bytearray(b"%PDF-1.4\n")
    offsets = [0]
    for num, body in enumerate(objs, start=1):
        offsets.append(len(out))
        out.extend(f"{num} 0 obj\n".encode("ascii"))
        out.extend(body)
        out.extend(b"\nendobj\n")
    xref_pos = len(out)
    out.extend(f"xref\n0 {len(objs) + 1}\n0000000000 65535 f \n".encode("ascii"))
    for off in offsets[1:]:
        out.extend(f"{off:010d} 00000 n \n".encode("ascii"))
    out.extend(
        f"trailer\n<< /Size {len(objs) + 1} /Root 1 0 R >>\nstartxref\n{xref_pos}\n%%EOF\n".encode("ascii")
    )
    return bytes(out)


def _rasterize_vector_page(
    lines: Sequence[str],
    *,
    width: int = 1654,
    height: int = 2339,
    scale_x: float = 2.5,
    scale_y: float = 2.7,
    radius: float = 1.45,
) -> bytes:
    """Render crisp anti-aliased grayscale text pixels using pure-stdlib vector strokes."""
    pixels = bytearray([255]) * (width * height)
    margin_x = 80
    margin_y = 100
    step_x = int(round(8.2 * scale_x))
    step_y = int(round(16.5 * scale_y))
    r_ceil = int(math.ceil(radius + 1.0))

    def draw_segment(x0: float, y0: float, x1: float, y1: float) -> None:
        dx = x1 - x0
        dy = y1 - y0
        seg_len2 = dx * dx + dy * dy
        min_x = max(0, int(math.floor(min(x0, x1) - r_ceil)))
        max_x = min(width - 1, int(math.ceil(max(x0, x1) + r_ceil)))
        min_y = max(0, int(math.floor(min(y0, y1) - r_ceil)))
        max_y = min(height - 1, int(math.ceil(max(y0, y1) + r_ceil)))
        for py in range(min_y, max_y + 1):
            row_off = py * width
            for px in range(min_x, max_x + 1):
                if seg_len2 < 1e-6:
                    dist = math.hypot(px - x0, py - y0)
                else:
                    t = ((px - x0) * dx + (py - y0) * dy) / seg_len2
                    if t < 0.0:
                        t = 0.0
                    elif t > 1.0:
                        t = 1.0
                    dist = math.hypot(px - (x0 + t * dx), py - (y0 + t * dy))
                if dist <= radius - 0.5:
                    pixels[row_off + px] = 10
                elif dist < radius + 0.5:
                    val = int(round(255.0 - 245.0 * (radius + 0.5 - dist)))
                    if val < pixels[row_off + px]:
                        pixels[row_off + px] = val

    y = margin_y
    for line in lines:
        if y + int(12 * scale_y) >= height - margin_y:
            break
        x = margin_x
        for ch in line:
            if x + step_x >= width - margin_x:
                break
            strokes = _VECTOR_GLYPHS.get(ch, _VECTOR_GLYPHS.get(ch.upper(), []))
            for poly in strokes:
                if len(poly) == 1:
                    px0 = x + poly[0][0] * scale_x
                    py0 = y + poly[0][1] * scale_y
                    draw_segment(px0, py0, px0, py0)
                else:
                    for a, b in zip(poly, poly[1:]):
                        draw_segment(
                            x + a[0] * scale_x,
                            y + a[1] * scale_y,
                            x + b[0] * scale_x,
                            y + b[1] * scale_y,
                        )
            x += step_x
        y += step_y

    return zlib.compress(bytes(pixels), level=9)


def build_scanned_image_pdf(
    pages_lines: Sequence[Sequence[str]],
    *,
    width: int = 1654,
    height: int = 2339,
) -> bytes:
    """Create a pure image-only scanned PDF with ZERO /Type1 fonts or Tj operators."""
    num_pages = len(pages_lines)
    page_refs = " ".join(f"{3 + 3 * i} 0 R" for i in range(num_pages))
    objs: List[bytes] = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        f"<< /Type /Pages /Kids [{page_refs}] /Count {num_pages} >>".encode("ascii"),
    ]
    for i, lines in enumerate(pages_lines):
        img_bytes = _rasterize_vector_page(lines, width=width, height=height)
        content_stream = b"q\n595 0 0 842 0 0 cm\n/Im0 Do\nQ\n"
        content_num = 4 + 3 * i
        image_num = 5 + 3 * i
        page_obj = (
            f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] "
            f"/Resources << /XObject << /Im0 {image_num} 0 R >> >> "
            f"/Contents {content_num} 0 R >>"
        ).encode("ascii")
        content_obj = (
            f"<< /Length {len(content_stream)} >>\nstream\n".encode("ascii")
            + content_stream
            + b"endstream"
        )
        image_obj = (
            f"<< /Type /XObject /Subtype /Image /Width {width} /Height {height} "
            f"/ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode "
            f"/Length {len(img_bytes)} >>\nstream\n".encode("ascii")
            + img_bytes
            + b"\nendstream"
        )
        objs.extend([page_obj, content_obj, image_obj])

    out = bytearray(b"%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
    offsets = [0]
    for num, body in enumerate(objs, start=1):
        offsets.append(len(out))
        out.extend(f"{num} 0 obj\n".encode("ascii"))
        out.extend(body)
        out.extend(b"\nendobj\n")
    xref_pos = len(out)
    out.extend(f"xref\n0 {len(objs) + 1}\n0000000000 65535 f \n".encode("ascii"))
    for off in offsets[1:]:
        out.extend(f"{off:010d} 00000 n \n".encode("ascii"))
    out.extend(
        f"trailer\n<< /Size {len(objs) + 1} /Root 1 0 R >>\nstartxref\n{xref_pos}\n%%EOF\n".encode("ascii")
    )
    return bytes(out)


def _deterministic_zip(parts: Dict[str, str | bytes]) -> bytes:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for name in sorted(parts.keys()):
            info = zipfile.ZipInfo(filename=name, date_time=FIXED_ZIP_DATE)
            info.compress_type = zipfile.ZIP_DEFLATED
            data = parts[name]
            payload = data.encode("utf-8") if isinstance(data, str) else data
            zf.writestr(info, payload)
    return buf.getvalue()


def build_governance_docx() -> bytes:
    content_types = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        '  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>\n'
        '  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>\n'
        "</Types>\n"
    )
    root_rels = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>\n'
        "</Relationships>\n"
    )
    word_rels = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>\n'
        "</Relationships>\n"
    )
    styles_xml = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">\n'
        '  <w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style>\n'
        '  <w:style w:type="paragraph" w:styleId="Heading2"><w:name w:val="heading 2"/><w:pPr><w:outlineLvl w:val="1"/></w:pPr></w:style>\n'
        "</w:styles>\n"
    )
    document_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">\n'
        "  <w:body>\n"
        '    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Enterprise AI Governance Policy</w:t></w:r></w:p>\n'
        "    <w:p><w:r><w:t>Policy ID GOV-2025-04 defines mandatory encryption, audit retention, and review cadences for regulated production clusters.</w:t></w:r></w:p>\n"
        '    <w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Control Ownership Matrix</w:t></w:r></w:p>\n'
        "    <w:tbl>\n"
        "      <w:tr>\n"
        '        <w:tc><w:tcPr><w:gridSpan w:val="2"/></w:tcPr><w:p><w:r><w:t>Control Scope</w:t></w:r></w:p></w:tc>\n'
        "        <w:tc><w:p><w:r><w:t>Owner</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Cadence</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        '        <w:tc><w:tcPr><w:vMerge w:val="restart"/></w:tcPr><w:p><w:r><w:t>Cryptography</w:t></w:r></w:p></w:tc>\n'
        "        <w:tc><w:p><w:r><w:t>KEK Rotation</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>SecOps</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>90 days</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        '        <w:tc><w:tcPr><w:vMerge w:val="continue"/></w:tcPr><w:p/></w:tc>\n'
        "        <w:tc><w:p><w:r><w:t>HSM Key Escrow</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>SecOps</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>180 days</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "      <w:tr>\n"
        "        <w:tc><w:p><w:r><w:t>Audit</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>WORM Log Seal</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>Compliance</w:t></w:r></w:p></w:tc>\n"
        "        <w:tc><w:p><w:r><w:t>7 years</w:t></w:r></w:p></w:tc>\n"
        "      </w:tr>\n"
        "    </w:tbl>\n"
        "    <w:p><w:r><w:t>Exceptions require dual-control approval from the Chief Information Security Officer within 5 business days.</w:t></w:r></w:p>\n"
        "  </w:body>\n"
        "</w:document>\n"
    )
    return _deterministic_zip({
        "[Content_Types].xml": content_types,
        "_rels/.rels": root_rels,
        "word/_rels/document.xml.rels": word_rels,
        "word/styles.xml": styles_xml,
        "word/document.xml": document_xml,
    })


def _xlsx_col_letter(col_idx: int) -> str:
    label = ""
    n = col_idx
    while True:
        label = chr(ord("A") + (n % 26)) + label
        n = n // 26 - 1
        if n < 0:
            break
    return label


def _xlsx_sheet_xml(rows: Sequence[Sequence[object]]) -> str:
    max_cols = max((len(r) for r in rows), default=1)
    dim_ref = f"A1:{_xlsx_col_letter(max_cols - 1)}{max(len(rows), 1)}"
    parts = [
        '<?xml version="1.0" encoding="UTF-8"?>',
        '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">',
        f'<dimension ref="{dim_ref}"/>',
        "<sheetData>",
    ]
    for r_idx, row in enumerate(rows, start=1):
        cells: List[str] = []
        for c_idx, val in enumerate(row):
            ref = f"{_xlsx_col_letter(c_idx)}{r_idx}"
            if isinstance(val, (int, float)) and not isinstance(val, bool):
                cells.append(f'<c r="{ref}"><v>{val}</v></c>')
            else:
                cells.append(f'<c r="{ref}" t="inlineStr"><is><t>{html.escape(str(val))}</t></is></c>')
        parts.append(f'<row r="{r_idx}">{"".join(cells)}</row>')
    parts.append("</sheetData></worksheet>")
    return "".join(parts)


def build_xlsx(sheets: Sequence[Tuple[str, Sequence[Sequence[object]]]]) -> bytes:
    overrides = [
        '  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
    ]
    wb_sheets = []
    wb_rels = []
    parts: Dict[str, str | bytes] = {}
    for idx, (sheet_name, rows) in enumerate(sheets, start=1):
        overrides.append(
            f'  <Override PartName="/xl/worksheets/sheet{idx}.xml" '
            'ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
        )
        wb_sheets.append(f'<sheet name="{html.escape(sheet_name)}" sheetId="{idx}" r:id="rId{idx}"/>')
        wb_rels.append(
            f'<Relationship Id="rId{idx}" '
            'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" '
            f'Target="worksheets/sheet{idx}.xml"/>'
        )
        parts[f"xl/worksheets/sheet{idx}.xml"] = _xlsx_sheet_xml(rows)

    parts["[Content_Types].xml"] = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        + "\n".join(overrides)
        + "\n</Types>\n"
    )
    parts["_rels/.rels"] = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>\n'
        "</Relationships>\n"
    )
    parts["xl/workbook.xml"] = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
        'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
        f"<sheets>{''.join(wb_sheets)}</sheets></workbook>\n"
    )
    parts["xl/_rels/workbook.xml.rels"] = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
        f"{''.join(wb_rels)}</Relationships>\n"
    )
    return _deterministic_zip(parts)


def generate_all(out_dir: Path = CORPUS_DIR) -> Path:
    out_dir.mkdir(parents=True, exist_ok=True)

    # 1. Multi-page born-digital financial PDF with spaced-column tables
    digital_pdf_pages = [
        [
            (54, 740, "AetherCloud Quarterly Financial Summary FY2025 Q3", "F1", 14),
            (54, 712, "Consolidated unaudited statement prepared for audit review FIN-2025-Q3.", "F1", 11),
            (54, 650, "Segment        FY2024Q3    FY2025Q3    YoY", "F2", 10),
            (54, 634, "IaaS           365.0       438.0       +20.0%", "F2", 10),
            (54, 618, "DataAI         410.0       566.0       +38.0%", "F2", 10),
            (54, 602, "SecOps         168.0       212.0       +26.2%", "F2", 10),
            (54, 586, "Total          943.0       1216.0      +29.0%", "F2", 10),
            (54, 520, "Note: Figures are reported in millions of CNY under restated GAAP basis.", "F1", 10),
        ],
        [
            (54, 740, "Page 2 - Debt Covenants and Liquidity Ratios", "F1", 14),
            (54, 712, "All syndicated credit facility covenants remained compliant through Q3 2025.", "F1", 11),
            (54, 650, "Covenant       Threshold   Observed    Status", "F2", 10),
            (54, 634, "DebtRatio      <=70.0%     61.4%       PASS", "F2", 10),
            (54, 618, "InterestCov    >=3.0x      5.42x       PASS", "F2", 10),
            (54, 602, "CashFloor      >=500.0     3140.0      PASS", "F2", 10),
            (54, 536, "Approved by Corporate Treasury Committee on 2025-10-15.", "F1", 10),
        ],
    ]
    (out_dir / "digital_financial_report.pdf").write_bytes(build_digital_pdf(digital_pdf_pages))

    # 2. Image-only scanned invoice PDF (ZERO /Type1 font or Tj operators)
    scanned_invoice_lines = [
        "AetherCloud Technologies Inc. - Scanned Invoice",
        "Invoice ID: INV-2025-8841  Date: 2025-09-30",
        "Customer: Meridian Systems Ltd.",
        "",
        "Item Description | Qty | Unit Price | Subtotal",
        "Vector Search Cluster | 4 | $2,450.00 | $9,800.00",
        "KMS HSM Partition | 2 | $1,200.00 | $2,400.00",
        "Compliance Audit Pack | 1 | $1,850.00 | $1,850.00",
        "",
        "Grand Total Due: $14,050.00 (Net 30 Days)",
    ]
    scanned_pdf = build_scanned_image_pdf([scanned_invoice_lines])
    assert b"/Type1" not in scanned_pdf and b" Tj" not in scanned_pdf, "scanned PDF must have zero text layer"
    (out_dir / "scanned_invoice_ocr.pdf").write_bytes(scanned_pdf)

    # 3. OOXML DOCX with headings, paragraphs, and merged-cell table (gridSpan + vMerge)
    (out_dir / "governance_policy_table.docx").write_bytes(build_governance_docx())

    # 4. OOXML XLSX with 2 sheets (FinancialSummary + SLAMetrics)
    xlsx_bytes = build_xlsx([
        (
            "FinancialSummary",
            [
                ["Region", "Lead", "ARR_USD_M", "Margin_Pct"],
                ["CN-East", "Lin Wei", 28.4, 72.1],
                ["CN-North", "Zhao Ming", 19.6, 69.5],
                ["APAC-SG", "Priya Nair", 14.2, 74.0],
                ["EU-Central", "Lukas Weber", 11.8, 70.8],
            ],
        ),
        (
            "SLAMetrics",
            [
                ["Region", "Uptime_Pct", "P1_Count", "Median_Resp_Min"],
                ["CN-East", 99.996, 0, 6],
                ["CN-North", 99.994, 0, 7],
                ["APAC-SG", 99.998, 0, 5],
                ["EU-Central", 99.968, 1, 11],
            ],
        ),
    ])
    (out_dir / "regional_ledger.xlsx").write_bytes(xlsx_bytes)

    manifest = {
        "name": "b7a-multiformat-real-binary-corpus-v1",
        "description": "Deterministic multi-format real binary corpus (digital PDF, zero-text-layer scanned PDF, OOXML DOCX with merged cells, 2-sheet OOXML XLSX) for local-docreader and live B7a-3 TEDS/OCR benchmarking.",
        "documents": [
            {
                "id": "digital_financial_report",
                "file": "digital_financial_report.pdf",
                "filename": "digital_financial_report.pdf",
                "mime_type": "application/pdf",
                "domain": "finance",
                "category": "digital_pdf_spaced_tables",
                "page_count": 2,
                "expectedText": (
                    "AetherCloud Quarterly Financial Summary FY2025 Q3\n"
                    "Consolidated unaudited statement prepared for audit review FIN-2025-Q3.\n"
                    "Segment | FY2024Q3 | FY2025Q3 | YoY\n"
                    "IaaS | 365.0 | 438.0 | +20.0%\n"
                    "DataAI | 410.0 | 566.0 | +38.0%\n"
                    "SecOps | 168.0 | 212.0 | +26.2%\n"
                    "Total | 943.0 | 1216.0 | +29.0%\n"
                    "Note: Figures are reported in millions of CNY under restated GAAP basis.\n"
                    "Page 2 - Debt Covenants and Liquidity Ratios\n"
                    "All syndicated credit facility covenants remained compliant through Q3 2025.\n"
                    "Covenant | Threshold | Observed | Status\n"
                    "DebtRatio | <=70.0% | 61.4% | PASS\n"
                    "InterestCov | >=3.0x | 5.42x | PASS\n"
                    "CashFloor | >=500.0 | 3140.0 | PASS\n"
                    "Approved by Corporate Treasury Committee on 2025-10-15."
                ),
                "expectedTables": [
                    (
                        "<table><thead><tr><th>Segment</th><th>FY2024Q3</th><th>FY2025Q3</th><th>YoY</th></tr></thead>"
                        "<tbody>"
                        "<tr><td>IaaS</td><td>365.0</td><td>438.0</td><td>+20.0%</td></tr>"
                        "<tr><td>DataAI</td><td>410.0</td><td>566.0</td><td>+38.0%</td></tr>"
                        "<tr><td>SecOps</td><td>168.0</td><td>212.0</td><td>+26.2%</td></tr>"
                        "<tr><td>Total</td><td>943.0</td><td>1216.0</td><td>+29.0%</td></tr>"
                        "</tbody></table>"
                    ),
                    (
                        "<table><thead><tr><th>Covenant</th><th>Threshold</th><th>Observed</th><th>Status</th></tr></thead>"
                        "<tbody>"
                        "<tr><td>DebtRatio</td><td>&lt;=70.0%</td><td>61.4%</td><td>PASS</td></tr>"
                        "<tr><td>InterestCov</td><td>&gt;=3.0x</td><td>5.42x</td><td>PASS</td></tr>"
                        "<tr><td>CashFloor</td><td>&gt;=500.0</td><td>3140.0</td><td>PASS</td></tr>"
                        "</tbody></table>"
                    ),
                ],
            },
            {
                "id": "scanned_invoice_ocr",
                "file": "scanned_invoice_ocr.pdf",
                "filename": "scanned_invoice_ocr.pdf",
                "mime_type": "application/pdf",
                "domain": "finance",
                "category": "scanned_image_only_pdf_ocr",
                "page_count": 1,
                "expectedText": "\n".join(line for line in scanned_invoice_lines if line),
                "expectedTables": [
                    (
                        "<table><thead><tr><th>Item Description</th><th>Qty</th><th>Unit Price</th><th>Subtotal</th></tr></thead>"
                        "<tbody>"
                        "<tr><td>Vector Search Cluster</td><td>4</td><td>$2,450.00</td><td>$9,800.00</td></tr>"
                        "<tr><td>KMS HSM Partition</td><td>2</td><td>$1,200.00</td><td>$2,400.00</td></tr>"
                        "<tr><td>Compliance Audit Pack</td><td>1</td><td>$1,850.00</td><td>$1,850.00</td></tr>"
                        "</tbody></table>"
                    )
                ],
            },
            {
                "id": "governance_policy_table",
                "file": "governance_policy_table.docx",
                "filename": "governance_policy_table.docx",
                "mime_type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
                "domain": "governance",
                "category": "ooxml_docx_merged_table",
                "page_count": 1,
                "expectedText": (
                    "Enterprise AI Governance Policy\n"
                    "Policy ID GOV-2025-04 defines mandatory encryption, audit retention, and review cadences for regulated production clusters.\n"
                    "Control Ownership Matrix\n"
                    "Control Scope | Control Scope_2 | Owner | Cadence\n"
                    "Cryptography | KEK Rotation | SecOps | 90 days\n"
                    "Cryptography | HSM Key Escrow | SecOps | 180 days\n"
                    "Audit | WORM Log Seal | Compliance | 7 years\n"
                    "Exceptions require dual-control approval from the Chief Information Security Officer within 5 business days."
                ),
                "expectedTables": [
                    (
                        "<table><thead><tr><th colspan=\"2\">Control Scope</th><th>Owner</th><th>Cadence</th></tr></thead>"
                        "<tbody>"
                        "<tr><td rowspan=\"2\">Cryptography</td><td>KEK Rotation</td><td>SecOps</td><td>90 days</td></tr>"
                        "<tr><td>HSM Key Escrow</td><td>SecOps</td><td>180 days</td></tr>"
                        "<tr><td>Audit</td><td>WORM Log Seal</td><td>Compliance</td><td>7 years</td></tr>"
                        "</tbody></table>"
                    )
                ],
            },
            {
                "id": "regional_ledger",
                "file": "regional_ledger.xlsx",
                "filename": "regional_ledger.xlsx",
                "mime_type": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
                "domain": "finance",
                "category": "ooxml_xlsx_multisheet",
                "page_count": 2,
                "expectedText": (
                    "Region | Lead | ARR_USD_M | Margin_Pct\n"
                    "CN-East | Lin Wei | 28.4 | 72.1\n"
                    "CN-North | Zhao Ming | 19.6 | 69.5\n"
                    "APAC-SG | Priya Nair | 14.2 | 74.0\n"
                    "EU-Central | Lukas Weber | 11.8 | 70.8\n\n"
                    "Region | Uptime_Pct | P1_Count | Median_Resp_Min\n"
                    "CN-East | 99.996 | 0 | 6\n"
                    "CN-North | 99.994 | 0 | 7\n"
                    "APAC-SG | 99.998 | 0 | 5\n"
                    "EU-Central | 99.968 | 1 | 11"
                ),
                "expectedTables": [
                    (
                        "<table><thead><tr><th>Region</th><th>Lead</th><th>ARR_USD_M</th><th>Margin_Pct</th></tr></thead>"
                        "<tbody>"
                        "<tr><td>CN-East</td><td>Lin Wei</td><td>28.4</td><td>72.1</td></tr>"
                        "<tr><td>CN-North</td><td>Zhao Ming</td><td>19.6</td><td>69.5</td></tr>"
                        "<tr><td>APAC-SG</td><td>Priya Nair</td><td>14.2</td><td>74.0</td></tr>"
                        "<tr><td>EU-Central</td><td>Lukas Weber</td><td>11.8</td><td>70.8</td></tr>"
                        "</tbody></table>"
                    ),
                    (
                        "<table><thead><tr><th>Region</th><th>Uptime_Pct</th><th>P1_Count</th><th>Median_Resp_Min</th></tr></thead>"
                        "<tbody>"
                        "<tr><td>CN-East</td><td>99.996</td><td>0</td><td>6</td></tr>"
                        "<tr><td>CN-North</td><td>99.994</td><td>0</td><td>7</td></tr>"
                        "<tr><td>APAC-SG</td><td>99.998</td><td>0</td><td>5</td></tr>"
                        "<tr><td>EU-Central</td><td>99.968</td><td>1</td><td>11</td></tr>"
                        "</tbody></table>"
                    ),
                ],
            },
        ],
    }
    manifest_path = out_dir / "corpus_manifest.json"
    manifest_path.write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return manifest_path


if __name__ == "__main__":
    path = generate_all()
    print(f"Generated B7a multi-format binary corpus at {path}")
