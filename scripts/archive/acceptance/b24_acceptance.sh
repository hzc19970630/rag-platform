#!/usr/bin/env bash
# B24 acceptance: immutable chunk revisions, selective child-chunk re-embedding,
# projection stale marking + update intent, rollback activation, guards & audit.
# Requires a development-identity compose stack built from current source.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

base_url="http://localhost:${API_PORT:-8082}"
tmp_dir="$(mktemp -d)"
kb_id=""
api_key_id=""
dev=(-H 'X-Dev-User-ID: dev-user' -H 'X-Dev-Tenant-ID: dev-tenant')
viewer=(-H 'X-Dev-User-ID: viewer-a' -H 'X-Dev-Tenant-ID: dev-tenant')
other=(-H 'X-Dev-User-ID: other-user' -H 'X-Dev-Tenant-ID: other-tenant')
compose=(docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml)

fail() { printf 'B24 acceptance failed: %s\n' "$*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

cleanup() {
  if [[ -n "$api_key_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base_url/api/v1/api-keys/$api_key_id" "${dev[@]}" || true
  fi
  if [[ -n "$kb_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base_url/api/v1/knowledge-bases/$kb_id" "${dev[@]}" || true
  fi
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

python_bin="${PYTHON_BIN:-python}"
if ! "$python_bin" -c 'import sys' >/dev/null 2>&1; then python_bin=python3; fi

request() {
  local method="$1" path="$2" expected="$3" output="$4"
  shift 4
  local code
  code="$(curl -sS -o "$output" -w '%{http_code}' -X "$method" "$base_url$path" "$@")"
  if [[ "$code" != "$expected" ]]; then
    printf 'expected %s %s, got %s: ' "$method" "$path" "$code" >&2
    cat "$output" >&2
    exit 1
  fi
}

json() { "$python_bin" -c "import json,sys; d=json.load(open(sys.argv[1], encoding='utf-8')); print(eval(sys.argv[2], {'d': d, 'json': json}))" "$2" "$1"; }

psql_value() {
  "${compose[@]}" exec -T postgres psql -U "${POSTGRES_USER:-rag_platform}" -d "${POSTGRES_DB:-rag_platform}" -Atc "$1"
}

curl -fsS "$base_url/readyz" | grep -q '"status":"ok"'

step "create KB and upload two-section document"
request POST /api/v1/knowledge-bases 201 "$tmp_dir/kb.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"B24 Acceptance $(date +%s)\",\"presetName\":\"general-enterprise\",\"presetVersion\":\"1.0.0\"}"
kb_id="$(json 'd["id"]' "$tmp_dir/kb.json")"

request POST "/api/v1/knowledge-bases/$kb_id/members" 201 "$tmp_dir/member.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"viewer-a","role":"viewer"}'

cat > "$tmp_dir/b24.md" <<'EOF'
# Retention Standard

## Alpha Section

Original financial audit retention rule requires ZXQOLD9911 days of immutable ledger archival across all regulated ledgers, disaster recovery replicas, regional archive vaults, audit trail manifests, and quarterly verification snapshots under enterprise compliance controls. Detailed reconciliation procedures mandate cryptographic checksum logging, immutable snapshot verification, secondary escrow replication across geographically isolated availability zones, formal sign-off by compliance officers, and documented retention policy attestations for every quarterly close cycle across global subsidiaries and core ledger clusters.

## Beta Section

Sibling engineering runbook specifies ZXQSIB8822 hours for scheduled backup checksum validation, cold-storage restoration testing, replica lag threshold alerting, and automated integrity reporting across distributed storage volumes and multi-region failover enclaves. Operators must run verification drills on isolated staging volumes, inspect object manifest digests against immutable storage logs, record recovery point metrics, validate encryption key wrapping states, and escalate any degraded block checksum variance to the infrastructure on-call rotation immediately upon detection.
EOF

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/upload.json" "${dev[@]}" \
  -H "Idempotency-Key: b24-$(date +%s)" -F "file=@$tmp_dir/b24.md;type=text/markdown"
doc_id="$(json 'd["document"]["id"]' "$tmp_dir/upload.json")"
version_id="$(json 'd["version"]["id"]' "$tmp_dir/upload.json")"

status=""
for _ in $(seq 1 120); do
  request GET "/api/v1/documents/$doc_id" 200 "$tmp_dir/doc.json" "${dev[@]}"
  status="$(json 'd["document"]["status"]' "$tmp_dir/doc.json")"
  [[ "$status" == "EVIDENCE_READY" ]] && break
  [[ "$status" == "FAILED" ]] && fail "document ingestion failed"
  sleep 2
done
[[ "$status" == "EVIDENCE_READY" ]] || fail "document did not become EVIDENCE_READY (status=$status)"

request GET "/api/v1/documents/$doc_id/chunks?limit=50" 200 "$tmp_dir/chunks.json" "${dev[@]}"
c0_id="$(json 'next((c["chunkId"] for c in d["items"] if c.get("editable") and "ZXQOLD9911" in c["content"]), "")' "$tmp_dir/chunks.json")"
c1_id="$(json 'next((c["chunkId"] for c in d["items"] if c.get("editable") and "ZXQSIB8822" in c["content"]), "")' "$tmp_dir/chunks.json")"
parent_id="$(json 'next((c["parentId"] for c in d["items"] if c["chunkId"] == "'"$c0_id"'"), "")' "$tmp_dir/chunks.json")"
[[ -n "$c0_id" && -n "$c1_id" && "$c0_id" != "$c1_id" && -n "$parent_id" ]] || fail "failed to resolve two distinct editable child chunks + parent"

c0_vec_before="$(psql_value "SELECT md5(COALESCE(embedding::text,'')) FROM chunks WHERE id = '$c0_id'")"
c1_vec_before="$(psql_value "SELECT md5(COALESCE(embedding::text,'')) FROM chunks WHERE id = '$c1_id'")"
c1_hash_before="$(psql_value "SELECT content_hash FROM chunks WHERE id = '$c1_id'")"
pkg_hash_before="$(psql_value "SELECT content_hash FROM evidence_packages WHERE document_version_id = '$version_id' AND status = 'EVIDENCE_READY'")"

step "verify initial search finds ZXQOLD9911 at r1"
request POST /api/v1/search 200 "$tmp_dir/search-r1.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"ZXQOLD9911\"}"
[[ "$(json 'any(it["chunkId"] == "'"$c0_id"'" and it.get("chunkRevision", 1) == 1 for it in d["items"])' "$tmp_dir/search-r1.json")" == "True" ]] \
  || fail "initial search did not match c0 at revision 1"

step "enable wiki projection and build initial wiki generation"
request PATCH "/api/v1/knowledge-bases/$kb_id" 200 "$tmp_dir/kb-wiki.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"indexing_strategy":{"vector_enabled":true,"keyword_enabled":true,"wiki_enabled":true,"graph_enabled":false,"required_capabilities":["evidence"]}}'
request POST "/api/v1/knowledge-bases/$kb_id/wiki/rebuild" 202 "$tmp_dir/wiki-start-1.json" "${dev[@]}"
wiki_run_1=""
wiki_st=""
for _ in $(seq 1 60); do
  request GET "/api/v1/knowledge-bases/$kb_id/projection" 200 "$tmp_dir/proj-1.json" "${dev[@]}"
  wiki_run_1="$(json 'next((r["id"] for r in d.get("runs", [])), "")' "$tmp_dir/proj-1.json")"
  wiki_st="$(json 'next((r["status"] for r in d.get("runs", [])), "")' "$tmp_dir/proj-1.json")"
  [[ "$wiki_st" == "WIKI_READY" ]] && break
  [[ "$wiki_st" == "FAILED_WIKI" ]] && fail "initial wiki build failed"
  sleep 1
done
[[ "$wiki_st" == "WIKI_READY" ]] || fail "initial wiki build did not reach WIKI_READY (last=$wiki_st)"
request GET "/api/v1/knowledge-bases/$kb_id/wiki/pages" 200 "$tmp_dir/wiki-pages-1.json" "${dev[@]}"
for pver in $("$python_bin" -c 'import json,sys; d=json.load(open(sys.argv[1])); print("\n".join(it["page"]["id"] + ":" + it["currentVersion"]["id"] for it in d.get("pages", []) if it.get("currentVersion")))' "$tmp_dir/wiki-pages-1.json"); do
  pid="${pver%%:*}"
  vid="${pver#*:}"
  request POST "/api/v1/wiki/pages/$pid/versions/$vid/review" 200 "$tmp_dir/wiki-rev-$pid.json" "${dev[@]}" \
    -H 'Content-Type: application/json' -d '{"action":"approve","note":"b24 pre-edit"}'
done
wiki_page_id="$(json 'next((it["page"]["id"] for it in d.get("pages", []) if it["page"].get("pageType") == "document"), next((it["page"]["id"] for it in d.get("pages", [])), ""))' "$tmp_dir/wiki-pages-1.json")"
wiki_ver_1="$(json 'next((it["page"].get("currentVersionId","") for it in d.get("pages", []) if it["page"]["id"] == "'"$wiki_page_id"'"), "")' "$tmp_dir/wiki-pages-1.json")"
[[ -n "$wiki_page_id" && -n "$wiki_ver_1" ]] || fail "expected document wiki page before chunk edit"

step "chat before edit captures chunkRevision=1 citation"
request POST /api/v1/sessions 201 "$tmp_dir/session.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledge_base_id\":\"$kb_id\",\"title\":\"B24 Citation Check\"}"
conv_id="$(json 'd["id"]' "$tmp_dir/session.json")"
curl -sS -N --max-time 60 "${dev[@]}" -H 'Content-Type: application/json' -d "{\"query\":\"What value is configured for ZXQOLD9911 ledger archival?\",\"requestId\":\"b24-cit-$(date +%s)\"}" \
  "$base_url/api/v1/sessions/$conv_id/messages" > "$tmp_dir/ask.sse" || true
cited_rev=""
for _ in $(seq 1 20); do
  request GET "/api/v1/sessions/$conv_id/messages" 200 "$tmp_dir/msgs.json" "${dev[@]}"
  cited_rev="$(json 'next((cit.get("chunkRevision", 0) for m in d.get("items", []) for cit in m.get("citations", []) if cit.get("chunkId") == "'"$c0_id"'"), 0)' "$tmp_dir/msgs.json")"
  [[ "$cited_rev" == "1" ]] && break
  sleep 1
done
if [[ "$cited_rev" != "1" ]]; then
  cat "$tmp_dir/ask.sse" >&2 || true
  cat "$tmp_dir/msgs.json" >&2 || true
  fail "expected pre-edit chat citation on c0 with chunkRevision=1, got $cited_rev"
fi

step "edit child chunk c0 -> r2 with expectedRevision=1"
request POST "/api/v1/chunks/$c0_id/revisions" 200 "$tmp_dir/edit-r2.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"Revised financial audit retention rule requires ZXQNEW7744 days of immutable ledger archival across all regulated ledgers, disaster recovery replicas, and quarterly verification snapshots under enterprise compliance controls.","reason":"b24 live edit","expectedRevision":1}'
[[ "$(json 'd["currentRevision"]' "$tmp_dir/edit-r2.json")" == "2" ]] || fail "expected currentRevision=2"
[[ "$(json 'd["chunkRevision"]' "$tmp_dir/edit-r2.json")" == "2" ]] || fail "expected chunkRevision=2"

c0_vec_after="$(psql_value "SELECT md5(COALESCE(embedding::text,'')) FROM chunks WHERE id = '$c0_id'")"
c1_vec_after="$(psql_value "SELECT md5(COALESCE(embedding::text,'')) FROM chunks WHERE id = '$c1_id'")"
c1_hash_after="$(psql_value "SELECT content_hash FROM chunks WHERE id = '$c1_id'")"
pkg_hash_after="$(psql_value "SELECT content_hash FROM evidence_packages WHERE document_version_id = '$version_id' AND status = 'EVIDENCE_READY'")"
update_intents="$(psql_value "SELECT count(*) FROM projection_changes WHERE tenant_id = 'dev-tenant' AND document_id = '$doc_id' AND kind = 'update'")"

[[ "$c0_vec_before" != "$c0_vec_after" ]] || fail "edited chunk vector did not update"
[[ "$c1_vec_before" == "$c1_vec_after" && "$c1_hash_before" == "$c1_hash_after" ]] || fail "sibling chunk vector/hash changed unexpectedly"
[[ -n "$pkg_hash_after" && "$pkg_hash_before" != "$pkg_hash_after" ]] || fail "evidence package digest did not refresh"
[[ "$update_intents" -ge 1 ]] || fail "projection update intent was not appended"

step "verify new keyword search hits, old keyword gone, and historical ?revision=1 served"
request POST /api/v1/search 200 "$tmp_dir/search-r2-new.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"ZXQNEW7744\"}"
[[ "$(json 'any(it["chunkId"] == "'"$c0_id"'" and it.get("chunkRevision") == 2 for it in d["items"])' "$tmp_dir/search-r2-new.json")" == "True" ]] \
  || fail "search did not match updated text ZXQNEW7744 at r2"

request POST /api/v1/search 200 "$tmp_dir/search-r2-old.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"ZXQOLD9911\"}"
[[ "$(json 'any(it["chunkId"] == "'"$c0_id"'" for it in d["items"])' "$tmp_dir/search-r2-old.json")" == "False" ]] \
  || fail "stale keyword ZXQOLD9911 still matched c0 after edit"

request GET "/api/v1/chunks/$c0_id?revision=1" 200 "$tmp_dir/chunk-r1.json" "${dev[@]}"
[[ "$(json 'd["chunkRevision"] == 1 and d["currentRevision"] == 2 and "ZXQOLD9911" in d["content"]' "$tmp_dir/chunk-r1.json")" == "True" ]] \
  || fail "historical revision ?revision=1 response mismatch"

request GET "/api/v1/chunks/$c0_id/revisions" 200 "$tmp_dir/revs.json" "${dev[@]}"
[[ "$(json 'len(d["items"]) == 2 and d["items"][0]["revision"] == 2 and d["items"][0]["current"] and d["items"][0]["reason"] == "b24 live edit" and d["items"][1]["revision"] == 1 and not d["items"][1]["current"]' "$tmp_dir/revs.json")" == "True" ]] \
  || fail "revisions history response mismatch"

step "verify historical chat citation kept r1 and wiki transitioned to STALE then rebuilds"
request GET "/api/v1/sessions/$conv_id/messages" 200 "$tmp_dir/msgs-after.json" "${dev[@]}"
[[ "$(json 'next((cit.get("chunkRevision", 0) for m in d.get("items", []) for cit in m.get("citations", []) if cit.get("chunkId") == "'"$c0_id"'"), 0)' "$tmp_dir/msgs-after.json")" == "1" ]] \
  || fail "existing chat citation must stay pinned to historical chunkRevision=1 after chunk edit"

request GET "/api/v1/wiki/pages/$wiki_page_id" 404 "$tmp_dir/wiki-stale.json" "${dev[@]}"
request GET "/api/v1/knowledge-bases/$kb_id/projection" 200 "$tmp_dir/proj-stale.json" "${dev[@]}"
[[ "$(json 'd["pages"]["stale"] >= 1' "$tmp_dir/proj-stale.json")" == "True" ]] \
  || fail "expected pages.stale >= 1 after chunk edit"
[[ "$(psql_value "SELECT status FROM wiki_pages WHERE id = '$wiki_page_id'")" == "STALE" ]] \
  || fail "expected wiki_pages.status=STALE in database"
request POST "/api/v1/knowledge-bases/$kb_id/wiki/rebuild" 202 "$tmp_dir/wiki-start-2.json" "${dev[@]}"
wiki_st_2=""
for _ in $(seq 1 60); do
  request GET "/api/v1/knowledge-bases/$kb_id/projection" 200 "$tmp_dir/proj-2.json" "${dev[@]}"
  wiki_st_2="$(json 'next((r["status"] for r in d.get("runs", [])), "")' "$tmp_dir/proj-2.json")"
  [[ "$wiki_st_2" == "WIKI_READY" && "$(json 'next((r["id"] for r in d.get("runs", [])), "")' "$tmp_dir/proj-2.json")" != "$wiki_run_1" ]] && break
  [[ "$wiki_st_2" == "FAILED_WIKI" ]] && fail "post-edit wiki rebuild failed"
  sleep 1
done
[[ "$wiki_st_2" == "WIKI_READY" ]] || fail "post-edit wiki rebuild did not reach WIKI_READY (last=$wiki_st_2)"
request GET "/api/v1/wiki/pages/$wiki_page_id" 200 "$tmp_dir/wiki-rebuilt.json" "${dev[@]}"
[[ "$(json 'd["page"].get("currentVersionId","") != "'"$wiki_ver_1"'"' "$tmp_dir/wiki-rebuilt.json")" == "True" ]] \
  || fail "post-edit wiki rebuild did not produce a new wiki page version"

step "API-only rollback r1 -> edit r3"
request POST "/api/v1/chunks/$c0_id/revisions/1/activate" 200 "$tmp_dir/rollback.json" "${dev[@]}"
[[ "$(json 'd["currentRevision"] == 1 and d["chunkRevision"] == 1 and "ZXQOLD9911" in d["content"]' "$tmp_dir/rollback.json")" == "True" ]] \
  || fail "rollback activate did not restore r1"

rev_count="$(psql_value "SELECT count(*) FROM chunk_revisions WHERE chunk_id = '$c0_id'")"
[[ "$rev_count" == "2" ]] || fail "rollback must not duplicate chunk_revisions rows (count=$rev_count)"

request POST /api/v1/search 200 "$tmp_dir/search-rollback.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"ZXQOLD9911\"}"
[[ "$(json 'any(it["chunkId"] == "'"$c0_id"'" and it.get("chunkRevision") == 1 for it in d["items"])' "$tmp_dir/search-rollback.json")" == "True" ]] \
  || fail "rolled back chunk not searchable"

request POST "/api/v1/chunks/$c0_id/revisions" 200 "$tmp_dir/edit-r3.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"Revision three ZXQTHR3355 updated retention policy text.","reason":"post-rollback edit","expectedRevision":1}'
[[ "$(json 'd["currentRevision"] == 3' "$tmp_dir/edit-r3.json")" == "True" ]] \
  || fail "edit after rollback must advance to r3, not overwrite r2"

step "negative guards: expectedRevision 409, invalid input, parent, role, cross-tenant, api_key"
request POST "/api/v1/chunks/$c0_id/revisions" 409 "$tmp_dir/neg-conflict.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"stale write","expectedRevision":1}'
request POST "/api/v1/chunks/$c0_id/revisions" 400 "$tmp_dir/neg-empty.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"   "}'
request POST "/api/v1/chunks/$parent_id/revisions" 400 "$tmp_dir/neg-parent.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"parent edit"}'
request POST "/api/v1/chunks/$c0_id/revisions" 403 "$tmp_dir/neg-viewer.json" "${viewer[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"viewer attempt"}'
request POST "/api/v1/chunks/$c0_id/revisions" 404 "$tmp_dir/neg-cross.json" "${other[@]}" -H 'Content-Type: application/json' \
  -d '{"content":"cross tenant attempt"}'

request POST /api/v1/api-keys 201 "$tmp_dir/key.json" "${dev[@]}" -H 'Content-Type: application/json' -d '{"name":"b24-key"}'
api_key_id="$(json 'd["apiKey"]["id"]' "$tmp_dir/key.json")"
api_token="$(json 'd["token"]' "$tmp_dir/key.json")"
request POST "/api/v1/chunks/$c0_id/revisions" 403 "$tmp_dir/neg-apikey.json" \
  -H "Authorization: Bearer $api_token" -H 'Content-Type: application/json' -d '{"content":"api key attempt"}'

step "verify audit_logs recorded chunk_edited events"
request GET "/api/v1/audit?action=chunk_edited&resourceType=chunk&resourceId=$c0_id&limit=20" 200 "$tmp_dir/audit.json" "${dev[@]}"
[[ "$(json 'len(d["items"]) >= 3' "$tmp_dir/audit.json")" == "True" ]] \
  || fail "expected >=3 chunk_edited audit events"

printf '\nB24 acceptance passed%s\n' "${cited_rev:+ (chat citation chunkRevision=$cited_rev)}"
