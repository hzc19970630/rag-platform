import {
  CheckOutlined,
  CopyOutlined,
  KeyOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
} from "@ant-design/icons";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Alert, App, Button, Card, Descriptions, Flex, Input, Modal, Space, Tag, Typography } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { ApiError } from "../api/client";
import { queryKeys } from "../api/hooks";
import {
  confirmMFASetup,
  disableMFA,
  getMFAStatus,
  mfaQueryKeys,
  regenerateMFARecoveryCodes,
  startMFASetup,
  type MFASetupResponse,
} from "../api/mfa";
import { usePermissions } from "../session";
import { copyTextToClipboard } from "../utils/clipboard";
import { formatTime } from "../utils/format";
import { LoadingBlock, QueryFallback } from "./QueryFallback";

export function MfaSecurityCard({ active = true }: { active?: boolean }) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const { me } = usePermissions();

  const isDevIdentity = Boolean(me.developmentIdentity) || me.principal.authSource === "dev";
  const isLocalAuth = me.principal.authSource === "local";

  const statusQuery = useQuery({
    queryKey: mfaQueryKeys.status,
    queryFn: getMFAStatus,
    enabled: active && !isDevIdentity,
  });

  const [setup, setSetup] = useState<MFASetupResponse | null>(null);
  const [setupBusy, setSetupBusy] = useState(false);
  const [confirmCode, setConfirmCode] = useState("");
  const [confirmBusy, setConfirmBusy] = useState(false);
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);
  const [copiedField, setCopiedField] = useState<"secret" | "uri" | "codes" | null>(null);

  const [regenOpen, setRegenOpen] = useState(false);
  const [regenCode, setRegenCode] = useState("");
  const [regenBusy, setRegenBusy] = useState(false);
  const [regenError, setRegenError] = useState("");

  const [disableOpen, setDisableOpen] = useState(false);
  const [disableCode, setDisableCode] = useState("");
  const [disablePassword, setDisablePassword] = useState("");
  const [disableBusy, setDisableBusy] = useState(false);
  const [disableError, setDisableError] = useState("");

  async function refreshStatus() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: mfaQueryKeys.status }),
      queryClient.invalidateQueries({ queryKey: queryKeys.me }),
    ]);
  }

  async function handleCopy(text: string, field: "secret" | "uri" | "codes") {
    const ok = await copyTextToClipboard(text);
    if (ok) {
      setCopiedField(field);
      message.success(t("auth.mfa.copied"));
    } else {
      message.error(t("auth.mfa.copyFailed"));
    }
  }

  function formatMFAError(cause: unknown, fallback: string): string {
    if (cause instanceof ApiError && (cause.status === 401 || cause.code === "unauthenticated")) {
      return fallback;
    }
    return cause instanceof Error ? cause.message : fallback;
  }

  async function handleStartSetup() {
    if (setupBusy) return;
    setSetupBusy(true);
    try {
      const response = await startMFASetup();
      setSetup(response);
      setConfirmCode("");
      setRecoveryCodes(null);
      setCopiedField(null);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("auth.mfa.setupFailed"));
    } finally {
      setSetupBusy(false);
    }
  }

  async function handleConfirmSetup() {
    const trimmed = confirmCode.trim();
    if (!trimmed || confirmBusy) return;
    setConfirmBusy(true);
    try {
      const response = await confirmMFASetup({ code: trimmed });
      setSetup(null);
      setConfirmCode("");
      setRecoveryCodes(response.recoveryCodes ?? []);
      setCopiedField(null);
      message.success(t("auth.mfa.enabledSuccess"));
      await refreshStatus();
    } catch (cause) {
      message.error(formatMFAError(cause, t("auth.mfa.confirmFailed")));
    } finally {
      setConfirmBusy(false);
    }
  }

  async function handleRegenerateCodes() {
    const trimmed = regenCode.trim();
    if (!trimmed || regenBusy) return;
    setRegenBusy(true);
    setRegenError("");
    try {
      const response = await regenerateMFARecoveryCodes({ code: trimmed });
      setRecoveryCodes(response.recoveryCodes ?? []);
      setCopiedField(null);
      setRegenOpen(false);
      setRegenCode("");
      message.success(t("auth.mfa.regenerateSuccess"));
      await refreshStatus();
    } catch (cause) {
      setRegenError(formatMFAError(cause, t("auth.mfa.regenerateFailed")));
    } finally {
      setRegenBusy(false);
    }
  }

  async function handleDisableMFA() {
    const trimmed = disableCode.trim();
    if (!trimmed || (isLocalAuth && !disablePassword) || disableBusy) return;
    setDisableBusy(true);
    setDisableError("");
    try {
      await disableMFA({
        code: trimmed,
        ...(isLocalAuth ? { currentPassword: disablePassword } : {}),
      });
      setDisableOpen(false);
      setDisableCode("");
      setDisablePassword("");
      setRecoveryCodes(null);
      setSetup(null);
      setCopiedField(null);
      message.success(t("auth.mfa.disableSuccess"));
      await refreshStatus();
    } catch (cause) {
      setDisableError(formatMFAError(cause, t("auth.mfa.disableFailed")));
    } finally {
      setDisableBusy(false);
    }
  }

  const status = statusQuery.data;
  const enabled = Boolean(status?.enabled);
  const required = Boolean(status?.required);
  const recoveryCodesRemaining = status?.recoveryCodesRemaining ?? 0;

  return (
    <Card
      data-testid="mfa-security-card"
      title={<Space><SafetyCertificateOutlined />{t("auth.mfa.cardTitle")}</Space>}
      extra={!isDevIdentity ? (
        <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void statusQuery.refetch()}>
          {t("common.refresh")}
        </Button>
      ) : undefined}
    >
      <Typography.Paragraph type="secondary">{t("auth.mfa.cardDesc")}</Typography.Paragraph>

      {isDevIdentity ? (
        <Alert type="info" showIcon title={t("auth.mfa.devUnavailable")} />
      ) : (
        <Flex vertical gap={12}>
          {statusQuery.isLoading && <LoadingBlock />}
          {statusQuery.error && <QueryFallback error={statusQuery.error} retry={() => void statusQuery.refetch()} />}
          {status && (
            <>
              <Descriptions size="small" bordered column={{ xs: 1, md: 3 }}>
                <Descriptions.Item label={t("auth.mfa.statusLabel")}>
                  <Space wrap>
                    <Tag color={enabled ? "green" : "default"} data-testid="mfa-status-tag">
                      {enabled ? t("auth.mfa.statusEnabled") : t("auth.mfa.statusDisabled")}
                    </Tag>
                    {required && <Tag color="orange">{t("auth.mfa.requiredTag")}</Tag>}
                  </Space>
                </Descriptions.Item>
                <Descriptions.Item label={t("auth.mfa.enrolledAtLabel")}>
                  {status.enrolledAt ? formatTime(status.enrolledAt) : "-"}
                </Descriptions.Item>
                <Descriptions.Item label={t("auth.mfa.recoveryRemainingLabel")}>
                  {enabled ? recoveryCodesRemaining : "-"}
                </Descriptions.Item>
              </Descriptions>

              <Space wrap>
                {!enabled && !setup && (
                  <Button
                    type="primary"
                    size="small"
                    icon={<SafetyCertificateOutlined />}
                    loading={setupBusy}
                    onClick={() => void handleStartSetup()}
                    data-testid="mfa-setup-btn"
                  >
                    {t("auth.mfa.enableBtn")}
                  </Button>
                )}
                {enabled && (
                  <>
                    <Button
                      size="small"
                      icon={<KeyOutlined />}
                      onClick={() => {
                        setRegenCode("");
                        setRegenError("");
                        setRegenOpen(true);
                      }}
                      data-testid="mfa-regenerate-open-btn"
                    >
                      {t("auth.mfa.regenerateBtn")}
                    </Button>
                    <Button
                      danger
                      size="small"
                      icon={<StopOutlined />}
                      onClick={() => {
                        setDisableCode("");
                        setDisablePassword("");
                        setDisableError("");
                        setDisableOpen(true);
                      }}
                      data-testid="mfa-disable-open-btn"
                    >
                      {t("auth.mfa.disableBtn")}
                    </Button>
                  </>
                )}
              </Space>
            </>
          )}

          {setup && (
            <Card size="small" title={t("auth.mfa.title")} data-testid="mfa-setup-panel">
              <Flex vertical gap={12}>
                <Alert type="info" showIcon title={t("auth.mfa.setupInstructions")} />
                <Descriptions size="small" bordered column={1}>
                  <Descriptions.Item label={t("auth.mfa.issuerLabel")}>{setup.issuer}</Descriptions.Item>
                  <Descriptions.Item label={t("auth.mfa.accountLabel")}>{setup.accountName}</Descriptions.Item>
                  <Descriptions.Item label={t("auth.mfa.secretLabel")}>
                    <Space wrap>
                      <Typography.Text code data-testid="mfa-setup-secret">{setup.secret}</Typography.Text>
                      <Button
                        size="small"
                        icon={copiedField === "secret" ? <CheckOutlined /> : <CopyOutlined />}
                        onClick={() => void handleCopy(setup.secret, "secret")}
                      >
                        {copiedField === "secret" ? t("auth.mfa.copied") : t("auth.mfa.copySecret")}
                      </Button>
                    </Space>
                  </Descriptions.Item>
                  <Descriptions.Item label={t("auth.mfa.otpauthLabel")}>
                    <Space orientation="vertical" size={4} style={{ width: "100%" }}>
                      <Typography.Text code style={{ wordBreak: "break-all" }} data-testid="mfa-setup-uri">
                        {setup.otpauthUri}
                      </Typography.Text>
                      <Button
                        size="small"
                        icon={copiedField === "uri" ? <CheckOutlined /> : <CopyOutlined />}
                        onClick={() => void handleCopy(setup.otpauthUri, "uri")}
                      >
                        {copiedField === "uri" ? t("auth.mfa.copied") : t("auth.mfa.copyUri")}
                      </Button>
                    </Space>
                  </Descriptions.Item>
                </Descriptions>
                <Space wrap>
                  <Input
                    style={{ width: 220 }}
                    value={confirmCode}
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    placeholder={t("auth.mfa.totpCodePlaceholder")}
                    onChange={(event) => setConfirmCode(event.target.value)}
                    data-testid="mfa-confirm-code-input"
                  />
                  <Button
                    type="primary"
                    loading={confirmBusy}
                    disabled={!confirmCode.trim()}
                    onClick={() => void handleConfirmSetup()}
                    data-testid="mfa-confirm-btn"
                  >
                    {t("auth.mfa.confirmSubmit")}
                  </Button>
                  <Button
                    onClick={() => {
                      setSetup(null);
                      setConfirmCode("");
                      setCopiedField(null);
                    }}
                    disabled={confirmBusy}
                  >
                    {t("common.cancel")}
                  </Button>
                </Space>
              </Flex>
            </Card>
          )}

          {recoveryCodes && (
            <Card size="small" title={t("auth.mfa.recoveryTitle")} data-testid="mfa-recovery-codes">
              <Flex vertical gap={12}>
                <Alert type="warning" showIcon title={t("auth.mfa.recoveryWarning")} />
                <div
                  style={{
                    display: "grid",
                    gridTemplateColumns: "repeat(auto-fill, minmax(140px, 1fr))",
                    gap: 8,
                  }}
                >
                  {recoveryCodes.map((code) => (
                    <Tag key={code} style={{ margin: 0, textAlign: "center", fontFamily: "monospace" }}>
                      {code}
                    </Tag>
                  ))}
                </div>
                <Space wrap>
                  <Button
                    size="small"
                    icon={copiedField === "codes" ? <CheckOutlined /> : <CopyOutlined />}
                    onClick={() => void handleCopy(recoveryCodes.join("\n"), "codes")}
                  >
                    {copiedField === "codes" ? t("auth.mfa.copied") : t("auth.mfa.copyRecoveryCodes")}
                  </Button>
                  <Button
                    size="small"
                    onClick={() => {
                      setRecoveryCodes(null);
                      setCopiedField(null);
                    }}
                  >
                    {t("auth.mfa.dismissCodes")}
                  </Button>
                </Space>
              </Flex>
            </Card>
          )}
        </Flex>
      )}

      <Modal
        open={regenOpen}
        title={t("auth.mfa.regenerateTitle")}
        okText={t("auth.mfa.regenerateSubmit")}
        cancelText={t("common.cancel")}
        confirmLoading={regenBusy}
        closable={!regenBusy}
        mask={{ closable: !regenBusy }}
        keyboard={!regenBusy}
        cancelButtonProps={{ disabled: regenBusy }}
        onCancel={() => { if (!regenBusy) setRegenOpen(false); }}
        onOk={() => void handleRegenerateCodes()}
        okButtonProps={{ disabled: !regenCode.trim() }}
      >
        <Flex vertical gap={12}>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
            {t("auth.mfa.regenerateDesc")}
          </Typography.Paragraph>
          <label className="field-label">
            <span>{t("auth.mfa.totpCodeLabel")}</span>
            <Input
              value={regenCode}
              inputMode="numeric"
              autoComplete="one-time-code"
              placeholder={t("auth.mfa.totpCodePlaceholder")}
              onChange={(event) => setRegenCode(event.target.value)}
              data-testid="mfa-regenerate-code-input"
            />
          </label>
          {regenError && <Alert type="error" showIcon title={regenError} />}
        </Flex>
      </Modal>

      <Modal
        open={disableOpen}
        title={t("auth.mfa.disableTitle")}
        okText={t("auth.mfa.disableSubmit")}
        cancelText={t("common.cancel")}
        confirmLoading={disableBusy}
        closable={!disableBusy}
        mask={{ closable: !disableBusy }}
        keyboard={!disableBusy}
        cancelButtonProps={{ disabled: disableBusy }}
        onCancel={() => { if (!disableBusy) setDisableOpen(false); }}
        onOk={() => void handleDisableMFA()}
        okButtonProps={{ danger: true, disabled: !disableCode.trim() || (isLocalAuth && !disablePassword) }}
      >
        <Flex vertical gap={12}>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
            {t("auth.mfa.disableDesc")}
          </Typography.Paragraph>
          {required && <Alert type="warning" showIcon title={t("auth.mfa.disableRequiredWarning")} />}
          {isLocalAuth && (
            <label className="field-label">
              <span>{t("auth.currentPassword")}</span>
              <Input.Password
                value={disablePassword}
                autoComplete="current-password"
                placeholder={t("auth.currentPassword")}
                onChange={(event) => setDisablePassword(event.target.value)}
                data-testid="mfa-disable-password-input"
              />
            </label>
          )}
          <label className="field-label">
            <span>{t("auth.mfa.codeLabel")}</span>
            <Input
              value={disableCode}
              autoComplete="one-time-code"
              placeholder={t("auth.mfa.codePlaceholder")}
              onChange={(event) => setDisableCode(event.target.value)}
              data-testid="mfa-disable-code-input"
            />
          </label>
          {disableError && <Alert type="error" showIcon title={disableError} />}
        </Flex>
      </Modal>
    </Card>
  );
}
