import { defineConfig, devices } from "@playwright/test";

const baseURL = process.env.E2E_REAL_AUTH_BASE_URL ?? "http://127.0.0.1:5174";
// Local runs can reuse an installed Chrome/Edge when the Chromium download is unavailable; CI leaves this unset.
const channel = process.env.E2E_CHANNEL as "chrome" | "msedge" | undefined;

export default defineConfig({
  testDir: "./e2e-real-auth",
  globalSetup: "./e2e-real-auth/global-setup.ts",
  outputDir: "./test-results/real-auth",
  timeout: 120_000,
  expect: { timeout: 20_000 },
  fullyParallel: false,
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: [
    ["list"],
    ["html", { outputFolder: "playwright-report/real-auth", open: "never" }],
    ["junit", { outputFile: "test-results/real-auth/junit.xml" }],
  ],
  use: {
    baseURL,
    locale: "zh-CN",
    timezoneId: "Asia/Shanghai",
    trace: "on-first-retry",
    screenshot: "only-on-failure",
    actionTimeout: 15_000,
    navigationTimeout: 30_000,
  },
  projects: [
    {
      name: "real-auth-bootstrap",
      testMatch: /real-auth-login-refresh\.spec\.ts/,
      use: { ...devices["Desktop Chrome"], ...(channel ? { channel } : {}) },
    },
    {
      name: "real-auth-suite",
      testIgnore: /real-auth-login-refresh\.spec\.ts/,
      dependencies: ["real-auth-bootstrap"],
      use: { ...devices["Desktop Chrome"], ...(channel ? { channel } : {}) },
    },
  ],
});
