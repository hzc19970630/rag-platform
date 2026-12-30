import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import { Grid } from "antd";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SessionProvider } from "../session";
import { usePreferences } from "../store/preferences";
import { meWith } from "../test/fixtures";
import { AppShell, useNavigation } from "./AppShell";

function wrapper(capabilities: string[]) {
  return ({ children }: { children: ReactNode }) => (
    <SessionProvider value={meWith(capabilities)}>{children}</SessionProvider>
  );
}

function keys(items: ReturnType<typeof useNavigation>): string[] {
  return (items ?? [])
    .map((item) => (item && "key" in item ? String(item.key) : ""))
    .filter(Boolean);
}

describe("sidebar navigation", () => {
  it("shows knowledge bases and chat to a reader", () => {
    const { result } = renderHook(() => useNavigation(), {
      wrapper: wrapper(["knowledge_base:read"]),
    });
    expect(keys(result.current)).toEqual(["knowledge-bases", "chat"]);
  });

  it("adds administration and operations for tenant operators", () => {
    const { result } = renderHook(() => useNavigation(), {
      wrapper: wrapper(["knowledge_base:read", "knowledge_base:manage_members", "tenant:admin"]),
    });
    expect(keys(result.current)).toEqual(["knowledge-bases", "chat", "admin", "ops", "mcp"]);
  });

  it("keeps tenant surfaces off for knowledge-base managers", () => {
    const { result } = renderHook(() => useNavigation(), {
      wrapper: wrapper(["knowledge_base:read", "knowledge_base:manage_members"]),
    });
    expect(keys(result.current)).toEqual(["knowledge-bases", "chat"]);
  });

  it("hides chat without knowledge-base read access", () => {
    const { result } = renderHook(() => useNavigation(), {
      wrapper: wrapper([]),
    });
    expect(keys(result.current)).toEqual(["knowledge-bases"]);
  });
});

describe("AppShell responsive sidebar & resizer", () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    document.body.classList.remove("resizing");
    usePreferences.setState({ sidebarCollapsed: false, sidebarWidth: 236 });
  });

  function renderShell() {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ items: [] }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={["/knowledge-bases"]}>
          <SessionProvider value={meWith(["knowledge_base:read"])}>
            <AppShell />
          </SessionProvider>
        </MemoryRouter>
      </QueryClientProvider>,
    );
  }

  it("auto-collapses once on tablet mount but allows manual expand without snapping back", async () => {
    vi.spyOn(Grid, "useBreakpoint").mockReturnValue({ xs: true, sm: true, md: true, lg: false, xl: false, xxl: false });
    usePreferences.setState({ sidebarCollapsed: false });

    const { unmount } = renderShell();

    await waitFor(() => {
      expect(usePreferences.getState().sidebarCollapsed).toBe(true);
    });

    // User clicks expand on tablet -> sidebar must stay expanded instead of snapping back.
    fireEvent.click(screen.getByRole("button", { name: "expand navigation" }));
    await waitFor(() => {
      expect(usePreferences.getState().sidebarCollapsed).toBe(false);
    });
    expect(screen.getByRole("button", { name: "collapse navigation" })).toBeInTheDocument();
    unmount();
  });

  it("cleans up body resizing class on pointercancel and unmount", () => {
    vi.spyOn(Grid, "useBreakpoint").mockReturnValue({ xs: true, sm: true, md: true, lg: true, xl: true, xxl: false });
    usePreferences.setState({ sidebarCollapsed: false });

    const { unmount } = renderShell();
    const resizer = screen.getByRole("separator", { name: "Resize sidebar" });

    fireEvent.pointerDown(resizer);
    expect(document.body.classList.contains("resizing")).toBe(true);

    window.dispatchEvent(new Event("pointercancel"));
    expect(document.body.classList.contains("resizing")).toBe(false);

    fireEvent.pointerDown(resizer);
    expect(document.body.classList.contains("resizing")).toBe(true);
    unmount();
    expect(document.body.classList.contains("resizing")).toBe(false);
  });
});