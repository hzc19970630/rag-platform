# Production PostgreSQL High Availability Guide

This guide describes how to deploy a production, unattended High-Availability (HA) PostgreSQL cluster for RAG Platform using **CloudNativePG** (Kubernetes) or **Patroni + etcd + HAProxy** (VM / bare-metal / on-prem), and explains how it differs from the single-host Docker Compose failover drill harness.

---

## 1. Production Automatic Failover vs `ha.compose.yml` Drill Harness

| Capability | `deploy/docker-compose/ha.compose.yml` (Drill Harness) | CloudNativePG (`deploy/ha/cnpg-cluster.yaml`) | Patroni (`deploy/ha/patroni-reference.yaml`) |
| --- | --- | --- | --- |
| **Intended Use** | Local / CI single-host HA acceptance (`make b1-acceptance`) | Production Kubernetes clusters | Production VMs, bare-metal, or air-gapped on-prem |
| **Consensus / Leader Election** | None (manual `promote-standby.sh`) | Kubernetes API leases (operator-managed quorum) | 3-node `etcd3` DCS quorum + Linux watchdog fencing |
| **Automatic Failover** | No (operator-triggered promotion drill) | **Yes** (typically 10–30 s RTO) | **Yes** (typically 15–30 s RTO) |
| **Old Primary Rejoin** | Re-initialized manually | Automatic (`pg_rewind` / fast clone) | Automatic (`use_pg_rewind: true` + `wal_log_hints: on`) |
| **Client Routing** | Multi-host libpq `target_session_attrs=read-write` | Managed `-rw` Service (`rag-platform-pg-rw`) | HAProxy `/primary` (`:5000`) & `/replica` (`:5001`) + VIP |
| **Backup & PITR** | Local WAL archive volume | Barman S3 continuous WAL + `ScheduledBackup` | `pgBackRest` / `WAL-G` S3 continuous WAL archiving |

> **Important**: Never run `deploy/docker-compose/ha.compose.yml` in production. Use a managed HA PostgreSQL service (RDS Multi-AZ, Aurora, Cloud SQL HA) or one of the automated failover topologies under `deploy/ha/`.

---

## 2. Search Backend & Zero-REINDEX Automatic Failover

RAG Platform supports three keyword search backends (`SEARCH_BACKEND`, see [search-backends.md](search-backends.md)):

1. **`paradedb` (ParadeDB `pg_search` BM25)** — Custom Tantivy BM25 index segments are **not WAL-replicated** across PostgreSQL physical streaming standbys. After standby promotion, every BM25 index must be rebuilt with `REINDEX INDEX` (see `deploy/postgres/ha/promote-standby.sh`). On large corpora, rebuilding BM25 indexes blocks search recovery for minutes and is unsuitable for unattended sub-minute HA failover.
2. **`postgres_fts` (Recommended for Self-Contained HA / Zero-AGPL)** — Uses standard PostgreSQL GIN expression indexes (`migrations/postgres/0063_postgres_fts_indexes.sql`) plus `pgvector` HNSW/IVFFlat indexes. Both GIN and `pgvector` indexes are **100% WAL-replicated** to streaming standbys, delivering **zero-REINDEX automatic failover** on vanilla PostgreSQL 17, CloudNativePG, Patroni, AWS RDS/Aurora, openGauss, and KingbaseES.
3. **`opensearch` (Recommended for Multi-Million-Chunk Scale-Out HA)** — Offloads keyword recall to a dedicated multi-node OpenSearch / Elasticsearch cluster while PostgreSQL handles transactional metadata and vector recall, giving both zero-REINDEX PostgreSQL failover and independent search compute scaling.

**Production HA Recommendation**: Set `SEARCH_BACKEND=postgres_fts` or `SEARCH_BACKEND=opensearch` together with standard PostgreSQL 17 + `pgvector` + `pg_trgm`.

---

## 3. RLS Role Separation & Zero-Overhead Enforce Triggers

RAG Platform separates database privileges across three roles (see `deploy/docker-compose/initdb/01-roles.sh`, `deploy/ha/cnpg-cluster.yaml`, and `deploy/ha/patroni-reference.yaml`):

- **`rag_app` (`DATABASE_URL`, `NOBYPASSRLS`)**: Runtime role for API and Worker tenant-scoped traffic under `TENANT_RLS_MODE=enforce` (`FORCE ROW LEVEL SECURITY` across all 76 RLS tables).
- **`rag_maintenance` (`MAINTENANCE_DATABASE_URL`, `BYPASSRLS`)**: Pre-tenant authentication (`Authenticate`, `Login*`, `AuthenticateAPIKey`, `AuthenticateSCIMToken`), retention sweeps, and cross-tenant reconciliation jobs.
- **`rag_platform` (`ADMIN_DATABASE_URL`, schema owner)**: Used exclusively by `cmd/migrate` (including non-transactional `CREATE INDEX CONCURRENTLY` migrations) and offline `cmd/adminctl`.

Migration `0065_disable_enforce_rls_shadow_triggers.sql` disables the shadow-mode `rls_shadow_write` per-row audit triggers on all 76 RLS tables in `enforce` mode so production writes incur **zero per-row PL/pgSQL trigger overhead** while keeping trigger definitions intact for `scripts/m13_rls_mode.sh shadow`.

---

## 4. RTO / RPO Tuning & Connection Resilience

### RPO (Recovery Point Objective)
- **Zero Data Loss (`RPO = 0`)**: Enable synchronous replication across at least 2 Availability Zones:
  - **CloudNativePG**: keep `spec.postgresql.synchronous` (`method: any`, `number: 1`, `dataDurability: required`) and `synchronous_commit: "on"`.
  - **Patroni**: keep `synchronous_mode: true`, `synchronous_node_count: 1`, `synchronous_commit: "on"`, and `maximum_lag_on_failover: 1048576`.
- **Lowest Write Latency (`RPO < 1 s`)**: Disable synchronous replication (async streaming) and retain continuous S3 WAL archiving (`archive_timeout: 60` / Barman `wal.compression: gzip`) for Point-in-Time Recovery (PITR).

### RTO (Recovery Time Objective)
- **CloudNativePG**: `failoverDelay: 0` with 3 instances across zones typically completes primary election and `-rw` Service endpoint switch in **10–25 seconds**.
- **Patroni + HAProxy**: `ttl: 30`, `loop_wait: 10`, `retry_timeout: 10`, combined with HAProxy `inter 3s fall 3` and `on-marked-down shutdown-sessions` (immediately severing stale connections to a demoted primary), typically completes failover in **15–30 seconds**.
- **Application Pool Hygiene**:
  - Keep `DATABASE_CONN_MAX_LIFETIME_SECONDS=60` so pooled connections cycle cleanly after topology changes.
  - RAG Platform's `tenantdb` transaction layer automatically detects and sweeps stale/read-only pooled sockets (`isStalePoolConnError`) before executing tenant SQL.
  - Use `connect_timeout=3` in DSNs when using multi-host `target_session_attrs=read-write`.

---

## 5. Integrating with Helm `values-prod.yaml`

### Step 1: Deploy the HA PostgreSQL Cluster
For Kubernetes with CloudNativePG:
```bash
kubectl create namespace rag-platform

# Create role & backup credentials (replace placeholders with strong random passwords)
kubectl create secret generic rag-platform-pg-owner -n rag-platform \
  --type=kubernetes.io/basic-auth --from-literal=username=rag_platform --from-literal=password='<owner-pw>'
kubectl create secret generic rag-platform-pg-app -n rag-platform \
  --type=kubernetes.io/basic-auth --from-literal=username=rag_app --from-literal=password='<app-pw>'
kubectl create secret generic rag-platform-pg-maintenance -n rag-platform \
  --type=kubernetes.io/basic-auth --from-literal=username=rag_maintenance --from-literal=password='<maint-pw>'
kubectl create secret generic rag-platform-pg-backup-s3 -n rag-platform \
  --from-literal=ACCESS_KEY_ID='<backup-ak>' --from-literal=ACCESS_SECRET_KEY='<backup-sk>'

kubectl apply -f deploy/ha/cnpg-cluster.yaml
kubectl wait --for=condition=Ready cluster/rag-platform-pg -n rag-platform --timeout=300s
```

### Step 2: Point `rag-platform-secrets` at the HA Read-Write Endpoint
Use the CloudNativePG `-rw` Service (`rag-platform-pg-rw.rag-platform.svc:5432`) or your Patroni HAProxy VIP (`pg-haproxy.internal:5000`):

```bash
kubectl create secret generic rag-platform-secrets -n rag-platform \
  --from-literal=DATABASE_URL='postgres://rag_app:<app-pw>@rag-platform-pg-rw.rag-platform.svc:5432/rag_platform?sslmode=require' \
  --from-literal=MAINTENANCE_DATABASE_URL='postgres://rag_maintenance:<maint-pw>@rag-platform-pg-rw.rag-platform.svc:5432/rag_platform?sslmode=require' \
  --from-literal=ADMIN_DATABASE_URL='postgres://rag_platform:<owner-pw>@rag-platform-pg-rw.rag-platform.svc:5432/rag_platform?sslmode=require' \
  --from-literal=S3_ACCESS_KEY='<ak>' \
  --from-literal=S3_SECRET_KEY='<sk>' \
  --from-literal=CONNECTOR_ENCRYPTION_KEYS='v1:<32b-base64>' \
  --from-literal=CONNECTOR_ENCRYPTION_ACTIVE_KID='v1' \
  --from-literal=JWT_SIGNING_KEYS='prod-v1:<64b-secret>' \
  --from-literal=JWT_ACTIVE_KID='prod-v1' \
  --from-literal=API_KEY_PEPPER='<64b-secret>' \
  --from-literal=TABLEHOUSE_AUTH_TOKEN='<64b-secret>' \
  --from-literal=OIDC_CLIENT_SECRET='<oidc-secret>' \
  --from-literal=CHAT_API_KEY='<llm-key>' \
  --from-literal=EMBEDDING_API_KEY='<embed-key>'
```

### Step 3: Install or Upgrade the Helm Release
```bash
helm upgrade --install rag-platform deploy/helm/rag-platform \
  -n rag-platform \
  -f deploy/helm/rag-platform/values-prod.yaml \
  --set app.search.backend=postgres_fts
```

The pre-upgrade `migrate-job` runs `cmd/migrate` using `ADMIN_DATABASE_URL` (schema owner), applies migrations including `0063_postgres_fts_indexes.sql` and `0065_disable_enforce_rls_shadow_triggers.sql`, and starts the active-active API and Worker replicas against `rag_app` (`DATABASE_URL`) and `rag_maintenance` (`MAINTENANCE_DATABASE_URL`).
