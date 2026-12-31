import { App, Alert, AutoComplete, Button, Empty, Input, List, Popconfirm, Select, Space, Tag, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useFolders, useKnowledgeBaseFolderACLs, useMembers, useTenantMembers } from "../../api/hooks";
import type { KnowledgeBaseFolderACLItem } from "../../api/types";
import { FolderGrantOverlapNote, FolderGrantOverlapTag } from "../../components/FolderGrantOverlap";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { usePermissions } from "../../session";
import { roleLabel } from "../../utils/enums";
import { evaluateFolderGrantOverlap, formatFolderDisplayPath, resolveKbMemberRole } from "../../utils/folderAcl";

type Props = {
  knowledgeBaseId: string;
  ownerId: string;
  canManage: boolean;
  onChanged?: () => void;
};

const roles = ["viewer", "editor", "admin"];

export function MembersSettings({ knowledgeBaseId, ownerId, canManage, onChanged }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const { canAdmin } = usePermissions();
  const queryClient = useQueryClient();
  const members = useMembers(knowledgeBaseId, canManage);
  const folders = useFolders(knowledgeBaseId, canManage);
  const folderACLs = useKnowledgeBaseFolderACLs(knowledgeBaseId, canManage);
  const tenantMembers = useTenantMembers(canManage && canAdmin);
  const memberOptions = (tenantMembers.data ?? []).map((member) => ({
    value: member.userId,
    label: member.displayName ? `${member.userId} · ${member.displayName}` : member.userId,
  }));
  const [userId, setUserId] = useState("");
  const [role, setRole] = useState("viewer");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  if (!canManage) {
    return <Alert type="info" showIcon title={t("settings.membersHidden")} />;
  }
  if (members.isLoading) return <LoadingBlock />;
  if (members.error) return <QueryFallback error={members.error} retry={() => void members.refetch()} />;

  const kbMembers = members.data ?? [];
  const folderItems = folders.data ?? [];
  const trimmedUserId = userId.trim();
  const targetKbRole = resolveKbMemberRole(kbMembers, ownerId, trimmedUserId);
  const targetFolderGrantsCount = trimmedUserId
    ? (folderACLs.data ?? []).filter((item) => (item.entry.principalType || "user") === "user" && (item.entry.principalId || item.entry.userId) === trimmedUserId).length
    : 0;

  async function invalidateMembershipQueries() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.members(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.kbFolderACLs(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.configuration(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBase(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBases }),
      queryClient.invalidateQueries({ queryKey: queryKeys.projection(knowledgeBaseId) }),
      queryClient.invalidateQueries({ queryKey: queryKeys.me }),
    ]);
    onChanged?.();
  }

  async function grant() {
    if (!trimmedUserId || busy) return;
    setBusy(true);
    setError("");
    try {
      await api(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/members`, jsonInit({ user_id: trimmedUserId, role }));
      setUserId("");
      message.success(t("members.granted"));
      await invalidateMembershipQueries();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("members.grantFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function removeSpaceMember(targetUserId: string, successText: string) {
    setBusy(true);
    setError("");
    try {
      await api(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/members/${encodeURIComponent(targetUserId)}`, { method: "DELETE" });
      message.success(successText);
      await invalidateMembershipQueries();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("members.removeFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function removeFolderGrant(item: KnowledgeBaseFolderACLItem) {
    setBusy(true);
    setError("");
    const pType = item.entry.principalType || "user";
    const pId = item.entry.principalId || item.entry.userId || "";
    const qs = pType !== "user" ? `?principalType=${encodeURIComponent(pType)}` : "";
    try {
      await api(
        `/folders/${encodeURIComponent(item.entry.folderId)}/acl/${encodeURIComponent(pId)}${qs}`,
        { method: "DELETE" },
      );
      message.success(t("folder.aclRemoved", { user: item.entry.principalName || pId }));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.kbFolderACLs(knowledgeBaseId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.folderACL(item.entry.folderId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.projection(knowledgeBaseId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.me }),
      ]);
      onChanged?.();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("folder.aclRemoveFailed"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="settings-section">
      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("members.title")}</Typography.Title>
            <Typography.Text type="secondary">{t("settings.membersHint")}</Typography.Text>
          </div>
        </header>
        {error && <Alert type="error" showIcon title={error} className="settings-alert" />}
        {kbMembers.length === 0 && <Empty description={t("members.empty")} />}
        <List
          className="member-list"
          dataSource={kbMembers}
          renderItem={(member) => (
            <List.Item
              actions={[
                member.userId === ownerId ? (
                  <Typography.Text type="secondary" key="owner">{t("members.ownerHint")}</Typography.Text>
                ) : (
                  <Popconfirm
                    key="remove"
                    title={t("members.removeConfirm", { user: member.userId })}
                    okText={t("common.confirm")}
                    cancelText={t("common.cancel")}
                    onConfirm={() => void removeSpaceMember(member.userId, t("members.removed", { user: member.userId }))}
                  >
                    <Button danger size="small" disabled={busy}>{t("members.remove")}</Button>
                  </Popconfirm>
                ),
              ]}
            >
              <List.Item.Meta
                title={member.userId}
                description={member.userId === ownerId ? roleLabel(t, "owner") : undefined}
              />
              <Tag color={member.role === "admin" ? "green" : member.role === "editor" ? "blue" : "default"}>{roleLabel(t, member.role)}</Tag>
            </List.Item>
          )}
        />
      </section>

      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("members.add")}</Typography.Title>
            <Typography.Text type="secondary">{t("settings.membersAddHint")}</Typography.Text>
          </div>
        </header>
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
              options={roles.map((value) => ({ value, label: roleLabel(t, value) }))}
            />
          </label>
          <Button type="primary" onClick={() => void grant()} loading={busy} disabled={!trimmedUserId}>{t("members.add")}</Button>
        </Space>
        {!targetKbRole && targetFolderGrantsCount > 0 && (
          <Alert
            type="info"
            showIcon
            className="settings-alert"
            title={t("folder.aclUpgradeToKbInfo", { user: trimmedUserId, count: targetFolderGrantsCount })}
          />
        )}
      </section>

      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("folder.kbAclTitle")}</Typography.Title>
            <Typography.Text type="secondary">{t("folder.kbAclHint")}</Typography.Text>
          </div>
        </header>
        {folderACLs.data && folderACLs.data.length === 0 ? (
          <Empty description={t("folder.kbAclEmpty")} />
        ) : (
          <List
            className="member-list"
            loading={folderACLs.isLoading}
            dataSource={folderACLs.data ?? []}
            renderItem={(item) => {
              const displayPath = formatFolderDisplayPath(folderItems, {
                folderId: item.entry.folderId,
                folderName: item.folderName,
                folderPath: item.folderPath,
              });
              const pType = item.entry.principalType || "user";
              const pId = item.entry.principalId || item.entry.userId || "";
              const pLabel = item.entry.principalName ? `${item.entry.principalName} (${pId})` : pId;
              const overlap = pType === "user"
                ? evaluateFolderGrantOverlap(kbMembers, pId, item.entry.role, ownerId)
                : { status: "none" as const, removableFromKb: false };
              const actions = [];
              if (overlap.status === "redundant" && overlap.removableFromKb) {
                actions.push(
                  <Popconfirm
                    key="convert"
                    title={t("folder.aclConvertToFolderOnlyConfirm", { user: pId })}
                    okText={t("common.confirm")}
                    cancelText={t("common.cancel")}
                    onConfirm={() => void removeSpaceMember(pId, t("folder.aclConvertedToFolderOnly", { user: pId }))}
                  >
                    <Button size="small" disabled={busy}>{t("folder.aclConvertToFolderOnly")}</Button>
                  </Popconfirm>,
                );
              }
              actions.push(
                <Popconfirm
                  key="remove"
                  title={t("folder.aclRemoveConfirm", { user: pLabel })}
                  okText={t("common.confirm")}
                  cancelText={t("common.cancel")}
                  onConfirm={() => void removeFolderGrant(item)}
                >
                  <Button danger size="small" disabled={busy}>{t("members.remove")}</Button>
                </Popconfirm>,
              );
              return (
                <List.Item
                  key={`${item.entry.folderId}:${pType}:${pId}`}
                  actions={actions}
                >
                  <List.Item.Meta
                    title={(
                      <Space size={6} wrap>
                        {pType === "department" && <Tag color="purple">{t("folder.aclPrincipalDepartment")}</Tag>}
                        {pType === "group" && <Tag color="geekblue">{t("folder.aclPrincipalGroup")}</Tag>}
                        <span>{pLabel}</span>
                        <FolderGrantOverlapTag overlap={overlap} />
                      </Space>
                    )}
                    description={(
                      <Space orientation="vertical" size={2}>
                        <span>{displayPath}</span>
                        <FolderGrantOverlapNote overlap={overlap} />
                      </Space>
                    )}
                  />
                  <Tag color={item.entry.role === "editor" ? "blue" : "default"}>{roleLabel(t, item.entry.role)}</Tag>
                </List.Item>
              );
            }}
          />
        )}
      </section>
    </div>
  );
}
