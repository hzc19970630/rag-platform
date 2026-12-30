# Archived Scripts (`scripts/archive/`)

This directory holds historical one-off milestone/backlog acceptance shell scripts and superseded probes removed from the top-level `scripts/` directory to keep active CI gates, eval suites, verifiers, and operational drills easy to navigate.

Active CI-invoked acceptance scripts (`m0_acceptance.sh`, `m1_acceptance.sh`, `m13_rls_acceptance.sh`, `m13_async_acceptance.sh`, `b16_acceptance.sh`) remain in `scripts/`.

## How to Run Archived Acceptance Scripts

Every archived acceptance script remains runnable from the repository root either directly or via its backward-compatible `Makefile` target:

```bash
# Via Make (preferred; targets remain backward-compatible)
make m2-acceptance
make b1-acceptance
make b39-acceptance

# Or directly from the repository root
./scripts/archive/acceptance/<script_name>.sh
```

> Note: Most acceptance scripts expect a local Compose stack running with development auth enabled (or spin up their own isolated Compose project, e.g., `b1_ha_acceptance.sh`). Inspect the script header comments for prerequisites before running.

## Index of Archived Acceptance Scripts (`scripts/archive/acceptance/`)

### Core Milestones (M2–M7)
| Script | Make Target | Scope |
|---|---|---|
| `m2_acceptance.sh` | `make m2-acceptance` | Digital document ingestion & EvidencePackage pipeline |
| `m3_acceptance.sh` | `make m3-acceptance` | Authorized hybrid RAG recall, citations & refusals |
| `m4_acceptance.sh` | `make m4-acceptance` | Enterprise governance, audit, quotas & backup/restore |
| `m5_acceptance.sh` | `make m5-acceptance` | External manifest connectors & encrypted credentials |
| `m6_acceptance.sh` | `make m6-acceptance` | LLM Wiki projection & knowledge index |
| `m7_acceptance.sh` | `make m7-acceptance` | Relation projection, graph snapshots & bounded BFS |

### High Availability, Kubernetes & Upgrade Infrastructure (B1–B2)
| Script | Make Target | Scope |
|---|---|---|
| `b1_ha_acceptance.sh` | `make b1-acceptance` | Isolated HA Compose topology & Valkey/MinIO/API/PG failover drills |
| `b2_helm_acceptance.sh` | `make b2-acceptance` | Kubernetes Helm chart install, upgrade, rollback & probes |

### Identity, Directory, RBAC & Compliance (B3, B6, B8, B18, B25, B26, B31–B33)
| Script | Make Target | Scope |
|---|---|---|
| `b3_ldap_acceptance.sh` | *(manual)* | LDAP/AD directory bind, group-role mapping & sync |
| `b3b2_scim_acceptance.sh` | `make b3b2-acceptance` | SCIM 2.0 user/group provisioning & token lifecycle |
| `b6a_acceptance.sh` | `make b6a-acceptance` | Knowledge-space folder tree & tag management |
| `b6c_acceptance.sh` | `make b6c-acceptance` | Additive folder subtree ACLs |
| `b6d_acceptance.sh` | `make b6d-acceptance` | Department hierarchy & org-principal folder ACLs |
| `b8_acceptance.sh` | `make b8-acceptance` | Compliance hardening: audit hash chain, KMS, DLP & egress guard |
| `b18_acceptance.sh` | `make b18-acceptance` | W3C PROV-O signed evidence & provenance export |
| `b25_acceptance.sh` | `make b25-acceptance` | Break-glass local bootstrap administrator login |
| `b26_acceptance.sh` | `make b26-acceptance` | Multi-provider model catalog & provider credentials |
| `b31_acceptance.sh` | `make b31-acceptance` | Chinese GM/T crypto agility (SM2/SM3/SM4) & TLCP dual-cert TLS |
| `b32_acceptance.sh` | `make b32-acceptance` | Legal hold, retention policies & eDiscovery ZIP export |
| `b33_acceptance.sh` | `make b33-acceptance` | Access review campaigns & automated revocation |

### Ingestion, Parsing, Tables, Retrieval, Models & Projections (B7b, B15, B23–B24, B30, B34–B43)
| Script | Make Target | Scope |
|---|---|---|
| `b7b_acceptance.sh` | `make b7b-acceptance` | Vision OCR review & page-level transcription |
| `b15a_acceptance.sh` | `make b15a-acceptance` | Schema-driven tenant/KB business config & config health |
| `b15c_acceptance.sh` | `make b15c-acceptance` | Config preview / dry-run impact checks |
| `b23_acceptance.sh` | `make b23-acceptance` | Enterprise preset packs & tenant custom presets |
| `b24_acceptance.sh` | `make b24-acceptance` | Retrieval feedback & online evaluation runs |
| `b30_acceptance.sh` | `make b30-acceptance` | Resumable multipart uploads (direct & proxy modes) |
| `b34_acceptance.sh` | `make b34-acceptance` | Streaming docreader parsing & spool memory limits |
| `b35_acceptance.sh` | `make b35-acceptance` | Incremental batched Wiki/Relation projection |
| `b36_acceptance.sh` | `make b36-acceptance` | Token-aware embedding batching & TPM pacing |
| `b38_acceptance.sh` | `make b38-acceptance` | Large workbook parsing caps & coverage telemetry |
| `b39_acceptance.sh` | `make b39-acceptance` | Tablehouse columnar Parquet copy & sheet querying |
| `b41_acceptance.sh` | `make b41-acceptance` | Model budget policies, usage events & fallback routing |
| `b42_acceptance.sh` | `make b42-acceptance` | Pure-intranet offline CPU OCR & domestic WPS parsing |
| `b43_acceptance.sh` | `make b43-acceptance` | Chunk revision history & diff auditing |

### MCP & Dataplane Extensions (B22, D3–D4)
| Script | Make Target | Scope |
|---|---|---|
| `b22b_acceptance.sh` | `make b22b-acceptance` | Hosted remote MCP read tools & session management |
| `b22c_acceptance.sh` | `make b22c-acceptance` | Controlled MCP write tools with confirm gate |
| `d3_acceptance.sh` | `make d3-acceptance` | Managed online embedding dimension migration |
| `d4_acceptance.sh` | `make d4-acceptance` | Connector plugin v1 & source-ACL fail-closed enforcement |

## Superseded Legacy Probes
- `scripts/archive/b7a_office_probe.py`: Standalone local docreader Office-media probe superseded by `scripts/b7a_acceptance.py` (`make b7a-acceptance`).
