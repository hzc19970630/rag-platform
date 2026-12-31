# 安全策略

完整策略见仓库根目录的 [SECURITY.md](https://github.com/hzc19970630/rag-platform/blob/main/SECURITY.md)。

## 报告漏洞

不要为疑似漏洞创建公开 issue。使用 GitHub 仓库 **Security → Report a vulnerability** 的私有报告流程，并附上受影响版本、复现步骤、影响和建议缓解措施。不要在报告中发送生产凭据、客户数据或 API Key。

## 支持版本

| 版本 | 支持 |
| --- | --- |
| 0.17.x | 是 |
| < 0.17 | 否 |

## 加固清单

- 设置 `APP_ENV=production`，关闭开发身份并配置 OIDC 或 LDAP/AD（仅在无可用 IdP 的离线场景才显式开启 `LOCAL_ADMIN_LOGIN_ENABLED=true`，并使用 `adminctl bootstrap` 初始化强制首登改密的 `auth_source=local` 应急管理员；接入 IdP 后立即关闭 `LOCAL_ADMIN_LOGIN_ENABLED=false` 以即时失效本地会话）。
- 替换所有 `change-me-*` / `replace-*` 占位值，使用受管密钥。
- PostgreSQL、Valkey（Redis 兼容）、MinIO、`tablehouse` 与指标监听器只放在私网。
- 入口启用 TLS，设置 `AUTH_COOKIE_SECURE=true`。
- 评估并启用 `TENANT_RLS_MODE=enforce`（覆盖 72 张租户表 + 4 张子表 = 76 张强隔离表，含 `v0.17.0` 新增 `document_source_acls`）。
- 启用外部 KMS 信封加密（`KMS_PROVIDER=vault|http|sm2`）与对象存储服务端加密（`S3_SSE_MODE=s3|kms|sm4`）；国密场景可配置 `CRYPTO_PROFILE=sm`（`SM2/SM3/SM4`）与 `deploy/tls/gm/` GM/T 0024（TLCP 1.1）双证书网关（详见 [国密与信创指南](xinchuang-and-gm.md)）。
- 配置独立 `AUDIT_HMAC_KEY` 将防篡改审计链升级为 `hmac-sha256`，并定期执行 `POST /api/v1/audit/verify` 与签章归档导出。
- 监管审计场景下通过 `GET /api/v1/provenance/answers/{messageId}/export` 与 `GET /api/v1/provenance/snapshots` 导出签章 W3C PROV-O（JSON-LD / RDF Turtle）证据链（默认 `includeText=false`，对已进入 `metadata_only`/清除状态的文档恒强制脱敏），并可用 `scripts/verify_provo_export.py` 离线验签。
- 启用 `MODEL_EGRESS_MODE=enforce` 与 `MODEL_EGRESS_ALLOWLIST` 约束外部模型出口并阻断 SSRF / 云元数据地址。
- 接入外部数据源插件时，仅由运维通过只读 `CONNECTOR_PLUGIN_DIR` 或 `CONNECTOR_PLUGINS_JSON` 注册 `connector-plugin/v2`（向后兼容 `v1`）HTTP 插件，鉴权与 HMAC-SHA256 签名密钥仅经 `authSecretEnv` / `signingSecretEnv` 引用以 `CONNECTOR_PLUGIN_SECRET_` 为前缀的环境变量（禁止读取任意进程密文，也禁止将密钥写入清单文件或租户配置），并按需开启 `requireTls`、验证 `X-Rag-Plugin-Timestamp` / `X-Rag-Plugin-Signature` 签名与每插件熔断保护；对涉密源系统优先启用 `aclMode=source_item_acl` 以确保未匹配外部标识默认拒绝（Fail-Closed）且普通知识库成员无法越权绕过。
- 按需在管理台「合规加固」页启用 PII/DLP 脱敏或阻断策略。
- 启用数据库备份/PITR 与对象存储版本化。
- 按 digest 固定发布镜像，并校验签名与 SBOM。

## 合规与安全评审文档

等保 2.0 三级 / ISO 27001 控制映射、差距评估与渗透测试自检基线见 [合规加固与差距评估](compliance-assessment.md)。

## 供应链

发布镜像经过 Trivy 扫描，附带 CycloneDX SBOM，并用 cosign 无密钥签名。校验命令见[发布与回滚](releases.md)。
