"""Comprehensive unit tests for all 4 enterprise connector-plugin/v2 servers."""

from __future__ import annotations

import hashlib
import json
import os
import sys
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

PLUGIN_DIR = Path(__file__).resolve().parent
if str(PLUGIN_DIR) not in sys.path:
    sys.path.insert(0, str(PLUGIN_DIR))

from common import (  # noqa: E402
    SCHEMA_VERSION,
    SIGNATURE_HEADER,
    SIGNATURE_TIMESTAMP_HEADER,
    BaseConnectorPlugin,
    PluginHTTPServer,
    decode_cursor,
    encode_cursor,
    safe_path_segment,
    sign_request,
    verify_signature,
)
from confluence_sharepoint_plugin import ConfluenceSharePointPlugin  # noqa: E402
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
            status, _, _ = srv.request("POST", "/v2/test", {"connectorId": "c1"})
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


if __name__ == "__main__":
    unittest.main()
