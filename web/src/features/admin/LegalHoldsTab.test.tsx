import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { I18nextProvider } from "react-i18next";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { legalHoldScopeLabel } from "../../utils/enums";
import { LegalHoldsTab } from "./LegalHoldsTab";

const apiMock = vi.fn();

vi.mock("../../api/client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/client")>();
  return {
    ...actual,
    api: (...args: unknown[]) => apiMock(...args),
    apiBlob: vi.fn(),
    jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
    triggerBlobDownload: vi.fn(),
  };
});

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

describe("LegalHoldsTab", () => {
  beforeEach(() => {
    apiMock.mockReset();
    apiMock.mockImplementation((path: string) => {
      if (path === "/legal-holds") {
        return Promise.resolve({
          items: [
            {
              id: "hold-1",
              tenantId: "tenant-a",
              scopeType: "document",
              scopeId: "doc-1",
              caseNumber: "CASE-001",
              custodian: "Alice",
              reason: "Litigation preservation",
              dualControl: false,
              status: "ACTIVE",
              createdBy: "owner-a",
              createdAt: "2026-12-29T00:00:00Z",
              updatedAt: "2026-12-29T00:00:00Z",
            },
          ],
        });
      }
      if (path === "/retention-policies") {
        return Promise.resolve({ items: [] });
      }
      if (path === "/ediscovery/exports") {
        return Promise.resolve({ items: [] });
      }
      if (path === "/knowledge-bases") {
        return Promise.resolve({ items: [{ id: "kb-1", name: "Finance KB" }] });
      }
      return Promise.resolve({});
    });
  });

  it("disables Retention Policy Save button while retentionPolicies query is loading or errored", async () => {
    const baseImpl = apiMock.getMockImplementation()!;
    let rejectPolicies!: (err: Error) => void;
    apiMock.mockImplementation((path: string) => {
      if (path === "/retention-policies") {
        return new Promise((_, reject) => {
          rejectPolicies = reject;
        });
      }
      return baseImpl(path);
    });

    renderWithProviders(<LegalHoldsTab active />);
    const saveBtn = await screen.findByRole("button", { name: new RegExp(i18n.t("admin.legalHolds.savePolicy")) });
    expect(saveBtn).toBeDisabled();

    rejectPolicies(new Error("retention policies load failed"));
    expect(await screen.findByText("retention policies load failed")).toBeInTheDocument();
    expect(saveBtn).toBeDisabled();
    expect(apiMock.mock.calls.some(([p, init]) => p === "/retention-policies" && init?.method === "PUT")).toBe(false);
  });

  it("enables Retention Policy Save button once loaded, clears scopeId on scopeType change, and clears releaseReason on cancel", async () => {
    renderWithProviders(<LegalHoldsTab active />);

    const saveBtn = await screen.findByRole("button", { name: new RegExp(i18n.t("admin.legalHolds.savePolicy")) });
    await waitFor(() => {
      expect(saveBtn).not.toBeDisabled();
    });

    // 1) Create Hold modal: typing a scopeId then changing scopeType clears scopeId.
    fireEvent.click(screen.getByRole("button", { name: new RegExp(i18n.t("admin.legalHolds.createHold")) }));
    const holdDialog = await screen.findByRole("dialog");
    const scopeInput = within(holdDialog).getByPlaceholderText("doc-... / ver-...");
    fireEvent.change(scopeInput, { target: { value: "doc-stale-123" } });
    expect((scopeInput as HTMLInputElement).value).toBe("doc-stale-123");

    const scopeSelect = within(holdDialog).getAllByRole("combobox")[0];
    fireEvent.mouseDown(scopeSelect);
    const versionOption = await screen.findByTitle(legalHoldScopeLabel(i18n.t, "document_version"));
    fireEvent.click(versionOption);

    await waitFor(() => {
      expect((within(holdDialog).getByPlaceholderText("doc-... / ver-...") as HTMLInputElement).value).toBe("");
    });

    // Close hold modal.
    fireEvent.click(within(holdDialog).getByRole("button", { name: /取\s*消|Cancel/i }));

    // 2) Release Hold modal: typing a releaseReason then cancelling clears it before reopening.
    const releaseBtn = await screen.findByRole("button", { name: new RegExp(i18n.t("admin.legalHolds.release")) });
    fireEvent.click(releaseBtn);

    const reasonArea = await screen.findByPlaceholderText(i18n.t("admin.legalHolds.releaseReasonPlaceholder"));
    const releaseDialog = reasonArea.closest(".ant-modal") as HTMLElement;
    fireEvent.change(reasonArea, { target: { value: "Case settled" } });
    expect((reasonArea as HTMLTextAreaElement).value).toBe("Case settled");

    fireEvent.click(within(releaseDialog).getByRole("button", { name: /取\s*消|Cancel/i }));

    // Reopen Release Hold modal and confirm releaseReason was cleared.
    fireEvent.click(releaseBtn);
    await waitFor(() => {
      const reopened = screen.getByPlaceholderText(i18n.t("admin.legalHolds.releaseReasonPlaceholder")) as HTMLTextAreaElement;
      expect(reopened.value).toBe("");
    });
  });
});
