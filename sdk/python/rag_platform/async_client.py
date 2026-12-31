"""Asynchronous Python client for the RAG Platform HTTP API."""

from __future__ import annotations

import asyncio
import uuid
from typing import Any, AsyncIterator, Awaitable, BinaryIO, Callable

import httpx

from .client import (
    _MAX_RETRY_DELAY_SECONDS,
    _RETRYABLE_METHODS,
    _RETRYABLE_STATUSES,
    AskResult,
    RagApiError,
    RagClient,
    _build_timeout,
    _coerce_sequence,
    _compute_backoff_seconds,
    _decode_event,
    _extract_delta,
    _parse_retry_after_seconds,
    _resolve_operation_url,
    _strip_single_leading_space,
)
from .operations import OPERATIONS


class AsyncRagClient:
    """Async RAG Platform SDK powered by ``httpx.AsyncClient``."""

    def __init__(
        self,
        base_url: str,
        api_key: str,
        *,
        timeout: float | httpx.Timeout = 180.0,
        max_retries: int = 2,
        retry_base_delay: float = 0.25,
        transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self._max_retries = max(0, int(max_retries))
        self._retry_base_delay = max(0.0, float(retry_base_delay))
        self._http = httpx.AsyncClient(timeout=_build_timeout(timeout), transport=transport)

    async def aclose(self) -> None:
        await self._http.aclose()

    async def __aenter__(self) -> "AsyncRagClient":
        return self

    async def __aexit__(self, *_: object) -> None:
        await self.aclose()

    # --- Knowledge Bases ---

    async def list_knowledge_bases(self) -> dict[str, Any]:
        return await self._request("list_knowledge_bases")

    async def get_knowledge_base(self, knowledge_base_id: str) -> dict[str, Any]:
        return await self._request("get_knowledge_base", knowledge_base_id=knowledge_base_id)

    async def create_knowledge_base(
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
        return await self._request("create_knowledge_base", json=body)

    async def delete_knowledge_base(self, knowledge_base_id: str) -> None:
        await self._request("delete_knowledge_base", knowledge_base_id=knowledge_base_id)

    # --- Documents & Uploads ---

    async def list_documents(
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
        return await self._request(
            "list_documents",
            params=params or None,
            knowledge_base_id=knowledge_base_id,
        )

    async def upload_document(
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
            RagClient._format_path(path, {"knowledge_base_id": knowledge_base_id}),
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
        response = await self._http.request(
            method,
            url,
            headers=headers,
            files={"file": (filename, file_payload, content_type)},
            data=data or None,
        )
        return RagClient._decode(response)

    async def get_document_status(self, document_id: str) -> dict[str, Any]:
        return await self._request("document_status", document_id=document_id)

    async def delete_document(self, document_id: str) -> None:
        await self._request("delete_document", document_id=document_id)

    # --- Folders & Tags ---

    async def list_folders(self, knowledge_base_id: str) -> dict[str, Any]:
        return await self._request("list_folders", knowledge_base_id=knowledge_base_id)

    async def create_folder(
        self,
        knowledge_base_id: str,
        name: str,
        *,
        parent_id: str | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {"name": name}
        if parent_id is not None:
            body["parentId"] = parent_id
        return await self._request("create_folder", json=body, knowledge_base_id=knowledge_base_id)

    async def list_tags(self, knowledge_base_id: str) -> dict[str, Any]:
        return await self._request("list_tags", knowledge_base_id=knowledge_base_id)

    async def create_tag(self, knowledge_base_id: str, name: str) -> dict[str, Any]:
        return await self._request("create_tag", json={"name": name}, knowledge_base_id=knowledge_base_id)

    # --- Search & Federated Search ---

    async def search(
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
        return await self._request("search", json=body)

    async def search_federated(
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
        return await self._request("search", json=body)

    # --- Conversations & Streaming ---

    async def create_session(self, knowledge_base_id: str, title: str | None = None) -> dict[str, Any]:
        body: dict[str, Any] = {"knowledge_base_id": knowledge_base_id}
        if title:
            body["title"] = title
        return await self._request("create_session", json=body)

    async def list_sessions(self) -> dict[str, Any]:
        return await self._request("list_sessions")

    async def ask_stream(
        self,
        question: str,
        *,
        knowledge_base_id: str | None = None,
        session_id: str | None = None,
        title: str | None = None,
        request_id: str | None = None,
        session_override: str | None = None,
        tag_ids: list[str] | None = None,
    ) -> AsyncIterator[dict[str, Any]]:
        if not session_id:
            if not knowledge_base_id:
                raise ValueError("knowledge_base_id is required when session_id is absent")
            conversation = await self.create_session(knowledge_base_id, title)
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
            if event_type != "error" and seq > 0 and seq <= last_sequence:
                return False
            if seq > last_sequence:
                last_sequence = seq
            if event_type == "error":
                data = event.get("data") if isinstance(event.get("data"), dict) else {}
                code = str(data.get("code") or "error")
                if code == "tail_timeout":
                    tail_timeout = True
                    return False
                raise RagApiError(0, code, str(data.get("message") or ""))
            if event_type == "complete":
                complete = True
            return True

        async for event in self._stream_iter("ask", json=payload, session_id=session_id):
            if process(event):
                yield event
                if complete:
                    return

        for attempt in range(3):
            if complete:
                return
            if not tail_timeout and last_sequence == 0:
                break
            tail_timeout = False
            await asyncio.sleep(0.25 * (attempt + 1))
            async for event in self._stream_iter(
                "events",
                params={"stream": "1", "after": str(last_sequence)},
                request_id=request_id,
            ):
                if process(event):
                    yield event
                    if complete:
                        return

    async def ask(
        self,
        question: str,
        *,
        knowledge_base_id: str | None = None,
        session_id: str | None = None,
        title: str | None = None,
        request_id: str | None = None,
        session_override: str | None = None,
        tag_ids: list[str] | None = None,
        on_delta: Callable[[str], None | Awaitable[None]] | None = None,
    ) -> AskResult:
        if not session_id:
            if not knowledge_base_id:
                raise ValueError("knowledge_base_id is required when session_id is absent")
            conversation = await self.create_session(knowledge_base_id, title)
            session_id = conversation.get("id", "")
            if not session_id:
                raise RuntimeError("session creation returned no id")
        request_id = request_id or f"sdk-{uuid.uuid4().hex}"
        result = AskResult(session_id=session_id, request_id=request_id, content="", status="")
        has_final_answer = False
        complete = False

        async for event in self.ask_stream(
            question,
            session_id=session_id,
            request_id=request_id,
            session_override=session_override,
            tag_ids=tag_ids,
        ):
            event_type = event.get("type")
            raw_data = event.get("data")
            data: dict[str, Any] = raw_data if isinstance(raw_data, dict) else {}
            if event_type == "delta":
                chunk = _extract_delta(data)
                if chunk:
                    if not has_final_answer:
                        result.content += chunk
                    if on_delta is not None:
                        maybe = on_delta(chunk)
                        if maybe is not None:
                            await maybe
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

    async def cancel_answer(self, request_id: str) -> dict[str, Any]:
        return await self._request("cancel_answer", request_id=request_id)

    # --- Citations & Table QA ---

    async def get_citation(self, chunk_id: str) -> dict[str, Any]:
        return await self._request("citation", chunk_id=chunk_id)

    async def list_tables(self, knowledge_base_id: str) -> dict[str, Any]:
        return await self._request("list_tables", knowledge_base_id=knowledge_base_id)

    async def query_table(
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
        return await self._request("query_table", json=body, knowledge_base_id=knowledge_base_id)

    # --- OpenAI-Compatible Facade ---

    async def list_openai_models(self) -> dict[str, Any]:
        return await self._request("list_openai_models")

    async def chat_completions(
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
        return await self._request("chat_completions", json=body)

    async def chat_completions_stream(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        user: str | None = None,
        temperature: float | None = None,
        max_tokens: int | None = None,
        rag_options: dict[str, Any] | None = None,
    ) -> AsyncIterator[dict[str, Any]]:
        body: dict[str, Any] = {"model": model, "messages": messages, "stream": True}
        if user is not None:
            body["user"] = user
        if temperature is not None:
            body["temperature"] = temperature
        if max_tokens is not None:
            body["max_tokens"] = max_tokens
        if rag_options is not None:
            body["rag_options"] = rag_options
        async for event in self._stream_iter("chat_completions", json=body):
            yield event

    # --- Internal Transport Helpers ---

    async def _request(
        self,
        operation: str,
        *,
        json: Any = None,
        params: dict[str, str] | None = None,
        **path_args: str,
    ) -> Any:
        method, path = OPERATIONS[operation]
        url = _resolve_operation_url(self.base_url, RagClient._format_path(path, path_args))
        normalized_method = method.upper()
        has_body = json is not None and normalized_method not in ("GET", "HEAD")
        headers = self._headers("application/json", has_body=has_body)
        retryable = normalized_method in _RETRYABLE_METHODS
        max_attempts = (self._max_retries + 1) if retryable else 1

        for attempt in range(max_attempts):
            try:
                response = await self._http.request(
                    method,
                    url,
                    headers=headers,
                    json=json if has_body else None,
                    params=params,
                )
            except httpx.TransportError:
                if not retryable or attempt >= max_attempts - 1:
                    raise
                await asyncio.sleep(_compute_backoff_seconds(attempt, self._retry_base_delay))
                continue

            if retryable and response.status_code in _RETRYABLE_STATUSES and attempt < max_attempts - 1:
                retry_after = _parse_retry_after_seconds(response.headers.get("retry-after"))
                await response.aclose()
                wait = (
                    min(retry_after, _MAX_RETRY_DELAY_SECONDS)
                    if retry_after is not None
                    else _compute_backoff_seconds(attempt, self._retry_base_delay)
                )
                await asyncio.sleep(wait)
                continue

            return RagClient._decode(response)

        raise RagApiError(0, "retry_exhausted", "request failed after retries")

    async def _stream_iter(
        self,
        operation: str,
        *,
        json: Any = None,
        params: dict[str, str] | None = None,
        **path_args: str,
    ) -> AsyncIterator[dict[str, Any]]:
        method, path = OPERATIONS[operation]
        url = _resolve_operation_url(self.base_url, RagClient._format_path(path, path_args))
        normalized_method = method.upper()
        has_body = json is not None and normalized_method not in ("GET", "HEAD")
        headers = self._headers("text/event-stream", has_body=has_body)
        retryable = normalized_method in _RETRYABLE_METHODS
        max_attempts = (self._max_retries + 1) if retryable else 1

        for attempt in range(max_attempts):
            retry_wait: float | None = None
            stream_started = False
            try:
                async with self._http.stream(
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
                            await response.aread()
                            RagClient._decode_error(response)
                    else:
                        content_type = response.headers.get("content-type", "")
                        if "text/event-stream" not in content_type.lower():
                            raise RagApiError(
                                response.status_code,
                                "invalid_content_type",
                                f"expected an event stream, got {content_type!r}",
                            )
                        stream_started = True
                        async for event in _aiter_sse(response.aiter_lines()):
                            yield event
                        return
            except httpx.TransportError:
                if stream_started or not retryable or attempt >= max_attempts - 1:
                    raise
                retry_wait = _compute_backoff_seconds(attempt, self._retry_base_delay)

            if retry_wait is not None:
                await asyncio.sleep(retry_wait)

    def _headers(self, accept: str, *, has_body: bool = False) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self.api_key}",
            "Accept": accept,
        }
        if has_body:
            headers["Content-Type"] = "application/json"
        return headers


async def _aiter_sse(lines: AsyncIterator[str]) -> AsyncIterator[dict[str, Any]]:
    data: list[str] = []
    event_type: str | None = None
    event_id: str | None = None
    async for raw_line in lines:
        line = raw_line[:-1] if raw_line.endswith("\r") else raw_line
        if line == "":
            if data:
                payload = "\n".join(data)
                data = []
                if payload.strip() == "[DONE]":
                    return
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
        if payload.strip() != "[DONE]":
            yield _decode_event(payload, event_type=event_type, event_id=event_id)
