#!/usr/bin/env bash
# B3-B2 SCIM 2.0 live acceptance against an isolated PostgreSQL + API stack
# running migration 0054_b3b2_scim_provisioning under TENANT_RLS_MODE=enforce.
# Leaves any existing local Compose stack untouched and removes ephemeral
# containers, volumes, and images on exit.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

project="rag-acc-b3b2-$$"
api_port="${B3B2_API_PORT:-18082}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir="$(mktemp -d)"
override_file="$tmp_dir/scim-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b3b2-app-pass"
rls_maint_pass="b3b2-maint-pass"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B3-B2 SCIM acceptance failed: %s\n' "$*" >&2; exit 1; }

cat >"$override_file" <<YAML
services:
  postgres:
    ports: !reset []
  redis:
    ports: !reset []
  minio:
    ports: !reset []
  api:
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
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
      SCIM_ENABLED: "true"
      SCIM_GROUP_ROLE_MAP: "Eng-Admins=admin;All-Staff=member;Auditors=viewer"
      SCIM_DEFAULT_ROLE: "viewer"
      RATE_LIMIT_BACKEND: memory
      RATE_LIMIT_PER_MINUTE: "600"
      TABLEHOUSE_URL: ""
  migrate:
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
    environment:
      ADMIN_DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
YAML

compose=(docker compose -p "$project" --env-file .env.example -f deploy/docker-compose/docker-compose.yml -f "$override_file")

cleanup() {
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  docker image rm -f "${project}-api" "${project}-migrate" "${project}-seed" >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

psql_exec() {
  "${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "$1"
}

step "start isolated postgres, redis, minio and run migrations 0001..0054"
"${compose[@]}" up -d postgres redis minio
for _ in $(seq 1 30); do
  if "${compose[@]}" exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

"${compose[@]}" run --rm --no-deps --build migrate
"${compose[@]}" run --rm --no-deps --build seed

step "configure enforce RLS roles and seed tenant B for cross-tenant checks"
"${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO tenants (id, name) VALUES ('scim-tenant-b', 'SCIM Tenant B') ON CONFLICT (id) DO NOTHING;
INSERT INTO users (id, email, display_name) VALUES ('scim-owner-b', 'owner-b@scim.test', 'Owner B') ON CONFLICT (id) DO NOTHING;
INSERT INTO memberships (tenant_id, user_id, role) VALUES ('scim-tenant-b', 'scim-owner-b', 'owner') ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

step "verify migration 0054 and RLS policies on all canonical tables"
table_count="$(python3 "$repo_root/scripts/rls_tables.py" --include-children | wc -l | tr -d ' ')"
strict_count="$(psql_exec "SELECT count(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'")"
trigger_count="$(psql_exec "SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE NOT t.tgisinternal AND t.tgname = 'rls_shadow_write'")"
[[ "$strict_count" == "$table_count" ]] || fail "tenant_isolation policy count=$strict_count, want $table_count"
[[ "$trigger_count" == "$table_count" ]] || fail "rls_shadow_write trigger count=$trigger_count, want $table_count"
printf 'RLS verified: %s strict policies and triggers\n' "$table_count"

step "start isolated API with SCIM_ENABLED=true and TENANT_RLS_MODE=enforce"
"${compose[@]}" up -d --build --no-deps api
for _ in $(seq 1 40); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null || fail "isolated API failed to start"

step "run SCIM 2.0 provisioning, group sync, deactivation, offboarding, audit, and security negative checks"
python3 - "$base" <<'PY'
import json
import sys
import urllib.error
import urllib.parse
import urllib.request

base = sys.argv[1]

def req(method, path, body=None, headers=None):
    url = base + path
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    request = urllib.request.Request(url, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(request, timeout=15) as resp:
            raw = resp.read().decode("utf-8")
            return resp.status, dict(resp.headers), json.loads(raw) if raw else None
    except urllib.error.HTTPError as err:
        raw = err.read().decode("utf-8")
        try:
            parsed = json.loads(raw) if raw else None
        except Exception:
            parsed = raw
        return err.code, dict(err.headers), parsed

def must(cond, msg):
    if not cond:
        raise AssertionError(msg)

# 1. Auth config reports scimEnabled=true
code, _, cfg = req("GET", "/auth/config")
must(code == 200 and cfg.get("scimEnabled") is True, f"auth/config = {code} {cfg}")

# 2. Login tenant-A owner and tenant-B owner
code, _, sess_a = req("POST", "/auth/dev-login", {"userId": "dev-user", "tenantId": "dev-tenant"})
must(code == 200 and sess_a.get("token"), f"owner A login failed: {code} {sess_a}")
code, _, sess_b = req("POST", "/auth/dev-login", {"userId": "scim-owner-b", "tenantId": "scim-tenant-b"})
must(code == 200 and sess_b.get("token"), f"owner B login failed: {code} {sess_b}")

auth_a = {"Authorization": f"Bearer {sess_a['token']}"}
auth_b = {"Authorization": f"Bearer {sess_b['token']}"}

# 3. Issue tenant-scoped SCIM tokens for both tenants
code, _, tok_a_resp = req("POST", "/scim/tokens", {"name": "Okta Tenant A"}, auth_a)
must(code == 201 and tok_a_resp["token"].startswith("scim_"), f"token A create failed: {code} {tok_a_resp}")
tok_a = tok_a_resp["token"]
tok_a_id = tok_a_resp["scimToken"]["id"]

code, _, tok_b_resp = req("POST", "/scim/tokens", {"name": "Entra Tenant B"}, auth_b)
must(code == 201 and tok_b_resp["token"].startswith("scim_"), f"token B create failed: {code} {tok_b_resp}")
tok_b = tok_b_resp["token"]

scim_a = {"Authorization": f"Bearer {tok_a}", "Content-Type": "application/scim+json"}
scim_b = {"Authorization": f"Bearer {tok_b}", "Content-Type": "application/scim+json"}

# 4. Privilege separation negative tests
code, _, _ = req("GET", "/me", headers={"Authorization": f"Bearer {tok_a}"})
must(code == 401, f"SCIM token on /me should be 401, got {code}")
code, _, _ = req("GET", "/scim/v2/Users", headers=auth_a)
must(code == 401, f"session JWT on /scim/v2/Users should be 401, got {code}")
code, _, _ = req("GET", "/scim/v2/Users", headers={"X-Dev-User-ID": "dev-user", "X-Dev-Tenant-ID": "dev-tenant"})
must(code == 401, f"dev headers on /scim/v2/Users should be 401, got {code}")

# 5. Discovery endpoints
for ep in ("/scim/v2/ServiceProviderConfig", "/scim/v2/ResourceTypes", "/scim/v2/Schemas"):
    code, hdrs, body = req("GET", ep, headers=scim_a)
    must(code == 200 and hdrs.get("Content-Type", "").startswith("application/scim+json"), f"{ep}: {code} {hdrs}")

# 6. Create user via SCIM 2.0 + filter lookup
code, hdrs, alice = req("POST", "/scim/v2/Users", {
    "schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"],
    "externalId": "okta-alice-1",
    "userName": "alice.scim@corp.test",
    "displayName": "Alice SCIM",
    "name": {"givenName": "Alice", "familyName": "SCIM"},
    "emails": [{"value": "alice.scim@corp.test", "type": "work", "primary": True}],
    "active": True,
}, scim_a)
must(code == 201 and hdrs.get("Location"), f"create user failed: {code} {alice}")
alice_id = alice["id"]

q = urllib.parse.urlencode({"filter": 'userName eq "alice.scim@corp.test"'})
code, _, filtered = req("GET", f"/scim/v2/Users?{q}", headers=scim_a)
must(code == 200 and filtered["totalResults"] == 1 and filtered["Resources"][0]["id"] == alice_id, f"filter failed: {code} {filtered}")

# 7. Create Eng-Admins group -> Alice promoted to admin
code, _, grp = req("POST", "/scim/v2/Groups", {
    "schemas": ["urn:ietf:params:scim:schemas:core:2.0:Group"],
    "externalId": "okta-eng-admins",
    "displayName": "Eng-Admins",
    "members": [{"value": alice_id}],
}, scim_a)
must(code == 201, f"create group failed: {code} {grp}")
grp_id = grp["id"]

code, _, alice_sess = req("POST", "/auth/dev-login", {"userId": alice_id, "tenantId": "dev-tenant"})
must(code == 200 and alice_sess.get("token"), f"alice login failed: {code} {alice_sess}")
code, _, me = req("GET", "/me", headers={"Authorization": f"Bearer {alice_sess['token']}"})
must(code == 200 and "tenant:admin" in me["scope"]["capabilities"], f"alice should be admin: {code} {me}")

# 8. Cross-tenant negative checks
code, _, _ = req("GET", f"/scim/v2/Users/{alice_id}", headers=scim_b)
must(code == 404, f"cross-tenant GET user should be 404, got {code}")
code, _, _ = req("POST", "/scim/v2/Groups", {"displayName": "Cross", "members": [{"value": alice_id}]}, scim_b)
must(code == 400, f"cross-tenant member injection should be 400, got {code}")

# 9. Incremental PATCH group removing Alice via valuePath -> demoted to viewer & session revoked
code, _, _ = req("PATCH", f"/scim/v2/Groups/{grp_id}", {
    "schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
    "Operations": [{"op": "Remove", "path": f'members[value eq "{alice_id}"]'}],
}, scim_a)
must(code == 200, f"PATCH group remove failed: {code}")
code, _, _ = req("GET", "/me", headers={"Authorization": f"Bearer {alice_sess['token']}"})
must(code == 401, f"downgraded session should be 401, got {code}")

# 10. Relogin as viewer, deactivate via Okta pathless PATCH -> immediate 401
code, _, alice_sess2 = req("POST", "/auth/dev-login", {"userId": alice_id, "tenantId": "dev-tenant"})
must(code == 200, f"alice relogin failed: {code}")
code, _, me2 = req("GET", "/me", headers={"Authorization": f"Bearer {alice_sess2['token']}"})
must(code == 200 and "tenant:admin" not in me2["scope"]["capabilities"], f"alice should be viewer: {code} {me2}")

code, _, deact = req("PATCH", f"/scim/v2/Users/{alice_id}", {
    "schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"],
    "Operations": [{"op": "replace", "value": {"active": False}}],
}, scim_a)
must(code == 200 and deact["active"] is False, f"deactivate failed: {code} {deact}")
code, _, _ = req("GET", "/me", headers={"Authorization": f"Bearer {alice_sess2['token']}"})
must(code == 401, f"deactivated session should be 401, got {code}")

# 11. Full PUT reactivate + DELETE cleanup
code, _, react = req("PUT", f"/scim/v2/Users/{alice_id}", {
    "userName": "alice.scim@corp.test",
    "displayName": "Alice Reactivated",
    "active": True,
}, scim_a)
must(code == 200 and react["active"] is True, f"PUT reactivate failed: {code} {react}")
code, _, _ = req("DELETE", f"/scim/v2/Groups/{grp_id}", headers=scim_a)
must(code == 204, f"DELETE group failed: {code}")
code, _, _ = req("DELETE", f"/scim/v2/Users/{alice_id}", headers=scim_a)
must(code == 204, f"DELETE user failed: {code}")

# 12. Audit query verifies durable Postgres audit rows
code, _, audit = req("GET", "/audit?resourceType=scim_user&limit=50", headers=auth_a)
actions = {item["action"] for item in (audit or {}).get("items", [])}
for expected in ("scim_user_created", "scim_user_deactivated", "scim_user_updated", "scim_user_deleted"):
    must(expected in actions, f"missing audit action {expected}; got {actions}")

# 13. Revoke SCIM token -> subsequent SCIM call returns 401
code, _, _ = req("DELETE", f"/scim/tokens/{tok_a_id}", headers=auth_a)
must(code == 204, f"revoke SCIM token failed: {code}")
code, _, _ = req("GET", "/scim/v2/Users", headers=scim_a)
must(code == 401, f"revoked SCIM token should return 401, got {code}")

print("All SCIM 2.0 HTTP, Postgres FK, RLS, role-sync, revocation, and audit checks passed.")
PY

step "verify zero RLS shadow violations"
violations="$(psql_exec "SELECT count(*) FROM rls_shadow_violations")"
[[ "$violations" == "0" ]] || fail "rls_shadow_violations = $violations, want 0"

printf '\nB3-B2 SCIM 2.0 acceptance passed.\n'
