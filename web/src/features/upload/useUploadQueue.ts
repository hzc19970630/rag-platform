import { useCallback, useEffect, useRef, useState } from "react";
import {
  ApiError,
  abortUploadSession,
  completeUploadSession,
  createUploadSession,
  getUploadSession,
  refreshUploadPartURLs,
  uploadSessionPart,
  type UploadSession,
} from "../../api/client";
import { randomUUID } from "../../utils/uuid";

export type UploadJobStatus = "queued" | "running" | "done" | "failed" | "canceled";

export type UploadJob = {
  id: string;
  file: File;
  name: string;
  size: number;
  status: UploadJobStatus;
  progress: number;
  uploadedBytes: number;
  error: string;
  uploadId: string;
  tagNames?: string[];
  knowledgeBaseId?: string;
  folderId?: string;
  scopeKey?: string;
};

const CONCURRENCY = 2;
const RESUME_PREFIX = "rag-upload-resume:";
const RESUME_META_KEY = "rag-upload-resume-meta";
export const RESUME_TTL_MS = 24 * 60 * 60 * 1000;
const PROXY_PART_RETRY_DELAYS_MS = [150, 450];

function readResumeMeta(): Record<string, number> {
  try {
    const raw = localStorage.getItem(RESUME_META_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const cleaned: Record<string, number> = {};
    for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof value === "number" && Number.isFinite(value)) {
        cleaned[key] = value;
      }
    }
    return cleaned;
  } catch {
    return {};
  }
}

function writeResumeMeta(meta: Record<string, number>): void {
  try {
    if (Object.keys(meta).length === 0) {
      localStorage.removeItem(RESUME_META_KEY);
    } else {
      localStorage.setItem(RESUME_META_KEY, JSON.stringify(meta));
    }
  } catch {
    // Private browsing or storage quota errors should not break uploads.
  }
}

export function pruneStaleResumeEntries(now = Date.now(), ttlMs = RESUME_TTL_MS): void {
  try {
    const meta = readResumeMeta();
    const existingKeys = new Set<string>();
    const toRemove: string[] = [];
    for (let i = 0; i < localStorage.length; i += 1) {
      const key = localStorage.key(i);
      if (!key || !key.startsWith(RESUME_PREFIX)) continue;
      existingKeys.add(key);
      const expiresAt = meta[key];
      if (typeof expiresAt === "number") {
        if (expiresAt <= now) {
          toRemove.push(key);
          delete meta[key];
        }
      } else {
        // Legacy entries without a recorded deadline expire after ttlMs.
        meta[key] = now + ttlMs;
      }
    }
    for (const key of toRemove) {
      localStorage.removeItem(key);
    }
    for (const key of Object.keys(meta)) {
      if (!existingKeys.has(key)) {
        delete meta[key];
      }
    }
    writeResumeMeta(meta);
  } catch {
    // Ignore storage failures in restricted environments.
  }
}

function safeStorageGet(key: string, now = Date.now()): string | null {
  try {
    const meta = readResumeMeta();
    const expiresAt = meta[key];
    if (typeof expiresAt === "number" && expiresAt <= now) {
      localStorage.removeItem(key);
      delete meta[key];
      writeResumeMeta(meta);
      return null;
    }
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

function safeStorageSet(key: string, value: string, expiresAtIso?: string): void {
  try {
    localStorage.setItem(key, value);
    const parsed = expiresAtIso ? Date.parse(expiresAtIso) : Number.NaN;
    const maxDeadline = Date.now() + RESUME_TTL_MS;
    const deadline = Number.isFinite(parsed) && parsed > Date.now()
      ? Math.min(parsed, maxDeadline)
      : maxDeadline;
    const meta = readResumeMeta();
    meta[key] = deadline;
    writeResumeMeta(meta);
  } catch {
    // Private browsing or storage quota errors should not break uploads.
  }
}

function safeStorageRemove(key: string): void {
  try {
    localStorage.removeItem(key);
    const meta = readResumeMeta();
    if (key in meta) {
      delete meta[key];
      writeResumeMeta(meta);
    }
  } catch {
    // Ignore storage failures during cleanup.
  }
}

export function resumeKey(
  knowledgeBaseId: string,
  file: File,
  tagNames?: string[],
  scopeKey?: string,
  folderId?: string,
): string {
  const scopePrefix = scopeKey ? `${scopeKey}:` : "";
  const folderSegment = folderId ? `:folder=${folderId}` : "";
  const tagSuffix = tagNames && tagNames.length > 0 ? `:tags=${tagNames.join(",")}` : "";
  return `${RESUME_PREFIX}${scopePrefix}${knowledgeBaseId}:${file.name}:${file.size}:${file.lastModified}${folderSegment}${tagSuffix}`;
}

function isTransientPartError(cause: unknown): boolean {
  if (cause instanceof TypeError) return true;
  if (cause instanceof ApiError) {
    return cause.status === 0 || cause.status === 408 || cause.status === 429 || cause.status >= 500;
  }
  return false;
}

function sleepWithAbort(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(new DOMException("upload aborted", "AbortError"));
      return;
    }
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException("upload aborted", "AbortError"));
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

export function createUploadJobs(
  files: File[],
  tagNames?: string[],
  origin?: { knowledgeBaseId?: string; folderId?: string; scopeKey?: string },
): UploadJob[] {
  return files.map((file) => ({
    id: randomUUID(),
    file,
    name: file.name,
    size: file.size,
    status: "queued" as const,
    progress: 0,
    uploadedBytes: 0,
    error: "",
    uploadId: "",
    tagNames,
    knowledgeBaseId: origin?.knowledgeBaseId,
    folderId: origin?.folderId,
    scopeKey: origin?.scopeKey,
  }));
}

export function summarizeJobs(jobs: UploadJob[]): { done: number; failed: number; pending: number; total: number } {
  let done = 0;
  let failed = 0;
  let pending = 0;
  for (const job of jobs) {
    if (job.status === "done") done += 1;
    else if (job.status === "failed" || job.status === "canceled") failed += 1;
    else pending += 1;
  }
  return { done, failed, pending, total: jobs.length };
}

function partSlice(file: File, partSize: number, partNumber: number): Blob {
  const start = partSize * (partNumber - 1);
  return file.slice(start, Math.min(start + partSize, file.size));
}

function errorMessage(cause: unknown): string {
  if (cause instanceof Error) return cause.message;
  return String(cause);
}

export type UploadQueue = ReturnType<typeof useUploadQueue>;

export function useUploadQueue(options: {
  knowledgeBaseId: string;
  folderId: string;
  scopeKey?: string;
  onUploaded: () => Promise<void> | void;
}) {
  const { knowledgeBaseId, folderId, scopeKey, onUploaded } = options;
  const [jobs, setJobs] = useState<UploadJob[]>([]);
  const [open, setOpen] = useState(false);
  // A finished job frees a slot after its state update, so the scheduler needs
  // its own trigger; waiting only on `jobs` leaves later batches queued forever.
  const [scheduleTick, setScheduleTick] = useState(0);
  const controllers = useRef(new Map<string, AbortController>());
  const running = useRef(new Set<string>());
  const started = useRef(new Set<string>());
  const mounted = useRef(true);
  const jobsRef = useRef<UploadJob[]>(jobs);
  jobsRef.current = jobs;
  const callbacks = useRef({ knowledgeBaseId, folderId, scopeKey, onUploaded });
  callbacks.current = { knowledgeBaseId, folderId, scopeKey, onUploaded };

  useEffect(() => {
    mounted.current = true;
    pruneStaleResumeEntries();
    const activeControllers = controllers.current;
    return () => {
      mounted.current = false;
      for (const controller of activeControllers.values()) {
        controller.abort();
      }
      activeControllers.clear();
    };
  }, []);

  const patch = useCallback((jobId: string, changes: Partial<UploadJob>) => {
    if (!mounted.current) return;
    setJobs((current) => current.map((job) => (job.id === jobId ? { ...job, ...changes } : job)));
  }, []);

  const runJob = useCallback(async (job: UploadJob) => {
    const kbId = job.knowledgeBaseId ?? callbacks.current.knowledgeBaseId;
    const currentFolder = job.folderId ?? callbacks.current.folderId;
    const jobScopeKey = job.scopeKey ?? callbacks.current.scopeKey;
    const uploaded = callbacks.current.onUploaded;
    const key = resumeKey(kbId, job.file, job.tagNames, jobScopeKey, currentFolder);
    const controller = new AbortController();
    controllers.current.set(job.id, controller);
    running.current.add(job.id);
    const isCurrent = () => mounted.current && !controller.signal.aborted && controllers.current.get(job.id) === controller;
    patch(job.id, { status: "running", progress: 0, uploadedBytes: 0, error: "" });
    let session: UploadSession | undefined;
    try {
      const storedId = job.uploadId || safeStorageGet(key) || "";
      if (storedId) {
        try {
          const resumed = await getUploadSession(storedId, controller.signal);
          if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
          if (resumed.status === "completed") {
            safeStorageRemove(key);
            patch(job.id, { status: "done", progress: 1, uploadedBytes: job.size });
            await uploaded();
            return;
          }
          if (["pending", "uploading", "completing"].includes(resumed.status)) {
            session = resumed;
          } else {
            // Server confirmed the previous session is aborted, expired, or failed.
            safeStorageRemove(key);
            session = undefined;
          }
        } catch (cause) {
          if (controller.signal.aborted) throw cause;
          const isPermanentClientError =
            cause instanceof ApiError &&
            cause.status >= 400 &&
            cause.status < 500 &&
            cause.status !== 401 &&
            cause.status !== 408 &&
            cause.status !== 429;
          if (isPermanentClientError) {
            safeStorageRemove(key);
            session = undefined;
          } else {
            // Preserve the resume key across transient network/5xx/401/408/429 errors so retry can resume.
            throw cause;
          }
        }
      }
      if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
      if (!session) {
        session = await createUploadSession(kbId, {
          filename: job.file.name,
          sizeBytes: job.file.size,
          mimeType: job.file.type,
          folderId: currentFolder || undefined,
          tagNames: job.tagNames && job.tagNames.length > 0 ? job.tagNames : undefined,
        }, `web-${randomUUID()}`, controller.signal);
        if (!isCurrent()) {
          void abortUploadSession(session.id).catch(() => undefined);
          throw new DOMException("upload aborted", "AbortError");
        }
      }
      safeStorageSet(key, session.id, session.expiresAt);
      patch(job.id, { uploadId: session.id });
      let parts = session.parts ?? (await getUploadSession(session.id, controller.signal)).parts ?? [];
      if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
      if (session.transport === "direct" && parts.some((part) => !part.uploaded && !part.url)) {
        session = await refreshUploadPartURLs(session.id, controller.signal);
        if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
        parts = session.parts ?? [];
      }
      const uploadedBefore = parts.filter((part) => part.uploaded).reduce((sum, part) => sum + part.sizeBytes, 0);
      let uploadedBytes = uploadedBefore;
      patch(job.id, { uploadedBytes, progress: job.size > 0 ? uploadedBytes / job.size : 0 });
      for (const part of parts) {
        if (part.uploaded) continue;
        if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
        const blob = partSlice(job.file, session.partSize, part.number);
        const send = (url?: string) => uploadSessionPart(session!, part, url, blob, (loaded) => {
          if (!isCurrent()) return;
          patch(job.id, {
            uploadedBytes: uploadedBytes + loaded,
            progress: job.size > 0 ? (uploadedBytes + loaded) / job.size : 0,
          });
        }, controller.signal);
        try {
          await send(part.url);
        } catch (cause) {
          if (controller.signal.aborted) throw cause;
          if (session.transport === "direct") {
            // Presigned URLs expire; re-sign once and retry the same part in direct mode.
            session = await refreshUploadPartURLs(session.id, controller.signal);
            if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
            const refreshed = session.parts?.find((candidate) => candidate.number === part.number);
            await send(refreshed?.url);
          } else if (isTransientPartError(cause)) {
            // Retry transient 5xx/network failures in proxy mode with bounded backoff.
            let lastCause: unknown = cause;
            let recovered = false;
            for (const delay of PROXY_PART_RETRY_DELAYS_MS) {
              await sleepWithAbort(delay, controller.signal);
              if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
              try {
                await send(part.url);
                recovered = true;
                break;
              } catch (retryCause) {
                if (controller.signal.aborted || !isTransientPartError(retryCause)) throw retryCause;
                lastCause = retryCause;
              }
            }
            if (!recovered) throw lastCause;
          } else {
            throw cause;
          }
        }
        uploadedBytes += part.sizeBytes;
        if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
        patch(job.id, { uploadedBytes, progress: job.size > 0 ? uploadedBytes / job.size : 0 });
      }
      if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
      await completeUploadSession(session.id, controller.signal);
      if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
      safeStorageRemove(key);
      patch(job.id, { status: "done", progress: 1, uploadedBytes: job.size });
      if (isCurrent()) await uploaded();
    } catch (cause) {
      if (controllers.current.get(job.id) === controller) {
        if (controller.signal.aborted || (cause instanceof DOMException && cause.name === "AbortError")) {
          patch(job.id, { status: "canceled", error: "", uploadId: "" });
        } else {
          patch(job.id, { status: "failed", error: errorMessage(cause) });
        }
      }
    } finally {
      if (controllers.current.get(job.id) === controller) {
        running.current.delete(job.id);
        controllers.current.delete(job.id);
        if (mounted.current) setScheduleTick((tick) => tick + 1);
      }
    }
  }, [patch]);

  useEffect(() => {
    if (running.current.size >= CONCURRENCY) return;
    const next = jobs.find((job) => job.status === "queued" && !started.current.has(job.id));
    if (!next) return;
    started.current.add(next.id);
    void runJob(next);
  }, [jobs, runJob, scheduleTick]);

  const enqueue = useCallback((files: File[], enqueueOptions?: { tagNames?: string[] }) => {
    if (files.length === 0) return;
    const { knowledgeBaseId: kbId, folderId: currentFolder, scopeKey: currentScope } = callbacks.current;
    const next = createUploadJobs(files, enqueueOptions?.tagNames, {
      knowledgeBaseId: kbId,
      folderId: currentFolder,
      scopeKey: currentScope,
    });
    setJobs((current) => [...current, ...next]);
    setOpen(true);
  }, []);

  const cleanupJobSession = useCallback((job: UploadJob | undefined) => {
    if (!job) return;
    const kbId = job.knowledgeBaseId ?? callbacks.current.knowledgeBaseId;
    const jobFolderId = job.folderId ?? callbacks.current.folderId;
    const jobScopeKey = job.scopeKey ?? callbacks.current.scopeKey;
    safeStorageRemove(resumeKey(kbId, job.file, job.tagNames, jobScopeKey, jobFolderId));
    if (job.uploadId) {
      void abortUploadSession(job.uploadId).catch(() => undefined);
    }
  }, []);

  const remove = useCallback((jobId: string) => {
    const job = jobsRef.current.find((candidate) => candidate.id === jobId);
    controllers.current.get(jobId)?.abort();
    cleanupJobSession(job);
    started.current.delete(jobId);
    setJobs((current) => current.filter((candidate) => candidate.id !== jobId));
  }, [cleanupJobSession]);

  const cancel = useCallback((jobId: string) => {
    const job = jobsRef.current.find((candidate) => candidate.id === jobId);
    controllers.current.get(jobId)?.abort();
    cleanupJobSession(job);
    if (!job || job.status === "canceled" || job.status === "failed") {
      started.current.delete(jobId);
      setJobs((current) => current.filter((candidate) => candidate.id !== jobId));
      return;
    }
    setJobs((current) => current.map((candidate) => candidate.id === jobId
      ? {
        ...candidate,
        status: candidate.status === "done" ? candidate.status : "canceled",
        uploadId: candidate.status === "done" ? candidate.uploadId : "",
        error: "",
      }
      : candidate));
  }, [cleanupJobSession]);

  const retry = useCallback((jobId: string) => {
    started.current.delete(jobId);
    setJobs((current) => current.map((job) => (job.id === jobId && job.status !== "running" && job.status !== "done"
      ? { ...job, status: "queued", progress: 0, uploadedBytes: 0, error: "" }
      : job)));
  }, []);

  const clearFinished = useCallback(() => {
    for (const job of jobsRef.current) {
      if (job.status !== "running" && job.status !== "queued") {
        started.current.delete(job.id);
      }
    }
    setJobs((current) => current.filter((job) => job.status === "running" || job.status === "queued"));
  }, []);

  return { jobs, open, setOpen, enqueue, cancel, remove, retry, clearFinished, summary: summarizeJobs(jobs) };
}
