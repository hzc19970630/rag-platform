import { Button, Empty } from "antd";
import type { ReactNode } from "react";

export function EmptyState({
  action,
  actionLabel,
  secondaryAction,
  secondaryActionLabel,
  compact,
  description,
}: {
  action?: () => void;
  actionLabel?: string;
  secondaryAction?: () => void;
  secondaryActionLabel?: string;
  compact?: boolean;
  description: ReactNode;
}) {
  return (
    <Empty
      className={compact ? "empty-state empty-state-compact" : "empty-state"}
      image={Empty.PRESENTED_IMAGE_SIMPLE}
      description={description}
    >
      {(action && actionLabel) || (secondaryAction && secondaryActionLabel) ? (
        <div style={{ display: "inline-flex", gap: 8, flexWrap: "wrap", justifyContent: "center" }}>
          {action && actionLabel ? <Button type="primary" shape="round" onClick={action}>{actionLabel}</Button> : null}
          {secondaryAction && secondaryActionLabel ? <Button shape="round" onClick={secondaryAction}>{secondaryActionLabel}</Button> : null}
        </div>
      ) : null}
    </Empty>
  );
}
