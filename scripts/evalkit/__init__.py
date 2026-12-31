"""Shared harness for the repository evaluation suites.

The M3 (authorized RAG) and M7 (graph versus RAG) scripts used to carry their
own HTTP client, polling helpers, multipart upload and report writer. They had
drifted apart: one authenticated with development headers, the other with a
login token, and only one validated its dataset before uploading. This package
holds the pieces both suites need so a fix or a new auth mode lands once.
"""

from .auth import (
    AUTH_MODES,
    AuthError,
    Credentials,
    add_auth_arguments,
    parse_actor_keys,
)
from .client import (
    Client,
    CONTENT_TYPES_BY_EXT,
    DEV_HEADERS,
    DEV_TENANT_ID,
    DEV_USER_ID,
    content_type_for_filename,
    dev_headers,
    multipart_body,
    parse_sse,
)
from .dataset import (
    BINARY_MAGIC_BY_EXT,
    DatasetError,
    load_fixture_bytes,
    load_set,
    marker_matches_content,
    resolve_fixture_path,
    validate_binary_magic,
    validate_common,
)
from .metrics import mean, percentile, rate
from .probes import PERMISSION_PROBES, run_permission_probes
from .report import base_url_for_report, resolve_report_path, write_report
from .semantic import (
    SemanticScore,
    extract_key_facts,
    normalize_answer_text,
    score_answer,
    score_key_fact_recall,
    score_semantic_f1,
    tokenize_bilingual,
)
from .stack import wait_document_ready, wait_for, wait_pipeline_status

__all__ = [
    "AUTH_MODES",
    "AuthError",
    "BINARY_MAGIC_BY_EXT",
    "CONTENT_TYPES_BY_EXT",
    "Client",
    "Credentials",
    "DEV_HEADERS",
    "DEV_TENANT_ID",
    "DEV_USER_ID",
    "DatasetError",
    "IntegrityFinding",
    "PERMISSION_PROBES",
    "SemanticScore",
    "add_auth_arguments",
    "base_url_for_report",
    "content_type_for_filename",
    "dev_headers",
    "evaluate_integrity",
    "extract_key_facts",
    "load_fixture_bytes",
    "load_set",
    "marker_matches_content",
    "mean",
    "multipart_body",
    "normalize_answer_text",
    "parse_actor_keys",
    "parse_sse",
    "percentile",
    "rate",
    "resolve_fixture_path",
    "resolve_report_path",
    "run_permission_probes",
    "score_answer",
    "score_key_fact_recall",
    "score_semantic_f1",
    "tokenize_bilingual",
    "validate_binary_magic",
    "validate_common",
    "validate_integrity_file",
    "wait_document_ready",
    "wait_for",
    "wait_pipeline_status",
    "write_report",
]


def __getattr__(name: str):
    if name in {"IntegrityFinding", "evaluate_integrity", "validate_integrity_file"}:
        from . import integrity

        return getattr(integrity, name)
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")
