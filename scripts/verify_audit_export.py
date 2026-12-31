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

from gm_verify import (  # noqa: E402
    SM3Hasher,
    hmac_sm3_hexdigest,
    sm3_hexdigest,
    verify_export_signature,
)

GENESIS_HASH = "0" * 64
KNOWN_HASH_ALGS = ("legacy", "sha256", "hmac-sha256", "sm3", "hmac-sm3")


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
    sig_version: str = "auto",
    allow_legacy: bool = False,
    allow_gaps: bool = False,
) -> int:
    alg_norm = digest_alg.strip().lower() or "sha256"
    if alg_norm not in ("sha256", "sm3"):
        print(f"FAIL: unsupported --digest-alg {digest_alg!r} (expected sha256 or sm3)", file=sys.stderr)
        return 1

    sign_alg_norm = (sign_alg or "auto").strip().lower()
    if not expected_sig.strip() and (expected_sig or sign_alg_norm != "auto" or sm2_public_key.strip()):
        print(
            "FAIL: --expected-signature is required when --sign-alg or --sm2-public-key is supplied",
            file=sys.stderr,
        )
        return 1

    file_hasher = _new_file_hasher(alg_norm)
    checked = 0
    legacy = 0
    prev_by_tenant: dict[str, tuple[int, str]] = {}
    seen_keyed_by_tenant: dict[str, bool] = {}

    with open(path, "rb") as fh:
        for line_no, raw in enumerate(fh, 1):
            file_hasher.update(raw)
            stripped = raw.strip()
            if not stripped:
                continue
            row = json.loads(stripped.decode("utf-8"))
            seq = int(row.get("chainSeq", 0))
            alg = str(row.get("hashAlg") or "legacy").strip().lower()
            tenant = str(row.get("tenantId", ""))

            if alg not in KNOWN_HASH_ALGS:
                print(f"FAIL line {line_no}: unsupported hashAlg {alg!r}", file=sys.stderr)
                return 1

            if seq < 0:
                print(
                    f"FAIL line {line_no}: invalid negative chainSeq={seq} for tenant={tenant}",
                    file=sys.stderr,
                )
                return 1

            if seq == 0:
                if alg != "legacy":
                    print(
                        f"FAIL line {line_no}: unchained chainSeq=0 cannot use hashAlg={alg!r}",
                        file=sys.stderr,
                    )
                    return 1
                if tenant in prev_by_tenant:
                    print(
                        f"FAIL line {line_no}: mid-chain legacy/unchained entry "
                        f"(seq={seq}, hashAlg={alg!r}) after chained seq={prev_by_tenant[tenant][0]} for tenant={tenant}",
                        file=sys.stderr,
                    )
                    return 1
                if not allow_legacy:
                    print(
                        f"FAIL line {line_no}: refusing legacy/unchained entry (seq={seq}, hashAlg={alg!r}) "
                        f"(pass --allow-legacy to permit pre-chain historical prefix rows)",
                        file=sys.stderr,
                    )
                    return 1
                legacy += 1
                continue

            if alg == "legacy":
                print(
                    f"FAIL line {line_no}: chained seq={seq} cannot use hashAlg='legacy'",
                    file=sys.stderr,
                )
                return 1

            if hmac_key and alg in ("sha256", "sm3"):
                if not allow_legacy:
                    print(
                        f"FAIL line {line_no}: refusing unkeyed hashAlg={alg!r} at seq={seq} when --hmac-key is supplied "
                        f"(pass --allow-legacy to permit pre-HMAC historical prefix rows)",
                        file=sys.stderr,
                    )
                    return 1
                if seen_keyed_by_tenant.get(tenant):
                    print(
                        f"FAIL line {line_no}: refusing downgrade to unkeyed hashAlg={alg!r} at seq={seq} "
                        f"after HMAC-keyed row for tenant={tenant}",
                        file=sys.stderr,
                    )
                    return 1

            prev_hash = str(row.get("prevHash", ""))
            entry_hash = str(row.get("entryHash", ""))

            if tenant not in prev_by_tenant and seq != 1 and not allow_gaps:
                print(
                    f"FAIL line {line_no}: chain starts at chainSeq={seq} for tenant={tenant} "
                    f"(expected chainSeq=1; head truncation detected; pass --allow-gaps for filtered exports)",
                    file=sys.stderr,
                )
                return 1

            if seq == 1 and not hmac.compare_digest(prev_hash, GENESIS_HASH):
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
                if seq != last_seq + 1:
                    if not allow_gaps:
                        print(
                            f"FAIL line {line_no}: chainSeq gap {last_seq} -> {seq} for tenant={tenant} "
                            f"(missing {seq - last_seq - 1} row(s); pass --allow-gaps for filtered exports)",
                            file=sys.stderr,
                        )
                        return 1
                elif not hmac.compare_digest(prev_hash, last_hash):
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
                seen_keyed_by_tenant[tenant] = True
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
                seen_keyed_by_tenant[tenant] = True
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

    matched_sig_version = ""
    if expected_sig.strip():
        sig_ok, matched_sig_version, sig_err = verify_export_signature(
            expected_sig=expected_sig,
            sign_alg=sign_alg,
            digest_alg=alg_norm,
            hmac_key=hmac_key,
            sm2_public_key=sm2_public_key,
            sig_version=sig_version,
            file_path=path,
            digest_bytes=digest_bytes,
        )
        if not sig_ok:
            print(f"FAIL {sig_err}", file=sys.stderr)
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
    if matched_sig_version:
        out["sigVersion"] = matched_sig_version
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
    parser.add_argument(
        "--sig-version",
        default="auto",
        choices=["auto", "v2", "v1"],
        help="Signature input format: v2 (raw payload), v1 (legacy 32-byte digest), or auto (try v2 then v1)",
    )
    parser.add_argument("--hmac-key", default="", help="AUDIT_HMAC_KEY for hmac-sha256 or hmac-sm3")
    parser.add_argument("--sm2-public-key", default="", help="SM2 public key (hex or PEM) for sm2-sm3 verification")
    parser.add_argument(
        "--allow-legacy",
        action="store_true",
        help="Allow pre-chain legacy/unchained prefix rows and pre-HMAC unkeyed (sha256/sm3) prefix rows under --hmac-key",
    )
    parser.add_argument(
        "--allow-gaps",
        action="store_true",
        help="Allow non-contiguous chainSeq gaps (e.g. filtered or retention-purged exports)",
    )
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
        args.sig_version,
        allow_legacy=args.allow_legacy,
        allow_gaps=args.allow_gaps,
    )


if __name__ == "__main__":
    sys.exit(main())
