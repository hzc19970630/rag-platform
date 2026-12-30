#!/usr/bin/env python3
"""WeCom (企业微信) WeDrive & Docs reference connector-plugin/v2 server.

Supports:
  - WeDrive spaces & file listing (`/cgi-bin/wedrive/space_info`, `/cgi-bin/wedrive/file_list`)
  - WeDrive file download & Wedoc export (`/cgi-bin/wedrive/file_download`, `/cgi-bin/wedoc/document/get`)
  - Department & member ACL mapping (`auth_info` -> `wecom:dept:<id>`, `wecom:user:<userid>`)
  - Cursor pagination, `since` incremental filtering, and deleted file tombstones
"""

from __future__ import annotations

import urllib.parse
from typing import Any, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    http_json_request,
    paginate_items,
    serve_plugin,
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
        qs = urllib.parse.urlencode({"corpid": corp_id, "corpsecret": secret})
        resp = http_json_request("GET", f"{base_url}/cgi-bin/gettoken?{qs}")
        if resp.get("errcode", 0) != 0 or not resp.get("access_token"):
            raise ValueError(f"wecom gettoken failed: {resp.get('errmsg', 'unknown error')}")
        return str(resp["access_token"])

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
                    if not file_id or int(f.get("file_type") or 0) == 1:  # skip folders
                        continue
                    items.append(
                        PluginItem(
                            id=f"wecom:wedrive:{space_id}:{file_id}",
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
            file_id = item_id.rsplit(":", 1)[-1]
            resp = http_json_request(
                "POST",
                f"{base_url}/cgi-bin/wedoc/document/get?access_token={urllib.parse.quote(token, safe='')}",
                body={"docid": file_id},
                allowed_origin=base_url,
            )
            return str(resp.get("document") or "").encode("utf-8"), "application/json; charset=utf-8"

        items, _ = _demo_wecom_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(WeComConnectorPlugin(), default_port=9102)
