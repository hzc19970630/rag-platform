# Scripts Directory Guide

Active scripts remain at top level inside `scripts/` to keep `Makefile`, `.github/workflows/*.yml`, and runbook paths stable. Shared shell helpers live under `scripts/lib/`, reusable Python/Go harnesses live under `scripts/evalkit/` and `scripts/gmprobe/`, and verified-unreferenced legacy probes are archived under `scripts/archive/`.

## 1. Quickstart
- `quickstart.sh`: Bring up, inspect, or tear down the local quickstart Docker Compose stack.
- `quickstart_check.sh`: End-to-end health, ingest, retrieval, and answer verification against the quickstart stack.

## 2. Ops, Backup & Drills
- `reparse_kb.sh`: Trigger document reprocessing for a knowledge base.
- `backup_postgres.sh`, `backup_basebackup.sh`, `m4_backup_restore.sh`: PostgreSQL logical (`pg_dump`), physical (`pg_basebackup`), and backup/restore verification scripts.
- `m13_setup_rls_roles.sh`, `m13_rls_mode.sh`, `m13_rls_acceptance.sh`: PostgreSQL tenant RLS role bootstrap, mode switching, and isolation acceptance.
- `m13_backup_drill.sh`, `m13_pitr_drill.sh`, `m13_pitr_check.sh`: Backup and point-in-time recovery (PITR) operational drills.
- `m13_object_storage_drill.sh`, `m13_object_storage_check.sh`: Object storage migration, replication, and failover drills.
- `b1_ha_acceptance.sh`, `b2_helm_acceptance.sh`, `upgrade_drill.sh`: High-availability failover, Kubernetes Helm install/upgrade/rollback, and `v0.1.0 -> HEAD` upgrade drills.

## 3. Verification & Gates
- `coverage_gate.sh`, `coverage_tiers.txt`: Changed-package Go statement coverage gate (`make coverage-gate`).
- `check_image_pins.sh`: Verify container base image SHA-256 digest pinning.
- `helm_lint.sh`: Lint and kubeconform-validate the B2 Kubernetes Helm chart (`make helm-lint`).
- `npm_audit_gate.mjs`, `npm_audit_allowlist.json`: Frontend and TypeScript SDK `npm audit` gate.
- `rls_tables.py`: Audit PostgreSQL RLS table coverage across schema migrations.
- `gen_gm_certs.sh`, `verify_gm_tls.sh`, `gmprobe/`: GM/T TLCP certificate generation, dual-cert TLS verification, and Go SM2/SM3/SM4 probe.
- `gm_verify.py`, `test_gm_verify.py`, `verify_audit_export.py`, `verify_provo_export.py`: Offline cryptographic verifiers (HMAC-SHA256 / SM3 / SM2) for tamper-evident audit exports and W3C PROV-O evidence exports.

## 4. Eval, Benchmarks & Fixtures
- `evalkit/`: Shared Python evaluation harness helpers and unit tests (`make eval-validation-tests`).
- `eval_suite.py`, `m3_eval.py`, `m7_eval.py`, `tool_matrix_eval.py`, `b37_eval.py`: Retrieval, graph, multi-provider tool-calling, and table-QA quality evaluation suites.
- `m8_capacity.py`, `m13_dataplane.py`, `d3_dataplane.py`, `vector_recall_probe.py`: Capacity benchmarks and vector dataplane recall probes.
- `b37_fixture.py`, `b7a_fixtures.py`, `b7a_office_fixtures.py`, `b40_docreader_tables.py`, `generate_xlsx_fixture.py`, `quality_upload.py`: Deterministic document/spreadsheet fixture generators and quality report uploader.

## 5. Milestone & Feature Acceptance Suites
- **Core Milestones**: `m0_acceptance.sh`, `m1_acceptance.sh`, `m2_acceptance.sh`, `m3_acceptance.sh`, `m4_acceptance.sh`, `m5_acceptance.sh`, `m6_acceptance.sh`, `m7_acceptance.sh`, `m13_async_acceptance.sh`, `embed_rebuild_acceptance.sh`.
- **Identity, Access & Compliance**: `b3_ldap_acceptance.sh`, `b3b2_scim_acceptance.sh`, `b8_acceptance.sh`, `b18_acceptance.sh`, `b31_acceptance.sh`, `b32_acceptance.sh`, `b33_acceptance.sh`.
- **Ingestion, Parsing, Retrieval & Governance**: `b6a_acceptance.sh`, `b6c_acceptance.sh`, `b6d_acceptance.sh`, `b7a_acceptance.py`, `b7b_acceptance.sh`, `b15a_acceptance.sh`, `b15c_acceptance.sh`, `b23_acceptance.sh`, `b24_acceptance.sh`, `b25_acceptance.sh`, `b26_acceptance.sh`, `b30_acceptance.sh`, `b34_acceptance.sh`, `b35_acceptance.sh`, `b36_acceptance.sh`, `b38_acceptance.sh`, `b39_acceptance.sh`, `b40_acceptance.py`, `b41_acceptance.sh`, `b42_acceptance.sh`.
- **MCP & Dataplane**: `b16_acceptance.sh`, `b22b_acceptance.sh`, `b22c_acceptance.sh`, `b43_acceptance.sh`, `d3_acceptance.sh`, `d4_acceptance.sh`.

## 6. Shared Library (`scripts/lib/`)
- `scripts/lib/common.sh`: Reusable POSIX `sh` and `bash` helper library providing `log_info`, `step`, `fail`, `require_cmd`, `json_field`, `http_request`, `psql_exec`, `psql_value`, `wait_doc_ready`, and LIFO `cleanup_trap`.
- `scripts/lib/test_common.sh`: Offline self-test suite verifying syntax and behavior of all helpers under both `sh` and `bash` (`sh -n scripts/lib/common.sh && sh scripts/lib/test_common.sh`).

## 7. Archive (`scripts/archive/`)
Scripts are moved here only after programmatic verification confirms zero active references in `Makefile`, `.github/workflows/`, `README*.md`, `docs/`, and active `scripts/`.
- `scripts/archive/b7a_office_probe.py`: Standalone local docreader Office-media probe superseded by `b7a_acceptance.py` (`make b7a-acceptance`).
