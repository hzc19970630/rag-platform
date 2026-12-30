import { Alert, Descriptions, Flex, List, Modal, Space, Tag, Typography } from "antd";
import { useTranslation } from "react-i18next";
import { useConnectorPermissions } from "../../../api/hooks";
import type { Connector, ManagedFolderGrant } from "../../../api/types";
import { LoadingBlock, QueryFallback } from "../../../components/QueryFallback";
import { aclModeLabel, roleLabel } from "../../../utils/enums";
import { effectiveAclLabel, normalizeACLMode } from "./types";

type ConnectorPermissionsModalProps = {
  connector?: Connector;
  folderNameById: Map<string, string>;
  onClose: () => void;
};

export function ConnectorPermissionsModal({ connector, folderNameById, onClose }: ConnectorPermissionsModalProps) {
  const { t } = useTranslation();
  const open = Boolean(connector);
  const query = useConnectorPermissions(connector?.id, open);
  const data = query.data;
  const aclMode = normalizeACLMode(data?.aclMode ?? connector?.config?.aclMode);
  const unmappedKeys = data?.unmappedKeys ?? [];
  const managedGrants = (data?.managedFolderGrants ?? []) as ManagedFolderGrant[];
  const itemSummary = data?.itemAclSummary;

  function principalBadge(type?: string) {
    if (type === "department") return <Tag color="purple">{t("folder.aclPrincipalDepartment")}</Tag>;
    if (type === "group") return <Tag color="geekblue">{t("folder.aclPrincipalGroup")}</Tag>;
    return <Tag>{t("folder.aclPrincipalUser")}</Tag>;
  }

  return (
    <Modal
      open={open}
      title={connector ? t("dataSource.permissionsTitle", { name: connector.name }) : t("dataSource.permissions")}
      onCancel={onClose}
      footer={null}
      width={660}
      destroyOnHidden
    >
      {query.isLoading && <LoadingBlock />}
      {query.error && <QueryFallback error={query.error} retry={() => void query.refetch()} />}
      {data && (
        <Flex vertical gap={14}>
          <Descriptions size="small" column={2} bordered>
            <Descriptions.Item label={t("dataSource.aclMode")}>
              <Tag color={aclMode === "source_item_acl" ? "volcano" : aclMode === "external_group_mapping" ? "cyan" : "default"}>
                {aclModeLabel(t, aclMode)}
              </Tag>
            </Descriptions.Item>
            <Descriptions.Item label={t("dataSource.permissionsAclVersion")}>
              {data.aclVersion ?? 0}
            </Descriptions.Item>
            <Descriptions.Item label={t("dataSource.permissionsEffective")} span={2}>
              {effectiveAclLabel(t, data.effectiveAcl)}
            </Descriptions.Item>
            {data.targetFolderId && (
              <Descriptions.Item label={t("dataSource.targetFolder")} span={2}>
                {folderNameById.get(data.targetFolderId) || data.targetFolderId}
              </Descriptions.Item>
            )}
          </Descriptions>

          {unmappedKeys.length > 0 && (
            <Alert
              type="warning"
              showIcon
              message={t("dataSource.permissionsUnmappedKeysTitle")}
              description={
                <Flex vertical gap={8}>
                  <span>{t("dataSource.permissionsUnmappedKeysHint")}</span>
                  <Space wrap size={4}>
                    {unmappedKeys.map((key) => (
                      <Tag key={key} color="warning">{key}</Tag>
                    ))}
                  </Space>
                </Flex>
              }
            />
          )}

          {aclMode !== "knowledge_base" && unmappedKeys.length === 0 && (
            <Alert type="success" showIcon message={t("dataSource.permissionsNoUnmappedKeys")} />
          )}

          {(aclMode === "external_group_mapping" || managedGrants.length > 0) && (
            <div>
              <Typography.Text strong>{t("dataSource.permissionsManagedGrants")}</Typography.Text>
              {managedGrants.length === 0 ? (
                <div className="setting-help" style={{ marginTop: 6 }}>
                  {t("dataSource.permissionsNoManagedGrants")}
                </div>
              ) : (
                <List
                  size="small"
                  style={{ marginTop: 8 }}
                  bordered
                  dataSource={managedGrants}
                  renderItem={(grant) => (
                    <List.Item>
                      <Flex justify="space-between" align="center" style={{ width: "100%" }} gap={8} wrap="wrap">
                        <Space size={6} wrap>
                          {principalBadge(grant.principalType)}
                          <span>{grant.principalName ? `${grant.principalName} (${grant.principalId})` : grant.principalId}</span>
                          {grant.externalKey && <Tag>← {grant.externalKey}</Tag>}
                        </Space>
                        <Tag color="blue">{roleLabel(t, grant.role)}</Tag>
                      </Flex>
                    </List.Item>
                  )}
                />
              )}
            </div>
          )}

          {itemSummary && (
            <div>
              <Typography.Text strong>{t("dataSource.permissionsItemSummary")}</Typography.Text>
              <Descriptions size="small" column={2} bordered style={{ marginTop: 8 }}>
                <Descriptions.Item label={t("dataSource.permissionsEnforcedDocs")}>
                  {itemSummary.enforcedDocuments ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsTotalGrants")}>
                  {itemSummary.totalGrants ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsDistinctPrincipals")}>
                  {itemSummary.distinctPrincipals ?? 0}
                </Descriptions.Item>
                <Descriptions.Item label={t("dataSource.permissionsUnmappedDocs")}>
                  <Typography.Text type={(itemSummary.unmappedDocuments ?? 0) > 0 ? "warning" : undefined}>
                    {itemSummary.unmappedDocuments ?? 0}
                  </Typography.Text>
                </Descriptions.Item>
              </Descriptions>
            </div>
          )}
        </Flex>
      )}
    </Modal>
  );
}
