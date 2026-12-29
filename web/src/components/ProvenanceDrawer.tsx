import { DownloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Descriptions, Drawer, Empty, Flex, Space, Switch, Tag, Typography } from "antd";
import { useQuery } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, apiBlob, triggerBlobDownload } from "../api/client";
import type { AnswerProvenance } from "../api/types";
import { LoadingBlock, QueryFallback } from "./QueryFallback";
import { formatTime } from "../utils/format";

type Props = {
  messageId?: string;
  onClose: () => void;
};

function driftTagColor(status?: string): string {
  switch (status) {
    case "unchanged":
      return "green";
    case "chunk_edited":
    case "new_version_published":
      return "orange";
    case "document_deleted":
    case "content_purged":
    case "purged":
      return "red";
    default:
      return "default";
  }
}

export function ProvenanceDrawer({ messageId, onClose }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const [includeText, setIncludeText] = useState(false);
  const [exporting, setExporting] = useState<"" | "jsonld" | "turtle">("");

  const query = useQuery({
    queryKey: ["provenance", "answer", messageId, includeText],
    queryFn: () =>
      api<AnswerProvenance>(
        `/provenance/answers/${encodeURIComponent(messageId ?? "")}?includeText=${includeText ? "true" : "false"}`,
      ),
    enabled: Boolean(messageId),
  });

  const data = query.data;

  // Build O(1) lookup maps so rendering citations and lineage is strictly O(N).
  const lookups = useMemo(() => {
    const docs = new Map((data?.documents ?? []).map((d) => [d.documentId, d]));
    const vers = new Map((data?.documentVersions ?? []).map((v) => [v.documentVersionId, v]));
    const chunks = new Map((data?.chunks ?? []).map((c) => [c.chunkId, c]));
    const runs = new Map((data?.pipelineRuns ?? []).map((r) => [r.documentVersionId, r]));
    const conns = new Map((data?.connectorSources ?? []).map((cs) => [cs.documentId, cs]));
    return { docs, vers, chunks, runs, conns };
  }, [data]);

  async function handleExport(format: "jsonld" | "turtle") {
    if (!messageId || exporting) return;
    setExporting(format);
    try {
      const ext = format === "jsonld" ? "jsonld" : "ttl";
      const downloaded = await apiBlob(
        `/provenance/answers/${encodeURIComponent(messageId)}/export?format=${format}&includeText=${includeText ? "true" : "false"}`,
      );
      triggerBlobDownload(downloaded.blob, downloaded.filename || `provenance-${messageId}.${ext}`);
      message.success(t("provenance.exportDone"));
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("provenance.exportFailed"));
    } finally {
      setExporting("");
    }
  }

  return (
    <Drawer
      open={Boolean(messageId)}
      onClose={onClose}
      title={t("provenance.drawerTitle")}
      size={680}
      extra={(
        <Space size={8}>
          <Space size={4}>
            <Typography.Text type="secondary">{t("provenance.includeText")}</Typography.Text>
            <Switch size="small" checked={includeText} onChange={setIncludeText} />
          </Space>
          <Button
            size="small"
            icon={<DownloadOutlined />}
            loading={exporting === "jsonld"}
            onClick={() => void handleExport("jsonld")}
          >
            JSON-LD
          </Button>
          <Button
            size="small"
            icon={<DownloadOutlined />}
            loading={exporting === "turtle"}
            onClick={() => void handleExport("turtle")}
          >
            Turtle
          </Button>
        </Space>
      )}
    >
      {query.isLoading && <LoadingBlock />}
      {query.error && <QueryFallback error={query.error} retry={() => void query.refetch()} />}
      {data && (
        <Flex vertical gap={16}>
          {data.drift?.hasDrift ? (
            <Alert type="warning" showIcon title={t("provenance.driftWarning")} />
          ) : (
            <Alert type="success" showIcon title={t("provenance.noDrift")} />
          )}

          <Card size="small" title={t("provenance.answerSummary")}>
            <Descriptions size="small" column={2}>
              <Descriptions.Item label="Message ID"><code>{data.answer?.messageId}</code></Descriptions.Item>
              <Descriptions.Item label={t("provenance.model")}>{data.generation?.model || "-"}</Descriptions.Item>
              <Descriptions.Item label={t("provenance.latency")}>{data.generation?.latencyMs ?? 0} ms</Descriptions.Item>
              <Descriptions.Item label={t("provenance.scopeVersion")}>
                <code>{data.answer?.authorizationScopeVersion || "-"}</code>
              </Descriptions.Item>
              <Descriptions.Item label={t("provenance.contentHash")} span={2}>
                <code>{data.answer?.contentSha256}</code>
              </Descriptions.Item>
            </Descriptions>
          </Card>

          <Card size="small" title={t("provenance.citationsTitle")}>
            {(data.citations ?? []).length === 0 ? (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("provenance.noCitations")} />
            ) : (
              <Flex vertical gap={12}>
                {(data.citations ?? []).map((cit) => {
                  const doc = lookups.docs.get(cit.documentId);
                  const ver = cit.documentVersionId ? lookups.vers.get(cit.documentVersionId) : undefined;
                  const chunk = cit.chunkId ? lookups.chunks.get(cit.chunkId) : undefined;
                  const run = cit.documentVersionId ? lookups.runs.get(cit.documentVersionId) : undefined;
                  const conn = lookups.conns.get(cit.documentId);
                  return (
                    <Card key={cit.citationId} size="small" type="inner">
                      <Flex vertical gap={6}>
                        <Space size={6} wrap>
                          <Tag>[{cit.citationIndex}]</Tag>
                          <Typography.Text strong>{doc?.filename || cit.documentId}</Typography.Text>
                          <Tag color={driftTagColor(cit.driftStatus)}>
                            {t(`provenance.drift.${cit.driftStatus}`, { defaultValue: cit.driftStatus })}
                          </Tag>
                          <Tag>
                            {t(`provenance.lifecycle.${cit.lifecycleStatus}`, { defaultValue: cit.lifecycleStatus })}
                          </Tag>
                        </Space>
                        <Typography.Text type="secondary">
                          {ver ? `v${ver.version} (${ver.contentHash?.slice(0, 12) ?? "-"})` : cit.documentVersionId || "-"}
                          {chunk ? ` · chunk rev ${chunk.citedRevision}/${chunk.currentRevision}` : ""}
                          {cit.tableAssetId ? ` · table ${cit.sheet} [${cit.rowStart}-${cit.rowEnd}]` : ""}
                          {run ? ` · pipeline ${run.status} (${(run.stages ?? []).map((s) => s.stage).join("→")})` : ""}
                          {conn ? ` · connector ${conn.connectorId}` : ""}
                        </Typography.Text>
                        {cit.quote && <Typography.Paragraph style={{ marginBottom: 0 }}>{cit.quote}</Typography.Paragraph>}
                      </Flex>
                    </Card>
                  );
                })}
              </Flex>
            )}
          </Card>

          {(data.auditAnchors ?? []).length > 0 && (
            <Card size="small" title={t("provenance.auditAnchorsTitle")}>
              <Flex vertical gap={6}>
                {(data.auditAnchors ?? []).slice(0, 10).map((anchor) => (
                  <Flex key={anchor.auditId} justify="space-between" wrap="wrap" gap={8}>
                    <Space size={6}>
                      <Tag>#{anchor.chainSeq ?? anchor.auditId}</Tag>
                      <span>{anchor.action}</span>
                      <code>{anchor.entryHash ? `${anchor.entryHash.slice(0, 16)}…` : "-"}</code>
                    </Space>
                    <Typography.Text type="secondary">{formatTime(anchor.createdAt)}</Typography.Text>
                  </Flex>
                ))}
              </Flex>
            </Card>
          )}
        </Flex>
      )}
    </Drawer>
  );
}
