import { Check, Play } from "lucide-react";

import { Button } from "@/components/ui/button";
import { SEGMENTS, camBranch, roomBayFromName, shortCamName, type DssCamLike } from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

const BAYS = [5, 4, 3, 2, 1] as const; // West to east

export function floorGrid(hasOther: boolean) {
  return cn(
    "grid min-w-0 gap-x-2",
    hasOther
      ? "grid-cols-[4rem_repeat(5,minmax(0,1fr))_minmax(7rem,1.15fr)]"
      : "grid-cols-[4rem_repeat(5,minmax(0,1fr))]",
  );
}

interface DssFloorRowProps {
  segIndex: number;
  floor: number;
  cameras: DssCamLike[];
  compact: boolean;
  hasOther: boolean;
  selectedCams?: Set<string>;
  busyCams?: Set<string>;
  onChoose: (camId: string) => void;
  onToggleFloor?: (ids: string[]) => void;
  lastViewedId?: string;
}

export function DssFloorRow({
  segIndex, floor, cameras, compact, hasOther, selectedCams, busyCams,
  onChoose, onToggleFloor, lastViewedId,
}: DssFloorRowProps) {
  const floorName = `${SEGMENTS[segIndex].prefix} ${floor}F`;
  const groups = new Map<number, DssCamLike[]>();
  for (const cam of cameras) {
    const bay = roomBayFromName(cam) ?? 0;
    const list = groups.get(bay);
    if (list) list.push(cam);
    else groups.set(bay, [cam]);
  }
  const pickedCount = cameras.filter((cam) => selectedCams?.has(cam.id)).length;
  const allPicked = pickedCount > 0 && pickedCount === cameras.length;
  const toggle = onToggleFloor && cameras.length > 0 ? (
    <Button
      variant={allPicked ? "secondary" : "outline"}
      size={compact ? "sm" : "xs"}
      aria-label={`${allPicked ? "取消全选" : "全选"} ${floorName} 全部 ${cameras.length} 路机位`}
      onClick={() => onToggleFloor(cameras.map((cam) => cam.id))}
    >
      {compact ? (allPicked ? "取消全选" : "全选本层") : (allPicked ? "取消" : "全选")}
    </Button>
  ) : null;

  function cameraButton(cam: DssCamLike, index: number, list: DssCamLike[]) {
    const picked = selectedCams?.has(cam.id);
    const busy = busyCams?.has(cam.id);
    const recent = !selectedCams && cam.id === lastViewedId;
    const bay = roomBayFromName(cam);
    const name = shortCamName(cam);
    const duplicate = list.some((other) => other.id !== cam.id && shortCamName(other) === name);
    const shortLabel = bay && list.length === 1 ? `${floor}0${bay}` : name;
    const label = duplicate ? `${name} · ${index + 1}` : shortLabel;
    const action = selectedCams ? (picked ? "取消选择" : "选择录制") : "播放";
    const status = busy ? "已占用" : recent ? "刚看过" : "";
    return (
      <Button
        key={cam.id}
        variant={picked ? "default" : "secondary"}
        aria-pressed={picked}
        aria-label={`${action} ${floorName} ${label}${status ? `，${status}` : ""}`}
        title={`${camBranch(cam)} · ${name}${busy ? " · 录制中或已预约" : ""}`}
        onClick={() => onChoose(cam.id)}
        className={cn(
          "group relative h-auto min-w-0 flex-col gap-0.5 px-2 py-2 whitespace-normal hover:border-border-strong",
          compact ? "min-h-14" : "w-full flex-1",
          recent && "border-primary",
        )}
      >
        <span className={cn("tnum max-w-full [overflow-wrap:anywhere]", bay && list.length === 1 && "text-base font-semibold")}>{label}</span>
        {status ? <span className={cn("text-xs font-normal", !picked && "text-muted-foreground")}>{status}</span> : null}
        {picked ? <Check className="absolute top-1.5 right-1.5" aria-hidden /> : null}
        {!selectedCams && !compact ? (
          <Play className="absolute top-2 right-2 opacity-0 transition-opacity group-hover:opacity-100 group-focus:opacity-100" aria-hidden />
        ) : null}
      </Button>
    );
  }

  const columns = hasOther ? [...BAYS, 0] : BAYS;
  if (compact) {
    return (
      <section aria-label={`${floorName}机位`} className="flex min-w-0 flex-col gap-3">
        {toggle ? (
          <div className="flex items-center justify-between gap-2">
            <span className="tnum text-sm text-muted-foreground">本层已选 {pickedCount}/{cameras.length}</span>
            {toggle}
          </div>
        ) : null}
        {cameras.length ? (
          <div className="grid min-w-0 grid-cols-2 gap-2 min-[380px]:grid-cols-3">
            {columns.map((bay) => groups.get(bay)?.map(cameraButton))}
          </div>
        ) : <p className="py-3 text-sm text-muted-foreground">本层暂无可见机位</p>}
      </section>
    );
  }

  return (
    <section aria-label={`${floorName}机位`} className={cn(floorGrid(hasOther), "items-stretch py-2")}>
      <div className="flex min-w-0 flex-col items-center justify-center gap-1">
        <h3 className="tnum text-base font-semibold">{floor}F</h3>
        {toggle}
      </div>
      {cameras.length === 0 ? (
        <p className="col-start-2 col-end-[-1] self-center py-3 text-sm text-muted-foreground">本层暂无可见机位</p>
      ) : columns.map((bay) => {
        const list = groups.get(bay);
        return (
          <div key={bay} className="flex min-h-[clamp(3.25rem,calc(16vh-3rem),6.5rem)] min-w-0 flex-col justify-center gap-1.5">
            {list?.length ? list.map(cameraButton) : (
              <span className="text-center text-sm text-muted-foreground" aria-label={bay ? `${floor}0${bay} 无机位` : "无其他机位"}>—</span>
            )}
          </div>
        );
      })}
    </section>
  );
}
