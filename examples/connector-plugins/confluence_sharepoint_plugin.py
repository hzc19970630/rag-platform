#!/usr/bin/env python3
"""Confluence & SharePoint reference connector-plugin/v2 server.

Supports two enterprise backends selectable via `pluginConfig.provider`:
  1. `confluence`:
     - CQL incremental search (`/wiki/rest/api/content/search?cql=...`)
     - Page restriction & space permission ACL mapping (`confluence:space:<key>`,
       `confluence:group:<name>`, user emails)
  2. `sharepoint`:
     - Microsoft Graph `delta` / `deltaToken` incremental sync
       (`/v1.0/sites/{siteId}/drive/root/delta?token=<deltaToken>`)
     - Deleted facet extraction -> `deletedExternalIds`
     - Drive item & site permission ACL mapping (`sp:site:<siteId>`, `sp:group:<id>`, emails)
"""

from __future__ import annotations

import base64
import html
import re
import urllib.parse
import urllib.request
from typing import Any, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    decode_cursor,
    encode_cursor,
    http_json_request,
    paginate_items,
    serve_plugin,
)

_HTML_TAG_RE = re.compile(r"<[^>]+>")


def _strip_html(raw: str) -> str:
    text = _HTML_TAG_RE.sub(" ", raw or "")
    return " ".join(html.unescape(text).split())


def _demo_confluence_items() -> Tuple[List[PluginItem], List[str]]:
    items = [
        PluginItem(
            id="confluence:ARCH:1048576",
            path="/ARCH/Zero-Trust-Network-Design.md",
            version="v14",
            updated_at="2026-03-04T10:20:00Z",
            content=(
                "# Zero-Trust Network Design\n\n"
                "All east-west microservice RPCs enforce SPIFFE identity and mTLS.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["confluence:space:ARCH", "confluence:group:platform-architects"],
                users=["architect@corp.example"],
            ),
        ),
        PluginItem(
            id="confluence:SEC:1048599",
            path="/SEC/Incident-Response-Playbook.md",
            version="v9",
            updated_at="2026-03-22T15:00:00Z",
            content=(
                "# Security Incident Response Playbook\n\n"
                "Containment SLA: 30 minutes for SEV-1 credential compromise.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["confluence:space:SEC", "confluence:group:soc-analysts"],
                departments=["dept:security"],
            ),
        ),
        PluginItem(
            id="confluence:PROD:1048612",
            path="/PROD/Q2-Enterprise-Roadmap.md",
            version="v5",
            updated_at="2026-04-03T09:10:00Z",
            content=(
                "# Q2 Enterprise Roadmap\n\n"
                "Key deliverables: Connector Plugin v2, MinerU/Docling Layout Router, Hybrid ACL.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["confluence:space:PROD", "confluence:group:product-leadership"],
            ),
        ),
    ]
    deleted_ids = ["confluence:ARCH:1000012"]
    return items, deleted_ids


def _demo_sharepoint_items() -> Tuple[List[PluginItem], List[str], str]:
    items = [
        PluginItem(
            id="sharepoint:site_fin:item_501",
            path="/Shared Documents/Audit/FY2026-Controls-Matrix.md",
            version="etag-501-v3",
            updated_at="2026-03-10T11:00:00Z",
            content=(
                "# FY2026 Internal Controls Matrix\n\n"
                "SOX ITGC control objectives for change management and access recertification.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["sp:site:site_fin", "sp:group:internal-audit"],
                users=["auditor@corp.example"],
            ),
        ),
        PluginItem(
            id="sharepoint:site_fin:item_502",
            path="/Shared Documents/Treasury/Liquidity-Policy.md",
            version="etag-502-v2",
            updated_at="2026-03-25T17:40:00Z",
            content=(
                "# Corporate Liquidity Policy\n\n"
                "Minimum 90-day operating cash reserve maintained in Tier-1 instruments.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["sp:site:site_fin", "sp:group:treasury-team"],
                departments=["dept:finance"],
            ),
        ),
        PluginItem(
            id="sharepoint:site_legal:item_503",
            path="/Shared Documents/Contracts/MSA-Template-2026.md",
            version="etag-503-v6",
            updated_at="2026-04-04T08:05:00Z",
            content=(
                "# Enterprise Master Services Agreement (2026)\n\n"
                "Standard data processing addendum and confidentiality obligations.\n"
            ).encode("utf-8"),
            acl=ACLData(
                groups=["sp:site:site_legal", "sp:group:legal-counsel"],
                principals=[{"type": "group", "id": "sp:group:legal-counsel", "role": "viewer"}],
            ),
        ),
    ]
    deleted_ids = ["sharepoint:site_fin:item_404_deleted"]
    delta_token = "sp-delta-20260404-001"
    return items, deleted_ids, delta_token


class ConfluenceSharePointPlugin(BaseConnectorPlugin):
    plugin_type = "confluence_sharepoint"
    display_name = "Confluence & SharePoint"
    description = "Sync Confluence spaces (CQL) or SharePoint libraries (Microsoft Graph deltaToken) with native ACL mapping."

    def config_schema(self) -> Dict[str, Any]:
        return {
            "$schema": "https://json-schema.org/draft/2020-12/schema",
            "title": self.display_name,
            "type": "object",
            "required": ["provider"],
            "properties": {
                "provider": {
                    "type": "string",
                    "enum": ["confluence", "sharepoint"],
                    "default": "confluence",
                    "description": "Target backend system.",
                },
                "baseUrl": {
                    "type": "string",
                    "description": "Confluence base URL (e.g. https://wiki.corp.local) or Microsoft Graph URL (https://graph.microsoft.com).",
                },
                "spaceKeys": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Confluence space keys (e.g. ['ARCH', 'SEC']).",
                },
                "cqlFilter": {
                    "type": "string",
                    "description": "Optional extra CQL predicate for Confluence incremental search.",
                },
                "siteId": {"type": "string", "description": "SharePoint site ID for Microsoft Graph."},
                "driveId": {"type": "string", "description": "Optional SharePoint drive ID."},
                "deltaToken": {"type": "string", "description": "Optional starting Microsoft Graph deltaToken."},
                "useDemoData": {"type": "boolean", "default": True},
            },
        }

    def _provider(self, config: Dict[str, Any]) -> str:
        prov = str(config.get("provider") or "confluence").strip().lower()
        if prov not in ("confluence", "sharepoint"):
            raise ValueError(f"unsupported provider {prov!r}; expected 'confluence' or 'sharepoint'")
        return prov

    def _is_live_mode(self, config: Dict[str, Any], credential: Optional[Dict[str, Any]]) -> bool:
        if config.get("useDemoData") is True:
            return False
        return bool(credential and (credential.get("token") or credential.get("password")) and config.get("baseUrl"))

    def _auth_headers(self, credential: Dict[str, Any]) -> Dict[str, str]:
        ctype = str(credential.get("type") or "").lower()
        if ctype == "basic":
            raw = f"{credential.get('username', '')}:{credential.get('password', '')}".encode("utf-8")
            return {"Authorization": "Basic " + base64.b64encode(raw).decode("ascii")}
        return {"Authorization": f"Bearer {credential.get('token', '')}"}

    def _fetch_confluence_live_page(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        *,
        cursor: str,
        page_size: int,
        since: str,
    ) -> ManifestPage:
        base_url = str(config["baseUrl"]).rstrip("/")
        headers = self._auth_headers(credential)
        start = 0
        if cursor:
            start = int(decode_cursor(cursor).get("start", 0))

        clauses = ["type = page"]
        spaces = [str(s).strip() for s in (config.get("spaceKeys") or []) if str(s).strip()]
        if spaces:
            quoted = ", ".join(f'"{s}"' for s in spaces)
            clauses.append(f"space in ({quoted})")
        if since:
            clauses.append(f'lastModified >= "{since[:10]}"')
        if config.get("cqlFilter"):
            clauses.append(f"({config['cqlFilter']})")
        cql = " AND ".join(clauses)

        qs = urllib.parse.urlencode(
            {
                "cql": cql,
                "start": start,
                "limit": max(1, min(page_size, 100)),
                "expand": "version,space,restrictions.read.restrictions.group,restrictions.read.restrictions.user",
            }
        )
        resp = http_json_request("GET", f"{base_url}/wiki/rest/api/content/search?{qs}", headers=headers)
        results = resp.get("results") or []
        out_items: List[Dict[str, Any]] = []
        for entry in results:
            cid = str(entry.get("id") or "").strip()
            space_key = str((entry.get("space") or {}).get("key") or "UNKNOWN")
            title = str(entry.get("title") or cid).strip()
            ver = str((entry.get("version") or {}).get("number") or "1")
            acl = ACLData(groups=[f"confluence:space:{space_key}"])
            restrictions = ((entry.get("restrictions") or {}).get("read") or {}).get("restrictions") or {}
            for grp in (restrictions.get("group") or {}).get("results") or []:
                if grp.get("name"):
                    acl.groups.append(f"confluence:group:{grp['name']}")
            for usr in (restrictions.get("user") or {}).get("results") or []:
                email = usr.get("email") or usr.get("username")
                if email:
                    acl.users.append(str(email))
            out_items.append(
                {
                    "id": f"confluence:{space_key}:{cid}",
                    "url": f"{base_url}/wiki/rest/api/content/{urllib.parse.quote(cid)}?expand=body.storage",
                    "path": f"/{space_key}/{title}.md",
                    "version": f"v{ver}",
                    "acl": acl.to_dict(),
                }
            )
        next_link = (resp.get("_links") or {}).get("next")
        has_more = bool(next_link) and len(results) > 0
        next_cursor = encode_cursor({"start": start + len(results)}) if has_more else ""
        return ManifestPage(items=out_items, has_more=has_more, next_cursor=next_cursor)

    def _fetch_sharepoint_live_page(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        *,
        cursor: str,
        page_size: int,
    ) -> ManifestPage:
        base_url = str(config.get("baseUrl") or "https://graph.microsoft.com").rstrip("/")
        site_id = str(config.get("siteId") or "").strip()
        if not site_id:
            raise ValueError("sharepoint provider requires config.siteId")
        headers = self._auth_headers(credential)
        drive_segment = (
            f"drives/{urllib.parse.quote(str(config['driveId']))}"
            if config.get("driveId")
            else "drive"
        )

        if cursor:
            state = decode_cursor(cursor)
            req_url = str(state.get("nextLink") or "")
            if not req_url:
                delta_tok = str(state.get("deltaToken") or "")
                req_url = f"{base_url}/v1.0/sites/{urllib.parse.quote(site_id)}/{drive_segment}/root/delta?token={urllib.parse.quote(delta_tok)}"
        else:
            delta_tok = str(config.get("deltaToken") or "").strip()
            params = {"$top": max(1, min(page_size, 200))}
            if delta_tok:
                params["token"] = delta_tok
            req_url = f"{base_url}/v1.0/sites/{urllib.parse.quote(site_id)}/{drive_segment}/root/delta?{urllib.parse.urlencode(params)}"

        resp = http_json_request("GET", req_url, headers=headers)
        out_items: List[Dict[str, Any]] = []
        deleted_ids: List[str] = []
        for entry in resp.get("value") or []:
            item_id = str(entry.get("id") or "").strip()
            if not item_id:
                continue
            ext_id = f"sharepoint:{site_id}:{item_id}"
            if entry.get("deleted") is not None:
                deleted_ids.append(ext_id)
                continue
            if entry.get("folder") is not None:
                continue
            name = str(entry.get("name") or item_id)
            parent_path = str((entry.get("parentReference") or {}).get("path") or "")
            if ":" in parent_path:
                parent_path = parent_path.split(":", 1)[1]
            acl = ACLData(groups=[f"sp:site:{site_id}"])
            out_items.append(
                {
                    "id": ext_id,
                    "url": str(entry.get("@microsoft.graph.downloadUrl") or ""),
                    "path": f"{parent_path.rstrip('/')}/{name}",
                    "version": str(entry.get("eTag") or entry.get("cTag") or "1"),
                    "acl": acl.to_dict(),
                }
            )
        next_link = str(resp.get("@odata.nextLink") or "").strip()
        delta_link = str(resp.get("@odata.deltaLink") or "").strip()
        if next_link:
            return ManifestPage(
                items=out_items,
                deleted_external_ids=deleted_ids,
                has_more=True,
                next_cursor=encode_cursor({"nextLink": next_link}),
            )
        next_delta = ""
        if delta_link:
            qs = urllib.parse.parse_qs(urllib.parse.urlsplit(delta_link).query)
            next_delta = (qs.get("token") or [""])[0]
        return ManifestPage(
            items=out_items,
            deleted_external_ids=deleted_ids,
            has_more=False,
            next_cursor=encode_cursor({"deltaToken": next_delta}) if next_delta else "",
        )

    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        provider = self._provider(config)
        if self._is_live_mode(config, credential):
            assert credential is not None
            page = self.fetch_manifest_page(
                connector_id, config, credential, cursor="", page_size=5, since="", max_items=5
            )
            return {
                "ok": True,
                "message": f"{provider} live endpoint reachable ({len(page.items)} sample items)",
                "sampleCount": len(page.items),
            }
        if provider == "sharepoint":
            items, _, _ = _demo_sharepoint_items()
        else:
            items, _ = _demo_confluence_items()
        return {
            "ok": True,
            "message": f"{provider} plugin ready in demo mode ({len(items)} items)",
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
        provider = self._provider(config)
        if self._is_live_mode(config, credential):
            assert credential is not None
            if provider == "sharepoint":
                return self._fetch_sharepoint_live_page(config, credential, cursor=cursor, page_size=page_size)
            return self._fetch_confluence_live_page(config, credential, cursor=cursor, page_size=page_size, since=since)

        if provider == "sharepoint":
            items, deleted, delta_token = _demo_sharepoint_items()
            site_filter = str(config.get("siteId") or "").strip()
            if site_filter:
                items = [it for it in items if f":{site_filter}:" in it.id]
            page = paginate_items(
                items,
                deleted,
                cursor=cursor,
                page_size=page_size,
                since=since,
                extra_cursor_fields={"provider": "sharepoint"},
            )
            # Emit Microsoft Graph-style deltaToken on the final page for next incremental sync.
            if not page.has_more and not page.next_cursor:
                page.next_cursor = encode_cursor({"deltaToken": delta_token, "provider": "sharepoint"})
            return page

        items, deleted = _demo_confluence_items()
        space_filter = {str(s).strip().upper() for s in (config.get("spaceKeys") or []) if str(s).strip()}
        if space_filter:
            items = [it for it in items if it.id.split(":")[1].upper() in space_filter]
        return paginate_items(
            items,
            deleted,
            cursor=cursor,
            page_size=page_size,
            since=since,
            extra_cursor_fields={"provider": "confluence"},
        )

    def fetch_file(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
        item: Dict[str, Any],
    ) -> Tuple[bytes, str]:
        provider = self._provider(config)
        item_id = str(item.get("id") or "")
        if self._is_live_mode(config, credential):
            assert credential is not None
            headers = self._auth_headers(credential)
            if provider == "confluence":
                base_url = str(config["baseUrl"]).rstrip("/")
                cid = item_id.rsplit(":", 1)[-1]
                resp = http_json_request(
                    "GET",
                    f"{base_url}/wiki/rest/api/content/{urllib.parse.quote(cid)}?expand=body.storage",
                    headers=headers,
                )
                title = str(resp.get("title") or cid)
                body_html = str(((resp.get("body") or {}).get("storage") or {}).get("value") or "")
                md = f"# {title}\n\n{_strip_html(body_html)}\n"
                return md.encode("utf-8"), "text/markdown; charset=utf-8"
            download_url = str(item.get("url") or "").strip()
            parsed_dl = urllib.parse.urlsplit(download_url)
            if parsed_dl.scheme not in ("http", "https") or not parsed_dl.netloc:
                raise ValueError("sharepoint item download url must use http or https")
            max_file_bytes = 100 * 1024 * 1024
            req = urllib.request.Request(download_url, headers=headers, method="GET")
            with urllib.request.urlopen(req, timeout=30) as resp:
                data = resp.read(max_file_bytes + 1)
                if len(data) > max_file_bytes:
                    raise ValueError("sharepoint item exceeds 100 MiB download limit")
                return data, resp.headers.get("Content-Type", "application/octet-stream")

        if provider == "sharepoint":
            items, _, _ = _demo_sharepoint_items()
        else:
            items, _ = _demo_confluence_items()
        for candidate in items:
            if candidate.id == item_id:
                return candidate.content, candidate.content_type
        raise KeyError(item_id)


if __name__ == "__main__":
    serve_plugin(ConfluenceSharePointPlugin(), default_port=9104)
