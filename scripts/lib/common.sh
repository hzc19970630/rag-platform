# Shared shell helpers for scripts/*.sh acceptance, verification, and ops drills.
# Compatible with both POSIX sh (BusyBox/dash) and bash (set -euo pipefail).
#
# Usage:
#   # shellcheck source=scripts/lib/common.sh
#   . "$(cd "$(dirname "$0")" && pwd)/lib/common.sh"
#   RAG_SCRIPT_NAME="B42 acceptance"

if [ "${RAG_SCRIPTS_COMMON_LOADED:-0}" = "1" ]; then
  return 0 2>/dev/null || exit 0
fi
RAG_SCRIPTS_COMMON_LOADED=1

_RAG_CLEANUP_HANDLERS=""
_RAG_CLEANUP_RUNNING=0
_RAG_NL='
'

log_info() {
  printf '[%s] %s\n' "${RAG_SCRIPT_NAME:-info}" "$*"
}

step() {
  printf '\n== %s\n' "$*"
}

fail() {
  printf '%s failed: %s\n' "${RAG_SCRIPT_NAME:-script}" "$*" >&2
  exit 1
}

require_cmd() {
  for _rag_cmd in "$@"; do
    if ! command -v "$_rag_cmd" >/dev/null 2>&1; then
      fail "required command not found: $_rag_cmd"
    fi
  done
}

_rag_detect_python() {
  if [ -n "${PYTHON_BIN:-}" ] && "$PYTHON_BIN" -c 'import sys' >/dev/null 2>&1; then
    printf '%s\n' "$PYTHON_BIN"
    return 0
  fi
  if command -v python3 >/dev/null 2>&1 && python3 -c 'import sys' >/dev/null 2>&1; then
    printf '%s\n' "python3"
    return 0
  fi
  if command -v python >/dev/null 2>&1 && python -c 'import sys' >/dev/null 2>&1; then
    printf '%s\n' "python"
    return 0
  fi
  return 1
}

# Pure POSIX awk JSON field extractor fallback (no python3/jq required).
# Supports nested objects, arrays, string escapes, numbers, booleans, and null.
_rag_json_field_awk() {
  _rag_jf_file="$1"
  _rag_jf_path="$2"
  _rag_jf_has_default="$3"
  _rag_jf_default="$4"

  _RAG_AWK_PATH="$_rag_jf_path" \
  _RAG_AWK_HAS_DEFAULT="$_rag_jf_has_default" \
  _RAG_AWK_DEFAULT="$_rag_jf_default" \
  awk '
    function skip_ws() {
      while (pos <= len) {
        c = substr(src, pos, 1)
        if (c == " " || c == "\t" || c == "\n" || c == "\r") pos++
        else break
      }
    }
    function parse_string(    res, c, esc) {
      if (substr(src, pos, 1) != "\"") { err = "expected string"; return "" }
      pos++
      res = ""
      while (pos <= len) {
        c = substr(src, pos, 1)
        pos++
        if (c == "\"") return res
        if (c == "\\") {
          esc = substr(src, pos, 1)
          pos++
          if (esc == "\"" || esc == "\\" || esc == "/") res = res esc
          else if (esc == "n") res = res "\n"
          else if (esc == "r") res = res "\r"
          else if (esc == "t") res = res "\t"
          else if (esc == "b") res = res "\b"
          else if (esc == "f") res = res "\f"
          else if (esc == "u") { pos += 4; res = res "?" }
          else res = res esc
        } else {
          res = res c
        }
      }
      err = "unterminated string"
      return ""
    }
    function parse_value(path,    c, key, idx, start, val, child_path) {
      skip_ws()
      if (pos > len) { err = "unexpected EOF"; return }
      c = substr(src, pos, 1)
      if (c == "{") {
        pos++
        skip_ws()
        if (substr(src, pos, 1) == "}") { pos++; return }
        while (pos <= len && err == "") {
          skip_ws()
          key = parse_string()
          if (err != "") return
          skip_ws()
          if (substr(src, pos, 1) != ":") { err = "expected :"; return }
          pos++
          child_path = (path == "" ? key : path "." key)
          parse_value(child_path)
          if (err != "") return
          skip_ws()
          c = substr(src, pos, 1)
          if (c == ",") { pos++ }
          else if (c == "}") { pos++; return }
          else { err = "expected , or }"; return }
        }
      } else if (c == "[") {
        pos++
        skip_ws()
        if (substr(src, pos, 1) == "]") { pos++; return }
        idx = 0
        while (pos <= len && err == "") {
          child_path = (path == "" ? idx : path "." idx)
          parse_value(child_path)
          if (err != "") return
          idx++
          skip_ws()
          c = substr(src, pos, 1)
          if (c == ",") { pos++ }
          else if (c == "]") { pos++; return }
          else { err = "expected , or ]"; return }
        }
      } else if (c == "\"") {
        val = parse_string()
        if (err == "" && path == target_path) { found = 1; found_val = val; found_null = 0 }
      } else {
        start = pos
        while (pos <= len) {
          c = substr(src, pos, 1)
          if (c == "," || c == "}" || c == "]" || c == " " || c == "\t" || c == "\n" || c == "\r") break
          pos++
        }
        val = substr(src, start, pos - start)
        if (path == target_path) {
          found = 1
          if (val == "null") { found_null = 1; found_val = "" }
          else { found_null = 0; found_val = val }
        }
      }
    }
    BEGIN {
      target_path = ENVIRON["_RAG_AWK_PATH"]
      has_default = ENVIRON["_RAG_AWK_HAS_DEFAULT"]
      default_val = ENVIRON["_RAG_AWK_DEFAULT"]
      src = ""; err = ""; found = 0; found_null = 0; found_val = ""
    }
    { src = src $0 "\n" }
    END {
      len = length(src)
      pos = 1
      parse_value("")
      if (err != "") {
        printf "json_field: parse error: %s\n", err > "/dev/stderr"
        exit 1
      }
      if (!found || found_null) {
        if (has_default == "1") {
          print default_val
          exit 0
        }
        printf "json_field: path not found: %s\n", target_path > "/dev/stderr"
        exit 1
      }
      print found_val
    }
  ' "$_rag_jf_file"
}

# Extract a dotted path (e.g. "document.id", "items.0.chunkId") from JSON file or stdin ("-").
# Usage: json_field <file_or_dash> <dotted.path> [default_value]
json_field() {
  if [ "$#" -lt 2 ]; then
    fail "json_field requires <file_or_dash> <dotted.path> [default_value]"
  fi
  _rag_jf_input="$1"
  _rag_jf_path="$2"
  _rag_jf_has_default=0
  _rag_jf_default=""
  if [ "$#" -ge 3 ]; then
    _rag_jf_has_default=1
    _rag_jf_default="$3"
  fi

  _rag_jf_engine="${RAG_JSON_ENGINE:-auto}"
  _rag_jf_tmp=""
  _rag_jf_target="$_rag_jf_input"
  if [ "$_rag_jf_input" = "-" ]; then
    _rag_jf_tmp="$(mktemp)"
    cat >"$_rag_jf_tmp"
    _rag_jf_target="$_rag_jf_tmp"
  elif [ ! -r "$_rag_jf_input" ]; then
    printf 'json_field: file not readable: %s\n' "$_rag_jf_input" >&2
    return 1
  fi

  _rag_jf_rc=0
  if [ "$_rag_jf_engine" = "auto" ] || [ "$_rag_jf_engine" = "python" ]; then
    if _rag_jf_py="$(_rag_detect_python)"; then
      "$_rag_jf_py" - "$_rag_jf_target" "$_rag_jf_path" "$_rag_jf_has_default" "$_rag_jf_default" <<'PY' || _rag_jf_rc=$?
import json
import sys

path_file, dotted, has_default, default_val = sys.argv[1], sys.argv[2], sys.argv[3] == "1", sys.argv[4]
try:
    with open(path_file, "r", encoding="utf-8") as fh:
        cur = json.load(fh)
except Exception as exc:
    sys.stderr.write(f"json_field: parse error: {exc}\n")
    raise SystemExit(1)

missing = False
for part in dotted.split("."):
    if isinstance(cur, list) and part.isdigit():
        idx = int(part)
        if 0 <= idx < len(cur):
            cur = cur[idx]
        else:
            missing = True
            break
    elif isinstance(cur, dict) and part in cur:
        cur = cur[part]
    else:
        missing = True
        break

if missing or cur is None:
    if has_default:
        print(default_val)
        raise SystemExit(0)
    sys.stderr.write(f"json_field: path not found: {dotted}\n")
    raise SystemExit(1)

if isinstance(cur, bool):
    print("true" if cur else "false")
elif isinstance(cur, (dict, list)):
    print(json.dumps(cur, ensure_ascii=False, separators=(",", ":")))
else:
    print(cur)
PY
      if [ -n "$_rag_jf_tmp" ]; then rm -f "$_rag_jf_tmp"; fi
      return "$_rag_jf_rc"
    elif [ "$_rag_jf_engine" = "python" ]; then
      if [ -n "$_rag_jf_tmp" ]; then rm -f "$_rag_jf_tmp"; fi
      fail "json_field: python engine requested but python3/python not found"
    fi
  fi

  if [ "$_rag_jf_engine" = "auto" ] || [ "$_rag_jf_engine" = "jq" ]; then
    if command -v jq >/dev/null 2>&1; then
      _rag_jq_out="$(jq -r --arg path "$_rag_jf_path" '
        reduce ($path | split("."))[] as $seg (
          .;
          if . == null then null
          elif (type == "array") and ($seg | test("^[0-9]+$")) then .[$seg | tonumber]
          elif (type == "object") then .[$seg]
          else null
          end
        )
        | if . == null then "__RAG_NULL__"
          elif (type == "object" or type == "array") then tojson
          else tostring
          end
      ' "$_rag_jf_target" 2>/dev/null)" || _rag_jf_rc=$?
      if [ -n "$_rag_jf_tmp" ]; then rm -f "$_rag_jf_tmp"; fi
      if [ "$_rag_jf_rc" -ne 0 ]; then
        printf 'json_field: jq failed for path: %s\n' "$_rag_jf_path" >&2
        return "$_rag_jf_rc"
      fi
      if [ "$_rag_jq_out" = "__RAG_NULL__" ]; then
        if [ "$_rag_jf_has_default" = "1" ]; then
          printf '%s\n' "$_rag_jf_default"
          return 0
        fi
        printf 'json_field: path not found: %s\n' "$_rag_jf_path" >&2
        return 1
      fi
      printf '%s\n' "$_rag_jq_out"
      return 0
    elif [ "$_rag_jf_engine" = "jq" ]; then
      if [ -n "$_rag_jf_tmp" ]; then rm -f "$_rag_jf_tmp"; fi
      fail "json_field: jq engine requested but jq not found"
    fi
  fi

  _rag_json_field_awk "$_rag_jf_target" "$_rag_jf_path" "$_rag_jf_has_default" "$_rag_jf_default" || _rag_jf_rc=$?
  if [ -n "$_rag_jf_tmp" ]; then rm -f "$_rag_jf_tmp"; fi
  return "$_rag_jf_rc"
}

_rag_resolve_base_url() {
  if [ -n "${RAG_BASE_URL:-}" ]; then
    printf '%s' "${RAG_BASE_URL%/}"
  elif [ -n "${BASE_URL:-}" ]; then
    printf '%s' "${BASE_URL%/}"
  elif [ -n "${base_url:-}" ]; then
    printf '%s' "${base_url%/}"
  else
    printf 'http://127.0.0.1:%s' "${API_PORT:-8082}"
  fi
}

# Issue an HTTP request and assert the response status code.
# Usage: http_request <method> <url_or_path> <expected_status> <output_file> [curl_args...]
# <expected_status> may be a single code ("200"), comma/pipe list ("200,201"),
# or "*" (accepts any code and prints the status code to stdout).
http_request() {
  if [ "$#" -lt 4 ]; then
    fail "http_request requires <method> <url_or_path> <expected_status> <output_file> [curl_args...]"
  fi
  _rag_http_method="$1"
  _rag_http_target="$2"
  _rag_http_expected="$3"
  _rag_http_output="$4"
  shift 4

  case "$_rag_http_target" in
    http://*|https://*) _rag_http_url="$_rag_http_target" ;;
    /*) _rag_http_url="$(_rag_resolve_base_url)$_rag_http_target" ;;
    *) _rag_http_url="$(_rag_resolve_base_url)/$_rag_http_target" ;;
  esac

  _rag_http_curl="${RAG_CURL_BIN:-curl}"
  _rag_http_code="$("$_rag_http_curl" -sS -o "$_rag_http_output" -w '%{http_code}' -X "$_rag_http_method" "$_rag_http_url" "$@")" \
    || fail "http_request transport error on $_rag_http_method $_rag_http_url"

  if [ "$_rag_http_expected" = "*" ]; then
    printf '%s\n' "$_rag_http_code"
    return 0
  fi

  _rag_http_matched=0
  _rag_http_list="$(printf '%s' "$_rag_http_expected" | tr '|' ',')"
  case ",${_rag_http_list}," in
    *,"${_rag_http_code}",*) _rag_http_matched=1 ;;
  esac

  if [ "$_rag_http_matched" != "1" ]; then
    printf 'expected HTTP %s for %s %s, got %s:\n' "$_rag_http_expected" "$_rag_http_method" "$_rag_http_url" "$_rag_http_code" >&2
    if [ -r "$_rag_http_output" ]; then
      head -c 2000 "$_rag_http_output" >&2 || true
      printf '\n' >&2
    fi
    fail "unexpected HTTP status $_rag_http_code (expected $_rag_http_expected) for $_rag_http_method $_rag_http_url"
  fi
}

# Execute SQL via direct psql (when RAG_DATABASE_URL/DATABASE_URL is set) or
# docker compose exec -T postgres psql.
# Usage: psql_exec <sql> [extra_psql_args...]
psql_exec() {
  if [ "$#" -lt 1 ]; then
    fail "psql_exec requires <sql> [extra_psql_args...]"
  fi
  _rag_sql="$1"
  shift

  _rag_db_url="${RAG_DATABASE_URL:-${DATABASE_URL:-}}"
  if [ -n "$_rag_db_url" ] && [ "${RAG_PSQL_USE_COMPOSE:-0}" != "1" ]; then
    "${RAG_PSQL_BIN:-psql}" "$_rag_db_url" -v ON_ERROR_STOP=1 -Atc "$_rag_sql" "$@"
    return $?
  fi

  _rag_pg_user="${POSTGRES_USER:-rag_platform}"
  _rag_pg_db="${POSTGRES_DB:-rag_platform}"
  _rag_pg_svc="${RAG_POSTGRES_SERVICE:-postgres}"
  _rag_c_file="${RAG_COMPOSE_FILE:-deploy/docker-compose/docker-compose.yml}"

  set -- exec -T "$_rag_pg_svc" "${RAG_PSQL_BIN:-psql}" -U "$_rag_pg_user" -d "$_rag_pg_db" -v ON_ERROR_STOP=1 -Atc "$_rag_sql" "$@"
  if [ -n "${RAG_COMPOSE_OVERRIDE_FILE:-}" ]; then
    set -- -f "$RAG_COMPOSE_OVERRIDE_FILE" "$@"
  fi
  set -- -f "$_rag_c_file" "$@"
  if [ -n "${RAG_COMPOSE_ENV_FILE:-}" ]; then
    set -- --env-file "$RAG_COMPOSE_ENV_FILE" "$@"
  elif [ -f .env ]; then
    set -- --env-file .env "$@"
  fi
  if [ -n "${RAG_COMPOSE_PROJECT:-}" ]; then
    set -- -p "$RAG_COMPOSE_PROJECT" "$@"
  fi
  "${RAG_DOCKER_BIN:-docker}" compose "$@"
}

# Execute SQL and return a single trimmed scalar value (stripping CR and trailing spaces).
# Usage: psql_value <sql> [extra_psql_args...]
psql_value() {
  _rag_pv_out="$(psql_exec "$@")" || return $?
  printf '%s\n' "$_rag_pv_out" | tr -d '\r' | sed 's/[[:space:]]*$//'
}

# Poll a document until it reaches EVIDENCE_READY (fails fast on FAILED/CANCELLED).
# Usage: wait_doc_ready <document_id> [timeout_seconds] [poll_interval_seconds] [extra_curl_args...]
wait_doc_ready() {
  if [ "$#" -lt 1 ]; then
    fail "wait_doc_ready requires <document_id> [timeout_seconds] [poll_interval_seconds] [extra_curl_args...]"
  fi
  _rag_wd_doc_id="$1"
  _rag_wd_timeout="${2:-120}"
  _rag_wd_interval="${3:-1}"
  if [ "$#" -ge 3 ]; then
    shift 3
  elif [ "$#" -eq 2 ]; then
    shift 2
  else
    shift 1
  fi

  _rag_wd_prefix="${RAG_API_PREFIX:-/api/v1}"
  _rag_wd_tmp="$(mktemp)"
  _rag_wd_elapsed=0
  _rag_wd_status=""
  _rag_wd_sleep="${RAG_SLEEP_CMD:-sleep}"

  while :; do
    _rag_wd_code="$(http_request GET "${_rag_wd_prefix}/documents/${_rag_wd_doc_id}" "*" "$_rag_wd_tmp" "$@")"
    if [ "$_rag_wd_code" != "200" ]; then
      if [ -r "$_rag_wd_tmp" ]; then
        head -c 2000 "$_rag_wd_tmp" >&2 || true
        printf '\n' >&2
      fi
      rm -f "$_rag_wd_tmp"
      fail "unexpected HTTP status ${_rag_wd_code} (expected 200) polling document ${_rag_wd_doc_id}"
    fi
    _rag_wd_status="$(json_field "$_rag_wd_tmp" "document.status" "")"
    if [ -z "$_rag_wd_status" ]; then
      _rag_wd_status="$(json_field "$_rag_wd_tmp" "pipeline.status" "")"
    fi
    if [ -z "$_rag_wd_status" ]; then
      _rag_wd_status="$(json_field "$_rag_wd_tmp" "status" "")"
    fi

    if [ "$_rag_wd_status" = "EVIDENCE_READY" ]; then
      rm -f "$_rag_wd_tmp"
      return 0
    fi
    if [ "$_rag_wd_status" = "FAILED" ] || [ "$_rag_wd_status" = "CANCELLED" ]; then
      cat "$_rag_wd_tmp" >&2 || true
      printf '\n' >&2
      rm -f "$_rag_wd_tmp"
      fail "document ${_rag_wd_doc_id} entered terminal status ${_rag_wd_status}"
    fi
    if [ "$_rag_wd_elapsed" -ge "$_rag_wd_timeout" ]; then
      rm -f "$_rag_wd_tmp"
      fail "timed out after ${_rag_wd_timeout}s waiting for document ${_rag_wd_doc_id} (last status=${_rag_wd_status:-unknown})"
    fi

    "$_rag_wd_sleep" "$_rag_wd_interval"
    _rag_wd_elapsed=$((_rag_wd_elapsed + _rag_wd_interval))
  done
}

_rag_run_cleanup_handlers() {
  _rag_exit_rc=$?
  if [ "${_RAG_CLEANUP_RUNNING:-0}" = "1" ]; then
    return "$_rag_exit_rc"
  fi
  _RAG_CLEANUP_RUNNING=1
  _rag_pending="${_RAG_CLEANUP_HANDLERS:-}"
  _RAG_CLEANUP_HANDLERS=""

  while [ -n "$_rag_pending" ]; do
    _rag_handler="${_rag_pending%%${_RAG_NL}*}"
    case "$_rag_pending" in
      *"$_RAG_NL"*) _rag_pending="${_rag_pending#*${_RAG_NL}}" ;;
      *) _rag_pending="" ;;
    esac
    if [ -n "$_rag_handler" ]; then
      eval "$_rag_handler" || true
    fi
  done

  _RAG_CLEANUP_RUNNING=0
  return "$_rag_exit_rc"
}

_rag_signal_trap() {
  _rag_sig_rc="$1"
  trap - EXIT INT TERM
  _rag_run_cleanup_handlers || true
  exit "$_rag_sig_rc"
}

# Register a cleanup command/function to run on EXIT/INT/TERM in LIFO order.
# Multiple calls stack safely without clobbering previously registered traps.
# Usage: cleanup_trap "<command or function name>"
cleanup_trap() {
  if [ "$#" -lt 1 ] || [ -z "$1" ]; then
    fail "cleanup_trap requires a non-empty handler command"
  fi
  if [ -n "$_RAG_CLEANUP_HANDLERS" ]; then
    _RAG_CLEANUP_HANDLERS="${1}${_RAG_NL}${_RAG_CLEANUP_HANDLERS}"
  else
    _RAG_CLEANUP_HANDLERS="$1"
  fi
  trap '_rag_run_cleanup_handlers' EXIT
  trap '_rag_signal_trap 130' INT
  trap '_rag_signal_trap 143' TERM
}

cleanup_reset() {
  _RAG_CLEANUP_HANDLERS=""
  trap - EXIT INT TERM
}
