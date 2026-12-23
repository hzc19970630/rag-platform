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


if __name__ == "__main__":
    unittest.main()
