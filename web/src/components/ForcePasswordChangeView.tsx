import { LockOutlined, LogoutOutlined } from "@ant-design/icons";
import { Alert, Button, Card, Input, Space, Typography } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../api/client";

export function ForcePasswordChangeView(props: { onCompleted: () => Promise<void> | void }) {
  const { t } = useTranslation();
  const [currentPassword, setCurrentPassword] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (busy) return;
    if (newPassword.length < 12) {
      setError(t("auth.passwordTooShort"));
      return;
    }
    if (newPassword !== confirmPassword) {
      setError(t("auth.passwordMismatch"));
      return;
    }
    setBusy(true);
    setError("");
    try {
      await api("/auth/local/change-password", jsonInit({
        currentPassword,
        newPassword,
      }));
      setCurrentPassword("");
      setNewPassword("");
      setConfirmPassword("");
      await props.onCompleted();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("auth.changePasswordFailed"));
    } finally {
      setBusy(false);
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
    <main className="login-shell" data-testid="force-password-change-view">
      <Card className="login-panel" variant="borderless" style={{ maxWidth: 460, width: "100%" }}>
        <Space orientation="vertical" size={12} style={{ width: "100%" }}>
          <Typography.Title level={3} style={{ marginBottom: 0 }}>
            <LockOutlined style={{ marginRight: 8 }} />
            {t("auth.forcePasswordTitle")}
          </Typography.Title>
          <Typography.Paragraph type="secondary" style={{ marginBottom: 4 }}>
            {t("auth.forcePasswordDesc")}
          </Typography.Paragraph>
          <Alert type="info" showIcon title={t("auth.passwordRuleHint")} />
          <form onSubmit={(event) => void submit(event)}>
            <Space orientation="vertical" size={12} style={{ width: "100%" }}>
              <div className="login-form-group">
                <label htmlFor="force-current-password" className="login-field-label">
                  {t("auth.currentPassword")}
                </label>
                <Input.Password
                  id="force-current-password"
                  value={currentPassword}
                  autoComplete="current-password"
                  placeholder={t("auth.currentPassword")}
                  onChange={(event) => setCurrentPassword(event.target.value)}
                />
              </div>
              <div className="login-form-group">
                <label htmlFor="force-new-password" className="login-field-label">
                  {t("auth.newPassword")}
                </label>
                <Input.Password
                  id="force-new-password"
                  value={newPassword}
                  autoComplete="new-password"
                  placeholder={t("auth.newPassword")}
                  onChange={(event) => setNewPassword(event.target.value)}
                />
              </div>
              <div className="login-form-group">
                <label htmlFor="force-confirm-password" className="login-field-label">
                  {t("auth.confirmPassword")}
                </label>
                <Input.Password
                  id="force-confirm-password"
                  value={confirmPassword}
                  autoComplete="new-password"
                  placeholder={t("auth.confirmPassword")}
                  onChange={(event) => setConfirmPassword(event.target.value)}
                />
              </div>
              {error && <Alert type="error" showIcon title={error} />}
              <Button
                type="primary"
                htmlType="submit"
                block
                loading={busy}
                disabled={!currentPassword || !newPassword || !confirmPassword}
                data-testid="force-password-submit"
              >
                {t("auth.changePasswordSubmit")}
              </Button>
              <Button block icon={<LogoutOutlined />} onClick={() => void logout()} disabled={busy}>
                {t("auth.logout")}
              </Button>
            </Space>
          </form>
        </Space>
      </Card>
    </main>
  );
}
