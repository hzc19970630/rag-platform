# 测试

测试分三层：Go 单元/集成测试、前端单元测试、Playwright 浏览器 E2E。E2E 只验证主链路与可访问性，不替代人工验收。

## 1. 前端单元测试

```bash
cd web
npm ci
npm test
```

Vitest + jsdom，覆盖 API 客户端、答案流解析、权限 Hook、聊天引用渲染、管理台配额表单等。`vite.config.ts` 的 `test.include` 只收集 `src/` 下的测试，避免把 Playwright 用例当成单测执行。

## 2. Playwright E2E

E2E 依赖完整 quickstart 栈：PostgreSQL、Valkey（Redis 兼容）、MinIO、docreader、tablehouse、API、worker、web。默认使用本地确定性模型和开发身份，不访问外部模型。

```bash
# 终端 1：启动 quickstart 栈
./scripts/quickstart.sh

# 终端 2：首次运行前安装浏览器
cd web
npx playwright install chromium

npm run e2e          # 无头运行
npm run e2e:headed   # 观察浏览器操作
npm run e2e:report   # 打开最近一次 HTML 报告
```

浏览器下载受限时，可用 `E2E_CHANNEL=chrome npm run e2e` 复用本机已安装的 Chrome（或 `msedge`），无需下载 Playwright Chromium；CI 不设置该变量。

`npm run e2e` 前会执行 `e2e/global-setup.ts`：检查 `/readyz`、`/auth/config` 的 `devAuthEnabled`、开发身份 `/me` 和 web 首页。任一不满足会直接报错并提示启动 quickstart 栈。

### 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `E2E_BASE_URL` | `http://localhost:5173` | 浏览器访问的前端地址 |
| `E2E_API_URL` | `http://localhost:8082/api/v1` | 测试辅助请求使用的 API 地址 |
| `E2E_CHANNEL` | 未设置 | 设为 `chrome` 或 `msedge` 复用本机浏览器，跳过 Chromium 下载 |

`API_PORT` 或 `API_PUBLIC_URL` 改动后，需要同步设置 `E2E_API_URL`（以及前端构建时的 `VITE_API_BASE_URL`）。

### 覆盖范围

| 文件 | 内容 |
| --- | --- |
| `e2e/auth.spec.ts` | 开发身份登录进入工作台 |
| `e2e/retrieval-flow.spec.ts` | 创建知识库 → UI 上传 → 轮询 `EVIDENCE_READY` → 检索契约 → 问答 SSE/引用 → 引用打开文档 → 删除文档 |
| `e2e/admin.spec.ts` | B4 管理台回归：概览、配额、成员、组织架构、访问复核、法律保留、合规加固、审计与模型服务入口 |
| `e2e/accessibility.spec.ts` | axe WCAG 2.1 A/AA；`Ctrl/Cmd+K` 打开全局搜索、`Esc` 关闭 |
| `e2e/responsive.spec.ts` | 375/768/1280 断点无横向溢出；移动端导航入口 |
| `e2e/embedding-migration.spec.ts` | D3 知识库模型迁移面板：当前空间、目标模型选择、375/1280 布局 |
| `e2e/quality-feedback.spec.ts` | B14/D5 问答反馈 → 引用点击 → 运维检索质量指标 |
| `e2e/presets.spec.ts` | B23 预置包查看/克隆/编辑/删除，并用自定义包建库校验默认值 |

主链路用唯一知识库名隔离数据，测试结束通过 API 删除知识库；文档删除在 UI 中完成并校验行消失。上传、问答和引用是真实后端调用，不使用接口 mock（登录页可访问性用例只 mock `/me` 以展示未登录状态）。

### 稳定性约定

- 主链路超时 240 秒，解析轮询 150 秒，评测模型为本地确定性实现。
- 失败时保留 trace 与截图；CI 重试 1 次，本地不重试。
- 用例串行执行（`workers: 1`），避免共享本地栈的模型与索引资源竞争。
- 已知失败先复现再放宽超时，不要用固定 sleep 替代状态轮询。

## 3. 非开发身份真鉴权 E2E（`DEV_AUTH_ENABLED=false`）

除 quickstart 开发身份回归外，仓库提供独立的非开发身份真鉴权 E2E 套件（`web/playwright.real-auth.config.ts` + `web/e2e-real-auth/`），使用 `deploy/docker-compose/e2e-real-auth.compose.yml` 叠加层将 API 切换为 `DEV_AUTH_ENABLED=false`、`LOCAL_ADMIN_LOGIN_ENABLED=true`，并通过 `web-prod`（`web/Dockerfile.prod` + `web/nginx.conf`）同源代理 `/api/v1`，同步验证生产前端构建、Nginx CSP 响应头与无缓冲 SSE 转发。

```bash
# 1. 启动基础栈后，通过 adminctl 初始化两个租户的本地应急管理员
printf '%s\n' "E2eAdminA_Init#2026!" | docker compose --env-file .env \
  -f deploy/docker-compose/docker-compose.yml \
  -f deploy/docker-compose/quickstart.compose.yml \
  run -T --rm --no-deps --entrypoint /usr/local/bin/adminctl migrate bootstrap \
  --tenant-id e2e-tenant-a --tenant-name "E2E Tenant A" \
  --email admin-a@e2e.test --password-stdin --json

printf '%s\n' "E2eAdminB_Init#2026!" | docker compose --env-file .env \
  -f deploy/docker-compose/docker-compose.yml \
  -f deploy/docker-compose/quickstart.compose.yml \
  run -T --rm --no-deps --entrypoint /usr/local/bin/adminctl migrate bootstrap \
  --tenant-id e2e-tenant-b --tenant-name "E2E Tenant B" \
  --email admin-b@e2e.test --password-stdin --json

# 2. 叠加非开发身份配置并构建启动 web-prod（监听 http://127.0.0.1:5174）
docker compose --env-file .env \
  -f deploy/docker-compose/docker-compose.yml \
  -f deploy/docker-compose/quickstart.compose.yml \
  -f deploy/docker-compose/e2e-real-auth.compose.yml \
  up -d --force-recreate --no-deps --wait api

docker compose --env-file .env \
  -f deploy/docker-compose/docker-compose.yml \
  -f deploy/docker-compose/quickstart.compose.yml \
  -f deploy/docker-compose/e2e-real-auth.compose.yml \
  up -d --build --force-recreate --no-deps --wait web-prod

# 3. 运行非开发身份真鉴权 Playwright E2E
cd web
npm run e2e:real-auth
```

`e2e-real-auth/global-setup.ts` 会在用例运行前强校验：

- `GET /api/v1/auth/config` 返回 `devAuthEnabled === false` 且 `localAdminEnabled === true`；
- 未携带会话（以及携带 `X-Dev-User-ID` / `X-Dev-Tenant-ID` 头）访问 `GET /api/v1/me` 返回 HTTP `401`；
- `web-prod` `/healthz` 就绪且首页响应包含 `Content-Security-Policy`。

### 真鉴权 E2E 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `E2E_REAL_AUTH_BASE_URL` | `http://127.0.0.1:5174` | `web-prod` Nginx 同源访问地址 |
| `E2E_ADMIN_A_EMAIL` | `admin-a@e2e.test` | 租户 A 本地管理员邮箱 |
| `E2E_ADMIN_A_INITIAL_PASSWORD` | `E2eAdminA_Init#2026!` | 租户 A 初始密码（`must_change_password=true`） |
| `E2E_ADMIN_A_NEW_PASSWORD` | `E2eAdminA_Rot#2026!` | 租户 A 首次登录轮换后的新密码 |
| `E2E_ADMIN_B_EMAIL` | `admin-b@e2e.test` | 租户 B 本地管理员邮箱（跨租户隔离校验） |
| `E2E_ADMIN_B_PASSWORD` | `E2eAdminB_Init#2026!` | 租户 B 初始或当前密码 |
| `E2E_ADMIN_B_NEW_PASSWORD` | `E2eAdminB_Rot#2026!` | 租户 B 轮换后的新密码（用于 `adminctl bootstrap` 首次改密） |

### 真鉴权 E2E 覆盖范围

| 文件 | 内容 |
| --- | --- |
| `e2e-real-auth/real-auth-login-refresh.spec.ts` | 未登录跳转 `/login`（无开发登录按钮）→ 初始密码登录进入强制改密视图 → 错误旧密码原地提示且零 `/auth/refresh` 请求 → `mustChangePassword` 状态下正常登出（204）→ 完成真密码轮换 → 真实 `/auth/refresh` 轮换 `rag_session` Cookie 并重试业务请求 → 会话吊销/失效后 `/auth/refresh` 返回 401 并跳转 `/login` |
| `e2e-real-auth/sse-reconnect.spec.ts` | 真会话上传文档并提问 → 仅截断初始 `POST /sessions/:id/messages` SSE 流为首个非终态帧 → 浏览器自动重连真实 `GET /requests/:requestId/events?stream=1&after=...`（200）→ 完整渲染带引用回答且零重复气泡 |
| `e2e-real-auth/acl-denial.spec.ts` | 跨租户 ACL/RLS 拒绝（租户 B 会话访问租户 A 知识库 URL 与 API 均返回 403/404、零数据泄露）；最小权限只读 API Key（`knowledge_base:read` + 单库作用域）访问 `/admin` 触发 `RequireCapability` 无权限提示、直调写接口返回 403、越权知识库返回 403/404 |
| `e2e-real-auth/compliance-tabs.spec.ts` | 真会话遍历组织架构、访问复核、法律保留与合规加固 4 个管理台页签（零前端异常、零 5xx），验证 `mfa-security-card` 真实 `/auth/mfa/status` 状态及 DLP 脱敏演练与模型出站白名单校验 |

## 4. CI

`.github/workflows/ci.yml` 的 `e2e` job 会：

1. 安装 web 依赖与 Chromium；
2. 执行 `npm run e2e:typecheck`（同时类型检查 `e2e/`、`e2e-real-auth/` 及两份 Playwright 配置）；
3. 用 `quickstart.compose.yml` 启动完整栈并执行 `npm run e2e` 与 `./scripts/b16_acceptance.sh`；
4. 通过 `adminctl bootstrap` 初始化两个测试租户，叠加 `e2e-real-auth.compose.yml` 重建 `api` 并构建启动 `web-prod`（`DEV_AUTH_ENABLED=false`），执行 `npm run e2e:real-auth`；
5. 上传 `web/playwright-report`、`web/test-results`（同时包含 quickstart 与 `real-auth/` 子目录的报告、trace 与截图），并在失败时倾倒 api/worker/web/web-prod 日志、始终清理栈。

`verify` job 也会执行 `npm run e2e:typecheck` 与 `b7a_corpus_benchmark.py --mode local-docreader` 真实离线解析基准回归，防止配置、用例类型与解析指标漂移。

## 5. 限制

- 默认 `npm run e2e`（quickstart 套件）使用 `DEV_AUTH_ENABLED=true`；真实会话 Cookie、强制改密、刷新轮换、跨租户隔离、生产 Nginx/CSP 与 SSE 重连由 `npm run e2e:real-auth`（`DEV_AUTH_ENABLED=false` + `web-prod`）覆盖。
- 本地模型只验证链路，不验证真实模型质量；检索质量回归使用 `tests/eval` 与 B14 的评测视图。
- 浏览器只覆盖 Chromium；Firefox/WebKit 需要额外安装并增加 CI 时间。
- 可访问性检查是自动化基线，键盘全流程和读屏体验仍需人工抽查。
