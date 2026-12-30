#!/usr/bin/env bash
# B43 acceptance: verify per-API-key allowedMcpTools allowlist across API
# key issuance, cmd/mcp tools/list filtering + call rejection, HTTP execution
# enforcement (direct calls, spoofed X-MCP-Tool headers, unmapped routes),
# audit_logs + /ops/mcp/connections/invocations telemetry, and backward
# compatibility for keys with an empty allowlist.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

fail() { printf 'B43 acceptance failed: %s\n' "$*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

api_port="${API_PORT:-8082}"
base="http://localhost:${api_port}/api/v1"
root_url="http://localhost:${api_port}"
dev=(-H "X-Dev-User-ID: ${DEV_USER_ID:-dev-user}" -H "X-Dev-Tenant-ID: ${DEV_TENANT_ID:-dev-tenant}")
tmp_dir="$(mktemp -d)"
restricted_id=""
legacy_id=""
kb_id=""
doc_id=""

cleanup() {
  if [[ -n "$restricted_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/api-keys/$restricted_id" "${dev[@]}" || true
  fi
  if [[ -n "$legacy_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/api-keys/$legacy_id" "${dev[@]}" || true
  fi
  if [[ -n "$doc_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/documents/$doc_id" "${dev[@]}" || true
  fi
  if [[ -n "$kb_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/knowledge-bases/$kb_id" "${dev[@]}" || true
  fi
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

command -v curl >/dev/null 2>&1 || fail "curl is required"
PYTHON="${PYTHON:-python3}"
command -v "$PYTHON" >/dev/null 2>&1 || fail "python3 is required"

step "preflight: check stack readiness and dev identity"
curl -fsS "$root_url/readyz" | grep -q '"status":"ok"' || fail "API is not ready at $root_url/readyz"
curl -fsS "$base/me" "${dev[@]}" > "$tmp_dir/me.json" || fail "development identity not enabled"

step "create isolated knowledge base and upload retrieval fixture"
curl -fsS -X POST "$base/knowledge-bases" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b43-kb-$(date +%s)\"}" > "$tmp_dir/kb.json"
kb_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/kb.json")"

curl -fsS -X POST "$base/knowledge-bases/$kb_id/documents" "${dev[@]}" \
  -H "Idempotency-Key: b43-$(date +%s)" \
  -F "file=@examples/demo/retrieval-handbook.md;type=text/markdown" > "$tmp_dir/upload.json"
doc_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["document"]["id"])' "$tmp_dir/upload.json")"

status=""
for _ in $(seq 1 60); do
  curl -fsS "$base/documents/$doc_id" "${dev[@]}" > "$tmp_dir/status.json"
  status="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["pipeline"]["status"])' "$tmp_dir/status.json")"
  [[ "$status" == "EVIDENCE_READY" ]] && break
  sleep 2
done
[[ "$status" == "EVIDENCE_READY" ]] || fail "document $doc_id not ready ($status)"

step "reject unknown tool on creation and create restricted vs legacy keys"
bad_code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$base/api-keys" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"name\":\"b43-invalid\",\"capabilities\":[\"knowledge_base:read\"],\"knowledgeBaseIds\":[\"$kb_id\"],\"allowedMcpTools\":[\"search\",\"unknown_tool\"]}")"
[[ "$bad_code" == "400" ]] || fail "invalid allowedMcpTools returned HTTP $bad_code, want 400"

curl -fsS -X POST "$base/api-keys" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b43-search-only\",\"capabilities\":[\"knowledge_base:read\",\"chat\"],\"knowledgeBaseIds\":[\"$kb_id\"],\"allowedMcpTools\":[\"search\",\"list_documents\",\"get_citation\"],\"rateLimitPerMinute\":60}" > "$tmp_dir/restricted.json"
restricted_tok="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$tmp_dir/restricted.json")"
restricted_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["apiKey"]["id"])' "$tmp_dir/restricted.json")"

curl -fsS -X POST "$base/api-keys" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b43-legacy-unrestricted\",\"capabilities\":[\"knowledge_base:read\",\"chat\"],\"knowledgeBaseIds\":[\"$kb_id\"]}" > "$tmp_dir/legacy.json"
legacy_tok="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$tmp_dir/legacy.json")"
legacy_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["apiKey"]["id"])' "$tmp_dir/legacy.json")"

step "verify /me introspection, cmd/mcp allowlist filtering & rejection against live stack"
curl -fsS "$base/me" -H "Authorization: Bearer $restricted_tok" > "$tmp_dir/restricted_me.json"
"$PYTHON" - "$tmp_dir/restricted_me.json" "$kb_id" <<'PY'
import json, sys
me = json.load(open(sys.argv[1]))
assert me["principal"]["allowedMcpTools"] == ["search", "list_documents", "get_citation"], me
assert me["scope"]["knowledgeBaseIds"] == [sys.argv[2]], me
PY

if command -v go >/dev/null 2>&1 && [[ "${MCP_E2E_USE_DOCKER:-0}" != "1" ]]; then
  RAG_E2E=1 \
  RAG_API_URL="$base" \
  RAG_API_KEY="$restricted_tok" \
  RAG_E2E_RESTRICTED_API_KEY="$restricted_tok" \
  RAG_KNOWLEDGE_BASE_ID="$kb_id" \
  go test -tags e2e ./cmd/mcp -run TestRestrictedMCPAllowlistE2E -count=1
else
  docker_net=(--add-host=host.docker.internal:host-gateway)
  if [[ "$(uname -s)" == "Linux" ]]; then
    docker_net=(--network=host --add-host=host.docker.internal:127.0.0.1)
  fi
  go_img="golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe"
  docker image inspect "$go_img" >/dev/null 2>&1 || {
    for attempt in 1 2 3; do
      docker pull "$go_img" && break
      [[ "$attempt" -lt 3 ]] || fail "pull $go_img failed"
      sleep $((attempt * 3))
    done
  }
  docker run --rm "${docker_net[@]}" \
    -v "$repo_root":/src -w /src \
    -v rag-go-modcache:/go/pkg/mod \
    -v rag-go-buildcache:/root/.cache/go-build \
    -e GOPROXY="${GO_PROXY:-https://goproxy.cn,direct}" \
    -e RAG_E2E=1 \
    -e RAG_API_URL="http://host.docker.internal:${api_port}/api/v1" \
    -e RAG_API_KEY="$restricted_tok" \
    -e RAG_E2E_RESTRICTED_API_KEY="$restricted_tok" \
    -e RAG_KNOWLEDGE_BASE_ID="$kb_id" \
    "$go_img" go test -tags e2e ./cmd/mcp -run TestRestrictedMCPAllowlistE2E -count=1
fi

step "verify direct HTTP bypass attempts and spoofed headers return 403 while legacy key remains unrestricted"
check_code() {
  local want="$1"; shift
  local got
  got="$(curl -sS -o /dev/null -w '%{http_code}' "$@")"
  [[ "$got" == "$want" ]] || fail "HTTP $got != want $want for $*"
}
check_code 200 "$base/knowledge-bases/$kb_id/documents" -H "Authorization: Bearer $restricted_tok" -H "X-MCP-Tool: list_documents"
check_code 403 -X POST "$base/sessions" -H "Authorization: Bearer $restricted_tok" -H "Content-Type: application/json" -d "{\"knowledge_base_id\":\"$kb_id\"}"
check_code 403 -X POST "$base/sessions" -H "Authorization: Bearer $restricted_tok" -H "X-MCP-Tool: search" -H "Content-Type: application/json" -d "{\"knowledge_base_id\":\"$kb_id\"}"
check_code 403 -X POST "$base/knowledge-bases/$kb_id/tables/ask/sql" -H "Authorization: Bearer $restricted_tok" -H "X-MCP-Tool: table_query" -H "Content-Type: application/json" -d '{"question":"total"}'
check_code 403 "$base/knowledge-bases/$kb_id" -H "Authorization: Bearer $restricted_tok" -H "X-MCP-Tool: list_knowledge_bases"
check_code 200 "$base/knowledge-bases/$kb_id" -H "Authorization: Bearer $legacy_tok" -H "X-MCP-Tool: list_knowledge_bases"

step "verify audit_logs, /ops/mcp/connections and /api-keys expose allowlist and denial trails"
curl -fsS "$base/audit?limit=100" "${dev[@]}" > "$tmp_dir/audit.json"
curl -fsS "$base/ops/mcp/connections?days=7" "${dev[@]}" > "$tmp_dir/conns.json"
curl -fsS "$base/api-keys" "${dev[@]}" > "$tmp_dir/keys.json"

"$PYTHON" - "$tmp_dir/audit.json" "$tmp_dir/conns.json" "$tmp_dir/keys.json" "$restricted_id" "$legacy_id" <<'PY'
import json, sys
audits = json.load(open(sys.argv[1]))["items"]
conns = {c["apiKeyId"]: c for c in json.load(open(sys.argv[2]))["connections"]}
keys = {k["id"]: k for k in json.load(open(sys.argv[3]))["items"]}
rid, lid = sys.argv[4], sys.argv[5]

denied = [
    a for a in audits
    if a.get("action") == "mcp_tool"
    and a.get("resourceType") == "api_key"
    and a.get("resourceId") == rid
    and a.get("allowed") is False
]
assert len(denied) >= 4, f"expected >=4 mcp_tool denial audit rows for {rid}, got {denied}"
assert conns[rid]["allowedMcpTools"] == ["search", "list_documents", "get_citation"], conns[rid]
assert conns[rid]["denied403Count"] >= 3, conns[rid]
assert keys[rid]["allowedMcpTools"] == ["search", "list_documents", "get_citation"], keys[rid]
assert not keys[lid].get("allowedMcpTools"), keys[lid]
PY

printf '\nB43 acceptance PASSED\n'
