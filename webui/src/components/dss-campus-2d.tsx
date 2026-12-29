import { DssFloorNav, floorForSegment } from "@/components/dss-floor-nav";
import { DssFloorRow, floorGrid } from "@/components/dss-floor-row";
import { Panel } from "@/components/panel";
import { FLOOR_LABELS, SEGMENTS, roomBayFromName, type FloorGroup } from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

interface DssCampus2DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
  compact: boolean;
  selectedCams?: Set<string>;
  onToggleFloor?: (ids: string[]) => void;
  busyCams?: Set<string>;
  lastViewedId?: string;
}

const floors = FLOOR_LABELS.map((_, index) => index + 1).reverse();

export function DssCampus2D({
  floorGroups, selectedSeg, selectedFloor, onSelectFloor, onOpenCamera, compact,
  selectedCams, onToggleFloor, busyCams, lastViewedId,
}: DssCampus2DProps) {
  const firstSegment = SEGMENTS.find(({ prefix }) => FLOOR_LABELS.some((label) => floorGroups.has(prefix + label)));
  const segIndex = selectedSeg ?? firstSegment?.segIndex ?? 0;
  const floor = selectedFloor ?? floorForSegment(floorGroups, segIndex, 1);
  const segment = SEGMENTS[segIndex];
  const rows = (compact ? [floor] : floors).map((level) => ({
    level,
    cameras: floorGroups.get(segment.prefix + FLOOR_LABELS[level - 1])?.cameras ?? [],
  }));
  const hasOther = rows.some(({ cameras }) => cameras.some((cam) => roomBayFromName(cam) === null));

  return (
    <Panel className="shrink-0" bodyClassName="flex flex-col gap-3">
      <div className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2">
        <h2 className="sr-only text-base font-semibold lg:not-sr-only">教学楼</h2>
        <DssFloorNav
          segIndex={segIndex}
          floor={floor}
          floorGroups={floorGroups}
          onSelectFloor={onSelectFloor}
          compact={compact}
        />
        {!compact ? (
          <span className="ml-auto text-sm text-muted-foreground">
            {selectedCams ? "可跨楼层选择机位" : "点击机位播放"}
          </span>
        ) : null}
      </div>
      <div className="grid min-w-0 grid-cols-1 divide-y divide-border" aria-label={`${segment.prefix}机位`}>
        {!compact ? (
          <div className={cn(floorGrid(hasOther), "items-center pb-2 text-center text-xs text-muted-foreground")} aria-hidden>
            <span>楼层</span>
            <div className="col-span-5 flex items-center justify-between px-2">
              <span>西侧</span><span>教室</span><span>东侧</span>
            </div>
            {hasOther ? <span>其他机位</span> : null}
          </div>
        ) : null}
        {rows.map(({ level, cameras }) => {
          const rememberFloor = () => {
            if (level !== selectedFloor || segIndex !== selectedSeg) onSelectFloor(segIndex, level);
          };
          return (
            <DssFloorRow
              key={`${segIndex}-${level}`}
              segIndex={segIndex}
              floor={level}
              cameras={cameras}
              compact={compact}
              hasOther={hasOther}
              selectedCams={selectedCams}
              busyCams={busyCams}
              lastViewedId={lastViewedId}
              onChoose={(id) => {
                rememberFloor();
                onOpenCamera(id);
              }}
              onToggleFloor={onToggleFloor && ((ids) => {
                rememberFloor();
                onToggleFloor(ids);
              })}
            />
          );
        })}
      </div>
    </Panel>
  );
}
