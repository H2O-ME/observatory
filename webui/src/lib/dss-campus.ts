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
    centerX: -51,
    centerZ: -77.1,
    southZ: -68.21,
    northZ: -86,
    accent: "#b45309",
    accentRgb: [0.71, 0.33, 0.04],
  },
  {
    segIndex: 1,
    prefix: "二段",
    codePrefix: "2",
    desc: "教学楼二段 · 5 层",
    centerX: -51,
    centerZ: -127.1,
    southZ: -118.21,
    northZ: -136,
    accent: "#0369a1",
    accentRgb: [0.03, 0.41, 0.63],
  },
  {
    segIndex: 2,
    prefix: "三段",
    codePrefix: "3",
    desc: "教学楼三段 · 5 层",
    centerX: -51,
    centerZ: -177.1,
    southZ: -168.21,
    northZ: -186,
    accent: "#047857",
    accentRgb: [0.02, 0.47, 0.34],
  },
];

/**
 * Official campus `/explore` manifest levels:
 * floor slab elevations are 0.61 / 4.32 / 8.34 / 12.36 / 16.38 m.
 */
export const FLOOR_ELEVATIONS = [0.61, 4.32, 8.34, 12.36, 16.38];
/** Official storey bounds [yMin, yMax] per floor (manifest level bounds). */
export const FLOOR_BAND_Y: Array<[number, number]> = [
  [0.36, 4.46],
  [4.07, 8.17],
  [8.09, 12.19],
  [12.11, 16.21],
  [16.13, 20.23],
];

/**
 * Official cutaway height (`ip()` in explore engine):
 * min(elevation + 2.85, nextElevation - 0.45); top floor has no next floor.
 */
export const FLOOR_CUT_Y = [3.46, 7.17, 11.19, 15.21, 19.15];

/** Official classroom centre X positions (5 bays on the south side of each floor). */
const CLASSROOM_X: number[][] = [
  [-67.67, -59.4, -51.0, -42.6, -34.34],
  [-68.06, -58.39, -50.28, -42.17, -34.19],
  [-68.06, -58.39, -50.28, -42.17, -34.19],
];
const CLASSROOM_Z_OFFSET = 4.89; // classrooms span from south facade inward (~cz = southZ - 4.89)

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
  /** Classroom bay index 1..5 in official floor plan. */
  bay: number;
  x: number;
  y: number;
  z: number;
}

/**
 * Extract the classroom bay number (01..05) from a DSS remark like "3-402".
 * Returns 1..5 when the channel sits in one of the five south classrooms,
 * otherwise null (hallway / stair / public cameras).
 */
export function roomBayFromName(cam: DssCamLike): number | null {
  const parts = shortCamName(cam).trim().split("-");
  if (parts.length !== 2) return null;
  const tail = parts[1];
  if (tail.length < 2) return null;
  const bay = Number(tail.slice(-2));
  if (Number.isFinite(bay) && bay >= 1 && bay <= 5) return bay;
  const bay1 = Number(tail.charAt(tail.length - 1));
  if (tail.length >= 3 && bay1 >= 1 && bay1 <= 5) return bay1;
  return null;
}

/**
 * Map cameras of a floor to south classroom centres.
 * Site room numbering runs east -> west: room suffix 01 is the eastmost bay
 * (largest model X), suffix 05 the westmost bay (smallest model X).
 * CLASSROOM_X is ordered west -> east, so bay b maps to index (5 - b).
 * Corridor/public cameras sit along the north-side corridor line.
 */
export interface RoomBox {
  camId: string;
  bay: number;
  min: [number, number, number];
  max: [number, number, number];
}

/**
 * Axis-aligned interior volume per camera room used for hover glow and picking.
 * South classroom bays span from the south facade inner face (~southZ-0.55) to the
 * corridor partition wall (~southZ-7.4, measured at z=-75.6 in QSCN interiors).
 */
export function roomBoxesForFloor(segIndex: number, floor: number, cams: DssCamLike[]): RoomBox[] {
  const seg = SEGMENTS[segIndex] || SEGMENTS[0];
  const xs = CLASSROOM_X[segIndex] || CLASSROOM_X[0];
  const elev = FLOOR_ELEVATIONS[floor - 1] ?? 0.61;
  const cut = FLOOR_CUT_Y[floor - 1] ?? 3.46;
  const yMin = elev + 0.08;
  const yMax = cut - 0.14;
  const zSouthIn = seg.southZ - 0.55;
  const zCorridor = seg.southZ - 7.4;
  let overflow = 0;
  return cams.map((c) => {
    const bay = roomBayFromName(c);
    if (bay !== null) {
      const idx = Math.max(0, Math.min(xs.length - 1, 5 - bay));
      const xMin = idx === 0 ? xs[0] - 3.6 : (xs[idx - 1] + xs[idx]) * 0.5 + 0.08;
      const xMax = idx === xs.length - 1 ? xs[idx] + 3.6 : (xs[idx] + xs[idx + 1]) * 0.5 - 0.08;
      return { camId: c.id, bay, min: [xMin, yMin, zCorridor], max: [xMax, yMax, zSouthIn] };
    }
    const spread = (overflow % 5) - 2;
    const row = Math.floor(overflow / 5);
    overflow++;
    const cx = -51 + spread * 8.0;
    const cz = seg.northZ + 3.6 - row * 1.2;
    return {
      camId: c.id,
      bay: 0,
      min: [cx - 3.6, yMin, cz - 1.4],
      max: [cx + 3.6, yMax, cz + 1.4],
    };
  });
}

export function roomBoxAtRay(
  boxes: RoomBox[],
  origin: [number, number, number],
  dir: [number, number, number],
): { box: RoomBox; t: number } | null {
  let best: { box: RoomBox; t: number } | null = null;
  for (const box of boxes) {
    let tmin = -Infinity;
    let tmax = Infinity;
    let ok = true;
    for (let i = 0; i < 3; i++) {
      const d = dir[i] || 1e-9;
      let t1 = (box.min[i] - origin[i]) / d;
      let t2 = (box.max[i] - origin[i]) / d;
      if (t1 > t2) { const tmp = t1; t1 = t2; t2 = tmp; }
      if (t1 > tmin) tmin = t1;
      if (t2 < tmax) tmax = t2;
      if (tmin > tmax) { ok = false; break; }
    }
    if (ok && tmax >= 0) {
      const t = tmin >= 0 ? tmin : tmax;
      if (!best || t < best.t) best = { box, t };
    }
  }
  return best;
}

export function roomAnchorsForFloor(segIndex: number, floor: number, cams: DssCamLike[]): RoomAnchor[] {
  const seg = SEGMENTS[segIndex];
  const xs = CLASSROOM_X[segIndex] || CLASSROOM_X[0];
  const elev = FLOOR_ELEVATIONS[floor - 1] || 0.61;
  const cz = seg.southZ - CLASSROOM_Z_OFFSET;
  let overflow = 0;
  return cams.map((c) => {
    const bay = roomBayFromName(c);
    if (bay !== null) {
      const idx = Math.max(0, Math.min(xs.length - 1, 5 - bay));
      return {
        camId: c.id,
        bay,
        x: xs[idx],
        y: elev + 1.6,
        z: cz,
      };
    }
    const spread = (overflow % 5) - 2;
    const row = Math.floor(overflow / 5);
    overflow++;
    return {
      camId: c.id,
      bay: 0,
      x: -51 + spread * 8.0,
      y: elev + 1.6,
      z: seg.northZ + 3.6 - row * 1.2,
    };
  });
}
