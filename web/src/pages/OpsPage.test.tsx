import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { SessionProvider } from "../session";
import { meWith } from "../test/fixtures";
import { OpsPage } from "./OpsPage";

afterEach(() => {
  vi.unstubAllGlobals();
});

function renderOpsPage(capabilities: string[]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <MemoryRouter>
          <SessionProvider value={meWith(capabilities)}>
            <OpsPage />
          </SessionProvider>
        </MemoryRouter>
      </AntdApp>
    </QueryClientProvider>,
  );
}

describe("ops mcp connections tab", () => {
  it("renders per-key connection aggregates and switches to filtered invocation logs", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.includes("/ops/metrics")) {
        return new Response(JSON.stringify({ startedAt: "2026-12-28T00:00:00Z", counters: {}, timings: {} }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/ops/dead-letters")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/api-keys")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/ops/mcp/connections")) {
        return new Response(JSON.stringify({
          windowDays: 30,
          totals: {
            totalConnections: 1,
            activeConnections: 1,
            revokedConnections: 0,
            expiredConnections: 0,
            totalCalls: 4,
            successCount: 3,
            errorCount: 1,
            denied403Count: 1,
            rateLimited429Count: 0,
            timeoutCount: 0,
            successRate: 0.75,
            avgLatencyMs: 25,
            p95LatencyMs: 42,
          },
          connections: [{
            apiKeyId: "key-1",
            apiKeyName: "mcp-finance",
            keyPrefix: "rk_fin",
            status: "active",
            capabilities: ["knowledge_base:read", "chat"],
            knowledgeBaseIds: ["kb-1"],
            allowedMcpTools: ["search", "list_documents"],
            rateLimitPerMinute: 60,
            createdAt: "2026-12-28T00:00:00Z",
            totalCalls: 4,
            successCount: 3,
            errorCount: 1,
            denied403Count: 1,
            rateLimited429Count: 0,
            timeoutCount: 0,
            successRate: 0.75,
            avgLatencyMs: 25,
            p95LatencyMs: 42,
            lastClient: "Cursor/1.2",
            lastErrorCode: "forbidden",
            tools: [{ toolName: "search", totalCalls: 4, successCount: 3, errorCount: 1, avgLatencyMs: 25, p95LatencyMs: 42 }],
          }],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/ops/mcp/invocations")) {
        return new Response(JSON.stringify({
          items: [{
            id: 1,
            apiKeyId: "key-1",
            actorId: "owner-a",
            toolName: "search",
            clientName: "Cursor/1.2",
            method: "POST",
            path: "/api/v1/search",
            statusCode: 200,
            outcome: "ok",
            durationMs: 22,
            createdAt: "2026-12-28T01:00:00Z",
          }],
          total: 1,
          limit: 30,
          offset: 0,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderOpsPage(["knowledge_base:read", "tenant:admin"]);

    fireEvent.click(await screen.findByText(i18n.t("ops.mcpConnections")));
    expect(await screen.findByText("mcp-finance")).toBeInTheDocument();
    expect(screen.getByText(i18n.t("ops.mcpToolWhitelistCount", { count: 2 }))).toBeInTheDocument();
    expect(screen.getByText("Cursor/1.2")).toBeInTheDocument();
    expect(screen.getByText("42ms")).toBeInTheDocument();

    const logsLabel = await screen.findByText(/明\s*细|Logs/);
    fireEvent.click(logsLabel.closest("button") ?? logsLabel);
    expect(await screen.findByText("search")).toBeInTheDocument();
  }, 15000);
});
