# Roadmap

This is a public, capability-level roadmap. It is not a commitment to dates or
scope. Items move based on user feedback, security findings, and deployment
evidence. Detailed acceptance criteria live in the issue tracker.

## Direction

Build a governed knowledge engine that is **integrated, reviewable, and
vertically deliverable**, not a broader agent platform.

- **Evidence is enforced**: citations point to authorized evidence, and the
  answer path refuses when evidence is insufficient.
- **Permissions are part of retrieval**: application scoping plus PostgreSQL
  row-level security, static tenancy checks, and immediate revocation.
- **The delivery is reviewable**: one OpenAPI source of truth, SBOM, signed
  images, upgrade/rollback runbooks, and reproducible evaluation.
- **Vertical differences are data, not forks**: preset packs carry parsing,
  retrieval, terminology, permission, masking, and evaluation defaults.

Success is measured by four outcomes rather than feature counts: first security
review pass rate, time to first cited answer in a POC, permission-negative test
pass rate, and delivery-artifact completeness.

Verticals are sequenced: **finance first, healthcare second**.

Delivery sequencing is demand-led: self-verifiable product gaps come first;
commercial packaging, licensing, pricing, and hosted operations start only after
a paid POC or design partner is signed.

## Now — corpus benchmarks, vertical packs, and commercial readiness (`v0.17.0+` baseline)

Delivered core platform, ecosystem & governance capabilities (`B1` HA + CloudNativePG/Patroni PostgreSQL failover manifests, `B2` Helm v3/Kubernetes with IRSA & CA hardening, `B3-B1` OIDC claim mapping, `B3-B2` SCIM 2.0, `B6-c`/`B6-d` folder & department-tree ACLs, `B7b` S3/enterprise DMS/WebDAV connectors, `B8` financial compliance minimum with KMS/DLP/egress/hash-chain audit & cross-replica Redis Pub/Sub invalidation, `B18` signed W3C PROV-O export & point-in-time snapshots, `B22-C` hosted remote HTTP/SSE MCP & federated search/gated write tools, `B24` immutable chunk revisions, `B25` break-glass local bootstrap admin, `B26` paired FAQ first-class evidence entries, `B31` pure-Go `SM2/SM3/SM4` crypto-agility & GM/T 0024 gateway template, `B32` legal holds & eDiscovery, `B33` periodic access reviews, `B41`–`B43` token/cost budgets, fallback chains, WPS + offline CPU OCR, and MCP tool allowlists, `D4` `connector-plugin/v2` out-of-process plugins with cursor pagination, HMAC-SHA256 signing, 4 reference enterprise plugins, & 3-mode source ACL mapping across 76 RLS-protected tables with zero-trigger `enforce` mode & `identity` runtime `FORCE RLS` split, plus **M14-B1..B6**: token-aware hierarchical chunking, `pg_trgm` `CONCURRENTLY` CJK FTS acceleration, query-profile adaptive RRF, realistic semantic eval baseline `tests/eval/realistic`, standard OpenAI-compatible `GET /v1/models` & `POST /v1/chat/completions` streaming/sync facade, full TypeScript (`dist/` ESM+DTS + `chatCompletionsStream`) & Python (`RagClient` + `AsyncRagClient` + `chat_completions_stream`) SDKs, Tablehouse bilingual column synonyms / `GROUP BY` / ISO date-range SQL, cross-replica Redis Pub/Sub server-side answer cancellation, `docreader` native C++ PDFium/RapidOCR subprocess isolation + streaming PDF parsing + B7a-3 benchmark harness, `internal/contracts/ports` zero-domain dependency inversion, Compose↔Helm alert parity CI gate, and 100% commit-SHA-pinned GitHub Actions) are now in `main`.

Remaining near-term focus:

- **OCR quality gate (`B7a-3`)**: run the delivered zero-dependency `scripts/b7a_corpus_benchmark.py --mode live` harness against real customer finance and healthcare scanned document corpora to compare VLM, offline CPU OCR, and external heavy layout `ParserRouter` (`mineru`/`docling`/`generic_layout`) profiles.
- **Public evaluation reproduction (`B17`)**: run the live CI credentialed evaluation workflow (including the zero-cheat `tests/eval/realistic/eval_set.json` + `scripts/evalkit/integrity.py --strict` gate and semantic F1/key-fact scoring), verify external third-party reproduction, and publish finalized baselines.
- **Documentation parity**: keep [comparison](docs/comparison.md), [architecture](docs/architecture.md), [search backends](docs/search-backends.md), [HA PostgreSQL](docs/ha-postgresql.md), [OCR benchmark guide](docs/ocr-and-parsing-benchmark.md), and capability overviews synced to `main`.

## Next — customer-triggered vertical, plugin & hardware packs

- **First vertical packs (`B23-V`)**: **finance first, healthcare second** once a named customer provides domain documents and acceptance criteria—preset document types, parsing policies, terminology, permission templates, **healthcare PHI masking vocabularies**, compliance checklists, and vertical evaluation suites (`documentHitRate >= 0.85`).
- **Production SaaS/IM connector plugin hardening (on `D4` `connector-plugin/v2`)**: the out-of-process `connector-plugin/v2` protocol (cursor pagination, `deletedExternalIds`, HMAC-SHA256 signing, per-plugin circuit breaker), 3-mode fail-closed source ACL enforcement, and 4 zero-dependency reference plugins (`examples/connector-plugins/`: Feishu, WeCom, DingTalk, Confluence/SharePoint) are shipped; customer-specific production packaging, mail-archive plugins, and live tenant integration tests are activated on demand.
- **Hardware HSM / SDF & domestic DB certification (extending `B31`)**: software `SM2/SM3/SM4` crypto-agility, the GM/T 0024 dual-cert gateway template, and zero-extension `SEARCH_BACKEND=postgres_fts` (removing the ParadeDB `pg_search` blocker on openGauss/KingbaseES) are shipped; hardware HSM / PKCS#11 / GM/T 0018 SDF integration, openGauss/Kingbase vector + RLS production certification, and formal cipher assessment reports await customer engagement.
- **Large-table external query extensions (`B38-P4a`/`B38-P4b`)**: explicit column/range RAG subsets or external read-only table queries (`TableDetailQuerier`) for Tier-B/C large tables when customer workloads require them.

## Later — commercialization, OEM packaging, and conditional scale

- **Commercial redistribution review (`A2`)**: Redis was replaced with BSD-3-Clause Valkey 8.1 and `SEARCH_BACKEND=postgres_fts`/`opensearch` now provides zero-AGPL keyword search alternatives alongside S3/SeaweedFS object storage; obtain written legal sign-off or complete migration away from any retained `AGPL-3.0` infrastructure components (`ParadeDB`, `MinIO`, `Grafana`) before commercial OEM/SaaS distribution.
- **Design-partner & pricing validation (`B11`)**: at least 3 signed design partners / paid POCs, written pricing/tiering decisions, and OEM/white-label feasibility before building commercial billing/metering.
- **OEM / offline delivery completion (`H4`, `B8`)**: pre-packaged air-gapped tarball image bundles, independent-failure-domain offsite backups, external third-party penetration test reports, and full configuration-center versioning/rollback (`B15-b`) once multi-customer operations demand it.
- **Conditional scale extensions (`M8`, `B19`, `B20`, `D1`, `D6`, `D7`)**: lightweight semantic conflict checks, MCP integration spike for external graph/NL-to-SQL engines, paginated/visibility-filtered SQL graph BFS (`D6`), push-based SSE (`D7`), or external vector/graph stores only when real production telemetry triggers them.

## Verticals

**Finance first.** Documents are more digital and the scan ratio is lower than
in healthcare, so a POC can prove retrieval quality sooner. The connector list
should follow what financial institutions actually run: ECM/document
management, office automation, mail archives, and private-cloud disks, not only
SharePoint or Confluence. The finance pack also defines the first security
review checklist.

**Healthcare second.** The same engine, but with heavier OCR and PHI
requirements: clinical documents, patient privacy, masking, and HIS/EMR
integration. The healthcare pack reuses the finance work on permissions,
audit, and evidence export rather than forking the engine.

## Explicit non-goals

- A general agent sandbox, skills marketplace, browser automation, or IM
  channel suite. Integrate with such products rather than rebuilding them.
- A Neo4j or GraphRAG storage kernel, or multiple graph databases. The built-in `internal/knowledgeprojection` (Wiki/Relation) subsystem is frozen as an opt-in, default-off optional boundary after P0/P1 hardening (Owner Decision #2, 2026-12-31); external graph or ontology engines (LightRAG, EdgeQuake, Semantica) are integrated through MCP rather than rebuilt in core.
- Arbitrary external-DB NL-to-SQL, a BI metrics layer, or general business-analytics agents (uploaded/synced sheets already use isolated read-only DuckDB SQL in `tablehouse`).
- An OWL/SHACL reasoning engine. The project exports provenance (for example
  W3C PROV-O) rather than implementing a general ontology reasoner.
- A zoo of vector databases or storage backends without capacity evidence.
- A general workflow builder.
- Billing, packaging, or a hosted SaaS offering before design-partner
  validation.
- Replacing every storage dependency with a pluggable vendor abstraction.

## How to influence the roadmap

Open an issue describing the deployment scenario, the vertical, the problem,
and the acceptance criteria. Design partners and reproducible
capacity/quality/security evidence weigh more than feature counts.
