import type { Folder, Member } from "../api/types";

const FOLDER_ID_SEGMENT_PATTERN = /^fld-[a-z0-9_-]+$/i;

export type FolderDisplayInput = {
  folderId?: string;
  folderName?: string;
  folderPath?: string;
};

export type FolderGrantOverlap = {
  status: "none" | "redundant" | "elevates_write";
  kbRole?: string;
  removableFromKb: boolean;
};

function wrapDisplaySegments(segments: string[]): string {
  return `/${segments.join("/")}/`;
}

/** Resolves a folder tree path into readable folder names, avoiding raw `fld-*` IDs. */
export function formatFolderDisplayPath(folders: readonly Folder[], input: FolderDisplayInput): string {
  const byId = new Map(folders.map((folder) => [folder.id, folder]));

  if (input.folderId && byId.has(input.folderId)) {
    const segments: string[] = [];
    const visited = new Set<string>();
    let current: Folder | undefined = byId.get(input.folderId);
    while (current && !visited.has(current.id)) {
      visited.add(current.id);
      segments.push(current.name.trim() || current.id);
      current = current.parentId ? byId.get(current.parentId) : undefined;
    }
    if (segments.length > 0) {
      return wrapDisplaySegments(segments.reverse());
    }
  }

  const rawSegments = (input.folderPath ?? "").split("/").filter(Boolean);
  if (rawSegments.length > 0) {
    if (rawSegments.some((segment) => byId.has(segment))) {
      const resolved = rawSegments.map((segment, index) => {
        const match = byId.get(segment);
        if (match?.name.trim()) return match.name.trim();
        if (index === rawSegments.length - 1 && input.folderName?.trim()) {
          return input.folderName.trim();
        }
        return segment;
      });
      return wrapDisplaySegments(resolved);
    }

    const looksLikeIdPath = rawSegments.every(
      (segment) => segment === input.folderId || FOLDER_ID_SEGMENT_PATTERN.test(segment),
    );
    if (!looksLikeIdPath && input.folderPath) {
      return input.folderPath;
    }
  }

  const name = input.folderName?.trim();
  if (name) {
    return wrapDisplaySegments([name]);
  }
  return input.folderPath || input.folderId || "";
}

export function resolveKbMemberRole(
  members: readonly Member[],
  ownerId: string | undefined,
  userId: string,
): string | undefined {
  const target = userId.trim();
  if (!target) return undefined;
  if (ownerId && target === ownerId) return "owner";
  return members.find((member) => member.userId === target)?.role;
}

/** Evaluates how an additive folder grant interacts with existing knowledge-base membership. */
export function evaluateFolderGrantOverlap(
  members: readonly Member[],
  userId: string,
  folderRole: string,
  ownerId?: string,
): FolderGrantOverlap {
  const kbRole = resolveKbMemberRole(members, ownerId, userId);
  if (!kbRole) {
    return { status: "none", removableFromKb: false };
  }
  const removableFromKb = kbRole !== "owner";
  if (kbRole === "owner" || kbRole === "admin" || kbRole === "editor" || (kbRole === "viewer" && folderRole === "viewer")) {
    return { status: "redundant", kbRole, removableFromKb };
  }
  return { status: "elevates_write", kbRole, removableFromKb };
}
