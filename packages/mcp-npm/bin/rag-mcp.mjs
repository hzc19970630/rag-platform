#!/usr/bin/env node
/**
 * Thin npx wrapper for the rag-mcp stdio binary.
 *
 * Resolves the OS/architecture-matched Release binary (or RAG_MCP_BINARY when
 * provided), verifies its SHA-256 digest against SHA256SUMS before caching and
 * on every cached execution, enforces a bounded download size, and forwards
 * stdio verbatim. Credentials such as RAG_API_KEY remain in the caller's
 * process environment and are never persisted or logged.
 */
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const DEFAULT_REPO = "hzc19970630/rag-platform";
const REPO_RE = /^[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+$/;
const SHA256_RE = /^[0-9a-fA-F]{64}$/;
export const MAX_BINARY_BYTES = 128 * 1024 * 1024; // 128 MiB
export const MAX_CHECKSUMS_BYTES = 1024 * 1024; // 1 MiB

export function normalizeVersion(rawVersion) {
  const trimmed = (rawVersion || "").trim();
  if (!trimmed) {
    throw new Error("rag-mcp version is required");
  }
  const tag = trimmed.startsWith("v") ? trimmed : `v${trimmed}`;
  if (tag.includes("..") || !/^v[0-9A-Za-z][0-9A-Za-z._+-]*$/.test(tag)) {
    throw new Error(`Invalid rag-mcp version: ${rawVersion}`);
  }
  return tag;
}

export function mapPlatform(nodePlatform = process.platform, nodeArch = process.arch) {
  const osMap = {
    linux: "linux",
    darwin: "darwin",
    win32: "windows",
  };
  const archMap = {
    x64: "amd64",
    arm64: "arm64",
  };
  const targetOS = osMap[nodePlatform];
  const targetArch = archMap[nodeArch];
  if (!targetOS || !targetArch) {
    throw new Error(`Unsupported platform ${nodePlatform}/${nodeArch}; build rag-mcp from source with go build ./cmd/mcp`);
  }
  return { targetOS, targetArch, ext: targetOS === "windows" ? ".exe" : "" };
}

export function resolveAssetName(version, nodePlatform = process.platform, nodeArch = process.arch) {
  const tag = normalizeVersion(version);
  const { targetOS, targetArch, ext } = mapPlatform(nodePlatform, nodeArch);
  return `rag-mcp-${tag}-${targetOS}-${targetArch}${ext}`;
}

export function parseSha256Sums(text) {
  const digests = new Map();
  for (const line of text.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const match = trimmed.match(/^([0-9a-fA-F]{64})\s+\*?(.+)$/);
    if (match) {
      digests.set(path.basename(match[2].trim()), match[1].toLowerCase());
    }
  }
  return digests;
}

export function defaultBaseUrl(version, env = process.env) {
  const override = (env.RAG_MCP_DOWNLOAD_BASE_URL || "").trim();
  if (override) {
    return override.replace(/\/+$/, "");
  }
  const repo = (env.RAG_MCP_RELEASE_REPO || DEFAULT_REPO).trim();
  if (!REPO_RE.test(repo) || repo.includes("..")) {
    throw new Error(`Invalid RAG_MCP_RELEASE_REPO: ${repo}`);
  }
  const tag = normalizeVersion(version);
  return `https://github.com/${repo}/releases/download/${tag}`;
}

export async function readPackageVersion() {
  const here = path.dirname(fileURLToPath(import.meta.url));
  const pkgRaw = await fsp.readFile(path.join(here, "..", "package.json"), "utf8");
  return JSON.parse(pkgRaw).version;
}

export function validateDownloadUrl(rawUrl) {
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new Error(`Invalid download URL: ${rawUrl}`);
  }
  const scheme = parsed.protocol.toLowerCase();
  const host = parsed.hostname.toLowerCase();
  if (scheme === "https:") {
    if (!host) {
      throw new Error(`Invalid download URL (missing host): ${rawUrl}`);
    }
    return rawUrl;
  }
  if (scheme === "http:" && (host === "localhost" || host === "127.0.0.1" || host === "::1" || host === "[::1]")) {
    return rawUrl;
  }
  throw new Error(
    `Refusing insecure download URL ${rawUrl}: only https:// (or http://localhost / http://127.0.0.1 for local dev) is allowed`
  );
}

export async function fetchBuffer(url, timeoutMs = 30000, maxBytes = MAX_BINARY_BYTES) {
  let current = validateDownloadUrl(url);
  const deadline = Date.now() + timeoutMs;
  for (let hop = 0; hop <= 5; hop++) {
    const remaining = Math.max(100, deadline - Date.now());
    const response = await fetch(current, { redirect: "manual", signal: AbortSignal.timeout(remaining) });
    if (response.status >= 300 && response.status < 400) {
      const location = response.headers.get("location");
      if (!location) {
        throw new Error(`Redirect response from ${current} missing Location header`);
      }
      const nextUrl = new URL(location, current).toString();
      const prevScheme = new URL(current).protocol.toLowerCase();
      const nextScheme = new URL(nextUrl).protocol.toLowerCase();
      if (prevScheme === "https:" && nextScheme !== "https:") {
        throw new Error(`Refusing scheme downgrade redirect from ${current} to ${nextUrl}`);
      }
      validateDownloadUrl(nextUrl);
      await response.body?.cancel().catch(() => {});
      current = nextUrl;
      continue;
    }
    if (!response.ok) {
      await response.body?.cancel().catch(() => {});
      throw new Error(`Failed to download ${current}: HTTP ${response.status}`);
    }
    const contentLengthHeader = response.headers.get("content-length");
    if (contentLengthHeader !== null) {
      const declared = Number(contentLengthHeader.trim());
      if (Number.isFinite(declared) && declared > maxBytes) {
        await response.body?.cancel().catch(() => {});
        throw new Error(
          `Download from ${current} exceeds maximum allowed size of ${maxBytes} bytes (Content-Length: ${declared})`
        );
      }
    }
    if (!response.body) {
      const arrayBuffer = await response.arrayBuffer();
      if (arrayBuffer.byteLength > maxBytes) {
        throw new Error(`Download from ${current} exceeds maximum allowed size of ${maxBytes} bytes`);
      }
      return Buffer.from(arrayBuffer);
    }
    const reader = response.body.getReader();
    const chunks = [];
    let total = 0;
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        total += value.byteLength;
        if (total > maxBytes) {
          await reader.cancel().catch(() => {});
          throw new Error(`Download from ${current} exceeds maximum allowed size of ${maxBytes} bytes`);
        }
        chunks.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
      }
    } finally {
      reader.releaseLock();
    }
    return Buffer.concat(chunks, total);
  }
  throw new Error(`Too many redirects while downloading ${url}`);
}

async function computeFileSha256(filePath) {
  return await new Promise((resolve, reject) => {
    const hash = crypto.createHash("sha256");
    const stream = fs.createReadStream(filePath);
    stream.on("data", (chunk) => hash.update(chunk));
    stream.on("error", reject);
    stream.on("end", () => resolve(hash.digest("hex").toLowerCase()));
  });
}

async function atomicWriteFile(filePath, data, mode) {
  const dir = path.dirname(filePath);
  const name = path.basename(filePath);
  await fsp.mkdir(dir, { recursive: true });
  const tempPath = path.join(dir, `${name}.tmp-${process.pid}-${crypto.randomBytes(8).toString("hex")}`);
  try {
    await fsp.writeFile(tempPath, data, { mode, flag: "wx" });
    if (process.platform !== "win32" && mode !== undefined) {
      await fsp.chmod(tempPath, mode);
    }
    await fsp.rename(tempPath, filePath);
  } catch (err) {
    await fsp.rm(tempPath, { force: true }).catch(() => {});
    throw err;
  }
}

async function fetchExpectedDigest(baseUrl, assetName, maxChecksumsBytes) {
  const sumsText = (await fetchBuffer(`${baseUrl}/SHA256SUMS`, 30000, maxChecksumsBytes)).toString("utf8");
  const expectedDigest = parseSha256Sums(sumsText).get(assetName);
  if (!expectedDigest) {
    throw new Error(`SHA256SUMS at ${baseUrl}/SHA256SUMS does not contain ${assetName}`);
  }
  return expectedDigest;
}

export async function ensureBinary(options = {}) {
  const env = options.env || process.env;
  const overrideBinary = (env.RAG_MCP_BINARY || "").trim();
  if (overrideBinary) {
    if (!fs.existsSync(overrideBinary)) {
      throw new Error(`RAG_MCP_BINARY does not exist: ${overrideBinary}`);
    }
    return overrideBinary;
  }

  const version = normalizeVersion(options.version || env.RAG_MCP_VERSION || (await readPackageVersion()));
  const assetName = resolveAssetName(version, options.platform, options.arch);
  const cacheRoot = (env.RAG_MCP_CACHE_DIR || "").trim() || path.join(os.homedir(), ".cache", "rag-platform-mcp", version);
  const targetPath = path.join(cacheRoot, assetName);
  const sidecarPath = `${targetPath}.sha256`;
  const maxBinaryBytes = options.maxBinaryBytes ?? MAX_BINARY_BYTES;
  const maxChecksumsBytes = options.maxChecksumsBytes ?? MAX_CHECKSUMS_BYTES;

  const pinnedDigestRaw = (env.RAG_MCP_SHA256 || "").trim();
  let pinnedDigest = "";
  if (pinnedDigestRaw) {
    if (!SHA256_RE.test(pinnedDigestRaw)) {
      throw new Error(`Invalid RAG_MCP_SHA256 digest: expected 64 hex characters`);
    }
    pinnedDigest = pinnedDigestRaw.toLowerCase();
  }

  let cachedStat = null;
  try {
    cachedStat = fs.lstatSync(targetPath);
  } catch {
    // Cache miss.
  }

  if (cachedStat && cachedStat.isSymbolicLink()) {
    throw new Error(`Refusing symlinked cached binary at ${targetPath}`);
  }

  try {
    const sidecarLstat = fs.lstatSync(sidecarPath);
    if (sidecarLstat.isSymbolicLink()) {
      throw new Error(`Refusing symlinked cached checksum file at ${sidecarPath}`);
    }
  } catch (err) {
    if (!(err && typeof err === "object" && "code" in err && err.code === "ENOENT")) {
      throw err;
    }
  }

  if (cachedStat && cachedStat.isFile()) {
    let sidecarDigest = "";
    let hasSidecar = false;
    try {
      const sidecarRaw = (await fsp.readFile(sidecarPath, "utf8")).trim();
      hasSidecar = true;
      if (!SHA256_RE.test(sidecarRaw)) {
        throw new Error(`Invalid cached checksum file ${sidecarPath}: expected 64 hex characters`);
      }
      sidecarDigest = sidecarRaw.toLowerCase();
    } catch (err) {
      if (err && typeof err === "object" && "code" in err && err.code === "ENOENT") {
        hasSidecar = false;
      } else {
        throw err;
      }
    }

    if (hasSidecar || cachedStat.size > 0) {
      let expectedDigest = pinnedDigest || sidecarDigest;
      if (!expectedDigest) {
        const baseUrl = validateDownloadUrl((options.baseUrl || defaultBaseUrl(version, env)).replace(/\/+$/, ""));
        expectedDigest = await fetchExpectedDigest(baseUrl, assetName, maxChecksumsBytes);
      }
      const actualDigest = await computeFileSha256(targetPath);
      if (actualDigest !== expectedDigest) {
        throw new Error(
          `Cached binary checksum mismatch for ${assetName}: expected ${expectedDigest}, got ${actualDigest}`
        );
      }
      if (!hasSidecar) {
        await atomicWriteFile(sidecarPath, `${expectedDigest}\n`, 0o644);
      }
      return targetPath;
    }
  }

  const baseUrl = validateDownloadUrl((options.baseUrl || defaultBaseUrl(version, env)).replace(/\/+$/, ""));
  const expectedDigest = pinnedDigest || (await fetchExpectedDigest(baseUrl, assetName, maxChecksumsBytes));

  const binaryBytes = await fetchBuffer(`${baseUrl}/${assetName}`, 120000, maxBinaryBytes);
  const actualDigest = crypto.createHash("sha256").update(binaryBytes).digest("hex").toLowerCase();
  if (actualDigest !== expectedDigest) {
    throw new Error(`Checksum mismatch for ${assetName}: expected ${expectedDigest}, got ${actualDigest}`);
  }

  await atomicWriteFile(targetPath, binaryBytes, 0o755);
  await atomicWriteFile(sidecarPath, `${expectedDigest}\n`, 0o644);
  return targetPath;
}

export async function runCLI(argv = process.argv.slice(2), env = process.env) {
  const binaryPath = await ensureBinary({ env });
  return await new Promise((resolve, reject) => {
    const child = spawn(binaryPath, argv, {
      env,
      stdio: "inherit",
    });
    const forward = (signal) => {
      if (!child.killed) {
        child.kill(signal);
      }
    };
    const onSigint = () => forward("SIGINT");
    const onSigterm = () => forward("SIGTERM");
    process.on("SIGINT", onSigint);
    process.on("SIGTERM", onSigterm);

    child.on("error", (err) => {
      process.off("SIGINT", onSigint);
      process.off("SIGTERM", onSigterm);
      reject(err);
    });
    child.on("exit", (code, signal) => {
      process.off("SIGINT", onSigint);
      process.off("SIGTERM", onSigterm);
      if (signal) {
        process.kill(process.pid, signal);
        return;
      }
      resolve(code ?? 0);
    });
  });
}

function isMainModule() {
  if (!process.argv[1]) {
    return false;
  }
  try {
    return fs.realpathSync(process.argv[1]) === fs.realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url));
  }
}

if (isMainModule()) {
  runCLI()
    .then((code) => process.exit(code))
    .catch((err) => {
      process.stderr.write(`@rag-platform/mcp: ${err instanceof Error ? err.message : String(err)}\n`);
      process.exit(1);
    });
}
