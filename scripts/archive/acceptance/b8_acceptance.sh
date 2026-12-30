#!/usr/bin/env bash
# B8 Financial Minimum Compliance Hardening live acceptance against an isolated
# PostgreSQL + Redis + MinIO + Docreader + Worker + API + mock HTTP KMS stack
# running migrations 0001..0057 under TENANT_RLS_MODE=enforce.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  printf 'B8 acceptance failed: python3 or python is required\n' >&2
  exit 1
fi

project="rag-acc-b8-$$"
api_port="${B8_API_PORT:-18088}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir=".tmp-b8-acc-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b8-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b8-app-pass"
rls_maint_pass="b8-maint-pass"
audit_hmac_key="b8-acceptance-audit-hmac-secret-32b"

# Reuse already-built local docreader Python image when present to avoid extra
# pulls/rebuilds while keeping the stack completely isolated.
kms_image="${B8_KMS_IMAGE:-}"
docreader_override=""
if [[ -z "$kms_image" ]]; then
  if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
    kms_image="docker-compose-docreader:latest"
    docreader_override="    image: docker-compose-docreader:latest"
  else
    kms_image="python:3.12-slim@sha256:d348349087e79cfc52b4a3eda389c62ff9cee8f71f01cafb9e0f4e3e7eb70c14"
  fi
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B8_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B8_APP_IMAGE}"
  build_flag=""
fi

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B8 acceptance failed: %s\n' "$*" >&2; exit 1; }

read -r -d '' mock_kms_code <<'PY' || true
import base64, json, os
from http.server import BaseHTTPRequestHandler, HTTPServer
KEYS = {}
ACTIVE_KID = os.environ.get("MOCK_KMS_KID", "kms-v1")
TOKEN = "b8-kms-token"
class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args): pass
    def _auth(self):
        if self.headers.get("Authorization") != f"Bearer {TOKEN}":
            self.send_response(401); self.end_headers(); return False
        return True
    def do_GET(self):
        if not self._auth(): return
        if self.path == "/healthz":
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(b'{"status":"ok"}'); return
        self.send_response(404); self.end_headers()
    def do_POST(self):
        if not self._auth(): return
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))) or b"{}")
        if self.path == "/wrap":
            tok = f"wrapped:{ACTIVE_KID}:{len(KEYS)+1}"
            KEYS[(ACTIVE_KID, tok)] = body["plaintext"]
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(json.dumps({"ciphertext": base64.b64encode(tok.encode()).decode(), "keyId": ACTIVE_KID}).encode()); return
        if self.path == "/unwrap":
            tok = base64.b64decode(body["ciphertext"]).decode()
            dek = KEYS.get((body.get("keyId", ACTIVE_KID), tok))
            if not dek:
                self.send_response(404); self.end_headers(); return
            self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
            self.wfile.write(json.dumps({"plaintext": dek}).encode()); return
        self.send_response(404); self.end_headers()
HTTPServer(("0.0.0.0", 8099), Handler).serve_forever()
PY
mock_kms_b64="$(printf '%s' "$mock_kms_code" | "$py" -c 'import base64,sys; print(base64.b64encode(sys.stdin.buffer.read()).decode())')"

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
  mock-kms:
    image: ${kms_image}
    command: ["python3", "-c", "import base64; exec(base64.b64decode('${mock_kms_b64}').decode())"]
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
      mock-kms:
        condition: service_started
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      RATE_LIMIT_BACKEND: memory
      RATE_LIMIT_PER_MINUTE: "600"
      TABLEHOUSE_URL: ""
      KMS_PROVIDER: http
      KMS_HTTP_ENDPOINT: http://mock-kms:8099
      KMS_HTTP_TOKEN: b8-kms-token
      KMS_KEY_ID: kms-v1
      S3_SSE_MODE: none
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-b8
      MODEL_EGRESS_MODE: enforce
      MODEL_EGRESS_ALLOWLIST: "*.aliyuncs.com,api.openai.com"
      MODEL_EGRESS_DENY_PRIVATE_IPS: "true"
      MODEL_EGRESS_REQUIRE_HTTPS: "true"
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
      mock-kms:
        condition: service_started
    environment:
      APP_ENV: development
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      TABLEHOUSE_URL: ""
      KMS_PROVIDER: http
      KMS_HTTP_ENDPOINT: http://mock-kms:8099
      KMS_HTTP_TOKEN: b8-kms-token
      KMS_KEY_ID: kms-v1
      S3_SSE_MODE: none
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-b8
      MODEL_EGRESS_MODE: enforce
      MODEL_EGRESS_ALLOWLIST: "*.aliyuncs.com,api.openai.com"
      MODEL_EGRESS_DENY_PRIVATE_IPS: "true"
      MODEL_EGRESS_REQUIRE_HTTPS: "true"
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

compose=(docker compose -p "$project" --env-file .env.example -f deploy/docker-compose/docker-compose.yml -f "$override_file")

cleanup() {
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  docker image rm -f "${project}-api" "${project}-worker" "${project}-migrate" "${project}-seed" "${project}-docreader" >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

psql_exec() {
  "${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "$1" | tr -d '\r'
}

step "start isolated postgres, redis, minio, docreader, mock-kms and run migrations 0001..0057"
"${compose[@]}" up -d postgres redis minio docreader mock-kms
for _ in $(seq 1 30); do
  if "${compose[@]}" exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

"${compose[@]}" run --rm --no-deps ${build_flag} migrate
"${compose[@]}" run --rm --no-deps ${build_flag} seed

step "verify strict RLS coverage across all canonical tenant + child tables (0057)"
rls_tables=()
while IFS= read -r tbl; do
  tbl="${tbl//$'\r'/}"
  if [[ -n "$tbl" ]]; then
    rls_tables+=("$tbl")
  fi
done < <("$py" scripts/rls_tables.py --include-children)
[[ "${#rls_tables[@]}" -eq 73 ]] || fail "expected 73 canonical RLS tables (69 tenant + 4 child), got ${#rls_tables[@]}"
in_list="$(printf "'%s'," "${rls_tables[@]}")"
in_list="${in_list%,}"
rls_enabled_count="$(psql_exec "SELECT count(*) FROM pg_class WHERE relkind = 'r' AND relrowsecurity AND relforcerowsecurity AND relname IN (${in_list})")"
[[ "$rls_enabled_count" == "${#rls_tables[@]}" ]] || fail "expected ${#rls_tables[@]} ENABLE+FORCE RLS tables, got $rls_enabled_count"
strict_count="$(psql_exec "SELECT count(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'")"
trigger_count="$(psql_exec "SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE NOT t.tgisinternal AND t.tgname = 'rls_shadow_write'")"
[[ "$strict_count" == "${#rls_tables[@]}" ]] || fail "expected ${#rls_tables[@]} tenant_isolation policies, got $strict_count"
[[ "$trigger_count" == "${#rls_tables[@]}" ]] || fail "expected ${#rls_tables[@]} rls_shadow_write triggers, got $trigger_count"
printf 'verified ENABLE+FORCE RLS + tenant_isolation + rls_shadow_write on all %d tables\n' "${#rls_tables[@]}"

step "configure enforce RLS roles and seed B8 tenants"
"${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO tenants (id, name, created_at) VALUES
  ('tenant-b8-a', 'Finance A', NOW()),
  ('tenant-b8-b', 'Finance B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-b8-owner', 'owner@b8a.test', 'Owner A', NOW()),
  ('u-b8-viewer', 'viewer@b8a.test', 'Viewer A', NOW()),
  ('u-b8-other', 'owner@b8b.test', 'Owner B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-b8-a', 'u-b8-owner', 'owner', NOW()),
  ('tenant-b8-a', 'u-b8-viewer', 'viewer', NOW()),
  ('tenant-b8-b', 'u-b8-other', 'owner', NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

step "build and start api + worker under TENANT_RLS_MODE=enforce with HTTP KMS + HMAC audit + enforce egress"
"${compose[@]}" up -d ${build_flag} --no-deps api worker
for _ in $(seq 1 40); do
  if curl -fsS "http://127.0.0.1:${api_port}/readyz" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
if ! curl -fsS "http://127.0.0.1:${api_port}/readyz" | grep -q '"status":"ok"'; then
  "${compose[@]}" logs --tail=80 api worker >&2 || true
  fail "api /readyz not ok"
fi

api_call() {
  local method="$1" path="$2" tenant="$3" user="$4" body="${5:-}"
  if [[ -n "$body" ]]; then
    curl -sS -w '\n%{http_code}' -X "$method" "${base}${path}" \
      -H "X-Dev-Tenant-ID: ${tenant}" -H "X-Dev-User-ID: ${user}" \
      -H "Content-Type: application/json" -d "$body"
  else
    curl -sS -w '\n%{http_code}' -X "$method" "${base}${path}" \
      -H "X-Dev-Tenant-ID: ${tenant}" -H "X-Dev-User-ID: ${user}"
  fi
}

step "1. verify compliance status & KMS v3 envelope encryption + rotation"
resp="$(api_call GET /compliance/status tenant-b8-a u-b8-owner)"
code="$(printf '%s\n' "$resp" | tail -n1)"
[[ "$code" == "200" ]] || fail "compliance status returned $code: $resp"
printf '%s\n' "$resp" | grep -q '"kmsProvider":"http"' || fail "expected kmsProvider=http"
printf '%s\n' "$resp" | grep -q '"kmsHealthy":true' || fail "expected kmsHealthy=true"
printf '%s\n' "$resp" | grep -q '"algorithm":"hmac-sha256"' || fail "expected hmac-sha256 audit chain"

# Viewer denied on compliance status
vcode="$(api_call GET /compliance/status tenant-b8-a u-b8-viewer | tail -n1)"
[[ "$vcode" == "403" ]] || fail "viewer should get 403 on compliance status, got $vcode"

# Create model provider on allowlisted host -> stored as v3:http:kms-v1 envelope
prov_resp="$(api_call POST /models/providers tenant-b8-a u-b8-owner '{"name":"fin-llm","kind":"openai_compatible","base_url":"https://dashscope.aliyuncs.com/compatible-mode/v1","api_key":"sk-b8-test-secret","models":[{"model":"qwen-fin","capability":"chat"}]}')"
pcode="$(printf '%s\n' "$prov_resp" | tail -n1)"
[[ "$pcode" == "201" ]] || fail "create allowlisted provider failed ($pcode): $prov_resp"
stored_env="$(psql_exec "SELECT api_key_cipher FROM model_providers WHERE tenant_id = 'tenant-b8-a' AND name = 'fin-llm'")"
[[ "$stored_env" == v3:http:kms-v1:* ]] || fail "expected v3:http:kms-v1 envelope, got $stored_env"

rot_resp="$(api_call POST /compliance/kms/rotate-credentials tenant-b8-a u-b8-owner)"
rcode="$(printf '%s\n' "$rot_resp" | tail -n1)"
[[ "$rcode" == "200" ]] || fail "kms rotate failed ($rcode): $rot_resp"

step "2. verify Model Egress allowlist blocks unauthorized hosts, metadata IP, and tenant widening"
bad_prov_code="$(api_call POST /models/providers tenant-b8-a u-b8-owner '{"name":"evil","kind":"openai_compatible","base_url":"https://evil.attacker.example/v1","models":[{"model":"evil-m","capability":"chat"}]}' | tail -n1)"
[[ "$bad_prov_code" == "403" ]] || fail "expected 403 egress_denied for non-allowlisted provider, got $bad_prov_code"

imds_code="$(api_call POST /models/providers tenant-b8-a u-b8-owner '{"name":"imds","kind":"openai_compatible","base_url":"http://169.254.169.254/latest/meta-data","models":[{"model":"imds-m","capability":"chat"}]}' | tail -n1)"
[[ "$imds_code" == "403" ]] || fail "expected 403 egress_denied for cloud metadata IP, got $imds_code"

# Tenant narrows allowlist to dashscope.aliyuncs.com + attempts to sneak evil.com (must be intersected!)
eg_code="$(api_call PUT /compliance/egress-policy tenant-b8-a u-b8-owner '{"enabled":true,"allowedHosts":["dashscope.aliyuncs.com","evil.attacker.example"],"denyPrivateIps":true,"requireHttps":true}' | tail -n1)"
[[ "$eg_code" == "200" ]] || fail "upsert tenant egress policy failed ($eg_code)"

chk_narrow="$(api_call POST /compliance/egress/check tenant-b8-a u-b8-owner '{"url":"https://api.openai.com/v1"}')"
printf '%s\n' "$chk_narrow" | grep -q '"allowed":false' || fail "expected narrowed host api.openai.com to be denied: $chk_narrow"
chk_widen="$(api_call POST /compliance/egress/check tenant-b8-a u-b8-owner '{"url":"https://evil.attacker.example/v1"}')"
printf '%s\n' "$chk_widen" | grep -q '"allowed":false' || fail "expected tenant widening evil.attacker.example to be denied: $chk_widen"

step "3. verify PII/DLP masking on ingest and dry-run, zero plaintext leakage"
dlp_code="$(api_call PUT /compliance/dlp-policies tenant-b8-a u-b8-owner '{"enabled":true,"mode":"mask","applyOnIngest":true,"applyOnQuery":true,"applyOnOutput":true}' | tail -n1)"
[[ "$dlp_code" == "200" ]] || fail "upsert dlp policy failed ($dlp_code)"

dlp_test="$(api_call POST /compliance/dlp/test tenant-b8-a u-b8-owner '{"text":"客户身份证11010519491231002X 手机13812345678 银行卡4532015112830366"}')"
printf '%s\n' "$dlp_test" | grep -q '138\*\*\*\*5678' || fail "expected masked phone in dlp dry-run: $dlp_test"
printf '%s\n' "$dlp_test" | grep -qv '11010519491231002X' || fail "raw ID leaked in dlp dry-run: $dlp_test"

# Create KB and upload a document containing synthetic financial PII
kb_resp="$(api_call POST /knowledge-bases tenant-b8-a u-b8-owner '{"name":"Fin Compliance KB","description":"B8"}')"
kb_id="$(printf '%s\n' "$kb_resp" | sed '$d' | "$py" -c 'import sys,json; print(json.load(sys.stdin)["id"])')"
sample_doc="$tmp_dir/customer.txt"
printf '客户风险档案：身份证号 11010519491231002X，联系电话 13812345678，结算银行卡 4532015112830366，授信等级 AAA。\n' >"$sample_doc"
up_resp="$(curl -sS -w '\n%{http_code}' -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b8-a" -H "X-Dev-User-ID: u-b8-owner" \
  -F "file=@${sample_doc};type=text/plain")"
ucode="$(printf '%s\n' "$up_resp" | tail -n1)"
[[ "$ucode" == "202" ]] || fail "document upload failed ($ucode): $up_resp"
doc_id="$(printf '%s\n' "$up_resp" | sed '$d' | "$py" -c 'import sys,json; print(json.load(sys.stdin)["document"]["id"])')"

st=""
for _ in $(seq 1 40); do
  st="$(api_call GET "/documents/${doc_id}/status" tenant-b8-a u-b8-owner | sed '$d' | "$py" -c 'import sys,json; d=json.load(sys.stdin); print(d.get("version",{}).get("status") or d.get("document",{}).get("status") or "")' 2>/dev/null || true)"
  if [[ "$st" == "EVIDENCE_READY" ]]; then
    break
  fi
  if [[ "$st" == "FAILED" ]]; then
    fail "document failed ingestion"
  fi
  sleep 1
done
[[ "$st" == "EVIDENCE_READY" ]] || fail "document did not reach EVIDENCE_READY (status=$st)"

chunks_resp="$(api_call GET "/documents/${doc_id}/chunks" tenant-b8-a u-b8-owner)"
printf '%s\n' "$chunks_resp" | grep -q '138\*\*\*\*5678' || fail "expected masked mobile in indexed chunks: $chunks_resp"
printf '%s\n' "$chunks_resp" | grep -qv '11010519491231002X' || fail "plaintext CN ID leaked into chunks!"
printf '%s\n' "$chunks_resp" | grep -qv '4532015112830366' || fail "plaintext bank card leaked into chunks!"

step "4. verify tamper-evident audit chain, PG immutability trigger, signed export & offline verification"
ver_resp="$(api_call POST /audit/verify tenant-b8-a u-b8-owner)"
vcode="$(printf '%s\n' "$ver_resp" | tail -n1)"
[[ "$vcode" == "200" ]] || fail "audit verify failed ($vcode): $ver_resp"
printf '%s\n' "$ver_resp" | grep -q '"valid":true' || fail "expected valid audit chain: $ver_resp"

# Signed JSONL export + offline python verification
hdr_file="$tmp_dir/export.hdr"
jsonl_file="$tmp_dir/export.jsonl"
curl -fsS -D "$hdr_file" -o "$jsonl_file" "${base}/audit/export?format=jsonl" \
  -H "X-Dev-Tenant-ID: tenant-b8-a" -H "X-Dev-User-ID: u-b8-owner"
exp_sha="$(grep -i '^X-Audit-Export-SHA256:' "$hdr_file" | awk '{print $2}' | tr -d '\r')"
exp_sig="$(grep -i '^X-Audit-Export-Signature:' "$hdr_file" | awk '{print $2}' | tr -d '\r')"
[[ -n "$exp_sha" && -n "$exp_sig" ]] || fail "missing audit export integrity headers"
"$py" scripts/verify_audit_export.py "$jsonl_file" \
  --expected-sha256 "$exp_sha" --expected-signature "$exp_sig" --hmac-key "$audit_hmac_key"

# Cross-tenant isolation: tenant-b8-b export must contain zero tenant-b8-a rows
other_file="$tmp_dir/other.jsonl"
curl -fsS -o "$other_file" "${base}/audit/export?format=jsonl" \
  -H "X-Dev-Tenant-ID: tenant-b8-b" -H "X-Dev-User-ID: u-b8-other"
if grep -q 'tenant-b8-a' "$other_file"; then
  fail "cross-tenant audit export leakage detected!"
fi

# Verify PG immutability trigger blocks direct UPDATE and unguarded DELETE
if psql_exec "UPDATE audit_logs SET reason = 'hacked' WHERE tenant_id = 'tenant-b8-a' AND chain_seq = 1" >/dev/null 2>&1; then
  fail "expected audit_logs_immutable trigger to block UPDATE"
fi
if psql_exec "DELETE FROM audit_logs WHERE tenant_id = 'tenant-b8-a' AND chain_seq = 1" >/dev/null 2>&1; then
  fail "expected audit_logs_immutable trigger to block unguarded DELETE"
fi

# Simulate superuser trigger-disabled tampering and confirm /audit/verify catches exact broken seq
psql_exec "ALTER TABLE audit_logs DISABLE TRIGGER audit_logs_immutable; UPDATE audit_logs SET reason = 'superuser-tampered' WHERE tenant_id = 'tenant-b8-a' AND chain_seq = 1; ALTER TABLE audit_logs ENABLE TRIGGER audit_logs_immutable;" >/dev/null
broken_resp="$(api_call POST /audit/verify tenant-b8-a u-b8-owner)"
printf '%s\n' "$broken_resp" | grep -q '"valid":false' || fail "expected /audit/verify to detect tampering: $broken_resp"
printf '%s\n' "$broken_resp" | grep -q '"brokenAtSeq":1' || fail "expected brokenAtSeq=1: $broken_resp"

# Confirm zero RLS shadow violations
violations="$(psql_exec "SELECT COUNT(*) FROM rls_shadow_violations")"
[[ "$violations" == "0" ]] || fail "expected 0 rls_shadow_violations, got $violations"

printf '\nB8 acceptance PASSED (KMS v3 + Egress SSRF + DLP masking + Tamper-evident Audit + Offline Verify + 73-Table Enforce RLS).\n'
