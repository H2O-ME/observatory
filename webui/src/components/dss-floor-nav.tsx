import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import {
  FLOOR_LABELS,
  FLOOR_SHORT_LABELS,
  SEGMENTS,
  type FloorGroup,
} from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

interface DssFloorNavProps {
  segIndex: number;
  floor: number;
  floorGroups: Map<string, FloorGroup>;
  onSelectFloor: (segIndex: number, floor: number) => void;
  compact: boolean;
}

export function floorForSegment(groups: Map<string, FloorGroup>, segIndex: number, preferred: number) {
  const prefix = SEGMENTS[segIndex].prefix;
  const hasCameras = (label: string) => Boolean(groups.get(prefix + label)?.cameras.length);
  if (hasCameras(FLOOR_LABELS[preferred - 1])) return preferred;
  return FLOOR_LABELS.findIndex(hasCameras) + 1 || preferred;
}

export function DssFloorNav({ segIndex, floor, floorGroups, onSelectFloor, compact }: DssFloorNavProps) {
  const selectSegment = ([value]: string[]) => {
    if (!value) return;
    const next = Number(value);
    onSelectFloor(next, floorForSegment(floorGroups, next, floor));
  };

  return (
    <div
      className={cn(
        "flex min-w-0 flex-col gap-1.5 text-sm",
        compact ? "w-full" : "w-fit max-w-full",
      )}
    >
      <ToggleGroup
        aria-label="楼栋"
        orientation="horizontal"
        value={[String(segIndex)]}
        onValueChange={selectSegment}
        className={cn("flex-nowrap", compact ? "w-full" : "w-fit")}
      >
        {SEGMENTS.map((seg) => (
          <ToggleGroupItem
            key={seg.segIndex}
            value={String(seg.segIndex)}
            className={cn(
              "min-w-11 px-3",
              compact ? "min-h-11 flex-1" : "flex-none px-5",
            )}
          >
            {seg.prefix}
          </ToggleGroupItem>
        ))}
      </ToggleGroup>
      {compact ? (
        <ToggleGroup
          aria-label="楼层"
          orientation="horizontal"
          value={[String(floor)]}
          onValueChange={([value]) => { if (value) onSelectFloor(segIndex, Number(value)); }}
          className="w-full flex-nowrap"
        >
          {FLOOR_SHORT_LABELS.map((label, index) => (
            <ToggleGroupItem
              key={label}
              value={String(index + 1)}
              className="min-h-11 min-w-0 flex-1 px-1"
            >
              {label}
            </ToggleGroupItem>
          ))}
        </ToggleGroup>
      ) : null}
    </div>
  );
}
