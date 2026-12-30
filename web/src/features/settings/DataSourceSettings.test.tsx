import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { SessionProvider } from "../../session";
import { meWith } from "../../test/fixtures";
import { DataSourceSettings } from "./DataSourceSettings";

function renderPanel(node: ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <SessionProvider value={meWith(["knowledge_base:read", "knowledge_base:write"])}>
          <MemoryRouter>{node}</MemoryRouter>
        </SessionProvider>
      </AntdApp>
    </QueryClientProvider>,
  );
}

describe("DataSourceSettings (B7b)", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("renders S3, Enterprise DMS, and WebDAV connectors with target folder and runs test connection", async () => {
    const calls: Array<{ url: string; method: string }> = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      calls.push({ url, method });
      if (url.endsWith("/folders")) {
        return new Response(JSON.stringify({
          items: [
            { id: "fld-1", tenantId: "t1", knowledgeBaseId: "kb-1", parentId: "", name: "合规制度", path: "/合规制度", createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z" },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({
          connectors: [
            {
              id: "conn-s3",
              tenantId: "t1",
              knowledgeBaseId: "kb-1",
              name: "归档桶",
              type: "s3",
              enabled: true,
              hasCredential: true,
              syncIntervalSeconds: 3600,
              config: {
                targetFolderId: "fld-1",
                s3: { endpoint: "http://minio:9000", bucket: "archive", prefix: "policies/" },
              },
              createdAt: "2026-12-01T00:00:00Z",
              updatedAt: "2026-12-01T00:00:00Z",
            },
            {
              id: "conn-dms",
              tenantId: "t1",
              knowledgeBaseId: "kb-1",
              name: "泛微 OA",
              type: "enterprise_dms",
              enabled: true,
              hasCredential: true,
              syncIntervalSeconds: 1800,
              config: {
                enterpriseDms: { preset: "weaver_oa", baseUrl: "https://oa.bank.local", listPath: "/api/docs" },
              },
              createdAt: "2026-12-01T00:00:00Z",
              updatedAt: "2026-12-01T00:00:00Z",
            },
            {
              id: "conn-dav",
              tenantId: "t1",
              knowledgeBaseId: "kb-1",
              name: "信创网盘",
              type: "webdav",
              enabled: false,
              hasCredential: false,
              syncIntervalSeconds: 0,
              config: {
                webdav: { baseUrl: "https://dav.bank.local", rootPath: "/shared" },
              },
              createdAt: "2026-12-01T00:00:00Z",
              updatedAt: "2026-12-01T00:00:00Z",
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/runs")) {
        return new Response(JSON.stringify({
          runs: [
            {
              id: "run-1",
              connectorId: "conn-s3",
              status: "SUCCEEDED",
              trigger: "manual",
              itemsTotal: 3,
              itemsCreated: 2,
              itemsUpdated: 0,
              itemsDeleted: 0,
              itemsSkipped: 1,
              itemsFailed: 0,
              createdAt: "2026-12-01T01:00:00Z",
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors/conn-s3/test") && method === "POST") {
        return new Response(JSON.stringify({
          ok: true,
          latencyMs: 24,
          sampleCount: 3,
          message: "connected",
          checkedAt: "2026-12-01T02:00:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" knowledgeBaseName="风控库" canOperate />);

    await waitFor(() => expect(screen.getByText("归档桶")).toBeTruthy());
    expect(screen.getByText("泛微 OA")).toBeTruthy();
    expect(screen.getByText("信创网盘")).toBeTruthy();
    expect(screen.getByText("合规制度")).toBeTruthy();
    expect(screen.getByText("s3://archive/policies/ (http://minio:9000)")).toBeTruthy();
    expect(screen.getByText("https://oa.bank.local/api/docs")).toBeTruthy();
    expect(screen.getByText("https://dav.bank.local/shared")).toBeTruthy();

    const testButtons = screen.getAllByRole("button", { name: i18n.t("dataSource.test") });
    fireEvent.click(testButtons[0]);

    await waitFor(() => {
      expect(calls.some((c) => c.url.endsWith("/connectors/conn-s3/test") && c.method === "POST")).toBe(true);
    });
    await waitFor(() => {
      expect(screen.getAllByText(i18n.t("dataSource.testPassed", { latency: 24, count: 3 })).length).toBeGreaterThanOrEqual(1);
    });
  });

  it("opens create modal and renders dynamic fields", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({ connectors: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/folders")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate />);

    await waitFor(() => expect(screen.getByRole("button", { name: i18n.t("dataSource.add") })).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: i18n.t("dataSource.add") }));

    await waitFor(() => expect(screen.getByText(i18n.t("dataSource.manifestUrl"))).toBeTruthy());
    expect(screen.getByText(i18n.t("dataSource.credentialSection"))).toBeTruthy();
  });

  it("hides write actions for read-only users", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({ connectors: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate={false} />);

    await waitFor(() => expect(screen.getByText(i18n.t("dataSource.readOnlyHint"))).toBeTruthy());
    expect(screen.queryByRole("button", { name: i18n.t("dataSource.add") })).toBeNull();
  });

  it("renders dynamic external plugin types, ACL mode badge, and opens permissions mapping modal (D4)", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/connector-types")) {
        return new Response(JSON.stringify({
          types: [
            { type: "http_manifest", displayName: "HTTP Manifest", builtin: true, supportsSourceAcl: true, supportedCredentialTypes: ["none", "bearer"] },
            { type: "his_emr_plugin", displayName: "HIS 病历插件", description: "Hospital EMR external plugin", builtin: false, supportsSourceAcl: true, supportedCredentialTypes: ["none", "header"] },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/folders")) {
        return new Response(JSON.stringify({
          items: [
            { id: "fld-1", tenantId: "t1", knowledgeBaseId: "kb-1", parentId: "", name: "风控目录", path: "/风控目录", createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z" },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({
          connectors: [
            {
              id: "conn-plugin",
              tenantId: "t1",
              knowledgeBaseId: "kb-1",
              name: "院内 HIS 知识库",
              type: "his_emr_plugin",
              enabled: true,
              hasCredential: false,
              syncIntervalSeconds: 900,
              config: {
                aclMode: "source_item_acl",
                pluginConfig: { departmentCode: "cardiology" },
              },
              createdAt: "2026-12-01T00:00:00Z",
              updatedAt: "2026-12-01T00:00:00Z",
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/runs")) {
        return new Response(JSON.stringify({ runs: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors/conn-plugin/permissions")) {
        return new Response(JSON.stringify({
          connectorId: "conn-plugin",
          knowledgeBaseId: "kb-1",
          aclMode: "source_item_acl",
          aclVersion: 3,
          effectiveAcl: "Enforced per-document source ACLs",
          itemAclSummary: {
            enforcedDocuments: 12,
            totalGrants: 28,
            distinctPrincipals: 4,
            unmappedDocuments: 1,
          },
          unmappedKeys: ["legacy-unknown-grp"],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" knowledgeBaseName="临床库" canOperate />);

    await waitFor(() => expect(screen.getByText("院内 HIS 知识库")).toBeTruthy());
    expect(screen.getByText("HIS 病历插件")).toBeTruthy();
    expect(screen.getByText(i18n.t("dataSource.externalPluginBadge"))).toBeTruthy();
    expect(screen.getByText(i18n.t("enum.acl_mode.source_item_acl"))).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: i18n.t("dataSource.permissions") }));
    await waitFor(() => expect(screen.getByText("legacy-unknown-grp")).toBeTruthy());
    expect(screen.getByText("12")).toBeTruthy();
    expect(screen.getByText("28")).toBeTruthy();
  });
});
