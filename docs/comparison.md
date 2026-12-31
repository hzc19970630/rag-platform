# Comparison

This comparison is based on public repository metadata (GitHub API) and README/release
documentation read on **2026-12-29** (RAG Platform capabilities synced to **`main` / `v0.17.0` as of 2026-12-30**). Repository activity and versions change
quickly; verify the current state before procurement. It is **not a benchmark**:
no competitor was deployed, loaded with this repository's corpus, or measured
here. Star counts are a distribution signal, not a quality signal.

## Positioning

| Project | Primary focus | Best fit |
| --- | --- | --- |
| **RAG Platform** | Multi-tenant, evidence-grounded enterprise knowledge base with governance and operable ingestion | Teams that need citations, enforced refusal, tenant & source-item ACL isolation, GM/audit compliance, and a self-hosted deployment they can review |
| **WeKnora** | Tencent's open-source knowledge platform: RAG, reasoning agents, and a self-maintaining Wiki | Teams that want knowledge Q&A plus agents, skills, IM channels, and a Wiki in one product |
| **RAGFlow** | Agent-native context infrastructure (Go-rewritten v1.x backend) built on deep document understanding | Teams whose corpus is heavy on complex PDFs, scans, tables, and broad out-of-the-box data connectors |
| **Dify** | LLM application, Knowledge Pipeline, and agentic workflow platform with model/tool management | Teams building many LLM applications, visual ingestion/retrieval pipelines, and workflows |
| **Onyx** *(adjacent enterprise search)* | Enterprise AI workplace search & assistant with broad SaaS connector catalog and source-permission sync | Organizations prioritizing instant search across 40+ SaaS tools (Slack, Jira, Confluence, Google Drive, SharePoint) |
| **FastGPT** *(adjacent workflow/QA)* | Visual AI workflow orchestration with QA/FAQ dataset management and channel publishing | Teams combining visual agent/flow authoring with lightweight knowledge-base Q&A and IM/web widgets |
| **MaxKB** *(adjacent self-hosted QA)* | Lightweight, quick-deploy self-hosted enterprise QA knowledge base with embeddable web/IM bots | Teams seeking fast turnkey internal Q&A deployment with minimal operational overhead |
| **EdgeQuake** | Graph-RAG in Rust implementing the LightRAG algorithm: documents to entity/relation graph, six query modes, one binary plus Postgres | Teams that want LightRAG-style graph retrieval with a production wrapper (auth, SSO, audit, MCP) |
| **Auto-Ontology** | Semantic/ontology layer over structured data: NL-to-SQL, answerability checks, SQL validation/repair, MCP/API | Teams querying relational or lakehouse data where metric definitions and SQL provenance matter |
| **Semantica** | Graph-native context and knowledge-graph infrastructure: OWL/SHACL/SKOS, deterministic reasoning, W3C PROV-O, decision intelligence | Regulated teams needing ontology governance, reasoning, and audit over multi-source knowledge graphs |

## Project snapshot (synced 2026-12-29)

| Project | Stars | Latest version (source) | License | Last push | Deployment |
| --- | ---: | --- | --- | --- | --- |
| RAG Platform | 1 | v0.17.0+ (2026-12-30) | MIT (application); Valkey BSD-3-Clause; optional zero-AGPL `postgres_fts` / Apache-2.0 `opensearch`; ParadeDB/MinIO/Grafana AGPL reviewed separately | 2026-12-30 | Docker Compose (single-node + HA topology), Kubernetes / Helm v3 |
| WeKnora | 40,213 | v0.9.3 (2026-12-25) | MIT per README; GitHub API reports `NOASSERTION` | 2026-12-29 | Compose, Helm, Lite single binary, desktop |
| RAGFlow | 96,299 | v1.1.0 (2026-12-07; v1.x Go backend rewrite) | Apache-2.0 | 2026-12-29 | Compose; standalone single-process (v1.1.0); source build |
| Dify | 163,887 | 1.21.1 (2026-12-25; `2.0.0-beta.2` tagged) | Dify Open Source License (Apache-2.0 with additional conditions) | 2026-12-29 | Compose, cloud |
| EdgeQuake | 2,347 | v0.40.13 (2026-11-16) | Apache-2.0 | 2026-12-26 | Docker, single Rust binary + Postgres |
| Auto-Ontology | 21,122 | v1.5.0 (2026-12-22) | Apache-2.0 | 2026-12-28 | Compose, Helm |
| Semantica | 15,205 | v0.8.0 (2026-12-08) | MIT | 2026-12-28 | Docker, Kubernetes, Helm |

Repository metadata: GitHub API on 2026-12-29. Versions and capabilities: each
project's README and latest GitHub Release notes (Onyx, FastGPT, and MaxKB are
included in the positioning overview as notable self-hosted peers; check their
upstream repositories directly for current release metadata). "Not stated" means
the reviewed README/release note does not state it; it is not proof the
capability is absent.

## Capability matrix

Documentation-level comparison. No competitor was tested against this project's
corpus or acceptance criteria.

| Dimension | RAG Platform | WeKnora | RAGFlow | Dify |
| --- | --- | --- | --- | --- |
| Primary input | Documents & images: PDF (digital + scanned/mixed via VLM or offline CPU OCR), DOCX (tables/textboxes/charts), XLSX, CSV, PPTX (tables/SmartArt/charts/image slides), WPS Office (`.wps`/`.et`/`.dps` OOXML + legacy OLE2/RTF/HTML), Markdown, TXT, HTML, PNG/JPEG/WEBP/BMP (15 formats), plus `faq`-tagged paired Q&A evidence entries (`B26`); no audio yet | Documents (incl. WPS `.wps/.et/.dps`, XMind), images, audio/voice input (`v0.9.1`), web sources, IM; Wiki pages | Documents, scans, tables, sitemaps/web pages, 20+ external data connectors (v1.x) | Documents, web sources, and custom ingestion via Knowledge Pipeline |
| Knowledge model | Chunks with immutable revisions (`chunk_revisions`) + `faq_pair` evidence (`B26`) + `tablehouse` S3 Parquet/DuckDB table copies + optional Wiki (atomic generation cutover/rollback) & unit-based relation projection (`AdaptivePlanner` across all 3 planes) | Chunks (edit/diff/rollback) + Wiki pages (resumable plans, per-source citations) + Neo4j knowledge graph (GraphRAG) + cross-session memory | Chunks with template-based chunking; Knowledge Compilation (Wikis/Graphs/Trees/PageIndex/Mind Maps/Timelines); agentic multi-step retrieval | Knowledge Pipeline (visual parse/chunk/index pipelines) + retrieval nodes inside workflows |
| Answer provenance | Citation registration and validation (chunk revision pinning + table row spans); enforced refusal when evidence is insufficient; permission-negative evaluation; tamper-evident audit hash chain (`B8`, SHA-256 or SM3 `B31`) and signed W3C PROV-O JSON-LD/Turtle export + point-in-time snapshots (`B18`) | Citations with answer-to-passage & original-doc navigation; explicit refusal policy not documented | Citations with chunk visualization; evidence verification in agentic RAG; refusal policy not documented | Segment citations in chat/workflow responses; enforced refusal policy not documented |
| Multi-tenancy / auth | Tenant/KB RBAC, additive folder-level ACLs (`B6-c`) with department-tree & IdP group principals (`B6-d`), 3-mode connector source ACL mapping incl. fail-closed per-document `source_item_acl` (`D4`), OIDC claim mapping (`B3-B1`), SCIM 2.0 (`B3-B2`), LDAP (`B3`), default-off break-glass local admin (`B25`), API keys, tamper-evident audit + KMS/GM `SM2/SM3/SM4`/DLP/egress (`B8`/`B31`), legal holds/eDiscovery (`B32`), access reviews (`B33`), quotas, distributed Valkey rate limiting; application scoping plus PostgreSQL RLS (`ENABLE+FORCE`, 72 tenant + 4 child = 76 tables, operation-level short tx), static tenancy checks, and authorization revisions | Workspace RBAC with four roles, per-resource ownership, per-workspace audit; row-level isolation not documented | Multi-tenancy/RBAC/audit not documented in the reviewed README | RBAC and SSO in the enterprise edition; per-MCP-agent access control (`1.21.1`); row-level isolation/audit not documented |
| Model routing / re-embedding | Per-KB chat/rerank/embedding binding, tenant provider catalog, org-level hot-reloaded OCR mode/vision switch, variant vectors by (chunk, model, dimension) with managed migration (`build → verify → cutover → rollback`) and backfill CLI, per-org/KB token & estimated-cost budgets/alerts/hard caps, and ordered Chat/OCR fallback chains (`B41`) | 31 built-in vendors; model usage/cost tracing with alerts, spending limits, and up to 5 fallback chat models (`v0.9.3`); per-KB vector-space migration runbook not documented | Embedding model selection documented; dataset fallback isolation (`v1.1.0`); per-KB space migration runbook not documented | Model providers are first-class; per-KB vector-space migration not documented |
| Quality operations | Explicit helpful/unhelpful feedback, citation clicks, evaluation-report import, regression threshold with alerting, and a recent-eval gate before high-risk retrieval changes | Recall + BLEU/ROUGE evaluation documented | Evaluation tooling exists; inline feedback and a save-time regression gate are not documented | Annotation/evaluation features exist; a save-time regression gate is not documented |
| Zero-config presets | Versioned manifest pack copied into each KB at creation; tenant can clone/import/edit own packs; built-in packs immutable | Templates/onboarding documented; versioned tenant preset packs not documented | Chunking & Knowledge Compilation templates exist; versioned tenant preset packs not documented | App & Knowledge Pipeline templates exist; versioned tenant preset packs not documented |
| Async ingestion reliability | Outbox/inbox, stage state machine, idempotency, leases, dead letters, reconcile, version supersede fences; during reparse the previous ready version stays searchable until replacement finishes | Task queue and worker-pool governance; in-place reparse keeps old content searchable (`v0.9.3`); deep outbox/inbox primitives not documented | Go-rewritten v1.x backend pipeline and Syncer service | Knowledge Pipeline & workflow/task engine |
| Parsing / OCR | Dual-strategy vision-model parsing (`ocr`/`describe`/`layout`, org-level hot config, unlimited default pages), bundled air-gapped offline CPU OCR (`OCR_OFFLINE_MODE`, Tesseract 5 + optional RapidOCR ONNX, `B42`), and optional external heavy layout `ParserRouter` (`EXTERNAL_PARSER_PROVIDER=mineru\|docling\|generic_layout` with automatic local sandbox fallback) for scanned/mixed PDFs, PNG/JPEG/WEBP/BMP, WPS (`.wps/.et/.dps`), & Office/HTML/MD embedded media (`ocr_cache`), plus page-by-page OCR review & single-page retry drawer (`B7a`); `B7a-3` real-corpus quality gate and audio/ASR pending | Multimodal parsing, OCR preprocessing, image-vector retrieval, WPS/XMind/audio/EPUB/MHTML | DeepDoc layout analysis, OCR, and table recognition (CPU inference); MinerU, Unlimited-OCR-2 & PaddleOCR-VL-1.8 integrations (`v1.x`) | Knowledge Pipeline plugins (incl. external OCR/parser plugins) + built-in text extraction |
| Connectors | Built-in `http_manifest`, `s3` (MinIO/Ceph/OSS/OBS), `enterprise_dms` (Generic REST + Weaver/Landray OA + Documentum presets), `webdav` (`B7b`) + out-of-process `connector-plugin/v2` HTTP protocol (cursor pagination, HMAC-SHA256 signing, 3-mode source ACL mapping, `D4`) + 4 zero-dependency reference enterprise plugins in `examples/connector-plugins/` (Feishu, WeCom, DingTalk, Confluence/SharePoint); turnkey hosted SaaS connector marketplace remains out of core | 10+ sources: Feishu wiki/Drive, WeCom Drive (`v0.9.3`), Lark, Confluence, GitLab, Tencent IMA, Notion, Yuque, DingTalk Docs, Seafile, RSS | 20+ connectors in `v1.x` (file sources, S3/object storage, Confluence/Notion/Google Drive/SharePoint/sitemaps/BigQuery, etc.) | Knowledge Pipeline data source plugins (Notion, web crawlers, cloud drives, marketplace plugins) + Tools/MCP |
| Agent / workflow | Built-in read-only Q&A tools (`list_tables`/`table_query`/search) + unified MCP (`stdio` + hosted Streamable HTTP `/api/v1/mcp` & Legacy SSE `/api/v1/mcp/sse`, `B22-C`) with 21 tools (14 read incl. `search_federated` across up to 20 KBs + 7 opt-in gated write tools), 3 Resources, 2 Prompts, per-key `allowedMcpTools` allowlist (`B43`), per-key rate limits, `npx`/`uvx` wrappers; no general workflow builder or agent sandbox | Multi-agent collaboration, ReAct agent, tool-loop guard (`v0.9.3`), skills, sandboxes, browser handoff, memory, automations | Agent templates, Agent Skills, agentic RAG with thinking modes | Strong visual workflow, Knowledge Pipeline, and agent builder; Point-and-Talk canvas edits & MCP agent control (`1.21.1`) |
| Observability | Prometheus metrics, OTLP tracing, 25 alert rules (synced across Compose & Helm `PrometheusRule`), Alertmanager routing, Grafana dashboards, `/ops` MCP, budget/usage & quality views | Langfuse tracing for agent steps/pipelines; model cost & budget tracing (`v0.9.3`) | Basic monitoring (EE ingestion-log ClickHouse hook in `v1.1.0`) | Observability integrations |
| Browser E2E | Playwright coverage of the main chain, admin console, accessibility, embedding migration entry, retrieval quality feedback, and presets | Not documented | Not documented | Not documented |
| Deployment | Docker Compose (single-node + `B1` HA) and official Kubernetes Helm v3 Chart (`B2`, `values-prod.yaml` HA with stateless remote MCP & `extraVolumes`/`extraVolumeMounts`, `values-airgap.yaml`, PDB/HPA/NetworkPolicy, verified on k3s); no standalone single-process Lite binary or desktop app yet | Compose, Helm, Lite single binary, desktop | Compose, standalone single-process mode (`v1.1.0`), source build; no Helm in reviewed README | Compose, cloud |
| License | MIT; Valkey (BSD-3-Clause); zero-AGPL `postgres_fts` & Apache-2.0 `opensearch` options remove hard ParadeDB lock-in; retained ParadeDB/MinIO/Grafana (AGPL-3.0) are distribution decisions | MIT (README); check bundled components | Apache-2.0 | Custom license with conditions |
| Maturity | `v0.17.0` (public repository created 2026-11-03; pre-1.0, active) | Active, Tencent-backed, large community (`v0.9.3`) | Active, very large community (`v1.1.0` GA) | Mature ecosystem (`1.21.1` / `2.0-beta`) |

## Graph and ontology projects

Reviewed 2026-12-29 from GitHub metadata, upstream READMEs, and latest release notes. These projects are
adjacent to, not drop-in replacements for, document RAG. None was deployed,
loaded with this repository's corpus, or benchmarked here.

| Dimension | RAG Platform | EdgeQuake | Auto-Ontology | Semantica |
| --- | --- | --- | --- | --- |
| Primary input | 15 doc/image formats (incl. scanned PDF, WPS `.wps/.et/.dps`, Office media, CSV/XLSX tables, PNG/JPEG/WEBP/BMP) | Documents; PDF text (pdfium) and vision pipelines | Structured data + AO conversation memory (`v1.5.0`); 13 database engines (incl. Oracle & Fabric); no general doc ingestion | Files, web, SQL/lakehouse (Databricks, Snowflake, SAP), streams, Git, email, MCP |
| Knowledge model | Chunks (`chunk_revisions`) + `tablehouse` Parquet + optional Wiki & unit-based relation projection | Entity/relation graph (LightRAG) in Postgres with pgvector and Apache AGE | Ontology/catalog over schemas: terms, SQL attributes, semantic joins | RDF (Oxigraph/Blazegraph/Jena/RDF4J) and LPG (Neo4j/FalkorDB/AGE/Neptune); OWL/SHACL/SKOS; bi-temporal facts |
| Query interface | BM25 + vector + RRF, optional rerank; Q&A table SQL tools; citation validation and refusal | Six modes: naive, local, global, hybrid, mix, bypass; vector + graph traversal | NL-to-SQL; answerability; SQL validation/repair; MCP, Skills, REST | Graph traversal + semantic search; Datalog, Rete, SPARQL; REST, MCP |
| Answer provenance | Validated citations (chunk revision + table rows), B8 tamper-evident audit chain, W3C PROV-O JSON-LD/Turtle signed export with offline verifier, and point-in-time evidence snapshot queries (`B18`) | Sources included; answer-level citation validation/refusal not documented | SQL, rows, and reasoning steps returned; answerability refusal | W3C PROV-O on facts; JSON/CSV/RDF/JSON-LD export; decision intelligence lineage; answer-level citation/refusal not documented |
| Multi-tenancy and auth | Tenant/KB RBAC, folder ACLs (`B6-c`), department-tree & IdP group principals (`B6-d`), 3-mode source ACL mapping (`D4`), OIDC claims (`B3-B1`), SCIM 2.0 (`B3-B2`), LDAP (`B3`), break-glass local admin (`B25`), KMS/GM `SM2/SM3/SM4`/DLP/egress (`B8`/`B31`), legal holds (`B32`), access reviews (`B33`), API keys, quotas, PostgreSQL RLS (76 tables), static tenancy checks | Fail-closed workspace isolation, auth, SSO (Keycloak/OIDC), audit; write-only AES-256-GCM keys; row-level isolation not documented | Better Auth + RBAC; per-user MCP calls; multi-tenancy/audit not documented | API key enforcement on legacy `/build` (`v0.8.0`); multi-tenant/RBAC not documented |
| Async reliability | Outbox/inbox, stage state machine, leases, dead letters, reconcile, supersede fences | Batch ingestion; reliability primitives not documented | Ingestion worker; semantic compilation; reliability primitives not documented | Pipeline stages; reliability primitives not documented |
| Deployment | Compose (single-node + HA topology `B1`), Kubernetes / Helm v3 (`B2`, k3s verified) | Docker, single Rust binary + Postgres (multi-arch GHCR); Helm not documented in README | Compose, Helm | Docker/Kubernetes/Helm recommended for production |
| License | MIT | Apache-2.0 | Apache-2.0 | MIT |
| Maturity | `v0.17.0` | `v0.40.13`; active; self-published LightRAG comparison (n=200) | `v1.5.0`; NVIDIA-maintained; active; not accepting external contributions | `v0.8.0` (security & enterprise release); active; self-published v0.5.0 benchmarks |
| Tested here | M3/M7/B37/B40 self-evaluation | Not tested | Not tested | Not tested |

### Evidence notes

- **WeKnora**: [repository](https://github.com/Tencent/WeKnora), README on
  `main`, latest release `v0.9.3` (2026-12-25). GitHub API on 2026-12-29: 40,213
  stars, 5,804 forks, last push 2026-12-29. MIT per README; the API reports
  `NOASSERTION`. The README and `v0.9.x` release notes document workspace RBAC,
  per-workspace audit, multimodal parsing + image queries + voice input, WPS
  formats, chunk edit/diff/rollback, 10+ data sources (incl. WeCom Drive), IM
  channels, Compose/Helm/Lite/desktop deployment, Neo4j GraphRAG, model cost/usage
  budgets with fallback chat models, tool-loop stop, resumable Wiki recovery,
  skills/sandboxes, and recall + BLEU/ROUGE evaluation.
- **RAGFlow**: [repository](https://github.com/infiniflow/ragflow), README on
  `main`, latest GitHub Release `v1.1.0` (2026-12-07; README highlights `1.0.0`
  released 2026-11-06). GitHub API on 2026-12-29: 96,299 stars, 11,806 forks,
  last push 2026-12-29. Apache-2.0. The `v1.x` line includes a Go backend rewrite,
  20+ external data connectors, DeepDoc + MinerU / Unlimited-OCR-2 / PaddleOCR-VL-1.8
  document parsing options, Knowledge Compilation, thinking-mode Agentic RAG,
  and a standalone single-process deployment mode. The reviewed README does not
  document PostgreSQL-level row-level tenant isolation or tamper-evident audit chains.
- **Dify**: [repository](https://github.com/langgenius/dify), README on `main`,
  latest GitHub Release `1.21.1` (2026-12-25; `2.0.0-beta.2` tagged). GitHub API
  on 2026-12-29: 163,887 stars, 26,035 forks, last push 2026-12-29. The Dify Open
  Source License is based on Apache-2.0 with additional conditions; review it
  before redistribution. Dify offers **Knowledge Pipeline** for visual document
  ingestion, parsing, chunking, and retrieval pipelines alongside its workflow/agent
  canvas; release `1.21.1` highlights per-MCP-agent scoping and Point-and-Talk
  workflow edits; RBAC/SSO are described for the enterprise edition, while
  row-level tenant isolation, tamper-evident audit, and enforced refusal are not
  documented in the reviewed README.
- **Onyx, FastGPT & MaxKB** *(notable self-hosted peers)*: **Onyx** (formerly Danswer)
  specializes in enterprise workplace search with 40+ out-of-the-box SaaS connectors
  and upstream permission sync; **FastGPT** focuses on visual AI workflow authoring
  paired with QA/FAQ datasets and web/IM channel publishing; **MaxKB** emphasizes
  lightweight turnkey self-hosted Q&A bots. None was deployed or benchmarked here;
  verify their current upstream repositories directly when evaluating connector
  catalogs or low-overhead Q&A portals.
- **EdgeQuake**: [repository](https://github.com/raphaelmansuy/edgequake), README
  on `edgequake-main`, version `v0.40.13` (2026-11-16). GitHub API on 2026-12-29:
  2,347 stars, 278 forks, last push 2026-12-26; repository created 2025-12-21.
  Apache-2.0. Documents six query modes, Apache AGE + pgvector, PDF-to-LLM vision
  pipeline, SSO, audit, write-only AES-256-GCM keys, and fail-closed workspace
  isolation. No connector catalog or Helm deployment is documented in the README.
  The LightRAG comparison is self-published (n=200) and was not reproduced here.
- **Auto-Ontology**: [repository](https://github.com/NVIDIA/auto-ontology),
  README on `main`, latest GitHub Release `v1.5.0` (2026-12-22). GitHub API on
  2026-12-29: 21,122 stars, 2,041 forks, last push 2026-12-28; repository
  created 2026-04-27. Apache-2.0. NVIDIA maintains the project and does not accept
  external pull requests. It ingests 13 structured data engines (plus AO
  conversation memory in `v1.5.0`) and documents answerability, SQL
  validation/repair, semantic joins, Apache Ossie export, MCP, Compose, and Helm;
  multi-tenancy and audit are not documented.
- **Semantica**: [repository](https://github.com/semantica-agi/semantica),
  README on `main`, latest release `v0.8.0` (2026-12-08). GitHub API on
  2026-12-29: 15,205 stars, 1,830 forks, last push 2026-12-28. MIT. Documents
  polyglot RDF/LPG storage, OWL/SHACL/SKOS, Datalog/Rete/SPARQL, W3C PROV-O
  lineage, decision intelligence, bi-temporal facts, Databricks/Snowflake/SAP
  connectors, and `v0.8.0` security fixes. Multi-tenancy, RBAC, and answer-level
  citation/refusal are not documented. Its benchmarks are self-published (v0.5.0).
- **Not tested**: no source-code audit, deployment, corpus run, security test, or
  benchmark was performed against any competitor by this project. Rows are
  documentation review only; verify current upstream documentation before
  procurement.

## Where this project is stronger

- **Evidence discipline**: citation registration, validation (including immutable chunk revision pinning and table row spans), and enforced refusal are part of the answer path, not a UI convention.
- **Tenant, folder & source-item isolation depth**: application scoping plus PostgreSQL RLS (`ENABLE+FORCE` across 72 tenant and 4 child tables = 76 protected tables, operation-level short transactions), additive folder ACLs (`B6-c`) with department-tree & IdP group principals (`B6-d`), 3-mode connector source ACL mapping including fail-closed per-document `source_item_acl` (`D4`), OIDC group/role claim mapping (`B3-B1`), SCIM 2.0 (`B3-B2`), default-off break-glass local admin (`B25`), static tenancy checks, authorization revisions, periodic access reviews (`B33`), legal holds & verifiable eDiscovery exports (`B32`), KMS `v3` envelope encryption, pure-Go domestic GM `SM2/SM3/SM4` crypto-agility (`B31`), PII/DLP masking/blocking, model egress allowlist, and tamper-evident hash-chain audit (`B8`). None of the compared projects documents row-level isolation and regulated governance at this depth.
- **Operable asynchronous ingestion**: explicit stage state, outbox/inbox, leases, dead letters, reconciliation, version supersede fences, paired FAQ evidence splitting (`B26`), and resumable multipart uploads.
- **Searchable upgrades**: per-KB embedding spaces with a managed migration state machine (build → verify → cutover → rollback), a 1M-row ANN performance gate, and a tested expand-only upgrade path with a required backfill.
- **Quality loop tied to releases**: inline feedback, citation clicks, imported evaluation reports, regression alerting, and a save-time gate that requires a recent evaluation before high-risk retrieval changes.
- **Zero-config packages without engine forks**: versioned preset manifests are data; knowledge bases copy defaults at creation, and tenant operators can clone/edit their own packs while built-in packs stay immutable.
- **Reviewable delivery**: one OpenAPI source of truth (238 HTTP operations across 185 paths), generated TypeScript types, CycloneDX SBOM, cosign-signed images, signed W3C PROV-O JSON-LD/Turtle export & point-in-time snapshots (`B18`), offline verification scripts (`verify_audit_export.py`, `verify_provo_export.py`, `gm_verify.py`), official Kubernetes Helm v3 Chart (`B2`), upgrade/rollback runbooks, reproducible evaluation, and a Prometheus/Grafana/Alertmanager package (25 alert rules synced between Compose and Helm `PrometheusRule`).
- **Columnar table scale without full-table embeddings**: `tablehouse` (stateless S3 Parquet + isolated DuckDB read-only SQL) plus built-in Q&A table tools (`B40`) allow exact filtering and aggregation across million-row sheets with bounded tokens and row-level citations.
- **Auditable HA topology & pluggable zero-AGPL search without external vector/graph DBs**: PostgreSQL (`pgvector` + pluggable `SEARCH_BACKEND=paradedb|postgres_fts|opensearch`, streaming primary/standby in HA Compose), Valkey 8.1 Sentinel, object storage (`EC:2` / S3 / SeaweedFS), end-to-end token SSE streaming with DLP-safe buffering, and stateless `docreader` (plus optional MinerU/Docling `ParserRouter`) / `tablehouse` / `edgeproxy` components.

## Where this project is weaker

- **Real-corpus OCR gate & multimedia breadth**: now supports 15 formats (including domestic WPS `.wps/.et/.dps` via `B42`), paired FAQ evidence (`B26`), VLM OCR, a page-by-page OCR review & single-page retry drawer (`B7a`), immutable chunk revisions (`B24`), bundled air-gapped offline CPU OCR (`B42`), and an external heavy layout `ParserRouter` (`mineru`/`docling`/`generic_layout` with local fallback); still lacks built-in native DeepDoc inference without an external parser sidecar, image-to-image vector retrieval, audio/ASR ingestion, and the `B7a-3` real finance/healthcare scanned corpus benchmark gate. RAGFlow and WeKnora still lead in built-in multimedia breadth.
- **Turnkey SaaS connector breadth and IM channels**: four built-in connectors (`http_manifest`, `s3`, `enterprise_dms` with Generic REST / Weaver OA / Landray OA / Documentum presets, `webdav`), the `D4` `connector-plugin/v2` HTTP protocol (cursor pagination, HMAC-SHA256 signing, 3-mode source ACL mapping), and 4 reference enterprise plugins (`examples/connector-plugins/`: Feishu, WeCom, DingTalk, Confluence/SharePoint) are shipped; a large catalog of turnkey hosted SaaS connectors, IM bot channels, and embeddable web widgets are intentionally outside the core runtime. Onyx (40+ SaaS connectors with ACL sync), RAGFlow v1.x (20+ connectors), and WeKnora (10+ sources + IM channels) lead in turnkey connector catalogs.
- **Hardware HSM / domestic DB certification & vertical healthcare depth**: `B8` financial minimum compliance, `B18` W3C PROV-O & snapshots, `B31` pure-Go `SM2/SM3/SM4` crypto-agility & GM/T 0024 gateway template, `B32` legal holds/eDiscovery, `B33` access reviews, `B3-B1` OIDC claims, and `B3-B2` SCIM 2.0 are implemented; hardware HSM / GM/T 0018 SDF integration, certified openGauss/Kingbase production runtimes, external third-party penetration test reports, and `B23-V` healthcare PHI dictionaries remain pending (Semantica already ships built-in bi-temporal facts alongside W3C PROV-O).
- **Commercial billing & metering**: per-org/per-KB token and estimated-cost budgets, alerts, hard caps, and Chat/OCR fallback chains (`B41`) are implemented; SaaS commercial billing and packaging remain intentionally unbuilt before `B11` design-partner validation.
- **Application breadth**: built-in Q&A table tools, unified `stdio` + hosted remote Streamable HTTP / Legacy SSE MCP (`B22-C`, 21 tools incl. 7 opt-in gated write tools, `search_federated`, per-key `allowedMcpTools` allowlist `B43`), and TypeScript/Python SDKs exist; visual workflow canvases, general agent sandboxes, skills marketplaces, and cross-session user memory remain intentionally delegated to callers. Dify, WeKnora, and RAGFlow cover these directly.
- **Zero-configuration breadth**: the setup wizard, config preview, and a generic enterprise preset (`B23-G`) exist, while vertical industry packs (`B23-V` finance / healthcare) remain pending.
- **Deployment options**: Docker Compose (single-node + `B1` HA Compose) and an official Kubernetes Helm v3 Chart (`B2`, including `values-prod.yaml` & `values-airgap.yaml`, verified on k3s) are implemented; pre-packaged air-gapped tarball bundles (`H4`), single-process standalone mode (RAGFlow `v1.1.0`), Lite binary, and desktop apps (WeKnora) are not built.
- **Community/maturity**: much smaller than WeKnora, RAGFlow, or Dify. APIs and schemas may change before 1.0, and external independent benchmark reproduction (`B17`) is still open.
- **Distribution licensing**: the application is MIT, Redis has been replaced with BSD-3-Clause Valkey 8.1, and `SEARCH_BACKEND=postgres_fts`/`opensearch` plus S3/SeaweedFS provide zero-AGPL technical paths; any commercial/OEM distribution retaining ParadeDB, MinIO, or Grafana (AGPL-3.0) still requires legal review (`A2`).

## How to choose

- Choose **Dify** when the main problem is building and operating many LLM
  applications, Knowledge Pipelines, workflows, and agents.
- Choose **RAGFlow** when complex document parsing, OCR/MinerU, table extraction,
  and a broad turnkey connector catalog dominate.
- Choose **Onyx** when instant enterprise search across 40+ SaaS tools with
  turnkey permission sync is the primary goal; choose **FastGPT** or **MaxKB**
  for quick-deploy visual workflow or turnkey internal Q&A bots.
- Choose **WeKnora** when you want knowledge Q&A plus agents, skills, IM
  channels, and a Wiki in one product, and you value ecosystem breadth and
  day-one onboarding.
- Choose **RAG Platform** when the problem is governed enterprise knowledge:
  multi-tenant and per-document source ACL isolation, enforced citations and refusal,
  GM/financial auditability, reliable ingestion, and a deployment you can inspect
  and operate yourself.
- Choose **EdgeQuake** when LightRAG-style graph retrieval is the core requirement
  and a single-binary Postgres deployment with built-in auth, SSO, and audit matters.
- Choose **Auto-Ontology** when the data is mainly relational or lakehouse and the
  hard problem is metric definitions and correct NL-to-SQL.
- Choose **Semantica** when you need ontology governance, deterministic reasoning,
  and regulator-facing provenance over multi-source knowledge graphs.

For regulated private deployments, the decisive questions are usually not
feature counts but: can the vendor prove row-level isolation, can the answer be
traced to an authorized evidence chunk, can a deletion or permission change take
effect immediately, and can the delivered artifact pass a security review. This
project is optimized for those questions; WeKnora and RAGFlow are optimized for
breadth and document understanding.

EdgeQuake, Auto-Ontology, and Semantica are adjacent layers, not drop-in
replacements for an evidence-governed document RAG platform. They are not
mutually exclusive: a common pattern is to use a document platform for parsing
and this project for governed retrieval, citations, and tenant operations, or to
integrate graph/ontology engines through MCP.

## Reproducing claims

This repository publishes its evaluation sets, harness, and self-measured
reports. Metric definitions, gates, data validation, limitations, and the
one-command workflow are documented in [Evaluation](evaluation.md); the sets
live in [tests/eval](https://github.com/hzc19970630/rag-platform/tree/main/tests/eval).

```bash
make eval-validate   # offline: dataset validation + harness tests
make eval-suite      # realistic suite by default (use python3 scripts/eval_suite.py --suite m3,m7 for legacy sets) against a quickstart stack
make eval-public     # same run, redacted, reports in tests/eval/public
```

`make eval-validate` needs no stack. The other two need a running quickstart
deployment; a deployment with dev auth disabled also needs `--auth api-key` and
one API key per permission-probe identity. See
[Evaluation](evaluation.md) for the exact flags.

The reported numbers are this project's own measurements on synthetic fixtures.
They are not a third-party benchmark and do not measure competitor products.
The capability matrix above is a documentation review, not a benchmark; see the
evidence notes for sources, dates, and untested items. Competitor claims should
be verified with your own corpus and acceptance criteria; feature matrices are
not a substitute for a proof of concept.