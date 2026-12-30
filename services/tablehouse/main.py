import hashlib
import hmac
import io
import json
import math
import os
import re
import threading
import time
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


def _env_int(name, default):
    try:
        return int(os.getenv(name, str(default)))
    except ValueError:
        return default


def _env_bool(name, default):
    return os.getenv(name, str(default)).strip().lower() in ("1", "true", "yes", "on")


def _endpoint_override():
    endpoint = os.getenv("S3_ENDPOINT", "minio:9000").strip()
    if not endpoint:
        endpoint = "minio:9000"
    if "://" not in endpoint:
        scheme = "https" if _env_bool("S3_USE_TLS", False) else "http"
        endpoint = f"{scheme}://{endpoint}"
    return endpoint


BUCKET = os.getenv("S3_BUCKET", "rag-platform-local")
ROOT_PREFIX = os.getenv("TABLEHOUSE_S3_PREFIX", "tablehouse").strip().strip("/") or "tablehouse"
ROW_GROUP_ROWS = max(1000, _env_int("TABLEHOUSE_ROW_GROUP_ROWS", 100000))
QUERY_TIMEOUT_SECONDS = max(1, _env_int("TABLEHOUSE_QUERY_TIMEOUT_SECONDS", 10))
MEMORY_MB = max(128, _env_int("TABLEHOUSE_MEMORY_MB", 1024))
MAX_CONCURRENCY = max(1, _env_int("TABLEHOUSE_MAX_CONCURRENCY", 2))
MAX_MATERIALIZE_CONCURRENCY = max(1, _env_int("TABLEHOUSE_MAX_MATERIALIZE_CONCURRENCY", MAX_CONCURRENCY))
MAX_MATERIALIZE_BODY_BYTES = max(1024 * 1024, _env_int("TABLEHOUSE_MAX_MATERIALIZE_BODY_BYTES", 32 * 1024 * 1024))
MAX_CONTROL_BODY_BYTES = max(4096, _env_int("TABLEHOUSE_MAX_CONTROL_BODY_BYTES", 1024 * 1024))
AUTH_TOKEN = os.getenv("TABLEHOUSE_AUTH_TOKEN", "").strip()
MAX_SHEET_ROWS = max(1, _env_int("TABLEHOUSE_MAX_SHEET_ROWS", 5000000))
SQL_MAX_ROWS = max(1, _env_int("TABLEHOUSE_SQL_MAX_ROWS", 500))
SQL_MAX_LENGTH = max(200, _env_int("TABLEHOUSE_SQL_MAX_LENGTH", 8000))
SQL_TIMEOUT_SECONDS = max(1, _env_int("TABLEHOUSE_SQL_TIMEOUT_SECONDS", QUERY_TIMEOUT_SECONDS))
SQL_MAX_PARAMS = 32
SCHEMA_VERSION = 1

ROW_NUMBER_FIELD = "__row_number"
IDENTIFIER = re.compile(r"^[A-Za-z0-9_-]{1,128}$")
INT_VALUE = re.compile(r"^[+-]?\d+$")
LEADING_COMMENTS = re.compile(r"^(?:\s+|--[^\n]*(?:\n|$)|/\*.*?\*/)*", re.S)
SELECT_STATEMENT = re.compile(r"^(?i:select|with)\b")

def _s3_default_metadata():
    mode = os.getenv("S3_SSE_MODE", "none").strip().lower()
    if mode == "s3":
        return {"x-amz-server-side-encryption": "AES256"}
    if mode == "kms":
        meta = {"x-amz-server-side-encryption": "aws:kms"}
        key_id = os.getenv("S3_SSE_KMS_KEY_ID", "").strip()
        if key_id:
            meta["x-amz-server-side-encryption-aws-kms-key-id"] = key_id
        return meta
    if mode == "sm4":
        # Application-level chunked SM4-GCM envelopes apply to Go-managed S3
        # objects; PyArrow/DuckDB Parquet range scans rely on bucket-level SM4
        # SSE-KMS (when S3_SSE_KMS_KEY_ID is provided) or underlying disk encryption.
        key_id = os.getenv("S3_SSE_KMS_KEY_ID", "").strip()
        if key_id:
            return {
                "x-amz-server-side-encryption": "aws:kms",
                "x-amz-server-side-encryption-aws-kms-key-id": key_id,
            }
        return None
    return None


_S3_KWARGS = {
    "access_key": os.getenv("S3_ACCESS_KEY", os.getenv("MINIO_ROOT_USER", "rag-local")),
    "secret_key": os.getenv("S3_SECRET_KEY", os.getenv("MINIO_ROOT_PASSWORD", "change-me-local-only")),
    "endpoint_override": _endpoint_override(),
    "region": os.getenv("S3_REGION", "us-east-1"),
}
_SSE_METADATA = _s3_default_metadata()
if _SSE_METADATA:
    _S3_KWARGS["default_metadata"] = _SSE_METADATA

FILESYSTEM = S3FileSystem(**_S3_KWARGS)

QUERY_SLOTS = threading.BoundedSemaphore(MAX_CONCURRENCY)
MATERIALIZE_SLOTS = threading.BoundedSemaphore(MAX_MATERIALIZE_CONCURRENCY)

app = FastAPI(title="tablehouse", docs_url=None, redoc_url=None, openapi_url=None)


@app.middleware("http")
async def bearer_auth_middleware(request: Request, call_next):
    token = AUTH_TOKEN
    if token and not (request.method == "GET" and request.url.path == "/healthz"):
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

    def __init__(self, connection, timeout_seconds):
        self.connection = connection
        self._lock = threading.Lock()
        self._closed = False
        self._timer = threading.Timer(timeout_seconds, self._on_timeout)
        self._timer.daemon = True

    def _on_timeout(self):
        with self._lock:
            if not self._closed:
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
        return f"TRY_CAST({col_ref} AS DOUBLE) {sql_op} ?", float(value)
    return f"LOWER(COALESCE({col_ref}, '')) {sql_op} ?", value.lower()


def _is_number(value):
    try:
        float(value)
        return True
    except (TypeError, ValueError):
        return False


def _quote(identifier):
    return '"' + identifier.replace('"', '""') + '"'


def _query(body):
    prefix = _prefix(body)
    sheet = body.get("sheet") or "default"
    manifest = _read_manifest(prefix, sheet)
    if manifest is None:
        raise RequestError(404, "table parquet not materialized")
    header = manifest["header"]
    column_types = manifest["column_types"]
    index_by_name = {name: index for index, name in enumerate(header)}
    if not manifest.get("parts"):
        return {"header": header, "totalRows": manifest.get("rows", 0), "matchedRows": 0, "rows": []}
    dataset = ds.dataset(
        _object_path(_sheet_prefix(prefix, sheet)),
        filesystem=FILESYSTEM, format="parquet", exclude_invalid_files=True,
    )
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
            order_sql = f" ORDER BY TRY_CAST({_quote(f'c{order_index}')} AS DOUBLE) {direction} NULLS LAST"
        else:
            order_sql = f" ORDER BY lower({_quote(f'c{order_index}')}) {direction} NULLS LAST"

    columns = [_quote(f"c{index}") for index in range(len(header))] + [_quote(ROW_NUMBER_FIELD)]
    select_cols = ", ".join(columns)

    connection = duckdb.connect()
    try:
        connection.execute(f"SET memory_limit='{MEMORY_MB}MB'")
        connection.execute("SET threads=2")
        connection.execute("SET temp_directory='/tmp'")
        connection.execute("SET autoinstall_known_extensions=false")
        connection.execute("SET autoload_known_extensions=false")
        connection.execute("SET enable_external_access=false")
        connection.register("__sheet", dataset)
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


def _json_value(value):
    if value is None or isinstance(value, (str, bool, int)):
        return value
    if isinstance(value, float):
        return None if math.isnan(value) or math.isinf(value) else value
    if isinstance(value, Decimal):
        return float(value) if value.is_finite() else str(value)
    if isinstance(value, (datetime, date, clock_time)):
        return value.isoformat()
    if isinstance(value, (bytes, bytearray)):
        return bytes(value).hex()
    return str(value)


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
    return statement.query.strip().rstrip(";").strip()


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
    if manifest is None or not manifest.get("parts"):
        raise RequestError(404, "table parquet not materialized")
    sql = _validate_sql(body.get("sql"))
    params = _sql_params(body)
    preview = bool(body.get("preview"))
    try:
        limit = int(body.get("limit") or 100)
    except (TypeError, ValueError):
        limit = 100
    limit = max(1, min(limit, SQL_MAX_ROWS))
    dataset = ds.dataset(
        _object_path(_sheet_prefix(prefix, sheet)),
        filesystem=FILESYSTEM, format="parquet", exclude_invalid_files=True,
    )
    connection = _sql_connection(manifest, dataset)
    started = time.monotonic()
    wrapped_sql = f"(\n{sql}\n) AS __q"
    try:
        with _TimedConnection(connection, SQL_TIMEOUT_SECONDS) as conn:
            if preview:
                cursor = conn.execute(f"SELECT * FROM {wrapped_sql} LIMIT 0", params)
                columns = [{"name": item[0], "type": str(item[1] or "").upper()} for item in cursor.description or []]
                total = int(conn.execute(f"SELECT count(*) FROM {wrapped_sql}", params).fetchone()[0] or 0)
                rows = []
                truncated = total > limit
            else:
                result = conn.execute(f"SELECT * FROM {wrapped_sql} LIMIT {limit + 1}", params)
                columns = [{"name": item[0], "type": str(item[1] or "").upper()} for item in result.description or []]
                fetched = result.fetchall()
                truncated = len(fetched) > limit
                if truncated:
                    fetched = fetched[:limit]
                    total = int(conn.execute(f"SELECT count(*) FROM {wrapped_sql}", params).fetchone()[0] or 0)
                else:
                    total = len(fetched)
                rows = [[_json_value(value) for value in row] for row in fetched]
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
            return JSONResponse(status_code=503, content={"status": "unavailable", "error": "bucket not found"})
        return {"status": "ok", "bucket": BUCKET}
    except Exception as error:  # noqa: BLE001 - readiness reports the failure
        return JSONResponse(status_code=503, content={"status": "unavailable", "error": str(error)[:200]})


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
        if written:
            try:
                FILESYSTEM.delete_file(written["path"])
            except OSError:
                pass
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
    except FileNotFoundError:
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
        body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
        return await run_in_threadpool(_finish_existing, body)
    except Exception as error:  # noqa: BLE001
        return _translate(error)


@app.post("/materialize/version/clear")
async def materialize_clear(request: Request):
    try:
        body = await _read_bounded_json(request, MAX_CONTROL_BODY_BYTES)
        return await run_in_threadpool(_clear_version, body)
    except Exception as error:  # noqa: BLE001
        return _translate(error)


@app.post("/query")
def query(body: dict):
    try:
        if not QUERY_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            return _query(body)
        finally:
            QUERY_SLOTS.release()
    except RequestError as error:
        return JSONResponse(status_code=error.status, content={"error": error.message})
    except Exception as error:  # noqa: BLE001
        return JSONResponse(status_code=500, content={"error": f"query failed: {str(error)[:200]}"})


@app.post("/sql")
def sql_query(body: dict):
    try:
        if not QUERY_SLOTS.acquire(blocking=False):
            return JSONResponse(status_code=429, content={"error": "tablehouse busy"})
        try:
            return _run_sql(body)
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

    port = _env_int("TABLEHOUSE_PORT", 8088)
    started = time.time()
    uvicorn.run(app, host="0.0.0.0", port=port, log_level=os.getenv("TABLEHOUSE_LOG_LEVEL", "info"))
    print(f"tablehouse stopped after {time.time() - started:.0f}s", flush=True)