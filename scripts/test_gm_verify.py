#!/usr/bin/env python3
"""Unit tests for pure-Python GM/T 0004 SM3, GM/T 0003 SM2 and offline export verifiers."""

import hashlib
import hmac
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
    _SM2_GX,
    _SM2_GY,
    _SM2_N,
    _jac_mul,
    _to_affine,
    hmac_sm3_hexdigest,
    parse_sm2_public_key,
    sm2_calculate_za,
    sm3_digest,
    sm3_hexdigest,
    verify_export_signature,
    verify_sm2_file,
    verify_sm2_signature,
    verify_sm2_stream,
)
from verify_audit_export import canonical_payload  # noqa: E402


# Deterministic GM/T 0003 SM2 signing helper for unit tests only (no external deps).
_TEST_SM2_D = 0x3945208F7B2144B13F36E38AC6D39F95889393692860B51A42FB81EF4DF7C5B8
_TEST_SM2_K = 0x59276E27D506861A16680F3AD9C02DCCEF3CC1FA3CDBE4CE6D54B80DEAC1BC21


def _asn1_int(val: int) -> bytes:
    raw = val.to_bytes((val.bit_length() + 7) // 8 or 1, "big")
    if raw[0] & 0x80:
        raw = b"\x00" + raw
    return bytes([0x02, len(raw)]) + raw


def _test_sm2_keypair_and_sign(message: bytes) -> tuple[str, str]:
    pub = _to_affine(_jac_mul(_TEST_SM2_D, (_SM2_GX, _SM2_GY)))
    assert pub is not None
    pub_hex = "04" + pub[0].to_bytes(32, "big").hex() + pub[1].to_bytes(32, "big").hex()
    za = sm2_calculate_za(pub)
    e = int.from_bytes(sm3_digest(za + message), "big")
    pt = _to_affine(_jac_mul(_TEST_SM2_K, (_SM2_GX, _SM2_GY)))
    assert pt is not None
    r = (e + pt[0]) % _SM2_N
    s = (pow(1 + _TEST_SM2_D, _SM2_N - 2, _SM2_N) * (_TEST_SM2_K - r * _TEST_SM2_D)) % _SM2_N
    body = _asn1_int(r) + _asn1_int(s)
    der = bytes([0x30, len(body)]) + body
    return pub_hex, der.hex()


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
            self.assertIn("sigVersion=v2", proc.stdout)
        finally:
            os.unlink(tmp_path)

    def test_streaming_sm2_matches_single_shot(self) -> None:
        payload = (b"streaming-audit-line-payload\n" * 500) + b"tail"
        pub_hex, sig_hex = _test_sm2_keypair_and_sign(payload)
        self.assertTrue(verify_sm2_signature(pub_hex, payload, sig_hex))
        # Verify in tiny 17-byte chunks to exercise SM3 block boundary streaming.
        chunks = [payload[i : i + 17] for i in range(0, len(payload), 17)]
        self.assertTrue(verify_sm2_stream(pub_hex, chunks, sig_hex))
        self.assertFalse(verify_sm2_stream(pub_hex, chunks + [b"!"], sig_hex))
        with tempfile.NamedTemporaryFile(delete=False) as fh:
            fh.write(payload)
            tmp_path = fh.name
        try:
            self.assertTrue(verify_sm2_file(pub_hex, tmp_path, sig_hex, chunk_size=31))
            self.assertFalse(verify_sm2_file(pub_hex, tmp_path, sig_hex[:-2] + "00", chunk_size=31))
        finally:
            os.unlink(tmp_path)

    def test_verify_audit_export_v2_and_v1_all_algorithms(self) -> None:
        hmac_key = "audit-matrix-hmac-key"
        row_sha = {
            "id": 1,
            "tenantId": "t-std",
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
            "hashAlg": "sha256",
            "createdAt": "2026-12-30T10:00:00.000000Z",
        }
        row_sha["entryHash"] = hashlib.sha256(canonical_payload(row_sha)).hexdigest()
        raw = (json.dumps(row_sha) + "\n").encode("utf-8")

        sha_bytes = hashlib.sha256(raw).digest()
        sm3_bytes = sm3_digest(raw)
        pub_hex, sm2_v2_sig = _test_sm2_keypair_and_sign(raw)
        _, sm2_v1_sig = _test_sm2_keypair_and_sign(sm3_bytes)

        cases = [
            # (label, digest_alg, digest_hex, sign_alg, v2_sig, v1_sig, extra_args)
            (
                "sha256",
                "sha256",
                sha_bytes.hex(),
                "sha256",
                sha_bytes.hex(),
                hashlib.sha256(sha_bytes).hexdigest(),
                [],
            ),
            (
                "hmac-sha256",
                "sha256",
                sha_bytes.hex(),
                "hmac-sha256",
                hmac.new(hmac_key.encode("utf-8"), raw, hashlib.sha256).hexdigest(),
                hmac.new(hmac_key.encode("utf-8"), sha_bytes, hashlib.sha256).hexdigest(),
                ["--hmac-key", hmac_key],
            ),
            (
                "sm3",
                "sm3",
                sm3_bytes.hex(),
                "sm3",
                sm3_bytes.hex(),
                sm3_hexdigest(sm3_bytes),
                [],
            ),
            (
                "hmac-sm3",
                "sm3",
                sm3_bytes.hex(),
                "hmac-sm3",
                hmac_sm3_hexdigest(hmac_key.encode("utf-8"), raw),
                hmac_sm3_hexdigest(hmac_key.encode("utf-8"), sm3_bytes),
                ["--hmac-key", hmac_key],
            ),
            (
                "sm2-sm3",
                "sm3",
                sm3_bytes.hex(),
                "sm2-sm3",
                sm2_v2_sig,
                sm2_v1_sig,
                ["--sm2-public-key", pub_hex],
            ),
        ]

        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonl") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            script = os.path.join(SCRIPT_DIR, "verify_audit_export.py")
            for label, d_alg, d_hex, s_alg, v2_sig, v1_sig, extra in cases:
                # 1. v2 succeeds under both --sig-version=auto and --sig-version=v2.
                for mode in ("auto", "v2"):
                    proc = subprocess.run(
                        [
                            sys.executable, script, tmp_path,
                            "--digest-alg", d_alg, "--expected-digest", d_hex,
                            "--sign-alg", s_alg, "--expected-signature", v2_sig,
                            "--sig-version", mode, *extra,
                        ],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc.returncode, 0, f"{label} v2 ({mode}): {proc.stderr}")
                    out = json.loads(proc.stdout)
                    self.assertEqual(out["sigVersion"], "v2", f"{label} v2 ({mode})")

                # 2. v2 signature MUST be rejected under strict --sig-version=v1.
                strict_v1_rej = subprocess.run(
                    [
                        sys.executable, script, tmp_path,
                        "--digest-alg", d_alg, "--expected-digest", d_hex,
                        "--sign-alg", s_alg, "--expected-signature", v2_sig,
                        "--sig-version", "v1", *extra,
                    ],
                    capture_output=True, text=True, check=False,
                )
                self.assertNotEqual(strict_v1_rej.returncode, 0, f"{label} v2 sig must fail --sig-version=v1")

                # 3. Legacy v1 signature succeeds under --sig-version=auto and --sig-version=v1.
                for mode in ("auto", "v1"):
                    proc = subprocess.run(
                        [
                            sys.executable, script, tmp_path,
                            "--digest-alg", d_alg, "--expected-digest", d_hex,
                            "--sign-alg", s_alg, "--expected-signature", v1_sig,
                            "--sig-version", mode, *extra,
                        ],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(proc.returncode, 0, f"{label} v1 ({mode}): {proc.stderr}")
                    out = json.loads(proc.stdout)
                    self.assertEqual(out["sigVersion"], "v1", f"{label} v1 ({mode})")

                # 4. Legacy v1 signature MUST be rejected under strict --sig-version=v2.
                strict_v2_rej = subprocess.run(
                    [
                        sys.executable, script, tmp_path,
                        "--digest-alg", d_alg, "--expected-digest", d_hex,
                        "--sign-alg", s_alg, "--expected-signature", v1_sig,
                        "--sig-version", "v2", *extra,
                    ],
                    capture_output=True, text=True, check=False,
                )
                self.assertNotEqual(strict_v2_rej.returncode, 0, f"{label} v1 sig must fail --sig-version=v2")
        finally:
            os.unlink(tmp_path)

    def test_verify_provo_export_all_algorithms(self) -> None:
        doc = {
            "@context": {"prov": "http://www.w3.org/ns/prov#"},
            "@graph": [
                {
                    "id": "urn:rag:answer:m2",
                    "type": ["prov:Entity"],
                    "generatedAtTime": "2026-12-30T10:00:00Z",
                }
            ],
        }
        raw = json.dumps(doc).encode("utf-8")
        hmac_key = "provo-matrix-hmac-key"
        sha_hex = hashlib.sha256(raw).hexdigest()
        sm3_hex = sm3_hexdigest(raw)
        pub_hex, sm2_sig = _test_sm2_keypair_and_sign(raw)

        cases = [
            ("sha256", "sha256", sha_hex, "sha256", sha_hex, []),
            ("hmac-sha256", "sha256", sha_hex, "hmac-sha256", hmac.new(hmac_key.encode("utf-8"), raw, hashlib.sha256).hexdigest(), ["--hmac-key", hmac_key]),
            ("sm3", "sm3", sm3_hex, "sm3", sm3_hex, []),
            ("hmac-sm3", "sm3", sm3_hex, "hmac-sm3", hmac_sm3_hexdigest(hmac_key.encode("utf-8"), raw), ["--hmac-key", hmac_key]),
            ("sm2-sm3", "sm3", sm3_hex, "sm2-sm3", sm2_sig, ["--sm2-public-key", pub_hex]),
        ]
        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonld") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            script = os.path.join(SCRIPT_DIR, "verify_provo_export.py")
            for label, d_alg, d_hex, s_alg, sig, extra in cases:
                proc = subprocess.run(
                    [
                        sys.executable, script, tmp_path,
                        "--digest-alg", d_alg, "--expected-digest", d_hex,
                        "--sign-alg", s_alg, "--expected-signature", sig,
                        *extra,
                    ],
                    capture_output=True, text=True, check=False,
                )
                self.assertEqual(proc.returncode, 0, f"provo {label}: {proc.stderr}")
                self.assertIn("sigVersion=v2", proc.stdout)

            # Shared helper rejects tampered payload directly.
            ok, _, _ = verify_export_signature(
                expected_sig=sm2_sig,
                sign_alg="sm2-sm3",
                digest_alg="sm3",
                sm2_public_key=pub_hex,
                sig_version="v2",
                payload=raw + b" ",
            )
            self.assertFalse(ok)
        finally:
            os.unlink(tmp_path)

    def test_verify_export_signature_refuses_unkeyed_downgrade_and_reports_auto_errors(self) -> None:
        raw = b'{"tenantId":"t1","chainSeq":1}\n'
        sha_hex = hashlib.sha256(raw).hexdigest()
        sm3_hex = sm3_hexdigest(raw)
        hmac_key = "strict-hmac-key"
        pub_hex, _ = _test_sm2_keypair_and_sign(raw)

        # 1. Refuse unkeyed sha256/sm3 whenever hmac_key or sm2_public_key is supplied.
        downgrade_cases = [
            ("sha256", "sha256", sha_hex, hmac_key, ""),
            ("sm3", "sm3", sm3_hex, hmac_key, ""),
            ("sha256", "sha256", sha_hex, "", pub_hex),
            ("sm3", "sm3", sm3_hex, "", pub_hex),
        ]
        for s_alg, d_alg, sig, h_key, sm2_pub in downgrade_cases:
            ok, ver, err = verify_export_signature(
                expected_sig=sig,
                sign_alg=s_alg,
                digest_alg=d_alg,
                hmac_key=h_key,
                sm2_public_key=sm2_pub,
                sig_version="auto",
                payload=raw,
            )
            self.assertFalse(ok, f"expected unkeyed {s_alg} downgrade to be rejected")
            self.assertEqual(ver, "")
            self.assertIn("refusing unkeyed", err)

        # 2. When sig_version == "auto" and both v2 and v1 fail, surface BOTH v2 and v1 errors.
        ok, ver, err = verify_export_signature(
            expected_sig="0" * 64,
            sign_alg="hmac-sha256",
            digest_alg="sha256",
            hmac_key=hmac_key,
            sig_version="auto",
            payload=raw,
        )
        self.assertFalse(ok)
        self.assertEqual(ver, "")
        self.assertIn("v2 failed (", err)
        self.assertIn("; v1 fallback failed (", err)
        want_v2 = hmac.new(hmac_key.encode("utf-8"), raw, hashlib.sha256).hexdigest()
        want_v1 = hmac.new(hmac_key.encode("utf-8"), hashlib.sha256(raw).digest(), hashlib.sha256).hexdigest()
        self.assertIn(want_v2, err)
        self.assertIn(want_v1, err)

        # Explicit sig_version == "v1" keeps direct v1 error without v2 prefix.
        ok_v1, ver_v1, err_v1 = verify_export_signature(
            expected_sig="0" * 64,
            sign_alg="hmac-sha256",
            digest_alg="sha256",
            hmac_key=hmac_key,
            sig_version="v1",
            payload=raw,
        )
        self.assertFalse(ok_v1)
        self.assertEqual(ver_v1, "")
        self.assertNotIn("v2 failed", err_v1)
        self.assertIn(want_v1, err_v1)


if __name__ == "__main__":
    unittest.main()
