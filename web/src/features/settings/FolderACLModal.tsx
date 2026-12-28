import { Alert, App, AutoComplete, Button, Empty, Input, List, Modal, Popconfirm, Select, Space, Tag, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useFolderACL, useFolders, useMembers, useTenantMembers } from "../../api/hooks";
import type { Folder } from "../../api/types";
import { FolderGrantOverlapNote, FolderGrantOverlapTag } from "../../components/FolderGrantOverlap";
import { QueryFallback } from "../../components/QueryFallback";
import { usePermissions } from "../../session";
import { roleLabel } from "../../utils/enums";
import { evaluateFolderGrantOverlap, formatFolderDisplayPath } from "../../utils/folderAcl";

const roles = ["viewer", "editor"] as const;

type Props = {
  folder?: Folder;
  knowledgeBaseId: string;
  ownerId?: string;
  onClose: () => void;
  onChanged?: () => void;
};

export function FolderACLModal({ folder, knowledgeBaseId, ownerId, onClose, onChanged }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const { canAdmin } = usePermissions();
  const queryClient = useQueryClient();
  const open = Boolean(folder);
  const acl = useFolderACL(folder?.id, open);
  const folders = useFolders(knowledgeBaseId, open);
  const kbMembers = useMembers(knowledgeBaseId, open);
  const tenantMembers = useTenantMembers(open && canAdmin);
  const memberOptions = (tenantMembers.data ?? []).map((member) => ({
    value: member.userId,
    label: member.displayName ? `${member.userId} · ${member.displayName}` : member.userId,
  }));
  const [userId, setUserId] = useState("");
  const [role, setRole] = useState<(typeof roles)[number]>("viewer");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setUserId("");
    setRole("viewer");
    setError("");
  }, [folder?.id]);

  const folderItems = folders.data ?? [];
  const kbMemberList = kbMembers.data ?? [];
  const currentDisplayPath = folder
    ? formatFolderDisplayPath(folderItems, {
        folderId: folder.id,
        folderName: folder.name,
        folderPath: folder.path,
      })
    : "";
  const formOverlap = evaluateFolderGrantOverlap(kbMemberList, userId, role, ownerId);

  async function invalidate() {
    if (!folder) return;
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.folderACL(folder.id) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.kbFolderACLs(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.projection(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.me }),
    ]);
    onChanged?.();
  }

  async function grant() {
    if (!folder || !userId.trim() || busy) return;
    setBusy(true);
    setError("");
    try {
      await api(`/folders/${folder.id}/acl`, jsonInit({ user_id: userId.trim(), role }));
      setUserId("");
      message.success(t("folder.aclGranted"));
      await invalidate();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("folder.aclGrantFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function revoke(targetUserId: string) {
    if (!folder || busy) return;
    setBusy(true);
    setError("");
    try {
      await api(`/folders/${folder.id}/acl/${encodeURIComponent(targetUserId)}`, { method: "DELETE" });
      message.success(t("folder.aclRemoved", { user: targetUserId }));
      await invalidate();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("folder.aclRemoveFailed"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open={open}
      title={folder ? t("folder.aclTitle", { name: folder.name }) : t("folder.manageAcl")}
      onCancel={onClose}
      footer={null}
      width={560}
      destroyOnHidden
    >
      <div className="settings-section">
        <Typography.Text type="secondary">{t("folder.aclHint")}</Typography.Text>
        {folder && (
          <div>
            <Tag>{currentDisplayPath}</Tag>
          </div>
        )}
        {error && <Alert type="error" showIcon title={error} />}
        {acl.error && <QueryFallback error={acl.error} retry={() => void acl.refetch()} />}

        {(acl.data?.inherited.length ?? 0) > 0 && (
          <section className="settings-block">
            <Typography.Text strong>{t("folder.aclInherited")}</Typography.Text>
            <List
              size="small"
              dataSource={acl.data?.inherited ?? []}
              renderItem={(item) => {
                const sourceDisplayPath = formatFolderDisplayPath(folderItems, {
                  folderId: item.sourceFolderId,
                  folderName: item.sourceFolderName,
                  folderPath: item.sourceFolderPath,
                });
                const overlap = evaluateFolderGrantOverlap(kbMemberList, item.userId, item.role, ownerId);
                return (
                  <List.Item key={`${item.sourceFolderId}:${item.userId}`}>
                    <List.Item.Meta
                      title={(
                        <Space size={6} wrap>
                          <span>{item.userId}</span>
                          <FolderGrantOverlapTag overlap={overlap} />
                        </Space>
                      )}
                      description={(
                        <Space direction="vertical" size={2}>
                          <span>{t("folder.aclFromParent", { path: sourceDisplayPath })}</span>
                          <FolderGrantOverlapNote overlap={overlap} />
                        </Space>
                      )}
                    />
                    <Tag color={item.role === "editor" ? "blue" : "default"}>
                      {roleLabel(t, item.role)}
                    </Tag>
                  </List.Item>
                );
              }}
            />
          </section>
        )}

        <section className="settings-block">
          <Typography.Text strong>{t("folder.aclDirect")}</Typography.Text>
          {!acl.isLoading && (acl.data?.items.length ?? 0) === 0 ? (
            <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("folder.aclDirectEmpty")} />
          ) : (
            <List
              size="small"
              loading={acl.isLoading}
              dataSource={acl.data?.items ?? []}
              renderItem={(entry) => {
                const overlap = evaluateFolderGrantOverlap(kbMemberList, entry.userId, entry.role, ownerId);
                return (
                  <List.Item
                    key={entry.userId}
                    actions={[
                      <Popconfirm
                        key="revoke"
                        title={t("folder.aclRemoveConfirm", { user: entry.userId })}
                        okText={t("common.confirm")}
                        cancelText={t("common.cancel")}
                        onConfirm={() => void revoke(entry.userId)}
                      >
                        <Button danger size="small" disabled={busy}>{t("members.remove")}</Button>
                      </Popconfirm>,
                    ]}
                  >
                    <List.Item.Meta
                      title={(
                        <Space size={6} wrap>
                          <span>{entry.userId}</span>
                          <FolderGrantOverlapTag overlap={overlap} />
                        </Space>
                      )}
                      description={overlap.status !== "none" ? <FolderGrantOverlapNote overlap={overlap} /> : undefined}
                    />
                    <Tag color={entry.role === "editor" ? "blue" : "default"}>
                      {roleLabel(t, entry.role)}
                    </Tag>
                  </List.Item>
                );
              }}
            />
          )}
        </section>

        <section className="settings-block">
          <Typography.Text strong>{t("folder.aclAdd")}</Typography.Text>
          <Space wrap align="end" className="inline-form">
            <label className="field-label">
              <span>{t("members.userId")}</span>
              <AutoComplete
                value={userId}
                options={memberOptions}
                onChange={setUserId}
                filterOption={(input, option) =>
                  String(option?.value ?? "").toLowerCase().includes(input.toLowerCase()) ||
                  String(option?.label ?? "").toLowerCase().includes(input.toLowerCase())
                }
              >
                <Input placeholder="viewer-a" aria-label={t("members.userId")} />
              </AutoComplete>
            </label>
            <label className="field-label">
              <span>{t("members.role")}</span>
              <Select
                value={role}
                onChange={setRole}
                options={roles.map((value) => ({
                  value,
                  label: roleLabel(t, value),
                }))}
              />
            </label>
            <Button type="primary" loading={busy} disabled={!userId.trim()} onClick={() => void grant()}>
              {t("members.add")}
            </Button>
          </Space>
          {formOverlap.status === "redundant" && formOverlap.kbRole && (
            <Alert
              type="warning"
              showIcon
              title={t("folder.aclMemberOverlapWarning", {
                user: userId.trim(),
                kbRole: roleLabel(t, formOverlap.kbRole),
                folderRole: roleLabel(t, role),
              })}
            />
          )}
          {formOverlap.status === "elevates_write" && (
            <Alert
              type="info"
              showIcon
              title={t("folder.aclMemberElevatesWriteInfo", { user: userId.trim() })}
            />
          )}
        </section>
      </div>
    </Modal>
  );
}
