import hashlib
import hmac
import json
import logging
import math
import os
import re
import sys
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

try:
    from . import sql_ast as _sql_ast
except ImportError:
    _TABLEHOUSE_DIR = os.path.dirname(os.path.abspath(__file__))
    if _TABLEHOUSE_DIR not in sys.path:
        sys.path.insert(0, _TABLEHOUSE_DIR)
    import sql_ast as _sql_ast

LEADING_COMMENTS = _sql_ast.LEADING_COMMENTS
SELECT_STATEMENT = _sql_ast.SELECT_STATEMENT
SQL_ALLOWED_FUNCS = _sql_ast.SQL_ALLOWED_FUNCS
SQL_ALLOWED_WINDOW_FUNCS = _sql_ast.SQL_ALLOWED_WINDOW_FUNCS
SQLSandboxLimits = _sql_ast.SQLSandboxLimits
SQLValidationError = _sql_ast.SQLValidationError
_BACKREF_RE = _sql_ast._BACKREF_RE
_INJECTIVE_JOIN_KEY_FUNCS = _sql_ast._INJECTIVE_JOIN_KEY_FUNCS
_NUMERIC_CAST_TYPES = _sql_ast._NUMERIC_CAST_TYPES
_REGEX_META_CHARS = _sql_ast._REGEX_META_CHARS
_STRING_AMP_FUNCS = _sql_ast._STRING_AMP_FUNCS
_UNALIASED_SENTINEL = _sql_ast._UNALIASED_SENTINEL
_ZERO_WIDTH_ASSERTION_RE = _sql_ast._ZERO_WIDTH_ASSERTION_RE
_col_is_const_projected = _sql_ast._col_is_const_projected
_collect_column_refs = _sql_ast._collect_column_refs
_collect_join_sources = _sql_ast._collect_join_sources
_collect_table_aliases = _sql_ast._collect_table_aliases
_collect_table_names = _sql_ast._collect_table_names
_derived_source_key = _sql_ast._derived_source_key
_expr_fingerprint = _sql_ast._expr_fingerprint
_expr_has_real_column = _sql_ast._expr_has_real_column
_expr_references_col_set = _sql_ast._expr_references_col_set
_expr_uses_string_amp = _sql_ast._expr_uses_string_amp
_extract_column_ref = _sql_ast._extract_column_ref
_extract_const_number = _sql_ast._extract_const_number
_extract_const_string = _sql_ast._extract_const_string
_flatten_pipe_concat = _sql_ast._flatten_pipe_concat
_has_zero_width_assertion = _sql_ast._has_zero_width_assertion
_is_constant_expr = _sql_ast._is_constant_expr
_is_literal_null = _sql_ast._is_literal_null
_src_col_is_tainted = _sql_ast._src_col_is_tainted
_strip_ast_locations = _sql_ast._strip_ast_locations
validate_select_leading_keyword = _sql_ast.validate_select_leading_keyword
validate_sql_text = _sql_ast.validate_sql_text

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
_SQL_LIMITS = _sql_ast.load_limits_from_env()
SQL_MAX_LENGTH = _SQL_LIMITS.max_length
SQL_TIMEOUT_SECONDS = max(1, _env_int("TABLEHOUSE_SQL_TIMEOUT_SECONDS", QUERY_TIMEOUT_SECONDS))
SQL_PARSER_TIMEOUT_SECONDS = max(1, min(SQL_TIMEOUT_SECONDS, _env_int("TABLEHOUSE_SQL_PARSER_TIMEOUT_SECONDS", 2)))
SQL_MAX_JOINS = _SQL_LIMITS.max_joins
SQL_MAX_TABLE_REFS = _SQL_LIMITS.max_table_refs
SQL_MAX_CTES = _SQL_LIMITS.max_ctes
SQL_MAX_SET_OPS = _SQL_LIMITS.max_set_ops
SQL_MAX_GROUPING_SETS = _SQL_LIMITS.max_grouping_sets
SQL_MAX_SUBQUERIES = _SQL_LIMITS.max_subqueries
SQL_MAX_WINDOW_EXPRS = _SQL_LIMITS.max_window_exprs
SQL_MAX_STRING_AMP_OPS = _SQL_LIMITS.max_string_amp_ops
SQL_MAX_CONCAT_ARGS = _SQL_LIMITS.max_concat_args
SQL_MAX_CONCAT_REPEATS = _SQL_LIMITS.max_concat_repeats
SQL_MAX_REPLACE_PATTERN_LEN = _SQL_LIMITS.max_replace_pattern_len
SQL_MAX_REPLACE_REPLACEMENT_LEN = _SQL_LIMITS.max_replace_replacement_len
SQL_MAX_CELL_CHARS = max(64, _env_int("TABLEHOUSE_SQL_MAX_CELL_CHARS", 8192))
SQL_MAX_RESPONSE_BYTES = max(1024, _env_int("TABLEHOUSE_SQL_MAX_RESPONSE_BYTES", 4 * 1024 * 1024))
SQL_FETCH_BATCH_SIZE = 64
SQL_MAX_PARAMS = 32
SCHEMA_VERSION = 1

ROW_NUMBER_FIELD = "__row_number"
IDENTIFIER = re.compile(r"^[A-Za-z0-9_-]{1,128}$")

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
        # SSE-KMS (S3_SSE_KMS_KEY_ID). In non-dev environments, fail closed
        # instead of silently downgrading Parquet files to AES256 SSE-S3.
        key_id = (source.get("S3_SSE_KMS_KEY_ID") or "").strip()
        if key_id:
            return {
                "x-amz-server-side-encryption": "aws:kms",
                "x-amz-server-side-encryption-aws-kms-key-id": key_id,
            }
        app_env = (source.get("APP_ENV") or "development").strip().lower()
        if not _is_dev_or_test(app_env):
            raise ValueError(
                f"S3_SSE_MODE=sm4 requires S3_SSE_KMS_KEY_ID when APP_ENV={app_env!r}; "
                "refusing to downgrade Parquet encryption to AES256 SSE-S3"
            )
        _LOGGER.warning(
            "S3_SSE_MODE=sm4 set without S3_SSE_KMS_KEY_ID in %s; falling back to AES256 SSE-S3 for Parquet objects",
            app_env,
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
    raw_wi = (source.get("S3_USE_WORKLOAD_IDENTITY") or "").strip().lower()
    explicit_wi = raw_wi in ("1", "true", "yes", "on")
    explicit_wi_off = raw_wi in ("0", "false", "no", "off")
    aws_wi_env = (
        bool((source.get("AWS_WEB_IDENTITY_TOKEN_FILE") or "").strip())
        or bool((source.get("AWS_CONTAINER_CREDENTIALS_FULL_URI") or "").strip())
        or bool((source.get("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") or "").strip())
    )
    use_wi_creds = explicit_wi or (aws_wi_env and not explicit_wi_off)
    workload_identity = (
        use_wi_creds
        or (bool((source.get("AWS_ROLE_ARN") or "").strip()) and not explicit_wi_off)
        or (
            bool((source.get("AWS_ACCESS_KEY_ID") or "").strip())
            and bool((source.get("AWS_SECRET_ACCESS_KEY") or "").strip())
        )
    )
    access_key = ""
    secret_key = ""
    if not use_wi_creds:
        access_key = (source.get("S3_ACCESS_KEY") or source.get("MINIO_ROOT_USER") or "").strip()
        secret_key = (source.get("S3_SECRET_KEY") or source.get("MINIO_ROOT_PASSWORD") or "").strip()
    if not access_key and not secret_key and not is_non_dev and not workload_identity:
        access_key = "rag-local"
        secret_key = "change-me-local-only"

    endpoint_in_env = "S3_ENDPOINT" in source
    raw_endpoint = (source.get("S3_ENDPOINT") or "").strip()
    if not endpoint_in_env and not is_non_dev and not workload_identity:
        raw_endpoint = "minio:9000"

    region = (
        (source.get("S3_REGION") or "").strip()
        or (source.get("AWS_REGION") or "").strip()
        or (source.get("AWS_DEFAULT_REGION") or "").strip()
        or "us-east-1"
    )
    kwargs = {
        "region": region,
    }
    if raw_endpoint:
        endpoint = raw_endpoint
        if "://" not in endpoint:
            use_tls = (source.get("S3_USE_TLS") or "false").strip().lower() in ("1", "true", "yes", "on")
            endpoint = f"{'https' if use_tls else 'http'}://{endpoint}"
        kwargs["endpoint_override"] = endpoint
        force_path_style = (source.get("S3_FORCE_PATH_STYLE") or "").strip().lower()
        if force_path_style in ("0", "false", "no", "off"):
            kwargs["force_virtual_addressing"] = True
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


def _validate_startup_config(env=None):
    source = os.environ if env is None else env
    if _is_production():
        if not AUTH_TOKEN:
            raise SystemExit(f"TABLEHOUSE_AUTH_TOKEN is required when APP_ENV={APP_ENV!r}")
        if AUTH_TOKEN.strip().lower() in _REPO_DEFAULT_AUTH_TOKENS:
            raise SystemExit(f"TABLEHOUSE_AUTH_TOKEN must not use a repository default placeholder when APP_ENV={APP_ENV!r}")
        sse_mode = (source.get("S3_SSE_MODE") or "none").strip().lower()
        kms_key_id = (source.get("S3_SSE_KMS_KEY_ID") or "").strip()
        if sse_mode == "sm4" and not kms_key_id:
            raise SystemExit(
                f"S3_SSE_MODE=sm4 requires S3_SSE_KMS_KEY_ID when APP_ENV={APP_ENV!r}; "
                "refusing to downgrade Parquet encryption to AES256 SSE-S3"
            )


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
        connection.execute("SET lock_configuration=true")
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
        try:
            conn.execute("SET memory_limit='64MB'")
            conn.execute("SET threads=1")
            conn.execute("SET autoinstall_known_extensions=false")
            conn.execute("SET autoload_known_extensions=false")
            conn.execute("SET disabled_filesystems='LocalFileSystem,HTTPFileSystem,S3FileSystem'")
            conn.execute("SET enable_external_access=false")
            conn.execute("SET lock_configuration=true")
        except Exception:
            conn.close()
            raise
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


def _sql_sandbox_limits():
    return SQLSandboxLimits(
        max_length=SQL_MAX_LENGTH,
        max_joins=SQL_MAX_JOINS,
        max_table_refs=SQL_MAX_TABLE_REFS,
        max_ctes=SQL_MAX_CTES,
        max_set_ops=SQL_MAX_SET_OPS,
        max_grouping_sets=SQL_MAX_GROUPING_SETS,
        max_subqueries=SQL_MAX_SUBQUERIES,
        max_window_exprs=SQL_MAX_WINDOW_EXPRS,
        max_string_amp_ops=SQL_MAX_STRING_AMP_OPS,
        max_concat_args=SQL_MAX_CONCAT_ARGS,
        max_concat_repeats=SQL_MAX_CONCAT_REPEATS,
        max_replace_pattern_len=SQL_MAX_REPLACE_PATTERN_LEN,
        max_replace_replacement_len=SQL_MAX_REPLACE_REPLACEMENT_LEN,
        allowed_funcs=SQL_ALLOWED_FUNCS,
        allowed_window_funcs=SQL_ALLOWED_WINDOW_FUNCS,
    )


def _is_allowed_function(name):
    return _sql_ast._is_allowed_function(name, SQL_ALLOWED_FUNCS)


def _analyze_query_projections(*args, **kwargs):
    try:
        return _sql_ast._analyze_query_projections(*args, **kwargs)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _analyze_cte_projections(*args, **kwargs):
    try:
        return _sql_ast._analyze_cte_projections(*args, **kwargs)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _validate_join_predicate(*args, **kwargs):
    try:
        return _sql_ast._validate_join_predicate(*args, **kwargs)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _validate_string_amp_function(*args, limits=None, **kwargs):
    try:
        return _sql_ast._validate_string_amp_function(
            *args,
            limits=_sql_sandbox_limits() if limits is None else limits,
            **kwargs,
        )
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _validate_subquery_correlation(*args, **kwargs):
    try:
        return _sql_ast._validate_subquery_correlation(*args, **kwargs)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _validate_ast_node(*args, limits=None, **kwargs):
    try:
        return _sql_ast._validate_ast_node(
            *args,
            limits=_sql_sandbox_limits() if limits is None else limits,
            **kwargs,
        )
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


def _validate_sql_ast(ast, base_columns=None, *, limits=None):
    try:
        return _sql_ast._validate_sql_ast(
            ast,
            base_columns=base_columns,
            limits=_sql_sandbox_limits() if limits is None else limits,
        )
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error


validate_sql_ast = _validate_sql_ast


def _validate_sql(raw, base_columns=None):
    try:
        sql = validate_sql_text(raw, max_length=SQL_MAX_LENGTH)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error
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
    try:
        validate_select_leading_keyword(sql)
    except SQLValidationError as error:
        raise RequestError(error.status, error.message) from error
    cleaned = statement.query.strip().rstrip(";").strip()
    ast = _parse_sql_ast(cleaned)
    _validate_sql_ast(ast, base_columns=base_columns)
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
        connection.execute("SET lock_configuration=true")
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
    base_cols = frozenset(n.lower() for n in _sql_columns(manifest.get("header") or [])) | {ROW_NUMBER_FIELD.lower()}
    sql = _validate_sql(body.get("sql"), base_columns=base_cols)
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