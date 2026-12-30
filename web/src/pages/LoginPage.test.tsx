import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ForcePasswordChangeView } from "../components/ForcePasswordChangeView";
import i18n from "../i18n";
import { LoginPage, resolvePostLoginRedirect } from "./LoginPage";

function renderLogin(initialEntries: Array<string | { pathname: string; state?: unknown }> = ["/login"]) {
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
});
