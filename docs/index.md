# RAG Platform

面向企业内部知识库的多租户 RAG 平台：把数字文档、扫描页与结构化表格加工成可治理、可检索、可追溯的证据，并输出带引用的答案。

当前版本：[v0.17.0](https://github.com/hzc19970630/rag-platform/releases/tag/v0.17.0)（涵盖高可用拓扑 B1、Kubernetes/Helm 交付 B2、OIDC 组映射与 SCIM 2.0 B3-B1/B3-B2、文件夹级 ACL 与部门树主体 B6-c/B6-d、WPS 与纯离线 CPU OCR B42/B7a、金融/企业连接器 B7b、金融最小合规集 B8、W3C PROV-O 导出与快照 B18、远程 HTTP/SSE MCP 与联邦检索/写工具 B22-C/B43、分块不可变修订 B24、Break-Glass 本地应急管理员 B25、标准问答 FAQ 一等证据条目 B26、国密 SM2/SM3/SM4 与 GM/T 0024 网关模板 B31、法律保留/访问复核 B32/B33、预算告警与模型降级链 B41、列式表格 `tablehouse` 及 `connector-plugin/v2` 连接器插件与三态源权限 ACL 映射 D4）

## 核心能力

- **证据驱动**：BM25 + 向量混合召回，RRF 融合，支持标准问答 FAQ 成对证据（`B26`）与标签作用域检索，引用必须指向本次授权证据；证据不足时拒答。
- **企业治理**：租户/知识库/文件夹/部门树 RBAC（含 OIDC 组映射与 SCIM 2.0）、源文档级 ACL 强隔离（`D4`）、默认关闭的 Break-Glass 本地应急管理员（`B25`）、API Key（含 `allowedMcpTools` 白名单）、防篡改哈希链审计、KMS 信封加密与国密 `SM2/SM3/SM4`（`B31`）、PII/DLP、模型出站白名单、法律保留/eDiscovery、访问复核、预算硬上限、配额与 PostgreSQL `ENABLE+FORCE` RLS（72 张租户表 + 4 张子表 = 76 张）。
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
| Kubernetes / Helm 部署 | [Kubernetes 与 Helm](kubernetes.md) |
| 国密与信创基线 | [国密与信创指南](xinchuang-and-gm.md) |
| 运维与故障演练 | [运维](operations.md) |
| 校验 Release、升级与回滚 | [发布与回滚](releases.md) |
| 查看 HTTP 契约 | [API](api.md) |
| 与 Dify/RAGFlow 等对比 | [竞品对比](comparison.md) |
| 录制演示 | [Demo](demo.md) |

## 能力边界

- 扫描件、PNG/JPEG/WEBP/BMP 单图、WPS（`.wps/.et/.dps`）、文档嵌图与混合 PDF 支持通过「组织管理 -> 模型服务」选择视觉模型（或部署 `OCR_VISION_MODEL` 兜底）或纯内网离线轻量 CPU OCR（Tesseract 5 / 可选 RapidOCR，支持 `OCR_OFFLINE_MODE`）按页转录并缓存，并提供逐页对比、OCR 文本与 B24 分块修订工作台；未配置且关闭离线模式时显式跳过。真实金融/医疗扫描语料基线门槛（`B7a-3`）待实际语料补齐。
- 一个知识库同一时刻绑定一个生效的 Embedding 模型与维度；支持受管的在线迁移（建变体表 → 回填 → 切换 → 回滚）；Chat/OCR 支持按知识库配置有序 Fallback 链与组织/知识库 Token 及估算费用预算护栏（`B41`）。
- Rerank 默认关闭，需要基于评估集显式开启；内置表工具问答按 `table_qa_enabled=auto` 在有表资产的知识库中触发。
- 外部连接器内置 `http_manifest`、`s3`（MinIO/Ceph/OSS/OBS）、`enterprise_dms`（通用 REST + 泛微/蓝凌 OA/Documentum 预设）与 `webdav`（RFC 4918 网盘），支持增量同步、连接测试、目标目录 ACL 继承（含 B6-c/B6-d 部门树与 IdP 组主体）、B32 法律保留容错 tombstone，以及 `D4` 进程外 `connector-plugin/v2` HTTP 插件协议（向后兼容 `v1`，支持游标分页、`deletedExternalIds`、HMAC-SHA256 签名、`requireTls`、每插件熔断器与 `/v2/schema`）与三态源权限 ACL 映射（含逐文档 `source_item_acl` Fail-Closed 强隔离）；`examples/connector-plugins/` 内置飞书、企微、钉钉与 Confluence/SharePoint 4 个零依赖参考插件。
- 支持 Docker Compose（单机 + `B1` HA 拓扑）与官方 Kubernetes Helm v3 Chart（`B2`，含 `values-prod.yaml` HA 与 `values-airgap.yaml` 离线私有库配置）；已内置 `B31` 纯 Go 国密 `SM2/SM3/SM4` 密码敏捷层与 GM/T 0024 网关模板，硬件 HSM/SDF 加密机、国产数据库实机认证、行业垂直包（`B23-V`）与 ParadeDB/MinIO 的 AGPL 商业法务结论（`A2`）待客户触发。

## 参与

- [贡献指南](contributing.md)
- [安全策略](security.md)
- [公开路线图](https://github.com/hzc19970630/rag-platform/blob/main/ROADMAP.md)
- [GitHub Issues](https://github.com/hzc19970630/rag-platform/issues)
