import { api } from "@/lib/api";
import { joinPath } from "@/lib/format";
import type { FileEntry } from "@/lib/types";
import { nameIssue, pathKey } from "./file-browser";

const CHUNK_BYTES = 1024 * 1024;

export interface UploadPlan {
  files: File[];
  conflicts: string[];
  skipped: string[];
  total: number;
}

/**
 * Filter chosen files against the current directory before writing anything.
 * - Same-name directories are never overwritten.
 * - Existing files are only overwritten when `overwrite` is true.
 * - Within one batch, later files with the same Windows name (case-insensitive) are skipped.
 */
export function planUploads(
  files: File[],
  entries: FileEntry[],
  maxBytes: number | null,
  overwrite: boolean,
): UploadPlan {
  const existing = new Map(entries.map((entry) => [pathKey(entry.name), entry]));
  const seen = new Set<string>();
  const accepted: File[] = [];
  const conflicts: string[] = [];
  const skipped: string[] = [];

  for (const file of files) {
    const issue = nameIssue(file.name);
    const key = pathKey(file.name);
    if (issue || file.size <= 0 || (maxBytes !== null && file.size > maxBytes) || seen.has(key)) {
      skipped.push(issue ? `${file.name}（${issue}）` : file.size <= 0 ? `${file.name}（空文件）` : `${file.name}（超出大小上限或重复）`);
      continue;
    }
    const match = existing.get(key);
    if (match?.is_dir) {
      skipped.push(`${file.name}（同名文件夹已存在）`);
      continue;
    }
    if (match && !overwrite) {
      conflicts.push(file.name);
      continue;
    }
    seen.add(key);
    accepted.push(file);
  }

  return { files: accepted, conflicts, skipped, total: files.length };
}

export interface UploadProgress {
  name: string;
  index: number;
  count: number;
  loaded: number;
  total: number;
  overallLoaded: number;
  overallTotal: number;
}

export interface UploadResult {
  completed: string[];
  failed: string[];
  cancelled: boolean;
}

/** Upload one file at a time in 1 MiB chunks; a failed file does not block the rest. */
export async function uploadFiles(
  uid: string,
  directory: string,
  plan: UploadPlan,
  signal: AbortSignal,
  onProgress: (progress: UploadProgress) => void,
): Promise<UploadResult> {
  const completed: string[] = [];
  const failed: string[] = [];
  const overallTotal = plan.files.reduce((sum, file) => sum + file.size, 0);
  let overallLoaded = 0;

  for (let i = 0; i < plan.files.length; i += 1) {
    if (signal.aborted) return { completed, failed, cancelled: true };
    const file = plan.files[i];
    const target = joinPath(directory, file.name);
    let offset = 0;
    try {
      while (offset < file.size) {
        if (signal.aborted) return { completed, failed, cancelled: true };
        const end = Math.min(offset + CHUNK_BYTES, file.size);
        const result = await api.writeChunk(
          uid,
          target,
          offset,
          file.slice(offset, end),
          offset === 0,
          signal,
        );
        if (!result.ok) throw new Error(result.error || "写入失败");
        offset = end;
        onProgress({
          name: file.name,
          index: i,
          count: plan.files.length,
          loaded: offset,
          total: file.size,
          overallLoaded: overallLoaded + offset,
          overallTotal,
        });
      }
      completed.push(file.name);
    } catch (error) {
      if (signal.aborted) return { completed, failed, cancelled: true };
      failed.push(`${file.name}（${error instanceof Error ? error.message : "上传失败"}）`);
    }
    overallLoaded += file.size;
  }

  return { completed, failed, cancelled: false };
}
