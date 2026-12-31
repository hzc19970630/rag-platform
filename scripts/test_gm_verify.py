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
            # Strict default under --hmac-key rejects unkeyed sm3 prefix rows.
            strict_proc = subprocess.run(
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
            self.assertNotEqual(strict_proc.returncode, 0, "unkeyed sm3 row must be rejected under --hmac-key without --allow-legacy")
            self.assertIn("refusing unkeyed", strict_proc.stderr)

            # With --allow-legacy, pre-HMAC historical prefix (sm3 -> hmac-sm3) verifies cleanly.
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
                    "--allow-legacy",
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
                    "--hmac-key",
                    hmac_key,
                    "--allow-legacy",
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

        def _make_raw(row_alg: str) -> bytes:
            row = {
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
                "hashAlg": row_alg,
                "createdAt": "2026-12-30T10:00:00.000000Z",
            }
            payload = canonical_payload(row)
            if row_alg == "sha256":
                row["entryHash"] = hashlib.sha256(payload).hexdigest()
            elif row_alg == "hmac-sha256":
                row["entryHash"] = hmac.new(hmac_key.encode("utf-8"), payload, hashlib.sha256).hexdigest()
            elif row_alg == "sm3":
                row["entryHash"] = sm3_hexdigest(payload)
            elif row_alg == "hmac-sm3":
                row["entryHash"] = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), payload)
            return (json.dumps(row) + "\n").encode("utf-8")

        raw_sha = _make_raw("sha256")
        raw_hmac_sha = _make_raw("hmac-sha256")
        raw_sm3 = _make_raw("sm3")
        raw_hmac_sm3 = _make_raw("hmac-sm3")

        sha_bytes = hashlib.sha256(raw_sha).digest()
        hmac_sha_bytes = hashlib.sha256(raw_hmac_sha).digest()
        sm3_bytes = sm3_digest(raw_sm3)
        hmac_sm3_bytes = sm3_digest(raw_hmac_sm3)
        pub_hex, sm2_v2_sig = _test_sm2_keypair_and_sign(raw_sm3)
        _, sm2_v1_sig = _test_sm2_keypair_and_sign(sm3_bytes)

        cases = [
            # (label, raw_bytes, digest_alg, digest_hex, sign_alg, v2_sig, v1_sig, extra_args)
            (
                "sha256",
                raw_sha,
                "sha256",
                sha_bytes.hex(),
                "sha256",
                sha_bytes.hex(),
                hashlib.sha256(sha_bytes).hexdigest(),
                [],
            ),
            (
                "hmac-sha256",
                raw_hmac_sha,
                "sha256",
                hmac_sha_bytes.hex(),
                "hmac-sha256",
                hmac.new(hmac_key.encode("utf-8"), raw_hmac_sha, hashlib.sha256).hexdigest(),
                hmac.new(hmac_key.encode("utf-8"), hmac_sha_bytes, hashlib.sha256).hexdigest(),
                ["--hmac-key", hmac_key],
            ),
            (
                "sm3",
                raw_sm3,
                "sm3",
                sm3_bytes.hex(),
                "sm3",
                sm3_bytes.hex(),
                sm3_hexdigest(sm3_bytes),
                [],
            ),
            (
                "hmac-sm3",
                raw_hmac_sm3,
                "sm3",
                hmac_sm3_bytes.hex(),
                "hmac-sm3",
                hmac_sm3_hexdigest(hmac_key.encode("utf-8"), raw_hmac_sm3),
                hmac_sm3_hexdigest(hmac_key.encode("utf-8"), hmac_sm3_bytes),
                ["--hmac-key", hmac_key],
            ),
            (
                "sm2-sm3",
                raw_sm3,
                "sm3",
                sm3_bytes.hex(),
                "sm2-sm3",
                sm2_v2_sig,
                sm2_v1_sig,
                ["--sm2-public-key", pub_hex],
            ),
        ]

        script = os.path.join(SCRIPT_DIR, "verify_audit_export.py")
        for label, raw, d_alg, d_hex, s_alg, v2_sig, v1_sig, extra in cases:
            with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonl") as fh:
                fh.write(raw)
                tmp_path = fh.name
            try:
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

    def _build_audit_row(
        self,
        *,
        tenant_id: str,
        seq: int,
        prev_hash: str,
        hash_alg: str,
        hmac_key: str = "",
        action: str = "doc_read",
    ) -> dict:
        row = {
            "id": seq or 999,
            "tenantId": tenant_id,
            "actorId": "u1",
            "action": action,
            "resourceType": "document",
            "resourceId": f"d-{seq}",
            "allowed": True,
            "reason": "",
            "requestId": f"req-{seq}",
            "ipAddress": "127.0.0.1",
            "userAgent": "test",
            "chainSeq": seq,
            "prevHash": prev_hash,
            "hashAlg": hash_alg,
            "createdAt": f"2026-12-30T10:00:{seq:02d}.000000Z",
        }
        payload = canonical_payload(row)
        if hash_alg == "sha256":
            row["entryHash"] = hashlib.sha256(payload).hexdigest()
        elif hash_alg == "hmac-sha256":
            row["entryHash"] = hmac.new(hmac_key.encode("utf-8"), payload, hashlib.sha256).hexdigest()
        elif hash_alg == "sm3":
            row["entryHash"] = sm3_hexdigest(payload)
        elif hash_alg == "hmac-sm3":
            row["entryHash"] = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), payload)
        else:
            row["entryHash"] = ""
        return row

    def _run_audit_verifier(self, rows: list[dict], extra_args: list[str]) -> subprocess.CompletedProcess:
        raw = "".join(json.dumps(r) + "\n" for r in rows).encode("utf-8")
        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonl") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            return subprocess.run(
                [sys.executable, os.path.join(SCRIPT_DIR, "verify_audit_export.py"), tmp_path, *extra_args],
                capture_output=True,
                text=True,
                check=False,
            )
        finally:
            os.unlink(tmp_path)

    def test_verify_audit_export_rejects_unkeyed_downgrade_under_hmac_key(self) -> None:
        hmac_key = "prod-audit-hmac-secret"
        for unkeyed_alg, keyed_alg in (("sha256", "hmac-sha256"), ("sm3", "hmac-sm3")):
            # 1) Single unkeyed row rejected under --hmac-key.
            r1_unkeyed = self._build_audit_row(
                tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg=unkeyed_alg
            )
            proc = self._run_audit_verifier([r1_unkeyed], ["--hmac-key", hmac_key])
            self.assertNotEqual(proc.returncode, 0, f"{unkeyed_alg} must fail under --hmac-key")
            self.assertIn("refusing unkeyed", proc.stderr)

            # 2) Per-row downgrade AFTER a keyed row MUST fail even with --allow-legacy!
            r1_keyed = self._build_audit_row(
                tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg=keyed_alg, hmac_key=hmac_key
            )
            r2_downgrade = self._build_audit_row(
                tenant_id="t1", seq=2, prev_hash=r1_keyed["entryHash"], hash_alg=unkeyed_alg
            )
            proc_down = self._run_audit_verifier([r1_keyed, r2_downgrade], ["--hmac-key", hmac_key])
            self.assertNotEqual(proc_down.returncode, 0, f"{keyed_alg} -> {unkeyed_alg} must fail")
            proc_down_legacy = self._run_audit_verifier(
                [r1_keyed, r2_downgrade], ["--hmac-key", hmac_key, "--allow-legacy"]
            )
            self.assertNotEqual(
                proc_down_legacy.returncode,
                0,
                f"{keyed_alg} -> {unkeyed_alg} downgrade must fail even with --allow-legacy",
            )
            self.assertIn("refusing downgrade", proc_down_legacy.stderr)

    def test_verify_audit_export_rejects_mid_chain_legacy_and_unknown_alg(self) -> None:
        hmac_key = "prod-audit-hmac-secret"
        r1 = self._build_audit_row(
            tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        r_legacy = self._build_audit_row(tenant_id="t1", seq=0, prev_hash="", hash_alg="legacy")
        r2 = self._build_audit_row(
            tenant_id="t1", seq=2, prev_hash=r1["entryHash"], hash_alg="hmac-sha256", hmac_key=hmac_key
        )

        # Mid-chain legacy/seq=0 rejected both without and with --allow-legacy.
        proc = self._run_audit_verifier([r1, r_legacy, r2], ["--hmac-key", hmac_key])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("mid-chain legacy", proc.stderr)

        proc_allow = self._run_audit_verifier([r1, r_legacy, r2], ["--hmac-key", hmac_key, "--allow-legacy"])
        self.assertNotEqual(proc_allow.returncode, 0)
        self.assertIn("mid-chain legacy", proc_allow.stderr)

        # Also rejected mid-chain on unkeyed sha256 chains without --hmac-key.
        u1 = self._build_audit_row(tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="sha256")
        u2 = self._build_audit_row(tenant_id="t1", seq=2, prev_hash=u1["entryHash"], hash_alg="sha256")
        proc_unkeyed_mid = self._run_audit_verifier([u1, r_legacy, u2], [])
        self.assertNotEqual(proc_unkeyed_mid.returncode, 0)
        self.assertIn("mid-chain legacy", proc_unkeyed_mid.stderr)

        # Pre-chain legacy prefix under --hmac-key: rejected by default, accepted with --allow-legacy.
        proc_prefix = self._run_audit_verifier([r_legacy, r1, r2], ["--hmac-key", hmac_key])
        self.assertNotEqual(proc_prefix.returncode, 0)
        proc_prefix_ok = self._run_audit_verifier([r_legacy, r1, r2], ["--hmac-key", hmac_key, "--allow-legacy"])
        self.assertEqual(proc_prefix_ok.returncode, 0, proc_prefix_ok.stderr)
        out = json.loads(proc_prefix_ok.stdout)
        self.assertEqual(out["checked"], 2)
        self.assertEqual(out["legacy"], 1)

        # Unknown hashAlg rejected even if chainSeq=0.
        r_unknown = self._build_audit_row(tenant_id="t1", seq=0, prev_hash="", hash_alg="md5")
        proc_unknown = self._run_audit_verifier([r_unknown], [])
        self.assertNotEqual(proc_unknown.returncode, 0)
        self.assertIn("unsupported hashAlg", proc_unknown.stderr)

    def test_verify_audit_export_rejects_sequence_gaps_unless_allowed(self) -> None:
        hmac_key = "gap-check-key"
        r1 = self._build_audit_row(
            tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        r2 = self._build_audit_row(
            tenant_id="t1", seq=2, prev_hash=r1["entryHash"], hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        r3 = self._build_audit_row(
            tenant_id="t1", seq=3, prev_hash=r2["entryHash"], hash_alg="hmac-sha256", hmac_key=hmac_key
        )

        # Deleting row 2 (seq 1 -> 3) MUST fail by default.
        proc_gap = self._run_audit_verifier([r1, r3], ["--hmac-key", hmac_key])
        self.assertNotEqual(proc_gap.returncode, 0, "seq 1 -> 3 gap must fail without --allow-gaps")
        self.assertIn("chainSeq gap 1 -> 3", proc_gap.stderr)

        # Explicitly passing --allow-gaps accepts filtered exports.
        proc_gap_ok = self._run_audit_verifier([r1, r3], ["--hmac-key", hmac_key, "--allow-gaps"])
        self.assertEqual(proc_gap_ok.returncode, 0, proc_gap_ok.stderr)
        out = json.loads(proc_gap_ok.stdout)
        self.assertTrue(out["valid"])
        self.assertEqual(out["checked"], 2)

        # Contiguous rows with mismatched prevHash must fail even with --allow-gaps.
        r2_bad_prev = self._build_audit_row(
            tenant_id="t1", seq=2, prev_hash="f" * 64, hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        proc_bad_prev = self._run_audit_verifier([r1, r2_bad_prev], ["--hmac-key", hmac_key, "--allow-gaps"])
        self.assertNotEqual(proc_bad_prev.returncode, 0)
        self.assertIn("prevHash mismatch", proc_bad_prev.stderr)

    def test_verify_provo_export_streaming_v2_and_tamper_rejection(self) -> None:
        # Build a >150 KiB JSON-LD export to exercise multi-chunk (64 KiB) streaming hashing & verification.
        graph = [
            {
                "id": "urn:rag:answer:big",
                "type": ["prov:Entity"],
                "generatedAtTime": "2026-12-30T10:00:00Z",
                "wasDerivedFrom": [f"urn:rag:chunk:{i}" for i in range(600)],
            }
        ]
        for i in range(600):
            graph.append(
                {
                    "id": f"urn:rag:chunk:{i}",
                    "type": ["prov:Entity"],
                    "label": f"chunk-{i}-" + ("x" * 240),
                }
            )
        doc = {"@context": {"prov": "http://www.w3.org/ns/prov#"}, "@graph": graph}
        raw = json.dumps(doc).encode("utf-8")
        self.assertGreater(len(raw), 131072, "fixture should exceed 2x 64 KiB streaming chunks")

        hmac_key = "provo-stream-hmac-key"
        sha_hex = hashlib.sha256(raw).hexdigest()
        hmac_sig = hmac.new(hmac_key.encode("utf-8"), raw, hashlib.sha256).hexdigest()
        sm3_hex = sm3_hexdigest(raw)
        pub_hex, sm2_sig = _test_sm2_keypair_and_sign(raw)

        script = os.path.join(SCRIPT_DIR, "verify_provo_export.py")
        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonld") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            # Valid HMAC-SHA256 v2 streaming verification.
            ok_hmac = subprocess.run(
                [
                    sys.executable, script, tmp_path,
                    "--digest-alg", "sha256", "--expected-digest", sha_hex,
                    "--sign-alg", "hmac-sha256", "--expected-signature", hmac_sig,
                    "--hmac-key", hmac_key,
                ],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(ok_hmac.returncode, 0, ok_hmac.stderr)
            self.assertIn("nodes=601 edges=600", ok_hmac.stdout)
            self.assertIn("sigVersion=v2", ok_hmac.stdout)

            # Valid SM2-SM3 v2 streaming verification over >150 KiB payload.
            ok_sm2 = subprocess.run(
                [
                    sys.executable, script, tmp_path,
                    "--digest-alg", "sm3", "--expected-digest", sm3_hex,
                    "--sign-alg", "sm2-sm3", "--expected-signature", sm2_sig,
                    "--sm2-public-key", pub_hex,
                ],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(ok_sm2.returncode, 0, ok_sm2.stderr)
            self.assertIn("sigVersion=v2", ok_sm2.stdout)

            # Tamper a single byte in the middle of the export: both digest and signature must fail.
            tampered = raw.replace(b"chunk-300-", b"chunk-300!")
            with open(tmp_path, "wb") as fh:
                fh.write(tampered)

            bad_digest = subprocess.run(
                [
                    sys.executable, script, tmp_path,
                    "--digest-alg", "sha256", "--expected-digest", sha_hex,
                ],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(bad_digest.returncode, 0)
            self.assertIn("SHA256 mismatch", bad_digest.stderr)

            bad_sig = subprocess.run(
                [
                    sys.executable, script, tmp_path,
                    "--digest-alg", "sha256",
                    "--sign-alg", "hmac-sha256", "--expected-signature", hmac_sig,
                    "--hmac-key", hmac_key,
                ],
                capture_output=True, text=True, check=False,
            )
            self.assertNotEqual(bad_sig.returncode, 0)
            self.assertIn("signature mismatch", bad_sig.stderr)
        finally:
            os.unlink(tmp_path)

    def test_verify_audit_export_rejects_head_truncation_unflagged_legacy_and_seq_bypass(self) -> None:
        hmac_key = "head-trunc-key"
        r1 = self._build_audit_row(
            tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        r2 = self._build_audit_row(
            tenant_id="t1", seq=2, prev_hash=r1["entryHash"], hash_alg="hmac-sha256", hmac_key=hmac_key
        )
        r3 = self._build_audit_row(
            tenant_id="t1", seq=3, prev_hash=r2["entryHash"], hash_alg="hmac-sha256", hmac_key=hmac_key
        )

        # 1) Head truncation (starting at seq=2 instead of seq=1) must fail unless --allow-gaps is set.
        proc_trunc = self._run_audit_verifier([r2, r3], ["--hmac-key", hmac_key])
        self.assertNotEqual(proc_trunc.returncode, 0, "head-truncated chain must fail without --allow-gaps")
        self.assertIn("chain starts at chainSeq=2", proc_trunc.stderr)

        proc_trunc_ok = self._run_audit_verifier([r2, r3], ["--hmac-key", hmac_key, "--allow-gaps"])
        self.assertEqual(proc_trunc_ok.returncode, 0, proc_trunc_ok.stderr)
        self.assertEqual(json.loads(proc_trunc_ok.stdout)["checked"], 2)

        # Multi-tenant head truncation: t1 starts at 1, t2 starts at 2 -> must fail without --allow-gaps.
        t2_r1 = self._build_audit_row(tenant_id="t2", seq=1, prev_hash="0" * 64, hash_alg="sha256")
        t2_r2 = self._build_audit_row(tenant_id="t2", seq=2, prev_hash=t2_r1["entryHash"], hash_alg="sha256")
        t1_u1 = self._build_audit_row(tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="sha256")
        proc_mt_trunc = self._run_audit_verifier([t1_u1, t2_r2], [])
        self.assertNotEqual(proc_mt_trunc.returncode, 0)
        self.assertIn("chain starts at chainSeq=2 for tenant=t2", proc_mt_trunc.stderr)

        # 2) Unflagged legacy rows (seq=0, hashAlg='legacy') must fail even when --hmac-key is omitted.
        r_legacy = self._build_audit_row(tenant_id="t1", seq=0, prev_hash="", hash_alg="legacy")
        proc_legacy_unkeyed = self._run_audit_verifier([r_legacy, t1_u1], [])
        self.assertNotEqual(proc_legacy_unkeyed.returncode, 0, "legacy row without --allow-legacy must fail even without --hmac-key")
        self.assertIn("refusing legacy/unchained entry", proc_legacy_unkeyed.stderr)

        proc_legacy_allowed = self._run_audit_verifier([r_legacy, t1_u1], ["--allow-legacy"])
        self.assertEqual(proc_legacy_allowed.returncode, 0, proc_legacy_allowed.stderr)
        out = json.loads(proc_legacy_allowed.stdout)
        self.assertEqual(out["checked"], 1)
        self.assertEqual(out["legacy"], 1)

        # 3) Negative seq must fail unconditionally (even with --allow-legacy).
        for bad_alg in ("legacy", "sha256"):
            r_neg = dict(r_legacy)
            r_neg["chainSeq"] = -1
            r_neg["hashAlg"] = bad_alg
            proc_neg = self._run_audit_verifier([r_neg], ["--allow-legacy"])
            self.assertNotEqual(proc_neg.returncode, 0, f"negative seq with {bad_alg} must fail")
            self.assertIn("negative chainSeq=-1", proc_neg.stderr)

        # 4) seq=0 with non-legacy hashAlg must fail unconditionally (even with --allow-legacy).
        for bad_alg in ("sha256", "hmac-sha256", "sm3", "hmac-sm3"):
            r_zero_nonlegacy = dict(r_legacy)
            r_zero_nonlegacy["chainSeq"] = 0
            r_zero_nonlegacy["hashAlg"] = bad_alg
            proc_zero = self._run_audit_verifier([r_zero_nonlegacy], ["--allow-legacy"])
            self.assertNotEqual(proc_zero.returncode, 0, f"seq=0 with {bad_alg} must fail")
            self.assertIn("unchained chainSeq=0 cannot use hashAlg", proc_zero.stderr)

    def test_verifiers_reject_missing_expected_signature_when_signing_flags_set(self) -> None:
        r1 = self._build_audit_row(tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="sha256")
        r1_hmac = self._build_audit_row(
            tenant_id="t1", seq=1, prev_hash="0" * 64, hash_alg="hmac-sha256", hmac_key="k"
        )
        pub_hex, _ = _test_sm2_keypair_and_sign(b"dummy")

        # verify_audit_export.py: --sign-alg != auto or --sm2-public-key without --expected-signature must fail.
        for row, extra in (
            (r1, ["--sign-alg", "sha256"]),
            (r1_hmac, ["--sign-alg", "hmac-sha256", "--hmac-key", "k"]),
            (r1, ["--sign-alg", "sm2-sm3", "--sm2-public-key", pub_hex]),
            (r1, ["--sm2-public-key", pub_hex]),
            (r1, ["--expected-signature", "   "]),
        ):
            proc = self._run_audit_verifier([row], extra)
            self.assertNotEqual(proc.returncode, 0, f"audit verifier should reject {extra}")
            self.assertIn("--expected-signature is required", proc.stderr)

        # verify_provo_export.py: --sign-alg != auto, --hmac-key, or --sm2-public-key without --expected-signature must fail.
        doc = {
            "@context": {"prov": "http://www.w3.org/ns/prov#"},
            "@graph": [
                {
                    "id": "urn:rag:answer:m-empty-sig",
                    "type": ["prov:Entity"],
                    "generatedAtTime": "2026-12-30T10:00:00Z",
                }
            ],
        }
        raw = json.dumps(doc).encode("utf-8")
        with tempfile.NamedTemporaryFile(delete=False, suffix=".jsonld") as fh:
            fh.write(raw)
            tmp_path = fh.name
        try:
            script = os.path.join(SCRIPT_DIR, "verify_provo_export.py")
            for extra in (
                ["--sign-alg", "sha256"],
                ["--hmac-key", "provo-secret"],
                ["--sm2-public-key", pub_hex],
                ["--sign-alg", "hmac-sha256", "--hmac-key", "provo-secret", "--expected-signature", "   "],
                ["--expected-signature", "   "],
            ):
                proc = subprocess.run(
                    [sys.executable, script, tmp_path, *extra],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertNotEqual(proc.returncode, 0, f"provo verifier should reject {extra}")
                self.assertIn("--expected-signature is required", proc.stderr)
        finally:
            os.unlink(tmp_path)


if __name__ == "__main__":
    unittest.main()
