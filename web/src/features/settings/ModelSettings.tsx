import { Alert, Button, Flex, Select, Tag, Typography } from "antd";
import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, jsonInit } from "../../api/client";
import { queryKeys, useModelCatalog } from "../../api/hooks";
import type { KnowledgeBaseConfigurationV1, ModelCatalogEntry } from "../../api/types";
import { EmbeddingMigration } from "./EmbeddingMigration";

type Props = {
  knowledgeBaseId: string;
  configuration: KnowledgeBaseConfigurationV1;
  canWrite: boolean;
  onSaved: () => void;
};

type ModelBindingSlot = KnowledgeBaseConfigurationV1["modelBinding"]["chat"];
type CapabilityKey = "chat" | "rerank";
type SelectOption = { value: string; label: string };
type CapabilityCatalogSummary = { options: SelectOption[]; deploymentModel: string };

const capabilities: readonly CapabilityKey[] = ["chat", "rerank"];

// summarizeModelCatalog partitions enabled chat/rerank catalog models and
// deployment defaults in a single O(n) pass.
export function summarizeModelCatalog(
  catalog: ModelCatalogEntry[],
  deploymentLabel: string,
): Record<CapabilityKey, CapabilityCatalogSummary> {
  const result: Record<CapabilityKey, CapabilityCatalogSummary> = {
    chat: { options: [], deploymentModel: "" },
    rerank: { options: [], deploymentModel: "" },
  };
  const seen: Record<CapabilityKey, Set<string>> = {
    chat: new Set<string>(),
    rerank: new Set<string>(),
  };

  for (const entry of catalog) {
    if (!entry.enabled || (entry.capability !== "chat" && entry.capability !== "rerank")) continue;
    const bucket = result[entry.capability];
    if (!bucket.deploymentModel && entry.source === "deployment") {
      bucket.deploymentModel = entry.model;
    }
    if (seen[entry.capability].has(entry.model)) continue;
    seen[entry.capability].add(entry.model);
    bucket.options.push({
      value: entry.model,
      label: entry.source === "deployment" ? `${entry.model} · ${deploymentLabel}` : `${entry.model} · ${entry.provider}`,
    });
  }
  return result;
}

export function nextModelOverride(selected: string | undefined, deploymentDefault: string, savedOverride: string): string {
  if (!selected) return "";
  if (deploymentDefault && selected === deploymentDefault && savedOverride !== deploymentDefault) {
    return "";
  }
  return selected;
}

export function ModelSettings({ knowledgeBaseId, configuration, canWrite, onSaved }: Props) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const catalog = useModelCatalog();
  const binding = configuration.modelBinding;
  const savedOverrides: Record<CapabilityKey, string> = {
    chat: binding.chat.source === "knowledge_base" ? binding.chat.model : "",
    rerank: binding.rerank.source === "knowledge_base" ? binding.rerank.model : "",
  };
  const [overrides, setOverrides] = useState<Record<CapabilityKey, string>>(savedOverrides);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setOverrides({ chat: savedOverrides.chat, rerank: savedOverrides.rerank });
    setError("");
  }, [savedOverrides.chat, savedOverrides.rerank]);

  const deploymentLabel = t("models.sourceDeployment");
  const catalogSummary = useMemo(
    () => summarizeModelCatalog(catalog.data ?? [], deploymentLabel),
    [catalog.data, deploymentLabel],
  );

  const dirty = overrides.chat !== savedOverrides.chat || overrides.rerank !== savedOverrides.rerank;

  async function save() {
    setSaving(true);
    setError("");
    try {
      await api(
        `/knowledge-bases/${knowledgeBaseId}`,
        jsonInit({ chat_model: overrides.chat, rerank_model: overrides.rerank }, "PATCH"),
      );
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.configuration(knowledgeBaseId) }),
        queryClient.invalidateQueries({ queryKey: queryKeys.knowledgeBase(knowledgeBaseId) }),
      ]);
      onSaved();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : t("settings.saveFailed"));
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="settings-section">
      <section className="settings-block">
        <header className="settings-block-heading">
          <div>
            <Typography.Title level={4}>{t("models.title")}</Typography.Title>
            <Typography.Text type="secondary">{t("models.hint")}</Typography.Text>
          </div>
          <Tag color="blue">{t("models.routing")}</Tag>
        </header>
        <Flex vertical gap={16}>
          {capabilities.map((capability) => {
            const slot: ModelBindingSlot = binding[capability];
            const summary = catalogSummary[capability];
            const deploymentDefault = slot.source === "deployment" ? slot.model : summary.deploymentModel;
            const displayValue = overrides[capability] || deploymentDefault || undefined;
            const label = t(`models.${capability}`);
            return (
              <div key={capability}>
                <Typography.Text strong>{label}</Typography.Text>
                <Select
                  className="settings-select"
                  aria-label={label}
                  value={displayValue}
                  placeholder={t("models.unset")}
                  allowClear={!deploymentDefault}
                  options={summary.options}
                  onChange={(value) => {
                    const next = nextModelOverride(value, deploymentDefault, savedOverrides[capability]);
                    setOverrides((current) => ({ ...current, [capability]: next }));
                  }}
                  disabled={!canWrite || saving}
                  loading={catalog.isLoading}
                  showSearch
                  optionFilterProp="label"
                />
                <Typography.Text type="secondary">
                  {slot.source === "knowledge_base"
                    ? t("models.sourceKnowledgeBase")
                    : slot.model ? deploymentLabel : t("models.unset")}
                  {slot.version ? ` · ${slot.version}` : ""}
                </Typography.Text>
              </div>
            );
          })}
          <EmbeddingMigration
            knowledgeBaseId={knowledgeBaseId}
            configuration={configuration}
            catalog={catalog.data ?? []}
            canWrite={canWrite}
            onSaved={onSaved}
          />
          {error ? <Alert type="error" showIcon message={error} /> : null}
          {canWrite ? (
            <Button type="primary" loading={saving} disabled={!dirty} onClick={() => void save()}>
              {t("settings.saveSection", { section: t("models.title") })}
            </Button>
          ) : (
            <Alert type="info" showIcon message={t("settings.readOnlyHint")} />
          )}
        </Flex>
      </section>
    </div>
  );
}