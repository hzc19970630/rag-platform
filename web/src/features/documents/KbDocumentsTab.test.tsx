import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { App as AntdApp } from "antd";
import { I18nextProvider } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../i18n";
import type { DocumentSummary, Folder } from "../../api/types";
import { KbDocumentsTab } from "./KbDocumentsTab";

const apiMock = vi.fn();
const downloadDocumentMock = vi.fn();

vi.mock("../../api/client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/client")>();
  return {
    ...actual,
    api: (...args: unknown[]) => apiMock(...args),
    downloadDocument: (...args: unknown[]) => downloadDocumentMock(...args),
    jsonInit: (body: unknown, method = "POST") => ({ method, body: JSON.stringify(body) }),
    uploadDocument: vi.fn(),
  };
});

vi.mock("../../session", () => ({
  usePermissions: () => ({
    me: {
      principal: { tenantId: "tenant-1", subjectId: "user-1" },
      scope: { role: "owner", capabilities: ["knowledge_base:write", "knowledge_base:delete"], writableFolderIds: {} },
    },
    isFolderRestricted: () => false,
    hasAnyFolderWrite: () => true,
    canWriteInFolder: () => true,
  }),
}));

vi.mock("../../components/FolderTree", () => ({
  FOLDER_ALL: "all",
  FOLDER_ROOT: "root",
  FolderTree: (props: {
    folders: Folder[];
    onRename: (folder: Folder) => void;
    onDownload: (folders: Folder[]) => void;
  }) => (
    <div data-testid="mock-folder-tree">
      {props.folders.map((folder) => (
        <div key={folder.id}>
          <button type="button" onClick={() => props.onRename(folder)} data-testid={`rename-${folder.id}`}>
            rename-{folder.name}
          </button>
          <button type="button" onClick={() => props.onDownload([folder])} data-testid={`download-${folder.id}`}>
            download-{folder.name}
          </button>
        </div>
      ))}
    </div>
  ),
}));

vi.mock("../upload/useUploadQueue", () => ({
  useUploadQueue: () => ({
    jobs: [],
    open: false,
    setOpen: vi.fn(),
    enqueue: vi.fn(),
  }),
}));

vi.mock("../upload/UploadQueueModal", () => ({
  UploadQueueModal: () => null,
}));

vi.mock("../settings/FolderACLModal", () => ({
  FolderACLModal: () => null,
}));

const folder1: Folder = {
  id: "fld-1",
  knowledgeBaseId: "kb-1",
  name: "Policies",
  parentId: "",
  depth: 0,
  path: "/Policies",
  createdAt: "2026-12-29T00:00:00Z",
  updatedAt: "2026-12-29T00:00:00Z",
};

const doc1: DocumentSummary = {
  document: {
    id: "doc-1",
    filename: "alpha.pdf",
    mimeType: "application/pdf",
    status: "ACTIVE",
    folderId: "fld-1",
    latestVersionId: "ver-1",
    createdAt: "2026-12-29T00:00:00Z",
    updatedAt: "2026-12-29T00:00:00Z",
  },
  version: {
    id: "ver-1",
    version: 1,
    status: "READY",
    sizeBytes: 1024,
  },
  tags: [],
  contentReady: true,
  previewable: true,
};

const doc2: DocumentSummary = {
  document: {
    ...doc1.document,
    id: "doc-2",
    filename: "beta.pdf",
  },
  version: {
    ...doc1.version,
    id: "ver-2",
  },
  tags: [],
  contentReady: true,
  previewable: true,
};

function renderTab() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <I18nextProvider i18n={i18n}>
          <AntdApp>
            <KbDocumentsTab
              knowledgeBaseId="kb-1"
              knowledgeBaseName="Engineering"
              ownerId="user-1"
              canWrite
              canManage
              canDelete
            />
          </AntdApp>
        </I18nextProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

describe("KbDocumentsTab", () => {
  beforeEach(() => {
    apiMock.mockReset();
    downloadDocumentMock.mockReset();
    apiMock.mockImplementation((path: string, init?: { method?: string }) => {
      if (path === "/knowledge-bases/kb-1/folders") {
        return Promise.resolve({ items: [folder1] });
      }
      if (path === "/knowledge-bases/kb-1/tags") {
        return Promise.resolve({ items: [] });
      }
      if (path.startsWith("/knowledge-bases/kb-1/documents")) {
        return Promise.resolve({ items: [doc1, doc2], hasMore: false, nextCursor: "" });
      }
      if (path === "/documents/doc-1" && init?.method === "DELETE") {
        return Promise.resolve(undefined);
      }
      return Promise.resolve({});
    });
  });

  it("removes a deleted document ID from selected state in remove()", async () => {
    let deletedDoc1 = false;
    const baseImpl = apiMock.getMockImplementation()!;
    apiMock.mockImplementation((path: string, init?: { method?: string }) => {
      if (path === "/documents/doc-1" && init?.method === "DELETE") {
        deletedDoc1 = true;
        return Promise.resolve(undefined);
      }
      if (path.startsWith("/knowledge-bases/kb-1/documents")) {
        return Promise.resolve({
          items: deletedDoc1 ? [doc2] : [doc1, doc2],
          hasMore: false,
          nextCursor: "",
        });
      }
      return baseImpl(path, init);
    });

    renderTab();
    expect(await screen.findByText("alpha.pdf")).toBeInTheDocument();

    const checkboxes = screen.getAllByRole("checkbox");
    // checkboxes[0] is select-all; checkboxes[1] is doc-1; checkboxes[2] is doc-2
    fireEvent.click(checkboxes[1]);
    fireEvent.click(checkboxes[2]);
    expect(await screen.findByText(i18n.t("batch.selected", { count: 2 }))).toBeInTheDocument();

    const deleteButtons = screen.getAllByRole("button", { name: i18n.t("common.delete") });
    // First table row delete button belongs to doc-1.
    const rowDelete = deleteButtons.find((btn) => btn.classList.contains("table-action-btn"));
    expect(rowDelete).toBeTruthy();
    fireEvent.click(rowDelete!);

    const confirmDialog = await screen.findByRole("dialog");
    const confirmDeleteBtn = within(confirmDialog).getByRole("button", { name: /删\s*除|Delete/i });
    fireEvent.click(confirmDeleteBtn);

    await waitFor(() => {
      expect(screen.getByText(i18n.t("batch.selected", { count: 1 }))).toBeInTheDocument();
    });
  });

  it("blocks empty folder names and prevents duplicate PATCH calls while saveFolder() is busy", async () => {
    let resolvePatch!: () => void;
    let patchCalls = 0;
    const baseImpl = apiMock.getMockImplementation()!;
    apiMock.mockImplementation((path: string, init?: { method?: string }) => {
      if (path === "/folders/fld-1" && init?.method === "PATCH") {
        patchCalls += 1;
        return new Promise<void>((resolve) => {
          resolvePatch = resolve;
        });
      }
      return baseImpl(path, init);
    });

    renderTab();
    fireEvent.click(await screen.findByTestId("rename-fld-1"));

    const dialog = await screen.findByRole("dialog");
    const nameInput = within(dialog).getByPlaceholderText(i18n.t("folder.name"));
    const okBtn = within(dialog).getByRole("button", { name: /保\s*存|Save/i });

    // Whitespace-only name disables OK and does not call PATCH.
    fireEvent.change(nameInput, { target: { value: "   " } });
    expect(okBtn).toBeDisabled();
    fireEvent.click(okBtn);
    expect(patchCalls).toBe(0);

    // Valid name submits once and guards against double-click while in flight.
    fireEvent.change(nameInput, { target: { value: "  Policies V2  " } });
    expect(okBtn).not.toBeDisabled();
    fireEvent.click(okBtn);
    fireEvent.click(okBtn);
    expect(patchCalls).toBe(1);

    await act(async () => {
      resolvePatch();
    });
    expect(await screen.findByText(i18n.t("folder.updateSuccess"))).toBeInTheDocument();
    const patchCall = apiMock.mock.calls.find(([p, init]) => p === "/folders/fld-1" && init?.method === "PATCH");
    expect(patchCall).toBeTruthy();
    expect(JSON.parse(patchCall![1].body)).toEqual({ name: "Policies V2" });
  });

  it("stops downloadFolderDocuments cleanly when unmounted mid-download", async () => {
    let resolveFirstDownload!: () => void;
    downloadDocumentMock.mockImplementationOnce(
      () => new Promise<void>((resolve) => {
        resolveFirstDownload = resolve;
      }),
    );

    const view = renderTab();
    fireEvent.click(await screen.findByTestId("download-fld-1"));

    await waitFor(() => {
      expect(downloadDocumentMock).toHaveBeenCalledTimes(1);
    });
    expect(downloadDocumentMock).toHaveBeenCalledWith("doc-1", "alpha.pdf", expect.any(AbortSignal));
    const passedSignal = downloadDocumentMock.mock.calls[0][2] as AbortSignal;
    expect(passedSignal.aborted).toBe(false);

    // Unmount while the first download is still in flight.
    view.unmount();
    expect(passedSignal.aborted).toBe(true);
    await act(async () => {
      resolveFirstDownload();
      await new Promise((resolve) => setTimeout(resolve, 300));
    });

    // Must NOT start downloading doc-2 after unmount.
    expect(downloadDocumentMock).toHaveBeenCalledTimes(1);
  });
});
