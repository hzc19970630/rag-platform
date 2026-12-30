#!/usr/bin/env python3
"""Offline O(n) cryptographic verifier for RAG Platform B8/B31 JSONL audit exports.

Zero third-party dependencies (Python 3 stdlib + scripts/gm_verify.py).
Supports both standard (SHA-256 / HMAC-SHA256) and GM (SM3 / HMAC-SM3 / SM2-SM3)
profiles as well as mixed historical chains.
"""

import argparse
import hashlib
import hmac
import json
import os
import sys

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

from gm_verify import SM3Hasher, hmac_sm3_hexdigest, sm3_hexdigest, verify_sm2_signature  # noqa: E402

GENESIS_HASH = "0" * 64


def canonical_payload(row: dict) -> bytes:
    fields = [
        str(row.get("tenantId", "")),
        str(row.get("chainSeq", 0)),
        str(row.get("prevHash", "")),
        str(row.get("actorId", "")),
        str(row.get("action", "")),
        str(row.get("resourceType", "")),
        str(row.get("resourceId", "")),
        "true" if row.get("allowed") else "false",
        str(row.get("reason", "")),
        str(row.get("requestId", "")),
        str(row.get("ipAddress", "")),
        str(row.get("userAgent", "")),
        str(row.get("createdAt", "")),
    ]
    out = bytearray(b"v1")
    for field in fields:
        encoded = field.encode("utf-8")
        out.extend(b"|")
        out.extend(str(len(encoded)).encode("ascii"))
        out.extend(b":")
        out.extend(encoded)
    return bytes(out)


def _new_file_hasher(digest_alg: str):
    if digest_alg == "sm3":
        return SM3Hasher()
    return hashlib.sha256()


def verify_file(
    path: str,
    expected_sha256: str,
    expected_digest: str,
    digest_alg: str,
    expected_sig: str,
    sign_alg: str,
    hmac_key: str,
    sm2_public_key: str,
) -> int:
    alg_norm = digest_alg.strip().lower() or "sha256"
    if alg_norm not in ("sha256", "sm3"):
        print(f"FAIL: unsupported --digest-alg {digest_alg!r} (expected sha256 or sm3)", file=sys.stderr)
        return 1

    file_hasher = _new_file_hasher(alg_norm)
    checked = 0
    legacy = 0
    prev_by_tenant: dict[str, tuple[int, str]] = {}

    with open(path, "rb") as fh:
        for line_no, raw in enumerate(fh, 1):
            file_hasher.update(raw)
            stripped = raw.strip()
            if not stripped:
                continue
            row = json.loads(stripped.decode("utf-8"))
            seq = int(row.get("chainSeq", 0))
            alg = str(row.get("hashAlg", "legacy")).lower()
            if seq <= 0 or alg == "legacy":
                legacy += 1
                continue

            tenant = str(row.get("tenantId", ""))
            prev_hash = str(row.get("prevHash", ""))
            entry_hash = str(row.get("entryHash", ""))

            if seq == 1 and prev_hash != GENESIS_HASH:
                print(
                    f"FAIL line {line_no}: seq=1 prevHash mismatch (got {prev_hash}, want {GENESIS_HASH})",
                    file=sys.stderr,
                )
                return 1

            if tenant in prev_by_tenant:
                last_seq, last_hash = prev_by_tenant[tenant]
                if seq <= last_seq:
                    print(
                        f"FAIL line {line_no}: non-monotonic chainSeq {seq} after {last_seq} for tenant={tenant}",
                        file=sys.stderr,
                    )
                    return 1
                if seq == last_seq + 1 and prev_hash != last_hash:
                    print(
                        f"FAIL line {line_no}: prevHash mismatch at seq={seq} (got {prev_hash}, want {last_hash})",
                        file=sys.stderr,
                    )
                    return 1

            payload = canonical_payload(row)
            if alg == "sha256":
                computed = hashlib.sha256(payload).hexdigest()
            elif alg == "hmac-sha256":
                if not hmac_key:
                    print(
                        f"FAIL line {line_no}: entry uses hmac-sha256 at seq={seq} but --hmac-key was not supplied",
                        file=sys.stderr,
                    )
                    return 1
                computed = hmac.new(hmac_key.encode("utf-8"), payload, hashlib.sha256).hexdigest()
            elif alg == "sm3":
                computed = sm3_hexdigest(payload)
            elif alg == "hmac-sm3":
                if not hmac_key:
                    print(
                        f"FAIL line {line_no}: entry uses hmac-sm3 at seq={seq} but --hmac-key was not supplied",
                        file=sys.stderr,
                    )
                    return 1
                computed = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), payload)
            else:
                print(f"FAIL line {line_no}: unsupported hashAlg {alg!r}", file=sys.stderr)
                return 1

            if not hmac.compare_digest(computed, entry_hash):
                print(
                    f"FAIL line {line_no}: digest mismatch at tenant={tenant} seq={seq} (got {entry_hash}, want {computed})",
                    file=sys.stderr,
                )
                return 1

            prev_by_tenant[tenant] = (seq, entry_hash)
            checked += 1

    digest_bytes = file_hasher.digest()
    digest_hex = digest_bytes.hex()

    want_digest = (expected_digest or expected_sha256).strip().lower()
    if want_digest and not hmac.compare_digest(digest_hex, want_digest):
        print(f"FAIL file {alg_norm.upper()} mismatch: got {digest_hex}, want {want_digest}", file=sys.stderr)
        return 1

    if expected_sig:
        resolved_sign_alg = sign_alg.strip().lower()
        if resolved_sign_alg in ("", "auto"):
            if sm2_public_key:
                resolved_sign_alg = "sm2-sm3"
            elif hmac_key:
                resolved_sign_alg = "hmac-sm3" if alg_norm == "sm3" else "hmac-sha256"
            else:
                resolved_sign_alg = alg_norm

        if resolved_sign_alg == "sm2-sm3":
            if not sm2_public_key:
                print("FAIL: --sm2-public-key is required to verify sm2-sm3 export signature", file=sys.stderr)
                return 1
            if not verify_sm2_signature(sm2_public_key, digest_bytes, expected_sig):
                print("FAIL export sm2-sm3 signature verification failed", file=sys.stderr)
                return 1
        elif resolved_sign_alg == "hmac-sm3":
            if not hmac_key:
                print("FAIL: --hmac-key is required to verify hmac-sm3 signature", file=sys.stderr)
                return 1
            computed_sig = hmac_sm3_hexdigest(hmac_key.encode("utf-8"), digest_bytes)
            if not hmac.compare_digest(computed_sig, expected_sig.strip().lower()):
                print(f"FAIL export signature mismatch: got {computed_sig}, want {expected_sig}", file=sys.stderr)
                return 1
        elif resolved_sign_alg == "sm3":
            computed_sig = sm3_hexdigest(digest_bytes)
            if not hmac.compare_digest(computed_sig, expected_sig.strip().lower()):
                print(f"FAIL export signature mismatch: got {computed_sig}, want {expected_sig}", file=sys.stderr)
                return 1
        elif resolved_sign_alg == "hmac-sha256":
            if not hmac_key:
                print("FAIL: --hmac-key is required to verify hmac-sha256 signature", file=sys.stderr)
                return 1
            computed_sig = hmac.new(hmac_key.encode("utf-8"), digest_bytes, hashlib.sha256).hexdigest()
            if not hmac.compare_digest(computed_sig, expected_sig.strip().lower()):
                print(f"FAIL export signature mismatch: got {computed_sig}, want {expected_sig}", file=sys.stderr)
                return 1
        elif resolved_sign_alg == "sha256":
            computed_sig = hashlib.sha256(digest_bytes).hexdigest()
            if not hmac.compare_digest(computed_sig, expected_sig.strip().lower()):
                print(f"FAIL export signature mismatch: got {computed_sig}, want {expected_sig}", file=sys.stderr)
                return 1
        else:
            print(f"FAIL: unsupported --sign-alg {resolved_sign_alg!r}", file=sys.stderr)
            return 1

    out = {
        "valid": True,
        "checked": checked,
        "legacy": legacy,
        "digestAlg": alg_norm,
        "digest": digest_hex,
        "tenants": {k: {"lastSeq": v[0], "lastHash": v[1]} for k, v in prev_by_tenant.items()},
    }
    if alg_norm == "sha256":
        out["sha256"] = digest_hex
    print(json.dumps(out, indent=2))
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="Verify B8/B31 tamper-evident JSONL audit export.")
    parser.add_argument("file", help="Path to exported JSONL audit file")
    parser.add_argument("--expected-sha256", default="", help="Expected X-Audit-Export-SHA256 header value")
    parser.add_argument("--expected-digest", default="", help="Expected X-Audit-Export-Digest header value")
    parser.add_argument("--digest-alg", default="sha256", choices=["sha256", "sm3"], help="File digest algorithm")
    parser.add_argument("--expected-signature", default="", help="Expected X-Audit-Export-Signature header value")
    parser.add_argument(
        "--sign-alg",
        default="auto",
        choices=["auto", "sha256", "hmac-sha256", "sm3", "hmac-sm3", "sm2-sm3"],
        help="Export signature algorithm (X-Audit-Export-Algorithm)",
    )
    parser.add_argument("--hmac-key", default="", help="AUDIT_HMAC_KEY for hmac-sha256 or hmac-sm3")
    parser.add_argument("--sm2-public-key", default="", help="SM2 public key (hex or PEM) for sm2-sm3 verification")
    args = parser.parse_args()
    return verify_file(
        args.file,
        args.expected_sha256,
        args.expected_digest,
        args.digest_alg,
        args.expected_signature,
        args.sign_alg,
        args.hmac_key,
        args.sm2_public_key,
    )


if __name__ == "__main__":
    sys.exit(main())
