import { Tag, Typography } from "antd";
import { useTranslation } from "react-i18next";
import { roleLabel } from "../utils/enums";
import type { FolderGrantOverlap } from "../utils/folderAcl";

export function FolderGrantOverlapTag({ overlap }: { overlap: FolderGrantOverlap }) {
  const { t } = useTranslation();
  if (overlap.status === "redundant") {
    return <Tag color="warning">{t("folder.aclCoveredByKbTag")}</Tag>;
  }
  if (overlap.status === "elevates_write") {
    return <Tag color="processing">{t("folder.aclElevatesWriteTag")}</Tag>;
  }
  return null;
}

export function FolderGrantOverlapNote({ overlap }: { overlap: FolderGrantOverlap }) {
  const { t } = useTranslation();
  if (overlap.status === "redundant" && overlap.kbRole) {
    return (
      <Typography.Text type="warning" className="folder-acl-overlap-note">
        {t("folder.aclCoveredByKbInline", { kbRole: roleLabel(t, overlap.kbRole) })}
      </Typography.Text>
    );
  }
  if (overlap.status === "elevates_write") {
    return (
      <Typography.Text type="secondary" className="folder-acl-overlap-note">
        {t("folder.aclElevatesWriteInline")}
      </Typography.Text>
    );
  }
  return null;
}
