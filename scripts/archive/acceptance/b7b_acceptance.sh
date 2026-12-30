#!/usr/bin/env bash
# B7b Financial/Enterprise Connector Breadth live acceptance against an isolated
# PostgreSQL + Redis + MinIO + Docreader + Mock Enterprise DMS / WebDAV / HTTP
# Manifest + Worker + API stack under TENANT_RLS_MODE=enforce.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  printf 'B7b acceptance failed: python3 or python is required\n' >&2
  exit 1
fi

project="rag-acc-b7b-$$"
api_port="${B7B_API_PORT:-18089}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir=".tmp-b7b-acc-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b7b-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b7b-app-pass"
rls_maint_pass="b7b-maint-pass"
s3_ak="${MINIO_ROOT_USER:-rag-local}"
s3_sk="${MINIO_ROOT_PASSWORD:-change-me-local-only}"

# Reuse already-built local docreader Python image when present to avoid extra pulls.
mock_image="${B7B_MOCK_IMAGE:-}"
docreader_override=""
if [[ -z "$mock_image" ]]; then
  if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
    mock_image="docker-compose-docreader:latest"
    docreader_override="    image: docker-compose-docreader:latest"
  else
    mock_image="python:3.12-slim@sha256:d348349087e79cfc52b4a3eda389c62ff9cee8f71f01cafb9e0f4e3e7eb70c14"
  fi
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B7B_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B7B_APP_IMAGE}"
  build_flag=""
fi

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B7b acceptance failed: %s\n' "$*" >&2; exit 1; }

# Single lightweight multi-port mock server hosting:
#   :8091 -> Enterprise DMS (Weaver Ecology OA preset: 2-page cursor + X-API-Key + explicit deleted)
#   :8092 -> WebDAV (RFC 4918 nested directories + Basic Auth + ETag + cycle link + exclude)
#   :8093 -> HTTP Manifest (zero-regression check)
read -r -d '' mock_sources_code <<'PY' || true
import base64, json, threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs

STATE = {
    "dms_deleted": set(),
    "dav_deleted": set(),
}
LOCK = threading.Lock()

class DMSHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass
    def do_POST(self):
        if self.path == "/__control/delete/oa-2":
            with LOCK:
                STATE["dms_deleted"].add("oa-2")
            self.send_response(200); self.end_headers(); return
        self.send_response(404); self.end_headers()
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200); self.end_headers(); self.wfile.write(b"ok"); return
        if self.headers.get("X-API-Key") != "oa-live-secret":
            self.send_response(401); self.end_headers(); return
        u = urlparse(self.path)
        q = parse_qs(u.query)
        with LOCK:
            deleted = set(STATE["dms_deleted"])
        if u.path == "/api/doc/list":
            cursor = (q.get("cursor") or [""])[0]
            if cursor == "":
                payload = {
                    "data": {
                        "nextCursor": "page-2",
                        "hasMore": True,
                        "records": [
                            {"docId": "oa-1", "fileName": "oa-policy-1.md", "modifyTime": "2026-12-01T00:00:00Z", "deleted": "oa-1" in deleted},
                        ],
                    }
                }
            else:
                payload = {
                    "data": {
                        "nextCursor": "",
                        "hasMore": False,
                        "records": [
                            {"docId": "oa-2", "fileName": "oa-policy-2.txt", "modifyTime": "2026-12-02T00:00:00Z", "deleted": "oa-2" in deleted},
                        ],
                    }
                }
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(json.dumps(payload).encode()); return
        if u.path == "/api/doc/download/oa-1":
            self.send_response(200); self.send_header("Content-Type", "text/markdown"); self.end_headers()
            self.wfile.write(b"# Weaver OA Policy 1\nCompliance clause alpha."); return
        if u.path == "/api/doc/download/oa-2":
            self.send_response(200); self.send_header("Content-Type", "text/plain"); self.end_headers()
            self.wfile.write(b"Weaver OA Policy 2 content beta."); return
        self.send_response(404); self.end_headers()

WANT_DAV_AUTH = "Basic " + base64.b64encode(b"davbot:davsecret").decode()

class DAVHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass
    def do_POST(self):
        if self.path == "/__control/delete/nested":
            with LOCK:
                STATE["dav_deleted"].add("nested")
            self.send_response(200); self.end_headers(); return
        self.send_response(404); self.end_headers()
    def do_PROPFIND(self):
        if self.headers.get("Authorization") != WANT_DAV_AUTH:
            self.send_response(401); self.end_headers(); return
        depth = self.headers.get("Depth", "1")
        with LOCK:
            nested_deleted = "nested" in STATE["dav_deleted"]
        if self.path in ("/dav", "/dav/"):
            if depth == "0":
                xml = '<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response></d:multistatus>'
            else:
                xml = '''<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/root.txt</d:href><d:propstat><d:prop><d:getetag>"dav-e1"</d:getetag><d:getlastmodified>Mon, 01 Dec 2026 00:00:00 GMT</d:getlastmodified><d:getcontentlength>32</d:getcontentlength></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/ignored.bin</d:href><d:propstat><d:prop><d:getetag>"dav-e9"</d:getetag><d:getcontentlength>10</d:getcontentlength></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/trash/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>'''
            self.send_response(207); self.send_header("Content-Type", "application/xml"); self.end_headers()
            self.wfile.write(xml.encode()); return
        if self.path in ("/dav/sub", "/dav/sub/"):
            nested_xml = '' if nested_deleted else '<d:response><d:href>/dav/sub/nested.md</d:href><d:propstat><d:prop><d:getetag>"dav-e2"</d:getetag><d:getlastmodified>Tue, 02 Dec 2026 00:00:00 GMT</d:getlastmodified><d:getcontentlength>28</d:getcontentlength></d:prop></d:propstat></d:response>'
            xml = f'''<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/dav/sub/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  {nested_xml}
</d:multistatus>'''
            self.send_response(207); self.send_header("Content-Type", "application/xml"); self.end_headers()
            self.wfile.write(xml.encode()); return
        self.send_response(404); self.end_headers()
    def do_GET(self):
        if self.headers.get("Authorization") != WANT_DAV_AUTH:
            self.send_response(401); self.end_headers(); return
        if self.path == "/dav/root.txt":
            self.send_response(200); self.send_header("Content-Type", "text/plain"); self.end_headers()
            self.wfile.write(b"WebDAV root compliance note."); return
        if self.path == "/dav/sub/nested.md":
            self.send_response(200); self.send_header("Content-Type", "text/markdown"); self.end_headers()
            self.wfile.write(b"# WebDAV Nested Spec\nVault OK."); return
        self.send_response(404); self.end_headers()

class ManifestHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass
    def do_GET(self):
        if self.path == "/manifest.json":
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(json.dumps({"items": [{"id": "hm-1", "url": "http://mock-sources:8093/doc.txt", "path": "doc.txt", "version": "v1"}]}).encode()); return
        if self.path == "/doc.txt":
            self.send_response(200); self.send_header("Content-Type", "text/plain"); self.end_headers()
            self.wfile.write(b"HTTP manifest zero-regression document."); return
        self.send_response(404); self.end_headers()

threads = [
    threading.Thread(target=HTTPServer(("0.0.0.0", 8091), DMSHandler).serve_forever, daemon=True),
    threading.Thread(target=HTTPServer(("0.0.0.0", 8092), DAVHandler).serve_forever, daemon=True),
    threading.Thread(target=HTTPServer(("0.0.0.0", 8093), ManifestHandler).serve_forever, daemon=True),
]
for t in threads:
    t.start()
for t in threads:
    t.join()
PY
mock_sources_b64="$(printf '%s' "$mock_sources_code" | "$py" -c 'import base64,sys; print(base64.b64encode(sys.stdin.buffer.read()).decode())')"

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
  mock-sources:
    image: ${mock_image}
    command: ["python3", "-c", "import base64; exec(base64.b64decode('${mock_sources_b64}').decode())"]
    networks:
      - backend
  api:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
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
      mock-sources:
        condition: service_started
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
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
  worker:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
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
      mock-sources:
        condition: service_started
    environment:
      APP_ENV: development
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
  migrate:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
${app_image_override}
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
    printf '\n-- B7b acceptance failed; recent api/worker logs --\n' >&2
    dc logs --tail=60 api worker >&2 || true
  fi
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
  exit "$rc"
}
trap cleanup EXIT

# Pure Python stdlib S3 SigV4 helper run inside mock-sources to manipulate real MinIO bucket b7b-archive.
s3_op() {
  local op="$1" key="${2:-}" body="${3:-}"
  dc exec -T mock-sources python3 - "$op" "$key" "$body" "$s3_ak" "$s3_sk" <<'PY'
import datetime, hashlib, hmac, sys, urllib.request, urllib.error
op, key, body_str, access_key, secret_key = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5]
region, service = "us-east-1", "s3"
host = "minio:9000"
bucket = "b7b-archive"

def sign(k, msg):
    return hmac.new(k, msg.encode("utf-8"), hashlib.sha256).digest()

def s3_req(method, path, payload=b""):
    now = datetime.datetime.now(datetime.timezone.utc)
    amz_date = now.strftime("%Y%m%dT%H%M%SZ")
    date_stamp = now.strftime("%Y%m%d")
    payload_hash = hashlib.sha256(payload).hexdigest()
    canonical_headers = f"host:{host}\nx-amz-content-sha256:{payload_hash}\nx-amz-date:{amz_date}\n"
    signed_headers = "host;x-amz-content-sha256;x-amz-date"
    canonical_request = "\n".join([method, path, "", canonical_headers, signed_headers, payload_hash])
    scope = f"{date_stamp}/{region}/{service}/aws4_request"
    string_to_sign = "\n".join(["AWS4-HMAC-SHA256", amz_date, scope, hashlib.sha256(canonical_request.encode()).hexdigest()])
    k_date = sign(("AWS4" + secret_key).encode(), date_stamp)
    k_region = sign(k_date, region)
    k_service = sign(k_region, service)
    k_signing = sign(k_service, "aws4_request")
    sig = hmac.new(k_signing, string_to_sign.encode(), hashlib.sha256).hexdigest()
    auth = f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, SignedHeaders={signed_headers}, Signature={sig}"
    req = urllib.request.Request(f"http://{host}{path}", data=payload if method == "PUT" else None, method=method)
    req.add_header("x-amz-content-sha256", payload_hash)
    req.add_header("x-amz-date", amz_date)
    req.add_header("Authorization", auth)
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status
    except urllib.error.HTTPError as e:
        if method == "PUT" and path == f"/{bucket}" and e.code == 409:
            return 200
        raise

if op == "create_bucket":
    s3_req("PUT", f"/{bucket}")
elif op == "put":
    s3_req("PUT", f"/{bucket}/{key}", body_str.encode("utf-8"))
elif op == "delete":
    s3_req("DELETE", f"/{bucket}/{key}")
else:
    raise SystemExit(f"unknown op {op}")
PY
}

step "Starting isolated PostgreSQL, Redis, MinIO, Docreader, and mock source servers"
dc up -d postgres redis minio docreader mock-sources

for i in $(seq 1 60); do
  if dc exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "postgres did not become ready"
  sleep 1
done

step "Running migrations, seed, and RLS role + tenant setup"
dc run --rm --no-deps $build_flag migrate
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
  ('tenant-b7b-a', 'Finance A', NOW()),
  ('tenant-b7b-b', 'Finance B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-b7b-owner', 'owner@b7ba.test', 'Owner A', NOW()),
  ('u-b7b-viewer', 'viewer@b7ba.test', 'Viewer A', NOW()),
  ('u-b7b-other', 'owner@b7bb.test', 'Owner B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-b7b-a', 'u-b7b-owner', 'owner', NOW()),
  ('tenant-b7b-a', 'u-b7b-viewer', 'viewer', NOW()),
  ('tenant-b7b-b', 'u-b7b-other', 'owner', NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

step "Starting isolated API and worker (TENANT_RLS_MODE=enforce)"
dc up -d api worker

for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "api did not become healthy"
  sleep 1
done

# Wait for mock-sources readiness.
for i in $(seq 1 30); do
  if dc exec -T mock-sources python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:8091/healthz", timeout=2)' >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 30 ]] && fail "mock-sources did not become ready"
  sleep 1
done

step "Seeding real MinIO bucket b7b-archive with supported, excluded, and unsupported objects"
s3_op create_bucket
s3_op put "policies/aml.md" "# AML Policy v1\nCustomer due diligence requirements."
s3_op put "policies/kyc.txt" "KYC verification guidelines v1."
s3_op put "policies/tmp/scratch.md" "Should be excluded by excludePrefixes."
s3_op put "policies/archive.bin" "Should be skipped as unsupported file."

api_hdrs() {
  local who="$1"
  case "$who" in
    owner)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b7b-a" "X-Dev-User-ID: u-b7b-owner" ;;
    viewer) printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b7b-a" "X-Dev-User-ID: u-b7b-viewer" ;;
    other)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b7b-b" "X-Dev-User-ID: u-b7b-other" ;;
    *) fail "unknown actor ${who}" ;;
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
  local who="$1" method="$2" path="$3"
  local h1 h2
  { read -r h1; read -r h2; } < <(api_hdrs "$who")
  curl -s -o "$tmp_dir/status.body" -w '%{http_code}' -X "$method" "${base}${path}" -H "$h1" -H "$h2"
}

wait_run() {
  local who="$1" conn_id="$2" run_id="$3"
  for _ in $(seq 1 60); do
    local res
    res="$(api_json "$who" GET "/connectors/${conn_id}/runs?limit=5")"
    local status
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

step "Creating KB and target folder for B7b acceptance"
kb_id="$(api_json owner POST "/knowledge-bases" '{"name":"B7b Financial Connectors KB","description":"acceptance"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

folder_id="$(api_json owner POST "/knowledge-bases/${kb_id}/folders" '{"name":"Regulatory Archive"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

step "1/4 Testing S3 connector against real MinIO (encrypted credentials, targetFolderId, incremental, B32 Legal Hold tombstone)"
s3_resp="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" "{
    \"name\":\"MinIO Regulatory Archive\",
    \"type\":\"s3\",
    \"enabled\":true,
    \"syncIntervalSeconds\":3600,
    \"config\":{
      \"targetFolderId\":\"${folder_id}\",
      \"s3\":{
        \"endpoint\":\"http://minio:9000\",
        \"region\":\"us-east-1\",
        \"bucket\":\"b7b-archive\",
        \"prefix\":\"policies/\",
        \"useTls\":false,
        \"forcePathStyle\":true,
        \"excludePrefixes\":[\"policies/tmp/\"],
        \"skipUnsupportedFiles\":true
      }
    },
    \"credential\":{\"type\":\"s3_static\",\"accessKey\":\"${s3_ak}\",\"secretKey\":\"${s3_sk}\"}
  }")"

s3_id="$(printf '%s' "$s3_resp" | "$py" -c '
import json,sys
d = json.load(sys.stdin)
assert d["type"] == "s3", d
assert d["hasCredential"] is True, d
assert sys.argv[1] not in json.dumps(d), "secret leaked in API response"
assert d["config"]["targetFolderId"], d
print(d["id"])
' "$s3_sk")"

cred_ref="$(dc exec -T postgres psql -t -A -U "$pg_user" -d "$pg_db" -c "SELECT credential_ref FROM connectors WHERE id = '${s3_id}';" | tr -d '\r')"
[[ "$cred_ref" == v2:* ]] || fail "S3 credential_ref is not encrypted v2 envelope: ${cred_ref}"
[[ "$cred_ref" != *"$s3_sk"* ]] || fail "S3 credential_ref leaked plaintext secret"

s3_test="$(api_json owner POST "/connectors/${s3_id}/test")"
printf '%s' "$s3_test" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["ok"] is True and r["sampleCount"] >= 2, r
'

# Sync 1: creates 2 documents in targetFolderId.
s3_run1="$(trigger_and_wait owner "$s3_id")"
printf '%s' "$s3_run1" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsCreated"] == 2 and r["itemsFailed"] == 0, r
'

# Verify synced docs landed in targetFolderId.
docs_json="$(api_json owner GET "/knowledge-bases/${kb_id}/documents?folderId=${folder_id}")"
aml_doc_id="$(printf '%s' "$docs_json" | "$py" -c '
import json,sys
items = json.load(sys.stdin)["items"]
assert len(items) == 2, items
for it in items:
    doc = it["document"]
    assert doc["folderId"] == sys.argv[1], doc
    if doc["filename"] == "aml.md":
        print(doc["id"])
' "$folder_id")"
[[ -n "$aml_doc_id" ]] || fail "aml.md not found in target folder"

# Sync 2: incremental no-op skip.
s3_run2="$(trigger_and_wait owner "$s3_id")"
printf '%s' "$s3_run2" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsSkipped"] == 2 and r["itemsCreated"] == 0 and r["itemsUpdated"] == 0, r
'

# Update aml.md -> Sync 3 updates 1, skips 1.
s3_op put "policies/aml.md" "# AML Policy v2\nUpdated enhanced due diligence clause."
s3_run3="$(trigger_and_wait owner "$s3_id")"
printf '%s' "$s3_run3" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "SUCCEEDED" and r["itemsUpdated"] == 1 and r["itemsSkipped"] == 1, r
'

# Place B32 Legal Hold on aml.md, delete BOTH aml.md and kyc.txt in MinIO, sync -> PARTIAL (1 deleted, 1 held).
api_json owner POST "/legal-holds" "{\"name\":\"B7b AML Audit Hold\",\"caseNumber\":\"CASE-B7B-01\",\"scopeType\":\"document\",\"scopeId\":\"${aml_doc_id}\",\"reason\":\"regulatory audit\"}" >/dev/null
s3_op delete "policies/aml.md"
s3_op delete "policies/kyc.txt"
s3_run4="$(trigger_and_wait owner "$s3_id")"
printf '%s' "$s3_run4" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
assert r["status"] == "PARTIAL", r
assert r["itemsDeleted"] == 1 and r["itemsFailed"] == 1, r
assert "legal_hold_active" in (r.get("errorSummary") or ""), r
'

# Confirm aml.md is still active (only 1 active doc left in folder), then re-upload kyc.txt to restore.
api_json owner GET "/knowledge-bases/${kb_id}/documents?folderId=${folder_id}" \
  | "$py" -c '
import json,sys
items = json.load(sys.stdin)["items"]
assert len(items) == 1 and items[0]["document"]["id"] == sys.argv[1], items
' "$aml_doc_id"

s3_op put "policies/kyc.txt" "KYC verification guidelines v2 restored."
s3_run5="$(trigger_and_wait owner "$s3_id")"
printf '%s' "$s3_run5" | "$py" -c '
import json,sys
r = json.load(sys.stdin)
# aml.md is still missing & held (1 failed), while kyc.txt is restored (1 updated).
assert r["status"] == "PARTIAL" and r["itemsUpdated"] == 1 and r["itemsFailed"] == 1, r
'

step "2/4 Testing Enterprise DMS connector (Weaver OA preset, 2-page cursor, X-API-Key, explicit deleted)"
dms_id="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" '{
    "name":"Weaver Ecology OA",
    "type":"enterprise_dms",
    "enabled":true,
    "syncIntervalSeconds":1800,
    "config":{
      "enterpriseDms":{
        "preset":"weaver_oa",
        "baseUrl":"http://mock-sources:8091",
        "listPath":"/api/doc/list",
        "downloadUrlTemplate":"/api/doc/download/{id}"
      }
    },
    "credential":{"type":"header","headerName":"X-API-Key","token":"oa-live-secret"}
  }' | "$py" -c 'import json,sys; d=json.load(sys.stdin); assert d["type"]=="enterprise_dms" and d["hasCredential"]; print(d["id"])')"

api_json owner POST "/connectors/${dms_id}/test" \
  | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["ok"] is True and r["sampleCount"] >= 1, r'

dms_run1="$(trigger_and_wait owner "$dms_id")"
printf '%s' "$dms_run1" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsCreated"]==2, r'

dms_run2="$(trigger_and_wait owner "$dms_id")"
printf '%s' "$dms_run2" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsSkipped"]==2, r'

dc exec -T mock-sources python3 -c 'import urllib.request; urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:8091/__control/delete/oa-2", method="POST"), timeout=5)'
dms_run3="$(trigger_and_wait owner "$dms_id")"
printf '%s' "$dms_run3" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsDeleted"]==1 and r["itemsSkipped"]==1, r'

step "3/4 Testing WebDAV connector (RFC 4918 nested BFS, Basic Auth, ETag skip, delete tombstone)"
dav_id="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" '{
    "name":"Xinchuang WebDAV Drive",
    "type":"webdav",
    "enabled":true,
    "syncIntervalSeconds":1800,
    "config":{
      "webdav":{
        "baseUrl":"http://mock-sources:8092",
        "rootPath":"/dav/",
        "maxDepth":4,
        "excludePrefixes":["trash/"],
        "skipUnsupportedFiles":true
      }
    },
    "credential":{"type":"basic","username":"davbot","password":"davsecret"}
  }' | "$py" -c 'import json,sys; d=json.load(sys.stdin); assert d["type"]=="webdav" and d["hasCredential"]; print(d["id"])')"

api_json owner POST "/connectors/${dav_id}/test" \
  | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["ok"] is True, r'

dav_run1="$(trigger_and_wait owner "$dav_id")"
printf '%s' "$dav_run1" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsCreated"]==2, r'

dav_run2="$(trigger_and_wait owner "$dav_id")"
printf '%s' "$dav_run2" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsSkipped"]==2, r'

dc exec -T mock-sources python3 -c 'import urllib.request; urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:8092/__control/delete/nested", method="POST"), timeout=5)'
dav_run3="$(trigger_and_wait owner "$dav_id")"
printf '%s' "$dav_run3" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsDeleted"]==1 and r["itemsSkipped"]==1, r'

step "4/4 Testing http_manifest zero-regression, RBAC/tenant isolation, and RLS audit"
hm_id="$(api_json owner POST "/knowledge-bases/${kb_id}/connectors" \
  '{"name":"HTTP Manifest Regression","type":"http_manifest","enabled":true,"config":{"manifestUrl":"http://mock-sources:8093/manifest.json"}}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

api_json owner POST "/connectors/${hm_id}/test" \
  | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["ok"] is True and r["sampleCount"]==1, r'

hm_run1="$(trigger_and_wait owner "$hm_id")"
printf '%s' "$hm_run1" | "$py" -c 'import json,sys; r=json.load(sys.stdin); assert r["status"]=="SUCCEEDED" and r["itemsCreated"]==1, r'

viewer_code="$(api_status viewer POST "/connectors/${s3_id}/test")"
[[ "$viewer_code" == "403" ]] || fail "viewer POST /connectors/:id/test returned ${viewer_code}, want 403"
printf 'verified viewer POST /connectors/:id/test -> 403\n'

other_code="$(api_status other POST "/connectors/${s3_id}/test")"
[[ "$other_code" == "404" ]] || fail "cross-tenant POST /connectors/:id/test returned ${other_code}, want 404"
printf 'verified cross-tenant POST /connectors/:id/test -> 404\n'

rls_violations="$(dc exec -T postgres psql -t -A -U "$pg_user" -d "$pg_db" -c "SELECT COUNT(*) FROM rls_shadow_violations;" | tr -d '\r')"
[[ "$rls_violations" == "0" ]] || fail "rls_shadow_violations=${rls_violations}, want 0"
printf 'verified rls_shadow_violations=0\n'

printf '\nB7b acceptance PASSED: S3 (MinIO + targetFolderId + B32 Legal Hold tombstone), Enterprise DMS (Weaver OA 2-page cursor + X-API-Key + explicit deleted), WebDAV (RFC 4918 BFS + Basic Auth + ETag), http_manifest zero-regression, RBAC/RLS verified.\n'
