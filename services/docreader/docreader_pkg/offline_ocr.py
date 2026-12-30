"""Pluggable offline CPU OCR engines for pure-intranet environments (B42).

Runs strictly inside the read-only docreader sandbox without any network access
or runtime model downloads:
  - tesseract: Apache-2.0 Tesseract 5 binary with baked chi_sim + eng models
    invoked via stdin->stdout (zero temp files, OMP_THREAD_LIMIT=1).
  - rapidocr: Optional Apache-2.0 rapidocr-onnxruntime if installed at build time.
"""

import io
import os
import re
import shutil
import subprocess
import threading
import time

from .shared import (
    MIB,
    PIL_AVAILABLE,
    Image,
    _env_int,
    _image_mime,
    _open_flattened_pil_image,
)

DEFAULT_OFFLINE_LANGUAGES = os.getenv("OCR_OFFLINE_LANGUAGES", "chi_sim+eng").strip() or "chi_sim+eng"
MAX_OFFLINE_OCR_BYTES = _env_int("OCR_OFFLINE_MAX_IMAGE_BYTES", 10 * MIB)
OFFLINE_OCR_TIMEOUT_SEC = max(1, _env_int("OCR_OFFLINE_TIMEOUT_SECONDS", 30))
OFFLINE_OCR_CONCURRENCY = max(1, _env_int("OCR_OFFLINE_CONCURRENCY", 2))
OFFLINE_OCR_MAX_EDGE = max(512, _env_int("OCR_OFFLINE_MAX_EDGE", 2400))

_LANG_RE = re.compile(r"^[A-Za-z0-9_+]{1,64}$")
_OCR_SEMAPHORE = threading.BoundedSemaphore(OFFLINE_OCR_CONCURRENCY)
_RAPIDOCR_LOCK = threading.Lock()
_RAPIDOCR_INFER_LOCK = threading.Lock()
_RAPIDOCR_STALLED_LOCK = threading.Lock()
_RAPIDOCR_STALLED = 0
_RAPIDOCR_INSTANCE = None


def _rapidocr_stalled_delta(delta):
    global _RAPIDOCR_STALLED
    with _RAPIDOCR_STALLED_LOCK:
        _RAPIDOCR_STALLED = max(0, _RAPIDOCR_STALLED + delta)
        return _RAPIDOCR_STALLED


def _rapidocr_stalled_count():
    with _RAPIDOCR_STALLED_LOCK:
        return _RAPIDOCR_STALLED


def _find_tesseract_bin():
    return shutil.which("tesseract") or ""


def _rapidocr_installed():
    try:
        import rapidocr_onnxruntime  # noqa: F401  # type: ignore

        return True
    except Exception:  # noqa: BLE001
        return False


def available_engines():
    """Return installed offline CPU OCR engines in priority order."""
    engines = []
    if _rapidocr_installed():
        engines.append("rapidocr")
    if _find_tesseract_bin():
        engines.append("tesseract")
    return engines


def offline_ocr_available():
    return len(available_engines()) > 0


def _sanitize_languages(languages):
    raw = (languages or "").strip() or DEFAULT_OFFLINE_LANGUAGES
    if not _LANG_RE.match(raw):
        raise ValueError("invalid_ocr_languages")
    return raw


def _normalize_image_for_ocr(payload):
    if not payload:
        raise ValueError("empty_image")
    if len(payload) > MAX_OFFLINE_OCR_BYTES:
        raise ValueError("page_too_large")
    _image_mime(payload)
    if not PIL_AVAILABLE or Image is None:
        return payload
    image = _open_flattened_pil_image(payload, max_edge=OFFLINE_OCR_MAX_EDGE, preserve_grayscale=True)
    buf = io.BytesIO()
    image.save(buf, format="PNG")
    return buf.getvalue()


def _clean_ocr_text(raw):
    lines = []
    for line in (raw or "").replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        stripped = line.strip()
        if stripped:
            lines.append(stripped)
    return "\n".join(lines).strip()


def _run_tesseract(png_bytes, languages, timeout_sec):
    binary = _find_tesseract_bin()
    if not binary:
        raise ValueError("offline_ocr_unavailable")
    env = dict(os.environ)
    env["OMP_THREAD_LIMIT"] = "1"
    # Prevent any accidental proxy/network usage in child process.
    for key in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
        env.pop(key, None)
    try:
        proc = subprocess.run(
            [binary, "stdin", "stdout", "-l", languages, "--oem", "1", "--psm", "3"],
            input=png_bytes,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=timeout_sec,
            check=False,
            env=env,
        )
    except subprocess.TimeoutExpired as error:
        raise TimeoutError("ocr_timeout") from error
    if proc.returncode != 0:
        detail = proc.stderr.decode("utf-8", errors="ignore").strip()[:240]
        if "Error opening data file" in detail or "Failed loading language" in detail:
            raise ValueError(f"offline_ocr_language_missing: {detail}")
        raise RuntimeError(f"tesseract failed ({proc.returncode}): {detail}")
    return _clean_ocr_text(proc.stdout.decode("utf-8", errors="ignore"))


def _get_rapidocr():
    global _RAPIDOCR_INSTANCE
    with _RAPIDOCR_LOCK:
        if _RAPIDOCR_INSTANCE is None:
            from rapidocr_onnxruntime import RapidOCR  # type: ignore

            _RAPIDOCR_INSTANCE = RapidOCR()
        return _RAPIDOCR_INSTANCE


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


def _sort_rapidocr_lines(result):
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


def _run_rapidocr(png_bytes, timeout_sec=None):
    if not _rapidocr_installed():
        raise ValueError("offline_ocr_unavailable")
    effective_timeout = float(OFFLINE_OCR_TIMEOUT_SEC) if timeout_sec is None else max(0.1, float(timeout_sec))
    deadline = time.monotonic() + effective_timeout
    wait_timeout = deadline - time.monotonic()
    if wait_timeout <= 0.05:
        raise TimeoutError("ocr_timeout")
    if not _RAPIDOCR_INFER_LOCK.acquire(timeout=wait_timeout):
        raise TimeoutError("ocr_timeout")

    lock_guard = threading.Lock()
    lock_held = [True]
    timed_out = [False]

    def _release_infer_lock():
        decrement_stalled = False
        with lock_guard:
            if timed_out[0]:
                timed_out[0] = False
                decrement_stalled = True
            should_release = lock_held[0]
            lock_held[0] = False
        if decrement_stalled:
            _rapidocr_stalled_delta(-1)
        if should_release:
            _RAPIDOCR_INFER_LOCK.release()

    remaining = deadline - time.monotonic()
    if remaining <= 0.05:
        _release_infer_lock()
        raise TimeoutError("ocr_timeout")

    done = threading.Event()
    box = {}

    def _infer():
        try:
            engine = _get_rapidocr()
            box["result"] = engine(png_bytes)
        except BaseException as exc:  # noqa: BLE001
            box["error"] = exc
        finally:
            try:
                _release_infer_lock()
            finally:
                done.set()

    try:
        worker = threading.Thread(target=_infer, name="rapidocr-infer", daemon=True)
        worker.start()
    except BaseException:
        _release_infer_lock()
        raise
    if not done.wait(timeout=remaining):
        mark_stalled = False
        with lock_guard:
            if lock_held[0] and not timed_out[0]:
                timed_out[0] = True
                mark_stalled = True
        if mark_stalled:
            _rapidocr_stalled_delta(1)
        raise TimeoutError("ocr_timeout")
    if "error" in box:
        raise box["error"]
    result, _ = box["result"]
    if not result:
        return ""
    return "\n".join(_sort_rapidocr_lines(result)).strip()


def resolve_engine(requested):
    choice = (requested or "").strip().lower() or "auto"
    installed = available_engines()
    if choice == "auto":
        if not installed:
            raise ValueError("offline_ocr_unavailable")
        if installed[0] == "rapidocr" and _rapidocr_stalled_count() > 0 and "tesseract" in installed:
            return "tesseract"
        return installed[0]
    if choice not in ("tesseract", "rapidocr"):
        raise ValueError("unsupported_offline_ocr_engine")
    if choice not in installed:
        raise ValueError("offline_ocr_unavailable")
    return choice


def recognize_page_offline(content, engine="auto", languages="", timeout_sec=None):
    """Run offline CPU OCR on one image payload and return (text, engine, elapsed_ms)."""
    started = time.monotonic()
    selected = resolve_engine(engine)
    lang = _sanitize_languages(languages) if selected == "tesseract" else ""
    png_bytes = _normalize_image_for_ocr(content)
    effective_timeout = float(OFFLINE_OCR_TIMEOUT_SEC) if timeout_sec is None else max(0.5, float(timeout_sec))

    acquired = _OCR_SEMAPHORE.acquire(timeout=effective_timeout)
    if not acquired:
        raise TimeoutError("ocr_timeout")
    try:
        remaining = effective_timeout - (time.monotonic() - started)
        if remaining <= 0.1:
            raise TimeoutError("ocr_timeout")
        if selected == "rapidocr":
            text = _run_rapidocr(png_bytes, remaining)
        else:
            text = _run_tesseract(png_bytes, lang, remaining)
    finally:
        _OCR_SEMAPHORE.release()

    elapsed_ms = int((time.monotonic() - started) * 1000)
    return text, selected, elapsed_ms
