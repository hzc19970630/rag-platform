import { App, Button, Input, Space, Tag, Typography } from "antd";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { apiBase } from "../../api/client";
import type { KnowledgeBase } from "../../api/types";
import type { IssuedKey } from "./McpKeysCard";

export const MCP_PROBE_TIMEOUT_MS = 15_000;

type SelfCheckKey = "key" | "documents" | "search" | "remote";
type SelfCheckStatus = "running" | "ok" | "error" | "skipped";

type SelfCheckResult = {
  key: SelfCheckKey;
  status: SelfCheckStatus;
  detail: string;
  ms?: number;
};

export function evidenceCount(body: unknown): number {
  const payload = body as { evidence?: { items?: unknown[] }; items?: unknown[] } | undefined;
  const items = payload?.evidence?.items ?? payload?.items;
  return Array.isArray(items) ? items.length : 0;
}

function extractAllowedTools(body: unknown): string[] {
  const payload = body as { principal?: { allowedMcpTools?: unknown } } | undefined;
  const raw = payload?.principal?.allowedMcpTools;
  return Array.isArray(raw) ? raw.filter((item): item is string => typeof item === "string") : [];
}

export type McpDiagnosticsCardProps = {
  knowledgeBases: KnowledgeBase[];
  knowledgeBaseIds: string[];
  issued?: IssuedKey;
};

export function McpDiagnosticsCard({ knowledgeBases, knowledgeBaseIds, issued }: McpDiagnosticsCardProps) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const [pastedKey, setPastedKey] = useState("");
  const [checking, setChecking] = useState(false);
  const [checks, setChecks] = useState<SelfCheckResult[]>([]);
  const mounted = useRef(true);
  const selfCheckController = useRef<AbortController | null>(null);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      selfCheckController.current?.abort();
      selfCheckController.current = null;
    };
  }, []);

  useEffect(() => {
    selfCheckController.current?.abort();
    selfCheckController.current = null;
    setChecking(false);
    setChecks([]);
    setPastedKey("");
  }, [issued?.token]);

  function updateCheck(key: SelfCheckKey, patch: Partial<SelfCheckResult>) {
    setChecks((previous) => previous.map((item) => (item.key === key ? { ...item, ...patch } : item)));
  }

  function skipAfter(index: number) {
    setChecks((previous) => previous.map((item, position) => (
      position > index ? { ...item, status: "skipped", detail: t("mcp.checkSkipped") } : item
    )));
  }

  function checkHint(status: number): string {
    if (status === 401) return t("mcp.check401");
    if (status === 403) return t("mcp.check403");
    if (status === 409) return t("mcp.check409");
    return "";
  }

  async function probe(path: string, token: string, parentSignal: AbortSignal, init?: RequestInit) {
    const started = performance.now();
    const controller = new AbortController();
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, MCP_PROBE_TIMEOUT_MS);
    const onParentAbort = () => controller.abort();
    if (parentSignal.aborted) {
      clearTimeout(timer);
      return { ok: false, aborted: true, status: 0, ms: 0, detail: "", body: undefined };
    }
    parentSignal.addEventListener("abort", onParentAbort, { once: true });
    try {
      const response = await fetch(`${apiBase}${path}`, {
        ...init,
        signal: controller.signal,
        credentials: "omit",
        headers: {
          Authorization: `Bearer ${token}`,
          "Content-Type": "application/json",
          ...(init?.headers ?? {}),
        },
      });
      const ms = Math.round(performance.now() - started);
      let body: unknown;
      try {
        body = await response.clone().json();
      } catch {
        body = undefined;
      }
      if (response.ok) return { ok: true, aborted: false, status: response.status, ms, detail: `HTTP ${response.status}`, body };
      const error = body as { error?: string; message?: string } | undefined;
      const detail = [error?.error, error?.message].filter(Boolean).join(": ") || `HTTP ${response.status}`;
      return { ok: false, aborted: false, status: response.status, ms, detail: `${detail} ${checkHint(response.status)}`.trim(), body };
    } catch {
      const ms = Math.round(performance.now() - started);
      if (parentSignal.aborted) {
        return { ok: false, aborted: true, status: 0, ms: 0, detail: "", body: undefined };
      }
      return {
        ok: false,
        aborted: false,
        status: 0,
        ms,
        detail: timedOut ? t("errors.timeout") : t("mcp.checkNetworkError"),
        body: undefined,
      };
    } finally {
      clearTimeout(timer);
      parentSignal.removeEventListener("abort", onParentAbort);
    }
  }

  async function probeRemoteMcp(token: string, parentSignal: AbortSignal) {
    const started = performance.now();
    const controller = new AbortController();
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, MCP_PROBE_TIMEOUT_MS);
    const onParentAbort = () => controller.abort();
    if (parentSignal.aborted) {
      clearTimeout(timer);
      return { ok: false, aborted: true, skipped: false, ms: 0, detail: "" };
    }
    parentSignal.addEventListener("abort", onParentAbort, { once: true });
    try {
      const response = await fetch(`${apiBase}/mcp`, {
        method: "POST",
        signal: controller.signal,
        credentials: "omit",
        headers: {
          Authorization: `Bearer ${token}`,
          "Content-Type": "application/json",
          Accept: "application/json, text/event-stream",
        },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 1,
          method: "initialize",
          params: {
            protocolVersion: "2025-03-26",
            capabilities: {},
            clientInfo: { name: "rag-workbench-self-check", version: "1.0" },
          },
        }),
      });
      const ms = Math.round(performance.now() - started);
      const sessionId = response.headers.get("Mcp-Session-Id");
      if (sessionId) {
        const cleanupController = new AbortController();
        const cleanupTimer = setTimeout(() => cleanupController.abort(), 5_000);
        void fetch(`${apiBase}/mcp`, {
          method: "DELETE",
          signal: cleanupController.signal,
          credentials: "omit",
          headers: { Authorization: `Bearer ${token}`, "Mcp-Session-Id": sessionId },
        }).catch(() => undefined).finally(() => clearTimeout(cleanupTimer));
      }
      if (response.status === 404) {
        return { ok: true, aborted: false, skipped: true, ms, detail: t("mcp.checkRemoteDisabled") };
      }
      if (!response.ok) {
        return { ok: false, aborted: false, skipped: false, ms, detail: `HTTP ${response.status} ${checkHint(response.status)}`.trim() };
      }
      const rawText = await response.text();
      const match = rawText.match(/"protocolVersion"\s*:\s*"([^"]+)"/);
      return { ok: true, aborted: false, skipped: false, ms, detail: t("mcp.checkRemoteOk", { protocol: match?.[1] ?? "2025-03-26" }) };
    } catch {
      const ms = Math.round(performance.now() - started);
      if (parentSignal.aborted) {
        return { ok: false, aborted: true, skipped: false, ms: 0, detail: "" };
      }
      return {
        ok: false,
        aborted: false,
        skipped: false,
        ms,
        detail: timedOut ? t("errors.timeout") : t("mcp.checkNetworkError"),
      };
    } finally {
      clearTimeout(timer);
      parentSignal.removeEventListener("abort", onParentAbort);
    }
  }

  async function runSelfCheck(token: string, kbIds: string[]) {
    if (kbIds.length === 0) {
      message.warning(t("mcp.selectKnowledgeBaseFirst"));
      return;
    }
    const trimmed = token.trim();
    if (!trimmed) {
      message.warning(t("mcp.pasteKeyFirst"));
      return;
    }
    selfCheckController.current?.abort();
    const controller = new AbortController();
    selfCheckController.current = controller;
    const isActive = () => mounted.current && !controller.signal.aborted && selfCheckController.current === controller;
    setChecking(true);
    setChecks([
      { key: "key", status: "running", detail: "" },
      { key: "documents", status: "running", detail: "" },
      { key: "search", status: "running", detail: "" },
      { key: "remote", status: "running", detail: "" },
    ]);
    try {
      const me = await probe("/me", trimmed, controller.signal);
      if (!isActive() || me.aborted) return;
      updateCheck("key", { status: me.ok ? "ok" : "error", detail: me.detail, ms: me.ms });
      if (!me.ok) {
        skipAfter(0);
        return;
      }
      const allowedTools = extractAllowedTools(me.body);

      if (allowedTools.length > 0 && !allowedTools.includes("list_documents")) {
        updateCheck("documents", { status: "skipped", detail: t("mcp.checkToolDisabled", { tool: "list_documents" }) });
      } else {
        let documentsOk = true;
        let documentsDetail = t("mcp.checkDocumentsOk", { count: kbIds.length });
        for (const id of kbIds) {
          const result = await probe(`/knowledge-bases/${encodeURIComponent(id)}/documents?limit=1`, trimmed, controller.signal);
          if (!isActive() || result.aborted) return;
          if (!result.ok) {
            const name = knowledgeBases.find((kb) => kb.id === id)?.name ?? id;
            documentsDetail = `${name}: ${result.detail}`;
            documentsOk = false;
            break;
          }
        }
        updateCheck("documents", { status: documentsOk ? "ok" : "error", detail: documentsDetail });
        if (!documentsOk) {
          skipAfter(1);
          return;
        }
      }

      if (allowedTools.length > 0 && !allowedTools.includes("search") && !allowedTools.includes("search_federated")) {
        updateCheck("search", { status: "skipped", detail: t("mcp.checkToolDisabled", { tool: "search" }) });
      } else {
        const searchBody = kbIds.length > 1 && (allowedTools.length === 0 || allowedTools.includes("search_federated"))
          ? { query: "hybrid recall", knowledgeBaseIds: kbIds }
          : { query: "hybrid recall", knowledgeBaseId: kbIds[0] };
        const search = await probe("/search", trimmed, controller.signal, {
          method: "POST",
          body: JSON.stringify(searchBody),
        });
        if (!isActive() || search.aborted) return;
        updateCheck("search", {
          status: search.ok ? "ok" : "error",
          ms: search.ms,
          detail: search.ok ? t("mcp.checkSearchOk", { count: evidenceCount(search.body) }) : search.detail,
        });
      }

      const remoteRes = await probeRemoteMcp(trimmed, controller.signal);
      if (!isActive() || remoteRes.aborted) return;
      updateCheck("remote", {
        status: remoteRes.skipped ? "skipped" : (remoteRes.ok ? "ok" : "error"),
        ms: remoteRes.ms,
        detail: remoteRes.detail,
      });
    } finally {
      if (selfCheckController.current === controller) {
        selfCheckController.current = null;
        if (mounted.current) setChecking(false);
      }
    }
  }

  const checkTag = (status: SelfCheckStatus) => {
    if (status === "running") return <Tag color="processing">{t("mcp.checkRunning")}</Tag>;
    if (status === "ok") return <Tag color="green">{t("mcp.checkOk")}</Tag>;
    if (status === "error") return <Tag color="red">{t("mcp.checkFailed")}</Tag>;
    return <Tag>{t("mcp.checkSkipped")}</Tag>;
  };

  return (
    <div>
      <Typography.Title level={5}>{t("mcp.selfCheckTitle")}</Typography.Title>
      <Typography.Paragraph type="secondary">{t("mcp.selfCheckHint")}</Typography.Paragraph>
      {issued ? (
        <Button loading={checking} onClick={() => void runSelfCheck(issued.token, issued.knowledgeBaseIds)}>
          {t("mcp.runSelfCheck")}
        </Button>
      ) : (
        <Space.Compact className="mcp-self-check-input">
          <Input.Password
            value={pastedKey}
            placeholder={t("mcp.pasteKey")}
            onChange={(event) => setPastedKey(event.target.value)}
          />
          <Button
            loading={checking}
            disabled={!pastedKey.trim() || knowledgeBaseIds.length === 0}
            onClick={() => void runSelfCheck(pastedKey, knowledgeBaseIds)}
          >
            {t("mcp.runSelfCheck")}
          </Button>
        </Space.Compact>
      )}
      {checks.length > 0 && (
        <ul className="mcp-check-list">
          {checks.map((check) => (
            <li key={check.key}>
              {checkTag(check.status)} {t(`mcp.checkSteps.${check.key}`)}
              {check.detail && <Typography.Text type="secondary"> — {check.detail}</Typography.Text>}
              {typeof check.ms === "number" && check.status !== "skipped" && (
                <Typography.Text type="secondary"> ({check.ms}ms)</Typography.Text>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
