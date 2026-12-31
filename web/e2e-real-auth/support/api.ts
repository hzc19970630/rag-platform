import { readFileSync } from "node:fs";
import { basename } from "node:path";
import type { APIRequestContext, APIResponse } from "@playwright/test";

export type KnowledgeBase = {
  id: string;
  name: string;
};

export type DocumentSummary = {
  document: { id: string; filename: string };
  version: { status: string };
};

export type DocumentDetail = {
  pipeline?: { status: string };
};

export type APIKeyCreateResponse = {
  apiKey: { id: string; name: string };
  token: string;
};

async function readError(response: APIResponse): Promise<string> {
  return `${response.status()} ${await response.text()}`.trim();
}

export async function createKnowledgeBase(api: APIRequestContext, name: string): Promise<KnowledgeBase> {
  const response = await api.post("/api/v1/knowledge-bases", {
    data: { name, description: "Real-auth Playwright E2E" },
  });
  if (response.status() !== 201) {
    throw new Error(`create knowledge base failed: ${await readError(response)}`);
  }
  return (await response.json()) as KnowledgeBase;
}

export async function deleteKnowledgeBase(api: APIRequestContext, id: string): Promise<void> {
  const response = await api.delete(`/api/v1/knowledge-bases/${encodeURIComponent(id)}`);
  if (response.status() !== 204 && response.status() !== 404) {
    throw new Error(`delete knowledge base ${id} failed: ${await readError(response)}`);
  }
}

export async function uploadDocumentFile(
  api: APIRequestContext,
  knowledgeBaseId: string,
  filePath: string,
  mimeType = "text/markdown",
): Promise<DocumentSummary> {
  const response = await api.post(`/api/v1/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents`, {
    headers: {
      "Idempotency-Key": `e2e-real-auth-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
    },
    multipart: {
      file: {
        name: basename(filePath),
        mimeType,
        buffer: readFileSync(filePath),
      },
    },
  });
  if (response.status() !== 201 && response.status() !== 202 && response.status() !== 200) {
    throw new Error(`upload document failed: ${await readError(response)}`);
  }
  return (await response.json()) as DocumentSummary;
}

export async function listDocuments(api: APIRequestContext, knowledgeBaseId: string): Promise<DocumentSummary[]> {
  const response = await api.get(`/api/v1/knowledge-bases/${encodeURIComponent(knowledgeBaseId)}/documents?limit=100`);
  if (!response.ok()) {
    throw new Error(`list documents failed: ${await readError(response)}`);
  }
  const body = (await response.json()) as { items?: DocumentSummary[] };
  return body.items ?? [];
}

export async function waitForDocumentReady(
  api: APIRequestContext,
  knowledgeBaseId: string,
  filename: string,
  timeoutMs = 150_000,
): Promise<DocumentSummary> {
  const deadline = Date.now() + timeoutMs;
  let lastStatus = "not found";
  while (Date.now() < deadline) {
    const docs = await listDocuments(api, knowledgeBaseId);
    const match = docs.find((item) => item.document.filename === filename);
    if (match) {
      const detailResp = await api.get(`/api/v1/documents/${encodeURIComponent(match.document.id)}`);
      if (!detailResp.ok()) {
        throw new Error(`document detail failed: ${await readError(detailResp)}`);
      }
      const detail = (await detailResp.json()) as DocumentDetail;
      lastStatus = detail.pipeline?.status ?? "unknown";
      if (lastStatus === "EVIDENCE_READY") return match;
      if (lastStatus === "FAILED") {
        throw new Error(`document ${filename} failed to parse`);
      }
    }
    await new Promise((resolve) => setTimeout(resolve, 1_000));
  }
  throw new Error(`document ${filename} did not become EVIDENCE_READY (last status: ${lastStatus})`);
}

export async function createScopedApiKey(
  api: APIRequestContext,
  input: { name: string; capabilities: string[]; knowledgeBaseIds: string[] },
): Promise<APIKeyCreateResponse> {
  const response = await api.post("/api/v1/api-keys", { data: input });
  if (response.status() !== 201) {
    throw new Error(`create api key failed: ${await readError(response)}`);
  }
  return (await response.json()) as APIKeyCreateResponse;
}

export async function revokeApiKey(api: APIRequestContext, keyId: string): Promise<void> {
  const response = await api.delete(`/api/v1/api-keys/${encodeURIComponent(keyId)}`);
  if (response.status() !== 204 && response.status() !== 404) {
    throw new Error(`revoke api key ${keyId} failed: ${await readError(response)}`);
  }
}
