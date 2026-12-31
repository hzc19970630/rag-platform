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
- **Reviewable governance**: tenant/KB/folder/department RBAC (`B6-c`/`B6-d`), 3-mode connector source ACL mapping & `connector-plugin/v2` (`D4`), OIDC claim mapping & SCIM 2.0 (`B3-B1`/`B3-B2`), default-off break-glass local bootstrap admin (`B25`), scoped API keys (`allowedMcpTools`), KMS envelope encryption, domestic GM `SM2/SM3/SM4` crypto-agility (`B31`), PII/DLP, model egress allowlist, tamper-evident hash-chain audit & signed W3C PROV-O export (`B8`/`B18`), legal holds & eDiscovery (`B32`), periodic access reviews (`B33`), quotas, and PostgreSQL RLS (`ENABLE+FORCE`, 72 tenant + 4 child = 76 tables).
- **Zero-config without a fork**: preset packs are data; defaults are copied at creation, tenants can clone/edit their own packs, and built-in packs stay read-only.
- **Integrable**: unified `stdio` + hosted remote Streamable HTTP / Legacy SSE MCP (`B22-C`, 21 tools incl. cross-KB `search_federated` and 7 opt-in gated write tools, 3 Resources, 2 Prompts, `allowedMcpTools` allowlists, per-key rate limits, `npx`/`uvx` launchers) plus TypeScript / Python SDKs.

**Highlights through v0.17.0**: building on the `v0.14.0` governance baseline (`B1` HA, `B2` Helm v3, `B3-B1`/`B3-B2` OIDC claims & SCIM 2.0, `B6-c`/`B6-d` folder & department-tree ACLs, `B7b` S3/OA/DMS/WebDAV connectors, `B8` financial compliance, `B18` W3C PROV-O, `B22-C` remote MCP, `B32`/`B33` legal holds & access reviews, `B41`–`B43` budgets/WPS+offline OCR/MCP allowlists), releases `v0.15.0`–`v0.17.0` add `B31` domestic GM `SM2/SM3/SM4` crypto-agility & GM/T 0024 gateway templates (`v0.15.0`), `B25` break-glass local bootstrap admin (`cmd/adminctl`) & `B26` paired FAQ first-class evidence entries (`v0.16.0`), and `D4` out-of-process `connector-plugin/v2` HTTP connector plugins (backward-compatible with `v1`, with cursor pagination, HMAC-SHA256 signing, and 4 zero-dependency reference plugins in `examples/connector-plugins/`) & 3-mode source ACL mapping (`v0.17.0`). See [CHANGELOG](CHANGELOG.md) for the full list.

> Current release: [v0.17.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.17.0).
> Before production or commercial redistribution, read the [capability boundaries](#capability-boundaries), [security policy](SECURITY.md), and [compliance baseline](docs/compliance-assessment.md): real-corpus OCR quality gates (`B7a-3`), hardware HSM/SDF integration, bundled SaaS/IM connector plugin implementations, industry packs (`B23-V`), and `AGPL-3.0` commercial legal sign-off (`A2`) remain customer-/distribution-triggered.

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
| Document ingestion | Available | PDF (digital and scanned/mixed via VLM/CPU OCR), DOCX (with textboxes/charts/tables), XLSX/CSV, PPTX (with SmartArt/charts/image slides), WPS (`.wps/.et/.dps`), Markdown, TXT, HTML, PNG/JPEG/WEBP/BMP (15 registered formats), plus `faq`-tagged paired Q&A evidence splitting & import/export (`B26`) |
| Hybrid retrieval & planner | Available | `AdaptivePlanner` coordinates Evidence (pluggable `SEARCH_BACKEND=paradedb\|postgres_fts\|opensearch` keyword + `pgvector` vector), Wiki, and Relation channels concurrently, plus cross-KB federated search (`search_federated` up to 20 KBs), tag-scoped search/chat, RRF fusion, and optional rerank |
| Large tables & Q&A tools | Available | `tablehouse` (S3 Parquet + DuckDB read-only SQL), tiered indexing, and built-in read-only Q&A tools with row-level citations |
| Retrieval quality loop | Available | Helpful/unhelpful feedback, citation clicks, evaluation import (plus tool-calling matrix) and regression alerts; high-risk changes require a recent evaluation |
| Zero-config presets | Available | Built-in general enterprise pack; defaults copied at creation; tenants can clone/import/edit their own packs; built-in packs are read-only |
| Citations and refusal | Available | Citations resolve to chunks (incl. immutable `chunkRevision`), document versions, and table row spans; unauthorized or unregistered citations are rejected; signed W3C PROV-O export & point-in-time snapshots (`B18`) |
| Multi-tenancy & governance | Available | Owner/Admin/Editor/Viewer, department/IdP-group & folder ACLs (`B6-c`/`B6-d`), per-document source ACLs (`D4`), OIDC claims & SCIM 2.0 (`B3-B1`/`B3-B2`), LDAP, default-off break-glass local admin (`B25`), KMS/GM `SM2/SM3/SM4`/DLP/egress/hash-chain audit (`B8`/`B31`), legal holds/eDiscovery (`B32`), access reviews (`B33`), and Valkey rate limiting |
| Document lifecycle | Available | Resumable multipart/batch uploads, versions, immutable chunk revisions (`B24`), re-parse, rollback, soft delete, legal holds, retention cleanup |
| External data sources & plugins | Available | Built-in `http_manifest`, `s3`, `enterprise_dms` (Generic REST / Weaver OA / Landray OA / Documentum presets), and `webdav` (`B7b`), plus out-of-process `connector-plugin/v2` HTTP plugins (cursor pagination, HMAC-SHA256 signing, 3-mode source ACL mapping, `D4`) and 4 zero-dependency reference plugins in `examples/connector-plugins/` (Feishu, WeCom, DingTalk, Confluence/SharePoint) |
| Wiki / relation projection | Available (optional) | Per-KB switch, batch epochs, and work-unit retries; projection failures do not block Evidence RAG |
| Streaming & async answers | Available | End-to-end token-level SSE streaming (`EventDelta` + fail-closed DLP buffering + stop button), worker async resume, leases, terminal-state convergence |
| Budgets & vector migration | Available | Org/KB token & estimated-cost warning/hard caps plus ordered Chat/OCR fallback chains (`B41`); per-KB embedding migration (`build → verify → cutover → rollback`) |
| Browser E2E | Available | Playwright covers the main chain, admin console, accessibility, embedding migration entry, retrieval quality feedback, and presets |
| Observability | Available | Prometheus metrics, OTLP tracing, 25 alert rules (synced between Compose & Helm `PrometheusRule`), Grafana dashboards |
| MCP / SDK | Available | Unified `stdio` + hosted remote Streamable HTTP & Legacy SSE MCP (21 tools incl. 7 opt-in gated write tools, 3 Resources, 2 Prompts, per-key `allowedMcpTools` allowlist, per-key rate limits, `npx`/`uvx` wrappers) plus TypeScript/Python SDKs |
| Vision / offline OCR & layout routing | Available (corpus gate pending) | Hot-reloaded VLM OCR (`OCR_VISION_MODEL`), bundled air-gapped offline CPU OCR (Tesseract 5 + optional RapidOCR, `OCR_OFFLINE_MODE`), optional external heavy layout `ParserRouter` (`mineru`/`docling`/`generic_layout` with automatic local fallback), `ocr_cache`, and `OcrReviewDrawer` page review/retry; `B7a-3` real-corpus quality gate pending |
| GM crypto & Xinchuang | Available (software layer) | `CRYPTO_PROFILE=sm` pure-Go `SM2/SM3/SM4` (SM3/HMAC-SM3 audit chains, `KMS_PROVIDER=sm2`, streaming `S3_SSE_MODE=sm4`, `gm_verify.py`) and GM/T 0024 (TLCP 1.1) gateway template (`B31`, see [GM/Xinchuang guide](docs/xinchuang-and-gm.md)); hardware HSM/SDF & certified domestic DBs remain customer-triggered |
| Kubernetes / Helm | Available | Official Helm v3 Chart (`deploy/helm/rag-platform`, `values-prod.yaml` HA with stateless remote MCP & `extraVolumes`/`extraVolumeMounts`, `values-airgap.yaml`, verified on k3s); air-gapped tarball packaging (`H4`) awaits customer trigger |

## Release and verification

A `v*.*.*` tag triggers the release: full verification, image build and scan, CycloneDX SBOM, GHCR push, image digest and checksum signing, then a GitHub Release.

Download and verify release artifacts:

```bash
VERSION=v0.17.0
gh release download "$VERSION"
sha256sum -c SHA256SUMS

cosign verify-blob \
  --bundle SHA256SUMS.cosign.bundle \
  --certificate-identity "https://github.com/hzc19970630/rag-platform/.github/workflows/release.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  SHA256SUMS
```

Image signatures, digests, SBOMs, and upgrade/rollback steps are in the [release manual](docs/releases.md). Every release ships `release-manifest.txt`, 10 per-architecture CycloneDX SBOMs for all 5 multi-arch (`linux/amd64`, `linux/arm64`) images (`api`, `docreader`, `tablehouse`, `mcp`, `web`), the web static tarball, six `rag-mcp` binaries, and `SHA256SUMS`.

## Documentation

Online docs: <https://hzc19970630.github.io/rag-platform/> (built from `docs/` by `.github/workflows/docs.yml`).

| Document | Content |
| --- | --- |
| [Quickstart](docs/quickstart.md) | One-command start, first question, common commands |
| [Troubleshooting](docs/troubleshooting.md) | Ports, models, parsing, migrations, containers |
| [Testing](docs/testing.md) | Go/frontend unit tests, Playwright E2E, CI gates |
| [Architecture](docs/architecture.md) | Components, ingestion, retrieval, tenant isolation, deployment |
| [Search Backends](docs/search-backends.md) | Pluggable `paradedb` / zero-AGPL `postgres_fts` / `opensearch` setup & migration |
| [Operations](docs/operations.md) | Migrations, backups, drills, metrics, alerts |
| [Kubernetes & Helm](docs/kubernetes.md) | Helm v3 deployment, NetworkPolicy, upgrades & rollback |
| [Compliance baseline](docs/compliance-assessment.md) | MLPS 2.0 Level-3 / ISO 27001 mapping & security checklist |
| [GM crypto & Xinchuang](docs/xinchuang-and-gm.md) | `SM2/SM3/SM4` crypto-agility, GM/T 0024 gateway, domestic stack notes |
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

- Scanned PDFs, images (`PNG`/`JPEG`/`WEBP`/`BMP`), WPS (`.wps`/`.et`/`.dps`), and mixed PDFs support VLM OCR (Organization Model Services hot config or `OCR_VISION_MODEL`), bundled offline CPU OCR (Tesseract 5 / optional RapidOCR, `OCR_OFFLINE_MODE`), and optional external heavy layout `ParserRouter` (`EXTERNAL_PARSER_PROVIDER=mineru|docling|generic_layout` with automatic local fallback) alongside `OcrReviewDrawer` page-by-page inspection/retry; audio/ASR ingestion and the `B7a-3` real finance/healthcare corpus quality gate remain pending.
- A knowledge base has exactly one active embedding model and dimension at a time; switching uses migration + backfill + cutover/rollback. After `finalize`, old vectors are removed and only a backup can restore them.
- Rerank is off by default and must be enabled explicitly based on an evaluation set; built-in table Q&A tools auto-enable (`table_qa_enabled=auto`) on knowledge bases with table assets.
- Relation projection uses PostgreSQL relation tables; there is no separate graph database or standalone graph visualization UI.
- Built-in connectors cover `http_manifest`, `s3`, `enterprise_dms`, and `webdav`, alongside folder trees, subtree folder ACLs (`B6-c`), department/IdP-group principals (`B6-d`), and `D4` out-of-process `connector-plugin/v2` HTTP plugins + 3-mode source ACL mapping (including fail-closed per-document `source_item_acl`); `examples/connector-plugins/` ships 4 zero-dependency reference plugins (Feishu, WeCom, DingTalk, Confluence/SharePoint) while keeping the core binary free of heavy SaaS SDKs.
- Pure-Go domestic GM cryptography (`CRYPTO_PROFILE=sm`, `SM2/SM3/SM4`, `KMS_PROVIDER=sm2`, `S3_SSE_MODE=sm4`), a GM/T 0024 (TLCP 1.1) gateway template (`B31`), and zero-extension `SEARCH_BACKEND=postgres_fts` are shipped; hardware HSM / GM/T 0018 SDF devices and production certification on domestic databases (openGauss/Kingbase) remain customer-triggered.
- Docker Compose (single-node + single-region HA [ha.compose.yml](deploy/docker-compose/ha.compose.yml)) and the official Kubernetes Helm v3 Chart ([deploy/helm/rag-platform](deploy/helm/rag-platform)) are both supported; multi-region active-active, air-gapped tarball image bundles (`H4`), industry vertical packs (`B23-V`), and `AGPL-3.0` commercial redistribution sign-off (`A2` when retaining ParadeDB, MinIO, or Grafana) are customer-triggered.

See [architecture](docs/architecture.md) and the [roadmap](ROADMAP.md) for the full capability and limitation list.

## Security

Do not report vulnerabilities in public issues. Use GitHub's private vulnerability reporting; see [SECURITY.md](SECURITY.md). For production, at minimum disable the development identity, replace all placeholder credentials, enable OIDC, keep the data plane on a private network, and evaluate RLS enforce mode.

## License

This project is licensed under [MIT](LICENSE). Bundled third-party components keep their own licenses; before distribution, read [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.md) and the [license inventory](docs/licensing.md). Redis was replaced by BSD-3-Clause Valkey 8.1, and `SEARCH_BACKEND=postgres_fts` (standard PostgreSQL GIN, zero AGPL) or `opensearch` (Apache-2.0) removes hard ParadeDB lock-in; any commercial redistribution retaining ParadeDB, MinIO, or Grafana (AGPL-3.0) requires separate legal review.
