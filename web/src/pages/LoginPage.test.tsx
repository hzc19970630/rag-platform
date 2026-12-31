import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { friendlyApiMessage } from "../api/errorMessages";
import { ForceMFASetupView } from "../components/ForceMFASetupView";
import { ForcePasswordChangeView } from "../components/ForcePasswordChangeView";
import { MfaSecurityCard } from "../components/MfaSecurityCard";
import i18n from "../i18n";
import { SessionProvider } from "../session";
import { meWith } from "../test/fixtures";
import { AUDIT_ACTION_VALUES } from "../utils/enums";
import { LoginPage, resolvePostLoginRedirect } from "./LoginPage";

function renderLogin(initialEntries: Array<string | { pathname: string; search?: string; state?: unknown }> = ["/login"]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={initialEntries}>
        <LoginPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("ldap login form", () => {
  it("renders the directory form when LDAP is enabled and hides local admin login when disabled", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: true,
          scimEnabled: false,
          localAdminEnabled: false,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    renderLogin();

    expect(await screen.findByPlaceholderText(i18n.t("auth.username"))).toBeInTheDocument();
    expect(screen.getByPlaceholderText(i18n.t("auth.password"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: i18n.t("auth.ldapLogin") })).toBeInTheDocument();
    expect(screen.queryByTestId("local-admin-login-form")).not.toBeInTheDocument();
  });

  it("renders the break-glass local admin form only when localAdminEnabled is true", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: true,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    renderLogin();

    expect(await screen.findByTestId("local-admin-login-form")).toBeInTheDocument();
    expect(screen.getByPlaceholderText(i18n.t("auth.localEmail"))).toBeInTheDocument();
    expect(screen.getByTestId("local-admin-login-submit")).toBeInTheDocument();
  });

  it("enforces password confirmation and submits change-password in ForcePasswordChangeView", async () => {
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({
      token: "tok",
      expiresAt: "2026-12-31T00:00:00Z",
      user: { id: "u1", email: "admin@bank.local", displayName: "Admin" },
      principal: { subjectId: "u1", tenantId: "t1", authSource: "local", mustChangePassword: false },
    }), { status: 200, headers: { "Content-Type": "application/json" } }));
    vi.stubGlobal("fetch", fetchMock);
    const onCompleted = vi.fn();

    render(<ForcePasswordChangeView onCompleted={onCompleted} />);

    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.currentPassword")), { target: { value: "InitPassword#2026!" } });
    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.newPassword")), { target: { value: "RotatedStrong#2026!" } });
    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.confirmPassword")), { target: { value: "MismatchStrong#2026!" } });
    fireEvent.click(screen.getByTestId("force-password-submit"));
    expect(await screen.findByText(i18n.t("auth.passwordMismatch"))).toBeInTheDocument();
    expect(fetchMock).not.toHaveBeenCalled();

    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.confirmPassword")), { target: { value: "RotatedStrong#2026!" } });
    fireEvent.click(screen.getByTestId("force-password-submit"));
    await waitFor(() => expect(onCompleted).toHaveBeenCalledTimes(1));
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining("/auth/local/change-password"),
      expect.objectContaining({ method: "POST" }),
    );
  });

  it("validates post-login redirect paths to honor safe relative URLs and block open redirects", () => {
    expect(resolvePostLoginRedirect("/documents/doc-1?chunk=c1")).toBe("/documents/doc-1?chunk=c1");
    expect(resolvePostLoginRedirect("/chat/conv-9#latest")).toBe("/chat/conv-9#latest");
    expect(resolvePostLoginRedirect("https://evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("//evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/\\evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/..//evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/a/..//evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/..\\\\evil.example/phish")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("javascript:alert(1)")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/login?next=/admin")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/Login?next=/admin")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect("/\t/evil.example")).toBe("/knowledge-bases");
    expect(resolvePostLoginRedirect(undefined)).toBe("/knowledge-bases");
  });

  it("redirects to validated location.state.from after local login", async () => {
    const assignMock = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign: assignMock });
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: true,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/local/login") && init?.method === "POST") {
        return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    renderLogin([{ pathname: "/login", state: { from: "/documents/doc-9?chunk=c2" } }]);

    fireEvent.change(await screen.findByPlaceholderText(i18n.t("auth.localEmail")), { target: { value: "admin@bank.local" } });
    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.password")), { target: { value: "StrongPass#2026!" } });
    fireEvent.click(screen.getByTestId("local-admin-login-submit"));

    await waitFor(() => expect(assignMock).toHaveBeenCalledWith("/documents/doc-9?chunk=c2"));
  });

  it("transitions to inline MFA verification on mfaRequired challenge and verifies via /auth/mfa/verify", async () => {
    const assignMock = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign: assignMock });
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: true,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/local/login") && init?.method === "POST") {
        return new Response(JSON.stringify({
          mfaRequired: true,
          mfaChallengeToken: "chal-token-001",
          mfaChallengeExpiresAt: "2026-12-31T00:05:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/verify") && init?.method === "POST") {
        return new Response(JSON.stringify({
          token: "session-tok",
          expiresAt: "2026-12-31T01:00:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderLogin([{ pathname: "/login", state: { from: "/admin?tab=compliance" } }]);

    fireEvent.change(await screen.findByPlaceholderText(i18n.t("auth.localEmail")), { target: { value: "admin@bank.local" } });
    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.password")), { target: { value: "StrongPass#2026!" } });
    fireEvent.click(screen.getByTestId("local-admin-login-submit"));

    // Transitions cleanly to inline MFA verification form without navigating yet.
    expect(await screen.findByTestId("mfa-verify-form")).toBeInTheDocument();
    expect(assignMock).not.toHaveBeenCalled();

    fireEvent.change(screen.getByTestId("mfa-code-input"), { target: { value: "654321" } });
    fireEvent.click(screen.getByTestId("mfa-verify-submit"));

    await waitFor(() => expect(assignMock).toHaveBeenCalledWith("/admin?tab=compliance"));
    const verifyCall = fetchMock.mock.calls.find(([url]) => String(url).includes("/auth/mfa/verify"));
    expect(verifyCall).toBeTruthy();
    expect(verifyCall![1]?.method).toBe("POST");
    expect(JSON.parse(String(verifyCall![1]?.body))).toEqual({
      challengeToken: "chal-token-001",
      code: "654321",
    });
  });

  it("allows cancelling the MFA challenge back to sign in from LDAP login", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: true,
          scimEnabled: false,
          localAdminEnabled: false,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/ldap/login") && init?.method === "POST") {
        return new Response(JSON.stringify({
          mfaRequired: true,
          mfaChallengeToken: "chal-ldap-1",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    renderLogin();

    fireEvent.change(await screen.findByPlaceholderText(i18n.t("auth.username")), { target: { value: "alice" } });
    fireEvent.change(screen.getByPlaceholderText(i18n.t("auth.password")), { target: { value: "LdapPass#2026!" } });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("auth.ldapLogin") }));

    expect(await screen.findByTestId("mfa-verify-form")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("mfa-back-btn"));

    expect(await screen.findByRole("button", { name: i18n.t("auth.ldapLogin") })).toBeInTheDocument();
    expect(screen.queryByTestId("mfa-verify-form")).not.toBeInTheDocument();
  });

  it("guides user through ForceMFASetupView setup, confirm, recovery codes, and continue", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/setup") && init?.method === "POST") {
        return new Response(JSON.stringify({
          secret: "JBSWY3DPEHPK3PXP",
          otpauthUri: "otpauth://totp/Enterprise%20RAG:admin@bank.local?secret=JBSWY3DPEHPK3PXP&issuer=Enterprise%20RAG",
          issuer: "Enterprise RAG",
          accountName: "admin@bank.local",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/confirm") && init?.method === "POST") {
        return new Response(JSON.stringify({
          enabled: true,
          enrolledAt: "2026-12-31T00:00:00Z",
          recoveryCodes: ["AAAA-1111", "BBBB-2222"],
          recoveryCodesRemaining: 2,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);
    const onCompleted = vi.fn();

    render(<ForceMFASetupView onCompleted={onCompleted} />);

    fireEvent.click(screen.getByTestId("force-mfa-start-btn"));
    expect(await screen.findByTestId("force-mfa-secret")).toHaveTextContent("JBSWY3DPEHPK3PXP");
    expect(screen.getByTestId("force-mfa-otpauth-uri")).toHaveTextContent("otpauth://totp/");

    fireEvent.change(screen.getByTestId("force-mfa-code-input"), { target: { value: "123456" } });
    fireEvent.click(screen.getByTestId("force-mfa-confirm-btn"));

    const codesBox = await screen.findByTestId("force-mfa-recovery-codes");
    expect(codesBox).toHaveTextContent("AAAA-1111");
    expect(codesBox).toHaveTextContent("BBBB-2222");
    expect(onCompleted).not.toHaveBeenCalled();

    fireEvent.click(screen.getByTestId("force-mfa-continue-btn"));
    await waitFor(() => expect(onCompleted).toHaveBeenCalledTimes(1));
  });

  it("handles dev identity without fetching /auth/mfa/status and supports enroll/disable in MfaSecurityCard", async () => {
    const devFetch = vi.fn();
    vi.stubGlobal("fetch", devFetch);
    const devClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const devMe = { ...meWith(["tenant:admin"]), developmentIdentity: true };

    const devView = render(
      <QueryClientProvider client={devClient}>
        <AntdApp>
          <SessionProvider value={devMe}>
            <MfaSecurityCard active />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );
    expect(screen.getByText(i18n.t("auth.mfa.devUnavailable"))).toBeInTheDocument();
    expect(devFetch).not.toHaveBeenCalled();
    devView.unmount();

    let enabled = true;
    const localFetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/status")) {
        return new Response(JSON.stringify({
          enabled,
          enrolledAt: enabled ? "2026-12-31T00:00:00Z" : null,
          recoveryCodesRemaining: enabled ? 8 : 0,
          required: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/disable") && init?.method === "POST") {
        enabled = false;
        return new Response(JSON.stringify({
          enabled: false,
          enrolledAt: null,
          recoveryCodesRemaining: 0,
          required: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", localFetch);
    const localClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const localMe = {
      ...meWith(["tenant:admin"]),
      developmentIdentity: false,
      principal: { ...meWith(["tenant:admin"]).principal, authSource: "local" },
    };

    render(
      <QueryClientProvider client={localClient}>
        <AntdApp>
          <SessionProvider value={localMe}>
            <MfaSecurityCard active />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByTestId("mfa-status-tag")).toHaveTextContent(i18n.t("auth.mfa.statusEnabled"));
    fireEvent.click(screen.getByTestId("mfa-disable-open-btn"));
    expect(await screen.findByTestId("mfa-disable-password-input")).toBeInTheDocument();

    fireEvent.change(screen.getByTestId("mfa-disable-password-input"), { target: { value: "CurrentPass#2026!" } });
    fireEvent.change(screen.getByTestId("mfa-disable-code-input"), { target: { value: "123456" } });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("auth.mfa.disableSubmit") }));

    await waitFor(() => {
      const disableCall = localFetch.mock.calls.find(([url]) => String(url).includes("/auth/mfa/disable"));
      expect(disableCall).toBeTruthy();
      expect(JSON.parse(String(disableCall![1]?.body))).toEqual({
        code: "123456",
        currentPassword: "CurrentPass#2026!",
      });
    });
  });

  it("renders inline MFA form directly for OIDC /login?mfa=required redirect and submits without a body challenge token", async () => {
    const assignMock = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign: assignMock });
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: true,
          oidcIssuer: "https://idp.example",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: false,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/verify") && init?.method === "POST") {
        return new Response(JSON.stringify({
          token: "oidc-session-tok",
          expiresAt: "2026-12-31T01:00:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderLogin([{ pathname: "/login", search: "?mfa=required", state: { from: "/chat/conv-7" } }]);

    expect(await screen.findByTestId("mfa-verify-form")).toBeInTheDocument();
    fireEvent.change(screen.getByTestId("mfa-code-input"), { target: { value: "789012" } });
    fireEvent.click(screen.getByTestId("mfa-verify-submit"));

    await waitFor(() => expect(assignMock).toHaveBeenCalledWith("/chat/conv-7"));
    const verifyCall = fetchMock.mock.calls.find(([url]) => String(url).includes("/auth/mfa/verify"));
    expect(verifyCall).toBeTruthy();
    expect(verifyCall![1]?.method).toBe("POST");
    expect(JSON.parse(String(verifyCall![1]?.body))).toEqual({
      challengeToken: "",
      code: "789012",
    });
  });

  it("allows cancelling OIDC /login?mfa=required back to normal sign in", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: true,
          oidcIssuer: "https://idp.example",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: false,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    renderLogin(["/login?mfa=required"]);

    expect(await screen.findByTestId("mfa-verify-form")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("mfa-back-btn"));

    expect(await screen.findByText(i18n.t("auth.oidc"))).toBeInTheDocument();
    expect(screen.queryByTestId("mfa-verify-form")).not.toBeInTheDocument();
  });

  it("shows operation-specific localized errors on 401 MFA failures instead of session expired while preserving non-401 errors", async () => {
    let verifyAttempt = 0;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: true,
          oidcIssuer: "https://idp.example",
          ldapEnabled: false,
          scimEnabled: false,
          localAdminEnabled: false,
          devAuthEnabled: false,
          sessionCookie: "rag_session",
          sessionTTLHours: 1,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/verify") && init?.method === "POST") {
        verifyAttempt += 1;
        if (verifyAttempt === 1) {
          return new Response(
            JSON.stringify({ error: "unauthenticated", message: "invalid mfa code" }),
            { status: 401, headers: { "Content-Type": "application/json" } },
          );
        }
        return new Response(
          JSON.stringify({ error: "rate_limited", message: "too many attempts" }),
          { status: 429, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({ error: "unauthenticated" }), { status: 401 });
    }));

    const loginView = renderLogin(["/login?mfa=required"]);
    expect(await screen.findByTestId("mfa-verify-form")).toBeInTheDocument();

    fireEvent.change(screen.getByTestId("mfa-code-input"), { target: { value: "000000" } });
    fireEvent.click(screen.getByTestId("mfa-verify-submit"));

    expect(await screen.findByText(i18n.t("auth.mfa.verifyFailed"))).toBeInTheDocument();
    expect(screen.queryByText(i18n.t("errors.codes.unauthenticated"))).not.toBeInTheDocument();

    // Non-401 (429 rate_limited) keeps the ApiError message instead of overriding it.
    fireEvent.click(screen.getByTestId("mfa-verify-submit"));
    expect(await screen.findByText(i18n.t("errors.codes.rate_limited"))).toBeInTheDocument();
    loginView.unmount();

    // ForceMFASetupView 401 on /auth/mfa/confirm shows confirmFailed, not session expired.
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/setup") && init?.method === "POST") {
        return new Response(JSON.stringify({
          secret: "JBSWY3DPEHPK3PXP",
          otpauthUri: "otpauth://totp/Enterprise%20RAG:admin@bank.local?secret=JBSWY3DPEHPK3PXP",
          issuer: "Enterprise RAG",
          accountName: "admin@bank.local",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/confirm") && init?.method === "POST") {
        return new Response(
          JSON.stringify({ error: "unauthenticated", message: "invalid totp code" }),
          { status: 401, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    const forceView = render(<ForceMFASetupView onCompleted={vi.fn()} />);
    fireEvent.click(screen.getByTestId("force-mfa-start-btn"));
    expect(await screen.findByTestId("force-mfa-code-input")).toBeInTheDocument();
    fireEvent.change(screen.getByTestId("force-mfa-code-input"), { target: { value: "000000" } });
    fireEvent.click(screen.getByTestId("force-mfa-confirm-btn"));

    expect(await screen.findByText(i18n.t("auth.mfa.confirmFailed"))).toBeInTheDocument();
    expect(screen.queryByText(i18n.t("errors.codes.unauthenticated"))).not.toBeInTheDocument();
    forceView.unmount();

    // MfaSecurityCard 401 on regenerate & disable shows regenerateFailed / disableFailed.
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/status")) {
        return new Response(JSON.stringify({
          enabled: true,
          enrolledAt: "2026-12-31T00:00:00Z",
          recoveryCodesRemaining: 6,
          required: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (
        (url.includes("/auth/mfa/recovery-codes/regenerate") || url.includes("/auth/mfa/disable"))
        && init?.method === "POST"
      ) {
        return new Response(
          JSON.stringify({ error: "unauthenticated", message: "invalid code or password" }),
          { status: 401, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    const cardClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const localMe = {
      ...meWith(["tenant:admin"]),
      developmentIdentity: false,
      principal: { ...meWith(["tenant:admin"]).principal, authSource: "local" },
    };
    render(
      <QueryClientProvider client={cardClient}>
        <AntdApp>
          <SessionProvider value={localMe}>
            <MfaSecurityCard active />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByTestId("mfa-status-tag")).toHaveTextContent(i18n.t("auth.mfa.statusEnabled"));
    fireEvent.click(screen.getByTestId("mfa-regenerate-open-btn"));
    fireEvent.change(await screen.findByTestId("mfa-regenerate-code-input"), { target: { value: "000000" } });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("auth.mfa.regenerateSubmit") }));

    expect(await screen.findByText(i18n.t("auth.mfa.regenerateFailed"))).toBeInTheDocument();
    expect(screen.queryByText(i18n.t("errors.codes.unauthenticated"))).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: new RegExp(i18n.t("common.cancel").split("").join("\\s*")) }));
    fireEvent.click(screen.getByTestId("mfa-disable-open-btn"));
    fireEvent.change(await screen.findByTestId("mfa-disable-password-input"), { target: { value: "WrongPass#2026!" } });
    fireEvent.change(screen.getByTestId("mfa-disable-code-input"), { target: { value: "000000" } });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("auth.mfa.disableSubmit") }));

    expect(await screen.findByText(i18n.t("auth.mfa.disableFailed"))).toBeInTheDocument();
    expect(screen.queryByText(i18n.t("errors.codes.unauthenticated"))).not.toBeInTheDocument();
  });

  it("shows confirmFailed toast instead of session expired on 401 /auth/mfa/confirm in MfaSecurityCard", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/status")) {
        return new Response(JSON.stringify({
          enabled: false,
          enrolledAt: null,
          recoveryCodesRemaining: 0,
          required: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/setup") && init?.method === "POST") {
        return new Response(JSON.stringify({
          secret: "JBSWY3DPEHPK3PXP",
          otpauthUri: "otpauth://totp/Enterprise%20RAG:admin@bank.local?secret=JBSWY3DPEHPK3PXP",
          issuer: "Enterprise RAG",
          accountName: "admin@bank.local",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/auth/mfa/confirm") && init?.method === "POST") {
        return new Response(
          JSON.stringify({ error: "unauthenticated", message: "invalid totp code" }),
          { status: 401, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const localMe = {
      ...meWith(["tenant:admin"]),
      developmentIdentity: false,
      principal: { ...meWith(["tenant:admin"]).principal, authSource: "local" },
    };

    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={localMe}>
            <MfaSecurityCard active />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    fireEvent.click(await screen.findByTestId("mfa-setup-btn"));
    fireEvent.change(await screen.findByTestId("mfa-confirm-code-input"), { target: { value: "000000" } });
    fireEvent.click(screen.getByTestId("mfa-confirm-btn"));

    expect(await screen.findByText(i18n.t("auth.mfa.confirmFailed"))).toBeInTheDocument();
    expect(screen.queryByText(i18n.t("errors.codes.unauthenticated"))).not.toBeInTheDocument();
  });

  it("resets stale copiedField across setup cancel and blocks duplicate submit / cancel while modal is busy in MfaSecurityCard", async () => {
    const writeTextMock = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText: writeTextMock },
      configurable: true,
    });

    let resolveRegen: ((resp: Response) => void) | null = null;
    let enabled = false;
    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/auth/mfa/status")) {
        return Promise.resolve(new Response(JSON.stringify({
          enabled,
          enrolledAt: enabled ? "2026-12-31T00:00:00Z" : null,
          recoveryCodesRemaining: enabled ? 8 : 0,
          required: false,
        }), { status: 200, headers: { "Content-Type": "application/json" } }));
      }
      if (url.includes("/auth/mfa/setup") && init?.method === "POST") {
        return Promise.resolve(new Response(JSON.stringify({
          secret: "JBSWY3DPEHPK3PXP",
          otpauthUri: "otpauth://totp/Enterprise%20RAG:admin@bank.local?secret=JBSWY3DPEHPK3PXP",
          issuer: "Enterprise RAG",
          accountName: "admin@bank.local",
        }), { status: 200, headers: { "Content-Type": "application/json" } }));
      }
      if (url.includes("/auth/mfa/confirm") && init?.method === "POST") {
        enabled = true;
        return Promise.resolve(new Response(JSON.stringify({
          enabled: true,
          enrolledAt: "2026-12-31T00:00:00Z",
          recoveryCodes: ["AAAA-1111", "BBBB-2222"],
          recoveryCodesRemaining: 2,
        }), { status: 200, headers: { "Content-Type": "application/json" } }));
      }
      if (url.includes("/auth/mfa/recovery-codes/regenerate") && init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveRegen = resolve;
        });
      }
      return Promise.resolve(new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } }));
    });
    vi.stubGlobal("fetch", fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const localMe = {
      ...meWith(["tenant:admin"]),
      developmentIdentity: false,
      principal: { ...meWith(["tenant:admin"]).principal, authSource: "local" },
    };

    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={localMe}>
            <MfaSecurityCard active />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    // Start setup, copy secret, cancel, restart setup -> copied state must reset.
    fireEvent.click(await screen.findByTestId("mfa-setup-btn"));
    expect(await screen.findByTestId("mfa-setup-secret")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: new RegExp(i18n.t("auth.mfa.copySecret")) }));
    await waitFor(() => expect(writeTextMock).toHaveBeenCalledWith("JBSWY3DPEHPK3PXP"));
    expect(await screen.findByRole("button", { name: new RegExp(i18n.t("auth.mfa.copied")) })).toBeInTheDocument();

    const cancelPattern = new RegExp(i18n.t("common.cancel").split("").join("\\s*"));
    fireEvent.click(screen.getByRole("button", { name: cancelPattern }));
    fireEvent.click(await screen.findByTestId("mfa-setup-btn"));
    expect(await screen.findByRole("button", { name: new RegExp(i18n.t("auth.mfa.copySecret")) })).toBeInTheDocument();

    // Confirm setup -> recovery codes appear, then open regenerate modal and verify busy guard.
    fireEvent.change(screen.getByTestId("mfa-confirm-code-input"), { target: { value: "123456" } });
    fireEvent.click(screen.getByTestId("mfa-confirm-btn"));
    expect(await screen.findByTestId("mfa-recovery-codes")).toBeInTheDocument();

    fireEvent.click(await screen.findByTestId("mfa-regenerate-open-btn"));
    fireEvent.change(await screen.findByTestId("mfa-regenerate-code-input"), { target: { value: "654321" } });

    const submitBtn = screen.getByRole("button", { name: i18n.t("auth.mfa.regenerateSubmit") });
    fireEvent.click(submitBtn);
    await waitFor(() => expect(resolveRegen).not.toBeNull());

    // Clicking submit again or cancel while busy must neither double-submit nor close the modal.
    const cancelBtn = screen.getByRole("button", { name: cancelPattern });
    expect(cancelBtn).toBeDisabled();
    fireEvent.click(submitBtn);
    fireEvent.click(cancelBtn);
    fireEvent.keyDown(screen.getByTestId("mfa-regenerate-code-input"), { key: "Escape" });
    const regenCalls = fetchMock.mock.calls.filter(([url]) => String(url).includes("/auth/mfa/recovery-codes/regenerate"));
    expect(regenCalls).toHaveLength(1);
    const modalWrap = screen.getByTestId("mfa-regenerate-code-input").closest(".ant-modal-wrap");
    expect(modalWrap).not.toHaveStyle({ display: "none" });
    expect(screen.getByTestId("mfa-regenerate-code-input")).toHaveValue("654321");

    resolveRegen!(new Response(JSON.stringify({
      recoveryCodes: ["CCCC-3333"],
      recoveryCodesRemaining: 1,
    }), { status: 200, headers: { "Content-Type": "application/json" } }));

    await waitFor(() => expect(screen.getByTestId("mfa-recovery-codes")).toHaveTextContent("CCCC-3333"));
  });

  it("maps mfa_setup_required error code and registers all 7 MFA audit actions", () => {
    expect(friendlyApiMessage("mfa_setup_required", "mfa setup required")).toBe(
      i18n.t("errors.codes.mfa_setup_required"),
    );
    for (const action of [
      "mfa_challenge_issued",
      "mfa_setup_started",
      "mfa_enrolled",
      "mfa_disabled",
      "mfa_recovery_codes_regenerated",
      "mfa_verify",
      "local_admin_mfa_reset",
    ]) {
      expect(AUDIT_ACTION_VALUES).toContain(action);
    }
  });
});
