"""Synchronous Python client for the RAG Platform HTTP API."""

from __future__ import annotations

import codecs
import email.utils
import json
import math
import random
import time
import urllib.parse
import uuid
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, BinaryIO, Callable, Iterator

import httpx

from .operations import OPERATIONS

_RETRYABLE_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})
_RETRYABLE_STATUSES = frozenset({429, 502, 503, 504})
_MAX_RETRY_DELAY_SECONDS = 30.0


class RagApiError(Exception):
    def __init__(
        self,
        status: int,
        code: str,
        message: str = "",
        *,
        request_id: str | None = None,
        trace_id: str | None = None,
        retry_after: float | None = None,
    ) -> None:
        self.status = status
        self.code = code
        self.message = message
        self.request_id = request_id
        self.trace_id = trace_id
        self.retry_after = retry_after
        super().__init__(f"{code}: {message}" if message else code)


def _build_timeout(timeout: float | httpx.Timeout) -> httpx.Timeout:
    if isinstance(timeout, httpx.Timeout):
        return timeout
    return httpx.Timeout(
        connect=min(10.0, timeout),
        read=timeout,
        write=min(30.0, timeout),
        pool=min(10.0, timeout),
    )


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
        timeout: float | httpx.Timeout = 180.0,
        max_retries: int = 2,
        retry_base_delay: float = 0.25,
        transport: httpx.BaseTransport | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self._max_retries = max(0, int(max_retries))
        self._retry_base_delay = max(0.0, float(retry_base_delay))
        self._http = httpx.Client(timeout=_build_timeout(timeout), transport=transport)

    def close(self) -> None:
        self._http.close()

    def __enter__(self) -> "RagClient":
        return self

    def __exit__(self, *_: object) -> None:
        self.close()

    # --- Knowledge Bases ---

    def list_knowledge_bases(self) -> dict[str, Any]:
        return self._request("list_knowledge_bases")

    def get_knowledge_base(self, knowledge_base_id: str) -> dict[str, Any]:
        return self._request("get_knowledge_base", knowledge_base_id=knowledge_base_id)

    def create_knowledge_base(
        self,
        name: str,
        *,
        description: str | None = None,
        preset_name: str | None = None,
        preset_version: str | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"name": name}
        if description is not None:
            body["description"] = description
        if preset_name is not None:
            body["presetName"] = preset_name
        if preset_version is not None:
            body["presetVersion"] = preset_version
        return self._request("create_knowledge_base", json=body)

    def delete_knowledge_base(self, knowledge_base_id: str) -> None:
        self._request("delete_knowledge_base", knowledge_base_id=knowledge_base_id)

    # --- Documents & Uploads ---

    def list_documents(
        self,
        knowledge_base_id: str,
        *,
        limit: int | None = None,
        cursor: str | None = None,
        folder_id: str | None = None,
        tag_ids: list[str] | None = None,
    ) -> dict[str, Any]:
        params: dict[str, str] = {}
        if limit is not None:
            params["limit"] = str(limit)
        if cursor:
            params["cursor"] = cursor
        if folder_id:
            params["folder_id"] = folder_id
        if tag_ids:
            params["tag_ids"] = ",".join(tag_ids)
        return self._request(
            "list_documents",
            params=params or None,
            knowledge_base_id=knowledge_base_id,
        )

    def upload_document(
        self,
        knowledge_base_id: str,
        filename: str,
        content: bytes | bytearray | str | BinaryIO,
        *,
        content_type: str = "application/octet-stream",
        document_id: str | None = None,
        folder_id: str | None = None,
        tag_ids: list[str] | None = None,
        tag_names: list[str] | None = None,
        idempotency_key: str | None = None,
    ) -> dict[str, Any]:
        method, path = OPERATIONS["upload_document"]
        url = _resolve_operation_url(
            self.base_url,
            self._format_path(path, {"knowledge_base_id": knowledge_base_id}),
        )
        headers = self._headers("application/json", has_body=False)
        if idempotency_key:
            headers["Idempotency-Key"] = idempotency_key
        file_payload: bytes | BinaryIO
        if isinstance(content, str):
            file_payload = content.encode("utf-8")
        elif isinstance(content, bytearray):
            file_payload = bytes(content)
        else:
            file_payload = content
        data: dict[str, str] = {}
        if document_id:
            data["document_id"] = document_id
        if folder_id:
            data["folder_id"] = folder_id
        if tag_ids:
            data["tag_ids"] = ",".join(tag_ids)
        if tag_names:
            data["tag_names"] = ",".join(tag_names)
        response = self._http.request(
            method,
            url,
            headers=headers,
            files={"file": (filename, file_payload, content_type)},
            data=data or None,
        )
        return self._decode(response)

    def get_document_status(self, document_id: str) -> dict[str, Any]:
        return self._request("document_status", document_id=document_id)

    def delete_document(self, document_id: str) -> None:
        self._request("delete_document", document_id=document_id)

    # --- Folders & Tags ---

    def list_folders(self, knowledge_base_id: str) -> dict[str, Any]:
        return self._request("list_folders", knowledge_base_id=knowledge_base_id)

    def create_folder(
        self,
        knowledge_base_id: str,
        name: str,
        *,
        parent_id: str | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"name": name}
        if parent_id is not None:
            body["parentId"] = parent_id
        return self._request("create_folder", json=body, knowledge_base_id=knowledge_base_id)

    def list_tags(self, knowledge_base_id: str) -> dict[str, Any]:
        return self._request("list_tags", knowledge_base_id=knowledge_base_id)

    def create_tag(self, knowledge_base_id: str, name: str) -> dict[str, Any]:
        return self._request("create_tag", json={"name": name}, knowledge_base_id=knowledge_base_id)

    # --- Search & Federated Search ---

    def search(
        self,
        query: str,
        knowledge_base_id: str,
        session_override: str | None = None,
        *,
        tag_ids: list[str] | None = None,
        top_k: int | None = None,
        context_token_limit: int | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"query": query, "knowledgeBaseId": knowledge_base_id}
        if session_override:
            body["sessionOverride"] = session_override
        if tag_ids:
            body["tagIds"] = tag_ids
        if top_k is not None:
            body["topK"] = top_k
        if context_token_limit is not None:
            body["contextTokenLimit"] = context_token_limit
        return self._request("search", json=body)

    def search_federated(
        self,
        query: str,
        *,
        knowledge_base_ids: list[str] | None = None,
        max_per_knowledge_base: int | None = None,
        dedupe_across_knowledge_bases: bool | None = None,
        session_override: str | None = None,
        tag_ids: list[str] | None = None,
        top_k: int | None = None,
        context_token_limit: int | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"query": query}
        if knowledge_base_ids is not None:
            body["knowledgeBaseIds"] = knowledge_base_ids
        if max_per_knowledge_base is not None:
            body["maxPerKnowledgeBase"] = max_per_knowledge_base
        if dedupe_across_knowledge_bases is not None:
            body["dedupeAcrossKnowledgeBases"] = dedupe_across_knowledge_bases
        if session_override:
            body["sessionOverride"] = session_override
        if tag_ids:
            body["tagIds"] = tag_ids
        if top_k is not None:
            body["topK"] = top_k
        if context_token_limit is not None:
            body["contextTokenLimit"] = context_token_limit
        return self._request("search", json=body)

    # --- Conversations & Streaming ---

    def create_session(self, knowledge_base_id: str, title: str | None = None) -> dict[str, Any]:
        body: dict[str, Any] = {"knowledge_base_id": knowledge_base_id}
        if title:
            body["title"] = title
        return self._request("create_session", json=body)

    def list_sessions(self) -> dict[str, Any]:
        return self._request("list_sessions")

    def ask_stream(
        self,
        question: str,
        *,
        knowledge_base_id: str | None = None,
        session_id: str | None = None,
        title: str | None = None,
        request_id: str | None = None,
        session_override: str | None = None,
        tag_ids: list[str] | None = None,
    ) -> Iterator[dict[str, Any]]:
        if not session_id:
            if not knowledge_base_id:
                raise ValueError("knowledge_base_id is required when session_id is absent")
            conversation = self.create_session(knowledge_base_id, title)
            session_id = conversation.get("id", "")
            if not session_id:
                raise RuntimeError("session creation returned no id")
        request_id = request_id or f"sdk-{uuid.uuid4().hex}"
        payload: dict[str, Any] = {"query": question, "requestId": request_id}
        if session_override:
            payload["sessionOverride"] = session_override
        if tag_ids:
            payload["tagIds"] = tag_ids

        last_sequence = 0
        complete = False
        tail_timeout = False

        def process(event: dict[str, Any]) -> bool:
            nonlocal last_sequence, complete, tail_timeout
            if complete:
                return False
            seq = _coerce_sequence(event.get("sequence"))
            event_type = event.get("type")
            if event_type == "error":
                data = event.get("data") if isinstance(event.get("data"), dict) else {}
                err_val = event.get("error")
                err_code = ""
                err_msg = ""
                if isinstance(err_val, str) and err_val:
                    err_code = err_val
                elif isinstance(err_val, dict):
                    err_code = str(err_val.get("code") or err_val.get("type") or "")
                    err_msg = str(err_val.get("message") or "")
                code = str(data.get("code") or event.get("code") or err_code or "error")
                message = str(data.get("message") or event.get("message") or err_msg or "")
                if code == "tail_timeout":
                    if seq > last_sequence:
                        last_sequence = seq
                    tail_timeout = True
                    return False
                raise RagApiError(0, code, message)
            if seq > 0 and seq <= last_sequence:
                return False
            if seq > last_sequence:
                last_sequence = seq
            if event_type == "complete":
                complete = True
            return True

        post_error: Exception | None = None
        try:
            for event in self._stream_iter("ask", json=payload, session_id=session_id):
                if process(event):
                    yield event
                    if complete:
                        return
        except Exception as err:
            if isinstance(err, (httpx.ConnectError, httpx.InvalidURL, httpx.UnsupportedProtocol)):
                raise
            if _is_terminal_stream_api_error(err, initial_post=(last_sequence == 0)):
                raise
            post_error = err

        max_consecutive = 5
        max_total = 20
        consecutive = 0
        total = 0
        last_error: Exception | None = post_error

        while not complete and consecutive < max_consecutive and total < max_total:
            if not tail_timeout and last_sequence == 0 and post_error is None:
                break
            tail_timeout = False
            total += 1
            time.sleep(min(0.25 * (2**consecutive), 4.0))
            before = last_sequence
            extra_headers = {"Last-Event-ID": f"{request_id}:{before}"} if before > 0 else None
            try:
                for event in self._stream_iter(
                    "events",
                    params={"stream": "1", "after": str(before)},
                    extra_headers=extra_headers,
                    max_retries=0,
                    request_id=request_id,
                ):
                    if process(event):
                        yield event
                        if complete:
                            return
            except Exception as err:
                if (
                    isinstance(err, RagApiError)
                    and (err.status == 404 or err.code == "not_found")
                    and last_sequence == 0
                    and post_error is not None
                ):
                    raise post_error from err
                if _is_terminal_stream_api_error(err):
                    raise
                last_error = err
            if complete:
                return
            if last_sequence > before:
                consecutive = 0
                last_error = None
                post_error = None
            else:
                consecutive += 1

        if not complete:
            if last_error is not None:
                raise last_error
            raise RagApiError(
                0,
                "stream_incomplete",
                f"answer stream ended before a terminal event (request {request_id})",
            )

    def ask(
        self,
        question: str,
        *,
        knowledge_base_id: str | None = None,
        session_id: str | None = None,
        title: str | None = None,
        request_id: str | None = None,
        session_override: str | None = None,
        tag_ids: list[str] | None = None,
        on_delta: Callable[[str], None] | None = None,
        on_revoke: Callable[[str], None] | None = None,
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
        has_final_answer = False
        complete = False

        for event in self.ask_stream(
            question,
            session_id=session_id,
            request_id=request_id,
            session_override=session_override,
            tag_ids=tag_ids,
        ):
            event_type = event.get("type")
            raw_data = event.get("data")
            data: dict[str, Any] = raw_data if isinstance(raw_data, dict) else {}
            if event_type == "thinking":
                if data.get("revoked") is True:
                    result.content = ""
                    result.citations = []
                    has_final_answer = False
                    if on_revoke is not None:
                        on_revoke(str(data.get("reason") or ""))
            elif event_type == "delta":
                chunk = _extract_delta(data)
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

        if not complete:
            raise RuntimeError(f"answer stream ended before a terminal event (request {request_id})")
        if result.status in ("FAILED", "TIMEOUT", "CANCELLED"):
            raise RagApiError(
                0,
                result.code or result.status.lower(),
                f"answer finished with status {result.status}",
            )
        return result

    def cancel_answer(self, request_id: str) -> dict[str, Any]:
        return self._request("cancel_answer", request_id=request_id)

    # --- Citations & Table QA ---

    def get_citation(self, chunk_id: str) -> dict[str, Any]:
        return self._request("citation", chunk_id=chunk_id)

    def list_tables(self, knowledge_base_id: str) -> dict[str, Any]:
        return self._request("list_tables", knowledge_base_id=knowledge_base_id)

    def query_table(
        self,
        knowledge_base_id: str,
        asset_id: str,
        *,
        filters: list[dict[str, str]] | None = None,
        order_by: str | None = None,
        desc: bool = False,
        limit: int | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"assetId": asset_id, "desc": desc}
        if filters is not None:
            body["filters"] = filters
        if order_by is not None:
            body["orderBy"] = order_by
        if limit is not None:
            body["limit"] = limit
        return self._request("query_table", json=body, knowledge_base_id=knowledge_base_id)

    # --- OpenAI-Compatible Facade ---

    def list_openai_models(self) -> dict[str, Any]:
        return self._request("list_openai_models")

    def chat_completions(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        stream: bool = False,
        user: str | None = None,
        temperature: float | None = None,
        max_tokens: int | None = None,
        rag_options: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        if stream:
            raise ValueError("use chat_completions_stream() when stream=True")
        body: dict[str, Any] = {"model": model, "messages": messages, "stream": False}
        if user is not None:
            body["user"] = user
        if temperature is not None:
            body["temperature"] = temperature
        if max_tokens is not None:
            body["max_tokens"] = max_tokens
        if rag_options is not None:
            body["rag_options"] = rag_options
        return self._request("chat_completions", json=body)

    def chat_completions_stream(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        user: str | None = None,
        temperature: float | None = None,
        max_tokens: int | None = None,
        rag_options: dict[str, Any] | None = None,
    ) -> Iterator[dict[str, Any]]:
        body: dict[str, Any] = {"model": model, "messages": messages, "stream": True}
        if user is not None:
            body["user"] = user
        if temperature is not None:
            body["temperature"] = temperature
        if max_tokens is not None:
            body["max_tokens"] = max_tokens
        if rag_options is not None:
            body["rag_options"] = rag_options
        for event in self._stream_iter(
            "chat_completions",
            json=body,
            ignore_eof_partial=False,
            require_done=True,
        ):
            _raise_if_openai_stream_error(event)
            yield event

    # --- Internal Transport Helpers ---

    def _request(
        self,
        operation: str,
        *,
        json: Any = None,
        params: dict[str, str] | None = None,
        **path_args: str,
    ) -> Any:
        method, path = OPERATIONS[operation]
        url = _resolve_operation_url(self.base_url, self._format_path(path, path_args))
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
                wait = (
                    min(retry_after, _MAX_RETRY_DELAY_SECONDS)
                    if retry_after is not None
                    else _compute_backoff_seconds(attempt, self._retry_base_delay)
                )
                time.sleep(wait)
                continue

            return self._decode(response)

        raise RagApiError(0, "retry_exhausted", "request failed after retries")

    def _stream_iter(
        self,
        operation: str,
        *,
        json: Any = None,
        params: dict[str, str] | None = None,
        extra_headers: dict[str, str] | None = None,
        max_retries: int | None = None,
        ignore_eof_partial: bool = True,
        require_done: bool = False,
        **path_args: str,
    ) -> Iterator[dict[str, Any]]:
        method, path = OPERATIONS[operation]
        url = _resolve_operation_url(self.base_url, self._format_path(path, path_args))
        normalized_method = method.upper()
        has_body = json is not None and normalized_method not in ("GET", "HEAD")
        headers = self._headers("text/event-stream", has_body=has_body)
        if extra_headers:
            headers.update(extra_headers)
        effective_retries = self._max_retries if max_retries is None else max(0, int(max_retries))
        retryable = normalized_method in _RETRYABLE_METHODS
        max_attempts = (effective_retries + 1) if retryable else 1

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
                                min(retry_after, _MAX_RETRY_DELAY_SECONDS)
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
                        yield from _iter_sse(
                            _iter_sse_lines_from_bytes(response.iter_bytes()),
                            ignore_eof_partial=ignore_eof_partial,
                            require_done=require_done,
                        )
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
        return _resolve_operation_url(self.base_url, path)

    @staticmethod
    def _decode(response: httpx.Response) -> Any:
        if response.status_code >= 300:
            RagClient._decode_error(response)
        if response.status_code == 204 or not response.content:
            return None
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
        request_id = (response.headers.get("x-request-id") or "").strip() or None
        trace_id = (response.headers.get("x-trace-id") or "").strip() or None
        retry_after = _parse_retry_after_seconds(response.headers.get("retry-after"))
        raise RagApiError(
            response.status_code,
            code,
            message,
            request_id=request_id,
            trace_id=trace_id,
            retry_after=retry_after,
        )


def _resolve_operation_url(base_url: str, path: str) -> str:
    if path.startswith("/v1/"):
        if base_url.endswith("/api/v1"):
            return f"{base_url[:-len('/api/v1')]}{path}"
        if base_url.endswith("/v1"):
            return f"{base_url[:-len('/v1')]}{path}"
    return f"{base_url}{path}"


def _coerce_sequence(raw_seq: Any) -> int:
    if isinstance(raw_seq, (int, float)) and not isinstance(raw_seq, bool) and math.isfinite(raw_seq):
        return int(raw_seq)
    return 0


def _extract_delta(data: dict[str, Any]) -> str:
    for key in ("delta", "content", "text"):
        val = data.get(key)
        if isinstance(val, str):
            return val
    return ""


def _strip_single_leading_space(value: str) -> str:
    return value[1:] if value.startswith(" ") else value


def _is_terminal_stream_api_error(err: Exception, *, initial_post: bool = False) -> bool:
    if not isinstance(err, RagApiError):
        return False
    if err.status == 429 and initial_post:
        return True
    if err.status in (408, 429, 502, 503, 504):
        return False
    if err.status < 500:
        return True
    return bool(err.code and err.code != "http_error")


def _raise_if_openai_stream_error(event: dict[str, Any]) -> None:
    err_val = event.get("error")
    if err_val is not None:
        code = "stream_error"
        message = ""
        if isinstance(err_val, str) and err_val:
            code = err_val
        elif isinstance(err_val, dict):
            code = str(err_val.get("code") or err_val.get("type") or code)
            message = str(err_val.get("message") or "")
        raise RagApiError(0, code, message)
    if event.get("type") == "error":
        nested = event.get("data") if isinstance(event.get("data"), dict) else {}
        code = str(event.get("code") or nested.get("code") or "stream_error")
        message = str(event.get("message") or nested.get("message") or "")
        raise RagApiError(0, code, message)


def _split_sse_buffer(buf: str, pending_cr: bool, *, final: bool = False) -> tuple[list[str], str, bool]:
    """Split text strictly on WHATWG SSE line endings (CRLF, LF, CR).

    Unlike str.splitlines(), this never splits on Unicode line/paragraph
    separators (U+2028, U+2029, U+0085), which are valid inside JSON strings.
    """
    lines: list[str] = []
    idx = 0
    length = len(buf)
    if pending_cr:
        pending_cr = False
        if idx < length and buf[idx] == "\n":
            idx += 1
    start = idx
    while idx < length:
        ch = buf[idx]
        if ch == "\n":
            lines.append(buf[start:idx])
            idx += 1
            start = idx
        elif ch == "\r":
            lines.append(buf[start:idx])
            if idx + 1 < length:
                if buf[idx + 1] == "\n":
                    idx += 2
                else:
                    idx += 1
                start = idx
            else:
                pending_cr = True
                idx += 1
                start = idx
        else:
            idx += 1
    rem = buf[start:]
    if final and rem:
        lines.append(rem)
        rem = ""
    return lines, rem, pending_cr


def _iter_sse_lines_from_bytes(chunks: Iterator[bytes]) -> Iterator[str]:
    decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
    buf = ""
    pending_cr = False
    first_chunk = True
    for raw in chunks:
        if not raw:
            continue
        text = decoder.decode(raw, final=False)
        if first_chunk and text:
            first_chunk = False
            if text.startswith("\ufeff"):
                text = text[1:]
        buf += text
        lines, buf, pending_cr = _split_sse_buffer(buf, pending_cr, final=False)
        yield from lines
    tail = decoder.decode(b"", final=True)
    if first_chunk and tail.startswith("\ufeff"):
        tail = tail[1:]
    buf += tail
    lines, _, _ = _split_sse_buffer(buf, pending_cr, final=True)
    yield from lines


def _iter_sse(
    lines: Iterator[str],
    *,
    ignore_eof_partial: bool = True,
    require_done: bool = False,
) -> Iterator[dict[str, Any]]:
    data: list[str] = []
    event_type: str | None = None
    event_id: str | None = None
    saw_done = False
    for raw_line in lines:
        line = raw_line[:-1] if raw_line.endswith("\r") else raw_line
        if line == "":
            if data:
                payload = "\n".join(data)
                data = []
                trimmed = payload.strip()
                if trimmed == "[DONE]":
                    saw_done = True
                    return
                if trimmed:
                    yield _decode_event(payload, event_type=event_type, event_id=event_id)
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
        payload = "\n".join(data)
        trimmed = payload.strip()
        if trimmed == "[DONE]":
            saw_done = True
        elif trimmed:
            try:
                yield _decode_event(payload, event_type=event_type, event_id=event_id)
            except RagApiError as err:
                # Ignore an incomplete JSON fragment truncated by TCP FIN at EOF
                # so ask_stream resumes cleanly from last_sequence.
                if not ignore_eof_partial or err.code != "invalid_sse_event":
                    raise
    if require_done and not saw_done:
        raise RagApiError(
            0,
            "stream_incomplete",
            "OpenAI completion stream ended before [DONE]",
        )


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
    if event_type == "error":
        raw_type = parsed.get("type")
        parsed["type"] = "error"
        if isinstance(raw_type, str) and raw_type and raw_type != "error":
            nested = parsed.get("data") if isinstance(parsed.get("data"), dict) else {}
            if not parsed.get("code") and not nested.get("code") and parsed.get("error") is None:
                parsed["code"] = raw_type
    elif event_type and not parsed.get("type"):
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
        if math.isfinite(seconds) and seconds >= 0:
            return seconds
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
    return max(0.0, delta)


def _compute_backoff_seconds(attempt: int, base_delay: float) -> float:
    exp = min(base_delay * (2**attempt), _MAX_RETRY_DELAY_SECONDS)
    return exp * random.uniform(0.5, 1.0)
