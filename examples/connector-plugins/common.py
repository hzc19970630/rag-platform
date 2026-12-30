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
import hashlib
import hmac
import json
import os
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
    content: bytes
    content_type: str = "text/markdown; charset=utf-8"
    url: str = ""
    updated_at: str = ""
    deleted: bool = False
    acl: Optional[ACLData] = None

    @property
    def sha256(self) -> str:
        return hashlib.sha256(self.content).hexdigest()

    def to_manifest_dict(self) -> Dict[str, Any]:
        entry: Dict[str, Any] = {
            "id": self.id,
            "url": self.url or f"/v2/fetch/{urllib.parse.quote(self.id, safe='')}",
            "path": self.path,
            "version": self.version,
            "sha256": self.sha256 if not self.deleted else "",
        }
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
    if not secret:
        return True, ""
    ts_str = (timestamp or "").strip()
    sig_str = (signature_header or "").strip()
    if not ts_str or not sig_str:
        return False, "missing plugin signature headers"
    try:
        ts_val = int(ts_str)
    except ValueError:
        return False, "invalid plugin signature timestamp"
    current = time.time() if now is None else now
    if max_clock_skew_seconds > 0 and abs(current - ts_val) > max_clock_skew_seconds:
        return False, "plugin signature timestamp outside allowed replay window"
    expected = sign_request(secret, ts_str, method, path, body)
    if not hmac.compare_digest(expected, sig_str):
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


def paginate_items(
    items: List[PluginItem],
    deleted_ids: List[str],
    cursor: str,
    page_size: int,
    since: str = "",
    default_acl: Optional[ACLData] = None,
    extra_cursor_fields: Optional[Dict[str, Any]] = None,
) -> ManifestPage:
    """Slice items deterministically with opaque base64 cursors and `since` filtering."""
    clamped_size = max(1, min(int(page_size or 100), 500))
    offset = 0
    if cursor:
        state = decode_cursor(cursor)
        offset = int(state.get("offset", 0))
        if offset < 0:
            raise ValueError("negative cursor offset")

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
    return ManifestPage(
        items=[item.to_manifest_dict() for item in page_slice],
        deleted_external_ids=emit_deleted,
        default_acl=default_acl.to_dict() if default_acl and offset == 0 else None,
        has_more=has_more,
        next_cursor=next_cursor,
    )


def http_json_request(
    method: str,
    url: str,
    *,
    headers: Optional[Dict[str, str]] = None,
    body: Optional[Dict[str, Any]] = None,
    timeout: float = 20.0,
) -> Dict[str, Any]:
    """Perform a bounded stdlib HTTP JSON request for live enterprise API calls."""
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https") or not parsed.netloc:
        raise ValueError(f"unsupported upstream URL: {url}")
    req_headers = {"Accept": "application/json", "User-Agent": "rag-platform-plugin/2.0"}
    if headers:
        req_headers.update(headers)
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json; charset=utf-8")
    req = urllib.request.Request(url, data=data, headers=req_headers, method=method.upper())
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read(MAX_REQUEST_BYTES + 1)
        if len(raw) > MAX_REQUEST_BYTES:
            raise ValueError("upstream JSON response exceeded 2 MiB limit")
        return json.loads(raw.decode("utf-8"))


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

    def __init__(
        self,
        server_address: Tuple[str, int],
        plugin: BaseConnectorPlugin,
        *,
        signing_secret: str = "",
        auth_header: str = "",
        auth_secret: str = "",
        max_clock_skew_seconds: int = DEFAULT_MAX_CLOCK_SKEW_SECONDS,
        now_fn: Optional[Callable[[], float]] = None,
    ) -> None:
        self.plugin = plugin
        self.signing_secret = signing_secret
        self.auth_header = auth_header
        self.auth_secret = auth_secret
        self.max_clock_skew_seconds = max_clock_skew_seconds
        self.now_fn = now_fn
        super().__init__(server_address, _PluginRequestHandler)


class _PluginRequestHandler(BaseHTTPRequestHandler):
    server: PluginHTTPServer  # type: ignore[assignment]

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        # Quiet default stderr logging in tests unless PLUGIN_VERBOSE=1.
        if os.environ.get("PLUGIN_VERBOSE") == "1":
            super().log_message(format, *args)

    def _send_json(self, status: int, payload: Dict[str, Any]) -> None:
        encoded = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def _send_bytes(self, status: int, body: bytes, content_type: str) -> None:
        self.send_response(status)
        self.send_header("Content-Type", content_type or "application/octet-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _read_bounded_body(self) -> Optional[bytes]:
        raw_len = self.headers.get("Content-Length", "0").strip()
        try:
            content_length = int(raw_len)
        except ValueError:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid Content-Length"})
            return None
        if content_length < 0 or content_length > MAX_REQUEST_BYTES:
            self._send_json(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, {"error": "request body exceeds 2 MiB limit"})
            return None
        if content_length == 0:
            return b""
        return self.rfile.read(content_length)

    def _authorize(self, method: str, path: str, body: bytes) -> bool:
        if self.server.auth_header and self.server.auth_secret:
            provided = (self.headers.get(self.server.auth_header) or "").strip()
            if not hmac.compare_digest(provided, self.server.auth_secret):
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
                    page_size=int(req.get("pageSize") or 100),
                    since=str(req.get("since") or ""),
                    max_items=int(req.get("maxItems") or 500),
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
        except KeyError as exc:
            self._send_json(HTTPStatus.NOT_FOUND, {"error": f"item not found: {exc}"})
            return
        except ValueError as exc:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)})
            return
        except Exception as exc:
            self._send_json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": f"plugin error: {exc}"})
            return

        self._send_json(HTTPStatus.NOT_FOUND, {"error": f"unknown POST endpoint {path}"})


def serve_plugin(plugin: BaseConnectorPlugin, default_port: int) -> None:
    """Standard CLI entrypoint for running a connector-plugin/v2 HTTP server."""
    parser = argparse.ArgumentParser(description=f"Run {plugin.display_name} ({SCHEMA_VERSION})")
    parser.add_argument("--host", default=os.environ.get("PLUGIN_HOST", "127.0.0.1"))
    parser.add_argument("--port", type=int, default=int(os.environ.get("PLUGIN_PORT", str(default_port))))
    args = parser.parse_args()

    signing_secret = os.environ.get("CONNECTOR_PLUGIN_SIGNING_SECRET", "").strip()
    auth_header = os.environ.get("CONNECTOR_PLUGIN_AUTH_HEADER", "").strip()
    auth_secret = os.environ.get("CONNECTOR_PLUGIN_AUTH_SECRET", "").strip()

    server = PluginHTTPServer(
        (args.host, args.port),
        plugin,
        signing_secret=signing_secret,
        auth_header=auth_header,
        auth_secret=auth_secret,
    )
    print(f"[{plugin.plugin_type}] listening on http://{args.host}:{args.port} ({SCHEMA_VERSION})")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
