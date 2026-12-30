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

            # 3. Truncated result triggers exact count(*) (2 queries total, still down from 3).
            trunc = worker._run_sql({
                **self.target,
                "sql": "SELECT name FROM t ORDER BY name ASC -- keep order",
                "limit": 2,
            })
            self.assertEqual(trunc["rows"], [["a"], ["b"]])
            self.assertEqual(trunc["rowCount"], 3)
            self.assertEqual(trunc["returnedRows"], 2)
            self.assertTrue(trunc["truncated"])
            self.assertEqual(exec_counts[-1], 2)

            # 4. Preview mode returns schema + count with no rows.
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
            self.assertEqual(exec_counts[-1], 2)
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

        # 1. Shared-secret bearer auth protects non-(GET /healthz) routes when configured.
        worker.AUTH_TOKEN = "super-secret-token"
        try:
            st_h, _, _ = asyncio.run(asgi_request("GET", "/healthz"))
            self.assertEqual(st_h, 200)

            # POST /healthz must NOT bypass bearer auth.
            st_post_h, _, hdrs_post_h = asyncio.run(asgi_request("POST", "/healthz"))
            self.assertEqual(st_post_h, 401)
            self.assertEqual(hdrs_post_h.get("www-authenticate"), "Bearer")

            st_noauth, _, hdrs_noauth = asyncio.run(asgi_request("GET", "/readyz"))
            self.assertEqual(st_noauth, 401)
            self.assertEqual(hdrs_noauth.get("www-authenticate"), "Bearer")

            st_wrong, _, _ = asyncio.run(asgi_request("GET", "/readyz", headers={"Authorization": "Bearer wrong"}))
            self.assertEqual(st_wrong, 401)

            # Non-ASCII Bearer token must return 401 (never 500 TypeError from hmac.compare_digest(str, str)).
            st_nonascii, _, hdrs_nonascii = asyncio.run(
                asgi_request("GET", "/readyz", headers={"Authorization": "Bearer 令牌-non-ascii"})
            )
            self.assertEqual(st_nonascii, 401)
            self.assertEqual(hdrs_nonascii.get("www-authenticate"), "Bearer")

            st_ok, _, _ = asyncio.run(asgi_request("GET", "/readyz", headers={"Authorization": "Bearer super-secret-token"}))
            self.assertEqual(st_ok, 200)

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


if __name__ == "__main__":
    unittest.main()
