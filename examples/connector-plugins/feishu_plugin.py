#!/usr/bin/env python3
"""Feishu / Lark Wiki & Drive reference connector-plugin/v2 server.

Supports:
  - Wiki spaces & hierarchical nodes (`/open-apis/wiki/v2/spaces/{space_id}/nodes`)
  - Cloud Drive folders & files (`/open-apis/drive/v1/files`)
  - Collaborator & department ACL mapping (`/open-apis/drive/v1/permissions/{token}/members`)
  - Incremental `since` filtering + cursor pagination + deleted node tombstones

Runs out-of-the-box with realistic enterprise fixture data when `useDemoData` is
true (or no live `appSecret`/bearer token is supplied), and switches cleanly to
live Feishu Open Platform REST APIs when configured with `appId` + credentials.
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

_FEISHU_TOKEN_EXPIRED_CODES = frozenset({99991663, 99991664, 99991668})
_FEISHU_RATE_LIMIT_CODES = frozenset({99991400, 99991429})
_FEISHU_FORBIDDEN_CODES = frozenset({99991672, 1061004, 131006})
_FEISHU_NOT_FOUND_CODES = frozenset({131005, 1061007, 1770002})


def _check_feishu_response(resp: Dict[str, Any], op: str) -> None:
    code = resp.get("code", 0)
    if code == 0:
        return
    if code in _FEISHU_TOKEN_EXPIRED_CODES:
        raise UpstreamHTTPError(401, f"feishu {op} unauthorized")
    if code in _FEISHU_RATE_LIMIT_CODES:
        raise UpstreamHTTPError(429, f"feishu {op} rate limited")
    if code in _FEISHU_FORBIDDEN_CODES:
        raise UpstreamHTTPError(403, f"feishu {op} forbidden")
    if code in _FEISHU_NOT_FOUND_CODES:
        raise UpstreamHTTPError(404, f"feishu {op} not found")
    raise UpstreamHTTPError(502, f"feishu {op} failed (code {code})")


def _demo_feishu_items() -> Tuple[List[PluginItem], List[str]]:
    items = [
        PluginItem(
            id="feishu:wiki:spc_fin:node_001",
            path="/财务知识库/2026预算编制规范.md",
            version="rev-20260301-1",
            updated_at="2026-03-01T09:00:00Z",
            content=(
                "# 2026 年度预算编制规范\n\n"
                "各部门需于每年 Q4 提交次年资本支出与研发预算。\n"
                "预算审批链路：部门负责人 -> 财务BP -> CFO。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["feishu:dept:od_finance", "feishu:dept:od_exec"],
                groups=["feishu:chat:oc_budget_review"],
                users=["cfo@corp.example"],
                principals=[{"type": "department", "id": "feishu:dept:od_finance", "role": "viewer"}],
            ),
        ),
        PluginItem(
            id="feishu:wiki:spc_eng:node_002",
            path="/研发架构库/多租户RAG隔离设计.md",
            version="rev-20260312-2",
            updated_at="2026-03-12T14:30:00Z",
            content=(
                "# 多租户 RAG 隔离设计\n\n"
                "1. PostgreSQL RLS 强制 tenant_id 过滤。\n"
                "2. 向量检索与 BM25 检索在过滤层注入文档级 ACL。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["feishu:dept:od_platform_eng"],
                groups=["feishu:chat:oc_rag_arch"],
            ),
        ),
        PluginItem(
            id="feishu:drive:fld_hr:doc_003",
            path="/云文档/员工手册2026.md",
            version="rev-20260320-1",
            updated_at="2026-03-20T08:15:00Z",
            content=(
                "# 员工手册 (2026 修订版)\n\n"
                "包含考勤制度、年假规则、差旅报销标准与信息安全红线。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["feishu:dept:od_all_staff"],
            ),
        ),
        PluginItem(
            id="feishu:drive:fld_sec:doc_004",
            path="/安全合规/等保三级渗透测试报告摘要.md",
            version="rev-20260402-3",
            updated_at="2026-04-02T16:45:00Z",
            content=(
                "# 等保三级渗透测试报告摘要\n\n"
                "高危漏洞已全部清零，API 网关均已开启 mTLS 与请求签名校验。\n"
            ).encode("utf-8"),
            acl=ACLData(
                departments=["feishu:dept:od_infosec"],
                users=["ciso@corp.example", "sec-lead@corp.example"],
            ),
        ),
    ]
    deleted_ids = ["feishu:wiki:spc_fin:node_legacy_2024"]
    return items, deleted_ids


class FeishuConnectorPlugin(BaseConnectorPlugin):
    plugin_type = "feishu_wiki_drive"
    display_name = "Feishu Wiki & Drive (飞书知识库与云文档)"
    description = "Sync Feishu/Lark Wiki spaces, Cloud Drive documents, and collaborator/department ACLs."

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
                    "default": "https://open.feishu.cn",
                    "description": "Feishu/Lark Open Platform base URL (or private deployment endpoint).",
                },
                "appId": {"type": "string", "description": "Feishu self-built app ID (cli_xxx)."},
                "spaceIds": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Wiki space IDs to synchronize.",
                },
                "includeSubNodes": {"type": "boolean", "default": True},
                "useDemoData": {
                    "type": "boolean",
                    "default": False,
                    "description": "Use built-in reference fixtures (development/demo only).",
                },
            },
        }

    def _is_demo_mode(self, config: Dict[str, Any]) -> bool:
        return config.get("useDemoData") is True

    def _parse_space_ids(self, config: Dict[str, Any], *, required: bool) -> List[str]:
        raw = config.get("spaceIds")
        if raw is None:
            spaces: List[str] = []
        elif not isinstance(raw, list):
            raise ValueError("feishu config.spaceIds must be a list of space IDs")
        else:
            spaces = [str(s).strip() for s in raw if str(s).strip()]
        if required and not spaces:
            raise ValueError("feishu live mode requires non-empty config.spaceIds")
        return spaces

    def _require_live_config(
        self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]
    ) -> Tuple[str, Dict[str, Any]]:
        if not credential or not str(credential.get("token") or "").strip():
            raise ValueError("feishu live mode requires credential.token (or set useDemoData=true for fixtures)")
        raw_base = config.get("apiBaseUrl")
        if raw_base is not None and not str(raw_base).strip():
            raise ValueError("feishu live mode requires a non-empty config.apiBaseUrl")
        base_url = str(raw_base or "https://open.feishu.cn").strip().rstrip("/")
        validate_upstream_url(base_url, resolve_dns=False)
        return base_url, credential

    def _get_live_token_with_key(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[str, Optional[str]]:
        # Bearer credential may carry either a pre-minted tenant_access_token or
        # an app_secret when appId is configured in pluginConfig.
        token = str(credential.get("token") or "").strip()
        app_id = str(config.get("appId") or "").strip()
        if app_id and not token.startswith("t-"):
            base_url = str(config.get("apiBaseUrl") or "https://open.feishu.cn").strip().rstrip("/")
            cache_key = TokenCache.make_key("feishu", base_url, app_id, token)

            def _fetch() -> Tuple[str, float]:
                resp = http_json_request(
                    "POST",
                    f"{base_url}/open-apis/auth/v3/tenant_access_token/internal",
                    body={"app_id": app_id, "app_secret": token},
                    allowed_origin=base_url,
                )
                _check_feishu_response(resp, "auth")
                if not resp.get("tenant_access_token"):
                    raise UpstreamHTTPError(401, "feishu auth failed: missing tenant_access_token")
                raw_ttl = resp.get("expire") if resp.get("expire") is not None else resp.get("expires_in", 7200)
                try:
                    ttl = float(raw_ttl)
                except (TypeError, ValueError):
                    ttl = 7200.0
                return str(resp["tenant_access_token"]), ttl

            return self._token_cache.get_or_fetch(cache_key, _fetch), cache_key
        return token, None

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
                if exc.status == 401 and attempt == 0 and cache_key:
                    self._token_cache.invalidate_if_matches(cache_key, token)
                    continue
                raise
            code = resp.get("code", 0)
            if code in _FEISHU_TOKEN_EXPIRED_CODES:
                if attempt == 0 and cache_key:
                    self._token_cache.invalidate_if_matches(cache_key, token)
                    continue
                raise UpstreamHTTPError(401, f"feishu {op} unauthorized")
            _check_feishu_response(resp, op)
            return resp
        raise UpstreamHTTPError(401, "feishu authentication failed")

    def _map_feishu_members_to_acl(self, members: List[Dict[str, Any]]) -> ACLData:
        acl = ACLData()
        for m in members:
            member_type = str(m.get("member_type") or "").lower()
            member_id = str(m.get("member_id") or "").strip()
            if not member_id:
                continue
            if member_type in ("opendepartmentid", "open_department_id", "department"):
                acl.departments.append(f"feishu:dept:{member_id}")
            elif member_type in ("openchat", "open_chat_id", "chat"):
                acl.groups.append(f"feishu:chat:{member_id}")
            else:
                acl.users.append(member_id)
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
        page_token = ""
        if cursor:
            state = decode_cursor(cursor)
            if "spaceIdx" in state:
                space_idx = parse_strict_int(
                    state["spaceIdx"], 0, name="cursor spaceIdx", minimum=0, allow_none=False
                )
            if "pageToken" in state:
                if not isinstance(state["pageToken"], str):
                    raise ValueError("invalid cursor pageToken")
                page_token = state["pageToken"].strip()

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
            # Validate `since` format fail-closed before calling upstream.
            is_updated_since(None, since_norm)

        if space_idx >= len(space_ids):
            return ManifestPage(
                items=[],
                has_more=False,
                next_cursor="",
                sync_mode="incremental" if since_norm else "",
            )

        space_id = space_ids[space_idx]
        encoded_space = safe_path_segment(space_id, "spaceId")
        qs = urllib.parse.urlencode(
            {"page_size": effective_limit, **({"page_token": page_token} if page_token else {})}
        )
        resp = self._call_with_token(
            config,
            cred,
            lambda tok: http_json_request(
                "GET",
                f"{base_url}/open-apis/wiki/v2/spaces/{encoded_space}/nodes?{qs}",
                headers={"Authorization": f"Bearer {tok}"},
                allowed_origin=base_url,
            ),
            op="wiki nodes",
        )
        data = resp.get("data") or {}
        items: List[PluginItem] = []
        for node in data.get("items") or []:
            obj_token = str(node.get("obj_token") or node.get("node_token") or "").strip()
            obj_type = str(node.get("obj_type") or "docx").strip()
            title = str(node.get("title") or obj_token).strip()
            if not obj_token:
                continue
            updated_at = str(node.get("obj_edit_time") or "")
            if since_norm and not is_updated_since(updated_at, since_norm):
                continue
            encoded_obj = safe_path_segment(obj_token, "obj_token")
            perm_resp = self._call_with_token(
                config,
                cred,
                lambda tok, eo=encoded_obj, ot=obj_type: http_json_request(
                    "GET",
                    f"{base_url}/open-apis/drive/v1/permissions/{eo}/members?type={urllib.parse.quote(ot, safe='')}",
                    headers={"Authorization": f"Bearer {tok}"},
                    allowed_origin=base_url,
                ),
                op="permissions",
            )
            acl = self._map_feishu_members_to_acl((perm_resp.get("data") or {}).get("items") or [])
            items.append(
                PluginItem(
                    id=f"feishu:wiki:{space_id}:{obj_token}",
                    path=f"/{space_id}/{title}.md",
                    version=str(node.get("obj_edit_time") or node.get("node_create_time") or "1"),
                    updated_at=updated_at,
                    content=b"",
                    url=f"{base_url}/open-apis/docx/v1/documents/{encoded_obj}/raw_content",
                    acl=acl,
                )
            )

        next_token = str(data.get("page_token") or "").strip()
        space_has_more = bool(data.get("has_more")) and bool(next_token) and next_token != page_token
        if space_has_more:
            has_more = True
            next_cursor = encode_cursor({"spaceIdx": space_idx, "pageToken": next_token})
        elif space_idx + 1 < len(space_ids):
            has_more = True
            next_cursor = encode_cursor({"spaceIdx": space_idx + 1, "pageToken": ""})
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
            space_ids = self._parse_space_ids(config, required=False)
            if space_ids:
                page = self._fetch_live_page(config, cred, cursor="", page_size=5, since="", max_items=5)
                sample_count = len(page.items)
            else:
                probe = self._call_with_token(
                    config,
                    cred,
                    lambda tok: http_json_request(
                        "GET",
                        f"{base_url}/open-apis/wiki/v2/spaces?page_size=5",
                        headers={"Authorization": f"Bearer {tok}"},
                        allowed_origin=base_url,
                    ),
                    op="wiki spaces probe",
                )
                sample_count = len((probe.get("data") or {}).get("items") or [])
            return {
                "ok": True,
                "message": f"Feishu Open Platform reachable ({sample_count} sample wiki/drive nodes)",
                "sampleCount": sample_count,
            }
        items, _ = _demo_feishu_items()
        return {
            "ok": True,
            "message": f"Feishu Wiki & Drive plugin ready in demo mode ({len(items)} items)",
            "sampleCount": len(items),
        }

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

        items, deleted = _demo_feishu_items()
        space_filter = set(self._parse_space_ids(config, required=False))
        if space_filter:
            items = [it for it in items if any(f":{sp}:" in it.id for sp in space_filter)]

        default_acl = ACLData(departments=["feishu:dept:od_default"])
        return paginate_items(
            items,
            deleted,
            cursor=cursor,
            page_size=min(page_size, max_items),
            since=since,
            default_acl=default_acl,
        )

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
            obj_token = item_id.rsplit(":", 1)[-1]
            encoded_obj = safe_path_segment(obj_token, "feishu document token")
            resp = self._call_with_token(
                config,
                cred,
                lambda tok: http_json_request(
                    "GET",
                    f"{base_url}/open-apis/docx/v1/documents/{encoded_obj}/raw_content",
                    headers={"Authorization": f"Bearer {tok}"},
                    allowed_origin=base_url,
                ),
                op="document content",
            )
            text = str((resp.get("data") or {}).get("content") or "")
            return text.encode("utf-8"), "text/markdown; charset=utf-8"

        items, _ = _demo_feishu_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(FeishuConnectorPlugin(), default_port=9101)
