import type { TFunction } from "i18next";

// One registry for every enum the workbench renders. Components must not map
// enum values to i18n keys themselves: adding a backend state or capability is
// a change to this file plus the two translation blocks, nothing else.

export type EnumGroup =
  | "status"
  | "role"
  | "capability"
  | "source"
  | "connector_type"
  | "acl_mode"
  | "provider_kind"
  | "audit_action"
  | "audit_resource"
  | "api_key_status"
  | "mcp_outcome"
  | "queue"
  | "embedding_migration_status"
  | "table_storage"
  | "table_parse_status"
  | "table_materialize"
  | "access_review_severity"
  | "access_review_finding"
  | "access_review_subject_type"
  | "access_review_cycle"
  | "access_review_status"
  | "access_review_decision"
  | "access_review_action"
  | "legal_hold_scope"
  | "legal_hold_status"
  | "retention_expiry_action"
  | "ediscovery_status";
export type EnumTone = "success" | "warning" | "error" | "default";

export const STATUS_VALUES = [
  // Document, version and ingestion pipeline.
  "RECEIVED", "STORED", "PARSING", "PARSED", "NORMALIZING", "NORMALIZED",
  "CHUNKING", "CHUNKED", "EMBEDDING", "EMBEDDED", "INDEXING", "EVIDENCE_READY",
  "PARENT", "STALE", "FAILED", "CANCELLED",
  // Stage, inbox, outbox and dead-letter.
  "PENDING", "PROCESSING", "RUNNING", "SUCCEEDED", "RETRYING", "RESOLVED", "DISCARDED", "DEAD",
  // Wiki and relation projections.
  "WIKI_PENDING", "WIKI_GENERATING", "WIKI_READY", "FAILED_WIKI", "RETRY_WIKI",
  "RELATION_PENDING", "RELATION_EXTRACTING", "RELATION_READY", "FAILED_RELATION", "RETRY_RELATION",
  // Review, wiki page, knowledge index and graph snapshot.
  "APPROVED", "REJECTED", "DRAFT", "PUBLISHED", "REVIEW_REQUIRED", "ARCHIVED", "ACTIVE",
  "BUILDING", "PENDING_REVIEW", "SUPERSEDED",
  // Connector, knowledge join and durable answers.
  "PARTIAL", "TOMBSTONED", "KNOWLEDGE_READY", "KNOWLEDGE_PARTIAL", "QUEUED", "COMPLETED",
  // Online answer lifecycle.
  "AUTHORIZED", "PLANNED", "RETRIEVING", "GROUNDED", "GENERATING",
  "CITATION_VALIDATING", "DELIVERING", "REFUSED", "TIMEOUT",
  // Configuration health statuses (lower-case).
  "ok", "warning", "error", "unknown", "skipped",
] as const;

export const ROLE_VALUES = ["owner", "admin", "editor", "member", "viewer"] as const;

export const CAPABILITY_VALUES = [
  "evidence", "wiki", "graph", "relation", "chat", "embedding", "rerank",
  "knowledge_base:read", "knowledge_base:write", "knowledge_base:delete",
  "knowledge_base:manage_members", "tenant:admin", "mcp:write",
] as const;

export const SOURCE_VALUES = ["env", "yaml", "local", "remote", "lexical", "none"] as const;
export const CONNECTOR_TYPE_VALUES = ["http_manifest", "s3", "enterprise_dms", "webdav"] as const;
export const ACL_MODE_VALUES = ["knowledge_base", "external_group_mapping", "source_item_acl"] as const;
export const PROVIDER_KIND_VALUES = ["openai_compatible", "ollama"] as const;

export const API_KEY_STATUS_VALUES = ["active", "expired", "revoked"] as const;

export const MCP_OUTCOME_VALUES = ["ok", "denied", "rate_limited", "timeout", "error"] as const;

export const MCP_TOOLS = [
  { name: "list_knowledge_bases", access: "read" },
  { name: "list_documents", access: "read" },
  { name: "list_folders", access: "read" },
  { name: "list_tags", access: "read" },
  { name: "get_document", access: "read" },
  { name: "get_document_content", access: "read" },
  { name: "get_document_status", access: "read" },
  { name: "search", access: "read" },
  { name: "search_federated", access: "read" },
  { name: "get_citation", access: "read" },
  { name: "list_tables", access: "read" },
  { name: "table_schema", access: "read" },
  { name: "table_query", access: "read" },
  { name: "ask", access: "generate" },
  { name: "upload_document", access: "write" },
  { name: "create_folder", access: "write" },
  { name: "move_documents", access: "write" },
  { name: "create_tag", access: "write" },
  { name: "tag_documents", access: "write" },
  { name: "untag_documents", access: "write" },
  { name: "set_folder_acl", access: "write" },
] as const;

export type McpToolSpec = (typeof MCP_TOOLS)[number];

export const QUEUE_VALUES = ["ingestion", "interactive", "projection", "maintenance"] as const;

export const AUDIT_ACTION_VALUES = [
  "read", "create", "update", "delete", "discard", "login", "manage_members", "purge", "retry", "revoke",
  "rollback", "update_tenant_config", "update_tenant_quota", "write", "cancel", "table_query",
  "add_member", "update_member", "remove_member",
  "model_provider_created", "model_provider_updated", "model_provider_deleted", "model_provider_tested",
  "wiki_retry", "graph_retry", "wiki_cancel", "graph_cancel",
  "embedding_migration_started", "embedding_migration_cutover",
  "embedding_migration_rolled_back", "embedding_migration_cancelled", "embedding_migration_finalized",
  "chunk_edited", "ocr_page_retried", "update_vision_model", "mcp_tool",
  "model_fallback", "model_budget_updated", "model_budget_deleted", "model_budget_warning", "model_budget_blocked",
  "scim_user_created", "scim_user_updated", "scim_user_deactivated", "scim_user_deleted",
  "scim_group_created", "scim_group_updated", "scim_group_deleted",
  "access_review_created", "access_review_confirmed", "access_review_revoked",
  "access_review_exception", "access_review_completed", "access_review_cancelled", "access_review_exported",
  "legal_hold_created", "legal_hold_release_requested", "legal_hold_released",
  "retention_policy_updated", "ediscovery_export_requested", "ediscovery_export_completed",
  "ediscovery_export_link_issued", "ediscovery_export_downloaded", "delete_object",
  "audit_verify", "audit_export", "kms_rotate",
  "dlp_policy_updated", "dlp_policy_deleted", "dlp_masked", "dlp_blocked",
  "egress_policy_updated", "model_egress_blocked", "model_egress_audited", "test",
  "provenance_export", "provenance_snapshot",
  "department_created", "department_updated", "department_deleted",
  "department_member_added", "department_member_removed",
  "local_admin_login", "local_admin_password_changed", "local_admin_bootstrapped", "local_admin_password_reset",
  "local_admin_mfa_reset",
  "mfa_challenge_issued", "mfa_setup_started", "mfa_enrolled", "mfa_disabled",
  "mfa_recovery_codes_regenerated", "mfa_verify",
  "connector_acl_synced",
] as const;

export const AUDIT_RESOURCE_VALUES = [
  "api_key", "chunk", "connector", "dead_letter", "document", "folder", "graph_run", "graph_snapshot",
  "indexing_strategy", "knowledge_base", "path", "retrieval_config", "session", "tag", "tenant", "tenant_config", "wiki_page",
  "embedding_migration", "membership", "model_binding", "model_budget", "model_provider", "pipeline", "upload_session", "table_asset",
  "scim_token", "scim_user", "scim_group",
  "access_review", "access_review_item", "legal_hold", "retention_policy", "ediscovery_export",
  "audit_chain", "kms", "dlp_policy", "egress_policy", "provenance", "department", "user",
] as const;

export const EMBEDDING_MIGRATION_STATUS_VALUES = [
  "pending", "building_index", "reembedding", "verifying", "ready",
  "cutover", "finalized", "rolled_back", "cancelled", "failed",
] as const;

export const TABLE_STORAGE_VALUES = ["full", "sampled", "metadata"] as const;
export const TABLE_PARSE_STATUS_VALUES = [
  "parsed", "truncated", "sampled", "metadata", "skipped", "failed", "partial",
] as const;

export const ACCESS_REVIEW_SEVERITY_VALUES = ["high", "medium", "low"] as const;
export const ACCESS_REVIEW_FINDING_VALUES = [
  "inactive_user", "unused_api_key", "ownerless_kb", "single_owner_tenant",
  "overprivileged_role", "overprivileged_api_key",
] as const;
export const ACCESS_REVIEW_SUBJECT_TYPE_VALUES = [
  "tenant", "knowledge_base", "tenant_member", "kb_member", "folder_acl", "api_key", "scim_token",
] as const;
export const ACCESS_REVIEW_CYCLE_VALUES = ["one_time", "monthly", "quarterly", "semiannual", "annual"] as const;
export const ACCESS_REVIEW_STATUS_VALUES = ["OPEN", "COMPLETED", "CANCELLED"] as const;
export const ACCESS_REVIEW_DECISION_VALUES = ["PENDING", "CONFIRMED", "REVOKED", "EXCEPTION"] as const;
export const ACCESS_REVIEW_ACTION_VALUES = [
  "assign_backup_owner", "reassign_kb_owner", "review_or_revoke_member",
  "review_or_downgrade_role", "review_or_revoke_api_key", "narrow_scope_or_rotate_key",
] as const;

export const LEGAL_HOLD_SCOPE_VALUES = ["tenant", "knowledge_base", "document", "document_version"] as const;
export const LEGAL_HOLD_STATUS_VALUES = ["ACTIVE", "RELEASE_PENDING", "RELEASED"] as const;
export const RETENTION_EXPIRY_ACTION_VALUES = ["delete", "keep_metadata_only"] as const;
export const EDISCOVERY_STATUS_VALUES = ["QUEUED", "RUNNING", "COMPLETED", "FAILED", "EXPIRED"] as const;

export type StatusValue = (typeof STATUS_VALUES)[number];

const STATUS_TONES: Record<string, EnumTone> = {
  RECEIVED: "default",
  STORED: "default",
  PARSING: "warning",
  PARSED: "default",
  NORMALIZING: "warning",
  NORMALIZED: "default",
  CHUNKING: "warning",
  CHUNKED: "default",
  EMBEDDING: "warning",
  EMBEDDED: "default",
  INDEXING: "warning",
  EVIDENCE_READY: "success",
  PARENT: "default",
  STALE: "error",
  FAILED: "error",
  CANCELLED: "error",
  PENDING: "warning",
  PROCESSING: "warning",
  RUNNING: "warning",
  SUCCEEDED: "success",
  RETRYING: "warning",
  RESOLVED: "success",
  DISCARDED: "error",
  DEAD: "error",
  WIKI_PENDING: "warning",
  WIKI_GENERATING: "warning",
  WIKI_READY: "success",
  FAILED_WIKI: "error",
  RETRY_WIKI: "warning",
  RELATION_PENDING: "warning",
  RELATION_EXTRACTING: "warning",
  RELATION_READY: "success",
  FAILED_RELATION: "error",
  RETRY_RELATION: "warning",
  APPROVED: "success",
  REJECTED: "error",
  DRAFT: "default",
  PUBLISHED: "success",
  REVIEW_REQUIRED: "warning",
  ARCHIVED: "default",
  ACTIVE: "success",
  BUILDING: "warning",
  PENDING_REVIEW: "warning",
  SUPERSEDED: "error",
  PARTIAL: "warning",
  TOMBSTONED: "error",
  KNOWLEDGE_READY: "success",
  KNOWLEDGE_PARTIAL: "warning",
  QUEUED: "warning",
  COMPLETED: "success",
  AUTHORIZED: "default",
  PLANNED: "default",
  RETRIEVING: "warning",
  GROUNDED: "success",
  GENERATING: "warning",
  CITATION_VALIDATING: "warning",
  DELIVERING: "warning",
  REFUSED: "error",
  TIMEOUT: "error",
  ok: "success",
  warning: "warning",
  error: "error",
  unknown: "default",
  skipped: "default",
};

const EMBEDDING_MIGRATION_TONES: Record<string, EnumTone> = {
  pending: "warning",
  building_index: "warning",
  reembedding: "warning",
  verifying: "warning",
  ready: "success",
  cutover: "success",
  finalized: "default",
  rolled_back: "warning",
  cancelled: "default",
  failed: "error",
};

export function embeddingMigrationStatusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "embedding_migration_status", status);
}

export function embeddingMigrationStatusTone(status: string): EnumTone {
  return EMBEDDING_MIGRATION_TONES[status] ?? "default";
}

export function tableStorageLabel(t: TFunction, value: string): string {
  return enumLabel(t, "table_storage", value);
}

export function tableParseStatusLabel(t: TFunction, value: string): string {
  return enumLabel(t, "table_parse_status", value);
}

export function tableMaterializeLabel(t: TFunction, value: string): string {
  return enumLabel(t, "table_materialize", value || "missing");
}

export function tableMaterializeTone(value: string): EnumTone {
  switch (value) {
    case "ready":
      return "success";
    case "partial":
      return "warning";
    case "failed":
      return "error";
    default:
      return "default";
  }
}

export function enumLabelKey(group: EnumGroup, value: string): string {
  if (group === "capability") {
    return `enum.capability.${value.replace(/[:.]/g, "_")}`;
  }
  return `enum.${group}.${value}`;
}

export function enumLabel(t: TFunction, group: EnumGroup, value: string): string {
  return t(enumLabelKey(group, value), { defaultValue: value });
}

export function statusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "status", status);
}

const DOCUMENT_STATUS_GROUPS: Record<string, string> = {
  RECEIVED: "pending",
  STORED: "pending",
  PENDING: "pending",
  QUEUED: "pending",
  PARSING: "processing",
  PARSED: "processing",
  NORMALIZING: "processing",
  NORMALIZED: "processing",
  CHUNKING: "processing",
  CHUNKED: "processing",
  EMBEDDING: "processing",
  EMBEDDED: "processing",
  INDEXING: "processing",
  PROCESSING: "processing",
  RUNNING: "processing",
  RETRYING: "processing",
  EVIDENCE_READY: "ready",
  ACTIVE: "ready",
  KNOWLEDGE_READY: "ready",
  SUCCEEDED: "ready",
  COMPLETED: "ready",
  FAILED: "failed",
  FAILED_WIKI: "failed",
  FAILED_RELATION: "failed",
  DEAD: "failed",
  CANCELLED: "cancelled",
  STALE: "stale",
};

export function documentStatusGroup(status: string): string {
  return DOCUMENT_STATUS_GROUPS[status] ?? "";
}

export function documentStatusLabel(t: TFunction, status: string): string {
  const group = documentStatusGroup(status);
  return group ? t(`document.summary.${group}`) : statusLabel(t, status);
}

export function documentStatusTone(status: string): EnumTone {
  switch (documentStatusGroup(status)) {
    case "ready":
      return "success";
    case "failed":
    case "cancelled":
      return "error";
    case "pending":
    case "processing":
      return "warning";
    default:
      return "default";
  }
}

export function documentStageLabel(t: TFunction, stage: string): string {
  return t(`document.stageNames.${stage}`, { defaultValue: stage });
}

const DOCUMENT_FAILURE_KEYS: Record<string, string> = {
  unsupported_scanned_pdf: "document.failures.scannedPdf",
  unsupported_legacy_office: "document.failures.legacyOffice",
  unsupported_corrupt_document: "document.failures.corrupt",
  encrypted_document: "document.failures.encrypted",
  unsupported_wps_binary: "document.failures.unsupportedWpsBinary",
  document_too_complex: "document.failures.tooComplex",
  file_too_large: "document.failures.tooLarge",
  unsupported_mime_type: "document.failures.unsupportedMime",
  empty_document: "document.failures.empty",
  ocr_unavailable: "document.failures.ocrUnavailable",
  parser_error: "document.failures.parser",
};

export function documentFailureText(t: TFunction, code?: string): string {
  return t((code && DOCUMENT_FAILURE_KEYS[code]) || "document.failures.generic");
}

const OCR_SKIP_REASON_KEYS: Record<string, string> = {
  ocr_timeout: "indexCoverage.ocrSkip_ocr_timeout",
  ocr_error: "indexCoverage.ocrSkip_ocr_error",
  ocr_budget_exhausted: "indexCoverage.ocrSkip_ocr_budget_exhausted",
  vision_unavailable: "indexCoverage.ocrSkip_vision_unavailable",
  page_too_large: "indexCoverage.ocrSkip_page_too_large",
  render_failed: "indexCoverage.ocrSkip_render_failed",
  ocr_not_requested: "indexCoverage.ocrSkip_ocr_not_requested",
};

export function ocrSkipReasonLabel(t: TFunction, reason?: string): string {
  if (!reason) return "-";
  const key = OCR_SKIP_REASON_KEYS[reason];
  return key ? t(key) : reason;
}

const ANSWER_FAILURE_KEYS: Record<string, string> = {
  insufficient_evidence: "chat.failures.insufficientEvidence",
  citation_rejected: "chat.failures.citationRejected",
  ungrounded_answer: "chat.failures.ungrounded",
  model_error: "chat.failures.modelError",
  timeout: "chat.failures.timeout",
  client_disconnected: "chat.failures.disconnected",
  cancelled: "chat.failures.cancelled",
  worker_lost: "chat.failures.interrupted",
  worker_error: "chat.failures.workerError",
  queue_unavailable: "chat.failures.queueUnavailable",
  job_invalid: "chat.failures.invalid",
  forbidden: "chat.failures.forbidden",
};

export function answerFailureText(t: TFunction, code?: string): string {
  return t((code && ANSWER_FAILURE_KEYS[code]) || "chat.failures.generic");
}

export function roleLabel(t: TFunction, role: string): string {
  return enumLabel(t, "role", role);
}

export function capabilityLabel(t: TFunction, capability: string): string {
  return enumLabel(t, "capability", capability);
}

export function sourceLabel(t: TFunction, source: string): string {
  return enumLabel(t, "source", source);
}

export function connectorTypeLabel(t: TFunction, connectorType: string): string {
  return enumLabel(t, "connector_type", connectorType);
}

export function aclModeLabel(t: TFunction, aclMode: string): string {
  return enumLabel(t, "acl_mode", aclMode || "knowledge_base");
}

export function providerKindLabel(t: TFunction, kind: string): string {
  return enumLabel(t, "provider_kind", kind);
}

export function apiKeyStatusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "api_key_status", status);
}

export function mcpOutcomeLabel(t: TFunction, outcome: string): string {
  return enumLabel(t, "mcp_outcome", outcome);
}

export function mcpOutcomeTone(outcome: string): EnumTone {
  switch (outcome) {
    case "ok":
      return "success";
    case "rate_limited":
      return "warning";
    case "denied":
    case "timeout":
    case "error":
      return "error";
    default:
      return "default";
  }
}

export function queueLabel(t: TFunction, queue: string): string {
  return enumLabel(t, "queue", queue);
}

export function toneColor(tone: EnumTone): string {
  switch (tone) {
    case "success":
      return "green";
    case "warning":
      return "orange";
    case "error":
      return "red";
    default:
      return "default";
  }
}

export function auditActionLabel(t: TFunction, action: string): string {
  return enumLabel(t, "audit_action", action);
}

export function auditResourceLabel(t: TFunction, resource: string): string {
  return enumLabel(t, "audit_resource", resource);
}

export function statusTone(status: string): EnumTone {
  return STATUS_TONES[status] ?? "default";
}

export function accessReviewSeverityLabel(t: TFunction, severity: string): string {
  return enumLabel(t, "access_review_severity", severity);
}

export function accessReviewFindingLabel(t: TFunction, category: string): string {
  return enumLabel(t, "access_review_finding", category);
}

export function accessReviewSubjectTypeLabel(t: TFunction, subjectType: string): string {
  return enumLabel(t, "access_review_subject_type", subjectType);
}

export function accessReviewCycleLabel(t: TFunction, cycle: string): string {
  return enumLabel(t, "access_review_cycle", cycle);
}

export function accessReviewStatusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "access_review_status", status);
}

export function accessReviewDecisionLabel(t: TFunction, decision: string): string {
  return enumLabel(t, "access_review_decision", decision);
}

export function accessReviewActionLabel(t: TFunction, action: string): string {
  return enumLabel(t, "access_review_action", action);
}

export function accessReviewGrantRoleLabel(t: TFunction, role: string): string {
  if (role === "api_key" || role === "scim_token") {
    return accessReviewSubjectTypeLabel(t, role);
  }
  return roleLabel(t, role);
}

export function legalHoldScopeLabel(t: TFunction, scope: string): string {
  return enumLabel(t, "legal_hold_scope", scope);
}

export function legalHoldStatusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "legal_hold_status", status);
}

export function retentionExpiryActionLabel(t: TFunction, action: string): string {
  return enumLabel(t, "retention_expiry_action", action);
}

export function ediscoveryStatusLabel(t: TFunction, status: string): string {
  return enumLabel(t, "ediscovery_status", status);
}
