import { test, expect } from "./support/fixtures";
import { createKnowledgeBase, deleteKnowledgeBase } from "./support/api";

const viewports = [
  { name: "mobile", width: 375, height: 812 },
  { name: "tablet", width: 768, height: 1024 },
  { name: "desktop", width: 1280, height: 800 },
];

async function expectNoHorizontalOverflow(page: import("@playwright/test").Page): Promise<void> {
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  expect(overflow).toBeLessThanOrEqual(1);
}

for (const viewport of viewports) {
  test(`knowledge base list fits ${viewport.name} viewport`, async ({ page }) => {
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await page.goto("/knowledge-bases");
    await expect(page.getByRole("heading", { name: "知识库", level: 2 })).toBeVisible();
    await expectNoHorizontalOverflow(page);

    if (viewport.width < 768) {
      await expect(page.getByRole("button", { name: "open navigation" })).toBeVisible();
    }
  });
}

test("chat empty state fits mobile viewport", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  await page.goto("/chat");
  await expect(page.getByText("选择知识库开始提问")).toBeVisible();
  await expectNoHorizontalOverflow(page);
});

test("knowledge base workspace fills the desktop area", async ({ page, api }) => {
  const knowledgeBase = await createKnowledgeBase(api, `e2e-layout-${Date.now()}`);
  try {
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto(`/knowledge-bases/${knowledgeBase.id}`);
    await expect(page.getByRole("heading", { name: knowledgeBase.name, level: 2 })).toBeVisible();

    const folder = await page.locator(".folder-panel").boundingBox();
    const documents = await page.locator(".kb-documents-main").boundingBox();
    expect(folder).not.toBeNull();
    expect(documents).not.toBeNull();
    expect(Math.abs(folder!.height - documents!.height)).toBeLessThanOrEqual(1);

    await page.getByRole("tab", { name: "成员" }).click();
    const settingsTab = page.locator(".kb-settings-tab:visible");
    const section = settingsTab.locator(".settings-section");
    await expect(section).toBeVisible();
    const tabBox = await settingsTab.boundingBox();
    const sectionBox = await section.boundingBox();
    expect(tabBox).not.toBeNull();
    expect(sectionBox).not.toBeNull();
    expect(Math.abs(sectionBox!.width - tabBox!.width)).toBeLessThanOrEqual(1);
    expect(Math.abs(sectionBox!.height - tabBox!.height)).toBeLessThanOrEqual(1);
    expect(sectionBox!.width).toBeGreaterThan(900);
    await expectNoHorizontalOverflow(page);
  } finally {
    await deleteKnowledgeBase(api, knowledgeBase.id);
  }
});

test("chat workspace fills wide and desktop viewports cleanly without inner overflow", async ({ page, api }) => {
  const knowledgeBase = await createKnowledgeBase(api, `e2e-chat-layout-${Date.now()}`);
  try {
    const sessionResp = await api.post("sessions", {
      data: { knowledge_base_id: knowledgeBase.id },
    });
    expect(sessionResp.status()).toBe(201);
    const session = (await sessionResp.json()) as { id: string };

    await page.route(`**/api/v1/sessions/${session.id}/messages`, async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          items: [
            {
              message: {
                id: "msg-user-1",
                role: "user",
                content: "How does hybrid recall combine keyword and vector results across knowledge bases?",
                status: "COMPLETED",
                createdAt: "2026-12-24T05:00:00Z",
              },
              citations: [],
            },
            {
              message: {
                id: "msg-assistant-1",
                role: "assistant",
                content: "Hybrid recall runs BM25 keyword scoring and vector cosine similarity in parallel, then merges ranked results with reciprocal rank fusion.",
                status: "COMPLETED",
                createdAt: "2026-12-24T05:00:02Z",
              },
              citations: [],
            },
          ],
        }),
      });
    });

    for (const viewport of [
      { width: 1280, height: 800 },
      { width: 1680, height: 960 },
    ]) {
      await page.setViewportSize(viewport);
      await page.goto(`/chat/${session.id}`);

      const chatMain = page.locator(".chat-main");
      const chatHeader = page.locator(".chat-main-header");
      const chatScroll = page.locator(".chat-scroll");
      const composerShell = page.locator(".chat-composer-shell");
      const composer = page.getByTestId("chat-composer");
      const userBubble = page.locator(".chat-bubble.user").first();

      await expect(userBubble).toBeVisible();
      await expect(composer).toBeVisible();
      await expectNoHorizontalOverflow(page);

      const mainBox = await chatMain.boundingBox();
      const headerBox = await chatHeader.boundingBox();
      const scrollBox = await chatScroll.boundingBox();
      const shellBox = await composerShell.boundingBox();
      const composerBox = await composer.boundingBox();
      const userBox = await userBubble.boundingBox();

      expect(mainBox).not.toBeNull();
      expect(headerBox).not.toBeNull();
      expect(scrollBox).not.toBeNull();
      expect(shellBox).not.toBeNull();
      expect(composerBox).not.toBeNull();
      expect(userBox).not.toBeNull();

      expect(headerBox!.height).toBeLessThanOrEqual(80);
      expect(scrollBox!.x + scrollBox!.width).toBeLessThanOrEqual(mainBox!.x + mainBox!.width + 1);
      expect(shellBox!.x + shellBox!.width).toBeLessThanOrEqual(mainBox!.x + mainBox!.width + 1);
      expect(Math.abs(shellBox!.width - 48 - composerBox!.width)).toBeLessThanOrEqual(2);
      expect(mainBox!.x + mainBox!.width - (userBox!.x + userBox!.width)).toBeLessThanOrEqual(48);
    }
  } finally {
    await deleteKnowledgeBase(api, knowledgeBase.id);
  }
});

test("mcp unified card tabs switch cleanly with balanced interior card padding", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/mcp");

  const card = page.locator(".mcp-setup-card");
  await expect(card).toBeVisible();

  const keyTab = card.getByRole("tab", { name: /生成 MCP 密钥|Create an MCP key/ });
  const configTab = card.getByRole("tab", { name: /客户端配置|Client configuration/ });
  await expect(keyTab).toHaveAttribute("aria-selected", "true");

  const panel1Content = card.locator(".mcp-key-grid");
  await expect(panel1Content).toBeVisible();
  const cardBox = await card.boundingBox();
  const panel1Box = await panel1Content.boundingBox();
  expect(cardBox).not.toBeNull();
  expect(panel1Box).not.toBeNull();
  expect(panel1Box!.x - cardBox!.x).toBeGreaterThanOrEqual(20);
  expect(cardBox!.x + cardBox!.width - (panel1Box!.x + panel1Box!.width)).toBeGreaterThanOrEqual(20);

  await configTab.click();
  await expect(configTab).toHaveAttribute("aria-selected", "true");
  const panel2Content = card.locator(".mcp-setup-panel > .token-box");
  await expect(panel2Content).toBeVisible();
  const panel2Box = await panel2Content.boundingBox();
  expect(panel2Box).not.toBeNull();
  expect(panel2Box!.x - cardBox!.x).toBeGreaterThanOrEqual(20);
  expect(cardBox!.x + cardBox!.width - (panel2Box!.x + panel2Box!.width)).toBeGreaterThanOrEqual(20);
  await expectNoHorizontalOverflow(page);
});

test("ops and admin dense tables dynamically fill remaining desktop height cleanly", async ({ page }) => {
  const counters = Object.fromEntries(
    Array.from({ length: 30 }, (_, index) => [
      `http_requests_total{method=GET,path=/api/v1/knowledge-bases/${index},status=200}`,
      (index + 1) * 7,
    ]),
  );
  const timings = Object.fromEntries(
    Array.from({ length: 30 }, (_, index) => [
      `http_request_duration_ms{method=POST,path=/api/v1/documents/${index}/search}`,
      { count: index + 4, avgMs: 24.5 + index, maxMs: 1394.544 + index },
    ]),
  );
  const deadLetters = Array.from({ length: 30 }, (_, index) => ({
    id: index + 1,
    idempotencyKey: `idem-${index + 1}`,
    taskType: "ingest_document",
    stage: "chunk_embed",
    attempts: 3,
    lastError: `upstream timeout on partition ${index + 1}`,
    status: "FAILED",
    createdAt: "2026-12-24T05:00:00Z",
  }));
  const apiKeys = Array.from({ length: 30 }, (_, index) => ({
    id: `key-${index + 1}`,
    name: `ops-key-${index + 1}`,
    keyPrefix: `rk_${index + 1}`,
    capabilities: ["knowledge_base:read", "chat"],
    createdAt: "2026-12-24T05:00:00Z",
  }));

  await page.route("**/api/v1/ops/metrics", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        startedAt: "2026-12-24T01:00:00Z",
        queues: {
          ingest: { pending: 0, active: 0, retry: 0, dead: 0 },
          index: { pending: 0, active: 0, retry: 0, dead: 0 },
          eval: { pending: 0, active: 0, retry: 0, dead: 0 },
          projection: { pending: 0, active: 0, retry: 0, dead: 0 },
        },
        counters,
        timings,
      }),
    });
  });
  await page.route("**/api/v1/ops/dead-letters**", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ items: deadLetters }),
    });
  });
  await page.route("**/api/v1/api-keys", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ items: apiKeys }),
    });
  });

  const members = Array.from({ length: 30 }, (_, index) => ({
    userId: `user-${index + 1}`,
    displayName: `Operator ${index + 1}`,
    email: `operator${index + 1}@example.com`,
    role: index === 0 ? "owner" : "member",
  }));
  const auditRows = Array.from({ length: 20 }, (_, index) => ({
    id: `audit-${index + 1}`,
    createdAt: "2026-12-24T05:00:00Z",
    actorId: `user-${index + 1}`,
    ipAddress: "127.0.0.1",
    action: "knowledge_base.read",
    resourceType: "knowledge_base",
    resourceId: `kb-${index + 1}`,
    allowed: true,
    reason: "allowed by role",
    requestId: `req-${index + 1}`,
  }));

  await page.route("**/api/v1/tenant/members", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ items: members }),
    });
  });
  await page.route("**/api/v1/audit**", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ items: auditRows, total: 100, limit: 20, offset: 0 }),
    });
  });
  await page.route("**/api/v1/models/catalog", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        items: [
          { model: "qwen-plus", provider: "dashscope", capability: "chat", version: "2026-01", dimension: 0, source: "deployment" },
          { model: "text-embedding-v3", provider: "dashscope", capability: "embedding", version: "v3", dimension: 1024, source: "deployment" },
        ],
      }),
    });
  });
  await page.route("**/api/v1/models/providers", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        items: Array.from({ length: 12 }, (_, index) => ({
          id: `prov-${index + 1}`,
          name: `Provider ${index + 1}`,
          kind: "openai_compatible",
          baseUrl: `https://api${index + 1}.example.com/v1`,
          enabled: index % 2 === 0,
          models: [{ id: `m-${index + 1}`, model: `gpt-4o-mini-${index + 1}`, capability: "chat", supportsVision: index === 0 }],
        })),
      }),
    });
  });
  await page.route("**/api/v1/models/vision", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        mode: "inherit",
        model: "",
        effectiveModel: "gpt-4o-mini-1",
        effectiveSource: "deployment",
        deploymentModel: "gpt-4o-mini-1",
      }),
    });
  });

  for (const viewport of [
    { width: 1440, height: 900 },
    { width: 1680, height: 960 },
  ]) {
    await page.setViewportSize(viewport);

    await page.goto("/ops");
    const metricBodies = page.locator(".capped-table-metrics .ant-table-body");
    await expect(metricBodies).toHaveCount(2);
    for (const index of [0, 1]) {
      const body = metricBodies.nth(index);
      await expect(body).toBeVisible();
      const dims = await body.evaluate((el) => ({
        clientHeight: el.clientHeight,
        scrollHeight: el.scrollHeight,
      }));
      expect(dims.scrollHeight).toBeGreaterThan(dims.clientHeight);
    }
    const metricsCard = page.locator(".ops-stack .ant-card").first();
    const cardBox = await metricsCard.boundingBox();
    expect(cardBox).not.toBeNull();
    expect(cardBox!.y + cardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
    expect(cardBox!.y + cardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);
    const maxMetricBox = await page.locator(".capped-table-metrics").nth(1).locator(".ops-metric-value").first().boundingBox();
    expect(maxMetricBox).not.toBeNull();
    expect(maxMetricBox!.height).toBeLessThanOrEqual(28);

    await page.getByRole("tab", { name: /失败任务|Dead letters/ }).click();
    const deadLettersCard = page.locator(".ant-card:has(.capped-table-dead-letters)");
    const deadLettersTable = page.locator(".capped-table-dead-letters");
    await expect(deadLettersTable).toBeVisible();
    const dlCardBox = await deadLettersCard.boundingBox();
    expect(dlCardBox).not.toBeNull();
    expect(dlCardBox!.y + dlCardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
    expect(dlCardBox!.y + dlCardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);

    await page.getByRole("tab", { name: /API 密钥|API keys/ }).click();
    const apiKeysCard = page.locator(".ant-card:has(.capped-table-api-keys)");
    const apiKeysTable = page.locator(".capped-table-api-keys");
    await expect(apiKeysTable).toBeVisible();
    const akCardBox = await apiKeysCard.boundingBox();
    expect(akCardBox).not.toBeNull();
    expect(akCardBox!.y + akCardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
    expect(akCardBox!.y + akCardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);

    await page.goto("/admin");
    await page.getByRole("tab", { name: /成员|Members/ }).click();
    const membersCard = page.locator(".ant-card:has(.capped-table-members)");
    await expect(page.locator(".capped-table-members")).toBeVisible();
    const mCardBox = await membersCard.boundingBox();
    expect(mCardBox).not.toBeNull();
    expect(mCardBox!.y + mCardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
    expect(mCardBox!.y + mCardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);

    await page.getByRole("tab", { name: /审计|Audit/ }).click();
    const auditCard = page.locator(".ant-card:has(.capped-table-audit)");
    await expect(page.locator(".capped-table-audit")).toBeVisible();
    const aCardBox = await auditCard.boundingBox();
    expect(aCardBox).not.toBeNull();
    expect(aCardBox!.y + aCardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
    expect(aCardBox!.y + aCardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);

    await page.getByRole("tab", { name: /模型服务|Model services/ }).click();
    const deploymentCard = page.locator(".deployment-models-card");
    const visionCard = page.locator(".vision-model-card");
    const providersCard = page.locator(".model-providers-card");
    await expect(deploymentCard.locator(".capped-table")).toBeVisible();
    await expect(visionCard).toBeVisible();
    await expect(providersCard.locator(".capped-table-providers")).toBeVisible();
    const pDims = await providersCard.locator(".capped-table-providers .ant-table-body").evaluate((el) => ({
      clientHeight: el.clientHeight,
      scrollHeight: el.scrollHeight,
    }));
    expect(pDims.scrollHeight).toBeGreaterThan(pDims.clientHeight);
    const pCardBox = await providersCard.boundingBox();
    expect(pCardBox).not.toBeNull();
    if (viewport.height >= 960) {
      expect(pCardBox!.y + pCardBox!.height).toBeLessThanOrEqual(viewport.height - 20);
      expect(pCardBox!.y + pCardBox!.height).toBeGreaterThanOrEqual(viewport.height - 40);
    } else {
      expect(pCardBox!.y + pCardBox!.height).toBeLessThanOrEqual(viewport.height + 20);
    }
    await expectNoHorizontalOverflow(page);
  }
});

test("ops and admin top tabs stay sticky under topbar on mobile viewports", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });

  const longCounters = Object.fromEntries(
    Array.from({ length: 24 }, (_, index) => [`http_requests_total{idx=${index}}`, index + 1]),
  );
  await page.route("**/api/v1/ops/metrics", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ startedAt: "2026-12-24T01:00:00Z", queues: {}, counters: longCounters, timings: {} }),
    });
  });

  await page.goto("/ops");
  const opsNav = page.locator(".ops-tabs > .ant-tabs-nav");
  await expect(opsNav).toBeVisible();
  await page.waitForFunction(() => document.documentElement.scrollHeight > window.innerHeight + 320);
  await page.evaluate(() => window.scrollTo(0, 320));
  const opsNavBox = await opsNav.boundingBox();
  expect(opsNavBox).not.toBeNull();
  expect(Math.abs(opsNavBox!.y - 58)).toBeLessThanOrEqual(2);
  await expectNoHorizontalOverflow(page);

  await page.route("**/api/v1/tenant/members", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        items: Array.from({ length: 24 }, (_, index) => ({
          userId: `user-${index + 1}`,
          displayName: `Operator ${index + 1}`,
          email: `operator${index + 1}@example.com`,
          role: "member",
        })),
      }),
    });
  });
  await page.goto("/admin");
  await page.getByRole("tab", { name: /成员|Members/ }).click();
  const adminNav = page.locator(".admin-tabs > .ant-tabs-nav");
  await expect(adminNav).toBeVisible();
  // Wait for the lazy-loaded TenantMembersTab chunk and mocked 24-row table to
  // render so the viewport is actually tall enough to scroll to y=320.
  await expect(page.getByText("operator1@example.com")).toBeVisible();
  await page.waitForFunction(() => document.documentElement.scrollHeight > window.innerHeight + 320);
  await page.evaluate(() => window.scrollTo(0, 320));
  const adminNavBox = await adminNav.boundingBox();
  expect(adminNavBox).not.toBeNull();
  expect(Math.abs(adminNavBox!.y - 58)).toBeLessThanOrEqual(2);
  await expectNoHorizontalOverflow(page);
});
