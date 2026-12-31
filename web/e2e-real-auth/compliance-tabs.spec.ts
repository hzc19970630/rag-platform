import { test, expect } from "@playwright/test";
import { loginAsAdminA } from "./support/auth";

test("real local-admin session loads departments, access-reviews, legal-holds, and compliance tabs with MFA, DLP test, and egress check", async ({ page }) => {
  const pageErrors: string[] = [];
  const serverErrors: string[] = [];

  page.on("pageerror", (error) => {
    pageErrors.push(error.message);
  });
  page.on("response", (response) => {
    if (response.url().includes("/api/v1/") && response.status() >= 500) {
      serverErrors.push(`${response.request().method()} ${response.url()} -> ${response.status()}`);
    }
  });

  await loginAsAdminA(page);
  await page.goto("/admin");
  await expect(page.getByRole("heading", { name: "组织管理", level: 2 })).toBeVisible();

  // 1. Departments tab
  const deptsRespPromise = page.waitForResponse(
    (res) => res.request().method() === "GET" && res.url().includes("/api/v1/departments"),
  );
  await page.getByRole("tab", { name: "组织架构" }).click();
  const deptsTab = page.getByTestId("admin-tab-departments");
  await expect(deptsTab).toBeVisible();
  expect((await deptsRespPromise).status()).toBe(200);
  await expect(deptsTab.getByText("组织部门树")).toBeVisible();
  await expect(deptsTab.locator(".ant-result-error")).toHaveCount(0);

  // 2. Access Reviews tab
  const reviewsRespPromise = page.waitForResponse(
    (res) => res.request().method() === "GET" && /\/api\/v1\/access-reviews(?:$|\?)/.test(res.url()),
  );
  await page.getByRole("tab", { name: "访问复核" }).click();
  const reviewsTab = page.getByTestId("admin-tab-access-reviews");
  await expect(reviewsTab).toBeVisible();
  expect((await reviewsRespPromise).status()).toBe(200);
  await expect(reviewsTab.getByText("访问复核活动")).toBeVisible();
  await expect(reviewsTab.getByText("失效与高权限风险发现（只读清单）")).toBeVisible();
  await expect(reviewsTab.locator(".ant-result-error")).toHaveCount(0);

  // 3. Legal Holds tab
  const legalHoldsRespPromise = page.waitForResponse(
    (res) => res.request().method() === "GET" && /\/api\/v1\/legal-holds(?:$|\?)/.test(res.url()),
  );
  await page.getByRole("tab", { name: "法律保留" }).click();
  const legalHoldsTab = page.getByTestId("admin-tab-legal-holds");
  await expect(legalHoldsTab).toBeVisible();
  expect((await legalHoldsRespPromise).status()).toBe(200);
  await expect(legalHoldsTab.getByText("法律保留（Legal Holds）")).toBeVisible();
  await expect(legalHoldsTab.getByText("数据保留策略配置")).toBeVisible();
  await expect(legalHoldsTab.getByText("eDiscovery 数据包导出")).toBeVisible();
  await expect(legalHoldsTab.locator(".ant-result-error")).toHaveCount(0);

  // 4. Compliance Hardening tab + real MFA status + DLP dry-run + Egress check
  const mfaStatusRespPromise = page.waitForResponse(
    (res) => res.request().method() === "GET" && res.url().includes("/api/v1/auth/mfa/status"),
  );
  const complianceStatusRespPromise = page.waitForResponse(
    (res) => res.request().method() === "GET" && res.url().includes("/api/v1/compliance/status"),
  );
  await page.getByRole("tab", { name: "合规加固" }).click();
  const complianceTab = page.getByTestId("admin-tab-compliance");
  await expect(complianceTab).toBeVisible();

  const mfaStatusResp = await mfaStatusRespPromise;
  expect(mfaStatusResp.status()).toBe(200);
  expect((await complianceStatusRespPromise).status()).toBe(200);

  // Compliance posture summary loaded cleanly.
  await expect(complianceTab.getByText("金融最小合规与密码态势")).toBeVisible();
  await expect(complianceTab.getByText("密码算法套件")).toBeVisible();

  // MFA security card shows real local-admin MFA status (not dev-identity unavailable banner).
  const mfaCard = complianceTab.getByTestId("mfa-security-card");
  await expect(mfaCard).toBeVisible();
  await expect(mfaCard.getByTestId("mfa-status-tag")).toBeVisible();
  await expect(mfaCard.getByTestId("mfa-setup-btn")).toBeVisible();

  // DLP dry-run test (/api/v1/compliance/dlp/test).
  const dlpSampleInput = complianceTab.getByPlaceholder(/输入包含模拟身份证/);
  await dlpSampleInput.fill("联系人邮箱 alice@example.com，联系电话 13812345678");
  const dlpRunBtn = complianceTab.getByRole("button", { name: "执行演练" });
  await expect(dlpRunBtn).toBeEnabled();
  const dlpTestRespPromise = page.waitForResponse(
    (res) => res.request().method() === "POST" && res.url().includes("/api/v1/compliance/dlp/test"),
  );
  await dlpRunBtn.click();
  const dlpTestResp = await dlpTestRespPromise;
  expect(dlpTestResp.status()).toBe(200);
  const dlpBody = (await dlpTestResp.json()) as { total?: number; modified?: boolean; text?: string };
  expect(dlpBody.total ?? 0).toBeGreaterThanOrEqual(2);
  expect(dlpBody.modified).toBe(true);
  expect(dlpBody.text ?? "").not.toContain("13812345678");
  await expect(complianceTab.getByText(/演练完成：命中 \d+ 处敏感信息/)).toBeVisible();

  // Model egress check (/api/v1/compliance/egress/check).
  const egressUrlInput = complianceTab.getByPlaceholder("https://dashscope.aliyuncs.com/compatible-mode/v1");
  await expect(egressUrlInput).toBeVisible();
  await egressUrlInput.fill("https://dashscope.aliyuncs.com/compatible-mode/v1");
  const egressCheckRespPromise = page.waitForResponse(
    (res) => res.request().method() === "POST" && res.url().includes("/api/v1/compliance/egress/check"),
  );
  await complianceTab.getByRole("button", { name: "演练校验" }).click();
  const egressCheckResp = await egressCheckRespPromise;
  expect(egressCheckResp.status()).toBe(200);
  await expect(complianceTab.getByText(/(?:ALLOW|DENY) \([^)]+\) — .*dashscope\.aliyuncs\.com/)).toBeVisible();

  expect(pageErrors).toEqual([]);
  expect(serverErrors).toEqual([]);
});
