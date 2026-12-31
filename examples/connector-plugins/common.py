"""Shared connector-plugin/v2 HTTP server framework (zero external dependencies).

Implements the exact wire contract expected by `internal/datasource/plugin_http.go`:
  - GET  /healthz       Liveness probe
  - GET  /v2/schema     JSON Schema describing pluginConfig fields
  - POST /v2/test       Read-only connectivity & sample-count probe
  - POST /v2/manifest   Cursor-paginated incremental manifest with ACLs & deletedExternalIds
  - POST /v2/fetch      Document content download with Content-Type and SHA-256 parity

Security features:
  - Constant-time HMAC-SHA256 request verification (`X-Rag-Plugin-Timestamp` +
    `X-Rag-Plugin-Signature: sha256=<hex>`) over:
        timestamp + "\\n" + method + "\\n" + path + "\\n" + sha256(body)
  - Configurable replay window (default 300s)
  - Optional static auth header verification (`hmac.compare_digest`)
  - Bounded request body reading (`MAX_REQUEST_BYTES = 2 MiB`)
"""

from __future__ import annotations

import abc
import argparse
import base64
import dataclasses
import datetime
import email.utils
import hashlib
import hmac
import http.client
import ipaddress
import json
import math
import os
import re
import socket
import ssl
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Callable, Dict, List, Optional, Tuple

SCHEMA_VERSION = "connector-plugin/v2"
SIGNATURE_TIMESTAMP_HEADER = "X-Rag-Plugin-Timestamp"
SIGNATURE_HEADER = "X-Rag-Plugin-Signature"
MAX_REQUEST_BYTES = 2 * 1024 * 1024
DEFAULT_MAX_CLOCK_SKEW_SECONDS = 300
_MAX_CHUNK_LINE_BYTES = 4096
_MAX_CHUNK_TRAILERS = 64

_SENSITIVE_QUERY_RE = re.compile(
    r"([?&](?:access_token|corpsecret|app_secret|appsecret|client_secret|token|secret|password|apikey|api_key|key|sig|signature)=)([^&#\s\"']*)",
    re.IGNORECASE,
)
_URL_USERINFO_RE = re.compile(r"(https?://)([^/\s@]+)@", re.IGNORECASE)


def sanitize_error_message(message: str) -> str:
    """Strip sensitive query parameters and embedded credentials from error text."""
    text = str(message or "")
    text = _SENSITIVE_QUERY_RE.sub(r"\1REDACTED", text)
    text = _URL_USERINFO_RE.sub(r"\1REDACTED@", text)
    return text


def _parse_retry_after(value: Any) -> Optional[int]:
    """Parse an HTTP Retry-After value (integer seconds or HTTP-date) safely."""
    if value is None or isinstance(value, bool):
        return None
    if isinstance(value, int):
        return min(value, 86400) if value >= 0 else None
    raw = str(value).strip()
    if not raw or any(ch in raw for ch in ("\r", "\n")):
        return None
    if raw.isdigit():
        return min(int(raw), 86400)
    try:
        dt = email.utils.parsedate_to_datetime(raw)
        if dt is not None:
            if dt.tzinfo is None:
                dt = dt.replace(tzinfo=datetime.timezone.utc)
            delta = int(dt.timestamp() - time.time())
            return max(0, min(delta, 86400))
    except Exception:
        pass
    return None


class UpstreamHTTPError(Exception):
    """Structured error raised when an upstream enterprise API call fails."""

    def __init__(
        self,
        status: int,
        message: str,
        retry_after: Optional[int] = None,
    ) -> None:
        self.status = int(status)
        self.message = sanitize_error_message(message)
        self.retry_after = _parse_retry_after(retry_after)
        super().__init__(self.message)


class TokenCache:
    """Thread-safe bounded in-memory TTL cache for OAuth access tokens."""

    def __init__(
        self,
        *,
        max_entries: int = 256,
        now_fn: Optional[Callable[[], float]] = None,
    ) -> None:
        self._lock = threading.Lock()
        self._inflight_locks: Dict[str, Tuple[threading.Lock, int]] = {}
        self._entries: Dict[str, Tuple[str, float]] = {}
        self._max_entries = max(1, max_entries)
        self._now = now_fn or time.monotonic

    @staticmethod
    def make_key(*parts: str) -> str:
        raw = "\x00".join(parts).encode("utf-8")
        return hashlib.sha256(raw).hexdigest()

    def get(self, key: str) -> Optional[str]:
        now = self._now()
        with self._lock:
            entry = self._entries.get(key)
            if entry is None:
                return None
            token, expires_at = entry
            if now >= expires_at:
                self._entries.pop(key, None)
                return None
            return token

    def set(self, key: str, token: str, ttl_seconds: float) -> None:
        if (
            not token
            or isinstance(ttl_seconds, bool)
            or not isinstance(ttl_seconds, (int, float))
            or not math.isfinite(ttl_seconds)
            or ttl_seconds <= 0
        ):
            return
        clamped_ttl = min(float(ttl_seconds), 86400.0)
        skew = min(60.0, clamped_ttl * 0.1)
        effective_ttl = clamped_ttl - skew
        if effective_ttl <= 0:
            return
        now = self._now()
        expires_at = now + effective_ttl
        with self._lock:
            # Prune expired entries first, then evict soonest-expiring if still full.
            expired = [k for k, (_, exp) in self._entries.items() if now >= exp]
            for k in expired:
                self._entries.pop(k, None)
            while len(self._entries) >= self._max_entries and key not in self._entries:
                oldest_key = min(self._entries.items(), key=lambda kv: kv[1][1])[0]
                self._entries.pop(oldest_key, None)
            self._entries[key] = (token, expires_at)

    def get_or_fetch(
        self,
        key: str,
        fetcher: Callable[[], Tuple[str, float]],
    ) -> str:
        cached = self.get(key)
        if cached is not None:
            return cached
        with self._lock:
            entry = self._inflight_locks.get(key)
            if entry is None:
                key_lock = threading.Lock()
                self._inflight_locks[key] = (key_lock, 1)
            else:
                key_lock, waiters = entry
                self._inflight_locks[key] = (key_lock, waiters + 1)
        try:
            with key_lock:
                cached = self.get(key)
                if cached is not None:
                    return cached
                token, ttl_seconds = fetcher()
                self.set(key, token, ttl_seconds)
                return token
        finally:
            with self._lock:
                cur = self._inflight_locks.get(key)
                if cur is not None and cur[0] is key_lock:
                    remaining = cur[1] - 1
                    if remaining <= 0:
                        self._inflight_locks.pop(key, None)
                    else:
                        self._inflight_locks[key] = (key_lock, remaining)

    def invalidate(self, key: str) -> None:
        with self._lock:
            self._entries.pop(key, None)

    def invalidate_if_matches(self, key: str, bad_token: str) -> bool:
        with self._lock:
            entry = self._entries.get(key)
            if entry is not None and entry[0] == bad_token:
                self._entries.pop(key, None)
                return True
            return False

    def clear(self) -> None:
        with self._lock:
            self._entries.clear()
            self._inflight_locks.clear()


@dataclasses.dataclass
class ACLData:
    """Source-side ACL matching Go datasource.SourceACL JSON schema."""

    groups: List[str] = dataclasses.field(default_factory=list)
    departments: List[str] = dataclasses.field(default_factory=list)
    users: List[str] = dataclasses.field(default_factory=list)
    principals: List[Dict[str, str]] = dataclasses.field(default_factory=list)

    def to_dict(self) -> Optional[Dict[str, Any]]:
        out: Dict[str, Any] = {}
        if self.groups:
            out["groups"] = list(self.groups)
        if self.departments:
            out["departments"] = list(self.departments)
        if self.users:
            out["users"] = list(self.users)
        if self.principals:
            out["principals"] = list(self.principals)
        return out or None


@dataclasses.dataclass
class PluginItem:
    """One manifest item matching Go datasource.ManifestItem JSON schema."""

    id: str
    path: str
    version: str
    content: bytes = b""
    content_type: str = "text/markdown; charset=utf-8"
    url: str = ""
    updated_at: str = ""
    deleted: bool = False
    acl: Optional[ACLData] = None
    sha256: str = ""

    def __post_init__(self) -> None:
        if not self.sha256 and self.content and not self.deleted:
            self.sha256 = hashlib.sha256(self.content).hexdigest()

    def to_manifest_dict(self) -> Dict[str, Any]:
        entry: Dict[str, Any] = {
            "id": self.id,
            "url": self.url or f"/v2/fetch/{urllib.parse.quote(self.id, safe='')}",
            "path": self.path,
            "version": self.version,
        }
        effective_sha256 = ""
        if not self.deleted:
            if self.sha256:
                effective_sha256 = self.sha256.strip()
            elif self.content:
                effective_sha256 = hashlib.sha256(self.content).hexdigest()
        if effective_sha256:
            entry["sha256"] = effective_sha256
        if self.deleted:
            entry["deleted"] = True
        if self.acl is not None:
            acl_dict = self.acl.to_dict()
            if acl_dict:
                entry["acl"] = acl_dict
        return entry


@dataclasses.dataclass
class ManifestPage:
    """One page returned from POST /v2/manifest."""

    items: List[Dict[str, Any]]
    deleted_external_ids: List[str] = dataclasses.field(default_factory=list)
    default_acl: Optional[Dict[str, Any]] = None
    has_more: bool = False
    next_cursor: str = ""
    truncated: bool = False
    sync_mode: str = ""

    def to_dict(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {
            "items": self.items,
            "hasMore": self.has_more,
        }
        if self.deleted_external_ids:
            out["deletedExternalIds"] = self.deleted_external_ids
        if self.default_acl:
            out["defaultAcl"] = self.default_acl
        if self.next_cursor:
            out["nextCursor"] = self.next_cursor
        if self.truncated:
            out["truncated"] = True
        if self.sync_mode:
            out["syncMode"] = self.sync_mode
        return out


def sign_request(secret: str, timestamp: str, method: str, path: str, body: bytes) -> str:
    """Compute the connector-plugin/v2 HMAC-SHA256 signature (`sha256=<hex>`)."""
    body_sha256 = hashlib.sha256(body).hexdigest()
    canonical = f"{timestamp}\n{method.upper()}\n{path}\n{body_sha256}"
    digest = hmac.new(secret.encode("utf-8"), canonical.encode("utf-8"), hashlib.sha256).hexdigest()
    return f"sha256={digest}"


def verify_signature(
    secret: str,
    timestamp: str,
    method: str,
    path: str,
    body: bytes,
    signature_header: str,
    *,
    now: Optional[float] = None,
    max_clock_skew_seconds: int = DEFAULT_MAX_CLOCK_SKEW_SECONDS,
) -> Tuple[bool, str]:
    """Verify X-Rag-Plugin-Timestamp and X-Rag-Plugin-Signature in constant time."""
    if not (secret or "").strip():
        return False, "plugin signing secret is not configured"
    ts_str = (timestamp or "").strip()
    sig_str = (signature_header or "").strip()
    if not ts_str or not sig_str:
        return False, "missing plugin signature headers"
    if not ts_str.isdigit():
        return False, "invalid plugin signature timestamp"
    ts_val = int(ts_str)
    current = time.time() if now is None else now
    if max_clock_skew_seconds > 0 and abs(current - ts_val) > max_clock_skew_seconds:
        return False, "plugin signature timestamp outside allowed replay window"
    expected = sign_request(secret, ts_str, method, path, body)
    if not hmac.compare_digest(expected.encode("utf-8"), sig_str.encode("utf-8")):
        return False, "invalid plugin HMAC signature"
    return True, ""


def encode_cursor(payload: Dict[str, Any]) -> str:
    raw = json.dumps(payload, separators=(",", ":"), sort_keys=True).encode("utf-8")
    return base64.urlsafe_b64encode(raw).decode("ascii")


def decode_cursor(cursor: str) -> Dict[str, Any]:
    if not cursor:
        return {}
    try:
        padded = cursor + "=" * (-len(cursor) % 4)
        raw = base64.urlsafe_b64decode(padded.encode("ascii"))
        parsed = json.loads(raw.decode("utf-8"))
        if isinstance(parsed, dict):
            return parsed
    except Exception:
        pass
    raise ValueError("invalid pagination cursor")


def parse_strict_int(
    value: Any,
    default: int,
    *,
    name: str = "value",
    minimum: Optional[int] = None,
    allow_none: bool = True,
) -> int:
    if value is None or value == "":
        if not allow_none:
            raise ValueError(f"invalid integer for {name}")
        result = default
    elif isinstance(value, bool) or not isinstance(value, int):
        raise ValueError(f"invalid integer for {name}")
    else:
        result = value
    if minimum is not None and result < minimum:
        raise ValueError(f"{name} must be >= {minimum}")
    return result


def safe_path_segment(value: str, label: str = "identifier") -> str:
    """Validate and URL-encode a single REST path segment without allowing `/` or `..`."""
    cleaned = (value or "").strip()
    if (
        not cleaned
        or cleaned in (".", "..")
        or "/" in cleaned
        or "\\" in cleaned
        or ".." in cleaned
        or "?" in cleaned
        or "#" in cleaned
        or any(ord(ch) < 32 or ord(ch) == 127 for ch in cleaned)
    ):
        raise ValueError(f"invalid {label}")
    return urllib.parse.quote(cleaned, safe="")


def paginate_items(
    items: List[PluginItem],
    deleted_ids: List[str],
    cursor: str,
    page_size: int,
    since: str = "",
    default_acl: Optional[ACLData] = None,
    extra_cursor_fields: Optional[Dict[str, Any]] = None,
    sync_mode: str = "",
) -> ManifestPage:
    """Slice items deterministically with opaque base64 cursors and `since` filtering."""
    clamped_size = max(1, min(parse_strict_int(page_size, 100, name="pageSize", minimum=1), 500))
    offset = 0
    if cursor:
        state = decode_cursor(cursor)
        if "offset" in state:
            offset = parse_strict_int(state["offset"], 0, name="cursor offset", minimum=0, allow_none=False)

    since_norm = (since or "").strip()
    filtered = [
        item for item in items
        if not since_norm or not item.updated_at or item.updated_at >= since_norm
    ]
    filtered.sort(key=lambda item: item.id)

    page_slice = filtered[offset : offset + clamped_size]
    next_offset = offset + len(page_slice)
    has_more = next_offset < len(filtered)
    next_cursor = ""
    if has_more:
        cursor_obj: Dict[str, Any] = {"offset": next_offset}
        if extra_cursor_fields:
            cursor_obj.update(extra_cursor_fields)
        next_cursor = encode_cursor(cursor_obj)

    # Emit deletedExternalIds on the final page (or first page when empty) so
    # callers accumulate tombstones once without duplicating them across pages.
    emit_deleted = list(deleted_ids) if not has_more else []
    effective_sync_mode = sync_mode or ("incremental" if since_norm else "")
    return ManifestPage(
        items=[item.to_manifest_dict() for item in page_slice],
        deleted_external_ids=emit_deleted,
        default_acl=default_acl.to_dict() if default_acl and offset == 0 else None,
        has_more=has_more,
        next_cursor=next_cursor,
        sync_mode=effective_sync_mode,
    )


_METADATA_HOSTS = frozenset({
    "169.254.169.254",
    "169.254.170.2",
    "100.100.100.200",
    "metadata.google.internal",
    "metadata.goog",
    "fd00:ec2::254",
})
_CGNAT_NETWORK = ipaddress.ip_network("100.64.0.0/10")
_NAT64_WELL_KNOWN = ipaddress.ip_network("64:ff9b::/96")
_NAT64_LOCAL_USE = ipaddress.ip_network("64:ff9b:1::/48")
_SIX_TO_FOUR_NETWORK = ipaddress.ip_network("2002::/16")
_TEREDO_NETWORK = ipaddress.ip_network("2001:0000::/32")


def _embeds_metadata_ipv4(ip: Any) -> bool:
    if not isinstance(ip, ipaddress.IPv6Address):
        return False
    raw = ip.packed
    candidates = []
    if ip in _NAT64_WELL_KNOWN:
        candidates.append(raw[12:16])
    elif ip in _NAT64_LOCAL_USE:
        candidates.extend([raw[12:16], raw[9:13], raw[7:8] + raw[9:12], raw[6:8] + raw[9:11]])
    elif ip in _SIX_TO_FOUR_NETWORK:
        candidates.append(raw[2:6])
    elif ip in _TEREDO_NETWORK:
        candidates.append(bytes(b ^ 0xFF for b in raw[12:16]))
    for octets in candidates:
        embedded = ipaddress.IPv4Address(octets)
        if str(embedded) in _METADATA_HOSTS or embedded.is_link_local or embedded.is_multicast or embedded.is_unspecified:
            return True
    return False


def _unwrap_ip(ip: Any) -> Any:
    mapped = getattr(ip, "ipv4_mapped", None)
    return mapped if mapped is not None else ip


def _allow_private_upstream(allow_private: Optional[bool]) -> bool:
    if allow_private is not None:
        return bool(allow_private)
    return os.environ.get("CONNECTOR_PLUGIN_ALLOW_PRIVATE_UPSTREAM", "").strip().lower() in (
        "1",
        "true",
        "yes",
        "on",
    )


def parse_timestamp_utc(value: Any) -> Optional[float]:
    """Parse an ISO-8601 timestamp or Unix epoch seconds/milliseconds into UTC seconds."""
    if value is None or isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        if not math.isfinite(value):
            return None
        num = float(value)
        return num / 1000.0 if abs(num) >= 1e12 else num
    text = str(value).strip()
    if not text:
        return None
    try:
        num = float(text)
        if math.isfinite(num):
            return num / 1000.0 if abs(num) >= 1e12 else num
    except ValueError:
        pass
    iso = text[:-1] + "+00:00" if text.endswith(("Z", "z")) else text
    try:
        if len(iso) == 10 and iso[4] == "-" and iso[7] == "-":
            dt = datetime.datetime.fromisoformat(iso + "T00:00:00+00:00")
        else:
            dt = datetime.datetime.fromisoformat(iso)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=datetime.timezone.utc)
        return dt.timestamp()
    except ValueError:
        return None


def is_updated_since(updated_at: Any, since: str) -> bool:
    """Compare an item's timestamp (ISO-8601 or Unix epoch sec/ms) against `since`."""
    since_norm = (since or "").strip()
    if not since_norm:
        return True
    since_ts = parse_timestamp_utc(since_norm)
    if since_ts is None:
        raise ValueError("invalid since timestamp; expected ISO-8601 or Unix epoch")
    item_ts = parse_timestamp_utc(updated_at)
    if item_ts is None:
        return True
    return item_ts >= since_ts


def _is_blocked_metadata_host(host: str) -> bool:
    norm = (host or "").strip().strip("[]").lower().rstrip(".")
    if not norm:
        return True
    no_zone = norm.split("%", 1)[0]
    if norm in _METADATA_HOSTS or no_zone in _METADATA_HOSTS:
        return True
    try:
        ip = _unwrap_ip(ipaddress.ip_address(no_zone))
        if str(ip) in _METADATA_HOSTS:
            return True
        if ip.is_link_local or ip.is_multicast or ip.is_unspecified or _embeds_metadata_ipv4(ip):
            return True
    except ValueError:
        pass
    return False


def _validate_resolved_ip(ip: Any, host: str, *, allow_private: bool) -> None:
    unwrapped = _unwrap_ip(ip)
    if (
        str(unwrapped) in _METADATA_HOSTS
        or unwrapped.is_link_local
        or unwrapped.is_multicast
        or unwrapped.is_unspecified
        or (unwrapped.is_reserved and not unwrapped.is_loopback)
        or _embeds_metadata_ipv4(unwrapped)
    ):
        raise ValueError(f"blocked metadata/link-local host in upstream URL: {host}")
    if allow_private:
        return
    in_cgnat = isinstance(unwrapped, ipaddress.IPv4Address) and unwrapped in _CGNAT_NETWORK
    if unwrapped.is_loopback or unwrapped.is_private or in_cgnat or not unwrapped.is_global:
        raise ValueError(f"blocked private/loopback host in upstream URL: {host}")


def is_loopback_host(host: str) -> bool:
    norm = (host or "").strip().strip("[]").lower().rstrip(".")
    if norm == "localhost" or norm.endswith(".localhost"):
        return True
    if "%" in norm:
        return False
    try:
        return _unwrap_ip(ipaddress.ip_address(norm)).is_loopback
    except ValueError:
        return False


def url_origin(url: str) -> Tuple[str, str]:
    parsed = urllib.parse.urlsplit((url or "").strip())
    scheme = parsed.scheme.lower()
    host = (parsed.hostname or "").strip().lower().rstrip(".")
    try:
        port = parsed.port
    except ValueError as exc:
        raise ValueError("invalid port in upstream URL") from exc
    default_port = 443 if scheme == "https" else (80 if scheme == "http" else None)
    host_fmt = f"[{host}]" if ":" in host and not host.startswith("[") else host
    if port is None or port == default_port:
        return scheme, host_fmt
    return scheme, f"{host_fmt}:{port}"


def _resolve_and_validate_upstream(
    host: str,
    port: int,
    *,
    allow_private: bool,
    strict_dns: bool = True,
) -> List[Tuple[int, int, int, Any]]:
    """Resolve `host` once, validate ALL returned IPs against SSRF/IMDS rules,
    and return validated `(family, socktype, proto, sockaddr)` tuples for direct
    pinned dialing."""
    norm_host = (host or "").strip().strip("[]").lower().rstrip(".")
    if "%" in norm_host:
        raise ValueError(f"blocked zone-scoped host in upstream URL: {norm_host}")
    if _is_blocked_metadata_host(norm_host):
        raise ValueError(f"blocked metadata/link-local host in upstream URL: {norm_host}")
    if is_loopback_host(norm_host) and not allow_private:
        raise ValueError(f"blocked private/loopback host in upstream URL: {norm_host}")
    try:
        literal_ip = ipaddress.ip_address(norm_host)
    except ValueError:
        literal_ip = None
    if literal_ip is not None:
        _validate_resolved_ip(literal_ip, norm_host, allow_private=allow_private)
        if literal_ip.version == 6:
            return [(socket.AF_INET6, socket.SOCK_STREAM, 0, (str(literal_ip), port, 0, 0))]
        return [(socket.AF_INET, socket.SOCK_STREAM, 0, (str(literal_ip), port))]

    try:
        infos = socket.getaddrinfo(norm_host, port, type=socket.SOCK_STREAM)
    except OSError as exc:
        if strict_dns:
            raise ValueError(f"failed to resolve upstream host: {norm_host}") from exc
        return []
    if not infos:
        if strict_dns:
            raise ValueError(f"failed to resolve upstream host: {norm_host}")
        return []
    validated: List[Tuple[int, int, int, Any]] = []
    for family, socktype, proto, _canonname, sockaddr in infos:
        if not sockaddr:
            continue
        ip_str = str(sockaddr[0]).split("%", 1)[0]
        try:
            resolved_ip = ipaddress.ip_address(ip_str)
        except ValueError as exc:
            raise ValueError(f"unparseable resolved IP for upstream host: {norm_host}") from exc
        _validate_resolved_ip(resolved_ip, norm_host, allow_private=allow_private)
        validated.append((family, socktype, proto, sockaddr))
    if not validated and strict_dns:
        raise ValueError(f"failed to resolve upstream host: {norm_host}")
    return validated


def validate_upstream_url(
    url: str,
    *,
    allowed_origin: Optional[str] = None,
    require_https: bool = False,
    allow_private: Optional[bool] = None,
    strict_dns: bool = False,
    resolve_dns: bool = True,
) -> urllib.parse.SplitResult:
    cleaned_url = (url or "").strip()
    parsed = urllib.parse.urlsplit(cleaned_url)
    scheme = parsed.scheme.lower()
    safe_label = f"{scheme}://{parsed.netloc}{parsed.path}" if parsed.netloc else sanitize_error_message(cleaned_url)
    if scheme not in ("http", "https") or not parsed.netloc or not parsed.hostname:
        raise ValueError(f"unsupported upstream URL: {safe_label}")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("upstream URL must not embed credentials")
    try:
        parsed_port = parsed.port
    except ValueError as exc:
        raise ValueError(f"invalid port in upstream URL: {safe_label}") from exc
    if parsed_port is not None and not (1 <= parsed_port <= 65535):
        raise ValueError(f"invalid port in upstream URL: {safe_label}")
    host = parsed.hostname.strip().lower().rstrip(".")
    if "%" in host:
        raise ValueError(f"blocked zone-scoped host in upstream URL: {host}")
    if _is_blocked_metadata_host(host):
        raise ValueError(f"blocked metadata/link-local host in upstream URL: {host}")
    allow_priv = _allow_private_upstream(allow_private)
    if require_https and scheme != "https" and not (allow_priv and is_loopback_host(host)):
        raise ValueError(f"upstream URL must use https: {safe_label}")
    if allowed_origin:
        expected = url_origin(allowed_origin)
        actual = url_origin(cleaned_url)
        if actual != expected:
            raise ValueError(f"upstream URL origin {actual[0]}://{actual[1]} does not match configured origin")
    if is_loopback_host(host) and not allow_priv:
        raise ValueError(f"blocked private/loopback host in upstream URL: {host}")
    try:
        literal_ip = ipaddress.ip_address(host)
    except ValueError:
        literal_ip = None
    if literal_ip is not None:
        _validate_resolved_ip(literal_ip, host, allow_private=allow_priv)
        return parsed

    if resolve_dns:
        port = parsed_port or (443 if scheme == "https" else 80)
        _resolve_and_validate_upstream(host, port, allow_private=allow_priv, strict_dns=strict_dns)
    return parsed


def _dial_pinned_socket(
    host: str,
    port: int,
    *,
    allow_private: bool,
    timeout: Any,
    source_address: Optional[Tuple[str, int]] = None,
) -> socket.socket:
    candidates = _resolve_and_validate_upstream(
        host,
        port,
        allow_private=allow_private,
        strict_dns=True,
    )
    last_err: Optional[OSError] = None
    for family, socktype, proto, sockaddr in candidates:
        sock: Optional[socket.socket] = None
        try:
            sock = socket.socket(family, socktype, proto)
            if timeout is not socket._GLOBAL_DEFAULT_TIMEOUT:  # type: ignore[attr-defined]
                sock.settimeout(timeout)
            if source_address:
                sock.bind(source_address)
            sock.connect(sockaddr)
            return sock
        except OSError as exc:
            last_err = exc
            if sock is not None:
                try:
                    sock.close()
                except OSError:
                    pass
    if last_err is not None:
        raise last_err
    raise OSError(f"failed to connect to upstream host: {host}")


class _PinnedHTTPConnection(http.client.HTTPConnection):
    def __init__(self, host: str, port: Optional[int] = None, *, allow_private: bool = False, **kwargs: Any) -> None:
        self._allow_private = allow_private
        super().__init__(host, port=port, **kwargs)

    def connect(self) -> None:
        self.sock = _dial_pinned_socket(
            self.host,
            self.port,
            allow_private=self._allow_private,
            timeout=self.timeout,
            source_address=self.source_address,
        )


class _PinnedHTTPSConnection(http.client.HTTPSConnection):
    def __init__(
        self,
        host: str,
        port: Optional[int] = None,
        *,
        allow_private: bool = False,
        context: Optional[ssl.SSLContext] = None,
        **kwargs: Any,
    ) -> None:
        self._allow_private = allow_private
        super().__init__(host, port=port, context=context or ssl.create_default_context(), **kwargs)

    def connect(self) -> None:
        sock = _dial_pinned_socket(
            self.host,
            self.port,
            allow_private=self._allow_private,
            timeout=self.timeout,
            source_address=self.source_address,
        )
        server_hostname = (self._tunnel_host or self.host).strip("[]")
        try:
            self.sock = self._context.wrap_socket(sock, server_hostname=server_hostname)
        except Exception:
            try:
                sock.close()
            except OSError:
                pass
            raise


class _PinnedHTTPHandler(urllib.request.HTTPHandler):
    def __init__(self, *, allow_private: bool) -> None:
        super().__init__()
        self._allow_private = allow_private

    def http_open(self, req: urllib.request.Request) -> Any:
        allow_priv = self._allow_private

        def _factory(host: str, **kwargs: Any) -> _PinnedHTTPConnection:
            return _PinnedHTTPConnection(host, allow_private=allow_priv, **kwargs)

        return self.do_open(_factory, req)


class _PinnedHTTPSHandler(urllib.request.HTTPSHandler):
    def __init__(self, *, allow_private: bool, context: Optional[ssl.SSLContext] = None) -> None:
        super().__init__(context=context or ssl.create_default_context())
        self._allow_private = allow_private

    def https_open(self, req: urllib.request.Request) -> Any:
        allow_priv = self._allow_private

        def _factory(host: str, **kwargs: Any) -> _PinnedHTTPSConnection:
            return _PinnedHTTPSConnection(host, allow_private=allow_priv, **kwargs)

        return self.do_open(_factory, req, context=self._context)


class _SafeUpstreamRedirectHandler(urllib.request.HTTPRedirectHandler):
    def __init__(
        self,
        *,
        allowed_origin: Optional[str] = None,
        require_https: bool = False,
        allow_private: Optional[bool] = None,
        redirect_validator: Optional[Callable[[str], None]] = None,
    ) -> None:
        self._allowed_origin = allowed_origin
        self._require_https = require_https
        self._allow_private = allow_private
        self._redirect_validator = redirect_validator

    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[override]
        orig = urllib.parse.urlsplit(req.full_url)
        dest = validate_upstream_url(
            newurl,
            allowed_origin=self._allowed_origin,
            require_https=self._require_https,
            allow_private=self._allow_private,
            strict_dns=True,
            resolve_dns=False,
        )
        if orig.scheme.lower() == "https" and dest.scheme.lower() != "https":
            raise ValueError("refusing https->http redirect downgrade")
        if self._redirect_validator is not None:
            self._redirect_validator(newurl)
        redirected = super().redirect_request(req, fp, code, msg, headers, newurl)
        if redirected is not None and url_origin(req.full_url) != url_origin(newurl):
            # Never forward Authorization/Cookie credentials across origins.
            for hdr in list(redirected.headers.keys()):
                if hdr.lower() in ("authorization", "cookie", "x-acs-dingtalk-access-token"):
                    redirected.remove_header(hdr)
            for hdr in list(redirected.unredirected_hdrs.keys()):
                if hdr.lower() in ("authorization", "cookie", "x-acs-dingtalk-access-token"):
                    del redirected.unredirected_hdrs[hdr]
        return redirected


def http_bytes_request(
    method: str,
    url: str,
    *,
    headers: Optional[Dict[str, str]] = None,
    body: Optional[bytes] = None,
    timeout: float = 20.0,
    max_bytes: int = MAX_REQUEST_BYTES,
    allowed_origin: Optional[str] = None,
    require_https: bool = False,
    allow_private: Optional[bool] = None,
    redirect_validator: Optional[Callable[[str], None]] = None,
) -> Tuple[bytes, str]:
    """Perform a bounded stdlib HTTP request with pinned-DNS SSRF and redirect protections."""
    allow_priv = _allow_private_upstream(allow_private)
    validate_upstream_url(
        url,
        allowed_origin=allowed_origin,
        require_https=require_https,
        allow_private=allow_priv,
        strict_dns=True,
        resolve_dns=False,
    )
    req_headers = {"User-Agent": "rag-platform-plugin/2.0"}
    if headers:
        req_headers.update(headers)
    req = urllib.request.Request(url, data=body, headers=req_headers, method=method.upper())
    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}),
        _PinnedHTTPHandler(allow_private=allow_priv),
        _PinnedHTTPSHandler(allow_private=allow_priv),
        _SafeUpstreamRedirectHandler(
            allowed_origin=allowed_origin,
            require_https=require_https,
            allow_private=allow_priv,
            redirect_validator=redirect_validator,
        ),
    )
    try:
        with opener.open(req, timeout=timeout) as resp:
            raw = resp.read(max_bytes + 1)
            if len(raw) > max_bytes:
                raise ValueError(f"upstream response exceeded {max_bytes} byte limit")
            return raw, resp.headers.get("Content-Type", "application/octet-stream")
    except urllib.error.HTTPError as err:
        status = int(err.code)
        retry_after = _parse_retry_after(err.headers.get("Retry-After") if err.headers else None)
        try:
            err.close()
        except Exception:
            pass
        raise UpstreamHTTPError(status, f"upstream returned HTTP {status}", retry_after=retry_after) from err
    except (TimeoutError, socket.timeout) as err:
        raise UpstreamHTTPError(HTTPStatus.GATEWAY_TIMEOUT, "upstream request timed out") from err
    except urllib.error.URLError as err:
        if isinstance(err.reason, ValueError):
            raise err.reason
        if isinstance(err.reason, (TimeoutError, socket.timeout)):
            raise UpstreamHTTPError(HTTPStatus.GATEWAY_TIMEOUT, "upstream request timed out") from err
        raise UpstreamHTTPError(HTTPStatus.BAD_GATEWAY, "upstream connection failed") from err
    except (http.client.HTTPException, OSError) as err:
        raise UpstreamHTTPError(HTTPStatus.BAD_GATEWAY, "upstream HTTP connection error") from err


def http_json_request(
    method: str,
    url: str,
    *,
    headers: Optional[Dict[str, str]] = None,
    body: Optional[Dict[str, Any]] = None,
    timeout: float = 20.0,
    allowed_origin: Optional[str] = None,
    require_https: bool = False,
    allow_private: Optional[bool] = None,
    redirect_validator: Optional[Callable[[str], None]] = None,
) -> Dict[str, Any]:
    """Perform a bounded stdlib HTTP JSON request for live enterprise API calls."""
    req_headers = {"Accept": "application/json"}
    if headers:
        req_headers.update(headers)
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json; charset=utf-8")
    raw, _ = http_bytes_request(
        method,
        url,
        headers=req_headers,
        body=data,
        timeout=timeout,
        max_bytes=MAX_REQUEST_BYTES,
        allowed_origin=allowed_origin,
        require_https=require_https,
        allow_private=allow_private,
        redirect_validator=redirect_validator,
    )
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as err:
        raise UpstreamHTTPError(HTTPStatus.BAD_GATEWAY, "upstream returned invalid JSON") from err
    if not isinstance(parsed, dict):
        raise UpstreamHTTPError(HTTPStatus.BAD_GATEWAY, "upstream returned non-object JSON")
    return parsed


class BaseConnectorPlugin(abc.ABC):
    """Abstract base class for connector-plugin/v2 reference implementations."""

    plugin_type: str = "custom_plugin"
    display_name: str = "Custom Connector Plugin"
    description: str = ""

    @abc.abstractmethod
    def config_schema(self) -> Dict[str, Any]:
        """Return JSON Schema for pluginConfig validation (GET /v2/schema)."""

    @abc.abstractmethod
    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        """Probe upstream health and return `{ok, message, sampleCount}`."""

    @abc.abstractmethod
    def fetch_manifest_page(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
        *,
        cursor: str,
        page_size: int,
        since: str,
        max_items: int,
    ) -> ManifestPage:
        """Return one paginated manifest page."""

    @abc.abstractmethod
    def fetch_file(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
        item: Dict[str, Any],
    ) -> Tuple[bytes, str]:
        """Download one item and return `(raw_bytes, content_type)`."""


class PluginHTTPServer(ThreadingHTTPServer):
    """Threaded HTTP server carrying plugin & security configuration."""

    allow_reuse_address = True
    daemon_threads = True

    def __init__(
        self,
        server_address: Tuple[str, int],
        plugin: BaseConnectorPlugin,
        *,
        signing_secret: str = "",
        auth_header: str = "",
        auth_secret: str = "",
        allow_insecure_no_auth: bool = False,
        max_clock_skew_seconds: int = DEFAULT_MAX_CLOCK_SKEW_SECONDS,
        now_fn: Optional[Callable[[], float]] = None,
        request_timeout: float = 30.0,
        max_workers: int = 32,
    ) -> None:
        norm_signing = (signing_secret or "").strip()
        norm_header = (auth_header or "").strip()
        norm_auth_secret = (auth_secret or "").strip()
        if bool(norm_header) != bool(norm_auth_secret):
            raise ValueError("auth_header and auth_secret must both be configured together")
        has_auth = bool(norm_signing) or (bool(norm_header) and bool(norm_auth_secret))
        if not has_auth and not allow_insecure_no_auth:
            raise ValueError(
                "PluginHTTPServer requires signing_secret or auth_header+auth_secret "
                "(or explicit allow_insecure_no_auth=True)"
            )
        self.plugin = plugin
        self.signing_secret = norm_signing
        self.auth_header = norm_header
        self.auth_secret = norm_auth_secret
        self.allow_insecure_no_auth = bool(allow_insecure_no_auth)
        self.max_clock_skew_seconds = max_clock_skew_seconds
        self.now_fn = now_fn
        self.request_timeout = max(0.05, float(request_timeout))
        self.max_workers = max(1, int(max_workers))
        self._concurrency_sem = threading.BoundedSemaphore(self.max_workers)
        super().__init__(server_address, _PluginRequestHandler)

    def process_request(self, request: Any, client_address: Any) -> None:
        if not self._concurrency_sem.acquire(blocking=False):
            try:
                # Drain any already-sent request bytes so closing the socket
                # sends a clean TCP FIN instead of a TCP RST that discards the
                # 503 response on Windows/Winsock clients.
                request.settimeout(0.05)
                try:
                    request.recv(4096)
                except OSError:
                    pass
                request.settimeout(1.0)
                body = b'{"error":"server busy"}'
                request.sendall(
                    b"HTTP/1.1 503 Service Unavailable\r\n"
                    b"Content-Type: application/json; charset=utf-8\r\n"
                    + f"Content-Length: {len(body)}\r\n".encode("ascii")
                    + b"Connection: close\r\n\r\n"
                    + body
                )
            except OSError:
                pass
            finally:
                self.shutdown_request(request)
            return
        try:
            request.settimeout(self.request_timeout)
            super().process_request(request, client_address)
        except Exception:
            self._concurrency_sem.release()
            raise

    def process_request_thread(self, request: Any, client_address: Any) -> None:
        try:
            super().process_request_thread(request, client_address)
        finally:
            self._concurrency_sem.release()


class _PluginRequestHandler(BaseHTTPRequestHandler):
    server: PluginHTTPServer  # type: ignore[assignment]

    def setup(self) -> None:
        self.timeout = self.server.request_timeout
        self.request.settimeout(self.server.request_timeout)
        super().setup()

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        # Quiet default stderr logging in tests unless PLUGIN_VERBOSE=1.
        if os.environ.get("PLUGIN_VERBOSE") == "1":
            super().log_message(format, *args)

    def _send_json(
        self,
        status: int,
        payload: Dict[str, Any],
        headers: Optional[Dict[str, str]] = None,
    ) -> None:
        encoded = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(encoded)))
        if headers:
            for hdr_name, hdr_val in headers.items():
                self.send_header(hdr_name, hdr_val)
        self.end_headers()
        self.wfile.write(encoded)

    def _send_bytes(self, status: int, body: bytes, content_type: str) -> None:
        self.send_response(status)
        self.send_header("Content-Type", content_type or "application/octet-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _read_exact(self, length: int) -> Optional[bytes]:
        buf = bytearray()
        while len(buf) < length:
            try:
                chunk = self.rfile.read(length - len(buf))
            except (socket.timeout, TimeoutError):
                self.close_connection = True
                try:
                    self._send_json(HTTPStatus.REQUEST_TIMEOUT, {"error": "request body read timed out"})
                except OSError:
                    pass
                return None
            if not chunk:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "incomplete request body"})
                return None
            buf.extend(chunk)
        return bytes(buf)

    def _read_chunked_body(self) -> Optional[bytes]:
        buf = bytearray()
        while True:
            try:
                size_line = self.rfile.readline(_MAX_CHUNK_LINE_BYTES + 1)
            except (socket.timeout, TimeoutError):
                self.close_connection = True
                try:
                    self._send_json(HTTPStatus.REQUEST_TIMEOUT, {"error": "request body read timed out"})
                except OSError:
                    pass
                return None
            if not size_line or len(size_line) > _MAX_CHUNK_LINE_BYTES or not size_line.endswith(b"\n"):
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "malformed chunked request body"})
                return None
            size_token = size_line.split(b";", 1)[0].strip()
            if not size_token or not all(ch in b"0123456789abcdefABCDEF" for ch in size_token):
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid chunk size"})
                return None
            chunk_size = int(size_token, 16)
            if chunk_size == 0:
                for _ in range(_MAX_CHUNK_TRAILERS + 1):
                    try:
                        trailer = self.rfile.readline(_MAX_CHUNK_LINE_BYTES + 1)
                    except (socket.timeout, TimeoutError):
                        self.close_connection = True
                        try:
                            self._send_json(HTTPStatus.REQUEST_TIMEOUT, {"error": "request body read timed out"})
                        except OSError:
                            pass
                        return None
                    if not trailer or len(trailer) > _MAX_CHUNK_LINE_BYTES or not trailer.endswith(b"\n"):
                        self._send_json(HTTPStatus.BAD_REQUEST, {"error": "malformed chunked trailer"})
                        return None
                    if trailer in (b"\r\n", b"\n"):
                        return bytes(buf)
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "too many chunked trailers"})
                return None
            if len(buf) + chunk_size > MAX_REQUEST_BYTES:
                self._send_json(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, {"error": "request body exceeds 2 MiB limit"})
                return None
            chunk = self._read_exact(chunk_size)
            if chunk is None:
                return None
            buf.extend(chunk)
            try:
                crlf = self.rfile.readline(4)
            except (socket.timeout, TimeoutError):
                self.close_connection = True
                try:
                    self._send_json(HTTPStatus.REQUEST_TIMEOUT, {"error": "request body read timed out"})
                except OSError:
                    pass
                return None
            if crlf not in (b"\r\n", b"\n"):
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "missing chunk terminator"})
                return None

    def _read_bounded_body(self) -> Optional[bytes]:
        te_headers = self.headers.get_all("Transfer-Encoding") or []
        cl_headers = self.headers.get_all("Content-Length") or []
        if te_headers:
            if cl_headers:
                self._send_json(
                    HTTPStatus.BAD_REQUEST,
                    {"error": "conflicting Content-Length and Transfer-Encoding headers"},
                )
                return None
            codings = [
                part.strip().lower()
                for hdr in te_headers
                for part in hdr.split(",")
                if part.strip()
            ]
            if codings != ["chunked"]:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "unsupported Transfer-Encoding"})
                return None
            return self._read_chunked_body()

        if len(cl_headers) > 1:
            unique = {h.strip() for h in cl_headers}
            if len(unique) > 1:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "conflicting Content-Length headers"})
                return None
        raw_len = (cl_headers[0] if cl_headers else "0").strip()
        if not raw_len or not raw_len.isdigit():
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid Content-Length"})
            return None
        content_length = int(raw_len)
        if content_length > MAX_REQUEST_BYTES:
            self._send_json(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, {"error": "request body exceeds 2 MiB limit"})
            return None
        if content_length == 0:
            return b""
        return self._read_exact(content_length)

    def _authorize(self, method: str, path: str, body: bytes) -> bool:
        has_auth = bool(self.server.signing_secret) or (bool(self.server.auth_header) and bool(self.server.auth_secret))
        if not has_auth and not self.server.allow_insecure_no_auth:
            self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "plugin authentication is not configured"})
            return False
        if self.server.auth_header and self.server.auth_secret:
            provided = (self.headers.get(self.server.auth_header) or "").strip()
            if not hmac.compare_digest(provided.encode("utf-8"), self.server.auth_secret.encode("utf-8")):
                self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "invalid plugin auth header"})
                return False
        if self.server.signing_secret:
            now_val = self.server.now_fn() if self.server.now_fn else None
            ok, reason = verify_signature(
                self.server.signing_secret,
                self.headers.get(SIGNATURE_TIMESTAMP_HEADER, ""),
                method,
                path,
                body,
                self.headers.get(SIGNATURE_HEADER, ""),
                now=now_val,
                max_clock_skew_seconds=self.server.max_clock_skew_seconds,
            )
            if not ok:
                self._send_json(HTTPStatus.UNAUTHORIZED, {"error": reason})
                return False
        return True

    def do_GET(self) -> None:  # noqa: N802
        path = urllib.parse.urlsplit(self.path).path
        if path == "/healthz":
            self._send_json(
                HTTPStatus.OK,
                {
                    "status": "ok",
                    "schemaVersion": SCHEMA_VERSION,
                    "pluginType": self.server.plugin.plugin_type,
                },
            )
            return
        if path == "/v2/schema":
            if not self._authorize("GET", path, b""):
                return
            self._send_json(HTTPStatus.OK, self.server.plugin.config_schema())
            return
        self._send_json(HTTPStatus.NOT_FOUND, {"error": f"unknown GET endpoint {path}"})

    def do_POST(self) -> None:  # noqa: N802
        path = urllib.parse.urlsplit(self.path).path
        body = self._read_bounded_body()
        if body is None:
            return
        if not self._authorize("POST", path, body):
            return
        try:
            req = json.loads(body.decode("utf-8")) if body else {}
            if not isinstance(req, dict):
                raise ValueError("JSON request body must be an object")
        except Exception as exc:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": f"invalid JSON payload: {exc}"})
            return

        connector_id = str(req.get("connectorId", ""))
        config = req.get("config") or {}
        if not isinstance(config, dict):
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "config must be a JSON object"})
            return
        credential = req.get("credential")
        if credential is not None and not isinstance(credential, dict):
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "credential must be a JSON object"})
            return

        try:
            if path == "/v2/test":
                result = self.server.plugin.test_connection(connector_id, config, credential)
                self._send_json(HTTPStatus.OK, result)
                return
            if path == "/v2/manifest":
                page = self.server.plugin.fetch_manifest_page(
                    connector_id,
                    config,
                    credential,
                    cursor=str(req.get("cursor") or ""),
                    page_size=parse_strict_int(req.get("pageSize"), 100, name="pageSize", minimum=1),
                    since=str(req.get("since") or ""),
                    max_items=parse_strict_int(req.get("maxItems"), 500, name="maxItems", minimum=1),
                )
                self._send_json(HTTPStatus.OK, page.to_dict())
                return
            if path == "/v2/fetch":
                item = req.get("item")
                if not isinstance(item, dict) or not item.get("id"):
                    self._send_json(HTTPStatus.BAD_REQUEST, {"error": "item.id is required"})
                    return
                content, content_type = self.server.plugin.fetch_file(connector_id, config, credential, item)
                self._send_bytes(HTTPStatus.OK, content, content_type)
                return
        except UpstreamHTTPError as exc:
            extra_headers: Dict[str, str] = {}
            if exc.status in (HTTPStatus.TOO_MANY_REQUESTS, HTTPStatus.SERVICE_UNAVAILABLE) and exc.retry_after is not None:
                extra_headers["Retry-After"] = str(exc.retry_after)
            if exc.status == HTTPStatus.UNAUTHORIZED:
                self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "upstream authentication failed"})
            elif exc.status == HTTPStatus.FORBIDDEN:
                self._send_json(HTTPStatus.FORBIDDEN, {"error": "upstream access forbidden"})
            elif exc.status == HTTPStatus.NOT_FOUND:
                self._send_json(HTTPStatus.NOT_FOUND, {"error": "upstream resource not found"})
            elif exc.status == HTTPStatus.TOO_MANY_REQUESTS:
                self._send_json(
                    HTTPStatus.TOO_MANY_REQUESTS,
                    {"error": "upstream rate limited"},
                    headers=extra_headers or None,
                )
            elif exc.status == HTTPStatus.SERVICE_UNAVAILABLE:
                self._send_json(
                    HTTPStatus.SERVICE_UNAVAILABLE,
                    {"error": "upstream service unavailable"},
                    headers=extra_headers or None,
                )
            elif exc.status == HTTPStatus.GATEWAY_TIMEOUT:
                self._send_json(HTTPStatus.GATEWAY_TIMEOUT, {"error": "upstream request timed out"})
            elif exc.status >= 500:
                self._send_json(HTTPStatus.BAD_GATEWAY, {"error": "upstream bad gateway"})
            else:
                self._send_json(HTTPStatus.BAD_GATEWAY, {"error": f"upstream rejected request (HTTP {exc.status})"})
            return
        except KeyError as exc:
            self._send_json(HTTPStatus.NOT_FOUND, {"error": f"item not found: {sanitize_error_message(str(exc))}"})
            return
        except ValueError as exc:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": sanitize_error_message(str(exc))})
            return
        except Exception as exc:
            if os.environ.get("PLUGIN_VERBOSE") == "1":
                self.log_message("plugin internal error: %s", sanitize_error_message(str(exc)))
            self._send_json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": "internal plugin error"})
            return

        self._send_json(HTTPStatus.NOT_FOUND, {"error": f"unknown POST endpoint {path}"})


def serve_plugin(plugin: BaseConnectorPlugin, default_port: int) -> None:
    """Standard CLI entrypoint for running a connector-plugin/v2 HTTP server."""
    parser = argparse.ArgumentParser(description=f"Run {plugin.display_name} ({SCHEMA_VERSION})")
    parser.add_argument("--host", default=os.environ.get("PLUGIN_HOST", "127.0.0.1"))
    parser.add_argument("--port", type=int, default=int(os.environ.get("PLUGIN_PORT", str(default_port))))
    parser.add_argument(
        "--allow-insecure-no-auth",
        action="store_true",
        default=False,
        help="Explicitly allow running without HMAC signing or static auth header (development only).",
    )
    args = parser.parse_args()

    signing_secret = os.environ.get("CONNECTOR_PLUGIN_SIGNING_SECRET", "").strip()
    auth_header = os.environ.get("CONNECTOR_PLUGIN_AUTH_HEADER", "").strip()
    auth_secret = os.environ.get("CONNECTOR_PLUGIN_AUTH_SECRET", "").strip()

    try:
        server = PluginHTTPServer(
            (args.host, args.port),
            plugin,
            signing_secret=signing_secret,
            auth_header=auth_header,
            auth_secret=auth_secret,
            allow_insecure_no_auth=args.allow_insecure_no_auth,
        )
    except ValueError as exc:
        parser.error(str(exc))
    print(f"[{plugin.plugin_type}] listening on http://{args.host}:{args.port} ({SCHEMA_VERSION})")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
