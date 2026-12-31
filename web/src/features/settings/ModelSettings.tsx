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

type ModelCatalogSummary = Record<CapabilityKey, CapabilityCatalogSummary> & {
  visionOptions: SelectOption[];
};

const capabilities: readonly CapabilityKey[] = ["chat", "rerank"];

// summarizeModelCatalog partitions enabled chat/rerank/vision catalog models
// and deployment defaults in a single O(n) pass.
export function summarizeModelCatalog(
  catalog: ModelCatalogEntry[],
  deploymentLabel: string,
): ModelCatalogSummary {
  const result: ModelCatalogSummary = {
    chat: { options: [], deploymentModel: "" },
    rerank: { options: [], deploymentModel: "" },
    visionOptions: [],
  };
  const seen: Record<CapabilityKey, Set<string>> = {
    chat: new Set<string>(),
    rerank: new Set<string>(),
  };
  const seenVision = new Set<string>();

  for (const entry of catalog) {
    if (!entry.enabled || (entry.capability !== "chat" && entry.capability !== "rerank")) continue;
    const bucket = result[entry.capability];
    if (!bucket.deploymentModel && entry.source === "deployment") {
      bucket.deploymentModel = entry.model;
    }
    const label = entry.source === "deployment" ? `${entry.model} · ${deploymentLabel}` : `${entry.model} · ${entry.provider}`;
    if (!seen[entry.capability].has(entry.model)) {
      seen[entry.capability].add(entry.model);
      bucket.options.push({ value: entry.model, label });
    }
    if (entry.capability === "chat" && entry.supportsVision && !seenVision.has(entry.model)) {
      seenVision.add(entry.model);
      result.visionOptions.push({ value: entry.model, label });
    }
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

function sameList(left: string[], right: string[]): boolean {
  return left.length === right.length && left.every((value, idx) => value === right[idx]);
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
  const savedChatFallbacks = binding.chatFallbacks ?? [];
  const savedOCRFallbacks = binding.ocrFallbacks ?? [];
  const savedChatFallbacksKey = savedChatFallbacks.join("\0");
  const savedOCRFallbacksKey = savedOCRFallbacks.join("\0");

  const [overrides, setOverrides] = useState<Record<CapabilityKey, string>>(savedOverrides);
  const [chatFallbacks, setChatFallbacks] = useState<string[]>(savedChatFallbacks);
  const [ocrFallbacks, setOcrFallbacks] = useState<string[]>(savedOCRFallbacks);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    setOverrides({ chat: savedOverrides.chat, rerank: savedOverrides.rerank });
    setChatFallbacks(savedChatFallbacksKey ? savedChatFallbacksKey.split("\0") : []);
    setOcrFallbacks(savedOCRFallbacksKey ? savedOCRFallbacksKey.split("\0") : []);
    setError("");
  }, [savedOverrides.chat, savedOverrides.rerank, savedChatFallbacksKey, savedOCRFallbacksKey]);

  const deploymentLabel = t("models.sourceDeployment");
  const catalogSummary = useMemo(
    () => summarizeModelCatalog(catalog.data ?? [], deploymentLabel),
    [catalog.data, deploymentLabel],
  );

  const chatFallbacksDirty = !sameList(chatFallbacks, savedChatFallbacks);
  const ocrFallbacksDirty = !sameList(ocrFallbacks, savedOCRFallbacks);
  const dirty = overrides.chat !== savedOverrides.chat || overrides.rerank !== savedOverrides.rerank || chatFallbacksDirty || ocrFallbacksDirty;

  async function save() {
    setSaving(true);
    setError("");
    try {
      const payload: Record<string, unknown> = {
        chat_model: overrides.chat,
        rerank_model: overrides.rerank,
      };
      if (chatFallbacksDirty) {
        payload.chat_fallback_models = chatFallbacks;
      }
      if (ocrFallbacksDirty) {
        payload.ocr_fallback_models = ocrFallbacks;
      }
      await api(
        `/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}`,
        jsonInit(payload, "PATCH"),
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
          <div>
            <Typography.Text strong>{t("models.chatFallbacks")}</Typography.Text>
            <Select
              className="settings-select"
              mode="multiple"
              maxCount={5}
              aria-label={t("models.chatFallbacks")}
              value={chatFallbacks}
              placeholder={t("models.chatFallbacksPlaceholder")}
              options={catalogSummary.chat.options}
              onChange={(values: string[]) => setChatFallbacks(values)}
              disabled={!canWrite || saving}
              loading={catalog.isLoading}
              showSearch
              optionFilterProp="label"
            />
            <Typography.Text type="secondary">{t("models.chatFallbacksHint")}</Typography.Text>
          </div>
          <div>
            <Typography.Text strong>{t("models.ocrFallbacks")}</Typography.Text>
            <Select
              className="settings-select"
              mode="multiple"
              maxCount={5}
              aria-label={t("models.ocrFallbacks")}
              value={ocrFallbacks}
              placeholder={t("models.ocrFallbacksPlaceholder")}
              options={catalogSummary.visionOptions}
              onChange={(values: string[]) => setOcrFallbacks(values)}
              disabled={!canWrite || saving}
              loading={catalog.isLoading}
              showSearch
              optionFilterProp="label"
            />
            <Typography.Text type="secondary">{t("models.ocrFallbacksHint")}</Typography.Text>
          </div>
          <EmbeddingMigration
            knowledgeBaseId={knowledgeBaseId}
            configuration={configuration}
            catalog={catalog.data ?? []}
            canWrite={canWrite}
            onSaved={onSaved}
          />
          {error ? <Alert type="error" showIcon title={error} /> : null}
          {canWrite ? (
            <Button type="primary" loading={saving} disabled={!dirty} onClick={() => void save()}>
              {t("settings.saveSection", { section: t("models.title") })}
            </Button>
          ) : (
            <Alert type="info" showIcon title={t("settings.readOnlyHint")} />
          )}
        </Flex>
      </section>
    </div>
  );
}