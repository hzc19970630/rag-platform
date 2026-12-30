#!/usr/bin/env bash
# B22-B acceptance: verify MCP Resources, Prompts, single-KB default omission,
# multi-KB ambiguity error, search topK/contextTokenLimit, X-MCP-Tool/Client
# telemetry in /ops/mcp/connections + /ops/mcp/invocations, spoofed header
# non-escalation, per-key rate limit 429 + Retry-After, revocation stopping
# counts, and npx/uvx launcher handshakes against a running quickstart stack.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

fail() { printf 'B22-B acceptance failed: %s\n' "$*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

api_port="${API_PORT:-8082}"
base="http://localhost:${api_port}/api/v1"
root_url="http://localhost:${api_port}"
dev=(-H "X-Dev-User-ID: ${DEV_USER_ID:-dev-user}" -H "X-Dev-Tenant-ID: ${DEV_TENANT_ID:-dev-tenant}")
tmp_dir="$(mktemp -d)"
key1_id=""
key2_id=""
kb1=""
kb2=""
doc1=""
table_doc=""

cleanup() {
  if [[ -n "$key1_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/api-keys/$key1_id" "${dev[@]}" || true
  fi
  if [[ -n "$key2_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/api-keys/$key2_id" "${dev[@]}" || true
  fi
  if [[ -n "$doc1" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/documents/$doc1" "${dev[@]}" || true
  fi
  if [[ -n "$table_doc" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/documents/$table_doc" "${dev[@]}" || true
  fi
  if [[ -n "$kb1" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/knowledge-bases/$kb1" "${dev[@]}" || true
  fi
  if [[ -n "$kb2" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/knowledge-bases/$kb2" "${dev[@]}" || true
  fi
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

command -v curl >/dev/null 2>&1 || fail "curl is required"
PYTHON="${PYTHON:-python3}"
command -v "$PYTHON" >/dev/null 2>&1 || fail "python3 is required"

step "preflight: quickstart stack and dev identity"
curl -fsS "$root_url/readyz" | grep -q '"status":"ok"' || fail "API is not ready at $root_url/readyz"
curl -fsS "$base/me" "${dev[@]}" > "$tmp_dir/me.json" || fail "development identity not enabled"

step "create two isolated knowledge bases and upload fixture to kb1"
curl -fsS -X POST "$base/knowledge-bases" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b22b-kb1-$(date +%s)\"}" > "$tmp_dir/kb1.json"
kb1="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/kb1.json")"

curl -fsS -X POST "$base/knowledge-bases" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b22b-kb2-$(date +%s)\"}" > "$tmp_dir/kb2.json"
kb2="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/kb2.json")"

curl -fsS -X POST "$base/knowledge-bases/$kb1/documents" "${dev[@]}" \
  -H "Idempotency-Key: b22b-$(date +%s)" \
  -F "file=@examples/demo/retrieval-handbook.md;type=text/markdown" > "$tmp_dir/upload.json"
doc1="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["document"]["id"])' "$tmp_dir/upload.json")"

"$PYTHON" - "$tmp_dir/table.docx" <<'PY' || fail "failed to build the docx table fixture"
import importlib.util, sys
spec = importlib.util.spec_from_file_location("b40fixtures", "scripts/b40_docreader_tables.py")
fixtures = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixtures)
with open(sys.argv[1], "wb") as handle:
    handle.write(fixtures.zip_bytes({
        "word/document.xml": fixtures.DOCX,
        "word/footnotes.xml": fixtures.FOOTNOTES,
    }))
PY
curl -fsS -X POST "$base/knowledge-bases/$kb1/documents" "${dev[@]}" \
  -H "Idempotency-Key: b22b-table-$(date +%s)" \
  -F "file=@$tmp_dir/table.docx;type=application/vnd.openxmlformats-officedocument.wordprocessingml.document" \
  > "$tmp_dir/table-upload.json"
table_doc="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["document"]["id"])' "$tmp_dir/table-upload.json")"

for uploaded in "$doc1" "$table_doc"; do
  status=""
  for _ in $(seq 1 60); do
    curl -fsS "$base/documents/$uploaded" "${dev[@]}" > "$tmp_dir/status.json"
    status="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["pipeline"]["status"])' "$tmp_dir/status.json")"
    [[ "$status" == "EVIDENCE_READY" ]] && break
    sleep 2
  done
  [[ "$status" == "EVIDENCE_READY" ]] || fail "document $uploaded not ready ($status)"
done

step "create scoped single-KB API key with rateLimitPerMinute=60 and burst key with rateLimitPerMinute=2"
curl -fsS -X POST "$base/api-keys" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b22b-key1\",\"capabilities\":[\"knowledge_base:read\",\"chat\"],\"knowledgeBaseIds\":[\"$kb1\"],\"rateLimitPerMinute\":60}" > "$tmp_dir/k1.json"
key1_tok="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$tmp_dir/k1.json")"
key1_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["apiKey"]["id"])' "$tmp_dir/k1.json")"

curl -fsS -X POST "$base/api-keys" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b22b-burst\",\"capabilities\":[\"knowledge_base:read\",\"chat\"],\"knowledgeBaseIds\":[\"$kb1\"],\"rateLimitPerMinute\":2}" > "$tmp_dir/k2.json"
key2_tok="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$tmp_dir/k2.json")"
key2_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["apiKey"]["id"])' "$tmp_dir/k2.json")"

step "verify spoofed X-MCP-Tool cannot bypass kb scope and telemetry records denial"
spoof_code="$(curl -sS -o /dev/null -w '%{http_code}' "$base/knowledge-bases/$kb2" \
  -H "Authorization: Bearer $key1_tok" \
  -H "X-MCP-Tool: forged_admin_probe" \
  -H "X-MCP-Client: curl-spoof/1.0")"
[[ "$spoof_code" == "403" ]] || fail "spoofed X-MCP-Tool got HTTP $spoof_code, want 403"

step "run full MCP stdio e2e via cmd/mcp (tools + resources + prompts + default KB + topK)"
if command -v go >/dev/null 2>&1 && [[ "${MCP_E2E_USE_DOCKER:-0}" != "1" ]]; then
  RAG_E2E=1 \
  RAG_API_URL="$base" \
  RAG_API_KEY="$key1_tok" \
  RAG_KNOWLEDGE_BASE_ID="$kb1" \
  RAG_FORBIDDEN_KB="$kb2" \
  go test -tags e2e ./cmd/mcp -run TestQuickstartE2E -count=1
else
  RAG_API_URL="http://host.docker.internal:${api_port}/api/v1" \
  RAG_API_KEY="$key1_tok" \
  RAG_KNOWLEDGE_BASE_ID="$kb1" \
  RAG_FORBIDDEN_KB="$kb2" \
  make mcp-e2e
fi

step "verify per-key rate limiting returns 429 + Retry-After and isolates sibling key"
c1="$(curl -sS -o /dev/null -w '%{http_code}' "$base/knowledge-bases/$kb1" -H "Authorization: Bearer $key2_tok" -H "X-MCP-Tool: search")"
c2="$(curl -sS -o /dev/null -w '%{http_code}' "$base/knowledge-bases/$kb1" -H "Authorization: Bearer $key2_tok" -H "X-MCP-Tool: search")"
curl -sS -D "$tmp_dir/429.hdr" -o /dev/null "$base/knowledge-bases/$kb1" -H "Authorization: Bearer $key2_tok" -H "X-MCP-Tool: search"
[[ "$c1" == "200" && "$c2" == "200" ]] || fail "first 2 requests expected 200, got $c1/$c2"
grep -q "429" "$tmp_dir/429.hdr" || fail "expected 429 on 3rd burst request"
grep -qi "^Retry-After:" "$tmp_dir/429.hdr" || fail "missing Retry-After header on 429"
k1_after="$(curl -sS -o /dev/null -w '%{http_code}' "$base/knowledge-bases/$kb1" -H "Authorization: Bearer $key1_tok")"
[[ "$k1_after" == "200" ]] || fail "burst key2 affected sibling key1 ($k1_after)"

step "verify /ops/mcp/connections and /ops/mcp/invocations aggregation and stop counting after revocation"
curl -fsS "$base/ops/mcp/connections?days=7" "${dev[@]}" > "$tmp_dir/conns.json"
curl -fsS "$base/ops/mcp/invocations?apiKeyId=$key1_id&limit=100" "${dev[@]}" > "$tmp_dir/inv_before.json"
before_total="$("$PYTHON" - "$tmp_dir/conns.json" "$tmp_dir/inv_before.json" "$key1_id" "$key2_id" <<'PY'
import json, sys
conns = {c["apiKeyId"]: c for c in json.load(open(sys.argv[1]))["connections"]}
inv = json.load(open(sys.argv[2]))
k1, k2 = conns[sys.argv[3]], conns[sys.argv[4]]
assert k1["denied403Count"] >= 1, k1
assert k1["totalCalls"] >= 5, k1
assert k2["rateLimited429Count"] >= 1, k2
assert inv["total"] == k1["totalCalls"], (inv["total"], k1["totalCalls"])
print(inv["total"])
PY
)"

curl -fsS -X DELETE "$base/api-keys/$key1_id" "${dev[@]}"
key1_id=""
revoked_code="$(curl -sS -o /dev/null -w '%{http_code}' "$base/knowledge-bases/$kb1" -H "Authorization: Bearer $key1_tok" -H "X-MCP-Tool: search")"
[[ "$revoked_code" == "401" ]] || fail "revoked key got $revoked_code, want 401"

curl -fsS "$base/ops/mcp/connections?days=7" "${dev[@]}" > "$tmp_dir/conns_after.json"
"$PYTHON" - "$tmp_dir/conns_after.json" "$before_total" "$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["apiKey"]["id"])' "$tmp_dir/k1.json")" <<'PY'
import json, sys
conns = {c["apiKeyId"]: c for c in json.load(open(sys.argv[1]))["connections"]}
expected = int(sys.argv[2])
k1_id = sys.argv[3]
assert conns[k1_id]["status"] == "revoked", conns[k1_id]
assert conns[k1_id]["totalCalls"] == expected, (conns[k1_id]["totalCalls"], expected)
PY

step "verify npx and uvx wrappers complete MCP initialize + tools/list against compiled binary"
mkdir -p "$tmp_dir/bin"
if command -v go >/dev/null 2>&1 && [[ "${MCP_E2E_USE_DOCKER:-0}" != "1" ]]; then
  CGO_ENABLED=0 go build -trimpath -o "$tmp_dir/bin/rag-mcp" ./cmd/mcp
else
  target_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  target_arch="$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
  go_img="golang:1.26-alpine@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe"
  docker image inspect "$go_img" >/dev/null 2>&1 || {
    for attempt in 1 2 3; do
      docker pull "$go_img" && break
      [[ "$attempt" -lt 3 ]] || fail "pull $go_img failed"
      sleep $((attempt * 3))
    done
  }
  docker run --rm -v "$(pwd)":/src -w /src -v "$tmp_dir/bin":/out \
    -v rag-go-modcache:/go/pkg/mod -v rag-go-buildcache:/root/.cache/go-build \
    -e GOPROXY="${GO_PROXY:-https://goproxy.cn,direct}" \
    "$go_img" \
    sh -c "CGO_ENABLED=0 GOOS=${target_os} GOARCH=${target_arch} go build -trimpath -o /out/rag-mcp ./cmd/mcp"
fi

RAG_MCP_TEST_BINARY="$tmp_dir/bin/rag-mcp" node --test packages/mcp-npm/test/launcher.test.mjs
RAG_MCP_TEST_BINARY="$tmp_dir/bin/rag-mcp" "$PYTHON" -m unittest discover -s packages/mcp-python/tests -p "test_*.py" -v

printf '\nB22-B acceptance passed cleanly!\n'
