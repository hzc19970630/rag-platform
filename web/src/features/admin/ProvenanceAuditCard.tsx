import { DownloadOutlined, SearchOutlined } from "@ant-design/icons";
import { App, Button, Card, Divider, Empty, Flex, Input, Select, Space, Table, Tag, Typography, type TableColumnsType } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, apiBlob, triggerBlobDownload } from "../../api/client";
import { useKnowledgeBases } from "../../api/hooks";
import type { PointInTimeSnapshot, ProvenanceSnapshotDocument } from "../../api/types";
import { ProvenanceDrawer } from "../../components/ProvenanceDrawer";
import { formatTime } from "../../utils/format";

type Props = { active?: boolean };

export function ProvenanceAuditCard({ active = true }: Props) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const kbs = useKnowledgeBases(active);

  const [messageIdInput, setMessageIdInput] = useState("");
  const [inspectMessageId, setInspectMessageId] = useState<string | undefined>(undefined);

  const [kbId, setKbId] = useState<string>("");
  const [snapshotAt, setSnapshotAt] = useState<string>(() => new Date().toISOString());
  const [docIdFilter, setDocIdFilter] = useState<string>("");
  const [loadingSnap, setLoadingSnap] = useState(false);
  const [exportingSnap, setExportingSnap] = useState<"" | "jsonld" | "turtle">("");
  const [snapshot, setSnapshot] = useState<PointInTimeSnapshot | undefined>(undefined);

  const effectiveKbId = kbId || kbs.data?.[0]?.id || "";

  async function querySnapshot() {
    if (!effectiveKbId || !snapshotAt.trim()) return;
    setLoadingSnap(true);
    try {
      const qs = new URLSearchParams({
        knowledgeBaseId: effectiveKbId,
        at: snapshotAt.trim(),
      });
      if (docIdFilter.trim()) qs.set("documentId", docIdFilter.trim());
      const res = await api<PointInTimeSnapshot>(`/provenance/snapshots?${qs.toString()}`);
      setSnapshot(res);
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("common.networkError"));
    } finally {
      setLoadingSnap(false);
    }
  }

  async function exportSnapshot(format: "jsonld" | "turtle") {
    if (!effectiveKbId || !snapshotAt.trim() || exportingSnap) return;
    setExportingSnap(format);
    try {
      const qs = new URLSearchParams({
        knowledgeBaseId: effectiveKbId,
        at: snapshotAt.trim(),
        format,
      });
      if (docIdFilter.trim()) qs.set("documentId", docIdFilter.trim());
      const downloaded = await apiBlob(`/provenance/snapshots?${qs.toString()}`);
      const ext = format === "jsonld" ? "jsonld" : "ttl";
      triggerBlobDownload(downloaded.blob, downloaded.filename || `snapshot-${effectiveKbId}.${ext}`);
      message.success(t("provenance.exportDone"));
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("provenance.exportFailed"));
    } finally {
      setExportingSnap("");
    }
  }

  const columns: TableColumnsType<ProvenanceSnapshotDocument> = [
    {
      title: t("provenance.colDocument"),
      dataIndex: "filename",
      key: "filename",
      render: (name: string, row) => (
        <div>
          <Typography.Text strong>{name}</Typography.Text>
          <div><Typography.Text type="secondary"><code>{row.documentId}</code></Typography.Text></div>
        </div>
      ),
    },
    {
      title: t("provenance.colVersion"),
      dataIndex: "activeVersionNumber",
      key: "version",
      render: (ver: number | undefined, row) => (
        ver ? `v${ver} (${formatTime(row.activeVersionCreatedAt)})` : "-"
      ),
    },
    {
      title: t("provenance.colHash"),
      dataIndex: "activeContentHash",
      key: "hash",
      render: (h?: string) => <code>{h ? `${h.slice(0, 14)}…` : "-"}</code>,
    },
    {
      title: t("provenance.colPipeline"),
      dataIndex: "pipelineStatus",
      key: "pipeline",
      render: (st?: string) => st ? <Tag>{st}</Tag> : "-",
    },
    {
      title: t("provenance.colLifecycle"),
      dataIndex: "currentLifecycleStatus",
      key: "lifecycle",
      render: (lc: string) => <Tag>{t(`provenance.lifecycle.${lc}`, { defaultValue: lc })}</Tag>,
    },
    {
      title: t("provenance.colDrift"),
      dataIndex: "driftStatus",
      key: "drift",
      render: (d: string) => (
        <Tag color={d === "unchanged" ? "green" : d === "new_version_published" ? "orange" : "red"}>
          {t(`provenance.drift.${d}`, { defaultValue: d })}
        </Tag>
      ),
    },
  ];

  return (
    <Card size="small" title={t("provenance.adminTitle")}>
      <Typography.Paragraph type="secondary" style={{ marginBottom: 12 }}>
        {t("provenance.adminHint")}
      </Typography.Paragraph>

      <Flex gap={8} wrap="wrap" align="center" style={{ marginBottom: 12 }}>
        <Typography.Text strong>{t("provenance.answerLookupTitle")}:</Typography.Text>
        <Input
          style={{ width: 280 }}
          value={messageIdInput}
          onChange={(e) => setMessageIdInput(e.target.value)}
          placeholder={t("provenance.messageIdPlaceholder")}
          aria-label={t("provenance.answerLookupTitle")}
        />
        <Button
          type="primary"
          size="small"
          disabled={!messageIdInput.trim()}
          onClick={() => setInspectMessageId(messageIdInput.trim())}
        >
          {t("provenance.inspectAnswer")}
        </Button>
      </Flex>

      <Divider style={{ margin: "12px 0" }} />

      <Flex vertical gap={10}>
        <Typography.Text strong>{t("provenance.snapshotTitle")}</Typography.Text>
        <Flex gap={8} wrap="wrap">
          <Select
            style={{ minWidth: 220 }}
            placeholder={t("provenance.selectKb")}
            aria-label={t("provenance.selectKb")}
            value={effectiveKbId || undefined}
            onChange={setKbId}
            options={(kbs.data ?? []).map((kb) => ({ value: kb.id, label: kb.name }))}
          />
          <Input
            style={{ width: 240 }}
            value={snapshotAt}
            onChange={(e) => setSnapshotAt(e.target.value)}
            placeholder="2026-12-30T00:00:00Z"
            aria-label={t("provenance.snapshotAt")}
          />
          <Input
            style={{ width: 200 }}
            value={docIdFilter}
            onChange={(e) => setDocIdFilter(e.target.value)}
            placeholder={t("provenance.documentIdOptional")}
            aria-label={t("provenance.documentIdOptional")}
          />
          <Button
            type="primary"
            icon={<SearchOutlined />}
            loading={loadingSnap}
            disabled={!effectiveKbId || !snapshotAt.trim()}
            onClick={() => void querySnapshot()}
          >
            {t("provenance.querySnapshot")}
          </Button>
          <Button
            icon={<DownloadOutlined />}
            loading={exportingSnap === "jsonld"}
            disabled={!effectiveKbId || !snapshotAt.trim()}
            onClick={() => void exportSnapshot("jsonld")}
          >
            JSON-LD
          </Button>
          <Button
            icon={<DownloadOutlined />}
            loading={exportingSnap === "turtle"}
            disabled={!effectiveKbId || !snapshotAt.trim()}
            onClick={() => void exportSnapshot("turtle")}
          >
            Turtle
          </Button>
        </Flex>

        {snapshot && (
          <>
            <Typography.Text type="secondary">
              {t("provenance.snapshotTotal", { total: snapshot.totalDocuments })}
            </Typography.Text>
            {(snapshot.documents ?? []).length === 0 ? (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("provenance.snapshotEmpty")} />
            ) : (
              <Table<ProvenanceSnapshotDocument>
                size="small"
                rowKey="documentId"
                columns={columns}
                dataSource={snapshot.documents}
                pagination={false}
              />
            )}
          </>
        )}
      </Flex>

      <ProvenanceDrawer
        messageId={inspectMessageId}
        onClose={() => setInspectMessageId(undefined)}
      />
    </Card>
  );
}
