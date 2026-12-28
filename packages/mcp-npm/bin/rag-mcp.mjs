#!/usr/bin/env node
/**
 * Thin npx wrapper for the rag-mcp stdio binary.
 *
 * Resolves the OS/architecture-matched Release binary (or RAG_MCP_BINARY when
 * provided), verifies its SHA-256 digest against SHA256SUMS before caching, and
 * forwards stdio verbatim. Credentials such as RAG_API_KEY remain in the
 * caller's process environment and are never persisted or logged.
 */
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const DEFAULT_REPO = "hzc19970630/rag-platform";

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
  const tag = normalizeVersion(version);
  return `https://github.com/${repo}/releases/download/${tag}`;
}

export async function readPackageVersion() {
  const here = path.dirname(fileURLToPath(import.meta.url));
  const pkgRaw = await fsp.readFile(path.join(here, "..", "package.json"), "utf8");
  return JSON.parse(pkgRaw).version;
}

async function fetchBuffer(url, timeoutMs = 30000) {
  const response = await fetch(url, { redirect: "follow", signal: AbortSignal.timeout(timeoutMs) });
  if (!response.ok) {
    throw new Error(`Failed to download ${url}: HTTP ${response.status}`);
  }
  const arrayBuffer = await response.arrayBuffer();
  return Buffer.from(arrayBuffer);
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
  try {
    const stat = fs.statSync(targetPath);
    if (stat.isFile() && stat.size > 0) {
      return targetPath;
    }
  } catch {
    // Cache miss.
  }

  const baseUrl = (options.baseUrl || defaultBaseUrl(version, env)).replace(/\/+$/, "");
  const sumsText = (await fetchBuffer(`${baseUrl}/SHA256SUMS`, 30000)).toString("utf8");
  const expectedDigest = parseSha256Sums(sumsText).get(assetName);
  if (!expectedDigest) {
    throw new Error(`SHA256SUMS at ${baseUrl}/SHA256SUMS does not contain ${assetName}`);
  }

  const binaryBytes = await fetchBuffer(`${baseUrl}/${assetName}`, 120000);
  const actualDigest = crypto.createHash("sha256").update(binaryBytes).digest("hex").toLowerCase();
  if (actualDigest !== expectedDigest) {
    throw new Error(`Checksum mismatch for ${assetName}: expected ${expectedDigest}, got ${actualDigest}`);
  }

  await fsp.mkdir(cacheRoot, { recursive: true });
  const tempPath = path.join(cacheRoot, `${assetName}.tmp-${process.pid}-${Date.now()}`);
  try {
    await fsp.writeFile(tempPath, binaryBytes, { mode: 0o755 });
    if (process.platform !== "win32") {
      await fsp.chmod(tempPath, 0o755);
    }
    await fsp.rename(tempPath, targetPath);
  } catch (err) {
    await fsp.rm(tempPath, { force: true }).catch(() => {});
    throw err;
  }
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

if (process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url))) {
  runCLI()
    .then((code) => process.exit(code))
    .catch((err) => {
      process.stderr.write(`@rag-platform/mcp: ${err instanceof Error ? err.message : String(err)}\n`);
      process.exit(1);
    });
}
