import { renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it } from "vitest";
import { usePermissions } from "./session";
import { SessionProvider } from "./session";
import { meWith } from "./test/fixtures";

function wrapper(capabilities: string[]) {
  return ({ children }: { children: ReactNode }) => (
    <SessionProvider value={meWith(capabilities)}>{children}</SessionProvider>
  );
}

describe("usePermissions", () => {
  it("grants viewer read access and question-asking only", () => {
    const { result } = renderHook(() => usePermissions(), {
      wrapper: wrapper(["knowledge_base:read"]),
    });
    expect(result.current.canRead).toBe(true);
    expect(result.current.canWrite).toBe(false);
    expect(result.current.canManage).toBe(false);
    expect(result.current.canDelete).toBe(false);
    expect(result.current.canChat).toBe(true);
    expect(result.current.canAdmin).toBe(false);
    expect(result.current.canOperate).toBe(false);
  });

  it("grants editor write access without member management", () => {
    const { result } = renderHook(() => usePermissions(), {
      wrapper: wrapper(["knowledge_base:read", "knowledge_base:write"]),
    });
    expect(result.current.canWrite).toBe(true);
    expect(result.current.canManage).toBe(false);
    expect(result.current.canOperate).toBe(false);
  });

  it("keeps tenant administration off for knowledge-base managers", () => {
    const { result } = renderHook(() => usePermissions(), {
      wrapper: wrapper([
        "knowledge_base:read",
        "knowledge_base:write",
        "knowledge_base:delete",
        "knowledge_base:manage_members",
      ]),
    });
    expect(result.current.canManage).toBe(true);
    expect(result.current.canDelete).toBe(true);
    expect(result.current.canAdmin).toBe(false);
    expect(result.current.canOperate).toBe(true);
  });

  it("grants tenant operators the administration and operations surfaces", () => {
    const { result } = renderHook(() => usePermissions(), {
      wrapper: wrapper([
        "knowledge_base:read",
        "knowledge_base:write",
        "knowledge_base:delete",
        "knowledge_base:manage_members",
        "tenant:admin",
      ]),
    });
    expect(result.current.canAdmin).toBe(true);
    expect(result.current.canOperate).toBe(true);
  });

  it("evaluates folder-restricted scopes and additive writable folders", () => {
    const base = meWith(["knowledge_base:read", "knowledge_base:write"]);
    const folderViewerMe = {
      ...base,
      scope: {
        ...base.scope,
        folderScopes: { "kb-1": { folderIds: ["fld-pub"], folderPaths: ["/Public/"] } },
      },
    };
    const viewerHook = renderHook(() => usePermissions(), {
      wrapper: ({ children }: { children: ReactNode }) => <SessionProvider value={folderViewerMe}>{children}</SessionProvider>,
    });
    expect(viewerHook.result.current.isFolderRestricted("kb-1")).toBe(true);
    expect(viewerHook.result.current.hasAnyFolderWrite("kb-1")).toBe(false);
    expect(viewerHook.result.current.canWriteInFolder("kb-1", "fld-pub")).toBe(false);
    expect(viewerHook.result.current.canWriteInFolder("kb-1", "")).toBe(false);

    const folderEditorMe = {
      ...base,
      scope: {
        ...base.scope,
        folderScopes: { "kb-1": { folderIds: ["fld-sub"], folderPaths: ["/Public/Sub/"] } },
        writableFolderIds: { "kb-1": ["fld-sub"] },
      },
    };
    const editorHook = renderHook(() => usePermissions(), {
      wrapper: ({ children }: { children: ReactNode }) => <SessionProvider value={folderEditorMe}>{children}</SessionProvider>,
    });
    expect(editorHook.result.current.hasAnyFolderWrite("kb-1")).toBe(true);
    expect(editorHook.result.current.canWriteInFolder("kb-1", "")).toBe(false);
    expect(editorHook.result.current.canWriteInFolder("kb-1", "fld-pub")).toBe(false);
    expect(editorHook.result.current.canWriteInFolder("kb-1", "fld-sub")).toBe(true);
  });
});