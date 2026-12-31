# 许可证盘点（非法务意见）

本文件是**依赖盘点**，用于法务审查和商业分发清单，不是法务结论。正式分发前仍需要法务书面结论，或由产品/架构负责人明确记录“自用豁免”的范围和有效期。

盘点范围：随交付物分发的容器镜像、编译产物、Python 服务（`docreader`、`tablehouse`）与前端构建/静态资源。版本以仓库当前锁定值为准；升级镜像或依赖后必须重新盘点。

**盘点日期：2026-12-30（对应 `v0.17.0`）。** 本次运行环境直接核对：PostgreSQL `17.9`（ParadeDB `v0.22.6-pg17`）、Valkey `8.1.13`（`valkey/valkey:8.1-alpine`，已从 RSALv2/SSPLv1 的 Redis 7.4 迁移至 BSD-3-Clause 的 Valkey）、MinIO `RELEASE.2026-08-04T00-00-00Z`（`pgsty/minio`，镜像内 `/licenses/LICENSE` 已实测核验为 `GNU AGPLv3`）、`docreader`（`tesseract 5.5.0` 与 WPS/PDF Python 依赖）与 `tablehouse`（`duckdb 1.1.3`/`pyarrow 26.0.1` 等）；可选本地叠加组件同步核对：Grafana `12.0.0`（`observability.compose.yml`，AGPL-3.0）、Prometheus `v3.5.0` / Alertmanager `v0.28.1`（Apache-2.0）、`osixia/openldap:1.5.0`（`ldap.compose.yml`，仅限本地 LDAP 验收 fixture）、Keycloak `26.0`（仅限本地 OIDC fixture）以及前端构建/测试期 MPL-2.0 依赖。

## 1. 高关注组件与交付镜像基线

| 组件 | 当前版本/引用 | 许可证 | 分发/使用风险 | 可选方案 / 商业替换指引 |
| --- | --- | --- | --- | --- |
| ParadeDB | `paradedb/paradedb:v0.22.6-pg17@sha256:58bf87d2a6f1e72f56590b0f0ae1467e82c3f99ca203dde646672c8ac13148b2`（OCI 标签 `org.opencontainers.image.source=https://github.com/paradedb/paradedb`，镜像内 PostgreSQL `17.9 (Debian 17.9-1.pgdg13+1)`） | AGPL-3.0 | 作为数据库镜像随私有化交付；AGPL 的网络使用与源码提供义务需法务判断，修改镜像或扩展时更明显 | ① 向 ParadeDB 购买商业许可；② 内部自用或按 AGPL-3.0 完成合规评审与源码随附；③ 改用原生 PostgreSQL + 非 AGPL 全文检索实现（属于存储与索引方案替换，需单独迁移验证） |
| MinIO（`pgsty/minio` 构建） | `pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372`（OCI 标签 `maintainer=pgsty <https://github.com/pgsty/minio>`、`description=MinIO community fork, build by pgsty`、`name=ubi9/ubi-micro`、`commit-id=d88f46ccee345a9c2fabe2d221d9a9e56bc11aec`；容器内 `/licenses/LICENSE` 已实测核验为 `GNU AGPLv3` 与 1.88MB `/licenses/CREDITS`） | AGPL-3.0（+ UBI9 Micro 基础层条款） | 对象存储随交付物部署会触发 AGPL-3.0 评估；已核实其基础层为 Red Hat UBI 9 Micro 且主许可明确为 AGPLv3 | **商业交付可直接去 MinIO 化**：应用侧仅通过标准 S3 协议（`minio-go/v7` Apache-2.0 + `pyarrow` Apache-2.0）访问对象存储，且 Helm 生产配置 `deploy/helm/rag-platform/values-prod.yaml` 默认 `bundledDependencies.enabled=false`；商业或强监管交付优先外接 ① 阿里云 OSS / 华为云 OBS / AWS S3 / 现网 Ceph RGW 或共享盘前置 VersityGW（Apache-2.0），无现网存储时按 [对象存储迁移指南](object-storage-migration.md) 平替为 **SeaweedFS（Apache-2.0）**；若仍打包分发则须购买商业许可或按 AGPL 提供源码 |
| Valkey | `valkey/valkey:8.1-alpine@sha256:082126f460d612af52b7266ca1b20e870a2f03487c680fabd1d6c053f6d2d6b1`；镜像内版本 **8.1.13** | BSD-3-Clause | 低（已替代 RSALv2/SSPLv1 的 Redis 7.4，CI 由 `scripts/check_image_pins.sh` 禁止回退 `redis:` 镜像） | 保留（协议与 `go-redis`/`Asynq` 完全兼容） |
| Grafana（本地可观测性叠加层） | `grafana/grafana:12.0.0@sha256:263cbefd5d9b179893c47c415daab4da5c1f3d6770154741eca4f45c81119884`（`deploy/docker-compose/observability.compose.yml`；同叠加层另含 Apache-2.0 的 `prom/prometheus:v3.5.0` 与 `prom/alertmanager:v0.28.1`） | AGPL-3.0 | 仅用于本地/POC 监控叠加层；若随商业交付打包分发或修改对外服务将触发 AGPL-3.0 评估 | 生产与 Helm Chart（`ServiceMonitor`/`PrometheusRule`）默认不部署 Grafana，直接对接客户现网监控体系；商业分发切勿将本地 `observability.compose.yml` 视为生产交付包 |
| OpenLDAP（`osixia/openldap`，本地 LDAP fixture） | `osixia/openldap:1.5.0@sha256:18742e9c449c9c1afe129d3f2f3ee15fb34cc43e5f940a20f3399728f41d7c28`（`deploy/docker-compose/ldap.compose.yml`） | MIT（镜像脚本）+ OpenLDAP Public License（`slapd`） | 仅限本地 LDAP 验收测试使用；上游 `osixia/docker-openldap` 镜像长期未维护，严禁用于生产或随商业交付打包 | 生产环境直接对接客户现网 AD / OpenLDAP / FreeIPA 目录服务 |
| Tesseract OCR（内嵌于 `docreader`） | `tesseract-ocr` `5.5.0`（含 `eng` / `chi-sim` 离线训练数据） | Apache-2.0 | 低（B42 纯内网离线 CPU OCR 默认引擎，静态打包于 `docreader` 镜像内，无外网模型下载） | 保留；若在镜像构建时开启可选参数 `INSTALL_RAPIDOCR=1` 打包 `rapidocr-onnxruntime==1.4.4`，交付前须把该镜像对应 SBOM 纳入版本盘点 |
| Nginx Unprivileged（`web` 容器镜像） | `nginxinc/nginx-unprivileged:1.27-alpine@sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0`（`web/Dockerfile.prod`，监听 `8080`） | BSD-2-Clause（Nginx）+ Alpine 基础包 | 低（每次 Release 均作为多架构镜像 `ghcr.io/hzc19970630/rag-platform/web:<version>` 与静态包 `rag-platform-web-<version>.tar.gz` 同步发布；Helm `values-prod.yaml` 与 `values-airgap.yaml` 默认 `web.enabled=false` 供按需选用） | 保留；`.github/workflows/release.yml` 已自动执行双架构 Trivy 漏洞扫描、按架构 CycloneDX SBOM 与 cosign 签名 |
| Keycloak | `keycloak/keycloak:26.0@sha256:09a381c715ab0b111835b70f2905955274843a219c6f27efb348e4d9f4086858` | Apache-2.0 | 低（开发/POC 测试 fixture，生产一般对接客户现有企业 IdP） | 保留 |
| PostgreSQL / pgvector | ParadeDB 镜像内置 PostgreSQL `17.9` 与 `pgvector` | PostgreSQL License（宽松） | 低 | 保留 |
| Tengine + Tongsuo（可选国密 TLS 网关） | `ghcr.io/alibaba/tengine:3.2.0@sha256:8b0cd268ed04205ea6da4e98a7779acf0a386a323f2c47eb99c7938fb980f325`（按需选用，用于 `deploy/tls/gm/gm-tls.compose.example.yml` 终止 GM/T 0024 TLCP 双证书） | Apache-2.0（Tongsuo）/ BSD-2-Clause（Tengine） | 低（可选边缘网关模板，不打包进应用镜像；已固定 `@sha256:` digest，生产须使用持牌 CA 签发的国密双证书） | 保留，或直接由客户现网商密负载均衡/硬件网关终止 GM/T 0024 |
| 运行时基础镜像 | `alpine:3.22`（`api`/`mcp`）、`python:3.12-slim`（`docreader`/`tablehouse`）、`nginxinc/nginx-unprivileged:1.27-alpine`（`web`）；构建期另用 `golang:1.26-alpine`、`node:24-alpine` | Alpine/Debian 系统包与各语言运行库（见镜像 SBOM） | 中低（随 Release 镜像分发并受 `release.yml` Trivy `HIGH/CRITICAL` 扫描约束） | 保留，以每次 Release 的 CycloneDX SBOM 为准 |

## 2. 应用依赖（直接依赖抽样）

> 以下许可证均核对自项目锁文件/manifest 或容器内 `importlib.metadata` / Debian `copyright` 实际安装元数据；完整传递依赖以锁定文件与每次 Release 的 CycloneDX SBOM 为准。

| 生态 | 组件 | 许可证 |
| --- | --- | --- |
| Go（`go.mod`） | Gin、GORM、Asynq、go-redis、minio-go/v7、OpenTelemetry、Casbin、`github.com/emmansun/gmsm`（v0.45.7，SM2/SM3/SM4） | MIT / MIT / MIT / BSD-2-Clause / Apache-2.0 / Apache-2.0 / Apache-2.0 / MIT |
| Python `docreader` | `grpcio==1.84.0`、`grpcio-tools==1.84.0`、`protobuf==7.37.1`、`pypdf==7.2.0` | Apache-2.0 / Apache-2.0 / BSD-3-Clause / BSD-3-Clause |
| Python `docreader`（B7a / B42） | `pypdfium2==5.15.2`、`pillow==13.0.0`、`olefile==0.47`、`xlrd==2.0.2`、`tesseract-ocr 5.5.0` | BSD-3-Clause & Apache-2.0 / MIT-CMU / BSD / BSD / Apache-2.0 |
| Python `tablehouse`（B39） | `fastapi==0.168.4`、`starlette==1.11.2`、`uvicorn==0.34.0`、`pyarrow==26.0.1`、`duckdb==1.1.3` | MIT / BSD-3-Clause / BSD-3-Clause / Apache-2.0 / MIT |
| 前端运行时（`web/package.json`） | React、Ant Design、TanStack Query、TanStack Virtual、Zustand、i18next | MIT |
| 前端构建/测试期依赖（`web/package-lock.json`） | Vite、`openapi-typescript`（MIT）；**`@axe-core/playwright` `4.14.0`、`axe-core` `4.14.0`**（Playwright 无障碍测试 `devDependencies`）、**`lightningcss` `1.33.0`**（Vite 8 构建期 CSS 编译传递依赖，含各平台原生二进制包） | MIT / **MPL-2.0**（文件级弱著佐权；仅在构建与测试期运行，不打入发布的 `dist/` 静态产物） |

完整清单以锁定文件为准：

```bash
# Go 模块（含间接依赖）
go list -m all
# 前端与 TypeScript SDK（含传递依赖）
cd web && npm ls --all
cd sdk/typescript && npm ls --all
# Python 服务与 SDK
cat services/docreader/requirements.txt services/tablehouse/requirements.txt sdk/python/pyproject.toml
# 容器镜像 digest
grep -rn "image:" deploy/docker-compose/ deploy/helm/rag-platform/values.yaml Dockerfile Dockerfile.mcp services/*/Dockerfile web/Dockerfile*
```

## 3. 运行版本与可追溯证据

历史基线（2026-11-12 阿里云 ECS，迁移前记录）曾运行 Redis 7.4.12；当前仓库基线（**2026-12-30，`v0.17.0`**）在运行容器中直接核对为：

- PostgreSQL：`postgres (PostgreSQL) 17.9 (Debian 17.9-1.pgdg13+1)`（ParadeDB `v0.22.6-pg17`）
- Valkey：`Valkey server v=8.1.13`（BSD-3-Clause，已替代原 RSALv2/SSPLv1 的 Redis 7.4）
- MinIO：`RELEASE.2026-08-04T00-00-00Z`（`commit-id=d88f46ccee345a9c2fabe2d221d9a9e56bc11aec`，`pgsty/minio` 基于 `ubi9/ubi-micro` 构建，镜像内 `/licenses/LICENSE` 确认为 `GNU AGPLv3`）
- `docreader`：`tesseract 5.5.0` / `leptonica-1.84.1`、`grpcio==1.84.0`、`grpcio-tools==1.84.0`、`protobuf==7.37.1`、`pypdf==7.2.0`、`pypdfium2==5.15.2`、`pillow==13.0.0`、`olefile==0.47`、`xlrd==2.0.2`
- `tablehouse`：`fastapi==0.168.4`、`starlette==1.11.2`、`uvicorn==0.34.0`、`pyarrow==26.0.1`、`duckdb==1.1.3`
- Keycloak / OpenLDAP / Grafana：分别以固定 digest 镜像 tag `keycloak/keycloak:26.0`（Apache-2.0）、`osixia/openldap:1.5.0`（MIT + OpenLDAP Public License，本地 LDAP fixture）、`grafana/grafana:12.0.0`（AGPL-3.0，本地可观测性叠加层）为准，均不属于生产核心交付镜像
- 前端 npm 构建/测试期弱著佐权依赖：`web/package-lock.json` 锁定 `@axe-core/playwright@4.14.0`、`axe-core@4.14.0` 与 `lightningcss@1.33.0`（MPL-2.0），仅在构建和测试期执行，不进入 `rag-platform-web-<version>.tar.gz` 静态分发产物

可追溯证据：

- 镜像 digest：见第 1 节；Base Compose、HA Compose、Dockerfile 与 Helm `values.yaml` 中的 `image:` 均固定到 `@sha256:` digest，并由 `scripts/check_image_pins.sh` 在 CI 强制门禁。
- SBOM：每次 GitHub Release（`.github/workflows/release.yml`）均对 **`api`、`docreader`、`tablehouse`、`mcp`、`web`** 五个多架构（`linux/amd64`、`linux/arm64`）镜像按架构执行 Trivy `HIGH/CRITICAL` 漏洞扫描、生成 **10 份按架构 CycloneDX SBOM**（`rag-platform-{api,docreader,tablehouse,mcp,web}-<version>-{amd64,arm64}.cdx.json`）并以 cosign 无密钥递归签名；同步产出前端静态包 `rag-platform-web-<version>.tar.gz` 与六平台 `rag-mcp` 二进制。
- 项目自研代码：MIT（`LICENSE`）；第三方组件保留各自许可证，MIT 不改变其义务。

## 4. 自用豁免记录（模板，需 owner 确认）

适用范围：个人自用，单台阿里云 ECS，仅本人访问；不向第三方分发镜像或二进制，不对外提供商业服务，不修改 AGPL/SSPL 组件。

声明：本人确认上述范围，并接受以下风险：AGPL/SSPL 组件的义务在对外分发、销售、SaaS 或允许第三方使用时可能触发；本记录不是法务意见。范围变化时必须重新评估并取得法务书面结论。

确认状态：已确认（个人自用豁免）
决策人：产品/架构负责人（本人）
日期：2026-11-12
有效期：至适用范围变化为止；对外分发、销售、SaaS 或允许第三方使用时失效

## 5. 商业分发待确认清单

正式商业分发/对外 SaaS 前，至少确认：

1. 交付形态：私有化镜像、二进制安装包，还是托管服务？
2. 是否修改 ParadeDB/MinIO/Grafana（AGPL-3.0），或将其作为网络服务提供给第三方？（队列/缓存已由 Valkey BSD-3-Clause 替代 Redis；Grafana 仅位于本地 `observability.compose.yml` 叠加层）
3. 是否购买 ParadeDB/MinIO 商业许可，或采用替代组件？
4. AGPL 源码提供方式、镜像/SBOM 与 NOTICE 的随附方式。
5. 是否需要法务出具书面结论并纳入发布门禁。

## 6. 待决事项

1. 个人自用：第 4 节自用豁免已确认，A2 已按自用完成（且 Redis 已于 2026-12-23 替换为 BSD-3-Clause Valkey 8.1）。
2. **商业分发与合规工程待办**：
   - 法务书面确认 **ParadeDB** 的 AGPL-3.0 合规路线或替代方案（见第 1 节）；
   - **对象存储去 AGPL 路径**：如企业安全/供应链评审或商业交付不采用 MinIO，优先通过 `values-prod.yaml`（`bundledDependencies.enabled=false`）及 `S3_*` 外接托管/现网对象存储，或在无现网存储时按 [对象存储迁移指南](object-storage-migration.md) 替换为 **SeaweedFS（Apache-2.0）**；当前阶段暂保留 `pgsty/minio` 用于本地开发与 CI，以产品打磨为先；
   - 若商业交付启用 Helm 前端容器（`web.enabled=true`），请按 `release-manifest.txt` 固定 `ghcr.io/hzc19970630/rag-platform/web@sha256:...` digest 并随附其 `amd64`/`arm64` CycloneDX SBOM（`.github/workflows/release.yml` 已自动完成 `web` 镜像的 Trivy 扫描、SBOM 与 cosign 签名）；
   - 任何镜像/依赖升级都要更新本表并重新盘点；AGPL 组件的修改、分发方式和是否对外提供网络服务都要重新判断。
