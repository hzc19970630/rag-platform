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
    http_json_request,
    is_updated_since,
    paginate_items,
    parse_strict_int,
    safe_path_segment,
    serve_plugin,
    validate_upstream_url,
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
                "useDemoData": {"type": "boolean", "default": False},
            },
        }

    def _is_demo_mode(self, config: Dict[str, Any]) -> bool:
        return config.get("useDemoData") is True

    def _parse_workspace_ids(self, config: Dict[str, Any], *, required: bool) -> List[str]:
        raw = config.get("workspaceIds")
        if raw is None:
            ws_ids: List[str] = []
        elif not isinstance(raw, list):
            raise ValueError("dingtalk config.workspaceIds must be a list of workspace IDs")
        else:
            ws_ids = [str(w).strip() for w in raw if str(w).strip()]
        if required and not ws_ids:
            raise ValueError("dingtalk live mode requires non-empty config.workspaceIds")
        return ws_ids

    def _require_live_config(
        self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]
    ) -> Tuple[str, Dict[str, Any]]:
        if not str(config.get("appKey") or "").strip():
            raise ValueError("dingtalk live mode requires config.appKey (or set useDemoData=true for fixtures)")
        if not str(config.get("operatorId") or "").strip():
            raise ValueError("dingtalk live mode requires config.operatorId (or set useDemoData=true for fixtures)")
        if not credential or not str(credential.get("token") or "").strip():
            raise ValueError("dingtalk live mode requires credential.token (or set useDemoData=true for fixtures)")
        raw_base = config.get("apiBaseUrl")
        if raw_base is not None and not str(raw_base).strip():
            raise ValueError("dingtalk live mode requires a non-empty config.apiBaseUrl")
        base_url = str(raw_base or "https://api.dingtalk.com").strip().rstrip("/")
        validate_upstream_url(base_url, resolve_dns=False)
        return base_url, credential

    def _get_live_token_with_key(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[str, str]:
        base_url = str(config.get("apiBaseUrl") or "https://api.dingtalk.com").strip().rstrip("/")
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

        return self._token_cache.get_or_fetch(cache_key, _fetch), cache_key

    def _get_live_token(self, config: Dict[str, Any], credential: Dict[str, Any]) -> str:
        token, _ = self._get_live_token_with_key(config, credential)
        return token

    def _call_with_token(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        fn: Callable[[str], Dict[str, Any]],
    ) -> Dict[str, Any]:
        for attempt in range(2):
            token, cache_key = self._get_live_token_with_key(config, credential)
            try:
                return fn(token)
            except UpstreamHTTPError as exc:
                if exc.status == 401 and attempt == 0:
                    self._token_cache.invalidate_if_matches(cache_key, token)
                    continue
                raise
        raise UpstreamHTTPError(401, "dingtalk authentication failed")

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
        operator_id = str(config["operatorId"]).strip()
        ws_ids = self._parse_workspace_ids(config, required=True)
        ws_idx = 0
        next_token = ""
        if cursor:
            state = decode_cursor(cursor)
            if "wsIdx" in state:
                ws_idx = parse_strict_int(
                    state["wsIdx"], 0, name="cursor wsIdx", minimum=0, allow_none=False
                )
            if "nextToken" in state:
                if not isinstance(state["nextToken"], str):
                    raise ValueError("invalid cursor nextToken")
                next_token = state["nextToken"].strip()

        effective_limit = max(
            1,
            min(
                parse_strict_int(page_size, 50, name="pageSize", minimum=1),
                parse_strict_int(max_items, 500, name="maxItems", minimum=1),
                50,
            ),
        )
        since_norm = (since or "").strip()
        if since_norm:
            is_updated_since(None, since_norm)

        if ws_idx >= len(ws_ids):
            return ManifestPage(
                items=[],
                has_more=False,
                next_cursor="",
                sync_mode="incremental" if since_norm else "",
            )

        ws_id = ws_ids[ws_idx]
        encoded_ws = safe_path_segment(ws_id, "workspaceId")
        members_resp = self._call_with_token(
            config,
            cred,
            lambda tok: http_json_request(
                "GET",
                f"{base_url}/v2.0/wiki/workspaces/{encoded_ws}/members?operatorId={urllib.parse.quote(operator_id, safe='')}",
                headers={"x-acs-dingtalk-access-token": tok},
                allowed_origin=base_url,
            ),
        )
        ws_acl = self._map_dingtalk_members(members_resp.get("members") or [])

        params: Dict[str, Any] = {
            "parentNodeId": ws_id,
            "operatorId": operator_id,
            "maxResults": effective_limit,
        }
        if next_token:
            params["nextToken"] = next_token
        resp = self._call_with_token(
            config,
            cred,
            lambda tok: http_json_request(
                "GET",
                f"{base_url}/v2.0/wiki/nodes?{urllib.parse.urlencode(params)}",
                headers={"x-acs-dingtalk-access-token": tok},
                allowed_origin=base_url,
            ),
        )
        items: List[PluginItem] = []
        for node in resp.get("nodes") or []:
            node_id = str(node.get("nodeId") or "").strip()
            name = str(node.get("name") or node_id).strip()
            if not node_id or str(node.get("type") or "").upper() == "FOLDER":
                continue
            updated_at = str(node.get("modifiedTime") or "")
            if since_norm and not is_updated_since(updated_at, since_norm):
                continue
            items.append(
                PluginItem(
                    id=f"dingtalk:{ws_id}:{node_id}",
                    path=f"/{ws_id}/{name}.md",
                    version=str(node.get("modifiedTime") or "1"),
                    updated_at=updated_at,
                    content=b"",
                    acl=ws_acl,
                )
            )

        resp_next_token = str(resp.get("nextToken") or "").strip()
        ws_has_more = bool(resp_next_token) and resp_next_token != next_token
        if ws_has_more:
            has_more = True
            next_cursor = encode_cursor({"wsIdx": ws_idx, "nextToken": resp_next_token})
        elif ws_idx + 1 < len(ws_ids):
            has_more = True
            next_cursor = encode_cursor({"wsIdx": ws_idx + 1, "nextToken": ""})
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
            base_url, cred = self._require_live_config(config, credential)
            self._get_live_token(config, cred)
            ws_ids = self._parse_workspace_ids(config, required=False)
            if ws_ids:
                page = self._fetch_live_page(config, cred, cursor="", page_size=5, since="", max_items=5)
                sample_count = len(page.items)
            else:
                operator_id = str(config["operatorId"]).strip()
                probe = self._call_with_token(
                    config,
                    cred,
                    lambda tok: http_json_request(
                        "GET",
                        f"{base_url}/v2.0/wiki/workspaces?operatorId={urllib.parse.quote(operator_id, safe='')}&maxResults=5",
                        headers={"x-acs-dingtalk-access-token": tok},
                        allowed_origin=base_url,
                    ),
                )
                sample_count = len(probe.get("workspaces") or [])
            return {
                "ok": True,
                "message": f"DingTalk Wiki API reachable ({sample_count} sample nodes)",
                "sampleCount": sample_count,
            }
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

        items, deleted = _demo_dingtalk_items()
        ws_filter = set(self._parse_workspace_ids(config, required=False))
        if ws_filter:
            items = [it for it in items if any(f":{w}:" in it.id for w in ws_filter)]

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
            if len(parts) < 3:
                raise KeyError(item_id)
            ws_id, node_id = parts[1], parts[2]
            encoded_ws = safe_path_segment(ws_id, "workspaceId")
            encoded_node = safe_path_segment(node_id, "nodeId")
            resp = self._call_with_token(
                config,
                cred,
                lambda tok: http_json_request(
                    "GET",
                    f"{base_url}/v1.0/doc/workspaces/{encoded_ws}/docs/{encoded_node}?operatorId={urllib.parse.quote(str(config['operatorId']).strip(), safe='')}",
                    headers={"x-acs-dingtalk-access-token": tok},
                    allowed_origin=base_url,
                ),
            )
            return str(resp.get("content") or "").encode("utf-8"), "text/markdown; charset=utf-8"

        items, _ = _demo_dingtalk_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(DingTalkConnectorPlugin(), default_port=9103)
