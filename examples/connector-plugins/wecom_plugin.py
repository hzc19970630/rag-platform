#!/usr/bin/env python3
"""WeCom (企业微信) WeDrive & Docs reference connector-plugin/v2 server.

Supports:
  - WeDrive spaces & file listing (`/cgi-bin/wedrive/space_info`, `/cgi-bin/wedrive/file_list`)
  - WeDrive file download & Wedoc export (`/cgi-bin/wedrive/file_download`, `/cgi-bin/wedoc/document/get`)
  - Department & member ACL mapping (`auth_info` -> `wecom:dept:<id>`, `wecom:user:<userid>`)
  - Cursor pagination, `since` incremental filtering, and deleted file tombstones
"""

from __future__ import annotations

import json
import urllib.parse
from typing import Any, Callable, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    TokenCache,
    UpstreamHTTPError,
    decode_cursor,
    encode_cursor,
    http_bytes_request,
    http_json_request,
    is_loopback_host,
    is_updated_since,
    paginate_items,
    parse_strict_int,
    serve_plugin,
    url_origin,
    validate_upstream_url,
)

_WECOM_ALLOWED_DOWNLOAD_SUFFIXES = (
    ".weixin.qq.com",
    ".wework.qq.com",
    ".qpic.cn",
    ".myqcloud.com",
)
_WEDOC_FILE_TYPES = frozenset({3, 4, 5})
_WECOM_TOKEN_EXPIRED_CODES = frozenset({40001, 40014, 42001})
_WECOM_RATE_LIMIT_CODES = frozenset({45009, 45033})
_WECOM_FORBIDDEN_CODES = frozenset({48002, 48009, 60011, 60020})
_WECOM_NOT_FOUND_CODES = frozenset({60102, 60111, 640004})


def _check_wecom_response(resp: Dict[str, Any], op: str) -> None:
    errcode = resp.get("errcode", 0)
    if errcode == 0:
        return
    if errcode in _WECOM_TOKEN_EXPIRED_CODES:
        raise UpstreamHTTPError(401, f"wecom {op} unauthorized")
    if errcode in _WECOM_RATE_LIMIT_CODES:
        raise UpstreamHTTPError(429, f"wecom {op} rate limited")
    if errcode in _WECOM_FORBIDDEN_CODES:
        raise UpstreamHTTPError(403, f"wecom {op} forbidden")
    if errcode in _WECOM_NOT_FOUND_CODES:
        raise UpstreamHTTPError(404, f"wecom {op} not found")
    raise UpstreamHTTPError(502, f"wecom {op} failed (errcode {errcode})")


def _is_allowed_wecom_download_url(download_url: str, base_url: str) -> bool:
    base_host = urllib.parse.urlsplit(base_url).hostname or ""
    parsed = validate_upstream_url(download_url, require_https=not is_loopback_host(base_host), resolve_dns=False)
    if url_origin(download_url) == url_origin(base_url):
        return True
    host = (parsed.hostname or "").lower().rstrip(".")
    return parsed.scheme.lower() == "https" and any(
        host.endswith(suffix) for suffix in _WECOM_ALLOWED_DOWNLOAD_SUFFIXES
    )


def _demo_wecom_items() -> Tuple[List[PluginItem], List[str]]:
    items = [
        PluginItem(
            id="wecom:wedrive:sp_ops:file_101",
            path="/微盘/运营中心/客户服务SLA标准.md",
            version="mtime-1772342400",
            updated_at="2026-03-02T10:00:00Z",
            content=(
                "# 客户服务 SLA 标准\n\n"
                "P1 故障 15 分钟响应，2 小时恢复；P2 故障 1 小时响应。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["wecom:dept:1001", "wecom:dept:1002"],
                users=["wecom:user:zhangsan"],
            ),
        ),
        PluginItem(
            id="wecom:wedrive:sp_sales:file_102",
            path="/微盘/销售体系/2026大客户报价审批指引.md",
            version="mtime-1773120000",
            updated_at="2026-03-11T08:00:00Z",
            content=(
                "# 2026 大客户报价审批指引\n\n"
                "折扣低于 75 折须经大区总监与法务联合审批。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["wecom:dept:2001"],
                groups=["wecom:tag:enterprise_sales"],
                users=["wecom:user:sales_vp"],
            ),
        ),
        PluginItem(
            id="wecom:wedoc:sp_legal:doc_103",
            path="/企业微信文档/法务合规/数据跨境评估清单.md",
            version="mtime-1774502400",
            updated_at="2026-03-27T11:30:00Z",
            content=(
                "# 数据跨境评估清单\n\n"
                "涉及个人信息出境前必须完成 PIA 影响评估并留存审计记录。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["wecom:dept:3005"],
                principals=[{"type": "department", "id": "wecom:dept:3005", "role": "viewer"}],
            ),
        ),
    ]
    deleted_ids = ["wecom:wedrive:sp_sales:file_099_deprecated"]
    return items, deleted_ids


class WeComConnectorPlugin(BaseConnectorPlugin):
    plugin_type = "wecom_wedrive"
    display_name = "WeCom WeDrive & Docs (企业微信微盘与文档)"
    description = "Sync WeCom WeDrive spaces, smart docs, and department/user ACLs."

    def __init__(self) -> None:
        self._token_cache = TokenCache()

    def config_schema(self) -> Dict[str, Any]:
        return {
            "$schema": "https://json-schema.org/draft/2020-12/schema",
            "title": self.display_name,
            "type": "object",
            "properties": {
                "apiBaseUrl": {
                    "type": "string",
                    "default": "https://qyapi.weixin.qq.com",
                    "description": "WeCom API endpoint (or private WeCom gateway URL).",
                },
                "corpId": {"type": "string", "description": "Enterprise CorpID."},
                "spaceIds": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "WeDrive space IDs to synchronize.",
                },
                "fatherId": {"type": "string", "description": "Optional root folder fileid."},
                "useDemoData": {"type": "boolean", "default": False},
            },
        }

    def _is_demo_mode(self, config: Dict[str, Any]) -> bool:
        return config.get("useDemoData") is True

    def _parse_space_ids(self, config: Dict[str, Any], *, required: bool) -> List[str]:
        raw = config.get("spaceIds")
        if raw is None:
            spaces: List[str] = []
        elif not isinstance(raw, list):
            raise ValueError("wecom config.spaceIds must be a list of space IDs")
        else:
            spaces = [str(s).strip() for s in raw if str(s).strip()]
        if required and not spaces:
            raise ValueError("wecom live mode requires non-empty config.spaceIds")
        return spaces

    def _require_live_config(
        self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]
    ) -> Tuple[str, Dict[str, Any]]:
        if not str(config.get("corpId") or "").strip():
            raise ValueError("wecom live mode requires config.corpId (or set useDemoData=true for fixtures)")
        if not credential or not str(credential.get("token") or "").strip():
            raise ValueError("wecom live mode requires credential.token (or set useDemoData=true for fixtures)")
        raw_base = config.get("apiBaseUrl")
        if raw_base is not None and not str(raw_base).strip():
            raise ValueError("wecom live mode requires a non-empty config.apiBaseUrl")
        base_url = str(raw_base or "https://qyapi.weixin.qq.com").strip().rstrip("/")
        validate_upstream_url(base_url, resolve_dns=False)
        return base_url, credential

    def _get_live_token_with_key(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[str, str]:
        base_url = str(config.get("apiBaseUrl") or "https://qyapi.weixin.qq.com").strip().rstrip("/")
        corp_id = str(config.get("corpId") or "").strip()
        secret = str(credential.get("token") or "").strip()
        cache_key = TokenCache.make_key("wecom", base_url, corp_id, secret)

        def _fetch() -> Tuple[str, float]:
            qs = urllib.parse.urlencode({"corpid": corp_id, "corpsecret": secret})
            resp = http_json_request(
                "GET",
                f"{base_url}/cgi-bin/gettoken?{qs}",
                allowed_origin=base_url,
            )
            _check_wecom_response(resp, "gettoken")
            if not resp.get("access_token"):
                raise UpstreamHTTPError(401, "wecom gettoken failed: missing access_token")
            try:
                ttl = float(resp.get("expires_in", 7200))
            except (TypeError, ValueError):
                ttl = 7200.0
            return str(resp["access_token"]), ttl

        return self._token_cache.get_or_fetch(cache_key, _fetch), cache_key

    def _get_live_token(self, config: Dict[str, Any], credential: Dict[str, Any]) -> str:
        token, _ = self._get_live_token_with_key(config, credential)
        return token

    def _call_with_token(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        fn: Callable[[str], Dict[str, Any]],
        *,
        op: str = "api",
    ) -> Dict[str, Any]:
        for attempt in range(2):
            token, cache_key = self._get_live_token_with_key(config, credential)
            try:
                resp = fn(token)
            except UpstreamHTTPError as exc:
                if exc.status == 401 and attempt == 0:
                    self._token_cache.invalidate_if_matches(cache_key, token)
                    continue
                raise
            errcode = resp.get("errcode", 0)
            if errcode in _WECOM_TOKEN_EXPIRED_CODES:
                if attempt == 0:
                    self._token_cache.invalidate_if_matches(cache_key, token)
                    continue
                raise UpstreamHTTPError(401, f"wecom {op} unauthorized")
            _check_wecom_response(resp, op)
            return resp
        raise UpstreamHTTPError(401, "wecom authentication failed")

    def _map_space_acl(self, auth_list: List[Dict[str, Any]]) -> ACLData:
        acl = ACLData()
        for entry in auth_list:
            entry_type = int(entry.get("type") or 0)
            if entry_type == 2 and entry.get("departmentid") is not None:
                acl.departments.append(f"wecom:dept:{entry['departmentid']}")
            elif entry_type == 1 and entry.get("userid"):
                acl.users.append(f"wecom:user:{entry['userid']}")
        return acl

    def _fetch_live_page(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        *,
        cursor: str,
        page_size: int,
        since: str,
        max_items: int,
    ) -> ManifestPage:
        base_url, cred = self._require_live_config(config, credential)
        space_ids = self._parse_space_ids(config, required=True)
        space_idx = 0
        start = 0
        if cursor:
            state = decode_cursor(cursor)
            if "spaceIdx" in state:
                space_idx = parse_strict_int(
                    state["spaceIdx"], 0, name="cursor spaceIdx", minimum=0, allow_none=False
                )
            if "start" in state:
                start = parse_strict_int(
                    state["start"], 0, name="cursor start", minimum=0, allow_none=False
                )

        effective_limit = max(
            1,
            min(
                parse_strict_int(page_size, 100, name="pageSize", minimum=1),
                parse_strict_int(max_items, 500, name="maxItems", minimum=1),
                100,
            ),
        )
        since_norm = (since or "").strip()
        if since_norm:
            is_updated_since(None, since_norm)

        if space_idx >= len(space_ids):
            return ManifestPage(
                items=[],
                has_more=False,
                next_cursor="",
                sync_mode="incremental" if since_norm else "",
            )

        space_id = space_ids[space_idx]
        info = self._call_with_token(
            config,
            cred,
            lambda tok: http_json_request(
                "POST",
                f"{base_url}/cgi-bin/wedrive/space_info?access_token={urllib.parse.quote(tok, safe='')}",
                body={"spaceid": space_id},
                allowed_origin=base_url,
            ),
            op="space_info",
        )
        auth_list = ((info.get("space_info") or {}).get("auth_list") or {}).get("auth_info") or []
        space_acl = self._map_space_acl(auth_list)

        listing = self._call_with_token(
            config,
            cred,
            lambda tok: http_json_request(
                "POST",
                f"{base_url}/cgi-bin/wedrive/file_list?access_token={urllib.parse.quote(tok, safe='')}",
                body={
                    "spaceid": space_id,
                    "fatherid": str(config.get("fatherId") or space_id),
                    "sort_type": 1,
                    "start": start,
                    "limit": effective_limit,
                },
                allowed_origin=base_url,
            ),
            op="file_list",
        )
        file_list = (listing.get("file_list") or {}).get("item") or []
        items: List[PluginItem] = []
        for f in file_list:
            file_id = str(f.get("fileid") or "").strip()
            name = str(f.get("file_name") or file_id).strip()
            file_type = int(f.get("file_type") or 0)
            if not file_id or file_type == 1:  # skip folders
                continue
            mtime = f.get("mtime")
            if since_norm and not is_updated_since(mtime, since_norm):
                continue
            is_wedoc = file_type in _WEDOC_FILE_TYPES or bool(str(f.get("docid") or "").strip())
            if is_wedoc:
                doc_id = str(f.get("docid") or file_id).strip()
                ext_id = f"wecom:wedoc:{space_id}:{doc_id}"
            else:
                ext_id = f"wecom:wedrive:{space_id}:{file_id}"
            items.append(
                PluginItem(
                    id=ext_id,
                    path=f"/{space_id}/{name}",
                    version=str(mtime or "1"),
                    updated_at=str(mtime or ""),
                    content=b"",
                    acl=space_acl,
                )
            )

        raw_next_start = listing.get("next_start")
        if isinstance(raw_next_start, int) and not isinstance(raw_next_start, bool):
            next_start = raw_next_start
        elif isinstance(raw_next_start, str) and raw_next_start.strip().isdigit():
            next_start = int(raw_next_start.strip())
        else:
            next_start = start + len(file_list)
        space_has_more = bool(listing.get("has_more")) and next_start > start
        if space_has_more:
            has_more = True
            next_cursor = encode_cursor({"spaceIdx": space_idx, "start": next_start})
        elif space_idx + 1 < len(space_ids):
            has_more = True
            next_cursor = encode_cursor({"spaceIdx": space_idx + 1, "start": 0})
        else:
            has_more = False
            next_cursor = ""

        return ManifestPage(
            items=[it.to_manifest_dict() for it in items],
            has_more=has_more,
            next_cursor=next_cursor,
            sync_mode="incremental" if since_norm else "",
        )

    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        if not self._is_demo_mode(config):
            _, cred = self._require_live_config(config, credential)
            self._get_live_token(config, cred)
            page = self._fetch_live_page(config, cred, cursor="", page_size=5, since="", max_items=5)
            return {
                "ok": True,
                "message": f"WeCom WeDrive reachable ({len(page.items)} sample files)",
                "sampleCount": len(page.items),
            }
        items, _ = _demo_wecom_items()
        return {"ok": True, "message": f"WeCom WeDrive plugin ready in demo mode ({len(items)} items)", "sampleCount": len(items)}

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
        if not self._is_demo_mode(config):
            _, cred = self._require_live_config(config, credential)
            return self._fetch_live_page(
                config,
                cred,
                cursor=cursor,
                page_size=page_size,
                since=since,
                max_items=max_items,
            )

        items, deleted = _demo_wecom_items()
        space_filter = set(self._parse_space_ids(config, required=False))
        if space_filter:
            items = [it for it in items if any(f":{sp}:" in it.id for sp in space_filter)]

        return paginate_items(items, deleted, cursor=cursor, page_size=min(page_size, max_items), since=since)

    def fetch_file(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
        item: Dict[str, Any],
    ) -> Tuple[bytes, str]:
        item_id = str(item.get("id") or "")
        if not self._is_demo_mode(config):
            base_url, cred = self._require_live_config(config, credential)
            parts = item_id.split(":")
            if len(parts) < 4 or not parts[-1].strip():
                raise ValueError("invalid wecom item id")
            item_kind = parts[1].strip().lower()
            target_id = parts[-1].strip()
            if item_kind == "wedoc":
                resp = self._call_with_token(
                    config,
                    cred,
                    lambda tok: http_json_request(
                        "POST",
                        f"{base_url}/cgi-bin/wedoc/document/get?access_token={urllib.parse.quote(tok, safe='')}",
                        body={"docid": target_id},
                        allowed_origin=base_url,
                    ),
                    op="wedoc fetch",
                )
                doc_payload = resp.get("document")
                if isinstance(doc_payload, (dict, list)):
                    encoded = json.dumps(doc_payload, ensure_ascii=False).encode("utf-8")
                else:
                    encoded = str(doc_payload or "").encode("utf-8")
                return encoded, "application/json; charset=utf-8"

            if item_kind != "wedrive":
                raise ValueError(f"unsupported wecom item kind: {item_kind}")
            resp = self._call_with_token(
                config,
                cred,
                lambda tok: http_json_request(
                    "POST",
                    f"{base_url}/cgi-bin/wedrive/file_download?access_token={urllib.parse.quote(tok, safe='')}",
                    body={"fileid": target_id},
                    allowed_origin=base_url,
                ),
                op="wedrive download",
            )
            download_url = str(resp.get("download_url") or "").strip()

            def _validate_download_hop(target_url: str) -> None:
                if not _is_allowed_wecom_download_url(target_url, base_url):
                    raise ValueError("wecom wedrive download_url host is not permitted")

            if not download_url:
                raise ValueError("wecom wedrive download_url host is not permitted")
            _validate_download_hop(download_url)
            dl_headers: Dict[str, str] = {}
            cookie_name = str(resp.get("cookie_name") or "").strip()
            cookie_value = str(resp.get("cookie_value") or "").strip()
            if cookie_name and cookie_value:
                if any(ch in cookie_name or ch in cookie_value for ch in ("\r", "\n")):
                    raise ValueError("invalid wecom download cookie header")
                dl_headers["Cookie"] = f"{cookie_name}={cookie_value}"
            base_host = urllib.parse.urlsplit(base_url).hostname or ""
            return http_bytes_request(
                "GET",
                download_url,
                headers=dl_headers,
                timeout=30.0,
                max_bytes=100 * 1024 * 1024,
                require_https=not is_loopback_host(base_host),
                redirect_validator=_validate_download_hop,
            )

        items, _ = _demo_wecom_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(WeComConnectorPlugin(), default_port=9102)
