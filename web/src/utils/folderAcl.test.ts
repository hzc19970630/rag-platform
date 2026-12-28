import { describe, expect, it } from "vitest";
import type { Folder, Member } from "../api/types";
import { evaluateFolderGrantOverlap, formatFolderDisplayPath } from "./folderAcl";

function makeFolder(overrides: Partial<Folder>): Folder {
  return {
    id: "fld-1",
    knowledgeBaseId: "kb-1",
    parentId: "",
    name: "Engineering",
    path: "/fld-1/",
    depth: 1,
    createdAt: "2026-11-01T00:00:00Z",
    updatedAt: "2026-11-01T00:00:00Z",
    ...overrides,
  };
}

function makeMember(userId: string, role: string): Member {
  return {
    knowledgeBaseId: "kb-1",
    userId,
    role,
    createdAt: "2026-11-01T00:00:00Z",
    updatedAt: "2026-11-01T00:00:00Z",
  };
}

describe("formatFolderDisplayPath", () => {
  it("resolves nested folder IDs into readable breadcrumb names", () => {
    const folders = [
      makeFolder({ id: "fld-root", parentId: "", name: "研发文档", path: "/fld-root/", depth: 1 }),
      makeFolder({ id: "fld-child", parentId: "fld-root", name: "架构规范", path: "/fld-root/fld-child/", depth: 2 }),
    ];
    expect(
      formatFolderDisplayPath(folders, {
        folderId: "fld-child",
        folderName: "架构规范",
        folderPath: "/fld-root/fld-child/",
      }),
    ).toBe("/研发文档/架构规范/");
  });

  it("hides raw fld-* ID paths before folder tree loads", () => {
    expect(
      formatFolderDisplayPath([], {
        folderId: "fld-0f42b4e38f6e2a0d4c42a64b",
        folderName: "财务制度",
        folderPath: "/fld-0f42b4e38f6e2a0d4c42a64b/",
      }),
    ).toBe("/财务制度/");
  });

  it("partially resolves ancestor segments when child folder is missing from tree", () => {
    const folders = [
      makeFolder({ id: "fld-root", parentId: "", name: "研发文档", path: "/fld-root/", depth: 1 }),
    ];
    expect(
      formatFolderDisplayPath(folders, {
        folderId: "fld-missing",
        folderName: "子目录",
        folderPath: "/fld-root/fld-missing/",
      }),
    ).toBe("/研发文档/子目录/");
  });

  it("guards against parentId cycles and preserves readable test fixture paths", () => {
    const cyclic = [
      makeFolder({ id: "fld-a", parentId: "fld-b", name: "A" }),
      makeFolder({ id: "fld-b", parentId: "fld-a", name: "B" }),
    ];
    expect(formatFolderDisplayPath(cyclic, { folderId: "fld-a", folderName: "A" })).toBe("/B/A/");
    expect(
      formatFolderDisplayPath([], {
        folderId: "fld-1",
        folderName: "Engineering",
        folderPath: "/Engineering/",
      }),
    ).toBe("/Engineering/");
  });
});

describe("evaluateFolderGrantOverlap", () => {
  const members = [
    makeMember("dev-user", "admin"),
    makeMember("editor-a", "editor"),
    makeMember("admin-b", "admin"),
    makeMember("viewer-a", "viewer"),
  ];

  it("distinguishes non-members, redundant grants, owner non-removability, and viewer write elevation", () => {
    expect(evaluateFolderGrantOverlap(members, "external-u", "viewer", "dev-user")).toEqual({
      status: "none",
      removableFromKb: false,
    });
    expect(evaluateFolderGrantOverlap(members, "viewer-a", "viewer", "dev-user")).toEqual({
      status: "redundant",
      kbRole: "viewer",
      removableFromKb: true,
    });
    expect(evaluateFolderGrantOverlap(members, "viewer-a", "editor", "dev-user")).toEqual({
      status: "elevates_write",
      kbRole: "viewer",
      removableFromKb: true,
    });
    expect(evaluateFolderGrantOverlap(members, "editor-a", "viewer", "dev-user")).toEqual({
      status: "redundant",
      kbRole: "editor",
      removableFromKb: true,
    });
    expect(evaluateFolderGrantOverlap(members, "admin-b", "editor", "dev-user")).toEqual({
      status: "redundant",
      kbRole: "admin",
      removableFromKb: true,
    });
    expect(evaluateFolderGrantOverlap(members, "dev-user", "editor", "dev-user")).toEqual({
      status: "redundant",
      kbRole: "owner",
      removableFromKb: false,
    });
  });
});
