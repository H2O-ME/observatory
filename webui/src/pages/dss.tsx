import { useCallback, useEffect, useRef, useState } from "react";
import { Cctv, Maximize, Minimize, Minus, Play, Plus, RefreshCw, RotateCcw, Volume2, VolumeX, X } from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { useViewport } from "@/hooks/use-viewport";
import { cn } from "@/lib/utils";

interface DssCamera {
  id: string;
  org: string;
  name?: string;
}

interface DssStatus {
  configured: boolean;
  session_cached: boolean;
}

type Quality = "low" | "mid" | "hd";
type Mode = "hd-low" | "mjpeg";

const PRESETS: Array<{ key: Quality; label: string }> = [
  { key: "low", label: "省流" },
  { key: "mid", label: "标清" },
  { key: "hd", label: "高清" },
];

function supportsMse(): boolean {
  try {
    return typeof MediaSource !== "undefined" && typeof MediaSource.isTypeSupported === "function";
  } catch {
    return false;
  }
}

function shortName(cam: DssCamera): string {
  if (cam.name) return cam.name;
  const head = cam.id.split("$")[0] || cam.id;
  return head.length > 3 ? `${head.slice(0, -4)}-${head.slice(-4)}` : head;
}

export function DssPage() {
  const viewport = useViewport();
  const [status, setStatus] = useState<DssStatus | null>(null);
  const [cameras, setCameras] = useState<DssCamera[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [activeId, setActiveId] = useState<string | null>(null);
  const [quality, setQuality] = useState<Quality>("mid");
  const [mode, setMode] = useState<Mode>(() => (supportsMse() ? "hd-low" : "mjpeg"));

  useEffect(() => {
    if (viewport === "watch") setMode("mjpeg");
  }, [viewport]);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const sr = await fetch("/api/v1/dss/status", { credentials: "include" });
      if (sr.ok) setStatus((await sr.json()).data as DssStatus);
      const cr = await fetch("/api/v1/dss/cameras", { credentials: "include" });
      if (!cr.ok) {
        const body = await cr.json().catch(() => ({}));
        throw new Error(body?.message || `通道列表获取失败（${cr.status}）`);
      }
      const list = ((await cr.json()).data as { cameras: DssCamera[] }).cameras || [];
      setCameras(list);
    } catch (e) {
      setError(e instanceof Error ? e.message : "加载失败");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const activeCam = cameras.find((c) => c.id === activeId) || null;

  if (activeCam) {
    return (
      <StreamViewer
        cam={activeCam}
        quality={quality}
        onQualityChange={setQuality}
        mode={mode}
        onModeChange={setMode}
        onClose={() => setActiveId(null)}
      />
    );
  }

  return (
    <div>
      <PageHeader
        eyebrow="LIVE VIDEO"
        title="视频监控"
        description="点击设备卡片按需查看监控，支持全屏、缩放和声音输出。"
        actions={
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
            <RefreshCw className={cn("size-4", loading && "animate-spin")} />
            刷新列表
          </Button>
        }
        meta={status ? (status.session_cached ? "DSS 登录态已缓存保活" : "DSS 首次访问自动登录") : undefined}
      />

      <div className="mt-4">
        {loading ? <LoadingBlock label="正在读取监控通道…" /> : null}
        {error ? <ErrorBlock message={error} onRetry={() => void load()} /> : null}
        {!loading && !error && cameras.length === 0 ? <EmptyBlock title="当前账号没有可见监控通道" /> : null}

        {!loading && !error && cameras.length > 0 ? (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
            {cameras.map((cam) => (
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
                <div className="mt-3 flex items-center justify-between">
                  <span className="text-sm font-semibold">教室 {shortName(cam)}</span>
                  <span className="text-xs text-muted-foreground">{cam.org || "监控"}</span>
                </div>
              </button>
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
}: {
  cam: DssCamera;
  quality: Quality;
  onQualityChange: (q: Quality) => void;
  mode: Mode;
  onModeChange: (m: Mode) => void;
  onClose: () => void;
}) {
  const [muted, setMuted] = useState(true);
  const [scale, setScale] = useState(1);
  const [tx, setTx] = useState(0);
  const [ty, setTy] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [nonce, setNonce] = useState(0);
  const [fs, setFs] = useState(false);
  const [fallbackFs, setFallbackFs] = useState(false);

  const wrapRef = useRef<HTMLDivElement | null>(null);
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
    const el = wrapRef.current;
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
    let sb: SourceBuffer | null = null;
    const pending: Uint8Array[] = [];
    let retryTimer: number | undefined;
    let pingTimer: number | undefined;

    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const wsUrl = `${proto}//${window.location.host}/api/v1/dss/ws/${encodeURIComponent(cam.id)}?q=${quality}`;

    const connect = () => {
      if (closed) return;
      setError(null);
      ms = new MediaSource();
      video.srcObject = null;
      video.src = URL.createObjectURL(ms);
      video.muted = muted;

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
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data);
            if (msg.type === "init" && ms && ms.readyState === "open" && !sb) {
              const mime = msg.mime || 'video/mp4; codecs="avc1.42E01E,mp4a.40.2"';
              if (!MediaSource.isTypeSupported(mime)) {
                onModeChange("mjpeg");
                return;
              }
              sb = ms.addSourceBuffer(mime);
              sb.addEventListener("updateend", flush);
            }
          } catch {
            /* ignore */
          }
          return;
        }
        const chunk = new Uint8Array(ev.data as ArrayBuffer);
        if (!sb) {
          pending.push(chunk);
          if (pending.length > 200) pending.shift();
        } else {
          pending.push(chunk);
          flush();
        }
      };

      ws.onerror = () => {
        setError("视频连接异常，正在自动重连…");
      };

      ws.onclose = () => {
        if (pingTimer) window.clearInterval(pingTimer);
        if (!closed) {
          setError("连接断开，正在自动重连…");
          retryTimer = window.setTimeout(connect, 1500);
        }
      };
    };

    const flush = () => {
      if (!sb || !ms || ms.readyState !== "open" || sb.updating) return;
      while (pending.length > 0) {
        const next = pending.shift();
        if (!next) break;
        try {
          sb.appendBuffer(next as BufferSource);
          break;
        } catch {
          // QuotaExceeded: drop old buffer and keep only latest window.
          try {
            if (sb.buffered.length > 0) {
              sb.remove(0, sb.buffered.end(0) - 2);
            }
          } catch {
            return;
          }
          break;
        }
      }
      // Anti-lag: if playback falls > 1.5s behind live edge, catch up immediately.
      try {
        if (video && video.buffered.length > 0) {
          const end = video.buffered.end(video.buffered.length - 1);
          if (end - video.currentTime > 1.5) {
            video.currentTime = Math.max(0, end - 0.3);
          }
        }
        if (video && video.paused) {
          void video.play().catch(() => {});
        }
      } catch {
        /* ignore */
      }
    };

    connect();

    return () => {
      closed = true;
      if (retryTimer) window.clearTimeout(retryTimer);
      if (pingTimer) window.clearInterval(pingTimer);
      if (ws) {
        try {
          ws.close();
        } catch {
          /* ignore */
        }
      }
      if (video) {
        video.pause();
        try {
          video.removeAttribute("src");
          video.load();
        } catch {
          /* ignore */
        }
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cam.id, quality, mode, nonce, onModeChange]);

  // Sync mute state onto video element.
  useEffect(() => {
    if (videoRef.current) videoRef.current.muted = muted;
  }, [muted, mode]);

  // Mode 2: MJPEG stream (<img>) for watch / fallback.
  const mjpegSrc =
    mode === "mjpeg" ? `/api/v1/dss/stream/${encodeURIComponent(cam.id)}?q=${quality}&r=${nonce}` : undefined;

  const isOverlay = fs || fallbackFs;

  return (
    <div className={cn(isOverlay && "fixed inset-0 z-50 flex flex-col bg-black p-2 sm:p-4")}>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <Button variant="outline" size="sm" onClick={onClose}>
          <X className="size-4" />
          返回列表
        </Button>
        <span className={cn("text-sm font-semibold", isOverlay && "text-white")}>教室 {shortName(cam)}</span>
      </div>

      <div className="mb-3 flex flex-wrap items-center gap-2">
        {PRESETS.map((p) => (
          <Button
            key={p.key}
            size="sm"
            variant={p.key === quality ? "default" : "outline"}
            onClick={() => onQualityChange(p.key)}
          >
            {p.label}
          </Button>
        ))}
        {supportsMse() ? (
          <Button
            size="sm"
            variant="secondary"
            onClick={() => onModeChange(mode === "hd-low" ? "mjpeg" : "hd-low")}
            title="低延迟模式流量更省且支持声音；兼容模式适配手表"
          >
            {mode === "hd-low" ? "切兼容模式" : "切低延迟模式"}
          </Button>
        ) : null}

        <div className="ml-auto flex items-center gap-1">
          {mode === "hd-low" ? (
            <Button variant="outline" size="sm" onClick={() => setMuted((m) => !m)}>
              {muted ? <VolumeX className="size-4" /> : <Volume2 className="size-4" />}
              <span className="ml-1">{muted ? "开声音" : "静音"}</span>
            </Button>
          ) : null}
          <Button variant="outline" size="icon-sm" aria-label="缩小" onClick={() => apply(scale / 1.5, tx / 1.5, ty / 1.5)}>
            <Minus className="size-4" />
          </Button>
          <span className={cn("min-w-12 text-center text-xs tabular-nums", isOverlay && "text-white")}>{scale.toFixed(1)}x</span>
          <Button variant="outline" size="icon-sm" aria-label="放大" onClick={() => apply(scale * 1.5, tx, ty)}>
            <Plus className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="复位" onClick={() => apply(1, 0, 0)}>
            <RotateCcw className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="全屏" onClick={() => void toggleFullscreen()}>
            {isOverlay ? <Minimize className="size-4" /> : <Maximize className="size-4" />}
          </Button>
          <Button
            variant="outline"
            size="icon-sm"
            aria-label="重连"
            onClick={() => {
              setError(null);
              setNonce((n) => n + 1);
            }}
          >
            <RefreshCw className="size-4" />
          </Button>
        </div>
      </div>

      <div
        ref={wrapRef}
        className={cn("relative flex w-full items-center justify-center overflow-hidden rounded-lg border border-border bg-black select-none", isOverlay ? "min-h-0 flex-1" : "aspect-video")}
        style={{ touchAction: "none" }}
      >
        {mode === "hd-low" ? (
          <video
            ref={videoRef}
            playsInline
            autoPlay
            muted={muted}
            controls={false}
            onClick={() => {
              if (videoRef.current && videoRef.current.paused) {
                void videoRef.current.play().catch(() => {});
              }
            }}
            className="block max-h-full max-w-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        ) : (
          <img
            ref={imgRef}
            src={mjpegSrc}
            alt={`监控 ${shortName(cam)}`}
            draggable={false}
            onError={() => setError("画面连接中断，点右上角重连")}
            className="block max-h-full max-w-full object-contain"
            style={{ transform: `translate(${tx}px, ${ty}px) scale(${scale})`, transformOrigin: "center center" }}
          />
        )}
        {error && !isOverlay ? (
          <div className="pointer-events-none absolute left-3 top-3 rounded bg-black/80 px-3 py-1.5 text-xs text-white">{error}</div>
        ) : null}
      </div>

      {mode === "hd-low" && muted ? (
        <div className="mt-2">
          <Button size="sm" variant="default" onClick={() => setMuted(false)}>
            <Volume2 className="size-4" />
            开启现场声音
          </Button>
        </div>
      ) : null}

      <p className={cn("mt-2 text-xs text-muted-foreground", isOverlay && "hidden")}>
        {mode === "hd-low"
          ? "低延迟模式（H.264 + AAC，省流量且支持声音）：双指捏合或按钮缩放、双击 1x/2x 放大、单指平移，支持全屏。"
          : "兼容模式（MJPEG，适配手表）：不带声音，流量较高；双指捏合/按钮缩放、双击放大。离开页面或返回列表即停止取流。"}
      </p>
    </div>
  );
}
