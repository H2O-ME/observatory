import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ChevronLeft, Cctv, Maximize, Minimize, Minus, Play, Plus, RefreshCw, RotateCcw, X } from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { DssAudioControl } from "@/components/dss-audio-control";
import { DssCampus2D } from "@/components/dss-campus-2d";
import { DssQuickRecordButton, DssRecordPanel } from "@/components/dss-record-panel";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { supportsDssMse, useDssVideo, type DssMode as Mode, type DssQuality as Quality } from "@/hooks/use-dss-playback";
import { useViewport } from "@/hooks/use-viewport";
import { FLOOR_LABELS, SEGMENTS, buildFloorGroups, locateCamera, shortCamName, naturalCompare } from "@/lib/dss-campus";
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

const PRESETS: Array<{ key: Quality; label: string }> = [
  { key: "low", label: "省流" },
  { key: "mid", label: "标清" },
  { key: "hd", label: "高清" },
];

function shortName(cam: DssCamera): string {
  return shortCamName(cam);
}

function branchOf(cam: DssCamera): string {
  return (cam.group || cam.org || cam.org_path || "未分组").trim();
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
  const [cameras, setCameras] = useState<DssCamera[]>([]);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [activeId, setActiveId] = useState<string | null>(null);
  const [quality, setQuality] = useState<Quality>(() => (isWatch ? "low" : "mid"));
  const [preferredMode, setMode] = useState<Mode>(() => supportsDssMse() ? "hd-low" : "mjpeg");
  const mode = isWatch ? "mjpeg" : preferredMode;
  const [viewMode, setViewMode] = useState<CampusViewMode>(() => defaultCampusView(isWatch));
  const [selectedSeg, setSelectedSeg] = useState<number | null>(null);
  const [selectedFloor, setSelectedFloor] = useState<number | null>(null);
  const [showRecords, setShowRecords] = useState(false);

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

  const requestRef = useRef<AbortController | null>(null);
  const load = useCallback(async () => {
    requestRef.current?.abort();
    const ctrl = new AbortController();
    requestRef.current = ctrl;
    setRefreshing(true);
    setError(null);
    const timer = window.setTimeout(() => ctrl.abort(), 15000);
    try {
      const req = { credentials: "include" as const, signal: ctrl.signal };
      void fetch("/api/v1/dss/status", req).then(async (response) => {
        if (!response.ok) return;
        const body = await response.json();
        if (requestRef.current === ctrl && !ctrl.signal.aborted) setStatus(body.data as DssStatus);
      }).catch(() => { /* The channel list is authoritative. */ });
      const response = await fetch("/api/v1/dss/cameras", req);
      const body = await response.json().catch(() => null);
      if (!response.ok || !Array.isArray(body?.data?.cameras)) {
        throw new Error(body?.message || `通道列表获取失败（${response.status}）`);
      }
      const nextCams = body.data.cameras as DssCamera[];
      if (requestRef.current === ctrl) {
        if (nextCams.length === 0) {
          // Never overwrite a previously loaded non-empty list with a transient empty response.
          setError((prev) => prev || "暂时没有读取到通道，请点刷新列表重试");
        } else {
          setCameras(nextCams);
        }
      }
    } catch (e) {
      if (requestRef.current === ctrl) setError(ctrl.signal.aborted ? "读取超时，请点重试" : e instanceof Error ? e.message : "加载失败");
    } finally {
      window.clearTimeout(timer);
      if (requestRef.current === ctrl) {
        setLoading(false);
        setRefreshing(false);
      }
    }
  }, []);

  useEffect(() => {
    void load();
    return () => {
      requestRef.current?.abort();
      requestRef.current = null;
    };
  }, [load]);

  const activeCam = cameras.find((c) => c.id === activeId) || null;
  const groupEntries = useMemo(() => {
    const groups = new Map<string, DssCamera[]>();
    for (const cam of cameras) {
      const branch = branchOf(cam);
      const list = groups.get(branch);
      if (list) list.push(cam);
      else groups.set(branch, [cam]);
    }
    const entries = [...groups.entries()].sort((a, b) => naturalCompare(groupSortKey(a[0]), groupSortKey(b[0])));
    for (const [, list] of entries) list.sort((a, b) => naturalCompare(shortName(a), shortName(b)));
    return entries;
  }, [cameras]);

  const { groups: floorGroups, unmapped } = useMemo(() => buildFloorGroups(cameras), [cameras]);
  const floorGroup = (seg: number, floor: number) => floorGroups.get(`${SEGMENTS[seg].prefix}${FLOOR_LABELS[floor - 1]}`);
  const activeFloorGroup = selectedSeg !== null && selectedFloor !== null ? floorGroup(selectedSeg, selectedFloor) : undefined;
  const browseScrollRef = useRef(0);
  const returnedRef = useRef(false);
  const openCamera = useCallback((id: string) => {
    browseScrollRef.current = window.scrollY;
    setActiveId(id);
  }, []);

  useEffect(() => {
    if (activeId) {
      returnedRef.current = true;
    } else if (returnedRef.current) {
      returnedRef.current = false;
      window.scrollTo(0, browseScrollRef.current);
    }
  }, [activeId]);

  if (activeCam) {
    const loc = locateCamera(activeCam);
    const locFloorCams = (loc && floorGroup(loc.segIndex, loc.floor)?.cameras) ||
      groupEntries.find(([branch]) => branch === branchOf(activeCam))?.[1] || [];
    return (
      <StreamViewer
        cam={activeCam}
        quality={quality}
        onQualityChange={setQuality}
        mode={mode}
        onModeChange={setMode}
        onClose={() => setActiveId(null)}
        isWatch={isWatch}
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
        description="选择楼段与楼层，点机位打开实时画面。"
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
            <Button variant={showRecords ? "default" : "outline"} size="sm" onClick={() => setShowRecords((v) => !v)}>
              {showRecords ? "返回监控" : "后台录制"}
            </Button>
            <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading || refreshing}>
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

      {showRecords ? (
        <div className="mt-4">
          <DssRecordPanel cameras={cameras} />
        </div>
      ) : (
      <div className="mt-4 space-y-5">
        {loading ? <LoadingBlock label="正在读取监控通道…" /> : null}
        {error ? <ErrorBlock message={cameras.length ? `保留上次加载的通道。${error}` : error} onRetry={() => void load()} /> : null}
        {!loading && !error && cameras.length === 0 ? <EmptyBlock title="暂未读取到监控通道，请点右上角「刷新列表」重试" /> : null}

        {!loading && cameras.length > 0 ? (
          <div className="space-y-4">
            {!isWatch && viewMode === "campus3d" ? (
                <Suspense fallback={<LoadingBlock label="正在加载 3D 模型…" />}>
                  <DssCampus3D
                    floorGroups={floorGroups}
                    selectedSeg={selectedSeg}
                    selectedFloor={selectedFloor}
                    onSelectFloor={handleSelectFloor}
                    onOpenCamera={openCamera}
                  />
                </Suspense>
            ) : null}
            {viewMode === "campus2d" ? (
              <DssCampus2D
                floorGroups={floorGroups}
                selectedSeg={selectedSeg}
                selectedFloor={selectedFloor}
                onSelectFloor={handleSelectFloor}
                onOpenCamera={openCamera}
              />
            ) : null}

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
                      onClick={() => openCamera(cam.id)}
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

            {viewMode !== "groups" && unmapped.length > 0 ? (
              <section className="space-y-2 rounded-lg border border-border bg-card p-3 sm:p-4">
                <h2 className="text-sm font-semibold">其他未定位通道（{unmapped.length}）</h2>
                <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
                  {unmapped.map((cam) => (
                    <Button key={cam.id} size="sm" variant="outline" onClick={() => openCamera(cam.id)}>
                      {shortName(cam)}
                    </Button>
                  ))}
                </div>
              </section>
            ) : null}
          </div>
        ) : null}

        {!loading && cameras.length > 0 && viewMode === "groups" ? (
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
                      onClick={() => openCamera(cam.id)}
                      className="group flex min-w-0 items-center gap-3 rounded-lg border border-border bg-card p-3 text-left transition-colors hover:bg-accent"
                    >
                      <Cctv className="size-4 shrink-0 text-muted-foreground" />
                      <span className="min-w-0 flex-1 truncate text-sm font-medium">{shortName(cam)}</span>
                      <Play className="size-3.5 shrink-0 text-muted-foreground" />
                    </button>
                  ))}
                </div>
              </section>
            ))}
          </div>
        ) : null}
      </div>
      )}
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
  isWatch,
  siblings = [],
  onSelectSibling,
}: {
  cam: DssCamera;
  quality: Quality;
  onQualityChange: (q: Quality) => void;
  mode: Mode;
  onModeChange: (m: Mode) => void;
  onClose: () => void;
  isWatch: boolean;
  siblings?: DssCamera[];
  onSelectSibling?: (id: string) => void;
}) {
  const [scale, setScale] = useState(1);
  const [tx, setTx] = useState(0);
  const [ty, setTy] = useState(0);
  const [size, setSize] = useState("");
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
    const mx = (s - 1) * (wrapRef.current?.clientWidth ?? 0) / 2;
    const my = (s - 1) * (wrapRef.current?.clientHeight ?? 0) / 2;
    const nx = s === 1 ? 0 : Math.max(-mx, Math.min(mx, ntx));
    const ny = s === 1 ? 0 : Math.max(-my, Math.min(my, nty));
    viewRef.current = { scale: s, tx: nx, ty: ny };
    setScale(s);
    setTx(nx);
    setTy(ny);
  }, []);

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
    if (isWatch) {
      setFallbackFs(true);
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
  }, [fallbackFs, isWatch]);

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

  useEffect(() => { apply(1, 0, 0); }, [apply, cam.id]);
  useEffect(() => {
    if (!fallbackFs) return;
    const exitOnEscape = (ev: KeyboardEvent) => { if (ev.key === "Escape") setFallbackFs(false); };
    document.addEventListener("keydown", exitOnEscape);
    return () => document.removeEventListener("keydown", exitOnEscape);
  }, [fallbackFs]);

  // Never pause or tear down video/audio on blur or tab switch.
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  const streamId = encodeURIComponent(cam.id);
  const query = `q=${quality}&r=${nonce}`;
  const useVideo = mode === "hd-low";
  const useImage = mode === "mjpeg";
  const onUnsupported = useCallback(() => onModeChange("mjpeg"), [onModeChange]);
  const videoNotice = useDssVideo({
    videoRef, url: useVideo ? `${proto}//${window.location.host}/api/v1/dss/ws/${streamId}?${query}` : undefined, onUnsupported,
  });
  const mjpegSrc = useImage ? `/api/v1/dss/stream/${streamId}?${query}` : undefined;
  const [imageNotice, setImageNotice] = useState<string | null>(null);
  const [imageRetry, setImageRetry] = useState(0);
  const markImage = useCallback(() => {
    const image = imgRef.current;
    if (!image?.naturalWidth) return;
    setSize(`${image.naturalWidth} × ${image.naturalHeight}`);
    setImageNotice(null);
  }, []);
  useEffect(() => {
    setSize("");
  }, [query, cam.id, mode]);
  useEffect(() => {
    setImageRetry(0);
  }, [mjpegSrc]);
  useEffect(() => {
    if (!mjpegSrc) return;
    setImageNotice(imageRetry ? "连接中断，正在恢复兼容画面…" : "正在连接兼容模式…");
    const timer = window.setInterval(() => {
      if (!imgRef.current?.naturalWidth) return;
      markImage();
      window.clearInterval(timer);
    }, 400);
    const watchdog = window.setTimeout(() => {
      if (!imgRef.current?.naturalWidth) setImageNotice("暂未收到画面，可手动重连");
    }, 10000);
    return () => {
      window.clearInterval(timer);
      window.clearTimeout(watchdog);
    };
  }, [mjpegSrc, imageRetry, markImage]);
  useEffect(() => {
    if (!mjpegSrc || imageNotice !== "画面已断开") return;
    if (imageRetry >= 3) {
      setImageNotice("视频流已断开，请点重连");
      return;
    }
    const timer = window.setTimeout(() => setImageRetry((r) => r + 1), 800 * (2 ** imageRetry));
    return () => window.clearTimeout(timer);
  }, [mjpegSrc, imageNotice, imageRetry]);

  const notice = mode === "hd-low" ? videoNotice : imageNotice;
  const isOverlay = fs || fallbackFs;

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
                      aria-pressed={selected}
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
            <div className="flex items-center rounded-lg border border-border bg-muted p-0.5">
              {PRESETS.map((p) => (
                <button
                  key={p.key}
                  type="button"
                  aria-pressed={quality === p.key}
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
            {!isWatch && supportsDssMse() ? (
              <button
                type="button"
                onClick={() => onModeChange(mode === "hd-low" ? "mjpeg" : "hd-low")}
                title={mode === "hd-low" ? "切换到兼容模式（耗流量较多，无声音）" : "切换到低延迟模式"}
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
            <DssQuickRecordButton cid={cam.id} />
          </div>

          <div className="flex flex-wrap items-center gap-1.5">
            {mode === "hd-low" ? (
              <DssAudioControl camId={cam.id} active={true} overlay={isOverlay} />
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
                  setNonce((n) => n + 1);
                }}
                className="inline-flex size-7 items-center justify-center rounded text-muted-foreground hover:bg-muted hover:text-foreground"
              >
                <RefreshCw className="size-3.5" />
              </button>
              <button
                type="button"
                aria-label={isOverlay ? "退出全屏" : "全屏"}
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
          "relative overflow-hidden rounded-lg border border-border bg-black select-none",
          isOverlay ? "min-h-0 flex-1 rounded-none border-0" : "ratio-16-9 mx-3 mb-3",
        )}
        style={{ touchAction: isWatch && !isOverlay ? "pan-y pinch-zoom" : "none" }}
      >
        {useVideo ? (
          <video
            ref={videoRef}
            playsInline
            autoPlay
            muted
            controls={false}
            aria-label={`监控 ${shortName(cam)}`}
            onResize={(ev) => {
              const { videoWidth, videoHeight } = ev.currentTarget;
              if (videoWidth > 0) setSize(`${videoWidth} × ${videoHeight}`);
            }}
            onClick={() => {
              if (videoRef.current && videoRef.current.paused) {
                void videoRef.current.play().catch(() => {});
              }
            }}
            className="absolute inset-0 block size-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        ) : useImage ? (
          <img
            key={`${mjpegSrc}-${imageRetry}`}
            ref={imgRef}
            src={`${mjpegSrc}&retry=${imageRetry}`}
            alt={`监控 ${shortName(cam)}`}
            draggable={false}
            onLoad={markImage}
            onError={() => setImageNotice("画面已断开")}
            className="absolute inset-0 block size-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        ) : null}
        <div className="pointer-events-none absolute inset-x-2 top-2 flex items-start justify-between gap-2 text-xs text-white">
          <span role="status" className="rounded bg-black/80 px-2 py-1">{notice ?? "直播中"}</span>
          {size && !notice ? <span className="rounded bg-black/80 px-2 py-1 tabular-nums">{size}</span> : null}
        </div>
      </div>
    </div>
  );

  return playerNode;
}
