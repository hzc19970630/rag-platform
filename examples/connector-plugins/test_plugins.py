"""Comprehensive unit tests for all 4 enterprise connector-plugin/v2 servers."""

from __future__ import annotations

import hashlib
import http.client
import json
import os
import socket
import ssl
import sys
import threading
import time
import unittest
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple
from unittest import mock

PLUGIN_DIR = Path(__file__).resolve().parent
if str(PLUGIN_DIR) not in sys.path:
    sys.path.insert(0, str(PLUGIN_DIR))

from common import (  # noqa: E402
    SCHEMA_VERSION,
    SIGNATURE_HEADER,
    SIGNATURE_TIMESTAMP_HEADER,
    BaseConnectorPlugin,
    ManifestPage,
    PluginHTTPServer,
    PluginItem,
    TokenCache,
    UpstreamHTTPError,
    decode_cursor,
    encode_cursor,
    http_bytes_request,
    http_json_request,
    is_updated_since,
    parse_timestamp_utc,
    safe_path_segment,
    serve_plugin,
    sign_request,
    url_origin,
    validate_upstream_url,
    verify_signature,
)
import common as plugin_common  # noqa: E402
from confluence_sharepoint_plugin import ConfluenceSharePointPlugin, _validate_cql_filter  # noqa: E402
from dingtalk_plugin import DingTalkConnectorPlugin  # noqa: E402
from feishu_plugin import FeishuConnectorPlugin  # noqa: E402
from wecom_plugin import WeComConnectorPlugin  # noqa: E402


class _RunningPlugin:
    def __init__(
        self,
        plugin: BaseConnectorPlugin,
        *,
        signing_secret: str = "test-hmac-secret-2026",
        auth_header: str = "X-Plugin-Auth",
        auth_secret: str = "test-static-auth",
    ) -> None:
        self.signing_secret = signing_secret
        self.auth_header = auth_header
        self.auth_secret = auth_secret
        self.server = PluginHTTPServer(
            ("127.0.0.1", 0),
            plugin,
            signing_secret=signing_secret,
            auth_header=auth_header,
            auth_secret=auth_secret,
        )
        self.base_url = f"http://127.0.0.1:{self.server.server_port}"
        self._thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self) -> "_RunningPlugin":
        self._thread.start()
        return self

    def __exit__(self, *_: Any) -> None:
        self.server.shutdown()
        self.server.server_close()
        self._thread.join(timeout=5)

    def request(
        self,
        method: str,
        path: str,
        payload: Optional[Dict[str, Any]] = None,
        *,
        sign: bool = True,
        signing_secret: Optional[str] = None,
        timestamp: Optional[str] = None,
        auth_secret: Optional[str] = None,
        tamper_signature: bool = False,
    ) -> Tuple[int, bytes, str]:
        body = json.dumps(payload).encode("utf-8") if payload is not None else b""
        headers: Dict[str, str] = {"Accept": "application/json"}
        if payload is not None:
            headers["Content-Type"] = "application/json"
        effective_auth = self.auth_secret if auth_secret is None else auth_secret
        if self.auth_header and effective_auth:
            headers[self.auth_header] = effective_auth
        if sign:
            sec = self.signing_secret if signing_secret is None else signing_secret
            ts = timestamp or str(int(time.time()))
            sig = sign_request(sec, ts, method, path, body)
            if tamper_signature:
                sig = sig[:-1] + ("0" if sig[-1] != "0" else "1")
            headers[SIGNATURE_TIMESTAMP_HEADER] = ts
            headers[SIGNATURE_HEADER] = sig
        req = urllib.request.Request(
            self.base_url + path,
            data=body if method.upper() == "POST" else None,
            headers=headers,
            method=method.upper(),
        )
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                return resp.status, resp.read(), resp.headers.get("Content-Type", "")
        except urllib.error.HTTPError as err:
            return err.code, err.read(), err.headers.get("Content-Type", "")


class TestConnectorPluginsV2(unittest.TestCase):
    def _exercise_plugin_end_to_end(
        self,
        plugin: BaseConnectorPlugin,
        config: Dict[str, Any],
        *,
        expected_min_items: int,
        expected_acl_field: str,
    ) -> Tuple[List[Dict[str, Any]], List[str], str]:
        with _RunningPlugin(plugin) as srv:
            # 1. Health check (unauthenticated liveness).
            status, raw, _ = srv.request("GET", "/healthz", sign=False, auth_secret="")
            self.assertEqual(status, 200)
            health = json.loads(raw)
            self.assertEqual(health["status"], "ok")
            self.assertEqual(health["schemaVersion"], SCHEMA_VERSION)
            self.assertEqual(health["pluginType"], plugin.plugin_type)

            # 2. Signed /v2/schema.
            status, raw, _ = srv.request("GET", "/v2/schema")
            self.assertEqual(status, 200)
            schema = json.loads(raw)
            self.assertEqual(schema.get("type"), "object")
            self.assertIn("properties", schema)

            # 3. Signed /v2/test.
            status, raw, _ = srv.request(
                "POST",
                "/v2/test",
                {"connectorId": "conn-test", "config": config},
            )
            self.assertEqual(status, 200)
            test_res = json.loads(raw)
            self.assertTrue(test_res["ok"])
            self.assertGreaterEqual(test_res["sampleCount"], expected_min_items)

            # 4. Multi-page cursor loop with pageSize=2.
            all_items: List[Dict[str, Any]] = []
            deleted_ids: List[str] = []
            seen_ids = set()
            cursor = ""
            pages = 0
            last_cursor = ""
            while True:
                status, raw, _ = srv.request(
                    "POST",
                    "/v2/manifest",
                    {
                        "connectorId": "conn-test",
                        "config": config,
                        "cursor": cursor,
                        "pageSize": 2,
                        "maxItems": 100,
                    },
                )
                self.assertEqual(status, 200, raw.decode("utf-8", errors="replace"))
                page = json.loads(raw)
                pages += 1
                for item in page["items"]:
                    self.assertNotIn(item["id"], seen_ids, f"duplicate item {item['id']}")
                    seen_ids.add(item["id"])
                    all_items.append(item)
                deleted_ids.extend(page.get("deletedExternalIds") or [])
                last_cursor = page.get("nextCursor") or ""
                if not page.get("hasMore"):
                    break
                self.assertTrue(last_cursor, "hasMore=True must return non-empty nextCursor")
                cursor = last_cursor
                self.assertLess(pages, 10, "pagination did not terminate")

            self.assertGreaterEqual(pages, 2, "expected multi-page traversal with pageSize=2")
            self.assertGreaterEqual(len(all_items), expected_min_items)
            self.assertGreaterEqual(len(deleted_ids), 1)

            # 5. Verify ACL presence and /v2/fetch SHA-256 parity on every item.
            acl_found = False
            for item in all_items:
                acl = item.get("acl") or {}
                if acl.get(expected_acl_field):
                    acl_found = True
                status, content, content_type = srv.request(
                    "POST",
                    "/v2/fetch",
                    {"connectorId": "conn-test", "config": config, "item": item},
                )
                self.assertEqual(status, 200)
                self.assertIn("text/markdown", content_type)
                self.assertEqual(hashlib.sha256(content).hexdigest(), item["sha256"])
            self.assertTrue(acl_found, f"expected ACL field {expected_acl_field!r} in plugin items")

            # 6. Verify incremental `since` filter narrows results cleanly.
            status, raw, _ = srv.request(
                "POST",
                "/v2/manifest",
                {
                    "connectorId": "conn-test",
                    "config": config,
                    "since": "2026-03-20T00:00:00Z",
                    "pageSize": 50,
                },
            )
            self.assertEqual(status, 200)
            inc_page = json.loads(raw)
            self.assertGreaterEqual(len(inc_page["items"]), 1)
            self.assertLess(len(inc_page["items"]), len(all_items))

            return all_items, deleted_ids, last_cursor

    def test_feishu_plugin(self) -> None:
        items, deleted, _ = self._exercise_plugin_end_to_end(
            FeishuConnectorPlugin(),
            {"useDemoData": True},
            expected_min_items=4,
            expected_acl_field="departments",
        )
        self.assertTrue(any(it["id"].startswith("feishu:") for it in items))
        self.assertIn("feishu:wiki:spc_fin:node_legacy_2024", deleted)

    def test_wecom_plugin(self) -> None:
        items, deleted, _ = self._exercise_plugin_end_to_end(
            WeComConnectorPlugin(),
            {"useDemoData": True},
            expected_min_items=3,
            expected_acl_field="departments",
        )
        self.assertTrue(any(it["id"].startswith("wecom:") for it in items))
        self.assertIn("wecom:wedrive:sp_sales:file_099_deprecated", deleted)

    def test_dingtalk_plugin(self) -> None:
        items, deleted, _ = self._exercise_plugin_end_to_end(
            DingTalkConnectorPlugin(),
            {"useDemoData": True},
            expected_min_items=3,
            expected_acl_field="groups",
        )
        self.assertTrue(any(it["id"].startswith("dingtalk:") for it in items))
        self.assertIn("dingtalk:ws_rd:node_188_archived", deleted)

    def test_confluence_mode(self) -> None:
        items, deleted, _ = self._exercise_plugin_end_to_end(
            ConfluenceSharePointPlugin(),
            {"provider": "confluence", "useDemoData": True},
            expected_min_items=3,
            expected_acl_field="groups",
        )
        self.assertTrue(any(it["id"].startswith("confluence:") for it in items))
        self.assertIn("confluence:ARCH:1000012", deleted)

    def test_sharepoint_mode_and_delta_token(self) -> None:
        items, deleted, final_cursor = self._exercise_plugin_end_to_end(
            ConfluenceSharePointPlugin(),
            {"provider": "sharepoint", "useDemoData": True},
            expected_min_items=3,
            expected_acl_field="groups",
        )
        self.assertTrue(any(it["id"].startswith("sharepoint:") for it in items))
        self.assertIn("sharepoint:site_fin:item_404_deleted", deleted)
        decoded = decode_cursor(final_cursor)
        self.assertEqual(decoded.get("provider"), "sharepoint")
        self.assertTrue(str(decoded.get("deltaToken", "")).startswith("sp-delta-"))

    def test_hmac_signing_and_auth_enforcement(self) -> None:
        with _RunningPlugin(FeishuConnectorPlugin()) as srv:
            # Missing signature -> 401
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"}, sign=False)
            self.assertEqual(status, 401)

            # Tampered signature -> 401
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"}, tamper_signature=True)
            self.assertEqual(status, 401)

            # Wrong secret -> 401
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"}, signing_secret="wrong-secret")
            self.assertEqual(status, 401)

            # Expired timestamp (>300s old) -> 401
            old_ts = str(int(time.time()) - 900)
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"}, timestamp=old_ts)
            self.assertEqual(status, 401)

            # Wrong static auth header -> 401
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"}, auth_secret="bad-token")
            self.assertEqual(status, 401)

            # Valid signed request -> 200
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1", "config": {"useDemoData": True}})
            self.assertEqual(status, 200)

        # Deterministic canonical vector matching Go SignPluginRequest.
        ts = "1735571846"
        body = b'{"connectorId":"c1"}'
        sig = sign_request("secret-key", ts, "POST", "/v2/manifest", body)
        self.assertEqual(
            sig,
            "sha256=bc17cf7267ee2efca72197c805bf920ba9358e2b8769ea630bc58861c2919569",
        )
        ok, reason = verify_signature("secret-key", ts, "POST", "/v2/manifest", body, sig, now=1735571850)
        self.assertTrue(ok, reason)
        ok_tamper, _ = verify_signature("secret-key", ts, "POST", "/v2/manifest", body + b" ", sig, now=1735571850)
        self.assertFalse(ok_tamper)

    def test_manifest_templates_valid_v2_json(self) -> None:
        manifest_dir = PLUGIN_DIR / "manifests"
        files = sorted(manifest_dir.glob("*.json"))
        self.assertEqual(len(files), 4)
        seen_types = set()
        for path in files:
            data = json.loads(path.read_text(encoding="utf-8"))
            self.assertEqual(data["schemaVersion"], SCHEMA_VERSION)
            self.assertTrue(data["requireTls"])
            self.assertTrue(data["endpoint"].startswith("https://"))
            self.assertTrue(data["signingSecretEnv"].startswith("CONNECTOR_PLUGIN_SECRET_"))
            self.assertTrue(data["authSecretEnv"].startswith("CONNECTOR_PLUGIN_SECRET_"))
            self.assertEqual(data["schemaEndpoint"], "/v2/schema")
            self.assertNotIn(data["type"], seen_types)
            seen_types.add(data["type"])

    def test_security_hardening_ssrf_cursor_traversal_and_non_ascii_hmac(self) -> None:
        # 1. Non-ASCII signatures and malformed timestamps must return (False, ...) cleanly without TypeError.
        ok_non_ascii, _ = verify_signature(
            "secret-key", "1735571846", "POST", "/v2/test", b"{}", "sha256=非ASCII签名", now=1735571850
        )
        self.assertFalse(ok_non_ascii)
        ok_signed_ts, _ = verify_signature(
            "secret-key", "+1735571846", "POST", "/v2/test", b"{}", "sha256=deadbeef", now=1735571850
        )
        self.assertFalse(ok_signed_ts)

        # 2. Tampered cursors (offset=null, offset=bool, negative, bad base64) and invalid pageSize return 400 (never 500).
        with _RunningPlugin(FeishuConnectorPlugin()) as srv:
            for bad_cursor in (
                "not-valid-base64!!!",
                encode_cursor({"offset": None}),
                encode_cursor({"offset": True}),
                encode_cursor({"offset": -5}),
            ):
                status, _, _ = srv.request(
                    "POST",
                    "/v2/manifest",
                    {"connectorId": "c1", "config": {"useDemoData": True}, "cursor": bad_cursor},
                )
                self.assertEqual(status, 400, f"expected 400 for cursor={bad_cursor!r}")

            status, _, _ = srv.request(
                "POST",
                "/v2/manifest",
                {"connectorId": "c1", "config": {"useDemoData": True}, "pageSize": "bad"},
            )
            self.assertEqual(status, 400)

        # 3. Path traversal identifiers are rejected before constructing upstream API paths.
        for bad_id in ("../admin", "foo/bar", "a\\b", "id?x=1", "id#frag", ""):
            with self.assertRaises(ValueError):
                safe_path_segment(bad_id, "id")

        # 4. SharePoint live mode blocks cursor nextLink SSRF and cross-origin / metadata download URLs.
        sp = ConfluenceSharePointPlugin()
        sp_cfg = {
            "provider": "sharepoint",
            "baseUrl": "https://graph.microsoft.com",
            "siteId": "site_1",
            "useDemoData": False,
        }
        cred = {"type": "bearer", "token": "secret-graph-token"}
        evil_cursor = encode_cursor({"nextLink": "http://169.254.169.254/latest/meta-data/"})
        with self.assertRaisesRegex(ValueError, "blocked metadata|does not match configured origin"):
            sp.fetch_manifest_page("c1", sp_cfg, cred, cursor=evil_cursor, page_size=10, since="", max_items=10)

        cross_origin_cursor = encode_cursor({"nextLink": "https://attacker.example/steal"})
        with self.assertRaisesRegex(ValueError, "does not match configured origin"):
            sp.fetch_manifest_page("c1", sp_cfg, cred, cursor=cross_origin_cursor, page_size=10, since="", max_items=10)

        for bad_dl in (
            "http://169.254.169.254/latest/meta-data/",
            "http://127.0.0.1:8082/api/v1/admin",
            "https://attacker.example/payload.bin",
            "http://contoso.sharepoint.com/insecure.bin",
        ):
            with self.assertRaises(ValueError):
                sp.fetch_file("c1", sp_cfg, cred, {"id": "sharepoint:site_1:item_1", "url": bad_dl})

        # 5. Live Feishu / Confluence path traversal item IDs are rejected with ValueError (400).
        feishu = FeishuConnectorPlugin()
        with self.assertRaises(ValueError):
            feishu.fetch_file(
                "c1",
                {"apiBaseUrl": "https://open.feishu.cn", "useDemoData": False},
                {"token": "t-live-token"},
                {"id": "feishu:wiki:sp:../../admin"},
            )

    def test_plugin_item_manifest_omits_empty_bytes_sha256(self) -> None:
        empty_sha = hashlib.sha256(b"").hexdigest()
        live_item = PluginItem(id="feishu:wiki:sp:doc1", path="/sp/doc1.md", version="1", content=b"")
        manifest = live_item.to_manifest_dict()
        self.assertNotIn("sha256", manifest)
        self.assertNotEqual(manifest.get("sha256"), empty_sha)

        explicit_sha = "a" * 64
        explicit_item = PluginItem(
            id="feishu:wiki:sp:doc2", path="/sp/doc2.md", version="1", content=b"", sha256=explicit_sha
        )
        self.assertEqual(explicit_item.to_manifest_dict().get("sha256"), explicit_sha)

        body_item = PluginItem(id="feishu:wiki:sp:doc3", path="/sp/doc3.md", version="1", content=b"hello")
        self.assertEqual(body_item.to_manifest_dict().get("sha256"), hashlib.sha256(b"hello").hexdigest())

        deleted_item = PluginItem(
            id="feishu:wiki:sp:doc4", path="/sp/doc4.md", version="1", content=b"hello", deleted=True
        )
        self.assertNotIn("sha256", deleted_item.to_manifest_dict())

    def test_validate_upstream_url_blocks_private_loopback_and_dns_rebinding(self) -> None:
        for blocked in (
            "http://127.0.0.1:8080/api",
            "http://localhost:8080/api",
            "http://sub.localhost/api",
            "http://10.0.0.5/internal",
            "http://172.16.1.2/internal",
            "http://192.168.1.10/internal",
            "http://100.64.0.1/cgnat",
            "http://[::1]:8080/api",
            "http://[::ffff:127.0.0.1]/api",
            "http://[::ffff:169.254.169.254]/latest/meta-data/",
            "http://169.254.169.254/latest/meta-data/",
            "http://metadata.google.internal/computeMetadata/v1/",
        ):
            with self.assertRaises(ValueError, msg=f"expected block for {blocked}"):
                validate_upstream_url(blocked, allow_private=False)

        # Metadata/link-local MUST remain blocked even when allow_private=True.
        for always_blocked in (
            "http://169.254.169.254/latest/meta-data/",
            "http://[::ffff:169.254.169.254]/latest/meta-data/",
            "http://metadata.google.internal/computeMetadata/v1/",
        ):
            with self.assertRaises(ValueError):
                validate_upstream_url(always_blocked, allow_private=True)

        # DNS rebinding: public hostname resolving to loopback/private/metadata IP must be rejected.
        for fake_ip in ("127.0.0.1", "10.20.30.40", "169.254.169.254"):
            fake_info = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (fake_ip, 443))]
            with mock.patch("common.socket.getaddrinfo", return_value=fake_info):
                with self.assertRaises(ValueError, msg=f"expected DNS block for {fake_ip}"):
                    validate_upstream_url("https://rebind.example/api", allow_private=False)

        # Public DNS IP succeeds.
        public_info = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 443))]
        with mock.patch("common.socket.getaddrinfo", return_value=public_info):
            parsed = validate_upstream_url("https://example.com/api", allow_private=False)
            self.assertEqual(parsed.hostname, "example.com")

    def test_token_cache_ttl_and_thread_safety(self) -> None:
        clock = [100.0]
        cache = TokenCache(now_fn=lambda: clock[0])
        calls = [0]

        def fetcher() -> Tuple[str, float]:
            calls[0] += 1
            time.sleep(0.02)
            return f"tok-{calls[0]}", 100.0

        results: List[str] = []
        threads = [
            threading.Thread(target=lambda: results.append(cache.get_or_fetch("k1", fetcher)))
            for _ in range(6)
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual(calls[0], 1, "concurrent cache misses should singleflight")
        self.assertEqual(results, ["tok-1"] * 6)

        # Within TTL (100s - 10s skew = 90s) -> cached.
        clock[0] = 185.0
        self.assertEqual(cache.get_or_fetch("k1", fetcher), "tok-1")
        self.assertEqual(calls[0], 1)

        # Past effective TTL -> refreshes.
        clock[0] = 191.0
        self.assertEqual(cache.get_or_fetch("k1", fetcher), "tok-2")
        self.assertEqual(calls[0], 2)

    def test_live_mode_token_caching_empty_sha256_omission_and_wecom_wedrive_vs_wedoc(self) -> None:
        token_hits = {"feishu": 0, "wecom": 0, "dingtalk": 0}
        wecom_seen_cookies: List[str] = []

        class _MockUpstream(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def _reply_json(self, obj: Dict[str, Any]) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self) -> None:  # noqa: N802
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/open-apis/wiki/v2/spaces/spc1/nodes":
                    self._reply_json({
                        "code": 0,
                        "data": {
                            "items": [{"obj_token": "doc_1", "obj_type": "docx", "title": "Spec", "obj_edit_time": "10"}],
                            "has_more": False,
                        },
                    })
                    return
                if parsed.path == "/open-apis/drive/v1/permissions/doc_1/members":
                    self._reply_json({"code": 0, "data": {"items": []}})
                    return
                if parsed.path == "/open-apis/docx/v1/documents/doc_1/raw_content":
                    self._reply_json({"code": 0, "data": {"content": "# Live Feishu Body"}})
                    return
                if parsed.path == "/cgi-bin/gettoken":
                    token_hits["wecom"] += 1
                    self._reply_json({"errcode": 0, "access_token": "wecom-tok-1", "expires_in": 7200})
                    return
                if parsed.path == "/wedrive-blob/file_bin":
                    wecom_seen_cookies.append(self.headers.get("Cookie", ""))
                    body = b"PDF-BINARY-CONTENT"
                    self.send_response(200)
                    self.send_header("Content-Type", "application/pdf")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if parsed.path == "/v2.0/wiki/workspaces/ws1/members":
                    self._reply_json({"members": []})
                    return
                if parsed.path == "/v2.0/wiki/nodes":
                    self._reply_json({"nodes": [{"nodeId": "n1", "name": "Guide", "type": "DOC", "modifiedTime": "2"}]})
                    return
                if parsed.path == "/v1.0/doc/workspaces/ws1/docs/n1":
                    self._reply_json({"content": "# Live DingTalk Body"})
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8")) if length else {}
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/open-apis/auth/v3/tenant_access_token/internal":
                    token_hits["feishu"] += 1
                    self._reply_json({"code": 0, "tenant_access_token": "t-feishu-1", "expire": 7200})
                    return
                if parsed.path == "/cgi-bin/wedrive/space_info":
                    self._reply_json({"errcode": 0, "space_info": {"auth_list": {"auth_info": []}}})
                    return
                if parsed.path == "/cgi-bin/wedrive/file_list":
                    self._reply_json({
                        "errcode": 0,
                        "has_more": False,
                        "file_list": {
                            "item": [
                                {"fileid": "f_bin", "file_name": "report.pdf", "file_type": 2, "mtime": 11},
                                {"fileid": "f_doc", "docid": "d_smart", "file_name": "notes.wedoc", "file_type": 3, "mtime": 12},
                            ]
                        },
                    })
                    return
                if parsed.path == "/cgi-bin/wedrive/file_download":
                    if body.get("fileid") != "f_bin":
                        self.send_response(400)
                        self.end_headers()
                        return
                    host = self.headers.get("Host")
                    self._reply_json({
                        "errcode": 0,
                        "download_url": f"http://{host}/wedrive-blob/file_bin",
                        "cookie_name": "wedrive_sid",
                        "cookie_value": "sid123",
                    })
                    return
                if parsed.path == "/cgi-bin/wedoc/document/get":
                    if body.get("docid") != "d_smart":
                        self.send_response(400)
                        self.end_headers()
                        return
                    self._reply_json({"errcode": 0, "document": {"title": "Smart Doc", "blocks": ["ok"]}})
                    return
                if parsed.path == "/v1.0/oauth2/accessToken":
                    token_hits["dingtalk"] += 1
                    self._reply_json({"accessToken": "dt-tok-1", "expireIn": 7200})
                    return
                self.send_response(404)
                self.end_headers()

        upstream = ThreadingHTTPServer(("127.0.0.1", 0), _MockUpstream)
        thread = threading.Thread(target=upstream.serve_forever, daemon=True)
        thread.start()
        base_url = f"http://127.0.0.1:{upstream.server_port}"
        prev_allow = os.environ.get("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM")
        try:
            os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = "1"

            # 1. Feishu live: omits sha256 on manifest, caches OAuth token across manifest + 2 fetches.
            feishu = FeishuConnectorPlugin()
            f_cfg = {"apiBaseUrl": base_url, "appId": "cli_123", "spaceIds": ["spc1"], "useDemoData": False}
            f_cred = {"token": "app-secret-xyz"}
            f_page = feishu.fetch_manifest_page("c1", f_cfg, f_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(len(f_page.items), 1)
            self.assertNotIn("sha256", f_page.items[0])
            raw_f, _ = feishu.fetch_file("c1", f_cfg, f_cred, f_page.items[0])
            self.assertEqual(raw_f, b"# Live Feishu Body")
            feishu.fetch_file("c1", f_cfg, f_cred, f_page.items[0])
            self.assertEqual(token_hits["feishu"], 1)

            # 2. WeCom live: distinguishes wedrive vs wedoc, omits sha256, caches token.
            wecom = WeComConnectorPlugin()
            w_cfg = {"apiBaseUrl": base_url, "corpId": "ww123", "spaceIds": ["sp1"], "useDemoData": False}
            w_cred = {"token": "corp-secret-xyz"}
            w_page = wecom.fetch_manifest_page("c2", w_cfg, w_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(len(w_page.items), 2)
            by_id = {it["id"]: it for it in w_page.items}
            self.assertIn("wecom:wedrive:sp1:f_bin", by_id)
            self.assertIn("wecom:wedoc:sp1:d_smart", by_id)
            for it in w_page.items:
                self.assertNotIn("sha256", it)
            bin_data, bin_ct = wecom.fetch_file("c2", w_cfg, w_cred, by_id["wecom:wedrive:sp1:f_bin"])
            self.assertEqual(bin_data, b"PDF-BINARY-CONTENT")
            self.assertEqual(bin_ct, "application/pdf")
            self.assertEqual(wecom_seen_cookies, ["wedrive_sid=sid123"])
            doc_data, doc_ct = wecom.fetch_file("c2", w_cfg, w_cred, by_id["wecom:wedoc:sp1:d_smart"])
            self.assertIn("application/json", doc_ct)
            self.assertEqual(json.loads(doc_data.decode("utf-8"))["title"], "Smart Doc")
            self.assertEqual(token_hits["wecom"], 1)

            # 3. DingTalk live: omits sha256, caches token across manifest + fetches.
            dt = DingTalkConnectorPlugin()
            d_cfg = {
                "apiBaseUrl": base_url,
                "appKey": "dk_1",
                "operatorId": "op_1",
                "workspaceIds": ["ws1"],
                "useDemoData": False,
            }
            d_cred = {"token": "dt-secret"}
            d_page = dt.fetch_manifest_page("c3", d_cfg, d_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(len(d_page.items), 1)
            self.assertNotIn("sha256", d_page.items[0])
            raw_d, _ = dt.fetch_file("c3", d_cfg, d_cred, d_page.items[0])
            self.assertEqual(raw_d, b"# Live DingTalk Body")
            dt.fetch_file("c3", d_cfg, d_cred, d_page.items[0])
            self.assertEqual(token_hits["dingtalk"], 1)
        finally:
            if prev_allow is None:
                os.environ.pop("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM", None)
            else:
                os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = prev_allow
            upstream.shutdown()
            upstream.server_close()
            thread.join(timeout=5)

    def test_confluence_cql_filter_validation(self) -> None:
        self.assertEqual(_validate_cql_filter('label = "kb" AND creator != "bot"'), 'label = "kb" AND creator != "bot"')
        self.assertEqual(_validate_cql_filter('(label = "a" OR label = "b")'), '(label = "a" OR label = "b")')
        for bad_cql in (
            'label = "a") OR (space = "SECRET"',
            'label = "unterminated',
            'label = "a" ORDER BY lastModified DESC',
            'label = "a"; DROP TABLE x',
            'label = "a" -- comment',
            'label = "a" /* comment */',
            'label = "a"\nOR space = "B"',
            "a" * 600,
        ):
            with self.assertRaises(ValueError, msg=f"expected CQL rejection for {bad_cql!r}"):
                _validate_cql_filter(bad_cql)

    def test_error_sanitization_and_chunked_request_body(self) -> None:
        class _ExplodingPlugin(BaseConnectorPlugin):
            plugin_type = "exploding_test"

            def config_schema(self) -> Dict[str, Any]:
                return {"type": "object", "properties": {}}

            def test_connection(self, connector_id: str, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> Dict[str, Any]:
                if config.get("boom") == "500":
                    raise RuntimeError(
                        "HTTP Error 500: https://qyapi.weixin.qq.com/cgi-bin/wedrive/file_list?access_token=SUPER_SECRET_XYZ&corpsecret=CORP_999"
                    )
                if config.get("boom") == "400":
                    raise ValueError("bad request to https://api.example/x?access_token=TOKEN_LEAK_400")
                return {"ok": True, "message": "ok", "sampleCount": 1}

            def fetch_manifest_page(self, *args: Any, **kwargs: Any) -> ManifestPage:
                return ManifestPage(items=[])

            def fetch_file(self, *args: Any, **kwargs: Any) -> Tuple[bytes, str]:
                return b"", "text/plain"

        with _RunningPlugin(_ExplodingPlugin()) as srv:
            # 1. HTTP 500 must NEVER leak raw exception message or query tokens.
            st500, raw500, _ = srv.request("POST", "/v2/test", {"connectorId": "c1", "config": {"boom": "500"}})
            self.assertEqual(st500, 500)
            body500 = json.loads(raw500.decode("utf-8"))
            self.assertEqual(body500["error"], "internal plugin error")
            self.assertNotIn("SUPER_SECRET_XYZ", raw500.decode("utf-8"))
            self.assertNotIn("CORP_999", raw500.decode("utf-8"))

            # 2. HTTP 400 must redact sensitive query params too.
            st400, raw400, _ = srv.request("POST", "/v2/test", {"connectorId": "c1", "config": {"boom": "400"}})
            self.assertEqual(st400, 400)
            self.assertNotIn("TOKEN_LEAK_400", raw400.decode("utf-8"))
            self.assertIn("REDACTED", raw400.decode("utf-8"))

            # 3. Transfer-Encoding: chunked request works end-to-end with HMAC verification.
            payload_bytes = json.dumps({"connectorId": "c1", "config": {}}).encode("utf-8")
            ts = str(int(time.time()))
            sig = sign_request(srv.signing_secret, ts, "POST", "/v2/test", payload_bytes)
            part1, part2 = payload_bytes[:10], payload_bytes[10:]
            chunked_wire = (
                f"{len(part1):x}\r\n".encode("ascii") + part1 + b"\r\n"
                + f"{len(part2):x}\r\n".encode("ascii") + part2 + b"\r\n"
                + b"0\r\n\r\n"
            )
            conn = http.client.HTTPConnection("127.0.0.1", srv.server.server_port, timeout=5)
            try:
                conn.putrequest("POST", "/v2/test")
                conn.putheader("Content-Type", "application/json")
                conn.putheader("Transfer-Encoding", "chunked")
                conn.putheader(srv.auth_header, srv.auth_secret)
                conn.putheader(SIGNATURE_TIMESTAMP_HEADER, ts)
                conn.putheader(SIGNATURE_HEADER, sig)
                conn.endheaders()
                conn.send(chunked_wire)
                resp = conn.getresponse()
                resp_body = json.loads(resp.read().decode("utf-8"))
                self.assertEqual(resp.status, 200)
                self.assertTrue(resp_body["ok"])
            finally:
                conn.close()

            # 4. Chunked body exceeding MAX_REQUEST_BYTES returns 413.
            prev_max = plugin_common.MAX_REQUEST_BYTES
            try:
                plugin_common.MAX_REQUEST_BYTES = 16
                conn2 = http.client.HTTPConnection("127.0.0.1", srv.server.server_port, timeout=5)
                try:
                    conn2.putrequest("POST", "/v2/test")
                    conn2.putheader("Transfer-Encoding", "chunked")
                    conn2.endheaders()
                    conn2.send(b"20\r\n" + (b"A" * 32) + b"\r\n0\r\n\r\n")
                    resp2 = conn2.getresponse()
                    resp2.read()
                    self.assertEqual(resp2.status, 413)
                finally:
                    conn2.close()
            finally:
                plugin_common.MAX_REQUEST_BYTES = prev_max

            # 5. Ambiguous Transfer-Encoding + Content-Length returns 400.
            conn3 = http.client.HTTPConnection("127.0.0.1", srv.server.server_port, timeout=5)
            try:
                conn3.putrequest("POST", "/v2/test")
                conn3.putheader("Transfer-Encoding", "chunked")
                conn3.putheader("Content-Length", "2")
                conn3.endheaders(message_body=b"0\r\n\r\n")
                resp3 = conn3.getresponse()
                resp3.read()
                self.assertEqual(resp3.status, 400)
            finally:
                conn3.close()

    def test_wave1b_imds_alibaba_token_cache_cleanup_sharepoint_sync_mode_and_server_hardening(self) -> None:
        # 1. Alibaba Cloud IMDS 100.100.100.200 (and IPv4-mapped / NAT64 / DNS) blocked even with allow_private=True.
        for blocked in (
            "http://100.100.100.200/latest/meta-data/",
            "http://[::ffff:100.100.100.200]/latest/meta-data/",
            "http://[64:ff9b::100.100.100.200]/latest/meta-data/",
        ):
            with self.assertRaises(ValueError, msg=f"expected Alibaba IMDS block for {blocked}"):
                validate_upstream_url(blocked, allow_private=True)
        fake_ali = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("100.100.100.200", 80))]
        with mock.patch("common.socket.getaddrinfo", return_value=fake_ali):
            with self.assertRaises(ValueError):
                validate_upstream_url("http://ali-rebind.example/latest/meta-data/", allow_private=True)

        # 1b. 6to4 (2002::/16) and Teredo (2001:0000::/32) wrapped IMDS blocked even with allow_private=True.
        for wrapped_ip in (
            "2002:a9fe:a9fe::1",                        # 6to4 -> 169.254.169.254
            "2002:6464:64c8::1",                        # 6to4 -> 100.100.100.200 (Alibaba IMDS)
            "2001:0000:4136:e378:8000:63bf:5601:5601",  # Teredo -> ~169.254.169.254
            "2001:0000:4136:e378:8000:63bf:9b9b:9b37",  # Teredo -> ~100.100.100.200
        ):
            with self.assertRaises(ValueError, msg=f"expected transition IMDS literal block for {wrapped_ip}"):
                validate_upstream_url(f"http://[{wrapped_ip}]/latest/meta-data/", allow_private=True)
            fake_v6 = [(socket.AF_INET6, socket.SOCK_STREAM, 6, "", (wrapped_ip, 80, 0, 0))]
            with mock.patch("common.socket.getaddrinfo", return_value=fake_v6):
                with self.assertRaises(ValueError, msg=f"expected transition IMDS DNS block for {wrapped_ip}"):
                    validate_upstream_url("http://transition-rebind.example/latest/meta-data/", allow_private=True)

        # 2. TokenCache.get_or_fetch cleans up _inflight_locks on exception (no leak).
        cache = TokenCache()
        for i in range(10):
            with self.assertRaises(RuntimeError):
                cache.get_or_fetch(f"failing-key-{i}", lambda: (_ for _ in ()).throw(RuntimeError("oauth down")))
        self.assertEqual(len(cache._inflight_locks), 0, "_inflight_locks leaked entries on exception")

        # 3. SharePoint delta responses emit syncMode="incremental" (both demo and live modes).
        sp = ConfluenceSharePointPlugin()
        with _RunningPlugin(sp) as srv:
            # First page -> final page carrying deltaToken emits syncMode="incremental".
            cursor = ""
            final_page: Dict[str, Any] = {}
            while True:
                status, raw, _ = srv.request(
                    "POST",
                    "/v2/manifest",
                    {
                        "connectorId": "sp-conn",
                        "config": {"provider": "sharepoint", "useDemoData": True},
                        "cursor": cursor,
                        "pageSize": 2,
                    },
                )
                self.assertEqual(status, 200)
                final_page = json.loads(raw)
                if not final_page.get("hasMore"):
                    break
                cursor = final_page["nextCursor"]
            self.assertEqual(final_page.get("syncMode"), "incremental")
            delta_cursor = final_page["nextCursor"]

            # Subsequent call passing the deltaToken cursor ALSO emits syncMode="incremental".
            status, raw, _ = srv.request(
                "POST",
                "/v2/manifest",
                {
                    "connectorId": "sp-conn",
                    "config": {"provider": "sharepoint", "useDemoData": True},
                    "cursor": delta_cursor,
                    "pageSize": 2,
                },
            )
            self.assertEqual(status, 200)
            delta_page = json.loads(raw)
            self.assertEqual(delta_page.get("syncMode"), "incremental")

        # Live SharePoint delta page also emits syncMode="incremental".
        graph_reply = {
            "value": [{"id": "item_9", "name": "q4.md", "eTag": "e9", "parentReference": {"path": "/drive/root:/Docs"}}],
            "@odata.deltaLink": "https://graph.microsoft.com/v1.0/sites/s1/drive/root/delta?token=tok-next",
        }
        with mock.patch("confluence_sharepoint_plugin.validate_upstream_url"), mock.patch(
            "confluence_sharepoint_plugin.http_json_request", return_value=graph_reply
        ):
            live_page = sp.fetch_manifest_page(
                "sp-live",
                {"provider": "sharepoint", "siteId": "s1", "baseUrl": "https://graph.microsoft.com", "useDemoData": False},
                {"type": "bearer", "token": "tok"},
                cursor=encode_cursor({"deltaToken": "tok-prev"}),
                page_size=10,
                since="",
                max_items=50,
            )
            self.assertEqual(live_page.sync_mode, "incremental")
            self.assertEqual(live_page.to_dict().get("syncMode"), "incremental")

        # 4. PluginHTTPServer enforces request socket timeout and bounded concurrency (503 when saturated).
        entered = threading.Event()
        release = threading.Event()

        class _SlowTestPlugin(BaseConnectorPlugin):
            plugin_type = "slow_hardening_test"

            def config_schema(self) -> Dict[str, Any]:
                return {"type": "object", "properties": {}}

            def test_connection(self, connector_id: str, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> Dict[str, Any]:
                entered.set()
                release.wait(timeout=5.0)
                return {"ok": True, "message": "ok", "sampleCount": 0}

            def fetch_manifest_page(self, *args: Any, **kwargs: Any) -> ManifestPage:
                return ManifestPage(items=[])

            def fetch_file(self, *args: Any, **kwargs: Any) -> Tuple[bytes, str]:
                return b"", "text/plain"

        hardened = PluginHTTPServer(
            ("127.0.0.1", 0),
            _SlowTestPlugin(),
            allow_insecure_no_auth=True,
            request_timeout=0.2,
            max_workers=1,
        )
        t = threading.Thread(target=hardened.serve_forever, daemon=True)
        t.start()
        try:
            # 4a. Slowloris partial body times out with 408 instead of hanging forever.
            slow_sock = socket.create_connection(("127.0.0.1", hardened.server_port), timeout=2.0)
            try:
                slow_sock.sendall(
                    b"POST /v2/test HTTP/1.1\r\n"
                    b"Host: 127.0.0.1\r\n"
                    b"Content-Type: application/json\r\n"
                    b"Content-Length: 500\r\n\r\n"
                    b'{"partial":'
                )
                resp_raw = slow_sock.recv(4096)
                self.assertIn(b"408", resp_raw)
            finally:
                slow_sock.close()

            # 4b. Bounded concurrency: with max_workers=1, a 2nd concurrent request receives 503 immediately.
            def _run_blocking() -> int:
                req = urllib.request.Request(
                    f"http://127.0.0.1:{hardened.server_port}/v2/test",
                    data=b"{}",
                    headers={"Content-Type": "application/json"},
                    method="POST",
                )
                with urllib.request.urlopen(req, timeout=5) as r:
                    r.read()
                    return r.status

            holder_status: List[int] = []
            worker_t = threading.Thread(target=lambda: holder_status.append(_run_blocking()))
            worker_t.start()
            self.assertTrue(entered.wait(timeout=2.0), "first request did not reach handler")

            req2 = urllib.request.Request(
                f"http://127.0.0.1:{hardened.server_port}/healthz",
                method="GET",
            )
            with self.assertRaises(urllib.error.HTTPError) as ctx_503:
                urllib.request.urlopen(req2, timeout=2)
            self.assertEqual(ctx_503.exception.code, 503)

            release.set()
            worker_t.join(timeout=5)
            self.assertEqual(holder_status, [200])
        finally:
            release.set()
            hardened.shutdown()
            hardened.server_close()
            t.join(timeout=5)

    def test_confluence_read_restrictions_narrow_space_acl(self) -> None:
        plugin = ConfluenceSharePointPlugin()
        search_reply = {
            "results": [
                {
                    "id": "1001",
                    "title": "Public Space Page",
                    "space": {"key": "ENG"},
                    "version": {"number": 2},
                    "restrictions": {"read": {"restrictions": {"group": {"results": []}, "user": {"results": []}}}},
                },
                {
                    "id": "1002",
                    "title": "Restricted Security Page",
                    "space": {"key": "ENG"},
                    "version": {"number": 5},
                    "restrictions": {
                        "read": {
                            "restrictions": {
                                "group": {"results": [{"name": "sec-core"}]},
                                "user": {"results": [{"email": "ciso@corp.example"}]},
                            }
                        }
                    },
                },
                {
                    "id": "1003",
                    "title": "GDPR AccountId Restricted Page",
                    "space": {"key": "ENG"},
                    "version": {"number": 1},
                    "restrictions": {
                        "read": {
                            "restrictions": {
                                "group": {"results": []},
                                "user": {"results": [{"accountId": "557058:abc-123", "email": ""}]},
                            }
                        }
                    },
                },
                {
                    "id": "1004",
                    "title": "Child Under Restricted Ancestor",
                    "space": {"key": "ENG"},
                    "version": {"number": 1},
                    "ancestors": [
                        {
                            "id": "999",
                            "restrictions": {
                                "read": {
                                    "restrictions": {
                                        "group": {"results": [{"name": "exec-only"}]},
                                        "user": {"results": []},
                                    }
                                }
                            },
                        }
                    ],
                    "restrictions": {"read": {"restrictions": {"group": {"results": []}, "user": {"results": []}}}},
                },
                {
                    "id": "1005",
                    "title": "Unresolvable Restriction Fail Closed",
                    "space": {"key": "ENG"},
                    "version": {"number": 1},
                    "restrictions": {
                        "read": {
                            "restrictions": {
                                "group": {"results": [{}], "size": 1},
                                "user": {"results": []},
                            }
                        }
                    },
                },
            ],
            "_links": {},
        }
        with mock.patch("confluence_sharepoint_plugin.validate_upstream_url"), mock.patch(
            "confluence_sharepoint_plugin.http_json_request", return_value=search_reply
        ):
            page = plugin.fetch_manifest_page(
                "conf-live",
                {"provider": "confluence", "baseUrl": "https://wiki.corp.example", "useDemoData": False},
                {"type": "bearer", "token": "tok"},
                cursor="",
                page_size=10,
                since="",
                max_items=50,
            )
        self.assertEqual(len(page.items), 5)
        unrestricted_acl = page.items[0]["acl"]
        self.assertEqual(unrestricted_acl["groups"], ["confluence:space:ENG"])
        self.assertNotIn("users", unrestricted_acl)

        restricted_acl = page.items[1]["acl"]
        self.assertEqual(restricted_acl["groups"], ["confluence:group:sec-core"])
        self.assertEqual(restricted_acl["users"], ["ciso@corp.example"])
        self.assertNotIn("confluence:space:ENG", restricted_acl["groups"])

        gdpr_acl = page.items[2]["acl"]
        self.assertEqual(gdpr_acl["users"], ["confluence:account:557058:abc-123"])
        self.assertNotIn("groups", gdpr_acl)

        ancestor_acl = page.items[3]["acl"]
        self.assertEqual(ancestor_acl["groups"], ["confluence:group:exec-only"])
        self.assertNotIn("confluence:space:ENG", ancestor_acl["groups"])

        unresolved_acl = page.items[4]["acl"]
        self.assertEqual(unresolved_acl["groups"], ["confluence:restricted:unresolved"])
        self.assertNotIn("confluence:space:ENG", unresolved_acl["groups"])

    def test_p1_10_pinned_dns_rebinding_sni_and_proxy_bypass(self) -> None:
        # 1. DNS rebinding TOCTOU: getaddrinfo is called ONCE and socket dials that exact IP,
        #    never re-resolving to a rebound loopback IP on a 2nd lookup.
        class _FakePinnedSocket:
            def __init__(self, family: int, socktype: int, proto: int) -> None:
                self.family = family
                self.socktype = socktype
                self.proto = proto
                self.connected_to: Optional[Any] = None
                self.closed = False
                self._buf = b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok"
                self._pos = 0

            def settimeout(self, _t: Any) -> None:
                pass

            def bind(self, _addr: Any) -> None:
                pass

            def connect(self, sockaddr: Any) -> None:
                self.connected_to = sockaddr

            def sendall(self, _data: bytes) -> None:
                pass

            def makefile(self, mode: str = "rb", *_args: Any, **_kwargs: Any) -> Any:
                import io

                return io.BytesIO(self._buf)

            def close(self) -> None:
                self.closed = True

        dialed: List[Any] = []
        created_sockets: List[_FakePinnedSocket] = []

        def _fake_socket_ctor(family: int, socktype: int, proto: int = 0) -> _FakePinnedSocket:
            s = _FakePinnedSocket(family, socktype, proto)
            orig_connect = s.connect

            def _track(addr: Any) -> None:
                dialed.append(addr)
                orig_connect(addr)

            s.connect = _track  # type: ignore[method-assign]
            created_sockets.append(s)
            return s

        rebind_answers = [
            [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 80))],
            [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("127.0.0.1", 80))],
        ]
        prev_proxy = os.environ.get("HTTP_PROXY")
        os.environ["HTTP_PROXY"] = "http://127.0.0.1:9999"
        try:
            with mock.patch("common.socket.getaddrinfo", side_effect=rebind_answers) as mock_dns, mock.patch(
                "common.socket.socket", side_effect=_fake_socket_ctor
            ):
                body, ct = http_bytes_request("GET", "http://rebind.example/doc", allow_private=False)
                self.assertEqual(body, b"ok")
                self.assertEqual(ct, "text/plain")
                self.assertEqual(mock_dns.call_count, 1, "DNS must be resolved exactly once per request")
                self.assertEqual(dialed, [("93.184.216.34", 80)])
        finally:
            if prev_proxy is None:
                os.environ.pop("HTTP_PROXY", None)
            else:
                os.environ["HTTP_PROXY"] = prev_proxy

        # 2. Mixed DNS answer containing ANY private/loopback IP must fail closed BEFORE dialing.
        dialed.clear()
        mixed_dns = [
            (socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 443)),
            (socket.AF_INET, socket.SOCK_STREAM, 6, "", ("127.0.0.1", 443)),
        ]
        with mock.patch("common.socket.getaddrinfo", return_value=mixed_dns), mock.patch(
            "common.socket.socket", side_effect=_fake_socket_ctor
        ):
            with self.assertRaises(ValueError):
                http_bytes_request("GET", "https://dual-evil.example/api", allow_private=False)
            self.assertEqual(dialed, [], "must never dial socket when any resolved IP is blocked")

        # 3. _PinnedHTTPSConnection dials pinned IP directly and passes original hostname as TLS server_hostname.
        dialed.clear()
        sni_hosts: List[str] = []

        class _FakeSSLContext:
            verify_mode = ssl.CERT_REQUIRED
            check_hostname = True

            def wrap_socket(self, sock: Any, *, server_hostname: str = "") -> Any:
                sni_hosts.append(server_hostname)
                return sock

        public_v4 = [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 443))]
        with mock.patch("common.socket.getaddrinfo", return_value=public_v4) as mock_dns, mock.patch(
            "common.socket.socket", side_effect=_fake_socket_ctor
        ):
            conn = plugin_common._PinnedHTTPSConnection(
                "api.example.com", 443, allow_private=False, context=_FakeSSLContext()  # type: ignore[arg-type]
            )
            conn.connect()
            self.assertEqual(mock_dns.call_count, 1)
            self.assertEqual(dialed, [("93.184.216.34", 443)])
            self.assertEqual(sni_hosts, ["api.example.com"])

    def test_p1_10_fail_closed_auth_and_empty_secret(self) -> None:
        # 1. verify_signature fails closed on empty/whitespace secret.
        for empty_sec in ("", "   "):
            ok, reason = verify_signature(empty_sec, "1735571846", "POST", "/v2/test", b"{}", "sha256=deadbeef")
            self.assertFalse(ok)
            self.assertTrue(reason)

        # 2. PluginHTTPServer fails closed without configured auth unless allow_insecure_no_auth=True.
        plugin = FeishuConnectorPlugin()
        with self.assertRaises(ValueError):
            PluginHTTPServer(("127.0.0.1", 0), plugin)

        # Partial static auth (header without secret or secret without header) must raise ValueError.
        with self.assertRaises(ValueError):
            PluginHTTPServer(("127.0.0.1", 0), plugin, auth_header="X-Plugin-Auth", auth_secret="")
        with self.assertRaises(ValueError):
            PluginHTTPServer(("127.0.0.1", 0), plugin, auth_header="", auth_secret="secret-only")
        with self.assertRaises(ValueError):
            PluginHTTPServer(("127.0.0.1", 0), plugin, auth_header="X-Plugin-Auth", allow_insecure_no_auth=True)

        # Signing-secret-only, static-header-only, and explicit opt-in all construct cleanly.
        for kwargs in (
            {"signing_secret": "hmac-only"},
            {"auth_header": "X-Auth", "auth_secret": "tok-only"},
            {"allow_insecure_no_auth": True},
        ):
            srv = PluginHTTPServer(("127.0.0.1", 0), plugin, **kwargs)  # type: ignore[arg-type]
            srv.server_close()

        # 3. serve_plugin fails fast (SystemExit code 2) when auth env vars are absent without --allow-insecure-no-auth.
        clean_env = {
            k: v
            for k, v in os.environ.items()
            if k not in ("CONNECTOR_PLUGIN_SIGNING_SECRET", "CONNECTOR_PLUGIN_AUTH_HEADER", "CONNECTOR_PLUGIN_AUTH_SECRET")
        }
        with mock.patch.dict(os.environ, clean_env, clear=True), mock.patch.object(sys, "argv", ["plugin.py"]):
            with self.assertRaises(SystemExit) as exit_ctx:
                serve_plugin(plugin, default_port=9999)
            self.assertEqual(exit_ctx.exception.code, 2)

    def test_p1_10_upstream_http_error_mapping_and_token_cache_invalidation(self) -> None:
        # 1. TokenCache.invalidate and invalidate_if_matches semantics.
        clock = [10.0]
        cache = TokenCache(now_fn=lambda: clock[0])
        cache.set("k1", "tok-old", 300.0)
        self.assertFalse(cache.invalidate_if_matches("k1", "tok-wrong"))
        self.assertEqual(cache.get("k1"), "tok-old")
        self.assertTrue(cache.invalidate_if_matches("k1", "tok-old"))
        self.assertIsNone(cache.get("k1"))

        cache.set("k2", "tok-a", 300.0)
        cache.invalidate("k2")
        self.assertIsNone(cache.get("k2"))

        # 2. UpstreamHTTPError raised from http_bytes_request + mapped in PluginHTTPServer.do_POST without leaking secrets.
        class _StatusUpstream(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def do_GET(self) -> None:  # noqa: N802
                code = int(self.path.strip("/") or "500")
                body = b'{"secret_token":"LEAK_ME_NOT_999"}'
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                if code == 429:
                    self.send_header("Retry-After", "42")
                elif code == 503:
                    self.send_header("Retry-After", "15")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        up = ThreadingHTTPServer(("127.0.0.1", 0), _StatusUpstream)
        t = threading.Thread(target=up.serve_forever, daemon=True)
        t.start()
        base_url = f"http://127.0.0.1:{up.server_port}"

        class _ProxyErrPlugin(BaseConnectorPlugin):
            plugin_type = "proxy_err_test"

            def config_schema(self) -> Dict[str, Any]:
                return {"type": "object", "properties": {}}

            def test_connection(self, connector_id: str, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> Dict[str, Any]:
                code = config.get("code")
                if code == "timeout":
                    raise UpstreamHTTPError(504, "upstream timeout secret=ABC")
                http_bytes_request("GET", f"{base_url}/{code}", allow_private=True)
                return {"ok": True}

            def fetch_manifest_page(self, *args: Any, **kwargs: Any) -> ManifestPage:
                return ManifestPage(items=[])

            def fetch_file(self, *args: Any, **kwargs: Any) -> Tuple[bytes, str]:
                return b"", "text/plain"

        try:
            with _RunningPlugin(_ProxyErrPlugin()) as srv:
                cases = [
                    (401, 401, None),
                    (403, 403, None),
                    (404, 404, None),
                    (429, 429, "42"),
                    (500, 502, None),
                    (503, 503, "15"),
                    ("timeout", 504, None),
                ]
                for upstream_code, expected_status, expected_ra in cases:
                    payload = json.dumps({"connectorId": "c1", "config": {"code": upstream_code}}).encode("utf-8")
                    ts = str(int(time.time()))
                    sig = sign_request(srv.signing_secret, ts, "POST", "/v2/test", payload)
                    req = urllib.request.Request(
                        srv.base_url + "/v2/test",
                        data=payload,
                        headers={
                            "Content-Type": "application/json",
                            srv.auth_header: srv.auth_secret,
                            SIGNATURE_TIMESTAMP_HEADER: ts,
                            SIGNATURE_HEADER: sig,
                        },
                        method="POST",
                    )
                    with self.assertRaises(urllib.error.HTTPError) as ctx:
                        urllib.request.urlopen(req, timeout=5)
                    err = ctx.exception
                    raw = err.read().decode("utf-8")
                    self.assertEqual(err.code, expected_status, f"upstream={upstream_code}")
                    self.assertNotIn("LEAK_ME_NOT_999", raw)
                    if expected_ra is not None:
                        self.assertEqual(err.headers.get("Retry-After"), expected_ra)
        finally:
            up.shutdown()
            up.server_close()
            t.join(timeout=5)

    def test_p1_10_token_refresh_retry_once_feishu_wecom_dingtalk(self) -> None:
        state = {
            "feishu_mints": 0,
            "wecom_mints": 0,
            "dingtalk_mints": 0,
            "fail_all": False,
        }

        class _RefreshingUpstream(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def _json(self, status: int, obj: Dict[str, Any]) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                if length:
                    self.rfile.read(length)
                parsed = urllib.parse.urlsplit(self.path)
                qs = urllib.parse.parse_qs(parsed.query)
                if parsed.path == "/open-apis/auth/v3/tenant_access_token/internal":
                    state["feishu_mints"] += 1
                    self._json(200, {"code": 0, "tenant_access_token": f"t-f-{state['feishu_mints']}", "expire": 7200})
                    return
                if parsed.path == "/v1.0/oauth2/accessToken":
                    state["dingtalk_mints"] += 1
                    self._json(200, {"accessToken": f"dt-{state['dingtalk_mints']}", "expireIn": 7200})
                    return
                if parsed.path == "/cgi-bin/wedoc/document/get":
                    tok = (qs.get("access_token") or [""])[0]
                    if state["fail_all"] or tok == "wc-1":
                        self._json(200, {"errcode": 42001, "errmsg": "access_token expired"})
                        return
                    self._json(200, {"errcode": 0, "document": {"title": "Refreshed WeCom Doc"}})
                    return
                self._json(404, {})

            def do_GET(self) -> None:  # noqa: N802
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/open-apis/docx/v1/documents/doc1/raw_content":
                    auth = self.headers.get("Authorization", "")
                    if state["fail_all"] or auth == "Bearer t-f-1":
                        self._json(200, {"code": 99991663, "msg": "tenant_access_token invalid"})
                        return
                    self._json(200, {"code": 0, "data": {"content": "# Refreshed Feishu"}})
                    return
                if parsed.path == "/cgi-bin/gettoken":
                    state["wecom_mints"] += 1
                    self._json(200, {"errcode": 0, "access_token": f"wc-{state['wecom_mints']}", "expires_in": 7200})
                    return
                if parsed.path == "/v1.0/doc/workspaces/ws1/docs/n1":
                    tok = self.headers.get("x-acs-dingtalk-access-token", "")
                    if state["fail_all"] or tok == "dt-1":
                        self._json(401, {"code": "InvalidAuthentication"})
                        return
                    self._json(200, {"content": "# Refreshed DingTalk"})
                    return
                self._json(404, {})

        up = ThreadingHTTPServer(("127.0.0.1", 0), _RefreshingUpstream)
        t = threading.Thread(target=up.serve_forever, daemon=True)
        t.start()
        base_url = f"http://127.0.0.1:{up.server_port}"
        prev_allow = os.environ.get("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM")
        try:
            os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = "1"

            # 1. Feishu: expired code 99991663 invalidates cached token and retries once -> succeeds.
            feishu = FeishuConnectorPlugin()
            f_cfg = {"apiBaseUrl": base_url, "appId": "cli_1", "spaceIds": ["spc1"], "useDemoData": False}
            f_cred = {"token": "sec-1"}
            raw_f, _ = feishu.fetch_file("c1", f_cfg, f_cred, {"id": "feishu:wiki:spc1:doc1"})
            self.assertEqual(raw_f, b"# Refreshed Feishu")
            self.assertEqual(state["feishu_mints"], 2)

            # 2. WeCom: errcode 42001 invalidates cached token and retries once -> succeeds.
            wecom = WeComConnectorPlugin()
            w_cfg = {"apiBaseUrl": base_url, "corpId": "ww1", "spaceIds": ["sp1"], "useDemoData": False}
            w_cred = {"token": "wsec-1"}
            raw_w, _ = wecom.fetch_file("c2", w_cfg, w_cred, {"id": "wecom:wedoc:sp1:d1"})
            self.assertIn(b"Refreshed WeCom Doc", raw_w)
            self.assertEqual(state["wecom_mints"], 2)

            # 3. DingTalk: HTTP 401 invalidates cached token and retries once -> succeeds.
            dt = DingTalkConnectorPlugin()
            d_cfg = {"apiBaseUrl": base_url, "appKey": "dk1", "operatorId": "op1", "workspaceIds": ["ws1"], "useDemoData": False}
            d_cred = {"token": "dsec-1"}
            raw_d, _ = dt.fetch_file("c3", d_cfg, d_cred, {"id": "dingtalk:ws1:n1"})
            self.assertEqual(raw_d, b"# Refreshed DingTalk")
            self.assertEqual(state["dingtalk_mints"], 2)

            # 4. If retry ALSO fails with 401 / expired code, all 3 propagate UpstreamHTTPError(401) (no infinite loop).
            state["fail_all"] = True
            with self.assertRaises(UpstreamHTTPError) as f_err:
                feishu.fetch_file("c1", f_cfg, f_cred, {"id": "feishu:wiki:spc1:doc1"})
            self.assertEqual(f_err.exception.status, 401)
            self.assertEqual(state["feishu_mints"], 3)

            with self.assertRaises(UpstreamHTTPError) as w_err:
                wecom.fetch_file("c2", w_cfg, w_cred, {"id": "wecom:wedoc:sp1:d1"})
            self.assertEqual(w_err.exception.status, 401)
            self.assertEqual(state["wecom_mints"], 3)

            with self.assertRaises(UpstreamHTTPError) as d_err:
                dt.fetch_file("c3", d_cfg, d_cred, {"id": "dingtalk:ws1:n1"})
            self.assertEqual(d_err.exception.status, 401)
            self.assertEqual(state["dingtalk_mints"], 3)
        finally:
            if prev_allow is None:
                os.environ.pop("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM", None)
            else:
                os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = prev_allow
            up.shutdown()
            up.server_close()
            t.join(timeout=5)

    def test_p1_10_live_cursor_pagination_and_bounded_test_connection(self) -> None:
        calls: Dict[str, List[Any]] = {"feishu": [], "wecom": [], "dingtalk": []}

        class _PagedUpstream(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def _json(self, obj: Dict[str, Any]) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self) -> None:  # noqa: N802
                parsed = urllib.parse.urlsplit(self.path)
                qs = urllib.parse.parse_qs(parsed.query)
                if parsed.path == "/open-apis/wiki/v2/spaces/s1/nodes":
                    pt = (qs.get("page_token") or [""])[0]
                    ps = int((qs.get("page_size") or ["50"])[0])
                    calls["feishu"].append(("s1", pt, ps))
                    if not pt:
                        self._json({
                            "code": 0,
                            "data": {
                                "items": [{"obj_token": "f1", "obj_type": "docx", "title": "F1", "obj_edit_time": "1"}],
                                "has_more": True,
                                "page_token": "tok_p2",
                            },
                        })
                    else:
                        self._json({
                            "code": 0,
                            "data": {
                                "items": [{"obj_token": "f2", "obj_type": "docx", "title": "F2", "obj_edit_time": "2"}],
                                "has_more": False,
                            },
                        })
                    return
                if parsed.path == "/open-apis/wiki/v2/spaces/s2/nodes":
                    ps = int((qs.get("page_size") or ["50"])[0])
                    calls["feishu"].append(("s2", "", ps))
                    self._json({
                        "code": 0,
                        "data": {
                            "items": [{"obj_token": "f3", "obj_type": "docx", "title": "F3", "obj_edit_time": "3"}],
                            "has_more": False,
                        },
                    })
                    return
                if parsed.path.startswith("/open-apis/drive/v1/permissions/"):
                    self._json({"code": 0, "data": {"items": []}})
                    return
                if parsed.path == "/cgi-bin/gettoken":
                    self._json({"errcode": 0, "access_token": "wc-tok", "expires_in": 7200})
                    return
                if parsed.path.startswith("/v2.0/wiki/workspaces/"):
                    self._json({"members": []})
                    return
                if parsed.path == "/v2.0/wiki/nodes":
                    ws = (qs.get("parentNodeId") or [""])[0]
                    nt = (qs.get("nextToken") or [""])[0]
                    mr = int((qs.get("maxResults") or ["50"])[0])
                    calls["dingtalk"].append((ws, nt, mr))
                    if ws == "w1" and not nt:
                        self._json({"nodes": [{"nodeId": "d1", "name": "D1", "type": "DOC"}], "nextToken": "dt_p2"})
                    elif ws == "w1":
                        self._json({"nodes": [{"nodeId": "d2", "name": "D2", "type": "DOC"}]})
                    else:
                        self._json({"nodes": [{"nodeId": "d3", "name": "D3", "type": "DOC"}]})
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8")) if length else {}
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/open-apis/auth/v3/tenant_access_token/internal":
                    self._json({"code": 0, "tenant_access_token": "t-feishu", "expire": 7200})
                    return
                if parsed.path == "/v1.0/oauth2/accessToken":
                    self._json({"accessToken": "dt-tok", "expireIn": 7200})
                    return
                if parsed.path == "/cgi-bin/wedrive/space_info":
                    self._json({"errcode": 0, "space_info": {"auth_list": {"auth_info": []}}})
                    return
                if parsed.path == "/cgi-bin/wedrive/file_list":
                    sp = body["spaceid"]
                    start = body["start"]
                    lim = body["limit"]
                    calls["wecom"].append((sp, start, lim))
                    if sp == "sp1" and start == 0:
                        self._json({
                            "errcode": 0,
                            "has_more": True,
                            "next_start": 1,
                            "file_list": {"item": [{"fileid": "w1", "file_name": "a.md", "file_type": 2, "mtime": 1}]},
                        })
                    elif sp == "sp1":
                        self._json({
                            "errcode": 0,
                            "has_more": False,
                            "file_list": {"item": [{"fileid": "w2", "file_name": "b.md", "file_type": 2, "mtime": 2}]},
                        })
                    else:
                        self._json({
                            "errcode": 0,
                            "has_more": False,
                            "file_list": {"item": [{"fileid": "w3", "file_name": "c.md", "file_type": 2, "mtime": 3}]},
                        })
                    return
                self.send_response(404)
                self.end_headers()

        up = ThreadingHTTPServer(("127.0.0.1", 0), _PagedUpstream)
        t = threading.Thread(target=up.serve_forever, daemon=True)
        t.start()
        base_url = f"http://127.0.0.1:{up.server_port}"
        prev_allow = os.environ.get("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM")
        try:
            os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = "1"

            # 1. Feishu single-page live pagination across 2 spaces (3 pages total) + bounded test_connection.
            feishu = FeishuConnectorPlugin()
            f_cfg = {"apiBaseUrl": base_url, "appId": "cli_1", "spaceIds": ["s1", "s2"], "useDemoData": False}
            f_cred = {"token": "sec"}
            test_f = feishu.test_connection("c1", f_cfg, f_cred)
            self.assertTrue(test_f["ok"])
            self.assertEqual(test_f["sampleCount"], 1)
            self.assertEqual(calls["feishu"], [("s1", "", 5)], "test_connection must fetch only 1 bounded page")

            calls["feishu"].clear()
            f_ids: List[str] = []
            cursor = ""
            for page_no in range(3):
                p = feishu.fetch_manifest_page("c1", f_cfg, f_cred, cursor=cursor, page_size=10, since="", max_items=10)
                self.assertEqual(len(calls["feishu"]), page_no + 1, "each manifest call must fetch only 1 upstream page")
                f_ids.extend(it["id"] for it in p.items)
                if page_no < 2:
                    self.assertTrue(p.has_more)
                    dec = decode_cursor(p.next_cursor)
                    self.assertIn("spaceIdx", dec)
                    self.assertIn("pageToken", dec)
                    cursor = p.next_cursor
                else:
                    self.assertFalse(p.has_more)
                    self.assertEqual(p.next_cursor, "")
            self.assertEqual(f_ids, ["feishu:wiki:s1:f1", "feishu:wiki:s1:f2", "feishu:wiki:s2:f3"])

            # 2. WeCom single-page live pagination across 2 spaces (3 pages total) + bounded test_connection.
            wecom = WeComConnectorPlugin()
            w_cfg = {"apiBaseUrl": base_url, "corpId": "ww1", "spaceIds": ["sp1", "sp2"], "useDemoData": False}
            w_cred = {"token": "sec"}
            test_w = wecom.test_connection("c2", w_cfg, w_cred)
            self.assertTrue(test_w["ok"])
            self.assertEqual(test_w["sampleCount"], 1)
            self.assertEqual(calls["wecom"], [("sp1", 0, 5)], "test_connection must fetch only 1 bounded page")

            calls["wecom"].clear()
            w_ids: List[str] = []
            cursor = ""
            for page_no in range(3):
                p = wecom.fetch_manifest_page("c2", w_cfg, w_cred, cursor=cursor, page_size=10, since="", max_items=10)
                self.assertEqual(len(calls["wecom"]), page_no + 1, "each manifest call must fetch only 1 upstream page")
                w_ids.extend(it["id"] for it in p.items)
                if page_no < 2:
                    self.assertTrue(p.has_more)
                    dec = decode_cursor(p.next_cursor)
                    self.assertIn("spaceIdx", dec)
                    self.assertIn("start", dec)
                    cursor = p.next_cursor
                else:
                    self.assertFalse(p.has_more)
            self.assertEqual(w_ids, ["wecom:wedrive:sp1:w1", "wecom:wedrive:sp1:w2", "wecom:wedrive:sp2:w3"])

            # 3. DingTalk single-page live pagination across 2 workspaces (3 pages total) + bounded test_connection.
            dt = DingTalkConnectorPlugin()
            d_cfg = {
                "apiBaseUrl": base_url,
                "appKey": "dk1",
                "operatorId": "op1",
                "workspaceIds": ["w1", "w2"],
                "useDemoData": False,
            }
            d_cred = {"token": "sec"}
            test_d = dt.test_connection("c3", d_cfg, d_cred)
            self.assertTrue(test_d["ok"])
            self.assertEqual(test_d["sampleCount"], 1)
            self.assertEqual(calls["dingtalk"], [("w1", "", 5)], "test_connection must fetch only 1 bounded page")

            calls["dingtalk"].clear()
            d_ids: List[str] = []
            cursor = ""
            for page_no in range(3):
                p = dt.fetch_manifest_page("c3", d_cfg, d_cred, cursor=cursor, page_size=10, since="", max_items=10)
                self.assertEqual(len(calls["dingtalk"]), page_no + 1, "each manifest call must fetch only 1 upstream page")
                d_ids.extend(it["id"] for it in p.items)
                if page_no < 2:
                    self.assertTrue(p.has_more)
                    dec = decode_cursor(p.next_cursor)
                    self.assertIn("wsIdx", dec)
                    self.assertIn("nextToken", dec)
                    cursor = p.next_cursor
                else:
                    self.assertFalse(p.has_more)
            self.assertEqual(d_ids, ["dingtalk:w1:d1", "dingtalk:w1:d2", "dingtalk:w2:d3"])

            # 4. Confluence & SharePoint clamp page_size = min(page_size, max_items).
            csp = ConfluenceSharePointPlugin()
            seen_urls: List[str] = []

            def _capture_json(_method: str, url: str, **_kwargs: Any) -> Dict[str, Any]:
                seen_urls.append(url)
                return {"results": [], "value": [], "_links": {}}

            with mock.patch("confluence_sharepoint_plugin.validate_upstream_url"), mock.patch(
                "confluence_sharepoint_plugin.http_json_request", side_effect=_capture_json
            ):
                csp.fetch_manifest_page(
                    "c4",
                    {"provider": "confluence", "baseUrl": "https://wiki.example.com", "useDemoData": False},
                    {"type": "bearer", "token": "tok"},
                    cursor="",
                    page_size=100,
                    since="",
                    max_items=7,
                )
                csp.fetch_manifest_page(
                    "c5",
                    {"provider": "sharepoint", "baseUrl": "https://graph.microsoft.com", "siteId": "s1", "useDemoData": False},
                    {"type": "bearer", "token": "tok"},
                    cursor="",
                    page_size=100,
                    since="",
                    max_items=7,
                )
            self.assertIn("limit=7", seen_urls[0])
            self.assertIn("%24top=7", seen_urls[1])
        finally:
            if prev_allow is None:
                os.environ.pop("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM", None)
            else:
                os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = prev_allow
            up.shutdown()
            up.server_close()
            t.join(timeout=5)

    def test_p1_10_use_demo_data_defaults_false_and_fails_closed(self) -> None:
        plugins: List[Tuple[BaseConnectorPlugin, Dict[str, Any]]] = [
            (FeishuConnectorPlugin(), {}),
            (WeComConnectorPlugin(), {}),
            (DingTalkConnectorPlugin(), {}),
            (ConfluenceSharePointPlugin(), {"provider": "confluence"}),
            (ConfluenceSharePointPlugin(), {"provider": "sharepoint"}),
        ]
        for plugin, base_cfg in plugins:
            schema = plugin.config_schema()
            self.assertIs(
                schema["properties"]["useDemoData"]["default"],
                False,
                f"{plugin.plugin_type} schema useDemoData default must be False",
            )
            # Without explicit useDemoData=True and without live credentials, all 3 operations fail closed (HTTP 400).
            with _RunningPlugin(plugin) as srv:
                for bad_cfg in (base_cfg, {**base_cfg, "useDemoData": False}, {**base_cfg, "useDemoData": "true"}):
                    st_test, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1", "config": bad_cfg})
                    self.assertEqual(st_test, 400, f"{plugin.plugin_type} /v2/test must fail closed for {bad_cfg}")
                    st_man, _, _ = srv.request("POST", "/v2/manifest", {"connectorId": "c1", "config": bad_cfg})
                    self.assertEqual(st_man, 400, f"{plugin.plugin_type} /v2/manifest must fail closed for {bad_cfg}")
                    st_fetch, _, _ = srv.request(
                        "POST",
                        "/v2/fetch",
                        {"connectorId": "c1", "config": bad_cfg, "item": {"id": "some:item:1"}},
                    )
                    self.assertEqual(st_fetch, 400, f"{plugin.plugin_type} /v2/fetch must fail closed for {bad_cfg}")

    def test_p1_10_adversarial_review_fixes(self) -> None:
        # 1. High #9: IPv6 zone-ID IMDS bypass blocked (even allow_private=True), while [::1] works under allow_private=True.
        for zone_url in (
            "http://[fe80::1%25eth0]/latest/meta-data/",
            "http://[::ffff:169.254.169.254%25lo]/latest/meta-data/",
            "http://[fe80::1%eth0]/",
        ):
            with self.assertRaises(ValueError, msg=f"zone URL must be blocked: {zone_url}"):
                validate_upstream_url(zone_url, allow_private=True)

        parsed_v6_lo = validate_upstream_url("http://[::1]:8080/api", allow_private=True)
        self.assertEqual(parsed_v6_lo.hostname, "::1")
        with self.assertRaises(ValueError):
            validate_upstream_url("http://[::1]:8080/api", allow_private=False)

        # 2. Medium #13 & Low #15: invalid ports, url_origin default-port normalization, TokenCache NaN/inf/clamp.
        for bad_port_url in ("https://example.com:99999/api", "https://example.com:abc/api"):
            with self.assertRaises(ValueError):
                validate_upstream_url(bad_port_url, resolve_dns=False)
        self.assertEqual(url_origin("https://open.feishu.cn:443/x"), url_origin("https://open.feishu.cn/y"))
        self.assertEqual(url_origin("http://api.example.com:80/x"), url_origin("http://api.example.com/y"))

        clock = [100.0]
        cache = TokenCache(now_fn=lambda: clock[0])
        cache.set("nan-k", "tok", float("nan"))
        cache.set("inf-k", "tok", float("inf"))
        self.assertIsNone(cache.get("nan-k"))
        self.assertIsNone(cache.get("inf-k"))
        cache.set("big-k", "tok-clamped", 10_000_000.0)
        clock[0] = 100.0 + 86400.0
        self.assertIsNone(cache.get("big-k"), "TTL must be clamped to <= 86400s")

        # 3. High #8: parse_timestamp_utc & is_updated_since compare Unix sec/ms against ISO-8601 cleanly.
        self.assertIsNotNone(parse_timestamp_utc("2026-03-01T00:00:00Z"))
        self.assertFalse(is_updated_since("1700000000", "2026-01-01T00:00:00Z"))
        self.assertTrue(is_updated_since("1772342400", "2026-01-01T00:00:00Z"))
        self.assertTrue(is_updated_since(1772342400000, "2026-01-01T00:00:00Z"))
        self.assertFalse(is_updated_since(1700000000000, "2026-01-01T00:00:00Z"))

        # 4. Critical #4, High #8, High #9, Medium #13/#14, Low #16 end-to-end against mock upstream.
        mode = {"feishu_nodes_code": 0, "feishu_perm_code": 0, "feishu_doc_code": 0, "wecom_list_err": 0, "wecom_info_err": 0}

        class _AdversarialUpstream(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                pass

            def _json(self, obj: Any, status: int = 200) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self) -> None:  # noqa: N802
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/bad-json":
                    body = b"<html>not json</html>"
                    self.send_response(200)
                    self.send_header("Content-Type", "text/html")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if parsed.path == "/json-array":
                    self._json([1, 2, 3])
                    return
                if parsed.path == "/open-apis/wiki/v2/spaces/s1/nodes":
                    if mode["feishu_nodes_code"]:
                        self._json({"code": mode["feishu_nodes_code"], "msg": "SECRET_INTERNAL_FEISHU_ERR"})
                        return
                    self._json({
                        "code": 0,
                        "data": {
                            "items": [
                                {"obj_token": "old_doc", "obj_type": "docx", "title": "Old", "obj_edit_time": "1700000000"},
                                {"obj_token": "new_doc", "obj_type": "docx", "title": "New", "obj_edit_time": "1772342400"},
                            ],
                            "has_more": False,
                        },
                    })
                    return
                if parsed.path.startswith("/open-apis/drive/v1/permissions/"):
                    if mode["feishu_perm_code"]:
                        self._json({"code": mode["feishu_perm_code"], "msg": "SECRET_PERM_ERR"})
                        return
                    self._json({"code": 0, "data": {"items": []}})
                    return
                if parsed.path == "/open-apis/docx/v1/documents/new_doc/raw_content":
                    if mode["feishu_doc_code"]:
                        self._json({"code": mode["feishu_doc_code"], "msg": "SECRET_DOC_ERR"})
                        return
                    self._json({"code": 0, "data": {"content": "# ok"}})
                    return
                if parsed.path == "/cgi-bin/gettoken":
                    self._json({"errcode": 0, "access_token": "wc-tok", "expires_in": 7200})
                    return
                if parsed.path == "/redirect-to-evil":
                    self.send_response(302)
                    self.send_header("Location", "https://attacker.example/steal.bin")
                    self.end_headers()
                    return
                self._json({}, status=404)

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                if length:
                    self.rfile.read(length)
                parsed = urllib.parse.urlsplit(self.path)
                if parsed.path == "/open-apis/auth/v3/tenant_access_token/internal":
                    self._json({"code": 0, "tenant_access_token": "t-f-adv", "expire": 7200})
                    return
                if parsed.path == "/cgi-bin/wedrive/space_info":
                    if mode["wecom_info_err"]:
                        self._json({"errcode": mode["wecom_info_err"], "errmsg": "SECRET_WECOM_INFO"})
                        return
                    self._json({"errcode": 0, "space_info": {"auth_list": {"auth_info": []}}})
                    return
                if parsed.path == "/cgi-bin/wedrive/file_list":
                    if mode["wecom_list_err"]:
                        self._json({"errcode": mode["wecom_list_err"], "errmsg": "SECRET_WECOM_LIST"})
                        return
                    self._json({
                        "errcode": 0,
                        "has_more": False,
                        "next_start": "",
                        "file_list": {
                            "item": [
                                {"fileid": "old_f", "file_name": "old.md", "file_type": 2, "mtime": 1700000000},
                                {"fileid": "new_f", "file_name": "new.md", "file_type": 2, "mtime": 1772342400},
                            ]
                        },
                    })
                    return
                if parsed.path == "/cgi-bin/wedrive/file_download":
                    host = self.headers.get("Host")
                    self._json({"errcode": 0, "download_url": f"http://{host}/redirect-to-evil"})
                    return
                self._json({}, status=404)

        up = ThreadingHTTPServer(("127.0.0.1", 0), _AdversarialUpstream)
        t = threading.Thread(target=up.serve_forever, daemon=True)
        t.start()
        base_url = f"http://127.0.0.1:{up.server_port}"
        prev_allow = os.environ.get("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM")
        try:
            os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = "1"

            # Medium #13: Non-JSON and non-object JSON raise UpstreamHTTPError(502).
            for path in ("/bad-json", "/json-array"):
                with self.assertRaises(UpstreamHTTPError) as je:
                    http_json_request("GET", f"{base_url}{path}", allow_private=True)
                self.assertEqual(je.exception.status, 502)

            # High #8 + Low #16: Feishu filters Unix epoch obj_edit_time against ISO-8601 `since` & omits demo default_acl.
            feishu = FeishuConnectorPlugin()
            self.assertNotIn("folderTokens", feishu.config_schema()["properties"])
            f_cfg = {"apiBaseUrl": base_url, "appId": "cli_1", "spaceIds": ["s1"], "useDemoData": False}
            f_cred = {"token": "sec"}
            f_page = feishu.fetch_manifest_page(
                "c1", f_cfg, f_cred, cursor="", page_size=10, since="2026-01-01T00:00:00Z", max_items=10
            )
            self.assertEqual([it["id"] for it in f_page.items], ["feishu:wiki:s1:new_doc"])
            self.assertIsNone(f_page.default_acl, "live Feishu manifest must not emit demo placeholder default_acl")

            # Critical #4: Feishu HTTP 200 non-zero codes raise UpstreamHTTPError with mapped status & no secret leak.
            mode["feishu_nodes_code"] = 99991400
            with self.assertRaises(UpstreamHTTPError) as fn_err:
                feishu.fetch_manifest_page("c1", f_cfg, f_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(fn_err.exception.status, 429)
            self.assertNotIn("SECRET_INTERNAL_FEISHU_ERR", str(fn_err.exception))
            mode["feishu_nodes_code"] = 0

            mode["feishu_perm_code"] = 99991672
            with self.assertRaises(UpstreamHTTPError) as fp_err:
                feishu.fetch_manifest_page("c1", f_cfg, f_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(fp_err.exception.status, 403)
            self.assertNotIn("SECRET_PERM_ERR", str(fp_err.exception))
            mode["feishu_perm_code"] = 0

            mode["feishu_doc_code"] = 1770002
            with self.assertRaises(UpstreamHTTPError) as fd_err:
                feishu.fetch_file("c1", f_cfg, f_cred, {"id": "feishu:wiki:s1:new_doc"})
            self.assertEqual(fd_err.exception.status, 404)
            mode["feishu_doc_code"] = 0

            # High #8 + Low #16: WeCom filters mtime against ISO-8601 `since` & handles next_start="" defensively.
            wecom = WeComConnectorPlugin()
            w_cfg = {"apiBaseUrl": base_url, "corpId": "ww1", "spaceIds": ["sp1"], "useDemoData": False}
            w_cred = {"token": "sec"}
            w_page = wecom.fetch_manifest_page(
                "c2", w_cfg, w_cred, cursor="", page_size=10, since="2026-01-01T00:00:00Z", max_items=10
            )
            self.assertEqual([it["id"] for it in w_page.items], ["wecom:wedrive:sp1:new_f"])

            # Critical #4: WeCom HTTP 200 non-zero errcode raises UpstreamHTTPError with mapped status & no secret leak.
            mode["wecom_list_err"] = 45009
            with self.assertRaises(UpstreamHTTPError) as wl_err:
                wecom.fetch_manifest_page("c2", w_cfg, w_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(wl_err.exception.status, 429)
            self.assertNotIn("SECRET_WECOM_LIST", str(wl_err.exception))
            mode["wecom_list_err"] = 0

            mode["wecom_info_err"] = 60011
            with self.assertRaises(UpstreamHTTPError) as wi_err:
                wecom.fetch_manifest_page("c2", w_cfg, w_cred, cursor="", page_size=10, since="", max_items=10)
            self.assertEqual(wi_err.exception.status, 403)
            mode["wecom_info_err"] = 0

            # High #9: WeCom & SharePoint download_url redirecting to unapproved host is blocked by redirect_validator.
            with self.assertRaisesRegex(ValueError, "not permitted"):
                wecom.fetch_file("c2", w_cfg, w_cred, {"id": "wecom:wedrive:sp1:new_f"})

            sp = ConfluenceSharePointPlugin()
            sp_cfg = {"provider": "sharepoint", "baseUrl": base_url, "siteId": "s1", "useDemoData": False}
            with self.assertRaisesRegex(ValueError, "not permitted"):
                sp.fetch_file("c3", sp_cfg, {"type": "bearer", "token": "tok"}, {"id": "sharepoint:s1:i1", "url": f"{base_url}/redirect-to-evil"})

            # Medium #14: invalid apiBaseUrl, non-list spaceIds/workspaceIds, empty live spaceIds rejected fail-closed.
            with self.assertRaises(ValueError):
                feishu.fetch_manifest_page(
                    "c1", {"apiBaseUrl": "http://169.254.169.254", "spaceIds": ["s1"]}, f_cred, cursor="", page_size=5, since="", max_items=5
                )
            with self.assertRaises(ValueError):
                feishu.fetch_manifest_page(
                    "c1", {"apiBaseUrl": base_url, "spaceIds": "not-a-list"}, f_cred, cursor="", page_size=5, since="", max_items=5
                )
            with self.assertRaises(ValueError):
                feishu.fetch_manifest_page(
                    "c1", {"apiBaseUrl": base_url, "spaceIds": []}, f_cred, cursor="", page_size=5, since="", max_items=5
                )
            with self.assertRaises(ValueError):
                wecom.fetch_manifest_page(
                    "c2", {"apiBaseUrl": base_url, "corpId": "ww1", "spaceIds": []}, w_cred, cursor="", page_size=5, since="", max_items=5
                )
            with self.assertRaises(ValueError):
                DingTalkConnectorPlugin().fetch_manifest_page(
                    "c3",
                    {"apiBaseUrl": base_url, "appKey": "k", "operatorId": "o", "workspaceIds": "bad"},
                    {"token": "sec"},
                    cursor="",
                    page_size=5,
                    since="",
                    max_items=5,
                )
        finally:
            if prev_allow is None:
                os.environ.pop("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM", None)
            else:
                os.environ["CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM"] = prev_allow
            up.shutdown()
            up.server_close()
            t.join(timeout=5)


if __name__ == "__main__":
    unittest.main()
