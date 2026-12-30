#!/usr/bin/env bash
# Isolated real-stack acceptance for B6-d (Department Tree, Organization
# Principals, SCIM 2.0 Group Sync, and Immediate Revocation).
#
# Runs against a disposable Docker Compose project (PostgreSQL + Redis + MinIO
# + Docreader + API + Worker with TENANT_RLS_MODE=enforce & SCIM_ENABLED=true)
# so it never disturbs a developer's running stack or .env.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B6-d acceptance failed: %s\n' "$*" >&2; exit 1; }

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  fail "python3 or python is required"
fi

project="rag-acc-b6d-$$"
api_port="${B6D_API_PORT:-18091}"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b6d-app-pass"
rls_maint_pass="b6d-maint-pass"

tmp_dir=".tmp-b6d-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b6d-acc.compose.yml"
base="http://127.0.0.1:${api_port}/api/v1"

docreader_override=""
if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
  docreader_override="    image: docker-compose-docreader:latest"
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B6D_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B6D_APP_IMAGE}"
  build_flag=""
fi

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
    ports: !override
      - "127.0.0.1:${api_port}:8080"
    environment:
      APP_ENV: development
      DEV_AUTH_ENABLED: "true"
      TENANT_RLS_MODE: enforce
      SCIM_ENABLED: "true"
      SCIM_DEFAULT_ROLE: viewer
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      CHAT_SOURCE: local
      LLM_CHAT_MODEL: local-extractive
      EMBEDDING_SOURCE: local
      LLM_EMBEDDING_MODEL: local-deterministic
      EMBEDDING_DIMENSION: "3"
      RERANK_SOURCE: none
      TABLEHOUSE_URL: ""
      ANSWER_ASYNC_ENABLED: "false"
      RATE_LIMIT_PER_MINUTE: "600"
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
  migrate:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
${app_image_override}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
YAML

dc() {
  docker compose -p "$project" --env-file .env.example \
    -f deploy/docker-compose/docker-compose.yml \
    -f "$override_file" "$@"
}

cleanup() {
  local rc=$?
  if [[ "$rc" -ne 0 ]]; then
    printf '\n-- B6-d acceptance failed; recent api/worker logs --\n' >&2
    dc logs --tail=60 api worker >&2 || true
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
    owner)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b6d-a" "X-Dev-User-ID: u-b6d-owner" ;;
    aml)    printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b6d-a" "X-Dev-User-ID: u-b6d-aml" ;;
    manual) printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b6d-a" "X-Dev-User-ID: u-b6d-manual" ;;
    other)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b6d-b" "X-Dev-User-ID: u-b6d-other" ;;
    *)      printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b6d-a" "X-Dev-User-ID: $1" ;;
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

step "Starting isolated PostgreSQL, Redis, MinIO, and Docreader"
dc up -d postgres redis minio docreader
for i in $(seq 1 60); do
  if dc exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "postgres did not become ready"
  sleep 1
done

step "Running migrations (incl. 0058_b6d_departments_org_principals), seed, and RLS setup"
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
  ('tenant-b6d-a', 'Bank Org A', NOW()),
  ('tenant-b6d-b', 'Bank Org B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-b6d-owner',  'owner@b6da.test',  'Owner A',  NOW()),
  ('u-b6d-aml',    'aml@b6da.test',    'AML Analyst', NOW()),
  ('u-b6d-manual', 'manual@b6da.test', 'Manual Risk', NOW()),
  ('u-b6d-other',  'owner@b6db.test',  'Owner B',  NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-b6d-a', 'u-b6d-owner',  'owner',  NOW()),
  ('tenant-b6d-a', 'u-b6d-aml',    'viewer', NOW()),
  ('tenant-b6d-a', 'u-b6d-manual', 'viewer', NOW()),
  ('tenant-b6d-b', 'u-b6d-other',  'owner',  NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

# Verify migration 0058 + 75 RLS tables enforced.
rls_expected="$("$py" scripts/rls_tables.py --include-children | wc -l | tr -d ' \r')"
rls_actual="$(psql_exec "SELECT COUNT(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'")"
[[ "$rls_actual" == "$rls_expected" ]] || fail "RLS tenant_isolation policies=${rls_actual}, expected=${rls_expected}"
printf 'Verified strict RLS on %s tables (incl. departments & department_members).\n' "$rls_actual"

step "Starting isolated API and worker (TENANT_RLS_MODE=enforce + SCIM_ENABLED=true)"
dc up -d api worker
for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "api did not become healthy"
  sleep 1
done

step "1/5 Creating nested department tree (HQ -> Risk -> AML) + negative guards"
hq_id="$(api_json owner POST "/departments" '{"name":"Headquarters"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
risk_id="$(api_json owner POST "/departments" "{\"name\":\"Risk Control\",\"parentId\":\"${hq_id}\",\"externalGroupKey\":\"corp-risk\"}" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
aml_id="$(api_json owner POST "/departments" "{\"name\":\"AML Team\",\"parentId\":\"${risk_id}\"}" | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# Negative guards: duplicate sibling (409), cycle move (400), non-empty delete (400), cross-tenant delete (404).
dup_code="$(api_status owner POST "/departments" "{\"name\":\"risk control\",\"parentId\":\"${hq_id}\"}")"
[[ "$dup_code" == "409" ]] || fail "duplicate sibling dept returned ${dup_code}, want 409"
cyc_code="$(api_status owner PATCH "/departments/${hq_id}" "{\"parentId\":\"${aml_id}\"}")"
[[ "$cyc_code" == "400" ]] || fail "cycle move returned ${cyc_code}, want 400"
del_nonempty="$(api_status owner DELETE "/departments/${risk_id}")"
[[ "$del_nonempty" == "400" ]] || fail "delete non-empty dept returned ${del_nonempty}, want 400"
cross_code="$(api_status other DELETE "/departments/${aml_id}")"
[[ "$cross_code" == "404" ]] || fail "cross-tenant dept delete returned ${cross_code}, want 404"

# Add u-b6d-aml to child AML department; add u-b6d-manual directly to Risk department (manual source).
api_json owner POST "/departments/${aml_id}/members" '{"userIds":["u-b6d-aml"]}' >/dev/null
api_json owner POST "/departments/${risk_id}/members" '{"userIds":["u-b6d-manual"]}' >/dev/null

step "2/5 Uploading docs into RiskDocs & HRDocs and granting parent Risk dept editor on RiskDocs"
kb_id="$(api_json owner POST "/knowledge-bases" '{"name":"B6d Org ACL KB","description":"acceptance"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
f_risk="$(api_json owner POST "/knowledge-bases/${kb_id}/folders" '{"name":"RiskDocs"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
f_hr="$(api_json owner POST "/knowledge-bases/${kb_id}/folders" '{"name":"HRDocs"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

printf '# AML Control\n\nAML_RISK_TOKEN_7741 applies to high-risk wire transfers.\n' > "$tmp_dir/aml.md"
printf '# HR Salary\n\nHR_SALARY_SECRET_9912 is strictly restricted to HR.\n' > "$tmp_dir/hr.md"

doc_risk="$(curl -fsS -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b6d-a" -H "X-Dev-User-ID: u-b6d-owner" \
  -F "folder_id=${f_risk}" -F "file=@${tmp_dir}/aml.md;type=text/markdown" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
doc_hr="$(curl -fsS -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b6d-a" -H "X-Dev-User-ID: u-b6d-owner" \
  -F "folder_id=${f_hr}" -F "file=@${tmp_dir}/hr.md;type=text/markdown" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
wait_doc_ready "$doc_risk"
wait_doc_ready "$doc_hr"

# Grant parent department Risk Control editor on RiskDocs.
api_json owner POST "/folders/${f_risk}/acl" "{\"principal_type\":\"department\",\"principal_id\":\"${risk_id}\",\"role\":\"editor\"}" >/dev/null

# Verify child-department user u-b6d-aml inherits read + write on RiskDocs and CANNOT see HRDocs!
api_json aml POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"AML_RISK_TOKEN_7741\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("AML_RISK_TOKEN_7741" in it.get("content","") for it in items), items
'
api_json aml POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"HR_SALARY_SECRET_9912\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert not any("HR_SALARY_SECRET_9912" in it.get("content","") for it in items), f"HR doc leaked: {items}"
'

# Verify write inheritance: u-b6d-aml can upload to RiskDocs (202), denied on HRDocs (403).
printf '# AML Note\n\nChild dept analyst upload ok.\n' > "$tmp_dir/aml-note.md"
up_ok="$(curl -s -o "$tmp_dir/up_ok.body" -w '%{http_code}' -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b6d-a" -H "X-Dev-User-ID: u-b6d-aml" \
  -F "folder_id=${f_risk}" -F "file=@${tmp_dir}/aml-note.md;type=text/markdown")"
[[ "$up_ok" == "202" ]] || fail "child dept editor upload to RiskDocs returned ${up_ok}, want 202"
up_deny="$(curl -s -o "$tmp_dir/up_deny.body" -w '%{http_code}' -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b6d-a" -H "X-Dev-User-ID: u-b6d-aml" \
  -F "folder_id=${f_hr}" -F "file=@${tmp_dir}/aml-note.md;type=text/markdown")"
[[ "$up_deny" == "403" ]] || fail "child dept upload to sibling HRDocs returned ${up_deny}, want 403"

step "3/5 Verifying immediate revocation when removing member from child department"
api_json owner DELETE "/departments/${aml_id}/members/u-b6d-aml" >/dev/null
revoked_code="$(api_status aml POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"AML_RISK_TOKEN_7741\"}")"
[[ "$revoked_code" == "403" ]] || fail "revoked dept member search returned ${revoked_code}, want 403"

step "4/5 Verifying SCIM 2.0 group -> department sync AND direct group principal folder ACL"
scim_token="$(api_json owner POST "/scim/tokens" '{"name":"b6d-idp"}' | "$py" -c 'import json,sys; print(json.load(sys.stdin)["token"])')"
scim_uid="$(curl -fsS -X POST "${base}/scim/v2/Users" \
  -H "Authorization: Bearer ${scim_token}" -H "Content-Type: application/scim+json" \
  -d '{"userName":"scim.risk@b6da.test","displayName":"SCIM Risk User","active":true,"emails":[{"value":"scim.risk@b6da.test","primary":true}]}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# Create SCIM group 'corp-risk' (matches Risk department externalGroupKey) with scim_uid.
scim_gid="$(curl -fsS -X POST "${base}/scim/v2/Groups" \
  -H "Authorization: Bearer ${scim_token}" -H "Content-Type: application/scim+json" \
  -d "{\"displayName\":\"corp-risk\",\"members\":[{\"value\":\"${scim_uid}\"}]}" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# scim_uid automatically synced into Risk dept -> can immediately search RiskDocs!
api_json "$scim_uid" POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"AML_RISK_TOKEN_7741\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("AML_RISK_TOKEN_7741" in it.get("content","") for it in items), items
'

# Also grant HRDocs viewer directly to the SCIM group principal -> scim_uid can search HRDocs!
api_json owner POST "/folders/${f_hr}/acl" "{\"principal_type\":\"group\",\"principal_id\":\"${scim_gid}\",\"role\":\"viewer\"}" >/dev/null
api_json "$scim_uid" POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"HR_SALARY_SECRET_9912\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("HR_SALARY_SECRET_9912" in it.get("content","") for it in items), items
'

# Delete SCIM group -> scim_uid loses BOTH dept-synced RiskDocs and direct group HRDocs immediately,
# while u-b6d-manual (manual member of Risk dept) keeps RiskDocs access!
curl -fsS -X DELETE "${base}/scim/v2/Groups/${scim_gid}" -H "Authorization: Bearer ${scim_token}" >/dev/null
scim_after="$(api_status "$scim_uid" POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"AML_RISK_TOKEN_7741\"}")"
[[ "$scim_after" == "403" ]] || fail "scim user after group delete returned ${scim_after}, want 403"

api_json manual POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"AML_RISK_TOKEN_7741\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1 and any("AML_RISK_TOKEN_7741" in it.get("content","") for it in items), items
'

step "5/5 Verifying legacy B6-c user_id folder ACL compatibility and zero RLS shadow violations"
api_json owner POST "/folders/${f_hr}/acl" '{"user_id":"u-b6d-aml","role":"viewer"}' >/dev/null
api_json aml POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"HR_SALARY_SECRET_9912\"}" | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
assert len(items) >= 1, items
'
api_json owner DELETE "/folders/${f_hr}/acl/u-b6d-aml" >/dev/null
legacy_revoked="$(api_status aml POST "/search" "{\"knowledgeBaseId\":\"${kb_id}\",\"query\":\"HR_SALARY_SECRET_9912\"}")"
[[ "$legacy_revoked" == "403" ]] || fail "legacy user ACL revoke returned ${legacy_revoked}, want 403"

rls_violations="$(psql_exec "SELECT COUNT(*) FROM rls_shadow_violations")"
[[ "$rls_violations" == "0" ]] || fail "rls_shadow_violations=${rls_violations}, want 0"

printf '\nB6-d acceptance PASSED: 75-table strict RLS + nested department tree + parent->child folder ACL inheritance + immediate revocation + SCIM 2.0 group sync (manual preserved) + direct group principal ACL + B6-c backward compatibility verified.\n'
