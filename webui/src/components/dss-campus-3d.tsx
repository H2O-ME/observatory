import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Minus, Plus, RotateCcw } from "lucide-react";

import campusShellUrl from "@/assets/campus/campus_shell.bin?url";
import { loadCampusMesh } from "@/lib/campus-assets";
import type { PackedGroup } from "@/lib/campus-mesh";
import { Button } from "@/components/ui/button";
import {
  FLOOR_BAND_Y,
  FLOOR_CUT_Y,
  FLOOR_ELEVATIONS,
  FLOOR_LABELS,
  FLOOR_SHORT_LABELS,
  SEGMENTS,
  roomBoxAtRay,
  roomBoxesForFloor,
  shortCamName,
  type DssCamLike,
  type FloorGroup,
  type RoomBox,
} from "@/lib/dss-campus";

interface GpuMesh {
  vbo: WebGLBuffer | null;
  ibo: WebGLBuffer | null;
  count: number;
  ox: number;
  oy: number;
  oz: number;
}

interface CameraView {
  yaw: number;
  pitch: number;
  targetX: number;
  targetY: number;
  targetZ: number;
  span: number;
}

interface DssCampus3DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
  /** Multi-select recording mode: room clicks toggle instead of opening. */
  selectedCams?: Set<string>;
  onToggleCamera?: (camId: string) => void;
  onToggleFloor?: (ids: string[]) => void;
  running?: ReadonlyMap<string, { scheduled: boolean }>;
  pickMode?: boolean;
}

const INTERIOR_KEYS = ["south", "middle", "north"] as const;
const SHELL_GROUPS = ["campus_shell", ...INTERIOR_KEYS.map((key) => `shell_${key}`)];
const CLOSED_CUT_Y = 26; // Above all baked geometry, including the connector roofs.

interface FloorSelection {
  seg: number;
  floor: number;
}

const floorKey = (seg: number, floor: number) => `int_${INTERIOR_KEYS[seg]}_f${floor}`;

const DEFAULT_VIEW: CameraView = {
  yaw: -0.78,
  pitch: 0.43,
  targetX: -51,
  targetY: 12,
  targetZ: -127,
  span: 160,
};

const FOCUS_VIEW = (seg: number, floor: number): CameraView => ({
  yaw: 0.96,
  pitch: 0.51,
  targetX: -51,
  targetY: FLOOR_ELEVATIONS[floor - 1] + 1.1,
  targetZ: SEGMENTS[seg].centerZ + 1.5,
  span: 46,
});

// Fit by height on wide canvases; labels, hit testing and WebGL must share the same scale.
const viewScale = (cam: CameraView, w: number, h: number) => Math.min(w, h * 1.7) / cam.span;

function compileShader(gl: WebGLRenderingContext, type: number, src: string): WebGLShader | null {
  const sh = gl.createShader(type);
  if (!sh) return null;
  gl.shaderSource(sh, src);
  gl.compileShader(sh);
  if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) {
    gl.deleteShader(sh);
    return null;
  }
  return sh;
}

function createProgram(gl: WebGLRenderingContext, vsSrc: string, fsSrc: string): WebGLProgram | null {
  const vs = compileShader(gl, gl.VERTEX_SHADER, vsSrc);
  const fs = compileShader(gl, gl.FRAGMENT_SHADER, fsSrc);
  if (!vs || !fs) return null;
  const p = gl.createProgram();
  if (!p) return null;
  gl.attachShader(p, vs);
  gl.attachShader(p, fs);
  gl.linkProgram(p);
  gl.deleteShader(vs);
  gl.deleteShader(fs);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) {
    gl.deleteProgram(p);
    return null;
  }
  return p;
}

// Orthographic projection: the whole site fits within 96 m of this fixed center.
// Keep depth independent of pan, without subtracting two ~420 m camera distances.
const PROJECTION = `
uniform vec3 uOrigin;
uniform vec4 uViewport;
uniform vec3 uCamPos;
uniform vec3 uRight;
uniform vec3 uUp;
uniform vec3 uFwd;
uniform float uScale;
vec4 project(vec3 world, float bias) {
  vec3 rel = world - uCamPos;
  vec2 xy = vec2(dot(rel, uRight), dot(rel, uUp));
  float z = dot(world - vec3(-52.0, 12.0, -126.0), uFwd);
  return vec4(xy * (2.0 * uScale) / uViewport.xy, (z + bias) / 96.0, 1.0);
}
`;

const VS = `
${PROJECTION}
attribute vec3 aPos;
attribute vec3 aNormal;
attribute vec3 aColor;
uniform float uDepthBias;
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
void main() {
  // Join adjacent batches in integer centimetres before converting to metres.
  vWorld = (aPos + uOrigin) * 0.01;
  vNormal = aNormal - vec3(128.0);
  vColor = aColor;
  // Each triangle has a flat material. Keep dark trim in front of coplanar walls.
  float materialBias = dot(aColor, vec3(0.21, 0.72, 0.07)) * 0.003;
  gl_Position = project(vWorld, uDepthBias + materialBias);
}
`;

const FS = `
#ifdef GL_FRAGMENT_PRECISION_HIGH
precision highp float;
#else
precision mediump float;
#endif
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
uniform vec3 uLight;
uniform float uClipY;
uniform vec3 uGlowMin;
uniform vec3 uGlowMax;
uniform float uGlowMode;
void main() {
  if (vWorld.y > uClipY) discard;
  vec3 n = normalize(vNormal);
  vec3 nFace = gl_FrontFacing ? n : -n;
  float sky = 0.5 + 0.5 * nFace.y;
  float sun = max(0.0, dot(nFace, uLight));
  vec3 col = vColor * (0.63 + 0.24 * sky + 0.26 * sun);
  if (uGlowMode > 0.5 && all(greaterThanEqual(vWorld, uGlowMin)) && all(lessThanEqual(vWorld, uGlowMax))) {
    col = mix(col, vec3(1.0), 0.46);
  }
  gl_FragColor = vec4(col, 1.0);
}
`;

const BOX_CORNERS: Array<[number, number, number]> = [
  [0, 0, 0], [1, 0, 0], [1, 0, 1], [0, 0, 1],
  [0, 1, 0], [1, 1, 0], [1, 1, 1], [0, 1, 1],
];

const BOX_QUADS: number[][] = [
  [0, 1, 2, 3], [4, 5, 6, 7], [0, 1, 5, 4],
  [2, 3, 7, 6], [0, 3, 7, 4], [1, 2, 6, 5],
];

const BOX_EDGES: Array<[number, number]> = [
  [0, 1], [1, 2], [2, 3], [3, 0],
  [4, 5], [5, 6], [6, 7], [7, 4],
  [0, 4], [1, 5], [2, 6], [3, 7],
];

// One static buffer: section outline, room faces, room edges.
const OVERLAY_VERTICES = new Float32Array([
  ...BOX_CORNERS.slice(0, 4).flat(),
  ...BOX_QUADS.flatMap(([a, b, c, d]) => [a, b, c, a, c, d].flatMap((i) => BOX_CORNERS[i])),
  ...BOX_EDGES.flatMap(([a, b]) => [...BOX_CORNERS[a], ...BOX_CORNERS[b]]),
]);

const LINE_VS = `
${PROJECTION}
attribute vec3 aPos;
uniform vec3 uSize;
void main() {
  gl_Position = project(aPos * uSize + uOrigin, -0.012);
}
`;

const LINE_FS = `
precision mediump float;
uniform vec4 uColor;
void main() {
  gl_FragColor = uColor;
}
`;

function normalize3(v: [number, number, number]): [number, number, number] {
  const len = Math.hypot(v[0], v[1], v[2]) || 1;
  return [v[0] / len, v[1] / len, v[2] / len];
}

function cross3(a: [number, number, number], b: [number, number, number]): [number, number, number] {
  return [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]];
}

function dot3(a: [number, number, number], b: [number, number, number]): number {
  return a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
}

function cameraBasis(cam: CameraView) {
  const fwd: [number, number, number] = [
    -Math.cos(cam.pitch) * Math.sin(cam.yaw),
    -Math.sin(cam.pitch),
    -Math.cos(cam.pitch) * Math.cos(cam.yaw),
  ];
  const right = normalize3(cross3(fwd, [0, 1, 0]));
  const up = cross3(right, fwd);
  return { fwd, right, up };
}

function projectPoint(p: [number, number, number], cam: CameraView, w: number, h: number): [number, number] {
  const { right, up } = cameraBasis(cam);
  const scale = viewScale(cam, w, h);
  const r = dot3([p[0] - cam.targetX, p[1] - cam.targetY, p[2] - cam.targetZ], right);
  const u = dot3([p[0] - cam.targetX, p[1] - cam.targetY, p[2] - cam.targetZ], up);
  return [w * 0.5 + r * scale, h * 0.5 - u * scale];
}

function unprojectRay(px: number, py: number, cam: CameraView, w: number, h: number) {
  const { fwd, right, up } = cameraBasis(cam);
  const scale = viewScale(cam, w, h);
  const u = (px - w * 0.5) / scale;
  const v = (h * 0.5 - py) / scale;
  const camPos: [number, number, number] = [
    cam.targetX - fwd[0] * 420 + right[0] * u + up[0] * v,
    cam.targetY - fwd[1] * 420 + right[1] * u + up[1] * v,
    cam.targetZ - fwd[2] * 420 + right[2] * u + up[2] * v,
  ];
  return { origin: camPos, dir: fwd };
}

function rayBox(
  ro: [number, number, number],
  rd: [number, number, number],
  bmin: [number, number, number],
  bmax: [number, number, number],
): number | null {
  let tmin = -Infinity;
  let tmax = Infinity;
  for (let i = 0; i < 3; i++) {
    const d = rd[i] || 1e-9;
    let t1 = (bmin[i] - ro[i]) / d;
    let t2 = (bmax[i] - ro[i]) / d;
    if (t1 > t2) {
      const tmp = t1;
      t1 = t2;
      t2 = tmp;
    }
    if (t1 > tmin) tmin = t1;
    if (t2 < tmax) tmax = t2;
    if (tmin > tmax) return null;
  }
  return tmax < 0 ? null : tmin;
}

const floorAssets = import.meta.glob<string>("/src/assets/campus/*.bin", { query: "?url", import: "default", eager: true });

function loadFloor(seg: number, floor: number) {
  const url = floorAssets[`/src/assets/campus/${INTERIOR_KEYS[seg]}_f${floor}.bin`];
  return loadCampusMesh(url, [floorKey(seg, floor)]);
}

function prefetchFloors(seg: number, floor: number) {
  const connection = (navigator as Navigator & { connection?: { saveData?: boolean; effectiveType?: string } }).connection;
  if (typeof DecompressionStream !== "function" || connection?.saveData || connection?.effectiveType?.includes("2g")) return;
  for (const next of [floor + 1, floor - 1]) {
    if (next >= 1 && next <= FLOOR_LABELS.length) void loadFloor(seg, next).catch(() => {});
  }
}

export function DssCampus3D({
  floorGroups,
  selectedSeg,
  selectedFloor,
  onSelectFloor,
  onOpenCamera,
  selectedCams,
  onToggleCamera,
  onToggleFloor,
  running,
  pickMode = false,
}: DssCampus3DProps) {
  const pickRef = useRef<{ selected: Set<string> | undefined; toggle: ((id: string) => void) | undefined }>({ selected: selectedCams, toggle: onToggleCamera });
  pickRef.current = { selected: selectedCams, toggle: onToggleCamera };
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const glRef = useRef<WebGLRenderingContext | null>(null);
  const groupMeshesRef = useRef<Map<string, GpuMesh[]>>(new Map());
  const programRef = useRef<WebGLProgram | null>(null);
  const lineProgramRef = useRef<WebGLProgram | null>(null);
  const lineBufRef = useRef<WebGLBuffer | null>(null);

  const camRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const targetCamRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const labelsRef = useRef<Array<HTMLButtonElement | null>>([]);
  const [glError, setGlError] = useState<string | null>(null);
  const [modelReady, setModelReady] = useState(false);
  const [floorLoading, setFloorLoading] = useState(false);
  const [floorError, setFloorError] = useState(false);
  const [floorRetry, setFloorRetry] = useState(0);
  const [contextVersion, setContextVersion] = useState(0);
  const animationRef = useRef(0);
  const frameTimeRef = useRef(0);
  const cutYRef = useRef(SEGMENTS.map(() => CLOSED_CUT_Y));
  const displayedFloorRef = useRef<FloorSelection | null>(null);
  const outgoingFloorRef = useRef<FloorSelection | null>(null);
  const reducedMotionRef = useRef(false);
  const locRef = useRef<{ pos: number; normal: number; color: number; u: Record<string, WebGLUniformLocation | null> } | null>(null);
  const lineLocRef = useRef<{ pos: number; u: Record<string, WebGLUniformLocation | null> } | null>(null);

  const scheduleRef = useRef<() => void>(() => {});

  const uploadGroup = useCallback((g: PackedGroup) => {
    const gl = glRef.current;
    if (!gl) return;
    const existing = groupMeshesRef.current.get(g.name);
    if (existing) {
      existing.forEach((m) => { if (m.vbo) gl.deleteBuffer(m.vbo); if (m.ibo) gl.deleteBuffer(m.ibo); });
    }
    const gpuList: GpuMesh[] = [];
    for (const b of g.batches) {
      const vbo = gl.createBuffer();
      gl.bindBuffer(gl.ARRAY_BUFFER, vbo);
      gl.bufferData(gl.ARRAY_BUFFER, b.verts, gl.STATIC_DRAW);
      const ibo = gl.createBuffer();
      gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, ibo);
      gl.bufferData(gl.ELEMENT_ARRAY_BUFFER, b.indices, gl.STATIC_DRAW);
      gpuList.push({ vbo, ibo, count: b.indices.byteLength / 2, ox: Math.round(g.ox * 100), oy: Math.round(g.oy * 100), oz: Math.round(g.oz * 100) });
    }
    groupMeshesRef.current.set(g.name, gpuList);
  }, []);

  useEffect(() => {
    setFloorError(false);
    setFloorLoading(false);
    if (!modelReady || selectedSeg === null || selectedFloor === null) return;
    const key = floorKey(selectedSeg, selectedFloor);
    const meshes = groupMeshesRef.current;
    const cached = meshes.get(key);
    let active = true;
    let warmup: number | undefined;
    const ready = () => {
      scheduleRef.current();
      warmup = window.setTimeout(() => prefetchFloors(selectedSeg, selectedFloor), 160);
    };
    if (cached) {
      meshes.delete(key);
      meshes.set(key, cached);
      ready();
    } else {
      // Skip loading flashes for a decoded floor, but keep the last scene visible on a slow link.
      const pending = window.setTimeout(() => setFloorLoading(true), 120);
      void loadFloor(selectedSeg, selectedFloor).then((groups) => {
        const gl = glRef.current;
        if (!active || !gl || gl.isContextLost()) return;
        groups.forEach(uploadGroup);
        const visible = displayedFloorRef.current;
        const outgoing = outgoingFloorRef.current;
        for (const [name, list] of meshes) {
          if (meshes.size <= SHELL_GROUPS.length + 5) break;
          if (!name.startsWith("int_") || name === key ||
              (visible && name === floorKey(visible.seg, visible.floor)) ||
              (outgoing && name === floorKey(outgoing.seg, outgoing.floor))) continue;
          list.forEach(({ vbo, ibo }) => { gl.deleteBuffer(vbo); gl.deleteBuffer(ibo); });
          meshes.delete(name);
        }
        ready();
      }).catch(() => {
        if (active) setFloorError(true);
      }).finally(() => {
        window.clearTimeout(pending);
        if (active) setFloorLoading(false);
      });
      return () => {
        active = false;
        window.clearTimeout(pending);
        window.clearTimeout(warmup);
      };
    }
    return () => window.clearTimeout(warmup);
  }, [selectedSeg, selectedFloor, modelReady, floorRetry, contextVersion, uploadGroup]);

  const stateRef = useRef({ selectedSeg, selectedFloor });
  stateRef.current = { selectedSeg, selectedFloor };

  const [hoveredCamId, setHoveredCamId] = useState<string | null>(null);
  useEffect(() => setHoveredCamId(null), [selectedSeg, selectedFloor]);
  const hoverRef = useRef<string | null>(null);
  hoverRef.current = hoveredCamId;

  const activeBoxes = useMemo(() => {
    if (selectedSeg === null || selectedFloor === null) return [] as RoomBox[];
    const key = `${SEGMENTS[selectedSeg].prefix}${FLOOR_LABELS[selectedFloor - 1]}`;
    const cams: DssCamLike[] = floorGroups.get(key)?.cameras || [];
    // Only one camera can be hit per room. Keep unplaced and overlapping ones in the rail.
    const bays = new Set<number>();
    return roomBoxesForFloor(selectedSeg, selectedFloor, cams).filter(({ bay }) => {
      if (!bay || bays.has(bay)) return false;
      bays.add(bay);
      return true;
    });
  }, [floorGroups, selectedSeg, selectedFloor]);
  const activeBoxesRef = useRef<RoomBox[]>(activeBoxes);
  activeBoxesRef.current = activeBoxes;

  const drawFrame = useCallback((now: number) => {
    const canvas = canvasRef.current;
    const gl = glRef.current;
    const program = programRef.current;
    const lineProgram = lineProgramRef.current;
    animationRef.current = 0;
    if (!canvas || !gl || gl.isContextLost() || !program || groupMeshesRef.current.size === 0) return;

    const cssW = canvas.clientWidth;
    const cssH = canvas.clientHeight;
    if (!cssW || !cssH) return;
    const dpr = Math.min(window.devicePixelRatio || 1, 2, Math.sqrt(2_000_000 / (cssW * cssH)));
    const w = Math.max(1, Math.round(cssW * dpr));
    const h = Math.max(1, Math.round(cssH * dpr));
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }

    const meshes = groupMeshesRef.current;
    const { selectedSeg, selectedFloor } = stateRef.current;
    const previous = displayedFloorRef.current;
    // Don't cut open an empty shell while the requested room mesh is loading or failed.
    if (selectedSeg === null || selectedFloor === null) {
      displayedFloorRef.current = null;
    } else if (meshes.has(floorKey(selectedSeg, selectedFloor)) &&
      (previous?.seg !== selectedSeg || previous.floor !== selectedFloor)) {
      displayedFloorRef.current = { seg: selectedSeg, floor: selectedFloor };
    }
    const displayed = displayedFloorRef.current;
    if (displayed !== previous) {
      outgoingFloorRef.current = previous;
      if (!displayed) {
        targetCamRef.current = { ...DEFAULT_VIEW };
      } else if (previous && previous.seg === displayed.seg) {
        // Same segment floor switch keeps the user's pan/angle/zoom, only follows storey height.
        const next = FOCUS_VIEW(displayed.seg, displayed.floor);
        targetCamRef.current = { ...targetCamRef.current, targetY: next.targetY };
      } else {
        targetCamRef.current = FOCUS_VIEW(displayed.seg, displayed.floor);
      }
    }

    const elapsed = frameTimeRef.current ? Math.min(50, now - frameTimeRef.current) : 16;
    const motion = reducedMotionRef.current ? 1 : 1 - Math.exp(-elapsed / 55);
    let settled = true;
    const approach = (current: number, target: number, tolerance: number) => {
      if (motion === 1 || Math.abs(target - current) <= tolerance) return target;
      settled = false;
      return current + (target - current) * motion;
    };
    const cam = camRef.current;
    const target = targetCamRef.current;
    for (const key of ["yaw", "pitch", "targetX", "targetY", "targetZ", "span"] as const) {
      cam[key] = approach(cam[key], target[key], key === "yaw" || key === "pitch" ? 0.002 : 0.05);
    }
    const cutY = cutYRef.current;
    for (const seg of SEGMENTS) {
      const height = displayed?.seg === seg.segIndex ? FLOOR_CUT_Y[displayed.floor - 1] : CLOSED_CUT_Y;
      cutY[seg.segIndex] = approach(cutY[seg.segIndex], height, 0.025);
    }
    if (settled) outgoingFloorRef.current = null;
    frameTimeRef.current = settled ? 0 : now;

    const { fwd, right, up } = cameraBasis(cam);
    const camPos = [cam.targetX, cam.targetY, cam.targetZ];

    gl.viewport(0, 0, w, h);
    gl.clearColor(0, 0, 0, 0);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.enable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);

    gl.useProgram(program);
    if (!locRef.current) {
      const u: Record<string, WebGLUniformLocation | null> = {};
      for (const name of ["uOrigin", "uViewport", "uCamPos", "uRight", "uUp", "uFwd", "uScale", "uLight", "uClipY", "uGlowMin", "uGlowMax", "uDepthBias", "uGlowMode"]) {
        u[name] = gl.getUniformLocation(program, name);
      }
      locRef.current = {
        pos: gl.getAttribLocation(program, "aPos"),
        normal: gl.getAttribLocation(program, "aNormal"),
        color: gl.getAttribLocation(program, "aColor"),
        u,
      };
    }
    const locPos = locRef.current.pos;
    const locNormal = locRef.current.normal;
    const locColor = locRef.current.color;
    const uOrigin = locRef.current.u.uOrigin;
    const uViewport = locRef.current.u.uViewport;
    const uCamPos = locRef.current.u.uCamPos;
    const uRight = locRef.current.u.uRight;
    const uUp = locRef.current.u.uUp;
    const uFwd = locRef.current.u.uFwd;
    const uScale = locRef.current.u.uScale;
    const uLight = locRef.current.u.uLight;
    const uClipY = locRef.current.u.uClipY;
    const uGlowMin = locRef.current.u.uGlowMin;
    const uGlowMax = locRef.current.u.uGlowMax;
    const uDepthBias = locRef.current.u.uDepthBias;
    const uGlowMode = locRef.current.u.uGlowMode;

    const scale = viewScale(cam, w, h);
    gl.uniform4f(uViewport, w, h, 0, 0);
    gl.uniform3fv(uCamPos, camPos);
    gl.uniform3fv(uRight, right);
    gl.uniform3fv(uUp, up);
    gl.uniform3fv(uFwd, fwd);
    gl.uniform1f(uScale, scale);
    gl.uniform3fv(uLight, normalize3([0.45, 0.85, 0.35]));
    const drawGroup = (name: string, height: number, depthBias: number, glow?: RoomBox) => {
      const list = meshes.get(name);
      if (!list) return;
      gl.uniform1f(uClipY, height);
      gl.uniform1f(uDepthBias, depthBias);
      gl.uniform1f(uGlowMode, glow ? 1 : 0);
      if (glow) {
        gl.uniform3fv(uGlowMin, glow.min);
        gl.uniform3fv(uGlowMax, glow.max);
      }
      for (const m of list) {
        if (!m.vbo || !m.ibo || m.count === 0) continue;
        gl.bindBuffer(gl.ARRAY_BUFFER, m.vbo);
        gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, m.ibo);
        gl.enableVertexAttribArray(locPos);
        gl.vertexAttribPointer(locPos, 3, gl.SHORT, false, 12, 0);
        if (locNormal >= 0) {
          gl.enableVertexAttribArray(locNormal);
          gl.vertexAttribPointer(locNormal, 3, gl.UNSIGNED_BYTE, false, 12, 6);
        }
        if (locColor >= 0) {
          gl.enableVertexAttribArray(locColor);
          gl.vertexAttribPointer(locColor, 3, gl.UNSIGNED_BYTE, true, 12, 9);
        }
        gl.uniform3f(uOrigin, m.ox, m.oy, m.oz);
        gl.drawElements(gl.TRIANGLES, m.count, gl.UNSIGNED_SHORT, 0);
      }
    };

    // Separate coplanar surfaces by less than one QSCN grid step (1 cm).
    // Leave back faces enabled: the site and cutaway contain single-sided planes.
    drawGroup("campus_shell", CLOSED_CUT_Y, 0.008);
    INTERIOR_KEYS.forEach((key, seg) => drawGroup(`shell_${key}`, cutY[seg], 0.004));
    const outgoing = outgoingFloorRef.current;
    if (outgoing) drawGroup(floorKey(outgoing.seg, outgoing.floor), cutY[outgoing.seg], 0);
    const focused = displayed && displayed.seg === selectedSeg && displayed.floor === selectedFloor;
    const boxes = focused ? activeBoxesRef.current : [];
    const hoverBox = boxes.find((box) => box.camId === hoverRef.current);
    if (displayed) drawGroup(floorKey(displayed.seg, displayed.floor), cutY[displayed.seg], 0, hoverBox);

    if (displayed && cutY[displayed.seg] < 22.87 && lineProgram && lineBufRef.current) {
      gl.useProgram(lineProgram);
      gl.bindBuffer(gl.ARRAY_BUFFER, lineBufRef.current);
      if (!lineLocRef.current) {
        const u: Record<string, WebGLUniformLocation | null> = {};
        for (const name of ["uOrigin", "uSize", "uViewport", "uCamPos", "uRight", "uUp", "uFwd", "uScale", "uColor"]) {
          u[name] = gl.getUniformLocation(lineProgram, name);
        }
        lineLocRef.current = { pos: gl.getAttribLocation(lineProgram, "aPos"), u };
      }
      const { pos, u } = lineLocRef.current;
      gl.enableVertexAttribArray(pos);
      gl.vertexAttribPointer(pos, 3, gl.FLOAT, false, 12, 0);
      gl.uniform4f(u.uViewport, w, h, 0, 0);
      gl.uniform3fv(u.uCamPos, camPos);
      gl.uniform3fv(u.uRight, right);
      gl.uniform3fv(u.uUp, up);
      gl.uniform3fv(u.uFwd, fwd);
      gl.uniform1f(u.uScale, scale);
      gl.enable(gl.BLEND);
      gl.blendFuncSeparate(gl.SRC_ALPHA, gl.ONE_MINUS_SRC_ALPHA, gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
      gl.depthMask(false);
      const seg = SEGMENTS[displayed.seg];
      const height = cutY[displayed.seg];
      gl.uniform3f(u.uOrigin, -72.15, height + 0.05, Math.min(seg.northZ, seg.southZ));
      gl.uniform3f(u.uSize, 42.3, 0, Math.abs(seg.northZ - seg.southZ));
      gl.uniform4f(u.uColor, 0.24, 0.24, 0.26, 0.75);
      gl.drawArrays(gl.LINE_LOOP, 0, 4);
      for (const box of boxes) {
        const selected = pickRef.current.selected?.has(box.camId);
        if (!selected && box !== hoverBox) continue;
        const [x, y, z] = box.min;
        if (height <= y) continue;
        gl.uniform3fv(u.uOrigin, box.min);
        gl.uniform3f(u.uSize, box.max[0] - x, Math.min(box.max[1], height) - y, box.max[2] - z);
        if (selected) gl.uniform4f(u.uColor, 0.05, 0.05, 0.06, 0.25);
        else gl.uniform4f(u.uColor, 1, 1, 1, 0.15);
        gl.drawArrays(gl.TRIANGLES, 4, BOX_QUADS.length * 6);
        gl.uniform4f(u.uColor, 0.05, 0.05, 0.06, 0.95);
        gl.drawArrays(gl.LINES, 4 + BOX_QUADS.length * 6, BOX_EDGES.length * 2);
      }
      gl.depthMask(true);
      gl.disable(gl.BLEND);
    }

    // Move the three labels with the exact same frame, without re-rendering React on drag.
    for (const seg of SEGMENTS) {
      const label = labelsRef.current[seg.segIndex];
      if (!label) continue;
      const [x, y] = projectPoint([seg.centerX, 24.5, seg.centerZ], cam, cssW, cssH);
      label.style.transform = `translate3d(${x}px, ${y}px, 0) translate(-50%, -50%)`;
    }

    if (!settled) scheduleRef.current();
  }, []);

  const scheduleDraw = useCallback(() => {
    if (!animationRef.current) animationRef.current = window.requestAnimationFrame(drawFrame);
  }, [drawFrame]);
  scheduleRef.current = scheduleDraw;

  useEffect(() => {
    scheduleDraw();
  }, [selectedSeg, selectedFloor, floorGroups, selectedCams, hoveredCamId, modelReady, scheduleDraw]);

  useEffect(() => {
    const query = window.matchMedia("(prefers-reduced-motion: reduce)");
    const syncMotion = () => {
      reducedMotionRef.current = query.matches;
      scheduleDraw();
    };
    syncMotion();
    query.addEventListener("change", syncMotion);
    return () => query.removeEventListener("change", syncMotion);
  }, [scheduleDraw]);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    setGlError(null);
    const gl = (canvas.getContext("webgl", { antialias: true, alpha: true }) ||
      canvas.getContext("experimental-webgl")) as WebGLRenderingContext | null;
    if (!gl) {
      setGlError("当前浏览器不支持 3D，请切换到「楼层」或「分组」。");
      return;
    }
    glRef.current = gl;
    const program = createProgram(gl, VS, FS);
    const lineProgram = createProgram(gl, LINE_VS, LINE_FS);
    if (!program || !lineProgram) {
      setGlError("3D 初始化失败，请切换到「楼层」或「分组」。");
      return;
    }
    programRef.current = program;
    lineProgramRef.current = lineProgram;
    lineBufRef.current = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, lineBufRef.current);
    gl.bufferData(gl.ARRAY_BUFFER, OVERLAY_VERTICES, gl.STATIC_DRAW);

    let disposed = false;
    setModelReady(false);
    void loadCampusMesh(campusShellUrl, SHELL_GROUPS)
      .then((groups) => {
        if (disposed || gl.isContextLost()) return;
        groups.forEach(uploadGroup);
        setModelReady(true);
        scheduleDraw();
      })
      .catch(() => {
        if (!disposed) setGlError("楼体模型加载失败，请重试或切换到「楼层」。");
      });

    const resize = new ResizeObserver(scheduleDraw);
    resize.observe(canvas);
    const onContextLost = (e: Event) => {
      e.preventDefault();
      disposed = true;
      setModelReady(false);
      setGlError("3D 渲染暂时中断，正在等待浏览器恢复。");
    };
    const onContextRestored = () => setContextVersion((v) => v + 1);
    canvas.addEventListener("webglcontextlost", onContextLost);
    canvas.addEventListener("webglcontextrestored", onContextRestored);

    let drag: { x: number; y: number; yaw: number; pitch: number; mode: "orbit" | "pan"; moved: boolean } | null = null;
    let pinch: { dist: number; span: number; midX: number; midY: number; targetX: number; targetY: number; targetZ: number } | null = null;

    const applyPan = (dxPx: number, dyPx: number) => {
      const canvasEl = canvasRef.current;
      if (!canvasEl) return;
      const scale = viewScale(targetCamRef.current, canvasEl.clientWidth, canvasEl.clientHeight) || 1;
      const { right, up } = cameraBasis(targetCamRef.current);
      const wx = -dxPx / scale;
      const wy = dyPx / scale;
      const t = targetCamRef.current;
      t.targetX = Math.max(-150, Math.min(30, t.targetX + right[0] * wx + up[0] * wy));
      t.targetY = Math.max(0.5, Math.min(42, t.targetY + right[1] * wx + up[1] * wy));
      t.targetZ = Math.max(-240, Math.min(-20, t.targetZ + right[2] * wx + up[2] * wy));
    };

    const pickRoom = (px: number, py: number, w: number, h: number): string | null => {
      const disp = displayedFloorRef.current;
      if (!disp || disp.seg !== stateRef.current.selectedSeg || disp.floor !== stateRef.current.selectedFloor) return null;
      const cut = cutYRef.current[disp.seg];
      if (Math.abs(cut - FLOOR_CUT_Y[disp.floor - 1]) > 0.3) return null;
      const { origin, dir } = unprojectRay(px, py, camRef.current, w, h);
      const hit = roomBoxAtRay(activeBoxesRef.current, origin, dir);
      return hit ? hit.box.camId : null;
    };

    const onPointerDown = (e: PointerEvent) => {
      const panMode = e.button === 1 || e.button === 2 || e.shiftKey;
      drag = {
        x: e.clientX,
        y: e.clientY,
        yaw: targetCamRef.current.yaw,
        pitch: targetCamRef.current.pitch,
        mode: panMode ? "pan" : "orbit",
        moved: false,
      };
      try {
        canvas.setPointerCapture(e.pointerId);
      } catch {
        /* ignore */
      }
    };
    const onPointerMove = (e: PointerEvent) => {
      if (drag) {
        const dx = e.clientX - drag.x;
        const dy = e.clientY - drag.y;
        if (Math.hypot(dx, dy) > 5) drag.moved = true;
        if (drag.moved) {
          if (drag.mode === "pan" || e.shiftKey || e.buttons === 2 || e.buttons === 4) {
            applyPan(dx, dy);
            drag.x = e.clientX;
            drag.y = e.clientY;
          } else {
            targetCamRef.current.yaw = drag.yaw - dx * 0.006;
            targetCamRef.current.pitch = Math.max(0.08, Math.min(1.45, drag.pitch + dy * 0.005));
          }
          if (hoverRef.current !== null) setHoveredCamId(null);
          scheduleDraw();
          return;
        }
      }
      if (e.pointerType === "mouse") {
        const rect = canvas.getBoundingClientRect();
        const id = pickRoom(e.clientX - rect.left, e.clientY - rect.top, rect.width, rect.height);
        if (hoverRef.current !== id) {
          setHoveredCamId(id);
          canvas.style.cursor = id ? "pointer" : "grab";
        }
      }
    };
    const onPointerLeave = () => {
      if (!drag && hoverRef.current !== null) setHoveredCamId(null);
    };
    const onContextMenu = (e: Event) => e.preventDefault();
    const onPointerUp = (e: PointerEvent) => {
      if (!drag) return;
      const wasMoved = drag.moved || drag.mode === "pan";
      drag = null;
      if (wasMoved) return;

      const rect = canvas.getBoundingClientRect();
      const px = e.clientX - rect.left;
      const py = e.clientY - rect.top;

      const { selectedSeg: selSeg, selectedFloor: selFloor } = stateRef.current;
      const { origin, dir } = unprojectRay(px, py, camRef.current, rect.width, rect.height);

      // Clicking directly on a room inside the open cutaway opens that camera
      // (or toggles it in recording multi-select mode).
      const roomId = pickRoom(px, py, rect.width, rect.height);
      if (roomId) {
        const pick = pickRef.current;
        if (pick.selected && pick.toggle) pick.toggle(roomId);
        else onOpenCamera(roomId);
        return;
      }

      let bestT = Infinity;
      let hitFloor: { segIndex: number; floor: number } | null = null;
      let hitSegOnly: number | null = null;

      for (const seg of SEGMENTS) {
        const zMin = Math.min(seg.northZ, seg.southZ);
        const zMax = Math.max(seg.northZ, seg.southZ);
        const height = cutYRef.current[seg.segIndex];
        for (let f = 0; f < FLOOR_BAND_Y.length; f++) {
          const band = FLOOR_BAND_Y[f];
          if (height < band[0]) break;
          const yTop = Math.min(height, band[1]);
          const t = rayBox(origin, dir, [-72.2, band[0], zMin - 0.3], [-29.8, yTop, zMax + 0.3]);
          if (t !== null && t < bestT) {
            bestT = t;
            hitFloor = { segIndex: seg.segIndex, floor: f + 1 };
          }
        }
        const roofT = height < 20.2 ? null
          : rayBox(origin, dir, [-73, 20.2, zMin - 2.5], [-28, Math.min(height, 22.87), zMax + 2.5]);
        if (roofT !== null && roofT < bestT) {
          hitFloor = null;
          bestT = roofT;
          hitSegOnly = seg.segIndex;
        }
      }
      if (hitFloor) {
        onSelectFloor(hitFloor.segIndex, hitFloor.floor);
        return;
      }
      if (hitSegOnly !== null) {
        const nextF = selSeg === hitSegOnly && selFloor ? selFloor : 1;
        onSelectFloor(hitSegOnly, nextF);
        return;
      }

      if (selSeg !== null && selFloor !== null) {
        onSelectFloor(-1, -1);
      }
    };
    const onDblClick = (e: MouseEvent) => {
      const rect = canvas.getBoundingClientRect();
      const { origin, dir } = unprojectRay(e.clientX - rect.left, e.clientY - rect.top, camRef.current, rect.width, rect.height);
      const disp = displayedFloorRef.current;
      const planeY = disp ? FLOOR_ELEVATIONS[disp.floor - 1] + 1.2 : camRef.current.targetY;
      if (Math.abs(dir[1]) > 1e-4) {
        const t = (planeY - origin[1]) / dir[1];
        if (t > 0 && t < 800) {
          targetCamRef.current.targetX = Math.max(-150, Math.min(30, origin[0] + dir[0] * t));
          targetCamRef.current.targetZ = Math.max(-240, Math.min(-20, origin[2] + dir[2] * t));
        }
      }
      scheduleDraw();
    };
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const rect = canvas.getBoundingClientRect();
      const factor = e.deltaY > 0 ? 1.1 : 0.9;
      const t = targetCamRef.current;
      const oldSpan = t.span;
      const nextSpan = Math.max(10, Math.min(260, oldSpan * factor));
      // Zoom toward cursor: anchor world point under pointer stays put on screen.
      const { right, up } = cameraBasis(t);
      const scale = viewScale(t, rect.width, rect.height) || 1;
      const u = (e.clientX - rect.left - rect.width * 0.5) / scale;
      const v = (rect.height * 0.5 - (e.clientY - rect.top)) / scale;
      const k = 1 - nextSpan / oldSpan;
      t.targetX += right[0] * u * k + up[0] * v * k;
      t.targetY = Math.max(0.5, Math.min(42, t.targetY + (right[1] * u + up[1] * v) * k));
      t.targetZ += right[2] * u * k + up[2] * v * k;
      t.span = nextSpan;
      scheduleDraw();
    };
    const onTouchStart = (e: TouchEvent) => {
      if (e.touches.length === 2) {
        const a = e.touches[0];
        const b = e.touches[1];
        pinch = {
          dist: Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1,
          span: targetCamRef.current.span,
          midX: (a.clientX + b.clientX) * 0.5,
          midY: (a.clientY + b.clientY) * 0.5,
          targetX: targetCamRef.current.targetX,
          targetY: targetCamRef.current.targetY,
          targetZ: targetCamRef.current.targetZ,
        };
        drag = null;
      }
    };
    const onTouchMove = (e: TouchEvent) => {
      if (e.touches.length === 2 && pinch) {
        e.preventDefault();
        const a = e.touches[0];
        const b = e.touches[1];
        const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1;
        const midX = (a.clientX + b.clientX) * 0.5;
        const midY = (a.clientY + b.clientY) * 0.5;
        targetCamRef.current.span = Math.max(12, Math.min(260, (pinch.span * pinch.dist) / d));
        targetCamRef.current.targetX = pinch.targetX;
        targetCamRef.current.targetY = pinch.targetY;
        targetCamRef.current.targetZ = pinch.targetZ;
        applyPan(midX - pinch.midX, midY - pinch.midY);
        scheduleDraw();
      }
    };
    const onTouchEnd = (e: TouchEvent) => {
      if (e.touches.length < 2) pinch = null;
    };

    canvas.addEventListener("pointerdown", onPointerDown);
    canvas.addEventListener("pointermove", onPointerMove);
    canvas.addEventListener("pointerleave", onPointerLeave);
    canvas.addEventListener("contextmenu", onContextMenu);
    const cancelDrag = () => { drag = null; };
    canvas.addEventListener("pointerup", onPointerUp);
    canvas.addEventListener("pointercancel", cancelDrag);
    canvas.addEventListener("dblclick", onDblClick);
    canvas.addEventListener("wheel", onWheel, { passive: false });
    canvas.addEventListener("touchstart", onTouchStart, { passive: true });
    canvas.addEventListener("touchmove", onTouchMove, { passive: false });
    canvas.addEventListener("touchend", onTouchEnd);

    return () => {
      disposed = true;
      window.cancelAnimationFrame(animationRef.current);
      animationRef.current = 0;
      resize.disconnect();
      canvas.removeEventListener("webglcontextlost", onContextLost);
      canvas.removeEventListener("webglcontextrestored", onContextRestored);
      canvas.removeEventListener("pointercancel", cancelDrag);
      canvas.removeEventListener("pointerdown", onPointerDown);
      canvas.removeEventListener("pointermove", onPointerMove);
      canvas.removeEventListener("pointerleave", onPointerLeave);
      canvas.removeEventListener("contextmenu", onContextMenu);
      canvas.removeEventListener("pointerup", onPointerUp);
      canvas.removeEventListener("dblclick", onDblClick);
      canvas.removeEventListener("wheel", onWheel);
      canvas.removeEventListener("touchstart", onTouchStart);
      canvas.removeEventListener("touchmove", onTouchMove);
      canvas.removeEventListener("touchend", onTouchEnd);
      groupMeshesRef.current.forEach((list) => {
        list.forEach((m) => {
          if (m.vbo) gl.deleteBuffer(m.vbo);
          if (m.ibo) gl.deleteBuffer(m.ibo);
        });
      });
      groupMeshesRef.current.clear();
      displayedFloorRef.current = null;
      outgoingFloorRef.current = null;
      cutYRef.current.fill(CLOSED_CUT_Y);
      frameTimeRef.current = 0;
      if (lineBufRef.current) gl.deleteBuffer(lineBufRef.current);
      if (programRef.current) gl.deleteProgram(programRef.current);
      if (lineProgramRef.current) gl.deleteProgram(lineProgramRef.current);
      glRef.current = null;
      programRef.current = null;
      lineProgramRef.current = null;
      lineBufRef.current = null;
      locRef.current = null;
      lineLocRef.current = null;
    };
  }, [contextVersion, onOpenCamera, onSelectFloor, scheduleDraw, uploadGroup]);

  const zoomBy = (factor: number) => {
    targetCamRef.current.span = Math.max(10, Math.min(260, targetCamRef.current.span * factor));
    scheduleDraw();
  };

  const resetView = () => {
    const floor = displayedFloorRef.current;
    targetCamRef.current = floor ? FOCUS_VIEW(floor.seg, floor.floor) : { ...DEFAULT_VIEW };
    scheduleDraw();
  };

  const backToOverview = () => {
    onSelectFloor(-1, -1);
    targetCamRef.current = { ...DEFAULT_VIEW };
    scheduleDraw();
  };

  const activeFloorCams = selectedSeg !== null && selectedFloor !== null
    ? floorGroups.get(`${SEGMENTS[selectedSeg].prefix}${FLOOR_LABELS[selectedFloor - 1]}`)?.cameras ?? []
    : [];
  const hovered = activeFloorCams.find((cam) => cam.id === hoveredCamId);
  const picked = activeFloorCams.filter((cam) => selectedCams?.has(cam.id));
  const modelUnavailable = Boolean(glError || floorError);
  const roomIds = new Set(activeBoxes.map((box) => box.camId));
  const otherCams = modelUnavailable ? activeFloorCams : activeFloorCams.filter((cam) => !roomIds.has(cam.id));
  const roomTasks = activeFloorCams.filter((cam) => roomIds.has(cam.id) && running?.has(cam.id));
  const taskLabel = (id: string) => running?.get(id)?.scheduled ? "已预约" : "录制中";

  return (
    <div className="relative w-full overflow-hidden rounded-xl border border-border bg-card select-none lg:min-h-[340px] lg:flex-1">
      <div className="grid min-w-0 lg:absolute lg:inset-0 lg:grid-cols-[minmax(0,1fr)_272px] lg:grid-rows-[minmax(0,1fr)]">
        <div className="relative h-[360px] w-full min-w-0 overflow-hidden bg-muted sm:h-[480px] lg:h-full lg:min-h-0">
          <canvas ref={canvasRef} className="block h-full w-full touch-none" style={{ touchAction: "none", cursor: hoveredCamId ? "pointer" : "grab" }} />

          {hovered && !floorLoading && !modelUnavailable ? (
            <div className="pointer-events-none absolute top-3 left-3 max-w-[calc(100%-5rem)] truncate rounded-md bg-card px-3 py-1.5 text-sm shadow-sm">
              {shortCamName(hovered)}
              {running?.has(hovered.id) ? ` · ${taskLabel(hovered.id)}` : ""}
              {selectedCams?.has(hovered.id) ? " · 已选" : ""}
            </div>
          ) : null}
          <div className="absolute top-3 right-3 flex flex-col gap-1.5">
            <Button variant="outline" size="icon" aria-label="放大视角" onClick={() => zoomBy(0.8)}><Plus /></Button>
            <Button variant="outline" size="icon" aria-label="缩小视角" onClick={() => zoomBy(1.25)}><Minus /></Button>
            <Button variant="outline" size="icon" aria-label="复位视角" onClick={resetView} title="复位视角与中心"><RotateCcw /></Button>
          </div>

          {!glError && modelReady && selectedFloor === null ? SEGMENTS.map((seg) => {
            const count = FLOOR_LABELS.reduce((n, label) => n + (floorGroups.get(seg.prefix + label)?.cameras.length ?? 0), 0);
            return (
              <button
                key={seg.prefix}
                ref={(node) => { labelsRef.current[seg.segIndex] = node; }}
                type="button"
                onClick={() => onSelectFloor(seg.segIndex, 1)}
                className="absolute top-0 left-0 flex items-center gap-2 rounded-md border border-border bg-card px-2.5 py-1 text-sm font-medium whitespace-nowrap shadow-sm hover:bg-accent"
              >
                {seg.prefix}<span className="text-xs text-muted-foreground">{count} 路</span>
              </button>
            );
          }) : null}

          {glError ? (
            <div className="absolute inset-x-4 bottom-4 flex flex-wrap items-center justify-center gap-2 rounded-md border border-border bg-background p-3 text-xs" role="status">
              {glError}
              {!glRef.current?.isContextLost() ? <Button size="sm" variant="outline" onClick={() => setContextVersion((v) => v + 1)}>重试模型</Button> : null}
            </div>
          ) : null}
          {!modelReady && !glError ? (
            <div className="absolute inset-0 flex items-center justify-center text-sm text-muted-foreground">正在加载教学楼 3D 模型…</div>
          ) : null}
          {modelReady && floorError ? (
            <div className="absolute bottom-8 left-3 flex items-center gap-2 rounded-md border border-border bg-background p-2 text-xs" role="status">
              本层室内模型加载失败
              <Button size="xs" variant="outline" onClick={() => setFloorRetry((v) => v + 1)}>重新加载</Button>
            </div>
          ) : null}
          {modelReady && floorLoading && selectedSeg !== null && selectedFloor !== null ? (
            <div className="pointer-events-none absolute top-3 left-3 rounded-md bg-card px-3 py-1.5 text-sm shadow-sm">
              正在加载本层…
            </div>
          ) : null}
        </div>

        <aside className="flex min-h-0 min-w-0 flex-col gap-3 border-t border-border bg-card p-3 lg:overflow-y-auto lg:border-t-0 lg:border-l">
          <div className="flex items-center justify-between gap-2">
            <h3 className="text-base font-semibold">楼层导览</h3>
            <Button size="sm" variant="outline" onClick={backToOverview} disabled={selectedSeg === null}>全景</Button>
          </div>
          <div className="grid gap-2">
            {SEGMENTS.map((seg) => (
              <div key={seg.prefix} className="grid grid-cols-[2.25rem_repeat(5,minmax(0,1fr))] items-center gap-1">
                <span className="text-sm font-medium">{seg.prefix}</span>
                {FLOOR_SHORT_LABELS.map((label, i) => {
                  const active = selectedSeg === seg.segIndex && selectedFloor === i + 1;
                  const count = floorGroups.get(seg.prefix + FLOOR_LABELS[i])?.cameras.length ?? 0;
                  return (
                    <Button
                      key={label} size="sm" variant={active ? "default" : count ? "secondary" : "ghost"}
                      className="min-w-0 px-0" aria-pressed={active}
                      aria-label={`${seg.prefix} ${label}，${count} 路`} title={`${count} 路`}
                      onClick={() => onSelectFloor(seg.segIndex, i + 1)}
                    >{label}</Button>
                  );
                })}
              </div>
            ))}
          </div>
          {selectedSeg !== null && selectedFloor !== null ? (
            <section className="flex min-w-0 flex-col gap-2 border-t border-border pt-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h4 className="tnum text-sm font-medium" aria-live="polite">
                  {SEGMENTS[selectedSeg].prefix} {FLOOR_SHORT_LABELS[selectedFloor - 1]}
                  {pickMode ? ` · 已选 ${picked.length}/${activeFloorCams.length}` : ` · ${activeFloorCams.length} 路`}
                </h4>
                {onToggleFloor && activeFloorCams.length > 0 ? (
                  <Button variant="outline" size="sm" onClick={() => onToggleFloor(activeFloorCams.map((cam) => cam.id))}>
                    {picked.length === activeFloorCams.length ? "取消全选" : "全选本层"}
                  </Button>
                ) : null}
              </div>
              {!activeFloorCams.length ? <p className="text-sm text-muted-foreground">本层暂无机位</p> : null}
              {!modelUnavailable && activeBoxes.length > 0 ? (
                <p className="text-sm text-muted-foreground [overflow-wrap:anywhere]">
                  {pickMode ? (picked.length ? `已选：${picked.map((cam) => shortCamName(cam)).join("、")}` : "点选模型中的教室，可多选。") : "点选模型中的教室播放。"}
                </p>
              ) : null}
              {!modelUnavailable && roomTasks.length > 0 ? (
                <p className="text-xs text-muted-foreground [overflow-wrap:anywhere]">
                  {roomTasks.map((cam) => `${shortCamName(cam)} ${taskLabel(cam.id)}`).join("、")}
                </p>
              ) : null}
              {otherCams.length ? (
                <div className="grid min-w-0 gap-1.5">
                  <span className="text-xs text-muted-foreground">{modelUnavailable ? "本层机位" : "其他机位"}</span>
                  {otherCams.map((cam) => {
                    const checked = selectedCams?.has(cam.id);
                    return (
                      <Button
                        key={cam.id} variant={checked ? "default" : "outline"} aria-pressed={checked}
                        className="h-auto min-h-[var(--control-height)] min-w-0 justify-between py-1.5 whitespace-normal"
                        onClick={() => (onToggleCamera ?? onOpenCamera)(cam.id)}
                      >
                        <span className="min-w-0 text-left [overflow-wrap:anywhere]">
                          {shortCamName(cam)}{running?.has(cam.id) ? ` · ${taskLabel(cam.id)}` : ""}
                        </span>
                        {pickMode ? (checked ? "已选" : "选择") : "播放"}
                      </Button>
                    );
                  })}
                </div>
              ) : null}
            </section>
          ) : <p className="text-sm text-muted-foreground">选择楼层查看教室。</p>}
          <details className="mt-auto text-xs text-muted-foreground">
            <summary className="cursor-pointer py-1">视角操作</summary>
            <p>拖动旋转，右键或 Shift 拖动平移，滚轮缩放，双击调整中心。</p>
          </details>
        </aside>
      </div>
    </div>
  );
}
