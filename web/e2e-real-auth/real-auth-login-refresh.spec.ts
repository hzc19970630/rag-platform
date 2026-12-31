import { test, expect, request as playwrightRequest, type Request } from "@playwright/test";
import { loadRealAuthConfig } from "./support/config";
import {
  getSessionCookieValue,
  loginAsAdminA,
  submitLocalAdminLoginForm,
} from "./support/auth";

test.describe("real-auth login, forced password rotation, refresh and expiry", () => {
  test("redirects unauthenticated visits, blocks refresh on wrong password, allows logout during mustChangePassword, and completes rotation", async ({ page }) => {
    const cfg = loadRealAuthConfig();

    // 1. Unauthenticated visit to /knowledge-bases redirects to /login with local admin form (no dev-continue).
    await page.goto("/knowledge-bases");
    await expect(page).toHaveURL(/\/login$/);
    await expect(page.getByTestId("local-admin-login-form")).toBeVisible();
    await expect(page.getByTestId("login-dev-continue")).toHaveCount(0);

    // 2. Real local admin login with initial password lands on force-password-change-view.
    const initialLoginRespPromise = page.waitForResponse(
      (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/local/login"),
    );
    await submitLocalAdminLoginForm(page, cfg.adminAEmail, cfg.adminAInitialPassword);
    const initialLoginResp = await initialLoginRespPromise;
    expect(initialLoginResp.status()).toBe(200);

    const forceView = page.getByTestId("force-password-change-view");
    await expect(forceView).toBeVisible();
    expect(await getSessionCookieValue(page)).toBeTruthy();

    // 3. Wrong current password shows inline error, stays on force-password-change-view,
    //    and triggers ZERO POST /api/v1/auth/refresh requests.
    let refreshRequests = 0;
    const trackRefresh = (req: Request) => {
      if (req.method() === "POST" && req.url().includes("/api/v1/auth/refresh")) {
        refreshRequests += 1;
      }
    };
    page.on("request", trackRefresh);
    try {
      await page.locator("#force-current-password").fill("WrongCurrentPass#999!");
      await page.locator("#force-new-password").fill(cfg.adminANewPassword);
      await page.locator("#force-confirm-password").fill(cfg.adminANewPassword);

      const badPwRespPromise = page.waitForResponse(
        (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/local/change-password"),
      );
      await page.getByTestId("force-password-submit").click();
      const badPwResp = await badPwRespPromise;
      expect(badPwResp.status()).toBe(401);

      await expect(forceView.locator(".ant-alert-error")).toBeVisible();
      await expect(forceView).toBeVisible();
      await expect(page).not.toHaveURL(/\/login$/);
      expect(refreshRequests).toBe(0);
    } finally {
      page.off("request", trackRefresh);
    }

    // 4. Logout works cleanly even while mustChangePassword === true (returns 204 and clears session).
    const logoutRespPromise = page.waitForResponse(
      (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/logout"),
    );
    await forceView.getByRole("button", { name: "退出登录" }).click();
    const logoutResp = await logoutRespPromise;
    expect(logoutResp.status()).toBe(204);

    await expect(page).toHaveURL(/\/login$/);
    await expect(page.getByTestId("local-admin-login-form")).toBeVisible();
    expect(await getSessionCookieValue(page)).toBeFalsy();

    // Log back in with initial password and complete real password rotation.
    await submitLocalAdminLoginForm(page, cfg.adminAEmail, cfg.adminAInitialPassword);
    await expect(forceView).toBeVisible();

    await page.locator("#force-current-password").fill(cfg.adminAInitialPassword);
    await page.locator("#force-new-password").fill(cfg.adminANewPassword);
    await page.locator("#force-confirm-password").fill(cfg.adminANewPassword);

    const rotateRespPromise = page.waitForResponse(
      (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/local/change-password"),
    );
    await page.getByTestId("force-password-submit").click();
    const rotateResp = await rotateRespPromise;
    expect(rotateResp.status()).toBe(200);

    await expect(page).toHaveURL(/\/knowledge-bases$/);
    await expect(page.getByRole("heading", { name: "知识库", level: 2 })).toBeVisible();
    await expect(page.getByTestId("kb-create-open")).toBeVisible();
  });

  test("real token refresh rotates rag_session cookie and retries failed API request", async ({ page }) => {
    await loginAsAdminA(page);
    await expect(page.getByTestId("kb-create-open")).toBeVisible();

    const beforeCookie = await getSessionCookieValue(page);
    expect(beforeCookie).toBeTruthy();

    let injected401 = false;
    await page.route("**/api/v1/knowledge-bases**", async (route) => {
      if (route.request().method() === "GET" && !injected401) {
        injected401 = true;
        await route.fulfill({
          status: 401,
          contentType: "application/json",
          body: JSON.stringify({
            error: "unauthenticated",
            message: "simulated expired access token",
          }),
        });
        return;
      }
      await route.continue();
    });

    try {
      const refreshRespPromise = page.waitForResponse(
        (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/refresh"),
      );
      const retriedKbRespPromise = page.waitForResponse(
        (res) =>
          res.request().method() === "GET" &&
          res.url().includes("/api/v1/knowledge-bases") &&
          res.status() === 200,
      );

      // Wait across a Unix second boundary so HS256 JWT iat/exp claims advance
      // and the rotated rag_session cookie is guaranteed to differ from beforeCookie.
      await page.waitForTimeout(1100);
      await page.reload();

      const refreshResp = await refreshRespPromise;
      expect(refreshResp.status()).toBe(200);
      const refreshSetCookies = await refreshResp.headerValues("set-cookie");
      expect(refreshSetCookies.some((cookie) => cookie.includes("rag_session="))).toBe(true);

      const retriedKbResp = await retriedKbRespPromise;
      expect(retriedKbResp.status()).toBe(200);
      expect(injected401).toBe(true);
    } finally {
      await page.unroute("**/api/v1/knowledge-bases**");
    }

    const afterCookie = await getSessionCookieValue(page);
    expect(afterCookie).toBeTruthy();
    expect(afterCookie).not.toBe(beforeCookie);

    await expect(page).toHaveURL(/\/knowledge-bases$/);
    await expect(page.getByTestId("kb-create-open")).toBeVisible();
  });

  test("revoked or cleared session fails real refresh and redirects to login", async ({ page }) => {
    const cfg = loadRealAuthConfig();
    await loginAsAdminA(page);

    const activeCookie = await getSessionCookieValue(page);
    expect(activeCookie).toBeTruthy();

    // Revoke the session server-side using an out-of-band request so the browser
    // still presents the revoked rag_session cookie on its next in-app navigation.
    const outOfBand = await playwrightRequest.newContext({
      baseURL: cfg.baseURL,
      timeout: 15_000,
    });
    try {
      const revokeResp = await outOfBand.post("/api/v1/auth/logout", {
        headers: { Authorization: `Bearer ${activeCookie}` },
      });
      expect(revokeResp.status()).toBe(204);
    } finally {
      await outOfBand.dispose();
    }

    const refreshRespPromise = page.waitForResponse(
      (res) => res.request().method() === "POST" && res.url().includes("/api/v1/auth/refresh"),
    );

    // Trigger an in-app SPA navigation so ProtectedShell/AppShell queries fail 401
    // and invoke real POST /api/v1/auth/refresh -> 401 -> redirect to /login.
    await page.locator(".sidebar-menu").getByRole("menuitem", { name: "组织管理" }).click();

    const refreshResp = await refreshRespPromise;
    expect(refreshResp.status()).toBe(401);

    await expect(page).toHaveURL(/\/login$/);
    await expect(page.getByTestId("local-admin-login-form")).toBeVisible();

    // Clearing cookies and revisiting a protected route also redirects cleanly to /login.
    await page.context().clearCookies();
    await page.goto("/knowledge-bases");
    await expect(page).toHaveURL(/\/login$/);
    await expect(page.getByTestId("local-admin-login-form")).toBeVisible();
  });
});
