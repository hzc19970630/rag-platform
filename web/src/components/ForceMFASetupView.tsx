import { CheckOutlined, CopyOutlined, LogoutOutlined, SafetyCertificateOutlined } from "@ant-design/icons";
import { Alert, Button, Card, Descriptions, Input, Space, Tag, Typography } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, ApiError } from "../api/client";
import { confirmMFASetup, startMFASetup, type MFASetupResponse } from "../api/mfa";
import { copyTextToClipboard } from "../utils/clipboard";

export function ForceMFASetupView(props: { onCompleted: () => Promise<void> | void }) {
  const { t } = useTranslation();
  const [setup, setSetup] = useState<MFASetupResponse | null>(null);
  const [code, setCode] = useState("");
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [continuing, setContinuing] = useState(false);
  const [error, setError] = useState("");
  const [copiedField, setCopiedField] = useState<"secret" | "uri" | "codes" | null>(null);

  async function handleCopy(text: string, field: "secret" | "uri" | "codes") {
    const ok = await copyTextToClipboard(text);
    if (ok) {
      setCopiedField(field);
    } else {
      setError(t("auth.mfa.copyFailed"));
    }
  }

  async function handleStartSetup() {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      const response = await startMFASetup();
      setSetup(response);
      setCode("");
      setCopiedField(null);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("auth.mfa.setupFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function handleConfirm(event: React.FormEvent) {
    event.preventDefault();
    const trimmed = code.trim();
    if (!trimmed || busy) return;
    setBusy(true);
    setError("");
    try {
      const response = await confirmMFASetup({ code: trimmed });
      setRecoveryCodes(response.recoveryCodes ?? []);
      setSetup(null);
      setCode("");
      setCopiedField(null);
    } catch (cause) {
      if (cause instanceof ApiError && (cause.status === 401 || cause.code === "unauthenticated")) {
        setError(t("auth.mfa.confirmFailed"));
      } else {
        setError(cause instanceof Error ? cause.message : t("auth.mfa.confirmFailed"));
      }
    } finally {
      setBusy(false);
    }
  }

  async function handleContinue() {
    if (continuing) return;
    setContinuing(true);
    setError("");
    try {
      await props.onCompleted();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("common.requestFailed"));
    } finally {
      setContinuing(false);
    }
  }

  async function logout() {
    try {
      await api("/auth/logout", { method: "POST" });
    } catch {
      // Ignore network errors while clearing session; redirect back to login.
    }
    window.location.assign("/login");
  }

  return (
    <main className="login-shell" data-testid="force-mfa-setup-view">
      <Card className="login-panel" variant="borderless" style={{ maxWidth: 520, width: "100%" }}>
        <Space orientation="vertical" size={12} style={{ width: "100%" }}>
          <Typography.Title level={3} style={{ marginBottom: 0 }}>
            <SafetyCertificateOutlined style={{ marginRight: 8 }} />
            {t("auth.mfa.forceTitle")}
          </Typography.Title>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 4 }}>
            {t("auth.mfa.forceDesc")}
          </Typography.Paragraph>

          {recoveryCodes ? (
            <Space orientation="vertical" size={12} style={{ width: "100%" }}>
              <Alert
                type="warning"
                showIcon
                title={t("auth.mfa.recoveryTitle")}
                description={t("auth.mfa.recoveryWarning")}
              />
              <div
                data-testid="force-mfa-recovery-codes"
                style={{
                  display: "grid",
                  gridTemplateColumns: "repeat(2, minmax(0, 1fr))",
                  gap: 8,
                  padding: 12,
                  borderRadius: 8,
                  border: "1px solid var(--ant-color-border, #d9d9d9)",
                }}
              >
                {recoveryCodes.map((item) => (
                  <Tag key={item} style={{ margin: 0, textAlign: "center", fontFamily: "monospace" }}>
                    {item}
                  </Tag>
                ))}
              </div>
              <Button
                block
                icon={copiedField === "codes" ? <CheckOutlined /> : <CopyOutlined />}
                onClick={() => void handleCopy(recoveryCodes.join("\n"), "codes")}
                data-testid="force-mfa-copy-codes-btn"
              >
                {copiedField === "codes" ? t("auth.mfa.copied") : t("auth.mfa.copyRecoveryCodes")}
              </Button>
              {error && <Alert type="error" showIcon title={error} />}
              <Button
                type="primary"
                block
                loading={continuing}
                onClick={() => void handleContinue()}
                data-testid="force-mfa-continue-btn"
              >
                {t("auth.mfa.continueWorkspace")}
              </Button>
            </Space>
          ) : setup ? (
            <form onSubmit={(event) => void handleConfirm(event)} data-testid="force-mfa-confirm-form">
              <Space orientation="vertical" size={12} style={{ width: "100%" }}>
                <Alert type="info" showIcon title={t("auth.mfa.setupInstructions")} />
                <Descriptions size="small" bordered column={1}>
                  <Descriptions.Item label={t("auth.mfa.issuerLabel")}>
                    {setup.issuer}
                  </Descriptions.Item>
                  <Descriptions.Item label={t("auth.mfa.accountLabel")}>
                    {setup.accountName}
                  </Descriptions.Item>
                  <Descriptions.Item label={t("auth.mfa.secretLabel")}>
                    <Space wrap>
                      <Typography.Text code data-testid="force-mfa-secret">
                        {setup.secret}
                      </Typography.Text>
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
                      <Typography.Text
                        code
                        style={{ wordBreak: "break-all" }}
                        data-testid="force-mfa-otpauth-uri"
                      >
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
                <div className="login-form-group">
                  <label htmlFor="force-mfa-code" className="login-field-label">
                    {t("auth.mfa.totpCodeLabel")}
                  </label>
                  <Input
                    id="force-mfa-code"
                    value={code}
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    placeholder={t("auth.mfa.totpCodePlaceholder")}
                    onChange={(event) => setCode(event.target.value)}
                    data-testid="force-mfa-code-input"
                  />
                </div>
                {error && <Alert type="error" showIcon title={error} />}
                <Button
                  type="primary"
                  htmlType="submit"
                  block
                  loading={busy}
                  disabled={!code.trim()}
                  data-testid="force-mfa-confirm-btn"
                >
                  {t("auth.mfa.confirmSubmit")}
                </Button>
              </Space>
            </form>
          ) : (
            <Space orientation="vertical" size={12} style={{ width: "100%" }}>
              {error && <Alert type="error" showIcon title={error} />}
              <Button
                type="primary"
                block
                loading={busy}
                onClick={() => void handleStartSetup()}
                data-testid="force-mfa-start-btn"
              >
                {t("auth.mfa.startSetup")}
              </Button>
            </Space>
          )}

          <Button
            block
            icon={<LogoutOutlined />}
            onClick={() => void logout()}
            disabled={busy || continuing}
            data-testid="force-mfa-logout-btn"
          >
            {t("auth.logout")}
          </Button>
        </Space>
      </Card>
    </main>
  );
}
