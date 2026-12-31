"""Subprocess isolation for untrusted native C++ workers (PDFium & RapidOCR).

Runs native C++ bindings (pypdfium2 / RapidOCR ONNX Runtime) inside a warm,
bounded-lifetime pool of `multiprocessing` ``spawn`` child processes hardened
with OS ``resource.setrlimit`` memory/CPU/fsize caps, hard per-call timeouts,
and bounded IPC payload sizes. A C++ crash (SIGSEGV / OOM-kill / abort), hang,
or error immediately recycles only that child process without bringing down the
gRPC server, while healthy pages reuse warm Python/ONNX state up to
``MAX_TASKS_PER_WORKER`` calls.
"""

import atexit
import io
import json
import multiprocessing
import os
import tempfile
import threading
import time

try:
    import resource
except ImportError:  # pragma: no cover - non-Unix platforms (Windows)
    resource = None

TERMINATE_GRACE_SECONDS = 0.5
IPC_CHUNK_BYTES = 32 * 1024
DEFAULT_MAX_IPC_BYTES = 8 * 1024 * 1024
INLINE_OCR_BYTES_LIMIT = 64 * 1024
_DEFAULT_WORKER_TIMEOUT_SECONDS = 30.0
_MAX_HEADER_BYTES = 64 * 1024

DEFAULT_MAX_TASKS_PER_WORKER = 25
DEFAULT_WORKER_POOL_SIZE = 2
DEFAULT_WORKER_MAX_MEMORY_MB = 4096
DEFAULT_WORKER_MAX_CPU_SECONDS = 600
DEFAULT_WORKER_SOFT_CPU_RATIO = 0.8
DEFAULT_WORKER_MAX_FSIZE_MB = 64

_PROXY_ENV_KEYS = (
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
)

# Process-local RapidOCR cache living inside each warm child worker so ONNX
# weights are loaded once per child lifetime rather than on every page.
_CHILD_RAPIDOCR_ENGINE = None


def _env_int(name, default):
    raw = os.getenv(name, "").strip()
    if not raw:
        return default
    try:
        return int(raw)
    except ValueError:
        return default


def is_native_isolation_enabled():
    """Return True unless DOCREADER_ISOLATE_NATIVE_WORKERS is explicitly disabled."""
    raw = os.getenv("DOCREADER_ISOLATE_NATIVE_WORKERS")
    if raw is None or not raw.strip():
        return True
    return raw.strip().lower() not in ("0", "false", "no", "off")


def default_worker_timeout_seconds():
    """Return the per-call timeout for isolated native C++ child workers."""
    raw = os.getenv("DOCREADER_NATIVE_WORKER_TIMEOUT_SECONDS", "").strip()
    if raw:
        try:
            value = float(raw)
            if value > 0:
                return value
        except ValueError:
            pass
    return _DEFAULT_WORKER_TIMEOUT_SECONDS


def max_tasks_per_worker():
    """Return the maximum number of tasks one warm child handles before recycle."""
    return max(1, _env_int("DOCREADER_NATIVE_WORKER_MAX_TASKS", DEFAULT_MAX_TASKS_PER_WORKER))


def worker_pool_size():
    """Return the maximum number of concurrent isolated native child workers."""
    return max(1, _env_int("DOCREADER_NATIVE_WORKER_POOL_SIZE", DEFAULT_WORKER_POOL_SIZE))


def configured_worker_rlimits(max_tasks=None):
    """Return (max_mem_bytes, max_cpu_seconds, max_fsize_bytes) from env.

    A zero or negative value for a limit disables that specific rlimit.
    When ``DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS`` is not explicitly set,
    ``RLIMIT_CPU`` is scaled to cover the warm worker's multi-task lifetime.
    """
    mem_mb = _env_int("DOCREADER_NATIVE_WORKER_MAX_MEMORY_MB", DEFAULT_WORKER_MAX_MEMORY_MB)
    tasks = max(1, int(max_tasks)) if max_tasks is not None else max_tasks_per_worker()
    raw_cpu = os.getenv("DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS", "").strip()
    if raw_cpu:
        cpu_sec = _env_int("DOCREADER_NATIVE_WORKER_MAX_CPU_SECONDS", DEFAULT_WORKER_MAX_CPU_SECONDS)
    else:
        cpu_sec = max(DEFAULT_WORKER_MAX_CPU_SECONDS, tasks * 30)
    fsize_mb = _env_int("DOCREADER_NATIVE_WORKER_MAX_FSIZE_MB", DEFAULT_WORKER_MAX_FSIZE_MB)
    return (
        mem_mb * 1024 * 1024 if mem_mb > 0 else 0,
        cpu_sec if cpu_sec > 0 else 0,
        fsize_mb * 1024 * 1024 if fsize_mb > 0 else 0,
    )


def _worker_soft_cpu_limit(max_cpu_seconds):
    """Return soft per-worker process CPU budget for clean between-task recycling."""
    raw = os.getenv("DOCREADER_NATIVE_WORKER_SOFT_CPU_SECONDS", "").strip()
    if raw:
        try:
            value = float(raw)
            return value if value > 0 else 0.0
        except ValueError:
            pass
    if max_cpu_seconds and max_cpu_seconds > 0:
        return float(max_cpu_seconds) * DEFAULT_WORKER_SOFT_CPU_RATIO
    return 0.0


def _extract_box_bounds(box):
    """Extract (x_min, y_min, y_center, height) from a RapidOCR polygon box, or None."""
    if not isinstance(box, (list, tuple)) or not box:
        return None
    xs = []
    ys = []
    for pt in box:
        if isinstance(pt, (list, tuple)) and len(pt) >= 2:
            try:
                xs.append(float(pt[0]))
                ys.append(float(pt[1]))
            except (TypeError, ValueError):
                continue
    if not xs or not ys:
        return None
    x_min = min(xs)
    y_min = min(ys)
    y_max = max(ys)
    return x_min, y_min, (y_min + y_max) / 2.0, max(0.0, y_max - y_min)


def sort_rapidocr_lines(result):
    """Sort RapidOCR text entries top-to-bottom, left-to-right using box coordinates."""
    positioned = []
    unpositioned = []
    for idx, item in enumerate(result):
        if not isinstance(item, (list, tuple)) or len(item) < 2 or not isinstance(item[1], str):
            continue
        text = item[1].strip()
        if not text:
            continue
        bounds = _extract_box_bounds(item[0])
        if bounds is None:
            unpositioned.append((idx, text))
        else:
            x_min, y_min, y_center, height = bounds
            positioned.append((y_center, x_min, y_min, height, idx, text))

    if not positioned:
        return [text for _, text in unpositioned]

    positioned.sort(key=lambda entry: (entry[0], entry[1], entry[4]))
    line_groups = []
    for entry in positioned:
        y_center, x_min, y_min, height, idx, text = entry
        if not line_groups:
            line_groups.append([y_center, height, [entry]])
            continue
        group_y, group_h, items = line_groups[-1]
        tol = 0.5 * max(group_h, height)
        if abs(y_center - group_y) <= tol:
            items.append(entry)
            count = len(items)
            line_groups[-1][0] = ((group_y * (count - 1)) + y_center) / float(count)
            line_groups[-1][1] = max(group_h, height)
        else:
            line_groups.append([y_center, height, [entry]])

    ordered = []
    for _, _, items in line_groups:
        items.sort(key=lambda entry: (entry[1], entry[2], entry[4]))
        ordered.extend(entry[5] for entry in items)
    ordered.extend(text for _, text in unpositioned)
    return ordered


def _harden_child_env():
    os.environ["OMP_THREAD_LIMIT"] = "1"
    os.environ["OMP_NUM_THREADS"] = "1"
    os.environ["OPENBLAS_NUM_THREADS"] = "1"
    os.environ["MKL_NUM_THREADS"] = "1"
    os.environ.setdefault("MALLOC_ARENA_MAX", "2")
    for key in _PROXY_ENV_KEYS:
        os.environ.pop(key, None)


def _apply_single_rlimit(limit_name, target_value):
    if resource is None or not target_value or target_value <= 0:
        return False
    limit_const = getattr(resource, limit_name, None)
    if limit_const is None:
        return False
    try:
        _, cur_hard = resource.getrlimit(limit_const)
        hard = int(target_value)
        if cur_hard != resource.RLIM_INFINITY and cur_hard >= 0:
            hard = min(hard, int(cur_hard))
        soft = hard
        resource.setrlimit(limit_const, (soft, hard))
        return True
    except (ValueError, OSError):
        return False


def _apply_child_rlimits(max_mem_bytes, max_cpu_seconds, max_fsize_bytes):
    """Apply OS-enforced memory, CPU, and file-size rlimits inside the child."""
    _apply_single_rlimit("RLIMIT_AS", max_mem_bytes)
    _apply_single_rlimit("RLIMIT_CPU", max_cpu_seconds)
    _apply_single_rlimit("RLIMIT_FSIZE", max_fsize_bytes)


def _send_error_frame(conn, error_type, message):
    frame = json.dumps(
        {"ok": False, "error_type": str(error_type), "message": str(message)[:500]},
        separators=(",", ":"),
    ).encode("utf-8")
    conn.send_bytes(frame)


def _execute_task_in_child(
    worker_fn,
    args,
    resp_conn,
    max_response_bytes,
    soft_cpu_limit=0.0,
    cpu_baseline=0.0,
):
    """Execute one task in the isolated child and stream header + bounded bytes."""
    try:
        meta, payload = worker_fn(*args)
        if payload is None:
            payload = b""
        if not isinstance(payload, (bytes, bytearray, memoryview)):
            raise TypeError("isolated worker payload must be bytes")
        raw = bytes(payload)
        if len(raw) > max_response_bytes:
            _send_error_frame(resp_conn, "ValueError", "page_too_large")
            return False, True
        elapsed_cpu = max(0.0, time.process_time() - float(cpu_baseline))
        should_recycle = bool(soft_cpu_limit > 0 and elapsed_cpu >= soft_cpu_limit)
        header = json.dumps(
            {"ok": True, "meta": meta or {}, "payload_len": len(raw), "recycle": should_recycle},
            separators=(",", ":"),
        ).encode("utf-8")
        resp_conn.send_bytes(header)
        for offset in range(0, len(raw), IPC_CHUNK_BYTES):
            resp_conn.send_bytes(raw[offset : offset + IPC_CHUNK_BYTES])
        return True, should_recycle
    except ValueError as exc:
        try:
            _send_error_frame(resp_conn, "ValueError", str(exc))
        except OSError:
            pass
        return False, True
    except TimeoutError as exc:
        try:
            _send_error_frame(resp_conn, "TimeoutError", str(exc))
        except OSError:
            pass
        return False, True
    except Exception as exc:  # noqa: BLE001
        try:
            _send_error_frame(resp_conn, type(exc).__name__, str(exc))
        except OSError:
            pass
        return False, True


def _warm_worker_loop(req_conn, resp_conn, max_tasks, rlimits):
    """Warm isolated child loop: serves up to max_tasks then exits cleanly."""
    _harden_child_env()
    _apply_child_rlimits(*rlimits)
    max_cpu_seconds = rlimits[1] if len(rlimits) > 1 else 0
    soft_cpu_limit = _worker_soft_cpu_limit(max_cpu_seconds)
    try:
        resp_conn.send_bytes(b"READY")
    except OSError:
        return
    # Measure task CPU relative to loop start so Python interpreter/module
    # import overhead never triggers a pre-task recycle before serving task #1.
    cpu_baseline = time.process_time()
    handled = 0
    try:
        while handled < max_tasks:
            if handled > 0 and soft_cpu_limit > 0 and (time.process_time() - cpu_baseline) >= soft_cpu_limit:
                break
            try:
                task = req_conn.recv()
            except (EOFError, OSError):
                break
            if task is None:
                break
            worker_fn, args, max_response_bytes = task
            handled += 1
            ok, should_recycle = _execute_task_in_child(
                worker_fn,
                args,
                resp_conn,
                max_response_bytes,
                soft_cpu_limit=soft_cpu_limit,
                cpu_baseline=cpu_baseline,
            )
            if not ok or should_recycle:
                # Recycle cleanly on any task error or soft CPU threshold so native
                # state never leaks and workers are not SIGKILLed mid-task.
                break
    finally:
        try:
            req_conn.close()
        except OSError:
            pass
        try:
            resp_conn.close()
        except OSError:
            pass


def _terminate_process(proc, grace_seconds=TERMINATE_GRACE_SECONDS, close=False):
    """Cleanly terminate -> grace wait -> kill -> join an isolated child."""
    if proc is None:
        return None
    exitcode = None
    try:
        if proc.is_alive():
            proc.terminate()
            proc.join(timeout=max(0.05, float(grace_seconds)))
            if proc.is_alive():
                proc.kill()
                proc.join(timeout=2.0)
        elif proc.pid is not None:
            proc.join(timeout=0.5)
        exitcode = proc.exitcode
    except Exception:  # noqa: BLE001
        pass
    finally:
        if close:
            try:
                proc.close()
            except Exception:  # noqa: BLE001
                pass
    return exitcode


class _WarmWorker:
    """Single bounded-lifetime spawn child worker communicating over pipes."""

    def __init__(self, max_tasks, rlimits):
        self.max_tasks = int(max_tasks)
        self.rlimits = tuple(rlimits)
        self.tasks_run = 0
        self._closed = False
        ctx = multiprocessing.get_context("spawn")
        req_recv, req_send = ctx.Pipe(duplex=False)
        resp_recv, resp_send = ctx.Pipe(duplex=False)
        self._req_send = req_send
        self._resp_recv = resp_recv
        self._proc = ctx.Process(
            target=_warm_worker_loop,
            args=(req_recv, resp_send, self.max_tasks, self.rlimits),
            daemon=True,
        )
        try:
            self._proc.start()
        except Exception:
            for conn in (req_recv, req_send, resp_recv, resp_send):
                try:
                    conn.close()
                except OSError:
                    pass
            try:
                self._proc.close()
            except Exception:  # noqa: BLE001
                pass
            self._closed = True
            raise
        finally:
            try:
                req_recv.close()
            except OSError:
                pass
            try:
                resp_send.close()
            except OSError:
                pass
        # Wait for the freshly spawned child interpreter to finish bootstrap
        # before starting per-task timeout countdowns.
        ready_deadline = time.monotonic() + 10.0
        ready = False
        while time.monotonic() < ready_deadline:
            if self._resp_recv.poll(0.05):
                try:
                    token = self._resp_recv.recv_bytes(64)
                    if token == b"READY":
                        ready = True
                except (EOFError, OSError):
                    pass
                break
            if not self._proc.is_alive():
                break
        if not ready:
            exitcode = _terminate_process(self._proc, grace_seconds=TERMINATE_GRACE_SECONDS, close=False)
            self.close(grace_seconds=TERMINATE_GRACE_SECONDS, graceful=False)
            raise RuntimeError(f"isolated native worker failed to start (exitcode={exitcode})")

    def is_reusable(self, expected_max_tasks, expected_rlimits):
        return (
            not self._closed
            and self.tasks_run < self.max_tasks
            and self.max_tasks == expected_max_tasks
            and self.rlimits == expected_rlimits
            and self._proc.is_alive()
        )

    def execute(self, worker_fn, args, *, timeout_sec, max_response_bytes, grace_seconds):
        deadline = time.monotonic() + timeout_sec

        def _recv_frame(frame_max):
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("isolated native worker timed out")
                wait = min(0.05, remaining)
                if self._resp_recv.poll(wait):
                    try:
                        return self._resp_recv.recv_bytes(frame_max)
                    except EOFError:
                        return None
                    except OSError as exc:
                        raise RuntimeError(
                            f"isolated native worker IPC limit exceeded: {exc}"
                        ) from exc
                if not self._proc.is_alive():
                    if self._resp_recv.poll(0):
                        try:
                            return self._resp_recv.recv_bytes(frame_max)
                        except EOFError:
                            return None
                        except OSError as exc:
                            raise RuntimeError(
                                f"isolated native worker IPC limit exceeded: {exc}"
                            ) from exc
                    return None

        try:
            self._req_send.send((worker_fn, tuple(args), max_response_bytes))
        except (BrokenPipeError, EOFError, OSError) as exc:
            exitcode = _terminate_process(self._proc, grace_seconds=grace_seconds, close=False)
            self.close(grace_seconds=grace_seconds, graceful=False)
            raise RuntimeError(
                f"isolated native worker crashed (exitcode={exitcode})"
            ) from exc

        header_raw = _recv_frame(_MAX_HEADER_BYTES)
        if header_raw is None:
            exitcode = _terminate_process(self._proc, grace_seconds=grace_seconds, close=False)
            self.close(grace_seconds=grace_seconds, graceful=False)
            raise RuntimeError(f"isolated native worker crashed (exitcode={exitcode})")

        try:
            header = json.loads(header_raw.decode("utf-8"))
        except Exception as exc:  # noqa: BLE001
            self.close(grace_seconds=grace_seconds, graceful=False)
            raise RuntimeError(f"isolated native worker malformed IPC header: {exc}") from exc

        if not header.get("ok"):
            self.close(grace_seconds=grace_seconds, graceful=True)
            err_type = header.get("error_type", "RuntimeError")
            msg = header.get("message", "isolated native worker error")
            if err_type == "ValueError":
                raise ValueError(msg)
            if err_type == "TimeoutError":
                raise TimeoutError(msg)
            raise RuntimeError(msg)

        payload_len = int(header.get("payload_len", 0))
        if payload_len < 0 or payload_len > max_response_bytes:
            self.close(grace_seconds=grace_seconds, graceful=False)
            raise RuntimeError(
                f"isolated native worker IPC payload exceeded limit ({payload_len} > {max_response_bytes})"
            )

        chunks = []
        received = 0
        chunk_cap = IPC_CHUNK_BYTES + 1024
        while received < payload_len:
            chunk = _recv_frame(chunk_cap)
            if chunk is None:
                exitcode = _terminate_process(self._proc, grace_seconds=grace_seconds, close=False)
                self.close(grace_seconds=grace_seconds, graceful=False)
                raise RuntimeError(f"isolated native worker crashed (exitcode={exitcode})")
            received += len(chunk)
            if received > payload_len or received > max_response_bytes:
                self.close(grace_seconds=grace_seconds, graceful=False)
                raise RuntimeError("isolated native worker IPC payload exceeded limit")
            chunks.append(chunk)

        self.tasks_run += 1
        if self.tasks_run >= self.max_tasks or header.get("recycle"):
            self.close(grace_seconds=grace_seconds, graceful=True)

        return header.get("meta") or {}, b"".join(chunks)

    def close(self, grace_seconds=TERMINATE_GRACE_SECONDS, graceful=True):
        if self._closed:
            return
        self._closed = True
        if graceful and self._proc.is_alive():
            try:
                self._req_send.send(None)
            except (BrokenPipeError, EOFError, OSError):
                pass
        try:
            self._req_send.close()
        except OSError:
            pass
        try:
            self._resp_recv.close()
        except OSError:
            pass
        if graceful and self._proc.is_alive():
            self._proc.join(timeout=min(0.5, max(0.05, float(grace_seconds))))
        _terminate_process(self._proc, grace_seconds=grace_seconds, close=True)


class _WarmWorkerPool:
    """Thread-safe bounded pool of warm isolated child processes."""

    def __init__(self, size):
        self._size = max(1, int(size))
        self._lock = threading.Lock()
        self._slots = threading.BoundedSemaphore(self._size)
        self._idle = []

    def run(self, worker_fn, args, *, timeout_sec, max_response_bytes, grace_seconds):
        if not self._slots.acquire(timeout=timeout_sec):
            raise TimeoutError("isolated native worker pool busy")
        worker = None
        keep_worker = False
        try:
            limit_tasks = max_tasks_per_worker()
            rlimits = configured_worker_rlimits(limit_tasks)
            worker = self._checkout(limit_tasks, rlimits, grace_seconds)
            meta, payload = worker.execute(
                worker_fn,
                args,
                timeout_sec=timeout_sec,
                max_response_bytes=max_response_bytes,
                grace_seconds=grace_seconds,
            )
            keep_worker = worker.is_reusable(limit_tasks, rlimits)
            return meta, payload
        finally:
            if worker is not None:
                if keep_worker:
                    with self._lock:
                        if len(self._idle) < self._size and not worker._closed:
                            self._idle.append(worker)
                            worker = None
                if worker is not None:
                    worker.close(grace_seconds=grace_seconds, graceful=False)
            self._slots.release()

    def _checkout(self, limit_tasks, rlimits, grace_seconds):
        stale = []
        chosen = None
        with self._lock:
            while self._idle:
                candidate = self._idle.pop()
                if candidate.is_reusable(limit_tasks, rlimits):
                    chosen = candidate
                    break
                stale.append(candidate)
        for dead in stale:
            dead.close(grace_seconds=grace_seconds, graceful=True)
        if chosen is not None:
            return chosen
        return _WarmWorker(limit_tasks, rlimits)

    def shutdown(self):
        with self._lock:
            workers = list(self._idle)
            self._idle.clear()
        for worker in workers:
            worker.close(graceful=True)


_POOL_LOCK = threading.Lock()
_POOL = None


def _get_worker_pool():
    global _POOL
    with _POOL_LOCK:
        if _POOL is None:
            _POOL = _WarmWorkerPool(worker_pool_size())
        return _POOL


def shutdown_worker_pool():
    """Terminate all idle warm isolated workers cleanly."""
    global _POOL
    with _POOL_LOCK:
        pool = _POOL
        _POOL = None
    if pool is not None:
        pool.shutdown()


atexit.register(shutdown_worker_pool)


def run_isolated(
    worker_fn,
    args=(),
    *,
    timeout_sec=None,
    max_response_bytes=DEFAULT_MAX_IPC_BYTES,
    grace_seconds=TERMINATE_GRACE_SECONDS,
):
    """Execute picklable ``worker_fn(*args)`` in a warm isolated child process.

    ``worker_fn`` must return ``(meta_dict, payload_bytes)``.
    Enforces OS rlimits, bounded per-call timeout (terminate -> grace -> kill ->
    join), bounded IPC payload size, and automatic recycling after
    ``MAX_TASKS_PER_WORKER`` tasks or on any crash/timeout/error.
    """
    effective_timeout = (
        default_worker_timeout_seconds()
        if timeout_sec is None
        else max(0.05, float(timeout_sec))
    )
    max_bytes = max(1024, int(max_response_bytes))
    pool = _get_worker_pool()
    return pool.run(
        worker_fn,
        args,
        timeout_sec=effective_timeout,
        max_response_bytes=max_bytes,
        grace_seconds=grace_seconds,
    )


def _is_pdfium_password_error(exc):
    return "password" in str(exc).lower()


def _op_render_pdf_page(pdf_path, page_index, dpi, max_edge, max_bytes, jpeg_qualities):
    """Render one 0-based PDF page directly from a disk path via pypdfium2."""
    import pypdfium2  # type: ignore
    from PIL import Image  # type: ignore

    Image.MAX_IMAGE_PIXELS = 40_000_000
    try:
        document = pypdfium2.PdfDocument(pdf_path)
    except Exception as exc:  # noqa: BLE001
        if _is_pdfium_password_error(exc):
            raise ValueError("encrypted_document") from exc
        raise
    page = None
    bitmap = None
    try:
        total_pages = len(document)
        if page_index < 0 or page_index >= total_pages:
            raise ValueError("page_out_of_range")
        page = document.get_page(page_index)
        width_points, height_points = page.get_size()
        scale = float(dpi) / 72.0
        longest = max(width_points, height_points) * scale
        if max_edge > 0 and longest > max_edge:
            scale *= float(max_edge) / longest
        bitmap = page.render(scale=scale)
        image = bitmap.to_pil().convert("RGB")
        width, height = image.size
        for quality in jpeg_qualities:
            buffer = io.BytesIO()
            image.save(buffer, format="JPEG", quality=int(quality), optimize=True)
            payload = buffer.getvalue()
            if len(payload) <= max_bytes:
                return {"width": width, "height": height, "total_pages": total_pages}, payload
        raise ValueError("page_too_large")
    finally:
        if bitmap is not None:
            bitmap.close()
        if page is not None:
            page.close()
        document.close()


def _op_inspect_pdf_page_count(pdf_path):
    """Inspect total PDF page count directly from a disk path via pypdfium2."""
    import pypdfium2  # type: ignore

    try:
        document = pypdfium2.PdfDocument(pdf_path)
    except Exception as exc:  # noqa: BLE001
        if _is_pdfium_password_error(exc):
            raise ValueError("encrypted_document") from exc
        raise
    try:
        return {"page_count": len(document)}, b""
    finally:
        document.close()


def _op_rapidocr_recognize(mode, data_or_path):
    """Run RapidOCR ONNX inference inside the warm child and return sorted UTF-8 text."""
    global _CHILD_RAPIDOCR_ENGINE
    if _CHILD_RAPIDOCR_ENGINE is None:
        from rapidocr_onnxruntime import RapidOCR  # type: ignore

        try:
            _CHILD_RAPIDOCR_ENGINE = RapidOCR(
                intra_op_num_threads=1,
                inter_op_num_threads=1,
            )
        except TypeError:
            _CHILD_RAPIDOCR_ENGINE = RapidOCR()

    if mode == "path":
        with open(data_or_path, "rb") as handle:
            payload = handle.read()
    else:
        payload = data_or_path
    result, _ = _CHILD_RAPIDOCR_ENGINE(payload)
    if not result:
        return {"line_count": 0}, b""
    lines = sort_rapidocr_lines(result)
    text = "\n".join(lines).strip()
    return {"line_count": len(lines)}, text.encode("utf-8")


def render_pdf_page_from_path(
    pdf_path,
    page_index,
    *,
    dpi=170,
    max_edge=1600,
    max_bytes=1536 * 1024,
    jpeg_qualities=(80, 65, 50),
    timeout_sec=None,
):
    """Render one 0-based PDF page from disk, isolating PDFium when enabled."""
    path_str = os.fspath(pdf_path)
    op_args = (
        path_str,
        int(page_index),
        int(dpi),
        int(max_edge),
        int(max_bytes),
        tuple(int(q) for q in jpeg_qualities),
    )
    if is_native_isolation_enabled():
        meta, jpeg = run_isolated(
            _op_render_pdf_page,
            op_args,
            timeout_sec=timeout_sec,
            max_response_bytes=max(int(max_bytes) + 64 * 1024, 2 * 1024 * 1024),
        )
    else:
        meta, jpeg = _op_render_pdf_page(*op_args)
    return jpeg, int(meta["width"]), int(meta["height"])


def inspect_pdf_page_count_from_path(pdf_path, *, timeout_sec=None):
    """Inspect PDF page count from disk, isolating PDFium when enabled."""
    path_str = os.fspath(pdf_path)
    if is_native_isolation_enabled():
        meta, _ = run_isolated(
            _op_inspect_pdf_page_count,
            (path_str,),
            timeout_sec=timeout_sec,
            max_response_bytes=64 * 1024,
        )
    else:
        meta, _ = _op_inspect_pdf_page_count(path_str)
    return int(meta["page_count"])


def _write_temp_ipc_bytes(payload, spool_dir=None):
    target_dir = spool_dir if (spool_dir and os.path.isdir(spool_dir)) else None
    fd, tmp_path = tempfile.mkstemp(prefix="docreader-ipc-", suffix=".bin", dir=target_dir)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(payload)
        return tmp_path
    except Exception:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
        raise


def rapidocr_recognize_bytes(
    png_bytes,
    *,
    timeout_sec=None,
    spool_dir=None,
    max_response_bytes=4 * 1024 * 1024,
):
    """Run RapidOCR on normalized image bytes, isolating ONNX Runtime when enabled."""
    raw = bytes(png_bytes)
    if not is_native_isolation_enabled():
        _, text_bytes = _op_rapidocr_recognize("bytes", raw)
        return text_bytes.decode("utf-8")

    tmp_path = ""
    try:
        if len(raw) > INLINE_OCR_BYTES_LIMIT:
            try:
                tmp_path = _write_temp_ipc_bytes(raw, spool_dir=spool_dir)
                op_args = ("path", tmp_path)
            except OSError:
                op_args = ("bytes", raw)
        else:
            op_args = ("bytes", raw)

        _, text_bytes = run_isolated(
            _op_rapidocr_recognize,
            op_args,
            timeout_sec=timeout_sec,
            max_response_bytes=max_response_bytes,
        )
        return text_bytes.decode("utf-8")
    finally:
        if tmp_path:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass
