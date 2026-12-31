import {
  ArrowRightOutlined,
  AuditOutlined,
  CheckOutlined,
  DesktopOutlined,
  FileSearchOutlined,
  GlobalOutlined,
  MoonOutlined,
  SafetyCertificateOutlined,
  SunOutlined,
} from "@ant-design/icons";
import { Alert, Button, Card, Divider, Dropdown, Flex, Input, Space, Spin, Tooltip, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Navigate, useLocation, useNavigate } from "react-router-dom";
import { api, apiBase, ApiError, jsonInit } from "../api/client";
import { queryKeys, useAuthConfig, useMe } from "../api/hooks";
import { verifyMFAChallenge, type LoginChallengeResponse } from "../api/mfa";
import { usePreferences, type Language, type ThemeMode } from "../store/preferences";

export function resolvePostLoginRedirect(from: unknown, fallback = "/knowledge-bases"): string {
  if (typeof from !== "string") return fallback;
  const trimmed = from.trim();
  if (!trimmed.startsWith("/") || trimmed.startsWith("//") || trimmed.startsWith("/\\")) {
    return fallback;
  }
  if (/[\u0000-\u001f\u007f]/.test(trimmed)) return fallback;
  const pathPart = trimmed.split(/[?#]/, 1)[0];
  if (pathPart.includes("\\")) return fallback;
  try {
    const parsed = new URL(trimmed, "https://app.local");
    if (parsed.origin !== "https://app.local") return fallback;
    if (!parsed.pathname.startsWith("/") || parsed.pathname.startsWith("//")) return fallback;
    const normalizedPath = parsed.pathname.toLowerCase();
    if (normalizedPath === "/login" || normalizedPath.startsWith("/login/")) return fallback;
    return `${parsed.pathname}${parsed.search}${parsed.hash}`;
  } catch {
    return fallback;
  }
}

export function LoginPage() {
  const { t } = useTranslation();
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const redirectTo = resolvePostLoginRedirect((location.state as { from?: unknown } | null)?.from);
  const mfaQueryRequired = new URLSearchParams(location.search).get("mfa") === "required";
  const authConfig = useAuthConfig();
  const me = useMe();
  const themeMode = usePreferences((state) => state.themeMode);
  const setThemeMode = usePreferences((state) => state.setThemeMode);
  const language = usePreferences((state) => state.language);
  const setLanguage = usePreferences((state) => state.setLanguage);
  const [ldapUsername, setLdapUsername] = useState("");
  const [ldapPassword, setLdapPassword] = useState("");
  const [ldapBusy, setLdapBusy] = useState(false);
  const [ldapError, setLdapError] = useState("");
  const [localEmail, setLocalEmail] = useState("");
  const [localPassword, setLocalPassword] = useState("");
  const [localBusy, setLocalBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const [mfaChallengeActive, setMfaChallengeActive] = useState(() => mfaQueryRequired);
  const [mfaChallengeToken, setMfaChallengeToken] = useState("");
  const [mfaCode, setMfaCode] = useState("");
  const [mfaBusy, setMfaBusy] = useState(false);
  const [mfaError, setMfaError] = useState("");

  useEffect(() => {
    if (mfaQueryRequired) {
      setMfaChallengeActive(true);
    }
  }, [mfaQueryRequired]);

  function startMFAChallenge(challengeToken: string) {
    setMfaChallengeActive(true);
    setMfaChallengeToken(challengeToken);
    setMfaCode("");
    setMfaError("");
    setLdapPassword("");
    setLocalPassword("");
  }

  function cancelMFAChallenge() {
    setMfaChallengeActive(false);
    setMfaChallengeToken("");
    setMfaCode("");
    setMfaError("");
    if (mfaQueryRequired) {
      const nextParams = new URLSearchParams(location.search);
      nextParams.delete("mfa");
      const nextSearch = nextParams.toString();
      navigate(
        { pathname: location.pathname, search: nextSearch ? `?${nextSearch}` : "" },
        { replace: true, state: location.state },
      );
    }
  }

  async function ldapLogin(event: React.FormEvent) {
    event.preventDefault();
    if (!ldapUsername.trim() || !ldapPassword || ldapBusy) return;
    setLdapBusy(true);
    setLdapError("");
    try {
      const response = await api<LoginChallengeResponse>(
        "/auth/ldap/login",
        jsonInit({ username: ldapUsername.trim(), password: ldapPassword }),
      );
      if (response?.mfaRequired) {
        startMFAChallenge(response.mfaChallengeToken ?? "");
        return;
      }
      window.location.assign(redirectTo);
    } catch (cause) {
      setLdapError(cause instanceof Error ? cause.message : t("auth.ldapFailed"));
    } finally {
      setLdapBusy(false);
    }
  }

  async function localLogin(event: React.FormEvent) {
    event.preventDefault();
    if (!localEmail.trim() || !localPassword || localBusy) return;
    setLocalBusy(true);
    setLocalError("");
    try {
      const response = await api<LoginChallengeResponse>(
        "/auth/local/login",
        jsonInit({ email: localEmail.trim(), password: localPassword }),
      );
      if (response?.mfaRequired) {
        startMFAChallenge(response.mfaChallengeToken ?? "");
        return;
      }
      window.location.assign(redirectTo);
    } catch (cause) {
      setLocalError(cause instanceof Error ? cause.message : t("auth.localFailed"));
    } finally {
      setLocalBusy(false);
    }
  }

  async function submitMFAVerify(event: React.FormEvent) {
    event.preventDefault();
    const trimmed = mfaCode.trim();
    if (!mfaChallengeActive || !trimmed || mfaBusy) return;
    setMfaBusy(true);
    setMfaError("");
    try {
      await verifyMFAChallenge({ challengeToken: mfaChallengeToken, code: trimmed });
      await queryClient.invalidateQueries({ queryKey: queryKeys.me });
      window.location.assign(redirectTo);
    } catch (cause) {
      if (cause instanceof ApiError && (cause.status === 401 || cause.code === "unauthenticated")) {
        setMfaError(t("auth.mfa.verifyFailed"));
      } else {
        setMfaError(cause instanceof Error ? cause.message : t("auth.mfa.verifyFailed"));
      }
    } finally {
      setMfaBusy(false);
    }
  }

  if (me.isLoading) {
    return <div className="login-shell"><Spin size="large" /></div>;
  }
  if (me.data) return <Navigate to={redirectTo} replace />;
  const meErrorStatus = me.error instanceof ApiError ? me.error.status : 0;
  const showMeError = Boolean(me.error) && meErrorStatus !== 401;
  const themeIcon = themeMode === "dark" ? <MoonOutlined /> : themeMode === "light" ? <SunOutlined /> : <DesktopOutlined />;

  return (
    <main className="login-shell">
      <div className="login-utility-bar">
        <Dropdown
          trigger={["click"]}
          placement="bottomRight"
          menu={{
            items: [
              { key: "light", icon: <SunOutlined />, label: t("theme.light", { defaultValue: "浅色" }), extra: themeMode === "light" ? <CheckOutlined aria-hidden="true" /> : undefined },
              { key: "dark", icon: <MoonOutlined />, label: t("theme.dark", { defaultValue: "深色" }), extra: themeMode === "dark" ? <CheckOutlined aria-hidden="true" /> : undefined },
              { key: "system", icon: <DesktopOutlined />, label: t("theme.system", { defaultValue: "跟随系统" }), extra: themeMode === "system" ? <CheckOutlined aria-hidden="true" /> : undefined },
            ],
            onClick: ({ key }) => setThemeMode(key as ThemeMode),
          }}
        >
          <Tooltip title={t("theme.label", { defaultValue: "主题" })}>
            <Button type="text" size="small" aria-label={t("theme.label", { defaultValue: "Theme" })} icon={themeIcon} />
          </Tooltip>
        </Dropdown>
        <Dropdown
          trigger={["click"]}
          placement="bottomRight"
          menu={{
            items: [
              { key: "zh-CN", label: "简体中文", extra: language === "zh-CN" ? <CheckOutlined aria-hidden="true" /> : undefined },
              { key: "en-US", label: "English", extra: language === "en-US" ? <CheckOutlined aria-hidden="true" /> : undefined },
            ],
            onClick: ({ key }) => setLanguage(key as Language),
          }}
        >
          <Tooltip title={t("language.label", { defaultValue: "语言" })}>
            <Button type="text" size="small" aria-label={t("language.label", { defaultValue: "Language" })} icon={<GlobalOutlined />} />
          </Tooltip>
        </Dropdown>
      </div>

      <div className="login-brand">
        <div className="brand-mark large" aria-hidden="true">R</div>
        <Typography.Title>{t("brand")}</Typography.Title>
        <Typography.Paragraph className="login-tagline">{t("login.tagline")}</Typography.Paragraph>
        <div className="login-points">
          <div className="login-point-card">
            <span className="login-point-icon" aria-hidden="true"><SafetyCertificateOutlined /></span>
            <span>{t("login.pointGoverned")}</span>
          </div>
          <div className="login-point-card">
            <span className="login-point-icon" aria-hidden="true"><FileSearchOutlined /></span>
            <span>{t("login.pointEvidence")}</span>
          </div>
          <div className="login-point-card">
            <span className="login-point-icon" aria-hidden="true"><AuditOutlined /></span>
            <span>{t("login.pointAudit")}</span>
          </div>
        </div>
      </div>

      <Card className="login-panel" variant="borderless">
        {mfaChallengeActive ? (
          <>
            <Typography.Title level={2}>{t("auth.mfa.verifyTitle")}</Typography.Title>
            <Typography.Paragraph type="secondary">{t("auth.mfa.verifyDesc")}</Typography.Paragraph>
            <form onSubmit={(event) => void submitMFAVerify(event)} data-testid="mfa-verify-form">
              <Space orientation="vertical" size={12} style={{ width: "100%" }}>
                <div className="login-form-group">
                  <label htmlFor="mfa-code" className="login-field-label">{t("auth.mfa.codeLabel")}</label>
                  <Input
                    id="mfa-code"
                    value={mfaCode}
                    autoComplete="one-time-code"
                    placeholder={t("auth.mfa.codePlaceholder")}
                    onChange={(event) => setMfaCode(event.target.value)}
                    data-testid="mfa-code-input"
                  />
                </div>
                {mfaError && <Alert type="error" showIcon title={mfaError} />}
                <Button
                  type="primary"
                  htmlType="submit"
                  block
                  loading={mfaBusy}
                  disabled={!mfaCode.trim()}
                  data-testid="mfa-verify-submit"
                >
                  {t("auth.mfa.verifySubmit")}
                </Button>
                <Button
                  block
                  onClick={cancelMFAChallenge}
                  disabled={mfaBusy}
                  data-testid="mfa-back-btn"
                >
                  {t("auth.mfa.backToSignIn")}
                </Button>
              </Space>
            </form>
          </>
        ) : (
          <>
            <Typography.Title level={2}>{t("auth.title")}</Typography.Title>
            <Typography.Paragraph type="secondary">{t("auth.description")}</Typography.Paragraph>
            {showMeError && (
              <Alert type="error" showIcon title={me.error instanceof Error ? me.error.message : t("common.networkError")} className="settings-alert" />
            )}
            {authConfig.isLoading && <Flex justify="center" className="login-loading"><Spin /></Flex>}
            {authConfig.data?.oidcEnabled && (
              <Button type="primary" size="large" block href={`${apiBase}/auth/oidc/login`} icon={<ArrowRightOutlined />}>
                {t("auth.oidc")}
              </Button>
            )}
            {authConfig.data && !authConfig.data.oidcEnabled && !authConfig.data.ldapEnabled && !authConfig.data.localAdminEnabled && (
              <Alert type="warning" showIcon title={t("auth.oidcDisabled")} />
            )}
            {authConfig.data?.ldapEnabled && (
              <>
                <Divider />
                <Typography.Paragraph type="secondary">{t("auth.ldapHint")}</Typography.Paragraph>
                <form onSubmit={(event) => void ldapLogin(event)}>
                  <Space orientation="vertical" size={12} style={{ width: "100%" }}>
                    <div className="login-form-group">
                      <label htmlFor="ldap-username" className="login-field-label">{t("auth.username")}</label>
                      <Input
                        id="ldap-username"
                        value={ldapUsername}
                        autoComplete="username"
                        placeholder={t("auth.username")}
                        onChange={(event) => setLdapUsername(event.target.value)}
                      />
                    </div>
                    <div className="login-form-group">
                      <label htmlFor="ldap-password" className="login-field-label">{t("auth.password")}</label>
                      <Input.Password
                        id="ldap-password"
                        value={ldapPassword}
                        autoComplete="current-password"
                        placeholder={t("auth.password")}
                        onChange={(event) => setLdapPassword(event.target.value)}
                      />
                    </div>
                    {ldapError && <Alert type="error" showIcon title={ldapError} />}
                    <Button
                      type="primary"
                      htmlType="submit"
                      block
                      loading={ldapBusy}
                      disabled={!ldapUsername.trim() || !ldapPassword}
                    >
                      {t("auth.ldapLogin")}
                    </Button>
                  </Space>
                </form>
              </>
            )}
            {authConfig.data?.localAdminEnabled && (
              <>
                {(authConfig.data.oidcEnabled || authConfig.data.ldapEnabled) && <Divider />}
                <Typography.Paragraph type="secondary">{t("auth.localHint")}</Typography.Paragraph>
                <form onSubmit={(event) => void localLogin(event)} data-testid="local-admin-login-form">
                  <Space orientation="vertical" size={12} style={{ width: "100%" }}>
                    <div className="login-form-group">
                      <label htmlFor="local-admin-email" className="login-field-label">{t("auth.localEmail")}</label>
                      <Input
                        id="local-admin-email"
                        type="email"
                        value={localEmail}
                        autoComplete="username"
                        placeholder={t("auth.localEmail")}
                        onChange={(event) => setLocalEmail(event.target.value)}
                      />
                    </div>
                    <div className="login-form-group">
                      <label htmlFor="local-admin-password" className="login-field-label">{t("auth.password")}</label>
                      <Input.Password
                        id="local-admin-password"
                        value={localPassword}
                        autoComplete="current-password"
                        placeholder={t("auth.password")}
                        onChange={(event) => setLocalPassword(event.target.value)}
                      />
                    </div>
                    {localError && <Alert type="error" showIcon title={localError} />}
                    <Button
                      type="primary"
                      htmlType="submit"
                      block
                      loading={localBusy}
                      disabled={!localEmail.trim() || !localPassword}
                      data-testid="local-admin-login-submit"
                    >
                      {t("auth.localLogin")}
                    </Button>
                  </Space>
                </form>
              </>
            )}
            {authConfig.data?.devAuthEnabled && (
              <>
                <Divider />
                <Typography.Paragraph type="secondary">{t("auth.devHint")}</Typography.Paragraph>
                <Button data-testid="login-dev-continue" block href={redirectTo} onClick={(event) => { event.preventDefault(); window.location.assign(redirectTo); }}>
                  {t("login.continueDev")}
                </Button>
              </>
            )}
            {authConfig.error && <Alert type="error" showIcon title={authConfig.error instanceof Error ? authConfig.error.message : t("common.networkError")} className="settings-alert" />}
          </>
        )}
      </Card>
    </main>
  );
}
