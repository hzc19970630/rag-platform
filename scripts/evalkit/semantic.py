"""Deterministic bilingual (CJK bigram + Latin token) semantic answer scorer.

Computes two complementary, zero-LLM diagnostic metrics for RAG answers when an
evaluation case declares ``expectedAnswer``:

1. **Answer Semantic F1** (``semanticF1``): multiset token-overlap F1 combining
   normalized Latin/numeric/code tokens with overlapping CJK character bigrams
   (standard SQuAD / CMRC / DuReader deterministic evaluation methodology).
2. **Key-Fact Recall** (``keyFactRecall``): fraction of high-signal verifiable
   facts extracted from ``expectedAnswer`` (numbers, percentages, dates,
   identifiers, endpoints, acronyms, or domain content terms when numeric/code
   facts are sparse) that appear accurately in the candidate answer.
"""

from __future__ import annotations

import re
import unicodedata
from collections import Counter
from dataclasses import dataclass

# Strip standalone citation markers like [1] or [1, 2] without touching
# technical literals like HTTP [503], slots[12], or arr[12].
_STANDALONE_CITATION_RE = re.compile(
    r"(?<![A-Za-z0-9_])(?<!HTTP )(?<!http )\[(\d{1,2}(?:\s*[,，]\s*\d{1,2})*)\]"
)
_MARKDOWN_STYLE_RE = re.compile(r"(?<!\w)_+|_+(?!\w)|[*`~]+")
_THOUSANDS_SEP_RE = re.compile(r"(?<=\d),(?=\d{3}(?:\D|$))")
_CJK_RUN_RE = re.compile(r"[\u4e00-\u9fff\u3400-\u4dbf\u3040-\u30ff\uac00-\ud7af]+")
_LATIN_OR_NUM_RE = re.compile(
    r"(?:\d{4}-\d{1,2}-\d{1,2})"
    r"|(?:/[a-z0-9._-]+(?:/[a-z0-9._-]+)+)"
    r"|(?:[+-]?\d+(?:\.\d+)?%?)"
    r"|(?:[a-z][a-z0-9]*(?:[-_./][a-z0-9]+)*)"
)

# Structured key-fact extractors (run on NFKC-normalized text).
_ISO_DATE_RE = re.compile(r"\b\d{4}-\d{1,2}-\d{1,2}\b")
_ZH_DATE_RE = re.compile(r"\d{4}年\d{1,2}月(?:\d{1,2}日)?")
_API_PATH_RE = re.compile(r"(?:^|[\s(\['\"])(/[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)+)")
_BRACKET_CODE_RE = re.compile(r"\b[A-Za-z][A-Za-z0-9_]*\[\d+\]")
_CODE_IDENT_RE = re.compile(
    r"\b(?:[A-Za-z][A-Za-z0-9]*_[A-Za-z0-9_]+"
    r"|[A-Za-z]{2,}(?:-[A-Za-z0-9]+){1,}"
    r"|[A-Z]{2,}[A-Z0-9]*\d[A-Za-z0-9]*"
    r"|[A-Z]{2,8}"
    r"|[A-Z][a-z]+[A-Z][A-Za-z0-9]*)\b"
)
_NUMERIC_FACT_RE = re.compile(
    r"(?<![A-Za-z0-9_./-])([+-]?\d+(?:\.\d+)?(?:\s*(?:%|ms|s|kw|mb|gb|tb))?)(?![A-Za-z0-9_./-])",
    re.IGNORECASE,
)

_EN_STOPWORDS = frozenset({
    "a", "an", "and", "are", "as", "at", "be", "been", "being", "but", "by",
    "can", "could", "did", "do", "does", "for", "from", "had", "has", "have",
    "if", "in", "into", "is", "it", "its", "may", "might", "must", "of", "on",
    "or", "per", "shall", "should", "so", "than", "that", "the", "their",
    "them", "then", "there", "these", "they", "this", "those", "to", "under",
    "was", "were", "what", "when", "where", "which", "while", "who", "why",
    "will", "with", "would",
})

_ZH_STOP_CHARS = frozenset({
    "的", "了", "和", "是", "在", "与", "及", "为", "之", "其", "于", "将",
    "对", "把", "被", "而", "但", "或", "且", "等", "个", "中", "上", "下",
})

_ZH_STOP_BIGRAMS = frozenset({
    "以及", "分别", "可以", "需要", "如果", "根据", "以下", "以上", "相关",
    "进行", "提供", "包括", "所有", "其他", "其中", "对于", "关于", "已经",
})

_GENERIC_ACRONYM_SKIP = frozenset({
    "NO", "YES", "OK", "OR", "IN", "ON", "AT", "TO", "BY", "OF", "AN", "AS",
    "IS", "IT", "IF", "BE", "DO", "SO", "UP", "US", "WE", "HE", "ME", "MY",
})


@dataclass(frozen=True)
class SemanticScore:
    semantic_f1: float
    precision: float
    recall: float
    key_fact_recall: float
    matched_key_facts: tuple[str, ...]
    missing_key_facts: tuple[str, ...]

    @property
    def key_fact_count(self) -> int:
        return len(self.matched_key_facts) + len(self.missing_key_facts)

    def to_dict(self) -> dict:
        return {
            "semanticF1": self.semantic_f1,
            "semanticPrecision": self.precision,
            "semanticRecall": self.recall,
            "keyFactRecall": self.key_fact_recall,
            "matchedKeyFacts": list(self.matched_key_facts),
            "missingKeyFacts": list(self.missing_key_facts),
            "keyFactCount": self.key_fact_count,
        }


def normalize_answer_text(text: str) -> str:
    """Normalizes Markdown, Unicode width, citation markers, and numeric commas."""
    if not text:
        return ""
    norm = unicodedata.normalize("NFKC", text)
    norm = _STANDALONE_CITATION_RE.sub(" ", norm)
    norm = _MARKDOWN_STYLE_RE.sub("", norm)
    norm = _THOUSANDS_SEP_RE.sub("", norm)
    return " ".join(norm.split()).strip()


def _canonicalize_number(token: str) -> str:
    """Canonicalizes numeric literals (+20.0% -> 20%, 12.84 -> 12.84, -5.6% -> -5.6%)."""
    raw = token.strip().lower().replace(" ", "")
    if not raw:
        return raw
    neg = raw.startswith("-")
    if raw[0] in "+-":
        raw = raw[1:]
    suffix = ""
    m = re.match(r"^(\d+(?:\.\d+)?)(.*)$", raw)
    if not m:
        return token.strip().lower()
    num_part, suffix = m.group(1), m.group(2)
    if "." in num_part:
        num_part = num_part.rstrip("0").rstrip(".")
    if not num_part:
        num_part = "0"
    prefix = "-" if neg and num_part != "0" else ""
    return f"{prefix}{num_part}{suffix}"


def tokenize_bilingual(text: str) -> list[str]:
    """Tokenizes mixed CJK + Latin/numeric/code text into comparable units.

    - Latin words, numbers, identifiers, and paths become lowercased tokens
      (with English stopwords dropped and numeric formatting canonicalized).
    - Contiguous CJK runs emit overlapping 2-character bigrams (or a single
      character for 1-character non-stopword runs like units 元/晚/年/天).
    """
    norm = normalize_answer_text(text)
    if not norm:
        return []
    lowered = norm.lower()
    tokens: list[str] = []

    for match in _LATIN_OR_NUM_RE.finditer(lowered):
        tok = match.group(0).strip("._-")
        if not tok:
            continue
        if tok in _EN_STOPWORDS:
            continue
        if re.fullmatch(r"[+-]?\d+(?:\.\d+)?%?", tok):
            tok = _canonicalize_number(tok)
        tokens.append(tok)

    for run in _CJK_RUN_RE.findall(norm):
        if len(run) == 1:
            if run not in _ZH_STOP_CHARS:
                tokens.append(run)
            continue
        emitted = False
        for i in range(len(run) - 1):
            bg = run[i : i + 2]
            if bg in _ZH_STOP_BIGRAMS:
                continue
            tokens.append(bg)
            emitted = True
        if not emitted:
            tokens.append(run)

    return tokens


def score_semantic_f1(predicted: str, reference: str) -> tuple[float, float, float]:
    """Computes bilingual token-bag (F1, precision, recall) rounded to 4 decimals."""
    pred_tokens = tokenize_bilingual(predicted)
    ref_tokens = tokenize_bilingual(reference)
    if not pred_tokens and not ref_tokens:
        return 1.0, 1.0, 1.0
    if not pred_tokens or not ref_tokens:
        return 0.0, 0.0, 0.0

    pred_counts = Counter(pred_tokens)
    ref_counts = Counter(ref_tokens)
    overlap = sum((pred_counts & ref_counts).values())
    if overlap == 0:
        return 0.0, 0.0, 0.0

    precision = overlap / len(pred_tokens)
    recall = overlap / len(ref_tokens)
    f1 = (2.0 * precision * recall) / (precision + recall)
    return round(f1, 4), round(precision, 4), round(recall, 4)


def extract_key_facts(
    expected_answer: str,
    aligned_evidence: list[str] | None = None,
) -> list[str]:
    """Extracts deduplicated, verifiable key facts from expectedAnswer.

    Priority tiers:
      1. Dates, API/file paths, bracketed code tokens (e.g. slots[12]),
         technical identifiers/acronyms (e.g. svc-audit-relay, SIAC, WORM),
         and numeric/percentage/unit literals.
      2. When fewer than 3 structured facts exist (e.g. pure policy/conceptual
         answers), augments with distinct high-signal Latin content words and
         CJK domain bigrams so recall remains informative.
    """
    norm = normalize_answer_text(expected_answer)
    if not norm:
        return []

    facts: list[str] = []
    seen: set[str] = set()
    covered_spans: list[tuple[int, int]] = []

    def overlaps_covered(start: int, end: int) -> bool:
        return any(not (end <= s or start >= e) for s, e in covered_spans)

    def add_fact(raw: str, key: str | None = None) -> None:
        cleaned = raw.strip()
        if not cleaned:
            return
        dedupe_key = (key if key is not None else cleaned).lower()
        if not dedupe_key or dedupe_key in seen:
            return
        seen.add(dedupe_key)
        facts.append(cleaned)

    # 1. Dates (ISO & Chinese YYYY年M月D日).
    for pattern in (_ISO_DATE_RE, _ZH_DATE_RE):
        for m in pattern.finditer(norm):
            covered_spans.append(m.span())
            add_fact(m.group(0))

    # 2. API paths (strip sentence-ending punctuation).
    for m in _API_PATH_RE.finditer(norm):
        raw_path = m.group(1).rstrip(".,;:!?)'\"")
        if not raw_path or raw_path.count("/") < 2:
            continue
        start = m.start(1)
        covered_spans.append((start, start + len(raw_path)))
        add_fact(raw_path)

    # 3. Bracketed technical symbols (slots[12], retry_backoff_ms[3]).
    for m in _BRACKET_CODE_RE.finditer(norm):
        covered_spans.append(m.span())
        add_fact(m.group(0))

    # 4. Identifiers, hyphenated codes, acronyms, CamelCase terms.
    for m in _CODE_IDENT_RE.finditer(norm):
        if overlaps_covered(*m.span()):
            continue
        tok = m.group(0)
        if tok.upper() in _GENERIC_ACRONYM_SKIP:
            continue
        covered_spans.append(m.span())
        add_fact(tok)

    # 5. Numeric values, percentages, and unit measurements not already part of a date/code.
    for m in _NUMERIC_FACT_RE.finditer(norm):
        if overlaps_covered(*m.span(1)):
            continue
        raw_num = m.group(1).strip()
        canon = _canonicalize_number(raw_num)
        covered_spans.append(m.span(1))
        add_fact(canon, key=f"num:{canon}")

    # 6. Fallback content terms for conceptual/policy answers with fewer than 2 structured facts.
    if len(facts) < 2:
        existing_lower = [f.lower() for f in facts]
        for tok in tokenize_bilingual(norm):
            if len(tok) < 2:
                continue
            if re.fullmatch(r"[+-]?\d+(?:\.\d+)?%?", tok):
                continue
            if tok.isascii() and len(tok) < 4 and not any(ch.isdigit() for ch in tok):
                continue
            if any(tok in existing for existing in existing_lower):
                continue
            add_fact(tok)
            if len(facts) >= 8:
                break

    # Optional aligned_evidence is accepted for API compatibility; facts stay
    # anchored strictly to expected_answer so scoring measures answer fidelity.
    _ = aligned_evidence
    return facts


def _fact_matches_prediction(fact: str, pred_norm: str, pred_lower: str, pred_nums: set[str]) -> bool:
    """Checks whether a single extracted key fact is accurately present in prediction."""
    # Numeric / unit / percentage fact: match canonical numeric representation
    # with strict sign preservation and standalone digit boundaries.
    if re.fullmatch(r"[+-]?\d+(?:\.\d+)?(?:%|ms|s|kw|mb|gb|tb)?", fact, re.IGNORECASE):
        canon = _canonicalize_number(fact)
        if canon in pred_nums:
            return True
        # Also allow bare numeric core when unit wording differs (e.g. "120 ms" vs "120ms").
        m = re.match(r"^(-?\d+(?:\.\d+)?)([a-z%]+)$", canon)
        if m:
            num_core, unit = m.group(1), m.group(2)
            pattern = rf"(?<![0-9.-]){re.escape(num_core)}(?:\.0+)?\s*{re.escape(unit)}(?![A-Za-z0-9])"
            if re.search(pattern, pred_lower):
                return True
        return False

    # Chinese date (e.g. 2028年8月15日): tolerate optional spaces or ISO form 2028-08-15.
    zh_date = re.fullmatch(r"(\d{4})年(\d{1,2})月(?:(\d{1,2})日)?", fact)
    if zh_date:
        y, mo, day = zh_date.group(1), int(zh_date.group(2)), zh_date.group(3)
        if day is not None:
            d = int(day)
            if re.search(rf"{y}\s*年\s*0?{mo}\s*月\s*0?{d}\s*日", pred_norm):
                return True
            if f"{y}-{mo:02d}-{d:02d}" in pred_norm:
                return True
            return False
        if re.search(rf"{y}\s*年\s*0?{mo}\s*月", pred_norm):
            return True
        if f"{y}-{mo:02d}" in pred_norm:
            return True
        return False

    # ASCII identifier/word/path: use boundary-safe case-insensitive match.
    fact_lower = fact.lower()
    if fact_lower.isascii():
        pattern = rf"(?<![A-Za-z0-9_]){re.escape(fact_lower)}(?![A-Za-z0-9_])"
        return re.search(pattern, pred_lower) is not None

    # CJK phrase/bigram: direct normalized substring match.
    return fact_lower in pred_lower


def _extract_prediction_numbers(pred_norm: str) -> set[str]:
    nums: set[str] = set()
    for m in _NUMERIC_FACT_RE.finditer(pred_norm):
        raw = m.group(1).strip()
        canon = _canonicalize_number(raw)
        nums.add(canon)
        # Also record signed numeric core when followed by a unit suffix (except '%',
        # so "20%" does not falsely satisfy a non-percentage "20" unless needed,
        # while "20.0%" and "20%" both canonicalize to "20%").
        unit_match = re.match(r"^(-?\d+(?:\.\d+)?)([a-z]+)$", canon)
        if unit_match:
            nums.add(unit_match.group(1))
    # Also handle numbers embedded in CJK text like "900元/晚", "5晚", "15天", "94.6分", "300秒", "120ms".
    for m in re.finditer(r"(?<![A-Za-z0-9_.-])([+-]?\d+(?:\.\d+)?)(%?)", pred_norm):
        nums.add(_canonicalize_number(m.group(1) + m.group(2)))
        if m.group(2) == "%":
            nums.add(_canonicalize_number(m.group(1) + "%"))
    return nums


def score_key_fact_recall(
    predicted: str,
    expected_answer: str,
    aligned_evidence: list[str] | None = None,
) -> tuple[float, list[str], list[str]]:
    """Computes fraction of key facts from expected_answer present in predicted."""
    facts = extract_key_facts(expected_answer, aligned_evidence)
    if not facts:
        return (1.0 if not normalize_answer_text(predicted) else 0.0), [], []

    pred_norm = normalize_answer_text(predicted)
    if not pred_norm:
        return 0.0, [], facts
    pred_lower = pred_norm.lower()
    pred_nums = _extract_prediction_numbers(pred_norm)

    matched: list[str] = []
    missing: list[str] = []
    for fact in facts:
        if _fact_matches_prediction(fact, pred_norm, pred_lower, pred_nums):
            matched.append(fact)
        else:
            missing.append(fact)

    recall = round(len(matched) / len(facts), 4)
    return recall, matched, missing


def score_answer(
    predicted: str,
    expected_answer: str,
    aligned_evidence: list[str] | None = None,
) -> dict:
    """Computes both Answer Semantic F1 and Key-Fact Recall as a JSON-ready dict."""
    f1, precision, recall = score_semantic_f1(predicted, expected_answer)
    kf_recall, matched, missing = score_key_fact_recall(
        predicted, expected_answer, aligned_evidence
    )
    return SemanticScore(
        semantic_f1=f1,
        precision=precision,
        recall=recall,
        key_fact_recall=kf_recall,
        matched_key_facts=tuple(matched),
        missing_key_facts=tuple(missing),
    ).to_dict()
