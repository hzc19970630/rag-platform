# Scripts Directory Guide

All scripts remain at top level inside `scripts/` to keep `Makefile`, `.github/workflows/*.yml`, and runbook paths stable. They fall into five functional groups:

## 1. Local Quickstart & Operations
- `quickstart.sh`, `quickstart_check.sh`: Bring up / verify / tear down the local quickstart stack.
- `reparse_kb.sh`: Trigger document reprocessing for a knowledge base.

## 2. CI Gates & Security Checks
- `coverage_gate.sh`, `coverage_tiers.txt`: Changed-package Go statement coverage gate (`make coverage-gate`).
- `check_image_pins.sh`: Verify container base image digest pinning.
- `helm_lint.sh`: Lint and kubeconform-validate the B2 Kubernetes Helm chart (`make helm-lint`).
- `npm_audit_gate.mjs`, `npm_audit_allowlist.json`: Frontend/SDK npm audit gate.
- `rls_tables.py`: Audit PostgreSQL RLS table coverage.
- `evalkit/`: Shared evaluation harness helpers and unit tests (`make eval-validation-tests`).

## 3. Backup, Recovery & HA Drills
- `backup_postgres.sh`, `backup_basebackup.sh`: PostgreSQL logical/physical backup scripts.
- `m13_setup_rls_roles.sh`, `m13_rls_mode.sh`, `m13_rls_acceptance.sh`: RLS role bootstrap and isolation acceptance.
- `m13_backup_drill.sh`, `m13_pitr_drill.sh`, `m13_pitr_check.sh`, `m13_object_storage_drill.sh`, `m13_object_storage_check.sh`: Recovery & replication drills.
- `b1_ha_acceptance.sh`, `b2_helm_acceptance.sh`, `upgrade_drill.sh`: High-availability failover, Kubernetes/Helm install-upgrade-rollback, and v0.1.0 -> HEAD upgrade drills.

## 4. Evaluation & Capacity Baselines
- `eval_suite.py`, `m3_eval.py`, `m7_eval.py`, `tool_matrix_eval.py`: Retrieval, graph, and tool-calling quality evaluation suites.
- `m8_capacity.py`, `m13_dataplane.py`, `d3_dataplane.py`, `vector_recall_probe.py`: Capacity and vector dataplane benchmarks.
- `b37_eval.py`, `b37_fixture.py`, `b7a_fixtures.py`, `b7a_office_fixtures.py`, `generate_xlsx_fixture.py`, `quality_upload.py`: Fixture builders and diagnostic probes.

## 5. Milestone & Feature Acceptance Suites
- `m0_acceptance.sh` – `m7_acceptance.sh`, `m13_async_acceptance.sh`, `m4_backup_restore.sh`: Core milestone acceptance suites.
- `b3_ldap_acceptance.sh`, `b3b2_scim_acceptance.sh`, `b6a_acceptance.sh`, `b6c_acceptance.sh`, `b15a_acceptance.sh`, `b15c_acceptance.sh`, `b16_acceptance.sh`, `b22b_acceptance.sh`, `b22c_acceptance.sh`, `b23_acceptance.sh`, `b24_acceptance.sh`, `b30_acceptance.sh`, `b32_acceptance.sh`, `b33_acceptance.sh`, `b34_acceptance.sh`, `b35_acceptance.sh`, `b36_acceptance.sh`, `b38_acceptance.sh`, `b39_acceptance.sh`, `b40_acceptance.py`, `b40_docreader_tables.py`, `b41_acceptance.sh`, `b42_acceptance.sh`, `b43_acceptance.sh`, `b7a_acceptance.py`, `b7a_office_probe.py`, `d3_acceptance.sh`, `embed_rebuild_acceptance.sh`: Feature-level end-to-end acceptance scripts invoked by `Makefile` targets.
