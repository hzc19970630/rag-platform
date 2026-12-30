import { ApiOutlined, CloudDownloadOutlined } from "@ant-design/icons";
import { Button, Card, Flex, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { MCP_TOOLS, type McpToolSpec } from "../../utils/enums";

export const mcpReleaseUrl = "https://github.com/hzc19970630/rag-platform/releases/latest";

export const mcpResources = [
  { uri: "rag://knowledge-bases/{kbId}", key: "knowledge_base" },
  { uri: "rag://knowledge-bases/{kbId}/documents/{docId}", key: "document" },
  { uri: "rag://documents/{docId}/content", key: "content" },
] as const;

export const mcpPrompts = [
  { name: "grounded_answer", args: "question, knowledgeBaseId?" },
  { name: "evidence_review", args: "question, answer, citations" },
] as const;

export const mcpTools = MCP_TOOLS;

export type McpTool = McpToolSpec;

export function McpCatalogCard() {
  const { t } = useTranslation();

  const toolColumns: TableColumnsType<McpTool> = [
    {
      title: t("mcp.toolNameColumn"),
      key: "name",
      width: 220,
      render: (_, row) => <Typography.Text className="mono-small">{row.name}</Typography.Text>,
    },
    {
      title: t("mcp.toolAccessColumn"),
      key: "access",
      width: 120,
      render: (_, row) => (
        <Tag color={row.access === "read" ? "green" : row.access === "write" ? "volcano" : "gold"}>
          {t(`mcp.access.${row.access}`)}
        </Tag>
      ),
    },
    {
      title: t("mcp.toolDescriptionColumn"),
      key: "description",
      render: (_, row) => t(`mcp.tools.${row.name}`),
    },
  ];

  return (
    <>
      <Card
        title={t("mcp.toolsTitle")}
        extra={<Tag icon={<ApiOutlined />}>{mcpTools.length + mcpResources.length + mcpPrompts.length}</Tag>}
      >
        <Flex vertical gap={16}>
          <div>
            <Typography.Paragraph type="secondary">{t("mcp.toolsOrder")}</Typography.Paragraph>
            <Table<McpTool>
              size="middle"
              rowKey="name"
              columns={toolColumns}
              dataSource={[...mcpTools]}
              pagination={false}
              scroll={{ x: true }}
            />
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.resourcesTitle")}</Typography.Title>
            <Table
              size="small"
              rowKey="uri"
              pagination={false}
              scroll={{ x: true }}
              dataSource={[...mcpResources]}
              columns={[
                {
                  title: t("mcp.uriColumn"),
                  dataIndex: "uri",
                  key: "uri",
                  width: 340,
                  render: (uri: string) => <Typography.Text className="mono-small">{uri}</Typography.Text>,
                },
                {
                  title: t("mcp.toolDescriptionColumn"),
                  key: "desc",
                  render: (_, row) => t(`mcp.resources.${row.key}`),
                },
              ]}
            />
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.promptsTitle")}</Typography.Title>
            <Table
              size="small"
              rowKey="name"
              pagination={false}
              scroll={{ x: true }}
              dataSource={[...mcpPrompts]}
              columns={[
                {
                  title: t("mcp.promptColumn"),
                  dataIndex: "name",
                  key: "name",
                  width: 220,
                  render: (name: string) => <Typography.Text className="mono-small">{name}</Typography.Text>,
                },
                {
                  title: t("mcp.toolDescriptionColumn"),
                  key: "desc",
                  render: (_, row) => t(`mcp.prompts.${row.name}`),
                },
              ]}
            />
          </div>
        </Flex>
      </Card>

      <Card title={t("mcp.buildTitle")}>
        <Flex vertical gap={16}>
          <div>
            <Typography.Title level={5}>{t("mcp.wrapperTitle")}</Typography.Title>
            <Typography.Paragraph type="secondary">{t("mcp.wrapperHint")}</Typography.Paragraph>
            <pre className="ops-report">{`${t("mcp.npxCommand")}\n${t("mcp.uvxCommand")}`}</pre>
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.buildBinary")}</Typography.Title>
            <pre className="ops-report">{t("mcp.buildCommand")}</pre>
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.releaseTitle")}</Typography.Title>
            <Typography.Paragraph>{t("mcp.releaseHint")}</Typography.Paragraph>
            <Button href={mcpReleaseUrl} target="_blank" rel="noreferrer" icon={<CloudDownloadOutlined />}>
              {t("mcp.releaseLink")}
            </Button>
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.dockerTitle")}</Typography.Title>
            <pre className="ops-report">{t("mcp.dockerCommand")}</pre>
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.crossCompile")}</Typography.Title>
            <pre className="ops-report">{t("mcp.crossCompileCommand")}</pre>
          </div>
          <div>
            <Typography.Title level={5}>{t("mcp.selfCheck")}</Typography.Title>
            <ol className="mcp-steps">
              <li>{t("mcp.selfCheckSteps.build")}</li>
              <li>{t("mcp.selfCheckSteps.configure")}</li>
              <li>{t("mcp.selfCheckSteps.call")}</li>
              <li>{t("mcp.selfCheckSteps.negative")}</li>
              <li>{t("mcp.selfCheckSteps.script")}</li>
            </ol>
          </div>
          <Space wrap>
            <Link to="/ops">{t("mcp.manageKeys")}</Link>
            <Typography.Text type="secondary">· {t("mcp.viewOpsConnections")} · {t("mcp.revokeNote")}</Typography.Text>
          </Space>
        </Flex>
      </Card>
    </>
  );
}
