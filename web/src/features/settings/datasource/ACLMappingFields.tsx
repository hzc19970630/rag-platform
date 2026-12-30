import { Alert, AutoComplete, Button, Divider, Flex, Form, Input, Select, Switch, Tag, Tooltip } from "antd";
import { useTranslation } from "react-i18next";
import type { SourceACLPrincipal } from "../../../api/types";
import { ACL_MODE_VALUES, aclModeLabel, roleLabel } from "../../../utils/enums";
import { parseCSVList, type ACLMode, type FormState, type PrincipalOption, type PrincipalType } from "./types";

type ACLMappingFieldsProps = {
  selectedACLMode: ACLMode;
  supportsSourceAcl: boolean;
  departmentOptions: PrincipalOption[];
  groupOptions: PrincipalOption[];
  memberOptions: PrincipalOption[];
};

// Keeps non-editable structured values (e.g. pathRules[].principals) registered
// inside Ant Design Form so validateFields() round-trips them cleanly on save.
function PreservedField(_props: { value?: unknown; onChange?: (value: unknown) => void }) {
  return null;
}

export function ACLMappingFields({
  selectedACLMode,
  supportsSourceAcl,
  departmentOptions,
  groupOptions,
  memberOptions,
}: ACLMappingFieldsProps) {
  const { t } = useTranslation();

  const aclModeOptions = ACL_MODE_VALUES.map((mode) => {
    const disabled = mode === "source_item_acl" && !supportsSourceAcl;
    const text = aclModeLabel(t, mode);
    return {
      value: mode,
      disabled,
      label: disabled ? (
        <Tooltip title={t("dataSource.sourceAclUnsupportedHint")}>
          <span>{text}</span>
        </Tooltip>
      ) : text,
    };
  });

  return (
    <>
      <Divider titlePlacement="start" plain>{t("dataSource.aclSection")}</Divider>
      <Flex gap={12}>
        <Form.Item
          name="aclMode"
          label={t("dataSource.aclMode")}
          style={{ flex: 2 }}
          extra={!supportsSourceAcl ? t("dataSource.sourceAclUnsupportedHint") : undefined}
          rules={[
            {
              validator: async (_, val?: ACLMode) => {
                if (!supportsSourceAcl && val === "source_item_acl") {
                  throw new Error(t("dataSource.sourceAclUnsupportedHint"));
                }
              },
            },
          ]}
        >
          <Select aria-label={t("dataSource.aclMode")} options={aclModeOptions} />
        </Form.Item>
        {selectedACLMode === "external_group_mapping" && (
          <Form.Item name="aclDefaultRole" label={t("dataSource.aclDefaultRole")} style={{ flex: 1 }}>
            <Select
              aria-label={t("dataSource.aclDefaultRole")}
              options={[
                { value: "viewer", label: roleLabel(t, "viewer") },
                { value: "editor", label: roleLabel(t, "editor") },
              ]}
            />
          </Form.Item>
        )}
      </Flex>

      <Alert
        type={selectedACLMode === "source_item_acl" ? "warning" : "info"}
        showIcon
        style={{ marginBottom: 12 }}
        message={
          selectedACLMode === "source_item_acl"
            ? t("dataSource.aclModeHintItem")
            : selectedACLMode === "external_group_mapping"
              ? t("dataSource.aclModeHintGroup")
              : t("dataSource.aclModeHintKb")
        }
      />

      {selectedACLMode !== "knowledge_base" && (
        <>
          <Flex gap={20} wrap="wrap">
            <Form.Item name="aclAutoMatchExternalKeys" label={t("dataSource.aclAutoMatch")} valuePropName="checked">
              <Switch />
            </Form.Item>
            <Form.Item name="aclAllowEmailAutoMatch" label={t("dataSource.aclAllowEmail")} valuePropName="checked">
              <Switch />
            </Form.Item>
            <Form.Item name="aclFallbackToDefaultAcl" label={t("dataSource.aclFallbackDefault")} valuePropName="checked">
              <Switch />
            </Form.Item>
          </Flex>

          <Form.Item label={t("dataSource.aclRules")}>
            <Form.List name="aclRules">
              {(fields, { add, remove }) => (
                <Flex vertical gap={8}>
                  {fields.map((field) => (
                    <ACLRuleRow
                      key={field.key}
                      fieldName={field.name}
                      aclMode={selectedACLMode}
                      departmentOptions={departmentOptions}
                      groupOptions={groupOptions}
                      memberOptions={memberOptions}
                      onRemove={() => remove(field.name)}
                    />
                  ))}
                  <Button
                    size="small"
                    type="dashed"
                    onClick={() => add({ externalKey: "", principalType: "department", principalId: "", role: "viewer" })}
                  >
                    {t("dataSource.aclRulesAdd")}
                  </Button>
                </Flex>
              )}
            </Form.List>
          </Form.Item>

          <Form.Item label={t("dataSource.aclPathRules")}>
            <Form.List name="aclPathRules">
              {(fields, { add, remove }) => (
                <Flex vertical gap={8}>
                  {fields.map((field) => (
                    <PathACLRuleRow key={field.key} fieldName={field.name} onRemove={() => remove(field.name)} />
                  ))}
                  <Button
                    size="small"
                    type="dashed"
                    onClick={() => add({ pathPrefix: "", externalKeysCsv: "" })}
                  >
                    {t("dataSource.aclPathRulesAdd")}
                  </Button>
                </Flex>
              )}
            </Form.List>
          </Form.Item>
        </>
      )}
    </>
  );
}

type PathACLRuleRowProps = {
  fieldName: number;
  onRemove: () => void;
};

function PathACLRuleRow({ fieldName, onRemove }: PathACLRuleRowProps) {
  const { t } = useTranslation();
  const form = Form.useFormInstance<FormState>();
  const principals = (Form.useWatch(["aclPathRules", fieldName, "principals"], form) as SourceACLPrincipal[] | undefined) ?? [];

  return (
    <Flex gap={8} align="flex-start" wrap="wrap">
      <Form.Item
        name={[fieldName, "pathPrefix"]}
        style={{ flex: 1, minWidth: 140, marginBottom: 0 }}
        rules={[{ required: true, whitespace: true, message: t("dataSource.aclPathPrefixRequired") }]}
      >
        <Input
          placeholder={t("dataSource.aclPathPrefix")}
          aria-label={t("dataSource.aclPathPrefix")}
        />
      </Form.Item>
      <Form.Item
        name={[fieldName, "externalKeysCsv"]}
        style={{ flex: 2, minWidth: 180, marginBottom: 0 }}
        rules={[
          {
            validator: async (_, val?: string) => {
              const currentPrincipals = form.getFieldValue(["aclPathRules", fieldName, "principals"]) as SourceACLPrincipal[] | undefined;
              if (!parseCSVList(val) && !(currentPrincipals && currentPrincipals.length > 0)) {
                throw new Error(t("dataSource.aclPathKeysRequired"));
              }
            },
          },
        ]}
      >
        <Input
          placeholder={t("dataSource.aclPathExternalKeys")}
          aria-label={t("dataSource.aclPathExternalKeys")}
        />
      </Form.Item>
      <Form.Item name={[fieldName, "principals"]} noStyle>
        <PreservedField />
      </Form.Item>
      {principals.length > 0 && (
        <Tag color="geekblue" style={{ marginTop: 4 }}>
          {t("dataSource.aclPathPreservedPrincipals", { count: principals.length })}
        </Tag>
      )}
      <Button size="small" danger onClick={onRemove} style={{ marginTop: 4 }}>
        {t("dataSource.delete")}
      </Button>
    </Flex>
  );
}

type ACLRuleRowProps = {
  fieldName: number;
  aclMode: ACLMode;
  departmentOptions: PrincipalOption[];
  groupOptions: PrincipalOption[];
  memberOptions: PrincipalOption[];
  onRemove: () => void;
};

export function ACLRuleRow({
  fieldName,
  aclMode,
  departmentOptions,
  groupOptions,
  memberOptions,
  onRemove,
}: ACLRuleRowProps) {
  const { t } = useTranslation();
  const form = Form.useFormInstance<FormState>();
  const principalType = (Form.useWatch(["aclRules", fieldName, "principalType"], form) as PrincipalType | undefined) ?? "department";

  const principalOptions = principalType === "department"
    ? departmentOptions
    : principalType === "group"
      ? groupOptions
      : memberOptions;

  return (
    <Flex gap={8} align="flex-start" wrap="wrap">
      <Form.Item
        name={[fieldName, "externalKey"]}
        style={{ flex: 1.3, minWidth: 140, marginBottom: 0 }}
        rules={[{ required: true, whitespace: true, message: t("dataSource.aclRuleExternalKeyRequired") }]}
      >
        <Input
          placeholder={t("dataSource.aclExternalKey")}
          aria-label={t("dataSource.aclExternalKey")}
        />
      </Form.Item>
      <Form.Item name={[fieldName, "principalType"]} style={{ width: 116, marginBottom: 0 }}>
        <Select
          aria-label={t("folder.aclPrincipalType")}
          options={[
            { value: "department", label: t("folder.aclPrincipalDepartment") },
            { value: "group", label: t("folder.aclPrincipalGroup") },
            { value: "user", label: t("folder.aclPrincipalUser") },
          ]}
          onChange={() => form.setFieldValue(["aclRules", fieldName, "principalId"], "")}
        />
      </Form.Item>
      <Form.Item
        name={[fieldName, "principalId"]}
        style={{ flex: 1.5, minWidth: 150, marginBottom: 0 }}
        rules={[{ required: true, whitespace: true, message: t("dataSource.aclRulePrincipalRequired") }]}
      >
        {principalType === "user" || principalOptions.length === 0 ? (
          <AutoComplete
            options={principalOptions}
            placeholder={t("dataSource.aclPrincipalId")}
            aria-label={t("dataSource.aclPrincipalId")}
            filterOption={(inputValue, option) =>
              String(option?.label ?? "").toLowerCase().includes(inputValue.toLowerCase())
              || String(option?.value ?? "").toLowerCase().includes(inputValue.toLowerCase())
            }
          />
        ) : (
          <Select
            showSearch
            optionFilterProp="label"
            options={principalOptions}
            placeholder={t("dataSource.aclPrincipalId")}
            aria-label={t("dataSource.aclPrincipalId")}
          />
        )}
      </Form.Item>
      {aclMode === "external_group_mapping" && (
        <Form.Item name={[fieldName, "role"]} style={{ width: 96, marginBottom: 0 }}>
          <Select
            aria-label={t("members.role")}
            options={[
              { value: "viewer", label: roleLabel(t, "viewer") },
              { value: "editor", label: roleLabel(t, "editor") },
            ]}
          />
        </Form.Item>
      )}
      <Button size="small" danger onClick={onRemove} style={{ marginTop: 4 }}>
        {t("dataSource.delete")}
      </Button>
    </Flex>
  );
}
