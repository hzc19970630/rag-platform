#!/usr/bin/env bash
# B32 Legal Holds, Retention Policies & eDiscovery live acceptance against an
# isolated PostgreSQL + Redis + MinIO + API + Worker stack under
# TENANT_RLS_MODE=enforce. Leaves any existing local Compose stack untouched.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

project="rag-acc-b32-$$"
api_port="${B32_API_PORT:-18084}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir="$(mktemp -d)"
override_file="$tmp_dir/b32-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b32-app-pass"
rls_maint_pass="b32-maint-pass"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B32 acceptance failed: %s\n' "$*" >&2; exit 1; }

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
      EDISCOVERY_DOWNLOAD_TTL_SECONDS: "4"
      RATE_LIMIT_BACKEND: memory
      RATE_LIMIT_PER_MINUTE: "600"
      TABLEHOUSE_URL: ""
  worker:
    depends_on: !override
      postgres:
        condition: service_healthy
      redis:
        condition: service_healthy
      minio:
        condition: service_healthy
    environment:
      APP_ENV: development
      TENANT_RLS_MODE: enforce
      DATABASE_URL: postgres://rag_app:${rls_app_pass}@postgres:5432/${pg_db}?sslmode=disable
      MAINTENANCE_DATABASE_URL: postgres://rag_maintenance:${rls_maint_pass}@postgres:5432/${pg_db}?sslmode=disable
      RECONCILE_INTERVAL_SECONDS: "2"
      EDISCOVERY_DOWNLOAD_TTL_SECONDS: "4"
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
  docker image rm -f "${project}-api" "${project}-worker" "${project}-migrate" "${project}-seed" >/dev/null 2>&1 || true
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

step "configure enforce RLS roles and seed B32 multi-tenant & dual-control fixture"
"${compose[@]}" exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 <<SQL
ALTER ROLE rag_app WITH LOGIN PASSWORD '${rls_app_pass}';
ALTER ROLE rag_maintenance WITH LOGIN PASSWORD '${rls_maint_pass}';
GRANT USAGE ON SCHEMA public TO rag_app, rag_maintenance;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO rag_app, rag_maintenance;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO rag_app, rag_maintenance;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO rag_app, rag_maintenance;

INSERT INTO tenants (id, name) VALUES ('b32-tenant-b', 'Tenant B') ON CONFLICT (id) DO NOTHING;
INSERT INTO users (id, email, display_name) VALUES
  ('b32-admin-2', 'admin2@b32.test', 'Second Admin'),
  ('b32-viewer', 'viewer@b32.test', 'Viewer User'),
  ('b32-owner-b', 'owner-b@b32.test', 'Tenant B Owner')
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role) VALUES
  ('dev-tenant', 'b32-admin-2', 'admin'),
  ('dev-tenant', 'b32-viewer', 'viewer'),
  ('b32-tenant-b', 'b32-owner-b', 'owner')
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
curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null || fail "isolated API failed to start"

step "run B32 legal hold enforcement, dual-control release, retention policy, and async eDiscovery verification"
python3 - "$base" "$project" "$override_file" "$pg_user" "$pg_db" <<'PY'
import hashlib
import io
import json
import subprocess
import sys
import time
import urllib.error
import urllib.request
import zipfile

base, project, override_file, pg_user, pg_db = sys.argv[1:6]

def psql(sql):
    cmd = [
        "docker", "compose", "-p", project, "--env-file", ".env.example",
        "-f", "deploy/docker-compose/docker-compose.yml", "-f", override_file,
        "exec", "-T", "postgres", "psql", "-U", pg_user, "-d", pg_db, "-v", "ON_ERROR_STOP=1", "-Atc", sql,
    ]
    return subprocess.check_output(cmd, text=True).strip()

def req(method, path, body=None, headers=None, raw_bytes=False):
    hdrs = dict(headers or {})
    data = None
    if body is not None:
        if isinstance(body, (bytes, bytearray)):
            data = bytes(body)
        else:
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

def upload_txt(kb_id, filename, content_str, headers, doc_id=None):
    boundary = "----B32AcceptanceBoundary"
    parts = []
    if doc_id:
        parts.append(f'--{boundary}\r\nContent-Disposition: form-data; name="document_id"\r\n\r\n{doc_id}\r\n'.encode())
    parts.append(
        f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{filename}"\r\nContent-Type: text/plain\r\n\r\n{content_str}\r\n'.encode()
    )
    parts.append(f"--{boundary}--\r\n".encode())
    body = b"".join(parts)
    hdrs = dict(headers)
    hdrs["Content-Type"] = f"multipart/form-data; boundary={boundary}"
    return req("POST", f"/knowledge-bases/{kb_id}/documents", body, hdrs)

def must(cond, msg):
    if not cond:
        raise AssertionError(msg)

def login(uid, tid):
    code, _, body = req("POST", "/auth/dev-login", {"userId": uid, "tenantId": tid})
    must(code == 200 and body.get("token"), f"login {uid}/{tid}: {code} {body}")
    return {"Authorization": "Bearer " + body["token"]}

owner_a = login("dev-user", "dev-tenant")
admin2_a = login("b32-admin-2", "dev-tenant")
viewer_a = login("b32-viewer", "dev-tenant")
owner_b = login("b32-owner-b", "b32-tenant-b")

# Create KB in tenant A and KB in tenant B
code, _, kb_a = req("POST", "/knowledge-bases", {"name": "Legal Matter KB", "description": "B32"}, owner_a)
must(code == 201, f"create kb A: {code} {kb_a}")
kb_a_id = kb_a["id"]
code, _, kb_b = req("POST", "/knowledge-bases", {"name": "Tenant B Secret KB", "description": "B32"}, owner_b)
must(code == 201, f"create kb B: {code} {kb_b}")
kb_b_id = kb_b["id"]

# Upload held document (2 versions), unheld document, and Tenant B document
code, _, up1 = upload_txt(kb_a_id, "matter-contract.txt", "Version 1 confidential contract clause.", owner_a)
must(code in (200, 201, 202), f"upload held v1: {code} {up1}")
held_doc_id = up1["document"]["id"]
ver1_id = up1["version"]["id"]

code, _, up2 = upload_txt(kb_a_id, "matter-contract.txt", "Version 2 amended indemnity clause.", owner_a, doc_id=held_doc_id)
must(code in (200, 201, 202), f"upload held v2: {code} {up2}")

code, _, up_unheld = upload_txt(kb_a_id, "ephemeral-notes.txt", "Unheld document to be purged.", owner_a)
must(code in (200, 201, 202), f"upload unheld: {code} {up_unheld}")
unheld_doc_id = up_unheld["document"]["id"]

code, _, up_b = upload_txt(kb_b_id, "tenant-b-secret.txt", "TENANT-B-CONFIDENTIAL-BYTES", owner_b)
must(code in (200, 201, 202), f"upload tenant B: {code} {up_b}")
doc_b_id = up_b["document"]["id"]

# Seed one chunk + citation on held_doc so eDiscovery verifies parsed text & citations too
psql(f"""
INSERT INTO chunks (id, tenant_id, knowledge_base_id, document_version_id, ordinal, content, content_hash, heading_path, status)
VALUES ('chk-b32-1', 'dev-tenant', '{kb_a_id}', '{ver1_id}', 0, 'Parsed contract evidence clause 7.', 'hchk1', 'Clause 7', 'EMBEDDED')
ON CONFLICT (id) DO NOTHING;
INSERT INTO conversations (id, tenant_id, knowledge_base_id, user_id, title)
VALUES ('conv-b32-1', 'dev-tenant', '{kb_a_id}', 'dev-user', 'Legal review')
ON CONFLICT (id) DO NOTHING;
INSERT INTO messages (id, conversation_id, tenant_id, knowledge_base_id, user_id, request_id, role, content, status)
VALUES ('msg-b32-1', 'conv-b32-1', 'dev-tenant', '{kb_a_id}', 'dev-user', 'req-b32', 'assistant', 'Cited clause 7 [1].', 'COMPLETED')
ON CONFLICT (id) DO NOTHING;
INSERT INTO message_citations (id, message_id, tenant_id, knowledge_base_id, document_id, document_version_id, chunk_id, citation_index, rank, score, quote)
VALUES ('cit-b32-1', 'msg-b32-1', 'dev-tenant', '{kb_a_id}', '{held_doc_id}', '{ver1_id}', 'chk-b32-1', 1, 1, 0.99, 'Parsed contract evidence clause 7.')
ON CONFLICT (id) DO NOTHING;
""")

# 1. Configure tenant retention policy (keep_metadata_only + dual-control release enabled)
code, _, pol = req("PUT", "/retention-policies", {
    "retentionDays": 14,
    "expiryAction": "keep_metadata_only",
    "autoExpireDays": 0,
    "dualControlRelease": True,
}, owner_a)
must(code == 200 and pol["expiryAction"] == "keep_metadata_only" and pol["dualControlRelease"] is True, f"put policy: {code} {pol}")

# 2. Place legal hold on held_doc (inherits dualControl=true)
code, _, hold = req("POST", "/legal-holds", {
    "scopeType": "document",
    "scopeId": held_doc_id,
    "caseNumber": "CASE-B32-2026",
    "reason": "Regulatory preservation order",
    "custodian": "dev-user",
}, owner_a)
must(code == 201 and hold["dualControl"] is True and hold["effectiveActive"] is True, f"create hold: {code} {hold}")
hold_id = hold["id"]

# Negative auth checks: viewer cannot manage holds or exports
code, _, _ = req("GET", "/legal-holds", headers=viewer_a)
must(code == 403, f"viewer GET /legal-holds = {code}, want 403")
code, _, _ = req("POST", "/ediscovery/exports", {"legalHoldId": hold_id}, viewer_a)
must(code == 403, f"viewer POST /ediscovery/exports = {code}, want 403")

# 3. API DELETE document & DELETE KB must return 409 legal_hold_active!
code, _, err_doc = req("DELETE", f"/documents/{held_doc_id}", headers=owner_a)
must(code == 409 and err_doc.get("error") == "legal_hold_active", f"DELETE held doc = {code} {err_doc}")
code, _, err_kb = req("DELETE", f"/knowledge-bases/{kb_a_id}", headers=owner_a)
must(code == 409 and err_kb.get("error") == "legal_hold_active", f"DELETE held kb = {code} {err_kb}")

# 4. Async eDiscovery export -> worker packages ZIP -> verify EVERY file against manifest.sha256!
code, _, _ = req("POST", "/ediscovery/exports", {"documentIds": [doc_b_id]}, owner_a)
must(code == 404, f"cross-tenant export should return 404, got {code}")

code, _, exp = req("POST", "/ediscovery/exports", {"legalHoldId": hold_id}, owner_a)
must(code == 202 and exp["status"] == "QUEUED", f"queue export = {code} {exp}")
exp_id = exp["id"]

# Poll worker until COMPLETED
ready = None
for _ in range(30):
    code, _, cur = req("GET", f"/ediscovery/exports/{exp_id}", headers=owner_a)
    must(code == 200, f"poll export = {code} {cur}")
    if cur["status"] == "COMPLETED":
        ready = cur
        break
    must(cur["status"] != "FAILED", f"export failed: {cur}")
    time.sleep(1)
must(ready is not None, "worker did not complete ediscovery export in time")
must(ready["documentCount"] == 1 and ready["versionCount"] == 2 and ready["citationCount"] >= 1 and ready["auditEventCount"] >= 1, f"unexpected export counts: {ready}")

# Cross-tenant export inspection fails with 404
code, _, _ = req("GET", f"/ediscovery/exports/{exp_id}", headers=owner_b)
must(code == 404, f"cross-tenant GET export = {code}, want 404")

# Issue short-lived download link -> download ZIP -> verify bundle & per-file SHA-256!
code, _, link = req("POST", f"/ediscovery/exports/{exp_id}/download-link", headers=owner_a)
must(code == 200 and link.get("downloadUrl"), f"issue download link: {code} {link}")
dl_path = link["downloadUrl"].replace("/api/v1", "", 1)

# Different admin cannot reuse owner_a's signed download link
code, _, _ = req("GET", dl_path, headers=admin2_a, raw_bytes=True)
must(code == 403, f"reused token by another admin = {code}, want 403")

code, hdrs, zip_bytes = req("GET", dl_path, headers=owner_a, raw_bytes=True)
must(code == 200, f"download bundle = {code}")
actual_bundle_sha = hashlib.sha256(zip_bytes).hexdigest()
must(actual_bundle_sha == ready["bundleSha256"], f"bundle sha mismatch: {actual_bundle_sha} != {ready['bundleSha256']}")

with zipfile.ZipFile(io.BytesIO(zip_bytes)) as zf:
    files = {name: zf.read(name) for name in zf.namelist()}
    for required in ("scope_declaration.json", "metadata/documents.jsonl", "metadata/versions.jsonl", "metadata/citations.jsonl", "metadata/audit_logs.jsonl", "manifest.json", "manifest.sha256"):
        must(required in files, f"missing {required} in ZIP")
    manifest_lines = [line for line in files["manifest.sha256"].decode("utf-8").splitlines() if line.strip()]
    must(len(manifest_lines) >= 9, f"expected >= 9 files in manifest.sha256, got {len(manifest_lines)}")
    for line in manifest_lines:
        want_hex, path_name = line.split("  ", 1)
        must(path_name in files, f"manifest references missing file {path_name}")
        got_hex = hashlib.sha256(files[path_name]).hexdigest()
        must(got_hex == want_hex, f"SHA-256 mismatch for {path_name}: {got_hex} != {want_hex}")
    for name, content in files.items():
        must(b"TENANT-B-CONFIDENTIAL-BYTES" not in content and doc_b_id.encode() not in content, f"cross-tenant leak in {name}")

# Wait > EDISCOVERY_DOWNLOAD_TTL_SECONDS (4s) -> verify short-lived link expires!
time.sleep(5)
code, _, _ = req("GET", dl_path, headers=owner_a, raw_bytes=True)
must(code == 403, f"expired download link should return 403, got {code}")

# 5. Simulate retention expiration on BOTH held_doc and unheld_doc -> worker skips held_doc (and audits!), purges unheld_doc!
code, _, _ = req("DELETE", f"/documents/{unheld_doc_id}", headers=owner_a)
must(code == 204, f"delete unheld doc = {code}")
psql(f"""
UPDATE documents SET deleted_at = NOW() - INTERVAL '2 days', purge_after = NOW() - INTERVAL '1 hour'
WHERE id IN ('{held_doc_id}', '{unheld_doc_id}');
""")

# Wait for worker maintenance tick (interval 2s)
unheld_handled = False
for _ in range(15):
    meta_flag = psql(f"SELECT COALESCE(metadata_only::text, 'gone') FROM documents WHERE id = '{unheld_doc_id}'")
    if meta_flag in ("true", "t", ""):
        unheld_handled = True
        break
    time.sleep(1)
must(unheld_handled, "worker failed to apply retention policy to expired unheld document")

# Held doc MUST still have metadata_only = false and blocked purge audit logged!
held_meta = psql(f"SELECT metadata_only FROM documents WHERE id = '{held_doc_id}'")
must(held_meta in ("f", "false"), f"held doc was unexpectedly purged by worker: metadata_only={held_meta}")
blocked_purge_audits = int(psql(f"SELECT count(*) FROM audit_logs WHERE resource_id = '{held_doc_id}' AND action = 'purge' AND allowed = false AND reason LIKE '%legal_hold_active%'"))
must(blocked_purge_audits >= 1, "expected worker blocked purge audit log for held document")

# 6. Dual-control release: step 1 owner_a -> RELEASE_PENDING; self-approve -> 403; step 2 admin2_a -> RELEASED!
code, _, rel1 = req("POST", f"/legal-holds/{hold_id}/release", {"reason": "Case closed step 1"}, owner_a)
must(code == 200 and rel1["status"] == "RELEASE_PENDING" and rel1["effectiveActive"] is True, f"release step 1: {code} {rel1}")

code, _, _ = req("POST", f"/legal-holds/{hold_id}/release", {"reason": "Self approve attempt"}, owner_a)
must(code == 403, f"self-approve dual control = {code}, want 403")

# Still blocked while RELEASE_PENDING
code, _, err_pending = req("POST", f"/documents/{held_doc_id}/purge", headers=owner_a)
must(code == 409 and err_pending.get("error") == "legal_hold_active", f"purge during RELEASE_PENDING = {code} {err_pending}")

code, _, rel2 = req("POST", f"/legal-holds/{hold_id}/release", {"reason": "Legal counsel second sign-off"}, admin2_a)
must(code == 200 and rel2["status"] == "RELEASED" and rel2["effectiveActive"] is False, f"release step 2: {code} {rel2}")

# 7. After release, worker automatically resumes retention policy on held_doc (keep_metadata_only -> metadata_only=true)!
resumed = False
for _ in range(15):
    flag = psql(f"SELECT metadata_only FROM documents WHERE id = '{held_doc_id}'")
    if flag in ("t", "true"):
        resumed = True
        break
    time.sleep(1)
must(resumed, "retention policy did not resume on released document")

print("All B32 legal hold, dual-control release, worker retention, object guard, and SHA-256 eDiscovery checks passed.")
PY

step "verify zero RLS shadow violations"
violations="$(psql_exec "SELECT count(*) FROM rls_shadow_violations")"
[[ "$violations" == "0" ]] || fail "rls_shadow_violations = $violations, want 0"

printf '\nB32 acceptance passed.\n'
