#!/usr/bin/env python3
"""Unit tests for pure-Python GM/T 0004 SM3, GM/T 0003 SM2 and offline export verifiers."""

import json
import os
import subprocess
import sys
import tempfile
import unittest

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

from gm_verify import (  # noqa: E402
    SM3Hasher,
    hmac_sm3_hexdigest,
    sm2_calculate_za,
    parse_sm2_public_key,
    sm3_digest,
    sm3_hexdigest,
    verify_sm2_signature,
)
from verify_audit_export import canonical_payload  # noqa: E402


class TestGMVerifyVectors(unittest.TestCase):
    def test_gmt_0004_sm3_vectors(self) -> None:
        self.assertEqual(
            sm3_hexdigest(b"abc"),
            "66c7f0f462eeedd9d1f2d46bdc10e4e24167c4875cf2f7a2297da02b8f4ba8e0",
        )
        self.assertEqual(
            sm3_hexdigest(b"abcd" * 16),
            "debe9ff92275b8a138604889c18e5a4d6fdb70e5387e5765293dcba39c0c5732",
        )
        # Streaming byte-by-byte update matches single-shot digest.
        h = SM3Hasher()
        for ch in b"abcd" * 16:
            h.update(bytes([ch]))
        self.assertEqual(
            h.hexdigest(),
            "debe9ff92275b8a138604889c18e5a4d6fdb70e5387e5765293dcba39c0c5732",
        )

    def test_gmt_0009_sm2_vector(self) -> None:
        pub_hex = (
            "0409f9df311e5421a150dd7d161e4bc5c672179fad1833fc076bb08ff356f35020"
            "ccea490ce26775a52dc6ea718cc1aa600aed05fbf35e084a6632f6072da9ad13"
        )
        sig_hex = (
            "3046022100f5a03b0648d2c4630eeac513e1bb81a15944da3827d5b74143ac7eaceee720b3"
            "022100b1b6aa29df212fd8763182bc0d421ca1bb9038fd1f7f42d4840b69c485bbc1aa"
        )
        pub = parse_sm2_public_key(pub_hex)
        self.assertEqual(
            sm2_calculate_za(pub).hex(),
            "b2e14c5c79c6df5b85f4fe7ed8db7a262b9da7e07ccb0ea9f4747b8ccda8a4f3",
        )
        self.assertTrue(verify_sm2_signature(pub_hex, b"message digest", sig_hex))
        self.assertFalse(verify_sm2_signature(pub_hex, b"message tampered", sig_hex))

    def test_verify_audit_export_mixed_and_hmac_sm3(self) -> None:
        hmac_key = "test-sm-hmac-key"
        row1 = {
            "id": 1,
            "tenantId": "t-gm",
            "actorId": "u1",
            "action": "doc_upload",
            "resourceType": "document",
            "resourceId": "d1",
            "allowed": True,
            "reason": "",
            "requestId": "req-1",
            "ipAddress": "127.0.0.1",
            "userAgent": "test",
            "chainSeq": 1,
            "prevHash": "0" * 64,
            "hashAlg": "sm3",
            "createdAt": "2026-12-30T10:00:00.000000Z",
        }
        row1["entryHash"] = sm3_hexdigest(canonical_payload(row1))

        row2 = dict(row1)
        row2["id"] = 2
        row2["chainSeq"] = 2
        row2["prevHash"] = row1["entryHash"]
        row2["action"] = "audit_verify"
        row2["hashAlg"] = "hmac-sm3"
        row2["entryHash"] = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), canonical_payload(row2))

        raw = (json.dumps(row1) + "\n" + json.dumps(row2) + "\n").encode("utf-8")
        digest_bytes = sm3_digest(raw)
        sig = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), digest_bytes)

        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonl") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            proc = subprocess.run(
                [
                    sys.executable,
                    os.path.join(SCRIPT_DIR, "verify_audit_export.py"),
                    tmp_path,
                    "--digest-alg",
                    "sm3",
                    "--expected-digest",
                    digest_bytes.hex(),
                    "--sign-alg",
                    "hmac-sm3",
                    "--expected-signature",
                    sig,
                    "--hmac-key",
                    hmac_key,
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            out = json.loads(proc.stdout)
            self.assertTrue(out["valid"])
            self.assertEqual(out["checked"], 2)
            self.assertEqual(out["digestAlg"], "sm3")

            # Tampering must fail.
            bad_proc = subprocess.run(
                [
                    sys.executable,
                    os.path.join(SCRIPT_DIR, "verify_audit_export.py"),
                    tmp_path,
                    "--digest-alg",
                    "sm3",
                    "--expected-digest",
                    "0" * 64,
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(bad_proc.returncode, 0)
        finally:
            os.unlink(tmp_path)

    def test_verify_provo_export_sm3(self) -> None:
        doc = {
            "@context": {"prov": "http://www.w3.org/ns/prov#"},
            "@graph": [
                {
                    "id": "urn:rag:answer:m1",
                    "type": ["prov:Entity"],
                    "generatedAtTime": "2026-12-30T10:00:00Z",
                }
            ],
        }
        raw = json.dumps(doc).encode("utf-8")
        digest = sm3_hexdigest(raw)
        hmac_key = "provo-sm3-key"
        sig = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), raw)

        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonld") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            proc = subprocess.run(
                [
                    sys.executable,
                    os.path.join(SCRIPT_DIR, "verify_provo_export.py"),
                    tmp_path,
                    "--digest-alg",
                    "sm3",
                    "--expected-digest",
                    digest,
                    "--sign-alg",
                    "hmac-sm3",
                    "--expected-signature",
                    sig,
                    "--hmac-key",
                    hmac_key,
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("sm3=", proc.stdout)
        finally:
            os.unlink(tmp_path)


if __name__ == "__main__":
    unittest.main()
