import { Cctv, Play } from "lucide-react";

import { Button } from "@/components/ui/button";
import { FLOOR_LABELS, SEGMENTS, roomBayFromName, shortCamName, type FloorGroup } from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

interface DssCampus2DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
  /** Multi-select recording mode: room cells show checkbox state instead of Play. */
  selectedCams?: Set<string>;
  onToggleCamera?: (camId: string) => void;
  /** Cids currently recording/scheduled, marked with a red dot. */
  busyCams?: Set<string>;
}

const BAYS = [5, 4, 3, 2, 1]; // West to east

/** Only the three buildings are interactive. Keep the site drawing out of the tab order. */
function SiteMap() {
  return (
    <svg viewBox="0 0 320 324" preserveAspectRatio="none" aria-hidden="true" className="absolute inset-0 size-full">
      <defs>
        <pattern id="site-grid" width="16" height="16" patternUnits="userSpaceOnUse">
          <path d="M16 0H0V16" fill="none" stroke="currentColor" strokeOpacity=".09" />
        </pattern>
      </defs>
      <rect width="320" height="324" fill="url(#site-grid)" />
      <g fill="none" stroke="currentColor" strokeOpacity=".14" strokeWidth="12">
        <path d="M96 54V270 M96 54H135 M96 162H135 M96 270H135" />
        <path d="M80 14V310 M80 108H304 M80 216H304" strokeWidth="4" />
      </g>
      <rect x="10" y="70" width="58" height="184" rx="29" fill="#c87b60" fillOpacity=".72" />
      {[0, 3, 6].map((d) => <rect key={d} x={13 + d} y={73 + d} width={52 - 2*d} height={178 - 2*d} rx={26 - d} fill="none" stroke="white" strokeOpacity=".6" strokeWidth=".8" />)}
      <rect x="21" y="81" width="36" height="162" rx="18" fill="#6da38a" />
      <path d="M24 108H54V216H24Z M24 162H54 M30 108V121H48V108 M30 216V203H48V216" stroke="white" strokeOpacity=".8" fill="none" />
      <circle cx="39" cy="162" r="9" stroke="white" fill="none" strokeOpacity=".8" />
      {[108, 216].map((y) => (
        <g key={y} fill="#6da38a" fillOpacity=".55">
          {BAYS.map((i) => <circle key={i} cx={98 + i*36} cy={y - 10} r="5" />)}
          {BAYS.map((i) => <circle key={i} cx={105 + i*36} cy={y + 10} r="4" />)}
        </g>
      ))}
    </svg>
  );
}

function Desks() {
  return (
    <svg viewBox="0 0 84 58" className="hidden w-full max-w-24 opacity-40 sm:block" fill="currentColor" aria-hidden="true">
      <rect x="24" y="2" width="36" height="4" rx="1" />
      {[13, 28, 43].map((y) => BAYS.map((b) => (
        <g key={`${y}-${b}`} transform={`translate(${b * 15 - 9} ${y})`}>
          <rect width="11" height="6" rx="1" />
          <rect x="2" y="7" width="7" height="2" rx="1" />
        </g>
      )))}
    </svg>
  );
}

export function DssCampus2D({ floorGroups, selectedSeg, selectedFloor, onSelectFloor, onOpenCamera, selectedCams, onToggleCamera, busyCams }: DssCampus2DProps) {
  const pickMode = Boolean(selectedCams && onToggleCamera);
  const pickCamera = (id: string) => {
    if (pickMode && onToggleCamera) onToggleCamera(id);
    else onOpenCamera(id);
  };
  const groupAt = (s: number, f: number) => floorGroups.get(SEGMENTS[s].prefix + FLOOR_LABELS[f - 1]);
  const firstFloor = (s: number) => FLOOR_LABELS.findIndex((_, i) => groupAt(s, i + 1)) + 1;
  const segIndex = selectedSeg ?? Math.max(0, SEGMENTS.findIndex((seg) => firstFloor(seg.segIndex)));
  const seg = SEGMENTS[segIndex];
  const floor = selectedFloor ?? (firstFloor(segIndex) || 1);
  const cams = groupAt(segIndex, floor)?.cameras ?? [];
  const rooms = new Map<number, (typeof cams)[number]>();
  const others = cams.filter((cam) => {
    const bay = roomBayFromName(cam);
    if (bay === null || rooms.has(bay)) return true;
    rooms.set(bay, cam);
    return false;
  });

  return (
    <div className="grid min-w-0 gap-4 lg:grid-cols-[minmax(240px,1fr)_minmax(0,2fr)]">
      <section className="min-w-0 rounded-lg border border-border bg-card p-2 lg:p-4">
        <div className="mb-3 hidden items-center justify-between lg:flex">
          <h2 className="text-sm font-semibold">教学楼方位</h2>
          <span className="text-xs text-muted-foreground">西侧连廊 · 北 ↑</span>
        </div>
        <div className="relative grid grid-cols-3 gap-1 lg:h-[324px] lg:grid-cols-1 lg:grid-rows-3 lg:gap-0 lg:rounded-md lg:bg-muted/60">
          <div className="absolute inset-0 hidden lg:block">
            <SiteMap />
            <span className="absolute bottom-7 left-[12%] text-xs text-muted-foreground" style={{ transform: "translateX(-50%)" }}>操场</span>
          </div>
          {SEGMENTS.map((s) => {
            const index = s.segIndex;
            const active = segIndex === index;
            const total = FLOOR_LABELS.reduce((n, _, i) => n + (groupAt(index, i + 1)?.cameras.length ?? 0), 0);
            return (
              <button
                key={s.prefix}
                type="button"
                aria-pressed={active}
                onClick={() => onSelectFloor(index, groupAt(index, floor) ? floor : firstFloor(index) || floor)}
                className={cn(
                  "relative flex min-w-0 flex-col items-center justify-center rounded-md border py-1.5 transition-colors lg:ml-[35%] lg:mr-[5%] lg:h-16 lg:self-center lg:bg-background",
                  index === 0 ? "lg:row-start-3" : index === 1 ? "lg:row-start-2" : "lg:row-start-1",
                  active ? "border-transparent text-white shadow-sm" : "border-border hover:border-foreground/50",
                )}
                style={active ? { backgroundColor: s.accent } : undefined}
              >
                <span className="flex items-center gap-1.5 text-sm font-semibold">
                  <span className="size-2 rounded-sm" style={{ backgroundColor: active ? 'white' : s.accent }} />{s.prefix}
                  <span className={cn("hidden text-xs font-normal sm:inline", !active && "text-muted-foreground")}>{total} 路</span>
                </span>
                <span className="mt-1.5 hidden w-4/5 grid-cols-5 gap-1 lg:grid" aria-hidden="true">
                  {BAYS.map((b) => <span key={b} className="h-2 rounded-[1px] bg-current opacity-25" />)}
                </span>
              </button>
            );
          })}
        </div>
      </section>

      <section className="min-w-0 rounded-lg border border-border bg-card p-2.5 sm:p-4">
        <div className="mb-3 flex items-center justify-between gap-2">
          <h2 className="flex items-center gap-2 text-sm font-semibold" aria-live="polite">
            <span className="h-3.5 w-1 rounded-sm" style={{ backgroundColor: seg.accent }} />
            {seg.prefix} · {FLOOR_LABELS[floor - 1]}
          </h2>
          <span className="text-xs text-muted-foreground">本层 {cams.length} 路</span>
        </div>
        <div className="grid grid-cols-5 gap-1.5 sm:gap-2">
          {FLOOR_LABELS.map((label, i) => {
            const count = groupAt(segIndex, i + 1)?.cameras.length ?? 0;
            return (
              <Button
                key={label} variant={floor === i + 1 ? "default" : "outline"} size="sm"
                aria-pressed={floor === i + 1} aria-label={`${label}，${count} 路`}
                onClick={() => onSelectFloor(segIndex, i + 1)}
              >
                {i + 1}F <span className="hidden font-normal opacity-75 sm:inline">{count} 路</span>
              </Button>
            );
          })}
        </div>
        <div className="mt-4 overflow-hidden rounded border-2 border-foreground/40 bg-muted/60">
          <div className="grid grid-cols-[1fr_3fr_1fr] divide-x-2 divide-foreground/30 border-b-2 border-foreground/30 text-center text-[11px] text-muted-foreground sm:text-xs">
            {["西梯", "北排办公室", "东梯"].map((label, i) => (
              <div key={label} className="flex items-center justify-center gap-1.5 py-3">
                {i !== 1 && <svg viewBox="0 0 22 16" className="hidden w-5 sm:block" stroke="currentColor" fill="none" aria-hidden="true"><path d="M1 1H21V15H1Z M5 1V15 M9 1V15 M13 1V15 M17 1V15" /></svg>}
                {label}
              </div>
            ))}
          </div>
          <div className="flex items-center justify-between gap-2 bg-background px-2 py-3 text-[11px] text-muted-foreground sm:px-4">
            西<span className="flex-1 border-t border-dashed border-border" />走廊<span className="flex-1 border-t border-dashed border-border" />东
          </div>
          <div className="grid grid-cols-5 divide-x-2 divide-foreground/30 border-t-2 border-foreground/40">
            {BAYS.map((b) => {
              const room = rooms.get(b);
              const number = `${floor}0${b}`;
              const picked = Boolean(room && selectedCams?.has(room.id));
              const busy = Boolean(room && busyCams?.has(room.id));
              return (
                <button
                  key={b} type="button" disabled={!room}
                  onClick={() => room && pickCamera(room.id)}
                  aria-pressed={pickMode ? picked : undefined}
                  aria-label={room ? (pickMode ? `${picked ? "取消选择" : "选择"}录制 ${shortCamName(room)}` : `播放 ${shortCamName(room)}`) : `${number} 无机位`}
                  className={cn(
                    "group relative flex min-w-0 flex-col items-center justify-center gap-2 bg-card px-0.5 py-4 transition-colors hover:bg-accent disabled:bg-muted disabled:text-muted-foreground sm:px-2",
                    picked && "bg-primary/15 hover:bg-primary/20",
                  )}
                >
                  <svg viewBox="0 0 16 16" aria-hidden="true" className="absolute -top-0.5 left-1 size-3 text-muted-foreground sm:left-2 sm:size-4" fill="none" stroke="currentColor">
                    <path d="M0 1H16" stroke="var(--c-bg)" strokeWidth="2" /><path d="M1 1V15A14 14 0 0 0 15 1" />
                  </svg>
                  {busy ? <span className="absolute right-1 top-1 size-2 rounded-full sm:right-2 sm:top-2" style={{ backgroundColor: "#ef4444" }} aria-label="录制中" /> : null}
                  <span className="text-sm font-semibold tabular-nums sm:text-lg">{number}</span>
                  <Desks />
                  {room ? (
                    pickMode ? (
                      <span
                        className={cn(
                          "inline-flex items-center justify-center gap-1 rounded px-2 py-1 text-xs",
                          picked ? "bg-primary text-primary-foreground" : "border border-border text-muted-foreground group-hover:shadow-sm",
                        )}
                      >
                        {picked ? "已选" : "选择录制"}
                      </span>
                    ) : (
                      <span className="inline-flex items-center justify-center gap-1 rounded px-2 py-1 text-xs text-white group-hover:shadow-sm" style={{ backgroundColor: seg.accent }}>
                        <Play className="size-3 fill-current" /><span className="hidden sm:inline">播放</span>
                      </span>
                    )
                  ) : <span className="py-1 text-[10px] sm:text-xs">无机位</span>}
                  <span className="absolute inset-x-[20%] bottom-0 border-b-2 border-muted-foreground/50" />
                </button>
              );
            })}
          </div>
        </div>
        {cams.length === 0 ? <p className="mt-3 text-sm text-muted-foreground">本层暂无可见通道，请切换楼层。</p> : null}
        {others.length > 0 ? (
          <div className="mt-3 flex flex-wrap items-center gap-2">
            <span className="text-xs text-muted-foreground">其他机位</span>
            {others.map((cam) => {
              const picked = Boolean(selectedCams?.has(cam.id));
              const busy = Boolean(busyCams?.has(cam.id));
              return (
                <Button
                  key={cam.id} size="sm" variant={picked ? "default" : "outline"}
                  aria-pressed={pickMode ? picked : undefined}
                  onClick={() => pickCamera(cam.id)}
                >
                  <Cctv data-icon="inline-start" />{shortCamName(cam)}
                  {busy ? <span className="size-1.5 rounded-full" style={{ backgroundColor: "#ef4444" }} aria-label="录制中" /> : null}
                  {pickMode ? (picked ? "·已选" : "") : null}
                </Button>
              );
            })}
          </div>
        ) : null}
      </section>
    </div>
  );
}
