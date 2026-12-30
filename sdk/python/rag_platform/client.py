"""Thin Python client for the RAG Platform HTTP API."""

from __future__ import annotations

import email.utils
import json
import math
import random
import time
import urllib.parse
import uuid
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Callable, Iterator

import httpx

from .operations import OPERATIONS

_RETRYABLE_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})
_RETRYABLE_STATUSES = frozenset({429, 502, 503, 504})
_MAX_RETRY_DELAY_SECONDS = 30.0


class RagApiError(Exception):
    def __init__(self, status: int, code: str, message: str = "") -> None:
        self.status = status
        self.code = code
        self.message = message
        super().__init__(f"{code}: {message}" if message else code)


@dataclass
class AskResult:
    session_id: str
    request_id: str
    content: str
    status: str
    citations: list[dict[str, Any]] = field(default_factory=list)
    code: str = ""


class RagClient:
    def __init__(
        self,
        base_url: str,
        api_key: str,
        *,
        timeout: float = 180.0,
        max_retries: int = 2,
        retry_base_delay: float = 0.25,
        transport: httpx.BaseTransport | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self._max_retries = max(0, int(max_retries))
        self._retry_base_delay = max(0.0, float(retry_base_delay))
        self._http = httpx.Client(timeout=timeout, transport=transport)

    def close(self) -> None:
        self._http.close()

    def __enter__(self) -> "RagClient":
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    def list_knowledge_bases(self) -> dict[str, Any]:
        return self._request("list_knowledge_bases")

    def search(
        self,
        query: str,
        knowledge_base_id: str,
        session_override: str | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"query": query, "knowledgeBaseId": knowledge_base_id}
        if session_override:
            body["sessionOverride"] = session_override
        return self._request("search", json=body)

    def get_document_status(self, document_id: str) -> dict[str, Any]:
        return self._request("document_status", document_id=document_id)

    def get_citation(self, chunk_id: str) -> dict[str, Any]:
        return self._request("citation", chunk_id=chunk_id)

    def create_session(self, knowledge_base_id: str, title: str | None = None) -> dict[str, Any]:
        body: dict[str, Any] = {"knowledge_base_id": knowledge_base_id}
        if title:
            body["title"] = title
        return self._request("create_session", json=body)

    def ask(
        self,
        question: str,
        *,
        knowledge_base_id: str | None = None,
        session_id: str | None = None,
        title: str | None = None,
        request_id: str | None = None,
        on_delta: Callable[[str], None] | None = None,
    ) -> AskResult:
        if not session_id:
            if not knowledge_base_id:
                raise ValueError("knowledge_base_id is required when session_id is absent")
            conversation = self.create_session(knowledge_base_id, title)
            session_id = conversation.get("id", "")
            if not session_id:
                raise RuntimeError("session creation returned no id")
        request_id = request_id or f"sdk-{uuid.uuid4().hex}"
        result = AskResult(session_id=session_id, request_id=request_id, content="", status="")
        last_sequence = 0
        has_final_answer = False
        complete = False
        tail_timeout = False

        def handle(event: dict[str, Any]) -> None:
            nonlocal last_sequence, has_final_answer, complete, tail_timeout, result
            if complete:
                return
            raw_seq = event.get("sequence")
            sequence = (
                int(raw_seq)
                if isinstance(raw_seq, (int, float))
                and not isinstance(raw_seq, bool)
                and math.isfinite(raw_seq)
                else 0
            )
            event_type = event.get("type")
            if event_type != "error" and sequence > 0 and sequence <= last_sequence:
                return
            if sequence > last_sequence:
                last_sequence = sequence
            raw_data = event.get("data")
            data: dict[str, Any] = raw_data if isinstance(raw_data, dict) else {}
            if event_type == "delta":
                chunk = ""
                for key in ("delta", "content", "text"):
                    val = data.get(key)
                    if isinstance(val, str):
                        chunk = val
                        break
                if chunk:
                    if not has_final_answer:
                        result.content += chunk
                    if on_delta is not None:
                        on_delta(chunk)
            elif event_type == "answer":
                if isinstance(data.get("content"), str):
                    result.content = data["content"]
                    has_final_answer = True
                if isinstance(data.get("status"), str):
                    result.status = data["status"]
                citations = data.get("citations")
                if isinstance(citations, list):
                    result.citations = citations
            elif event_type == "complete":
                if isinstance(data.get("status"), str):
                    result.status = data["status"]
                result.code = str(data.get("code") or "")
                complete = True
            elif event_type == "error":
                code = str(data.get("code") or "error")
                if code == "tail_timeout":
                    tail_timeout = True
                    return
                raise RagApiError(0, code, str(data.get("message") or ""))

        self._stream(
            "ask",
            json={"query": question, "requestId": request_id},
            session_id=session_id,
            handle=handle,
        )
        for attempt in range(3):
            if complete:
                break
            if not tail_timeout and last_sequence == 0:
                break
            tail_timeout = False
            time.sleep(0.25 * (attempt + 1))
            self._stream(
                "events",
                params={"stream": "1", "after": str(last_sequence)},
                request_id=request_id,
                handle=handle,
            )
        if not complete:
            raise RuntimeError(f"answer stream ended before a terminal event (request {request_id})")
        if result.status in ("FAILED", "TIMEOUT", "CANCELLED"):
            raise RagApiError(0, result.code or result.status.lower(), f"answer finished with status {result.status}")
        return result

    def _request(
        self,
        operation: str,
        *,
        json: Any = None,
        params: dict[str, str] | None = None,
        **path_args: str,
    ) -> Any:
        method, path = OPERATIONS[operation]
        url = self._url(self._format_path(path, path_args))
        normalized_method = method.upper()
        has_body = json is not None and normalized_method not in ("GET", "HEAD")
        headers = self._headers("application/json", has_body=has_body)
        retryable = normalized_method in _RETRYABLE_METHODS
        max_attempts = (self._max_retries + 1) if retryable else 1

        for attempt in range(max_attempts):
            try:
                response = self._http.request(
                    method,
                    url,
                    headers=headers,
                    json=json if has_body else None,
                    params=params,
                )
            except httpx.TransportError:
                if not retryable or attempt >= max_attempts - 1:
                    raise
                time.sleep(_compute_backoff_seconds(attempt, self._retry_base_delay))
                continue

            if retryable and response.status_code in _RETRYABLE_STATUSES and attempt < max_attempts - 1:
                retry_after = _parse_retry_after_seconds(response.headers.get("retry-after"))
                response.close()
                wait = retry_after if retry_after is not None else _compute_backoff_seconds(
                    attempt, self._retry_base_delay
                )
                time.sleep(wait)
                continue

            return self._decode(response)

        raise RagApiError(0, "retry_exhausted", "request failed after retries")

    def _stream(
        self,
        operation: str,
        *,
        handle: Any,
        json: Any = None,
        params: dict[str, str] | None = None,
        **path_args: str,
    ) -> None:
        method, path = OPERATIONS[operation]
        url = self._url(self._format_path(path, path_args))
        normalized_method = method.upper()
        has_body = json is not None and normalized_method not in ("GET", "HEAD")
        headers = self._headers("text/event-stream", has_body=has_body)
        retryable = normalized_method in _RETRYABLE_METHODS
        max_attempts = (self._max_retries + 1) if retryable else 1

        for attempt in range(max_attempts):
            retry_wait: float | None = None
            stream_started = False
            try:
                with self._http.stream(
                    method,
                    url,
                    headers=headers,
                    json=json if has_body else None,
                    params=params,
                ) as response:
                    if response.status_code >= 300:
                        if retryable and response.status_code in _RETRYABLE_STATUSES and attempt < max_attempts - 1:
                            retry_after = _parse_retry_after_seconds(response.headers.get("retry-after"))
                            retry_wait = (
                                retry_after
                                if retry_after is not None
                                else _compute_backoff_seconds(attempt, self._retry_base_delay)
                            )
                        else:
                            response.read()
                            self._decode_error(response)
                    else:
                        content_type = response.headers.get("content-type", "")
                        if "text/event-stream" not in content_type.lower():
                            raise RagApiError(
                                response.status_code,
                                "invalid_content_type",
                                f"expected an event stream, got {content_type!r}",
                            )
                        stream_started = True
                        for event in _iter_sse(response.iter_lines()):
                            handle(event)
                        return
            except httpx.TransportError:
                if stream_started or not retryable or attempt >= max_attempts - 1:
                    raise
                retry_wait = _compute_backoff_seconds(attempt, self._retry_base_delay)

            if retry_wait is not None:
                time.sleep(retry_wait)

    @staticmethod
    def _format_path(path: str, path_args: dict[str, Any]) -> str:
        if not path_args:
            return path
        escaped = {key: urllib.parse.quote(str(value), safe="") for key, value in path_args.items()}
        return path.format(**escaped)

    def _headers(self, accept: str, *, has_body: bool = False) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Accept": accept,
        }
        if has_body:
            headers["Content-Type"] = "application/json"
        return headers

    def _url(self, path: str) -> str:
        return f"{self.base_url}{path}"

    @staticmethod
    def _decode(response: httpx.Response) -> Any:
        if response.status_code >= 300:
            RagClient._decode_error(response)
        return response.json()

    @staticmethod
    def _decode_error(response: httpx.Response) -> None:
        code = "http_error"
        message = ""
        try:
            payload = response.json()
            if isinstance(payload, dict):
                err_val = payload.get("error")
                if isinstance(err_val, str) and err_val:
                    code = err_val
                elif isinstance(err_val, dict):
                    if isinstance(err_val.get("code"), str) and err_val["code"]:
                        code = err_val["code"]
                    if isinstance(err_val.get("message"), str) and err_val["message"]:
                        message = err_val["message"]
                msg_val = payload.get("message")
                if isinstance(msg_val, str) and msg_val:
                    message = msg_val
        except ValueError:
            pass
        raise RagApiError(response.status_code, code, message)


def _strip_single_leading_space(value: str) -> str:
    return value[1:] if value.startswith(" ") else value


def _iter_sse(lines: Iterator[str]) -> Iterator[dict[str, Any]]:
    data: list[str] = []
    event_type: str | None = None
    event_id: str | None = None
    for raw_line in lines:
        line = raw_line[:-1] if raw_line.endswith("\r") else raw_line
        if line == "":
            if data:
                yield _decode_event("\n".join(data), event_type=event_type, event_id=event_id)
                data = []
            event_type = None
            event_id = None
            continue
        if line.startswith(":"):
            continue
        if line.startswith("event:"):
            event_type = _strip_single_leading_space(line[6:]).strip()
        elif line.startswith("id:"):
            event_id = _strip_single_leading_space(line[3:]).strip()
        elif line.startswith("data:"):
            data.append(_strip_single_leading_space(line[5:]))
    if data:
        yield _decode_event("\n".join(data), event_type=event_type, event_id=event_id)


def _decode_event(
    payload: str,
    *,
    event_type: str | None = None,
    event_id: str | None = None,
) -> dict[str, Any]:
    try:
        parsed = json.loads(payload)
    except ValueError as exc:
        raise RagApiError(0, "invalid_sse_event", f"failed to parse SSE event JSON: {exc}") from exc
    if not isinstance(parsed, dict):
        raise RagApiError(0, "invalid_sse_event", "SSE event JSON payload must be an object")
    if event_type and not parsed.get("type"):
        parsed["type"] = event_type
    if event_id and not parsed.get("event_id"):
        parsed["event_id"] = event_id
    return parsed


def _parse_retry_after_seconds(header: str | None) -> float | None:
    if not header:
        return None
    trimmed = header.strip()
    if not trimmed:
        return None
    try:
        seconds = float(trimmed)
        if seconds >= 0:
            return min(seconds, _MAX_RETRY_DELAY_SECONDS)
        return None
    except ValueError:
        pass
    try:
        dt = email.utils.parsedate_to_datetime(trimmed)
    except (TypeError, ValueError, IndexError):
        return None
    if dt is None:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    delta = (dt - datetime.now(timezone.utc)).total_seconds()
    return min(max(0.0, delta), _MAX_RETRY_DELAY_SECONDS)


def _compute_backoff_seconds(attempt: int, base_delay: float) -> float:
    exp = min(base_delay * (2**attempt), _MAX_RETRY_DELAY_SECONDS)
    return exp * random.uniform(0.5, 1.0)
