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
from typing import Any, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    TokenCache,
    http_bytes_request,
    http_json_request,
    is_loopback_host,
    paginate_items,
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


def _is_allowed_wecom_download_url(download_url: str, base_url: str) -> bool:
    base_host = urllib.parse.urlsplit(base_url).hostname or ""
    parsed = validate_upstream_url(download_url, require_https=not is_loopback_host(base_host))
    if (parsed.scheme.lower(), parsed.netloc.lower()) == url_origin(base_url):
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
                "useDemoData": {"type": "boolean", "default": True},
            },
        }

    def _is_live_mode(self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> bool:
        if config.get("useDemoData") is True:
            return False
        return bool(credential and credential.get("token") and config.get("corpId"))

    def _get_live_token(self, config: Dict[str, Any], credential: Dict[str, Any]) -> str:
        base_url = str(config.get("apiBaseUrl") or "https://qyapi.weixin.qq.com").rstrip("/")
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
            if resp.get("errcode", 0) != 0 or not resp.get("access_token"):
                raise ValueError(f"wecom gettoken failed: {resp.get('errmsg', 'unknown error')}")
            try:
                ttl = float(resp.get("expires_in", 7200))
            except (TypeError, ValueError):
                ttl = 7200.0
            return str(resp["access_token"]), ttl

        return self._token_cache.get_or_fetch(cache_key, _fetch)

    def _map_space_acl(self, auth_list: List[Dict[str, Any]]) -> ACLData:
        acl = ACLData()
        for entry in auth_list:
            entry_type = int(entry.get("type") or 0)
            if entry_type == 2 and entry.get("departmentid") is not None:
                acl.departments.append(f"wecom:dept:{entry['departmentid']}")
            elif entry_type == 1 and entry.get("userid"):
                acl.users.append(f"wecom:user:{entry['userid']}")
        return acl

    def _list_live_items(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[List[PluginItem], List[str]]:
        base_url = str(config.get("apiBaseUrl") or "https://qyapi.weixin.qq.com").rstrip("/")
        token = self._get_live_token(config, credential)
        space_ids = [str(s) for s in (config.get("spaceIds") or []) if str(s).strip()]
        items: List[PluginItem] = []

        for space_id in space_ids:
            info = http_json_request(
                "POST",
                f"{base_url}/cgi-bin/wedrive/space_info?access_token={urllib.parse.quote(token, safe='')}",
                body={"spaceid": space_id},
                allowed_origin=base_url,
            )
            auth_list = ((info.get("space_info") or {}).get("auth_list") or {}).get("auth_info") or []
            space_acl = self._map_space_acl(auth_list)

            start = 0
            while True:
                listing = http_json_request(
                    "POST",
                    f"{base_url}/cgi-bin/wedrive/file_list?access_token={urllib.parse.quote(token, safe='')}",
                    body={
                        "spaceid": space_id,
                        "fatherid": str(config.get("fatherId") or space_id),
                        "sort_type": 1,
                        "start": start,
                        "limit": 100,
                    },
                    allowed_origin=base_url,
                )
                file_list = (listing.get("file_list") or {}).get("item") or []
                for f in file_list:
                    file_id = str(f.get("fileid") or "").strip()
                    name = str(f.get("file_name") or file_id).strip()
                    file_type = int(f.get("file_type") or 0)
                    if not file_id or file_type == 1:  # skip folders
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
                            version=str(f.get("mtime") or "1"),
                            content=b"",
                            acl=space_acl,
                        )
                    )
                if not listing.get("has_more"):
                    break
                next_start = int(listing.get("next_start") or (start + len(file_list)))
                if next_start <= start:
                    break
                start = next_start
        return items, []

    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        if self._is_live_mode(config, credential):
            assert credential is not None
            items, _ = self._list_live_items(config, credential)
            return {"ok": True, "message": f"WeCom WeDrive reachable ({len(items)} files)", "sampleCount": len(items)}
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
        if self._is_live_mode(config, credential):
            assert credential is not None
            items, deleted = self._list_live_items(config, credential)
        else:
            items, deleted = _demo_wecom_items()
            space_filter = {str(s) for s in (config.get("spaceIds") or []) if str(s).strip()}
            if space_filter:
                items = [it for it in items if any(f":{sp}:" in it.id for sp in space_filter)]

        return paginate_items(items, deleted, cursor=cursor, page_size=page_size, since=since)

    def fetch_file(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
        item: Dict[str, Any],
    ) -> Tuple[bytes, str]:
        item_id = str(item.get("id") or "")
        if self._is_live_mode(config, credential):
            assert credential is not None
            base_url = str(config.get("apiBaseUrl") or "https://qyapi.weixin.qq.com").rstrip("/")
            token = self._get_live_token(config, credential)
            parts = item_id.split(":")
            if len(parts) < 4 or not parts[-1].strip():
                raise ValueError("invalid wecom item id")
            item_kind = parts[1].strip().lower()
            target_id = parts[-1].strip()
            if item_kind == "wedoc":
                resp = http_json_request(
                    "POST",
                    f"{base_url}/cgi-bin/wedoc/document/get?access_token={urllib.parse.quote(token, safe='')}",
                    body={"docid": target_id},
                    allowed_origin=base_url,
                )
                if resp.get("errcode", 0) != 0:
                    raise ValueError(f"wecom wedoc fetch failed: {resp.get('errmsg', 'unknown error')}")
                doc_payload = resp.get("document")
                if isinstance(doc_payload, (dict, list)):
                    encoded = json.dumps(doc_payload, ensure_ascii=False).encode("utf-8")
                else:
                    encoded = str(doc_payload or "").encode("utf-8")
                return encoded, "application/json; charset=utf-8"

            if item_kind != "wedrive":
                raise ValueError(f"unsupported wecom item kind: {item_kind}")
            resp = http_json_request(
                "POST",
                f"{base_url}/cgi-bin/wedrive/file_download?access_token={urllib.parse.quote(token, safe='')}",
                body={"fileid": target_id},
                allowed_origin=base_url,
            )
            if resp.get("errcode", 0) != 0:
                raise ValueError(f"wecom wedrive download failed: {resp.get('errmsg', 'unknown error')}")
            download_url = str(resp.get("download_url") or "").strip()
            if not download_url or not _is_allowed_wecom_download_url(download_url, base_url):
                raise ValueError("wecom wedrive download_url host is not permitted")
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
            )

        items, _ = _demo_wecom_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(WeComConnectorPlugin(), default_port=9102)
