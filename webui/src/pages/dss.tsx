import { useCallback, useEffect, useRef, useState } from "react";
import { Cctv, Maximize2, Minus, Play, Plus, RefreshCw, RotateCcw, X } from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

interface DssCamera {
  id: string;
  org: string;
}

interface DssStatus {
  configured: boolean;
  fps: number;
  width: number;
}

const PRESETS = [
  { key: "save", label: "省流（手表推荐）", fps: 2, width: 480 },
  { key: "std", label: "标清", fps: 3, width: 640 },
  { key: "hd", label: "清晰", fps: 4, width: 960 },
] as const;

function shortName(cam: DssCamera): string {
  const head = cam.id.split("$")[0] || cam.id;
  return head.length > 3 ? `${head.slice(0, -4)}-${head.slice(-4)}` : head;
}

/**
 * Live Dahua DSS viewer.
 *
 * Never autoplays: the landing view is only camera cards. Tapping a card opens
 * its MJPEG stream (<img>, supported natively by the Chromium 81 watch browser).
 * Zoom works with pinch-to-zoom, single-finger pan while zoomed, double-tap and
 * the +/- buttons; all gestures work with touch and mouse/pointer taps.
 */
export function DssPage() {
  const [status, setStatus] = useState<DssStatus | null>(null);
  const [cameras, setCameras] = useState<DssCamera[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [activeId, setActiveId] = useState<string | null>(null);
  const [presetKey, setPresetKey] = useState<(typeof PRESETS)[number]["key"]>("save");

  const preset = PRESETS.find((p) => p.key === presetKey) || PRESETS[0];

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const sr = await fetch("/api/v1/dss/status", { credentials: "include" });
      if (!sr.ok) throw new Error(`状态请求失败（${sr.status}）`);
      const st = (await sr.json()).data as DssStatus;
      setStatus(st);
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
        preset={preset}
        onPresetChange={setPresetKey}
        onClose={() => setActiveId(null)}
      />
    );
  }

  return (
    <div>
      <PageHeader
        eyebrow="LIVE VIDEO"
        title="视频监控"
        description="点击设备卡片按需查看对应画面，不在首页同时拉取所有监控。"
        actions={
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
            <RefreshCw className={cn("size-4", loading && "animate-spin")} />
            刷新列表
          </Button>
        }
        meta={status ? (status.configured ? "DSS 通道已连接" : "DSS 尚未配置") : undefined}
      />

      <div className="mt-4">
        {loading ? <LoadingBlock label="正在读取监控通道…" /> : null}
        {error ? (
          <ErrorBlock message={error} onRetry={() => void load()} />
        ) : null}
        {!loading && !error && cameras.length === 0 ? (
          <EmptyBlock title="当前账号没有可见监控通道" />
        ) : null}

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
                  <span className="text-sm font-semibold">教室通道 {shortName(cam)}</span>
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
  preset,
  onPresetChange,
  onClose,
}: {
  cam: DssCamera;
  preset: (typeof PRESETS)[number];
  onPresetChange: (key: (typeof PRESETS)[number]["key"]) => void;
  onClose: () => void;
}) {
  const [scale, setScale] = useState(1);
  const [tx, setTx] = useState(0);
  const [ty, setTy] = useState(0);
  const [streamError, setStreamError] = useState(false);
  const [nonce, setNonce] = useState(0);

  const stageRef = useRef<HTMLDivElement | null>(null);
  const viewRef = useRef({ scale: 1, tx: 0, ty: 0 });
  const pinchRef = useRef<{ dist: number; scale: number; tx: number; ty: number; cx: number; cy: number } | null>(null);
  const panRef = useRef<{ x: number; y: number; tx: number; ty: number } | null>(null);
  const lastTapRef = useRef(0);

  const apply = useCallback((nextScale: number, nextTx: number, nextTy: number) => {
    const s = Math.max(1, Math.min(5, nextScale));
    const maxX = ((s - 1) * 300);
    const maxY = ((s - 1) * 300);
    const nx = s === 1 ? 0 : Math.max(-maxX, Math.min(maxX, nextTx));
    const ny = s === 1 ? 0 : Math.max(-maxY, Math.min(maxY, nextTy));
    viewRef.current = { scale: s, tx: nx, ty: ny };
    setScale(s);
    setTx(nx);
    setTy(ny);
  }, []);

  useEffect(() => {
    apply(1, 0, 0);
    setStreamError(false);
  }, [cam.id, preset.key, nonce, apply]);

  // Non-passive touch handlers for reliable pinch-zoom on Chromium 81 WebViews.
  useEffect(() => {
    const el = stageRef.current;
    if (!el) return;

    const onTouchStart = (e: TouchEvent) => {
      if (e.touches.length === 2) {
        const a = e.touches[0];
        const b = e.touches[1];
        const cur = viewRef.current;
        pinchRef.current = {
          dist: Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1,
          scale: cur.scale,
          tx: cur.tx,
          ty: cur.ty,
          cx: (a.clientX + b.clientX) / 2,
          cy: (a.clientY + b.clientY) / 2,
        };
        panRef.current = null;
      } else if (e.touches.length === 1) {
        const t = e.touches[0];
        panRef.current = { x: t.clientX, y: t.clientY, tx: viewRef.current.tx, ty: viewRef.current.ty };
        const now = performance.now();
        if (now - lastTapRef.current < 300) {
          const cur = viewRef.current;
          apply(cur.scale > 1 ? 1 : 2, 0, 0);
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
        const p = pinchRef.current;
        const nextScale = p.scale * (dist / p.dist);
        apply(nextScale, p.tx, p.ty);
      } else if (e.touches.length === 1 && panRef.current && viewRef.current.scale > 1) {
        e.preventDefault();
        const t = e.touches[0];
        const p = panRef.current;
        apply(viewRef.current.scale, p.tx + (t.clientX - p.x), p.ty + (t.clientY - p.y));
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

  const src = `/api/v1/dss/stream/${encodeURIComponent(cam.id)}?fps=${preset.fps}&width=${preset.width}&r=${nonce}`;

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Button variant="outline" size="sm" onClick={onClose}>
          <X className="size-4" />
          返回列表
        </Button>
        <span className="text-sm font-semibold">教室通道 {shortName(cam)}</span>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        {PRESETS.map((p) => (
          <Button
            key={p.key}
            size="sm"
            variant={p.key === preset.key ? "default" : "outline"}
            onClick={() => onPresetChange(p.key)}
          >
            {p.label}
          </Button>
        ))}
        <div className="ml-auto flex items-center gap-1">
          <Button variant="outline" size="icon-sm" aria-label="缩小" onClick={() => apply(scale / 1.5, tx / 1.5, ty / 1.5)}>
            <Minus className="size-4" />
          </Button>
          <span className="min-w-12 text-center text-xs tabular-nums">{scale.toFixed(1)}x</span>
          <Button variant="outline" size="icon-sm" aria-label="放大" onClick={() => apply(scale * 1.5, tx, ty)}>
            <Plus className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="复位缩放" onClick={() => apply(1, 0, 0)}>
            <RotateCcw className="size-4" />
          </Button>
          <Button
            variant="outline"
            size="icon-sm"
            aria-label="重连画面"
            onClick={() => {
              setStreamError(false);
              setNonce((n) => n + 1);
            }}
          >
            <RefreshCw className="size-4" />
          </Button>
        </div>
      </div>

      <div
        ref={stageRef}
        className="relative flex aspect-video w-full items-center justify-center overflow-hidden rounded-lg border border-border bg-black select-none"
        style={{ touchAction: "none" }}
      >
        {streamError ? (
          <div className="flex flex-col items-center gap-3 p-4 text-center text-sm text-muted-foreground">
            <Maximize2 className="size-6" />
            <span>画面连接中断或超时</span>
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                setStreamError(false);
                setNonce((n) => n + 1);
              }}
            >
              重新连接
            </Button>
          </div>
        ) : (
          <img
            src={src}
            alt={`监控 ${shortName(cam)}`}
            draggable={false}
            onError={() => setStreamError(true)}
            className="block max-h-full max-w-full object-contain"
            style={{
              transform: `translate(${tx}px, ${ty}px) scale(${scale})`,
              transformOrigin: "center center",
            }}
          />
        )}
      </div>

      <p className="text-xs text-muted-foreground">
        手势提示：双指捏合放大/缩小 · 放大后单指拖动平移 · 双击切换 1x / 2x。关闭本页或返回列表即断开取流。
      </p>
    </div>
  );
}
