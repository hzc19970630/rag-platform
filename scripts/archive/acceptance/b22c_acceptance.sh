#!/usr/bin/env bash
# B22-C Remote MCP (Streamable HTTP + Legacy SSE), Cross-KB Federated Search,
# and Controlled Write Tools live acceptance against an isolated PostgreSQL +
# Redis + MinIO + Docreader + API + Worker stack under TENANT_RLS_MODE=enforce.
# Leaves any existing local Compose stack untouched.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

project="rag-acc-b22c-$$"
api_port="${B22C_API_PORT:-18086}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir="$(mktemp -d)"
override_file="$tmp_dir/b22c-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b22c-app-pass"
rls_maint_pass="b22c-maint-pass"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B22-C acceptance failed: %s\n' "$*" >&2; exit 1; }

cat >"$override_file" <<YAML
services:
  postgres:
    ports: !reset []
  redis:
    ports: !reset []
  minio:
    ports: !reset []
  api:
    env_file: !override
      - path: ${repo_root}/.env.example
        required: true
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      MCP_REMOTE_ENABLED: "true"
      MCP_REMOTE_STATELESS: "false"
      MCP_REMOTE_MAX_SESSIONS: "64"
      MCP_REMOTE_MAX_SESSIONS_PER_TENANT: "8"
      MCP_WRITE_TOOLS_ENABLED: "true"
      MCP_WRITE_MAX_UPLOAD_KB: "512"
      RATE_LIMIT_BACKEND: memory
      RATE_LIMIT_PER_MINUTE: "600"
      TABLEHOUSE_URL: ""
  worker:
    env_file: !override
      - path: ${repo_root}/.env.example
        required: true
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
    environment:
      APP_ENV: development
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      RECONCILE_INTERVAL_SECONDS: "2"
      TABLEHOUSE_URL: ""
  migrate:
    env_file: !override
      - path: ${repo_root}/.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
    env_file: !override
      - path: ${repo_root}/.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
YAML

compose=(docker compose -p "$project" --env-file .env.example -f deploy/docker-compose/docker-compose.yml -f "$override_file")

cleanup() {
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  docker image rm -f "${project}-api" "${project}-worker" "${project}-migrate" "${project}-seed" "${project}-docreader" >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

psql_exec() {
  "${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "$1"
}

step "start isolated postgres, redis, minio, docreader and run migrations"
"${compose[@]}" up -d postgres redis minio docreader
for _ in $(seq 1 30); do
  if "${compose[@]}" exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

"${compose[@]}" run --rm --no-deps --build migrate
"${compose[@]}" run --rm --no-deps --build seed

step "configure enforce RLS roles and seed multi-tenant B22-C fixtures"
"${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO tenants (id, name) VALUES ('b22c-tenant-b', 'Tenant B') ON CONFLICT (id) DO NOTHING;
INSERT INTO users (id, email, display_name) VALUES
  ('b22c-viewer', 'viewer@b22c.test', 'B22C Viewer'),
  ('b22c-owner-b', 'owner-b@b22c.test', 'Tenant B Owner')
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role) VALUES
  ('dev-tenant', 'b22c-viewer', 'viewer'),
  ('b22c-tenant-b', 'b22c-owner-b', 'owner')
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

step "start isolated API and Worker with TENANT_RLS_MODE=enforce"
"${compose[@]}" up -d --build --no-deps api worker
for _ in $(seq 1 40); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
if ! curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null; then
  "${compose[@]}" logs --tail=80 api worker >&2 || true
  fail "isolated API failed to start"
fi

step "verify /me exposes live MCP feature flags and run end-to-end B22-C protocol + security + ingestion suite"
python3 - "$base" <<'PY'
import json
import sys
import threading
import time
import urllib.error
import urllib.request

base = sys.argv[1]


def http_req(method, url, headers=None, body=None, timeout=30):
    data = None
    hdrs = dict(headers or {})
    if body is not None:
        if isinstance(body, (dict, list)):
            data = json.dumps(body).encode("utf-8")
            hdrs.setdefault("Content-Type", "application/json")
        elif isinstance(body, str):
            data = body.encode("utf-8")
        else:
            data = body
    req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, dict(resp.headers.items()), resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as err:
        return err.code, dict(err.headers.items()), err.read().decode("utf-8", errors="replace")


def parse_mcp_payload(raw):
    raw = raw.strip()
    if raw.startswith("{"):
        return json.loads(raw)
    # Streamable HTTP may return text/event-stream with data: lines.
    last = None
    for line in raw.splitlines():
        if line.startswith("data:"):
            payload = line[len("data:"):].strip()
            if payload:
                last = json.loads(payload)
    if last is None:
        raise AssertionError(f"could not parse MCP payload: {raw[:400]}")
    return last


def mcp_rpc(token, method, params=None, session_id=None, req_id=1):
    headers = {
        "Authorization": f"Bearer {token}",
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
    }
    if session_id:
        headers["Mcp-Session-Id"] = session_id
    body = {"jsonrpc": "2.0", "id": req_id, "method": method}
    if params is not None:
        body["params"] = params
    status, resp_headers, text = http_req("POST", f"{base}/mcp", headers=headers, body=body)
    lower_headers = {k.lower(): v for k, v in resp_headers.items()}
    return status, lower_headers, text


dev_a = {"X-Dev-User-ID": "dev-user", "X-Dev-Tenant-ID": "dev-tenant"}
dev_b = {"X-Dev-User-ID": "b22c-owner-b", "X-Dev-Tenant-ID": "b22c-tenant-b"}

# 1. /me exposes MCP feature flags
st, _, txt = http_req("GET", f"{base}/me", headers=dev_a)
assert st == 200, f"/me status={st} {txt}"
me = json.loads(txt)
assert me.get("mcp", {}).get("remoteEnabled") is True, f"unexpected /me mcp: {me}"
assert me.get("mcp", {}).get("writeToolsEnabled") is True, f"unexpected /me mcp: {me}"
print("  [ok] /me exposes live MCP remote/write flags")

# 2. Create two KBs in dev-tenant and one KB in b22c-tenant-b
def create_kb(headers, name):
    st, _, txt = http_req("POST", f"{base}/knowledge-bases", headers=headers, body={"name": name, "description": name})
    assert st == 201, f"create kb {name}: {st} {txt}"
    return json.loads(txt)["id"]

kb_a = create_kb(dev_a, "B22C Policy KB")
kb_b = create_kb(dev_a, "B22C Finance KB")
kb_other = create_kb(dev_b, "B22C Other Tenant KB")

# 3. Create API keys
def create_key(headers, payload):
    st, _, txt = http_req("POST", f"{base}/api-keys", headers=headers, body=payload)
    assert st == 201, f"create key {payload['name']}: {st} {txt}"
    d = json.loads(txt)
    return d["apiKey"]["id"], d["token"]

# Negative: write tool in allowlist without mcp:write must fail fast at key creation (400)
st, _, txt = http_req("POST", f"{base}/api-keys", headers=dev_a, body={
    "name": "bad-write-key",
    "capabilities": ["knowledge_base:read", "knowledge_base:write"],
    "knowledgeBaseIds": [kb_a],
    "allowedMcpTools": ["upload_document"],
})
assert st == 400, f"expected 400 creating write allowlist without mcp:write, got {st} {txt}"

read_id, read_tok = create_key(dev_a, {
    "name": "b22c-read-key",
    "capabilities": ["knowledge_base:read", "knowledge_base:write", "chat"],
    "knowledgeBaseIds": [kb_a, kb_b],
})
write_id, write_tok = create_key(dev_a, {
    "name": "b22c-write-key",
    "capabilities": ["knowledge_base:read", "knowledge_base:write", "knowledge_base:manage_members", "chat", "mcp:write"],
    "knowledgeBaseIds": [kb_a, kb_b],
})
single_only_id, single_only_tok = create_key(dev_a, {
    "name": "b22c-single-search",
    "capabilities": ["knowledge_base:read"],
    "knowledgeBaseIds": [kb_a, kb_b],
    "allowedMcpTools": ["search"],
})
_, other_tok = create_key(dev_b, {
    "name": "b22c-other-key",
    "capabilities": ["knowledge_base:read", "chat"],
    "knowledgeBaseIds": [kb_other],
})
print("  [ok] API keys issued & fail-fast write capability check passed")

# 4. Auth negatives on remote MCP (no Bearer / dev header only -> 401; bad Origin -> 403)
st, _, _ = http_req("POST", f"{base}/mcp", headers=dev_a, body={"jsonrpc": "2.0", "id": 1, "method": "initialize"})
assert st == 401, f"dev header on /mcp must return 401, got {st}"
st, _, _ = http_req("POST", f"{base}/mcp", headers={"Authorization": f"Bearer {read_tok}", "Origin": "https://evil.example"}, body={})
assert st == 403, f"evil Origin on /mcp must return 403, got {st}"
print("  [ok] Remote MCP rejects non-Bearer/dev-header auth (401) and cross-origin (403)")

# 5. Streamable HTTP initialize + cross-tenant session hijack refusal + write-gate negative
st, hdrs, txt = mcp_rpc(read_tok, "initialize", {
    "protocolVersion": "2025-03-26",
    "capabilities": {},
    "clientInfo": {"name": "b22c-acceptance", "version": "1.0"},
}, req_id=1)
assert st == 200, f"initialize failed: {st} {txt}"
read_sid = hdrs.get("mcp-session-id", "")
assert read_sid, f"missing Mcp-Session-Id header: {hdrs}"

# Send initialized notification
http_req("POST", f"{base}/mcp", headers={
    "Authorization": f"Bearer {read_tok}",
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
    "Mcp-Session-Id": read_sid,
}, body={"jsonrpc": "2.0", "method": "notifications/initialized"})

# Tenant B trying to hijack Tenant A's Mcp-Session-Id -> 403
st, _, _ = mcp_rpc(other_tok, "tools/list", session_id=read_sid, req_id=2)
assert st == 403, f"cross-tenant Mcp-Session-Id hijack must return 403, got {st}"

# tools/list for read_key (missing mcp:write) must hide all 7 write tools
st, _, txt = mcp_rpc(read_tok, "tools/list", session_id=read_sid, req_id=3)
assert st == 200, f"tools/list failed: {st} {txt}"
tools = [t["name"] for t in parse_mcp_payload(txt)["result"]["tools"]]
assert "search_federated" in tools and "list_folders" in tools and "list_tags" in tools, f"missing new read tools: {tools}"
for wt in ("upload_document", "create_folder", "move_documents", "create_tag", "tag_documents", "untag_documents", "set_folder_acl"):
    assert wt not in tools, f"write tool {wt} leaked without mcp:write"

# Calling upload_document with read_key returns IsError=true (403)
st, _, txt = mcp_rpc(read_tok, "tools/call", {
    "name": "upload_document",
    "arguments": {"knowledgeBaseId": kb_a, "filename": "x.md", "content": "hi", "confirm": True},
}, session_id=read_sid, req_id=4)
assert st == 200, f"tools/call transport status={st}"
assert parse_mcp_payload(txt)["result"].get("isError") is True, f"expected denied write tool error: {txt}"
print("  [ok] Streamable HTTP session pinning (403 hijack) and missing mcp:write denial verified")

# 6. Legacy SSE transport (/api/v1/mcp/sse) + cross-tenant sessionid hijack refusal
sse_session_holder = {"sid": "", "error": ""}
sse_ready = threading.Event()
sse_stop = threading.Event()

def run_sse():
    req = urllib.request.Request(f"{base}/mcp/sse", headers={"Authorization": f"Bearer {write_tok}"})
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            while not sse_stop.is_set():
                line = resp.readline().decode("utf-8", errors="replace")
                if not line:
                    break
                if "sessionid=" in line:
                    sid = line.split("sessionid=", 1)[1].strip()
                    sse_session_holder["sid"] = sid
                    sse_ready.set()
                    break
            # Keep stream alive briefly while POST check runs
            sse_stop.wait(10)
    except Exception as exc:
        sse_session_holder["error"] = str(exc)
        sse_ready.set()

t_sse = threading.Thread(target=run_sse, daemon=True)
t_sse.start()
assert sse_ready.wait(10), "timed out waiting for SSE endpoint event"
assert sse_session_holder["sid"], f"SSE failed: {sse_session_holder}"
sse_sid = sse_session_holder["sid"]

# Cross-tenant POST to SSE sessionid must fail 403
st, _, _ = http_req("POST", f"{base}/mcp/sse?sessionid={sse_sid}", headers={
    "Authorization": f"Bearer {other_tok}",
    "Content-Type": "application/json",
}, body={"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "evil", "version": "1.0"}}})
assert st == 403, f"cross-tenant SSE sessionid hijack must return 403, got {st}"

# Legitimate owner POST to SSE sessionid gets 202 Accepted
st, _, txt = http_req("POST", f"{base}/mcp/sse?sessionid={sse_sid}", headers={
    "Authorization": f"Bearer {write_tok}",
    "Content-Type": "application/json",
}, body={"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "legacy-sse", "version": "1.0"}}})
assert st in (200, 202), f"legitimate SSE POST status={st} {txt}"
sse_stop.set()
t_sse.join(timeout=3)
print("  [ok] Legacy SSE (/api/v1/mcp/sse) handshake & cross-tenant hijack refusal (403) verified")

# 7. Controlled write tools via Streamable HTTP (confirm=false dry-run vs confirm=true execution)
st, hdrs, txt = mcp_rpc(write_tok, "initialize", {
    "protocolVersion": "2025-03-26",
    "capabilities": {},
    "clientInfo": {"name": "b22c-writer", "version": "1.0"},
}, req_id=10)
assert st == 200
write_sid = hdrs.get("mcp-session-id", "")
http_req("POST", f"{base}/mcp", headers={
    "Authorization": f"Bearer {write_tok}",
    "Content-Type": "application/json",
    "Accept": "application/json, text/event-stream",
    "Mcp-Session-Id": write_sid,
}, body={"jsonrpc": "2.0", "method": "notifications/initialized"})

st, _, txt = mcp_rpc(write_tok, "tools/list", session_id=write_sid, req_id=11)
write_tools = [t["name"] for t in parse_mcp_payload(txt)["result"]["tools"]]
assert len(write_tools) == 21, f"expected 21 tools for full write+acl key, got {len(write_tools)}: {write_tools}"

def call_write_tool(name, args, req_id):
    st, _, txt = mcp_rpc(write_tok, "tools/call", {"name": name, "arguments": args}, session_id=write_sid, req_id=req_id)
    assert st == 200, f"{name} HTTP {st}: {txt}"
    res = parse_mcp_payload(txt)["result"]
    assert not res.get("isError"), f"{name} tool error: {res}"
    return json.loads(res["content"][0]["text"])

# Dry-run preview (confirm omitted)
preview = call_write_tool("create_folder", {"knowledgeBaseId": kb_a, "name": "ComplianceDocs"}, 12)
assert preview.get("requiresConfirmation") is True and preview.get("confirmed") is False
folders_before = call_write_tool("list_folders", {"knowledgeBaseId": kb_a}, 13)
assert len(folders_before["folders"]["items"]) == 0, "dry-run must not create folder"

# Confirmed create_folder, create_tag, upload_document (2 KBs), move, tag, untag, set_folder_acl
folder = call_write_tool("create_folder", {"knowledgeBaseId": kb_a, "name": "ComplianceDocs", "confirm": True}, 14)["folder"]
tag = call_write_tool("create_tag", {"knowledgeBaseId": kb_a, "name": "mcp-verified", "confirm": True}, 15)["tag"]

up_a = call_write_tool("upload_document", {
    "knowledgeBaseId": kb_a,
    "filename": "policy-alpha.md",
    "content": "# Alpha Policy\nB22C federated alpha protocol handbook.\nShared compliance clause across KBs.",
    "confirm": True,
}, 16)["upload"]
up_b = call_write_tool("upload_document", {
    "knowledgeBaseId": kb_b,
    "filename": "finance-beta.md",
    "content": "# Beta Finance\nB22C federated beta treasury ledger.\nShared compliance clause across KBs.",
    "confirm": True,
}, 17)["upload"]

doc_a_id = up_a["document"]["id"]
doc_b_id = up_b["document"]["id"]

call_write_tool("move_documents", {"knowledgeBaseId": kb_a, "documentIds": [doc_a_id], "folderId": folder["id"], "confirm": True}, 18)
call_write_tool("tag_documents", {"knowledgeBaseId": kb_a, "documentIds": [doc_a_id], "tagIds": [tag["id"]], "confirm": True}, 19)
call_write_tool("untag_documents", {"knowledgeBaseId": kb_a, "documentIds": [doc_a_id], "tagIds": [tag["id"]], "confirm": True}, 20)
call_write_tool("set_folder_acl", {"folderId": folder["id"], "userId": "b22c-viewer", "role": "viewer", "confirm": True}, 21)
call_write_tool("set_folder_acl", {"folderId": folder["id"], "userId": "b22c-viewer", "action": "remove", "confirm": True}, 22)
print("  [ok] All 7 controlled write tools verified (dry-run preview + confirmed persistence)")

# Wait for both uploaded documents to reach EVIDENCE_READY via real worker + docreader
for doc_id in (doc_a_id, doc_b_id):
    ready = False
    for _ in range(60):
        st_doc = call_write_tool("get_document_status", {"documentId": doc_id}, 23)["documentStatus"]
        if st_doc["document"]["status"] == "EVIDENCE_READY":
            ready = True
            break
        if st_doc["document"]["status"] == "FAILED":
            raise AssertionError(f"document {doc_id} failed ingestion: {st_doc}")
        time.sleep(1)
    assert ready, f"timed out waiting for {doc_id} to reach EVIDENCE_READY"
print("  [ok] Uploaded MCP documents reached EVIDENCE_READY via worker + docreader")

# 8. Federated search across kb_a + kb_b via MCP search_federated
fed = call_write_tool("search_federated", {
    "query": "B22C federated compliance",
    "knowledgeBaseIds": [kb_a, kb_b],
    "maxPerKnowledgeBase": 2,
    "dedupeAcrossKnowledgeBases": True,
}, 24)["evidence"]
hit_kbs = {item["knowledgeBaseId"] for item in fed.get("items", [])}
assert kb_a in hit_kbs and kb_b in hit_kbs, f"expected hits from both KBs, got {fed}"
counts = fed.get("knowledgeBaseCounts", {})
assert counts.get(kb_a, 0) >= 1 and counts.get(kb_b, 0) >= 1, f"missing knowledgeBaseCounts: {counts}"

# Federated search including unauthorized cross-tenant KB must fail (403)
st, _, txt = mcp_rpc(write_tok, "tools/call", {
    "name": "search_federated",
    "arguments": {"query": "compliance", "knowledgeBaseIds": [kb_a, kb_other]},
}, session_id=write_sid, req_id=25)
assert parse_mcp_payload(txt)["result"].get("isError") is True, "cross-tenant federated search must be denied"

# Single-KB allowlist anti-bypass on REST POST /api/v1/search
st, _, _ = http_req("POST", f"{base}/search", headers={"Authorization": f"Bearer {single_only_tok}"}, body={"query": "B22C", "knowledgeBaseId": kb_a})
assert st == 200, f"single search with search-only key got {st}"
st, _, _ = http_req("POST", f"{base}/search", headers={"Authorization": f"Bearer {single_only_tok}"}, body={"query": "B22C", "knowledgeBaseIds": [kb_a, kb_b]})
assert st == 403, f"federated search with search-only key must return 403, got {st}"
print("  [ok] Federated multi-KB search, counts, cross-tenant denial (403), and allowlist isolation verified")

# 9. Mid-session key revocation -> immediate 401
st, _, _ = http_req("DELETE", f"{base}/api-keys/{read_id}", headers=dev_a)
assert st == 204
st, _, _ = mcp_rpc(read_tok, "tools/list", session_id=read_sid, req_id=26)
assert st == 401, f"revoked key on open session must return 401, got {st}"
print("  [ok] Mid-session API key revocation immediately blocks remote session (401)")

# 10. Ops MCP connections & invocations reflect remote calls with tenant isolation
st, _, txt = http_req("GET", f"{base}/ops/mcp/connections", headers=dev_a)
assert st == 200
ops_conns = json.loads(txt)
assert ops_conns["totals"]["totalCalls"] >= 10, f"expected remote invocations in /ops/mcp/connections: {ops_conns}"
st, _, txt = http_req("GET", f"{base}/ops/mcp/connections", headers=dev_b)
assert st == 200
assert json.loads(txt)["totals"]["totalCalls"] == 0, "tenant B must not see tenant A MCP telemetry"
print("  [ok] /ops/mcp/connections reports remote MCP telemetry with strict tenant isolation")
PY

step "verify strict RLS enforcement (zero rls_shadow_violations)"
violations="$(psql_exec "SELECT count(*) FROM rls_shadow_violations;")"
[[ "$violations" == "0" ]] || fail "expected 0 rls_shadow_violations, got $violations"

printf '\nB22-C acceptance passed (Streamable HTTP + Legacy SSE + Federated Search + Controlled Write Tools + enforce RLS).\n'
