# RAG Platform 零 AGPL 解耦方案与 Headless 企业治理知识内核演进蓝图

> **定位宣言**：将 `rag-platform` 坚定聚焦为 **“零 AGPL、MIT 可白标、数据库级强隔离、证据链可审计的 Headless 企业治理知识内核（RAG + MCP + OpenAI `/v1` Engine）”**——面向金融/政务/医疗/制造行业 ISV、系统集成商（SI）与强监管私有化平台团队提供可嵌入、可审计、可信创部署的知识底座。
>
> **状态与关联文档（2026-12-31，对齐 `origin/main` `cd0045b+`）**：
> - **已交付里程碑**：全部 **11 项 P0 缺陷已清零闭环**（含本轮补齐的无 CTE 屏障向量过滤召回与 Worker `/tmp` `2Gi`）；**M14-B1..B6** 已在主线交付了可插拔零 AGPL 检索后端（`postgres_fts` / `opensearch`）、MinerU/Docling 外部解析路由、隔离 PDFium/RapidOCR、`connector-plugin/v2` + 4 个企业参考插件、OpenAI `/v1` 兼容层、完整 TS/Python SDK、`contracts/ports` 依赖倒置纠偏、巨石拆分与实时流式取消。
> - **本蓝图聚焦**：盘点已落地底座，并精确规划剩余 **6–8 周“最后一公里”冲刺**（默认交付镜像彻底去 AGPL → `B7a-3`/`B17` 真实语料公开过门 → `worker` 全量 `NOBYPASSRLS` + ARM64 多架构 → `B11` ISV 种子伙伴定型 `v1.0`）。
> - **关联文档**：[全库多维度深度评估报告](architecture-and-competitiveness-assessment-2026-12.md)、[可插拔检索后端](../search-backends.md)、[对象存储迁移指南](../object-storage-migration.md)、[高可用 PostgreSQL](../ha-postgresql.md)、[OCR 与解析评测指南](../ocr-and-parsing-benchmark.md)、[国密与信创适配](../xinchuang-and-gm.md)、[ROADMAP.md](../../ROADMAP.md)。

---

## 第一部分：现状盘点 — 哪些核心基座已经交付？

截至 `cd0045b+`，原 12 周蓝图中的大部分高难度架构与代码底座已经落地主线：

| 支柱领域 | 已在主线交付的核心能力 | 精确代码与文档落点 |
| :--- | :--- | :--- |
| **零 AGPL 代码层（检索 + 缓存）** | 缓存/队列已完成 `Redis → Valkey 8.1`（`BSD-3-Clause`）；检索已完成 `SEARCH_BACKEND=paradedb \| postgres_fts \| opensearch` 可插拔工厂、`0063` 标准 GIN FTS、`0064` `pg_trgm` `CONCURRENTLY` CJK 加速与 `MultiWriter` | [docs/search-backends.md](../search-backends.md)、`migrations/postgres/0063`–`0064` |
| **复杂解析与隔离（DocReader）** | `ParserRouter` 支持外接 **MinerU / Docling / `generic_layout`** 并自动回退本地解析；PDFium 与 RapidOCR 实现独立子进程隔离；交付 `B7a-3` 评测脚本 | `services/docreader/`、[docs/ocr-and-parsing-benchmark.md](../ocr-and-parsing-benchmark.md) |
| **企业连接器生态（D4 v2）** | `connector-plugin/v2`（游标分页、`deletedExternalIds`、HMAC-SHA256 签名、熔断器）+ 4 个零依赖参考插件（飞书、企微、钉钉、Confluence/SharePoint） | [examples/connector-plugins/](../../examples/connector-plugins/README.md) |
| **Headless 接入与 SDK** | 标准 OpenAI 兼容门面（`GET /v1/models`、`POST /v1/chat/completions` 同步/流式）、托管 MCP 21 工具、完整 TS SDK（`dist/` ESM+DTS + 流式）与 Python SDK（`RagClient` + `AsyncRagClient` + 流式）、跨副本 Redis Pub/Sub 取消 | [docs/api.md](../api.md)、[docs/mcp.md](../mcp.md)、`sdk/typescript/`、`sdk/python/` |
| **架构减负与安全纵深** | 反转 `internal/contracts/ports` 并以 `RuleContractsNoDomain` 锁死；拆解后端/前端巨石模块；统一用户去配置；`identity` 运行时 `FORCE RLS` 拆分 + `0065` 无触发器 `enforce`；无 CTE 屏障迭代向量过滤召回；密钥轮换接线；100% SHA 锁定 GitHub Actions 与 Compose↔Helm 告警一致性 CI 门禁 | [internal/archtest/deps.go](../../internal/archtest/deps.go)、[internal/platform/vector/search.go](../../internal/platform/vector/search.go)、[worker-deployment.yaml](../../deploy/helm/rag-platform/templates/worker-deployment.yaml) |

---

## 第二部分：零 AGPL 商业分发与信创兼容“最后一公里”方案（冲刺 1，优先执行）

### 2.1 当前剩余的 AGPL-3.0 镜像足迹

代码层面已彻底摆脱对 ParadeDB `pg_search` 与 MinIO 私有 API 的硬绑定，但**默认交付镜像与编排文件**仍残留以下 2 处 AGPL-3.0 依赖，必须在 OEM 商业分发与信创交付前彻底清除：

| 残留位置 | 当前镜像 / 配置 | 风险与目标替换 |
| :--- | :--- | :--- |
| **对象存储镜像** | [docker-compose.yml](../../deploy/docker-compose/docker-compose.yml#L49)、`ha.compose.yml`、[values.yaml](../../deploy/helm/rag-platform/values.yaml#L706) 仍使用 `pgsty/minio`（**AGPL-3.0** + 上游 MinIO 已归档） | 替换为固定 `@sha256:` 的 **`chrislusf/seaweedfs`**（**Apache-2.0**，原生多架构 `amd64+arm64`）；生产首选现网 OSS/OBS/S3/Ceph RGW/VersityGW（Apache-2.0）。*明确避开同为 AGPL-3.0 的 Garage*。 |
| **默认数据库与检索基线** | [docker-compose.yml](../../deploy/docker-compose/docker-compose.yml#L7) 与 [values.yaml](../../deploy/helm/rag-platform/values.yaml#L90) 默认仍设为 `paradedb` + `paradedb/paradedb:v0.22.6-pg17`（**AGPL-3.0**） | 提供并默认启用零 AGPL 镜像基线：**`pgvector/pgvector:pg17`**（PostgreSQL License）+ **`SEARCH_BACKEND=postgres_fts`** + `valkey:8.1`（BSD-3-Clause）+ `seaweedfs`（Apache-2.0）；`paradedb` 降级为显式 opt-in 兼容选项（附独立许可声明）。 |
| **运维脚本 `mc` 依赖** | 部分验收/巡检脚本仍依赖 AGPL 的 MinIO Client (`mc`) | 在 `cmd/adminctl` 中基于已有 Apache-2.0 的 `minio-go/v7` 增加 `s3-list-multipart`、`s3-list-prefix`、`s3-versioning-check` 子命令，彻底移除 `mc` 依赖。 |

> **说明（可观测性侧车边界）**：`deploy/docker-compose/observability.compose.yml` 中的 `Grafana` 为可选外部监控侧车（非核心运行依赖，生产 K8s 通常对接客户既有 Prometheus/监控平台）；商业 OEM 发行包默认仅打包 MIT + Apache-2.0 + BSD + PostgreSQL License 组件。

### 2.2 零 AGPL 交付架构图

```mermaid
flowchart LR
    subgraph Runtime["Zero-AGPL 核心运行时 (MIT + Apache-2.0 + BSD + PG License)"]
        API["Go API / Worker (MIT)"]
        DR["DocReader + ParserRouter (MIT / 可选 MinerU·Docling)"]
        TH["TableHouse DuckDB/PyArrow (MIT / Apache-2.0)"]
        PG["PostgreSQL 17 + pgvector (PG License, SEARCH_BACKEND=postgres_fts) 或国产 openGauss / KingbaseES"]
        VK["Valkey 8.1 (BSD-3-Clause)"]
        S3["SeaweedFS 4.x (Apache-2.0) / 生产现网 OSS·OBS·S3·Ceph RGW"]
        OS["可选大规模增强: OpenSearch 2.x/3.x (Apache-2.0)"]
    end

    API --> PG
    API --> VK
    API --> S3
    API -. "SEARCH_BACKEND=opensearch" .-> OS
    API --> DR
    API --> TH
    TH --> S3
```

### 2.3 精确工程落点（预计 1–2 周）
1. **对象存储默认切至 SeaweedFS（零业务代码改动）**：
   - 切换 `deploy/docker-compose/{docker-compose.yml,docker-compose.eval.yml,release.compose.yml}` 与 `deploy/helm/rag-platform/{values.yaml,values-airgap.yaml,templates/bundled-deps.yaml}` 中的 `pgsty/minio` 为 `chrislusf/seaweedfs@sha256:...`（启用 `s3.json` 强制鉴权、禁匿名访问、沿用 `:9000` 与既有 `S3_*` 环境变量）。
   - `ha.compose.yml` 切换为 `seaweedfs-master` + `seaweedfs-volume-{1..3}` + `seaweedfs-filer` + 双无状态 `seaweedfs-s3`（位于 `cmd/edgeproxy` `s3-lb` 之后）。
   - 在 `cmd/adminctl` 补齐标准 S3 巡检子命令替换脚本中的 `mc`。
2. **默认零 AGPL 数据库镜像与迁移引导**：
   - 核查 `migrations/postgres/0001`/`0002`/`0004`/`0010` 在原生 `pgvector/pgvector:pg17`（无 `pg_search` 扩展）下从空库一键执行 `migrate && seed` 零报错（条件跳过 `pg_search` 扩展与 `USING bm25` 索引，直接启用 `0063`/`0064` GIN FTS + `pg_trgm`）。
   - 在 `deploy/docker-compose/` 与 Helm `values-zero-agpl.yaml`（或默认 `values.yaml`）中提供零 AGPL 一键栈，并在 `docs/licensing.md` 与 `THIRD_PARTY_NOTICES.md` 固化“零 AGPL 合规清单”。
3. **CI 许可红线门禁**：
   - 在 `scripts/check_image_pins.sh` 增加 `--strict-no-agpl` 模式，永久阻断零 AGPL 发行配置回流 `minio/minio`、`pgsty/minio`、`quay.io/minio`、`garage`、`paradedb/paradedb`。

---

## 第三部分：Headless 企业治理知识内核剩余演进蓝图（冲刺 2–3）

### 3.1 产品边界与“三做三不做”原则

```mermaid
flowchart LR
    subgraph Callers["外部编排与消费层 (由客户/ISV/Agent 负责)"]
        DIFY["Dify / LangGraph / Coze / 自研 Agent"]
        IDE["Claude / Cursor / IDE (MCP)"]
        APP["银行/OA/HIS 行业业务系统 (OpenAI /v1 · REST · SDK)"]
    end

    subgraph Kernel["RAG Platform: Headless 企业治理知识内核 (MIT 零 AGPL)"]
        GW["统一契约入口: OpenAPI 232路由 + OpenAI /v1 + 无状态 MCP (21工具) + 完整 TS/Py SDK"]
        GOV["纵深治理层: 76表 PG FORCE RLS + 目录/部门/源文档ACL + SCIM/OIDC + 国密/DLP/审计链/PROV-O/法律保留"]
        ING["高可靠入库与解析: 隔离 PDFium/RapidOCR + MinerU/Docling 路由 + D4 v2 增量连接器 + TableHouse 列式表"]
        RET["证据优先检索问答: 零AGPL混合检索 + 无CTE迭代过滤HNSW + 强制引用校验与拒答 + 在线向量迁移"]
    end

    DIFY --> GW
    IDE --> GW
    APP --> GW
    GW --> GOV --> ING
    GOV --> RET
```

- **坚决不做（硬冻结，与 [ROADMAP.md](../../ROADMAP.md) 一致）**：可视化 Agent/Workflow 拖拽画布、通用代码执行沙箱/Skills 市场、桌面客户端、Neo4j/图数据库内核（`internal/knowledgeprojection` 已冻结为默认关闭的可选边界）、投机性商业计费系统。

### 3.2 冲刺 2：真实语料过门（`B7a-3` / `B17`）与全栈 RLS / ARM64 闭环（第 3–5 周）
1. **关闭 `B7a-3` 与 `B17` 真实语料评测门槛**：
   - 使用已交付的 `scripts/b7a_corpus_benchmark.py --mode live` 与 `tests/eval/realistic/eval_set.json`（含 `scripts/evalkit/integrity.py --strict` 防作弊门禁），在真实金融年报（双栏+复杂财务表）、带章扫描合同、医疗检验单上横向对比 `builtin` vs `rapidocr` vs `mineru` vs `docling`，同时对比 `postgres_fts` vs `paradedb` vs `opensearch` 的 Recall@K / MRR / 拒答精确率，发布第三方可复现的公开评测基准报告。
2. **全链路 `NOBYPASSRLS` 与真 PG 76 表验证收口**：
   - 完成 `cmd/worker` 双连接池拆分：仅跨租户调度扫表保留 `maintenance`，所有租户作业（解析/切分/嵌入/连接器/投影/eDiscovery）切换至 `rag_app`（`NOBYPASSRLS`）+ `tenantdb.InTx`。
   - 扩展 [rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go) 消除静默 `t.Skip()`，在 CI 真实 PostgreSQL 上遍历验证全部核心业务表跨租户隔离。
   - 核验并闭环**零停机重解析**（新版本达 `EVIDENCE_READY` 后再原子切换 `latest_version_id`，避免重解析期间或失败后搜索黑洞）。
3. **多架构 `linux/arm64` 交付与信创实机验证铺路**：
   - 在 `.github/workflows/release.yml` 为 `api`、`worker`、`docreader`、`tablehouse`、`web` 补齐 `linux/amd64,linux/arm64` 多架构构建与签名，直接扫清鲲鹏/飞腾/Graviton 部署障碍。

### 3.3 冲刺 3：OEM 级开发者体验、剩余架构减负与 `B11` ISV 联合定型（第 6–8 周）
1. **将首次真实体验门槛压缩至 `<2 分钟`**：
   - 发布预构建镜像 **`quickstart.prebuilt.compose.yml`**（零本地编译，直接拉取 GHCR 多架构镜像，30 秒填入任意 OpenAI 兼容 Key 即可体验真实流式引用校验与强制拒答）。
2. **剩余架构与扩展性精修**：
   - 在 `internal/platform/llm` 与 `modelregistry` 引入可插拔 **`ProviderFactory`**，支持原生 Anthropic Messages、Azure OpenAI、AWS Bedrock 及多方言 Rerank。
   - 将 `RuleTransportModels` 扩展覆盖 `internal/transport/views`，去除 `knowledgebase -> config` 特赦；将 `mcpserver.Backend` 拆分为强类型领域子接口（消灭 `any` 返回值）；持续收敛三层 DTO 样板与剩余 `HasTable` 探针。
3. **ISV / OEM 种子伙伴联合验证与 `v1.0` 契约冻结（`B11`）**：
   - 依托 1–3 家金融/政务/医疗行业 ISV 种子伙伴，在真实客户环境验证：① 1 万用户 / 10 万文档级大租户鉴权与检索压测；② openGauss / KingbaseES 国产库联合测试；③ 硬件 HSM / PKCS#11 / GM/T 0018 SDF 密码机插件对接，随后冻结 `v1.0` 稳定契约。

---

## 第四部分：剩余 8 周冲刺里程碑排期

| 阶段 | 周期 | 核心交付物 | 关键验收门禁（Definition of Done） |
| :--- | :---: | :--- | :--- |
| **Phase 0 + M14-B1..B6（已完成）** | **已合入 `main`** | 11 项 P0 缺陷清零 + 零 AGPL 检索代码层（`postgres_fts`/`opensearch`）+ `ParserRouter` + 隔离 PDFium/RapidOCR + `D4 v2`/4 插件 + OpenAI `/v1` + 完整 TS/Py SDK + 依赖倒置纠偏 + 无 CTE 迭代向量过滤 + Worker `/tmp` `2Gi` | `gofmt` / `checkdeps` / `openapi -check` / `checktenancy` / `go vet` / 全量 Go & `tablehouse` 单测 / `helm lint & template` / `mkdocs --strict` 全绿 |
| **冲刺 1：零 AGPL 交付镜像收口** | 第 1–2 周 | `pgsty/minio → SeaweedFS`（Apache-2.0）；`cmd/adminctl` 替换脚本 `mc`；零 AGPL 原生 PG (`pgvector:pg17` + `postgres_fts`) 一键迁移与交付栈；`check_image_pins.sh --strict-no-agpl` | `--strict-no-agpl` CI 门禁全绿；空库在原生 `pgvector:pg17` 零报错完成 `migrate && seed`；`b1/b2/b8/b30/b39` 验收全通 |
| **冲刺 2：真语料过门 + 全栈 RLS + ARM64** | 第 3–5 周 | `B7a-3` 真实金融/医疗扫描语料评测报告 & `B17` 公开复现基准；`cmd/worker` 双连接池 `NOBYPASSRLS` + 真 PG 核心业务表 RLS CI（0 `t.Skip()`）；零停机重解析闭环；全组件 `linux/amd64,linux/arm64` 多架构发布 | 公开可复现 `B7a-3`/`B17` 报告；真 PG 跨租户探测覆盖全部核心业务表；ARM64 镜像通过 Trivy + Cosign 校验 |
| **冲刺 3：OEM 体验 + 架构精修 + `v1.0` 定型** | 第 6–8 周 | `<2 分钟` 预构建 `quickstart.prebuilt.compose.yml`；多方言 `ProviderFactory`（Anthropic/Azure/Bedrock）；`RuleTransportModels` 覆盖 `views` & 强类型 `mcpserver.Backend`；1–3 家 ISV 种子伙伴大租户压测与信创/HSM 联合验证（`B11`） | 架构依赖门禁零特赦；大租户（1 万用户/10 万文档）鉴权与向量/全文压测达标；冻结 `v1.0` 稳定契约 |
