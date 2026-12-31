import { request } from "@playwright/test";
import { loadRealAuthConfig, validateRealAuthConfig } from "./support/config";

export default async function globalSetup(): Promise<void> {
  const cfg = loadRealAuthConfig();
  validateRealAuthConfig(cfg);

  const context = await request.newContext({ timeout: 15_000 });
  try {
    const health = await context.get(`${cfg.baseURL}/healthz`);
    if (!health.ok()) {
      throw new Error(
        `web-prod is not healthy at ${cfg.baseURL}/healthz (${health.status()}). Start the non-dev-auth overlay first: deploy/docker-compose/e2e-real-auth.compose.yml`,
      );
    }

    const authConfigResp = await context.get(`${cfg.apiBase}/auth/config`);
    if (!authConfigResp.ok()) {
      throw new Error(`GET ${cfg.apiBase}/auth/config returned ${authConfigResp.status()}`);
    }
    const authConfig = (await authConfigResp.json()) as {
      devAuthEnabled?: boolean;
      localAdminEnabled?: boolean;
    };
    if (authConfig.devAuthEnabled !== false) {
      throw new Error(
        `expected devAuthEnabled === false at ${cfg.apiBase}/auth/config, got ${String(authConfig.devAuthEnabled)}; apply deploy/docker-compose/e2e-real-auth.compose.yml`,
      );
    }
    if (authConfig.localAdminEnabled !== true) {
      throw new Error(
        `expected localAdminEnabled === true at ${cfg.apiBase}/auth/config, got ${String(authConfig.localAdminEnabled)}; set LOCAL_ADMIN_LOGIN_ENABLED=true`,
      );
    }

    const unauthMe = await context.get(`${cfg.apiBase}/me`);
    if (unauthMe.status() !== 401) {
      throw new Error(
        `expected unauthenticated GET ${cfg.apiBase}/me to return 401 when DEV_AUTH_ENABLED=false, got ${unauthMe.status()}`,
      );
    }

    const devHeaderMe = await context.get(`${cfg.apiBase}/me`, {
      headers: {
        "X-Dev-User-ID": "dev-user",
        "X-Dev-Tenant-ID": "dev-tenant",
      },
    });
    if (devHeaderMe.status() !== 401) {
      throw new Error(
        `expected GET ${cfg.apiBase}/me with X-Dev-User-ID headers to return 401 when DEV_AUTH_ENABLED=false, got ${devHeaderMe.status()}`,
      );
    }

    const webRoot = await context.get(`${cfg.baseURL}/`);
    if (!webRoot.ok()) {
      throw new Error(`web-prod root returned ${webRoot.status()} at ${cfg.baseURL}/`);
    }
    const csp = webRoot.headers()["content-security-policy"] ?? "";
    if (!csp.includes("default-src 'self'")) {
      throw new Error(
        `expected web-prod nginx CSP header at ${cfg.baseURL}/, got "${csp}"`,
      );
    }
  } finally {
    await context.dispose();
  }
}
