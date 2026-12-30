import type { TFunction } from "i18next";
import type {
  ACLMappingConfig,
  Connector,
  ConnectorConfig,
  ConnectorCreateRequest,
  ConnectorTypeInfo,
  ConnectorUpdateRequest,
  CredentialInput,
  DMSFieldMap,
  EnterpriseDMSConfig,
  ExternalACLRule,
  PathACLRule,
  SourceACLPrincipal,
} from "../../../api/types";
import { FOLDER_ROOT } from "../../../components/FolderTree";
import { ACL_MODE_VALUES, CONNECTOR_TYPE_VALUES } from "../../../utils/enums";

export type DataSourceSettingsProps = {
  knowledgeBaseId: string;
  knowledgeBaseName?: string;
  canOperate: boolean;
};

export type ACLMode = (typeof ACL_MODE_VALUES)[number];
export type DMSPreset = "generic_rest" | "weaver_oa" | "landray_oa" | "documentum_rest";
export type CredentialChoice = "keep" | "none" | "bearer" | "basic" | "header" | "s3_static";
export type PrincipalType = "user" | "department" | "group";

export type PrincipalOption = {
  value: string;
  label: string;
};

export const BUILTIN_CONNECTOR_SET = new Set<string>(CONNECTOR_TYPE_VALUES);
export const DMS_PRESETS: DMSPreset[] = ["generic_rest", "weaver_oa", "landray_oa", "documentum_rest"];
export const CREDENTIAL_ORDER: CredentialChoice[] = ["none", "bearer", "basic", "header", "s3_static"];
export const DEFAULT_MAX_ITEMS_PER_RUN = 500;
export const MAX_ITEMS_PER_RUN_LIMIT = 5000;

export type ACLRuleFormRow = {
  externalKey?: string;
  principalType?: PrincipalType;
  principalId?: string;
  role?: "viewer" | "editor";
};

export type PathRuleFormRow = {
  pathPrefix?: string;
  externalKeysCsv?: string;
  principals?: SourceACLPrincipal[];
};

export type FormState = {
  name: string;
  type: string;
  enabled: boolean;
  syncIntervalSeconds: number;
  requestsPerSecond: number;
  maxItemsPerRun: number;
  targetFolderId: string;
  targetTagNames: string;
  // http_manifest
  manifestUrl: string;
  // s3
  s3Endpoint: string;
  s3Region: string;
  s3Bucket: string;
  s3Prefix: string;
  s3UseTls: boolean;
  s3ForcePathStyle: boolean;
  s3IncludeExtensions: string;
  s3ExcludePrefixes: string;
  s3SkipUnsupportedFiles: boolean;
  // enterprise_dms
  dmsPreset: DMSPreset;
  dmsBaseUrl: string;
  dmsListPath: string;
  dmsPaginationMode: string;
  dmsPageSize: number;
  dmsMaxPages: number;
  dmsDownloadUrlTemplate: string;
  dmsSkipUnsupportedFiles: boolean;
  dmsAclGroupsField: string;
  dmsAclDepartmentsField: string;
  dmsAclUsersField: string;
  dmsAclPrincipalsField: string;
  // webdav
  webdavBaseUrl: string;
  webdavRootPath: string;
  webdavMaxDepth: number;
  webdavIncludeExtensions: string;
  webdavExcludePrefixes: string;
  webdavSkipUnsupportedFiles: boolean;
  // external plugin
  pluginConfigJson: string;
  // D4 ACL mapping
  aclMode: ACLMode;
  aclDefaultRole: "viewer" | "editor";
  aclAutoMatchExternalKeys: boolean;
  aclAllowEmailAutoMatch: boolean;
  aclFallbackToDefaultAcl: boolean;
  aclRules: ACLRuleFormRow[];
  aclPathRules: PathRuleFormRow[];
  // write-only credential
  credentialChoice: CredentialChoice;
  credToken: string;
  credUsername: string;
  credPassword: string;
  credHeaderName: string;
  credAccessKey: string;
  credSecretKey: string;
  credSessionToken: string;
};

const SECRET_KEY_PATTERN = /(password|passwd|token|secret|api[_-]?key|private[_-]?key|authorization)/i;

export function isExternalPluginType(type: string, typeInfo?: ConnectorTypeInfo): boolean {
  return typeInfo ? !typeInfo.builtin : !BUILTIN_CONNECTOR_SET.has(type);
}

export function parseCSVList(raw?: string): string[] | undefined {
  if (!raw) return undefined;
  const items = raw
    .split(",")
    .map((entry) => entry.trim())
    .filter(Boolean);
  return items.length > 0 ? items : undefined;
}

export function joinCSVList(items?: string[]): string {
  return items && items.length > 0 ? items.join(", ") : "";
}

export function parsePluginConfigObject(raw?: string): Record<string, unknown> | undefined {
  const trimmed = (raw ?? "").trim();
  if (!trimmed) return undefined;
  const parsed: unknown = JSON.parse(trimmed);
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("pluginConfig must be a JSON object");
  }
  return parsed as Record<string, unknown>;
}

export function findSuspiciousSecretKeys(raw?: string): string[] {
  let obj: Record<string, unknown> | undefined;
  try {
    obj = parsePluginConfigObject(raw);
  } catch {
    return [];
  }
  if (!obj) return [];
  const matches = new Set<string>();
  const walk = (node: unknown, prefix: string, depth: number) => {
    if (depth > 6 || !node || typeof node !== "object") return;
    if (Array.isArray(node)) {
      for (const item of node) walk(item, prefix, depth + 1);
      return;
    }
    for (const [key, value] of Object.entries(node as Record<string, unknown>)) {
      const path = prefix ? `${prefix}.${key}` : key;
      if (SECRET_KEY_PATTERN.test(key)) {
        matches.add(path);
      }
      walk(value, path, depth + 1);
    }
  };
  walk(obj, "", 0);
  return Array.from(matches);
}

export function normalizeACLMode(raw?: string): ACLMode {
  if (raw === "external_group_mapping" || raw === "source_item_acl") return raw;
  return "knowledge_base";
}

export function effectiveAclLabel(t: TFunction, value?: string): string {
  if (!value) return "-";
  return t(`dataSource.effectiveAclValues.${value}`, { defaultValue: value });
}

export function defaultFormState(connector?: Connector): FormState {
  const cfg = connector?.config;
  const type = connector?.type || "http_manifest";
  const defaultCred: CredentialChoice = connector
    ? (connector.hasCredential ? "keep" : "none")
    : (type === "s3" ? "s3_static" : "none");
  const aclMapping = cfg?.aclMapping;
  const dms = cfg?.enterpriseDms;
  const fieldMap = dms?.fieldMap;

  return {
    name: connector?.name ?? "",
    type,
    enabled: connector?.enabled ?? true,
    syncIntervalSeconds: connector?.syncIntervalSeconds ?? 3600,
    requestsPerSecond: cfg?.requestsPerSecond ?? 5,
    maxItemsPerRun: cfg?.maxItemsPerRun ?? DEFAULT_MAX_ITEMS_PER_RUN,
    targetFolderId: cfg?.targetFolderId || FOLDER_ROOT,
    targetTagNames: joinCSVList(cfg?.targetTagNames),
    manifestUrl: cfg?.manifestUrl ?? "",
    s3Endpoint: cfg?.s3?.endpoint ?? "",
    s3Region: cfg?.s3?.region ?? "us-east-1",
    s3Bucket: cfg?.s3?.bucket ?? "",
    s3Prefix: cfg?.s3?.prefix ?? "",
    s3UseTls: cfg?.s3?.useTls ?? true,
    s3ForcePathStyle: cfg?.s3?.forcePathStyle ?? true,
    s3IncludeExtensions: joinCSVList(cfg?.s3?.includeExtensions),
    s3ExcludePrefixes: joinCSVList(cfg?.s3?.excludePrefixes),
    s3SkipUnsupportedFiles: cfg?.s3?.skipUnsupportedFiles ?? true,
    dmsPreset: (dms?.preset as DMSPreset) || "generic_rest",
    dmsBaseUrl: dms?.baseUrl ?? "",
    dmsListPath: dms?.listPath ?? "/api/documents",
    dmsPaginationMode: dms?.paginationMode ?? "cursor",
    dmsPageSize: dms?.pageSize ?? 100,
    dmsMaxPages: dms?.maxPages ?? 50,
    dmsDownloadUrlTemplate: dms?.downloadUrlTemplate ?? "",
    dmsSkipUnsupportedFiles: dms?.skipUnsupportedFiles ?? true,
    dmsAclGroupsField: fieldMap?.aclGroupsField ?? "",
    dmsAclDepartmentsField: fieldMap?.aclDepartmentsField ?? "",
    dmsAclUsersField: fieldMap?.aclUsersField ?? "",
    dmsAclPrincipalsField: fieldMap?.aclPrincipalsField ?? "",
    webdavBaseUrl: cfg?.webdav?.baseUrl ?? "",
    webdavRootPath: cfg?.webdav?.rootPath ?? "/",
    webdavMaxDepth: cfg?.webdav?.maxDepth ?? 8,
    webdavIncludeExtensions: joinCSVList(cfg?.webdav?.includeExtensions),
    webdavExcludePrefixes: joinCSVList(cfg?.webdav?.excludePrefixes),
    webdavSkipUnsupportedFiles: cfg?.webdav?.skipUnsupportedFiles ?? true,
    pluginConfigJson: cfg?.pluginConfig && Object.keys(cfg.pluginConfig).length > 0
      ? JSON.stringify(cfg.pluginConfig, null, 2)
      : "",
    aclMode: normalizeACLMode(cfg?.aclMode),
    aclDefaultRole: aclMapping?.defaultRole === "editor" ? "editor" : "viewer",
    aclAutoMatchExternalKeys: aclMapping?.autoMatchExternalKeys ?? true,
    aclAllowEmailAutoMatch: aclMapping?.allowEmailAutoMatch ?? false,
    aclFallbackToDefaultAcl: aclMapping?.fallbackToDefaultAcl ?? false,
    aclRules: (aclMapping?.rules ?? []).map((rule) => ({
      externalKey: rule.externalKey ?? "",
      principalType: (rule.principalType as PrincipalType) || "department",
      principalId: rule.principalId ?? "",
      role: rule.role === "editor" ? "editor" : "viewer",
    })),
    aclPathRules: (aclMapping?.pathRules ?? []).map((rule) => ({
      pathPrefix: rule.pathPrefix ?? "",
      externalKeysCsv: joinCSVList(rule.externalKeys),
      ...(rule.principals && rule.principals.length > 0 ? { principals: rule.principals } : {}),
    })),
    credentialChoice: defaultCred,
    credToken: "",
    credUsername: "",
    credPassword: "",
    credHeaderName: "X-API-Key",
    credAccessKey: "",
    credSecretKey: "",
    credSessionToken: "",
  };
}

export function buildACLMapping(values: FormState): ACLMappingConfig | undefined {
  if (values.aclMode === "knowledge_base") return undefined;
  const rules: ExternalACLRule[] = (values.aclRules ?? [])
    .map((row) => ({
      externalKey: (row.externalKey ?? "").trim(),
      principalType: (row.principalType || "department") as PrincipalType,
      principalId: (row.principalId ?? "").trim(),
      ...(values.aclMode === "external_group_mapping" ? { role: row.role || "viewer" } : {}),
    }))
    .filter((row) => row.externalKey.length > 0 && row.principalId.length > 0);

  const pathRules: PathACLRule[] = (values.aclPathRules ?? [])
    .map((row) => {
      const pathPrefix = (row.pathPrefix ?? "").trim();
      const externalKeys = parseCSVList(row.externalKeysCsv);
      const principals = row.principals && row.principals.length > 0 ? row.principals : undefined;
      return {
        pathPrefix,
        ...(externalKeys ? { externalKeys } : {}),
        ...(principals ? { principals } : {}),
      };
    })
    .filter((row) => row.pathPrefix.length > 0 && ((row.externalKeys?.length ?? 0) > 0 || (row.principals?.length ?? 0) > 0));

  return {
    ...(values.aclMode === "external_group_mapping" ? { defaultRole: values.aclDefaultRole } : {}),
    autoMatchExternalKeys: values.aclAutoMatchExternalKeys,
    allowEmailAutoMatch: values.aclAllowEmailAutoMatch,
    fallbackToDefaultAcl: values.aclFallbackToDefaultAcl,
    ...(rules.length > 0 ? { rules } : {}),
    ...(pathRules.length > 0 ? { pathRules } : {}),
  };
}

function buildDMSFieldMap(values: FormState, existing?: DMSFieldMap): DMSFieldMap | undefined {
  const merged: DMSFieldMap = { ...(existing ?? {}) };
  const applyField = (
    key: "aclGroupsField" | "aclDepartmentsField" | "aclUsersField" | "aclPrincipalsField",
    raw: string | undefined,
  ) => {
    const trimmed = (raw ?? "").trim();
    if (trimmed) {
      merged[key] = trimmed;
    } else {
      delete merged[key];
    }
  };
  applyField("aclGroupsField", values.dmsAclGroupsField);
  applyField("aclDepartmentsField", values.dmsAclDepartmentsField);
  applyField("aclUsersField", values.dmsAclUsersField);
  applyField("aclPrincipalsField", values.dmsAclPrincipalsField);
  return Object.keys(merged).length > 0 ? merged : undefined;
}

export function buildConnectorConfig(values: FormState, existing?: ConnectorConfig): ConnectorConfig {
  const targetFolderId = values.targetFolderId && values.targetFolderId !== FOLDER_ROOT
    ? values.targetFolderId
    : undefined;
  const targetTagNames = parseCSVList(values.targetTagNames);
  const aclMapping = buildACLMapping(values);
  const base: ConnectorConfig = {
    requestsPerSecond: values.requestsPerSecond || undefined,
    maxItemsPerRun: values.maxItemsPerRun || undefined,
    targetFolderId,
    targetTagNames: targetTagNames && targetTagNames.length > 0 ? targetTagNames : undefined,
    aclMode: values.aclMode,
    ...(aclMapping ? { aclMapping } : {}),
  };
  switch (values.type) {
    case "http_manifest":
      return {
        ...base,
        manifestUrl: (values.manifestUrl ?? "").trim(),
      };
    case "s3":
      return {
        ...base,
        s3: {
          endpoint: (values.s3Endpoint ?? "").trim(),
          region: (values.s3Region ?? "").trim() || undefined,
          bucket: (values.s3Bucket ?? "").trim(),
          prefix: (values.s3Prefix ?? "").trim() || undefined,
          useTls: values.s3UseTls,
          forcePathStyle: values.s3ForcePathStyle,
          includeExtensions: parseCSVList(values.s3IncludeExtensions),
          excludePrefixes: parseCSVList(values.s3ExcludePrefixes),
          skipUnsupportedFiles: values.s3SkipUnsupportedFiles,
        },
      };
    case "enterprise_dms": {
      const existingDms = existing?.enterpriseDms;
      const fieldMap = buildDMSFieldMap(values, existingDms?.fieldMap);
      const enterpriseDms: EnterpriseDMSConfig = {
        ...(existingDms ?? {}),
        preset: values.dmsPreset,
        baseUrl: (values.dmsBaseUrl ?? "").trim(),
        listPath: (values.dmsListPath ?? "").trim() || undefined,
        paginationMode: values.dmsPaginationMode || undefined,
        pageSize: values.dmsPageSize || undefined,
        maxPages: values.dmsMaxPages || undefined,
        downloadUrlTemplate: (values.dmsDownloadUrlTemplate ?? "").trim() || undefined,
        skipUnsupportedFiles: values.dmsSkipUnsupportedFiles,
      };
      if (fieldMap) {
        enterpriseDms.fieldMap = fieldMap;
      } else {
        delete enterpriseDms.fieldMap;
      }
      return {
        ...base,
        enterpriseDms,
      };
    }
    case "webdav":
      return {
        ...base,
        webdav: {
          baseUrl: (values.webdavBaseUrl ?? "").trim(),
          rootPath: (values.webdavRootPath ?? "").trim() || "/",
          maxDepth: values.webdavMaxDepth || undefined,
          includeExtensions: parseCSVList(values.webdavIncludeExtensions),
          excludePrefixes: parseCSVList(values.webdavExcludePrefixes),
          skipUnsupportedFiles: values.webdavSkipUnsupportedFiles,
        },
      };
    default: {
      const pluginConfig = parsePluginConfigObject(values.pluginConfigJson);
      return {
        ...base,
        ...(pluginConfig ? { pluginConfig } : {}),
      };
    }
  }
}

export function buildCredentialInput(values: FormState): CredentialInput | undefined {
  switch (values.credentialChoice) {
    case "keep":
      return undefined;
    case "none":
      return { type: "none" };
    case "bearer":
      return { type: "bearer", token: (values.credToken ?? "").trim() };
    case "basic":
      return { type: "basic", username: (values.credUsername ?? "").trim(), password: values.credPassword ?? "" };
    case "header":
      return { type: "header", headerName: (values.credHeaderName ?? "").trim(), token: (values.credToken ?? "").trim() };
    case "s3_static":
      return {
        type: "s3_static",
        accessKey: (values.credAccessKey ?? "").trim(),
        secretKey: values.credSecretKey ?? "",
        sessionToken: (values.credSessionToken ?? "").trim() || undefined,
      };
    default:
      return undefined;
  }
}

export function buildConnectorPayload(values: FormState, existing: Connector): ConnectorUpdateRequest;
export function buildConnectorPayload(values: FormState, existing?: undefined): ConnectorCreateRequest;
export function buildConnectorPayload(
  values: FormState,
  existing?: Connector,
): ConnectorCreateRequest | ConnectorUpdateRequest {
  const config = buildConnectorConfig(values, existing?.config);
  const credential = buildCredentialInput(values);
  if (existing) {
    const body: ConnectorUpdateRequest = {
      name: (values.name ?? "").trim(),
      enabled: values.enabled,
      syncIntervalSeconds: values.syncIntervalSeconds,
      config,
      ...(credential ? { credential } : {}),
    };
    return body;
  }
  const body: ConnectorCreateRequest = {
    name: (values.name ?? "").trim(),
    type: values.type,
    enabled: values.enabled,
    syncIntervalSeconds: values.syncIntervalSeconds,
    config,
    ...(credential ? { credential } : {}),
  };
  return body;
}

export function connectorEndpointSummary(connector: Connector, typeInfo?: ConnectorTypeInfo): string {
  const cfg = connector.config;
  switch (connector.type) {
    case "http_manifest":
      return cfg?.manifestUrl || "-";
    case "s3": {
      const s3 = cfg?.s3;
      if (!s3) return "-";
      const prefix = s3.prefix ? `/${s3.prefix.replace(/^\/+/, "")}` : "";
      return `s3://${s3.bucket ?? ""}${prefix} (${s3.endpoint ?? ""})`;
    }
    case "enterprise_dms": {
      const dms = cfg?.enterpriseDms;
      if (!dms) return "-";
      const base = (dms.baseUrl ?? "").replace(/\/+$/, "");
      const path = dms.listPath ?? "";
      return `${base}${path}`;
    }
    case "webdav": {
      const dav = cfg?.webdav;
      if (!dav) return "-";
      const base = (dav.baseUrl ?? "").replace(/\/+$/, "");
      const root = dav.rootPath ?? "/";
      return `${base}${root}`;
    }
    default: {
      if (cfg?.pluginConfig && Object.keys(cfg.pluginConfig).length > 0) {
        const serialized = JSON.stringify(cfg.pluginConfig);
        return serialized.length > 120 ? `${serialized.slice(0, 117)}...` : serialized;
      }
      return typeInfo?.displayName || connector.type;
    }
  }
}
