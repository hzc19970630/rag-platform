import importlib.util
import os
import tempfile
import unittest

from pyarrow.fs import LocalFileSystem


def load_tablehouse(storage_dir):
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "main.py")
    spec = importlib.util.spec_from_file_location("tablehouse_main", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    module.FILESYSTEM = LocalFileSystem()
    module.BUCKET = storage_dir
    return module


class TablehouseStatelessTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.target = {
            "tenant": "t1",
            "knowledge_base": "kb1",
            "document": "doc1",
            "version": "ver1",
            "sheet": "Orders",
        }

    def test_stateless_multi_instance_materialize_and_retry_idempotency(self):
        worker_a = load_tablehouse(self.tmp.name)
        worker_b = load_tablehouse(self.tmp.name)

        res1 = worker_a._materialize_batch({
            **self.target,
            "header": ["item", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [["pen", "10"], ["book", "25"]],
            "parsed_rows": 2,
            "sheet_done": False,
        })
        self.assertEqual(res1["status"], "accepted")

        # Duplicate retry of batch 1 on another replica must not duplicate rows.
        worker_b._materialize_batch({
            **self.target,
            "header": ["item", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [["pen", "10"], ["book", "25"]],
            "parsed_rows": 2,
            "sheet_done": False,
        })

        # Final batch lands on a different replica without shared memory state.
        res2 = worker_b._materialize_batch({
            **self.target,
            "header": ["item", "amount"],
            "column_types": ["string", "float"],
            "row_start": 4,
            "rows": [["bag", "100"]],
            "parsed_rows": 3,
            "sheet_done": True,
            "content_hash": "hash123",
        })
        self.assertEqual(res2["status"], "done")
        self.assertEqual(res2["rows"], 3)

        # Ordered query executes without in-memory .to_table() and handles dirty numeric cells.
        worker_a._materialize_batch({
            **self.target,
            "header": ["item", "amount"],
            "column_types": ["string", "float"],
            "row_start": 5,
            "rows": [["100%_note", "N/A"], ["empty", ""]],
            "parsed_rows": 5,
            "sheet_done": True,
            "content_hash": "hash123",
        })
        queried = worker_a._query({
            **self.target,
            "filters": [{"column": "amount", "op": "gte", "value": "10"}],
            "order_by": "amount",
            "desc": True,
            "limit": 2,
        })
        self.assertEqual(queried["totalRows"], 5)
        self.assertEqual(queried["matchedRows"], 3)
        self.assertEqual([r["cells"]["item"] for r in queried["rows"]], ["bag", "book"])

        escaped = worker_b._query({
            **self.target,
            "filters": [{"column": "item", "op": "contains", "value": "100%"}],
            "limit": 5,
        })
        self.assertEqual(escaped["matchedRows"], 1)
        self.assertEqual(escaped["rows"][0]["cells"]["item"], "100%_note")

    def test_finish_existing_recovers_manifest_from_parts(self):
        worker_a = load_tablehouse(self.tmp.name)
        worker_b = load_tablehouse(self.tmp.name)

        with self.assertRaises(worker_a.RequestError) as ctx:
            worker_a._finish_existing(self.target)
        self.assertEqual(ctx.exception.status, 404)

        worker_a._materialize_batch({
            **self.target,
            "header": ["name", "qty"],
            "column_types": ["string", "int"],
            "row_start": 2,
            "rows": [["a", "1"], ["b", "2"]],
            "parsed_rows": 2,
            "sheet_done": False,
        })
        finished = worker_b._finish_existing(self.target)
        self.assertEqual(finished["status"], "done")
        self.assertEqual(finished["rows"], 2)

        sql_res = worker_a._run_sql({
            **self.target,
            "sql": "SELECT name, TRY_CAST(qty AS INT) AS qty FROM t ORDER BY qty DESC",
        })
        self.assertEqual(sql_res["rows"], [["b", 2], ["a", 1]])

    def test_clear_version_removes_all_parts_and_manifest(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name"],
            "row_start": 2,
            "rows": [["x"]],
            "parsed_rows": 1,
            "sheet_done": True,
        })
        cleared = worker._clear_version(self.target)
        self.assertEqual(cleared["status"], "cleared")
        self.assertEqual(cleared["removed"], 2)
        with self.assertRaises(worker.RequestError):
            worker._query(self.target)
        stats = worker.store_stats("t1", "kb1", "doc1", "ver1")
        self.assertEqual(stats["files"], 0)
        self.assertEqual(stats["bytes"], 0)

    def test_store_stats_counts_files_and_rejects_bad_scope(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name"],
            "row_start": 2,
            "rows": [["x"]],
            "parsed_rows": 1,
            "sheet_done": True,
        })
        stats = worker.store_stats("t1", "kb1", "doc1", "ver1")
        self.assertEqual(stats["files"], 2)
        self.assertGreater(stats["bytes"], 0)
        bad = worker.store_stats("t1/bad", "kb1", "doc1", "ver1")
        self.assertEqual(bad.status_code, 400)

    def test_sql_trailing_comment_and_single_scan_optimization(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name", "qty"],
            "column_types": ["string", "int"],
            "row_start": 2,
            "rows": [["a", "1"], ["b", "2"], ["c", "3"]],
            "parsed_rows": 3,
            "sheet_done": True,
        })

        orig_sql_conn = worker._sql_connection
        exec_counts = []

        class CountingConn:
            def __init__(self, inner):
                self._inner = inner
                self.count = 0

            def execute(self, *args, **kwargs):
                self.count += 1
                return self._inner.execute(*args, **kwargs)

            def interrupt(self):
                return self._inner.interrupt()

            def close(self):
                exec_counts.append(self.count)
                return self._inner.close()

        worker._sql_connection = lambda manifest, dataset: CountingConn(orig_sql_conn(manifest, dataset))
        try:
            # 1. Trailing SQL `--` comment must not comment out closing `) AS __q`, and
            # non-truncated execution must complete in exactly 1 DuckDB execution (down from 3).
            res = worker._run_sql({
                **self.target,
                "sql": "SELECT name, TRY_CAST(qty AS INT) AS qty FROM t ORDER BY qty ASC -- trailing comment",
                "limit": 10,
            })
            self.assertEqual(res["rows"], [["a", 1], ["b", 2], ["c", 3]])
            self.assertEqual(res["rowCount"], 3)
            self.assertEqual(res["returnedRows"], 3)
            self.assertFalse(res["truncated"])
            self.assertEqual([c["name"] for c in res["columns"]], ["name", "qty"])
            self.assertEqual(exec_counts[-1], 1)

            # 2. Zero-row result still finishes in 1 query and preserves column schema.
            empty = worker._run_sql({
                **self.target,
                "sql": "SELECT name, qty FROM t WHERE name = 'none'",
                "limit": 10,
            })
            self.assertEqual(empty["rows"], [])
            self.assertEqual(empty["rowCount"], 0)
            self.assertFalse(empty["truncated"])
            self.assertEqual([c["name"] for c in empty["columns"]], ["name", "qty"])
            self.assertEqual(exec_counts[-1], 1)

            # 3. Truncated result detects truncation in 1 single pass (LIMIT limit+1, no second count(*)).
            trunc = worker._run_sql({
                **self.target,
                "sql": "SELECT name FROM t ORDER BY name ASC -- keep order",
                "limit": 2,
            })
            self.assertEqual(trunc["rows"], [["a"], ["b"]])
            self.assertEqual(trunc["rowCount"], 3)
            self.assertEqual(trunc["returnedRows"], 2)
            self.assertTrue(trunc["truncated"])
            self.assertEqual(exec_counts[-1], 1)

            # 4. Preview mode returns schema + bounded count with no rows in 1 single pass.
            prev = worker._run_sql({
                **self.target,
                "sql": "SELECT name FROM t -- preview",
                "preview": True,
                "limit": 2,
            })
            self.assertEqual(prev["rows"], [])
            self.assertEqual(prev["rowCount"], 3)
            self.assertEqual(prev["returnedRows"], 0)
            self.assertTrue(prev["truncated"])
            self.assertEqual([c["name"] for c in prev["columns"]], ["name"])
            self.assertEqual(exec_counts[-1], 1)
        finally:
            worker._sql_connection = orig_sql_conn

    def test_timed_connection_prevents_interrupt_after_close(self):
        worker = load_tablehouse(self.tmp.name)

        class FakeConn:
            def __init__(self):
                self.closed = False
                self.interrupt_after_close = False

            def interrupt(self):
                if self.closed:
                    self.interrupt_after_close = True

            def close(self):
                self.closed = True

        conn = FakeConn()
        tc = worker._TimedConnection(conn, 10.0)
        self.assertTrue(tc._timer.daemon)
        with tc:
            pass
        # Even if _on_timeout runs after exit, it must not touch closed connection.
        tc._on_timeout()
        self.assertTrue(conn.closed)
        self.assertFalse(conn.interrupt_after_close)

    def test_bearer_auth_middleware_and_materialize_limits(self):
        import asyncio
        import json as _json

        worker = load_tablehouse(self.tmp.name)

        async def asgi_request(method, path, body=b"", headers=None):
            raw_headers = [(k.lower().encode("latin-1"), v.encode("utf-8")) for k, v in (headers or {}).items()]
            sent = []
            body_sent = False

            async def receive():
                nonlocal body_sent
                if not body_sent:
                    body_sent = True
                    return {"type": "http.request", "body": body, "more_body": False}
                return {"type": "http.request", "body": b"", "more_body": False}

            async def send(message):
                sent.append(message)

            scope = {
                "type": "http",
                "asgi": {"version": "3.0"},
                "http_version": "1.1",
                "method": method,
                "scheme": "http",
                "path": path,
                "raw_path": path.encode(),
                "query_string": b"",
                "headers": raw_headers,
            }
            await worker.app(scope, receive, send)
            start = next(m for m in sent if m["type"] == "http.response.start")
            status = start["status"]
            resp_headers = {k.decode("latin-1").lower(): v.decode("latin-1") for k, v in start.get("headers", [])}
            payload = b"".join(m.get("body", b"") for m in sent if m["type"] == "http.response.body")
            return status, _json.loads(payload.decode("utf-8")), resp_headers

        # 1. Shared-secret bearer auth exempts GET /healthz and GET /readyz (k8s probes)
        #    while protecting all other routes when configured.
        worker.AUTH_TOKEN = "super-secret-token"
        try:
            st_h, _, _ = asyncio.run(asgi_request("GET", "/healthz"))
            self.assertEqual(st_h, 200)

            # Unauthenticated GET /readyz MUST return 200 even when TABLEHOUSE_AUTH_TOKEN is set.
            st_r, ready_body, _ = asyncio.run(asgi_request("GET", "/readyz"))
            self.assertEqual(st_r, 200)
            self.assertEqual(ready_body["status"], "ok")
            self.assertNotIn("bucket", ready_body)

            # POST /healthz and POST /readyz must NOT bypass bearer auth.
            for probe_path in ("/healthz", "/readyz"):
                st_post_p, _, hdrs_post_p = asyncio.run(asgi_request("POST", probe_path))
                self.assertEqual(st_post_p, 401, probe_path)
                self.assertEqual(hdrs_post_p.get("www-authenticate"), "Bearer")

            # Protected endpoints require valid Bearer auth.
            protected_body = _json.dumps(self.target).encode("utf-8")
            st_noauth, _, hdrs_noauth = asyncio.run(asgi_request("POST", "/query", body=protected_body))
            self.assertEqual(st_noauth, 401)
            self.assertEqual(hdrs_noauth.get("www-authenticate"), "Bearer")

            st_wrong, _, _ = asyncio.run(
                asgi_request("POST", "/query", body=protected_body, headers={"Authorization": "Bearer wrong"})
            )
            self.assertEqual(st_wrong, 401)

            # Non-ASCII Bearer token must return 401 (never 500 TypeError from hmac.compare_digest(str, str)).
            st_nonascii, _, hdrs_nonascii = asyncio.run(
                asgi_request("POST", "/query", body=protected_body, headers={"Authorization": "Bearer 令牌-non-ascii"})
            )
            self.assertEqual(st_nonascii, 401)
            self.assertEqual(hdrs_nonascii.get("www-authenticate"), "Bearer")

            st_ok, _, _ = asyncio.run(
                asgi_request("GET", "/readyz", headers={"Authorization": "Bearer super-secret-token"})
            )
            self.assertEqual(st_ok, 200)

            # /readyz 503 must return a generic safe error code without leaking raw exception text.
            class _BrokenFS:
                def get_file_info(self, _path):
                    raise RuntimeError("s3://internal-secret-host:9000/access-key-leak")

            prev_fs = worker.FILESYSTEM
            try:
                worker.FILESYSTEM = _BrokenFS()
                st_503, body_503, _ = asyncio.run(asgi_request("GET", "/readyz"))
                self.assertEqual(st_503, 503)
                self.assertEqual(body_503, {"status": "unavailable", "error": "service_not_ready"})
                self.assertNotIn("internal-secret-host", _json.dumps(body_503))
            finally:
                worker.FILESYSTEM = prev_fs

            # 2. Body size caps on /materialize/rows, /materialize/finish, /materialize/version/clear return 413.
            prev_cap = worker.MAX_MATERIALIZE_BODY_BYTES
            prev_ctrl_cap = worker.MAX_CONTROL_BODY_BYTES
            try:
                worker.MAX_MATERIALIZE_BODY_BYTES = 64
                worker.MAX_CONTROL_BODY_BYTES = 64
                big_body = _json.dumps({**self.target, "header": ["a"], "rows": [["x" * 200]]}).encode("utf-8")
                st_413, body_413, _ = asyncio.run(asgi_request(
                    "POST", "/materialize/rows", body=big_body,
                    headers={"Authorization": "Bearer super-secret-token", "Content-Type": "application/json"},
                ))
                self.assertEqual(st_413, 413)
                self.assertIn("too large", body_413["error"])

                for ctrl_path in ("/materialize/finish", "/materialize/version/clear"):
                    st_ctrl, body_ctrl, _ = asyncio.run(asgi_request(
                        "POST", ctrl_path, body=big_body,
                        headers={"Authorization": "Bearer super-secret-token", "Content-Type": "application/json"},
                    ))
                    self.assertEqual(st_ctrl, 413, ctrl_path)
                    self.assertIn("too large", body_ctrl["error"])
            finally:
                worker.MAX_MATERIALIZE_BODY_BYTES = prev_cap
                worker.MAX_CONTROL_BODY_BYTES = prev_ctrl_cap

            # 3. Exhausted MATERIALIZE_SLOTS returns 429 tablehouse busy.
            acquired = []
            while worker.MATERIALIZE_SLOTS.acquire(blocking=False):
                acquired.append(True)
            try:
                small_body = _json.dumps({**self.target, "header": ["a"], "rows": [["1"]]}).encode("utf-8")
                st_429, body_429, _ = asyncio.run(asgi_request(
                    "POST", "/materialize/rows", body=small_body,
                    headers={"Authorization": "Bearer super-secret-token", "Content-Type": "application/json"},
                ))
                self.assertEqual(st_429, 429)
                self.assertEqual(body_429["error"], "tablehouse busy")
            finally:
                for _ in acquired:
                    worker.MATERIALIZE_SLOTS.release()
        finally:
            worker.AUTH_TOKEN = ""

    def _asgi_request(self, worker, method, path, body=b"", headers=None):
        import asyncio
        import json as _json

        async def _call():
            raw_headers = [(k.lower().encode("latin-1"), v.encode("utf-8")) for k, v in (headers or {}).items()]
            sent = []
            body_sent = False

            async def receive():
                nonlocal body_sent
                if not body_sent:
                    body_sent = True
                    return {"type": "http.request", "body": body, "more_body": False}
                return {"type": "http.request", "body": b"", "more_body": False}

            async def send(message):
                sent.append(message)

            scope = {
                "type": "http",
                "asgi": {"version": "3.0"},
                "http_version": "1.1",
                "method": method,
                "scheme": "http",
                "path": path,
                "raw_path": path.encode(),
                "query_string": b"",
                "headers": raw_headers,
            }
            await worker.app(scope, receive, send)
            start = next(m for m in sent if m["type"] == "http.response.start")
            status = start["status"]
            resp_headers = {k.decode("latin-1").lower(): v.decode("latin-1") for k, v in start.get("headers", [])}
            payload = b"".join(m.get("body", b"") for m in sent if m["type"] == "http.response.body")
            return status, _json.loads(payload.decode("utf-8")), resp_headers

        return asyncio.run(_call())

    def test_production_missing_auth_token_fails_closed(self):
        import json as _json

        worker = load_tablehouse(self.tmp.name)
        prev_env, prev_token = worker.APP_ENV, worker.AUTH_TOKEN
        try:
            worker.APP_ENV = "production"
            worker.AUTH_TOKEN = ""

            with self.assertRaises(SystemExit):
                worker._validate_startup_config()

            st_health, _, _ = self._asgi_request(worker, "GET", "/healthz")
            self.assertEqual(st_health, 200)

            st_ready, _, _ = self._asgi_request(worker, "GET", "/readyz")
            self.assertEqual(st_ready, 200)

            for method, path in (("POST", "/readyz"), ("POST", "/query"), ("POST", "/sql")):
                st, payload, _ = self._asgi_request(
                    worker, method, path, body=_json.dumps(self.target).encode("utf-8"),
                )
                self.assertEqual(st, 503, f"{method} {path} must fail closed in production without token")
                self.assertIn("not configured", payload["error"])

            # With token set in production, startup passes, GET /readyz stays probeable, and data endpoints require auth.
            worker.AUTH_TOKEN = "prod-secret"
            worker._validate_startup_config()
            st_ready_unauth, _, _ = self._asgi_request(worker, "GET", "/readyz")
            self.assertEqual(st_ready_unauth, 200)
            st_unauth, _, _ = self._asgi_request(
                worker, "POST", "/query", body=_json.dumps(self.target).encode("utf-8"),
            )
            self.assertEqual(st_unauth, 401)
            st_auth, _, _ = self._asgi_request(
                worker, "GET", "/readyz", headers={"Authorization": "Bearer prod-secret"},
            )
            self.assertEqual(st_auth, 200)

            # Non-production keeps backward-compatible empty-token behavior.
            worker.APP_ENV = "development"
            worker.AUTH_TOKEN = ""
            worker._validate_startup_config()
            st_dev, _, _ = self._asgi_request(worker, "GET", "/readyz")
            self.assertEqual(st_dev, 200)
        finally:
            worker.APP_ENV = prev_env
            worker.AUTH_TOKEN = prev_token

    def test_sql_ast_sandbox_blocks_system_functions_and_internal_views(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name", "qty"],
            "column_types": ["string", "int"],
            "row_start": 2,
            "rows": [["alpha", "10"], ["beta", "20"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })

        blocked_queries = [
            "SELECT * FROM duckdb_settings()",
            "SELECT * FROM pragma_version()",
            "SELECT * FROM pg_catalog.pg_tables",
            "SELECT * FROM sqlite_master",
            "SELECT * FROM read_parquet('/tmp/a.parquet')",
            "SELECT * FROM parquet_metadata('/tmp/a.parquet')",
            "SELECT * FROM glob('*')",
            "SELECT * FROM range(1000000)",
            "SELECT * FROM generate_series(1, 100)",
            "SELECT repeat('A', 10000000)",
            "SELECT repeat('A', 10) FROM t",
            "SELECT current_setting('memory_limit') FROM t",
            "SELECT * FROM __sheet",
            "SELECT (SELECT count(*) FROM __sheet) FROM t",
            "WITH __sheet AS (SELECT 1 AS x) SELECT * FROM __sheet",
            "SELECT * FROM '/etc/passwd'",
            "SELECT * FROM main.t",
            "SELECT * FROM query_table('__sheet')",
            "WITH RECURSIVE bomb(n, s) AS (SELECT 0, 'A' UNION ALL SELECT n + 1, s || s FROM bomb WHERE n < 25) SELECT s FROM bomb",
            "SELECT list_resize([1], 10000000) FROM t",
            "SELECT bar(10, 0, 10, 10000000) FROM t",
            "SELECT current_query() FROM t",
            "SELECT getvariable('x') FROM t",
        ]
        for sql in blocked_queries:
            with self.assertRaises(worker.RequestError, msg=f"expected block for: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # Valid CTEs, self-joins, and string literals mentioning blocked names still work.
        cte_res = worker._run_sql({
            **self.target,
            "sql": (
                "WITH summary AS (SELECT name, TRY_CAST(qty AS INT) AS q FROM t) "
                "SELECT name, q FROM summary WHERE name <> 'duckdb_settings()' ORDER BY q DESC"
            ),
        })
        self.assertEqual(cte_res["rows"], [["beta", 20], ["alpha", 10]])

        join_res = worker._run_sql({
            **self.target,
            "sql": "SELECT a.name FROM t AS a JOIN t AS b ON a.name = b.name ORDER BY a.name ASC",
        })
        self.assertEqual(join_res["rows"], [["alpha"], ["beta"]])

        # Parameterized queries remain supported and _sql_connection sets max_temp_directory_size.
        param_res = worker._run_sql({
            **self.target,
            "sql": "SELECT name FROM t WHERE name = ?",
            "params": ["beta"],
        })
        self.assertEqual(param_res["rows"], [["beta"]])

        prefix = worker._prefix(self.target)
        manifest = worker._read_manifest(prefix, self.target["sheet"])
        dataset = worker._sheet_dataset(prefix, self.target["sheet"], manifest)
        conn = worker._sql_connection(manifest, dataset)
        try:
            temp_cap = str(conn.execute("SELECT current_setting('max_temp_directory_size')").fetchone()[0])
            self.assertNotEqual(temp_cap.strip(), "")
            self.assertNotIn("0B", temp_cap)
        finally:
            conn.close()

    def test_sql_cell_truncation_response_bytes_cap_and_bounded_request_bodies(self):
        import json as _json

        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name", "payload"],
            "column_types": ["string", "string"],
            "row_start": 2,
            "rows": [[f"r{i}", "X" * 300] for i in range(10)],
            "parsed_rows": 10,
            "sheet_done": True,
        })

        # 1. Per-cell max character cap truncates oversized cells cleanly.
        prev_cell_cap = worker.SQL_MAX_CELL_CHARS
        prev_resp_cap = worker.SQL_MAX_RESPONSE_BYTES
        try:
            worker.SQL_MAX_CELL_CHARS = 100
            res_cell = worker._run_sql({
                **self.target,
                "sql": "SELECT name, payload || payload AS big FROM t ORDER BY name LIMIT 2",
            })
            self.assertTrue(res_cell["truncated"])
            self.assertEqual(len(res_cell["rows"][0][1]), 100)

            # 2. Total serialized response byte budget stops streaming via fetchmany() cleanly.
            worker.SQL_MAX_CELL_CHARS = 8192
            worker.SQL_MAX_RESPONSE_BYTES = 1000
            res_bytes = worker._run_sql({
                **self.target,
                "sql": "SELECT name, payload FROM t ORDER BY name",
                "limit": 10,
            })
            self.assertTrue(res_bytes["truncated"])
            self.assertGreater(res_bytes["returnedRows"], 0)
            self.assertLess(res_bytes["returnedRows"], 10)
            self.assertEqual(res_bytes["rowCount"], 10)

            # 3. Single row exceeding SQL_MAX_RESPONSE_BYTES fails cleanly with 413.
            worker.SQL_MAX_RESPONSE_BYTES = 50
            with self.assertRaises(worker.RequestError) as ctx_413:
                worker._run_sql({
                    **self.target,
                    "sql": "SELECT name, payload FROM t LIMIT 1",
                })
            self.assertEqual(ctx_413.exception.status, 413)
        finally:
            worker.SQL_MAX_CELL_CHARS = prev_cell_cap
            worker.SQL_MAX_RESPONSE_BYTES = prev_resp_cap

        # 4. /query and /sql enforce MAX_CONTROL_BODY_BYTES via _read_bounded_json (413) and work when within cap.
        prev_ctrl_cap = worker.MAX_CONTROL_BODY_BYTES
        try:
            valid_sql_body = _json.dumps({**self.target, "sql": "SELECT count(*) AS c FROM t"}).encode("utf-8")
            st_ok, body_ok, _ = self._asgi_request(
                worker, "POST", "/sql", body=valid_sql_body, headers={"Content-Type": "application/json"},
            )
            self.assertEqual(st_ok, 200)
            self.assertEqual(body_ok["rows"], [[10]])

            valid_q_body = _json.dumps({**self.target, "limit": 2}).encode("utf-8")
            st_q_ok, body_q_ok, _ = self._asgi_request(
                worker, "POST", "/query", body=valid_q_body, headers={"Content-Type": "application/json"},
            )
            self.assertEqual(st_q_ok, 200)
            self.assertEqual(body_q_ok["matchedRows"], 10)

            worker.MAX_CONTROL_BODY_BYTES = 64
            big_body = _json.dumps({**self.target, "sql": "SELECT * FROM t -- " + ("x" * 200)}).encode("utf-8")
            for endpoint in ("/query", "/sql"):
                st_413, body_413, _ = self._asgi_request(
                    worker, "POST", endpoint, body=big_body, headers={"Content-Type": "application/json"},
                )
                self.assertEqual(st_413, 413, endpoint)
                self.assertIn("too large", body_413["error"])
        finally:
            worker.MAX_CONTROL_BODY_BYTES = prev_ctrl_cap

    def test_manifest_authoritative_parts_ignores_orphan_parquet_and_supports_fallback(self):
        import json as _json

        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["item", "amount"],
            "column_types": ["string", "int"],
            "row_start": 2,
            "rows": [["apple", "10"], ["banana", "20"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })

        # Drop an orphaned parquet file into the sheet directory WITHOUT updating _manifest.json.
        prefix = worker._prefix(self.target)
        sheet_path = worker._sheet_prefix(prefix, self.target["sheet"])
        worker._write_batch_part(sheet_path, 999, [["orphan_row", "9999"]], ["item", "amount"], ["string", "int"])

        queried = worker._query({**self.target, "limit": 10})
        self.assertEqual(queried["matchedRows"], 2)
        self.assertEqual([r["cells"]["item"] for r in queried["rows"]], ["apple", "banana"])

        sql_res = worker._run_sql({**self.target, "sql": "SELECT item FROM t ORDER BY item ASC"})
        self.assertEqual(sql_res["rows"], [["apple"], ["banana"]])

        # Legacy manifest without "parts" key falls back gracefully to scanning the directory.
        manifest_path = worker._object_path(f"{sheet_path}/_manifest.json")
        manifest = worker._read_manifest(prefix, self.target["sheet"])
        manifest.pop("parts", None)
        with worker.FILESYSTEM.open_output_stream(manifest_path) as stream:
            stream.write(_json.dumps(manifest).encode("utf-8"))

        fallback_res = worker._run_sql({**self.target, "sql": "SELECT item FROM t ORDER BY item ASC"})
        self.assertEqual(fallback_res["rows"], [["apple"], ["banana"], ["orphan_row"]])

    def test_s3_kwargs_workload_identity_finish_row_cap_and_manifest_part_validation(self):
        worker = load_tablehouse(self.tmp.name)

        # 1. Workload identity / production without static keys must NOT fall back to rag-local.
        irsa_kwargs = worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_ENDPOINT": "https://s3.us-east-1.amazonaws.com",
            "S3_USE_WORKLOAD_IDENTITY": "true",
        })
        self.assertNotIn("access_key", irsa_kwargs)
        self.assertNotIn("secret_key", irsa_kwargs)

        prod_no_creds = worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_ENDPOINT": "https://s3.us-east-1.amazonaws.com",
        })
        self.assertNotIn("access_key", prod_no_creds)
        self.assertNotIn("secret_key", prod_no_creds)

        dev_kwargs = worker._build_s3_kwargs({"APP_ENV": "development"})
        self.assertEqual(dev_kwargs["access_key"], "rag-local")
        self.assertEqual(dev_kwargs["secret_key"], "change-me-local-only")

        # 2. _manifest_part_paths rejects non-.parquet, hidden, and traversal filenames.
        for bad_part in ("../escape.parquet", ".hidden.parquet", "notes.txt", "part-0\x00.parquet"):
            with self.assertRaises(worker.RequestError) as ctx:
                worker._manifest_part_paths("sheet", {"parts": [{"name": bad_part}]})
            self.assertEqual(ctx.exception.status, 400, bad_part)

        # 3. _finish_existing enforces MAX_SHEET_ROWS across accumulated parts.
        prev_max = worker.MAX_SHEET_ROWS
        try:
            worker.MAX_SHEET_ROWS = 3
            worker._materialize_batch({
                **self.target,
                "header": ["name"],
                "row_start": 2,
                "rows": [["a"], ["b"]],
                "parsed_rows": 2,
                "sheet_done": False,
            })
            worker._materialize_batch({
                **self.target,
                "header": ["name"],
                "row_start": 4,
                "rows": [["c"], ["d"]],
                "parsed_rows": 2,
                "sheet_done": False,
            })
            with self.assertRaises(worker.RequestError) as ctx:
                worker._finish_existing(self.target)
            self.assertEqual(ctx.exception.status, 413)
        finally:
            worker.MAX_SHEET_ROWS = prev_max

    def test_sql_dos_bombed_joins_amplification_funcs_and_parser_timeout(self):
        import duckdb as _duckdb

        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["name", "qty"],
            "column_types": ["string", "int"],
            "row_start": 2,
            "rows": [["alpha", "10"], ["beta", "20"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })

        # 1. Cartesian / implicit comma / positional / excessive joins / self-join CTE bombs are blocked.
        bombed_queries = [
            "SELECT * FROM t AS a CROSS JOIN t AS b",
            "SELECT * FROM t AS a, t AS b",
            "SELECT * FROM t AS a POSITIONAL JOIN t AS b",
            "SELECT * FROM t AS a JOIN t AS b ON a.name = b.name JOIN t AS c ON b.name = c.name",
            (
                "WITH c1 AS (SELECT * FROM t), "
                "c2 AS (SELECT a.name FROM c1 AS a JOIN c1 AS b ON a.name = b.name), "
                "c3 AS (SELECT a.name FROM c2 AS a JOIN c2 AS b ON a.name = b.name), "
                "c4 AS (SELECT a.name FROM c3 AS a JOIN c3 AS b ON a.name = b.name) "
                "SELECT * FROM c4"
            ),
            # Amplification and secret/metadata functions blocked.
            "SELECT lpad(name, 1000000, 'X') FROM t",
            "SELECT rpad(name, 1000000, 'X') FROM t",
            "SELECT printf('%1000000s', name) FROM t",
            "SELECT format('{:1000000}', name) FROM t",
            "SELECT bitstring('101', 1000000) FROM t",
            "SELECT string_agg(name, ',') FROM t",
            "SELECT array_agg(name) FROM t",
            "SELECT [name, qty] FROM t",
            "SELECT list_value(1, 2) FROM t",
            "SELECT unnest(name) FROM t",
            "SELECT levenshtein(name, 'alpha') FROM t",
            "SELECT damerau_levenshtein(name, 'alpha') FROM t",
            "SELECT regexp_matches(name, 'a+') FROM t",
            "SELECT which_secret('s3://bucket', 's3') FROM t",
        ]
        for sql in bombed_queries:
            with self.assertRaises(worker.RequestError, msg=f"expected block for: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # 2. _parse_sql_ast protects _PARSER_CONN with _TimedConnection timer and returns 504 on interrupt.
        import threading as _threading

        class _HungParserConn:
            def __init__(self):
                self.interrupted = _threading.Event()
                self.closed = False

            def execute(self, *args, **kwargs):
                if self.interrupted.wait(timeout=2.0):
                    raise _duckdb.InterruptException("Interrupted!")
                raise AssertionError("timer did not fire")

            def interrupt(self):
                self.interrupted.set()

            def close(self):
                self.closed = True

        fake_parser = _HungParserConn()
        prev_parser_timeout = worker.SQL_PARSER_TIMEOUT_SECONDS
        worker.SQL_PARSER_TIMEOUT_SECONDS = 0.1
        worker._PARSER_CONN = fake_parser
        try:
            with self.assertRaises(worker.RequestError) as ctx:
                worker._parse_sql_ast("SELECT 1")
            self.assertEqual(ctx.exception.status, 504)
            self.assertTrue(fake_parser.interrupted.is_set())
            self.assertTrue(fake_parser.closed)
            self.assertIsNone(worker._PARSER_CONN)
        finally:
            worker.SQL_PARSER_TIMEOUT_SECONDS = prev_parser_timeout
            worker._PARSER_CONN = None

    def test_sm4_sse_fallback_clear_version_oserror_and_dead_endpoint_removed(self):
        worker = load_tablehouse(self.tmp.name)

        # 1. Dead _endpoint_override function is removed.
        self.assertFalse(hasattr(worker, "_endpoint_override"))

        # 2. S3_SSE_MODE=sm4 without KMS key falls back to AES256 SSE-S3 ONLY in dev/test,
        #    and fails closed in production/staging so Parquet encryption is never downgraded.
        with self.assertLogs("tablehouse", level="WARNING") as cm:
            sm4_dev_no_kms = worker._build_s3_kwargs({
                "APP_ENV": "development",
                "S3_ENDPOINT": "https://s3.example.com",
                "S3_SSE_MODE": "sm4",
            })
        self.assertEqual(
            sm4_dev_no_kms.get("default_metadata"),
            {"x-amz-server-side-encryption": "AES256"},
        )
        self.assertTrue(any("AES256" in line for line in cm.output))

        for non_dev_env in ("production", "staging"):
            with self.assertRaises(ValueError, msg=non_dev_env) as sm4_err:
                worker._build_s3_kwargs({
                    "APP_ENV": non_dev_env,
                    "S3_ENDPOINT": "https://s3.example.com",
                    "S3_SSE_MODE": "sm4",
                })
            self.assertIn("S3_SSE_KMS_KEY_ID", str(sm4_err.exception))

        prev_env, prev_token = worker.APP_ENV, worker.AUTH_TOKEN
        try:
            worker.APP_ENV = "production"
            worker.AUTH_TOKEN = "prod-strong-token"
            with self.assertRaises(SystemExit) as startup_sm4:
                worker._validate_startup_config({"S3_SSE_MODE": "sm4"})
            self.assertIn("S3_SSE_KMS_KEY_ID", str(startup_sm4.exception))
            # With KMS key configured, production startup validation passes.
            worker._validate_startup_config({"S3_SSE_MODE": "sm4", "S3_SSE_KMS_KEY_ID": "kms-sm4-key-01"})
        finally:
            worker.APP_ENV = prev_env
            worker.AUTH_TOKEN = prev_token

        # S3_SSE_MODE=sm4 WITH KMS key uses aws:kms + key ID.
        sm4_kms = worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_ENDPOINT": "https://s3.example.com",
            "S3_SSE_MODE": "sm4",
            "S3_SSE_KMS_KEY_ID": "kms-sm4-key-01",
        })
        self.assertEqual(
            sm4_kms.get("default_metadata"),
            {
                "x-amz-server-side-encryption": "aws:kms",
                "x-amz-server-side-encryption-aws-kms-key-id": "kms-sm4-key-01",
            },
        )

        # 3. _clear_version handles S3 backends that raise OSError on missing prefix cleanly.
        class _MissingPrefixFS:
            def get_file_info(self, _selector):
                raise OSError("AWS Error UNKNOWN (HTTP status 404): NoSuchKey")

            def delete_dir(self, _selector):
                raise OSError("AWS Error UNKNOWN (HTTP status 404): NoSuchKey")

        prev_fs = worker.FILESYSTEM
        try:
            worker.FILESYSTEM = _MissingPrefixFS()
            cleared = worker._clear_version(self.target)
            self.assertEqual(cleared, {"status": "cleared", "removed": 0})
        finally:
            worker.FILESYSTEM = prev_fs

    def test_sql_group_by_iso_date_range_filters_offset_and_blocks_malicious_queries(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "region", "order_date", "revenue"],
            "column_types": ["string", "string", "string", "float"],
            "row_start": 2,
            "rows": [
                ["Sales", "East", "2026-01-15", "100"],
                ["Sales", "West", "2026-02-20", "200"],
                ["Eng", "East", "2026-01-10", "50"],
                ["Eng", "East", "2026-03-05 12:30:00", "75"],
                ["HR", "North", "2026-02-01", "25"],
                ["HR", "North", "not-a-date", "999"],
            ],
            "parsed_rows": 6,
            "sheet_done": True,
        })

        # 1. Single-column GROUP BY with ISO DATE range filter + ORDER BY + LIMIT/OFFSET.
        grouped = worker._run_sql({
            **self.target,
            "sql": (
                'SELECT "dept", SUM(TRY_CAST("revenue" AS DOUBLE)) AS metric_value, COUNT(*) AS row_count '
                'FROM t WHERE TRY_CAST(CAST("order_date" AS VARCHAR) AS DATE) >= CAST(? AS DATE) '
                'GROUP BY "dept" ORDER BY metric_value DESC NULLS LAST LIMIT ? OFFSET ?'
            ),
            "params": ["2026-01-15", 10, 0],
            "limit": 50,
        })
        self.assertEqual([c["name"] for c in grouped["columns"]], ["dept", "metric_value", "row_count"])
        self.assertEqual(grouped["rows"], [["Sales", 300.0, 2], ["Eng", 75.0, 1], ["HR", 25.0, 1]])

        # 2. Pagination with OFFSET skips top group accurately.
        paged = worker._run_sql({
            **self.target,
            "sql": (
                'SELECT "dept", SUM(TRY_CAST("revenue" AS DOUBLE)) AS metric_value, COUNT(*) AS row_count '
                'FROM t WHERE TRY_CAST(CAST("order_date" AS VARCHAR) AS DATE) >= CAST(? AS DATE) '
                'GROUP BY "dept" ORDER BY metric_value DESC NULLS LAST LIMIT ? OFFSET ?'
            ),
            "params": ["2026-01-15", 1, 1],
            "limit": 50,
        })
        self.assertEqual(paged["rows"], [["Eng", 75.0, 1]])

        # 3. Two-column GROUP BY with TIMESTAMP range filter + ASC ordering.
        two_col = worker._run_sql({
            **self.target,
            "sql": (
                'SELECT "dept", "region", AVG(TRY_CAST("revenue" AS DOUBLE)) AS metric_value, COUNT(*) AS row_count '
                'FROM t WHERE TRY_CAST(CAST("order_date" AS VARCHAR) AS TIMESTAMP) >= CAST(? AS TIMESTAMP) '
                'AND TRY_CAST(CAST("order_date" AS VARCHAR) AS TIMESTAMP) <= CAST(? AS TIMESTAMP) '
                'GROUP BY "dept", "region" ORDER BY metric_value ASC NULLS LAST LIMIT ? OFFSET ?'
            ),
            "params": ["2026-02-01T00:00:00", "2026-03-05 23:59:59", 10, 0],
            "limit": 50,
        })
        self.assertEqual(two_col["rows"], [["HR", "North", 25.0, 1], ["Eng", "East", 75.0, 1], ["Sales", "West", 200.0, 1]])

        # 4. /query endpoint ISO DATE range filter ignores dirty non-date cells safely.
        q_date = worker._query({
            **self.target,
            "filters": [{"column": "order_date", "op": "gte", "value": "2026-02-01"}],
            "order_by": "revenue",
            "desc": True,
            "limit": 10,
        })
        self.assertEqual(q_date["matchedRows"], 3)
        self.assertEqual([r["cells"]["dept"] for r in q_date["rows"]], ["Sales", "Eng", "HR"])

        # 5. Malicious queries mixing GROUP BY / OFFSET / CAST with DoS/exfiltration remain blocked.
        malicious = [
            'SELECT "dept", string_agg("region", \',\') FROM t GROUP BY "dept"',
            'SELECT "dept", COUNT(*) FROM t GROUP BY "dept" UNION ALL SELECT * FROM read_parquet(\'/tmp/x.parquet\')',
            'SELECT "dept", COUNT(*) FROM t AS a CROSS JOIN t AS b GROUP BY "dept"',
            'SELECT "dept", repeat(\'A\', 100000) FROM t GROUP BY "dept" LIMIT 1 OFFSET 0',
            'SELECT * FROM __sheet GROUP BY c0',
            'SELECT "dept", "region", "order_date", "revenue", COUNT(*) FROM t GROUP BY CUBE("dept", "region", "order_date", "revenue")',
            'SELECT "dept", COUNT(*) FROM t GROUP BY "dept"; DROP TABLE t',
        ]
        for bad_sql in malicious:
            with self.assertRaises(worker.RequestError, msg=f"expected block: {bad_sql}") as ctx:
                worker._run_sql({**self.target, "sql": bad_sql})
            self.assertEqual(ctx.exception.status, 400, bad_sql)

    def test_sql_allowlist_join_dos_materialize_slots_cleanup_and_readyz(self):
        import json as _json

        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [
                ["Sales", "$1,234.56"],
                ["Eng", "¥500"],
                ["Ops", "12.5%"],
            ],
            "parsed_rows": 3,
            "sheet_done": True,
        })

        # 1. Strict allowlist blocks list/json_group_array/list_string_agg/array_agg/string_agg/group_concat/glob/read_*.
        disallowed_funcs = [
            "SELECT list(dept) FROM t",
            "SELECT list_string_agg(dept) FROM t",
            "SELECT json_group_array(dept) FROM t",
            "SELECT json_group_object(dept, amount) FROM t",
            "SELECT array_agg(dept) FROM t",
            "SELECT string_agg(dept, ',') FROM t",
            "SELECT group_concat(dept) FROM t",
            "SELECT glob('*') FROM t",
            "SELECT read_csv('/etc/passwd') FROM t",
        ]
        for sql in disallowed_funcs:
            with self.assertRaises(worker.RequestError, msg=f"allowlist must block: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # 2. Tautological, cartesian, non-equi, natural, and chained CTE N^4 joins are blocked.
        disallowed_joins = [
            "SELECT a.dept FROM t AS a JOIN t AS b ON 1 = 1",
            "SELECT a.dept FROM t AS a JOIN t AS b ON TRUE",
            "SELECT a.dept FROM t AS a LEFT JOIN t AS b ON 1 = 1",
            "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept = a.dept",
            "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept = a.amount",
            "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept <> b.dept",
            "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept = b.dept OR 1 = 1",
            "SELECT a.dept FROM t AS a NATURAL JOIN t AS b",
            (
                "WITH c1 AS (SELECT a.dept FROM t AS a JOIN t AS b ON a.dept = b.dept) "
                "SELECT x.dept FROM c1 AS x JOIN c1 AS y ON x.dept = y.dept"
            ),
        ]
        for sql in disallowed_joins:
            with self.assertRaises(worker.RequestError, msg=f"join sandbox must block: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # When SQL_MAX_JOINS=0, even an equi-join is blocked.
        prev_max_joins = worker.SQL_MAX_JOINS
        try:
            worker.SQL_MAX_JOINS = 0
            with self.assertRaises(worker.RequestError) as zero_join_ctx:
                worker._run_sql({
                    **self.target,
                    "sql": "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept = b.dept",
                })
            self.assertEqual(zero_join_ctx.exception.status, 400)
        finally:
            worker.SQL_MAX_JOINS = prev_max_joins

        # 3. REGEXP_REPLACE currency/comma/percent cleaning works in both /sql and /query.
        clean_res = worker._run_sql({
            **self.target,
            "sql": (
                "SELECT SUM(TRY_CAST(REGEXP_REPLACE(REGEXP_REPLACE(CAST(\"amount\" AS VARCHAR), "
                "'[$,，¥￥€£%元 \\t\\r\\n]+', '', 'g'), '^\\(([0-9]+(?:\\.[0-9]+)?)\\)$', '-\\1') AS DOUBLE)) FROM t"
            ),
        })
        self.assertAlmostEqual(clean_res["rows"][0][0], 1747.06, places=2)

        q_res = worker._query({
            **self.target,
            "filters": [{"column": "amount", "op": "gte", "value": "100"}],
            "order_by": "amount",
            "desc": True,
            "limit": 10,
        })
        self.assertEqual(q_res["matchedRows"], 2)
        self.assertEqual([r["cells"]["dept"] for r in q_res["rows"]], ["Sales", "Eng"])

        # 4. /readyz checks both S3/FS and DuckDB readiness.
        st_ready, ready_body, _ = self._asgi_request(worker, "GET", "/readyz")
        self.assertEqual(st_ready, 200)
        self.assertEqual(ready_body["status"], "ok")
        self.assertEqual(ready_body["duckdb"], "ok")

        # 5. /materialize/finish and /materialize/version/clear acquire MATERIALIZE_SLOTS (429 when busy).
        held = []
        while worker.MATERIALIZE_SLOTS.acquire(blocking=False):
            held.append(True)
        try:
            body_bytes = _json.dumps(self.target).encode("utf-8")
            for endpoint in ("/materialize/finish", "/materialize/version/clear"):
                st_429, body_429, _ = self._asgi_request(
                    worker, "POST", endpoint, body=body_bytes, headers={"Content-Type": "application/json"},
                )
                self.assertEqual(st_429, 429, endpoint)
                self.assertEqual(body_429["error"], "tablehouse busy")
        finally:
            for _ in held:
                worker.MATERIALIZE_SLOTS.release()

        # 6. MAX_SHEET_ROWS overflow cleans up ALL previously uploaded parts (no S3 orphans).
        overflow_target = {**self.target, "sheet": "OverflowSheet"}
        prefix = worker._prefix(overflow_target)
        sheet_path = worker._sheet_prefix(prefix, overflow_target["sheet"])
        prev_max_rows = worker.MAX_SHEET_ROWS
        try:
            worker.MAX_SHEET_ROWS = 3
            worker._materialize_batch({
                **overflow_target,
                "header": ["k"],
                "row_start": 2,
                "rows": [["r1"], ["r2"]],
                "parsed_rows": 2,
                "sheet_done": False,
            })
            self.assertEqual(len(worker._list_parts(sheet_path)), 1)
            with self.assertRaises(worker.RequestError) as ov_ctx:
                worker._materialize_batch({
                    **overflow_target,
                    "header": ["k"],
                    "row_start": 4,
                    "rows": [["r3"], ["r4"]],
                    "parsed_rows": 4,
                    "sheet_done": True,
                })
            self.assertEqual(ov_ctx.exception.status, 413)
            self.assertEqual(worker._list_parts(sheet_path), [])
        finally:
            worker.MAX_SHEET_ROWS = prev_max_rows

    def test_p0_6_sandbox_blocks_const_cte_joins_correlated_subqueries_string_bombs_and_staging_env(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "amount"],
            "row_start": 2,
            "rows": [["Eng", "100"], ["Sales", "200"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })
        worker._finish_existing(self.target)

        # 1. Constant-key CTE/derived-table joins, correlated subqueries, and
        # string amplification bombs must be rejected.
        for bad_sql in [
            "WITH c1 AS (SELECT 'k' AS k, * FROM t), c2 AS (SELECT 'k' AS k, * FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT 'k' AS k, * FROM t), c2 AS (SELECT 'k' AS k, * FROM t) SELECT count(*) FROM c1 JOIN c2 USING (k)",
            "SELECT count(*) FROM (SELECT 'k' AS k FROM t) s1 JOIN (SELECT 'k' AS k FROM t) s2 ON s1.k = s2.k",
            "WITH c1 AS (SELECT 'k' AS k, dept FROM t), c2 AS (SELECT * FROM c1), c3 AS (SELECT * FROM c1) SELECT count(*) FROM c2 JOIN c3 ON c2.k = c3.k",
            "WITH c1 AS (SELECT CASE WHEN dept = dept THEN 'k' ELSE 'k' END AS k FROM t), c2 AS (SELECT 'k' AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # 2. Correlated scalar, aliased-shadowing, and unqualified CTE outer subqueries must be rejected.
            "SELECT (SELECT count(*) FROM t b WHERE b.dept >= a.dept) FROM t a",
            "SELECT dept FROM t a WHERE EXISTS (SELECT 1 FROM t b WHERE b.dept = a.dept)",
            "SELECT dept FROM t WHERE EXISTS (SELECT 1 FROM t AS b WHERE b.dept >= t.dept)",
            "WITH c AS (SELECT dept AS d FROM t) SELECT dept FROM t WHERE EXISTS (SELECT 1 FROM c WHERE c.d >= dept)",
            # 3. Exponential string amplification bombs (CTE, STAR, derived table, regexp_replace, repeated concat) must be rejected.
            "SELECT replace(replace('xxxx', 'x', 'xxxxxxxx'), 'x', 'xxxxxxxx') FROM t",
            "SELECT regexp_replace(dept, '(.*)', '\\1\\1') FROM t",
            "SELECT regexp_replace(dept, '', '1234567890123456', 'g') FROM t",
            "SELECT concat(dept, dept, dept, dept) FROM t",
            "WITH c1 AS (SELECT concat(dept, dept) AS x FROM t), c2 AS (SELECT concat(x, x) AS y FROM c1) SELECT y FROM c2",
            "WITH c1 AS (SELECT concat(dept, dept) AS x FROM t), p1 AS (SELECT * FROM c1), c2 AS (SELECT concat(x, x) AS y FROM p1) SELECT y FROM c2",
            "SELECT concat(x, x) FROM (SELECT concat(dept, dept) AS x FROM t) s1",
        ]:
            with self.assertRaises(worker.RequestError, msg=f"sandbox must reject: {bad_sql}") as ctx:
                worker._run_sql({**self.target, "sql": bad_sql})
            self.assertEqual(ctx.exception.status, 400, bad_sql)

        # Legitimate uncorrelated scalar & UNION subqueries and Go TableQA wide
        # concat_ws / multi-filter numericSQL queries must succeed.
        ok_sub = worker._run_sql({
            **self.target,
            "sql": "SELECT dept FROM t WHERE TRY_CAST(amount AS DOUBLE) = (SELECT MAX(TRY_CAST(amount AS DOUBLE)) FROM t)",
        })
        self.assertEqual(ok_sub["rows"], [["Sales"]])
        ok_union = worker._run_sql({
            **self.target,
            "sql": "WITH d AS (SELECT dept FROM t) SELECT dept FROM t WHERE dept IN (SELECT d.dept FROM d UNION SELECT d.dept FROM d) ORDER BY dept",
        })
        self.assertEqual(ok_union["rows"], [["Eng"], ["Sales"]])
        # Wide table (12 cols) + 8-token lookupColumnar concat_ws + numericSQL filters.
        wide_target = {**self.target, "sheet": "WideSheet"}
        wide_cols = [f"c{i}" for i in range(1, 13)]
        worker._materialize_batch({
            **wide_target,
            "header": wide_cols,
            "row_start": 2,
            "rows": [["Eng", "100", "200", "300", "400", "Q1", "Alpha", "Beta", "Gamma", "Delta", "Note", "2026"]],
            "parsed_rows": 1,
            "sheet_done": True,
        })
        worker._finish_existing(wide_target)
        cols_expr = ", ".join(f'"{c}"' for c in wide_cols)
        concat_expr = f"LOWER(concat_ws(' ', {cols_expr}))"
        tokens = ["eng", "q1", "alpha", "beta", "gamma", "delta", "note", "2026"]
        where_parts = [f"{concat_expr} LIKE ?" for _ in tokens]
        score_parts = [f"(CASE WHEN {concat_expr} LIKE ? THEN 1 ELSE 0 END)" for _ in tokens]
        num_c2 = "TRY_CAST(NULLIF(REGEXP_REPLACE(REGEXP_REPLACE(TRIM(CAST(\"c2\" AS VARCHAR)), '[^0-9.-]', '', 'g'), '^\\((.*)\\)$', '-\\1'), '') AS DOUBLE)"
        num_c3 = "TRY_CAST(NULLIF(REGEXP_REPLACE(REGEXP_REPLACE(TRIM(CAST(\"c3\" AS VARCHAR)), '[^0-9.-]', '', 'g'), '^\\((.*)\\)$', '-\\1'), '') AS DOUBLE)"
        num_c4 = "TRY_CAST(NULLIF(REGEXP_REPLACE(REGEXP_REPLACE(TRIM(CAST(\"c4\" AS VARCHAR)), '[^0-9.-]', '', 'g'), '^\\((.*)\\)$', '-\\1'), '') AS DOUBLE)"
        num_c5 = "TRY_CAST(NULLIF(REGEXP_REPLACE(REGEXP_REPLACE(TRIM(CAST(\"c5\" AS VARCHAR)), '[^0-9.-]', '', 'g'), '^\\((.*)\\)$', '-\\1'), '') AS DOUBLE)"
        tableqa_sql = (
            f'SELECT "c1", ("c1" || \' \' || "c6" || \' \' || "c7" || \' \' || "c8") AS label '
            f'FROM t WHERE ({" OR ".join(where_parts)}) '
            f"AND {num_c2} >= 50 AND {num_c3} >= 100 AND {num_c4} >= 150 AND {num_c5} >= 200 "
            f'ORDER BY ({" + ".join(score_parts)}) DESC'
        )
        wide_res = worker._run_sql({
            **wide_target,
            "sql": tableqa_sql,
            "params": [f"%{tok}%" for tok in tokens] * 2,
        })
        self.assertEqual(len(wide_res["rows"]), 1)
        self.assertEqual(wide_res["rows"][0][0], "Eng")

        # 4. Non-dev APP_ENV (staging/uat) fails closed without auth token and rejects default token.
        prev_env, prev_token = worker.APP_ENV, worker.AUTH_TOKEN
        try:
            for env_name in ("staging", "uat", "preprod"):
                worker.APP_ENV = env_name
                worker.AUTH_TOKEN = ""
                with self.assertRaises(SystemExit):
                    worker._validate_startup_config()
                st, _, _ = self._asgi_request(worker, "POST", "/query", body=b"{}")
                self.assertEqual(st, 503, env_name)

                worker.AUTH_TOKEN = "change-me-tablehouse-local-only"
                with self.assertRaises(SystemExit):
                    worker._validate_startup_config()
                st_def, _, _ = self._asgi_request(
                    worker, "POST", "/query", body=b"{}", headers={"Authorization": f"Bearer {worker.AUTH_TOKEN}"}
                )
                self.assertEqual(st_def, 503, env_name)

            staging_s3 = worker._build_s3_kwargs({"APP_ENV": "staging", "S3_ENDPOINT": "https://s3.example.com"})
            self.assertNotIn("access_key", staging_s3)
        finally:
            worker.APP_ENV = prev_env
            worker.AUTH_TOKEN = prev_token

    def test_p1_7_sandbox_hardening_and_lock_configuration(self):
        import duckdb as _duckdb

        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [["Eng", "$1,234.50"], ["Sales", "(250.00)"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })

        # 1. Recursive _expr_has_real_column closes constant-projection join bypasses.
        const_expr_bypasses = [
            # Both sides CASE_EXPR (regression: DuckDB emits type="CASE_EXPR", not "CASE").
            "WITH c1 AS (SELECT CASE WHEN dept = dept THEN 'k' ELSE 'k' END AS k FROM t), c2 AS (SELECT CASE WHEN dept = dept THEN 'k' ELSE 'k' END AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Comparison / IS NULL / NOT / AND / OR / BETWEEN / boolean CAST.
            "WITH c1 AS (SELECT (dept = dept) AS k FROM t), c2 AS (SELECT (dept = dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT (dept IS NOT NULL) AS k FROM t), c2 AS (SELECT (dept IS NOT NULL) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT (NOT (dept = 'x')) AS k FROM t), c2 AS (SELECT (NOT (dept = 'x')) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT (dept BETWEEN 'A' AND 'Z') AS k FROM t), c2 AS (SELECT (dept BETWEEN 'A' AND 'Z') AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT CAST(dept IS NOT NULL AS BOOLEAN) AS k FROM t), c2 AS (SELECT CAST(dept IS NOT NULL AS BOOLEAN) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT TRY_CAST(dept AS BOOLEAN) AS k FROM t), c2 AS (SELECT TRY_CAST(dept AS BOOLEAN) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Short-circuit COALESCE / ifnull / if / nullif.
            "WITH c1 AS (SELECT COALESCE('k', dept) AS k FROM t), c2 AS (SELECT COALESCE('k', dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT ifnull('k', dept) AS k FROM t), c2 AS (SELECT ifnull('k', dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT if(dept = dept, 1, 1) AS k FROM t), c2 AS (SELECT if(dept = dept, 1, 1) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT nullif(dept, dept) AS k FROM t), c2 AS (SELECT nullif(dept, dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Degenerate arithmetic: *0, x-x, 0/x, x/x, x//x, x%1, mod(x,-1), pow(x,0), pow(1,x).
            "WITH c1 AS (SELECT TRY_CAST(amount AS DOUBLE) * 0 AS k FROM t), c2 AS (SELECT TRY_CAST(amount AS DOUBLE) * 0 AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT TRY_CAST(amount AS DOUBLE) - TRY_CAST(amount AS DOUBLE) AS k FROM t), c2 AS (SELECT TRY_CAST(amount AS DOUBLE) - TRY_CAST(amount AS DOUBLE) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT 0 / NULLIF(TRY_CAST(amount AS DOUBLE), 0) AS k FROM t), c2 AS (SELECT 0 / NULLIF(TRY_CAST(amount AS DOUBLE), 0) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT TRY_CAST(amount AS DOUBLE) / TRY_CAST(amount AS DOUBLE) AS k FROM t), c2 AS (SELECT TRY_CAST(amount AS DOUBLE) / TRY_CAST(amount AS DOUBLE) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT TRY_CAST(amount AS INT) // TRY_CAST(amount AS INT) AS k FROM t), c2 AS (SELECT TRY_CAST(amount AS INT) // TRY_CAST(amount AS INT) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT TRY_CAST(amount AS INT) % 1 AS k FROM t), c2 AS (SELECT TRY_CAST(amount AS INT) % 1 AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT mod(TRY_CAST(amount AS INT), -1) AS k FROM t), c2 AS (SELECT mod(TRY_CAST(amount AS INT), -1) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT power(TRY_CAST(amount AS DOUBLE), 0) AS k FROM t), c2 AS (SELECT power(TRY_CAST(amount AS DOUBLE), 0) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT pow(1, TRY_CAST(amount AS DOUBLE)) AS k FROM t), c2 AS (SELECT pow(1, TRY_CAST(amount AS DOUBLE)) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Cast / unary-negated zero/negative length in left/right/substr.
            "WITH c1 AS (SELECT left(dept, CAST(-1 AS INT)) AS k FROM t), c2 AS (SELECT right(dept, -0) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT substr(dept, 1, CAST(0 AS BIGINT)) AS k FROM t), c2 AS (SELECT substring(dept, 1, -2) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Boolean/sign/LIKE functions.
            "WITH c1 AS (SELECT isnan(TRY_CAST(amount AS DOUBLE)) AS k FROM t), c2 AS (SELECT isnan(TRY_CAST(amount AS DOUBLE)) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT sign(TRY_CAST(amount AS DOUBLE)) AS k FROM t), c2 AS (SELECT sign(TRY_CAST(amount AS DOUBLE)) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT starts_with(dept, 'E') AS k FROM t), c2 AS (SELECT starts_with(dept, 'E') AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT (dept ILIKE '%e%') AS k FROM t), c2 AS (SELECT (dept ILIKE '%e%') AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # Constant window functions: ntile(1), unpartitioned aggregate windows.
            "WITH c1 AS (SELECT ntile(1) OVER () AS k FROM t), c2 AS (SELECT ntile(1) OVER () AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT count(*) OVER () AS k FROM t), c2 AS (SELECT count(*) OVER () AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT max(dept) OVER () AS k FROM t), c2 AS (SELECT max(dept) OVER () AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # 2. Cross-side JOIN predicate enforcement (same-side 3-way join & unqualified join).
            "WITH c1 AS (SELECT dept FROM t), c2 AS (SELECT dept FROM t) SELECT a.dept FROM t AS a JOIN c1 AS b ON a.dept = b.dept JOIN c2 AS c ON a.dept = b.dept",
            "WITH c1 AS (SELECT dept AS d1 FROM t), c2 AS (SELECT dept AS d2 FROM t) SELECT d1 FROM c1 JOIN c2 ON d1 = d2",
            "WITH c1 AS (SELECT dept AS d1 FROM t), c2 AS (SELECT dept AS d2 FROM t) SELECT d1 FROM c1 JOIN c2 ON c1.d1 = d2",
            # 3. Unaliased CTE / derived-table projections & STAR propagation & SET_OPERATION positional aliases.
            'WITH c1 AS (SELECT 1, dept FROM t), c2 AS (SELECT 1, dept FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1."1" = c2."1"',
            'WITH c1 AS (SELECT 1, dept FROM t), c2 AS (SELECT * FROM c1), c3 AS (SELECT * FROM c1) SELECT count(*) FROM c2 JOIN c3 ON c2."1" = c3."1"',
            'WITH c1 AS (SELECT concat(dept, dept), dept FROM t), c2 AS (SELECT concat("concat(dept, dept)", "concat(dept, dept)") FROM c1) SELECT * FROM c2',
            'WITH c1 AS (SELECT concat(dept, dept), dept FROM t), c2 AS (SELECT * FROM c1), c3 AS (SELECT concat("concat(dept, dept)", "concat(dept, dept)") FROM c2) SELECT * FROM c3',
            "WITH c1 AS (SELECT dept AS k FROM t UNION ALL SELECT 'const' FROM t), c2 AS (SELECT dept AS k FROM t UNION ALL SELECT 'const' FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT dept AS k FROM t UNION ALL SELECT 'const' AS ignored FROM t), c2 AS (SELECT dept AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            # 4. Base table `t` columns injected into known_cols_map catch correlated subqueries.
            "WITH outer_c AS (SELECT dept AS outer_d FROM t) SELECT outer_d FROM outer_c WHERE EXISTS (SELECT 1 FROM t WHERE dept = outer_d)",
            "WITH c1 AS (SELECT dept AS d FROM t), c2 AS (SELECT * FROM c1) SELECT amount FROM t WHERE EXISTS (SELECT 1 FROM c2 WHERE c2.d = amount)",
            "WITH outer_c AS (SELECT dept AS outer_d FROM t) SELECT outer_d FROM outer_c WHERE EXISTS (SELECT 1 FROM (SELECT * FROM t) s WHERE s.dept = outer_d)",
            # 5. regexp_replace zero-width, global 'g' amplification, \g< backrefs, non-const flags.
            "SELECT regexp_replace(dept, '^', '1234567890123456', 'g') FROM t",
            "SELECT regexp_replace(dept, 'a*', 'XXXX', 'g') FROM t",
            "SELECT regexp_replace(dept, 'a|b|c|d|e', 'XXXXX', 'g') FROM t",
            "SELECT regexp_replace(dept, '(.)', '\\1', 'g') FROM t",
            "SELECT regexp_replace(dept, '(.*)', '\\g<1>\\g<1>') FROM t",
            "SELECT regexp_replace(dept, '[invalid', 'x', 'g') FROM t",
            "SELECT regexp_replace(dept, 'a', 'b', dept) FROM t",
            # 6. concat_ws oversized constant separator & amplified non-constant separator.
            "SELECT concat_ws('12345678901234567', dept, amount) FROM t",
            "SELECT concat_ws(concat(dept, dept), dept, amount) FROM t",
            "SELECT concat_ws(dept, 'a', 'b', 'c', 'd') FROM t",
        ]
        for sql in const_expr_bypasses:
            with self.assertRaises(worker.RequestError, msg=f"P1-7 sandbox must reject: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # Legitimate queries MUST continue to pass:
        # - Clean named column alongside unaliased const column in CTE.
        ok_clean_col = worker._run_sql({
            **self.target,
            "sql": "WITH c1 AS (SELECT 1, dept FROM t), c2 AS (SELECT 1, dept FROM t) SELECT c1.dept FROM c1 JOIN c2 ON c1.dept = c2.dept ORDER BY c1.dept",
        })
        self.assertEqual(ok_clean_col["rows"], [["Eng"], ["Sales"]])

        # - COALESCE(NULL, dept), row_number() OVER (), partitioned window, reversed JOIN ON.
        ok_legit_joins = [
            "WITH c1 AS (SELECT COALESCE(NULL, dept) AS k FROM t), c2 AS (SELECT COALESCE(dept, 'x') AS k FROM t) SELECT c1.k FROM c1 JOIN c2 ON c2.k = c1.k ORDER BY c1.k",
            "WITH c1 AS (SELECT row_number() OVER () AS rn, dept FROM t), c2 AS (SELECT row_number() OVER () AS rn, dept FROM t) SELECT c1.dept FROM c1 JOIN c2 ON c1.rn = c2.rn ORDER BY c1.dept",
            "WITH c1 AS (SELECT sum(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS s, dept FROM t), c2 AS (SELECT dept FROM t) SELECT c1.dept FROM c1 JOIN c2 ON c1.dept = c2.dept ORDER BY c1.dept",
            "SELECT regexp_replace(dept, 'Eng', 'R&D', 'g') FROM t ORDER BY dept",
        ]
        for sql in ok_legit_joins:
            res = worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(len(res["rows"]), 2, sql)

        # - Go's numericSQL REGEXP_REPLACE cleaning (currency/parens -> negative double).
        num_res = worker._run_sql({
            **self.target,
            "sql": (
                "SELECT dept, TRY_CAST(REGEXP_REPLACE(REGEXP_REPLACE(CAST(\"amount\" AS VARCHAR), "
                "'[$,，¥￥€£%元 \\t\\r\\n]+', '', 'g'), '^\\(([0-9]+(?:\\.[0-9]+)?)\\)$', '-\\1') AS DOUBLE) AS val "
                "FROM t ORDER BY dept"
            ),
        })
        self.assertEqual(num_res["rows"], [["Eng", 1234.5], ["Sales", -250.0]])

        # - Wide table with 128 columns passes concat_ws(' ', c1..c128) (129 total args, 128 value args),
        #   while 129 value args (130 total) is rejected.
        wide129_target = {**self.target, "sheet": "Wide129"}
        wide129_cols = [f"k{i}" for i in range(1, 130)]
        worker._materialize_batch({
            **wide129_target,
            "header": wide129_cols,
            "row_start": 2,
            "rows": [[f"v{i}" for i in range(1, 130)]],
            "parsed_rows": 1,
            "sheet_done": True,
        })
        cols_128 = ", ".join(f'"{c}"' for c in wide129_cols[:128])
        cte_128_sql = (
            f"WITH __s AS (SELECT *, LOWER(concat_ws(' ', {cols_128})) AS __rag_search_text FROM t) "
            f"SELECT \"k1\" FROM __s WHERE __rag_search_text LIKE ? ESCAPE '!' ORDER BY __row_number LIMIT 10"
        )
        wide128_res = worker._run_sql({**wide129_target, "sql": cte_128_sql, "params": ["%v128%"]})
        self.assertEqual(wide128_res["rows"], [["v1"]])

        cols_129 = ", ".join(f'"{c}"' for c in wide129_cols)
        with self.assertRaises(worker.RequestError) as ctx_129:
            worker._run_sql({
                **wide129_target,
                "sql": f"SELECT LOWER(concat_ws(' ', {cols_129})) FROM t",
            })
        self.assertEqual(ctx_129.exception.status, 400)

        # 7. DuckDB SET lock_configuration=true blocks post-setup configuration mutation on all 3 connections.
        worker._reset_parser_connection()
        parser_conn = worker._get_parser_connection()
        self.assertTrue(parser_conn.execute("SELECT current_setting('lock_configuration')").fetchone()[0])
        with self.assertRaises(_duckdb.InvalidInputException):
            parser_conn.execute("SET memory_limit='1GB'")
        with self.assertRaises(_duckdb.PermissionException):
            parser_conn.execute("SELECT * FROM read_csv('/etc/hosts')")

        prefix = worker._prefix(self.target)
        manifest = worker._read_manifest(prefix, self.target["sheet"])
        dataset = worker._sheet_dataset(prefix, self.target["sheet"], manifest)
        sql_conn = worker._sql_connection(manifest, dataset)
        try:
            self.assertTrue(sql_conn.execute("SELECT current_setting('lock_configuration')").fetchone()[0])
            with self.assertRaises(_duckdb.InvalidInputException):
                sql_conn.execute("SET memory_limit='1GB'")
            with self.assertRaises(_duckdb.InvalidInputException):
                sql_conn.execute("SET enable_external_access=true")
        finally:
            sql_conn.close()

        # Verify _query executes cleanly with lock_configuration=true.
        q_locked = worker._query({**self.target, "limit": 5})
        self.assertEqual(q_locked["matchedRows"], 2)

    def test_p1_7_adversarial_review_fixes(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [["Eng", "100"], ["Sales", "200"]],
            "parsed_rows": 2,
            "sheet_done": True,
        })

        blocked_queries = [
            # Critical #1: Nested WITH inside CTEs, derived tables, subqueries, and set-op branches.
            "WITH c1 AS (WITH c2 AS (SELECT 1 AS k FROM t) SELECT * FROM c2), c3 AS (SELECT 1 AS k FROM t) SELECT count(*) FROM c1 JOIN c3 ON c1.k = c3.k",
            "SELECT * FROM (WITH inner_c AS (SELECT 1 AS k FROM t) SELECT * FROM inner_c) s",
            "SELECT dept FROM t WHERE EXISTS (WITH inner_c AS (SELECT dept FROM t) SELECT 1 FROM inner_c)",
            "(WITH c1 AS (SELECT dept FROM t) SELECT dept FROM c1) UNION ALL SELECT dept FROM t",
            # Critical #2: BASE_TABLE.column_name_alias and STAR COLUMNS()/expr/rename stripping taint.
            "WITH c1 AS (SELECT 'k' AS k, dept FROM t) SELECT count(*) FROM c1 AS a(x, y) JOIN c1 AS b(x, y) ON a.x = b.x",
            "SELECT COLUMNS('.*') FROM t",
            "WITH c1 AS (SELECT 'k' AS k, dept FROM t), c2 AS (SELECT COLUMNS('k') FROM c1) SELECT * FROM c2",
            # Critical #3: Correlated subqueries inside derived tables & unqualified refs with unknown schema.
            "WITH outer_c AS (SELECT dept AS outer_d FROM t) SELECT outer_d FROM outer_c WHERE EXISTS (SELECT 1 FROM (SELECT 1 FROM t WHERE dept = outer_d) s)",
            "WITH outer_c AS (SELECT dept AS outer_d FROM t) SELECT outer_d FROM outer_c WHERE EXISTS (SELECT 1 FROM (SELECT 1 FROM t WHERE t.dept = outer_c.outer_d) s)",
            "WITH u AS (SELECT 1, dept FROM t), outer_c AS (SELECT dept AS outer_d FROM t) SELECT outer_d FROM outer_c WHERE EXISTS (SELECT 1 FROM u WHERE outer_d = 'Eng')",
            # High #5: Strict allowlist for join keys + TRY_CAST + IS NOT DISTINCT FROM + PIVOT + VALUES.
            "WITH c1 AS (SELECT TRY_CAST(dept AS INT) AS k FROM t), c2 AS (SELECT TRY_CAST(dept AS INT) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT COALESCE(TRY_CAST(dept AS INT), 1) AS k FROM t), c2 AS (SELECT COALESCE(TRY_CAST(dept AS INT), 1) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT regexp_replace(dept, '.*', 'x') AS k FROM t), c2 AS (SELECT regexp_replace(dept, '.*', 'x') AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT split_part(dept, '!', 2) AS k FROM t), c2 AS (SELECT split_part(dept, '!', 2) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT row_number() OVER (PARTITION BY dept) AS k FROM t), c2 AS (SELECT row_number() OVER (PARTITION BY dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "WITH c1 AS (SELECT sum(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS k FROM t), c2 AS (SELECT sum(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS k FROM t) SELECT count(*) FROM c1 JOIN c2 ON c1.k = c2.k",
            "SELECT a.dept FROM t AS a JOIN t AS b ON TRY_CAST(a.dept AS INT) = TRY_CAST(b.dept AS INT)",
            "SELECT a.dept FROM t AS a JOIN t AS b ON CAST(a.dept AS BOOLEAN) = CAST(b.dept AS BOOLEAN)",
            "SELECT a.dept FROM t AS a JOIN t AS b ON a.dept IS NOT DISTINCT FROM b.dept",
            "SELECT * FROM t PIVOT (count(*) FOR dept IN ('Eng'))",
            "SELECT * FROM (UNPIVOT t ON dept, amount)",
            "SELECT * FROM (VALUES (1), (2)) AS v(x)",
            # High #6: concat/concat_ws wrapper bypass & nested concat/concat_ws/|| depth > 1.
            "SELECT concat(dept, lower(dept), upper(dept), trim(dept)) FROM t",
            "SELECT concat_ws(' ', dept, lower(dept), upper(dept)) FROM t",
            "SELECT dept || lower(dept) || upper(dept) FROM t",
            "SELECT concat(concat(dept, amount), 'x') FROM t",
            "SELECT concat_ws(' ', concat(dept, amount), 'x') FROM t",
            "SELECT concat(dept, amount) || 'x' FROM t",
            # Medium #11: Global regexp_replace zero-width assertions (\b, \B, \A, \Z, lookarounds, ^, $).
            "SELECT regexp_replace(dept, '\\b', 'X', 'g') FROM t",
            "SELECT regexp_replace(dept, '\\B', 'X', 'g') FROM t",
            "SELECT regexp_replace(dept, '\\A', 'X', 'g') FROM t",
            "SELECT regexp_replace(dept, '(?=E)', 'X', 'g') FROM t",
            "SELECT regexp_replace(dept, '(?m)^', 'X', 'g') FROM t",
            "SELECT regexp_replace(dept, '$', 'X', 'g') FROM t",
        ]
        for sql in blocked_queries:
            with self.assertRaises(worker.RequestError, msg=f"adversarial fix must reject: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)

        # Qualified column ref against unknown-schema CTE inside uncorrelated subquery still passes.
        ok_qual = worker._run_sql({
            **self.target,
            "sql": "WITH u AS (SELECT 1, dept FROM t) SELECT dept FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.dept = 'Eng') ORDER BY dept",
        })
        self.assertEqual(ok_qual["rows"], [["Eng"], ["Sales"]])

        # Medium #12: Go lookupColumnar CTE with SELECT * EXCLUDE (__rag_search_text) passes
        # AST validation and omits __rag_search_text from the returned columns/rows.
        excl_res = worker._run_sql({
            **self.target,
            "sql": (
                "WITH __s AS (SELECT *, LOWER(concat_ws(' ', \"dept\", \"amount\")) AS __rag_search_text FROM t) "
                "SELECT * EXCLUDE (__rag_search_text) FROM __s "
                "WHERE (__rag_search_text LIKE ? ESCAPE '!') "
                "ORDER BY (CASE WHEN __rag_search_text LIKE ? ESCAPE '!' THEN 1 ELSE 0 END) DESC, __row_number LIMIT 20"
            ),
            "params": ["%eng%", "%eng%"],
        })
        col_names = [c["name"] for c in excl_res["columns"]]
        self.assertNotIn("__rag_search_text", col_names)
        self.assertEqual(col_names, ["dept", "amount", "__row_number"])
        self.assertEqual(excl_res["rows"], [["Eng", "100", 2]])

    def test_s3_kwargs_native_aws_empty_endpoint_region_and_force_path_style(self):
        worker = load_tablehouse(self.tmp.name)

        # 1. Production with unset or empty S3_ENDPOINT omits endpoint_override so
        #    pyarrow.fs.S3FileSystem uses native regional AWS S3 virtual-hosted HTTPS.
        for prod_env in (
            {"APP_ENV": "production", "S3_REGION": "ap-southeast-1"},
            {"APP_ENV": "production", "S3_ENDPOINT": "", "S3_REGION": "ap-southeast-1"},
            {"APP_ENV": "staging", "S3_ENDPOINT": "   ", "AWS_REGION": "eu-central-1"},
        ):
            kw = worker._build_s3_kwargs(prod_env)
            self.assertNotIn("endpoint_override", kw, prod_env)
            self.assertNotIn("access_key", kw, prod_env)
            self.assertNotIn("secret_key", kw, prod_env)
            self.assertNotIn("force_virtual_addressing", kw, prod_env)

        # 2. All AWS workload identity / SDK credential signals suppress minio:9000 and rag-local fallback.
        wi_envs = [
            {"APP_ENV": "development", "S3_USE_WORKLOAD_IDENTITY": "true"},
            {"APP_ENV": "development", "AWS_WEB_IDENTITY_TOKEN_FILE": "/var/run/secrets/eks/token"},
            {"APP_ENV": "development", "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/tablehouse"},
            {"APP_ENV": "development", "AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://169.254.170.2/v2/creds"},
            {"APP_ENV": "development", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/v2/credentials/abc"},
            {"APP_ENV": "development", "AWS_ACCESS_KEY_ID": "AKIAEXAMPLE", "AWS_SECRET_ACCESS_KEY": "secret"},
        ]
        for wi_env in wi_envs:
            kw = worker._build_s3_kwargs(wi_env)
            self.assertNotIn("endpoint_override", kw, wi_env)
            self.assertNotIn("access_key", kw, wi_env)
            self.assertNotIn("secret_key", kw, wi_env)

        # Partial AWS_ACCESS_KEY_ID without AWS_SECRET_ACCESS_KEY does not count as workload identity.
        partial_aws = worker._build_s3_kwargs({"APP_ENV": "development", "AWS_ACCESS_KEY_ID": "ONLY_KEY"})
        self.assertEqual(partial_aws["endpoint_override"], "http://minio:9000")
        self.assertEqual(partial_aws["access_key"], "rag-local")

        # 3. Explicit S3_ENDPOINT="" in development omits endpoint_override instead of falling back to minio:9000.
        dev_empty_ep = worker._build_s3_kwargs({"APP_ENV": "development", "S3_ENDPOINT": ""})
        self.assertNotIn("endpoint_override", dev_empty_ep)
        self.assertEqual(dev_empty_ep["region"], "us-east-1")

        # 4. Omitted S3_ENDPOINT in development without workload identity keeps minio:9000 default.
        dev_default = worker._build_s3_kwargs({"APP_ENV": "development"})
        self.assertEqual(dev_default["endpoint_override"], "http://minio:9000")
        self.assertEqual(dev_default["access_key"], "rag-local")
        self.assertEqual(dev_default["secret_key"], "change-me-local-only")
        self.assertNotIn("force_virtual_addressing", dev_default)

        # 5. Region resolution order: S3_REGION -> AWS_REGION -> AWS_DEFAULT_REGION -> us-east-1.
        self.assertEqual(
            worker._build_s3_kwargs({"APP_ENV": "production", "S3_REGION": "cn-north-1", "AWS_REGION": "us-west-2", "AWS_DEFAULT_REGION": "eu-west-1"})["region"],
            "cn-north-1",
        )
        self.assertEqual(
            worker._build_s3_kwargs({"APP_ENV": "production", "AWS_REGION": "us-west-2", "AWS_DEFAULT_REGION": "eu-west-1"})["region"],
            "us-west-2",
        )
        self.assertEqual(
            worker._build_s3_kwargs({"APP_ENV": "production", "AWS_DEFAULT_REGION": "eu-west-1"})["region"],
            "eu-west-1",
        )
        self.assertEqual(worker._build_s3_kwargs({"APP_ENV": "production"})["region"], "us-east-1")

        # 6. Non-empty S3_ENDPOINT with S3_FORCE_PATH_STYLE=false enables force_virtual_addressing=True.
        for false_val in ("0", "false", "False", "no", "off"):
            kw = worker._build_s3_kwargs({
                "APP_ENV": "production",
                "S3_ENDPOINT": "oss-cn-hangzhou.aliyuncs.com",
                "S3_USE_TLS": "true",
                "S3_FORCE_PATH_STYLE": false_val,
            })
            self.assertEqual(kw["endpoint_override"], "https://oss-cn-hangzhou.aliyuncs.com")
            self.assertTrue(kw.get("force_virtual_addressing"), false_val)

        # S3_FORCE_PATH_STYLE=true (or unset) keeps default path-style for custom endpoints.
        kw_path = worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_ENDPOINT": "minio.internal:9000",
            "S3_USE_TLS": "false",
            "S3_FORCE_PATH_STYLE": "true",
        })
        self.assertEqual(kw_path["endpoint_override"], "http://minio.internal:9000")
        self.assertNotIn("force_virtual_addressing", kw_path)

        # Verify constructed kwargs are accepted by pyarrow.fs.S3FileSystem itself.
        fs_native = worker.S3FileSystem(**worker._build_s3_kwargs({"APP_ENV": "production", "AWS_REGION": "us-west-2"}))
        self.assertEqual(fs_native.region, "us-west-2")
        fs_virtual = worker.S3FileSystem(**worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_ENDPOINT": "https://s3.us-west-2.amazonaws.com",
            "S3_REGION": "us-west-2",
            "S3_FORCE_PATH_STYLE": "false",
        }))
        self.assertEqual(fs_virtual.region, "us-west-2")

        # 7. Explicit S3_USE_WORKLOAD_IDENTITY=true suppresses static S3_ACCESS_KEY/S3_SECRET_KEY
        #    and MINIO_ROOT_USER/MINIO_ROOT_PASSWORD (matching Go storage/s3.go).
        for truthy in ("1", "true", "TRUE", "yes", "on"):
            kw_wi = worker._build_s3_kwargs({
                "APP_ENV": "production",
                "S3_USE_WORKLOAD_IDENTITY": truthy,
                "S3_ACCESS_KEY": "stale-static-key",
                "S3_SECRET_KEY": "stale-static-secret",
                "MINIO_ROOT_USER": "minio-root",
                "MINIO_ROOT_PASSWORD": "minio-password",
                "S3_REGION": "us-east-1",
            })
            self.assertNotIn("access_key", kw_wi, truthy)
            self.assertNotIn("secret_key", kw_wi, truthy)
            self.assertNotIn("endpoint_override", kw_wi, truthy)

        # When S3_USE_WORKLOAD_IDENTITY is false/unset, static keys continue to be passed through.
        kw_static = worker._build_s3_kwargs({
            "APP_ENV": "production",
            "S3_USE_WORKLOAD_IDENTITY": "false",
            "S3_ACCESS_KEY": "explicit-key",
            "S3_SECRET_KEY": "explicit-secret",
            "S3_ENDPOINT": "minio.internal:9000",
        })
        self.assertEqual(kw_static["access_key"], "explicit-key")
        self.assertEqual(kw_static["secret_key"], "explicit-secret")

    def test_phase0_window_ast_sandbox_concat_ws_and_aws_irsa_edge_cases(self):
        worker = load_tablehouse(self.tmp.name)
        worker._materialize_batch({
            **self.target,
            "header": ["dept", "amount"],
            "column_types": ["string", "float"],
            "row_start": 2,
            "rows": [["Eng", "100"], ["Eng", "200"], ["Sales", "300"]],
            "parsed_rows": 3,
            "sheet_done": True,
        })

        # 1. WINDOW_AGGREGATE / non-allowlisted window functions and qualified
        #    catalog/schema window functions MUST be rejected with 400.
        blocked_window_queries = [
            "SELECT STRING_AGG(dept, ',') OVER () FROM t",
            "SELECT GROUP_CONCAT(dept) OVER () FROM t",
            "SELECT LIST(dept) OVER () FROM t",
            "SELECT ARRAY_AGG(dept) OVER () FROM t",
            "SELECT JSON_GROUP_ARRAY(dept) OVER () FROM t",
            "SELECT HISTOGRAM(dept) OVER () FROM t",
            "SELECT BITSTRING_AGG(dept) OVER () FROM t",
            "SELECT SYSTEM.MAIN.STRING_AGG(dept, ',') OVER () FROM t",
            "SELECT SYSTEM.MAIN.SUM(TRY_CAST(amount AS DOUBLE)) OVER () FROM t",
            "SELECT NTH_VALUE(dept, 1) OVER (ORDER BY dept) FROM t",
            "SELECT PERCENT_RANK() OVER (ORDER BY dept) FROM t",
            "SELECT CUME_DIST() OVER (ORDER BY dept) FROM t",
            # Exceeds SQL_MAX_WINDOW_EXPRS (default 8 -> 9 window expressions blocked).
            (
                "SELECT "
                + ", ".join(f"ROW_NUMBER() OVER (ORDER BY dept) AS r{i}" for i in range(9))
                + " FROM t"
            ),
        ]
        for sql in blocked_window_queries:
            with self.assertRaises(worker.RequestError, msg=f"window sandbox must block: {sql}") as ctx:
                worker._run_sql({**self.target, "sql": sql})
            self.assertEqual(ctx.exception.status, 400, sql)
        for stale_window_fn in ("nth_value", "percent_rank", "cume_dist"):
            self.assertNotIn(stale_window_fn, worker.SQL_ALLOWED_FUNCS)
            self.assertNotIn(stale_window_fn, worker.SQL_ALLOWED_WINDOW_FUNCS)

        # 2. Allowlisted window functions (within cap) execute cleanly against real DuckDB.
        allowed_res = worker._run_sql({
            **self.target,
            "sql": (
                "SELECT dept, "
                "ROW_NUMBER() OVER (PARTITION BY dept ORDER BY TRY_CAST(amount AS DOUBLE)) AS rn, "
                "RANK() OVER (PARTITION BY dept ORDER BY TRY_CAST(amount AS DOUBLE)) AS rk, "
                "DENSE_RANK() OVER (ORDER BY dept) AS drk, "
                "SUM(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS dept_sum, "
                "AVG(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS dept_avg, "
                "MIN(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS dept_min, "
                "MAX(TRY_CAST(amount AS DOUBLE)) OVER (PARTITION BY dept) AS dept_max, "
                "COUNT(*) OVER (PARTITION BY dept) AS dept_cnt "
                "FROM t ORDER BY dept, rn"
            ),
        })
        self.assertEqual(len(allowed_res["rows"]), 3)
        self.assertEqual(allowed_res["rows"][0][:2], ["Eng", 1])
        self.assertEqual(allowed_res["rows"][0][4], 300.0)

        lead_lag_res = worker._run_sql({
            **self.target,
            "sql": (
                "SELECT dept, "
                "NTILE(2) OVER (ORDER BY dept) AS bucket, "
                "LAG(dept) OVER (ORDER BY dept) AS prev_dept, "
                "LEAD(dept) OVER (ORDER BY dept) AS next_dept, "
                "FIRST_VALUE(dept) OVER (ORDER BY dept) AS first_dept, "
                "LAST_VALUE(dept) OVER (ORDER BY dept) AS last_dept "
                "FROM t ORDER BY dept LIMIT 1"
            ),
        })
        self.assertEqual(len(lead_lag_res["rows"]), 1)

        # 3. CONCAT_WS separator accounting catches CONCAT_WS(a, a, a) and variants.
        for bad_concat_ws in (
            "SELECT CONCAT_WS(dept, dept, dept) FROM t",
            "SELECT CONCAT_WS(dept, lower(dept), upper(dept)) FROM t",
            "SELECT CONCAT_WS(dept, dept, amount, 'z') FROM t",
        ):
            with self.assertRaises(worker.RequestError, msg=f"concat_ws must block: {bad_concat_ws}") as ctx:
                worker._run_sql({**self.target, "sql": bad_concat_ws})
            self.assertEqual(ctx.exception.status, 400, bad_concat_ws)

        ok_concat_ws = worker._run_sql({
            **self.target,
            "sql": "SELECT CONCAT_WS(',', dept, amount) FROM t ORDER BY dept, amount LIMIT 1",
        })
        self.assertEqual(ok_concat_ws["rows"], [["Eng,100"]])

        # 4. AWS Workload Identity env vars ignore lingering static MINIO_ROOT_USER / S3_ACCESS_KEY
        #    unless S3_USE_WORKLOAD_IDENTITY is explicitly set to false.
        for wi_var, wi_val in (
            ("AWS_WEB_IDENTITY_TOKEN_FILE", "/var/run/secrets/eks.amazonaws.com/serviceaccount/token"),
            ("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "/v2/credentials/abc"),
            ("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://169.254.170.2/v2/creds"),
        ):
            kw = worker._build_s3_kwargs({
                "APP_ENV": "production",
                wi_var: wi_val,
                "MINIO_ROOT_USER": "stale-minio-user",
                "MINIO_ROOT_PASSWORD": "stale-minio-password",
                "S3_ACCESS_KEY": "stale-static-key",
                "S3_SECRET_KEY": "stale-static-secret",
                "AWS_REGION": "us-east-1",
            })
            self.assertNotIn("access_key", kw, wi_var)
            self.assertNotIn("secret_key", kw, wi_var)

            # Explicit S3_USE_WORKLOAD_IDENTITY=false opts out and keeps static keys.
            kw_optout = worker._build_s3_kwargs({
                "APP_ENV": "production",
                wi_var: wi_val,
                "S3_USE_WORKLOAD_IDENTITY": "false",
                "S3_ACCESS_KEY": "explicit-key",
                "S3_SECRET_KEY": "explicit-secret",
                "S3_ENDPOINT": "minio.internal:9000",
            })
            self.assertEqual(kw_optout["access_key"], "explicit-key", wi_var)
            self.assertEqual(kw_optout["secret_key"], "explicit-secret", wi_var)


class SqlAstModuleTests(unittest.TestCase):
    def test_sql_ast_has_no_runtime_framework_or_storage_coupling(self):
        import ast as py_ast

        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "sql_ast.py")
        with open(path, "r", encoding="utf-8") as fh:
            tree = py_ast.parse(fh.read(), filename=path)

        imported = set()
        for node in py_ast.walk(tree):
            if isinstance(node, py_ast.Import):
                for alias in node.names:
                    imported.add(alias.name.split(".")[0])
            elif isinstance(node, py_ast.ImportFrom) and node.module:
                imported.add(node.module.split(".")[0])

        for forbidden in ("fastapi", "starlette", "duckdb", "pyarrow", "uvicorn"):
            self.assertNotIn(forbidden, imported)

    def test_sql_ast_standalone_validation_limits_and_main_reexports(self):
        import json as _json
        import sys as _sys
        import duckdb as _duckdb

        tablehouse_dir = os.path.dirname(os.path.abspath(__file__))
        if tablehouse_dir not in _sys.path:
            _sys.path.insert(0, tablehouse_dir)
        import sql_ast

        self.assertEqual(sql_ast.validate_sql_text("  SELECT 1  "), "SELECT 1")
        with self.assertRaises(sql_ast.SQLValidationError) as empty_ctx:
            sql_ast.validate_sql_text("   ")
        self.assertEqual(empty_ctx.exception.status, 400)

        with self.assertRaises(sql_ast.SQLValidationError) as len_ctx:
            sql_ast.validate_sql_text("SELECT 1", max_length=3)
        self.assertEqual(len_ctx.exception.status, 400)

        sql_ast.validate_select_leading_keyword("-- comment\nSELECT 1")
        with self.assertRaises(sql_ast.SQLValidationError):
            sql_ast.validate_select_leading_keyword("PRAGMA version")

        conn = _duckdb.connect()
        try:
            def parse_ast(sql):
                return _json.loads(
                    conn.execute("SELECT json_serialize_sql(CAST(? AS VARCHAR))", [sql]).fetchone()[0]
                )

            ok_ast = parse_ast("SELECT dept, ROW_NUMBER() OVER (ORDER BY dept) AS rn FROM t")
            sql_ast.validate_sql_ast(ok_ast, base_columns={"dept"})

            # Custom SQLSandboxLimits override works purely without mutating module globals.
            two_win_ast = parse_ast(
                "SELECT ROW_NUMBER() OVER (ORDER BY dept) AS r1, RANK() OVER (ORDER BY dept) AS r2 FROM t"
            )
            sql_ast.validate_sql_ast(two_win_ast, base_columns={"dept"})
            with self.assertRaises(sql_ast.SQLValidationError) as win_ctx:
                sql_ast.validate_sql_ast(
                    two_win_ast,
                    base_columns={"dept"},
                    limits=sql_ast.SQLSandboxLimits(max_window_exprs=1),
                )
            self.assertEqual(win_ctx.exception.status, 400)

            bad_ast = parse_ast("SELECT STRING_AGG(dept, ',') OVER () FROM t")
            with self.assertRaises(sql_ast.SQLValidationError) as agg_ctx:
                sql_ast.validate_sql_ast(bad_ast, base_columns={"dept"})
            self.assertEqual(agg_ctx.exception.status, 400)
        finally:
            conn.close()

        # Verify main.py re-exports remain backward-compatible and translate errors to RequestError.
        with tempfile.TemporaryDirectory() as tmpdir:
            worker = load_tablehouse(tmpdir)
            self.assertIs(worker.SQL_ALLOWED_FUNCS, sql_ast.SQL_ALLOWED_FUNCS)
            self.assertIs(worker.SQL_ALLOWED_WINDOW_FUNCS, sql_ast.SQL_ALLOWED_WINDOW_FUNCS)
            self.assertEqual(worker.SQL_MAX_WINDOW_EXPRS, sql_ast.SQL_MAX_WINDOW_EXPRS)
            self.assertEqual(worker.SQL_MAX_LENGTH, sql_ast.SQL_MAX_LENGTH)
            self.assertIs(worker.LEADING_COMMENTS, sql_ast.LEADING_COMMENTS)
            self.assertIs(worker.SELECT_STATEMENT, sql_ast.SELECT_STATEMENT)
            with self.assertRaises(worker.RequestError) as req_ctx:
                worker._validate_sql_ast({"statements": []})
            self.assertEqual(req_ctx.exception.status, 400)


if __name__ == "__main__":
    unittest.main()
