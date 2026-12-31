# 运维手册

本手册覆盖平台的企业治理与可运营性能力：迁移兼容检查、备份恢复、优雅关闭、Redis/Worker 故障、Outbox/Inbox 幂等、死信处理、reconciliation、模型网关故障演练和告警指标。

所有命令默认在仓库根目录执行，并使用本地 Compose 栈：

```bash
cd deploy/docker-compose
docker compose --env-file ../../.env -f docker-compose.yml <command>
```

下文用 `compose` 指代 `docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml`。

## 1. 迁移兼容检查

- 迁移版本与校验和记录在 `schema_migrations(version, checksum)`。
- 迁移进程在独立连接上持有 PostgreSQL session 级 advisory lock（`pg_advisory_lock`），多副本同时启动时串行执行；等待期间日志停在 `migration_lock_acquired` 之前，拿到锁后记录该行。进程退出会释放锁，不会留下需要人工清理的锁记录。
- 部署前执行只读检查；`-check` 不修改数据库，发现缺失/漂移的迁移或校验和不一致时以非零退出：

```bash
compose run --rm --no-deps migrate -check
```

- 预期日志包含 `migrations_compatible`。校验和漂移表示已发布的迁移文件被修改，必须先恢复文件内容，不能直接覆盖数据库记录。
- 迁移默认只向前执行。带 `<version>.down.sql` 的迁移可单独回滚：`-down <version>` 会在一个事务内执行 down SQL 并删除 `schema_migrations` 记录；未提供 down 文件的迁移仍通过恢复备份或补偿迁移处理。
- 当前可回滚的迁移：`0027_drop_casbin_rule`（恢复空的 Casbin 表，便于旧版本二进制启动）。

```bash
compose run --rm --no-deps migrate -down 0027_drop_casbin_rule
```

## 2. 优雅关闭

- API 与 Worker 都监听 `SIGINT`/`SIGTERM`，停止接收新请求/任务，等待在途工作结束后退出；超时由 `SHUTDOWN_TIMEOUT_SECONDS` 控制（默认 10 秒）。
- API 正常退出日志：`api_shutdown_complete`。Worker 正常退出日志：`worker_shutting_down`。
- Worker 的 Asynq 队列在关闭时先停止拉取新任务，再由 `server.Shutdown()` 等待在途任务；超过超时时间后强制 `Stop()` 并记录 `worker_shutdown_timeout` 警告。
- Compose 停止时给容器的宽限期应大于 `SHUTDOWN_TIMEOUT_SECONDS`，否则在途任务会被 SIGKILL 并留下 `PROCESSING` 租约，由 reconciliation 在租约过期后回收。

验证：

```bash
compose restart api
compose logs --no-color api | grep api_shutdown_complete
compose stop worker && compose start worker
compose logs --no-color worker | grep worker_shutting_down
```

## 3. 备份与恢复演练

### 3.1 定时逻辑备份与物理基线备份

`scripts/backup_postgres.sh` 提供可调度的 `pg_dump` 备份：必须显式设置 `BACKUP_DIR`（仓库外的运维目录），`BACKUP_RETENTION_DAYS` 默认 7 天；脚本会校验 dump 非空并清理过期文件。示例 cron：

```cron
17 2 * * * cd /opt/rag-platform && BACKUP_DIR=/var/backups/rag ./scripts/backup_postgres.sh >>/var/log/rag-backup.log 2>&1
```

逻辑备份只是基础回退路径；生产 RPO 若要求分钟级，必须启用 WAL/PITR（见 3.2），逻辑备份不能替代 PITR。

`scripts/backup_basebackup.sh` 提供 PITR 所需的物理基线备份：用一次性 ParadeDB 容器执行 `pg_basebackup`（`-Fp -Xs -c fast --manifest-checksums=SHA256`），直接写入 `BACKUP_DIR/rag-base-<时间>/`，随后用 `pg_verifybackup` 校验，保留期由 `BASEBACKUP_RETENTION_DAYS`（默认 7 天）控制。它默认要求 `archive_mode=on`；本地开发可加 `--allow-no-archive`，但该备份不能用于 PITR。示例 cron：

```cron
25 2 * * * cd /opt/rag-platform && BACKUP_DIR=/var/backups/rag ./scripts/backup_basebackup.sh >>/var/log/rag-basebackup.log 2>&1
```

WAL 归档覆盖基线备份之后的时间窗口；两者必须同时调度。

### 3.2 WAL/PITR 与对象存储

`deploy/postgres/pitr.conf.example` 与 `deploy/postgres/pitr.compose.example.yml` 给出 `wal_level=replica`、`archive_mode=on`、`archive_command` 与 `archive_timeout=60` 的模板。启用前必须把 WAL 归档目录放到独立、可复制、可恢复的存储，并按目标 RPO 调整 `archive_timeout`/WAL 投递频率。对象存储需启用版本化与跨副本复制（MinIO/S3 的 `mc version enable`、`mc replicate add` 或云厂商等价能力），否则 `pg_dump`/PITR 不包含原始文件与 `normalized.json`。

预检命令：

```bash
make m13-pitr-check              # 要求 wal_level=replica、archive_mode=on、archive_timeout<=60、归档失败数为 0
make m13-object-storage-check    # 要求 bucket versioning + replication
# 本地开发：PITR 未启用时用 --allow-disabled；单机 MinIO 无复制目标时用 --allow-single-node
./scripts/m13_pitr_check.sh --allow-disabled
./scripts/m13_object_storage_check.sh --allow-single-node
```

`m13-object-storage-check --apply` 会先开启 bucket versioning 再检查；复制目标必须由部署方创建，脚本不会自动猜测远端端点。该预检只确认复制规则存在，不证明目标可达（目标不可达时 `mc replicate status` 会等待）；实际投放由 `make m13-object-storage-drill` 验证。PITR 模板已在一次性 ParadeDB 容器中验证：`archive_mode=on`、`archive_timeout=60`，`pg_switch_wal` 后 4 个 WAL 成功归档且 `pg_stat_archiver.failed_count=0`；本地开发栈仍保持 `archive_mode=off`，生产需按 3.2 的模板和外部归档存储启用。

端到端 PITR 演练：`make m13-pitr-drill`（仍要求显式 `RTO_TARGET_SECONDS`/`RPO_TARGET_SECONDS`）在一次性 ParadeDB 容器上启用归档、写入并归档标记 A、取基线备份、写入标记 B，再恢复到两条标记之间的时间点。脚本断言归档失败数为 0、A 保留、B 被排除，并把 RTO 与边界结果写入 `tests/eval/m13_pitr_drill_report.json`。归档卷是本地一次性卷；生产必须把 `archive_command` 指向数据库节点之外的复制存储。

对象存储复制演练：`make m13-object-storage-drill` 在 compose 网络上启动一次性第二 MinIO，创建独立的 `m13-replication-drill-*` 桶，验证版本化、复制规则和两端 version ID 一致后清理。它不修改应用桶；生产复制目标仍由部署方提供。

复制目标可达性：`make m13-object-storage-probe`（即 `m13_object_storage_check.sh --probe`）在源桶写入一个 `_m13_probe/*` 探针对象，在目标端校验同一 version ID 后删除；目标不可达时在超时内失败。它需要 `M13_REPLICA_ENDPOINT`、`M13_REPLICA_ACCESS_KEY`、`M13_REPLICA_SECRET_KEY`，可选 `M13_REPLICA_BUCKET`（默认同源桶）、`M13_PROBE_BUCKET`、`M13_CHECK_BUCKET`、`M13_REPLICA_INSECURE=1` 与 `M13_REPLICATION_PROBE_TIMEOUT_SECONDS`（默认 30）。不传 `--probe` 时只证明复制规则存在。

### 3.3 恢复演练与 RTO 记录

`scripts/m13_backup_drill.sh` 包装现有的逻辑 dump/restore 演练，并强制要求显式提供 `RTO_TARGET_SECONDS` 与 `RPO_TARGET_SECONDS`；缺省直接失败，避免用臆造目标值通过验收。企业 GA 基线已批准为 **RTO 3600s / RPO 900s**；运行后把实测 RTO/RPO 写入 `tests/eval/m13_backup_drill_report.json`，超过目标则退出 1。

```bash
RTO_TARGET_SECONDS=3600 RPO_TARGET_SECONDS=900 ./scripts/m13_backup_drill.sh
# 只校验输入和计划，不执行恢复：
RTO_TARGET_SECONDS=3600 RPO_TARGET_SECONDS=900 ./scripts/m13_backup_drill.sh --dry-run
```

季度演练已接入 `.github/workflows/drills.yml`（见 3.4）；本脚本只保证流程可重复、输入明确、结果可核对。

生产归档验证：`scripts/m13_pitr_drill.sh --existing-base ... --existing-archive ...` 用真实基线备份与 WAL 归档跑同一恢复路径，而不是一次性生成本地归档：

```bash
RTO_TARGET_SECONDS=3600 RPO_TARGET_SECONDS=900 ./scripts/m13_pitr_drill.sh \
  --existing-base /backups/rag-base-20261112T... \
  --existing-archive /wal-archive \
  [--target-time "2026-11-12 03:00:00+00"]
```

基线目录必须是 plain-format `pg_basebackup`（含 `PG_VERSION` 与 `backup_manifest`），归档目录须含 24 位 WAL 段且容器 postgres 用户可读；可用 `RESTORE_DB`/`RESTORE_DB_USER` 覆盖校验库与角色。默认恢复到最新归档点，给出 `--target-time` 则验证指定时间点；报告写入 `tests/eval/m13_pitr_restore_report.json`。

`scripts/m4_backup_restore.sh` 会：

1. 用 `pg_dump --format=custom --no-owner --no-privileges` 导出当前开发库。
2. 启动一个一次性 `paradedb/paradedb:v0.22.6-pg17` 容器（随机容器名，不映射宿主机端口），等待镜像完成 initdb 的“初始化→重启”两阶段。
3. 过滤掉目标镜像已内置的 `paradedb` schema 与 `pg_search`/`vector` 扩展条目后 `pg_restore --exit-on-error`。
4. 对比全部 82 张应用表（含 `schema_migrations` 共 83 张 public 表）的行数、`schema_migrations` 的版本与校验和、`authorization_revisions`、`kb-dev` 及其 owner 成员关系。
5. 对比 `chunks` 的全部索引定义，确认 `chunks_bm25_idx` 与 `chunks_vector_idx*`（`halfvec(1024)` HNSW，当前实现为版本化名 `chunks_vector_idx_<dim>_v<N>`）随备份恢复。
6. 结束时删除一次性容器和临时文件；源栈只读。

```bash
./scripts/m4_backup_restore.sh
```

生产恢复步骤（人工确认后执行）：

1. 在隔离环境准备与源库同版本的 PostgreSQL + ParadeDB/pgvector；恢复前不要运行 seed。
2. `pg_restore --no-owner --no-privileges --exit-on-error` 导入备份；目标镜像若预装扩展，按脚本方式过滤扩展/schema 条目。
3. 执行 `migrate -check` 确认迁移一致，再启动 API/Worker。
4. 恢复对象存储：`pg_dump` 不包含 MinIO/S3 中的原始文件与 `normalized.json`。生产必须同时备份对象存储桶；缺对象时预览/内容接口返回 409 `content_unavailable`（不回显对象键），重新解析失败，但已生成 Chunk 的检索仍可用。
5. 验证：`readyz`、`/api/v1/ops/metrics`、任选文档的详情/预览/检索，以及 `authorization_revisions` 与备份前一致。
6. 新环境上线后轮换 `JWT_SIGNING_KEYS`、`API_KEY_PEPPER` 和 OIDC client secret；更换 pepper 会使已签发 API Key 全部失效，需重新签发。

### 3.4 演练节奏

`.github/workflows/drills.yml` 提供季度恢复演练：`workflow_dispatch` 可手动运行，`schedule` 在每年 1/4/7/10 月 1 日 03:00 UTC 自动触发。任务依次执行 PITR 演练、对象存储复制演练和逻辑恢复演练，把三份报告作为 `recovery-drill-reports` artifact 保留 90 天：

- `tests/eval/m13_pitr_drill_report.json`
- `tests/eval/m13_object_storage_drill_report.json`
- `tests/eval/m13_backup_drill_report.json`

私有部署没有 GitHub Actions 时，用等价 cron 在季度窗口执行同一入口：

```cron
0 3 1 1,4,7,10 * cd /opt/rag-platform && RTO_TARGET_SECONDS=3600 RPO_TARGET_SECONDS=900 make m13-recovery-drills >>/var/log/rag-drill.log 2>&1
```

每次演练后核对报告中的 `passed`/`rtoPassed`，并把实测 RTO 记入运维记录。本地演练通过不等于生产达标：生产 PITR 的归档介质、对象存储复制目标与告警仍由部署方提供，未提供前 A1 不能标记完成。

## 4. Redis/Worker 故障

### Redis 重启

- 授权缓存的唯一事实源是数据库中的 `authorization_revisions` 与成员关系表；Casbin 策略是进程内可重建投影，每次 `Authorize`/`BuildScope` 都会 `ensureFresh` 比对数据库 revision，因此 Redis 丢失不会让撤权回退。
- revision 按 tenant 缓存，只有该租户的 revision 变化时才重建策略；`BumpRevision` 只删除本实例的缓存并发布通知，不再同步全量重建。
- 队列、Asynq 调度和 Pub/Sub 通知属于可丢失状态：在途任务由 Outbox 重新投递；已撤销角色的缓存会在下一次请求按 revision 重建。
- Redis 恢复后 API/Worker 会自动重连，无需重启进程；`/readyz` 的 `redis` 检查恢复为 `ok` 即可。
- 演练：`compose restart redis`，确认 `/readyz` 恢复，重复执行一次“撤销成员→检索 403→重新添加→检索 200”。

### Worker 停止

- API 只写业务表与 `outbox_events`，不直接投递 Asynq；Outbox Publisher 运行在 Worker 中。Worker 停止期间上传照常返回 202，事件保持 `published_at IS NULL`。
- Worker 每个 tick 按 `FOR UPDATE SKIP LOCKED` claim 最多 `OUTBOX_BATCH_SIZE` 条事件，写入 lease 后在事务外发布；发布成功批量标记，失败按 `attempts`/`next_attempt_at` 退避。
- 发布是 at-least-once：进程在发布后、标记前崩溃会重投，由 Asynq `TaskID` 与 `task_inbox` 去重。
- 超过 `OUTBOX_MAX_ATTEMPTS` 的事件不再计入 `outboxBacklog`，其对应任务由错误处理或 reconciliation 记录为死信。

### 队列停滞（pending 但无消费者）

- 现象：`queue_depth{state="pending"} > 0` 且**所有队列** `active == 0` 持续 10 分钟，对应告警 `RagQueueStalled`。单个任务卡住不会触发 `RagQueueBacklog`（阈值 100），2026-11-22 本地事故即属此类。
- 区分位置：`outbox_events.published_at` 与阶段行 `created_at` 相差很小、但 `stage_runs.started_at` 晚很多，说明任务已投递而无人消费（worker/Redis 侧）；`published_at` 很晚则问题在 Outbox Publisher。`stage_runs.started_at - created_at` 是等待消费的可核对区间。
- 排查：`docker compose ps worker` 看容器是否在运行/反复重启；`docker logs` 查 `worker_stopped`/`worker_bootstrap_ready`；`redis-cli ping` 与 `INFO` 看 Redis 可用性。
- 处置：`docker compose restart worker` 会立即重新拉取 pending；恢复后确认告警解除、`retry`/`archived` 为 0。
- 长驻服务（postgres、redis、minio、docreader、tablehouse、api、worker、web 与 oidc profile 的 keycloak）均声明 `restart: unless-stopped`：进程崩溃或 Docker 守护进程重启后自动拉起；`migrate`/`seed` 是 `run --rm` 一次性任务，不参与重启。`restart` 不覆盖 `docker compose stop` 与 `make dev-down`。
- 非停滞的合法排队：各池共享 `WORKER_CONCURRENCY`（默认 4），单个关系投影单元最长 `PROJECTION_UNIT_TIMEOUT_SECONDS`（默认 600s）；projection 占满全部槽位时 ingestion 的 pending 可等待数分钟，此时其他队列 `active > 0`，`RagQueueStalled` 不触发。

## 5. 重复投递、Inbox 与死信

- 每个阶段任务的 `TaskID` 等于 `idempotency_key`（`<pipeline_run_id>:<stage>`），Asynq 会拒绝重复入队；Worker 的 `task_inbox` 以同一键做二次幂等，`SUCCEEDED` 的任务直接跳过。
- Inbox 认领是条件更新：只有空闲（`PENDING`/`FAILED`）或 `lease_until` 已过期的行才能被认领；执行期间 Worker 每 TTL/3 续租 `lease_until`，因此重复投递的第二个 Worker 无法并发执行同一阶段。执行结束或失败后租约立即释放，Asynq 重试可直接再次认领。
- 重复发布同一 Outbox 事件不会产生重复 Chunk/Inbox 行，可用以下查询核对：

```sql
SELECT count(*) FROM chunks WHERE document_version_id = '<version>';
SELECT count(*) FROM task_inbox WHERE idempotency_key LIKE '<pipeline>:%';
```

- 任务失败会按 Asynq 重试预算（最多 5 次）重试；预算耗尽后 Worker 的错误处理器写入 `task_dead_letters`（状态 `PENDING`），同时把 Inbox 置为 `FAILED`。以 `terminal:` 开头的错误（如 `unsupported_scanned_pdf`）跳过重试并直接记录终态。
- 运维接口（要求 session 凭据且为 tenant owner/admin）：

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| GET | `/api/v1/ops/tasks/:key` | TaskInspector：查看 inbox、stage、pipeline 与最近错误 |
| GET | `/api/v1/ops/dead-letters?status=` | 列出死信 |
| POST | `/api/v1/ops/dead-letters/:id/retry` | 清理原队列 archived 后重新投递到 `interactive` 队列，Inbox/Stage 复位，写审计 |
| POST | `/api/v1/ops/dead-letters/:id/discard` | 清理原队列 archived 并放弃死信（不重放），写审计 |
| POST | `/api/v1/ops/pipelines/:id/cancel` | 取消流水线，阻止后续阶段 |
| POST | `/api/v1/ops/reconcile?staleAfterSeconds=` | 手动触发当前租户的 reconciliation（只修复该租户的文档状态、inbox 租约、死信与阶段） |
| GET | `/api/v1/ops/metrics` | 指标快照（见第 7 节） |

- 表内操作都以调用者租户为边界：`stage_runs` 与 `task_inbox` 没有租户列，通过所属 `pipeline_runs` 或 `projection_runs` 确认归属；无法确认归属的任务按 404 处理，不会返回其他租户的数据。
- 人工重试/放弃会先删除该任务在 Asynq 原队列中的 archived 记录，再分别重投或关闭死信；成功后 `queues.*.archived` 应回到 0。`RETRYING` 状态的死信不能再次重放，避免并发重复投递。
- 人工重试后若任务成功，死信状态变为 `RETRYING`；下一次 reconciliation 确认 Inbox 已 `SUCCEEDED` 后置为 `RESOLVED`。也可直接调用 reconcile 立即收敛。
- 死信重放必须保持 payload 原样；不要手工修改 `idempotency_key`，否则会绕过 Inbox 幂等。

## 6. Reconciliation

Worker 每个 `RECONCILE_INTERVAL_SECONDS`（默认 60 秒）执行一次，也可通过接口触发：

- 修复 `pipeline_runs`/`document_versions`/`documents` 之间的状态漂移。
- 回收超过 `staleAfterSeconds` 仍处于 `PENDING`/`PROCESSING` 的 Stage；Inbox 回收两类行：`lease_until` 已过期的 `PROCESSING` 行，以及 `lease_until` 为空且超过 15 分钟未更新的 `PROCESSING` 行（handler 在写终态前退出留下的无主行）；正在心跳续租的任务不会被误判为失败。全平台维护循环还会清理父运行已被 purged 的历史无租户行，报告字段为 `inboxesAbandoned`。
- 父运行已被删除/清理后迟到的投递不会再创建 Inbox 行：claim 解析不到运行租户时返回 `stale delivery`，worker 记录 `stale_delivery_acked` 后直接确认，不会留下无租户的孤儿行。
- 对 Inbox 已 `SUCCEEDED` 的死信置为 `RESOLVED`。
- 重新入队停滞阶段；若文档已删除、版本已被替换则取消，若 `attempts >= 5` 则标记失败并写死信。
- reconciliation 是幂等的，可在任意时刻重复执行。
- 通过 HTTP 触发时只处理当前租户的数据；全平台维护循环由持有 leader 锁的单个 Worker 执行，租户 owner/admin 没有全平台入口。

```bash
curl -X POST "http://localhost:8082/api/v1/ops/reconcile?staleAfterSeconds=60" \
  -H "Authorization: Bearer <session-token>"
```

### 6.1 跨机制任务状态与转移表

`GET /api/v1/ops/tasks/:key`（tenant owner/admin）现在按 idempotency key 跨域解析：

- `kind`：`ingestion`、`projection`、`sync`、`answer`；
- `mechanisms[]`：归一化后的机制状态，字段包括 `mechanism`、`status`、`attempts`、`leaseUntil`、`nextAttemptAt`、`lastError`、`detail`；
- 原有 `task`/`inbox`/`pipeline`/`stage`/`outbox`/`deadLetter` 字段保留，便于查看原始行。

支持的 key 形式：Ingestion 的 stage key、Projection 的 `<runID>:<stage>`、同步的 `connector-sync:<runID>`、异步答案的 job ID。跨租户 key 一律返回 404；Projection stage 无 tenant 列，先按 run 的 tenant 校验。

八套机制及其状态来源：

| 机制 | 持久化位置 | 关键状态 | 运维动作 |
| --- | --- | --- | --- |
| Asynq retry | Redis（非任务表） | pending → retry → archived | 看 `/ops/metrics` 队列深度；耗尽后走死信 |
| Inbox lease | `task_inbox` | `PROCESSING` → `SUCCEEDED`/`FAILED` | 过期租约与无租约的无主行由 reconcile 接管 |
| Outbox attempts | `outbox_events` | 未发布 → `PUBLISHED`；`attempts`/`next_attempt_at` 退避 | 检查 Redis 与 outbox publisher |
| Stage attempts | `stage_runs` / `projection_stage_runs` | `PENDING` → `PROCESSING` → `SUCCEEDED`/`FAILED` | 死信重试、reconcile 重排 |
| Reconcile | 维护循环 | 修正漂移、回收过期 Stage、重开 outbox | `POST /ops/reconcile` |
| Stale expiry | 维护循环 | 过期同步运行/答案任务置 `FAILED` | 检查租约与 worker 存活 |
| Projection retry | `projection_runs`/`projection_stage_runs` | 运行中 → Ready/Failed；重试保留 attempt | 运营页重试失败阶段 |
| Sync retry | `sync_runs` | `PENDING` → `RUNNING` → `SUCCEEDED`/`PARTIAL`/`FAILED` | 取消、续跑或重试连接器 |

跨机制转移（节选，完整表见 `internal/status.Transitions`）：

| 机制 | 转移 | 触发 |
| --- | --- | --- |
| outbox_attempts | `PENDING → PUBLISHED` | publisher 成功入队 |
| outbox_attempts | `PENDING → PENDING` | 入队失败，attempts/next_attempt_at 前进 |
| inbox_lease | `PROCESSING → SUCCEEDED / FAILED` | 阶段完成或终态失败 |
| inbox_lease | `PROCESSING → PROCESSING` | 心跳续租；过期后由 reconcile 接管 |
| stage_attempts | `PENDING → PROCESSING → SUCCEEDED` | worker 执行成功 |
| stage_attempts | `PROCESSING → PENDING` | reconcile 重排停滞 Stage |
| asynq_retry | `retry → archived` | MaxRetry 耗尽，写死信 |
| reconcile | `STALE → PENDING / FAILED` | 租约过期后重排或耗尽重试 |
| stale_expiry | `RUNNING → FAILED` | 同步/答案租约过期 |
| projection_retry | `FAILED → PENDING` | 运营重试，新 attempt id |
| sync_retry | `RUNNING → PARTIAL` | 部分条目失败但运行结束 |
| answer_lease | `QUEUED/RUNNING → FAILED` | 维护扫描发现过期租约 |

### 6.2 无主 / 无租户 Inbox 残留清理

新版本不会再产生无租户的 `task_inbox` 行：父运行已被清理时的迟到投递会被 claim 判定为 `stale delivery` 并直接确认。升级前遗留的行仍需一次性清理；`scripts/m13_rls_acceptance.sh` 在 enforce 前要求这批行为 0。

以具备 `BYPASSRLS` 的维护角色执行（`ADMIN_DATABASE_URL` / 维护账号）。enforce 部署下 `rag_app` 看不到 `tenant_id IS NULL` 的行，用应用角色执行会得到“删 0 行”的假结果。先留证：

```bash
docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml exec -T postgres \
  psql -U "${POSTGRES_USER:-rag_platform}" -d "${POSTGRES_DB:-rag_platform}" -v ON_ERROR_STOP=1 -Atc "
SELECT idempotency_key, task_type, status, created_at, updated_at, lease_owner, lease_until
FROM task_inbox
WHERE tenant_id IS NULL OR tenant_id = ''
ORDER BY created_at;
"
```

只删除父运行已不存在的行，避免误删仍可追溯的记录：

```sql
DELETE FROM task_inbox ti
WHERE (ti.tenant_id IS NULL OR ti.tenant_id = '')
  AND ti.updated_at < now() - interval '15 minutes'
  AND NOT EXISTS (
    SELECT 1 FROM pipeline_runs pr
    WHERE pr.id = split_part(ti.idempotency_key, ':', 1)
  )
  AND NOT EXISTS (
    SELECT 1 FROM projection_runs prj
    WHERE prj.id = split_part(ti.idempotency_key, ':', 1)
  );
```

删除后复查同一 SELECT 为 0 行，再重跑 `./scripts/m13_rls_acceptance.sh`。若仍有行保留，说明父运行还在，先用 `GET /api/v1/ops/tasks/:key` 查看再决定，不要扩大删除范围。

## 7. 告警指标

`GET /api/v1/ops/metrics`（tenant owner/admin）返回：

| 字段 | 含义 | 建议告警 |
| --- | --- | --- |
| `counters` / `timings` | 进程内 HTTP 计数与耗时，重启清零 | 5xx 比例、P95 延迟 |
| `queues.{ingestion,interactive,maintenance}.pending/active/retry/archived` | 各 Worker Pool 深度；未创建的队列按 0 返回 | `pending` 持续增长、`archived > 0` |
| `operations.stages` | 24 小时内按阶段/状态的 `stage_runs` 计数 | `parse.failed` 增长 |
| `operations.parseFailureRate` | `parse.failed / (parse.succeeded + parse.failed)`，24 小时窗口 | > 0.2 持续 10 分钟 |
| `operations.modelErrors24h` | 24 小时内失败的 assistant 消息（模型错误） | 任意增长 |
| `operations.deadLetters` | 按 `PENDING`/`RETRYING` 分组的死信数 | 任意 `PENDING` |
| `operations.outboxBacklog` | `published_at IS NULL AND attempts < OUTBOX_MAX_ATTEMPTS` | 持续 > 0 且不下降 |

- `operations` 来自数据库，跨进程重启保留；`counters`/`timings`/`queues` 是进程级或实时 Redis 状态，API 重启后归零。
- Prometheus 抓取走独立监听器：设置 `METRICS_ADDR`（开发/测试可用 `0.0.0.0:9091`；留空则关闭）后，API 和 worker 各自在该地址只暴露本进程的 `GET /metrics`，返回 `text/plain; version=0.0.4`。`APP_ENV=production` 时只允许 `localhost` 或回环/RFC1918/ULA/link-local 的字面 IP，`:9091`、`0.0.0.0`、公网 IP 和普通主机名都会让启动校验失败。进程内 counters 输出为 `_total`，timings 输出为固定毫秒桶的 histogram（`_bucket{le="1|5|10|25|50|100|250|500|1000|2500|5000|10000|+Inf"}`、`_count`、`_sum`），另外保留 `<name>_max` gauge 供既有面板使用。P95 用 `histogram_quantile(0.95, sum by (le) (rate(<name>_bucket[5m])))` 计算。两个容器使用同一容器内端口不会冲突；可参考 observability overlay 的 `api:9090` 与 `worker:9091`。该监听器**没有租户鉴权**，必须只绑内网或回环地址：Compose 默认不发布该端口；本机抓取再加 `127.0.0.1:9091:9091` 映射，不要暴露到公网。绑定失败只记录 `metrics_listener_stopped`，不会拖垮 API 或 worker。
- `/api/v1/ops/metrics/prometheus` 仍保留，但它要求 tenant owner/admin session，仅用于人工排查；标准 Prometheus 无法携带该会话 cookie，不要把它作为抓取路径。
- 独立监听器只包含本进程的指标，不包含数据库窗口内的 `operations`；API 与 worker 的 counters/timings 是两套，抓取端需要分别配置 target 与告警。
- 解析失败率的分母只包含成功与失败，不含进行中的阶段；历史事故会在 24 小时后自动退出窗口。
- 检索耗时可通过 `timings["http_request_duration_ms{method=POST,path=/api/v1/search}"]` 观察。`model_errors_total` 只在各自进程内累加：API 的计数器覆盖检索/问答，worker 的入库 Embedding 计数器只在 worker 的 `/metrics` 暴露；`/ops/metrics` 是 API 路由，看不到 worker 进程计数，入库失败仍可看 `operations.stages.embed.failed`。`rerank_degraded_total{reason=resolve|error|breaker_open}` 记录 Rerank 降级次数：`resolve` 为知识库绑定解析失败，`error` 为供应商调用失败，`breaker_open` 为熔断期间跳过调用；降级时检索仍返回关键词/向量融合结果（`rerankApplied=false`），`model_errors_total` 只统计真实的解析/调用错误。`evidence_dropped_total{reason=duplicate_in_document|document_quota}` 按查询计数（一次查询丢弃过才加一，不代表条数）：`duplicate_in_document` 是同一文档内重复文本被折叠（重复页、复制块），`document_quota` 是超出 `max_per_document`（默认 3）的证据被截掉；对应 span 属性为 `evidence.dropped_duplicate_in_document` 与 `evidence.dropped_by_document_quota`。

Worker 每分钟（`RECONCILE_INTERVAL_SECONDS`）把部署级积压写为 gauge，随 `/metrics` 暴露：

| 指标 | 含义 | 告警阈值（`deploy/observability/alerts.yml`） |
| --- | --- | --- |
| `queue_depth{queue,state}` | Asynq 各队列 pending/active/retry/archived | pending > 100 持续 10 分钟；retry > 0 持续 15 分钟；pending > 0 且全部队列 active == 0 持续 10 分钟（`RagQueueStalled`） |
| `outbox_backlog` | 未发布且未达 `OUTBOX_MAX_ATTEMPTS` 的事件数 | > 100 持续 10 分钟 |
| `inbox_expired_leases` | `PROCESSING` 且租约已过期的 inbox 行数 | > 0 持续 5 分钟 |
| `projection_pending_runs` | 非终态 projection run 数 | 用于排查，不单独告警 |
| `projection_lag_seconds` | 最老的非终态 projection run 年龄（投影游标滞后的可观测代理） | > 900 秒持续 10 分钟 |

API 进程还会写入两类容量 gauge，用来把 M13 D6/D7/D9 的触发条件从“人判断”变成告警：

| 指标 | 含义 | 告警（`deploy/observability/alerts.yml`） |
| --- | --- | --- |
| `sse_tails_active` | 当前处于轮询中的问答 SSE tail 连接数（进入 tail 加一、退出减一） | > 100 持续 10 分钟（D7 触发） |
| `graph_snapshot_entities` / `graph_snapshot_relations` | 最近一次图查询加载的快照实体/关系数 | 任一 > 10000 持续 5 分钟（D6 触发） |
| `db_pool_in_use` / `db_pool_max_open` | 连接池占用与上限（每 15 秒采样一次） | 占用 > 90% 持续 10 分钟（D9 候选） |
| `db_pool_wait_count` / `db_pool_wait_seconds` | 进程启动以来等待连接的次数与总时长 | 10 分钟内有等待（配合占用率判断 D9） |

### 7.1 告警、面板与 SLO 包

`deploy/observability/` 提供可直接部署的 Prometheus、Alertmanager、Grafana 配置：

- `prometheus.yml`：抓取 `api:9090` 与 `worker:9091`；`alerts.yml`：可用性/流水线/模型与 MCP（可用性、5xx、P95、解析失败、队列积压、队列停滞、队列重试、outbox、inbox 过期租约、投影滞后、模型错误、模型预算预警/硬上限阻断/降级链、检索质量回归与 MCP 工具异常/鉴权拒绝/超时）共 18 条规则，另有 4 条容量触发规则（SSE tail 并发、图快照规模、连接池占用、连接池等待）与 3 条合规告警规则（审计链篡改、模型出站白名单阻断、DLP 阻断尖峰），合计 25 条；`alertmanager.yml`：`severity=page` 走值班 webhook、`severity=ticket` 走工单 webhook（URL 由部署方替换）。
- `grafana/`：数据源、dashboard provider 与 `RAG Platform Overview` 面板（5xx、P95、队列、outbox、inbox、投影滞后、解析失败、模型错误）。
- 本地或 POC 可叠加 `deploy/docker-compose/observability.compose.yml`：为 api/worker 打开 metrics 监听器，并启动 Prometheus `:9092`、Alertmanager `:9093`、Grafana `:3000`。该 overlay 不是生产清单；生产必须把 `METRICS_ADDR` 绑定到回环/私网地址，并替换 Grafana 默认密码与 webhook。
- `make observability-check`（CI `observability` job）校验 Prometheus 配置、规则、告警单元测试、Compose overlay 与面板 JSON，不需要运行栈。
- SLO 建议：API 可用性 99.9%/月、非流式 API P95 < 1s、入库成功率 ≥ 99%、问答终态成功率 ≥ 99%；RTO/RPO 沿用 A1 的 3600s/900s。`severity=page` 立即通知值班，`severity=ticket` 进入下一个工作日工单。

### 7.2 门禁阻断：Inbox 无租户残留

这条不是 Prometheus 指标，而是 RLS 门禁的阻断项：`scripts/m13_rls_acceptance.sh` 报 `task_inbox has N unattributable rows`，或升级/enforce 预检提示存在 `tenant_id IS NULL` 的行。处理步骤与 §6.2 相同，值班可直接执行。

先留证（必须用具备 `BYPASSRLS` 的维护角色；`rag_app` 在 enforce 下看不到这些行）：

```bash
docker compose --env-file .env -f deploy/docker-compose/docker-compose.yml exec -T postgres \
  psql -U "${POSTGRES_USER:-rag_platform}" -d "${POSTGRES_DB:-rag_platform}" -v ON_ERROR_STOP=1 -Atc "
SELECT idempotency_key, task_type, status, created_at, updated_at, lease_owner, lease_until
FROM task_inbox
WHERE tenant_id IS NULL OR tenant_id = ''
ORDER BY created_at;
"
```

只删除父运行已不存在的行（超过 15 分钟），避免误删仍可追溯的记录：

```sql
DELETE FROM task_inbox ti
WHERE (ti.tenant_id IS NULL OR ti.tenant_id = '')
  AND ti.updated_at < now() - interval '15 minutes'
  AND NOT EXISTS (
    SELECT 1 FROM pipeline_runs pr
    WHERE pr.id = split_part(ti.idempotency_key, ':', 1)
  )
  AND NOT EXISTS (
    SELECT 1 FROM projection_runs prj
    WHERE prj.id = split_part(ti.idempotency_key, ':', 1)
  );
```

删除后复查同一 SELECT 为 0 行，并重跑 `./scripts/m13_rls_acceptance.sh`。若仍有行保留，说明父运行还在，先用 `GET /api/v1/ops/tasks/:key` 判断再处理，不要扩大删除范围。

## 8. 模型网关故障演练

目标：确认解析/Embedding 失败可观测、可重试，并且不会静默产生不完整索引。

1. 选择隔离环境（`rag-eval` 或临时 Compose 项目），不要在生产执行。
2. 将 `EMBEDDING_BASE_URL` 指向不可达地址，或只停止 Worker 到模型网关的出口网络。
3. 上传一个小 Markdown 文档；观察阶段停在 `embed`，5 次重试后死信出现，`/ops/metrics` 的 `stages.embed.failed` 与 `deadLetters.PENDING` 增长（`modelErrors24h` 只统计问答生成失败，本演练中应保持 0）。
4. 恢复网关，调用 `/ops/dead-letters/:id/retry`；文档应达到 `EVIDENCE_READY`，死信经 reconcile 变为 `RESOLVED`。
5. 若只断开 Embedding，本地 `EMBEDDING_TIMEOUT_SECONDS`（默认 60 秒）决定单次失败耗时；演练前确认重试总时长在可接受范围。

注意：纯检索不调用生成模型；`modelErrors24h` 只反映问答生成失败。入库 Embedding 失败体现在 `operations.stages.embed.failed`；Worker 进程内的 `model_errors_total{stage="embed"}` 不通过 `/ops/metrics` 暴露。

### 8.1 Chat / Rerank 模型绑定

- 可路由模型来自两处：部署配置（`LLM_CHAT_MODEL`、`CHAT_MODELS`、`LLM_RERANK_MODEL`、`RERANK_MODELS`，每项可写成 `name` 或 `name@version`，版本只用于审计）与租户供应商目录（数据库）。部署目录在启动时构建，改 env 需重启 api；租户目录通过管理面或 API 写入，**下一次请求即生效，无需重启**。`CHAT_MODELS`/`RERANK_MODELS` 只在对应 `*_SOURCE=remote` 时额外登记，离线适配器固定一个模型。
- **租户供应商**：`GET/POST /api/v1/models/providers`、`PATCH/DELETE /api/v1/models/providers/{id}`、`POST /api/v1/models/providers/{id}/test`，仅租户 Owner/Admin 且仅 session 凭据；`GET /api/v1/models/catalog` 对所有已认证成员开放（只返回模型名、能力、维度、来源与启用状态，不含端点或密钥）。管理台「模型供应商」页签与知识库设置的「模型路由」分区调用同一组接口。当前支持 `openai_compatible` 与 `ollama` 两类端点；Azure 专用协议（deployment 路径 + `api-key` + `api-version`）未实现，保存时直接拒绝，避免出现无法执行的配置。
- **密钥**：供应商 API Key 用与连接器凭据相同的 keyring 加密（`CONNECTOR_ENCRYPTION_KEYS`/`ACTIVE_KID`，见 §9），列名 `api_key_cipher`；接口与日志都不回显，列表只返回 `apiKeySet`。更新时 `api_key` 缺省表示保持原值，空串表示清除。
- **目录约束**：模型名在租户内唯一且不能与部署目录重名；Embedding 条目必须给出正维度；被知识库绑定的模型不能删除、不能改能力/维度（只能改版本），供应商有被绑定模型时不能删除，均返回 409。Embedding 条目本轮只登记（维度与健康），知识库的 Embedding 绑定在有文档后仍锁定，逐知识库路由与重新嵌入属于 D3。
- 知识库绑定通过 `PATCH /api/v1/knowledge-bases/{id}` 的 `chat_model`、`rerank_model` 字段设置；空串清除覆盖，回到部署默认。绑定写入前会校验模型已登记、能力匹配且供应商已启用，未登记或已停用返回 400；每次实际变化都写 `audit_logs`（`resource_type=model_binding`）。供应商创建/更新/删除/测试写 `model_provider_created|updated|deleted|tested`（`resource_type=model_provider`），不记录密钥。
- 运行路径会做两次保护：绑定模型已不在目录中（例如回滚部署）时自动降级到部署默认；绑定供应商健康探测失败时也降级到默认。供应商健康结果按 `provider.id + updated_at` 缓存 30 秒，目录一旦被编辑（`updated_at` 变化）即重新探测并重建适配器；多副本各自缓存，最长 30 秒最终一致。默认模型同样不可用时请求失败（问答记录 `model_error`），不会静默切换。
- 路由按请求命名：只有问答/检索携带知识库上解析出的模型名时才选择租户供应商；会话标题、查询改写、Wiki/图谱投影与 Worker 任务没有绑定上下文，继续使用部署默认适配器。
- Chat 与 Embedding 适配器同样受熔断、租户并发舱壁与有界重试保护：连续 5 次失败熔断 30 秒，期间不调用供应商；每租户每能力最多 4 个并发调用；只对 transport/429/5xx 重试，Chat 最多 2 次尝试，Embedding 每批保持 3 次尝试。租户来自请求或任务上下文（`tenantdb.WithTenant`），缺失时使用进程级兜底舱壁。
- Rerank 是唯一允许降级的模型调用：绑定解析失败、供应商调用失败或熔断打开时，检索退回 rerank 前的关键词/向量融合顺序继续问答（`rerankApplied=false`），只损失重排序，不会让整次问答失败。降级原因通过 `rerank_degraded_total{reason=resolve|error|breaker_open}` 与 `rerank_degraded` 日志观察；`model_errors_total` 仍只统计真实的解析/调用错误。适配器连续失败 5 次后熔断 30 秒，期间直接使用融合顺序；冷却后只放行一个探针，成功即恢复。Chat 生成仍按上一条硬失败，不会静默降级。
- 探测地址默认从各适配器的 base URL 推导：chat 与 embedding 用 `<base>/models`，rerank 用 `<base>/health`；可用 `CHAT_HEALTH_URL`、`EMBEDDING_HEALTH_URL`、`RERANK_HEALTH_URL` 覆盖（留空即用默认）。探测是带 Bearer 凭据的 `GET`，单次超时 3 秒；401/403（凭据被拒）和 5xx 判为不健康，其余状态（含 404）只要求网关可达，避免因供应商没有标准健康路径而误降级。
- 当前健康快照可通过租户 owner/admin 的 `GET /api/v1/ops/metrics` 查看（`modelHealth` 数组，含 `model`、`provider`、`version`、`healthy`、`checkedAt`），也可从同一鉴权路由 `GET /api/v1/ops/metrics/prometheus` 抓取 `model_health{model,provider,version}` gauge（1 健康、0 不健康）。`model_health` 目前只在 API 进程的这条路由上暴露，不在 `METRICS_ADDR` 的无鉴权监听器里；需要自动告警时，让抓取端带 owner/admin 会话访问该路由，或对 `modelHealth` 做巡检。
- `TENANT_MODEL_REQUESTS_PER_MINUTE` 限制每租户、每能力（chat/rerank/embedding）每分钟的模型解析次数，超限返回 `quota_exceeded`。它按进程内固定 1 分钟窗口计数，多副本部署时每个副本各自计数；需要全局硬预算时应在上游网关限流。
- Embedding 绑定不受这套运行时切换影响：知识库有文档后仍不能改模型或维度，需走受管重建。
- 迁移 `0020_model_registry.sql` 只新增 `chat_model`、`chat_model_version`、`rerank_model`、`rerank_model_version` 四列（`ADD COLUMN IF NOT EXISTS`，可重复执行；回滚删列即可，不触碰 Embedding 列）；`0029_model_provider_catalog.sql` 新增 `model_providers`、`model_catalog_entries` 两张租户表，带 RLS 与 shadow 触发器，`.down.sql` 反序删表。回滚 0029 前先清空知识库上的租户模型绑定，否则绑定会降级到部署默认（不影响问答可用性）。
- **为什么 `.env` 不展示界面「组织模型服务」的配置**：组织级的模型供应商地址、加密 API Key 与可用模型条目保存在 PostgreSQL（`model_providers` / `model_catalog_entries`），通过 `secretbox` 信封加密存储密钥，不会回写到本地 `.env`；`.env` 仅承载部署级全局默认模型（`LLM_*`）与可选兜底 `OCR_VISION_MODEL`。
- 迁移 `0049_tenant_vision_model.sql` 为 `tenants` 增加 `ocr_vision_model`（默认空串表示继承部署 `.env` `OCR_VISION_MODEL`；`__disabled__` 表示组织显式关闭），通过 `GET/PUT /api/v1/models/vision` 管理并记录 `update_vision_model` 审计（`resource_type=tenant_config`），Worker 按租户实时读取生效，无需重启容器。

## 9. 身份与密钥轮换

- **APP_ENV 枚举**：只接受 `development`、`test`、`production`（忽略首尾空白与大小写）；未知值让所有进程在启动校验阶段失败，避免把拼写错误当成非生产环境绕过 production fail-fast。
- **CONFIG_PROFILE**：`dev`（默认，保持现有默认值）、`eval`（`CHAT_SOURCE`/`EMBEDDING_SOURCE=local`、`TENANT_RLS_MODE=off`、异步答案关闭）、`on-prem`（`TENANT_RLS_MODE=enforce`、异步答案开启、开发身份关闭）、`saas`（在 on-prem 基础上强制 secure cookie）。profile 只在变量未显式设置时提供默认值，显式环境变量始终优先；未知 profile 启动失败。
- **生产密钥 fail-fast**：`APP_ENV=production` 时启动校验拒绝仓库默认值。JWT 必须显式设置 `JWT_SIGNING_KEYS`，不能回落到 `JWT_SIGNING_KEY` 的开发单键；`API_KEY_PEPPER`、`S3_ACCESS_KEY`/`S3_SECRET_KEY`（含 MinIO 默认值），以及 `DATABASE_URL`、`MAINTENANCE_DATABASE_URL`、`ADMIN_DATABASE_URL` 中的占位密码都会让进程以 `configuration_invalid` 退出。被拒绝的值包括 `.env.example` 的 `replace-with-a-random-*`、`change-me-*`、`rag-local` 和编译内置的 `local-*-change-me`。非生产环境保留这些默认值；生产允许数据库 URL 不带密码（证书/peer 认证），但不接受已知占位密码。
- **JWT 会话**：`JWT_SIGNING_KEYS=kid1:secret1,kid2:secret2` + `JWT_ACTIVE_KID=kid2`。新会话用 active kid 签发，旧 kid 继续验签；确认旧会话过期后移除旧 kid。只设置 `JWT_SIGNING_KEY` 时使用该单键（仅限非生产）。
- **API Key**：数据库只保存 `sha256(pepper + raw)`；明文只在创建响应返回一次。轮换 `API_KEY_PEPPER` 会让全部已签发 key 立即失效，需重新签发并通知调用方。
- **连接器凭据密钥**：新信封固定为 `v2:<kid>:<base64(nonce||sealed)>`，AAD 绑定 `v2:<kid>`。单键模式继续使用 `CONNECTOR_ENCRYPTION_KEY`（kid 固定为 `legacy`）；轮换时改用 `CONNECTOR_ENCRYPTION_KEYS=kid1:key1,kid2:key2` + `CONNECTOR_ENCRYPTION_ACTIVE_KID=kid2`，新写入用 active kid，旧 kid 保留用于解密历史信封。移除某个 kid 会让引用它的连接器立即不可解密（本轮没有批量重加密），所以轮换只加不删；历史的 `v1:` 信封始终用 `legacy` 键解密。设置 `CONNECTOR_ENCRYPTION_KEYS` 时 `CONNECTOR_ENCRYPTION_ACTIVE_KID` 必填，重复/空 kid、非法 key 和缺失的 active kid 都会让启动失败。
- **OIDC**：`OIDC_ISSUER` 必须指向可发现（discovery）的 issuer；`OIDC_AUTO_PROVISION=false` 时只允许已存在的 membership 登录。可选配置 `OIDC_GROUP_CLAIMS`（逗号分隔，默认 `groups,roles,realm_access.roles`，支持 Okta `groups`、Azure AD/Entra `roles`/`groups` 与 Keycloak `realm_access.roles`/`resource_access.<client>.roles` 点号路径）、`OIDC_GROUP_ROLE_MAP`（分号分隔 `组或角色=owner|admin|member|viewer`，多组取最高权限）与 `OIDC_DEFAULT_ROLE`（回落角色）；一旦显式设置 `OIDC_GROUP_ROLE_MAP`，再次登录会同步更新成员角色（角色降级会立刻撤销该租户既有 `auth_sessions` 并递增授权 revision），未命中任何映射组且 `OIDC_DEFAULT_ROLE` 为空时拒绝登录（403）并撤销该租户会话。未配置 `OIDC_GROUP_ROLE_MAP` 时保留既有手工成员角色。登出会撤销 `auth_sessions` 行并清除 HttpOnly cookie；刷新沿用同一 `token_id`，不延长会话 TTL。
- **LDAP/AD**：`LDAP_ENABLED=true` 时 `LDAP_URL`、`LDAP_BIND_DN`/`LDAP_BIND_PASSWORD`、`LDAP_BASE_DN`、`LDAP_TENANT_ID` 必填。服务账号只读搜索用户，随后用用户凭据 bind 验证密码，密码不落库；组按 `LDAP_GROUP_ROLE_MAP`（分号分隔，`组DN或CN=role`，取最高权限）映射到 `owner/admin/member/viewer`，未匹配且 `LDAP_DEFAULT_ROLE` 为空时拒绝登录。`LDAP_USER_FILTER`/`LDAP_GROUP_FILTER` 必须含 `%s`；AD 可用 `memberOf`，OpenLDAP 可用 `(&(objectClass=groupOfNames)(member=%s))`。生产必须使用 `ldaps://` 或 `LDAP_START_TLS=true`，除非显式设置 `LDAP_ALLOW_INSECURE=true`。Worker 按 `LDAP_SYNC_INTERVAL_SECONDS` 全量同步用户/角色，目录中消失的用户会失去 membership 且其 `auth_sessions` 立即撤销；本地联调用 `deploy/docker-compose/ldap.compose.yml`。
- **SCIM 2.0 供给（Okta / Microsoft Entra ID / Keycloak）**：设置 `SCIM_ENABLED=true` 开启 `/api/v1/scim/v2`（提供 `ServiceProviderConfig`、`ResourceTypes`、`Schemas`、`Users` 与 `Groups` 端点，支持全量 `PUT`、RFC 7644 增量 `PATCH` 含 Okta 无路径对象补丁与 Entra ID `members[value eq "..."]` 过滤路径及大小写不敏感操作、以及安全白名单 `filter` 查询）。组织 Owner/Admin 在管理台「成员」页签或通过会话鉴权的 `POST /api/v1/scim/tokens` 签发租户隔离的专用 `scim_...` Bearer Token（与 `API_KEY_PEPPER` 加盐哈希存储，明文仅展示一次；SCIM 令牌仅限 `/api/v1/scim/v2/*`，不可访问普通 API，普通会话/API Key/开发头亦不可访问 SCIM 端点）。可选配置 `SCIM_GROUP_ROLE_MAP`（分号分隔 `组名或externalId=owner|admin|member|viewer`，多组取最高权限）与 `SCIM_DEFAULT_ROLE`（回落角色；设置 `SCIM_GROUP_ROLE_MAP` 且 `SCIM_DEFAULT_ROLE` 为空时无映射组的用户默认无租户权限）。停用（`active=false`）或删除（`DELETE /Users/:id`）会在同一事务内移除租户成员/知识库成员/文件夹 ACL、立即撤销该租户所有 `auth_sessions` 与该用户签发的 `api_keys`、递增授权 revision，并阻止 OIDC/LDAP 自动重新开通；最后一名租户 `owner` 受防锁死保护不可通过 SCIM 降级或停用。全部变更写入 `audit_logs`（含 `token=<id>`），实栈隔离验收运行 `make b3b2-acceptance`。
- **反向代理与客户端 IP**：`HTTP_TRUSTED_PROXIES` 是逗号分隔的代理 IP/CIDR 列表，只有来自这些地址的 `X-Forwarded-For`/`X-Real-IP` 会被用于审计、限流和配额的客户端 IP。留空表示不信任任何代理，审计 IP 取 TCP 对端；`0.0.0.0/0` 与 `::/0` 会在启动校验被拒绝，避免把客户端 IP 重新交给调用方控制。部署在 Nginx/网关之后时，把实际的代理网段填入该变量，不要使用通配网段。
- **CSRF**：会话 cookie 为 `HttpOnly` + `SameSite=Lax`；此外，携带会话 cookie 的写请求（POST/PUT/PATCH/DELETE）要求 `Origin`（缺失时回退 `Referer`）与请求 Host、`WEB_PUBLIC_URL` 或开发工作台源一致，否则返回 403。Bearer/API Key 请求不依赖 cookie，不受该检查影响。
- **撤销**：删除知识库成员会同时提升 `knowledge_bases.acl_version` 与 `authorization_revisions`，后续检索按新 revision 重建 scope；不需要手工清 Redis。
- **租户成员变更**：修改租户角色或移除租户成员时，在同一事务内按 `tenant_id + user_id` 撤销该用户的 `auth_sessions`；用户的下一次请求直接返回 401，不再等待 JWT 自然过期。仅删除知识库成员不会撤销租户会话，知识库权限仍按 revision 即时生效。

## 10. 文档生命周期与保留

- 删除为软删除：`documents.deleted_at/deleted_by/purge_after` 写入，Chunk 与证据包保留以便恢复；检索、列表、详情和预览全部过滤已删除文档。
- `DOCUMENT_RETENTION_DAYS`（默认 30）决定 `purge_after`。到期后 Worker 维护循环硬删除版本、Chunk、证据包、流水线、Outbox/Inbox 行、死信和对象存储文件。
- `AUDIT_RETENTION_DAYS`（默认 180，0 表示永久保留）只作用于 `audit_logs`。Worker 每小时按 `created_at` 批量删除过期行（每批 1000 条，每轮最多 10 批），并由 `audit_logs_created_at_idx` 支撑。
- `STREAM_EVENT_RETENTION_DAYS`（默认 7，0 表示永久保留）只作用于 `stream_events`。它保存的是 SSE 断线续传缓冲，不是问答历史；回答正文、引用和证据集都在 `messages` / `message_citations` / `evidence_set` 中。Worker 用同一套每小时批量清理（每批 1000 条，每轮最多 10 批），索引为 `stream_events_created_at_idx`。超过保留期后，旧请求的 `ReplayEvents` 返回空事件列表，但消息历史仍可正常读取；不建议从 `messages` 反向重建事件。
- `TASK_HISTORY_RETENTION_DAYS`（默认 90，0 表示永久保留）只作用于入库任务历史：状态为 `EVIDENCE_READY`/`FAILED`/`CANCELLED` 且 `updated_at` 超过保留期的 `evidence` 流水线，以及状态为 `RESOLVED`/`DISCARDED` 且 `resolved_at` 超过保留期的死信。每轮每小时清理，每批 200 条、最多 10 批；删除顺序为 `stage_runs` → `outbox_events`（按流水线 ID 与文档版本 ID 两种聚合）→ `task_inbox`（`<pipelineID>:%`）→ `pipeline_runs`，死信按 `id` 删除。索引为 `pipeline_runs_status_updated_idx` 与 `task_dead_letters_status_resolved_idx`（迁移 0022）。`PENDING`/`RETRYING` 死信、未终态流水线以及文档版本/Chunk/证据包永远不会被这条规则删除；投影运行（`projection_runs`）也不受影响。保留期后若旧 Asynq 任务被重新投递，对应 `task_inbox` 键已不存在，worker 会重新校验版本并幂等重跑。
- SSE 回答流在空闲时每 15 秒写入一行 `: ping` 注释帧。EventSource 与 Web 端的 `parseSSEBlock` 都会忽略注释帧，但反向代理会把它当作流量，不再因等待模型输出期间没有数据而断开连接。
- 恢复（`POST /documents/:id/restore`）清空删除标记并按最新版本是否完整恢复为 `EVIDENCE_READY` 或 `STORED`；超过保留窗口返回冲突。
- 硬清理（`POST /documents/:id/purge`）只允许针对已软删除文档，立即删除全部派生数据与 S3 对象，不可恢复。
- 版本回滚（`POST /documents/:id/versions/:versionID/activate`）会复用被替换版本的 STALE 证据包与 Chunk，不重新 Embedding；前一版本标记 `CANCELLED`。

### 10.1 可续传与批量上传（B30）

- 上传会话把文件切成固定大小分片（`UPLOAD_PART_SIZE_MB`，默认 16、最小 5），会话有效期 `UPLOAD_SESSION_TTL_SECONDS`（默认 24h）。分片写入对象存储，API 不缓冲整文件。
- `transport=direct`：浏览器直接 PUT 预签名 URL，需配置浏览器可达的 `S3_PUBLIC_ENDPOINT`，并允许 Web 源访问对象存储（本地 MinIO 用 `MINIO_API_CORS_ALLOW_ORIGIN=http://localhost:5173`）。`transport=proxy`：分片走 `PUT /api/v1/uploads/:id/parts/:n`，API 流式转给对象存储，不需要 CORS；两种模式都支持断线续传。
- 分片请求按 `HTTP_READ_TIMEOUT_SECONDS`（默认 900s）计时，失败只重传该分片；批量上传在前端队列中串行/小并发执行，单文件失败不影响其余文件。
- 配额在创建会话时预占，`complete` 在注册事务内结算；活跃会话上限为 `UPLOAD_MAX_ACTIVE_PER_TENANT`（默认 20）与 `UPLOAD_MAX_ACTIVE_PER_KB`（默认 10）。过期会话由 Worker 维护循环 abort multipart 并标记 `expired`，`upload_sessions_active` 与 `upload_sessions_reserved_bytes` 指标可在 `/ops/metrics` 与 Prometheus 抓取。
- 运维重试：`complete` 幂等；会话在 `completing` 状态中断后，再次调用会先查已注册流水线或已合成对象并继续，不会产生第二个版本。中止用 `DELETE /api/v1/uploads/:id`。
- 终态会话（completed/aborted/expired）按 `UPLOAD_SESSION_RETENTION_DAYS`（默认 30）由 worker 清理；活动会话不受影响，0 表示永久保留。
- parser 升级后可用 `scripts/reparse_kb.sh <kb-id>` 按 100 个文档一组调用 batch reparse；支持 `DRY_RUN=1`、`API_BASE` 与 `API_KEY`。

### 10.2 大表格与流式解析（B34）

- `PARSER_VERSION=docreader-b40-v1`。worker 通过 client-streaming `ParseDocumentStream` 分帧（`DOCREADER_STREAM_CHUNK_KB`，默认 2MiB）发送源文件，docreader 写入只读容器内 `/spool` tmpfs（`DOCREADER_SPOOL_MB` 默认 384MiB，`DOCREADER_SPOOL_CONCURRENCY` 默认 2）；spool 计入 docreader 2GiB 内存限制，请求结束/取消后立即删除。
- 单文件上限 `DOCREADER_MAX_FILE_MB`（默认 150MB）是 API 上传校验、worker 尺寸声明与 docreader 接收/解析共用的唯一值。api/worker 通过 `env_file` 读取根 `.env`；docreader 是解析不可信文档的沙箱，只接收 `DOCREADER_*` 白名单变量，由 Compose 插值读取该值，因此启动栈时需带 `--env-file .env`（`scripts/*.sh` 与 quickstart 均已如此）。docreader 会额外做启动校验，要求 `DOCREADER_SPOOL_MB ≥ DOCREADER_MAX_FILE_MB × DOCREADER_SPOOL_CONCURRENCY`（默认 150×2=300MiB，384MiB 留有余量），不满足时直接启动失败而不是在上传中途报错。`/healthz` 同时返回 `max_file_mb`、`spool_mb`、`spool_concurrency` 便于核对。
- 表格预算：`DOCREADER_MAX_ARCHIVE_BYTES`（默认 2GiB）、`DOCREADER_MAX_PART_BYTES`（64MiB）、`DOCREADER_MAX_READ_BYTES`（2GiB）、`DOCREADER_MAX_TABLE_ROWS_PER_SHEET`（5 万）、`DOCREADER_MAX_TABLE_ROWS`（全局行安全阀，默认 200 万）、`DOCREADER_TABLE_ROW_BATCH_ROWS`（行批次，默认 5000）、`DOCREADER_TABLE_WINDOW_ROWS`（10–50，默认 50）、`DOCREADER_TABLE_SAMPLE_ROWS`（默认 50）、`DOCREADER_MAX_TABLE_BLOCKS`（进程安全阀，默认 2 万）、`DOCREADER_MAX_SHEET_BLOCKS`（单 sheet 预算，默认 2000）、`DOCREADER_TABLE_STORAGE_FULL_MAX_ROWS`（A 档全量入库上限，默认 20 万）、`DOCREADER_TABLE_STORAGE_METADATA_MIN_ROWS`（C 档仅元数据阈值，默认 500 万）。条目数/压缩比/单部件仍为硬拒绝；行/表/块超预算为软截断并写 `[truncated]`。多 sheet 文档按 sheet 独立预算，单个超大 sheet 不再耗尽整个工作簿的 block 配额。
- xlsx 使用 `iterparse` 逐行解析；CSV 支持 UTF-8/GB18030 与分隔符嗅探。表格 block `kind=table` 的文本为“首行表头 + `a | b | c` 行”，单元格内管道与换行会被转义/压平；入库切块时每个 chunk 重复表头并保留 sheet/行范围。
- B40 起 docx 的 `w:tbl` 与 pptx 的 `a:tbl` 也按 `kind=table`、表资产与行批次入库；合并单元格横向按左上值铺满、纵向延续，嵌套表与批注转为文本。图片、图表、脚注/尾注/批注（docx）与图片、图表、备注页（pptx，排除页码/页脚占位）分别计入 `skipped_images/skipped_charts/skipped_notes`，在文档页覆盖卡片展示并写入回答 coverage 警告，不作为检索证据；PDF 表格/版面与 OCR 仍归 B7a。
- 多 sheet 覆盖与存储档位（B38/B39）：每个源 sheet 都有目录项，`parse_status` 为 `parsed/truncated/sampled/metadata/skipped/failed`。档位只决定 block/向量预算：A 档（默认 ≤20 万行）全部行进入关键词行组，B 档（20 万–500 万行）只保留 schema/统计/样本块，C 档（>500 万行）仅元数据；原始行一律由 B39 写入 tablehouse Parquet，Postgres 不再写 `table_rows`。文档版本分开记录 `parsed_sheets/total_sheets`、`parsed_rows/total_rows`、`keyword_rows`、`vector_rows/vector_sheets`；B39 起 `parsed_rows` 为实际扫描/落库行数，`/tables/query` 对已 materialize 的 sheet 一律走列式副本，不再返回 `table_rows_not_indexed`。摘要行仍不得当作行证据。旧版本未重解析时 `coverage_known=false`，且查询返回 `table_needs_reparse`。
- 解析预算独立于入库任务：`DOCREADER_PARSE_TIMEOUT_SECONDS`（Go 默认 300s，`.env.example` 为适配长扫描件全文件 OCR 默认配为 600s；同级 `DOCREADER_TASK_TIMEOUT_SECONDS` 在 Go 默认 120s、`.env.example` 默认 600s）。升级 parser 版本后，旧文档需通过 reparse/重建获得表格行为。
- 可观察：docreader 每次成功解析输出 `parse_complete` 日志（blocks、truncated、total/indexed rows/sheets、elapsed_ms），worker 输出 `document_parsed` 日志；解析统计同时通过 `GET /documents/:id/content` 暴露给文档页。
- blocks 返回：worker 优先使用 bidi `ParseDocumentBlocks`，docreader 每 `DOCREADER_BLOCK_BATCH`（默认 200）块发送一次，最后发送统计摘要；单条 gRPC 消息不再包含整份文档的全部 blocks。
- CSV 使用逐行增量读取，不再整文件载入内存；spool 不可写时 `/healthz` 返回 `spool_ok:false`，流式请求返回可重试的 `spool_unavailable`。
- embedding 护栏：`EMBEDDING_CHUNK_WARNING_THRESHOLD`（默认 5000）只告警；`EMBEDDING_MAX_CHUNKS_PER_DOCUMENT`（默认 0）为硬上限，超限返回 `embedding_budget_exceeded`。解析/截断/行数/spool 拒绝/embedding 预算均有 `ingestion_*` 指标（worker 配置 `METRICS_ADDR` 后暴露）。
- 已知边界：图片/扫描页/Office 内嵌媒体仍由 B7a 承接；B34 不改变图片内容语义。

### 10.3 投影批次一致性与增量同步（B35）

- 变更日志：证据发布、版本替换、文档删除/恢复和 ACL 变化都会在业务事务内追加 `projection_changes` 并推进 `knowledge_projection_states.target_epoch`。删除 tombstone 保留到对应 epoch 被应用。
- 批次窗口：worker 在最后一次变更静默 `PROJECTION_BATCH_QUIET_SECONDS`（默认 60s）后为每个知识库/投影创建**一个** run；持续写入超过 `PROJECTION_BATCH_MAX_WAIT_SECONDS`（默认 1800s）时强制创建。手动“立即整理”仍可绕过窗口。
- epoch 化 run：run 记录 `base_epoch/target_epoch`；完成时若 `target_epoch` 已落后，标记 `SUPERSEDED` 且不发布，由批次窗口追赶。run 期间新增只推进 epoch，不取消当前 run；删除/ACL 立即取消活跃 run。
- 立即失效：文档删除/ACL 变化在 API 事务内写 delete/acl 变更、按 `wiki_page_sources` 反查页面并标 stale、删除知识索引、把图谱快照标 stale，并关闭 wiki/graph 能力；恢复只写 add 变更，页面保持 stale 直到重建完成。
- Wiki generation：`wiki_generations`/`wiki_generation_pages` 记录整库待发布版本；未变化页 carried forward，审核拒绝的页按上一 ACTIVE 版本作为 exception 沿用。全部页面审核完成后 generation 才变 READY，并用一次 CAS 切换 `active_wiki_generation_id` 与所有页面发布版本，读者不会混读新旧 generation。回滚沿用上一 generation。
- 图谱快照：审核/激活要求快照 `target_epoch` 等于当前目标；数据变化后的旧快照只能重建，不能激活。
- 可观察：`/healthz` 与知识库/投影状态可对照 `targetEpoch/appliedEpoch`；新增 run 日志 `projection_batch_scheduled`，过期 run 状态为 `SUPERSEDED`。
- 升级注意：0039 迁移会从现有已发布页面建立 generation 0 并设为 ACTIVE，可见内容不变；首次批次运行后切换到 generation 1。

### 10.4 大表选择性索引（B36）

- 默认不整表向量化。按规模选模式：≤2,000 行且 ≤50 列为 `deep`；≤50,000 行、≤100 列且 ≤20 sheet 为 `standard`；更大或更宽为 `lexical`。
- `standard` 向量化表名/sheet/表头/列说明/统计摘要/样本行，原始行 chunk 的 `index_role=keyword`，只进入 BM25/结构化查询；`deep` 全部行 `both`；`lexical` 全部 `keyword`。
- `table_assets` 按 sheet 聚合表资产（表头/列数/行范围/样本/行数）；原始行由 B39 的 Parquet 副本承载（见 10.5），Postgres 不再受 20 万行 `maxPersistedTableRows` 限制。
- 文档版本记录 `index_mode`、`vector_rows/total_rows`、`vector_sheets/total_sheets`、`vector_tokens/estimated_tokens`；文档页“索引覆盖”卡片显示覆盖并提供标准/深度/仅全文切换。
- API：`GET /documents/:id/index-estimate` 返回深度索引 tokens/预计分钟（需 `EMBEDDING_TPM_BUDGET`）与列式副本覆盖；`POST /documents/:id/index-mode` 切换模式并 reparse；`POST /documents/:id/tables/rebuild` 强制重建列式副本；`GET /knowledge-bases/:id/tables`、`POST /knowledge-bases/:id/tables/query` 提供列过滤/TopN。
- embedding：按 token 预算组批（`EMBEDDING_BATCH_MAX_TOKENS`）、TPM 配速（`EMBEDDING_TPM_BUDGET`）、429 `Retry-After` 退避、独立 `EMBEDDING_STAGE_TIMEOUT_SECONDS`；已 embedded 的 chunk 在重跑时跳过，支持断点续跑。
- 指标：`ingestion_table_query_total/duration`、`ingestion_index_mode_switch_total`；问题类型的命中率对比留待评估集补齐。
- 升级注意：0040/0041 迁移新增表与列；旧文档保持原切块，重新 reparse 后才应用新策略。

### 10.5 表格列式副本与 tablehouse（B39）

- 行数据与向量化解耦：docreader 在 `ParseDocumentBlocks` 中按 sheet 全量扫描，行批次（`DOCREADER_TABLE_ROW_BATCH_ROWS`，默认 5000）经 worker 转发给 `tablehouse`，写入对象存储；行不透传进 blocks 或 normalized.json。
- 布局：`s3://<bucket>/tablehouse/tenant=<tid>/kb=<kbid>/doc=<docid>/ver=<verid>/sheet=<sanitized>/part-*.parquet`，zstd、约 `TABLEHOUSE_ROW_GROUP_ROWS`（默认 10 万）行/行组；同目录 `_manifest.json` 记录列名、逻辑类型（int/float/date/bool/string）、行数、分片、内容 hash 与截断标记。单元格按原文存为字符串，类型只用于比较与元数据。
- `table_assets` 新增 `storage_uri/storage_format/schema_json/materialized_rows/byte_size/materialized_at/materialize_status/materialize_error`；`ready/partial/failed` 如实反映每个 sheet。Postgres 从 B39 起不再写 `table_rows`（表保留用于回滚，不再读取）。
- 查询：`POST /knowledge-bases/:id/tables/query` 只接受服务端构造的过滤计划（等值/包含/数值或字符串比较 + 排序 + limit），由 tablehouse 在其 S3 前缀上执行。`POST /knowledge-bases/:id/tables/sql` 提供只读 SQL（B39-P2）：单条 `SELECT`，只允许访问关系 `t`（每个 sheet 一个视图，列名取 `sqlColumns`，`__row_number` 为源行号），支持位置参数 `params`、`preview` 计数（执行前展示 SQL 与结果行数）与 `limit`（默认 100、上限 500）；tablehouse 关闭外部文件访问、限制 DuckDB 内存/线程/超时并复用查询并发闸门，拒绝写操作、多语句、`PRAGMA` 与越权列。资产没有 `storage_uri`（升级前解析）返回 `table_needs_reparse`，materialize 失败的 sheet 返回 `table_materialize_failed`，SQL 被拒返回 400 `table_sql_rejected`，服务不可达或超时返回 `not_ready`；每次 SQL 查询（含 preview 与被拒）写 `table_query` 审计，资源类型 `table_asset`。
- SQL 列：`GET /knowledge-bases/:id/tables` 的每个资产返回 `sqlColumns` 与 `columnTypes`。`sqlColumns` 是去重后的 SQL 列名（空表头为 `column_<n>`，重复名追加 `_2`…，`__row_number` 保留给行号）；Parquet 单元格按字符串存储，聚合前需按 `columnTypes` 做 `TRY_CAST`（如 `sum(TRY_CAST("金额" AS DOUBLE))`）。
- 覆盖清单：`GET /documents/:id/index-estimate` 与 `GET /knowledge-bases/:id/tables` 返回每个 sheet 的 `materialize_status/materialize_error/materialized_rows/byte_size/materialized_at`；`index-estimate` 另汇总 `materialize_ready/partial/failed/missing_sheets`、`materialize_rows/bytes`。文档页“索引覆盖”展示列式副本就绪/部分/失败/待重建状态、物化行数与体积，失败时列出原因。未写入副本的旧资产计为 `missing`（`materialize_status` 为空），不冒充已覆盖。
- 重建：`POST /documents/:id/tables/rebuild` 在不改变源对象的前提下强制新建解析/物化流水线，用于失败 sheet 重试与 B39 之前旧资产的补建。目标版本沿用内容 hash（同一版本原地重置），worker 先清空 `ver=<id>/` 前缀再写，重复重建不会累积分片；进行中的重复请求合并为同一 run，完成后旧 run 标记 `CANCELLED`。与 `POST /documents/:id/reparse` 不同，已完成的重建不会因幂等复用而变成空操作。
- 配置（api/worker）：`TABLEHOUSE_URL`（空则禁用，表查询返回 not_ready）、`TABLEHOUSE_S3_PREFIX`（默认 `tablehouse`，删除清理按此拼接）、`TABLEHOUSE_QUERY_TIMEOUT_SECONDS`（默认 10）。配置（tablehouse 容器）：`TABLEHOUSE_MEMORY_MB`（DuckDB 上限，默认 1024）、`TABLEHOUSE_MAX_CONCURRENCY`（默认 2）、`TABLEHOUSE_ROW_GROUP_ROWS`、`TABLEHOUSE_MAX_SHEET_ROWS`、`TABLEHOUSE_SQL_MAX_ROWS`（默认 500）、`TABLEHOUSE_SQL_MAX_LENGTH`（默认 8000）、`TABLEHOUSE_SQL_TIMEOUT_SECONDS`（默认同查询超时）；S3 沿用 `S3_*`。tablehouse 只连内网、不连 Postgres，标识符按白名单校验后才拼路径。
- 可观察（SQL）：`ingestion_table_sql_query_total{status,mode}` 与 `ingestion_table_sql_query_duration{mode}`；审计动作 `table_query`、资源 `table_asset`，`reason` 记录 preview/execute、拒绝原因与被截断的 SQL。
- 失败与重试：tablehouse 不可达时解析阶段返回可重试错误，任务重试前先清空该版本前缀；单个 sheet 被拒（如超过 `TABLEHOUSE_MAX_SHEET_ROWS`）只标记该 sheet 失败并跳过后续批次，不阻断整篇文档。重解析会先清空 `ver=<id>/` 前缀再重写。
- 清理：`POST /documents/:id/purge`（以及保留期到期清理）在删除源文件/normalized 后按 `tablehouse/tenant=.../kb=.../doc=<id>/` 前缀删除 Parquet；软删除期间前缀保留以便恢复。
- 可观察：`ingestion_table_materialize_total{status}` 与 `ingestion_table_materialize_duration`（worker）；tablehouse 记录 materialize 行数/字节/耗时与查询失败；`GET /store/stats`（内部）可核对某版本的对象数与字节。
- 升级注意：0043 迁移只加列；旧文档需通过 `POST /documents/:id/tables/rebuild`（首次 Reparse 亦可）获得列式副本，此前查询返回 `table_needs_reparse`。回滚到 B39 之前的镜像后旧文档恢复 `table_rows` 查询路径。

### 10.6 问答工具层（B40）

- 工具是只读的一等能力，统一注册在 `internal/agenttools`，schema 由 `internal/agenttools/builtin` 提供给对话与 MCP；首批工具：`search_knowledge`、`list_documents`、`list_tables`、`table_schema`、`table_query`。工具句柄为 `doc://<id>` 与 `asset://<id>`。
- 默认策略：`CHAT_TOOLS_ENABLED=true`（部署级 kill switch）；知识库 `table_qa_enabled=auto|on|off`（默认 auto）。auto 仅当该知识库当前版本存在未软删的表资产时启用。绑定模型必须声明 `supportsTools`（provider 目录字段）；不支持或关闭时走确定性表格兜底。
- 有界执行：`CHAT_TOOL_MAX_ROUNDS`（默认 3）、`CHAT_TOOL_MAX_CALLS`（默认 8）、`CHAT_TOOL_TIMEOUT_SECONDS`（默认 20）；工具输出默认 16KB 截断。表问题（规则分类为 lookup/aggregate）首轮使用 `tool_choice=required`，避免模型拿检索到的行片段当全量事实。
- 授权与审计：工具继承本次会话的知识库授权；`table_query` 复用 `AskTableSQL` 的白名单/参数/行数/超时与 `table_query` 审计；跨知识库、越权资产与软删文档被拒。
- 事件：SSE 发送 `tool_call`（工具名/callId/参数摘要）与 `tool_result`（isError/truncated/evidence 数/内容长度），事件持久化后可经 `/requests/:id/events` 重放；最终答案的 `citations` 可包含 `tableAssetId/sheet/rowStart/rowEnd` 的表行引用。`complete` 事件携带 `status/code/latencyMs/promptTokens/completionTokens`，重放路径同样补齐 token（读取历史消息的 `token_usage` 列）。
- 评估：`make tool-matrix` 对每个工具模型分别跑工具模式与纯 RAG 基线，输出工具选择、表行引用、groundedness、tokens、延迟与工具调用/失败统计到 `tests/eval/tool_matrix_report.json`；默认两个 `openai_compatible` provider、3 次重复，临时知识库结束后自动删除。`ollama` 原生 tools 映射需在有可用实例时补跑。
- MCP：`list_tables`、`table_schema`、`table_query` 与对话共用 schema，执行仍走 REST（API key 授权）；MCP 侧需显式传 `knowledgeBaseId`。
- 解析前置（T0）：docx `w:tbl` 与 pptx `a:tbl` 转为表资产；图片/图表/脚注批注/备注页计入 `skipped_images/skipped_charts/skipped_notes` 并在文档覆盖卡片与回答 coverage 警告中展示，不作为检索证据。

### 10.7 扫描件与多模态图文解析（B7a / 增强解析）

- 开关与模型（优先级：**组织配置 > 部署兜底 > 关闭**）：
  1. 在管理台「组织管理 -> 模型服务 -> 文档视觉识别模型」（`GET/PUT /api/v1/models/vision`，写入 `tenants.ocr_vision_model`）中选择任意已启用且开启「图片输入」（`supports_vision`）的 chat 模型，或显式切换为「关闭视觉识别」；保存后立即对新上传及重新索引文档生效，无需重启服务。
  2. 当组织设置为「跟随部署默认」（`mode=inherit`，默认）时，回退读取部署环境变量 `.env` 中的 `OCR_VISION_MODEL`。
  3. 当两者均未设置或组织显式关闭，或所选模型被停用/取消「图片输入」时，无文本层页面逐页记为 `vision_unavailable`，不再整篇失败；只有全部页面都不可用才以 `ocr_unavailable` 失败。
- 分流双策略与 Prompt 版本：
  - 纯扫描页与整页图版 PPT 幻灯片（`scanned_pdf`、`image_slide`，`vision_mode="ocr"`）走严格逐行文字转录，沿用 `OCRPromptVersion`（`b7a-ocr-v1`）。
  - 独立上传图片与文档内嵌插图/截图（`image_document`、`embedded_image`，`vision_mode="describe"`）使用 `b7b-vision-desc-v1` 先转录全部可读文字与 Markdown 表格，再补充架构图/流程图/图表/UI 截图的视觉结构说明。
  - 复杂多栏/密排图块或混排退化 PDF 页（`mixed_pdf_layout`，`vision_mode="layout"`）使用 `b7b-vision-layout-v1` 按自然阅读顺序重构标题、正文、Markdown 表格与图示说明；若调用成功则替代该页碎片化原始段落（保留原生表格），失败/未启用时完整保留原文。
  - Go 归一化与分块阶段对 `ocr:*` 来源块采用 `cleanMultilineText` 保留换行与 Markdown 表格行结构。
- 解析广度与格式：
  - PDF：有文本层页面启用 `layout` 模式识别多栏阅读顺序（先左后右）与规范间距/竖线表格（走 `tablehouse` 列式副本与 `TableMeta`），同时从混合页抽取非装饰性内嵌图（`>= 32px` 且 SHA-256 跨页去重，图块碎裂或无法直解时整页渲染兜底）。
  - Office：`parse_docx` 抽取正文段落/表格内的内嵌光栅图（跳过 `< 32px` 微图标与页眉页脚徽标）；`parse_pptx` 除全图无文本 slide 外，亦抽取图文混排 slide 上的内嵌截图/示意图（继承章节标题层级，跨页图像哈希去重）；已进入视觉解析的媒体不再误计入 `skipped_images`。
  - Markdown / HTML / 图片：上传白名单支持 `.png`、`.jpg`/`.jpeg`、`.webp`、`.bmp`，`docreader` 经 Pillow 统一归一化（透明通道转白底、超限缩放压缩至 `OCR_PAGE_MAX_BYTES` 以内）；Markdown/HTML 内联 `data:image/...;base64,...` 切片剔除冗余编码串并送视觉识别，外链/相对路径图片仅计入 `skipped_images`（不发起外部网络抓取，保持沙箱无出网隔离）。
- 渲染与调用预算：统一复用 `OCR_MAX_PAGES`（默认留空/`0` 即不限页数，执行全文件 OCR；填正整数 N 则按每文档最多 N 页/张嵌图封顶并把超出页记为 `ocr_budget_exhausted`）、`OCR_RENDER_DPI`（默认 170，长边 1600px 封顶）、`OCR_PAGE_MAX_BYTES`（默认 1.5MB）、`OCR_PAGE_TIMEOUT_SECONDS`（默认 30s）与 `OCR_DOCUMENT_TIMEOUT_SECONDS`（默认留空/`0` 即不限整篇 OCR 总超时，仍受单页超时与 `DOCREADER_PARSE_TIMEOUT_SECONDS`/`DOCREADER_TASK_TIMEOUT_SECONDS` 保护；填正整数秒则限制整篇 OCR 阶段总时长）。
- 成本与缓存：`ocr_cache` 对整页类识别以 `(tenant_id, doc_content_hash, page, model, prompt_version)` 为键；对内嵌多图（`docx`/`pptx`/`md`/`html`/`pdf:image`）以 `(tenant_id, "img:"+image_sha256, 0, model, prompt_version)` 为键，避免 `page=0` 或同页多图冲突并支持同租户跨文档命中缓存。
- 覆盖展示：`document_versions.page_coverage` 保存有页码页面的逐页清单（`page/source=text|chart|ocr|media_skipped/reason/model`，混排页可并存 `text` 与 `ocr`）；无页码文档（docx/md/html）产出正文块与 `skipped_images` 计数，不写 `#0` 覆盖行。
- 逐页复核与单页重跑工作台（B7a）：
  - `docreader` 新增 `RenderPage` streaming RPC（`target_page` + `render_purpose=preview|ocr`），按单页实时渲染 PDF/图片/图版 PPT 画面；单页重跑不消耗 `OCR_MAX_PAGES` 文档配额，也无需持有 DB 长事务。
  - 后端接口：`GET /api/v1/documents/{id}/ocr-review`（汇总逐页覆盖、`ocr_cache` 原文、已就绪可编辑子块及当前激活视觉模型；即使文档版本处于 `FAILED` 也可探明总页数并打开复核）、`GET /api/v1/documents/{id}/pages/{page}/image`（先结束请求事务再流式渲染返回 JPEG 画面）以及 `POST /api/v1/documents/{id}/pages/{page}/ocr-retry`（仅允许会话主体 + `write` 权限且非入库/非向量迁移中调用；绕过旧缓存调用活跃视觉模型，成功后仅覆写对应 `(tenant_id, content_hash, page, model, prompt_version)` 的 `ocr_cache` 并记 `ocr_page_retried` 审计，再发起不可变 `Reparse` 让未改动的其余页直接命中 `ocr_cache`）。
  - 文档详情页与「索引覆盖」卡片新增「OCR 逐页复核」抽屉工作台与逐页跳转按钮：左侧可按全部/OCR/跳过筛选页面，右侧上/双栏对照原始画面、视觉识别文本与本页切片，并直接联动 B24 单块修订与修订历史。
- 升级注意：`PARSER_VERSION` 默认升级为 `docreader-b7b-v1`（沿用 `0047` `supports_vision`、`page_coverage`、`ocr_cache` 结构，无新增迁移）；旧文档保持原解析结果，需要新版解析可通过重新上传或重建触发。

**B7a-2 Office 媒体**：
- xlsx：`xl/drawings/*.xml` 的 `xdr:pic` 与 drawing 关系引用的 chart 计入 `skipped_images/skipped_charts`；chart 部件解析为文本块后不再计入跳过。
- docx：`w:txbxContent` 文本框抽取为独立块（`source_path=textbox:<n>`，`mc:Choice`/`mc:Fallback` 去重，不再粘进宿主段落）；文本型 drawing 不计为图片；`word/charts/chart*.xml` 解析为 chart 文本块（`source_path=chart:<part>`）。
- pptx：chart XML 按“每系列一行”生成文本块并写 `page_coverage` 的 `source=chart`（页=slide）；SmartArt `diagrams/data*.xml` 的 `a:t` 文本抽取为块（`source_path=smartart:<n>`）；无文本且整页一张图的 slide 直接把图片字节作为 `OcrPage`（`reason=image_slide`，默认开启，受 `OCR_MAX_PAGES`/`OCR_PAGE_MAX_BYTES` 约束）。
- chart/SmartArt 解析上限：`CHART_MAX_SERIES`（默认 4）、`CHART_MAX_POINTS`（默认 12）；媒体 part 不占文本 block 预算。docx/xlsx 无页锚点，只产出块、不写 page 0 覆盖条目。

### 10.8 分块编辑与不可变修订（B24）

- 迁移 `0048_b24_chunk_revisions` 新增 `chunk_revisions` 不可变修订表（并为其启用/强制 RLS 与 `rls_shadow_write` 触发器，租户表目录同步扩至 52 张租户表 + 4 张子表）、为 `chunks` 增加 `current_revision`（默认 1）并为既有子块回填 `r1`、为 `message_citations` 增加 `chunk_revision`（迁移前既有 chunk 引用回填 1）。`PARSER_VERSION` 与环境变量均无新增变化。
- 端点与回滚：
  - `POST /api/v1/chunks/{chunkID}/revisions`（`content`、`reason?`、`expectedRevision?`）：仅允许会话主体 + `write` 权限编辑当前最新且 `EVIDENCE_READY` 版本的子块；拒绝 `api_key`、查看者/跨租户、父块、表行块（`table_asset_id` 非空）、软删/非就绪/处理中/正在执行向量迁移的知识库、空或未变化内容，并发 `expectedRevision` 不一致或行锁竞争返回 `409 conflict`。
  - `GET /api/v1/chunks/{chunkID}?revision=N`（查看历史修订原文，仍限定于当前最新且 `EVIDENCE_READY` 文档）与 `GET /api/v1/chunks/{chunkID}/revisions`（倒序只读修订历史）。
  - `POST /api/v1/chunks/{chunkID}/revisions/{revision}/activate`：仅 API 侧回滚入口（UI 不开放回滚按钮）；不复制历史行，仅切换 `chunks.current_revision` 指针并重嵌该历史文本，下次编辑继续递增 `max(revision)+1`。
- 局部重嵌与投影一致性：非 `keyword` 子块编辑或激活回滚前在事务外只对该分块调用知识库绑定向量模型重嵌，失败则零落库；同一锁定事务内写回 `chunks`/`chunk_embeddings`、同源刷新当前版本 `evidence_packages.package_json` 与 `content_hash`（保留 package id）、追加 `projection_changes(kind=update)` 变更意图，并记录 `chunk_edited`（`resource_type=chunk`）审计。提交后调用 `MarkDocumentStale` 将引用该文档的 Wiki 页面、知识索引与图谱快照标脏而不取消现有运行，随后由既有 Wiki/图重建按更新后的摘要重算。

## 11. 数据库连接池

- API、worker、embedctl 共用同一组连接池参数：`DATABASE_MAX_OPEN_CONNS`（默认 20）、`DATABASE_MAX_IDLE_CONNS`（默认 10）、`DATABASE_CONN_MAX_LIFETIME_SECONDS`（默认 1800）。`0` 空闲连接合法，其余非法值会让配置校验失败。
- 规划容量时按 `副本数 × DATABASE_MAX_OPEN_CONNS < PostgreSQL max_connections` 预留余量；迁移、备份和人工 psql 会话也要计入。
- API 每 15 秒采样 `db_pool_in_use` / `db_pool_max_open` / `db_pool_wait_count` / `db_pool_wait_seconds`；占用率与等待的告警见 §7。
- 连接寿命用于在 PostgreSQL 重启或主从切换后回收失效连接；不要设为 0（0 表示永不回收）。

## 12. Tracing（OTel）

- `OTEL_EXPORTER_OTLP_ENDPOINT` 为空时，api/worker 仍生成 trace 并在响应头 `X-Trace-ID` 与 `http_request` 日志的 `trace_id` 中输出，但不导出；设置 OTLP/HTTP 端点（例如 `http://otel-collector:4318`）后按批导出到 collector，重启进程生效。
- `OTEL_SERVICE_NAME` 默认 `rag-platform`，api 与 worker 共用；需要区分进程时可分别设置。
- HTTP 请求会继续上游 W3C `traceparent`；检索、远程模型调用是同一 trace 的子 span，模型 span 记录 `gen_ai.request.model` 与 token 用量。
- 跨队列 trace 已串联：创建入库/同步/投影/答案任务时，服务把当前 span 的 W3C `traceparent` 写入任务的 `trace_parent` 字段；worker 在启动阶段 span 前用 `ExtractTraceParent` 恢复上下文，因此 worker span 是 HTTP span 的子 span，`X-Trace-ID`、`http_request` 日志与 worker span 共享同一个 trace。任务被重试、reopen 或从 outbox 重放时沿用原 payload 的 `trace_parent`，不会开启新 trace。
- 异步 worker 的 span 同时保留任务 envelope 的 `trace.id`、`pipeline_run.id`、`stage` 属性，便于按业务 ID 检索。
- 导出器故障只影响 tracing，不阻塞请求；collector 不可用时检查进程日志中的 `tracing_bootstrap_failed`（启动期）与 OTLP 导出错误。

## 13. 投影生成缓存

- Pipeline B 的 Wiki 文档页、概览块和关系抽取结果按 EvidencePackage 缓存在 `projection_generation_cache`。主键为 `(tenant_id, knowledge_base_id, projection_type, artifact, package_id)`；`artifact` 区分 `document`、`overview-block` 与按批次拆分的 `extraction:<hash>`，同一 package 的多个产物不会互相覆盖。
- 缓存键包含 package 内容摘要（chunk 级）、ACL、模型和 Prompt 版本；任一项变化都会 miss 并重算。package 内容未变时，运行日志出现 `projection_generation` 且 `reused` 增加、模型调用数下降。
- 手动 `POST /knowledge-bases/:id/wiki/rebuild` 与 `POST /knowledge-bases/:id/graph/rebuild` 会先清空该知识库对应类型的缓存，保证“重建”是全量重算，不复用旧结果。
- Worker 维护周期调用 `PurgeGenerationCache`，删除 `evidence_packages` 已不存在的缓存行；当前 package 的缓存长期保留，因此很久未改的文档不会因为缓存过期而在下一次变更时被迫全量重算。
- 回滚开关：`PROJECTION_INCREMENTAL_ENABLED=false` 并重启 api/worker，投影恢复为每次全量生成；缓存表可保留或直接 `TRUNCATE`，二者都不影响业务事实。
- 观测：`projection_cache_hits_total{type="wiki|relation"}` 与 `projection_cache_misses_total{type="wiki|relation"}` 记录每次运行的 package 数；`projection_generation` 日志给出同一组计数。

### 13.1 关系投影工作单元

- COLLECT 把当前证据包按 `PROJECTION_UNIT_MAX_CHUNKS`（默认 32，8–64）切成批次，写入 `projection_units`，每批一个 outbox 事件；EXTRACT 阶段行只作聚合状态，不再有整库抽取任务。
- 单元任务走 projection 队列，复用 worker 并发与租约；单个单元超时 `PROJECTION_UNIT_TIMEOUT_SECONDS`（默认 600s）。单元失败只标记自身 `FAILED`，其余单元继续，运行进入 `RETRY_RELATION`；队列重试预算耗尽后由 worker 终态钩子把运行转为 `FAILED_RELATION` 并释放该单元 inbox，之后运维重试只重跑未成功的单元，成功单元的 payload 与缓存保留。
- 组批与去重：同一证据包内 `content_hash` 相同的 chunk 在生成单元前折叠（重复页 PDF 不会按 43 倍重复抽取）；单次模型调用最多 8 个 chunk 且不超过 `PROJECTION_RELATION_CHARS_PER_CALL` 个字符（默认 1500，500–6000），单个超长 chunk 仍单独成批。两者共同避免大页面把单次请求拖过 60s 网关超时。
- FINALIZE 只读取 `payload` 合并并落快照，不再调用模型；全部单元成功时由最后一个单元在同一事务内触发，且只产生一条 FINALIZE 事件。
- 进度：`projection_runs.unit_total/unit_succeeded/unit_failed` 由单元完成时按运行行锁重算，图谱面板显示 `已完成/总数`。`RELATION_EXTRACTING` 长期不前进且单元全为 `PENDING`，说明队列事件丢失：取消该 run 后重新构建。
- 取消：`POST /api/v1/graph/runs/:runId/cancel`（知识页为 `/api/v1/wiki/runs/:runId/cancel`）把活跃 run 置为 `CANCELLED`，未完成单元/阶段一并取消，已完成的单元与页面保留；之后可对同一知识库重新构建。运行表的操作栏对活跃 run 显示“取消运行”，对 `FAILED_*` 显示“重试”。
- 缓存：单元结果按 `artifact=extraction:<hash>` 落盘，重试与下一次自动触发可直接复用；手动重建仍先清空该知识库的 relation 缓存。

## 14. 向量召回调参与探针

- `vector_ef_search`（默认 40）、`vector_oversample`（默认 1）、`vector_iterative_scan`（默认 true → pgvector `relaxed_order`）是三级可覆盖的检索参数；`0` 的 ef_search 表示使用 pgvector 服务端默认。
- 本地验证：`make vector-recall-probe` 在临时 schema 中构造 100:1 租户语料，输出 `tests/eval/vector_recall_report.json`，不触碰业务表。报告同时记录自然计划与强制 HNSW 计划的返回数、relevant recall、P95 和执行计划节点。
- Enforce 演练：`python3 scripts/vector_recall_probe.py --rls --report tests/eval/vector_recall_report_rls.json` 在临时 `chunks` 表上安装与 0024 相同的严格策略，并以 `rag_app`（`SET LOCAL ROLE`）执行测量；与不带 `--rls` 的基线报告比较计划节点和 P95，要求仍为 HNSW 且 P95 不超过基线 1.5×。
- 2026-11-05 结论（pgvector 0.8.7）：自然计划选择精确过滤扫描时返回 20/20；强制 HNSW 且 iterative scan=off 时只返回 4–6/20，提高 ef_search 或过采样都无法补齐；`relaxed_order` 补到 20/20、recall 1.0、P95 10–32ms。若生产 pgvector 版本低于 0.8，把 `vector_iterative_scan` 设为 false，否则 `SET LOCAL` 会失败并在检索阶段暴露清晰错误。
- 2026-11-05 真实语料只读复核（1463 条 1024 维；小 KB 选择性约 2.6%–6.1%，以 chunk 自身 embedding 查询、精确扫描 Top-20 为基准并排除自身）：自然计划走 HNSW；`ef_search=40`、过采样 1 且关闭迭代扫描仅返回 7.0–8.7/20，过采样 1/4/10 无改善；`relaxed_order` 在 ef_search=40 恢复 20/20，recall 0.982–1.000，P95 1.3–2.2ms。与合成探针结论一致。
- 监控：`vector_recall_underfill_total{ef_search,oversample}` 非零表示过滤后的 ANN 扫描未填满 TopK；同时检查 `vector_recall_underfill` 日志中的 tenant、KB 数和 requested/returned。该指标出现时，优先确认 `vector_iterative_scan=true`，再评估分区或外部向量库。

## 15. 租户 RLS

- `TENANT_RLS_MODE=off|shadow|enforce`，默认 `shadow`。`off` 不设置 `app.tenant_id`，可用 `./scripts/m13_rls_mode.sh off` 关闭 RLS；`shadow` 使用允许策略并在租户作用域查询中设置该 GUC，写路径触发器据此审计；`enforce` 使用迁移 0024 的严格策略。代码只提供开关与验收，是否切换是部署决策。
- API 在 enforce 下通过 `tenantdb.InstallOperationTxCallbacks`（与 `InstallRequestTxCallbacks` 共享实现）以**操作级短事务**与显式 `tenantdb.InTx` 执行 `SELECT set_config('app.tenant_id', <tenant>, true)`：单次 GORM 读写自动在独立短事务内设置并释放 GUC；多行游标读（`.Rows()`/`.Scan()`）与跨语句写操作显式包在 `tenantdb.InTx` 中（`WithTxTenant` 避免嵌套重复 `set_config`），从而允许三平面并发召回而不长期钉住连接池。向后兼容的 `BeginRequestTx`/`CommitRequestTx` 仍保留，未开启请求级事务时为 no-op。worker 在 enforce 下整体使用 `MAINTENANCE_DATABASE_URL`，跨租户任务不依赖 GUC；API 只对认证前的身份查询使用维护连接。
- 迁移 0023 起持续扩容，当前（`tenantdb/tables.go`、`scripts/rls_tables.py` 与 `archtest.TestRLSMigrationsMatchTenantCatalog` 共同校验）共保护 **58 张表（54 张租户表 + 4 张子表）**，启用 `ENABLE/FORCE ROW LEVEL SECURITY`、允许策略 `tenant_shadow_allow` 与写审计触发器 `rls_shadow_write`。无法按 `<runID>:<stage>` 归属的 inbox 行会写入 `rls_shadow_violations`，enforce 前必须清零（`m13-rls-acceptance` 会检查）。
- 角色：`rag_app`（`NOSUPERUSER NOBYPASSRLS`，API 租户流量）与 `rag_maintenance`（`BYPASSRLS`，worker 与跨租户维护）。enforce 下 API/worker 的 `DATABASE_URL` 必须是 `rag_app`，且 `MAINTENANCE_DATABASE_URL` 必填并必须使用不同角色；migrate/seed/embedctl 使用 `ADMIN_DATABASE_URL`（所有者角色，缺省回退 `DATABASE_URL`）。启动时查询 `pg_roles` 校验：API 运行时角色不得是超级用户或 `BYPASSRLS`，worker 维护角色必须具备 `BYPASSRLS`，否则拒绝启动。密码与授权由 `make m13-rls-setup` 设置，需先导出 `RAG_APP_DB_PASSWORD`、`RAG_MAINTENANCE_DB_PASSWORD`；脚本幂等，可对已有库重复执行。全新数据卷由 `deploy/docker-compose/initdb/01-roles.sh` 自动创建角色。
- `APP_ENV=production` 时 `TENANT_RLS_MODE` 必须是 `enforce`；`shadow`/`off` 或未设置都会让启动校验失败。CI 使用 `APP_ENV=development` + dev auth，但以 `rag_app`/`rag_maintenance` 整栈运行 enforce；`ENFORCE_LAYOUT=1 make m13-rls-acceptance` 会额外断言容器内 `TENANT_RLS_MODE=enforce`、`DATABASE_URL` 角色为 `rag_app`、维护角色不同，以及 `pg_stat_activity` 中同时存在两种连接。production 的 OIDC 登录不在 CI 中模拟，由配置单测覆盖启动拒绝。
- 影子审计范围：触发器只记录写操作。仅当 `current_user = 'rag_app'` 或 GUC 已设置时写入 `rls_shadow_violations`；迁移、种子和工具以所有者身份运行，不会被记录。读路径的租户验证由 `tenantdb` 的应用 guard、GORM 注入回调、静态门禁 `cmd/checktenancy`（raw SQL + 直接 GORM 链）与 `tests/postgres/tenantrls_test.go` 承担，**不承诺对生产读流量做数据库级拦截采样**。GORM 回调在存在租户上下文时自动为租户表补 `tenant_id`；`tenantdb.Unscoped` 是唯一显式绕过，自动注入会以 `tenant_scope_injected` 告警记录。
- 审计 SQL：

  ```sql
  SELECT table_name, operation, db_user, count(*)
  FROM rls_shadow_violations
  WHERE observed_at > NOW() - INTERVAL '1 hour'
  GROUP BY 1, 2, 3 ORDER BY 4 DESC;

  SELECT * FROM rls_shadow_violations
  WHERE row_tenant_id IS DISTINCT FROM session_tenant_id
  ORDER BY observed_at DESC LIMIT 50;
  ```

- 切换到 enforce（按顺序）：
  1. `make m13-rls-setup` 创建或更新角色与授权。
  2. 以所有者身份应用 0024：`make migrate`。0024 只替换策略、不改表结构，可重复执行。
  3. 设置 `TENANT_RLS_MODE=enforce`、`DATABASE_URL`（`rag_app`）、`MAINTENANCE_DATABASE_URL`（`rag_maintenance`）与 `ADMIN_DATABASE_URL`（所有者）。容器只在创建时读取环境变量，需要重建 api/worker。
  4. 启动后确认没有角色校验错误，运行 `make m13-rls-acceptance` 与 m1–m4；跨租户负向、直连 SQL 绕过探测、向量/BM25 执行计划与 P95 都通过后才保留 enforce。
  5. 回滚：`./scripts/m13_rls_mode.sh shadow` 恢复允许策略，把 `TENANT_RLS_MODE` 改回 `shadow` 并重建 api/worker；`./scripts/m13_rls_mode.sh off` 会同时关闭 RLS。迁移历史仍记录 0024 已应用，如需再次 enforce，手动重放 `migrations/postgres/0024_tenant_rls_strict.sql`（幂等）。
- Enforce 前置检查（缺一不可）：`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user` 中 `current_user = rag_app` 且两项均为 false；`task_inbox` 无 `tenant_id IS NULL` 行；`rls_shadow_violations` 无跨租户（`row_tenant_id` 与 `session_tenant_id` 不一致）记录；m1–m4 以 `rag_app` 通过。任何一项不满足都保持 shadow。
- 验收：`make m13-rls-acceptance` 校验当前全部受保护表（58 张表）的 RLS 状态、触发器、角色属性、inbox 归属与影子审计表，接受 `tenant_shadow_allow`（shadow）或 `tenant_isolation`（enforce）两种策略布局，并在临时表上演练严格策略（跨租户插入被拒、GUC 未设置时 fail-closed）。`ENFORCE_LAYOUT=1` 时只接受严格布局，并增加迁移 0024、容器环境、运行角色与 `pg_stat_activity` 断言。`tests/postgres/rls_runtime_test.go`（需 `TEST_POSTGRES_URL` 与 `make m13-rls-setup`）以 `SET LOCAL ROLE rag_app` 在真实 `audit_logs` 表上验证跨租户读写被拒与无 GUC 时 fail-closed。

## 16. 在线 HNSW 索引变更

- 索引契约：一个索引名只服务一个 `halfvec(N)` 维度。当前实现使用版本化名 `chunks_vector_idx_<dim>_v<N>`，旧的无版本名 `chunks_vector_idx` 仍被识别并可作为服务索引复用。
- `embedctl create-index` 的执行顺序：读取 `pgvector` 版本（要求 ≥ 0.7.0）、应用会话超时、读取仍有可检索 chunk 的维度、清理 `indisvalid=false` 的残留候选、在独立连接上执行 `CREATE INDEX CONCURRENTLY`、校验 `indisvalid` 与 `halfvec(dim)`/`embedding_dimension = dim`、最后 `DROP INDEX CONCURRENTLY` 删除被替换的旧索引。若其他维度仍有可检索 chunk，其索引会保留，错误的 `EMBEDDING_DIMENSION` 不会删除线上索引；`reembed` 完成后重跑 `create-index` 即可清理旧维度索引。会话超时必须在第一次目录读取之前设置，因为 `pg_get_indexdef` 会持有 `chunks` 的表锁；否则一个已运行的 `ACCESS EXCLUSIVE` 事务会在超时生效前把构建挂住。CONCURRENTLY 不能在事务块内运行，因此不要把它塞进迁移；迁移只负责表结构与策略。
- 失败语义：构建失败会删除本次产生的 INVALID 索引并保留原服务索引；重跑是安全的。若旧索引因锁超时未被删除，新索引已经有效，重跑会继续清理多余索引。
- 观测：`make embed-check`（只读）输出 pgvector 版本、每个 chunks 向量索引的名称/维度/是否有效/大小/定义、每个 `embedding_dimension` 的 chunk 数量、数据库与 `chunks` 堆大小，以及 embedctl 容器根文件系统的剩余空间（不是 PostgreSQL 数据卷的剩余空间，容器内无法直接读取后者）。
- 超时：`EMBED_INDEX_LOCK_TIMEOUT_SECONDS`（默认 10）限制等待表锁的时间，覆盖目录读取与 `CREATE INDEX CONCURRENTLY` 的加锁阶段；被阻塞时命令在超时后失败退出，旧索引保持不变。`EMBED_INDEX_STATEMENT_TIMEOUT_SECONDS`（默认 0，不限制）限制整条 `CREATE INDEX`（含并发扫描）的执行时间；取消后会留下 INVALID 索引，由本次失败清理或下次运行清理。`--dry-run` 同样受锁超时保护。大表构建前先用 `df` 确认数据库卷有约 2× 新索引大小的空闲空间，因为新旧索引会短暂并存。
- 确认：`create-index` 是非日常的受管操作。运行时会提示输入 `y`；非交互调用（stdin 立即 EOF，包括 `docker run` 未加 `-i`）会直接失败，必须传 `--confirm` 或设置 `EMBED_INDEX_CONFIRM=1`；`--dry-run` 只输出“将创建/将删除”的计划，不修改目录。
- 验收：`make embed-acceptance` 在 3↔4 维之间切换，断言新索引生效、旧维度索引已删除、reembed/verify 无残留；`tests/postgres/vectorindex_test.go`（需 `TEST_POSTGRES_URL`）在 20 万行合成表上于构建期间持续写入，要求写 P99 ≤ 2× 基线（低于 5ms 的基线按 5ms 计，避免调度噪声误报），并验证查询计划命中新索引。

## 17. 异步答案生成

- 默认 `ANSWER_ASYNC_ENABLED=true`：`POST /sessions/:id/messages` 只做预检（会话、scope、配额、模型、历史），在同一事务内写入 user message、`RECEIVED/AUTHORIZED/PLANNED` 三条事件和 `answer_jobs` 行（`QUEUED`），然后把 `answer.generate.v1` 投递到 Asynq 交互队列。检索、生成、引用校验与终态事件都在 worker 执行。API 进程不再承载长耗时的生成。
- 事件序列：`answer_jobs.next_sequence` 由 `UPDATE ... RETURNING` 原子分配，API 预检与 worker 共用同一计数器，因此跨进程仍保持 `1..N` 连续，`ReplayEvents` 与 `Last-Event-ID` 续流不会因序列冲突丢事件。
- 幂等：`(tenant_id, user_id, conversation_id, request_id)` 唯一。重复请求命中已有 job 时不会再次入队，也不会重复写 user message 与事件；已存在答案时直接重放终态。Asynq 重复投递由条件 `UPDATE` claim 拦截，只有 lease 持有者执行。
- 重试退避：非终态失败会把 inbox 标为 FAILED 但保留租约到 TTL，队列的下一次投递在租约到期前只能得到 `inbox lease retained until retry backoff` 并继续退避；终态失败才立即释放租约，交给运维重跑。
- 已知限制：`ANSWER_ASYNC_ENABLED=false` 的同步路径仍会在请求 goroutine 内完成检索与生成；操作级短事务边界（`D9`）加上预览/下载提交，避免对象流式读取与长流期间长期占用数据库连接池。
- 租约：worker claim 时写入 `lease_owner/lease_until`（默认 300 秒，`ANSWER_ASYNC_LEASE_SECONDS`）。worker 维护循环把租约过期仍为 `RUNNING` 的 job 置 `FAILED`（`worker_lost`）并追加终态 `error` + `complete` 事件，SSE 客户端因此不会无限等待。生成超时受请求超时约束（≤ 60 秒），正常结束远早于 lease 过期。
- SSE：`GET /api/v1/requests/:request_id/events` 默认仍是一次性 JSON 回放；加 `?stream=1` 后每 `ANSWER_ASYNC_POLL_INTERVAL_MS`（默认 250ms）轮询 `ReplayEvents`，直到 `complete`/`error` 或 `ANSWER_TAIL_TIMEOUT_SECONDS`（默认 180）。超时返回 `tail_timeout` 错误事件，客户端可以带 `after`/`Last-Event-ID` 再次续流。同一请求可以有多个并发 tail。
- 回滚：设置 `ANSWER_ASYNC_ENABLED=false` 并重建 api（worker 保留新版本也可）。API 回到同步路径，`answer_jobs` 表保留但不再新增行；已在队列中的异步任务仍会被新 worker 正常执行。
- 升级顺序：**先 worker 后 API**。旧 worker 不认识 `answer.generate.v1`，会在 API 开始入队后把任务记为失败。回滚顺序相反：先 API 回同步，再降级 worker。
- 观测：`answer_job_total{result}` 与 `answer_job_duration_ms` 在 worker 记录；`answer_jobs_expired` 日志给出本轮回收数量；`answer_preflight` 日志记录入队结果。排障 SQL：

  ```sql
  SELECT status, count(*) FROM answer_jobs GROUP BY 1;
  SELECT id, tenant_id, status, attempts, lease_until, error_code
  FROM answer_jobs WHERE status = 'RUNNING' AND lease_until < NOW();
  SELECT id, status, attempts, lease_until, error_code
  FROM answer_jobs WHERE request_id = '<id>';
  ```

  再对照该请求在 `stream_events` 中的 `sequence` 是否连续。
- 验收：`make m13-async-acceptance` 在真实栈上验证正常异步答案（终态 `complete`、job `COMPLETED`、事件连续）与 worker 停机演练（任务保留、worker 恢复后仍得到终态或明确错误）。

## 18. CI 门禁与供应链

- CI 分三个 job：`verify`（gofmt、checkdeps、checktenancy、`go test`、`-race`、vet、`go mod verify`、前端 `npm ci`/test/build、compose config）、`integration`（整栈 enforce + 迁移 + RLS 负向 + m0/m1/m13 验收）、`security`（govulncheck、npm audit、trivy fs/image、SBOM、镜像 pin 校验）。
- `integration` 使用受版本控制的 `deploy/ci/enforce.env`（全部为一次性 runner 的 dummy 凭据），复制为工作区 `.env`，并以 `COMPOSE_PROJECT_NAME=rag-ci` 隔离。启动顺序固定为：依赖服务 → `make migrate` → `make m13-rls-setup` → `make seed` → `make embed-index` → api/worker。API/worker 在 `APP_ENV=development` 下运行 enforce，因为 production 还要求 OIDC；production 的启动拒绝由配置单测覆盖。`m0/m1` 通过 `ACCEPTANCE_ENV_FILE=.env` 选择 enforce 配置，m0 的空库 migrate/seed 还会覆盖 `ADMIN_DATABASE_URL`。
- `ENFORCE_LAYOUT=1 make m13-rls-acceptance` 是 CI 的防伪断言：除严格策略外，还要求 api/worker 容器内 `TENANT_RLS_MODE=enforce`、`DATABASE_URL` 角色为 `rag_app`、维护角色不同，并且 `pg_stat_activity` 中同时存在 `rag_app` 与 `rag_maintenance` 连接。
- 镜像一律使用 `tag@sha256:<多架构 index digest>`：compose 的 ParadeDB/Redis/MinIO/Keycloak、Dockerfile 的 Go/Alpine/Node/Python 基础镜像以及 Makefile 的 `GO_IMAGE`。`scripts/check_image_pins.sh` 在 CI 中拒绝任何未带 digest 的 `image:`/`FROM`/`GO_IMAGE`。升级镜像时先 `docker buildx imagetools inspect <tag>` 取得新 digest，再替换并提交。
- 前端依赖不再使用 `"latest"`，固定为 lockfile 已解析的精确版本；`make web-install` 使用 `npm ci`，CI 与 Dockerfile 同用 `npm ci`。
- 可复现构建：Go 构建统一带 `-trimpath -buildvcs=false -ldflags=-buildid=`；验收方式是同一输入连续两次 `go build ./cmd/api` 的 SHA-256 相同。镜像层一致性由固定 digest、`go.sum` 与 `package-lock.json` 保证，不承诺跨构建机的镜像字节一致。
- SBOM：CI 用 trivy 对 api 镜像生成 CycloneDX artifact。本地可运行 `trivy image --format cyclonedx --output sbom-api.cdx.json <image>`。
- 发布：推送 `v*` tag 触发 `.github/workflows/release.yml`，在 `verify` 通过后构建 api/docreader 镜像，先做 Trivy HIGH/CRITICAL 门禁再推送 GHCR，生成两个 CycloneDX SBOM，用 cosign 无密钥签名镜像 digest 和 `SHA256SUMS`，并创建 GitHub Release。升级、签名校验与回滚步骤见 [releases.md](releases.md)。
- 漏洞门禁：govulncheck、trivy（HIGH/CRITICAL，忽略未修复）与 `npm audit --audit-level=high` 失败即阻断。确实无法立即修复的条目必须写入 `.trivyignore` 或审计说明，包含 CVE、影响、原因与到期日，并在此节登记。
- `.github/workflows/ci.yml` 的推送可能需要 workflow-scope PAT；不要通过修改 git 凭证绕过。
- `main` 分支保护（2026-11-06 启用）：必须通过 PR 合并，0 审批即可在检查通过后自行合并；必需检查为 `verify`、`integration`、`security` 且要求分支保持最新；对话必须解决，禁止强制推送和删除分支；`enforce_admins=true`，仓库 owner 也不能绕过。CI 工作流本身损坏时需临时关闭保护、修复后恢复。

## 19. 高可用拓扑与故障切换（B1）

- 标准 HA 编排位于 `deploy/docker-compose/ha.compose.yml`（全镜像带 `@sha256` digest pin，可通过 `COMPOSE_PROJECT_NAME=rag-b1-ha docker compose --env-file .env.example -f deploy/docker-compose/ha.compose.yml up -d --build` 独立拉起，仅对外暴露 `127.0.0.1:${HA_API_PORT:-18082}`，不与主开发环境冲突）：
  - **API / Worker 无状态多活**：`api-1` + `api-2` 与 `worker-1` + `worker-2` 无本地状态；`api-lb` 与 `s3-lb` 运行轻量标准库反向代理 `cmd/edgeproxy`（`FlushInterval: -1` 透传 SSE、`EDGEPROXY_PRESERVE_HOST=true` 保留 S3 SigV4 `Host` 头，每 `1s` 主动探测 `/readyz` 或 `/minio/health/live`，并在 TCP dial 拒绝时于单次请求内自动摘除故障节点并重试下一个健康上游）。
  - **分布式限流与 Fail-Closed/Fallback 隔离**：启用 `RATE_LIMIT_BACKEND=redis` 时，限流即使在全局 `RATE_LIMIT_PER_MINUTE=0` 下也会连接 Redis/Sentinel 以跨副本共享 API Key 级别预算；`ratelimit` 与 `authz` 的 Redis/FailoverClient 均开启 `ContextTimeoutEnabled: true` 与 `500ms` dial/read/write/pool 上限（command 级 `200ms` 超时），当 Valkey/Sentinel 发生丢包黑洞时，`/readyz` 快速返回 `503`（`"redis":"unreachable"`）让上游负载均衡摘除故障副本，而直连到某单副本的在途请求仍会在 ~200ms 内退化到进程内 `MemoryLimiter` 而不返回 `5xx`。
  - **Valkey 主从 + 3 Sentinel 自动选主**：`REDIS_SENTINEL_ADDRS` 与 `REDIS_SENTINEL_MASTER`（可选 `REDIS_SENTINEL_PASSWORD`）统一驱动限流、`authz` 缓存与发布订阅失效、Asynq 任务发布者与 worker 消费端以及 `/readyz` 探针。Docker Compose 中使用 `deploy/valkey/sentinel-entrypoint.sh` 配置 `sentinel resolve-hostnames yes` 与 `sentinel announce-hostnames yes`，写入可写 `/tmp/sentinel.conf`。
  - **PostgreSQL 物理流复制与 WAL 归档**：`pg-primary` 以 `wal_level=replica`、`archive_mode=on` 及物理复制槽 `standby_1` 启动，初始化执行 `deploy/postgres/ha/00-replication.sh` 与 `01-roles.sh`；`pg-standby` 通过 `pg_basebackup -Xs -R -S standby_1` 实时流同步。API 与 worker 通过多主机 DSN（`pg-primary:5432,pg-standby:5432?...&target_session_attrs=read-write&connect_timeout=3`）连接；`/readyz` 对 `postgres` 执行 `SELECT pg_is_in_recovery()`，只读从库或未升主节点返回 `"read_only"`（`503`），避免流量落入只读库。从库执行 `promote-standby.sh` 升主后，被停机的原主库不得直接拉起双写，须先经 `pg_rewind` 或重新 `pg_basebackup` 与新主库对齐时间线后再作为新从库重新加入拓扑。
  - **ParadeDB BM25 升主重建注意事项**：镜像内置的 `pg_search` `USING bm25` 索引（`amname = 'bm25'`：`chunks_bm25_idx`、`knowledge_index_records_bm25_idx`、`platform_index_probe_bm25_idx`）依赖本地索引段而非标准 PostgreSQL 堆 WAL 复制；在物理从库执行 `pg_ctl promote` 或 PITR 恢复后、接管写入流量前，必须对所有 `bm25` 索引执行 `REINDEX INDEX`（见 `deploy/postgres/ha/promote-standby.sh`，通过 `psql \gexec` 在独立顶层语句中自动重建全部 `bm25` 索引），否则新写入 `chunks` 会触发 `SQLSTATE XX001 (could not read blocks 0..0 ...)`。
  - **MinIO 4 节点 EC:2**：`minio-1..4` 组成分布式纠删码集群（容忍单节点宕机，读写法定人数持续可用且 `RPO = 0`），经 `s3-lb` 为 API、Worker 与 Tablehouse 提供统一 S3 入口。
- 自动化演练入口：`make b1-acceptance`（执行 `scripts/b1_ha_acceptance.sh`）在隔离项目 `rag-b1-ha` 上运行基线入库/问答、跨 API 共享限流 `429 + Retry-After`、Valkey 全暂停黑洞 `MemoryLimiter` 降级、Valkey Sentinel 自动切换、MinIO 单节点宕机读写（`RPO = 0`）、单 API 下线连续性以及 `pg_switch_wal` + `pg-primary` 停机 + `promote-standby.sh` 升主重建 + `enforce` RLS 写入恢复演练，在临时目录输出 RTO/RPO JSON 报告（默认不污染仓库），结束后自动 `down -v` 清理卷。

## 20. 模型成本预算治理与 Chat/OCR 模型 Fallback 链（B41）

- **定位与非计费护栏**：`model_budget_policies` 与 `model_usage_events`（迁移 `0053_b41_model_budgets_and_fallbacks`，均启用 `ENABLE + FORCE ROW LEVEL SECURITY` 与 `rls_shadow_write` 触发器）仅用于组织/知识库级内部成本治理、预算预警与可选硬上限控制，不提供商业计费、套餐或账单。
- **预算配置与用量查询**：
  - 在「组织管理 → 模型服务」可为每个供应商模型配置可选的估算输入/输出单价（`$/1M tokens`，默认 `0` 表示仅统计 Token）。
  - 在「运维监控 → 成本与预算」（`GET /api/v1/ops/model-usage`、`GET/PUT/DELETE /api/v1/ops/model-budgets`，仅 `tenant:admin`）可按组织或单个知识库设置日/月 Token 与估算 USD 费用的预警阈值和可选硬上限（`0` 表示关闭；硬上限命中返回 HTTP `429 quota_exceeded` 并写 `model_budget_blocked` 审计）。
  - `worker` 保留清理任务会对 `model_usage_events` 执行分批清理（保留窗口取 `max(AUDIT_RETENTION_DAYS, 90)` 天，避免截断月度统计）。
- **Chat / OCR 有序备用模型链与流式护栏**：
  - 在「知识库设置 → 模型路由」（`PATCH /api/v1/knowledge-bases/:id` 的 `chat_fallback_models` / `ocr_fallback_models`，最多各 5 个）配置有序备选模型链；OCR 备选仅允许开启 `supports_vision` 的启用态对话模型。
  - 仅在**首包前**发生主模型预检失败、HTTP `429`、上游 `5xx`、熔断打开或传输错误时按顺序切换，并写入 `audit_logs`（`action=model_fallback`）及 `model_fallback_total`；400/鉴权类 4xx 与客户端取消不触发降级。
  - **严格流式/工具护栏**：一旦某轮问答已向 SSE 流输出任何正文字节或 `tool_call`/`tool_result` 事件，禁止切换至备选模型或重放（计数记入 `model_fallback_suppressed_total`），杜绝拼半截答案。
- **监控告警与实栈验收**：
  - `deploy/observability/alerts.yml` 新增 `RagModelBudgetWarning`、`RagModelBudgetExceeded` 与 `RagModelFallbackActive`（经 `make observability-check` 验证）。
  - 实栈验收命令：`make b41-acceptance`（`scripts/b41_acceptance.sh`）与 `make m13-rls-acceptance`。

## 21. 国产 WPS 格式解析与纯内网离线轻量 OCR（B42）

- **WPS 三格式支持（`.wps` / `.et` / `.dps`）**：
  - `internal/contracts/formats/formats.go` 注册 `wps`（`application/kswps`）、`et`（`application/kset`）与 `dps`（`application/ksdps`），`/readyz` 与前端上传选择器自动放行（共 15 种支持格式，`PARSER_VERSION=docreader-b42-v1`）。
  - 沙箱 `docreader`（`services/docreader/docreader_pkg/wps_parsers.py`）对现代 ZIP/OOXML 封装的 WPS 文件复用 `_OoxmlArchive` 压缩炸弹防线及现有 Word/Excel/PPT 解析与表格流式物化链路；对历史 OLE2 二进制 `.wps`（MS-DOC FIB/Clx 文本+表格+嵌图）、`.et`（BIFF8 经 BSD `xlrd` 接入统一 `SheetRowSink`/`tablehouse` 管线）、`.dps`（二进制幻灯片文本+嵌图）及 RTF/HTML 伪装 `.wps` 在只读沙箱内纯 Python 解析；对密码加密文件返回终态错误 `encrypted_document`。
- **纯内网离线轻量 CPU OCR 备选**：
  - `docreader` 镜像默认内置 Apache-2.0 的 Tesseract 5 + `chi_sim`/`eng` 离线模型（不联网、零 GPU、无运行时下载），并预留可选构建参数 `INSTALL_RAPIDOCR=1` 支持 RapidOCR ONNX 插件；通过新增 gRPC `RecognizePage` 在只读沙箱内执行（单进程 `OMP_THREAD_LIMIT=1` + 并发闸门 + 语言白名单正则校验），`/healthz` 暴露 `offline_ocr` 与 `offline_ocr_engines`。
  - 环境变量：`OCR_OFFLINE_MODE=off|fallback|only`（默认 `off`，保持历史 VLM-only 兼容；`fallback` 在未配置 VLM、VLM 故障或命中 B41 预算硬上限时自动降级到本地 CPU OCR；`only` 强制全量走离线 CPU OCR）、`OCR_OFFLINE_ENGINE=auto|tesseract|rapidocr`、`OCR_OFFLINE_LANGUAGES=chi_sim+eng`。
  - 组织级热配置：管理员可在「组织管理 → 模型服务」（`PUT /api/v1/models/vision` 传入 `{"mode":"offline"}`）零重启切换为纯离线 CPU OCR，无需外部视觉模型即可复用 `ocr_cache`（模型名 `offline:<engine>`，prompt 版本 `b42-offline-ocr-v1`）、`page_coverage` 与 `OcrReviewDrawer` 逐页复核/单页重跑，并记 0 Token 用量明细。
  - 实栈验收命令：`make b42-acceptance`（`scripts/b42_acceptance.sh`）。

## 22. Kubernetes 与 Helm 部署（B2）

- 官方 Helm Chart 位于 `deploy/helm/rag-platform`（含 `values.yaml`、`values.schema.json`、`values-prod.yaml`、`values-airgap.yaml`），提供 `api`/`worker`/`docreader`/`tablehouse`/可选 `web`（`web/Dockerfile.prod`）的探针、`PodDisruptionBudget`、`HorizontalPodAutoscaler`、`NetworkPolicy`（`docreader` 强制 `egress: []` 零出站）、`Secret` 最小权限注入（生产强制 `secrets.existingSecret` + `enforce` RLS）以及 `pre-install`/`pre-upgrade` 迁移钩子。
- `worker` 新增可选环境变量 `WORKER_HEALTH_ADDR`（默认关闭，K8s 默认通过 Downward API 绑定 `$(POD_IP):8081`）提供 `/healthz` 与 `/readyz` HTTP 探针；`METRICS_ADDR` 同样使用 `$(POD_IP):9091` 满足生产私网地址校验。
- 详细部署、升级、回滚与验收命令见 [kubernetes.md](kubernetes.md)（静态门禁 `make helm-lint`、实集群演练 `make b2-acceptance`）。

## 23. 访问复核与权限导出（B33）

- **复核活动与快照**：通过「组织管理 → 访问复核」或 `/api/v1/access-reviews`（仅限会话鉴权的租户 Owner/Admin；被指派的复核人仅可查看与处置其负责的活动）按组织或知识库创建复核活动，创建瞬间批量快照租户成员（含最近会话活跃时间）、知识库成员、目录 ACL、API Key（含 `capabilities`、`knowledgeBaseIds`、`allowedMcpTools`、`expiresAt`、`lastUsedAt`）及 SCIM 令牌，全程不含明文密钥与哈希。
- **失效发现（只读）**：`GET /api/v1/access-reviews/findings?inactiveDays=90` 识别长期未登录用户、长期未使用 API Key、无有效 Owner 的知识库、单一 Owner 租户及高权限角色/密钥；仅用于生成待复核清单，永不自动撤权。
- **处置与即时撤权**：复核人可逐项确认（`confirm`）、标记例外（`exception`，强制填写原因与未来到期日）或撤销（`revoke`）。撤销在同一事务内清理对应权限并立即吊销目标 `auth_sessions` / `api_keys` / `scim_tokens`，随后立刻触发 `BumpRevision`，目标凭据下一次请求即刻失效（无需等待 TTL）；每一步处置与导出均写入 `audit_logs`。
- **合规导出**：`GET /api/v1/access-reviews/export?format=json|csv[&campaignId=...]` 导出本租户权限快照或指定活动复核结果，CSV 自动执行公式注入中和（前缀 `=`/`+`/`-`/`@` 加单引号）。
- **实栈验收命令**：`make b33-acceptance`（`scripts/b33_acceptance.sh`，隔离 PostgreSQL + `TENANT_RLS_MODE=enforce`）。

## 24. 法律保留、数据保留策略与 eDiscovery（B32）

- **法律保留强制拦截**：通过「组织管理 → 法律保留」或 `/api/v1/legal-holds`（仅限会话鉴权的租户 Owner/Admin）按组织、知识库、文档或文档版本维度创建法律保留；保留生效期间（含双人复核中的 `RELEASE_PENDING` 状态），API 软删除、强清（`POST /documents/:id/purge`）、递归删目录、删知识库、连接器外部墓碑、Worker `PurgeExpired` 以及对象存储 `Delete`/`DeletePrefix`（经 `GuardedObjectStore` 守卫）均返回稳定冲突码 `409 legal_hold_active` 并写入拒绝审计。
- **单人 / 双人复核解除**：解除保留需填写原因并记录解除人与时间；开启 `dualControl`（可在单条保留或保留策略默认中启用）后，首位管理员调用 `POST /api/v1/legal-holds/:id/release` 将状态置为 `RELEASE_PENDING`（仍继续拦截删除），必须由另一位租户管理员二次审批方可变为 `RELEASED`（同人自批返回 `403` 并记拒绝审计）；解除后原保留清理策略由 Worker 自动恢复执行。
- **数据保留策略配置**：`GET/PUT /api/v1/retention-policies` 支持配置租户默认与知识库级 `retentionDays`（0 继承 `DOCUMENT_RETENTION_DAYS`）、`autoExpireDays`（0 关闭）以及到期动作 `delete`（彻底删除）或 `keep_metadata_only`（删除原文件/解析对象、切片、证据包与向量索引，保留 `documents`/`document_versions` 元数据并标记 `metadata_only=true`，禁止恢复为在线正文）。
- **异步 eDiscovery 导出与短期链接**：`POST /api/v1/ediscovery/exports` 强制限定至少一个范围条件（`legalHoldId`/`caseNumber`/`custodian`/`knowledgeBaseId`/`documentIds`），经 `authz.BuildScope` + `FilterReadable` 排除一切未授权文档后由 Worker 异步打包 ZIP（含 `scope_declaration.json`、`metadata/{documents,versions,citations,audit_logs}.jsonl`、`files/...`、`parsed/...`、`manifest.json` 及可供 `sha256sum -c` 逐文件校验的 `manifest.sha256`）。通过 `POST /api/v1/ediscovery/exports/:id/download-link` 签发与操作人、租户及导出 ID 绑定的短期 HMAC 下载链接（`EDISCOVERY_DOWNLOAD_TTL_SECONDS`，默认 `300` 秒；归档有效期 `EDISCOVERY_EXPORT_TTL_HOURS`，默认 `24` 小时，到期后由 Worker 维护循环自动清理）。
- **实栈验收命令**：`make b32-acceptance`（`scripts/b32_acceptance.sh`，隔离 PostgreSQL + Redis + MinIO + API + Worker + `TENANT_RLS_MODE=enforce`）。

## 25. 标准问答 FAQ 证据条目（B26）

- **不新增独立知识库类型与顶层路由**：标准问答作为普通文档存放在现有知识库中，通过知识库级 **`faq` 标签**（不区分大小写，与 `tags` 唯一名规则一致）归类并触发结构化问答成对切分；未带 `faq` 标签的文档行为保持 100% 不变。
- **支持格式与 $O(n)$ 成对切分**：
  - **表格类（`.csv` / `.xlsx` / `.et` 及 Word/HTML 内嵌问答表）**：自动识别中英文标准列（`问题`/`question`、`答案`/`answer`，及可选 `相似问`/`similar_questions`、`关键词`/`keywords`、`分类`/`category`），按行生成 `1:1` 父子证据块（`source_path=faq:pair:<N>!sheet:<sheet>!row:<row>`、`index_role=both`、`table_asset_id=NULL`），不生成多余的 `TableAsset` 列式表。
  - **文本/Markdown 显式 Q/A（`.md` / `.txt` / `.docx` / `.pdf` / `.html` / `.wps`）**：单遍状态机识别 `Q:`/`Q1:`/`问：` 与 `A:`/`A1:`/`答：`，支持多行答案、代码块保护、`相似问：`与`关键词：`行。
  - **标题即问题兜底**：未命中上述两类模式时，将 Markdown/文档叶子级标题与紧随正文配对；仍无结构化对时平滑降级回标准 `RuneChunker` 切分。
  - **超长答案保护**：单条问答超过长度阈值时使用知识库 `RuneChunker` 切分答案，并在每个子块保留 `问题：<Q>` 前缀与 `#part<k>` 定位，同时受 `EMBEDDING_MAX_CHUNKS_PER_DOCUMENT` 预算保护。
- **导入、检索、修订与导出闭环**：
  - **导入（零竞态）**：单次上传 `POST /api/v1/knowledge-bases/:id/documents`（可选表单字段 `tag_ids`、`tag_names`）、B30 分片续传 `POST /api/v1/knowledge-bases/:id/uploads`（可选 `tagIds`/`tagNames`，持久化于 `upload_sessions.tag_ids`，迁移 `0059_b26_upload_session_tags`）与 B7b 数据源连接器（`config.targetTagNames`，如 `["faq"]`）均在入库注册事务内原子绑定标签；既有文档事后补打 `faq` 标签后执行「重新处理（Reparse）」即可切换为 FAQ 切分。
  - **检索与问答护栏**：FAQ 证据块以 `evidenceKind=faq_pair` 作为一等证据进入 BM25 + 向量混合检索、引用校验与 M3 拒答；`ChunkExpander` 自动跳过 `faq:` 片段的相邻兄弟块扩展，避免无关问答污染上下文；`POST /api/v1/search` 与 `POST /api/v1/sessions/:id/messages` 均支持可选 `tagIds` 过滤（携带 `tagIds` 时问答禁用未按标签过滤的 `tableFallback`/工具表旁路），且始终与租户 RLS、知识库及目录/部门 ACL 取交集，绝不扩大权限。
  - **单条修订与导出**：因 `table_asset_id` 为空，每条 FAQ 天然支持 B24 不可变分块修订与单块局部重嵌入；文档详情页除原文件下载（`GET /documents/:id/preview`）外，还复用 `/documents/:id/chunks` 提供最新修订的 UTF-8 BOM CSV 与 Markdown 导出（可无损往返重导入）。
- **实栈验收命令**：`make b26-acceptance`（`scripts/b26_acceptance.sh`）。

## 26. 本地 Bootstrap 应急管理员（B25）

- **适用前提与安全边界**：生产首日默认仍应接入企业 IdP（随包 `deploy/keycloak` OIDC 或现有 LDAP/AD + SCIM 2.0）；仅当客户现场无可用 IdP 且明确拒绝部署时，才启用 B25 break-glass 本地管理员。**绝不提供公开注册、邀请链接、网页找回密码或本地多管理员自助增删界面**。
- **默认关闭**：`LOCAL_ADMIN_LOGIN_ENABLED` 默认 `false`；关闭状态下 `GET /api/v1/auth/config` 返回 `localAdminEnabled: false`，`POST /api/v1/auth/local/login` 与 `POST /api/v1/auth/local/change-password` 恒返回 `404`，前端登录页完全隐藏本地登录入口，且已有 `auth_source=local` 会话会被立即吊销失效。
- **离线初始化与恢复（`adminctl`）**：镜像内置 `/usr/local/bin/adminctl`（刻意不提供明文 `--password` 命令行参数以防进程列表与 shell history 泄漏，仅接受 `--password-stdin` 或 `--generate-password`）：
  ```bash
  # 创建租户与 auth_source=local 初始 owner（must_change_password=true）
  printf '%s\n' '<初始强密码>' | docker compose exec -T api /usr/local/bin/adminctl \
    bootstrap --tenant-id org-01 --tenant-name "示例机构" --email admin@org.local --password-stdin

  # 查看全部本地应急管理员状态（永不输出密码哈希）
  docker compose exec -T api /usr/local/bin/adminctl status

  # 密码遗忘时离线重置（吊销全部旧会话并重新强制首登改密）
  docker compose exec -T api /usr/local/bin/adminctl reset-password --email admin@org.local --generate-password
  ```
- **首登强制改密、限流与审计**：开启 `LOCAL_ADMIN_LOGIN_ENABLED=true` 后，仅 `auth_source=local` 账号允许经 `/api/v1/auth/local/login` 登录（Argon2id `64 MiB / t=3 / p=4` 恒定时间校验，双维度 IP+邮箱按 `LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE` 默认 `5/min` 限流并返回 `429` + `Retry-After`）。`must_change_password=true` 期间服务端中间件仅放行 `/api/v1/me`、`/api/v1/auth/local/change-password` 与 `/api/v1/auth/logout`，其余业务接口一律返回 `403 password_change_required`；改密后吊销全部旧会话并签发新 Cookie。登录、初始化、改密与重置均写入防篡改 `audit_logs`（`local_admin_login` / `local_admin_bootstrapped` / `local_admin_password_changed` / `local_admin_password_reset`）。
- **实栈验收命令**：`make b25-acceptance`（`scripts/b25_acceptance.sh`，隔离 PostgreSQL + `TENANT_RLS_MODE=enforce`）。

## 27. 连接器插件化与源权限 ACL 映射（D4）

- **进程外 HTTP 插件协议（`connector-plugin/v2`，向后兼容 `v1`）**：为保持主镜像 `CGO_ENABLED=0` 静态二进制与只读根文件系统安全边界，平台**不加载** Go `.so` 动态库也不通过 `os/exec` 拉起子进程，而是通过运维显式配置的 `CONNECTOR_PLUGIN_DIR`（目录内 `*.json` 清单）或 `CONNECTOR_PLUGINS_JSON` 在 `api` 与 `worker` 启动时同步注册外部 HTTP 连接器插件。
  - **清单字段**：`schemaVersion: "connector-plugin/v2"`（兼容 `"connector-plugin/v1"`）、`type`（不可与内置 `http_manifest`/`s3`/`enterprise_dms`/`webdav` 冲突）、`displayName`、`endpoint`（插件服务基础 URL）、可选 `requireTls`、`authHeader` + `authSecretEnv` 与 HMAC-SHA256 签名密钥 `signingSecretEnv`（均仅引用环境变量名且必须以 `CONNECTOR_PLUGIN_SECRET_` 为前缀，绝不将密钥写死在清单中；请求携带 `X-Rag-Plugin-Timestamp` / `X-Rag-Plugin-Signature` 头）、`supportedCredentialTypes`、`supportsSourceAcl`、`timeoutSeconds` 与每插件熔断器配置。
  - **协议端点**：`v2` 插件服务实现 `GET /v2/schema`、`POST /v2/test`、`POST /v2/manifest`（支持游标分页、`deletedExternalIds` 显式删除列表、`defaultAcl` 与逐条 `items[].acl`）与 `POST /v2/fetch`（返回原始文件字节流），同时向下兼容 `/v1/test`、`/v1/manifest`、`/v1/fetch`。所有请求统一走平台 `Fetcher.DoRequest`（复用 SSRF 校验、云元数据 IP 封禁、每连接器限流、每插件熔断与清单/文件体积上限）；仓库 `examples/connector-plugins/` 提供飞书、企微、钉钉与 Confluence/SharePoint 4 个零依赖参考插件。
  - **动态发现与健康检查**：`GET /api/v1/connector-types` 返回内置连接器与已加载外部插件元数据；`GET /api/v1/tenant/config/health` 自动报告 `connectors.plugins` 状态。
- **三种 `aclMode` 权限映射模式**：
  - `knowledge_base`（默认）：100% 沿用既有知识库及目标目录权限，零额外 SQL/检索开销。
  - `external_group_mapping`：要求先选定 `targetFolderId`，将源端外部组/部门映射为目标目录上的连接器托管 `folder_acl_entries`（记录 `source_connector_id` 与 `external_key`）。**不覆盖**管理员手工设置的目录权限；切换模式、变更目标目录或删除连接器时自动且仅撤销该连接器托管的授权条目。
  - `source_item_acl`：为同步文档置 `documents.source_acl_enforced = TRUE` 并在强制 RLS 表 `document_source_acls` 写入主体级（`user` / `department` / `group`）可读映射，在混合检索（向量 + BM25 + 邻块扩展）、问答、文档列表/预览、表格资产与 W3C PROV-O 证据链全链路统一强制隔离：
    - 即使拥有普通知识库只读/编辑成员身份，也**不可**绕过 `source_acl_enforced`；仅租户 `owner`/`admin` 保留治理可见性。
    - 外部标识未匹配任何租户主体时**默认拒绝（Fail-Closed）**，并在 `GET /api/v1/connectors/:id/permissions` 中告警 `unmappedKeys` 与 `itemAclSummary.unmappedDocuments`。
    - 支持父部门到子部门向下继承、SCIM 2.0 组 `externalId`/名称自动匹配、显式映射规则（`rules`）与路径前缀规则（`pathRules`，适用于 S3/WebDAV）。
    - **ACL-only 增量热更新**：源文档内容版本未变但 ACL 变化时，凭 `connector_items.acl_hash` 仅热更新 `document_source_acls` 并递增知识库 `acl_version`，**零文件重下、零重解析、零重嵌入**；删除 `source_item_acl` 连接器时刻意保留既有 `document_source_acls`，避免已同步涉密文档暴露。
- **实栈验收命令**：`make d4-acceptance`（`scripts/d4_acceptance.sh`，隔离 PostgreSQL + Redis + MinIO + Docreader + 独立 HTTP `connector-plugin/v2`（兼容 `v1`）sidecar + API + Worker + `TENANT_RLS_MODE=enforce`）。
