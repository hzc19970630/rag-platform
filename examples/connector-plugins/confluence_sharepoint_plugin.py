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
from typing import Any, Dict, List, Optional, Tuple

from common import (
    ACLData,
    BaseConnectorPlugin,
    ManifestPage,
    PluginItem,
    decode_cursor,
    encode_cursor,
    http_bytes_request,
    http_json_request,
    is_loopback_host,
    paginate_items,
    parse_strict_int,
    safe_path_segment,
    serve_plugin,
    url_origin,
    validate_upstream_url,
)

_HTML_TAG_RE = re.compile(r"<[^>]+>")
_ISO_DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
_CQL_MAX_LENGTH = 512
_CQL_ORDER_BY_RE = re.compile(r"\border\s+by\b", re.IGNORECASE)
_CQL_UNQUOTED_ALLOWED_RE = re.compile(r"^[A-Za-z0-9_.\-\s(),=!~<>+]*$")
_SHAREPOINT_ALLOWED_DOWNLOAD_SUFFIXES = (
    ".sharepoint.com",
    ".sharepoint.cn",
    ".sharepoint.de",
    ".sharepoint.us",
    ".svc.ms",
    ".blob.core.windows.net",
)


def _escape_cql_string(value: str) -> str:
    return value.replace("\\", "\\\\").replace('"', '\\"')


def _validate_cql_filter(raw: Any) -> str:
    """Validate optional Confluence CQL predicate against breakout/injection attacks."""
    if raw is None:
        return ""
    if not isinstance(raw, str):
        raise ValueError("cqlFilter must be a string")
    cleaned = raw.strip()
    if not cleaned:
        return ""
    if len(cleaned) > _CQL_MAX_LENGTH:
        raise ValueError(f"cqlFilter exceeds {_CQL_MAX_LENGTH} character limit")
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in cleaned):
        raise ValueError("cqlFilter must not contain control characters")

    depth = 0
    in_quote: Optional[str] = None
    escaped = False
    unquoted_parts: List[str] = []
    for ch in cleaned:
        if in_quote is not None:
            if escaped:
                escaped = False
            elif ch == "\\":
                escaped = True
            elif ch == in_quote:
                in_quote = None
                unquoted_parts.append(" ")
            continue
        if ch in ('"', "'"):
            in_quote = ch
            continue
        if ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            if depth < 0:
                raise ValueError("invalid cqlFilter: unbalanced parentheses")
        unquoted_parts.append(ch)
    if in_quote is not None or escaped:
        raise ValueError("invalid cqlFilter: unterminated string literal")
    if depth != 0:
        raise ValueError("invalid cqlFilter: unbalanced parentheses")

    unquoted = "".join(unquoted_parts)
    if ";" in unquoted or "--" in unquoted or "/*" in unquoted or "*/" in unquoted:
        raise ValueError("invalid cqlFilter: disallowed delimiter or comment")
    if not _CQL_UNQUOTED_ALLOWED_RE.match(unquoted):
        raise ValueError("invalid cqlFilter: contains disallowed characters")
    if _CQL_ORDER_BY_RE.search(unquoted):
        raise ValueError("invalid cqlFilter: ORDER BY is not allowed")
    return cleaned


def _is_allowed_sharepoint_download_url(download_url: str, base_url: str) -> bool:
    parsed = validate_upstream_url(
        download_url,
        require_https=not is_loopback_host(urllib.parse.urlsplit(base_url).hostname or ""),
        resolve_dns=False,
    )
    if url_origin(download_url) == url_origin(base_url):
        return True
    host = (parsed.hostname or "").lower().rstrip(".")
    return parsed.scheme.lower() == "https" and (
        host == "graph.microsoft.com"
        or any(host.endswith(suffix) for suffix in _SHAREPOINT_ALLOWED_DOWNLOAD_SUFFIXES)
    )


def _extract_restriction_layer(obj: Any) -> Tuple[bool, List[str], List[str]]:
    """Extract (has_restrictions, groups, users) from a Confluence content/ancestor object."""
    if not isinstance(obj, dict):
        return False, [], []
    restrictions_root = obj.get("restrictions")
    if not isinstance(restrictions_root, dict):
        return False, [], []
    read_obj = restrictions_root.get("read")
    if not isinstance(read_obj, dict):
        return False, [], []
    inner = read_obj.get("restrictions")
    if not isinstance(inner, dict):
        return False, [], []

    groups_box = inner.get("group") if isinstance(inner.get("group"), dict) else {}
    users_box = inner.get("user") if isinstance(inner.get("user"), dict) else {}
    raw_groups = groups_box.get("results") if isinstance(groups_box.get("results"), list) else []
    raw_users = users_box.get("results") if isinstance(users_box.get("results"), list) else []
    declared_size = 0
    for box in (groups_box, users_box):
        size_val = box.get("size")
        if isinstance(size_val, int) and size_val > 0:
            declared_size += size_val

    has_raw = bool(raw_groups or raw_users or declared_size > 0)
    groups: List[str] = []
    users: List[str] = []
    for grp in raw_groups:
        if not isinstance(grp, dict):
            continue
        ident = str(grp.get("name") or grp.get("id") or "").strip()
        if ident:
            groups.append(f"confluence:group:{ident}")
    for usr in raw_users:
        if not isinstance(usr, dict):
            continue
        email = str(usr.get("email") or usr.get("username") or "").strip()
        if email:
            users.append(email)
            continue
        account_id = str(usr.get("accountId") or "").strip()
        if account_id:
            users.append(f"confluence:account:{account_id}")
            continue
        user_key = str(usr.get("userKey") or "").strip()
        if user_key:
            users.append(f"confluence:userkey:{user_key}")
    return has_raw, groups, users


def _extract_confluence_read_acl(entry: Dict[str, Any], space_key: str) -> ACLData:
    """Resolve effective Confluence read ACL (direct page + inherited ancestor
    restrictions). Restrictions strictly narrow access below space permissions,
    and unresolved non-empty restrictions fail closed rather than widening to
    confluence:space:<key>."""
    layers: List[Tuple[List[str], List[str]]] = []
    ancestors = entry.get("ancestors") if isinstance(entry.get("ancestors"), list) else []
    for candidate in [*ancestors, entry]:
        has_raw, groups, users = _extract_restriction_layer(candidate)
        if not has_raw:
            continue
        if not groups and not users:
            # Fail closed: page/ancestor has read restrictions whose principals
            # could not be resolved; never widen to space-level access.
            return ACLData(groups=["confluence:restricted:unresolved"])
        layers.append((groups, users))

    if not layers:
        return ACLData(groups=[f"confluence:space:{space_key}"])
    if len(layers) == 1:
        return ACLData(groups=layers[0][0], users=layers[0][1])

    # Intersect multiple restriction layers (ancestor + page) so effective access
    # never exceeds any restricting ancestor or the page itself.
    effective_groups = set(layers[0][0])
    effective_users = set(layers[0][1])
    for groups, users in layers[1:]:
        effective_groups &= set(groups)
        effective_users &= set(users)
    if not effective_groups and not effective_users:
        return ACLData(groups=["confluence:restricted:unresolved"])
    return ACLData(groups=sorted(effective_groups), users=sorted(effective_users))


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
                "useDemoData": {"type": "boolean", "default": False},
            },
        }

    def _provider(self, config: Dict[str, Any]) -> str:
        prov = str(config.get("provider") or "confluence").strip().lower()
        if prov not in ("confluence", "sharepoint"):
            raise ValueError(f"unsupported provider {prov!r}; expected 'confluence' or 'sharepoint'")
        return prov

    def _is_demo_mode(self, config: Dict[str, Any]) -> bool:
        return config.get("useDemoData") is True

    def _require_live_config(
        self, provider: str, config: Dict[str, Any], credential: Optional[Dict[str, Any]]
    ) -> Dict[str, Any]:
        has_cred = bool(
            credential
            and (str(credential.get("token") or "").strip() or str(credential.get("password") or "").strip())
        )
        if not has_cred:
            raise ValueError(f"{provider} live mode requires credential (or set useDemoData=true for fixtures)")
        if provider == "confluence":
            if not str(config.get("baseUrl") or "").strip():
                raise ValueError("confluence live mode requires config.baseUrl (or set useDemoData=true for fixtures)")
        else:
            raw_base = config.get("baseUrl")
            if raw_base is not None and not str(raw_base).strip():
                raise ValueError("sharepoint live mode requires a non-empty config.baseUrl")
            if not str(config.get("siteId") or "").strip():
                raise ValueError("sharepoint live mode requires config.siteId (or set useDemoData=true for fixtures)")
        assert credential is not None
        return credential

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
        validate_upstream_url(base_url)
        headers = self._auth_headers(credential)
        start = 0
        if cursor:
            state = decode_cursor(cursor)
            if "start" in state:
                start = parse_strict_int(state["start"], 0, name="cursor start", minimum=0, allow_none=False)

        clauses = ["type = page"]
        spaces = [str(s).strip() for s in (config.get("spaceKeys") or []) if str(s).strip()]
        if spaces:
            quoted = ", ".join(f'"{_escape_cql_string(s)}"' for s in spaces)
            clauses.append(f"space in ({quoted})")
        if since:
            since_date = since.strip()[:10]
            if not _ISO_DATE_RE.match(since_date):
                raise ValueError("since must begin with YYYY-MM-DD")
            clauses.append(f'lastModified >= "{since_date}"')
        if config.get("cqlFilter"):
            safe_filter = _validate_cql_filter(config["cqlFilter"])
            if safe_filter:
                clauses.append(f"({safe_filter})")
        cql = " AND ".join(clauses)

        qs = urllib.parse.urlencode(
            {
                "cql": cql,
                "start": start,
                "limit": max(1, min(page_size, 100)),
                "expand": (
                    "version,space,"
                    "restrictions.read.restrictions.group,restrictions.read.restrictions.user,"
                    "ancestors.restrictions.read.restrictions.group,ancestors.restrictions.read.restrictions.user"
                ),
            }
        )
        resp = http_json_request("GET", f"{base_url}/wiki/rest/api/content/search?{qs}", headers=headers, allowed_origin=base_url)
        results = resp.get("results") or []
        out_items: List[Dict[str, Any]] = []
        for entry in results:
            if not isinstance(entry, dict):
                continue
            cid = str(entry.get("id") or "").strip()
            space_obj = entry.get("space") if isinstance(entry.get("space"), dict) else {}
            space_key = str(space_obj.get("key") or "UNKNOWN")
            title = str(entry.get("title") or cid).strip()
            ver_obj = entry.get("version") if isinstance(entry.get("version"), dict) else {}
            ver = str(ver_obj.get("number") or "1")
            acl = _extract_confluence_read_acl(entry, space_key)
            out_items.append(
                {
                    "id": f"confluence:{space_key}:{cid}",
                    "url": f"{base_url}/wiki/rest/api/content/{urllib.parse.quote(cid, safe='')}?expand=body.storage",
                    "path": f"/{space_key}/{title}.md",
                    "version": f"v{ver}",
                    "acl": acl.to_dict(),
                }
            )
        next_link = (resp.get("_links") or {}).get("next")
        has_more = bool(next_link) and len(results) > 0
        next_cursor = encode_cursor({"start": start + len(results)}) if has_more else ""
        return ManifestPage(
            items=out_items,
            has_more=has_more,
            next_cursor=next_cursor,
            sync_mode="incremental" if since else "",
        )

    def _fetch_sharepoint_live_page(
        self,
        config: Dict[str, Any],
        credential: Dict[str, Any],
        *,
        cursor: str,
        page_size: int,
    ) -> ManifestPage:
        base_url = str(config.get("baseUrl") or "https://graph.microsoft.com").rstrip("/")
        validate_upstream_url(base_url)
        site_id = str(config.get("siteId") or "").strip()
        if not site_id:
            raise ValueError("sharepoint provider requires config.siteId")
        encoded_site = safe_path_segment(site_id, "siteId")
        headers = self._auth_headers(credential)
        drive_segment = (
            f"drives/{safe_path_segment(str(config['driveId']), 'driveId')}"
            if config.get("driveId")
            else "drive"
        )

        is_incremental = False
        if cursor:
            state = decode_cursor(cursor)
            req_url = str(state.get("nextLink") or "").strip()
            if state.get("syncMode") == "incremental" or bool(state.get("deltaToken")):
                is_incremental = True
            if req_url:
                # Enforce exact origin match with configured baseUrl to prevent
                # cursor-injected SSRF and Microsoft Graph Bearer token exfiltration.
                validate_upstream_url(req_url, allowed_origin=base_url)
            else:
                delta_tok = str(state.get("deltaToken") or "")
                req_url = f"{base_url}/v1.0/sites/{encoded_site}/{drive_segment}/root/delta?token={urllib.parse.quote(delta_tok, safe='')}"
        else:
            delta_tok = str(config.get("deltaToken") or "").strip()
            params = {"$top": max(1, min(page_size, 200))}
            if delta_tok:
                params["token"] = delta_tok
                is_incremental = True
            req_url = f"{base_url}/v1.0/sites/{encoded_site}/{drive_segment}/root/delta?{urllib.parse.urlencode(params)}"

        resp = http_json_request("GET", req_url, headers=headers, allowed_origin=base_url)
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
            next_state: Dict[str, Any] = {"nextLink": next_link}
            if is_incremental:
                next_state["syncMode"] = "incremental"
            return ManifestPage(
                items=out_items,
                deleted_external_ids=deleted_ids,
                has_more=True,
                next_cursor=encode_cursor(next_state),
                sync_mode="incremental" if is_incremental else "",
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
            sync_mode="incremental" if (is_incremental or bool(next_delta)) else "",
        )

    def test_connection(
        self,
        connector_id: str,
        config: Dict[str, Any],
        credential: Optional[Dict[str, Any]],
    ) -> Dict[str, Any]:
        provider = self._provider(config)
        if not self._is_demo_mode(config):
            cred = self._require_live_config(provider, config, credential)
            page = self.fetch_manifest_page(
                connector_id, config, cred, cursor="", page_size=5, since="", max_items=5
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
        clamped_page_size = max(1, min(page_size, max_items))
        if not self._is_demo_mode(config):
            cred = self._require_live_config(provider, config, credential)
            if provider == "sharepoint":
                return self._fetch_sharepoint_live_page(config, cred, cursor=cursor, page_size=clamped_page_size)
            return self._fetch_confluence_live_page(
                config, cred, cursor=cursor, page_size=clamped_page_size, since=since
            )

        if provider == "sharepoint":
            items, deleted, delta_token = _demo_sharepoint_items()
            site_filter = str(config.get("siteId") or "").strip()
            if site_filter:
                items = [it for it in items if f":{site_filter}:" in it.id]
            cursor_state = decode_cursor(cursor) if cursor else {}
            is_delta = bool(cursor_state.get("deltaToken")) or bool(str(config.get("deltaToken") or "").strip()) or bool((since or "").strip())
            extra_fields: Dict[str, Any] = {"provider": "sharepoint"}
            if is_delta:
                extra_fields["syncMode"] = "incremental"
            page = paginate_items(
                items,
                deleted,
                cursor=cursor,
                page_size=clamped_page_size,
                since=since,
                extra_cursor_fields=extra_fields,
                sync_mode="incremental" if (is_delta or cursor_state.get("syncMode") == "incremental") else "",
            )
            # Emit Microsoft Graph-style deltaToken on the final page for next incremental sync.
            if not page.has_more and not page.next_cursor:
                page.next_cursor = encode_cursor({"deltaToken": delta_token, "provider": "sharepoint"})
                page.sync_mode = "incremental"
            return page

        items, deleted = _demo_confluence_items()
        space_filter = {str(s).strip().upper() for s in (config.get("spaceKeys") or []) if str(s).strip()}
        if space_filter:
            items = [it for it in items if it.id.split(":")[1].upper() in space_filter]
        return paginate_items(
            items,
            deleted,
            cursor=cursor,
            page_size=clamped_page_size,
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
        if not self._is_demo_mode(config):
            cred = self._require_live_config(provider, config, credential)
            headers = self._auth_headers(cred)
            if provider == "confluence":
                base_url = str(config["baseUrl"]).rstrip("/")
                validate_upstream_url(base_url)
                cid = item_id.rsplit(":", 1)[-1]
                encoded_cid = safe_path_segment(cid, "confluence content id")
                resp = http_json_request(
                    "GET",
                    f"{base_url}/wiki/rest/api/content/{encoded_cid}?expand=body.storage",
                    headers=headers,
                    allowed_origin=base_url,
                )
                title = str(resp.get("title") or cid)
                body_html = str(((resp.get("body") or {}).get("storage") or {}).get("value") or "")
                md = f"# {title}\n\n{_strip_html(body_html)}\n"
                return md.encode("utf-8"), "text/markdown; charset=utf-8"
            base_url = str(config.get("baseUrl") or "https://graph.microsoft.com").rstrip("/")
            validate_upstream_url(base_url)
            download_url = str(item.get("url") or "").strip()

            def _validate_sp_download_hop(target_url: str) -> None:
                if not _is_allowed_sharepoint_download_url(target_url, base_url):
                    raise ValueError("sharepoint item download url host is not permitted")

            _validate_sp_download_hop(download_url)
            # Only send Graph OAuth credentials to the configured baseUrl origin;
            # pre-authenticated SharePoint CDN download URLs must not receive it.
            dl_headers = headers if url_origin(download_url) == url_origin(base_url) else {}
            max_file_bytes = 100 * 1024 * 1024
            return http_bytes_request(
                "GET",
                download_url,
                headers=dl_headers,
                timeout=30.0,
                max_bytes=max_file_bytes,
                require_https=not is_loopback_host(urllib.parse.urlsplit(base_url).hostname or ""),
                redirect_validator=_validate_sp_download_hop,
            )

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
