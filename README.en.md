# RAG Platform

[![CI](https://github.com/hzc19970630/rag-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/hzc19970630/rag-platform/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/hzc19970630/rag-platform)](https://github.com/hzc19970630/rag-platform/releases/latest)
[![License](https://img.shields.io/github/license/hzc19970630/rag-platform)](LICENSE)
[![Docs](https://img.shields.io/badge/docs-online-blue)](https://hzc19970630.github.io/rag-platform/)

[English](README.en.md) | [简体中文](README.md)

A self-hosted, multi-tenant RAG platform for internal knowledge bases. **Answers must carry evidence; permissions and upgrades must be auditable.**

Run it locally in one command (no model API key; deterministic local models):

```bash
git clone https://github.com/hzc19970630/rag-platform.git
cd rag-platform && cp .env.example .env && ./scripts/quickstart.sh
```

Open <http://localhost:5173>, create a knowledge base, upload `examples/demo/retrieval-handbook.md`, then ask:
“How does hybrid recall combine keyword and vector results?”. The answer carries citations, and the platform refuses when evidence is insufficient.

**Why this is not another RAG demo**

- **Evidence is a first-class citizen**: citation registration and validation, unauthorized-citation rejection, permission-negative tests, and refusal without evidence are all on the answer path.
- **Upgrades you can roll back**: per-knowledge-base vector-space migration (variant table + backfill + cutover/rollback), with a reproducible v0.1.0 → current release upgrade drill.
- **Reviewable governance**: tenant/KB RBAC, API keys, audit, quotas, and optional PostgreSQL RLS (ENABLE + FORCE).
- **Zero-config without a fork**: preset packs are data; defaults are copied at creation, tenants can clone/edit their own packs, and built-in packs stay read-only.
- **Integrable**: `stdio` MCP with 11 scoped tools, 3 authorization-checked Resources, 2 YAML-managed Prompts, per-key rate limiting, and `npx`/`uvx` launchers, plus TypeScript/Python SDKs.

**New in v0.6.0**: `B1` High Availability topology and failover drills (PostgreSQL streaming primary/standby + WAL archive + [promote-standby.sh](deploy/postgres/ha/promote-standby.sh) BM25 `REINDEX`, Valkey primary/replica + 3 Sentinels with fast `MemoryLimiter` degradation, 4-node MinIO `EC:2`, stdlib SSE/S3 active health-checking reverse proxy [cmd/edgeproxy](cmd/edgeproxy), and automated `make b1-acceptance` drills). See [CHANGELOG](CHANGELOG.md) for the full list.

> Current release: [v0.6.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.6.0) (includes HA topology `B1`, MCP enhancements `B22-B`, folder-level ACLs `B6-c`, OCR workbench `B7a`, and chunk revisions `B24`).
> Before production, read the [capability boundaries](#capability-boundaries) and [security policy](SECURITY.md): offline local OCR engines, Kubernetes/Helm, and multiple external connectors are not supported yet.

[Quickstart](docs/quickstart.md) · [Docs](https://hzc19970630.github.io/rag-platform/) · [Release](https://github.com/hzc19970630/rag-platform/releases/latest) · [Comparison](docs/comparison.md)

## Architecture

```mermaid
flowchart LR
    U[Browser] --> W[React admin]
    W --> A[Go API]
    A --> P[(PostgreSQL<br/>pgvector + ParadeDB)]
    A --> R[(Valkey / Asynq)]
    A --> S[(S3 / MinIO)]
    A --> D[docreader<br/>gRPC parser]
    A --> T[tablehouse<br/>Parquet / DuckDB]
    A --> L[Chat / Embedding / Rerank / VLM]
    R --> K[Go Worker]
    K --> P
    K --> S
    K --> D
    K --> T
    K --> L
```

The API owns authentication, authorization, knowledge bases, retrieval, answers, and SSE. The worker owns parsing, chunking, embedding, indexing, and projections. The parser runs in a restricted container, and raw files are read only through controlled interfaces. See [architecture](docs/architecture.md) for details.

## Quickstart

Prerequisites: Docker Engine/Desktop with Compose v2, and Git. The first build downloads images and dependencies and usually takes 5–15 minutes.

```bash
git clone https://github.com/hzc19970630/rag-platform.git
cd rag-platform
cp .env.example .env
./scripts/quickstart.sh
```

Open <http://localhost:5173>, click **Continue** on the development login panel, then:

1. Create a knowledge base.
2. Upload a Markdown/TXT/PDF document and wait for `EVIDENCE_READY`.
3. Open chat, ask about the document, and check the answer and citations.
4. Run the self-check to verify the whole chain:

```bash
./scripts/quickstart_check.sh
```

Stop the stack:

```bash
./scripts/quickstart.sh --down
```

The quickstart uses local deterministic models and the development identity, **for local evaluation only**. For production configuration, OIDC, real models, and object storage, see [quickstart](docs/quickstart.md) and the [operations manual](docs/operations.md).

## Capabilities

| Capability | Status | Notes |
| --- | --- | --- |
| Document ingestion | Available | PDF (digital and scanned/mixed via VLM), DOCX (with textboxes/charts/tables), XLSX/CSV, PPTX (with SmartArt/charts/image slides), Markdown, TXT, HTML, PNG/JPEG (10 registered formats) |
| Hybrid retrieval & planner | Available | `AdaptivePlanner` coordinates Evidence (BM25 + vector), Wiki, and Relation recall channels concurrently with RRF fusion and optional rerank |
| Large tables & Q&A tools | Available | `tablehouse` (S3 Parquet + DuckDB read-only SQL), tiered indexing, and built-in read-only Q&A tools with row-level citations |
| Retrieval quality loop | Available | Helpful/unhelpful feedback, citation clicks, evaluation import (plus tool-calling matrix) and regression alerts; high-risk changes require a recent evaluation |
| Zero-config presets | Available | Built-in general enterprise pack; defaults copied at creation; tenants can clone/import/edit their own packs; built-in packs are read-only |
| Citations and refusal | Available | Citations resolve to chunks, document versions, and table row spans; unauthorized or unregistered citations are rejected |
| Multi-tenancy and RBAC | Available | Owner/Admin/Editor/Viewer, API keys, OIDC/LDAP, audit, tenant quotas, and distributed Valkey rate limiting |
| Document lifecycle | Available | Resumable multipart/batch uploads, versions, re-parse, rollback, soft delete, retention cleanup |
| External data source | Available (single type) | `http_manifest` incremental sync, tombstones, SSRF protection, encrypted credentials |
| Wiki / relation projection | Available (optional) | Per-KB switch, batch epochs, and work-unit retries; projection failures do not block Evidence RAG |
| Async answers | Available | Worker generation, SSE resume, leases, terminal-state convergence |
| Vector-space migration | Available | Per-KB embedding model/dimension switch with rebuild → verify → cutover → rollback; the old space is kept until finalize |
| Browser E2E | Available | Playwright covers the main chain, admin console, accessibility, embedding migration entry, retrieval quality feedback, and presets |
| Observability | Available | Prometheus metrics, OTLP tracing, alert rules, Grafana dashboards |
| MCP / SDK | Available | `stdio` MCP (11 scoped tools, 3 Resources, 2 Prompts, per-key rate limits, `npx`/`uvx` wrappers) plus TypeScript/Python SDKs |
| Vision OCR & media | Partial | Vision transcription (`OCR_VISION_MODEL` or Organization Model Services) for scanned/mixed PDFs, PNG/JPEG/WEBP/BMP, embedded Office/Markdown/HTML images, and image slides with `ocr_cache`, plus a page-by-page OCR review and single-page retry workbench (`B7a`); skipped when unconfigured; no offline local OCR engine |
| More connectors & folder ACLs | Partial | `http_manifest` only (finance sources & S3 prioritized); folder trees, tags, and additive subtree-inherited folder-level ACLs (`B6-c`, `viewer/editor`) are available while org/department principals (`B6-d`) await customer trigger |
| Kubernetes/Helm | Not provided | Docker Compose is the official deployment today (with [ha.compose.yml](deploy/docker-compose/ha.compose.yml) single-region HA topology); Helm charts remain on the GA track |

## Release and verification

A `v*.*.*` tag triggers the release: full verification, image build and scan, CycloneDX SBOM, GHCR push, image digest and checksum signing, then a GitHub Release.

Download and verify release artifacts:

```bash
VERSION=v0.6.0
gh release download "$VERSION"
sha256sum -c SHA256SUMS

cosign verify-blob \
  --bundle SHA256SUMS.cosign.bundle \
  --certificate-identity "https://github.com/hzc19970630/rag-platform/.github/workflows/release.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  SHA256SUMS
```

Image signatures, digests, SBOMs, and upgrade/rollback steps are in the [release manual](docs/releases.md). Every release ships `release-manifest.txt`, SBOMs for both images, and `SHA256SUMS`.

## Documentation

Online docs: <https://hzc19970630.github.io/rag-platform/> (built from `docs/` by `.github/workflows/docs.yml`).

| Document | Content |
| --- | --- |
| [Quickstart](docs/quickstart.md) | One-command start, first question, common commands |
| [Troubleshooting](docs/troubleshooting.md) | Ports, models, parsing, migrations, containers |
| [Testing](docs/testing.md) | Go/frontend unit tests, Playwright E2E, CI gates |
| [Architecture](docs/architecture.md) | Components, ingestion, retrieval, tenant isolation, deployment |
| [Operations](docs/operations.md) | Migrations, backups, drills, metrics, alerts |
| [Release manual](docs/releases.md) | Artifact verification, upgrades, rollback |
| [API](docs/api.md) | OpenAPI contract and how to browse it |
| [Comparison](docs/comparison.md) | Positioning against Dify/RAGFlow and others |
| [Roadmap](ROADMAP.md) | Public capability plan |
| [Contributing](CONTRIBUTING.md) | Development, tests, commits, DCO |
| [Security](SECURITY.md) | Vulnerability reporting, supported versions, hardening |

Most prose documentation is currently in Chinese; the API contract and comparison matrix are English-first.

## Development

```bash
# Go checks (Docker works when no host Go is installed)
make test
make lint

# Frontend
cd web
npm ci
npm run codegen:check
npm test
npm run build
```

Contracts come first: HTTP DTOs and route inventories live in `contracts/httpapi`; `go run ./cmd/openapi` generates OpenAPI, and the frontend uses `openapi-typescript`. Regenerate and commit generated artifacts after contract changes.

> **UI style & interaction guideline**: The workbench UI follows [`taste-skill`](https://github.com/Leonxlnx/taste-skill) and [`ui-ux-pro-max-skill`](https://github.com/nextlevelbuilder/ui-ux-pro-max-skill). **For any future UI style overhaul, theme redesign, or interaction refactor, prioritize loading these two skills first** (see [DESIGN.md](DESIGN.md)).

Dependency direction and tenant filtering are enforced by static gates:

```bash
go run ./cmd/checkdeps
go run ./cmd/checktenancy
go run ./cmd/openapi -check
```

## Capability boundaries

- Scanned PDFs, images, and mixed scanned PDFs rely on a configured vision-capable chat model (`OCR_VISION_MODEL`, bounded to 10 pages per document by default); when unconfigured, OCR pages are explicitly recorded as skipped rather than failing silently, and no local offline OCR engine or dedicated human review workbench is bundled yet.
- A knowledge base has exactly one active embedding model and dimension at a time; switching uses migration + backfill + cutover/rollback. After `finalize`, old vectors are removed and only a backup can restore them.
- Rerank is off by default and must be enabled explicitly based on an evaluation set; built-in table Q&A tools auto-enable (`table_qa_enabled=auto`) on knowledge bases with table assets.
- Relation projection uses PostgreSQL relation tables; there is no separate graph database or standalone graph visualization UI.
- The only external connector is `http_manifest`; folder trees and tags are supported, whereas folder-level ACLs are deferred to POC entry.
- Compose is the official deployment today (including the single-region HA topology [ha.compose.yml](deploy/docker-compose/ha.compose.yml) and `make b1-acceptance` failover drills); Kubernetes/Helm and multi-region are not delivered.

See [architecture](docs/architecture.md) and the [roadmap](ROADMAP.md) for the full capability and limitation list.

## Security

Do not report vulnerabilities in public issues. Use GitHub's private vulnerability reporting; see [SECURITY.md](SECURITY.md). For production, at minimum disable the development identity, replace all placeholder credentials, enable OIDC, keep the data plane on a private network, and evaluate RLS enforce mode.

## License

This project is licensed under [MIT](LICENSE). Bundled third-party components keep their own licenses; before distribution, read [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.md) and the [license inventory](docs/licensing.md). ParadeDB and MinIO AGPL obligations need separate review (Redis was replaced by BSD-3-Clause Valkey 8.1).
