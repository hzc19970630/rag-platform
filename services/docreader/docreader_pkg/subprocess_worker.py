"""Subprocess isolation for untrusted native C++ workers (PDFium & RapidOCR).

Runs native C++ bindings (pypdfium2 / RapidOCR ONNX Runtime) inside a clean
`multiprocessing` ``spawn`` child process bounded by a hard timeout and bounded
IPC payload size. A C++ crash (SIGSEGV / OOM-kill / abort) or infinite hang in
PDFium or ONNX Runtime terminates only the ephemeral child process without
bringing down the gRPC server or leaking threads/locks.
"""

import io
import json
import multiprocessing
import os
import tempfile
import time

TERMINATE_GRACE_SECONDS = 0.5
IPC_CHUNK_BYTES = 32 * 1024
DEFAULT_MAX_IPC_BYTES = 8 * 1024 * 1024
INLINE_OCR_BYTES_LIMIT = 64 * 1024
_DEFAULT_WORKER_TIMEOUT_SECONDS = 30.0
_MAX_HEADER_BYTES = 64 * 1024
_PROXY_ENV_KEYS = (
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
)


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
    for key in _PROXY_ENV_KEYS:
        os.environ.pop(key, None)


def _send_error_frame(conn, error_type, message):
    frame = json.dumps(
        {"ok": False, "error_type": str(error_type), "message": str(message)[:500]},
        separators=(",", ":"),
    ).encode("utf-8")
    conn.send_bytes(frame)


def _worker_bootstrap(worker_fn, args, child_conn, max_response_bytes):
    """Child process entrypoint: execute worker_fn and stream bounded response."""
    _harden_child_env()
    try:
        meta, payload = worker_fn(*args)
        if payload is None:
            payload = b""
        if not isinstance(payload, (bytes, bytearray, memoryview)):
            raise TypeError("isolated worker payload must be bytes")
        raw = bytes(payload)
        if len(raw) > max_response_bytes:
            _send_error_frame(child_conn, "ValueError", "page_too_large")
            return
        header = json.dumps(
            {"ok": True, "meta": meta or {}, "payload_len": len(raw)},
            separators=(",", ":"),
        ).encode("utf-8")
        child_conn.send_bytes(header)
        for offset in range(0, len(raw), IPC_CHUNK_BYTES):
            child_conn.send_bytes(raw[offset : offset + IPC_CHUNK_BYTES])
    except ValueError as exc:
        try:
            _send_error_frame(child_conn, "ValueError", str(exc))
        except OSError:
            pass
    except TimeoutError as exc:
        try:
            _send_error_frame(child_conn, "TimeoutError", str(exc))
        except OSError:
            pass
    except Exception as exc:  # noqa: BLE001
        try:
            _send_error_frame(child_conn, type(exc).__name__, str(exc))
        except OSError:
            pass
    finally:
        try:
            child_conn.close()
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


def run_isolated(
    worker_fn,
    args=(),
    *,
    timeout_sec=None,
    max_response_bytes=DEFAULT_MAX_IPC_BYTES,
    grace_seconds=TERMINATE_GRACE_SECONDS,
):
    """Execute picklable ``worker_fn(*args)`` in a spawned child process.

    ``worker_fn`` must return ``(meta_dict, payload_bytes)``.
    Enforces bounded timeout (terminate -> 0.5s grace -> kill -> join) and
    bounded IPC payload size, converting child crashes into ``RuntimeError``.
    """
    effective_timeout = (
        default_worker_timeout_seconds()
        if timeout_sec is None
        else max(0.05, float(timeout_sec))
    )
    max_bytes = max(1024, int(max_response_bytes))
    ctx = multiprocessing.get_context("spawn")
    parent_conn, child_conn = ctx.Pipe(duplex=False)
    proc = ctx.Process(
        target=_worker_bootstrap,
        args=(worker_fn, tuple(args), child_conn, max_bytes),
        daemon=True,
    )
    started = False
    try:
        try:
            proc.start()
            started = True
        finally:
            try:
                child_conn.close()
            except OSError:
                pass

        deadline = time.monotonic() + effective_timeout

        def _recv_frame(frame_max):
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("isolated native worker timed out")
                wait = min(0.05, remaining)
                if parent_conn.poll(wait):
                    try:
                        return parent_conn.recv_bytes(frame_max)
                    except EOFError:
                        return None
                    except OSError as exc:
                        raise RuntimeError(
                            f"isolated native worker IPC limit exceeded: {exc}"
                        ) from exc
                if not proc.is_alive():
                    if parent_conn.poll(0):
                        try:
                            return parent_conn.recv_bytes(frame_max)
                        except EOFError:
                            return None
                        except OSError as exc:
                            raise RuntimeError(
                                f"isolated native worker IPC limit exceeded: {exc}"
                            ) from exc
                    return None

        header_raw = _recv_frame(_MAX_HEADER_BYTES)
        if header_raw is None:
            exitcode = _terminate_process(proc, grace_seconds=grace_seconds, close=False)
            raise RuntimeError(f"isolated native worker crashed (exitcode={exitcode})")

        try:
            header = json.loads(header_raw.decode("utf-8"))
        except Exception as exc:  # noqa: BLE001
            raise RuntimeError(f"isolated native worker malformed IPC header: {exc}") from exc

        if not header.get("ok"):
            proc.join(timeout=0.5)
            err_type = header.get("error_type", "RuntimeError")
            msg = header.get("message", "isolated native worker error")
            if err_type == "ValueError":
                raise ValueError(msg)
            if err_type == "TimeoutError":
                raise TimeoutError(msg)
            raise RuntimeError(msg)

        payload_len = int(header.get("payload_len", 0))
        if payload_len < 0 or payload_len > max_bytes:
            raise RuntimeError(
                f"isolated native worker IPC payload exceeded limit ({payload_len} > {max_bytes})"
            )

        chunks = []
        received = 0
        chunk_cap = IPC_CHUNK_BYTES + 1024
        while received < payload_len:
            chunk = _recv_frame(chunk_cap)
            if chunk is None:
                exitcode = _terminate_process(proc, grace_seconds=grace_seconds, close=False)
                raise RuntimeError(f"isolated native worker crashed (exitcode={exitcode})")
            received += len(chunk)
            if received > payload_len or received > max_bytes:
                raise RuntimeError("isolated native worker IPC payload exceeded limit")
            chunks.append(chunk)

        join_wait = max(0.1, min(1.0, deadline - time.monotonic()))
        proc.join(timeout=join_wait)
        if proc.is_alive():
            raise TimeoutError("isolated native worker timed out during exit")
        exitcode = proc.exitcode
        if exitcode not in (0, None):
            raise RuntimeError(f"isolated native worker crashed (exitcode={exitcode})")

        return header.get("meta") or {}, b"".join(chunks)
    finally:
        try:
            parent_conn.close()
        except OSError:
            pass
        if started:
            _terminate_process(proc, grace_seconds=grace_seconds, close=True)
        else:
            try:
                proc.close()
            except Exception:  # noqa: BLE001
                pass


def _op_render_pdf_page(pdf_path, page_index, dpi, max_edge, max_bytes, jpeg_qualities):
    """Render one 0-based PDF page directly from a disk path via pypdfium2."""
    import pypdfium2  # type: ignore
    from PIL import Image  # type: ignore

    Image.MAX_IMAGE_PIXELS = 40_000_000
    document = pypdfium2.PdfDocument(pdf_path)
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

    document = pypdfium2.PdfDocument(pdf_path)
    try:
        return {"page_count": len(document)}, b""
    finally:
        document.close()


def _op_rapidocr_recognize(mode, data_or_path):
    """Run RapidOCR ONNX inference inside the worker and return sorted UTF-8 text."""
    from rapidocr_onnxruntime import RapidOCR  # type: ignore

    if mode == "path":
        with open(data_or_path, "rb") as handle:
            payload = handle.read()
    else:
        payload = data_or_path
    engine = RapidOCR()
    result, _ = engine(payload)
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
