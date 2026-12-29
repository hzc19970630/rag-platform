# MCP 与 SDK

B16/B22 提供三个入口，全部复用现有 HTTP API、API Key 鉴权和租户/知识库 scope：

- **MCP Server（本地 stdio + 服务端托管远程 HTTP/SSE）**：
  - **本地 stdio**（`cmd/mcp`）与 **服务端托管远程端点**（Streamable HTTP `POST/GET/DELETE /api/v1/mcp`、兼容 Legacy SSE `GET/POST /api/v1/mcp/sse`）共享同一套协议与授权层（`internal/transport/mcpserver`），暴露 **14 个只读/问答工具**（含跨库联邦检索 `search_federated`、目录/标签读取 `list_folders`/`list_tags` 与 B40 表格工具）、**7 个默认关闭的受控写工具**（`upload_document`、`create_folder`、`move_documents`、`create_tag`、`tag_documents`、`untag_documents`、`set_folder_acl`）、**3 类 MCP Resources** 与 **2 个 MCP Prompts**。
- **零依赖启动包装**：`packages/mcp-npm`（`npx -y @rag-platform/mcp`）与 `packages/mcp-python`（`uvx rag-platform-mcp`），自动下载 Release 对应二进制并校验 `SHA256SUMS`，不在磁盘或参数中持久化凭据。
- **TypeScript SDK**（`sdk/typescript`）：从 OpenAPI 生成类型，薄客户端支持 SSE 问答、断流续传和引用回查。
- **Python SDK**（`sdk/python`）：`httpx` 薄客户端，同样的能力与示例。

MCP Server 不直接连接数据库，也不新增授权路径；它只是带着调用方的 API Key 调用 `/api/v1/*`。因此跨租户、跨知识库的越权仍由服务端拒绝。

## 1. 创建 API Key

在 Web 工作台的 **MCP 接入** 页（`/mcp`，需要租户 Owner 或 Admin）可以选择知识库并一键生成最小权限密钥（`knowledge_base:read` + `chat`，绑定所选知识库），页面会给出可直接粘贴的 stdio 配置（含二进制路径或 `npx`/`uvx` 模板）、Qoder/Claude Desktop/Cursor 配置位置、核心工具说明和构建/分发/自检步骤。

- 知识库支持多选；选择多个时页面会要求确认范围，默认仍是单库，且不提供“全租户”选项。
- 支持配置可选 **MCP 工具白名单**（`allowedMcpTools`，如仅放行 `search`、`list_documents`、`get_citation` 以禁用高消耗 `ask` 或 `table_query`）；留空表示不限制，完全兼容历史 Key。设置白名单后，`cmd/mcp` 会同步裁剪 `tools/list` 露出并拒绝未授权工具调用，HTTP API 入口也会基于路由与 `X-MCP-Tool` 确定性拒绝越权调用（`403`）并写入审计日志。
- 密钥可选 7/30/90 天或不过期（默认 30 天），并支持设置 **按 Key 每分钟限流**（`/mcp` 默认 `60 次/分钟`，可选 `60`/`120`/`300` 或 `0` 不额外限流；超出返回 HTTP `429` 与 `Retry-After`，且不影响同租户其他 Key）。
- 生成后可直接运行分步自检：Key 有效、所选知识库可读、混合检索可用；刷新页面后需粘贴 Key 才能再次自检，页面不保存明文。
- 密钥明文只在创建时显示一次，之后可在 **运维 → API Key** 中吊销，并在 **运维 → MCP 连接** 按 Key 查看调用次数、成功率、P95 耗时、403/429/超时计数、最近客户端与 invocation 明细；页面不会回显已保存密钥的明文，也不会托管二进制或代理 MCP 会话。

也可以直接调用 API 创建同样的 Key，供脚本或 SDK 使用。Key 至少需要 `knowledge_base:read` 和 `chat`，并建议用 `knowledgeBaseIds`、`allowedMcpTools` 与 `rateLimitPerMinute` 限定范围、可用工具面与频率：

```bash
curl -sS http://localhost:8082/api/v1/api-keys \
  -H 'X-Dev-User-ID: dev-user' -H 'X-Dev-Tenant-ID: dev-tenant' \
  -H 'Content-Type: application/json' \
  -d '{"name":"mcp","capabilities":["knowledge_base:read","chat"],"knowledgeBaseIds":["kb-dev"],"allowedMcpTools":["search","list_documents","get_citation"],"rateLimitPerMinute":60}'
```

返回的 `token`（`rk_...`）只放在环境变量或密钥管理里，不要提交到仓库。

## 2. 运行 MCP Server

```bash
go build -o bin/rag-mcp ./cmd/mcp
RAG_API_URL=http://localhost:8082/api/v1 RAG_API_KEY=rk_... ./bin/rag-mcp
```

Release 提供 `rag-mcp-<version>-<os>-<arch>` 二进制（linux/darwin/windows × amd64/arm64，Windows 带 `.exe`），随 `SHA256SUMS` 与 sigstore 签名一起发布；也可以使用镜像：

```bash
docker run -i --rm \
  -e RAG_API_URL=http://host.docker.internal:8082/api/v1 \
  -e RAG_API_KEY=rk_... \
  ghcr.io/hzc19970630/rag-platform/mcp:<version>
```

镜像以非 root 用户运行，通过 stdio 与客户端通信。构建出的二进制必须与运行它的系统一致。在 Apple Silicon Mac 上运行 Qoder 时，要使用 `darwin/arm64` 版本；不要直接使用 Linux 容器里编译出的 ELF 文件。没有本机 Go 时可在 Docker 中交叉编译：

```bash
# 没有本机 Go 时，可在 Docker 中交叉编译 macOS 版本
docker run --rm -v "$PWD":/src -w /src \
  -e CGO_ENABLED=0 -e GOOS=darwin -e GOARCH=arm64 \
  golang:1.26-alpine go build -trimpath -o bin/rag-mcp-darwin-arm64 ./cmd/mcp
```

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `RAG_API_URL` | `http://localhost:8082/api/v1` | 平台 API 根地址（含 `/api/v1`） |
| `RAG_API_KEY` | 必填 | `rk_` 开头的 API Key |
| `RAG_MCP_TIMEOUT_SECONDS` | `180` | 单次工具调用/问答的总超时 |
| `RAG_DEFAULT_KNOWLEDGE_BASE_ID` | 空 | 可选默认知识库 ID；设置后或当 Key 仅绑定单个知识库时，工具调用可省略 `knowledgeBaseId` |
| `RAG_MCP_PROMPT_DIR` | 空（使用内嵌 YAML） | 可选 prompt 模板目录，覆盖内嵌的 `config/prompt_templates/mcp_*.yaml` |

若使用零依赖 CLI 包装（`npx -y @rag-platform/mcp` 或 `uvx rag-platform-mcp`），同样支持通过环境变量传入：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `RAG_MCP_BINARY` | 空 | 指定本地已构建的 `rag-mcp` 可执行文件路径（跳过自动下载） |
| `RAG_MCP_VERSION` | 包装版本 | 目标 Release 版本号（对应 `rag-mcp-v<ver>-<os>-<arch>`） |
| `RAG_MCP_DOWNLOAD_BASE_URL` | GitHub Release | 自定义下载镜像或私有制品库根地址 |
| `RAG_MCP_CACHE_DIR` | 用户缓存目录 | 下载并校验 `SHA256SUMS` 后的二进制缓存目录 |

MCP 客户端配置示例：

```json
{
  "command": "/path/to/rag-mcp",
  "env": {
    "RAG_API_URL": "http://localhost:8082/api/v1",
    "RAG_API_KEY": "rk_..."
  }
}
```

或使用 `npx` / `uvx` 包装（无需预先手工放置平台二进制）：

```json
{
  "command": "npx",
  "args": ["-y", "@rag-platform/mcp"],
  "env": {
    "RAG_API_URL": "http://localhost:8082/api/v1",
    "RAG_API_KEY": "rk_..."
  }
}
```

### 工具（Tools）

| 工具 | 能力 | 说明 |
| --- | --- | --- |
| `list_knowledge_bases` | 只读 | 列出 Key 可见的知识库 |
| `list_documents` | 只读 | 列出知识库下的文档，支持 `cursor`/`limit` 游标分页；单库 Key 或配默认库时 `knowledgeBaseId` 可省略 |
| `list_folders` | 只读 | 列出知识库下当前授权可见的文件夹树 |
| `list_tags` | 只读 | 列出知识库内定义的手工标签 |
| `get_document` | 只读 | 文档详情、当前版本、流水线状态与阶段 |
| `get_document_content` | 只读 | 解析后的内容块预览；仅在当前版本达到 `EVIDENCE_READY` 后可用 |
| `search` | 只读 | 单库混合检索，支持显式 `topK`（`1–50`）与 `contextTokenLimit`（`500–8000`），单库 Key 可省略 `knowledgeBaseId` |
| `search_federated` | 只读 | 跨库联邦检索（一次检索 1–20 个授权知识库；省略 `knowledgeBaseIds` 检索 Key 授权全部库），支持 `maxPerKnowledgeBase` 每库配额、`dedupeAcrossKnowledgeBases` 跨库去重、`tagIds` 与目录 ACL 隔离 |
| `ask` | 生成 | 创建/复用会话，流式读取答案与已校验引用；单库 Key 可省略 `knowledgeBaseId` |
| `get_document_status` | 只读 | 文档处理状态、版本与阶段 |
| `get_citation` | 只读 | 按 chunk id 回查来源内容，服务端再次校验文档权限 |
| `list_tables` | 只读 | 列出知识库内已物化的表格资产（sheet、列名与覆盖状态）；单库 Key 可省略 `knowledgeBaseId` |
| `table_schema` | 只读 | 查看指定表格资产的 Schema、SQL 列名（`sqlColumns`）与样本行；单库 Key 可省略 `knowledgeBaseId` |
| `table_query` | 只读 | 对已物化的 `tablehouse` Parquet 副本执行白名单过滤或受控只读 `SELECT` SQL；单库 Key 可省略 `knowledgeBaseId` |
| `upload_document` | 受控写入 | 上传内联 UTF-8 文档（`.md`/`.txt`/`.csv`/`.html`，默认上限 512 KiB）；需 `MCP_WRITE_TOOLS_ENABLED=true`、`mcp:write` + `knowledge_base:write`、`confirm=true` |
| `create_folder` | 受控写入 | 在知识库内创建文件夹；需 `confirm=true`（否则返回预览） |
| `move_documents` | 受控写入 | 移动 1–20 篇文档至目标目录或根目录（不重解析）；需 `confirm=true` |
| `create_tag` | 受控写入 | 在知识库内创建手工标签；需 `confirm=true` |
| `tag_documents` | 受控写入 | 为 1–20 篇文档打标签；需 `confirm=true` |
| `untag_documents` | 受控写入 | 为 1–20 篇文档移除标签；需 `confirm=true` |
| `set_folder_acl` | 受控写入 | 授予（`viewer`/`editor`）或移除指定用户的目录 ACL；需额外 `knowledge_base:manage_members` 与 `confirm=true` |

### 远程 Streamable HTTP / Legacy SSE 托管端点（B22-C）

除本地 `stdio` 外，API 进程内置托管远程 MCP 端点（通过 Nginx `/api/` 或 Helm Ingress 即可直接透传，客户端无需安装本地二进制）：

- **Streamable HTTP（推荐，MCP 2025-03-26/06-18）**：`POST / GET / DELETE <API_PUBLIC_URL>/api/v1/mcp`
- **Legacy HTTP+SSE（兼容 MCP 2024-11-05）**：`GET / POST <API_PUBLIC_URL>/api/v1/mcp/sse`

客户端配置示例（Cursor / Claude / Dify / n8n）：

```json
{
  "mcpServers": {
    "rag-platform": {
      "type": "streamable-http",
      "url": "http://localhost:8082/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer rk_..."
      }
    }
  }
}
```

安全边界与配置项：
- **强制显式 Bearer 鉴权**：仅接受 `Authorization: Bearer <rk_... 或会话令牌>`，**拒绝 Cookie 与开发头**，并校验浏览器 `Origin`。
- **会话归属固定与吊销即断**：有界会话表将 `Mcp-Session-Id` 与 SSE `sessionid` 绑定到创建租户与凭据（跨租户/换 Key 复用直接 `403`），每次调用均实时复核凭据（吊销后立刻 `401`）。
- **配置项**：`MCP_REMOTE_ENABLED`（默认 `true`）、`MCP_REMOTE_STATELESS`（多副本无粘性 HA 可设 `true`，默认 `false`）、`MCP_REMOTE_SESSION_TIMEOUT_SECONDS`（默认 `1800`）、`MCP_REMOTE_MAX_SESSIONS`（默认 `256`）、`MCP_REMOTE_MAX_SESSIONS_PER_TENANT`（默认 `32`）、`MCP_REMOTE_TOOL_TIMEOUT_SECONDS`（默认 `180`）、`MCP_WRITE_TOOLS_ENABLED`（默认 `false`）、`MCP_WRITE_MAX_UPLOAD_KB`（默认 `512`，上限 `4096`）。
- **受控写操作 5 层防线**：部署开关 `MCP_WRITE_TOOLS_ENABLED=true` + 独立能力位 `mcp:write`（老 Key 与默认创建绝不自动授予）+ 业务能力位（`knowledge_base:write` / `knowledge_base:manage_members`）+ `allowedMcpTools` 白名单 + 调用级 `confirm: true` 二次确认（未确认时仅返回影响预览不落库）；不暴露删除文档或删库工具。

说明：
- 当 Key 仅可见 1 个知识库或配置了 `RAG_DEFAULT_KNOWLEDGE_BASE_ID` 时，工具可省略 `knowledgeBaseId`；若 Key 可见多个知识库且既未传 `knowledgeBaseId` 也未配默认值，将直接报错（`multiple_knowledge_bases`）避免静默猜库。
- `search` 的 `topK`（`1..50`）与 `contextTokenLimit`（`500..8000`）超出范围会立即拒绝，并透传为 API retrieval `topK` / `contextTokenLimit`。

典型调用顺序：`list_knowledge_bases` → `list_documents` → `get_document` / `get_document_content` → `search` → `ask` → `get_citation`。

`get_document_content` 在文档尚未就绪时返回工具错误（API 的 409/404 经 MCP 原样传递），不会返回部分或过期内容。

`ask` 默认创建新会话；传入 `sessionId` 可复用已有会话。答案流在 `tail_timeout` 时会自动按 `/requests/{id}/events?after=` 续传。

### 资源（Resources）

- `resources/list` 实时按当前 API Key 查询可访问的知识库与首页文档列表，并返回静态根资源与模板。
- 支持 3 类 `ResourceTemplate`：
  - `rag://knowledge-bases/{kbId}`（知识库元信息 JSON）
  - `rag://knowledge-bases/{kbId}/documents/{docId}`（文档元信息与流水线状态 JSON；会校验文档归属 `{kbId}`）
  - `rag://documents/{docId}/content`（`EVIDENCE_READY` 文档的规范化文本预览）
- 每次 `resources/read` 都重新请求后端并走 API Key + `AuthorizationScope` 校验；越权或跨租户请求返回 MCP 错误，不返回空内容伪装成功。

### 提示词（Prompts）

- `grounded_answer`：强制先检索、仅依据引用编号作答、证据不足显式拒答（参数：`question` 必填、`knowledgeBaseId` 可选）。
- `evidence_review`：对比回答句子与已核验引用块，逐条标出无依据或过度外推内容（参数：`question`、`answer`、`citations`）。
- 模板源码统一由 YAML 管理（`config/prompt_templates/mcp_grounded_answer.yaml` 与 `mcp_evidence_review.yaml`），经 `config/embed.go` 随 `rag-mcp` 二进制内嵌，也可用 `RAG_MCP_PROMPT_DIR` 覆盖，并在 API 启动时由 `internal/prompts` 校验必填模板。

### 遥测、限流与运维观测

- `cmd/mcp` 在请求中附带 `X-MCP-Tool` 与 `X-MCP-Client`。服务端**严格仅用于统计与审计记录**，不参与鉴权与授权决策；伪造请求头仍按 API Key Scope 拒绝（`403`）。
- 已通过 `api_key` 认证且携带 `X-MCP-Tool` 的请求写入带 RLS 隔离的 `mcp_tool_invocations` 表（随 `AUDIT_RETENTION_DAYS` 定时清理），并在 Prometheus 暴露 `mcp_tool_calls_total`、`mcp_tool_duration_ms` 及 Alertmanager 规则（`RagMcpToolErrorRate`、`RagMcpAuthDenialRate`、`RagMcpToolTimeoutRate`）。
- Web 工作台 **运维 → MCP 连接** 与 API `GET /api/v1/ops/mcp/connections`、`GET /api/v1/ops/mcp/invocations` 提供按 Key 聚合的调用量、成功率、P95 延迟、403/429/超时分布与调用明细；撤销 Key 后立刻返回 `401` 且停止递增调用次数。

## 3. SDK

### TypeScript

```bash
cd sdk/typescript
npm install
RAG_API_URL=http://localhost:8082/api/v1 \
RAG_API_KEY=rk_... RAG_KNOWLEDGE_BASE_ID=kb-dev \
npm run example
```

`src/generated.ts` 由 `openapi-typescript` 从 `api/openapi/openapi.yaml` 生成；`npm run codegen:check` 在 CI 校验漂移。

### Python

```bash
cd sdk/python
python3 -m venv .venv && . .venv/bin/activate
pip install -e .
RAG_API_URL=http://localhost:8082/api/v1 \
RAG_API_KEY=rk_... RAG_KNOWLEDGE_BASE_ID=kb-dev \
python examples/search_ask_cite.py
```

`tests/test_openapi_paths.py` 校验 SDK 使用的路径/方法仍存在于 OpenAPI，作为 Python 侧漂移检查。

## 4. 验收

quickstart 栈运行后：

```bash
./scripts/b16_acceptance.sh
```

它会：

1. 校验 `/readyz` 与开发身份；
2. 创建一个临时知识库（绑定当前运行中的 embedding 模型）和只绑定它的 API Key；
3. 上传 `examples/demo/retrieval-handbook.md` 并等待 `EVIDENCE_READY`；
4. 用真实 MCP 客户端完成 `search → ask → get_citation`；
5. 用同一个 Key 查询一个不在范围内的知识库，要求返回工具错误；
6. 运行 TS/Python SDK 单测；
7. 删除临时知识库并撤销 API Key。

需要同时跑 SDK 示例时加 `B16_RUN_EXAMPLES=1`。

B22-B 完整连接增强验收（含 Resources/Prompts、单库默认、显式 `topK`/`contextTokenLimit`、伪造 `X-MCP-Tool` 越权 `403`、按 Key 限流 `429 + Retry-After`、撤销停止计数、`/ops/mcp/*` 与 `npx`/`uvx` 包装实机握手）：

```bash
./scripts/b22b_acceptance.sh
# 或 make b22b-acceptance
```

B43 MCP 工具白名单验收（仅放行部分工具、`cmd/mcp` `tools/list` 收敛与禁用拒绝、伪造 `X-MCP-Tool` / 直接 API 调用 `403`、`audit_logs` 与 `/ops/mcp/connections` 验证、旧 Key 向后兼容）：

```bash
./scripts/b43_acceptance.sh
# 或 make b43-acceptance
```

B22-C 远程传输、跨库联邦检索与受控写工具实栈验收（隔离 PostgreSQL + `TENANT_RLS_MODE=enforce`，覆盖 Streamable HTTP/SSE 握手、跨租户 Session 劫持 `403`、吊销 Key 即时 `401`、跨库联邦检索与越权 `403`、受控写工具 5 层防线 + `confirm=false` 预览 / `confirm=true` 落库与审计）：

```bash
./scripts/b22c_acceptance.sh
# 或 make b22c-acceptance
```

## 5. 边界

- 受控写操作默认关闭且不暴露破坏性删除工具（删除文档/删库仍须通过 Web 工作台或受控 REST 接口并受 B32 法律保留约束）。
- 跨库联邦检索单次最多检索 20 个授权知识库、最多跨越 4 个不同 embedding 向量空间。
- SDK 是薄封装，不隐藏服务端的错误码、ACL 版本和引用校验。
- 生产部署仍需按 API Key 最小权限原则发 Key；不要把租户管理员会话交给 MCP 客户端。