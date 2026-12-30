#!/usr/bin/env bash
# B6-c acceptance: folder-level ACL CRUD, subtree inheritance, additive-only
# non-member isolation, KB-viewer + folder-editor write scope, retrieval
# scoping, and /api/v1/me scope projection on the live compose stack.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

base_url="http://localhost:${API_PORT:-8082}"
tmp_dir="$(mktemp -d)"
kb_id=""

cleanup() {
  if [[ -n "$kb_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base_url/api/v1/knowledge-bases/$kb_id" "${owner_headers[@]}" || true
  fi
  rm -rf "$tmp_dir"
}
trap 'cleanup' EXIT

owner_headers=(-H 'X-Dev-User-ID: dev-user' -H 'X-Dev-Tenant-ID: dev-tenant')
viewer_headers=(-H 'X-Dev-User-ID: viewer-a' -H 'X-Dev-Tenant-ID: dev-tenant')
editor_headers=(-H 'X-Dev-User-ID: editor-a' -H 'X-Dev-Tenant-ID: dev-tenant')

request() {
  local method="$1" path="$2" expected="$3" output="$4"
  shift 4
  local code
  code="$(curl -sS -o "$output" -w '%{http_code}' -X "$method" "$base_url$path" "$@")"
  if [[ "$code" != "$expected" ]]; then
    printf 'expected %s %s -> %s, got %s: ' "$method" "$path" "$expected" "$code" >&2
    cat "$output" >&2
    echo >&2
    exit 1
  fi
}

python_bin="${PYTHON_BIN:-python3}"
json() {
  "$python_bin" -c "import json,sys; d=json.load(open(sys.argv[1], encoding='utf-8')); print(eval(sys.argv[2], {'d': d}))" "$2" "$1"
}

curl -fsS "$base_url/readyz" | grep -q '"status":"ok"'

request POST /api/v1/knowledge-bases 201 "$tmp_dir/kb.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"B6-c Acceptance"}'
kb_id="$(json 'd["id"]' "$tmp_dir/kb.json")"

# Build folders: /Public/, /Public/Sub/, /Private/.
request POST "/api/v1/knowledge-bases/$kb_id/folders" 201 "$tmp_dir/f-pub.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"Public"}'
pub_id="$(json 'd["id"]' "$tmp_dir/f-pub.json")"

request POST "/api/v1/knowledge-bases/$kb_id/folders" 201 "$tmp_dir/f-sub.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d "{\"name\":\"Sub\",\"parentId\":\"$pub_id\"}"
sub_id="$(json 'd["id"]' "$tmp_dir/f-sub.json")"

request POST "/api/v1/knowledge-bases/$kb_id/folders" 201 "$tmp_dir/f-priv.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"Private"}'
priv_id="$(json 'd["id"]' "$tmp_dir/f-priv.json")"

# Grant folder ACLs (non-members of kb_id):
# - viewer-a -> viewer on /Public/ (inherits /Public/Sub/)
# - editor-a -> editor on /Public/Sub/
request POST "/api/v1/folders/$pub_id/acl" 200 "$tmp_dir/acl1.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"viewer-a","role":"viewer"}'
request POST "/api/v1/folders/$sub_id/acl" 200 "$tmp_dir/acl2.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"editor-a","role":"editor"}'

# Verify inheritance on /Public/Sub/ ACL view and KB-level folder ACL listing.
request GET "/api/v1/folders/$sub_id/acl" 200 "$tmp_dir/sub-acl.json" "${owner_headers[@]}"
[[ "$(json 'len(d["items"])' "$tmp_dir/sub-acl.json")" == "1" ]]
[[ "$(json 'len(d["inherited"])' "$tmp_dir/sub-acl.json")" == "1" ]]

request GET "/api/v1/knowledge-bases/$kb_id/folder-acls" 200 "$tmp_dir/kb-acls.json" "${owner_headers[@]}"
[[ "$(json 'len(d["items"])' "$tmp_dir/kb-acls.json")" == "2" ]]

# Non-manager gets 403 on ACL routes.
request GET "/api/v1/folders/$sub_id/acl" 403 "$tmp_dir/forbid-acl.json" "${viewer_headers[@]}"

# Upload docs to root, /Public/, /Public/Sub/, /Private/.
for label in root pub sub priv; do
  printf 'b6c acceptance unique-%s phrase evidence\n' "$label" > "$tmp_dir/$label.md"
done

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/up-root.json" "${owner_headers[@]}" \
  -H "Idempotency-Key: b6c-root-$(date +%s)" -F "file=@$tmp_dir/root.md;type=text/markdown"
root_doc="$(json 'd["document"]["id"]' "$tmp_dir/up-root.json")"

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/up-pub.json" "${owner_headers[@]}" \
  -H "Idempotency-Key: b6c-pub-$(date +%s)" -F "folder_id=$pub_id" -F "file=@$tmp_dir/pub.md;type=text/markdown"
pub_doc="$(json 'd["document"]["id"]' "$tmp_dir/up-pub.json")"

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/up-sub.json" "${owner_headers[@]}" \
  -H "Idempotency-Key: b6c-sub-$(date +%s)" -F "folder_id=$sub_id" -F "file=@$tmp_dir/sub.md;type=text/markdown"
sub_doc="$(json 'd["document"]["id"]' "$tmp_dir/up-sub.json")"

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/up-priv.json" "${owner_headers[@]}" \
  -H "Idempotency-Key: b6c-priv-$(date +%s)" -F "folder_id=$priv_id" -F "file=@$tmp_dir/priv.md;type=text/markdown"
priv_doc="$(json 'd["document"]["id"]' "$tmp_dir/up-priv.json")"

for doc_id in "$root_doc" "$pub_doc" "$sub_doc" "$priv_doc"; do
  for _ in $(seq 1 60); do
    request GET "/api/v1/documents/$doc_id/status" 200 "$tmp_dir/st-$doc_id.json" "${owner_headers[@]}"
    status="$(json 'd["version"]["status"]' "$tmp_dir/st-$doc_id.json")"
    [[ "$status" == "EVIDENCE_READY" ]] && break
    [[ "$status" == "FAILED" ]] && { cat "$tmp_dir/st-$doc_id.json" >&2; exit 1; }
    sleep 1
  done
  [[ "$(json 'd["version"]["status"]' "$tmp_dir/st-$doc_id.json")" == "EVIDENCE_READY" ]]
done

# /api/v1/me reports folderScopes & writableFolderIds.
request GET /api/v1/me 200 "$tmp_dir/me-viewer.json" "${viewer_headers[@]}"
[[ "$(json "len(d['scope']['folderScopes']['$kb_id']['folderIds'])" "$tmp_dir/me-viewer.json")" == "2" ]]

request GET /api/v1/me 200 "$tmp_dir/me-editor.json" "${editor_headers[@]}"
[[ "$(json "d['scope']['writableFolderIds']['$kb_id']" "$tmp_dir/me-editor.json")" == "['$sub_id']" ]]

# Folder viewer: sees Public+Sub only; root/Private forbidden; cannot upload.
request GET "/api/v1/knowledge-bases/$kb_id/folders" 200 "$tmp_dir/v-folders.json" "${viewer_headers[@]}"
[[ "$(json 'len(d["items"])' "$tmp_dir/v-folders.json")" == "2" ]]

request GET "/api/v1/knowledge-bases/$kb_id/documents" 200 "$tmp_dir/v-docs.json" "${viewer_headers[@]}"
[[ "$(json 'len(d["items"])' "$tmp_dir/v-docs.json")" == "2" ]]

request GET "/api/v1/knowledge-bases/$kb_id/documents?folder_id=root" 403 "$tmp_dir/v-root.json" "${viewer_headers[@]}"
request GET "/api/v1/knowledge-bases/$kb_id/documents?folder_id=$priv_id" 403 "$tmp_dir/v-priv.json" "${viewer_headers[@]}"
request GET "/api/v1/documents/$priv_doc/content" 403 "$tmp_dir/v-priv-doc.json" "${viewer_headers[@]}"
request GET "/api/v1/documents/$pub_doc/content" 200 "$tmp_dir/v-pub-doc.json" "${viewer_headers[@]}"

request POST "/api/v1/knowledge-bases/$kb_id/documents" 403 "$tmp_dir/v-upload.json" "${viewer_headers[@]}" \
  -F "folder_id=$pub_id" -F "file=@$tmp_dir/pub.md;type=text/markdown"

# Folder editor on /Public/Sub/: cannot upload to /Public/ or root, CAN upload to /Public/Sub/.
request POST "/api/v1/knowledge-bases/$kb_id/documents" 403 "$tmp_dir/e-up-pub.json" "${editor_headers[@]}" \
  -F "folder_id=$pub_id" -F "file=@$tmp_dir/pub.md;type=text/markdown"
request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/e-up-sub.json" "${editor_headers[@]}" \
  -H "Idempotency-Key: b6c-ed-$(date +%s)" -F "folder_id=$sub_id" -F "file=@$tmp_dir/sub.md;type=text/markdown"

# Search isolation: folder viewer finds unique-sub, never finds unique-priv.
request POST /api/v1/search 200 "$tmp_dir/s-hit.json" "${viewer_headers[@]}" \
  -H 'Content-Type: application/json' -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"unique-sub\"}"
[[ "$(json 'len(d["items"]) > 0' "$tmp_dir/s-hit.json")" == "True" ]]

request POST /api/v1/search 200 "$tmp_dir/s-miss.json" "${viewer_headers[@]}" \
  -H 'Content-Type: application/json' -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"unique-priv\"}"
[[ "$(json 'len(d["items"])' "$tmp_dir/s-miss.json")" == "0" ]]

# Phase 2: KB viewer + /Public/Sub/ editor keeps full KB read (>= 4 docs) and can write to /Public/Sub/.
request POST "/api/v1/knowledge-bases/$kb_id/members" 201 "$tmp_dir/kbm.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"viewer-a","role":"viewer"}'
request POST "/api/v1/folders/$sub_id/acl" 200 "$tmp_dir/acl3.json" "${owner_headers[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"viewer-a","role":"editor"}'

request GET "/api/v1/knowledge-bases/$kb_id/documents" 200 "$tmp_dir/kbv-docs.json" "${viewer_headers[@]}"
[[ "$(json 'len(d["items"]) >= 4' "$tmp_dir/kbv-docs.json")" == "True" ]]
request POST "/api/v1/knowledge-bases/$kb_id/documents" 403 "$tmp_dir/kbv-up-pub.json" "${viewer_headers[@]}" \
  -F "folder_id=$pub_id" -F "file=@$tmp_dir/pub.md;type=text/markdown"
request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/kbv-up-sub.json" "${viewer_headers[@]}" \
  -H "Idempotency-Key: b6c-kbv-$(date +%s)" -F "folder_id=$sub_id" -F "file=@$tmp_dir/sub.md;type=text/markdown"

# Phase 3: Revoke folder grant on editor-a -> immediate 403 on documents/folders.
request DELETE "/api/v1/folders/$sub_id/acl/editor-a" 204 "$tmp_dir/del-acl.json" "${owner_headers[@]}"
request GET "/api/v1/knowledge-bases/$kb_id/documents" 403 "$tmp_dir/e-revoked.json" "${editor_headers[@]}"

printf 'B6-c acceptance PASSED (kb=%s)\n' "$kb_id"
