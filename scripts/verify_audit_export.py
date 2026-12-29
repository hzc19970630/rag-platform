#!/usr/bin/env python3
"""Offline O(n) cryptographic verifier for RAG Platform B8 JSONL audit exports.

Usage:
    python3 scripts/verify_audit_export.py audit.jsonl \
        [--expected-sha256 <hex>] \
        [--expected-signature <hex>] \
        [--hmac-key <secret>]
"""

import argparse
import hashlib
import hmac
import json
import sys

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


def verify_file(path: str, expected_sha256: str, expected_sig: str, hmac_key: str) -> int:
    file_hasher = hashlib.sha256()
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

    if expected_sha256 and not hmac.compare_digest(digest_hex, expected_sha256.lower()):
        print(f"FAIL file SHA-256 mismatch: got {digest_hex}, want {expected_sha256}", file=sys.stderr)
        return 1

    if expected_sig:
        if hmac_key:
            computed_sig = hmac.new(hmac_key.encode("utf-8"), digest_bytes, hashlib.sha256).hexdigest()
        else:
            computed_sig = hashlib.sha256(digest_bytes).hexdigest()
        if not hmac.compare_digest(computed_sig, expected_sig.lower()):
            print(f"FAIL export signature mismatch: got {computed_sig}, want {expected_sig}", file=sys.stderr)
            return 1

    print(
        json.dumps(
            {
                "valid": True,
                "checked": checked,
                "legacy": legacy,
                "sha256": digest_hex,
                "tenants": {k: {"lastSeq": v[0], "lastHash": v[1]} for k, v in prev_by_tenant.items()},
            },
            indent=2,
        )
    )
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="Verify B8 tamper-evident JSONL audit export.")
    parser.add_argument("file", help="Path to exported JSONL audit file")
    parser.add_argument("--expected-sha256", default="", help="Expected X-Audit-Export-SHA256 header value")
    parser.add_argument("--expected-signature", default="", help="Expected X-Audit-Export-Signature header value")
    parser.add_argument("--hmac-key", default="", help="AUDIT_HMAC_KEY when entries or exports use hmac-sha256")
    args = parser.parse_args()
    return verify_file(args.file, args.expected_sha256, args.expected_signature, args.hmac_key)


if __name__ == "__main__":
    sys.exit(main())
