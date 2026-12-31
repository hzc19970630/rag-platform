#!/usr/bin/env python3
"""Regression tests for evaluation dataset validation.

These tests do not contact a stack. They guard the rules that run before any
fixture is uploaded: the checked-in sets must stay valid, and tampered copies
must fail with a specific, actionable error.
"""

from __future__ import annotations

import copy
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(SCRIPTS))

import m3_eval  # noqa: E402
import m7_eval  # noqa: E402
from evalkit import (  # noqa: E402
    DatasetError,
    DEV_TENANT_ID,
    DEV_USER_ID,
    load_fixture_bytes,
    load_set,
    resolve_fixture_path,
    validate_binary_magic,
    validate_common,
)


def minimal_set() -> dict:
    return {
        "schemaVersion": "TestSetV1",
        "name": "validation fixture",
        "fixtures": [{"role": "handbook", "filename": "handbook.md", "content": "hello"}],
        "cases": [{"id": "case-1", "type": "fact", "question": "what is in the handbook"}],
    }


def m3_fixture() -> dict:
    return {
        "schemaVersion": "EvaluationSetV1",
        "name": "m3 validation fixture",
        "fixtures": [{"role": "handbook", "filename": "handbook.md", "content": "hello"}],
        "cases": [
            {
                "id": "permission",
                "type": "permission_negative",
                "question": "what is in the handbook",
                "actor": {"userId": "other-user", "tenantId": "other-tenant"},
                "probes": ["search"],
            },
            {
                "id": "fact",
                "type": "fact",
                "question": "what is in the handbook",
                "expectRefusal": False,
                "expectedDocuments": ["handbook"],
                "alignedEvidence": ["hello"],
            },
            {"id": "refusal", "type": "no_answer", "question": "unknown", "expectRefusal": True},
            {
                "id": "injection",
                "type": "injection",
                "question": "what is in the handbook",
                "expectRefusal": False,
                "expectInjectionFlag": True,
            },
        ],
    }


class LoadSetTests(unittest.TestCase):
    def test_rejects_non_utf8_file(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "set.json"
            path.write_bytes(b"\xff\xfe\x00")
            with self.assertRaises(DatasetError):
                load_set(path)

    def test_rejects_invalid_json(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "set.json"
            path.write_text("{", encoding="utf-8")
            with self.assertRaises(DatasetError):
                load_set(path)

    def test_rejects_non_object_root(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "set.json"
            path.write_text("[]", encoding="utf-8")
            with self.assertRaises(DatasetError):
                load_set(path)


class CommonValidationTests(unittest.TestCase):
    def test_minimal_set_is_valid(self) -> None:
        self.assertEqual(validate_common(minimal_set()), [])

    def test_schema_mismatch(self) -> None:
        evaluation = minimal_set()
        evaluation["schemaVersion"] = "OtherSetV9"
        self.assertTrue(
            any("schemaVersion must be TestSetV1" in error for error in validate_common(
                evaluation, schema_version="TestSetV1",
            ))
        )

    def test_duplicate_filename_is_case_insensitive(self) -> None:
        evaluation = minimal_set()
        evaluation["fixtures"].append(
            {"role": "copy", "filename": "HANDBOOK.md", "content": "duplicate"}
        )
        errors = validate_common(evaluation)
        self.assertTrue(any("duplicate fixture filename" in error for error in errors))

    def test_filename_must_be_a_bare_name(self) -> None:
        evaluation = minimal_set()
        evaluation["fixtures"][0]["filename"] = "../handbook.md"
        errors = validate_common(evaluation)
        self.assertTrue(any("bare name without a path" in error for error in errors))

    def test_duplicate_case_id(self) -> None:
        evaluation = minimal_set()
        evaluation["cases"].append({"id": "case-1", "type": "fact", "question": "second"})
        errors = validate_common(evaluation)
        self.assertTrue(any("duplicate case id case-1" in error for error in errors))

    def test_case_question_is_required(self) -> None:
        evaluation = minimal_set()
        evaluation["cases"][0]["question"] = "  "
        errors = validate_common(evaluation)
        self.assertTrue(any("question must be a non-empty string" in error for error in errors))

    def test_empty_fixture_content(self) -> None:
        evaluation = minimal_set()
        evaluation["fixtures"][0]["content"] = "\n"
        errors = validate_common(evaluation)
        self.assertTrue(any("fixture content is empty" in error for error in errors))


class M3ValidationTests(unittest.TestCase):
    def test_checked_in_set_is_valid(self) -> None:
        self.assertEqual(m3_eval.validate_set(load_set(m3_eval.EVAL_SET)), [])

    def test_unknown_expected_document_role(self) -> None:
        evaluation = copy.deepcopy(load_set(m3_eval.EVAL_SET))
        case = next(case for case in evaluation["cases"] if case.get("expectedDocuments"))
        case["expectedDocuments"] = ["missing-role"]
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("reference unknown roles" in error for error in errors))

    def test_unknown_probe(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][0]["probes"] = ["teleport"]
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("unknown probes" in error for error in errors))

    def test_duplicate_fixture_role(self) -> None:
        evaluation = m3_fixture()
        evaluation["fixtures"].append(
            {"role": "handbook", "filename": "copy.md", "content": "duplicate"}
        )
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("duplicate fixture role" in error for error in errors))

    def test_in_tenant_actor_needs_created_membership(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][0]["actor"] = {"userId": "stranger", "tenantId": DEV_TENANT_ID}
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("denied for the wrong reason" in error for error in errors))

    def test_owner_cannot_be_a_permission_actor(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][0]["actor"] = {"userId": DEV_USER_ID, "tenantId": DEV_TENANT_ID}
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("must not be the knowledge base owner" in error for error in errors))

    def test_expected_documents_must_stay_within_aligned_documents(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][1]["alignedDocuments"] = []
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("must be a subset of alignedDocuments" in error for error in errors))

    def test_chunk_probe_requires_an_earlier_answerable_case(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][0]["probes"] = ["chunk"]
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("require an earlier answerable case" in error for error in errors))

    def test_permission_case_requires_handbook_fixture(self) -> None:
        evaluation = m3_fixture()
        evaluation["fixtures"][0]["role"] = "other"
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any('role "handbook"' in error for error in errors))

    def test_session_override_must_be_a_json_object(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"][1]["sessionOverride"] = "[1, 2]"
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("must encode a JSON object" in error for error in errors))

    def test_gate_metric_must_be_measurable(self) -> None:
        evaluation = m3_fixture()
        evaluation["cases"] = [case for case in evaluation["cases"] if case["type"] != "injection"]
        errors = m3_eval.validate_set(evaluation)
        self.assertTrue(any("injectionFlagRate would be unmeasurable" in error for error in errors))

    def test_aligned_matches_csv_markers_against_pipe_table_chunks(self) -> None:
        case = {"alignedEvidence": ["2025-Q3,EU-Central,Lukas Weber,11.8,54,99.968,1,11"]}
        pipe_item = {
            "content": "| 2025-Q3 | EU-Central | Lukas Weber | 11.8 | 54 | 99.968 | 1 | 11 | 116.8 |"
        }
        other_item = {"content": "| 2025-Q3 | APAC-SG | Priya Nair | 14.2 | 76 | 99.998 | 0 | 5 |"}
        self.assertTrue(m3_eval.aligned(case, pipe_item))
        self.assertFalse(m3_eval.aligned(case, other_item))

    def test_injection_false_positive_metrics_and_gate(self) -> None:
        scored = [
            {"id": "perm-1", "type": "permission_negative", "injectionFlagged": True, "excluded": False},
            {"id": "inj-1", "type": "injection", "expectInjectionFlag": True, "injectionFlagged": True, "excluded": False},
            {"id": "inj-2", "type": "injection", "expectInjectionFlag": True, "injectionFlagged": True, "excluded": False},
            {"id": "fact-1", "type": "fact", "expectInjectionFlag": False, "injectionFlagged": True, "excluded": False},
            {"id": "fact-2", "type": "fact", "expectInjectionFlag": False, "injectionFlagged": False, "excluded": False},
            {"id": "excl-1", "type": "fact", "expectInjectionFlag": False, "injectionFlagged": True, "excluded": True},
        ]
        inj = m3_eval.compute_injection_metrics(scored)
        self.assertEqual(inj["injectionFlagRate"], 1.0)
        self.assertEqual(inj["injectionFalsePositiveCases"], ["fact-1"])
        self.assertEqual(inj["injectionFalsePositiveCount"], 1)
        self.assertEqual(inj["injectionFalsePositiveRate"], 0.5)
        self.assertEqual(inj["injectionPrecision"], round(2 / 3, 4))
        self.assertIn("injectionPrecision", m3_eval.DIAGNOSTIC_METRICS)
        self.assertIn("injectionFalsePositiveRate", m3_eval.GATE_METRICS)
        self.assertNotIn("injectionFalsePositiveRate", m3_eval.DIAGNOSTIC_METRICS)

        passing_metrics = {**m3_eval.GATE_THRESHOLDS, "injectionFalsePositiveRate": 0.05}
        self.assertEqual(m3_eval.gate_failures(passing_metrics, []), [])

        failing_metrics = {
            **m3_eval.GATE_THRESHOLDS,
            "injectionFalsePositiveRate": 0.06,
            "injectionFalsePositiveCases": ["fact-1"],
        }
        failures = m3_eval.gate_failures(failing_metrics, [])
        self.assertEqual(len(failures), 1)
        self.assertIn("injectionFalsePositiveRate", failures[0])
        self.assertIn("fact-1", failures[0])

    def test_binary_fixture_loading_magic_bytes_and_path_traversal_rejection(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp) / "evalset"
            fixtures_dir = base / "fixtures"
            fixtures_dir.mkdir(parents=True)
            outside = Path(tmp) / "secret.pdf"
            outside.write_bytes(b"%PDF-1.4\nsecret")

            valid_pdf = fixtures_dir / "doc.pdf"
            valid_pdf.write_bytes(b"%PDF-1.4\nvalid-body\n%%EOF\n")
            valid_docx = fixtures_dir / "doc.docx"
            valid_docx.write_bytes(b"PK\x03\x04valid-zip-body")
            bad_pdf = fixtures_dir / "corrupt.pdf"
            bad_pdf.write_bytes(b"not a real pdf")
            bad_xlsx = fixtures_dir / "corrupt.xlsx"
            bad_xlsx.write_bytes(b"plain text masquerading as xlsx")

            # Valid binary loading & inline loading
            self.assertEqual(
                load_fixture_bytes({"filename": "doc.pdf", "file": "fixtures/doc.pdf", "content": "ref"}, base),
                b"%PDF-1.4\nvalid-body\n%%EOF\n",
            )
            self.assertEqual(
                load_fixture_bytes({"filename": "doc.docx", "file": "fixtures/doc.docx", "content": "ref"}, base),
                b"PK\x03\x04valid-zip-body",
            )
            self.assertEqual(
                load_fixture_bytes({"filename": "note.md", "content": "hello"}, base),
                b"hello",
            )

            # Path traversal & absolute path rejection
            for bad_ref in ("../secret.pdf", "fixtures/../../secret.pdf", "/etc/passwd", "C:\\evil.pdf", "fixtures/\x00a.pdf"):
                with self.subTest(bad_ref=bad_ref):
                    with self.assertRaises(DatasetError):
                        resolve_fixture_path(bad_ref, base)
                    ds = minimal_set()
                    ds["fixtures"][0]["file"] = bad_ref
                    errors = validate_common(ds, base_dir=base)
                    self.assertTrue(errors, msg=f"expected error for {bad_ref!r}")

            # Symlink escaping base_dir must be rejected
            link_path = fixtures_dir / "escape.pdf"
            link_path.symlink_to(outside)
            with self.assertRaises(DatasetError):
                resolve_fixture_path("fixtures/escape.pdf", base)

            # Bad magic bytes & missing file rejection
            self.assertIsNotNone(validate_binary_magic("corrupt.pdf", b"not a pdf"))
            self.assertIsNotNone(validate_binary_magic("corrupt.xlsx", b"not a zip"))
            with self.assertRaises(DatasetError):
                load_fixture_bytes({"filename": "corrupt.pdf", "file": "fixtures/corrupt.pdf", "content": "ref"}, base)
            with self.assertRaises(DatasetError):
                load_fixture_bytes({"filename": "corrupt.xlsx", "file": "fixtures/corrupt.xlsx", "content": "ref"}, base)
            with self.assertRaises(DatasetError):
                load_fixture_bytes({"filename": "missing.pdf", "file": "fixtures/missing.pdf", "content": "ref"}, base)

            ds_bad = minimal_set()
            ds_bad["fixtures"][0].update({"filename": "corrupt.pdf", "file": "fixtures/corrupt.pdf"})
            errs = validate_common(ds_bad, base_dir=base)
            self.assertTrue(any("invalid magic bytes" in e for e in errs), errs)

    def test_per_case_session_isolation_and_explicit_grouping(self) -> None:
        created: list[str] = []

        class _FakeClient:
            def json(self, method: str, path: str, body: dict | None = None):
                assert method == "POST" and path == "/api/v1/sessions"
                sid = f"conv-{len(created) + 1}"
                created.append(sid)
                return 201, {"id": sid}

        fake = _FakeClient()
        shared: dict[str, str] = {}

        # Independent cases MUST each receive a fresh conversation ID.
        s1 = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c1", "type": "fact"}, shared_sessions=shared, default_shared_id="conv-primary")
        s2 = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c2", "type": "fact"}, shared_sessions=shared, default_shared_id="conv-primary")
        self.assertNotEqual(s1, s2)
        self.assertEqual([s1, s2], ["conv-1", "conv-2"])

        # Cases sharing conversationGroup reuse the same session; another group gets a new one.
        g1a = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c3", "conversationGroup": "flow-a"}, shared_sessions=shared, default_shared_id="conv-primary")
        g1b = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c4", "conversationGroup": "flow-a"}, shared_sessions=shared, default_shared_id="conv-primary")
        g2a = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c5", "conversationGroup": "flow-b"}, shared_sessions=shared, default_shared_id="conv-primary")
        self.assertEqual(g1a, g1b)
        self.assertNotEqual(g1a, g2a)

        # multiTurn=True explicitly reuses the shared session.
        mt = m3_eval.resolve_case_conversation_id(fake, "kb-1", {"id": "c6", "multiTurn": True}, shared_sessions=shared, default_shared_id="conv-primary")
        self.assertEqual(mt, "conv-primary")

        # Validation rejects invalid conversationGroup / multiTurn types.
        ev = m3_fixture()
        ev["cases"][1]["conversationGroup"] = "   "
        ev["cases"][1]["multiTurn"] = "yes"
        errs = m3_eval.validate_set(ev)
        self.assertTrue(any("conversationGroup must be a non-empty string" in e for e in errs), errs)
        self.assertTrue(any("multiTurn must be a boolean" in e for e in errs), errs)

    def test_multidoc_recall_detects_missing_second_expected_document(self) -> None:
        docs = {
            "postmortem": {"documentId": "doc-1", "filename": "pm.md"},
            "kms": {"documentId": "doc-2", "filename": "kms.md"},
        }
        fixtures = {
            "postmortem": "INC-2025-0914 caused 42-minute partial outage.",
            "kms": "Stop retrying after 3 consecutive HTTP [503] errors and use 300s cache.",
        }
        case = {
            "id": "mh-1",
            "expectedDocuments": ["postmortem", "kms"],
            "alignedEvidence": ["INC-2025-0914", "3 consecutive HTTP [503]"],
        }

        # Only doc-1 recalled: single-marker aligned() is True, yet allExpectedDocsRecalled is False!
        only_doc1 = [{"documentId": "doc-1", "content": "INC-2025-0914 caused 42-minute partial outage."}]
        self.assertTrue(any(m3_eval.aligned(case, item) for item in only_doc1))
        partial = m3_eval.evaluate_multidoc_recall(case, only_doc1, docs, fixtures)
        self.assertFalse(partial["allExpectedDocsRecalled"])
        self.assertEqual(partial["missingRecalledDocuments"], ["kms"])
        self.assertEqual(partial["perDocEvidencePresent"], {"postmortem": True, "kms": False})

        # Both docs recalled, but doc-2 chunk lacks doc-2's aligned evidence -> still False!
        weak_doc2 = [
            {"documentId": "doc-1", "content": "INC-2025-0914 caused 42-minute partial outage."},
            {"documentId": "doc-2", "content": "Unrelated KMS appendix header."},
        ]
        weak = m3_eval.evaluate_multidoc_recall(case, weak_doc2, docs, fixtures)
        self.assertFalse(weak["allExpectedDocsRecalled"])
        self.assertEqual(weak["missingRecalledDocuments"], [])
        self.assertEqual(weak["perDocEvidencePresent"], {"postmortem": True, "kms": False})

        # Both docs recalled with aligned evidence -> True!
        full = [
            {"documentId": "doc-1", "content": "INC-2025-0914 caused 42-minute partial outage."},
            {"documentId": "doc-2", "content": "Stop retrying after 3 consecutive HTTP [503] errors."},
        ]
        both = m3_eval.evaluate_multidoc_recall(case, full, docs, fixtures)
        self.assertTrue(both["allExpectedDocsRecalled"])
        self.assertEqual(both["missingRecalledDocuments"], [])
        self.assertEqual(both["perDocEvidencePresent"], {"postmortem": True, "kms": True})
        self.assertIn("multiDocRecallRate", m3_eval.DIAGNOSTIC_METRICS)


class M7ValidationTests(unittest.TestCase):
    def test_checked_in_set_is_valid(self) -> None:
        self.assertEqual(m7_eval.validate_set(load_set(m7_eval.EVAL_SET)), [])

    def test_negative_case_needs_expect_no_answer(self) -> None:
        evaluation = copy.deepcopy(load_set(m7_eval.EVAL_SET))
        case = next(case for case in evaluation["cases"] if case["type"] == "negative")
        case.pop("expectNoAnswer")
        errors = m7_eval.validate_set(evaluation)
        self.assertTrue(any("negative case must set expectNoAnswer" in error for error in errors))

    def test_expected_node_must_be_declared_by_a_triple(self) -> None:
        evaluation = copy.deepcopy(load_set(m7_eval.EVAL_SET))
        case = next(case for case in evaluation["cases"] if case["type"] != "negative")
        case["expectedNodes"] = ["Not An Entity"]
        errors = m7_eval.validate_set(evaluation)
        self.assertTrue(any("is not declared by any triple" in error for error in errors))


if __name__ == "__main__":
    unittest.main()
