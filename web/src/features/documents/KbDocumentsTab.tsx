import {
  DeleteOutlined,
  DownloadOutlined,
  FolderOutlined,
  QuestionCircleOutlined,
  ReloadOutlined,
  SearchOutlined,
  SyncOutlined,
  TagsOutlined,
  UploadOutlined,
} from "@ant-design/icons";
import {
  App,
  Button,
  Dropdown,
  Flex,
  Input,
  Modal,
  Select,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
  type MenuProps,
  type TableColumnsType,
} from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type ChangeEvent } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { api, downloadDocument, jsonInit, uploadDocument } from "../../api/client";
import { queryKeys, terminalVersionStatuses, useDocuments, useFolders, useTags } from "../../api/hooks";
import type { BatchDocumentsResult, DocumentPage, DocumentSummary, Folder, Tag as TagView } from "../../api/types";
import { DocumentStatusBadge } from "../../components/DocumentStatusBadge";
import { EmptyState } from "../../components/EmptyState";
import { FOLDER_ALL, FOLDER_ROOT, FolderTree } from "../../components/FolderTree";
import { FolderTreeSelect } from "../../components/FolderTreeSelect";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { usePermissions } from "../../session";
import { FAQ_CSV_TEMPLATE, FAQ_MARKDOWN_TEMPLATE, FAQ_TAG_NAME, triggerTextDownload } from "../../utils/faq";
import { formatSize, formatTime } from "../../utils/format";
import { FolderACLModal } from "../settings/FolderACLModal";
import { UploadQueueModal } from "../upload/UploadQueueModal";
import { useUploadQueue } from "../upload/useUploadQueue";

const accept = ".pdf,.docx,.xlsx,.csv,.pptx,.wps,.et,.dps,.md,.txt,.html,.htm,.png,.jpg,.jpeg,.webp,.bmp";
const faqAccept = ".csv,.xlsx,.et,.md,.txt,.docx,.html,.htm,.wps";
const EMPTY_FOLDERS: Folder[] = [];
const EMPTY_TAGS: TagView[] = [];

function folderSubtreeIds(folders: Folder[], rootId: string): string[] {
  const ids = new Set([rootId]);
  let added = true;
  while (added) {
    added = false;
    for (const folder of folders) {
      if (folder.parentId && ids.has(folder.parentId) && !ids.has(folder.id)) {
        ids.add(folder.id);
        added = true;
      }
    }
  }
  return [...ids];
}

export type KbDocumentsTabProps = {
  knowledgeBaseId: string;
  knowledgeBaseName: string;
  ownerId: string;
  canWrite: boolean;
  canManage: boolean;
  canDelete: boolean;
};

export function KbDocumentsTab({
  knowledgeBaseId,
  knowledgeBaseName,
  ownerId,
  canWrite,
  canManage,
  canDelete,
}: KbDocumentsTabProps) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { me, isFolderRestricted, hasAnyFolderWrite, canWriteInFolder } = usePermissions();
  const folderRestricted = isFolderRestricted(knowledgeBaseId);
  const canWriteAnywhere = hasAnyFolderWrite(knowledgeBaseId);
  const writableIds = me.scope.writableFolderIds?.[knowledgeBaseId] ?? [];
  const [folderKey, setFolderKey] = useState(FOLDER_ALL);
  const [filenameFilter, setFilenameFilter] = useState("");
  const [tagFilter, setTagFilter] = useState<string[]>([]);
  const [selected, setSelected] = useState<string[]>([]);
  const [batchBusy, setBatchBusy] = useState("");
  const [folderDialog, setFolderDialog] = useState<{ mode: "rename" | "move"; folder: Folder }>();
  const [folderName, setFolderName] = useState("");
  const [folderParent, setFolderParent] = useState("");
  const [folderSaving, setFolderSaving] = useState(false);
  const [aclFolder, setAclFolder] = useState<Folder>();
  const [tagManagerOpen, setTagManagerOpen] = useState(false);
  const [tagName, setTagName] = useState("");
  const [tagBusy, setTagBusy] = useState("");
  const [editingTag, setEditingTag] = useState<{ id: string; name: string }>();
  const [tagDialog, setTagDialog] = useState<"tag" | "untag">();
  const [tagSelection, setTagSelection] = useState<string[]>([]);
  const [moveOpen, setMoveOpen] = useState(false);
  const [moveTarget, setMoveTarget] = useState(FOLDER_ROOT);
  const [replacing, setReplacing] = useState("");
  const uploadRef = useRef<HTMLInputElement>(null);
  const faqUploadRef = useRef<HTMLInputElement>(null);
  const replaceRef = useRef<HTMLInputElement>(null);
  const replaceTarget = useRef("");
  const mountedRef = useRef(true);
  const downloadAbortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      downloadAbortRef.current?.abort();
      downloadAbortRef.current = null;
    };
  }, []);
  const folders = useFolders(knowledgeBaseId).data ?? EMPTY_FOLDERS;
  const tags = useTags(knowledgeBaseId).data ?? EMPTY_TAGS;
  const folderId = folderKey === FOLDER_ALL ? "" : folderKey === FOLDER_ROOT ? "root" : folderKey;
  const activeFolderId = folderId === "root" ? "" : folderId;
  const canWriteCurrent = canWriteInFolder(knowledgeBaseId, activeFolderId);
  const uploadQueue = useUploadQueue({
    knowledgeBaseId,
    folderId: folderId && folderId !== "root" ? folderId : "",
    scopeKey: `${me.principal.tenantId}:${me.principal.subjectId}`,
    onUploaded: async () => {
      await refresh();
      await queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBase(knowledgeBaseId) });
    },
  });
  const documents = useDocuments(knowledgeBaseId, { folderId, tagIds: tagFilter });
  const items = useMemo(
    () => documents.data?.pages.flatMap((page) => page.items) ?? [],
    [documents.data],
  );
  const normalizedFilenameFilter = filenameFilter.trim().toLowerCase();
  const visibleItems = useMemo(
    () => (normalizedFilenameFilter
      ? items.filter((item) => item.document.filename.toLowerCase().includes(normalizedFilenameFilter))
      : items),
    [items, normalizedFilenameFilter],
  );
  const processing = items.some((item) => !terminalVersionStatuses.has(item.version.status));
  const filtered = folderId !== "" || tagFilter.length > 0 || normalizedFilenameFilter !== "";

  const disabledFolderIds = folderDialog ? folderSubtreeIds(folders, folderDialog.folder.id) : [];
  const nonWritableFolderIds = folders
    .filter((folder) => !canWriteInFolder(knowledgeBaseId, folder.id))
    .map((folder) => folder.id);

  function refresh() {
    return Promise.all([
      documents.refetch(),
      queryClient.invalidateQueries({ queryKey: queryKeys.folders(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.tags(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.me }),
    ]);
  }

  async function runBatch(action: string, extra: Record<string, unknown> = {}) {
    if (selected.length === 0) return;
    setBatchBusy(action);
    try {
      const result = await api<BatchDocumentsResult>(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents/batch`, jsonInit({
        action, documentIds: selected, ...extra,
      }));
      const failed = result.items.filter((item) => !item.ok).length;
      if (failed > 0) {
        message.warning(t("batch.partial", { failed }));
      } else {
        message.success(t("batch.done"));
      }
      setSelected([]);
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("batch.failed"));
    } finally {
      setBatchBusy("");
    }
  }

  async function createFolder(parentID: string, name: string) {
    try {
      await api(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/folders`, jsonInit({ name, parentId: parentID }));
      message.success(t("folder.createSuccess"));
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("folder.saveFailed"));
      throw cause;
    }
  }

  function openFolderDialog(folder: Folder, mode: "rename" | "move") {
    setFolderName(folder.name);
    setFolderParent(folder.parentId ?? "");
    setFolderDialog({ mode, folder });
  }

  async function downloadFolderDocuments(selectedFolders: Folder[]) {
    downloadAbortRef.current?.abort();
    const controller = new AbortController();
    downloadAbortRef.current = controller;
    setBatchBusy("download");
    let downloaded = 0;
    try {
      // A parent folder already includes its subtree, so selected parent/child
      // pairs must not download the same document twice.
      const files = new Map<string, string>();
      for (const folder of selectedFolders) {
        let cursor = "";
        do {
          if (!mountedRef.current || controller.signal.aborted) return;
          const params = new URLSearchParams({ limit: "50", folder_id: folder.id });
          if (cursor) params.set("cursor", cursor);
          const page = await api<DocumentPage>(
            `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents?${params.toString()}`,
            { signal: controller.signal },
          );
          if (!mountedRef.current || controller.signal.aborted) return;
          for (const item of page.items) {
            files.set(item.document.id, item.document.filename);
          }
          cursor = page.hasMore ? page.nextCursor : "";
        } while (cursor);
      }
      for (const [documentId, filename] of files) {
        if (!mountedRef.current || controller.signal.aborted) return;
        await downloadDocument(documentId, filename, controller.signal);
        downloaded += 1;
        if (!mountedRef.current || controller.signal.aborted) return;
        // Browsers rate-limit bursts of programmatic downloads.
        await new Promise<void>((resolve) => {
          const timer = window.setTimeout(() => {
            controller.signal.removeEventListener("abort", onAbort);
            resolve();
          }, 250);
          const onAbort = () => {
            window.clearTimeout(timer);
            resolve();
          };
          controller.signal.addEventListener("abort", onAbort, { once: true });
        });
      }
      if (!mountedRef.current || controller.signal.aborted) return;
      message.success(t("folder.downloadDone", { count: downloaded }));
    } catch (cause) {
      if (!mountedRef.current || controller.signal.aborted) return;
      message.error(cause instanceof Error ? cause.message : t("folder.downloadFailed"));
    } finally {
      if (downloadAbortRef.current === controller) {
        downloadAbortRef.current = null;
        if (mountedRef.current) {
          setBatchBusy((current) => (current === "download" ? "" : current));
        }
      }
    }
  }

  function batchRemoveFolders(selectedFolders: Folder[]) {
    modal.confirm({
      title: t("folder.batchDeleteTitle", { count: selectedFolders.length }),
      content: t("folder.batchDeleteConfirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        let failed = 0;
        for (const folder of selectedFolders) {
          try {
            await api(`/folders/${encodeURIComponent(folder.id)}?recursive=true`, { method: "DELETE" });
          } catch {
            failed += 1;
          }
        }
        if (failed > 0) {
          message.warning(t("folder.batchDeletePartial", { failed }));
        } else {
          message.success(t("folder.batchDeleteDone"));
        }
        if (selectedFolders.some((folder) => folder.id === folderKey)) setFolderKey(FOLDER_ALL);
        await refresh();
      },
    });
  }

  async function saveFolder() {
    if (!folderDialog || folderSaving) return;
    const trimmedName = folderName.trim();
    if (folderDialog.mode === "rename" && !trimmedName) return;
    setFolderSaving(true);
    try {
      if (folderDialog.mode === "rename") {
        const body = folderParent !== (folderDialog.folder.parentId ?? "")
          ? { name: trimmedName, parentId: folderParent }
          : { name: trimmedName };
        await api(`/folders/${encodeURIComponent(folderDialog.folder.id)}`, jsonInit(body, "PATCH"));
      } else {
        await api(`/folders/${encodeURIComponent(folderDialog.folder.id)}`, jsonInit({ parentId: folderParent }, "PATCH"));
      }
      message.success(t("folder.updateSuccess"));
      setFolderDialog(undefined);
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("folder.saveFailed"));
    } finally {
      setFolderSaving(false);
    }
  }

  function removeFolder(folder: Folder) {
    modal.confirm({
      title: t("folder.deleteTitle", { name: folder.name }),
      content: t("folder.deleteConfirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        try {
          await api(`/folders/${encodeURIComponent(folder.id)}`, { method: "DELETE" });
          if (folderKey === folder.id) setFolderKey(FOLDER_ALL);
          message.success(t("folder.deleteSuccess"));
          await refresh();
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("folder.deleteFailed"));
        }
      },
    });
  }

  async function createTag() {
    if (!tagName.trim() || tagBusy) return;
    setTagBusy("create");
    try {
      await api(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/tags`, jsonInit({ name: tagName }));
      setTagName("");
      message.success(t("tag.createSuccess"));
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("tag.saveFailed"));
    } finally {
      setTagBusy("");
    }
  }

  async function renameTag() {
    if (!editingTag || tagBusy) return;
    setTagBusy("rename");
    try {
      await api(`/tags/${encodeURIComponent(editingTag.id)}`, jsonInit({ name: editingTag.name }, "PATCH"));
      setEditingTag(undefined);
      message.success(t("tag.updateSuccess"));
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("tag.saveFailed"));
    } finally {
      setTagBusy("");
    }
  }

  function removeTag(tag: { id: string; name: string }) {
    modal.confirm({
      title: t("tag.deleteTitle", { name: tag.name }),
      content: t("tag.deleteConfirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        try {
          await api(`/tags/${encodeURIComponent(tag.id)}`, { method: "DELETE" });
          setTagFilter((current) => current.filter((id) => id !== tag.id));
          message.success(t("tag.deleteSuccess"));
          await refresh();
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("tag.deleteFailed"));
        }
      },
    });
  }

  function upload(event: ChangeEvent<HTMLInputElement>) {
    const files = Array.from(event.target.files ?? []);
    event.target.value = "";
    if (files.length > 0) uploadQueue.enqueue(files);
  }

  function uploadFaq(event: ChangeEvent<HTMLInputElement>) {
    const files = Array.from(event.target.files ?? []);
    event.target.value = "";
    if (files.length > 0) uploadQueue.enqueue(files, { tagNames: [FAQ_TAG_NAME] });
  }

  const faqMenuItems: MenuProps["items"] = [
    {
      key: "upload-faq",
      icon: <UploadOutlined />,
      label: t("knowledgeBase.importFaqFiles"),
      disabled: !canWriteCurrent,
      onClick: () => faqUploadRef.current?.click(),
    },
    { type: "divider" },
    {
      key: "template-csv",
      icon: <DownloadOutlined />,
      label: t("knowledgeBase.downloadFaqCsvTemplate"),
      onClick: () => triggerTextDownload("faq-template.csv", FAQ_CSV_TEMPLATE, "text/csv;charset=utf-8"),
    },
    {
      key: "template-md",
      icon: <DownloadOutlined />,
      label: t("knowledgeBase.downloadFaqMdTemplate"),
      onClick: () => triggerTextDownload("faq-template.md", FAQ_MARKDOWN_TEMPLATE, "text/markdown;charset=utf-8"),
    },
  ];

  async function replace(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0];
    event.target.value = "";
    const documentId = replaceTarget.current;
    replaceTarget.current = "";
    if (!file || !documentId) return;
    const previous = items.find((item) => item.document.id === documentId);
    setReplacing(documentId);
    try {
      const result = await uploadDocument(knowledgeBaseId, file, documentId);
      if (previous && result.version.id === previous.document.latestVersionId) {
        message.info(t("document.replaceUnchanged", { name: file.name }));
      } else {
        message.success(t("document.replaceStarted", { name: file.name }));
      }
      await refresh();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("document.replaceFailed"));
    } finally {
      setReplacing("");
    }
  }

  function startReplace(documentId: string) {
    replaceTarget.current = documentId;
    replaceRef.current?.click();
  }

  function remove(item: DocumentSummary) {
    modal.confirm({
      title: t("document.deleteTitle", { name: item.document.filename }),
      content: t("document.deleteConfirm"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        try {
          await api(`/documents/${encodeURIComponent(item.document.id)}`, { method: "DELETE" });
          setSelected((current) => current.filter((id) => id !== item.document.id));
          message.success(t("document.deleted", { name: item.document.filename }));
          await refresh();
          await queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBase(knowledgeBaseId) });
        } catch (cause) {
          message.error(cause instanceof Error ? cause.message : t("document.deleteFailed"));
        }
      },
    });
  }

  const columns: TableColumnsType<DocumentSummary> = [
    {
      title: t("document.name"),
      key: "name",
      render: (_, item) => (
        <div className="doc-name">
          <span data-testid="document-name" data-document-id={item.document.id}>
            <Typography.Link onClick={() => navigate(`/documents/${encodeURIComponent(item.document.id)}?from=${encodeURIComponent(knowledgeBaseId)}`)}>
              {item.document.filename}
            </Typography.Link>
          </span>
          <span className="doc-submeta tabular-nums">{`v${item.version.version} · ${formatSize(item.version.sizeBytes)}`}</span>
        </div>
      ),
    },
    { title: t("document.status"), key: "status", width: 96, render: (_, item) => <DocumentStatusBadge status={item.version.status} /> },
    {
      title: t("document.tags"),
      key: "tags",
      width: 92,
      render: (_, item) => item.tags.length === 0
        ? <Typography.Text type="secondary">-</Typography.Text>
        : (
          <Space size={4} wrap>
            {item.tags.slice(0, 2).map((tag) => <Tag key={tag.id} color="blue">{tag.name}</Tag>)}
            {item.tags.length > 2 && (
              <Tooltip title={item.tags.slice(2).map((tag) => tag.name).join(", ")}>
                <Tag>+{item.tags.length - 2}</Tag>
              </Tooltip>
            )}
          </Space>
        ),
    },
    { title: t("common.updatedAt"), key: "updated", width: 142, render: (_, item) => <span className="doc-time tabular-nums">{formatTime(item.document.updatedAt)}</span> },
    {
      title: t("common.actions"),
      key: "actions",
      width: 136,
      fixed: "right",
      render: (_, item) => (
        <Space size={2} className="table-actions">
          <Button className="table-action-btn" type="text" size="small" onClick={() => navigate(`/documents/${encodeURIComponent(item.document.id)}?from=${encodeURIComponent(knowledgeBaseId)}`)}>
            {t("knowledgeBase.details")}
          </Button>
          {canWriteInFolder(knowledgeBaseId, item.document.folderId ?? "") && (
            <Button className="table-action-btn" type="text" size="small" loading={replacing === item.document.id} onClick={() => startReplace(item.document.id)}>
              {t("knowledgeBase.replace")}
            </Button>
          )}
          {canDelete && (
            <Button className="table-action-btn" type="text" size="small" danger onClick={() => remove(item)}>
              {t("common.delete")}
            </Button>
          )}
        </Space>
      ),
    },
  ];

  return (
    <div className="tab-panel">
      <div className="kb-documents-layout">
        <FolderTree
          folders={folders}
          knowledgeBaseName={knowledgeBaseName}
          selectedKey={folderKey}
          canWrite={canWrite}
          canDelete={canDelete}
          folderRestricted={folderRestricted}
          canWriteFolder={(folder) => canWriteInFolder(knowledgeBaseId, folder.id)}
          canDeleteFolder={(folder) => canWriteInFolder(knowledgeBaseId, folder.parentId ?? "")}
          canManageACL={canManage}
          onManageACL={(folder) => setAclFolder(folder)}
          onSelect={(key) => { setFolderKey(key); setSelected([]); }}
          onCreate={createFolder}
          onRename={(folder) => openFolderDialog(folder, "rename")}
          onMove={(folder) => openFolderDialog(folder, "move")}
          onDelete={removeFolder}
          onDownload={(selection) => void downloadFolderDocuments(selection)}
          onBatchDelete={batchRemoveFolders}
        />
        <div className="kb-documents-main">
          <Flex justify="space-between" align="center" gap={12} wrap="wrap" className="tab-toolbar">
            <Space size={10}>
              <Typography.Text strong style={{ fontSize: "0.96rem" }}>{t("knowledgeBase.tabs.documents")}</Typography.Text>
              <span className="kb-count-pill">{visibleItems.length}</span>
              {processing && <Tag color="processing">{t("document.processingTag")}</Tag>}
            </Space>
            <Space wrap size={8}>
              <Input
                allowClear
                size="small"
                className="recessed-input"
                style={{ width: 200 }}
                prefix={<SearchOutlined />}
                placeholder={t("document.searchPlaceholder")}
                aria-label={t("document.searchPlaceholder")}
                value={filenameFilter}
                onChange={(event) => { setFilenameFilter(event.target.value); setSelected([]); }}
                data-testid="document-search-input"
              />
              <Select
                mode="multiple"
                allowClear
                size="small"
                className="tag-filter recessed-select"
                placeholder={t("tag.filter")}
                value={tagFilter}
                onChange={(values) => { setTagFilter(values); setSelected([]); }}
                options={tags.map((tag) => ({ value: tag.id, label: tag.name }))}
                data-testid="tag-filter"
              />
              {canWrite && !folderRestricted && (
                <Button size="small" shape="round" icon={<TagsOutlined />} onClick={() => setTagManagerOpen(true)}>{t("tag.manage")}</Button>
              )}
              <Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void refresh()}>{t("common.refresh")}</Button>
              {canWriteAnywhere && (
                <>
                  {canWriteCurrent ? (
                    <>
                      <Dropdown menu={{ items: faqMenuItems }} trigger={["click"]}>
                        <Button size="small" shape="round" icon={<QuestionCircleOutlined />} data-testid="import-faq-btn">
                          {t("knowledgeBase.importFaq")}
                        </Button>
                      </Dropdown>
                      <Button size="small" shape="round" type="primary" icon={<UploadOutlined />} onClick={() => uploadRef.current?.click()}>
                        {t("knowledgeBase.upload")}
                      </Button>
                    </>
                  ) : (
                    <Tooltip title={t("folder.selectWritableFolderToUpload")}>
                      <Button size="small" shape="round" type="primary" icon={<UploadOutlined />} disabled>
                        {t("knowledgeBase.upload")}
                      </Button>
                    </Tooltip>
                  )}
                  {uploadQueue.jobs.length > 0 && (
                    <Button size="small" shape="round" onClick={() => uploadQueue.setOpen(true)}>{t("upload.title")}</Button>
                  )}
                  <input ref={uploadRef} data-testid="document-upload-input" type="file" accept={accept} multiple hidden onChange={(event) => void upload(event)} />
                  <input ref={faqUploadRef} data-testid="faq-upload-input" type="file" accept={faqAccept} multiple hidden onChange={(event) => void uploadFaq(event)} />
                  <input ref={replaceRef} data-testid="document-replace-input" type="file" accept={accept} hidden onChange={(event) => void replace(event)} />
                </>
              )}
            </Space>
          </Flex>
          <Typography.Paragraph type="secondary" className="kb-upload-hint">{t("knowledgeBase.uploadHint")}</Typography.Paragraph>
          {selected.length > 0 && (
            <Flex align="center" gap={8} wrap className="batch-bar">
              <Typography.Text strong>{t("batch.selected", { count: selected.length })}</Typography.Text>
              {canWriteAnywhere && (
                <Button
                  size="small"
                  icon={<FolderOutlined />}
                  onClick={() => {
                    setMoveTarget(folderRestricted ? (writableIds[0] ?? "") : FOLDER_ROOT);
                    setMoveOpen(true);
                  }}
                >
                  {t("batch.move")}
                </Button>
              )}
              {canWriteAnywhere && <Button size="small" icon={<TagsOutlined />} onClick={() => { setTagSelection([]); setTagDialog("tag"); }}>{t("batch.tag")}</Button>}
              {canWriteAnywhere && <Button size="small" icon={<TagsOutlined />} onClick={() => { setTagSelection([]); setTagDialog("untag"); }}>{t("batch.untag")}</Button>}
              {canWriteAnywhere && <Button size="small" icon={<SyncOutlined />} loading={batchBusy === "reparse"} onClick={() => void runBatch("reparse")}>{t("batch.reparse")}</Button>}
              {canDelete && (
                <Button
                  size="small"
                  danger
                  icon={<DeleteOutlined />}
                  loading={batchBusy === "delete"}
                  onClick={() => modal.confirm({
                    title: t("batch.deleteTitle", { count: selected.length }),
                    content: t("batch.deleteConfirm"),
                    okText: t("common.delete"),
                    okButtonProps: { danger: true },
                    cancelText: t("common.cancel"),
                    onOk: () => runBatch("delete"),
                  })}
                >
                  {t("batch.delete")}
                </Button>
              )}
              <Button size="small" type="text" onClick={() => setSelected([])}>{t("common.cancel")}</Button>
            </Flex>
          )}
          {documents.isLoading && <LoadingBlock variant="list" />}
          {documents.error && <QueryFallback error={documents.error} retry={() => void refresh()} />}
          {!documents.isLoading && visibleItems.length === 0 && (
            filtered
              ? (
                <EmptyState
                  description={t("knowledgeBase.noMatchDocuments")}
                  action={() => { setFolderKey(FOLDER_ALL); setFilenameFilter(""); setTagFilter([]); setSelected([]); }}
                  actionLabel={t("knowledgeBase.clearFilters", { defaultValue: "清除筛选" })}
                />
              )
              : (
                <EmptyState
                  description={t("knowledgeBase.noDocuments")}
                  action={canWriteCurrent ? () => uploadRef.current?.click() : undefined}
                  actionLabel={canWriteCurrent ? t("knowledgeBase.upload") : undefined}
                />
              )
          )}
          {visibleItems.length > 0 && (
            <Table<DocumentSummary>
              rowKey={(item) => item.document.id}
              size="middle"
              columns={columns}
              dataSource={visibleItems}
              pagination={false}
              scroll={{ x: 640 }}
              tableLayout="fixed"
              rowSelection={(canWriteAnywhere || canDelete) ? {
                columnWidth: 36,
                selectedRowKeys: selected,
                onChange: (keys) => setSelected(keys.map(String)),
              } : undefined}
            />
          )}
          {documents.hasNextPage && (
            <Flex justify="center" className="load-more">
              <Button loading={documents.isFetchingNextPage} onClick={() => void documents.fetchNextPage()}>{t("knowledgeBase.loadMore")}</Button>
            </Flex>
          )}
        </div>
      </div>

      <UploadQueueModal queue={uploadQueue} />

      <Modal
        open={Boolean(folderDialog)}
        title={folderDialog?.mode === "rename" ? t("folder.rename") : t("folder.move")}
        confirmLoading={folderSaving}
        okButtonProps={{ disabled: folderSaving || (folderDialog?.mode === "rename" && !folderName.trim()) }}
        onCancel={() => {
          if (!folderSaving) setFolderDialog(undefined);
        }}
        onOk={() => void saveFolder()}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
      >
        {folderDialog?.mode !== "move" && (
          <Input
            value={folderName}
            onChange={(event) => setFolderName(event.target.value)}
            placeholder={t("folder.name")}
            className="modal-field"
          />
        )}
        <div className="modal-field">
          <Typography.Text type="secondary">{t("folder.parent")}</Typography.Text>
          <FolderTreeSelect
            folders={folders}
            knowledgeBaseName={knowledgeBaseName}
            value={folderParent || FOLDER_ROOT}
            disabledValues={Array.from(new Set([...disabledFolderIds, ...nonWritableFolderIds]))}
            disableRoot={folderRestricted}
            onChange={(value) => setFolderParent(value === FOLDER_ROOT ? "" : value)}
            placeholder={t("folder.parent")}
            ariaLabel={t("folder.parent")}
            style={{ width: "100%" }}
          />
        </div>
      </Modal>

      <Modal open={tagManagerOpen} title={t("tag.manage")} onCancel={() => setTagManagerOpen(false)} footer={null}>
        <Space.Compact style={{ width: "100%" }}>
          <Input
            value={tagName}
            onChange={(event) => setTagName(event.target.value)}
            placeholder={t("tag.name")}
            onPressEnter={(event) => {
              if (event.nativeEvent.isComposing || event.keyCode === 229) return;
              void createTag();
            }}
          />
          <Button type="primary" loading={tagBusy === "create"} disabled={tagBusy !== ""} onClick={() => void createTag()}>{t("tag.create")}</Button>
        </Space.Compact>
        <div className="tag-manager-list">
          {tags.length === 0 && <Typography.Text type="secondary">{t("tag.empty")}</Typography.Text>}
          {tags.map((tag) => (
            <Flex key={tag.id} justify="space-between" align="center" gap={8} className="tag-manager-row">
              {editingTag?.id === tag.id ? (
                <Space.Compact style={{ flex: 1 }}>
                  <Input value={editingTag.name} onChange={(event) => setEditingTag({ id: tag.id, name: event.target.value })} />
                  <Button loading={tagBusy === "rename"} disabled={tagBusy !== ""} onClick={() => void renameTag()}>{t("common.save")}</Button>
                </Space.Compact>
              ) : <Tag color="blue">{tag.name}</Tag>}
              <Space size={4}>
                <Button size="small" type="text" onClick={() => setEditingTag({ id: tag.id, name: tag.name })}>{t("tag.rename")}</Button>
                <Button size="small" type="text" danger onClick={() => removeTag(tag)}>{t("tag.delete")}</Button>
              </Space>
            </Flex>
          ))}
        </div>
      </Modal>

      <Modal
        open={moveOpen}
        title={t("batch.moveTitle")}
        onCancel={() => setMoveOpen(false)}
        okText={t("common.confirm")}
        cancelText={t("common.cancel")}
        onOk={() => {
          setMoveOpen(false);
          void runBatch("move", { folderId: moveTarget === FOLDER_ROOT ? "" : moveTarget });
        }}
      >
        <FolderTreeSelect
          folders={folders}
          knowledgeBaseName={knowledgeBaseName}
          value={moveTarget}
          disabledValues={nonWritableFolderIds}
          disableRoot={folderRestricted}
          onChange={setMoveTarget}
          placeholder={t("batch.moveTitle")}
          ariaLabel={t("batch.moveTitle")}
          style={{ width: "100%" }}
        />
      </Modal>

      <FolderACLModal
        folder={aclFolder}
        knowledgeBaseId={knowledgeBaseId}
        ownerId={ownerId}
        onClose={() => setAclFolder(undefined)}
      />

      <Modal
        open={Boolean(tagDialog)}
        title={tagDialog === "untag" ? t("batch.untagTitle") : t("batch.tagTitle")}
        onCancel={() => setTagDialog(undefined)}
        okText={t("common.confirm")}
        cancelText={t("common.cancel")}
        okButtonProps={{ disabled: tagSelection.length === 0 }}
        onOk={() => {
          const mode = tagDialog;
          setTagDialog(undefined);
          if (mode) void runBatch(mode, { tagIds: tagSelection });
        }}
      >
        <Select
          mode="multiple"
          style={{ width: "100%" }}
          value={tagSelection}
          onChange={setTagSelection}
          options={tags.map((tag) => ({ value: tag.id, label: tag.name }))}
          placeholder={t("tag.select")}
        />
      </Modal>
    </div>
  );
}
