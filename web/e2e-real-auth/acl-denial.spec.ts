import { resolve } from "node:path";
import { test, expect } from "@playwright/test";
import {
  createKnowledgeBase,
  createScopedApiKey,
  deleteKnowledgeBase,
  revokeApiKey,
  uploadDocumentFile,
  waitForDocumentReady,
} from "./support/api";
import {
  ensureAdminBReadyPassword,
  loginAsAdminA,
  loginLocalAdminToWorkspace,
} from "./support/auth";
import { loadRealAuthConfig } from "./support/config";

const filename = "retrieval-handbook.md";
const fixturePath = resolve(process.cwd(), "../examples/demo/retrieval-handbook.md");

test.describe("real-auth ACL, cross-tenant RLS, and scoped viewer capability denial", () => {
  test("cross-tenant ACL and RLS deny Tenant B access to Tenant A knowledge base and documents", async ({ browser }) => {
    test.setTimeout(180_000);
    const cfg = loadRealAuthConfig();
    const adminBActivePassword = await ensureAdminBReadyPassword();

    const contextA = await browser.newContext({
      baseURL: cfg.baseURL,
      locale: "zh-CN",
      timezoneId: "Asia/Shanghai",
    });
    const contextB = await browser.newContext({
      baseURL: cfg.baseURL,
      locale: "zh-CN",
      timezoneId: "Asia/Shanghai",
    });

    const pageA = await contextA.newPage();
    const pageB = await contextB.newPage();

    let kbAId = "";
    const kbAName = `e2e-tenant-a-secret-${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;

    try {
      // Tenant A signs in via real cookie session and creates a KB + document.
      await loginAsAdminA(pageA);
      const meAResp = await pageA.request.get("/api/v1/me");
      expect(meAResp.status()).toBe(200);
      const meA = (await meAResp.json()) as { principal: { tenantId: string } };

      const kbA = await createKnowledgeBase(pageA.request, kbAName);
      kbAId = kbA.id;
      const uploaded = await uploadDocumentFile(pageA.request, kbAId, fixturePath, "text/markdown");
      await waitForDocumentReady(pageA.request, kbAId, filename);

      // Tenant B signs in via real cookie session in an isolated browser context.
      await loginLocalAdminToWorkspace(pageB, cfg.adminBEmail, adminBActivePassword);
      const meBResp = await pageB.request.get("/api/v1/me");
      expect(meBResp.status()).toBe(200);
      const meB = (await meBResp.json()) as { principal: { tenantId: string } };
      expect(meB.principal.tenantId).not.toBe(meA.principal.tenantId);

      // Direct API calls from Tenant B against Tenant A resources must be denied (403 or 404).
      const kbFetch = await pageB.request.get(`/api/v1/knowledge-bases/${encodeURIComponent(kbAId)}`);
      expect([403, 404]).toContain(kbFetch.status());

      const docsFetch = await pageB.request.get(`/api/v1/knowledge-bases/${encodeURIComponent(kbAId)}/documents`);
      expect([403, 404]).toContain(docsFetch.status());

      const docDetailFetch = await pageB.request.get(`/api/v1/documents/${encodeURIComponent(uploaded.document.id)}`);
      expect([403, 404]).toContain(docDetailFetch.status());

      const searchFetch = await pageB.request.post("/api/v1/search", {
        data: { query: "hybrid recall", knowledgeBaseId: kbAId },
      });
      expect([403, 404]).toContain(searchFetch.status());

      // Tenant B's KB listing must never leak Tenant A's KB.
      const listBResp = await pageB.request.get("/api/v1/knowledge-bases");
      expect(listBResp.status()).toBe(200);
      const listB = (await listBResp.json()) as { items?: Array<{ id: string; name: string }> };
      const leaked = (listB.items ?? []).some((item) => item.id === kbAId || item.name === kbAName);
      expect(leaked).toBe(false);

      // Visiting Tenant A's KB URL in Tenant B's browser renders 403/404 fallback and leaks zero data.
      await pageB.goto(`/knowledge-bases/${encodeURIComponent(kbAId)}`);
      await expect(pageB.locator(".ant-result-403, .ant-result-404")).toBeVisible();
      await expect(pageB.locator("body")).not.toContainText(kbAName);
      await expect(pageB.locator("body")).not.toContainText(filename);
    } finally {
      if (kbAId) {
        try {
          await deleteKnowledgeBase(pageA.request, kbAId);
        } catch (error) {
          console.warn(`cleanup Tenant A KB ${kbAId} failed: ${String(error)}`);
        }
      }
      await contextB.close();
      await contextA.close();
    }
  });

  test("scoped read-only API key denies admin UI, write APIs, and out-of-scope knowledge base", async ({ browser }) => {
    const cfg = loadRealAuthConfig();

    const adminContext = await browser.newContext({
      baseURL: cfg.baseURL,
      locale: "zh-CN",
      timezoneId: "Asia/Shanghai",
    });
    const adminPage = await adminContext.newPage();

    let kbAllowedId = "";
    let kbOutOfScopeId = "";
    let apiKeyId = "";
    let viewerContext: Awaited<ReturnType<typeof browser.newContext>> | undefined;

    try {
      await loginAsAdminA(adminPage);

      const suffix = `${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;
      const kbAllowed = await createKnowledgeBase(adminPage.request, `e2e-scoped-allowed-${suffix}`);
      kbAllowedId = kbAllowed.id;
      const kbOutOfScope = await createKnowledgeBase(adminPage.request, `e2e-scoped-denied-${suffix}`);
      kbOutOfScopeId = kbOutOfScope.id;

      const createdKey = await createScopedApiKey(adminPage.request, {
        name: `e2e-readonly-viewer-${suffix}`,
        capabilities: ["knowledge_base:read"],
        knowledgeBaseIds: [kbAllowedId],
      });
      apiKeyId = createdKey.apiKey.id;
      expect(createdKey.token.startsWith("rk_")).toBe(true);

      // Fresh isolated context authenticating ONLY via Authorization: Bearer rk_...
      viewerContext = await browser.newContext({
        baseURL: cfg.baseURL,
        locale: "zh-CN",
        timezoneId: "Asia/Shanghai",
        extraHTTPHeaders: {
          Authorization: `Bearer ${createdKey.token}`,
        },
      });
      const viewerPage = await viewerContext.newPage();

      // Verify /api/v1/me reports scoped capabilities without tenant:admin.
      const meResp = await viewerPage.request.get("/api/v1/me");
      expect(meResp.status()).toBe(200);
      const me = (await meResp.json()) as { scope: { capabilities: string[] } };
      expect(me.scope.capabilities).toContain("knowledge_base:read");
      expect(me.scope.capabilities).not.toContain("tenant:admin");

      // Reading the in-scope KB succeeds.
      const allowedResp = await viewerPage.request.get(`/api/v1/knowledge-bases/${encodeURIComponent(kbAllowedId)}`);
      expect(allowedResp.status()).toBe(200);

      // Direct API write must return 403.
      const writeResp = await viewerPage.request.post("/api/v1/knowledge-bases", {
        data: { name: `should-fail-${suffix}` },
      });
      expect(writeResp.status()).toBe(403);

      // Reading an out-of-scope KB must return 403 or 404.
      const outOfScopeResp = await viewerPage.request.get(`/api/v1/knowledge-bases/${encodeURIComponent(kbOutOfScopeId)}`);
      expect([403, 404]).toContain(outOfScopeResp.status());

      // Visiting /admin in browser renders RequireCapability no-permission alert and omits admin tabs.
      await viewerPage.goto("/admin");
      const noPermAlert = viewerPage.locator(".ant-alert-error");
      await expect(noPermAlert).toBeVisible();
      await expect(noPermAlert).toContainText("当前账号没有执行该操作的权限");
      await expect(noPermAlert).toContainText("需要组织所有者或管理员权限");
      await expect(viewerPage.getByRole("tab", { name: "概览与配额" })).toHaveCount(0);
    } finally {
      if (viewerContext) {
        await viewerContext.close();
      }
      if (apiKeyId) {
        try {
          await revokeApiKey(adminPage.request, apiKeyId);
        } catch (error) {
          console.warn(`cleanup API key ${apiKeyId} failed: ${String(error)}`);
        }
      }
      for (const kbId of [kbAllowedId, kbOutOfScopeId]) {
        if (!kbId) continue;
        try {
          await deleteKnowledgeBase(adminPage.request, kbId);
        } catch (error) {
          console.warn(`cleanup KB ${kbId} failed: ${String(error)}`);
        }
      }
      await adminContext.close();
    }
  });
});
