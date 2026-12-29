import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import { ScimTokensCard } from "./ScimTokensCard";

afterEach(() => {
  vi.unstubAllGlobals();
});

function renderCard() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <ScimTokensCard active />
      </AntdApp>
    </QueryClientProvider>,
  );
}

describe("ScimTokensCard", () => {
  it("lists SCIM tokens and issues a new token displaying the secret once", async () => {
    const tokens = [
      {
        id: "sct-1",
        name: "Okta Sync",
        tokenPrefix: "scim_11223344",
        createdBy: "owner-1",
        createdAt: "2026-12-29T08:00:00Z",
      },
    ];
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/auth/config")) {
        return new Response(JSON.stringify({
          oidcEnabled: false,
          oidcIssuer: "",
          ldapEnabled: false,
          scimEnabled: true,
          devAuthEnabled: true,
          sessionCookie: "rag_session",
          sessionTTLHours: 12,
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.endsWith("/scim/tokens") && (!init?.method || init.method === "GET")) {
        return new Response(JSON.stringify({ items: tokens }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/scim/tokens") && init?.method === "POST") {
        tokens.push({
          id: "sct-2",
          name: "Entra Sync",
          tokenPrefix: "scim_aabbccdd",
          createdBy: "owner-1",
          createdAt: "2026-12-29T09:00:00Z",
        });
        return new Response(JSON.stringify({
          scimToken: tokens[1],
          token: "scim_aabbccdd_secretvalue",
        }), { status: 201, headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({}), { status: 204 });
    }));

    renderCard();

    expect(await screen.findByText("Okta Sync")).toBeInTheDocument();
    expect(screen.getByText(i18n.t("admin.scim.enabledTag"))).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: new RegExp(i18n.t("admin.scim.issue")) }));
    const input = await screen.findByPlaceholderText(i18n.t("admin.scim.namePlaceholder"));
    fireEvent.change(input, { target: { value: "Entra Sync" } });
    const buttons = screen.getAllByRole("button", { name: new RegExp(i18n.t("admin.scim.issue")) });
    fireEvent.click(buttons[buttons.length - 1]);

    await waitFor(() => {
      expect(screen.getByText("scim_aabbccdd_secretvalue")).toBeInTheDocument();
    });
  });
});
