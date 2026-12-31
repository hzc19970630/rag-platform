import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { beforeEach, describe, expect, it, vi } from "vitest";
import "../../i18n";
import { DepartmentsTab } from "./DepartmentsTab";

const apiMock = vi.fn();

vi.mock("../../api/client", () => ({
  api: (...args: unknown[]) => apiMock(...args),
  jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
}));

function defaultApiImpl(path: string) {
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
        {
          id: "dept-eng",
          name: "研发部",
          path: "/eng",
          depth: 1,
          source: "manual",
          memberCount: 0,
          createdAt: "2026-12-30T00:00:00Z",
          updatedAt: "2026-12-30T00:00:00Z",
        },
        {
          id: "dept-eng-sub",
          parentId: "dept-eng",
          name: "后端组",
          path: "/eng/sub",
          depth: 2,
          source: "manual",
          memberCount: 0,
          createdAt: "2026-12-30T00:00:00Z",
          updatedAt: "2026-12-30T00:00:00Z",
        },
        {
          id: "dept-engineering",
          name: "工程效能部",
          path: "/engineering",
          depth: 1,
          source: "manual",
          memberCount: 0,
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
}

describe("B6-d DepartmentsTab", () => {
  beforeEach(() => {
    apiMock.mockReset();
    apiMock.mockImplementation(defaultApiImpl);
  });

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

  it("uses path boundary checks so editing /eng does not block /engineering as a parent", async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <AntdApp>
          <DepartmentsTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    const engNode = await screen.findByText("研发部");
    fireEvent.click(engNode);
    fireEvent.click(await screen.findByRole("button", { name: /编\s*辑/ }));

    const dialog = await screen.findByRole("dialog");
    const select = within(dialog).getByRole("combobox");
    fireEvent.mouseDown(select);

    await waitFor(() => {
      expect(document.querySelector(".ant-select-dropdown")).toBeTruthy();
    });
    const dropdown = document.querySelector(".ant-select-dropdown") as HTMLElement;
    expect(dropdown.textContent).toContain("工程效能部");
    expect(dropdown.textContent).not.toContain("后端组");
  });

  it("renders distinct card titles when no departments exist", async () => {
    apiMock.mockImplementation(() => Promise.resolve({ items: [] }));
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <AntdApp>
          <DepartmentsTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(screen.getByText("尚未创建部门")).toBeTruthy();
    });
    expect(screen.getAllByText("组织部门树")).toHaveLength(1);
    expect(screen.getByText("部门成员")).toBeTruthy();
  });
});
