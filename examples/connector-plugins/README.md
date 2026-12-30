# Enterprise Connector Plugins (`connector-plugin/v2`)

Zero-external-dependency Python 3 reference HTTP connector plugins implementing the `connector-plugin/v2` wire protocol consumed by `internal/datasource/plugin_http.go` and `internal/datasource/plugin_loader.go`.

## Included Reference Plugins

| Plugin File | Type | Enterprise System | Default Port | Key Features |
| --- | --- | --- | --- | --- |
| `feishu_plugin.py` | `feishu_wiki_drive` | 飞书知识库 & 云文档 (Feishu / Lark) | `9101` | Wiki spaces/nodes, Drive files, department/chat/user ACL mapping |
| `wecom_plugin.py` | `wecom_wedrive` | 企业微信微盘 & 文档 (WeCom) | `9102` | WeDrive spaces/files, Wedoc export, department/user/tag ACL mapping |
| `dingtalk_plugin.py` | `dingtalk_wiki_docs` | 钉钉知识库 & 文档 (DingTalk) | `9103` | Knowledge workspaces/nodes, org/department/role ACL mapping |
| `confluence_sharepoint_plugin.py` | `confluence_sharepoint` | Confluence & SharePoint | `9104` | Confluence CQL incremental search, SharePoint Graph `deltaToken` sync, space/site ACL mapping |

## `connector-plugin/v2` Wire Contract

Every plugin exposes five HTTP endpoints via the shared framework in `common.py`:

- `GET /healthz` — Liveness probe (`{"status":"ok","schemaVersion":"connector-plugin/v2","pluginType":"..."}`).
- `GET /v2/schema` — JSON Schema describing tenant-configurable `pluginConfig` fields.
- `POST /v2/test` — Read-only connectivity probe returning `{"ok":true,"message":"...","sampleCount":N}`.
- `POST /v2/manifest` — Cursor-paginated incremental manifest accepting `{connectorId, config, credential, maxItems, cursor, pageSize, since}` and returning:
  ```json
  {
    "items": [
      {
        "id": "feishu:wiki:spc_fin:node_001",
        "url": "/v2/fetch/...",
        "path": "/财务知识库/2026预算编制规范.md",
        "version": "rev-20260301-1",
        "sha256": "<64-hex-sha256>",
        "acl": {
          "departments": ["feishu:dept:od_finance"],
          "groups": ["feishu:chat:oc_budget_review"],
          "users": ["cfo@corp.example"]
        }
      }
    ],
    "deletedExternalIds": ["feishu:wiki:spc_fin:node_legacy_2024"],
    "defaultAcl": { "departments": ["feishu:dept:od_default"] },
    "hasMore": false,
    "nextCursor": ""
  }
  ```
- `POST /v2/fetch` — Returns raw document bytes with `Content-Type`; the RAG platform verifies SHA-256 against the manifest entry.

### HMAC-SHA256 Request Signing

When `signingSecretEnv` is configured in the plugin manifest (env var name must start with `CONNECTOR_PLUGIN_SECRET_`), the Go worker attaches:

- `X-Rag-Plugin-Timestamp`: Unix epoch seconds (ASCII integer)
- `X-Rag-Plugin-Signature`: `sha256=<lowercase-hex-hmac>`

Computed over the canonical string:

```text
<timestamp>\n<METHOD>\n<path>\n<lowercase-hex-sha256(body)>
```

Plugins verify the signature in constant time (`hmac.compare_digest`) and reject timestamps outside a ±300-second replay window.

### Security & Truncation Guarantees

- **Mandatory TLS**: Set `"requireTls": true` in manifests to reject any non-`https://` endpoint at load time, call time, and redirect time.
- **Truncation Safety**: If `maxPages` (default 200, max 500) or `maxItemsPerRun` is reached while `hasMore == true`, the platform sets `manifest.Truncated = true` and skips tombstone reconciliation so previously synced documents are never accidentally deleted.
- **Circuit Breaker**: Each loaded external plugin is isolated behind a dedicated `resilience.Guard` circuit breaker so plugin outages never stall worker threads.

## Quick Start

1. Start a reference plugin locally (runs in demo fixture mode by default; configure live `apiBaseUrl` + credentials in `pluginConfig` for production):

```bash
export CONNECTOR_PLUGIN_AUTH_HEADER="X-Plugin-Auth"
export CONNECTOR_PLUGIN_AUTH_SECRET="replace-me-auth-token"
export CONNECTOR_PLUGIN_SIGNING_SECRET="replace-me-hmac-secret"
python3 examples/connector-plugins/feishu_plugin.py --host 127.0.0.1 --port 9101
```

2. Point `CONNECTOR_PLUGIN_DIR` to `examples/connector-plugins/manifests` (adjusting `endpoint` / `requireTls` for local dev vs TLS-terminated sidecars) and export the corresponding `CONNECTOR_PLUGIN_SECRET_*` env vars on both API and worker processes.

3. Run the Python reference plugin test suite:

```bash
python -m unittest discover -s examples/connector-plugins -p "test_*.py" -v
```
