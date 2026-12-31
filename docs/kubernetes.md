# Kubernetes 与 Helm 部署（B2）

本指南说明如何使用官方 Helm Chart（`deploy/helm/rag-platform`）在标准 Kubernetes 集群（`>= 1.28`）上完成生产高可用部署、安全隔离、滚动升级与回滚。单机或 Docker Compose 拓扑见 [operations.md](operations.md) 与 [releases.md](releases.md)。

## 1. 架构与安全基线

Chart 按无状态与最小权限边界部署以下组件：

| 组件 | 端口 | 探针 | 安全上下文与密文隔离 |
| --- | --- | --- | --- |
| `api` | `8080`（HTTP/SSE）、`9091`（`/metrics`） | `startup`/`liveness`: `/healthz`；`readiness`: `/readyz` | UID `10001`、只读根文件系统、drop `ALL`、`preStop` 优雅摘流；`METRICS_ADDR=$(POD_IP):9091` |
| `worker` | `8081`（探针）、`9091`（`/metrics`） | `startup`/`liveness`: `/healthz`；`readiness`: `/readyz` | UID `10001`、只读根文件系统、drop `ALL`、`WORKER_HEALTH_ADDR=$(POD_IP):8081` |
| `docreader` | `50051`（gRPC）、`8080`（探针） | `startup`/`liveness`: `/healthz`；`readiness`: `/readyz` | UID `10001`、只读根文件系统、内存 `emptyDir` `/spool`；**零 Secret 注入、NetworkPolicy `egress: []` 零出站** |
| `tablehouse` | `8088`（HTTP） | `startup`/`liveness`: `/healthz`；`readiness`: `/readyz` | UID `10002`、只读根文件系统；仅注入 `S3_ACCESS_KEY`/`S3_SECRET_KEY`（开启 AWS Workload Identity 时省略）与 `TABLEHOUSE_AUTH_TOKEN`（无 DB/LLM 凭据） |
| `web`（可选） | `8080`（Nginx SPA + `/api/` SSE 代理） | `liveness`/`readiness`: `/healthz` | `nginx-unprivileged` UID `101`、只读根文件系统、仅允许出站到 `api:8080` |

关键生产护栏（`helm template` / `helm install` 渲染期 fail-fast）：

- `app.env=production` 必须提供 `secrets.existingSecret`，禁止在 `values.yaml` 中写入明文凭据。
- `app.env=production` 必须启用 `app.tenantRlsMode=enforce`（三角色 `rag_app` / `rag_maintenance` / `rag_platform` 隔离）。
- `app.env=production` 禁止开启 `bundledDependencies.enabled=true`，须对接外置高可用 PostgreSQL（ParadeDB 主备/Patroni）、Valkey Sentinel 与对象存储（S3/MinIO EC:2）。

## 2. 生产一键部署（外置 HA 依赖）

### 2.1 创建 Kubernetes Secret（或通过 External Secrets Operator 同步）

```bash
kubectl create namespace rag-platform

# 注：APP_ENV=production 强制要求 JWT_SIGNING_KEYS（"kid:secret,..."，每个密钥 >=32 字节；
# 生产拒绝单键 JWT_SIGNING_KEY）以及 app.tablehouse.enabled=true 时的 TABLEHOUSE_AUTH_TOKEN。
kubectl create secret generic rag-platform-secrets -n rag-platform \
  --from-literal=DATABASE_URL='postgres://rag_app:<app-pw>@pg-primary:5432,pg-standby:5432/rag_platform?sslmode=require&target_session_attrs=read-write' \
  --from-literal=MAINTENANCE_DATABASE_URL='postgres://rag_maintenance:<maint-pw>@pg-primary:5432,pg-standby:5432/rag_platform?sslmode=require&target_session_attrs=read-write' \
  --from-literal=ADMIN_DATABASE_URL='postgres://rag_platform:<admin-pw>@pg-primary:5432,pg-standby:5432/rag_platform?sslmode=require&target_session_attrs=read-write' \
  --from-literal=S3_ACCESS_KEY='<s3-access-key>' \
  --from-literal=S3_SECRET_KEY='<s3-secret-key>' \
  --from-literal=CONNECTOR_ENCRYPTION_KEYS='v1:<32-byte-base64-key>' \
  --from-literal=CONNECTOR_ENCRYPTION_ACTIVE_KID='v1' \
  --from-literal=JWT_SIGNING_KEYS='prod-v1:<64-char-random-secret>' \
  --from-literal=JWT_ACTIVE_KID='prod-v1' \
  --from-literal=API_KEY_PEPPER='<64-char-random-secret>' \
  --from-literal=TABLEHOUSE_AUTH_TOKEN='<64-char-random-secret>' \
  --from-literal=OIDC_CLIENT_SECRET='<oidc-client-secret>' \
  --from-literal=CHAT_API_KEY='<llm-api-key>' \
  --from-literal=EMBEDDING_API_KEY='<embedding-api-key>'
```

### 2.2 安装生产 HA Release

参考 `deploy/helm/rag-platform/values-prod.yaml`（纯内网离线场景参考 `deploy/helm/rag-platform/values-airgap.yaml`，内置 `OCR_OFFLINE_MODE=only` 与私有镜像仓库前缀）：

```bash
helm upgrade --install rag-platform deploy/helm/rag-platform \
  -n rag-platform \
  -f deploy/helm/rag-platform/values-prod.yaml \
  --wait --timeout 10m
```

推荐在生产环境中按 `images.<component>.digest=sha256:...` 固定每个发布镜像的摘要，并与 `release-manifest.txt` 保持一致（见 [releases.md](releases.md)）。若启用内建前端（`web.enabled=true`），可直接使用官方发布的多架构镜像 `ghcr.io/hzc19970630/rag-platform/web:<version>` 并通过 `images.web.digest=sha256:...` 固定摘要（也支持按需从 `web/Dockerfile.prod` 自行构建），或保持 `web.enabled=false` 继续通过外部 Nginx/CDN 托管 `rag-platform-web-<version>.tar.gz`。

### 2.3 验证部署状态

```bash
kubectl get deploy,pods,pdb,hpa,networkpolicy,ingress -n rag-platform
kubectl logs -n rag-platform -l app.kubernetes.io/component=api --tail=50
```

## 3. 生命周期钩子、升级与回滚

- **迁移与种子钩子**：外置数据库模式下，`migrate` Job 作为 `pre-install,pre-upgrade`（`hook-weight: "-10"`）优先执行，`seed` Job 作为 `pre-install,pre-upgrade`（`hook-weight: "0"`）幂等执行；如需从历史单列向量回填 `chunk_embeddings`，开启 `--set hooks.backfillEmbeddings.enabled=true`（`pre-upgrade`，`hook-weight: "-5"`）。
- **零中断滚动升级**：`api` 与 `worker` 配置 `maxUnavailable: 0, maxSurge: 1`、`preStop` 摘流等待、`terminationGracePeriodSeconds: 60` 与 ConfigMap `checksum/config` 自动滚动触发；`Ingress` 与可选 `web` Nginx 均默认关闭响应缓冲（`proxy_buffering off`）并设置 `600s` 超时以保障 SSE 流式回答与 256MB 分片上传。

升级与回滚命令：

```bash
# 升级到新版本（自动运行 pre-upgrade migrate Hook 并滚动更新）
helm upgrade rag-platform deploy/helm/rag-platform \
  -n rag-platform \
  -f deploy/helm/rag-platform/values-prod.yaml \
  --set images.api.tag=v0.10.0 \
  --set images.docreader.tag=v0.10.0 \
  --set images.tablehouse.tag=v0.10.0 \
  --set images.web.tag=v0.10.0 \
  --wait --timeout 10m

# 查看发布历史并回滚（兼容 expand 型迁移时直接切回上一修订）
helm history rag-platform -n rag-platform
helm rollback rag-platform <REVISION> -n rag-platform --wait --timeout 10m
```

不兼容迁移的数据库恢复边界与演练流程以 [releases.md](releases.md) 第 6 节为准。

## 4. 网络隔离与可观测性

- **NetworkPolicy**：默认开启 `networkPolicy.enabled=true`。`docreader` 强制 `egress: []`（即使 `allowExternalEgress=true` 也不放行出站），确保解析不受信任文件与离线 CPU OCR 时无法访问内网数据库或公网；生产环境建议同步收紧 `networkPolicy.ingressControllerNamespaceSelector`、`monitoringNamespaceSelector` 与 `tablehouseExternalEgressCidrs`。
- **Prometheus / Grafana**：开启 `monitoring.serviceMonitor.enabled=true` 与 `monitoring.prometheusRule.enabled=true` 后，自动采集 `api`/`worker` 的 `$(POD_IP):9091/metrics` 并加载核心告警规则（5xx、队列停滞、B41 预算上限与模型降级）。

## 5. 静态门禁与实集群验收

```bash
# 1) Helm lint --strict + kubeconform -strict + 安全不变量校验（已接入 CI verify）
make helm-lint

# 2) 标准 K8s 实集群端到端验收（本地默认起隔离 k3s 集群，完成 install -> 业务冒烟 -> upgrade -> rollback 后销毁）
make b2-acceptance

# 对接已有外部标准 K8s 集群验收：
B2_USE_EXISTING_CLUSTER=1 B2_KUBECONFIG=/path/to/kubeconfig make b2-acceptance
```
