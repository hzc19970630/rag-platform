import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { buildBudgetPolicyPayload, OpsBudgetsTab } from "./OpsBudgetsTab";

describe("buildBudgetPolicyPayload", () => {
  it("normalizes non-negative thresholds and preserves scope", () => {
    const payload = buildBudgetPolicyPayload({
      knowledgeBaseId: " kb-1 ",
      dailyTokenWarn: 1000.8,
      dailyTokenLimit: 5000,
      monthlyTokenWarn: -10,
      monthlyTokenLimit: 50000,
      dailyCostWarnUsd: 1.5,
      dailyCostLimitUsd: 5,
      monthlyCostWarnUsd: 20,
      monthlyCostLimitUsd: 100,
      enabled: true,
    });
    expect(payload).toEqual({
      knowledge_base_id: "kb-1",
      daily_token_warn: 1000,
      daily_token_limit: 5000,
      monthly_token_warn: 0,
      monthly_token_limit: 50000,
      daily_cost_warn_usd: 1.5,
      daily_cost_limit_usd: 5,
      monthly_cost_warn_usd: 20,
      monthly_cost_limit_usd: 100,
      enabled: true,
    });
  });
});

describe("OpsBudgetsTab", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders summary totals, active warning banner, policies, and breakdowns", async () => {
    await i18n.changeLanguage("en-US");
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof Request ? input.url : String(input);
      if (url.includes("/ops/model-usage")) {
        return new Response(JSON.stringify({
          windowDays: 30,
          today: { promptTokens: 800, completionTokens: 400, totalTokens: 1200, estimatedCostUsd: 0.0125, requestCount: 4, fallbackCount: 1 },
          month: { promptTokens: 8000, completionTokens: 4000, totalTokens: 12000, estimatedCostUsd: 0.125, requestCount: 40, fallbackCount: 2 },
          window: { promptTokens: 8000, completionTokens: 4000, totalTokens: 12000, estimatedCostUsd: 0.125, requestCount: 40, fallbackCount: 2 },
          byKnowledgeBase: [
            { knowledgeBaseId: "kb-1", knowledgeBaseName: "Handbook", dailyTokens: 1200, monthlyTokens: 12000, windowTokens: 12000, dailyCostUsd: 0.0125, monthlyCostUsd: 0.125, windowCostUsd: 0.125, requestCount: 40, fallbackCount: 2 },
          ],
          byModel: [
            { model: "gpt-4o-mini", provider: "openai", operation: "chat", dailyTokens: 1200, monthlyTokens: 12000, windowTokens: 12000, dailyCostUsd: 0.0125, monthlyCostUsd: 0.125, windowCostUsd: 0.125, requestCount: 40, fallbackCount: 2 },
          ],
          budgetStatuses: [
            {
              policy: {
                id: "mbp-1", tenantId: "tenant-1", knowledgeBaseId: "kb-1", knowledgeBaseName: "Handbook",
                dailyTokenWarn: 1000, dailyTokenLimit: 5000, monthlyTokenWarn: 0, monthlyTokenLimit: 0,
                dailyCostWarnUsd: 0, dailyCostLimitUsd: 0, monthlyCostWarnUsd: 0, monthlyCostLimitUsd: 0,
                enabled: true, createdAt: "2026-06-01T00:00:00Z", updatedAt: "2026-06-01T00:00:00Z",
              },
              dailyTokens: 1200, monthlyTokens: 12000, dailyCostUsd: 0.0125, monthlyCostUsd: 0.125,
              status: "warning",
              alerts: [{ scope: "knowledge_base", knowledgeBaseId: "kb-1", window: "daily", metric: "tokens", level: "warning", current: 1200, threshold: 1000 }],
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/knowledge-bases")) {
        return new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Handbook" }] }), {
          status: 200, headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <AntdApp>
          <OpsBudgetsTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(screen.getByText("One or more budget policies have reached warning or hard limit thresholds")).toBeTruthy();
    });
    expect(screen.getByText("gpt-4o-mini")).toBeTruthy();
    expect(screen.getAllByText("Handbook").length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("Warning")).toBeTruthy();
  });
});
