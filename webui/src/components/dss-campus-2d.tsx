import { Cctv, Play } from "lucide-react";

import {
  FLOOR_LABELS,
  SEGMENTS,
  roomBayFromName,
  shortCamName,
  type DssCamLike,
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

/** Room-numbered bays drawn from west (left, 05) to east (right, 01). */
const BAY_ORDER_LEFT_TO_RIGHT = [5, 4, 3, 2, 1];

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
      {/* Left: orientation map of playground + three connected teaching bars */}
      <div className="rounded-lg border border-border bg-card p-3">
        <div className="mb-2 flex items-center justify-between">
          <h3 className="text-sm font-semibold">楼栋方位示意</h3>
          <span className="text-xs text-muted-foreground">西侧连廊串联三段</span>
        </div>
        <svg viewBox="0 0 420 400" className="block w-full" role="img" aria-label="教学楼方位示意图">
          <rect x="0" y="0" width="420" height="400" rx="12" fill="#f3f6fa" />
          <rect x="22" y="70" width="74" height="240" rx="34" fill="#e07a5f" opacity="0.28" />
          <rect x="34" y="84" width="50" height="212" rx="24" fill="#81b29a" opacity="0.45" />
          <text x="59" y="195" textAnchor="middle" fontSize="13" fill="#475569" transform="rotate(-90 59 195)">
            操场
          </text>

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
                <rect
                  x="142"
                  y={y}
                  width="252"
                  height="92"
                  rx="8"
                  fill={active ? seg.accent : "#ffffff"}
                  fillOpacity={active ? 0.1 : 1}
                  stroke={seg.accent}
                  strokeWidth={active ? 2.5 : 1.5}
                />
                {/* West stair core */}
                <rect x="142" y={y} width="30" height="92" rx="6" fill={seg.accent} fillOpacity={active ? 0.85 : 0.14} />
                <text x="157" y={y + 48} textAnchor="middle" fontSize="10" fill={active ? "#ffffff" : seg.accent}>
                  西梯
                </text>
                {/* East stair core */}
                <rect x="362" y={y} width="32" height="92" rx="6" fill={seg.accent} fillOpacity={active ? 0.85 : 0.14} />
                <text x="378" y={y + 48} textAnchor="middle" fontSize="10" fill={active ? "#ffffff" : seg.accent}>
                  东梯
                </text>
                {/* North offices strip */}
                <rect x="174" y={y + 4} width="186" height="22" rx="3" fill="#e2e8f0" />
                <text x="267" y={y + 19} textAnchor="middle" fontSize="10" fill="#64748b">
                  北排：办公室 / 班主任室
                </text>
                {/* Corridor */}
                <text x="267" y={y + 42} textAnchor="middle" fontSize="10" fill="#64748b">
                  走廊
                </text>
                {/* 5 south classrooms: left->right = 05..01 (room 01 at east end) */}
                {BAY_ORDER_LEFT_TO_RIGHT.map((bay, bi) => {
                  const bx = 175 + bi * 37;
                  return (
                    <g key={bay}>
                      <rect
                        x={bx}
                        y={y + 56}
                        width="34"
                        height="30"
                        rx="3"
                        fill={seg.accent}
                        fillOpacity={active ? 0.22 : 0.12}
                        stroke={seg.accent}
                        strokeOpacity="0.4"
                      />
                      <text x={bx + 17} y={y + 75} textAnchor="middle" fontSize="11" fontWeight="bold" fill={seg.accent}>
                        0{bay}
                      </text>
                    </g>
                  );
                })}
                <text x="267" y={y + 102} textAnchor="middle" fontSize="10" fontWeight="bold" fill={seg.accent}>
                  {seg.prefix} · {total} 路（东端为 01、西端为 05）
                </text>
              </g>
            );
          })}
          <text x="210" y="386" textAnchor="middle" fontSize="11" fill="#64748b">
            上北下南：三段在北、二段居中、一段在南 · 左侧为西、右侧为东
          </text>
        </svg>
      </div>

      {/* Right: 5-storey elevation + spatial floor plan */}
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
                className="flex w-full flex-wrap items-center justify-between gap-2 rounded-lg border border-border p-3 text-left transition-colors hover:bg-muted/50"
              >
                <div>
                  <div className="text-sm font-semibold" style={{ color: seg.accent }}>
                    {seg.prefix}
                  </div>
                  <div className="text-xs text-muted-foreground">点击展开 1~5 楼楼层平面</div>
                </div>
                <div className="flex flex-wrap gap-1.5">
                  {[1, 2, 3, 4, 5].map((f) => (
                    <span
                      key={f}
                      onClick={(e) => {
                        e.stopPropagation();
                        onSelectFloor(seg.segIndex, f);
                      }}
                      className="rounded bg-muted px-2 py-1 text-xs font-medium text-foreground hover:bg-primary hover:text-primary-foreground"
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
                    <FloorPlanRooms
                      accent={seg.accent}
                      floor={f}
                      cams={list}
                      onOpenCamera={onOpenCamera}
                    />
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

function FloorPlanRooms({
  accent,
  floor,
  cams,
  onOpenCamera,
}: {
  accent: string;
  floor: number;
  cams: DssCamLike[];
  onOpenCamera: (id: string) => void;
}) {
  // Distribute public/corridor cameras across corridor & stair positions deterministically
  const byBay = new Map<number, typeof cams>();
  const corridor: typeof cams = [];
  for (const cam of cams) {
    const bay = roomBayFromName(cam);
    if (bay !== null) {
      const arr = byBay.get(bay) || [];
      arr.push(cam);
      byBay.set(bay, arr);
    } else {
      corridor.push(cam);
    }
  }

  return (
      <div className="rounded-lg border border-border bg-muted/30 p-3">
      <div className="mb-2 flex items-center justify-between text-xs text-muted-foreground">
        <span>本层平面（西 ← 左 · 东 → 右）</span>
        <span>点击房间号或摄像头直接播放</span>
      </div>

      {/* South-facing classroom plan: north offices top, corridor middle, classrooms bottom */}
      <div className="space-y-1.5">
        {/* North offices strip */}
        <div className="grid grid-cols-3 gap-1.5 text-center text-[11px] text-muted-foreground">
          <div className="rounded bg-muted py-1.5">西楼梯 / 办公</div>
          <div className="rounded bg-muted py-1.5">北排办公室 · 班主任室</div>
          <div className="rounded bg-muted py-1.5">办公 / 东楼梯</div>
        </div>

        {/* Corridor */}
        <div className="rounded border border-dashed border-border bg-background px-2 py-2">
          <div className="mb-1.5 text-center text-[10px] text-muted-foreground">北侧走廊 / 公共机位</div>
          {corridor.length > 0 ? (
            <div className="flex flex-wrap justify-center gap-1.5">
              {corridor.map((cam) => (
                <button
                  key={cam.id}
                  type="button"
                  onClick={() => onOpenCamera(cam.id)}
                  className="inline-flex items-center gap-1 rounded-md border border-border bg-muted px-2 py-1 text-xs font-medium text-foreground hover:bg-muted/70"
                >
                  <Cctv className="size-3" />
                  {shortCamName(cam)}
                </button>
              ))}
            </div>
          ) : null}
        </div>

        {/* South classrooms 05 -> 01 left to right */}
        <div className="grid grid-cols-5 gap-1.5">
          {BAY_ORDER_LEFT_TO_RIGHT.map((bay) => {
            const roomCams = byBay.get(bay) || [];
            return (
              <div
                key={bay}
                className="flex min-h-[96px] flex-col items-center rounded-md border bg-white p-1.5 text-center"
                style={{ borderColor: `${accent}66` }}
              >
                <button
                  type="button"
                  disabled={roomCams.length === 0}
                  onClick={() => roomCams[0] && onOpenCamera(roomCams[0].id)}
                  className="w-full rounded py-1 text-xs font-bold disabled:cursor-default"
                  style={{ backgroundColor: `${accent}18`, color: accent }}
                >
                  {floor}0{bay}
                </button>
                <div className="mt-1.5 flex w-full flex-col gap-1">
                  {roomCams.length === 0 ? (
                    <span className="py-2 text-[10px] text-muted-foreground">无机位</span>
                  ) : (
                    roomCams.map((cam) => (
                      <button
                        key={cam.id}
                        type="button"
                        onClick={() => onOpenCamera(cam.id)}
                        title={`播放 ${shortCamName(cam)}`}
                        className="flex items-center justify-center gap-0.5 rounded bg-primary px-1 py-1 text-[11px] font-medium text-white hover:bg-primary/90"
                      >
                        <Play className="size-2.5 shrink-0" />
                        <span className="truncate">{shortCamName(cam)}</span>
                      </button>
                    ))
                  )}
                </div>
              </div>
            );
          })}
        </div>
      </div>

      {/* Keep list of all cameras below for quick touch / watch access */}
      {cams.length > 0 ? (
        <div className="mt-3 grid grid-cols-2 gap-2 border-t border-border pt-3 sm:grid-cols-3">
          {cams.map((cam) => (
            <button
              key={cam.id}
              type="button"
              onClick={() => onOpenCamera(cam.id)}
              className="group flex items-center justify-between rounded-lg border border-border bg-background px-2.5 py-2 text-left transition-colors hover:border-foreground/40 active:bg-muted"
            >
              <span className="truncate text-xs font-semibold text-foreground">{shortCamName(cam)}</span>
              <Play className="size-3 shrink-0 text-muted-foreground" />
            </button>
          ))}
        </div>
      ) : (
        <div className="py-4 text-center text-xs text-muted-foreground">本层暂无可见监控通道</div>
      )}
    </div>
  );
}
