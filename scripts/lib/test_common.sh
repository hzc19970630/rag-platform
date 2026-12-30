#!/usr/bin/env sh
# Self-test suite for scripts/lib/common.sh.
# Runs under both POSIX sh and bash with zero live network or database dependencies.
set -eu

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
COMMON_SH="${SCRIPT_DIR}/common.sh"

TESTS_PASSED=0
TESTS_FAILED=0

assert_eq() {
  _exp="$1"
  _got="$2"
  _msg="$3"
  if [ "$_exp" = "$_got" ]; then
    TESTS_PASSED=$((TESTS_PASSED + 1))
    printf '  PASS: %s\n' "$_msg"
  else
    TESTS_FAILED=$((TESTS_FAILED + 1))
    printf '  FAIL: %s (expected=%s got=%s)\n' "$_msg" "$_exp" "$_got" >&2
  fi
}

assert_contains() {
  _needle="$1"
  _haystack="$2"
  _msg="$3"
  case "$_haystack" in
    *"$_needle"*)
      TESTS_PASSED=$((TESTS_PASSED + 1))
      printf '  PASS: %s\n' "$_msg"
      ;;
    *)
      TESTS_FAILED=$((TESTS_FAILED + 1))
      printf '  FAIL: %s (missing %s in %s)\n' "$_msg" "$_needle" "$_haystack" >&2
      ;;
  esac
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# Source common.sh twice to verify idempotent load guard.
# shellcheck source=scripts/lib/common.sh
. "$COMMON_SH"
. "$COMMON_SH"

printf '== testing logging, step, fail, require_cmd\n'
RAG_SCRIPT_NAME="common-test"
out_step="$(step "phase one")"
assert_contains "== phase one" "$out_step" "step formats section heading"

out_info="$(log_info "hello world")"
assert_eq "[common-test] hello world" "$out_info" "log_info prefixes RAG_SCRIPT_NAME"

fail_rc=0
fail_out="$( (fail "boom detail") 2>&1 )" || fail_rc=$?
assert_eq "1" "$fail_rc" "fail exits with status 1"
assert_eq "common-test failed: boom detail" "$fail_out" "fail writes formatted stderr"

require_cmd sh awk sed
TESTS_PASSED=$((TESTS_PASSED + 1))
printf '  PASS: require_cmd accepts installed commands\n'

missing_rc=0
missing_out="$( (require_cmd __definitely_missing_cmd_xyz__) 2>&1 )" || missing_rc=$?
assert_eq "1" "$missing_rc" "require_cmd fails on missing binary"
assert_contains "required command not found: __definitely_missing_cmd_xyz__" "$missing_out" "require_cmd reports missing binary"

printf '== testing json_field (default engine + pure POSIX awk engine)\n'
cat >"$TMP_DIR/sample.json" <<'JSON'
{
  "document": {
    "id": "doc-42",
    "status": "EVIDENCE_READY",
    "title": "Line1\n\"Quoted\""
  },
  "items": [
    {"chunkId": "c-0", "score": 0.95, "editable": true},
    {"chunkId": "c-1", "score": 0.80, "editable": false}
  ],
  "empty": null,
  "count": 2
}
JSON

for engine in auto awk; do
  RAG_JSON_ENGINE="$engine"
  assert_eq "doc-42" "$(json_field "$TMP_DIR/sample.json" "document.id")" "json_field[$engine] nested string"
  assert_eq "EVIDENCE_READY" "$(json_field "$TMP_DIR/sample.json" "document.status")" "json_field[$engine] sibling key"
  assert_eq "c-0" "$(json_field "$TMP_DIR/sample.json" "items.0.chunkId")" "json_field[$engine] array index 0"
  assert_eq "c-1" "$(json_field "$TMP_DIR/sample.json" "items.1.chunkId")" "json_field[$engine] array index 1"
  assert_eq "true" "$(json_field "$TMP_DIR/sample.json" "items.0.editable")" "json_field[$engine] boolean true"
  assert_eq "false" "$(json_field "$TMP_DIR/sample.json" "items.1.editable")" "json_field[$engine] boolean false"
  assert_eq "2" "$(json_field "$TMP_DIR/sample.json" "count")" "json_field[$engine] integer"
  assert_eq "fallback" "$(json_field "$TMP_DIR/sample.json" "empty" "fallback")" "json_field[$engine] null uses default"
  assert_eq "none" "$(json_field "$TMP_DIR/sample.json" "missing.path" "none")" "json_field[$engine] missing uses default"
  assert_eq "doc-42" "$(json_field - "document.id" <"$TMP_DIR/sample.json")" "json_field[$engine] stdin (-)"

  miss_rc=0
  json_field "$TMP_DIR/sample.json" "does.not.exist" >/dev/null 2>&1 || miss_rc=$?
  assert_eq "1" "$miss_rc" "json_field[$engine] errors on missing path without default"
done
RAG_JSON_ENGINE="auto"

printf '== testing http_request\n'
FAKE_CURL="$TMP_DIR/fake_curl.sh"
cat >"$FAKE_CURL" <<'SH'
#!/usr/bin/env sh
set -eu
out=""
method=""
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w) shift 2 ;;
    -X) method="$2"; shift 2 ;;
    -H|-d) shift 2 ;;
    -sS) shift ;;
    http://*|https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
printf '%s %s\n' "$method" "$url" >"${FAKE_CURL_LOG}"
body="${FAKE_CURL_BODY:-}"
if [ -z "$body" ]; then body='{"ok":true}'; fi
printf '%s' "$body" >"$out"
printf '%s' "${FAKE_CURL_CODE:-200}"
SH
chmod +x "$FAKE_CURL"

RAG_CURL_BIN="$FAKE_CURL"
RAG_BASE_URL="http://127.0.0.1:19999"
export FAKE_CURL_LOG="$TMP_DIR/curl.log"

export FAKE_CURL_CODE="200"
export FAKE_CURL_BODY='{"status":"ok"}'
http_request GET /readyz 200 "$TMP_DIR/resp.json"
assert_eq "GET http://127.0.0.1:19999/readyz" "$(cat "$FAKE_CURL_LOG")" "http_request resolves relative path via RAG_BASE_URL"
assert_eq "ok" "$(json_field "$TMP_DIR/resp.json" status)" "http_request writes response body"

export FAKE_CURL_CODE="202"
http_request POST "http://example.local/items" "201,202" "$TMP_DIR/resp.json" -H "X-Test: 1"
assert_eq "POST http://example.local/items" "$(cat "$FAKE_CURL_LOG")" "http_request accepts full URL and multi-status"

export FAKE_CURL_CODE="404"
got_any="$(http_request GET /missing '*' "$TMP_DIR/resp.json")"
assert_eq "404" "$got_any" "http_request wildcard returns status code"

export FAKE_CURL_CODE="500"
export FAKE_CURL_BODY='{"error":"internal"}'
bad_rc=0
bad_out="$( (http_request GET /boom 200 "$TMP_DIR/resp.json") 2>&1 )" || bad_rc=$?
assert_eq "1" "$bad_rc" "http_request fails on unexpected status"
assert_contains "unexpected HTTP status 500" "$bad_out" "http_request prints mismatch diagnostic"

printf '== testing psql_exec and psql_value\n'
FAKE_PSQL="$TMP_DIR/fake_psql.sh"
cat >"$FAKE_PSQL" <<'SH'
#!/usr/bin/env sh
set -eu
printf '%s\n' "$*" >"${FAKE_PSQL_LOG}"
printf '  42 \r\n'
SH
chmod +x "$FAKE_PSQL"

FAKE_DOCKER="$TMP_DIR/fake_docker.sh"
cat >"$FAKE_DOCKER" <<'SH'
#!/usr/bin/env sh
set -eu
printf '%s\n' "$*" >"${FAKE_DOCKER_LOG}"
printf 'ok_compose\r\n'
SH
chmod +x "$FAKE_DOCKER"

export FAKE_PSQL_LOG="$TMP_DIR/psql.log"
export FAKE_DOCKER_LOG="$TMP_DIR/docker.log"
RAG_PSQL_BIN="$FAKE_PSQL"
RAG_DOCKER_BIN="$FAKE_DOCKER"

RAG_DATABASE_URL="postgres://u:p@localhost:5432/db"
RAG_PSQL_USE_COMPOSE=0
val_direct="$(psql_value "SELECT 42;")"
assert_eq "42" "$(printf '%s' "$val_direct" | sed 's/^[[:space:]]*//')" "psql_value trims CR and trailing whitespace (direct URL)"
assert_contains "postgres://u:p@localhost:5432/db -v ON_ERROR_STOP=1 -Atc SELECT 42;" "$(cat "$FAKE_PSQL_LOG")" "psql_exec direct URL passes ON_ERROR_STOP"

RAG_PSQL_USE_COMPOSE=1
RAG_COMPOSE_PROJECT="testproj"
RAG_COMPOSE_FILE="deploy/docker-compose/docker-compose.yml"
RAG_COMPOSE_ENV_FILE=".env.example"
val_compose="$(psql_value "SELECT 1;")"
assert_eq "ok_compose" "$val_compose" "psql_value via docker compose returns trimmed value"
assert_contains "compose -p testproj --env-file .env.example -f deploy/docker-compose/docker-compose.yml exec -T postgres" "$(cat "$FAKE_DOCKER_LOG")" "psql_exec compose constructs flags safely"
unset RAG_DATABASE_URL RAG_PSQL_USE_COMPOSE RAG_COMPOSE_PROJECT RAG_COMPOSE_ENV_FILE

printf '== testing wait_doc_ready\n'
STATE_FILE="$TMP_DIR/poll_count"
printf '0\n' >"$STATE_FILE"
POLL_CURL="$TMP_DIR/poll_curl.sh"
cat >"$POLL_CURL" <<'SH'
#!/usr/bin/env sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w|-X|-H|-d) shift 2 ;;
    *) shift ;;
  esac
done
count="$(cat "$WAIT_STATE_FILE")"
count=$((count + 1))
printf '%s\n' "$count" >"$WAIT_STATE_FILE"
if [ "${WAIT_MODE:-ready}" = "fail" ]; then
  printf '{"document":{"status":"FAILED"}}' >"$out"
elif [ "${WAIT_MODE:-ready}" = "timeout" ]; then
  printf '{"pipeline":{"status":"PARSING"}}' >"$out"
elif [ "$count" -lt 3 ]; then
  printf '{"document":{"status":"EMBEDDING"}}' >"$out"
else
  printf '{"document":{"status":"EVIDENCE_READY"}}' >"$out"
fi
printf '200'
SH
chmod +x "$POLL_CURL"

export WAIT_STATE_FILE="$STATE_FILE"
RAG_CURL_BIN="$POLL_CURL"
RAG_SLEEP_CMD="true"

export WAIT_MODE="ready"
wait_doc_ready "doc-123" 10 1 -H "X-Dev-User-ID: dev-user"
assert_eq "3" "$(cat "$STATE_FILE")" "wait_doc_ready polls until EVIDENCE_READY"

export WAIT_MODE="fail"
wd_fail_rc=0
wd_fail_out="$( (wait_doc_ready "doc-bad" 10 1) 2>&1 )" || wd_fail_rc=$?
assert_eq "1" "$wd_fail_rc" "wait_doc_ready fails fast on FAILED"
assert_contains "entered terminal status FAILED" "$wd_fail_out" "wait_doc_ready reports terminal status"

export WAIT_MODE="timeout"
wd_to_rc=0
wd_to_out="$( (wait_doc_ready "doc-slow" 2 1) 2>&1 )" || wd_to_rc=$?
assert_eq "1" "$wd_to_rc" "wait_doc_ready fails on timeout"
assert_contains "timed out after 2s" "$wd_to_out" "wait_doc_ready reports timeout"

printf '== testing cleanup_trap (LIFO order + exit code preservation)\n'
TRAP_LOG="$TMP_DIR/trap.log"
trap_rc=0
(
  # shellcheck source=scripts/lib/common.sh
  . "$COMMON_SH"
  cleanup_reset
  cleanup_trap "printf 'first\n' >>'$TRAP_LOG'"
  cleanup_trap "printf 'second\n' >>'$TRAP_LOG'"
  exit 7
) || trap_rc=$?
assert_eq "7" "$trap_rc" "cleanup_trap preserves original exit code"
assert_eq "second first" "$(tr '\n' ' ' <"$TRAP_LOG" | sed 's/[[:space:]]*$//')" "cleanup_trap runs handlers in LIFO order"

printf '== testing json_field awk backslash default and wait_doc_ready HTTP error cleanup\n'
BACKSLASH_DEF='C:\new\tab'
awk_bs="$(RAG_JSON_ENGINE=awk json_field "$TMP_DIR/sample.json" "missing.path" "$BACKSLASH_DEF")"
assert_eq "$BACKSLASH_DEF" "$awk_bs" "awk json_field preserves literal backslashes in default value"

ERR_CURL="$TMP_DIR/err_curl.sh"
cat >"$ERR_CURL" <<'SH'
#!/usr/bin/env sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w|-X|-H|-d) shift 2 ;;
    *) shift ;;
  esac
done
printf '{"error":"boom"}' >"$out"
printf '500'
SH
chmod +x "$ERR_CURL"
RAG_CURL_BIN="$ERR_CURL"
wd_err_rc=0
wd_err_out="$( (wait_doc_ready "doc-err" 5 1) 2>&1 )" || wd_err_rc=$?
assert_eq "1" "$wd_err_rc" "wait_doc_ready fails on HTTP 500"
assert_contains "unexpected HTTP status 500" "$wd_err_out" "wait_doc_ready reports non-200 status"

printf '\nResults: %d passed, %d failed\n' "$TESTS_PASSED" "$TESTS_FAILED"
if [ "$TESTS_FAILED" -ne 0 ]; then
  exit 1
fi
