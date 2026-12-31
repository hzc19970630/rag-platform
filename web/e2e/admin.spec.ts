import { test, expect } from "./support/fixtures";

test("tenant administration loads overview, quota, members, compliance tabs and audit", async ({ page }) => {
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

  await page.goto("/admin");

  await expect(page.getByRole("heading", { name: "组织管理", level: 2 })).toBeVisible();
  await expect(page.getByRole("tab", { name: "概览与配额" })).toBeVisible();
  await expect(page.getByText("组织信息")).toBeVisible();
  await expect(page.getByText("文档上限")).toBeVisible();
  await expect(page.getByRole("button", { name: /保\s*存/ })).toBeVisible();

  await page.getByRole("tab", { name: "成员" }).click();
  await expect(page.getByRole("tabpanel")).toContainText("dev-user");

  await page.getByRole("tab", { name: "组织架构" }).click();
  const deptsTab = page.getByTestId("admin-tab-departments");
  await expect(deptsTab).toBeVisible();
  await expect(deptsTab.getByText("组织部门树")).toBeVisible();
  await expect(deptsTab.locator(".ant-result-error")).toHaveCount(0);

  await page.getByRole("tab", { name: "访问复核" }).click();
  const reviewsTab = page.getByTestId("admin-tab-access-reviews");
  await expect(reviewsTab).toBeVisible();
  await expect(reviewsTab.getByText("访问复核活动")).toBeVisible();
  await expect(reviewsTab.locator(".ant-result-error")).toHaveCount(0);

  await page.getByRole("tab", { name: "法律保留" }).click();
  const legalHoldsTab = page.getByTestId("admin-tab-legal-holds");
  await expect(legalHoldsTab).toBeVisible();
  await expect(legalHoldsTab.getByText("法律保留（Legal Holds）")).toBeVisible();
  await expect(legalHoldsTab.locator(".ant-result-error")).toHaveCount(0);

  await page.getByRole("tab", { name: "合规加固" }).click();
  const complianceTab = page.getByTestId("admin-tab-compliance");
  await expect(complianceTab).toBeVisible();
  await expect(complianceTab.getByText("金融最小合规与密码态势")).toBeVisible();
  await expect(complianceTab.getByTestId("mfa-security-card")).toBeVisible();
  await expect(complianceTab.locator(".ant-result-error")).toHaveCount(0);

  await page.getByRole("tab", { name: "审计" }).click();
  await expect(page.getByText("审计记录", { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: /导出 CSV/ })).toBeVisible();

  await page.locator(".admin-filter-field").filter({ hasText: "动作" }).locator(".ant-select").click();
  await page.keyboard.type("更新视觉识别模型");
  await expect(page.locator(".ant-select-dropdown").getByTitle("更新视觉识别模型")).toBeVisible();
  await page.keyboard.press("Escape");

  await page.getByRole("tab", { name: "模型服务" }).click();
  await expect(page.locator(".deployment-models-card")).toBeVisible();
  await expect(page.locator(".vision-model-card")).toBeVisible();
  await expect(page.getByText("文档视觉识别模型", { exact: true })).toBeVisible();

  expect(pageErrors).toEqual([]);
  expect(serverErrors).toEqual([]);
});
