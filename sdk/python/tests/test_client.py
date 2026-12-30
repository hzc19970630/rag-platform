import json

import httpx
import pytest

from rag_platform import RagApiError, RagClient
from rag_platform.client import _iter_sse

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
