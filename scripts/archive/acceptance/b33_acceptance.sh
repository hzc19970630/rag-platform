#!/usr/bin/env bash
# B33 Access Review & Permission Export live acceptance against an isolated
# PostgreSQL + Redis + MinIO + API stack running migrations 0001..0056 under
# TENANT_RLS_MODE=enforce. Leaves any existing local Compose stack untouched.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

project="rag-acc-b33-$$"
api_port="${B33_API_PORT:-18083}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir="$(mktemp -d)"
override_file="$tmp_dir/b33-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b33-app-pass"
rls_maint_pass="b33-maint-pass"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B33 acceptance failed: %s\n' "$*" >&2; exit 1; }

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

step "start isolated postgres, redis, minio and run migrations 0001..0056"
"${compose[@]}" up -d postgres redis minio
for _ in $(seq 1 30); do
  if "${compose[@]}" exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

"${compose[@]}" run --rm --no-deps --build migrate
"${compose[@]}" run --rm --no-deps --build seed

step "configure enforce RLS roles and seed B33 fixture data"
"${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO users (id, email, display_name) VALUES
  ('b33-stale-user', 'stale@b33.test', '=HYPERLINK("bad")'),
  ('b33-reviewer', 'reviewer@b33.test', 'Reviewer User'),
  ('b33-former-owner', 'former@b33.test', 'Former Owner'),
  ('b33-owner-b', 'owner@tenantb.test', 'Tenant B Owner')
ON CONFLICT (id) DO NOTHING;

INSERT INTO tenants (id, name) VALUES ('b33-tenant-b', 'Tenant B') ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at, updated_at) VALUES
  ('dev-tenant', 'b33-stale-user', 'viewer', NOW() - INTERVAL '140 days', NOW() - INTERVAL '140 days'),
  ('dev-tenant', 'b33-reviewer', 'member', NOW(), NOW()),
  ('b33-tenant-b', 'b33-owner-b', 'owner', NOW(), NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;

INSERT INTO knowledge_bases (id, tenant_id, owner_id, name, description, acl_version) VALUES
  ('b33-kb-orphan', 'dev-tenant', 'b33-former-owner', 'Orphan KB', 'Owner removed from tenant', 1)
ON CONFLICT (id) DO NOTHING;
SQL

step "verify RLS policies and triggers on all canonical tables"
table_count="$(python3 "$repo_root/scripts/rls_tables.py" --include-children | wc -l | tr -d ' ')"
strict_count="$(psql_exec "SELECT count(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'")"
trigger_count="$(psql_exec "SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE NOT t.tgisinternal AND t.tgname = 'rls_shadow_write'")"
[[ "$strict_count" == "$table_count" ]] || fail "tenant_isolation policy count=$strict_count, want $table_count"
[[ "$trigger_count" == "$table_count" ]] || fail "rls_shadow_write trigger count=$trigger_count, want $table_count"
printf 'RLS verified: %s strict policies and triggers\n' "$table_count"

step "start isolated API with TENANT_RLS_MODE=enforce"
"${compose[@]}" up -d --build --no-deps api
for _ in $(seq 1 40); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null || fail "isolated API failed to start"

step "run B33 findings, campaign lifecycle, immediate revocation, exports, negative auth, and audit checks"
python3 - "$base" <<'PY'
import datetime as dt
import json
import sys
import urllib.error
import urllib.request

base = sys.argv[1]

def req(method, path, body=None, headers=None, raw_bytes=False):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    request = urllib.request.Request(base + path, data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(request, timeout=20) as resp:
            raw = resp.read()
            if raw_bytes:
                return resp.status, dict(resp.headers), raw
            text = raw.decode("utf-8")
            return resp.status, dict(resp.headers), json.loads(text) if text else None
    except urllib.error.HTTPError as err:
        raw = err.read()
        if raw_bytes:
            return err.code, dict(err.headers), raw
        text = raw.decode("utf-8")
        try:
            parsed = json.loads(text) if text else None
        except Exception:
            parsed = text
        return err.code, dict(err.headers), parsed

def must(cond, msg):
    if not cond:
        raise AssertionError(msg)

# Login owner A, stale user A, reviewer A, owner B
def login(uid, tid):
    code, _, body = req("POST", "/auth/dev-login", {"userId": uid, "tenantId": tid})
    must(code == 200 and body.get("token"), f"login {uid}/{tid}: {code} {body}")
    return body["token"]

owner_a = {"Authorization": "Bearer " + login("dev-user", "dev-tenant")}
stale_a_token = login("b33-stale-user", "dev-tenant")
stale_a = {"Authorization": "Bearer " + stale_a_token}
reviewer_a = {"Authorization": "Bearer " + login("b33-reviewer", "dev-tenant")}
owner_b = {"Authorization": "Bearer " + login("b33-owner-b", "b33-tenant-b")}

# Create a KB-scoped API key with expiry and an unrestricted privileged key
future = (dt.datetime.now(dt.timezone.utc) + dt.timedelta(days=30)).isoformat().replace("+00:00", "Z")
code, _, key_resp = req("POST", "/api-keys", {
    "name": "B33 Revocable Key",
    "capabilities": ["knowledge_base:read", "knowledge_base:delete"],
    "expiresAt": future,
}, owner_a)
must(code == 201 and key_resp.get("token"), f"create key: {code} {key_resp}")
raw_api_key = key_resp["token"]
api_key_id = key_resp["apiKey"]["id"]
api_key_hdr = {"Authorization": "Bearer " + raw_api_key}

# Verify key works before revocation
code, _, _ = req("GET", "/me", headers=api_key_hdr)
must(code == 200, f"api key /me before revoke = {code}")

# Negative auth checks: API key and non-admin member rejected (403)
for label, hdr in (("api_key", api_key_hdr), ("member", reviewer_a)):
    for method, ep, payload in (
        ("GET", "/access-reviews/findings", None),
        ("POST", "/access-reviews", {"name": "Denied", "dueAt": future}),
        ("GET", "/access-reviews/export?format=json", None),
    ):
        code, _, _ = req(method, ep, payload, hdr)
        must(code == 403, f"{label} {method} {ep} = {code}, want 403")

# 1. Findings detect risks without auto-revoking
code, _, findings_resp = req("GET", "/access-reviews/findings?inactiveDays=90", headers=owner_a)
must(code == 200, f"findings = {code} {findings_resp}")
cats = {f["category"] for f in findings_resp["findings"]}
for expected in ("single_owner_tenant", "ownerless_kb"):
    must(expected in cats, f"expected finding {expected} in {cats}")

# 2. Create campaign assigned to b33-reviewer
code, _, camp = req("POST", "/access-reviews", {
    "name": "B33 Live Compliance Review",
    "scopeType": "tenant",
    "cycle": "quarterly",
    "reviewerId": "b33-reviewer",
    "dueAt": future,
    "staleDays": 90,
}, owner_a)
must(code == 201 and camp["status"] == "OPEN", f"create campaign: {code} {camp}")
camp_id = camp["id"]

# Cross-tenant GET & export must return 404
code, _, _ = req("GET", f"/access-reviews/{camp_id}", headers=owner_b)
must(code == 404, f"cross-tenant campaign get = {code}, want 404")
code, _, _ = req("GET", f"/access-reviews/export?format=json&campaignId={camp_id}", headers=owner_b)
must(code == 404, f"cross-tenant campaign export = {code}, want 404")

# Assigned reviewer can fetch campaign items
code, _, detail = req("GET", f"/access-reviews/{camp_id}", headers=reviewer_a)
must(code == 200 and len(detail["items"]) > 0, f"reviewer get campaign = {code} {detail}")

# Exception must require reason & future expiry
first_item = detail["items"][0]
code, _, _ = req("POST", f"/access-reviews/{camp_id}/items/{first_item['id']}/decision", {"decision": "exception"}, owner_a)
must(code == 400, f"exception without reason/expiry = {code}, want 400")

# Decide every item: revoke stale user & API key, mark exception on reviewer, confirm rest
for item in detail["items"]:
    sid = item["subjectId"]
    stype = item["subjectType"]
    if stype == "tenant_member" and sid == "b33-stale-user":
        payload = {"decision": "revoke", "reason": "inactive account"}
    elif stype == "api_key" and sid == api_key_id:
        payload = {"decision": "revoke", "reason": "overprivileged key"}
    elif stype == "tenant_member" and sid == "b33-reviewer":
        payload = {"decision": "exception", "reason": "temporary reviewer window", "exceptionExpiresAt": future}
    else:
        payload = {"decision": "confirm", "reason": "verified"}
    code, _, res = req("POST", f"/access-reviews/{camp_id}/items/{item['id']}/decision", payload, owner_a)
    must(code == 200, f"decide {stype}:{sid} = {code} {res}")

# Immediate revocation verification (NO TTL wait!):
# 1) Revoked user's active session immediately fails with 401
code, _, _ = req("GET", "/me", headers=stale_a)
must(code == 401, f"revoked user session /me = {code}, want 401")
# 2) Revoked API key immediately fails with 401
code, _, _ = req("GET", "/me", headers=api_key_hdr)
must(code == 401, f"revoked api key /me = {code}, want 401")

# Complete campaign & verify ListCampaigns SQL summary aggregation under RLS enforce
code, _, done = req("POST", f"/access-reviews/{camp_id}/complete", headers=owner_a)
must(code == 200 and done["status"] == "COMPLETED" and done["summary"]["pendingItems"] == 0, f"complete campaign = {code} {done}")

code, _, listed_camps = req("GET", "/access-reviews", headers=owner_a)
must(code == 200 and any(c["id"] == camp_id and c["summary"]["totalItems"] == len(detail["items"]) and c["summary"]["revokedItems"] >= 2 for c in listed_camps.get("items", [])), f"list campaigns summary mismatch: {code} {listed_camps}")

# Verify JSON & CSV exports: tenant isolated, zero plaintext secret, CSV formula neutralized
code, hdrs, json_bytes = req("GET", "/access-reviews/export?format=json", headers=owner_a, raw_bytes=True)
must(code == 200, f"export json = {code}")
json_text = json_bytes.decode("utf-8")
must("b33-tenant-b" not in json_text and "b33-owner-b" not in json_text, "cross-tenant leak in JSON export")
must(raw_api_key not in json_text, "plaintext API key leaked in JSON export")
must(key_resp["apiKey"]["keyPrefix"] in json_text, "API key prefix missing in JSON export")

code, hdrs, csv_bytes = req("GET", f"/access-reviews/export?format=csv&campaignId={camp_id}", headers=owner_a, raw_bytes=True)
must(code == 200 and "text/csv" in hdrs.get("Content-Type", ""), f"export csv = {code} {hdrs}")
csv_text = csv_bytes.decode("utf-8")
must("'=HYPERLINK" in csv_text, "CSV formula injection not neutralized")
must(raw_api_key not in csv_text and "b33-tenant-b" not in csv_text, "secret or cross-tenant leak in CSV export")

# Verify durable Postgres audit events
code, _, audit_camp = req("GET", "/audit?resourceType=access_review&limit=50", headers=owner_a)
camp_actions = {row["action"] for row in audit_camp["items"]}
for expected in ("access_review_created", "access_review_completed", "access_review_exported"):
    must(expected in camp_actions, f"missing audit action {expected} in {camp_actions}")

code, _, audit_items = req("GET", "/audit?resourceType=access_review_item&limit=50", headers=owner_a)
item_actions = {row["action"] for row in audit_items["items"]}
for expected in ("access_review_confirmed", "access_review_revoked", "access_review_exception"):
    must(expected in item_actions, f"missing item audit action {expected} in {item_actions}")

print("All B33 access review, immediate revocation, export isolation, and audit checks passed.")
PY

step "verify zero RLS shadow violations"
violations="$(psql_exec "SELECT count(*) FROM rls_shadow_violations")"
[[ "$violations" == "0" ]] || fail "rls_shadow_violations = $violations, want 0"

printf '\nB33 acceptance passed.\n'
