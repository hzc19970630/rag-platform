import { expect, request, type Page } from "@playwright/test";
import { loadRealAuthConfig } from "./config";

export async function getSessionCookieValue(page: Page, cookieName = "rag_session"): Promise<string | undefined> {
  const cookies = await page.context().cookies();
  return cookies.find((cookie) => cookie.name === cookieName)?.value;
}

export async function submitLocalAdminLoginForm(page: Page, email: string, password: string): Promise<void> {
  await expect(page.getByTestId("local-admin-login-form")).toBeVisible();
  await page.locator("#local-admin-email").fill(email);
  await page.locator("#local-admin-password").fill(password);
  await page.getByTestId("local-admin-login-submit").click();
}

export async function loginLocalAdminToWorkspace(page: Page, email: string, password: string): Promise<void> {
  await page.goto("/login");
  await submitLocalAdminLoginForm(page, email, password);
  await expect(page).toHaveURL(/\/knowledge-bases$/);
  await expect(page.getByRole("heading", { name: "知识库", level: 2 })).toBeVisible();
}

export async function loginAsAdminA(page: Page): Promise<void> {
  const cfg = loadRealAuthConfig();
  await loginLocalAdminToWorkspace(page, cfg.adminAEmail, cfg.adminANewPassword);
}

// adminctl bootstrap always sets must_change_password=true. Ensure Tenant B's
// local admin has completed password rotation cleanly via /auth/local/change-password
// so browser tests can sign into Tenant B and land directly in the workspace.
export async function ensureAdminBReadyPassword(): Promise<string> {
  const cfg = loadRealAuthConfig();
  const api = await request.newContext({
    baseURL: cfg.baseURL,
    timeout: 20_000,
  });
  try {
    const firstTry = await api.post("/api/v1/auth/local/login", {
      data: { email: cfg.adminBEmail, password: cfg.adminBPassword },
    });
    if (firstTry.ok()) {
      const body = (await firstTry.json()) as { principal?: { mustChangePassword?: boolean } };
      if (body.principal?.mustChangePassword) {
        const rotate = await api.post("/api/v1/auth/local/change-password", {
          data: {
            currentPassword: cfg.adminBPassword,
            newPassword: cfg.adminBNewPassword,
          },
        });
        if (!rotate.ok()) {
          throw new Error(
            `rotate Tenant B local admin password failed (${rotate.status()}): ${await rotate.text()}`,
          );
        }
        await api.post("/api/v1/auth/logout");
        return cfg.adminBNewPassword;
      }
      await api.post("/api/v1/auth/logout");
      return cfg.adminBPassword;
    }

    const rotatedTry = await api.post("/api/v1/auth/local/login", {
      data: { email: cfg.adminBEmail, password: cfg.adminBNewPassword },
    });
    if (!rotatedTry.ok()) {
      throw new Error(
        `unable to authenticate Tenant B admin ${cfg.adminBEmail} with either E2E_ADMIN_B_PASSWORD (${firstTry.status()}) or E2E_ADMIN_B_NEW_PASSWORD (${rotatedTry.status()})`,
      );
    }
    const body = (await rotatedTry.json()) as { principal?: { mustChangePassword?: boolean } };
    if (body.principal?.mustChangePassword) {
      throw new Error(`Tenant B admin ${cfg.adminBEmail} still requires password change after rotation`);
    }
    await api.post("/api/v1/auth/logout");
    return cfg.adminBNewPassword;
  } finally {
    await api.dispose();
  }
}
