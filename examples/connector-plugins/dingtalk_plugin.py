#!/usr/bin/env python3
"""DingTalk (钉钉) Knowledge Workspaces & Docs reference connector-plugin/v2 server.

Supports:
  - Wiki workspaces & node listing (`/v2.0/wiki/workspaces`, `/v2.0/wiki/nodes`)
  - Document export (`/v1.0/doc/workspaces/{workspaceId}/docs/{nodeId}`)
  - Organization/department/role ACL mapping (`dingtalk:dept:<id>`, `dingtalk:role:<id>`)
  - Cursor pagination, `since` incremental sync, and deleted node tombstones
"""

from __future__ import annotations

import urllib.parse
from typing import Any, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    TokenCache,
    http_json_request,
    paginate_items,
    safe_path_segment,
    serve_plugin,
)


def _demo_dingtalk_items() -> Tuple[List[PluginItem], List[str]]:
    items = [
        PluginItem(
            id="dingtalk:ws_supply:node_201",
            path="/供应链知识库/供应商准入评审制度.md",
            version="ver-20260305",
            updated_at="2026-03-05T07:30:00Z",
            content=(
                "# 供应商准入评审制度\n\n"
                "所有一级供应商须通过 ISO27001 与财务资信复核，每年复审一次。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["dingtalk:dept:dept_procurement"],
                groups=["dingtalk:role:supplier_auditor"],
                users=["dingtalk:user:u_proc_01"],
            ),
        ),
        PluginItem(
            id="dingtalk:ws_rd:node_202",
            path="/研发知识库/发布变更回滚SOP.md",
            version="ver-20260318",
            updated_at="2026-03-18T12:00:00Z",
            content=(
                "# 发布变更回滚 SOP\n\n"
                "灰度发布观察期 30 分钟，错误率超过 0.5% 自动触发回滚。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["dingtalk:dept:dept_sre", "dingtalk:dept:dept_backend"],
                groups=["dingtalk:role:release_manager"],
            ),
        ),
        PluginItem(
            id="dingtalk:ws_hr:node_203",
            path="/人力行政/干部任免与绩效校准指南.md",
            version="ver-20260401",
            updated_at="2026-04-01T09:45:00Z",
            content=(
                "# 干部任免与绩效校准指南\n\n"
                "仅限 HRBP 与管理委员会成员查阅，禁止外发。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["dingtalk:dept:dept_hrbp"],
                groups=["dingtalk:role:mgmt_committee"],
                principals=[{"type": "group", "id": "dingtalk:role:mgmt_committee", "role": "viewer"}],
            ),
        ),
    ]
    deleted_ids = ["dingtalk:ws_rd:node_188_archived"]
    return items, deleted_ids


class DingTalkConnectorPlugin(BaseConnectorPlugin):
    plugin_type = "dingtalk_wiki_docs"
    display_name = "DingTalk Knowledge Workspaces & Docs (钉钉知识库与文档)"
    description = "Sync DingTalk knowledge workspaces, documents, and org/role ACLs."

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
                    "default": "https://api.dingtalk.com",
                    "description": "DingTalk Open API base URL.",
                },
                "appKey": {"type": "string", "description": "DingTalk AppKey."},
                "operatorId": {"type": "string", "description": "Authorized DingTalk unionId for workspace queries."},
                "workspaceIds": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Knowledge workspace IDs to synchronize.",
                },
                "useDemoData": {"type": "boolean", "default": True},
            },
        }

    def _is_live_mode(self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> bool:
        if config.get("useDemoData") is True:
            return False
        return bool(credential and credential.get("token") and config.get("appKey") and config.get("operatorId"))

    def _get_live_token(self, config: Dict[str, Any], credential: Dict[str, Any]) -> str:
        base_url = str(config.get("apiBaseUrl") or "https://api.dingtalk.com").rstrip("/")
        app_key = str(config["appKey"]).strip()
        app_secret = str(credential["token"]).strip()
        cache_key = TokenCache.make_key("dingtalk", base_url, app_key, app_secret)

        def _fetch() -> Tuple[str, float]:
            resp = http_json_request(
                "POST",
                f"{base_url}/v1.0/oauth2/accessToken",
                body={"appKey": app_key, "appSecret": app_secret},
                allowed_origin=base_url,
            )
            token = str(resp.get("accessToken") or "").strip()
            if not token:
                raise ValueError("dingtalk oauth2 accessToken missing in response")
            raw_ttl = resp.get("expireIn")
            if raw_ttl is None:
                raw_ttl = resp.get("expires_in", resp.get("expire", 7200))
            try:
                ttl = float(raw_ttl)
            except (TypeError, ValueError):
                ttl = 7200.0
            return token, ttl

        return self._token_cache.get_or_fetch(cache_key, _fetch)

    def _map_dingtalk_members(self, members: List[Dict[str, Any]]) -> ACLData:
        acl = ACLData()
        for m in members:
            member_type = str(m.get("memberType") or "").upper()
            member_id = str(m.get("memberId") or "").strip()
            if not member_id:
                continue
            if member_type == "DEPT":
                acl.departments.append(f"dingtalk:dept:{member_id}")
            elif member_type in ("ROLE", "GROUP"):
                acl.groups.append(f"dingtalk:role:{member_id}")
            else:
                acl.users.append(f"dingtalk:user:{member_id}")
        return acl

    def _list_live_items(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[List[PluginItem], List[str]]:
        base_url = str(config.get("apiBaseUrl") or "https://api.dingtalk.com").rstrip("/")
        token = self._get_live_token(config, credential)
        operator_id = str(config["operatorId"])
        headers = {"x-acs-dingtalk-access-token": token}
        ws_ids = [str(w) for w in (config.get("workspaceIds") or []) if str(w).strip()]
        items: List[PluginItem] = []

        for ws_id in ws_ids:
            encoded_ws = safe_path_segment(ws_id, "workspaceId")
            members_resp = http_json_request(
                "GET",
                f"{base_url}/v2.0/wiki/workspaces/{encoded_ws}/members?operatorId={urllib.parse.quote(operator_id, safe='')}",
                headers=headers,
                allowed_origin=base_url,
            )
            ws_acl = self._map_dingtalk_members(members_resp.get("members") or [])

            next_token = ""
            seen_tokens = set()
            while True:
                params = {"parentNodeId": ws_id, "operatorId": operator_id, "maxResults": 50}
                if next_token:
                    params["nextToken"] = next_token
                resp = http_json_request(
                    "GET",
                    f"{base_url}/v2.0/wiki/nodes?{urllib.parse.urlencode(params)}",
                    headers=headers,
                    allowed_origin=base_url,
                )
                for node in resp.get("nodes") or []:
                    node_id = str(node.get("nodeId") or "").strip()
                    name = str(node.get("name") or node_id).strip()
                    if not node_id or str(node.get("type") or "").upper() == "FOLDER":
                        continue
                    items.append(
                        PluginItem(
                            id=f"dingtalk:{ws_id}:{node_id}",
                            path=f"/{ws_id}/{name}.md",
                            version=str(node.get("modifiedTime") or "1"),
                            updated_at=str(node.get("modifiedTime") or ""),
                            content=b"",
                            acl=ws_acl,
                        )
                    )
                next_token = str(resp.get("nextToken") or "").strip()
                if not next_token or next_token in seen_tokens:
                    break
                seen_tokens.add(next_token)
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
            return {"ok": True, "message": f"DingTalk Wiki API reachable ({len(items)} nodes)", "sampleCount": len(items)}
        items, _ = _demo_dingtalk_items()
        return {"ok": True, "message": f"DingTalk Wiki plugin ready in demo mode ({len(items)} items)", "sampleCount": len(items)}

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
            items, deleted = _demo_dingtalk_items()
            ws_filter = {str(w) for w in (config.get("workspaceIds") or []) if str(w).strip()}
            if ws_filter:
                items = [it for it in items if any(f":{w}:" in it.id for w in ws_filter)]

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
            base_url = str(config.get("apiBaseUrl") or "https://api.dingtalk.com").rstrip("/")
            token = self._get_live_token(config, credential)
            parts = item_id.split(":")
            if len(parts) < 3:
                raise KeyError(item_id)
            ws_id, node_id = parts[1], parts[2]
            encoded_ws = safe_path_segment(ws_id, "workspaceId")
            encoded_node = safe_path_segment(node_id, "nodeId")
            resp = http_json_request(
                "GET",
                f"{base_url}/v1.0/doc/workspaces/{encoded_ws}/docs/{encoded_node}?operatorId={urllib.parse.quote(str(config['operatorId']), safe='')}",
                headers={"x-acs-dingtalk-access-token": token},
                allowed_origin=base_url,
            )
            return str(resp.get("content") or "").encode("utf-8"), "text/markdown; charset=utf-8"

        items, _ = _demo_dingtalk_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(DingTalkConnectorPlugin(), default_port=9103)
