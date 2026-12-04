#!/usr/bin/env python3
"""B7a-1 acceptance: scanned PDF, mixed PDF and JPEG become searchable via OCR.

Requires the development stack (dev auth), the fixtures written by
scripts/b7a_fixtures.py (B7A_FIXTURES_DIR, default /tmp/b7a) and a vision model
selected with OCR_VISION_MODEL declared supports_vision in the catalog.
"""

import json
import os
import sys
import time
import urllib.error
import urllib.request
import uuid

BASE = os.getenv("B7A_API_BASE", "http://localhost:8082/api/v1")
FIXTURES = os.getenv("B7A_FIXTURES_DIR", "/tmp/b7a")
HEADERS = {
    "X-Dev-User-ID": os.getenv("B7A_DEV_USER", "dev-user"),
    "X-Dev-Tenant-ID": os.getenv("B7A_DEV_TENANT", "dev-tenant"),
}
TERMINAL = ("EVIDENCE_READY", "FAILED", "CANCELLED")


def request(method, path, body=None, headers=None, expected=None, timeout=180):
    hdrs = dict(HEADERS)
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(BASE + path, data=body, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            status, raw = response.status, response.read()
    except urllib.error.HTTPError as error:
        status, raw = error.code, error.read()
    if expected is not None and status != expected:
        raise AssertionError(f"{method} {path}: {status} {raw[:400]!r}")
    return status, raw


def json_request(method, path, payload=None, expected=200):
    body = json.dumps(payload).encode() if payload is not None else None
    headers = {"Content-Type": "application/json"} if body else {}
    status, raw = request(method, path, body, headers, expected)
    return json.loads(raw) if raw else {}


def upload(kb, filename, mime, content):
    boundary = "----b7aaccept" + uuid.uuid4().hex
    body = (
        f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\n"
        f"Content-Type: {mime}\r\n\r\n"
    ).encode() + content + f"\r\n--{boundary}--\r\n".encode()
    _, raw = request(
        "POST", f"/knowledge-bases/{kb}/documents", body,
        {"Content-Type": f"multipart/form-data; boundary={boundary}"}, 202,
    )
    return json.loads(raw)["document"]["id"]


def wait_ready(document, timeout=300):
    deadline = time.time() + timeout
    while time.time() < deadline:
        payload = json_request("GET", f"/documents/{document}/status")
        version = payload["version"]
        if version["status"] in TERMINAL:
            return version
        time.sleep(3)
    return {"status": "TIMEOUT", "errorCode": "", "errorMessage": ""}


def coverage_of(document):
    estimate = json_request("GET", f"/documents/{document}/index-estimate")
    return estimate.get("pageCoverage") or [], estimate


def main():
    word_mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
    sheet_mime = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
    slide_mime = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
    fixtures = {}
    for name, mime in (
        ("scanned.pdf", "application/pdf"),
        ("mixed.pdf", "application/pdf"),
        ("scanned.jpg", "image/jpeg"),
        ("textbox.docx", word_mime),
        ("media.xlsx", sheet_mime),
        ("chart.pptx", slide_mime),
        ("smartart.pptx", slide_mime),
        ("image_slide.pptx", slide_mime),
    ):
        path = os.path.join(FIXTURES, name)
        if not os.path.exists(path):
            raise AssertionError(f"missing fixture {path}; run scripts/b7a_fixtures.py first")
        with open(path, "rb") as handle:
            fixtures[name] = (mime, handle.read())

    kb = json_request("POST", "/knowledge-bases", {"name": f"b7a-acceptance-{int(time.time())}"}, 201)["id"]
    print(f"knowledge base: {kb}")
    try:
        documents = {}
        for name, (mime, content) in fixtures.items():
            documents[name] = upload(kb, name, mime, content)
            version = wait_ready(documents[name])
            if version["status"] != "EVIDENCE_READY":
                raise AssertionError(
                    f"{name} status={version['status']} code={version.get('errorCode')} "
                    f"message={version.get('errorMessage')}"
                )
            print(f"ready: {name}")

        expectations = {
            "scanned.pdf": ["ocr"],
            "mixed.pdf": ["text", "ocr"],
            "scanned.jpg": ["ocr"],
            "image_slide.pptx": ["ocr"],
            "chart.pptx": ["text", "chart"],
            "textbox.docx": [],
            "media.xlsx": [],
            "smartart.pptx": ["text"],
        }
        for name, sources in expectations.items():
            coverage, estimate = coverage_of(documents[name])
            got = [entry["source"] for entry in coverage]
            assert got == sources, f"{name} coverage sources = {got}, want {sources} ({estimate})"
            if "ocr" in sources:
                assert estimate.get("ocrPages") == 1, f"{name} ocrPages = {estimate.get('ocrPages')}"
                ocr = [entry for entry in coverage if entry["source"] == "ocr"][0]
                assert ocr.get("model"), f"{name} OCR page has no model: {ocr}"
            if "chart" in sources:
                assert estimate.get("chartPages") == 1, f"{name} chartPages = {estimate.get('chartPages')}"
            print(f"coverage: {name} -> {got}")

        searches = [
            ("What is the demo invoice total amount?", ["300"]),
            ("Which approval code is boxed on the invoice?", ["ZX-77"]),
            ("What is the quarterly revenue for Q1?", ["Q1=120"]),
            ("Who signs off in the approval flow?", ["Finance sign-off"]),
        ]
        for query, needles in searches:
            search = json_request("POST", "/search", {"query": query, "knowledgeBaseId": kb})
            items = search.get("items") or []
            assert items, search
            contents = [item.get("content") or "" for item in items]
            assert any(all(needle in text for needle in needles) for text in contents), (query, contents)
            print(f"search: {len(items)} hits for {needles[0]}")
        print("B7a acceptance: ok")
    finally:
        request("DELETE", f"/knowledge-bases/{kb}", expected=204)


if __name__ == "__main__":
    try:
        main()
    except AssertionError as error:
        print(f"B7a acceptance failed: {error}", file=sys.stderr)
        raise SystemExit(1)
