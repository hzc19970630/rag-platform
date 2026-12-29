import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntdApp } from "antd";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { SessionProvider } from "../session";
import { meWith } from "../test/fixtures";
import { ProvenanceAuditCard } from "../features/admin/ProvenanceAuditCard";
import { ProvenanceDrawer } from "./ProvenanceDrawer";

function renderWithApp(node: ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <AntdApp>
        <SessionProvider value={meWith(["tenant:admin", "knowledge_base:read"])}>
          <MemoryRouter>{node}</MemoryRouter>
        </SessionProvider>
      </AntdApp>
    </QueryClientProvider>,
  );
}

describe("B18 Provenance UI", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("renders answer provenance chain with drift warning and audit anchors", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes("/provenance/answers/msg-1")) {
        return new Response(JSON.stringify({
          tenantId: "t1",
          knowledgeBaseId: "kb-1",
          conversationId: "conv-1",
          textIncluded: false,
          generatedAt: "2026-12-30T00:00:00Z",
          answer: {
            messageId: "msg-1",
            userId: "u1",
            status: "COMPLETED",
            contentSha256: "abcdef1234567890",
            contentLength: 42,
            authorizationScopeVersion: "v3",
            createdAt: "2026-12-30T00:00:00Z",
          },
          generation: {
            activityId: "gen-msg-1",
            requestId: "req-1",
            userId: "u1",
            model: "qwen-max",
            latencyMs: 320,
            status: "COMPLETED",
            startedAt: "2026-12-30T00:00:00Z",
            endedAt: "2026-12-30T00:00:00Z",
          },
          citations: [{
            citationId: "cit-1",
            citationIndex: 1,
            rank: 1,
            score: 0.92,
            documentId: "doc-1",
            documentVersionId: "ver-1",
            chunkId: "chk-1",
            chunkRevision: 1,
            quote: "AML threshold is 50,000 RMB.",
            lifecycleStatus: "active",
            driftStatus: "chunk_edited",
            createdAt: "2026-12-30T00:00:00Z",
          }],
          chunks: [{
            chunkId: "chk-1",
            documentId: "doc-1",
            documentVersionId: "ver-1",
            ordinal: 0,
            citedRevision: 1,
            currentRevision: 2,
            available: true,
            lifecycleStatus: "active",
            driftStatus: "chunk_edited",
            createdAt: "2026-12-30T00:00:00Z",
          }],
          tableSpans: [],
          documentVersions: [{
            documentVersionId: "ver-1",
            documentId: "doc-1",
            version: 1,
            contentHash: "1122334455667788",
            sizeBytes: 1200,
            aclVersion: 1,
            status: "EVIDENCE_READY",
            available: true,
            lifecycleStatus: "active",
            createdAt: "2026-12-30T00:00:00Z",
          }],
          pipelineRuns: [{
            pipelineRunId: "pipe-1",
            pipelineType: "ingestion",
            documentId: "doc-1",
            documentVersionId: "ver-1",
            status: "SUCCEEDED",
            stages: [{ stage: "parse", status: "SUCCEEDED", attempts: 1 }],
            createdAt: "2026-12-30T00:00:00Z",
            updatedAt: "2026-12-30T00:00:00Z",
          }],
          evidencePackages: [],
          documents: [{
            documentId: "doc-1",
            knowledgeBaseId: "kb-1",
            filename: "aml-policy.pdf",
            status: "EVIDENCE_READY",
            lifecycleStatus: "active",
            available: true,
          }],
          connectorSources: [],
          auditAnchors: [{
            auditId: 7,
            actorId: "u1",
            action: "ask",
            resourceType: "conversation",
            resourceId: "conv-1",
            allowed: true,
            chainSeq: 7,
            entryHash: "998877665544332211",
            createdAt: "2026-12-30T00:00:00Z",
          }],
          drift: {
            hasDrift: true,
            totalCitations: 1,
            unchangedCount: 0,
            chunkEditedCount: 1,
            newVersionCount: 0,
            deletedCount: 0,
            purgedCount: 0,
          },
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    renderWithApp(<ProvenanceDrawer messageId="msg-1" onClose={() => undefined} />);

    await waitFor(() => expect(screen.getByText("aml-policy.pdf")).toBeTruthy());
    expect(screen.getByText(i18n.t("provenance.driftWarning"))).toBeTruthy();
    expect(screen.getByText("AML threshold is 50,000 RMB.")).toBeTruthy();
    expect(screen.getByText("#7")).toBeTruthy();
  });

  it("queries point-in-time evidence snapshots in admin audit card", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/knowledge-bases")) {
        return new Response(JSON.stringify({
          items: [{ id: "kb-1", name: "合规制度库" }],
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (url.includes("/provenance/snapshots")) {
        return new Response(JSON.stringify({
          tenantId: "t1",
          knowledgeBaseId: "kb-1",
          knowledgeBaseName: "合规制度库",
          snapshotAt: "2026-12-20T00:00:00Z",
          textIncluded: false,
          totalDocuments: 1,
          limit: 50,
          offset: 0,
          documents: [{
            documentId: "doc-1",
            filename: "kyc-manual.md",
            mimeType: "text/markdown",
            activeVersionId: "ver-1",
            activeVersionNumber: 1,
            activeContentHash: "aabbccddeeff001122",
            pipelineStatus: "SUCCEEDED",
            currentLifecycleStatus: "active",
            driftStatus: "new_version_published",
            createdAt: "2026-12-10T00:00:00Z",
          }],
          generatedAt: "2026-12-30T00:00:00Z",
        }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }));

    renderWithApp(<ProvenanceAuditCard />);

    const queryBtn = () => screen.getByRole("button", { name: new RegExp(i18n.t("provenance.querySnapshot")) });
    await waitFor(() => expect(queryBtn()).not.toBeDisabled());
    fireEvent.click(queryBtn());

    await waitFor(() => expect(screen.getByText("kyc-manual.md")).toBeTruthy());
    expect(screen.getByText(i18n.t("provenance.drift.new_version_published"))).toBeTruthy();
  });
});
