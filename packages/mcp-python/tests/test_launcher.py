from __future__ import annotations

import hashlib
import http.server
import io
import json
import os
import signal
import subprocess
import sys
import tempfile
import threading
import unittest
from importlib import metadata as importlib_metadata
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SRC = ROOT / "src"
if str(SRC) not in sys.path:
    sys.path.insert(0, str(SRC))

from rag_platform_mcp import cli
from rag_platform_mcp.cli import (
    MAX_BINARY_BYTES,
    PACKAGE_VERSION,
    _SafeRedirectHandler,
    _forward_signal,
    _read_bounded,
    default_base_url,
    ensure_binary,
    parse_sha256sums,
    resolve_asset_name,
    resolve_package_version,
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

    def test_parse_sha256sums_validates_strict_64_hex(self) -> None:
        valid = "A1" * 32
        non_hex = "z" * 64
        short = "a" * 63
        text = (
            f"{valid}  *dir/rag-mcp-v0.5.0-linux-amd64\n"
            f"{non_hex}  rag-mcp-v0.5.0-darwin-arm64\n"
            f"{short}  rag-mcp-v0.5.0-windows-amd64.exe\n"
        )
        parsed = parse_sha256sums(text)
        self.assertEqual(parsed, {"rag-mcp-v0.5.0-linux-amd64": valid.lower()})

    def test_resolve_package_version_uses_metadata_with_fallback(self) -> None:
        with mock.patch.object(importlib_metadata, "version", return_value="1.4.2"):
            self.assertEqual(resolve_package_version(), "1.4.2")
        with mock.patch.object(
            importlib_metadata,
            "version",
            side_effect=importlib_metadata.PackageNotFoundError("rag-platform-mcp"),
        ):
            self.assertEqual(resolve_package_version(), PACKAGE_VERSION)

    def test_windows_signal_forwarding_uses_terminate_instead_of_send_signal(self) -> None:
        proc = mock.MagicMock()
        proc.poll.return_value = None

        with mock.patch.object(cli.os, "name", "nt"):
            _forward_signal(proc, signal.SIGINT)
        proc.terminate.assert_called_once_with()
        proc.send_signal.assert_not_called()

        proc.reset_mock()
        proc.poll.return_value = None
        with mock.patch.object(cli.os, "name", "posix"):
            _forward_signal(proc, signal.SIGINT)
        proc.send_signal.assert_called_once_with(signal.SIGINT)
        proc.terminate.assert_not_called()

        # Already-exited process should be a no-op.
        proc.reset_mock()
        proc.poll.return_value = 0
        with mock.patch.object(cli.os, "name", "nt"):
            _forward_signal(proc, signal.SIGINT)
        proc.terminate.assert_not_called()

    def test_downloads_verifies_sha256_cache_integrity_and_never_persists_secret(self) -> None:
        payload = b"#!/bin/sh\necho rag-mcp-ok\n"
        digest = hashlib.sha256(payload).hexdigest()
        asset = resolve_asset_name("v0.5.0")
        state = {"sums": f"{digest}  {asset}\n", "calls": 0}

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                state["calls"] = int(state["calls"]) + 1
                if self.path == "/SHA256SUMS":
                    body = str(state["sums"]).encode("utf-8")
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
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)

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
            files = sorted(f.name for f in Path(tmp).iterdir())
            self.assertEqual(files, sorted([asset, f"{asset}.sha256"]))
            for name in files:
                self.assertNotIn(b"rk_secret_never_persist", (Path(tmp) / name).read_bytes())

            # Cache hit verifies SHA-256 locally via sidecar without hitting the network.
            calls_before = state["calls"]
            self.assertEqual(ensure_binary(env=env), bin_path)
            self.assertEqual(state["calls"], calls_before)

            # Tampering with cached binary must fail checksum verification.
            bin_path.write_bytes(b"#!/bin/sh\necho tampered\n")
            with self.assertRaisesRegex(RuntimeError, "Cached binary checksum mismatch"):
                ensure_binary(env=env)

            # Planted/tampered cached binary without sidecar is rejected via SHA256SUMS.
            Path(f"{bin_path}.sha256").unlink()
            with self.assertRaisesRegex(RuntimeError, "Cached binary checksum mismatch"):
                ensure_binary(env=env)

            # Genuine legacy cached binary without sidecar verifies via SHA256SUMS and writes sidecar.
            bin_path.write_bytes(payload)
            self.assertEqual(ensure_binary(env=env), bin_path)
            self.assertEqual(Path(f"{bin_path}.sha256").read_text(encoding="utf-8").strip(), digest)

            # Corrupted sidecar digest (not 64 hex) must be rejected.
            Path(f"{bin_path}.sha256").write_text("not-valid-hex\n", encoding="utf-8")
            with self.assertRaisesRegex(RuntimeError, "Invalid cached checksum file"):
                ensure_binary(env=env)

    def test_download_size_cap_rejects_oversized_header_and_stream(self) -> None:
        self.assertEqual(MAX_BINARY_BYTES, 128 * 1024 * 1024)

        class FakeHeaderResp:
            headers = {"Content-Length": str(MAX_BINARY_BYTES + 1)}

            def read(self, _n: int = -1) -> bytes:
                raise AssertionError("body should not be read when Content-Length exceeds cap")

        with self.assertRaisesRegex(RuntimeError, "exceeds maximum allowed size"):
            _read_bounded(FakeHeaderResp(), MAX_BINARY_BYTES, "https://example.com/bin")

        # Chunked/unknown Content-Length stream exceeding cap aborts mid-stream.
        oversized_stream = io.BytesIO(b"x" * 600)
        with self.assertRaisesRegex(RuntimeError, "exceeds maximum allowed size"):
            _read_bounded(oversized_stream, 256, "https://example.com/bin")

        # End-to-end ensure_binary enforces max_binary_bytes cap.
        payload = b"A" * 512
        digest = hashlib.sha256(payload).hexdigest()
        asset = resolve_asset_name("v0.5.0")

        class LargeHandler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/SHA256SUMS":
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(f"{digest}  {asset}\n".encode("utf-8"))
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

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), LargeHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)

        with tempfile.TemporaryDirectory() as tmp:
            env = {
                "RAG_MCP_VERSION": "v0.5.0",
                "RAG_MCP_CACHE_DIR": tmp,
                "RAG_MCP_DOWNLOAD_BASE_URL": f"http://127.0.0.1:{srv.server_address[1]}",
            }
            with self.assertRaisesRegex(RuntimeError, "exceeds maximum allowed size"):
                ensure_binary(env=env, max_binary_bytes=256)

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

    def test_rejects_invalid_release_repo_and_symlinked_cache_entries(self) -> None:
        for bad_repo in ("../../evil/repo", "owner/repo/extra", "owner"):
            with self.assertRaisesRegex(ValueError, "Invalid RAG_MCP_RELEASE_REPO"):
                default_base_url("v0.5.0", env={"RAG_MCP_RELEASE_REPO": bad_repo})
        self.assertEqual(
            default_base_url("v0.5.0", env={"RAG_MCP_RELEASE_REPO": "my-org/rag-platform"}),
            "https://github.com/my-org/rag-platform/releases/download/v0.5.0",
        )

        with tempfile.TemporaryDirectory() as tmp:
            asset = resolve_asset_name("v0.5.0")
            real_bin = Path(tmp) / "real-bin"
            real_bin.write_bytes(b"fake")
            target = Path(tmp) / asset
            try:
                target.symlink_to(real_bin)
            except OSError:
                # Windows without SeCreateSymbolicLinkPrivilege: verify via mock is_symlink.
                with mock.patch.object(Path, "is_symlink", return_value=True):
                    with self.assertRaisesRegex(RuntimeError, "Refusing symlinked cached binary"):
                        ensure_binary(env={"RAG_MCP_VERSION": "v0.5.0", "RAG_MCP_CACHE_DIR": tmp})
                return
            with self.assertRaisesRegex(RuntimeError, "Refusing symlinked cached binary"):
                ensure_binary(env={"RAG_MCP_VERSION": "v0.5.0", "RAG_MCP_CACHE_DIR": tmp})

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
