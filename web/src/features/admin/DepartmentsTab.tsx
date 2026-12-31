import { DeleteOutlined, EditOutlined, PlusOutlined, TeamOutlined } from "@ant-design/icons";
import { App, Button, Card, Col, Empty, Flex, Input, Modal, Popconfirm, Row, Select, Space, Table, Tag, Tree, Typography, type TableColumnsType, type TreeDataNode } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState, type Key } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useDepartmentMembers, useDepartments, useTenantMembers } from "../../api/hooks";
import type { Department, DepartmentMember } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { roleLabel } from "../../utils/enums";

type Props = { active: boolean };

function buildDepartmentTree(items: Department[]): TreeDataNode[] {
  const byParent = new Map<string, Department[]>();
  for (const item of items) {
    const key = item.parentId ?? "";
    const list = byParent.get(key) ?? [];
    list.push(item);
    byParent.set(key, list);
  }
  const toNodes = (parentId: string): TreeDataNode[] =>
    (byParent.get(parentId) ?? []).map((dept) => ({
      key: dept.id,
      title: (
        <Space size={6} wrap>
          <span>{dept.name}</span>
          <Tag>{dept.memberCount}</Tag>
          {dept.externalGroupKey && <Tag color="geekblue">{dept.externalGroupKey}</Tag>}
        </Space>
      ),
      children: toNodes(dept.id),
    }));
  return toNodes("");
}

export function DepartmentsTab({ active }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();

  const departments = useDepartments(active);
  const tenantMembers = useTenantMembers(active);

  const [selectedId, setSelectedId] = useState<string>("");
  const deptList = departments.data ?? [];
  const selectedDept = useMemo(
    () => deptList.find((d) => d.id === selectedId) ?? deptList[0],
    [deptList, selectedId],
  );
  const members = useDepartmentMembers(selectedDept?.id, active && Boolean(selectedDept));

  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Department | undefined>(undefined);
  const [nameInput, setNameInput] = useState("");
  const [parentInput, setParentInput] = useState<string>("");
  const [extKeyInput, setExtKeyInput] = useState("");
  const [saving, setSaving] = useState(false);

  const [selectedUserIds, setSelectedUserIds] = useState<string[]>([]);
  const [addingMembers, setAddingMembers] = useState(false);
  const [expandedKeys, setExpandedKeys] = useState<Key[]>([]);
  const knownDeptIdsRef = useRef<Set<string>>(new Set());

  useEffect(() => {
    const newlyAdded: Key[] = [];
    for (const dept of deptList) {
      if (!knownDeptIdsRef.current.has(dept.id)) {
        knownDeptIdsRef.current.add(dept.id);
        newlyAdded.push(dept.id);
      }
    }
    if (newlyAdded.length > 0) {
      setExpandedKeys((prev) => [...prev, ...newlyAdded]);
    }
  }, [deptList]);

  const treeData = useMemo(() => buildDepartmentTree(deptList), [deptList]);

  async function invalidateAll() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: queryKeys.departments }),
      queryClient.invalidateQueries({ queryKey: queryKeys.identityGroups }),
      ...(selectedDept ? [queryClient.invalidateQueries({ queryKey: queryKeys.departmentMembers(selectedDept.id) })] : []),
    ]);
  }

  function openCreate(defaultParent?: string) {
    setEditing(undefined);
    setNameInput("");
    setParentInput(defaultParent ?? "");
    setExtKeyInput("");
    setModalOpen(true);
  }

  function openEdit(dept: Department) {
    setEditing(dept);
    setNameInput(dept.name);
    setParentInput(dept.parentId ?? "");
    setExtKeyInput(dept.externalGroupKey ?? "");
    setModalOpen(true);
  }

  async function saveDepartment() {
    if (!nameInput.trim() || saving) return;
    setSaving(true);
    try {
      if (editing) {
        await api(
          `/departments/${encodeURIComponent(editing.id)}`,
          jsonInit(
            {
              name: nameInput.trim(),
              parentId: parentInput || null,
              externalGroupKey: extKeyInput.trim(),
            },
            "PATCH",
          ),
        );
      } else {
        const created = await api<Department>(
          "/departments",
          jsonInit({
            name: nameInput.trim(),
            parentId: parentInput || undefined,
            externalGroupKey: extKeyInput.trim() || undefined,
          }),
        );
        setSelectedId(created.id);
      }
      setModalOpen(false);
      message.success(t("admin.departments.saved"));
      await invalidateAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("common.networkError"));
    } finally {
      setSaving(false);
    }
  }

  async function deleteDepartment(dept: Department) {
    try {
      await api(`/departments/${encodeURIComponent(dept.id)}`, { method: "DELETE" });
      if (selectedId === dept.id) setSelectedId("");
      message.success(t("admin.departments.deleted"));
      await invalidateAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("common.networkError"));
    }
  }

  async function addMembers() {
    if (!selectedDept || selectedUserIds.length === 0 || addingMembers) return;
    setAddingMembers(true);
    try {
      await api(
        `/departments/${encodeURIComponent(selectedDept.id)}/members`,
        jsonInit({ userIds: selectedUserIds }),
      );
      setSelectedUserIds([]);
      message.success(t("admin.departments.membersUpdated"));
      await invalidateAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("common.networkError"));
    } finally {
      setAddingMembers(false);
    }
  }

  async function removeMember(userId: string) {
    if (!selectedDept) return;
    try {
      await api(
        `/departments/${encodeURIComponent(selectedDept.id)}/members/${encodeURIComponent(userId)}`,
        { method: "DELETE" },
      );
      message.success(t("admin.departments.membersUpdated"));
      await invalidateAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("common.networkError"));
    }
  }

  const memberColumns: TableColumnsType<DepartmentMember> = [
    {
      title: t("admin.departments.colUser"),
      key: "user",
      render: (_, row) => (
        <div>
          <Typography.Text strong>{row.displayName || row.userId}</Typography.Text>
          <div><Typography.Text type="secondary"><code>{row.userId}</code>{row.email ? ` · ${row.email}` : ""}</Typography.Text></div>
        </div>
      ),
    },
    {
      title: t("admin.departments.colRole"),
      dataIndex: "tenantRole",
      key: "role",
      render: (r: string) => r ? <Tag>{roleLabel(t, r)}</Tag> : "-",
    },
    {
      title: t("admin.departments.colSource"),
      dataIndex: "source",
      key: "source",
      render: (s: string) => (
        <Tag color={s === "manual" ? "default" : "geekblue"}>
          {t(`admin.departments.memberSource.${s}`, { defaultValue: s })}
        </Tag>
      ),
    },
    {
      title: t("admin.departments.colAction"),
      key: "action",
      width: 110,
      render: (_, row) => (
        <Popconfirm
          title={t("admin.departments.removeMemberConfirm", { user: row.displayName || row.userId })}
          okText={t("common.confirm")}
          cancelText={t("common.cancel")}
          onConfirm={() => void removeMember(row.userId)}
        >
          <Button danger size="small">{t("members.remove")}</Button>
        </Popconfirm>
      ),
    },
  ];

  const parentOptions = useMemo(() => {
    const rawPath = editing?.path ?? "";
    const blockedPrefix = rawPath ? (rawPath.endsWith("/") ? rawPath : `${rawPath}/`) : "";
    return [
      { value: "", label: t("admin.departments.rootOption") },
      ...deptList
        .filter((d) => {
          if (!editing) return true;
          if (d.id === editing.id) return false;
          if (!blockedPrefix) return true;
          const candidatePath = d.path.endsWith("/") ? d.path : `${d.path}/`;
          return !candidatePath.startsWith(blockedPrefix);
        })
        .map((d) => ({ value: d.id, label: `${"  ".repeat(Math.max(0, d.depth - 1))}${d.name}` })),
    ];
  }, [deptList, editing, t]);

  const availableMemberOptions = useMemo(() => {
    const existing = new Set((members.data ?? []).map((m) => m.userId));
    return (tenantMembers.data ?? [])
      .filter((m) => !existing.has(m.userId))
      .map((m) => ({
        value: m.userId,
        label: m.displayName ? `${m.displayName} (${m.userId})` : m.userId,
      }));
  }, [tenantMembers.data, members.data]);

  return (
    <Row gutter={[16, 16]} data-testid="admin-tab-departments">
      <Col xs={24} lg={10}>
        <Card
          size="small"
          title={t("admin.departments.title")}
          extra={(
            <Button type="primary" size="small" icon={<PlusOutlined />} onClick={() => openCreate(selectedDept?.id)}>
              {t("admin.departments.create")}
            </Button>
          )}
        >
          <Typography.Paragraph type="secondary" style={{ marginBottom: 12 }}>
            {t("admin.departments.hint")}
          </Typography.Paragraph>
          {departments.isLoading && <LoadingBlock />}
          {departments.error && <QueryFallback error={departments.error} retry={() => void departments.refetch()} />}
          {!departments.isLoading && deptList.length === 0 ? (
            <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("admin.departments.empty")} />
          ) : (
            <Tree
              blockNode
              expandedKeys={expandedKeys}
              onExpand={(keys) => setExpandedKeys(keys)}
              treeData={treeData}
              selectedKeys={selectedDept ? [selectedDept.id] : []}
              onSelect={(keys) => {
                if (keys[0]) setSelectedId(String(keys[0]));
              }}
            />
          )}
        </Card>
      </Col>

      <Col xs={24} lg={14}>
        <Card
          size="small"
          title={selectedDept ? t("admin.departments.membersTitle", { name: selectedDept.name }) : t("admin.departments.membersEmptyTitle")}
          extra={selectedDept && (
            <Space size={8}>
              <Button size="small" icon={<EditOutlined />} onClick={() => openEdit(selectedDept)}>
                {t("admin.departments.edit")}
              </Button>
              <Popconfirm
                title={t("admin.departments.deleteConfirm", { name: selectedDept.name })}
                okText={t("common.confirm")}
                cancelText={t("common.cancel")}
                onConfirm={() => void deleteDepartment(selectedDept)}
              >
                <Button danger size="small" icon={<DeleteOutlined />}>
                  {t("admin.departments.delete")}
                </Button>
              </Popconfirm>
            </Space>
          )}
        >
          {!selectedDept ? (
            <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("admin.departments.selectHint")} />
          ) : (
            <Flex vertical gap={12}>
              <Flex gap={8} wrap="wrap" align="center">
                <Select
                  mode="multiple"
                  style={{ minWidth: 260, flex: 1 }}
                  placeholder={t("admin.departments.selectUsers")}
                  aria-label={t("admin.departments.selectUsers")}
                  value={selectedUserIds}
                  onChange={setSelectedUserIds}
                  options={availableMemberOptions}
                />
                <Button
                  type="primary"
                  icon={<TeamOutlined />}
                  loading={addingMembers}
                  disabled={selectedUserIds.length === 0}
                  onClick={() => void addMembers()}
                >
                  {t("admin.departments.addMembers")}
                </Button>
              </Flex>
              <Table<DepartmentMember>
                size="small"
                rowKey="userId"
                loading={members.isLoading}
                columns={memberColumns}
                dataSource={members.data ?? []}
                pagination={false}
              />
            </Flex>
          )}
        </Card>
      </Col>

      <Modal
        open={modalOpen}
        title={editing ? t("admin.departments.edit") : t("admin.departments.create")}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        onCancel={() => setModalOpen(false)}
        onOk={() => void saveDepartment()}
        okButtonProps={{ disabled: !nameInput.trim() }}
      >
        <Flex vertical gap={12}>
          <label className="field-label">
            <span>{t("admin.departments.name")}</span>
            <Input
              value={nameInput}
              onChange={(e) => setNameInput(e.target.value)}
              placeholder={t("admin.departments.namePlaceholder")}
            />
          </label>
          <label className="field-label">
            <span>{t("admin.departments.parent")}</span>
            <Select
              value={parentInput}
              onChange={setParentInput}
              options={parentOptions}
              style={{ width: "100%" }}
            />
          </label>
          <label className="field-label">
            <span>{t("admin.departments.externalGroupKey")}</span>
            <Input
              value={extKeyInput}
              onChange={(e) => setExtKeyInput(e.target.value)}
              placeholder={t("admin.departments.externalGroupPlaceholder")}
            />
          </label>
        </Flex>
      </Modal>
    </Row>
  );
}
