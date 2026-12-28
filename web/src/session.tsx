import { createContext, useContext, type ReactNode } from "react";
import type { MeResponse } from "./api/types";

const SessionContext = createContext<MeResponse | undefined>(undefined);

export function SessionProvider({ value, children }: { value: MeResponse; children: ReactNode }) {
  return <SessionContext.Provider value={value}>{children}</SessionContext.Provider>;
}

function useSession(): MeResponse {
  const value = useContext(SessionContext);
  if (!value) throw new Error("useSession must be used inside a protected route");
  return value;
}

function hasCapability(me: MeResponse, capability: string): boolean {
  return me.scope.capabilities.includes(capability);
}

export function usePermissions() {
  const me = useSession();
  const canRead = hasCapability(me, "knowledge_base:read");
  const canWrite = hasCapability(me, "knowledge_base:write");
  const canManage = hasCapability(me, "knowledge_base:manage_members");
  const canDelete = hasCapability(me, "knowledge_base:delete");
  // Tenant-wide surfaces (administration and operations) require the role-derived
  // capability, not just knowledge-base management rights; canOperate still
  // covers knowledge-base-scoped operator actions such as connector sync.
  const canAdmin = hasCapability(me, "tenant:admin");

  function isFolderRestricted(knowledgeBaseId: string): boolean {
    return Boolean(me.scope.folderScopes?.[knowledgeBaseId]);
  }

  function hasAnyFolderWrite(knowledgeBaseId: string): boolean {
    if (!isFolderRestricted(knowledgeBaseId)) {
      return canWrite || (me.scope.writableFolderIds?.[knowledgeBaseId]?.length ?? 0) > 0;
    }
    return (me.scope.writableFolderIds?.[knowledgeBaseId]?.length ?? 0) > 0;
  }

  function canWriteInFolder(knowledgeBaseId: string, folderId: string): boolean {
    const writable = me.scope.writableFolderIds?.[knowledgeBaseId];
    if (folderId && folderId !== "root" && writable?.includes(folderId)) {
      return true;
    }
    if (isFolderRestricted(knowledgeBaseId)) {
      return false;
    }
    return canWrite;
  }

  return {
    me,
    canRead,
    canWrite,
    canManage,
    canDelete,
    canChat: canRead,
    canAdmin,
    canOperate: canManage || canDelete,
    isFolderRestricted,
    hasAnyFolderWrite,
    canWriteInFolder,
  };
}
