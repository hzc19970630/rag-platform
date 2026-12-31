# Architecture

This document describes the runtime architecture, the ingestion and retrieval
paths, tenant isolation, and the reliability model. The longer design baseline is
in [DESIGN.md](https://github.com/hzc19970630/rag-platform/blob/main/DESIGN.md).

## Goals

- Turn digital documents into versioned, authorization-scoped evidence.
- Answer questions only from evidence the caller is allowed to read, with citations.
- Keep ingestion asynchronous and operable: retries, idempotency, dead letters, and
  reconciliation.
- Run as a modular monolith with a separately deployable parser and worker.
- Make tenant isolation explicit in the application and optionally enforce it in
  PostgreSQL.

## Non-goals

- Arbitrary agent workflow canvas, sandboxed code execution marketplace, or IM channel bots in the current release.
- A plugin for every storage or model vendor.
- Multi-region active-active clustering, external graph databases (Neo4j), or external vector databases (Milvus) before capacity evidence (`M8`). (Pluggable keyword search via `SEARCH_BACKEND=paradedb|postgres_fts|opensearch` is supported as an opt-in adapter; default remains `paradedb`.)
- Treating Wiki or graph projections as required for basic evidence RAG.

## Components

```mermaid
flowchart TB
    subgraph Client
        B[Browser]
    end

    subgraph Application
        W[React web]
        A[Go API]
        K[Go worker]
    end

    subgraph Data
        P[(PostgreSQL<br/>pgvector + ParadeDB)]
        R[(Valkey / Asynq)]
        S[(S3 / MinIO)]
    end

    subgraph Services
        D[docreader<br/>gRPC + VLM render]
        T[tablehouse<br/>Parquet / DuckDB]
        M[Chat / Embedding / Rerank / VLM]
    end

    B --> W
    W -->|REST + SSE| A
    A --> P
    A --> R
    A --> S
    A --> D
    A --> T
    A --> M
    R --> K
    K --> P
    K --> S
    K --> D
    K --> T
    K --> M
```

| Process | Responsibility | Scaling unit |
| --- | --- | --- |
| `web` | React SPA: knowledge bases, documents, chat, administration, operations | Static/CDN in production |
| `api` | Authentication, authorization, knowledge-base APIs, search, chat/SSE, operations, distributed Valkey rate limit | Stateless replicas |
| `worker` | Parse orchestration, vision OCR calls, chunking, embedding, indexing, projections, cleanup | Per queue |
| `docreader` | Restricted streaming document parsing over gRPC plus JPEG rendering / offline CPU OCR, with optional `ParserRouter` delegation to external heavy layout parsers (`mineru`/`docling`/`generic_layout`) | Stateless, bounded by `/spool` |
| `tablehouse` | Stateless S3 Parquet (`part-*.parquet` + `_manifest.json`) materialization and isolated DuckDB read-only SQL/filtering | Stateless replicas |
| PostgreSQL / Search | Metadata, evidence, vectors (`pgvector` HNSW incl. `0062` knowledge-index partial HNSW), keyword search (`paradedb` BM25 default, zero-AGPL `postgres_fts` GIN `0063`, or optional external `opensearch` via `MultiWriter`), projections, audit, outbox/inbox | Vertical first; replicas/OpenSearch scale-out as needed |
| Valkey/Asynq | Task queues, distributed rate limiting, authorization cache invalidation | Managed Valkey/Redis-compatible |
| S3/MinIO | Original files, multipart uploads, tablehouse Parquet partitions | Versioned object storage |

## Ingestion path

```mermaid
sequenceDiagram
    participant U as User
    participant A as API
    participant DB as PostgreSQL
    participant O as Outbox
    participant Q as Redis/Asynq
    participant W as Worker
    participant D as docreader

    U->>A: POST /knowledge-bases/:id/documents
    A->>A: authorize + validate format/size
    A->>D: store original object
    A->>DB: document + version + pipeline RUNNING
    A->>O: pipeline event (same transaction)
    O->>Q: publish task
    Q->>W: parse → normalize → chunk → embed → index
    W->>D: parse original
    W->>DB: stages, chunks, embeddings, evidence package
    W->>DB: version EVIDENCE_READY
    W->>O: completion event
    U->>A: poll document status
    A-->>U: pipeline status + stages
```

Key properties:

- The upload response is a pipeline handle, not a promise that parsing finished.
  Clients poll the document status or watch the document list.
- The outbox row is written in the same transaction as the state change. A crash
  after commit still results in publication.
- Tasks are idempotent: re-delivery does not create duplicate chunks or evidence.
- Only the current version in `EVIDENCE_READY` is searchable. Replacing a document
  retires the previous version from retrieval.
- A failed stage records a stable error code and can be retried from operations
  endpoints or the UI.

## Retrieval and answer path

```mermaid
sequenceDiagram
    participant C as Client
    participant A as API
    participant DB as PostgreSQL
    participant M as Model
    participant S as SSE

    C->>A: POST /search or POST /sessions/:id/messages
    A->>A: authenticate + authorize KB
    A->>DB: BM25 recall (tenant/KB/current version/EVIDENCE_READY)
    A->>DB: vector recall (same scope)
    A->>A: RRF fusion + chunk dedupe
    A->>A: collapse in-document duplicate text + per-document quota
    A->>A: optional rerank
    A->>DB: parent/neighbor expansion + final authorization
    A->>M: prompt with evidence only
    M-->>A: answer + citation IDs
    A->>A: validate citations against this run's evidence
    A->>S: status/references/answer/complete
    A->>DB: persist message, citations, events
    S-->>C: streamed events
```

- `AdaptivePlanner` dispatches Evidence (BM25 + vector) alongside Wiki and Relation recall channels concurrently when enabled and applicable, and merges hits with reciprocal rank fusion; built-in Q&A table tools (`list_tables`, `table_schema`, `table_query`) execute bounded queries against `tablehouse`.
- Evidence selection collapses identical text one document contributed more than
  once (repeated pages, copied blocks) and caps how many chunks one document may
  contribute (`max_per_document`, default 3, `0` disables). Identical text in
  *different* documents is kept: separate files agreeing is a source signal.
- Every query carries tenant, knowledge-base, current-version, and
  `EVIDENCE_READY` predicates. A second authorization pass runs before delivery.
- Citations are first-class data. The model can only cite registered evidence IDs;
  unresolvable or unauthorized citations are rejected.
- Insufficient evidence produces a refusal with `insufficient_evidence`, not a
  general-knowledge answer.
- Async and interactive answers support end-to-end token-level SSE streaming (`EventDelta` over `StreamingChatter`), with fail-closed `DLPOutputPolicyChecker` buffering whenever DLP `mask`/`block` policies are active and `turnOutputGuard` preventing silent fallback switching after the first token is emitted. Clients can abort in-flight streams or resume from `after`/`Last-Event-ID`; a worker restart produces a terminal event instead of a stream that never ends.

## Tenant isolation

```mermaid
flowchart LR
    P[Principal<br/>session or API key] --> S[Authorization scope]
    S --> T[Tenant]
    T --> K[Knowledge base membership]
    K --> Q[Scoped SQL]
    Q --> R[(PostgreSQL)]
    R -. optional .-> L[Row-level security]
```

Defense in depth:

1. Authentication establishes a principal and tenant.
2. Every knowledge-base operation resolves membership and action through
   `authz.AuthorizeResource` with a `ResourceTarget`; handlers never build
   policy paths or call the generic `Authorize` directly.
3. SQL queries inject `tenant_id` and knowledge-base scope; static checks reject new
   unscoped GORM paths.
4. Retrieval re-checks that chunks belong to the current version and the caller's
   authorized evidence set.
5. `TENANT_RLS_MODE=enforce` adds PostgreSQL row-level security (72 tenant tables + 4 child tables = 76 protected tables, including `document_source_acls` added in `v0.17.0`) with separate runtime
   roles (`rag_app` / `rag_maintenance`) for defense in depth, bound via operation-level short transactions (`InstallOperationTxCallbacks`) and explicit `InTx` so parallel recall never pins pool connections across whole requests. Production startup rejects `shadow`/`off` when
   `APP_ENV=production`.

## Reliability primitives

| Primitive | Purpose |
| --- | --- |
| Outbox | Publish tasks/events in the same transaction as state changes |
| Inbox/lease | Deduplicate and serialize task claims across workers |
| Idempotency key | Prevent duplicate uploads and repeated answer generation |
| Stage state machine | Track parse/normalize/chunk/embed/index progress and failures |
| Dead letters | Preserve failed tasks for inspection and replay |
| Reconcile | Repair expired leases and interrupted pipelines |
| Retention/cleanup | Purge soft-deleted documents and expired task history |

Wiki and relation projections are optional. They reuse the evidence pipeline and
authorization ports, run on a separate queue, and never block evidence RAG when they
fail. Relation extraction is split into durable work units (one evidence-package
batch each) so a large knowledge base builds concurrently and a failed batch is
retried alone; the join stage merges cached unit results without calling the model.
See [DESIGN.md](https://github.com/hzc19970630/rag-platform/blob/main/DESIGN.md) for the projection join semantics.

## Deployment

Supported deployments are Docker Compose and Kubernetes / Helm v3:

- `deploy/docker-compose/docker-compose.yml`: local development stack.
- `deploy/docker-compose/quickstart.compose.yml`: local-only overlay with development identity and deterministic models.
- `deploy/docker-compose/ha.compose.yml`: single-region high availability topology (`B1`) with streaming PostgreSQL primary/standby, Valkey Sentinel, 4-node MinIO `EC:2`, dual API/Worker replicas, and `cmd/edgeproxy`.
- `deploy/docker-compose/release.compose.yml`: pinned multi-arch release images for `api`, `docreader`, `tablehouse`, and `web` (`nginx-unprivileged` on port `8080`); `web` is also shipped as a static tarball (`rag-platform-web-<version>.tar.gz`) for external Nginx/CDN hosting.
- `deploy/helm/rag-platform`: official Kubernetes Helm v3 Chart (`B2`) with `values-prod.yaml` (HA + strict RLS + NetworkPolicy + PDB/HPA) and `values-airgap.yaml` (`OCR_OFFLINE_MODE=only`), verified on k3s (see [Kubernetes](kubernetes.md)).

> **Web UI Design Guideline:** The frontend workbench UI (`web/`) follows Apple HIG spatial aesthetics alongside [`taste-skill`](https://github.com/Leonxlnx/taste-skill) and [`ui-ux-pro-max-skill`](https://github.com/nextlevelbuilder/ui-ux-pro-max-skill) (minimal neutral surfaces, liquid-glass navigation chrome with reduced-transparency fallback, WCAG 2.1 AA contrast & keyboard navigation, CJK IME composition safety, and token parity across light/dark modes). Future UI style overhauls must **prioritize loading both skills first**; see [DESIGN.md §4.6](https://github.com/hzc19970630/rag-platform/blob/main/DESIGN.md).

All 5 multi-arch (`linux/amd64,linux/arm64`) release images (`api`, `docreader`, `tablehouse`, `mcp`, `web`) are Trivy-scanned, published with 10 per-arch CycloneDX SBOMs, and signed with cosign.
Upgrade order is migrate → backfill-embeddings → docreader/tablehouse → worker → api → web. See
[Releases](releases.md) and [Operations](operations.md).

## Capability boundaries

- Vision OCR (configured in Organization Model Services or via deployment `OCR_VISION_MODEL` fallback), bundled air-gapped offline CPU OCR (`OCR_OFFLINE_MODE`, Tesseract 5 + optional RapidOCR ONNX, `B42`), and an optional external heavy layout `ParserRouter` (`EXTERNAL_PARSER_PROVIDER=mineru|docling|generic_layout`, guarded by `egress`/`resilience` with automatic local sandbox fallback) support scanned/mixed PDFs, PNG/JPEG/WEBP/BMP, `.wps`/`.et`/`.dps`, embedded media images, and image-slide PPTX with `ocr_cache` and a page-by-page OCR review / single-page retry drawer (`B7a`); the `B7a-3` real finance/healthcare corpus quality gate and audio/ASR ingestion remain pending.
- One active embedding model/dimension per knowledge base at a time; switching uses a managed migration (build → verify → cutover → rollback). Ordered per-KB Chat/OCR fallback chains and non-billing token/cost budgets are supported (`B41`).
- Rerank is opt-in and off by default; built-in table tools auto-trigger when table assets exist.
- Four built-in connectors (`http_manifest`, `s3`, `enterprise_dms` with Weaver OA / Landray OA / Documentum REST presets, and `webdav`) plus out-of-process `connector-plugin/v2` HTTP plugins (`D4`, cursor pagination, `deletedExternalIds`, HMAC-SHA256 signing, per-plugin circuit breaker, 100% `v1` compatible, with 4 zero-dependency reference enterprise plugins in `examples/connector-plugins/` for Feishu, WeCom, DingTalk, and Confluence/SharePoint) support incremental sync, optional `targetFolderId` (inheriting `B6-c` subtree folder ACLs and `B6-d` department/IdP-group principals), 3-mode source ACL mapping (`knowledge_base`, `external_group_mapping`, and fail-closed per-document `source_item_acl` enforced across retrieval, chat, preview, tables, projections, and provenance), encrypted credentials (via KMS `v3` / `v3-sm4` envelopes), and `B32` legal-hold-resilient tombstones; explicit deny semantics remain out of scope for the core bundle.
- `B8` financial minimum compliance (KMS, S3 SSE, tamper-evident audit hash chain, PII/DLP, model egress/IMDS allowlist), `B18` signed W3C PROV-O export & point-in-time snapshots, `B25` default-off break-glass local bootstrap admin (`cmd/adminctl`), `B26` paired FAQ first-class evidence entries, `B31` pure-Go domestic GM cryptography (`CRYPTO_PROFILE=sm`, `SM2/SM3/SM4`, `KMS_PROVIDER=sm2`, streaming `S3_SSE_MODE=sm4`, GM/T 0024 gateway template), `B32` legal holds/eDiscovery, and `B33` access reviews are built in; hardware HSM / GM/T 0018 SDF integration, certified domestic DBs (openGauss/Kingbase), `B23-V` vertical packs, and `A2` AGPL commercial legal review (when retaining ParadeDB/MinIO/Grafana; zero-AGPL `SEARCH_BACKEND=postgres_fts`/`opensearch` and S3/SeaweedFS are available) remain customer-triggered.
- Unified MCP (`stdio` + hosted remote Streamable HTTP & Legacy SSE, 21 tools incl. `search_federated` and 7 opt-in gated write tools, `allowedMcpTools` per-key allowlist) and TypeScript/Python SDKs are supported; Kafka, Milvus, and Neo4j are not part of the current runtime (external OpenSearch keyword search is opt-in via `SEARCH_BACKEND=opensearch`, see [Search Backends](search-backends.md)).

These boundaries are intentional: the platform prefers a small, testable core over
feature-count parity.
