import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ForcePasswordChangeView } from "../components/ForcePasswordChangeView";
import i18n from "../i18n";
import { LoginPage } from "./LoginPage";

function renderLogin() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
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
});
