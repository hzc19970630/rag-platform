import { resolve } from "node:path";
import { test, expect } from "@playwright/test";
import { createKnowledgeBase, deleteKnowledgeBase, uploadDocumentFile, waitForDocumentReady } from "./support/api";
import { loginAsAdminA } from "./support/auth";

const filename = "retrieval-handbook.md";
const fixturePath = resolve(process.cwd(), "../examples/demo/retrieval-handbook.md");

function extractFirstNonTerminalFrame(rawSSE: string): string {
  const normalized = rawSSE.replace(/\r\n/g, "\n");
  const frames = normalized
    .split("\n\n")
    .map((block) => block.trim())
    .filter((block) => block.length > 0 && block.includes("data:"));

  const nonTerminalFrames = frames.filter(
    (frame) =>
      !frame.includes("event: complete") &&
      !frame.includes('"type":"complete"') &&
      !frame.includes("event: error") &&
      !frame.includes('"type":"error"'),
  );
  const sequenced = nonTerminalFrames.find((frame) => /"sequence"\s*:\s*[1-9]\d*/.test(frame));
  return sequenced ?? nonTerminalFrames[0] ?? "";
}

test("chat SSE stream truncates mid-stream, automatically reconnects to real replay endpoint, and renders cited answer without duplicates", async ({ page }) => {
  test.setTimeout(240_000);

  await loginAsAdminA(page);

  const kbName = `e2e-real-auth-sse-${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;
  let knowledgeBaseId = "";

  try {
    const kb = await createKnowledgeBase(page.request, kbName);
    knowledgeBaseId = kb.id;

    await uploadDocumentFile(page.request, knowledgeBaseId, fixturePath, "text/markdown");
    await waitForDocumentReady(page.request, knowledgeBaseId, filename);

    await page.goto(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}`);
    await expect(page.getByRole("heading", { name: kbName, level: 2 })).toBeVisible();
    const docRow = page.getByTestId("document-name").filter({ hasText: filename }).locator("xpath=ancestor::tr");
    await expect(docRow).toBeVisible();
    await expect(docRow).toContainText(/可检索|EVIDENCE_READY/);

    // Open chat panel and start a new conversation.
    await page.getByTestId("kb-chat-toggle").click();
    const panel = page.getByTestId("kb-chat-panel");
    await expect(panel).toBeVisible();
    await panel.getByTestId("kb-chat-new").click();
    await expect(panel.getByTestId("chat-composer")).toBeVisible();

    // Intercept ONLY the initial POST /api/v1/sessions/*/messages: forward to the
    // real backend via route.fetch(), then return ONLY the first non-terminal SSE
    // frame so the stream ends cleanly before `complete` and triggers streamAnswer()
    // automatic reconnect against GET /api/v1/requests/{requestId}/events?stream=1&after=...
    let interceptedInitialPost = false;
    let capturedRequestId = "";
    await page.route("**/api/v1/sessions/*/messages", async (route) => {
      if (route.request().method() !== "POST" || interceptedInitialPost) {
        await route.continue();
        return;
      }
      interceptedInitialPost = true;
      const body = route.request().postDataJSON() as { requestId?: string } | null;
      capturedRequestId = body?.requestId ?? "";

      const upstream = await route.fetch({ timeout: 120_000 });
      expect(upstream.status()).toBe(200);
      const rawSSE = await upstream.text();
      const firstFrame = extractFirstNonTerminalFrame(rawSSE);
      expect(
        firstFrame,
        `expected at least one non-terminal SSE frame from real POST stream, got:\n${rawSSE.slice(0, 600)}`,
      ).not.toBe("");

      await route.fulfill({
        status: 200,
        headers: {
          "content-type": "text/event-stream; charset=utf-8",
          "cache-control": "no-cache",
        },
        body: `${firstFrame}\n\n`,
      });
    });

    try {
      const reconnectResponsePromise = page.waitForResponse(
        (res) => {
          if (res.request().method() !== "GET") return false;
          const url = res.url();
          return url.includes("/api/v1/requests/") && url.includes("/events") && url.includes("stream=1");
        },
        { timeout: 120_000 },
      );

      await page.getByRole("textbox", { name: "问题" }).fill(
        "how does hybrid recall combine keyword and vector results",
      );
      await page.getByRole("button", { name: /提\s*问/ }).click();

      const reconnectResponse = await reconnectResponsePromise;
      expect(interceptedInitialPost).toBe(true);
      expect(reconnectResponse.status()).toBe(200);
      expect(reconnectResponse.url()).toMatch(/[?&]after=\d+/);
      if (capturedRequestId) {
        expect(reconnectResponse.url()).toContain(`/requests/${encodeURIComponent(capturedRequestId)}/events`);
      }

      // Wait for streaming indicator to disappear and persisted history to settle.
      await expect(page.getByTestId("message-streaming")).toBeHidden({ timeout: 120_000 });

      // Assert exactly one user bubble and one assistant bubble (zero duplicate bubbles).
      await expect(page.getByTestId("message-user")).toHaveCount(1);
      await expect(page.getByTestId("message-assistant")).toHaveCount(1);

      const answer = page.getByTestId("message-assistant").first();
      await expect(answer.locator(".answer")).not.toBeEmpty();
      await expect(answer.getByTestId("citation-list").first()).toBeVisible();
    } finally {
      await page.unroute("**/api/v1/sessions/*/messages");
    }
  } finally {
    if (knowledgeBaseId) {
      try {
        await deleteKnowledgeBase(page.request, knowledgeBaseId);
      } catch (error) {
        console.warn(`cleanup knowledge base ${knowledgeBaseId} failed: ${String(error)}`);
      }
    }
  }
});
