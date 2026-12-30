import { PlusOutlined, UserDeleteOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Flex, Input, Modal, Select, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useTenantMembers } from "../../api/hooks";
import type { TenantMember } from "../../api/types";
import { useApiMutation } from "../../api/useApiMutation";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { usePermissions } from "../../session";
import { roleLabel } from "../../utils/enums";
import { ScimTokensCard } from "./ScimTokensCard";

const tenantRoles = ["owner", "admin", "member", "viewer"] as const;

const memberInvalidateKeys = [
  queryKeys.tenantMembers,
  queryKeys.tenantOverview,
  ["audit"],
] as const;

export function TenantMembersTab({ active }: { active: boolean }) {
  const { t } = useTranslation();
  const { modal } = App.useApp();
  const { me } = usePermissions();
  const members = useTenantMembers(active);

  const [memberOpen, setMemberOpen] = useState(false);
  const [memberUserId, setMemberUserId] = useState("");
  const [memberRole, setMemberRole] = useState<(typeof tenantRoles)[number]>("viewer");
  const membersTable = useRemainingTableHeight({ active, minHeight: 220, deps: [members.data?.length] });

  const updateRoleMutation = useApiMutation<unknown, { member: TenantMember; role: string }>({
    mutationFn: ({ member, role }) => api(`/tenant/members/${encodeURIComponent(member.userId)}`, jsonInit({ role }, "PATCH")),
    successMessage: t("admin.members.updated"),
    errorMessage: t("admin.members.updateFailed"),
    invalidateKeys: (_data, { member }) => (
      member.userId === me.principal.subjectId
        ? [...memberInvalidateKeys, queryKeys.me]
        : memberInvalidateKeys
    ),
  });

  const removeMemberMutation = useApiMutation<unknown, TenantMember>({
    mutationFn: (member) => api(`/tenant/members/${encodeURIComponent(member.userId)}`, { method: "DELETE" }),
    successMessage: t("admin.members.removed"),
    errorMessage: t("admin.members.removeFailed"),
    invalidateKeys: memberInvalidateKeys,
  });

  const addMemberMutation = useApiMutation<unknown, { userId: string; role: (typeof tenantRoles)[number] }>({
    mutationFn: ({ userId, role }) => api("/tenant/members", jsonInit({ userId, role })),
    successMessage: t("admin.members.added"),
    errorMessage: t("admin.members.addFailed"),
    invalidateKeys: memberInvalidateKeys,
    onSuccess: () => {
      setMemberOpen(false);
      setMemberUserId("");
      setMemberRole("viewer");
    },
  });

  function isMemberBusy(userId: string): boolean {
    return (
      (updateRoleMutation.isPending && updateRoleMutation.variables?.member.userId === userId)
      || (removeMemberMutation.isPending && removeMemberMutation.variables?.userId === userId)
    );
  }

  function removeMember(member: TenantMember) {
    modal.confirm({
      title: t("admin.members.removeTitle", { user: member.displayName || member.email || member.userId }),
      content: t("admin.members.removeConfirm"),
      okText: t("admin.members.remove"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: () => removeMemberMutation.mutateAsync(member).then(() => undefined).catch(() => undefined),
    });
  }

  function addMember() {
    const userId = memberUserId.trim();
    if (!userId) return;
    addMemberMutation.mutate({ userId, role: memberRole });
  }

  const roleOptions = tenantRoles.map((role) => ({ value: role, label: roleLabel(t, role) }));

  const memberColumns: TableColumnsType<TenantMember> = [
    {
      title: t("admin.members.user"),
      key: "user",
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Space size={6} wrap>
            <Typography.Text strong>{row.displayName || row.email || row.userId}</Typography.Text>
            {row.userId === me.principal.subjectId && <Tag color="blue">{t("admin.members.self")}</Tag>}
          </Space>
          <Typography.Text type="secondary" className="mono-small">
            {row.email ? `${row.email} · ${row.userId}` : row.userId}
          </Typography.Text>
        </Flex>
      ),
    },
    {
      title: t("admin.members.role"),
      key: "role",
      width: 180,
      render: (_, row) => (
        <Select
          size="small"
          value={row.role}
          options={roleOptions}
          style={{ width: 120 }}
          disabled={isMemberBusy(row.userId)}
          onChange={(role) => updateRoleMutation.mutate({ member: row, role })}
          aria-label={t("admin.members.role")}
        />
      ),
    },
    {
      title: t("common.actions"),
      key: "actions",
      width: 120,
      render: (_, row) => (
        <Button
          size="small"
          danger
          type="link"
          icon={<UserDeleteOutlined />}
          disabled={row.userId === me.principal.subjectId}
          title={row.userId === me.principal.subjectId ? t("admin.members.cannotRemoveSelf") : undefined}
          loading={isMemberBusy(row.userId)}
          onClick={() => removeMember(row)}
        >
          {t("admin.members.remove")}
        </Button>
      ),
    },
  ];

  return (
    <div className="admin-stack">
      <Card
        title={t("admin.members.title")}
        extra={<Button size="small" shape="round" type="primary" icon={<PlusOutlined />} onClick={() => setMemberOpen(true)}>{t("admin.members.add")}</Button>}
      >
        <Typography.Paragraph type="secondary">{t("admin.members.description")}</Typography.Paragraph>
        {members.isLoading && <LoadingBlock />}
        {members.error && <QueryFallback error={members.error} retry={() => void members.refetch()} />}
        {members.data && members.data.length === 0 && <Alert type="info" showIcon title={t("admin.members.empty")} />}
        {members.data && members.data.length > 0 && (
          <div ref={membersTable.ref} className="capped-table capped-table-members">
            <Table<TenantMember>
              size="middle"
              rowKey="userId"
              columns={memberColumns}
              dataSource={members.data}
              pagination={false}
              scroll={{ x: 760, y: membersTable.maxHeight }}
            />
          </div>
        )}
      </Card>
      <ScimTokensCard active={active} />

      <Modal
        open={memberOpen}
        title={t("admin.members.addTitle")}
        okText={t("admin.members.add")}
        cancelText={t("common.cancel")}
        confirmLoading={addMemberMutation.isPending}
        onCancel={() => setMemberOpen(false)}
        onOk={addMember}
        okButtonProps={{ disabled: !memberUserId.trim() }}
      >
        <Flex vertical gap={16}>
          <label className="field-label">
            {t("admin.members.userId")}
            <Input value={memberUserId} onChange={(event) => setMemberUserId(event.target.value)} placeholder={t("admin.members.userIdPlaceholder")} />
          </label>
          <label className="field-label">
            {t("admin.members.role")}
            <Select value={memberRole} options={roleOptions} style={{ width: "100%" }} onChange={(role) => setMemberRole(role)} />
          </label>
        </Flex>
      </Modal>
    </div>
  );
}
