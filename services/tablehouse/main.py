import hashlib
import hmac
import json
import logging
import math
import os
import re
import threading
import time
from contextlib import asynccontextmanager
from datetime import date, datetime, time as clock_time, timezone
from decimal import Decimal

import duckdb
import pyarrow as pa
import pyarrow.dataset as ds
import pyarrow.parquet as pq
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse
from pyarrow.fs import FileSelector, LocalFileSystem, S3FileSystem
from starlette.concurrency import run_in_threadpool

_LOGGER = logging.getLogger("tablehouse")


def _env_int(name, default):
    try:
        return int(os.getenv(name, str(default)))
    except ValueError:
        return default


BUCKET = os.getenv("S3_BUCKET", "rag-platform-local")
ROOT_PREFIX = os.getenv("TABLEHOUSE_S3_PREFIX", "tablehouse").strip().strip("/") or "tablehouse"
APP_ENV = os.getenv("APP_ENV", "development").strip().lower() or "development"
ROW_GROUP_ROWS = max(1000, _env_int("TABLEHOUSE_ROW_GROUP_ROWS", 100000))
QUERY_TIMEOUT_SECONDS = max(1, _env_int("TABLEHOUSE_QUERY_TIMEOUT_SECONDS", 10))
MEMORY_MB = max(128, _env_int("TABLEHOUSE_MEMORY_MB", 512))
MAX_TEMP_MB = max(16, _env_int("TABLEHOUSE_MAX_TEMP_MB", 128))
MAX_CONCURRENCY = max(1, _env_int("TABLEHOUSE_MAX_CONCURRENCY", 2))
MAX_MATERIALIZE_CONCURRENCY = max(1, _env_int("TABLEHOUSE_MAX_MATERIALIZE_CONCURRENCY", MAX_CONCURRENCY))
MAX_MATERIALIZE_BODY_BYTES = max(1024 * 1024, _env_int("TABLEHOUSE_MAX_MATERIALIZE_BODY_BYTES", 32 * 1024 * 1024))
MAX_CONTROL_BODY_BYTES = max(4096, _env_int("TABLEHOUSE_MAX_CONTROL_BODY_BYTES", 1024 * 1024))
AUTH_TOKEN = os.getenv("TABLEHOUSE_AUTH_TOKEN", "").strip()
MAX_SHEET_ROWS = max(1, _env_int("TABLEHOUSE_MAX_SHEET_ROWS", 5000000))
SQL_MAX_ROWS = max(1, _env_int("TABLEHOUSE_SQL_MAX_ROWS", 500))
SQL_MAX_LENGTH = max(200, _env_int("TABLEHOUSE_SQL_MAX_LENGTH", 8000))
SQL_TIMEOUT_SECONDS = max(1, _env_int("TABLEHOUSE_SQL_TIMEOUT_SECONDS", QUERY_TIMEOUT_SECONDS))
SQL_PARSER_TIMEOUT_SECONDS = max(1, min(SQL_TIMEOUT_SECONDS, _env_int("TABLEHOUSE_SQL_PARSER_TIMEOUT_SECONDS", 2)))
SQL_MAX_JOINS = max(0, _env_int("TABLEHOUSE_SQL_MAX_JOINS", 2))
SQL_MAX_TABLE_REFS = max(1, _env_int("TABLEHOUSE_SQL_MAX_TABLE_REFS", 2))
SQL_MAX_CTES = max(1, _env_int("TABLEHOUSE_SQL_MAX_CTES", 6))
SQL_MAX_SET_OPS = max(0, _env_int("TABLEHOUSE_SQL_MAX_SET_OPS", 4))
SQL_MAX_GROUPING_SETS = max(1, _env_int("TABLEHOUSE_SQL_MAX_GROUPING_SETS", 8))
SQL_MAX_SUBQUERIES = max(0, _env_int("TABLEHOUSE_SQL_MAX_SUBQUERIES", 1))
SQL_MAX_STRING_AMP_OPS = max(1, _env_int("TABLEHOUSE_SQL_MAX_STRING_AMP_OPS", 64))
SQL_MAX_CONCAT_ARGS = max(2, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_ARGS", 128))
SQL_MAX_CONCAT_REPEATS = max(1, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_REPEATS", 2))
SQL_MAX_REPLACE_PATTERN_LEN = 128
SQL_MAX_REPLACE_REPLACEMENT_LEN = 16
SQL_MAX_CELL_CHARS = max(64, _env_int("TABLEHOUSE_SQL_MAX_CELL_CHARS", 8192))
SQL_MAX_RESPONSE_BYTES = max(1024, _env_int("TABLEHOUSE_SQL_MAX_RESPONSE_BYTES", 4 * 1024 * 1024))
SQL_FETCH_BATCH_SIZE = 64
SQL_MAX_PARAMS = 32
SCHEMA_VERSION = 1

ROW_NUMBER_FIELD = "__row_number"
IDENTIFIER = re.compile(r"^[A-Za-z0-9_-]{1,128}$")
LEADING_COMMENTS = re.compile(r"^(?:\s+|--[^\n]*(?:\n|$)|/\*.*?\*/)*", re.S)
SELECT_STATEMENT = re.compile(r"^(?i:select|with)\b")
# Strict allowlist of safe DuckDB scalar, aggregate, date, string, math, and
# operator functions permitted in user/LLM-generated SQL queries. Any function
# not in this set (including list, list_string_agg, json_group_array, array_agg,
# string_agg, group_concat, repeat, lpad, rpad, printf, format, read_*, glob,
# duckdb_*, pragma_*, etc.) is rejected fail-closed.
SQL_ALLOWED_FUNCS = frozenset({
    # Arithmetic, concatenation, and LIKE/ILIKE operator functions
    "+",
    "-",
    "*",
    "/",
    "//",
    "%",
    "||",
    "~~",
    "!~~",
    "~~*",
    "!~~*",
    "like_escape",
    "not_like_escape",
    "ilike_escape",
    "not_ilike_escape",
    # Safe scalar aggregates (no unbounded list/string concatenation aggregates)
    "count",
    "count_star",
    "sum",
    "avg",
    "mean",
    "min",
    "max",
    "median",
    "mode",
    "stddev",
    "stddev_samp",
    "stddev_pop",
    "variance",
    "var_samp",
    "var_pop",
    "quantile",
    "quantile_cont",
    "quantile_disc",
    "percentile_cont",
    "percentile_disc",
    "any_value",
    "first",
    "last",
    "arg_min",
    "arg_max",
    "min_by",
    "max_by",
    "bool_and",
    "bool_or",
    "product",
    "approx_count_distinct",
    # Math functions
    "abs",
    "round",
    "floor",
    "ceil",
    "ceiling",
    "trunc",
    "mod",
    "power",
    "pow",
    "sqrt",
    "cbrt",
    "exp",
    "ln",
    "log",
    "log10",
    "log2",
    "sign",
    "pi",
    "sin",
    "cos",
    "tan",
    "asin",
    "acos",
    "atan",
    "atan2",
    "greatest",
    "least",
    "isnan",
    "isinf",
    "isfinite",
    # Safe non-amplifying string functions
    "lower",
    "lcase",
    "upper",
    "ucase",
    "trim",
    "btrim",
    "ltrim",
    "rtrim",
    "length",
    "char_length",
    "character_length",
    "octet_length",
    "substr",
    "substring",
    "left",
    "right",
    "replace",
    "regexp_replace",
    "concat",
    "concat_ws",
    "split_part",
    "instr",
    "position",
    "strpos",
    "starts_with",
    "prefix",
    "ends_with",
    "suffix",
    "contains",
    "reverse",
    "ascii",
    "initcap",
    "nullif",
    "ifnull",
    "coalesce",
    # Date/time functions
    "date_part",
    "datepart",
    "date_trunc",
    "datetrunc",
    "date_diff",
    "datediff",
    "date_add",
    "date_sub",
    "extract",
    "year",
    "month",
    "day",
    "dayofweek",
    "dow",
    "isodow",
    "dayofyear",
    "doy",
    "week",
    "weekofyear",
    "quarter",
    "hour",
    "minute",
    "second",
    "millisecond",
    "microsecond",
    "epoch",
    "strftime",
    "strptime",
    "make_date",
    "make_timestamp",
    "last_day",
    "age",
    "to_days",
    "to_months",
    "to_years",
    "to_hours",
    "to_minutes",
    "to_seconds",
    "current_date",
    "today",
    # Window / conditional helpers
    "row_number",
    "rank",
    "dense_rank",
    "ntile",
    "lag",
    "lead",
    "first_value",
    "last_value",
    "nth_value",
    "percent_rank",
    "cume_dist",
    "if",
})

_PARSER_LOCK = threading.Lock()
_PARSER_CONN = None


def _s3_default_metadata(env=None):
    source = os.environ if env is None else env
    mode = (source.get("S3_SSE_MODE") or "none").strip().lower()
    if mode == "s3":
        return {"x-amz-server-side-encryption": "AES256"}
    if mode == "kms":
        meta = {"x-amz-server-side-encryption": "aws:kms"}
        key_id = (source.get("S3_SSE_KMS_KEY_ID") or "").strip()
        if key_id:
            meta["x-amz-server-side-encryption-aws-kms-key-id"] = key_id
        return meta
    if mode == "sm4":
        # Application-level chunked SM4-GCM envelopes apply to Go-managed S3
        # objects; PyArrow/DuckDB Parquet range scans rely on bucket-level SM4
        # SSE-KMS (when S3_SSE_KMS_KEY_ID is provided) or fall back explicitly
        # to AES256 SSE-S3 so Parquet parts are never silently written unencrypted.
        key_id = (source.get("S3_SSE_KMS_KEY_ID") or "").strip()
        if key_id:
            return {
                "x-amz-server-side-encryption": "aws:kms",
                "x-amz-server-side-encryption-aws-kms-key-id": key_id,
            }
        _LOGGER.warning(
            "S3_SSE_MODE=sm4 set without S3_SSE_KMS_KEY_ID; falling back to AES256 SSE-S3 for Parquet objects"
        )
        return {"x-amz-server-side-encryption": "AES256"}
    return None


_DEV_OR_TEST_ENVS = frozenset({"development", "dev", "test", "local"})


def _is_dev_or_test(env_value):
    return (env_value or "").strip().lower() in _DEV_OR_TEST_ENVS


def _build_s3_kwargs(env=None):
    source = os.environ if env is None else env
    app_env = (source.get("APP_ENV") or "development").strip().lower()
    is_non_dev = not _is_dev_or_test(app_env)
    workload_identity = (
        (source.get("S3_USE_WORKLOAD_IDENTITY") or "").strip().lower() in ("1", "true", "yes", "on")
        or bool((source.get("AWS_WEB_IDENTITY_TOKEN_FILE") or "").strip())
        or bool((source.get("AWS_ROLE_ARN") or "").strip())
    )
    access_key = (source.get("S3_ACCESS_KEY") or source.get("MINIO_ROOT_USER") or "").strip()
    secret_key = (source.get("S3_SECRET_KEY") or source.get("MINIO_ROOT_PASSWORD") or "").strip()
    if not access_key and not secret_key and not is_non_dev and not workload_identity:
        access_key = "rag-local"
        secret_key = "change-me-local-only"

    endpoint = (source.get("S3_ENDPOINT") or "minio:9000").strip() or "minio:9000"
    if "://" not in endpoint:
        use_tls = (source.get("S3_USE_TLS") or "false").strip().lower() in ("1", "true", "yes", "on")
        endpoint = f"{'https' if use_tls else 'http'}://{endpoint}"

    kwargs = {
        "endpoint_override": endpoint,
        "region": (source.get("S3_REGION") or "us-east-1").strip() or "us-east-1",
    }
    if access_key or secret_key:
        kwargs["access_key"] = access_key
        kwargs["secret_key"] = secret_key
    sse_metadata = _s3_default_metadata(env=source)
    if sse_metadata:
        kwargs["default_metadata"] = sse_metadata
    return kwargs


_S3_KWARGS = _build_s3_kwargs()

FILESYSTEM = S3FileSystem(**_S3_KWARGS)

QUERY_SLOTS = threading.BoundedSemaphore(MAX_CONCURRENCY)
MATERIALIZE_SLOTS = threading.BoundedSemaphore(MAX_MATERIALIZE_CONCURRENCY)

@asynccontextmanager
async def _lifespan(_app: FastAPI):
    _validate_startup_config()
    yield


app = FastAPI(title="tablehouse", docs_url=None, redoc_url=None, openapi_url=None, lifespan=_lifespan)


_REPO_DEFAULT_AUTH_TOKENS = frozenset({
    "change-me-tablehouse-local-only",
    "ha-tablehouse-secret-change-me",
})


def _is_production():
    return not _is_dev_or_test(APP_ENV)


def _validate_startup_config():
    if _is_production():
        if not AUTH_TOKEN:
            raise SystemExit(f"TABLEHOUSE_AUTH_TOKEN is required when APP_ENV={APP_ENV!r}")
        if AUTH_TOKEN.strip().lower() in _REPO_DEFAULT_AUTH_TOKENS:
            raise SystemExit(f"TABLEHOUSE_AUTH_TOKEN must not use a repository default placeholder when APP_ENV={APP_ENV!r}")


@app.middleware("http")
async def bearer_auth_middleware(request: Request, call_next):
    is_health_probe = request.method == "GET" and request.url.path in ("/healthz", "/readyz")
    token = AUTH_TOKEN
    if not is_health_probe:
        if _is_production():
            if not token:
                return JSONResponse(
                    status_code=503,
                    content={"error": "tablehouse auth token not configured in production"},
                )
            if token.strip().lower() in _REPO_DEFAULT_AUTH_TOKENS:
                return JSONResponse(
                    status_code=503,
                    content={"error": "tablehouse default auth token rejected in production"},
                )
        if token:
            auth_header = request.headers.get("authorization", "")
            scheme, _, supplied = auth_header.partition(" ")
            if (
                scheme.lower() != "bearer"
                or not supplied
                or not hmac.compare_digest(supplied.strip().encode("utf-8"), token.encode("utf-8"))
            ):
                return JSONResponse(
                    status_code=401,
                    content={"error": "unauthorized"},
                    headers={"WWW-Authenticate": "Bearer"},
                )
    return await call_next(request)


class _TimedConnection:
    """Serializes timeout interrupt against connection close so a firing timer
    cannot race or use-after-close a DuckDB connection."""

    def __init__(self, connection, timeout_seconds, *, close_on_exit=True):
        self.connection = connection
        self._close_on_exit = close_on_exit
        self._lock = threading.Lock()
        self._closed = False
        self.timed_out = False
        self._timer = threading.Timer(timeout_seconds, self._on_timeout)
        self._timer.daemon = True

    def _on_timeout(self):
        with self._lock:
            if not self._closed:
                self.timed_out = True
                try:
                    self.connection.interrupt()
                except Exception:  # noqa: BLE001
                    pass

    def __enter__(self):
        self._timer.start()
        return self.connection

    def __exit__(self, *exc):
        self._timer.cancel()
        with self._lock:
            self._closed = True
            if self._close_on_exit:
                self.connection.close()
        return False


class RequestError(Exception):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status
        self.message = message


def _identifier(value, name):
    value = (value or "").strip()
    if not IDENTIFIER.match(value):
        raise RequestError(400, f"invalid {name}")
    return value


def _sheet_segment(sheet):
    raw = (sheet or "default").strip() or "default"
    clean = re.sub(r"[^A-Za-z0-9._-]+", "_", raw)[:96] or "sheet"
    digest = hashlib.sha1(raw.encode("utf-8")).hexdigest()[:8]
    return f"{clean}-{digest}"


def _prefix(body):
    tenant = _identifier(body.get("tenant"), "tenant")
    knowledge_base = _identifier(body.get("knowledge_base"), "knowledge_base")
    document = _identifier(body.get("document"), "document")
    version = _identifier(body.get("version"), "version")
    return f"{ROOT_PREFIX}/tenant={tenant}/kb={knowledge_base}/doc={document}/ver={version}"


def _sheet_prefix(prefix, sheet):
    return f"{prefix}/sheet={_sheet_segment(sheet)}"


def _object_path(relative):
    return f"{BUCKET}/{relative}"


def _now():
    return datetime.now(timezone.utc).isoformat()


def _arrow_table(rows, width, row_numbers, header, column_types):
    columns = []
    for index in range(width):
        columns.append(pa.array([row[index] if index < len(row) else "" for row in rows], type=pa.string()))
    arrays = {f"c{index}": column for index, column in enumerate(columns)}
    arrays[ROW_NUMBER_FIELD] = pa.array(row_numbers, type=pa.int64())
    table = pa.table(arrays)
    metadata = {
        b"tablehouse.header": json.dumps(header, ensure_ascii=False).encode("utf-8"),
        b"tablehouse.column_types": json.dumps(column_types, ensure_ascii=False).encode("utf-8"),
    }
    return table.replace_schema_metadata(metadata)


def _list_parts(sheet_path):
    selector = _object_path(sheet_path)
    try:
        listing = FILESYSTEM.get_file_info(FileSelector(selector, recursive=False))
    except (FileNotFoundError, OSError):
        return []
    if not isinstance(listing, list):
        return []
    parts = []
    for item in sorted(listing, key=lambda entry: entry.base_name):
        if item.type.name != "File":
            continue
        name = item.base_name
        if not (name.startswith("part-") and name.endswith(".parquet")):
            continue
        meta = pq.read_metadata(item.path, filesystem=FILESYSTEM)
        parts.append({"name": name, "path": item.path, "rows": int(meta.num_rows), "bytes": int(item.size or 0)})
    return parts


def _read_part_header(parts):
    if not parts:
        return [], []
    schema = pq.read_schema(parts[0]["path"], filesystem=FILESYSTEM)
    meta = schema.metadata or {}
    header = json.loads(meta[b"tablehouse.header"].decode("utf-8")) if b"tablehouse.header" in meta else []
    column_types = json.loads(meta[b"tablehouse.column_types"].decode("utf-8")) if b"tablehouse.column_types" in meta else []
    return header, column_types


def _ensure_dir(sheet_path):
    if isinstance(FILESYSTEM, LocalFileSystem):
        FILESYSTEM.create_dir(_object_path(sheet_path), recursive=True)


def _write_batch_part(sheet_path, start, rows, header, column_types):
    normalized = [[str(cell) for cell in row] for row in rows]
    row_numbers = [start + offset for offset in range(len(normalized))]
    digest = hashlib.sha256(
        json.dumps({"row_start": start, "rows": normalized}, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    ).hexdigest()[:12]
    name = f"part-{max(0, start):010d}-{digest}.parquet"
    path = _object_path(f"{sheet_path}/{name}")
    _ensure_dir(sheet_path)
    table = _arrow_table(normalized, len(header), row_numbers, header, column_types)
    pq.write_table(table, path, filesystem=FILESYSTEM, compression="zstd", row_group_size=min(max(1, len(normalized)), ROW_GROUP_ROWS))
    info = FILESYSTEM.get_file_info(path)
    return {"name": name, "path": path, "rows": len(normalized), "bytes": int(info.size or 0)}


def _finish_sheet(sheet_path, header, column_types, body, parts=None):
    if parts is None:
        parts = _list_parts(sheet_path)
    total_rows = sum(part["rows"] for part in parts)
    total_bytes = sum(part["bytes"] for part in parts)
    manifest = {
        "schema_version": SCHEMA_VERSION,
        "sheet": body.get("sheet", ""),
        "header": list(header),
        "column_types": list(column_types),
        "rows": total_rows,
        "parts": [{"name": part["name"], "rows": part["rows"], "bytes": part["bytes"]} for part in parts],
        "bytes": total_bytes,
        "content_hash": body.get("content_hash", ""),
        "truncated": bool(body.get("truncated")),
        "created_at": _now(),
    }
    payload = json.dumps(manifest, ensure_ascii=False).encode("utf-8")
    _ensure_dir(sheet_path)
    path = _object_path(f"{sheet_path}/_manifest.json")
    with FILESYSTEM.open_output_stream(path) as stream:
        stream.write(payload)
    return total_rows, total_bytes, len(payload)


def _read_manifest(prefix, sheet):
    path = _object_path(f"{_sheet_prefix(prefix, sheet)}/_manifest.json")
    try:
        with FILESYSTEM.open_input_stream(path) as stream:
            return json.loads(stream.read().decode("utf-8"))
    except (FileNotFoundError, OSError):
        return None


def _escape_like(value):
    return value.replace("!", "!!").replace("%", "!%").replace("_", "!_")


ISO_DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
ISO_TIMESTAMP_RE = re.compile(r"^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d{1,6})?$")


def _is_iso_date(value):
    if not ISO_DATE_RE.match(value):
        return False
    try:
        date.fromisoformat(value)
        return True
    except ValueError:
        return False


def _is_iso_timestamp(value):
    if not ISO_TIMESTAMP_RE.match(value):
        return False
    try:
        datetime.fromisoformat(value)
        return True
    except ValueError:
        return False


def _numeric_sql_expr(col_ref):
    cleaned = f"REGEXP_REPLACE(CAST({col_ref} AS VARCHAR), '[$,，¥￥€£%元 \\t\\r\\n]+', '', 'g')"
    signed = f"REGEXP_REPLACE({cleaned}, '^\\(([0-9]+(?:\\.[0-9]+)?)\\)$', '-\\1')"
    return f"TRY_CAST({signed} AS DOUBLE)"


def _sql_filter(col_ref, op, value, column_type):
    op = (op or "").strip().lower()
    value = (value or "").strip()
    if op == "eq":
        return f"COALESCE({col_ref}, '') = ?", value
    if op == "ne":
        return f"COALESCE({col_ref}, '') <> ?", value
    if op == "contains":
        return f"LOWER(COALESCE({col_ref}, '')) LIKE ? ESCAPE '!'", f"%{_escape_like(value.lower())}%"
    operators = {"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}
    if op not in operators:
        raise RequestError(400, f"unsupported filter op: {op}")
    sql_op = operators[op]
    if column_type in ("int", "float") and _is_number(value):
        return f"{_numeric_sql_expr(col_ref)} {sql_op} ?", float(value)
    if _is_iso_date(value):
        return f"TRY_CAST(CAST({col_ref} AS VARCHAR) AS DATE) {sql_op} CAST(? AS DATE)", value
    if _is_iso_timestamp(value):
        return f"TRY_CAST(CAST({col_ref} AS VARCHAR) AS TIMESTAMP) {sql_op} CAST(? AS TIMESTAMP)", value
    return f"LOWER(COALESCE({col_ref}, '')) {sql_op} ?", value.lower()


def _is_number(value):
    try:
        float(value)
        return True
    except (TypeError, ValueError):
        return False


def _quote(identifier):
    return '"' + identifier.replace('"', '""') + '"'


def _manifest_part_paths(sheet_path, manifest):
    raw_parts = manifest.get("parts")
    if not isinstance(raw_parts, list) or not raw_parts:
        return None
    paths = []
    for item in raw_parts:
        name = item.get("name", "") if isinstance(item, dict) else (item if isinstance(item, str) else "")
        name = name.strip()
        if (
            not name
            or "/" in name
            or "\\" in name
            or ".." in name
            or name.startswith(".")
            or not name.endswith(".parquet")
            or any(ord(ch) < 32 or ord(ch) == 127 for ch in name)
        ):
            raise RequestError(400, "invalid manifest part")
        paths.append(_object_path(f"{sheet_path}/{name}"))
    return paths


def _sheet_dataset(prefix, sheet, manifest):
    sheet_path = _sheet_prefix(prefix, sheet)
    part_paths = _manifest_part_paths(sheet_path, manifest)
    if part_paths is not None:
        return ds.dataset(part_paths, filesystem=FILESYSTEM, format="parquet")
    return ds.dataset(
        _object_path(sheet_path),
        filesystem=FILESYSTEM,
        format="parquet",
        exclude_invalid_files=True,
    )


def _query(body):
    prefix = _prefix(body)
    sheet = body.get("sheet") or "default"
    manifest = _read_manifest(prefix, sheet)
    if manifest is None:
        raise RequestError(404, "table parquet not materialized")
    header = manifest["header"]
    column_types = manifest["column_types"]
    index_by_name = {name: index for index, name in enumerate(header)}
    if "parts" in manifest and not manifest["parts"]:
        return {"header": header, "totalRows": manifest.get("rows", 0), "matchedRows": 0, "rows": []}
    dataset = _sheet_dataset(prefix, sheet, manifest)
    filters = body.get("filters") or []
    where_clauses = []
    where_params = []
    for item in filters:
        column = item.get("column", "")
        if column not in index_by_name:
            raise RequestError(400, f"unknown filter column: {column}")
        index = index_by_name[column]
        clause, param = _sql_filter(_quote(f"c{index}"), item.get("op"), str(item.get("value", "")), column_types[index])
        where_clauses.append(clause)
        where_params.append(param)
    where_sql = (" WHERE " + " AND ".join(where_clauses)) if where_clauses else ""

    limit = body.get("limit") or 50
    try:
        limit = int(limit)
    except (TypeError, ValueError):
        limit = 50
    limit = max(1, min(limit, 500))

    order_by = (body.get("order_by") or "").strip()
    order_sql = ""
    if order_by:
        if order_by not in index_by_name:
            raise RequestError(400, f"unknown order column: {order_by}")
        order_index = index_by_name[order_by]
        direction = "DESC" if body.get("desc") else "ASC"
        if column_types[order_index] in ("int", "float"):
            order_sql = f" ORDER BY {_numeric_sql_expr(_quote(f'c{order_index}'))} {direction} NULLS LAST"
        else:
            order_sql = f" ORDER BY lower({_quote(f'c{order_index}')}) {direction} NULLS LAST"

    columns = [_quote(f"c{index}") for index in range(len(header))] + [_quote(ROW_NUMBER_FIELD)]
    select_cols = ", ".join(columns)

    connection = duckdb.connect()
    try:
        connection.register("__sheet", dataset)
        connection.execute(f"SET memory_limit='{MEMORY_MB}MB'")
        connection.execute("SET threads=2")
        connection.execute("SET temp_directory='/tmp'")
        connection.execute(f"SET max_temp_directory_size='{MAX_TEMP_MB}MB'")
        connection.execute("SET autoinstall_known_extensions=false")
        connection.execute("SET autoload_known_extensions=false")
        connection.execute("SET disabled_filesystems='LocalFileSystem,HTTPFileSystem,S3FileSystem'")
        connection.execute("SET enable_external_access=false")
    except Exception:
        connection.close()
        raise
    try:
        with _TimedConnection(connection, QUERY_TIMEOUT_SECONDS) as conn:
            matched = int(conn.execute(f"SELECT count(*) FROM __sheet{where_sql}", where_params).fetchone()[0] or 0)
            if matched == 0:
                return {"header": header, "totalRows": manifest.get("rows", 0), "matchedRows": 0, "rows": []}
            result_table = conn.execute(
                f"SELECT {select_cols} FROM __sheet{where_sql}{order_sql} LIMIT {limit}",
                where_params,
            ).arrow()
    except duckdb.InterruptException as error:
        raise RequestError(504, "query timeout") from error
    return _rows_response(header, manifest, matched, result_table)


def _rows_response(header, manifest, matched, table):
    rows = []
    width = len(header)
    row_numbers = table.column(ROW_NUMBER_FIELD).to_pylist()
    columns = [table.column(f"c{index}").to_pylist() for index in range(width)]
    for position, row_number in enumerate(row_numbers):
        cells = {}
        for index, name in enumerate(header):
            value = columns[index][position]
            cells[name] = "" if value is None else value
        rows.append({"rowNumber": int(row_number or 0), "cells": cells})
    return {"header": header, "totalRows": manifest.get("rows", 0), "matchedRows": matched, "rows": rows}


def _sql_columns(header):
    # The same rule runs in Go to expose sqlColumns on the catalog API, so the
    # SQL-facing names stay stable even when a sheet repeats a header cell.
    names = []
    seen = set()
    for index, raw in enumerate(header):
        name = str(raw).strip() or f"column_{index + 1}"
        candidate = name
        suffix = 2
        while candidate.lower() in seen or candidate.lower() == ROW_NUMBER_FIELD:
            candidate = f"{name}_{suffix}"
            suffix += 1
        seen.add(candidate.lower())
        names.append(candidate)
    return names


def _json_value(value, max_cell_chars=None):
    if value is None or isinstance(value, (bool, int)):
        return value
    if isinstance(value, str):
        return value[:max_cell_chars] if max_cell_chars and len(value) > max_cell_chars else value
    if isinstance(value, float):
        return None if math.isnan(value) or math.isinf(value) else value
    if isinstance(value, Decimal):
        if value.is_finite():
            return float(value)
        text = str(value)
        return text[:max_cell_chars] if max_cell_chars and len(text) > max_cell_chars else text
    if isinstance(value, (datetime, date, clock_time)):
        return value.isoformat()
    if isinstance(value, (bytes, bytearray)):
        if max_cell_chars:
            max_bytes = (max_cell_chars + 1) // 2
            return bytes(value[:max_bytes]).hex()[:max_cell_chars]
        return bytes(value).hex()
    text = str(value)
    return text[:max_cell_chars] if max_cell_chars and len(text) > max_cell_chars else text


def _json_cell(value, max_cell_chars):
    if isinstance(value, str):
        if len(value) > max_cell_chars:
            return value[:max_cell_chars], True
        return value, False
    if isinstance(value, (bytes, bytearray)):
        if len(value) * 2 > max_cell_chars:
            max_bytes = (max_cell_chars + 1) // 2
            return bytes(value[:max_bytes]).hex()[:max_cell_chars], True
        return bytes(value).hex(), False
    converted = _json_value(value)
    if isinstance(converted, str) and len(converted) > max_cell_chars:
        return converted[:max_cell_chars], True
    return converted, False


def _get_parser_connection():
    global _PARSER_CONN
    if _PARSER_CONN is None:
        conn = duckdb.connect()
        conn.execute("SET memory_limit='64MB'")
        conn.execute("SET threads=1")
        conn.execute("SET autoinstall_known_extensions=false")
        conn.execute("SET autoload_known_extensions=false")
        conn.execute("SET enable_external_access=false")
        _PARSER_CONN = conn
    return _PARSER_CONN


def _reset_parser_connection():
    global _PARSER_CONN
    if _PARSER_CONN is not None:
        try:
            _PARSER_CONN.close()
        except Exception:  # noqa: BLE001
            pass
        _PARSER_CONN = None


def _parse_sql_ast(sql):
    with _PARSER_LOCK:
        try:
            conn = _get_parser_connection()
            timed = _TimedConnection(conn, SQL_PARSER_TIMEOUT_SECONDS, close_on_exit=False)
            with timed as parser_conn:
                raw = parser_conn.execute("SELECT json_serialize_sql(CAST(? AS VARCHAR))", [sql]).fetchone()[0]
        except duckdb.InterruptException as error:
            _reset_parser_connection()
            raise RequestError(504, "sql parse timeout") from error
        except Exception as error:  # noqa: BLE001
            _reset_parser_connection()
            raise RequestError(400, f"invalid sql: {str(error)[:160]}") from error
    try:
        ast = json.loads(raw)
    except json.JSONDecodeError as error:
        raise RequestError(400, f"invalid sql ast: {str(error)[:120]}") from error
    if ast.get("error"):
        raise RequestError(400, f"invalid sql: {str(ast.get('error_message', ''))[:160]}")
    return ast


def _is_allowed_function(name):
    return name in SQL_ALLOWED_FUNCS


def _extract_column_ref(expr):
    """Extract normalized column_names tuple if expr is a column reference
    (optionally wrapped in a cast or single-argument case-folding function)."""
    if not isinstance(expr, dict):
        return None
    expr_type = expr.get("type")
    if expr_type == "COLUMN_REF":
        names = expr.get("column_names")
        if isinstance(names, list) and names:
            return tuple(str(part).strip().lower() for part in names)
        return None
    if expr_type == "OPERATOR_CAST":
        return _extract_column_ref(expr.get("child"))
    if expr_type == "FUNCTION" and expr.get("class") == "FUNCTION":
        fn_name = str(expr.get("function_name") or "").strip().lower()
        children = expr.get("children")
        if fn_name in ("lower", "lcase", "upper", "ucase", "trim", "btrim") and isinstance(children, list) and len(children) == 1:
            return _extract_column_ref(children[0])
    return None


def _is_constant_expr(expr):
    if not isinstance(expr, dict):
        return True
    expr_type = expr.get("type")
    if expr_type in ("VALUE_CONSTANT", "VALUE_NULL"):
        return True
    if expr_type == "OPERATOR_CAST":
        return _is_constant_expr(expr.get("child"))
    return False


def _collect_table_names(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_table_names(item, out)
        return
    if not isinstance(node, dict):
        return
    if node.get("type") == "BASE_TABLE":
        name = str(node.get("table_name") or "").strip().lower()
        if name:
            out.add(name)
    for key, value in node.items():
        if key != "cte_map":
            _collect_table_names(value, out)


_STRING_AMP_FUNCS = frozenset({"replace", "regexp_replace", "concat", "concat_ws", "||"})
_BACKREF_RE = re.compile(r"\\[0-9]")


def _extract_const_string(expr):
    if not isinstance(expr, dict):
        return None
    if expr.get("type") == "VALUE_CONSTANT":
        val_obj = expr.get("value")
        if isinstance(val_obj, dict) and not val_obj.get("is_null"):
            val = val_obj.get("value")
            if isinstance(val, str):
                return val
    if expr.get("type") == "OPERATOR_CAST":
        return _extract_const_string(expr.get("child"))
    return None


def _derived_source_key(node):
    return f"__derived:{id(node)}"


def _collect_table_aliases(node, out):
    """Map effective FROM scope identifier -> underlying table/CTE/derived key.

    In SQL, aliasing `FROM t AS b` shadows `t` within that scope; registering
    only the effective alias prevents correlated subquery checks from being
    fooled by outer references to `t`.
    """
    if isinstance(node, list):
        for item in node:
            _collect_table_aliases(item, out)
        return
    if not isinstance(node, dict):
        return
    ntype = node.get("type")
    if ntype == "BASE_TABLE":
        tname = str(node.get("table_name") or "").strip().lower()
        alias = str(node.get("alias") or "").strip().lower()
        if alias:
            out[alias] = tname
        elif tname:
            out[tname] = tname
        return
    if ntype == "JOIN":
        _collect_table_aliases(node.get("left"), out)
        _collect_table_aliases(node.get("right"), out)
        return
    if ntype == "SUBQUERY":
        alias = str(node.get("alias") or "").strip().lower()
        dkey = _derived_source_key(node)
        if alias:
            out[alias] = dkey
        else:
            out[dkey] = dkey
        return


def _collect_column_refs(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_column_refs(item, out)
        return
    if not isinstance(node, dict):
        return
    if node.get("type") == "COLUMN_REF":
        names = node.get("column_names")
        if isinstance(names, list) and names:
            out.append(tuple(str(p).strip().lower() for p in names))
        return
    for key, val in node.items():
        if key in ("cte_map", "subquery"):
            continue
        _collect_column_refs(val, out)


def _expr_references_col_set(expr, alias_map, cte_col_map):
    refs = []
    _collect_column_refs(expr, refs)
    for parts in refs:
        if len(parts) >= 2:
            src = alias_map.get(parts[0], parts[0])
            if parts[-1] in cte_col_map.get(src, ()):
                return True
        elif len(parts) == 1:
            col = parts[0]
            for src in set(alias_map.values()):
                if col in cte_col_map.get(src, ()):
                    return True
    return False


def _expr_has_real_column(expr, alias_map, const_cte_cols):
    if isinstance(expr, dict):
        etype = expr.get("type")
        if etype == "CASE":
            checks = expr.get("case_checks") or []
            else_expr = expr.get("else_expr")
            branches = [c.get("then_expr") for c in checks if isinstance(c, dict)]
            if else_expr is not None:
                branches.append(else_expr)
            if branches and all(not _expr_has_real_column(b, alias_map, const_cte_cols) for b in branches):
                return False
        if etype == "FUNCTION" and expr.get("class") == "FUNCTION":
            fn = str(expr.get("function_name") or "").strip().lower()
            children = expr.get("children") or []
            if fn in ("left", "right") and len(children) >= 2:
                val = _extract_const_number(children[1])
                if val is not None and val <= 0:
                    return False
            if fn in ("substr", "substring") and len(children) >= 3:
                val = _extract_const_number(children[2])
                if val is not None and val <= 0:
                    return False
    refs = []
    _collect_column_refs(expr, refs)
    if not refs:
        return False
    for parts in refs:
        if len(parts) >= 2:
            src = alias_map.get(parts[0], parts[0])
            if parts[-1] not in const_cte_cols.get(src, ()):
                return True
        elif len(parts) == 1:
            col = parts[0]
            # Real if at least one referenced source table doesn't mark this col constant.
            sources = set(alias_map.values()) or {"t"}
            if any(col not in const_cte_cols.get(src, ()) for src in sources):
                return True
    return False


def _extract_const_number(expr):
    if not isinstance(expr, dict):
        return None
    if expr.get("type") == "VALUE_CONSTANT":
        val = expr.get("value")
        if isinstance(val, dict) and not val.get("is_null"):
            inner = val.get("value")
            if isinstance(inner, (int, float)) and not isinstance(inner, bool):
                return inner
    return None


def _expr_uses_string_amp(expr):
    if isinstance(expr, list):
        return any(_expr_uses_string_amp(i) for i in expr)
    if not isinstance(expr, dict):
        return False
    if expr.get("type") == "FUNCTION" and expr.get("class") == "FUNCTION":
        if str(expr.get("function_name") or "").strip().lower() in _STRING_AMP_FUNCS:
            return True
    return any(_expr_uses_string_amp(v) for k, v in expr.items() if k != "cte_map")


def _analyze_query_projections(query_node, explicit_aliases, const_cte_cols, amp_cte_cols):
    """Identify constant-projected columns (which can forge N*N equi-joins),
    string-amplified columns (which can be chained across CTEs/derived tables),
    and the known projected column set (or None if STAR expands unknown cols)."""
    const_cols = set()
    amp_cols = set()
    known_cols = set()
    has_unknown_star = False
    explicit_aliases = [str(a).strip().lower() for a in (explicit_aliases or []) if str(a).strip()]

    def _inspect_select(sel_node):
        nonlocal has_unknown_star
        if not isinstance(sel_node, dict):
            return
        stype = sel_node.get("type")
        if stype == "SET_OPERATION_NODE":
            _inspect_select(sel_node.get("left"))
            _inspect_select(sel_node.get("right"))
            return
        if stype != "SELECT_NODE":
            return
        alias_map = {}
        _collect_table_aliases(sel_node.get("from_table"), alias_map)
        select_list = sel_node.get("select_list") or []
        saw_star = False
        for idx, item in enumerate(select_list):
            if not isinstance(item, dict):
                continue
            if item.get("type") == "STAR":
                saw_star = True
                has_unknown_star = True
                rel = str(item.get("relation_name") or "").strip().lower()
                if rel:
                    sources = [alias_map.get(rel, rel)]
                else:
                    sources = list(set(alias_map.values()))
                for src in sources:
                    const_cols.update(const_cte_cols.get(src, ()))
                    amp_cols.update(amp_cte_cols.get(src, ()))
                continue
            col_name = str(item.get("alias") or "").strip().lower()
            if not col_name and not saw_star and idx < len(explicit_aliases):
                col_name = explicit_aliases[idx]
            if not col_name and item.get("type") == "COLUMN_REF":
                names = item.get("column_names") or []
                if names:
                    col_name = str(names[-1]).strip().lower()
            if not col_name:
                continue
            known_cols.add(col_name)
            if not _expr_has_real_column(item, alias_map, const_cte_cols):
                const_cols.add(col_name)
            if _expr_uses_string_amp(item) or _expr_references_col_set(item, alias_map, amp_cte_cols):
                amp_cols.add(col_name)

    _inspect_select(query_node)
    return const_cols, amp_cols, (None if has_unknown_star else known_cols)


def _analyze_cte_projections(cte_value, const_cte_cols, amp_cte_cols):
    if not isinstance(cte_value, dict):
        return set(), set(), None
    query_node = (cte_value.get("query") or {}).get("node")
    return _analyze_query_projections(query_node, cte_value.get("aliases"), const_cte_cols, amp_cte_cols)


def _col_is_const_projected(col_tuple, join_alias_map, const_cte_cols):
    if not col_tuple or not const_cte_cols:
        return False
    if len(col_tuple) >= 2:
        src = join_alias_map.get(col_tuple[0], col_tuple[0])
        return col_tuple[-1] in const_cte_cols.get(src, ())
    col = col_tuple[0]
    return any(col in const_cte_cols.get(src, ()) for src in set(join_alias_map.values()))


def _validate_join_predicate(condition, join_alias_map=None, const_cte_cols=None):
    """Enforce strict conjunctive column-equality join predicates to block
    tautological/cartesian joins (ON 1=1, ON TRUE, ON a.x=a.x, OR 1=1,
    or constant-key CTE/derived-table joins)."""
    if not isinstance(condition, dict):
        raise RequestError(400, "JOIN requires an explicit column-equality ON condition")
    join_alias_map = join_alias_map or {}
    const_cte_cols = const_cte_cols or {}

    branches = []

    def _flatten_and(expr):
        if not isinstance(expr, dict):
            raise RequestError(400, "invalid JOIN condition")
        expr_type = expr.get("type")
        if expr_type == "CONJUNCTION_AND":
            for child in expr.get("children") or []:
                _flatten_and(child)
            return
        if expr_type == "CONJUNCTION_OR":
            raise RequestError(400, "OR predicates are not allowed in JOIN ON conditions")
        branches.append(expr)

    _flatten_and(condition)
    if not branches:
        raise RequestError(400, "JOIN requires an explicit column-equality ON condition")

    has_equi_join = False
    for branch in branches:
        if _is_constant_expr(branch):
            raise RequestError(400, "tautological JOIN condition is not allowed")
        btype = branch.get("type")
        if btype in ("COMPARE_EQUAL", "COMPARE_NOT_DISTINCT_FROM"):
            left = branch.get("left")
            right = branch.get("right")
            if _is_constant_expr(left) and _is_constant_expr(right):
                raise RequestError(400, "tautological JOIN condition is not allowed")
            left_col = _extract_column_ref(left)
            right_col = _extract_column_ref(right)
            if left_col is not None and right_col is not None:
                if left_col == right_col:
                    raise RequestError(400, "self-equal JOIN condition is not allowed")
                if len(left_col) >= 2 and len(right_col) >= 2 and left_col[0] == right_col[0]:
                    raise RequestError(400, "JOIN condition must equate columns from both sides")
                if _col_is_const_projected(left_col, join_alias_map, const_cte_cols) or _col_is_const_projected(
                    right_col, join_alias_map, const_cte_cols
                ):
                    raise RequestError(400, "JOIN on constant-projected CTE column is not allowed")
                has_equi_join = True
    if not has_equi_join:
        raise RequestError(400, "JOIN requires a column-equality predicate (e.g. ON a.col = b.col)")


def _flatten_pipe_concat(expr):
    if (
        isinstance(expr, dict)
        and expr.get("type") == "FUNCTION"
        and expr.get("class") == "FUNCTION"
        and str(expr.get("function_name") or "").strip().lower() == "||"
    ):
        out = []
        for child in expr.get("children") or []:
            out.extend(_flatten_pipe_concat(child))
        return out
    return [expr]


def _strip_ast_locations(obj):
    if isinstance(obj, list):
        return [_strip_ast_locations(item) for item in obj]
    if isinstance(obj, dict):
        return {k: _strip_ast_locations(v) for k, v in obj.items() if k not in ("query_location", "alias")}
    return obj


def _expr_fingerprint(expr):
    if not isinstance(expr, dict):
        return None
    if expr.get("type") == "VALUE_CONSTANT":
        return None
    return json.dumps(_strip_ast_locations(expr), sort_keys=True, separators=(",", ":"))


def _validate_string_amp_function(fn_name, node, children, scope_alias_map, state, amp_depth, amp_cte_cols):
    state["str_amp_ops"] += 1
    if state["str_amp_ops"] > SQL_MAX_STRING_AMP_OPS:
        raise RequestError(400, f"at most {SQL_MAX_STRING_AMP_OPS} string composition/replacement calls are allowed")
    if amp_depth > 2:
        raise RequestError(400, "nested string amplification is too deep")
    for child in children:
        if _expr_references_col_set(child, scope_alias_map, amp_cte_cols):
            raise RequestError(400, "chained string amplification across CTEs is not allowed")
    if fn_name in ("concat", "concat_ws", "||"):
        args = _flatten_pipe_concat(node) if fn_name == "||" else children
        if len(args) > SQL_MAX_CONCAT_ARGS:
            raise RequestError(400, f"at most {SQL_MAX_CONCAT_ARGS} arguments are allowed in {fn_name}")
        # Allow legitimate wide concat_ws(' ', c1, c2, ..., cN) over distinct
        # columns (Go TableQA keyword search) while blocking exponential
        # self-concatenation bombs like concat(x, x, x, x, x, x).
        arg_list = args[1:] if fn_name == "concat_ws" else args
        seen_counts = {}
        for arg in arg_list:
            fp = _expr_fingerprint(arg)
            if fp is None:
                continue
            seen_counts[fp] = seen_counts.get(fp, 0) + 1
            if seen_counts[fp] > SQL_MAX_CONCAT_REPEATS:
                raise RequestError(400, f"repeated arguments in {fn_name} are not allowed")
    elif fn_name in ("replace", "regexp_replace"):
        if len(children) < 3:
            raise RequestError(400, f"{fn_name} requires pattern and replacement literals")
        pattern = _extract_const_string(children[1])
        replacement = _extract_const_string(children[2])
        if pattern is None or replacement is None:
            raise RequestError(400, f"{fn_name} requires constant string pattern and replacement")
        if len(pattern) > SQL_MAX_REPLACE_PATTERN_LEN:
            raise RequestError(400, f"{fn_name} pattern exceeds {SQL_MAX_REPLACE_PATTERN_LEN} characters")
        if len(replacement) > SQL_MAX_REPLACE_REPLACEMENT_LEN:
            raise RequestError(400, f"{fn_name} replacement exceeds {SQL_MAX_REPLACE_REPLACEMENT_LEN} characters")
        if pattern == "" and replacement != "":
            raise RequestError(400, f"expanding {fn_name}() with empty pattern is not allowed")
        if len(replacement) > max(len(pattern), 1):
            raise RequestError(400, f"expanding {fn_name}() is not allowed")
        if fn_name == "regexp_replace" and len(_BACKREF_RE.findall(replacement)) > 1:
            raise RequestError(400, "amplifying regexp_replace backreferences are not allowed")


def _validate_subquery_correlation(sub_node, outer_scope_aliases, known_cols_map):
    """Reject correlated subqueries (O(N^2) nested-loop DoS) per SELECT branch
    so uncorrelated UNION subqueries pass while aliased-shadowing and
    unqualified outer CTE references are blocked."""
    if not isinstance(sub_node, dict):
        return
    stype = sub_node.get("type")
    if stype == "SET_OPERATION_NODE":
        _validate_subquery_correlation(sub_node.get("left"), outer_scope_aliases, known_cols_map)
        _validate_subquery_correlation(sub_node.get("right"), outer_scope_aliases, known_cols_map)
        return
    if stype != "SELECT_NODE":
        return
    sub_aliases = {}
    _collect_table_aliases(sub_node.get("from_table"), sub_aliases)
    sub_refs = []
    _collect_column_refs(sub_node, sub_refs)
    outer_only = set(outer_scope_aliases.keys()) - set(sub_aliases.keys())
    sources = list(set(sub_aliases.values()))
    all_sources_have_known_schema = bool(sources) and all(known_cols_map.get(src) is not None for src in sources)
    union_known_cols = set()
    if all_sources_have_known_schema:
        for src in sources:
            union_known_cols.update(known_cols_map[src])
    for parts in sub_refs:
        if len(parts) >= 2:
            if parts[0] in outer_only or not sub_aliases or parts[0] not in sub_aliases:
                raise RequestError(400, "correlated subqueries are not allowed")
        elif len(parts) == 1:
            if outer_scope_aliases and not sub_aliases:
                raise RequestError(400, "correlated subqueries are not allowed")
            if outer_scope_aliases and all_sources_have_known_schema and parts[0] not in union_known_cols:
                raise RequestError(400, "correlated subqueries are not allowed")


def _collect_join_sources(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_join_sources(item, out)
        return
    if not isinstance(node, dict):
        return
    ntype = node.get("type")
    if ntype == "BASE_TABLE":
        tname = str(node.get("table_name") or "").strip().lower()
        if tname:
            out.add(tname)
        return
    if ntype == "SUBQUERY" and node.get("class") != "SUBQUERY":
        out.add(_derived_source_key(node))
        return
    if ntype == "JOIN":
        _collect_join_sources(node.get("left"), out)
        _collect_join_sources(node.get("right"), out)
        return


def _validate_ast_node(
    node,
    active_ctes,
    depth=0,
    state=None,
    scope_aliases=None,
    in_select_list=False,
    amp_depth=0,
    parent_fn_name="",
    const_cte_cols=None,
    amp_cte_cols=None,
    known_cols_map=None,
    joined_ctes=None,
):
    if state is None:
        state = {
            "joins": 0,
            "ctes": 0,
            "derived_tables": 0,
            "set_ops": 0,
            "subqueries": 0,
            "str_amp_ops": 0,
            "table_refs": {},
        }
    if scope_aliases is None:
        scope_aliases = {}
    if const_cte_cols is None:
        const_cte_cols = {}
    if amp_cte_cols is None:
        amp_cte_cols = {}
    if known_cols_map is None:
        known_cols_map = {}
    if joined_ctes is None:
        joined_ctes = set()
    if depth > 128:
        raise RequestError(400, "sql nesting is too deep")
    if isinstance(node, list):
        for item in node:
            _validate_ast_node(
                item,
                active_ctes,
                depth + 1,
                state,
                scope_aliases,
                in_select_list,
                amp_depth,
                parent_fn_name,
                const_cte_cols,
                amp_cte_cols,
                known_cols_map,
                joined_ctes,
            )
        return
    if not isinstance(node, dict):
        return

    next_ctes = active_ctes
    next_const_cols = const_cte_cols
    next_amp_cols = amp_cte_cols
    next_known_cols = known_cols_map
    next_joined = joined_ctes

    cte_map = node.get("cte_map")
    if isinstance(cte_map, dict) and isinstance(cte_map.get("map"), list):
        local_ctes = set(active_ctes)
        next_const_cols = dict(const_cte_cols)
        next_amp_cols = dict(amp_cte_cols)
        next_known_cols = dict(known_cols_map)
        next_joined = set(joined_ctes)
        for entry in cte_map["map"]:
            if not isinstance(entry, dict):
                continue
            state["ctes"] += 1
            if state["ctes"] > SQL_MAX_CTES:
                raise RequestError(400, f"at most {SQL_MAX_CTES} CTEs are allowed")
            cte_name = str(entry.get("key") or "").strip().lower()
            if cte_name == "__sheet":
                raise RequestError(400, "disallowed table reference: __sheet")
            joins_before = state["joins"]
            cte_value = entry.get("value")
            _validate_ast_node(
                cte_value,
                frozenset(local_ctes),
                depth + 1,
                state,
                {},
                False,
                0,
                "",
                next_const_cols,
                next_amp_cols,
                next_known_cols,
                next_joined,
            )
            if cte_name:
                referenced = set()
                _collect_table_names(cte_value, referenced)
                if state["joins"] > joins_before or (referenced & next_joined):
                    next_joined.add(cte_name)
                c_cols, a_cols, k_cols = _analyze_cte_projections(cte_value, next_const_cols, next_amp_cols)
                if c_cols:
                    next_const_cols[cte_name] = c_cols
                if a_cols:
                    next_amp_cols[cte_name] = a_cols
                next_known_cols[cte_name] = k_cols
                local_ctes.add(cte_name)
        next_ctes = frozenset(local_ctes)

    node_type = node.get("type")
    next_scope_aliases = scope_aliases
    next_amp_depth = amp_depth
    next_parent_fn = ""

    if node_type == "SELECT_NODE":
        group_sets = node.get("group_sets")
        if isinstance(group_sets, list) and len(group_sets) > SQL_MAX_GROUPING_SETS:
            raise RequestError(400, f"at most {SQL_MAX_GROUPING_SETS} grouping sets are allowed")
        # Analyze any derived tables in FROM before validating JOIN/SELECT so
        # constant-key joins, chained string amplification, and chained joins
        # through derived tables are caught identically to CTEs.
        next_const_cols = dict(next_const_cols)
        next_amp_cols = dict(next_amp_cols)
        next_known_cols = dict(next_known_cols)
        next_joined = set(next_joined)

        def _register_derived_tables(ref):
            if isinstance(ref, list):
                for item in ref:
                    _register_derived_tables(item)
                return
            if not isinstance(ref, dict):
                return
            rtype = ref.get("type")
            if rtype == "JOIN":
                _register_derived_tables(ref.get("left"))
                _register_derived_tables(ref.get("right"))
                return
            if rtype == "SUBQUERY" and ref.get("class") != "SUBQUERY":
                if ref.get("is_lateral") or ref.get("lateral"):
                    raise RequestError(400, "LATERAL subqueries are not allowed")
                state["derived_tables"] += 1
                if state["derived_tables"] > SQL_MAX_CTES:
                    raise RequestError(400, f"at most {SQL_MAX_CTES} derived tables are allowed")
                joins_before = state["joins"]
                sub_query = ref.get("subquery")
                _validate_ast_node(
                    sub_query,
                    next_ctes,
                    depth + 1,
                    state,
                    {},
                    False,
                    0,
                    "",
                    next_const_cols,
                    next_amp_cols,
                    next_known_cols,
                    next_joined,
                )
                dkey = _derived_source_key(ref)
                sub_node = (sub_query or {}).get("node") if isinstance(sub_query, dict) else None
                referenced = set()
                _collect_table_names(sub_query, referenced)
                if state["joins"] > joins_before or (referenced & next_joined):
                    next_joined.add(dkey)
                c_cols, a_cols, k_cols = _analyze_query_projections(
                    sub_node, ref.get("column_name_alias"), next_const_cols, next_amp_cols
                )
                if c_cols:
                    next_const_cols[dkey] = c_cols
                if a_cols:
                    next_amp_cols[dkey] = a_cols
                next_known_cols[dkey] = k_cols

        _register_derived_tables(node.get("from_table"))
        local_aliases = {}
        _collect_table_aliases(node.get("from_table"), local_aliases)
        next_scope_aliases = local_aliases
    elif node_type == "SUBQUERY" and node.get("class") != "SUBQUERY":
        # Already validated and registered by its enclosing SELECT_NODE's
        # _register_derived_tables; do not double-count table_refs/joins.
        return
    elif node_type == "SUBQUERY" and node.get("class") == "SUBQUERY":
        if in_select_list:
            raise RequestError(400, "scalar subqueries in SELECT list are not allowed")
        state["subqueries"] += 1
        if state["subqueries"] > SQL_MAX_SUBQUERIES:
            raise RequestError(400, f"at most {SQL_MAX_SUBQUERIES} subquery is allowed")
        sub_node = (node.get("subquery") or {}).get("node")
        _validate_subquery_correlation(sub_node, scope_aliases, next_known_cols)
    elif node_type == "RECURSIVE_CTE_NODE":
        raise RequestError(400, "recursive CTEs are not allowed")
    elif node_type == "CROSS_PRODUCT":
        raise RequestError(400, "CROSS JOIN is not allowed")
    elif node_type == "JOIN":
        ref_type = str(node.get("ref_type") or "").strip().upper()
        join_type = str(node.get("join_type") or "").strip().upper()
        if ref_type == "CROSS" or join_type == "CROSS":
            raise RequestError(400, "CROSS JOIN is not allowed")
        if ref_type in ("POSITIONAL", "NATURAL", "ASOF") or node.get("is_lateral") or node.get("lateral"):
            raise RequestError(400, f"{ref_type or 'LATERAL'} JOIN is not allowed")
        state["joins"] += 1
        if state["joins"] > SQL_MAX_JOINS:
            raise RequestError(400, f"at most {SQL_MAX_JOINS} JOINs are allowed")
        join_sources = set()
        _collect_join_sources(node.get("left"), join_sources)
        _collect_join_sources(node.get("right"), join_sources)
        if join_sources & next_joined:
            raise RequestError(400, "chained JOIN over a joined CTE is not allowed")
        join_alias_map = {}
        _collect_table_aliases(node.get("left"), join_alias_map)
        _collect_table_aliases(node.get("right"), join_alias_map)
        using_cols = node.get("using_columns")
        if isinstance(using_cols, list) and using_cols:
            if not all(isinstance(col, str) and col.strip() for col in using_cols):
                raise RequestError(400, "invalid USING join columns")
            for col in using_cols:
                cname = col.strip().lower()
                if any(cname in next_const_cols.get(src, ()) for src in set(join_alias_map.values())):
                    raise RequestError(400, "JOIN USING constant-projected CTE column is not allowed")
        else:
            _validate_join_predicate(node.get("condition"), join_alias_map, next_const_cols)
    elif node_type == "SET_OPERATION_NODE":
        state["set_ops"] += 1
        if state["set_ops"] > SQL_MAX_SET_OPS:
            raise RequestError(400, f"at most {SQL_MAX_SET_OPS} set operations are allowed")
    elif node_type == "BASE_TABLE":
        catalog = str(node.get("catalog_name") or "").strip().lower()
        schema = str(node.get("schema_name") or "").strip().lower()
        table = str(node.get("table_name") or "").strip().lower()
        if catalog or schema:
            raise RequestError(400, f"disallowed qualified table reference: {table or schema or catalog}")
        if table == "__sheet":
            raise RequestError(400, "disallowed table reference: __sheet")
        if table != "t" and table not in next_ctes:
            raise RequestError(400, f"disallowed table reference: {table}")
        ref_count = state["table_refs"].get(table, 0) + 1
        state["table_refs"][table] = ref_count
        if ref_count > SQL_MAX_TABLE_REFS:
            raise RequestError(400, f"table or CTE referenced too many times: {table}")
    elif node_type == "TABLE_FUNCTION":
        fn = node.get("function") if isinstance(node.get("function"), dict) else {}
        fn_name = str(fn.get("function_name") or "").strip().lower() or "table_function"
        raise RequestError(400, f"disallowed table function: {fn_name}")
    elif node_type == "FUNCTION" and node.get("class") == "FUNCTION":
        fn_catalog = str(node.get("catalog") or "").strip().lower()
        fn_schema = str(node.get("schema") or "").strip().lower()
        fn_name = str(node.get("function_name") or "").strip().lower()
        if fn_catalog or (fn_schema and fn_schema != "main"):
            raise RequestError(400, f"disallowed function schema: {fn_schema or fn_catalog}.{fn_name}")
        if not _is_allowed_function(fn_name):
            raise RequestError(400, f"disallowed function: {fn_name}")
        if fn_name in _STRING_AMP_FUNCS:
            # Flatten associative `a || b || c || d` chains so normal multi-part
            # formatting stays at depth 1 while nested concat/replace still increments.
            if fn_name == "||" and parent_fn_name == "||":
                next_amp_depth = amp_depth
            else:
                next_amp_depth = amp_depth + 1
                _validate_string_amp_function(
                    fn_name,
                    node,
                    node.get("children") or [],
                    next_scope_aliases,
                    state,
                    next_amp_depth,
                    next_amp_cols,
                )
            next_parent_fn = fn_name

    for key, value in node.items():
        if key == "cte_map":
            continue
        child_in_select = (node_type == "SELECT_NODE" and key == "select_list") or (
            in_select_list and node_type != "SELECT_NODE"
        )
        _validate_ast_node(
            value,
            next_ctes,
            depth + 1,
            state,
            next_scope_aliases,
            child_in_select,
            next_amp_depth,
            next_parent_fn,
            next_const_cols,
            next_amp_cols,
            next_known_cols,
            next_joined,
        )


def _validate_sql(raw):
    sql = (raw or "").strip()
    if not sql:
        raise RequestError(400, "sql is required")
    if len(sql) > SQL_MAX_LENGTH:
        raise RequestError(400, "sql is too long")
    try:
        statements = duckdb.extract_statements(sql)
    except Exception as error:  # noqa: BLE001 - parser errors are caller errors
        raise RequestError(400, f"invalid sql: {str(error)[:160]}") from error
    if len(statements) != 1:
        raise RequestError(400, "exactly one statement is allowed")
    statement = statements[0]
    if statement.type != duckdb.StatementType.SELECT:
        raise RequestError(400, "only SELECT statements are allowed")
    # DuckDB rewrites PRAGMA into a SELECT over a pragma_* table function, so
    # the leading keyword must be checked on the original text.
    if not SELECT_STATEMENT.match(LEADING_COMMENTS.sub("", sql)):
        raise RequestError(400, "only SELECT statements are allowed")
    cleaned = statement.query.strip().rstrip(";").strip()
    ast = _parse_sql_ast(cleaned)
    ast_statements = ast.get("statements") or []
    if len(ast_statements) != 1:
        raise RequestError(400, "exactly one statement is allowed")
    _validate_ast_node(ast_statements[0], frozenset())
    return cleaned


def _sql_params(body):
    params = body.get("params") or []
    if not isinstance(params, list):
        raise RequestError(400, "params must be a list")
    if len(params) > SQL_MAX_PARAMS:
        raise RequestError(400, f"at most {SQL_MAX_PARAMS} parameters are allowed")
    for value in params:
        if isinstance(value, (dict, list)):
            raise RequestError(400, "parameter values must be scalars")
    return params


def _sql_connection(manifest, dataset):
    columns = _sql_columns(manifest.get("header") or [])
    selects = [f"{_quote(f'c{index}')} AS {_quote(name)}" for index, name in enumerate(columns)]
    selects.append(_quote(ROW_NUMBER_FIELD))
    connection = duckdb.connect()
    try:
        connection.register("__sheet", dataset)
        connection.execute(f"CREATE VIEW t AS SELECT {', '.join(selects)} FROM __sheet")
        connection.execute(f"SET memory_limit='{MEMORY_MB}MB'")
        connection.execute("SET threads=2")
        connection.execute("SET temp_directory='/tmp'")
        connection.execute(f"SET max_temp_directory_size='{MAX_TEMP_MB}MB'")
        connection.execute("SET autoinstall_known_extensions=false")
        connection.execute("SET autoload_known_extensions=false")
        connection.execute("SET disabled_filesystems='LocalFileSystem,HTTPFileSystem,S3FileSystem'")
        connection.execute("SET enable_external_access=false")
    except Exception:
        connection.close()
        raise
    return connection


def _run_sql(body):
    prefix = _prefix(body)
    sheet = body.get("sheet") or "default"
    manifest = _read_manifest(prefix, sheet)
    if manifest is None or ("parts" in manifest and not manifest["parts"]):
        raise RequestError(404, "table parquet not materialized")
    sql = _validate_sql(body.get("sql"))
    params = _sql_params(body)
    preview = bool(body.get("preview"))
    try:
        limit = int(body.get("limit") or 100)
    except (TypeError, ValueError):
        limit = 100
    limit = max(1, min(limit, SQL_MAX_ROWS))
    dataset = _sheet_dataset(prefix, sheet, manifest)
    connection = _sql_connection(manifest, dataset)
    started = time.monotonic()
    wrapped_sql = f"(\n{sql}\n) AS __q"
    try:
        with _TimedConnection(connection, SQL_TIMEOUT_SECONDS) as conn:
            result = conn.execute(f"SELECT * FROM {wrapped_sql} LIMIT {limit + 1}", params)
            columns = [{"name": item[0], "type": str(item[1] or "").upper()} for item in result.description or []]
            rows = []
            row_truncated = False
            cell_truncated = False
            seen_rows = 0
            if preview:
                while seen_rows < limit + 1:
                    remaining_to_fetch = (limit + 1) - seen_rows
                    batch = result.fetchmany(min(SQL_FETCH_BATCH_SIZE, remaining_to_fetch))
                    if not batch:
                        break
                    seen_rows += len(batch)
                row_truncated = seen_rows > limit
            else:
                response_bytes = 0
                max_cell_chars = max(1, SQL_MAX_CELL_CHARS)
                max_response_bytes = max(1, SQL_MAX_RESPONSE_BYTES)
                while seen_rows < limit + 1:
                    remaining_to_fetch = (limit + 1) - seen_rows
                    batch = result.fetchmany(min(SQL_FETCH_BATCH_SIZE, remaining_to_fetch))
                    if not batch:
                        break
                    for raw_row in batch:
                        seen_rows += 1
                        if row_truncated:
                            continue
                        if len(rows) >= limit:
                            row_truncated = True
                            continue
                        converted = []
                        for value in raw_row:
                            cell, was_cut = _json_cell(value, max_cell_chars)
                            if was_cut:
                                cell_truncated = True
                            converted.append(cell)
                        row_size = len(json.dumps(converted, ensure_ascii=False, separators=(",", ":")).encode("utf-8")) + 1
                        if rows and response_bytes + row_size > max_response_bytes:
                            row_truncated = True
                            continue
                        if not rows and row_size > max_response_bytes:
                            raise RequestError(413, "sql result exceeds maximum response size")
                        rows.append(converted)
                        response_bytes += row_size
            total = seen_rows
            truncated = row_truncated or cell_truncated
        return {
            "columns": columns, "rows": rows, "preview": preview,
            "rowCount": total, "returnedRows": len(rows), "truncated": truncated,
            "elapsedMs": int((time.monotonic() - started) * 1000),
        }
    except duckdb.InterruptException as error:
        raise RequestError(504, "query timeout") from error
    except duckdb.Error as error:
        raise RequestError(400, f"invalid sql: {str(error)[:200]}") from error


@app.get("/healthz")
def healthz():
    return {"status": "ok"}


@app.get("/readyz")
def readyz():
    try:
        info = FILESYSTEM.get_file_info(BUCKET)
        if info.type.name == "NotFound":
            _LOGGER.warning("tablehouse readiness check failed: bucket not found")
            return JSONResponse(status_code=503, content={"status": "unavailable", "error": "storage_not_ready"})
        conn = duckdb.connect()
        try:
            probe = conn.execute("SELECT 1").fetchone()
            if not probe or probe[0] != 1:
                _LOGGER.warning("tablehouse readiness check failed: duckdb probe failed")
                return JSONResponse(status_code=503, content={"status": "unavailable", "error": "query_engine_not_ready"})
        finally:
            conn.close()
        return {"status": "ok", "duckdb": "ok"}
    except Exception as error:  # noqa: BLE001 - readiness reports generic status without leaking internals
        _LOGGER.warning("tablehouse readiness check failed: %s", error)
        return JSONResponse(status_code=503, content={"status": "unavailable", "error": "service_not_ready"})


def _cleanup_sheet_parts(sheet_path, parts=None):
    """Remove all uploaded Parquet part files for a sheet after row-limit overflow."""
    targets = list(parts) if parts is not None else _list_parts(sheet_path)
    for part in targets:
        path = part.get("path") if isinstance(part, dict) else part
        if not path:
            continue
        try:
            FILESYSTEM.delete_file(path)
        except (FileNotFoundError, OSError):
            pass


def _materialize_batch(body):
    prefix = _prefix(body)
    sheet = body.get("sheet") or "default"
    sheet_path = _sheet_prefix(prefix, sheet)
    header = [str(item) for item in body.get("header") or []]
    column_types = [str(item) for item in body.get("column_types") or []]
    rows = body.get("rows") or []
    done = bool(body.get("sheet_done"))
    if not header or (not rows and not done):
        raise RequestError(400, "header and rows are required")
    if len(column_types) != len(header):
        column_types = ["string"] * len(header)
    start = int(body.get("row_start") or 0)
    parsed_rows = int(body.get("parsed_rows") or 0)
    if parsed_rows > MAX_SHEET_ROWS or len(rows) > MAX_SHEET_ROWS:
        _cleanup_sheet_parts(sheet_path)
        raise RequestError(413, "sheet row limit exceeded")

    written = None
    if rows:
        written = _write_batch_part(sheet_path, start, rows, header, column_types)
    if not done:
        total_rows = parsed_rows if parsed_rows > 0 else len(rows)
        total_bytes = written["bytes"] if written else 0
        return {"status": "accepted", "rows": total_rows, "bytes": total_bytes, "path": sheet_path}

    parts = _list_parts(sheet_path)
    total_rows = sum(part["rows"] for part in parts)
    if total_rows > MAX_SHEET_ROWS:
        _cleanup_sheet_parts(sheet_path, parts=parts)
        raise RequestError(413, "sheet row limit exceeded")
    total_rows, total_bytes, manifest_size = _finish_sheet(sheet_path, header, column_types, body, parts=parts)
    return {"status": "done", "rows": total_rows, "bytes": total_bytes, "path": sheet_path, "manifestBytes": manifest_size}


def _finish_existing(body):
    prefix = _prefix(body)
    sheet = body.get("sheet") or "default"
    sheet_path = _sheet_prefix(prefix, sheet)
    parts = _list_parts(sheet_path)
    header = [str(item) for item in body.get("header") or []]
    column_types = [str(item) for item in body.get("column_types") or []]
    if not parts and not header:
        raise RequestError(404, "no open sheet")
    if not header:
        header, inferred_types = _read_part_header(parts)
        if not column_types:
            column_types = inferred_types
    if not header:
        raise RequestError(404, "no open sheet")
    if len(column_types) != len(header):
        column_types = ["string"] * len(header)
    total_rows = sum(part["rows"] for part in parts)
    if total_rows > MAX_SHEET_ROWS:
        _cleanup_sheet_parts(sheet_path, parts=parts)
        raise RequestError(413, "sheet row limit exceeded")
    total_rows, total_bytes, manifest_size = _finish_sheet(sheet_path, header, column_types, body, parts=parts)
    return {"status": "done", "rows": total_rows, "bytes": total_bytes, "path": sheet_path, "manifestBytes": manifest_size}


def _clear_version(body):
    prefix = _prefix(body)
    selector = _object_path(prefix) + "/"
    try:
        listing = FILESYSTEM.get_file_info(FileSelector(selector, recursive=True))
    except OSError:
        listing = []
    removed = 0
    if isinstance(listing, list):
        removed = sum(1 for item in listing if item.type.name == "File")
    # Deleting files one by one leaves the zero-byte directory markers that
    # pyarrow creates alongside each sheet; a recursive delete removes the whole
    # version prefix so repeated rebuilds do not accumulate objects.
    try:
        FILESYSTEM.delete_dir(selector)
    except (FileNotFoundError, OSError):
        pass
    return {"status": "cleared", "removed": removed}


def _translate(error):
    if isinstance(error, RequestError):
        return JSONResponse(status_code=error.status, content={"error": error.message})
    return JSONResponse(status_code=500, content={"error": str(error)[:200]})


async def _read_bounded_json(request: Request, max_bytes: int):
    content_length = request.headers.get("content-length")
    if content_length:
        try:
            if int(content_length) > max_bytes:
                raise RequestError(413, "request body too large")
        except ValueError:
            pass
    chunks = []
    total = 0
    async for chunk in request.stream():
        total += len(chunk)
        if total > max_bytes:
            raise RequestError(413, "request body too large")
        chunks.append(chunk)
    raw = b"".join(chunks)
    try:
        body = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        raise RequestError(400, f"invalid json: {str(error)[:120]}") from error
    if not isinstance(body, dict):
        raise RequestError(400, "json object body is required")
    return body


@app.post("/materialize/rows")
async def materialize_rows(request: Request):
    try:
        if not MATERIALIZE_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            body = await _read_bounded_json(request, MAX_MATERIALIZE_BODY_BYTES)
            return await run_in_threadpool(_materialize_batch, body)
        finally:
            MATERIALIZE_SLOTS.release()
    except Exception as error:  # noqa: BLE001 - internal failures must not leak details
        return _translate(error)


@app.post("/materialize/finish")
async def materialize_finish(request: Request):
    try:
        if not MATERIALIZE_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
            return await run_in_threadpool(_finish_existing, body)
        finally:
            MATERIALIZE_SLOTS.release()
    except Exception as error:  # noqa: BLE001
        return _translate(error)


@app.post("/materialize/version/clear")
async def materialize_clear(request: Request):
    try:
        if not MATERIALIZE_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
            return await run_in_threadpool(_clear_version, body)
        finally:
            MATERIALIZE_SLOTS.release()
    except Exception as error:  # noqa: BLE001
        return _translate(error)


@app.post("/query")
async def query(request: Request):
    try:
        if not QUERY_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
            return await run_in_threadpool(_query, body)
        finally:
            QUERY_SLOTS.release()
    except RequestError as error:
        return JSONResponse(status_code=error.status, content={"error": error.message})
    except Exception as error:  # noqa: BLE001
        return JSONResponse(status_code=500, content={"error": f"query failed: {str(error)[:200]}"})


@app.post("/sql")
async def sql_query(request: Request):
    try:
        if not QUERY_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
            return await run_in_threadpool(_run_sql, body)
        finally:
            QUERY_SLOTS.release()
    except RequestError as error:
        return JSONResponse(status_code=error.status, content={"error": error.message})
    except Exception as error:  # noqa: BLE001
        return JSONResponse(status_code=500, content={"error": f"query failed: {str(error)[:200]}"})


@app.get("/store/stats")
def store_stats(tenant: str, knowledge_base: str, document: str, version: str):
    try:
        prefix = _prefix({"tenant": tenant, "knowledge_base": knowledge_base, "document": document, "version": version})
    except RequestError as error:
        return JSONResponse(status_code=error.status, content={"error": error.message})
    try:
        listing = FILESYSTEM.get_file_info(FileSelector(_object_path(prefix), recursive=True))
    except (FileNotFoundError, OSError):
        listing = []
    files = [{"path": item.path, "bytes": item.size} for item in listing if item.type.name == "File"]
    return {"prefix": prefix, "files": len(files), "bytes": sum(item["bytes"] for item in files)}


if __name__ == "__main__":
    import uvicorn

    _validate_startup_config()
    port = _env_int("TABLEHOUSE_PORT", 8088)
    started = time.time()
    uvicorn.run(app, host="0.0.0.0", port=port, log_level=os.getenv("TABLEHOUSE_LOG_LEVEL", "info"))
    print(f"tablehouse stopped after {time.time() - started:.0f}s", flush=True)