# RAG Platform

[![CI](https://github.com/hzc19970630/rag-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/hzc19970630/rag-platform/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/hzc19970630/rag-platform)](https://github.com/hzc19970630/rag-platform/releases/latest)
[![License](https://img.shields.io/github/license/hzc19970630/rag-platform)](LICENSE)
[![Docs](https://img.shields.io/badge/docs-online-blue)](https://hzc19970630.github.io/rag-platform/)

[English](README.en.md) | [简体中文](README.md)

面向企业内部知识库的多租户 RAG 平台。**答案必须带证据，权限和升级都能被审计。**

一条命令本地跑通（无需模型 API Key，使用本地确定性模型）：

```bash
git clone https://github.com/hzc19970630/rag-platform.git
cd rag-platform && cp .env.example .env && ./scripts/quickstart.sh
```

打开 <http://localhost:5173>，创建知识库、上传 `examples/demo/retrieval-handbook.md`，然后提问：
“How does hybrid recall combine keyword and vector results?”。答案会带引用，证据不足时拒答。

**为什么不是又一个 RAG Demo**

- **证据链是一等公民**：引用注册与校验、越权引用拦截、权限负向用例、无证据拒答都在答案路径里。
- **升级可回滚**：知识库级向量空间迁移（变体表 + 回填 + 切换/回滚），有可复现的 v0.1.0 → 当前版本升级演练脚本。
- **治理可评审**：租户/知识库/文件夹/部门树 RBAC（`B6-c`/`B6-d`）、连接器 3 态源权限 ACL 映射与 `connector-plugin/v2` 插件协议（`D4`）、OIDC 组映射与 SCIM 2.0（`B3-B1`/`B3-B2`）、默认关闭的 Break-Glass 本地应急管理员（`B25`）、API Key（含 `allowedMcpTools` 白名单）、KMS 信封加密、国密 `SM2/SM3/SM4` 密码敏捷套件（`B31`）、PII/DLP、模型出口白名单、防篡改哈希链审计与 W3C PROV-O 导出（`B8`/`B18`）、法律保留/eDiscovery（`B32`）、定期访问复核（`B33`）、配额与 PostgreSQL `ENABLE+FORCE` RLS（72 张租户表 + 4 张子表 = 76 张）。
- **零配置但不锁死**：预置包是数据件；建库复制默认值，租户可克隆/编辑自己的包，内置包只读。
- **可被集成**：提供统一 `stdio` + 托管远程 Streamable HTTP / Legacy SSE MCP（21 个工具含跨库联邦检索 `search_federated` 与 7 个默认关闭的受控写工具、3 类 Resources 与 2 个 Prompts，支持 `allowedMcpTools` 白名单、按 Key 限流与 `npx`/`uvx` 包装）以及 TypeScript / Python SDK。

**v0.17.0 能力里程碑**：在 `v0.14.0` 企业治理基线（`B1` HA、`B2` Helm v3、`B3` OIDC/SCIM 2.0、`B6-c`/`B6-d` 目录与部门树 ACL、`B7b` 企业连接器、`B8` 金融最小合规集、`B18` W3C PROV-O、`B22-C` 远程 MCP、`B32`/`B33` 法律保留与访问复核、`B41`–`B43` 预算降级/WPS+离线 OCR/MCP 白名单）之上，进一步交付了 `B31` 国密 `SM2/SM3/SM4` 密码敏捷套件与 GM/T 0024 网关模板（`v0.15.0`）、`B25` Break-Glass 本地应急管理员与 `B26` 标准问答 FAQ 一等证据条目（`v0.16.0`），以及 `D4` 进程外 `connector-plugin/v2` 连接器插件协议（向后兼容 `v1`，含游标分页、HMAC-SHA256 签名与 `examples/connector-plugins/` 飞书/企微/钉钉/Confluence+SharePoint 参考插件）与三态源权限 ACL 映射（`v0.17.0`）。完整变更见 [CHANGELOG](CHANGELOG.md)。

> 当前版本 [v0.17.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.17.0)。
> 生产或商业分发前请阅读[能力边界](#能力边界)、[安全策略](SECURITY.md)与[合规加固基线](docs/compliance-assessment.md)：真实语料 OCR 门禁（`B7a-3`）、硬件 HSM/SDF 加密机、SaaS/IM 业务插件实现、垂直行业包（`B23-V`）与 AGPL 组件商业法务结论（`A2`）待按需收口。

[快速开始](docs/quickstart.md) · [在线文档](https://hzc19970630.github.io/rag-platform/) · [Release](https://github.com/hzc19970630/rag-platform/releases/latest) · [竞品对比](docs/comparison.md)

## 架构

```mermaid
flowchart LR
    U[浏览器] --> W[React 管理台]
    W --> A[Go API]
    A --> P[(PostgreSQL<br/>pgvector + ParadeDB)]
    A --> R[(Valkey / Asynq)]
    A --> S[(S3 / MinIO)]
    A --> D[docreader<br/>gRPC 解析器]
    A --> T[tablehouse<br/>Parquet / DuckDB]
    A --> L[Chat / Embedding / Rerank / VLM]
    R --> K[Go Worker]
    K --> P
    K --> S
    K --> D
    K --> T
    K --> L
```

API 负责认证、授权、知识库、检索、问答与 SSE；Worker 负责解析、切分、Embedding、索引和投影。解析器运行在受限容器中，原始文件只经受控接口读取。详细设计见[架构说明](docs/architecture.md)。

## 快速开始

前置条件：Docker Engine/Desktop（Compose v2）、Git。首次构建需要下载镜像和依赖，通常 5–15 分钟。

```bash
git clone https://github.com/hzc19970630/rag-platform.git
cd rag-platform
cp .env.example .env
./scripts/quickstart.sh
```

打开 <http://localhost:5173>，在登录页点击“继续（开发模式）”，然后：

1. 创建知识库。
2. 上传一个 Markdown/TXT/PDF 文档，等待状态变为 `EVIDENCE_READY`。
3. 进入问答，提问文档中的内容，检查答案与引用。
4. 运行自检脚本复核整条链路：

```bash
./scripts/quickstart_check.sh
```

停止服务：

```bash
./scripts/quickstart.sh --down
```

快速开始使用本地确定性模型和开发身份，**只用于本机体验**。生产配置、OIDC、真实模型和对象存储请见[快速开始](docs/quickstart.md)与[运维手册](docs/operations.md)。

## 能力

| 能力 | 状态 | 说明 |
| --- | --- | --- |
| 文档入库 | 可用 | PDF（数字与混合/扫描页）、DOCX（含文本框/表/Chart）、XLSX/CSV、PPTX（含 SmartArt/Chart/图片页）、WPS（`.wps/.et/.dps`）、Markdown、TXT、HTML、PNG/JPEG/WEBP/BMP（15 种注册格式），以及 `faq` 标签成对标准问答一等证据切分与导入/导出（`B26`） |
| 混合检索与自适应规划 | 可用 | `AdaptivePlanner` 协调 Evidence（支持可插拔 `SEARCH_BACKEND=paradedb\|postgres_fts\|opensearch` 关键词 + `pgvector` 向量）与 Wiki/Relation 三平面并发召回，支持最多 20 库跨库联邦检索（`search_federated`）、按标签限定检索/问答范围、RRF 融合与可配置 Rerank |
| 大表格列式存储与工具问答 | 可用 | `tablehouse`（S3 Parquet + DuckDB 隔离只读 SQL）、三档容量策略与问答内置只读工具调用（含表行精准引用） |
| 检索质量闭环 | 可用 | 回答有帮助/没帮助、引用点击、评估报告导入（含工具评估矩阵）与回归告警，高风险变更保存前必须回放评估集 |
| 零配置预置包 | 可用 | 内置通用企业包；建库选包复制默认值，租户可克隆/导入/编辑自己的包，内置包只读 |
| 引用与拒答 | 可用 | 引用回查 Chunk（含历史不可变修订 `chunkRevision`）、文档版本与表格行区间；越权/未注册引用拒绝输出，支持 W3C PROV-O 签章导出与时间点快照（`B18`） |
| 多租户与企业治理 | 可用 | Owner/Admin/Editor/Viewer、部门树与目录子树 ACL（`B6-c`/`B6-d`）、源文档级 ACL 强隔离（`D4`）、OIDC 组映射与 SCIM 2.0（`B3-B1`/`B3-B2`）、LDAP、默认关闭的 Break-Glass 本地应急管理员（`B25`）、KMS 信封与国密 `SM2/SM3/SM4`（`B8`/`B31`）、PII/DLP/出站白名单、法律保留/eDiscovery（`B32`）、定期访问复核（`B33`）与 Valkey 分布式限流 |
| 文档生命周期 | 可用 | 断点续传分片/批量上传、版本历史、分块不可变编辑与历史修订（`B24`）、重新解析、回滚、软删除、法律保留与保留期清理 |
| 外部数据源与插件 | 可用 | 内置 `http_manifest`、`s3`、`enterprise_dms`（通用 REST / 泛微 OA / 蓝凌 OA / Documentum 预设）与 `webdav`（`B7b`），支持进程外 `connector-plugin/v2` HTTP 插件（游标分页、HMAC-SHA256 签名、三态源权限 ACL 映射，`D4`），并在 `examples/connector-plugins/` 提供飞书/企微/钉钉/Confluence+SharePoint 参考插件 |
| Wiki / 关系投影 | 可用（可选） | 按知识库开关、批次 epoch 与工作单元化容错；投影失败不阻断 Evidence RAG |
| 流式与异步问答 | 可用 | 端到端 Token 级 SSE 流式输出（`EventDelta` + DLP Fail-Closed 护栏 + 停止生成）、Worker 异步续传、租约与终态收敛 |
| 模型预算与向量迁移 | 可用 | 组织/知识库 Token 与估算费用预算告警/硬上限及 Chat/OCR 降级链（`B41`）；按知识库在线迁移 Embedding 模型/维度（重建→验证→切换→回滚） |
| 浏览器 E2E | 可用 | Playwright 覆盖主链路、管理台、可访问性，以及 embedding 迁移入口、检索质量反馈、预置包 |
| 可观测性 | 可用 | Prometheus 指标、OTLP 追踪、25 条告警规则（Helm `PrometheusRule` 与 Compose 全量同步）与 Grafana 面板 |
| MCP / SDK | 可用 | 统一 `stdio` + 远程 Streamable HTTP / Legacy SSE MCP（21 个工具含 7 个受控写工具、3 类 Resources、2 个 Prompts、`allowedMcpTools` 白名单、按 Key 限流、`npx`/`uvx` 包装）与 TypeScript/Python SDK |
| 视觉 / 离线 OCR 与外部版面解析 | 可用（待实语料门槛） | 支持组织级热切换视觉模型（`OCR_VISION_MODEL`）、纯内网离线轻量 CPU OCR（Tesseract 5 + 可选 RapidOCR，`OCR_OFFLINE_MODE`）、可选外部重型版面解析路由 `ParserRouter`（`mineru`/`docling`/`generic_layout`，失败自动回退本地）及逐页复核/单页重跑工作台；`B7a-3` 真实行业扫描语料评测门槛待补齐 |
| 国密与信创基线 | 可用（软件层） | `CRYPTO_PROFILE=sm` 纯 Go `SM2/SM3/SM4`（审计哈希链、KMS `sm2` 封装、`S3_SSE_MODE=sm4`、`gm_verify.py`）与 GM/T 0024（TLCP 1.1）网关模板（`B31`，见[国密与信创指南](docs/xinchuang-and-gm.md)）；硬件 HSM/SDF 加密机与国产数据库实机认证按需对接 |
| Kubernetes / Helm | 可用 | 官方 Helm v3 Chart（`deploy/helm/rag-platform`，含 `values-prod.yaml` HA、`extraVolumes`/`extraVolumeMounts` 与 `values-airgap.yaml`，已在 k3s 验证部署/升级/回滚）；独立离线包 `H4` 待客户触发 |

## 发布与校验

发布由 `v*.*.*` tag 触发：先跑完整验证，再构建并扫描镜像，生成 CycloneDX SBOM，推送 GHCR，签名镜像 digest 与校验和，最后创建 GitHub Release。

从 Release 下载并校验产物：

```bash
VERSION=v0.17.0
gh release download "$VERSION"
sha256sum -c SHA256SUMS

cosign verify-blob \
  --bundle SHA256SUMS.cosign.bundle \
  --certificate-identity "https://github.com/hzc19970630/rag-platform/.github/workflows/release.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  SHA256SUMS
```

镜像签名、digest、SBOM 与升级/回滚步骤见[发布手册](docs/releases.md)。每个 Release 都附带 `release-manifest.txt`、5 个多架构（`linux/amd64`、`linux/arm64`）镜像（`api`、`docreader`、`tablehouse`、`mcp`、`web`）的 10 份按架构 CycloneDX SBOM、前端静态包、六平台 `rag-mcp` 二进制与 `SHA256SUMS`。

## 文档

在线文档站：<https://hzc19970630.github.io/rag-platform/>（由 `.github/workflows/docs.yml` 从 `docs/` 构建并发布）。

| 文档 | 内容 |
| --- | --- |
| [快速开始](docs/quickstart.md) | 一条命令启动、首个问答、常用命令 |
| [故障排查](docs/troubleshooting.md) | 端口、模型、解析、迁移、容器问题 |
| [测试](docs/testing.md) | Go/前端单测、Playwright E2E、CI 门禁 |
| [架构说明](docs/architecture.md) | 组件、入库、检索、租户隔离与部署 |
| [搜索引擎后端](docs/search-backends.md) | 可插拔 `paradedb` / 零 AGPL `postgres_fts` / `opensearch` 配置与迁移 |
| [运维手册](docs/operations.md) | 迁移、备份、故障演练、指标与告警 |
| [Kubernetes 与 Helm](docs/kubernetes.md) | Helm v3 生产部署、NetworkPolicy 与升级回滚 |
| [合规与差距评估](docs/compliance-assessment.md) | 等保 2.0 三级 / ISO 27001 映射与安全自检基线 |
| [国密与信创指南](docs/xinchuang-and-gm.md) | `SM2/SM3/SM4` 密码敏捷层、GM/T 0024 网关与信创基线 |
| [发布手册](docs/releases.md) | 产物校验、升级、回滚 |
| [API 文档](docs/api.md) | OpenAPI 契约与在线查看方式 |
| [竞品对比](docs/comparison.md) | 与 Dify/RAGFlow 等项目的定位差异 |
| [路线图](ROADMAP.md) | 公开能力规划 |
| [贡献指南](CONTRIBUTING.md) | 开发、测试、提交与 DCO |
| [安全策略](SECURITY.md) | 漏洞报告、支持版本与加固清单 |

## 开发

```bash
# Go 检查（无宿主 Go 时可用 Docker）
make test
make lint

# 前端
cd web
npm ci
npm run codegen:check
npm test
npm run build
```

契约优先：HTTP DTO 与路由清单位于 `contracts/httpapi`，`go run ./cmd/openapi` 生成 OpenAPI，前端用 `openapi-typescript` 生成类型。修改契约后必须重新生成并提交产物。

> **UI 风格与交互规范**：当前前端视觉主题与交互打磨遵循 [`taste-skill`](https://github.com/Leonxlnx/taste-skill) 与 [`ui-ux-pro-max-skill`](https://github.com/nextlevelbuilder/ui-ux-pro-max-skill)。**后期如果要改造 UI 风格、更换视觉主题或重构界面交互，请优先加载上述两个 Skill 再行设计实施**（详见 [DESIGN.md §4.6.3](DESIGN.md#463-视觉规范与-ui-演进skill-优先加载约束)）。

依赖方向与租户过滤由静态门禁检查：

```bash
go run ./cmd/checkdeps
go run ./cmd/checktenancy
go run ./cmd/openapi -check
```

## 能力边界

- 扫描件、PNG/JPEG/WEBP/BMP 单图、WPS（`.wps/.et/.dps`）与混合扫描 PDF 支持多模态视觉模型（组织管理页热配置或 `OCR_VISION_MODEL`）、纯内网离线轻量 CPU OCR（Tesseract 5 / 可选 RapidOCR，`OCR_OFFLINE_MODE`）以及可选外部重型版面解析路由器（`EXTERNAL_PARSER_PROVIDER=mineru|docling|generic_layout`，失败自动回退本地沙箱），并支持 `OcrReviewDrawer` 逐页复核/单页重跑；真实行业扫描语料评测门槛（`B7a-3`）与音频/ASR 解析暂未交付。
- 一个知识库同一时刻只有一个生效的 Embedding 模型与维度；切换走“迁移作业 + 回填 + 切换/回滚”，`finalize` 后旧向量被清理，只能靠备份恢复。
- Rerank 默认关闭，需要基于评估集显式开启；内置表问答工具默认按 `table_qa_enabled=auto` 在存在表资产的知识库中触发。
- 关系投影使用 PostgreSQL 关系表，不提供独立图数据库或独立图查询可视化前端。
- 外部连接器内置 `http_manifest`、`s3`、`enterprise_dms` 与 `webdav`，支持文件夹目录树、加性子树 ACL（`B6-c`）、部门/IdP 组主体（`B6-d`），并已通过 `D4` 落地进程外 `connector-plugin/v2` HTTP 插件协议与三态源权限 ACL 映射（含逐文档 `source_item_acl` Fail-Closed 强隔离）；`examples/connector-plugins/` 提供飞书/企微/钉钉/Confluence+SharePoint 参考插件，核心二进制不内置重型 SaaS SDK。
- 已落地纯 Go 国密软件套件 `SM2/SM3/SM4`（`CRYPTO_PROFILE=sm`、`KMS_PROVIDER=sm2`、`S3_SSE_MODE=sm4`）、GM/T 0024（TLCP 1.1）网关模板（`B31`）与零扩展 `SEARCH_BACKEND=postgres_fts`；硬件 HSM / GM/T 0018 SDF 加密机对接、国产数据库（openGauss/Kingbase）实机生产认证以及商密密评报告待按项目触发。
- 当前同时提供 Docker Compose（含单区域高可用拓扑 [ha.compose.yml](deploy/docker-compose/ha.compose.yml)）与官方 Kubernetes Helm v3 Chart（[deploy/helm/rag-platform](deploy/helm/rag-platform)）；跨区多活、预打包离线镜像分发包（`H4`）、行业垂直预设包（`B23-V`）与保留 ParadeDB/MinIO/Grafana 时的 AGPL 商业法务收口（`A2`）按签约需求交付。

完整的能力与限制说明见[架构说明](docs/architecture.md)和[路线图](ROADMAP.md)。

## 安全

请勿在公开 issue 中报告安全漏洞。使用 GitHub 的私有漏洞报告流程，详见[安全策略](SECURITY.md)。生产部署至少应关闭开发身份、替换所有占位凭据、启用 OIDC、把数据面放在私网，并评估 RLS enforce 模式。

## 许可证

本项目使用 [MIT License](LICENSE)。随附的第三方组件保留各自许可证；分发前请阅读[第三方声明](THIRD_PARTY_NOTICES.md)与[许可证盘点](docs/licensing.md)。原 Redis 已替换为 BSD-3-Clause 的 Valkey 8.1，关键词检索亦可通过 `SEARCH_BACKEND=postgres_fts`（标准 PostgreSQL GIN，零 AGPL）或 `opensearch`（Apache-2.0）规避 ParadeDB；若商业分发仍保留 ParadeDB、MinIO 或 Grafana（AGPL-3.0），需单独完成法务评审。
