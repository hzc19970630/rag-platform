# 对象存储去 MinIO 化与 SeaweedFS 替换指南

本指南列出将默认开发/测试/内置对象存储从 `pgsty/minio`（`AGPL-3.0`，上游 MinIO 社区版已归档）切换为 **外置标准 S3 存储** 或 **SeaweedFS（`Apache-2.0`）** 的触发条件、改造清单、数据迁移方法与验收门禁。

> **当前策略（2026-12-30）**：在产品功能打磨与个人/内部验证阶段，继续保留现有稳定的 `pgsty/minio` 作为本地 Compose 与 CI 仿真存储（生产 Helm 已默认禁用内置存储），**不阻塞主线产品迭代**；当满足下方任一触发条件，或企业内部使用方需要替换时，按本指南直接执行即可。

---

## 一、触发条件与选型路径

出现以下任一情形时启动替换：

1. 金融、医疗或政企内部安全/供应链评审拒绝 `AGPL-3.0` 或“上游已归档的社区第三方 Fork 镜像”；
2. `pgsty/minio` 出现高危 CVE 且长期缺乏补丁；
3. 需要面向外部客户做全栈整包私有化商业交付（需与 ParadeDB 许可策略一并收口，见 [许可证盘点](licensing.md)）。

### 两条推荐路径（均无 AGPL 传染性风险）

| 路径 | 适用场景 | 推荐方案与许可 | 工作量 |
| :--- | :--- | :--- | :--- |
| **路径 A：外置现网存储（生产首选）** | 银行/券商/药企/云环境已有对象存储或高可用共享 NAS | 直连 **阿里云 OSS / 华为云 OBS / AWS S3 / 现网 Ceph RGW**；若仅有共享 POSIX/NAS，可前置轻量网关 **VersityGW**（Go，`Apache-2.0`） | **极低（仅改配置）**：Helm `values-prod.yaml` 已默认 `bundledDependencies.enabled=false`，配置 `S3_ENDPOINT` 等环境变量即可 |
| **路径 B：整包自建平替（无现网 S3 时首选）** | 医院内网纯私有化、中小机构整包交付、或需在 CI/Compose/HA 中彻底去除 MinIO | **SeaweedFS**（`chrislusf/seaweedfs`，Go，`Apache-2.0`）——支持多节点副本/纠删码、Multipart、Presigned URL、Bucket Versioning 与 `SSE-S3`/`SSE-KMS` | **中等（只动编排、运维脚本与验收脚本，业务 Go/Python 代码 0 改造）** |

> 避坑提示：同样常见的 Rust 轻量 S3 项目 **Garage** 采用 `AGPL-3.0`，无法替代去 AGPL 目标。若追求单容器极简开发体验，**RustFS**（Rust，`Apache-2.0`）也可作为轻量备选，但金融/医疗核心生产优先推荐更成熟的 **SeaweedFS**。

---

## 二、应用层 S3 契约核对（业务代码无需修改）

应用侧已完全面向标准 S3 HTTP API 解耦（`internal/platform/storage/s3.go` 使用 Apache-2.0 的 `minio-go/v7`，`services/tablehouse/main.py` 使用 Apache-2.0 的 `pyarrow.fs.S3FileSystem`），**无任何 MinIO 私有接口依赖**。平替方案只需通过标准 S3 协议满足以下 4 类能力：

1. **基础读写与前缀操作**：`BucketExists`、`MakeBucket`、`PutObject`、`GetObject`、`StatObject`、`ListObjects`（含 `Prefix`/`Recursive`）、`RemoveObjects`。
2. **断点续传与浏览器直传（`B30`）**：`NewMultipartUpload`、`PutObjectPart`、`ListObjectParts`、`CompleteMultipartUpload`、`AbortMultipartUpload`、`PresignHeader` 预签名 `PUT`；启用 `S3_PUBLIC_ENDPOINT` 浏览器直传时须配置桶 CORS（允许 `PUT`/`OPTIONS` 并暴露 `ETag`），内网闭源不配 `S3_PUBLIC_ENDPOINT` 时自动走 API 代理分片。
3. **列式副本读写（`B39` `tablehouse`）**：兼容 `S3_FORCE_PATH_STYLE=true` 寻址及 `pyarrow.fs.S3FileSystem` 读写 `part-*.parquet` 与 `_manifest.json`。
4. **版本化与服务端加密（`A1` / `B8`）**：支持 Bucket Versioning；开启 `S3_SSE_MODE=s3` 时接受 `x-amz-server-side-encryption: AES256`（SeaweedFS 通过 `WEED_S3_SSE_KEY` / 安全配置支持），开启 `S3_SSE_MODE=kms` 时需对接外部 KMS/Vault 或在部署基线改用底层卷加密。

---

## 三、SeaweedFS 全栈替换实施清单（路径 B）

### 1. 固定官方多架构镜像 Digest
- 参考多架构（`linux/amd64` + `linux/arm64`）基线镜像：
  ```text
  chrislusf/seaweedfs:4.59@sha256:99e4fa17c0e5e449e75faa67957a6216b4c342f9c5ab868474c25d5f028c3aef
  ```
- 实施前先以一次性容器核验目标版本的 `weed mini` / `weed server` / `weed s3` 认证参数（确保通过 `s3.json` 或环境变量强制鉴权，不允许匿名访问）、CORS、`SSE-S3` 与 `BucketVersioning` 行为。

### 2. 单机 Compose 与向后兼容策略
- 参照此前 `Redis → Valkey` 的平滑替换实践：
  - `deploy/docker-compose/docker-compose.yml`（及 `docker-compose.eval.yml`、`release.compose.yml`）可**保留服务键名 `minio:` 与 S3 监听端口 `:9000`**（`S3_ENDPOINT=minio:9000`），从而保持 `.env`、`upgrade_drill.sh`、`.github/workflows/ci.yml`/`nightly.yml`/`drills.yml` 及 10+ 验收脚本零破坏；
  - 容器镜像改为固定 digest 的 `chrislusf/seaweedfs`，**挂载独立新数据卷 `seaweedfs-data:/data`**（**严禁直接挂载原 MinIO 卷 `minio-data`**，两者底层磁盘格式不兼容）；
  - 健康检查由 `mc ready local` 切换为 SeaweedFS HTTP/端口探活。

### 3. 既有数据卷迁移（若保留旧环境数据）
- 停服前保持旧 MinIO 只读运行并并行起新 SeaweedFS 实例；
- 通过标准 S3 同步工具（如 `rclone sync` 或标准 S3 API 脚本）把 `S3_BUCKET` 下全部文档原文与 `tablehouse/` Parquet 对象同步至 SeaweedFS，逐项校验对象数量与字节大小（含 ETag/SHA-256 抽检）；
- 切换 `S3_ENDPOINT` 或 Compose 容器指向 SeaweedFS，经读预览与表格查询验证后再下线旧 `minio-data` 卷。

### 4. 高可用拓扑改造（`B1` `deploy/docker-compose/ha.compose.yml`）
- 将 `minio-{1..4}` 替换为 SeaweedFS 分布式集群，继续置于现有 `s3-lb`（`cmd/edgeproxy`）之后：
  - `seaweedfs-master` + 多节点 `seaweedfs-volume-{1..3}`（开启副本策略如 `-defaultReplication=001`，容忍单 Volume 节点故障不断读写）+ `seaweedfs-filer` + 双无状态 S3 网关 `seaweedfs-s3-1`/`seaweedfs-s3-2`（监听 `:9000`）；
  - `s3-lb` 保持 `S3_ENDPOINT: s3-lb:9000`，将 `EDGEPROXY_HEALTH_PATH` 切换为 SeaweedFS S3 就绪检查路径；
  - `scripts/b1_ha_acceptance.sh` 第 3 阶段改为验证单 Volume / 单 S3 节点停机恢复，`RPO=0` 门槛不变。

### 5. Kubernetes Helm Chart 同步（`deploy/helm/rag-platform/`）
- `values-prod.yaml` 保持 `bundledDependencies.enabled=false` 不变；
- 将 `values.yaml`、`templates/bundled-deps.yaml`、`_helpers.tpl`、`secret.yaml`、`networkpolicy.yaml`、`values-airgap.yaml` 与 `scripts/b2_helm_acceptance.sh` 中的内置依赖由 `minio` 切换为 `seaweedfs`。

### 6. 消除 MinIO 专属 CLI（`mc`）依赖
- 以下 4 个脚本当前在容器内调用了 `mc`，替换时改为通过标准 S3 API 工具（建议基于仓库已有 `minio-go/v7` 提供极简标准 S3 探针子命令，零新增第三方依赖）：
  - `scripts/b30_acceptance.sh`（统计未完成分片 `ListMultipartUploads`）
  - `scripts/b39_acceptance.sh`（列举 Parquet `_manifest.json` / `part-*.parquet` 与 purge 清理验证）
  - `scripts/m13_object_storage_check.sh`（检查/启用 Bucket Versioning 与跨目标对象探针）
  - `scripts/m13_object_storage_drill.sh`（改为起两个一次性 SeaweedFS 节点 + `weed filer.sync` 异步复制演练，校验版本与复制延迟）

### 7. CI 许可门禁防回退
- 在 `scripts/check_image_pins.sh` 中参照 `reject_restricted_redis()` 新增对象存储镜像策略检查，禁止 Compose 与 Helm `values.yaml` 回退引入 `pgsty/minio:*`、`minio/minio:*`、`quay.io/minio/*`。

---

## 四、不应改动范围

- 全部 HTTP 路由、OpenAPI 契约（238 个 HTTP 操作、185 个路径）与前端/SDK 生成类型；
- 多租户 RLS、权限判定、引用校验、拒答逻辑与审计哈希链；
- 既有 `S3_ENDPOINT` / `S3_PUBLIC_ENDPOINT` / `S3_BUCKET` / `S3_ACCESS_KEY` / `S3_SECRET_KEY` / `S3_USE_TLS` / `S3_FORCE_PATH_STYLE` / `S3_SSE_MODE` 环境变量契约。

---

## 五、替换完成后验收门禁

逐项通过后方可合并并同步更新 [许可证盘点](licensing.md)、[架构](architecture.md) 与 [运维](operations.md)：

1. `./scripts/check_image_pins.sh`、`make helm-lint`、`make lint`、`make test` 全绿；
2. `make b30-acceptance`（分片直传/代理、断点续传、中止清理未完成分片）；
3. `make b39-acceptance`（`tablehouse` Parquet 写入、重建去重与 purge 彻底清理）；
4. `make b8-acceptance` 并补验 `S3_SSE_MODE=s3` 在 SeaweedFS 上加密写入/读取正常；
5. `make m13-object-storage-check`（单机 `--apply --allow-single-node`）与 `make m13-object-storage-drill` 通过；
6. `make b1-acceptance`（单 Volume / 单 S3 节点宕机与恢复，`RPO=0`）；
7. `make b2-acceptance`（隔离 k3s 集群一键部署、升级与回滚）。
