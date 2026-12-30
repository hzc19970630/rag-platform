import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { describe, expect, it, vi } from "vitest";
import "../../i18n";
import { DepartmentsTab } from "./DepartmentsTab";

vi.mock("../../api/client", () => ({
  api: vi.fn((path: string) => {
    if (path === "/departments") {
      return Promise.resolve({
        items: [
          {
            id: "dept-risk",
            name: "风控部",
            path: "/dept-risk/",
            depth: 1,
            externalGroupKey: "corp-risk",
            source: "manual",
            memberCount: 2,
            createdAt: "2026-12-30T00:00:00Z",
            updatedAt: "2026-12-30T00:00:00Z",
          },
          {
            id: "dept-aml",
            parentId: "dept-risk",
            name: "反洗钱组",
            path: "/dept-risk/dept-aml/",
            depth: 2,
            source: "manual",
            memberCount: 1,
            createdAt: "2026-12-30T00:00:00Z",
            updatedAt: "2026-12-30T00:00:00Z",
          },
        ],
      });
    }
    if (path === "/departments/dept-risk/members") {
      return Promise.resolve({
        items: [
          {
            departmentId: "dept-risk",
            userId: "u-analyst",
            email: "analyst@bank.test",
            displayName: "张风控",
            tenantRole: "member",
            source: "scim",
            createdAt: "2026-12-30T00:00:00Z",
          },
        ],
      });
    }
    if (path === "/tenant/members") {
      return Promise.resolve({ items: [] });
    }
    return Promise.resolve({ items: [] });
  }),
  jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
}));

describe("B6-d DepartmentsTab", () => {
  it("renders department hierarchy, external group binding, and SCIM-synced members", async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <AntdApp>
          <DepartmentsTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(screen.getByText("风控部")).toBeTruthy();
      expect(screen.getByText("反洗钱组")).toBeTruthy();
      expect(screen.getByText("corp-risk")).toBeTruthy();
      expect(screen.getByText("张风控")).toBeTruthy();
    });
  });
});
