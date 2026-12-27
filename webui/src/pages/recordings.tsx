import { useCallback, useEffect, useMemo, useState } from "react";
import {
  CalendarClock,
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
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { buildFloorGroups, naturalCompare, shortCamName, type DssCamLike } from "@/lib/dss-campus";
import { useAuth } from "@/store/auth";
import { serverNow } from "@/store/clock";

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
}

interface StorageInfo {
  free_bytes: number;
  total_bytes: number;
  local_recordings_bytes: number;
  webdav_enabled: boolean;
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
  const [cameras, setCameras] = useState<DssCamLike[]>([]);
  const [camError, setCamError] = useState<string | null>(null);
  const [camLoading, setCamLoading] = useState(true);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState("");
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

  const floorGroups = useMemo(() => buildFloorGroups(cameras), [cameras]);
  const allGroups = useMemo(() => [...floorGroups.groups.values()], [floorGroups]);
  const filteredGroups = useMemo(() => {
    const q = query.trim();
    if (!q) return allGroups;
    const hit = (c: DssCamLike) => shortCamName(c).includes(q) || c.id.includes(q) || (c.org || "").includes(q);
    return allGroups
      .map((g) => ({ ...g, cameras: g.cameras.filter(hit) }))
      .filter((g) => g.cameras.length > 0);
  }, [allGroups, query]);

  const toggleCam = (id: string) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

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
  const totalLocal = files.reduce((s, f) => s + (f.size_bytes || 0), 0);

  return (
    <div className="space-y-4">
      <PageHeader
        title="录制中心"
        eyebrow="服务器后台录制"
        description="录制在服务器独立运行：关掉网页、切换页面都不会中断。选好通道、画质、时长（也可以预约到点再录），系统会按当前设置帮你估算文件大小；WebDAV 凭据仍仅管理员可见。"
        actions={
          <>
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

      {/* 新建录制 */}
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-sm font-semibold">新建录制任务</h2>
          <span className="text-xs text-muted-foreground">已选 {selected.size} 路</span>
        </div>

        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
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

        <div className="grid max-h-[320px] gap-3 overflow-y-auto pr-1 sm:grid-cols-2 lg:grid-cols-3">
          {filteredGroups.map((g) => (
            <div key={g.key} className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-medium text-muted-foreground">{g.label}</span>
                <button
                  type="button"
                  className="text-xs underline text-muted-foreground"
                  onClick={() => {
                    setSelected((prev) => {
                      const next = new Set(prev);
                      const all = g.cameras.every((c) => next.has(c.id));
                      for (const c of g.cameras) {
                        if (all) next.delete(c.id);
                        else next.add(c.id);
                      }
                      return next;
                    });
                  }}
                >
                  {g.cameras.length > 0 && g.cameras.every((c) => selected.has(c.id)) ? "取消本组" : "全选本组"}
                </button>
              </div>
              <div className="flex flex-wrap gap-1.5">
                {g.cameras.map((cam) => {
                  const checked = selected.has(cam.id);
                  const task = runningMap.get(cam.id);
                  return (
                    <label
                      key={cam.id}
                      className={cn(
                        "inline-flex cursor-pointer items-center gap-1.5 rounded-md border px-2 py-1 text-xs",
                        checked ? "border-primary bg-primary/10 text-foreground" : "border-border text-muted-foreground hover:bg-accent",
                      )}
                    >
                      <input type="checkbox" checked={checked} onChange={() => toggleCam(cam.id)} className="size-3.5" />
                      <span>{shortCamName(cam)}</span>
                      {task ? (
                        <span style={{ color: "#dc2626" }}>{task.scheduled ? "已预约" : "录制中"}</span>
                      ) : null}
                    </label>
                  );
                })}
              </div>
            </div>
          ))}
          {filteredGroups.length === 0 && cameras.length > 0 ? (
            <p className="text-xs text-muted-foreground">没有匹配「{query}」的通道。</p>
          ) : null}
        </div>

        <div className="grid gap-3 border-t border-border pt-3 sm:grid-cols-2 lg:grid-cols-4">
          <fieldset className="space-y-1.5">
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
            <p className="text-[11px] text-muted-foreground">{estimate != null ? `预估约 ${fmtSize(estimate)}` : "不限时长按每小时累计"}</p>
          </fieldset>

          <fieldset className="space-y-1.5">
            <legend className="text-xs font-medium text-muted-foreground">录制时长</legend>
            <div className="flex flex-wrap gap-1.5">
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

          <label className="flex items-start gap-2 pt-5 text-sm">
            <input type="checkbox" checked={withAudio} onChange={(e) => setWithAudio(e.target.checked)} className="mt-0.5 size-4" />
            <span>
              含现场音频
              <span className="block text-[11px] text-muted-foreground">关闭后只有画面，文件更小</span>
            </span>
          </label>

          <div className="space-y-1.5">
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

        <div className="flex flex-wrap items-center gap-3 rounded-lg border border-border bg-muted/40 px-3 py-2 text-xs">
          <span className="inline-flex items-center gap-1.5">
            <Clock3 className="size-3.5" />
            预估文件大小：
            <strong className="text-foreground">{estimate != null ? fmtSize(estimate) : "不限时长（约 " + fmtSize(estimateBytes(quality, 3600, withAudio, storage?.profiles) ?? 0) + "/小时）"}</strong>
            {selected.size > 1 ? <span className="text-muted-foreground">× {selected.size} 路 ≈ {estimate != null ? fmtSize(estimate * selected.size) : "…"}</span> : null}
          </span>
          {diskWarn ? (
            <span style={{ color: "#dc2626" }}>预估超过磁盘剩余空间，请缩短时长或选 720p</span>
          ) : storage ? (
            <span className="text-muted-foreground">磁盘剩余 {fmtSize(storage.free_bytes)}</span>
          ) : null}
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" onClick={() => void start()} disabled={!canStart}>
            {scheduled ? <CalendarClock className="size-4" /> : <Circle className="size-4 fill-current" />}
            {starting ? "提交中…" : scheduled ? `预约 ${selected.size} 路录制` : `开始录制 ${selected.size} 路`}
          </Button>
          {!canStart && selected.size === 0 ? <span className="text-xs text-muted-foreground">先勾选至少一路监控</span> : null}
          {scheduled && startAtMs != null && nowMs != null && startAtMs <= nowMs - 60_000 ? (
            <span className="text-xs" style={{ color: "#dc2626" }}>预约时间已过去，请改晚一点</span>
          ) : null}
          <span className="text-xs text-muted-foreground">录制在服务器后台进行，不占用你的网络上传</span>
        </div>
      </section>

      {/* 进行中 / 预约中 */}
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-2">
        <h2 className="text-sm font-semibold">进行中 / 预约中（{activeTasks.length}）</h2>
        {activeTasks.length === 0 ? (
          <p className="text-xs text-muted-foreground">暂无正在录制或预约的任务。</p>
        ) : (
          <div className="space-y-2">
            {activeTasks.map((t) => {
              const cam = cameras.find((c) => c.id === t.cid);
              const name = cam ? shortCamName(cam) : t.label || t.cid;
              return (
                <div key={t.cid} className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border px-3 py-2 text-xs">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="size-2 shrink-0 rounded-full" style={{ backgroundColor: t.scheduled ? "#d97706" : "#ef4444" }} />
                      <span className="font-medium text-sm">{name}</span>
                      <span className="rounded border border-border px-1.5 py-0.5 text-[11px] text-muted-foreground">
                        {t.scheduled ? "预约中" : "录制中"}
                      </span>
                      <span className="text-muted-foreground">{t.quality_label || t.quality}{t.with_audio ? " · 含音频" : " · 无音频"}</span>
                    </div>
                    <div className="mt-0.5 text-muted-foreground">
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
          <span className="text-xs text-muted-foreground">按时间倒序 · 合计约 {fmtSize(totalLocal)}</span>
        </div>
        {files.length === 0 ? (
          <p className="text-xs text-muted-foreground">暂无录像文件。新建录制后，每 10 分钟合成一段会在这里出现。</p>
        ) : (
          <div className="divide-y divide-border">
            {files.map((f) => (
              <div key={f.name} className="flex flex-wrap items-center justify-between gap-2 py-2 text-xs">
                <div className="min-w-0">
                  <div className="font-medium text-sm">
                    {f.label || f.cid} <span className="font-normal text-muted-foreground">{fmtTime(f.started_at_ms)}</span>
                    {!f.complete ? <span className="ml-1.5" style={{ color: "#d97706" }}>[录制中]</span> : null}
                    {f.has_audio ? (
                      <span className="ml-1.5" style={{ color: "#059669" }}>[含声音]</span>
                    ) : (
                      <span className="ml-1.5" style={{ color: "#dc2626" }}>[无声音]</span>
                    )}
                    {f.webdav ? <span className="ml-1.5" style={{ color: "#2563eb" }}>[WebDAV]</span> : null}
                  </div>
                  <div className="truncate text-muted-foreground">{fmtSize(f.size_bytes)} · {f.name}</div>
                </div>
                <div className="flex shrink-0 items-center gap-1.5">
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

      {!isAdmin ? (
        <p className="text-xs text-muted-foreground">
          WebDAV 存储配置仅管理员可见；你拥有「视频监控」权限即可新建、停止录制和删除录像。
        </p>
      ) : (
        <p className="text-xs text-muted-foreground">
          WebDAV 配置在视频监控页的「后台录制」面板里维护（仅管理员可见）。
        </p>
      )}
    </div>
  );
}

// Keep naturalCompare referenced for future room-order sorts in this module.
void naturalCompare;
