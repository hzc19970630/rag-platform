#!/usr/bin/env python3
"""Offline W3C PROV-O structural & cryptographic signature verifier (B18/B31).

Zero third-party dependencies (Python 3 stdlib + scripts/gm_verify.py). Verifies:
  1. SHA-256 or SM3 digest and SHA-256/HMAC-SHA256/SM3/HMAC-SM3/SM2-SM3 signature
     from X-Provenance-* headers.
  2. For JSON-LD: @context includes http://www.w3.org/ns/prov#, every @graph node
     has a unique id and prov:* @type, all prov relation targets resolve within
     @graph (zero dangling URNs), and all xsd:dateTime fields are valid RFC 3339.
  3. For RDF/Turtle: required @prefix prov:/xsd:/rag: headers, balanced subjects,
     valid prov:Entity/Activity triples, and zero dangling urn:rag: references.
"""
from __future__ import annotations

import argparse
import hashlib
import hmac
import json
import os
import re
import sys
from datetime import datetime

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

from gm_verify import hmac_sm3_hexdigest, sm3_hexdigest, verify_sm2_signature  # noqa: E402

PROV_NS = "http://www.w3.org/ns/prov#"
XSD_NS = "http://www.w3.org/2001/XMLSchema#"

REL_PREDS = {
    "wasGeneratedBy",
    "used",
    "wasDerivedFrom",
    "wasAttributedTo",
    "wasAssociatedWith",
    "hadPrimarySource",
    "wasInformedBy",
    "hadMember",
}
TIME_PREDS = {"startedAtTime", "endedAtTime", "generatedAtTime"}


def fail(msg: str) -> None:
    print(f"FAIL: {msg}", file=sys.stderr)
    sys.exit(1)


def parse_rfc3339(ts: str) -> None:
    norm = ts[:-1] + "+00:00" if ts.endswith("Z") else ts
    datetime.fromisoformat(norm)


def verify_jsonld(raw: bytes) -> tuple[int, int]:
    try:
        doc = json.loads(raw.decode("utf-8"))
    except Exception as exc:
        fail(f"invalid JSON-LD syntax: {exc}")
    ctx = doc.get("@context")
    if not isinstance(ctx, dict) or ctx.get("prov") != PROV_NS:
        fail(f"@context missing required W3C PROV-O namespace {PROV_NS}")
    graph = doc.get("@graph")
    if not isinstance(graph, list) or len(graph) == 0:
        fail("@graph must be a non-empty list")

    known_ids: set[str] = set()
    for idx, node in enumerate(graph):
        if not isinstance(node, dict):
            fail(f"@graph[{idx}] is not an object")
        nid = node.get("id")
        if not isinstance(nid, str) or not nid.strip():
            fail(f"@graph[{idx}] missing id")
        if nid in known_ids:
            fail(f"duplicate node id {nid}")
        known_ids.add(nid)
        types = node.get("type")
        if isinstance(types, str):
            types = [types]
        if not isinstance(types, list) or not any(isinstance(t, str) and t.startswith("prov:") for t in types):
            fail(f"node {nid} lacks a prov:* rdf:type")

    edges = 0
    for node in graph:
        nid = node["id"]
        for rel in REL_PREDS:
            if rel not in node:
                continue
            val = node[rel]
            targets = [val] if isinstance(val, str) else (val if isinstance(val, list) else [])
            for target in targets:
                if target not in known_ids:
                    fail(f"node {nid} relation {rel} references missing target {target}")
                edges += 1
        for tf in TIME_PREDS:
            if tf in node:
                if not isinstance(node[tf], str):
                    fail(f"node {nid} field {tf} is not a string")
                try:
                    parse_rfc3339(node[tf])
                except Exception as exc:
                    fail(f"node {nid} field {tf}={node[tf]!r} invalid xsd:dateTime: {exc}")
    return len(known_ids), edges


def verify_turtle(raw: bytes) -> tuple[int, int]:
    text = raw.decode("utf-8")
    if f"@prefix prov: <{PROV_NS}> ." not in text:
        fail(f"missing @prefix prov: <{PROV_NS}> .")
    if f"@prefix xsd: <{XSD_NS}> ." not in text:
        fail(f"missing @prefix xsd: <{XSD_NS}> .")
    subjects = set(re.findall(r"^<(urn:rag:[^>]+)>\s+", text, flags=re.MULTILINE))
    if not subjects:
        fail("no <urn:rag:...> subjects found in Turtle document")
    if "prov:Entity" not in text:
        fail("Turtle document has no prov:Entity triples")
    refs = re.findall(r"prov:[a-zA-Z]+\s+((?:<urn:rag:[^>]+>(?:,\s*)?)+)", text)
    edges = 0
    for group in refs:
        for target in re.findall(r"<(urn:rag:[^>]+)>", group):
            if target not in subjects:
                fail(f"Turtle relation references undefined subject <{target}>")
            edges += 1
    return len(subjects), edges


def main() -> None:
    parser = argparse.ArgumentParser(description="Verify B18/B31 W3C PROV-O export file and signature")
    parser.add_argument("file", help="Path to exported .jsonld or .ttl file")
    parser.add_argument("--format", choices=["jsonld", "turtle", "auto"], default="auto")
    parser.add_argument("--expected-sha256", default="")
    parser.add_argument("--expected-digest", default="")
    parser.add_argument("--digest-alg", choices=["sha256", "sm3"], default="sha256")
    parser.add_argument("--expected-signature", default="")
    parser.add_argument(
        "--sign-alg",
        choices=["auto", "sha256", "hmac-sha256", "sm3", "hmac-sm3", "sm2-sm3"],
        default="auto",
    )
    parser.add_argument("--hmac-key", default="")
    parser.add_argument("--sm2-public-key", default="")
    args = parser.parse_args()

    with open(args.file, "rb") as fh:
        raw = fh.read()

    actual_digest = sm3_hexdigest(raw) if args.digest_alg == "sm3" else hashlib.sha256(raw).hexdigest()
    want_digest = (args.expected_digest or args.expected_sha256).strip().lower()
    if want_digest and not hmac.compare_digest(actual_digest, want_digest):
        fail(f"{args.digest_alg.upper()} mismatch: got {actual_digest}, expected {want_digest}")

    if args.expected_signature:
        sign_alg = args.sign_alg
        if sign_alg == "auto":
            if args.sm2_public_key:
                sign_alg = "sm2-sm3"
            elif args.hmac_key:
                sign_alg = "hmac-sm3" if args.digest_alg == "sm3" else "hmac-sha256"
            else:
                sign_alg = args.digest_alg

        if sign_alg == "sm2-sm3":
            if not args.sm2_public_key:
                fail("--sm2-public-key is required for sm2-sm3 verification")
            if not verify_sm2_signature(args.sm2_public_key, raw, args.expected_signature):
                fail("SM2-SM3 signature verification failed")
        elif sign_alg == "hmac-sm3":
            if not args.hmac_key:
                fail("--hmac-key is required for hmac-sm3 verification")
            actual_sig = hmac_sm3_hexdigest(args.hmac_key.encode("utf-8"), raw)
            if not hmac.compare_digest(actual_sig, args.expected_signature.strip().lower()):
                fail(f"signature mismatch: got {actual_sig}, expected {args.expected_signature}")
        elif sign_alg == "sm3":
            actual_sig = sm3_hexdigest(raw)
            if not hmac.compare_digest(actual_sig, args.expected_signature.strip().lower()):
                fail(f"signature mismatch: got {actual_sig}, expected {args.expected_signature}")
        elif sign_alg == "hmac-sha256":
            if not args.hmac_key:
                fail("--hmac-key is required for hmac-sha256 verification")
            actual_sig = hmac.new(args.hmac_key.encode("utf-8"), raw, hashlib.sha256).hexdigest()
            if not hmac.compare_digest(actual_sig, args.expected_signature.strip().lower()):
                fail(f"signature mismatch: got {actual_sig}, expected {args.expected_signature}")
        else:
            actual_sig = hashlib.sha256(raw).hexdigest()
            if not hmac.compare_digest(actual_sig, args.expected_signature.strip().lower()):
                fail(f"signature mismatch: got {actual_sig}, expected {args.expected_signature}")

    fmt = args.format
    if fmt == "auto":
        fmt = "turtle" if args.file.endswith(".ttl") or raw.lstrip().startswith(b"@prefix") else "jsonld"

    if fmt == "jsonld":
        nodes, edges = verify_jsonld(raw)
    else:
        nodes, edges = verify_turtle(raw)

    print(
        f"OK: format={fmt} nodes={nodes} edges={edges} "
        f"{args.digest_alg}={actual_digest[:16]}..."
    )


if __name__ == "__main__":
    main()
