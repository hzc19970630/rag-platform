import {
  CheckCircleOutlined,
  GlobalOutlined,
  KeyOutlined,
  PlayCircleOutlined,
  ReloadOutlined,
  SafetyOutlined,
  SaveOutlined,
} from "@ant-design/icons";
import {
  Alert,
  App,
  Button,
  Card,
  Descriptions,
  Flex,
  Input,
  Select,
  Space,
  Switch,
  Tag,
  Typography,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import {
  queryKeys,
  useComplianceStatus,
  useDLPPolicies,
  useEgressPolicy,
  useKnowledgeBases,
} from "../../api/hooks";
import type {
  DLPBuiltinRule,
  DLPPolicy,
  DLPTestResponse,
  EgressCheckResponse,
  EgressPolicy,
  KMSRotationReport,
} from "../../api/types";
import { MfaSecurityCard } from "../../components/MfaSecurityCard";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { usePermissions } from "../../session";
import { formatTime } from "../../utils/format";

const DEFAULT_BUILTIN_RULES: DLPBuiltinRule[] = [
  { id: "cn_id_card", enabled: true, action: "mask" },
  { id: "cn_mobile", enabled: true, action: "mask" },
  { id: "bank_card", enabled: true, action: "mask" },
  { id: "email", enabled: true, action: "mask" },
  { id: "cn_uscc", enabled: true, action: "mask" },
  { id: "secret_token", enabled: true, action: "redact" },
];

export function ComplianceHardeningTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const { canAdmin } = usePermissions();

  const statusQuery = useComplianceStatus(active);
  const dlpQuery = useDLPPolicies(active);
  const egressQuery = useEgressPolicy(active);
  const kbsQuery = useKnowledgeBases(active);

  const [rotating, setRotating] = useState(false);

  // DLP editor state
  const [selectedKbId, setSelectedKbId] = useState("");
  const [dlpEnabled, setDlpEnabled] = useState(false);
  const [dlpMode, setDlpMode] = useState<"audit_only" | "mask" | "block">("mask");
  const [applyOnIngest, setApplyOnIngest] = useState(true);
  const [applyOnQuery, setApplyOnQuery] = useState(true);
  const [applyOnOutput, setApplyOnOutput] = useState(true);
  const [builtinRules, setBuiltinRules] = useState<DLPBuiltinRule[]>(DEFAULT_BUILTIN_RULES);
  const [savingDlp, setSavingDlp] = useState(false);

  // DLP dry-run state
  const [sampleText, setSampleText] = useState("");
  const [testingDlp, setTestingDlp] = useState(false);
  const [dlpTestResult, setDlpTestResult] = useState<DLPTestResponse | null>(null);

  // Egress policy state
  const [egressEnabled, setEgressEnabled] = useState(false);
  const [egressHostsText, setEgressHostsText] = useState("");
  const [egressDenyPrivate, setEgressDenyPrivate] = useState(false);
  const [egressRequireTls, setEgressRequireTls] = useState(false);
  const [savingEgress, setSavingEgress] = useState(false);
  const [checkUrl, setCheckUrl] = useState("");
  const [checkingEgress, setCheckingEgress] = useState(false);
  const [egressCheckResult, setEgressCheckResult] = useState<EgressCheckResponse | null>(null);

  const dlpDirtyRef = useRef(false);
  const lastSyncedDlpKbId = useRef<string | null>(null);
  const egressDirtyRef = useRef(false);

  const selectedPolicy = useMemo<DLPPolicy | undefined>(
    () => (dlpQuery.data ?? []).find((p) => p.knowledgeBaseId === selectedKbId),
    [dlpQuery.data, selectedKbId],
  );

  const selectedCustomRules = useMemo(
    () => selectedPolicy?.customRules ?? [],
    [selectedPolicy],
  );

  useEffect(() => {
    if (!dlpQuery.data) return;
    const scopeChanged = lastSyncedDlpKbId.current !== selectedKbId;
    if (!scopeChanged && dlpDirtyRef.current) return;
    lastSyncedDlpKbId.current = selectedKbId;
    dlpDirtyRef.current = false;
    if (selectedPolicy) {
      setDlpEnabled(selectedPolicy.enabled);
      setDlpMode((selectedPolicy.mode as "audit_only" | "mask" | "block") || "mask");
      setApplyOnIngest(selectedPolicy.applyOnIngest);
      setApplyOnQuery(selectedPolicy.applyOnQuery);
      setApplyOnOutput(selectedPolicy.applyOnOutput);
      setBuiltinRules(selectedPolicy.builtinRules?.length ? selectedPolicy.builtinRules : DEFAULT_BUILTIN_RULES);
    } else {
      setDlpEnabled(false);
      setDlpMode("mask");
      setApplyOnIngest(true);
      setApplyOnQuery(true);
      setApplyOnOutput(true);
      setBuiltinRules(DEFAULT_BUILTIN_RULES);
    }
  }, [dlpQuery.data, selectedPolicy, selectedKbId]);

  useEffect(() => {
    if (egressQuery.data && !egressDirtyRef.current) {
      setEgressEnabled(egressQuery.data.tenantEnabled);
      setEgressHostsText((egressQuery.data.tenantAllowedHosts ?? []).join("\n"));
      setEgressDenyPrivate(egressQuery.data.tenantDenyPrivate);
      setEgressRequireTls(egressQuery.data.tenantRequireTls);
    }
  }, [egressQuery.data]);

  async function refreshAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.complianceStatus }),
      queryClient.invalidateQueries({ queryKey: queryKeys.dlpPolicies }),
      queryClient.invalidateQueries({ queryKey: queryKeys.egressPolicy }),
    ]);
  }

  function confirmRotateKMS() {
    modal.confirm({
      title: t("admin.compliance.kmsRotateTitle"),
      content: t("admin.compliance.kmsRotateConfirm"),
      okText: t("admin.compliance.kmsRotate"),
      cancelText: t("common.cancel"),
      onOk: async () => {
        setRotating(true);
        try {
          const report = await api<KMSRotationReport>("/compliance/kms/rotate-credentials", { method: "POST" });
          message.success(
            t("admin.compliance.kmsRotated", {
              connectors: report.rotatedConnectors,
              providers: report.rotatedProviders,
              skipped: report.skippedAlreadyFresh,
            }),
          );
          await refreshAll();
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("admin.compliance.actionFailed"));
        } finally {
          setRotating(false);
        }
      },
    });
  }

  async function saveDlpPolicy() {
    setSavingDlp(true);
    try {
      await api<DLPPolicy>(
        "/compliance/dlp-policies",
        jsonInit(
          {
            knowledgeBaseId: selectedKbId,
            enabled: dlpEnabled,
            mode: dlpMode,
            applyOnIngest,
            applyOnQuery,
            applyOnOutput,
            builtinRules,
          },
          "PUT",
        ),
      );
      dlpDirtyRef.current = false;
      message.success(t("admin.compliance.dlpSaved"));
      await refreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("admin.compliance.actionFailed"));
    } finally {
      setSavingDlp(false);
    }
  }

  async function runDlpTest() {
    if (!sampleText.trim()) return;
    setTestingDlp(true);
    try {
      const res = await api<DLPTestResponse>(
        "/compliance/dlp/test",
        jsonInit({
          knowledgeBaseId: selectedKbId,
          text: sampleText,
          policy: {
            enabled: true,
            mode: dlpMode,
            applyOnIngest,
            applyOnQuery,
            applyOnOutput,
            builtinRules,
            customRules: selectedCustomRules,
          },
        }),
      );
      setDlpTestResult(res);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("admin.compliance.actionFailed"));
    } finally {
      setTestingDlp(false);
    }
  }

  async function saveEgressPolicy() {
    if (!egressQuery.isSuccess || egressQuery.isError || savingEgress) return;
    setSavingEgress(true);
    try {
      const allowedHosts = egressHostsText
        .split(/[\n,]+/)
        .map((s) => s.trim())
        .filter(Boolean);
      await api<EgressPolicy>(
        "/compliance/egress-policy",
        jsonInit(
          {
            enabled: egressEnabled,
            allowedHosts,
            denyPrivateIps: egressDenyPrivate,
            requireHttps: egressRequireTls,
          },
          "PUT",
        ),
      );
      egressDirtyRef.current = false;
      message.success(t("admin.compliance.egressSaved"));
      await refreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("admin.compliance.actionFailed"));
    } finally {
      setSavingEgress(false);
    }
  }

  async function runEgressCheck() {
    if (!checkUrl.trim()) return;
    setCheckingEgress(true);
    try {
      const res = await api<EgressCheckResponse>(
        "/compliance/egress/check",
        jsonInit({ url: checkUrl.trim() }),
      );
      setEgressCheckResult(res);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("admin.compliance.actionFailed"));
    } finally {
      setCheckingEgress(false);
    }
  }

  const kbOptions = [
    { value: "", label: t("admin.compliance.tenantDefaultScope") },
    ...(kbsQuery.data ?? []).map((kb) => ({ value: kb.id, label: kb.name })),
  ];

  const status = statusQuery.data;
  const egress = egressQuery.data;

  return (
    <div className="admin-stack" data-testid="admin-tab-compliance">
      <Card
        title={<Space><SafetyOutlined />{t("admin.compliance.postureTitle")}</Space>}
        extra={(
          <Space wrap>
            <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void refreshAll()}>
              {t("common.refresh")}
            </Button>
            {canAdmin && (
              <Button size="small" shape="round" type="primary" icon={<KeyOutlined />} loading={rotating} onClick={confirmRotateKMS}>
                {t("admin.compliance.kmsRotate")}
              </Button>
            )}
          </Space>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.compliance.postureDescription")}</Typography.Paragraph>
        {statusQuery.isLoading && <LoadingBlock />}
        {statusQuery.error && <QueryFallback error={statusQuery.error} retry={() => void statusQuery.refetch()} />}
        {status && (
          <Descriptions size="small" bordered column={{ xs: 1, md: 2 }}>
            <Descriptions.Item label={t("admin.compliance.cryptoProfileLabel")}>
              <Space wrap>
                <Tag color={status.cryptoProfile === "sm" ? "purple" : "blue"}>
                  {status.cryptoProfile === "sm"
                    ? t("admin.compliance.cryptoProfileSM")
                    : t("admin.compliance.cryptoProfileStandard")}
                </Tag>
                <Typography.Text className="mono-small">{status.credentialCipher}</Typography.Text>
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.sm2SigningLabel")}>
              <Space wrap>
                <Tag color={status.sm2SigningEnabled ? "green" : "default"}>
                  {status.sm2SigningEnabled ? (status.sm2KeyId || "sm2-sm3") : t("admin.compliance.sm2Disabled")}
                </Tag>
                {status.sm2PublicKeyFingerprint && (
                  <Typography.Text className="mono-small">{status.sm2PublicKeyFingerprint}</Typography.Text>
                )}
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.kmsLabel")}>
              <Space wrap>
                <Tag color={status.kmsHealthy ? "green" : "red"}>{status.kmsProvider}</Tag>
                <Typography.Text className="mono-small">{status.kmsKeyId || "-"}</Typography.Text>
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.s3SseLabel")}>
              <Space wrap>
                <Tag color={status.s3SseMode === "none" ? "default" : "green"}>{status.s3SseMode}</Tag>
                {status.objectCipher && status.objectCipher !== "none" && (
                  <Typography.Text className="mono-small">{status.objectCipher}</Typography.Text>
                )}
                {status.s3SseKmsKeyId && <Typography.Text className="mono-small">{status.s3SseKmsKeyId}</Typography.Text>}
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.auditChainLabel")}>
              <Space wrap>
                <Tag color={status.auditChain.lastVerifiedValid === false ? "red" : "green"}>{status.auditChain.algorithm}</Tag>
                {status.auditChain.headSignatureAlg && (
                  <Tag color="purple">{status.auditChain.headSignatureAlg}</Tag>
                )}
                <Typography.Text className="mono-small">seq={status.auditChain.lastSeq}</Typography.Text>
                {status.auditChain.lastVerifiedAt && (
                  <Typography.Text type="secondary">{formatTime(status.auditChain.lastVerifiedAt)}</Typography.Text>
                )}
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.rlsLabel")}>
              <Tag color={status.rlsMode === "enforce" ? "green" : "orange"}>{status.rlsMode}</Tag>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.egressLabel")}>
              <Space wrap>
                <Tag color={status.egressMode === "enforce" ? "green" : status.egressMode === "audit" ? "orange" : "default"}>
                  {status.egressMode}
                </Tag>
                {status.egressRequireTls && <Tag color="blue">HTTPS</Tag>}
                {status.egressDenyPrivate && <Tag color="blue">No-Private-IP</Tag>}
              </Space>
            </Descriptions.Item>
            <Descriptions.Item label={t("admin.compliance.dlpLabel")}>
              <Space wrap>
                <Tag color={status.dlpEnabled ? "green" : "default"}>
                  {status.dlpEnabled ? status.dlpMode : t("admin.compliance.disabled")}
                </Tag>
                {status.dlpKbOverrides > 0 && (
                  <Typography.Text type="secondary">+{status.dlpKbOverrides} KB</Typography.Text>
                )}
              </Space>
            </Descriptions.Item>
          </Descriptions>
        )}
      </Card>

      <Card
        title={<Space><CheckCircleOutlined />{t("admin.compliance.dlpTitle")}</Space>}
        extra={(
          <Button
            size="small"
            shape="round"
            type="primary"
            icon={<SaveOutlined />}
            loading={savingDlp}
            disabled={!dlpQuery.isSuccess || dlpQuery.isError}
            onClick={() => void saveDlpPolicy()}
          >
            {t("common.save")}
          </Button>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.compliance.dlpDescription")}</Typography.Paragraph>
        <Flex vertical gap={12}>
          <Space wrap size={16}>
            <Select
              style={{ minWidth: 220 }}
              value={selectedKbId}
              options={kbOptions}
              onChange={(nextKbId) => {
                dlpDirtyRef.current = false;
                setSelectedKbId(nextKbId);
              }}
            />
            <Space>
              <Switch
                checked={dlpEnabled}
                onChange={(checked) => {
                  dlpDirtyRef.current = true;
                  setDlpEnabled(checked);
                }}
              />
              <Typography.Text>{t("admin.compliance.dlpEnableSwitch")}</Typography.Text>
            </Space>
            <Select
              style={{ width: 160 }}
              value={dlpMode}
              onChange={(v) => {
                dlpDirtyRef.current = true;
                setDlpMode(v);
              }}
              options={[
                { value: "mask", label: t("admin.compliance.dlpModeMask") },
                { value: "block", label: t("admin.compliance.dlpModeBlock") },
                { value: "audit_only", label: t("admin.compliance.dlpModeAudit") },
              ]}
            />
          </Space>
          <Space wrap size={16}>
            <Space><Switch size="small" checked={applyOnIngest} onChange={(checked) => { dlpDirtyRef.current = true; setApplyOnIngest(checked); }} /><Typography.Text>{t("admin.compliance.dlpStageIngest")}</Typography.Text></Space>
            <Space><Switch size="small" checked={applyOnQuery} onChange={(checked) => { dlpDirtyRef.current = true; setApplyOnQuery(checked); }} /><Typography.Text>{t("admin.compliance.dlpStageQuery")}</Typography.Text></Space>
            <Space><Switch size="small" checked={applyOnOutput} onChange={(checked) => { dlpDirtyRef.current = true; setApplyOnOutput(checked); }} /><Typography.Text>{t("admin.compliance.dlpStageOutput")}</Typography.Text></Space>
          </Space>
          <Flex wrap="wrap" gap={8}>
            {builtinRules.map((rule) => (
              <Tag.CheckableTag
                key={rule.id}
                checked={rule.enabled}
                onChange={(checked) => {
                  dlpDirtyRef.current = true;
                  setBuiltinRules((prev) => prev.map((item) => (item.id === rule.id ? { ...item, enabled: checked } : item)));
                }}
              >
                {t(`admin.compliance.dlpRules.${rule.id}`, { defaultValue: rule.id })}
              </Tag.CheckableTag>
            ))}
          </Flex>
          <Card size="small" title={t("admin.compliance.dlpTestTitle")}>
            <Flex vertical gap={8}>
              <Input.TextArea
                rows={2}
                value={sampleText}
                onChange={(e) => setSampleText(e.target.value)}
                placeholder={t("admin.compliance.dlpTestPlaceholder")}
              />
              <Space>
                <Button size="small" icon={<PlayCircleOutlined />} loading={testingDlp} disabled={!sampleText.trim() || !dlpQuery.isSuccess || dlpQuery.isError} onClick={() => void runDlpTest()}>
                  {t("admin.compliance.dlpTestRun")}
                </Button>
              </Space>
              {dlpTestResult && (
                <Alert
                  type={dlpTestResult.blocked ? "error" : dlpTestResult.modified ? "warning" : "success"}
                  showIcon
                  title={
                    dlpTestResult.blocked
                      ? t("admin.compliance.dlpTestBlocked", { count: dlpTestResult.total })
                      : t("admin.compliance.dlpTestDone", { count: dlpTestResult.total })
                  }
                  description={<Typography.Text className="mono-small">{dlpTestResult.text}</Typography.Text>}
                />
              )}
            </Flex>
          </Card>
        </Flex>
      </Card>

      <Card
        title={<Space><GlobalOutlined />{t("admin.compliance.egressTitle")}</Space>}
        extra={(
          <Button
            size="small"
            shape="round"
            type="primary"
            icon={<SaveOutlined />}
            loading={savingEgress}
            disabled={!egressQuery.isSuccess || egressQuery.isError || egressQuery.isLoading}
            onClick={() => void saveEgressPolicy()}
          >
            {t("common.save")}
          </Button>
        )}
      >
        <Typography.Paragraph type="secondary">{t("admin.compliance.egressDescription")}</Typography.Paragraph>
        {egressQuery.isLoading && <LoadingBlock />}
        {egressQuery.error && <QueryFallback error={egressQuery.error} retry={() => void egressQuery.refetch()} />}
        {egress && (
          <Flex vertical gap={12}>
            <Descriptions size="small" bordered column={{ xs: 1, md: 2 }}>
              <Descriptions.Item label={t("admin.compliance.egressDeployMode")}>{egress.deploymentMode}</Descriptions.Item>
              <Descriptions.Item label={t("admin.compliance.egressDeployAllowlist")}>
                {(egress.deploymentAllowlist ?? []).length > 0
                  ? (egress.deploymentAllowlist ?? []).join(", ")
                  : t("admin.compliance.egressDeployAny")}
              </Descriptions.Item>
            </Descriptions>
            <Space wrap size={16}>
              <Space><Switch checked={egressEnabled} onChange={(checked) => { egressDirtyRef.current = true; setEgressEnabled(checked); }} /><Typography.Text>{t("admin.compliance.egressTenantEnable")}</Typography.Text></Space>
              <Space><Switch size="small" checked={egressRequireTls} onChange={(checked) => { egressDirtyRef.current = true; setEgressRequireTls(checked); }} /><Typography.Text>{t("admin.compliance.egressRequireHttps")}</Typography.Text></Space>
              <Space><Switch size="small" checked={egressDenyPrivate} onChange={(checked) => { egressDirtyRef.current = true; setEgressDenyPrivate(checked); }} /><Typography.Text>{t("admin.compliance.egressDenyPrivate")}</Typography.Text></Space>
            </Space>
            <Input.TextArea
              rows={3}
              value={egressHostsText}
              onChange={(e) => {
                egressDirtyRef.current = true;
                setEgressHostsText(e.target.value);
              }}
              placeholder={t("admin.compliance.egressHostsPlaceholder")}
            />
            <Space.Compact style={{ maxWidth: 560 }}>
              <Input
                value={checkUrl}
                onChange={(e) => setCheckUrl(e.target.value)}
                placeholder="https://dashscope.aliyuncs.com/compatible-mode/v1"
              />
              <Button loading={checkingEgress} onClick={() => void runEgressCheck()}>
                {t("admin.compliance.egressCheckBtn")}
              </Button>
            </Space.Compact>
            {egressCheckResult && (
              <Alert
                type={egressCheckResult.allowed ? (egressCheckResult.audited ? "warning" : "success") : "error"}
                showIcon
                title={`${egressCheckResult.allowed ? "ALLOW" : "DENY"} (${egressCheckResult.mode}) — ${egressCheckResult.host || checkUrl}`}
                description={egressCheckResult.reason}
              />
            )}
          </Flex>
        )}
      </Card>

      <MfaSecurityCard active={active} />
    </div>
  );
}
