# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **可插拔关键词检索引擎（去 AGPL 与信创/扩展路径）**：
  - 新增 `SEARCH_BACKEND=paradedb|postgres_fts|opensearch` 工厂与配置校验（[internal/platform/search](internal/platform/search)、[internal/config/search.go](internal/config/search.go)、[internal/app/search.go](internal/app/search.go)、[internal/confighealth](internal/confighealth)），同步提供 [docs/search-backends.md](docs/search-backends.md)。
  - 新增零扩展/零 AGPL 原生 `postgres_fts` 后端与迁移 `0063_postgres_fts_indexes.sql`（标准 PostgreSQL GIN `to_tsvector('simple', content)` + CJK 双字 `strpos` 回退，完整下推租户/知识库/目录 ACL/D4 源 ACL/标签过滤），解除托管 PG 与 openGauss/KingbaseES 对 ParadeDB `pg_search` 的硬依赖。
  - 新增 Apache-2.0 `opensearch` 外部检索后端与写入侧 `evidenceindex.MultiWriter`（PG 提交后双写 `_bulk`/`_delete_by_query`，支持 `resilience.Guard` 熔断重试、多节点容灾及 Fail-Closed ACL 下推），并经 `KnowledgeKeywordSearcher` 端口解耦 `knowledgeprojection` 对具体 BM25 驱动的依赖。
- **外部重型版面解析路由器（`docreader.ParserRouter`）**：
  - 新增 `EXTERNAL_PARSER_PROVIDER=mineru|docling|generic_layout` 与 [internal/platform/docreader/external_parser.go](internal/platform/docreader/external_parser.go)、[router.go](internal/platform/docreader/router.go)，可将复杂跨页表格/多栏版面/公式 PDF/图片路由至 MinerU、Docling 或 PaddleOCR-VL 等外部解析服务，内置 `egress` SSRF 防护、`resilience` 熔断重试、按扩展名/文件体积阈值路由及外部不可用时自动回退本地受限沙箱。
- **端到端 Token 级 SSE 流式输出**：
  - 在 `contracts/model.StreamingChatter`、`internal/platform/llm`（OpenAI/Ollama SSE 流式解码）、`internal/conversation`（`EventDelta`、`turnOutputGuard` 增量发射后禁止隐式切换备模型、`DLPOutputPolicyChecker` 在 `block`/`mask` 策略下 Fail-Closed 缓冲防流式明文泄密）与 `web/` 前端（流式逐字渲染 + 停止生成 `AbortController` 按钮）全链路贯通低首字延迟流式问答。
- **`connector-plugin/v2` 与 4 套企业参考连接器插件**：
  - 升级 [internal/datasource/plugin_http.go](internal/datasource/plugin_http.go) 与 [plugin_loader.go](internal/datasource/plugin_loader.go) 支持 `connector-plugin/v2`（游标分页防环、`deletedExternalIds`、`X-RAG-Timestamp`/`X-RAG-Signature` 跨语言 HMAC-SHA256 验签、`RequireTLS`、每插件独立熔断器及 `/v2/schema`，100% 兼容 `v1`）；在 [examples/connector-plugins/](examples/connector-plugins/) 新增飞书、企业微信、钉钉与 Confluence/SharePoint 4 套零第三方依赖可运行参考插件与单测。
- **真实多格式评测基准与反作弊校验**：
  - 新增 [scripts/evalkit/integrity.py](scripts/evalkit/integrity.py) 自动扫描阈值作弊、禁用检索通道及合成快捷标记，并纳入 `make eval-validate`；新增零 `sessionOverride` 真实多格式企业基准 [tests/eval/realistic/eval_set.json](tests/eval/realistic/eval_set.json)（11 篇多格式长文共 26,237 字符、36 个用例，`--strict` 100/100）。
- **数据库性能索引与运维脚手架**：
  - 新增迁移 `0062_knowledge_index_vector_hnsw.sql`，为 `knowledge_index_records` 补齐按模型与维度的部分 HNSW 向量索引（消除顺序扫描）。
  - 新增共享 Shell 库 [scripts/lib/common.sh](scripts/lib/common.sh) 并归档过时脚本至 [scripts/archive/](scripts/archive/)。

### Changed

- **核心模块解耦与复杂度收敛**：
  - 收敛 `identity`/`authz`/`accessreview` 等 4 处重复成员退租逻辑为单一事务函数 `authz.DeprovisionTenantMemberTx`（原子清理成员、知识库角色、部门归属、目录 ACL、会话与 API Key）。
  - 将分散在 `config`/`configschema`/`knowledgebase`/`retrieval`/`views` 的 17 项检索参数默认值与范围校验收敛至单一事实源 `internal/configschema`。
  - 拆分治理与入库大文件：`internal/identity/scim*.go`、`internal/legalhold/ediscovery*.go`、`internal/provenance/builder*.go`、`internal/ingestion/{service,worker,documents,upload_sessions,chunks,folders,tags,parse_helpers}*.go`。
  - 收敛 `cmd/api`/`cmd/worker` 启动与清理样板至 `internal/app/bootstrap.go`。

### Security

- **安全与租户隔离纵深加固**：
  - 前端渲染移除潜在 XSS 风险并收敛 `Math.random()`；修复 `web` 登录/登出与刷新并发竞态；修复 `sdk/typescript` SSE 解析器在 UTF-8 跨块与无尾换行流下的截断边界，消除 `packages/mcp-npm` 与 `packages/mcp-python` 的命令/校验边角问题。
  - 修复 `cmd/mcp` 与远程 MCP 路径清洗与会话归属边界；加固 `internal/platform/secrets`（KMS/keyring 错误处理与缓存边界）、`auditchain`（零拷贝链校验）与 `egress`/SSRF 校验；加强 `archtest` 静态租户门禁覆盖范围。
  - Helm Chart 生产加固：强制生产 `JWT_SIGNING_KEYS` fail-fast、关闭生产 `hooks.seed.enabled`、注入 `TABLEHOUSE_AUTH_TOKEN`、修复 `LLM_RERANK_MODEL` 与 `values.schema.json`、新增 `app.s3.useWorkloadIdentity`（IRSA）及 Hook Job/`tablehouse` 自定义 CA 挂载；`THIRD_PARTY_NOTICES.md` 与 `docs/licensing.md` 补全 Grafana 12.0.0（AGPL-3.0）、OpenLDAP 与 MPL-2.0 依赖清单。

### Fixed

- **检索、表格问答与 Python 解析服务稳定性修复**：
  - 修复 `services/docreader` 带淡水印/页码的扫描 PDF 误跳过 OCR（非空字符 `<20` 且含大图时触发 OCR）、RapidOCR 结果按 bbox 阅读顺序排序、`.txt`/`.md` GB18030 解码及并发信号量锁问题；加固 `services/tablehouse` 认证中间件、只读 SQL 护栏与资源清理。
  - 修复 `internal/retrieval`、`internal/tableqa`、`internal/conversation`、`internal/embeddingmigration` 与 `internal/pipeline` 中的并发取消、重试预算、参数校验与错误处理边角问题。
  - 修复 `internal/platform/queue`、`ratelimit`、`resilience`、`storage`、`tenantdb` 中的超时、降级与连接清理细节。

### Performance

- **前端国际化按语言懒加载分包**：将原 1,452 行单体 `web/src/i18n.ts` 拆分为共享入口与独立 `zh-CN`/`en-US` 异步分包，主入口国际化代码体积减少约 87%，提升首屏加载性能。

## [0.17.0] - 2026-12-30

### Added

- **D4 连接器插件化与源权限 ACL 映射**:
  - 进程外 HTTP 插件协议（`connector-plugin/v1`）：在 [internal/datasource/plugin_http.go](internal/datasource/plugin_http.go) 与 [internal/datasource/plugin_loader.go](internal/datasource/plugin_loader.go) 实现零新外部依赖的外部连接器独立加载（运维通过 `CONNECTOR_PLUGIN_DIR` / `CONNECTOR_PLUGINS_JSON` 在 `api` 与 `worker` 启动时加载，鉴权密钥仅经 `authSecretEnv` 引用环境变量，禁止覆盖内置类型，全量复用 `Fetcher.DoRequest` SSRF/限流/体积上限护栏）；同步 Helm Chart 与 [internal/confighealth](internal/confighealth) `connectors.plugins` 健康检查；新增 `GET /api/v1/connector-types` 动态返回内置与外部插件元数据。
  - 源权限 ACL 映射与数据库迁移 `0061_d4_connector_acl_mapping`：新增强制 RLS 表 `document_source_acls`（严格 RLS 表总数升至 72 张租户表 + 4 张子表 = 76 张），扩展 `documents.source_acl_enforced`（附部分索引，普通 KB 零开销）、`folder_acl_entries.source_connector_id`/`external_key` 与 `connector_items.acl_hash`。
  - 三态 `aclMode` 同步与全链路强隔离：在 [internal/datasource/acl_mapping.go](internal/datasource/acl_mapping.go) 与 [worker.go](internal/datasource/worker.go) 实现 `knowledge_base`（默认零开销兼容）、`external_group_mapping`（在 `targetFolderId` 上维护连接器托管目录 ACL 且不覆盖管理员手工授权，模式/目录变更或删除时精准回收托管条目）与 `source_item_acl`（支持父子部门继承、SCIM 组自动匹配、显式映射规则与 S3/WebDAV 路径前缀规则、ACL-only 零文件重下增量热更新、未匹配外部标识 Fail-Closed 及 `connector_acl_synced` 审计事件）；在 [internal/authz](internal/authz)、[internal/retrieval](internal/retrieval)、[internal/knowledgeprojection](internal/knowledgeprojection)、[internal/ingestion](internal/ingestion)、[internal/conversation](internal/conversation) 与 [internal/provenance](internal/provenance) 统一强制执行 `source_item_acl`（普通知识库成员不可绕过，仅租户管理员保留治理可见性）。
  - 契约、前端与验收：扩展 `GET /api/v1/connectors/:id/permissions` 返回 `managedFolderGrants`、`itemAclSummary` 与 `unmappedKeys`，同步 OpenAPI（229 条业务路由）、`sdk/typescript` 与 `web/src/api/generated.ts`；在 [DataSourceSettings.tsx](web/src/features/settings/DataSourceSettings.tsx) 新增外部插件动态类型/JSON 配置表单、ACL 映射模式与规则配置及权限映射/未匹配标识告警弹窗；新增 [docs/operations.md](docs/operations.md) §27、更新 [docs/configuration.md](docs/configuration.md) 与 [docs/security.md](docs/security.md)，并新增隔离实栈验收脚本 [scripts/d4_acceptance.sh](scripts/d4_acceptance.sh)（`make d4-acceptance`）。

### Fixed

- 修复 [internal/httpapi/mcp_remote.go](internal/httpapi/mcp_remote.go) 中 Streamable HTTP 建连时在响应头刷新后才绑定 `Mcp-Session-Id` 归属导致的偶发跨租户劫持检测竞态，改为在 `WriteHeader`/`Write` 前同步落盘绑定。

## [0.16.0] - 2026-12-30

### Added

- **B25 本地 bootstrap 管理员（Break-Glass，默认关闭）**:
  - 数据库与配置：新增零新表迁移 `0060_b25_local_bootstrap_admin` 为 `users` 扩展 `auth_source`（`external|local`，默认 `external`）、`password_hash`、`must_change_password`、`password_updated_at` 与部分唯一索引 `users_local_email_uniq`（RLS 表数维持 75 张）；新增默认关闭配置 `LOCAL_ADMIN_LOGIN_ENABLED=false`、`LOCAL_ADMIN_LOGIN_RATE_LIMIT_PER_MINUTE=5`、`LOCAL_ADMIN_PASSWORD_MIN_LENGTH=12`，同步 Helm Chart（[values.yaml](deploy/helm/rag-platform/values.yaml) / [values.schema.json](deploy/helm/rag-platform/values.schema.json) / [configmap.yaml](deploy/helm/rag-platform/templates/configmap.yaml)）与 [internal/confighealth](internal/confighealth) 开启态警告检查。
  - Break-Glass CLI 与身份隔离：新增 [cmd/adminctl](cmd/adminctl/main.go)（打入主镜像 `/usr/local/bin/adminctl`），支持 `bootstrap`、`reset-password` 与 `status` 子命令（强制 `--password-stdin` 或 `--generate-password`，禁止明文 `--password` 参数）；在 [internal/identity/local_admin.go](internal/identity/local_admin.go) 实现 Argon2id（`64 MiB / t=3 / p=4`）口令哈希、防时序枚举校验、强口令校验与跨租户历史会话原子撤销；在 OIDC/LDAP 邮箱解析中排除 `auth_source='local'` 防止账号劫持，且关闭 `LOCAL_ADMIN_LOGIN_ENABLED` 即刻拒绝所有现存本地会话。
  - HTTP 契约、限流、强制首登改密与审计：新增 `POST /api/v1/auth/local/login` 与 `POST /api/v1/auth/local/change-password`（同步 OpenAPI、`sdk/typescript` 与 `web/src/api/generated.ts`），默认关闭时返回 `404`；开启后实施 IP+邮箱双键前置限流（`429` + `Retry-After`）、服务端 `403 password_change_required` 中间件/刷新拦截（首登改密前仅放行 `/me`、`/auth/local/change-password`、`/auth/logout`）及全链防篡改审计（`local_admin_bootstrapped`/`local_admin_login`/`local_admin_password_changed`/`local_admin_password_reset`）。
  - 前端最小闭环与文档：在 [LoginPage.tsx](web/src/pages/LoginPage.tsx) 仅于 `localAdminEnabled=true` 时显示本地管理员密码登录表单（无注册/邀请/找回密码），新增 [ForcePasswordChangeView.tsx](web/src/components/ForcePasswordChangeView.tsx) 承接首登强制改密，同步 `zh-CN`/`en-US` 文案、[docs/operations.md](docs/operations.md) §26、[docs/configuration.md](docs/configuration.md)、[docs/security.md](docs/security.md) 与隔离实栈验收脚本 [scripts/b25_acceptance.sh](scripts/b25_acceptance.sh)（`make b25-acceptance`）。

- **B26 标准问答 FAQ 证据条目**:
  - 复用既有标准知识库、标签与入库/连接器/预览链路（不新增 FAQ 知识库类型与顶层路由）：新增迁移 `0059_b26_upload_session_tags` 为 `upload_sessions` 增加 `tag_ids JSONB` 列，在直传上传（`tag_ids`/`tag_names`）、B30 分片上传会话（`tagIds`/`tagNames`）与 B7b 数据源连接器（`config.targetTagNames`）事务内原子绑定标签（自动创建缺失知识库标签），并在 `GET /documents/:id` 与 `GET /documents/:id/status` 返回文档标签。
  - 新增严格 $O(n)$ FAQ 成对切分器 [internal/ingestion/faq_chunker.go](internal/ingestion/faq_chunker.go)：当文档带有 `faq` 标签（大小写无关）时自动解析表格型（CSV/XLSX/ET/Markdown 表格，支持转义 `\|` 与空列，且跳过 FAQ 表生成冗余 `TableAsset`）、显式 `Q:/A:` / `问：/答：` 状态机与 Markdown 标题问答三类结构，产出 `source_path=faq:pair:...` 一等证据条目（`index_role=both`、`table_asset_id=NULL`），可完整进入混合检索、引用校验、M3 拒答与 B24 不可变分块修订；解析为 0 条时自动回退标准 `RuneChunker`。
  - 检索与问答支持：在 [internal/retrieval](internal/retrieval) 暴露 `evidenceKind=faq_pair`，并在 [planner.go](internal/retrieval/planner.go) 与 [retrieval_channels.go](internal/knowledgeprojection/retrieval_channels.go) 中对带 `tagIds` 的查询保持纯证据通道以防止未打标 Wiki/图谱投影绕过标签过滤；在 [internal/platform/search/expand.go](internal/platform/search/expand.go) 跳过 `faq:` 片段双向邻块扩展与单段 FAQ 父块回补（防止跨问答串味及 B24 修订后拉回旧父块）；在 [internal/conversation](internal/conversation) 问答入口新增可选 `tagIds` 过滤（严守既有租户/知识库/文件夹 ACL 边界，仅在授权范围内收窄，带标签过滤时关闭无标签表兜底与 toolMode）。
  - 契约与前端体验：同步 OpenAPI、`sdk/typescript` 与 `web/src/api/generated.ts`；新增 [web/src/utils/faq.ts](web/src/utils/faq.ts) 与测试；在文档列表新增「导入 FAQ」（含 CSV/Markdown 模板下载，复用 B30 上传队列）、文档详情页新增 FAQ 问答卡片视图、B24 修订编辑与最新修订 CSV/Markdown 导出、聊天面板新增可选知识库标签过滤、数据源设置新增默认标签配置；同步 [docs/operations.md](docs/operations.md) §25 与隔离实栈验收脚本 [scripts/b26_acceptance.sh](scripts/b26_acceptance.sh)（`make b26-acceptance`）。

### Fixed

- 修复 [internal/platform/vector/search.go](internal/platform/vector/search.go) 中 `vectorTagFilter` 缺少尾随换行符导致带 `tagIds` 向量召回拼接出 `$NORDER BY`（PostgreSQL `SQLSTATE 42601`）的既有缺陷，并补充回归单测。
- 修复 [internal/ingestion/preview.go](internal/ingestion/preview.go)（`documentTags`）与 [internal/ingestion/tags.go](internal/ingestion/tags.go)（`hasFAQTag`）在 `TENANT_RLS_MODE=enforce` 下因独立 `.Scan()` 未包裹在 `tenantdb.InTx` 中而未设置 `app.tenant_id` 导致标签查询静默返回空结果的缺陷。

## [0.15.0] - 2026-12-30

### Added

- **B31 国密算法（SM2/SM3/SM4）与信创适配**:
  - 新增纯 Go 密码敏捷层 [internal/platform/cryptoagile](internal/platform/cryptoagile)（引入 MIT 协议 `github.com/emmansun/gmsm v0.45.7`，零外部 C 依赖，完整通过 GM/T 0002 / 0003 / 0004 / 0009 标准测试向量与并发单测），支持通过 `CRYPTO_PROFILE=standard|sm` 零迁移切换国密套件。
  - 在 [internal/platform/secrets](internal/platform/secrets) 与 [internal/platform/storage](internal/platform/storage) 实现 `SM4-GCM` 凭据加密（`v2-sm4:` / `v3-sm4:`）、`KMS_PROVIDER=sm2`（SM2 C1C3C2 DEK 封装与密钥 ID 强校验、明文 DEK 内存清零）、以及 `S3_SSE_MODE=sm4` 流式分块 SM4-GCM 对象加密（`RAGSM401` 64 KiB 帧，$O(n)$ 时间 / $O(1)$ 内存，兼容大文件分片上传与历史明文透明读取）；同步适配 `tablehouse` 的 `S3_SSE_MODE=sm4` 降级策略。
  - 在 [internal/platform/persistence/auditchain.go](internal/platform/persistence/auditchain.go)、[internal/provenance](internal/provenance) 与 [internal/legalhold/ediscovery_service.go](internal/legalhold/ediscovery_service.go) 接入 `SM3` / `HMAC-SM3` 审计哈希链（复用既有 `VARCHAR(64)` 字段，支持历史 SHA-256 与新 SM3 混合链校验）、`SM2-with-SM3` 审计链锚点与 PROV-O / 审计导出签名及 eDiscovery `manifest.sm3`；新增零第三方依赖 Python 离线验签工具 [scripts/gm_verify.py](scripts/gm_verify.py) 并扩展 [scripts/verify_audit_export.py](scripts/verify_audit_export.py) 与 [scripts/verify_provo_export.py](scripts/verify_provo_export.py)。
  - 扩展 `/api/v1/compliance/status` 密码算法态势（同步 OpenAPI、`sdk/typescript`、`web/src/api/generated.ts`、Helm Chart 与前端 [ComplianceHardeningTab.tsx](web/src/features/admin/ComplianceHardeningTab.tsx) 展示）；新增可选 GM/T 0024（TLCP 1.1）双证书 Tengine+Tongsuo 网关模板（[deploy/tls/gm/](deploy/tls/gm/)）、证书签发与握手验真脚本、信创文档 [docs/xinchuang-and-gm.md](docs/xinchuang-and-gm.md) 及实栈验收 [scripts/b31_acceptance.sh](scripts/b31_acceptance.sh)（`make b31-acceptance`）。

### Security

- 将 `tablehouse` 依赖 [services/tablehouse/requirements.txt](services/tablehouse/requirements.txt) 中的 `pyarrow` 从 `23.0.1` 升级至 `26.0.1`，修复 Trivy 扫描告警的 `CVE-2026-111497`（CRITICAL，Google Brotli Decoder 越界写），并同步更新 [docs/licensing.md](docs/licensing.md)。

## [0.14.0] - 2026-12-30

### Added

- **B6-d 部门树 / 组织主体（含 SCIM / OIDC / LDAP 组联动与目录 ACL 向下继承）**:
  - 新增迁移 `0058_b6d_departments_org_principals`：新增全 RLS 强制隔离表 `departments`（租户级 materialized-path 组织树，深度上限 12、同级重名唯一、可选绑定唯一 `external_group_key`）与 `department_members`（多对多归属、`source ∈ manual|scim|oidc|ldap` 来源隔离），租户 RLS 表总数升至 71 张租户表 + 4 张子表 = 75 张；平滑演进 `folder_acl_entries` 增加 `principal_type ∈ user|department|group` 与 `principal_id`（保留 `user_id` 外键级联与 PG 归一化触发器，100% 向后兼容 B6-c 既有调用）。
  - 在 [internal/identity/departments.go](internal/identity/departments.go) 实现部门树 CRUD / 移动子树单语句集合式路径重写（`persistence.LockTenantXact` 并发互斥、防环/防超深/非空禁止删除）与批量成员管理（全端点拒绝 `api_key` 枚举/写入），并贯通 SCIM 2.0 `Groups` 实时同步、OIDC 登录与 LDAP 登录/同步（含 LDAP DN CN 提取）——批量对账对应 `source` 行、零 N+1 且绝不覆盖手工归属成员；成员移出、部门/SCIM 组删除同事务清理关联成员与目录 ACL 并即时触发 `BumpRevision`。
  - 在 [internal/authz](internal/authz) 与 [internal/knowledgebase/folder_acl.go](internal/knowledgebase/folder_acl.go) 实现严格 $O(n)$ Casbin `g` 传递投影与 `PostgresScopeStore` 祖先部门路径解析（无递归 SQL、零 N+1），授予父部门文件夹权限时所有子部门成员自动继承读/写能力，且兼容直接授予 `group`（SCIM 组）主体，撤权在下一次请求立即返回 `403`；同步适配 [internal/accessreview](internal/accessreview) B33 访问复核快照与撤销。
  - 新增 8 条组织管理路由（`/api/v1/departments` CRUD & 成员管理、`/api/v1/identity/groups`，OpenAPI 共 226 条业务路由）并向后兼容升级 `/api/v1/folders/{folderID}/acl` 接口；前端管理台新增「组织架构」页签 [DepartmentsTab.tsx](web/src/features/admin/DepartmentsTab.tsx)，升级 [FolderACLModal.tsx](web/src/features/settings/FolderACLModal.tsx) 与 [MembersSettings.tsx](web/src/features/settings/MembersSettings.tsx) 支持按个人/部门/IdP 组授权并补齐中英文国际化与审计枚举；新增隔离实栈验收脚本 [scripts/b6d_acceptance.sh](scripts/b6d_acceptance.sh)（`make b6d-acceptance`）。

### Fixed

- **CI `e2e` 与无障碍回归修复**:
  - 调整管理台「审计」页布局，将 [ProvenanceAuditCard](web/src/features/admin/ProvenanceAuditCard.tsx) 置于审计记录表格卡片下方（与成员页 `ScimTokensCard` 一致）并补齐表单 `aria-label`，修复桌面端审计表高度越界导致的 `responsive.spec.ts` 失败。
  - 收紧管理台桌面端 `.admin-tabs` 间距与中窄桌面图标显隐，使全部 10 个组织管理页签在 1280px 视口下单行完整展示且不触发 Ant Design 折叠溢出按钮落入 `role="tablist"`，修复 `accessibility.spec.ts` 的 WCAG 2.1 AA `aria-required-children` 报错。
  - 将 [web/vite.config.ts](web/vite.config.ts) Vitest `testTimeout` 提升至 `15000ms`，消除 CI 高负载下前端单测偶发 5s 超时。

## [0.13.0] - 2026-12-30

### Added

- **B18 证据链审计增强（W3C PROV-O 导出 + 按时间点证据快照查询）**:
  - 新增零迁移、纯 Go 标准库的 [internal/provenance](internal/provenance) 领域包：在 `tenantdb.MustScoped` 下以 ≤10 次批量 `IN` 查询（无 N+1、严格 $O(n)$）重建完整谱系 `answer → generation_activity → citation → chunk(rev)/table_span → document_version → evidence_package + pipeline_run(stages) → document → connector_item + audit_log(chainSeq/entryHash)`，覆盖 B24 分块修订漂移（`chunk_edited`）、新版本发布（`new_version_published`）、软删（`document_deleted`）、B32 `metadata_only` 保留脱敏（`content_purged`，即使 `includeText=true` 亦强制脱敏分块正文、引用摘录与受影响回答正文）、硬删除桩节点（`purged`）及 M3 拒答（0 引用）场景。
  - 新增 W3C PROV-O 双格式确定性序列化器（JSON-LD `application/ld+json` 与 RDF/Turtle `text/turtle`）与结构/引用闭合校验器；复用 B8 `AuditChainSigner` 对导出字节流签发 `X-Provenance-SHA256`、`X-Provenance-Signature`（支持 `sha256` 与 `hmac-sha256`）、`X-Provenance-Algorithm`、`X-Provenance-Key-ID`、`X-Provenance-Node-Count` 响应头，默认 `includeText=false`；提供零第三方依赖离线验签与 PROV-O 结构校验工具 [scripts/verify_provo_export.py](scripts/verify_provo_export.py)。
  - 新增按时间点证据快照查询与双格式导出（`GET /api/v1/provenance/snapshots?knowledgeBaseId=&at=&documentId=&format=`），还原 `at` 时刻有效文档、历史 `DocumentVersion`（兼容已 `superseded`/`deleted` 历史版本，排除 `FAILED`/操作员中止版本）、`EvidencePackage`、`PipelineRun` 与单文档级 `ChunkRevision` 快照并对比当前漂移状态。
  - 新增 3 条受控 API 路由（`GET /api/v1/provenance/answers/{messageId}`、`GET /api/v1/provenance/answers/{messageId}/export`、`GET /api/v1/provenance/snapshots`）与 `provenance_export`/`provenance_snapshot` 审计记录，执行双层 RBAC（管理员全租户可查导出、普通成员仅限本人会话且须具备 KB `read`、查快照 403、跨租户 404）；同步 OpenAPI（218 条业务路由）、`sdk/typescript` 与 `web/src/api/generated.ts`。
  - 前端对话页新增回答级证据链抽屉 [ProvenanceDrawer](web/src/components/ProvenanceDrawer.tsx)（漂移横幅、引用→版本→流水线→连接器全链、审计链锚点、`includeText` 开关及 JSON-LD/Turtle 一键下载），管理台「审计」页新增 [ProvenanceAuditCard](web/src/features/admin/ProvenanceAuditCard.tsx)（按消息 ID 回查答案证据链 + 按知识库/时间点查询与导出历史快照），并新增隔离实栈验收脚本 [scripts/b18_acceptance.sh](scripts/b18_acceptance.sh)（`make b18-acceptance`）。

## [0.12.0] - 2026-12-30

### Added

- **B7b 连接器广度（金融/企业数据源优先）**:
  - 解耦 `internal/datasource` 连接器端口并支持零迁移扩展：新增只读连通性测试接口 `POST /api/v1/connectors/{id}/test`（审计 `test` 动作）、可选目标目录 `targetFolderId`（同步文档自动归入目标文件夹并继承 B6-c 目录 ACL）、新增凭据类型 `header`（防保留头注入 + 严格同源隔离）与 `s3_static`（沿用 B8 KMS/AES-GCM 加密，永不回显）、SSRF 拨号层恒阻断云元数据地址、支持显式 `deleted: true` 与 B32 法律保留容错 tombstone（受保留文档保持 `ACTIVE` 并记录单条失败，其余文档正常 tombstone 并将同步运行标记为 `PARTIAL`）。
  - 新增 3 类面向金融/企业内网的连接器（严格 $O(n)$ 单遍/有界遍历，无新增重第三方 SDK）：
    - `s3`（`S3Connector`）：兼容 MinIO / Ceph / 阿里云 OSS / 华为云 OBS，支持流式有界 `ListObjects`、`ETag` 增量跳过、`includeExtensions`/`excludePrefixes` 与 `skipUnsupportedFiles`。
    - `enterprise_dms`（`EnterpriseDMSConnector`）：内置 `generic_rest`、泛微 Ecology OA（`weaver_oa`）、蓝凌 EKP OA（`landray_oa`）、Documentum REST（`documentum_rest`）4 套字段映射预设，支持 `cursor`/`page`/`offset` 分页、游标防环、去重、`downloadUrlTemplate` 与显式删除标志。
    - `webdav`（`WebDAVConnector`）：纯标准库 RFC 4918 `PROPFIND Depth: 1` + `GET`，有界迭代 BFS、防符号链接循环、目录级排除剪枝与 `ETag|LastModified` 增量同步。
  - 前端 `DataSourceSettings` 升级为完整数据源管理工作台（4 类连接器新建/编辑表单、OA/ECM 预设、只写凭据配置、`FolderTreeSelect` 目标目录选择、连接测试、启停/删除与运行明细标签）；同步 OpenAPI（215 条业务路由）、`sdk/typescript` 与 `web/src/api/generated.ts`、双语国际化与隔离实栈验收脚本 `scripts/b7b_acceptance.sh`（`make b7b-acceptance`）。

- **B8 合规加固（金融最小合规集）**:
  - **静态加密与 KMS 信封封装**：新增 `internal/platform/secrets/kms.go`（支持 `local` / HashiCorp Vault Transit / 通用 HTTP KMS Proxy），在 `secrets.Cipher` 实现 `v3:` 信封加密（有界 DEK 缓存、兼容读取历史 `v1`/`v2` 密文、$O(1)$ `NeedsRotation`、探活检查）与租户 `owner` 专属批量凭据重封装接口 `POST /api/v1/compliance/kms/rotate-credentials`；`internal/platform/storage/s3.go` 与 `services/tablehouse/main.py` 接入 `S3_SSE_MODE=none|s3|kms`（`SSE-S3`/`SSE-KMS`，不破坏浏览器预签名分片直传）。
  - **防篡改审计哈希链与签章导出**：新增迁移 `0057_b8_compliance_hardening`（为 `audit_logs` 增加 `chain_seq`/`prev_hash`/`row_hash`/`chain_alg`/`chain_kid` 与 PostgreSQL `audit_logs_immutable` 不可变触发器；新增 `audit_chain_heads`、`audit_chain_checkpoints`、`dlp_policies`、`tenant_egress_policies` 四张全 RLS 隔离表，共 69 租户表 + 4 子表 = 73 张 RLS 表）；默认开箱 `sha256` 哈希链并在配置 `AUDIT_HMAC_KEY` 时渐进升级至 `hmac-sha256`（继续无缝校验历史 `sha256` 记录）；新增 $O(n)$ 游标分页全链校验 `POST /api/v1/audit/verify`、附带 SHA-256 与签名响应头的流式导出 `GET /api/v1/audit/export`（JSONL/CSV）以及独立离线验签脚本 `scripts/verify_audit_export.py`。
  - **PII/DLP 脱敏与阻断**：新增 `internal/dlp` 线性时间 RE2 引擎（内置 GB 11643 身份证校验码、手机号、Luhn 银行卡、邮箱、GB 32100 统一社会信用代码、常见密钥令牌及自定义正则，定长 $k$-路小顶堆归并 + 单遍 `strings.Builder` 严格 $O(n)$ 替换，`audit_only`/`mask`/`block` 三模式），贯通文档入库（按文档单批汇总避免审计写放大）、B24 分块手工编辑/历史回滚防旁路、检索查询与回答/引用输出全链路，支持租户默认 + 知识库级覆写与试跑接口 `POST /api/v1/compliance/dlp/test`，阻断返回稳定错误码 `422 dlp_blocked` 且审计/指标零原文泄漏。
  - **模型 Egress 白名单与 SSRF/DNS-Rebinding 防护**：新增 `internal/platform/egress`（预编译 $O(1)$ 精确域名表 + 通配后缀/CIDR、部署基线与租户策略只缩不扩交集、自定义 `DialContext` 解析后逐 IP 校验 + 重定向复核 + 恒阻断云元数据 IP `169.254.169.254/32`、`100.100.100.200/32`、`fd00:ec2::254/128`），全量接入 `llm/remote`、`ingestion/embedder`、`rerank/remote`、`netprobe` 与 `modelregistry` 保存期校验，拒绝返回 `403 egress_denied`。
  - **控制面、可观测性与合规基线**：管理台新增「合规加固」页签并在「审计」页签集成一键链校验与签章 JSONL/CSV 导出；`confighealth` 新增 4 项合规健康检查；Prometheus 新增 3 条合规告警（`RagAuditChainTampered`、`RagModelEgressBlocked`、`RagDLPBlockedSpike`）；同步 OpenAPI（214 条业务路由）、`sdk/typescript` 与 `web/src/api/generated.ts`、`.env.example`、Helm Chart、`docs/security.md`、`docs/configuration.md`、等保 2.0 三级 / ISO 27001 差距评估文档 `docs/compliance-assessment.md` 及隔离实栈验收脚本 `scripts/b8_acceptance.sh`（`make b8-acceptance`）。

## [0.11.0] - 2026-12-29

### Added

- **B22-C MCP 连接扩展（远程 HTTP/SSE + 跨库联邦检索 + 受控写操作工具）**:
  - 抽离共享无 DB/Gin 依赖的 `internal/transport/mcpserver` 协议层，统一驱动本地 `cmd/mcp`（stdio）与服务端托管远程 MCP 端点（Streamable HTTP `POST/GET/DELETE /api/v1/mcp`、兼容 Legacy SSE `GET/POST /api/v1/mcp/sse`），零重复维护工具 Schema、Resources、Prompts 与策略中间件。
  - 远程 MCP 端点强制显式 `Authorization: Bearer` 鉴权（拒绝 Cookie 与开发头）、浏览器 `Origin` 校验、有界会话表将 `Mcp-Session-Id`/SSE `sessionid` 绑定至创建租户与凭据（防跨租户/跨 Key 会话劫持 `403`）、每次调用实时复核吊销状态（吊销即 `401`）、支持 `MCP_REMOTE_STATELESS=true` 无状态 HA 模式，并复用租户/按 Key 限流与 `mcp_tool_invocations` / Prometheus 可观测链路。
  - 跨库联邦检索：`POST /api/v1/search` 与新增 MCP 工具 `search_federated` 支持 `knowledgeBaseIds`（单次上限 20 库，缺省检索授权全库）、$O(n)$ 每库配额 `maxPerKnowledgeBase`、可选跨库内容去重 `dedupeAcrossKnowledgeBases`、`knowledgeBaseCounts` 来源计数及多库 `coverageNotices` 批量查询；逐库 fail-closed 授权且隔离 `search` / `search_federated` 白名单防旁路。
  - 受控写操作工具（默认关闭）：新增导航只读工具 `list_folders`/`list_tags` 与 7 个受控写工具（`upload_document` 内联 UTF-8 文档上限可配、`create_folder`、`move_documents`、`create_tag`、`tag_documents`、`untag_documents`、`set_folder_acl`，明确不暴露删除工具），强制 5 层 fail-closed 防线（`MCP_WRITE_TOOLS_ENABLED` 默认 `false` + 独立能力位 `mcp:write` + 业务能力位 + `allowedMcpTools` + 协议级 `confirm=true` 二次确认，缺省仅返回预览不落库）。
  - Web 工作台 `/mcp` 接入页新增远程 Streamable HTTP / Legacy SSE / 本地 stdio 接入模式切换、服务端 MCP 状态徽章、受控写操作显式开关与确认弹窗、远程握手自检及全部 21 个工具与 `mcp:write` 能力位双语国际化；同步 OpenAPI（203 条业务路由）、`web`/`sdk/typescript` 生成类型、`.env.example`、Helm Chart、`docs/mcp.md` 与隔离实栈验收脚本 `scripts/b22c_acceptance.sh`（`make b22c-acceptance`）。

## [0.10.0] - 2026-12-29

### Added

- **B33 访问复核与权限导出**:
  - 新增迁移 `0055_b33_access_reviews`（`access_review_campaigns`、`access_review_items` 全 RLS 租户隔离表）与 `internal/accessreview` 服务，支持按租户/知识库创建周期性复核活动并一次批量快照成员角色、知识库成员、目录 ACL、API Key（含 `capabilities`/`knowledgeBaseIds`/`allowedMcpTools`/`expiresAt`/`lastUsedAt`，零明文/哈希）与 SCIM 令牌。
  - 提供只读失效/高权限风险清单（`GET /api/v1/access-reviews/findings`：识别长期未登录用户、长期未使用 Key、无主知识库、单一所有者与高权限角色/密钥，不自动撤权）、逐项确认/例外（强制原因与未来到期日）/即时撤销（同事务清理权限并吊销会话与 Key、即时 `BumpRevision`）以及租户隔离 JSON/CSV 导出（含电子表格公式注入中和与审计记录）。
  - 管理台新增「访问复核」页签并完成全枚举中英文国际化，运维 API Key 列表补全知识库范围列与创建期知识库范围/过期天数配置，新增隔离实栈验收脚本 `scripts/b33_acceptance.sh`（`make b33-acceptance`）。
- **B32 法律保留、数据保留策略与 eDiscovery 导出**:
  - 新增迁移 `0056_b32_legal_holds_ediscovery`（`legal_holds`、`retention_policies`、`ediscovery_exports` 全 RLS 租户隔离表及 `documents.metadata_only`/`purged_content_at`）与 `internal/legalhold` 服务及 `GuardedObjectStore` 存储删除守卫。
  - 在 API 删文档、递归删目录、删知识库、强清、连接器外部墓碑、Worker `PurgeExpired` 及对象存储 `Delete`/`DeletePrefix` 全路径强制校验活跃法律保留，命中时返回稳定错误码 `409 legal_hold_active` 并写拒绝审计；支持单人解除与可选双人复核解除（`RELEASE_PENDING` 期间继续拦截、禁止同人自批）。
  - 支持租户默认与知识库级保留天数、`delete` / `keep_metadata_only` 到期策略及可选自动到期（租户规则自动排除 KB 级覆盖）；新增 Asynq 异步任务 `compliance.ediscovery.export.v1` 单遍流式打包 JSONL 元数据、原文件、解析文本、版本链、引用、相关审计、范围声明及逐文件 `manifest.sha256` 到对象存储，签发短期 HMAC 下载链接（`EDISCOVERY_DOWNLOAD_TTL_SECONDS`、`EDISCOVERY_EXPORT_TTL_HOURS`，同步接入 `.env.example` 与 Helm Chart）并严格按请求人 `FilterReadable` 过滤未授权文档。
  - 管理台新增「法律保留」页签（保留管理、保留策略配置与 eDiscovery 导出下载）并补齐跨源下载 `Access-Control-Expose-Headers: Content-Disposition, X-Bundle-SHA256` 与文件名兜底，OpenAPI（198 条业务路由）与 `web`/`sdk/typescript` 生成类型同步无漂移，新增隔离实栈验收脚本 `scripts/b32_acceptance.sh`（`make b32-acceptance`）。

## [0.9.0] - 2026-12-29

### Added

- **B3-B2 SCIM 2.0 身份供给（Okta / Microsoft Entra ID / Keycloak）**:
  - 新增迁移 `0054_b3b2_scim_provisioning`（`scim_tokens`、`scim_users`、`scim_groups`、`scim_group_members` 四张全 RLS 租户隔离表）与 `SCIM_ENABLED` / `SCIM_GROUP_ROLE_MAP` / `SCIM_DEFAULT_ROLE` 配置项（同步接入 `.env.example` 与 Helm Chart）。
  - 在 `internal/identity` 与 `internal/httpapi` 落地专用租户级 SCIM Bearer Token 管理（`GET/POST/DELETE /api/v1/scim/tokens`，仅限会话鉴权的租户 Owner/Admin）与 RFC 7643/7644 `/api/v1/scim/v2` 端点（`ServiceProviderConfig`、`ResourceTypes`、`Schemas`、`Users`、`Groups`，含安全白名单 `filter`、全量 `PUT` 与兼容 Okta/Entra ID 的增量 `PATCH`）。
  - 实现组到租户角色最高权限实时同步、降级/停用/离职同事务清理租户与知识库/文件夹权限并即时撤销 `auth_sessions` 与用户 `api_keys`、阻止 OIDC/LDAP 复活已停用账号、最后一名租户 `owner` 防锁死保护及完整 `audit_logs` 审计，OpenAPI 与 `web`/`sdk/typescript` 生成类型同步无漂移。
  - 管理台「成员」页签新增 `ScimTokensCard`（SCIM Base URL 复制、一次性令牌签发与吊销）与 SCIM 审计枚举双语标签，新增隔离 PostgreSQL + `TENANT_RLS_MODE=enforce` 实栈验收脚本 `scripts/b3b2_scim_acceptance.sh`（`make b3b2-acceptance`）。

## [0.8.0] - 2026-12-29

### Added

- **B2 Kubernetes / Helm 交付**:
  - 在 `deploy/helm/rag-platform` 新增官方 Helm v3 Chart（`values.yaml`、`values.schema.json`、`values-prod.yaml`、`values-airgap.yaml`），覆盖 `api`、`worker`、`docreader`、`tablehouse` 与可选 `web` 的只读非 root 安全上下文、`startup`/`liveness`/`readiness` 探针、`preStop` 零中断滚动升级、`pre-install`/`pre-upgrade` 迁移/回填/种子 Hook、`policy/v1` PDB、`autoscaling/v2` HPA、`networking.k8s.io/v1` 最小权限 `NetworkPolicy`（`docreader` 强制 `egress: []` 零出站且零 Secret 注入）、SSE 友好 `Ingress` 及可选 `ServiceMonitor`/`PrometheusRule`；生产模式（`app.env=production`）在模板渲染期强制校验 `secrets.existingSecret` 与 `app.tenantRlsMode=enforce`。
  - 新增 `WORKER_HEALTH_ADDR`（[config.go](internal/config/config.go)、[cmd/worker/health.go](cmd/worker/health.go)）为 `worker` 提供可选 `/healthz` 与 `/readyz` HTTP 探针；[cmd/seed/main.go](cmd/seed/main.go) 新增事务级 PostgreSQL advisory lock 保证多副本初始化并发安全；新增基于 `nginx-unprivileged` 的非 root 只读前端生产镜像 [web/Dockerfile.prod](web/Dockerfile.prod)。
  - 新增 [scripts/helm_lint.sh](scripts/helm_lint.sh)（`make helm-lint`，接入 CI `verify`）与标准 k3s 实集群端到端验收脚本 [scripts/b2_helm_acceptance.sh](scripts/b2_helm_acceptance.sh)（`make b2-acceptance`，覆盖一键部署、探针/PDB/HPA/NetworkPolicy/业务冒烟、`helm upgrade` 与 `helm rollback`），并新增部署手册 [docs/kubernetes.md](docs/kubernetes.md)。

## [0.7.0] - 2026-12-29

### Added

- **B42 国产 WPS 格式支持与纯内网离线轻量 CPU OCR 备选**:
  - 在 [formats](internal/contracts/formats/formats.go) 与前端上传控件注册国产 WPS 三格式（`.wps` / `.et` / `.dps`，共 15 种格式，`PARSER_VERSION=docreader-b42-v1`）；在只读沙箱 [docreader](services/docreader/docreader_pkg/wps_parsers.py) 落地 ZIP/OOXML 封装与历史 OLE2 二进制/RTF/HTML WPS 解析（抽取正文、结构化表格、BIFF8 `.et` 表格流式入 `tablehouse` 与内嵌图片，并终态拒绝加密文档 `encrypted_document`）。
  - 在 [docreader.proto](contracts/proto/docreader/v1/docreader.proto) 新增 `RecognizePage` gRPC 接口，在 [offline_ocr.py](services/docreader/docreader_pkg/offline_ocr.py) 实现可插拔纯内网 CPU OCR（镜像默认内置 Apache-2.0 Tesseract 5 + `chi_sim`/`eng` 离线模型，支持可选 `INSTALL_RAPIDOCR=1` 扩展），运行时不联网、零 GPU、零 Token 消耗。
  - 新增 `OCR_OFFLINE_MODE`（`off` / `fallback` / `only`）、`OCR_OFFLINE_ENGINE`、`OCR_OFFLINE_LANGUAGES` 配置及组织级热切换 `mode=offline`（[vision.go](internal/modelregistry/vision.go)、[ModelProvidersTab](web/src/features/models/ModelProvidersTab.tsx)）；在 [ocr.go](internal/ingestion/ocr.go) 与 [ocr_review.go](internal/ingestion/ocr_review.go) 完整复用 `ocr_cache`、`page_coverage`、B41 预算/降级审计与 `OcrReviewDrawer` 逐页复核/单页重跑，并新增 [b42_acceptance.sh](scripts/b42_acceptance.sh)（`make b42-acceptance`）。
- **B41 模型成本预算告警与 Chat/OCR 模型 Fallback 链**:
  - 新增迁移 `0053_b41_model_budgets_and_fallbacks`：为 `model_catalog_entries` 增加内部估算单价提示（`input_cost_per_million_usd` / `output_cost_per_million_usd`，仅用于成本治理与预警，非商业计费），为 `knowledge_bases` 增加有序备用链（`chat_fallback_models` / `ocr_fallback_models`），并新增全 RLS 强制隔离表 `model_budget_policies` 与 `model_usage_events`（注册进 [tables.go](internal/platform/tenantdb/tables.go)，`worker` 保留清理 ≥90 天）。
  - 在 [modelregistry](internal/modelregistry/budgets.go)、[fallbacks.go](internal/modelregistry/fallbacks.go)、[resilience](internal/platform/resilience/resilience.go)、[conversation](internal/conversation/fallback.go) 与 [ingestion](internal/ingestion/ocr.go) 实现组织/知识库日/月 Token 与估算费用统计、预警阈值与可选硬上限（HTTP `429 quota_exceeded`），以及 Chat / OCR / Table QA 在预检失败、429 或首包前 5xx/熔断时的有序透明降级与 `model_fallback` 审计；落地 `turnOutputGuard` 硬护栏确保一旦输出正文字节或 `tool_call` 事件后绝不跨模型重放。
  - 新增 `/api/v1/ops/model-usage` 与 `/api/v1/ops/model-budgets`（GET/PUT/DELETE）端点、Prometheus 告警规则（`RagModelBudgetWarning`、`RagModelBudgetExceeded`、`RagModelFallbackActive`），更新 OpenAPI/TS SDK 与 Web 工作台（[ModelProvidersTab](web/src/features/models/ModelProvidersTab.tsx)、[ModelSettings](web/src/features/settings/ModelSettings.tsx)、[OpsBudgetsTab](web/src/features/ops/OpsBudgetsTab.tsx)）并新增 [b41_acceptance.sh](scripts/b41_acceptance.sh)（`make b41-acceptance`）。
- **B43 MCP 细粒度工具白名单 (`allowedMcpTools`)**:
  - 新增迁移 `0052_b43_api_key_allowed_mcp_tools`（`api_keys.allowed_mcp_tools` 默认 `'[]'`，向后兼容旧 Key）与共享闭合工具集包 [mcptools](internal/contracts/mcptools)，并在 [identity](internal/identity/service.go) 与 [contracts/httpapi](contracts/httpapi/types.go) 校验、存储和暴露该白名单。
  - 在 [httpapi](internal/httpapi/middleware.go) 与 [authz](internal/authz/audit.go) 为非空允许列表执行路由级 + 请求头双向拦截，拒绝未授权或伪造工具调用（403）、写入 `audit_logs`（`action=mcp_tool`）并透出至 `/ops/mcp/connections`；[cmd/mcp](cmd/mcp) 经 `/api/v1/me` 动态按白名单裁剪 `tools/list` 露出并在 `tools/call` 确定性拒绝越权调用（单库 Key 免 `list_knowledge_bases` 权限自动从 `/me` 解析 KB）。
  - Web 工作台 [McpPage](web/src/pages/McpPage.tsx)、[OpsApiKeysTab](web/src/features/ops/OpsApiKeysTab.tsx) 与 [OpsMcpTab](web/src/features/ops/OpsMcpTab.tsx) 接入白名单配置、只读检索预设、`/me` 自检适配与运维标注；新增 [b43_acceptance.sh](scripts/b43_acceptance.sh)（`make b43-acceptance`）。
- **B3-B1 OIDC 组/角色 Claim 映射**:
  - 新增 `OIDC_GROUP_CLAIMS`（逗号分隔路径，默认 `groups,roles,realm_access.roles`，支持 Okta `groups`、Azure AD/Entra `roles`/`groups` 与 Keycloak `realm_access.roles`/`resource_access.<client>.roles` 等嵌套及字面路径）、`OIDC_GROUP_ROLE_MAP`（分号分隔 `group=role`，取最高权限角色 `owner > admin > member > viewer`）与 `OIDC_DEFAULT_ROLE` 配置及启动校验（[internal/config](internal/config)）。
  - 抽取共享角色映射辅助 [roles.go](internal/identity/roles.go)，扩展 [oidc.go](internal/identity/oidc.go) 与 [service.go](internal/identity/service.go) / [application.go](internal/app/application.go)（接入 `authorization.BumpRevision`）：配置 `OIDC_GROUP_ROLE_MAP` 时按 claim 开通或同步更新成员角色，角色降级同事务撤销既有 `auth_sessions` 并写 `update_member` 审计、刷新授权缓存；未命中且无 `OIDC_DEFAULT_ROLE` 时 fail-closed 返回 403 并撤销该租户既有会话。未配置 `OIDC_GROUP_ROLE_MAP` 时完整保留既有手工成员角色与登录路径。

## [0.6.0] - 2026-12-29

### Added

- **B1 High Availability Topology & Failover Drills**:
  - Added `REDIS_SENTINEL_ADDRS`, `REDIS_SENTINEL_MASTER`, and `REDIS_SENTINEL_PASSWORD` configuration and validation across [internal/config](internal/config), distributed rate limiting ([internal/platform/ratelimit](internal/platform/ratelimit)), cross-instance authorization invalidation/scope cache ([internal/authz](internal/authz)), Asynq queue publisher/worker ([internal/platform/queue](internal/platform/queue), [cmd/worker](cmd/worker)), and live `/readyz` checks ([internal/httpapi](internal/httpapi), [internal/app](internal/app)).
  - Added write-readiness verification in `Application.Readiness` (`SELECT pg_is_in_recovery()` -> `read_only` -> `503`), multi-host Postgres DSN readiness/TCP probing, and context-bounded Redis/FailoverClient timeouts (`ContextTimeoutEnabled: true`, `500ms` dial/read/write/pool limits) for fast blackhole degradation to `MemoryLimiter`.
  - Added stdlib active health-checking HTTP/SSE/S3 reverse proxy [cmd/edgeproxy](cmd/edgeproxy) compiled into [Dockerfile](Dockerfile) with pre-write TCP dial failover and Host preservation for S3 SigV4.
  - Added isolated multi-node HA Compose topology [ha.compose.yml](deploy/docker-compose/ha.compose.yml) (PG streaming primary/standby + WAL archive + [promote-standby.sh](deploy/postgres/ha/promote-standby.sh) BM25 reindex, Valkey primary/replica + 3 Sentinels, 4-node MinIO `EC:2` + `s3-lb`, dual `api`/`worker` replicas + `api-lb`) and end-to-end failover drill [b1_ha_acceptance.sh](scripts/b1_ha_acceptance.sh) (`make b1-acceptance`).

## [0.5.0] - 2026-12-28

### Added

- **B22-B MCP Connection Enhancements**:
  - Added 3 authorization-checked MCP `ResourceTemplate` endpoints (`rag://knowledge-bases/{kbId}`, `rag://knowledge-bases/{kbId}/documents/{docId}`, `rag://documents/{docId}/content`) and live scoped `resources/list` discovery in `cmd/mcp`.
  - Added 2 YAML-managed MCP Prompts (`grounded_answer`, `evidence_review`) backed by embedded `config/prompt_templates/mcp_*.yaml` with `RAG_MCP_PROMPT_DIR` override and API startup validation.
  - Added single-KB / `RAG_DEFAULT_KNOWLEDGE_BASE_ID` automatic `knowledgeBaseId` omission (with loud error on ambiguous multi-KB keys), plus explicit bounded `search` `topK` (`1–50`) and `contextTokenLimit` (`500–8000`).
  - Added per-key rate limiting (`rateLimitPerMinute` on `api_keys`, `AllowWithLimit` fixed-window limiter returning HTTP `429` + `Retry-After`) configurable in `/mcp` (default `60/min`) and `/ops`.
  - Added RLS-isolated `mcp_tool_invocations` audit table (migration `0051_b22b_mcp_enhancement`), `X-MCP-Tool`/`X-MCP-Client` telemetry (strictly excluded from auth decisions), `/api/v1/ops/mcp/connections` & `/invocations` APIs, `/ops` "MCP 连接" tab, Prometheus counters & `alerts.yml` rules (`RagMcpToolErrorRate`, `RagMcpAuthDenialRate`, `RagMcpToolTimeoutRate`), and `AUDIT_RETENTION_DAYS` worker purge.
  - Added zero-dependency `@rag-platform/mcp` (`npx`) and `rag-platform-mcp` (`uvx`) launchers with SHA-256 checksum verification (`packages/mcp-npm`, `packages/mcp-python`) plus `scripts/b22b_acceptance.sh` (`make b22b-acceptance`).

## [0.4.1] - 2026-12-28

### Fixed

- 并发文档重解析 TOCTOU 竞态：`resolveReparseTarget` 在检测到 `DocumentVersion` 已存在时二次复核同轮次活跃 `PipelineRun`，并在 [reparseVersion](internal/ingestion/lifecycle_history.go) 的 `InTx` 加锁后再次执行 `resolveReparseTarget` 合并并发活跃运行（若发现较早轮次已活跃，仅保留对应版本的对象并清理多余上传对象），避免高并发重解析跳入下一轮次并取消前序活跃运行。
- 知识库「成员」页签桌面端网格高度与滚动：恢复 `.kb-tabs .kb-settings-tab` 与 `.settings-section` 在桌面端的 `height: 100%; min-height: 0;` 契约，并在 [styles.css](web/src/styles.css) 为三卡片布局显式定义 `grid-template-rows: minmax(0, 1fr) auto minmax(0, 1fr)`（单卡片使用 `:has(> :only-child)`），兼顾 `responsive` E2E 等高断言与权限卡片内部滚动。

## [0.4.0] - 2026-12-28

### Added

- 文件夹级 ACL（B6-c）：
  - 迁移 `0050_b6c_folder_acl`：新增 `folder_acl_entries` 表（`(folder_id, user_id)` 唯一、`role` ∈ `viewer|editor`、`knowledge_base_id` 级联删除）并接入 RLS 与 shadow 写入触发器（租户表目录扩展为 53 张租户表 + 4 张子表，共 57 张 RLS 表）。
  - 统一资源授权与 Scope 投影：[internal/authz](internal/authz) 在不修改 `folders` 表结构的前提下按 `folders.path` 前缀编译 Casbin `/knowledge-bases/<kb>/folders<path>*` 子树策略，支持无否定语义的叠加授权（非成员按子树查看/编辑；知识库 `viewer` 可叠加目录级 `editor` 写入范围），[ScopeView](contracts/httpapi/types.go) 在 `/api/v1/me` 返回 `folderScopes` 与 `writableFolderIds`，成员移出租户自动清理文件夹授权。
  - 全链路数据面强制执行：`knowledgebase` 新增 `SetFolderACL` / `DeleteFolderACL` / `ListFolderACL`（含祖先继承清单）/ `ListKnowledgeBaseFolderACLs`；`ingestion` 对目录树、文档列表/上传/断点续传/替换/移动/编辑/重解析/删档/批量操作（含 `BatchReparse` 前置写权限拦截）、OCR 复核及 `tablehouse` 查询/问答校验目录权限；`retrieval`、`search`、`vector` 通过 `FolderSQLFilter`（受限查询自动提升向量 `oversample >= 4`）与父子块扩展守卫隔离检索；`knowledgeprojection` 实时按可读分块过滤知识页与关系图谱快照；`conversation` 异步任务取新旧目录作用域交集；`toolruntime` 按可读目录判断表格工具启用状态。
  - 契约、SDK 与前端工作台：OpenAPI 新增 `/api/v1/knowledge-bases/{id}/folder-acls` 及 `/api/v1/folders/{folderID}/acl`（含 OpenAPI 155 条业务路由校验及 `web` / `sdk/typescript` 类型生成）；前端 `FolderTree` / `FolderTreeSelect` 支持缺省父节点自动挂载根节点与目录级写开关，新增 [FolderACLModal.tsx](web/src/features/settings/FolderACLModal.tsx) 与知识库「成员权限」页签内的文件夹细粒度权限管理面板（按目录树解析可读名称路径、提示整库覆盖并支持一键转为仅目录权限），补充 `scripts/b6c_acceptance.sh`（`make b6c-acceptance`）。
- OCR 逐页复核与单页重跑工作台（B7a）：
  - Docreader 协议与服务：`contracts/proto/docreader/v1/docreader.proto` 新增 `RenderPage` RPC（`target_page`、`render_purpose=preview|ocr`、`RenderPageResponse`），[pdf_parser.py](services/docreader/docreader_pkg/pdf_parser.py)、[text_parsers.py](services/docreader/docreader_pkg/text_parsers.py) 与 [office_parsers.py](services/docreader/docreader_pkg/office_parsers.py) 实现单页按需图像渲染与 OCR 负载提取（单页重跑绕过 `OCR_MAX_PAGES` 预算）；Go 适配器 [client.go](internal/platform/docreader/client.go) 新增 `RenderPage` 与 `PageRenderError`。
  - 后端复核与精准缓存重跑：[ocr.go](internal/ingestion/ocr.go) 新增 `RetryPage` / `OCRRetryTranscriber`（仅单页重跑并按 `ocr_cache_key_unique` 覆写 `ocr_cache`，失败不污染缓存），[ocr_review.go](internal/ingestion/ocr_review.go) 与 [documents.go](internal/httpapi/documents.go) 新增 `GET /api/v1/documents/{id}/ocr-review`（兼容 `FAILED` 文档探查总页数）、`GET /api/v1/documents/{id}/pages/{page}/image`（释放在途事务后流式输出 JPEG）与 `POST /api/v1/documents/{id}/pages/{page}/ocr-retry`（写 `ocr_page_retried` 审计并触发不可变 `Reparse` 复用其余页缓存）；OpenAPI 契约与 `web`/`sdk/typescript` 生成类型同步。
  - 前端逐页对比抽屉：[OcrReviewDrawer.tsx](web/src/features/documents/OcrReviewDrawer.tsx)、[IndexCoverageCard.tsx](web/src/features/documents/IndexCoverageCard.tsx) 与 [DocumentPage.tsx](web/src/pages/DocumentPage.tsx) 提供页面筛选、原文档画面（支持自适应/原图比例缩放）、OCR 文本预览、单页重跑触发，以及直接调用 B24 编辑/查看该页切片修订，并补充枚举/组件 Vitest 与 Go 单测。
- 组织级文档视觉识别模型热配置（UI + DB，无需重启）：
  - 迁移 `0049_tenant_vision_model`：为 `tenants` 表新增 `ocr_vision_model` 列（空串继承部署 `.env` `OCR_VISION_MODEL`，`__disabled__` 显式关闭，命名模型指向组织或部署目录中已启用且开启 `supports_vision` 的 chat 模型）。
  - 领域与 Worker 动态解析：`internal/modelregistry` 新增 `GetVisionModelSetting` / `ResolveVisionModel` / `SetVisionModelSetting`（写入 `update_vision_model` 审计，`ListCatalog` 对齐供应商启用状态）；`internal/ingestion/ocr.go` 与 `worker_parse.go` 支持按 `tenantID` 动态解析生效模型，保存后立即对新上传和重索引任务生效，无需重启进程。
  - HTTP 契约与前端：`contracts/httpapi` 新增 `GET/PUT /api/v1/models/vision` 并同步 OpenAPI 与 `web`/`sdk/typescript` 类型生成；「组织管理 -> 模型服务」新增「文档视觉识别模型」卡片（支持跟随 `.env`、指定视觉模型与显式禁用，展示当前生效来源标签，审计动作新增 `update_vision_model`）。
- 多模态文件解析与双策略视觉增强（Docreader + Worker）：
  - Proto 与格式扩展：`contracts/proto/docreader/v1/docreader.proto` 为 `OcrPage` 新增 `vision_mode`、`source_path`、`heading_path`；上传与解析格式新增 `.webp`/`.bmp`（`image/webp`、`image/bmp`，经 Pillow 自动归一压缩至 `OCR_PAGE_MAX_BYTES` 以内并保留透明底安全转换）；`PARSER_VERSION` 升级为 `docreader-b7b-v1`，Compose 透传 `OCR_MAX_PAGES`/`OCR_RENDER_DPI`/`OCR_PAGE_MAX_BYTES` 至 `docreader`。
  - Word / 混排 PPTX / Markdown / HTML 图文解析：`parse_docx` 抽取正文段落/表格内的嵌图（跳过 `<32px` 微图标与页眉页脚徽标，继承章节标题）；`parse_pptx` 补齐图文混排幻灯片中的截图与示意图抽取（跨页图片 SHA-256 去重）；`parse_markdown` 与 `parse_html` 提取内联 `data:image/...;base64,...` 图像并剔除块文本中的冗余 base64 编码串，外链/相对路径图片计入 `skipped_images`（保持沙箱无外网抓取）。
  - PDF 版面、多栏、表格与混合页面增强：新增 `services/docreader/docreader_pkg/pdf_parser.py`，启用 `pypdf` 空间布局提取多栏阅读序（先左栏后右栏）与结构化表格（`kind=table` + `tablehouse` 列式副本）；混合 PDF 页自动抽取内嵌图像（碎裂多图块或异常编码页降级整页渲染 `mixed_pdf_layout`），简单纯文本页零视觉开销。
  - 双策略视觉 Prompt 与无碰撞缓存：Go 入库阶段新增 `ocr`（`b7a-ocr-v1` 严格 OCR 转录）、`describe`（`b7b-vision-desc-v1` 文字转录 + 架构图/流程图/截图结构描述）与 `layout`（`b7b-vision-layout-v1` 版面标题/Markdown 表/图示还原，成功时替换同页碎片段落并保留原生表）；内嵌多图以 `img:<sha256>` 为 `ocr_cache` 缓存键避免 `page=0` 冲突，`cleanMultilineText` 在归一化与分块期保留视觉块换行与 Markdown 表格行结构。
- 分块编辑与不可变修订（B24）：
  - 迁移 `0048_b24_chunk_revisions`：新增 `chunk_revisions` 不可变修订表（并补齐 RLS、`tenant_isolation`/`rls_shadow_write` 触发器，租户表目录同步为 52 张租户表 + 4 张子表）、`chunks.current_revision`（默认 1 并回填 `r1`）与 `message_citations.chunk_revision`。
  - 修订领域能力（`ingestion`）：新增 `EditChunk`、`ListChunkRevisions`、`ChunkDetailRevision` 与 API 侧回滚 `ActivateChunkRevision`；限定会话主体 + KB `write` 权限且当前 `EVIDENCE_READY` 版本子块（拒绝 `api_key`、父块、表行块、软删/非就绪/流水线中/向量迁移中与 `expectedRevision` 409 冲突）。非 `keyword` 分块仅在事务外重嵌入被编辑子块并同事务更新向量与 `evidence_packages.package_json`/摘要、追加 `projection_changes(update)`、`MarkDocumentStale`（Wiki 页置 `STALE`、删文档 `knowledge_index_records`、图快照标脏且不取消运行）并记 `chunk_edited` 审计；不新增环境变量，`PARSER_VERSION` 保持不变。
  - 检索与历史引用：BM25/向量召回、`httpapi.Chunk`/`Citation` 与 `message_citations.chunk_revision` 记录并回查生成回答当时的修订，确保历史引用始终展示原貌。
  - HTTP 与前端：`POST/GET /api/v1/chunks/{chunkID}/revisions`、`GET /api/v1/chunks/{chunkID}?revision=N`、`POST /api/v1/chunks/{chunkID}/revisions/{revision}/activate`；同步 OpenAPI 与 `web`/`sdk/typescript` 类型生成；`DocumentPage` 增加单块编辑弹窗、只读修订抽屉与 `?revision=N` 历史引用版本差异横幅（UI 不含回滚按钮）。新增 `scripts/b24_acceptance.sh` 与 `make b24-acceptance`。
- 架构收敛与多平面增强（2026-12-23）：
  - 统一 RLS 租户表目录（[tables.go](internal/platform/tenantdb/tables.go) 51 张租户表 + 4 张子表，配合 `scripts/rls_tables.py` 与 `archtest.TestRLSMigrationsMatchTenantCatalog` 在 CI 校验迁移无漂移）。
  - 分布式限流后端：`internal/platform/ratelimit/redis.go` 新增基于 Lua 固定窗口的跨副本限流器（`RATE_LIMIT_BACKEND=memory|redis`），Valkey/Redis 异常时自动降级本地有界 `MemoryLimiter`。
  - 三平面自适应检索规划：`AdaptivePlanner` 默认结合 `Evidence`、`WikiChannel` 与 `RelationChannel` 按需并发召回并融合。
- Office 媒体补齐（B7a-2）：xlsx drawings 的图片/图表计数；docx `w:txbxContent` 文本框抽取为独立块（Choice/Fallback 去重，不再粘进正文，文本型 drawing 不计为图片）；pptx SmartArt（`diagrams/data*.xml`）文本抽取、chart XML 按“每系列一行”文本化并写 `source=chart` 的逐页覆盖（`CHART_MAX_SERIES`/`CHART_MAX_POINTS` 上限）、无文本且整页一图的 slide 直接将图片字节作为 `OcrPage(reason=image_slide)` 交给视觉 OCR（默认开启，受 OCR 预算约束）；docx/xlsx chart 只产出块（无页锚点）。`PARSER_VERSION` 升级为 `docreader-b7a2-v1`；新增 `scripts/b7a_office_fixtures.py`、`scripts/b7a_office_probe.py` 与扩展后的 `make b7a-acceptance`。
- 扫描件视觉 OCR（B7a-1）：混合 PDF 按页处理——有文本层沿用 pypdf，无文本页由 docreader（pypdfium2）渲染 JPEG 并经新增 `OcrPage` 流式事件交给 worker，用 `OCR_VISION_MODEL` 指定的视觉模型逐页转录，文本以 `page:N` 块进入检索；单页失败/超时/无视觉模型只跳过该页（原因 `ocr_timeout`/`ocr_error`/`vision_unavailable`/`ocr_budget_exhausted`），全部不可用才以 `ocr_unavailable` 失败。新增 `supports_vision` 目录能力与 Provider「图片输入」开关、迁移 0047（`page_coverage` 逐页清单、`ocr_cache` 转录缓存）、`GET /documents/:id/index-estimate` 的 `ocrPages/skippedPages/chartPages/pageCoverage` 与文档页逐页覆盖卡片；上传支持 `image/png`/`image/jpeg` 单图。配置：`OCR_VISION_MODEL`、`OCR_PAGE_TIMEOUT_SECONDS`、`OCR_DOCUMENT_TIMEOUT_SECONDS`、`OCR_MAX_PAGES`、`OCR_RENDER_DPI`、`OCR_PAGE_MAX_BYTES`；`PARSER_VERSION` 升级为 `docreader-b7a-v1`。`ChatRequest` 新增图片输入（OpenAI `image_url` data URI）。
- 队列停滞告警：`deploy/observability/alerts.yml` 新增 `RagQueueStalled`——任一队列 `pending > 0` 且所有队列 `active == 0` 持续 10 分钟即触发（page），单个卡住的任务不再因未达 `RagQueueBacklog` 的 100 阈值而不可见；附 promtool 用例。`docs/operations.md` 增加“队列停滞（pending 但无消费者）”的判别与处置一节。
- 问答工具层多供应商评估矩阵（B40 T5-2）：新增 `scripts/tool_matrix_eval.py` 与 `make tool-matrix`，对每个 tool-capable provider 跑聚合/查找/导航/解释 6 题 × 3 次，并与 `table_qa_enabled=off` 的纯 RAG 基线（仅表题）对比；指标覆盖工具选择、答案、表行引用（sheet/行范围/引用原文值核对）、groundedness、tokens、延迟、工具调用与失败，报告写到 `tests/eval/tool_matrix_report.json`。`complete` 事件补充 `promptTokens`/`completionTokens`（含重放路径），供评估与成本观测。
- 内置问答工具层与表格结构化（B40）：常规问答新增只读工具 `search_knowledge`、`list_documents`、`list_tables`、`table_schema`、`table_query`，按知识库 `table_qa_enabled=auto|on|off` 与部署开关 `CHAT_TOOLS_ENABLED` 启用；绑定模型通过 provider 目录 `supportsTools` 声明能力，有界工具轮（`CHAT_TOOL_MAX_ROUNDS`/`CHAT_TOOL_MAX_CALLS`/`CHAT_TOOL_TIMEOUT_SECONDS`）与 16KB 输出上限，`tool_call`/`tool_result` SSE 事件可重放。docx `w:tbl` 与 pptx `a:tbl` 转为表资产与行批次；图片/图表/脚注批注/备注页计入 `skipped_images/skipped_charts/skipped_notes`（迁移 0044），`PARSER_VERSION=docreader-b40-v1`。`table_query` 复用 B39 列式副本与只读 SQL 护栏，表行引用带 asset/sheet/row；无 function-calling 的模型走确定性表格兜底。MCP 新增同源 `list_tables`/`table_schema`/`table_query`；Provider 管理与知识库设置分别增加工具调用开关；迁移 0045 增加 `model_catalog_entries.supports_tools` 与 `knowledge_bases.table_qa_enabled`。新增 `scripts/b40_acceptance.py` 与 `make b40-acceptance`。
- 表格只读 SQL 与审计（B39-P2）：新增 `POST /knowledge-bases/:id/tables/sql`，对单个已物化 sheet 执行单条只读 `SELECT`。tablehouse 在隔离的 DuckDB 连接中注册关系 `t`（列名取 `sqlColumns`，`__row_number` 为源行号），关闭外部文件访问/扩展自动安装，限制内存、线程、行数（默认 100、上限 500）、语句长度与超时；拒绝写操作、多语句、`PRAGMA`、未知列和文件函数，错误以 400 `table_sql_rejected` 返回。请求支持位置参数 `params` 与 `preview`（只校验并统计结果行数，不返回行），响应返回列名/类型、行、总行数、是否截断与耗时；每次查询（含 preview 与被拒）写 `table_query`/`table_asset` 审计并新增 `ingestion_table_sql_query_*` 指标。`GET /knowledge-bases/:id/tables` 增加 `sqlColumns`/`columnTypes`，供生成 SQL 与 `TRY_CAST` 聚合使用。新增 `TABLEHOUSE_SQL_MAX_ROWS`、`TABLEHOUSE_SQL_MAX_LENGTH`、`TABLEHOUSE_SQL_TIMEOUT_SECONDS` 配置。
- 表格列式副本覆盖与重建（B39-P1）：`GET /documents/:id/index-estimate` 与 `GET /knowledge-bases/:id/tables` 返回每个 sheet 的 `materializeStatus/materializeError/materializedRows/byteSize/materializedAt`，`index-estimate` 另汇总 `materializeReady/Partial/Failed/MissingSheets` 与 `materializeRows/materializeBytes`；文档页“索引覆盖”展示列式副本就绪/部分/失败/待重建状态、物化行数与体积，失败时列出原因。新增 `POST /documents/:id/tables/rebuild`：源对象不变时强制新建解析/物化流水线（同一目标版本原地重置，worker 先清空版本前缀），用于失败 sheet 重试与 B39 之前旧资产的补建；进行中的重复请求合并，完成后旧 run 标记 `CANCELLED`。`scripts/b39_acceptance.sh` 增加失败 sheet 重试、旧资产补建与重建不重复写分片的用例。
- 表格列式副本与独立查询服务（B39-P0）：全量表格行不再写入 PostgreSQL `table_rows`，改由新服务 `tablehouse`（Python + pyarrow + duckdb）按 sheet 写入对象存储 Parquet（`tablehouse/tenant=<tid>/kb=<kbid>/doc=<docid>/ver=<verid>/sheet=<sanitized>/part-*.parquet` + `_manifest.json`）。docreader 在 `ParseDocumentBlocks` 中按 sheet 全量扫描并通过新增 `TableRowBatch` 事件流式发送（`DOCREADER_TABLE_ROW_BATCH_ROWS`，默认 5000），worker 转发并按 sheet 记录 `ready/partial/failed`；`POST /knowledge-bases/:id/tables/query` 改由 Parquet 后端执行，不再返回 `table_rows_not_indexed`，B/C 档 sheet 可直接过滤查询。升级前已解析的资产返回 `table_needs_reparse`。迁移 0043 为 `table_assets` 增加 `storage_uri/storage_format/schema_json/materialized_rows/byte_size/materialized_at/materialize_status/materialize_error`；新增 `TABLEHOUSE_URL`、`TABLEHOUSE_S3_PREFIX`、`TABLEHOUSE_MEMORY_MB`、`TABLEHOUSE_QUERY_TIMEOUT_SECONDS`、`TABLEHOUSE_MAX_CONCURRENCY`、`TABLEHOUSE_ROW_GROUP_ROWS` 配置，`DOCREADER_MAX_TABLE_ROWS` 安全阀默认提升到 200 万，`PARSER_VERSION` 升级为 `docreader-b39-v1`。文档 purge 会按 `doc=<id>/` 前缀清理 Parquet。新增 `scripts/b39_acceptance.sh` 与 `make b39-acceptance`。
- 多 sheet 覆盖与三档容量策略（B38）：docreader 为每个 sheet 返回目录/表头/声明行数/实际解析行数/截断状态，解析预算按 sheet 隔离，单个超大 sheet 不再耗尽全局 block 配额；表格行组默认 50 行（可配 10–50）并重复表头。新增 bidi/stream 摘要字段 `sheets`、`storage_mode`，迁移 0042 为 `document_versions` 增加 `storage_mode/parse_status/parse_truncated/parsed_sheets/parsed_rows/keyword_rows/coverage_known`，为 `table_assets` 增加 `storage_mode/parse_status/truncated/total_rows/parsed_rows/header_row`。A 档（默认 ≤20 万行）全量入库，B 档（20 万–500 万行）只入 schema/统计/样本，C 档（>500 万行）仅元数据；B/C 的行查询返回 `table_rows_not_indexed`，文档页展示解析覆盖、语义覆盖、sheet 明细与覆盖缺口警告。120MB/65-sheet 样例现在显示 65/65 sheet 处理（B 档 storage=sampled），不再出现 9/65 或 9/9 误报。新增 `scripts/b38_acceptance.sh` 与 `scripts/generate_xlsx_fixture.py`。
- 大表选择性索引（B36）：表格默认不再整表向量化。按规模自动选择 `deep`（≤2,000 行全量）、`standard`（摘要/列/样本向量 + 原始行仅关键字）或 `lexical`（仅关键字/结构化）；新增 `table_assets`（按 sheet 聚合表头/列/行范围/样本）、`table_rows`（原始单元格）、`chunks.index_role` 与文档覆盖字段。新增 `GET /documents/:id/index-estimate`、`POST /documents/:id/index-mode`、`GET /knowledge-bases/:id/tables`、`POST /knowledge-bases/:id/tables/query`。embedding 增加 token 组批、TPM 配速、429 `Retry-After` 与独立阶段超时，已 embedded chunk 可断点续跑；文档页新增“索引覆盖”卡片。
- 投影批次一致性与增量同步（B35）：新增 `projection_changes` 变更日志与 epoch、`wiki_generations`/`wiki_generation_pages` 整库 generation；证据发布不再逐文件触发 run，改为静默窗口（`PROJECTION_BATCH_QUIET_SECONDS`，默认 60s）/最大等待（`PROJECTION_BATCH_MAX_WAIT_SECONDS`，默认 1800s）后的批次 run。run 记录 `base_epoch/target_epoch`，过期 run 标记 `SUPERSEDED` 且不发布；Wiki 在全部页面审核完成后原子切换 generation（carried forward、拒页 exception、回滚），图谱快照审核要求 epoch 匹配；新增 `POST /knowledge-bases/:id/wiki/generations/:generationId/rollback` 整库回滚。文档删除/ACL 变化立即写 delete/acl 变更、隐藏页面与图谱快照并关闭 wiki/graph 能力；恢复保持 stale 直到重建。迁移 0039 从现有已发布页面建立 generation 0，不改变可见内容。
- 可续传与批量上传（B30）：新增上传会话 API（`POST /knowledge-bases/:id/uploads`、`GET/DELETE /uploads/:id`、`POST /uploads/:id/urls`、`PUT /uploads/:id/parts/:part`、`POST /uploads/:id/complete`）。分片协议在 direct（`S3_PUBLIC_ENDPOINT` 预签名直传）与 proxy（API 流式转发）两种 transport 下一致，均支持断线只补缺失分片；前端上传队列支持多选批量、并发 2、单文件进度/取消/重试，刷新后重选同名文件按会话续传。配额在会话创建时预占、complete 时在注册事务内结算；活跃会话上限（默认租户 20 / 知识库 10）、过期 sweeper 与 `upload_sessions_active`/`upload_sessions_reserved_bytes` 指标已接入 worker；审计新增 `upload_session` 资源。旧单文件上传端点保留给 CLI/MCP 与兼容调用。新增配置 `S3_PUBLIC_ENDPOINT`、`MINIO_API_CORS_ALLOW_ORIGIN`、`UPLOAD_PART_SIZE_MB`、`UPLOAD_PRESIGN_TTL_SECONDS`、`UPLOAD_SESSION_TTL_SECONDS`、`UPLOAD_MAX_ACTIVE_PER_TENANT`、`UPLOAD_MAX_ACTIVE_PER_KB`、`HTTP_READ_TIMEOUT_SECONDS`。
- 大表格与流式解析（B34）：worker→docreader 改为 client-streaming，按 2MiB 分帧发送，docreader 使用 384MiB tmpfs spool（并发 2）并统一 unary/stream 解析源；新增 CSV 格式（UTF-8/GB18030、分隔符嗅探）与 `kind=table` 表格块（首行表头、管道行、行窗口、截断标记），入库切块每个 chunk 重复表头。xlsx 改为 `iterparse` 逐行解析，默认 parser 升级为 `docreader-m2-v3`；新增 `DOCREADER_STREAM_CHUNK_KB`、`DOCREADER_SPOOL_MB`、`DOCREADER_PARSE_TIMEOUT_SECONDS`、`DOCREADER_MAX_ARCHIVE_BYTES`、`DOCREADER_MAX_PART_BYTES`、`DOCREADER_MAX_READ_BYTES`、`DOCREADER_MAX_TABLE_*`、`DOCREADER_TABLE_WINDOW_ROWS` 预算。119MB 样例已可完成解析与切块（embedding 受远程配额限制另行处理）。

### Changed

- 局域网协同访问支持（dev/test）：[router.go](internal/httpapi/router.go) 与 [security.go](internal/httpapi/security.go) 共用 Origin 校验，允许同主机名下的 `WEB_PUBLIC_URL` 及开发端口（如 `http://<LAN-IP>:5173 -> <LAN-IP>:8082`）跨域访问并保持第三方站点拦截；前端 [resolveApiBase](web/src/api/client.ts) 在浏览器非回环地址访问且配置仍为 `localhost`/`127.0.0.1` 时自动替换为当前主机名。
- 单页视觉 OCR 重试与可重复「重新处理」：Worker [Transcribe](internal/ingestion/ocr.go) 对单页瞬时超时/上游错误自动重试 1 次（保持父上下文截止时间及 `ErrVisionUnsupported` 快速失败语义，已成功页写入 `ocr_cache`）；`POST /api/v1/documents/{id}/reparse` 仅合并仍在运行中的重解析任务，已完结/失败/取消后可再次新建不可变版本重跑并继续复用 `ocr_cache`；文档页与「索引覆盖」卡片新增 `ocr_unavailable` / 逐页 OCR 跳过原因本地化展示、告警提示与一键「重新识别」入口。
- 全文件视觉 OCR 默认不限页数：`OCR_MAX_PAGES` 与 `OCR_DOCUMENT_TIMEOUT_SECONDS` 默认值改为留空/`0`（代表不限制单文档 OCR 页/嵌图数量与整篇 OCR 总超时，仍受单页超时 `OCR_PAGE_TIMEOUT_SECONDS` 与 `DOCREADER_PARSE_TIMEOUT_SECONDS`/`DOCREADER_TASK_TIMEOUT_SECONDS` 保护；填写正整数时继续按预算上限截断并标记 `ocr_budget_exhausted`），Compose 默认回落改为 `${OCR_MAX_PAGES:-0}`，`.env.example` 解析与任务超时默认调高至 600s；同步修正 `text_parsers.parse_image` 在 `OCR_MAX_PAGES=0` 时误报预算耗尽的问题。
- 工作台 UI 风格、交互与空间规范全面重构（2026-12-24，融合 `Leonxlnx/taste-skill`、`nextlevelbuilder/ui-ux-pro-max-skill` 与 Apple HIG 苹果视觉规范）：
  - 重建 [theme.ts](web/src/theme.ts) 与 [styles.css](web/src/styles.css) 空间色彩、半透明磨砂材质与苹果连续圆角（Squircle `6/8/10/12/16/18px + pill`）系统：浅色 `#F5F5F7` 雪花膏画布 + `rgba(238,239,242,0.82)` macOS 侧栏，深色 `#0C0D0E` 碳黑画布 + `#34D399`/`#032215` 高对比主操作，支持 `prefers-reduced-transparency` 与 `prefers-reduced-motion` 自动降级；同步更新 `<meta name="theme-color">` 与明/暗 WCAG AA 对比度。
  - 重构导航与启动页：[AppShell.tsx](web/src/components/AppShell.tsx) 新增分层分组导航（`工作台` / `系统与接入`）、居中毛玻璃 Spotlight 检索栏（`⌘K`）、语义化检索弹窗结果列表与顶部跳链 `.skip-link`（`#main-content`）；[LoginPage.tsx](web/src/pages/LoginPage.tsx) 升级为磨砂登录浮层与图标徽标亮点卡片，补齐登录前主题/语言切换与 `<label htmlFor>`。
  - 重构知识库工作台与 Finder 式详情空间：[KnowledgeBasesPage.tsx](web/src/pages/KnowledgeBasesPage.tsx) 将主操作并入页头并统一单行工具条，提供「卡片视图 / 列表视图」切换、单行标题+Tooltip 等高基线卡片与悬停微动效按钮；[KnowledgeBasePage.tsx](web/src/pages/KnowledgeBasePage.tsx) 与 [FolderTree.tsx](web/src/components/FolderTree.tsx) 升级为等高 Finder 双栏文档工作区（统一树缩进、悬停全名提示）、自适应 `1280×800` 文档表格（版本/大小收拢至文件名副标题、固定右侧操作列补全明/暗不透明实色防分屏透字）与磨砂 Copilot 面板。
  - 优化文档检查器、对话与管理面板一致性：[DocumentPage.tsx](web/src/pages/DocumentPage.tsx) 区分父结构块与可编辑子块、弹窗显示 UTF-8 字节与原因实时计数及影响提示、修订抽屉支持一键复制，并消除已弃用的 Antd `<List>`；[ChatConversation.tsx](web/src/components/ChatConversation.tsx) 修复 CJK IME 组合输入误提交（`isComposing` / `keyCode === 229`）、优化窄屏反馈换行并升级居中浮动输入底座；统一 [AdminPage.tsx](web/src/pages/AdminPage.tsx)（5 卡统计栏在 `1280×800` 单行对称铺满）与 [OpsPage.tsx](web/src/pages/OpsPage.tsx) 胶囊操作按钮语法。
  - 在 `DESIGN.md`、`README.md`、`README.en.md` 与 `docs/architecture.md` 明确标注：**后期如改造 UI 风格须优先加载 `taste-skill` 与 `ui-ux-pro-max-skill`**。
- 运行时去状态化、许可证治理与长事务解耦（2026-12-23）：
  - `services/tablehouse` 移除进程内 `SHEET_STATE` 内存字典，改为基于对象存储 `part-*.parquet` + `_manifest.json` 的无状态幂等物化与 DuckDB `WHERE`/`ORDER BY`/`LIMIT` 下推执行，支持多副本并发物化与查询。
  - 基础设施缓存与队列由 Redis 7.4（RSALv2/SSPLv1）切换为 Valkey 8.1（BSD-3-Clause），`scripts/check_image_pins.sh` 增加 `redis:` 镜像回归拦截。
  - 完成 `D9` 请求事务边界重构：`Enforce` 模式不再使用整请求长事务占用连接池，改为 `InstallOperationTxCallbacks` 操作级短事务与显式 `InTx`（配合 `WithTxTenant` 避免嵌套重复 `set_config`），释放并发召回与长连接能力。
  - 模块拆分与契约去重：拆分 `internal/ingestion/worker.go`、`internal/knowledgeprojection/relation_worker.go` 与 `services/docreader/main.py`（迁入 `docreader_pkg/`）；抽取共享 `internal/tableqa.SQLColumnNames`；前端 `web/src/api/types.ts` 改为派生自 OpenAPI `generated.ts`；标记旧 `models.TableRow` 废弃。
- 长驻服务默认自愈：dev/quickstart/release 共用的 compose 基础文件为 postgres、redis、minio、docreader、tablehouse、api、worker、web 与 keycloak（oidc profile）声明 `restart: unless-stopped`；`migrate`/`seed` 保持 `run --rm` 一次性任务。worker 退出不再让队列无限 pending。
- 工具问答引用兜底：工具轮结束后若模型答案缺少引用或引用了不存在的序号，且这次回答有工具证据（如 `table_query` 行），追加一次不带工具的强制引用重写（最多一次）；重写仍未引用时按原规则拒答，不再把漏标 `[n]` 的正确表格结果直接判为 `ungrounded_answer`。
- 表格行存储：`table_rows` 从 B39-P0 起停止写入与读取（表保留用于回滚），行级过滤/TopN 统一走 tablehouse 列式副本；`parsed_rows` 改为实际扫描/落库行数，向量预算与 B38 分档不变（仍按 sheet 一条摘要）。
- 请求级超时：API handler 现在带 context deadline（`HTTP_REQUEST_TIMEOUT_SECONDS`，默认 60s），依赖卡死时返回 504 `{"error":"timeout"}` 并回滚租户事务；SSE 回答流豁免，上传 5 分钟，预览/下载、审计导出与 `ops/reconcile` 2 分钟。前端 `api()` 同步分组超时（JSON 默认 30s、上传 5 分钟、长操作 2 分钟），超时抛 `request_timeout` 并收起按钮 loading，不再无限等待。
- 前端构建分包：业务页面按路由懒加载，antd 与 rc-* 依赖按子系统拆分为 vendor chunk；入口 chunk 由 1.69 MB 降至 113 kB，最大 chunk 459 kB，消除 Vite 的 >500 kB chunk 告警。
- 检索证据去重：同一文档内重复文本（重复页、复制块）在进入证据集前折叠，仅保留排序最高的一条；新增 `max_per_document` 配额（默认 3，0 关闭）限制单个文档占用的证据位。跨文档相同文本仍保留，以维持多来源引用。
- 关系投影改为工作单元：抽取按证据包批次（`PROJECTION_UNIT_MAX_CHUNKS`，默认 32）拆成持久任务，单元独立计时（`PROJECTION_UNIT_TIMEOUT_SECONDS`，默认 600s）、并发执行、失败只重跑该单元；FINALIZE 合并单元结果不再调用模型。运行记录新增 `unitTotal/unitSucceeded/unitFailed`，图谱面板显示构建进度。单元失败时运行显示 `RETRY_RELATION`，队列重试预算耗尽后才转为 `FAILED_RELATION`，不再在仍有单元运行时提前报“构建失败”。运行操作栏对活跃 run 提供“取消运行”（`POST /graph|wiki/runs/:runId/cancel`），并修复关系图失败 run 不显示“重试”按钮的问题（原判断只匹配 `FAILED`）。关系抽取在生成工作单元前按包内 `content_hash` 去重，并按字符预算组批（`PROJECTION_RELATION_CHARS_PER_CALL`，默认 1500，单次最多 8 个 chunk），避免重复页 PDF 产生数千字符的单次请求而超时；同时修复模型返回证据块序号（`"1"`）时未映射回 chunk ID、导致 `unsourced_relations` 落快照失败的问题。

### Fixed

- 升级 `github.com/klauspost/compress` 至 `v1.20.2`、升级 `services/docreader` 依赖 `pypdf` 至 `7.2.0` 与 `services/tablehouse` 依赖 `fastapi` 至 `0.168.4`（显式固定 `starlette==1.11.2`），更新 `Dockerfile`/`Dockerfile.mcp` 运行时层使 `busybox`/`busybox-binsh`/`ssl_client` 满足 `>=1.37.0-r24`（并将 `zlib`/`libcrypto3`/`libssl3` 改为 `>=` 下限固定），同时将 `services/docreader/Dockerfile` 与 `services/tablehouse/Dockerfile` 基础镜像升级至 `python:3.12-slim` Debian 13.8 digest（`sha256:d348349087e79cfc52b4a3eda389c62ff9cee8f71f01cafb9e0f4e3e7eb70c14`），修复 `Trivy` 检出的 `CVE-2026-116591`、`CVE-2026-150312`、`CVE-2026-124747`、`CVE-2026-140044`、`CVE-2026-38754`、`CVE-2025-62727`、`CVE-2026-48818`、`CVE-2026-54283` 及 Debian 13.7 系统包漏洞。
- 升级前端 `vite` 至 `8.4.5` 并更新 `parse5`（清理已修复的 `picomatch` 白名单项），修复 `npm audit` 检出的 `GHSA-p4f5-76q4-ffq7`（critical）与 `GHSA-wp8c-jm64-5g84`（high），门禁清零（0 漏洞）。
- 升级 Go 构建工具链至 `1.26.12` 并更新 `golang.org/x/net` 至 `v0.64.0`，同步更新 `Dockerfile`/`Dockerfile.mcp`/`Makefile` 镜像 digest，修复 `govulncheck` 检出的 `GO-2026-7037`、`GO-2026-7039`、`GO-2026-7049`、`GO-2026-7051`、`GO-2026-7052`。
- 终态投影 run 的 `PROCESSING` 单元不收尾：`knowledgeprojection.Reconcile` 新增 `reconcileUnits`，把已处于 `CANCELLED`/`SUPERSEDED`/`WIKI_READY`/`RELATION_READY`/`FAILED_*` run 下仍为 `PROCESSING` 的 `projection_units` 标记为 `CANCELLED`（`error_code=run_terminal`，补 `completed_at`），带单测；2026-11-22 事故遗留的 4 行孤儿会在下一次 reconcile 自动收尾。
- 运行时镜像安全钉版更新：Alpine v3.22 仓库已将 openssl 升级到 3.5.10-r0，旧的 3.5.9-r2 精确钉版被下架导致 `apk add` 构建失败；`Dockerfile` 与 `Dockerfile.mcp` 更新为 `libcrypto3=3.5.10-r0`/`libssl3=3.5.10-r0`（zlib 1.4-r0 不变），修复内容随补丁版本保留。
- 运行时镜像升级 openssl 到 3.5.9-r2，修复 `CVE-2026-124709`（api 与 mcp 镜像）；Trivy 漏洞库更新后 `security` 的镜像扫描转红。
- MCP 验收缺少表格夹具：`cmd/mcp/e2e_test.go` 的 `list_tables/table_schema/table_query` 断言要求知识库内存在 docx 表格，但 `scripts/b16_acceptance.sh` 只上传 markdown 手册，CI `e2e` 稳定失败；验收脚本现复用 B40 的 docx 夹具并等待两个文档就绪。
- 表格行引用无法落库导致回答流不终止：`message_citations` 的 `chunk_id/document_version_id` 为 NOT NULL 外键，而工具生成的表行引用只有资产/行号。迁移 0046 允许这两列为空并新增 `table_asset_id/sheet/row_start/row_end`；`finishAnswer` 在引用持久化失败时补发 `error` 终态，SSE 不再悬挂；消息重放保留表行位置。
- 工具轮预算耗尽时返回空答案：模型在最后一轮仍发起工具调用会返回空文本并被引用校验判为 `ungrounded_answer`。现于预算耗尽后追加一次不带工具的收尾回答；引用重试会显式列出可用证据序号。
- SSE 回答流被 60s 请求 deadline 提前切断：`routeDeadline` 的豁免模板仍是旧路径 `/api/v1/conversations/sessions/:id/messages`，与注册的 `/api/v1/sessions/:id/messages` 不一致，导致工具多轮或慢供应商的回答在 60.0s 断流（答案本身仍会落库）。注册与豁免现共用同一组路由常量，`deadline_test` 同步真实路径。
- 推理模型拒绝强制工具选择：表格问题首轮下发 `tool_choice=required` 时，DeepSeek thinking mode 等供应商返回 400，现自动降级为 `auto` 重试一次再继续工具轮，不再让整题失败。
- `scripts/b40_acceptance.py` 轮询终态缺 `TIMEOUT`：后端超时终态为 `TIMEOUT`，脚本只认 `TIMED_OUT`，会把已结束的超时回答误报为“未到达终态”；同时新增 `B40_CHAT_MODEL` 用于绑定临时知识库的 chat 模型。
- 大文件上传与解析上限统一：`DOCREADER_MAX_FILE_MB`（默认 150MB）现在同时约束 API 上传、worker 尺寸声明与 docreader 接收/解析；此前 compose 插值默认 100MB，导致 120MB 文件上传约 100MB 后被 parser 拒绝。docreader 仍只接收 `DOCREADER_*` 白名单变量（不加载包含模型/数据库凭据的完整 `.env`），启动栈需带 `--env-file .env`。docreader 启动时校验 `DOCREADER_SPOOL_MB ≥ DOCREADER_MAX_FILE_MB × DOCREADER_SPOOL_CONCURRENCY`，不满足直接启动失败；`/healthz` 暴露 `max_file_mb`/`spool_mb`/`spool_concurrency`。bidi `ParseDocumentBlocks` 在上传中途被拒时会读取服务端摘要并透传 `file_too_large` 等错误码，不再显示裸 EOF；`file_too_large` 归为终态失败并在文档页显示可操作提示。
- B30/B34 风险收口：CSV 改为逐行增量解析（不再整文件读入内存）；docreader 启动校验 spool 可写并在 `/healthz` 暴露 `spool_ok`；unary 恢复 128MiB 消息上限，流式帧保持 2MiB；并发解析等待 spool 槽位而不是立即拒绝；表格截断在文档页显示警告。新增 embedding chunk 预警/硬上限（`EMBEDDING_CHUNK_WARNING_THRESHOLD`、`EMBEDDING_MAX_CHUNKS_PER_DOCUMENT`）、`UPLOAD_SESSION_RETENTION_DAYS` 会话回收、`scripts/reparse_kb.sh` 批量重解析工具，以及 parse/truncated/rows/spool/embedding 指标。worker 改用 bidi `ParseDocumentBlocks`，blocks 按 `DOCREADER_BLOCK_BATCH`（默认 200）分批返回，解除大表格单条 gRPC 响应上限。
- 图谱快照审核通过时补写 `activated_at`，并在审核响应中返回；此前 ACTIVE 快照的激活时间为空。
- 图谱快照写库改为分批（实体/别名/关系/来源各 500 行/批），避免大知识库触发 PostgreSQL `extended protocol limited to 65535 parameters`，100 文档 / 10k chunk 的合成库可正常产出快照。
- 重建知识页/图谱在已有活跃 run 时返回 `started:0` 并提示“已有构建正在进行”，不再伪装成已排入新任务；运维重试改为 `FAILED → RETRY` 条件更新，并发点击只有一个请求生效，避免重复重置与重投单元。

## [0.3.0] - 2026-11-20

### Added

- 容量触发指标与告警：`sse_tails_active`、`graph_snapshot_entities`/`graph_snapshot_relations`、`db_pool_in_use`/`db_pool_max_open`/`db_pool_wait_count`/`db_pool_wait_seconds`，并新增 4 条 ticket 级告警规则与 promtool 用例。
- 知识库详情右侧内嵌问答聊天框：历史会话 Popover、新建会话留在本页，窄屏自动改为抽屉；`/chat` 恢复左侧按知识库分组的会话列表，分组可折叠、悬浮可新建会话、会话不显示时间。
- 文件夹树以知识库名称为根节点，顶层文件夹挂在根下；新建文件夹改为列表内联输入（输入框 + ✓/✗、Enter/Esc），支持在悬浮文件夹下新建子文件夹；移动文档/文件夹的目录选择改为同一套树形下拉。
- 审计动作与资源枚举补齐模型供应商、成员变更、整理重试等取值，审计筛选与表格展示中英文案。

### Changed

- 资源级授权接缝：新增 `authz.ResourceTarget` 与 `AuthorizeResource`，知识库检查统一经单一入口；移除领域包直接调用通用 `Authorize` 与手写策略路径的通道，并新增 `archtest` 授权静态门禁。
- CI 覆盖率门禁由 warn 改为 enforce；`scripts/coverage_tiers.txt` 按 2026-11-19 实测基线校准（无单测的适配器包归零并注明集成验收覆盖，`httpapi` 69%、`search` 21%、`storage` 20%）。
- 知识库详情工作区：文件夹栏与文档列表等高，成员与知识整理页签占满可视区域并在卡片内滚动。

### Fixed

- 运行时镜像升级 zlib 到 1.4-r0，修复 `ALPINE-CVE-2026-4738`（api 与 mcp 镜像）。
- 构建工具链升级到 Go 1.26.11，修复 `GO-2026-6859`（HTTP/1 MaxBytesReader 头竞争，api 与 mcp 二进制）。
- 文档版本写入栅栏：被替换版本进入 `CANCELLED` 后，进行中的 parse/normalize/chunk/embed/index 不会把版本写回 `CHUNKED`/`EMBEDDED`/`EVIDENCE_READY`，不重建 chunks/证据包也不触发投影；worker 将 superseded 视为已确认并关闭对应 stage/pipeline。
- 知识空间写入并发：文件夹移动/递归删除、批量移动与知识库删除接入 KB 级 PostgreSQL advisory 锁（3s 等待超时返回 409），校验与写入进入同一临界区；SQLite 单测保持 no-op。
- 迟到投递不再在父运行被清理后创建无租户的 `task_inbox` 行：claim 返回 `stale delivery` 并由 worker 直接确认；reconcile 新增无租约 `PROCESSING` 行回收（15 分钟宽限），`/ops/reconcile` 报告新增 `inboxesAbandoned`。
- 知识整理运行表固定列宽并在窄屏横向滚动，避免列挤压。
- 窄屏审计筛选不再出现未翻译的裸枚举（如 `model_provider_deleted`）。

## [0.2.0] - 2026-11-14

### Added

- 检索质量闭环：助手消息有帮助/没帮助、引用点击上报，`/ops/quality` 与运维「检索质量」页展示反馈、最近评估与回归状态；评估报告导入后按 6 项指标与上一份对比，下降 >0.02 标记 `regressed` 并触发告警；`rerank_enabled` 等高风险变更保存前必须有 7 天内的评估。
- 零配置预置包：`EnterprisePresetV1` manifest、内置 `general-enterprise@1.0.0`、`preset validate|import|export|diff` 工具链，建库时选包并复制默认值；租户可克隆/导入/编辑/删除自己的包，内置包只读，租户包按租户隔离。
- Per-KB Embedding 迁移：按知识库绑定模型/维度，向量写入 `(chunk, model)` 变体表并保留 `chunks.embedding` 兼容列；迁移作业支持 build → verify → cutover → rollback → finalize，`embedctl backfill-embeddings` 负责升级回填，1M 行数据面 p95 98.5ms。
- 向量/格式端口化：`vectorindex.Manager` 与 `formats.Registry` 收敛 pgvector 与文档格式能力，为替换实现提供端口边界。
- 模型供应商目录：租户级 provider CRUD、API Key 加密、健康探测/降级/限流，按知识库绑定 chat/rerank/embedding。
- 配置单一事实源与变更预检：schema 驱动服务端校验、OpenAPI 与前端表单；`POST /api/v1/config/preview` 返回 old→new diff、影响计数、阻塞项与动作建议，切块/embedding 变更不会被静默保存。
- LDAP/AD 登录、组到角色映射与离目录撤权；MCP 多知识库连接、自检、配置模板、Key 过期与六平台发布；Prometheus/Alertmanager/Grafana 可观测性包。
- 对外快速开始：`scripts/quickstart.sh`、`scripts/quickstart_check.sh`、`quickstart.compose.yml` 与示例语料，使用本地确定性模型和开发身份完成部署、入库、检索与问答自检。
- 公开文档：快速开始、故障排查、架构、API、竞品对比、Demo 剧本、文档站（MkDocs Material + Mermaid）与 GitHub Pages 工作流。
- 开源治理：`SECURITY.md`、`CONTRIBUTING.md`、`CODE_OF_CONDUCT.md`、`SUPPORT.md`、`GOVERNANCE.md`、`ROADMAP.md`、`THIRD_PARTY_NOTICES.md`、`CODEOWNERS`、Issue/PR 模板。
- API 与 Web 服务健康检查，quickstart 依赖按健康状态就绪后再启动。
- Playwright E2E：上传→解析→检索→问答→删除主链路、管理台、可访问性与响应式检查，新增 embedding 迁移入口、检索质量反馈与预置包回归；接入 CI `e2e` job 与报告产物。

### Changed

- 升级顺序固定为 `migrate → backfill-embeddings → docreader → worker → api`；v0.1.0 → 当前版本的升级/回滚由本地双镜像演练（`scripts/upgrade_drill.sh`）覆盖，报告不提交仓库。
- `README.md` 重写为公开产品文档；`DESIGN.md` 与公开文档移除内部里程碑编号和本地路径。
- 回滚口径修正：`0028`–`0035` 均有 down 文件，但只允许在演练/空库使用；生产回滚优先备份恢复 + 向前修复。

### Fixed

- quickstart 在 Windows Git Bash 下可完成首次初始化：脚本与迁移 SQL 固定为 LF，`embedctl` 改为按容器 PATH 解析，避免 CRLF shebang 与路径转换失败。
- 可访问性：侧栏分隔条补齐 `aria-valuemin/aria-valuemax/aria-valuenow`，浅色主题绿色标签对比度达到 WCAG AA。
- 知识库配置响应补齐 `presetName/presetVersion`，避免预置包绑定在配置页丢失。

## [0.1.0] - 2026-11-07

### Added

- 租户管理台：租户概览、配额覆盖编辑/恢复、成员角色管理、审计筛选与 CSV 导出。
- 租户配额覆盖动态接入文档入库与问答链路，配额变更与审计在同一事务内提交。
- 发布构建注入版本、提交与构建时间：`api --version`、启动日志 `build_info` 和 OCI 镜像标签。
- 发布工作流：tag 触发镜像构建、SBOM 生成、cosign 无密钥签名与 GitHub Release 产物。
- 发布编排覆盖文件，支持按 tag 或 digest 固定 api/docreader 镜像；新增升级、校验与回滚运行手册。

### Changed

- Go 模块路径由占位符 `github.com/example/rag-platform` 迁移为 `github.com/hzc19970630/rag-platform`。
- 管理台导航与页面标题统一为「租户管理」。

### Security

- 审计 CSV 导出对公式注入前缀做转义；发布镜像附带 SBOM 并提供签名校验步骤。
- 升级 `golang.org/x/net` 至 0.62.0，修复 HTML 解析拒绝服务漏洞（CVE-2026-78661），发布镜像 Trivy 门禁通过。
