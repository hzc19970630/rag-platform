import { App, Divider, Flex, Form, Input, InputNumber, Modal, Select, Switch } from "antd";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../../api/client";
import { useDepartments, useIdentityGroups, useTenantMembers } from "../../../api/hooks";
import type { Connector, ConnectorTypeInfo, Folder } from "../../../api/types";
import { FOLDER_ROOT } from "../../../components/FolderTree";
import { FolderTreeSelect } from "../../../components/FolderTreeSelect";
import { usePermissions } from "../../../session";
import { connectorTypeLabel } from "../../../utils/enums";
import { ACLMappingFields } from "./ACLMappingFields";
import { ConnectorSourceFields } from "./ConnectorSourceFields";
import {
  CREDENTIAL_ORDER,
  MAX_ITEMS_PER_RUN_LIMIT,
  buildConnectorPayload,
  defaultFormState,
  findSuspiciousSecretKeys,
  isExternalPluginType,
  type CredentialChoice,
  type FormState,
} from "./types";

type ConnectorFormModalProps = {
  open: boolean;
  knowledgeBaseId: string;
  knowledgeBaseName: string;
  folders: Folder[];
  connectorTypes: ConnectorTypeInfo[];
  typeInfoByKey: Map<string, ConnectorTypeInfo>;
  connector?: Connector;
  onClose: () => void;
  onSaved: () => Promise<void>;
};

export function ConnectorFormModal({
  open,
  knowledgeBaseId,
  knowledgeBaseName,
  folders,
  connectorTypes,
  typeInfoByKey,
  connector,
  onClose,
  onSaved,
}: ConnectorFormModalProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const { canAdmin } = usePermissions();
  const [form] = Form.useForm<FormState>();
  const [saving, setSaving] = useState(false);

  const selectedType = Form.useWatch("type", form) ?? "http_manifest";
  const credentialChoice = Form.useWatch("credentialChoice", form) ?? "none";
  const selectedACLMode = Form.useWatch("aclMode", form) ?? "knowledge_base";
  const pluginConfigJson = Form.useWatch("pluginConfigJson", form) ?? "";

  const departmentsQuery = useDepartments(open && selectedACLMode !== "knowledge_base");
  const identityGroupsQuery = useIdentityGroups(open && selectedACLMode !== "knowledge_base");
  const tenantMembersQuery = useTenantMembers(open && canAdmin && selectedACLMode !== "knowledge_base");

  const departmentOptions = useMemo(() => (
    (departmentsQuery.data ?? []).map((dept) => ({
      value: dept.id,
      label: `${"  ".repeat(Math.max(0, dept.depth - 1))}${dept.name} (${dept.memberCount})`,
    }))
  ), [departmentsQuery.data]);

  const groupOptions = useMemo(() => (
    (identityGroupsQuery.data ?? []).map((grp) => ({
      value: grp.id,
      label: `${grp.displayName} (${grp.memberCount})`,
    }))
  ), [identityGroupsQuery.data]);

  const memberOptions = useMemo(() => (
    (tenantMembersQuery.data ?? []).map((member) => ({
      value: member.userId,
      label: member.displayName ? `${member.userId} · ${member.displayName}` : member.userId,
    }))
  ), [tenantMembersQuery.data]);

  const selectedTypeInfo = typeInfoByKey.get(selectedType);
  const isExternalPlugin = isExternalPluginType(selectedType, selectedTypeInfo);
  const supportsSourceAcl = selectedTypeInfo?.supportsSourceAcl !== false;
  const suspiciousSecretKeys = useMemo(
    () => (isExternalPlugin ? findSuspiciousSecretKeys(pluginConfigJson) : []),
    [isExternalPlugin, pluginConfigJson],
  );

  useEffect(() => {
    if (open) {
      form.resetFields();
      form.setFieldsValue(defaultFormState(connector));
    }
  }, [open, connector, form]);

  const typeSelectOptions = useMemo(() => {
    const opts = connectorTypes.map((info) => ({
      value: info.type,
      label: info.builtin
        ? connectorTypeLabel(t, info.type)
        : `${info.displayName || info.type} (${t("dataSource.externalPluginBadge")})`,
    }));
    if (connector && !typeInfoByKey.has(connector.type)) {
      opts.push({
        value: connector.type,
        label: `${connector.type} (${t("dataSource.externalPluginBadge")})`,
      });
    }
    return opts;
  }, [connector, connectorTypes, typeInfoByKey, t]);

  const credentialOptions = useMemo(() => {
    const opts: Array<{ value: CredentialChoice; label: string }> = [];
    if (connector?.hasCredential) {
      opts.push({ value: "keep", label: t("dataSource.credentialTypes.keep") });
    }
    const supported = selectedTypeInfo?.supportedCredentialTypes;
    const allowedSet = supported && supported.length > 0
      ? new Set(supported)
      : new Set(selectedType === "s3" ? ["none", "s3_static"] : ["none", "bearer", "basic", "header"]);
    for (const choice of CREDENTIAL_ORDER) {
      if (allowedSet.has(choice)) {
        opts.push({ value: choice, label: t(`dataSource.credentialTypes.${choice}`) });
      }
    }
    if (opts.length === 0) {
      opts.push({ value: "none", label: t("dataSource.credentialTypes.none") });
    }
    return opts;
  }, [connector?.hasCredential, selectedType, selectedTypeInfo?.supportedCredentialTypes, t]);

  async function handleSubmit() {
    let values: FormState;
    try {
      values = await form.validateFields();
    } catch {
      return;
    }
    setSaving(true);
    try {
      if (connector) {
        const body = buildConnectorPayload(values, connector);
        await api(`/connectors/${encodeURIComponent(connector.id)}`, { method: "PATCH", body: JSON.stringify(body) });
      } else {
        const body = buildConnectorPayload(values);
        await api(`/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/connectors`, { method: "POST", body: JSON.stringify(body) });
      }
      message.success(t("dataSource.saveSuccess"));
      await onSaved();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("dataSource.saveFailed"));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Modal
      open={open}
      title={connector ? t("dataSource.editTitle") : t("dataSource.createTitle")}
      onCancel={onClose}
      onOk={() => void handleSubmit()}
      confirmLoading={saving}
      width={720}
      destroyOnHidden
    >
      <Form<FormState> form={form} layout="vertical" initialValues={defaultFormState(connector)}>
        <Flex gap={12}>
          <Form.Item
            name="name"
            label={t("dataSource.name")}
            rules={[{ required: true, message: t("dataSource.nameRequired") }]}
            style={{ flex: 2 }}
          >
            <Input placeholder={t("dataSource.namePlaceholder")} />
          </Form.Item>
          <Form.Item name="type" label={t("dataSource.type")} style={{ flex: 1 }}>
            <Select
              aria-label={t("dataSource.type")}
              disabled={Boolean(connector)}
              options={typeSelectOptions}
              onChange={(nextType: string) => {
                if (!connector) {
                  const nextInfo = typeInfoByKey.get(nextType);
                  const supported = nextInfo?.supportedCredentialTypes ?? [];
                  let nextCred: CredentialChoice = nextType === "s3" ? "s3_static" : "none";
                  if (supported.length > 0 && !supported.includes(nextCred)) {
                    nextCred = (supported[0] as CredentialChoice) || "none";
                  }
                  form.setFieldValue("credentialChoice", nextCred);
                  if (nextInfo?.supportsSourceAcl === false && form.getFieldValue("aclMode") === "source_item_acl") {
                    form.setFields([{ name: "aclMode", value: "knowledge_base", errors: [] }]);
                  }
                }
              }}
            />
          </Form.Item>
        </Flex>

        <ConnectorSourceFields
          selectedType={selectedType}
          selectedTypeInfo={selectedTypeInfo}
          isExternalPlugin={isExternalPlugin}
          suspiciousSecretKeys={suspiciousSecretKeys}
        />

        <Form.Item
          name="targetFolderId"
          label={t("dataSource.targetFolder")}
          extra={t("dataSource.targetFolderHint")}
          dependencies={["aclMode"]}
          rules={[
            {
              validator: async (_, val?: string) => {
                if (form.getFieldValue("aclMode") === "external_group_mapping" && (!val || val === FOLDER_ROOT)) {
                  throw new Error(t("dataSource.targetFolderRequiredForGroupAcl"));
                }
              },
            },
          ]}
        >
          <FolderTreeSelect
            folders={folders}
            knowledgeBaseName={knowledgeBaseName}
            ariaLabel={t("dataSource.targetFolder")}
            style={{ width: "100%" }}
          />
        </Form.Item>

        <Form.Item name="targetTagNames" label={t("dataSource.targetTags")} extra={t("dataSource.targetTagsHint")}>
          <Input placeholder="faq" aria-label={t("dataSource.targetTags")} />
        </Form.Item>

        <Flex gap={12}>
          <Form.Item name="syncIntervalSeconds" label={t("dataSource.interval")} style={{ flex: 1 }}>
            <InputNumber min={0} max={86400 * 7} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="requestsPerSecond" label={t("dataSource.rps")} style={{ flex: 1 }}>
            <InputNumber min={0.1} max={50} step={0.5} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="maxItemsPerRun" label={t("dataSource.maxItems")} style={{ flex: 1 }}>
            <InputNumber min={1} max={MAX_ITEMS_PER_RUN_LIMIT} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="enabled" label={t("dataSource.enabled")} valuePropName="checked">
            <Switch />
          </Form.Item>
        </Flex>

        <ACLMappingFields
          selectedACLMode={selectedACLMode}
          supportsSourceAcl={supportsSourceAcl}
          departmentOptions={departmentOptions}
          groupOptions={groupOptions}
          memberOptions={memberOptions}
        />

        <Divider titlePlacement="start" plain>{t("dataSource.credentialSection")}</Divider>
        <Form.Item name="credentialChoice" label={t("dataSource.credentialType")}>
          <Select options={credentialOptions} />
        </Form.Item>

        {credentialChoice === "bearer" && (
          <Form.Item name="credToken" label={t("dataSource.credToken")} rules={[{ required: true }]}>
            <Input.Password autoComplete="off" />
          </Form.Item>
        )}
        {credentialChoice === "basic" && (
          <Flex gap={12}>
            <Form.Item name="credUsername" label={t("dataSource.credUsername")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input autoComplete="off" />
            </Form.Item>
            <Form.Item name="credPassword" label={t("dataSource.credPassword")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </Flex>
        )}
        {credentialChoice === "header" && (
          <Flex gap={12}>
            <Form.Item name="credHeaderName" label={t("dataSource.credHeaderName")} rules={[{ required: true }]} style={{ flex: 1 }}>
              <Input placeholder="X-API-Key" autoComplete="off" />
            </Form.Item>
            <Form.Item name="credToken" label={t("dataSource.credToken")} rules={[{ required: true }]} style={{ flex: 2 }}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </Flex>
        )}
        {credentialChoice === "s3_static" && (
          <>
            <Flex gap={12}>
              <Form.Item name="credAccessKey" label={t("dataSource.credAccessKey")} rules={[{ required: true }]} style={{ flex: 1 }}>
                <Input autoComplete="off" />
              </Form.Item>
              <Form.Item name="credSecretKey" label={t("dataSource.credSecretKey")} rules={[{ required: true }]} style={{ flex: 1 }}>
                <Input.Password autoComplete="off" />
              </Form.Item>
            </Flex>
            <Form.Item name="credSessionToken" label={t("dataSource.credSessionToken")}>
              <Input.Password autoComplete="off" />
            </Form.Item>
          </>
        )}
      </Form>
    </Modal>
  );
}
