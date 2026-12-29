# RAG Platform

面向企业内部知识库的多租户 RAG 平台：把数字文档、扫描页与结构化表格加工成可治理、可检索、可追溯的证据，并输出带引用的答案。

当前版本：[v0.6.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.6.0)（包含高可用拓扑 B1、MCP 连接增强 B22-B、文件夹级 ACL B6-c、OCR 逐页复核 B7a、分块不可变修订 B24、视觉 OCR 与多模态解析、列式表格 `tablehouse`/工具调用、Valkey 8.1 与操作级并发 RLS）

## 核心能力

- **证据驱动**：BM25 + 向量混合召回，RRF 融合，引用必须指向本次授权证据；证据不足时拒答。
- **企业治理**：租户/知识库 RBAC、API Key、审计、配额、可选的 PostgreSQL RLS。
- **可运营入库**：异步流水线、状态机、幂等、重试、死信、reconcile、SSE 断线续传。
- **可扩展知识层**：可选的 Wiki 投影与关系投影，按知识库独立启停。
- **可交付发布**：扫描后的镜像、CycloneDX SBOM、cosign 签名、升级/回滚手册。

## 架构概览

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

详细说明见[架构](architecture.md)。

## 快速入口

| 目标 | 文档 |
| --- | --- |
| 本机启动并完成首个问答 | [快速开始](quickstart.md) |
| 启动失败或结果异常 | [故障排查](troubleshooting.md) |
| 理解入库与检索链路 | [架构](architecture.md) |
| 备份、升级、故障演练 | [运维](operations.md) |
| 校验 Release、升级与回滚 | [发布与回滚](releases.md) |
| 查看 HTTP 契约 | [API](api.md) |
| 与 Dify/RAGFlow 等对比 | [竞品对比](comparison.md) |
| 录制演示 | [Demo](demo.md) |

## 能力边界

- 扫描件、PNG/JPEG/WEBP/BMP 单图、文档嵌图与混合 PDF 支持通过「组织管理 -> 模型服务」选择视觉模型（或部署 `OCR_VISION_MODEL` 兜底）按页转录并缓存；未配置时记录跳过，尚无内置离线本地 OCR 引擎与独立人工复核工作台。
- 一个知识库同一时刻绑定一个生效的 Embedding 模型与维度；支持受管的在线迁移（建变体表 → 回填 → 切换 → 回滚）。
- Rerank 默认关闭，需要基于评估集显式开启；内置表工具问答按 `table_qa_enabled=auto` 在有表资产的库中触发。
- 外部连接器支持 `http_manifest`、`s3`（MinIO/Ceph/OSS/OBS）、`enterprise_dms`（通用 REST + 泛微/蓝凌 OA/Documentum 预设）与 `webdav`（RFC 4918 网盘），支持增量同步、连接测试、目标目录 ACL 继承与 B32 法律保留容错 tombstone；源端逐条 ACL 同步（`D4`）与部门主体（`B6-d`）待后续接入。
- Compose 是当前唯一官方部署方式；高可用集群与 Kubernetes/Helm 尚未交付。

## 参与

- [贡献指南](contributing.md)
- [安全策略](security.md)
- [公开路线图](https://github.com/hzc19970630/rag-platform/blob/main/ROADMAP.md)
- [GitHub Issues](https://github.com/hzc19970630/rag-platform/issues)
