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
import { ConnectorCard } from "./datasource/ConnectorCard";
import { buildConnectorPayload, defaultFormState, findSuspiciousSecretKeys } from "./datasource/types";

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

  it("defaults maxItemsPerRun to 500 in create modal (D4-4)", async () => {
    expect(defaultFormState().maxItemsPerRun).toBe(500);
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

    const maxItemsInput = await screen.findByLabelText(i18n.t("dataSource.maxItems"));
    expect((maxItemsInput as HTMLInputElement).value).toBe("500");
    expect(maxItemsInput.getAttribute("aria-valuemax")).toBe("5000");
  });

  it("preserves pathRules[].principals and enterpriseDms.fieldMap/pagination/extraHeaders on Edit -> Save (D4-7)", async () => {
    const existingConnector = {
      id: "conn-dms-acl",
      tenantId: "t1",
      knowledgeBaseId: "kb-1",
      name: "核心 OA",
      type: "enterprise_dms",
      enabled: true,
      hasCredential: true,
      syncIntervalSeconds: 1800,
      config: {
        maxItemsPerRun: 500,
        aclMode: "source_item_acl",
        aclMapping: {
          autoMatchExternalKeys: true,
          allowEmailAutoMatch: false,
          fallbackToDefaultAcl: false,
          pathRules: [
            {
              pathPrefix: "legal/",
              principals: [{ type: "department", id: "dept-legal" }],
            },
            {
              pathPrefix: "finance/",
              externalKeys: ["grp-fin"],
              principals: [{ type: "user", id: "cfo-1" }],
            },
          ],
        },
        enterpriseDms: {
          preset: "weaver_oa",
          baseUrl: "https://oa.bank.local",
          listPath: "/api/docs",
          paginationMode: "cursor",
          cursorParam: "next_token",
          pageParam: "pageNo",
          pageSizeParam: "limit",
          offsetParam: "start",
          extraHeaders: { "X-Org": "hq" },
          skipUnsupportedFiles: false,
          fieldMap: {
            itemsPath: "data.rows",
            idField: "docId",
            aclGroupsField: "perm.groups",
            aclDepartmentsField: "perm.depts",
            aclUsersField: "perm.users",
            aclPrincipalsField: "perm.principals",
          },
        },
      },
      createdBy: "admin-1",
      lastSyncAt: "2026-12-01T01:00:00Z",
      nextSyncAt: "2026-12-01T02:00:00Z",
      createdAt: "2026-12-01T00:00:00Z",
      updatedAt: "2026-12-01T00:00:00Z",
    };

    const formState = defaultFormState(existingConnector);
    expect(formState.dmsAclGroupsField).toBe("perm.groups");
    expect(formState.dmsAclDepartmentsField).toBe("perm.depts");
    expect(formState.dmsAclUsersField).toBe("perm.users");
    expect(formState.dmsAclPrincipalsField).toBe("perm.principals");
    expect(formState.dmsSkipUnsupportedFiles).toBe(false);
    expect(formState.aclPathRules).toHaveLength(2);
    expect(formState.aclPathRules[0].principals).toEqual([{ type: "department", id: "dept-legal" }]);

    const directPayload = buildConnectorPayload(formState, existingConnector);
    expect(directPayload.config?.aclMapping?.pathRules).toEqual([
      { pathPrefix: "legal/", principals: [{ type: "department", id: "dept-legal" }] },
      { pathPrefix: "finance/", externalKeys: ["grp-fin"], principals: [{ type: "user", id: "cfo-1" }] },
    ]);
    expect(directPayload.config?.enterpriseDms?.fieldMap).toEqual(existingConnector.config.enterpriseDms.fieldMap);
    expect(directPayload.config?.enterpriseDms?.cursorParam).toBe("next_token");
    expect(directPayload.config?.enterpriseDms?.extraHeaders).toEqual({ "X-Org": "hq" });
    expect(directPayload.config?.enterpriseDms?.skipUnsupportedFiles).toBe(false);

    let capturedPatchBody: Record<string, unknown> | undefined;
    let capturedPatchContentType: string | undefined;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({ connectors: [existingConnector] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/folders")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/runs")) {
        return new Response(JSON.stringify({ runs: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/departments") || url.endsWith("/identity-groups") || url.endsWith("/members")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors/conn-dms-acl") && method === "PATCH") {
        capturedPatchContentType = (init?.headers as Record<string, string> | undefined)?.["Content-Type"];
        capturedPatchBody = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        return new Response(JSON.stringify(existingConnector), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate />);

    await waitFor(() => expect(screen.getByText("核心 OA")).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: /编\s*辑|Edit/ }));

    await waitFor(() => expect(screen.getByDisplayValue("perm.groups")).toBeTruthy());
    expect(screen.getAllByText(i18n.t("dataSource.aclPathPreservedPrincipals", { count: 1 }))).toHaveLength(2);

    fireEvent.click(screen.getByRole("button", { name: /确\s*定|OK/ }));

    await waitFor(() => expect(capturedPatchBody).toBeDefined());
    expect(capturedPatchContentType).toBe("application/json");
    const savedConfig = (capturedPatchBody?.config ?? {}) as Record<string, unknown>;
    const savedDms = (savedConfig.enterpriseDms ?? {}) as Record<string, unknown>;
    const savedAcl = (savedConfig.aclMapping ?? {}) as Record<string, unknown>;
    expect(savedDms.cursorParam).toBe("next_token");
    expect(savedDms.pageParam).toBe("pageNo");
    expect(savedDms.extraHeaders).toEqual({ "X-Org": "hq" });
    expect(savedDms.skipUnsupportedFiles).toBe(false);
    expect(savedDms.fieldMap).toEqual(existingConnector.config.enterpriseDms.fieldMap);
    expect(savedAcl.pathRules).toEqual([
      { pathPrefix: "legal/", principals: [{ type: "department", id: "dept-legal" }] },
      { pathPrefix: "finance/", externalKeys: ["grp-fin"], principals: [{ type: "user", id: "cfo-1" }] },
    ]);
  });

  it("disables source_item_acl when connector type declares supportsSourceAcl=false and warns on secret pluginConfig keys (D4-8 / D4-10)", async () => {
    expect(findSuspiciousSecretKeys('{"space":"risk","apiKey":"sk-123","nested":{"password":"p"}}')).toEqual([
      "apiKey",
      "nested.password",
    ]);

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/connector-types")) {
        return new Response(JSON.stringify({
          types: [
            { type: "no_acl_plugin", displayName: "静态插件", builtin: false, supportsSourceAcl: false, supportedCredentialTypes: ["none", "bearer"] },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors")) {
        return new Response(JSON.stringify({
          connectors: [
            {
              id: "conn-no-acl",
              tenantId: "t1",
              knowledgeBaseId: "kb-1",
              name: "静态源",
              type: "no_acl_plugin",
              enabled: true,
              hasCredential: false,
              syncIntervalSeconds: 3600,
              config: {
                aclMode: "knowledge_base",
                pluginConfig: { space: "ops" },
              },
              createdAt: "2026-12-01T00:00:00Z",
              updatedAt: "2026-12-01T00:00:00Z",
            },
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/folders")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/runs")) {
        return new Response(JSON.stringify({ runs: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/connectors/conn-no-acl/permissions")) {
        return new Response(JSON.stringify({
          connectorId: "conn-no-acl",
          knowledgeBaseId: "kb-1",
          aclMode: "knowledge_base",
          aclVersion: 1,
          effectiveAcl: "knowledge_base_members",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate />);

    await waitFor(() => expect(screen.getByText("静态源")).toBeTruthy());

    // Permissions modal localizes snake_case effectiveAcl values
    fireEvent.click(screen.getByRole("button", { name: i18n.t("dataSource.permissions") }));
    await waitFor(() => expect(screen.getByText(i18n.t("dataSource.effectiveAclValues.knowledge_base_members"))).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: "Close" }));

    // Edit modal shows supportsSourceAcl=false hint, disables source_item_acl option, and warns on secret keys
    fireEvent.click(screen.getByRole("button", { name: /编\s*辑|Edit/ }));
    await waitFor(() => expect(screen.getByText(i18n.t("dataSource.sourceAclUnsupportedHint"))).toBeTruthy());

    const aclSelect = screen.getByLabelText(i18n.t("dataSource.aclMode"));
    fireEvent.mouseDown(aclSelect);
    const sourceAclOption = await screen.findByText(i18n.t("enum.acl_mode.source_item_acl"));
    const optionItem = sourceAclOption.closest(".ant-select-item-option");
    expect(optionItem?.classList.contains("ant-select-item-option-disabled")).toBe(true);

    const pluginConfigArea = screen.getByLabelText(i18n.t("dataSource.pluginConfig"));
    fireEvent.change(pluginConfigArea, { target: { value: '{"space":"ops","apiKey":"secret-val"}' } });
    await waitFor(() => {
      expect(screen.getByText(i18n.t("dataSource.pluginConfigSecretWarning", { keys: "apiKey" }))).toBeTruthy();
    });
  });

  it("skips forbidden connector fetches for non-operators and hides Permissions/write actions on ConnectorCard (D4-8 / MUST-FIX #2)", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/runs")) {
        return new Response(JSON.stringify({ runs: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({ error: "forbidden" }), { status: 403, headers: { "Content-Type": "application/json" } });
    });
    vi.stubGlobal("fetch", fetchMock);

    const view = renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate={false} />);
    await waitFor(() => expect(screen.getByText(i18n.t("dataSource.readOnlyHint"))).toBeTruthy());
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: i18n.t("dataSource.add") })).toBeNull();
    view.unmount();

    // Defense-in-depth: even if ConnectorCard renders with canOperate=false, Permissions & write buttons stay hidden.
    renderPanel(
      <ConnectorCard
        connector={{
          id: "conn-ro",
          tenantId: "t1",
          knowledgeBaseId: "kb-1",
          name: "只读可见源",
          type: "http_manifest",
          enabled: true,
          hasCredential: false,
          syncIntervalSeconds: 3600,
          config: { manifestUrl: "https://example.com/manifest.json" },
          createdBy: "admin-1",
          lastSyncAt: "2026-12-01T01:00:00Z",
          nextSyncAt: "2026-12-01T02:00:00Z",
          createdAt: "2026-12-01T00:00:00Z",
          updatedAt: "2026-12-01T00:00:00Z",
        }}
        canOperate={false}
        syncing={false}
        testing={false}
        toggling={false}
        deleting={false}
        onSync={() => undefined}
        onTest={() => undefined}
        onPermissions={() => undefined}
        onEdit={() => undefined}
        onToggle={() => undefined}
        onDelete={() => undefined}
      />,
    );

    await waitFor(() => expect(screen.getByText("只读可见源")).toBeTruthy());
    expect(screen.queryByRole("button", { name: i18n.t("dataSource.permissions") })).toBeNull();
    expect(screen.queryByRole("button", { name: i18n.t("dataSource.test") })).toBeNull();
    expect(screen.queryByRole("button", { name: i18n.t("dataSource.sync") })).toBeNull();
  });
});
