import { Alert, App, AutoComplete, Button, Empty, Input, List, Modal, Popconfirm, Select, Space, Tag, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useDepartments, useFolderACL, useFolders, useIdentityGroups, useMembers, useTenantMembers } from "../../api/hooks";
import type { Folder, FolderACLEntry, InheritedFolderACLEntry } from "../../api/types";
import { FolderGrantOverlapNote, FolderGrantOverlapTag } from "../../components/FolderGrantOverlap";
import { QueryFallback } from "../../components/QueryFallback";
import { usePermissions } from "../../session";
import { roleLabel } from "../../utils/enums";
import { evaluateFolderGrantOverlap, formatFolderDisplayPath } from "../../utils/folderAcl";

const roles = ["viewer", "editor"] as const;
type PrincipalType = "user" | "department" | "group";

type Props = {
  folder?: Folder;
  knowledgeBaseId: string;
  ownerId?: string;
  onClose: () => void;
  onChanged?: () => void;
};

function principalDisplay(item: Pick<FolderACLEntry | InheritedFolderACLEntry, "principalType" | "principalId" | "principalName" | "userId">) {
  const type = (item.principalType || "user") as PrincipalType;
  const id = item.principalId || item.userId || "";
  const label = item.principalName ? `${item.principalName} (${id})` : id;
  return { type, id, label };
}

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
  const departments = useDepartments(open);
  const identityGroups = useIdentityGroups(open);

  const memberOptions = (tenantMembers.data ?? []).map((member) => ({
    value: member.userId,
    label: member.displayName ? `${member.userId} · ${member.displayName}` : member.userId,
  }));
  const departmentOptions = (departments.data ?? []).map((dept) => ({
    value: dept.id,
    label: `${"  ".repeat(Math.max(0, dept.depth - 1))}${dept.name} (${dept.memberCount})`,
  }));
  const groupOptions = (identityGroups.data ?? []).map((grp) => ({
    value: grp.id,
    label: `${grp.displayName} (${grp.memberCount})`,
  }));

  const [principalType, setPrincipalType] = useState<PrincipalType>("user");
  const [principalId, setPrincipalId] = useState("");
  const [role, setRole] = useState<(typeof roles)[number]>("viewer");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setPrincipalType("user");
    setPrincipalId("");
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
  const formOverlap = principalType === "user"
    ? evaluateFolderGrantOverlap(kbMemberList, principalId, role, ownerId)
    : { status: "none" as const, removableFromKb: false };

  function principalBadge(type: PrincipalType) {
    if (type === "department") return <Tag color="purple">{t("folder.aclPrincipalDepartment")}</Tag>;
    if (type === "group") return <Tag color="geekblue">{t("folder.aclPrincipalGroup")}</Tag>;
    return <Tag>{t("folder.aclPrincipalUser")}</Tag>;
  }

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
    if (!folder || !principalId.trim() || busy) return;
    setBusy(true);
    setError("");
    try {
      const payload = principalType === "user"
        ? { user_id: principalId.trim(), principal_type: "user", principal_id: principalId.trim(), role }
        : { principal_type: principalType, principal_id: principalId.trim(), role };
      await api(`/folders/${encodeURIComponent(folder.id)}/acl`, jsonInit(payload));
      setPrincipalId("");
      message.success(t("folder.aclGranted"));
      await invalidate();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("folder.aclGrantFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function revoke(type: PrincipalType, targetId: string) {
    if (!folder || busy) return;
    setBusy(true);
    setError("");
    try {
      const qs = type !== "user" ? `?principalType=${encodeURIComponent(type)}` : "";
      await api(`/folders/${encodeURIComponent(folder.id)}/acl/${encodeURIComponent(targetId)}${qs}`, { method: "DELETE" });
      message.success(t("folder.aclRemoved", { user: targetId }));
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
      width={620}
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
                const p = principalDisplay(item);
                const overlap = p.type === "user"
                  ? evaluateFolderGrantOverlap(kbMemberList, p.id, item.role, ownerId)
                  : { status: "none" as const, removableFromKb: false };
                return (
                  <List.Item key={`${item.sourceFolderId}:${p.type}:${p.id}`}>
                    <List.Item.Meta
                      title={(
                        <Space size={6} wrap>
                          {principalBadge(p.type)}
                          <span>{p.label}</span>
                          <FolderGrantOverlapTag overlap={overlap} />
                        </Space>
                      )}
                      description={(
                        <Space orientation="vertical" size={2}>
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
                const p = principalDisplay(entry);
                const overlap = p.type === "user"
                  ? evaluateFolderGrantOverlap(kbMemberList, p.id, entry.role, ownerId)
                  : { status: "none" as const, removableFromKb: false };
                return (
                  <List.Item
                    key={`${p.type}:${p.id}`}
                    actions={[
                      <Popconfirm
                        key="revoke"
                        title={t("folder.aclRemoveConfirm", { user: p.label })}
                        okText={t("common.confirm")}
                        cancelText={t("common.cancel")}
                        onConfirm={() => void revoke(p.type, p.id)}
                      >
                        <Button danger size="small" disabled={busy}>{t("members.remove")}</Button>
                      </Popconfirm>,
                    ]}
                  >
                    <List.Item.Meta
                      title={(
                        <Space size={6} wrap>
                          {principalBadge(p.type)}
                          <span>{p.label}</span>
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
              <span>{t("folder.aclPrincipalType")}</span>
              <Select<PrincipalType>
                value={principalType}
                onChange={(next) => {
                  setPrincipalType(next);
                  setPrincipalId("");
                }}
                style={{ minWidth: 160 }}
                options={[
                  { value: "user", label: t("folder.aclPrincipalUser") },
                  { value: "department", label: t("folder.aclPrincipalDepartment") },
                  { value: "group", label: t("folder.aclPrincipalGroup") },
                ]}
              />
            </label>
            {principalType === "user" && (
              <label className="field-label">
                <span>{t("members.userId")}</span>
                <AutoComplete
                  value={principalId}
                  options={memberOptions}
                  onChange={setPrincipalId}
                  filterOption={(input, option) =>
                    String(option?.value ?? "").toLowerCase().includes(input.toLowerCase()) ||
                    String(option?.label ?? "").toLowerCase().includes(input.toLowerCase())
                  }
                >
                  <Input placeholder="viewer-a" aria-label={t("members.userId")} />
                </AutoComplete>
              </label>
            )}
            {principalType === "department" && (
              <label className="field-label">
                <span>{t("folder.aclSelectDepartment")}</span>
                <Select
                  style={{ minWidth: 200 }}
                  placeholder={t("folder.aclSelectDepartment")}
                  value={principalId || undefined}
                  onChange={setPrincipalId}
                  options={departmentOptions}
                />
              </label>
            )}
            {principalType === "group" && (
              <label className="field-label">
                <span>{t("folder.aclSelectGroup")}</span>
                <Select
                  style={{ minWidth: 200 }}
                  placeholder={t("folder.aclSelectGroup")}
                  value={principalId || undefined}
                  onChange={setPrincipalId}
                  options={groupOptions}
                />
              </label>
            )}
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
            <Button type="primary" loading={busy} disabled={!principalId.trim()} onClick={() => void grant()}>
              {t("members.add")}
            </Button>
          </Space>
          {formOverlap.status === "redundant" && formOverlap.kbRole && (
            <Alert
              type="warning"
              showIcon
              title={t("folder.aclMemberOverlapWarning", {
                user: principalId.trim(),
                kbRole: roleLabel(t, formOverlap.kbRole),
                folderRole: roleLabel(t, role),
              })}
            />
          )}
          {formOverlap.status === "elevates_write" && (
            <Alert
              type="info"
              showIcon
              title={t("folder.aclElevatesWriteInfo", { user: principalId.trim() })}
            />
          )}
        </section>
      </div>
    </Modal>
  );
}
