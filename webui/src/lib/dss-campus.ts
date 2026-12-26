/**
 * Spatial layout of Qisheng High School's three connected teaching segments
 * (一段 / 二段 / 三段), measured from the real campus 3D model in 《风过齐盛》.
 *
 * Model coordinate system (metres):
 * - x: west (-75, stair cores & connecting corridors) -> east (-30, main facade)
 * - y: height above ground (floor window bands: 0.5-2.75, 5.5-7.5, 9.5-11.5, 13.5-15.5, 17-19)
 * - z: -77.4 (一段 centre) -> -127.4 (二段 centre) -> -177.4 (三段 centre); 50m bay spacing.
 */

export interface DssCamLike {
  id: string;
  org: string;
  group?: string;
  org_path?: string;
  name?: string;
}

export interface SegmentMeta {
  /** 0 = 一段, 1 = 二段, 2 = 三段 */
  segIndex: number;
  /** Group label prefix, e.g. "一段". */
  prefix: string;
  /** Short digit used in DSS channel remark names, e.g. "1". */
  codePrefix: string;
  /** Short friendly description. */
  desc: string;
  /** Model-space centre and facade planes. */
  centerX: number;
  centerZ: number;
  southZ: number;
  northZ: number;
  /** Accent color (hex) used for badges, UI chips and 3D tint. */
  accent: string;
  accentRgb: [number, number, number];
}

export const SEGMENTS: SegmentMeta[] = [
  {
    segIndex: 0,
    prefix: "一段",
    codePrefix: "1",
    desc: "教学楼一段 · 5 层",
    centerX: -52,
    centerZ: -77.4,
    southZ: -69.25,
    northZ: -85.5,
    accent: "#d97706",
    accentRgb: [0.85, 0.47, 0.04],
  },
  {
    segIndex: 1,
    prefix: "二段",
    codePrefix: "2",
    desc: "教学楼二段 · 5 层",
    centerX: -52,
    centerZ: -127.4,
    southZ: -119.25,
    northZ: -135.5,
    accent: "#0284c7",
    accentRgb: [0.01, 0.52, 0.78],
  },
  {
    segIndex: 2,
    prefix: "三段",
    codePrefix: "3",
    desc: "教学楼三段 · 5 层",
    centerX: -52,
    centerZ: -177.4,
    southZ: -169.25,
    northZ: -185.5,
    accent: "#059669",
    accentRgb: [0.02, 0.59, 0.4],
  },
];

/** Window-band centre Y per floor (index 0 -> floor 1). */
export const FLOOR_WINDOW_Y = [1.7, 6.5, 10.5, 14.5, 18.0];
/** Storey highlight band [yMin, yMax] per floor. */
export const FLOOR_BAND_Y: Array<[number, number]> = [
  [0.1, 4.5],
  [4.5, 8.5],
  [8.5, 12.5],
  [12.5, 16.5],
  [16.5, 20.6],
];

export const FLOOR_LABELS = ["一楼", "二楼", "三楼", "四楼", "五楼"];
export const FLOOR_SHORT_LABELS = ["1F", "2F", "3F", "4F", "5F"];

export function shortCamName(cam: DssCamLike): string {
  if (cam.name && cam.name.trim()) return cam.name.trim();
  return (cam.id.split("$")[0] || cam.id).trim();
}

export function camBranch(cam: DssCamLike): string {
  return (cam.group || cam.org || cam.org_path || "未分组").trim();
}

export function naturalCompare(a: string, b: string): number {
  const pa = a.split(/(\d+)/).filter(Boolean);
  const pb = b.split(/(\d+)/).filter(Boolean);
  for (let i = 0; i < Math.min(pa.length, pb.length); i++) {
    const xa = Number(pa[i]);
    const xb = Number(pb[i]);
    if (!Number.isNaN(xa) && !Number.isNaN(xb)) {
      if (xa !== xb) return xa - xb;
    } else if (pa[i] !== pb[i]) {
      return pa[i].localeCompare(pb[i], "zh-CN");
    }
  }
  return pa.length - pb.length;
}

/**
 * Resolve which teaching segment (0/1/2) and floor (1..5) a camera belongs to.
 * Group label (e.g. "一段三楼") takes precedence because it comes from the
 * account's viewing permission; DSS remark name (e.g. "3-402") is the fallback.
 */
export function locateCamera(cam: DssCamLike): { segIndex: number; floor: number } | null {
  const branch = camBranch(cam);
  for (const seg of SEGMENTS) {
    if (branch.indexOf(seg.prefix) !== -1) {
      for (let f = 0; f < FLOOR_LABELS.length; f++) {
        if (branch.indexOf(FLOOR_LABELS[f]) !== -1) {
          return { segIndex: seg.segIndex, floor: f + 1 };
        }
      }
    }
  }
  // Fallback: remark name like "1-301" / "3-402", parsed by split (no regex exec).
  const parts = shortCamName(cam).trim().split("-");
  if (parts.length === 2 && parts[0].length === 1 && parts[1].length >= 2) {
    const s = Number(parts[0]);
    const f = Number(parts[1].charAt(0));
    if (s >= 1 && s <= 3 && f >= 1 && f <= 5) {
      return { segIndex: s - 1, floor: f };
    }
  }
  return null;
}

export interface FloorGroup {
  segIndex: number;
  floor: number;
  key: string;
  label: string;
  cameras: DssCamLike[];
}

export function buildFloorGroups(cameras: DssCamLike[]): {
  groups: Map<string, FloorGroup>;
  unmapped: DssCamLike[];
} {
  const groups = new Map<string, FloorGroup>();
  const unmapped: DssCamLike[] = [];
  for (const cam of cameras) {
    const loc = locateCamera(cam);
    if (!loc) {
      unmapped.push(cam);
      continue;
    }
    const seg = SEGMENTS[loc.segIndex];
    const key = `${seg.prefix}${FLOOR_LABELS[loc.floor - 1]}`;
    let g = groups.get(key);
    if (!g) {
      g = {
        segIndex: loc.segIndex,
        floor: loc.floor,
        key,
        label: key,
        cameras: [],
      };
      groups.set(key, g);
    }
    g.cameras.push(cam);
  }
  groups.forEach((g) => {
    g.cameras.sort((a, b) => naturalCompare(shortCamName(a), shortCamName(b)));
  });
  return { groups, unmapped };
}

export interface RoomAnchor {
  camId: string;
  x: number;
  y: number;
  z: number;
}

/** Compute evenly spaced room anchors along a floor's south facade. */
export function roomAnchorsForFloor(segIndex: number, floor: number, cams: DssCamLike[]): RoomAnchor[] {
  const seg = SEGMENTS[segIndex];
  const n = cams.length;
  if (n === 0) return [];
  const y = FLOOR_WINDOW_Y[floor - 1] || 10;
  const spacing = 6.0;
  const startX = -47.5 - ((n - 1) * spacing) / 2;
  return cams.map((c, i) => ({
    camId: c.id,
    x: startX + i * spacing,
    y,
    z: seg.southZ + 0.9,
  }));
}
