#!/usr/bin/env bash
# Isolated real-stack acceptance for B25 (Break-Glass Local Bootstrap Admin).
#
# Runs against a disposable Docker Compose project (PostgreSQL + Valkey + MinIO
# + Docreader + API with TENANT_RLS_MODE=enforce) so it verifies migration
# 0060_b25_local_bootstrap_admin, 75-table strict RLS, default-off 404,
# cmd/adminctl bootstrap/status/reset-password, forced first-login password
# rotation + middleware 403 block, session rotation, audit chain verification,
# rate limiting (429), IdP non-interference, and instant kill-switch without
# disturbing a developer's running stack or .env.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B25 acceptance failed: %s\n' "$*" >&2; exit 1; }

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  fail "python3 or python is required"
fi

project="rag-acc-b25-$$"
api_port="${B25_API_PORT:-18097}"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b25-app-pass"
rls_maint_pass="b25-maint-pass"

tmp_dir=".tmp-b25-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b25-acc.compose.yml"
base_url="http://127.0.0.1:${api_port}"

docreader_override=""
if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
  docreader_override="    image: docker-compose-docreader:latest"
fi
app_image="${B25_APP_IMAGE:-rag-platform-b25-acc:local}"
app_image_override="    image: ${app_image}"
need_build=1
if [[ -n "${B25_APP_IMAGE:-}" ]]; then
  need_build=0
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
      DEV_AUTH_ENABLED: "false"
      OIDC_ENABLED: "false"
      LDAP_ENABLED: "false"
      LOCAL_ADMIN_LOGIN_ENABLED: "\${B25_LOCAL_ENABLED:-false}"
      LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE: "4"
      LOCAL_ADMIN_PASSWORD_MIN_LENGTH: "12"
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
      RATE_LIMIT_PER_MINUTE: "600"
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
    printf '\n-- B25 acceptance failed; recent api logs --\n' >&2
    dc logs --tail=80 api >&2 || true
  fi
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
  exit "$rc"
}
trap cleanup EXIT

wait_api_ready() {
  for i in $(seq 1 60); do
    if curl -fsS "$base_url/readyz" | grep -q '"status":"ok"'; then
      return 0
    fi
    [[ "$i" -eq 60 ]] && fail "api did not become ready"
    sleep 1
  done
}

request() {
  local method="$1" path="$2" expected="$3" output="$4"
  shift 4
  local code
  code="$(curl -sS -o "$output" -w '%{http_code}' -X "$method" "$base_url$path" "$@")"
  if [[ "$code" != "$expected" ]]; then
    printf 'expected %s %s -> %s, got %s: ' "$method" "$path" "$expected" "$code" >&2
    cat "$output" >&2
    exit 1
  fi
}

json() { "$py" -c "import json,sys; d=json.load(open(sys.argv[1], encoding='utf-8')); print(eval(sys.argv[2], {'d': d, 'json': json}))" "$2" "$1"; }

step "Starting isolated PostgreSQL, Valkey, MinIO, and Docreader"
dc up -d postgres redis minio docreader
for i in $(seq 1 60); do
  if dc exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "postgres did not become ready"
  sleep 1
done

step "Running migrations (incl. 0060_b25_local_bootstrap_admin), seed, and enforce RLS setup"
if [[ "$need_build" -eq 1 ]]; then
  dc build api
fi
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
  ('tenant-idp', 'Existing IdP Org', NOW())
ON CONFLICT (id) DO NOTHING;
INSERT INTO users (id, email, display_name, oidc_issuer, oidc_subject, created_at) VALUES
  ('u-idp-owner', 'idp-owner@bank.local', 'IdP Owner', 'https://idp.bank.local', 'sub-1', NOW())
ON CONFLICT (id) DO NOTHING;
INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-idp', 'u-idp-owner', 'owner', NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

rls_expected="$("$py" scripts/rls_tables.py --include-children | wc -l | tr -d ' \r')"
rls_actual="$(dc exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "SELECT COUNT(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'" | tr -d '\r')"
[[ "$rls_actual" == "$rls_expected" ]] || fail "RLS tenant_isolation policies=${rls_actual}, expected=${rls_expected}"
printf 'Verified strict RLS on %s tables (unchanged by 0060_b25_local_bootstrap_admin).\n' "$rls_actual"

step "1. Verify default-off (LOCAL_ADMIN_LOGIN_ENABLED=false) returns 404 and hides entry"
B25_LOCAL_ENABLED=false dc up -d api
wait_api_ready

request GET /api/v1/auth/config 200 "$tmp_dir/auth-off.json"
"$py" - "$tmp_dir/auth-off.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["localAdminEnabled"] is False, f"expected localAdminEnabled=false, got {d}"
PY
request POST /api/v1/auth/local/login 404 "$tmp_dir/login-off.json" -H 'Content-Type: application/json' \
  -d '{"email":"admin@bank.local","password":"InitPassword#2026!"}'
request POST /api/v1/auth/local/change-password 404 "$tmp_dir/pw-off.json" -H 'Content-Type: application/json' \
  -d '{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}'

step "2. Bootstrap tenant and auth_source=local admin via cmd/adminctl"
printf '%s\n' 'InitPassword#2026!' | dc run --rm -T --no-deps --entrypoint /usr/local/bin/adminctl api \
  bootstrap --tenant-id tenant-b25 --tenant-name "Bank Offline Org" \
  --email admin@bank.local --display-name "Break Glass Owner" --password-stdin --json > "$tmp_dir/bootstrap.json"
"$py" - "$tmp_dir/bootstrap.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["tenantId"] == "tenant-b25" and d["tenantCreated"] is True, d
assert d["email"] == "admin@bank.local" and d["authSource"] == "local", d
assert d["mustChangePassword"] is True and d["role"] == "owner", d
PY

# External IdP email cannot be overwritten by adminctl bootstrap.
if printf '%s\n' 'InitPassword#2026!' | dc run --rm -T --no-deps --entrypoint /usr/local/bin/adminctl api \
  bootstrap --tenant-id tenant-b25 --email idp-owner@bank.local --password-stdin >/dev/null 2>&1; then
  fail "adminctl bootstrap must reject external IdP email"
fi

step "3. Enable LOCAL_ADMIN_LOGIN_ENABLED=true and verify login, forced password change, and IdP isolation"
B25_LOCAL_ENABLED=true dc up -d --force-recreate api
wait_api_ready

request GET /api/v1/auth/config 200 "$tmp_dir/auth-on.json"
"$py" - "$tmp_dir/auth-on.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["localAdminEnabled"] is True, f"expected localAdminEnabled=true, got {d}"
PY

# External/IdP user cannot log in via local password login.
request POST /api/v1/auth/local/login 401 "$tmp_dir/ext-login.json" -H 'Content-Type: application/json' \
  -d '{"email":"idp-owner@bank.local","password":"InitPassword#2026!"}'

# Wrong password fails with 401 and records denied audit.
request POST /api/v1/auth/local/login 401 "$tmp_dir/bad-login.json" -H 'Content-Type: application/json' \
  -d '{"email":"admin@bank.local","password":"WrongPassword#2026!"}'

# Valid initial password logs in with mustChangePassword=true.
request POST /api/v1/auth/local/login 200 "$tmp_dir/login1.json" -H 'Content-Type: application/json' \
  -d '{"email":"admin@bank.local","password":"InitPassword#2026!"}'
token1="$(json 'd["token"]' "$tmp_dir/login1.json")"
"$py" - "$tmp_dir/login1.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["principal"]["authSource"] == "local" and d["principal"]["mustChangePassword"] is True, d
PY

# Before changing password: /me succeeds, /knowledge-bases and /auth/refresh return 403 password_change_required.
request GET /api/v1/me 200 "$tmp_dir/me1.json" -H "Authorization: Bearer $token1"
request GET /api/v1/knowledge-bases 403 "$tmp_dir/kb-blocked.json" -H "Authorization: Bearer $token1"
"$py" - "$tmp_dir/kb-blocked.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["error"] == "password_change_required", d
PY
request POST /api/v1/auth/refresh 403 "$tmp_dir/refresh-blocked.json" -H "Authorization: Bearer $token1"

# Weak or same password rejected with 400.
request POST /api/v1/auth/local/change-password 400 "$tmp_dir/pw-weak.json" \
  -H "Authorization: Bearer $token1" -H 'Content-Type: application/json' \
  -d '{"currentPassword":"InitPassword#2026!","newPassword":"weak"}'
request POST /api/v1/auth/local/change-password 400 "$tmp_dir/pw-same.json" \
  -H "Authorization: Bearer $token1" -H 'Content-Type: application/json' \
  -d '{"currentPassword":"InitPassword#2026!","newPassword":"InitPassword#2026!"}'

# Strong new password unlocks workspace and revokes prior token.
request POST /api/v1/auth/local/change-password 200 "$tmp_dir/pw-ok.json" \
  -H "Authorization: Bearer $token1" -H 'Content-Type: application/json' \
  -d '{"currentPassword":"InitPassword#2026!","newPassword":"RotatedStrong#2026!"}'
token2="$(json 'd["token"]' "$tmp_dir/pw-ok.json")"
[[ "$token2" != "$token1" ]] || fail "password change must rotate session token"
"$py" - "$tmp_dir/pw-ok.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert not d["principal"].get("mustChangePassword", False), d
PY

request GET /api/v1/me 401 "$tmp_dir/old-tok.json" -H "Authorization: Bearer $token1"
request POST /api/v1/knowledge-bases 201 "$tmp_dir/kb.json" \
  -H "Authorization: Bearer $token2" -H 'Content-Type: application/json' \
  -d '{"name":"Offline Break Glass KB"}'

# Verify audit records and cryptographic audit chain integrity.
request GET "/api/v1/audit?limit=50" 200 "$tmp_dir/audit.json" -H "Authorization: Bearer $token2"
"$py" - "$tmp_dir/audit.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
items = d.get("items") or []
actions = {(i["action"], i["allowed"]) for i in items}
for req in [
    ("local_admin_bootstrapped", True),
    ("local_admin_login", False),
    ("local_admin_login", True),
    ("local_admin_password_changed", True),
]:
    assert req in actions, f"missing audit {req} in {actions}"
PY
request POST /api/v1/audit/verify 200 "$tmp_dir/audit-verify.json" -H "Authorization: Bearer $token2"
"$py" - "$tmp_dir/audit-verify.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["valid"] is True and d["checkedCount"] >= 4, d
PY

step "4. Verify brute-force rate limiting returns 429 with Retry-After"
# Rate limit is 4/min; 3 login attempts already ran in step 3, so attempt #4 is 401 and #5 is 429.
request POST /api/v1/auth/local/login 401 "$tmp_dir/rl-4.json" -H 'Content-Type: application/json' \
  -d '{"email":"admin@bank.local","password":"WrongAgain#2026!"}'
rl_headers="$tmp_dir/rl-headers.txt"
rl_code="$(curl -sS -D "$rl_headers" -o "$tmp_dir/rl-5.json" -w '%{http_code}' -X POST "$base_url/api/v1/auth/local/login" \
  -H 'Content-Type: application/json' -d '{"email":"admin@bank.local","password":"WrongAgain#2026!"}')"
[[ "$rl_code" == "429" ]] || fail "expected 429 rate_limited on 5th login attempt, got $rl_code"
grep -iq '^Retry-After:' "$rl_headers" || fail "missing Retry-After header on 429"

step "5. Verify adminctl status, adminctl reset-password revocation, and disable kill-switch"
dc run --rm -T --no-deps --entrypoint /usr/local/bin/adminctl api status --json > "$tmp_dir/status.json"
"$py" - "$tmp_dir/status.json" <<'PY'
import json, sys
items = json.load(open(sys.argv[1], encoding="utf-8"))
assert len(items) == 1 and items[0]["email"] == "admin@bank.local" and items[0]["mustChangePassword"] is False, items
PY

dc run --rm -T --no-deps --entrypoint /usr/local/bin/adminctl api \
  reset-password --email admin@bank.local --generate-password --json > "$tmp_dir/reset.json"
"$py" - "$tmp_dir/reset.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert d["mustChangePassword"] is True and len(d["initialPassword"]) >= 12, d
PY
# Prior session must be immediately revoked by reset-password.
request GET /api/v1/me 401 "$tmp_dir/after-reset.json" -H "Authorization: Bearer $token2"

# Turning LOCAL_ADMIN_LOGIN_ENABLED=false acts as instant kill-switch and restores 404.
B25_LOCAL_ENABLED=false dc up -d --force-recreate api
wait_api_ready
request POST /api/v1/auth/local/login 404 "$tmp_dir/login-off-2.json" -H 'Content-Type: application/json' \
  -d '{"email":"admin@bank.local","password":"RotatedStrong#2026!"}'

printf '\nB25 acceptance passed: all 5 isolated enforce-RLS checks succeeded.\n'
