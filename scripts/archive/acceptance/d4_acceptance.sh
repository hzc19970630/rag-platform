#!/usr/bin/env bash
# D4 Connector Pluginization & Source ACL Mapping live acceptance against an
# isolated PostgreSQL + Redis + MinIO + Docreader + External HTTP Plugin
# (connector-plugin/v1) + Worker + API stack under TENANT_RLS_MODE=enforce.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  printf 'D4 acceptance failed: python3 or python is required\n' >&2
  exit 1
fi

project="rag-acc-d4-$$"
api_port="${D4_API_PORT:-18090}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir=".tmp-d4-acc-$$"
plugin_dir="${repo_root}/${tmp_dir}/plugins"
mkdir -p "$plugin_dir"
chmod 755 "$tmp_dir" "$plugin_dir"

override_file="$tmp_dir/d4-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="d4-app-pass"
rls_maint_pass="d4-maint-pass"
plugin_secret="d4-plugin-live-secret"

# Reuse already-built local docreader Python image when present to avoid extra pulls.
mock_image="${D4_MOCK_IMAGE:-}"
docreader_override=""
if [[ -z "$mock_image" ]]; then
  if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
    mock_image="docker-compose-docreader:latest"
    docreader_override="    image: docker-compose-docreader:latest"
  else
    mock_image="python:3.12-slim@sha256:d348349087e79cfc52b4a3eda389c62ff9cee8f71f01cafb9e0f4e3e7eb70c14"
  fi
fi

# Build once and share the image across api/worker/migrate/seed unless D4_APP_IMAGE is supplied.
app_image="${D4_APP_IMAGE:-rag-platform-d4-acc:local}"
should_build=1
if [[ -n "${D4_APP_IMAGE:-}" ]]; then
  should_build=0
fi

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'D4 acceptance failed: %s\n' "$*" >&2; exit 1; }

# Operator-controlled external plugin manifest mounted read-only into CONNECTOR_PLUGIN_DIR.
cat >"${plugin_dir}/his_emr_mock.json" <<'JSON'
{
  "schemaVersion": "connector-plugin/v1",
  "type": "his_emr_mock",
  "displayName": "HIS EMR Mock Plugin",
  "description": "D4 acceptance external HTTP connector plugin",
  "protocol": "http",
  "endpoint": "http://mock-plugin:8094",
  "authHeader": "X-Plugin-Token",
  "authSecretEnv": "CONNECTOR_PLUGIN_SECRET_D4",
  "supportedCredentialTypes": ["none", "header"],
  "supportsSourceAcl": true,
  "timeoutSeconds": 15
}
JSON
chmod 644 "${plugin_dir}/his_emr_mock.json"

# Standalone external HTTP connector plugin implementing connector-plugin/v1
# (POST /v1/test, POST /v1/manifest, POST /v1/fetch) + control/stats endpoints.
read -r -d '' mock_plugin_code <<'PY' || true
import json, threading
from http.server import BaseHTTPRequestHandler, HTTPServer

SECRET = "d4-plugin-live-secret"
STATE = {
    "risk_revoked": False,
    "fetch_counts": {},
}
LOCK = threading.Lock()

DOCS = {
    "emr-risk": b"# Risk Control Standard\n\nToken D4_ALPHA_RISK_SECRET credit threshold policy.\n",
    "emr-audit": b"# Internal Audit Findings\n\nToken D4_BETA_AUDIT_SECRET quarterly sampling rules.\n",
    "emr-unmapped": b"# Board Unmapped Memo\n\nToken D4_GAMMA_UNMAPPED_SECRET fail-closed payload.\n",
    "folder-doc-1": b"# Mapped Folder Guide\n\nToken D4_EPSILON_FOLDER_GUIDE managed folder doc.\n",
}

class PluginHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass

    def _read_json(self):
        n = int(self.headers.get("Content-Length") or "0")
        raw = self.rfile.read(n) if n > 0 else b"{}"
        return json.loads(raw.decode("utf-8") or "{}")

    def _send_json(self, code, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200); self.end_headers(); self.wfile.write(b"ok"); return
        if self.path == "/__stats":
            with LOCK:
                stats = {"fetchCounts": dict(STATE["fetch_counts"]), "riskRevoked": STATE["risk_revoked"]}
            self._send_json(200, stats); return
        self.send_response(404); self.end_headers()

    def do_POST(self):
        if self.path == "/__control/revoke-risk":
            with LOCK:
                STATE["risk_revoked"] = True
            self._send_json(200, {"ok": True}); return

        if self.headers.get("X-Plugin-Token") != SECRET:
            self._send_json(401, {"error": "invalid plugin token"}); return

        req = self._read_json()
        cfg = req.get("config") or {}
        feed = cfg.get("feed") or "source_items"

        if self.path == "/v1/test":
            sample = 1 if feed == "folder_groups" else 3
            self._send_json(200, {"ok": True, "message": f"his_emr_mock ({feed}) healthy", "sampleCount": sample})
            return

        if self.path == "/v1/manifest":
            if feed == "folder_groups":
                self._send_json(200, {
                    "defaultAcl": {"departments": ["ext-dept-risk"]},
                    "items": [
                        {
                            "id": "folder-doc-1",
                            "path": "shared-guide.md",
                            "version": "v1",
                            "acl": {"departments": ["ext-dept-risk"]},
                        }
                    ],
                })
                return

            with LOCK:
                revoked = STATE["risk_revoked"]
            risk_acl = {"users": ["u-d4-owner"]} if revoked else {"departments": ["ext-dept-risk"]}
            self._send_json(200, {
                "items": [
                    {
                        "id": "emr-risk",
                        "path": "risk-manual.md",
                        "version": "v1",
                        "acl": risk_acl,
                    },
                    {
                        "id": "emr-audit",
                        "path": "audit-report.md",
                        "version": "v1",
                        "acl": {"groups": ["ext-grp-audit"]},
                    },
                    {
                        "id": "emr-unmapped",
                        "path": "secret-unmapped.md",
                        "version": "v1",
                        "acl": {"groups": ["ext-unknown-team"]},
                    },
                ],
            })
            return

        if self.path == "/v1/fetch":
            item = req.get("item") or {}
            item_id = item.get("id") or ""
            content = DOCS.get(item_id)
            if content is None:
                self._send_json(404, {"error": f"unknown item {item_id}"}); return
            with LOCK:
                STATE["fetch_counts"][item_id] = STATE["fetch_counts"].get(item_id, 0) + 1
            self.send_response(200)
            self.send_header("Content-Type", "text/markdown")
            self.send_header("Content-Length", str(len(content)))
            self.end_headers()
            self.wfile.write(content)
            return

        self.send_response(404); self.end_headers()

HTTPServer(("0.0.0.0", 8094), PluginHandler).serve_forever()
PY
mock_plugin_b64="$(printf '%s' "$mock_plugin_code" | "$py" -c 'import base64,sys; print(base64.b64encode(sys.stdin.buffer.read()).decode())')"

cat >"$override_file" <<YAML
services:
  postgres:
    ports: !reset []
  redis:
    ports: !reset []
  minio:
    ports: !reset []
  docreader:
${docreader_override}
    ports: !reset []
  mock-plugin:
    image: ${mock_image}
    command: ["python3", "-c", "import base64; exec(base64.b64decode('${mock_plugin_b64}').decode())"]
    networks:
      - backend
  api:
    image: ${app_image}
    env_file: !override
      - path: ../../.env.example
        required: true
    volumes:
      - ${plugin_dir}:/etc/rag/connector-plugins:ro
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
      mock-plugin:
        condition: service_started
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
      SCIM_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      TABLEHOUSE_URL: ""
      CONNECTOR_ALLOW_PRIVATE_NETWORKS: "true"
      CONNECTOR_PLUGIN_DIR: /etc/rag/connector-plugins
      CONNECTOR_PLUGIN_SECRET_D4: ${plugin_secret}
  worker:
    image: ${app_image}
    env_file: !override
      - path: ../../.env.example
        required: true
    volumes:
      - ${plugin_dir}:/etc/rag/connector-plugins:ro
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
      docreader:
        condition: service_healthy
      mock-plugin:
        condition: service_started
    environment:
      APP_ENV: development
      SCIM_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      TABLEHOUSE_URL: ""
      CONNECTOR_ALLOW_PRIVATE_NETWORKS: "true"
      CONNECTOR_PLUGIN_DIR: /etc/rag/connector-plugins
      CONNECTOR_PLUGIN_SECRET_D4: ${plugin_secret}
  migrate:
    image: ${app_image}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
    image: ${app_image}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
YAML

dc() {
  docker compose --project-name "$project" --env-file .env.example \
    -f deploy/docker-compose/docker-compose.yml -f "$override_file" "$@"
}

cleanup() {
  local rc=$?
  set +e
  if [[ "$rc" -ne 0 ]]; then
    printf '\n-- D4 acceptance failed; recent api/worker logs --\n' >&2
    dc logs --tail=80 api worker >&2 || true
  fi
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
  exit "$rc"
}
trap cleanup EXIT

psql_exec() {
  dc exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "$1" | tr -d '\r'
}

api_hdrs() {
  case "$1" in
    owner)    printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: u-d4-owner" ;;
    credit)   printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: u-d4-credit" ;;
    auditor)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: u-d4-auditor" ;;
    kbviewer) printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: u-d4-kbviewer" ;;
    manual)   printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: u-d4-manual" ;;
    other)    printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-b" "X-Dev-User-ID: u-d4-other" ;;
    *)        printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-d4-a" "X-Dev-User-ID: $1" ;;
  esac
}

api_json() {
  local who="$1" method="$2" path="$3" body="${4:-}"
  local h1 h2
  { read -r h1; read -r h2; } < <(api_hdrs "$who")
  if [[ -n "$body" ]]; then
    curl -fsS -X "$method" "${base}${path}" -H "$h1" -H "$h2" -H "Content-Type: application/json" -d "$body"
  else
    curl -fsS -X "$method" "${base}${path}" -H "$h1" -H "$h2"
  fi
}

api_status() {
  local who="$1" method="$2" path="$3" body="${4:-}"
  local h1 h2
  { read -r h1; read -r h2; } < <(api_hdrs "$who")
  if [[ -n "$body" ]]; then
    curl -s -o "$tmp_dir/status.body" -w '%{http_code}' -X "$method" "${base}${path}" -H "$h1" -H "$h2" -H "Content-Type: application/json" -d "$body"
  else
    curl -s -o "$tmp_dir/status.body" -w '%{http_code}' -X "$method" "${base}${path}" -H "$h1" -H "$h2"
  fi
}

wait_run() {
  local who="$1" conn_id="$2" run_id="$3"
  for _ in $(seq 1 60); do
    local res status
    res="$(api_json "$who" GET "/connectors/${conn_id}/runs?limit=5")"
    status="$(printf '%s' "$res" | "$py" -c '
import json,sys
run_id = sys.argv[1]
for r in json.load(sys.stdin).get("runs", []):
    if r["id"] == run_id:
        print(r["status"])
        break
' "$run_id")"
    case "$status" in
      SUCCEEDED|PARTIAL|FAILED|CANCELLED)
        printf '%s' "$res" | "$py" -c '
import json,sys
run_id = sys.argv[1]
for r in json.load(sys.stdin).get("runs", []):
    if r["id"] == run_id:
        print(json.dumps(r))
        break
' "$run_id"
        return 0
        ;;
    esac
    sleep 1
  done
  fail "sync run ${run_id} did not finish within timeout"
}

trigger_and_wait() {
  local who="$1" conn_id="$2"
  local run_id
  run_id="$(api_json "$who" POST "/connectors/${conn_id}/sync" \
    | "$py" -c 'import json,sys; d=json.load(sys.stdin); print(d.get("id") or d["run"]["id"])')"
  wait_run "$who" "$conn_id" "$run_id"
}

wait_doc_ready() {
  local doc_id="$1"
  for _ in $(seq 1 60); do
    local res ok
    res="$(api_json owner GET "/documents/${doc_id}/status")"
    ok="$(printf '%s' "$res" | "$py" -c '
import json,sys
d = json.load(sys.stdin)
if d.get("document",{}).get("status") == "EVIDENCE_READY" and (d.get("version") or {}).get("status") == "EVIDENCE_READY":
    print("yes")
')"
    [[ "$ok" == "yes" ]] && return 0
    sleep 1
  done
  fail "document ${doc_id} did not reach EVIDENCE_READY"
}

if [[ "$should_build" -eq 1 ]]; then
  step "Building shared application image (${app_image})"
  docker build -t "$app_image" --build-arg "GOPROXY=${GO_PROXY:-https://goproxy.cn,direct}" . >/dev/null
fi

step "Starting isolated PostgreSQL, Redis, MinIO, Docreader, and external plugin sidecar"
dc up -d postgres redis minio docreader mock-plugin

for i in $(seq 1 60); do
  if dc exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "postgres did not become ready"
  sleep 1
done

step "Running migrations (incl. 0061_d4_connector_acl_mapping), seed, and RLS setup"
dc run --rm --no-deps migrate
dc run --rm --no-deps seed
dc exec -T postgres psql -v ON_ERROR_STOP=1 -U "$pg_user" -d "$pg_db" <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO tenants (id, name, created_at) VALUES
  ('tenant-d4-a', 'Medical & Fin A', NOW()),
  ('tenant-d4-b', 'Tenant B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-d4-owner',    'owner@d4a.test',    'Owner A',    NOW()),
  ('u-d4-credit',   'credit@d4a.test',   'Credit Analyst', NOW()),
  ('u-d4-auditor',  'auditor@d4a.test',  'Internal Auditor', NOW()),
  ('u-d4-kbviewer', 'kbviewer@d4a.test', 'KB Viewer', NOW()),
  ('u-d4-manual',   'manual@d4a.test',   'Manual Folder Editor', NOW()),
  ('u-d4-other',    'owner@d4b.test',    'Owner B',    NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-d4-a', 'u-d4-owner',    'owner',  NOW()),
  ('tenant-d4-a', 'u-d4-credit',   'member', NOW()),
  ('tenant-d4-a', 'u-d4-auditor',  'member', NOW()),
  ('tenant-d4-a', 'u-d4-kbviewer', 'member', NOW()),
  ('tenant-d4-a', 'u-d4-manual',   'member', NOW()),
  ('tenant-d4-b', 'u-d4-other',    'owner',  NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

# Verify migration 0061 + 76 strict RLS tables including document_source_acls.
rls_expected="$("$py" scripts/rls_tables.py --include-children | wc -l | tr -d ' \r')"
rls_actual="$(psql_exec "SELECT COUNT(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'")"
[[ "$rls_actual" == "$rls_expected" ]] || fail "RLS tenant_isolation policies=${rls_actual}, expected=${rls_expected}"
dsa_rls="$(psql_exec "SELECT relrowsecurity::text || ':' || relforcerowsecurity::text FROM pg_class WHERE relname = 'document_source_acls'")"
[[ "$dsa_rls" == "true:true" ]] || fail "document_source_acls RLS flags=${dsa_rls}, want true:true"
printf 'Verified strict RLS on %s tables (incl. document_source_acls force RLS).\n' "$rls_actual"

step "Starting isolated API and worker with CONNECTOR_PLUGIN_DIR + TENANT_RLS_MODE=enforce"
dc up -d api worker

for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "api did not become healthy"
  sleep 1
done

for i in $(seq 1 30); do
  if dc exec -T mock-plugin python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:8094/healthz", timeout=2)' >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 30 ]] && fail "mock-plugin did not become ready"
  sleep 1
done

step "1/6 Verifying dynamic plugin discovery (GET /connector-types & config health)"
api_json owner GET "/connector-types" | "$py" -c '
import json,sys
types = {t["type"]: t for t in json.load(sys.stdin).get("types", [])}
for builtin in ("http_manifest", "s3", "enterprise_dms", "webdav"):
    assert builtin in types and types[builtin]["builtin"] is True, types
assert "his_emr_mock" in types, types
ext = types["his_emr_mock"]
assert ext["builtin"] is False and ext["supportsSourceAcl"] is True, ext
assert ext["displayName"] == "HIS EMR Mock Plugin", ext
'
api_json owner GET "/tenant/config/health" | "$py" -c '
import json,sys
checks = {c["id"]: c for c in json.load(sys.stdin).get("checks", [])}
assert "connectors.plugins" in checks and checks["connectors.plugins"]["status"] == "ok", checks
assert "his_emr_mock" in (checks["connectors.plugins"].get("detail") or ""), checks["connectors.plugins"]
'
printf 'Verified external plugin his_emr_mock registered in /connector-types and /tenant/config/health.\n'

step "2/6 Setting up org hierarchy (Risk -> Credit dept), SCIM group (ext-grp-audit), KB & manual doc"
risk_dept_id="$(api_json owner POST "/departments" '{"name":"Risk Department","externalGroupKey":"ext-dept-risk"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
credit_dept_id="$(api_json owner POST "/departments" "{\"name\":\"Credit Team\",\"parentId\":\"${risk_dept_id}\"}" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
api_json owner POST "/departments/${credit_dept_id}/members" '{"userIds":["u-d4-credit"]}' >/dev/null

# Provision SCIM user + SCIM group with externalId=ext-grp-audit.
scim_token="$(api_json owner POST "/scim/tokens" '{"name":"d4-idp"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["token"])')"
auditor_uid="$(curl -fsS -X POST "${base}/scim/v2/Users" \
  -H "Authorization: Bearer ${scim_token}" -H "Content-Type: application/scim+json" \
  -d '{"userName":"auditor@d4a.test","displayName":"Internal Auditor","active":true,"emails":[{"value":"auditor@d4a.test","primary":true}]}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
curl -fsS -X POST "${base}/scim/v2/Groups" \
  -H "Authorization: Bearer ${scim_token}" -H "Content-Type: application/scim+json" \
  -d "{\"displayName\":\"Audit Committee\",\"externalId\":\"ext-grp-audit\",\"members\":[{\"value\":\"${auditor_uid}\"}]}" >/dev/null

kb_id="$(api_json owner POST "/knowledge-bases" '{"name":"D4 Clinical & Risk KB","description":"D4 acceptance"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# Grant u-d4-kbviewer ordinary KB viewer membership (must NOT bypass source_item_acl!).
api_json owner POST "/knowledge-bases/${kb_id}/members" '{"user_id":"u-d4-kbviewer","role":"viewer"}' >/dev/null

# Upload one ordinary manual document (source_acl_enforced = FALSE).
printf '# Manual KB Policy\n\nToken D4_DELTA_MANUAL_DOC ordinary KB document visible to KB members.\n' > "$tmp_dir/manual.md"
manual_doc_id="$(curl -fsS -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-d4-a" -H "X-Dev-User-ID: u-d4-owner" \
  -F "file=@${tmp_dir}/manual.md;type=text/markdown" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
wait_doc_ready "$manual_doc_id"

step "3/6 Creating external plugin connector (source_item_acl), testing connection, and syncing 3 docs"
item_conn_id="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" "{
    \"name\":\"HIS EMR Source-ACL Feed\",
    \"type\":\"his_emr_mock\",
    \"enabled\":true,
    \"syncIntervalSeconds\":3600,
    \"config\":{
      \"aclMode\":\"source_item_acl\",
      \"pluginConfig\":{\"feed\":\"source_items\"},
      \"aclMapping\":{
        \"autoMatchExternalKeys\":true,
        \"rules\":[
          {\"externalKey\":\"ext-dept-risk\",\"principalType\":\"department\",\"principalId\":\"${risk_dept_id}\"}
        ]
      }
    }
  }" | "$py" -c 'import json,sys; d=json.load(sys.stdin); assert d["type"]=="his_emr_mock" and d["config"]["aclMode"]=="source_item_acl", d; print(d["id"])')"

api_json owner POST "/connectors/${item_conn_id}/test" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["ok"] is True and r["sampleCount"] == 3, r
'

run1="$(trigger_and_wait owner "$item_conn_id")"
printf '%s' "$run1" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsCreated"] == 3 and r["itemsFailed"] == 0, r
'

# Locate synced document IDs and wait until all 3 reach EVIDENCE_READY.
docs_map_json="$(api_json owner GET "/knowledge-bases/${kb_id}/documents" | "$py" -c '
import json,sys
by_name = {it["document"]["filename"]: it["document"]["id"] for it in json.load(sys.stdin)["items"]}
for name in ("manual.md", "risk-manual.md", "audit-report.md", "secret-unmapped.md"):
    assert name in by_name, by_name
print(json.dumps(by_name))
')"
risk_doc_id="$(printf '%s' "$docs_map_json" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["risk-manual.md"])')"
audit_doc_id="$(printf '%s' "$docs_map_json" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["audit-report.md"])')"
unmapped_doc_id="$(printf '%s' "$docs_map_json" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["secret-unmapped.md"])')"

wait_doc_ready "$risk_doc_id"
wait_doc_ready "$audit_doc_id"
wait_doc_ready "$unmapped_doc_id"

# Inspect GET /connectors/:id/permissions summary & unmappedKeys warning.
api_json owner GET "/connectors/${item_conn_id}/permissions" | "$py" -c '
import json,sys
p = json.load(sys.stdin)
assert p["aclMode"] == "source_item_acl", p
summary = p["itemAclSummary"]
assert summary["enforcedDocuments"] == 3 and summary["unmappedDocuments"] == 1 and summary["totalGrants"] == 2 and summary["distinctPrincipals"] == 2, summary
assert "ext-unknown-team" in (p.get("unmappedKeys") or []), p
'
printf 'Verified /connectors/:id/permissions reports enforced=3, unmapped=1, unmappedKeys=[ext-unknown-team].\n'

step "4/6 Enforcing strict per-document source ACL matrix (retrieval, list, preview, KB discovery, fail-closed)"
# (a) Child-department user u-d4-credit: discovers KB, sees ONLY risk-manual.md!
api_json credit GET "/knowledge-bases" | "$py" -c '
import json,sys
ids = [kb["id"] for kb in json.load(sys.stdin)["items"]]
assert sys.argv[1] in ids, ids
' "$kb_id"

api_json credit GET "/knowledge-bases/${kb_id}/documents" | "$py" -c '
import json,sys
names = sorted(it["document"]["filename"] for it in json.load(sys.stdin)["items"])
assert names == ["risk-manual.md"], f"credit user saw {names}"
'
api_json credit POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"D4_ALPHA_RISK_SECRET\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("D4_ALPHA_RISK_SECRET" in it.get("content","") for it in items), items
'
for leaked_token in D4_BETA_AUDIT_SECRET D4_GAMMA_UNMAPPED_SECRET D4_DELTA_MANUAL_DOC; do
  api_json credit POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"${leaked_token}\"}" | "$py" -c '
import json,sys
tok = sys.argv[1]
items = json.load(sys.stdin).get("items", [])
assert not any(tok in it.get("content","") for it in items), f"credit leaked {tok}: {items}"
' "$leaked_token"
done
[[ "$(api_status credit GET "/documents/${risk_doc_id}/content")" == "200" ]] || fail "credit GET risk doc content should be 200"
[[ "$(api_status credit GET "/documents/${audit_doc_id}/content")" == "403" ]] || fail "credit GET audit doc content should be 403"
[[ "$(api_status credit GET "/documents/${unmapped_doc_id}/content")" == "403" ]] || fail "credit GET unmapped doc content should be 403"
[[ "$(api_status credit GET "/documents/${manual_doc_id}/content")" == "403" ]] || fail "credit GET manual doc content should be 403"

# (b) SCIM-group user auditor_uid: auto-matched via externalId=ext-grp-audit, sees ONLY audit-report.md!
api_json "$auditor_uid" GET "/knowledge-bases/${kb_id}/documents" | "$py" -c '
import json,sys
names = sorted(it["document"]["filename"] for it in json.load(sys.stdin)["items"])
assert names == ["audit-report.md"], f"auditor saw {names}"
'
api_json "$auditor_uid" POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"D4_BETA_AUDIT_SECRET\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("D4_BETA_AUDIT_SECRET" in it.get("content","") for it in items), items
'
[[ "$(api_status "$auditor_uid" GET "/documents/${audit_doc_id}/content")" == "200" ]] || fail "auditor GET audit doc should be 200"
[[ "$(api_status "$auditor_uid" GET "/documents/${risk_doc_id}/content")" == "403" ]] || fail "auditor GET risk doc should be 403"

# (c) Ordinary KB viewer u-d4-kbviewer: sees ONLY manual.md, CANNOT bypass source_item_acl!
api_json kbviewer GET "/knowledge-bases/${kb_id}/documents" | "$py" -c '
import json,sys
names = sorted(it["document"]["filename"] for it in json.load(sys.stdin)["items"])
assert names == ["manual.md"], f"kbviewer bypassed source_item_acl: {names}"
'
api_json kbviewer POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"D4_DELTA_MANUAL_DOC\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("D4_DELTA_MANUAL_DOC" in it.get("content","") for it in items), items
'
for leaked_token in D4_ALPHA_RISK_SECRET D4_BETA_AUDIT_SECRET D4_GAMMA_UNMAPPED_SECRET; do
  api_json kbviewer POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"${leaked_token}\"}" | "$py" -c '
import json,sys
tok = sys.argv[1]
items = json.load(sys.stdin).get("items", [])
assert not any(tok in it.get("content","") for it in items), f"kbviewer leaked {tok}: {items}"
' "$leaked_token"
done
[[ "$(api_status kbviewer GET "/documents/${risk_doc_id}/content")" == "403" ]] || fail "kbviewer GET risk doc should be 403"
[[ "$(api_status kbviewer GET "/documents/${unmapped_doc_id}/content")" == "403" ]] || fail "kbviewer GET unmapped doc should be 403"

# (d) Tenant owner retains governance visibility over all 4 docs (incl. unmapped fail-closed doc).
[[ "$(api_status owner GET "/documents/${unmapped_doc_id}/content")" == "200" ]] || fail "owner GET unmapped doc should be 200"
printf 'Verified strict isolation across child-dept, SCIM-group, KB-viewer (no bypass), fail-closed unmapped, and owner governance.\n'

step "5/6 Verifying ACL-only incremental hot-revocation (0 file re-downloads)"
pre_fetches="$(dc exec -T mock-plugin python3 -c 'import json,urllib.request; print(json.loads(urllib.request.urlopen("http://127.0.0.1:8094/__stats").read())["fetchCounts"].get("emr-risk",0))')"
[[ "$pre_fetches" == "1" ]] || fail "expected emr-risk fetch count 1 before revocation, got ${pre_fetches}"

dc exec -T mock-plugin python3 -c 'import urllib.request; urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:8094/__control/revoke-risk", method="POST"), timeout=5)'
run2="$(trigger_and_wait owner "$item_conn_id")"
printf '%s' "$run2" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsFailed"] == 0, r
'
post_fetches="$(dc exec -T mock-plugin python3 -c 'import json,urllib.request; print(json.loads(urllib.request.urlopen("http://127.0.0.1:8094/__stats").read())["fetchCounts"].get("emr-risk",0))')"
[[ "$post_fetches" == "1" ]] || fail "ACL-only hot-update must not re-download file: fetch count=${post_fetches}"

# u-d4-credit loses access immediately (403 on content & search).
[[ "$(api_status credit GET "/documents/${risk_doc_id}/content")" == "403" ]] || fail "credit user still allowed after ACL hot-revocation"
credit_search_code="$(api_status credit POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"D4_ALPHA_RISK_SECRET\"}")"
if [[ "$credit_search_code" == "200" ]]; then
  "$py" -c '
import json,sys
items = json.load(open(sys.argv[1])).get("items", [])
assert not any("D4_ALPHA_RISK_SECRET" in it.get("content","") for it in items), items
' "$tmp_dir/status.body"
elif [[ "$credit_search_code" != "403" ]]; then
  fail "unexpected credit search status after revocation: ${credit_search_code}"
fi
printf 'Verified ACL-only hot-revocation updated permissions with 0 file re-downloads and immediate 403/empty search.\n'

step "6/6 Verifying external_group_mapping (non-destructive manual ACL coexistence + delete revocation), cross-tenant 404, and audit chain"
mapped_folder_id="$(api_json owner POST "/knowledge-bases/${kb_id}/folders" '{"name":"Mapped External Folder"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# Pre-create manual admin folder ACL for u-d4-manual (editor).
api_json owner POST "/folders/${mapped_folder_id}/acl" '{"user_id":"u-d4-manual","role":"editor"}' >/dev/null

group_conn_id="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" "{
    \"name\":\"HIS Folder Group Mapper\",
    \"type\":\"his_emr_mock\",
    \"enabled\":true,
    \"syncIntervalSeconds\":3600,
    \"config\":{
      \"targetFolderId\":\"${mapped_folder_id}\",
      \"aclMode\":\"external_group_mapping\",
      \"pluginConfig\":{\"feed\":\"folder_groups\"},
      \"aclMapping\":{
        \"defaultRole\":\"viewer\",
        \"rules\":[
          {\"externalKey\":\"ext-dept-risk\",\"principalType\":\"department\",\"principalId\":\"${risk_dept_id}\",\"role\":\"viewer\"}
        ]
      }
    }
  }" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

group_run="$(trigger_and_wait owner "$group_conn_id")"
printf '%s' "$group_run" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsCreated"] == 1, r
'

# Folder ACL must contain BOTH manual u-d4-manual (editor) AND connector-managed risk_dept_id (viewer).
api_json owner GET "/folders/${mapped_folder_id}/acl" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
pairs = {(it.get("principalType","user"), it.get("principalId") or it.get("userId"), it.get("role")) for it in items}
assert ("user", "u-d4-manual", "editor") in pairs, pairs
assert ("department", sys.argv[1], "viewer") in pairs, pairs
' "$risk_dept_id"

api_json owner GET "/connectors/${group_conn_id}/permissions" | "$py" -c '
import json,sys
p = json.load(sys.stdin)
grants = p.get("managedFolderGrants") or []
assert any(g["principalType"] == "department" and g["principalId"] == sys.argv[1] and g["role"] == "viewer" for g in grants), grants
' "$risk_dept_id"

# Deleting connector revokes ONLY connector-managed grant; manual u-d4-manual grant stays intact!
api_json owner DELETE "/connectors/${group_conn_id}" >/dev/null
api_json owner GET "/folders/${mapped_folder_id}/acl" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
pairs = {(it.get("principalType","user"), it.get("principalId") or it.get("userId"), it.get("role")) for it in items}
assert ("user", "u-d4-manual", "editor") in pairs, f"manual grant lost: {pairs}"
assert ("department", sys.argv[1], "viewer") not in pairs, f"managed grant not revoked: {pairs}"
' "$risk_dept_id"

# Cross-tenant negative checks (404) + audit chain verify + connector_acl_synced event + 0 RLS violations.
[[ "$(api_status other GET "/connectors/${item_conn_id}/permissions")" == "404" ]] || fail "cross-tenant connector permissions should be 404"
[[ "$(api_status other GET "/documents/${risk_doc_id}/content")" == "404" ]] || fail "cross-tenant document content should be 404"

api_json owner POST "/audit/verify" | "$py" -c '
import json,sys
v = json.load(sys.stdin)
assert v["valid"] is True and v["checkedCount"] > 0 and v["legacyCount"] == 0, v
'
api_json owner GET "/audit?action=connector_acl_synced&limit=10" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 2, f"expected >=2 connector_acl_synced audit events, got {len(items)}"
'

rls_violations="$(psql_exec "SELECT COUNT(*) FROM rls_shadow_violations")"
[[ "$rls_violations" == "0" ]] || fail "rls_shadow_violations=${rls_violations}, want 0"

printf '\nD4 acceptance PASSED: external HTTP plugin (connector-plugin/v1) + 76-table strict RLS + source_item_acl (child dept, SCIM group, KB viewer non-bypass, fail-closed unmapped, owner governance) + ACL-only 0-redownload hot-revocation + external_group_mapping (manual grant preserved & delete revocation) + valid audit chain verified.\n'
