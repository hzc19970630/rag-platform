#!/usr/bin/env bash
# Isolated real-stack acceptance for B26 (Standard Q&A FAQ Evidence Entries).
#
# Runs against a disposable Docker Compose project (PostgreSQL + Valkey + MinIO
# + Docreader + API + Worker with TENANT_RLS_MODE=enforce, local deterministic
# embedding & chat) so it verifies 0059_b26_upload_session_tags, strict RLS,
# hybrid vector+keyword recall, citations, M3 refusal, folder ACL non-escalation,
# B24 revision editing, and CSV round-trip without disturbing a developer's .env.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$repo_root"

step() { printf '\n== %s\n' "$*"; }
fail() { printf 'B26 acceptance failed: %s\n' "$*" >&2; exit 1; }

if python3 --version >/dev/null 2>&1; then
  py="python3"
elif python --version >/dev/null 2>&1; then
  py="python"
else
  fail "python3 or python is required"
fi

project="rag-acc-b26-$$"
api_port="${B26_API_PORT:-18096}"
pg_user="${POSTGRES_USER:-rag_platform}"
pg_pass="${POSTGRES_PASSWORD:-change-me-local-only}"
pg_db="${POSTGRES_DB:-rag_platform}"
rls_app_pass="b26-app-pass"
rls_maint_pass="b26-maint-pass"

tmp_dir=".tmp-b26-$$"
mkdir -p "$tmp_dir"
override_file="$tmp_dir/b26-acc.compose.yml"
base_url="http://127.0.0.1:${api_port}"

docreader_override=""
if docker image inspect docker-compose-docreader:latest >/dev/null 2>&1; then
  docreader_override="    image: docker-compose-docreader:latest"
fi
app_image_override=""
build_flag="--build"
if [[ -n "${B26_APP_IMAGE:-}" ]]; then
  app_image_override="    image: ${B26_APP_IMAGE}"
  build_flag=""
fi

api_img_line="${app_image_override}"
worker_img_line="${app_image_override}"
migrate_img_line="${app_image_override}"
seed_img_line="${app_image_override}"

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
${api_img_line}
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
      RATE_LIMIT_PER_MINUTE: "600"
  worker:
${worker_img_line}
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
  migrate:
${migrate_img_line}
    env_file: !override
      - path: ../../.env.example
        required: true
    environment:
      DATABASE_URL: postgres://${pg_user}:${pg_pass}@postgres:5432/${pg_db}?sslmode=disable
  seed:
${seed_img_line}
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
    printf '\n-- B26 acceptance failed; recent api/worker logs --\n' >&2
    dc logs --tail=60 api worker >&2 || true
  fi
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$tmp_dir"
  exit "$rc"
}
trap cleanup EXIT

dev=(-H 'X-Dev-User-ID: u-b26-owner' -H 'X-Dev-Tenant-ID: tenant-b26-a')
viewer=(-H 'X-Dev-User-ID: u-b26-viewer' -H 'X-Dev-Tenant-ID: tenant-b26-a')
other=(-H 'X-Dev-User-ID: u-b26-other' -H 'X-Dev-Tenant-ID: tenant-b26-b')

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

wait_doc_ready() {
  local doc_id="$1" out="$2"
  for _ in $(seq 1 90); do
    request GET "/api/v1/documents/$doc_id/status" 200 "$out" "${dev[@]}"
    local st
    st="$(json 'd["version"]["status"]' "$out")"
    if [[ "$st" == "EVIDENCE_READY" ]]; then
      return 0
    fi
    if [[ "$st" == "FAILED" ]]; then
      cat "$out" >&2
      fail "document $doc_id failed ingestion"
    fi
    sleep 1
  done
  fail "timed out waiting for document $doc_id"
}

step "Starting isolated PostgreSQL, Valkey, MinIO, and Docreader"
dc up -d postgres redis minio docreader
for i in $(seq 1 60); do
  if dc exec -T postgres pg_isready -U "$pg_user" -d "$pg_db" >/dev/null 2>&1; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "postgres did not become ready"
  sleep 1
done

step "Running migrations (incl. 0059_b26_upload_session_tags), seed, and enforce RLS setup"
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
  ('tenant-b26-a', 'FAQ Org A', NOW()),
  ('tenant-b26-b', 'FAQ Org B', NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO users (id, email, display_name, created_at) VALUES
  ('u-b26-owner',  'owner@b26a.test',  'FAQ Owner',  NOW()),
  ('u-b26-viewer', 'viewer@b26a.test', 'FAQ Viewer', NOW()),
  ('u-b26-other',  'owner@b26b.test',  'Other Org',  NOW())
ON CONFLICT (id) DO NOTHING;

INSERT INTO memberships (tenant_id, user_id, role, created_at) VALUES
  ('tenant-b26-a', 'u-b26-owner',  'owner',  NOW()),
  ('tenant-b26-a', 'u-b26-viewer', 'viewer', NOW()),
  ('tenant-b26-b', 'u-b26-other',  'owner',  NOW())
ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL

rls_expected="$("$py" scripts/rls_tables.py --include-children | wc -l | tr -d ' \r')"
rls_actual="$(dc exec -T postgres psql -U "$pg_user" -d "$pg_db" -v ON_ERROR_STOP=1 -Atc "SELECT COUNT(*) FROM pg_policies WHERE schemaname = 'public' AND policyname = 'tenant_isolation'" | tr -d '\r')"
[[ "$rls_actual" == "$rls_expected" ]] || fail "RLS tenant_isolation policies=${rls_actual}, expected=${rls_expected}"
printf 'Verified strict RLS on %s tables (unchanged by 0059_b26_upload_session_tags).\n' "$rls_actual"

step "Starting API & Worker (TENANT_RLS_MODE=enforce, local deterministic embedding & chat)"
dc up -d $build_flag api worker
for i in $(seq 1 60); do
  if curl -fsS "$base_url/readyz" | grep -q '"status":"ok"'; then
    break
  fi
  [[ "$i" -eq 60 ]] && fail "api did not become ready"
  sleep 1
done

step "1. Create standard KB and two ACL-scoped folders (no new KB type)"
request POST /api/v1/knowledge-bases 201 "$tmp_dir/kb.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"name\":\"B26 FAQ Acceptance\"}"
kb_id="$(json 'd["id"]' "$tmp_dir/kb.json")"

request POST "/api/v1/knowledge-bases/$kb_id/folders" 201 "$tmp_dir/fld-pub.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"public-faq"}'
pub_folder_id="$(json 'd["id"]' "$tmp_dir/fld-pub.json")"

request POST "/api/v1/knowledge-bases/$kb_id/folders" 201 "$tmp_dir/fld-sec.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"restricted-faq"}'
sec_folder_id="$(json 'd["id"]' "$tmp_dir/fld-sec.json")"

# Grant u-b26-viewer folder-scoped read ONLY on public-faq (NOT whole KB).
request POST "/api/v1/folders/$pub_folder_id/acl" 200 "$tmp_dir/acl.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -d '{"user_id":"u-b26-viewer","role":"viewer"}'

step "2. Import CSV FAQ via B30 upload session with tagNames=[\"faq\"]"
cat > "$tmp_dir/public-faq.csv" <<'EOF'
问题,答案,相似问,关键词,分类
如何开具增值税电子发票？,登录企业网银进入发票中心即可下载 PDF，编号 B26INV441。,电子发票怎么开；申请开票,电子发票、B26INV441,财务结算
跨境汇款退款多久到账？,原路退回一般需要 3 至 5 个工作日，参考码 B26REFUND882。,退款时效；退汇多久到,退汇、B26REFUND882,支付清算
如何修改预留手机号？,请携带身份证件前往任意网点或通过手机银行人脸核验变更，编码 B26PHONE331。,更换绑定手机,手机号、B26PHONE331,账户安全
EOF
csv_size="$(wc -c < "$tmp_dir/public-faq.csv" | tr -d ' ')"

request POST "/api/v1/knowledge-bases/$kb_id/uploads" 201 "$tmp_dir/upl.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -H "Idempotency-Key: b26-csv-1" \
  -d "{\"filename\":\"public-faq.csv\",\"sizeBytes\":$csv_size,\"mimeType\":\"text/csv\",\"folderId\":\"$pub_folder_id\",\"tagNames\":[\"faq\"]}"
upload_id="$(json 'd["id"]' "$tmp_dir/upl.json")"
faq_tag_id="$(json 'd["tagIds"][0]' "$tmp_dir/upl.json")"
[[ -n "$faq_tag_id" ]] || fail "upload session missing persisted faq tagId"

curl -fsS -X PUT "$base_url/api/v1/uploads/$upload_id/parts/1" "${dev[@]}" \
  -H 'Content-Type: application/octet-stream' --data-binary @"$tmp_dir/public-faq.csv" > /dev/null
request POST "/api/v1/uploads/$upload_id/complete" 202 "$tmp_dir/upl-done.json" "${dev[@]}"
pub_faq_doc_id="$(json 'd["document"]["id"]' "$tmp_dir/upl-done.json")"
wait_doc_ready "$pub_faq_doc_id" "$tmp_dir/pub-faq-status.json"

"$py" - "$tmp_dir/pub-faq-status.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
tags = [t["name"].lower() for t in d.get("tags") or []]
assert "faq" in tags, f"expected faq tag on document status, got {tags}"
PY

request GET "/api/v1/documents/$pub_faq_doc_id/chunks?limit=50" 200 "$tmp_dir/pub-faq-chunks.json" "${dev[@]}"
first_faq_chunk_id="$("$py" - "$tmp_dir/pub-faq-chunks.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
items = d["items"]
assert len(items) == 3, f"expected 3 FAQ pair chunks, got {len(items)}"
for item in items:
    assert item["sourcePath"].startswith("faq:pair:"), f"bad sourcePath: {item['sourcePath']}"
    assert item["editable"] is True, f"FAQ pair must be B24 editable: {item}"
inv = [item for item in items if "B26INV441" in item["content"]]
assert len(inv) == 1, "missing invoice FAQ pair"
print(inv[0]["chunkId"])
PY
)"

# Verify FAQ CSV did NOT create spurious TableAssets.
request GET "/api/v1/knowledge-bases/$kb_id/tables" 200 "$tmp_dir/tables.json" "${dev[@]}"
"$py" - "$tmp_dir/tables.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert len(d.get("items") or []) == 0, f"FAQ CSV must not create TableAssets, got {d}"
PY

step "3. Import restricted Markdown FAQ (multipart tag_names=faq) & plain non-FAQ doc"
cat > "$tmp_dir/restricted-faq.md" <<'EOF'
# 内部风控 FAQ

Q1: 核心密钥应急轮换窗口是多少？
关键词：应急轮换、B26SECRET993
A1: 核心生产主密钥应急轮换 SLA 为 2 小时，内部暗号 B26SECRET993。
EOF

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/sec-up.json" "${dev[@]}" \
  -H "Idempotency-Key: b26-sec-1" \
  -F "file=@$tmp_dir/restricted-faq.md;type=text/markdown" \
  -F "folder_id=$sec_folder_id" \
  -F "tag_names=faq"
sec_faq_doc_id="$(json 'd["document"]["id"]' "$tmp_dir/sec-up.json")"
wait_doc_ready "$sec_faq_doc_id" "$tmp_dir/sec-faq-status.json"

cat > "$tmp_dir/plain-policy.md" <<'EOF'
# 常规办公制度

员工出差报销标准详见年度财务手册，标识码 B26PLAIN774。
EOF
request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/plain-up.json" "${dev[@]}" \
  -H "Idempotency-Key: b26-plain-1" \
  -F "file=@$tmp_dir/plain-policy.md;type=text/markdown" \
  -F "folder_id=$pub_folder_id"
plain_doc_id="$(json 'd["document"]["id"]' "$tmp_dir/plain-up.json")"
wait_doc_ready "$plain_doc_id" "$tmp_dir/plain-status.json"

step "4. Verify hybrid search (evidenceKind=faq_pair, vector+keyword, no neighbour pollution, tag narrowing)"
request POST /api/v1/search 200 "$tmp_dir/search-faq.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"电子发票怎么开 B26INV441\",\"tagIds\":[\"$faq_tag_id\"]}"
"$py" - "$tmp_dir/search-faq.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
items = d.get("items") or []
assert len(items) >= 1, f"expected FAQ hit, got {d}"
top = items[0]
assert "B26INV441" in top["content"], f"unexpected top hit: {top}"
assert top.get("evidenceKind") == "faq_pair", f"expected evidenceKind=faq_pair, got {top.get('evidenceKind')}"
assert any(c in ("vector", "both") for c in (top.get("channels") or [])), f"expected vector/both recall channel, got {top.get('channels')}"
for item in items:
    if "neighbor" in (item.get("channels") or []):
        raise AssertionError(f"FAQ chunk must not pull neighbour chunks: {item}")
PY

request POST /api/v1/search 200 "$tmp_dir/search-plain-tagged.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"B26PLAIN774\",\"tagIds\":[\"$faq_tag_id\"]}"
"$py" - "$tmp_dir/search-plain-tagged.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
for item in d.get("items") or []:
    assert "B26PLAIN774" not in item["content"], f"non-FAQ doc leaked through faq tag filter: {item}"
PY

step "5. Security negative: tag filter never widens folder ACL or tenant scope"
request POST /api/v1/search 200 "$tmp_dir/viewer-pub.json" "${viewer[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"B26INV441\",\"tagIds\":[\"$faq_tag_id\"]}"
"$py" - "$tmp_dir/viewer-pub.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert any("B26INV441" in i["content"] for i in d.get("items") or []), f"viewer should read public-faq: {d}"
PY

request POST /api/v1/search 200 "$tmp_dir/viewer-sec.json" "${viewer[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"B26SECRET993\",\"tagIds\":[\"$faq_tag_id\"]}"
"$py" - "$tmp_dir/viewer-sec.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
for item in d.get("items") or []:
    assert "B26SECRET993" not in item["content"], f"ACL escalation via faq tag: {item}"
PY

request POST /api/v1/search 403 "$tmp_dir/other-sec.json" "${other[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"B26INV441\",\"tagIds\":[\"$faq_tag_id\"]}"

step "6. Verify grounded Ask with tagIds (citation + M3 refusal)"
request POST /api/v1/sessions 201 "$tmp_dir/sess.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledge_base_id\":\"$kb_id\",\"title\":\"B26 FAQ Chat\"}"
sess_id="$(json 'd["id"]' "$tmp_dir/sess.json")"

curl -sS -N -m 30 -X POST "$base_url/api/v1/sessions/$sess_id/messages" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"query\":\"如何开具增值税电子发票 B26INV441？\",\"requestId\":\"b26-ask-hit\",\"tagIds\":[\"$faq_tag_id\"]}" > "$tmp_dir/ask-hit.sse"
request GET "/api/v1/sessions/$sess_id/messages" 200 "$tmp_dir/ask-hit-msgs.json" "${dev[@]}"
"$py" - "$tmp_dir/ask-hit-msgs.json" "$first_faq_chunk_id" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
target_chunk = sys.argv[2]
assistants = [m for m in d.get("items") or [] if m["message"]["role"] == "assistant"]
assert assistants, f"expected assistant message, got {d}"
last = assistants[-1]
assert last["message"]["status"] == "COMPLETED", f"expected COMPLETED answer, got {last['message']}"
cites = last.get("citations") or []
assert any(c["chunkId"] == target_chunk for c in cites), f"expected citation to FAQ chunk {target_chunk}, got {cites}"
PY

# Non-FAQ document queried under faq tagIds with an unmatched tagId must trigger M3 refusal.
request POST "/api/v1/knowledge-bases/$kb_id/tags" 201 "$tmp_dir/empty-tag.json" "${dev[@]}" \
  -H 'Content-Type: application/json' -d '{"name":"unused-empty-tag"}'
empty_tag_id="$(json 'd["id"]' "$tmp_dir/empty-tag.json")"
curl -sS -N -m 30 -X POST "$base_url/api/v1/sessions/$sess_id/messages" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d "{\"query\":\"如何开具增值税电子发票 B26INV441？\",\"requestId\":\"b26-ask-refuse\",\"tagIds\":[\"$empty_tag_id\"]}" > "$tmp_dir/ask-refuse.sse"
request GET "/api/v1/sessions/$sess_id/messages" 200 "$tmp_dir/ask-refuse-msgs.json" "${dev[@]}"
"$py" - "$tmp_dir/ask-refuse-msgs.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assistants = [m for m in d.get("items") or [] if m["message"]["role"] == "assistant"]
last = assistants[-1]
assert last["message"]["status"] == "REFUSED", f"expected M3 REFUSED when tag scope has 0 matches, got {last['message']}"
assert last["message"].get("errorCode") == "insufficient_evidence", f"expected insufficient_evidence, got {last['message']}"
PY

step "7. Verify B24 immutable revision editing on FAQ pair & CSV round-trip re-import"
request POST "/api/v1/chunks/$first_faq_chunk_id/revisions" 200 "$tmp_dir/faq-r2.json" "${dev[@]}" \
  -H 'Content-Type: application/json' \
  -d '{"content":"问题：如何开具增值税电子发票？\n相似问：电子发票怎么开；申请开票\n关键词：电子发票、B26INV441\n答案：登录企业网银进入发票中心下载，支持专票与普票，修订标识 B26REVISEDR2556。","reason":"B26 FAQ 修订验证"}'
rev_num="$(json 'd["currentRevision"]' "$tmp_dir/faq-r2.json")"
[[ "$rev_num" == "2" ]] || fail "expected FAQ revision 2, got $rev_num"

request GET "/api/v1/chunks/$first_faq_chunk_id?revision=1" 200 "$tmp_dir/faq-r1.json" "${dev[@]}"
"$py" - "$tmp_dir/faq-r1.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert "B26INV441" in d["content"] and "B26REVISEDR2556" not in d["content"], f"historical r1 altered: {d}"
PY

request POST /api/v1/search 200 "$tmp_dir/search-r2.json" "${dev[@]}" -H 'Content-Type: application/json' \
  -d "{\"knowledgeBaseId\":\"$kb_id\",\"query\":\"B26REVISEDR2556\",\"tagIds\":[\"$faq_tag_id\"]}"
"$py" - "$tmp_dir/search-r2.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
assert any("B26REVISEDR2556" in i["content"] for i in d.get("items") or []), f"edited FAQ r2 not searchable: {d}"
PY

request GET "/api/v1/documents/$pub_faq_doc_id/chunks?limit=50" 200 "$tmp_dir/export-chunks.json" "${dev[@]}"
"$py" - "$tmp_dir/export-chunks.json" "$tmp_dir/roundtrip-faq.csv" <<'PY'
import csv, json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
with open(sys.argv[2], "w", encoding="utf-8-sig", newline="") as f:
    w = csv.writer(f)
    w.writerow(["问题", "答案", "相似问", "关键词", "分类"])
    for item in d["items"]:
        q = a = sim = kw = ""
        ans_lines = []
        in_ans = False
        for line in item["content"].splitlines():
            if in_ans:
                ans_lines.append(line)
            elif line.startswith("问题："):
                q = line[len("问题："):].strip()
            elif line.startswith("相似问："):
                sim = line[len("相似问："):].strip()
            elif line.startswith("关键词："):
                kw = line[len("关键词："):].strip()
            elif line.startswith("答案："):
                in_ans = True
                ans_lines.append(line[len("答案："):].strip())
        a = "\n".join(ans_lines).strip()
        w.writerow([q, a, sim, kw, ""])
PY

request POST "/api/v1/knowledge-bases/$kb_id/documents" 202 "$tmp_dir/rt-up.json" "${dev[@]}" \
  -H "Idempotency-Key: b26-rt-1" \
  -F "file=@$tmp_dir/roundtrip-faq.csv;type=text/csv" \
  -F "folder_id=$pub_folder_id" \
  -F "tag_names=faq"
rt_doc_id="$(json 'd["document"]["id"]' "$tmp_dir/rt-up.json")"
wait_doc_ready "$rt_doc_id" "$tmp_dir/rt-status.json"
request GET "/api/v1/documents/$rt_doc_id/chunks?limit=50" 200 "$tmp_dir/rt-chunks.json" "${dev[@]}"
"$py" - "$tmp_dir/rt-chunks.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
items = d["items"]
assert len(items) == 3, f"round-trip CSV expected 3 FAQ pairs, got {len(items)}"
assert any("B26REVISEDR2556" in i["content"] for i in items), "round-trip CSV lost B24 revised text"
PY

printf '\nB26 acceptance passed: all 7 isolated enforce-RLS checks succeeded.\n'
