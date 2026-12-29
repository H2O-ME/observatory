import { useEffect, useMemo, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  ArrowDown,
  ArrowUp,
  ChevronRight,
  Copy,
  Download,
  File as FileIcon,
  Folder,
  FolderInput,
  FolderPlus,
  HardDrive,
  ListChecks,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Search,
  Trash2,
  Upload,
  X,
} from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { FeatureRouteBadge } from "@/components/route-badges";
import { ConfirmDialog } from "@/components/confirm-dialog";
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from "@/components/ui/breadcrumb";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Progress } from "@/components/ui/progress";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import { dirname, formatBytes, formatDateTime, joinPath } from "@/lib/format";
import { capabilitiesOf } from "@/lib/presence";
import { useAuth } from "@/store/auth";
import type { Device, FileEntry } from "@/lib/types";
import { cn } from "@/lib/utils";
import { FileRetrievals } from "./file-retrievals";
import {
  baseName,
  driveFree,
  driveLetter,
  driveRoot,
  driveTotal,
  formatFreeSummary,
  nameIssue,
  pathKey,
  resolvedTarget,
  searchPattern,
  sortEntries,
  type SortDir,
  type SortKey,
} from "./file-browser";
import { planUploads, uploadFiles, type UploadPlan, type UploadProgress } from "./file-uploads";

/** Remember each device's last directory in memory while the SPA session is alive. */
const lastPaths = new Map<string, string>();

function errText(error: unknown, fallback: string): string {
  return isApiError(error) ? error.message : error instanceof Error ? error.message : fallback;
}

/** Search results may carry agent `mtime_ms`; normalise to the console FileEntry shape. */
function fromOpEntry(raw: unknown): FileEntry | null {
  if (!raw || typeof raw !== "object") return null;
  const item = raw as Record<string, unknown>;
  if (typeof item.path !== "string" || !item.path) return null;
  const name = typeof item.name === "string" && item.name ? item.name : baseName(item.path);
  const time = Number(item.device_time_ms ?? item.mtime_ms ?? 0) || 0;
  return {
    name,
    path: item.path,
    is_dir: Boolean(item.is_dir),
    size: Number(item.size ?? 0) || 0,
    device_time_ms: time,
    hidden: Boolean(item.hidden),
    drive: typeof item.drive === "string" ? item.drive : "",
    free: Number(item.free ?? 0) || 0,
    filesystem: typeof item.filesystem === "string" ? item.filesystem : "",
  };
}

interface Crumb {
  label: string;
  path: string;
}

function buildCrumbs(path: string): Crumb[] {
  if (!path) return [];
  const sep = path.includes("/") && !path.includes("\\") ? "/" : "\\";
  const parts = path.split(/[\\/]/).filter(Boolean);
  const items: Crumb[] = [];
  let acc = "";
  for (const part of parts) {
    acc = !acc ? (/^[A-Za-z]:$/.test(part) ? `${part}${sep}` : part) : `${acc.replace(/[\\/]+$/, "")}${sep}${part}`;
    items.push({ label: part.endsWith(":") ? `${part}\\` : part, path: acc });
  }
  return items;
}

interface NameDialogState {
  kind: "mkdir" | "rename";
  entry?: FileEntry;
}

interface TransferDialogState {
  mode: "copy" | "move";
  entries: FileEntry[];
}

interface UploadConflictState {
  plan: UploadPlan;
  directory: string;
}

export function FilesView({ device }: { device: Device }) {
  const queryClient = useQueryClient();
  const viewport = useViewport();
  const desktop = viewport === "desktop";
  const watch = viewport === "watch";
  const capabilities = capabilitiesOf(device.presence);
  const role = useAuth((s) => s.role);
  const admin = role === "admin";
  const uid = device.uid;

  const [path, setPath] = useState(() => lastPaths.get(uid) ?? "");
  const [autoEntered, setAutoEntered] = useState(() => Boolean(lastPaths.get(uid)));
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [sortKey, setSortKey] = useState<SortKey>("name");
  const [sortDir, setSortDir] = useState<SortDir>("asc");

  const [nameDialog, setNameDialog] = useState<NameDialogState | null>(null);
  const [nameValue, setNameValue] = useState("");
  const [nameError, setNameError] = useState("");
  const [nameBusy, setNameBusy] = useState(false);

  const [transferDialog, setTransferDialog] = useState<TransferDialogState | null>(null);
  const [pendingDelete, setPendingDelete] = useState<FileEntry[] | null>(null);
  const [deleteBusy, setDeleteBusy] = useState(false);

  const [searchOpen, setSearchOpen] = useState(false);
  const [searchInput, setSearchInput] = useState("");
  const [searchRecursive, setSearchRecursive] = useState(true);
  const [searchBusy, setSearchBusy] = useState(false);
  const [searchError, setSearchError] = useState("");
  const [searchResult, setSearchResult] = useState<{ query: string; entries: FileEntry[]; truncated: boolean } | null>(null);

  const [uploadConflicts, setUploadConflicts] = useState<UploadConflictState | null>(null);
  const [overwrite, setOverwrite] = useState(false);
  const [uploadPrep, setUploadPrep] = useState(false);
  const [uploadState, setUploadState] = useState<UploadProgress | null>(null);
  const [retrievalsOpen, setRetrievalsOpen] = useState(false);
  const [feedback, setFeedback] = useState<{ tone: "ok" | "error" | "info"; text: string } | null>(null);

  const uploadAbort = useRef<AbortController | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  const canWrite = admin && capabilities.files;

  const listQuery = useQuery({
    queryKey: ["files", uid, path],
    queryFn: () => api.listFiles(uid, path),
    enabled: capabilities.files,
  });

  // Drive enumeration comes back on root listings and `drives` op; fetch once explicitly so
  // deep links / remembered directories still have the drive switcher.
  const drivesQuery = useQuery({
    queryKey: ["files", uid, "__drives"],
    queryFn: () => api.listFiles(uid, ""),
    enabled: capabilities.files,
    staleTime: 60_000,
  });

  const drives = useMemo(() => {
    const fromList = listQuery.data?.drives?.length ? listQuery.data.drives : drivesQuery.data?.drives ?? [];
    return [...fromList].sort((a, b) => driveLetter(a).localeCompare(driveLetter(b)));
  }, [listQuery.data?.drives, drivesQuery.data?.drives]);

  // Enter the first drive directly instead of landing on a separate drive-picker screen.
  useEffect(() => {
    if (autoEntered || path || !drives.length) return;
    const first = driveRoot(drives[0]);
    lastPaths.set(uid, first);
    setPath(first);
    setAutoEntered(true);
  }, [autoEntered, drives, path, uid]);

  useEffect(() => () => uploadAbort.current?.abort(), [uid]);

  const settingsQuery = useQuery({
    queryKey: ["settings", "effective", uid],
    queryFn: () => api.getEffectiveSettings(uid),
    enabled: canWrite,
    staleTime: 60_000,
  });
  const settings = settingsQuery.data?.settings ?? {};
  const writeEnabled = settings.file_write_enabled !== false;
  const maxUploadBytes = (() => {
    const mb = Number(settings.file_upload_max_mb);
    return Number.isFinite(mb) && mb > 0 ? mb * 1024 * 1024 : 512 * 1024 * 1024;
  })();

  const transfersQuery = useQuery({
    queryKey: ["file-transfers"],
    queryFn: api.listTransfers,
    enabled: capabilities.files,
    refetchInterval: (current) => {
      const rows = current.state.data?.items ?? [];
      const active = rows.some(
        (row) => row.device_uid === uid && (row.status === "pending" || row.status === "running"),
      );
      return active ? 1500 : 15_000;
    },
  });
  const transfers = (transfersQuery.data?.items ?? []).filter((item) => item.device_uid === uid);
  const activeTransfers = transfers.filter((t) => t.status === "pending" || t.status === "running").length;

  const navigateTo = (next: string) => {
    setPath(next);
    lastPaths.set(uid, next);
    setSelected(new Set());
    setSearchResult(null);
    setAutoEntered(true);
  };

  const rawEntries = useMemo(() => {
    if (searchResult) return searchResult.entries;
    return listQuery.data?.entries ?? [];
  }, [listQuery.data?.entries, searchResult]);

  const entries = useMemo(() => sortEntries(rawEntries, sortKey, sortDir), [rawEntries, sortKey, sortDir]);
  const selectedEntries = useMemo(
    () => entries.filter((entry) => selected.has(entry.path)),
    [entries, selected],
  );
  const selectedFiles = selectedEntries.filter((entry) => !entry.is_dir);
  const crumbs = useMemo(() => buildCrumbs(path), [path]);
  const parentPath = path ? dirname(path) : null;
  const currentDriveKey = (() => {
    const match = path.match(/^([A-Za-z]):/);
    return match ? `${match[1].toUpperCase()}:` : "";
  })();

  const invalidateFiles = () => {
    void queryClient.invalidateQueries({ queryKey: ["files", uid] });
  };

  const runOps = async (bodies: Array<Parameters<typeof api.fileOp>[1]>, label: string) => {
    let done = 0;
    const failures: string[] = [];
    for (const body of bodies) {
      try {
        const result = await api.fileOp(uid, body);
        if (!result.ok) throw new Error(result.error || "受控端返回失败");
        done += 1;
      } catch (error) {
        failures.push(`${body.path || ""}：${errText(error, "失败")}`);
      }
    }
    invalidateFiles();
    if (failures.length) {
      setFeedback({
        tone: done ? "info" : "error",
        text: `${label}：成功 ${done} 项，失败 ${failures.length} 项。${failures.slice(0, 2).join("；")}`,
      });
    } else {
      setFeedback({ tone: "ok", text: `${label}完成（${done} 项）` });
    }
    return failures.length === 0;
  };

  const submitName = async () => {
    if (!nameDialog || !canWrite) return;
    const value = nameValue.trim();
    const issue = nameIssue(value);
    if (issue) {
      setNameError(issue);
      return;
    }
    if (nameDialog.kind === "rename" && value === nameDialog.entry?.name) {
      setNameDialog(null);
      return;
    }
    setNameBusy(true);
    setNameError("");
    const body = nameDialog.kind === "mkdir"
      ? { op: "mkdir" as const, path: joinPath(path, value) }
      : { op: "rename" as const, path: nameDialog.entry!.path, target: joinPath(dirname(nameDialog.entry!.path) ?? path, value) };
    const ok = await runOps([body], nameDialog.kind === "mkdir" ? "新建文件夹" : "重命名");
    setNameBusy(false);
    if (ok) {
      setNameDialog(null);
      setSelected(new Set());
    } else {
      setNameError("受控端未能完成操作，名称可能已存在或没有权限");
    }
  };

  const confirmDelete = async () => {
    if (!pendingDelete || !canWrite) return;
    setDeleteBusy(true);
    const ok = await runOps(
      pendingDelete.map((entry) => ({ op: "delete" as const, path: entry.path, recursive: entry.is_dir })),
      "删除",
    );
    setDeleteBusy(false);
    if (ok) {
      setPendingDelete(null);
      setSelected(new Set());
    } else {
      setPendingDelete(null);
      setSelected(new Set());
    }
  };

  const runRetrieval = async (targets: FileEntry[]) => {
    const files = targets.filter((entry) => !entry.is_dir);
    if (!files.length) return;
    const failures: string[] = [];
    for (const entry of files) {
      try {
        await api.createTransfer(uid, entry.path, entry.size);
      } catch (error) {
        failures.push(`${entry.name}：${errText(error, "发起失败")}`);
      }
    }
    void queryClient.invalidateQueries({ queryKey: ["file-transfers"] });
    if (failures.length) {
      setFeedback({ tone: "error", text: failures.slice(0, 2).join("；") });
    } else {
      setFeedback({
        tone: "ok",
        text: files.length === 1
          ? `已开始取回 ${files[0].name}，完成后在「取回任务」下载`
          : `已提交 ${files.length} 个文件的后台取回任务`,
      });
    }
  };

  const startUpload = async (plan: UploadPlan, directory: string) => {
    if (!canWrite || uploadState || uploadPrep) return;
    setUploadConflicts(null);
    if (!plan.files.length) {
      setFeedback({ tone: "info", text: plan.skipped.length ? `没有可上传的文件：${plan.skipped[0]}` : "同名文件已跳过" });
      return;
    }
    const controller = new AbortController();
    uploadAbort.current = controller;
    setUploadState({
      name: plan.files[0].name, index: 0, count: plan.files.length,
      loaded: 0, total: plan.files[0].size, overallLoaded: 0, overallTotal: plan.files.reduce((s, f) => s + f.size, 0),
    });
    const skippedNote = plan.skipped.length ? `，跳过 ${plan.skipped.length} 项` : "";
    const result = await uploadFiles(uid, directory, plan, controller.signal, setUploadState);
    uploadAbort.current = null;
    setUploadState(null);
    invalidateFiles();
    if (result.cancelled) {
      setFeedback({ tone: "info", text: `已停止上传：完成 ${result.completed.length}/${plan.files.length} 个文件` });
    } else if (result.failed.length) {
      setFeedback({
        tone: "error",
        text: `上传完成 ${result.completed.length} 个，失败 ${result.failed.length} 个${skippedNote}：${result.failed[0]}`,
      });
    } else {
      setFeedback({ tone: "ok", text: `已上传 ${result.completed.length} 个文件${skippedNote}` });
    }
    if (fileInputRef.current) fileInputRef.current.value = "";
  };

  const onFilesPicked = async (picked: FileList | null) => {
    if (!picked?.length || !canWrite || !path) return;
    const files = Array.from(picked);
    setUploadPrep(true);
    try {
      // Re-read the directory first so conflict detection never trusts a stale cache.
      const fresh = await api.listFiles(uid, path);
      const plan = planUploads(files, fresh.entries, maxUploadBytes, false);
      if (plan.conflicts.length) {
        setOverwrite(false);
        setUploadConflicts({ plan, directory: path });
      } else {
        await startUpload(plan, path);
      }
    } catch (error) {
      setFeedback({ tone: "error", text: errText(error, "读取当前目录失败，无法上传") });
    } finally {
      setUploadPrep(false);
      if (fileInputRef.current) fileInputRef.current.value = "";
    }
  };

  const submitSearch = async () => {
    const pattern = searchPattern(searchInput);
    if (!pattern) {
      setSearchError("输入文件名或扩展名片段，例如 .log 或 作业");
      return;
    }
    setSearchBusy(true);
    setSearchError("");
    try {
      const result = await api.fileOp(uid, { op: "search", path, pattern, recursive: searchRecursive });
      const rows = Array.isArray(result.data.entries) ? result.data.entries : [];
      setSearchResult({
        query: searchInput.trim(),
        entries: rows.map(fromOpEntry).filter((item): item is FileEntry => item !== null),
        truncated: Boolean(result.data.truncated),
      });
      setSelected(new Set());
      setSearchOpen(false);
    } catch (error) {
      setSearchError(errText(error, "搜索失败"));
    } finally {
      setSearchBusy(false);
    }
  };

  if (!capabilities.files) {
    return (
      <div className="grid gap-3">
        <Banner tone="warn" title="当前无法访问文件">
          {device.presence.reason || "设备没有活动链路"}。设备恢复文件能力后此页会自动更新。
        </Banner>
      </div>
    );
  }

  const allChecked = entries.length > 0 && entries.every((entry) => selected.has(entry.path));
  const toggleAll = () => {
    if (allChecked) setSelected(new Set());
    else setSelected(new Set(entries.map((entry) => entry.path)));
  };
  const toggleOne = (entry: FileEntry) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(entry.path)) next.delete(entry.path);
      else next.add(entry.path);
      return next;
    });
  };
  const openEntry = (entry: FileEntry) => {
    if (entry.is_dir) navigateTo(entry.path);
  };
  const toggleSort = (key: SortKey) => {
    if (sortKey === key) setSortDir((dir) => (dir === "asc" ? "desc" : "asc"));
    else {
      setSortKey(key);
      setSortDir("asc");
    }
  };

  const busy = Boolean(uploadState) || uploadPrep || nameBusy || deleteBusy;
  const canUploadHere = canWrite && writeEnabled && Boolean(path) && !searchResult;
  const listError = listQuery.error && !searchResult ? errText(listQuery.error, "目录读取失败") : "";

  const openNameDialog = (state: NameDialogState) => {
    setNameValue(state.entry ? state.entry.name : "");
    setNameError("");
    setNameDialog(state);
  };

  return (
    <div
      className={cn(
        "flex w-full min-w-0 flex-col gap-3",
        desktop && "h-full min-h-0 overflow-hidden",
      )}
    >
      {/* Workspace card: drive switcher + path + actions + list share one frame. */}
      <section className="flex min-h-0 min-w-0 flex-1 flex-col rounded-lg border border-border bg-card">
        <div className="flex min-w-0 flex-col gap-2.5 border-b border-border px-3 py-2.5 sm:px-4">
          {/* Drive switcher + location */}
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <div className="flex min-w-0 flex-wrap items-center gap-1.5" role="group" aria-label="驱动器">
              {drives.map((drive) => {
                const letter = driveLetter(drive);
                const active = currentDriveKey === letter;
                const free = driveFree(drive);
                return (
                  <Button
                    key={drive.path || letter}
                    size="sm"
                    variant={active ? "default" : "outline"}
                    aria-pressed={active}
                    title={formatFreeSummary(free, driveTotal(drive))}
                    onClick={() => navigateTo(driveRoot(drive))}
                    className={cn("font-mono", !desktop && "min-h-11")}
                  >
                    <HardDrive data-icon="inline-start" aria-hidden />
                    {letter}
                    {!watch && free !== null ? (
                      <span className={cn("font-sans text-xs font-normal", active ? "text-primary-foreground/80" : "text-muted-foreground")}>
                        {formatBytes(free)} 可用
                      </span>
                    ) : null}
                  </Button>
                );
              })}
              {!drives.length ? <span className="text-xs text-muted-foreground">正在读取驱动器…</span> : null}
            </div>

            <div className="ml-auto flex min-w-0 items-center gap-1">
              <Button
                size="icon-sm"
                variant="ghost"
                aria-label="返回上级目录"
                title="上级目录"
                disabled={!parentPath}
                onClick={() => parentPath && navigateTo(parentPath)}
              >
                <ArrowUp aria-hidden />
              </Button>
              <Button
                size="icon-sm"
                variant="ghost"
                aria-label="刷新目录"
                title="刷新"
                disabled={listQuery.isFetching}
                onClick={() => {
                  void listQuery.refetch();
                  void drivesQuery.refetch();
                }}
              >
                <RefreshCw className={cn(listQuery.isFetching && "animate-spin")} aria-hidden />
              </Button>
            </div>
          </div>

          {/* Breadcrumb + search context */}
          <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
            {searchResult ? (
              <div className="flex min-w-0 items-center gap-2 text-sm">
                <span className="truncate">搜索「{searchResult.query}」：{searchResult.entries.length} 项</span>
                <Button size="xs" variant="ghost" onClick={() => setSearchResult(null)}>
                  <X data-icon="inline-start" aria-hidden />
                  返回目录
                </Button>
              </div>
            ) : (
              <Breadcrumb className="min-w-0">
                <BreadcrumbList className="flex-nowrap overflow-x-auto text-xs sm:text-sm">
                  {crumbs.map((crumb, index) => (
                    <span key={crumb.path} className="contents">
                      {index > 0 ? (
                        <BreadcrumbSeparator>
                          <ChevronRight />
                        </BreadcrumbSeparator>
                      ) : null}
                      <BreadcrumbItem className="shrink-0">
                        {index === crumbs.length - 1 ? (
                          <BreadcrumbPage className="font-medium">{crumb.label}</BreadcrumbPage>
                        ) : (
                          <button
                            type="button"
                            className="font-mono text-muted-foreground hover:text-foreground"
                            onClick={() => navigateTo(crumb.path)}
                          >
                            {crumb.label}
                          </button>
                        )}
                      </BreadcrumbItem>
                    </span>
                  ))}
                </BreadcrumbList>
              </Breadcrumb>
            )}

            {/* Primary actions */}
            <div className="flex min-w-0 flex-wrap items-center gap-1.5">
              {canWrite ? (
                <>
                  <Button
                    size="sm"
                    variant="default"
                    disabled={!canUploadHere || busy}
                    title={!path ? "请先进入一个目录" : !writeEnabled ? "服务端已关闭允许写入文件" : undefined}
                    onClick={() => fileInputRef.current?.click()}
                  >
                    {uploadPrep ? <Spinner data-icon="inline-start" /> : <Upload data-icon="inline-start" aria-hidden />}
                    上传
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!canUploadHere || busy}
                    onClick={() => openNameDialog({ kind: "mkdir" })}
                  >
                    <FolderPlus data-icon="inline-start" aria-hidden />
                    新建文件夹
                  </Button>
                </>
              ) : null}
              <Button
                size="sm"
                variant="outline"
                onClick={() => {
                  setSearchInput("");
                  setSearchError("");
                  setSearchOpen(true);
                }}
              >
                <Search data-icon="inline-start" aria-hidden />
                搜索
              </Button>
              <Button size="sm" variant="outline" onClick={() => setRetrievalsOpen(true)}>
                取回任务
                {activeTransfers > 0 ? (
                  <span className="tnum ml-1 inline-flex h-4 min-w-4 items-center justify-center rounded-full bg-primary px-1 text-[11px] leading-none text-primary-foreground">
                    {activeTransfers}
                  </span>
                ) : null}
              </Button>
              <span className="ml-1 inline-flex items-center text-xs text-muted-foreground">
                链路<FeatureRouteBadge device={device} feature="files" className="ml-1" />
              </span>
            </div>
          </div>

          {/* Selection action bar: replaces nothing, only appears when items are picked. */}
          {selected.size > 0 ? (
            <div className="flex min-w-0 flex-wrap items-center gap-1.5 rounded-md bg-muted px-2.5 py-1.5">
              <span className="tnum mr-1 flex items-center gap-1 text-xs font-medium text-foreground">
                <ListChecks className="size-3.5" aria-hidden />
                已选 {selected.size} 项
              </span>
              <Button
                size="xs"
                variant="outline"
                disabled={!selectedFiles.length || busy}
                onClick={() => void runRetrieval(selectedEntries)}
              >
                <Download data-icon="inline-start" aria-hidden />
                取回{selectedFiles.length > 1 ? ` ${selectedFiles.length}` : ""}
              </Button>
              {canWrite && writeEnabled ? (
                <>
                  <Button
                    size="xs"
                    variant="outline"
                    disabled={busy}
                    onClick={() => setTransferDialog({ mode: "copy", entries: selectedEntries })}
                  >
                    <Copy data-icon="inline-start" aria-hidden />
                    复制到
                  </Button>
                  <Button
                    size="xs"
                    variant="outline"
                    disabled={busy}
                    onClick={() => setTransferDialog({ mode: "move", entries: selectedEntries })}
                  >
                    <FolderInput data-icon="inline-start" aria-hidden />
                    移动到
                  </Button>
                  {selectedEntries.length === 1 ? (
                    <Button
                      size="xs"
                      variant="outline"
                      disabled={busy}
                      onClick={() => openNameDialog({ kind: "rename", entry: selectedEntries[0] })}
                    >
                      <Pencil data-icon="inline-start" aria-hidden />
                      重命名
                    </Button>
                  ) : null}
                  <Button
                    size="xs"
                    variant="ghost"
                    className="text-destructive hover:text-destructive"
                    disabled={busy}
                    onClick={() => setPendingDelete(selectedEntries)}
                  >
                    <Trash2 data-icon="inline-start" aria-hidden />
                    删除
                  </Button>
                </>
              ) : null}
              <Button size="xs" variant="ghost" className="ml-auto" onClick={() => setSelected(new Set())}>
                取消选择
              </Button>
            </div>
          ) : null}

          {uploadState ? (
            <div className="flex min-w-0 items-center gap-3 rounded-md border border-border px-3 py-2">
              <div className="min-w-0 flex-1">
                <div className="flex min-w-0 items-center justify-between gap-2 text-xs">
                  <span className="truncate">
                    上传 {uploadState.name}（第 {uploadState.index + 1}/{uploadState.count} 个）
                  </span>
                  <span className="tnum shrink-0 text-muted-foreground">
                    {formatBytes(uploadState.loaded)} / {formatBytes(uploadState.total)}
                  </span>
                </div>
                <Progress
                  className="mt-1.5"
                  value={uploadState.total > 0 ? Math.min(100, Math.round((uploadState.loaded / uploadState.total) * 100)) : 0}
                />
              </div>
              <Button size="xs" variant="ghost" onClick={() => uploadAbort.current?.abort()}>
                停止
              </Button>
            </div>
          ) : null}

          {feedback ? (
            <Banner tone={feedback.tone === "ok" ? "ok" : feedback.tone === "error" ? "error" : "info"}>
              <span className="flex min-w-0 items-start justify-between gap-3">
                <span className="min-w-0 break-words">{feedback.text}</span>
                <button type="button" className="shrink-0 underline underline-offset-2" onClick={() => setFeedback(null)}>
                  关闭
                </button>
              </span>
            </Banner>
          ) : null}
          {listQuery.data?.truncated || searchResult?.truncated ? (
            <Banner tone="info">结果条目过多，受控端已截断显示；可用搜索缩小范围。</Banner>
          ) : null}
        </div>

        {/* List header */}
        {!watch ? (
          <div className="grid shrink-0 grid-cols-[2rem_minmax(0,1fr)_6.5rem_10.5rem_6.5rem] items-center gap-2 border-b border-border bg-muted px-3 py-1.5 text-xs text-muted-foreground sm:px-4 lg:grid-cols-[2rem_minmax(0,1fr)_7rem_11rem_6.5rem]">
            <label className="flex size-6 items-center justify-center">
              <input
                type="checkbox"
                checked={allChecked}
                onChange={toggleAll}
                aria-label="全选当前列表"
                className="size-4 accent-foreground"
              />
            </label>
            <button type="button" className="flex items-center gap-1 text-left font-medium hover:text-foreground" onClick={() => toggleSort("name")}>
              名称
              {sortKey === "name" ? <ArrowUp className="size-3" aria-hidden /> : null}
            </button>
            <button type="button" className="flex items-center justify-end gap-1 text-right font-medium hover:text-foreground" onClick={() => toggleSort("size")}>
              大小
              {sortKey === "size" ? <ArrowUp className="size-3" aria-hidden /> : null}
            </button>
            <button type="button" className="flex items-center justify-end gap-1 text-right font-medium hover:text-foreground" onClick={() => toggleSort("device_time_ms")}>
              修改时间
              {sortKey === "device_time_ms" ? <ArrowUp className="size-3" aria-hidden /> : null}
            </button>
            <span className="sr-only">操作</span>
          </div>
        ) : null}

        {/* Scrollable body: internal scroll on desktop, document scroll on mobile/watch. */}
        <div className={cn("min-w-0", desktop && "min-h-0 flex-1 overflow-y-auto overscroll-contain")}>
          {listQuery.isLoading && !entries.length && !searchResult ? (
            <div className="p-3"><LoadingBlock label="正在读取目录…" rows={6} /></div>
          ) : listError ? (
            <div className="grid gap-3 p-3">
              <ErrorBlock message={listError} retryable onRetry={() => void listQuery.refetch()} />
              {parentPath ? (
                <div>
                  <Button size="sm" variant="outline" onClick={() => navigateTo(parentPath)}>返回上级目录</Button>
                </div>
              ) : null}
            </div>
          ) : !entries.length ? (
            <EmptyBlock
              title={searchResult ? "没有匹配的文件或文件夹" : "这个文件夹是空的"}
              description={
                searchResult
                  ? "试试更短的关键字，或勾选包含子目录搜索。"
                  : canUploadHere
                    ? "可以上传文件，或新建一个文件夹。"
                    : "可切换上方盘符或返回上级目录浏览。"
              }
              className="py-10"
            />
          ) : (
            <ul className="min-w-0 divide-y divide-border/70" role="list">
              {entries.map((entry) => {
                const checked = selected.has(entry.path);
                const isSearchItem = Boolean(searchResult);
                return (
                  <li
                    key={entry.path}
                    className={cn(
                      "group min-w-0 items-center gap-2 px-3 transition-colors sm:px-4",
                      desktop
                        ? "grid grid-cols-[2rem_minmax(0,1fr)_6.5rem_10.5rem_6.5rem] lg:grid-cols-[2rem_minmax(0,1fr)_7rem_11rem_6.5rem]"
                        : "flex",
                      desktop ? "min-h-10 py-1.5" : watch ? "min-h-11 py-2" : "min-h-14 py-2",
                      checked ? "bg-accent" : "hover:bg-accent/60",
                      entry.hidden && "opacity-65",
                    )}
                  >
                    <label className="flex size-6 shrink-0 items-center justify-center">
                      <input
                        type="checkbox"
                        checked={checked}
                        onChange={() => toggleOne(entry)}
                        aria-label={`选择 ${entry.name}`}
                        className={cn("size-4 accent-foreground", watch && "size-5")}
                      />
                    </label>

                    <div className="min-w-0 flex-1">
                      <div className="flex min-w-0 items-center gap-2">
                        {entry.is_dir ? (
                          <Folder className="size-4 shrink-0 text-muted-foreground" aria-hidden />
                        ) : (
                          <FileIcon className="size-4 shrink-0 text-muted-foreground" aria-hidden />
                        )}
                        {entry.is_dir && !isSearchItem ? (
                          <button
                            type="button"
                            className={cn(
                              "min-w-0 truncate text-left font-medium text-foreground hover:underline underline-offset-4",
                              !desktop && "min-h-8",
                            )}
                            title={entry.path}
                            onClick={() => openEntry(entry)}
                          >
                            {entry.name}
                          </button>
                        ) : (
                          <button
                            type="button"
                            className="min-w-0 truncate text-left text-foreground hover:underline underline-offset-4"
                            title={entry.path}
                            onClick={() => toggleOne(entry)}
                          >
                            {entry.name}
                          </button>
                        )}
                        {isSearchItem && entry.is_dir ? (
                          <span className="shrink-0 text-xs text-muted-foreground">文件夹</span>
                        ) : null}
                      </div>
                      {isSearchItem || !desktop ? (
                        <p className="mt-0.5 truncate text-xs text-muted-foreground" title={isSearchItem ? entry.path : undefined}>
                          {isSearchItem
                            ? entry.path
                            : entry.is_dir
                              ? formatDateTime(entry.device_time_ms)
                              : `${formatBytes(entry.size)} · ${formatDateTime(entry.device_time_ms)}`}
                        </p>
                      ) : null}
                    </div>

                    {desktop ? (
                      <>
                        <span className="tnum text-right text-xs text-muted-foreground">
                          {entry.is_dir ? "—" : formatBytes(entry.size)}
                        </span>
                        <span className="tnum text-right text-xs text-muted-foreground">
                          {formatDateTime(entry.device_time_ms)}
                        </span>
                      </>
                    ) : null}

                    <div className="flex min-w-0 items-center justify-end gap-1">
                      {entry.is_dir ? (
                        <Button
                          size={desktop ? "xs" : "sm"}
                          variant="ghost"
                          aria-label={`打开 ${entry.name}`}
                          onClick={() => openEntry(entry)}
                        >
                          打开
                          <ChevronRight className="size-3.5" aria-hidden />
                        </Button>
                      ) : null}
                      <DropdownMenu>
                        <DropdownMenuTrigger
                          render={
                            <Button
                              size="icon-sm"
                              variant="ghost"
                              aria-label={`${entry.name} 的更多操作`}
                              className={cn(watch && "size-11")}
                            />
                          }
                        >
                          <MoreHorizontal aria-hidden />
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end" className="w-44">
                          {entry.is_dir ? (
                            <DropdownMenuItem onClick={() => openEntry(entry)}>打开文件夹</DropdownMenuItem>
                          ) : (
                            <DropdownMenuItem onClick={() => void runRetrieval([entry])}>取回下载</DropdownMenuItem>
                          )}
                          <DropdownMenuItem onClick={() => toggleOne(entry)}>
                            {checked ? "取消选择" : "选中"}
                          </DropdownMenuItem>
                          {canWrite && writeEnabled ? (
                            <>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem onClick={() => openNameDialog({ kind: "rename", entry })}>
                                重命名
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onClick={() => setTransferDialog({ mode: "copy", entries: [entry] })}
                              >
                                复制到…
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onClick={() => setTransferDialog({ mode: "move", entries: [entry] })}
                              >
                                移动到…
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                variant="destructive"
                                onClick={() => setPendingDelete([entry])}
                              >
                                删除
                              </DropdownMenuItem>
                            </>
                          ) : null}
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </div>

        {/* Quiet footer count — one line, no tech specs. */}
        <div className="flex shrink-0 items-center justify-between border-t border-border px-3 py-1.5 text-xs text-muted-foreground sm:px-4">
          <span className="tnum">{entries.length} 个项目{selected.size ? ` · 已选 ${selected.size}` : ""}</span>
          {!desktop ? (
            <Button
              size="xs"
              variant="ghost"
              onClick={() => {
                setSortKey(sortKey === "name" ? "device_time_ms" : sortKey === "device_time_ms" ? "size" : "name");
                setSortDir("asc");
              }}
            >
              {sortKey === "name" ? "按名称" : sortKey === "size" ? "按大小" : "按时间"}
              <ArrowDown className="size-3" aria-hidden />
            </Button>
          ) : <span>{currentDriveKey || "—"}</span>}
        </div>
      </section>

      <input
        ref={fileInputRef}
        type="file"
        multiple
        className="hidden"
        onChange={(event) => void onFilesPicked(event.target.files)}
      />

      {/* New folder / Rename */}
      <Dialog
        open={nameDialog !== null}
        onOpenChange={(open) => {
          if (!open && !nameBusy) setNameDialog(null);
        }}
      >
        <DialogContent size="sm" className="min-w-0">
          <DialogHeader>
            <DialogTitle>{nameDialog?.kind === "mkdir" ? "新建文件夹" : "重命名"}</DialogTitle>
            <DialogDescription className="break-all">
              {nameDialog?.kind === "mkdir"
                ? `位置：${path}`
                : `将「${nameDialog?.entry?.name}」重命名为新名称，位置不变。`}
            </DialogDescription>
          </DialogHeader>
          <form
            className="grid gap-3"
            onSubmit={(event) => {
              event.preventDefault();
              void submitName();
            }}
          >
            <div className="grid gap-1.5">
              <Input
                autoFocus
                value={nameValue}
                onChange={(event) => {
                  setNameValue(event.target.value);
                  setNameError("");
                }}
                placeholder="名称"
                aria-label="名称"
                aria-invalid={Boolean(nameError)}
              />
              {nameError ? <p className="text-xs text-destructive">{nameError}</p> : null}
            </div>
            <DialogFooter>
              <Button type="button" size="sm" variant="outline" disabled={nameBusy} onClick={() => setNameDialog(null)}>
                取消
              </Button>
              <Button type="submit" size="sm" disabled={nameBusy || !nameValue.trim()}>
                {nameBusy ? <Spinner data-icon="inline-start" /> : null}
                确定
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Copy / Move destination picker */}
      {transferDialog ? (
        <TargetPickerDialog
          uid={uid}
          mode={transferDialog.mode}
          items={transferDialog.entries}
          sourcePath={path}
          onClose={() => setTransferDialog(null)}
          onDone={async (destDir, renamed) => {
            const bodies = transferDialog.entries.map((entry) => ({
              op: transferDialog.mode,
              path: entry.path,
              target: renamed && transferDialog.entries.length === 1 ? joinPath(destDir, renamed) : resolvedTarget(destDir, entry.name),
            }));
            const label = transferDialog.mode === "copy" ? "复制" : "移动";
            const ok = await runOps(bodies, label);
            if (ok) {
              setTransferDialog(null);
              setSelected(new Set());
            }
          }}
        />
      ) : null}

      {/* Upload conflict resolution */}
      <Dialog
        open={uploadConflicts !== null}
        onOpenChange={(open) => {
          if (!open) setUploadConflicts(null);
        }}
      >
        <DialogContent size="sm" className="min-w-0">
          <DialogHeader>
            <DialogTitle>当前目录有同名文件</DialogTitle>
            <DialogDescription>
              {uploadConflicts
                ? `检测到 ${uploadConflicts.plan.conflicts.length} 个同名文件（最多列出前 6 个）。选择覆盖或跳过它们。`
                : ""}
            </DialogDescription>
          </DialogHeader>
          {uploadConflicts ? (
            <ul className="max-h-32 overflow-y-auto rounded-md border border-border p-2 text-xs">
              {uploadConflicts.plan.conflicts.slice(0, 6).map((name) => (
                <li key={name} className="truncate py-0.5 font-mono">{name}</li>
              ))}
            </ul>
          ) : null}
          <label className="flex items-center justify-between gap-3 rounded-md border border-border px-3 py-2 text-sm">
            <span>覆盖目标目录中的同名文件</span>
            <Switch checked={overwrite} onCheckedChange={(value) => setOverwrite(Boolean(value))} />
          </label>
          <DialogFooter className="flex-wrap">
            <Button size="sm" variant="outline" onClick={() => setUploadConflicts(null)}>取消上传</Button>
            <Button
              size="sm"
              variant="outline"
              disabled={!uploadConflicts}
              onClick={() => {
                if (!uploadConflicts) return;
                const rest = planUploads(
                  uploadConflicts.plan.files.filter((f) => !uploadConflicts.plan.conflicts.includes(f.name)),
                  [],
                  maxUploadBytes,
                  false,
                );
                void startUpload(rest, uploadConflicts.directory);
              }}
            >
              跳过同名文件
            </Button>
            <Button
              size="sm"
              disabled={!uploadConflicts}
              onClick={() => {
                if (!uploadConflicts) return;
                void startUpload(
                  planUploads(uploadConflicts.plan.files, [], maxUploadBytes, overwrite),
                  uploadConflicts.directory,
                );
              }}
            >
              {overwrite ? "覆盖并上传" : "上传"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Search */}
      <Dialog open={searchOpen} onOpenChange={setSearchOpen}>
        <DialogContent size="sm" className="min-w-0">
          <DialogHeader>
            <DialogTitle>搜索文件</DialogTitle>
            <DialogDescription className="break-all">在 {path || "当前设备"} 中按名称查找</DialogDescription>
          </DialogHeader>
          <form
            className="grid gap-4"
            onSubmit={(event) => {
              event.preventDefault();
              void submitSearch();
            }}
          >
            <Input
              autoFocus
              value={searchInput}
              onChange={(event) => {
                setSearchInput(event.target.value);
                setSearchError("");
              }}
              placeholder="例如：.log、作业、报告"
              aria-label="搜索关键词"
            />
            <label className="flex items-center justify-between gap-3 text-sm">
              <span>包含所有子文件夹</span>
              <Switch checked={searchRecursive} onCheckedChange={(value) => setSearchRecursive(Boolean(value))} />
            </label>
            {searchError ? <p className="text-xs text-destructive">{searchError}</p> : null}
            <DialogFooter>
              <Button type="button" size="sm" variant="outline" onClick={() => setSearchOpen(false)}>取消</Button>
              <Button type="submit" size="sm" disabled={searchBusy}>
                {searchBusy ? <Spinner data-icon="inline-start" /> : <Search data-icon="inline-start" aria-hidden />}
                搜索
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      <FileRetrievals
        open={retrievalsOpen}
        onOpenChange={setRetrievalsOpen}
        items={transfers}
        loading={transfersQuery.isLoading}
        error={transfersQuery.error ? errText(transfersQuery.error, "读取取回任务失败") : ""}
        onRetry={() => void transfersQuery.refetch()}
      />

      <ConfirmDialog
        open={pendingDelete !== null}
        onOpenChange={(open) => {
          if (!open && !deleteBusy) setPendingDelete(null);
        }}
        title={pendingDelete?.length === 1 ? `删除「${pendingDelete[0].name}」？` : `删除选中的 ${pendingDelete?.length ?? 0} 项？`}
        description={
          pendingDelete?.some((item) => item.is_dir)
            ? "其中包含文件夹，文件夹及其内部所有内容都会被删除。此操作在设备上直接执行，不可撤销。"
            : "文件将在设备上被删除，此操作不可撤销。"
        }
        confirmLabel="确认删除"
        busy={deleteBusy}
        onConfirm={() => void confirmDelete()}
      />
    </div>
  );
}

/** Browse destination folders visually instead of typing full paths. */
function TargetPickerDialog({
  uid,
  mode,
  items,
  sourcePath,
  onClose,
  onDone,
}: {
  uid: string;
  mode: "copy" | "move";
  items: FileEntry[];
  sourcePath: string;
  onClose: () => void;
  onDone: (destDir: string, renamedName: string) => Promise<void>;
}) {
  const initialDir = items[0] ? dirname(items[0].path) ?? sourcePath : sourcePath;
  const [dir, setDir] = useState(initialDir);
  const [newFolder, setNewFolder] = useState(false);
  const [newFolderName, setNewFolderName] = useState("");
  const [mkdirBusy, setMkdirBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const [destName, setDestName] = useState(items.length === 1 ? items[0].name : "");
  const [submitting, setSubmitting] = useState(false);

  const dirQuery = useQuery({
    queryKey: ["files", uid, "target", dir],
    queryFn: () => api.listFiles(uid, dir),
    enabled: Boolean(dir),
  });
  const rootQuery = useQuery({
    queryKey: ["files", uid, "__drives"],
    queryFn: () => api.listFiles(uid, ""),
    staleTime: 60_000,
  });
  const drives = rootQuery.data?.drives?.length ? rootQuery.data.drives : dirQuery.data?.drives ?? [];
  const subdirs = (dirQuery.data?.entries ?? []).filter((entry) => entry.is_dir);
  const existingNames = new Set((dirQuery.data?.entries ?? []).map((entry) => pathKey(entry.name)));

  const folderIssue = nameIssue(destName);
  const conflicts = items
    .map((entry) => (items.length === 1 ? destName.trim() : entry.name))
    .filter((name) => existingNames.has(pathKey(name)));
  const samePlace = pathKey(dir) === pathKey(dirname(items[0]?.path ?? "") ?? "");
  const renameAwayFromSelf = items.length === 1 && destName.trim() !== "" && destName.trim() !== items[0].name && samePlace;
  const movingIntoSelf = items.some((item) => item.is_dir && (pathKey(dir) === pathKey(item.path) || pathKey(dir).startsWith(`${pathKey(item.path)}\\`)));
  const nameError = items.length === 1 && folderIssue ? folderIssue : "";
  const sameDirBlocked = samePlace && !renameAwayFromSelf;
  const canSubmit = Boolean(dir) && !dirQuery.isFetching && !nameError && !conflicts.length && !sameDirBlocked && !movingIntoSelf && !submitting;

  const label = mode === "copy" ? "复制到" : "移动到";
  const crumbs = buildCrumbs(dir);

  const createSubfolder = async () => {
    const issue = nameIssue(newFolderName);
    if (issue) {
      setLocalError(issue);
      return;
    }
    setMkdirBusy(true);
    setLocalError("");
    try {
      const result = await api.fileOp(uid, { op: "mkdir", path: joinPath(dir, newFolderName.trim()) });
      if (!result.ok) throw new Error(result.error || "创建失败");
      setNewFolder(false);
      setNewFolderName("");
      void dirQuery.refetch();
      void new Promise((r) => setTimeout(r, 150)).then(() => dirQuery.refetch());
    } catch (error) {
      setLocalError(errText(error, "新建文件夹失败"));
    } finally {
      setMkdirBusy(false);
    }
  };

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !submitting) onClose(); }}>
      <DialogContent size="md" className="min-w-0">
        <DialogHeader>
          <DialogTitle>{label}（已选 {items.length} 项）</DialogTitle>
          <DialogDescription className="truncate" title={items.map((i) => i.name).join("、")}>
            {items.length === 1 ? items[0].name : items.slice(0, 3).map((i) => i.name).join("、") + (items.length > 3 ? "…" : "")}
          </DialogDescription>
        </DialogHeader>

        <div className="grid min-w-0 gap-3">
          <div className="flex min-w-0 flex-wrap items-center gap-1.5">
            {drives.map((drive) => (
              <Button
                key={drive.path}
                size="xs"
                variant={pathKey(driveRoot(drive)).slice(0, 2) === pathKey(dir).slice(0, 2) ? "default" : "outline"}
                onClick={() => { setDir(driveRoot(drive)); setLocalError(""); }}
              >
                {driveLetter(drive)}
              </Button>
            ))}
            <Button size="xs" variant="ghost" onClick={() => setNewFolder((v) => !v)}>
              <FolderPlus data-icon="inline-start" aria-hidden />
              在此新建文件夹
            </Button>
          </div>

          <div className="flex min-w-0 items-center gap-1 rounded-md border border-border px-2 py-1.5">
            <Button size="icon-xs" variant="ghost" aria-label="上级目录" disabled={!dirname(dir)} onClick={() => { const p = dirname(dir); if (p) setDir(p); }}>
              <ArrowUp aria-hidden />
            </Button>
            <div className="flex min-w-0 items-center gap-1 overflow-x-auto text-xs whitespace-nowrap">
              {crumbs.map((crumb, index) => (
                <span key={crumb.path} className="flex shrink-0 items-center gap-1">
                  {index > 0 ? <ChevronRight className="size-3 text-muted-foreground" aria-hidden /> : null}
                  <button type="button" className="hover:underline" onClick={() => setDir(crumb.path)}>
                    {crumb.label}
                  </button>
                </span>
              ))}
            </div>
          </div>

          {newFolder ? (
            <form
              className="flex min-w-0 items-center gap-2 rounded-md bg-muted p-2"
              onSubmit={(event) => { event.preventDefault(); void createSubfolder(); }}
            >
              <Input
                autoFocus
                value={newFolderName}
                onChange={(e) => { setNewFolderName(e.target.value); setLocalError(""); }}
                placeholder="新文件夹名称"
                className="h-8 flex-1"
              />
              <Button type="submit" size="xs" disabled={mkdirBusy}>
                {mkdirBusy ? "创建中…" : "创建"}
              </Button>
            </form>
          ) : null}

          <div className="max-h-44 min-h-28 overflow-y-auto rounded-md border border-border">
            {dirQuery.isLoading ? (
              <p className="p-3 text-xs text-muted-foreground">正在读取目录…</p>
            ) : dirQuery.error ? (
              <p className="p-3 text-xs text-destructive">{errText(dirQuery.error, "目录读取失败")}</p>
            ) : subdirs.length ? (
              <ul className="divide-y divide-border">
                {subdirs.map((sub) => (
                  <li key={sub.path}>
                    <button
                      type="button"
                      className="flex w-full min-w-0 items-center gap-2 px-3 py-2 text-left text-sm hover:bg-accent"
                      onClick={() => setDir(sub.path)}
                    >
                      <Folder className="size-4 shrink-0 text-muted-foreground" aria-hidden />
                      <span className="truncate">{sub.name}</span>
                      <ChevronRight className="ml-auto size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                    </button>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="p-3 text-xs text-muted-foreground">当前文件夹下没有其他子文件夹，可直接作为目标位置。</p>
            )}
          </div>

          {items.length === 1 ? (
            <label className="grid gap-1 text-xs text-muted-foreground">
              目标位置中的名称（可改名）
              <Input
                value={destName}
                onChange={(e) => setDestName(e.target.value)}
                className="h-9 text-sm text-foreground"
              />
            </label>
          ) : null}

          {localError ? <p className="text-xs text-destructive">{localError}</p> : null}
          {nameError ? <p className="text-xs text-destructive">{nameError}</p> : null}
          {sameDirBlocked ? (
            <p className="text-xs text-destructive">目标位置与源文件所在目录相同，请换一个文件夹{items.length === 1 ? "，或修改上方目标名称" : ""}。</p>
          ) : null}
          {movingIntoSelf ? <p className="text-xs text-destructive">不能把文件夹复制或移动到它自己或它的子文件夹里。</p> : null}
          {conflicts.length ? (
            <p className="text-xs text-destructive">
              目标位置已存在同名项目：{conflicts.slice(0, 3).join("、")}。{items.length === 1 ? "可修改上方名称。" : "请更换目标位置。"}
            </p>
          ) : null}
        </div>

        <DialogFooter>
          <Button size="sm" variant="outline" disabled={submitting} onClick={onClose}>取消</Button>
          <Button
            size="sm"
            disabled={!canSubmit}
            onClick={async () => {
              setSubmitting(true);
              try {
                await onDone(dir, destName.trim());
              } finally {
                setSubmitting(false);
              }
            }}
          >
            {submitting ? "处理中…" : `确认${mode === "copy" ? "复制" : "移动"}`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
