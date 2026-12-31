import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import {
  buildProviderRequest,
  deploymentCatalog,
  draftFrom,
  ModelProvidersTab,
  visionModelCandidates,
  visionSelectionKey,
  visionUpdatePayloadFromKey,
  type Draft,
} from "./ModelProvidersTab";
import type { ModelCatalogEntry, ModelProvider } from "../../api/types";

function catalogEntry(overrides: Partial<ModelCatalogEntry> = {}): ModelCatalogEntry {
  return {
    id: "",
    providerId: "",
    provider: "remote",
    model: "chat-a",
    displayName: "chat-a",
    capability: "chat",
    version: "deployment",
    dimension: 0,
    source: "deployment",
    enabled: true,
    supportsTools: true,
    ...overrides,
  };
}

function draft(overrides: Partial<Draft> = {}): Draft {
  return {
    name: " primary ",
    kind: "openai_compatible",
    baseUrl: " https://llm.example.com/v1 ",
    apiKey: "",
    apiKeySet: true,
    healthUrl: "",
    rerankProtocol: "",
    enabled: true,
    models: [{ model: "chat-a", displayName: "", capability: "chat", version: "", dimension: 0, enabled: true, supportsTools: true, supportsVision: false }],
    ...overrides,
  };
}

describe("deploymentCatalog", () => {
  it("keeps only env/YAML models and hides tenant provider entries", () => {
    const items = [
      catalogEntry({ model: "chat-env", capability: "chat", source: "deployment", dimension: 0 }),
      catalogEntry({ model: "embed-env", capability: "embedding", source: "deployment", dimension: 1024 }),
      catalogEntry({ id: "m1", providerId: "p1", model: "chat-tenant", provider: "tenant-a", source: "provider" }),
    ];
    expect(deploymentCatalog(items).map((entry) => entry.model)).toEqual(["chat-env", "embed-env"]);
  });
});

describe("buildProviderRequest", () => {
  it("keeps the stored key when the field is blank and trims the endpoint", () => {
    const payload = buildProviderRequest(draft());
    expect(payload.name).toBe("primary");
    expect(payload.base_url).toBe("https://llm.example.com/v1");
    expect(payload.api_key).toBeUndefined();
    expect(payload.models).toHaveLength(1);
    expect(payload.models[0].version).toBe("");
  });

  it("sends a typed key and drops empty model rows", () => {
    const payload = buildProviderRequest(draft({
      apiKey: "sk-typed",
      models: [
        { model: " ", displayName: "", capability: "chat", version: "", dimension: 0, enabled: true, supportsTools: true, supportsVision: false },
        { model: "embed-a", displayName: "Embed A", capability: "embedding", version: "v3", dimension: 1024, enabled: false, supportsTools: true, supportsVision: false },
      ],
    }));
    expect(payload.api_key).toBe("sk-typed");
    expect(payload.models).toEqual([
      {
        model: "embed-a", display_name: "Embed A", capability: "embedding",
        version: "v3", dimension: 1024, enabled: false, supports_tools: false, supports_vision: false,
      },
    ]);
  });

  it("zeroes the dimension for non-embedding capabilities", () => {
    const payload = buildProviderRequest(draft({
      models: [{ model: "rerank-a", displayName: "", capability: "rerank", version: "", dimension: 768, enabled: true, supportsTools: true, supportsVision: false }],
    }));
    expect(payload.models[0].dimension).toBe(0);
    expect("rerank_protocol" in payload).toBe(false);
  });

  it("round-trips rerankProtocol from provider draft into PATCH request payload", () => {
    const provider: ModelProvider = {
      id: "prov-rerank",
      name: "DashScope Rerank",
      kind: "openai_compatible",
      baseUrl: "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank",
      apiKeySet: true,
      healthUrl: "",
      rerankProtocol: "dashscope",
      enabled: true,
      createdAt: "2026-12-30T00:00:00Z",
      updatedAt: "2026-12-30T00:00:00Z",
      models: [
        catalogEntry({
          id: "m-rerank",
          providerId: "prov-rerank",
          provider: "DashScope Rerank",
          model: "gte-rerank-v2",
          capability: "rerank",
          source: "provider",
        }),
      ],
    };
    const loadedDraft = draftFrom(provider);
    expect(loadedDraft.rerankProtocol).toBe("dashscope");
    const payload = buildProviderRequest(loadedDraft);
    expect(payload.rerank_protocol).toBe("dashscope");
  });
});

describe("vision model helpers", () => {
  it("filters enabled vision-capable chat entries and deduplicates by model name", () => {
    const items = [
      catalogEntry({ model: "qwen-plus", capability: "chat", supportsVision: false, enabled: true }),
      catalogEntry({ id: "m1", providerId: "p1", provider: "mm", model: "qwen4-max", capability: "chat", supportsVision: true, enabled: true, source: "provider" }),
      catalogEntry({ id: "m2", providerId: "p2", provider: "mm-dup", model: "qwen4-max", capability: "chat", supportsVision: true, enabled: true, source: "provider" }),
      catalogEntry({ id: "m3", providerId: "p3", provider: "off", model: "vl-disabled", capability: "chat", supportsVision: true, enabled: false, source: "provider" }),
      catalogEntry({ id: "m4", providerId: "p4", provider: "emb", model: "embed-vl", capability: "embedding", supportsVision: true, enabled: true, source: "provider" }),
    ];
    expect(visionModelCandidates(items).map((entry) => entry.model)).toEqual(["qwen4-max"]);
  });

  it("maps vision settings to select keys and update payloads cleanly", () => {
    expect(visionSelectionKey(undefined)).toBe("inherit");
    expect(visionSelectionKey({ mode: "inherit", model: "" })).toBe("inherit");
    expect(visionSelectionKey({ mode: "disabled", model: "" })).toBe("disabled");
    expect(visionSelectionKey({ mode: "offline", model: "" })).toBe("offline");
    expect(visionSelectionKey({ mode: "model", model: "qwen4-max" })).toBe("model:qwen4-max");

    expect(visionUpdatePayloadFromKey("inherit")).toEqual({ mode: "inherit" });
    expect(visionUpdatePayloadFromKey("offline")).toEqual({ mode: "offline" });
    expect(visionUpdatePayloadFromKey("disabled")).toEqual({ mode: "disabled" });
    expect(visionUpdatePayloadFromKey("model:qwen4-max")).toEqual({ mode: "model", model: "qwen4-max" });
  });
});

describe("ModelProvidersTab vision card", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("renders vision selector, allows picking a vision model, and saves via PUT /models/vision", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/models/providers")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/catalog")) {
        return new Response(JSON.stringify({
          items: [
            catalogEntry({ id: "m1", providerId: "p1", provider: "多模态", model: "qwen4-max", displayName: "qwen4-max", capability: "chat", supportsVision: true, source: "provider" }),
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision") && (!init?.method || init.method === "GET")) {
        return new Response(JSON.stringify({
          mode: "inherit", model: "", effectiveModel: "", effectiveSource: "none", deploymentModel: "",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision") && init?.method === "PUT") {
        return new Response(JSON.stringify({
          mode: "model", model: "qwen4-max", effectiveModel: "qwen4-max", effectiveSource: "tenant", deploymentModel: "",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <ModelProvidersTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    const select = await screen.findByLabelText(i18n.t("admin.modelProviders.visionTitle"));
    expect(await screen.findByText(i18n.t("admin.modelProviders.visionSourceNone"))).toBeInTheDocument();

    const saveBtn = screen.getByRole("button", { name: /保\s*存|Save/ });
    expect(saveBtn).toBeDisabled();

    fireEvent.mouseDown(select);
    fireEvent.click(await screen.findByText(/qwen4-max · 多模态/));
    expect(saveBtn).not.toBeDisabled();

    fireEvent.click(saveBtn);
    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining("/models/vision"),
        expect.objectContaining({ method: "PUT" }),
      );
    });
    expect(await screen.findByText(i18n.t("admin.modelProviders.visionSourceTenant", { model: "qwen4-max" }))).toBeInTheDocument();
  });

  it("shows a warning when the saved tenant vision model is disabled or missing from catalog", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/models/providers")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/catalog")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision")) {
        return new Response(JSON.stringify({
          mode: "model", model: "removed-vl", effectiveModel: "removed-vl", effectiveSource: "tenant", deploymentModel: "",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <ModelProvidersTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(i18n.t("admin.modelProviders.visionUnavailableWarning", { model: "removed-vl" }))).toBeInTheDocument();
  });

  it("omits the redundant inherit option and selects the matching candidate when deploymentModel exists in catalog", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/models/providers")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/catalog")) {
        return new Response(JSON.stringify({
          items: [
            catalogEntry({ id: "m1", providerId: "p1", provider: "多模态", model: "qwen4-max", displayName: "qwen4-max", capability: "chat", supportsVision: true, source: "provider" }),
          ],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision")) {
        return new Response(JSON.stringify({
          mode: "inherit", model: "", effectiveModel: "qwen4-max", effectiveSource: "deployment", deploymentModel: "qwen4-max",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <ModelProvidersTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    const select = await screen.findByLabelText(i18n.t("admin.modelProviders.visionTitle"));
    expect(await screen.findByText(new RegExp(`qwen4-max · 多模态 · ${i18n.t("admin.modelProviders.deploymentSource")}`))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /保\s*存|Save/ })).toBeDisabled();

    fireEvent.mouseDown(select);
    expect(screen.queryByText(i18n.t("admin.modelProviders.visionInheritWithEnv", { model: "qwen4-max" }))).not.toBeInTheDocument();
    expect(document.querySelectorAll(".ant-select-item-option")).toHaveLength(3);
  });

  it("keeps deployment-sourced vision candidate when it matches deploymentModel", async () => {
    const { summarizeProviderCatalog } = await import("./ModelProvidersTab");
    const summary = summarizeProviderCatalog(
      [catalogEntry({ model: "qwen4-max", displayName: "qwen4-max", capability: "chat", supportsVision: true, source: "deployment" })],
      { mode: "inherit", model: "", effectiveModel: "qwen4-max", effectiveSource: "deployment", deploymentModel: "qwen4-max" },
      false,
      {
        deploymentSource: "部署默认",
        inheritWithEnv: "跟随部署默认（.env: qwen4-max）",
        inheritUnset: "跟随部署默认（.env 未配置）",
        offline: "离线轻量 CPU OCR",
        disabled: "关闭视觉识别",
        missingModel: "missing",
      },
    );
    expect(summary.savedVisionKey).toBe("model:qwen4-max");
    expect(summary.visionOptions).toEqual([
      { value: "model:qwen4-max", label: "qwen4-max · 部署默认" },
      { value: "offline", label: "离线轻量 CPU OCR" },
      { value: "disabled", label: "关闭视觉识别" },
    ]);
  });

  it("displays offline CPU OCR source badge when offline mode is active", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/models/providers")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/catalog")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision")) {
        return new Response(JSON.stringify({
          mode: "offline", model: "", effectiveModel: "offline:tesseract", effectiveSource: "offline", deploymentModel: "", offlineMode: "off", offlineEngine: "tesseract",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <ModelProvidersTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(i18n.t("admin.modelProviders.visionSourceOffline", { model: "offline:tesseract" }))).toBeInTheDocument();
  });

  it("preserves rerank_protocol in PATCH body when editing a rerank provider in the drawer", async () => {
    const patchBodies: Array<Record<string, unknown>> = [];
    const provider: ModelProvider = {
      id: "prov-ds",
      name: "DashScope Reranker",
      kind: "openai_compatible",
      baseUrl: "https://dashscope.aliyuncs.com/api/v1/services/rerank/text-rerank/text-rerank",
      apiKeySet: true,
      healthUrl: "",
      rerankProtocol: "dashscope",
      enabled: true,
      createdAt: "2026-12-30T00:00:00Z",
      updatedAt: "2026-12-30T00:00:00Z",
      models: [
        catalogEntry({
          id: "m-ds",
          providerId: "prov-ds",
          provider: "DashScope Reranker",
          model: "gte-rerank-v2",
          capability: "rerank",
          source: "provider",
        }),
      ],
    };
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url.endsWith("/models/providers") && (!init?.method || init.method === "GET")) {
        return new Response(JSON.stringify({ items: [provider] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/providers/prov-ds") && init?.method === "PATCH") {
        patchBodies.push(JSON.parse(String(init.body ?? "{}")) as Record<string, unknown>);
        return new Response(JSON.stringify(provider), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/catalog")) {
        return new Response(JSON.stringify({ items: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/models/vision")) {
        return new Response(JSON.stringify({
          mode: "inherit", model: "", effectiveModel: "", effectiveSource: "none", deploymentModel: "",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 404 });
    }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AntdApp>
          <ModelProvidersTab active />
        </AntdApp>
      </QueryClientProvider>,
    );

    const editBtn = await screen.findByRole("button", { name: new RegExp(i18n.t("admin.modelProviders.edit")) });
    fireEvent.click(editBtn);

    expect(await screen.findByLabelText(i18n.t("admin.modelProviders.rerankProtocol"))).toBeInTheDocument();
    const saveButtons = screen.getAllByRole("button", { name: /保\s*存|Save/ });
    // Drawer save button is the last Save button (vision card Save button is first).
    fireEvent.click(saveButtons[saveButtons.length - 1]);

    await waitFor(() => {
      expect(patchBodies).toHaveLength(1);
    });
    expect(patchBodies[0].rerank_protocol).toBe("dashscope");
  });
});