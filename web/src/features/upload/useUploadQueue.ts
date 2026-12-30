import { useCallback, useEffect, useRef, useState } from "react";
import {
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

function safeStorageGet(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

function safeStorageSet(key: string, value: string): void {
  try {
    localStorage.setItem(key, value);
  } catch {
    // Private browsing or storage quota errors should not break uploads.
  }
}

function safeStorageRemove(key: string): void {
  try {
    localStorage.removeItem(key);
  } catch {
    // Ignore storage failures during cleanup.
  }
}

export function resumeKey(knowledgeBaseId: string, file: File, tagNames?: string[], scopeKey?: string): string {
  const scopePrefix = scopeKey ? `${scopeKey}:` : "";
  const tagSuffix = tagNames && tagNames.length > 0 ? `:tags=${tagNames.join(",")}` : "";
  return `${RESUME_PREFIX}${scopePrefix}${knowledgeBaseId}:${file.name}:${file.size}:${file.lastModified}${tagSuffix}`;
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
    const key = resumeKey(kbId, job.file, job.tagNames, jobScopeKey);
    const controller = new AbortController();
    controllers.current.set(job.id, controller);
    running.current.add(job.id);
    const isCurrent = () => mounted.current && !controller.signal.aborted && controllers.current.get(job.id) === controller;
    patch(job.id, { status: "running", progress: 0, uploadedBytes: 0, error: "" });
    let session: UploadSession | undefined;
    try {
      const storedId = job.uploadId || safeStorageGet(key) || "";
      safeStorageRemove(key);
      if (storedId) {
        try {
          const resumed = await getUploadSession(storedId, controller.signal);
          if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
          if (resumed.status === "completed") {
            patch(job.id, { status: "done", progress: 1, uploadedBytes: job.size });
            await uploaded();
            return;
          }
          if (["pending", "uploading", "completing"].includes(resumed.status)) session = resumed;
        } catch (cause) {
          if (controller.signal.aborted) throw cause;
          session = undefined;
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
      safeStorageSet(key, session.id);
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
          if (controller.signal.aborted || session.transport !== "direct") throw cause;
          // Presigned URLs expire; re-sign once and retry the same part in direct mode.
          session = await refreshUploadPartURLs(session.id, controller.signal);
          if (!isCurrent()) throw new DOMException("upload aborted", "AbortError");
          const refreshed = session.parts?.find((candidate) => candidate.number === part.number);
          await send(refreshed?.url);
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
    const jobScopeKey = job.scopeKey ?? callbacks.current.scopeKey;
    safeStorageRemove(resumeKey(kbId, job.file, job.tagNames, jobScopeKey));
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
