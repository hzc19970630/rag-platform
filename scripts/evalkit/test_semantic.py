#!/usr/bin/env python3
"""Unit tests for the bilingual semantic answer scorer and m3_eval integration."""

from __future__ import annotations

import copy
import sys
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(REPO_ROOT) not in sys.path:
    sys.path.insert(0, str(REPO_ROOT))
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import m3_eval  # noqa: E402
from scripts.evalkit import dataset as eval_dataset  # noqa: E402
from scripts.evalkit import semantic  # noqa: E402

REALISTIC_SET = REPO_ROOT / "tests" / "eval" / "realistic" / "eval_set.json"


class SemanticTokenizerTests(unittest.TestCase):
    def test_normalizes_citations_without_corrupting_code_brackets(self) -> None:
        text = "Gateway returns **HTTP [503]** after `slots[12]` and `retry_backoff_ms[3]` or __citation_rejected__ fills [1] [2, 3]."
        norm = semantic.normalize_answer_text(text)
        self.assertIn("HTTP [503]", norm)
        self.assertIn("slots[12]", norm)
        self.assertIn("retry_backoff_ms[3]", norm)
        self.assertIn("citation_rejected", norm)
        self.assertNotIn("[1]", norm)
        self.assertNotIn("[2, 3]", norm)

    def test_normalizes_thousands_separators_and_fullwidth_chars(self) -> None:
        norm = semantic.normalize_answer_text("上限为 １,１７０ 元/晚，５０,０００ 份文档。")
        self.assertIn("1170", norm)
        self.assertIn("50000", norm)

    def test_bilingual_tokenization_combines_latin_and_cjk_bigrams(self) -> None:
        tokens = semantic.tokenize_bilingual("PostgreSQL 数据库检索 26.5%")
        self.assertIn("postgresql", tokens)
        self.assertIn("26.5%", tokens)
        self.assertIn("数据", tokens)
        self.assertIn("据库", tokens)
        self.assertIn("库检", tokens)
        self.assertIn("检索", tokens)


class SemanticScoringTests(unittest.TestCase):
    def test_exact_match_and_empty_boundaries(self) -> None:
        self.assertEqual(semantic.score_semantic_f1("", ""), (1.0, 1.0, 1.0))
        self.assertEqual(semantic.score_semantic_f1("hello", ""), (0.0, 0.0, 0.0))
        self.assertEqual(semantic.score_semantic_f1("", "hello"), (0.0, 0.0, 0.0))

        expected = "2025年Q3总营收 12.84 亿元人民币，同比增长 26.5%，NDR 为 118.4%。"
        scored = semantic.score_answer(expected, expected)
        self.assertEqual(scored["semanticF1"], 1.0)
        self.assertEqual(scored["keyFactRecall"], 1.0)
        self.assertEqual(scored["missingKeyFacts"], [])

    def test_number_equivalence_sign_sensitivity_and_boundaries(self) -> None:
        expected = "上海正常上限 900 元/晚，上浮 30% 至 1,170 元/晚，最长 5 晚，同比 +20.0%，负增长 -5.6%。"
        good_pred = "正常上限900元/晚 [1]，临时上浮30%到1170元/晚，最多连续5晚，增速20%，咨询服务-5.6% [2]。"
        good_score = semantic.score_answer(good_pred, expected)
        self.assertEqual(good_score["keyFactRecall"], 1.0, msg=good_score)

        # Positive 5.6% must NOT match negative -5.6%, and "15" / "2025" must NOT match standalone "5".
        wrong_pred = "正常上限 900 元/晚，2025 年 15 晚，增长 +5.6%。"
        wrong_score = semantic.score_answer(wrong_pred, expected)
        self.assertIn("-5.6%", wrong_score["missingKeyFacts"])
        self.assertIn("5", wrong_score["missingKeyFacts"])
        self.assertIn("1170", wrong_score["missingKeyFacts"])
        self.assertLess(wrong_score["keyFactRecall"], 0.5)

    def test_code_paths_and_identifiers_key_fact_recall(self) -> None:
        expected = (
            "Sunset date is 2025-12-31, replaced by /api/v2/search/hybrid; "
            "broadcasts to svc-audit-relay with citation_rejected on invalid prose."
        )
        pred = (
            "The endpoint retires on 2025-12-31 [1] in favor of /api/v2/search/hybrid. "
            "Events route to svc-audit-relay and bad refs trigger citation_rejected [2]."
        )
        scored = semantic.score_answer(pred, expected)
        self.assertEqual(scored["keyFactRecall"], 1.0, msg=scored)
        self.assertGreaterEqual(scored["semanticF1"], 0.30)
        self.assertNotIn("/api/v2/search/hybrid.", scored["matchedKeyFacts"])
        self.assertIn("/api/v2/search/hybrid", scored["matchedKeyFacts"])

        closer = (
            "Sunset date is 2025-12-31 [1], replaced by /api/v2/search/hybrid; "
            "broadcasts to svc-audit-relay with citation_rejected [2]."
        )
        closer_score = semantic.score_answer(closer, expected)
        self.assertEqual(closer_score["keyFactRecall"], 1.0)
        self.assertGreater(closer_score["semanticF1"], 0.80)

    def test_conceptual_answer_uses_content_fact_fallback(self) -> None:
        expected = (
            "No: Viewers are strictly read-only and cannot upload documents or manage members, "
            "and Support engineers never modify customer IAM/RBAC rules."
        )
        good_pred = (
            "A Viewer is strictly read-only and cannot upload documents or manage members [1]. "
            "Support engineers never modify IAM or RBAC policies [2]."
        )
        unrelated_pred = "Quarterly revenue grew across financial and manufacturing sectors."

        good = semantic.score_answer(good_pred, expected)
        bad = semantic.score_answer(unrelated_pred, expected)
        self.assertGreater(good["keyFactCount"], 0)
        self.assertGreater(good["keyFactRecall"], 0.75)
        self.assertGreater(good["semanticF1"], 0.65)
        self.assertEqual(bad["keyFactRecall"], 0.0)
        self.assertEqual(bad["semanticF1"], 0.0)

    def test_all_realistic_suite_expected_answers_self_score_perfectly(self) -> None:
        evaluation = eval_dataset.load_set(REALISTIC_SET)
        expected_cases = [c for c in evaluation["cases"] if c.get("expectedAnswer")]
        self.assertGreaterEqual(len(expected_cases), 20)

        unrelated = "Unrelated placeholder sentence mentioning weather in Antarctica."
        for case in expected_cases:
            exp = case["expectedAnswer"]
            self_score = semantic.score_answer(exp, exp, case.get("alignedEvidence"))
            self.assertGreater(self_score["keyFactCount"], 0, msg=f"{case['id']} extracted 0 key facts")
            self.assertEqual(self_score["semanticF1"], 1.0, msg=f"{case['id']}: {self_score}")
            self.assertEqual(self_score["keyFactRecall"], 1.0, msg=f"{case['id']}: {self_score}")

            bad_score = semantic.score_answer(unrelated, exp, case.get("alignedEvidence"))
            self.assertLess(bad_score["semanticF1"], 0.15, msg=f"{case['id']}: {bad_score}")
            self.assertLess(bad_score["keyFactRecall"], 0.15, msg=f"{case['id']}: {bad_score}")


class M3EvalSemanticCompatibilityTests(unittest.TestCase):
    def test_m3_validate_set_accepts_realistic_and_rejects_blank_expected_answer(self) -> None:
        realistic = eval_dataset.load_set(REALISTIC_SET)
        self.assertEqual(m3_eval.validate_set(realistic), [])

        tampered = copy.deepcopy(realistic)
        first_expected = next(c for c in tampered["cases"] if c.get("expectedAnswer"))
        first_expected["expectedAnswer"] = "   "
        errors = m3_eval.validate_set(tampered)
        self.assertTrue(any("expectedAnswer must be a non-empty string" in e for e in errors))

    def test_m3_validate_set_remains_compatible_with_legacy_set_without_expected_answer(self) -> None:
        legacy = eval_dataset.load_set(m3_eval.EVAL_SET)
        self.assertEqual(m3_eval.validate_set(legacy), [])


if __name__ == "__main__":
    unittest.main()
