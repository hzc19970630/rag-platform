import asyncio
import json
import time

import httpx
import pytest

from rag_platform import AsyncRagClient, RagApiError, RagClient
from rag_platform.client import _build_timeout, _iter_sse, _parse_retry_after_seconds

SSE = (
    'event: answer\nid: req-1:1\n'
    'data: {"request_id":"req-1","sequence":1,"type":"answer",'
    '"data":{"content":"answer text","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}\n\n'
    'event: complete\nid: req-1:2\n'
    'data: {"request_id":"req-1","sequence":2,"type":"complete",'
    '"data":{"status":"COMPLETED"}}\n\n'
).encode()


def handler(request: httpx.Request) -> httpx.Response:
    assert request.headers["authorization"] == "Bearer test-key"
    path = request.url.path
    if path.endswith("/knowledge-bases"):
        return httpx.Response(200, json={"items": [{"id": "kb1"}]})
    if path.endswith("/search"):
        body = json.loads(request.content.decode())
        if body.get("knowledgeBaseId") == "kb-forbidden":
            return httpx.Response(403, json={"error": "forbidden", "message": "outside scope"})
        return httpx.Response(200, json={"items": [{"chunkId": "c1"}]})
    if path.endswith("/sessions"):
        return httpx.Response(201, json={"id": "s1"})
    if path.endswith("/sessions/s1/messages"):
        return httpx.Response(200, content=SSE, headers={"content-type": "text/event-stream"})
    if path.endswith("/chunks/c1"):
        return httpx.Response(200, json={"chunkId": "c1", "content": "hello", "sourcePath": "doc.md"})
    if path.endswith("/documents/d1/status"):
        return httpx.Response(200, json={"contentReady": True})
    return httpx.Response(404, json={"error": "not_found"})


def client(**kwargs) -> RagClient:
    return RagClient(
        "http://test/api/v1",
        "test-key",
        retry_base_delay=0.001,
        transport=httpx.MockTransport(handler),
        **kwargs,
    )


def test_search_and_citation() -> None:
    with client() as api:
        evidence = api.search("hello", "kb1")
        assert evidence["items"][0]["chunkId"] == "c1"
        chunk = api.get_citation("c1")
        assert chunk["sourcePath"] == "doc.md"
        assert api.get_document_status("d1")["contentReady"] is True


def test_ask_reuses_session_and_streams_citations() -> None:
    with client() as api:
        result = api.ask("hello", session_id="s1", request_id="req-1")
        assert result.content == "answer text"
        assert result.status == "COMPLETED"
        assert result.citations[0]["chunkId"] == "c1"


def test_ask_creates_session_when_absent() -> None:
    with client() as api:
        result = api.ask("hello", knowledge_base_id="kb1", request_id="req-1")
        assert result.session_id == "s1"


def test_forbidden_knowledge_base() -> None:
    with client() as api:
        with pytest.raises(RagApiError) as error:
            api.search("hello", "kb-forbidden")
        assert error.value.status == 403
        assert error.value.code == "forbidden"


def test_stream_error_reads_unread_stream_body() -> None:
    class UnreadErrorStream(httpx.SyncByteStream):
        def __iter__(self):
            yield b'{"error":"rate_limited","message":"slow down"}'

    def stream_err_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(429, stream=UnreadErrorStream(), headers={"content-type": "application/json"})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(stream_err_handler)) as api:
        with pytest.raises(RagApiError) as error:
            api.ask("hello", session_id="s1", request_id="req-err")
        assert error.value.status == 429
        assert error.value.code == "rate_limited"
        assert error.value.message == "slow down"


def test_path_args_escaped_and_uuid_request_id() -> None:
    seen_raw_paths: list[bytes] = []
    seen_req_ids: list[str] = []

    def inspect_handler(request: httpx.Request) -> httpx.Response:
        seen_raw_paths.append(request.url.raw_path)
        if request.url.path.endswith("/messages"):
            body = json.loads(request.content.decode())
            seen_req_ids.append(body["requestId"])
            return httpx.Response(200, content=SSE, headers={"content-type": "text/event-stream"})
        return httpx.Response(200, json={"ok": True})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(inspect_handler)) as api:
        api.get_document_status("doc/1?x=2#frag")
        api.get_citation("../chunk/9")
        res = api.ask("hi", session_id="ses/1")

    assert seen_raw_paths[0] == b"/api/v1/documents/doc%2F1%3Fx%3D2%23frag/status"
    assert seen_raw_paths[1] == b"/api/v1/chunks/..%2Fchunk%2F9"
    assert seen_raw_paths[2] == b"/api/v1/sessions/ses%2F1/messages"
    assert len(seen_req_ids) == 1
    assert seen_req_ids[0].startswith("sdk-") and len(seen_req_ids[0]) == 36
    assert res.request_id == seen_req_ids[0]


def test_decode_error_handles_non_dict_and_nested_json() -> None:
    for body in (b"null", b'["err"]', b'"string error"', b"123"):
        def non_dict_handler(request: httpx.Request, payload: bytes = body) -> httpx.Response:
            return httpx.Response(500, content=payload, headers={"content-type": "application/json"})

        with RagClient(
            "http://test/api/v1",
            "test-key",
            retry_base_delay=0.001,
            transport=httpx.MockTransport(non_dict_handler),
        ) as api:
            with pytest.raises(RagApiError) as err:
                api.list_knowledge_bases()
            assert err.value.status == 500
            assert err.value.code == "http_error"

    def nested_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(400, json={"error": {"code": "bad_request", "message": "missing query"}})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        retry_base_delay=0.001,
        transport=httpx.MockTransport(nested_handler),
    ) as api:
        with pytest.raises(RagApiError) as err:
            api.list_knowledge_bases()
        assert err.value.status == 400
        assert err.value.code == "bad_request"
        assert err.value.message == "missing query"


def test_iter_sse_strips_at_most_one_leading_space_and_handles_invalid_json() -> None:
    # Multi-line JSON string literal with intentional leading spaces on line 2:
    # WHATWG SSE strips at most ONE leading space after "data:", preserving extra spaces.
    lines = iter(
        [
            "event: delta",
            'data: {"sequence": 1, "data": {"delta": "a\\n',
            'data:   b"}}',
            "",
        ]
    )
    # Note: multiline JSON split with raw newline is invalid JSON, so test multiline via valid JSON with
    # a 2-space indented key/value vs single leading space stripping on raw field parser:
    valid_lines = iter(
        [
            ": keepalive comment",
            "event: delta\r",
            'data:  {"sequence": 1, "data": {"delta": "  indented"}}\r',
            "\r",
            'data:{"sequence": 2, "type": "complete", "data": {"status": "COMPLETED"}}',
        ]
    )
    events = list(_iter_sse(valid_lines))
    assert len(events) == 2
    assert events[0]["type"] == "delta"
    assert events[0]["data"]["delta"] == "  indented"
    assert events[1]["type"] == "complete"

    # Verify _strip_single_leading_space strictly removes at most one space.
    from rag_platform.client import _strip_single_leading_space

    assert _strip_single_leading_space("  two") == " two"
    assert _strip_single_leading_space(" one") == "one"
    assert _strip_single_leading_space("none") == "none"
    assert _strip_single_leading_space("\ttab") == "\ttab"

    with pytest.raises(RagApiError) as err:
        list(_iter_sse(lines))
    assert err.value.code == "invalid_sse_event"


def test_ask_handles_delta_events_with_and_without_final_answer() -> None:
    delta_only_sse = (
        'event: delta\ndata: {"request_id":"req-d1","sequence":1,"data":{"delta":"Hello "}}\n\n'
        'event: delta\ndata: {"request_id":"req-d1","sequence":2,"type":"delta","data":{"text":"world"}}\n\n'
        'event: complete\ndata: {"request_id":"req-d1","sequence":3,"type":"complete","data":{"status":"COMPLETED"}}'
    ).encode()

    seen_deltas: list[str] = []

    def delta_only_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=delta_only_sse, headers={"content-type": "text/event-stream"})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(delta_only_handler)) as api:
        res = api.ask("hi", session_id="s1", request_id="req-d1", on_delta=seen_deltas.append)
    assert res.content == "Hello world"
    assert res.status == "COMPLETED"
    assert seen_deltas == ["Hello ", "world"]

    delta_and_answer_sse = (
        'event: delta\ndata: {"request_id":"req-d2","sequence":1,"type":"delta","data":{"delta":"Hello "}}\n\n'
        'event: answer\ndata: {"request_id":"req-d2","sequence":2,"type":"answer","data":{"content":"Hello world [1]","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}\n\n'
        'event: complete\ndata: {"request_id":"req-d2","sequence":3,"type":"complete","data":{"status":"COMPLETED"}}\n\n'
    ).encode()

    def delta_answer_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=delta_and_answer_sse, headers={"content-type": "text/event-stream"})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(delta_answer_handler)) as api:
        res2 = api.ask("hi", session_id="s1", request_id="req-d2")
    assert res2.content == "Hello world [1]"
    assert res2.citations == [{"chunkId": "c1"}]


def test_safe_get_retries_transient_errors_while_post_does_not() -> None:
    get_attempts = 0

    def flaky_get(request: httpx.Request) -> httpx.Response:
        nonlocal get_attempts
        get_attempts += 1
        if get_attempts == 1:
            return httpx.Response(503, json={"error": "unavailable"}, headers={"retry-after": "0"})
        if get_attempts == 2:
            raise httpx.ConnectError("transient socket reset", request=request)
        return httpx.Response(200, json={"items": [{"id": "kb-ok"}]})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=2,
        retry_base_delay=0.001,
        transport=httpx.MockTransport(flaky_get),
    ) as api:
        res = api.list_knowledge_bases()
    assert get_attempts == 3
    assert res["items"][0]["id"] == "kb-ok"

    # Exhausted retries raise RagApiError with final status.
    always_503_attempts = 0

    def always_503(request: httpx.Request) -> httpx.Response:
        nonlocal always_503_attempts
        always_503_attempts += 1
        return httpx.Response(503, json={"error": "unavailable"})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=2,
        retry_base_delay=0.001,
        transport=httpx.MockTransport(always_503),
    ) as api:
        with pytest.raises(RagApiError) as err:
            api.get_citation("c1")
        assert err.value.status == 503
    assert always_503_attempts == 3

    # Non-idempotent POST must not retry on 503.
    post_attempts = 0

    def post_503(request: httpx.Request) -> httpx.Response:
        nonlocal post_attempts
        post_attempts += 1
        return httpx.Response(503, json={"error": "unavailable"})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=2,
        retry_base_delay=0.001,
        transport=httpx.MockTransport(post_503),
    ) as api:
        with pytest.raises(RagApiError) as err:
            api.search("hello", "kb1")
        assert err.value.status == 503
    assert post_attempts == 1


def test_ask_ignores_post_complete_events_and_handles_non_finite_sequence() -> None:
    sse = (
        'event: delta\ndata: {"request_id":"r1","sequence":NaN,"type":"delta","data":{"delta":"ok"}}\n\n'
        'event: complete\ndata: {"request_id":"r1","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\n\n'
        'event: delta\ndata: {"request_id":"r1","sequence":3,"type":"delta","data":{"delta":"-trailing"}}\n\n'
    ).encode()
    deltas: list[str] = []

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=sse, headers={"content-type": "text/event-stream"})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(handler)) as api:
        res = api.ask("hi", session_id="s1", request_id="r1", on_delta=deltas.append)
    assert res.content == "ok"
    assert deltas == ["ok"]


def test_get_requests_omit_content_type_and_post_sets_json() -> None:
    seen: list[tuple[str, str, str | None]] = []

    def inspect_headers(request: httpx.Request) -> httpx.Response:
        seen.append((request.method, request.url.path, request.headers.get("content-type")))
        return httpx.Response(200, json={"items": []})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(inspect_headers)) as api:
        api.list_knowledge_bases()
        api.get_document_status("d1")
        api.search("hello", "kb1")

    assert seen[0][0] == "GET" and seen[0][2] is None
    assert seen[1][0] == "GET" and seen[1][2] is None
    assert seen[2][0] == "POST" and seen[2][2] == "application/json"


def test_stream_rejects_non_event_stream_content_type() -> None:
    def html_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=b"<html>oops</html>", headers={"content-type": "text/html"})

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(html_handler)) as api:
        with pytest.raises(RagApiError) as err:
            api.ask("hello", session_id="s1", request_id="req-html")
        assert err.value.code == "invalid_content_type"
        assert "event stream" in err.value.message


def _full_mock_handler(request: httpx.Request) -> httpx.Response:
    assert request.headers["authorization"] == "Bearer test-key"
    method = request.method.upper()
    path = request.url.path
    if method == "GET" and path == "/api/v1/knowledge-bases":
        return httpx.Response(200, json={"items": [{"id": "kb1"}]})
    if method == "GET" and path == "/api/v1/knowledge-bases/kb1":
        return httpx.Response(200, json={"id": "kb1", "name": "Engineering"})
    if method == "POST" and path == "/api/v1/knowledge-bases":
        body = json.loads(request.content.decode())
        return httpx.Response(201, json={"id": "kb-new", "name": body["name"]})
    if method == "DELETE" and path == "/api/v1/knowledge-bases/kb-new":
        return httpx.Response(204)
    if method == "GET" and path == "/api/v1/knowledge-bases/kb1/documents":
        assert request.url.params.get("limit") == "10"
        assert request.url.params.get("folder_id") == "fld-1"
        assert request.url.params.get("tag_ids") == "t1,t2"
        return httpx.Response(200, json={"items": [{"document": {"id": "doc1"}}], "hasMore": False})
    if method == "POST" and path == "/api/v1/knowledge-bases/kb1/documents":
        assert request.headers.get("idempotency-key") == "idem-1"
        assert "multipart/form-data" in (request.headers.get("content-type") or "")
        return httpx.Response(202, json={"document": {"id": "doc-uploaded"}})
    if method == "DELETE" and path == "/api/v1/documents/doc-uploaded":
        return httpx.Response(204)
    if method == "GET" and path == "/api/v1/knowledge-bases/kb1/folders":
        return httpx.Response(200, json={"items": [{"id": "fld-1", "name": "Policies"}]})
    if method == "POST" and path == "/api/v1/knowledge-bases/kb1/folders":
        return httpx.Response(201, json={"id": "fld-2", "name": "HR"})
    if method == "GET" and path == "/api/v1/knowledge-bases/kb1/tags":
        return httpx.Response(200, json={"items": [{"id": "t1", "name": "public"}]})
    if method == "POST" and path == "/api/v1/knowledge-bases/kb1/tags":
        return httpx.Response(201, json={"id": "t2", "name": "2026"})
    if method == "POST" and path == "/api/v1/search":
        return httpx.Response(200, json={"items": [{"chunkId": "c-fed"}]})
    if method == "GET" and path == "/api/v1/sessions":
        return httpx.Response(200, json={"items": [{"id": "s1"}]})
    if method == "POST" and path == "/api/v1/sessions":
        return httpx.Response(201, json={"id": "s2"})
    if method == "POST" and path == "/api/v1/sessions/s2/messages":
        stream_sse = (
            'event: delta\ndata: {"request_id":"req-s","sequence":1,"type":"delta","data":{"delta":"Hel"}}\n\n'
            'event: delta\ndata: {"request_id":"req-s","sequence":2,"type":"delta","data":{"delta":"lo [1]"}}\n\n'
            'event: answer\ndata: {"request_id":"req-s","sequence":3,"type":"answer","data":{"content":"Hello [1]","citations":[{"chunkId":"c1"}],"status":"COMPLETED"}}\n\n'
            'event: complete\ndata: {"request_id":"req-s","sequence":4,"type":"complete","data":{"status":"COMPLETED"}}\n\n'
        ).encode()
        return httpx.Response(200, content=stream_sse, headers={"content-type": "text/event-stream"})
    if method == "POST" and path == "/api/v1/requests/req-s/cancel":
        return httpx.Response(
            200,
            json={"requestId": "req-s", "status": "CANCELLED", "alreadyTerminal": False, "cancelledLocal": True},
        )
    if method == "GET" and path == "/api/v1/chunks/c1":
        return httpx.Response(200, json={"chunkId": "c1", "content": "quote"})
    if method == "GET" and path == "/api/v1/knowledge-bases/kb1/tables":
        return httpx.Response(200, json={"items": [{"id": "tbl-1", "sheet": "Q1"}]})
    if method == "POST" and path == "/api/v1/knowledge-bases/kb1/tables/query":
        return httpx.Response(200, json={"assetId": "tbl-1", "matchedRows": 3, "rows": []})
    if method == "GET" and path == "/v1/models":
        return httpx.Response(200, json={"object": "list", "data": [{"id": "kb:kb1", "object": "model"}]})
    if method == "POST" and path == "/v1/chat/completions":
        req_body = json.loads(request.content.decode())
        if req_body.get("stream"):
            sse = (
                'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"role":"assistant"}}]}\n\n'
                'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"content":"ok [1]"}}]}\n\n'
                'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"rag_status":"COMPLETED"}\n\n'
                "data: [DONE]\n\n"
            ).encode()
            return httpx.Response(200, content=sse, headers={"content-type": "text/event-stream"})
        return httpx.Response(
            200,
            json={
                "id": "chatcmpl-1",
                "object": "chat.completion",
                "created": 1,
                "model": "kb:kb1",
                "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok [1]"}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
                "rag_status": "COMPLETED",
            },
        )
    return httpx.Response(404, json={"error": "not_found"})


def test_sync_client_full_enterprise_workflows_and_ask_stream() -> None:
    with RagClient(
        "http://test/api/v1",
        "test-key",
        retry_base_delay=0.001,
        transport=httpx.MockTransport(_full_mock_handler),
    ) as api:
        assert api.get_knowledge_base("kb1")["name"] == "Engineering"
        assert api.create_knowledge_base("New KB")["id"] == "kb-new"
        api.delete_knowledge_base("kb-new")

        docs = api.list_documents("kb1", limit=10, folder_id="fld-1", tag_ids=["t1", "t2"])
        assert docs["items"][0]["document"]["id"] == "doc1"
        uploaded = api.upload_document(
            "kb1",
            "policy.md",
            b"# Policy",
            content_type="text/markdown",
            folder_id="fld-1",
            tag_ids=["t1"],
            idempotency_key="idem-1",
        )
        assert uploaded["document"]["id"] == "doc-uploaded"
        api.delete_document("doc-uploaded")

        assert api.list_folders("kb1")["items"][0]["id"] == "fld-1"
        assert api.create_folder("kb1", "HR")["id"] == "fld-2"
        assert api.list_tags("kb1")["items"][0]["id"] == "t1"
        assert api.create_tag("kb1", "2026")["id"] == "t2"

        fed = api.search_federated("revenue", knowledge_base_ids=["kb1", "kb2"], max_per_knowledge_base=2)
        assert fed["items"][0]["chunkId"] == "c-fed"

        assert api.list_sessions()["items"][0]["id"] == "s1"
        events = list(api.ask_stream("hello", knowledge_base_id="kb1", request_id="req-s"))
        assert [e["type"] for e in events] == ["delta", "delta", "answer", "complete"]

        cancel = api.cancel_answer("req-s")
        assert cancel["status"] == "CANCELLED" and cancel["cancelledLocal"] is True

        assert api.list_tables("kb1")["items"][0]["id"] == "tbl-1"
        assert api.query_table("kb1", "tbl-1", limit=5)["matchedRows"] == 3

        assert api.list_openai_models()["data"][0]["id"] == "kb:kb1"
        comp = api.chat_completions("kb:kb1", [{"role": "user", "content": "hi"}])
        assert comp["choices"][0]["message"]["content"] == "ok [1]"
        with pytest.raises(ValueError, match="chat_completions_stream"):
            api.chat_completions("kb:kb1", [{"role": "user", "content": "hi"}], stream=True)
        chunks = list(api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]))
        assert len(chunks) == 3
        assert chunks[1]["choices"][0]["delta"]["content"] == "ok [1]"
        assert chunks[2]["rag_status"] == "COMPLETED"


def test_async_client_full_workflows_and_ask_stream() -> None:
    async def run() -> None:
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            retry_base_delay=0.001,
            transport=httpx.MockTransport(_full_mock_handler),
        ) as api:
            assert (await api.list_knowledge_bases())["items"][0]["id"] == "kb1"
            assert (await api.get_knowledge_base("kb1"))["name"] == "Engineering"
            assert (await api.create_knowledge_base("Async KB"))["id"] == "kb-new"
            await api.delete_knowledge_base("kb-new")

            docs = await api.list_documents("kb1", limit=10, folder_id="fld-1", tag_ids=["t1", "t2"])
            assert docs["items"][0]["document"]["id"] == "doc1"
            uploaded = await api.upload_document(
                "kb1",
                "async.md",
                "# Async",
                content_type="text/markdown",
                idempotency_key="idem-1",
            )
            assert uploaded["document"]["id"] == "doc-uploaded"
            await api.delete_document("doc-uploaded")

            assert (await api.list_folders("kb1"))["items"][0]["id"] == "fld-1"
            assert (await api.create_folder("kb1", "HR"))["id"] == "fld-2"
            assert (await api.list_tags("kb1"))["items"][0]["id"] == "t1"
            assert (await api.create_tag("kb1", "2026"))["id"] == "t2"

            assert (await api.search("hello", "kb1"))["items"][0]["chunkId"] == "c-fed"
            assert (await api.search_federated("hello", knowledge_base_ids=["kb1"]))["items"][0]["chunkId"] == "c-fed"

            assert (await api.list_sessions())["items"][0]["id"] == "s1"

            streamed_types: list[str] = []
            async for event in api.ask_stream("hello", knowledge_base_id="kb1", request_id="req-s"):
                streamed_types.append(event["type"])
            assert streamed_types == ["delta", "delta", "answer", "complete"]

            deltas: list[str] = []
            res = await api.ask("hello", session_id="s2", request_id="req-s", on_delta=deltas.append)
            assert res.content == "Hello [1]"
            assert res.status == "COMPLETED"
            assert deltas == ["Hel", "lo [1]"]

            cancel = await api.cancel_answer("req-s")
            assert cancel["status"] == "CANCELLED"

            assert (await api.get_citation("c1"))["content"] == "quote"
            assert (await api.list_tables("kb1"))["items"][0]["id"] == "tbl-1"
            assert (await api.query_table("kb1", "tbl-1"))["matchedRows"] == 3

            assert (await api.list_openai_models())["data"][0]["id"] == "kb:kb1"
            comp = await api.chat_completions("kb:kb1", [{"role": "user", "content": "hi"}])
            assert comp["rag_status"] == "COMPLETED"
            with pytest.raises(ValueError, match="chat_completions_stream"):
                await api.chat_completions("kb:kb1", [{"role": "user", "content": "hi"}], stream=True)
            async_chunks = [c async for c in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}])]
            assert len(async_chunks) == 3
            assert async_chunks[1]["choices"][0]["delta"]["content"] == "ok [1]"

    asyncio.run(run())


def test_async_client_retries_transient_get_errors() -> None:
    attempts = 0

    def flaky_async_handler(request: httpx.Request) -> httpx.Response:
        nonlocal attempts
        attempts += 1
        if attempts == 1:
            return httpx.Response(503, json={"error": "unavailable"}, headers={"retry-after": "0"})
        return httpx.Response(200, json={"items": [{"id": "kb-async-ok"}]})

    async def run() -> None:
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            max_retries=2,
            retry_base_delay=0.001,
            transport=httpx.MockTransport(flaky_async_handler),
        ) as api:
            res = await api.list_knowledge_bases()
            assert res["items"][0]["id"] == "kb-async-ok"

    asyncio.run(run())
    assert attempts == 2


def test_rag_api_error_exposes_request_trace_and_retry_after_and_split_timeouts() -> None:
    def err_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            429,
            json={"error": "rate_limited", "message": "slow down"},
            headers={
                "x-request-id": "req-py-1",
                "x-trace-id": "trace-py-9",
                "retry-after": "15",
            },
        )

    with RagClient(
        "http://test/api/v1",
        "test-key",
        timeout=90.0,
        max_retries=0,
        transport=httpx.MockTransport(err_handler),
    ) as api:
        assert api._http.timeout == httpx.Timeout(connect=10.0, read=90.0, write=30.0, pool=10.0)
        with pytest.raises(RagApiError) as err:
            api.search("hello", "kb1")
        assert err.value.status == 429
        assert err.value.code == "rate_limited"
        assert err.value.request_id == "req-py-1"
        assert err.value.trace_id == "trace-py-9"
        assert err.value.retry_after == 15.0

    async def check_async() -> None:
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            timeout=120.0,
            max_retries=0,
            transport=httpx.MockTransport(err_handler),
        ) as api:
            assert api._http.timeout == httpx.Timeout(connect=10.0, read=120.0, write=30.0, pool=10.0)
            with pytest.raises(RagApiError) as err:
                await api.search("hello", "kb1")
            assert err.value.request_id == "req-py-1"
            assert err.value.trace_id == "trace-py-9"
            assert err.value.retry_after == 15.0

    asyncio.run(check_async())


def test_retry_after_uncapped_on_error_rejects_non_finite_and_clamps_auto_retry_sleep(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    assert _parse_retry_after_seconds("120") == 120.0
    assert _parse_retry_after_seconds("inf") is None
    assert _parse_retry_after_seconds("-inf") is None
    assert _parse_retry_after_seconds("nan") is None
    assert _parse_retry_after_seconds("-5") is None

    def large_retry_after_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            429,
            json={"error": "rate_limited", "message": "back off"},
            headers={"retry-after": "120"},
        )

    def inf_retry_after_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            429,
            json={"error": "rate_limited", "message": "bad header"},
            headers={"retry-after": "inf"},
        )

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=0,
        transport=httpx.MockTransport(large_retry_after_handler),
    ) as api:
        with pytest.raises(RagApiError) as err:
            api.search("hello", "kb1")
        assert err.value.retry_after == 120.0

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=0,
        transport=httpx.MockTransport(inf_retry_after_handler),
    ) as api:
        with pytest.raises(RagApiError) as err:
            api.search("hello", "kb1")
        assert err.value.retry_after is None

    sync_sleeps: list[float] = []
    monkeypatch.setattr(time, "sleep", sync_sleeps.append)
    sync_attempts = 0

    def flaky_sync(request: httpx.Request) -> httpx.Response:
        nonlocal sync_attempts
        sync_attempts += 1
        if sync_attempts == 1:
            return httpx.Response(429, json={"error": "rate_limited"}, headers={"retry-after": "120"})
        return httpx.Response(200, json={"items": [{"id": "kb-sync"}]})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=1,
        transport=httpx.MockTransport(flaky_sync),
    ) as api:
        res = api.list_knowledge_bases()
        assert res["items"][0]["id"] == "kb-sync"
    assert sync_sleeps == [30.0]

    async_sleeps: list[float] = []

    async def fake_async_sleep(seconds: float) -> None:
        async_sleeps.append(seconds)

    monkeypatch.setattr(asyncio, "sleep", fake_async_sleep)
    async_attempts = 0

    def flaky_async(request: httpx.Request) -> httpx.Response:
        nonlocal async_attempts
        async_attempts += 1
        if async_attempts == 1:
            return httpx.Response(429, json={"error": "rate_limited"}, headers={"retry-after": "120"})
        return httpx.Response(200, json={"items": [{"id": "kb-async"}]})

    async def run_async() -> None:
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            max_retries=1,
            transport=httpx.MockTransport(flaky_async),
        ) as api:
            res = await api.list_knowledge_bases()
            assert res["items"][0]["id"] == "kb-async"
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            max_retries=0,
            transport=httpx.MockTransport(large_retry_after_handler),
        ) as api:
            with pytest.raises(RagApiError) as err:
                await api.search("hello", "kb1")
            assert err.value.retry_after == 120.0

    asyncio.run(run_async())
    assert async_sleeps == [30.0]


def test_build_timeout_respects_small_caller_timeouts() -> None:
    assert _build_timeout(2.0) == httpx.Timeout(connect=2.0, read=2.0, write=2.0, pool=2.0)
    assert _build_timeout(15.0) == httpx.Timeout(connect=10.0, read=15.0, write=15.0, pool=10.0)
    assert _build_timeout(90.0) == httpx.Timeout(connect=10.0, read=90.0, write=30.0, pool=10.0)
    custom = httpx.Timeout(connect=1.5, read=5.0, write=3.0, pool=2.5)
    assert _build_timeout(custom) is custom

    with RagClient("http://test/api/v1", "test-key", timeout=2.0, transport=httpx.MockTransport(handler)) as api:
        assert api._http.timeout == httpx.Timeout(connect=2.0, read=2.0, write=2.0, pool=2.0)

    async def check_async_timeout() -> None:
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            timeout=2.0,
            transport=httpx.MockTransport(handler),
        ) as api:
            assert api._http.timeout == httpx.Timeout(connect=2.0, read=2.0, write=2.0, pool=2.0)

    asyncio.run(check_async_timeout())


def test_p0_7_sse_unicode_separators_keepalive_revocation_progress_reconnect_and_openai_errors(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from rag_platform.client import _iter_sse_lines_from_bytes

    # 1. Byte-stream SSE preserves U+2028/U+2029 inside JSON, handles split UTF-8 & CRLF, skips empty data: keepalive.
    raw = (
        '\ufeffevent: delta\r\ndata: {"type":"delta","sequence":1,"data":{"delta":"你好\u2028世界\u2029!"}}\r\n\r\n'
        "data:\r\n\r\n"
        'event: complete\ndata: {"type":"complete","sequence":2,"data":{"status":"COMPLETED"}}\n\n'
    ).encode("utf-8")
    # Split every 5 bytes to cut across multi-byte UTF-8 and CRLF boundaries.
    chunks = [raw[i : i + 5] for i in range(0, len(raw), 5)]
    parsed = list(_iter_sse(_iter_sse_lines_from_bytes(iter(chunks))))
    assert len(parsed) == 2
    assert parsed[0]["data"]["delta"] == "你好\u2028世界\u2029!"
    assert parsed[1]["type"] == "complete"

    # 2. thinking.revoked resets provisional deltas and invokes on_revoke (sync & async).
    revoked_sse = (
        'event: delta\ndata: {"request_id":"req-rv","sequence":1,"type":"delta","data":{"delta":"Leaked draft"}}\n\n'
        'event: thinking\ndata: {"request_id":"req-rv","sequence":2,"type":"thinking","data":{"revoked":true,"reason":"citation_rejected"}}\n\n'
        'event: answer\ndata: {"request_id":"req-rv","sequence":3,"type":"answer","data":{"content":"Refused.","status":"REFUSED"}}\n\n'
        'event: complete\ndata: {"request_id":"req-rv","sequence":4,"type":"complete","data":{"status":"REFUSED"}}\n\n'
    ).encode("utf-8")

    def revoke_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=revoked_sse)

    sync_revokes: list[str] = []
    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(revoke_handler)) as api:
        res = api.ask("q", session_id="s1", request_id="req-rv", on_revoke=sync_revokes.append)
        assert res.content == "Refused."
        assert res.status == "REFUSED"
        assert sync_revokes == ["citation_rejected"]

    # 3. Progress-resetting reconnects work across >3 windows and send Last-Event-ID.
    monkeypatch.setattr(time, "sleep", lambda _: None)
    seen_ids: list[str | None] = []
    step = 0

    def multi_window_handler(request: httpx.Request) -> httpx.Response:
        nonlocal step
        if request.url.path.endswith("/sessions/s1/messages"):
            body = (
                'event: delta\ndata: {"request_id":"req-mw","sequence":1,"type":"delta","data":{"delta":"w0-"}}\n\n'
                'event: error\ndata: {"request_id":"req-mw","sequence":0,"type":"error","data":{"code":"tail_timeout"}}\n\n'
            )
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body.encode("utf-8"))
        seen_ids.append(request.headers.get("last-event-id"))
        step += 1
        seq = step + 1
        if step < 5:
            body = (
                f'event: delta\ndata: {{"request_id":"req-mw","sequence":{seq},"type":"delta","data":{{"delta":"w{step}-"}}}}\n\n'
                'event: error\ndata: {"request_id":"req-mw","sequence":0,"type":"error","data":{"code":"tail_timeout"}}\n\n'
            )
        else:
            body = f'event: complete\ndata: {{"request_id":"req-mw","sequence":{seq},"type":"complete","data":{{"status":"COMPLETED"}}}}\n\n'
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body.encode("utf-8"))

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(multi_window_handler)) as api:
        mw = api.ask("long q", session_id="s1", request_id="req-mw")
        assert mw.content == "w0-w1-w2-w3-w4-"
        assert seen_ids == ["req-mw:1", "req-mw:2", "req-mw:3", "req-mw:4", "req-mw:5"]

    # 4. OpenAI chat_completions_stream raises RagApiError on mid-stream error frame.
    openai_err = (
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1","choices":[{"index":0,"delta":{"role":"assistant"}}]}\n\n'
        'data: {"error":{"code":"model_error","type":"server_error","message":"upstream failed"}}\n\n'
        "data: [DONE]\n\n"
    ).encode("utf-8")

    def openai_err_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=openai_err)

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(openai_err_handler)) as api:
        with pytest.raises(RagApiError) as err_info:
            list(api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]))
        assert err_info.value.code == "model_error"
        assert "upstream failed" in err_info.value.message

    # 5. Async client parity: revocation, OpenAI mid-stream error, and premature EOF error.
    async def run_async() -> None:
        async def noop_sleep(_: float) -> None:
            return None

        monkeypatch.setattr(asyncio, "sleep", noop_sleep)
        async_revokes: list[str] = []

        async def on_rev(reason: str) -> None:
            async_revokes.append(reason)

        async with AsyncRagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(revoke_handler)) as api:
            ares = await api.ask("q", session_id="s1", request_id="req-rv", on_revoke=on_rev)
            assert ares.content == "Refused."
            assert async_revokes == ["citation_rejected"]

        async with AsyncRagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(openai_err_handler)) as api:
            with pytest.raises(RagApiError) as aerr:
                async for _ in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]):
                    pass
            assert aerr.value.code == "model_error"

        trunc = b'event: delta\ndata: {"request_id":"req-tr","sequence":1,"type":"delta","data":{"delta":"cut"}}\n\n'
        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            transport=httpx.MockTransport(
                lambda _: httpx.Response(200, headers={"content-type": "text/event-stream"}, content=trunc)
            ),
        ) as api:
            with pytest.raises(RagApiError) as terr:
                async for _ in api.ask_stream("q", session_id="s1", request_id="req-tr"):
                    pass
            assert terr.value.code == "stream_incomplete"

    asyncio.run(run_async())


def test_p1_20_openai_truncation_event_error_override_and_replay_retry_cap(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(time, "sleep", lambda _: None)

    # 1. OpenAI chat_completions_stream rejects EOF without [DONE] with stream_incomplete (sync & async).
    missing_done = (
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1",'
        '"choices":[{"index":0,"delta":{"content":"partial"}}]}\n\n'
    ).encode("utf-8")

    def missing_done_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=missing_done)

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(missing_done_handler)) as api:
        seen = []
        with pytest.raises(RagApiError) as err:
            for chunk in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]):
                seen.append(chunk)
        assert len(seen) == 1
        assert err.value.code == "stream_incomplete"

    # 2. OpenAI chat_completions_stream rejects truncated JSON fragment at EOF (ignore_eof_partial=False).
    eof_partial = (
        'data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"kb:kb1",'
        '"choices":[{"index":0,"delta":{"content":"ok"}}]}\n\n'
        'data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"cut'
    ).encode("utf-8")

    def eof_partial_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=eof_partial)

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(eof_partial_handler)) as api:
        with pytest.raises(RagApiError) as err:
            list(api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]))
        assert err.value.code == "invalid_sse_event"

    # 3. event: error overrides JSON type and preserves raw_type as code fallback (ask_stream & chat_completions_stream).
    event_err_override = (
        'event: error\ndata: {"type":"rate_limit_error","message":"too many requests"}\n\n'
    ).encode("utf-8")

    def event_err_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=event_err_override)

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(event_err_handler)) as api:
        with pytest.raises(RagApiError) as ask_err:
            list(api.ask_stream("q", session_id="s1", request_id="req-e1"))
        assert ask_err.value.code == "rate_limit_error"
        assert "too many requests" in ask_err.value.message

        with pytest.raises(RagApiError) as oai_err:
            list(api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]))
        assert oai_err.value.code == "rate_limit_error"
        assert "too many requests" in oai_err.value.message

    # 4. ask_stream replay uses max_retries=0 so 503s cap at 5 consecutive replay GETs (no retry amplification).
    sync_post_calls = 0
    sync_replay_calls = 0

    def sync_replay_503(request: httpx.Request) -> httpx.Response:
        nonlocal sync_post_calls, sync_replay_calls
        if request.url.path.endswith("/sessions/s1/messages"):
            sync_post_calls += 1
            body = b'event: delta\ndata: {"request_id":"req-cap","sequence":1,"type":"delta","data":{"delta":"ok"}}\n\n'
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)
        sync_replay_calls += 1
        return httpx.Response(503, json={"error": "unavailable"})

    with RagClient(
        "http://test/api/v1",
        "test-key",
        max_retries=3,
        retry_base_delay=0.001,
        transport=httpx.MockTransport(sync_replay_503),
    ) as api:
        with pytest.raises(RagApiError) as cap_err:
            list(api.ask_stream("q", session_id="s1", request_id="req-cap"))
        assert cap_err.value.status == 503
    assert sync_post_calls == 1
    assert sync_replay_calls == 5

    # 5. Async parity for all P1-20 invariants.
    async def run_async() -> None:
        async def noop_sleep(_: float) -> None:
            return None

        monkeypatch.setattr(asyncio, "sleep", noop_sleep)

        async with AsyncRagClient(
            "http://test/api/v1", "test-key", transport=httpx.MockTransport(missing_done_handler)
        ) as api:
            with pytest.raises(RagApiError) as err:
                async for _ in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]):
                    pass
            assert err.value.code == "stream_incomplete"

        async with AsyncRagClient(
            "http://test/api/v1", "test-key", transport=httpx.MockTransport(eof_partial_handler)
        ) as api:
            with pytest.raises(RagApiError) as err:
                async for _ in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]):
                    pass
            assert err.value.code == "invalid_sse_event"

        async with AsyncRagClient(
            "http://test/api/v1", "test-key", transport=httpx.MockTransport(event_err_handler)
        ) as api:
            with pytest.raises(RagApiError) as ask_err:
                async for _ in api.ask_stream("q", session_id="s1", request_id="req-ae1"):
                    pass
            assert ask_err.value.code == "rate_limit_error"
            assert "too many requests" in ask_err.value.message

            with pytest.raises(RagApiError) as oai_err:
                async for _ in api.chat_completions_stream("kb:kb1", [{"role": "user", "content": "hi"}]):
                    pass
            assert oai_err.value.code == "rate_limit_error"

        async_post_calls = 0
        async_replay_calls = 0

        def async_replay_503(request: httpx.Request) -> httpx.Response:
            nonlocal async_post_calls, async_replay_calls
            if request.url.path.endswith("/sessions/s1/messages"):
                async_post_calls += 1
                body = b'event: delta\ndata: {"request_id":"req-acap","sequence":1,"type":"delta","data":{"delta":"ok"}}\n\n'
                return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)
            async_replay_calls += 1
            return httpx.Response(503, json={"error": "unavailable"})

        async with AsyncRagClient(
            "http://test/api/v1",
            "test-key",
            max_retries=3,
            retry_base_delay=0.001,
            transport=httpx.MockTransport(async_replay_503),
        ) as api:
            with pytest.raises(RagApiError) as cap_err:
                async for _ in api.ask_stream("q", session_id="s1", request_id="req-acap"):
                    pass
            assert cap_err.value.status == 503
        assert async_post_calls == 1
        assert async_replay_calls == 5

    asyncio.run(run_async())


def test_ask_stream_429_on_initial_post_fails_immediately_with_zero_events_calls(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(time, "sleep", lambda _: None)

    sync_paths: list[str] = []

    def rate_limited_post(request: httpx.Request) -> httpx.Response:
        sync_paths.append(request.url.path)
        return httpx.Response(
            429,
            json={"error": "rate_limited", "message": "slow down"},
            headers={"retry-after": "10"},
        )

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(rate_limited_post)) as api:
        with pytest.raises(RagApiError) as err:
            list(api.ask_stream("hello", session_id="s1", request_id="req-429-sync"))
        assert err.value.status == 429
        assert err.value.code == "rate_limited"
        assert err.value.retry_after == 10.0

    assert sync_paths == ["/api/v1/sessions/s1/messages"]

    # Confirm 429 during /events replay AFTER last_sequence > 0 still recovers.
    sync_replay_attempts = 0

    def sync_replay_429(request: httpx.Request) -> httpx.Response:
        nonlocal sync_replay_attempts
        if request.url.path.endswith("/sessions/s1/messages"):
            body = b'event: delta\ndata: {"request_id":"req-429-rec","sequence":1,"type":"delta","data":{"delta":"ok"}}\n\n'
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)
        sync_replay_attempts += 1
        if sync_replay_attempts == 1:
            return httpx.Response(429, json={"error": "rate_limited"})
        body = b'event: complete\ndata: {"request_id":"req-429-rec","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\n\n'
        return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)

    with RagClient("http://test/api/v1", "test-key", transport=httpx.MockTransport(sync_replay_429)) as api:
        res = api.ask("hello", session_id="s1", request_id="req-429-rec")
        assert res.content == "ok"
        assert res.status == "COMPLETED"
    assert sync_replay_attempts == 2

    # Async parity.
    async def run_async() -> None:
        async def noop_sleep(_: float) -> None:
            return None

        monkeypatch.setattr(asyncio, "sleep", noop_sleep)

        async_paths: list[str] = []

        def async_rate_limited_post(request: httpx.Request) -> httpx.Response:
            async_paths.append(request.url.path)
            return httpx.Response(
                429,
                json={"error": "rate_limited", "message": "slow down"},
                headers={"retry-after": "10"},
            )

        async with AsyncRagClient(
            "http://test/api/v1", "test-key", transport=httpx.MockTransport(async_rate_limited_post)
        ) as api:
            with pytest.raises(RagApiError) as aerr:
                async for _ in api.ask_stream("hello", session_id="s1", request_id="req-429-async"):
                    pass
            assert aerr.value.status == 429
            assert aerr.value.code == "rate_limited"
            assert aerr.value.retry_after == 10.0

        assert async_paths == ["/api/v1/sessions/s1/messages"]

        async_replay_attempts = 0

        def async_replay_429(request: httpx.Request) -> httpx.Response:
            nonlocal async_replay_attempts
            if request.url.path.endswith("/sessions/s1/messages"):
                body = b'event: delta\ndata: {"request_id":"req-429-arec","sequence":1,"type":"delta","data":{"delta":"ok"}}\n\n'
                return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)
            async_replay_attempts += 1
            if async_replay_attempts == 1:
                return httpx.Response(429, json={"error": "rate_limited"})
            body = b'event: complete\ndata: {"request_id":"req-429-arec","sequence":2,"type":"complete","data":{"status":"COMPLETED"}}\n\n'
            return httpx.Response(200, headers={"content-type": "text/event-stream"}, content=body)

        async with AsyncRagClient(
            "http://test/api/v1", "test-key", transport=httpx.MockTransport(async_replay_429)
        ) as api:
            ares = await api.ask("hello", session_id="s1", request_id="req-429-arec")
            assert ares.content == "ok"
            assert ares.status == "COMPLETED"
        assert async_replay_attempts == 2

    asyncio.run(run_async())
