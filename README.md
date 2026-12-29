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
- **治理可评审**：租户/知识库 RBAC、API Key、审计、配额，可选 PostgreSQL RLS（ENABLE + FORCE）。
- **零配置但不锁死**：预置包是数据件；建库复制默认值，租户可克隆/编辑自己的包，内置包只读。
- **可被集成**：提供 `stdio` MCP（11 个受权工具、3 类 Resources 与 2 个 YAML 管理 Prompts，支持单库默认、`topK`/`contextTokenLimit`、按 Key 限流与 `npx`/`uvx` 包装）以及 TypeScript / Python SDK。

**v0.6.0 新增**：B1 高可用拓扑与故障切换演练（PostgreSQL 物理流复制主备 + WAL 归档 + [promote-standby.sh](deploy/postgres/ha/promote-standby.sh) 升主与 ParadeDB BM25 `REINDEX`、Valkey 主从 + 3 节点 Sentinel 自动选主与本地 `MemoryLimiter` 降级、MinIO 4 节点分布式 `EC:2`、标准库 SSE/S3 主动探活代理 [cmd/edgeproxy](cmd/edgeproxy) 与多节点隔离演练 `make b1-acceptance`）。完整变更见 [CHANGELOG](CHANGELOG.md)。

> 当前版本 [v0.6.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.6.0)（含高可用拓扑 B1、MCP 连接增强 B22-B、文件夹级 ACL B6-c、逐页 OCR 复核 B7a 与分块不可变修订 B24）。
> 生产使用前请阅读[能力边界](#能力边界)与[安全策略](SECURITY.md)：暂不支持独立离线 OCR 引擎、Kubernetes/Helm 与多外部连接器。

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
| 文档入库 | 可用 | PDF（数字与混合/扫描页）、DOCX（含文本框/表/Chart）、XLSX/CSV、PPTX（含 SmartArt/Chart/图片页）、Markdown、TXT、HTML、PNG/JPEG（10 种注册格式） |
| 混合检索与自适应规划 | 可用 | `AdaptivePlanner` 协调 Evidence（BM25+向量）与 Wiki/Relation 三平面并发召回，RRF 融合，可配置 Rerank |
| 大表格列式存储与工具问答 | 可用 | `tablehouse`（S3 Parquet + DuckDB 隔离只读 SQL）、三档容量策略与问答内置只读工具调用（含表行精准引用） |
| 检索质量闭环 | 可用 | 回答有帮助/没帮助、引用点击、评估报告导入（含工具评估矩阵）与回归告警，高风险变更保存前必须回放评估集 |
| 零配置预置包 | 可用 | 内置通用企业包；建库选包复制默认值，租户可克隆/导入/编辑自己的包，内置包只读 |
| 引用与拒答 | 可用 | 引用回查 Chunk（含历史不可变修订 `chunkRevision`）、文档版本与表格行区间；越权/未注册引用拒绝输出 |
| 多租户与 RBAC | 可用 | Owner/Admin/Editor/Viewer、API Key、OIDC/LDAP、审计、租户配额与多副本分布式限流（Valkey） |
| 文档生命周期 | 可用 | 断点续传分片/批量上传、版本历史、分块不可变编辑与历史修订（B24）、重新解析、回滚、软删除、保留期清理 |
| 外部数据源 | 可用（单类型） | `http_manifest` 增量同步、tombstone、SSRF 防护、凭据加密 |
| Wiki / 关系投影 | 可用（可选） | 按知识库开关、批次 epoch 与工作单元化容错；投影失败不阻断 Evidence RAG |
| 异步问答 | 可用 | Worker 生成、SSE 续传、租约与终态收敛 |
| 向量空间迁移 | 可用 | 按知识库切换 Embedding 模型/维度，重建→验证→切换→回滚，旧空间保留到 finalize |
| 浏览器 E2E | 可用 | Playwright 覆盖主链路、管理台、可访问性，以及 embedding 迁移入口、检索质量反馈、预置包 |
| 可观测性 | 可用 | Prometheus 指标、OTLP 追踪、告警规则与 Grafana 面板 |
| MCP / SDK | 可用 | `stdio` MCP（11 个受权工具、3 类 Resources、2 个 Prompts、按 Key 限流、`npx`/`uvx` 包装）与 TypeScript/Python SDK |
| 视觉 OCR 与媒体 | 部分可用 | 支持在「组织管理 -> 模型服务」选择视觉模型（或由 `.env` `OCR_VISION_MODEL` 兜底）完成扫描/混合 PDF、PNG/JPEG/WEBP/BMP、Docx/PPTX 嵌图、内联图文与图版 Slide 转录并缓存，并提供逐页视觉 OCR 复核/单页重跑工作台（B7a）；无视觉模型时跳过，尚无独立离线 OCR 引擎 |
| 更多连接器与文件夹权限 | 部分可用 | 当前仅 `http_manifest`（金融源与 S3 优先规划中）；文件夹树、标签与加性文件夹级 ACL（B6-c，按 `folders.path` 子树继承 `viewer/editor`）已可用，部门树主体（B6-d）待触发 |
| Kubernetes/Helm | 未提供 | 当前交付方式为 Docker Compose（已提供 [ha.compose.yml](deploy/docker-compose/ha.compose.yml) 单区域高可用拓扑）；Helm Chart 与跨区多活归属后续 GA 交付 |

## 发布与校验

发布由 `v*.*.*` tag 触发：先跑完整验证，再构建并扫描镜像，生成 CycloneDX SBOM，推送 GHCR，签名镜像 digest 与校验和，最后创建 GitHub Release。

从 Release 下载并校验产物：

```bash
VERSION=v0.6.0
gh release download "$VERSION"
sha256sum -c SHA256SUMS

cosign verify-blob \
  --bundle SHA256SUMS.cosign.bundle \
  --certificate-identity "https://github.com/hzc19970630/rag-platform/.github/workflows/release.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
  SHA256SUMS
```

镜像签名、digest、SBOM 与升级/回滚步骤见[发布手册](docs/releases.md)。每个 Release 都附带 `release-manifest.txt`、两个镜像的 SBOM 与 `SHA256SUMS`。

## 文档

在线文档站：<https://hzc19970630.github.io/rag-platform/>（由 `.github/workflows/docs.yml` 从 `docs/` 构建并发布）。

| 文档 | 内容 |
| --- | --- |
| [快速开始](docs/quickstart.md) | 一条命令启动、首个问答、常用命令 |
| [故障排查](docs/troubleshooting.md) | 端口、模型、解析、迁移、容器问题 |
| [测试](docs/testing.md) | Go/前端单测、Playwright E2E、CI 门禁 |
| [架构说明](docs/architecture.md) | 组件、入库、检索、租户隔离与部署 |
| [运维手册](docs/operations.md) | 迁移、备份、故障演练、指标与告警 |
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

- 扫描件、单图与混合扫描 PDF 依赖多模态视觉模型（在「组织管理 -> 模型服务」选择或由部署 `OCR_VISION_MODEL` 兜底）进行逐页/嵌图识别转录（默认不限制页数，全文件扫描；可通过 `OCR_MAX_PAGES` 按需设置单文档上限）；未配置视觉模型时跳过 OCR 页（不会假装覆盖完整），尚无内置离线 OCR 引擎与独立人工复核工作台。
- 一个知识库同一时刻只有一个生效的 Embedding 模型与维度；切换走“迁移作业 + 回填 + 切换/回滚”，`finalize` 后旧向量被清理，只能靠备份恢复。
- Rerank 默认关闭，需要基于评估集显式开启；内置表问答工具默认按 `table_qa_enabled=auto` 在存在表资产的知识库中触发。
- 关系投影使用 PostgreSQL 关系表，不提供独立图数据库或独立图查询可视化前端。
- 外部连接器目前只有 `http_manifest`；文件夹已支持目录树与标签批量管理，但暂不支持文件夹/文档级独立 ACL。
- Compose 是当前唯一官方部署方式（已提供单区域多节点高可用拓扑 [ha.compose.yml](deploy/docker-compose/ha.compose.yml) 与 `make b1-acceptance` 故障切换演练）；Kubernetes/Helm 与跨区域多活尚未交付。

完整的能力与限制说明见[架构说明](docs/architecture.md)和[路线图](ROADMAP.md)。

## 安全

请勿在公开 issue 中报告安全漏洞。使用 GitHub 的私有漏洞报告流程，详见[安全策略](SECURITY.md)。生产部署至少应关闭开发身份、替换所有占位凭据、启用 OIDC、把数据面放在私网，并评估 RLS enforce 模式。

## 许可证

本项目使用 [MIT License](LICENSE)。随附的第三方组件保留各自许可证；分发前请阅读[第三方声明](THIRD_PARTY_NOTICES.md)与[许可证盘点](docs/licensing.md)，其中 ParadeDB 与 MinIO 的 AGPL 许可证需要单独评审（原 Redis 已于 2026-12-23 替换为 BSD-3-Clause 的 Valkey 8.1）。
