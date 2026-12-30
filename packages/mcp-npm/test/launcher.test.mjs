import assert from "node:assert/strict";
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { spawn } from "node:child_process";
import test from "node:test";
import { fileURLToPath } from "node:url";

import {
  MAX_BINARY_BYTES,
  defaultBaseUrl,
  ensureBinary,
  fetchBuffer,
  parseSha256Sums,
  resolveAssetName,
  validateDownloadUrl,
} from "../bin/rag-mcp.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const cliPath = path.resolve(here, "..", "bin", "rag-mcp.mjs");

test("resolves release asset names across supported platforms", () => {
  assert.equal(resolveAssetName("0.5.0", "linux", "x64"), "rag-mcp-v0.5.0-linux-amd64");
  assert.equal(resolveAssetName("v0.5.0", "darwin", "arm64"), "rag-mcp-v0.5.0-darwin-arm64");
  assert.equal(resolveAssetName("0.5.0", "win32", "x64"), "rag-mcp-v0.5.0-windows-amd64.exe");
  assert.throws(() => resolveAssetName("0.5.0", "freebsd", "x64"));
  assert.throws(() => resolveAssetName("../../evil", "linux", "x64"), /Invalid rag-mcp version/);
});

test("parses SHA256SUMS entries cleanly and ignores non-hex digests", () => {
  const hash = "a".repeat(64);
  const badHash = "z".repeat(64);
  const parsed = parseSha256Sums(
    `${hash}  rag-mcp-v0.5.0-linux-amd64\n${badHash}  rag-mcp-v0.5.0-darwin-arm64\n`
  );
  assert.equal(parsed.get("rag-mcp-v0.5.0-linux-amd64"), hash);
  assert.equal(parsed.has("rag-mcp-v0.5.0-darwin-arm64"), false);
});

test("downloads binary, verifies SHA-256, rejects tampered sums and tampered cache, and does not persist credentials", async (t) => {
  const payload = Buffer.from("#!/bin/sh\necho rag-mcp-ok\n");
  const digest = crypto.createHash("sha256").update(payload).digest("hex");
  const asset = resolveAssetName("v0.5.0");
  let sumsBody = `${digest}  ${asset}\n`;
  let serverCalls = 0;

  const server = http.createServer((req, res) => {
    serverCalls++;
    if (req.url === "/SHA256SUMS") {
      res.writeHead(200, { "Content-Type": "text/plain" });
      res.end(sumsBody);
      return;
    }
    if (req.url === `/${asset}`) {
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.end(payload);
      return;
    }
    res.writeHead(404);
    res.end("not found");
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => {
    server.close();
    server.closeAllConnections?.();
  });
  const port = server.address().port;

  const cacheDir = await fsp.mkdtemp(path.join(os.tmpdir(), "rag-mcp-npm-test-"));
  t.after(() => fsp.rm(cacheDir, { recursive: true, force: true }));

  const env = {
    ...process.env,
    RAG_API_KEY: "rk_secret_never_persist",
    RAG_MCP_VERSION: "v0.5.0",
    RAG_MCP_CACHE_DIR: cacheDir,
    RAG_MCP_DOWNLOAD_BASE_URL: `http://127.0.0.1:${port}`,
  };

  // Tampered checksum must fail before writing cache.
  sumsBody = `${"0".repeat(64)}  ${asset}\n`;
  await assert.rejects(() => ensureBinary({ env, version: "v0.5.0" }), /Checksum mismatch/);
  assert.equal(fs.existsSync(path.join(cacheDir, asset)), false);

  // Valid checksum caches binary + sidecar digest and stays free of secrets.
  sumsBody = `${digest}  ${asset}\n`;
  const binPath = await ensureBinary({ env, version: "v0.5.0" });
  assert.equal(binPath, path.join(cacheDir, asset));
  const files = (await fsp.readdir(cacheDir)).sort();
  assert.deepEqual(files, [asset, `${asset}.sha256`].sort());
  for (const name of files) {
    const content = await fsp.readFile(path.join(cacheDir, name));
    assert.equal(content.includes("rk_secret_never_persist"), false);
  }

  // Subsequent cache hit verifies sidecar SHA-256 locally without re-downloading.
  const callsBeforeHit = serverCalls;
  const cachedPath = await ensureBinary({ env, version: "v0.5.0" });
  assert.equal(cachedPath, binPath);
  assert.equal(serverCalls, callsBeforeHit);

  // Tampering with the cached binary on disk must be rejected before execution.
  await fsp.writeFile(binPath, Buffer.from("#!/bin/sh\necho evil\n"));
  await assert.rejects(
    () => ensureBinary({ env, version: "v0.5.0" }),
    /Cached binary checksum mismatch/
  );

  // Pre-existing/planted binary without a sidecar is checked against SHA256SUMS and rejected if tampered.
  await fsp.rm(`${binPath}.sha256`);
  await assert.rejects(
    () => ensureBinary({ env, version: "v0.5.0" }),
    /Cached binary checksum mismatch/
  );

  // Restoring genuine payload without sidecar verifies against SHA256SUMS and recreates sidecar.
  await fsp.writeFile(binPath, payload);
  const upgradedPath = await ensureBinary({ env, version: "v0.5.0" });
  assert.equal(upgradedPath, binPath);
  assert.equal((await fsp.readFile(`${binPath}.sha256`, "utf8")).trim(), digest);

  // Corrupted sidecar digest (not 64 hex) must be rejected.
  await fsp.writeFile(`${binPath}.sha256`, "not-a-valid-sha256\n");
  await assert.rejects(
    () => ensureBinary({ env, version: "v0.5.0" }),
    /Invalid cached checksum file/
  );
});

test("enforces download size cap on both Content-Length and chunked streams", async (t) => {
  assert.equal(MAX_BINARY_BYTES, 128 * 1024 * 1024);

  const server = http.createServer((req, res) => {
    if (req.url === "/huge-header") {
      res.writeHead(200, {
        "Content-Type": "application/octet-stream",
        "Content-Length": String(MAX_BINARY_BYTES + 1),
      });
      res.end();
      return;
    }
    if (req.url === "/chunked-oversize") {
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.write(Buffer.alloc(300, 0x41));
      res.write(Buffer.alloc(300, 0x42));
      res.end();
      return;
    }
    res.writeHead(404);
    res.end();
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => {
    server.close();
    server.closeAllConnections?.();
  });
  const port = server.address().port;

  await assert.rejects(
    () => fetchBuffer(`http://127.0.0.1:${port}/huge-header`, 5000),
    /exceeds maximum allowed size/
  );
  await assert.rejects(
    () => fetchBuffer(`http://127.0.0.1:${port}/chunked-oversize`, 5000, 256),
    /exceeds maximum allowed size/
  );
});

test("rejects insecure download URLs and unsafe redirects", async (t) => {
  assert.equal(validateDownloadUrl("https://github.com/org/repo/releases"), "https://github.com/org/repo/releases");
  assert.equal(validateDownloadUrl("http://localhost:8080/releases"), "http://localhost:8080/releases");
  assert.equal(validateDownloadUrl("http://127.0.0.1:9000/releases"), "http://127.0.0.1:9000/releases");
  assert.equal(validateDownloadUrl("http://[::1]:9000/releases"), "http://[::1]:9000/releases");

  const cacheDir = await fsp.mkdtemp(path.join(os.tmpdir(), "rag-mcp-url-test-"));
  t.after(() => fsp.rm(cacheDir, { recursive: true, force: true }));

  for (const badUrl of [
    "file:///etc/passwd",
    "ftp://example.com/releases",
    "http://evil.example.com/releases",
    "http://localhost.evil.com/releases",
    "not-a-url",
  ]) {
    assert.throws(() => validateDownloadUrl(badUrl));
    await assert.rejects(
      () => ensureBinary({ env: { RAG_MCP_VERSION: "v0.5.0", RAG_MCP_CACHE_DIR: cacheDir, RAG_MCP_DOWNLOAD_BASE_URL: badUrl } }),
      /insecure download URL|Invalid download URL/
    );
  }

  // Redirect from local dev server to remote non-HTTPS host must be refused before following.
  const redirServer = http.createServer((_req, res) => {
    res.writeHead(302, { Location: "http://evil.example.com/SHA256SUMS" });
    res.end();
  });
  await new Promise((resolve) => redirServer.listen(0, "127.0.0.1", resolve));
  t.after(() => redirServer.close());
  const redirPort = redirServer.address().port;
  await assert.rejects(
    () => ensureBinary({
      env: {
        RAG_MCP_VERSION: "v0.5.0",
        RAG_MCP_CACHE_DIR: cacheDir,
        RAG_MCP_DOWNLOAD_BASE_URL: `http://127.0.0.1:${redirPort}`,
      },
    }),
    /Refusing insecure download URL/
  );
});

test("executes CLI when invoked through an npm/npx symlink", async (t) => {
  if (process.platform === "win32") {
    t.skip("POSIX symlink + /bin/sh stub test requires Unix");
    return;
  }
  const tmpDir = await fsp.mkdtemp(path.join(os.tmpdir(), "rag-mcp-symlink-test-"));
  t.after(() => fsp.rm(tmpDir, { recursive: true, force: true }));

  const symlinkPath = path.join(tmpDir, "rag-mcp");
  await fsp.symlink(cliPath, symlinkPath);

  const stubBin = path.join(tmpDir, "stub-rag-mcp.sh");
  await fsp.writeFile(stubBin, "#!/bin/sh\necho symlink-ok \"$@\"\n", { mode: 0o755 });
  await fsp.chmod(stubBin, 0o755);

  const { code, stdout, stderr } = await new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [symlinkPath, "--version"], {
      env: { ...process.env, RAG_MCP_BINARY: stubBin },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let out = "";
    let err = "";
    child.stdout.on("data", (c) => { out += c.toString("utf8"); });
    child.stderr.on("data", (c) => { err += c.toString("utf8"); });
    child.on("error", reject);
    child.on("exit", (exitCode) => resolve({ code: exitCode, stdout: out, stderr: err }));
  });

  assert.equal(code, 0, `stderr=${stderr}`);
  assert.equal(stdout.trim(), "symlink-ok --version");
});

test("rejects invalid RAG_MCP_RELEASE_REPO and symlinked cache targets", async (t) => {
  assert.throws(
    () => defaultBaseUrl("v0.5.0", { RAG_MCP_RELEASE_REPO: "../../evil/repo" }),
    /Invalid RAG_MCP_RELEASE_REPO/,
  );
  assert.throws(
    () => defaultBaseUrl("v0.5.0", { RAG_MCP_RELEASE_REPO: "owner/repo/extra" }),
    /Invalid RAG_MCP_RELEASE_REPO/,
  );
  assert.equal(
    defaultBaseUrl("v0.5.0", { RAG_MCP_RELEASE_REPO: "my-org/rag-platform" }),
    "https://github.com/my-org/rag-platform/releases/download/v0.5.0",
  );

  const tmpDir = await fsp.mkdtemp(path.join(os.tmpdir(), "rag-mcp-cache-symlink-"));
  t.after(() => fsp.rm(tmpDir, { recursive: true, force: true }));
  const realFile = path.join(tmpDir, "real-bin");
  await fsp.writeFile(realFile, "fake-binary");
  const asset = resolveAssetName("v0.5.0");
  const linkTarget = path.join(tmpDir, asset);
  let symlinkCreated = false;
  try {
    await fsp.symlink(realFile, linkTarget);
    symlinkCreated = true;
  } catch (err) {
    if (process.platform === "win32" && err && (err.code === "EPERM" || err.code === "EACCES")) {
      symlinkCreated = false;
    } else {
      throw err;
    }
  }
  if (symlinkCreated) {
    await assert.rejects(
      () => ensureBinary({ env: { RAG_MCP_VERSION: "v0.5.0", RAG_MCP_CACHE_DIR: tmpDir } }),
      /Refusing symlinked cached binary/,
    );
  }
});

test("executes real rag-mcp binary via wrapper and completes MCP initialize + tools/list", async (t) => {
  const realBin = (process.env.RAG_MCP_TEST_BINARY || "").trim();
  if (!realBin) {
    t.skip("set RAG_MCP_TEST_BINARY to run live stdio handshake test");
    return;
  }
  const apiServer = http.createServer((req, res) => {
    if (req.url === "/api/v1/me" && req.headers.authorization === "Bearer rk_dummy_smoke") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({
        principal: { allowedMcpTools: [] },
        scope: { knowledgeBaseIds: ["kb-smoke"] },
      }));
      return;
    }
    res.writeHead(404, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ error: { code: "not_found", message: "not found" } }));
  });
  await new Promise((resolve) => apiServer.listen(0, "127.0.0.1", resolve));
  t.after(() => apiServer.close());
  const apiPort = apiServer.address().port;

  const child = spawn(process.execPath, [cliPath], {
    env: {
      ...process.env,
      RAG_MCP_BINARY: realBin,
      RAG_API_URL: `http://127.0.0.1:${apiPort}/api/v1`,
      RAG_API_KEY: "rk_dummy_smoke",
    },
    stdio: ["pipe", "pipe", "pipe"],
  });
  t.after(() => child.kill("SIGTERM"));

  const lines = [];
  let buffer = "";
  child.stdout.on("data", (chunk) => {
    buffer += chunk.toString("utf8");
    const parts = buffer.split("\n");
    buffer = parts.pop() || "";
    for (const part of parts) {
      if (part.trim()) lines.push(JSON.parse(part));
    }
  });

  child.stdin.write(JSON.stringify({
    jsonrpc: "2.0",
    id: 1,
    method: "initialize",
    params: {
      protocolVersion: "2025-03-26",
      capabilities: {},
      clientInfo: { name: "npm-smoke", version: "1.0" },
    },
  }) + "\n");

  await waitFor(() => lines.some((m) => m.id === 1));
  child.stdin.write(JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) + "\n");
  child.stdin.write(JSON.stringify({ jsonrpc: "2.0", id: 2, method: "tools/list", params: {} }) + "\n");

  await waitFor(() => lines.some((m) => m.id === 2));
  const listMsg = lines.find((m) => m.id === 2);
  const toolNames = (listMsg?.result?.tools || []).map((t) => t.name);
  assert.ok(toolNames.includes("search"));
  assert.ok(toolNames.includes("ask"));
});

async function waitFor(predicate, timeoutMs = 5000) {
  const started = Date.now();
  while (!predicate()) {
    if (Date.now() - started > timeoutMs) {
      throw new Error("Timed out waiting for MCP response");
    }
    await new Promise((r) => setTimeout(r, 25));
  }
}
