# 实施里程碑清单

本文件把 [DESIGN.md](./DESIGN.md) 分解为可实施、可验收的交付阶段。`DESIGN.md` 是最终架构事实源；本文件只规定实现顺序、范围和完成门槛，不另行改变架构决策。若实施中发现设计冲突，先记录决策和影响，再更新设计，不得由实现代码悄悄形成第二套架构。

## 执行约定

- 一次只执行一个里程碑，除非用户明确要求跨阶段实施。
- 开始前检查仓库现状、未提交改动、已完成里程碑和依赖；不得覆盖用户已有内容。
- 先完成端到端最小垂直切片，再扩展边缘能力；不预先实现后续里程碑的空模块或占位抽象。
- 领域代码依赖端口，不依赖 Casbin、Asynq、对象存储或模型供应商的具体 SDK；适配器在相应边界内实现。
- 按本里程碑验收条件运行测试。只有测试通过、迁移可执行、配置文档更新后，才能勾选完成项。
- 如遇到外部凭据或服务不可用，提供可运行的本地替代配置和明确阻塞说明，不得伪报通过。
- 每个里程碑结束时报告：完成项、改动文件、测试命令与结果、未完成项、下一阶段依赖。
- 隔离验收必须回收磁盘：使用 `COMPOSE_PROJECT_NAME=rag-acc-*` / `rag-e2e-local-*` 跑 m1–m7、B30/B34/B36 等验收后，依次执行 `docker compose -p <project> ... down -v`、删除该项目镜像（`rag-acc-*`/`rag-e2e-*`）、`docker builder prune -af`，再用 `docker system df` 确认构建缓存与悬空镜像归零。Docker 内部删除不会自动归还宿主：若 C 盘可用空间较验收前减少约 5GB 以上，退出 Docker Desktop 后以管理员执行 `diskpart /s C:\Users\86137\AppData\Local\Temp\compact_docker.txt` 压缩 `docker_data.vhdx`，再重启 Docker 与本地栈。不得用 `docker system prune -a` 直接清主栈镜像/卷；清理前后记录 vhdx 大小与 C 盘可用空间。

## 阶段总览

| 里程碑 | 交付结果                                  | 依赖          | 级别        |
| --- | ------------------------------------- | ----------- | --------- |
| M0  | 可重复启动的工程骨架和本地基础设施                     | 无           | P0        |
| M1  | 开发身份、租户、知识库和授权边界                      | M0          | P0        |
| M2  | 安全、可追踪的 Evidence 入库流水线                | M0、M1       | P0        |
| M3  | 有权限约束、可引用的 RAG 问答 MVP                 | M1、M2       | P0        |
| M4  | 企业治理、运营可靠性和文档生命周期                     | M3          | P1        |
| M5  | 外部数据源连接和增量同步                          | M4          | P1        |
| M6  | LLM Wiki 与 Knowledge Index 投影         | M3、M4       | P1        |
| M7  | Knowledge Graph / Relation Projection | M3、M4       | P1        |
| M8  | 规模化、复杂查询和可选扩展                         | M4、M5、M6、M7 | P2 / 条件启动 |
| M9  | 前端工作台与可视化配置                           | M1、M2、M3、M4 | P1        |
| M10 | 架构收敛与多轮会话（P0）                         | M1–M9          | P0        |
| M11 | P1 深化：授权缓存、OTel、多轮改写                 | M10            | P1        |
| M12 | 正确性加固与架构收敛（P0/P1）                     | M11            | P1        |
| M13 | 生产就绪与架构收敛（P0/P1/P2）             | M12            | P0/P1/P2  |

M3 完成后形成可供内部试点的核心 RAG MVP。对外企业生产上线至少还要完成 M4 中的身份、审计、密钥和运营要求。M6 与 M7 相互独立，可以分开交付。M9 只重构前端工作台并开放数据库级热改配置，不依赖 M8，也不改变 M8 的条件启动门槛。M12 在 M8 条件扩展前完成正确性加固与边界收敛；M8 的任何候选扩展以 M12 完成为前置。M13 在 M12 后统一承接租户隔离纵深、数据面弹性、企业生产就绪与架构收敛：A 段 P0 未完成前不得对外承诺企业 GA；C 段契约收敛已完成；B 段分“自服务线”“POC 入场线”和“GA 交付线”推进（自服务线无需客户触发），D 段条件项在证据或客户需求确认后启动；M13 的数据面压测结果作为 M8 容量证据的输入，但不替代 M8 的启动门槛。

## M0：工程骨架与本地环境

**目标**：开发者和自动化 Agent 可以从干净环境重复启动服务、执行迁移和运行测试。

**范围**：

- [x] 建立 `cmd/api`、`cmd/worker`、`services/docreader`、`web`、`migrations`、`deploy/docker-compose` 的最小目录结构。
- [x] 建立 Go API、React/TypeScript 前端和 Python Docreader 的健康检查入口。
- [x] 建立 Docker Compose 本地环境：PostgreSQL、Redis、MinIO、API、Worker、Docreader、Web。
- [x] `.env.example` 中每个被 Compose 或应用读取的变量都有明确用途；启动时校验必填配置并给出可读错误。
- [x] 实现数据库迁移入口、种子数据入口、统一日志和 `/healthz`、`/readyz`。
- [x] 建立 Makefile 或等价命令，提供 `dev-up`、`dev-down`、`migrate`、`test`、`lint` 等常用任务。
- [x] 建立 CI：格式检查、静态检查、单元测试、前端构建和容器构建。
- [x] 冻结 MVP 首批文件格式：数字 PDF（必须有可提取文本层）、DOCX、Markdown、TXT；XLSX、PPTX、HTML 和图像 OCR 后续扩展。
- [x] 确认首期 BM25 实现、PostgreSQL/pgvector/ParadeDB 的版本兼容矩阵，并在 Compose 中实际验证迁移和索引创建。

**验收门槛**：

- 新环境按 README 指令可以启动全套依赖并通过 readiness 检查。
- 空数据库可以完成迁移；重复执行迁移命令安全失败或无副作用。
- Compose 中没有真实密钥；真实 `.env` 被 Git 忽略。
- CI 在无外部 LLM 凭据时仍能完成基础测试和构建。

**暂不做**：Kubernetes/Helm、高可用、多区域、生产密钥轮换。

## M1：身份、租户与知识库授权

**目标**：先建立可信的身份上下文和可测试的租户/知识库边界，所有后续用例都从同一授权入口进入。

**范围**：

- [x] 实现 `users`、`tenants`、`memberships`、`knowledge_bases` 的最小领域模型和迁移。
- [x] 提供仅本地/测试使用的开发身份注入方式；明确禁止将开发身份模式用于生产。
- [x] 实现 `AccessContext`、`AuthorizationPort`、`AuthorizationScope` 和 Casbin Adapter。
- [x] 首期权限粒度限制为租户成员角色与知识库角色；统一 `Owner`、`Admin`、`Editor`、`Viewer` 的动作矩阵。
- [x] `AuthorizationScope` 首期输出主体、租户、允许访问的知识库 ID、capabilities 和 ACL 版本，不把 Casbin matcher 或 policy row 暴露给业务模块。
- [x] 实现知识库创建、列表、详情、更新、删除及成员授权 API；React 页面仅呈现后端允许的动作。
- [x] API、Repository 和检索接口都强制携带 tenant/resource scope；禁止按客户端传入 ID 直接裸查。
- [x] 保留授权审计接口；具体审计面板在 M4 实现。

**验收门槛**：

- 用户无法跨租户读取、修改或删除知识库；覆盖伪造 ID 和直接 API 调用测试。
- Viewer 无法写入，Editor 无法管理成员，授权失败返回一致错误码并记录主体、动作和资源。
- HTTP、Worker 和测试用例通过同一授权服务构造访问范围。

**暂不做**：生产 OIDC/SSO、API Key、文件夹继承、单文档共享、OpenFGA、OPA。

## M2：Evidence 入库流水线

**目标**：将一个上传文件可靠地转为可检索、可追溯且带权限元数据的 Evidence Package。

**范围**：

- [x] 实现知识库内文件上传、大小/MIME 校验、对象存储写入和 `DocumentVersion` 创建。
- [x] 实现 Docreader gRPC 契约、数字 PDF/DOCX/Markdown/TXT 解析和 `NormalizedDocumentV1`。
- [x] MVP 对纯扫描 PDF 及包含扫描页的混合 PDF 返回稳定错误码 `unsupported_scanned_pdf`，明确显示不支持，不允许静默略过页面或索引部分文本。
- [x] Docreader 在受限容器中运行：非 root、只读根文件系统、移除 capabilities、Docker 默认 seccomp、无外网、CPU/内存/PID/超时限制、任务临时目录清理；不挂载 Docker Socket 和宿主机目录。
- [x] 实现清洗、结构化、父子 Chunk、页码/标题/来源位置和内容哈希。
- [x] 外置切分策略：`Chunker` 端口 + `RuneChunker` 实现，参数由 `CHUNK_SIZE`、`CHUNK_OVERLAP`、`CHUNK_SPLIT_MARKERS`、`CHUNK_MIN_SIZE` 注入；启动时校验区间；内嵌常量与 `splitRunes` 已移除。
- [x] 实现 Embedding Adapter 和关键词索引 Adapter；写入 pgvector 与 M0 冻结的 BM25 实现。
- [x] Embedding 模型配置化：`Embedder` 接口 + `local`/`remote` 两种 Adapter，维度、批量和超时由环境变量注入；`chunks` 记录 `embedding_model`；`APP_ENV=production` 禁止本地哈希向量；启动时校验维度为正整数。
- [x] 产出 `EvidencePackageV1`；队列消息传 Package ID/版本/幂等键，不传整篇文档内容。
- [x] 实现 Pipeline A 的 `pipeline_runs`、`stage_runs`、任务重试和阶段状态迁移。
- [x] 以 `pipeline_runs/stage_runs` 为处理状态唯一事实源；如保留 `ingestion_jobs`，它只能是面向用户的聚合视图，不能维护第二套阶段状态。
- [x] API 数据库事务通过 Outbox 投递入库任务；Worker 使用 Inbox/幂等键避免重复切分、Embedding 和索引。
- [x] 文档删除或重处理可使旧版本退出检索，并阻止旧任务覆盖新版本。
- [x] 扩展 docreader 解析格式（2026-10-30）：在数字 PDF/DOCX/Markdown/TXT 之外新增 `.xlsx`、`.pptx`、`.html/.htm`，仍用 Python 标准库（`zipfile`/`ElementTree`/`html.parser`），输出同一 `NormalizedDocumentV1`（heading/paragraph）并带 sheet/slide/行号来源；Excel 日期序列号转 ISO 日期，PPTX 按 `p:sldIdLst` 而非文件名排序取页，HTML 剥离脚本样式且永不被内联预览；上传白名单、连接器白名单与 `/readyz` `supported_formats` 同步为七种格式。OLE 二进制 `.xls/.ppt` 返回 `unsupported_legacy_office`，损坏包返回 `unsupported_corrupt_document`，超限包返回 `document_too_complex`（三者均为终态、不重试）。

**验收门槛**：

- 上传支持的文件后可观察各阶段状态，最终成为 `EvidenceReady`；失败有明确阶段、错误码和可重试状态。
- 重复投递同一任务不会生成重复 Chunk 或错误覆盖版本。
- 越权用户不能上传到或读取其他租户/知识库的文件及对象存储内容。
- 超大文件、错误 MIME、解析超时和解析器崩溃不会拖垮 API/Worker；临时文件会清理。
- 集成测试覆盖数据库、Redis、对象存储和 Docreader。

**暂不做**：扫描 PDF（包括混合扫描页 PDF）、OCR/版面识别、图片解析、OLE 二进制 `.xls/.ppt`（及 `.doc`）、PPTX 演讲者备注/图表/SmartArt、Excel 公式重算与合并单元格值扇出、Wiki/Relation 投影、外部连接器、人工 Chunk 编辑。

## M3：授权 RAG 与引用交付（MVP Gate）

**目标**：用户可以查看已授权文档的解析内容，对有权访问的知识库提问，并获得流式回答和可验证的原文引用。文档内容预览是 RAG 引用交付的前置产品能力，不等同于 LLM 问答。

**范围**：

- [x] 实现会话、消息、查询请求和 SSE 事件持久化/续传。
- [x] 实现文档详情页：处理状态、原始文件受控预览、解析内容预览和 Chunk 分页查看（列表只含可检索子块，父块按 Chunk ID 展开，避免与子块重复展示同一段文本）；上传成功后可从知识库列表进入详情页。
- [x] 实现只读 `DocumentPreviewV1` 和 `ChunkPageV1` 查询接口；按文档反查知识库并统一执行 `AuthorizationScope`，不得通过对象存储 URL 或 Chunk ID 绕过租户/知识库权限。
- [x] 只有当前版本达到 `EVIDENCE_READY` 才展示解析内容和 Chunk；处理中、失败、删除和被替换版本展示明确状态，不展示部分或过期内容。
- [x] 补齐知识库下的文档浏览入口：`GET /api/v1/knowledge-bases/:id/documents`（`DocumentPageV1`，游标分页）与 React 知识库详情视图，使已入库文档在刷新后仍可发现、可进入详情、可替换为新版本和删除。删除与替换上传的接口自 M2/M3 起已交付并验收，此前只是缺少界面入口；重新解析、版本历史和删除后恢复仍属于 M4。
- [x] 实现 QueryPlan 的首期固定策略：事实类问题只查询 Evidence Index；不先建设 LLM 意图 Agent。
- [x] BM25 与向量召回并行执行，所有查询在召回时强制使用 `AuthorizationScope` 过滤 tenant、knowledge base 和可用版本。
- [x] 实现 RRF 融合、去重、父块/邻块扩展、Top-K 和上下文 Token 限制；Rerank 做成可配置能力，先以离线评估决定默认开关。
- [x] 建立 `config/prompt_templates/` 目录并外置首批 Prompt（系统提示、上下文模板、fallback、查询改写、摘要、知识库描述、会话标题）；Go 代码不出现 Prompt 字面量；模板 ID 引用在启动时校验。
- [x] 检索参数实现三级覆盖：YAML 全局默认 → 知识库级覆盖（数据库，审计）→ 会话级覆盖；服务端做区间校验，向量阈值 0-1、Rerank 阈值 -10 到 10、Top-K 0-200。
- [x] LLM Adapter 以短引用 ID 接收证据；模型不能自行创建可持久化引用。
- [x] 实现引用注册、Citation Validation、来源定位和消息落库；对最终 EvidenceSet 执行权限和版本二次校验。
- [x] 在线问答在 API 请求生命周期内执行并 SSE 输出；Redis/Asynq 不承载普通同步聊天请求，只处理明确的后台长任务或补偿任务。
- [x] 建立首批人工校验的问答评估集，至少覆盖事实查找、无答案拒答、跨文档问题和权限负向样例。
- [x] 对 Prompt Injection、来源冲突、证据不足、超时、模型错误和客户端断连定义行为。

**MVP 验收门槛**：

- 从上传文件到可提问、回答和点击引用定位原文形成端到端闭环。
- 从上传文件到文档详情、解析内容、Chunk 位置和问答引用定位形成端到端闭环；详情页预览与引用展开使用同一文档版本和权限边界。
- 刷新后仍能从知识库视图列出已入库文档并执行进入详情、替换为新版本和删除；被删除的文档不再出现在列表和检索结果中。
- 引用只能来自本次已授权 EvidenceSet；不存在或越权的引用被拒绝输出。
- 权限负向用例零泄漏；无证据问题明确拒答，不用模型常识填空。
- SSE 的事件顺序、错误、完成状态及断线续传可通过自动化测试。
- 在固定评估集上记录检索和引用指标，并由产品/架构负责人确定发布阈值。

**MVP 定义**：M0-M3 完成后可启动内部试点。面向企业客户的生产发布还必须通过 M4 安全与运维门槛。

## M4：企业治理与可运营性

**目标**：把内部试点升级为可接入企业身份、审计和支持持续运行的服务。

**范围**：

- [x] 接入一个 OIDC Provider；定义登录、登出、回调、租户映射、会话更新和密钥轮换行为。协议级集成测试使用 wire-level 测试 Provider 覆盖 discovery、PKCE/nonce、签名校验与 issuer 不匹配；真实 IdP 联调需要部署方提供 issuer/client 凭据。
- [x] 实现 API Key 哈希存储、capabilities、知识库范围、过期/撤销和审计。
- [x] 完成角色/共享关系的唯一事实源及 Casbin 策略投影刷新机制；权限变更必须及时失效缓存和派生结果。
- [x] 实现文档版本历史、重新解析、删除、恢复/清理规则；文件夹和 Chunk 人工修订按“根据需要”不纳入本里程碑（延续 M2/M3 的“暂不做”），当前以自动版本与回滚满足生命周期要求。
- [x] 完成 Outbox Publisher、Inbox 幂等、死信、人工重试/取消、TaskInspector 和 reconciliation。
- [x] 完成限流、配额、审计查询、Worker Pool 基础隔离和告警指标。
- [x] 增加备份恢复演练、迁移兼容检查、优雅关闭和故障演练文档。

**验收门槛**：

- OIDC、API Key 和角色权限的正负向集成测试通过。
- 角色撤销后，后续检索不得继续使用旧授权缓存或暴露已撤权内容。
- Redis/Worker 重启、重复 Outbox 发布、死信重放和 reconciliation 后数据状态一致。
- 备份可以恢复到新环境；关键队列、解析失败率、检索耗时和模型错误有可观测信号。

## M5：外部数据源和增量同步

**目标**：让外部数据源复用 Pipeline A，不绕过文档版本、ACL 和 Evidence 契约。

**范围**：

- [x] 先实现一个有明确用户需求的连接器，不同时铺开多种网盘/IM。
- [x] 连接器凭据加密存储；同步任务支持 cursor、增量变更、删除 tombstone、限流和续跑。
- [x] 同步产物统一转换为 SourceObject/DocumentVersion，进入现有 Evidence Pipeline。
- [x] 支持按连接器/知识库取消同步、重试、查看运行记录和权限映射。

**验收门槛**：

- 首次全量同步、增量更新、删除、权限变更和中断续跑均可重复执行且无重复文档。
- Connector 不直接写索引，不绕过 Pipeline A 和授权端口。

## M6：LLM Wiki 与 Knowledge Index

**目标**：基于已授权 Evidence Package 构建可追溯、可重建的知识页面，不改变 RAG 事实来源。

**范围**：

- [x] 实现 `wiki_enabled` 策略开关、Wiki Projection Run/Stage 状态和独立重试。
- [x] 实现 Wiki 页面、页面版本、来源 Chunk 映射、生成模型/提示词版本、审核状态和 ACL 版本。
- [x] 页面生成及更新只消费 EvidencePackage，不读取原始对象绕过第二层。
- [x] 实现 Knowledge Index 检索适配器、来源权限约束、过期/撤权失效和重建。
- [x] 实现人工审核、发布、回滚及 `ProjectionJoin`；Wiki 故障不影响 Evidence RAG。

**验收门槛**：

- 每个页面段落或内容块可追溯到来源版本和 Chunk。
- 多来源页面不得向无权用户暴露任一受限来源的内容；ACL 变更后派生页面及时失效。
- Wiki 失败/重试/重建不改变 Evidence Index，Join 状态符合 `KnowledgeReady/KnowledgePartial` 规则。

## M7：Knowledge Graph / Relation Projection

**目标**：建立有来源证据、权限过滤和独立生命周期的实体关系投影。

**范围**：

- [x] 实现 `graph_enabled` 策略开关、实体/关系抽取 Schema、Relation Projection Run/Stage 和失败重试。
- [x] 首期 Relation Store 使用 PostgreSQL 表；实体、关系、别名、来源 Chunk、ACL 和快照关系完整。
- [x] 实现实体规范化/合并的可审计规则，抽取结果可审核、失效和重建。
- [x] 实现有深度/节点数上限的关系查询，所有节点、边和路径查询均受 `AuthorizationScope` 约束。
- [x] 实现 ProjectionJoin；Relation 失败不阻塞 Wiki 或 Evidence RAG。
- [x] 用真实问答集验证关系查询相对纯 RAG 的收益，再决定是否保留复杂图查询功能。（评估已完成：V2 为 30 文档 / 135 子块 / 34 用例（28 可答、20 多跳、6 负例），多跳 graph 100% vs strict RAG 70%，rescue 6、hop exact 100%、负例 100%，delta +30%，harness 建议 `keep-bounded-graph-query`；同一集合四次独立索引构建下 strict RAG 为 85%/60%/80%/70%，报告已声明重建敏感性，发布决策前应重复运行；是否物理裁剪复杂图查询由产品依据报告决定，M7 不删除已验证的接口。）

**验收门槛**：

- 每条关系可回溯到来源文档版本和 Chunk；无来源关系不能进入可用快照。
- 通过隐藏节点、隐藏边、共享实体和多跳路径用例验证无侧信道越权。
- 重复抽取可幂等，来源删除/版本替换后关系失效或重建结果正确。
- 不因引入图谱而要求所有查询调用图检索。

## M8：规模化与条件扩展

**目标**：只在实测瓶颈或明确产品需求出现时扩展基础设施和 Agent 能力。

**候选工作项**：

- [ ] 基于文档量、索引写入、查询延迟和运营成本的压测结果，决定是否迁移 OpenSearch/Milvus。召回侧已有 `KeywordSearcher`/`VectorSearcher` 端口，但索引写入仍为 PostgreSQL 实现，迁移需同时改造写入侧。
- [ ] 基于多跳查询延迟、查询复杂度和关系规模，评估 Neo4j/其他图数据库；迁移必须通过 `RelationStore` 端口（`internal/relationstore`，首期实现 `internal/platform/relationstore`），不泄漏厂商查询类型。该端口已于 2026-11-03 落地（ADR 0001），M8 仍未开始。
- [ ] 只有出现动态分支、循环检索、工具调用、人工审批或可恢复长任务时，才评估 LangGraph/Agent 编排。
- [ ] 根据多租户规模和访问关系复杂度，评估 OpenFGA；不得在没有迁移方案时与 Casbin 双写授权事实。
- [ ] 基于部署规模和 RTO/RPO 要求，实施 Kubernetes、分片、多区域和高可用。企业 GA 形态的 HA/K8s 由 M13 B1/B2 交付；本项只评估超出 M13 规模的多区域/超大规模型，不重复立项。
- [ ] 按真实渠道需求增加 MCP、IM、Widget 和复杂连接器。
- [ ] 扫描件/OCR 能力由 M13 B7a 统一承接（2026-11-07 计划对齐），M8 不再重复立项。B7a 未完成前，MVP 继续拒绝扫描 PDF，不静默略过页面；若目标客户明确需要扫描件，B7a 即为该能力的唯一交付入口。

**前置**：M10（架构收敛与多轮会话）完成后再启动任何候选扩展；没有 M10 的契约与写端口，容量结论无法直接用于迁移决策。

**启动门槛**：每项候选扩展都要附带可复现的容量数据或已确认的产品需求、成本评估、迁移回滚方案和验收测试。没有证据时不启动。

**容量基线工具（2026-10-28）**：`make m8-capacity` / `make m8-capacity-validate` 提供启动门槛所需的容量证据：在本地栈按固定种子写入确定性语料，记录上传/入库吞吐、各阶段耗时、检索 P50/P95、关系投影与 depth 1–3 图查询延迟、未知种子负例与 PostgreSQL 表体积/行数，产出 `tests/eval/m8_capacity_report.json`（`M8CapacityReportV1`）。报告附 7 项候选的证据登记，`startedCandidates` 恒为空；该工具只收集证据、不启动任何候选扩展，M8 状态保持未开始。成本评估、迁移回滚方案与验收测试仍须在候选扩展立项时逐项补齐。

## M9：前端工作台与可视化配置

**目标**：参照本地 WeKnora 的信息架构和视觉语言，把单页管理台重构为可日常运营的前端工作台，并只开放数据库级可安全热改的配置；设计见 DESIGN.md §4.6。

**依赖**：M1、M2、M3、M4。M5/M6/M7 的界面仅在既有 API 已存在时接入，不新增后端能力；与 M8 独立，不触发 M8 的任何条件扩展。

**范围**：

- [x] 应用外壳迁移到 React Router + Ant Design + TanStack Query + Zustand + i18next，保留 DESIGN.md §4.1 的技术边界；不引入 Vue/TDesign，也不复制 WeKnora 源码。
- [x] 建立设计令牌（品牌绿、语义色、圆角、间距、字号、明暗主题）并替换现有原生 CSS；支持 light/dark/system。
- [x] 左侧导航（知识库/问答/运维）、页面标题区和可折叠侧边栏；导航只展示后端允许的入口。
- [x] 知识库列表改为卡片网格，知识库详情包含文档、成员和投影页签，Chunk 在文档详情内展示；问答沿用独立工作台；M1-M4 既有流程保持可用。
- [x] 知识库设置采用分区弹窗/抽屉：基本信息、检索与索引、成员、投影、数据源、危险区；权限不足时只读或隐藏，投影/数据源在对应 API 不存在时不显示空壳。
- [x] 新增 `GET /api/v1/knowledge-bases/{id}/configuration`（`KnowledgeBaseConfigurationV1`），返回索引开关、检索参数三层来源与只读系统配置，不返回密钥或连接串。
- [x] 新增 `PUT /api/v1/knowledge-bases/{id}/retrieval-config`，按整体替换语义保存知识库级检索覆盖，`{}` 表示清除覆盖；保留现有 `PATCH` 的合并语义。
- [x] 检索与索引设置使用“设置行”表单：显示继承/覆盖状态、单位、范围和生效值；前端与服务端复用同一校验规则，保存后写审计。
- [x] 环境/YAML 项（Embedding 来源/模型/维度、切分、Chat/Rerank/Parser）只读展示来源和生效方式，不提供伪造编辑控件。
- [x] 问答、引用展开、文档预览和运维面板按新令牌重做视觉；空态、错误态、加载态和异步任务反馈一致。
- [x] 补充前端组件测试、后端配置接口单元/集成测试，以及 M1-M4 回归测试。

**验收门槛**：

- M1-M4 的用户流程无回归：登录/租户切换、知识库 CRUD、成员管理、上传/重解析/删除、文档预览、问答与引用、API Key 和运维面板。
- 配置读取与保存按知识库权限判定：viewer 只读，editor 及以上可写，越权返回 403 且无数据泄露；非法值返回 400；每次保存写入审计。
- 检索参数保存后下一次查询生效；索引开关关闭后对应通道停止参与检索但既有索引不删除；Wiki/Graph 开关触发投影失效/重建，界面如实展示状态。
- `PUT` 传 `{}` 能清除知识库级覆盖并回退全局默认；`PATCH` 仍为合并语义；界面不存在无法清除覆盖的假“恢复默认”按钮。
- 界面不返回、不展示任何密钥、连接串或对象存储键；只读配置没有可编辑控件。
- light/dark/system 主题、既有断点和键盘操作通过手动检查；文字与控件对比度达标。
- `npm test`、`npm run build`、`tsc` 检查（如启用）、`make lint` 与 `./scripts/m1_acceptance.sh` 至 `m4_acceptance.sh` 按各脚本既有运行模式全部通过后，才能更新状态为已完成。
- 未引入 DESIGN.md §4.1 之外的主要前端框架，未复制 WeKnora 源码或 TDesign 主题。

**暂不做**：按知识库配置切分粒度；Embedding 模型/维度热切换；统一配置中心；Agent/MCP/IM/OCR 前端；自定义主题编辑器；WeKnora 的会话列表、分享和活动流完整复刻。

## M10：架构收敛与多轮会话（P0）

**目标**：在 M8 条件扩展前收敛模块边界与契约，并把多轮会话上下文纳入默认问答；不改变单轮行为，不引入外部检索引擎或微服务拆分。

**依赖**：M1–M9。M8 的任何候选扩展以本里程碑完成为前置。

**范围**：

- [x] 任务契约上移到 `contracts/tasks`（`Ingestion`/`Sync`/`Projection`），领域包用类型别名；`internal/platform/queue` 只依赖契约，不再 import `ingestion`/`datasource`/`knowledgeprojection`。
- [x] Worker handler 从 `main.go` 抽到 `cmd/worker/handlers.go`，按 task type 注册。
- [x] Evidence Index 写端口补齐 `IndexChunks`：chunk 行仍由 Evidence Store 持久化，关键词/混合索引适配器通过端口接收同一批文档；PostgreSQL 实现为 no-op。
- [x] 维护任务单实例化：一个 worker 副本持有 Postgres session advisory lock 并在整个生命周期内执行每个 tick，其余副本记录 `maintenance_lock_skipped`；leader 退出时锁随连接释放，下一 tick 自动接管。
- [x] `retrieval.Planner` 端口与 `EvidencePlanner`：计划构造从 `Retrieve` 抽出，`QueryPlan` 记录 `historyTurns`；默认执行器仍是 Evidence-only。
- [x] 多轮会话上下文：`remote` 适配器按 system → history → 当前问题的顺序发送；只回放“user + COMPLETED assistant”完整轮次，拒绝/失败/悬空问题不进历史；`CHAT_HISTORY_TURNS=0` 可关闭。
- [x] HTTP 按资源拆分：`auth`/`knowledge_bases`/`documents`/`conversations`/`connectors`/`projection`/`operations`/`knowledge_base_config`，`RegisterRoutes` 统一编排；87 条业务路由路径不变。
- [x] OpenAPI 契约 `api/openapi/openapi.yaml` 覆盖全部业务路由；`openapi_test.go` 双向校验路由与 spec，前端 `generated.ts` 由 spec 生成并在 CI 校验无漂移。
- [x] 验收回归：`make test`、`make lint`、m2/m3/m4 acceptance、双 worker 维护锁冒烟、单轮 m3 评估指标不下降。

**验收门槛**：

- `gofmt`/`go vet`/`go test ./...`/`npm test`/`npm run build` 通过；OpenAPI 覆盖测试 87/87。
- m2：上传 → `EVIDENCE_READY` → 关键词检索仍命中（验证 `IndexChunks` 不改变 Postgres 行为）。
- m3：单轮问答、引用、拒答、权限负向不回归；同一会话第二轮请求体包含上一轮 user/assistant；`CHAT_HISTORY_TURNS=0` 时与旧行为一致。
- m4：双 worker 下每个维护周期只有一个实例执行 purge/reconcile/schedule；单实例验收行为不变。
- m1–m4 路由路径与状态码不变；OpenAPI 与前端生成类型无 diff。

**暂不做**：检索侧多轮指代改写、Wiki/Graph 进入默认 QueryPlan、授权作用域缓存、OTel 替换自研 metrics、Repository 全量拆分、OpenSearch/图数据库迁移。

## M11：P1 深化（授权缓存、OTel、多轮改写）

**目标**：在 M10 边界收敛的基础上补齐生产排障与多轮检索能力；不改变单轮默认行为，不引入外部检索引擎。

**依赖**：M10。

**范围**：

- [x] 授权：Casbin 改为 per-tenant 策略投影，按租户独立重建；`BuildScope` 增加进程内 L1 与 Redis L2 scope 缓存（30s），revision 进入缓存 key；每次请求仍读取租户 revision，撤权不等待 TTL；`BumpRevision` 只失效该租户。
- [x] OTel：新增 OTLP/HTTP 可选导出；HTTP 中间件续接 W3C `traceparent` 并返回 `X-Trace-ID`；检索、远程模型、worker task 增加 span；`http_request` 日志带 `trace_id`；空 endpoint 仍生成 trace id，供日志关联。
- [x] 多轮改写：新增 `retrieval.Rewriter` 端口与 LLM 改写器；仅在存在历史且使用真实 chat 适配器时调用，失败/空输出/本地适配器回退原问题；新增 `query_rewrite` 与 `query_rewrite_system` 模板；`QueryPlan.rewrite` 记录实际检索问题。
- [x] 配置与文档：`OTEL_EXPORTER_OTLP_ENDPOINT`、`OTEL_SERVICE_NAME`、`CHAT_QUERY_REWRITE_ENABLED`、`CHAT_QUERY_REWRITE_TIMEOUT_SECONDS`；运维手册新增 Tracing 章节。

**验收门槛**：

- `make test`、`make lint`、m3/m4 acceptance 通过；m4 的 ACL 撤权/缓存失效断言不回归。
- 两轮实测：第一轮 `COMPLETED`，第二轮 `query_plan.historyTurns=2` 且 `query_plan.rewrite` 为独立问题，回答正确并带引用。
- 授权撤销后 `BuildScope`/`Authorize` 立即拒绝；另一租户策略不被重建。
- OTel 空 endpoint 下 `/healthz` 返回 `X-Trace-ID`；配置 OTLP 端点后 api/worker 可导出，不阻塞请求。

**暂不做**：跨队列父子 trace（当前 worker span 用 `trace.id` 关联）、OpenFGA、Redis scope 主动删除（revision key + TTL 自然淘汰）。

## M12：正确性加固与架构收敛（P0/P1）

**目标**：在不拆分微服务、不引入外部检索引擎和外部图数据库的前提下，修复跨租户运维、Inbox 租约、请求信任边界等正确性缺口，并把流水线运行时、检索执行器、连接器端口、配置与契约边界收敛为可扩展结构。本里程碑不改变现有 87 条业务路由、响应契约和单轮问答行为，M1–M11 验收结果不得回归。

**依赖**：M11。M8 的任何候选扩展以本里程碑完成为前置。

**范围**：

执行顺序为 A → B → C → D → E。A 必须先完成；B–E 可按依赖独立交付，但每一批必须单独通过验收门槛后才能勾选。

**A. 正确性与安全（P0）**

- [x] A1 `/ops` 租户边界：`Ingestion.Reconcile` 增加 `tenantID` 并由 HTTP 从 `AccessContext` 注入；逐项核查 `GET /ops/tasks/:key`、dead-letters、pipelines 与 metrics 的租户过滤；全平台修复动作改为独立高权限入口，不向租户 owner/admin 开放。已实现（2026-11-04）：HTTP 注入租户、跨租户负向测试通过，批次 A 门禁已通过（2026-11-05）。
- [x] A2 Inbox 租约：迁移新增 `lease_owner`、`lease_until`；`claimInbox` 改为条件更新原子认领，只允许认领空闲或租约过期的行；执行期间心跳续租；`reconcile` 只回收过期租约，不再按 `updated_at` 直接判失败。已实现（2026-11-04）：租约迁移、原子认领、心跳与过期回收完成，`-race` 定向测试通过，批次 A 门禁已通过（2026-11-05）。
- [x] A3 Reparse 幂等：幂等键改为“文档 + 目标版本 + 阶段”，重复请求复用已有运行，不新建 PipelineRun。已实现（2026-11-04）：目标版本由文档 + 内容哈希确定，连续与并发 reparse 均只产生一个版本与 PipelineRun，定向 `-race` 测试通过，批次 A 门禁已通过（2026-11-05）。
- [x] A4 类型化错误：`apperror` 增加 Validation/Conflict/NotReady 等类型；`writeError` 移除 `strings.Contains` 分类，统一按错误类型映射状态码与错误码；建立可枚举的错误码目录。已实现（2026-11-04）：新增 `ValidationError` 与 `apperror.Code*` 错误码目录；`writeError` 只按 `errors.As/Is`、`json.SyntaxError`、`json.UnmarshalTypeError`、`io.ErrUnexpectedEOF`、`http.MaxBytesError` 映射状态码，消息子串分类已删除；HTTP 可达的校验错误（检索参数、会话/检索/图查询、知识库、数据源、身份、入库、租户角色、任务检查）统一返回 `invalid_request`；修复前负向测试“internal message with required”先失败（500 被误判为 400）后通过；非法 `sessionOverride` 返回 400 且错误码稳定。`go test ./...`、`go vet ./...`、gofmt（去 CRLF）通过，批次 A 门禁已通过（2026-11-05）。
- [x] A5 请求信任边界：设置 `SetTrustedProxies`；审计、限流和配额只使用可信代理链解析出的客户端 IP；评估并落实 CSRF 防护，cookie 会话不使用无防护的跨站写请求。已实现（2026-11-05）：新增 `HTTP_TRUSTED_PROXIES`（代理 IP/CIDR，空表示不信任任何代理，启动校验拒绝 `0.0.0.0/0` 与 `::/0`），路由据此设置 `SetTrustedProxies`，审计与登录 IP 只取可信代理链，畸形转发值回退 TCP 对端；伪造 `X-Forwarded-For` 与可信代理链两个负向测试均在修复前失败、修复后通过；cookie 会话的 POST/PUT/PATCH/DELETE 校验 `Origin`（缺失时回退 `Referer`）与请求 Host、`WEB_PUBLIC_URL` 或开发工作台一致，跨站写请求返回 403；限流与配额按租户计费，不读取客户端 IP。`go test ./...`、`go vet ./...`、gofmt（去 CRLF）通过，批次 A 门禁已通过（2026-11-05）。
- [x] A6 敏感操作权限矩阵：对 purge、rollback、review、publish、同步取消逐项复核权限与审计；补充 API Key 拒绝矩阵。已实现（2026-11-05）：文档 purge 与版本 rollback 改为仅接受 session 凭据（API Key 即使持有 `knowledge_base:delete`/`write` 也返回 403），并分别写入 `purge`/`rollback` 审计；Wiki 审核、发布、回滚与图快照审核复核为 `manage_members` + 仅 session，Wiki 回滚改用独立 `wiki_rollback` 审计动作，不再记为发布；同步取消复核为租户 owner/admin + 仅 session 并已有 `sync_cancelled*` 审计；新增 API Key 拒绝矩阵测试（文档 purge/rollback、Wiki review/publish/rollback、同步取消），其中 purge/rollback 与 Wiki 回滚审计测试在修复前失败；`go test ./...`、`go vet ./...`、gofmt（去 CRLF）通过，批次 A 门禁已通过（2026-11-05）。

**B. 流水线运行时收敛**

- [x] B1 新建 `internal/pipeline`：统一 claim/lease/heartbeat/complete/fail/outbox 重开与死信处理，先迁移 ingestion，保持阶段定义和状态机语义不变。已实现（2026-11-05）：新增 `Runtime`（Claim/Heartbeat/Start/Complete/Fail/FinishInbox）、`ReopenEvent`/`RequeueEvent`、`UpsertDeadLetter`/`FailProcessingInbox`；ingestion 的 worker 阶段落盘改为 `Stage` 钩子，reconcile 重排、lifecycle 重开与 inspector 死信统一调用该包，阶段定义与状态机未改；新增流水线运行时与 ingestion 阶段链定向测试，`go test ./...`、`go vet ./...`、gofmt（去 CRLF）与定向 `-race` 通过，批次 B 门禁已通过（2026-11-05）。
- [x] B2 迁移 knowledgeprojection：Wiki 与 Relation 共用运行时机制，但保留各自阶段定义、运行状态和失败边界，不合并两者的业务状态机。已实现（2026-11-05）：knowledgeprojection 接入 `pipeline.Runtime`，Wiki 与 Relation 保留各自阶段定义、运行状态和失败边界；m6/m7 acceptance 通过。
- [x] B3 合并 Outbox 事件重开：worker、lifecycle、reconcile、projection 四处重复实现收敛为一处。已实现（2026-11-05）：`ReopenEvent`/`RequeueEvent` 收敛到 `internal/pipeline`，worker、lifecycle、reconcile、projection 复用；m4 死信重放验收通过。

**C. 检索与能力扩展点**

- [x] C1 可编排检索执行器：引入 `RecallChannel`、`FusionStrategy`、`PlanExecutor`，由 `QueryPlan` 决定通道、TopK、Rerank 与融合策略；现有 BM25/向量两路召回改为默认组合，新增通道只注册不改主干。已实现（2026-11-05）：新增 `RecallChannel`/`FusionStrategy`/`PlanExecutor`，默认 keyword+vector+RRF；golden 与单测通过，m3 检索指标未下降。
- [x] C2 Capability Registry：能力名称、校验规则、门控行为和状态字段集中注册；新增能力不修改两份 switch。已实现（2026-11-05）：`capabilityRegistry` 与 `projectionGates` 集中能力校验、门控与状态字段。
- [x] C3 Connector 端口：定义 `Connector` 接口与按 type 的工厂；把 `datasource.Service` 拆为连接器、同步运行和维护任务三部分，`http_manifest` 迁为首个实现。已实现（2026-11-05）：`Connector` 接口与工厂落地，`datasource` 拆为 connectors/syncruns/maintenance，`http_manifest` 为首个实现；m5 acceptance 通过。

**D. 服务边界与依赖方向**

- [x] D1 拆分 conversation：会话、消息、事件流、答案编排分离，对外 Service 契约不变。已实现（2026-11-05）：conversation 拆为 sessions/events/answer/ports，对外 Service 契约不变；`make test` 通过。
- [x] D2 拆分 graph_query 与 ingestion lifecycle：查询、证据校验、快照审核分层；版本历史与崩溃恢复分开。已实现（2026-11-05）：graph_query/evidence/snapshot/runs 分层，ingestion lifecycle 拆 history/recovery/deletion；m6/m7 acceptance 通过。
- [x] D3 配置解耦：各领域改用自有 Options；移除 `retrieval.Params = config.RetrievalConfig` 别名；统一环境变量覆盖规则。已实现（2026-11-05）：各领域使用自有 Options，移除 `retrieval.Params` 别名，检索参数校验单源；依赖门禁通过。
- [x] D4 端口归位与观测注入：embedding、llm 端口移到消费方；`observability` 改为可注入接口，移除业务代码对 `Default()` 的直接依赖。已实现（2026-11-05）：embedding/llm 端口移至消费方，observability 改为可注入，业务代码不再直接调用 `Default()`。
- [x] D5 HTTP 依赖窄接口：按资源拆分 handler 对 `*app.Application` 的依赖，handler 只依赖自身所需服务接口。已实现（2026-11-05）：httpapi 按资源接收 `Deps`，不再引用 `*app.Application`。
- [x] D6 参数校验单一事实源：合并 `ValidateOverride` 与 `RetrievalConfig.Validate`；统一 `PATCH` 合并与 `PUT` 整体替换的语义与错误码。已实现（2026-11-05）：`ValidateRetrieval` 成为单一事实源，PATCH 合并与 PUT 整体替换语义统一；OpenAPI 契约测试通过。
- [x] D7 依赖方向门禁：CI 用 `go list` 校验允许的包依赖边，禁止领域包依赖 platform 实现、适配器反向依赖领域包。已实现（2026-11-05）：`cmd/checkdeps` 与 `internal/archtest` 接入 CI，非法依赖测试与 `make deps` 通过。

**E. 契约与模型治理**

- [x] E1 契约治理：OpenAPI 补齐 request/response schema；前端二选一——使用生成的 `generated.ts`，或移除生成与漂移检查；handler 使用显式 DTO，不再直接序列化 GORM model。已实现（2026-11-05）：OpenAPI 补齐 request/response schema，移除 `generated.ts` 与漂移检查，handler 使用显式 DTO；契约测试与前端构建通过。
- [x] E2 Model Registry 最小实现：以现有 embedding binding 为基础，支持按租户/知识库绑定 chat、embedding、rerank 模型；提供供应商健康检查、降级、配额与模型版本审计；Embedding 维度不匹配仍按索引契约拒绝。已实现（2026-11-05）：Model Registry、迁移 0020、知识库 chat/rerank 绑定、健康检查降级、配额与版本审计落地；双知识库绑定不同 chat 模型测试通过。

**验收门槛**：

- A1–A6 每项附一个修复前会失败的负向测试；跨租户 admin 调用 `/ops` 只能影响本租户；`/ops/reconcile` 不修改其他租户的 pipeline、inbox 与 dead letter。
- A2 在 `-race` 下运行双 Worker + 重复投递测试，同一 stage 只执行一次；进程崩溃后租约到期可被接管；reconcile 不误杀心跳中的任务。
- A3 连续三次 reparse 只产生一个 PipelineRun；A4 非法 `sessionOverride` 返回 400 且错误码稳定；A5 伪造 `X-Forwarded-For` 不改变审计 IP，跨站写请求被拒绝。
- 行为不回归：`make test`、`make lint` 通过；87 条路由路径、状态码与响应结构不变；m1–m4 acceptance 通过，触碰投影时 m6/m7 acceptance 通过。
- 检索质量：m3 评估门槛不下降——`recallAtK`、`citationAccuracy`、`groundedness`、`refusalRate`、`permissionNegativeDenials`、`injectionFlagRate` 为 1.0，`documentHitRate` ≥ 0.85；C1 另附固定查询 golden 用例，融合结果与基线一致或差异有显式说明。
- B1/B2/B3：全仓 claim/complete/fail/outbox 重开各只剩一份实现；ingestion 与 projection 的阶段重试、崩溃恢复、死信重放验收不回归。
- C1–C3：新增 fake recall channel 与 fake connector 契约测试；`http_manifest` 的增量、tombstone 与恢复语义不变。
- D1–D7：`httpapi` 不再引用 `*app.Application`；领域包不再 import 全局 `config`（知识库配置视图除外）；新增 `Ask` 全链路集成测试；依赖门禁在故意引入非法 import 时失败。
- E1–E2：OpenAPI 契约测试校验请求/响应体；前端不存在与生成类型重复的手写模型；两个知识库可绑定不同 chat 模型，维度不匹配被拒绝且切换写审计。
- 迁移可重复执行且可回滚；`docs/operations.md`、DESIGN.md 与本文件同步更新。

**暂不做**：微服务拆分或服务网格；OpenSearch/Milvus/Neo4j 接入；Agent、MCP、IM/Widget；Kubernetes/Helm；合并 Wiki 与 Relation 的业务状态机；全量 Repository 化；跨队列父子 trace。

## M13：生产就绪与架构收敛（P0/P1/P2）

**来源**：合并原 M13（架构纵深与弹性优化）、M14（企业生产就绪）与 M15（架构收敛与契约治理）。原 M13 A1–A3/B1 与原 M14 A1–A4 已交付，完整验收记录保留在本节末“已交付”小节；未完成项按执行顺序重排为 A/B/C/D 四段及 E 扩展方向，括号内保留原编号用于追溯。

**目标**：在不拆分微服务、不更换 PostgreSQL 主存储的前提下，先补齐企业生产所需的 P0 安全与运行时韧性，再按 POC 入场线与 GA 交付线交付企业能力，并收敛共享模型、鉴权、配置、前端契约与测试边界。完成后应能支撑中大型企业私有化生产与可重复交付，同时降低新增连接器、投影和模型供应商的边际成本。本里程碑不改变现有业务路由与 M1–M12 验收行为（当前口径：契约清单 143 个方法+路径条目、OpenAPI 116 条路径），也不替代 M8 的容量门槛。

**依赖**：M12 已完成；原 M13 A1–A3/B1 与原 M14 A1–A4 已交付。M8 保持独立的条件扩展里程碑：D8 先于 M8 的存储迁移（已并入当前阶段），D1/D6 分别以真实目标语料的强制 HNSW 数据面证据和图规模为触发证据。

**执行顺序（2026-11-18 修订：B6 拆分扩包，无客户阶段先做文件夹树 + 标签 + 批量）**：

排序原则：不依赖客户、可自验证的项先行；商业化与客户驱动项等付费 POC 或具名客户出现后启动，不由清单顺序驱动。

1. 门禁不变：A 段 P0 已完成（A1 单机口径、A2 自用豁免、A3/A4 完成）。对外商业 GA 仍需 A2 法务书面结论与本节“GA 门槛”逐项通过，但商业化动作在有付费 POC 前不启动。C 段 C1–C11 已完成，不再排期。
2. **当前阶段（无客户，自验证，2026-12-23 同步最新代码口径）**：无客户依赖的阶段性工程项与 B34/B35/B36/B37/B38/B39/B40 及视觉 OCR 第一/二刀（`B7a-1`/`B7a-2`）均已交付；`D9`（操作级短事务 + 显式 `InTx` 解耦并行召回）、Redis→Valkey（`8.1`，BSD-3-Clause）+ 分布式限流（`RATE_LIMIT_BACKEND=redis`）、`tablehouse` S3 无状态流式重构、`AdaptivePlanner` 三平面融合（Evidence + Wiki + Relation）与大文件模块拆分也已于 `2026-12-23` 合入主线。当前阶段剩余为客户触发项、POC 入场项与 GA 交付项；B23-V 金融/医疗垂直包等对应客户出现后再补，验收均以 m1–m7 回归与各验收脚本为准。
3. **POC 入场线（具名客户触发）**：B24 分块编辑与不可变修订（已于 2026-12-23 落地并通过验收，见下文对应小节）→ B6-c 文件夹级 ACL → B6-d 部门树/组织主体 → B3-B1 OIDC claim 映射 → B3-B2 SCIM（按客户是否需要自动开通回收）→ B7a 收尾（`B7a-1/2` 视觉 OCR 与 Office 媒体主链、`ocr-review` 逐页复核/单页重跑工作台已落地；剩余 `B7a-3` 真实金融扫描件语料质量基线 + 可选本地离线 OCR 备选）→ B7b 连接器（与 D4 逐条/组权限映射协同，只做一个金融来源，验收后再做第二个）。默认 B6-c 先行：它同时改动 `AuthorizationScope`、Casbin 投影、检索过滤、ACL version 与缓存失效，是 D4 与 B7b 权限继承的数据前提；B6-a/B6-b（文件夹树、授权接缝）在无客户阶段先行，B6-c 只加授权层，不回改文件夹表结构。单文档 ACL（B6-e）明确不做。例外：首个客户是 Okta/Azure AD 且以身份开通为入场条件时，可先做 B3-B1（仅 claim 映射，不含 SCIM）；若客户现场没有可用 IdP 且明确拒绝部署，按 B25 触发本地 bootstrap 管理员。垂直顺序：金融优先，医疗第二；B7b 只接金融真实来源，医疗来源在第二个包验证。
4. **GA 交付线（签约客户 + 部署形态确定后）**：顺序 B1 高可用（分布式限流部分已落地 Valkey，剩余 PG/Valkey/S3 HA 集群与演练）→ B2 Helm/K8s → B8 合规加固；B8 以客户安全评审清单为输入，不预先建设。单机私有化客户跳过集群部分。B5/B9/B10 已完成，GA 门槛剩余项为 B1/B2/B7a（收尾）/B7b/B8 与 A2 法务结论。
5. **商业化线（出现付费 POC/设计伙伴后启动）**：A2 商业许可询价与法务书面结论（Redis 已替换为 Valkey 并加 `check_image_pins.sh` 许可门禁，剩余聚焦 ParadeDB/MinIO 的 AGPL）→ B11 设计伙伴/定价 → B17 外部独立复现与基线入库发布。开源文档、Demo、MCP 接入等免费推广不受影响。
6. **停车项（按证据启动）**：B15-b 配置中心治理（2 个以上客户或运维成本显性化；schema 与变更预检已由 B15-a/B15-c 定下）→ B22-B MCP 增强 / B22-C 远程 MCP → B23-V 金融/医疗垂直包（以对应行业客户为触发；B23-G 通用包已完成）→ B25 本地 bootstrap 管理员（客户现场无可用 IdP 且拒绝部署时）→ B26 标准问答 FAQ（垂直语料触发）。D1 以真实目标语料 + 强制 HNSW 计划的数据面证据触发，1M 合成语料的 natural-plan seq-scan 结果不构成触发（原 M13 B1 报告已注明强制 HNSW 可用）；D4 跟随 B6-c/B7b；D6/D7 以性能触发（单快照 >10k 实体/关系、并发 tail >100、SSE 轮询占比过高）；D8/D2/D3/D5/D9 已完成。B18（监管客户）、B19/B20（设计伙伴）保持登记不排期。M8 七项为评估观察项，不是待办。
7. 已完成项保持登记：B3/B4/B5/B9/B10/B12/B13（第一刀）/B16/B21/B22-A 已完成，B22 PRD 见 `docs/internal/b22-mcp-prd.md`；SAML/企微/钉钉按客户明确需求单独立项，B3-B1/B3-B2 优先级高于它们。B15 原项已拆为 B15-a（2026-11-13 已完成）、B15-c（2026-11-14 已完成，变更预检）与 B15-b（停车项）；B23 为 2026-11-13 新增产品化项，2026-11-14 拆为 B23-G（通用包 + 工具链 + 租户自定义包，已完成）与 B23-V（金融/医疗垂直包，停车：客户触发）。

**A. P0 生产安全与运行时韧性（原 M14 A5–A8；A1 已完成（单机口径），A2 已完成（自用豁免），A3/A4 已完成）**

- [x] A1 备份与恢复自动化（原 M14 A5，**目标已批准：RTO 3600s / RPO 900s，2026-11-06**）：定时备份 + WAL/PITR、对象存储版本化/复制、恢复演练自动化；明确 RTO/RPO。吸收原 M13 B3 的备份恢复清单。验收：季度恢复演练通过并记录 RTO。已落地（2026-11-06）：`scripts/backup_postgres.sh`（定时逻辑备份 + 保留期）、`scripts/m13_backup_drill.sh`（显式目标 RTO/RPO，记录报告）、`scripts/m13_pitr_check.sh`（WAL/PITR 预检）、`scripts/m13_object_storage_check.sh`（版本化 + 复制预检）、`deploy/postgres/pitr.conf.example` 与 `pitr.compose.example.yml`；已按 3600/900 跑通逻辑恢复演练（RTO/RPO 实测 21s，报告已生成）；PITR 模板在一次性 ParadeDB 容器验证通过（`archive_mode=on`、`archive_timeout=60`、4 个 WAL 归档、failed=0）；本地 MinIO bucket 已启用版本化。2026-11-12 补齐演练工程：新增 `scripts/m13_pitr_drill.sh`（一次性 ParadeDB 上启用归档、在标记 A 之后取基线备份、恢复到 A/B 之间的时间点，断言 A 保留、B 排除、归档失败数为 0、`archive_timeout<=RPO`，RTO 实测 1–2s，报告 `tests/eval/m13_pitr_drill_report.json`）、`scripts/m13_object_storage_drill.sh`（一次性第二 MinIO + 独立 drill bucket，校验两端 version ID 一致，实测 1s，不修改应用桶，报告 `tests/eval/m13_object_storage_drill_report.json`）、`make m13-pitr-drill`/`m13-object-storage-drill`/`m13-recovery-drills` 与 `.github/workflows/drills.yml`（`workflow_dispatch` + 每季度首日 03:00 UTC，三份报告保留 90 天）；`docs/operations.md` §3.2/§3.4 已同步；同日复跑逻辑恢复演练，44 张表一致、RTO/RPO 20–22s。同日补三项生产工具：`scripts/backup_basebackup.sh`（物理基线 + SHA256 manifest + `pg_verifybackup` + 保留期，生产默认要求 `archive_mode=on`）、`m13_pitr_drill.sh --existing-base/--existing-archive`（真实基线/归档恢复到一次性容器，RTO 实测 2s、`schema_migrations=27`，报告 `tests/eval/m13_pitr_restore_report.json`）、`m13_object_storage_check.sh --probe`（写 `_m13_probe/*` 并校验目标端 version ID；副本停止后 3s 内失败）；`make backup-basebackup` 与 `make m13-object-storage-probe` 已接入，`docs/operations.md` §3.1–§3.3 已同步。企业级异地部署仍需：`archive_command` 指向数据库节点之外的复制存储、独立故障域的复制目标；本地 dev 栈仍为 `archive_mode=off`。2026-11-12 云上单机验收（阿里云 ECS 8G/40G，Alibaba Cloud Linux 3）：WAL 归档开启且 `m13-pitr-check` 通过（`archive_mode=on`、`archive_timeout=60`、failed=0）；物理基线 61MB 且 `pg_verifybackup` 通过；真实基线 + 归档恢复到一次性容器 RTO 2s、2 段 WAL、27 张迁移表、归档滞后 45s；逻辑恢复 44 表 RTO 20s；同机第二 MinIO 复制探针 versionID 一致（1s）；每日备份与季度演练 cron 已安装，首轮三套演练通过。边界：备份、WAL 归档与第二份 MinIO 均在同一台 ECS/同一磁盘，不构成企业级异地容灾；独立故障域（OSS/第二节点）留作后续 B/GA 项。A1 按个人单机环境勾选完成。
- [x] A2 许可证审查（原 M14 A6）：盘点 ParadeDB/MinIO（AGPL）与原 Redis 7.4.12（RSALv2/SSPLv1），决定替换或合规方案。验收：法务书面结论，商业分发清单可追溯。本项为商业化前置，不阻塞自用上线。已完成（2026-11-12，并于 2026-12-23 补齐 Valkey 替换）：`docs/licensing.md` 记录精确镜像 digest、实际运行版本与分发义务；owner 确认**自用豁免**（个人自用、单台 ECS、仅本人访问、不对外分发/不提供商业服务）；`THIRD_PARTY_NOTICES.md` 同步。2026-12-23 已将编排中的 Redis 7 镜像替换为 BSD-3-Clause 的 `valkey/valkey:8.1-alpine`，`scripts/check_image_pins.sh` 新增许可门禁禁止回退 `redis:`；商业分发前仍需就 ParadeDB/MinIO（AGPL）取得法务书面结论。
- [x] A3 生产安全收尾（原 M14 A7）：`APP_ENV` 改为枚举校验（development/test/production，未知值启动失败）；production 下 `METRICS_ADDR` 只允许回环/私网地址；移除成员或修改角色时按 `tenant_id + user_id` 撤销 `auth_sessions`，不再等待 JWT 自然过期。验收：未知 `APP_ENV` 启动失败、公网 metrics 地址被拒、被移除用户下一次请求返回 401；现有 production fail-fast 与 m1/m4 负向不回归。已实现（2026-11-06）：`APP_ENV` 去空白/小写后枚举校验，未知值在全部进程启动阶段失败；production 的 `METRICS_ADDR` 只接受 `localhost`、回环、RFC1918、ULA 或 link-local 字面 IP，`:9091`/`0.0.0.0`/公网 IP/主机名被拒；租户角色变更与移除在同一事务内按 `tenant_id + user_id` 撤销 `auth_sessions`。新增 `TestValidateRejectsUnknownAppEnv`、`TestProductionMetricsAddrMustBeLoopbackOrPrivate`、`TestTenantMemberChangesRevokeOnlyTargetSessions` 与 `TestAuthenticateRejectsRevokedSession`；`make test`/`make lint`、m1 与 m4 acceptance 通过。
- [x] A4 运行时韧性收尾（原 M14 A8）：chat/embedding 增加熔断、租户级并发舱壁与统一重试预算（rerank 已有 breaker）；connector tombstone 与 `connector_items` 状态更新合并为单事务，同哈希跳过逻辑识别已 tombstone 文档；`embedctl create-index` 增加维度一致性 guard，`reembed` 按 KB 分批、可恢复且中断不留下混合维度；非终端失败保留租约到 TTL 或 CAS 状态，避免绕过重试退避；预览/下载在写响应头前提交请求事务，同步 answer 路径在文档中标注为已知限制。验收：provider 故障注入不产生重试风暴；m5 tombstone/恢复回归；错误维度不删除线上索引；重复投递不立即重入；慢客户端并发预览不长期占用连接池。已实现（2026-11-06）：新增 `internal/platform/resilience.Guard`，chat/embedding 共享 5 次失败熔断 30 秒、每租户 4 并发舱壁与有界重试（Chat 2 次、Embedding 每批 3 次），租户经 `tenantdb.WithTenant` 在 HTTP/Worker 入口注入；connector tombstone 与 `connector_items` 状态及进度在同一事务；`create-index` 保留仍有可检索 chunk 的维度索引，`reembed` 按 KB 分批、每 KB 全部完成后才切换绑定，断点续跑不会留下混合维度；非终态失败保留 inbox 租约到 TTL，`ErrLeaseRetained` 让队列继续退避；预览/下载在写响应头前提交请求事务。新增 resilience 与 chat 故障注入单测、per-KB reembed 断点测试、维度 guard 测试和 lease 保留测试；`make test`/`make lint`、m1/m4/m5、m13-rls/async acceptance 通过。慢客户端并发预览未单独做连接池压测。

**状态记录（2026-11-06）**：A1 目标已批准（RTO 3600s / RPO 900s），逻辑恢复演练通过；A1 的生产 PITR、对象存储版本化/复制与季度演练仍待落地。A2 仍暂停，解除需法务书面结论或明确的自用豁免。A3/A4 已完成，M13-A 整体不标完成；A 段全部完成前不得对外承诺企业 GA，POC 入场线是否先行由 owner 决定，GA 交付线仍以 A 段完成为门禁。

**状态记录（2026-11-12）**：A1 的 PITR 与对象存储复制演练已工程化并通过本地一次性环境验证（PITR 边界正确、RTO 2s；复制 version ID 一致、1s），季度节奏由 `.github/workflows/drills.yml` 承接；同日补齐物理基线备份、真实归档 PITR 验证与复制可达性探针。2026-11-12 已在阿里云 ECS（8G/40G）完成单机验收：PITR 预检通过、真实归档恢复 RTO 2s、逻辑恢复 20s、同机 MinIO 复制探针通过，每日备份与季度 cron 已安装；A1 按个人单机环境勾选。A2 同日确认自用豁免：个人自用、单台 ECS、仅本人访问、不对外分发/不提供商业服务；商业分发前仍需法务书面结论。边界：备份/WAL/第二份 MinIO 同机同盘，不构成企业级异地容灾。注意：`mc replicate status` 只读源端统计，不能证明目标可达，验收需用 `--probe`。

**B. P1 企业 GA 与商业化（原 M14 B1–B10，新增 B11–B15、B23）**

B 段分四条线：

- **产品化线**：B15-a 配置单一事实源与配置体检、B15-c 配置变更影响预检与重建引导、B23-G 通用企业基线包（B23-V 垂直包按客户触发）。决定“开箱即用、傻瓜式配置”能否成立，不依赖客户。
- **POC 入场线**：B7a 文档解析广度、B7b 连接器广度、B3 企业身份、B4 管理台、B9 发布工程。决定能否进入客户真实语料和 IT 评审；其中 B7a/B7b 按目标客户优先级启动，B3/B4 至少完成一个目标 IdP 与租户治理闭环。
- **GA 交付线**：A1 备份与恢复、B1 高可用、B2 Kubernetes/Helm、B5 可观测性与告警、B8 合规加固、B10 前端 E2E。决定能否对外承诺企业 GA。
- **配置治理线**：B15-b，按客户数量与运维成本触发。

各线可并行（当前阶段内部按执行顺序串行），但 **HA、备份、身份、审计四项必须先于首个外部客户 GA**；其余按客户需求分批。已完成项：B3/B4/B5/B9/B10/B13（第一刀）/B15-a/B15-c；剩余优先级以本节“执行顺序”第 2–5 条为准（当前阶段 B13+D3 → D8 → B14+D5 → B23-G 通用包，均已按序完成，B27、B6-a、B28、B6-b 已完成，下一步 B29 → B30（已完成）→ B34 大表格、表格感知解析与流式传输 → B35 投影批次一致性与增量同步（见同节对应小节）→ B36 大表索引策略与部分向量化（见同节对应小节）→ B38 多 sheet 解析预算、三档容量策略与按 sheet 索引（已完成；P4a/P4b 已拆分登记，见同节对应小节）→ B39 表格列式副本与独立查询服务（已完成，见同节对应小节）→ B37 表格问答与检索质量评估（已完成；基于 B39 列式副本重新实现，见同节对应小节）→ B40 内置问答工具层与多供应商 Function Calling（已完成 2026-11-27；ollama 真实工具轮为 owner 批准的记录例外；含 docx/pptx 表格结构化前置，见同节对应小节）；POC 线 B24（已于 2026-12-23 完成）→ B6-c → B6-d → B3-B1 → B3-B2 → B7a（2026-12-01 owner 例外提前启动：vision 第一刀，见同节对应小节）→ B7b；GA 线 B1 → B2 → B8；商业化线 A2 → B11 → B17；B15-b 为停车项）。

**GA 门槛（首个外部客户）**：A1 恢复演练达标 + A2 许可证书面结论 + B1 单节点故障演练 + B2 K8s 一键部署 + B3 至少一个企业 IdP 联调 + B4 租户/用户/角色/配额/审计管理台 + B7a 至少 OCR 与 B7b 至少一个目标连接器 + B8 客户安全评审 + B9 可重复发布/回滚 + B10 主链路 E2E。缺一项不得对外称“企业 GA”。

- [ ] B1 高可用拓扑：PostgreSQL 主备/PITR、Valkey Sentinel、对象存储多副本；定义故障切换与演练。并入原 M13 B3（分布式限流部分已落地，2026-12-23）：已新增 `RATE_LIMIT_BACKEND=memory|redis` 与 `internal/platform/ratelimit/redis.go`，支持多 API 副本在 Valkey 中共享固定窗口配额，并在 Valkey 不可达时自动降级本地有界 `MemoryLimiter`，配置校验与单测已验收；HA 集群拓扑（PG 主备、Valkey Sentinel、MinIO/S3 多副本）及故障切换演练待交付。验收：单节点故障不影响读写，RTO/RPO 达标；双 API 实例共享限额与降级实栈演练通过。
- [ ] B2 Kubernetes/Helm 交付：Chart/清单、探针、PDB、HPA、NetworkPolicy、Secret 注入。验收：标准 K8s 集群一键部署与升级。
- [x] B3 企业身份：按目标客户补 SAML/LDAP/SCIM/企业微信/钉钉，组到角色映射；OIDC 保持现状。验收：企业 IdP 登录与组织同步联调通过。 已实现（2026-11-13，首个目标 IdP=LDAP/AD）：新增 `LDAPConfig`/环境变量与启动校验（生产强制 `ldaps://` 或 `LDAP_START_TLS=true`，或显式 `LDAP_ALLOW_INSECURE=true`）；服务账号只读搜索 + 用户 bind 验证密码 + 组到角色映射（`owner/admin/member/viewer`，最高权限优先，未匹配且无默认角色时拒绝）；迁移 0028 增加 `users.ldap_dn`；新增 `POST /auth/ldap/login` 与前端登录表单；worker 按 `LDAP_SYNC_INTERVAL_SECONDS` 全量同步，目录中消失的用户删除 membership 并撤销 `auth_sessions`。验证：`go test ./...`、`go vet ./...`、checkdeps/checktenancy、`openapi -check`、前端 42/42 与构建通过；本地 OpenLDAP 联调 `scripts/b3_ldap_acceptance.sh` 通过（alice=admin、bob=viewer、dave/错密码=401、同步创建成员；`B3_DEPROVISION=1` 验证撤销）。残留：SAML/SCIM/企微/钉钉未实现，按目标客户后续补；LDAP 当前为单租户目录映射。

- [ ] B3-B1 身份体系深化：OIDC 组/角色 claim 映射（P1，按目标客户触发）：在 B3 基础上把 `groups`/`roles` claim 映射为租户角色，覆盖 Okta/Azure AD/Keycloak 等标准 IdP；SAML 与企微/钉钉仍按客户需求单独立项。验收：OIDC 登录按 claim 映射角色；claim 缺失/未知组回落规则明确；跨租户与越权负向通过；OpenAPI/生成类型无漂移；不改变现有 OIDC/LDAP 登录路径。与 B3-B2 可分开排期，客户只要求登录映射时单独交付。
- [ ] B3-B2 身份体系深化：SCIM 2.0 供给（P1，按目标客户触发）：用户/组供给端点（token 鉴权、增量/全量、停用、离职撤权、审计），覆盖 Okta/Azure AD/Keycloak 等标准 IdP。验收：SCIM 创建/更新/停用用户与组映射生效，停用后会话撤销；增量与全量结果一致；审计可查；越权负向通过；OpenAPI/生成类型无漂移。

**后续建议（2026-11-13，已由 2026-11-18 B6 拆解取代）**：无客户阶段先做 B6-a（文件夹树 + 标签 + 批量操作）与 B6-b（授权接缝）；客户触发时 B6-c 文件夹级 ACL 先行；仅当首个客户使用 Okta/Azure AD 且以身份开通/回收为入场条件时，可先做 B3-B1。连接器 ACL 继承跟随 B7b/D4，SAML/企微/钉钉按客户明确需求再立项。
- [x] B4 管理台：租户/用户/角色/配额/审计页面与审计导出。验收：管理员不碰数据库即可完成日常治理。实现完成（2026-11-07）：后端 `GET /api/v1/tenant`、`GET/PATCH /api/v1/tenant/quota` 已落地——概览含成员角色计数、知识库/文档/存储与当日问答量；配额支持部署默认继承、租户覆盖（0=不限）、负数校验，配额保存与审计 `update_tenant_quota` 同事务；租户覆盖已接入 ingestion 与 conversation 动态生效；OpenAPI 与 `web/src/api/generated.ts` 已同步。前端新增 `/admin` 管理台与导航：概览/配额编辑、租户成员角色增删改、审计筛选查询与前端 CSV 导出（最多最近 500 条，已做 CSV 公式注入转义）；新增 `tenant:admin` 能力区分租户 Owner/Admin 与知识库级管理者，`/admin` 与 `/ops` 均按该能力显隐。验证：Go 全量门禁与测试、前端 33 项测试及 `tsc -b && vite build` 通过；已完成浏览器人工验收（Owner/Admin 管理台概览、配额保存/恢复、成员角色修改、审计筛选与 CSV 导出正常；Viewer 无「租户管理」「运维」入口，直接访问 `/admin` 显示无权限，`/api/v1/tenant` 返回 403）。
- [x] B5 可观测性与告警包：Grafana 面板、Prometheus 告警规则、SLO 与值班路由；吸收原 M13 B5：把 HTTP span 作为父 span 传入 outbox envelope 与 Asynq task，worker span 关联同一 `trace_id`，并补充 queue lag、inbox 过期租约、outbox backlog、projection 游标滞后指标与告警阈值。验收：解析失败、队列积压、5xx 自动告警；父子 trace 断言通过。 已实现（2026-11-12）：跨队列 trace——`Ingestion`/`Sync`/`Projection`/`Answer` 任务新增 `trace_parent`，入库/同步/投影/答案创建时注入当前 span，worker 启动 span 前恢复父上下文；quickstart 实测同一 trace 贯穿 `document.parse → normalize → chunk → embed → index`。指标——Registry 支持 gauge，worker 每个维护周期写入 `queue_depth`、`outbox_backlog`、`inbox_expired_leases`、`projection_pending_runs`、`projection_lag_seconds`。告警包——`deploy/observability/` 提供 Prometheus 抓取、10 条告警规则、Alertmanager page/ticket 路由、Grafana 面板与 provisioning；`observability.compose.yml` 启动 Prometheus `:9092`、Alertmanager `:9093`、Grafana `:3000`。验证：`go vet ./...`、`go test ./...` 通过；`promtool check config`/`test rules`、`amtool check-config`、Compose overlay、dashboard JSON 通过；本机 overlay 实测 api/worker targets up、`queue_depth` 可查询、10 条规则加载、Grafana 面板已 provision；`make observability-check` 与 CI `observability` job 已接入。
- [x] B6-a 知识空间文件夹树 + 标签 + 批量操作（P1，2026-11-18 由 B6 拆项并扩包，无客户依赖，当前阶段）：把知识库当作知识空间，提供树状文件夹、“一篇文档只属于一个文件夹”的归类、手工标签与多选批量操作，但**不做文件夹级权限**，权限仍按知识库角色。范围：（1）文件夹——`folders` 稳定 ID 树（`tenant_id`/`knowledge_base_id`/`parent_id`/`name`/`path`/`depth`；同级重名拒绝、深度上限、移动防环）；`documents.folder_id` 可空（`NULL` = 根目录，保留根目录文档）；创建/重命名/移动/删除（默认仅空目录；编辑态可递归删除，需 `delete` 权限）与按目录浏览、递归过滤；上传可指定 `folder_id`，移动文档只改归类、不重新解析、不重建索引。（2）标签——`tags`（租户/知识库/名称，库内唯一）与 `document_tags` 关联；手工单条/批量打标与去标；文档列表与检索支持 `tag_ids` 过滤（**标签只做过滤，永不参与授权**）；自动打标不纳入本项。（3）批量操作——批量删除、重解析、移动、打标；单请求上限 100 个文档，逐项返回成功/错误码并允许部分成功；重解析复用现有入库流水线与重试语义，删除复用现有删除路径，移动/打标同事务。新表接入 RLS/`tenantdb`/静态租户门禁；OpenAPI 与 `web/src/api/generated.ts` 同步；所有读写经 B6-b 的统一授权入口。验收：树增删改查与移动子树路径正确；跨租户/伪造 ID 返回 404；环、超深、同级重名返回 400；根目录文档可用；移动不触发重解析；标签过滤在列表与检索中只返回命中且不扩大可见范围；批量部分成功逐项可解释、超上限返回 400；m1–m7 与 m13 RLS 不回归。已完成（2026-11-18）：迁移 0036 新增 `folders`/`tags`/`document_tags` 与 `documents.folder_id`（RLS + shadow 触发器），同步 `tenantdb`、`m13_rls_acceptance.sh`、`m13_rls_mode.sh` 三处表清单；ingestion 落地文件夹 CRUD/移动子树/空目录删除与编辑态递归删除（软删文档、解绑回根目录）、标签 CRUD、批量 delete/reparse/move/tag/untag（逐项结果、100 上限），文档列表支持 `folder_id`（`root` + 子树前缀）与 `tag_ids`（ALL），上传接收 `folder_id`；新增文件夹/标签/批量路由并与 OpenAPI、`web/src/api/generated.ts` 同步；`POST /search` 新增 `tagIds`，BM25 与向量召回按 ALL 语义收窄（ANN 先召回后过滤，选择性高时靠 oversample）；前端文档页改为左侧文件夹树 + 右侧列表，文件夹行操作悬浮显示、支持目录搜索与编辑态多选（批量下载目录内文档、递归删除、退出编辑），并支持标签筛选/管理、行选择与批量移动/打标/去标/重新处理/删除，i18n 双语同步；知识库详情页在大屏取消全局内容宽度上限，占满可用宽度。软删除文档不再阻塞空目录删除，删除目录时将其 `folder_id` 置空，恢复后回到根目录。验证：`make test`（Go 全量 + 前端 101 项）通过；`make m13-rls-acceptance` 通过；`./scripts/b6a_acceptance.sh` 通过（嵌套树/重名/环/伪造 ID、递归与根目录过滤、标签 ALL、批量部分成功与超限、移动不改版本与 Chunk、检索标签收窄）；真实页面走查嵌套树自动展开、目录/根目录递归过滤、标签筛选、批量移动与 UI 新建文件夹通过。残留：B6-b 统一授权入口未做，本项调用点仍走 `authorizedKnowledgeBase`。
- [x] B6-b 资源级授权接缝（P1，2026-11-18 由 B6 拆项，无客户依赖，当前阶段）：只为可扩展性引入统一入口，不改变现有权限语义。新增 `authz.AuthorizeResource(ctx, principal, ResourceTarget{KnowledgeBaseID}, action)`，今天等价于现有知识库级检查；文件夹/标签/文档的列表、详情、预览、Chunks、上传、删除、批量操作与检索复核统一经该入口和 `FilterReadable`，不在 handler 里散落知识库判断。验收：行为与现有完全一致（m1–m7、权限负向不回归）；测试证明上述调用点全部经过统一入口；后续 B6-c 可在 `ResourceTarget` 增加 `FolderID`/`DocumentID` 而不改调用方。已完成（2026-11-19）：新增 `authz.ResourceTarget` 与 `AuthorizeResource`，路径映射只保留在 authz 包；ingestion/datasource/knowledgebase/conversation/knowledgeprojection/embeddingmigration/configpreview 的 12 处知识库检查全部切换，移除 `AuthorizeKnowledgeBase` 与领域包内的通用 `Authorize` 调用。新增 `archtest.CheckAuthorization` 静态门禁：领域包出现 `AuthorizeKnowledgeBase(`、`.Authorize(` 或手写 `resourcePath(` 即失败，并断言知识库集合检查 `AuthorizeKnowledgeBases`、`BuildScope`、`FilterReadable` 仍可用。检索侧维持 `BuildScope` + `FilterReadable` 复核不变。验证：`make coverage`（Go 全量测试）exit 0，`checkdeps`/`checktenancy`/`openapi -check` 与授权静态门禁 exit 0，coverage enforce 10 个改动包全部达标（authz 76.4%、archtest 88.8%）；前端未改动。验收回归（2026-11-19，当前工作区重建 api/worker）：m1–m7 全部通过；M3 首跑因远端 chat 账号限流（HTTP 429 `model_error`）失败，按既有口径切 `CHAT_SOURCE=local` 复跑通过，非本次改动回归；权限负向随 M1（角色/跨租户/审计 `policy_denied`）、M3（跨租户文档 404/403、引用必须来自本次证据集）、M4（会话撤销）通过。运行结束后已恢复 `.env`（OIDC 开、remote chat）并重建 api/worker，`/auth/config` 返回 `oidcEnabled=true`；本轮验收上传的 kb-dev 文档已清理。
- [ ] B6-c 文件夹级 ACL（P1，停车：具名客户触发，2026-11-18 由 B6 拆项）：在 B6-a/B6-b 之上增加 `folder_acl_entries`（`folder_id`/`user_id`/`role` ∈ `viewer|editor`），文件夹授权按 `folders.path` 前缀向子树继承；空间成员保持全空间可读，文件夹授权只对非成员追加，不做 deny。触发条件：客户明确要求“同一空间内按文件夹隔离”，且接受“空间成员不能被文件夹授权收窄”；若客户要求对成员隐藏子目录，则必须先补 deny/覆盖语义，另立子项。验收另定；B6-c 只加授权表与 scope 字段，不回改 B6-a 的文件夹表结构。
- [ ] B6-d 部门树/组织主体（P2，停车：客户触发，2026-11-18 由 B6 拆项）：把组织/部门作为文件夹授权主体（`principal_type`/`principal_id`），并接入 IdP 组同步。WeKnora 的 `kb_shares` 是知识库级组织共享，可作为对照但不直接复用。依赖 B3-B1/B3-B2 与 B6-c。
- **B6-e 单文档 ACL（明确不做，2026-11-18）**：文档权限完全由所在文件夹继承；需要单独授权的文档移入独立文件夹。避免文档级 ACL 与 Wiki/图谱“来源权限交集”规则叠加。
- [x] B6-f 知识库写入互斥（P1，2026-11-19 登记；正确性修复，不受功能冻结限制）：补齐知识空间树与知识库删除的并发边界，不改授权语义，不引入全局写锁。现状（2026-11-19 核查）：`UpdateFolder` 的环/深度校验在事务外、子树更新无行锁，两个并发移动可互相通过校验后写出环；`DeleteFolder` 的递归删除与并发移动/上传无互斥；`knowledgebase.Delete` 为普通删除，并发上传会以外键错误返回 500 而不是明确冲突。方案：新增仅 PostgreSQL 生效的 `lockKnowledgeBase(tx, tenantID, knowledgeBaseID)`，取 `pg_advisory_xact_lock(hashtext(tenantID || ':' || knowledgeBaseID))`；在 `UpdateFolder`（含移动子树）、`DeleteFolder`（含递归）、批量 `move` 与 `knowledgebase.Delete` 的事务开头调用，先 `SET LOCAL lock_timeout = '3s'`，超时映射为 409 `resource_busy`（复用 `apperror.ErrConflict`）。锁顺序固定“租户锁 → KB 锁”；上传继续走现有租户配额锁，不新增 KB 锁，避免串行化入库。跨 KB 批量操作按 KB ID 排序取锁。范围外：配置写入的 last-write-wins、并发替换同一文档的版本先后（另项评估）。验收：并发移动 A↔B 只有一个成功、另一个 409，树无环且路径/深度一致；递归删除与移动/上传并发时结果二选一（删除先完成则移动 404/409；移动先完成则文档保留），不出现悬挂 `folder_id`；KB 删除与上传并发返回 409/404 而非 500；SQLite 单测行为不变（锁 no-op）；`make test`、m1–m7、`m13-rls-acceptance` 通过；新增 Postgres 并发用例（integration/nightly）。已完成（2026-11-19）：新增 `persistence.LockResourceXact`/`LockKnowledgeBaseXact`/`LockTenantXact`（PostgreSQL `pg_advisory_xact_lock(hashtext(key))`，`set_config('lock_timeout', '3s', true)`，SQLSTATE 55P03 映射 `apperror.ErrConflict`/409；SQLite no-op）。`UpdateFolder` 的环/深度/同级校验与子树重写移入同一事务并在 KB 锁内重读；`DeleteFolder` 与递归删除的子树读取、文档软删、目录删除合并为一个事务内的临界区（抽出 `softDeleteTx` 复用单文档删除）；批量 `move` 每条在 KB 锁内更新并复查目标目录；`knowledgebase.Delete` 先取租户锁再取 KB 锁（与上传的租户配额锁互斥），提交后再 `BumpRevision`。`knowledge_base_members` 为子表，删除保持按 `knowledge_base_id`（不注入 tenant_id）。验证：`make test` exit 0（Go 全量 + 前端 113/113；首次前端两例 5s jsdom 超时，单独复跑通过后全量通过）、`TEST_POSTGRES_URL` 下 `TestResourceLockSerializesSameKeyAndTimesOut` exit 0（同键 200ms 超时返回 ErrConflict，异键不阻塞）、`m13_rls_acceptance.sh` exit 0、m1–m7 全部 exit 0；SQLite 并发用例 `TestFolderConcurrentMovesCannotFormCycle` 证明两并发移动恰有一个被拒且树无环。验收环境已恢复 `.env`（OIDC 开、remote chat）并重建 api/worker，`/readyz` 与 `oidcEnabled=true` 正常。
- [x] B6-g 文档版本写入栅栏（P1，2026-11-19 登记；正确性修复，不受功能冻结限制）：补齐“替换新版本时旧版本仍在处理”的并发边界，保证被 superseded 的版本不能被正在执行的 stage 复活。现状（2026-11-19 核查）：并发替换同一文档已由租户级 `pg_advisory_xact_lock(hashtext(tenantID))` 串行（`service.go:343-349`），版本号与 `latest_version_id` 不会交错；但已进入执行的旧版本 stage 没有栅栏——`parse`/`normalize`/`chunk`/`index` 的版本状态写入只有 `WHERE id = ?`（`worker.go:230,261,377,517`），替换事务把旧版本置 `CANCELLED`、旧 chunks/evidence 置 `STALE` 后，中途 stage 仍可把旧版本写回 `CHUNKED`/`EVIDENCE_READY` 并重建 chunks 与 EvidencePackage；只有 document 指针更新带 `latest_version_id` 条件（`worker.go:520`）。检索、引用与投影均按 `latest_version_id` 过滤（`search/bm25.go:46`、`search/expand.go:48`、`graph_evidence.go:98`、`projection/search.go:282`、`evidencestore/postgres.go:34`），因此复活内容不可见、不可引用；代价是版本历史误显示“可检索”、存储与 embedding 浪费、触发无意义投影、审计与对账噪声。方案：四个 stage 的版本状态更新改为条件更新 `WHERE id = ? AND status <> 'CANCELLED'`，`RowsAffected = 0` 视为 superseded，worker 直接确认（复用 stale delivery 确认语义），不写 chunks/evidence；`chunk`/`index` 事务开头对 `document_versions` 行 `SELECT ... FOR UPDATE` 并复查状态，关闭“检查后又被取消”的窗口；`index` 的 EvidencePackage 创建与 `triggerProjection` 走同一栅栏，被取消版本不触发投影；`failStageRecords` 现有的 CANCELLED 条件保持不变。范围外：`ActivateVersion` 与并发替换/回滚的 last-write-wins（最终以 `latest_version_id` 为准，另项评估）。验收：替换发生在 chunk/index 中途时，旧版本保持 `CANCELLED`、无新 chunks/证据包、不触发投影，检索与引用结果不回归；并发替换后 `latest_version_id` 指向最后成功提交的版本，其余版本为 `CANCELLED`；SQLite 单测行为不变（无行锁路径）；`make test`、m1–m7、`m13-rls-acceptance` 通过；新增 Postgres worker 并发用例（integration/nightly）。已完成（2026-11-19）：新增 `apperror.ErrVersionSuperseded` 与 `lockVersionForWrite`（PostgreSQL 版本行 `FOR UPDATE`，缺失或 `CANCELLED` 即视为 superseded）；`parse`/`normalize` 的版本状态更新改为 `WHERE id = ? AND status <> 'CANCELLED'` 并检查 `RowsAffected`；`chunk` 在事务内先锁版本再删/写 chunks，版本状态同样条件更新；`embed` 增加入参前检查与适配器信号映射，`evidenceindex.WriteEmbeddings` 在事务内锁版本、复查状态并按条件写 `EMBEDDED`（空向量校验仍在触库之前）；`index` 重构为“锁版本 → 事务内读 chunks/ACL/package → 条件写 chunks/证据包/版本 → 条件更新 document”，被取消版本不建包、不触发投影。`Process` 遇到该信号时调用 `cancelSupersededStage`（stage/pipeline 置 `CANCELLED`，错误码 `superseded`）并把 inbox 记为 `SUCCEEDED`，避免 reconcile 反复重排。验证：`make test` exit 0（Go 全量 + 前端 113/113）、`TestParseAcknowledgesSupersededVersion`/`TestChunkAcknowledgesSupersededVersion`/`TestIndexAcknowledgesSupersededVersion`/`TestEmbedAcknowledgesAdapterSupersedeSignal` 通过、`TEST_POSTGRES_URL` 下 `TestWriteEmbeddingsRefusesCancelledVersion` exit 0（CANCELLED 版本不写向量、状态不复活）、`m13_rls_acceptance.sh` exit 0、m1–m7 全部 exit 0；验收环境已恢复 `.env`（OIDC 开、remote chat）并重建 api/worker，kb-dev 验收产物已清理。范围外的 `ActivateVersion` 行为未改。
**当前代码口径（2026-12-25）**：`B7a-1`（视觉 OCR 主链：混合 PDF 按页 `pypdf`/`pypdfium2`、PNG/JPEG/WEBP/BMP 上传、`OcrPage` 流、`ocr_cache`、`page_coverage` 覆盖卡片与逐页/嵌图转录）、`B7a-2`（Office 媒体抽取与双策略多模态解析，`docreader-b7b-v1`）、**组织级视觉模型热配置**（迁移 `0049_tenant_vision_model` + `GET/PUT /api/v1/models/vision` + 管理台「文档视觉识别模型」选择器，优先级 `tenants.ocr_vision_model` > `.env OCR_VISION_MODEL` > 禁用，零重启生效）以及**OCR 逐页复核/单页重跑工作台**（`docreader.RenderPage`、`GET /documents/{id}/ocr-review`、`GET /documents/{id}/pages/{page}/image`、`POST /documents/{id}/pages/{page}/ocr-retry`、`ocr_cache` 单页覆写并触发 `Reparse` 复用其余页缓存，以及前端原图对照+OCR 文本+B24 分块修订抽屉）均已落地；默认参数已调整为全文件扫描（`OCR_MAX_PAGES` 与 `OCR_DOCUMENT_TIMEOUT_SECONDS` 留空/`0` 即不限页数与整篇 OCR 阶段总超时，正整数仍作为可选预算上限，`.env.example` 解析与任务超时默认值为 600s）。父项 `[ ] B7a` 保持未勾选，剩余范围明确为：**B7a-3 真实金融/医疗扫描语料质量基线门槛**以及**无视觉模型时的轻量本地离线 OCR 备选引擎（按需第二刀）**。

- [ ] B7a 文档解析广度：OCR（混合 PDF、置信度、人工复核）、扫描件/图片入库与版面/表格抽取，并覆盖 Office 内嵌媒体——DOCX 图片/文本框/表格、PPTX 图片（`p:pic`）/图表/SmartArt/备注、XLSX 图片/图表、图片版 PPT；混合 PDF 按页提取，无文本页记录跳过而不是整篇失败。媒体 part 与文本解析预算分开计量，图片多但文本少的文件不得被误判为 `document_too_complex`。按目标客户真实语料建立 OCR 评估集。**垂直顺序：先金融扫描件/混合 PDF，医疗第二**；不追求版面/表格识别超越 RAGFlow DeepDoc 的深度。验收：扫描件与混合 PDF 可检索，混合 PDF 有逐页覆盖/跳过清单；Office 内嵌图片文字可检索或明确显示“已跳过 N 张图片/图表/备注”，不得静默丢失；OCR 失败有明确状态和人工复核入口；检索质量不低于数字文档基线的约定阈值。**现状（2026-12-01 核查）**：`parse_pdf` 只调用 `pypdf.extract_text`，任一页无文本即抛 `unsupported_scanned_pdf` 使整篇失败（`services/docreader/main.py:408-418`，混合 PDF 因此必然失败）；docreader 仅依赖 grpcio+pypdf，无渲染器；上传 `supportedMime` 不接受图片；模型契约 `ChatRequest` 纯文本（`internal/contracts/model/model.go:95-109`）、目录只有 `supportsTools`，无视觉能力；docx/pptx 跳过媒体计数与展示已在 B40 完成，xlsx 图片/图表未计数、docx 文本框（`w:txbxContent`）未抽取。**owner 决策（2026-12-01）**：B7a 以例外提前启动（原为客户触发项）；OCR 走**视觉模型第一刀**（不引入本地 OCR 引擎）；“人工复核”第一刀 = 状态 + 逐页清单 + 重试入口，独立复核工作台后置。**方案（B7a-1 视觉 OCR 主链）**：（1）契约与目录——`ChatRequest` 新增图片输入（mime+bytes；openai_compatible 编码为 `image_url` data URI，ollama 映射 `images`；`LocalChatter`/不支持时返回稳定错误），模型目录新增 `supportsVision`（迁移 0047，沿用 0045 `supports_tools` 模式）并在 Provider 表单暴露开关；OCR 模型为部署级 `OCR_VISION_MODEL`（目录模型 id，须声明视觉能力），per-KB 绑定后置。（2）解析协议——docreader 逐页判定：有文本页走 pypdf；无文本页用 pypdfium2 渲染 JPEG（DPI/质量可配），通过新增 `OcrPage` 事件（page/mime/bytes/宽高）随解析流发回，受 `OCR_MAX_PAGES`（默认 10）与单页字节上限约束；新增 `parse_image` 让 png/jpeg 作为单页 `OcrPage` 入库。worker 在 parse 阶段逐页调视觉模型转录（单页 `OCR_PAGE_TIMEOUT_SECONDS`、文档级 OCR 预算），把文本作为 `page:N` 段落块并入 normalized 内容；视觉模型无行级置信度，覆盖记录改为“页来源 + 模型 id/版本 + 状态”。（3）失败与覆盖语义——单页失败/超时/无视觉模型 → 该页 `skipped` 并记原因（`ocr_timeout`/`ocr_error`/`vision_unavailable`/`ocr_budget_exhausted`）；文档只要有一页可用即继续，全部不可用才 FAILED（新增 `ocr_unavailable`，保留 `unsupported_scanned_pdf`）；重试沿用现有重建/重试入口。（4）覆盖展示与成本缓存——迁移 0047 统一包含 `supports_vision` 列、`document_versions.page_coverage` JSONB 与 OCR 转录缓存表 `ocr_cache`：coverage 条目为 `page/source/reason/model`，source 取 `text|chart|ocr|media_skipped`（`chart` 表示 chart XML 等结构化抽取，随 B7a-2 落地后出现；`media_skipped` 覆盖图片/图表/备注跳过及原因），status 与 index-estimate 返回 `ocrPages/skippedPages/chartPages`，文档页覆盖卡片展示逐页清单；`ocr_cache` 以 `(content_hash, page, model, prompt_version)` 为键存转录文本与 tokens，重建/重传命中缓存不再重复计费，同时作为 OCR 配额统计来源，`PARSER_VERSION=docreader-b7a-v1`。（5）配置与上传——新增 `OCR_VISION_MODEL`、`OCR_MAX_PAGES`、`OCR_PAGE_TIMEOUT_SECONDS`、`OCR_DOCUMENT_TIMEOUT_SECONDS`、`OCR_RENDER_DPI`、`OCR_PAGE_MAX_BYTES`，上传允许 `image/png`、`image/jpeg`。（6）评估——新增合成扫描件夹具（文本渲染为图片的 PDF、混合 PDF、单图），验收脚本断言逐页清单、OCR 文本可检索、混合 PDF 不整篇失败；真实金融扫描件语料与检索质量阈值由 owner 提供后补跑（模型敏感，口径参考 T5-2 矩阵）。**范围外**：本地 OCR 引擎（第二刀候补）、版面/表格结构识别（DeepDoc 级）、图片理解/图文问答、PDF 表格进 tablehouse（B38-P4b）、独立复核工作台（后置）、xlsx 图片/图表计数与 docx 文本框抽取（B7a-2）。**分期**：B7a-1 视觉 OCR 主链（契约/协议/覆盖/评估）；B7a-2 Office 媒体补齐与复核工作台（按需）；B7a-3 真实语料质量门槛（owner 语料就绪后）。**风险与输入**：视觉模型为 owner 输入（须支持图片输入；每页约 1–4k 图片 tokens，TPM 限流影响大扫描件）；本地/离线栈无视觉模型时扫描件逐页跳过（零配置栈不内嵌视觉模型）；单文档默认 OCR 上限 10 页，超大扫描件需调预算或等后续异步 OCR 阶段；评估结论对模型敏感，报告需标注模型 id/版本。**验收（B7a-1）**：上传扫描 PDF / 混合 PDF / 单图后可检索，逐页覆盖清单可见（text/chart/ocr/media_skipped+原因）；混合 PDF 不再整篇失败；无视觉模型或单页超时给出明确状态与原因且不静默丢失；`PARSER_VERSION` 升级后旧文档保持原结果、重试可重跑；m1–m7 与 B30–B40 回归、web/SDK codegen、OpenAPI 与前端测试不回归；`.env.example`、operations、CHANGELOG 同步。
**状态记录（2026-12-02，B7a-1 视觉 OCR 主链实施与验收）**：协议新增 `OcrPage`/`OcrPageSkip` 与请求帧 `want_ocr`（不请求不渲染）；docreader 逐页判定，无文本页用 pypdfium2 渲染 JPEG（预算 `OCR_MAX_PAGES=10`/`OCR_RENDER_DPI=170`/`OCR_PAGE_MAX_BYTES=1.5MB`），新增 `parse_image` 与 png/jpeg 上传（格式清单 8→10）；`ChatRequest.Images` 以 `image_url` data URI 发送，`ErrVisionUnsupported`；目录新增 `supports_vision`（迁移 0047）与 Provider「图片输入」开关，web/SDK codegen 同步；worker parse 阶段用 `OCR_VISION_MODEL` 逐页转录（`OCR_PAGE_TIMEOUT_SECONDS=30`、`OCR_DOCUMENT_TIMEOUT_SECONDS=90`），文本以 `page:N` 块入索引，失败逐页分类（`ocr_timeout`/`ocr_error`/`vision_unavailable`/`ocr_budget_exhausted`），全部不可用才 `ocr_unavailable`；`ocr_cache`（tenant+content_hash+page+model+prompt_version）复用转录；`index-estimate` 返回 `ocrPages/skippedPages/chartPages/pageCoverage`，文档页覆盖卡片展示逐页清单；`PARSER_VERSION=docreader-b7a-v1`。**真实栈验收（2026-12-02）**：`qwen4-max` 标记 supportsVision 后，合成 scanned.pdf / mixed.pdf / scanned.jpg 均 `EVIDENCE_READY`，逐页覆盖分别为 `[ocr]`、`[text,ocr]`、`[ocr]`，`/search` 命中 OCR 文本（发票金额 300），`ocr_cache` 写入 3 行（model=qwen4-max）；B40 验收回归绿（docx/pptx 表资产与工具问答照常）。同期修复：Alpine 仓库下架 openssl 3.5.9-r2，`Dockerfile`/`Dockerfile.mcp` 钉版更新为 3.5.10-r0（zlib 1.4-r0 不变），否则镜像构建失败。**全量回归（2026-12-02）**：`make test`/`make lint` 绿；m0–m7 全部通过（m2 更新格式策略断言：gif 负例、扫描页接受 `EVIDENCE_READY` 或 `empty_document`/`ocr_unavailable`；m4 临时 `OIDC_ENABLED=false`；m6/m7 临时 `CHAT_SOURCE=local` 并清空 `OCR_VISION_MODEL`，跑完复原 `.env` 且 sha256 与备份一致）；B30/B34/B36/B37/B38/B39/B40 与 B16（MCP e2e + TS SDK）通过。同期修复 m5 竞态：`restartDeletionCancelledPipeline` 在“证据已 READY、管线因删除落到 CANCELLED”时先结算再判断重启目标，新增 `TestRestartDeletionCancelledPipelineSettlesFinishedRun` 回归。**未完成**：B7a 复选框未勾选（待 owner 决定）；B7a-2（xlsx 图片/图表计数、docx 文本框、chart XML 与独立复核工作台）与 B7a-3（真实金融扫描件语料与质量阈值）后置。

**方案（B7a-2 Office 媒体补齐，2026-12-02 规划；owner 决策：图片版 slide OCR 默认开启、chart 按“每系列一行文本”文本化）**：**现状核查**：docx 仅通过 `_docx_media_counts` 统计 drawing 内的图片/图表，`w:txbxContent` 文本框未抽取；pptx 每页统计 `c:chart` 但与图表数据未抽取，SmartArt（`p:graphicFrame`+`dgm:relIds`）被静默丢弃，图片版 slide 只计入 `skipped_images`；xlsx 的 drawings/charts 完全未计数；`document_too_complex` 只由 archive 预算（条目/单 part/压缩比/深度）与 pptx 页数触发，媒体 part 不占文本 block 预算，因此“图片多、文本少”不会被误判——该验收项维持现状即可。（1）**xlsx 媒体计数**：解析 `xl/drawings/drawing*.xml`（`xdr:pic`）与 worksheet 关系引用的 charts，按 workbook 累加 `skipped_images/skipped_charts`，不 OCR。（2）**docx 文本框**：抽取 `w:txbxContent`（含 `mc:AlternateContent` 包裹）内段落为普通块（继承当前 heading，`source_path=textbox:<n>`），同一 drawing 内图片仍按图片计数；文本框文本不重复进入正文。（3）**SmartArt 文本**：读取 `dgm:relIds` 指向的 `diagrams/data*.xml`，把 `a:t` 文本按形状分组为块（`source_path=smartart:<n>`）；无文本的 SmartArt 计入 `skipped_charts`。（4）**chart XML 结构化**：解析 chart 部件的 series/类目/数值，生成 `source_path=chart:<part>` 的文本块（每个系列一行 `系列名: 类目=值, …`，受 `CHART_MAX_SERIES`/`CHART_MAX_POINTS` 上限），不再计入 `skipped_charts`；PPTX 同时写 `page_coverage` 的 `source=chart, page=<slide>`，docx/xlsx 无页锚点只产出块（不写 page 0 条目）。（5）**图片版 slide**：当 slide 无文本且存在覆盖整页的 `p:pic` 时，把该图片原始字节作为单页 `OcrPage`（`reason=image_slide`）交给现有视觉 OCR（无需栅格化）；受 `OCR_MAX_PAGES` 与单页字节上限约束，失败按现有 skipped 原因记录。（6）**预算**：媒体 part 只做存在性计数与小型 chart/SmartArt XML 解析；图片字节仅在 (5) 路径进入解析流并复用 OCR 预算，不新增文本 block 预算。**范围外**：独立复核工作台（保持后置）、chart 转表资产/tablehouse（仅文本化）、完整幻灯片栅格化渲染、DOCX 浮动图形定位、PDF 表格版面。**验收（B7a-2）**：新增 docx 文本框/内嵌图、pptx SmartArt/chart/图片版 slide、xlsx 图片与图表夹具；Office 媒体要么可检索、要么在覆盖计数/逐页清单中明确显示，不静默丢失；chart 数据可检索且 PPTX 覆盖含 `source=chart`；图片版 slide 在配置视觉模型时可检索、未配置时明确 skipped；`PARSER_VERSION=docreader-b7a2-v1`；单测 + `make b7a-acceptance` 扩展 + m1–m7/B30–B40 不回归；operations/CHANGELOG 同步。

**状态记录（2026-12-03，B7a-2 Office 媒体实施与验收）**：docreader 补齐 xlsx drawings 图片/图表计数、docx `w:txbxContent` 文本框（`source_path=textbox:<n>`，Choice/Fallback 去重）与 `word/charts/chart*.xml` 文本化、pptx SmartArt 文本（`source_path=smartart:<n>`）、chart 按“每系列一行”文本化（`CHART_MAX_SERIES=4`/`CHART_MAX_POINTS=12`）并写 `source=chart` 逐页覆盖、无文本且整页一图的 slide 直传 `OcrPage(reason=image_slide)` 走视觉 OCR；`PARSER_VERSION=docreader-b7a2-v1`；新增 `scripts/b7a_office_fixtures.py`（textbox.docx/media.xlsx/chart.pptx/smartart.pptx/image_slide.pptx）与 `b7a_office_probe.py`，扩展 `b7a_fixtures.py`/`b7a_acceptance.py`。**修复**：`buildPageCoverage` 原以页号为键占位，同页 text 块会挤掉 chart 块，改为同页可并存 text+chart，并新增 `TestBuildPageCoverageKeepsChartBesideText`。**真实栈验收（2026-12-03）**：重建 api/worker/docreader/web 后 `b7a-acceptance` 全绿——scanned.pdf `[ocr]`、mixed.pdf `[text,ocr]`、scanned.jpg `[ocr]`、image_slide.pptx `[ocr]`、chart.pptx `[text,chart]`、smartart.pptx `[text]`、textbox.docx/media.xlsx 无页锚点；chart/OCR/SmartArt/文本框文本均可检索。`make test`（65 包，web 130/130）与 `make lint` 绿；m0–m7 全过（m4 临时 `OIDC_ENABLED=false`、m6/m7 临时 `CHAT_SOURCE=local` 并清空 `OCR_VISION_MODEL`，跑完复原 `.env` 且 sha256 与备份一致）；B30/B34/B36/B38/B39/B40、B37（standard+deep 双模式报告）与 B16（MCP e2e + TS SDK）通过。**过程阻塞**：2026-12-03 聊天网关 sub2api（旧/新域名）持续 `EOF`，m3、B40 问答轮与 b16 ask 一度 `model_error`；网关恢复后按原模型重跑均通过。**未完成**：B7a 复选框仍未勾选（待 owner 决定）；独立复核工作台与 B7a-3 真实金融扫描件语料/质量阈值后置。

- [ ] B7b 连接器广度：在 `http_manifest` 之外，**按金融客户真实来源优先**补连接器（ECM/Documentum、泛微/蓝凌 OA、行内文档管理系统、邮件归档、信创网盘、S3）；SharePoint/Confluence/飞书/企微作为外企/互联网备选，顺序后移。沿用增量同步、tombstone、限流、凭据加密和权限继承语义。验收：至少两个目标数据源可增量同步（其中至少一个是金融来源），删除/恢复/撤权不回归。
- [ ] B8 合规加固：静态加密（磁盘/对象存储/KMS）、审计防篡改与导出、PII/DLP、渗透测试、等保/ISO 差距评估。**金融最小合规集先行**（KMS、审计防篡改+导出、PII 脱敏、模型 egress 白名单），医疗的 PHI 与院内要求随后补。验收：通过客户安全评审。
- [x] B9 发布工程：semver/tag/CHANGELOG、镜像签名、升级回滚文档、替换占位模块路径 `github.com/example/rag-platform`。验收：可重复发布与回滚。已完成（2026-11-07）：模块路径已迁移到 `github.com/hzc19970630/rag-platform`（230 个 Go 文件；docreader 生成代码用 protoc 重新生成并新增描述符回归测试，避免手改内嵌 descriptor 导致启动 panic）；`internal/buildinfo` 注入 version/commit/date，`api --version`、启动日志 `build_info` 与 api/docreader 镜像 OCI 标签可用；新增 `CHANGELOG.md` 与 `.github/workflows/release.yml`（tag 触发 verify → Trivy 扫描 → CycloneDX SBOM → GHCR 推送 → cosign keyless 签名镜像 digest 与校验和 → GitHub Release）；`docs/releases.md` 覆盖产物校验、migrate→docreader→worker→api 升级顺序、兼容/不兼容回滚与备份恢复边界；`deploy/docker-compose/release.compose.yml` 支持 tag 或 digest 固定镜像。本地验证通过：gofmt、`go build`、checkdeps、OpenAPI 漂移、checktenancy、`go vet`、`go test ./...`、actionlint、Compose 解析、web `/api/v1` 构建打包、api/docreader 镜像构建与 `--version`/OCI 标签/五个二进制/`migrate -h` 检查。真实发布（2026-11-07）：tag `v0.1.0` 指向 `a15abff`，[Release](https://github.com/hzc19970630/rag-platform/releases/tag/v0.1.0) 由 workflow run `42375228106` 的 `verify`/`publish` 全绿产出。首次发布被 Trivy 门禁拦截（`golang.org/x/net v0.60.0`，CVE-2026-78661 可修复 HIGH），升级到 `v0.62.0` 后重建并重新打 tag 通过；发布流程按设计在扫描失败时不推送镜像、不签名、不建 Release。产物校验：6 个资产齐全（manifest、web tar、两个 CycloneDX 1.6 SBOM 218/107 组件、SHA256SUMS、cosign bundle），`sha256sum -c` 全部 OK；`cosign verify-blob` 通过；api `sha256:fbf99e754a6cb5df6d9b6371bdda53f70bd0c60de9468f8bef69b783375b17bc` 与 docreader `sha256:658fa11886305f251c3b688e2c857c84eff4272c83fb7fdf3e23d805c07eb947` 的镜像签名均以 `refs/tags/v0.1.0` identity 验证通过；`api --version` 输出 `v0.1.0 (commit a15abff3abf3, built 2026-11-07T21:03:29+08:00)` 与 OCI 标签/清单一致。本地升级/回滚演练：升级前 `pg_dump` 备份；`migrate -check` 输出 `migrations_compatible`，按 migrate→docreader→worker→api 切换后 `/healthz`、`/readyz` 均 200 且 `build_info` 版本正确；兼容回滚切回 `rag-platform/api:pre-b9`、`docreader:pre-b9` 后健康检查 200，再升级回 v0.1.0 保持运行。Windows 本地库因 CRLF 构建的旧镜像与 LF 发布镜像迁移校验和不一致，演练时已将本地 `schema_migrations` 校验和校正为 LF（生产由 Linux CI 构建，不受影响）。残留：UI 登录、上传解析、问答 SSE、审计/配额页的功能抽查按发布检查单由用户在浏览器完成。
- [x] B10 前端 E2E：Playwright 覆盖上传→解析→检索→问答→删除主链路；补可访问性检查。验收：核心流程自动化回归。已实现（2026-11-07）：新增 `web/playwright.config.ts`、`web/e2e/` 与 npm scripts（`e2e`/`e2e:headed`/`e2e:report`/`e2e:typecheck`）；`@playwright/test` + `@axe-core/playwright` 已入 devDependencies。`e2e/global-setup.ts` 校验 `/readyz`、`devAuthEnabled`、开发身份与 web 首页，要求 quickstart overlay（`./scripts/quickstart.sh`）。主链路 `retrieval-flow.spec.ts`：UI 创建知识库 → UI 上传 `examples/demo/retrieval-handbook.md` → 轮询 `EVIDENCE_READY` → `/api/v1/search` 断言 `EvidenceSetV1`/向量+关键词 → `/chat?kb=` SSE 问答与引用 → 引用打开文档 → UI 删除文档并确认行消失；测试用唯一名称并用 API 清理知识库。另有 `auth` 开发登录、`admin` B4 管理台回归（概览/配额/成员/审计）、`accessibility` axe WCAG 2.1 A/AA + `Ctrl/Cmd+K`/`Esc`、`responsive` 375/768/1280 无横向溢出。CI：`ci.yml` 新增 `e2e` job（npm ci → Chromium → typecheck → quickstart 栈 → Playwright → 上传报告/trace → 失败倾倒 api/worker/web 日志 → 始终清理），`verify` job 也执行 `e2e:typecheck`。验证（2026-11-07 本机实测）：quickstart 在独立 `rag-e2e` Compose 项目以全新卷启动，`E2E_CHANNEL=chrome npm run e2e` 11/11 通过（26.4s）；主链路含真实上传、Worker 解析、向量+关键词检索、SSE 问答、引用跳转与删除（11.5s）。实测修复：全局 setup 改用 `/api/v1/me`；antd 两字按钮自动空格选择器；`APIRequestContext` 以 `/` 开头路径丢失 `/api/v1`；浅色主题绿色 Tag 对比度；侧栏 separator 缺失 ARIA 值；quickstart 的 CRLF shebang 与 Git Bash 路径转换（新增 `.gitattributes`，`--entrypoint embedctl`）。`E2E_CHANNEL` 允许本地复用 Chrome/Edge，CI 不设置时仍下载 Chromium。复跑（2026-11-07 切换回 `rag-e2e` 栈）：11/11 通过（24.8s，主链路 10.9s）；修复全局搜索用例在应用外壳挂载完成前按下快捷键的竞态（先等待搜索按钮可见）。前端 33 项单测、`e2e:typecheck`、`tsc -b && vite build`、`actionlint`、`mkdocs build --strict` 通过。

**商业化与产品化线（不阻塞企业 GA，但阻塞对外商业化）**

- [ ] B11 商业化验证与设计伙伴：3 家设计伙伴、付费 POC、成功标准、定价/套餐决策、OEM/白标可行性评估。验收：至少 3 家签署设计伙伴或付费试点，形成 1 个垂直方案包和书面定价决策。B11 完成前不投入计费/套餐研发。
- [x] B12 文档、社区与开源治理：对外 quickstart、架构图、Demo、竞品对比、贡献指南、公开路线图、安全披露流程、SBOM 可查。验收：新用户 30 分钟内完成部署和首个问答；文档不再以内部研发日志为主。已实现（2026-11-07）：新增 `SECURITY.md`、`CONTRIBUTING.md`、`CODE_OF_CONDUCT.md`、`SUPPORT.md`、`GOVERNANCE.md`、`ROADMAP.md`、`THIRD_PARTY_NOTICES.md`、`.github/CODEOWNERS` 与 Issue/PR 模板；`README.md` 重写为公开产品文档，`DESIGN.md`、`docs/*.md`、`docs/adr/*.md` 已移除内部里程碑编号、本地路径与内部研发日志式叙述（`test.md` 归档为 `docs/internal/architecture-review.md`，不进入文档站导航）。Quickstart：`deploy/docker-compose/quickstart.compose.yml` + `scripts/quickstart.sh` + `scripts/quickstart_check.sh` + `examples/demo/`，使用开发身份与本地确定性模型完成部署、入库、混合检索、SSE 问答与引用自检；`docs/quickstart.md`、`docs/troubleshooting.md` 覆盖首个问答、停止/重置、真实模型与生产边界。文档站：`mkdocs.yml`（Material + Mermaid）、`docs/index.md`、`docs/architecture.md`、`docs/comparison.md`、`docs/demo.md`、`docs/api.md`、`docs/security.md`、`docs/contributing.md` 与 `.github/workflows/docs.yml`；README 增加在线文档站与 Release/SBOM 校验入口。验证：`bash -n` 两个脚本通过；base + quickstart overlay 用 `.env.example` 执行 `docker compose config --quiet` 通过；`mkdocs build --strict` 无警告通过；公开文档相对链接检查全部可解析。未执行项：按“服务端口保持关闭”约束未在本机启动 quickstart 栈，30 分钟部署/首个问答与浏览器体验待用户执行 `./scripts/quickstart.sh && ./scripts/quickstart_check.sh` 确认；GitHub Pages 源需在仓库设置中选 `gh-pages`，仓库 description/topics/homepage 与 Discussions 需在 GitHub 侧启用。
- [x] B13 模型与供应商管理：供应商目录（第一刀：OpenAI 兼容、Ollama/vLLM；Azure 专用协议与 DashScope 归后续增量）、按知识库绑定 chat/rerank（embedding 仅登记维度）、健康/降级/配额、模型版本审计。验收：管理员不写代码即可新增供应商并按 KB 绑定；维度不匹配仍拒绝。D3 继续负责多 embedding 路由；两者为同一设计的先后两刀，见执行顺序第 3 条。 已实现（2026-11-13，第一刀）：迁移 `0029_model_provider_catalog.sql` 新增 `model_providers`/`model_catalog_entries`（RLS + shadow 触发器，`m13-rls-acceptance` 按 39 张表通过）；`internal/modelregistry/providers.go` 提供目录 CRUD 与测试端点，API Key 用连接器 keyring 加密、仅回显 `apiKeySet`，模型名租户内唯一且不得与部署目录重名，被绑定模型禁止改能力/维度或删除；按 KB 绑定 chat/rerank 经租户目录解析并写 `model_binding` 审计，供应商健康按 `provider.id+updated_at` 缓存 30 秒、失败降级到部署默认，限流沿用 `TENANT_MODEL_REQUESTS_PER_MINUTE`；审计 `model_provider_created|updated|deleted|tested`。契约与前端：6 条 `/api/v1/models/*` 路由、OpenAPI 与 `generated.ts` 同步，管理台「模型供应商」页签与知识库设置「模型路由」可用；走查发现配置接口漏传 `modelBinding`（契约 DTO 与 transport 视图均缺字段），已补 `ModelBinding`/`ModelBindingEntry` 并在 `views_test.go` 增加 wire-shape 回归用例。验证：后端全量门禁 exit 0、前端 45/45 与构建通过、`m13-rls-acceptance` exit 0；dev 租户浏览器走查完成新增供应商、测试连接、KB 绑定与审计回查。边界：Azure/DashScope 端点保存时直接拒绝；逐知识库 embedding 路由与重嵌入属 D3；真实模型推理未联调（走查只覆盖健康探测与路由解析，测试供应商与绑定已删除/恢复）。
- [x] B14 检索质量运营（与 D5 合并为同一交付项，见执行顺序第 3 条；当前 rerank 关闭，开启前必须完成）：把 m3 eval、向量召回探针、线上点赞/引用点击接入同一回归视图，支持 rerank on/off 和参数变更对比。验收：每次检索配置变更可回放评估集，rerank 开启有数据依据，质量回退可告警。 2026-11-14 补充：impact=rebuild/restart 或 risk=high 的配置变更，保存前必须用评估集回放对比；质量回退超过约定阈值时阻止变更。已完成（2026-11-14）：`retrieval_eval_runs` 持久化评估报告，`POST /ops/quality/eval-runs` 导入并与同范围上一份报告比较 6 项指标（下降 >0.02 标记 `regressed`）；`GET /ops/quality` 与运维「检索质量」页统一展示有帮助率、负面反馈、引用点击、最近评估与回归状态；`rerank_enabled` 标记高风险，7 天内无评估时预检与保存均返回 `quality_eval_required`；回归计数触发 `RagRetrievalQualityRegression` 告警；`scripts/quality_upload.py` 负责导入 m3/rerank 报告。验收：真实栈冒烟（反馈 204、门禁 409→导入评估→200、`qualityStatus=regressed`）、浏览器走查、m1–m7、m13 RLS、Go 全量与前端 91 项测试通过。 2026-11-20 补充：检索证据选择新增文档内重复文本折叠与 `max_per_document` 配额（默认 3，0 关闭），跨文档相同文本保留；参数走完整 schema/三级覆盖/契约链路，新增 `evidence_dropped_total{reason}` 指标。门禁通过（`make test`/`make lint`、未缓存 `go test`、E2E 18/18），M3 49 用例与阈值重签待跑。

**配置平面与配置治理（B15-a/B15-c 已完成；B15-b 为停车项）**

- [x] B15-a 配置单一事实源与配置体检（P1，原 B15 第一刀，2026-11-13 拆项，进入第 1 波）：把 env/yaml 与租户/知识库配置收敛到一份 schema，作为服务端校验、OpenAPI 类型与前端表单的单一事实源；有效配置返回 value/default/source/applyMode；提供测试连接与配置健康检查（模型端点可达、embedding 维度与索引一致、索引 valid、RLS 模式、备份时效、许可证到期、rerank 端点不可达），以及运行态漂移检测（DB/配置文件与进程实际生效值不一致时告警）；同一刀交付首次运行向导（接模型 → 选模板建库 → 样例问题）。部署连接参数仍留在 env/yaml，业务配置进 DB。验收：新增一个检索参数只改 schema 一处，服务端校验、OpenAPI 字段与前端表单同步且无漂移；管理台可见高危配置并告警；在部署基础连接可用时，模型/切块/检索等业务配置无需编辑 env 即可完成建库与问答；未配置项全部回落到安全默认值并可追溯来源；租户级配置跨租户读写负向通过；不改变既有业务路由路径与 m1–m7 行为（当前 101 条，新增 4 条配置资源路由）。已完成（2026-11-13）：见下方状态记录。
- [x] B15-c 配置变更影响预检与重建引导（P1，B15-a 后续，2026-11-14 新增，进入第 1 波）：把“保存配置”和“重建数据”拆成两个显式动作。范围：schema 增加 impact（hot/next_ingest/rebuild/restart）、rebuildScope（none/index/rechunk/reembed/full）与 risk；有效配置返回这些元数据；新增变更预检端点（租户与知识库范围），返回 old→new diff、生效时机、受影响知识库/文档/Chunk 数量、阻塞项（如索引维度不兼容）、预计耗时/成本档位和建议动作；前端保存前展示影响面板：查询时变更直接生效，入库时变更提示“仅新文档生效”并给出历史文档重处理入口，数据契约变更拒绝静默保存并转交 D3 迁移；不实现批量重切/重嵌入执行器（分别由 B23/D3 承接）。验收：查询参数变更预检为无需重建；切块变更显示受影响文档数且不自动触发重建；embedding 模型/维度变更被阻断并给出 D3 迁移入口；租户范围只统计未覆盖该字段的知识库；没有任何保存路径静默触发重建；OpenAPI/生成类型无漂移；m1–m7 不回归。已完成（2026-11-14）：见下方状态记录。
- [ ] B15-b 配置中心治理（P2，原 B15 第二刀，停车项）：在 B15-a 的 schema 与 B15-c 的变更预检之上，补四层配置（部署级只读、租户级、知识库级、会话级）的继承链、配置版本与回滚、配置审计、Secret 只写不读、检索沙盒。保存前 diff 与影响预检由 B15-c 承接，本项只负责治理、版本与回滚。验收：管理员不碰 env/DB 即可完成租户与知识库配置；每个参数可追溯来源、生效方式与变更审计；生产高危配置（默认密钥、shadow RLS、无备份、rerank 端点不可达）在管理台可见并告警；schema 驱动的服务端校验与前端字段无漂移；Secret 永不回显；租户级配置跨租户读写负向测试通过。

**状态记录（2026-11-14，配置变更策略入路线图）**：基于“查询时/新入库/数据契约/安全”四类变更，新增 B15-c 配置变更影响预检与重建引导（第 1 波，紧随 B15-a），明确“保存≠重建”；B15-b 收敛为配置版本、回滚、审计与 Secret 治理；D3 承接 embedding 数据契约迁移；B23 manifest 携带 impact/rebuildScope；B14+D5 用评估集回放作为高风险变更的保存门禁。B15-c 已完成（2026-11-14）：schema 增加 impact/rebuildScope/risk；新增只读 `POST /api/v1/config/preview`（租户/知识库范围、old→new diff、影响计数、阻塞项、成本档位、动作建议）；前端租户配置与知识库检索设置在保存前调用预检，热变更直接保存、切块变更二次确认、数据契约变更阻断并提示 D3；`b15c_acceptance.sh` 通过，m1–m7 回归全部通过，验收产物已清理并恢复 OIDC/远程模型栈。

**竞品对标补强（2026-11-08 新增；来源：EdgeQuake / Semantica / Auto-Ontology 对比）**

已由现有任务覆盖、不重复建项：Helm/K8s→B2，OCR/扫描件→B7a，文档连接器→B7b，单文档 ACL→B6-e、部门树→B6-d，许可审查→A2。以下仅记录新增缺口与范围护栏。

- [x] B16 MCP Server 与 Python/TS SDK（P0，生态补齐，建议纳入 POC 入场线）：对外暴露受权的检索、问答、文档状态与引用读取能力；MCP 工具必须复用现有 session/API Key 鉴权、租户与知识库 scope，不新增旁路；SDK 基于 OpenAPI 生成薄封装，提供安装、鉴权、流式问答与引用回查示例。验收：MCP 客户端完成“检索→问答→引用回查”端到端；跨租户/越权调用负向测试通过；SDK 示例可在 quickstart 栈复现；OpenAPI 与生成类型无漂移。已实现（2026-11-12）：`cmd/mcp` 基于官方 `github.com/modelcontextprotocol/go-sdk v1.8.0` 提供 stdio MCP Server，工具 `list_knowledge_bases`/`list_documents`/`get_document`/`get_document_content`/`search`/`ask`/`get_document_status`/`get_citation`，全部以 `Authorization: Bearer rk_...` 调用现有 `/api/v1`，不直连数据库、不新增授权路径；`ask` 复用会话并解析 SSE、`tail_timeout` 自动按 `/requests/{id}/events?after=` 续传。TypeScript SDK `sdk/typescript` 由 `openapi-typescript` 生成 `generated.ts`（`npm run codegen:check` 防漂移），支持 API Key、SSE 问答、断流续传与引用回查；Python SDK `sdk/python` 使用 `httpx` 提供同名能力，`tests/test_openapi_paths.py` 校验所用路径仍在 OpenAPI。`scripts/b16_acceptance.sh` 自动创建临时知识库与 scoped API Key、上传 `examples/demo/retrieval-handbook.md`、运行真实 MCP 客户端完成 `list_documents → get_document → get_document_content → search → ask → get_citation` 并对越权 KB 断言工具错误，最后运行 TS/Python SDK 测试与示例并清理。验证：`b16_acceptance.sh` 通过（MCP E2E ok；TS 4/4 + typecheck；Python 5/5；两端示例均可运行并回查来源，本次各返回 8 条证据、1 条引用，脚本不校验具体条数）；`go test ./cmd/mcp`、`go vet ./cmd/mcp`、`go build ./cmd/mcp` 通过；CI `verify` 增加 TS/Python SDK 检查，`e2e` 增加 B16 验收步骤；`docs/mcp.md` 与 mkdocs 导航已接入。2026-11-12 扩展：新增 `list_documents`、`get_document`、`get_document_content` 三个只读工具，复用现有文档列表/详情/解析内容接口；B16 验收（含新工具 e2e）通过。边界：MCP 传输目前仅 stdio；HTTP/SSE MCP 传输与工具写操作不在 B16 范围。
- [ ] B17 对外可复现评测与竞品对标（P1，商业化证据）：把 m3/m7 评估集整理为可公开的评测包（脱敏语料、指标定义、运行脚本、基线报告），覆盖检索、引用、拒答与权限负向；在 `docs/comparison.md` 增加 EdgeQuake、Semantica、Auto-Ontology 的定位与能力矩阵，标注日期、证据来源与未实测项；提供“一条命令复现”的说明。验收：外部用户按文档在 quickstart 栈复现核心指标；报告包含方法学、限制与失败案例；不把自测数字包装成第三方结论；负向安全用例纳入公开评测。2026-11-08 进展：评测公共层 `scripts/evalkit/`、数据集分层校验、`--auth dev|api-key` 多主体权限探针、统一入口 `scripts/eval_suite.py`、`make eval-public` 与 `docs/evaluation.md` 已落地，68 个无网络回归测试通过；新增 M3/M7 CI 门禁（配置 `EVAL_*` 模型凭据后运行一次性栈，M3 硬门禁、M7 建议，缺凭据时只跑离线校验）；`docs/comparison.md` 已补 EdgeQuake/Auto-Ontology/Semantica 的定位、能力矩阵、证据日期与未实测标记（2026-11-08，文档评审，未部署/未基准测试），并整理三家公开包与依赖清单（发布渠道、清单/锁文件计数、版本漂移、许可与外部服务；2026-11-08，未安装/未构建竞品）；同日补锁文件级 SBOM/OSV 快照：本项目 360 组件、2 条 Go 告警（`govulncheck` 无可达漏洞、`npm audit` 0 条），api 镜像 218 组件/84 去重包、3 条告警；三家竞品 10 个锁文件目标全部扫描（EdgeQuake server 28 条/Cargo.lock、webui 26 条、Auto-Ontology frontend 46 条/MCP 28 条/server 40 条、Semantica package 2 条/CI 1 条），明细与限制见 `docs/comparison.md`；同日生成公开基线（远程模型 `gpt-6.1-sol` + `qwen3.7-text-embedding`/1024、3 次召回采样）：M3 七项门禁通过（`documentHitRate=0.8889`），M7 图 100% vs 严格 RAG 70%；首次 M3 因单用例 `ungrounded_answer` 失败（`groundedness=0.9565`）的报告保留为失败案例，已完成脱敏与人工评审，详见 `tests/eval/public/README.md`；2026-11-11 补充：CI 工作流支持 `workflow_dispatch`，配置 `EVAL_*` 凭据后可在 Actions 页面手动触发 live 门禁（`docs/evaluation.md` 已同步）；剩余外部独立复现、CI live 实跑与基线入库发布（手动触发能力已具备，尚未实跑），B17 保持未完成；评测集垂直顺序为**金融先上线、医疗第二**，金融集必须包含权限负向与拒答用例。
- [ ] B18 证据链审计增强（P2，B8/监管客户触发）：在现有 citation、audit_logs、文档版本与 pipeline run 之上，增加 W3C PROV-O（RDF/JSON-LD）导出与按时间点的证据快照查询；导出链路为 answer→citation→chunk→document version→ingestion run，不引入新存储。验收：审计员可对任一答案导出完整证据链并通过 PROV-O 校验；跨租户导出为零；保留期/删除后导出行为明确；m3 引用与拒答行为不回归。
- [ ] B19 轻量语义层与冲突检测（P2，设计伙伴触发）：按知识库可选启用术语表、关系类型与最小约束（不引入 OWL/SHACL 全量框架），在投影/检索阶段标记同日多版本、定义冲突与关系冲突；与现有 `IndexingStrategy` 开关一致，失败不阻断 Evidence RAG。验收：至少一个设计伙伴的术语/关系 schema 可配置并生效；冲突在管理台/检索结果可见且可追溯来源；关闭开关后行为与当前一致；不改变现有业务路由与 m1–m7 验收（当前 126 个方法+路径条目 / OpenAPI 100 条路径）。
- [ ] B20 外部能力集成评估（P2，客户需求触发，时间盒 spike）：评估通过 MCP 接入 Auto-Ontology（结构化 NL-to-SQL）或 Semantica/EdgeQuake（图/本体/推理）的可行性，重点评估鉴权与租户隔离、数据出境/许可、延迟与失败降级、运维复杂度；只做适配层设计，不重写外部引擎。验收：形成 go/no-go 报告与边界清单；若 go，定义端口与最小适配器，不改变主存储与现有检索路径；若 no-go，记录原因并关闭。
- [x] B21 MCP 配置页（P1，B16 生态体验补齐，不阻塞企业 GA）：在工作台提供 MCP 接入页，复用现有 API Key 与知识库授权：选择知识库 → 生成仅含 `knowledge_base:read` + `chat` 的 scoped Key（明文仅创建时显示一次）→ 复制 Qoder/Claude Desktop 的 stdio 客户端配置（`RAG_API_URL`/`RAG_API_KEY`）→ 展示 8 个工具（7 个只读 + `ask`）、二进制构建/获取说明与自检步骤。页面只生成配置和说明，不托管二进制、不代理 MCP 会话；Key 仍可在 `/ops` 吊销。验收：有权限用户不写 curl/JSON 即可完成 MCP 接入，并在真实客户端跑通 `list_knowledge_bases → list_documents → search → ask → get_citation`；Key 仅对所选知识库生效，越权 KB 负向通过；页面不回显已存 Key 明文、不暴露其他租户/未授权知识库；viewer/无权限用户不能创建 Key；前端使用生成类型且 OpenAPI 无漂移。后续选项（不在 B21 范围，需单独立项或客户触发）：HTTP/SSE MCP 传输（服务端托管、远程客户端、鉴权与租户隔离）；写操作工具（上传/删除/权限变更，需二次确认、审计与最小权限）。2026-11-12 进展：前端 `/mcp` 接入页落地——知识库选择（自动选中首个可见知识库）、按 `knowledge_base:read` + `chat` + 单个 `knowledgeBaseIds` 生成 Key（复用 `POST /api-keys`，未新增后端路径）、一次性明文弹窗、可编辑 API 地址与二进制路径的 `mcpServers` 配置（未生成 Key 时 `RAG_API_KEY` 为占位符）、8 个工具说明（7 只读 + `ask`）、构建/交叉编译与自检步骤；侧边导航入口与路由仅对 `tenant:admin` 可见，非管理员显示无权限（密钥创建仍由服务端再次校验）。`McpPage.test.tsx` 覆盖请求形状、配置生成与权限门禁，`AppShell` 导航测试同步；`npm test` 37/37、`npx tsc -b`、`npm run build`、`npm run codegen:check` 通过。2026-11-12 验收（quickstart 栈）：在 `/mcp` 页面选中临时知识库并生成 Key，`/ops` Key 列表显示能力集仅为 `knowledge_base:read`、`chat` 且状态有效；用该 Key 运行真实 MCP 客户端 `TestQuickstartE2E` 通过（`list_knowledge_bases → list_documents → get_document → get_document_content → search → ask → get_citation`），对作用域外 `kb-dev` 的 `search`/`list_documents` 均返回工具错误（服务端 403）；页面刷新后配置中的 `RAG_API_KEY` 回到占位符、无 `rk_` 明文；在 `/ops` 吊销后该 Key 调用 `/knowledge-bases` 返回 401；临时知识库与文档已清理。

- [x] B22-A MCP 连接可用（P0，PRD 见 `docs/internal/b22-mcp-prd.md`）：多知识库连接（页面多选、默认单库、不提供全租户 Key）、连接自检（Key/库/检索，401/403/409/网络错误可诊断）、Qoder/Claude Desktop/Cursor 配置模板、Release 发布 `rag-mcp` 六平台二进制与 `ghcr.io` 镜像（SHA256SUMS + cosign）、Key 过期预设（7/30/90 天或不过期，默认 30 天）。验收：两个库可检索且作用域外 403；自检各失败分支可复现；三平台二进制 `tools/list` 可运行；过期 Key 401；页面刷新不回显明文。 2026-11-12 已实现：页面多选知识库（多库确认、默认单库、无全租户选项）、7/30/90 天/不过期（默认 30 天）、生成后或粘贴 Key 的分步自检（Key/知识库/检索，401/403/409/网络错误提示）、Qoder/Claude Desktop/Cursor/通用模板、Release 与 Docker 获取说明；`/ops` Key 列表新增过期时间与已过期状态。发布：Release 工作流新增 `rag-mcp` 六平台二进制（linux/darwin/windows × amd64/arm64）、`Dockerfile.mcp` 与 `ghcr.io/.../mcp` 镜像（Trivy/SBOM/推送/cosign），manifest 与 SHA256SUMS 覆盖二进制。验证：npm test 41/41、`tsc -b`、`vite build`、`codegen:check`、`e2e:typecheck` 通过；actionlint 校验 release.yml 通过；六平台交叉编译与 `go test ./cmd/mcp` 通过；Dockerfile.mcp 本地构建并以非 root 启动；quickstart 栈实测两个库各返回 6 条证据、作用域外 `kb-dev` 403、MCP 客户端 e2e 对两库均通过、自检通过/401/403 分支、7 天过期显示与 `/ops` 过期列。
- [ ] B22-B MCP 连接增强（P1）：MCP Resources（知识库/文档/内容，逐次授权）、Prompts（`grounded_answer`/`evidence_review`）、单库连接可省略 `knowledgeBaseId`、`search` 显式 `topK`/`contextTokenLimit`、工具级用量与审计（`X-MCP-Tool` 仅统计不授权）、按 Key 限流、npx/uvx 包装。验收：资源越权失败、prompt 渲染、`/ops` 聚合与 429 生效。
- [ ] B22-C MCP 连接扩展（P2，单独立项）：HTTP/SSE 远程传输、写操作工具、跨库联邦检索；验收另定。

**零配置预置包（2026-11-13 新增）**

- [x] B23-G 通用企业基线包 + 工具链 + 租户自定义包（P1，零配置差异化的载体，2026-11-14 由 B23 拆项；当前阶段交付，已完成）：把通用企业差异收敛为可版本化、可校验、可导入的预置包，而不是让管理员逐项调参；预置包是数据件，不给引擎加行业分支。范围：manifest schema（与 B15-a 同一份配置 schema 派生，声明 impact/rebuildScope）、文档类型与解析策略、切分/检索默认值、术语表、权限模板与脱敏/合规声明（B6-c/B8 完成前只随包声明、不承诺生效）、评测集引用、推荐连接器（实现仍由 B7b 交付）；`preset validate|import|export|diff` 工具链与建库时选模板；知识库记录绑定的包名+版本，升级需显式迁移或给出提示；租户自定义包支持克隆内置包后编辑（内置包只读，租户包按租户隔离）。验收：导入后建库的默认值生效且来源可追溯（value/default/source）；未选模板时行为与当前完全一致；跨租户读写与内置包改删负向通过；OpenAPI/生成类型无漂移；包版本升级不破坏已绑定知识库。已完成（2026-11-14）：`EnterprisePresetV1` manifest 与内置 `general-enterprise@1.0.0`；`cmd/preset` CLI（list/validate/export/diff/import）；迁移 0034（知识库 preset_name/preset_version/chunking_config）与 0035（tenant_presets + RLS）；建库选包、租户包新增/克隆/编辑/删除、内置包只读；验收 `scripts/b23_acceptance.sh`、`web/e2e/presets.spec.ts`、m1–m7、m13 RLS 通过。
- [ ] B23-V 金融/医疗垂直包（P1，停车：对应客户触发，2026-11-14 由 B23 拆项）：在 B23-G 的 manifest/工具链/租户自定义包之上补齐金融包（先交付）与医疗包（第二），三包齐备后才算垂直预置包整体交付。范围：垂直文档类型与解析策略（含 B7a OCR 开关声明）、垂直切分/检索/rerank 默认值、术语表与同义词、权限模型模板、PII/PHI 脱敏规则、合规检查清单（等保/密评/行业条款）、包内评测集与示例问题、推荐连接器（实现仍由 B7b 交付）。验收：导入后建库默认值生效且来源可追溯；包内评测集可跑，门禁沿用 M3 口径——`documentHitRate ≥ 0.85`，`recallAtK`/`citationAccuracy`/`groundedness`/`refusalRate`/`permissionNegativeDenials`/`injectionFlagRate` 均为 1.0，且每个包至少包含覆盖该垂直文档类型的用例；跨租户导入与包内越权声明负向通过；未选模板时行为与当前完全一致；包版本升级不破坏已绑定知识库。不做：行业专属连接器实现（B7b）、行业微调模型、合规法律结论。依赖：B23-G 已完成；B17 基线作为包内评测集的对照。

**知识运营基础能力（2026-11-18 新增，来源：WeKnora v0.9.0 源码核对）**

- [x] B24 分块编辑与不可变修订（P1，2026-11-18 登记；POC 线，排在 B7a OCR 之前；**2026-12-23 完成实施与验收**）：允许有权限的用户修正解析/切分错误，但不得原地改写证据。范围：新增 `chunk_revisions`（`chunk_id`/`revision`/`content`/`content_hash`/`embedding`/`editor`/`reason`/`created_at`），编辑生成新修订并把 `chunks` 当前指针切到新修订，旧修订保留供既有引用回查；仅对 `EVIDENCE_READY` 且不在入库中的文档开放；编辑后只重嵌入受影响 Chunk、重建其词项，Wiki/图谱投影按来源文档标脏；写 `chunk_edited` 审计；批量编辑与修订对比 UI 不在本项（回滚只提供按修订指针切换的 API）。验收：编辑后检索命中新文本、旧引用仍可回查原文；重嵌入与词项只影响被编辑 Chunk；投影标脏后续可重建；越权/跨租户/入库中文档编辑被拒；OpenAPI/生成类型无漂移；m1–m7 与 m3 引用指标不回归。
**方案（B24 分块编辑与不可变修订，2026-12-23 规划）**：**现状核查**：`chunks` 直接存 `content`/`content_hash`，可检索单元是子块（`parent_id IS NOT NULL`），父块是上下文（`status=PARENT`），表行块带 `table_asset_id` 且 `index_role='keyword'`；检索直接读 `chunks.content`——BM25 查询读 `c.content`（索引随行更新维护），向量召回读 `chunk_embeddings` join `chunks` 取 content，`evidenceindex.Writer.WriteEmbeddings` 同时写旧列 `chunks.embedding/embedding_dimension/embedding_model` 与 `chunk_embeddings` 模型变体；`evidence_packages.package_json` 是 index 阶段从 chunks 生成的快照，投影（wiki/图）经 `evidencestore.CurrentPackages` 读取，chunk 改动不会自动刷新；引用表 `message_citations` 只存 `chunk_id` 外键 + ≤200 字 `quote`，`GET /chunks/:chunkID` 只返回当前内容，无任何修订概念；`0047` 为最新迁移，无 `chunk_revisions`；审计动作/资源需同时登记 Go 与 web 枚举及 zh/en 文案；`knowledgeprojection.InvalidateDocument` 已有文档级隐藏（wiki 页/图快照置 STALE、删 knowledge_index_records、取消运行、追加 projection intent），投影按 `packagesSourceHash`（含 chunk 内容摘要）判断是否需重建；知识库写权限用 `authorizedKnowledgeBase(..., "write")`，清空/激活版本等改变已发布内容的操作要求会话主体（拒绝 api_key）；写互斥有 KB advisory lock 与版本 `FOR UPDATE` 栅栏。
**方案**：（1）**迁移 0048**：新增 `chunk_revisions`（`id` 主键、`tenant_id`、`knowledge_base_id`、`chunk_id` 外键级联、`revision`、`content`、`content_hash`、`editor`、`reason`、`created_at`，`UNIQUE(chunk_id, revision)`）并回填现有子块 revision 1；`chunks` 加 `current_revision INTEGER NOT NULL DEFAULT 1`；`message_citations` 加 `chunk_revision` 并把既有 chunk 引用回填为 1；启用+强制 RLS、tenant_isolation 策略与 `rls_shadow_write` 触发器（照 0047），同步 `tenantdb.tenantTables`、RLS 迁移数组与 tenancy allowlist/GORM 模型。**偏离说明**：向量不存入 `chunk_revisions.embedding`——KB 绑定单模型且 `chunk_embeddings` 按模型/维度存变体（D3 迁移依赖），旧修订只用于文本回查；当前向量随修订切换走现有 `WriteEmbeddings` 写回 `chunks` 旧列与 `chunk_embeddings`。（2）**领域服务（ingestion）**：`EditChunk`（追加 `revision=max+1`、切 `chunks.current_revision`、更新 `content/content_hash`）、`ListChunkRevisions`、`ActivateChunkRevision`（回滚=切修订指针，不新增行、下次编辑仍取 max+1）。权限=KB `write` + 会话主体（api_key 拒绝）；只允许 `EVIDENCE_READY` 且为当前最新版本的子块（拒绝父块与 `table_asset_id` 表行块、拒绝已删/被取代/入库中的文档，检查最新版本与无活跃 pipeline）；并发用版本 `FOR UPDATE` 栅栏 + chunk 行锁 + 可选 `expectedRevision` 乐观校验（不匹配 409），内容为空或与当前相同拒绝；非 keyword 块用 KB `EmbeddingResolver` 在当前绑定空间**只重嵌入被编辑 Chunk**（外部调用放在事务前，失败即整体失败无写入），keyword 块跳过嵌入，BM25 随 chunks 行更新维护（验收实测）；同一事务内重写该版本 `evidence_packages.package_json`（按 index 阶段同形从当前 chunks 重建，保留 package id）、追加 projection intent `update`（内容摘要取修订后摘要）、按来源文档标脏（wiki 页置 STALE、图快照 `MarkStaleByDocument`、删该文档 `knowledge_index_records`，不取消已发布内容，后续由现有 wiki/图重建入口重算）、写 `chunk_edited` 审计（`resource_type=chunk`，reason 记 `revision=N` 或 `rollback->rN`）。（3）**检索与引用**：BM25/向量查询与 `retrieval.Hit`/`Candidate` 带出 `current_revision`；`httpapi.Chunk` 与 `httpapi.Citation` 增 `chunkRevision`；回答落库把当时的 `current_revision` 写入 `message_citations.chunk_revision`；历史引用按该修订回查原文（迁移前引用=1）。（4）**HTTP/契约**：`POST /api/v1/chunks/{chunkID}/revisions`（`content`/`reason`/`expectedRevision?` → `Chunk`）、`GET /api/v1/chunks/{chunkID}/revisions`（`ChunkRevisionPage`）、`GET /api/v1/chunks/{chunkID}?revision=N`（默认当前，仍然只在当前最新且 `EVIDENCE_READY` 版本可读）、`POST /api/v1/chunks/{chunkID}/revisions/{revision}/activate`；更新 OpenAPI、路由基线与 web/sdk 两处生成类型（`codegen:check`）。（5）**前端最小闭环**：文档详情页子块卡片提供单条编辑（有写权限且可编辑时）与只读修订记录；引用跳转带 `revision` 参数，文档页按修订拉取内容使旧引用显示原文；审计动作 `chunk_edited`/资源 `chunk` 加 web 枚举与 zh/en 文案；不做批量编辑、修订对比 UI、回滚按钮（回滚仅 API）。（6）**文档**：operations/CHANGELOG `[Unreleased]`/DESIGN 同步，无新增环境变量，`PARSER_VERSION` 不变（编辑不改解析器产物）。**范围外**：批量编辑、修订 diff/对比与回滚 UI、父块/表行块编辑、编辑结果跨重解析/重传保留（新版本仍从源文件重新切块）、编辑审批流、原文页/源文件重渲染、MCP/工具写接口、多版本引用对比。**验收（B24）**：编辑后 BM25 与向量检索命中新文本、旧文本不再以原块命中；历史引用（含迁移前引用）按 `chunkRevision` 仍取到原文；只重嵌入与改写被编辑 Chunk（其 `chunk_embeddings`/旧列更新，同级 Chunk 的向量与行不变）；投影按来源文档标脏并可经现有重建入口重算且摘要变化驱动刷新；`chunk_edited` 审计可查；非 `EVIDENCE_READY`/入库中/已删/被取代/父块/表行块/越权/跨租户/api_key/`expectedRevision` 冲突/空内容/无变化均被拒；Postgres 并发两编辑一成功一 409；`make test`/`make lint`/web 测试与构建/`codegen:check` 双端/`make m13-rls-acceptance`（RLS 表数 +1）/m1–m7/m3 引用与拒答指标/B30–B40 不回归；新增 `scripts/b24_acceptance.sh` 走真实栈并做浏览器走查（编辑、修订记录、旧引用回查）。**执行顺序**：① 迁移 0048 + 模型/RLS/tenancy 登记 → ② ingestion 领域（修订读写/激活/权限/栅栏/重嵌入/package 刷新/投影标脏/审计）与检索引用修订字段 → ③ 契约 + OpenAPI + 双端 codegen + 路由基线 → ④ 前端最小 UI 与枚举/文案 → ⑤ 单测/Postgres 并发与 RLS + `b24_acceptance.sh` + 全量回归 + 浏览器走查 + 文档同步与 MILESTONES 状态记录。
**状态记录（2026-12-23，B24 实施与验收）**：已完成迁移 `0048_b24_chunk_revisions`（`chunk_revisions` + `chunks.current_revision` + `message_citations.chunk_revision` + r1/citation 回填 + 52 张租户表 RLS 目录同步）、`EditChunk`/`ActivateChunkRevision`/`ListChunkRevisions`/`ChunkDetailRevision`、`TxEmbeddingWriter` 事务内单分块向量写入、`evidence_packages` 摘要刷新、`projection_changes(update)` + `MarkDocumentStale`（实测同步修复 `validateEditableChunkTarget` 中父分块 `StatusParent` 先行校验返回 400）、BM25/向量检索与历史引用 `chunkRevision` 透传、OpenAPI + `web`/`sdk/typescript` 双端生成、以及 `DocumentPage` 单分块编辑/只读修订抽屉/历史引用提示 UI。**已测通过**：`make test`、`make lint`、`make coverage` + `COVERAGE_GATE_MODE=enforce make coverage-gate`、`web`（26 文件 134 项 Vitest + 构建 + `e2e:typecheck`）与 `sdk/typescript` 检查；真实栈 `make m13-rls-acceptance`（56 张 RLS 表）与 `tests/postgres`（并发冲突 1 成功 1×409 与严格 RLS 隔离）；新增 `make b24-acceptance`（上传、对话引用 `r1`、Wiki 预构建→标脏 `STALE`→重建、单块重嵌且同级向量/哈希不变、全文/向量命中新词、历史 `?revision=1`、API 回滚 `r1`→`r3`、全部负向守卫与 `chunk_edited` 审计）；浏览器 `http://localhost:5173` 实测走查（引用 `?revision=1` 跳转、编辑 `r2`、旧引用告警与只读抽屉无回滚按钮）；以及 `m1`/`m6`/`m7`/`b6a`/`b23`/`b30`/`b35`/`b36`/`b38`/`b39`/`m13-async` 与 `eval-validate` 回归（注：`kb-dev` 原有自定义绑定为 `qwen3.7-text-embedding`，`quickstart` 离线确定性 `LocalChatter` 下 `m3_eval.py` 验证 49 用例中 `recallAtK=1.0`/`documentHitRate=0.8611`/`citationAccuracy=1.0`/`groundedness=1.0`/`permissionNegativeDenials=1.0`，`refusalRate=0.5` 受限于无语义拒答的本地关键词抽取器）。
- [ ] B25 本地 bootstrap 管理员（P1，停车：客户现场无可用 IdP 且明确拒绝部署时触发，2026-11-18 定）：默认首日账号仍以 IdP 前置为准——随包 `deploy/keycloak` + OIDC 为 POC 默认路径，LDAP/AD 客户直接对接；**不新增公开注册或邀请**。本项只在客户拒绝 IdP 时交付 break-glass 本地管理员：`cmd/adminctl` 创建租户与 `auth_source=local` 的管理员（密码哈希、强制首次改密），本地密码登录只对 `auth_source=local` 用户开放并默认关闭（显式 env 开启）、限流、写 `local_admin_login` 审计；不做找回密码与多管理员自助管理。验收：默认关闭时登录返回 404 且无本地登录入口；开启后仅本地管理员可密码登录且首登强制改密；IdP 用户不受影响；审计与限流生效；OpenAPI/生成类型无漂移。
- [ ] B26 标准问答 FAQ 证据条目（P1，停车：垂直语料触发，2026-11-18 登记）：不新增独立 FAQ 知识库类型。标准问答以普通文档 + `faq` 标签归类，需要结构化时按“问题/答案”成对切分并作为一等证据条目进入现有混合检索与引用校验；导入导出复用现有文档/连接器路径。触发条件：目标垂直语料中标准问答占比高到需要专门切分或批量导入。验收：FAQ 条目可检索、可引用、可拒答，标签过滤不扩大权限；不改变现有 KB 类型与路由；m1–m7 不回归。

**产品语义层（2026-11-18 新增，纯前端，排在 B6-a 前）**

- [x] B27 产品语义层（P0，2026-11-18 新增；不改后端契约）：把界面里的内部实现语言换成用户语言。范围：（1）错误语义层——`ApiError` 构造时把稳定错误码与常见校验消息映射为中文人话，原始 `code/message` 只保留在技术详情，44 处直接展示后端英文 message 的调用点随之消失。（2）业务页去内部化——移除知识库 ACL 版本、裸 `kb-id/doc-id/ver-id`；文档状态由 12 个流水线状态收敛为待处理/处理中/可检索/失败，阶段名与错误码移入「处理详情」，失败态给出下一步动作（如扫描件提示上传文字版或等待 OCR）。（3）术语表——投影→知识页/关系图谱，租户→组织，ACL→访问权限，能力集→权限范围，证据就绪→可检索，重新解析→重新处理，Chunk→内容片段，Chat/Embedding→对话/向量模型，移除引用融合分；zh-CN 与 en-US 同步。验收：业务界面不再出现 ACL/投影/租户/Chunk/融合分/英文错误码；文档四态可区分且失败有动作；错误提示为中文且保留可追溯 detail；`npm test`、`tsc -b`、`vite build` 通过；浏览器走查知识库、文档详情、设置、组织管理页面。不做：成员选择器、检索参数常用/高级分层、Ops/MCP 导航重组（P1）；不改后端错误码与接口。已完成（2026-11-18）：`ApiError` 增加 `detail` 保留原始 code/message，业务界面统一走 `errorMessages` 映射（未知后端消息不回显）；知识库列表/详情、设置、组织页移除 ACL 版本与裸 kb/doc/ver id，文档版本历史改用四态徽标，流水线阶段与错误码只留在「处理详情」；问答消息失败码（`insufficient_evidence`/`citation_rejected`/`model_error`/`timeout` 等）本地化为中文/英文文案，不再直出 errorCode/errorMessage；术语表 zh-CN/en-US 同步并新增 i18n 键一致性测试。验证：`npm test` 96/96、`npx tsc -b`、`vite build` 通过；真实页面走查知识库列表/详情、设置、正常与失败文档详情、组织管理，zh-CN 各页面与 en-US 知识库详情均无 ACL/投影/租户/Chunk/融合分/英文错误码/裸 id；失败扫描件展示“请上传文字版或等待 OCR”中文说明。残留（不阻塞验收）：组织管理“组织 ID”为带标签的显式字段，未移除。
- **明确不对齐（2026-11-18 WeKnora 核对）**：下载/导出独立入口（预览可代用，先定合规出口）、在线评测 UI（B17）、知识库复制/收藏/建议问题/自动打标，均在出现真实需求后再评估；Agent/技能/沙箱、IM、长期记忆、多向量库动物园等按既有“不做”清单处理。

**知识库问答入口（2026-11-18 新增，纯前端为主，排在 B6-a 之后）**

- [x] B28 知识库详情内嵌问答与问答页会话列表（P1，2026-11-18 登记；纯前端，不改问答后端契约）：知识库详情提供不挤占文档列表的问答入口，`/chat` 保留跨知识库会话总览。范围：（1）知识库详情右侧问答面板（2026-11-19 最终形态）——页头“问答”按钮打开固定 360px 的右侧面板，默认收起；面板内直接嵌入聊天框（消息流、输入区、引用与反馈与 `/chat` 一致），只使用当前知识库、当前用户本人的会话；无会话时显示空态与“新建会话”，新建会话固定 `knowledge_base_id` 且留在本页；面板右上角历史会话图标点击打开 Popover，按更新时间倒序列出本库会话，可切换或新建；≤1100px 自动改为抽屉；无 `chat` 能力不显示。（2）问答页恢复左侧会话列表——`/chat` 左侧按知识库分组的会话列表（复用 `SessionList`，保留虚拟滚动与新建入口），右侧展示会话详情；返回按钮回到会话所属知识库。（3）组件拆解——从 `ChatPage` 抽出 `ChatConversation`（消息流、发送、流式状态、引用、反馈），`/chat` 与知识库详情共用；`SessionList` 继续服务 `/chat`。（4）数据——前端按 `knowledgeBaseId` 过滤现有 `GET /sessions`（该接口已按 subject + 可读知识库收敛，无分页）；会话量成为问题后再单独评估 `knowledge_base_id` 过滤与游标分页，不在本项加后端参数。验收：知识库详情默认不占用文档列表宽度；面板内可新建并与本库会话问答，引用与反馈行为与 `/chat` 一致；历史 Popover 只出现本库本人会话且按更新时间倒序，切换后聊天框随之切换；`/chat` 左侧重新出现按知识库分组的会话列表，返回回到本库；跨库/他人/无权限会话不出现（权限负向）；≤1100px 面板改为抽屉且行为一致；`npm test`、`tsc -b`、`vite build` 通过；浏览器走查知识库详情与问答页。不做：会话删除/重命名/置顶/搜索、分享链接、问答页内嵌文档树、面板宽度拖拽与钉住状态持久化。

**关系投影规模化（2026-11-20 新增，P1；正确性/容量修复，不受功能冻结限制）**

- [x] B29 关系投影工作单元化与构建韧性：把“一次构建 = 整库串行抽取 + 单一超时”改为可续跑、可并发、按单元计时的批处理，支撑上百文件的知识库。**现状（2026-11-20 实测）**：`extractRelation` 一次加载知识库全部证据包（`internal/knowledgeprojection/relation_worker.go:149`），抽取器以 `maxRelationChunksPerCall=8` 串行调用模型（`internal/knowledgeprojection/relation/generator.go`）；「小学春游攻略」5 个版本共 986 个证据 chunk，换算 125 次调用，同窗口 wiki 调用约 7.3s/次，推算约 15 分钟，而该阶段被 `cfg.TaskTimeoutSeconds`（`DOCREADER_TASK_TIMEOUT_SECONDS=120`，`internal/app/application.go:368` → `relation_worker.go:83`）限制在 120 秒；两次构建（04:55 启用 `graph_enabled`、05:40 手动重建）各尝试 4 次后停在 `FAILED_RELATION: context deadline exceeded`，`graph_snapshots` 为 0 行，relation 缓存行数为 0，每次重试从头开始。按此密度 100 文件约 10k–20k chunk、1,250–2,500 次调用，串行 2.5–5 小时，单纯调大超时不可用。**方案**：（1）单元化——COLLECT 按“证据包 × 批次（建议 32–64 chunk，按 token 上限收敛）”生成工作单元清单，每个单元一个持久任务，复用现有 outbox/inbox 幂等、attempts 与 lease；EXTRACT 只推进未完成单元，FINALIZE 汇总单元产物执行 `MergeExtraction` 与 `persistSnapshot`；失败、取消或 worker 重启只影响该单元。（2）缓存粒度——relation 提取结果按单元落盘（现为整包），命中即跳过；source hash 与 finalize 语义不变。（3）超时——新增 `PROJECTION_UNIT_TIMEOUT_SECONDS`（默认 600s，独立于入库预算）只约束单个投影单元；`DOCREADER_TASK_TIMEOUT_SECONDS` 维持只约束入库与解析。（4）并发——单元级有限并发，复用 `WORKER_CONCURRENCY` 与 projection 队列权重，不引入包内并发；共享租户模型舱壁，必要时为投影单独限额，先保证 interactive 问答不被挤占。（5）可观察——运行详情暴露单元总数/完成/失败数与当前阶段，前端关系图谱页展示进度，不再只有“失败”。**范围外**：包内多路并发、跨包实体合并算法调整、快照 ID 稳定化与增量快照（单独评估）、D6 图查询分页、切块策略调整（影响检索，单独立项）。**验收**：986-chunk 库在 1800 秒内产出快照并通过 M7 来源校验；单单元失败只重跑该单元，已成功单元不重复调用模型（以缓存行或调用计数断言）；超时、取消与 worker 重启后续跑不从头开始，重复投递幂等；100 文件等价规模（合成或复制库）在约定预算内完成，构建期间 interactive 问答可用性不劣化；新增单元拆分、幂等、单元超时映射与 finalize 合并单测，SQLite 行为不变；`make test`、`make lint`、m1–m7、`m13-rls-acceptance` 与 M3/M7 图谱评估不回归；`.env.example`、`docs/configuration.md`、`docs/operations.md` 与 CHANGELOG 同步。**实施（2026-11-20）**：已落地迁移 0037（`projection_units` 子表 + `projection_runs` 计数列 + RLS/影子触发器）、`pipeline.MultiStage` 多事件扇出、单元任务与单元阶段状态、`relation.ExtractUnit` 与按批缓存（`artifact=extraction:<hash>`）、FINALIZE 只合并不调模型、只重跑失败单元的运维重试、`PROJECTION_UNIT_TIMEOUT_SECONDS`/`PROJECTION_UNIT_MAX_CHUNKS`、run 计数贯通契约/OpenAPI/前端进度列与轮询条件；投影任务耗尽重试时不再写入要求文档版本的 ingestion 死信表，改为日志跳过；单元失败期间 run 进入 `RETRY_RELATION`，只有队列重试预算耗尽才由 worker 终态钩子转 `FAILED_RELATION` 并释放 inbox，避免“仍在构建就显示失败”；运行操作栏新增“取消运行”（graph/wiki 各一个 cancel 路由，保留已完成单元并审计 `graph_cancel`/`wiki_cancel`），并修复失败 run 的重试按钮只匹配 `FAILED` 导致 `FAILED_RELATION` 不显示的问题。排查确认真实瓶颈是 `a.pdf` 被解析成 344 个 chunk、仅 8 种不同文本（43 倍重复）：单元构建前按包内 `content_hash` 去重，抽取调用按 `PROJECTION_RELATION_CHARS_PER_CALL`（默认 1500，最多 8 chunk）组批，避免数千字符单请求撞 60s 网关超时；同时修复模型返回证据块序号（`"1"`）未映射回 chunk ID、导致 FINALIZE 报 `unsourced_relations` 的缺陷（单元缓存键同步升到 v2 以失效旧 payload）。验证：`make test`（Go 全量 + 前端 114 项）、`make lint`、未缓存 `go test ./...` 均通过；新增单元切分、扇出幂等、最后单元唯一 FINALIZE、重试保留成功单元、合并、单元缓存单测。真实验收：「小学春游攻略」生成 34 个单元（11/9/5/5/4），4 并发执行，18 个成功并跨重试保留；其余 16 个受远程 relay 502/503 与 60s 超时影响，期间熔断打开，临时把 `WORKER_CONCURRENCY` 降到 1 后 5 分钟仅完成 2 个且均超时，环境已恢复。快照尚未产出，B29 待 provider 稳定窗口重试后再勾选。**验收（2026-11-20 收口）**：修复去重、字符预算与序号→chunk ID 映射后，新建 run `prj-f21057…` 23/23 单元成功、耗时 17m44s（<1800s），快照 `gs-fef83526…` 经审核为 ACTIVE：1454 实体 / 1167 关系 / 14 别名 / `droppedUnsourcedRelations=0`；来源校验覆盖 1,319 关系与 1,775 引用，无数字序号、空来源或非当前 chunk。m1–m7 回归全部通过（m1 `ACCEPTANCE_ENV_FILE=.env`，m2/m3/m5 远程/1024，m4 OIDC-off，m6/m7 local chat），临时重建的 `kb-dev` 已删除、覆盖文件已清理、api/worker 已恢复远程 chat 与 OIDC。m13-rls-acceptance 通过（48 张表、enforce 布局、严格策略演练）；M3/M7 图谱评估已完成——M3 49/49 用例、0 排除、gates passed（documentHitRate 0.8889，其余硬门禁 1.0）；M7 多跳 graph 100% vs strict RAG 80%（4 次 graph-only rescue，hop exact 100%，负向 100%，distractor 误报 0/2）。剩余未跑：100 文件等价规模；因此 B29 仍保持未勾选。**100 文件等价规模（2026-11-20）**：合成 100 文档 / 10,000 chunk / 400 单元，local-extractive、4 并发，构建 **9.2s**（预算 900s），400/400 单元成功，快照 10,100 实体 / 10,000 关系 / 0 条缺来源，审核重校验通过；构建期间检索 0 失败、P50 23.5ms / P95 32.6ms（基线 P50 32.9ms / P95 78.8ms）。该测试暴露并修复了 FINALIZE 单条 INSERT 超过 PostgreSQL 65535 参数上限的问题：快照实体/别名/关系/来源改为 500 行/批写入。B29 已勾选。

**上传并发、批量与断点续传（2026-11-20 新增，P1；容量/体验修复，不受功能冻结限制）**

- [x] B30 上传并发、批量与断点续传：让几十人同时向同一知识库上传大文件时，传输可断点续传、服务端内存有界、并发可预期。**现状（2026-11-20 核查）**：上传为单次 multipart POST，路由把整个文件 `io.ReadAll` 进内存（`internal/httpapi/documents.go:21-36`），上限 `DOCREADER_MAX_FILE_MB=100`；存储端口只接受 `[]byte` 并整包 `PutObject`（`internal/platform/storage/s3.go:67`），对象写入在数据库事务之外（`internal/ingestion/service.go:330`），元数据事务持租户级 `pg_advisory_xact_lock(hashtext(tenant_id))` 串行（`service.go:163-171, 343-401`），开启配额时两条聚合查询在锁内；前端为单文件选择 + `fetch`，无批量选择、无进度、无重试、无续传（`web/src/api/client.ts:88-98`）；API `ReadTimeout` 固定 5 分钟（`cmd/api/main.go:75`），慢网大文件必然中断且从零重传；每租户限流 600 req/min 为单进程固定窗口（B1 已知项）。结果是并发内存峰值约为“同时上传数 × 文件大小”，且没有上传并发闸门；同文档并发替换已由租户锁与 B6-g 版本栅栏串行，不在本项范围。**方案**：（1）直传会话——新增 `POST /knowledge-bases/:id/uploads` 创建上传会话（文件名/大小/类型/目录），服务端完成权限校验、配额预占与会话持久化，返回 `upload_id`、分片大小与预签名 URL；浏览器按分片直传对象存储，可查询已上传分片并在断线后只补缺失分片；`POST /uploads/:id/complete` 校验大小与分片清单后登记文档与版本并入队解析，`DELETE /uploads/:id` 中止并回收分片；会话有 TTL，过期由维护任务清理。会话记录 transport（direct/proxy），两种传输共用同一分片编号、会话状态与 complete 校验，保证续传体验一致。（2）兼容小文件——保留现有单次上传端点作为脚本/小文件路径，内部复用同一会话与登记逻辑，避免两套写路径。（3）部署可达性——新增浏览器可达的 `S3_PUBLIC_ENDPOINT` 用于签名，配置且浏览器可达时走 direct；未配置时（对象存储仅内网、反代不暴露、离线部署）走 proxy 分片代理：浏览器把分片 `PUT /uploads/:id/parts/:n`，API 流式转发为 multipart UploadPart，同样可查询已上传分片、断线只补缺失分片，因此不存在“无续传”的部署形态；proxy 不需要桶 CORS。分片协议是契约不变量，direct/proxy 只是传输适配器，不做会话中途切换。（4）并发与配额——限制每租户/每知识库的活跃会话数；配额在建会话时预占、complete 时结算、abort 或过期时释放；数据库事务只在 complete/abort 的短事务内加锁；proxy 分片受每会话 1 个在传、每租户 2–4 个与全局信号量约束，超限返回 429，保护 interactive 问答。（5）前端——上传队列串行或小并发、进度条、取消、失败重试，刷新后可从会话恢复未完成上传。（6）批量上传——一次多选 N 个文件进入同一上传队列（批次仅用于 UI 汇总，不新增服务端批量事务端点）；队列按活跃会话上限逐个创建会话并分片直传，每个文件独立进度、取消、重试与失败原因，单个失败不阻塞其余文件；批次汇总展示成功/失败/待续传数量，刷新后按会话恢复未完成项；批量同样受活跃会话数、限流与配额约束，超限文件留在“待开始”而非直接失败。**范围外**：自研分片协议与全客户端 SDK 覆盖（先 Web，CLI/MCP 沿用兼容端点）、跨文档秒传与全局内容去重、每知识库写锁、多副本统一限流（B1）、连接器同步的传输层续传（已有 cursor）、服务端批量事务端点与跨文件原子提交（批量由前端队列编排）。**验收**：20 并发 × 100MB 等价负载下 API 内存峰值不随并发线性增长且不 OOM；断网或关闭页面后同一会话续传只补缺失分片，已上传分片不重传；慢网大文件可完成：direct 不经 API，proxy 按分片计时（`HTTP_READ_TIMEOUT_SECONDS` 可配，默认 900s），失败只重传该片；一次多选 N 个文件能全部进入队列，单文件失败或取消不影响其余文件，失败项可单独重试，批次成功/失败/待续传计数正确；批量超过活跃会话上限时文件排队等待而非报错，刷新后未完成项按会话恢复；direct 与 proxy 两种 transport 都验证 20 并发 × 100MB 内存有界、问答延迟不劣化，proxy 另断言分片并发闸门与 429；无 `write` 权限不能建会话，跨租户或伪造 `upload_id`/对象键返回 404/403，预签名 URL 不能用于其他对象，complete/abort 幂等；未完成或已中止的会话不产生文档、不触发解析，完成后只入队一次；超配额在预占或结算阶段被拒且无孤儿对象，过期会话与分片可被清理；现有小文件上传与重解析路径行为不变；OpenAPI 与 `web/src/api/generated.ts` 同步；m1–m7、`m13-rls-acceptance`、前端测试与构建通过；`.env.example`、`docs/configuration.md`、`docs/operations.md` 与 CHANGELOG 同步。

**金融/医疗合规补强（2026-11-21 新增，P1；客户安全评审触发）**

- [ ] B31 国密与信创适配（P1，金融/政企客户触发，2026-11-21 登记）：在现有标准加密路径之外增加可切换的国密 profile，并为国产化环境提供可验证的部署基线。范围：（1）加密敏捷层——抽象摘要/签名/对称加密/密钥封装端口，默认 `standard` 行为不变；`sm` profile 提供 SM2/SM3/SM4，用于审计摘要链、敏感配置/凭据封装与对象存储服务端加密；会话令牌签名保留现有算法，若客户要求 SM2 令牌另立子项。（2）传输——网关/反向代理国密 TLS（GM/T 0024）部署文档与握手验证；应用不内置国密 TLS 栈，避免与客户网关重复。（3）信创基线——至少一个国产 OS/CPU 组合（麒麟/统信 + 鲲鹏/飞腾/海光之一）完成 api/worker/web/docreader 的镜像构建与 quickstart 走查；评估 PostgreSQL 兼容库（openGauss/Kingbase 等）的迁移与 RLS 差异，给出支持矩阵而非承诺全矩阵。（4）合规证据——等保三级/密评差距评估、密钥生命周期与轮换说明。验收：SM2/SM3/SM4 标准向量测试通过；`standard` profile 下 m1–m7、M3 评估与现有测试全部不回归；`sm` profile 下审计摘要、凭据封装与对象加密不使用明文/标准算法；国产 OS/CPU 组合完成上传→解析→检索→问答；国密 TLS 握手与证书链验证通过；密钥不出现在日志、配置回显与导出中；差距评估报告列出未满足项与补救计划；OpenAPI/生成类型无漂移。不做：全量国产数据库/中间件矩阵、密码机/HSM 现场集成（客户现场子项）、国密改造行业业务语义。
- [ ] B32 法律保留与 eDiscovery（P1，金融/医疗合规触发，2026-11-21 登记）：让“到期删除”和“涉诉不得删”可以并存，并能向审计/法务交付可验证的数据包。范围：（1）保留策略——保留 `legal_holds`（租户/知识库/文档/版本范围，案件号、事由、保管人、发起人、起止时间、状态），保留期内阻止软删除清理、保留期过期清理与对象存储删除；删除/清理尝试返回明确冲突并写审计。（2）解除——仅授权角色可解除，记录解除人、事由与时间；可选双人复核，客户要求时开启。（3）eDiscovery 导出——按案件/保管人/时间/文档范围导出 JSONL 元数据、原始文件、解析文本、版本链、引用与相关审计事件，附带 SHA-256 清单与导出范围声明；导出任务异步、范围受限、链接短期有效。（4）保留策略配置——租户/知识库级保留天数与“到期删除/仅保留元数据”策略，优先复用现有删除与保留实现。验收：保留命中的文档无法被 API 删除、保留任务清理或对象删除，冲突码稳定且审计可查；解除后原保留策略恢复执行；跨租户/越权导出为零；导出清单逐文件校验一致；导出不包含未授权文档；m1–m7 与 m3 引用指标不回归；OpenAPI 与前端生成类型同步。不做：完整法务审阅工作流、原生格式转换、外部 eDiscovery 平台对接。
- [ ] B33 访问复核与权限导出（P1，金融/医疗合规触发，2026-11-21 登记）：把“谁在什么时候拥有什么权限”变成可定期复核、可导出、可撤销的合规流程。范围：（1）复核活动——按租户/知识库创建周期性复核（周期、范围、复核人、截止时间），快照成员角色、知识库成员、API Key 及其 capabilities/知识库范围与过期时间；复核人逐项确认、撤销或标记例外（必须填写原因与到期日）。（2）失效发现——识别长期未登录用户、长期未使用 Key、无 owner 知识库、仅剩单一 owner、超出岗位需要的管理员/成员角色，生成待复核清单而非自动撤权。（3）导出与审计——按租户导出 CSV/JSON 权限快照与复核结果，字段不含密钥明文；复核、撤销、例外全部写审计；撤销即时 bump 授权 revision 并撤销目标会话/Key。（4）界面——租户管理页新增复核活动、待办与历史结果；API Key 列表展示最近使用时间与范围。验收：复核活动可创建/分配/完成；撤销后下一次请求即失效，不需要等待 TTL；导出仅含本租户数据，跨租户零泄漏；API Key 范围与过期时间完整呈现且无明文；例外必须有原因与到期日；越权创建/审批/导出负向测试通过；m1–m7 与现有审计查询不回归；OpenAPI 与前端生成类型同步。依赖 B3-B1/B3-B2 与现有 authz/audit。不做：完整 IGA/角色挖掘、自动岗位角色推荐、跨租户集团级复核。

**大表格、表格感知解析与流式传输（2026-11-21 新增，P1；金融/制造数据接入，正确性/容量修复，不受功能冻结限制）**

- [x] B34 大表格、表格感知解析与流式传输：让 100MB 级多表 Excel 与百万行 CSV 在内存有界、时间可预期、证据可检索的前提下入库，而不是被压缩防护一概拒绝。**现状（2026-11-21 实测）**：xlsx 解析用 `ElementTree.fromstring` 整表载入（`services/docreader/main.py:341,389`），写死 `MAX_ARCHIVE_BYTES=256MiB`、`MAX_PART_BYTES=32MiB`、`MAX_ARCHIVE_ENTRIES=2048`、压缩比 1000、`MAX_XLSX_SHEETS=64`、`MAX_XLSX_ROWS=5000`、列 128、`MAX_TOTAL_BLOCKS=20000`、`DOCREADER_TASK_TIMEOUT_SECONDS=120`；行文本是“A: 值 | B: 值”，表头不单独识别，后续行块不带列名。解析传输同样是整包的：worker 先 `objects.Get` 把文件读进内存（`internal/ingestion/worker.go:205`），再通过 unary gRPC 一次性发送（`internal/platform/docreader/client.go:28`），而 docreader 的 `grpc.max_receive_message_length` 只有 128MiB（`services/docreader/main.py:800`），本机 150MiB 上传上限会在解析入口先被 gRPC 拒绝，且 worker 与 docreader 各持一份文件。owner 的 `数据测试_120MB.xlsx` 实测：zip 119MB、73 个条目、解压后 1.79GB、最大单表 XML 27.5MB，在读取前被 `MAX_ARCHIVE_BYTES` 判为 `document_too_complex`；系统没有 CSV 格式（`internal/contracts/formats/formats.go` 只含 pdf/docx/xlsx/pptx/html/markdown/txt）。金融/制造场景这类“多 sheet、宽表、重复样式”导出是常态，单纯放大 zip 上限会转为超时/OOM，且行级文本向量检索会丢表头语义。**方案**：（1）流式 xlsx——按 sheet 用 `iterparse` 逐行解析，达到行/单元格/字符预算即停止并输出 `[truncated]` 标记；区分“炸弹型”（条目数、单部件、压缩比、实际读取字节超硬上限 → 明确拒绝）与“规模型”（行数/表数超软上限 → 截断并记录统计）。（2）CSV 格式——formats 注册 `.csv`（text/csv 与兼容 text/plain），docreader 用标准库流式解析，编码 UTF-8 BOM → GB18030 回退，逗号/制表符嗅探，表头识别与过滤空行；上传 UI 接受 CSV 并提示大表格行为。（3）表格感知块——新 block kind `table`：规范化表头（去重、空列用列字母）、数值/日期类型识别、按行窗口（默认 200 行）切块；每个 chunk 重复表头并把 sheet、列名、行范围写入 heading/source path；表格块走独立 chunker，避免通用窗口把表头切掉。（4）可配置预算——`DOCREADER_MAX_ARCHIVE_BYTES`、`MAX_PART_BYTES`、`MAX_READ_BYTES`、`MAX_TABLE_ROWS_PER_SHEET`、`MAX_TABLE_ROWS`、`TABLE_WINDOW_ROWS`、`MAX_TABLE_BLOCKS`、`DOCREADER_TASK_TIMEOUT_SECONDS` 改为 env；保留压缩比/条目数硬防护；`PARSER_VERSION` 升级，旧文档需重解析才获得表格行为。（5）可观察与 UX——解析结果记录 sheet 数、行数、截断原因，文档详情/失败文案可操作（“已索引前 N 行，共 M 行”“工作簿过大，请按表拆分或改传 CSV”），不再只给 `document_too_complex`。（6）流式传输——proto 新增 client-streaming `ParseDocumentStream`（首帧元数据：schema/version/filename/mime，后续为 content chunk，建议 1–4MiB），保留 unary 端点兼容测试；worker 解析改用 `objects.Open` 按块转发，不再 `objects.Get` 整包读入，也不再受单条 gRPC 128MiB 消息上限约束（流式帧上限单独配置）；docreader 把流写入只读容器内的限额 tmpfs spool（`DOCREADER_SPOOL_MB`，默认建议 384MiB，按 `DOCREADER_MAX_FILE_MB` 校验总字节；tmpfs 计入容器内存，需设全局字节配额与并发信号量，同一时刻最多 2 个落盘解析，其余排队或明确拒绝），解析器从可 seek 的临时文件读取（zip/PdfReader 需要随机访问），请求结束立即删除；并发解析共享 spool 配额，超额返回明确错误；客户端中断/超时由服务端清理 spool，worker 重试幂等。流式传输与流式解析解耦：CSV 可直接从流解析，OOXML/PDF 先落 spool 再流式解析。**范围外**：公式求值（沿用缓存值）、图表/图片、透视与聚合查询引擎、跨 sheet 关联、宏与旧版 `.xls/.ppt`、OCR、数据库/对象存储连接器（B7b）、表格问答的结构化 SQL 生成、解析任务的跨重试断点续传、docreader 直连对象存储拉取、解析结果流式回传。图片与扫描内容（OCR、扫描页、混合 PDF 部分页语义、Office 内嵌图片/图表/文本框/备注、图片版 PPT、媒体感知预算）统一由 B7a 文档解析广度承接；B34 不改变图片内容的入库语义。**验收**：`数据测试_120MB.xlsx`（119MB/73 表/1.79GB 解压）在约定预算（建议 ≤180s、容器内存 <2GB）内完成并产出表格块与截断标记，或给出明确的规模超限错误而非模糊 too_complex；100MB/100 万行 CSV 与 GB18030 样例可解析，每个 chunk 保留表头；同表行值查询能召回带列名/表头的证据；压缩炸弹仍被拒绝；worker 解析 150MiB 文件时 RSS 不出现“worker 一份 + docreader 一份”的双份峰值，单条 gRPC 消息不再限制文件大小；spool 超额、客户端中断与并发解析后无残留临时文件，spool 内存占用计入容器 2GB 限制且并发闸门生效，unary 兼容端点回归通过；解析期间内存不随行线性增长，失败/取消可回收；`PARSER_VERSION` 升级后旧版本重解析通过；m1–m7、m13、B30 验收与前端测试不回归；`.env.example`、`docs/operations.md`、CHANGELOG 同步。**实施**：已落地 P0–P3 主体——proto 新增 client-streaming `ParseDocumentStream` 与表格统计字段；worker 改用 `objects.Open` 分帧发送、解析独立超时；docreader 流式接收写 `/spool` tmpfs（384MiB、并发 2）并统一 unary/stream 解析源；xlsx 改 `iterparse` 逐行解析、CSV（UTF-8/GB18030、分隔符嗅探）、表头规范化与 `kind=table` 行窗口块、截断标记；formats 注册 csv；normalize 对 table 保留换行、`SplitTable` 每个 chunk 重复表头。真实 119MB 样例（124,064,452 字节）在本地 embedding 下完成 `EVIDENCE_READY`，table chunk 保留表头，预览统计为 truncated=true、totalRows=135009、indexedRows=135000、totalSheets=65、indexedSheets=9；1M 行 CSV（73MB）完成 `EVIDENCE_READY`，totalRows=500000、truncated=true；GB18030 CSV 正确解析。**验收（2026-11-21 收口）**：`scripts/b34_acceptance.sh` 通过（CSV 表头、119MB 大文件到 EVIDENCE_READY、zip bomb 返回 document_too_complex、spool 无残留）；m1–m7、m13 与 B30 acceptance 在隔离项目全部通过；全量 Go 测试、OpenAPI 检查、前端 122 项测试与构建通过；`.env.example`、`docs/operations.md`、CHANGELOG 已同步。可观察性已补：docreader `parse_complete` 日志与 worker `document_parsed` 日志（blocks/rows/sheets/truncated/elapsed），文档页展示解析统计。补充 150MB（150,000,000 字节，>128MiB）CSV 流式解析验证：`PARSED` 成功，worker 内存峰值 37MiB，未出现双份文件峰值。

**投影批次一致性与增量同步（2026-11-21 新增，P1；批上传与增删一致性修复，不受功能冻结限制）**

- [x] B35 投影批次一致性与增量同步：让批量上传、文件替换和删除在“非实时、批次化最终一致”的模型下可靠同步到知识页与图谱，避免逐文件触发中间 run、旧快照被审核发布、删除内容继续可查。**现状（2026-11-21 核查）**：每个证据包发布即调用 `TriggerWiki`/`TriggerRelation`（`internal/ingestion/worker.go:664`），服务端按知识库/投影类型只保留一个活跃 run，后续触发只更新 expected hash 后返回（`internal/knowledgeprojection/service_run.go:25,468`）；run 在 COLLECT 时读取当时的证据包快照，完成后的新变更靠 worker 每 `RECONCILE_INTERVAL_SECONDS=60` 的 `ScheduleMissing` 兜底追赶（`internal/config/config.go:227`、`cmd/worker/main.go:183`）。因此批上传会产生“部分数据集”的中间 run 与图谱 `PENDING_REVIEW` 快照，旧 run 仍可完成并可能被审核；文档删除/版本替换没有立即失效投影（`InvalidateKnowledgeBase` 目前仅用于 ACL/配置变化，`service_run.go:347`），只依赖 60 秒巡检与 hash 差异。B29 已把关系抽取做成按证据包单元并缓存，`FINALIZE` 只合并不调模型，为“重建但复用缓存”提供了基础；`KNOWLEDGE_PARTIAL` 已能挡住 wiki/graph 能力（`internal/knowledgeprojection/join.go:19`）。**方案**：（1）变更日志与 epoch——证据新增/更新/删除在同一事务写 `projection_changes`（kind、package/version、content hash、epoch/seq、applied_at），`projection_state` 增加 `target_epoch` 与每类 `applied_epoch`；删除 tombstone 保留到对应 epoch 被应用。（2）批次窗口——同一知识库最后一次证据变化后静默 N 秒（默认 60s，可配）再创建投影 run，另设最大等待上限（默认 30 分钟）防止持续写入饿死；B30 批次结束信号可作为可选加速，不作为依赖；保留手动“立即整理”。（3）epoch 化 run——run 记录 `base_epoch/target_epoch`；完成时 target_epoch 已落后 → 标记 `SUPERSEDED`，wiki generation 不切换、图谱快照不可审核/不可激活，回到静默窗口追赶；只有 epoch 匹配才允许发布。run 执行期间新增文件只推进 epoch，不取消当前 run（完成后标记 SUPERSEDED，单元缓存保留供追赶复用）；删除或 ACL 变化立即取消活跃 run 并失效，不等 run 完成。（4）立即失效——文档删除/替换在 API 事务内按 `wiki_page_sources` / `graph_relation_sources` 反查受影响对象，立刻把页面与图谱快照标 stale 并写删除变更；证据检索立即排除；重建可延迟但旧内容不可查。（5）缓存复用——未变化证据包直接命中 B29 单元缓存与 wiki 生成缓存，只对变化包调用模型；批次 run 的 FINALIZE 从当前包集合重建，不做快照级“减边/删实体”手术。（6）可观察与 UX——知识库显示“待同步文件数/变更 epoch/上次同步时间/基于旧数据”，图谱审核页拒绝过期 epoch；新增/更新导致的 `KNOWLEDGE_PARTIAL` 仍可读上一完整 generation/快照但必须带 stale 标记，删除/ACL 导致的 partial 直接不可用。（7）Wiki 整库 generation 原子切换——新增 `wiki_generations`（每 KB generation_no、状态 BUILDING/REVIEW/READY/ACTIVE/SUPERSEDED、base_generation、run、target_epoch、source_hash）与 generation→page version 映射；批次 run 在 generation 内生成页面版本，未变化页沿用旧版本（carried forward）；逐页审核保留，但只有 generation READY 且 target_epoch 仍为当前时才用一次 CAS 切换 `projection_state.active_wiki_generation`，读路径只解析 ACTIVE generation，因此读者要么看到旧整库、要么看到新整库，不会混读；被拒绝的页按策略沿用上一 ACTIVE 版本并在 generation 中显式标记 exception；支持回滚到上一 generation（审计）；首版迁移从当前已发布页面建 generation 0 并原子设置，不改变可见内容。（8）读侧可用性——新增/更新期间继续提供上一 ACTIVE 完整 wiki generation 与 ACTIVE 图谱快照，响应显式返回 `asOfEpoch`、`activeEpoch`、`staleReason`（数据待更新），不返回部分数据集、也不混读新旧 generation；删除或 ACL 变化则立即把 ACTIVE generation/快照标 stale 并挡住 wiki/graph 能力，直到新 epoch 发布；Evidence RAG 始终按当前证据实时读取。能力门禁按变更类型区分：add/update 允许旧完整快照（只读且带 stale 标记），delete/ACL 拒绝。**范围外**：实时/流式投影、逐文件立即重建、快照级增量合并（基线+delta+compaction，待成本或延迟成为瓶颈后单独立项）、跨知识库同步、人工审核自动化。**验收**：20 文件批上传在静默窗口后最多产生 1 次批次 run + 1 次追赶，不出现逐文件 run；批上传读者不会混读新旧页面，generation 切换原子；新增发生在 run 中时旧 run 不发布且单元缓存可复用；删除/ACL 变化立即取消活跃 run 与 generation；generation 审核并发激活只有一个成功，被拒页按 carried-forward 策略明确展示，generation 回滚审计通过；删除后 1 秒内 wiki/graph 能力不可用且证据检索排除，重建完成后恢复；run 执行期间新增/删除时旧 run 不得发布，新 epoch 自动追赶且重复投递幂等；未变化证据包的抽取/生成调用数为 0（缓存命中断言）；崩溃与 worker 重启后 tombstone 与 applied_epoch 可恢复；`新增期间只提供上一完整 generation/快照且显式带 `asOfEpoch/staleReason`，不返回部分集合或混读新旧页面；删除/ACL 后 1 秒内不返回旧页面/旧图谱；m1–m7、m13、B30/B34 验收与前端测试不回归；`.env.example`、`docs/operations.md`、CHANGELOG 同步。**实施**：已完成（2026-11-21，m1–m7 全绿）。

- [x] B36 大表索引策略与部分向量化（Table Asset & Selective Indexing）：把“整表向量化”从默认行为改为显式深度索引，默认只用表级摘要/列结构/样本行做语义索引，原始行保留全文与结构化检索，让 10 万行级表格在有限 TPM 下可入库、可解释、可引用。**现状（2026-11-21 实测）**：120MB xlsx 解析为 5002 个 table chunk、3931 万字符（平均 7861）；按 20 条/批约 251 次 embedding 请求，阿里云部署返回 429 `Allocated quota exceeded`，官方定义该错误为 TPS/TPM 限流而非余额不足；当前重试 3 次、退避上限 2s，随后被 120s 任务超时记为 `context deadline exceeded`；单条最小请求实测 200，确认额度与 key 正常。该表全量向量化约 2000–2600 万 tokens，按 582 TPM 需数万分钟，产品上不可行。**产品决策**：默认不整表向量化；向量化“可检索表示”，原文用于展示与引用，原始行进入关键字/结构化通道。**索引模式**：（1）标准（默认）——表名/sheet/表头/列说明/行数与统计摘要/每表 20–50 行样本/行组摘要进入 embedding，全部已解析行保留为 `table` block 供关键字检索，目标是“找得到这张表、知道它讲什么”；（2）深度（显式）——全部行向量化，展示预估 tokens、按 TPM 安全水位的预计耗时与配额影响，需确认，可取消、断点续跑、失败重试；（3）仅全文——超过 5 万行或宽表默认不 embedding，只做表资产与关键字，用户可切换。**表资产**：解析阶段产出 `table_assets` 元数据（sheet、表头行、列名/类型/单位、行数、统计摘要、样本、数据区域），供预览与后续筛选/聚合/Text-to-SQL；不新增主状态，复用现有生命周期并增加覆盖字段 `indexMode=standard|deep|lexical`、`vectorRows/vectorSheets/totalRows/totalSheets`、`vectorTokens/estimatedTokens/estimatedMinutes`、`partial`。**UI**：上传解析后显示表资产摘要与三种模式，默认标准；切深度时实时显示预估 tokens/分钟，预计超过 `TABLE_DEEP_INDEX_MAX_MINUTES`（默认 60）或 TPM 不足时禁用并提示提额/换供应商；文档页新增“索引覆盖”卡片（模式、覆盖行/表、最近向量索引时间、重选列/切标准/深度索引全部、进度与取消）；知识库设置提供默认模式与每文档 tokens 预算；`embedding_rate_limited` 显示“供应方限流，已暂停，可稍后继续”，不再等同于解析失败。**配额与耗时**：按 token 预算与条数双限制组批（`EMBEDDING_BATCH_MAX_TOKENS`，默认取模型上限 80%）；主动配速 `EMBEDDING_TPM_BUDGET`（0 不限，建议部署 TPM 的 70%），429 读取 `Retry-After` 退避；embedding 阶段独立超时 `EMBEDDING_STAGE_TIMEOUT_SECONDS`（默认 1800），不再受 120s 解析任务超时；预估 `tokens ≈ 中文字符/1.5`、`minutes ≈ tokens/(TPM×0.7)`。**检索行为**：表级摘要向量召回文档/表，关键字命中具体行，引用展示表名、sheet、行范围与原始单元格；筛选/聚合类问题优先结构化路径（P1），P0 不做 Text-to-SQL。**范围外**：OCR/图片（B7a）、实时同步（B35）、默认全表向量化、跨库表关联、写操作 SQL。**实施**：已完成（2026-11-21，m1–m7/B34 回归通过）。P0 表资产+覆盖字段+三模式+token 组批+TPM 配速+Retry-After+独立超时+429 语义+UI 文案；P1 列选择与角色、表级检索融合、精确行范围引用；P2 结构化筛选/聚合与 Text-to-SQL（单独评审）。**验收**：120MB 样表默认标准模式在 582 TPM 下完成入库（不全量 embedding），文档显示覆盖与“全部行可关键字检索”；深度索引在 582 TPM 下被禁用并解释原因；模拟 429+`Retry-After` 时 worker 暂停后继续并最终成功，失败码为 `embedding_rate_limited`；5000 行级表深度索引按预估完成且可取消/续跑；token 组批不超上限；覆盖数字与 DB 一致；m1–m7、m13、B30/B34 回归与前端测试通过；`.env.example`、`docs/operations.md`、CHANGELOG 同步。

- [x] B37 表格问答与检索质量评估（B36-P4）：把 B36 的确定性表格筛选/TopN 扩展成可路由的表格问答，并用问题类型指标验证“摘要索引 vs 深度索引”的实际收益。**范围**：（1）问题路由——按查找类/聚合类/解释类分类，分别走列式副本关键词候选+应用内打分、结构化聚合/TopN、表摘要向量召回；规则优先，规则不命中时才允许模型分类。（2）只读 Text-to-SQL——仅对聚合/TopN 类问题生成 SELECT，白名单表/列、参数化、行数与超时上限、禁止写操作与多语句，执行前展示 SQL 与影响行数，审计每次查询；不安全或低置信度时回退到确定性过滤并提示。（3）评估集——按三类问题各准备真实问题集，统计 hit@k、引用行正确率、答案可追溯率、tokens、延迟、用户反馈；在同一批表上对比 standard 与 deep，输出差值报告而不是凭感觉调默认值。（4）UI——知识库/文档页表格问答入口、SQL 预览与取消、行级引用。**范围外**：写操作 SQL、跨知识库 JOIN、OCR/图片（B7a）、自动修改索引模式。**验收**：三类问题各自有样本量与指标；不安全 SQL 与越权列被拒绝并记录；standard vs deep 的命中率/成本差有报告；m1–m7、B30、B34、B36 回归通过。**实施（2026-11-25）**：规则路由、只读 Text-to-SQL（结构化计划编译 SELECT、白名单/参数绑定/行数与超时护栏、预览/执行/回退审计）、三类评估集与 standard/deep 报告、文档页表格问答抽屉均已完成；m1–m7、B30/B34/B36/B38 回归通过，详见 2026-11-25 状态记录。
- [x] B38 多 sheet 解析预算、三档容量策略与按 sheet 索引（B36-follow-up）：解决 120MB 多表 Excel“全局 block 预算被前几个 sheet 耗尽、后续 sheet 未解析却显示为已覆盖”的问题；不要求用户手工拆分文件。**现状（2026-11-21 实测）**：`services/docreader/main.py` 的 table block 预算按整个工作簿的 `MAX_TOTAL_BLOCKS=5000` 计数，120MB/65 sheet 文件只解析到第 9 个 sheet（旧统计 135,009 行中索引 135,000 行、9/65 sheet；B38 实测该文件共 975,065 行），其余 sheet 未进入 `table_assets`；B36 的文档级 `index_mode` 按全工作簿聚合行数判定，一个超大 sheet 会让所有 sheet 走 `lexical`，且表格 chunk 仍是 200 行窗口（平均 7,861 字符），与 WeKnora/RAGFlow/Dify/MaxKB 的“按 sheet、按行/小行组”做法不一致。**方案**：（1）per-sheet 解析预算——docreader 对每个 sheet 独立计数 blocks/rows/cells/chars，sheet 内超限写显式 `[truncated: sheet ...]` 标记并返回 per-sheet 统计；全局上限保留为进程安全阀，不再作为主要配额。（2）sheet 级表资产与状态——`table_assets` 增加 `parse_status/truncated/total_rows/indexed_rows/header_row`，文档版本增加 `parsed_sheets/total_sheets`、`parsed_rows/total_rows`、`vector_sheets/vector_rows`；parse coverage 与 vector coverage 分开返回和展示。（3）按 sheet 索引模式——沿用 B36 的 deep/standard/lexical，但按 sheet 独立判定与可覆盖；默认小 sheet deep、中等 standard、大/宽 sheet lexical；不再一个工作簿一刀切。（4）行组切块——表格原始行改为 10–50 行的小行组（可配 `TABLE_ROW_WINDOW_ROWS`），重复表头；不再使用 8k 字符大窗口；standard 摘要索引 + 原始行 keyword-only 的 B36 语义不变。（5）可选显式拆分——提供“按 sheet 生成子文档”的显式选项，保留 parent 关联、共享配额与跨 sheet 查询映射；不作为默认流程，也不要求用户手工拆文件。**范围外**：OCR/图片与 Office 内嵌媒体（B7a）、自然语言聚合/Text-to-SQL（B37）、跨知识库关联、默认自动拆文件。**验收**：120MB/65 sheet 样表在默认流程下每张 sheet 都被处理或明确标记截断，文档页显示 `parsed/total` 与 `vector/total` 两套覆盖；不出现“前 9 张表吃掉全部预算”；单 sheet 超限只影响该 sheet；小/中/大 sheet 分别得到 deep/standard/lexical；表格行组不超过配置行数且每个 chunk 带表头；按 sheet 查询/筛选结果正确；m1–m7、B30、B34、B36 与前端/覆盖率门禁通过；`.env.example`、`docs/operations.md`、CHANGELOG 同步。**实施（2026-11-21）**：P0–P3/P5 完成，P4 可选子集未启动。proto 增加 `SheetMeta`/`storage_mode`；docreader 按 sheet 独立预算、目录/表头/声明行数/解析行数/截断状态，默认 50 行组，全局 block 上限改为安全阀；迁移 0042 增加 `document_versions.storage_mode/parse_status/parse_truncated/parsed_sheets/parsed_rows/keyword_rows/coverage_known` 与 `table_assets.storage_mode/parse_status/truncated/total_rows/parsed_rows/header_row`；worker 按 sheet 目录建资产、A 档全量写 `table_rows`、B/C 只入摘要/样本，按 sheet 选 deep/standard/lexical，标准模式每 sheet 只生成一个摘要向量；`/tables/query` 对 B/C 返回 `table_rows_not_indexed`；文档页分开展示解析/语义覆盖与 sheet 明细，检索答案注入 coverage 警告并区分 table_summary/row。真实 120MB/65-sheet 样例：65/65 sheet 处理，storage=sampled，解析 197,600/975,065 行，向量行 2,860、248,684 tokens（不再出现 9/65、9/9 或 25M token 膨胀）；`scripts/b38_acceptance.sh` 通过，B34/B36 回归通过。P4 的按列/范围选子集与外部查询执行仍待后续。

- [ ] B38-P4a 按列/范围选子集入 RAG（2026-11-26 登记；**按需启动**）：让 B 档（20 万–500 万行）在不全量入库的前提下，由用户显式选择 sheet/列/行范围形成有界子集进入 keyword/语义检索；B39 列式副本仍保留全量 Parquet 供授权精确查询，C 档默认仅元数据。**触发**：出现真实 B 档大表且需要明细检索，owner 确认存储/token 预算；无真实数据不启动。**方案**：（1）selection manifest——`sheets`、`columns`、`rowRanges`、`maxRows`、`maxTokens`，随重解析/文档索引设置提交；（2）docreader 按 selection 流式过滤，未选列不产生 block，不整表载入；（3）worker 只把选中范围写入 keyword/语义索引，未选内容保留摘要与样本；B39 tablehouse 全量列式副本不变，精确明细仍由 `/tables/sql` 按权限查询；版本/资产记录 `selectionHash` 与 `coverageKind=subset`，selection 变化生成新版本并纳入 reparse 幂等键（沿用 index-mode+来源版本的变体做法）；（4）RAG 检索与 `/tables/ask` 默认只暴露选中范围，未选列/行返回 `table_range_not_selected`；全量 `/tables/sql` 不受 selection 限制但受 ACL/白名单约束；（5）文档页「索引覆盖」增加“选择列/范围”，展示预估行数/token 与“子集”覆盖，可清除 selection 后重新解析；（6）答案/coverage manifest 必须标注子集，不得声称全量。**验收**：B 档样表仅选中列/范围进入 RAG、可检索可引用；未选列在 RAG 查询返回稳定错误码；selection 变更只产生一个新版本且重复请求幂等；行数与 token 不超预算；UI 显示子集覆盖且移动端无溢出；m1–m7、B30/B34/B36/B38、前端/E2E 与 OpenAPI/codegen 不回归。**范围外**：外部查询、跨 sheet 关联、自动选列、列级 ACL、列式副本、写操作。**依赖**：B38 A/B/C 分档与 B37 表格问答已存在。

- [ ] B38-P4b 外部只读查询（2026-11-26 登记；**客户/连接器触发**）：让 B/C 档全量明细通过客户现有数据源只读查询，RAG 只负责表发现、样本和查询计划，不自建第二套查询引擎。**触发**：具名客户要求 B/C 档明细可查，并确定一种外部数据源（Parquet/DuckDB/数仓/业务库）；或 B7b 已接入对应连接器。**方案**：（1）新增 `TableDetailQuerier` 端口，复用 B37 的结构化计划、白名单、参数绑定、行数/超时护栏、SQL 预览与审计，禁止写操作、多语句与跨源 JOIN；（2）连接配置与凭据加密复用 connector secrets，按知识库/表绑定，显式配置网络出口与私有网络策略；（3）权限沿用知识库 ACL；列级 ACL 如客户要求，依赖 B6-c/B6-d，首版不做；（4）外部不可达、超时、未授权时明确降级为“仅元数据/样本可检索”，不阻塞入库与 Evidence RAG；（5）检索答案必须携带外部查询覆盖声明，禁止把外部结果伪装成向量证据。**验收**：选定的一个外部源可完成只读查询与 SQL 预览；跨租户、越权列、写操作、多语句被拒并写审计；行数/超时护栏生效；外部不可用时降级文案与能力门禁正确；m1–m7 与现有表格链路不回归；OpenAPI/生成类型无漂移。**范围外**：ETL 与列式副本构建、跨源 JOIN、写操作、列级 ACL 首版、外部查询结果进入向量索引。**依赖**：B37 真实远程模型成功路径、B7b 或客户数据源、凭据/网络配置。

**三档容量策略（2026-11-21 补充）**：把“解析行”和“向量化行”解耦，按表量级决定入 RAG 的深度；任何档位都不得静默丢失 sheet，也不得把样本行当作全量覆盖。

- **A 档：全量入索引（默认 `rows ≤ TABLE_FULL_INDEX_MAX_ROWS=200000`，与现有 `maxPersistedTableRows` 对齐；如需提升到 50 万须单独压测存储与查询）**。必须解析全部 sheet；per-sheet 预算保证单 sheet 超 5 万行只截断该 sheet，不拖累其他 sheet。全部已解析行写入 `table_rows`，按 10–50 行生成重复表头的 keyword 行组；只对表摘要、列结构、20–50 行样本做 embedding，不做全行 embedding。检索走“表摘要向量定位 sheet → 结构化筛选/TopN + BM25 精确定位行”，引用到 `sheet!行范围`。120MB/135,009 行样例属于此档，验收目标是 65/65 sheet 均被处理（单 sheet 超限除外）。
- **B 档：抽样 + 外部查询（`200000 < rows ≤ 5000000`，默认）**。流式扫描一次生成 schema、行数、空值、分位/枚举统计、20–50 行样本和关键列候选；不把全部行写入 `table_rows` 或全量关键词索引。允许用户显式选择列/行范围/分区入 RAG，形成有界子集；其余保留在源文件或列式副本。检索走“表摘要向量 + 选定子集的结构化/关键词”，全量明细由外部只读查询（Parquet/DuckDB/数仓/业务库）承接。外部查询未接入前，UI/API 必须标记“仅元数据/样本可检索，明细不可检索”，不得返回全量覆盖。
- **C 档：仅元数据（`rows > 5000000` 或文件/解析成本超硬上限）**。只保留 sheet 名、表头、列类型、行数、统计、样本与原文件指针，不建行级索引；AI 只能选表、解释 schema 和给出可用字段，具体数据问题必须走外部查询，未接入时明确不可用。

**分档配套约束**：（1）`table_assets`/文档版本增加 `storage_mode=full|sampled|metadata`、`parse_status`，并分开记录 `parsed_sheets/total_sheets`、`parsed_rows/total_rows`、`vector_rows/total_rows`；解析覆盖与向量覆盖不得再共用分母。（2）分档在解析前依据文件元数据/流式预扫描判定，并允许部署配置覆盖；不得先全量解析再丢弃。（3）B/C 档不得把全部行写入 normalized blocks 或假装已索引；样本和摘要只用于表发现，答案引用必须来自具体行或外部查询结果。（4）关键词只建在文本列/关键列，数值、日期、金额走类型化过滤；超大表不建全单元格倒排。（5）检索上下文携带 coverage manifest：哪些 sheet 未解析、哪些被截断、哪些仅元数据，答案必须显式说明覆盖范围。（6）B/C 的外部查询执行、列式副本构建、连接器认证与列级 ACL 不在 B38 范围，依赖 B37 只读 SQL 或后续连接器；B38 只实现分档、A 档全量、B/C 元数据/样本与“不可检索”的准确暴露。**分期**：B38-P0 实现 A 档全量、三档分类、per-sheet 覆盖与 UI；B38-P1 实现 B 档选列/选范围入 RAG；外部查询执行随 B37/连接器推进。

**表格列式副本与独立查询服务（2026-11-22 新增，P1；金融/制造数据接入，正确性/容量修复，不受功能冻结限制）**

- [x] B39 表格列式副本与独立查询服务（C 方案）：把“行数据存在哪”和“是否向量化”解耦，让所有已解析行都能被精确查询与聚合，而不必整表 embedding，也不再受单文档 20 万行 A 档上限约束。**现状（2026-11-22 实测，120MB/65-sheet 样例）**：65/65 sheet 解析、197,600/975,065 行；13 张 sheet 落 A 档（`table_rows` 195,000 行 + 约 7,800 个 keyword 行组），52 张落 B 档只保留 50 行样本，777,465 行未进入任何索引；`/tables/query` 对 B 档返回 `table_rows_not_indexed`；全行向量化实测 2,000–2,600 万 tokens（B36），产品不可行；A 档上限在 Go 中硬编码 `maxPersistedTableRows=200000`（`internal/ingestion/table_indexing.go:40`），`DOCREADER_MAX_TABLE_ROWS=500000` 也会截断 97.5 万行；B38 已明确“B/C 外部查询执行与列式副本不在 B38 范围”，B37 只读 SQL 缺少可用执行源。**产品决策（2026-11-22 owner 确认）**：选 C——对象存储放列式副本（Parquet），Postgres 只放目录/元数据，查询由独立 `tablehouse` 服务执行；大结构化/半结构化文件不整表向量化，向量只用于表发现与解释，行级精确查询走 BM25/结构化，聚合走只读 SQL。**方案**：（1）独立 `tablehouse` 服务（Python + pyarrow + duckdb，单独容器、独立资源上限），职责二合一：Materializer（接收 worker 转发的带类型行批次，按 sheet 增量写 Parquet）与 Query（解析资产 id + 过滤条件或白名单只读 SQL，执行 `read_parquet`）。（2）存储布局——`s3://<bucket>/tablehouse/tenant=<tid>/kb=<kbid>/doc=<docid>/ver=<verid>/sheet=<sanitized>/part-*.parquet`（行组约 10 万行、zstd），`_manifest.json` 记录 sheet、列名/类型、行数、内容 hash、schema 版本；Parquet 不可变，解析器升级整代重写，删除按 `doc=<id>/` 前缀级联，原文件仍是权威副本。（3）元数据——`table_assets` 增加 `storage_uri/format/schema_json/materialized_rows/byte_size/materialized_at/status`，coverage 改为“materialize 成功/失败清单”。（4）解析与写入——docreader 对**所有 sheet 流式解析全部行**（不再按 B 档只取 50 行样本，block/向量预算不变），proto 解析流新增带类型行批次消息并升级 `PARSER_VERSION`；worker 流式转给 `tablehouse`，按 `version+sheet+content hash` 幂等，单 sheet 失败只影响该 sheet；同步放开 `DOCREADER_MAX_TABLE_ROWS`，并按 owner 决策**从 P0 起停止写 `table_rows`**（Postgres 只留目录，不做双写）。（5）查询——现有 `POST /knowledge-bases/{id}/tables/query` 改由 Parquet 后端执行，B/C 档不再返回 `table_rows_not_indexed`；P0 只接受服务端构造的过滤计划，不接受用户 SQL；P2 为 B37 提供只读 SELECT 执行（服务端解析注册路径、参数化、白名单列、行数/超时/内存上限、SQL 预览与审计，低置信度回退确定性过滤）。（6）安全与运行——查询容器无宿主挂载、只读 S3 凭据或预签名、租户前缀隔离、并发闸门（默认 2）、DuckDB `memory_limit` 与语句超时；路径与 SQL 永不拼接用户输入；每次查询审计；新增 `TABLEHOUSE_URL`、`TABLEHOUSE_S3_PREFIX`、`TABLEHOUSE_MEMORY_MB`、`TABLEHOUSE_QUERY_TIMEOUT_SECONDS`、`TABLEHOUSE_MAX_CONCURRENCY`、`TABLEHOUSE_ROW_GROUP_ROWS` 配置。（7）可观察——materialize 行数/字节/耗时、查询 p95、失败 sheet 清单与原因、Parquet 体积。**范围外**：写操作 SQL、跨知识库 JOIN、列级 ACL、连接器与外部数据库联邦（B7b）、实时同步（B35）、OCR/图片（B7a）、把 Parquet 作为备份/恢复的权威副本、`table_rows` 长期双写缓存。**分期**：P0 全量行 materialize + 目录 + `/tables/query` Parquet 后端 + 停写 `table_rows`；P1 覆盖清单 UI 与清理/重建；P2 只读 SQL 执行与审计（B37 前置）。**验收**：120MB/65-sheet 样例 65/65 sheet、975,065 行全部写入 Parquet 且行数与源表一致，日期/金额/空值抽样一致；52 张原 B 档 sheet 可直接过滤查询，不再出现 `table_rows_not_indexed`；向量仍为每 sheet 一条摘要（65 条、约 24.9 万 tokens），不随全量落库膨胀；查询 p95、materialize 内存峰值与 Parquet 体积有记录（容器内存 <2GB）；租户隔离、越权资产与路径注入负向通过；删除文档后 Parquet 前缀无残留；单 sheet materialize 失败可重试且 coverage 如实标注；m1–m7、B30、B34、B36、B38 回归与前端/OpenAPI 门禁通过；`.env.example`、`docs/operations.md`、CHANGELOG 同步。**实施（2026-11-23 P0；2026-11-24 P1/P2）**：契约新增 `TableRowBatch`/`TableRow` 与 `ParseDocumentEvent.table_rows`（`make proto` 重生成，descriptor 测试覆盖）；docreader 在 `parse_xlsx`/`parse_csv` 增加 row sink，full 与 sampled/metadata 两路径全量扫描并按 5000 行或 4MiB 发批（`DOCREADER_TABLE_ROW_BATCH_ROWS`），`ParseDocumentBlocks` 改为解析线程 + 有界队列，行批次不进 blocks/normalized，`PARSER_VERSION=docreader-b39-v1`，`DOCREADER_MAX_TABLE_ROWS` 默认 200 万。新增 `services/tablehouse`（FastAPI + pyarrow + duckdb）：按 sheet 增量写 Parquet（zstd）+ `_manifest.json`，查询用 pyarrow.dataset（S3 目录而非 glob，排除 manifest）+ DuckDB 排序，DuckDB 内存/并发/超时闸门，`temp_directory=/tmp`。worker 通过 `ParseBlocksStreamRows` 转发批次，单 sheet 拒绝（`TableSheetError`）只标失败并跳过后续批次，传输错误整篇重试且重试前清版本前缀；`normalized.json` 增加 `materialize` 映射，chunk 阶段写入 `table_assets` 新列并**停写 `table_rows`**，删除已无消费者的行切片；purge 按 `doc=<id>/` 前缀删除 Parquet。API `/tables/query` 改走 tablehouse，旧资产返回 `table_needs_reparse`、materialize 失败返回 `table_materialize_failed`、服务不可达/超时 503，外部响应形状不变。迁移 0043 增加 8 列；compose 新增 tablehouse（仅 backend、2GiB 上限、tmpfs、HOME=/tmp），quickstart/release compose 与 release workflow 增加镜像/Trivy/SBOM/签名；`.env.example`、`docs/operations.md` 10.5、`docs/releases.md`、CHANGELOG 同步；新增 `scripts/b39_acceptance.sh` 与 `make b39-acceptance`（支持 `B39_LARGE_XLSX`、`B39_REQUIRE_LARGE`、`B39_EXPECT_ROWS`、`B39_KEEP`）。**验收证据**：`make lint` exit 0；Go 门禁（gofmt/checkdeps/openapi/checktenancy/`go test ./...`/vet）exit 0；前端 125 项中两个 5s jsdom 超时单独复跑 24/24 通过。`b39_acceptance.sh` 合成用例：65-sheet 全部 materialize 且最后一张可等值查询、原 sampled 60k sheet 可直接查询、`table_rows` 为 0、purge 后前缀 0 对象。真实 118MB/65-sheet 样例（quickstart 覆盖层 `EMBEDDING_SOURCE=local`）：EVIDENCE_READY，65/65 sheet，parsed 975,000/975,065（声明数含每个 sheet 的表头行），`materialize` 行数与 parsed 一致，Parquet 47MiB/130 对象（65 part + 65 manifest），向量 tokens 248,684，vectorRows 1,300（65 条摘要 × 20 样本行，全量落库不增向量）；查询 warm p50 38ms / p95 169ms（cold 首查 2.8s，S3 元数据初始化），full 资产排序查询 p50 195ms；内存峰值 docreader ≈280MB、tablehouse ≈190MB、worker ≈2.5GB（两个服务容器上限均为 2GiB）。远程 embedding 运行时因供应方 429 `insufficient_quota` 在 embed 阶段失败（parse/chunk 已记录 975,000 行），故大文件验收改用本地 embedding 覆盖层完成；`.env` 与仓库默认值未改动。**负向**：越权/不存在资产 404，非法标识符由 tablehouse 400；单 sheet 失败路径由单测覆盖。**P1（2026-11-24）**：`index-estimate` 与 `/tables` 增加每 sheet `materialize_status/error/materialized_rows/byte_size/materialized_at` 与 `materialize_{ready,partial,failed,missing}_sheets`、`materialize_rows/bytes` 汇总；文档页覆盖卡片显示列式副本状态、失败原因、物化行数与体积，失败/旧资产提供“重建列式副本”。新增 `POST /documents/:id/tables/rebuild`：源对象不变时强制新流水线（同一目标版本原地重置，worker 先清 `ver=<id>/` 前缀），进行中请求合并，完成后旧 run 标记 `CANCELLED`；`Reparse` 的完成幂等复用保持不变。`b39_acceptance.sh` 增加失败 sheet 重试、旧资产补建与重复重建不累积分片用例；`make lint`、`make test`（Go 全量 + 前端 126 项，4 个 jsdom 5s 超时单独复跑 38/38 通过）、web/SDK codegen 通过。**P2（2026-11-24）**：新增 `POST /knowledge-bases/:id/tables/sql`，对单个已物化 sheet 执行单条只读 `SELECT`。tablehouse 在隔离的 DuckDB 连接中注册 Arrow dataset 视图 `t`（列名由 `sqlColumns` 规则去重，`__row_number` 为源行号），关闭外部文件访问、扩展自动安装与文件系统，限制内存/线程/行数（默认 100、上限 500）/语句长度/超时；拒绝写操作、多语句、`PRAGMA`、未知列与 `read_parquet` 等文件函数，返回 400 `table_sql_rejected`。请求支持位置参数 `params` 与 `preview`（只校验并统计结果行数）；响应返回列名/类型、行、总行数、截断标记与耗时。每次查询（含 preview 与被拒）写 `table_query`/`table_asset` 审计，新增 `ingestion_table_sql_query_*` 指标；`/tables` 增加 `sqlColumns`/`columnTypes`；新增 `TABLEHOUSE_SQL_MAX_ROWS`、`TABLEHOUSE_SQL_MAX_LENGTH`、`TABLEHOUSE_SQL_TIMEOUT_SECONDS`。`b39_acceptance.sh` 增加 SQL preview/execute/参数/截断/负向与审计用例。**P2 验收（2026-11-24）**：`make lint` exit 0；`make test` Go 全量通过，前端 126 项中 1 个已知 5s jsdom 超时（`pages_smoke` 批量移动）单独复跑 11/11 通过；`make openapi` 与 web/SDK codegen 稳定。`make b39-acceptance` 全量通过：65 sheet 物化与查询、原 sampled 60k sheet 查询、SQL preview/执行/参数/截断、5 个负向（DELETE、多语句、`read_parquet`、未知列、`PRAGMA`）均返回 400 `table_sql_rejected`、审计 3 allowed/5 rejected、失败 sheet 重建、重复重建数据文件数不增、purge 前缀清零。另用真实 HTTP 上传 1 页小表（remote embedding，EVIDENCE_READY）验证 `/tables` 返回 `sqlColumns/columnTypes`、preview/execute/params 与审计。验收脚本顺带修复 `wait_pipeline_terminal` 的 bash `local` 展开顺序，并把重建对象计数改为只计 part/manifest（忽略 pyarrow 的 0 字节目录占位）。**回归（2026-11-24）**：m1–m7 与 B30/B34/B36/B38 在当前树全部通过（m4 关闭 OIDC、m6 远端 chat 因供应方 403 改 local、B38 的 sampled 断言更新为列式副本可查）；B37 未启动。

**问答工具层与表格结构化（2026-11-26 新增，P1；常规问答接入表格数据面，不受功能冻结限制）**

- [x] B40 内置问答工具层与多供应商 Function Calling（2026-11-26 登记；P1；普通问答接入表格数据面）：让用户在常规问答入口直接用自然语言查询知识库里的表格明细与聚合，不必先打开文档页、点名 sheet；B37 的文档页表格问答抽屉**保留为显式入口**（选 sheet、SQL 预览/执行、行级引用与覆盖说明），与 B40 工具共用同一执行层，不在本项删除或另建第二套查询逻辑；同时把 docx/pptx 表格从纯文本升级为可查询表资产。**现状（2026-11-26 核查）**：常规问答是单段式，`internal/conversation/answer.go:136` 写死 `intent=fact/mode=evidence`，`:154` 只调用 chunk 检索，`:176` 无相关证据即拒答，`:348-367` 一次性生成，没有工具位；`internal/contracts/model/model.go:64-82` 的 `ChatRequest/ChatResponse` 没有 `Tools/ToolCalls`，`internal/platform/llm/remote.go:93-146` 只发 system/history/user 三类消息，`LocalChatter` 为确定性摘要；provider 仅 `openai_compatible` 与 `ollama` 两类（`internal/modelregistry/providers.go:22-31`），目录能力只有 chat/embedding/rerank，没有工具能力声明。表格执行面已存在但入口割裂：`/tables/ask`、`/tables/ask/sql`（`internal/httpapi/documents.go:113,132`）依赖问题里出现 sheet/列名，`selectTableAsset` 在整库内打分，多表命中直接返回 `table_asset_ambiguous`（`internal/ingestion/table_ask.go:117,157`）；常规问答看不到“这个 KB 有哪些表”，无法自动转结构化查询。MCP 侧 `cmd/mcp/tools.go:50-182` 有 8 个 stdio 工具（list_knowledge_bases/list_documents/get_document/get_document_content/search/ask/get_document_status/get_citation），全部是 REST 包装，没有表工具，也不与对话共享注册表。结构化解析只覆盖 xlsx/csv：`parse_docx` 只取 `w:body/w:p`（`services/docreader/main.py:252-266`，`w:tbl` 整段丢弃），`parse_pptx` 把表格压成普通段落（`main.py:1081-1147`），`parse_pdf` 只有 `extract_text`（`main.py:269-279`）；图片、图表、备注被静默丢弃且不计数。KB 级没有表格问答开关。**产品决策（2026-11-26 owner 确认）**：（1）对含表知识库默认开启工具（含 `table_query`），非表知识库默认保持纯 RAG，可按 KB 覆盖；（2）首版覆盖多供应商，不绑定单一模型/网关：openai_compatible（覆盖百炼/OpenAI/DeepSeek 等兼容网关）与 ollama 都要可用，能力按模型声明、不支持时确定性兜底；（3）工具注册表同时暴露给 B16 MCP 服务端，对话与 MCP 共用一份 schema/执行/格式化实现，避免两套漂移；（4）docx/pptx 表格结构化并入 B40 前置（T0），PDF 表格/版面与图文仍归 B7a。**方案**：（1）T0 表格结构化前置——docx 读取 `w:tbl`、pptx 读取 `a:tbl`/`graphicFrame`，按现有 `kind=table` + `table_assets` + 行批次进 tablehouse 的路径入库，嵌套表/合并单元格做规范化（表头去重、空列命名、单元格拼接），升级 `PARSER_VERSION`；解析统计新增 skipped images/charts/notes 计数并在文档页与 coverage manifest 显示“已跳过 N 张图片/图表”，不再静默丢失；PDF 行为不变。（2）T1 契约与适配器——`ChatRequest.Tools []ToolSpec`、`ChatResponse.ToolCalls []ToolCall`，新增 provider-neutral 的 `ToolSpec/ToolCall/ToolResult/Turn(role=tool)` 形状与 JSON Schema 子集校验；openai_compatible 透传 `tools/tool_choice`、回传 `assistant.tool_calls` 与 `role=tool` 消息，ollama 映射原生 tools 字段，`local-extractive` 明确声明不支持工具；模型目录增加 `supportsTools`（默认 openai_compatible/ollama 为 true，可逐模型关闭），不支持时返回稳定错误码 `tools_not_supported` 而不是静默降级。（3）T2 工具注册表与循环——新增单一 `internal/agenttools` 包（ToolSpec + Executor + 输出上限 + 句柄类型），`conversation.execute()` 增加有界工具轮（`CHAT_TOOL_MAX_ROUNDS=3`、`CHAT_TOOL_MAX_CALLS`、`CHAT_TOOL_TIMEOUT_SECONDS`、`CHAT_TOOL_OUTPUT_MAX_BYTES=16384`、`CHAT_TOOL_RESULT_MAX_ROWS`）、总超时/取消、单次工具超时、输出字节上限与每轮审计；`tool_call`/`tool_result` 作为 SSE 事件持久化并可重放，异步问答复用同一循环；默认开启按“当前知识库是否存在可用表资产”判定（含表 → `search_knowledge`、`list_documents`、`list_tables`、`table_schema`、`table_query`；无表 → 纯 RAG），KB 设置可强制开/关（`tableQaEnabled=auto|on|off`），保留全局 kill switch（`CHAT_TOOLS_ENABLED`）。（4）T3 首批工具——`search_knowledge` 复用 `retrieval.Service`；`list_documents`/`list_tables` 返回 `doc://`、`asset://` 句柄与覆盖信息；`table_schema` 返回列/类型/行数与 sampled/truncated 状态；`table_query` 复用 `AskTableSQL`（聚合/TopN，内部非聚合回退 `AskTable` 查找），保留白名单/参数绑定/行数与超时/`table_sql_rejected` 负向与审计。模型不能直接执行任意 SQL，也不新增写操作；跨知识库、越权资产、软删文档一律拒绝。（5）T4 MCP 同源暴露——`cmd/mcp` 注册 `list_tables`、`table_schema`、`table_query`，Executor 仍走既有 REST（API key 授权路径不变），schema/校验/输出格式来自 `internal/agenttools`；现有 8 工具行为不变，MCP 配置页工具清单与 scope 说明同步。（6）T5 权限、UI 与评估——工具只能访问本次会话授权的知识库与文档，table 结果生成 `table_row/asset` 引用（资产 + sheet + 行范围 + 列），进入现有 citation 校验与 M3 groundedness/citationAccuracy；聊天页渲染工具调用/结果/候选表澄清，知识库设置提供“表格问答默认开启”开关；评估覆盖查找/聚合/解释三类问题 × 至少两个供应商 + 无工具确定性兜底，统计工具选择准确率、引用行正确率、答案可追溯率、tokens、延迟与轮数分布，并与纯 RAG 基线对比。**工具层契约（不变量）**：（a）工具是一等只读能力，只能经 `internal/agenttools` 注册，字段固定为 `name/description/inputSchema(JSON Schema 子集)/readOnly/capability/permissions/outputLimit/formatter/executor`；对话与 MCP 不得各自硬编码工具或参数校验；首版只支持内置工具，不加载第三方插件、用户自定义工具或任意 HTTP 工具。（b）工具输出是不可信内容，必须按现有 evidence 边界包裹后再进入 prompt，不得当作指令；单次与累计输出都有字节/行数上限，超限截断并标注。（c）工具结果分两类：`search_knowledge`/`table_query` 生成可引用证据（chunk 或 `table_row/asset`），`list_*`/`table_schema` 只做导航、不作为答案证据；未进入证据集的输出不得被引用。（d）启用工具时，`execute()` 的“无检索证据即拒答”必须后移到工具尝试之后：先给模型工具机会，仍无可用证据/查询结果才拒答；未启用工具的知识库保持现有纯 RAG 行为不变。（e）参数非法、未知工具、越权资产、超时、供应商不支持工具，一律返回模型可读的结构化错误并在轮数/调用次数内收敛；不得无限重试，也不得把底层错误原文直接展示给用户；不支持工具的模型直接走确定性兜底。（f）工具 schema 带版本号，对话与 MCP 共用同一版本；契约变更需同步 MCP 工具清单、OpenAPI/生成类型、审计枚举与 zh/en 文案。（g）工具层不是 agent 框架：不做多智能体、规划器、长期记忆、沙箱、第三方工具市场、写操作或“模型生成新工具”；未来写工具必须单独立项并带用户确认。**范围外**：写操作 SQL、跨知识库 JOIN/联邦查询、任意 SQL 直接执行、代码执行/shell/browser/sandbox 等 WeKnora 工具照搬、多智能体/规划器/长期记忆/第三方插件与工具市场、PDF 表格版面/OCR/图文（B7a）、把工具结果写入向量索引、自动修改索引模式、B38-P4a 的列/范围子集选择、MCP HTTP/SSE 传输（沿用 B16 现状，另立才做）、跨租户表访问。**分期**：T0 docx/pptx 表格与跳过媒体计数；T1 契约/适配器/能力声明；T2 注册表+有界循环+默认开关；T3 首批工具；T4 MCP 同源暴露；T5 UI/评估/文档。**依赖**：B37 表格问答与执行层、B39 列式副本/`tablehouse`、B34/B38 表格解析与分档、B13 provider registry、B16 MCP 服务端。**验收**：含表知识库新会话直接问“各表金额合计/某客户在哪张表”时，模型自动 `list_tables → table_schema → table_query` 并给出带表资产与行范围的引用，无需点名 sheet；非表 KB 默认不启用工具且行为与当前一致；KB 开关与全局 kill switch 生效；openai_compatible 与 ollama 各完成一轮真实工具调用，`local-extractive`/声明不支持工具时走确定性兜底且结果一致；多表歧义返回候选澄清；越权/跨 KB/未知资产/写 SQL/多语句/文件函数被拒并审计；轮数、单次超时、总超时、输出上限与客户端取消生效，`tool_call/tool_result` 可重放，异步问答同样支持；MCP 侧三个表工具可用且越权负向通过，现有 8 工具不回归；docx/pptx 表格可作为表资产查询，跳过图片/图表在统计与覆盖声明中可见；三类问题 × ≥2 供应商的评估报告包含工具选择准确率、引用正确率、groundedness、tokens、延迟与轮数；M3 评估不回退；m1–m7、B30/B34/B36/B37/B38/B39、前端/E2E、OpenAPI 与 web/SDK codegen 不回归；`.env.example`、DESIGN、`docs/operations.md`、CHANGELOG 同步。**已勾选（2026-11-27）**：T0–T5-3 与 T5-2 矩阵完成，验收证据见同节状态记录；ollama 真实工具轮为 owner 批准的记录例外（有端点后补跑 `make tool-matrix`）。

> M13 B 段详细过程日志（2026-11-08 – 2026-11-27）已归档至 [docs/internal/milestones-archive.md](./docs/internal/milestones-archive.md)。

**C. P1 架构收敛与契约治理（原 M15 P1，按执行顺序重排）**

**2026-11-06 owner 确认：C1–C4、C6–C11 可先于 A 段完成启动；C5（contracts 拆分）原计划等待 A/B 稳定后执行。** 实际执行顺序为 C1 → C2 → C3/C4 → C6–C11 → C5；C5 已于 2026-11-07 完成，C 段全部收口。

- [x] C1 依赖门禁放行到端口类型（原 M15 P1-2）：不再整包 whitelist `ingestion`/`retrieval`/`relationstore`；`platform/vector`、`platform/search`、`platform/rerank`、`platform/docreader`、`platform/evidenceindex` 只能 import 端口类型。验收：`cmd/checkdeps` 负向测试证明适配器 import 领域实现会失败。已实现（2026-11-06）：新增 `internal/contracts/ports` 端口出口；五个 adapter 改为只 import 端口包；`archtest` 的 allowlist 改为精确包（`contracts/ports`、`relationstore`）；新增 `cmd/checkdeps` 负向/正向测试。`go run ./cmd/checkdeps` 与相关包测试通过。
- [x] C2 鉴权入口收敛（原 M15 P1-5）：6 处 `.Authorize(...)` 收敛为 `AuthorizeKnowledgeBase(ctx, principal, kbID, action)`；统一 `tenantdb.MustScoped` 与裸 `tenant_id = ?` 的租户过滤写法；认证中间件只挂载一次；`gin.CustomRecovery` 移到中间件链首位。验收：6 个调用点行为一致，新增路由组漏挂认证有测试拦截，跨租户负向不回归。已实现（2026-11-06）：新增 `AuthorizeKnowledgeBase`/`AuthorizeKnowledgeBases`，6 个调用点全部切换；知识库/配置/数据源读取改为 `tenantdb.MustScoped`；`RegisterRoutes` 只挂载一次认证中间件，`gin.CustomRecovery` 移到链首；新增嵌套路由组 401 测试与 helper 一致性测试。`make test`、`make lint`、m1/m4 acceptance 通过。
- [x] C3 合并 `Chatter`（原 M15 P1-3）：conversation、projection、wiki、relation 四份同名接口收敛到 `contracts/model.Chatter`，新增方法只改一处。验收：四个消费者编译通过，行为与现有 chat 适配器测试不变。已实现（2026-11-06）：`contracts/model.Chatter` 成为唯一方法集，四个包改为 type alias；conversation、projection、wiki、relation、llm 包测试通过。
- [x] C4 管线阶段描述符（原 M15 P1-4）：把 ingestion 与 knowledgeprojection 重复的 Start/Succeed/Fail + next-stage + outbox 样板抽为 `pipeline.StageTable`；新增第三种 pipeline 不再手抄行布局。验收：现有阶段状态/重试/幂等测试通过，新增合成 stage 的契约测试通过。已实现（2026-11-06）：新增 `pipeline.StageTable`（stage 顺序、processing/completed 状态、next-stage、outbox event type 单一来源），ingestion 与 wiki/relation 各自声明 stage 表；Succeed 的 next-stage 与事件类型改由表驱动；新增合成 stage 测试。Start/Fail 的数据库写入仍留在领域（两套表结构不同），但不再手写 stage 布局。相关包测试通过。
- [x] C5 contracts 与 persistence/models 分离（原 M15 P1-1）：wire DTO、队列 payload、DB 行分家；先迁移 HTTP DTO，再迁移任务 payload，迁移期间保持现有路由与响应字段不变。验收：`httpapi` 不再直接使用 `models`；OpenAPI 由 contracts 生成；m1–m7 与任务 golden 测试通过。已实现（2026-11-06，按本轮 owner 指令提前实施；任务 payload 已在 `contracts/tasks` 分离）：新增 `contracts/httpapi`（wire DTO 与 87 条业务路由清单）作为唯一 HTTP 契约事实源；新增 `internal/transport/views` 负责 domain/models→contracts 映射，`internal/httpapi` 生产代码不再 import `models`（仅测试夹具用 `models` 建库表）；新增 `cmd/openapi` 反射生成 `api/openapi/openapi.yaml`，`-check` 接入 Makefile test/lint 与 CI verify；`openapi_test.go` 改为校验 Gin 路由↔清单↔OpenAPI 双向覆盖及 DTO 字段一致；`web/src/api/generated.ts` 重新生成。Linux/amd64 下 `go test ./...`（39 包 ok，含 `contracts/tasks` golden 与 `internal/httpapi` 契约测试）、`go vet ./...`、`go run ./cmd/checkdeps`、`go run ./cmd/checktenancy`、`go run ./cmd/openapi -check` 通过；Web `tsc -b`、26/26 测试、生产构建通过。**2026-11-07 补齐验收：compose 栈上 m1–m7 acceptance 全部通过（M6/M7 因远端 chat 非确定性，按既定口径切换本地确定性 chat 适配器执行，验收后已恢复 remote）；C5 完成。**
- [x] C6 authz 拆分（原 M15 P1-6）：`internal/authz` 拆为 policy / scope / audit / membership 四个组件，保留现有 Casbin 投影、revision、L1/L2 缓存与审计语义。验收：m1/m4 通过，撤权立即生效，审计查询/清理与成员管理行为不变。已实现（2026-11-06）：`service.go` 按职责拆为 `policy.go`（Casbin 投影、revision、失效通知）、`scope.go`（scope 构建与 L1/L2 缓存）、`audit.go`（审计查询/清理）、`membership.go`（成员与角色）；公共 `Service` API 不变，租户审计清理 allowlist 路径同步为 `audit.go`。`make test`、`make lint`、m1/m4 acceptance 通过。
- [x] C7 配置 profile（原 M15 P1-7，吸收原 M13 C4）：`internal/config` 按 dev/eval/on-prem/SaaS 提供 profile 与生成式配置，减少 128 个环境变量对实施人员的暴露面；同时把 `internal/config/config.go` 单结构（1,045 行）按域拆为子结构（已有 `RetrievalConfig`/`ChatConfig` 等雏形）；环境变量契约保持兼容。验收：production fail-fast 仍生效、未知 `APP_ENV` 启动失败、`.env.example`/README/operations 同步。已实现（2026-11-06）：新增 `CONFIG_PROFILE=dev|eval|on-prem|saas`，profile 只填充未显式设置的变量（dev 保持原默认；eval 本地模型/RLS off/异步关闭；on-prem enforce/异步开启/开发身份关闭；saas 追加 secure cookie），未知 profile 启动失败；`config.go` 拆为 `retrieval/chat/embedding/auth/runtime/env` 域文件；新增 profile/显式覆盖测试，production fail-fast 与未知 `APP_ENV` 测试保持通过；`.env.example`、README、operations 已同步。
- [x] C8 领域直连 GORM 收敛（定向）（原 M15 P1-8）：只对 conversation/ops/authz 等存在第二种存储形态的聚合引入窄仓储端口；不对 40 个模型做全量仓储抽象。验收：这些领域构造函数不再接收 `*gorm.DB`；SQLite/Postgres 测试通过。已实现（2026-11-06）：`ops` 拆出 `Store`/`PostgresStore`，`conversation` 拆出 `SessionStore`/`EventStore`/`MessageStore`/`AnswerJobStore`，`authz` 拆出 `PolicyStore`/`ScopeStore`/`AuditStore`/`MembershipStore`；三个构造函数均改为接收端口组合（`conversation.Stores`、`authz.Stores`），服务内不再持有 `*gorm.DB`，SQL 收敛到 `*_store.go`，租户 allowlist 路径同步。`make test`、`make lint`、m1/m4 acceptance 通过；`/ops/metrics` 与 authz 审计/成员路径均由 m4 覆盖。
- [x] C9 租户口径统一（原 M15 P1-9）：GORM 查询补 tenant 注入 callback，子表 RLS 口径统一，清理 `casbin_rule` 等无读取方的死 schema。验收：遗漏 `tenant_id` 的 GORM 查询在 shadow 模式可见/失败，`checktenancy` 覆盖 GORM 路径，迁移可回滚。已实现（2026-11-06）：新增 `tenantdb` 租户注入回调（Query/Update/Delete 自动补主表 `tenant_id`，Create 自动填充并拒绝跨租户写入，`Unscoped` 显式绕过，自动注入记录 `tenant_scope_injected` 告警与计数），随 `persistence.Open` 对所有句柄注册；`task_inbox` 按父表口径统一（34 张租户表 + 3 张子表，`answer_jobs` 已纳入共享目录）；`checktenancy` 新增直接 GORM 链分析（`Model`/`Table`/`Create`/`Save`，集合查询与无主键写必须 scoped 或 allowlist），7 条 allowlist 均为唯一键/跨租户维护路径；迁移 0027 删除无读写方的 `casbin_rule`，`cmd/migrate -down` 支持 down SQL，up → down → re-up 往返验证通过。`make test`、`make lint`、m1/m4、`make m13-async-acceptance` 通过。
- [x] C10 前端契约与稳健性（原 M15 P1-10，吸收原 M13 C3）：M12 E1 曾移除 `generated.ts` 与漂移检查，本轮按实际收益重新评估；用 OpenAPI 生成 TypeScript 类型与客户端并在 CI 校验无漂移，移除手写重复模型；补齐 SSE `Last-Event-ID` 续传、AbortController、401 刷新和长列表虚拟化。验收：生成类型漂移使 CI 失败；断线重连不丢答案；页面卸载后不再继续流式请求。已实现（2026-11-06）：OpenAPI 新增 `StreamEvent` schema，接入 `openapi-typescript` 生成 `web/src/api/generated.ts`，`types.ts` 的 API DTO 改为生成类型派生，CI verify job 执行 `npm run codegen:check`；客户端统一 401 刷新（单飞、只重试一次）、`AbortSignal` 透传、开发身份头仅限 dev 构建；新增 `answerStream`，断流后按 `after`/`Last-Event-ID` 指数退避续传并按 sequence 去重，`ChatPage` 在卸载/切换会话时 abort，显示“连接中断，正在续传”；会话与消息列表使用 `@tanstack/react-virtual` 虚拟滚动，死信表启用 antd Table `virtual`。Web 8 个测试文件/26 个用例、`tsc -b`、生产构建通过；浏览器冒烟验证问答流与虚拟列表；后端 worker-down 续传由 `make m13-async-acceptance` 覆盖。
- [x] C11 失败注入与并发测试（原 M15 P1-11）：覆盖 worker 中途退出、重复投递、租约过期、慢客户端/连接池、GORM 租户口径与图规模；关键用例进入 CI，长跑用例可 nightly。验收：每个已知高风险路径有可复现测试，修复前失败、修复后通过。已实现（2026-11-06）：Postgres 实测并发 `Claim` 仅一个 worker 成功、`SweepStale` 与重新认领互斥；`RunAnswer` 在生成中途取消/超时时仍持久化终态 message、FAILED job 与 `error`+`complete` 事件——该用例暴露并修复了终态事件序号/任务状态更新误用已取消 ctx 的真实缺陷；12 路并发 SSE tail 在单连接池下按 ctx 取消全部返回；新增 `tests/nightly`（5k 实体/20k 关系图加载 517ms、50 路并发回放 p95 33.6ms）与 `nightly.yml`（每日 02:00 UTC，宿主 `-race`），PR 侧由 verify/integration 覆盖。`make test`、`make lint`、m1/m4、`make m13-async-acceptance` 通过。

**D. P2 条件项（原 M13 B2/B4/C1/C2/C5 与原 M15 P2）**

D1/D4–D7 仅在数据面报告证据或已确认客户需求时立项；D3 与 B13 同批（执行顺序第 2 条），D5 与 B14 合并；D6/D7 按各项触发条件执行；D8 不依赖容量证据，但必须先于 M8，已并入当前阶段；D9 在 C5 完成后且出现性能触发时启动。

- [ ] D1 外部向量库评估（原 M13 B2）：仅当真实目标语料在强制 HNSW 计划下的数据面证据证明 pgvector 不满足 P95 或召回时启动（1M 合成语料的 natural-plan seq-scan 结果不构成触发，原 M13 B1 报告已注明强制 HNSW 可用）；必须通过现有 `VectorSearcher` 与索引写入端口，不泄漏厂商查询类型。
- [x] D2 任务状态单一视图（原 M13 B4）：Asynq retry、inbox lease、outbox attempts、stage attempts、reconcile、`ExpireStaleRuns`、projection 重试与 datasource 同步重试共 8 套机制，补充一张跨机制状态转移表与统一运维查询；不删除既有机制。同步把 `internal/status`（当前只收敛 `EVIDENCE_READY`/`PARENT`/`STALE`）扩为全量生命周期值的单一来源，清理各域散落的状态字符串与 SQL 直写。 已实现（2026-11-12）：`internal/status` 扩为全量生命周期与机制单一来源（文档/版本/Stage/Inbox/Outbox/死信/投影/审核/页面/索引/Graph/Sync/Answer），各域旧常量改为别名，清除 reconcile/Knowledge Index SQL 中的状态字面量，并新增跨机制 `Transitions` 表；`GET /ops/tasks/:key` 增加 `kind` 与 `mechanisms[]`，可解析 ingestion、projection（`run:stage`）、sync（`connector-sync:<run>`）与 answer（job id），跨租户仍返回 404；`docs/operations.md` 增补机制表与转移表。验证：`go test ./...`、`go vet ./...`、checkdeps/checktenancy、`openapi -check`、前端 41/41 与生产构建通过，新增投影/同步/答案解析及跨租户负向测试。
- [x] D3 多 embedding 路由与 re-embed 编排（原 M13 C1）：当前一 KB 绑定一个模型+维度、部署只注册一个 embedder；需要 per-KB 路由、批量重建与灰度切换，沿用 `embedctl` 的 create-index → reembed → verify 三段式，维度不匹配仍拒绝。与 B13 同一设计的第二刀；per-KB 绑定形状须与检索参数三级覆盖一致，避免出现第二套配置平面。 2026-11-14 补充：embedding 模型/维度属于数据契约变更，禁止仅保存配置；迁移必须先经 B15-c 预检，展示受影响知识库/文档/Chunk 数量与维度兼容性，保留旧索引直到新索引验证通过后再切换，支持分批、断点续跑、质量抽检与回滚。已完成（2026-11-14）：registry 精确解析（无降级）与 app embedding router；ingestion、retrieval、projection 共用 resolver；跨 KB 按 `(model, dimension)` 分组 fan-out（上限 4）。迁移 0031 新增 `chunk_embeddings` 变体表与 `embedding_migrations`（RLS），检索改为先在变体 HNSW 上取 ANN 候选再回表过滤，入库双写、`embedctl backfill-embeddings` 回填；迁移状态机、批次断点/取消、6 条知识库迁移路由、cutover/rollback/finalize 与迁移期间暂停入库；前端模型迁移面板与枚举。验收：`d3_acceptance.sh` 通过（1024 → 16 → rollback → 二次迁移 → finalize）；m1–m7 与 m13 RLS 通过；1M×1024 数据面 p95 98.5ms（旧路径 2087.8ms，两个 HNSW 索引均命中，`tests/eval/d3_dataplane_report.json`）；新增 Raw SQL 切片展开回归测试。
- [ ] D4 连接器插件化与 ACL 映射（原 M13 C2）：`ConnectorFactory` 已有注册点（`internal/datasource/connector.go:118`），扩展为独立加载；`ACLMode` 从仅 `knowledge_base` 扩展到逐条/外部组映射。
- [x] D5 检索质量闭环（原 M13 C5；与 B14 合并交付，不单独排期）：在线反馈（点赞、引用点击）接入现有 m3 eval 与向量召回探针，形成离线回放，避免调参依赖猜测。已完成（2026-11-14）：`retrieval_feedback` 表与 `POST /sessions/{id}/messages/{messageId}/feedback`（有帮助/没帮助/引用点击，评分按用户与消息唯一、点击按 chunk 幂等）；助手消息反馈按钮与引用点击自动上报；反馈汇入 `/ops/quality` 与 B14 回归视图。
- [ ] D6 图查询分页与可见性过滤 SQL（原 M15 P2-1）：当前 `RelationStore.Graph` 全量加载 snapshot 后在内存 BFS；改为分页/可见性过滤 SQL + 有界 BFS。触发：单快照 > 10k 实体/关系，或图查询 P95 超 SLA；先于 Neo4j 评估。触发器已接入指标（2026-11-19）：`graph_snapshot_entities`/`graph_snapshot_relations`，告警 `RagGraphSnapshotLarge`。验收：内存占用有界，m7 评估不回归，隐藏节点/边无侧信道。
- [ ] D7 SSE 推送模型（原 M15 P2-2）：把 250ms 事件表轮询改为 LISTEN/NOTIFY 或 Redis Streams。触发：并发 tail > 100，或事件轮询占 DB QPS 明显。触发器已接入指标（2026-11-19）：`sse_tails_active`，告警 `RagSSETailConcurrency`。验收：重连续传契约不变，tail 连接不再轮询，负载测试通过。
- [x] D8 向量/格式能力端口（原 M15 P2-3）：`platform/vector` 的索引生命周期与 `platform/formats` 静态切片端口化。触发/前置：M8 启动前必须完成，不依赖容量证据；已并入当前阶段，与 B13/D3 共用同一改动窗口。验收：适配器契约测试通过，pgvector 行为不变，M8 迁移清单可执行。已完成（2026-11-14）：新增 `internal/contracts/vectorindex.Manager`（Options/EnsureResult/CheckReport/EmbeddingIndexReport，DB 句柄留在适配器）与 `internal/platform/vector.Manager`；app、embedctl、tests/postgres 改用端口。新增 `internal/contracts/formats.Registry`，静态表迁入 `Static` 并删除 `platform/formats`；ingestion/datasource 通过注入的 Registry 工作，默认 `Static`。新增 `docs/m8-migration-checklist.md` 并接入文档导航。验收：`go test ./...`、checkdeps、openapi -check、m1–m7、m13 RLS、d3 acceptance、真实 `embedctl check`（1024/16 索引）全部通过；无路由、行为或 schema 变化。
- [x] D9 请求事务边界重构（原 M15 P2-4）：把请求级 `BeginRequestTx` 改为操作级短事务 + RLS 连接初始化/显式 `InTx`；A4 只处理流式响应的立即风险。触发：contracts 拆分完成后，或慢客户端/SSE 并发再次成为瓶颈。触发器已接入指标（2026-11-19）：`db_pool_in_use`/`db_pool_max_open`/`db_pool_wait_count`，告警 `RagDBPoolSaturated`/`RagDBPoolWaiters`。验收：慢客户端不占连接，m1–m7 RLS 负向通过。**已实现（2026-12-23）**：API `enforce` 中间件不再开启跨越整次 HTTP 请求的事务，改用 `tenantdb.InstallRequestTxCallbacks`（`InstallOperationTxCallbacks`）为 GORM `Query`/`Raw`/`Create`/`Update`/`Delete` 自动注入操作级短事务并绑定 `set_config('app.tenant_id', ..., true)`，多行游标读（`.Rows()`/`.Scan()`）与跨语句写操作（含序列分配、写入、状态提交）显式收口进 `tenantdb.InTx`（配合 `WithTxTenant` 跳过嵌套冗余 `set_config`）；`BeginRequestTx`/`CommitRequestTx` 保留向后兼容。同时打通 `AdaptivePlanner` 在 `enforce` 模式下的并发三平面召回通道，消除并发通道共享同一只连接导致的竞态/连接池钉死。验证：假 PostgreSQL 驱动 `-race` 事务回调单测（`tx_enforce_test.go`，`tenantdb` 覆盖率 81.7%）、全仓库 `-race`、`m13-rls-acceptance`（55 张受保护表），以及 `ENFORCE` 模式下 `m2`/`m3`/`b39`/`m13_async` 实栈验收通过（高并发慢客户端长时 SSE 连接池压测按需由负载演练补充）。

**E. 扩展方向与边界（2026-11-13 owner 确认）**

**方向**：不在知识建模（图/本体）或应用广度（Agent/工作流/IM）上追赶开源竞品；守住“可评审的治理与证据”，用垂直预置包产品化，用 MCP/SDK 被集成。北极星指标：首次安全评审通过率、POC 首问时间、权限负向用例通过率、交付物完整度。垂直顺序：**金融先行，医疗第二**。

- **H1 零配置与垂直包（立即，无外部输入）**：B15-a → B23-G 通用企业基线包（已完成）→ B23-V 金融包先交付、医疗包第二（客户触发）；首次运行向导与示例库并入 B15-a/B23-G。验收：金融包导入后 10 分钟内完成建库与首问；业务用户可见参数 ≤ 3；未选模板行为与当前一致。
- **H2 评审证据包（金融 POC 触发）**：B6-c 文件夹级 ACL / B6-d 部门树 → B8 金融最小合规集（KMS、审计防篡改+导出、PII/PHI 脱敏、模型 egress 白名单）→ B18 按答案导出证据链 → B17 金融评测集（含权限负向与拒答）；B3-B1 claim 映射按客户 IdP 触发。验收：按客户安全评审清单逐项留痕；每个能力附负向用例与可演示材料。
- **H3 入场能力（金融 POC 触发）**：B7a OCR（先覆盖金融扫描件/混合 PDF，不追版面超越）→ B7b 只做一个金融真实连接器（ECM/文档管理系统、OA、邮件归档、信创网盘）；SharePoint/Confluence/飞书/企微后移。验收：客户真实语料可检索；删除/恢复/撤权不回归。
- **H4 OEM 交付（签约客户 + 部署形态确定后）**：A2 商业许可路线 → B1 HA → B2 Helm → 离线镜像包 → 独立故障域备份 → 白标/License/计量边界（只预留，不在 B11 前做计费）→ B22-C HTTP/SSE MCP 提前到 OEM 优先级。验收：离线环境一键安装；升级/回滚可重复；许可与分发清单可追溯。
- **明确不做**：Agent 沙箱/技能市场/IM 渠道；Neo4j/GraphRAG 内核与多图存储；NL-to-SQL/语义层；OWL/SHACL 推理引擎（只做 PROV-O 导出）；多向量库动物园；通用工作流编排。
- **启动门**：H1 立即执行；H2/H3 以具名金融客户或 POC 为触发，医疗客户出现后再复用；H4 以签约客户为触发。以上不改变 A 段门禁与 GA 门槛。

> 原 M13 A1–A3/B1 与原 M14 A1–A4 已交付验收记录已归档至 [docs/internal/milestones-archive.md](./docs/internal/milestones-archive.md)。

**验收门槛**：

- A1–A4 全部通过；A2 有书面结论（自用上线可豁免）。
- HA、备份、身份、审计四项完成前不得对外宣称企业 GA。
- 首个外部客户 GA 前，B 段开头的 GA 门槛逐项留痕；B11 设计伙伴验证不作为工程门槛，但作为商业化投入门槛。
- B/D 段每项启动前附客户需求、自服务价值判断或验收数据；没有证据不启动。当前阶段（串行：B13+D3 → D8 → B14+D5 → B23-G 通用包，均已完成）以“自服务价值 + 公开基线”为立项依据，不要求客户需求；B23-V 的垂直包以公开评测集为对照，门禁为 `documentHitRate ≥ 0.85` 且其余硬门禁指标为 1.0。
- B16/B21/B22-A 已完成，登记仅作追溯；B17 在商业化线收尾（外部独立复现、CI live 实跑、基线入库发布），出现付费 POC 前不启动；B18–B20 为 P2/触发式，不改变 A 段与企业 GA 门禁。
- `make test`、`make lint` 通过；m1–m7 acceptance 与 m3 eval 门槛不回归。
- C 段每项重构附边界清单、负向测试与回滚方式；C5 不改变现有 API 路径/响应字段，迁移可重复执行。
- archtest 负向用例、鉴权越权负向、RLS 负向、GORM 租户口径测试全部通过；前端生成类型在 CI 校验无漂移，SSE 断线续传、页面卸载取消、401 刷新有测试；失败注入覆盖 worker 中途退出、重复投递、租约过期、慢客户端/连接池。
- 迁移可重复执行且可回滚；README、DESIGN.md、docs/operations.md 与本文件同步。

**暂不做**：微服务拆分或服务网格；未压测即迁移 OpenSearch/Milvus/Neo4j；替换 PostgreSQL 主存储；计费/套餐（B11 商业化验证前不投入研发）；OEM/白标按 E 段 H4 只做边界预留（owner 已确认走 SI/ISV 垂直 OEM）；信创适配（除非进入对应市场）；为“统一”删除 outbox/inbox、ACL 二次校验或 citation 复核；对 40 个模型做全量仓储抽象；在没有产品需求时实现多 embedding 路由或图数据库下推（D3 多 embedding 路由已完成，不属于暂不做；图数据库下推仍须客户需求或 D1 证据）；自研 NL-to-SQL/经营分析、全量 GraphRAG 实体抽取、多图存储或通用 ontology 框架；如客户需要，按 B20 评估通过 MCP 集成外部能力，不重写。

## 里程碑状态记录

完整历史验收记录（含 M0–M13 各阶段测试命令、回归细节与 B 段过程日志）已归档至 [docs/internal/milestones-archive.md](./docs/internal/milestones-archive.md)。

| 里程碑 | 状态 | 完成日期 | 说明 |
| --- | --- | --- | --- |
| M0 | 已完成 | 2026-10-09 | 工程骨架与本地基础设施 |
| M1 | 已完成 | 2026-10-09 | 开发身份、租户、知识库与 Casbin 授权 |
| M2 | 已完成 | 2026-10-10 | Evidence 入库流水线（含 xlsx/pptx/html 扩展） |
| M3 | 已完成 | 2026-10-16 | 授权 RAG、文档浏览与引用交付（MVP Gate） |
| M4 | 已完成 | 2026-10-21 | 企业治理、OIDC/API Key、Outbox/Inbox 与运维 |
| M5 | 已完成 | 2026-10-26 | `http_manifest` 外部数据源与增量同步 |
| M6 | 已完成 | 2026-10-26 | LLM Wiki 与 Knowledge Index 投影 |
| M7 | 已完成 | 2026-10-27 | Knowledge Graph / Relation Projection 与评估 |
| M8 | 未开始 | - | 规模化与条件扩展（仅容量/需求触发，含 `m8-capacity`） |
| M9 | 已完成 | 2026-11-03 | 前端工作台重构与可视化配置 |
| M10 | 已完成 | 2026-11-04 | 架构收敛与多轮会话 |
| M11 | 已完成 | 2026-11-04 | 授权缓存、OTel 与多轮改写 |
| M12 | 已完成 | 2026-11-05 | 正确性加固、流水线运行时与契约/模型治理 |
| M13 | 进行中 | - | A 段（单机口径）与 C 段已完成；B/D/E 见上文清单 |

## 大模型执行提示模板

每次给编码 Agent 下达一个里程碑任务时，使用以下约束并替换 `Mx`：

```text
先阅读 DESIGN.md 和 MILESTONES.md。DESIGN.md 是架构事实源，MILESTONES.md 是本次实施范围。
本次只实施 Mx，不提前实现后续里程碑，不擅自引入新框架或改变边界。
先检查当前仓库、已有实现、未提交改动和 Mx 的前置里程碑状态；保留所有既有用户改动。
实现 Mx 的全部范围和验收门槛，补充必要的单元、集成和端到端测试。
完成后运行相关测试/静态检查，只有实际通过的项目才能标记完成。
若设计存在阻塞性歧义，先列出具体冲突、影响和最小建议；不得自行假设后继续扩展范围。
最后报告改动文件、实现内容、测试命令及结果、未完成项和下一里程碑依赖。
```
