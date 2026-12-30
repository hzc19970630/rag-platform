#!/usr/bin/env bash
# B41 acceptance: verify model token/cost budget governance (warning + hard cap
# 429 enforcement), per-KB Chat/OCR fallback chain persistence & validation,
# transparent pre-flight fallback switching with audit_logs + /ops/model-usage
# ledger accounting, and clean teardown without disturbing existing tenant data.
set -euo pipefail

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

fail() { printf 'B41 acceptance failed: %s\n' "$*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

api_port="${API_PORT:-8082}"
base="http://localhost:${api_port}/api/v1"
root_url="http://localhost:${api_port}"
dev=(-H "X-Dev-User-ID: ${DEV_USER_ID:-dev-user}" -H "X-Dev-Tenant-ID: ${DEV_TENANT_ID:-dev-tenant}")
tmp_dir="$(mktemp -d)"
stamp="$(date +%s)"
kb_id=""
doc_id=""
provider_id=""
session_id=""

cleanup() {
  if [[ -n "$kb_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/ops/model-budgets?knowledgeBaseId=$kb_id" "${dev[@]}" || true
    # Unbind fallback & primary chat model before deleting temporary provider.
    curl -sS -o /dev/null -X PATCH "$base/knowledge-bases/$kb_id" "${dev[@]}" \
      -H 'Content-Type: application/json' \
      -d '{"chat_model":"","chat_fallback_models":[],"ocr_fallback_models":[]}' || true
  fi
  if [[ -n "$doc_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/documents/$doc_id" "${dev[@]}" || true
  fi
  if [[ -n "$kb_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/knowledge-bases/$kb_id" "${dev[@]}" || true
  fi
  if [[ -n "$provider_id" ]]; then
    curl -sS -o /dev/null -X DELETE "$base/models/providers/$provider_id" "${dev[@]}" || true
  fi
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

command -v curl >/dev/null 2>&1 || fail "curl is required"
PYTHON="${PYTHON:-python3}"
command -v "$PYTHON" >/dev/null 2>&1 || fail "python3 is required"

step "preflight: check stack readiness and deployment chat model"
curl -fsS "$root_url/readyz" | grep -q '"status":"ok"' || fail "API is not ready at $root_url/readyz"
curl -fsS "$base/models/catalog" "${dev[@]}" > "$tmp_dir/catalog.json"
deploy_chat="$("$PYTHON" - "$tmp_dir/catalog.json" <<'PY'
import json, sys
items = json.load(open(sys.argv[1]))["items"]
for item in items:
    if item.get("source") == "deployment" and item.get("capability") == "chat" and item.get("enabled"):
        print(item["model"])
        break
PY
)"
[[ -n "$deploy_chat" ]] || fail "no enabled deployment chat model found in /models/catalog"
echo "Deployment chat model: $deploy_chat"

step "create isolated knowledge base and upload retrieval fixture"
curl -fsS -X POST "$base/knowledge-bases" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"b41-kb-${stamp}\"}" > "$tmp_dir/kb.json"
kb_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/kb.json")"

curl -fsS -X POST "$base/knowledge-bases/$kb_id/documents" "${dev[@]}" \
  -H "Idempotency-Key: b41-${stamp}" \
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

step "register unreachable primary chat provider with cost hints and configure KB fallback chain"
broken_model="b41-broken-primary-${stamp}"
vision_backup="b41-vision-backup-${stamp}"
curl -fsS -X POST "$base/models/providers" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{
    \"name\":\"b41-test-provider-${stamp}\",
    \"kind\":\"openai_compatible\",
    \"base_url\":\"http://127.0.0.1:1/v1\",
    \"health_url\":\"http://127.0.0.1:1/models\",
    \"enabled\":true,
    \"models\":[
      {\"model\":\"${broken_model}\",\"capability\":\"chat\",\"supports_tools\":true,\"supports_vision\":false,\"input_cost_per_million_usd\":2.0,\"output_cost_per_million_usd\":4.0},
      {\"model\":\"${vision_backup}\",\"capability\":\"chat\",\"supports_tools\":true,\"supports_vision\":true,\"input_cost_per_million_usd\":1.0,\"output_cost_per_million_usd\":2.0}
    ]
  }" > "$tmp_dir/provider.json"
provider_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/provider.json")"

bad_ocr_code="$(curl -sS -o /dev/null -w '%{http_code}' -X PATCH "$base/knowledge-bases/$kb_id" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"ocr_fallback_models\":[\"${broken_model}\"]}")"
[[ "$bad_ocr_code" == "400" ]] || fail "non-vision OCR fallback returned HTTP $bad_ocr_code, want 400"

curl -fsS -X PATCH "$base/knowledge-bases/$kb_id" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"chat_model\":\"${broken_model}\",\"chat_fallback_models\":[\"${deploy_chat}\"],\"ocr_fallback_models\":[\"${vision_backup}\"]}" > "$tmp_dir/kb_patched.json"

curl -fsS "$base/knowledge-bases/$kb_id/configuration" "${dev[@]}" > "$tmp_dir/kb_cfg.json"
"$PYTHON" - "$tmp_dir/kb_cfg.json" "$deploy_chat" "$vision_backup" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1]))
mb = cfg["modelBinding"]
assert mb["chatFallbacks"] == [sys.argv[2]], mb
assert mb["ocrFallbacks"] == [sys.argv[3]], mb
PY

step "ask a question and verify transparent pre-flight fallback, audit trail, and usage ledger"
curl -fsS -X POST "$base/sessions" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledge_base_id\":\"$kb_id\",\"title\":\"b41-fallback\"}" > "$tmp_dir/session.json"
session_id="$("$PYTHON" -c 'import json,sys; print(json.load(open(sys.argv[1]))["id"])' "$tmp_dir/session.json")"

req_id="b41-fb-${stamp}"
curl -fsS -N -X POST "$base/sessions/$session_id/messages" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"query\":\"What does the retrieval handbook say?\",\"request_id\":\"${req_id}\"}" > "$tmp_dir/sse1.txt"
grep -q "event: complete" "$tmp_dir/sse1.txt" || fail "fallback ask did not reach complete event"

curl -fsS "$base/audit?action=model_fallback&limit=10" "${dev[@]}" > "$tmp_dir/audit_fb.json"
"$PYTHON" - "$tmp_dir/audit_fb.json" "$kb_id" "$broken_model" "$deploy_chat" <<'PY'
import json, sys
items = json.load(open(sys.argv[1]))["items"]
kb_id, broken, backup = sys.argv[2], sys.argv[3], sys.argv[4]
matched = [
    item for item in items
    if item.get("resourceId") == kb_id and f"from={broken}" in item.get("reason", "") and f"to={backup}" in item.get("reason", "")
]
assert matched, f"missing model_fallback audit for {kb_id}: {items}"
PY

curl -fsS "$base/ops/model-usage?days=30&knowledgeBaseId=$kb_id" "${dev[@]}" > "$tmp_dir/usage1.json"
"$PYTHON" - "$tmp_dir/usage1.json" "$kb_id" <<'PY'
import json, sys
usage = json.load(open(sys.argv[1]))
assert usage["today"]["requestCount"] >= 1, usage
assert usage["today"]["fallbackCount"] >= 1, usage
assert usage["today"]["totalTokens"] >= 1, usage
assert any(item["knowledgeBaseId"] == sys.argv[2] for item in usage["byKnowledgeBase"]), usage
PY

step "configure KB budget policy (warn + hard cap) and verify HTTP 429 enforcement + audit"
bad_budget_code="$(curl -sS -o /dev/null -w '%{http_code}' -X PUT "$base/ops/model-budgets" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"knowledge_base_id\":\"$kb_id\",\"daily_token_warn\":500,\"daily_token_limit\":100}")"
[[ "$bad_budget_code" == "400" ]] || fail "invalid warn>limit budget returned HTTP $bad_budget_code, want 400"

curl -fsS -X PUT "$base/ops/model-budgets" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledge_base_id\":\"$kb_id\",\"daily_token_warn\":1,\"daily_token_limit\":1,\"enabled\":true}" > "$tmp_dir/budget.json"

curl -fsS "$base/ops/model-usage?days=30&knowledgeBaseId=$kb_id" "${dev[@]}" > "$tmp_dir/usage_capped.json"
"$PYTHON" - "$tmp_dir/usage_capped.json" "$kb_id" <<'PY'
import json, sys
usage = json.load(open(sys.argv[1]))
statuses = [s for s in usage["budgetStatuses"] if s["policy"]["knowledgeBaseId"] == sys.argv[2]]
assert len(statuses) == 1 and statuses[0]["status"] == "exceeded", statuses
PY

blocked_code="$(curl -sS -o "$tmp_dir/blocked.json" -w '%{http_code}' -X POST "$base/sessions/$session_id/messages" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"query\":\"Second question should be blocked by budget cap\",\"request_id\":\"b41-cap-${stamp}\"}")"
[[ "$blocked_code" == "429" ]] || fail "budget hard-capped chat returned HTTP $blocked_code, want 429 (body: $(cat "$tmp_dir/blocked.json"))"
grep -q "quota_exceeded" "$tmp_dir/blocked.json" || fail "429 body missing quota_exceeded: $(cat "$tmp_dir/blocked.json")"

curl -fsS "$base/audit?action=model_budget_blocked&limit=10" "${dev[@]}" > "$tmp_dir/audit_block.json"
"$PYTHON" - "$tmp_dir/audit_block.json" "$kb_id" <<'PY'
import json, sys
items = json.load(open(sys.argv[1]))["items"]
assert any(item.get("resourceId") == sys.argv[2] and item.get("allowed") is False for item in items), items
PY

printf '\nB41 acceptance passed (kb=%s primary=%s -> backup=%s, budget 429 verified).\n' "$kb_id" "$broken_model" "$deploy_chat"
