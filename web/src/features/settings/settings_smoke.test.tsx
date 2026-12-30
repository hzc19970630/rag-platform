import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KnowledgeBase } from "../../api/types";
import { SessionProvider } from "../../session";
import { configurationFixture, meWith, retrievalSchemaFixture } from "../../test/fixtures";
import i18n from "../../i18n";
import { roleLabel } from "../../utils/enums";
import { BasicSettings } from "./BasicSettings";
import { DangerZone } from "./DangerZone";
import { DataSourceSettings } from "./DataSourceSettings";
import { EmbeddingMigration } from "./EmbeddingMigration";
import { MembersSettings } from "./MembersSettings";
import { ModelSettings } from "./ModelSettings";
import { ProjectionPanel } from "./ProjectionPanel";
import { RetrievalSettings } from "./RetrievalSettings";
import { SchemaConfigForm } from "./SchemaConfigForm";
import { SettingsDrawer } from "./SettingsDrawer";

const knowledgeBase = {
  id: "kb-1",
  tenantId: "tenant-1",
  ownerId: "user-1",
  name: "Test KB",
  description: "Description",
  embeddingModel: "bge-m3",
  embeddingDimension: 1024,
  aclVersion: 3,
  retrievalConfig: {},
  indexingStrategy: {},
  createdAt: "2026-11-01T00:00:00Z",
  updatedAt: "2026-11-01T00:00:00Z",
} as unknown as KnowledgeBase;

function renderPanel(node: ReactNode, capabilities = ["knowledge_base:read", "knowledge_base:write"]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <SessionProvider value={meWith(capabilities)}>
          <MemoryRouter>{node}</MemoryRouter>
        </SessionProvider>
      </AntdApp>
    </QueryClientProvider>,
  );
}

function stubFetch(handler: (url: string, init?: RequestInit) => unknown, status = 200) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    return new Response(JSON.stringify(handler(String(input), init) ?? {}), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("settings panels", () => {
  it("renders basic settings read-only and editable", async () => {
    stubFetch(() => ({}));
    const readOnly = renderPanel(
      <BasicSettings knowledgeBase={knowledgeBase} canWrite={false} onSaved={() => undefined} />,
      ["knowledge_base:read"],
    );
    expect(await readOnly.findByText(i18n.t("settings.readOnlyHint"))).toBeInTheDocument();
    readOnly.unmount();

    const onSaved = vi.fn();
    renderPanel(<BasicSettings knowledgeBase={knowledgeBase} canWrite onSaved={onSaved} />);
    const nameInput = screen.getByLabelText(i18n.t("knowledgeBase.name"));
    fireEvent.change(nameInput, { target: { value: "Renamed KB" } });
    fireEvent.click(screen.getByRole("button", { name: /保\s*存/ }));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
  });

  it("explains when the basic settings name is empty", async () => {
    stubFetch(() => ({}));
    renderPanel(<BasicSettings knowledgeBase={knowledgeBase} canWrite onSaved={() => undefined} />);
    fireEvent.change(screen.getByLabelText(i18n.t("knowledgeBase.name")), { target: { value: "   " } });
    fireEvent.click(screen.getByRole("button", { name: /保\s*存/ }));
    expect(await screen.findByText(i18n.t("settings.nameRequired"))).toBeInTheDocument();
  });

  it("renders the danger zone for allowed and forbidden users", () => {
    const forbidden = renderPanel(<DangerZone knowledgeBase={knowledgeBase} canDelete={false} />, ["knowledge_base:read"]);
    expect(screen.getByText(i18n.t("settings.deleteForbidden"))).toBeInTheDocument();
    forbidden.unmount();
    renderPanel(<DangerZone knowledgeBase={knowledgeBase} canDelete />);
    expect(screen.getByRole("button", { name: i18n.t("settings.deleteKnowledgeBase") })).toBeInTheDocument();
  });

  it("renders model and retrieval settings from configuration", async () => {
    stubFetch(() => ({}));
    const configuration = configurationFixture();
    const models = renderPanel(
      <ModelSettings knowledgeBaseId="kb-1" configuration={configuration} canWrite={false} onSaved={() => undefined} />,
      ["knowledge_base:read"],
    );
    expect(models.container.textContent).toContain("模型路由");
    models.unmount();
    const retrieval = renderPanel(
      <RetrievalSettings knowledgeBaseId="kb-1" configuration={configuration} canWrite={false} onSaved={() => undefined} />,
      ["knowledge_base:read"],
    );
    expect(retrieval.container.querySelectorAll("input").length).toBeGreaterThan(0);
  });

  it("hides member management from non-managers", () => {
    stubFetch(() => ({ items: [] }));
    renderPanel(<MembersSettings knowledgeBaseId="kb-1" ownerId="user-1" canManage={false} />, ["knowledge_base:read"]);
    expect(screen.getByText(i18n.t("settings.membersHidden"))).toBeInTheDocument();
  });

  it("renders members, connectors and projection state", async () => {
    stubFetch((url) => {
      if (url.endsWith("/members")) return { items: [{ userId: "user-2", role: "viewer", email: "", displayName: "User 2" }] };
      if (url.endsWith("/connectors")) return { connectors: [] };
      if (url.endsWith("/projection")) return {
        runs: [], relationRuns: [], pages: { total: 1, published: 1, pendingReview: 0, stale: 0, indexed: 1 },
        graph: { snapshots: 0, activeSnapshot: "", entities: 0, relations: 0, pendingReview: 0 },
      };
      return {};
    });
    const members = renderPanel(<MembersSettings knowledgeBaseId="kb-1" ownerId="user-1" canManage />);
    await waitFor(() => expect(members.container.textContent).toContain("user-2"));
    members.unmount();

    const connectors = renderPanel(<DataSourceSettings knowledgeBaseId="kb-1" canOperate />);
    await waitFor(() => expect(connectors.container.textContent).toContain("数据源"));
    connectors.unmount();

    const projection = renderPanel(<ProjectionPanel knowledgeBaseId="kb-1" canWrite={false} />);
    await waitFor(() => expect(projection.container.textContent?.length).toBeGreaterThan(0));
  });

  it("explains failed relation projections instead of the raw backend message", async () => {
    stubFetch((url) => {
      if (url.endsWith("/projection")) return {
        joinStatus: "KNOWLEDGE_PARTIAL",
        wikiEnabled: true,
        graphEnabled: true,
        runs: [],
        relationRuns: [{
          id: "prj-1",
          projectionType: "relation",
          status: "FAILED_RELATION",
          errorCode: "empty_relation_projection",
          errorMessage: "extraction produced no sourced relation",
          createdAt: "2026-11-18T00:00:00Z",
          updatedAt: "2026-11-18T00:00:00Z",
        }],
        pages: { total: 0, published: 0, pendingReview: 0, stale: 0, indexed: 0 },
        graph: { snapshots: 0, activeSnapshot: "", entities: 0, relations: 0, pendingReview: 0 },
      };
      return {};
    });
    const projection = renderPanel(<ProjectionPanel knowledgeBaseId="kb-1" canWrite={false} />);
    await waitFor(() => expect(projection.container.textContent).toContain(i18n.t("projection.errorReason.emptyRelation")));
    expect(projection.container.textContent).not.toContain("extraction produced no sourced relation");
  });

  it("shows relation unit progress while a graph build runs", async () => {
    stubFetch((url) => {
      if (url.endsWith("/projection")) return {
        joinStatus: "KNOWLEDGE_PARTIAL",
        wikiEnabled: true,
        graphEnabled: true,
        runs: [],
        relationRuns: [{
          id: "prj-2",
          projectionType: "relation",
          status: "RELATION_EXTRACTING",
          unitTotal: 34,
          unitSucceeded: 3,
          unitFailed: 1,
          createdAt: "2026-11-20T00:00:00Z",
          updatedAt: "2026-11-20T00:00:00Z",
        }],
        pages: { total: 0, published: 0, pendingReview: 0, stale: 0, indexed: 0 },
        graph: { snapshots: 0, activeSnapshot: "", entities: 0, relations: 0, pendingReview: 0 },
      };
      return {};
    });
    const projection = renderPanel(<ProjectionPanel knowledgeBaseId="kb-1" canWrite={false} />);
    await waitFor(() => expect(projection.container.textContent).toContain("3 / 34"));
    expect(projection.container.textContent).toContain(i18n.t("projection.unitFailed", { count: 1 }));
  });

  it("offers cancel on active runs and retry on failed runs", async () => {
    stubFetch((url) => {
      if (url.endsWith("/projection")) return {
        joinStatus: "KNOWLEDGE_PARTIAL",
        wikiEnabled: true,
        graphEnabled: true,
        runs: [],
        relationRuns: [
          {
            id: "prj-active", projectionType: "relation", status: "RELATION_EXTRACTING",
            unitTotal: 34, unitSucceeded: 3, unitFailed: 0,
            createdAt: "2026-11-20T00:00:00Z", updatedAt: "2026-11-20T00:00:00Z",
          },
          {
            id: "prj-failed", projectionType: "relation", status: "FAILED_RELATION",
            errorCode: "empty_relation_projection", unitTotal: 34, unitSucceeded: 22, unitFailed: 12,
            createdAt: "2026-11-19T00:00:00Z", updatedAt: "2026-11-19T00:00:00Z",
          },
        ],
        pages: { total: 0, published: 0, pendingReview: 0, stale: 0, indexed: 0 },
        graph: { snapshots: 0, activeSnapshot: "", entities: 0, relations: 0, pendingReview: 0 },
      };
      return {};
    });
    const projection = renderPanel(<ProjectionPanel knowledgeBaseId="kb-1" canWrite />);
    await waitFor(() => expect(projection.container.textContent).toContain(i18n.t("projection.cancel")));
    // antd inserts a space between two CJK button characters, so compare
    // whitespace-stripped labels.
    const labels = Array.from(projection.container.querySelectorAll("button"))
      .map((button) => button.textContent?.replace(/\s/g, "") ?? "");
    expect(labels).toContain(i18n.t("projection.retry"));
    expect(labels).toContain(i18n.t("projection.cancel"));
  });

  it("renders the embedding migration panel and settings drawer", async () => {
    stubFetch(() => ({}));
    const migration = renderPanel(
      <EmbeddingMigration
        knowledgeBaseId="kb-1"
        configuration={configurationFixture()}
        catalog={[]}
        canWrite={false}
        onSaved={() => undefined}
      />,
    );
    expect(migration.container.textContent).toContain("向量模型");
    migration.unmount();

    const nonAdminDrawer = renderPanel(
      <SettingsDrawer
        open
        onClose={() => undefined}
        knowledgeBase={knowledgeBase}
        configuration={configurationFixture()}
        canWrite
        canManage
        canDelete
        canOperate
        onChanged={() => undefined}
      />,
    );
    expect(document.body.textContent).toContain(knowledgeBase.name);
    // Non-tenant-admin KB managers must not see Data Sources (backend enforces RequireTenantOperator).
    expect(document.body.textContent).not.toContain(i18n.t("settings.dataSource"));
    nonAdminDrawer.unmount();

    renderPanel(
      <SettingsDrawer
        open
        onClose={() => undefined}
        knowledgeBase={knowledgeBase}
        configuration={configurationFixture()}
        canWrite
        canManage
        canDelete
        canOperate
        onChanged={() => undefined}
      />,
      ["knowledge_base:read", "knowledge_base:write", "tenant:admin"],
    );
    expect(document.body.textContent).toContain(i18n.t("settings.dataSource"));
  });

  it("renders and submits the schema form without a redundant inherit option on boolean fields", async () => {
    const onSave = vi.fn(async () => undefined);
    const onClear = vi.fn(async () => undefined);
    renderPanel(
      <SchemaConfigForm
        domain={{ schema: retrievalSchemaFixture() }}
        override={{}}
        titleKey="settings.retrieval"
        canWrite
        saving={false}
        onSave={onSave}
        onClear={onClear}
      />,
    );
    const saveButton = screen.getByRole("button", { name: /保\s*存/ });
    expect(saveButton).toBeInTheDocument();
    expect(saveButton).toBeDisabled();
    expect(onSave).not.toHaveBeenCalled();
    expect(onClear).not.toHaveBeenCalled();

    const rerankSelect = screen.getByLabelText(i18n.t("retrieval.rerank_enabled"));
    fireEvent.mouseDown(rerankSelect);
    expect(screen.queryByText(new RegExp(i18n.t("common.inherit") + "\\s*\\("))).not.toBeInTheDocument();
    const optionTexts = [...document.querySelectorAll(".ant-select-item-option-content")].map((el) => el.textContent);
    expect(optionTexts).toEqual(["true", "false"]);

    fireEvent.click(document.querySelector('.ant-select-item-option[title="true"]') as HTMLElement);
    expect(saveButton).not.toBeDisabled();
    fireEvent.click(saveButton);
    await waitFor(() => expect(onSave).toHaveBeenCalledWith({ rerank_enabled: true }));
  });

  it("defaults ModelSettings dropdowns to the effective deployment models without an overlapping inherit option", async () => {
    const savedBodies: Record<string, unknown>[] = [];
    stubFetch((url, init) => {
      if (url.endsWith("/models/catalog")) {
        return {
          items: [
            {
              id: "", providerId: "", provider: "remote", model: "qwen-plus", displayName: "qwen-plus",
              capability: "chat", version: "", dimension: 0, source: "deployment", enabled: true, supportsTools: true, supportsVision: false,
            },
            {
              id: "m-chat-2", providerId: "p-1", provider: "Bailian", model: "qwen-max", displayName: "qwen-max",
              capability: "chat", version: "", dimension: 0, source: "provider", enabled: true, supportsTools: true, supportsVision: false,
            },
            {
              id: "", providerId: "", provider: "remote", model: "bge-reranker-v2", displayName: "bge-reranker-v2",
              capability: "rerank", version: "", dimension: 0, source: "deployment", enabled: true, supportsTools: false, supportsVision: false,
            },
          ],
        };
      }
      if (url.endsWith("/knowledge-bases/kb-1") && init?.method === "PATCH") {
        savedBodies.push(JSON.parse(String(init.body ?? "{}")) as Record<string, unknown>);
        return {};
      }
      return {};
    });

    const onSaved = vi.fn();
    renderPanel(
      <ModelSettings knowledgeBaseId="kb-1" configuration={configurationFixture()} canWrite onSaved={onSaved} />,
    );

    expect(await screen.findByText(/qwen-plus · 部署默认/)).toBeInTheDocument();
    expect(screen.getByText(/bge-reranker-v2 · 部署默认/)).toBeInTheDocument();
    const saveButton = screen.getByRole("button", { name: i18n.t("settings.saveSection", { section: i18n.t("models.title") }) });
    expect(saveButton).toBeDisabled();

    const chatSelect = screen.getByLabelText(i18n.t("models.chat"));
    fireEvent.mouseDown(chatSelect);
    expect(screen.queryByText(/继承部署默认|Inherit deployment default/)).not.toBeInTheDocument();

    fireEvent.click(await screen.findByText(/qwen-max · Bailian/));
    expect(saveButton).not.toBeDisabled();
    fireEvent.click(saveButton);

    await waitFor(() => expect(savedBodies).toEqual([{ chat_model: "qwen-max", rerank_model: "" }]));
    expect(onSaved).toHaveBeenCalled();

    // Switching back to the deployment default clears the KB override back to "".
    fireEvent.mouseDown(chatSelect);
    const deploymentOption = document.querySelectorAll(".ant-select-item-option")[0] as HTMLElement;
    fireEvent.click(deploymentOption);
    expect(saveButton).toBeDisabled();
  });
});

describe("tenant configuration and preview", () => {
  it("renders tenant configuration domains and health", async () => {
    const domain = { ...retrievalSchemaFixture(), tenantOverride: {} };
    stubFetch((url) => {
      if (url.endsWith("/tenant/config/health")) {
        return {
          status: "ok",
          highRisk: 0,
          checks: [
            { id: "connectors.plugins", status: "ok", severity: "info", summary: "1 plugin loaded" },
          ],
        };
      }
      if (url.endsWith("/tenant/config")) {
        return {
          retrieval: { schema: retrievalSchemaFixture(), tenantOverride: {}, fields: {} },
          chunking: { schema: [], tenantOverride: {}, fields: {} },
        };
      }
      return {};
    });
    const { TenantConfigurationTab } = await import("./TenantConfigurationTab");
    const page = renderPanel(<TenantConfigurationTab />);
    await waitFor(() => expect(page.container.querySelectorAll("input").length).toBeGreaterThan(0));
    await waitFor(() => expect(page.container.textContent).toContain(i18n.t("configuration.checkConnectorPlugins")));
    void domain;
  });

  it("renders a configuration change preview", async () => {
    const { ConfigPreviewContent } = await import("./ConfigPreviewContent");
    const preview = {
      affected: { knowledgeBases: 1, documents: 2, chunks: 3 },
      impact: "next_ingest",
      estimatedDurationTier: "minutes",
      estimatedCostTier: "low",
      blockers: [],
      rebuildOptional: true,
      changes: [{ domain: "retrieval", key: "top_k", oldValue: 5, newValue: 8, impact: "next_retrieval" }],
    } as unknown as Parameters<typeof ConfigPreviewContent>[0]["preview"];
    const page = renderPanel(<ConfigPreviewContent preview={preview} />);
    expect(page.container.textContent).toContain("top_k");
    expect(page.container.textContent).toContain("1");
  });

  it("renders folder-level ACL list and modal grant workflow", async () => {
    const { FolderACLModal } = await import("./FolderACLModal");
    let granted = false;
    const fetchMock = stubFetch((url, init) => {
      if (url.endsWith("/members")) return { items: [] };
      if (url.endsWith("/folder-acls")) {
        return {
          items: [{
            entry: {
              tenantId: "tenant-1", knowledgeBaseId: "kb-1", folderId: "fld-1",
              userId: "member-a", role: "editor", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
            },
            folderName: "Engineering",
            folderPath: "/Engineering/",
          }],
        };
      }
      if (url.endsWith("/folders/fld-2/acl") && (!init || init.method === undefined)) {
        return {
          folderId: "fld-2",
          knowledgeBaseId: "kb-1",
          items: granted ? [{
            tenantId: "tenant-1", knowledgeBaseId: "kb-1", folderId: "fld-2",
            userId: "viewer-b", role: "viewer", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
          }] : [],
          inherited: [{
            sourceFolderId: "fld-1",
            sourceFolderName: "Engineering",
            sourceFolderPath: "/Engineering/",
            userId: "member-a",
            role: "editor",
          }],
        };
      }
      if (url.endsWith("/folders/fld-2/acl") && init?.method === "POST") {
        granted = true;
        return { folderId: "fld-2", userId: "viewer-b", role: "viewer" };
      }
      return {};
    });

    const settingsView = renderPanel(<MembersSettings knowledgeBaseId="kb-1" ownerId="user-1" canManage />);
    await waitFor(() => expect(settingsView.container.textContent).toContain("/Engineering/"));
    expect(settingsView.container.textContent).toContain("member-a");
    settingsView.unmount();

    const folder = {
      id: "fld-2", knowledgeBaseId: "kb-1", parentId: "fld-1", name: "Specs",
      path: "/Engineering/Specs/", depth: 2, createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
    };
    renderPanel(<FolderACLModal folder={folder} knowledgeBaseId="kb-1" onClose={() => undefined} />, ["knowledge_base:read", "knowledge_base:manage_members"]);
    expect(await screen.findByText("member-a")).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(i18n.t("members.userId")), { target: { value: "viewer-b" } });
    fireEvent.click(screen.getByRole("button", { name: i18n.t("members.add") }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(expect.stringContaining("/folders/fld-2/acl"), expect.objectContaining({ method: "POST" })));
  });

  it("renders readable folder hierarchy paths and warns on redundant space-vs-folder grants", async () => {
    const { FolderACLModal } = await import("./FolderACLModal");
    let kbMembers = [
      { knowledgeBaseId: "kb-1", tenantId: "tenant-1", userId: "user-1", role: "admin", createdAt: "2026-11-01T00:00:00Z" },
      { knowledgeBaseId: "kb-1", tenantId: "tenant-1", userId: "viewer-a", role: "viewer", createdAt: "2026-11-01T00:00:00Z" },
    ];
    const fetchMock = stubFetch((url, init) => {
      if (url.endsWith("/knowledge-bases/kb-1/folders")) {
        return {
          items: [
            { id: "fld-root", knowledgeBaseId: "kb-1", parentId: "", name: "研发部", path: "/fld-root/", depth: 1, createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z" },
            { id: "fld-child", knowledgeBaseId: "kb-1", parentId: "fld-root", name: "架构规范", path: "/fld-root/fld-child/", depth: 2, createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z" },
          ],
        };
      }
      if (url.endsWith("/members/viewer-a") && init?.method === "DELETE") {
        kbMembers = kbMembers.filter((m) => m.userId !== "viewer-a");
        return {};
      }
      if (url.endsWith("/members")) return { items: kbMembers };
      if (url.endsWith("/folder-acls")) {
        return {
          items: [
            {
              entry: {
                tenantId: "tenant-1", knowledgeBaseId: "kb-1", folderId: "fld-child",
                userId: "viewer-a", role: "viewer", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
              },
              folderName: "架构规范",
              folderPath: "/fld-root/fld-child/",
            },
            {
              entry: {
                tenantId: "tenant-1", knowledgeBaseId: "kb-1", folderId: "fld-root",
                userId: "folder-only-u", role: "viewer", createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
              },
              folderName: "研发部",
              folderPath: "/fld-root/",
            },
          ],
        };
      }
      if (url.endsWith("/folders/fld-child/acl")) {
        return {
          folderId: "fld-child",
          knowledgeBaseId: "kb-1",
          items: [],
          inherited: [{
            sourceFolderId: "fld-root",
            sourceFolderName: "研发部",
            sourceFolderPath: "/fld-root/",
            userId: "viewer-a",
            role: "viewer",
          }],
        };
      }
      return {};
    });

    const settingsView = renderPanel(<MembersSettings knowledgeBaseId="kb-1" ownerId="user-1" canManage />);
    await waitFor(() => expect(settingsView.container.textContent).toContain("/研发部/架构规范/"));
    expect(settingsView.container.textContent).not.toContain("/fld-root/");
    expect(settingsView.container.textContent).toContain(i18n.t("folder.aclCoveredByKbTag"));

    // Typing a folder-only user in "Add member" displays the expansion notice.
    fireEvent.change(screen.getByLabelText(i18n.t("members.userId")), { target: { value: "folder-only-u" } });
    expect(await screen.findByText(i18n.t("folder.aclUpgradeToKbInfo", { user: "folder-only-u", count: 1 }))).toBeInTheDocument();

    // Converting an overlapping KB viewer to folder-only removes KB membership and keeps folder grant.
    fireEvent.click(screen.getByRole("button", { name: i18n.t("folder.aclConvertToFolderOnly") }));
    fireEvent.click(await screen.findByRole("button", { name: /^(?:确\s*认|Confirm)$/i }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledWith(expect.stringContaining("/members/viewer-a"), expect.objectContaining({ method: "DELETE" })));
    settingsView.unmount();

    // Modal resolves ID paths for header + inherited entry and warns on overlapping viewer grant.
    const childFolder = {
      id: "fld-child", knowledgeBaseId: "kb-1", parentId: "fld-root", name: "架构规范",
      path: "/fld-root/fld-child/", depth: 2, createdAt: "2026-11-01T00:00:00Z", updatedAt: "2026-11-01T00:00:00Z",
    };
    kbMembers = [
      { knowledgeBaseId: "kb-1", tenantId: "tenant-1", userId: "user-1", role: "admin", createdAt: "2026-11-01T00:00:00Z" },
      { knowledgeBaseId: "kb-1", tenantId: "tenant-1", userId: "viewer-a", role: "viewer", createdAt: "2026-11-01T00:00:00Z" },
    ];
    renderPanel(<FolderACLModal folder={childFolder} knowledgeBaseId="kb-1" ownerId="user-1" onClose={() => undefined} />, ["knowledge_base:read", "knowledge_base:manage_members"]);
    await waitFor(() => expect(document.body.textContent).toContain("/研发部/架构规范/"));
    expect(document.body.textContent).toContain(i18n.t("folder.aclFromParent", { path: "/研发部/" }));
    expect(document.body.textContent).toContain(i18n.t("folder.aclCoveredByKbInline", { kbRole: roleLabel(i18n.t, "viewer") }));
    expect(document.body.textContent).not.toContain("/fld-root/");

    fireEvent.change(screen.getByLabelText(i18n.t("members.userId")), { target: { value: "viewer-a" } });
    await waitFor(() =>
      expect(document.body.textContent).toContain(
        i18n.t("folder.aclMemberOverlapWarning", {
          user: "viewer-a",
          kbRole: roleLabel(i18n.t, "viewer"),
          folderRole: roleLabel(i18n.t, "viewer"),
        }),
      ),
    );
  });
});
