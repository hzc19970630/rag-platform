import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { I18nextProvider } from "react-i18next";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { AccessReviewsTab } from "./AccessReviewsTab";
import { LegalHoldsTab } from "./LegalHoldsTab";

const apiMock = vi.fn();

vi.mock("../../api/client", () => ({
  api: (...args: unknown[]) => apiMock(...args),
  apiBlob: vi.fn(),
  jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
}));

function renderWithProviders(ui: React.ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <I18nextProvider i18n={i18n}>
        <AntdApp>{ui}</AntdApp>
      </I18nextProvider>
    </QueryClientProvider>,
  );
}

describe("B33 & B32 Admin Compliance Tabs", () => {
  beforeEach(() => {
    apiMock.mockReset();
    apiMock.mockImplementation((path: string) => {
      if (path.startsWith("/access-reviews/findings")) {
        return Promise.resolve({
          tenantId: "tenant-a",
          generatedAt: "2026-12-29T12:00:00Z",
          inactiveDays: 90,
          findings: [
            {
              id: "single_owner:tenant-a",
              category: "single_owner_tenant",
              severity: "high",
              subjectType: "tenant",
              subjectId: "tenant-a",
              subjectLabel: "tenant-a",
              detail: "tenant has 1 owner(s)",
              recommendedAction: "assign_backup_owner",
            },
          ],
        });
      }
      if (path === "/access-reviews") {
        return Promise.resolve({
          items: [
            {
              id: "arc-1",
              tenantId: "tenant-a",
              name: "Q4 Quarterly Review",
              description: "",
              scopeType: "tenant",
              scopeId: "",
              cycle: "quarterly",
              reviewerId: "owner-a",
              dueAt: "2027-01-15T00:00:00Z",
              staleDays: 90,
              status: "OPEN",
              createdBy: "owner-a",
              createdAt: "2026-12-29T12:00:00Z",
              updatedAt: "2026-12-29T12:00:00Z",
              summary: { totalItems: 3, pendingItems: 2, confirmedItems: 1, revokedItems: 0, exceptionItems: 0, riskItems: 1 },
            },
          ],
        });
      }
      if (path === "/legal-holds") {
        return Promise.resolve({
          items: [
            {
              id: "lh-1",
              tenantId: "tenant-a",
              scopeType: "document",
              scopeId: "doc-1",
              caseNumber: "CASE-2026-009",
              reason: "Litigation preservation",
              custodian: "owner-a",
              createdBy: "owner-a",
              startsAt: "2026-12-29T12:00:00Z",
              status: "ACTIVE",
              effectiveActive: true,
              dualControl: true,
              createdAt: "2026-12-29T12:00:00Z",
              updatedAt: "2026-12-29T12:00:00Z",
            },
          ],
        });
      }
      if (path === "/retention-policies") {
        return Promise.resolve({
          items: [
            {
              id: "rp-1",
              tenantId: "tenant-a",
              knowledgeBaseId: "",
              retentionDays: 14,
              effectiveRetentionDays: 14,
              expiryAction: "keep_metadata_only",
              autoExpireDays: 365,
              dualControlRelease: true,
              source: "tenant",
            },
          ],
        });
      }
      if (path === "/ediscovery/exports") {
        return Promise.resolve({
          items: [
            {
              id: "ed-1",
              tenantId: "tenant-a",
              caseNumber: "CASE-2026-009",
              status: "COMPLETED",
              bundleSha256: "abcdef0123456789abcdef0123456789",
              manifestSha256: "1234567890abcdef",
              bundleSizeBytes: 2048,
              documentCount: 2,
              versionCount: 3,
              citationCount: 1,
              auditEventCount: 5,
              requestedBy: "owner-a",
              createdAt: "2026-12-29T12:00:00Z",
              updatedAt: "2026-12-29T12:00:00Z",
            },
          ],
        });
      }
      return Promise.resolve({ items: [] });
    });
  });

  it("renders B33 findings and access review campaigns with localized enums", async () => {
    await i18n.changeLanguage("zh-CN");
    renderWithProviders(<AccessReviewsTab active />);
    expect(await screen.findByText("Q4 Quarterly Review")).toBeInTheDocument();
    expect(await screen.findByText("单一组织所有者")).toBeInTheDocument();
    expect(await screen.findByText("高风险")).toBeInTheDocument();
    expect(await screen.findByText("每季度")).toBeInTheDocument();
    expect(await screen.findByText("增设备份所有者")).toBeInTheDocument();
    expect(screen.queryByText("single_owner_tenant")).not.toBeInTheDocument();
    expect(screen.queryByText("quarterly")).not.toBeInTheDocument();
  });

  it("renders B32 legal holds, retention policies, and eDiscovery exports with localized enums", async () => {
    await i18n.changeLanguage("zh-CN");
    renderWithProviders(<LegalHoldsTab active />);
    expect((await screen.findAllByText("CASE-2026-009")).length).toBeGreaterThanOrEqual(2);
    expect(await screen.findByText("ed-1")).toBeInTheDocument();
    expect(await screen.findByText("文档")).toBeInTheDocument();
    expect(await screen.findByText("已完成")).toBeInTheDocument();
    expect(await screen.findByText("文档 2")).toBeInTheDocument();
    expect(screen.queryByText("COMPLETED")).not.toBeInTheDocument();
  });

  it("preserves unsaved retention policy edits when policies refetch in the background", async () => {
    await i18n.changeLanguage("zh-CN");
    let policyFetches = 0;
    const baseImpl = apiMock.getMockImplementation()!;
    apiMock.mockImplementation((path: string) => {
      if (path === "/retention-policies") {
        policyFetches += 1;
        return Promise.resolve({
          items: [
            {
              id: "rp-1",
              tenantId: "tenant-a",
              knowledgeBaseId: "",
              retentionDays: policyFetches === 1 ? 14 : 30,
              effectiveRetentionDays: policyFetches === 1 ? 14 : 30,
              expiryAction: "keep_metadata_only",
              autoExpireDays: 365,
              dualControlRelease: true,
              source: "tenant",
            },
          ],
        });
      }
      return baseImpl(path);
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <I18nextProvider i18n={i18n}>
          <AntdApp>
            <LegalHoldsTab active />
          </AntdApp>
        </I18nextProvider>
      </QueryClientProvider>,
    );

    const retentionInput = await screen.findByDisplayValue("14");
    fireEvent.change(retentionInput, { target: { value: "90" } });
    expect((retentionInput as HTMLInputElement).value).toBe("90");

    await client.invalidateQueries({ queryKey: ["retention-policies"] });
    await waitFor(() => expect(policyFetches).toBeGreaterThanOrEqual(2));
    expect((retentionInput as HTMLInputElement).value).toBe("90");
  });
});
