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
from importlib import metadata as importlib_metadata
from pathlib import Path
from typing import Any

PACKAGE_VERSION = "0.17.0"
DEFAULT_REPO = "hzc19970630/rag-platform"
MAX_BINARY_BYTES = 128 * 1024 * 1024  # 128 MiB
MAX_CHECKSUMS_BYTES = 1024 * 1024  # 1 MiB
_READ_CHUNK_SIZE = 64 * 1024  # 64 KiB
_VERSION_RE = re.compile(r"^v[0-9A-Za-z][0-9A-Za-z._+-]*$")
_REPO_RE = re.compile(r"^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$")
_SHA256_RE = re.compile(r"^[0-9a-fA-F]{64}$")
_SHA256_LINE_RE = re.compile(r"^([0-9a-fA-F]{64})\s+\*?(.+)$")


def resolve_package_version() -> str:
    try:
        return importlib_metadata.version("rag-platform-mcp")
    except importlib_metadata.PackageNotFoundError:
        return PACKAGE_VERSION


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
        match = _SHA256_LINE_RE.match(trimmed)
        if match:
            digest = match.group(1)
            filename = match.group(2).strip()
            if _SHA256_RE.match(digest) and filename:
                digests[Path(filename).name] = digest.lower()
    return digests


def default_base_url(version: str, env: dict[str, str] | None = None) -> str:
    environ = os.environ if env is None else env
    override = environ.get("RAG_MCP_DOWNLOAD_BASE_URL", "").strip()
    if override:
        return override.rstrip("/")
    repo = environ.get("RAG_MCP_RELEASE_REPO", DEFAULT_REPO).strip() or DEFAULT_REPO
    if ".." in repo or not _REPO_RE.match(repo):
        raise ValueError(f"Invalid RAG_MCP_RELEASE_REPO: {repo!r}")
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


def _read_bounded(resp: Any, max_bytes: int, url: str) -> bytes:
    headers = getattr(resp, "headers", None)
    if headers is not None:
        raw_len = headers.get("Content-Length")
        if raw_len is not None:
            try:
                declared = int(str(raw_len).strip())
            except ValueError:
                declared = -1
            if declared > max_bytes:
                raise RuntimeError(
                    f"Download from {url} exceeds maximum allowed size of {max_bytes} bytes (Content-Length: {declared})"
                )
    chunks: list[bytes] = []
    total = 0
    while True:
        chunk = resp.read(_READ_CHUNK_SIZE)
        if not chunk:
            break
        total += len(chunk)
        if total > max_bytes:
            raise RuntimeError(
                f"Download from {url} exceeds maximum allowed size of {max_bytes} bytes"
            )
        chunks.append(chunk)
    return b"".join(chunks)


def _compute_file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        while True:
            chunk = handle.read(_READ_CHUNK_SIZE)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest().lower()


def _atomic_write_bytes(target: Path, data: bytes, *, executable: bool = False) -> None:
    target.parent.mkdir(parents=True, exist_ok=True)
    fd, temp_name = tempfile.mkstemp(prefix=f"{target.name}.tmp-", dir=str(target.parent))
    temp_path = Path(temp_name)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
        if os.name != "nt":
            mode = (
                stat.S_IRWXU | stat.S_IRGRP | stat.S_IXGRP | stat.S_IROTH | stat.S_IXOTH
                if executable
                else stat.S_IRUSR | stat.S_IWUSR | stat.S_IRGRP | stat.S_IROTH
            )
            os.chmod(temp_path, mode)
        os.replace(str(temp_path), str(target))
    finally:
        if temp_path.exists():
            temp_path.unlink(missing_ok=True)


def _fetch_expected_digest(base_url: str, asset: str, max_checksums_bytes: int) -> str:
    sums_url = f"{base_url}/SHA256SUMS"
    with _urlopen_validated(sums_url, timeout=30) as resp:
        sums_text = _read_bounded(resp, max_checksums_bytes, sums_url).decode("utf-8")
    expected = parse_sha256sums(sums_text).get(asset)
    if not expected:
        raise RuntimeError(f"SHA256SUMS at {sums_url} does not contain {asset}")
    return expected


def ensure_binary(
    env: dict[str, str] | None = None,
    system_name: str | None = None,
    machine_name: str | None = None,
    *,
    max_binary_bytes: int = MAX_BINARY_BYTES,
    max_checksums_bytes: int = MAX_CHECKSUMS_BYTES,
) -> Path:
    environ = os.environ if env is None else env
    override = environ.get("RAG_MCP_BINARY", "").strip()
    if override:
        path = Path(override)
        if not path.exists():
            raise FileNotFoundError(f"RAG_MCP_BINARY does not exist: {override}")
        return path

    version = normalize_version(environ.get("RAG_MCP_VERSION") or resolve_package_version())
    asset = resolve_asset_name(version, system_name, machine_name)
    cache_dir_raw = environ.get("RAG_MCP_CACHE_DIR", "").strip()
    cache_dir = Path(cache_dir_raw) if cache_dir_raw else (Path.home() / ".cache" / "rag-platform-mcp" / version)
    target = cache_dir / asset
    sidecar = Path(f"{target}.sha256")

    pinned_raw = environ.get("RAG_MCP_SHA256", "").strip()
    pinned_digest = ""
    if pinned_raw:
        if not _SHA256_RE.match(pinned_raw):
            raise ValueError("Invalid RAG_MCP_SHA256 digest: expected 64 hex characters")
        pinned_digest = pinned_raw.lower()

    if target.is_symlink():
        raise RuntimeError(f"Refusing symlinked cached binary at {target}")
    if sidecar.is_symlink():
        raise RuntimeError(f"Refusing symlinked cached checksum file at {sidecar}")

    if target.is_file():
        has_sidecar = sidecar.is_file()
        sidecar_digest = ""
        if has_sidecar:
            raw_sidecar = sidecar.read_text(encoding="utf-8").strip()
            if not _SHA256_RE.match(raw_sidecar):
                raise RuntimeError(f"Invalid cached checksum file {sidecar}: expected 64 hex characters")
            sidecar_digest = raw_sidecar.lower()

        if has_sidecar or target.stat().st_size > 0:
            expected = pinned_digest or sidecar_digest
            if not expected:
                base_url = validate_download_url(default_base_url(version, environ))
                expected = _fetch_expected_digest(base_url, asset, max_checksums_bytes)
            actual = _compute_file_sha256(target)
            if actual != expected:
                raise RuntimeError(
                    f"Cached binary checksum mismatch for {asset}: expected {expected}, got {actual}"
                )
            if not has_sidecar:
                _atomic_write_bytes(sidecar, f"{expected}\n".encode("utf-8"), executable=False)
            return target

    base_url = validate_download_url(default_base_url(version, environ))
    expected = pinned_digest or _fetch_expected_digest(base_url, asset, max_checksums_bytes)

    asset_url = f"{base_url}/{asset}"
    with _urlopen_validated(asset_url, timeout=120) as resp:
        binary_bytes = _read_bounded(resp, max_binary_bytes, asset_url)

    actual = hashlib.sha256(binary_bytes).hexdigest().lower()
    if actual != expected:
        raise RuntimeError(f"Checksum mismatch for {asset}: expected {expected}, got {actual}")

    _atomic_write_bytes(target, binary_bytes, executable=True)
    _atomic_write_bytes(sidecar, f"{expected}\n".encode("utf-8"), executable=False)
    return target


def _forward_signal(proc: subprocess.Popen[Any], signum: int) -> None:
    if proc.poll() is not None:
        return
    if os.name == "nt":
        proc.terminate()
    else:
        proc.send_signal(signum)


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    try:
        binary = ensure_binary()
    except Exception as exc:  # pragma: no cover - surfaced to stderr for MCP hosts
        sys.stderr.write(f"rag-platform-mcp: {exc}\n")
        return 1
    proc = subprocess.Popen([str(binary), *args])

    def _forward(signum: int, _frame: object) -> None:
        _forward_signal(proc, signum)

    prev_int = signal.signal(signal.SIGINT, _forward)
    prev_term = signal.signal(signal.SIGTERM, _forward)
    try:
        return proc.wait()
    finally:
        signal.signal(signal.SIGINT, prev_int)
        signal.signal(signal.SIGTERM, prev_term)


if __name__ == "__main__":
    raise SystemExit(main())
