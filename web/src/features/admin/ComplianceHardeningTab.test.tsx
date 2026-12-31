import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { I18nextProvider } from "react-i18next";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { ComplianceHardeningTab } from "./ComplianceHardeningTab";

const apiMock = vi.fn();

vi.mock("../../api/client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/client")>();
  return {
    ...actual,
    api: (...args: unknown[]) => apiMock(...args),
    jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
  };
});

vi.mock("../../session", () => ({
  usePermissions: () => ({
    me: {
      principal: { tenantId: "tenant-a", subjectId: "owner-a" },
      scope: { role: "owner", capabilities: ["tenant:admin"] },
    },
    canAdmin: true,
  }),
}));

function renderWithProviders(ui: React.ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return {
    client,
    ...render(
      <QueryClientProvider client={client}>
        <I18nextProvider i18n={i18n}>
          <AntdApp>{ui}</AntdApp>
        </I18nextProvider>
      </QueryClientProvider>,
    ),
  };
}

describe("B8 ComplianceHardeningTab", () => {
  beforeEach(() => {
    apiMock.mockReset();
    apiMock.mockImplementation((path: string) => {
      if (path === "/compliance/status") {
        return Promise.resolve({
          tenantId: "tenant-a",
          rlsMode: "enforce",
          kmsProvider: "vault",
          kmsKeyId: "rag-kek",
          kmsHealthy: true,
          s3SseMode: "s3",
          auditChain: {
            algorithm: "hmac-sha256",
            hmacConfigured: true,
            keyId: "hmac-v1",
            lastSeq: 42,
            lastHash: "abcd1234",
            anchorSeq: 0,
            lastVerifiedSeq: 42,
            lastVerifiedValid: true,
          },
          egressMode: "enforce",
          egressDeployHosts: ["*.aliyuncs.com"],
          egressTenantHosts: ["dashscope.aliyuncs.com"],
          egressDenyPrivate: true,
          egressRequireTls: true,
          dlpEnabled: true,
          dlpMode: "mask",
          dlpKbOverrides: 1,
          generatedAt: "2026-12-29T12:00:00Z",
        });
      }
      if (path === "/compliance/dlp-policies") {
        return Promise.resolve({ items: [] });
      }
      if (path === "/compliance/egress-policy") {
        return Promise.resolve({
          deploymentMode: "enforce",
          deploymentAllowlist: ["*.aliyuncs.com"],
          deploymentDenyPrivate: false,
          deploymentRequireTls: true,
          tenantEnabled: true,
          tenantAllowedHosts: ["dashscope.aliyuncs.com"],
          tenantDenyPrivate: true,
          tenantRequireTls: true,
        });
      }
      if (path === "/knowledge-bases") {
        return Promise.resolve({ items: [{ id: "kb-1", name: "Finance KB" }] });
      }
      return Promise.resolve({});
    });
  });

  it("renders compliance posture, DLP controls, and egress baseline", async () => {
    renderWithProviders(<ComplianceHardeningTab active />);
    expect(await screen.findByText("vault")).toBeInTheDocument();
    expect(screen.getByText("hmac-sha256")).toBeInTheDocument();
    expect(screen.getByText("*.aliyuncs.com")).toBeInTheDocument();
  });

  it("preserves unsaved egress allowlist edits when policy refetches in the background", async () => {
    let egressFetches = 0;
    const baseImpl = apiMock.getMockImplementation()!;
    apiMock.mockImplementation((path: string) => {
      if (path === "/compliance/egress-policy") {
        egressFetches += 1;
        return Promise.resolve({
          deploymentMode: "enforce",
          deploymentAllowlist: ["*.aliyuncs.com"],
          deploymentDenyPrivate: false,
          deploymentRequireTls: true,
          tenantEnabled: true,
          tenantAllowedHosts: egressFetches === 1 ? ["dashscope.aliyuncs.com"] : ["other.example.com"],
          tenantDenyPrivate: true,
          tenantRequireTls: true,
        });
      }
      return baseImpl(path);
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <I18nextProvider i18n={i18n}>
          <AntdApp>
            <ComplianceHardeningTab active />
          </AntdApp>
        </I18nextProvider>
      </QueryClientProvider>,
    );

    const hostsInput = await screen.findByDisplayValue("dashscope.aliyuncs.com");
    fireEvent.change(hostsInput, { target: { value: "dashscope.aliyuncs.com\napi.openai.com" } });
    expect((hostsInput as HTMLTextAreaElement).value).toBe("dashscope.aliyuncs.com\napi.openai.com");

    await client.invalidateQueries({ queryKey: ["compliance", "egress-policy"] });
    await waitFor(() => expect(egressFetches).toBeGreaterThanOrEqual(2));
    expect((hostsInput as HTMLTextAreaElement).value).toBe("dashscope.aliyuncs.com\napi.openai.com");
  });

  it("preserves customRules on DLP save and dry-run test, syncs background customRules updates, and disables save while loading/errored", async () => {
    const customRuleV1 = { name: "acct_rule", pattern: "ACCT-\\d{4}", action: "redact", replacement: "[ACCT]", enabled: true };
    const customRuleV2 = { name: "ssn_rule", pattern: "SSN-\\d{4}", action: "block", enabled: true };
    let dlpFetches = 0;
    const baseImpl = apiMock.getMockImplementation()!;
    apiMock.mockImplementation((path: string, init?: { method?: string; body?: string }) => {
      if (path === "/compliance/dlp-policies" && (!init || !init.method || init.method === "GET")) {
        dlpFetches += 1;
        return Promise.resolve({
          items: [
            {
              id: "dlp-1",
              tenantId: "tenant-a",
              knowledgeBaseId: "",
              enabled: true,
              mode: "mask",
              applyOnIngest: true,
              applyOnQuery: true,
              applyOnOutput: true,
              builtinRules: [{ id: "cn_mobile", enabled: true, action: "mask" }],
              customRules: dlpFetches === 1 ? [customRuleV1] : [customRuleV1, customRuleV2],
              updatedBy: "owner-a",
              createdAt: "2026-12-29T00:00:00Z",
              updatedAt: "2026-12-29T00:00:00Z",
            },
          ],
        });
      }
      if (path === "/compliance/dlp-policies" && init?.method === "PUT") {
        return Promise.resolve({});
      }
      if (path === "/compliance/dlp/test") {
        return Promise.resolve({ text: "ok", modified: true, blocked: false, total: 1, findings: [] });
      }
      return baseImpl(path);
    });

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <I18nextProvider i18n={i18n}>
          <AntdApp>
            <ComplianceHardeningTab active />
          </AntdApp>
        </I18nextProvider>
      </QueryClientProvider>,
    );

    await waitFor(() => {
      expect(dlpFetches).toBe(1);
      expect(screen.getAllByRole("switch")[0]).toBeChecked();
    });

    // Mark DLP form dirty by toggling the DLP enable switch, then refetch with updated customRules.
    const switches = screen.getAllByRole("switch");
    fireEvent.click(switches[0]);
    expect(switches[0]).not.toBeChecked();
    await client.invalidateQueries({ queryKey: ["compliance", "dlp-policies"] });
    await waitFor(() => expect(dlpFetches).toBeGreaterThanOrEqual(2));
    expect(switches[0]).not.toBeChecked();

    // Dry-run test must forward synced customRules in policy payload.
    const sampleArea = screen.getByPlaceholderText(i18n.t("admin.compliance.dlpTestPlaceholder"));
    fireEvent.change(sampleArea, { target: { value: "ACCT-1234 SSN-5678" } });
    const runTestBtn = screen.getByRole("button", { name: new RegExp(i18n.t("admin.compliance.dlpTestRun")) });
    fireEvent.click(runTestBtn);

    await waitFor(() => {
      const testCall = apiMock.mock.calls.find(([p]) => p === "/compliance/dlp/test");
      expect(testCall).toBeTruthy();
      const body = JSON.parse(testCall![1].body);
      expect(body.policy.customRules).toEqual([customRuleV1, customRuleV2]);
    });

    // Save DLP policy omits customRules (no UI editor) so server preserves concurrently added API rules atomically.
    const saveButtons = screen.getAllByRole("button", { name: new RegExp(i18n.t("common.save")) });
    fireEvent.click(saveButtons[0]);

    await waitFor(() => {
      const putCall = apiMock.mock.calls.find(
        ([p, init]) => p === "/compliance/dlp-policies" && init?.method === "PUT",
      );
      expect(putCall).toBeTruthy();
      const body = JSON.parse(putCall![1].body);
      expect(body.enabled).toBe(false);
      expect("customRules" in body).toBe(false);
    });
  });

  it("disables DLP Save button while dlpPolicies query is loading or errored", async () => {
    const baseImpl = apiMock.getMockImplementation()!;
    let rejectDlp!: (err: Error) => void;
    apiMock.mockImplementation((path: string) => {
      if (path === "/compliance/dlp-policies") {
        return new Promise((_, reject) => {
          rejectDlp = reject;
        });
      }
      return baseImpl(path);
    });

    const { client } = renderWithProviders(<ComplianceHardeningTab active />);
    const saveButtons = await screen.findAllByRole("button", { name: new RegExp(i18n.t("common.save")) });
    expect(saveButtons[0]).toBeDisabled();

    rejectDlp(new Error("dlp load failed"));
    await waitFor(() => {
      expect(client.getQueryState(["compliance", "dlp-policies"])?.status).toBe("error");
    });
    expect(saveButtons[0]).toBeDisabled();
    expect(apiMock.mock.calls.some(([p, init]) => p === "/compliance/dlp-policies" && init?.method === "PUT")).toBe(false);
  });

  it("disables Egress Policy Save button while egressPolicy query is loading or errored", async () => {
    const baseImpl = apiMock.getMockImplementation()!;
    let rejectEgress!: (err: Error) => void;
    apiMock.mockImplementation((path: string) => {
      if (path === "/compliance/egress-policy") {
        return new Promise((_, reject) => {
          rejectEgress = reject;
        });
      }
      return baseImpl(path);
    });

    renderWithProviders(<ComplianceHardeningTab active />);
    const saveButtons = await screen.findAllByRole("button", { name: new RegExp(i18n.t("common.save")) });
    expect(saveButtons[1]).toBeDisabled();

    rejectEgress(new Error("egress load failed"));
    expect(await screen.findByText("egress load failed")).toBeInTheDocument();
    expect(saveButtons[1]).toBeDisabled();
    expect(apiMock.mock.calls.some(([p, init]) => p === "/compliance/egress-policy" && init?.method === "PUT")).toBe(false);
  });
});
