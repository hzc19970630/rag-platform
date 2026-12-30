from __future__ import annotations

import hashlib
import http.server
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SRC = ROOT / "src"
if str(SRC) not in sys.path:
    sys.path.insert(0, str(SRC))

from rag_platform_mcp.cli import (
    _SafeRedirectHandler,
    ensure_binary,
    parse_sha256sums,
    resolve_asset_name,
    validate_download_url,
)


class LauncherTests(unittest.TestCase):
    def test_resolves_asset_names(self) -> None:
        self.assertEqual(resolve_asset_name("0.5.0", "Linux", "x86_64"), "rag-mcp-v0.5.0-linux-amd64")
        self.assertEqual(resolve_asset_name("v0.5.0", "Darwin", "arm64"), "rag-mcp-v0.5.0-darwin-arm64")
        self.assertEqual(resolve_asset_name("0.5.0", "Windows", "AMD64"), "rag-mcp-v0.5.0-windows-amd64.exe")
        with self.assertRaises(RuntimeError):
            resolve_asset_name("0.5.0", "FreeBSD", "x86_64")
        with self.assertRaisesRegex(ValueError, "Invalid rag-mcp version"):
            resolve_asset_name("../../evil", "Linux", "x86_64")

    def test_downloads_verifies_sha256_and_never_persists_secret(self) -> None:
        payload = b"#!/bin/sh\necho rag-mcp-ok\n"
        digest = hashlib.sha256(payload).hexdigest()
        asset = resolve_asset_name("v0.5.0")
        state = {"sums": f"{digest}  {asset}\n"}

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/SHA256SUMS":
                    body = state["sums"].encode("utf-8")
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(body)
                    return
                if self.path == f"/{asset}":
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(payload)
                    return
                self.send_response(404)
                self.end_headers()

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(srv.shutdown)
        self.addCleanup(srv.server_close)

        with tempfile.TemporaryDirectory() as tmp:
            env = {
                "RAG_API_KEY": "rk_secret_never_persist",
                "RAG_MCP_VERSION": "v0.5.0",
                "RAG_MCP_CACHE_DIR": tmp,
                "RAG_MCP_DOWNLOAD_BASE_URL": f"http://127.0.0.1:{srv.server_address[1]}",
            }
            state["sums"] = f"{'0' * 64}  {asset}\n"
            with self.assertRaisesRegex(RuntimeError, "Checksum mismatch"):
                ensure_binary(env=env)
            self.assertFalse((Path(tmp) / asset).exists())

            state["sums"] = f"{digest}  {asset}\n"
            bin_path = ensure_binary(env=env)
            self.assertEqual(bin_path, Path(tmp) / asset)
            files = list(Path(tmp).iterdir())
            self.assertEqual([f.name for f in files], [asset])
            self.assertNotIn(b"rk_secret_never_persist", bin_path.read_bytes())

    def test_rejects_insecure_download_url_schemes(self) -> None:
        self.assertEqual(validate_download_url("https://github.com/org/repo/releases"), "https://github.com/org/repo/releases")
        self.assertEqual(validate_download_url("http://localhost:8080/releases"), "http://localhost:8080/releases")
        self.assertEqual(validate_download_url("http://127.0.0.1:9000/releases"), "http://127.0.0.1:9000/releases")

        with tempfile.TemporaryDirectory() as tmp:
            for bad_url in (
                "file:///etc/passwd",
                "ftp://example.com/releases",
                "http://evil.example.com/releases",
                "https:///missing-host",
            ):
                with self.assertRaises(ValueError):
                    validate_download_url(bad_url)
                with self.assertRaises(ValueError):
                    ensure_binary(
                        env={
                            "RAG_MCP_VERSION": "v0.5.0",
                            "RAG_MCP_CACHE_DIR": tmp,
                            "RAG_MCP_DOWNLOAD_BASE_URL": bad_url,
                        }
                    )

        # Redirects from HTTPS must never downgrade to HTTP (even loopback) or file://.
        import urllib.request

        handler = _SafeRedirectHandler()
        https_req = urllib.request.Request("https://github.com/org/repo/releases/download/v0.5.0/SHA256SUMS")
        for downgrade_url in (
            "http://127.0.0.1:8080/internal-admin",
            "http://localhost:9000/secret",
            "http://evil.example.com/payload",
            "file:///etc/passwd",
        ):
            with self.assertRaises(ValueError):
                handler.redirect_request(https_req, None, 302, "Found", {}, downgrade_url)

        # Normal HTTPS -> HTTPS redirect remains allowed.
        redirected = handler.redirect_request(
            https_req, None, 302, "Found", {}, "https://objects.githubusercontent.com/release/SHA256SUMS"
        )
        self.assertIsNotNone(redirected)
        assert redirected is not None
        self.assertEqual(redirected.full_url, "https://objects.githubusercontent.com/release/SHA256SUMS")

    def test_live_binary_stdio_tools_list(self) -> None:
        real_bin = os.environ.get("RAG_MCP_TEST_BINARY", "").strip()
        if not real_bin:
            self.skipTest("set RAG_MCP_TEST_BINARY to run live stdio handshake test")

        class MeHandler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/api/v1/me" and self.headers.get("Authorization") == "Bearer rk_dummy_smoke":
                    body = json.dumps({
                        "principal": {"allowedMcpTools": []},
                        "scope": {"knowledgeBaseIds": ["kb-smoke"]},
                    }).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.end_headers()

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

        api_srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), MeHandler)
        api_thread = threading.Thread(target=api_srv.serve_forever, daemon=True)
        api_thread.start()
        self.addCleanup(api_srv.shutdown)
        self.addCleanup(api_srv.server_close)

        env = {
            **os.environ,
            "PYTHONPATH": str(SRC),
            "RAG_MCP_BINARY": real_bin,
            "RAG_API_URL": f"http://127.0.0.1:{api_srv.server_address[1]}/api/v1",
            "RAG_API_KEY": "rk_dummy_smoke",
        }
        proc = subprocess.Popen(
            [sys.executable, "-m", "rag_platform_mcp.cli"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            text=True,
        )

        def cleanup_proc() -> None:
            for stream in (proc.stdin, proc.stdout, proc.stderr):
                if stream is not None and not stream.closed:
                    stream.close()
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=3)

        self.addCleanup(cleanup_proc)
        assert proc.stdin is not None and proc.stdout is not None
        proc.stdin.write(
            json.dumps(
                {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "initialize",
                    "params": {
                        "protocolVersion": "2025-03-26",
                        "capabilities": {},
                        "clientInfo": {"name": "uvx-smoke", "version": "1.0"},
                    },
                }
            )
            + "\n"
        )
        proc.stdin.flush()
        init_line = json.loads(proc.stdout.readline())
        self.assertEqual(init_line["id"], 1)

        proc.stdin.write(json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized"}) + "\n")
        proc.stdin.write(json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}}) + "\n")
        proc.stdin.flush()
        tools_line = json.loads(proc.stdout.readline())
        names = [t["name"] for t in tools_line["result"]["tools"]]
        self.assertIn("search", names)
        self.assertIn("ask", names)


if __name__ == "__main__":
    unittest.main()
