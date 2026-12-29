import type { FileEntry } from "@/lib/types";
import { formatBytes, joinPath } from "@/lib/format";

export type SortKey = "name" | "size" | "device_time_ms";
export type SortDir = "asc" | "desc";

const INVALID_CHARS = /[<>:"/\\|?*\u0000-\u001f]/;
const RESERVED_NAMES = /^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\..*)?$/i;

/** Windows file/folder name validation shared by mkdir, rename and upload. */
export function nameIssue(name: string): string {
  const trimmed = name.trim();
  if (!trimmed) return "名称不能为空";
  if (trimmed === "." || trimmed === "..") return "不能使用 . 或 .. 作为名称";
  if (INVALID_CHARS.test(trimmed)) return '名称不能包含 \\ / : * ? " < > | 或控制字符';
  if (/[. ]$/.test(trimmed)) return "名称不能以点或空格结尾";
  if (trimmed.length > 255) return "名称不能超过 255 个字符";
  if (RESERVED_NAMES.test(trimmed)) return "该名称是 Windows 保留名称";
  return "";
}

/** Normalize a path for Windows-style case-insensitive comparison. */
export function pathKey(path: string): string {
  return path.replace(/\//g, "\\").replace(/\\+$/, "").toLowerCase();
}

/** Last segment of a path; "" for an empty string. */
export function baseName(path: string): string {
  const cleaned = path.replace(/[\\/]+$/, "");
  const index = Math.max(cleaned.lastIndexOf("\\"), cleaned.lastIndexOf("/"));
  return index >= 0 ? cleaned.slice(index + 1) : cleaned;
}

/** Short drive label: "本地磁盘 (C:)" -> "C:". */
export function driveLetter(drive: FileEntry): string {
  if (drive.drive) return drive.drive.toUpperCase();
  const match = drive.path.match(/^[A-Za-z]:/);
  return match ? match[0].toUpperCase() : drive.path;
}

export function driveRoot(drive: FileEntry): string {
  return drive.path.endsWith("\\") || drive.path.endsWith("/") ? drive.path : `${drive.path}\\`;
}

export function driveFree(drive: FileEntry): number | null {
  return typeof drive.free === "number" && Number.isFinite(drive.free) ? drive.free : null;
}

export function driveTotal(drive: FileEntry): number | null {
  return typeof drive.size === "number" && drive.size > 0 ? drive.size : null;
}

/** Strip surrounding `*` so plain substrings and explicit globs both behave naturally. */
export function searchPattern(input: string): string {
  return input.trim().replace(/^\*+|\*+$/g, "");
}

export function sortEntries(entries: FileEntry[], key: SortKey, dir: SortDir): FileEntry[] {
  const factor = dir === "asc" ? 1 : -1;
  return [...entries].sort((a, b) => {
    if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
    let diff = 0;
    if (key === "size") diff = a.size - b.size;
    else if (key === "device_time_ms") diff = a.device_time_ms - b.device_time_ms;
    else diff = a.name.localeCompare(b.name, "zh-CN", { numeric: true, sensitivity: "base" });
    return diff * factor || a.name.localeCompare(b.name, "zh-CN", { numeric: true, sensitivity: "base" });
  });
}

/** Final remote path produced by copy/move: an existing destination directory receives `dir/name`. */
export function resolvedTarget(destinationDir: string, entryName: string): string {
  return joinPath(destinationDir, entryName);
}

export function formatFreeSummary(free: number | null, total: number | null): string {
  if (free === null) return "可用空间未上报";
  return total ? `可用 ${formatBytes(free)} / ${formatBytes(total)}` : `可用 ${formatBytes(free)}`;
}
