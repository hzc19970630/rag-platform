import { ReloadOutlined } from "@ant-design/icons";
import { Alert, Button, Card, Descriptions, Flex, Space, Tag, Typography } from "antd";
import { useTranslation } from "react-i18next";
import { useOpsQuality } from "../../api/hooks";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";

export function OpsQualityTab() {
  const { t } = useTranslation();
  const quality = useOpsQuality();
  if (quality.isLoading) return <LoadingBlock />;
  if (quality.error) return <QueryFallback error={quality.error} retry={() => void quality.refetch()} />;
  const data = quality.data;
  if (!data) return null;
  const statusColor = data.qualityStatus === "regressed" ? "red" : data.qualityStatus === "passed" ? "green" : "default";
  const statusLabelText = data.qualityStatus === "regressed"
    ? t("ops.qualityRegressed")
    : data.qualityStatus === "passed" ? t("ops.qualityPassed") : t("ops.qualityNoEval");
  return (
    <Card
      data-testid="ops-quality"
      title={t("ops.quality")}
      extra={<Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void quality.refetch()}>{t("common.refresh")}</Button>}
    >
      <Flex vertical gap={16}>
        <Space size={8} wrap>
          <Tag data-testid="ops-quality-status" color={statusColor}>{statusLabelText}</Tag>
          <Typography.Text type="secondary">{t("ops.qualityHint")}</Typography.Text>
        </Space>
        <Descriptions size="small" column={4}>
          <Descriptions.Item label={t("ops.qualityHelpful")}><span data-testid="ops-quality-helpful">{data.helpful}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityUnhelpful")}><span data-testid="ops-quality-unhelpful">{data.unhelpful}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityClicks")}><span data-testid="ops-quality-clicks">{data.citationClicks}</span></Descriptions.Item>
          <Descriptions.Item label={t("ops.qualityRate")}>{`${Math.round(data.helpfulRate * 100)}%`}</Descriptions.Item>
        </Descriptions>
        {data.latestEval ? (
          <Descriptions size="small" column={3} title={t("ops.qualityLatestEval")}>
            <Descriptions.Item label="documentHitRate">{data.latestEval.metrics?.documentHitRate ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="recallAtK">{data.latestEval.metrics?.recallAtK ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="groundedness">{data.latestEval.metrics?.groundedness ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="citationAccuracy">{data.latestEval.metrics?.citationAccuracy ?? "-"}</Descriptions.Item>
            <Descriptions.Item label="refusalRate">{data.latestEval.metrics?.refusalRate ?? "-"}</Descriptions.Item>
            <Descriptions.Item label={t("ops.qualityEvalStatus")}>{data.latestEval.status}</Descriptions.Item>
          </Descriptions>
        ) : (
          <Alert type="info" showIcon title={t("ops.qualityNoEvalHint")} />
        )}
        {data.topUnhelpful.length > 0 && (
          <div>
            <Typography.Text strong>{t("ops.qualityTopUnhelpful")}</Typography.Text>
            <ul>
              {data.topUnhelpful.map((item) => (
                <li key={item.chunkId}><Typography.Text code>{item.chunkId}</Typography.Text> · {item.count}</li>
              ))}
            </ul>
          </div>
        )}
      </Flex>
    </Card>
  );
}
