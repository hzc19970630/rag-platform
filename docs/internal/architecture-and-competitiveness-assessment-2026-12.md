# RAG Platform (`v0.17.0+`) 全库多维度深度评估与演进复盘报告

> **评估基准与最新同步状态（2026-12-31）**：
> - **初审基线**：`v0.17.0`（`9246348`）全库静态度量 + 6 路并行深度审计（Go / Python / React / SQL / Helm / 竞品独立核验）。
> - **最新主线基线**：`origin/main`（`cd0045b`，含 41 个集中修复与 M14-B1..B6 架构演进提交）+ 本轮补齐的最后 2 项遗留修复（`internal/platform/vector/search.go` 无 CTE 屏障过滤召回 + Helm Worker `/tmp` `2Gi`）。
> - **定位与配套蓝图**：剩余“零 AGPL 镜像栈收口”与“Headless 企业治理知识内核”最后冲刺规划见 [zero-agpl-and-headless-kernel-blueprint.md](zero-agpl-and-headless-kernel-blueprint.md)；早期 `2026-11-07` 快照见 [architecture-review.md](architecture-review.md)。

---

## 一、总览与六维演进评分卡

### 1.1 项目最新工程画像（`cd0045b` 实测）

| 指标维度 | 初审基线 (`9246348`) | 最新主线 (`cd0045b+`) | 关键变化说明 |
| :--- | :--- | :--- | :--- |
| **Go 代码规模与测试占比** | `175,979` 行（测试 `38.0%`） | **`219,649` 行**（生产 `128,268` + 测试 `91,381`，测试占比 **`41.6%`**） | 补齐大量回归单测、真实评测防作弊套件、OpenAI `/v1` 门面与可插拔检索后端 |
| **前端 / SDK / Python** | TS `58,196` 行；Py `18,664` 行 | TS/SDK **`62,455` 行**；Py **`11,061` 行**（核心服务）+ `examples/connector-plugins` 4 个零依赖企业插件 | 补齐完整 TS/Python SDK（含流式）、`i18n` 懒加载、PDFium/RapidOCR 进程隔离、外部重排解析路由 |
| **API 与数据库规模** | `229` 业务路由；`76` 张 RLS 表；迁移至 `0061` | **`232` 业务路由**（[openapi_test.go](../../internal/httpapi/openapi_test.go)）；`76` 张 RLS 表（无触发器 `enforce`）；迁移至 **`0065`** | 新增 OpenAI `/v1/models`、`/v1/chat/completions`、服务端取消路由；新增 `0062`–`0065` 并发索引与 FTS/trgm 迁移 |
| **架构与供应链防线** | 依赖倒置反转、`web` 镜像未构建、CI Actions 未锁 SHA | `RuleContractsNoDomain` 锁死依赖倒置、`web` 镜像与 Trivy/Cosign 齐备、**100% SHA 锁定 GitHub Actions**、Compose↔Helm 告警一致性 CI 门禁 | 工程治理纪律达到准 `v1.0` 水准 |

### 1.2 六大评估维度演进评分卡（`9246348` → `cd0045b+`）

| 评估维度 | 初审基线 (`9246348`) | 最新主线 (`cd0045b+`) | 核心变化与剩余短板 |
| :--- | :---: | :---: | :--- |
| **1. 耦合度 (Coupling)** | 6.0 / 10 | **7.6 / 10** | ✅ `contracts/ports` 依赖倒置已彻底纠偏并由 `RuleContractsNoDomain` 锁死（`b9cb22f`）；巨石包拆解（`9f77dd8`/`c336314`/`2d0d40a`）；`identity` 运行时 `FORCE RLS` 拆分落地（`1b9d0cc`）。⚠️ 仍遗留 `transport/views` 直引 GORM 模型、`knowledgebase -> config` 特赦、以及全量 `cmd/worker` 双连接池 `NOBYPASSRLS` 彻底收口。 |
| **2. 复杂度 (Complexity)** | 5.5 / 10 | **7.0 / 10** | ✅ 前后端巨石文件拆解（`2d0d40a`/`c336314`）、`i18n` 按语言分片懒加载（`7f30fd2`）、`knowledgeprojection` 明确冻结为默认关闭的可选边界（Owner Decision #2）、检索参数收敛。⚠️ 仍遗留 `Config` 字段较多、多套重试/对账机制并存与三层 DTO 拷贝税。 |
| **3. 冗余度 (Redundancy)** | 5.0 / 10 | **6.8 / 10** | ✅ 4 份用户去配置逻辑已统一（`9f77dd8`）、Shell 公共库抽取与旧脚本归档（`7f30fd2`/`29c327d`）、Compose↔Helm 25 条告警一致性 CI 校验（`2d0d40a`）、检索参数收敛。⚠️ 仍存在 GORM→View→OpenAPI DTO 的手工镜像税与部分生产 `HasTable` 清理债。 |
| **4. 扩展性 (Extensibility)** | 6.5 / 10 | **8.0 / 10** | ✅ `SEARCH_BACKEND=paradedb\|postgres_fts\|opensearch` 可插拔工厂（`21b0e26`/`c894972`）；`DocReader` 外部重排 `ParserRouter`（MinerU/Docling，`092eba2`）；`connector-plugin/v2` 分页游标+HMAC+4 参考企业插件（`b8bf69d`）；OpenAI `/v1` 兼容层 + 完整 TS/Python SDK（`ea852b6`/`0c1d49d`）。⚠️ 仍缺原生 Anthropic/Azure/Bedrock Provider 工厂、多架构 `linux/arm64` 构建与 `mcpserver.Backend` 强类型拆分。 |
| **5. 代码健壮性 (Robustness)** | 5.8 / 10 | **8.2 / 10** | ✅ **初审全部 11 项 P0 缺陷 100% 清零闭环**（含本轮补齐的 `vector/search.go` 无 CTE 屏障迭代过滤与 Helm Worker `/tmp` `2Gi`）；并完成 Web Stored XSS/CSP、DocReader PDFium/RapidOCR 进程隔离、实时流式 Token 与跨副本 Redis Pub/Sub 取消、密钥轮换接线、SQL AST+递归 CTE 沙箱等高危 P1 加固。⚠️ 仍待闭环真 PG 全核心表 RLS 集成测试、零停机重解析以及大租户压测。 |
| **6. 市场竞争力 (Competitiveness)** | 6.2 / 10 | **7.8 / 10** | ✅ 已大幅追平“解析路由、连接器参考生态、OpenAI 兼容接入、完整 SDK 与零 AGPL 检索代码层”四大短板。⚠️ **仅剩最后 3 道商业化/招采冲刺门槛**：① 默认交付镜像栈彻底切换 `pgsty/minio → SeaweedFS` 与默认零 AGPL 镜像配置；② 跑通真实金融/医疗扫描语料 `B7a-3` 与公开 `B17` 评测基准；③ 依托 1–3 家金融/医疗 ISV 种子伙伴（`B11`）完成信创硬件/国产库联合验证。 |

> **最新核心结论**：经过 `fd37984..cd0045b` 41 个集中治理提交与本轮 2 项补齐，`rag-platform` 已从“蓝图先进但运行面漏洞偏多”跃升为**架构纪律严谨、P0 零遗留、具备完整 Headless 接入面（OpenAPI + OpenAI `/v1` + 托管 MCP + TS/Python SDK + 4 企业连接器参考插件 + 零 AGPL 检索后端）的准 `v1.0` 企业治理知识内核**。接下来严禁再横向铺新概念，只需集中打穿**默认零 AGPL 镜像栈 + 真实语料评测 + ISV OEM 落地**三件事。

---

## 二、维度一：耦合度评估 (Coupling)

### 2.1 已关闭的高危耦合问题（`cd0045b` 实证）
- **`internal/contracts/ports` 依赖倒置反转已彻底消除**：[deps.go](../../internal/archtest/deps.go) 新增 `RuleContractsNoDomain`，由 `contracts/ports` 直接拥有共享入库/检索端口类型，领域包向内别名引用，9 个底层平台适配器不再传递耦合 1.4 万行 `internal/ingestion`（`b9cb22f`）。
- **巨石领域包已完成首轮解耦拆分**：[internal/ingestion](../../internal/ingestion)、[internal/knowledgeprojection](../../internal/knowledgeprojection)、`authz`/`identity`/`accessreview`/`legalhold`/`provenance` 与前端巨石组件已做职责拆解（`9f77dd8`/`c336314`/`2d0d40a`），并新增 `KnowledgeKeywordSearcher` 端口使投影检索不再硬编码 `pg_search`（`c336314`/`21b0e26`）。
- **密钥轮换扩展口已完整接线**：`application.go` 与 Helm `values.yaml` 已打通 `auditHmacVerifyKeys`、`cryptoSm2PreviousKeys`、`kmsVaultAllowedKeys`/`kmsVaultDerived` 与 `jwtSigningKeys` 轮换路径（`ace4c27`/`5a808e0`）。
- **`identity` 运行时 `FORCE RLS` 拆分已推进**：`1b9d0cc` 拆分预认证与租户管理角色边界，并配合 `0065_disable_enforce_rls_shadow_triggers.sql` 消除 `enforce` 模式多余影子触发器开销。

### 2.2 仍保留的耦合债（后续收口目标）
1. **`archtest/deps.go` 仍存 3 处门禁盲区**：
   - `RuleTransportModels`（[deps.go](../../internal/archtest/deps.go)）仍仅检查 `internal/httpapi`，尚未覆盖 `internal/transport/views`（该包仍直接引用持久化模型）。
   - `internal/knowledgebase` 在 `deps.go` 仍保留允许导入 `internal/config` 的特赦项。
   - 领域包对 `gorm.io/gorm` 与 `persistence/models` 的直接依赖仍作为单库务实取舍保留（需严守“不新增跨域 raw SQL”纪律）。
2. **`cmd/worker` 租户作业尚未全面切换双连接池 `NOBYPASSRLS`**：跨租户调度扫表（Outbox/对账/留存）与单租户作业（解析/嵌入/连接器/导出）仍需分离连接池以达成全链路零 `BYPASSRLS`。
3. **默认部署镜像栈仍耦合 AGPL 基础设施**：代码层已支持 `SEARCH_BACKEND=postgres_fts` 与标准 S3，但 [docker-compose.yml](../../deploy/docker-compose/docker-compose.yml) 与 [values.yaml](../../deploy/helm/rag-platform/values.yaml) 默认镜像仍指向 `paradedb/paradedb:v0.22.6-pg17` 和 `pgsty/minio`。

---

## 三、维度二 & 三：复杂度与冗余度评估 (Complexity & Redundancy)

### 3.1 显著减负成果（`9246348` → `cd0045b`）
- **重复代码大面积收敛**：
  - 4 份复制的用户去配置级联删除已统一收敛（`9f77dd8`）。
  - 检索参数配置源头已向 `configschema` 收敛（`c336314`/`c894972`）。
  - Compose 与 Helm 的 25 条 Prometheus 告警规则已增加 CI 一致性门禁，消除手工漂移（`2d0d40a`）。
  - `scripts/` 已抽取公共 Shell 库并归档历史一次性脚本，前端 `i18n` 已拆分为按语言懒加载分片（`7f30fd2`/`29c327d`）。
- **结构边界更克制**：[ROADMAP.md](../../ROADMAP.md) 明确将 `internal/knowledgeprojection`（Wiki/Relation）冻结为默认关闭的可选投影边界（Owner Decision #2），避免图/Wiki 状态机继续侵蚀核心 Evidence RAG 主链路复杂度。

### 3.2 剩余待优化热点
- **三层 DTO 镜像税仍高**：GORM Model → 领域 View → `contracts/httpapi/types.go` + `internal/transport/views` 的手工字段映射仍是新增 API 的主要样板成本。
- **多套重试/对账机制并存**：`status.go` 登记的多套重试/租约/对账语义仍需长期保持最小化与文档对齐。
- **热路径局部 `HasTable` 探针与大文件**：仍需逐步将剩余 `Migrator().HasTable()` 收敛为启动期一次 schema 版本校验；`internal/httpapi/mcp_remote.go` 与 `internal/modelregistry/budgets.go` 仍可继续按职责切分。

---

## 四、维度四：扩展性评估 (Extensibility)

### 4.1 关键突破（现已具备完整 Headless 内核扩展面）
1. **可插拔全文检索工厂（[docs/search-backends.md](../search-backends.md)）**：一套接口统一支持 `paradedb`、`postgres_fts`（零 AGPL + `pg_trgm` `CONCURRENTLY` CJK 加速，兼容 RDS/openGauss/KingbaseES）与 `opensearch`（`MultiWriter` 同步 + fail-closed ACL 下推）。
2. **可插拔重排文档解析路由**：`DocReader` 新增 `ParserRouter`（`092eba2`）支持外接 **MinerU / Docling / `generic_layout`** 并自动降级本地解析；同时通过独立进程隔离原生 C++ PDFium 与 RapidOCR，消除崩溃波及与全局锁瓶颈（`94e12e0`）。
3. **企业级连接器协议 `connector-plugin/v2` + 4 个零依赖参考插件**：补齐游标分页、`deletedExternalIds`、HMAC-SHA256 签名与单插件熔断，并交付飞书、企微、钉钉、Confluence/SharePoint 四个参考实现（[examples/connector-plugins/](../../examples/connector-plugins/README.md)）。
4. **标准接入与完整 SDK**：交付 OpenAI 兼容门面（`GET /v1/models`、`POST /v1/chat/completions` 同步/流式）、完整 TypeScript SDK（`dist/` ESM+DTS + `chatCompletionsStream`）与 Python SDK（`RagClient` + `AsyncRagClient` + `chat_completions_stream`），大幅降低外部 Agent（Dify/LangGraph/Cursor/企业应用）集成成本。
5. **跨副本实时能力**：落地真实 Token 增量流式渲染（`7bfc9b7`/`7744f92`/`330c131`）与 Redis Pub/Sub 跨副本权限失效及服务端问答取消广播（`1b9d0cc`/`ca3b1ed`/`0c1d49d`）。

### 4.2 剩余扩展瓶颈
- **模型 Provider 协议仍偏 OpenAI/Ollama**：缺乏原生 Anthropic Messages、AWS Bedrock、Google Vertex AI、Azure OpenAI 及多方言 Rerank 的独立 `ProviderFactory`。
- **MCP 工具新增改动面仍较散**：`mcpserver.Backend` 胖接口（含多个 `any` 返回值）尚未按领域拆分为强类型子接口。
- **架构与规模扩展剩余项**：发布镜像仍需补齐 `linux/arm64` 多架构构建（适配鲲鹏/飞腾/Graviton）；`authz` 大租户策略加载与大租户压测（≥1 万用户 / 10 万文档）尚未形成公开基准。

---

## 五、维度五：代码健壮性评估与 P0/P1 闭环清单 (Robustness)

### 5.1 初审 11 项 P0 级缺陷最终闭环状态（11 / 11 全部清零）

| # | 所属子系统 | 原始缺陷 | 最终闭环状态与依据 |
| :---: | :--- | :--- | :--- |
| **P0-1** | **在线向量迁移** | 固定 `attempt=0` 导致多批次迁移在第一批后因 Asynq `TaskID` 冲突永久卡死 | **✅ 已闭环（`0988b8f` / `8be1bbc`）**：消除 `TaskID` 冲突停滞并补齐并发锁与回归测试。 |
| **P0-2** | **边缘代理 HA** | SSE 客户端取消误摘除健康上游、502 泄露内部地址、超时配置不全 | **✅ 已闭环（`90d54d2` / `086a607`）**：区分客户端取消、隐藏内部地址、补齐 scheme/redirect/timeout 校验与测试。 |
| **P0-3** | **TableHouse 沙箱** | 原始用户 SQL OOM/磁盘打满/目录泄露、空 Token 放行、SM4 降级风险 | **✅ 已闭环（`d2795d1` / `7949caa` / `b226787`）**：DuckDB AST + 递归 CTE 沙箱、分批读取与响应字节上限、`max_temp_directory_size`、生产强制鉴权与 `APP_ENV`/IRSA 注入。 |
| **P0-4** | **流水线租约与对账** | `TaskInbox` 缺 `lease_owner` 围栏、对账器未检查 `lease_until` 误杀长任务 | **✅ 已闭环（`8be1bbc` / `0988b8f`）**：`pipeline/runtime.go` 引入 `ErrLeaseLost` + `lease_owner` 围栏，`reconcile.go` 跳过未过期活跃租约。 |
| **P0-5** | **数据源同步** | 扫描触顶截断后仍执行全量缺失墓碑软删 | **✅ 已闭环（`8be1bbc` / `8be45c9`）**：显式 `Manifest.Truncated` + `v2` 游标/墓碑保护，截断时跳过隐式软删。 |
| **P0-6** | **向量过滤召回** | `pgvector` 外层后置过滤被 CTE `LIMIT` 截断导致细粒度 ACL/标签召回塌缩 | **✅ 本轮补齐闭环（[search.go](../../internal/platform/vector/search.go)、[executor.go](../../internal/retrieval/executor.go)）**：高选择性过滤直推无 CTE 屏障查询并外层 `ORDER BY sub.score DESC`（修正 `relaxed_order` 排序）；`vectorTagFilter` 对齐 `IN (?)`；未过滤 underfill 在 CTE 饱和时于独立 `InTx` 回退；保留 `IterativeScan` 运维开关。 |
| **P0-7** | **TableQA 路由** | 含表 KB 普通文本问答强制多一轮工具调用 | **✅ 已闭环（`7744f92` / `ca3b1ed`）**：高置信度门槛收紧，普通文本问题走 `"auto"`，并增强双语同义词/`GROUP BY`/日期范围 SQL。 |
| **P0-8** | **知识投影一致性** | 跨平面失效互相清零、过期 CAS、源文档 `INNER JOIN` 假通过 | **✅ 已闭环（`7744f92` / `8be45c9` / `c31da10`）**：`projectionEpochsReadyTx` 双平面追平守卫、`FOR UPDATE` 事务内 epoch 复核、`LEFT JOIN` 源文档校验。 |
| **P0-9** | **RLS / 审计 / eDiscovery** | 审计链无超时锁、eDiscovery 内存打包 OOM、`worker` `/tmp` 仅 `64Mi`、SCIM/合规权限漏洞 | **✅ 已闭环（`fd37984` / `086a607` / `1b9d0cc` + 本轮 [worker-deployment.yaml](../../deploy/helm/rag-platform/templates/worker-deployment.yaml)）**：审计链 `lock_timeout` 与降级保护、eDiscovery 临时文件流式归档 + Worker `/tmp` 提至可配置 `2Gi`、`identity` 运行时 RLS 拆分、`compliance` 禁 `api_key`；剩余全量 Worker 双池 `NOBYPASSRLS` 归入下一阶段。 |
| **P0-10** | **模型预算治理** | 并发竞态、部署模型缺单价计 `$0.00`、中途预算绕过 | **✅ 已闭环（`7744f92` / `0988b8f`）**：目录定价回退、预算并发竞态修复与记账收口。 |
| **P0-11** | **Helm 生产发布** | `release.yml` 未构建推送 `web` 生产镜像 | **✅ 已闭环（`29c327d` / `11a06d8`）**：对齐 Helm 与 CI `web` 镜像发布并修复 `web/Dockerfile.prod` Trivy 高危 CVE。 |

### 5.2 仍需关注的剩余 P1/工程质量事项
1. **真实 PostgreSQL 全核心业务表 RLS 自动化验证**：需确保 [rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go) 在 CI 真实 Postgres 上无静默跳过地覆盖核心业务表（`documents`、`chunks`、`chunk_embeddings`、`messages`、`api_keys`、`document_source_acls`、`audit_logs`）及 `cmd/worker` 双连接池路径。
2. **零停机重解析闭环核验**：持续核验 [lifecycle_history.go](../../internal/ingestion/lifecycle_history.go) 在重解析期间与失败后的旧版可检索性，确保与 [docs/comparison.md](../comparison.md) 宣称 100% 一致。
3. **真实语料评测与基准公开**：`B7a-3` 评测脚本（`scripts/b7a_corpus_benchmark.py`）与防作弊评测集（`tests/eval/realistic/`、`0a6ba74`）已就绪，但仍需以真实带权限/扫描件的企业语料跑出并公开发布第三方可复现报告（`B17`）。
4. **默认零 AGPL 镜像栈最后一步**：将 `docker-compose.yml` 与 Helm 内置依赖默认镜像从 `pgsty/minio` 切至 `SeaweedFS`（Apache-2.0），并提供零 AGPL 默认配置包（`pgvector/pgvector:pg17` + `postgres_fts` + `valkey:8.1` + `seaweedfs`）。

---

## 六、维度六：市场竞争力重估（`cd0045b+` 对比主流开源知识库）

### 6.1 核心竞争力跃升点
相比 `9246348` 初审阶段，`cd0045b+` 在**产品接入与生态门槛**上完成了 5 项关键跃升：
1. **OpenAI 兼容 `/v1` 门面 + 完整 TS/Python SDK**：企业现有 Dify / LangGraph / OpenWebUI / 自研业务系统可在分钟级直接接入，无需学习专有私有协议。
2. **零 AGPL 检索后端已代码级交付**：`SEARCH_BACKEND=postgres_fts`（含 `pg_trgm` CJK 加速）与 `opensearch` 直接拆除了“ParadeDB 阻断国产数据库 openGauss/KingbaseES 与云 RDS”的头号技术障碍。
3. **复杂 PDF 解析不再锁死 `pypdf`**：`ParserRouter`（MinerU / Docling / `generic_layout`）+ 进程隔离 PDFium/RapidOCR 补齐了此前面对 RAGFlow / WeKnora 时最大的解析短板。
4. **4 个零依赖企业参考插件开箱可参考**：飞书、企微、钉钉、Confluence/SharePoint（基于 `connector-plugin/v2` 分页+HMAC+`source_item_acl`）让“企业数据同步”从纸面协议变为可运行样板。
5. **交互体验与安全补齐**：实时流式 Token、XSS 安全 Markdown/GFM 渲染、CSP、跨副本取消与 `knowledgeprojection` 清晰边界收缩。

### 6.2 客群定位与胜率更新

| 客群细分 | 演进后胜率判断 | 胜负关键因素 |
| :--- | :---: | :--- |
| **1. 开发者 / 个人桌面** | 仍非目标（主动放弃） | 不做桌面端与可视化画布，保持克制（由 AnythingLLM / Dify / WeKnora Lite 覆盖）。 |
| **2. 通用中大型企业** | `10% → 25–30%`（明显改善） | OpenAI `/v1` + 4 个主流参考插件 + MinerU 路由大幅缩小差距；但仍缺成品化 IM 机器人托管与团队背书。 |
| **3. 金融 / 政务 / 医疗直销** | `15% → 30%`（技术力已过关，招采卡组织背书） | 技术栈已完全具备 POC 领先实力；需通过**真实语料公开评测 + 默认零 AGPL 镜像 + ARM64/信创认证**以及合作渠道补齐主体信任。 |
| **4. 行业 ISV / SI 白标 OEM 内核（主攻赛道）** | **`60% → 75%+`（极具稀缺性优势）** | 市场上几乎唯一的 **MIT、数据库级 `FORCE RLS`、可插拔零 AGPL 检索、OpenAI `/v1` + MCP + 完整 SDK、含国密/审计链/PROV-O/法律保留/列式表引擎的 Headless 知识内核**。完成默认 `SeaweedFS` 镜像切换与 1–3 家种子 ISV 验证（`B11`）即可形成极强壁垒。 |
