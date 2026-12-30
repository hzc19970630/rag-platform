# 合规加固、等保 2.0 / ISO 27001 差距评估与安全评审基线

本文档记录 RAG Platform 面向金融与强监管私有化场景的**最小合规控制集**、与等保 2.0 三级 / ISO/IEC 27001:2022 的控制映射、平台与基础设施的共担责任边界，以及客户安全评审与渗透测试自检基线。

> [!NOTE]
> 本文档为工程技术映射与差距评估材料，**不构成正式法律合规意见或第三方测评认证结论**。进入正式投产前，部署方仍须结合机房/云基础设施安全控制与第三方测评机构完成现场复核。

---

## 一、金融最小合规控制集（已落地工程能力）

| 合规域 | 工程实现 | 配置 / 接口入口 | 自动化验收证据 |
| --- | --- | --- | --- |
| **静态加密与 KMS 信封封装** | `internal/platform/secrets` 支持 `local` / HashiCorp Vault Transit (`vault`) / 通用企业 KMS 代理 (`http`) 三种 `KeyManager`，生成 `v3:<provider>:<kid>:<wrappedDEK>:<sealed>` 信封并支持短期 DEK 缓存与零停机租户凭据重封装；S3/MinIO 与 `tablehouse` 列式 Parquet 支持 `SSE-S3`（AES256）与 `SSE-KMS` | `KMS_PROVIDER`、`KMS_VAULT_*`、`KMS_HTTP_*`、`S3_SSE_MODE`、`S3_SSE_KMS_KEY_ID`；`POST /api/v1/compliance/kms/rotate-credentials` | `internal/platform/secrets/kms_test.go`、`make b8-acceptance` |
| **防篡改审计链与签章导出** | 每租户严格单调 `chain_seq` + 长度前缀规范化哈希链（默认 `sha256`，配置 `AUDIT_HMAC_KEY` 自动升级 `hmac-sha256`）；PostgreSQL `BEFORE UPDATE/DELETE` 不可变触发器阻止篡改与未授权删除；合法过期清理通过 `audit_chain_checkpoints` 写锚点续验；服务端流式导出 JSONL/CSV 并附 `X-Audit-Export-SHA256` 与 `X-Audit-Export-Signature` | `AUDIT_HMAC_KEY`、`AUDIT_HMAC_KID`；`POST /api/v1/audit/verify`、`GET /api/v1/audit/export`、`scripts/verify_audit_export.py` | `internal/authz/audit_chain_test.go`、`make b8-acceptance` |
| **PII / DLP 敏感信息防护** | `internal/dlp` 线性时间 RE2 引擎，内置金融规则（18 位身份证 GB 11643 校验、大陆手机号、银行卡 Luhn 校验、邮箱、统一社会信用代码 GB 32100、API Key/私钥头）+ 自定义正则；支持 `audit_only` / `mask` / `block` 与入库、提问外发、检索/回答输出三阶段开关；审计与指标绝不落库原始 PII | `GET/PUT/DELETE /api/v1/compliance/dlp-policies`、`POST /api/v1/compliance/dlp/test` | `internal/dlp/dlp_test.go`、`make b8-acceptance` |
| **模型出站白名单与 SSRF 防护** | `internal/platform/egress` 收口全仓 4 类模型出站客户端（Chat/Vision、Embedding、Rerank、`netprobe`）；配置期 + 传输期自定义 `DialContext`（解析后逐 IP 校验防 DNS Rebinding）+ `CheckRedirect`（防 302 跳转绕过）三层拦截；内置阻断云元数据 IP（`169.254.169.254`、`100.100.100.200`）；租户白名单仅可收窄、永不可突破部署基线 | `MODEL_EGRESS_MODE`、`MODEL_EGRESS_ALLOWLIST`、`MODEL_EGRESS_DENY_PRIVATE_IPS`、`MODEL_EGRESS_REQUIRE_HTTPS`；`GET/PUT /api/v1/compliance/egress-policy`、`POST /api/v1/compliance/egress/check` | `internal/platform/egress/egress_test.go`、`make b8-acceptance` |
| **国密密码敏捷与 GM/T 0024（B31）** | `internal/platform/cryptoagile` 基于 `github.com/emmansun/gmsm`（MIT）支持 `CRYPTO_PROFILE=standard\|sm`；`sm` 模式下审计链升级为 `sm3`/`hmac-sm3`、导出与链头升级为 `sm2-sm3` 抗抵赖签章、凭据封装支持 `v2-sm4:`/`v3-sm4:`（含 `KMS_PROVIDER=sm2`）、对象存储自动启用流式分帧 SM4-GCM（`RAGSM401`）；提供 Tengine+Tongsuo GM/T 0024 双证书反代与实测握手脚本 | `CRYPTO_PROFILE`、`CRYPTO_SM2_*`、`KMS_PROVIDER=sm2`、`S3_SSE_MODE=sm4`、`deploy/tls/gm/`、`scripts/verify_gm_tls.sh` | `internal/platform/cryptoagile/vectors_test.go`、`make b31-acceptance` |
| **身份、最小权限、法律保留与访问复核** | OIDC/LDAP 组映射、SCIM 2.0 离职实时撤权、文件夹子树与部门/IdP 组 ACL（`B6-c`/`B6-d`）、PostgreSQL `FORCE RLS`（71 张租户表 + 4 张子表 = 75 张）、定期访问复核与权限导出、法律保留与 eDiscovery 加密校验导出 | 管理台「成员」「组织架构」「访问复核」「法律保留」「合规加固」「审计」 | `make m13-rls-acceptance`、`make b3b2-acceptance`、`make b6d-acceptance`、`make b32-acceptance`、`make b33-acceptance` |

---

## 二、等保 2.0 三级 / ISO 27001 控制映射与差距评估

| 控制项 | 等保 2.0 三级对应条款 | ISO 27001:2022 对应条款 | 责任归属 | 当前状态 | 差距与补救说明 |
| --- | --- | --- | --- | --- | --- |
| 身份鉴别与双因素/企业 SSO | 8.1.4.1 身份鉴别 | A.5.17 / A.8.5 | 平台 + 客户 IdP | **已覆盖** | 支持 OIDC/LDAP 组映射与 SCIM 2.0 自动离职撤权；MFA 由企业 IdP（Okta/Entra/Keycloak/AD）承载 |
| 最小权限与多租户隔离 | 8.1.4.2 访问控制 | A.5.15 / A.8.3 | 平台 | **已覆盖** | Casbin 授权 + 目录级 ACL + PostgreSQL `FORCE RLS` + 静态租户门禁 `checktenancy` + 周期性访问复核 |
| 安全审计与防篡改保护 | 8.1.4.3 安全审计 | A.8.15 | 平台 | **已覆盖** | 全量安全事件入库、PG 不可变触发器、租户哈希链（SHA-256 / HMAC-SHA256）、在线验链与签章离线校验导出 |
| 数据保密性（静态加密） | 8.1.4.8 数据保密性 | A.8.24 | 平台 + 基础设施 | **部分共担** | 应用层已支持 KMS 信封加密（Vault/HTTP）与 S3 SSE-S3/SSE-KMS；PostgreSQL 数据卷加密（LUKS/云盘 KMS）与宿主机磁盘加密由部署基础设施承担 |
| 数据保密性（传输加密） | 8.1.4.8 数据保密性 | A.8.24 | 基础设施 + 平台 | **部分共担** | 入口 TLS 由 Ingress/反向代理终止（`AUTH_COOKIE_SECURE=true`），模型出站可开启 `MODEL_EGRESS_REQUIRE_HTTPS=true` |
| 个人信息与敏感数据保护 | 8.1.4.10 个人信息保护 | A.5.34 / A.8.12 | 平台 | **已覆盖（金融）** | 已支持金融 PII 识别、掩码、阻断与三阶段治理；医疗 PHI 专有词典留待医疗垂直包 |
| 数据出境与外部模型管控 | 8.1.4.4 边界防护 | A.8.20 / A.8.22 | 平台 + 网络 | **已覆盖** | 应用侧 `MODEL_EGRESS_MODE=enforce` + K8s `NetworkPolicy`（`docreader` 零出站）双层防御 |
| 备份恢复与数据保留 | 8.1.4.9 数据备份恢复 | A.8.13 / A.5.33 | 平台 + 基础设施 | **已覆盖** | 支持 PITR/物理基线/季度演练、法律保留阻断删除与 eDiscovery 导出；异地容灾副本需独立故障域存储 |
| 商用密码应用（国密 SM2/3/4 与 GM/T 0024） | 密评（GM/T 0054） | — | 平台 + 基础设施 | **软件层已覆盖（B31）** | 已交付 `CRYPTO_PROFILE=sm`（SM2/SM3/SM4-GCM 凭据、对象与审计链/导出签章）及 Tengine+Tongsuo GM/T 0024 网关模板；硬件密码机（HSM）、SM2 会话令牌与国产库适配等剩余差距详见 [国密与信创适配](xinchuang-and-gm.md) |
| 第三方渗透测试与安全扫描 | 8.1.4.4 入侵防范 | A.8.8 / A.8.29 | 平台 + 客户安全团队 | **自检就绪** | CI 集成 Trivy 镜像漏洞扫描、CycloneDX SBOM、cosign 签名及下文渗透自检基线；正式上线前需客户委托第三方出具渗透报告 |

---

## 三、客户安全评审与渗透测试自检基线

交付前或安全评审现场可按以下清单逐项验证并留痕：

1. **认证与会话安全**：
   - `APP_ENV=production`、`DEV_AUTH_ENABLED=false`、`AUTH_COOKIE_SECURE=true`；
   - 跨站写请求（伪造 `Origin`/`Referer`）返回 `403`（`internal/httpapi/security_test.go`）；
   - 离职/角色降级/撤销成员后旧会话立即返回 `401`（`make b3b2-acceptance`、`make m4-acceptance`）。
2. **多租户隔离与越权负向**：
   - `TENANT_RLS_MODE=enforce`，运行时使用无 `BYPASSRLS` 权限的 `rag_app` 角色；
   - 运行 `make m13-rls-acceptance` 验证全部受保护表严格 RLS 与 `rls_shadow_violations=0`。
3. **SSRF 与模型出站逃逸**：
   - 启用 `MODEL_EGRESS_MODE=enforce` 与 `MODEL_EGRESS_ALLOWLIST`；
   - 验证新增指向 `http://169.254.169.254`、未授权域名及 302 跳转外网的模型供应商均返回 `403 egress_denied` 并记录审计。
4. **PII / DLP 防泄露**：
   - 启用组织级或知识库级 DLP 策略，验证包含身份证号、银行卡号、手机号的文档在入库检索与问答结果中无明文泄露，且审计日志仅记录规则统计。
5. **审计日志防篡改与离线复核**：
   - 验证常规 DB 会话执行 `UPDATE audit_logs` 或无护栏 `DELETE FROM audit_logs` 被 PostgreSQL 触发器拒绝；
   - 运行 `POST /api/v1/audit/verify` 返回 `valid=true`；导出 JSONL 并用 `scripts/verify_audit_export.py` 离线校验通过。
6. **容器与供应链安全**：
   - 所有容器非 root + 只读根文件系统 + `seccompProfile: RuntimeDefault`，`docreader` 零出站网络策略；
   - 通过 `scripts/check_image_pins.sh` 校验全镜像 `@sha256` digest pin，按 [发布与回滚](releases.md) 校验 Trivy 扫描结果、SBOM 与 cosign 签名。
