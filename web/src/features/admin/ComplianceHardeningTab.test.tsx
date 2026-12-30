import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { I18nextProvider } from "react-i18next";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { ComplianceHardeningTab } from "./ComplianceHardeningTab";

const apiMock = vi.fn();

vi.mock("../../api/client", () => ({
  api: (...args: unknown[]) => apiMock(...args),
  jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
}));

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
  return render(
    <QueryClientProvider client={client}>
      <I18nextProvider i18n={i18n}>
        <AntdApp>{ui}</AntdApp>
      </I18nextProvider>
    </QueryClientProvider>,
  );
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
});
