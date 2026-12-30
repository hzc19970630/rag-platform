# 国密适配（SM2/SM3/SM4、GM/T 0024）与信创基线评估

本文档记录 RAG Platform **B31（国密与信创适配）** 的工程架构、配置与无停机切换指南、GM/T 0024（TLCP）网关层国密 TLS 实测方法、多架构与国产 OS/CPU 走查清单、国产数据库（openGauss / KingbaseES）诚实兼容性矩阵、密钥生命周期轮换手册，以及等保 2.0 三级与商用密码应用安全性评估（密评 GM/T 0054）差距评估报告。

> [!NOTE]
> 本文档为工程技术基线与差距评估材料，**不构成正式密评报告、等保测评结论或硬件兼容性认证**。进入强监管/政企/金融医疗生产环境前，仍须在客户真实信创硬件与持牌测评机构监督下完成现场复核。

---

## 一、加密敏捷层与国密算法分工（`CRYPTO_PROFILE=sm`）

平台通过 `internal/platform/cryptoagile` 提供算法敏捷抽象，底层引入 MIT 协议的常量时间 Go 国密库 `github.com/emmansun/gmsm`（内置 GM/T 0002 / 0003 / 0004 自检与 `amd64`/`arm64` 汇编加速），并通过单一配置 `CRYPTO_PROFILE=standard|sm` 切换：

| 保护域 | `standard`（默认，零回归） | `sm`（国密套件） | 存储/接口兼容性 |
| --- | --- | --- | --- |
| 审计单行哈希链 (`audit_logs.entry_hash`) | `sha256` / `hmac-sha256` | `sm3` / `hmac-sm3`（64 字符十六进制） | 复用既有 `VARCHAR(64)`，**零 DB 迁移**；`VerifyEntry` 按行 `hash_alg` $O(1)$ 分派，无缝验链历史 `standard` + 新 `sm` 混合记录 |
| 审计与 W3C PROV-O 导出摘要与签章 | `X-*-SHA256` + `sha256` / `hmac-sha256` | `X-*-Digest-Alg: sm3` + `X-*-Digest`；配置 SM2 私钥时自动升级为 **`sm2-sm3`** 非对称抗抵赖签章（否则 `hmac-sm3` / `sm3`），不输出标准 SHA-256 | 离线脚本 `scripts/verify_audit_export.py` 与 `scripts/verify_provo_export.py` 内置纯 Python $O(n)$ `scripts/gm_verify.py`，零第三方依赖离线验签 |
| 审计链头校验回执 | `POST /api/v1/audit/verify` 返回头哈希 | 额外附带 `headSignature`（`sm2-sm3`）与 `headSignatureKeyId` | 审计员仅持 SM2 公钥即可校验链头抗抵赖签章 |
| eDiscovery 证据包与下载令牌 | `manifest.sha256` + HMAC-SHA256 | `manifest.sm3` + 可选 `manifest.sig.json`（`sm2-sm3`）+ HMAC-SM3 | 导出 ZIP 随附 SM3 清单，对象存储落盘同步走 SM4-GCM |
| 连接器凭据与模型 API Key 信封 | `v2:<kid>:` / `v3:<provider>:<kid>:`（AES-256-GCM，32B DEK） | `v2-sm4:<kid>:` / `v3-sm4:<provider>:<kid>:`（**SM4-GCM**，16B DEK，SM3 缓存键）；支持 `local`、`vault`、`http` 与 **`KMS_PROVIDER=sm2`**（SM2 C1C3C2 非对称 DEK 封装） | 解密兼容读取历史 `v1:`/`v2:`/`v3:`；`NeedsRotation()` $O(1)$ 识别旧信封，通过 `POST /api/v1/compliance/kms/rotate-credentials` 一键 $O(n)$ 轮换 |
| 对象存储静态加密（S3/MinIO/OSS/OBS） | `S3_SSE_MODE=none\|s3\|kms` | 未显式指定时自动默认 **`S3_SSE_MODE=sm4`**（流式分帧 `RAGSM401` SM4-GCM，64 KiB 帧，每对象随机 16B DEK 经 `secrets.Cipher` 封装，AAD 绑定 `key\|chunkIdx\|isFinal`）；禁止误配 `S3_SSE_MODE=s3`（AES-256） | 读取时按首 8 字节魔数自动透明读取历史明文对象；大文件分片上传自动关闭浏览器直传、切换 API 代理流式分片加密，**全程零明文落盘 S3** |
| 会话 / JWT 令牌签名 | 现有算法 | **保持现有算法**（按 `MILESTONES.md` B31 明确边界，SM2 会话令牌另立子项） | 无客户端登录兼容风险 |

### `tablehouse` 列式 Parquet 加密边界（诚实说明）
`services/tablehouse` 通过 PyArrow + DuckDB 对 S3 Parquet 执行列式范围扫描，无法直接消费应用层分帧密文 `RAGSM401`。当 `S3_SSE_MODE=sm4` 时：
- Go 服务管理的全部对象（原始文档、解析归一化文本、OCR 渲染页图、eDiscovery 导出包）均使用应用层流式 **SM4-GCM (`RAGSM401`)** 加密；
- `tablehouse` 优雅兼容 `S3_SSE_MODE=sm4`：若同时配置了支持国密 SM4 KMS 的存储网关 `S3_SSE_KMS_KEY_ID`，会自动透传 `aws:kms` 头部；否则 Parquet 对象依赖底层存储桶默认加密或宿主机盘级加密（LUKS / 云盘 KMS）。在要求全对象仅限应用层 SM4 的极端密评场景中，可通过清空 `TABLEHOUSE_URL` 关闭列式表查询子服务。

---

## 二、标准模式向国密模式无停机切换指南

### 1. 生成 SM2 密钥对（生产环境建议由密码机/KMS 签发或托管）
支持 PKCS#8 / SEC1 PEM 或 64 位十六进制私钥标量，也可临时使用 Go 测试工具或 Tongsuo 生成：

```bash
# 示例：使用 Tongsuo 生成 SM2 私钥与公钥（仅测试/演示；生产请存入 Secret Manager / Vault）
docker run --rm --entrypoint sh ghcr.io/alibaba/tengine:latest -c \
  '/usr/local/tongsuo/bin/openssl ecparam -name SM2 -genkey -noout'
```

### 2. 更新 `.env` 或 Helm Secret
```dotenv
CRYPTO_PROFILE=sm
CRYPTO_SM2_KEY_ID=sm2-prod-v1
CRYPTO_SM2_PRIVATE_KEY=<从安全介质注入，严禁入库或写入日志>
# 可选：用于验证轮换前的历史 SM2 签名，格式 kid1=hex_or_pem,kid2=...
CRYPTO_SM2_VERIFY_KEYS=

# 凭据封装：sm2（本地 SM2 非对称封装）/ vault / http / local
KMS_PROVIDER=sm2
# 对象存储加密：CRYPTO_PROFILE=sm 下默认自动为 sm4
S3_SSE_MODE=sm4
# 可选：升级单行审计链为 hmac-sm3（否则为 sm3）
AUDIT_HMAC_KEY=<独立 32+ 字节随机密钥>
AUDIT_HMAC_KID=hmac-sm3-v1
```

### 3. 滚动重启与存量凭据一键轮换
1. 滚动重启 `api` 与 `worker`（进程启动时自动执行 `cryptoagile.SelfTest()`，验证 SM2/SM3/SM4 算法正确性后才对外服务）。
2. 访问管理台「组织管理 → 合规加固」或调用 `GET /api/v1/compliance/status`，确认：
   - `cryptoProfile: "sm"`、`credentialCipher: "sm4-gcm"`、`objectCipher: "sm4-gcm-v1"`；
   - `sm2SigningEnabled: true` 与 `sm2PublicKeyFingerprint: "sm3:..."`（不含私钥明文）。
3. 组织 Owner 点击「重封装本组织凭据」或调用 `POST /api/v1/compliance/kms/rotate-credentials`，单遍 $O(n)$ 将历史 `v1:`/`v2:`/`v3:` AES 凭据迁移为 `v2-sm4:` 或 `v3-sm4:`。
4. 调用 `POST /api/v1/audit/verify` 验证「历史 SHA-256/HMAC-SHA256 + 新增 SM3/HMAC-SM3」混合审计链完整通过。

---

## 三、传输层国密 TLS（GM/T 0024 / TLCP）网关部署与实测

应用进程不内置国密 TLS 协议栈，避免与客户商用国密网关/负载均衡器重复终止；平台在 `deploy/tls/gm/` 提供基于 **Tengine + Tongsuo（Apache-2.0）** 的参考反向代理模板与实测脚本：

- 代理配置：`deploy/tls/gm/tengine-gm.conf`（启用 `enable_ntls on;`，配置 SM2 签名证书 `ssl_sign_certificate` 与加密证书 `ssl_enc_certificate`，强制国密套件 `ECC-SM2-SM4-GCM-SM3:ECDHE-SM2-SM4-GCM-SM3:ECC-SM2-SM4-CBC-SM3:ECDHE-SM2-SM4-CBC-SM3`，保留 `/api/` SSE 零缓冲配置）
- Compose 叠加文件：`deploy/tls/gm/gm-tls.compose.example.yml`
- 测试双证书生成：`scripts/gen_gm_certs.sh`（生成自签名 SM2 CA、`server_sign.crt/key`、`server_enc.crt/key` 到已 gitignore 的 `deploy/tls/gm/certs/`）
- 实测握手探针：`scripts/verify_gm_tls.sh`

```bash
# 1. 生成本地测试 SM2 双证书（GM/T 0009 distid=1234567812345678；生产请替换为持牌 CA 双证书）
./scripts/gen_gm_certs.sh

# 2. 叠加启动国密网关（Tengine 3.2 + Tongsuo 8.5）
docker compose --env-file .env \
  -f deploy/docker-compose/docker-compose.yml \
  -f deploy/tls/gm/gm-tls.compose.example.yml up -d --no-deps api worker gm-proxy

# 3. 实测 GM/T 0024 (TLCPv1.1) 握手、双证书链校验与 /healthz 透传
./scripts/verify_gm_tls.sh 127.0.0.1:8443 deploy/tls/gm/certs/ca.crt localhost /healthz
```

`verify_gm_tls.sh` 通过独立探测模块 `scripts/gmprobe`（不打包进主应用 `go.mod`）向 Tengine + Tongsuo 网关发起严格 GM/T 0024（TLCP 1.1）握手，断言：协商协议为 `TLCPv1.1 (0x0101)`、密码套件为 `ECC_SM4_GCM_SM3`（或 `ECDHE_SM4_GCM_SM3`）、服务端返回双证书（签名证书 + 加密证书）并通过 SM2 CA 链校验、且经国密加密通道访问 `/healthz` 返回 `HTTP 200`。

---

## 四、信创 CPU / 国产操作系统基线与现场走查清单

### 4.1 多架构编译与容器验证矩阵（诚实区分本地已验证 vs 现场走查）

| 目标架构 / 信创路线 | 对应典型国产 CPU | Go 应用镜像 (`api`/`worker`/`mcp`) | 前端镜像 (`web`) | Python 服务 (`docreader`/`tablehouse`) | 验证状态 |
| --- | --- | --- | --- | --- | --- |
| `linux/amd64` (x86_64) | 海光（Hygon）、兆芯（Zhaoxin） | `CGO_ENABLED=0 GOARCH=amd64` 静态构建（含 `gmsm` amd64 汇编路径） | 静态资源 + `nginx-unprivileged` | `python:3.12-slim`（`tesseract-ocr` + `pyarrow`/`duckdb` manylinux wheel） | **本机/CI 已验证编译与运行** |
| `linux/arm64` (aarch64) | 鲲鹏（Kunpeng 920）、飞腾（Phytium FT/S 系列） | `CGO_ENABLED=0 GOARCH=arm64` 静态构建（含 `gmsm` arm64 汇编路径） | 静态资源 + `nginx-unprivileged` | `python:3.12-slim`（`arm64` 原生 wheel 与 Debian `tesseract-ocr`） | **本机已验证交叉编译；真实国产物理机待现场走查** |
| `linux/loong64` / `sw64` | 龙芯（LoongArch64）、申威 | 需 LoongArch Go 1.26 工具链与底层基础镜像重编 | 静态产物架构无关 | `pypdfium2` / `duckdb` / `pyarrow` 需专用信创源轮子 | **当前未覆盖（按需立项）** |

> [!IMPORTANT]
> 本项目 Go 核心二进制均以 `CGO_ENABLED=0` 静态链接编译（无 glibc 版本耦合），在银河麒麟 Kylin V10 与统信 UOS V20 的容器环境中具备高移植性；但在**未实际接入真实鲲鹏/飞腾/海光 + Kylin/UOS 物理机前，不宣称已完成物理机兼容认证**。

### 4.2 客户信创现场走查清单（Kylin V10 SP2/SP3 · UOS V20）
交付团队进入客户信创环境时，按以下清单逐项检查并留存输出：

1. **宿主机与内核**：记录 `uname -a`、`cat /etc/os-release`、`lscpu`，确认内核 ≥ `4.19` 且启用 `cgroup v2`（或正确配置容器运行时 cgroupfs）及 `overlay2` 存储驱动。
2. **容器运行时**：核验 Docker / containerd / iSulad 版本与离线私有镜像仓库（Harbor）推送消化值一致。
3. **强制访问控制**：若开启 SELinux / KYSEC（麒麟安全模块），为挂载的数据卷目录设置正确标签或放行策略，避免 PostgreSQL / 对象存储权限拒绝。
4. **纯内网离线依赖**：验证 `docreader` 内嵌 Tesseract 5 (`chi_sim`/`eng`) 离线解析 PDF/扫描件无任何外网 DNS 请求；核验 `MODEL_EGRESS_MODE=enforce` 仅放行内网大模型网关。
5. **端到端基线复跑**：在目标信创宿主机上执行 `make b31-acceptance` 与 `make m13-rls-acceptance`，留存验收日志。

---

## 五、国产数据库（openGauss / KingbaseES）诚实兼容性评估矩阵

当前官方支持的数据库基线为 **PostgreSQL 16/17 + `pgvector` + 可选关键词检索后端（默认 ParadeDB `pg_search` BM25，或零扩展标准 SQL `SEARCH_BACKEND=postgres_fts` / 外置 `opensearch`）**。平台**不承诺**现有迁移脚本直接无修改跑通 openGauss 或人大金仓 KingbaseES；下表给出逐项诚实评估与定制替代路径，供信创项目评审评估改造工作量：

| 平台数据库能力 | PostgreSQL 17（当前基线） | openGauss（PG 9.2 分支演进） | KingbaseES V8/V9（PG 兼容模式） | 差距等级与推荐改造路径 |
| --- | --- | --- | --- | --- |
| 基础表结构、JSONB、事务与唯一约束 | 原生支持 | 大部分兼容；部分 `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` / `CREATE UNIQUE INDEX ... WHERE` 细节需按目标小版本回归 | PG 兼容模式下兼容性高；少量保留字与类型隐式转换需校验 | **低**（按目标库版本做 SQL 迁移适配分支） |
| 76 张受保护表（72 租户表 + 4 子表）`ENABLE + FORCE ROW LEVEL SECURITY` | 原生支持（含 `NOBYPASSRLS` 角色隔离与影子违规触发器） | 支持基础 RLS，但 `FORCE ROW LEVEL SECURITY`、`current_setting(..., true)` 缺失键行为及策略下推性能存在版本差异 | V8R6/V9 支持 RLS，需实测 `FORCE RLS` 与触发器交互及 `SET LOCAL app.tenant_id` 连接池复用语义 | **中**（必须针对目标库重跑 `m13-rls-acceptance` 全量隔离验证） |
| 向量检索（`pgvector` HNSW + 维度检查） | `pgvector` `vector(N)` + HNSW | 无原生 `pgvector`，需改接 openGauss **DataVec**（语法与算子操作符 `<=>`、`hnsw` 索引参数不同） | 需启用 KingbaseES 向量插件（兼容 `pgvector` 子集，需核验维度上限与 HNSW 参数） | **高**（通过 `internal/platform/vector` 适配器抽象隔离，需新增目标库驱动实现） |
| 关键词全文检索（`SEARCH_BACKEND` 端口） | 默认 ParadeDB `pg_search` BM25；支持零扩展 `postgres_fts` 与外置 `opensearch` | **已提供零扩展路径**：启用 `SEARCH_BACKEND=postgres_fts`（标准 SQL GIN `to_tsvector('simple', ...)` + CJK 双字 `strpos` 回退，见迁移 `0063`）或外接 `opensearch` | **已提供零扩展路径**：启用 `SEARCH_BACKEND=postgres_fts` 或外接 `opensearch`，不再依赖 ParadeDB Rust 扩展 | **低/中**（[docs/search-backends.md](./search-backends.md) 已落地标准 SQL 与 OpenSearch 双路径；仅需在目标国产库回归 `0063` GIN 索引与 CJK 召回性能） |
| 并发锁（`pg_advisory_xact_lock`）与审计不可变触发器 | 原生支持 | `pg_advisory_xact_lock` 与 PL/pgSQL 触发器基本兼容，需验证 `CREATE OR REPLACE FUNCTION` 权限与事务回滚行为 | 基本兼容，需实测并发审计链插入无死锁 | **中低** |
| 驱动与 GORM 方言 | `pgx/v5` + `gorm.io/driver/postgres` | 需评估 `opengauss-driver-go` 或 PG 兼容协议开关（密码认证需支持 `sha256`/SM3 `scram`） | 需使用金仓官方 Go 驱动或 PG 协议兼容模式 | **中** |

**诚实结论**：随着 `SEARCH_BACKEND=postgres_fts` / `opensearch` 的落地，原最大的“ParadeDB 不可用”障碍已被消除；若客户信创项目强制要求替换 PostgreSQL 为 openGauss / KingbaseES，剩余核心改造量聚焦在 **`vector` 端口适配器（DataVec / 金仓向量插件）+ 目标库迁移方言与 `0063` 索引回归 + RLS 隔离复核**（业务域代码因 `cmd/checkdeps` 已强制解耦底层存储驱动，无需改写业务层）；在完成目标库真机适配与 `m13-rls-acceptance` 全量通过前，生产建议保持 PostgreSQL 16/17 基线。

---

## 六、等保 2.0 三级与商用密码应用安全性评估（密评 GM/T 0054）差距报告

| 密评层面 / 等保要求 | 对应指标 | 当前覆盖状态 | 平台已落地能力 | 剩余差距与补救计划 |
| --- | --- | --- | --- | --- |
| **物理和环境安全** | 电子门禁记录、视频监控完整性保护 | **基础设施/机房责任** | 非应用软件边界 | 由客户机房物理安全与门禁系统满足 |
| **网络和通信安全** | 通信实体身份鉴别、机密性与完整性（GM/T 0024） | **部分满足（应用入口已覆盖）** | 提供 Tengine + Tongsuo GM/T 0024（TLCP）双证书反代模板、`gen_gm_certs.sh` 与实测握手探针 `verify_gm_tls.sh` | ① 生产需采购持牌 CA 签发的国密双证书替换测试证书；② 跨机房/运维管理通道需部署合规国密 SSL VPN / IPsec VPN 网关；③ 集群内东西向 Pod 间加密由 K8s CNI / Service Mesh（如 Cilium/Istio 国密插件）承担 |
| **设备和计算安全** | 宿主机/数据库/堡垒机身份鉴别与审计日志保护 | **基础设施共担** | 平台不直接接管宿主机登录 | 宿主机、K8s 节点与数据库管理口须接入客户国密堡垒机与合规审计系统 |
| **应用和数据安全 — 身份鉴别** | 重要用户登录采用国密算法进行身份鉴别 | **明确差距（留待后续子项）** | 支持企业 OIDC / LDAP 统一认证（可对接客户支持国密 UKey/SM2 证书的统一身份认证网关 IAM） | 平台内置本地账号口令与会话/JWT 令牌签名按 B31 范围暂保留现有算法；**补救计划**：① 生产优先通过 OIDC 对接客户已过密评的国密 IAM/UKey 门户；② 后续立项 B31-b 补齐 SM2 会话令牌与 SM3 挑战-响应登录 |
| **应用和数据安全 — 重要数据存储机密性** | 敏感凭据与文档静态采用 SM4 加密 | **已覆盖（软件密码模块）** | `CRYPTO_PROFILE=sm` 启用 SM4-GCM 凭据信封（`v2-sm4:`/`v3-sm4:`）与对象存储流式 SM4-GCM（`RAGSM401`），全链路零明文落盘 S3 | ① PostgreSQL 数据卷/表空间透明加密（TDE）与 `tablehouse` Parquet 需由底层存储加密或关闭 `tablehouse` 兜底；② 密评三级通常要求**经检测认证的密码模块（硬件密码机 HSM / 签名验签服务器）**——见下方密钥管理补救 |
| **应用和数据安全 — 重要数据完整性与不可否认性** | 审计日志、溯源证据防篡改与抗抵赖 | **已覆盖** | 租户级 `sm3`/`hmac-sm3` 哈希链 + PG 不可变触发器 + 审计/PROV-O/链头 **`sm2-sm3`** 非对称签章 + 零依赖离线验签工具 | 若需更高强度司法级抗抵赖，可将 SM2 签名操作委托给客户签名验签服务器（对接 `SM2Signer` / KMS 端口） |
| **密钥管理全生命周期** | 生成、存储、分发、使用、备份恢复、轮换、销毁 | **软件层已覆盖；HSM 留待现场** | 独立 `KeyManager` 端口支持 `local`/`vault`/`http`/`sm2`，一键零停机重封装，**密钥零明文泄漏门禁**（日志/状态接口/错误堆栈/导出包均屏蔽） | **关键密评差距**：软件内存中持有 SM2 私钥/本地主密钥无法直接满足密评三级「密钥全生命周期在二级以上硬件密码模块内」的最高要求；**补救计划**：通过 `KMS_PROVIDER=http`（或新增 PKCS#11/SDF 插件）对接客户现场商密硬件密码机/KMS（如三未信安、卫士通、江南天安等）实现主密钥永不出机 |

---

## 七、密钥生命周期与轮换操作手册（SOP）

1. **生成（Generation）**：
   - 本地/软密模式使用操作系统 CSPRNG（`crypto/rand`）生成 16B/32B 对称主密钥与 SM2 P-256 密钥对；
   - 强合规生产环境由外部 KMS（Vault Transit / 企业 HTTP KMS / 硬件密码机）内部生成 KEK，平台仅生成每条记录/每个对象的临时 16B SM4 DEK。
2. **存储与零明文泄漏（Storage & Zero Leakage）**：
   - 所有敏感密钥（`CRYPTO_SM2_PRIVATE_KEY`、`AUDIT_HMAC_KEY`、`CONNECTOR_ENCRYPTION_KEY(S)`、`KMS_*_TOKEN`）仅通过 K8s Secret / Vault Agent 注入环境变量；
   - 严禁出现在日志输出、`GET /api/v1/compliance/status`、`GET /api/v1/config/preview`、错误信息与任何导出包（由自动化单测与 `make b31-acceptance` 强制门禁校验）。
3. **定期轮换（Rotation）**：
   - **本地密钥环 / 外部 KMS 轮换**：新增新密钥并切换 `CONNECTOR_ENCRYPTION_ACTIVE_KID`（或升级外部 KMS 密钥版本），重启后调用 `POST /api/v1/compliance/kms/rotate-credentials` 零停机重封装；旧密钥保留直至所有历史对象与凭据完成轮换。
   - **SM2 签章密钥轮换**：将旧 SM2 公钥追加至 `CRYPTO_SM2_VERIFY_KEYS="sm2-v1=<oldPubHex>"`，更新 `CRYPTO_SM2_KEY_ID=sm2-v2` 与新 `CRYPTO_SM2_PRIVATE_KEY`，重启后新导出使用 `sm2-v2` 签章，历史 `sm2-v1` 导出仍可 $O(1)$ 查表验签。
   - **审计 HMAC 密钥升级**：在 `standard` 或 `sm` 下配置 `AUDIT_HMAC_KEY` 自动将新增行升级为 `hmac-sha256` / `hmac-sm3`，历史行按 `hash_alg` 保持可验。
4. **销毁（Destruction）**：
   - 租户退场或文档硬删除时，通过覆盖/吊销对应密钥版本实现加密擦除（Crypto-Shredding），并审计留痕。
