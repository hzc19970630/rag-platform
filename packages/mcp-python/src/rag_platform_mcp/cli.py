"""uvx/Python stdlib launcher for the rag-mcp stdio MCP server."""
from __future__ import annotations

import hashlib
import os
import platform
import re
import signal
import stat
import subprocess
import sys
import tempfile
import urllib.parse
import urllib.request
from pathlib import Path

PACKAGE_VERSION = "0.5.0"
DEFAULT_REPO = "hzc19970630/rag-platform"
_VERSION_RE = re.compile(r"^v[0-9A-Za-z][0-9A-Za-z._+-]*$")


def normalize_version(raw: str) -> str:
    trimmed = (raw or "").strip()
    if not trimmed:
        raise ValueError("rag-mcp version is required")
    tag = trimmed if trimmed.startswith("v") else f"v{trimmed}"
    if ".." in tag or not _VERSION_RE.match(tag):
        raise ValueError(f"Invalid rag-mcp version: {raw}")
    return tag


def map_platform(system_name: str | None = None, machine_name: str | None = None) -> tuple[str, str, str]:
    sys_norm = (system_name or platform.system()).strip().lower()
    mach_norm = (machine_name or platform.machine()).strip().lower()
    os_map = {
        "linux": "linux",
        "darwin": "darwin",
        "windows": "windows",
    }
    arch_map = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "arm64": "arm64",
        "aarch64": "arm64",
    }
    target_os = os_map.get(sys_norm)
    target_arch = arch_map.get(mach_norm)
    if not target_os or not target_arch:
        raise RuntimeError(
            f"Unsupported platform {sys_norm}/{mach_norm}; build rag-mcp from source with go build ./cmd/mcp"
        )
    ext = ".exe" if target_os == "windows" else ""
    return target_os, target_arch, ext


def resolve_asset_name(
    version: str,
    system_name: str | None = None,
    machine_name: str | None = None,
) -> str:
    tag = normalize_version(version)
    target_os, target_arch, ext = map_platform(system_name, machine_name)
    return f"rag-mcp-{tag}-{target_os}-{target_arch}{ext}"


def parse_sha256sums(text: str) -> dict[str, str]:
    digests: dict[str, str] = {}
    for line in text.splitlines():
        trimmed = line.strip()
        if not trimmed:
            continue
        parts = trimmed.split()
        if len(parts) >= 2 and len(parts[0]) == 64:
            digests[Path(parts[1].lstrip("*")).name] = parts[0].lower()
    return digests


def default_base_url(version: str, env: dict[str, str] | None = None) -> str:
    environ = os.environ if env is None else env
    override = environ.get("RAG_MCP_DOWNLOAD_BASE_URL", "").strip()
    if override:
        return override.rstrip("/")
    repo = environ.get("RAG_MCP_RELEASE_REPO", DEFAULT_REPO).strip() or DEFAULT_REPO
    tag = normalize_version(version)
    return f"https://github.com/{repo}/releases/download/{tag}"


def validate_download_url(url: str) -> str:
    parsed = urllib.parse.urlparse(url)
    scheme = (parsed.scheme or "").lower()
    host = (parsed.hostname or "").lower()
    if scheme == "https":
        if not parsed.netloc or not host:
            raise ValueError(f"Invalid download URL (missing host): {url}")
        return url
    if scheme == "http" and host in ("localhost", "127.0.0.1", "::1"):
        return url
    raise ValueError(
        f"Refusing insecure download URL {url!r}: only https:// (or http://localhost / http://127.0.0.1 for local dev) is allowed"
    )


class _SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[override]
        orig_scheme = (urllib.parse.urlparse(req.full_url).scheme or "").lower()
        new_scheme = (urllib.parse.urlparse(newurl).scheme or "").lower()
        if orig_scheme == "https" and new_scheme != "https":
            raise ValueError(
                f"Refusing scheme downgrade redirect from {req.full_url!r} to {newurl!r}"
            )
        validate_download_url(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _urlopen_validated(url: str, timeout: int):
    validate_download_url(url)
    opener = urllib.request.build_opener(_SafeRedirectHandler())
    return opener.open(url, timeout=timeout)


def ensure_binary(
    env: dict[str, str] | None = None,
    system_name: str | None = None,
    machine_name: str | None = None,
) -> Path:
    environ = os.environ if env is None else env
    override = environ.get("RAG_MCP_BINARY", "").strip()
    if override:
        path = Path(override)
        if not path.exists():
            raise FileNotFoundError(f"RAG_MCP_BINARY does not exist: {override}")
        return path

    version = normalize_version(environ.get("RAG_MCP_VERSION") or PACKAGE_VERSION)
    asset = resolve_asset_name(version, system_name, machine_name)
    cache_dir_raw = environ.get("RAG_MCP_CACHE_DIR", "").strip()
    cache_dir = Path(cache_dir_raw) if cache_dir_raw else (Path.home() / ".cache" / "rag-platform-mcp" / version)
    target = cache_dir / asset
    if target.is_file() and target.stat().st_size > 0:
        return target

    base_url = validate_download_url(default_base_url(version, environ))
    sums_url = f"{base_url}/SHA256SUMS"
    with _urlopen_validated(sums_url, timeout=30) as resp:
        sums_text = resp.read().decode("utf-8")
    expected = parse_sha256sums(sums_text).get(asset)
    if not expected:
        raise RuntimeError(f"SHA256SUMS at {sums_url} does not contain {asset}")

    with _urlopen_validated(f"{base_url}/{asset}", timeout=120) as resp:
        binary_bytes = resp.read()

    actual = hashlib.sha256(binary_bytes).hexdigest().lower()
    if actual != expected:
        raise RuntimeError(f"Checksum mismatch for {asset}: expected {expected}, got {actual}")

    cache_dir.mkdir(parents=True, exist_ok=True)
    fd, temp_name = tempfile.mkstemp(prefix=f"{asset}.tmp-", dir=str(cache_dir))
    temp_path = Path(temp_name)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(binary_bytes)
        if os.name != "nt":
            os.chmod(temp_path, stat.S_IRWXU | stat.S_IRGRP | stat.S_IXGRP | stat.S_IROTH | stat.S_IXOTH)
        os.replace(str(temp_path), str(target))
    finally:
        if temp_path.exists():
            temp_path.unlink(missing_ok=True)
    return target


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    try:
        binary = ensure_binary()
    except Exception as exc:  # pragma: no cover - surfaced to stderr for MCP hosts
        sys.stderr.write(f"rag-platform-mcp: {exc}\n")
        return 1
    proc = subprocess.Popen([str(binary), *args])

    def _forward(signum: int, _frame: object) -> None:
        if proc.poll() is None:
            proc.send_signal(signum)

    prev_int = signal.signal(signal.SIGINT, _forward)
    prev_term = signal.signal(signal.SIGTERM, _forward)
    try:
        return proc.wait()
    finally:
        signal.signal(signal.SIGINT, prev_int)
        signal.signal(signal.SIGTERM, prev_term)


if __name__ == "__main__":
    raise SystemExit(main())
