import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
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
});
