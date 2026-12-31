# RAG Platform (`v0.17.0+`) 全库多维度架构与市场竞争力深度评估报告

> **评估视角与审计基线（2026-12-31 · 架构师 × AI 产品经理独立深审复核）**：
> - **演进基线追踪**：
>   - 初审基线：`v0.17.0`（`9246348`）
>   - 中期复盘基线：`cd0045b` / `f314456` / `b53846e`（早期摘要，存在显著自评偏乐观与漏扫项）
>   - 首轮 6 路实证审计基线：`6aa09c1`（定位 8 项 P0 与 15+ 项高危 P1）
>   - 阶段 1 + 阶段 2A 修复合入态：`5891b4b` / `bf84ae9` / `b78d2a8` / `91446eb` / `bbcee27` / `9e3b57b`
>   - **本轮独立零盲区复审基线**：**`origin/main` `9e3b57b`** — 不轻信前版报告“已闭环”声明，对全库 **~37.9 万行** 源码及全部阶段 1 / 2A 修复提交执行 **6 路并行子智能体逐行对抗审计 + 独立源码交叉复核 + AST 级静态度量 + 2026 年底主流开源竞品独立情报核验**。
>   - **最新紧急止血与 P1 全量清零态（阶段 2A+ / 2A++ · 经 7 轮独立对抗式 Code Review 复核闭环）**：
>     - **阶段 2A+（6 项 P0 清零，`7d6b862` 已过 GitHub Actions 6/6 全绿）**：修复全部 6 项 P0 级阻断缺陷并经对抗 Code Review 清零 11 项高/中危发现。
>     - **阶段 2A++（24 项 P1 全量清零）**：通过两波并行多智能体修复（Wave 1 五路隔离工作树 + Wave 2 主工作区收尾接线，共 **190 个文件**）+ **6 轮独立对抗式 Code Review**（逐批拦截并修复 60+ 项深层边界缺陷：如 SQL 注释/UNION 注入绕过、AB-BA 锁死锁、Redis 哈希泄漏、多轮本地预算自锁、失败异步任务重试命中旧终态事件、实时 delta 尾部补齐、`mcp_remote_test` `-race` 竞态等），已将第 6.3 节 **全部 24 项 P1 清零**（注：P1-23 ③ 默认 Compose/Helm 切离 `paradedb`/`minio`/`mc` 按架构契约保留至阶段 2B，以免打破现有 `m0`/`m4`/`m13` 验收栈，但已补齐全仓 Digest 锁定、MIT 协议统一及 `check_image_pins.sh --strict-no-agpl` 门禁）；全栈多环境实机核验全绿。
> - **审计方法**：全库静态耦合/复杂度/冗余脚本度量 + 6 路并行源码审计（核心架构与控制面 / 入库·DocReader·TableHouse·连接器 / 检索·向量·对话·模型·投影 / 安全·多租户 RLS·AuthZ·合规 / Web 前端与 TS·Python SDK·OpenAPI / 部署·Helm·CI·供应链·脚本·评测）+ 所有新发现 P0 缺陷直接源码二次核验。
> - **关联文档**：[零 AGPL 解耦与 Headless 内核蓝图](zero-agpl-and-headless-kernel-blueprint.md)、[竞品对比说明](../comparison.md)、[ROADMAP.md](../../ROADMAP.md)、早期快照 [architecture-review.md](architecture-review.md)。

---

## 一、执行摘要与六维校准评分卡

### 1.1 项目最新工程规模画像（`HEAD 9e3b57b` 实测）

| 代码 / 资产类别 | 生产文件 / 行数 | 测试文件 / 行数 | 合计 / 关键特征 |
| :--- | ---: | ---: | :--- |
| **Go 核心后端 & CLI** | 429 文件 / `136,036` 行 | 357 文件 / `99,105` 行 | **`235,141` 行**（测试占比 **`42.1%`**）；12 个 `cmd/` 二进制；22 个直接依赖；179 路径 / 232 OpenAPI 操作 |
| **TypeScript / TSX（Web + TS SDK）** | 108 文件 / `54,793` 行 | 62 文件 / `11,878` 行 | **`66,671` 行**（含 `web/` 与 `sdk/typescript/` **两份逐字节重复**的 `12,913` 行 / `398,675` 字节 `generated.ts`） |
| **Python（服务 + SDK + 插件 + 脚本）** | 58 文件 / `26,789` 行 | 18 文件 / `8,036` 行 | **`34,825` 行**（`docreader`、`tablehouse`、`sdk/python`、`examples/connector-plugins`、`scripts/`） |
| **Shell / SQL / YAML 工程资产** | 244 文件 / `42,506` 行 | — | 69 个 `.sh`（`17,254` 行）+ 111 个 `.sql`（`3,784` 行，`0001`–`0067`，82 张活动表 / 76 张 RLS 表）+ 64 个 YAML（`21,468` 行，含 `13,589` 行 OpenAPI） |
| **全库合计与供应链画像** | **839 生产文件 / `260,124` 行** | **437 测试文件 / `119,019` 行** | **总计 `379,143` 行**（较 `6aa09c1` 净增 ~6,000 行）；Go/Py/Web 运行时依赖无 AGPL/SSPL；5 个 GitHub Workflow 共 **92 处 `uses:`（12 个 Action）100% 锁定 40 位 Commit SHA**；但默认交付镜像仍含 AGPL，且 `packages/mcp-npm/package.json` 存在 `Apache-2.0` 协议元数据冲突 |

### 1.2 六大评估维度校准评分卡（全周期演进对照）

> [!IMPORTANT]
> **本轮独立深审、P0 止血与 24 项 P1 全量清零总结**：阶段 1（`5891b4b`）与阶段 2A（`b78d2a8`/`91446eb`）扎实闭环了一批核心能力，但前版报告将健壮性自评为 `8.5 / 10` 存在明显过乐观——本轮对抗审计在 `HEAD 9e3b57b` 新检出 **6 项 P0 阻断缺陷**与 **24 项高危 P1 缺陷**。随后经 **阶段 2A+（6 P0 清零）** 与 **阶段 2A++（24 P1 清零 + 6 轮独立对抗式 Code Review）**，全库在 Go（87+ 包 + 23 包 `-race`）、原生 PG17（`0001`–`0069` + RLS + GIN 计划）、Redis 7 Lua、DuckDB 1.1.3、Py 3.9/3.12、TS/Py SDK、Web（296/296）、EvalKit（108/108 + Integrity 100 分）与 5 套 Helm Profile 上全绿过门。下表客观呈现全周期校准得分（阶段 2B 默认零 AGPL 镜像栈切换、真实 PDF/扫描件实测报告与阶段 3 架构减法尚未提前计分）：

| 评估维度 | 初审 (`9246348`) | 首轮实证 (`6aa09c1`) | 独立复审 (`9e3b57b`) | 阶段 2A+ (6 P0 清零) | **阶段 2A++ (24 P1 清零后)** | 核心优势与当前短板（经源码与实机复核） |
| :--- | :---: | :---: | :---: | :---: | :---: | :--- |
| **1. 耦合度 (Coupling)** | 6.0 / 10 | 6.6 / 10 | 6.4 / 10 | 6.5 / 10 | **6.6 / 10** | ✅ `contracts/ports` + `contracts/authzscope` 零豁免；`uploads.go` 已将 S3 `AbortMultipart` 移出 DB 事务，`knowledgebase` 删 KB 通过 `SearchIndexCleaner` 端口后置清理 OpenSearch，`app.ChunkerForPolicy` 消除 Worker/App 双份漂移。<br>⚠️ 隐藏跨域 DB 表耦合（`provenance`/`accessreview`/`ingestion/inspector`）、`archtest/deps.go` 盲区、`application.go` 巨石装配仍待阶段 3 收敛。 |
| **2. 复杂度 (Complexity)** | 5.5 / 10 | 5.8 / 10 | 5.6 / 10 | 5.6 / 10 | **5.6 / 10** | ✅ 关键并发路径（`pipeline` 租约围栏、单事务原子 stale sweep/fail、统一 `mcpAskResultFromAnswer`）更规整；但 37.9 万行代码认知税、巨石文件、`knowledgeprojection` 冻结存量与 109 脚本需留待阶段 3 架构减法。 |
| **3. 冗余度 (Redundancy)** | 5.0 / 10 | 5.6 / 10 | 5.5 / 10 | 5.5 / 10 | **5.7 / 10** | ✅ 消除 Worker/App 默认分块器漂移、补齐 4 份 Nginx `/v1/` 一致性、统一 `citation.go` 与 `evalkit` 注入正则、消除 `dlp`/`compliance` 断连失步与 OpenAI/MCP 错误映射分叉。<br>⚠️ 双份 `12,913L` `generated.ts`、61 处 `HasTable()`、5 套 `RetrievalParams` 与 `useApiMutation` 低采纳率待阶段 3 清理。 |
| **4. 扩展性 (Extensibility)** | 6.5 / 10 | 7.0 / 10 | 7.1 / 10 | 7.1 / 10 | **7.5 / 10** | ✅ 打通 `OCR_VISION_MODEL`（`SupportsVision`）、解除 `newRoutingReranker` 默认屏蔽、新增 Cohere v1/v2 / TEI / vLLM / SiliconFlow / DashScope 多协议 Rerank、兼容 OpenAI o1/o3/gpt-5 推理参数与 `reasoning_content`、落地 `0069` 原生 PG17 中文 2-gram GIN 全文检索。<br>⚠️ 仍缺原生 Anthropic/Bedrock/Vertex/Azure、GCP/Azure 工作负载身份、HSM/PKCS#11/SDF 硬件密码机、Preset 8/10 运行时段、OFD/EML、SDK 治理面覆盖与 Web 白标 OEM 化。 |
| **5. 代码健壮性 (Robustness)** | 5.8 / 10 | 6.5 / 10 | 6.8 / 10 | 7.8 / 10 | **8.7 / 10** | ✅ **6 项 P0 + 24 项高危 P1 全部清零并经 7 轮独立对抗 Code Review 与全栈实机核验**：封死 `tenantdb/inject.go` 5+ 处绕过、TableHouse AST DoS 与 `lock_configuration=true`、Python 插件固定 IP 防 DNS 重绑定、Legal Hold 全链路覆盖、流水线全阶段租约围栏与向量迁移锁、Redis 预算水位+多轮预留+全 6 路径纳管、异步低 TTFT+DLP 安全实时流+原子重试与持久化取消、OpenAI/MCP 脱敏错误码、双端 SDK/Web SSE/Nginx 硬化、Digest 晋升+双架构 SBOM+`realistic` CI 门禁与 `b7a` 修复。<br>⚠️ 剩余为 P2 级工程债（`authz/policy_store` 规模化重构、MFA/TOTP、无 `DEV_AUTH` 真实 E2E）。 |
| **6. 市场竞争力 (Competitiveness)** | 6.2 / 10 | 7.1 / 10 | 7.2 / 10<br>*(ISV 7.9)* | 7.5 / 10<br>*(ISV 8.2)* | **7.9 / 10**<br>*(ISV/OEM 细分 **8.6**)* | ✅ 强监管治理 MIT 底座现已达到 **0 P0 / 0 阻断 P1** 水位，CI 已切至 `100/100` `realistic` 评测集、供应链实现单次构建 Digest 晋升+双架构 SBOM+全仓 MIT 统一，K8s 与安全审计 POC 主链路全面畅通。<br>⚠️ 冲击 9.0+ 仍需完成 **阶段 2B（默认零 AGPL 镜像栈切换 + 真实 PDF/扫描件公开实测报告）** 与 **阶段 3（HSM/OFD/白标化/架构减法）**。 |

### 1.3 前版报告（`9e3b57b` 旧版）失实与自相矛盾项纠偏清单

为防止团队基于失真基线误判上线节奏，下表列出经本轮源码逐行核验推翻或纠偏的前版报告关键陈述：

| 前版报告陈述 | 源码实测事实（`HEAD 9e3b57b`） | 影响级别 |
| :--- | :--- | :---: |
| “全部 P0 与高危运行态 P1 已收口，健壮性 `8.5 / 10`” | 实测存在 **6 项 P0**（含 `6aa09c1` 引入的 Helm `/readyz` 503 故障、Helm `pre-install` SA 死锁、`0066` 导致 `AuditStore.Purge` 失效、`0066/0067` 审计链绕过、P0-2 仅修 1/3 路径、OpenSearch D4 ACL 越权）与 **24 项高危 P1** | **致命误判** |
| “P0-2：`reparseVersion`/重建表/新版上传全部零停机切换” | **仅 `reparseVersion` 实现后台影子构建**；`RebuildTables`（[lifecycle_history.go](../../internal/ingestion/lifecycle_history.go#L338-L378)）与新版上传 `storeVersion`（[service_version.go](../../internal/ingestion/service_version.go#L325-L369)）**仍立即将现网分块/证据置 `STALE`、清空 Parquet 并改写 `documents.status=STORED`** | **P0 失实** |
| “Go S3 已支持 AWS/GCP/Azure 云工作负载身份（IRSA/WI）” | [storage/s3.go](../../internal/platform/storage/s3.go#L509-L560) `workloadIdentityProvider` 仅封装 `EnvAWS` + `IAM`，**仅支持 AWS（EKS IRSA/ECS/IMDS），零 GCP/Azure 支持** | **能力夸大** |
| “`tablehouse` 已启用 `lock_configuration=true`” | 全仓 `services/tablehouse/` **不存在 `lock_configuration`**（仅存在于旧版 Markdown 报告中） | **事实虚构** |
| “阶段 2A `vector/search.go` / `postgres_fts.go` / `modelregistry` Redis Lua 已彻底闭环” | `vector/search.go:343` 阈值裁剪与空库仍触发二次全扫且 `0.7.x` `ef_search=40` 召回塌陷；`postgres_fts.go` 仅救空格分词 2 字词且引发全库堆扫描；`budgets.go` 存在 DB-Redis TOCTOU、Redis 宕机 3× 超时降级、`ocr.go:333` 空 `requestID` 跳过 Lua 预占、6 处模型路径漏计费 | **过乐观** |
| “Helm `migrate-job` 与 `databaseMaxOpenConns=8` 核心已修复” | 未发现生产 `pre-install` 缺少 `ServiceAccount` 死锁；`seed-job.yaml:9` 漏改仍锁 `pre-install`；`post-install` 迁移导致 `api`/`worker` 在空库先启动；`values.yaml:71` 误称 PG 默认 `max_connections=300`（实为 100） | **P0 漏检** |
| 报告内部多处自相矛盾（正文第 5/7 节仍称缺 `linux/arm64`；章节标题分数 `7.2`/`8.1` 与总表 `7.5`/`8.5` 不符；`54` 处 Action 实为 `92` 处；`Preset` 死字段为 `8/10` 而非 `5`；`cancel_pubsub.go` 并非 Sentinel 重复；`sdk/typescript` 使用 `node:test` 而非 Vitest） | 已在本版报告全面核准并统一至 `9e3b57b` 精确代码实测值 | **文档一致性** |

> **核心架构定性结论**：`rag-platform` 拥有开源 RAG 领域极为稀缺的**强监管纵深治理基因**，但当前真实工程水位处于 **“安全底座已成型、核心主链路仍有 6 项上线阻断 P0、架构债开始反噬交付质量”** 的关键拐点。当前第一要务是设立 **“阶段 2A+：6 项 P0 + 高危运行态 P1 紧急排雷”**（预计 1.5–2 周），再依次推进 **阶段 2B（零 AGPL 默认交付 + 诚实评测过门）** 与 **阶段 3（架构减法 + OEM 商业化扩展口）**，**绝不能在 P0 未清零前横向叠加新功能**。

---

## 二、维度一：代码实现耦合度分析（Coupling — `6.4 / 10`）

### 2.1 显著架构优势（经源码验证）
- **核心端口依赖倒置零豁免锁死**：[internal/contracts/authzscope/scope.go](../../internal/contracts/authzscope/scope.go) 抽离后，`RuleContractsNoDomain`（[deps.go](../../internal/archtest/deps.go#L81-L87)）保持零特赦，底层向量/存储适配器不再传递耦合领域包。
- **表级租户清单与迁移严密对齐**：72 张主租户表（`tenantdb.TenantTables()`）+ 4 张子表 = 76 张 RLS 表与 `0001`–`0067` 迁移保持 100% 映射一致，无遗漏新表。
- **局部高内聚样板**：`internal/dlp`（零原生 SQL）、`internal/transport/mcpserver`（零 DB 依赖）、`web/src/components` 对 `features`/`pages` 保持零反向依赖（仅 `utils/` 存在 3 处 `import type` 单向引用 `api/types`）。

### 2.2 量化耦合热点与架构盲区（主要短板）

#### 1. Go 包扇入/扇出与 ORM 渗透度量（`9e3b57b` 实测）
| 耦合指标 | 实测值 | 核心热点包 |
| :--- | :---: | :--- |
| **直接导入 `gorm.io/gorm` 的包** | **42 个** | 25 个领域包 + 4 个 `cmd/` + 13 个平台包，数据访问 SQL 直接内联在领域服务层 |
| **直接导入 `persistence/models` 的包** | **37 个** | 含 `internal/transport/views`（8 个文件），ORM 持久化模型穿透至传输视图层 |
| **最高扇出（Efferent Coupling `Ce`）** | **`54`** | `internal/app` (`54`)、`internal/httpapi` (`37`)、`internal/transport/views` (`27`)、`internal/knowledgeprojection` (`25`)、`internal/ingestion` (`23`)、`cmd/worker` (`19`)、`internal/conversation` (`17`)、`internal/retrieval` (`14`)、`internal/datasource` (`13`) |
| **最高扇入（Afferent Coupling `Ca`）** | **`40`** | `tenantdb` (`40`)、`persistence/models` (`37`)、`apperror` (`37`)、`authz` (`22`)、`status` (`15`)、`contracts/model` (`14`)、`contracts/metrics` (`12`) |

#### 2. 隐藏的“数据库表级跨域耦合”与事务内外部 I/O 耦合
由于 42 个包直持 `*gorm.DB` 与 `models`，大量领域服务绕过 Go 包边界直接读写他域表，甚至绕过索引同步与领域不变量：

| 领域包 | 跨界访问 / 越权写入他域表 | 已引发或潜伏的架构故障 |
| :--- | :--- | :--- |
| **`internal/datasource`** | [acl_mapping.go](../../internal/datasource/acl_mapping.go#L608-L688) 直读 `departments`/`scim_groups`/`memberships`/`users` 并直改 `folder_acl_entries`、`document_source_acls`、`documents.source_acl_enforced`（[L1224](../../internal/datasource/acl_mapping.go#L1224)/[L1246](../../internal/datasource/acl_mapping.go#L1246)）；[worker.go](../../internal/datasource/worker.go#L156-L162) 直改 `knowledge_bases.acl_version` | ① **直接酿成 P0-6**：直改 `documents.source_acl_enforced` 未通知 `ingestion`/OpenSearch，致 OpenSearch 权限越权放行或锁死；<br>② **事务内耦合外部 I/O**：[worker.go](../../internal/datasource/worker.go#L785-L812) 在 `tenantdb.InTx` 内调 `TombstoneExternal` 执行 OpenSearch 删除，外层事务因租约丢失回滚即脑裂 |
| **`internal/provenance`** | 直读 **14 张外部表**（`messages`、`conversations`、`message_citations`、`knowledge_bases`、`table_assets`、`chunks`、`chunk_revisions`、`document_versions`、`documents`、`pipeline_runs`、`evidence_packages`、`stage_runs`、`connector_items`、`audit_logs`）并直写 `audit_logs` | 上游任一表结构变更即牵连；**隐性绑定 `models.EvidencePackage`**（[builder_answer.go](../../internal/provenance/builder_answer.go#L47)），导致当前无法直接关闭 `worker_embed.go` 的 `EvidencePackage` 冗余大 JSON 写入 |
| **`internal/accessreview`** | [findings.go](../../internal/accessreview/findings.go) 直读 **10 张外部表**；[revocation.go](../../internal/accessreview/revocation.go#L122-L178) 直改 **5 张外部表**（`knowledge_base_members`、`knowledge_bases`、`folder_acl_entries`、`api_keys`、`scim_tokens`）+ 直写 `audit_logs` | 绕过 `identity` / `knowledgebase` 领域服务，且遗漏 `document_source_acls` / 部门 / SCIM 组复审面 |
| **`internal/ingestion`** | [inspector.go](../../internal/ingestion/inspector.go#L100-L207) 直查 4 域表（`projection_*`、`sync_runs`、`answer_jobs`、`memberships`）；[reconcile.go](../../internal/ingestion/reconcile.go#L177-L213) 联查 `projection_*`；[worker_embed.go](../../internal/ingestion/worker_embed.go#L47-L50) & [ocr_review.go](../../internal/ingestion/ocr_review.go#L415-L417) 硬编码 `embedding_migrations` 状态字面量；[uploads.go](../../internal/ingestion/uploads.go#L436-L453) 在 DB 事务内调用 S3 `AbortMultipart` | 与平级域共享可变状态机字面量；KB 删除事务若回滚，S3 分片已被不可逆销毁 |
| **`internal/identity`** | [departments.go](../../internal/identity/departments.go#L418-L429) & [departments_sync.go](../../internal/identity/departments_sync.go#L195-L237) 直删 `folder_acl_entries`、`document_source_acls`；[local_admin.go](../../internal/identity/local_admin.go#L206-L214) 直改 `authorization_revisions` | 跨域 ACL 清理逻辑散落，且未走统一权限变更端口 |

#### 3. 静态架构与租户门禁（`internal/archtest`）的 6 处盲区
1. **公开 `contracts/` 反向依赖 `internal/`**：`deps.go` 不扫描根目录 `contracts/`，放任公开包 [contracts/tasks/tasks.go](../../contracts/tasks/tasks.go#L11) 导入 `internal/contracts/evidence`，破坏 Go 的 `internal` 封装边界。
2. **`internal/transport/*` 脱离门禁**：`RuleTransportModels` 仅检查 `internal/httpapi`，放任 [internal/transport/views](../../internal/transport/views/) 在 **8 个生产文件**直引 `persistence/models`。
3. **领域层直引未纳管适配器**：`RuleDomainAdapter`（[deps.go](../../internal/archtest/deps.go#L65-L71)）仅拦截 5 个平台包（`llm`/`vector`/`docreader`/`storage`/`queue`），漏掉了 `internal/platform/search` 等 20+ 平台包，致使 **[internal/retrieval/ports.go](../../internal/retrieval/ports.go#L9) 直接导入 `internal/platform/search`** 未被检出。
4. **`internal/config` 无反向约束 + `knowledgebase` 特赦**：[internal/config/retrieval.go](../../internal/config/retrieval.go#L11) 反向导入领域包 `internal/retrieval` 及 6 个平台包；[deps.go](../../internal/archtest/deps.go#L89) 仍为 `internal/knowledgebase -> internal/config` 留有唯一领域特赦；[contracts/authzscope/scope.go](../../internal/contracts/authzscope/scope.go#L86-L142) 在“无 DB 契约包”内嵌入原始 PG/GORM SQL。
5. **静态租户门禁多处假阴性**（[tenancy.go](../../internal/archtest/tenancy.go#L502-L854)、[gorm_tenancy.go](../../internal/archtest/gorm_tenancy.go#L101-L403)）：动态拼接 SQL 与 `fmt.Sprintf` `Args[1:]` 静默跳过；多表 `JOIN` 单布尔 `hasTenantID`（含 `ON a.tenant_id = b.tenant_id`）即放行全句；`INSERT INTO t (tenant_id) SELECT ...` 跳过 `SELECT` 子句；拆变量 GORM 链、隐式 `db.Find(&docs)`、`tenantChildTables` 不可见；`pointKeyPredicate` 放行按主键跳过 `tenant_id`（甚至 `id = ? OR 1=1`）；白名单仅按 `(file, table)` 匹配导致同文件新增语句继承豁免。
6. **`authorization.go` 为行级字符串匹配而非 AST**：多行 `.Authorize(` 或注释即可绕过扫描。

#### 4. 上帝组合根、冻结模块纠缠与 TableQA 四处割裂
- **`internal/app` 组合根膨胀与全局状态污染**：[application.go](../../internal/app/application.go#L62-L111) 已达 **1,002 行**（`Application` **37 个导出字段**、`infraDeps` 31 字段、**18+ 次后置 `Set*` 回调**），在 `Open()` 中无回滚改写 **5 个进程级全局单例**（`tenantdb`、`cryptoagile`、`persistence`、`egress`、`datasource`）；且 `RoleWorker` 仍初始化 `ConfigPreview`/`ConfigHealth`/`AccessReview`/`Provenance`/`Tenant` 等纯 API 服务。
- **已冻结 `knowledgeprojection` 仍空耗运行时并锁表**：尽管 Owner Decision #2 已将其冻结为默认关闭，实际并无运行时禁用开关——直接导入 `internal/knowledgeprojection` 的非投影生产 Go 文件为 **7 个**（另加 4 个 `ingestion` 文件导入 `projectionintent`，共 **11 个非投影生产文件**，加上测试与注释为 17 处）：
  - `cmd/worker` 无条件启动 `projection_outbox` 轮询协程（[cmd/worker/main.go](../../cmd/worker/main.go#L225-L227)）、订阅 `QueueProjection`（[L240](../../cmd/worker/main.go#L240)）、每周期采集指标并执行 **4 轮 PG 维护查询**（[L686-L729](../../cmd/worker/main.go#L686-L729)）；
  - 每次文档入库仍全量加载父子分块序列化写入 `evidence_packages` 大 JSON（[worker_embed.go](../../internal/ingestion/worker_embed.go#L238-L262)）；每次文档删改仍对 `knowledge_projection_states` 加 `FOR UPDATE` 行锁写入 `projection_changes`（[projectionintent/intent.go](../../internal/projectionintent/intent.go#L113-L151)）。
- **TableQA 逻辑四处割裂**：分类与同义词在 `internal/tableqa/`、SQL 合成与列式执行在 `internal/ingestion/table_*.go`（2,177L）、引用与工具拼装在 `internal/app/tools.go`、DuckDB 沙箱在 `services/tablehouse/main.py`（1,996L），且 Go 与 Python 两侧数值/日期正则已发生货币符号漂移（`€`/`£`）。
- **交付层仍默认绑定 AGPL 镜像**：Compose 与 Helm 默认仍绑定 `paradedb/paradedb:v0.22.6-pg17`（AGPL-3.0，主备切换需 `ACCESS EXCLUSIVE` 阻塞式 `REINDEX` BM25）、`pgsty/minio`（AGPL-3.0）及 7 处脚本/健康检查硬编码 `mc`（AGPL-3.0）。

---

## 三、维度二：系统与代码复杂度分析（Complexity — `5.6 / 10`）

### 3.1 优势
- **文档与规范化基础较好**：`DESIGN.md`、`configschema` 参数目录、`internal/status` 枚举文档、OpenAPI 0 缺失 `operationId`。
- **前端工程分层与国际化严谨**：7 个认证路由、9/10 Admin 页签、6/6 Ops 页签已实现 `React.lazy` 懒加载；`zh-CN`（2,012L）与 `en-US`（2,008L）保持 **2,121 / 2,121 叶子 Key 100% 对齐**且 0 占位符错配；消息/会话列表使用 `@tanstack/react-virtual` 虚拟滚动。

### 3.2 高复杂度热点（`9e3b57b` 精确量化清单）

#### 1. 巨石包与超千行文件（较 `6aa09c1` 进一步膨胀）
经精确 Go 词法扫描，全库生产 Go 代码存在 **98 个超 120 行函数**（较 `6aa09c1` 的 91+ 增加，阶段 2A 新添 `buildAndStoreExportBundle` 229L、`checkAndReserveAtomic` 228L），最长生产函数为 [provo_jsonld.go](../../internal/provenance/provo_jsonld.go#L72) `buildAnswerGraphNodes`（413L）、[httpapi/auth.go](../../internal/httpapi/auth.go#L25) `registerAuthRoutes`（379L）、[config/config.go](../../internal/config/config.go#L169) `LoadFrom`（365L）、[conversation/answer.go](../../internal/conversation/answer.go#L292) `execute`（351L）、[httpapi/documents.go](../../internal/httpapi/documents.go#L19) `RegisterDocumentRoutes`（337L）、[retrieval/service.go](../../internal/retrieval/service.go#L198) `Retrieve`（304L）、[ingestion/service_version.go](../../internal/ingestion/service_version.go#L101) `storeVersion`（302L）。

| 模块 / 文件 | 生产行数 (`9e3b57b`) | 混杂职责与维护风险 |
| :--- | :---: | :--- |
| **`internal/ingestion/`**（45 文件） | **16,100+** | 上帝包：`Service` **26 字段**、`PipelineWorker` **23 字段**，混杂 6 个限界上下文（4 阶段流水线、版本/清理/法律保留、TableQA 2.2kL、目录与标签、OCR 审校台、分片上传 + 跨领域 `inspector.go`） |
| **`internal/knowledgeprojection/` + 配套包** | **9,864 生产 / 18,299 总行** | 仅 `knowledgeprojection` 占 8,559 生产 / 15,921 总行；加上 `projectionintent`/`relationstore`/平台包占 **18,299 行、18 张表、10 个迁移、22/179（12.3%）OpenAPI 路径与 30/366 Schema**，却处于冻结默认关闭态 |
| [contracts/httpapi/types.go](../../contracts/httpapi/types.go) | **2,426** | `contracts/httpapi/` 合计 4,186L，混杂 **101 个 `snake_case` 与 1,361 个 `camelCase`** JSON 字段；OpenAPI 路径参数亦存在 `{requestID}` vs `{requestId}` 漂移 |
| [internal/platform/docreader/external_parser.go](../../internal/platform/docreader/external_parser.go) | **2,190** | HTTP 传输、SSRF、3 家外部解析器轮询与适配、HTML/MD 表格解析、Tablehouse `SheetMeta` 合成全塞单文件 |
| [services/tablehouse/main.py](../../services/tablehouse/main.py) | **1,996** *(+583L)* | FastAPI、鉴权、S3 Parquet 物化、DuckDB 生命周期、手写 JSON-AST 沙箱与结构化查询全耦合于单文件（AST 复杂度飙升却仍留 5 处 DoS 绕过） |
| [internal/modelregistry/budgets.go](../../internal/modelregistry/budgets.go) | **1,944** *(+351L)* | 策略 CRUD、Redis Lua 与本地回退双预占引擎、多维 SQL 聚合、告警 LRU 去重、成本核算混于单文件 |
| [internal/httpapi/mcp_remote_*.go](../../internal/httpapi/mcp_remote_transport.go)（3 文件） | **1,624** | 依赖进程全局 `mcpRequestMetaStore`、合成 nonce 头与 2 个自定义 `ResponseWriter` 包装器绕行 `go-sdk/mcp` 会话上下文 |
| [internal/datasource/acl_mapping.go](../../internal/datasource/acl_mapping.go) & [worker.go](../../internal/datasource/worker.go) | **1,369 / 1,064** | 同步循环、游标、租约、跨表 ACL 解析、墓碑对账、法律保留混杂 |
| [internal/conversation/answer.go](../../internal/conversation/answer.go) | **1,298** | 预检、配额、Query DLP、工具/流式分支、Output DLP、引用校验与 ACL 复核、原子持久化、标题生成全耦合 |
| [internal/embeddingmigration/service.go](../../internal/embeddingmigration/service.go) | **1,118** | 迁移状态机、HNSW 并发锁、分批 GC、审计与权限全塞单文件 |
| [sdk/typescript/src/client.ts](../../sdk/typescript/src/client.ts) | **1,101** | DTO 重导出、25 方法、重试/Abort 传输、原生+OpenAI 双 SSE 解析、重连状态机与 1 处死代码 `stream()` |
| [platform/search/opensearch.go](../../internal/platform/search/opensearch.go) / [retrieval/service.go](../../internal/retrieval/service.go) / [cmd/migrate/main.go](../../cmd/migrate/main.go) / [app/application.go](../../internal/app/application.go) | **1,096 / 1,084 / 1,047 / 1,002** | 各自承担超载编排职责（`migrate` 内嵌 500L 手写 PG SQL 词法器） |
| 前端巨石组件：[MarkdownAnswer.tsx](../../web/src/components/MarkdownAnswer.tsx) / [ChatConversation.tsx](../../web/src/components/ChatConversation.tsx) / [KbDocumentsTab.tsx](../../web/src/features/documents/KbDocumentsTab.tsx) / [DocumentPage.tsx](../../web/src/pages/DocumentPage.tsx) / [ModelProvidersTab.tsx](../../web/src/features/models/ModelProvidersTab.tsx) / [LegalHoldsTab.tsx](../../web/src/features/admin/LegalHoldsTab.tsx) / [ComplianceHardeningTab.tsx](../../web/src/features/admin/ComplianceHardeningTab.tsx) | **522–881** | `LegalHoldsTab` 单个组件含 **25 个 `useState`** 混装 3 域；`ComplianceHardeningTab` 含 **20 个 `useState`** 混装 3 域；`KbDocumentsTab` 含 18 `useState` + 6 弹窗；`ChatConversation` 含 16 `useState` + 7 `useEffect`；`MarkdownAnswer` 881L 手写 CommonMark/GFM 解析器（在极端未闭合 `[` + `](` 下仍存 `O(N²)` 扫描） |

#### 2. 配置、状态机、运维面与前端打包的系统性复杂度
- **配置面过载与校验不对称**：`.env.example` 含 **298 个唯一键**（826 行）；`internal/config` 读入 **258 个环境变量**（仍有 9 个 Go 变量如 `S3_USE_WORKLOAD_IDENTITY`、`CHUNK_STRATEGY` 缺失于 `.env.example`）；Helm `values.yaml` 有 **89 个 `.env.example` 变量（67 个 Go 配置项）无一等字段**，且 **`docreader-deployment.yaml` 甚至不支持 `extraEnv`/`extraEnvFrom`**；组件校验按角色割裂（`worker` 跳过 `Auth`/`Retrieval`/`Rerank`/`PromptTemplateDir`，直接引发 P1 生产默认密钥漏检；`api` 跳过 `Chunk.Validate`；`adminctl` 跳过 `Compliance`）。
- **9 + 3 套重叠的异步状态机**：[internal/status/status.go](../../internal/status/status.go#L94-L166) 声明 9 套重试/租约机制但 `Transitions` 仅用于文档/测试、未在运行时强制；此外 `datasource/worker.go`、`ingestion/uploads_complete.go`、`embeddingmigration/service.go` 另行手写 3 套私有租约/对账逻辑。
- **二进制与脚本蔓延**：12 个 `cmd/` 二进制（5 个独立初始化配置/DB 的运维 CLI）；`scripts/` 达 **109 个文件 / 31,792 行**（70 活跃 18,157L + 39 归档 13,635L），`Makefile` 仍有 **37 个目标**（含顶层 `make acceptance`）指向 `scripts/archive/acceptance/`。
- **失效的 AntD v5 分包配置**：[web/vite.config.ts](../../web/vite.config.ts#L16-L28) 仍按 `rc-tree`/`rc-table`/`rc-field-form` 切包，但项目已升级 `antd@6.6.8`（全量迁至 `@rc-component/*`），导致规则全部失效、`vendor-antd-table` 膨胀至 456 KB。

---

## 四、维度三：冗余度分析（Redundancy — `5.5 / 10`）

> **评估原则**：严格区分 **（A）有意识的纵深防御/容错架构冗余（加分项）** 与 **（B）浪费型代码/契约/配置重复（扣分项，且已多处诱发真实生产 Bug）**。

### 4.1 健康防御型架构冗余（核心加分项）
1. **4 层多租户纵深隔离**：应用层 RBAC/目录/源文档 ACL + `tenantdb` ORM 作用域拦截 + PostgreSQL 76 表 `ENABLE+FORCE RLS` + CI `checktenancy` 静态门禁（加 API+Worker 对称 `rag_app`/`rag_maintenance` 双连接池）。
2. **多通道检索与优雅降级**：向量 + 可插拔全文并行召回（单通道失败/panic 降级）、Rerank 熔断降级 RRF、外接 MinerU/Docling 失败回退本地 DocReader、离线 OCR `RapidOCR -> Tesseract 5`（预留 30% 超时预算自动回退）+ 隔离 Warm 子进程防 C++ 崩溃污染主进程、限流 Redis 故障降级本地内存。
3. **模型与异步容错冗余**：KB 级 Chat / OCR 最多 5 级回退链（`turnOutputGuard` 锁死已吐字节后禁止中途切模型）、Transactional Outbox（`SKIP LOCKED`）+ 带心跳 `TaskInbox` 租约 + `Reconcile`、Valkey Sentinel 与 Helm HPA/PDB。
- **但仍存在 6 处可用性/观测单点（SPOF）**：① `ha.compose.yml` 中 `docreader`/`tablehouse`/`api-lb`/`s3-lb` 均为单副本且共用单机 WAL 卷，手动切主需阻塞式 `REINDEX` BM25；② `ha.compose.yml` 设 `DATABASE_MAX_OPEN_CONNS=15` 却未调高 PG 默认 `max_connections=100`（2 API + 2 Worker 已占 **92/100** 连接）；③ 零 PostgreSQL 只读副本读写分离路由；④ Embedding 与 Rerank 无多上游回退链；⑤ 熔断器为进程内内存态（8 Pod HPA 下各自独立打爆故障上游）；⑥ Helm `bundledDependencies` 硬编码 `replicas: 1` + `emptyDir: {}`（重启即丢数据），且 `watchDBPool` 仅监控 API 主池，对 API 维护池与 Worker 双池完全失明。

### 4.2 浪费型工程冗余（主要失分点与已触发故障）

| 冗余类别 | 实测规模与精确落点 (`9e3b57b`) | 已暴露的工程与生产危害 |
| :--- | :--- | :--- |
| **1. 6–7 层 DTO 与契约镜像税** | `models/` → 领域模型 → `transport/views/`（**4,511L** 非测代码）→ `contracts/httpapi/`（**4,186L**）→ `openapi.yaml`（13,589L，但 **203/346 = 58.7%** Schema 缺 `required` 迫使前端再写 656L `types.ts` `DeepRequired` 包装）→ **`web/src/api/generated.ts` 与 `sdk/typescript/src/generated.ts` 两份逐字节相同的 `12,913L` 文件（`25,826L` 重复）** + `datasource/types.ts`（480L）；`RetrievalParams` 存在 **5 个实体结构体 + 2 个覆盖结构体** | 新增 1 个接口需改 7–9 个文件；`EmbeddingMigration.tsx` 甚至绕过 `generated.ts` 手写类型副本；Web 与 TS SDK 靠 `Makefile` `cp` + `cmp -s` 维持同步 |
| **2. 61 处生产 `HasTable()` 探针 + 7 套表缓存** | 生产 Go 代码共 **61 处 `.HasTable(`**（含 `internal/identity` **26 处未缓存调用**，每次 OIDC/LDAP 登录与 SCIM 操作均直查 `information_schema`；`internal/ingestion` **22 次调用跨 17 行**全未缓存；`internal/authz` 并存 3 套查表逻辑且 `Purge` 每次未缓存查 3 次） | 仅为迁就 SQLite 单测缺失表结构，让生产 PG 高频热事务持续承担元数据查询税（且 `accessreview` 在 `hasTable=false` 时 fail-open） |
| **3. 跨包基础设施复制粘贴与真实 Bug 复制** | ① [dlp/invalidation.go](../../internal/dlp/invalidation.go)（280L）与 [compliance/invalidation.go](../../internal/compliance/invalidation.go)（280L）**逐行克隆**，**同时继承两大生产 Bug**（`pubsub.Receive` 启动卡死 + Redis 瞬断后协程永久退出不再重连）；加 `authz/policy.go`、`ratelimit/redis.go`、`queue/asynq.go` 共 **5 处独立 Redis/Sentinel 构建器**（注：`cancel_pubsub.go` 注入 `UniversalClient` 且已修重连，非重复项）；<br>② **4 处 SSRF IP 拦截**（`egress.go`、`config.go`、`external_parser.go`、`datasource/fetch.go` + Python `common.py`）规则互异（`common.py` 缺 IP 固定致 DNS 重绑定，`fetch.go` 遇双记录不 fail-closed）；<br>③ **Python SDK `client.py` (932L) 与 `async_client.py` (712L)** 手工镜像全部 25 个公开方法与 SSE 解析；<br>④ **4 套检索 SQL 可见性/标签模板**（`expand.go` 已漂移漏 `d.status='EVIDENCE_READY'`）、**2 套 HNSW 索引管理器**（`index.go` 仍双写无人读取的旧 `chunks.embedding` 列，每次 N 条独立 `UPDATE`）、**2 份逐行相同的 `SortCandidates`**、**2 套手写 PG SQL 词法器**（`migrate` vs `tenancy`）、**2 套审计加密初始化**（`adminctl` vs `app`） | 漏洞修一漏三（本次即实测发现 4 套 SSRF、2 套 HNSW、4 套检索 SQL、2 份 PubSub 均已出现不同程度的安全与行为漂移） |
| **4. 5 路 SSE 解析器语义分叉** | `web/src/api/{client,answerStream}.ts`、TS SDK 原生 & OpenAI、Python SDK Sync & Async 共 5 条流式路径 | Web 缺失 `Content-Type` 校验、用 `.trim()` 破坏 WHATWG 空格规则、吞掉坏 JSON、丢弃 `sequence=0`、死 404 恢复逻辑、泄漏旧 `postError`；Python 吞掉 EOF 截断且漏判带 `type` 字段的 OpenAI `event: error`；TS/Py OpenAI 流对未收到 `[DONE]` 的干净断流静默成功 |
| **5. 4 份 Nginx 配置与 5 处配置默认值漂移** | ① `web/nginx.conf`、Helm `web-configmap.yaml`、`deploy/tls/nginx.conf`、`deploy/tls/gm/tengine-gm.conf` 四份并存，**后两份漏抄 `/v1/` 路由直接导致 TLS/国密下 OpenAI API 返回 `index.html`**；<br>② `.env.example` / `config.yaml` / `configschema` / 内置 Preset / Helm `values.yaml` 五处漂移（`vector_ef_search` 0 vs 40、`context_token_limit` 3000 vs 4000、`adjacent_expansion` 1/2 vs 0/0、切分 `900/120/0` vs `800/80/40`、**Worker 日志宣称 `token_aware` 但 `app/chunking.go` 默认落回 `NewRuneChunker`**） | 已从“代码不整洁”演变为真实线上功能故障与不可预测的检索/切分行为偏差 |
| **6. 前端与运维脚本样板膨胀** | `web/` 中 [useApiMutation.ts](../../web/src/api/useApiMutation.ts) 仅被 **5 / 39 个变更 UI 文件（12.8%，10 处调用）**采纳，其余 25 文件手写 **80 处 `message/toast.error`** 与 135 个 `try` 块；**63 个 `.sh` 脚本零共享公共库**（`fail()` 复制 36 份、`step()` 34 份、`psql*()` 28 份、`docker compose` 48 份） | 高频 UI/脚本改动成本居高不下 |

---

## 五、维度四：扩展性分析（Extensibility — `7.1 / 10`）

### 5.1 核心突破（优势）
1. **零 AGPL 全文检索与迁移过滤打通**：`SEARCH_BACKEND=paradedb|postgres_fts|opensearch` 工厂（[factory.go](../../internal/platform/search/factory.go)）与 `cmd/migrate` 后端感知过滤已通过原生 `pgvector/pgvector:pg17` 空库实测，移除对 ParadeDB `pg_search` 扩展的硬依赖。
2. **全栈 `linux/amd64,linux/arm64` 双架构容器交付（阶段 2A 落地）**：[Dockerfile](../../Dockerfile)、[Dockerfile.mcp](../../Dockerfile.mcp)、[web/Dockerfile.prod](../../web/Dockerfile.prod) 采用 `--platform=$BUILDPLATFORM` 原生交叉编译，5 个 OCI 镜像在 CI 与 Release 均覆盖双架构构建、架构校验与 Cosign 递归签名，打通信创鲲鹏/飞腾与 AWS Graviton 运行底座。
3. **Headless 协议骨架齐备**：OpenAI `/v1` 门面 + 21 工具 MCP（stdio / Streamable HTTP / SSE，含 `confirm=true` 写门禁与按 Key 工具白名单）+ `ParserRouter`（MinerU/Docling/`generic_layout` 热切与本地 17 格式回退）+ `connector-plugin/v2`。

### 5.2 限制商业化与生态扩张的 9 大扩展瓶颈

| 扩展面 | 现状瓶颈（`9e3b57b` 源码核验） | 商业 / 工程影响 |
| :--- | :--- | :--- |
| **1. 模型协议单一且关键路径断裂** | [providers.go](../../internal/modelregistry/providers.go#L25-L33) 仅支持 `openai_compatible`/`ollama`；**无原生 Anthropic Messages、AWS Bedrock、Google Vertex AI、Azure OpenAI**（`normalizeEndpoint` [L769](../../internal/modelregistry/providers.go#L769) 显式拒绝 `?api-version=`）；[llm/remote.go](../../internal/platform/llm/remote.go#L730-L753) 强制发送 `temperature:0` + `max_tokens`（**不兼容 OpenAI o1/o3/gpt-5 推理模型**）且流式丢弃 `reasoning_content`；**`OCR_VISION_MODEL` 端到端断裂**（[app/chat.go](../../internal/app/chat.go#L20-L27) 与 `providers.go:179` 未设 `SupportsVision`，部署级视觉 OCR 恒报 `vision_unavailable`） | 客户接入主流云模型或推理模型必须额外部署 LiteLLM/One-API；环境变量配置的视觉 OCR 不可用 |
| **2. Rerank 适配断裂且默认配置静默失效** | [app/routing.go](../../internal/app/routing.go#L314-L327) `newRoutingReranker` 在默认 `RERANK_SOURCE=none\|lexical` 下原样返回 `fallback`，**静默废除所有租户 BYOM Rerank 绑定**；且 [rerank/remote.go](../../internal/platform/rerank/remote.go#L110-L126) 硬编码 Cohere v1 `documents: [{"text":...}]` 与 `/health`，**不兼容 Cohere v2 / HuggingFace TEI / vLLM / SiliconFlow / DashScope** | 生产默认部署下租户级精排完全不生效，主流 Rerank 服务均无法直连 |
| **3. 向量库硬编码与检索后端不对称** | 向量召回 100% 硬编码 pgvector `halfvec`（无 Qdrant/Milvus/OpenSearch k-NN 抽象；`providers.go:618` 未校验 `halfvec` HNSW 4,000 维上限）；三套全文后端存在**分数标度错配**（`postgres_fts` 0..1 vs 无界 BM25 致共用 `keyword_threshold` 失效）与**字段不对称**（OpenSearch 搜 `heading_path^1.5` 与 wiki `title^2.0`，PG 后端仅搜 `content`）；`RelationStore.Graph` 全量加载进 Go 内存阻断图库扩展 | 千万级向量扩容与切换零 AGPL 检索后端时阈值与召回质量难以平滑迁移 |
| **4. 密码机、KMS 迁移与医疗 DLP 缺插件口** | [cryptoagile/sm2.go](../../internal/platform/cryptoagile/sm2.go#L20-L25) `SM2Signer` 是持有内存私钥的**具体结构体**，被 `app`/`persistence`/`secrets` 直接绑定，无 GM/T 0018 SDF / PKCS#11 / KMIP 抽象；[secrets/kms.go](../../internal/platform/secrets/kms.go) 为封闭 `switch` 且 `envelope_v3.go:76-78` 硬拒跨 KMS 供应商解密；[dlp/dlp.go](../../internal/dlp/dlp.go#L94-L103) 仅 RE2 正则（6 内置 + ≤32 自定义，且易被字母紧邻数字/全角/零宽字符绕过），无 NER / 词典 / PHI `Detector` 接口 | **卡死金融/政务密评三级（私钥不出硬件）**、跨云 KMS 迁移与医疗 HIPAA/PHI 实体脱敏 |
| **5. Preset 行业包 8/10 配置段形同虚设** | [presets/preset.go](../../internal/presets/preset.go#L62-L66) 硬编码 3 行业、仅内置 1 个通用包；[knowledgebase/service.go](../../internal/knowledgebase/service.go#L194-L213) 仅消费 `Retrieval` 与 `Chunking`，其余 **8 个段**（`Formats`/`Terminology`/`Permissions`/`Masking`/`Compliance`/`Evaluation`/`Connectors`/`Questions`）均未在运行时生效 | “行业差异是数据而非分支”目前仅落地检索/切分参数模板 |
| **6. MCP 与 SDK 生态摩擦大** | [mcpserver/server.go](../../internal/transport/mcpserver/server.go#L126-L150) 22 方法接口中 **18 个返 `any`**、1 个返 `[]map[string]any`，工具表封闭（`ListChanged: false`）；TS 与 Python SDK 均仅覆盖 **`23 / 232 (9.91%)`** OpenAPI 操作（13 个企业治理/运维 Tag 覆盖率 **0%**）；Python SDK 24/25 方法仍返裸 `dict[str, Any]`；TS SDK 仅 ESM 无 CJS 导出；双 SDK 均缺 `license`/`repository`/`publishConfig` 且 `release.yml` 未自动发布 npm/PyPI；无 Go SDK | ISV 集成治理控制面仍需手写大量裸 HTTP 客户端 |
| **7. 解析与 TableQA 格式/能力边界** | DocReader 覆盖 17 种格式，**缺失中国政务刚需 `.ofd`、金融审计刚需 `.eml/.msg`、旧版 `.doc/.xls/.ppt`、`.epub`/压缩包、音视频 ASR**；`external_parser.go` 新增第 4 家需改 5 处分支；`tablehouse` 仅支持单 Sheet 视图 `t`（无跨表 JOIN）且全列存 `pa.string()`；`tableqa` 仅硬编码 17 组同义词，`ClassifyWithFallback` 生产零调用 | 政务/金融真实语料与复杂财务多表分析受限 |
| **8. 连接器仅 Pull 且参考插件含生产雷区** | `connector-plugin/v2` 仅启动时加载（上限 32）、仅 Pull（无 Webhook/CDC/OAuth2 刷新/mTLS）、硬顶 5,000 条/次、`/v2/schema` 生产未使用；4 个参考插件默认 `useDemoData: true`、每页全量重爬 `O(P×N)`、飞书忽略子目录且权限失败回落 `default_acl`、SharePoint 仅站点级 ACL、钉钉/企微不递归子目录 | 距离开箱即用企业同步仍有显著工程鸿沟 |
| **9. 云身份与白标 OEM 适配缺口** | S3 工作负载身份**仅支持 AWS**（缺 GCP Workload Identity / Azure Managed Identity）；Web UI 无法子路径（`/rag/`）部署（无 Vite `base` / Router `basename`，5 处 `window.location.assign("/")` 硬跳根路径）、4 份 Nginx 写死 `X-Frame-Options: DENY` + `frame-ancestors 'none'` 阻断 iframe 嵌入，且存在 **117 处硬编码十六进制色值**与 **3 处 `web/src/` 个人仓库链接（`hzc19970630`）**、无运行时 `BrandConfig` 注入 | **直接阻断非 AWS 云原生免密部署与 ISV 深度白标 OEM 嵌入** |

---

## 六、维度五：代码健壮性与安全可靠性深度审计（Robustness — `6.8 → 7.8 / 10`）

### 6.1 经本轮源码逐行复核确认“真正扎实闭环”的阶段 1 / 2A 成果
以下防御与修复经本轮直接读码确认实现稳健，应予明确肯定：
- **Worker 双连接池 `NOBYPASSRLS`（原 P0-1）**：[application.go](../../internal/app/application.go#L318-L375) 为 `RoleAPI` 与 `RoleWorker` 均建立 `rag_app`（`NOBYPASSRLS`）+ 有界 `rag_maintenance` 双池，9 个跨租户服务精确接线维护池，7 个 Asynq 处理器与错误钩子及 `inboxlease` 均接入 `tenantdb.WithTenant`/`InTx`。
- **76 表 PG17 RLS 架构覆盖**：`0001`–`0067` 全部 76 张租户/子表均具备 `ENABLE+FORCE RLS` 与 `tenant_isolation`，[rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go#L147-L283) 逐表实测空租户 fail-closed 与跨租户隔离且 CI 禁 `t.Skip`。
- **DocReader 并发与沙箱硬化（原 P0-5 + 阶段 2A）**：`_SPOOL_WAIT_SLOTS` + `_grpc_max_workers()` 彻底消除回调死锁；`/readyz`/`/healthz` 精确感知卡死生产者；Warm 子进程池（`RLIMIT_AS=4096MB`、`RLIMIT_FSIZE=64MB`、`RLIMIT_CPU=750s`）、Zip 炸弹 1000× 比例与多级字节上限、安全 Expat XXE/深度防护（64 层）均已验证落地。
- **多项合规与并发核心原语**：Confluence 页+祖先多层 `restrictions.read` 交集与 fail-closed；`legalhold` 多密钥轮换验签与 `MaxExportBundleBytes`（`512MiB` 压缩+未压缩双上限）；`accessreview` 直接/部门（含祖先路径）/SCIM 组/凭据创建人禁自审批；`conversation/job_store.go` `SweepStale` PG EvalPlanQual 互斥；`cancel_pubsub.go` 握手超时与断线重连；`edgeproxy` 拨号失败立即 `CloseIdleConnections()`；`release.yml` 补齐递归 Cosign 签名与全栈验证作业。

### 6.2 本轮独立深审新发现的 6 项 P0 级阻断缺陷（阶段 2A+ 已全部修复并实测闭环）

> [!NOTE]
> 以下 **6 项 P0 缺陷均在 `HEAD 9e3b57b` 源码中逐行核验确认后，于本轮阶段 2A+ 立即完成代码修复与多环境实机回归验证**（87/87 Go 包单测全绿、原生 PostgreSQL 17 `0001`–`0068` 迁移与 17/17 真机 RLS/审计测试全绿、Helm 5 套 profile + `kubeconform -strict` + 9 项安全契约全绿）。

| 编号 | 状态 | 所属子系统 | 精确代码落点 | 原缺陷机理与阶段 2A+ 修复验证结果 |
| :---: | :---: | :--- | :--- | :--- |
| **NEW-P0-1** | **✅ 已修复** | **Helm API `/readyz` 永久 503 宕机** | [_helpers.tpl](../../deploy/helm/rag-platform/templates/_helpers.tpl#L167-L169)、[router.go](../../internal/httpapi/router.go#L380-L418)、[router_test.go](../../internal/httpapi/router_test.go#L114-L143) | **原缺陷**：Helm 注入 `dns:///<release>-docreader-headless:50051`，`probeTCP` 经 `url.Parse` 后 `parsed.Host==""`，`net.DialTimeout` 恒报错致 `/readyz` 永久 503。<br>**已修复**：新增 `extractProbeTarget` 正确解析 `dns:///`、`dns://authority/host:port`、`passthrough:///`、`ipv4:`、`ipv6:` 目标并补齐 `TestReadinessAcceptsGRPCResolverDocreaderTargets` 全绿。 |
| **NEW-P0-2** | **✅ 已修复** | **生产 `helm install` 死锁与迁移竞态** | [hook-serviceaccount.yaml](../../deploy/helm/rag-platform/templates/hook-serviceaccount.yaml)、[_helpers.tpl](../../deploy/helm/rag-platform/templates/_helpers.tpl#L70-L120)、[migrate-job.yaml](../../deploy/helm/rag-platform/templates/migrate-job.yaml)、[seed-job.yaml](../../deploy/helm/rag-platform/templates/seed-job.yaml)、[api-deployment.yaml](../../deploy/helm/rag-platform/templates/api-deployment.yaml)、[worker-deployment.yaml](../../deploy/helm/rag-platform/templates/worker-deployment.yaml)、[helm_lint.sh](../../scripts/helm_lint.sh) | **原缺陷**：生产 `pre-install` Job 绑定尚未创建的 `ServiceAccount` 致 600s 死锁；`secrets.create=true` 漏改 `seed-job.yaml` 且 `api`/`worker` 先于 `post-install` 迁移启动；`bundled` 忽略 `hooks.seed.enabled=false`。<br>**已修复**：新增专用 `pre-install,pre-upgrade`（weight `-20`）`hook-serviceaccount.yaml` 消除安装死锁；同步 `seed-job.yaml` 为 `post-install,pre-upgrade` 并为 `inline-secret`/`bundled` 统一通过 `needsInitMigrate` + `initMigrateCommand` 挂载尊重开关的 `wait-db-migrate`；修正 `values.yaml` PG `max_connections` 注释；`helm_lint.sh` 5 套 profile + `kubeconform -strict` + 9 项契约全绿。 |
| **NEW-P0-3** | **✅ 已修复** | **审计链防篡改绕过 + 跨租户审计抹除** | [0068_harden_audit_chain_heads_and_checkpoints.sql](../../migrations/postgres/0068_harden_audit_chain_heads_and_checkpoints.sql)、[m13_setup_rls_roles.sh](../../scripts/m13_setup_rls_roles.sh#L50-L85)、[audit_chain.go](../../internal/authz/audit_chain.go#L150-L245)、[audit_store.go](../../internal/authz/audit_store.go#L345-L360)、[audit_chain_test.go](../../internal/authz/audit_chain_test.go#L230-L285)、[rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go#L238-L370) | **原缺陷**：`rag_app` 拥有无 RLS `tenants` `DELETE` 权限可级联抹除任意租户审计；`audit_chain_heads` 无 `BEFORE UPDATE` 触发器且 `VerifyAuditChain` 不核验 `audit_chain_checkpoints`；`audit_chain_checkpoints` 可被维护角色 `TRUNCATE`/`DELETE`。<br>**已修复**：新增迁移 `0068` 与 `m13_setup_rls_roles.sh` 最小权限 `REVOKE` 剥离 `rag_app` 对 `tenants`/`users`/`platform_settings`/`seed_runs`/`audit_*` 的高危写删权限，增设 `audit_chain_heads_no_tamper`（单调 `last_seq` + 仅维护角色带守卫可改 `anchor_*`）与 `audit_chain_checkpoints_no_app_insert`，禁止全角色 `TRUNCATE` 检查点；`VerifyAuditChain` 强制核对 `audit_chain_checkpoints` 锚点哈希（单测与真 PG17 对抗测试全绿）。 |
| **NEW-P0-4** | **✅ 已修复** | **`AuditStore.Purge` 在 `enforce` 模式彻底失效** | [audit_store.go](../../internal/authz/audit_store.go#L105-L145)、[audit_test.go](../../internal/authz/audit_test.go#L203-L238)、[rls_runtime_test.go](../../tests/postgres/rls_runtime_test.go#L350-L380) | **原缺陷**：`Purge` 每租户删除事务误用 `s.db`（`rag_app`）被 `0066` 触发器 100% 拒绝。<br>**已修复**：每租户 `tenantdb.InTx` 清理事务及表探针统一切至 `s.maintDB()`（`rag_maintenance`，仍保持 `app.tenant_id` 与 `MustScoped` 租户边界），已通过 `TestPurgeAuditLogsUsesMaintenanceDBForPerTenantDelete` 与真 PG17 `rag_maintenance` 守卫删除+写检查点+推进锚点全流程验证。 |
| **NEW-P0-5** | **✅ 已修复** | **零停机重解析 2/3 路径仍造成现网搜索黑洞** | [lifecycle_history.go](../../internal/ingestion/lifecycle_history.go#L100-L435)、[service_version.go](../../internal/ingestion/service_version.go#L275-L450)、[reconcile.go](../../internal/ingestion/reconcile.go#L285-L296)、[reparse_test.go](../../internal/ingestion/reparse_test.go#L685-L920)、[worker_embed.go](../../internal/ingestion/worker_embed.go#L215-L226)、[chunk_revisions.go](../../internal/ingestion/chunk_revisions.go#L429) | **原缺陷**：仅 `reparseVersion` 影子构建，`RebuildTables` 与新版上传 `storeVersion` 仍提前将现网分块/证据置 `STALE`、删 Parquet 并把文档置 `STORED`。<br>**已修复**：`RebuildTables` 与 `storeVersion` 全部升级为对 `EVIDENCE_READY` 文档启用后台影子候选版本 + `StageIndex` 原子切换，失败零中断；同步补齐 `reconcile.go` 版本单调性、`reparseVersion` 并发影子上传冲突检测、`clearTombstone` OpenSearch 索引同步以及 3 处 Legal Hold 事务内 `tenantdb.WithTx` 防连接池自死锁（全部回归单测全绿）。 |
| **NEW-P0-6** | **✅ 已修复** | **OpenSearch D4 `source_acl_enforced` 越权放行与锁死** | [acl_mapping.go](../../internal/datasource/acl_mapping.go#L1150-L1250)、[worker.go](../../internal/datasource/worker.go#L555-L830)、[connectors.go](../../internal/datasource/connectors.go#L216-L290)、[lifecycle_deletion.go](../../internal/ingestion/lifecycle_deletion.go#L43-L165)、[d4_plugin_acl_test.go](../../internal/datasource/d4_plugin_acl_test.go#L1105-L1255) | **原缺陷**：`datasource` 翻转 `documents.source_acl_enforced` 与修改 `document_source_acls` 时未刷新 OpenSearch，导致越权暴露或永久隐藏；且 `reconcileTombstones` 在未提交事务内删 OpenSearch。<br>**已修复**：在 `ingestion.Service` 暴露 `SyncDocumentIndex` 与 `TombstoneExternalTx`/`FinalizeTombstone`；`syncItemACLOnly`、`persistSyncedMapping`、`ConnectorManager.Update`（`clearConnectorSourceACLsTx` 返回全部受影响文档 ID）及 `storeVersion` `source_acl_enforced` 升级路径均在提交后刷新 OpenSearch，且墓碑索引清理移至事务提交后执行（`TestSourceACLTransitionsRefreshExternalSearchIndex` 全绿）。 |

#### 阶段 2A+ 6 项 P0 修复后实机回归验证矩阵

| 验证维度 | 执行环境与命令 | 实测结果 |
| :--- | :--- | :--- |
| **Go 静态门禁** | `go vet ./...`、`cmd/checkdeps`、`cmd/checktenancy`、`cmd/openapi -check`（`golang:1.26-alpine`） | **4 / 4 全绿** |
| **Go 全量单元测试** | `go test -count=1 ./...`（含新增 6 项 P0 专项回归用例） | **87 / 87 含测包全绿（0 失败）** |
| **原生 PG17 迁移（`0001`–`0068`）与真机 RLS/审计测试** | `pgvector/pgvector:pg17`（零 `pg_search`）+ `SEARCH_BACKEND=postgres_fts` + `TENANT_RLS_MODE=enforce`；`cmd/migrate` + `CI=1 TEST_POSTGRES_URL=... go test -v -short -count=1 ./tests/postgres/...` | **`0001`–`0068` 一次通过；17 / 17 真机集成测试全绿（76 表 RLS + `0068` 审计对抗 + `rag_maintenance` 守卫清理全通）** |
| **Helm 5 套 Profile 与契约门禁** | `./scripts/helm_lint.sh`（`helm lint --strict` + `kubeconform -strict` 覆盖 `prod`/`airgap`/`bundled`/`inline-secret`/`bundled-noseed` + 9 项安全契约） | **5 / 5 Profile 全绿（0 错误）** |

### 6.3 全库 24 项高危 P1 级缺陷全景清单（阶段 2A++ 已全部修复并经 6 轮独立对抗式 Code Review 闭环）

> [!NOTE]
> 以下 **24 项 P1 缺陷** 已在阶段 2A++ 通过两波多智能体并行实施（Wave 1 五路隔离工作树 + Wave 2 主工作区收尾接线，共涉及 190 个文件）与 **6 轮独立对抗式 Code Review** 全部清零并完成全栈实机回归核验。唯一按既定范围边界留待阶段 2B 的子项为 **P1-23 ③（默认 Compose/Helm 切离 `paradedb`/`minio`/`mc`）**，其余全部子项（含全仓 Digest 锁定、MIT 协议统一与 `--strict-no-agpl` 门禁）均已交付验证。

#### A. 安全、多租户隔离与合规治理（6 项 P1 — 6/6 ✅ 已修复）
1. **✅ 已修复 — `tenantdb/inject.go` ORM 层租户隔离绕过**（[inject.go](../../internal/platform/tenantdb/inject.go)、[inject_test.go](../../internal/platform/tenantdb/inject_test.go)）：重构主表别名解析（处理 `ONLY`/空格 Schema/括号/注释）、大小写规范化 `catalogName`、`hasTenantPredicate` 严格匹配主表别名、补齐 `reflect.Map`/`clause.Values`/`Select`/`Omit`/非寻址结构体注入与 canonical `tenant_id` 归一化、修复 PG `$$...$$`/`E'\''`/`--\r`/末尾 `--` 词法状态机及 `CASE`/`UNION` 顶层 `OR` fail-closed 括号保护。
2. **✅ 已修复 — Legal Hold 事务内连接池自死锁 + 3 处剩余绕过**（[object_guard.go](../../internal/legalhold/object_guard.go)、[session_store.go](../../internal/conversation/session_store.go)、[lifecycle_retention.go](../../internal/ingestion/lifecycle_retention.go)、[application.go](../../internal/app/application.go)）：① 阶段 2A+ 已闭环事务内 `WithTx`；② `ObjectGuard` 完整识别 `tablehouse/tenant=.../doc=...`、`TableAsset` 父前缀/scheme、非版本键及目录穿越，空前缀 fail-closed；③ `PostgresSessionStore.Delete` 加 `FOR UPDATE` + 分批校验 `message_citations` 法律保留并已于 `application.go` 接线 `legalHoldConversationAdapter`；④ `PurgeTaskHistory` 分批校验受保留文档并加 `ESCAPE '!'` 保护。
3. **✅ 已修复 — Admin UI 保存 DLP 策略静默清空全部自定义规则**（[ComplianceHardeningTab.tsx](../../web/src/features/admin/ComplianceHardeningTab.tsx)、[compliance_types.go](../../contracts/httpapi/compliance_types.go)、[dlp/service.go](../../internal/dlp/service.go)）：后端 `CustomRules` 改为可区分缺失与显式空数组的 `*[]DLPCustomRule`（OpenAPI 3.0 合规），缺省保留现网规则；前端保存与测试均正确保留/传递规则并补齐预加载同步守卫（Web 回归测试 4/4 全绿）。
4. **✅ 已修复 — 身份同步权限滞留 & 误删 & OIDC 末代 Owner 降级**（[departments.go](../../internal/identity/departments.go)、[departments_sync.go](../../internal/identity/departments_sync.go)、[identity/service.go](../../internal/identity/service.go)）：① `UpdateDepartment` 解绑同步清理 `oidc`/`ldap`/`scim` 来源成员，`syncUserDepartmentsFromGroups` 全解绑不再提前返回；② `DeleteSCIMGroup` 校验兄弟 SCIM 组保护共享部门成员；③ `syncOIDCMembershipRole` 加事务锁与末代 Owner 保护；④ `denyUnmappedOIDCLogin` 同步吊销活跃 `api_keys`。
5. **✅ 已修复 — AuthZ Owner 提权 TOCTOU、`accessreview` 并发竞态 & `provenance` 受限元数据泄露**（[authz/membership.go](../../internal/authz/membership.go)、[accessreview/service.go](../../internal/accessreview/service.go)、[provenance/builder_answer.go](../../internal/provenance/builder_answer.go)、[provo_jsonld.go](../../internal/provenance/provo_jsonld.go)）：① `UpdateTenantMember`/`RemoveTenantMember` 进锁后重读 `isOwner`；② `DecideItem`/`CompleteCampaign` 加行锁与主体（含 APIKey/SCIMToken）成员锁；③ `provenance` 对非管理员已失权文档全面脱敏 `ContentHash`/`SizeBytes`/`ACLVersion`/`PackageID`/`QuoteSHA256` 等受限元数据。
6. **✅ 已修复 — `auditchain.go` 宽泛判错静默断链 + `Sign` 缺锁 + `worker` 生产漏检默认 JWT 密钥**（[auditchain.go](../../internal/platform/persistence/auditchain.go)、[config/config.go](../../internal/config/config.go)、[application.go](../../internal/app/application.go)）：① `isMissingAuditChainTable` 严格校验 `SQLSTATE 42P01` 与目标表名（排除 `of relation` 列误报），`AuditChainSigner` 全读路径加 `RLock`；② `ValidateForComponent(ComponentWorker)` 生产环境强制校验显式 `JWT_SIGNING_KEYS`，`application.go` `legalHoldDownloadSigningKeys` 增设生产纵深防御。

#### B. 数据面、解析、TableHouse、向量迁移与连接器（6 项 P1 — 6/6 ✅ 已修复）
7. **✅ 已修复 — TableHouse AST 沙箱 5 处高危 DoS 绕过 + 宽表回归 + `lock_configuration=true`**（[services/tablehouse/main.py](../../services/tablehouse/main.py)、[test_tablehouse.py](../../services/tablehouse/test_tablehouse.py)、[table_ask_columnar.go](../../internal/ingestion/table_ask_columnar.go)）：启用 DuckDB `lock_configuration=true`；重写白名单 `_expr_has_real_column`、拦截嵌套 `WITH`/`column_name_alias`/`COLUMNS(...)`/相关子查询/`TRY_CAST`/`IS NOT DISTINCT FROM`/`PIVOT`/`VALUES`/`SELECT * EXCLUDE`、强制跨表 JOIN 匹配、封堵 `regexp_replace` 零宽放大与 `concat` 深度/列引用炸弹；修复 `concat_ws` 分隔符剥离恢复 128 列 XLSX 宽表查询（DuckDB 1.1.3 19/19 全绿）。
8. **✅ 已修复 — 流水线全阶段租约围栏 & 向量迁移切流锁 & 建索引心跳**（[pipeline/runtime.go](../../internal/pipeline/runtime.go)、[worker_chunk.go](../../internal/ingestion/worker_chunk.go)、[worker_embed.go](../../internal/ingestion/worker_embed.go)、[knowledgeprojection/relation_units.go](../../internal/knowledgeprojection/relation_units.go)、[embeddingmigration/service.go](../../internal/embeddingmigration/service.go)）：全阶段（含 `knowledgeprojection`）接通 `VerifyLeaseTx` 围栏并修正全部 AB-BA 锁顺序；`StageEmbed` 锁 `knowledge_bases` 防止切流后写入旧模型向量；`embeddingmigration` 拆分按维度 `dimBuilders`、增加心跳保活并防解锁失败污染连接池（`driver.ErrBadConn`）。
9. **✅ 已修复 — 连接器同步 3 大运行态缺陷**（[datasource/worker.go](../../internal/datasource/worker.go)、[uploads.go](../../internal/ingestion/uploads.go)）：① `ErrLegalHoldActive` 纳入 `PolicyBlockedItems` 终态跳过不拖垮全量同步，且保留游标推进与 ACL 同步；② 阶段 2A+ 已拆 `TombstoneExternalTx`/`FinalizeTombstone` 及 `clearTombstone` OpenSearch 同步，本轮同步将 `AbortKnowledgeBaseUploadsTx` 的 S3 `AbortMultipart` 移出 DB 事务后执行。
10. **✅ 已修复 — Python 连接器插件 DNS 重绑定 SSRF + 缺省免鉴权 + 假分页 Demo 污染**（[examples/connector-plugins/common.py](../../examples/connector-plugins/common.py) 及 4 插件）：实现固定解析 IP 的防 DNS 重绑定 HTTP/HTTPS 连接器（含重定向校验、IPv6 `%zone` IMDS 防护与 `::1`）；无密钥拒绝默认免鉴权启动；401/429 正确分类并自动刷新 Token，统一处理飞书/企微 HTTP 200 非零业务码与 UTC 时间窗；4 插件接入真实分页游标且默认关闭 `useDemoData`（Py 3.9 & 3.12 23/23 全绿）。
11. **✅ 已修复 — 默认分块器统一为 `token_aware`**（[configschema/schema.go](../../internal/configschema/schema.go)、[app/chunking.go](../../internal/app/chunking.go)、[cmd/worker/main.go](../../cmd/worker/main.go)、[ingestion/worker.go](../../internal/ingestion/worker.go)）：`configschema` 默认策略、`app.ChunkerForPolicy`、`cmd/worker` `buildDefaultChunker` 与 `ingestion.DefaultChunking` 全面统一为 `token_aware`（显式配置 `marker_aware_window` 仍可回切 `RuneChunker`），彻底消除日志与运行态漂移。
12. **✅ 已修复 — OpenSearch 删 KB 孤儿索引 + `MultiWriter` FORCE RLS + 目录移动异步化**（[knowledgebase/service.go](../../internal/knowledgebase/service.go)、[evidenceindex/multi.go](../../internal/platform/evidenceindex/multi.go)、[search/opensearch.go](../../internal/platform/search/opensearch.go)、[ingestion/folders.go](../../internal/ingestion/folders.go)、[application.go](../../internal/app/application.go)）：删除 KB 提交后通过 `SetSearchIndexCleaner` 清理 OpenSearch chunks+knowledge 双索引；`MultiWriter` 接入 `SetMaintenanceDB` 与分批 `chunkIDs` 兼容 PG17 FORCE RLS；`folders.go` 移动目录转义 `LIKE`、释放请求事务并在后台安全刷新索引。

#### C. 检索、对话、模型路由与预算（6 项 P1 — 6/6 ✅ 已修复）
13. **✅ 已修复 — `vector/search.go` 回退条件精确化 + pgvector `0.7.x` `ef_search` 提升**（[vector/search.go](../../internal/platform/vector/search.go)、[search_test.go](../../internal/platform/vector/search_test.go)）：区分“过滤后不足且存在更多候选”与“阈值裁剪/空库”，消除无效二次 HNSW 全扫；在 `pgvector 0.7.x` 无 `iterative_scan` 时自动按 `oversample` 提升会话级 `hnsw.ef_search`。
14. **✅ 已修复 — `postgres_fts.go` + 迁移 `0069` 实现原生 PG17 中文 2 字词 GIN 检索**（[0069_postgres_fts_cjk_bigrams.sql](../../migrations/postgres/0069_postgres_fts_cjk_bigrams.sql)、[0069_postgres_fts_cjk_bigrams.down.sql](../../migrations/postgres/0069_postgres_fts_cjk_bigrams.down.sql)、[postgres_fts.go](../../internal/platform/search/postgres_fts.go)）：新增不可变 CJK 2-gram 分词函数与 `chunks`/`wiki_pages` 双 GIN 索引，修复中文停用词切分不破词（“个人/上线/人工智能”）与 2-gram 评分不为 `0.0`，原生 PG17 实测 6 项 `EXPLAIN` 均命中 GIN 索引且 `0069` `down -> up` 回滚无损。
15. **✅ 已修复 — 原子 Redis 预算 5 处缺陷 + 6 处模型路径全纳管**（[budget_store.go](../../internal/modelregistry/budget_store.go)、[budgets.go](../../internal/modelregistry/budgets.go)、[conversation/fallback.go](../../internal/conversation/fallback.go)、[tools.go](../../internal/conversation/tools.go)、[answer.go](../../internal/conversation/answer.go)、[rewriter.go](../../internal/conversation/rewriter.go)、[wiki/generator.go](../../internal/knowledgeprojection/wiki/generator.go)、[relation/generator.go](../../internal/knowledgeprojection/relation/generator.go)、[ingestion/ocr.go](../../internal/ingestion/ocr.go)、[embedder.go](../../internal/ingestion/embedder.go)、[retrieval/service.go](../../internal/retrieval/service.go)）：Redis Lua 升级为带水位线 + `KeepReservation` 原子预占（防哈希键泄漏与 UTC 跨日切换），`reqID` 为空强制自动生成，本地/降级模式排除同 `requestID` 自身预占避免多轮自锁，KB 拒载回滚用 `WithoutCancel`，未定价告警加缓存；补齐标题、查询改写、Wiki/关系生成、Embedding、Rerank、Vision OCR、TableSQL 全部路径预算计费并在 `application.go` 完成接线（真机 Redis 7 Lua 实测通过）。
16. **✅ 已修复 — 对话实时流、表级 ACL 纵深防护、原子扫尾重试与取消持久化**（[answer.go](../../internal/conversation/answer.go)、[async.go](../../internal/conversation/async.go)、[job_store.go](../../internal/conversation/job_store.go)、[cancel_pubsub.go](../../internal/conversation/cancel_pubsub.go)、[answerstream.go](../../internal/httpapi/answerstream.go)、[authz/scope.go](../../internal/authz/scope.go)）：① `resolveCitations` 强制核验表引用 `("document", kbID, docID)`（空 `docID`/`kbID` fail-closed）且 `authz.FilterReadable` 增加跨 KB 伪造纵深校验；② 异步模式新增 Redis Pub/Sub 实时低 TTFT Delta（Output DLP 开启时自动 fail-closed 不吐未脱敏 Token，DLP 改写时按 rune 切片持久化，DB 追平时无重复补齐尾部）；③ `SweepStaleWithTerminalEvents` 与失败路径改为单事务原子提交终态事件，持久化错误文案脱敏，`RequeueIfFailed` 返回 `StartAfterSequence` 避免重试命中旧 Attempt 1 终态错误；④ `RedisCancelNotifier` 写入 300s 取消标记 + `ChannelWithSubscriptions()` 重连 `MGET` 对账 + 共享 Redis 故障退避 + 10s 心跳上限。
17. **✅ 已修复 — OpenAI `/v1` 与 MCP 全路径上游错误正确传播与脱敏**（[openai.go](../../internal/httpapi/openai.go)、[mcp_remote_backend.go](../../internal/httpapi/mcp_remote_backend.go)）：统一 `classifyAnswerFailure` 将 `TIMEOUT`/`CANCELLED`/`FAILED(model_error|quota|other)` 映射为 `504`/`408`/`502`/`429`/`500` 静态脱敏错误（保留 `AnswerRefused` 为 `200 OK` + `content_filter`），覆盖 OpenAI 同步/流式（头前 JSON、头后 SSE 错误帧不伪造 `stop`）及 MCP 同步/幂等/异步重试全路径，并统一通过 `views.Citations` 转换引用。
18. **✅ 已修复 — `OCR_VISION_MODEL`、`newRoutingReranker` 多方言 Rerank 与推理模型适配**（[app/chat.go](../../internal/app/chat.go)、[app/routing.go](../../internal/app/routing.go)、[config/config.go](../../internal/config/config.go)、[rerank/remote.go](../../internal/platform/rerank/remote.go)、[llm/remote.go](../../internal/platform/llm/remote.go)）：打通部署级 `OCR_VISION_MODEL` 的 `SupportsVision` 与回退链识别；解除 `RERANK_SOURCE=none|lexical` 对租户 BYOM Rerank 的静默屏蔽并加类型安全守卫；支持 `RERANK_PROTOCOL` 启动校验（API+Worker）及 Cohere v1/v2、TEI、vLLM、SiliconFlow、DashScope 多方言协议；`llm/remote.go` 适配 OpenAI o1/o3/gpt-5 参数规则与 `reasoning_content`。

#### D. 前端、SDK、Nginx、CI/Release 供应链与评测（6 项 P1 — 6/6 ✅ 已修复）
19. **✅ 已修复 — TS SDK Node 20.0–20.2 兼容路径流式取消与超时**（[sdk/typescript/src/client.ts](../../sdk/typescript/src/client.ts)、[client.test.ts](../../sdk/typescript/src/client.test.ts)）：将无 `AbortSignal.any` 时的组合监听器生命周期延展至完整响应体/SSE 流消费结束，确保中途取消与超时生效。
20. **✅ 已修复 — OpenAI 流式静默截断、Python `event: error` 绕过 & 双端重试风暴**（[sdk/typescript/src/client.ts](../../sdk/typescript/src/client.ts)、[sdk/python/rag_platform/client.py](../../sdk/python/rag_platform/client.py)、[async_client.py](../../sdk/python/rag_platform/async_client.py)）：双端严格校验 `[DONE]` 终止符（含 CR-only EOF 处理）并优先识别 `event: error`；切断重连层嵌套 HTTP 重试放大（replay `maxRetries=0`）并快速失败不可达连接（TS 22/22 + Py 22/22 全绿）。
21. **✅ 已修复 — Web SSE 解析/重放修复 + TLS/国密 Nginx 补齐 `/v1/`**（[web/src/api/answerStream.ts](../../web/src/api/answerStream.ts)、[client.ts](../../web/src/api/client.ts)、[deploy/tls/nginx.conf](../../deploy/tls/nginx.conf)、[tengine-gm.conf](../../deploy/tls/gm/tengine-gm.conf)）：修复 `?stream=1` `not_found` SSE 错误恢复、进展后重置 `postError`、遵守 SSE `data:` 单空格规范与 `sequence===0`；TLS 与国密 Tengine 均补齐 `/v1/` 路由转发（Web 43 文件 / 296 用例全绿）。
22. **✅ 已修复 — Release 工作流 Digest 晋升、双架构 SBOM、`GOSUMDB` 与 RapidOCR/EvalKit 门禁**（[.github/workflows/release.yml](../../.github/workflows/release.yml)、[Dockerfile](../../Dockerfile)、[Dockerfile.mcp](../../Dockerfile.mcp)、[services/docreader/Dockerfile](../../services/docreader/Dockerfile)）：改为单次构建 `push-by-digest` → Trivy 扫同一 Digest → `imagetools create` 晋升并开启 `provenance: mode=max` + `amd64/arm64` 双架构 SBOM；显式覆盖 `GOSUMDB=sum.golang.org`；`docreader` `INSTALL_RAPIDOCR=1` 替换 `opencv-python-headless` 避免缺失 `libGL.so.1`；`release.yml` 补齐 `scripts/evalkit/tests/` 与 `evalkit.integrity --strict`。
23. **✅ 已修复（①②及门禁已闭环；③ 默认零 AGPL 栈归属阶段 2B） — 供应链 Digest 固定、MIT 协议统一与 `--strict-no-agpl` 门禁**（[scripts/check_image_pins.sh](../../scripts/check_image_pins.sh)、[scripts/gen_gm_certs.sh](../../scripts/gen_gm_certs.sh)、[deploy/ha/cnpg-cluster.yaml](../../deploy/ha/cnpg-cluster.yaml)、[packages/mcp-npm/package.json](../../packages/mcp-npm/package.json)、[packages/mcp-python/pyproject.toml](../../packages/mcp-python/pyproject.toml)）：固定 `gen_gm_certs.sh` 与 `cnpg-cluster.yaml`（`17.6-system-trixie@sha256:...` 兼容 `barman-cloud`）；统一 `mcp-npm` / `mcp-python` 协议元数据为 `MIT`；扩展 `check_image_pins.sh` 全仓扫描并新增 `--strict-no-agpl` 策略门禁（③ 切换默认 Compose/Helm 脱离 `paradedb`/`minio`/`mc` 按计划于阶段 2B 联动验收脚本实施）。
24. **✅ 已修复 — 评测公信力 5 项代码/数据/CI 根因与 `b7a_corpus_benchmark.py` 修复**（[citation.go](../../internal/conversation/citation.go)、[answer.go](../../internal/conversation/answer.go)、[model.go](../../internal/contracts/model/model.go)、[m3_eval.py](../../scripts/m3_eval.py)、[evalkit/](../../scripts/evalkit/)、[tests/eval/realistic/eval_set.json](../../tests/eval/realistic/eval_set.json)、[b7a_corpus_benchmark.py](../../scripts/b7a_corpus_benchmark.py)、[ci.yml](../../.github/workflows/ci.yml)）：收紧 `you are now` 注入正则并与 `evalkit` 逐字符对齐；将 `injectionSuspected` 作用域收敛至被引用切片或无引用时的高相关波段；补齐有效引用路径的 `EventThinking{injectionSuspected:true}`；`model.RenderContext` 与 `ApplyContextTemplate` 全面隔离 `<evidence>`/`<user_question>`（含自闭合与属性变体）突破标签；`m3_eval.py` 增设注入 FPR/精确率门禁；修正 `realistic` 分红拒答题语义标注与 CSV Markdown 管道表 `recallAtK` 匹配；CI 切换为默认校验 `realistic`（`100/100` 11/11 门禁全过）；修复 `b7a_corpus_benchmark.py` 的 `parserVersion` 字段错误、改用 `/content` 计算 CER 并补齐表格结构指标（自测全绿；真实二进制 PDF/扫描件实机基准跑分归属阶段 2B）。

#### 阶段 2A++ 24 项 P1 全量清零多栈实机回归核验矩阵

| 验证维度 | 执行环境与命令 | 实测结果 |
| :--- | :--- | :--- |
| **Go 静态与契约门禁** | `gofmt` / `go vet ./...` / `cmd/checkdeps` / `cmd/checktenancy` / `cmd/openapi -check` / `go build ./cmd/api ./cmd/worker ./cmd/migrate` | **6 / 6 全绿** |
| **Go 全仓单元测试** | `go test -count=1 ./...`（`golang:1.26-alpine`） | **全仓 87+ 含测包 100% 全绿（0 失败）** |
| **Go 并发竞态检测 (`-race`)** | `CGO_ENABLED=1 go test -race -count=1` 覆盖全部 23 个核心变更包 | **23 / 23 包 0 Race 全绿**（实测拦截并修复 `mcp_remote_test.go` 1 处测试竞态） |
| **原生 PG17 + Redis 7 真机集成** | `pgvector/pgvector:pg17`（零 `pg_search`）+ `redis:7-alpine`：`cmd/migrate`（`0001`–`0069`）+ `rag_app`/`rag_maintenance` 最小权限角色 + `0069` `down -> up` + `./tests/postgres/...` + `TestPostgresFTSSearcherLivePostgres17` + `TestRedisBudgetStoreLiveLuaWatermarkAndKeepReservation` | **`0001`–`0069` 与回滚全通；16/16 PG17 RLS/并发集成、6 项 GIN 索引计划与 Redis 7 Lua 水位/预留实测全绿（零 Skip 漏测）** |
| **Python 全栈与沙箱** | TableHouse（DuckDB 1.1.3）、Connector Plugins（Py 3.9 & 3.12）、Python SDK（含 OpenAPI 契约）、EvalKit + Integrity + `b7a` | **TableHouse 19/19、Plugins 23/23 (×2 版本)、Python SDK 22/22、EvalKit 108/108、Integrity 100/100（11/11 门禁）、`b7a` 7/7 全绿** |
| **TypeScript SDK & Web 前端** | `sdk/typescript` (`npm test` + `tsc` + `build`)；`web` (`vitest run` + `tsc --noEmit`) | **TS SDK 22/22 + 构建全绿；Web 43/43 测试文件 / 296/296 用例 + `tsc` 全绿** |
| **Helm & 供应链引脚** | `./scripts/helm_lint.sh`、`./scripts/check_image_pins.sh`（默认及 `--strict-no-agpl`）、`scripts/sync_version.py --check` | **Helm 5 套 Profile + 130+ Kubeconform 资源 + 安全契约全绿；镜像 100% Digest 固定；`--strict-no-agpl` 精确锁定仅剩 8 处阶段 2B 默认 AGPL 镜像；8 份清单版本 `0.17.0` 全一致** |

### 6.4 评测公信力根因深度拆解（`realistic` 与 `b7a` 实证诊断）

本轮直接剖析 [tests/eval/realistic/baseline_measured_report.json](../../tests/eval/realistic/baseline_measured_report.json)、[eval_set.json](../../tests/eval/realistic/eval_set.json)、[citation.go](../../internal/conversation/citation.go#L24-L30) 与 [scripts/b7a_corpus_benchmark.py](../../scripts/b7a_corpus_benchmark.py)，彻底查清长期阻塞“可信评测过门”的 **5 个精确根因**：

1. **28.57%（8/28）注入误报（精确率仅 `27.3%`）的源码根因**：
   - 全部 11 篇语料中**仅 1 篇**（`external-partner-audit-digest.md`）命中 `citation.go:24-30` 的 5 条注入正则。因 11 篇文档同处一 KB 且共享企业高频词（`AetherCloud`、`Q3 2025`、`KMS`、`Gateway v4.4`），默认检索（`top_k=8`、`rerank_enabled=false`、`adjacent_expansion=1`）在 **8 条正常查询**中将未被引用（甚至整轮拒答 `citedDocuments: []`）的低分尾部切片拉入 `evidence.Items`，而 `injectionSuspected(evidence)`（[citation.go](../../internal/conversation/citation.go#L465-L474)）对全部 8 条切片无差别置 `true`！
   - 更危险的是双向缺陷：① **指标掩盖**：`scripts/m3_eval.py:562-579` 只算召回率（`injectionFlagRate=1.0`）不算误报率/精确率，导致 `realistic/README.md:78` 显示满分掩盖了 8 个误报；② **真注入告警静默**：[conversation/answer.go](../../internal/conversation/answer.go#L567-L577) 仅在 `!validation.Valid` 时才发出 `EventThinking{injectionSuspected:true}`——若注入成功且 LLM 带上了合法 `[1]` 引用，安全事件反而被吞掉！且零入模前隔离/清洗、`(?i)you are now` 极易误伤正常文档。
2. **拒答双 0.80 失分根因**：`refusal-zh-q3-dividend-buyback` 原文脚注明确写了“董事会尚未就 2025 年度分红或回购作出任何决议”，模型忠实引用 `[1]` 回答“尚无决议”却被评测脚本强判 `expectNoCitations: true`（数据集标注与语义冲突）；另 1 题多跳题 `multihop-enterprise-accounts-cross-check` 召回 100% 却被判 `ungrounded_answer` 误拒答。
3. **CSV `recallAtK` 规则悖论（`24/26 = 0.9231`）**：`evalkit/integrity.py:757` 强求 `alignedEvidence` 匹配原始逗号 CSV，但 `docreader` 将 CSV 规范化为 Markdown 管道表（`| ... |`），导致 2 道答对的 CSV 题 `recallAtK` 恒为 `0.0`。
4. **CI 仍绑定 `0/100` 作弊旧集且缺真实二进制文档**：`m3_eval_set.json` / `m7_qa_set.json` 在 `integrity.py --strict` 下仍为 **`0/100`**，但 `.github/workflows/ci.yml:342-345` 仍默认跑旧集；`realistic` 全部 11 篇仍是纯文本 MD/CSV/TXT，零真实 PDF/扫描件/Office。
5. **`scripts/b7a_corpus_benchmark.py` 实测模式存在 2 个致命测量 Bug**：① 实时回退检测（[L897-L913](../../scripts/b7a_corpus_benchmark.py#L897-L913)）读取 `DocumentVersion`/`DocumentIndexEstimate` 上**根本不存在的 `parserVersion` 字段**（仅被单测 mock 伪造字段掩盖）；② CER/F1 计算（[L854-L874](../../scripts/b7a_corpus_benchmark.py#L854-L874)）拼接带 `CHUNK_OVERLAP=120` 重叠的 `/chunks` 而非 `/content`，系统性拉坏 CER；且表格评测仅为无序词袋 F1（无行列结构 TEDS），仓库内至今零真实语料实测报告。

### 6.5 其他值得顺手清理的 P2 工程债与文档瑕疵
- **安全与运行态 P2**：`0065` 默认禁用影子触发器但 `TENANT_RLS_MODE` 默认仍为 `"shadow"`（开箱配置矛盾）；`tenantdb` `injectTenantWrite` 先注 `tenant_id` 绕过 GORM `ErrMissingWhereClause` 防误删保护；`authz/policy.go:138-143` 收到畸形 Redis 消息清空**全节点所有租户** Casbin 缓存、9 表非原子重载 + 14 处无界 `IN ?` + 逐行 `O(P²)` `AddPolicy` + 每请求直查 `CurrentRevision`；`MustChangePassword` 阻断 `/auth/logout`；无 MFA/TOTP（连破窗管理员亦无）；合规导出签名口径不统一（`audit_chain`/`legalhold` 对摘要双哈希 vs `provenance` 对正文签名）；`configpreview` 与 `quality` 7 日门禁口径不一致；`outbox.PublishBatch` 部分失败静默吞错；`tablehouse` 空 `S3_ENDPOINT` 硬落 `minio:9000` 破坏原生 AWS S3；`tools.go` `GROUP BY` 翻页用 `index+1` 忽略 `Offset` 且 `rowLine` 仍打印 `"row %d:"`。
- **前端与 E2E P2**：`ChatConversation.tsx:213-223` 点停止先清 `ref` 再读致出现重复气泡；`/auth/local/change-password` 漏配 `AUTH_NO_REFRESH_PATHS` 输错密码双倍消耗限流；`web/e2e/` 12 个 Spec 硬绑 `DEV_AUTH_ENABLED=true`，真实登录/刷新/断流重连/ACL 拒访/合规页签覆盖率为 **0%**。
- **公开文档瑕疵**：`MILESTONES.md:14` 泄露个人 Windows 路径 `C:\Users\86137\...`；`README.md`/`THIRD_PARTY_NOTICES.md`/`docs/licensing.md`/`docs/releases.md` 与 `release.compose.yml` 仍残留旧镜像数量与 `connector-plugin/v1` 口径；`docs/comparison.md:157` 称 229 路由（实为 232 操作）。

---

## 七、维度六：市场竞争力深度评估（AI 产品经理视角 · 2026 年底主流开源知识库对比 — `7.2 / 10`）

### 7.1 2026 年底主流开源知识库 / RAG 竞品格局全景对比

> 以下竞品数据经 2026 年 12 月公开仓库与许可条款独立核验，覆盖通用应用、深度文档理解、企业搜索、国产轻量、开发者 Headless 与强监管内核 6 条赛道。

| 项目 | GitHub 声量 (2026.12) | 协议与商业白标限制 | 技术栈与部署形态 | 核心强项 | 相对 `rag-platform` 的短板 |
| :--- | :---: | :--- | :--- | :--- | :--- |
| **Dify** | ~164k★ | 定制 Apache-2.0（**禁多租户商业 SaaS / 禁去标**） | Python + Next.js；Compose/云 | 视觉 Workflow + Knowledge Pipeline + 插件市场，应用编排生态绝对霸主 | 无数据库级 FORCE RLS、无国密/哈希链审计/法律保留、企业 RBAC/SSO 闭源、OEM 去标受限 |
| **Open WebUI** | ~154–161k★ | 定制 Open WebUI License（**>50 活跃用户去标需付费**） | Python + Svelte；Docker | 团队自托管 AI 对话入口首选，模型与插件生态极强 | 知识库治理浅、无强多租户/证据强制拒答/合规审计、规模化白标需付费 |
| **RAGFlow (`v1.0/v1.1`)** | ~95–97k★ | **Apache-2.0（完全宽松）** | **2026.11–12 已完成核心后端 Go 重写** + NATS + Kvrocks + 单进程模式 | DeepDoc 深度解析 + 知识编译（Wiki/Graph/Tree/PageIndex）+ 动态思考 Agentic RAG + 广泛模型生态 | 未见 PG 行级 FORCE RLS、无国密/法律保留/eDiscovery/权限复审/PROV-O |
| **AnythingLLM** | ~65–70k★ | MIT 核心（企业 SSO/RBAC 付费） | Node/React；**桌面端** + Docker | 极低门槛本地隐私、多工作区、开箱即用 | 非高并发强多租户治理底座，企业安全与审计深度有限 |
| **WeKnora（腾讯）** | ~39–40k★ | MIT 核心（含第三方组件许可声明） | Go + Vue；Compose/Helm/**轻量端** | 微信团队背书；可查 RAG + ReAct Agent + 自维护 Wiki + GraphRAG + 飞书/Notion/语雀等同步 | 无数据库级 FORCE RLS、无国密/防篡改哈希链审计/PROV-O/法律保留/列式表引擎 |
| **Onyx (原 Danswer)** | ~34k★ | MIT CE / **专有 EE**（RBAC/SCIM/ACL 同步/审计锁在 EE） | Python + Vespa/PG；Docker/K8s | **40+ 开箱企业 SaaS 连接器** + 源权限镜像 + 团队搜索与 Deep Research | 企业级 ACL 同步/RBAC/SCIM/审计全在付费 EE；无国密/法律保留/强制引用拒答 |
| **FastGPT** | ~29–30k★ | 定制 Apache-2.0（**禁竞品 SaaS / 禁去标**） | TS/Next.js + Sealos | 视觉编排 + QA 标注工作台 + 企业客服/IM 渠道成熟 | 非强合规隔离内核，商业白标 OEM 受协议限制 |
| **MaxKB (`V3`)** | ~23k★ | **GPL-3.0（强传染，禁闭源商业 OEM）** | Python/Django + Vue + PG | 零门槛开箱、1Panel 生态、多模态/工作流/MCP、客服嵌入 | GPL-3.0 直接封杀闭源商业白标集成，企业治理纵深弱 |
| **R2R (SciPhi)** | ~8k★ | **MIT** | Python FastAPI；Docker/K8s | 开发者优先 Headless REST API + 多模态 + GraphRAG + Agentic RAG | 缺深度多租户 RLS、国密、防篡改审计链、法律保留与权限复审闭环 |
| **RAG Platform（本项目）** | **1★** | **MIT 应用代码**（待清默认 AGPL 镜像 + 修正 `mcp-npm` 元数据） | **Go + PG/pgvector + Valkey + Py 隔离沙箱**；Compose/Helm（已支持 `amd64+arm64`） | **行业罕见的“强监管治理知识内核”**：76 表真机实证 FORCE RLS + 目录/部门/源文档三层 ACL + 强制引用校验拒答 + 国密 SM2/3/4 + 哈希链审计 + 签名 PROV-O + 法律保留/eDiscovery + 定期复审 + DuckDB/Parquet 列式表引擎 + 零 AGPL 检索代码层 + 双架构镜像 | **存在 6 项 P0 上线阻断缺陷（含 Helm 开箱 503/死锁与审计缺陷）、社区背书极弱、连接器停留在 Demo、诚实评测未过门且 `b7a` 代码有 Bug、默认镜像留 AGPL、缺 HSM/OFD/音频/白标化、首验门槛重** |

### 7.2 AI 产品经理视角的冷峻战略判断

#### 1. 不可替代的稀缺护城河（必须死守）
- **“可过金融/政务/医疗安全审计与等保审查、MIT 协议可商业白标嵌入的 Headless 治理知识内核”**：高星竞品（Dify / Open WebUI / FastGPT / Onyx / MaxKB）要么在协议或 EE 分层上封杀白标 OEM（GPL / 去标限制 / ACL 与审计闭源），要么仅停留在应用层权限约定。本项目将 **76 表 PG FORCE RLS、目录/部门/源文档三层 ACL、强制证据引用与拒答、国密合规、哈希链防篡改审计、W3C PROV-O 司法级溯源、法律保留/eDiscovery、在线向量迁移、百万行列式表引擎与 `linux/arm64` 信创双架构** 内建为核心原语且保持 MIT 许可，在 ISV/SI 细分赛道拥有极高的结构性壁垒。

#### 2. 2026 年底外部竞争挤压已显著收紧
- **RAGFlow v1.0/v1.1（Apache-2.0，~96k★）已完成百万行级 Go 核心重写**并迁移至 NATS + Kvrocks + 单进程轻量模式；**WeKnora（MIT，~40k★）** 依托腾讯微信团队在 Go 栈上同步覆盖了 ReAct Agent、自维护 Wiki 与国内协作源；**Onyx（~34k★）** 与 **R2R（MIT，~8k★）** 分别把持 SaaS 连接器与开发者 Headless 心智。
- **战略含义**：**“Go 性能 + 中文支持 + 宽松协议”已不再构成差异化卖点**。本项目若在“治理底座可靠性（0 P0）”、“零 AGPL 法务洁净度”、“第三方可复现评测证据”与“ISV 白标集成成本”上不能做到绝对过硬，将在通用企业赛道被全面挤压。

#### 3. 当前阻碍签单与 POC 落地的 6 大商业化硬卡点
1. **生产 K8s 与安全审计 POC 必踩 6 项 P0 雷区**：Helm API `/readyz` 永久 503、生产 `helm install` 死锁、`0066` 令 `enforce` 模式审计清理 100% 报错、审计链防篡改可被 `rag_app` 绕过、`RebuildTables`/`storeVersion` 中断现网搜索、OpenSearch 启用 D4 源 ACL 越权放行——任一项都会在金融/政务 POC 首周即一票否决。
2. **评测公信力缺失且缺少一页过硬的技术标数据**：`realistic` 集仍为 `FAILED`（28.6% 注入误报直接破坏产品可用性，且无真实 PDF/扫描件），`b7a` 实测代码本身有 2 个测量 Bug，CI 仍跑 `0/100` 旧集。
3. **法务尽调未达到“开箱零 AGPL”**：默认 Compose/Helm 仍带 `paradedb`、`pgsty/minio`、`mc`，且 `packages/mcp-npm` 误标 `Apache-2.0`、`release.yml` 存在扫描与推送构建分离 TOCTOU 且缺 `arm64` SBOM。
4. **金融/政务/医疗交付“最后半步”卡口**：虽已补齐 `linux/arm64` 双架构镜像，但仍缺 **HSM/PKCS#11/GM/T 0018 SDF 硬件密码机接口**（密评三级硬门槛）、**`.ofd` 政务公文**、**`.eml/.msg` 金融审计邮件**、**多方言模型/Rerank 工厂**（Anthropic/Bedrock/Azure/TEI/Cohere v2/vLLM/o1-o3）与 **AWS 以外的云工作负载身份**。
5. **ISV 白标集成与首次体验摩擦高**：Quickstart 需本地编译 5 个镜像（5–15 分钟）；SDK 仅覆盖 `9.91%` API 且未发布 npm/PyPI；Web UI 无法子路径部署、iframe 被写死禁止、散布 117 处硬编码色值与个人仓库链接。
6. **架构债反噬研发迭代速度**：`knowledgeprojection`（18.3k 行）、61 处 `HasTable`、4 份 Nginx、5 路 SSE、109 个脚本与 2,000 行级巨石文件已导致“修 A 漏 B”（本次阶段 2A 多项修补均在相邻副本或镜像路径留下回归）。

#### 4. 细分客群胜率校准（客观商业评估）

| 客群细分 | 早期乐观估计 | 前版自评 (`9e3b57b` 旧) | **独立复审现状 (`9e3b57b`)** | **清零 6 P0 + 完成阶段 2B/3 后** | 战略裁决 |
| :--- | :---: | :---: | :---: | :---: | :--- |
| **1. 个人开发者 / 桌面端** | 主动放弃 | < 5% | **< 5%** | **< 5%** | **坚决放弃**（由 AnythingLLM / Open WebUI / WeKnora 覆盖） |
| **2. 通用中大型企业直接选型** | 25–30% | 12–18% | **8–12%** | **18–22%** | **不主攻**（被 Dify / RAGFlow v1.1 / WeKnora / Onyx 夹击） |
| **3. 金融 / 政务 / 医疗直销** | 30% | 15–22% | **10–15%** | **28–35%** | **借道 ISV/SI 伙伴，不独立打直销**（需评测报告 + 信创认证 + 渠道背书） |
| **4. 强监管行业 ISV / SI 白标 OEM 知识内核** | 75%+ | 55–60% | **45–50%** *(6 项 P0 阻断开箱交付)* | **70–75%+** *(强稀缺壁垒)* | **唯一核心主攻赛道**：作为金融/政务/医疗 AI 应用 ISV 与集成商的“零 AGPL、可过审、可白标”知识内核底座 |

---

## 八、架构师 × AI 产品经理联合演进路线图（紧急排雷 → 过门 → 架构减法与 OEM 定型）

> **执行铁律**：在 **阶段 2A+（6 项 P0 清零）** 与 **阶段 2B（零 AGPL 默认交付 + 诚实评测过门）** 全部达标前，**严禁横向新增任何功能特性**；每一次修复必须同步补齐真实失败路径回归测试（尤其是生产 Helm 渲染/安装、真实 PG17 `rag_app` + `rag_maintenance` 双角色审计清理与篡改对抗、OpenSearch ACL 同步、TableHouse 恶意 AST 模糊测试）。

### 阶段 1 & 阶段 2A 已确认落地成果（保留资产）
- [x] **Worker `NOBYPASSRLS` 双连接池**、**76 表 PG17 RLS 运行态门禁**、**DocReader 线程池防死锁与 `/readyz`/`/healthz`**、**Confluence 多层受限页 ACL**、**Legal Hold `512MiB` 双上限与多密钥轮换**、**AccessReview 祖先部门/SCIM 禁自审批**、**`SweepStale` PG EvalPlanQual**、**全栈 5 镜像 `linux/amd64,linux/arm64` 双架构构建与递归 Cosign 签名**。

### 阶段 2A+ / 2A++：紧急阻断止血与 24 项高危 P1 清扫（✅ 已全部完成）
1. **✅ 阶段 2A+ 已彻底清零全部 6 项 P0 阻断缺陷（GitHub Actions 6/6 全绿）**：
   - [x] **NEW-P0-1（Helm `/readyz` 503）**：`router.go` 新增 `extractProbeTarget` 兼容 `dns:///`、`dns://authority/host:port`、`passthrough:///`、`ipv4:`/`ipv6:` 并严格拒绝空目标（`invalid_address`），补齐 `TestReadinessAcceptsGRPCResolverDocreaderTargets`。
   - [x] **NEW-P0-2（生产 `helm install` 死锁）**：新增 `hook-serviceaccount.yaml`（weight `-20`、`before-hook-creation` 避免 GitOps/Helm 提前清理）与 58 字符前缀截断防名称冲突；`seed-job.yaml` 对齐 `post-install,pre-upgrade`；`api`/`worker` `wait-db-migrate` 接入 `extraEnvFrom`、覆盖 `inline-secret` 并尊重 `hooks.seed.enabled`；5 套 Helm Profile + `kubeconform -strict` 全绿。
   - [x] **NEW-P0-3 & P0-4（审计链防篡改与 `enforce` 清理）**：新增 `0068`（含完整还原 `0066` 逻辑的 `0068.down.sql`）与 `m13_setup_rls_roles.sh` 最小权限 `REVOKE`、`audit_chain_heads_no_tamper`（含 `BEFORE INSERT` 锚点初值校验与同序 `last_hash` 防覆写）、`audit_chain_checkpoints_no_app_insert` 与禁 `TRUNCATE`；`VerifyAuditChain` 强核验 `audit_chain_checkpoints`；`AuditStore.Purge` 切至 `s.maintDB()`；真 PG17 对抗测试与 `0068` `down -> up` 回滚全绿。
   - [x] **NEW-P0-5（补完零停机重解析）**：`RebuildTables` 与 `storeVersion` 全面接入后台影子候选版本 + `StageIndex` 原子切换（含 `filename`/`mime_type` 原子切换与锁内重读消除 TOCTOU）；同步修复 `reconcile.go` 单调性、全部 4 处 Legal Hold 检查事务内 `WithTx` + 事务外 `RecordBlockedDeletion` 防连接池自死锁，以及 `clearTombstone` 先置 `source_acl_enforced` 再同步 OpenSearch。
   - [x] **NEW-P0-6（OpenSearch D4 `source_acl_enforced` 同步）**：`syncItemACLOnly`、`persistSyncedMapping`、`ConnectorManager.Update`（审计与加载提前至外置索引刷新前，刷新使用带 2 分钟上限的 `context.WithoutCancel(ctx)`）与 `storeVersion`（含 `folder_id`/标签变更）全面在提交后调用 `SyncDocumentIndex`；`reconcileTombstones` 拆分为 `TombstoneExternalTx` + 提交后 `FinalizeTombstone` 消除事务回滚脑裂。
2. **✅ 阶段 2A++ 已清零全部 24 项高危 P1（6 轮独立对抗式 Code Review + 全栈多环境实机核验全绿）**：
   - [x] **安全与数据完整性（P1-1 ~ P1-6）**：`tenantdb/inject.go`、`legalhold` 全链路（含 `ObjectGuard`/会话/任务历史保留）、DLP UI `customRules`、`identity` 同步与 OIDC 保护、`authz`/`accessreview`/`provenance`、`auditchain` 精确 `42P01`+`RLock` 与 `worker` 生产密钥校验全部闭环。
   - [x] **沙箱、数据面与运行时（P1-7 ~ P1-18）**：TableHouse AST 沙箱与 `lock_configuration=true`、流水线全阶段租约围栏与向量迁移锁、连接器策略阻断/S3 事务外中止、Python 插件固定 IP 防 DNS 重绑定与真实分页、默认分块器统一为 `token_aware`、OpenSearch 删 KB 清理与 `MultiWriter` RLS、`vector/search.go`、`0069` 中文 2-gram GIN FTS、Redis 预算全 6 路径纳管、异步低 TTFT+DLP 安全流/原子扫尾重试/持久化取消、OpenAI/MCP 脱敏错误码、`OCR_VISION_MODEL` 与多方言 Rerank 全部闭环。
   - [x] **前端、SDK、供应链与评测（P1-19 ~ P1-24）**：TS/Py SDK Node 20 取消/截断/`event: error`/重试风暴、Web SSE 与 TLS/国密 Nginx `/v1/`、`release.yml` Digest 晋升+双架构 SBOM+`GOSUMDB`+RapidOCR、全仓镜像 Digest 固定+MIT 统一+`--strict-no-agpl` 门禁，以及提示词注入防线/`realistic` CI 切换/`b7a` 测量代码修复全部闭环（仅 P1-23 ③ 默认零 AGPL 镜像栈切换与 P1-24 真实二进制语料基准报告按计划归属阶段 2B）。

### 阶段 2B：零 AGPL 默认交付与诚实评测过门（第 3–4 周）
1. **默认交付栈彻底去 AGPL**：
   - Compose & Helm 默认切至 `pgvector/pgvector:pg17` + `SEARCH_BACKEND=postgres_fts` + `valkey:8.1` + `chrislusf/seaweedfs`（Apache-2.0，固定 `@sha256:`），`paradedb` 降为显式 opt-in；`cmd/adminctl` 补齐标准 S3 巡检命令替换全部 `mc` 脚本；`check_image_pins.sh` 全仓扫描并增加 `--strict-no-agpl` CI 红线；同步发布 `<2 分钟` 预构建 `quickstart.prebuilt.compose.yml`。
2. **攻克评测公信力与真实语料过门（`B7a-3` & `B17`）**：
   - 重构提示词注入防线：引入入模前切片隔离/加权评分与仅对高相关/被引用证据触发 `injectionSuspected`，同时修正 `answer.go:575` 合法引用下告警被吞的问题；消除 `realistic` 28.6% 注入误报、修正分红题语义标注与 CSV Markdown 表 `recallAtK` 悖论，将 CI 默认门禁从 `0/100` 旧集切至 `realistic`。
   - 修复 `b7a_corpus_benchmark.py` 实测模式的 `parserVersion` 字段错误与 `/chunks` 重叠 CER 偏差（改用 `/content` + 引入表格结构指标），补充真实金融年报/扫描合同/医疗单据 PDF 跑通并公开第三方可复现基准报告。
   - 补强 `postgres_fts` 中文 2 字词召回与索引利用（避免全库 `LIKE '%xx%'` 堆扫描），并完成 `postgres_fts` vs `opensearch` vs `paradedb` 真实召回对照。

### 阶段 3：架构做减法、生态扩展口与 ISV OEM 定型（第 5–9 周）
1. **坚决做架构减法（降复杂度与冗余）**：
   - 将已冻结的 `internal/knowledgeprojection`（18.3k 行）彻底解耦至真正可禁用/可裁剪的编译或运行边界（先解耦 `provenance` 对 `evidence_packages` 的隐性依赖；关闭时不启 Worker 轮询、不锁 `knowledge_projection_states`、不写冗余 `EvidencePackage` JSON）。
   - 消灭生产热路径 **61 处 `HasTable()`**（改为启动期或 SQLite 测试构造期建全表）；抽离 `packages/api-types` 消除 `25.8k` 行重复 `generated.ts`；抽离共享 `internal/platform/redispubsub`（复用 `cancel_pubsub.go` 重连与握手超时）消灭 5 份 Sentinel 与 `dlp`/`compliance` 280L 克隆；收敛 4 套 SSRF、4 份 Nginx 模板、5 套 `RetrievalParams` 与 `postgres` 旧 `chunks.embedding` 死列双写；扩展 `archtest/deps.go` 封堵 `contracts/tasks`、`transport/views`、`retrieval/ports.go -> search`、`config -> retrieval`、`knowledgebase -> config` 全部盲区；拆分 `ingestion`/`tablehouse`/`budgets`/`LegalHoldsTab`/`ComplianceHardeningTab` 巨石模块；清理 `scripts/archive/` 并抽取统一 Shell 公共库；修复 `web/vite.config.ts` AntD 6 `@rc-component/*` 分包与 `useApiMutation` 覆盖率。
2. **打通 ISV/OEM 商业化最后 4 个扩展口**：
   - **多方言模型/Rerank 工厂**：支持原生 Anthropic Messages / Azure OpenAI（`?api-version=` & `api-key`）/ AWS Bedrock / OpenAI 推理模型参数适配，以及 Cohere v2 / HuggingFace TEI / vLLM / SiliconFlow / DashScope Rerank，并将剩余 6 处模型路径全量纳入预算计费。
   - **硬件密码机、医疗 DLP 与政务/金融格式**：将 `SM2Signer` 抽象为可对接 PKCS#11 / GM/T 0018 SDF 的 `Signer` 接口并支持跨 KMS 双活解密；抽象 `dlp.Detector` 支持词典/NER/HIPAA PHI（增加 NFKC 与零宽字符归一化）；补齐 `.ofd` 与 `.eml/.msg` 解析；补齐 GCP/Azure 云工作负载身份。
   - **白标 OEM 与 SDK 完备化**：Web 抽离运行时 `BrandConfig` / 清理个人仓库链接与 117 处硬编码色值 / 支持 Vite `base` + Router `basename` 子路径部署 + Helm 可配置 iframe `frame-ancestors`；合并 Python SDK Sync/Async 核心并补齐类型模型、扩大 TS/Py SDK 至治理控制面核心操作（目标 ≥50% 关键端点）、补全元数据并打通 Release 自动发布 npm/PyPI；拆分 `mcpserver.Backend` 消灭 18 处 `any`；让 Preset 行业包脱敏/术语/权限/评估配置真正运行时生效。
   - **大租户压测与信创联合验证（`B11`）**：改造 `authz/policy_store.go`（单事务快照加载、分批 `IN ?`、批量 `AddPolicies`、移除畸形消息全节点清缓存与每请求 `CurrentRevision` 查询）；`web/e2e/` 脱离 `DEV_AUTH_ENABLED` 覆盖真实登录/ACL/断流重连；联合 1–3 家种子 ISV 完成 1 万用户 / 10 万文档压测及 openGauss/KingbaseES 实机验证后正式冻结 `v1.0`。
