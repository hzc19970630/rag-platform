# Scripts Directory Guide

Active scripts remain at top level inside `scripts/` to keep `Makefile`, `.github/workflows/*.yml`, and runbook paths stable. Reusable Python/Go harnesses live under `scripts/evalkit/` and `scripts/gmprobe/`, and verified-unreferenced legacy probes are archived under `scripts/archive/`.

## 1. Quickstart
- `quickstart.sh`: Bring up, inspect, or tear down the local quickstart Docker Compose stack.
- `quickstart_check.sh`: End-to-end health, ingest, retrieval, and answer verification against the quickstart stack.

## 2. Ops, Backup & Drills
- `reparse_kb.sh`: Trigger document reprocessing for a knowledge base.
- `backup_postgres.sh`, `backup_basebackup.sh`, `m4_backup_restore.sh`: PostgreSQL logical (`pg_dump`), physical (`pg_basebackup`), and backup/restore verification scripts.
- `m13_setup_rls_roles.sh`, `m13_rls_mode.sh`, `m13_rls_acceptance.sh`: PostgreSQL tenant RLS role bootstrap, mode switching, and isolation acceptance.
- `m13_backup_drill.sh`, `m13_pitr_drill.sh`, `m13_pitr_check.sh`: Backup and point-in-time recovery (PITR) operational drills.
- `m13_object_storage_drill.sh`, `m13_object_storage_check.sh`: Object storage migration, replication, and failover drills.
- `upgrade_drill.sh`: `v0.1.0 -> HEAD` upgrade drill (archived HA/Helm acceptance drills `b1_ha_acceptance.sh` and `b2_helm_acceptance.sh` live under `scripts/archive/acceptance/`).

## 3. Verification & Gates
- `coverage_gate.sh`, `coverage_tiers.txt`: Changed-package Go statement coverage gate (`make coverage-gate`).
- `check_alerts_sync.py`: Verify Prometheus alert rule parity between Compose (`deploy/observability/alerts.yml`) and Helm (`deploy/helm/rag-platform/templates/monitoring.yaml`).
- `sync_version.py`: Check or synchronize package/spec versions across `cmd/openapi/main.go`, `sdk/typescript`, `sdk/python`, `packages/mcp-npm`, and `packages/mcp-python` (release opt-in).
- `check_image_pins.sh`: Verify container base image SHA-256 digest pinning.
- `helm_lint.sh`: Lint and kubeconform-validate the B2 Kubernetes Helm chart (`make helm-lint`).
- `npm_audit_gate.mjs`, `npm_audit_allowlist.json`: Frontend and TypeScript SDK `npm audit` gate.
- `rls_tables.py`: Audit PostgreSQL RLS table coverage across schema migrations.
- `gen_gm_certs.sh`, `verify_gm_tls.sh`, `gmprobe/`: GM/T TLCP certificate generation, dual-cert TLS verification, and Go SM2/SM3/SM4 probe.
- `gm_verify.py`, `test_gm_verify.py`, `verify_audit_export.py`, `verify_provo_export.py`: Offline cryptographic verifiers (HMAC-SHA256 / SM3 / SM2) for tamper-evident audit exports and W3C PROV-O evidence exports.

## 4. Eval, Benchmarks & Fixtures
- `evalkit/`: Shared Python evaluation harness helpers and unit tests (`make eval-validation-tests`).
- `eval_suite.py`, `m3_eval.py`, `m7_eval.py`, `tool_matrix_eval.py`, `b37_eval.py`: Retrieval, graph, multi-provider tool-calling, and table-QA quality evaluation suites.
- `b7a_corpus_benchmark.py`: Zero-dependency B7a-3 scanned OCR & document parsing benchmark harness (`--self-test`, `--mode dry-run`, `--mode live`).
- `m8_capacity.py`, `m13_dataplane.py`, `d3_dataplane.py`, `vector_recall_probe.py`: Capacity benchmarks and vector dataplane recall probes.
- `b37_fixture.py`, `b7a_fixtures.py`, `b7a_office_fixtures.py`, `b40_docreader_tables.py`, `generate_xlsx_fixture.py`, `quality_upload.py`: Deterministic document/spreadsheet fixture generators and quality report uploader.

## 5. Active & Archived Milestone Acceptance Suites
- **CI-Invoked Acceptance Suites (kept in `scripts/`)**: `m0_acceptance.sh`, `m1_acceptance.sh`, `m13_rls_acceptance.sh`, `m13_async_acceptance.sh`, `b16_acceptance.sh`.
- **Active Python & Embedding Acceptance Scripts (kept in `scripts/`)**: `b7a_acceptance.py`, `b40_acceptance.py`, `embed_rebuild_acceptance.sh`.
- **Archived Historical Acceptance Suites (`scripts/archive/acceptance/`)**: One-off historical milestone and backlog acceptance shell scripts (`m2..m7_acceptance.sh`, `b*_acceptance.sh` other than `b16_acceptance.sh`, `d3_acceptance.sh`, `d4_acceptance.sh`) live in `scripts/archive/acceptance/` with backward-compatible `Makefile` targets. See [`scripts/archive/README.md`](archive/README.md) for the full index.

## 6. Archive (`scripts/archive/`)
See [`scripts/archive/README.md`](archive/README.md) for the indexed historical acceptance scripts (`scripts/archive/acceptance/`) and superseded legacy probes (`scripts/archive/b7a_office_probe.py`).
