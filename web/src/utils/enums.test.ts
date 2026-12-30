import { describe, expect, it } from "vitest";
import type { TFunction } from "i18next";
import i18n from "../i18n";
import {
  ACCESS_REVIEW_ACTION_VALUES,
  ACCESS_REVIEW_CYCLE_VALUES,
  ACCESS_REVIEW_DECISION_VALUES,
  ACCESS_REVIEW_FINDING_VALUES,
  ACCESS_REVIEW_SEVERITY_VALUES,
  ACCESS_REVIEW_STATUS_VALUES,
  ACCESS_REVIEW_SUBJECT_TYPE_VALUES,
  CAPABILITY_VALUES,
  EDISCOVERY_STATUS_VALUES,
  LEGAL_HOLD_SCOPE_VALUES,
  LEGAL_HOLD_STATUS_VALUES,
  RETENTION_EXPIRY_ACTION_VALUES,
  ROLE_VALUES,
  API_KEY_STATUS_VALUES,
  AUDIT_ACTION_VALUES,
  AUDIT_RESOURCE_VALUES,
  ACL_MODE_VALUES,
  CONNECTOR_TYPE_VALUES,
  EMBEDDING_MIGRATION_STATUS_VALUES,
  MCP_OUTCOME_VALUES,
  MCP_TOOLS,
  PROVIDER_KIND_VALUES,
  QUEUE_VALUES,
  SOURCE_VALUES,
  STATUS_VALUES,
  TABLE_PARSE_STATUS_VALUES,
  TABLE_STORAGE_VALUES,
  enumLabel,
  enumLabelKey,
  statusLabel,
  statusTone,
} from "./enums";

const languages = ["zh-CN", "en-US"];

describe("enum registry", () => {
  it("has a translation for every registered status in both languages", () => {
    for (const language of languages) {
      for (const status of STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("status", status), { lng: language }), `${language} status.${status}`).toBe(true);
      }
    }
  });

  it("has a translation for every role and capability", () => {
    for (const language of languages) {
      for (const role of ROLE_VALUES) {
        expect(i18n.exists(enumLabelKey("role", role), { lng: language }), `${language} role.${role}`).toBe(true);
      }
      for (const capability of CAPABILITY_VALUES) {
        expect(i18n.exists(enumLabelKey("capability", capability), { lng: language }), `${language} capability.${capability}`).toBe(true);
      }
      for (const source of SOURCE_VALUES) {
        expect(i18n.exists(enumLabelKey("source", source), { lng: language }), `${language} source.${source}`).toBe(true);
      }
      for (const connectorType of CONNECTOR_TYPE_VALUES) {
        expect(i18n.exists(enumLabelKey("connector_type", connectorType), { lng: language }), `${language} connector_type.${connectorType}`).toBe(true);
      }
      for (const aclMode of ACL_MODE_VALUES) {
        expect(i18n.exists(enumLabelKey("acl_mode", aclMode), { lng: language }), `${language} acl_mode.${aclMode}`).toBe(true);
      }
      for (const kind of PROVIDER_KIND_VALUES) {
        expect(i18n.exists(enumLabelKey("provider_kind", kind), { lng: language }), `${language} provider_kind.${kind}`).toBe(true);
      }
      for (const action of AUDIT_ACTION_VALUES) {
        expect(i18n.exists(enumLabelKey("audit_action", action), { lng: language }), `${language} audit_action.${action}`).toBe(true);
      }
      for (const resource of AUDIT_RESOURCE_VALUES) {
        expect(i18n.exists(enumLabelKey("audit_resource", resource), { lng: language }), `${language} audit_resource.${resource}`).toBe(true);
      }
      for (const status of API_KEY_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("api_key_status", status), { lng: language }), `${language} api_key_status.${status}`).toBe(true);
      }
      for (const outcome of MCP_OUTCOME_VALUES) {
        expect(i18n.exists(enumLabelKey("mcp_outcome", outcome), { lng: language }), `${language} mcp_outcome.${outcome}`).toBe(true);
      }
      for (const tool of MCP_TOOLS) {
        expect(i18n.exists(`mcp.tools.${tool.name}`, { lng: language }), `${language} mcp.tools.${tool.name}`).toBe(true);
        expect(i18n.exists(`mcp.access.${tool.access}`, { lng: language }), `${language} mcp.access.${tool.access}`).toBe(true);
      }
      for (const queue of QUEUE_VALUES) {
        expect(i18n.exists(enumLabelKey("queue", queue), { lng: language }), `${language} queue.${queue}`).toBe(true);
      }
      for (const status of EMBEDDING_MIGRATION_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("embedding_migration_status", status), { lng: language }), `${language} embedding_migration_status.${status}`).toBe(true);
      }
      for (const storage of TABLE_STORAGE_VALUES) {
        expect(i18n.exists(enumLabelKey("table_storage", storage), { lng: language }), `${language} table_storage.${storage}`).toBe(true);
      }
      for (const status of TABLE_PARSE_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("table_parse_status", status), { lng: language }), `${language} table_parse_status.${status}`).toBe(true);
      }
      for (const severity of ACCESS_REVIEW_SEVERITY_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_severity", severity), { lng: language }), `${language} access_review_severity.${severity}`).toBe(true);
      }
      for (const finding of ACCESS_REVIEW_FINDING_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_finding", finding), { lng: language }), `${language} access_review_finding.${finding}`).toBe(true);
      }
      for (const subjectType of ACCESS_REVIEW_SUBJECT_TYPE_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_subject_type", subjectType), { lng: language }), `${language} access_review_subject_type.${subjectType}`).toBe(true);
      }
      for (const cycle of ACCESS_REVIEW_CYCLE_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_cycle", cycle), { lng: language }), `${language} access_review_cycle.${cycle}`).toBe(true);
      }
      for (const status of ACCESS_REVIEW_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_status", status), { lng: language }), `${language} access_review_status.${status}`).toBe(true);
      }
      for (const decision of ACCESS_REVIEW_DECISION_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_decision", decision), { lng: language }), `${language} access_review_decision.${decision}`).toBe(true);
      }
      for (const action of ACCESS_REVIEW_ACTION_VALUES) {
        expect(i18n.exists(enumLabelKey("access_review_action", action), { lng: language }), `${language} access_review_action.${action}`).toBe(true);
      }
      for (const scope of LEGAL_HOLD_SCOPE_VALUES) {
        expect(i18n.exists(enumLabelKey("legal_hold_scope", scope), { lng: language }), `${language} legal_hold_scope.${scope}`).toBe(true);
      }
      for (const status of LEGAL_HOLD_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("legal_hold_status", status), { lng: language }), `${language} legal_hold_status.${status}`).toBe(true);
      }
      for (const action of RETENTION_EXPIRY_ACTION_VALUES) {
        expect(i18n.exists(enumLabelKey("retention_expiry_action", action), { lng: language }), `${language} retention_expiry_action.${action}`).toBe(true);
      }
      for (const status of EDISCOVERY_STATUS_VALUES) {
        expect(i18n.exists(enumLabelKey("ediscovery_status", status), { lng: language }), `${language} ediscovery_status.${status}`).toBe(true);
      }
    }
  });

  it("registers audit actions and resources written by the backend", () => {
    for (const action of [
      "read", "update", "cancel", "add_member", "update_member", "remove_member",
      "model_provider_created", "model_provider_updated", "model_provider_deleted", "model_provider_tested",
      "wiki_retry", "graph_retry", "wiki_cancel", "graph_cancel",
      "chunk_edited", "ocr_page_retried", "update_vision_model", "mcp_tool",
      "model_fallback", "model_budget_updated", "model_budget_deleted", "model_budget_warning", "model_budget_blocked",
      "scim_user_created", "scim_user_updated", "scim_user_deactivated", "scim_user_deleted",
      "scim_group_created", "scim_group_updated", "scim_group_deleted",
      "access_review_created", "access_review_confirmed", "access_review_revoked",
      "access_review_exception", "access_review_completed", "access_review_cancelled", "access_review_exported",
      "legal_hold_created", "legal_hold_release_requested", "legal_hold_released",
      "retention_policy_updated", "ediscovery_export_requested", "ediscovery_export_completed",
      "ediscovery_export_link_issued", "ediscovery_export_downloaded", "delete_object", "connector_acl_synced",
    ]) {
      expect(AUDIT_ACTION_VALUES).toContain(action);
    }
    for (const resource of [
      "membership", "model_binding", "model_budget", "model_provider", "pipeline",
      "scim_token", "scim_user", "scim_group",
      "access_review", "access_review_item", "legal_hold", "retention_policy", "ediscovery_export", "knowledge_base",
    ]) {
      expect(AUDIT_RESOURCE_VALUES).toContain(resource);
    }
  });

  it("normalizes capability separators into one key namespace", () => {
    expect(enumLabelKey("capability", "knowledge_base:read")).toBe("enum.capability.knowledge_base_read");
  });

  it("falls back to the raw value for an unknown enum member", () => {
    const t = i18n.t as TFunction;
    expect(statusLabel(t, "NEW_BACKEND_STATE")).toBe("NEW_BACKEND_STATE");
    expect(enumLabel(t, "role", "auditor")).toBe("auditor");
  });

  it("maps status tones centrally", () => {
    expect(statusTone("EVIDENCE_READY")).toBe("success");
    expect(statusTone("PARSING")).toBe("warning");
    expect(statusTone("FAILED")).toBe("error");
    expect(statusTone("UNREGISTERED")).toBe("default");
    expect(statusTone("ok")).toBe("success");
  });
});

describe("enum label helpers", () => {
  it("resolves known labels and falls back for unknown values", async () => {
    const helpers = await import("./enums");
    const t = i18n.t as TFunction;
    const labels = [
      helpers.statusLabel(t, "EVIDENCE_READY"),
      helpers.statusLabel(t, "SOMETHING_NEW"),
      helpers.roleLabel(t, "owner"),
      helpers.roleLabel(t, "unknown-role"),
      helpers.capabilityLabel(t, "chat"),
      helpers.sourceLabel(t, "tenant"),
      helpers.connectorTypeLabel(t, "http_manifest"),
      helpers.providerKindLabel(t, "openai"),
      helpers.apiKeyStatusLabel(t, "active"),
      helpers.queueLabel(t, "ingestion"),
      helpers.auditActionLabel(t, "write"),
      helpers.auditResourceLabel(t, "knowledge_base"),
      helpers.embeddingMigrationStatusLabel(t, "reembedding"),
      helpers.enumLabel(t, "status", "STALE"),
    ];
    for (const label of labels) {
      expect(typeof label).toBe("string");
      expect(label.length).toBeGreaterThan(0);
    }
    expect(["neutral", "info", "success", "warning", "error", "processing"]).toContain(helpers.statusTone("EVIDENCE_READY"));
    expect(helpers.statusTone("unknown")).toBeTruthy();
    expect(helpers.toneColor("success")).toBeTruthy();
    expect(helpers.embeddingMigrationStatusTone("reembedding")).toBeTruthy();
  });

  it("maps document and answer failure codes to localized copy", async () => {
    const { answerFailureText, documentFailureText, ocrSkipReasonLabel } = await import("./enums");
    const codes = [
      "insufficient_evidence", "citation_rejected", "ungrounded_answer", "model_error",
      "timeout", "client_disconnected", "cancelled", "worker_lost", "worker_error",
      "queue_unavailable", "job_invalid", "forbidden",
    ];
    const ocrReasons = [
      "ocr_timeout", "ocr_error", "ocr_budget_exhausted", "vision_unavailable",
      "page_too_large", "render_failed", "ocr_not_requested",
    ];
    for (const language of languages) {
      const t = i18n.getFixedT(language) as TFunction;
      for (const code of codes) {
        expect(answerFailureText(t, code), `${language} ${code}`).not.toBe(code);
      }
      for (const reason of ocrReasons) {
        expect(ocrSkipReasonLabel(t, reason), `${language} ${reason}`).not.toBe(reason);
      }
      expect(answerFailureText(t, "unknown_code")).toBe(t("chat.failures.generic"));
      expect(documentFailureText(t, "unsupported_scanned_pdf")).toBe(t("document.failures.scannedPdf"));
      expect(documentFailureText(t, "encrypted_document")).toBe(t("document.failures.encrypted"));
      expect(documentFailureText(t, "unsupported_wps_binary")).toBe(t("document.failures.unsupportedWpsBinary"));
      expect(documentFailureText(t, "ocr_unavailable")).toBe(t("document.failures.ocrUnavailable"));
      expect(documentFailureText(t, "file_too_large")).toBe(t("document.failures.tooLarge"));
      expect(documentFailureText(t, "unknown_code")).toBe(t("document.failures.generic"));
    }
  });
});
