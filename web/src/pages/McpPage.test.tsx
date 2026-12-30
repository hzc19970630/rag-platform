import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { SessionProvider } from "../session";
import { meWith } from "../test/fixtures";
import {
  buildMcpClientConfig,
  buildMcpRemoteConfig,
  evidenceCount,
  MCP_PROBE_TIMEOUT_MS,
  McpPage,
  mcpDefaultKeyName,
  mcpExpiry,
  mcpKeyRequest,
} from "./McpPage";

function renderPage(capabilities: string[]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <MemoryRouter>
          <SessionProvider value={meWith(capabilities)}>
            <McpPage />
          </SessionProvider>
        </MemoryRouter>
      </AntdApp>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("mcp key request", () => {
  it("only carries knowledge_base:read, chat and the selected knowledge bases", () => {
    expect(mcpKeyRequest("mcp-demo", ["kb-1", "kb-2"])).toEqual({
      name: "mcp-demo",
      capabilities: ["knowledge_base:read", "chat"],
      knowledgeBaseIds: ["kb-1", "kb-2"],
    });
  });

  it("adds expiry and per-key rate limit only when configured", () => {
    expect(mcpKeyRequest("mcp-demo", ["kb-1"], "2026-12-12T00:00:00.000Z", 60, ["search", "list_documents", "get_citation"])).toMatchObject({
      expiresAt: "2026-12-12T00:00:00.000Z",
      rateLimitPerMinute: 60,
      allowedMcpTools: ["search", "list_documents", "get_citation"],
    });
    expect(mcpKeyRequest("mcp-demo", ["kb-1"], undefined, 0, [])).not.toHaveProperty("rateLimitPerMinute");
    expect(mcpKeyRequest("mcp-demo", ["kb-1"], undefined, 0, [])).not.toHaveProperty("allowedMcpTools");
    expect(mcpKeyRequest("mcp-demo", ["kb-1"])).not.toHaveProperty("expiresAt");
  });

  it("adds mcp:write and business capabilities only when write opt-in is enabled", () => {
    expect(mcpKeyRequest("mcp-write", ["kb-1"], undefined, 60, ["upload_document"], { writeEnabled: true })).toEqual({
      name: "mcp-write",
      capabilities: ["knowledge_base:read", "chat", "knowledge_base:write", "mcp:write"],
      knowledgeBaseIds: ["kb-1"],
      rateLimitPerMinute: 60,
      allowedMcpTools: ["upload_document"],
    });
    expect(mcpKeyRequest("mcp-acl", ["kb-1"], undefined, 0, [], { writeEnabled: true, manageFolderAcl: true }).capabilities)
      .toContain("knowledge_base:manage_members");
  });
});

describe("mcp key expiry", () => {
  it("turns day presets into an absolute timestamp and keeps never-expire unset", () => {
    const now = new Date("2026-11-12T00:00:00.000Z");
    expect(mcpExpiry(30, now)).toBe("2026-12-12T00:00:00.000Z");
    expect(mcpExpiry(7, now)).toBe("2026-11-19T00:00:00.000Z");
    expect(mcpExpiry(0, now)).toBeUndefined();
  });
});

describe("mcp default key name", () => {
  it("uses the single knowledge base name and a count for multi-select", () => {
    expect(mcpDefaultKeyName([])).toBe("");
    expect(mcpDefaultKeyName([{ name: "Demo handbook" }])).toBe("mcp-Demo handbook");
    expect(mcpDefaultKeyName([{ name: "A" }, { name: "B" }])).toBe("mcp-2-knowledge-bases");
  });
});

describe("mcp client configuration", () => {
  it("passes the API URL and key through stdio and remote HTTP/SSE configs", () => {
    const config = JSON.parse(buildMcpClientConfig({
      apiUrl: "http://localhost:8082/api/v1",
      apiKey: "rk_example",
      command: "/opt/rag-mcp",
    }));
    expect(config.mcpServers["rag-platform"]).toEqual({
      command: "/opt/rag-mcp",
      env: {
        RAG_API_URL: "http://localhost:8082/api/v1",
        RAG_API_KEY: "rk_example",
      },
    });
    const withDefault = JSON.parse(buildMcpClientConfig({
      apiUrl: "http://localhost:8082/api/v1",
      apiKey: "rk_example",
      command: "rag-mcp",
      defaultKnowledgeBaseId: "kb-1",
    }));
    expect(withDefault.mcpServers["rag-platform"].env.RAG_DEFAULT_KNOWLEDGE_BASE_ID).toBe("kb-1");

    const remoteHttp = JSON.parse(buildMcpRemoteConfig({
      apiUrl: "http://192.168.6.45:8082/api/v1",
      apiKey: "rk_example",
      transport: "remote_http",
    }));
    expect(remoteHttp.mcpServers["rag-platform"]).toEqual({
      type: "streamable-http",
      url: "http://192.168.6.45:8082/api/v1/mcp",
      headers: { Authorization: "Bearer rk_example" },
    });

    const remoteSse = JSON.parse(buildMcpRemoteConfig({
      apiUrl: "http://192.168.6.45:8082/api/v1",
      apiKey: "rk_example",
      transport: "remote_sse",
    }));
    expect(remoteSse.mcpServers["rag-platform"]).toEqual({
      type: "sse",
      url: "http://192.168.6.45:8082/api/v1/mcp/sse",
      headers: { Authorization: "Bearer rk_example" },
    });
  });

  it("counts evidence items defensively", () => {
    expect(evidenceCount({ items: [{ id: 1 }, { id: 2 }] })).toBe(2);
    expect(evidenceCount({ evidence: { items: [{ id: 1 }] } })).toBe(1);
    expect(evidenceCount({})).toBe(0);
    expect(evidenceCount(undefined)).toBe(0);
  });
});

describe("mcp page access", () => {
  it("shows the permission notice to users without tenant administration", async () => {
    renderPage(["knowledge_base:read"]);
    expect(await screen.findByText(i18n.t("mcp.noPermission"))).toBeInTheDocument();
  });

  it("renders the unified key and configuration tabs for tenant operators", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Demo handbook" }] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })));

    renderPage(["knowledge_base:read", "tenant:admin"]);

    expect(await screen.findByRole("tab", { name: new RegExp(i18n.t("mcp.keyStepTitle")) })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) })).toBeInTheDocument();
    expect(await screen.findByPlaceholderText("mcp-Demo handbook")).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.toolsTitle"))).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.resourcesTitle"))).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.promptsTitle"))).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.wrapperTitle"))).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.releaseTitle"))).toBeInTheDocument();

    fireEvent.click(screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) }));
    expect(await screen.findByText(i18n.t("mcp.selfCheckTitle"))).toBeInTheDocument();
    expect(screen.getByText(i18n.t("mcp.clients.qoder.label"))).toBeInTheDocument();
  });

  it("creates an MCP key and switches to client configuration after saving the token", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/knowledge-bases")) {
        return new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Demo handbook" }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/api-keys") && init?.method === "POST") {
        return new Response(JSON.stringify({ token: "rk_test_secret_123" }), {
          status: 201,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("{}", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPage(["knowledge_base:read", "tenant:admin"]);

    expect(await screen.findByPlaceholderText("mcp-Demo handbook")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: i18n.t("mcp.allowedToolsPresetSearchOnly") }));
    fireEvent.click(screen.getByRole("button", { name: new RegExp(i18n.t("mcp.createKey")) }));

    expect(await screen.findByText("rk_test_secret_123")).toBeInTheDocument();
    expect(screen.getByText(new RegExp(i18n.t("mcp.tokenToolsScope", { tools: "search, list_documents, get_citation" })))).toBeInTheDocument();
    const apiKeyPost = fetchMock.mock.calls.find(
      ([url, init]) => String(url).endsWith("/api-keys") && init?.method === "POST",
    );
    expect(JSON.parse(String(apiKeyPost?.[1]?.body ?? "{}"))).toMatchObject({
      allowedMcpTools: ["search", "list_documents", "get_citation"],
    });

    fireEvent.click(screen.getByRole("button", { name: i18n.t("mcp.savedToken") }));

    const configTab = screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) });
    expect(configTab).toHaveAttribute("aria-selected", "true");
    expect(await screen.findByText(/"RAG_API_KEY": "rk_test_secret_123"/)).toBeInTheDocument();
  });

  it("self-checks against /me, skips disallowed document check, and probes remote MCP", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/knowledge-bases")) {
        return new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Demo handbook" }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/me")) {
        return new Response(JSON.stringify({
          principal: { allowedMcpTools: ["search", "get_citation"] },
          scope: { knowledgeBaseIds: ["kb-1"] },
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/search")) {
        return new Response(JSON.stringify({ items: [{ chunkId: "c1" }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/mcp")) {
        return new Response(JSON.stringify({ jsonrpc: "2.0", id: 1, result: { protocolVersion: "2025-03-26" } }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("{}", { status: 403 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPage(["knowledge_base:read", "tenant:admin"]);
    await screen.findByPlaceholderText("mcp-Demo handbook");

    fireEvent.click(screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) }));
    fireEvent.change(await screen.findByPlaceholderText(i18n.t("mcp.pasteKey")), {
      target: { value: "rk_restricted_123" },
    });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("mcp.runSelfCheck") }));

    expect(await screen.findByText(new RegExp(i18n.t("mcp.checkToolDisabled", { tool: "list_documents" })))).toBeInTheDocument();
    expect(await screen.findByText(new RegExp(i18n.t("mcp.checkSearchOk", { count: 1 })))).toBeInTheDocument();
    expect(await screen.findByText(new RegExp(i18n.t("mcp.checkRemoteOk", { protocol: "2025-03-26" })))).toBeInTheDocument();
  });

  it("aborts in-flight self-check probes on unmount and enforces probe timeout", async () => {
    let probeSignal: AbortSignal | undefined;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/knowledge-bases")) {
        return new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Demo handbook" }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      probeSignal = init?.signal ?? undefined;
      return await new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }));

    const view = renderPage(["knowledge_base:read", "tenant:admin"]);
    await screen.findByPlaceholderText("mcp-Demo handbook");

    fireEvent.click(screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) }));
    fireEvent.change(await screen.findByPlaceholderText(i18n.t("mcp.pasteKey")), {
      target: { value: "rk_hang_123" },
    });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("mcp.runSelfCheck") }));

    await waitFor(() => expect(probeSignal).toBeDefined());
    expect(probeSignal?.aborted).toBe(false);

    view.unmount();
    expect(probeSignal?.aborted).toBe(true);
    expect(MCP_PROBE_TIMEOUT_MS).toBeGreaterThan(0);
  });

  it("fails a stalled self-check probe with timeout error when MCP_PROBE_TIMEOUT_MS elapses", async () => {
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/knowledge-bases")) {
        return Promise.resolve(new Response(JSON.stringify({ items: [{ id: "kb-1", name: "Demo handbook" }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }));
      }
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      });
    }));

    renderPage(["knowledge_base:read", "tenant:admin"]);
    await screen.findByPlaceholderText("mcp-Demo handbook");

    fireEvent.click(screen.getByRole("tab", { name: new RegExp(i18n.t("mcp.configStepTitle")) }));
    fireEvent.change(await screen.findByPlaceholderText(i18n.t("mcp.pasteKey")), {
      target: { value: "rk_timeout_123" },
    });

    vi.useFakeTimers();
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: i18n.t("mcp.runSelfCheck") }));
      await vi.advanceTimersByTimeAsync(MCP_PROBE_TIMEOUT_MS + 50);
    });
    vi.useRealTimers();

    expect(await screen.findByText(new RegExp(i18n.t("errors.timeout")))).toBeInTheDocument();
  });
});
