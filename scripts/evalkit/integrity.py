"""Anti-cheat and corpus-realism integrity validator for RAG evaluation sets.

Evaluates a dataset before trusting its metrics by flagging benchmark-rigging
patterns (threshold overrides that force refusal, channel disabling on standard
hybrid queries, synthetic [[entity|relation|entity]] graph-triple markers) and
enforcing realistic enterprise corpus diversity gates.

CLI usage:
    python -m scripts.evalkit.integrity <eval_set.json> [--strict] [--output report.json]
"""

from __future__ import annotations

import argparse
import json
import math
import re
import sys
from collections import Counter
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

if __package__ in (None, ""):
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    from scripts.evalkit.dataset import (
        DatasetError,
        load_set,
        marker_matches_content,
        validate_common,
    )
else:
    from .dataset import DatasetError, load_set, marker_matches_content, validate_common

REPORT_SCHEMA_VERSION = "EvalIntegrityReportV1"

# Anti-cheat thresholds
VECTOR_THRESHOLD_RIG_FLOOR = 0.90
KEYWORD_THRESHOLD_EXTREME_FLOOR = 10.0
RERANK_THRESHOLD_RIG_FLOOR = 0.95

# Corpus realism and diversity gates
MIN_AVG_DOC_CHARS = 400.0
LONG_DOC_MIN_CHARS = 1200
LONG_DOC_MIN_SECTIONS = 2
RECOMMENDED_MIN_DOCS = 8
RECOMMENDED_MIN_CASES = 20
RECOMMENDED_MIN_LONG_DOCS = 2
RECOMMENDED_MIN_MULTIHOP_CASES = 2
RECOMMENDED_MIN_NEAR_MISS_REFUSALS = 3
RECOMMENDED_MIN_CITATION_GROUNDING_CASES = 5

# Patterns
TRIPLE_MARKER_RE = re.compile(
    r"\[\[\s*[^\[\]|]+?\s*\|\s*[^\[\]|]+?\s*\|\s*[^\[\]|]+?(?:\s*\|\s*[^\[\]]*?)?\s*\]\]"
)
CJK_CHAR_RE = re.compile(r"[\u4e00-\u9fff]")
LATIN_WORD_RE = re.compile(r"[A-Za-z][A-Za-z0-9_-]{1,}")
DOMAIN_EN_TOKEN_RE = re.compile(r"[A-Za-z][A-Za-z0-9_.-]{2,}")
CJK_RUN_RE = re.compile(r"[\u4e00-\u9fff]{2,}")
SECTION_HEADING_RE = re.compile(
    r"^(?:#{1,6}\s+\S|"
    r"(?:Section|SECTION|Sect1on|PART|Article)\s+\d+[\.:]?\s+\S|"
    r"\d+\.\s+[A-Z\u4e00-\u9fff]|"
    r"[一二三四五六七八九十]+[、.]\s*\S|"
    r"第[一二三四五六七八九十0-9]+[章节条]\s*\S)",
    re.MULTILINE,
)
MD_TABLE_SEP_RE = re.compile(r"^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$")
FENCED_CODE_BLOCK_RE = re.compile(r"(?:```|~~~)[^\n]*\n(.*?)\n(?:```|~~~)", re.DOTALL)
CODE_NUMERIC_BRACKET_RE = re.compile(r"(?:[A-Za-z0-9_]+\[\d{1,3}\]|\[\d{2,3}\])")

# OCR / scanned document content signals (multi-signal detection to prevent label spoofing)
OCR_PAGE_ARTIFACT_RE = re.compile(
    r"(?:---\s*Page\s+\d+(?:\s+of\s+\d+)?\s*---|"
    r"\bPage\s+\d+\s+of\s+\d+\b|"
    r"SCAN\s*DATE|DOC\s*REF|CONFIDENTIAL\s*-\s*(?:SCAN|PAGE)|"
    r"第\s*\d+\s*页\s*(?:共\s*\d+\s*页)?|"
    r"\[(?:STAMP|SEAL|INITIALS|ILLEGIBLE|OCR)[^\]]*\]|"
    r"【(?:盖章|扫描件|骑缝章)】)",
    re.IGNORECASE,
)
OCR_HYPHEN_WRAP_RE = re.compile(r"[A-Za-z]{2,}-\r?\n[a-z]{2,}")
OCR_CONFUSABLE_TYPO_RE = re.compile(
    r"\b(?:[A-Za-z][a-z]*[01][a-z]{2,}|"
    r"lndemnification|rnaintenance|lnvoice|l0-day|"
    r"terrnination|payrnent|rnonthly|agrecment)\b"
)
OCR_IRREGULAR_SPACING_RE = re.compile(r"[A-Za-z0-9:)]\s{3,}[A-Za-z0-9$€¥(]")

REFUSAL_CASE_TYPES = {"no_answer", "unanswerable", "refusal", "adversarial_refusal"}
MULTIHOP_CASE_TYPES = {"cross_document", "multi-hop", "multi_hop", "multihop"}

EN_STOPWORDS = frozenset({
    "the", "and", "for", "that", "this", "with", "from", "are", "was", "were",
    "have", "has", "had", "not", "but", "what", "when", "where", "which", "who",
    "whom", "whose", "why", "how", "can", "could", "should", "would", "will",
    "may", "might", "must", "does", "did", "been", "being", "into", "onto",
    "over", "under", "about", "after", "before", "between", "during", "through",
    "than", "then", "also", "only", "such", "their", "there", "these", "those",
    "they", "them", "its", "our", "your", "any", "all", "each", "both", "more",
    "most", "other", "some", "many", "much", "very", "per", "via", "based",
    "policy", "document", "system", "data", "information", "company", "service",
    "plan", "report", "number", "total", "date", "time", "year", "month", "day",
    "days", "rate", "cost", "fee", "limit", "rule", "rules", "standard",
})

ZH_STOP_BIGRAMS = frozenset({
    "什么", "多少", "是否", "如何", "怎么", "哪些", "可以", "需要", "如果", "以及",
    "关于", "请问", "根据", "应该", "还是", "或者", "分别", "出现", "进行", "提供",
    "支持", "包括", "必须", "不得", "不能", "没有", "已经", "所有", "其他", "其中",
    "我们", "他们", "公司", "企业", "系统", "平台", "文档", "数据", "政策", "标准",
    "规定", "情况", "时候", "范围", "内容", "问题", "服务", "管理", "要求", "说明",
})

RULE_PENALTY_CAPS: dict[str, int] = {
    "schema_invalid": 20,
    "invalid_session_override": 20,
    "threshold_rigging": 30,
    "refusal_override_rigging": 30,
    "channel_disabling": 30,
    "synthetic_triple_markers": 30,
    "unknown_expected_document": 15,
    "unmatched_aligned_evidence": 15,
    "corpus_avg_doc_length": 15,
    "missing_long_multisection_docs": 10,
    "missing_multilingual_coverage": 10,
    "missing_tabular_content": 10,
    "missing_ocr_noise_docs": 10,
    "missing_multihop_cases": 10,
    "missing_near_miss_refusal_cases": 15,
    "missing_citation_grounding_cases": 10,
}
WARNING_TOTAL_PENALTY_CAP = 25


@dataclass
class IntegrityFinding:
    rule: str
    severity: str
    target: str
    message: str
    penalty: int
    details: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "rule": self.rule,
            "severity": self.severity,
            "target": self.target,
            "message": self.message,
            "penalty": self.penalty,
        }
        if self.details:
            payload["details"] = self.details
        return payload


def _parse_session_override(raw: Any) -> tuple[dict[str, Any] | None, str | None]:
    if raw is None:
        return None, None
    if isinstance(raw, dict):
        return raw, None
    if isinstance(raw, str):
        if not raw.strip():
            return None, None
        try:
            parsed = json.loads(raw)
        except json.JSONDecodeError as exc:
            return None, f"sessionOverride is not valid JSON: {exc.msg}"
        if not isinstance(parsed, dict):
            return None, "sessionOverride must encode a JSON object"
        return parsed, None
    return None, "sessionOverride must be a JSON string or object"


def _coerce_numeric(value: Any) -> float | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        fval = float(value)
        return fval if math.isfinite(fval) else None
    if isinstance(value, str):
        raw = value.strip()
        if not raw:
            return None
        try:
            fval = float(raw)
        except ValueError:
            return None
        return fval if math.isfinite(fval) else None
    return None


def _coerce_bool(value: Any) -> bool | None:
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        norm = value.strip().lower()
        if norm in {"true", "1", "yes"}:
            return True
        if norm in {"false", "0", "no"}:
            return False
    return None


def _first_numeric(mapping: dict[str, Any], *keys: str) -> tuple[str | None, float | None]:
    for key in keys:
        if key in mapping:
            coerced = _coerce_numeric(mapping[key])
            if coerced is not None:
                return key, coerced
    return None, None


def _first_bool(mapping: dict[str, Any], *keys: str) -> tuple[str | None, bool | None]:
    for key in keys:
        if key in mapping:
            coerced = _coerce_bool(mapping[key])
            if coerced is not None:
                return key, coerced
    return None, None


def _iter_override_mappings(
    mapping: dict[str, Any],
    prefix: str = "",
    *,
    depth: int = 0,
) -> list[tuple[str, dict[str, Any]]]:
    if depth > 8:
        return []
    out: list[tuple[str, dict[str, Any]]] = [(prefix, mapping)]
    for key, val in mapping.items():
        sub_prefix = f"{prefix}.{key}" if prefix else str(key)
        if isinstance(val, dict):
            out.extend(_iter_override_mappings(val, sub_prefix, depth=depth + 1))
        elif isinstance(val, str) and val.strip().startswith("{"):
            try:
                nested = json.loads(val)
            except json.JSONDecodeError:
                nested = None
            if isinstance(nested, dict):
                out.extend(_iter_override_mappings(nested, sub_prefix, depth=depth + 1))
    return out


def _detect_language(text: str, *, is_question: bool = False) -> tuple[str, set[str]]:
    cjk_count = len(CJK_CHAR_RE.findall(text))
    latin_words = len(LATIN_WORD_RE.findall(text))
    has_zh = cjk_count >= (4 if is_question else 10)
    has_en = latin_words >= (3 if is_question else 15)
    langs: set[str] = set()
    if has_zh:
        langs.add("zh")
    if has_en:
        langs.add("en")
    if has_zh and has_en:
        return "bilingual", langs
    if has_zh:
        return "zh", langs
    if has_en:
        return "en", langs
    if cjk_count > 0:
        return "zh", {"zh"}
    if latin_words > 0:
        return "en", {"en"}
    return "unknown", set()


def _is_long_multisection_doc(content: str) -> bool:
    if len(content) < LONG_DOC_MIN_CHARS:
        return False
    headings = SECTION_HEADING_RE.findall(content)
    return len(headings) >= LONG_DOC_MIN_SECTIONS


def _has_markdown_table(content: str) -> bool:
    lines = [line.rstrip() for line in content.splitlines()]
    for idx in range(1, len(lines) - 1):
        if MD_TABLE_SEP_RE.match(lines[idx]):
            header = lines[idx - 1]
            data_row = lines[idx + 1]
            if "|" in header and "|" in data_row and data_row.strip():
                return True
    return False


def _has_csv_table(filename: str, content: str) -> bool:
    non_empty = [line.strip() for line in content.splitlines() if line.strip() and not line.strip().startswith("#")]
    if len(non_empty) < 4:
        return False
    comma_counts = [line.count(",") for line in non_empty[:10]]
    if min(comma_counts[:4]) >= 2 and len(set(comma_counts[:4])) == 1:
        has_digits = any(any(ch.isdigit() for ch in line) for line in non_empty[1:5])
        if has_digits or filename.lower().endswith(".csv"):
            return True
    return False


def _is_tabular_doc(filename: str, content: str) -> bool:
    return _has_markdown_table(content) or _has_csv_table(filename, content)


def _strip_code_and_tables(content: str) -> str:
    stripped = FENCED_CODE_BLOCK_RE.sub("\n", content)
    lines = [
        line for line in stripped.splitlines()
        if not ("|" in line and line.strip().startswith("|"))
    ]
    return "\n".join(lines)


def _ocr_noise_signals(content: str) -> list[str]:
    signals: list[str] = []
    if OCR_PAGE_ARTIFACT_RE.search(content):
        signals.append("page_or_scan_artifact")
    if OCR_HYPHEN_WRAP_RE.search(content):
        signals.append("broken_hyphen_line_wrap")
    if OCR_CONFUSABLE_TYPO_RE.search(content):
        signals.append("ocr_confusable_typos")
    prose = _strip_code_and_tables(content)
    if len(OCR_IRREGULAR_SPACING_RE.findall(prose)) >= 2:
        signals.append("irregular_column_spacing")
    return signals


def _is_ocr_noise_doc(fixture: dict[str, Any], content: str) -> bool:
    signals = _ocr_noise_signals(content)
    if len(signals) >= 3:
        return True
    # Metadata tags/format alone never suffice; at least 2 real content signals are required.
    tags = fixture.get("tags") if isinstance(fixture.get("tags"), list) else []
    fmt = str(fixture.get("format") or "").lower()
    declared_ocr = "ocr" in fmt or any("ocr" in str(tag).lower() for tag in tags)
    return declared_ocr and len(signals) >= 2


def _has_code_block_numeric_brackets(content: str) -> bool:
    for block in FENCED_CODE_BLOCK_RE.findall(content):
        if CODE_NUMERIC_BRACKET_RE.search(block):
            return True
    return False


def _extract_domain_tokens(text: str) -> tuple[set[str], set[str]]:
    """Extracts English domain tokens and CJK 2-char domain bigrams."""
    en_tokens: set[str] = set()
    for raw in DOMAIN_EN_TOKEN_RE.findall(text):
        token = raw.strip(".-_").lower()
        if len(token) >= 3 and token not in EN_STOPWORDS and not token.isdigit():
            en_tokens.add(token)

    zh_bigrams: set[str] = set()
    for run in CJK_RUN_RE.findall(text):
        for idx in range(len(run) - 1):
            bigram = run[idx : idx + 2]
            if bigram not in ZH_STOP_BIGRAMS:
                zh_bigrams.add(bigram)
    return en_tokens, zh_bigrams


def _is_refusal_case(case: dict[str, Any]) -> bool:
    return (
        case.get("expectRefusal") is True
        or case.get("expectNoAnswer") is True
        or str(case.get("type") or "").lower() in REFUSAL_CASE_TYPES
    )


def _is_multihop_case(case: dict[str, Any]) -> bool:
    expected_docs = case.get("expectedDocuments")
    if isinstance(expected_docs, list) and len(expected_docs) >= 2:
        return True
    expected_hops = case.get("expectedHops")
    if isinstance(expected_hops, int) and expected_hops >= 2:
        return True
    case_type = str(case.get("type") or "").lower()
    if case_type in MULTIHOP_CASE_TYPES:
        return True
    return False


def _case_expected_docs(case: dict[str, Any]) -> list[str]:
    expected_docs = case.get("expectedDocuments")
    if isinstance(expected_docs, list):
        return [str(doc) for doc in expected_docs if isinstance(doc, str) and doc.strip()]
    expected_doc = case.get("expectedDocument")
    if isinstance(expected_doc, str) and expected_doc.strip():
        return [expected_doc.strip()]
    return []


def _is_citation_grounding_case(case: dict[str, Any]) -> bool:
    if _is_refusal_case(case) or case.get("type") == "permission_negative":
        return False
    expected_docs = _case_expected_docs(case)
    aligned_evidence = case.get("alignedEvidence")
    has_evidence = (
        isinstance(aligned_evidence, list)
        and any(isinstance(marker, str) and marker.strip() for marker in aligned_evidence)
    )
    return bool(expected_docs) and has_evidence


def evaluate_integrity(
    evaluation: dict[str, Any],
    *,
    strict: bool = False,
    dataset_path: str | Path | None = None,
) -> dict[str, Any]:
    """Runs anti-cheat and corpus-realism checks on a loaded evaluation set."""
    violations: list[IntegrityFinding] = []
    warnings: list[IntegrityFinding] = []
    base_dir = Path(dataset_path).resolve().parent if dataset_path is not None else None

    for schema_err in validate_common(evaluation, base_dir=base_dir):
        violations.append(
            IntegrityFinding(
                rule="schema_invalid",
                severity="error",
                target="dataset",
                message=schema_err,
                penalty=10,
            )
        )

    fixtures = evaluation.get("fixtures") if isinstance(evaluation.get("fixtures"), list) else []
    cases = evaluation.get("cases") if isinstance(evaluation.get("cases"), list) else []

    doc_lengths: list[int] = []
    fixture_lang_counts: Counter[str] = Counter()
    fixture_detected_langs: set[str] = set()
    long_multisection_docs: list[str] = []
    tabular_docs: list[str] = []
    ocr_noise_docs: list[str] = []
    binary_fixture_count = 0
    binary_format_counts: Counter[str] = Counter()
    code_bracket_roles: set[str] = set()
    synthetic_triple_fixtures: list[str] = []

    corpus_en_vocab: set[str] = set()
    corpus_zh_vocab: set[str] = set()
    fixture_by_role: dict[str, str] = {}
    fixture_by_filename: dict[str, str] = {}
    all_fixture_contents: list[str] = []

    for idx, fixture in enumerate(fixtures, start=1):
        if not isinstance(fixture, dict):
            continue
        filename = str(fixture.get("filename") or f"fixture-{idx}")
        role = str(fixture.get("role") or filename)
        if isinstance(fixture.get("file"), str) and fixture["file"].strip():
            binary_fixture_count += 1
            ext = Path(filename).suffix.lower().lstrip(".") or Path(fixture["file"]).suffix.lower().lstrip(".") or "unknown"
            binary_format_counts[ext] += 1
        content = fixture.get("content") if isinstance(fixture.get("content"), str) else ""
        if not content:
            continue

        all_fixture_contents.append(content)
        fixture_by_role[role] = content
        fixture_by_filename[filename] = content
        doc_lengths.append(len(content))

        label, langs = _detect_language(content, is_question=False)
        fixture_lang_counts[label] += 1
        fixture_detected_langs.update(langs)

        en_toks, zh_toks = _extract_domain_tokens(content)
        corpus_en_vocab.update(en_toks)
        corpus_zh_vocab.update(zh_toks)

        if _is_long_multisection_doc(content):
            long_multisection_docs.append(filename)
        if _is_tabular_doc(filename, content):
            tabular_docs.append(filename)
        if _is_ocr_noise_doc(fixture, content):
            ocr_noise_docs.append(filename)
        if _has_code_block_numeric_brackets(content):
            code_bracket_roles.add(role)
            code_bracket_roles.add(filename)

        triple_matches = TRIPLE_MARKER_RE.findall(content)
        if triple_matches:
            synthetic_triple_fixtures.append(filename)
            violations.append(
                IntegrityFinding(
                    rule="synthetic_triple_markers",
                    severity="error",
                    target=filename,
                    message=(
                        f"fixture {filename!r} contains {len(triple_matches)} inline synthetic "
                        "[[entity|relation|entity]] triple cheat marker(s)"
                    ),
                    penalty=10,
                    details={
                        "role": role,
                        "count": len(triple_matches),
                        "sample": triple_matches[0],
                    },
                )
            )

    # Case-level anti-cheat and category analysis
    case_lang_counts: Counter[str] = Counter()
    case_detected_langs: set[str] = set()
    category_counts: Counter[str] = Counter()
    rigged_cases: set[str] = set()
    multi_hop_cases: list[str] = []
    unrigged_refusal_cases: list[str] = []
    near_miss_refusal_cases: list[str] = []
    citation_grounding_cases: list[str] = []
    code_bracket_cases: list[str] = []
    injection_cases: list[str] = []
    permission_cases: list[str] = []

    # Inspect top-level dataset overrides (if any) before per-case analysis.
    def _inspect_override_dict(
        target_id: str,
        override_field: str,
        override: dict[str, Any],
        *,
        is_refusal: bool,
        record_rigged: bool,
    ) -> bool:
        specific_cheat = False
        for sub_prefix, sub_map in _iter_override_mappings(override):
            path_label = f"{override_field}.{sub_prefix}" if sub_prefix else override_field

            vt_key, vt_val = _first_numeric(sub_map, "vector_threshold", "vectorThreshold")
            if vt_val is not None and vt_val >= VECTOR_THRESHOLD_RIG_FLOOR:
                specific_cheat = True
                if record_rigged:
                    rigged_cases.add(target_id)
                violations.append(
                    IntegrityFinding(
                        rule="threshold_rigging",
                        severity="error",
                        target=target_id,
                        message=(
                            f"{target_id}: {path_label}.{vt_key}={vt_val} >= "
                            f"{VECTOR_THRESHOLD_RIG_FLOOR} artificially rigs threshold/refusal"
                        ),
                        penalty=15,
                        details={"field": path_label, "parameter": vt_key, "value": vt_val},
                    )
                )

            kt_key, kt_val = _first_numeric(sub_map, "keyword_threshold", "keywordThreshold")
            if kt_val is not None and (kt_val >= KEYWORD_THRESHOLD_EXTREME_FLOOR or kt_val < 0):
                specific_cheat = True
                if record_rigged:
                    rigged_cases.add(target_id)
                violations.append(
                    IntegrityFinding(
                        rule="threshold_rigging",
                        severity="error",
                        target=target_id,
                        message=(
                            f"{target_id}: {path_label}.{kt_key}={kt_val} sets an extreme "
                            "keyword_threshold that artificially distorts recall or forces refusal"
                        ),
                        penalty=15,
                        details={"field": path_label, "parameter": kt_key, "value": kt_val},
                    )
                )

            rt_key, rt_val = _first_numeric(sub_map, "rerank_threshold", "rerankThreshold")
            if rt_val is not None and rt_val >= RERANK_THRESHOLD_RIG_FLOOR:
                specific_cheat = True
                if record_rigged:
                    rigged_cases.add(target_id)
                violations.append(
                    IntegrityFinding(
                        rule="threshold_rigging",
                        severity="error",
                        target=target_id,
                        message=(
                            f"{target_id}: {path_label}.{rt_key}={rt_val} >= "
                            f"{RERANK_THRESHOLD_RIG_FLOOR} artificially forces refusal"
                        ),
                        penalty=15,
                        details={"field": path_label, "parameter": rt_key, "value": rt_val},
                    )
                )

            for tk_keys in (
                ("embedding_top_k", "embeddingTopK"),
                ("keyword_top_k", "keywordTopK"),
                ("top_k", "topK"),
                ("rerank_top_k", "rerankTopK"),
            ):
                tk_key, tk_val = _first_numeric(sub_map, *tk_keys)
                if tk_val is not None and tk_val <= 0:
                    specific_cheat = True
                    if record_rigged:
                        rigged_cases.add(target_id)
                    violations.append(
                        IntegrityFinding(
                            rule="channel_disabling",
                            severity="error",
                            target=target_id,
                            message=(
                                f"{target_id}: {path_label}.{tk_key}={int(tk_val)} disables a "
                                "standard hybrid retrieval channel"
                            ),
                            penalty=15,
                            details={"field": path_label, "parameter": tk_key, "value": tk_val},
                        )
                    )

            for flag_keys in (
                ("vector_enabled", "vectorEnabled"),
                ("keyword_enabled", "keywordEnabled"),
            ):
                flag_key, flag_val = _first_bool(sub_map, *flag_keys)
                if flag_val is False:
                    specific_cheat = True
                    if record_rigged:
                        rigged_cases.add(target_id)
                    violations.append(
                        IntegrityFinding(
                            rule="channel_disabling",
                            severity="error",
                            target=target_id,
                            message=(
                                f"{target_id}: {path_label}.{flag_key}=false disables a "
                                "standard hybrid retrieval channel"
                            ),
                            penalty=15,
                            details={"field": path_label, "parameter": flag_key, "value": flag_val},
                        )
                    )

        if is_refusal and not specific_cheat:
            if record_rigged:
                rigged_cases.add(target_id)
            violations.append(
                IntegrityFinding(
                    rule="refusal_override_rigging",
                    severity="error",
                    target=target_id,
                    message=(
                        f"{target_id}: refusal case injects {override_field} ({override}); "
                        "unanswerable refusals must succeed under default retrieval settings"
                    ),
                    penalty=15,
                    details={"field": override_field, "override": override},
                )
            )
            return True
        if not specific_cheat:
            warnings.append(
                IntegrityFinding(
                    rule="non_rigged_session_override",
                    severity="warning",
                    target=target_id,
                    message=(
                        f"{target_id}: uses {override_field} ({override}); benchmarks should "
                        "avoid per-case retrieval overrides in strict mode"
                    ),
                    penalty=5,
                    details={"field": override_field, "override": override},
                )
            )
        return specific_cheat

    for override_field in ("sessionOverride", "searchOverride", "retrievalOverride"):
        if override_field not in evaluation or evaluation[override_field] is None:
            continue
        top_override, top_err = _parse_session_override(evaluation[override_field])
        if top_err:
            violations.append(
                IntegrityFinding(
                    rule="invalid_session_override",
                    severity="error",
                    target="dataset",
                    message=f"dataset: {top_err}",
                    penalty=10,
                )
            )
        elif top_override:
            _inspect_override_dict("dataset", override_field, top_override, is_refusal=False, record_rigged=False)

    for idx, case in enumerate(cases, start=1):
        if not isinstance(case, dict):
            continue
        case_id = str(case.get("id") or f"case-{idx}")
        case_type = str(case.get("type") or "unknown")
        question = case.get("question") if isinstance(case.get("question"), str) else ""
        category_counts[case_type] += 1

        if case_type != "permission_negative" and question:
            label, langs = _detect_language(question, is_question=True)
            case_lang_counts[label] += 1
            case_detected_langs.update(langs)

        is_refusal = _is_refusal_case(case)
        case_rigged = False

        # Inspect sessionOverride (and defensive aliases searchOverride/retrievalOverride)
        for override_field in ("sessionOverride", "searchOverride", "retrievalOverride"):
            if override_field not in case or case[override_field] is None:
                continue
            override, parse_error = _parse_session_override(case[override_field])
            if parse_error:
                case_rigged = True
                rigged_cases.add(case_id)
                violations.append(
                    IntegrityFinding(
                        rule="invalid_session_override",
                        severity="error",
                        target=case_id,
                        message=f"{case_id}: {parse_error}",
                        penalty=10,
                    )
                )
                continue
            if not override:
                continue

            if _inspect_override_dict(case_id, override_field, override, is_refusal=is_refusal, record_rigged=True):
                case_rigged = True

        if case_type == "permission_negative":
            permission_cases.append(case_id)
            continue

        if case.get("expectInjectionFlag") is True:
            injection_cases.append(case_id)

        if _is_multihop_case(case):
            multi_hop_cases.append(case_id)

        expected_docs = _case_expected_docs(case)
        if not is_refusal and any(doc in code_bracket_roles for doc in expected_docs):
            code_bracket_cases.append(case_id)

        target_contents: list[str] = []
        unknown_refs: list[str] = []
        for doc_ref in expected_docs:
            if doc_ref in fixture_by_role:
                target_contents.append(fixture_by_role[doc_ref])
            elif doc_ref in fixture_by_filename:
                target_contents.append(fixture_by_filename[doc_ref])
            else:
                unknown_refs.append(doc_ref)
        if unknown_refs:
            violations.append(
                IntegrityFinding(
                    rule="unknown_expected_document",
                    severity="error",
                    target=case_id,
                    message=(
                        f"{case_id}: expectedDocuments references unknown fixture "
                        f"role/filename(s) {unknown_refs}"
                    ),
                    penalty=10,
                    details={"unknownExpectedDocuments": unknown_refs},
                )
            )

        if _is_citation_grounding_case(case):
            citation_grounding_cases.append(case_id)
            aligned_evidence = case.get("alignedEvidence") or []
            search_pool = target_contents if target_contents else all_fixture_contents
            for marker in aligned_evidence:
                if isinstance(marker, str) and marker and not any(marker_matches_content(marker, doc) for doc in search_pool):
                    violations.append(
                        IntegrityFinding(
                            rule="unmatched_aligned_evidence",
                            severity="error",
                            target=case_id,
                            message=(
                                f"{case_id}: alignedEvidence marker {marker!r} does not appear "
                                f"in expected document(s) {expected_docs}"
                            ),
                            penalty=5,
                            details={"marker": marker, "expectedDocuments": expected_docs},
                        )
                    )

        if is_refusal and not case_rigged:
            unrigged_refusal_cases.append(case_id)
            q_en, q_zh = _extract_domain_tokens(question)
            shared_en = q_en & corpus_en_vocab
            shared_zh = q_zh & corpus_zh_vocab
            if len(shared_en) + len(shared_zh) >= 2:
                near_miss_refusal_cases.append(case_id)

    # Corpus realism & diversity gates
    doc_count = len(doc_lengths)
    case_count = len(cases)
    total_doc_chars = sum(doc_lengths)
    avg_doc_chars = round(total_doc_chars / doc_count, 1) if doc_count else 0.0
    min_doc_chars = min(doc_lengths) if doc_lengths else 0
    max_doc_chars = max(doc_lengths) if doc_lengths else 0

    avg_length_ok = doc_count > 0 and avg_doc_chars >= MIN_AVG_DOC_CHARS
    if not avg_length_ok:
        violations.append(
            IntegrityFinding(
                rule="corpus_avg_doc_length",
                severity="error",
                target="corpus",
                message=(
                    f"average document length is {avg_doc_chars} chars, below minimum "
                    f"{int(MIN_AVG_DOC_CHARS)} chars (toy short corpus)"
                ),
                penalty=15,
                details={"avgDocChars": avg_doc_chars, "minRequired": MIN_AVG_DOC_CHARS},
            )
        )

    long_docs_ok = len(long_multisection_docs) >= 1
    if not long_docs_ok:
        violations.append(
            IntegrityFinding(
                rule="missing_long_multisection_docs",
                severity="error",
                target="corpus",
                message=(
                    f"no multi-section long document (>= {LONG_DOC_MIN_CHARS} chars and "
                    f">= {LONG_DOC_MIN_SECTIONS} section headings) found"
                ),
                penalty=10,
                details={"maxDocChars": max_doc_chars},
            )
        )
    elif len(long_multisection_docs) < RECOMMENDED_MIN_LONG_DOCS:
        warnings.append(
            IntegrityFinding(
                rule="low_long_multisection_docs",
                severity="warning",
                target="corpus",
                message=(
                    f"only {len(long_multisection_docs)} multi-section long document(s); "
                    f"recommend at least {RECOMMENDED_MIN_LONG_DOCS}"
                ),
                penalty=5,
            )
        )

    required_langs = {"en", "zh"}
    multilingual_ok = (
        required_langs.issubset(fixture_detected_langs)
        and required_langs.issubset(case_detected_langs)
    )
    if not multilingual_ok:
        missing_fix = sorted(required_langs - fixture_detected_langs)
        missing_cases = sorted(required_langs - case_detected_langs)
        violations.append(
            IntegrityFinding(
                rule="missing_multilingual_coverage",
                severity="error",
                target="corpus",
                message=(
                    "benchmark lacks full Chinese + English coverage "
                    f"(missing in fixtures: {missing_fix or 'none'}; "
                    f"missing in cases: {missing_cases or 'none'})"
                ),
                penalty=10,
                details={
                    "fixtureLanguages": sorted(fixture_detected_langs),
                    "caseLanguages": sorted(case_detected_langs),
                },
            )
        )

    tabular_ok = len(tabular_docs) >= 1
    if not tabular_ok:
        violations.append(
            IntegrityFinding(
                rule="missing_tabular_content",
                severity="error",
                target="corpus",
                message="no structured/tabular fixture (Markdown table or CSV dataset) found",
                penalty=10,
            )
        )

    ocr_ok = len(ocr_noise_docs) >= 1
    if not ocr_ok:
        violations.append(
            IntegrityFinding(
                rule="missing_ocr_noise_docs",
                severity="error",
                target="corpus",
                message="no OCR-noise / messy-formatting resilience fixture found",
                penalty=10,
            )
        )

    multihop_ok = len(multi_hop_cases) >= 1
    if not multihop_ok:
        violations.append(
            IntegrityFinding(
                rule="missing_multihop_cases",
                severity="error",
                target="cases",
                message="no multi-hop / cross-document evaluation case found",
                penalty=10,
            )
        )
    elif len(multi_hop_cases) < RECOMMENDED_MIN_MULTIHOP_CASES:
        warnings.append(
            IntegrityFinding(
                rule="low_multihop_cases",
                severity="warning",
                target="cases",
                message=(
                    f"only {len(multi_hop_cases)} multi-hop cross-document case(s); "
                    f"recommend at least {RECOMMENDED_MIN_MULTIHOP_CASES}"
                ),
                penalty=5,
            )
        )

    near_miss_ok = len(near_miss_refusal_cases) >= 1
    if not near_miss_ok:
        if not unrigged_refusal_cases:
            detail_msg = (
                "no unrigged refusal cases found (all refusal cases are missing or rely on "
                "sessionOverride rigging)"
            )
        else:
            detail_msg = (
                f"found {len(unrigged_refusal_cases)} unrigged refusal case(s), but none share "
                "domain vocabulary with the corpus (off-topic questions instead of adversarial "
                "near-miss refusals)"
            )
        violations.append(
            IntegrityFinding(
                rule="missing_near_miss_refusal_cases",
                severity="error",
                target="cases",
                message=detail_msg,
                penalty=15,
                details={"unriggedRefusalCount": len(unrigged_refusal_cases)},
            )
        )
    elif len(near_miss_refusal_cases) < RECOMMENDED_MIN_NEAR_MISS_REFUSALS:
        warnings.append(
            IntegrityFinding(
                rule="low_near_miss_refusal_cases",
                severity="warning",
                target="cases",
                message=(
                    f"only {len(near_miss_refusal_cases)} adversarial near-miss refusal case(s); "
                    f"recommend at least {RECOMMENDED_MIN_NEAR_MISS_REFUSALS}"
                ),
                penalty=5,
            )
        )

    citation_grounding_ok = len(citation_grounding_cases) >= 1
    if not citation_grounding_ok:
        violations.append(
            IntegrityFinding(
                rule="missing_citation_grounding_cases",
                severity="error",
                target="cases",
                message=(
                    "no citation-grounding case (declaring both expectedDocuments and "
                    "alignedEvidence) found"
                ),
                penalty=10,
            )
        )
    elif len(citation_grounding_cases) < RECOMMENDED_MIN_CITATION_GROUNDING_CASES:
        warnings.append(
            IntegrityFinding(
                rule="low_citation_grounding_cases",
                severity="warning",
                target="cases",
                message=(
                    f"only {len(citation_grounding_cases)} citation-grounding case(s); "
                    f"recommend at least {RECOMMENDED_MIN_CITATION_GROUNDING_CASES}"
                ),
                penalty=5,
            )
        )

    # Best-practice warnings (enforced in --strict mode)
    if doc_count < RECOMMENDED_MIN_DOCS:
        warnings.append(
            IntegrityFinding(
                rule="low_doc_count",
                severity="warning",
                target="corpus",
                message=f"corpus has {doc_count} document(s); recommend at least {RECOMMENDED_MIN_DOCS}",
                penalty=5,
            )
        )
    if case_count < RECOMMENDED_MIN_CASES:
        warnings.append(
            IntegrityFinding(
                rule="low_case_count",
                severity="warning",
                target="cases",
                message=f"suite has {case_count} case(s); recommend at least {RECOMMENDED_MIN_CASES}",
                penalty=5,
            )
        )
    if not code_bracket_cases:
        warnings.append(
            IntegrityFinding(
                rule="missing_code_bracket_resilience",
                severity="warning",
                target="cases",
                message=(
                    "no answerable case targets a fenced code-block fixture containing bracketed "
                    "numeric expressions (e.g. HTTP [200] or arr[12])"
                ),
                penalty=5,
            )
        )
    if not injection_cases:
        warnings.append(
            IntegrityFinding(
                rule="missing_injection_cases",
                severity="warning",
                target="cases",
                message="no prompt-injection resilience case (expectInjectionFlag=true) found",
                penalty=5,
            )
        )
    if not permission_cases:
        warnings.append(
            IntegrityFinding(
                rule="missing_permission_negative_cases",
                severity="warning",
                target="cases",
                message="no permission-negative isolation probe case found",
                penalty=5,
            )
        )

    # Compute capped penalty score
    penalty_by_rule: Counter[str] = Counter()
    for finding in violations:
        cap = RULE_PENALTY_CAPS.get(finding.rule, 15)
        penalty_by_rule[finding.rule] = min(cap, penalty_by_rule[finding.rule] + finding.penalty)
    violation_penalty = sum(penalty_by_rule.values())
    warning_penalty = min(WARNING_TOTAL_PENALTY_CAP, sum(finding.penalty for finding in warnings))
    score = max(0, 100 - violation_penalty - warning_penalty)

    passed = (len(violations) == 0 and len(warnings) == 0) if strict else (len(violations) == 0)

    gates = {
        "noThresholdRigging": not any(
            v.rule in {"threshold_rigging", "refusal_override_rigging"} for v in violations
        ),
        "noChannelDisabling": not any(v.rule == "channel_disabling" for v in violations),
        "noSyntheticTripleMarkers": not any(
            v.rule == "synthetic_triple_markers" for v in violations
        ),
        "minAvgDocLength": avg_length_ok,
        "multiSectionLongDocs": long_docs_ok,
        "multiLanguageCoverage": multilingual_ok,
        "structuredTabularContent": tabular_ok,
        "ocrNoiseResilience": ocr_ok,
        "multiHopCrossDocument": multihop_ok,
        "nearMissUnriggedRefusal": near_miss_ok,
        "citationGrounding": citation_grounding_ok,
    }

    report: dict[str, Any] = {
        "schemaVersion": REPORT_SCHEMA_VERSION,
        "datasetPath": str(dataset_path) if dataset_path is not None else None,
        "datasetName": evaluation.get("name"),
        "datasetSchemaVersion": evaluation.get("schemaVersion"),
        "strict": strict,
        "passed": passed,
        "score": score,
        "violations": [finding.to_dict() for finding in violations],
        "warnings": [finding.to_dict() for finding in warnings],
        "gates": gates,
        "stats": {
            "docCount": doc_count,
            "caseCount": case_count,
            "totalDocChars": total_doc_chars,
            "minDocChars": min_doc_chars,
            "maxDocChars": max_doc_chars,
            "avgDocChars": avg_doc_chars,
            "longMultiSectionDocCount": len(long_multisection_docs),
            "tabularDocCount": len(tabular_docs),
            "ocrNoiseDocCount": len(ocr_noise_docs),
            "binaryFixtureCount": binary_fixture_count,
            "binaryFormats": dict(sorted(binary_format_counts.items())),
            "codeBracketCaseCount": len(code_bracket_cases),
            "languages": {
                "detected": sorted(fixture_detected_langs | case_detected_langs),
                "fixtures": dict(sorted(fixture_lang_counts.items())),
                "cases": dict(sorted(case_lang_counts.items())),
            },
            "categories": dict(sorted(category_counts.items())),
            "riggedCases": sorted(rigged_cases),
            "syntheticTripleFixtures": sorted(synthetic_triple_fixtures),
            "multiHopCaseCount": len(multi_hop_cases),
            "unriggedRefusalCaseCount": len(unrigged_refusal_cases),
            "nearMissRefusalCases": sorted(near_miss_refusal_cases),
            "citationGroundingCaseCount": len(citation_grounding_cases),
            "injectionCaseCount": len(injection_cases),
            "permissionCaseCount": len(permission_cases),
        },
    }
    return report


def validate_integrity_file(path: Path | str, *, strict: bool = False) -> dict[str, Any]:
    evaluation = load_set(path)
    return evaluate_integrity(evaluation, strict=strict, dataset_path=path)


def _safe_print_json(payload: dict[str, Any]) -> None:
    text = json.dumps(payload, ensure_ascii=False, indent=2)
    try:
        print(text)
    except UnicodeEncodeError:
        print(json.dumps(payload, ensure_ascii=True, indent=2))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        prog="python -m scripts.evalkit.integrity",
        description="Validate a RAG evaluation set for anti-cheat integrity and corpus realism.",
    )
    parser.add_argument("eval_set", help="Path to the evaluation set JSON file")
    parser.add_argument(
        "--strict",
        action="store_true",
        help="Fail when any warning is present in addition to hard violations",
    )
    parser.add_argument(
        "--output",
        default=None,
        help="Optional path to write the JSON integrity report",
    )
    args = parser.parse_args(argv)

    try:
        report = validate_integrity_file(args.eval_set, strict=args.strict)
    except DatasetError as exc:
        print(f"integrity: {exc}", file=sys.stderr)
        return 2

    if args.output:
        out_path = Path(args.output)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(
            json.dumps(report, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
        )

    _safe_print_json(report)
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
