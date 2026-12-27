import { Suspense, lazy, useCallback, useEffect, useMemo, useState } from "react";
import {
  CalendarClock,
  Cctv,
  Circle,
  Clock3,
  Download,
  HardDrive,
  Play,
  RefreshCw,
  Search,
  Square,
  Trash2,
  X,
} from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { DssCampus2D } from "@/components/dss-campus-2d";
import { WebDavSettings } from "@/components/dss-record-panel";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { useViewport } from "@/hooks/use-viewport";
import { cn } from "@/lib/utils";
import { FLOOR_LABELS, SEGMENTS, buildFloorGroups, shortCamName, type DssCamLike } from "@/lib/dss-campus";
import { useAuth } from "@/store/auth";
import { serverNow } from "@/store/clock";

// Same lazy 3D bundle as the monitor page: watch devices never download it.
const DssCampus3D = lazy(() =>
  import("@/components/dss-campus-3d").then((mod) => ({ default: mod.DssCampus3D })),
);

type RecordViewMode = "campus2d" | "campus3d" | "groups";

function defaultRecordView(watch: boolean): RecordViewMode {
  if (watch) return "campus2d";
  try {
    const saved = sessionStorage.getItem("obs_dss_view_mode_v2");
    if (saved === "campus3d" || saved === "campus2d" || saved === "groups") return saved;
  } catch {
    /* storage disabled */
  }
  return "campus2d";
}

interface RecordTask {
  cid: string;
  label: string;
  quality: string;
  quality_label?: string;
  with_audio: boolean;
  duration_s: number | null;
  start_at_ms: number;
  record_started_at_ms: number;
  deadline_at_ms: number;
  scheduled: boolean;
  remaining_s: number | null;
  elapsed_s: number;
  estimated_bytes: number | null;
  running: boolean;
  state: string;
  last_error: string;
  segments_done: number;
  output_files?: string[];
  pending_segments?: number;
}

interface RecordFile {
  name: string;
  cid: string;
  label: string;
  started_at_ms: number;
  size_bytes: number;
  has_audio: boolean;
  complete: boolean;
  webdav?: boolean;
  upload_state?: "uploading" | "queued";
  upload_percent?: number;
  upload_sent_bytes?: number;
}

interface StorageInfo {
  free_bytes: number;
  total_bytes: number;
  local_recordings_bytes: number;
  webdav_enabled: boolean;
  webdav_status?: {
    running: boolean;
    pending: number;
    upload_file: string;
    upload_percent: number;
    upload_sent_bytes: number;
    upload_total_bytes: number;
    queued_files: string[];
    last_error: string;
    uploaded_count: number;
  };
  profiles?: Record<string, { label: string; video_bps: number }>;
}

const QUALITY_OPTIONS = [
  { key: "720p", label: "720p 省空间", hint: "约 0.28 GB/小时" },
  { key: "1080p", label: "1080p 高清", hint: "约 0.62 GB/小时" },
] as const;

const DURATION_PRESETS: Array<{ key: string; label: string; seconds: number | null }> = [
  { key: "open", label: "不限时长", seconds: null },
  { key: "30m", label: "30 分钟", seconds: 1800 },
  { key: "1h", label: "1 小时", seconds: 3600 },
  { key: "2h", label: "2 小时", seconds: 7200 },
  { key: "custom", label: "自定义…", seconds: null },
];

function fmtSize(n: number): string {
  if (n >= 1024 * 1024 * 1024) return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  if (n >= 1024) return `${Math.round(n / 1024)} KB`;
  return `${Math.max(0, n)} B`;
}

function fmtTime(ms: number): string {
  if (!ms) return "—";
  const d = new Date(ms);
  const pad = (v: number) => String(v).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function fmtDur(seconds: number | null): string {
  if (seconds == null) return "不限时长";
  if (seconds < 60) return `${seconds} 秒`;
  if (seconds < 3600) return `${Math.round(seconds / 60)} 分钟`;
  if (seconds < 86400) return `${(seconds / 3600).toFixed(seconds % 3600 === 0 ? 0 : 1)} 小时`;
  return `${(seconds / 86400).toFixed(1)} 天`;
}

function fmtRemain(seconds: number | null): string {
  if (seconds == null) return "持续中";
  if (seconds <= 0) return "收尾中";
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = seconds % 60;
  if (h > 0) return `还剩 ${h} 小时 ${m} 分`;
  if (m > 0) return `还剩 ${m} 分 ${s} 秒`;
  return `还剩 ${s} 秒`;
}

/** Mirror of server estimate_recording_bytes (QUALITY_PROFILES video_bps + 32 kbps audio). */
function estimateBytes(quality: string, durationS: number | null, withAudio: boolean, profiles?: StorageInfo["profiles"]): number | null {
  if (!durationS || durationS <= 0) return null;
  const videoBps = profiles?.[quality]?.video_bps ?? (quality === "1080p" ? 1_350_000 : 620_000);
  return Math.round(((videoBps + (withAudio ? 32_000 : 0)) * durationS) / 8);
}

function toLocalInputValue(ms: number): string {
  const d = new Date(ms);
  const pad = (v: number) => String(v).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function RecordingsPage() {
  const isAdmin = useAuth((s) => s.role === "admin");
  const viewport = useViewport();
  const isWatch = viewport === "watch";
  const [cameras, setCameras] = useState<DssCamLike[]>([]);
  const [camError, setCamError] = useState<string | null>(null);
  const [camLoading, setCamLoading] = useState(true);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState("");
  const [viewMode, setViewMode] = useState<RecordViewMode>(() => defaultRecordView(isWatch));
  const [selectedSeg, setSelectedSeg] = useState<number | null>(null);
  const [selectedFloor, setSelectedFloor] = useState<number | null>(null);

  const switchViewMode = (next: RecordViewMode) => {
    const target = isWatch && next === "campus3d" ? "campus2d" : next;
    setViewMode(target);
    try {
      sessionStorage.setItem("obs_dss_view_mode_v2", target);
    } catch {
      /* ignore */
    }
  };

  useEffect(() => {
    if (isWatch && viewMode === "campus3d") setViewMode("campus2d");
  }, [isWatch, viewMode]);

  const handleSelectFloor = useCallback((segIndex: number, floor: number) => {
    if (segIndex < 0 || floor < 0) {
      if (segIndex >= 0) {
        setSelectedSeg(segIndex);
        setSelectedFloor(null);
      } else {
        setSelectedSeg(null);
        setSelectedFloor(null);
      }
      return;
    }
    setSelectedSeg(segIndex);
    setSelectedFloor(floor);
  }, []);
  const [quality, setQuality] = useState<string>("720p");
  const [withAudio, setWithAudio] = useState(true);
  const [durationKey, setDurationKey] = useState("open");
  const [customMinutes, setCustomMinutes] = useState("60");
  const [scheduled, setScheduled] = useState(false);
  const [startAtLocal, setStartAtLocal] = useState(() => toLocalInputValue((serverNow() ?? new Date().getTime()) + 5 * 60 * 1000));
  const [tasks, setTasks] = useState<RecordTask[]>([]);
  const [files, setFiles] = useState<RecordFile[]>([]);
  const [storage, setStorage] = useState<StorageInfo | null>(null);
  const [msg, setMsg] = useState<string | null>(null);
  const [errMsg, setErrMsg] = useState<string | null>(null);
  const [starting, setStarting] = useState(false);
  const [playSrc, setPlaySrc] = useState<string | null>(null);
  const [playName, setPlayName] = useState<string>("");

  const loadCameras = useCallback(async () => {
    setCamLoading(true);
    try {
      const ctrl = new AbortController();
      const timer = window.setTimeout(() => ctrl.abort(), 15000);
      const r = await fetch("/api/v1/dss/cameras", { credentials: "include", signal: ctrl.signal });
      window.clearTimeout(timer);
      const j = await r.json().catch(() => null);
      if (!r.ok || !Array.isArray(j?.data?.cameras)) {
        throw new Error(j?.message || `通道列表获取失败（${r.status}）`);
      }
      setCameras(j.data.cameras as DssCamLike[]);
      setCamError(null);
    } catch (e) {
      setCamError(e instanceof Error ? e.message : "通道列表加载失败");
    } finally {
      setCamLoading(false);
    }
  }, []);

  const refresh = useCallback(async () => {
    try {
      const [rt, rf] = await Promise.all([
        fetch("/api/v1/dss/record/tasks", { credentials: "include" }),
        fetch("/api/v1/dss/record/files", { credentials: "include" }),
      ]);
      const jt = await rt.json().catch(() => null);
      const jf = await rf.json().catch(() => null);
      if (jt?.data) {
        setTasks(Array.isArray(jt.data.tasks) ? jt.data.tasks : []);
        if (jt.data.storage) setStorage(jt.data.storage as StorageInfo);
      }
      if (jf?.data) setFiles(Array.isArray(jf.data.files) ? jf.data.files : []);
    } catch {
      setErrMsg("读取录制状态失败，请确认网络已连接");
    }
  }, []);

  useEffect(() => {
    void loadCameras();
    void refresh();
    const t = window.setInterval(() => void refresh(), 5000);
    return () => window.clearInterval(t);
  }, [loadCameras, refresh]);

  const runningMap = useMemo(() => new Map(tasks.filter((t) => t.running).map((t) => [t.cid, t])), [tasks]);

  const { groups: floorGroups, unmapped } = useMemo(() => buildFloorGroups(cameras), [cameras]);
  const floorGroup = (seg: number, floor: number) => floorGroups.get(`${SEGMENTS[seg].prefix}${FLOOR_LABELS[floor - 1]}`);
  const activeFloorGroup = selectedSeg !== null && selectedFloor !== null ? floorGroup(selectedSeg, selectedFloor) : undefined;
  const busyCams = useMemo(() => new Set(tasks.filter((t) => t.running).map((t) => t.cid)), [tasks]);

  const toggleCam = useCallback((id: string) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }, []);

  const toggleMany = useCallback((ids: string[]) => {
    setSelected((prev) => {
      const next = new Set(prev);
      const all = ids.length > 0 && ids.every((id) => next.has(id));
      for (const id of ids) {
        if (all) next.delete(id);
        else next.add(id);
      }
      return next;
    });
  }, []);

  const searchHits = useMemo(() => {
    const q = query.trim();
    if (!q) return null;
    return cameras.filter((c) => shortCamName(c).includes(q) || c.id.includes(q) || (c.org || "").includes(q));
  }, [cameras, query]);

  const durationS: number | null = useMemo(() => {
    if (durationKey === "custom") {
      const m = Number(customMinutes);
      return Number.isFinite(m) && m > 0 ? Math.round(m * 60) : null;
    }
    return DURATION_PRESETS.find((p) => p.key === durationKey)?.seconds ?? null;
  }, [durationKey, customMinutes]);

  const estimate = estimateBytes(quality, durationS, withAudio, storage?.profiles);
  const freeBytes = storage?.free_bytes ?? 0;
  const diskWarn = estimate != null && freeBytes > 0 && estimate > freeBytes;

  const startAtMs = useMemo(() => {
    if (!scheduled) return null;
    const t = new Date(startAtLocal).getTime();
    return Number.isFinite(t) ? t : null;
  }, [scheduled, startAtLocal]);

  const nowMs = serverNow();
  const canStart = selected.size > 0 && !starting && (!scheduled || (startAtMs != null && nowMs != null && startAtMs > nowMs - 60_000));

  const start = async () => {
    if (!canStart) return;
    setStarting(true);
    setMsg(null);
    setErrMsg(null);
    try {
      const body: Record<string, unknown> = {
        cids: [...selected],
        quality,
        with_audio: withAudio,
      };
      if (durationS != null) body.duration_s = durationS;
      if (startAtMs != null) body.start_at_ms = startAtMs;
      const r = await fetch("/api/v1/dss/record/start", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const j = await r.json().catch(() => null);
      if (!r.ok) {
        setErrMsg(j?.message || `启动失败（${r.status}）`);
        return;
      }
      const started = (j?.data?.tasks || []) as RecordTask[];
      const errors = (j?.data?.errors || []) as Array<{ label: string; message: string }>;
      const when = scheduled ? `将于 ${fmtTime(startAtMs ?? serverNow() ?? new Date().getTime())} 开始` : "已开始";
      let text = `已提交 ${started.length} 路录制（${when}），关闭网页仍继续。`;
      if (errors.length) text += ` ${errors.length} 路失败：${errors.map((e) => `${e.label}：${e.message}`).join("；")}`;
      setMsg(text);
      if (errors.length && started.length === 0) setErrMsg(errors.map((e) => e.message).join("；"));
      void refresh();
    } catch {
      setErrMsg("启动录制请求失败，请检查网络后重试");
    } finally {
      setStarting(false);
    }
  };

  const stop = async (cid: string) => {
    try {
      await fetch(`/api/v1/dss/record/stop?cid=${encodeURIComponent(cid)}`, { method: "POST", credentials: "include" });
    } catch {
      setErrMsg("停止录制请求失败");
    }
    void refresh();
  };

  const dismiss = async (cid: string) => {
    try {
      await fetch(`/api/v1/dss/record/dismiss?cid=${encodeURIComponent(cid)}`, { method: "POST", credentials: "include" });
    } catch {
      setErrMsg("清除已完成记录失败");
    }
    void refresh();
  };

  const remove = async (name: string) => {
    try {
      await fetch(`/api/v1/dss/record/files/${encodeURIComponent(name)}`, { method: "DELETE", credentials: "include" });
    } catch {
      setErrMsg("删除录像请求失败");
    }
    if (playSrc && playSrc.includes(name)) {
      setPlaySrc(null);
      setPlayName("");
    }
    void refresh();
  };

  const activeTasks = tasks.filter((t) => t.running);
  const doneTasks = tasks.filter((t) => !t.running && (t.state === "done" || t.state === "error"));
  const totalLocal = files.reduce((s, f) => s + (f.size_bytes || 0), 0);
  const selectedNames = useMemo(
    () =>
      [...selected]
        .map((id) => cameras.find((c) => c.id === id))
        .filter((c): c is DssCamLike => Boolean(c))
        .map((c) => shortCamName(c)),
    [selected, cameras],
  );

  return (
    <div className="space-y-4">
      <PageHeader
        title="录制中心"
        eyebrow="服务器后台录制"
        description="三步新建录制：① 在下方点选要录的监控（可多选、整层全选）→ ② 设画质/时长/音频（可预约）→ ③ 点底部按钮开始。录制在服务器后台进行，关掉网页也继续；WebDAV 配置在本页底部（仅管理员）。"
        actions={
          <>
            <div className="flex rounded-lg border border-border bg-card p-1">
              {(
                (isWatch
                  ? [["campus2d", "楼层平面"], ["groups", "分组卡片"]]
                  : [["campus2d", "楼层平面"], ["campus3d", "3D 导览"], ["groups", "分组卡片"]]) as Array<[RecordViewMode, string]>
              ).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
                  aria-pressed={viewMode === key}
                  onClick={() => switchViewMode(key)}
                  className={cn(
                    "rounded-md px-2.5 py-1 text-xs font-medium transition-colors",
                    viewMode === key ? "bg-primary text-primary-foreground" : "text-muted-foreground hover:bg-muted",
                  )}
                >
                  {label}
                </button>
              ))}
            </div>
            <Button variant="outline" size="sm" onClick={() => void loadCameras()} disabled={camLoading}>
              <RefreshCw className={cn("size-4", camLoading && "animate-spin")} /> 刷新通道
            </Button>
            <Button variant="outline" size="sm" onClick={() => void refresh()}>
              <RefreshCw className="size-4" /> 刷新状态
            </Button>
          </>
        }
        meta={
          storage ? (
            <>
              <span className="inline-flex items-center gap-1 text-xs text-muted-foreground">
                <HardDrive className="size-3.5" />
                磁盘剩余 {fmtSize(storage.free_bytes)} / 共 {fmtSize(storage.total_bytes)}
              </span>
              <span className="text-xs text-muted-foreground">本地录像约 {fmtSize(storage.local_recordings_bytes || totalLocal)}</span>
              {storage.webdav_enabled ? <span className="text-xs" style={{ color: "#059669" }}>WebDAV 上传中</span> : null}
            </>
          ) : undefined
        }
      />

      {camError ? <ErrorBlock message={camError} onRetry={() => void loadCameras()} /> : null}
      {errMsg ? <p className="text-xs" style={{ color: "#dc2626" }} role="alert">{errMsg}</p> : null}
      {msg ? <p className="text-xs text-muted-foreground" role="status">{msg}</p> : null}

      {/* 新建录制：① 选通道 → ② 参数 → ③ 确认开始 */}
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-sm font-semibold">新建录制任务</h2>
          <span className="text-xs text-muted-foreground">
            第一步：选监控（点房间/卡片即选中，再点取消）· 已选 {selected.size} 路
          </span>
        </div>
        {selected.size === 0 ? (
          <p className="rounded-md border border-dashed border-border px-3 py-2 text-xs text-muted-foreground">
            还没选通道：先在下面点至少一路监控（可多选），选好后到「第二步」设画质时长，最后点底部按钮开始。
          </p>
        ) : null}

        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 [transform:translateY(-50%)] text-muted-foreground" />
          <input
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="搜索教室，如 301"
            className="h-9 w-full rounded-md border border-border bg-background pl-9 pr-2 text-sm"
            aria-label="搜索监控通道"
          />
        </div>

        {camLoading && cameras.length === 0 ? <LoadingBlock label="正在读取监控通道…" /> : null}
        {!camLoading && cameras.length === 0 && !camError ? (
          <EmptyBlock title="暂未读取到监控通道，请点「刷新通道」重试" />
        ) : null}

        {searchHits ? (
          <div className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-xs text-muted-foreground">搜索「{query.trim()}」命中 {searchHits.length} 路</span>
              <button type="button" className="text-xs underline text-muted-foreground" onClick={() => toggleMany(searchHits.map((c) => c.id))}>
                {searchHits.length > 0 && searchHits.every((c) => selected.has(c.id)) ? "取消命中" : "全选命中"}
              </button>
            </div>
            {searchHits.length === 0 ? (
              <p className="text-xs text-muted-foreground">没有匹配的通道。</p>
            ) : (
              <div className="flex flex-wrap gap-1.5">
                {searchHits.map((cam) => {
                  const checked = selected.has(cam.id);
                  const task = runningMap.get(cam.id);
                  return (
                    <button
                      key={cam.id}
                      type="button"
                      aria-pressed={checked}
                      onClick={() => toggleCam(cam.id)}
                      className={cn(
                        "inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs",
                        checked ? "border-primary bg-primary/10 text-foreground" : "border-border text-muted-foreground hover:bg-accent",
                      )}
                    >
                      <span>{shortCamName(cam)}</span>
                      {task ? <span style={{ color: "#dc2626" }}>{task.scheduled ? "已预约" : "录制中"}</span> : null}
                    </button>
                  );
                })}
              </div>
            )}
          </div>
        ) : null}

        {!searchHits && cameras.length > 0 ? (
          <div className="space-y-4">
            {viewMode === "campus3d" && !isWatch ? (
              <Suspense fallback={<LoadingBlock label="正在加载 3D 模型…" />}>
                <DssCampus3D
                  floorGroups={floorGroups}
                  selectedSeg={selectedSeg}
                  selectedFloor={selectedFloor}
                  onSelectFloor={handleSelectFloor}
                  onOpenCamera={toggleCam}
                  selectedCams={selected}
                  onToggleCamera={toggleCam}
                  pickMode
                />
              </Suspense>
            ) : null}
            {viewMode === "campus2d" ? (
              <DssCampus2D
                floorGroups={floorGroups}
                selectedSeg={selectedSeg}
                selectedFloor={selectedFloor}
                onSelectFloor={handleSelectFloor}
                onOpenCamera={toggleCam}
                selectedCams={selected}
                onToggleCamera={toggleCam}
                busyCams={busyCams}
              />
            ) : null}

            {activeFloorGroup && viewMode === "campus3d" && !isWatch ? (
              <section className="space-y-2.5 rounded-lg border border-border bg-card p-3 sm:p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h2 className="text-sm font-semibold">
                    {activeFloorGroup.label} · {activeFloorGroup.cameras.length} 路监控
                  </h2>
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      className="text-xs underline text-muted-foreground"
                      onClick={() => toggleMany(activeFloorGroup.cameras.map((c) => c.id))}
                    >
                      {activeFloorGroup.cameras.length > 0 && activeFloorGroup.cameras.every((c) => selected.has(c.id)) ? "取消本层" : "全选本层"}
                    </button>
                    <Button
                      size="sm"
                      variant="ghost"
                      onClick={() => {
                        setSelectedSeg(null);
                        setSelectedFloor(null);
                      }}
                    >
                      取消选中
                    </Button>
                  </div>
                </div>
                <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-3 lg:grid-cols-5">
                  {activeFloorGroup.cameras.map((cam) => {
                    const picked = selected.has(cam.id);
                    const task = runningMap.get(cam.id);
                    return (
                      <button
                        key={cam.id}
                        type="button"
                        aria-pressed={picked}
                        onClick={() => toggleCam(cam.id)}
                        className={cn(
                          "group flex flex-col items-start rounded-lg border p-3 text-left transition-colors",
                          picked ? "border-primary bg-primary/10" : "border-border bg-background hover:border-foreground/40 active:bg-muted",
                        )}
                      >
                        <div className="flex w-full items-center justify-between text-muted-foreground">
                          <Cctv className="size-4" />
                          <span className="text-xs">{picked ? "已选" : "选择"}</span>
                        </div>
                        <span className="mt-2 text-sm font-semibold text-foreground">{shortCamName(cam)}</span>
                        <span className="font-mono text-[10px] text-muted-foreground">
                          {cam.id.split("$")[0]}
                          {task ? <span style={{ color: "#dc2626" }}> · {task.scheduled ? "已预约" : "录制中"}</span> : null}
                        </span>
                      </button>
                    );
                  })}
                </div>
              </section>
            ) : null}

            {viewMode !== "groups" && unmapped.length > 0 ? (
              <section className="space-y-2 rounded-lg border border-border bg-card p-3 sm:p-4">
                <h2 className="text-sm font-semibold">其他未定位通道（{unmapped.length}）</h2>
                <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
                  {unmapped.map((cam) => {
                    const picked = selected.has(cam.id);
                    const task = runningMap.get(cam.id);
                    return (
                      <Button
                        key={cam.id}
                        size="sm"
                        variant={picked ? "default" : "outline"}
                        aria-pressed={picked}
                        onClick={() => toggleCam(cam.id)}
                      >
                        {shortCamName(cam)}
                        {task ? <span style={{ color: picked ? "#fff" : "#dc2626" }}> · {task.scheduled ? "已预约" : "录制中"}</span> : null}
                      </Button>
                    );
                  })}
                </div>
              </section>
            ) : null}

            {viewMode === "groups" ? (
              <div className="space-y-5">
                {[...floorGroups.values()].map((g) => (
                  <section key={g.key} className="min-w-0 space-y-2.5">
                    <div className="flex flex-wrap items-baseline justify-between gap-2">
                      <h2 className="text-sm font-semibold text-foreground">{g.label}</h2>
                      <span className="flex items-center gap-3 text-xs text-muted-foreground">
                        <span>{g.cameras.length} 路监控</span>
                        <button
                          type="button"
                          className="underline"
                          onClick={() => toggleMany(g.cameras.map((c) => c.id))}
                        >
                          {g.cameras.length > 0 && g.cameras.every((c) => selected.has(c.id)) ? "取消本组" : "全选本组"}
                        </button>
                      </span>
                    </div>
                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
                      {g.cameras.map((cam) => {
                        const picked = selected.has(cam.id);
                        const task = runningMap.get(cam.id);
                        return (
                          <button
                            key={cam.id}
                            type="button"
                            aria-pressed={picked}
                            onClick={() => toggleCam(cam.id)}
                            className={cn(
                              "group flex min-w-0 items-center gap-3 rounded-lg border p-3 text-left transition-colors",
                              picked ? "border-primary bg-primary/10" : "border-border bg-card hover:bg-accent",
                            )}
                          >
                            <Cctv className="size-4 shrink-0 text-muted-foreground" />
                            <span className="min-w-0 flex-1 truncate text-sm font-medium">{shortCamName(cam)}</span>
                            {task ? (
                              <span className="shrink-0 text-xs" style={{ color: "#dc2626" }}>{task.scheduled ? "已预约" : "录制中"}</span>
                            ) : null}
                            <span className={cn("size-4 shrink-0 rounded border", picked ? "border-primary bg-primary" : "border-border bg-background")} aria-hidden />
                          </button>
                        );
                      })}
                    </div>
                  </section>
                ))}
                {unmapped.length > 0 ? (
                  <section className="min-w-0 space-y-2.5">
                    <h2 className="text-sm font-semibold text-foreground">其他未定位通道</h2>
                    <div className="flex flex-wrap gap-1.5">
                      {unmapped.map((cam) => {
                        const picked = selected.has(cam.id);
                        const task = runningMap.get(cam.id);
                        return (
                          <button
                            key={cam.id}
                            type="button"
                            aria-pressed={picked}
                            onClick={() => toggleCam(cam.id)}
                            className={cn(
                              "inline-flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs",
                              picked ? "border-primary bg-primary/10 text-foreground" : "border-border text-muted-foreground hover:bg-accent",
                            )}
                          >
                            <span>{shortCamName(cam)}</span>
                            {task ? <span style={{ color: "#dc2626" }}>{task.scheduled ? "已预约" : "录制中"}</span> : null}
                          </button>
                        );
                      })}
                    </div>
                  </section>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : null}

        <div className="border-t border-border pt-3">
          <h3 className="mb-3 text-sm font-semibold">第二步：设画质、时长与音频（可预约）</h3>
          <div className="grid items-start gap-x-6 gap-y-4 sm:grid-cols-2 xl:grid-cols-4">
          <fieldset className="min-w-0 space-y-1.5">
            <legend className="text-xs font-medium text-muted-foreground">画质</legend>
            <div className="flex gap-1.5">
              {QUALITY_OPTIONS.map((o) => (
                <button
                  key={o.key}
                  type="button"
                  aria-pressed={quality === o.key}
                  onClick={() => setQuality(o.key)}
                  className={cn(
                    "rounded-md border px-2.5 py-1.5 text-xs",
                    quality === o.key ? "border-primary bg-primary text-primary-foreground" : "border-border text-muted-foreground hover:bg-accent",
                  )}
                  title={o.hint}
                >
                  {o.label}
                </button>
              ))}
            </div>
          </fieldset>

          <fieldset className="min-w-0 space-y-1.5">
            <legend className="text-xs font-medium text-muted-foreground">录制时长</legend>
            <div className="flex flex-wrap items-center gap-1.5">
              {DURATION_PRESETS.map((p) => (
                <button
                  key={p.key}
                  type="button"
                  aria-pressed={durationKey === p.key}
                  onClick={() => setDurationKey(p.key)}
                  className={cn(
                    "rounded-md border px-2.5 py-1.5 text-xs",
                    durationKey === p.key ? "border-primary bg-primary text-primary-foreground" : "border-border text-muted-foreground hover:bg-accent",
                  )}
                >
                  {p.label}
                </button>
              ))}
            </div>
            {durationKey === "custom" ? (
              <label className="flex items-center gap-1.5 text-xs text-muted-foreground">
                <input
                  type="number"
                  min={1}
                  max={10080}
                  value={customMinutes}
                  onChange={(e) => setCustomMinutes(e.target.value)}
                  className="h-8 w-20 rounded-md border border-border bg-background px-2 text-foreground"
                  aria-label="自定义分钟数"
                />
                分钟（最长 7 天）
              </label>
            ) : null}
          </fieldset>

          <div className="min-w-0 space-y-1.5">
            <p className="text-xs font-medium text-muted-foreground">音频</p>
            <label className="flex items-start gap-2 text-sm">
              <input type="checkbox" checked={withAudio} onChange={(e) => setWithAudio(e.target.checked)} className="mt-0.5 size-4" />
              <span>
                含现场音频
                <span className="block text-[11px] text-muted-foreground">关闭后只有画面，文件更小</span>
              </span>
            </label>
          </div>

          <div className="min-w-0 space-y-1.5">
            <p className="text-xs font-medium text-muted-foreground">开始时间</p>
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" checked={scheduled} onChange={(e) => setScheduled(e.target.checked)} className="size-4" />
              <CalendarClock className="size-4 shrink-0" /> 预约开始
            </label>
            {scheduled ? (
              <input
                type="datetime-local"
                value={startAtLocal}
                onChange={(e) => setStartAtLocal(e.target.value)}
                className="h-9 w-full rounded-md border border-border bg-background px-2 text-sm"
                aria-label="预约开始时间"
              />
            ) : (
              <p className="text-[11px] text-muted-foreground">勾选后到点自动开录，最多提前 30 天</p>
            )}
          </div>
          </div>
        </div>

        <div className="border-t border-border pt-3">
          <h3 className="text-sm font-semibold">第三步：确认开始</h3>
          <div className="mt-2 flex flex-wrap items-center gap-3">
            <div className="min-w-0 flex-1">
              <p className="truncate text-xs text-muted-foreground" title={selected.size === 0 ? undefined : selectedNames.join("、")}>
                {selected.size === 0
                  ? "还没选通道，点上面任意一路监控即可（可多选/整层全选）。"
                  : `${selectedNames.length > 0 ? selectedNames.join("、") : `${selected.size} 路监控`} · ${quality === "1080p" ? "1080p 高清" : "720p"} · ${fmtDur(durationS)} · ${withAudio ? "含音频" : "无音频"}${scheduled && startAtMs != null ? ` · ${fmtTime(startAtMs)} 预约` : ""}`}
              </p>
              <p className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted-foreground">
                <span className="inline-flex items-center gap-1.5">
                  <Clock3 className="size-3.5" />
                  预估大小：
                  <strong className="text-foreground">{estimate != null ? fmtSize(estimate) : "不限时长（约 " + fmtSize(estimateBytes(quality, 3600, withAudio, storage?.profiles) ?? 0) + "/小时）"}</strong>
                  {selected.size > 1 ? <span>× {selected.size} 路 ≈ {estimate != null ? fmtSize(estimate * selected.size) : "…"}</span> : null}
                </span>
                {diskWarn ? (
                  <span style={{ color: "#dc2626" }}>预估超过磁盘剩余，请缩短时长或选 720p</span>
                ) : storage ? (
                  <span>磁盘剩余 {fmtSize(storage.free_bytes)}</span>
                ) : null}
                {scheduled && startAtMs != null && nowMs != null && startAtMs <= nowMs - 60_000 ? (
                  <span style={{ color: "#dc2626" }}>预约时间已过去，请改晚一点</span>
                ) : null}
                <span>录制在服务器后台进行，关掉网页也继续。</span>
              </p>
            </div>
            <Button onClick={() => void start()} disabled={!canStart}>
              {scheduled ? <CalendarClock className="size-4" /> : <Circle className="size-4 fill-current" />}
              {starting ? "提交中…" : scheduled ? `预约 ${selected.size} 路录制` : `开始录制 ${selected.size} 路`}
            </Button>
          </div>
        </div>
      </section>

      {/* 进行中 / 预约中 */}
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-2">
        <h2 className="text-sm font-semibold">进行中 / 预约中（{activeTasks.length}）</h2>
        {activeTasks.length === 0 ? (
          <p className="text-xs text-muted-foreground">暂无正在录制或预约的任务。</p>
        ) : (
          <div className="grid gap-2 sm:grid-cols-2">
            {activeTasks.map((t) => {
              const cam = cameras.find((c) => c.id === t.cid);
              const name = cam ? shortCamName(cam) : t.label || t.cid;
              return (
                <div key={t.cid} className="space-y-1.5 rounded-lg border border-border bg-background px-3 py-2.5 text-xs">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className={cn("size-2 shrink-0 rounded-full", !t.scheduled && "animate-pulse")} style={{ backgroundColor: t.scheduled ? "#d97706" : "#ef4444" }} />
                    <span className="font-medium text-sm">{name}</span>
                    <span className="rounded border border-border px-1.5 py-0.5 text-[11px] text-muted-foreground">
                      {t.scheduled ? "预约中" : "录制中"}
                    </span>
                    <span className="text-muted-foreground">{t.quality_label || t.quality}{t.with_audio ? " · 含音频" : " · 无音频"}</span>
                  </div>
                  <div className="text-muted-foreground">
                    {t.scheduled ? (
                      <>计划 {fmtTime(t.start_at_ms)} 开始 · 时长 {fmtDur(t.duration_s)}</>
                    ) : (
                      <>
                        已录 {fmtDur(t.elapsed_s)} · {fmtRemain(t.remaining_s)} · 时长 {fmtDur(t.duration_s)}
                      </>
                    )}
                    {t.estimated_bytes ? <> · 预估约 {fmtSize(t.estimated_bytes)}</> : null}
                    {t.segments_done > 0 ? <> · 已合成 {t.segments_done} 段</> : null}
                    {t.last_error ? <span style={{ color: "#dc2626" }}> · {t.last_error}</span> : null}
                  </div>
                  <Button variant="outline" size="sm" style={{ borderColor: "#ef4444", color: "#dc2626" }} onClick={() => void stop(t.cid)}>
                    <Square className="size-3.5" /> {t.scheduled ? "取消预约" : "停止"}
                  </Button>
                </div>
              );
            })}
          </div>
        )}
      </section>

      {/* 已完成（录完保留可见直到清除；合成中/可回放/上传中状态直接标在卡上） */}
      {doneTasks.length > 0 ? (
        <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-2">
          <h2 className="text-sm font-semibold">已完成（{doneTasks.length}）</h2>
          <p className="text-xs text-muted-foreground">录完先合成文件、再传 WebDAV，这个过程直接显示在卡上；合成好就能点「回放」马上看，不用等上传完。点「清除」只移除这条记录，不删录像文件。</p>
          <div className="grid gap-2 sm:grid-cols-2">
            {doneTasks.map((t) => {
              const cam = cameras.find((c) => c.id === t.cid);
              const name = cam ? shortCamName(cam) : t.label || t.cid;
              const isError = t.state === "error";
              const outs = t.output_files || [];
              const ready = outs.filter((n) => files.some((f) => f.name === n));
              const synthesizing = (t.pending_segments ?? 0) > 0;
              const lastOut = outs.length ? outs[outs.length - 1] : null;
              const lastFile = lastOut ? files.find((f) => f.name === lastOut) : undefined;
              return (
                <div key={t.cid} className="space-y-1.5 rounded-lg border border-border bg-background px-3 py-2.5 text-xs">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="size-2 shrink-0 rounded-full" style={{ backgroundColor: isError ? "#dc2626" : "#059669" }} />
                    <span className="font-medium text-sm">{name}</span>
                    <span className="rounded border border-border px-1.5 py-0.5 text-[11px] text-muted-foreground">
                      {isError ? "录制失败" : synthesizing ? "合成中…" : "已完成"}
                    </span>
                    <span className="text-muted-foreground">{t.quality_label || t.quality}{t.with_audio ? " · 含音频" : " · 无音频"}</span>
                  </div>
                  <div className="text-muted-foreground">
                    {fmtTime(t.record_started_at_ms || t.start_at_ms)} 开始 · 时长 {fmtDur(t.duration_s)}
                    {t.segments_done > 0 ? <> · 已合成 {t.segments_done} 段</> : null}
                    {synthesizing ? <span style={{ color: "#d97706" }}> · 还有 {t.pending_segments} 段在合成（约十几秒一段）</span> : null}
                    {ready.length > 0 ? <> · {ready.length} 段可看</> : null}
                    {t.last_error ? <span style={{ color: "#dc2626" }}> · {t.last_error}</span> : null}
                  </div>
                  {lastFile?.upload_state === "uploading" ? (
                    <div className="space-y-1">
                      <div className="h-1.5 w-full overflow-hidden rounded bg-muted">
                        <div className="h-full rounded bg-[#2563eb] transition-all" style={{ width: `${Math.min(100, Math.max(0, lastFile.upload_percent ?? 0))}%` }} />
                      </div>
                      <p className="text-[11px] text-muted-foreground">正在传 WebDAV {lastFile.upload_percent ?? 0}%（{fmtSize(lastFile.upload_sent_bytes ?? 0)} / {fmtSize(lastFile.size_bytes)}），传完自动删服务器本地副本</p>
                    </div>
                  ) : lastFile?.upload_state === "queued" ? (
                    <p className="text-[11px]" style={{ color: "#d97706" }}>已合成，排队传 WebDAV…</p>
                  ) : null}
                  <div className="flex flex-wrap items-center gap-1.5">
                    {ready.length > 0 ? (
                      <Button
                        variant="outline"
                        size="sm"
                        onClick={() => {
                          setPlaySrc(`/api/v1/dss/record/files/${encodeURIComponent(ready[ready.length - 1])}/play`);
                          setPlayName(ready[ready.length - 1]);
                        }}
                      >
                        <Play className="size-3.5" /> 回放{ready.length > 1 ? `（最新一段）` : ""}
                      </Button>
                    ) : synthesizing ? (
                      <span className="text-[11px] text-muted-foreground">合成完成后这里会出现回放按钮，不用刷新页面。</span>
                    ) : outs.length === 0 && !isError ? (
                      <span className="text-[11px] text-muted-foreground">暂无合成文件（录制时间太短或未产出片段）。</span>
                    ) : null}
                    <Button variant="outline" size="sm" onClick={() => void dismiss(t.cid)}>
                      <X className="size-3.5" /> 清除
                    </Button>
                  </div>
                  {ready.length > 1 ? (
                    <p className="truncate text-[11px] text-muted-foreground">共 {ready.length} 段，全部在下方录像文件列表里。</p>
                  ) : null}
                </div>
              );
            })}
          </div>
        </section>
      ) : null}

      {/* 回放 */}
      {playSrc ? (
        <section className="rounded-xl border border-border bg-card p-3 space-y-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-xs font-medium">回放：{playName}</span>
            <Button variant="ghost" size="sm" onClick={() => { setPlaySrc(null); setPlayName(""); }}>
              <X className="size-4" /> 关闭回放
            </Button>
          </div>
          <video key={playSrc} src={playSrc} controls autoPlay playsInline className="w-full max-h-[460px] rounded bg-black" />
        </section>
      ) : null}

      {/* 历史录像 */}
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-sm font-semibold">录像文件（{files.length}）</h2>
          <span className="text-xs text-muted-foreground">
            按时间倒序 · 合计约 {fmtSize(totalLocal)}
            {storage?.webdav_status?.running && storage.webdav_status.upload_file
              ? ` · 正在传 WebDAV ${storage.webdav_status.upload_percent}%`
              : storage?.webdav_status && storage.webdav_status.pending > 0
                ? ` · WebDAV 待传 ${storage.webdav_status.pending} 个`
                : ""}
          </span>
        </div>
        {storage?.webdav_status?.running && storage.webdav_status.upload_file ? (
          <div className="space-y-1">
            <div className="h-1.5 w-full overflow-hidden rounded bg-muted">
              <div className="h-full rounded bg-[#2563eb] transition-all" style={{ width: `${Math.min(100, Math.max(0, storage.webdav_status.upload_percent))}%` }} />
            </div>
            <p className="truncate text-[11px] text-muted-foreground">
              上传中：{storage.webdav_status.upload_file} · {fmtSize(storage.webdav_status.upload_sent_bytes)} / {fmtSize(storage.webdav_status.upload_total_bytes)}（{storage.webdav_status.upload_percent}%）
            </p>
          </div>
        ) : null}
        {files.length === 0 ? (
          <p className="text-xs text-muted-foreground">暂无录像文件。新建录制后，每 10 分钟合成一段会在这里出现。</p>
        ) : (
          <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
            {files.map((f) => (
              <div key={f.name} className="flex flex-col gap-2 rounded-lg border border-border bg-background px-3 py-2.5 text-xs">
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
                    <span className="font-medium text-sm">{f.label || f.cid}</span>
                    <span className="text-muted-foreground">{fmtTime(f.started_at_ms)}</span>
                    {!f.complete ? (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#d97706" }}>录制中</span>
                    ) : null}
                    {f.has_audio ? (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#059669" }}>含声音</span>
                    ) : (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#dc2626" }}>无声音</span>
                    )}
                    {f.webdav ? (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#2563eb" }}>WebDAV</span>
                    ) : null}
                    {f.upload_state === "uploading" ? (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#d97706" }}>上传中 {f.upload_percent ?? 0}%</span>
                    ) : f.upload_state === "queued" ? (
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px]" style={{ color: "#d97706" }}>排队上传</span>
                    ) : null}
                  </div>
                  <div className="mt-0.5 truncate text-muted-foreground" title={f.name}>{fmtSize(f.size_bytes)} · {f.name}</div>
                  {f.upload_state === "uploading" ? (
                    <div className="h-1.5 w-full overflow-hidden rounded bg-muted">
                      <div className="h-full rounded bg-[#2563eb] transition-all" style={{ width: `${Math.min(100, Math.max(0, f.upload_percent ?? 0))}%` }} />
                    </div>
                  ) : null}
                </div>
                <div className="mt-auto flex items-center gap-1.5">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={!f.complete}
                    onClick={() => {
                      setPlaySrc(`/api/v1/dss/record/files/${encodeURIComponent(f.name)}/play`);
                      setPlayName(f.name);
                    }}
                  >
                    <Play className="size-3.5" /> 回放
                  </Button>
                  <a
                    href={`/api/v1/dss/record/files/${encodeURIComponent(f.name)}?download=1`}
                    download={f.name}
                    className="inline-flex h-8 items-center gap-1 rounded-md border border-border px-2.5 hover:bg-accent"
                  >
                    <Download className="size-3.5" /> 下载
                  </a>
                  <Button variant="ghost" size="icon-sm" aria-label={`删除 ${f.name}`} onClick={() => void remove(f.name)}>
                    <Trash2 className="size-3.5 text-muted-foreground" />
                  </Button>
                </div>
              </div>
            ))}
          </div>
        )}
      </section>

      {isAdmin ? <WebDavSettings /> : (
        <p className="text-xs text-muted-foreground">
          WebDAV 存储配置仅管理员可见；你拥有「视频监控」权限即可新建、停止录制和删除录像。
        </p>
      )}
    </div>
  );
}
