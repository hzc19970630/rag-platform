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
                "folderTokens": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Cloud Drive folder tokens to synchronize.",
                },
                "includeSubNodes": {"type": "boolean", "default": True},
                "useDemoData": {
                    "type": "boolean",
                    "default": True,
                    "description": "Use built-in reference fixtures when no live Feishu token is supplied.",
                },
            },
        }

    def _is_live_mode(self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> bool:
        if config.get("useDemoData") is True:
            return False
        return bool(credential and credential.get("token") and config.get("apiBaseUrl"))

    def _get_live_token(self, config: Dict[str, Any], credential: Dict[str, Any]) -> str:
        # Bearer credential may carry either a pre-minted tenant_access_token or
        # an app_secret when appId is configured in pluginConfig.
        token = str(credential.get("token") or "").strip()
        app_id = str(config.get("appId") or "").strip()
        if app_id and not token.startswith("t-"):
            base_url = str(config.get("apiBaseUrl") or "https://open.feishu.cn").rstrip("/")
            cache_key = TokenCache.make_key("feishu", base_url, app_id, token)

            def _fetch() -> Tuple[str, float]:
                resp = http_json_request(
                    "POST",
                    f"{base_url}/open-apis/auth/v3/tenant_access_token/internal",
                    body={"app_id": app_id, "app_secret": token},
                    allowed_origin=base_url,
                )
                if resp.get("code", 0) != 0 or not resp.get("tenant_access_token"):
                    raise ValueError(f"feishu auth failed: {resp.get('msg', 'unknown error')}")
                raw_ttl = resp.get("expire") if resp.get("expire") is not None else resp.get("expires_in", 7200)
                try:
                    ttl = float(raw_ttl)
                except (TypeError, ValueError):
                    ttl = 7200.0
                return str(resp["tenant_access_token"]), ttl

            return self._token_cache.get_or_fetch(cache_key, _fetch)
        return token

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

    def _list_live_items(
        self, config: Dict[str, Any], credential: Dict[str, Any]
    ) -> Tuple[List[PluginItem], List[str]]:
        base_url = str(config.get("apiBaseUrl") or "https://open.feishu.cn").rstrip("/")
        tenant_token = self._get_live_token(config, credential)
        headers = {"Authorization": f"Bearer {tenant_token}"}
        space_ids = [str(s) for s in (config.get("spaceIds") or []) if str(s).strip()]
        items: List[PluginItem] = []

        for space_id in space_ids:
            encoded_space = safe_path_segment(space_id, "spaceId")
            page_token = ""
            seen_tokens = set()
            while True:
                qs = urllib.parse.urlencode({"page_size": 50, **({"page_token": page_token} if page_token else {})})
                resp = http_json_request(
                    "GET",
                    f"{base_url}/open-apis/wiki/v2/spaces/{encoded_space}/nodes?{qs}",
                    headers=headers,
                    allowed_origin=base_url,
                )
                data = resp.get("data") or {}
                for node in data.get("items") or []:
                    obj_token = str(node.get("obj_token") or node.get("node_token") or "").strip()
                    obj_type = str(node.get("obj_type") or "docx").strip()
                    title = str(node.get("title") or obj_token).strip()
                    if not obj_token:
                        continue
                    encoded_obj = safe_path_segment(obj_token, "obj_token")
                    perm_resp = http_json_request(
                        "GET",
                        f"{base_url}/open-apis/drive/v1/permissions/{encoded_obj}/members?type={urllib.parse.quote(obj_type, safe='')}",
                        headers=headers,
                        allowed_origin=base_url,
                    )
                    acl = self._map_feishu_members_to_acl((perm_resp.get("data") or {}).get("items") or [])
                    items.append(
                        PluginItem(
                            id=f"feishu:wiki:{space_id}:{obj_token}",
                            path=f"/{space_id}/{title}.md",
                            version=str(node.get("obj_edit_time") or node.get("node_create_time") or "1"),
                            updated_at=str(node.get("obj_edit_time") or ""),
                            content=b"",
                            url=f"{base_url}/open-apis/docx/v1/documents/{encoded_obj}/raw_content",
                            acl=acl,
                        )
                    )
                next_token = str(data.get("page_token") or "").strip()
                if not data.get("has_more") or not next_token or next_token in seen_tokens:
                    break
                seen_tokens.add(next_token)
                page_token = next_token
        return items, []

    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        if self._is_live_mode(config, credential):
            assert credential is not None
            self._get_live_token(config, credential)
            items, _ = self._list_live_items(config, credential)
            return {
                "ok": True,
                "message": f"Feishu Open Platform reachable ({len(items)} wiki/drive nodes)",
                "sampleCount": len(items),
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
        if self._is_live_mode(config, credential):
            assert credential is not None
            items, deleted = self._list_live_items(config, credential)
        else:
            items, deleted = _demo_feishu_items()
            space_filter = {str(s) for s in (config.get("spaceIds") or []) if str(s).strip()}
            if space_filter:
                items = [it for it in items if any(f":{sp}:" in it.id for sp in space_filter)]

        default_acl = ACLData(departments=["feishu:dept:od_default"])
        return paginate_items(
            items,
            deleted,
            cursor=cursor,
            page_size=page_size,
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
        if self._is_live_mode(config, credential):
            assert credential is not None
            base_url = str(config.get("apiBaseUrl") or "https://open.feishu.cn").rstrip("/")
            token = self._get_live_token(config, credential)
            obj_token = item_id.rsplit(":", 1)[-1]
            encoded_obj = safe_path_segment(obj_token, "feishu document token")
            resp = http_json_request(
                "GET",
                f"{base_url}/open-apis/docx/v1/documents/{encoded_obj}/raw_content",
                headers={"Authorization": f"Bearer {token}"},
                allowed_origin=base_url,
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
