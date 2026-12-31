import { ReloadOutlined } from "@ant-design/icons";
import { Alert, App, Button, Card, Flex, Space, Table, Typography, type TableColumnsType } from "antd";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../api/client";
import { useDeadLetters } from "../../api/hooks";
import type { DeadLetter } from "../../api/types";
import { LoadingBlock, QueryFallback } from "../../components/QueryFallback";
import { StatusBadge } from "../../components/StatusBadge";
import { useRemainingTableHeight } from "../../components/useRemainingTableHeight";
import { formatTime } from "../../utils/format";

type OpsDeadLettersTabProps = {
  active: boolean;
  onRefreshAll: () => Promise<void>;
};

export function OpsDeadLettersTab({ active, onRefreshAll }: OpsDeadLettersTabProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const deadLetters = useDeadLetters();
  const [busyLetter, setBusyLetter] = useState(0);
  const deadLettersTable = useRemainingTableHeight({ active, minHeight: 240, deps: [deadLetters.data?.length] });

  async function act(letter: DeadLetter, action: "retry" | "discard") {
    setBusyLetter(letter.id);
    try {
      await api(`/ops/dead-letters/${encodeURIComponent(String(letter.id))}/${encodeURIComponent(action)}`, { method: "POST" });
      message.success(action === "retry" ? t("ops.retried") : t("ops.discarded"));
      await onRefreshAll();
    } catch (cause) {
      message.error(cause instanceof Error ? cause.message : t("ops.actionFailed"));
    } finally {
      setBusyLetter(0);
    }
  }

  const deadLetterColumns: TableColumnsType<DeadLetter> = [
    {
      title: t("ops.task"),
      key: "task",
      width: 360,
      render: (_, row) => (
        <Flex vertical gap={2}>
          <Typography.Text strong>{row.taskType}</Typography.Text>
          <Typography.Text type="secondary" className="mono-small">{row.stage} · {row.idempotencyKey}</Typography.Text>
        </Flex>
      ),
    },
    { title: t("ops.attempts"), dataIndex: "attempts", key: "attempts", width: 100 },
    { title: t("document.status"), dataIndex: "status", key: "status", width: 130, render: (value: string) => <StatusBadge status={value} /> },
    {
      title: t("ops.lastError"),
      dataIndex: "lastError",
      key: "lastError",
      width: 320,
      render: (value?: string) => value ? <Typography.Text type="danger" className="mono-small">{value}</Typography.Text> : "-",
    },
    { title: t("common.createdAt"), dataIndex: "createdAt", key: "createdAt", width: 180, render: (value: string) => formatTime(value) },
    {
      title: t("common.actions"),
      key: "actions",
      width: 180,
      render: (_, row) => row.status === "RESOLVED" || row.status === "DISCARDED" ? null : (
        <Space>
          <Button size="small" loading={busyLetter === row.id} onClick={() => void act(row, "retry")}>{t("ops.retry")}</Button>
          <Button size="small" danger loading={busyLetter === row.id} onClick={() => void act(row, "discard")}>{t("ops.discard")}</Button>
        </Space>
      ),
    },
  ];

  return (
    <Card title={t("ops.deadLetters")} extra={<Button size="small" shape="round" icon={<ReloadOutlined />} onClick={() => void deadLetters.refetch()}>{t("common.refresh")}</Button>}>
      {deadLetters.isLoading && <LoadingBlock />}
      {deadLetters.error && <QueryFallback error={deadLetters.error} retry={() => void deadLetters.refetch()} />}
      {deadLetters.data && deadLetters.data.length === 0 && <Alert type="success" showIcon title={t("ops.noDeadLetters")} />}
      {deadLetters.data && deadLetters.data.length > 0 && (
        <div ref={deadLettersTable.ref} className="capped-table capped-table-dead-letters">
          <Table<DeadLetter>
            size="middle"
            rowKey="id"
            columns={deadLetterColumns}
            dataSource={deadLetters.data}
            pagination={false}
            scroll={{ x: 1090, y: deadLettersTable.maxHeight }}
          />
        </div>
      )}
    </Card>
  );
}
