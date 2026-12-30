import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { TenantQuota } from "../api/types";
import i18n from "../i18n";
import { SessionProvider } from "../session";
import { meWith } from "../test/fixtures";
import { AdminPage, quotaDraftFrom, quotaPatchFrom } from "./AdminPage";

const quota: TenantQuota = {
  maxDocuments: { value: 100, default: 50, source: "tenant", unlimited: false },
  maxStorageBytes: { value: 0, default: 1073741824, source: "tenant", unlimited: true },
  chatRequestsPerDay: { value: 20, default: 20, source: "deployment", unlimited: false },
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("admin quota draft", () => {
  it("maps inherited fields to empty inputs and keeps explicit zero", () => {
    expect(quotaDraftFrom(quota)).toEqual({
      maxDocuments: 100,
      maxStorageMb: 0,
      chatRequestsPerDay: null,
    });
  });

  it("omits empty fields so PATCH restores inheritance", () => {
    expect(quotaPatchFrom({ maxDocuments: 0, maxStorageMb: 5, chatRequestsPerDay: null })).toEqual({
      maxDocuments: 0,
      maxStorageBytes: 5 * 1024 * 1024,
    });
  });
});

describe("admin page access", () => {
  it("shows the permission notice to non-operators without querying", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={meWith(["knowledge_base:read"])}>
            <AdminPage />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(i18n.t("admin.noPermission"))).toBeInTheDocument();
  });

  it("gates tab queries by active tab and does not clobber dirty quota edits on background refetch", async () => {
    let quotaFetches = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/tenant")) {
        return new Response(JSON.stringify({
          id: "tenant-1",
          name: "Acme",
          knowledgeBases: 2,
          documents: 10,
          storageBytes: 1024,
          chatQuestionsToday: 5,
          members: { total: 3, owners: 1, admins: 1, members: 1, viewers: 0 },
          createdAt: "2026-12-01T00:00:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/tenant/quota")) {
        quotaFetches += 1;
        return new Response(JSON.stringify({
          ...quota,
          maxDocuments: { value: quotaFetches === 1 ? 100 : 120, default: 50, source: "tenant", unlimited: false },
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/tenant/members")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/audit")) {
        return new Response(JSON.stringify({ items: [], total: 0, limit: 20, offset: 0 }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <SessionProvider value={meWith(["knowledge_base:read", "tenant:admin"])}>
            <AdminPage />
          </SessionProvider>
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByText("Acme")).toBeInTheDocument();
    const initialUrls = fetchMock.mock.calls.map(([input]) => String(input));
    expect(initialUrls.some((u) => u.endsWith("/tenant/members"))).toBe(false);
    expect(initialUrls.some((u) => u.includes("/audit"))).toBe(false);

    // Edit maxDocuments input -> background refetch must preserve unsaved input "250".
    const maxDocsInput = await screen.findByDisplayValue("100");
    fireEvent.change(maxDocsInput, { target: { value: "250" } });
    expect((maxDocsInput as HTMLInputElement).value).toBe("250");

    await client.invalidateQueries({ queryKey: ["tenant", "quota"] });
    await waitFor(() => expect(quotaFetches).toBeGreaterThanOrEqual(2));
    expect((maxDocsInput as HTMLInputElement).value).toBe("250");

    // Switching to members tab triggers /tenant/members on demand.
    fireEvent.click(screen.getByRole("tab", { name: new RegExp(i18n.t("admin.tabs.members")) }));
    await waitFor(() => {
      expect(fetchMock.mock.calls.some(([input]) => String(input).endsWith("/tenant/members"))).toBe(true);
    });
  });
});
