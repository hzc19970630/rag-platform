#!/usr/bin/env bash
# B18 Evidence Provenance Audit Enhancement live acceptance against an isolated
# PostgreSQL (TENANT_RLS_MODE=enforce) + Redis + MinIO + Docreader + Worker + API
# stack, verifying W3C PROV-O JSON-LD/Turtle export, HMAC-SHA256 offline verification,
# point-in-time evidence snapshots, drift tracking, B32 metadata_only redaction,
# M3 refusal zero-regression, RBAC, and cross-tenant isolation.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  printf 'B18 acceptance failed: python3 or python is required\n' >&2
  exit 1
fi

project="rag-acc-b18-$$"
api_port="${B18_API_PORT:-18090}"
base="http://127.0.0.1:${api_port}/api/v1"
tmp_dir=".tmp-b18-acc-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b18-acc.compose.yml"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b18-app-pass"
rls_maint_pass="b18-maint-pass"
audit_hmac_key="b18-acceptance-audit-hmac-secret-32b"

docreader_override=""
if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
  docreader_override="    image: docker-compose-docreader:latest"
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B18_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B18_APP_IMAGE}"
  build_flag=""
fi

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B18 acceptance failed: %s\n' "$*" >&2; exit 1; }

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
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-b18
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
      AUDIT_HMAC_KEY: "${audit_hmac_key}"
      AUDIT_HMAC_KID: hmac-b18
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
    printf '\n-- B18 acceptance failed; recent api/worker logs --\n' >&2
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
    owner)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b18-a" "X-Dev-User-ID: u-b18-owner" ;;
    viewer) printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b18-a" "X-Dev-User-ID: u-b18-viewer" ;;
    other)  printf '%s\n%s\n' "X-Dev-Tenant-ID: tenant-b18-b" "X-Dev-User-ID: u-b18-other" ;;
    *) fail "unknown actor $1" ;;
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

api_download() {
  local who="$1" path="$2" out_file="$3" hdr_file="$4"
  local h1 h2
  { read -r h1; read -r h2; } < <(api_hdrs "$who")
  curl -fsS -D "$hdr_file" -o "$out_file" "${base}${path}" -H "$h1" -H "$h2"
}

hdr_val() {
  local file="$1" name="$2"
  grep -i "^${name}:" "$file" | head -n1 | cut -d':' -f2- | tr -d '\r' | xargs
}

wait_doc_ready() {
  local doc_id="$1" want_ver="${2:-1}"
  for _ in $(seq 1 60); do
    local res
    res="$(api_json owner GET "/documents/${doc_id}/status")"
    local ok
    ok="$(printf '%s' "$res" | "$py" -c '
import json,sys
d = json.load(sys.stdin)
ver = d.get("version") or {}
if d.get("document",{}).get("status") == "EVIDENCE_READY" and ver.get("status") == "EVIDENCE_READY" and ver.get("version", 0) >= int(sys.argv[1]):
    print("yes")
' "$want_ver")"
    if [[ "$ok" == "yes" ]]; then
      return 0
    fi
    sleep 1
  done
  fail "document ${doc_id} v${want_ver} did not reach EVIDENCE_READY"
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
  ('tenant-b18-a', 'Regulatory Finance A', NOW()),
  ('tenant-b18-b', 'Regulatory Finance B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-b18-owner', 'owner@b18a.test', 'Owner A', NOW()),
  ('u-b18-viewer', 'viewer@b18a.test', 'Viewer A', NOW()),
  ('u-b18-other', 'owner@b18b.test', 'Owner B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-b18-a', 'u-b18-owner', 'owner', NOW()),
  ('tenant-b18-a', 'u-b18-viewer', 'viewer', NOW()),
  ('tenant-b18-b', 'u-b18-other', 'owner', NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

step "Starting isolated API and worker (TENANT_RLS_MODE=enforce + HMAC signing)"
dc up -d api worker
for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:${api_port}/healthz" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "api did not become healthy"
  sleep 1
done

step "1/5 Uploading document v1 and generating grounded answer with citation"
kb_id="$(api_json owner POST "/knowledge-bases" '{"name":"B18 Regulatory Provenance KB","description":"acceptance"}' \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

printf '# AML Policy v1\n\nThe mandatory AML reporting threshold is 50000 RMB under clause alpha. Confidential addendum: REDACT-SECRET-TOKEN-991.\n' > "$tmp_dir/aml-policy.md"
doc_id="$(curl -fsS -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b18-a" -H "X-Dev-User-ID: u-b18-owner" \
  -F "file=@${tmp_dir}/aml-policy.md;type=text/markdown" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["document"]["id"])')"
wait_doc_ready "$doc_id" 1

sleep 2
ts_after_v1="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
sleep 1

sess_id="$(api_json owner POST "/sessions" "{\"knowledge_base_id\":\"${kb_id}\",\"title\":\"AML Audit\"}" \
  | "$py" -c 'import json,sys; print(json.load(sys.stdin)["id"])')"

# Ask a grounded question (SSE response; read assistant message from session history).
curl -fsS -X POST "${base}/sessions/${sess_id}/messages" \
  -H "X-Dev-Tenant-ID: tenant-b18-a" -H "X-Dev-User-ID: u-b18-owner" \
  -H "Content-Type: application/json" \
  -d '{"query":"What is the AML reporting threshold under clause alpha?"}' > "$tmp_dir/ask1.sse"

ans_msg_id="$(api_json owner GET "/sessions/${sess_id}/messages" \
  | "$py" -c '
import json,sys
items = json.load(sys.stdin).get("items", [])
for it in reversed(items):
    m = it.get("message", {})
    if m.get("role") == "assistant":
        assert len(it.get("citations", [])) >= 1, f"expected >=1 citation, got {it}"
        print(m["id"])
        break
')"
[[ -n "$ans_msg_id" ]] || fail "grounded assistant message with citation not found"

step "2/5 Verifying Answer Provenance JSON + W3C PROV-O JSON-LD & Turtle exports + HMAC offline verification"
prov_json="$(api_json owner GET "/provenance/answers/${ans_msg_id}")"
chunk_id="$(printf '%s' "$prov_json" | "$py" -c '
import json,sys
p = json.load(sys.stdin)
assert p["textIncluded"] is False, p
assert not p["answer"].get("content"), "default includeText=false leaked content"
assert len(p["citations"]) >= 1, p
assert len(p["chunks"]) >= 1, p
assert len(p["documentVersions"]) >= 1, p
assert len(p["pipelineRuns"]) >= 1 and len(p["pipelineRuns"][0]["stages"]) >= 1, p
assert len(p["evidencePackages"]) >= 1, p
assert p["drift"]["hasDrift"] is False, p
print(p["chunks"][0]["chunkId"])
')"

api_download owner "/provenance/answers/${ans_msg_id}/export?format=jsonld" "$tmp_dir/ans.jsonld" "$tmp_dir/ans_ld.hdr"
ld_sha="$(hdr_val "$tmp_dir/ans_ld.hdr" "X-Provenance-SHA256")"
ld_sig="$(hdr_val "$tmp_dir/ans_ld.hdr" "X-Provenance-Signature")"
[[ -n "$ld_sha" && -n "$ld_sig" ]] || fail "missing X-Provenance integrity headers on jsonld export"
"$py" scripts/verify_provo_export.py "$tmp_dir/ans.jsonld" --format jsonld \
  --expected-sha256 "$ld_sha" --expected-signature "$ld_sig" --hmac-key "$audit_hmac_key"

api_download owner "/provenance/answers/${ans_msg_id}/export?format=turtle" "$tmp_dir/ans.ttl" "$tmp_dir/ans_ttl.hdr"
ttl_sha="$(hdr_val "$tmp_dir/ans_ttl.hdr" "X-Provenance-SHA256")"
ttl_sig="$(hdr_val "$tmp_dir/ans_ttl.hdr" "X-Provenance-Signature")"
"$py" scripts/verify_provo_export.py "$tmp_dir/ans.ttl" --format turtle \
  --expected-sha256 "$ttl_sha" --expected-signature "$ttl_sig" --hmac-key "$audit_hmac_key"

step "3/5 Editing chunk (B24 rev 2), uploading v2, and verifying drift + point-in-time snapshots"
api_json owner POST "/chunks/${chunk_id}/revisions" \
  '{"content":"The updated AML reporting threshold is 100000 RMB under rev 2.","reason":"regulatory revision","expectedRevision":1}' >/dev/null

# Verify chunk-edited drift is immediately visible on original answer provenance.
api_json owner GET "/provenance/answers/${ans_msg_id}" | "$py" -c '
import json,sys
p = json.load(sys.stdin)
assert p["drift"]["hasDrift"] is True and p["drift"]["chunkEditedCount"] >= 1, p["drift"]
'

# Upload document v2 -> triggers new_version_published drift.
printf '# AML Policy v2\n\nThe mandatory AML reporting threshold is now 100000 RMB under clause beta.\n' > "$tmp_dir/aml-policy-v2.md"
curl -fsS -X POST "${base}/knowledge-bases/${kb_id}/documents" \
  -H "X-Dev-Tenant-ID: tenant-b18-a" -H "X-Dev-User-ID: u-b18-owner" \
  -F "document_id=${doc_id}" -F "file=@${tmp_dir}/aml-policy-v2.md;type=text/markdown" >/dev/null
wait_doc_ready "$doc_id" 2

sleep 1
ts_after_v2="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

api_json owner GET "/provenance/answers/${ans_msg_id}" | "$py" -c '
import json,sys
p = json.load(sys.stdin)
assert p["drift"]["hasDrift"] is True and p["drift"]["newVersionCount"] >= 1, p["drift"]
'

# Point-in-time snapshot at ts_after_v1 -> resolves v1 and chunk rev 1!
api_json owner GET "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v1}&documentId=${doc_id}" | "$py" -c '
import json,sys
s = json.load(sys.stdin)
assert s["totalDocuments"] == 1, s
d = s["documents"][0]
assert d["activeVersionNumber"] == 1 and d["driftStatus"] == "new_version_published", d
assert len(s.get("chunks", [])) >= 1 and s["chunks"][0]["activeRevision"] == 1, s
'

# Point-in-time snapshot at ts_after_v2 -> resolves v2 and unchanged!
api_json owner GET "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v2}" | "$py" -c '
import json,sys
s = json.load(sys.stdin)
assert s["totalDocuments"] == 1 and s["documents"][0]["activeVersionNumber"] == 2 and s["documents"][0]["driftStatus"] == "unchanged", s
'

# Export snapshot at ts_after_v1 as signed PROV-O JSON-LD & Turtle and verify offline.
api_download owner "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v1}&format=jsonld" "$tmp_dir/snap.jsonld" "$tmp_dir/snap_ld.hdr"
"$py" scripts/verify_provo_export.py "$tmp_dir/snap.jsonld" --format jsonld \
  --expected-sha256 "$(hdr_val "$tmp_dir/snap_ld.hdr" "X-Provenance-SHA256")" \
  --expected-signature "$(hdr_val "$tmp_dir/snap_ld.hdr" "X-Provenance-Signature")" \
  --hmac-key "$audit_hmac_key"

api_download owner "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v1}&format=turtle" "$tmp_dir/snap.ttl" "$tmp_dir/snap_ttl.hdr"
"$py" scripts/verify_provo_export.py "$tmp_dir/snap.ttl" --format turtle \
  --expected-sha256 "$(hdr_val "$tmp_dir/snap_ttl.hdr" "X-Provenance-SHA256")" \
  --expected-signature "$(hdr_val "$tmp_dir/snap_ttl.hdr" "X-Provenance-Signature")" \
  --hmac-key "$audit_hmac_key"

step "4/5 Verifying B32 metadata_only retention redaction and M3 refusal zero-regression"
# Simulate B32 retention content purge (metadata_only=true).
psql_exec "UPDATE documents SET metadata_only = true, purged_content_at = NOW() WHERE id = '${doc_id}';" >/dev/null

api_download owner "/provenance/answers/${ans_msg_id}/export?format=jsonld&includeText=true" "$tmp_dir/meta.jsonld" "$tmp_dir/meta.hdr"
"$py" scripts/verify_provo_export.py "$tmp_dir/meta.jsonld" --format jsonld \
  --expected-sha256 "$(hdr_val "$tmp_dir/meta.hdr" "X-Provenance-SHA256")" \
  --expected-signature "$(hdr_val "$tmp_dir/meta.hdr" "X-Provenance-Signature")" \
  --hmac-key "$audit_hmac_key"
"$py" -c '
import sys
raw = open(sys.argv[1], "r", encoding="utf-8").read()
assert "metadata_only" in raw and "contentPurged" in raw, "expected metadata_only markers"
assert "REDACT-SECRET-TOKEN-991" not in raw, "metadata_only document text leaked!"
' "$tmp_dir/meta.jsonld"

# Ask an unanswerable question to verify M3 refusal still works and exports valid PROV-O.
curl -fsS -X POST "${base}/sessions/${sess_id}/messages" \
  -H "X-Dev-Tenant-ID: tenant-b18-a" -H "X-Dev-User-ID: u-b18-owner" \
  -H "Content-Type: application/json" \
  -d '{"query":"zzzz_unmatched_quantum_mars_token_999"}' > "$tmp_dir/ask_refuse.sse"

ref_msg_id="$(api_json owner GET "/sessions/${sess_id}/messages" \
  | "$py" -c '
import json,sys
for it in reversed(json.load(sys.stdin).get("items", [])):
    m = it.get("message", {})
    if m.get("role") == "assistant" and m.get("status") == "REFUSED":
        print(m["id"])
        break
')"
[[ -n "$ref_msg_id" ]] || fail "expected REFUSED assistant message for out-of-scope query"
api_download owner "/provenance/answers/${ref_msg_id}/export?format=jsonld" "$tmp_dir/ref.jsonld" "$tmp_dir/ref.hdr"
"$py" scripts/verify_provo_export.py "$tmp_dir/ref.jsonld" --format jsonld \
  --expected-sha256 "$(hdr_val "$tmp_dir/ref.hdr" "X-Provenance-SHA256")" \
  --expected-signature "$(hdr_val "$tmp_dir/ref.hdr" "X-Provenance-Signature")" \
  --hmac-key "$audit_hmac_key"

step "5/5 Verifying RBAC, cross-tenant isolation, and zero RLS shadow violations"
viewer_ans_code="$(api_status viewer GET "/provenance/answers/${ans_msg_id}")"
[[ "$viewer_ans_code" == "403" ]] || fail "viewer accessing another user's answer provenance returned ${viewer_ans_code}, want 403"

viewer_snap_code="$(api_status viewer GET "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v1}")"
[[ "$viewer_snap_code" == "403" ]] || fail "viewer querying KB snapshot returned ${viewer_snap_code}, want 403"

other_ans_code="$(api_status other GET "/provenance/answers/${ans_msg_id}")"
[[ "$other_ans_code" == "404" ]] || fail "cross-tenant answer provenance returned ${other_ans_code}, want 404"

other_snap_code="$(api_status other GET "/provenance/snapshots?knowledgeBaseId=${kb_id}&at=${ts_after_v1}")"
[[ "$other_snap_code" == "404" ]] || fail "cross-tenant snapshot returned ${other_snap_code}, want 404"

rls_violations="$(psql_exec "SELECT COUNT(*) FROM rls_shadow_violations")"
[[ "$rls_violations" == "0" ]] || fail "rls_shadow_violations=${rls_violations}, want 0"

printf '\nB18 acceptance PASSED: W3C PROV-O JSON-LD/Turtle export + HMAC offline verification + B24/v2 drift + point-in-time snapshots + B32 metadata_only redaction + M3 refusal + RBAC/RLS verified.\n'
