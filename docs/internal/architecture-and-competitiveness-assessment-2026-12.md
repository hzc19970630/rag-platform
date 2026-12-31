# RAG Platform (`v0.17.0+`) 全库多维度架构与市场竞争力深度评估报告

> **评估视角与审计基线（2026-12-31 · 架构师 × AI 产品经理联合复核）**：
> - **演进基线追踪**：
>   - 初审基线：`v0.17.0`（`9246348`）
>   - 中期复盘基线：`cd0045b` / `f314456` / `b53846e`（前版摘要报告，存在显著自评偏乐观与漏扫项）
>   - 全量实证审计基线：`origin/main` **`6aa09c1`**（完整纳入 `e8c7c2d`、`8cbeb86`、`6aa09c1` 三笔提交）
>   - **最新修复闭环态**：**`6aa09c1` + 阶段 1（`5891b4b`/`bf84ae9`：8 P0 清零 + CI `52899902751` 全绿）+ 阶段 2A（`b78d2a8`/`91446eb`/`bbcee27`：12 项高危 P1 定点清零 + `linux/arm64` 多架构构建与发布安全门禁 + CI `52907413485` 6/6 全绿）** — 全部 P0 与高危运行态 P1 已收口，并已通过全栈 `linux/amd64` + `linux/arm64` 双架构构建与 Trivy 扫描门禁。
> - **审计方法**：对全库 **~37.3 万行** 代码进行静态耦合/复杂度/冗余度量 + **6 路并行子智能体全子系统逐行源码审计**（核心架构与控制面 / 入库与 DocReader·连接器 / 检索·向量·TableQA·对话·LLM / 安全·RLS·合规治理 / Web 前端与 TS·Python SDK / 部署·Helm·CI·评测）+ 2026 年底主流开源知识库竞品独立情报核验 + 阶段 1 / 2A 修复后全量自动化、原生 PostgreSQL 17 与 GitHub Actions 双架构 CI 实机回归验证。
> - **关联文档**：[零 AGPL 解耦与 Headless 内核蓝图](zero-agpl-and-headless-kernel-blueprint.md)、[竞品对比说明](../comparison.md)、[ROADMAP.md](../../ROADMAP.md)、早期快照 [architecture-review.md](architecture-review.md)。

---

## 一、执行摘要与六维校准评分卡

### 1.1 项目最新工程规模画像（`6aa09c1` 实测）

| 代码/资产类别 | 生产文件 / 行数 | 测试文件 / 行数 | 合计 / 关键特征 |
| :--- | ---: | ---: | :--- |
| **Go 核心后端 & CLI** | 429 文件 / `133,556` 行 | 356 文件 / `97,841` 行 | **`231,397` 行**（测试占比 **`42.3%`**）；12 个 `cmd/` 二进制；232 业务路由（235 Gin 路由） |
| **TypeScript / TSX（Web + TS SDK）** | 114 文件 / `55,074` 行 | 56 文件 / `11,293` 行 | **`66,367` 行**（含 `web/` 与 `sdk/typescript/` **两份逐字节重复**的 `12,913` 行 `generated.ts`） |
| **Python（服务 + SDK + 插件 + 评测脚本）** | 58 文件 / `25,805` 行 | 18 文件 / `7,616` 行 | **`33,421` 行**（`docreader`、`tablehouse`、`sdk/python`、`examples/connector-plugins`、`scripts/`） |
| **Shell / SQL / YAML 工程资产** | 242 文件 / `41,913` 行 | — | 69 个 `.sh`（`17,237` 行）+ 111 个 `.sql`（`0001`–`0067`，含本轮新增 `0067`，82 张表 / 76 张 RLS 表）+ 64 个 YAML（`20,910` 行，含 `13,468` 行 OpenAPI） |
| **直接依赖与供应链纯净度** | Go 21 直接依赖；Py 15 依赖；Web 13 运行依赖 | — | **代码级零 AGPL/SSPL 依赖**；54 处 GitHub Actions **100% 锁定 40 位 Commit SHA**；Trivy + Cosign + SBOM 齐备 |

### 1.2 六大评估维度校准评分卡（`9246348` → 前版自评 `b53846e` → 实证审计 `6aa09c1` → 阶段 1 修复后）

> [!IMPORTANT]
> 前版报告（`b53846e`）存在显著自评偏乐观；`6aa09c1` 6 路逐行源码审计定位出 **8 项 P0 级阻断缺陷**与 **15+ 项高危 P1 缺陷**。随后本轮 **阶段 1 修复** 已将全部 **8 项 P0 缺陷清零**，同步补齐 **76/76 表真实 PG17 RLS 隔离测试**、`0067` `audit_chain_checkpoints` 防 `UPDATE` 触发器、**151 项 Python 测试与原生 PG17（无 `pg_search`）空库迁移 CI 门禁**以及多项紧密耦合 P1。下表客观呈现修复前后的分维校准得分（阶段 2/3 的结构解耦、减重、零 AGPL 默认栈与诚实评测过门尚未计入提前加分）。

| 评估维度 | 初审 (`9246348`) | 前版自评 (`b53846e`) | 实证审计 (`6aa09c1`) | **阶段 1 修复后（实测）** | 核心优势与当前短板（经代码与测试实证） |
| :--- | :---: | :---: | :---: | :---: | :--- |
| **1. 耦合度 (Coupling)** | 6.0 / 10 | 7.6 / 10 | 6.6 / 10 | **6.6 / 10** | ✅ `contracts/ports` + `contracts/authzscope` 依赖倒置彻底收口且 `RuleContractsNoDomain` 零豁免锁死。<br>⚠️ **隐藏跨域 DB 表耦合绕过 Go 导入门禁**（`provenance` 跨 14 表、`accessreview` 直改 5 外部表、`ingestion/inspector` 跨查 4 域）；`archtest/deps.go` 遗漏 `internal/transport/*`（8 个 `views` 直引 `models`）与 `contracts/tasks`；42 包直引 GORM；`internal/app` 扇出 54 包且改写 5 个进程全局单例；冻结的 `knowledgeprojection` 仍跨 17 个核心文件与 4 个 Worker 后台协程纠缠（留待阶段 3 拆离）。 |
| **2. 复杂度 (Complexity)** | 5.5 / 10 | 7.0 / 10 | 5.8 / 10 | **5.8 / 10** | ✅ 子系统模块划分清晰、OpenAPI 单一事实源、设计文档详实。<br>⚠️ **37.3 万行代码认知税偏重**：12 个二进制、298 个环境变量（286 `Config` 字段，Helm 仅接线 201 项）、**9+3 套并存重试/租约/对账状态机**、10+ 个超千行巨石文件（`external_parser.go` 2,232L、`budgets.go` 1,593L、`tablehouse/main.py` 1,413L+、`answer.go` 1,298L 等）、91+ 个超 120 行长函数、109 个脚本（31.4k 行）及占 15.7k 行却默认关闭的 `knowledgeprojection`（留待阶段 3 做减法）。 |
| **3. 冗余度 (Redundancy)** | 5.0 / 10 | 6.8 / 10 | 5.6 / 10 | **5.7 / 10** | ✅ **防御型架构冗余优秀**（4 层多租户隔离、API+Worker 双连接池对称治理、RapidOCR→Tesseract 双离线 OCR、模型 5 级回退链、Outbox+Lease+Reconcile、限流内存降级）；已修复 `inboxlease` 负缓存陷阱。<br>⚠️ **浪费型工程冗余仍高**：6–7 层 DTO 镜像税（~7.85k Go 样板 + **两份逐字节重复的 12,913 行 `generated.ts`**）；**65 处生产 `HasTable` 探针** + 7 套自建表缓存；`dlp`/`compliance` 280 行 98% 复制粘贴的 Redis Pub/Sub；4 套 SSRF、4 套 SSE 解析器、Python SDK Sync/Async 全量手工镜像；配置 5 处重复且存在真实默认值漂移；63 个 `.sh` 脚本零共享公共库；前端 `useApiMutation` 采纳率仅 ~12%（留待阶段 3 收敛）。 |
| **4. 扩展性 (Extensibility)** | 6.5 / 10 | 8.0 / 10 | 7.0 / 10 | **7.5 / 10** | ✅ `SEARCH_BACKEND=paradedb\|postgres_fts\|opensearch` 工厂 + `cmd/migrate` 后端感知过滤已通过原生 `pgvector:pg17` 空库实测；Go S3 已支持 AWS/GCP/Azure 云工作负载身份（IRSA/WI）；Python SDK 补齐 PEP 517 + `py.typed` 具备 PyPI 打包条件，TS SDK 补齐 Node 20.0 兼容；**全部 5 个 OCI 镜像与 `ci.yml`/`release.yml` 已支持 `linux/amd64,linux/arm64` 双架构构建、按架构 Trivy 扫描与多架构 OCI Index Cosign 签名**。<br>⚠️ 仅支持 OpenAI/Ollama 协议（缺 Anthropic/Bedrock/Vertex/Azure，Rerank 不兼容 TEI/Cohere/Jina/vLLM，且 `newRoutingReranker` 默认配置静默失效）；向量库 100% 硬编码 pgvector `halfvec`；无 HSM/PKCS#11/SDF 硬件密码机接口；DLP 无 NER/词典插件口；Preset 行业包 5 大配置段未运行时生效；MCP `Backend` 18/22 方法返回 `any`；SDK 仅覆盖 ~10% API；Web 未白标化。 |
| **5. 代码健壮性 (Robustness)** | 5.8 / 10 | 8.2 / 10 | 6.5 / 10 | **8.5 / 10** | ✅ **8 项 P0 + 12 项核心高危 P1 全部闭环并经 `-race` 与真 PG17 实测验证**：Worker 双池 `NOBYPASSRLS`、零停机重解析、Legal Hold 全路径门禁、Go S3 Workload Identity、DocReader 线程池防死锁 + `/healthz`/`/readyz` 卡死感知、TableHouse 沙箱 DoS/OOM、OpenAI `/v1` 流式校验缓冲 + 双端 SDK 撤销/重连/字节流 SSE、`tenantdb/inject.go` `OR` 优先级与显式租户校验 + Confluence 祖先继承 ACL。<br>✅ **阶段 2A 新增闭环**：`vector/search.go` 标签去重/pgvector `0.7.x` `SAVEPOINT` 降级/修正回退条件与错误日志、`postgres_fts` 独立 2 字中文词有界回退召回、`pipeline.Runtime` `StartFenced`/`FailAndFinish` 事务内 `lease_owner` 围栏、`modelregistry` Redis Lua 原子预算预占 + 无定价告警、`auditchain.go` `RLock` + PG `SAVEPOINT` 防 `25P02`、`legalhold` 多密钥轮换验签 + eDiscovery ZIP `512MiB` 累计字节上限、`identity` SCIM 组改名解绑旧部门、`accessreview` 部门（含祖先路径）/SCIM 组目录 ACL 禁自审批、`edgeproxy` 故障立即回收空闲连接、`ingestion` 删标签与重复上传补全 OpenSearch 同步、`TableQA` `GROUP BY` 去除伪造 `!row:N` 引用、Helm `secrets.create=true` `post-install` 迁移与 `databaseMaxOpenConns=8` 匹配 300 连接上限。<br>⚠️ 仍余项：默认交付栈零 AGPL 镜像切换、诚实评测 `realistic` 28.6% 注入误报治理与 `B7a-3` 真实扫描件实测、`authz` 大租户性能改造（阶段 3）。 |
| **6. 市场竞争力 (Competitiveness)** | 6.2 / 10 | 7.8 / 10 | 7.1 / 10 | **7.7 / 10**<br>*(ISV/OEM 细分 **8.4**)* | ✅ 在 10+ 主流开源 RAG 项目中，**几乎是唯一将“强监管治理（76 表真机实证 FORCE RLS + 三层 ACL + 强制引用拒答 + 国密 + 防篡改哈希链审计 + PROV-O + 法律保留 + 列式表引擎 + `linux/arm64` 信创双架构交付）”作为一等架构原语的 MIT 项目**；P0 与主要运行态高危 P1 均已清除。<br>⚠️ **2026 下半年竞品格局剧变**（**RAGFlow v1.x 已完成 Go 后端重写+单进程 Apache-2.0**、**WeKnora MIT** 快速补齐企业能力）；本项目仍面临 1★ 信任赤字、Quickstart 需本地编译、诚实评测集 `realistic` 尚未过门、`B7a-3` 零实测、默认交付镜像仍残留 `paradedb`/`pgsty/minio`、缺 HSM/OFD/白标化等商业化硬门槛。 |

> **核心架构定性结论**：`rag-platform` 是一套**安全治理理念极其超前、防御纵深远超同类开源项目的企业级知识引擎底座**，已具备向强监管行业 ISV/SI 交付白标知识内核的稀缺基因。完成阶段 1 修复后，当前代码状态已正式从“高危 P0 排雷期”迈入 **“P0 清零 · RC 质量收口与商业化过门期”**。下一阶段核心纪律不变：**严禁横向堆新功能**，集中火力攻克阶段 2 的 **默认零 AGPL 镜像栈、剩余高危 P1、诚实评测集过门与 ARM64 多架构构建**，再推进阶段 3 的架构减法与白标 OEM 定型。

---

## 二、维度一：代码实现耦合度分析（Coupling — `6.6 / 10`）

### 2.1 显著架构优势（已验证落地）
- **核心端口依赖倒置已闭环**：`e8c7c2d` 抽离 [internal/contracts/authzscope/scope.go](../../internal/contracts/authzscope/scope.go) 后，移除了 `internal/contracts/ports -> internal/authz` 的最后一条特赦规则，`RuleContractsNoDomain`（[deps.go](../../internal/archtest/deps.go#L81-L87)）现实现零豁免锁死，底层搜索/向量/存储适配器不再传递耦合领域包。
- **自动化架构与租户防线**：拥有 `cmd/checkdeps`、`cmd/checktenancy` 与 [internal/archtest](../../internal/archtest/) 静态 AST 检查，72 张租户模型与 `tenantdb.TenantTables()` + 4 张子表保持 100% 映射一致，在开源 Go RAG 项目中极为罕见。
- **局部高内聚样板**：`internal/dlp`（仅访问 `DLPPolicy`/`KnowledgeBase`/`AuditLog`，0 原生 SQL）、`internal/transport/mcpserver`（零 DB 依赖，使 `cmd/mcp` 保持轻量）、`internal/platform/storage` 端口接口边界清晰。

### 2.2 量化耦合热点与架构盲区（核心劣势）

#### 1. Go 包扇入/扇出与 ORM 渗透度量
| 耦合指标 | 实测值 | 核心热点包（`6aa09c1` 实测） |
| :--- | :---: | :--- |
| **直接导入 `gorm.io/gorm` 的包** | **42 个** | 覆盖 25 个领域包 + 4 个 `cmd/` + 13 个平台包，数据访问逻辑直接内联在领域服务中 |
| **直接导入 `persistence/models` 的包** | **37 个** | 含 `internal/transport/views`（8 个文件）与 `cmd/worker`，ORM 结构体横穿表现层 |
| **最高扇出（Efferent Coupling `Ce`）** | `54` | `internal/app` (54)、`internal/httpapi` (36)、`internal/transport/views` (27)、`internal/knowledgeprojection` (25)、`internal/ingestion` (23)、`cmd/worker` (19)、`internal/conversation` (17) |
| **最高扇入（Afferent Coupling `Ca`）** | `39` | `tenantdb` (39)、`persistence/models` (37)、`apperror` (37)、`authz` (23)、`status` (15) |

#### 2. 隐藏的“数据库表级跨域耦合”完全绕过 `archtest/deps.go`
虽然 Go import 图受到约束，但因为所有领域包均直接导入 `persistence/models` 与 `*gorm.DB`，**多个领域通过直接读写他域 PostgreSQL 表形成了事实上的强耦合**：

| 领域包 | 跨界访问的外部域数据表 | 直接写入 / 越权绕过服务层情况 |
| :--- | :--- | :--- |
| **`internal/provenance`** | 直读 **14 张外部表**（`AuditLog`、`Chunk*`、`ConnectorItem`、`Conversation`、`Document*`、`EvidencePackage`、`KnowledgeBase`、`Message*`、`PipelineRun`/`StageRun`、`TableAsset`） | 只读（但上游任一表结构变更均会牵连） |
| **`internal/accessreview`** | 直读 **10 张外部表** | **直接修改 5 张外部表**（[revocation.go](../../internal/accessreview/revocation.go#L122-L180)：`knowledge_base_members`、`knowledge_bases`、`folder_acl_entries`、`api_keys`、`scim_tokens`），绕过 `identity` 与 `knowledgebase` 领域服务 |
| **`internal/ingestion`** | [inspector.go](../../internal/ingestion/inspector.go#L100-L207) 直查 `projection_runs`、`projection_stage_runs`、`sync_runs`、`answer_jobs`、`memberships`；[reconcile.go](../../internal/ingestion/reconcile.go#L174-L212) 联表 `projection_*`；[worker_embed.go](../../internal/ingestion/worker_embed.go#L45-L50) 硬编码 `embedding_migrations` 状态集 | 与 4 个平级域共享可变状态表与内部枚举 |
| **`internal/datasource`** | [worker.go](../../internal/datasource/worker.go#L154-L159) 直改 `knowledge_bases.acl_version`；[acl_mapping.go](../../internal/datasource/acl_mapping.go#L539-L619) 直读 `departments`/`scim_groups`/`memberships`/`users` 并直写 `folder_acl_entries`/`document_source_acls` | **事务耦合外网 I/O**：[worker.go](../../internal/datasource/worker.go#L785-L812) 在 `tenantdb.InTx` 内调用 `ingestion.TombstoneExternal`，事务未提交即执行 OpenSearch 删除，回滚将导致索引脑裂 |
| **`internal/identity`** | 直删 `folder_acl_entries` 与 `document_source_acls`（[departments.go](../../internal/identity/departments.go#L417-L430)、[departments_sync.go](../../internal/identity/departments_sync.go#L101-L130)） | 跨域清理未下沉至统一 ACL 端口 |

#### 3. `internal/archtest/deps.go` 与 `tenancy.go` 仍存 5 处门禁盲区
1. **`internal/transport/*` 完全脱离门禁**（[deps.go](../../internal/archtest/deps.go#L75-L114)）：`RuleTransportModels` 仅检查 `internal/httpapi`，放任 [internal/transport/views](../../internal/transport/views/) 在 8 个文件中直引 `persistence/models` 并被 `httpapi` 传递依赖。
2. **公开契约包反向依赖 `internal/`**（[deps.go](../../internal/archtest/deps.go#L77-L80)）：`RuleContractIsolation` 漏检 `contracts/tasks`，导致公共包 [contracts/tasks/tasks.go](../../contracts/tasks/tasks.go#L11) 导入了 `internal/contracts/evidence`，破坏 Go 的 `internal` 封装语义。
3. **遗留豁免与配置倒灌**：`internal/knowledgebase` 仍保留导入 `internal/config` 的特赦（[deps.go](../../internal/archtest/deps.go#L89-L91)，仅用于 [configuration.go](../../internal/knowledgebase/configuration.go#L13) 做只读配置投影）；`internal/config` 本身无规则约束，导致 [internal/config/retrieval.go](../../internal/config/retrieval.go#L11) 反向导入领域包 `internal/retrieval` 及 6 个平台包。
4. **`RuleDomainAdapter` 仅覆盖 5/29 平台包**（[deps.go](../../internal/archtest/deps.go#L34-L40)）：仅拦截 `llm`/`vector`/`docreader`/`storage`/`queue`，且 `contracts/authzscope/scope.go:86-142` 仍把原始 GORM/PG SQL 片段放进了无 DB 契约包。
5. **静态租户门禁假阴性（[tenancy.go](../../internal/archtest/tenancy.go#L502-L854)、[gorm_tenancy.go](../../internal/archtest/gorm_tenancy.go#L101-L403)）**：动态拼接 SQL 静默跳过；`fmt.Sprintf` 不检 `Args[1:]`；多表联查只要任意一处出现 `tenant_id` 即放行整条查询中的所有租户表；拆分为变量的 GORM 链与隐式目标 `db.Find(&docs)` 不可见；`pointKeyPredicate`/`compositeHasID` 允许按主键 `id = ?` 跳过 `tenant_id` 校验（削弱 IDOR 纵深防御）。

#### 4. 上帝组合根、冻结模块纠缠与基础设施耦合
- **`internal/app` 全局状态与循环组装**：[application.go](../../internal/app/application.go#L62-L111)（966 行）`Application` 含 36 个导出字段、`infraDeps` 含 31 个字段，需通过 **15+ 次后置 `Set*` 回调**拆解循环依赖，并在 `Open()` 中改写 **5 个进程级全局单例**（`tenantdb.ConfigureRLSMode`、`cryptoagile.SetDefaultProfile`、`persistence.ConfigureAuditChainSignerWithOptions`、`egress.SetDefaultGuard`、`datasource.LoadExternalPlugins`），阻碍进程内并发多配置测试。
- **已冻结 `knowledgeprojection` 仍深度绑定核心运行时**：虽然 Owner Decision #2 已将其冻结为默认关闭，但它仍被 **17 个非投影 Go 文件**直接导入，在 `httpapi` 以具体指针 `*knowledgeprojection.Service` 暴露（[deps.go](../../internal/httpapi/deps.go#L16)），且 `cmd/worker` 仍**无条件启动** 1 个 500ms 轮询的 `OutboxPublisher`（[cmd/worker/main.go](../../cmd/worker/main.go#L188)）、订阅 `QueueProjection`、每个维护周期空跑 4 轮 PG 查询，且每篇文档向量化仍在写入完整 `EvidencePackage` JSON 行（[worker_embed.go](../../internal/ingestion/worker_embed.go#L195-L210)）。
- **TableQA 逻辑三处割裂**：意图信号与同义词在 `internal/tableqa/`，实际 DuckDB SQL 合成与执行却留在 [internal/ingestion/table_ask_columnar.go](../../internal/ingestion/table_ask_columnar.go)，而 `internal/conversation/answer.go` 又直接导入 `internal/tableqa`。
- **交付层仍耦合 AGPL 镜像**：[docker-compose.yml](../../deploy/docker-compose/docker-compose.yml#L7)、[ha.compose.yml](../../deploy/docker-compose/ha.compose.yml#L80) 与 [values.yaml](../../deploy/helm/rag-platform/values.yaml#L90) 默认仍指向 `paradedb/paradedb:v0.22.6-pg17`（AGPL-3.0，且主备切换需整库 `REINDEX` BM25）、`pgsty/minio`（AGPL-3.0 + `mc` 硬编码在健康检查与 `m13_object_storage_*.sh`）以及 `observability.compose.yml` 中的 `grafana`（AGPL-3.0）。

---

## 三、维度二：系统与代码复杂度分析（Complexity — `5.8 / 10`）

### 3.1 优势
- **文档与规范化意识高**：`DESIGN.md`、`docs/`、`configschema` 单一参数目录、`internal/status` 状态说明文档让团队有迹可循。
- **前端依赖分层较克制**：`web/src/components` 对 `features` 保持零反向依赖；`web/src/i18n.ts` 已实现按语言动态分片加载且 `zh-CN` / `en-US` 保持 **2,113 个 Key 100% 对齐**；`8cbeb86` 将 Admin/Ops 页签改为懒加载并线性化了 `MarkdownAnswer`。

### 3.2 高复杂度热点（量化清单）

#### 1. 巨石包与超千行核心文件（`6aa09c1` 实测）
全库存在 **91+ 个超 120 行生产函数**（最长为 [provo_jsonld.go](../../internal/provenance/provo_jsonld.go#L72) `buildAnswerGraphNodes` 413 行、[auth.go](../../internal/httpapi/auth.go#L25) `registerAuthRoutes` 390 行、[answer.go](../../internal/conversation/answer.go) `execute` 346+ 行、[retrieval/service.go](../../internal/retrieval/service.go#L182) `Retrieve` 304+ 行），以及一批高认知负荷巨石模块：

| 模块 / 文件 | 生产行数 (`6aa09c1`) | 混杂职责与维护风险 |
| :--- | :---: | :--- |
| **`internal/ingestion/`**（45 文件） | **15,783+** | 上帝包：`Service` 25 字段、`PipelineWorker` 21 字段，混杂 6 个限界上下文（4 阶段流水线、文档生命周期/版本/清理、TableQA 列式查询 2.3k 行、目录与标签 CRUD、OCR 审校台、分片上传会话 + 跨领域 `inspector.go`） |
| **`internal/knowledgeprojection/`**（含 `wiki`/`relation` + 配套包） | **8,451 生产 / 15,696 总行** | **占全库 Go 生产行 6.6%、OpenAPI 9.4%（1,264 行）、`models/` 22.4%（5 文件）、15 个迁移文件**，却默认关闭 |
| [contracts/httpapi/types.go](../../contracts/httpapi/types.go) | **2,426** | 351 个 HTTP 线协议结构体集中堆砌，且 `snake_case` 与 `camelCase` 混用 |
| [internal/platform/docreader/external_parser.go](../../internal/platform/docreader/external_parser.go) | **2,232** | 混杂 HTTP 传输、SSRF、3 家解析器协议适配、HTML/MD 表格解析、Tablehouse `SheetMeta` 合成（新增第 4 家需改 5 处 `switch`） |
| [internal/modelregistry/budgets.go](../../internal/modelregistry/budgets.go) | **1,593** | 预算 CRUD、Redis+DB 预占记账、聚合统计、告警分发、成本计算混于单文件 |
| [services/tablehouse/main.py](../../services/tablehouse/main.py) | **1,413** | FastAPI、鉴权、S3 Parquet 物化、DuckDB 生命周期、AST 沙箱、结构化查询引擎全塞单文件 |
| [internal/datasource/acl_mapping.go](../../internal/datasource/acl_mapping.go) & [worker.go](../../internal/datasource/worker.go) | **1,383 / 1,064** | 同步循环、游标、租约、ACL 解析、墓碑对账、法律保留、审计混杂 |
| [internal/conversation/answer.go](../../internal/conversation/answer.go) | **1,298** | 预检、配额、Query DLP、工具/流式分支、Output DLP、引用校验与 ACL 复核、原子持久化、标题生成全耦合 |
| [internal/httpapi/mcp_remote_*.go](../../internal/httpapi/mcp_remote_transport.go)（3 文件） | **1,624** | 依赖 `mcpRequestMetaStore` + 合成 nonce 头 + 2 个自定义 `ResponseWriter` 包装器绕行 `go-sdk/mcp` 会话上下文 |
| [internal/platform/search/opensearch.go](../../internal/platform/search/opensearch.go) & [retrieval/service.go](../../internal/retrieval/service.go) | **1,096 / 1,082** | OpenSearch 传输/DDL/双索引/ACL 批处理一体；检索服务融合 10+ 阶段 |
| [cmd/migrate/main.go](../../cmd/migrate/main.go) | **1,047** | 内嵌 490 行手写 PostgreSQL 词法/语句切分/PGSearch 过滤器 |
| 前端巨石组件：[DocumentPage.tsx](../../web/src/pages/DocumentPage.tsx) / [KbDocumentsTab.tsx](../../web/src/features/documents/KbDocumentsTab.tsx) / [LegalHoldsTab.tsx](../../web/src/features/admin/LegalHoldsTab.tsx) / [ComplianceHardeningTab.tsx](../../web/src/features/admin/ComplianceHardeningTab.tsx) | **522–754** | `LegalHoldsTab` 单个组件含 **24 个 `useState`** 混装 3 个域（法律保留/留存/eDiscovery）；`ComplianceHardeningTab` 含 19 个 `useState`；`KbDocumentsTab` 含 18 个 `useState` + 6 个弹窗 |

#### 2. 配置、状态机与运维面的系统性复杂度
- **配置面过载与校验不对称**：`.env.example` 达 **298 个唯一键**（826 行）；`internal/config` 含 **19 个结构体 / 286 字段 / 251 环境变量**；Helm `values.yaml` 717 行 / ~506 项标量配置，模板仅透传 **201 项**（仍有 98 个活跃 `.env` 变量只能走 `extraEnv`）；且 `config.Validate(component)` 按组件分叉导致漏检（`api` 漏 `Chunk.Validate`、`worker` 漏 `Retrieval`/`Rerank`、`migrate` 漏 `Search.Validate`）。
- **9 + 3 套重叠的异步可靠性状态机**：[internal/status/status.go](../../internal/status/status.go#L94-L108) 公开列出 **9 套独立重试/租约机制**（`asynq_retry`、`inbox_lease`、`outbox_attempts`、`stage_attempts`、`reconcile`、`stale_expiry`、`projection_retry`、`sync_retry`、`answer_lease`），且 `Transitions` 表仅作文档/测试、未在运行时强制；除此之外 `datasource/worker.go`、`ingestion/uploads_complete.go`、`embeddingmigration/service.go` 另行实现了 **3 套私有租约/对账机制**。运维排障成本极高。
- **二进制与脚本蔓延**：12 个 `cmd/` 二进制（含 5 个独立初始化配置/DB 的运维 CLI：`migrate`/`seed`/`adminctl`/`embedctl`/`preset`）；`scripts/` 累计 **109 个脚本文件（31,374 行）**（69 活跃 / 17.6k 行 + 39 归档 / 13.6k 行），`Makefile` 476 行中仍有 ~37 个目标指向 `scripts/archive/acceptance/`。

---

## 四、维度三：冗余度分析（Redundancy — `5.6 → 5.7 / 10`）

> **评估原则**：严格区分 **（A）有意识的纵深防御/容错架构冗余（加分项）** 与 **（B）浪费型代码/契约/配置重复（扣分项）**。

### 4.1 健康防御型架构冗余（值得保留）
1. **4 层多租户纵深隔离**：应用层 RBAC/目录/源文档 ACL + `tenantdb` Scoped 拦截 + PostgreSQL 76 表 `ENABLE+FORCE RLS` + CI `checktenancy` 静态 AST 门禁。
2. **多通道检索与优雅降级**：向量 + 可插拔全文并行召回（单通道失败/panic 降级不阻断查询）、Rerank 熔断降级至 RRF、外接 MinerU/Docling 失败自动回退本地 DocReader、离线 OCR `RapidOCR -> Tesseract 5` 超时预留 30% 自动回退、限流器 Redis 故障降级本地内存。
3. **模型与异步容错冗余**：KB 级 Chat / OCR 最多 5 级回退链（流式吐字节后禁止中途切模型防拼接污染）；Transactional Outbox（`SKIP LOCKED`）+ 带心跳 `TaskInbox` 租约 + 周期 `Reconcile`；Valkey Sentinel 与 Helm HPA/PDB。
- **但仍存在 5 处可用性单点（SPOF）**：① `ha.compose.yml` 中 `docreader`、`tablehouse`、`api-lb`、`s3-lb` 均为单容器且无自动 PG 选主；② 无 PostgreSQL 只读副本读写分离路由（重向量/全文查询全压主库）；③ Embedding 与 Rerank 无多上游回退链；④ 熔断器为进程内状态（8 Pod HPA 下各副本独立打爆故障上游）；⑤ Helm `bundledDependencies` 硬编码 `replicas: 1` 且使用 `emptyDir` 非持久化存储。

### 4.2 浪费型工程冗余（主要失分点）

| 冗余类别 | 实测规模与精确落点 | 工程危害 |
| :--- | :--- | :--- |
| **1. 6–7 层 DTO 与契约镜像税** | `models/`（1,714L / 79 结构体）→ 领域结构体（262 个）→ `transport/views/`（**3,667L / 216 映射函数**）→ `contracts/httpapi/`（**4,175L / 351 结构体**）→ `openapi.yaml`（13,468L）→ **`web/src/api/generated.ts` 与 `sdk/typescript/src/generated.ts` 两份逐字节完全相同的 `12,913` 行文件（共 `25,826` 行重复）** + `web/src/api/types.ts`（656L）与 `datasource/types.ts`（480L）手工封装 | 新增 1 个接口需改动 **7–9 个文件**；`RetrievalParams` 被独立声明并拷贝 **4 份**；`web` 与 TS SDK 靠 `Makefile` `cp` + `cmp -s` 勉强同步 |
| **2. 生产代码 65 处 `Migrator().HasTable()` + 7 套自建表缓存** | 56 个非测试代码行（**54 处未缓存热路径调用** + 11 处分散在 7 套互不复用的自建缓存中），重灾区：`internal/identity`（21 处，含每次 OIDC/LDAP 登录路径）、`internal/ingestion`（16 处）、`internal/knowledgebase`（6 处）、`internal/authz`（4 处） | 仅为迁就 SQLite 单测缺失表结构，却让生产 PostgreSQL 热事务频繁查 `information_schema`（注：阶段 1 已先修复 [inboxlease/lease.go](../../internal/platform/persistence/inboxlease/lease.go) 的负缓存陷阱，其余 65 处探针留待阶段 3 清理） |
| **3. 跨包机制复制粘贴** | ① [dlp/invalidation.go](../../internal/dlp/invalidation.go)（280L）与 [compliance/invalidation.go](../../internal/compliance/invalidation.go)（280L）**98% 逐行复制**，加 `authz`/`ratelimit`/`cancel_pubsub` 共 **5 处重复 Redis Sentinel 客户端**；<br>② **4 处 SSRF IP 阻断**（`egress.go`、`external_parser.go`、`datasource/fetch.go`、`common.py`，且长期存在规则漂移）；<br>③ **4 套 SSE 解析器**（`web/client.ts`、TS SDK 原生与 OpenAI 2 套、Python SDK Sync/Async）语义互异；<br>④ **Python SDK `client.py` (771L) 与 `async_client.py` (613L)** 100% 手工镜像 30 个方法；<br>⑤ **4 个检索 SQL 适配器**重复可见性/标签 SQL 模板 + 2 套 HNSW 索引管理（`vector/index.go` vs `variants.go`）+ 2 份 `SortCandidates` + 2 套 PG SQL 词法器（`tenancy.go` vs `migrate/main.go`）+ 3 个 500ms 轮询 `outbox_events` 协程 | 同一类漏洞需多处修补且极易漏修（本次就发现 `vector/search.go` 漏去重 `TagIDs`、`common.py` 漏 DNS IP 固定、Python SDK 与 Web SSE 行为分叉） |
| **4. 5 处配置重复与真实默认值漂移** | `.env.example` / `config.yaml` / `configschema` / `general-enterprise-1.0.0.json` / Helm `values.yaml` 五处并存；**已核实默认值漂移**：`vector_ef_search`（0 vs 40）、`context_token_limit`（3000 vs 4000）、`adjacent_expansion`（1/2 vs 0/0）、切分 `size/overlap/min_size`（900/120/0 vs 800/80/40）、**甚至 [internal/app/chunking.go](../../internal/app/chunking.go#L29-L44) 默认 `NewRuneChunker` 而 [cmd/worker/main.go](../../cmd/worker/main.go#L290-L310) 默认 `NewTokenAwareChunker`**；`CHUNK_STRATEGY` 缺失于 `.env.example`；Nginx CSP/SSE 配置复制 4 份；Compose 与 Helm 25 条告警靠 424 行脚本同步 | 线上行为因启动路径或预设来源不同产生不可预期偏差 |
| **5. 前端与运维脚本样板膨胀** | `web/` 中 [useApiMutation.ts](../../web/src/api/useApiMutation.ts) 仅被 **5/43 个文件**采纳，其余 38 个文件手写 **75 处** `try/catch` + `message.error` 样板；**63 个 `.sh` 脚本零共享公共库**（前版“已抽公共 Shell 库”与实测不符：`fail()` 复制 36 份、`step()` 34 份、`psql_*` 22 份、`docker compose` 48 份）；`migrations/0001` 与 `0002` 重复建 `platform_index_probe` | 大幅推高 UI 与运维脚本维护成本 |

---

## 五、维度四：扩展性分析（Extensibility — `7.0 → 7.2 / 10`）

### 5.1 核心突破（优势）
1. **零 AGPL 全文检索代码层 + 迁移过滤闭环**：`SEARCH_BACKEND=paradedb|postgres_fts|opensearch` 统一工厂（[factory.go](../../internal/platform/search/factory.go)）配合 `6aa09c1` 新增的 `cmd/migrate` 后端感知语句过滤，初步打通了标准 PG/RDS/openGauss/KingbaseES 与 OpenSearch 路径。
2. **外部重排解析路由与安全沙箱**：`ParserRouter` 支持热切外接 MinerU / Docling / `generic_layout` 并自动回退本地 17 种格式解析器（含 WPS `.wps/.et/.dps` 与隔离 Warm Subprocess OCR）。
3. **标准 Headless 协议初具雏形**：提供 OpenAI `/v1` 门面（`6aa09c1` 补齐多轮历史/System DLP/心跳/`content_filter`）、21 工具统一 MCP（stdio + Streamable HTTP + SSE，含 `confirm=true` 写门禁与按 Key 工具白名单）、`connector-plugin/v2`（HMAC + 游标 + 墓碑 + 熔断）以及 TS/Python SDK。

### 5.2 限制商业化与生态扩张的 8 大扩展瓶颈

| 扩展面 | 现状瓶颈（经代码核验） | 商业/工程影响 |
| :--- | :--- | :--- |
| **1. 模型与 Rerank 协议单一** | [providers.go](../../internal/modelregistry/providers.go#L25-L33) 仅支持 `openai_compatible`/`ollama`（二者皆走 OpenAI JSON）；**无原生 Anthropic Messages、AWS Bedrock、Vertex AI、Azure OpenAI**（`normalizeEndpoint` 甚至拒绝 `?api-version=` 参数）；[rerank/remote.go](../../internal/platform/rerank/remote.go#L113-L119) 硬编码 `documents: [{"text":...}]`，**不兼容 TEI / Cohere v2 / Jina / vLLM / SiliconFlow / DashScope**；且 [routing.go](../../internal/app/routing.go#L314) 在部署默认 `RERANK_SOURCE=none\|lexical` 时静默禁用租户 Rerank 路由；部署 `OCR_VISION_MODEL` 未透传 `SupportsVision` | 客户接入主流云模型或开源 Reranker 必须额外部署 LiteLLM/One-API 代理层 |
| **2. 向量库与搜索后端不对称** | 向量召回 100% 硬编码 pgvector `halfvec`（无 Qdrant/Milvus/OpenSearch k-NN 工厂，`ports` 泄露 SQL 与 pgvector 参数）；全文三后端存在**分数标度错配**（`postgres_fts` 0..1 vs 无界 BM25 致共用 `keyword_threshold` 失效）与**字段不对称**（OpenSearch 搜 `heading_path^1.5`，PG 后端仅搜 `content`）；`RelationStore.Graph` 全量加载进 Go 内存，阻断原生图库下推 | 千万级向量扩容与切换零 AGPL 检索后端时召回质量与阈值难以平滑迁移 |
| **3. 密码机与医疗 DLP 缺插件口** | [cryptoagile/sm2.go](../../internal/platform/cryptoagile/sm2.go#L20-L25) `SM2Signer` 是持有内存私钥的**具体结构体而非接口**，无 GM/T 0018 SDF / PKCS#11 / KMIP 抽象；[kms.go](../../internal/platform/secrets/kms.go#L61-L172) 封闭 `switch` 且不支持跨 KMS 平滑迁移；[dlp/dlp.go](../../internal/dlp/dlp.go#L106) 仅 RE2 正则（6 条中国金融内置规则 + ≤32 自定义正则），无词典/上下文窗口/NER `Detector` 接口 | **卡死金融/政务密评三级（私钥不出硬件）**与**医疗 HIPAA/PHI 实体脱敏** |
| **4. Preset 行业包停留在纸面** | [presets/preset.go](../../internal/presets/preset.go#L62-L66) 硬编码 3 行业（`general/finance/healthcare`），仅内置 1 个通用包；`Terminology`、`Permissions`、`Masking`、`Compliance`、`Evaluation` 五大字段均是未校验结构的 `json.RawMessage`，**运行时从未注入 DLP / TableQA 同义词 / ACL / 合规校验** | 所谓“行业差异是数据而非分支”目前仅覆盖基础检索/切分参数 |
| **5. MCP 与 SDK 扩展摩擦大** | [mcpserver/server.go](../../internal/transport/mcpserver/server.go#L126-L150) 22 方法胖接口中 **18 个返回 `any`**（被迫多处 JSON 往返强转）、新增 1 工具改 5 文件、工具表封闭且 `ListChanged: false`；TS/Python SDK 仅覆盖 **23–24 / 232（~10%）** OpenAPI 操作（全量治理/连接器/模型/目录 ACL/迁移/法律保留均缺失），Python SDK 全返裸 `dict`，无 Go SDK（注：阶段 1 已补齐 Python SDK `[build-system]`/`py.typed` 解除 PyPI 打包阻塞） | ISV 二次集成治理控制面仍需手写大量裸 HTTP 客户端 |
| **6. 解析与 TableQA 格式局限** | 无音频/视频/ASR、**无中国政务刚需 `.ofd`**、无邮件 `.eml/.msg`（金融审计刚需）、无 `.doc/.xls/.ppt`/`.epub`/`.zip`；`ParserRouter` 仅全局单实例且无动态插件机制；`tablehouse` 仅支持单 Sheet 视图 `t`（不支持跨表 JOIN）且所有 Parquet 列按 `pa.string()` 存储；`tableqa` 仅硬编码 17 组双语同义词，`ClassifyWithFallback` 从未接 LLM | 政务/金融真实语料与复杂财务多表分析受限 |
| **7. 连接器仅拉取且参考插件为 Demo** | `connector-plugin/v2` 仅启动时加载（上限 32）、仅 HTTP Pull（无 Webhook/CDC 推送、无 OAuth2 刷新/mTLS）、`/v2/schema` 生产未使用；4 个参考插件全量重爬假分页、无 401/429 处理、掩盖上游 4xx 为 500、静默回落假 Demo 数据 | 距离 Onyx/WeKnora 开箱即用企业同步仍有显著工程鸿沟 |
| **8. 交付与白标 OEM 能力不足** | `.github/workflows/release.yml` 全部 5 个 OCI 容器镜像**仅构建 `linux/amd64`（缺 `linux/arm64`）**；Web UI 硬编码品牌名/绿标/38 处散落十六进制色值/个人仓库 URL（`hzc19970630`）/根路径跳转 `/login` 与静态 `X-Frame-Options: DENY`，无法子路径或 iframe 白标嵌入 | **直接阻断鲲鹏/飞腾/Graviton ARM64 集群**与 ISV 白标 OEM 嵌入 |

---

## 六、维度五：代码健壮性与安全可靠性深度审计（Robustness — `6.5 → 8.1 / 10`）

### 6.1 客观肯定：`e8c7c2d..6aa09c1` 已实质性关闭的高危项
本轮深度审计验证了最新主线（`6aa09c1`）确已扎实闭环了一大批此前高危缺陷：
- **多租户与安全加固**：`tenantdb/scope.go` & `tx.go` 现已拒绝活跃事务内嵌套切换租户（`ErrTenantScopeMismatch`）；`0066` 阻塞 `rag_app` 滥用 `app.audit_retention_purge` 与删除/截断 `audit_chain_heads`/`audit_chain_checkpoints`；OIDC 接入 `egress.Guard` 并补齐 `nbf`/`azp`/JWKS 限流；LDAP 升级 RFC 2696 分页；`egress.go` 封堵 IPv6 映射/NAT64/6to4/Teredo/代理劫持与跨域重定向头泄露；`cmd/adminctl` 补齐国密审计初始化。
- **沙箱与运行可靠性**：`cmd/migrate` 支持 `SEARCH_BACKEND` 感知过滤 `pg_search`（解除原生 PG 启动硬阻塞）；`docreader` 升级 Warm Worker Pool + `RLIMIT_AS=4096MB`/`RLIMIT_CPU=600s`/`RLIMIT_FSIZE=64MB` + WPS `on_demand=True`；`tablehouse` 升级 `SQL_ALLOWED_FUNCS` 白名单 + `lock_configuration=true`；`conversation` 异步持久化收口为原子 `withOwnedLeaseTx`；`embeddingmigration` 补齐 `MarkFailed` 与分批删除；`OpenSearch` 补齐 `AllowedDocumentIDsFunc`/Wiki 写入接线；Helm 补齐 `docreader` 无头 Service + `round_robin` gRPC LB、`tablehouse` `/readyz`、`remoteStateless=true` 默认与生产 `podAntiAffinity`；Web 补齐卸载取消、懒加载页签、登录 401 防重放（`AUTH_NO_REFRESH_PATHS`）与线性化 `MarkdownAnswer`。

### 6.2 `HEAD 6aa09c1` 审计发现的 8 项 P0 级阻断缺陷（阶段 1 已全部修复并实测闭环）

| # | 状态 | 所属子系统 | 精确代码落点 | 原缺陷机理与阶段 1 修复验证结果 |
| :---: | :---: | :--- | :--- | :--- |
| **P0-1** | **✅ 已修复** | **Worker 全量 `BYPASSRLS`** | [application.go](../../internal/app/application.go)、[cmd/worker/main.go](../../cmd/worker/main.go)、[handlers.go](../../cmd/worker/handlers.go)、[inboxlease/lease.go](../../internal/platform/persistence/inboxlease/lease.go)、[pipeline/runtime.go](../../internal/pipeline/runtime.go) | **原缺陷**：`RoleWorker` 全量切向 `BYPASSRLS` 且不挂 `InstallRequestTxCallbacks`，异步租户任务失守 RLS。<br>**已修复**：`openDatabases` 为 `RoleWorker` 与 `RoleAPI` 同步建立受限 `rag_app`（`VerifyRuntimeRole` + `InstallRequestTxCallbacks`）与有界 `rag_maintenance` 双连接池，将 11 个跨租户服务精确接入 `MaintenanceDB`，仅将 Outbox/清理器留在维护池；补齐 `handlers.go` 错误钩子 `tenantdb.WithTenant`、`inboxlease`/`pipeline.Runtime` 及 `ingestion`/`toolruntime`/`retrieval`/`modelregistry`/`knowledgeprojection` 的 `tenantdb.InTx` 读写路径。 |
| **P0-2** | **✅ 已修复** | **零停机重解析实质黑洞** | [lifecycle_history.go](../../internal/ingestion/lifecycle_history.go)、[lifecycle_recovery.go](../../internal/ingestion/lifecycle_recovery.go)、[service_version.go](../../internal/ingestion/service_version.go)、[worker_embed.go](../../internal/ingestion/worker_embed.go)、[worker_state.go](../../internal/ingestion/worker_state.go)、[reparse_test.go](../../internal/ingestion/reparse_test.go) | **原缺陷**：`reparseVersion`/重建表/新版上传在解析前即作废旧版与分块并改写 `latest_version_id`，造成检索黑洞与失败后永久不可查。<br>**已修复**：候选版本在后台完成解析/切分/嵌入时保持线上 `EVIDENCE_READY` 旧版本、分块、`EvidencePackage` 与 `latest_version_id` 零中断；`StageIndex` 事务内原子切换 `latest_version_id` 并淘汰旧版；候选失败时旧版继续可检索（已由 `reparse_test.go` 端到端验证）。 |
| **P0-3** | **✅ 已修复** | **法律保留（Legal Hold）多路径绕过** | [application.go](../../internal/app/application.go)、[cmd/worker/main.go](../../cmd/worker/main.go)、[lifecycle_history.go](../../internal/ingestion/lifecycle_history.go)、[chunk_revisions.go](../../internal/ingestion/chunk_revisions.go)、[audit_store.go](../../internal/authz/audit_store.go)、[legal_hold_test.go](../../internal/ingestion/legal_hold_test.go) | **原缺陷**：Worker 持有未包裹 `GuardedObjectStore` 的原始对象存储；`RebuildTables`/`EditChunk`/`ActivateChunkRevision`/`Reparse`/`ActivateVersion` 及 `PurgeAuditLogs` 绕过法律保留检查。<br>**已修复**：向 Worker 注入 `Application.GuardedObjects`；上述 5 条变更路径全部接入 `ensureNotUnderLegalHold` 拦截；`PostgresAuditStore.Purge` 跳过存在活跃 `legal_holds` 的租户（已由 `legal_hold_test.go` 与 `audit_test.go` 覆盖）。 |
| **P0-4** | **✅ 已修复** | **Helm 云工作负载身份（IRSA/WI）启动崩溃** | [config.go](../../internal/config/config.go)、[s3.go](../../internal/platform/storage/s3.go)、[values.yaml](../../deploy/helm/rag-platform/values.yaml)、[configmap.yaml](../../deploy/helm/rag-platform/templates/configmap.yaml)、[networkpolicy.yaml](../../deploy/helm/rag-platform/templates/networkpolicy.yaml) | **原缺陷**：启用 `s3.useWorkloadIdentity=true` 时 Go 回落默认密钥 `"rag-local"` 在生产崩溃，且 `s3.go` 硬编码 `NewStaticV4`、NetworkPolicy 封死 IMDS。<br>**已修复**：新增 `S3UseWorkloadIdentity`（`S3_USE_WORKLOAD_IDENTITY` 及 AWS IRSA/ECS 环境变量自动感知），跳过生产静态密钥强检；`s3.go` 接入 `credentials.NewChainCredentials`（`EnvAWS` + `IAM`）并补齐 `EnsureBucket` `Region`；Helm 新增 `networkPolicy.allowImdsForWorkloadIdentity` 可选放行开关与 Schema 定义。 |
| **P0-5** | **✅ 已修复** | **DocReader gRPC 4 线程池并发离线 OCR 自死锁** | [services/docreader/main.py](../../services/docreader/main.py)、[test_hardening.py](../../services/docreader/test_hardening.py) | **原缺陷**：4 线程 gRPC 池被流式解析与等待 `SPOOL_SEMAPHORE` 占满后，Go 回调 `RecognizePage` 永久饿死。<br>**已修复**：新增 `_SPOOL_WAIT_SLOTS` 快速拒绝（超限直接返回 `RESOURCE_EXHAUSTED`）并将 `_grpc_max_workers()` 动态扩容至超过 `SPOOL_CONCURRENCY * 4 + _SPOOL_WAITER_LIMIT + 4`，为重入 OCR 回调预留无饥饿线程（53/53 单测通过）。 |
| **P0-6** | **✅ 已修复** | **TableHouse DuckDB 沙箱 DoS 绕过与容器内存超配** | [services/tablehouse/main.py](../../services/tablehouse/main.py)、[test_tablehouse.py](../../services/tablehouse/test_tablehouse.py)、[values.yaml](../../deploy/helm/rag-platform/values.yaml) | **原缺陷**：白名单字符串函数配合多层 CTE 可造内存炸弹、常量投影 CTE JOIN 触发全量 $N \times N$ 笛卡尔积、未禁相关子查询，且单连接 `1024Mi` 叠加超出 `2Gi` Pod 上限。<br>**已修复**：AST 沙箱阻断常量投影 CTE JOIN 键、禁用相关/SELECT 列表子查询（`SQL_MAX_SUBQUERIES=1`）及跨 CTE 字符串倍增链路；默认 `TABLEHOUSE_MEMORY_MB` 降至 `512` 匹配 Helm 上限；反转 `_is_production()` 为 fail-closed 并在 FastAPI `_lifespan` 强制启动校验与拒收仓库默认令牌（17/17 单测通过）。 |
| **P0-7** | **✅ 已修复** | **OpenAI `/v1` 流式泄露未校验文本 + 双端 SDK 流式缺陷** | [openai.go](../../internal/httpapi/openai.go)、[openai_test.go](../../internal/httpapi/openai_test.go)、[sdk/typescript/src/client.ts](../../sdk/typescript/src/client.ts)、[sdk/python/rag_platform/client.py](../../sdk/python/rag_platform/client.py)、[async_client.py](../../sdk/python/rag_platform/async_client.py) | **原缺陷**：OpenAI `/v1` 无撤销原语却提前吐出未校验 Delta；TS/Python SDK 漏处理 `thinking.revoked`、缺进度重置重连/`Last-Event-ID`/OpenAI 错误帧，Python `iter_lines()` 按 `\u2028/\u2029` 误切中文 JSON。<br>**已修复**：OpenAI `/v1` 流式在 `Ask()` 完成引用校验/ACL 复核/输出 DLP 前内存缓冲 Delta（状态事件先建流并保活），仅在通过后输出或直接返回权威拒答 + `content_filter`，并加 5 分钟外层超时；原生同步 SSE 保持 `revoked` 契约且 TS/Python SDK 全面补齐 `onRevoke`/`on_revoke`、进度重置重连 + `Last-Event-ID` + POST 断流恢复、`stream_incomplete`、OpenAI 中途错误帧与 Python 严格 `\r\n`/`\n`/`\r` 字节流 SSE 解析器（TS 20/20、Python 21/21 通过）。 |
| **P0-8** | **✅ 已修复** | **`tenantdb/inject.go` `OR` 优先级绕过 + Confluence 插件 ACL 越权** | [inject.go](../../internal/platform/tenantdb/inject.go)、[inject_test.go](../../internal/platform/tenantdb/inject_test.go)、[scope_store.go](../../internal/authz/scope_store.go)、[confluence_sharepoint_plugin.py](../../examples/connector-plugins/confluence_sharepoint_plugin.py) | **原缺陷**：`expressionsHaveTenant` 遇首处 `tenant_id` 即短路遗漏同级/嵌套 `AndConditions` 内顶层 `OR`，且盲信显式 `tenant_id = ?` 未核对上下文租户；Confluence `restrictions.read` 与全空间 ACL 取并集导致越权。<br>**已修复**：`whereNeedsGrouping` 递归检测嵌套 `AndConditions`，`expressionsHaveTenant` 先检分组再校验显式 `tenant_id`（`?`/`$N`/`@name`/字面量）与上下文租户严格一致；`authz/scope_store.go` 显式括号包裹 `OR` 条件；Confluence 存在 `restrictions.read` 时仅输出受限主体（16/16 插件测试通过）。 |

### 6.3 15 项高危 P1 缺陷进展与剩余清单（阶段 1 已闭环项 vs 待阶段 2/3 项）

1. **✅ 已修复 · 真 PG 运行时 RLS 覆盖（5.3% → 100%）与 `0067` 审计补强**：[rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go) 已新增 `TestAllTenantAndChildTablesEnforceRLSAndRuntimeIsolation`，在原生 PostgreSQL 17 下逐表验证全部 **76 张真实 RLS 表**（72 张主租户表 + 4 张子表）的 `relrowsecurity`/`relforcerowsecurity`/`tenant_isolation` 策略、`rag_app` `SELECT` 权限、空租户 fail-closed（`count=0`）与跨租户隔离，并在 `CI` 环境下禁止 `t.Skip`；[chunk_revisions_test.go](../../tests/postgres/chunk_revisions_test.go) 已移除 superuser 静默回退；新增 [0067_audit_chain_checkpoints_no_update.sql](../../migrations/postgres/0067_audit_chain_checkpoints_no_update.sql) 补齐 `audit_chain_checkpoints` `BEFORE UPDATE` 不可篡改触发器。*（⏳ 仍待确认：`0065` 默认禁影子触发器与 `RLSModeShadow` 文档/默认值对齐。）*
2. **✅ 已修复 · CI/Release 测试门禁、SDK 打包与 `linux/arm64` 多架构构建**：[.github/workflows/ci.yml](../../.github/workflows/ci.yml) 已纳入 **152 项 Python 全套单测**、**原生 `pgvector/pgvector:pg17` 空库迁移与 RLS 实测** 以及 **全部 5 个容器镜像的 `linux/amd64` + `linux/arm64` 双架构构建、架构校验与 Trivy 扫描**；[Dockerfile](../../Dockerfile)、[Dockerfile.mcp](../../Dockerfile.mcp) 与 [web/Dockerfile.prod](../../web/Dockerfile.prod) 采用 `FROM --platform=$BUILDPLATFORM` 原生交叉编译；[.github/workflows/release.yml](../../.github/workflows/release.yml) 已补齐 `-race`/`govulncheck`/`npm_audit_gate`/Trivy FS/TS+Py SDK/Python 服务/MCP Wrapper 门禁，支持先双架构全量 Trivy 过门再统一推送 `linux/amd64,linux/arm64` OCI Image Index 并由 Cosign 签名。
3. **✅ 已修复 · 向量过滤召回与 pgvector `0.7.x` 兼容**：[vector/search.go](../../internal/platform/vector/search.go) 已补齐 `TagIDs`/`KnowledgeBaseIDs` 去重、PostgreSQL `SAVEPOINT` 降级处理 `0.7.x` `SQLSTATE 42704`（不污染事务）、去除 `limit < maxVectorLimit` 上限盲区并区分 `rawRows == 0` 与阈值裁剪避免无效二次全扫、记录 `vector_recall_fallback_failed` 告警日志。
4. **✅ 大部已修复 · 零 AGPL 全文检索与 OpenSearch 标签同步**：[postgres_fts.go](../../internal/platform/search/postgres_fts.go) 在保持主查询 `pg_trgm` GIN 索引激活的同时，对混合查询中被丢弃的独立 2 字中文词（如“预算 知识库架构”中的“预算”）在结果未满 `TopK` 时自动执行同租户/ACL/标签约束的有界回退并按全查询打分去重合并；[tags.go](../../internal/ingestion/tags.go) `DeleteTag` 与 [service_version.go](../../internal/ingestion/service_version.go) 重复上传加标签已补齐 `syncDocumentIndex` 外部索引同步。*（⏳ 仍待阶段 3：`MultiWriter` 异步 Outbox/对账与目录子树批量重索引。）*
5. **✅ 大部已修复 · 跨副本取消、并发竞态与多副本原子预算**：[cancel_pubsub.go](../../internal/conversation/cancel_pubsub.go) 自动重连与 [job_store.go](../../internal/conversation/job_store.go) `SweepStale` PG EvalPlanQual 修复已上线；[budget_store.go](../../internal/modelregistry/budget_store.go) + [budgets.go](../../internal/modelregistry/budgets.go) 已实现 `AtomicBudgetReservationStore`（单次 Redis Lua 脚本原子清理过期项、校验余量并预占，KB 拒载自动回滚租户预占，消除多副本 `HGETALL -> HSET` 超支竞态与网络 I/O 持锁），并在有费用预算但模型未定价时发出 `model_usage_unpriced_under_cost_budget` 告警与 `model_usage_unpriced_total` 指标。*（⏳ 待后续：Async 流式增量推送与首轮标题计费纳管。）*
6. **✅ 核心已修复 · 流水线租约围栏**：[pipeline/runtime.go](../../internal/pipeline/runtime.go) 已新增 `StartFenced` 与 `FailAndFinish`（事务内 `FOR UPDATE` 校验 `task_inbox.lease_owner`，失败状态更新与收口单事务原子提交，租约易主立即 `ErrLeaseLost` 回滚）并接入 [worker.go](../../internal/ingestion/worker.go) 与 [worker_state.go](../../internal/ingestion/worker_state.go)。*（注：`worker_embed.go` 在 `embedding_migrations` `cutover` 期间保留可重试拒绝以维持回滚一致性契约。）*
7. **✅ 核心已修复 · 数据面与沙箱细节**：[services/docreader/main.py](../../services/docreader/main.py) `/readyz` 在 `stalled >= SPOOL_CONCURRENCY` 时返回 `503 not_ready`、`/healthz` 在 `stalled >= MAX_STALLED_PRODUCERS` 时返回 `503 unhealthy` 触发 K8s 自动重启；[internal/app/tools.go](../../internal/app/tools.go) `tableAgentResult` 对 `GROUP BY` 聚合结果不再伪造 `sheet!row:N` 与 `RowStart/RowEnd`，改为 `sheet:<name>!group:<rank>`。
8. **✅ 核心已修复 · 控制面、审计链、法律保留与边缘代理健壮性**：[auditchain.go](../../internal/platform/persistence/auditchain.go) 为 `Algorithm`/`KeyID`/`HMACConfigured` 补齐 `RLock`，并为 PG `audit_chain_heads` 探表加上 `SAVEPOINT` 防止 `25P02` 中止外层事务；[legalhold](../../internal/legalhold/ediscovery_bundle.go) 支持 `DownloadVerifyKeys` 多密钥轮换验签（接线全部 `cfg.Auth.SigningKeys`）与 `MaxExportBundleBytes`（默认 `512MiB`）压缩/未压缩双上限保护 Worker `/tmp`；[cmd/edgeproxy/main.go](../../cmd/edgeproxy/main.go) 在上游转不健康或传输报错时立即 `CloseIdleConnections()` 加速 HA 故障转移。
9. **⚡ 部分修复 · AuthZ、身份与权限复审治理**：✅ 已修复 [scim_groups.go](../../internal/identity/scim_groups.go) + [departments_sync.go](../../internal/identity/departments_sync.go) SCIM 组改名后清理旧部门残留 `source='scim'` 成员（保留手动及其他匹配组成员）；✅ 已修复 [accessreview/service.go](../../internal/accessreview/service.go) 阻断审核人对所属部门（含祖先路径继承）或 SCIM 组的目录 ACL 自审批。*（⏳ 待阶段 3：`authz/policy_store.go` 大租户 9 表重建 Casbin 与目录 `IN ?` 优化。）*
10. **✅ 核心已修复 · Helm / Nginx 运维与安全**：[migrate-job.yaml](../../deploy/helm/rag-platform/templates/migrate-job.yaml) 在非内置依赖且 `secrets.create=true` 场景自动改用 `post-install,pre-upgrade` 消除 `pre-install` Secret 死锁；[values.yaml](../../deploy/helm/rag-platform/values.yaml) 默认 `databaseMaxOpenConns` 调优至 `8`（`databaseMaxIdleConns: 4`），保障 HPA 满扩（`api 8×(8+8) + worker 8×(8+6) = 240 < 300`）留出 60 连接余量，已通过 `scripts/helm_lint.sh` 4 套 profile + `kubeconform -strict` 校验。*（⏳ 待阶段 2B：`web/e2e/` 脱离 `DEV_AUTH_ENABLED` 覆盖真实鉴权与断流重连。）*
11. **⏳ 待阶段 2（核心产品门禁）· 评测公信力缺口**：旧集 `m3_eval_set.json` / `m7_qa_set.json` 在 `evalkit.integrity` 下仍为 **0/100**；诚实防作弊集 `tests/eval/realistic/eval_set.json`（100/100）当前实测基线仍为 `FAILED`（28.6% 正常样本注入误报、缺真实 PDF/扫描件）；`scripts/b7a_corpus_benchmark.py` 仍缺真实语料报告。

### 6.4 阶段 1 / 2A 自动化、真实 PostgreSQL 17 与 GitHub CI 回归实证清单

本轮修复完成后，已在本地容器化环境及 GitHub Actions 线上流水线执行全量多语言、真实数据库与双架构镜像回归，所有实测结果均直接观察通过：

| 验证维度 | 执行命令 / 环境 | 实测结果 |
| :--- | :--- | :--- |
| **Go 静态门禁** | `gofmt`、`cmd/checkdeps`、`cmd/checktenancy`、`cmd/openapi -check`、`go vet ./...`（`golang:1.26-alpine`） | **5 / 5 全绿** |
| **Go 全量单元测试与 `-race`** | 本地 `go test -count=1 ./...` + 关键包 `go test -race`；线上 CI `verify` 覆盖率门禁与全量 `-race`（含 `bbcee27` `outbox` temp-file SQLite 修复） | **87 个含测包全绿 + `-race` 全绿（0 失败）** |
| **原生 PostgreSQL 17 迁移与 76 表 RLS 实测** | Digest 锁定 `pgvector/pgvector:pg17`（**无 `pg_search`**）+ `SEARCH_BACKEND=postgres_fts` + `TENANT_RLS_MODE=enforce`；`cmd/migrate` + `CI=1 go test -short -count=1 ./tests/postgres/... ./internal/platform/tenantdb/... ./internal/conversation/...` | **`0001`–`0067` 67 个迁移一次通过；76/76 表 RLS 强制隔离 + `0067` 防 `UPDATE` + `SweepStale` 互斥全绿** |
| **Python 服务 / 插件 / 脚本 / SDK 单测** | `services/docreader`、`services/tablehouse`、`examples/connector-plugins`、`scripts/`、`b7a_corpus_benchmark --self-test`、`sdk/python` | **152 / 152 全绿**（`docreader` 54 + `tablehouse` 17 + `connector-plugins` 16 + `scripts` 38 + `b7a` 6 + `sdk/python` 21） |
| **TypeScript SDK & Web 前端** | `sdk/typescript`（Vitest + `typecheck` + `build`）+ `web`（Vitest，Node v24.14.1） | **TS SDK 20/20 + 构建全绿；Web 43 文件 / 291/291 全绿** |
| **供应链 / 版本 / Helm / Action SHA** | `scripts/check_image_pins.sh`、`scripts/sync_version.py --check`、`scripts.evalkit.integrity --strict`、`scripts/helm_lint.sh`（容器化 `helm` + `kubeconform -strict`）、全 workflow 40 位 SHA 校验 | **全部通过**（`0.17.0`、`100/100`、4 套 Helm profile 全绿、全部 Action 锁定 40 位 SHA） |
| **GitHub Actions `ci`（`bbcee27` / run `52907413485`）** | `verify`、`integration`、`security`（5 镜像 `linux/amd64` + `linux/arm64` 双架构构建、架构核验与 Trivy HIGH/CRITICAL 扫描）、`e2e`、`eval`、`observability` | **6 / 6 全绿**（`docs` run `52905028475` 同步全绿） |

---

## 七、维度六：市场竞争力深度评估（AI 产品经理视角 · 对标主流开源知识库 — `7.1 → 7.7 / 10`）

### 7.1 2026 年底主流开源知识库 / RAG 竞品格局全景对比

> 以下竞品数据综合独立检索与公开仓库状态（2026 年 12 月），覆盖通用应用、文档理解、企业搜索、国产轻量、开发者 API 与图谱/本体 6 条赛道。

| 项目 | GitHub 声量 (2026.12) | 协议与商业限制 | 技术栈与部署形态 | 核心强项 | 相对 `rag-platform` 的短板 |
| :--- | :---: | :--- | :--- | :--- | :--- |
| **Dify** | ~164k★ | Apache-2.0 定制（多租户 SaaS/去标受限） | Python + Next.js；Compose/云 | 视觉 Workflow + Knowledge Pipeline + 插件市场，应用生态绝对霸主 | 无数据库级 FORCE RLS、无国密/哈希链审计/法律保留、企业 RBAC/SSO 闭源 |
| **Open WebUI** | ~130–162k★ | 定制许可（**>50 活跃用户或去标需付费**） | Python + Svelte；Docker | 团队 AI 对话入口首选，模型与扩展生态极强 | 知识库治理浅、无强多租户/证据强制拒答/合规审计、白标需付费 |
| **RAGFlow (`v1.x`)** | ~96–97k★ | **Apache-2.0（完全宽松）** | **v1.0/v1.1 已百万行 Go 重写后端** + 单进程模式 | DeepDoc 深度版面解析 + MinerU/PaddleOCR-VL + 20+ 连接器 + 知识编译 + Agentic RAG | 未见 PG 行级 RLS、无国密/法律保留/eDiscovery/权限复审/PROV-O |
| **AnythingLLM** | ~65–69k★ | MIT 核心（SSO/RBAC 在付费企业版） | Node/React；**桌面端** + Docker | 极低门槛本地隐私与个人/小团队工作区 | 非高并发多租户治理底座，企业安全与审计浅 |
| **WeKnora（腾讯）** | ~40k★ | MIT（需核查捆绑组件） | Go + Vue；Compose/Helm/**Lite 单二进制/桌面** | 微信团队背书；RAG+Agent+自维护 Wiki+GraphRAG+10+ 国内源（企微/飞书/钉钉）+ IM 渠道 + 语音 + 模型预算回退 | 无数据库级 FORCE RLS、无国密/防篡改审计链/PROV-O/法律保留/列式表引擎 |
| **FastGPT** | ~30k★ | 定制 Apache-2.0（禁竞品 SaaS/去标） | TS/Next.js + Sealos | 视觉编排 + QA 标注工作台 + 客服/IM 渠道 | 非强合规隔离内核，商业白标受协议限制 |
| **Onyx (Danswer)** | ~22–30k★ | MIT 核心（ACL 同步/SSO/企业特性在 **EE 闭源**） | Python + Vespa/PG；Docker/K8s | **40+ 开箱 SaaS 连接器** + 源系统权限镜像 + Deep Research | 企业级 ACL 同步锁在 EE 付费版；无国密/法律保留/证据强制拒答 |
| **MaxKB** | ~23k★ | **GPL-3.0（强传染，禁闭源 OEM）** | Python/Django + Vue + PG | 零门槛开箱、1Panel 生态、可嵌入客服组件 | GPL 阻断商业白标集成，企业治理与解析深度有限 |
| **R2R (SciPhi)** | ~5k★ | MIT | Python FastAPI；Docker/K8s | 开发者优先 Headless REST + 多模态（含音频）+ GraphRAG + Deep Research | 缺深度多租户 RLS、国密、审计链与合规运营闭环 |
| **RAG Platform（本项目）** | **1★** | **MIT 应用代码**（默认镜像仍留 2 处 AGPL 待收口） | **Go + PG/pgvector + Valkey + Py 隔离沙箱**；Compose/Helm | **行业罕见的“强监管治理知识内核”**：76 表真机实证 FORCE RLS + 目录/部门/源文档三层 ACL + 强制引用校验与拒答 + 国密 SM2/3/4 + 防篡改哈希链审计 + 签名 PROV-O + 法律保留/eDiscovery + 定期复审 + 百万行 DuckDB/Parquet 表引擎 + 零 AGPL 检索代码层（**阶段 1 已清零 8 项 P0**） | **社区背书极弱、连接器仍停留在 Demo、诚实评测未过门、缺 ARM64/HSM/OFD/音频、默认镜像残留 AGPL、首次体验重、未完成白标化** |

### 7.2 AI 产品经理视角的冷峻战略判断

#### 1. 真正的稀缺护城河（本项目不可替代的价值）
- **“可过安全审计与等保/金融合规审查的 MIT Headless 知识内核”**：几乎所有高星竞品（Dify / FastGPT / Open WebUI / Onyx / AnythingLLM / MaxKB）要么在协议上封杀商业白标 OEM（GPL / 定制条款 / EE 闭源），要么在架构上只把权限与引用做成应用层 UI 约定。`rag-platform` 是市场上极少数把 **DB 级强隔离、即时权限撤销、强制证据引用与拒答、国密合规、防篡改审计链、W3C PROV-O 司法级溯源、法律保留/eDiscovery、在线向量空间平滑迁移、百万行精确列式表查询** 内建为核心原语且采用 **MIT 协议** 的工程实现。

#### 2. 2026 年底面临的最大外部挤压（不可忽视的现实）
- **RAGFlow v1.x（Apache-2.0）已完成 Go 后端重写并发布单进程模式**，**WeKnora（MIT）** 依托腾讯微信团队迅速拿下 40k★ 并补齐了原地重解析不中断检索、模型费用预算、5 级回退、WPS、企微/飞书/钉钉源与 Lite 单二进制/桌面端。这意味着“Go 高性能 + 中文企业支持 + MIT/Apache”本身**已不再是独占卖点**——本项目唯一的胜负手只能牢牢锚定在 **“强监管治理深度 + 零 AGPL 可白标 OEM 嵌入内核”**。

#### 3. 当前商业化/招采卡点状态
1. **✅ 已消除主要 POC 翻车雷点（原卡点 #1）**：阶段 1 已将重解析期间零中断检索、Worker `NOBYPASSRLS`、AWS/GCP/Azure IRSA、Legal Hold 全路径门禁、DocReader 并发 OCR 防死锁、TableHouse 沙箱 DoS、OpenAI 流式防泄露与 Confluence 受限页 ACL 全部代码兑现并自动化实测；剩余大租户 AuthZ 压测留待阶段 3。
2. **评测公信力不足**：诚实评测集 `realistic` 尚未过门（28.6% 注入误报直接拉低可用性），且全套评测缺少真实金融年报/扫描合同/医疗单据 PDF 实测（`B7a-3` 为空），无法在招采技术标中拿出一页过硬的第三方复现数据。
3. **默认交付栈残留 AGPL 尾货**：代码层虽已支持 `postgres_fts` 与标准 S3 并通过原生 PG17 CI 验证，但默认 Compose/Helm 仍带 `paradedb` + `pgsty/minio` + `mc`，法务尽调无法“开箱零 AGPL 过审”。
4. **信创与金融合规“最后半步”未接通**：缺 `linux/arm64` 容器镜像（鲲鹏/飞腾必选）、缺 HSM/PKCS#11/GM/T 0018 SDF 硬件密码机接口（密评三级必选）、缺 `.ofd`（中国政务公文必选）与 `.eml/.msg` 邮件解析（金融审计高频）。
5. **首次体验与 OEM 嵌入成本高**：Quickstart 需本地编译 5 个镜像（5–15 分钟）；SDK 仅覆盖 10% API；Web 界面未剥离硬编码品牌与个人仓库链接。
6. **过度背负非核心包袱**：`knowledgeprojection`（~15.7k 行）与 109 个脚本/38 个归档脚本持续消耗研发注意力，稀释了打磨核心主链路的精力。

#### 4. 细分客群胜率校准（客观商业评估）

| 客群细分 | 前版乐观估计 | 实证审计 (`6aa09c1`) | **阶段 1 修复后** | **完成阶段 2–3 后预期** | 战略裁决 |
| :--- | :---: | :---: | :---: | :---: | :--- |
| **1. 个人开发者 / 桌面端** | 主动放弃 | < 5% | **< 5%** | **< 5%** | **坚决放弃**（由 AnythingLLM / Open WebUI / WeKnora Lite 覆盖） |
| **2. 通用中大型企业直接选型** | 25–30% | 10–15% | **12–18%** | **20–25%** | **不主攻**（被 Dify / RAGFlow v1.x / WeKnora / Onyx 夹击） |
| **3. 金融 / 政务 / 医疗直销** | 30% | 10–20% | **15–22%** | **30–35%** | **借道伙伴，不单独打直销**（缺品牌主体背书，需靠评测报告 + 信创认证 + 渠道） |
| **4. 强监管行业 ISV / SI 白标 OEM 知识内核** | 75%+ | 40–50% | **55–60%** *(P0 已清零；待零 AGPL 镜像/ARM64/评测/白标)* | **70–75%+** *(强稀缺壁垒)* | **唯一核心主攻赛道**：卖给做银行/券商/政务/医院 AI 应用的 ISV 与集成商，充当“可过审、可白标、零 AGPL 的治理知识底座” |

---

## 八、架构师与 AI 产品经理联合演进路线图（止血 → 过门 → 商业化）

> **铁律**：阶段 1 的 8 项 P0 止血已全部达标；在阶段 2 的**默认零 AGPL 栈、核心 P1 与诚实评测集过门**完成前，仍**严禁横向新增大功能模块**，坚持 **“质量过门 → 架构减法 → 商业交付”**。

### 阶段 1：P0 全面止血与测试/CI 补盲（✅ 已全部完成并实测闭环）
1. **✅ 闭环全部 8 项 P0 缺陷**：
   - [x] **Worker 双连接池 `NOBYPASSRLS` 改造**（P0-1）：`RoleWorker` 切回 `rag_app` + 有界 `rag_maintenance`，补齐 11 个跨租户服务接线与后台 `tenantdb.InTx` 读写路径。
   - [x] **真正零停机重解析**（P0-2）：候选版本后台直达 `EVIDENCE_READY` 后在 `StageIndex` 事务内原子切换 `latest_version_id` 并淘汰旧版，失败零中断。
   - [x] **封死 Legal Hold 绕过**（P0-3）：Worker 接入 `GuardedObjects`，`RebuildTables`/`EditChunk`/`ActivateChunkRevision`/`Reparse`/`ActivateVersion`/`PurgeAuditLogs` 全面受控。
   - [x] **补齐 Go S3 云工作负载身份**（P0-4）：`s3.go` 接入 `EnvAWS + IAM` 凭证链并修复 `EnsureBucket` `Region`，放行 `config.go` 与 Helm 可选 IMDS NetworkPolicy。
   - [x] **消除 `docreader` 线程池死锁**（P0-5）：新增 `_SPOOL_WAIT_SLOTS` 快速拒绝 `RESOURCE_EXHAUSTED` 并扩容 `_grpc_max_workers()` 保障重入 OCR 回调。
   - [x] **封堵 `tablehouse` 沙箱 DoS 与 OOM**（P0-6）：封堵常量键 CTE Join、相关子查询、跨 CTE 字符串倍增，默认 `MEMORY_MB` 降至 `512`，反转 `_is_production()` 为 fail-closed 并移入 `_lifespan`。
   - [x] **守住流式证据底线 & 修复双端 SDK**（P0-7）：OpenAI `/v1` 流式内存缓冲校验与 5 分钟超时；TS/Python SDK 补齐 `revoked` 撤销、进度重置重连、`Last-Event-ID`、OpenAI 错误帧、Python 字节流 SSE 解析器、PEP 517/`py.typed` 与 Node 20.0 兼容。
   - [x] **修补 `tenantdb/inject.go` 与 Confluence 插件**（P0-8）：递归扫描 `AndConditions` 顶层 `OR` 并核对显式 `tenant_id` 与上下文一致；Confluence `restrictions.read` 非空时收窄 ACL。
2. **✅ 补齐 CI 与 RLS 盲区（并顺带闭环多项高危 P1）**：
   - [x] 将 **151 项 Python 单测**（`docreader` / `tablehouse` / `connector-plugins` / `scripts` / `sdk/python`）与**原生 `pgvector:pg17`（`SEARCH_BACKEND=postgres_fts`）空库迁移+RLS 任务**纳入 `.github/workflows/ci.yml`。
   - [x] 扩展 `tests/postgres/rls_runtime_test.go` 遍历实测全部 **76 张真实 RLS 表**（移除 superuser 回退，CI 禁止 `t.Skip`），新增 `0067` `audit_chain_checkpoints` `BEFORE UPDATE` 触发器。
   - [x] 提前收口 `cancel_pubsub` 自动重连、`SweepStale` PG EvalPlanQual 竞态、`confighealth` 维护池、`migrate` `Search.Validate`、`worker` `recover()`/`SkipRetry`、`inboxlease` 正缓存与 `web/nginx.conf` `/v1/` + `no-cache` + `gzip`。

### 阶段 2A：高危 P1 定点拆弹与 `linux/arm64` 多架构交付（✅ 已完成并实测闭环）
- [x] **12 项核心高危 P1 收口**：`vector/search.go` 标签去重/`0.7.x` `SAVEPOINT` 兼容/回退修正、`postgres_fts` 独立 2 字中文词有界回退、`pipeline.Runtime` `StartFenced`/`FailAndFinish` 事务内租约围栏、`modelregistry` Redis Lua 原子预算预占 + 无定价告警、`auditchain.go` `RLock` + PG `SAVEPOINT`、`legalhold` 多密钥轮换验签 + eDiscovery ZIP `512MiB` 累计字节上限、`identity` SCIM 组改名解绑旧部门、`accessreview` 部门（含祖先路径）/SCIM 组目录 ACL 禁自审批、`edgeproxy` 故障立即关闭空闲连接、`ingestion` `DeleteTag`/重复上传补全 OpenSearch 同步、`TableQA` `GROUP BY` 去除伪造 `!row:N`、`docreader` `/healthz`/`/readyz` 卡死感知、Helm `secrets.create=true` `post-install` 迁移与 `databaseMaxOpenConns=8`。
- [x] **`linux/arm64` 多架构构建与发布安全门禁**：`Dockerfile` / `Dockerfile.mcp` / `web/Dockerfile.prod` 启用 `--platform=$BUILDPLATFORM` 原生交叉编译；`ci.yml` 接入全部 5 个镜像的 `linux/amd64` + `linux/arm64` 双架构构建、架构校验与 Trivy 扫描；`release.yml` 补齐 `-race`/`govulncheck`/`npm_audit_gate`/全量 SDK 与 Python 服务门禁，先完成双架构安全扫描再推送并 Cosign 签名多架构 OCI Image Index。

### 阶段 2B：零 AGPL 默认交付与诚实评测过门（下一步 · 最高优先级）
1. **默认交付栈彻底去 AGPL**：Compose & Helm 默认切换为 `pgvector/pgvector:pg17` + `postgres_fts` + `valkey:8.1` + `chrislusf/seaweedfs`（Apache-2.0），`cmd/adminctl` 替换全部 `mc` 运维脚本，补齐 `check_image_pins.sh --strict-no-agpl`，同步发布 `<2 分钟` 预构建 `quickstart.prebuilt.compose.yml`。
2. **攻克评测公信力**：排查并修复 `realistic` 评测集 **28.6% 注入误报**与拒答精度问题，补充真实金融/医疗扫描 PDF 语料跑通 `B7a-3` 与 `B17` 并发布第三方可复现报告（CI 默认切换到诚实评测集）。

### 阶段 3：架构做减法、生态扩展接口与 ISV OEM 定型（第 6–9 周）
1. **坚决做架构减法（降复杂度与冗余）**：
   - 将默认关闭的 `internal/knowledgeprojection`（15.7k 行）拆离至可裁剪扩展边界（关闭时不启 Worker 轮询、不写 `EvidencePackage` 冗余大 JSON），清理 `scripts/archive/` 与重复脚本并抽取统一 Shell 公共库。
   - 消灭生产热路径 65 处 `HasTable` 探针；合并 `web/` 与 `sdk/typescript/` 重复的 25.8k 行 `generated.ts`；提取公共 `internal/platform/redispubsub` 消除 5 份重复 Sentinel 代码；统一 `app` 与 `worker` 默认分块器及 5 处配置默认值；扩展 `archtest/deps.go` 封堵 `transport/views`、`contracts/tasks`、`knowledgebase -> config` 盲区。
2. **打通 ISV/OEM 商业化最后 4 个扩展口**：
   - **多方言模型/Rerank 工厂**：新增 `ProviderFactory` 支持原生 Anthropic / Azure OpenAI / Bedrock 及 Cohere / Jina / TEI / vLLM Rerank，修复 `newRoutingReranker`。
   - **硬件密码机 & 医疗 DLP & 政务格式**：将 `SM2Signer` 抽象为可对接 PKCS#11 / GM/T 0018 SDF 的 `Signer` 接口；抽象 `dlp.Detector` 支持词典/PHI；补齐 `.ofd` 与 `.eml/.msg` 解析支持。
   - **白标 OEM 与 SDK 完备化**：Web 抽离运行时 `BrandConfig`/子路径 `basename`/可配置 iframe CSP；Python SDK 合并 Sync/Async 内核并正式发布 PyPI/npm；将 `mcpserver.Backend` 拆分为强类型子接口消灭 18 处 `any`；让 Preset 行业包的脱敏/术语/权限配置真正运行时生效。
   - **大租户 AuthZ 压测与种子 ISV 联合验证（`B11`）**：将 `authz` 从全租户 9 表 Casbin 重建与目录全量 `IN ?` 迁移为单事务/物化路径查询，完成 1 万用户 / 10 万文档压测与 openGauss/KingbaseES 实机验证后正式冻结 `v1.0`。
