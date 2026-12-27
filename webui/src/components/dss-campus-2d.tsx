import { Cctv, Play } from "lucide-react";

import {
  FLOOR_LABELS,
  SEGMENTS,
  shortCamName,
  type FloorGroup,
} from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

interface DssCampus2DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
  compact?: boolean;
}

const FLOOR_KEYS = ["一楼", "二楼", "三楼", "四楼", "五楼"];

export function DssCampus2D({
  floorGroups,
  selectedSeg,
  selectedFloor,
  onSelectFloor,
  onOpenCamera,
  compact = false,
}: DssCampus2DProps) {
  const countFor = (segPrefix: string, f: number) =>
    floorGroups.get(`${segPrefix}${FLOOR_KEYS[f - 1]}`)?.cameras.length || 0;

  return (
    <div className={cn("grid gap-4", !compact && "lg:grid-cols-[minmax(0,5fr)_minmax(0,7fr)]")}>
      {/* Left: relative orientation map of playground + three connected teaching bars */}
      <div className="rounded-lg border border-border bg-card p-3">
        <div className="mb-2 flex items-center justify-between">
          <h3 className="text-sm font-semibold">楼栋方位示意</h3>
          <span className="text-xs text-muted-foreground">西侧连廊串联三段</span>
        </div>
        <svg viewBox="0 0 420 400" className="block w-full" role="img" aria-label="教学楼方位示意图">
          <rect x="0" y="0" width="420" height="400" rx="12" fill="#f3f6fa" />
          {/* Playground on west side */}
          <rect x="22" y="70" width="74" height="240" rx="34" fill="#e07a5f" opacity="0.28" />
          <rect x="34" y="84" width="50" height="212" rx="24" fill="#81b29a" opacity="0.45" />
          <text x="59" y="195" textAnchor="middle" fontSize="13" fill="#475569" transform="rotate(-90 59 195)">
            操场
          </text>

          {/* West connecting corridor spine */}
          <rect x="124" y="64" width="16" height="272" rx="6" fill="#cbd5e1" />
          <text x="116" y="205" textAnchor="end" fontSize="11" fill="#64748b" transform="rotate(-90 116 205)">
            西侧连廊
          </text>

          {SEGMENTS.map((seg, idx) => {
            // 三段 north (top), 二段 middle, 一段 south (bottom)
            const y = idx === 0 ? 268 : idx === 1 ? 158 : 48;
            const active = selectedSeg === seg.segIndex;
            const total = [1, 2, 3, 4, 5].reduce((acc, f) => acc + countFor(seg.prefix, f), 0);
            return (
              <g
                key={seg.prefix}
                onClick={() => onSelectFloor(seg.segIndex, selectedFloor || 1)}
                className="cursor-pointer"
              >
                {/* Courtyard garden patch behind/east of bars */}
                <rect x="178" y={y + 8} width="22" height="76" rx="4" fill="#dcfce7" />
                {/* Main bar */}
                <rect
                  x="142"
                  y={y}
                  width="252"
                  height="92"
                  rx="8"
                  fill={active ? seg.accent : "#ffffff"}
                  fillOpacity={active ? 0.14 : 1}
                  stroke={seg.accent}
                  strokeWidth={active ? 2.5 : 1.5}
                />
                {/* West & east stair cores (official stairRoutes: x≈-65.5 west core, x≈-40/-31 east core) */}
                <rect x="142" y={y} width="34" height="92" rx="8" fill={seg.accent} fillOpacity={active ? 0.9 : 0.16} />
                <text
                  x="159"
                  y={y + 50}
                  textAnchor="middle"
                  fontSize="10"
                  fill={active ? "#ffffff" : seg.accent}
                >
                  西梯
                </text>
                <rect x="356" y={y} width="38" height="92" rx="8" fill={seg.accent} fillOpacity={active ? 0.75 : 0.12} />
                <text
                  x="375"
                  y={y + 50}
                  textAnchor="middle"
                  fontSize="10"
                  fill={seg.accent}
                >
                  东梯
                </text>
                {/* North offices strip vs South classrooms strip */}
                <rect x="176" y={y + 5} width="180" height="20" rx="3" fill="#e2e8f0" />
                <text x="266" y={y + 19} textAnchor="middle" fontSize="10" fill="#64748b">
                  北排：办公室 / 班主任室
                </text>
                <rect x="176" y={y + 67} width="180" height="20" rx="3" fill={seg.accent} fillOpacity={0.14} />
                <text x="266" y={y + 81} textAnchor="middle" fontSize="10" fill={seg.accent}>
                  南排：01–05 教室（监控主区域）
                </text>
                <text x="266" y={y + 51} textAnchor="middle" fontSize="15" fontWeight="bold" fill={seg.accent}>
                  {seg.prefix} · {total} 路
                </text>
                {/* East direction arrow */}
                <text x="404" y={y + 50} fontSize="10" fill="#94a3b8">
                  东
                </text>
              </g>
            );
          })}
          <text x="210" y="386" textAnchor="middle" fontSize="11" fill="#64748b">
            上北下南：三段在北、二段居中、一段在南，由西端连廊串联
          </text>
        </svg>
      </div>

      {/* Right: 5-storey elevation picker */}
      <div className="rounded-lg border border-border bg-card p-3 sm:p-4">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-semibold">
            {selectedSeg !== null ? `${SEGMENTS[selectedSeg].prefix}立面选层` : "选择楼段与楼层"}
          </h3>
          {selectedSeg !== null ? (
            <button
              type="button"
              onClick={() => onSelectFloor(-1, -1)}
              className="text-xs text-muted-foreground underline-offset-4 hover:underline"
            >
              收起楼层
            </button>
          ) : null}
        </div>

        {selectedSeg === null ? (
          <div className="space-y-2.5">
            {SEGMENTS.map((seg) => (
              <button
                key={seg.prefix}
                type="button"
                onClick={() => onSelectFloor(seg.segIndex, 1)}
                className="flex w-full items-center justify-between rounded-lg border border-border p-3 text-left transition-colors hover:bg-muted/50"
              >
                <div>
                  <div className="text-sm font-semibold" style={{ color: seg.accent }}>
                    {seg.prefix}
                  </div>
                  <div className="text-xs text-muted-foreground">点击展开 1~5 楼楼层</div>
                </div>
                <div className="flex gap-1.5">
                  {[1, 2, 3, 4, 5].map((f) => (
                    <span
                      key={f}
                      onClick={(e) => {
                        e.stopPropagation();
                        onSelectFloor(seg.segIndex, f);
                      }}
                      className="rounded bg-muted px-2 py-1 text-xs font-medium text-foreground"
                    >
                      {f}F:{countFor(seg.prefix, f)}
                    </span>
                  ))}
                </div>
              </button>
            ))}
          </div>
        ) : (
          <div className="space-y-2">
            {[5, 4, 3, 2, 1].map((f) => {
              const seg = SEGMENTS[selectedSeg];
              const isFloorSel = selectedFloor === f;
              const count = countFor(seg.prefix, f);
              const list = floorGroups.get(`${seg.prefix}${FLOOR_LABELS[f - 1]}`)?.cameras || [];
              return (
                <div key={f} className="space-y-2">
                  <button
                    type="button"
                    onClick={() => onSelectFloor(selectedSeg, isFloorSel ? -1 : f)}
                    className={cn(
                      "flex w-full items-center justify-between rounded-md border px-3 py-2.5 text-left transition-colors",
                      isFloorSel ? "border-transparent text-white" : "border-border hover:bg-muted/50",
                    )}
                    style={isFloorSel ? { backgroundColor: seg.accent } : undefined}
                  >
                    <span className="text-sm font-semibold">
                      {seg.prefix} · {FLOOR_LABELS[f - 1]}（{f}F）
                    </span>
                    <span className={cn("text-xs", isFloorSel ? "text-white/85" : "text-muted-foreground")}>
                      {count} 路监控 {isFloorSel ? "▲" : "▼"}
                    </span>
                  </button>
                  {isFloorSel ? (
                    <div className="grid grid-cols-2 gap-2 pb-1 sm:grid-cols-3">
                      {list.length === 0 ? (
                        <div className="col-span-full py-3 text-center text-xs text-muted-foreground">
                          本层暂无可见监控通道
                        </div>
                      ) : (
                        list.map((cam) => (
                          <button
                            key={cam.id}
                            type="button"
                            onClick={() => onOpenCamera(cam.id)}
                            className="group flex flex-col items-start rounded-lg border border-border bg-background p-2.5 text-left transition-colors hover:border-foreground/40 active:bg-muted"
                          >
                            <div className="flex w-full items-center justify-between text-muted-foreground">
                              <Cctv className="size-4" />
                              <Play className="size-3" />
                            </div>
                            <span className="mt-1.5 text-sm font-semibold text-foreground">{shortCamName(cam)}</span>
                            <span className="font-mono text-[10px] text-muted-foreground">
                              {cam.id.split("$")[0]}
                            </span>
                          </button>
                        ))
                      )}
                    </div>
                  ) : null}
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}
