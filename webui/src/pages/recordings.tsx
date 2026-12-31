import { Suspense, lazy, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { ArrowLeft, Captions, Maximize, Pause, Play, RefreshCw, Volume2, VolumeX, X } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock, Pager } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { DssCampus2D } from "@/components/dss-campus-2d";
import { DssChannelGrid, DssChannelToolbar, WebDavSettings } from "@/components/dss-record-panel";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Field, FieldDescription, FieldError, FieldGroup, FieldLabel, FieldLegend, FieldSet } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Separator } from "@/components/ui/separator";
import { Switch } from "@/components/ui/switch";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { useViewport } from "@/hooks/use-viewport";
import { attachRecordingCaptions } from "@/lib/recording-captions";
import { cn } from "@/lib/utils";
import { buildFloorGroups, shortCamName, type DssCamLike } from "@/lib/dss-campus";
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
  { key: "720p", label: "720p 省空间" },
  { key: "1080p", label: "1080p 高清" },
] as const;

const DURATION_PRESETS: Array<{ key: string; label: string; seconds: number | null }> = [
  { key: "open", label: "不限时", seconds: null },
  { key: "30m", label: "30 分钟", seconds: 1800 },
  { key: "1h", label: "1 小时", seconds: 3600 },
  { key: "2h", label: "2 小时", seconds: 7200 },
  { key: "custom", label: "自定义", seconds: null },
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

function scheduleIssue(start: number | null, now: number | null) {
  if (start === null) return "";
  if (!Number.isFinite(start)) return "请选择预约时间";
  if (now === null) return "正在同步服务器时间，请稍后再试";
  if (start <= now) return "预约时间已过去，请选择之后的时间";
  if (start > now + 30 * 86400_000) return "最多提前 30 天预约";
  return "";
}

function RecordingChoice({ label, options, value, onChange }: {
  label: string;
  options: ReadonlyArray<{ key: string; label: string }>;
  value: string;
  onChange: (next: string) => void;
}) {
  return (
    <FieldSet className="gap-2">
      <FieldLegend variant="label">{label}</FieldLegend>
      <ToggleGroup aria-label={label} value={[value]} onValueChange={([next]) => { if (next) onChange(next); }}>
        {options.map((option) => (
          <ToggleGroupItem key={option.key} value={option.key}>{option.label}</ToggleGroupItem>
        ))}
      </ToggleGroup>
    </FieldSet>
  );
}

const TASK_FILTERS = [
  { value: "", label: "全部任务" },
  { value: "recording", label: "录制中" },
  { value: "scheduled", label: "预约中" },
  { value: "synthesizing", label: "合成中" },
  { value: "done", label: "已完成" },
  { value: "error", label: "录制失败" },
];
const FILE_FILTERS = [
  { value: "", label: "全部文件" },
  { value: "complete", label: "已完成" },
  { value: "recording", label: "录制中" },
  { value: "uploading", label: "上传中" },
  { value: "queued", label: "排队上传" },
  { value: "webdav", label: "WebDAV" },
];
const FILE_PAGE_SIZE = 24;
const fileColumns = "xl:grid xl:grid-cols-[minmax(0,1fr)_10.5rem_6rem_7rem] xl:items-center xl:gap-x-4";
const fileRow = "content-inset grid min-w-0 grid-cols-1 items-center gap-2 sm:grid-cols-[minmax(0,1fr)_12rem] sm:gap-x-4";

function fileStatus(file: RecordFile) {
  if (!file.complete) return "录制中";
  if (file.upload_state === "uploading") return `上传中 ${file.upload_percent ?? 0}%`;
  if (file.upload_state === "queued") return "排队上传";
  return file.webdav ? "WebDAV" : "本地";
}

function fmtClock(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return "00:00";
  const s = Math.floor(sec);
  return `${String(Math.floor(s / 60)).padStart(2, "0")}:${String(s % 60).padStart(2, "0")}`;
}

/**
 * Recording playback surface with isolated zoom and volume controls.
 * Native <video controls> volume sliders get hit by pinch/drag gestures on watch
 * faces, so native controls are used only on desktop at 1x; on watch or when
 * zoomed, a dedicated bar below the video handles playback + +/- volume buttons
 * (no draggable volume strip near the zoomed picture).
 */
type CaptionOverlayState = { enabled: boolean; text: string; status: string };

const RATES = [1, 1.5, 2, 0.5];

function RecordingPlayback({
  name,
  title,
  src,
  isWatch,
  videoRef,
  onError,
  onClose,
}: {
  name: string;
  title: string;
  src: string;
  isWatch: boolean;
  videoRef: React.RefObject<HTMLVideoElement>;
  onError: () => void;
  onClose: () => void;
}) {
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const playerBoxRef = useRef<HTMLDivElement | null>(null);
  const barRef = useRef<HTMLDivElement | null>(null);
  const captionCtl = useRef<ReturnType<typeof attachRecordingCaptions> | null>(null);
  const [caption, setCaption] = useState<CaptionOverlayState>({ enabled: false, text: "", status: "" });
  const [scale, setScale] = useState(1);
  const [tx, setTx] = useState(0);
  const [ty, setTy] = useState(0);
  const viewRef = useRef({ scale: 1, tx: 0, ty: 0 });
  const pinchRef = useRef<{ dist: number; scale: number } | null>(null);
  const panRef = useRef<{ x: number; y: number; tx: number; ty: number } | null>(null);
  const lastTapRef = useRef(0);
  const [playing, setPlaying] = useState(false);
  const [buffering, setBuffering] = useState(false);
  const [muted, setMuted] = useState(false);
  const [volume, setVolume] = useState(1);
  const [autoMuted, setAutoMuted] = useState(false);
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [rate, setRate] = useState(1);
  const [fs, setFs] = useState(false);
  const [fallbackFs, setFallbackFs] = useState(false);
  const [dragTime, setDragTime] = useState<number | null>(null);
  const [hoverTime, setHoverTime] = useState<number | null>(null);
  const dragRef = useRef(false);
  const [useProxy, setUseProxy] = useState(false);

  // Browsers block unmuted autoplay until a user gesture. Start muted playback
  // instead of leaving the frame frozen at 0:00, and offer a one-tap unmute chip.
  useEffect(() => {
    const v = videoRef.current;
    if (!v) return;
    v.play().catch(() => {
      v.muted = true;
      setMuted(true);
      setAutoMuted(true);
      v.play().catch(() => {});
    });
  }, [name, videoRef]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const ctl = attachRecordingCaptions(video, name, (enabled, status, text) => {
      setCaption({ enabled, status, text });
    });
    captionCtl.current = ctl;
    return () => {
      captionCtl.current = null;
      ctl.dispose();
    };
  }, [name, videoRef]);

  const apply = useCallback((ns: number, ntx: number, nty: number) => {
    const s = Math.max(1, Math.min(5, ns));
    const mx = (s - 1) * (wrapRef.current?.clientWidth ?? 0) / 2;
    const my = (s - 1) * (wrapRef.current?.clientHeight ?? 0) / 2;
    const nx = s === 1 ? 0 : Math.max(-mx, Math.min(mx, ntx));
    const ny = s === 1 ? 0 : Math.max(-my, Math.min(my, nty));
    viewRef.current = { scale: s, tx: nx, ty: ny };
    setScale(s);
    setTx(nx);
    setTy(ny);
  }, []);

  useEffect(() => { apply(1, 0, 0); }, [apply, name]);

  useEffect(() => {
    const onFsChange = () => setFs(Boolean(document.fullscreenElement));
    document.addEventListener("fullscreenchange", onFsChange);
    return () => document.removeEventListener("fullscreenchange", onFsChange);
  }, []);

  const toggleFullscreen = useCallback(async () => {
    if (fallbackFs) {
      setFallbackFs(false);
      return;
    }
    if (document.fullscreenElement) {
      try { await document.exitFullscreen(); } catch { /* ignore */ }
      setFallbackFs(false);
      return;
    }
    // 手表等浏览器不支持原生全屏，直接走 CSS 网页全屏。
    setFallbackFs(true);
  }, [fallbackFs]);

  const seekTo = useCallback((sec: number) => {
    const v = videoRef.current;
    if (!v || !Number.isFinite(v.duration)) return;
    v.currentTime = Math.max(0, Math.min(v.duration, sec));
  }, [videoRef]);

  const togglePlay = useCallback(() => {
    const v = videoRef.current;
    if (!v) return;
    if (v.paused) void v.play().catch(() => {});
    else v.pause();
  }, [videoRef]);

  const toggleMute = useCallback(() => {
    const v = videoRef.current;
    if (!v) return;
    v.muted = !v.muted;
    if (!v.muted) {
      if (v.volume < 0.1) v.volume = 1;
      setVolume(v.volume);
      setAutoMuted(false);
    }
    setMuted(v.muted);
  }, [videoRef]);

  // 键盘快捷键：空格播放/暂停，左右 ±5s，M 静音，F 全屏，Esc 退全屏或返回列表。
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.isContentEditable)) return;
      if (e.key === "Escape") {
        if (fallbackFs) { setFallbackFs(false); e.preventDefault(); return; }
        if (document.fullscreenElement) { void document.exitFullscreen().catch(() => {}); return; }
        e.preventDefault();
        onClose();
      } else if (e.key === " " && target?.getAttribute("role") !== "slider" && target?.tagName !== "BUTTON") {
        e.preventDefault();
        togglePlay();
      } else if (e.key === "ArrowRight") {
        seekTo((videoRef.current?.currentTime ?? 0) + 5);
      } else if (e.key === "ArrowLeft") {
        seekTo((videoRef.current?.currentTime ?? 0) - 5);
      } else if (e.key === "m" || e.key === "M") {
        toggleMute();
      } else if (e.key === "f" || e.key === "F") {
        void toggleFullscreen();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [fallbackFs, onClose, seekTo, toggleFullscreen, toggleMute, togglePlay, videoRef]);

  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const onTouchStart = (e: TouchEvent) => {
      if (e.touches.length === 2) {
        const a = e.touches[0];
        const b = e.touches[1];
        pinchRef.current = { dist: Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1, scale: viewRef.current.scale };
        panRef.current = null;
      } else if (e.touches.length === 1) {
        const t = e.touches[0];
        panRef.current = { x: t.clientX, y: t.clientY, tx: viewRef.current.tx, ty: viewRef.current.ty };
        const now = performance.now();
        if (now - lastTapRef.current < 300) {
          apply(viewRef.current.scale > 1 ? 1 : 2, 0, 0);
          lastTapRef.current = 0;
        } else {
          lastTapRef.current = now;
        }
      }
    };
    const onTouchMove = (e: TouchEvent) => {
      if (e.touches.length === 2 && pinchRef.current) {
        e.preventDefault();
        const a = e.touches[0];
        const b = e.touches[1];
        const dist = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1;
        apply(pinchRef.current.scale * (dist / pinchRef.current.dist), viewRef.current.tx, viewRef.current.ty);
      } else if (e.touches.length === 1 && panRef.current && viewRef.current.scale > 1) {
        e.preventDefault();
        const t = e.touches[0];
        apply(viewRef.current.scale, panRef.current.tx + (t.clientX - panRef.current.x), panRef.current.ty + (t.clientY - panRef.current.y));
      }
    };
    const onTouchEnd = (e: TouchEvent) => {
      if (e.touches.length < 2) pinchRef.current = null;
      if (e.touches.length === 1) {
        const t = e.touches[0];
        panRef.current = { x: t.clientX, y: t.clientY, tx: viewRef.current.tx, ty: viewRef.current.ty };
      } else if (e.touches.length === 0) {
        panRef.current = null;
      }
    };
    el.addEventListener("touchstart", onTouchStart, { passive: true });
    el.addEventListener("touchmove", onTouchMove, { passive: false });
    el.addEventListener("touchend", onTouchEnd);
    el.addEventListener("touchcancel", onTouchEnd);
    return () => {
      el.removeEventListener("touchstart", onTouchStart);
      el.removeEventListener("touchmove", onTouchMove);
      el.removeEventListener("touchend", onTouchEnd);
      el.removeEventListener("touchcancel", onTouchEnd);
    };
  }, [apply]);

  const ratioFromEvent = (clientX: number) => {
    const el = barRef.current;
    if (!el) return 0;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return 0;
    return Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
  };

  const cycleRate = () => {
    const next = RATES[(RATES.indexOf(rate) + 1) % RATES.length];
    setRate(next);
    if (videoRef.current) videoRef.current.playbackRate = next;
  };

  const chip = "border-[#3f3f46] bg-[#27272a] text-white hover:bg-[#3f3f46] hover:text-white";
  const shownTime = dragTime ?? currentTime;
  const progressPct = duration > 0 ? Math.min(100, Math.max(0, (shownTime / duration) * 100)) : 0;
  const hoverPct = duration > 0 && hoverTime != null ? Math.min(100, Math.max(0, (hoverTime / duration) * 100)) : 0;

  const playerBody = (
    <div
      ref={playerBoxRef}
      data-rec-playback
      data-fs={fallbackFs || fs ? "1" : "0"}
      className={fallbackFs
        ? "fixed inset-0 z-[60] flex flex-col justify-center bg-black text-white"
        : cn("relative mx-auto w-full max-w-full self-start overflow-hidden rounded-xl bg-black", !fs && "border border-[#27272a]")}
      style={fallbackFs ? undefined : { width: isWatch ? "100%" : "min(100%, calc(72vh * 16 / 9))" }}
    >
      <div
        ref={wrapRef}
        className={fallbackFs ? "relative w-full flex-1 min-h-0 overflow-hidden" : "ratio-16-9 relative w-full overflow-hidden"}
        style={{
          touchAction: scale > 1 || isWatch ? "none" : "pan-y pinch-zoom",
          aspectRatio: "16 / 9",
          ...(fallbackFs ? { aspectRatio: undefined } : null),
        }}
      >
        <video
          ref={videoRef}
          key={`${name}:${useProxy ? "proxy" : "direct"}`}
          src={useProxy ? `${src}?proxy=1` : src}
          controls={false}
          autoPlay
          playsInline
          onPlay={() => { setPlaying(true); setBuffering(false); }}
          onPause={() => setPlaying(false)}
          onWaiting={() => setBuffering(true)}
          onPlaying={() => setBuffering(false)}
          onCanPlay={() => setBuffering(false)}
          onTimeUpdate={(e) => {
            if (!dragRef.current) setCurrentTime(e.currentTarget.currentTime);
            if (Number.isFinite(e.currentTarget.duration)) setDuration(e.currentTarget.duration);
          }}
          onSeeked={(e) => setCurrentTime(e.currentTarget.currentTime)}
          onLoadedMetadata={(e) => {
            setDuration(e.currentTarget.duration);
            e.currentTarget.playbackRate = rate;
          }}
          onVolumeChange={(e) => {
            setMuted(e.currentTarget.muted);
            setVolume(e.currentTarget.volume);
          }}
          onClick={togglePlay}
          onDoubleClick={(e) => {
            e.preventDefault();
            apply(scale > 1 ? 1 : 2, 0, 0);
          }}
          onWheel={(e) => {
            if (isWatch) return;
            const next = scale * (e.deltaY < 0 ? 1.15 : 1 / 1.15);
            apply(next, tx, ty);
          }}
          onError={() => {
            // 直链跳转偶发失败（如上游 5xx / 网络波动）时自动回退一次服务端代理流。
            if (!useProxy) setUseProxy(true);
            else onError();
          }}
          aria-label={title}
          className="absolute inset-0 block h-full w-full object-contain"
          style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
        />
        {autoMuted && muted ? (
          <button
            type="button"
            onClick={() => toggleMute()}
            className="absolute left-2.5 z-20 rounded-full px-3 py-1 text-xs text-white shadow"
            style={{
              top: "0.625rem",
              backgroundColor: "rgba(24, 24, 27, 0.85)",
              border: "1px solid rgba(255, 255, 255, 0.25)",
            }}
          >
            已静音自动播放 · 点这里开声音
          </button>
        ) : null}
        {buffering && !dragRef.current ? (
          <div className="pointer-events-none absolute inset-0 flex items-center justify-center">
            <span className="rounded-full px-3 py-1 text-xs text-white" style={{ backgroundColor: "rgba(12,12,14,0.7)" }}>加载中…</span>
          </div>
        ) : null}
        {fallbackFs ? (
          <button
            type="button"
            onClick={() => setFallbackFs(false)}
            className="absolute right-2.5 top-2.5 z-20 rounded-full px-3 py-1 text-xs text-white"
            style={{ backgroundColor: "rgba(24,24,27,0.8)", border: "1px solid rgba(255,255,255,0.2)" }}
          >
            退出全屏
          </button>
        ) : null}
        {caption.enabled && caption.text ? (
          <div className="pointer-events-none absolute inset-x-0 bottom-2.5 flex justify-center px-3 sm:bottom-4">
            <div
              className="max-w-[92%] rounded-[10px] px-3 py-1 text-center text-[12px] font-medium leading-snug text-white sm:max-w-[80%] sm:px-4 sm:py-1.5 sm:text-[16px]"
              style={{
                backgroundColor: "rgba(12, 12, 14, 0.74)",
                border: "1px solid rgba(255, 255, 255, 0.1)",
                textShadow: "0 1px 3px rgba(0, 0, 0, 0.85)",
                backdropFilter: "blur(6px)",
              }}
            >
              {caption.text}
            </div>
          </div>
        ) : caption.enabled && caption.status ? (
          <div className="pointer-events-none absolute inset-x-3 bottom-2.5 flex justify-center sm:bottom-3">
            <span
              role="status"
              className="rounded-full px-2.5 py-0.5 text-[11px] text-white"
              style={{ backgroundColor: "rgba(12, 12, 14, 0.7)" }}
            >
              {caption.status}
            </span>
          </div>
        ) : null}
      </div>

      <div className={cn("bg-black px-2.5 pb-2 pt-1 text-white sm:px-3", fallbackFs && "shrink-0 pb-3")}>
        {/* 进度条：按住拖动只更新预览气泡，松手才 seek，避免拖动期间连发 Range 请求卡死 */}
        <div className="relative pt-1 pb-0.5">
          {(hoverTime != null || dragTime != null) && duration > 0 ? (
            <div
              className="pointer-events-none absolute -top-3 z-30 rounded px-1.5 py-0.5 text-[10px] font-medium text-white"
              style={{
                left: `${hoverTime != null && dragTime == null ? hoverPct : progressPct}%`,
                backgroundColor: "rgba(24,24,27,0.95)",
                border: "1px solid #3f3f46",
                transform: "translateX(-50%)",
              }}
            >
              {fmtClock(dragTime ?? hoverTime ?? 0)}
            </div>
          ) : null}
          <div
            ref={barRef}
            role="slider" tabIndex={0} aria-label="回放进度"
            aria-valuemin={0} aria-valuemax={Math.round(duration || 0)} aria-valuenow={Math.round(shownTime)}
            className="group relative flex h-5 w-full cursor-pointer items-center select-none"
            style={{ touchAction: "none" }}
            onPointerDown={(e) => {
              if (e.button !== 0 && e.pointerType === "mouse") return;
              e.preventDefault();
              dragRef.current = true;
              e.currentTarget.setPointerCapture(e.pointerId);
              setDragTime(ratioFromEvent(e.clientX) * (duration || 0));
            }}
            onPointerMove={(e) => {
              if (dragRef.current) {
                setDragTime(ratioFromEvent(e.clientX) * (duration || 0));
              } else if (e.pointerType === "mouse") {
                setHoverTime(ratioFromEvent(e.clientX) * (duration || 0));
              }
            }}
            onPointerUp={(e) => {
              if (dragRef.current) {
                const target = ratioFromEvent(e.clientX) * (duration || 0);
                dragRef.current = false;
                setDragTime(null);
                seekTo(target);
                setCurrentTime(target);
              }
            }}
            onPointerCancel={() => { dragRef.current = false; setDragTime(null); }}
            onPointerLeave={() => { if (!dragRef.current) setHoverTime(null); }}
            onKeyDown={(e) => {
              if (e.key === "ArrowRight") { e.stopPropagation(); seekTo(currentTime + 5); }
              if (e.key === "ArrowLeft") { e.stopPropagation(); seekTo(currentTime - 5); }
            }}
          >
            <div className="relative h-1 w-full overflow-visible rounded-full bg-[#27272a]">
              <div className="h-full rounded-full bg-white" style={{ width: `${progressPct}%` }} />
              <div
                className="absolute top-1/2 size-2.5 rounded-full bg-white opacity-0 group-hover:opacity-100"
                style={{ left: `${progressPct}%`, transform: "translate(-50%, -50%)", opacity: dragTime != null || hoverTime != null ? 1 : undefined }}
              />
            </div>
          </div>
        </div>

        <div className="mt-1 flex flex-nowrap items-center gap-1">
          <Button type="button" variant="outline" size="icon-sm" aria-label={playing ? "暂停" : "播放"} onClick={togglePlay} className={chip}>
            {playing ? <Pause /> : <Play />}
          </Button>
          <span className="tnum shrink-0 px-0.5 text-[11px] text-white sm:px-1 sm:text-xs">{fmtClock(shownTime)}/{fmtClock(duration)}</span>
          {!isWatch ? (
            <div className="ml-1 hidden items-center gap-1 sm:flex">
              <Button type="button" variant="outline" size="sm" aria-label="后退15秒" className={`${chip} shrink-0 px-2 text-xs`}
                onClick={() => seekTo(currentTime - 15)}>
                -15s
              </Button>
              <Button type="button" variant="outline" size="sm" aria-label="快进15秒" className={`${chip} shrink-0 px-2 text-xs`}
                onClick={() => seekTo(currentTime + 15)}>
                +15s
              </Button>
            </div>
          ) : null}
          <div className="ml-auto flex shrink-0 items-center gap-1">
            <Button
              type="button" variant="outline" size="sm"
              aria-label="回放实时字幕" aria-pressed={caption.enabled}
              title={caption.enabled ? "关闭回放字幕" : "开启回放字幕"}
              onClick={() => captionCtl.current?.toggle()}
              className={`${caption.enabled ? "bg-white text-[#18181b] hover:bg-[#e4e4e7] hover:text-[#18181b]" : chip} px-2 text-xs`}
            >
              <Captions />{isWatch ? "" : <span className="ml-1">字幕</span>}
            </Button>
            <div className="flex items-center gap-1">
              <Button type="button" variant="outline" size="icon-sm" aria-label={muted ? "取消静音" : "静音"} onClick={toggleMute} className={chip}>
                {muted ? <VolumeX /> : <Volume2 />}
              </Button>
              {!isWatch ? (
                <input
                  type="range" min={0} max={1} step={0.05}
                  value={muted ? 0 : volume}
                  aria-label="回放音量"
                  className="hidden h-4 w-14 cursor-pointer md:block"
                  style={{ accentColor: "#ffffff" }}
                  onChange={(e) => {
                    const nv = Number(e.currentTarget.value);
                    const v = videoRef.current;
                    if (!v) return;
                    v.volume = nv;
                    v.muted = nv === 0;
                    setVolume(nv);
                    setMuted(nv === 0);
                    if (nv > 0) setAutoMuted(false);
                  }}
                />
              ) : null}
            </div>
            {!isWatch ? (
              <Button
                type="button" variant="outline" size="sm" aria-label="播放倍速"
                title="切换播放倍速" onClick={cycleRate}
                className={`${chip} px-2 text-xs`}
              >
                {rate}x
              </Button>
            ) : null}
            <Button
              type="button" variant="outline" size="icon-sm" aria-label="全屏" title="全屏 (F)"
              onClick={() => void toggleFullscreen()} className={chip}
            >
              <Maximize />
            </Button>
          </div>
        </div>
      </div>
    </div>
  );

  return fallbackFs ? createPortal(playerBody, document.body) : playerBody;
}

function FileDownload({ name }: { name: string }) {
  return (
    <a href={`/api/v1/dss/record/files/${encodeURIComponent(name)}?download=1`} download={name}
      className={cn(buttonVariants({ variant: "outline", size: "sm" }), "tap-target no-underline")}>
      下载
    </a>
  );
}

const panelBody = "grid min-w-0 grid-cols-1 gap-4 p-4";
const jumpTarget = "min-w-0 scroll-mt-14 outline-none sm:scroll-mt-4";

function jumpTo(id: string) {
  const target = document.getElementById(id);
  target?.focus({ preventScroll: true });
  target?.scrollIntoView({ block: "start" });
}

function taskStatus(task: RecordTask) {
  if (task.running) return task.scheduled ? "scheduled" : "recording";
  if (task.state === "error") return "error";
  return (task.pending_segments ?? 0) > 0 ? "synthesizing" : "done";
}

const noFilter = "";

function RecordingFilters({ kind, filter, onChange }: {
  kind: "任务" | "文件";
  filter: string;
  onChange: (filter: string) => void;
}) {
  const options = kind === "任务" ? TASK_FILTERS : FILE_FILTERS;
  return (
    <Select<string> items={options} value={filter} onValueChange={(status) => onChange(status ?? noFilter)}>
      <SelectTrigger aria-label={`按${kind}状态筛选`} className="w-32">
        <SelectValue />
      </SelectTrigger>
      <SelectContent align="start" alignItemWithTrigger={false}>
        <SelectGroup>
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value} className="min-h-11 lg:min-h-8">{option.label}</SelectItem>
          ))}
        </SelectGroup>
      </SelectContent>
    </Select>
  );
}

type Workspace = "tasks" | "files" | "create" | "settings";

type RowAction =
  | { kind: "stop" | "dismiss"; task: RecordTask; name: string }
  | { kind: "remove"; name: string };

export function RecordingsPage() {
  const isAdmin = useAuth((s) => s.role === "admin");
  const viewport = useViewport();
  const isWatch = viewport === "watch";
  const [workspace, setWorkspace] = useState<Workspace>("tasks");
  const [visitedSettings, setVisitedSettings] = useState(false);
  const [cameras, setCameras] = useState<DssCamLike[]>([]);
  const [camError, setCamError] = useState<string | null>(null);
  const [camLoading, setCamLoading] = useState(true);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [onlySelected, setOnlySelected] = useState(false);
  const [step, setStep] = useState<"channels" | "settings">("channels");
  const changeStep = (next: typeof step) => {
    setStep(next);
    setMsg(null);
    setErrMsg(null);
    requestAnimationFrame(() => jumpTo("recording-create"));
  };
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
    setSelectedSeg(segIndex < 0 ? null : segIndex);
    setSelectedFloor(segIndex < 0 || floor < 0 ? null : floor);
  }, []);
  const [quality, setQuality] = useState<string>("720p");
  const [audioEnabled, setAudioEnabled] = useState(true);
  const withAudio = audioEnabled;
  const [durationKey, setDurationKey] = useState("open");
  const [customMinutes, setCustomMinutes] = useState("60");
  const [scheduled, setScheduled] = useState(false);
  const [startAtLocal, setStartAtLocal] = useState("");
  const chooseStart = (mode: string) => {
    const now = serverNow();
    if (mode === "scheduled" && !startAtLocal && now != null) {
      setStartAtLocal(toLocalInputValue(now + 5 * 60_000));
    }
    setScheduled(mode === "scheduled");
  };
  const [tasks, setTasks] = useState<RecordTask[]>([]);
  const [files, setFiles] = useState<RecordFile[]>([]);
  const [storage, setStorage] = useState<StorageInfo | null>(null);
  const [msg, setMsg] = useState<string | null>(null);
  const [errMsg, setErrMsg] = useState<string | null>(null);
  const [starting, setStarting] = useState(false);
  const [taskError, setTaskError] = useState<string | null>(null);
  const [fileError, setFileError] = useState<string | null>(null);
  const [statusLoading, setStatusLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [taskFilter, setTaskFilter] = useState(noFilter);
  const [fileFilter, setFileFilter] = useState(noFilter);
  const [expandedTask, setExpandedTask] = useState<string | null>(null);
  const [expandedFile, setExpandedFile] = useState<string | null>(null);
  const [fileOffset, setFileOffset] = useState(0);
  const [playName, setPlayName] = useState("");
  const [playError, setPlayError] = useState(false);
  const videoRef = useRef<HTMLVideoElement>(null);
  const playOrigin = useRef<{ button: HTMLElement; main: HTMLElement | null; top: number } | null>(null);
  const fileListRef = useRef<HTMLUListElement | null>(null);
  const [pageSize, setPageSize] = useState(FILE_PAGE_SIZE);
  const [action, setAction] = useState<RowAction | null>(null);
  const [actionBusy, setActionBusy] = useState(false);
  const [actionError, setActionError] = useState("");
  const cameraRequest = useRef<AbortController | null>(null);
  const statusRequest = useRef<AbortController | null>(null);

  const loadCameras = useCallback(async () => {
    cameraRequest.current?.abort();
    const ctrl = new AbortController();
    cameraRequest.current = ctrl;
    const timer = window.setTimeout(() => ctrl.abort(), 15000);
    setCamLoading(true);
    setCamError(null);
    try {
      const r = await fetch("/api/v1/dss/cameras", { credentials: "include", signal: ctrl.signal });
      const j = await r.json().catch(() => null);
      if (!r.ok || !Array.isArray(j?.data?.cameras)) {
        throw new Error(j?.message || `通道列表获取失败（${r.status}）`);
      }
      if (cameraRequest.current === ctrl) setCameras(j.data.cameras as DssCamLike[]);
    } catch (e) {
      if (cameraRequest.current === ctrl) setCamError(ctrl.signal.aborted ? "通道读取超时" : e instanceof Error ? e.message : "通道列表加载失败");
    } finally {
      window.clearTimeout(timer);
      if (cameraRequest.current === ctrl) setCamLoading(false);
    }
  }, []);

  // A failed files request must not hide a valid task update (or vice versa).
  const refresh = useCallback(async (poll = false) => {
    if (poll && statusRequest.current) return;
    statusRequest.current?.abort();
    const ctrl = new AbortController();
    statusRequest.current = ctrl;
    const timer = window.setTimeout(() => ctrl.abort(), 15000);
    if (!poll) setRefreshing(true);
    const read = async (key: "tasks" | "files") => {
      const setError = key === "tasks" ? setTaskError : setFileError;
      const label = key === "tasks" ? "录制任务" : "录像文件";
      try {
        const response = await fetch(`/api/v1/dss/record/${key}`, { credentials: "include", signal: ctrl.signal });
        const body = await response.json().catch(() => null);
        if (statusRequest.current !== ctrl) return;
        if (!response.ok || !Array.isArray(body?.data?.[key])) {
          setError(body?.message || `${label}读取失败（${response.status}）`);
          return;
        }
        if (key === "tasks") {
          setTasks(body.data.tasks);
          if (body.data.storage) setStorage(body.data.storage);
        } else setFiles(body.data.files);
        setError(null);
      } catch {
        if (statusRequest.current === ctrl) setError(`${label}读取${ctrl.signal.aborted ? "超时" : "失败，请检查网络"}`);
      }
    };
    await Promise.all([read("tasks"), read("files")]);
    window.clearTimeout(timer);
    if (statusRequest.current === ctrl) {
      statusRequest.current = null;
      setRefreshing(false);
      setStatusLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadCameras();
    void refresh();
    const t = window.setInterval(() => void refresh(true), 5000);
    return () => {
      window.clearInterval(t);
      cameraRequest.current?.abort();
      cameraRequest.current = null;
      statusRequest.current?.abort();
      statusRequest.current = null;
    };
  }, [loadCameras, refresh]);

  const cameraMap = useMemo(() => new Map(cameras.map((cam) => [cam.id, cam])), [cameras]);
  const runningMap = useMemo(() => new Map(tasks.filter((t) => t.running).map((t) => [t.cid, t])), [tasks]);
  const busyCams = useMemo(() => new Set(runningMap.keys()), [runningMap]);
  const { groups: floorGroups, unmapped } = useMemo(() => buildFloorGroups(cameras), [cameras]);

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

  const selectedCameras = useMemo(() => cameras.filter((cam) => selected.has(cam.id)), [cameras, selected]);
  const chosen = useMemo(() => [...selected].map((id) => {
    const cam = cameraMap.get(id);
    return { id, name: cam ? shortCamName(cam) : "已失效的机位", missing: !cam };
  }), [selected, cameraMap]);
  const conflicts = chosen.filter((cam) => cam.missing || busyCams.has(cam.id));
  const removeConflicts = () => {
    setSelected(new Set(chosen.filter((cam) => !cam.missing && !busyCams.has(cam.id)).map((cam) => cam.id)));
  };
  const durationS = useMemo(() => {
    if (durationKey === "custom") {
      const m = Number(customMinutes);
      return Number.isInteger(m) && m >= 1 && m <= 10080 ? m * 60 : null;
    }
    return DURATION_PRESETS.find((p) => p.key === durationKey)?.seconds ?? null;
  }, [durationKey, customMinutes]);
  const invalidDuration = durationKey === "custom" && durationS == null;
  const estimate = estimateBytes(quality, durationS ?? 3600, withAudio, storage?.profiles);
  const totalEstimate = estimate != null ? estimate * selected.size : null;
  const diskWarn = !invalidDuration && durationS != null && totalEstimate != null && storage && totalEstimate > storage.free_bytes;
  const startAtMs = scheduled ? new Date(startAtLocal).getTime() : null;
  const nowMs = serverNow();
  const scheduleError = scheduleIssue(startAtMs, nowMs);
  const startTime = startAtMs ?? nowMs;
  const endTime = startTime != null && !scheduleError && durationS ? startTime + durationS * 1000 : null;
  const canStart = selected.size > 0 && !conflicts.length && !starting && !invalidDuration && !scheduleError;

  const start = async () => {
    if (!canStart) return;
    const issue = scheduleIssue(startAtMs, serverNow());
    if (issue) {
      setErrMsg(issue);
      return;
    }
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
      if (!r.ok || !j?.data) {
        setErrMsg(j?.message || `启动失败（${r.status}）`);
        return;
      }
      const started = (j.data.tasks || []) as RecordTask[];
      const errors = (j.data.errors || []) as Array<{ label: string; message: string }>;
      if (started.length) {
        const accepted = new Set(started.map((task) => task.cid));
        setSelected((prior) => new Set([...prior].filter((id) => !accepted.has(id))));
        setMsg(scheduled ? `${started.length} 路已预约，${fmtTime(startAtMs ?? 0)} 开始。` : `已提交 ${started.length} 路录制。`);
      }
      if (errors.length) {
        setErrMsg(`${errors.length} 路未提交：${errors.map((e) => `${e.label}：${e.message}`).join("；")}`);
      } else if (started.length === selected.size) {
        setStep("channels");
        setOnlySelected(false);
        setScheduled(false);
        setStartAtLocal("");
        setTaskFilter(noFilter);
        setWorkspace((current) => current === "create" ? "tasks" : current);
        requestAnimationFrame(() => jumpTo("recording-tasks"));
      } else {
        setErrMsg("未收到完整的录制结果，请先刷新任务列表确认状态。");
      }
      void refresh();
    } catch {
      setErrMsg("提交结果未知，请先刷新任务列表确认状态。");
    } finally {
      setStarting(false);
    }
  };

  const activeWorkspace = !isAdmin && workspace === "settings" ? "tasks" : workspace;
  const switchWorkspace = (next: unknown) => {
    if (next !== "tasks" && next !== "files" && next !== "create" && next !== "settings") return;
    if (next === "settings") {
      if (!isAdmin) return;
      setVisitedSettings(true);
    }
    if (next === activeWorkspace) return;
    if (next === "create" && step === "channels") {
      setMsg(null);
      setErrMsg(null);
    }
    setPlayName("");
    playOrigin.current = null;
    setWorkspace(next);
  };

  const openTasks = () => {
    setTaskFilter(noFilter);
    switchWorkspace("tasks");
    requestAnimationFrame(() => jumpTo("recording-tasks"));
  };

  const play = (name: string, button: HTMLElement) => {
    const main = isWatch ? null : button.closest("main");
    playOrigin.current = { button, main, top: main?.scrollTop ?? window.scrollY };
    setPlayError(false);
    setPlayName(name);
    requestAnimationFrame(() => jumpTo("recording-player"));
  };
  const closePlayer = () => {
    setPlayName("");
    const origin = playOrigin.current;
    playOrigin.current = null;
    requestAnimationFrame(() => {
      if (!origin?.button.isConnected) {
        jumpTo(activeWorkspace === "files" ? "recording-files" : "recording-tasks");
        return;
      }
      origin.button.focus({ preventScroll: true });
      if (origin.main) origin.main.scrollTop = origin.top;
      else window.scrollTo(0, origin.top);
    });
  };

  const actionLabel = action?.kind === "remove" ? "删除录像" : action?.kind === "dismiss" ? "清除记录"
    : action?.task.scheduled ? "取消预约" : "停止录制";
  const confirmAction = async () => {
    if (!action || actionBusy) return;
    setActionBusy(true);
    setActionError("");
    try {
      const response = action.kind === "remove"
        ? await fetch(`/api/v1/dss/record/files/${encodeURIComponent(action.name)}`, { method: "DELETE", credentials: "include" })
        : await fetch(`/api/v1/dss/record/${action.kind}?cid=${encodeURIComponent(action.task.cid)}`, { method: "POST", credentials: "include" });
      const body = await response.json().catch(() => null);
      if (!response.ok || body?.data?.ok === false) {
        setActionError(body?.message || `${actionLabel}失败（${response.status}）`);
        return;
      }
      if (action.kind === "remove") {
        if (playName === action.name) setPlayName("");
        setExpandedFile(null);
      }
      setAction(null);
    } catch {
      setActionError("未收到操作结果，请先关闭对话框并确认最新状态。");
    } finally {
      setActionBusy(false);
      void refresh();
    }
  };

  const allTasks = tasks.filter((t) => t.running || t.state === "done" || t.state === "error");
  const matchingTasks = taskFilter ? allTasks.filter((task) => taskStatus(task) === taskFilter) : allTasks;
  const activeTasks = matchingTasks.filter((t) => t.running);
  const doneTasks = matchingTasks.filter((t) => !t.running);
  const fileMap = useMemo(() => new Map(files.map((f) => [f.name, f])), [files]);
  const totalLocal = files.reduce((s, f) => s + (f.webdav ? 0 : f.size_bytes || 0), 0);
  const matchingFiles = useMemo(() => {
    if (!fileFilter) return files;
    return files.filter((f) => {
      if (fileFilter === "webdav") return f.webdav;
      if (fileFilter === "complete") return f.complete;
      if (fileFilter === "recording") return !f.complete;
      return f.upload_state === fileFilter;
    });
  }, [files, fileFilter]);
  // Size desktop pages from a collapsed row. Expanded details must not move a file to another page.
  useLayoutEffect(() => {
    const list = fileListRef.current;
    const main = list?.closest("main");
    if (activeWorkspace !== "files" || playName || !list || !main) return;
    const fit = () => {
      if (window.innerWidth < 1024) {
        setPageSize(FILE_PAGE_SIZE);
        return;
      }
      const row = list.querySelector<HTMLElement>("li:not([data-expanded])");
      if (!row?.offsetHeight) return;
      const start = list.getBoundingClientRect().top - main.getBoundingClientRect().top + main.scrollTop;
      const available = main.clientHeight - start - 28;
      const height = row.offsetHeight + 1;
      const perPage = matchingFiles.length <= FILE_PAGE_SIZE && matchingFiles.length * height <= available
        ? FILE_PAGE_SIZE : Math.floor((available - 64) / height);
      setPageSize(Math.max(3, Math.min(FILE_PAGE_SIZE, perPage)));
    };
    fit();
    const observer = new ResizeObserver(fit);
    observer.observe(main);
    return () => observer.disconnect();
  }, [activeWorkspace, playName, matchingFiles.length, fileFilter]);
  const offset = Math.min(Math.floor(fileOffset / pageSize), Math.max(0, Math.ceil(matchingFiles.length / pageSize) - 1)) * pageSize;
  const changeFileFilter = (value: string) => {
    setFileFilter(value);
    setFileOffset(0);
    setExpandedFile(null);
  };
  const webdav = storage?.webdav_status;

  function channelGroup(label: string, list: DssCamLike[], scope?: "本组") {
    const count = list.filter((cam) => selected.has(cam.id)).length;
    return (
      <section className="grid min-w-0 grid-cols-1 gap-2" key={label}>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-semibold">{label}</h3>
          <div className="flex flex-wrap items-center gap-2">
            <span className="tnum text-xs text-muted-foreground">已选 {count} / {list.length} 路</span>
            {scope ? (
              <Button variant="outline" size="sm" className="min-h-11 lg:min-h-8" onClick={() => toggleMany(list.map((cam) => cam.id))}>
                {count === list.length ? "取消" : "全选"}{scope}
              </Button>
            ) : null}
          </div>
        </div>
        <DssChannelGrid cameras={list} selected={selected} running={runningMap} onChoose={toggleCam} showGroup={!scope} />
      </section>
    );
  }

  function renderTask(t: RecordTask) {
    const cam = cameraMap.get(t.cid);
    const name = cam ? shortCamName(cam) : t.label || t.cid;
    const status = taskStatus(t);
    const outs = t.output_files || [];
    const ready = outs.filter((file) => fileMap.get(file)?.complete);
    const lastFile = fileMap.get(outs[outs.length - 1]);
    const pending = t.pending_segments ?? 0;
    const detail = t.running
      ? t.scheduled ? `${fmtTime(t.start_at_ms)} 开始` : `已录 ${fmtDur(t.elapsed_s)} · ${fmtRemain(t.remaining_s)}`
      : `${fmtTime(t.record_started_at_ms || t.start_at_ms)} · ${fmtDur(t.duration_s)}`;
    return (
      <li key={t.cid} className="grid min-w-0 grid-cols-1 items-center gap-2 py-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:gap-x-4">
        <div className="grid min-w-0 gap-1">
          <div className="flex flex-wrap items-baseline gap-2">
            <h4 className="min-w-0 text-base font-medium [overflow-wrap:anywhere]">{name}</h4>
            <span className={cn("text-sm", status === "error" ? "text-destructive" : "text-muted-foreground")}>
              {TASK_FILTERS.find((option) => option.value === status)?.label}
              {pending > 0 ? ` · ${pending} 段待合成` : null}
              {!t.running && ready.length > 0 ? ` · ${ready.length} 段可看` : null}
            </span>
          </div>
          <p className="tnum text-sm text-muted-foreground">
            {detail}
            {lastFile?.upload_state === "uploading" ? ` · 上传中 ${lastFile.upload_percent ?? 0}%` : lastFile?.upload_state === "queued" ? " · 排队上传" : null}
          </p>
          {t.last_error ? <p className="text-sm text-destructive [overflow-wrap:anywhere]">{t.last_error}</p> : null}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {t.running ? (
            <Button variant="outline" size="sm" className="min-h-11 lg:min-h-9" onClick={() => setAction({ kind: "stop", task: t, name })}>
              {t.scheduled ? "取消预约" : "停止录制"}
            </Button>
          ) : ready.length > 0 ? (
            <Button variant="outline" size="sm" className="min-h-11 lg:min-h-9" onClick={(ev) => play(ready[ready.length - 1], ev.currentTarget)}>
              {ready.length > 1 ? "回放最新一段" : "回放"}
            </Button>
          ) : null}
          <Button variant="ghost" size="sm" className="min-h-11 lg:min-h-9" aria-expanded={expandedTask === t.cid}
            onClick={() => setExpandedTask(expandedTask === t.cid ? null : t.cid)}>
            {expandedTask === t.cid ? "收起" : "详情"}
          </Button>
        </div>
        {expandedTask === t.cid ? (
          <div className="grid min-w-0 grid-cols-1 gap-2 text-sm leading-relaxed text-muted-foreground [overflow-wrap:anywhere] sm:col-span-2">
            <p className="tnum">
              {t.quality_label || t.quality}{t.with_audio ? " · 含音频" : " · 无音频"} · 时长 {fmtDur(t.duration_s)}
              {t.estimated_bytes ? ` · 预估约 ${fmtSize(t.estimated_bytes)}` : null}
              {t.segments_done > 0 ? ` · 已合成 ${t.segments_done} 段` : null}
            </p>
            {lastFile?.upload_state === "uploading" ? (
              <p className="tnum">正在传 WebDAV：{fmtSize(lastFile.upload_sent_bytes ?? 0)} / {fmtSize(lastFile.size_bytes)}，上传成功后删除服务器本地副本。</p>
            ) : null}
            {!t.running && !ready.length && status !== "error" ? (
              <p>{pending > 0 ? "合成完成后自动显示回放按钮。" : "暂无可回放的合成文件。"}</p>
            ) : null}
            {!t.running ? (
              <div className="flex flex-wrap items-center gap-2">
                <Button variant="outline" size="sm" className="min-h-11 lg:min-h-9" onClick={() => setAction({ kind: "dismiss", task: t, name })}>清除记录</Button>
                <span>只清除任务记录，不删除录像文件。</span>
              </div>
            ) : null}
          </div>
        ) : null}
      </li>
    );
  }

  const refreshButton = (
    <Button size="sm" variant="outline" className="min-h-11 lg:min-h-8" disabled={refreshing} onClick={() => void refresh()}>
      <RefreshCw data-icon="inline-start" className={cn(refreshing && "animate-spin")} />{refreshing ? "刷新中…" : "刷新状态"}
    </Button>
  );

  const playing = fileMap.get(playName);
  const playTitle = playing?.label ? `${playing.label} · ${fmtTime(playing.started_at_ms)}` : playName;

  return (
    <div className="flex min-w-0 flex-col gap-4 lg:flex-1">
      <Tabs value={activeWorkspace} onValueChange={switchWorkspace} className="min-w-0 gap-4 lg:flex-1">
        <PageHeader
          title="录制中心"
          toolbar={
            <TabsList aria-label="录制工作区" className={cn("w-full flex-wrap lg:w-fit", playName && isWatch && "hidden")}>
              <TabsTrigger value="tasks" className="px-2 lg:px-3">任务</TabsTrigger>
              <TabsTrigger value="files" className="px-2 lg:px-3">录像</TabsTrigger>
              <TabsTrigger value="create" className="px-2 lg:px-3">新建{selected.size && activeWorkspace !== "create" ? ` (${selected.size})` : ""}</TabsTrigger>
              {isAdmin ? <TabsTrigger value="settings" className="px-2 lg:px-3">配置</TabsTrigger> : null}
            </TabsList>
          }
          actions={!playName && (activeWorkspace === "tasks" || activeWorkspace === "files") ? refreshButton : undefined}
          inlineAction
        />
        <TabsContent value="create" className={cn("min-w-0", activeWorkspace === "create" && "lg:flex lg:flex-col")}>
          <section id="recording-create" tabIndex={-1} className={cn(jumpTarget, "flex flex-col gap-4 lg:flex-1")}>
            {step === "channels" ? (
              <>
                <div className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2 bg-background sm:sticky sm:top-0 sm:z-10 sm:py-1">
                  <h2 className="text-base font-semibold">1. 选择机位</h2>
                  {!onlySelected && cameras.length > 0 ? (
                    <DssChannelToolbar isWatch={isWatch} view={viewMode} onViewChange={switchViewMode} />
                  ) : null}
                  <div className="flex min-w-0 flex-wrap items-center gap-2 sm:ml-auto">
                    <Button variant="ghost" size="icon" aria-label="刷新通道" title="刷新通道" onClick={() => void loadCameras()} disabled={camLoading}>
                      <RefreshCw className={cn(camLoading && "animate-spin")} />
                    </Button>
                    <Button variant={onlySelected ? "secondary" : "outline"} size="sm" aria-pressed={onlySelected}
                      disabled={!onlySelected && !selected.size} title={onlySelected ? "显示全部机位" : "只看已选机位"} onClick={() => setOnlySelected(!onlySelected)}>
                      {onlySelected ? "显示全部" : `已选 ${selected.size} 路`}
                    </Button>
                    <Button size="sm" disabled={!selected.size || starting} onClick={() => changeStep("settings")}><span className="hidden sm:inline">下一步：</span>设置参数</Button>
                  </div>
                </div>
                {camError ? <ErrorBlock message={cameras.length ? `已保留上次读取的通道。${camError}` : camError} retryable onRetry={() => void loadCameras()} /> : null}
                {camLoading && !cameras.length ? <LoadingBlock label="正在读取监控通道…" /> : null}
                {!camLoading && !cameras.length && !camError ? (
                  <EmptyBlock title="暂未读取到监控通道" action={<Button variant="outline" onClick={() => void loadCameras()}>重新读取</Button>} />
                ) : null}
                {cameras.length > 0 ? (
                  onlySelected ? (
                    selectedCameras.length ? (
                      <Panel>{channelGroup("已选机位", selectedCameras)}</Panel>
                    ) : (
                      <EmptyBlock title="当前没有可用的已选机位" action={<Button variant="outline" onClick={() => setOnlySelected(false)}>返回全部机位</Button>} />
                    )
                  ) : (
                    <>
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
                            onToggleFloor={toggleMany}
                            running={runningMap}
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
                          compact={viewport !== "desktop"}
                          selectedCams={selected}
                          onToggleFloor={toggleMany}
                          busyCams={busyCams}
                        />
                      ) : null}
                      {viewMode === "groups" && floorGroups.size > 0 ? (
                        <Panel bodyClassName="grid grid-cols-1 gap-4">
                          {[...floorGroups.values()].map((g) => channelGroup(g.label, g.cameras, "本组"))}
                        </Panel>
                      ) : null}
                      {unmapped.length > 0 ? <Panel>{channelGroup("未定位机位", unmapped)}</Panel> : null}
                    </>
                  )
                ) : null}
              </>
            ) : (
              <div className="grid min-w-0 grid-cols-1 items-start gap-4 lg:grid-cols-[minmax(0,1.35fr)_minmax(19rem,1fr)]">
                <Panel title="2. 设置录制参数" actions={
                  <Button variant="ghost" size="sm" disabled={starting} onClick={() => changeStep("channels")}>
                    <ArrowLeft data-icon="inline-start" />调整机位
                  </Button>
                }>
                  <fieldset className="min-w-0" disabled={starting}>
                    <FieldGroup className="gap-4">
                      <RecordingChoice label="开始时间" value={scheduled ? "scheduled" : "now"} onChange={chooseStart}
                        options={[{ key: "now", label: "立即开始" }, { key: "scheduled", label: "预约开始" }]} />
                      {scheduled ? (
                        <Field data-invalid={Boolean(scheduleError)}>
                          <FieldLabel htmlFor="record-start">预约时间</FieldLabel>
                          <Input id="record-start" type="datetime-local" className="tnum min-w-0 max-w-full"
                            min={nowMs != null ? toLocalInputValue(nowMs + 60_000) : undefined}
                            max={nowMs != null ? toLocalInputValue(nowMs + 30 * 86400_000) : undefined}
                            value={startAtLocal} onChange={(e) => setStartAtLocal(e.target.value)}
                            aria-invalid={Boolean(scheduleError)} aria-describedby="record-start-note" />
                          {scheduleError ? <FieldError id="record-start-note">{scheduleError}</FieldError> : (
                            <FieldDescription id="record-start-note">按本地时间显示，最多提前 30 天。</FieldDescription>
                          )}
                        </Field>
                      ) : null}
                      <RecordingChoice label="录制时长" options={DURATION_PRESETS} value={durationKey} onChange={setDurationKey} />
                      {durationKey === "custom" ? (
                        <Field data-invalid={invalidDuration}>
                          <FieldLabel htmlFor="record-minutes">自定义时长（分钟）</FieldLabel>
                          <Input id="record-minutes" type="number" min={1} max={10080} step={1} inputMode="numeric"
                            value={customMinutes} onChange={(e) => setCustomMinutes(e.target.value)}
                            aria-invalid={invalidDuration} aria-describedby="record-minutes-note" />
                          {invalidDuration ? <FieldError id="record-minutes-note">请输入 1 至 10080 的整数分钟。</FieldError> : (
                            <FieldDescription id="record-minutes-note">最长 7 天。</FieldDescription>
                          )}
                        </Field>
                      ) : null}
                      <Separator />
                      <RecordingChoice label="画质" options={QUALITY_OPTIONS} value={quality} onChange={setQuality} />
                      <Field orientation="horizontal" className="min-h-10 justify-between">
                        <FieldLabel htmlFor="record-audio">录制现场声音（默认降噪）</FieldLabel>
                        <Switch id="record-audio" checked={withAudio} onCheckedChange={setAudioEnabled} disabled={starting} />
                      </Field>
                    </FieldGroup>
                  </fieldset>
                </Panel>

                <Panel title={`确认录制 · ${selected.size} 路`} bodyClassName="flex flex-col gap-4">
                  {chosen.length > 0 ? (
                    <div className="flex min-w-0 flex-wrap gap-1.5 lg:max-h-40 lg:overflow-y-auto">
                      {chosen.map(({ id, name, missing }) => {
                        const task = runningMap.get(id);
                        const reason = missing ? "不可用" : task?.scheduled ? "已预约" : task ? "录制中" : "";
                        return (
                          <Button key={id} size="sm" variant="outline" disabled={starting} className="h-auto min-h-[var(--control-height)] max-w-full whitespace-normal"
                            aria-label={`移除 ${name}${reason ? `，${reason}` : ""}`} onClick={() => toggleCam(id)}>
                            <span className="min-w-0 [overflow-wrap:anywhere]">{name}{reason ? ` · ${reason}` : ""}</span><X data-icon="inline-end" />
                          </Button>
                        );
                      })}
                    </div>
                  ) : <p className="text-sm text-muted-foreground">请先选择至少一路机位。</p>}
                  {conflicts.length ? (
                    <div className="flex flex-wrap items-center justify-between gap-2" role="status">
                      <p className="text-sm text-warning">{conflicts.length} 路已占用或不可用</p>
                      <Button variant="outline" size="sm" onClick={removeConflicts} disabled={starting}>移除这 {conflicts.length} 路</Button>
                    </div>
                  ) : null}
                  <Separator />
                  <dl className="tnum grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-2 text-right text-sm [overflow-wrap:anywhere]">
                    <dt className="text-left text-muted-foreground">开始</dt>
                    <dd>{scheduled ? scheduleError ? "时间待确认" : fmtTime(startAtMs ?? 0).slice(0, 16) : "立即开始"}</dd>
                    <dt className="text-left text-muted-foreground">结束</dt>
                    <dd>{invalidDuration ? "时长待确认" : !durationS ? "手动停止" : endTime ? `约 ${fmtTime(endTime).slice(0, 16)}` : fmtDur(durationS)}</dd>
                    <dt className="text-left text-muted-foreground">内容</dt>
                    <dd>{quality} · {withAudio ? "含声音" : "仅画面"}</dd>
                    <dt className="text-left text-muted-foreground">预计占用</dt>
                    <dd className="font-medium">{invalidDuration || !selected.size || totalEstimate == null ? "—" : `约 ${fmtSize(totalEstimate)}${durationS == null ? "/小时" : ""}`}</dd>
                    {storage ? <><dt className="text-left text-muted-foreground">磁盘剩余</dt><dd>{fmtSize(storage.free_bytes)}</dd></> : null}
                  </dl>
                  {diskWarn ? <Banner tone="warn">预计占用超过磁盘剩余空间，请缩短时长或降低画质。</Banner> : null}
                  {selected.size ? (
                    <Button disabled={!canStart} onClick={() => void start()}>
                      {starting ? "提交中…" : scheduled ? `预约 ${selected.size} 路录制` : `开始录制 ${selected.size} 路`}
                    </Button>
                  ) : <Button onClick={() => changeStep("channels")}>选择机位</Button>}
                  {msg ? <Banner tone="ok">{msg}</Banner> : null}
                  {errMsg ? <ErrorBlock message={errMsg} /> : null}
                  {msg || errMsg ? <Button variant="outline" onClick={openTasks}>查看任务</Button> : null}
                </Panel>
              </div>
            )}
          </section>
        </TabsContent>

        {playName ? (
          <section
            id="recording-player"
            tabIndex={-1}
            aria-labelledby="recording-player-title"
            className={cn(jumpTarget, "flex flex-col items-stretch gap-2")}
          >
            <div className="flex min-w-0 flex-nowrap items-center gap-2 sm:flex-wrap">
              <Button variant="outline" size="sm" className="shrink-0" onClick={closePlayer}>
                <ArrowLeft data-icon="inline-start" />{activeWorkspace === "files" ? "返回录像" : "返回任务"}
              </Button>
              <h2 id="recording-player-title" className="min-w-0 flex-1 truncate text-xs font-medium sm:text-sm" title={playTitle}>
                {playTitle}
              </h2>
              <div className="ml-auto flex shrink-0 items-center justify-end">
                <FileDownload name={playName} />
              </div>
            </div>
            {playError ? (
              <ErrorBlock message="无法播放此录像，请重试或下载后查看。" retryable onRetry={() => setPlayError(false)} />
            ) : (
              <RecordingPlayback
                key={playName}
                name={playName}
                title={playTitle}
                src={`/api/v1/dss/record/files/${encodeURIComponent(playName)}/play`}
                isWatch={isWatch}
                videoRef={videoRef}
                onClose={closePlayer}
                onError={() => setPlayError(true)}
              />
            )}
          </section>
        ) : null}

        <TabsContent value="tasks" className={cn("min-w-0", playName && "lg:hidden")}>
          <section id="recording-tasks" tabIndex={-1} className={jumpTarget}>
            <Panel bodyClassName={panelBody}>
              {msg && !errMsg ? <Banner tone="ok">{msg}</Banner> : null}
              <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                <h2 className="text-base font-semibold">录制任务（{matchingTasks.length}）</h2>
                {allTasks.length || taskFilter ? <RecordingFilters kind="任务" filter={taskFilter} onChange={setTaskFilter} /> : null}
              </div>
              {taskError ? <ErrorBlock message={tasks.length ? `保留上次任务状态。${taskError}` : taskError} retryable={!refreshing} onRetry={() => void refresh()} /> : null}
              {statusLoading && !tasks.length ? <LoadingBlock label="正在读取录制任务…" rows={1} /> : null}
              {!statusLoading && !matchingTasks.length && (!taskError || allTasks.length > 0) ? (
                <EmptyBlock title={allTasks.length ? "没有匹配的任务" : "暂无录制任务"}
                  action={allTasks.length ? <Button variant="outline" onClick={() => setTaskFilter(noFilter)}>清空筛选</Button> : <Button onClick={() => switchWorkspace("create")}>新建录制</Button>} />
              ) : null}
              {activeTasks.length > 0 ? (
                <div className="min-w-0">
                  <h3 className="text-sm font-medium text-muted-foreground">进行中 / 预约中（{activeTasks.length}）</h3>
                  <ul className="divide-y divide-border">{activeTasks.map(renderTask)}</ul>
                </div>
              ) : null}
              {doneTasks.length > 0 ? (
                <div className="min-w-0">
                  <h3 className="text-sm font-medium text-muted-foreground">已结束（{doneTasks.length}）</h3>
                  {fileError ? <ErrorBlock message="录像文件状态更新失败，回放信息可能不完整。" retryable={!refreshing} onRetry={() => void refresh()} /> : null}
                  <ul className="divide-y divide-border">{doneTasks.map(renderTask)}</ul>
                </div>
              ) : null}
            </Panel>
          </section>
        </TabsContent>

        <TabsContent value="files" className={cn("min-w-0", playName && "lg:hidden")}>
          <section id="recording-files" tabIndex={-1} className={jumpTarget}>
            <Panel title="录像文件" flush actions={
              files.length || fileFilter ? <RecordingFilters kind="文件" filter={fileFilter} onChange={changeFileFilter} /> : null
            }>
              {storage ? (
                <details className="content-inset min-w-0 pb-3 text-sm text-muted-foreground">
                  <summary className="tnum cursor-pointer">
                    磁盘剩余 {fmtSize(storage.free_bytes)}
                    {webdav?.running && webdav.upload_file ? ` · WebDAV 上传中 ${webdav.upload_percent}%` : webdav?.pending ? ` · ${webdav.pending} 个待上传` : ""}
                  </summary>
                  <p className="tnum mt-2">本地录像 {fmtSize(storage.local_recordings_bytes ?? totalLocal)} · 磁盘共 {fmtSize(storage.total_bytes)} · WebDAV {storage.webdav_enabled ? "已启用" : "未启用"}</p>
                  {webdav?.running && webdav.upload_file ? (
                    <p className="tnum mt-1 [overflow-wrap:anywhere]">{webdav.upload_file} · {fmtSize(webdav.upload_sent_bytes)} / {fmtSize(webdav.upload_total_bytes)}</p>
                  ) : null}
                  {webdav?.last_error ? <p className="mt-1 text-destructive [overflow-wrap:anywhere]">{webdav.last_error}</p> : null}
                </details>
              ) : null}
              {fileError ? <div className="content-inset pb-3"><ErrorBlock message={files.length ? `保留上次文件列表。${fileError}` : fileError} retryable={!refreshing} onRetry={() => void refresh()} /></div> : null}
              {statusLoading && !files.length ? <LoadingBlock label="正在读取录像文件…" rows={1} /> : null}
              {!statusLoading && !matchingFiles.length && (!fileError || files.length > 0) ? (
                <EmptyBlock title={files.length ? "没有匹配的录像文件" : "暂无录像文件"}
                  description={files.length ? undefined : "开始录制后，每 10 分钟合成一段。"}
                  action={files.length ? <Button variant="outline" onClick={() => changeFileFilter(noFilter)}>显示全部</Button> : <Button onClick={() => switchWorkspace("create")}>新建录制</Button>} />
              ) : null}
              {matchingFiles.length > 0 ? (
                <>
                  <div className={cn(fileRow, "hidden border-y border-border bg-muted py-2 text-xs text-muted-foreground xl:grid")} aria-hidden>
                    <div className={fileColumns}><span>机位</span><span>开始时间</span><span>大小</span><span>存储状态</span></div>
                    <span className="text-right">操作</span>
                  </div>
                  <ul ref={fileListRef} className="min-w-0 divide-y divide-border border-t border-border xl:border-t-0">
                    {matchingFiles.slice(offset, offset + pageSize).map((file) => {
                      const expanded = expandedFile === file.name;
                      const camera = cameraMap.get(file.cid);
                      const label = file.label || (camera ? shortCamName(camera) : file.name);
                      const timestamp = fmtTime(file.started_at_ms);
                      return (
                        <li key={file.name} data-expanded={expanded || undefined} className={cn(fileRow, "py-3 xl:py-2")}>
                          <div className={cn(fileColumns, "tnum flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5 text-sm text-muted-foreground")}>
                            <h3 className="w-full min-w-0 font-medium text-foreground [overflow-wrap:anywhere] xl:truncate" title={label}>{label}</h3>
                            <span>{timestamp}</span>
                            <span>{fmtSize(file.size_bytes)}</span>
                            <span>{file.name === playName ? "当前回放" : fileStatus(file)}</span>
                          </div>
                          <div className="flex flex-wrap items-center gap-1.5 sm:justify-end">
                            <Button variant="secondary" size="sm" disabled={!file.complete} aria-label={`回放 ${label} ${timestamp}`}
                              onClick={(ev) => play(file.name, ev.currentTarget)}>回放</Button>
                            <FileDownload name={file.name} />
                            <Button variant="ghost" size="sm" aria-expanded={expanded} aria-label={`${expanded ? "收起" : "查看"} ${label} ${timestamp} 详情`}
                              onClick={() => setExpandedFile(expanded ? null : file.name)}>
                              {expanded ? "收起" : "详情"}
                            </Button>
                          </div>
                          {expanded ? (
                            <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 pb-1 text-sm text-muted-foreground sm:col-span-2">
                              <div className="grid min-w-0 gap-1 [overflow-wrap:anywhere]">
                                <p>{file.name}</p>
                                <p>{file.has_audio ? "含声音" : "仅画面"} · {file.webdav ? "已存至 WebDAV" : "服务器本地"}
                                  {file.upload_state === "uploading" ? ` · 已上传 ${fmtSize(file.upload_sent_bytes ?? 0)} / ${fmtSize(file.size_bytes)}` : null}
                                </p>
                              </div>
                              <Button variant="outline" size="sm" aria-label={`删除 ${file.name}`} onClick={() => setAction({ kind: "remove", name: file.name })}>删除录像</Button>
                            </div>
                          ) : null}
                        </li>
                      );
                    })}
                  </ul>
                </>
              ) : null}
              {matchingFiles.length > pageSize ? (
                <div className="content-inset border-t border-border py-3">
                  <Pager total={matchingFiles.length} limit={pageSize} offset={offset} onChange={(next) => {
                    setFileOffset(next);
                    setExpandedFile(null);
                    jumpTo("recording-files");
                  }} />
                </div>
              ) : null}
            </Panel>
          </section>
        </TabsContent>
        {isAdmin ? (
          <TabsContent value="settings" keepMounted className="min-w-0">
            {visitedSettings ? <WebDavSettings /> : null}
          </TabsContent>
        ) : null}
      </Tabs>
      {action ? (
        <ConfirmDialog
          open
          title={`确认${actionLabel}？`}
          description={`${action.name.replace(/(.{18})/g, "$1\u200b")}。${action.kind === "remove" ? (fileMap.get(action.name)?.webdav ? "将同时请求删除 WebDAV 上的录像，无法恢复。" : "删除后无法恢复。") : action.kind === "dismiss" ? "只清除任务记录，不删除录像文件。" : "仅影响此通道的当前任务。"}${actionError}`}
          busy={actionBusy}
          confirmLabel={actionLabel}
          onOpenChange={(open) => {
            if (!open && !actionBusy) {
              setAction(null);
              setActionError("");
            }
          }}
          onConfirm={() => void confirmAction()}
        />
      ) : null}
    </div>
  );
}
