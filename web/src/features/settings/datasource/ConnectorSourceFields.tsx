import { Alert, Flex, Form, Input, InputNumber, Select, Switch, Typography } from "antd";
import { useTranslation } from "react-i18next";
import type { ConnectorTypeInfo } from "../../../api/types";
import { DMS_PRESETS, parsePluginConfigObject } from "./types";

type ConnectorSourceFieldsProps = {
  selectedType: string;
  selectedTypeInfo?: ConnectorTypeInfo;
  isExternalPlugin: boolean;
  suspiciousSecretKeys: string[];
};

export function ConnectorSourceFields({
  selectedType,
  selectedTypeInfo,
  isExternalPlugin,
  suspiciousSecretKeys,
}: ConnectorSourceFieldsProps) {
  const { t } = useTranslation();

  if (selectedType === "http_manifest") {
    return (
      <Form.Item name="manifestUrl" label={t("dataSource.manifestUrl")} rules={[{ required: true }]}>
        <Input placeholder="https://docs.example.com/manifest.json" />
      </Form.Item>
    );
  }

  if (selectedType === "s3") {
    return (
      <>
        <Flex gap={12}>
          <Form.Item name="s3Endpoint" label={t("dataSource.s3Endpoint")} rules={[{ required: true }]} style={{ flex: 2 }}>
            <Input placeholder="https://minio.internal:9000" />
          </Form.Item>
          <Form.Item name="s3Region" label={t("dataSource.s3Region")} style={{ flex: 1 }}>
            <Input placeholder="us-east-1" />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="s3Bucket" label={t("dataSource.s3Bucket")} rules={[{ required: true }]} style={{ flex: 1 }}>
            <Input placeholder="compliance-archive" />
          </Form.Item>
          <Form.Item name="s3Prefix" label={t("dataSource.s3Prefix")} style={{ flex: 1 }}>
            <Input placeholder="policies/2026/" />
          </Form.Item>
        </Flex>
        <Flex gap={24}>
          <Form.Item name="s3UseTls" label={t("dataSource.s3UseTls")} valuePropName="checked">
            <Switch />
          </Form.Item>
          <Form.Item name="s3ForcePathStyle" label={t("dataSource.s3ForcePathStyle")} valuePropName="checked">
            <Switch />
          </Form.Item>
          <Form.Item name="s3SkipUnsupportedFiles" label={t("dataSource.skipUnsupportedFiles")} valuePropName="checked">
            <Switch />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="s3IncludeExtensions" label={t("dataSource.includeExtensions")} style={{ flex: 1 }}>
            <Input placeholder=".pdf, .docx, .md, .txt" />
          </Form.Item>
          <Form.Item name="s3ExcludePrefixes" label={t("dataSource.excludePrefixes")} style={{ flex: 1 }}>
            <Input placeholder="tmp/, archive/old/" />
          </Form.Item>
        </Flex>
      </>
    );
  }

  if (selectedType === "enterprise_dms") {
    return (
      <>
        <Flex gap={12}>
          <Form.Item name="dmsPreset" label={t("dataSource.dmsPreset")} style={{ flex: 1 }}>
            <Select
              options={DMS_PRESETS.map((preset) => ({
                value: preset,
                label: t(`dataSource.dmsPresets.${preset}`),
              }))}
            />
          </Form.Item>
          <Form.Item name="dmsPaginationMode" label={t("dataSource.dmsPaginationMode")} style={{ flex: 1 }}>
            <Select
              options={[
                { value: "cursor", label: "Cursor" },
                { value: "page", label: "Page" },
                { value: "offset", label: "Offset" },
              ]}
            />
          </Form.Item>
          <Form.Item name="dmsSkipUnsupportedFiles" label={t("dataSource.skipUnsupportedFiles")} valuePropName="checked">
            <Switch />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="dmsBaseUrl" label={t("dataSource.dmsBaseUrl")} rules={[{ required: true }]} style={{ flex: 2 }}>
            <Input placeholder="https://oa.corp.internal" />
          </Form.Item>
          <Form.Item name="dmsListPath" label={t("dataSource.dmsListPath")} style={{ flex: 1 }}>
            <Input placeholder="/api/documents" />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="dmsPageSize" label={t("dataSource.dmsPageSize")} style={{ flex: 1 }}>
            <InputNumber min={1} max={200} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="dmsMaxPages" label={t("dataSource.dmsMaxPages")} style={{ flex: 1 }}>
            <InputNumber min={1} max={200} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="dmsDownloadUrlTemplate" label={t("dataSource.dmsDownloadTemplate")} style={{ flex: 2 }}>
            <Input placeholder="/api/documents/{id}/download" />
          </Form.Item>
        </Flex>
        <Typography.Text type="secondary" style={{ display: "block", marginBottom: 8, fontSize: 12 }}>
          {t("dataSource.dmsAclFieldsTitle")}
        </Typography.Text>
        <Flex gap={12}>
          <Form.Item name="dmsAclGroupsField" label={t("dataSource.dmsAclGroupsField")} style={{ flex: 1 }}>
            <Input placeholder="aclGroups" />
          </Form.Item>
          <Form.Item name="dmsAclDepartmentsField" label={t("dataSource.dmsAclDepartmentsField")} style={{ flex: 1 }}>
            <Input placeholder="aclDepartments" />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="dmsAclUsersField" label={t("dataSource.dmsAclUsersField")} style={{ flex: 1 }}>
            <Input placeholder="aclUsers" />
          </Form.Item>
          <Form.Item name="dmsAclPrincipalsField" label={t("dataSource.dmsAclPrincipalsField")} style={{ flex: 1 }}>
            <Input placeholder="aclPrincipals" />
          </Form.Item>
        </Flex>
      </>
    );
  }

  if (selectedType === "webdav") {
    return (
      <>
        <Flex gap={12}>
          <Form.Item name="webdavBaseUrl" label={t("dataSource.webdavBaseUrl")} rules={[{ required: true }]} style={{ flex: 2 }}>
            <Input placeholder="https://drive.corp.internal/remote.php/dav/files/bot" />
          </Form.Item>
          <Form.Item name="webdavRootPath" label={t("dataSource.webdavRootPath")} style={{ flex: 1 }}>
            <Input placeholder="/" />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="webdavMaxDepth" label={t("dataSource.webdavMaxDepth")} style={{ flex: 1 }}>
            <InputNumber min={1} max={32} style={{ width: "100%" }} />
          </Form.Item>
          <Form.Item name="webdavSkipUnsupportedFiles" label={t("dataSource.skipUnsupportedFiles")} valuePropName="checked" style={{ flex: 1 }}>
            <Switch />
          </Form.Item>
        </Flex>
        <Flex gap={12}>
          <Form.Item name="webdavIncludeExtensions" label={t("dataSource.includeExtensions")} style={{ flex: 1 }}>
            <Input placeholder=".pdf, .docx, .md, .txt" />
          </Form.Item>
          <Form.Item name="webdavExcludePrefixes" label={t("dataSource.excludePrefixes")} style={{ flex: 1 }}>
            <Input placeholder="Trash/, .cache/" />
          </Form.Item>
        </Flex>
      </>
    );
  }

  if (!isExternalPlugin) return null;

  return (
    <>
      {selectedTypeInfo?.description && (
        <Alert type="info" showIcon message={selectedTypeInfo.description} style={{ marginBottom: 12 }} />
      )}
      <Form.Item
        name="pluginConfigJson"
        label={t("dataSource.pluginConfig")}
        extra={t("dataSource.pluginConfigHint")}
        rules={[
          {
            validator: async (_, val?: string) => {
              if (!val || !val.trim()) return;
              try {
                parsePluginConfigObject(val);
              } catch {
                throw new Error(t("dataSource.pluginConfigInvalid"));
              }
            },
          },
        ]}
      >
        <Input.TextArea rows={3} placeholder='{"space": "compliance", "includeArchived": false}' />
      </Form.Item>
      {suspiciousSecretKeys.length > 0 && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 12 }}
          message={t("dataSource.pluginConfigSecretWarning", { keys: suspiciousSecretKeys.join(", ") })}
        />
      )}
    </>
  );
}
