import { Suspense, lazy, useCallback, useEffect, useRef, useState } from "react";
import { ChevronLeft, Cctv, Maximize, Minimize, Minus, Play, Plus, RefreshCw, RotateCcw, X } from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { DssAudioControl } from "@/components/dss-audio-control";
import { DssCampus2D } from "@/components/dss-campus-2d";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { useViewport } from "@/hooks/use-viewport";
import { FLOOR_LABELS, SEGMENTS, buildFloorGroups, shortCamName } from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

interface DssCamera {
  id: string;
  org: string;
  group?: string;
  org_path?: string;
  name?: string;
}

interface DssStatus {
  configured: boolean;
  session_cached: boolean;
  accounts_total?: number;
  accounts_ready?: number;
  channels_cached?: number;
}

type Quality = "low" | "mid" | "hd";
type Mode = "hd-low" | "mjpeg";

const PRESETS: Array<{ key: Quality; label: string }> = [
  { key: "low", label: "省流" },
  { key: "mid", label: "标清" },
  { key: "hd", label: "高清" },
];

const MP4_MIME_CANDIDATES = [
  'video/mp4; codecs="avc1.42E01F"',
  'video/mp4; codecs="avc1.42E01E"',
  "video/mp4",
];

function supportsMse(): boolean {
  try {
    return (
      typeof MediaSource !== "undefined" &&
      typeof MediaSource.isTypeSupported === "function" &&
      MP4_MIME_CANDIDATES.some((m) => MediaSource.isTypeSupported(m))
    );
  } catch {
    return false;
  }
}

function pickMime(serverMime?: string): string | null {
  try {
    const candidates = [serverMime, ...MP4_MIME_CANDIDATES].filter((m): m is string => Boolean(m));
    for (const m of candidates) {
      if (MediaSource.isTypeSupported(m)) return m;
    }
  } catch {
    return null;
  }
  return null;
}

const CAM_CACHE_KEY = "obs_dss_cameras_v3";

function readCachedCameras(): DssCamera[] {
  try {
    const raw = sessionStorage.getItem(CAM_CACHE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw) as DssCamera[];
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

function writeCachedCameras(list: DssCamera[]): void {
  try {
    sessionStorage.setItem(CAM_CACHE_KEY, JSON.stringify(list));
  } catch {
    /* storage disabled on some watches */
  }
}

function shortName(cam: DssCamera): string {
  return shortCamName(cam);
}

function branchOf(cam: DssCamera): string {
  return (cam.group || cam.org || cam.org_path || "未分组").trim();
}

function naturalCompare(a: string, b: string): number {
  const pa = a.split(/(\d+)/).filter(Boolean);
  const pb = b.split(/(\d+)/).filter(Boolean);
  for (let i = 0; i < Math.min(pa.length, pb.length); i++) {
    const xa = Number(pa[i]);
    const xb = Number(pb[i]);
    if (!Number.isNaN(xa) && !Number.isNaN(xb)) {
      if (xa !== xb) return xa - xb;
    } else if (pa[i] !== pb[i]) {
      return pa[i].localeCompare(pb[i], "zh-CN");
    }
  }
  return pa.length - pb.length;
}

function groupSortKey(group: string): string {
  const map: Record<string, string> = {
    "一段": "1", "二段": "2", "三段": "3",
    "一楼": "01", "二楼": "02", "三楼": "03", "四楼": "04", "五楼": "05",
  };
  let out = group;
  for (const [k, v] of Object.entries(map)) out = out.split(k).join(v);
  return out;
}

// Lazy-load the 3D bundle: watch devices never download its JS chunk or model binaries.
const DssCampus3D = lazy(() =>
  import("@/components/dss-campus-3d").then((mod) => ({ default: mod.DssCampus3D })),
);

type CampusViewMode = "campus3d" | "campus2d" | "groups";

function defaultCampusView(watch: boolean): CampusViewMode {
  // Watch never shows 3D modelling; desktop defaults to 楼层平面 unless user chose otherwise.
  if (watch) return "campus2d";
  try {
    const saved = sessionStorage.getItem("obs_dss_view_mode_v2");
    if (saved === "campus3d" || saved === "campus2d" || saved === "groups") return saved;
  } catch {
    /* storage disabled */
  }
  return "campus2d";
}

export function DssPage() {
  const viewport = useViewport();
  const isWatch = viewport === "watch";
  const [status, setStatus] = useState<DssStatus | null>(null);
  const [cameras, setCameras] = useState<DssCamera[]>(() => readCachedCameras());
  const [loading, setLoading] = useState(() => readCachedCameras().length === 0);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [activeId, setActiveId] = useState<string | null>(null);
  const [quality, setQuality] = useState<Quality>("mid");
  const [mode, setMode] = useState<Mode>(() => (supportsMse() ? "hd-low" : "mjpeg"));
  const [viewMode, setViewMode] = useState<CampusViewMode>(() => defaultCampusView(isWatch));
  const visited3D = useRef(false);
  if (!isWatch && viewMode === "campus3d") visited3D.current = true;
  const [selectedSeg, setSelectedSeg] = useState<number | null>(null);
  const [selectedFloor, setSelectedFloor] = useState<number | null>(null);

  const switchViewMode = (next: CampusViewMode) => {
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

  useEffect(() => {
    if (viewport === "watch") setMode("mjpeg");
  }, [viewport]);

  const load = useCallback(async (manual = false) => {
    const cached = readCachedCameras();
    if (cached.length > 0) {
      setCameras((prev) => (prev.length > cached.length ? prev : cached));
      setLoading(false);
      setRefreshing(true);
    } else {
      setLoading(true);
    }
    setError(null);
    const ctrl = new AbortController();
    const timer = window.setTimeout(() => ctrl.abort(), 60000);
    try {
      void fetch("/api/v1/dss/status", { credentials: "include", signal: ctrl.signal })
        .then(async (sr) => {
          if (sr.ok) setStatus((await sr.json()).data as DssStatus);
        })
        .catch(() => {});
      const cr = await fetch(`/api/v1/dss/cameras${manual ? "?force=1" : ""}`, {
        credentials: "include",
        signal: ctrl.signal,
      });
      if (!cr.ok) {
        const body = await cr.json().catch(() => ({}));
        throw new Error(body?.message || `通道列表获取失败（${cr.status}）`);
      }
      const list = ((await cr.json()).data as { cameras: DssCamera[] }).cameras || [];
      // Guard against partial refreshes wiping out a fuller list on screen.
      setCameras((prev) => {
        if (list.length === 0) return prev.length ? prev : list;
        if (prev.length >= 20 && list.length < prev.length * 0.7) return prev;
        writeCachedCameras(list);
        return list;
      });
    } catch (e) {
      if (cached.length === 0) {
        setError(e instanceof Error ? (e.name === "AbortError" ? "读取超时，请点重试" : e.message) : "加载失败");
      }
    } finally {
      window.clearTimeout(timer);
      setLoading(false);
      setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const activeCam = cameras.find((c) => c.id === activeId) || null;
  const groups = new Map<string, DssCamera[]>();
  for (const cam of cameras) {
    const branch = branchOf(cam);
    const list = groups.get(branch);
    if (list) list.push(cam);
    else groups.set(branch, [cam]);
  }
  const groupEntries = [...groups.entries()].sort((a, b) =>
    naturalCompare(groupSortKey(a[0]), groupSortKey(b[0])),
  );
  for (const [, list] of groupEntries) {
    list.sort((x, y) => naturalCompare(shortName(x), shortName(y)));
  }

  const { groups: floorGroups, unmapped } = buildFloorGroups(cameras);
  const activeFloorGroup =
    selectedSeg !== null && selectedFloor !== null
      ? floorGroups.get(`${SEGMENTS[selectedSeg].prefix}${FLOOR_LABELS[selectedFloor - 1]}`)
      : undefined;

  if (activeCam) {
    const locFloorCams =
      activeFloorGroup?.cameras || groupEntries.find(([g]) => g === branchOf(activeCam))?.[1] || [];
    return (
      <StreamViewer
        cam={activeCam}
        quality={quality}
        onQualityChange={setQuality}
        mode={mode}
        onModeChange={setMode}
        onClose={() => setActiveId(null)}
        siblings={locFloorCams}
        onSelectSibling={setActiveId}
      />
    );
  }

  return (
    <div>
      <PageHeader
        eyebrow="LIVE VIDEO"
        title="视频监控"
        description="按教学楼（一段 / 二段 / 三段）真实结构选楼层、点教室查看监控；支持手表端、全屏、缩放和声音。"
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <div className="flex rounded-lg border border-border bg-card p-1">
              {(
                (isWatch
                  ? [["campus2d", "楼层平面"], ["groups", "分组卡片"]]
                  : [["campus2d", "楼层平面"], ["campus3d", "3D 导览"], ["groups", "分组卡片"]]) as Array<[CampusViewMode, string]>
              ).map(([key, label]) => (
                <button
                  key={key}
                  type="button"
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
            <Button variant="outline" size="sm" onClick={() => void load(true)} disabled={loading || refreshing}>
              <RefreshCw className={cn("size-4", (loading || refreshing) && "animate-spin")} />
              刷新列表
            </Button>
          </div>
        }
        meta={
          status
            ? status.accounts_total
              ? `DSS 多账户聚合：${status.accounts_ready ?? 0}/${status.accounts_total} 个楼层账号登录态保活中`
              : status.session_cached
                ? "DSS 登录态已缓存保活"
                : "DSS 首次访问自动登录"
            : undefined
        }
      />

      <div className="mt-4 space-y-5">
        {loading ? <LoadingBlock label="正在读取监控通道…" /> : null}
        {error ? <ErrorBlock message={error} onRetry={() => void load()} /> : null}
        {!loading && !error && cameras.length === 0 ? <EmptyBlock title="当前账号没有可见监控通道" /> : null}

        {!loading && !error && cameras.length > 0 ? (
          <div className="space-y-4">
            {/* Keep one 3D instance alive after first visit (CSS-hidden otherwise) so switching views is instant; never mount on watch */}
            {!isWatch && (visited3D.current || viewMode === "campus3d") ? (
              <div className={viewMode === "campus3d" ? "block" : "hidden"}>
                <Suspense fallback={<LoadingBlock label="正在加载 3D 模型…" />}>
                  <DssCampus3D
                    floorGroups={floorGroups}
                    selectedSeg={selectedSeg}
                    selectedFloor={selectedFloor}
                    onSelectFloor={handleSelectFloor}
                    onOpenCamera={setActiveId}
                  />
                </Suspense>
              </div>
            ) : null}
            {viewMode === "campus2d" ? (
              <DssCampus2D
                floorGroups={floorGroups}
                selectedSeg={selectedSeg}
                selectedFloor={selectedFloor}
                onSelectFloor={handleSelectFloor}
                onOpenCamera={setActiveId}
              />
            ) : null}

            {/* Selected floor detail strip (3D view only; 2D plan shows room cards inline) */}
            {activeFloorGroup && !isWatch && viewMode === "campus3d" ? (
              <section className="space-y-2.5 rounded-lg border border-border bg-card p-3 sm:p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h2 className="text-sm font-semibold">
                    {activeFloorGroup.label} · {activeFloorGroup.cameras.length} 路监控
                  </h2>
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
                <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-3 lg:grid-cols-5">
                  {activeFloorGroup.cameras.map((cam) => (
                    <button
                      key={cam.id}
                      type="button"
                      onClick={() => setActiveId(cam.id)}
                      className="group flex flex-col items-start rounded-lg border border-border bg-background p-3 text-left transition-colors hover:border-foreground/40 active:bg-muted"
                    >
                      <div className="flex w-full items-center justify-between text-muted-foreground">
                        <Cctv className="size-4" />
                        <Play className="size-3.5" />
                      </div>
                      <span className="mt-2 text-sm font-semibold text-foreground">{shortName(cam)}</span>
                      <span className="font-mono text-[10px] text-muted-foreground">{cam.id.split("$")[0]}</span>
                    </button>
                  ))}
                </div>
              </section>
            ) : null}

            {unmapped.length > 0 ? (
              <section className="space-y-2 rounded-lg border border-border bg-card p-3 sm:p-4">
                <h2 className="text-sm font-semibold">其他未定位通道（{unmapped.length}）</h2>
                <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
                  {unmapped.map((cam) => (
                    <Button key={cam.id} size="sm" variant="outline" onClick={() => setActiveId(cam.id)}>
                      {shortName(cam)}
                    </Button>
                  ))}
                </div>
              </section>
            ) : null}
          </div>
        ) : null}

        {!loading && !error && cameras.length > 0 && viewMode === "groups" ? (
          <div className="space-y-5">
            {groupEntries.map(([branch, list]) => (
              <section key={branch} className="min-w-0 space-y-2.5">
                <div className="flex flex-wrap items-baseline justify-between gap-2">
                  <h2 className="text-sm font-semibold text-foreground">{branch}</h2>
                  <span className="text-xs text-muted-foreground">{list.length} 路监控</span>
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
                  {list.map((cam) => (
                    <button
                      key={cam.id}
                      type="button"
                      onClick={() => setActiveId(cam.id)}
                      className="group flex flex-col rounded-lg border border-border bg-card p-4 text-left transition-colors hover:border-foreground/40 active:bg-muted"
                    >
                      <div className="flex aspect-video w-full items-center justify-center rounded-md border border-dashed border-border bg-muted/40">
                        <div className="flex flex-col items-center gap-2 text-muted-foreground">
                          <Cctv className="size-8 stroke-[1.5]" />
                          <span className="inline-flex items-center gap-1 text-xs font-medium text-foreground">
                            <Play className="size-3.5" /> 点击播放
                          </span>
                        </div>
                      </div>
                      <div className="mt-3 flex min-w-0 items-center justify-between gap-2">
                        <span className="truncate text-sm font-semibold">{shortName(cam)}</span>
                        <span className="shrink-0 font-mono text-xs text-muted-foreground">
                          {cam.id.split("$")[0]}
                        </span>
                      </div>
                    </button>
                  ))}
                </div>
              </section>
            ))}
          </div>
        ) : null}
      </div>
    </div>
  );
}

function StreamViewer({
  cam,
  quality,
  onQualityChange,
  mode,
  onModeChange,
  onClose,
  siblings = [],
  onSelectSibling,
}: {
  cam: DssCamera;
  quality: Quality;
  onQualityChange: (q: Quality) => void;
  mode: Mode;
  onModeChange: (m: Mode) => void;
  onClose: () => void;
  siblings?: DssCamera[];
  onSelectSibling?: (id: string) => void;
}) {
  const [scale, setScale] = useState(1);
  const [tx, setTx] = useState(0);
  const [ty, setTy] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [nonce, setNonce] = useState(0);
  const [fs, setFs] = useState(false);
  const [fallbackFs, setFallbackFs] = useState(false);

  const wrapRef = useRef<HTMLDivElement | null>(null);
  const playerRef = useRef<HTMLDivElement | null>(null);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const imgRef = useRef<HTMLImageElement | null>(null);

  const viewRef = useRef({ scale: 1, tx: 0, ty: 0 });
  const pinchRef = useRef<{ dist: number; scale: number } | null>(null);
  const panRef = useRef<{ x: number; y: number; tx: number; ty: number } | null>(null);
  const lastTapRef = useRef(0);

  const apply = useCallback((ns: number, ntx: number, nty: number) => {
    const s = Math.max(1, Math.min(5, ns));
    const mx = (s - 1) * 300;
    const my = (s - 1) * 300;
    const nx = s === 1 ? 0 : Math.max(-mx, Math.min(mx, ntx));
    const ny = s === 1 ? 0 : Math.max(-my, Math.min(my, nty));
    viewRef.current = { scale: s, tx: nx, ty: ny };
    setScale(s);
    setTx(nx);
    setTy(ny);
  }, []);

  // Fullscreen API listener (falls back to CSS fixed overlay on watches that block it).
  useEffect(() => {
    const onFsChange = () => {
      setFs(Boolean(document.fullscreenElement));
    };
    document.addEventListener("fullscreenchange", onFsChange);
    return () => document.removeEventListener("fullscreenchange", onFsChange);
  }, []);

  const toggleFullscreen = useCallback(async () => {
    const el = playerRef.current;
    if (!el) return;
    if (fallbackFs) {
      setFallbackFs(false);
      return;
    }
    if (document.fullscreenElement) {
      try {
        await document.exitFullscreen();
      } catch {
        setFallbackFs(false);
      }
      return;
    }
    try {
      if (el.requestFullscreen) {
        await el.requestFullscreen();
      } else {
        setFallbackFs(true);
      }
    } catch {
      setFallbackFs(true);
    }
  }, [fallbackFs]);

  // Touch zoom / pan on the stage container.
  useEffect(() => {
    const el = wrapRef.current?.querySelector("[data-stage]") as HTMLDivElement | null;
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
  }, [apply, mode, cam.id]);

  // Mode 1: low-latency fMP4 over WebSocket -> MediaSource Extensions (<video>).
  useEffect(() => {
    if (mode !== "hd-low") return;
    const video = videoRef.current;
    if (!video) return;

    let closed = false;
    let ws: WebSocket | null = null;
    let ms: MediaSource | null = null;
    let objectUrl = "";
    let sb: SourceBuffer | null = null;
    let mimeChosen: string | null = null;
    const pending: Uint8Array[] = [];
    let retryTimer: number | undefined;
    let pingTimer: number | undefined;
    let stallTimer: number | undefined;
    let lastAppend = performance.now();
    let gotFrame = false;

    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const wsUrl = `${proto}//${window.location.host}/api/v1/dss/ws/${encodeURIComponent(cam.id)}?q=${quality}`;

    const teardownSocket = () => {
      if (pingTimer) window.clearInterval(pingTimer);
      pingTimer = undefined;
      if (ws) {
        ws.onopen = null;
        ws.onmessage = null;
        ws.onerror = null;
        ws.onclose = null;
        try {
          ws.close();
        } catch {
          /* ignore */
        }
        ws = null;
      }
    };

    let retryDelayMs = 1500;
    const scheduleReconnect = (msg: string) => {
      if (closed || retryTimer) return;
      teardownSocket();
      setError(msg);
      const wait = retryDelayMs;
      retryDelayMs = Math.min(retryDelayMs * 2, 20000);
      retryTimer = window.setTimeout(() => {
        retryTimer = undefined;
        connect();
      }, wait);
    };

    const tryCreateSourceBuffer = (serverMime?: string) => {
      if (!ms || ms.readyState !== "open" || sb) return;
      const chosen = pickMime(mimeChosen || serverMime);
      if (!chosen) {
        closed = true;
        onModeChange("mjpeg");
        return;
      }
      mimeChosen = chosen;
      try {
        sb = ms.addSourceBuffer(chosen);
      } catch {
        closed = true;
        onModeChange("mjpeg");
        return;
      }
      sb.addEventListener("updateend", flush);
      flush();
    };

    const flush = () => {
      if (!sb || !ms || ms.readyState !== "open" || sb.updating) return;
      if (pending.length > 0) {
        const next = pending.shift();
        if (next) {
          try {
            sb.appendBuffer(next as BufferSource);
            lastAppend = performance.now();
            if (!gotFrame) {
              gotFrame = true;
              retryDelayMs = 1500;
              setError(null);
            }
          } catch {
            pending.length = 0;
            try {
              if (sb.buffered.length > 0) {
                sb.remove(0, sb.buffered.end(0) - 2);
              }
            } catch {
              return;
            }
          }
        }
      }
      try {
        if (video.buffered.length > 0) {
          const end = video.buffered.end(video.buffered.length - 1);
          if (end - video.currentTime > 1.5) {
            video.currentTime = Math.max(0, end - 0.3);
          }
        }
        if (video.paused && sb.buffered.length >= 0) {
          void video.play().catch(() => {});
        }
      } catch {
        /* ignore */
      }
    };

    const connect = () => {
      if (closed) return;
      setError("正在建立低延迟连接（首次约需 5~10 秒）…");
      pending.length = 0;
      sb = null;
      gotFrame = false;
      lastAppend = performance.now();

      ms = new MediaSource();
      objectUrl = URL.createObjectURL(ms);
      ms.addEventListener("sourceopen", () => {
        if (closed) return;
        tryCreateSourceBuffer();
      });
      video.muted = true;
      video.src = objectUrl;

      ws = new WebSocket(wsUrl);
      ws.binaryType = "arraybuffer";

      ws.onopen = () => {
        pingTimer = window.setInterval(() => {
          if (ws && ws.readyState === WebSocket.OPEN) {
            try {
              ws.send("ping");
            } catch {
              /* ignore */
            }
          }
        }, 15000);
      };

      ws.onmessage = (ev) => {
        if (closed) return;
        lastAppend = performance.now();
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data) as { type?: string; mime?: string };
            if (msg.type === "init") {
              mimeChosen = pickMime(msg.mime);
              if (!mimeChosen) {
                closed = true;
                teardownSocket();
                onModeChange("mjpeg");
                return;
              }
              tryCreateSourceBuffer(msg.mime);
            }
          } catch {
            /* ignore malformed control message */
          }
          return;
        }
        pending.push(new Uint8Array(ev.data as ArrayBuffer));
        if (pending.length > 120) pending.splice(0, pending.length - 40);
        flush();
      };

      ws.onerror = () => {
        scheduleReconnect("视频连接异常，正在自动重连…");
      };

      ws.onclose = () => {
        if (!closed) scheduleReconnect("连接断开，正在自动重连…");
      };
    };

    connect();

    // If MSE cannot decode within 35s (cold RTSP+encode start takes 5~12s), or
    // stalls >20s mid-stream, fall back to MJPEG. Never abort early: a retry
    // restarts RTSP from zero and makes first paint even slower.
    stallTimer = window.setInterval(() => {
      if (closed) return;
      const idleMs = performance.now() - lastAppend;
      if ((!gotFrame && idleMs > 35000) || (gotFrame && idleMs > 20000)) {
        if (!gotFrame) {
          closed = true;
          teardownSocket();
          setError("低延迟流无响应，已切换到兼容模式");
          onModeChange("mjpeg");
        } else {
          scheduleReconnect("画面卡住，正在重连…");
        }
      }
    }, 2000);

    return () => {
      closed = true;
      if (retryTimer) window.clearTimeout(retryTimer);
      if (stallTimer) window.clearInterval(stallTimer);
      teardownSocket();
      if (sb && ms) {
        try {
          if (ms.readyState === "open") ms.removeSourceBuffer(sb);
        } catch {
          /* ignore */
        }
      }
      sb = null;
      if (video) {
        video.pause();
        try {
          video.removeAttribute("src");
          video.load();
        } catch {
          /* ignore */
        }
      }
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cam.id, quality, mode, nonce, onModeChange]);

  // Video element always stays muted: sound is played via the dedicated PCM WebSocket
  // (DssAudioControl) so missing camera audio never stalls video and never double-plays.
  useEffect(() => {
    if (videoRef.current) videoRef.current.muted = true;
  }, [mode]);

  // Mode 2: MJPEG stream (<img>) for watch / fallback.
  const mjpegSrc =
    mode === "mjpeg" ? `/api/v1/dss/stream/${encodeURIComponent(cam.id)}?q=${quality}&r=${nonce}` : undefined;

  // MJPEG has no <video> events: clear error once frames arrive, warn if none in 12s.
  const mjpegLiveRef = useRef(false);
  useEffect(() => {
    mjpegLiveRef.current = false;
    if (mode !== "mjpeg") return;
    setError("正在连接兼容模式视频流…");
    const t = window.setTimeout(() => {
      if (!mjpegLiveRef.current) {
        setError("视频流 12 秒未出画面，可点右上角重连或切低延迟模式");
      }
    }, 12000);
    return () => window.clearTimeout(t);
  }, [mode, mjpegSrc]);

  const isOverlay = fs || fallbackFs;

  // CSS-fallback fullscreen (watches without Fullscreen API): ancestor .page-enter
  // keeps `transform` forever via animation-fill-mode:both, which would otherwise
  // trap position:fixed inside the content column. Disable that animation while open.
  useEffect(() => {
    if (!isOverlay) return;
    const els = Array.from(document.querySelectorAll<HTMLElement>(".page-enter"));
    const prev = els.map((el) => el.style.animation);
    for (const el of els) el.style.animation = "none";
    return () => {
      els.forEach((el, i) => {
        el.style.animation = prev[i] || "";
      });
    };
  }, [isOverlay]);

  const playerNode = (
    <div
      ref={playerRef}
      data-testid="dss-player"
      className={cn(
        "rounded-xl border border-border bg-card shadow-sm",
        isOverlay && "z-50 flex flex-col rounded-none border-0 bg-black p-2 sm:p-3",
      )}
      style={
        isOverlay
          ? { position: "fixed", top: 0, left: 0, right: 0, bottom: 0, width: "100vw", height: "100vh" }
          : undefined
      }
    >
      {/* Compact two-row toolbar card (replaces the previous 3 separate floating rows) */}
      <div
        className={cn("space-y-2 px-3 pt-2.5 pb-2.5", isOverlay && "rounded-lg")}
        style={isOverlay ? { backgroundColor: "rgba(24, 24, 27, 0.92)" } : undefined}
      >
        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="outline"
            size="icon-sm"
            onClick={onClose}
            aria-label="返回列表"
            title="返回列表"
          >
            {isOverlay ? <X className="size-4" /> : <ChevronLeft className="size-4" />}
          </Button>
          <div className="flex min-w-0 items-baseline gap-2">
            <span className={cn("text-base font-semibold tracking-tight", isOverlay && "text-white")}>
              {shortName(cam)}
            </span>
            <span className={cn("truncate rounded bg-muted px-1.5 py-0.5 text-[11px]", isOverlay && "bg-white/10 text-white/70")}>
              {branchOf(cam)}
            </span>
          </div>

          {siblings.length > 1 && onSelectSibling ? (
            <div className="flex min-w-0 w-full flex-1 items-center sm:w-auto sm:justify-end">
              <div className="flex max-w-full items-center gap-0.5 overflow-x-auto rounded-lg border border-border bg-muted p-0.5">
                {siblings.map((c) => {
                  const selected = c.id === cam.id;
                  return (
                    <button
                      key={c.id}
                      type="button"
                      onClick={() => onSelectSibling(c.id)}
                      className={cn(
                        "shrink-0 rounded-md px-2 py-1 text-xs font-medium tabular-nums transition-colors",
                        selected
                          ? "bg-primary text-primary-foreground shadow-xs"
                          : "text-muted-foreground hover:text-foreground",
                      )}
                    >
                      {shortName(c)}
                    </button>
                  );
                })}
              </div>
            </div>
          ) : null}
        </div>

        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-2">
            {/* Segmented quality preset */}
            <div className="flex items-center rounded-lg border border-border bg-muted p-0.5">
              {PRESETS.map((p) => (
                <button
                  key={p.key}
                  type="button"
                  onClick={() => onQualityChange(p.key)}
                  className={cn(
                    "rounded-md px-2.5 py-1 text-xs font-medium transition-colors",
                    p.key === quality
                      ? "bg-primary text-primary-foreground shadow-xs"
                      : "text-muted-foreground hover:text-foreground",
                  )}
                >
                  {p.label}
                </button>
              ))}
            </div>
            {supportsMse() ? (
              <button
                type="button"
                onClick={() => onModeChange(mode === "hd-low" ? "mjpeg" : "hd-low")}
                title="低延迟模式流量更省；兼容模式适配手表但无声音"
                className={cn(
                  "h-8 rounded-md border px-2.5 text-xs font-medium transition-colors",
                  mode === "mjpeg"
                    ? "border-border bg-accent text-foreground"
                    : "border-border bg-card text-muted-foreground hover:text-foreground",
                )}
              >
                {mode === "hd-low" ? "兼容模式" : "低延迟模式"}
              </button>
            ) : null}
          </div>

          <div className="flex flex-wrap items-center gap-1.5">
            {mode === "hd-low" ? (
              <DssAudioControl camId={cam.id} active={mode === "hd-low"} overlay={isOverlay} />
            ) : null}
            <div className="flex items-center rounded-lg border border-border bg-card p-0.5">
              <button
                type="button"
                aria-label="缩小"
                title="缩小"
                onClick={() => apply(scale / 1.5, tx / 1.5, ty / 1.5)}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                <Minus className="size-3.5" />
              </button>
              <span className="min-w-10 text-center text-xs tabular-nums text-muted-foreground">{scale.toFixed(1)}x</span>
              <button
                type="button"
                aria-label="放大"
                title="放大"
                onClick={() => apply(scale * 1.5, tx, ty)}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                <Plus className="size-3.5" />
              </button>
            </div>
            <div className="flex items-center rounded-lg border border-border bg-card p-0.5">
              <button
                type="button"
                aria-label="复位"
                title="复位缩放"
                onClick={() => apply(1, 0, 0)}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                <RotateCcw className="size-3.5" />
              </button>
              <button
                type="button"
                aria-label="重连"
                title="重新连接"
                onClick={() => {
                  setError(null);
                  setNonce((n) => n + 1);
                }}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                <RefreshCw className="size-3.5" />
              </button>
              <button
                type="button"
                aria-label="全屏"
                title={isOverlay ? "退出全屏" : "全屏（含工具栏，可开关声音）"}
                onClick={() => void toggleFullscreen()}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                {isOverlay ? <Minimize className="size-3.5" /> : <Maximize className="size-3.5" />}
              </button>
            </div>
          </div>
        </div>
      </div>

      <div
        ref={wrapRef}
        className={cn(
          "relative mx-3 mb-3 flex items-center justify-center overflow-hidden rounded-lg border border-border bg-black select-none",
          isOverlay && "m-0 min-h-0 flex-1 border-0 rounded-none",
        )}
        style={{ aspectRatio: isOverlay ? undefined : "16 / 9", touchAction: "none" }}
      >
        {mode === "hd-low" ? (
          <video
            ref={videoRef}
            playsInline
            autoPlay
            muted
            controls={false}
            onClick={() => {
              if (videoRef.current && videoRef.current.paused) {
                void videoRef.current.play().catch(() => {});
              }
            }}
            className="block h-full w-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        ) : (
          <img
            ref={imgRef}
            src={mjpegSrc}
            alt={`监控 ${shortName(cam)}`}
            draggable={false}
            onLoad={() => {
              mjpegLiveRef.current = true;
              setError(null);
            }}
            onError={() => setError("画面连接中断，点右上角重连")}
            className="block h-full w-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        )}
        {error ? (
          <div className="pointer-events-none absolute left-3 top-3 z-10 rounded bg-black/80 px-3 py-1.5 text-xs text-white">{error}</div>
        ) : null}
      </div>
    </div>
  );

  return playerNode;
}
