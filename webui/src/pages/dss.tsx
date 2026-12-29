import { Suspense, lazy, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { Link } from "react-router-dom";
import { Captions, ChevronLeft, Maximize, Minimize, Minus, Plus, RefreshCw, X } from "lucide-react";

import { ErrorBlock, LoadingBlock } from "@/components/async-state";
import { DssAudioControl } from "@/components/dss-audio-control";
import { DssCampus2D } from "@/components/dss-campus-2d";
import { DssChannelGrid, DssChannelToolbar, DssQuickRecordButton } from "@/components/dss-record-panel";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Badge } from "@/components/ui/badge";
import { Button, buttonVariants } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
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
  // Only the watch defaults to the lightweight 2D floor plan; desktop/phone get 3D.
  if (watch) return "campus2d";
  try {
    const saved = sessionStorage.getItem("obs_dss_view_mode_v3");
    if (saved === "campus3d" || saved === "campus2d" || saved === "groups") return saved;
  } catch {
    /* storage disabled */
  }
  return "campus3d";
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
  const [lastViewedId, setLastViewedId] = useState<string | null>(null);
  const [quality, setQuality] = useState<Quality>(() => (isWatch ? "low" : "mid"));
  const [preferredMode, setMode] = useState<Mode>(() => supportsDssMse() ? "hd-low" : "mjpeg");
  const mode = isWatch ? "mjpeg" : preferredMode;
  const [viewMode, setViewMode] = useState<CampusViewMode>(() => defaultCampusView(isWatch));
  const [selectedSeg, setSelectedSeg] = useState<number | null>(null);
  const [selectedFloor, setSelectedFloor] = useState<number | null>(null);
  const switchViewMode = (next: CampusViewMode) => {
    const target = isWatch && next === "campus3d" ? "campus2d" : next;
    setViewMode(target);
    try {
      sessionStorage.setItem("obs_dss_view_mode_v3", target);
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
  const browseRef = useRef<HTMLDivElement>(null);
  const returnTo = useRef<{ top: number; main: HTMLElement | null } | null>(null);
  const openCamera = useCallback((id: string) => {
    const main = isWatch ? null : browseRef.current?.closest("main") ?? null;
    returnTo.current = { main, top: main?.scrollTop ?? window.scrollY };
    setActiveId(id);
  }, [isWatch]);

  // AppShell scrolls <main> on desktop/phone and the document on the watch.
  const viewing = Boolean(activeCam);
  useLayoutEffect(() => {
    const saved = returnTo.current;
    if (!saved) return;
    const top = viewing ? 0 : saved.top;
    if (!isWatch && saved.main) saved.main.scrollTop = top;
    else window.scrollTo(0, top);
    if (!viewing) returnTo.current = null;
  }, [viewing, isWatch]);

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
        onClose={() => {
          setLastViewedId(activeCam.id);
          setActiveId(null);
        }}
        isWatch={isWatch}
        siblings={locFloorCams}
        onSelectSibling={setActiveId}
      />
    );
  }

  return (
    <div
      ref={browseRef}
      className={cn(
        "flex min-w-0 flex-col gap-4",
        viewMode === "campus3d" ? "lg:h-full" : "lg:min-h-full",
      )}
    >
      <PageHeader
        title="视频监控"
        inlineAction
        toolbar={cameras.length ? (
          <DssChannelToolbar isWatch={isWatch} view={viewMode} onViewChange={switchViewMode} />
        ) : undefined}
        actions={
          <>
            <Link to="/recordings" className={cn(buttonVariants({ variant: "ghost" }), "no-underline")}>
              {isWatch ? "录制" : "录制中心"}
            </Link>
            <Button variant="outline" onClick={() => void load()} disabled={loading || refreshing} aria-label="刷新通道列表">
              刷新
            </Button>
          </>
        }
        description={status?.accounts_total && status.accounts_ready != null && status.accounts_ready < status.accounts_total
          ? `楼层账号就绪 ${status.accounts_ready}/${status.accounts_total}，部分通道可能暂不可用。`
          : undefined}
      />

      {loading || (refreshing && !cameras.length) ? <LoadingBlock label="正在读取监控通道…" /> : null}
      {error ? <ErrorBlock message={cameras.length ? `保留上次加载的通道。${error}` : error} retryable onRetry={() => void load()} /> : null}

      {cameras.length > 0 ? (
        <>
          {viewMode === "groups" ? (
            <Panel className="shrink-0" bodyClassName="grid grid-cols-1 gap-x-6 gap-y-4 xl:grid-cols-2">
              {groupEntries.map(([branch, list]) => (
                <section key={branch} className="flex min-w-0 flex-col gap-2">
                  <h2 className="min-w-0 text-sm font-semibold [overflow-wrap:anywhere]">{branch}</h2>
                  <DssChannelGrid cameras={list} onChoose={openCamera} lastViewedId={lastViewedId} />
                </section>
              ))}
            </Panel>
          ) : (
            <>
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
              ) : (
                <DssCampus2D
                  floorGroups={floorGroups}
                  selectedSeg={selectedSeg}
                  selectedFloor={selectedFloor}
                  onSelectFloor={handleSelectFloor}
                  onOpenCamera={openCamera}
                  compact={viewport !== "desktop"}
                  lastViewedId={lastViewedId ?? undefined}
                />
              )}
              {unmapped.length > 0 ? (
                <details className="min-w-0">
                  <summary className="cursor-pointer py-2 text-sm font-medium">其他未定位通道（{unmapped.length}）</summary>
                  <DssChannelGrid cameras={unmapped} onChoose={openCamera} lastViewedId={lastViewedId} showGroup />
                </details>
              ) : null}
            </>
          )}
        </>
      ) : null}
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
  const [captionOn, setCaptionOn] = useState(false);
  const [captionText, setCaptionText] = useState("");
  const [captionStatus, setCaptionStatus] = useState<string>("");
  const captionWsRef = useRef<WebSocket | null>(null);

  const wrapRef = useRef<HTMLDivElement | null>(null);
  const playerRef = useRef<HTMLDivElement | null>(null);
  const videoRef = useRef<HTMLVideoElement | null>(null);
  const imgRef = useRef<HTMLImageElement | null>(null);
  const selectedSibling = useRef<HTMLButtonElement>(null);
  const desktop = useViewport() === "desktop";

  useLayoutEffect(() => {
    const item = selectedSibling.current;
    const strip = item?.parentElement;
    if (!item || !strip) return;
    const bounds = strip.getBoundingClientRect();
    const { left, right, top, bottom } = item.getBoundingClientRect();
    if (left < bounds.left || right > bounds.right) {
      strip.scrollLeft += (left + right - bounds.left - bounds.right) / 2;
    }
    if (top < bounds.top || bottom > bounds.bottom) {
      strip.scrollTop += (top + bottom - bounds.top - bounds.bottom) / 2;
    }
  }, [cam.id, siblings, fs, fallbackFs, isWatch, desktop]);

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

  // "网页全屏"（网页内全屏覆盖层）统一走 CSS fixed + Portal 到 body：
  // 1) 不受 AppShell <main> 的 overflow/transform 限制；
  // 2) 全屏容器只放画面与悬浮控制条，绝不再把侧栏/外框塞进去；
  // 3) 手表也走同一套 CSS 回退（不调用浏览器原生全屏 API，兼容手表浏览器）。
  const toggleFullscreen = useCallback(async () => {
    if (fallbackFs) {
      setFallbackFs(false);
      return;
    }
    if (document.fullscreenElement) {
      try {
        await document.exitFullscreen();
      } catch { /* ignore */ }
      setFallbackFs(false);
      return;
    }
    setFallbackFs(true);
  }, [fallbackFs]);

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
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      document.removeEventListener("keydown", exitOnEscape);
      document.body.style.overflow = prevOverflow;
    };
  }, [fallbackFs]);

  // Live captions via /api/v1/dss/ws-captions/{cid} (server Vosk ASR).
  useEffect(() => {
    if (!captionOn) {
      setCaptionText("");
      setCaptionStatus("");
      return;
    }
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    let closed = false;
    let ws: WebSocket | null = null;
    let retryTimer = 0;
    let retry = 0;
    setCaptionStatus("字幕接入中…");
    const connect = () => {
      ws = new WebSocket(`${proto}//${window.location.host}/api/v1/dss/ws-captions/${encodeURIComponent(cam.id)}`);
      captionWsRef.current = ws;
      ws.onopen = () => { retry = 0; };
      ws.onmessage = (ev) => {
        try {
          const msg = JSON.parse(String(ev.data)) as { type?: string; text?: string; state?: string };
          if (msg.type === "partial" || msg.type === "final") {
            setCaptionText(String(msg.text || ""));
            setCaptionStatus("");
          } else if (msg.type === "status") {
            setCaptionStatus(msg.state === "ready" ? "" : msg.state === "model_error" ? "字幕模型不可用" : "语音识别准备中…");
          }
        } catch { /* ignore */ }
      };
      ws.onclose = () => {
        if (closed) return;
        retry += 1;
        if (retry > 6) {
          setCaptionStatus("字幕连接中断");
          return;
        }
        setCaptionStatus("字幕重连中…");
        retryTimer = window.setTimeout(connect, Math.min(8000, 1000 * retry) + Math.floor(Math.random() * 500));
      };
    };
    connect();
    return () => {
      closed = true;
      window.clearTimeout(retryTimer);
      if (ws) {
        ws.onclose = null;
        try { ws.close(); } catch { /* ignore */ }
      }
    };
  }, [captionOn, cam.id]);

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

  const captionOverlay = captionOn && (captionText || captionStatus) ? (
    <div className="pointer-events-none absolute inset-x-0 bottom-3 flex justify-center px-4">
      <span className="max-w-3xl rounded-md bg-black/85 px-3 py-1.5 text-center text-sm leading-relaxed text-white shadow">
        {captionStatus && !captionText ? captionStatus : captionText}
      </span>
    </div>
  ) : null;

  const qualityControl = (
    <ToggleGroup
      aria-label="画质"
      value={[quality]}
      onValueChange={(vals: string[]) => {
        const v = vals[0];
        if (v === "low" || v === "mid" || v === "hd") onQualityChange(v);
      }}
      className="h-8 shrink-0"
    >
      {PRESETS.map((p) => (
        <ToggleGroupItem key={p.key} value={p.key} className="h-6 px-2 text-xs">{p.label}</ToggleGroupItem>
      ))}
    </ToggleGroup>
  );

  const zoomControls = (
    <div className="flex items-center gap-0.5">
      <Button variant="ghost" size="icon-sm" aria-label="缩小" title="缩小" onClick={() => apply(scale / 1.5, tx / 1.5, ty / 1.5)}><Minus /></Button>
      <Button variant="ghost" size="sm" aria-label="复位缩放" title="复位缩放" className="tnum px-1.5" onClick={() => apply(1, 0, 0)}>{scale.toFixed(1)}×</Button>
      <Button variant="ghost" size="icon-sm" aria-label="放大" title="放大" onClick={() => apply(scale * 1.5, tx, ty)}><Plus /></Button>
    </div>
  );

  const mediaSurface = (
    <div
      ref={wrapRef}
      className="relative min-h-0 w-full flex-1 overflow-hidden bg-black select-none"
      style={{ touchAction: isWatch && !isOverlay ? "pan-y pinch-zoom" : "none", aspectRatio: !desktop && !isOverlay ? "16 / 9" : undefined, flex: !desktop && !isOverlay ? "0 0 auto" : undefined }}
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
      <div className="pointer-events-none absolute inset-x-2 top-2 flex items-center gap-2 text-xs text-white">
        <Badge variant="secondary" role="status" className="bg-black/80 text-white hover:bg-black/80">{notice ?? "直播中"}</Badge>
        {size ? <span className="rounded bg-black/80 px-1.5 py-0.5 text-[10px] tabular-nums">{size}</span> : null}
      </div>
      {captionOverlay}
    </div>
  );

  const siblingStrip = siblings.length > 1 && onSelectSibling ? (
    <div className="scroll-x flex min-w-0 items-center gap-1" role="group" aria-label="同组通道">
      {siblings.map((c) => (
        <Button
          key={c.id}
          ref={c.id === cam.id ? selectedSibling : undefined}
          variant={c.id === cam.id ? "secondary" : "ghost"}
          size="sm"
          aria-pressed={c.id === cam.id}
          onClick={() => onSelectSibling(c.id)}
          title={shortName(c)}
          className="shrink-0"
        >
          <span className="max-w-32 truncate">{shortName(c)}</span>
        </Button>
      ))}
    </div>
  ) : null;

  if (isOverlay) {
    // Rendered via Portal at document.body so no ancestor transform/overflow can
    // shift or clip the fixed full-screen overlay.
    return createPortal(
      <div
        data-testid="dss-player-overlay"
        className="app-vh fixed top-0 right-0 bottom-0 left-0 z-50 flex w-full flex-col bg-black"
      >
        <div className="flex shrink-0 flex-wrap items-center gap-2 bg-black px-3 py-2 text-white">
          <Button variant="ghost" size="icon-sm" aria-label="退出全屏" title="退出全屏 (Esc)" onClick={() => setFallbackFs(false)} className="text-white hover:bg-white/15 hover:text-white">
            <X />
          </Button>
          <div className="min-w-0">
            <div className="truncate text-sm font-semibold">{shortName(cam)}</div>
            <div className="hidden truncate text-xs text-white/70 sm:block">{branchOf(cam)}</div>
          </div>
          <div className="ml-auto flex flex-wrap items-center gap-2">
            <div className="hidden sm:block">{qualityControl}</div>
            <Button
              variant={captionOn ? "secondary" : "ghost"} size="sm"
              aria-pressed={captionOn}
              onClick={() => setCaptionOn((v) => !v)}
              title="实时语音字幕"
              className="text-white hover:bg-white/15 hover:text-white"
            >
              <Captions className="size-4" />
              <span className="hidden md:inline">{captionOn ? "字幕开" : "字幕"}</span>
            </Button>
            {mode === "hd-low" ? <DssAudioControl camId={cam.id} active={true} overlay={true} /> : null}
            <Button variant="ghost" size="icon-sm" aria-label="退出全屏" title="退出全屏" onClick={() => setFallbackFs(false)} className="text-white hover:bg-white/15 hover:text-white">
              <Minimize />
            </Button>
          </div>
        </div>

        <div className="min-h-0 flex-1">{mediaSurface}</div>

        <div className="flex shrink-0 flex-wrap items-center gap-2 bg-black px-3 py-2 text-white">
          <div className="sm:hidden">{qualityControl}</div>
          {mode === "hd-low" ? null : null}
          {siblingStrip ? <div className="min-w-0 flex-1 overflow-hidden">{siblingStrip}</div> : null}
          <div className="ml-auto flex items-center gap-2">
            <DssQuickRecordButton key={cam.id} cid={cam.id} isWatch={isWatch} />
            {zoomControls}
            <Button variant="ghost" size="icon-sm" aria-label="重连" title="重新连接" onClick={() => setNonce((n) => n + 1)} className="text-white hover:bg-white/15 hover:text-white">
              <RefreshCw />
            </Button>
          </div>
        </div>
      </div>,
      document.body,
    );
  }

  return (
    <Card size="sm" className="h-full min-h-0 gap-0 overflow-hidden py-0" data-testid="dss-player">
      <div ref={playerRef} className="flex min-w-0 items-center gap-2 border-b border-border px-2 py-1.5">
        <Button variant="ghost" size="icon-sm" onClick={onClose} aria-label="返回列表" title="返回列表">
          <ChevronLeft />
        </Button>
        <div className="flex min-w-0 flex-col sm:flex-row sm:items-baseline sm:gap-2">
          <span className="truncate text-sm font-semibold" title={shortName(cam)}>{shortName(cam)}</span>
          <span className="truncate text-xs text-muted-foreground" title={branchOf(cam)}>{branchOf(cam)}</span>
        </div>
        <div className="ml-auto flex items-center gap-1">
          <Button
            variant={captionOn ? "secondary" : "ghost"} size="icon-sm"
            aria-label="字幕" title="实时语音字幕" aria-pressed={captionOn}
            onClick={() => setCaptionOn((v) => !v)}
          >
            <Captions />
          </Button>
          <Button variant="ghost" size="icon-sm" aria-label={isOverlay ? "退出全屏" : "全屏"} title="网页全屏" onClick={() => void toggleFullscreen()}>
            <Maximize />
          </Button>
        </div>
      </div>

      {mediaSurface}

      <div className="flex shrink-0 flex-wrap items-center gap-2 px-2 py-2">
        {mode === "hd-low" ? <DssAudioControl camId={cam.id} active={true} overlay={false} /> : null}
        <DssQuickRecordButton key={cam.id} cid={cam.id} isWatch={isWatch} />
        {qualityControl}
        {!isWatch && supportsDssMse() ? (
          <Button
            variant="ghost" size="sm" onClick={() => onModeChange(mode === "hd-low" ? "mjpeg" : "hd-low")}
            title={mode === "hd-low" ? "切换到兼容模式（无声音）" : "切换到低延迟模式"}
          >
            {mode === "hd-low" ? "兼容模式" : "低延迟模式"}
          </Button>
        ) : null}
        <div className="ml-auto flex items-center gap-1">
          {zoomControls}
          <Button variant="ghost" size="icon-sm" aria-label="重连" title="重新连接" onClick={() => setNonce((n) => n + 1)}><RefreshCw /></Button>
        </div>
      </div>

      {siblingStrip ? (
        <div className="border-t border-border px-2 py-1.5">
          {siblingStrip}
        </div>
      ) : null}
      <CardContent className="hidden" />
    </Card>
  );
}
