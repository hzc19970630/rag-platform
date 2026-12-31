#!/usr/bin/env python3
"""B7a-3 Scanned Corpus Benchmark Harness (zero external dependencies).

Evaluates rag-platform document parsing and OCR profiles across scanned, mixed,
tabular, and bilingual CJK/Latin enterprise corpora (finance & healthcare):

  Profiles:
    - local_offline_tesseract
    - local_offline_rapidocr
    - vlm
    - external_mineru
    - external_docling

  Modes:
    - --mode dry-run : deterministic offline simulation on built-in synthetic
                       finance/healthcare fixtures (validates metrics math,
                       JSON schema, and Markdown reporting without API keys).
    - --mode live    : benchmarks one or more live rag-platform API endpoints
                       using either a customer --corpus-manifest JSON or
                       built-in minimal PDF fixtures.
    - --self-test    : executes built-in unittest suite covering metrics,
                       dry-run report validation, and a live mock-HTTP run.
"""

from __future__ import annotations

import argparse
from collections import Counter
from datetime import datetime, timezone
import http.server
import io
import json
import math
import os
from pathlib import Path
import re
import sys
import tempfile
import threading
import time
from typing import Any, Dict, List, Optional, Sequence, Tuple
import unittest
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zlib

SCHEMA_VERSION = "B7aCorpusBenchmarkReportV1"
TERMINAL_STATUSES = frozenset({"EVIDENCE_READY", "FAILED", "CANCELLED"})

PROFILE_SPECS: Dict[str, Dict[str, str]] = {
    "local_offline_tesseract": {
        "display_name": "Air-Gapped Offline CPU OCR (Tesseract 5)",
        "deployment_tier": "offline_cpu",
        "expected_engines": "tesseract",
    },
    "local_offline_rapidocr": {
        "display_name": "Air-Gapped Offline CPU OCR (RapidOCR ONNX)",
        "deployment_tier": "offline_cpu",
        "expected_engines": "rapidocr",
    },
    "vlm": {
        "display_name": "Vision-Language Model OCR (VLM)",
        "deployment_tier": "vlm_api_or_gpu",
        "expected_engines": "vlm",
    },
    "external_mineru": {
        "display_name": "External Heavy Layout Parser (MinerU)",
        "deployment_tier": "external_layout_gpu",
        "expected_engines": "mineru",
    },
    "external_docling": {
        "display_name": "External Heavy Layout Parser (Docling)",
        "deployment_tier": "external_layout_gpu",
        "expected_engines": "docling",
    },
}
ALL_PROFILES: Tuple[str, ...] = tuple(PROFILE_SPECS.keys())

_TOKEN_RE = re.compile(
    r"[\u4e00-\u9fff\u3400-\u4dbf]|"
    r"[A-Za-z0-9]+(?:[.,/_-][A-Za-z0-9]+)*"
)
_PIPE_SEP_RE = re.compile(r"^\s*\|?(?:\s*:?-{1,}:?\s*\|)+\s*(?::?-{1,}:?\s*\|?)?\s*$")
_HTML_ROW_RE = re.compile(r"<tr\b[^>]*>(.*?)</tr>", re.IGNORECASE | re.DOTALL)
_HTML_CELL_RE = re.compile(r"<t[dh]\b[^>]*>(.*?)</t[dh]>", re.IGNORECASE | re.DOTALL)
_HTML_TAG_RE = re.compile(r"<[^>]+>")


def normalize_text(text: str) -> str:
    """Normalize whitespace and line endings while preserving CJK & punctuation."""
    cleaned = (text or "").replace("\r\n", "\n").replace("\r", "\n")
    return re.sub(r"\s+", " ", cleaned).strip()


def _levenshtein_distance(ref: str, hyp: str) -> int:
    """Exact Levenshtein edit distance in O(min(len(ref), len(hyp))) memory."""
    if ref == hyp:
        return 0
    if not ref:
        return len(hyp)
    if not hyp:
        return len(ref)
    if len(ref) < len(hyp):
        ref, hyp = hyp, ref
    prev = list(range(len(hyp) + 1))
    for i, rc in enumerate(ref, start=1):
        curr = [i] + [0] * len(hyp)
        for j, hc in enumerate(hyp, start=1):
            cost = 0 if rc == hc else 1
            curr[j] = min(
                prev[j] + 1,      # deletion
                curr[j - 1] + 1,  # insertion
                prev[j - 1] + cost,  # substitution
            )
        prev = curr
    return prev[-1]


def compute_cer(reference: str, hypothesis: str) -> float:
    """Compute Character Error Rate (CER) over whitespace-normalized text."""
    ref_norm = re.sub(r"\s+", "", reference or "")
    hyp_norm = re.sub(r"\s+", "", hypothesis or "")
    if not ref_norm:
        return 0.0 if not hyp_norm else 1.0
    dist = _levenshtein_distance(ref_norm, hyp_norm)
    return round(dist / float(len(ref_norm)), 4)


def tokenize_cjk_latin(text: str) -> List[str]:
    """Tokenize mixed Chinese/English/numeric text for bilingual F1 scoring."""
    return [tok.lower() for tok in _TOKEN_RE.findall(text or "")]


def compute_multiset_f1(ref_items: Sequence[str], hyp_items: Sequence[str]) -> float:
    """Compute multiset (bag) F1 over normalized tokens or table cells."""
    if not ref_items and not hyp_items:
        return 1.0
    if not ref_items or not hyp_items:
        return 0.0
    ref_counts = Counter(ref_items)
    hyp_counts = Counter(hyp_items)
    overlap = sum((ref_counts & hyp_counts).values())
    if overlap == 0:
        return 0.0
    precision = overlap / float(len(hyp_items))
    recall = overlap / float(len(ref_items))
    return round((2.0 * precision * recall) / (precision + recall), 4)


def compute_cjk_latin_token_f1(reference: str, hypothesis: str) -> float:
    """Compute bilingual CJK/Latin token F1 between reference and extracted text."""
    return compute_multiset_f1(tokenize_cjk_latin(reference), tokenize_cjk_latin(hypothesis))


def _normalize_cell(cell: str) -> str:
    stripped = _HTML_TAG_RE.sub("", cell or "")
    collapsed = re.sub(r"\s+", " ", stripped).strip().lower()
    # Remove spaces immediately between digits/punctuation common in OCR outputs.
    collapsed = re.sub(r"(?<=\d)\s+(?=[.,%])", "", collapsed)
    return collapsed


def extract_table_cells(text: str) -> List[str]:
    """Extract normalized table cells from markdown/pipe tables or HTML tables."""
    cells: List[str] = []
    if not text:
        return cells
    html_matches = _HTML_CELL_RE.findall(text)
    if html_matches:
        for raw_cell in html_matches:
            norm = _normalize_cell(raw_cell)
            if norm:
                cells.append(norm)
        return cells
    for raw_line in text.replace("\r\n", "\n").split("\n"):
        line = raw_line.strip()
        if not line or "|" not in line:
            continue
        if _PIPE_SEP_RE.match(line):
            continue
        parts = line.strip("|").split("|")
        if len(parts) < 2:
            continue
        for part in parts:
            norm = _normalize_cell(part)
            if norm:
                cells.append(norm)
    return cells


def extract_table_rows(text: str) -> List[List[str]]:
    """Extract normalized 2D table rows from Markdown pipe tables and/or HTML tables."""
    rows: List[List[str]] = []
    if not text:
        return rows
    html_rows = _HTML_ROW_RE.findall(text)
    if html_rows:
        for raw_row in html_rows:
            raw_cells = _HTML_CELL_RE.findall(raw_row)
            if not raw_cells:
                continue
            norm_cells = [_normalize_cell(cell) for cell in raw_cells]
            if any(norm_cells):
                rows.append(norm_cells)
    remaining = _HTML_ROW_RE.sub("\n", text) if html_rows else text
    for raw_line in remaining.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        line = raw_line.strip()
        if not line or "|" not in line:
            continue
        if _PIPE_SEP_RE.match(line):
            continue
        stripped = line[1:] if line.startswith("|") else line
        if stripped.endswith("|"):
            stripped = stripped[:-1]
        parts = stripped.split("|")
        if len(parts) < 2:
            continue
        norm_cells = [_normalize_cell(part) for part in parts]
        if any(norm_cells):
            rows.append(norm_cells)
    return rows


def _table_structure_features(rows: Sequence[Sequence[str]]) -> List[str]:
    """Encode positional (row_idx, col_idx, cell) and adjacency tuples for structure F1."""
    features: List[str] = []
    for row_idx, row in enumerate(rows):
        for col_idx, cell in enumerate(row):
            if cell:
                features.append(f"pos:{row_idx}:{col_idx}:{cell}")
        for col_idx in range(len(row) - 1):
            features.append(f"row_adj:{row[col_idx]}->{row[col_idx + 1]}")
        if row_idx + 1 < len(rows):
            next_row = rows[row_idx + 1]
            shared_cols = min(len(row), len(next_row))
            for col_idx in range(shared_cols):
                features.append(f"col_adj:{col_idx}:{row[col_idx]}->{next_row[col_idx]}")
    return features


def compute_table_structure_f1(
    reference_text: str,
    hypothesis_text: str,
    *,
    reference_rows: Optional[Sequence[Sequence[str]]] = None,
    hypothesis_rows: Optional[Sequence[Sequence[str]]] = None,
) -> Optional[float]:
    """Compute structure-aware table F1 combining coordinates and row/column adjacency.

    Unlike bag-of-cells F1, positional `(row_idx, col_idx, cell)` and adjacency
    tuples penalize swapped columns, swapped rows, and merged/split cells even
    when every cell string is preserved.
    """
    if reference_rows is not None:
        ref_rows = [
            [_normalize_cell(c) for c in row]
            for row in reference_rows
            if any(_normalize_cell(c) for c in row)
        ]
    else:
        ref_rows = extract_table_rows(reference_text)
    if not ref_rows:
        return None
    if hypothesis_rows is not None:
        hyp_rows = [
            [_normalize_cell(c) for c in row]
            for row in hypothesis_rows
            if any(_normalize_cell(c) for c in row)
        ]
    else:
        hyp_rows = extract_table_rows(hypothesis_text)
    return compute_multiset_f1(_table_structure_features(ref_rows), _table_structure_features(hyp_rows))


def compute_table_cell_f1(
    reference_cells: Optional[Sequence[str]],
    hypothesis_text: str,
    hypothesis_cells: Optional[Sequence[str]] = None,
) -> Optional[float]:
    """Compute table cell F1 when the document contains ground-truth tables."""
    if not reference_cells:
        return None
    ref_norm = [_normalize_cell(c) for c in reference_cells if _normalize_cell(c)]
    if not ref_norm:
        return None
    if hypothesis_cells is not None:
        hyp_norm = [_normalize_cell(c) for c in hypothesis_cells if _normalize_cell(c)]
    else:
        hyp_norm = extract_table_cells(hypothesis_text)
    return compute_multiset_f1(ref_norm, hyp_norm)


def percentile(values: Sequence[float], pct: float) -> float:
    """Compute linear-interpolated percentile (pct in [0, 100])."""
    if not values:
        return 0.0
    ordered = sorted(float(v) for v in values)
    if len(ordered) == 1:
        return round(ordered[0], 2)
    rank = (max(0.0, min(100.0, float(pct))) / 100.0) * (len(ordered) - 1)
    lo = int(math.floor(rank))
    hi = int(math.ceil(rank))
    if lo == hi:
        return round(ordered[lo], 2)
    weight = rank - lo
    return round(ordered[lo] * (1.0 - weight) + ordered[hi] * weight, 2)


def _builtin_corpus_fixtures() -> List[Dict[str, Any]]:
    """Deterministic enterprise finance & healthcare scanned/mixed/table fixtures."""
    return [
        {
            "id": "fin_scanned_audit_report",
            "filename": "fin_scanned_audit_report.pdf",
            "mime_type": "application/pdf",
            "domain": "finance",
            "category": "scanned_table_cjk_latin",
            "page_count": 3,
            "ground_truth_text": (
                "2026年度合并资产负债表审计报告\n"
                "审计意见：标准无保留意见，报告编号 FIN-2026-0891。\n"
                "| 会计科目 | 2026年期末余额(万元) | 2025年期末余额(万元) | 同比变动 |\n"
                "| --- | --- | --- | --- |\n"
                "| 货币资金 | 128,450.60 | 112,300.00 | +14.38% |\n"
                "| 应收账款 | 45,820.15 | 41,910.40 | +9.33% |\n"
                "| 归母净利润 | 18,960.80 | 16,420.50 | +15.47% |\n"
                "注：本表数据经立信会计师事务所复核确认。"
            ),
            "ground_truth_tables": [
                "会计科目", "2026年期末余额(万元)", "2025年期末余额(万元)", "同比变动",
                "货币资金", "128,450.60", "112,300.00", "+14.38%",
                "应收账款", "45,820.15", "41,910.40", "+9.33%",
                "归母净利润", "18,960.80", "16,420.50", "+15.47%",
            ],
        },
        {
            "id": "fin_mixed_bond_prospectus",
            "filename": "fin_mixed_bond_prospectus.pdf",
            "mime_type": "application/pdf",
            "domain": "finance",
            "category": "mixed_digital_and_scanned_covenants",
            "page_count": 2,
            "ground_truth_text": (
                "绿色金融债券募集说明书摘要\n"
                "发行总额人民币 30.00 亿元，票面利率 2.85%，债券代码 260409.IB。\n"
                "| 财务指标 | 阈值要求 | 2026Q2实际值 | 合规状态 |\n"
                "| --- | --- | --- | --- |\n"
                "| 资产负债率 | <=70.0% | 61.4% | PASS |\n"
                "| EBITDA利息保障倍数 | >=3.0x | 5.42x | PASS |\n"
                "募集资金专项用于清洁能源基础设施项目。"
            ),
            "ground_truth_tables": [
                "财务指标", "阈值要求", "2026Q2实际值", "合规状态",
                "资产负债率", "<=70.0%", "61.4%", "PASS",
                "EBITDA利息保障倍数", ">=3.0x", "5.42x", "PASS",
            ],
        },
        {
            "id": "med_scanned_discharge_summary",
            "filename": "med_scanned_discharge_summary.pdf",
            "mime_type": "application/pdf",
            "domain": "healthcare",
            "category": "scanned_bilingual_clinical_labs",
            "page_count": 2,
            "ground_truth_text": (
                "出院小结（脱敏合成病例）\n"
                "主要诊断：2型糖尿病伴周围神经病变（ICD-10: E11.4），高血压2级。\n"
                "| 检验项目 | 检验结果 | 单位 | 参考区间 |\n"
                "| --- | --- | --- | --- |\n"
                "| HbA1c | 6.8 | % | 4.0-6.0 |\n"
                "| ALT | 28 | U/L | 9-50 |\n"
                "| eGFR | 86.5 | mL/min/1.73m2 | >=60 |\n"
                "出院带药：二甲双胍缓释片 500mg BID，餐后口服。"
            ),
            "ground_truth_tables": [
                "检验项目", "检验结果", "单位", "参考区间",
                "HbA1c", "6.8", "%", "4.0-6.0",
                "ALT", "28", "U/L", "9-50",
                "eGFR", "86.5", "mL/min/1.73m2", ">=60",
            ],
        },
        {
            "id": "med_complex_pathology_table",
            "filename": "med_complex_pathology_table.pdf",
            "mime_type": "application/pdf",
            "domain": "healthcare",
            "category": "scanned_dense_multi_column_table",
            "page_count": 2,
            "ground_truth_text": (
                "免疫组化及分子病理检测报告\n"
                "标本编号 PATH-2026-4412，质控状态 QC-PASS。\n"
                "| 生物标志物 | 检测方法 | 判读结果 | 临床提示 |\n"
                "| --- | --- | --- | --- |\n"
                "| EGFR | NGS | Exon 19 del (+) | 敏感突变 |\n"
                "| PD-L1 | IHC 22C3 | TPS 45% | 中等表达 |\n"
                "| ALK | VENTANA D5F3 | Negative (-) | 未检出融合 |\n"
                "复核医师签章日期：2026-11-18。"
            ),
            "ground_truth_tables": [
                "生物标志物", "检测方法", "判读结果", "临床提示",
                "EGFR", "NGS", "Exon 19 del (+)", "敏感突变",
                "PD-L1", "IHC 22C3", "TPS 45%", "中等表达",
                "ALK", "VENTANA D5F3", "Negative (-)", "未检出融合",
            ],
        },
        {
            "id": "fin_invoice_stamp_skew",
            "filename": "fin_invoice_stamp_skew.pdf",
            "mime_type": "application/pdf",
            "domain": "finance",
            "category": "scanned_stamped_prose_invoice",
            "page_count": 1,
            "ground_truth_text": (
                "增值税专用发票核验联 发票号码 263120000018942105\n"
                "购买方：星河金融科技有限公司 税号 91310000MA1FL9982X\n"
                "货物或应税劳务：企业知识库私有化运维服务 价税合计人民币 248,600.00 元\n"
                "备注：合同编号 HT-2026-0912，红章覆盖区域已核验。"
            ),
            "ground_truth_tables": [],
        },
    ]


def _simulate_dry_run_output(profile: str, doc: Dict[str, Any]) -> Dict[str, Any]:
    """Deterministic synthetic extraction output for offline --mode dry-run validation.

    NOTE: Dry-run outputs are deterministic synthetic perturbations solely for
    verifying CLI plumbing, metric formulas, JSON schema, and report layout.
    They are NOT measured benchmark numbers from real engines.
    """
    gt = doc["ground_truth_text"]
    pages = max(1, int(doc["page_count"]))
    doc_id = doc["id"]

    if profile == "local_offline_tesseract":
        # Simulate classic CPU OCR behavior: solid prose, pipe table structure degrades
        # on dense borders and stamped/skewed regions.
        hyp = gt
        if doc_id == "fin_scanned_audit_report":
            hyp = hyp.replace("128,450.60", "128450.60").replace("| 归母净利润 | 18,960.80 | 16,420.50 | +15.47% |", "归母净利润 18960.80 16420.50 +15.47%")
        elif doc_id == "med_complex_pathology_table":
            hyp = hyp.replace("| ALK | VENTANA D5F3 | Negative (-) | 未检出融合 |", "ALK VENTANA D5F3 Negative 未检出融合").replace("TPS 45%", "TPS 45")
        elif doc_id == "fin_invoice_stamp_skew":
            hyp = hyp.replace("248,600.00", "248,60O.00").replace("红章覆盖区域已核验", "红章覆盖区已核")
        elif doc_id == "med_scanned_discharge_summary":
            hyp = hyp.replace("mL/min/1.73m2", "mL/min/1.73rn2")
        ms_per_page = 620.0 + (pages * 45.0)
        return {
            "status": "EVIDENCE_READY",
            "extracted_text": hyp,
            "elapsed_ms": round(ms_per_page * pages, 2),
            "fallback_triggered": False,
            "fallback_reason": "",
            "engines_observed": ["tesseract"],
            "error": "",
        }

    if profile == "local_offline_rapidocr":
        hyp = gt
        if doc_id == "med_complex_pathology_table":
            hyp = hyp.replace("| PD-L1 | IHC 22C3 | TPS 45% | 中等表达 |", "| PD-L1 | IHC 22C3 | TPS 45% 中等表达 |")
        elif doc_id == "fin_invoice_stamp_skew":
            hyp = hyp.replace("91310000MA1FL9982X", "91310000MA1FL9982K")
        elif doc_id == "fin_scanned_audit_report":
            hyp = hyp.replace("立信会计师事务所", "立信会计师事各所")
        # Simulate isolated RapidOCR fallback to Tesseract on 1 dense page to test fallback_rate math.
        fallback = doc_id == "fin_invoice_stamp_skew"
        ms_per_page = 480.0 + (pages * 35.0)
        return {
            "status": "EVIDENCE_READY",
            "extracted_text": hyp,
            "elapsed_ms": round(ms_per_page * pages, 2),
            "fallback_triggered": fallback,
            "fallback_reason": "rapidocr_timeout_fallback_tesseract" if fallback else "",
            "engines_observed": ["tesseract"] if fallback else ["rapidocr"],
            "error": "",
        }

    if profile == "vlm":
        hyp = gt
        if doc_id == "fin_scanned_audit_report":
            hyp = hyp.replace("FIN-2026-0891", "FIN-2026-089l")
        ms_per_page = 2150.0 + (pages * 180.0)
        return {
            "status": "EVIDENCE_READY",
            "extracted_text": hyp,
            "elapsed_ms": round(ms_per_page * pages, 2),
            "fallback_triggered": False,
            "fallback_reason": "",
            "engines_observed": ["vlm-simulated"],
            "error": "",
        }

    if profile == "external_mineru":
        hyp = gt
        if doc_id == "med_scanned_discharge_summary":
            hyp = hyp.replace("500mg BID", "500mg BlD")
        ms_per_page = 1450.0 + (pages * 120.0)
        return {
            "status": "EVIDENCE_READY",
            "extracted_text": hyp,
            "elapsed_ms": round(ms_per_page * pages, 2),
            "fallback_triggered": False,
            "fallback_reason": "",
            "engines_observed": ["mineru"],
            "error": "",
        }

    if profile == "external_docling":
        hyp = gt
        if doc_id == "fin_invoice_stamp_skew":
            hyp = hyp.replace("263120000018942105", "263120000018942108")
        elif doc_id == "fin_scanned_audit_report":
            hyp = hyp.replace("归母净利润", "归母净利")
        ms_per_page = 1320.0 + (pages * 110.0)
        return {
            "status": "EVIDENCE_READY",
            "extracted_text": hyp,
            "elapsed_ms": round(ms_per_page * pages, 2),
            "fallback_triggered": False,
            "fallback_reason": "",
            "engines_observed": ["docling"],
            "error": "",
        }

    raise ValueError(f"unsupported profile: {profile}")


# Compact 5x7 monochrome bitmap font (row-major 5-bit masks) for zero-dependency
# rasterized scanned-PDF generation when Pillow/TrueType fonts are unavailable.
_BITMAP_FONT_5X7: Dict[str, Tuple[int, ...]] = {
    " ": (0, 0, 0, 0, 0, 0, 0),
    "!": (4, 4, 4, 4, 4, 0, 4),
    '"': (10, 10, 0, 0, 0, 0, 0),
    "#": (10, 31, 10, 10, 31, 10, 0),
    "$": (4, 15, 20, 14, 5, 30, 4),
    "%": (25, 26, 4, 4, 11, 19, 0),
    "&": (12, 18, 20, 8, 21, 18, 13),
    "'": (4, 4, 0, 0, 0, 0, 0),
    "(": (2, 4, 8, 8, 8, 4, 2),
    ")": (8, 4, 2, 2, 2, 4, 8),
    "*": (0, 4, 21, 14, 21, 4, 0),
    "+": (0, 4, 4, 31, 4, 4, 0),
    ",": (0, 0, 0, 0, 4, 4, 8),
    "-": (0, 0, 0, 31, 0, 0, 0),
    ".": (0, 0, 0, 0, 0, 12, 12),
    "/": (1, 2, 2, 4, 8, 8, 16),
    "0": (14, 17, 19, 21, 25, 17, 14),
    "1": (4, 12, 4, 4, 4, 4, 14),
    "2": (14, 17, 1, 6, 8, 16, 31),
    "3": (30, 1, 1, 14, 1, 1, 30),
    "4": (2, 6, 10, 18, 31, 2, 2),
    "5": (31, 16, 30, 1, 1, 17, 14),
    "6": (14, 16, 30, 17, 17, 17, 14),
    "7": (31, 1, 2, 4, 8, 8, 8),
    "8": (14, 17, 17, 14, 17, 17, 14),
    "9": (14, 17, 17, 15, 1, 1, 14),
    ":": (0, 12, 12, 0, 12, 12, 0),
    ";": (0, 4, 4, 0, 4, 4, 8),
    "<": (2, 4, 8, 16, 8, 4, 2),
    "=": (0, 0, 31, 0, 31, 0, 0),
    ">": (8, 4, 2, 1, 2, 4, 8),
    "?": (14, 17, 1, 2, 4, 0, 4),
    "@": (14, 17, 23, 21, 23, 16, 14),
    "A": (14, 17, 17, 31, 17, 17, 17),
    "B": (30, 17, 17, 30, 17, 17, 30),
    "C": (14, 17, 16, 16, 16, 17, 14),
    "D": (28, 18, 17, 17, 17, 18, 28),
    "E": (31, 16, 16, 30, 16, 16, 31),
    "F": (31, 16, 16, 30, 16, 16, 16),
    "G": (14, 17, 16, 23, 17, 17, 14),
    "H": (17, 17, 17, 31, 17, 17, 17),
    "I": (14, 4, 4, 4, 4, 4, 14),
    "J": (7, 2, 2, 2, 18, 18, 12),
    "K": (17, 18, 20, 24, 20, 18, 17),
    "L": (16, 16, 16, 16, 16, 16, 31),
    "M": (17, 27, 21, 21, 17, 17, 17),
    "N": (17, 25, 21, 19, 17, 17, 17),
    "O": (14, 17, 17, 17, 17, 17, 14),
    "P": (30, 17, 17, 30, 16, 16, 16),
    "Q": (14, 17, 17, 17, 21, 18, 13),
    "R": (30, 17, 17, 30, 20, 18, 17),
    "S": (15, 16, 16, 14, 1, 1, 30),
    "T": (31, 4, 4, 4, 4, 4, 4),
    "U": (17, 17, 17, 17, 17, 17, 14),
    "V": (17, 17, 17, 17, 17, 10, 4),
    "W": (17, 17, 17, 21, 21, 27, 17),
    "X": (17, 17, 10, 4, 10, 17, 17),
    "Y": (17, 17, 10, 4, 4, 4, 4),
    "Z": (31, 1, 2, 4, 8, 16, 31),
    "[": (14, 8, 8, 8, 8, 8, 14),
    "\\": (16, 8, 8, 4, 2, 2, 1),
    "]": (14, 2, 2, 2, 2, 2, 14),
    "_": (0, 0, 0, 0, 0, 0, 31),
    "|": (4, 4, 4, 4, 4, 4, 4),
}

_FONT_CANDIDATES: Tuple[str, ...] = (
    # CJK-capable fonts first (Linux, macOS, Windows)
    "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    "/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttc",
    "/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
    "/usr/share/fonts/truetype/wqy/wqy-microhei.ttc",
    "/System/Library/Fonts/PingFang.ttc",
    "/System/Library/Fonts/STHeiti Light.ttc",
    "C:/Windows/Fonts/msyh.ttc",
    "C:/Windows/Fonts/simhei.ttf",
    "C:/Windows/Fonts/simsun.ttc",
    # Latin fallback scalable fonts
    "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
    "/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
    "C:/Windows/Fonts/arial.ttf",
)


def _render_page_jpeg_pillow(
    lines: Sequence[str],
    width: int = 1240,
    height: int = 1754,
) -> Optional[Tuple[bytes, int, int]]:
    """Render a page as a rasterized RGB JPEG via Pillow when available."""
    try:
        from PIL import Image, ImageDraw, ImageFont  # type: ignore[import-not-found]
    except Exception:  # noqa: BLE001
        return None

    font = None
    for font_path in _FONT_CANDIDATES:
        if os.path.isfile(font_path):
            try:
                font = ImageFont.truetype(font_path, 28)
                break
            except Exception:  # noqa: BLE001
                continue
    if font is None:
        return None

    image = Image.new("RGB", (width, height), color=(255, 255, 255))
    draw = ImageDraw.Draw(image)
    y = 72
    line_step = 44
    for raw_line in lines:
        if y + line_step > height - 60:
            break
        draw.text((64, y), raw_line, fill=(16, 16, 16), font=font)
        y += line_step

    buf = io.BytesIO()
    image.save(buf, format="JPEG", quality=85)
    return buf.getvalue(), width, height


def _glyph_rows(ch: str) -> Tuple[int, ...]:
    if ch in _BITMAP_FONT_5X7:
        return _BITMAP_FONT_5X7[ch]
    upper = ch.upper()
    if upper in _BITMAP_FONT_5X7:
        return _BITMAP_FONT_5X7[upper]
    # Deterministic non-blank 5x7 glyph block for non-ASCII characters when no
    # TrueType CJK font is available so pages stay visually rasterized.
    cp = ord(ch)
    return (
        0b11111,
        0b10001 | (((cp >> 0) & 0b111) << 1),
        0b10001 | (((cp >> 3) & 0b111) << 1),
        0b10101 | (((cp >> 6) & 0b111) << 1),
        0b10001 | (((cp >> 9) & 0b111) << 1),
        0b10001 | (((cp >> 12) & 0b111) << 1),
        0b11111,
    )


def _render_page_gray_bitmap(
    lines: Sequence[str],
    width: int = 680,
    height: int = 960,
    scale: int = 2,
) -> Tuple[bytes, int, int]:
    """Pure-Python stdlib grayscale rasterizer producing zlib-compressed pixels."""
    pixels = bytearray([255]) * (width * height)
    margin_x = 32
    margin_y = 40
    glyph_w = 5 * scale
    glyph_h = 7 * scale
    step_x = glyph_w + (2 * scale)
    step_y = glyph_h + (5 * scale)
    max_cols = max(1, (width - (2 * margin_x)) // step_x)

    y = margin_y
    for raw_line in lines:
        wrapped = [raw_line[i : i + max_cols] for i in range(0, max(1, len(raw_line)), max_cols)]
        for seg in wrapped:
            if y + glyph_h >= height - margin_y:
                break
            x = margin_x
            for ch in seg:
                rows = _glyph_rows(ch)
                for ry, mask in enumerate(rows):
                    if mask == 0:
                        continue
                    py_base = y + (ry * scale)
                    for rx in range(5):
                        if mask & (1 << (4 - rx)):
                            px_base = x + (rx * scale)
                            for dy in range(scale):
                                row_off = (py_base + dy) * width + px_base
                                for dx in range(scale):
                                    pixels[row_off + dx] = 0
                x += step_x
            y += step_y
        if y + glyph_h >= height - margin_y:
            break

    return zlib.compress(bytes(pixels), level=6), width, height


def _build_minimal_pdf_bytes(
    text_lines: Sequence[str],
    page_count: int = 1,
    *,
    force_bitmap: bool = False,
) -> bytes:
    """Create a valid multi-page scanned (image-only) PDF with zero text layer.

    Each page embeds a full-page rasterized Image XObject (JPEG /DCTDecode via
    Pillow when a system TrueType font is available, or a pure-Python zlib
    /FlateDecode grayscale bitmap fallback) with NO PDF text operators so
    `--mode live` genuinely exercises the scanned-page OCR pipeline.
    """
    pages = max(1, int(page_count))
    per_page = max(1, math.ceil(max(1, len(text_lines)) / float(pages)))
    objs: List[bytes] = []
    # Object 1 = Catalog, Object 2 = Pages.
    # For each page i (0..pages-1):
    #   Page obj    = 3 + 3*i
    #   Content obj = 4 + 3*i
    #   Image obj   = 5 + 3*i
    page_refs = " ".join(f"{3 + 3 * i} 0 R" for i in range(pages))
    objs.append(b"<< /Type /Catalog /Pages 2 0 R >>")
    objs.append(f"<< /Type /Pages /Kids [{page_refs}] /Count {pages} >>".encode("ascii"))

    for i in range(pages):
        chunk = list(text_lines[i * per_page : (i + 1) * per_page])
        rendered_jpeg = None if force_bitmap else _render_page_jpeg_pillow(chunk)
        if rendered_jpeg is not None:
            img_bytes, img_w, img_h = rendered_jpeg
            color_space = "/DeviceRGB"
            img_filter = "/DCTDecode"
        else:
            img_bytes, img_w, img_h = _render_page_gray_bitmap(chunk)
            color_space = "/DeviceGray"
            img_filter = "/FlateDecode"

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
            f"<< /Type /XObject /Subtype /Image /Width {img_w} /Height {img_h} "
            f"/ColorSpace {color_space} /BitsPerComponent 8 /Filter {img_filter} "
            f"/Length {len(img_bytes)} >>\nstream\n".encode("ascii")
            + img_bytes
            + b"\nendstream"
        )
        objs.append(page_obj)
        objs.append(content_obj)
        objs.append(image_obj)

    out = bytearray(b"%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
    offsets = [0]
    for idx, body in enumerate(objs, start=1):
        offsets.append(len(out))
        out.extend(f"{idx} 0 obj\n".encode("ascii"))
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


def load_corpus_manifest(manifest_path: Optional[str]) -> Tuple[str, List[Dict[str, Any]]]:
    """Load and validate a JSON corpus manifest, or return the built-in fixtures."""
    if not manifest_path:
        return "b7a3-builtin-finance-healthcare-synthetic-v1", _builtin_corpus_fixtures()
    path = Path(manifest_path)
    with path.open("r", encoding="utf-8") as fh:
        raw = json.load(fh)
    if not isinstance(raw, dict) or not isinstance(raw.get("documents"), list) or not raw["documents"]:
        raise ValueError("corpus manifest must be a JSON object with a non-empty 'documents' list")
    base_dir = path.parent
    docs: List[Dict[str, Any]] = []
    seen_ids = set()
    for idx, entry in enumerate(raw["documents"]):
        if not isinstance(entry, dict):
            raise ValueError(f"documents[{idx}] must be an object")
        doc_id = str(entry.get("id") or f"doc-{idx + 1}").strip()
        if not doc_id or doc_id in seen_ids:
            raise ValueError(f"duplicate or empty document id: {doc_id!r}")
        seen_ids.add(doc_id)
        file_rel = str(entry.get("file") or "").strip()
        filename = str(entry.get("filename") or (Path(file_rel).name if file_rel else f"{doc_id}.pdf")).strip()
        resolved_file = str((base_dir / file_rel).resolve()) if file_rel else ""
        gt_text = str(entry.get("ground_truth_text") or "")
        gt_text_file = str(entry.get("ground_truth_text_file") or "").strip()
        if not gt_text and gt_text_file:
            gt_text = (base_dir / gt_text_file).read_text(encoding="utf-8")
        if not gt_text.strip():
            raise ValueError(f"document {doc_id!r} requires non-empty ground_truth_text or ground_truth_text_file")
        gt_tables = entry.get("ground_truth_tables") or []
        if not isinstance(gt_tables, list):
            raise ValueError(f"document {doc_id!r} ground_truth_tables must be a list of strings")
        page_count = int(entry.get("page_count") or 1)
        if page_count < 1:
            raise ValueError(f"document {doc_id!r} page_count must be >= 1")
        docs.append({
            "id": doc_id,
            "filename": filename,
            "file_path": resolved_file,
            "mime_type": str(entry.get("mime_type") or "application/pdf"),
            "domain": str(entry.get("domain") or "general"),
            "category": str(entry.get("category") or "scanned"),
            "page_count": page_count,
            "ground_truth_text": gt_text,
            "ground_truth_tables": [str(c) for c in gt_tables],
        })
    corpus_name = str(raw.get("name") or path.stem)
    return corpus_name, docs


class _LiveClient:
    """Minimal stdlib HTTP client for rag-platform /api/v1 ingestion & chunk endpoints."""

    def __init__(
        self,
        base_url: str,
        auth_mode: str = "dev",
        dev_user: str = "dev-user",
        dev_tenant: str = "dev-tenant",
        api_key: str = "",
        bearer_token: str = "",
        timeout: float = 180.0,
    ):
        self.base_url = base_url.rstrip("/")
        self.timeout = float(timeout)
        self.headers: Dict[str, str] = {}
        mode = (auth_mode or "dev").strip().lower()
        if mode == "dev":
            self.headers["X-Dev-User-ID"] = dev_user
            self.headers["X-Dev-Tenant-ID"] = dev_tenant
        elif mode == "api-key":
            if not api_key:
                raise ValueError("--api-key (or RAG_API_KEY) is required when --auth=api-key")
            self.headers["Authorization"] = f"Bearer {api_key}"
        elif mode == "bearer":
            if not bearer_token:
                raise ValueError("--token (or RAG_BEARER_TOKEN) is required when --auth=bearer")
            self.headers["Authorization"] = f"Bearer {bearer_token}"
        else:
            raise ValueError(f"unsupported auth mode: {auth_mode!r}")

    def request(
        self,
        method: str,
        path: str,
        body: Optional[bytes] = None,
        extra_headers: Optional[Dict[str, str]] = None,
        expected: Optional[Sequence[int]] = None,
    ) -> Tuple[int, bytes]:
        hdrs = dict(self.headers)
        if extra_headers:
            hdrs.update(extra_headers)
        req = urllib.request.Request(self.base_url + path, data=body, headers=hdrs, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                status, raw = resp.status, resp.read()
        except urllib.error.HTTPError as err:
            status, raw = err.code, err.read()
        if expected is not None and status not in expected:
            raise RuntimeError(f"{method} {path} returned HTTP {status}: {raw[:300]!r}")
        return status, raw

    def json_request(
        self,
        method: str,
        path: str,
        payload: Optional[Dict[str, Any]] = None,
        expected: Sequence[int] = (200,),
    ) -> Dict[str, Any]:
        body = json.dumps(payload).encode("utf-8") if payload is not None else None
        extra = {"Content-Type": "application/json"} if body is not None else None
        _, raw = self.request(method, path, body=body, extra_headers=extra, expected=expected)
        return json.loads(raw.decode("utf-8")) if raw else {}

    def upload_document(self, kb_id: str, filename: str, mime_type: str, content: bytes) -> str:
        boundary = "----b7a3bench" + uuid.uuid4().hex
        body = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="file"; filename="{filename}"\r\n'
            f"Content-Type: {mime_type}\r\n\r\n"
        ).encode("utf-8") + content + f"\r\n--{boundary}--\r\n".encode("utf-8")
        _, raw = self.request(
            "POST",
            f"/knowledge-bases/{kb_id}/documents",
            body=body,
            extra_headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            expected=(200, 201, 202),
        )
        data = json.loads(raw.decode("utf-8"))
        doc = data.get("document") or data
        return str(doc["id"])

    def wait_terminal(self, doc_id: str, timeout_sec: float, poll_interval: float = 1.0) -> Dict[str, Any]:
        deadline = time.monotonic() + float(timeout_sec)
        while time.monotonic() < deadline:
            payload = self.json_request("GET", f"/documents/{doc_id}/status", expected=(200,))
            version = payload.get("version") or payload
            status = str(version.get("status") or "")
            if status in TERMINAL_STATUSES:
                return version
            time.sleep(min(poll_interval, max(0.05, deadline - time.monotonic())))
        return {"status": "TIMEOUT", "errorCode": "timeout", "errorMessage": "benchmark wait timed out"}

    def fetch_chunks_text(self, doc_id: str) -> str:
        texts: List[str] = []
        cursor = 0
        limit = 200
        while True:
            query = urllib.parse.urlencode({"limit": limit, "cursor": cursor})
            payload = self.json_request("GET", f"/documents/{doc_id}/chunks?{query}", expected=(200,))
            items = payload.get("items") or payload.get("chunks") or []
            if not items:
                break
            for item in items:
                content = item.get("content") or item.get("text") or ""
                if content:
                    texts.append(str(content))
            if not payload.get("hasMore"):
                break
            next_cursor = int(payload.get("nextCursor") or 0)
            if next_cursor <= cursor:
                break
            cursor = next_cursor
        return "\n".join(texts)

    def fetch_document_content(self, doc_id: str) -> Dict[str, Any]:
        status, raw = self.request("GET", f"/documents/{doc_id}/content")
        if status != 200 or not raw:
            return {}
        try:
            payload = json.loads(raw.decode("utf-8"))
            return payload if isinstance(payload, dict) else {}
        except ValueError:
            return {}

    def fetch_index_estimate(self, doc_id: str) -> Dict[str, Any]:
        status, raw = self.request("GET", f"/documents/{doc_id}/index-estimate")
        if status != 200 or not raw:
            return {}
        try:
            return json.loads(raw.decode("utf-8"))
        except ValueError:
            return {}


def _extract_text_from_content(preview: Dict[str, Any]) -> str:
    """Extract non-overlapping document text from GET /documents/{id}/content preview blocks."""
    if not isinstance(preview, dict):
        return ""
    blocks = preview.get("blocks")
    if not isinstance(blocks, list):
        return ""
    parts: List[str] = []
    for block in blocks:
        if not isinstance(block, dict):
            continue
        text = block.get("text")
        if isinstance(text, str) and text.strip():
            parts.append(text)
    return "\n".join(parts)


def _detect_live_fallback(
    profile: str,
    version_meta: Dict[str, Any],
    estimate: Dict[str, Any],
    preview: Optional[Dict[str, Any]] = None,
) -> Tuple[bool, str, List[str]]:
    preview_meta = preview or {}
    coverage = estimate.get("pageCoverage") or []
    engines: List[str] = []
    for entry in coverage:
        model = str(entry.get("model") or entry.get("engine") or "").strip()
        if model and model not in engines:
            engines.append(model)
    parser_ver = str(
        preview_meta.get("parserVersion")
        or version_meta.get("parserVersion")
        or estimate.get("parserVersion")
        or ""
    ).lower()
    lower_engines = [e.lower() for e in engines]

    if any("fallback" in e for e in lower_engines) or "fallback" in parser_ver:
        return True, "explicit_fallback_signal", engines
    if profile == "local_offline_rapidocr":
        if any("tesseract" in e for e in lower_engines) and not any("rapidocr" in e for e in lower_engines):
            return True, "rapidocr_fallback_to_tesseract", engines
    elif profile == "vlm":
        if lower_engines and all(("tesseract" in e or "rapidocr" in e) for e in lower_engines):
            return True, "vlm_fallback_to_offline_cpu", engines
    elif profile == "external_mineru":
        if parser_ver and "docreader" in parser_ver and "mineru" not in parser_ver and not any("mineru" in e for e in lower_engines):
            return True, "mineru_fallback_to_local_docreader", engines
    elif profile == "external_docling":
        if parser_ver and "docreader" in parser_ver and "docling" not in parser_ver and not any("docling" in e for e in lower_engines):
            return True, "docling_fallback_to_local_docreader", engines
    return False, "", engines


def _score_document_result(doc: Dict[str, Any], observed: Dict[str, Any]) -> Dict[str, Any]:
    page_count = max(1, int(doc["page_count"]))
    status = str(observed.get("status") or "FAILED")
    elapsed_ms = float(observed.get("elapsed_ms") or 0.0)
    ms_per_page = round(elapsed_ms / float(page_count), 2)
    extracted = str(observed.get("extracted_text") or "")
    succeeded = status == "EVIDENCE_READY" and (bool(extracted.strip()) or not doc["ground_truth_text"].strip())
    if succeeded:
        cer = compute_cer(doc["ground_truth_text"], extracted)
        token_f1 = compute_cjk_latin_token_f1(doc["ground_truth_text"], extracted)
        table_f1 = compute_table_cell_f1(doc.get("ground_truth_tables") or [], extracted)
        table_structure_f1 = compute_table_structure_f1(doc["ground_truth_text"], extracted)
    else:
        cer = 1.0
        token_f1 = 0.0
        table_f1 = 0.0 if (doc.get("ground_truth_tables") or []) else None
        table_structure_f1 = 0.0 if extract_table_rows(doc["ground_truth_text"]) else None
    return {
        "id": doc["id"],
        "filename": doc["filename"],
        "domain": doc["domain"],
        "category": doc["category"],
        "page_count": page_count,
        "status": status,
        "succeeded": succeeded,
        "elapsed_ms": round(elapsed_ms, 2),
        "ms_per_page": ms_per_page,
        "cer": cer,
        "cjk_latin_token_f1": token_f1,
        "table_cell_f1": table_f1,
        "table_structure_f1": table_structure_f1,
        "fallback_triggered": bool(observed.get("fallback_triggered", False)),
        "fallback_reason": str(observed.get("fallback_reason") or ""),
        "engines_observed": list(observed.get("engines_observed") or []),
        "error": str(observed.get("error") or ""),
    }


def aggregate_profile_results(
    profile: str,
    endpoint: str,
    doc_results: Sequence[Dict[str, Any]],
) -> Dict[str, Any]:
    spec = PROFILE_SPECS[profile]
    total_docs = len(doc_results)
    succeeded_docs = sum(1 for item in doc_results if item["succeeded"])
    failed_docs = total_docs - succeeded_docs
    total_pages = sum(int(item["page_count"]) for item in doc_results)
    fallbacks = sum(1 for item in doc_results if item["fallback_triggered"])

    cers = [float(item["cer"]) for item in doc_results]
    token_f1s = [float(item["cjk_latin_token_f1"]) for item in doc_results]
    table_f1s = [float(item["table_cell_f1"]) for item in doc_results if item["table_cell_f1"] is not None]
    table_struct_f1s = [
        float(item["table_structure_f1"])
        for item in doc_results
        if item.get("table_structure_f1") is not None
    ]
    per_page_latencies: List[float] = []
    for item in doc_results:
        per_page_latencies.extend([float(item["ms_per_page"])] * max(1, int(item["page_count"])))

    summary = {
        "documents_total": total_docs,
        "documents_succeeded": succeeded_docs,
        "documents_failed": failed_docs,
        "total_pages": total_pages,
        "mean_cer": round(sum(cers) / float(len(cers)), 4) if cers else 0.0,
        "mean_cjk_latin_token_f1": round(sum(token_f1s) / float(len(token_f1s)), 4) if token_f1s else 0.0,
        "mean_table_cell_f1": round(sum(table_f1s) / float(len(table_f1s)), 4) if table_f1s else None,
        "mean_table_structure_f1": round(sum(table_struct_f1s) / float(len(table_struct_f1s)), 4) if table_struct_f1s else None,
        "latency_mean_ms_per_page": round(sum(per_page_latencies) / float(len(per_page_latencies)), 2) if per_page_latencies else 0.0,
        "latency_p50_ms_per_page": percentile(per_page_latencies, 50.0),
        "latency_p95_ms_per_page": percentile(per_page_latencies, 95.0),
        "failure_rate": round(failed_docs / float(total_docs), 4) if total_docs else 0.0,
        "fallback_rate": round(fallbacks / float(total_docs), 4) if total_docs else 0.0,
    }
    return {
        "profile": profile,
        "display_name": spec["display_name"],
        "deployment_tier": spec["deployment_tier"],
        "endpoint": endpoint,
        "summary": summary,
        "documents": list(doc_results),
    }


def run_dry_run(
    profiles: Sequence[str],
    corpus_name: str,
    documents: Sequence[Dict[str, Any]],
) -> Dict[str, Any]:
    profile_reports: Dict[str, Any] = {}
    for profile in profiles:
        scored = [
            _score_document_result(doc, _simulate_dry_run_output(profile, doc))
            for doc in documents
        ]
        profile_reports[profile] = aggregate_profile_results(
            profile, f"dry-run://{profile}", scored,
        )
    return _assemble_report("dry-run", corpus_name, documents, profile_reports)


def run_live(
    profile_endpoints: Dict[str, str],
    corpus_name: str,
    documents: Sequence[Dict[str, Any]],
    *,
    auth_mode: str = "dev",
    dev_user: str = "dev-user",
    dev_tenant: str = "dev-tenant",
    api_key: str = "",
    bearer_token: str = "",
    doc_timeout: float = 300.0,
    keep_kb: bool = False,
    poll_interval: float = 1.0,
) -> Dict[str, Any]:
    profile_reports: Dict[str, Any] = {}
    for profile, endpoint in profile_endpoints.items():
        client = _LiveClient(
            endpoint,
            auth_mode=auth_mode,
            dev_user=dev_user,
            dev_tenant=dev_tenant,
            api_key=api_key,
            bearer_token=bearer_token,
            timeout=max(30.0, min(doc_timeout, 180.0)),
        )
        kb = client.json_request(
            "POST",
            "/knowledge-bases",
            {"name": f"b7a3-{profile}-{int(time.time())}"},
            expected=(200, 201),
        )
        kb_id = str(kb["id"])
        doc_results: List[Dict[str, Any]] = []
        try:
            for doc in documents:
                file_path = doc.get("file_path") or ""
                if file_path:
                    payload = Path(file_path).read_bytes()
                else:
                    payload = _build_minimal_pdf_bytes(
                        doc["ground_truth_text"].splitlines(),
                        page_count=doc["page_count"],
                    )
                started = time.monotonic()
                try:
                    doc_id = client.upload_document(kb_id, doc["filename"], doc["mime_type"], payload)
                    version = client.wait_terminal(doc_id, timeout_sec=doc_timeout, poll_interval=poll_interval)
                    elapsed_ms = (time.monotonic() - started) * 1000.0
                    status = str(version.get("status") or "FAILED")
                    preview = client.fetch_document_content(doc_id) if status == "EVIDENCE_READY" else {}
                    estimate = client.fetch_index_estimate(doc_id) if status == "EVIDENCE_READY" else {}
                    extracted_text = _extract_text_from_content(preview) if status == "EVIDENCE_READY" else ""
                    if status == "EVIDENCE_READY" and not extracted_text.strip():
                        extracted_text = client.fetch_chunks_text(doc_id)
                    fallback, fallback_reason, engines = _detect_live_fallback(profile, version, estimate, preview)
                    err_msg = ""
                    if status != "EVIDENCE_READY":
                        err_msg = f"{version.get('errorCode', '')}: {version.get('errorMessage', '')}".strip(": ")
                    observed = {
                        "status": status,
                        "extracted_text": extracted_text,
                        "elapsed_ms": elapsed_ms,
                        "fallback_triggered": fallback,
                        "fallback_reason": fallback_reason,
                        "engines_observed": engines,
                        "error": err_msg,
                    }
                except Exception as exc:  # noqa: BLE001
                    observed = {
                        "status": "FAILED",
                        "extracted_text": "",
                        "elapsed_ms": (time.monotonic() - started) * 1000.0,
                        "fallback_triggered": False,
                        "fallback_reason": "",
                        "engines_observed": [],
                        "error": str(exc)[:300],
                    }
                doc_results.append(_score_document_result(doc, observed))
        finally:
            if not keep_kb:
                try:
                    client.request("DELETE", f"/knowledge-bases/{kb_id}", expected=(200, 202, 204))
                except Exception:  # noqa: BLE001
                    pass
        profile_reports[profile] = aggregate_profile_results(profile, endpoint, doc_results)
    return _assemble_report("live", corpus_name, documents, profile_reports)


def _assemble_report(
    mode: str,
    corpus_name: str,
    documents: Sequence[Dict[str, Any]],
    profile_reports: Dict[str, Any],
) -> Dict[str, Any]:
    is_dry = mode == "dry-run"
    disclaimer = (
        "DRY-RUN SYNTHETIC SIMULATION: Metrics were computed from deterministic offline "
        "fixture perturbations to validate the B7a-3 benchmark harness, metrics formulas, "
        "JSON schema, and Markdown report format. Run --mode live against real scanned "
        "corpora before making procurement or production routing decisions."
        if is_dry
        else "LIVE CORPUS MEASUREMENT: Metrics reflect the configured rag-platform endpoints "
        "and corpus manifest captured at run time."
    )
    report = {
        "schema_version": SCHEMA_VERSION,
        "mode": mode,
        "is_synthetic_dry_run": is_dry,
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "disclaimer": disclaimer,
        "corpus": {
            "name": corpus_name,
            "document_count": len(documents),
            "total_pages": sum(int(d["page_count"]) for d in documents),
            "table_document_count": sum(1 for d in documents if d.get("ground_truth_tables")),
            "domains": sorted({str(d["domain"]) for d in documents}),
        },
        "profiles": profile_reports,
    }
    validate_report(report)
    return report


def validate_report(report: Dict[str, Any]) -> None:
    """Validate B7aCorpusBenchmarkReportV1 structure and numeric invariants."""
    if report.get("schema_version") != SCHEMA_VERSION:
        raise ValueError(f"invalid schema_version: {report.get('schema_version')!r}")
    if report.get("mode") not in ("dry-run", "live"):
        raise ValueError(f"invalid mode: {report.get('mode')!r}")
    profiles = report.get("profiles")
    if not isinstance(profiles, dict) or not profiles:
        raise ValueError("report.profiles must be a non-empty object")
    required_summary_keys = (
        "documents_total",
        "documents_succeeded",
        "documents_failed",
        "total_pages",
        "mean_cer",
        "mean_cjk_latin_token_f1",
        "mean_table_cell_f1",
        "mean_table_structure_f1",
        "latency_mean_ms_per_page",
        "latency_p50_ms_per_page",
        "latency_p95_ms_per_page",
        "failure_rate",
        "fallback_rate",
    )
    for name, entry in profiles.items():
        if name not in PROFILE_SPECS:
            raise ValueError(f"unknown profile in report: {name!r}")
        summary = entry.get("summary")
        if not isinstance(summary, dict):
            raise ValueError(f"profile {name!r} missing summary")
        for key in required_summary_keys:
            if key not in summary:
                raise ValueError(f"profile {name!r} summary missing {key!r}")
        if not (0.0 <= summary["mean_cjk_latin_token_f1"] <= 1.0):
            raise ValueError(f"invalid token F1 for {name}")
        if summary["mean_table_cell_f1"] is not None and not (0.0 <= summary["mean_table_cell_f1"] <= 1.0):
            raise ValueError(f"invalid table cell F1 for {name}")
        if summary["mean_table_structure_f1"] is not None and not (0.0 <= summary["mean_table_structure_f1"] <= 1.0):
            raise ValueError(f"invalid table structure F1 for {name}")
        if not (0.0 <= summary["failure_rate"] <= 1.0):
            raise ValueError(f"invalid failure_rate for {name}")
        if not (0.0 <= summary["fallback_rate"] <= 1.0):
            raise ValueError(f"invalid fallback_rate for {name}")
        if summary["latency_p50_ms_per_page"] > summary["latency_p95_ms_per_page"] + 1e-6:
            raise ValueError(f"p50 > p95 for {name}")


def render_markdown_report(report: Dict[str, Any]) -> str:
    """Render a concise Markdown comparison report from a validated JSON report."""
    corpus = report["corpus"]
    lines = [
        "# B7a-3 Scanned Corpus Benchmark Report",
        "",
        f"- **Schema**: `{report['schema_version']}`",
        f"- **Mode**: `{report['mode']}` (`synthetic_dry_run={str(report['is_synthetic_dry_run']).lower()}`)",
        f"- **Generated (UTC)**: `{report['generated_at']}`",
        f"- **Corpus**: `{corpus['name']}` ({corpus['document_count']} docs, {corpus['total_pages']} pages, "
        f"{corpus['table_document_count']} table docs, domains: {', '.join(corpus['domains'])})",
        "",
        f"> {report['disclaimer']}",
        "",
        "## Profile Comparison",
        "",
        "| Profile | Tier | CER (lower better) | CJK/Latin Token F1 | Table Cell F1 | Table Structure F1 | p50 ms/page | p95 ms/page | Failure Rate | Fallback Rate |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    for profile_name, entry in report["profiles"].items():
        s = entry["summary"]
        table_f1_str = f"{s['mean_table_cell_f1']:.4f}" if s["mean_table_cell_f1"] is not None else "n/a"
        table_struct_f1_str = (
            f"{s['mean_table_structure_f1']:.4f}" if s["mean_table_structure_f1"] is not None else "n/a"
        )
        lines.append(
            f"| `{profile_name}` | `{entry['deployment_tier']}` | "
            f"{s['mean_cer']:.4f} | {s['mean_cjk_latin_token_f1']:.4f} | {table_f1_str} | {table_struct_f1_str} | "
            f"{s['latency_p50_ms_per_page']:.1f} | {s['latency_p95_ms_per_page']:.1f} | "
            f"{s['failure_rate'] * 100:.1f}% | {s['fallback_rate'] * 100:.1f}% |"
        )
    lines.extend(["", "## Per-Document Breakdown", ""])
    lines.append("| Profile | Document | Domain | Pages | Status | CER | Token F1 | Table F1 | Table Struct F1 | ms/page | Fallback |")
    lines.append("| --- | --- | --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | --- |")
    for profile_name, entry in report["profiles"].items():
        for doc in entry["documents"]:
            tf1 = f"{doc['table_cell_f1']:.4f}" if doc["table_cell_f1"] is not None else "n/a"
            tsf1 = f"{doc['table_structure_f1']:.4f}" if doc.get("table_structure_f1") is not None else "n/a"
            fb = doc["fallback_reason"] or ("yes" if doc["fallback_triggered"] else "no")
            lines.append(
                f"| `{profile_name}` | `{doc['filename']}` | {doc['domain']} | {doc['page_count']} | "
                f"`{doc['status']}` | {doc['cer']:.4f} | {doc['cjk_latin_token_f1']:.4f} | {tf1} | {tsf1} | "
                f"{doc['ms_per_page']:.1f} | {fb} |"
            )
    lines.append("")
    return "\n".join(lines)


def resolve_output_paths(out_arg: str) -> Tuple[Path, Path]:
    """Resolve --out into (json_path, markdown_path)."""
    raw = (out_arg or "").strip()
    if raw.endswith(("/", "\\")) or (os.path.exists(raw) and os.path.isdir(raw)):
        base = Path(raw)
        return base / "b7a_corpus_benchmark.json", base / "b7a_corpus_benchmark.md"
    path = Path(raw)
    suffix = path.suffix.lower()
    if suffix == ".json":
        return path, path.with_suffix(".md")
    if suffix == ".md":
        return path.with_suffix(".json"), path
    return Path(raw + ".json"), Path(raw + ".md")


def write_outputs(report: Dict[str, Any], markdown: str, out_arg: str) -> Tuple[Path, Path]:
    json_path, md_path = resolve_output_paths(out_arg)
    json_path.parent.mkdir(parents=True, exist_ok=True)
    md_path.parent.mkdir(parents=True, exist_ok=True)
    json_path.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    md_path.write_text(markdown, encoding="utf-8")
    return json_path, md_path


def _parse_profiles(raw_profiles: str) -> List[str]:
    if not raw_profiles or raw_profiles.strip().lower() == "all":
        return list(ALL_PROFILES)
    selected = []
    for part in raw_profiles.split(","):
        name = part.strip().lower()
        if not name:
            continue
        if name not in PROFILE_SPECS:
            raise ValueError(f"unknown profile {name!r}; expected one of {', '.join(ALL_PROFILES)}")
        if name not in selected:
            selected.append(name)
    if not selected:
        raise ValueError("at least one profile must be selected")
    return selected


def _parse_profile_urls(raw_items: Sequence[str], profiles: Sequence[str], default_base: str) -> Dict[str, str]:
    mapping: Dict[str, str] = {}
    for item in raw_items:
        if "=" not in item:
            raise ValueError(f"--profile-url must be in 'profile=http://...' form, got {item!r}")
        name, url = item.split("=", 1)
        name = name.strip().lower()
        url = url.strip()
        if name not in PROFILE_SPECS:
            raise ValueError(f"unknown profile {name!r} in --profile-url")
        if not url:
            raise ValueError(f"empty URL for profile {name!r}")
        mapping[name] = url
    if mapping:
        return mapping
    return {name: default_base for name in profiles}


class _BenchmarkSelfTests(unittest.TestCase):
    def test_cer_and_bilingual_token_f1(self):
        self.assertEqual(compute_cer("审计报告2026", "审计报告2026"), 0.0)
        self.assertGreater(compute_cer("审计报告2026", "审计报告2025"), 0.0)
        self.assertLess(compute_cer("审计报告2026", "审计报告2025"), 0.25)

        ref = "2026年Q2 营业收入 128,450.60 万元，HbA1c 为 6.8%。"
        self.assertEqual(compute_cjk_latin_token_f1(ref, ref), 1.0)
        partial = "2026年Q2 营业收入 128,450.60 万元"
        score = compute_cjk_latin_token_f1(ref, partial)
        self.assertGreater(score, 0.5)
        self.assertLess(score, 1.0)

    def test_table_cell_f1_pipe_and_html(self):
        ref_cells = ["科目", "2026", "货币资金", "128,450.60"]
        md_table = "| 科目 | 2026 |\n| --- | --- |\n| 货币资金 | 128,450.60 |"
        self.assertEqual(compute_table_cell_f1(ref_cells, md_table), 1.0)
        html_table = "<table><tr><th>科目</th><th>2026</th></tr><tr><td>货币资金</td><td>128,450.60</td></tr></table>"
        self.assertEqual(compute_table_cell_f1(ref_cells, html_table), 1.0)
        degraded = "| 科目 | 2026 |\n| 货币资金 | 999 |"
        f1 = compute_table_cell_f1(ref_cells, degraded)
        self.assertIsNotNone(f1)
        self.assertAlmostEqual(f1, 0.75, places=3)
        self.assertIsNone(compute_table_cell_f1([], md_table))

    def test_table_structure_f1_penalizes_swapped_columns_and_rows(self):
        ref_md = (
            "| 科目 | 2026 | 2025 |\n"
            "| --- | --- | --- |\n"
            "| 货币资金 | 128,450.60 | 112,300.00 |\n"
            "| 应收账款 | 45,820.15 | 41,910.40 |"
        )
        ref_cells = [
            "科目", "2026", "2025",
            "货币资金", "128,450.60", "112,300.00",
            "应收账款", "45,820.15", "41,910.40",
        ]
        self.assertEqual(compute_table_structure_f1(ref_md, ref_md), 1.0)
        html_same = (
            "<table>"
            "<tr><th>科目</th><th>2026</th><th>2025</th></tr>"
            "<tr><td>货币资金</td><td>128,450.60</td><td>112,300.00</td></tr>"
            "<tr><td>应收账款</td><td>45,820.15</td><td>41,910.40</td></tr>"
            "</table>"
        )
        self.assertEqual(compute_table_structure_f1(ref_md, html_same), 1.0)

        # Swapped columns: bag-of-cells F1 stays 1.0, structure F1 drops sharply!
        swapped_cols = (
            "| 2025 | 2026 | 科目 |\n"
            "| --- | --- | --- |\n"
            "| 112,300.00 | 128,450.60 | 货币资金 |\n"
            "| 41,910.40 | 45,820.15 | 应收账款 |"
        )
        self.assertEqual(compute_table_cell_f1(ref_cells, swapped_cols), 1.0)
        col_struct_f1 = compute_table_structure_f1(ref_md, swapped_cols)
        self.assertIsNotNone(col_struct_f1)
        self.assertLess(col_struct_f1, 0.5)

        # Swapped data rows: bag-of-cells F1 stays 1.0, structure F1 drops below 1.0!
        swapped_rows = (
            "| 科目 | 2026 | 2025 |\n"
            "| --- | --- | --- |\n"
            "| 应收账款 | 45,820.15 | 41,910.40 |\n"
            "| 货币资金 | 128,450.60 | 112,300.00 |"
        )
        self.assertEqual(compute_table_cell_f1(ref_cells, swapped_rows), 1.0)
        row_struct_f1 = compute_table_structure_f1(ref_md, swapped_rows)
        self.assertIsNotNone(row_struct_f1)
        self.assertLess(row_struct_f1, 0.6)

        # Non-tabular document returns None.
        self.assertIsNone(compute_table_structure_f1("Plain prose without tables.", "Plain prose."))

    def test_percentiles(self):
        vals = [100.0, 200.0, 300.0, 400.0, 1000.0]
        self.assertEqual(percentile(vals, 50), 300.0)
        self.assertEqual(percentile(vals, 95), 880.0)
        self.assertEqual(percentile([], 50), 0.0)

    def test_dry_run_all_profiles_and_output_files(self):
        corpus_name, docs = load_corpus_manifest(None)
        report = run_dry_run(ALL_PROFILES, corpus_name, docs)
        validate_report(report)
        self.assertTrue(report["is_synthetic_dry_run"])
        self.assertEqual(set(report["profiles"].keys()), set(ALL_PROFILES))
        self.assertGreater(report["profiles"]["local_offline_rapidocr"]["summary"]["fallback_rate"], 0.0)

        md = render_markdown_report(report)
        self.assertIn("B7a-3 Scanned Corpus Benchmark Report", md)
        for profile in ALL_PROFILES:
            self.assertIn(f"`{profile}`", md)

        with tempfile.TemporaryDirectory() as tmpdir:
            out_prefix = os.path.join(tmpdir, "b7a3_report")
            json_path, md_path = write_outputs(report, md, out_prefix)
            self.assertTrue(json_path.exists())
            self.assertTrue(md_path.exists())
            reloaded = json.loads(json_path.read_text(encoding="utf-8"))
            validate_report(reloaded)

    def test_synthetic_fallback_pdf_is_rasterized_scanned_image_pdf(self):
        lines = [
            "FIN-2026-0891 Audit Report 128,450.60",
            "2026年度合并资产负债表审计报告",
            "| Item | 2026 | 2025 |",
            "| Cash | 128450.60 | 112300.00 |",
        ]
        # Verify both default (Pillow JPEG if installed, else bitmap) and forced pure-stdlib bitmap paths.
        for force_bitmap in (False, True):
            pdf = _build_minimal_pdf_bytes(lines, page_count=2, force_bitmap=force_bitmap)
            self.assertTrue(pdf.startswith(b"%PDF-1.4\n"))
            self.assertIn(b"xref\n", pdf)
            self.assertTrue(pdf.endswith(b"%%EOF\n"))
            self.assertEqual(pdf.count(b"/Subtype /Image"), 2)
            self.assertEqual(pdf.count(b"/Im0 Do"), 2)
            # Must NEVER contain digital PDF text layer operators or base-14 fonts.
            self.assertNotIn(b"/Subtype /Type1", pdf)
            self.assertNotIn(b"/BaseFont /Helvetica", pdf)
            self.assertNotIn(b" Tj", pdf)
            if force_bitmap:
                self.assertIn(b"/Filter /FlateDecode", pdf)
            else:
                self.assertTrue(b"/Filter /DCTDecode" in pdf or b"/Filter /FlateDecode" in pdf)

        # Verify pure-Python bitmap rasterizer actually draws dark ink on white background.
        compressed, w, h = _render_page_gray_bitmap(lines[:2])
        raw_pixels = zlib.decompress(compressed)
        self.assertEqual(len(raw_pixels), w * h)
        self.assertIn(0, raw_pixels)
        self.assertIn(255, raw_pixels)

    def test_live_mode_against_mock_rag_platform_server(self):
        fixtures = _builtin_corpus_fixtures()[:2]
        store: Dict[str, Dict[str, Any]] = {}
        deleted_kbs: List[str] = []

        class _MockRagHandler(http.server.BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                return

            def _send_json(self, status, obj):
                raw = json.dumps(obj, ensure_ascii=False).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self):
                length = int(self.headers.get("Content-Length") or "0")
                body = self.rfile.read(length) if length > 0 else b""
                if self.path == "/api/v1/knowledge-bases":
                    self._send_json(201, {"id": "kb-mock-1"})
                    return
                if self.path == "/api/v1/knowledge-bases/kb-mock-1/documents":
                    doc_id = f"doc-{len(store) + 1}"
                    matched = fixtures[len(store) % len(fixtures)]
                    store[doc_id] = matched
                    self._send_json(202, {"document": {"id": doc_id}})
                    return
                self._send_json(404, {"error": "not found"})

            def do_GET(self):
                parsed = urllib.parse.urlparse(self.path)
                parts = [p for p in parsed.path.split("/") if p]
                # /api/v1/documents/<doc_id>/<leaf>
                if len(parts) == 5 and parts[2] == "documents":
                    doc_id, leaf = parts[3], parts[4]
                    doc = store.get(doc_id)
                    if doc is None:
                        self._send_json(404, {"error": "missing"})
                        return
                    if leaf == "status":
                        # Real /documents/{id}/status does NOT include parserVersion.
                        self._send_json(200, {"version": {"status": "EVIDENCE_READY"}})
                        return
                    if leaf == "content":
                        blocks = [
                            {"text": line, "pageNumber": 1}
                            for line in doc["ground_truth_text"].splitlines()
                            if line.strip()
                        ]
                        self._send_json(200, {
                            "documentId": doc_id,
                            "parserVersion": "docreader-b42-v1",
                            "blocks": blocks,
                        })
                        return
                    if leaf == "index-estimate":
                        self._send_json(200, {"pageCoverage": [{"page": 1, "source": "ocr", "model": "tesseract"}]})
                        return
                    if leaf == "chunks":
                        # Deliberately overlap chunks so CER > 0.0 if /chunks were used instead of /content.
                        qs = urllib.parse.parse_qs(parsed.query)
                        cursor = int((qs.get("cursor") or ["0"])[0])
                        lines = doc["ground_truth_text"].splitlines()
                        mid = max(1, len(lines) // 2)
                        if cursor == 0:
                            self._send_json(200, {
                                "items": [{"content": "\n".join(lines[: mid + 2])}],
                                "hasMore": len(lines) > mid,
                                "nextCursor": mid,
                            })
                        else:
                            self._send_json(200, {
                                "items": [{"content": "\n".join(lines[max(0, cursor - 2) :])}],
                                "hasMore": False,
                                "nextCursor": len(lines),
                            })
                        return
                self._send_json(404, {"error": "not found"})

            def do_DELETE(self):
                if self.path.startswith("/api/v1/knowledge-bases/"):
                    deleted_kbs.append(self.path.rsplit("/", 1)[-1])
                    self.send_response(204)
                    self.end_headers()
                    return
                self._send_json(404, {"error": "not found"})

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _MockRagHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            port = server.server_address[1]
            # Verify --auth api-key uses Authorization: Bearer (not X-API-Key).
            key_client = _LiveClient(f"http://127.0.0.1:{port}/api/v1", auth_mode="api-key", api_key="rk_test_123")
            self.assertEqual(key_client.headers.get("Authorization"), "Bearer rk_test_123")
            self.assertNotIn("X-API-Key", key_client.headers)
            report = run_live(
                {
                    "local_offline_rapidocr": f"http://127.0.0.1:{port}/api/v1",
                    "external_mineru": f"http://127.0.0.1:{port}/api/v1",
                },
                "mock-live-corpus",
                fixtures,
                auth_mode="dev",
                doc_timeout=10.0,
                poll_interval=0.05,
            )
            validate_report(report)
            self.assertFalse(report["is_synthetic_dry_run"])
            prof = report["profiles"]["local_offline_rapidocr"]["summary"]
            self.assertEqual(prof["documents_succeeded"], 2)
            # Non-overlapping /content blocks yield exact CER=0.0 (proving overlapped /chunks was NOT used).
            self.assertEqual(prof["mean_cer"], 0.0)
            self.assertEqual(prof["mean_cjk_latin_token_f1"], 1.0)
            self.assertEqual(prof["mean_table_cell_f1"], 1.0)
            self.assertEqual(prof["mean_table_structure_f1"], 1.0)
            # Server reported tesseract under rapidocr profile -> fallback detected cleanly!
            self.assertEqual(prof["fallback_rate"], 1.0)
            # external_mineru reads parserVersion='docreader-b42-v1' from /content -> fallback detected cleanly!
            mineru_prof = report["profiles"]["external_mineru"]
            self.assertEqual(mineru_prof["summary"]["fallback_rate"], 1.0)
            self.assertEqual(mineru_prof["documents"][0]["fallback_reason"], "mineru_fallback_to_local_docreader")
            self.assertEqual(deleted_kbs, ["kb-mock-1", "kb-mock-1"])
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=3)


def run_self_tests() -> int:
    suite = unittest.defaultTestLoader.loadTestsFromTestCase(_BenchmarkSelfTests)
    runner = unittest.TextTestRunner(verbosity=2)
    result = runner.run(suite)
    return 0 if result.wasSuccessful() else 1


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="B7a-3 scanned corpus OCR & parsing benchmark harness (stdlib-only).",
    )
    parser.add_argument(
        "--mode",
        choices=("dry-run", "live"),
        default="dry-run",
        help="Execution mode: offline deterministic dry-run or live rag-platform API benchmark.",
    )
    parser.add_argument(
        "--profiles",
        default="all",
        help=f"Comma-separated profiles or 'all'. Choices: {', '.join(ALL_PROFILES)}",
    )
    parser.add_argument(
        "--base-url",
        default=os.getenv("B7A_API_BASE", "http://localhost:8082/api/v1"),
        help="Base /api/v1 URL for --mode live when benchmarking a single endpoint.",
    )
    parser.add_argument(
        "--profile-url",
        action="append",
        default=[],
        help="Per-profile endpoint mapping for --mode live (repeatable: profile=http://host:port/api/v1).",
    )
    parser.add_argument(
        "--corpus-manifest",
        default="",
        help="Optional path to a JSON corpus manifest with real scanned PDFs/images and ground truth.",
    )
    parser.add_argument(
        "--auth",
        choices=("dev", "api-key", "bearer"),
        default="dev",
        help="Authentication mode for --mode live.",
    )
    parser.add_argument("--dev-user", default=os.getenv("B7A_DEV_USER", "dev-user"))
    parser.add_argument("--dev-tenant", default=os.getenv("B7A_DEV_TENANT", "dev-tenant"))
    parser.add_argument("--api-key", default=os.getenv("RAG_API_KEY", ""))
    parser.add_argument("--token", default=os.getenv("RAG_BEARER_TOKEN", ""))
    parser.add_argument("--timeout", type=float, default=300.0, help="Per-document wait timeout in seconds (--mode live).")
    parser.add_argument("--keep", action="store_true", help="Keep temporary benchmark KB after --mode live.")
    parser.add_argument(
        "--out",
        default="",
        help="Optional output path prefix, .json/.md file, or directory for JSON + Markdown comparison report.",
    )
    parser.add_argument("--self-test", action="store_true", help="Run built-in unit & mock-HTTP self-tests and exit.")
    return parser


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)
    if args.self_test:
        return run_self_tests()

    profiles = _parse_profiles(args.profiles)
    corpus_name, documents = load_corpus_manifest(args.corpus_manifest or None)
    if args.mode == "dry-run":
        report = run_dry_run(profiles, corpus_name, documents)
    else:
        profile_endpoints = _parse_profile_urls(args.profile_url, profiles, args.base_url)
        report = run_live(
            profile_endpoints,
            corpus_name,
            documents,
            auth_mode=args.auth,
            dev_user=args.dev_user,
            dev_tenant=args.dev_tenant,
            api_key=args.api_key,
            bearer_token=args.token,
            doc_timeout=args.timeout,
            keep_kb=args.keep,
        )

    markdown = render_markdown_report(report)
    print(markdown)
    if args.out:
        json_path, md_path = write_outputs(report, markdown, args.out)
        print(f"Wrote JSON report: {json_path}")
        print(f"Wrote Markdown report: {md_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
