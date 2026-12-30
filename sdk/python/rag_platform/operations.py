"""Operation paths used by the sync and async clients.

The paths mirror ``api/openapi/openapi.yaml``. ``tests/test_openapi_paths.py``
fails if a path or method disappears from the spec, which is the Python-side
drift check; the TypeScript SDK additionally generates full schema types.
"""

OPERATIONS: dict[str, tuple[str, str]] = {
    # Knowledge Bases
    "list_knowledge_bases": ("GET", "/knowledge-bases"),
    "get_knowledge_base": ("GET", "/knowledge-bases/{knowledge_base_id}"),
    "create_knowledge_base": ("POST", "/knowledge-bases"),
    "delete_knowledge_base": ("DELETE", "/knowledge-bases/{knowledge_base_id}"),
    # Documents
    "list_documents": ("GET", "/knowledge-bases/{knowledge_base_id}/documents"),
    "upload_document": ("POST", "/knowledge-bases/{knowledge_base_id}/documents"),
    "document_status": ("GET", "/documents/{document_id}/status"),
    "delete_document": ("DELETE", "/documents/{document_id}"),
    # Folders & Tags
    "list_folders": ("GET", "/knowledge-bases/{knowledge_base_id}/folders"),
    "create_folder": ("POST", "/knowledge-bases/{knowledge_base_id}/folders"),
    "list_tags": ("GET", "/knowledge-bases/{knowledge_base_id}/tags"),
    "create_tag": ("POST", "/knowledge-bases/{knowledge_base_id}/tags"),
    # Search
    "search": ("POST", "/search"),
    # Conversations & Streaming
    "create_session": ("POST", "/sessions"),
    "list_sessions": ("GET", "/sessions"),
    "ask": ("POST", "/sessions/{session_id}/messages"),
    "events": ("GET", "/requests/{request_id}/events"),
    "cancel_answer": ("POST", "/requests/{request_id}/cancel"),
    # Citations & Table QA
    "citation": ("GET", "/chunks/{chunk_id}"),
    "list_tables": ("GET", "/knowledge-bases/{knowledge_base_id}/tables"),
    "query_table": ("POST", "/knowledge-bases/{knowledge_base_id}/tables/query"),
    # OpenAI-Compatible Facade
    "list_openai_models": ("GET", "/v1/models"),
    "chat_completions": ("POST", "/v1/chat/completions"),
}

SPEC_PATHS: dict[str, tuple[str, str]] = {
    "list_knowledge_bases": ("get", "/api/v1/knowledge-bases"),
    "get_knowledge_base": ("get", "/api/v1/knowledge-bases/{id}"),
    "create_knowledge_base": ("post", "/api/v1/knowledge-bases"),
    "delete_knowledge_base": ("delete", "/api/v1/knowledge-bases/{id}"),
    "list_documents": ("get", "/api/v1/knowledge-bases/{id}/documents"),
    "upload_document": ("post", "/api/v1/knowledge-bases/{id}/documents"),
    "document_status": ("get", "/api/v1/documents/{id}/status"),
    "delete_document": ("delete", "/api/v1/documents/{id}"),
    "list_folders": ("get", "/api/v1/knowledge-bases/{id}/folders"),
    "create_folder": ("post", "/api/v1/knowledge-bases/{id}/folders"),
    "list_tags": ("get", "/api/v1/knowledge-bases/{id}/tags"),
    "create_tag": ("post", "/api/v1/knowledge-bases/{id}/tags"),
    "search": ("post", "/api/v1/search"),
    "create_session": ("post", "/api/v1/sessions"),
    "list_sessions": ("get", "/api/v1/sessions"),
    "ask": ("post", "/api/v1/sessions/{id}/messages"),
    "events": ("get", "/api/v1/requests/{requestID}/events"),
    "cancel_answer": ("post", "/api/v1/requests/{requestId}/cancel"),
    "citation": ("get", "/api/v1/chunks/{chunkID}"),
    "list_tables": ("get", "/api/v1/knowledge-bases/{id}/tables"),
    "query_table": ("post", "/api/v1/knowledge-bases/{id}/tables/query"),
    "list_openai_models": ("get", "/v1/models"),
    "chat_completions": ("post", "/v1/chat/completions"),
}
