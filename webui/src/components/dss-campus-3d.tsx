import { useCallback, useEffect, useRef, useState } from "react";
import { Minus, Plus, RotateCcw } from "lucide-react";

import campusShellUrl from "@/assets/campus/campus_shell.bin?url";

const FLOOR_MESH_MODULES = import.meta.glob("@/assets/campus/*.bin", { query: "?url", import: "default", eager: true }) as Record<string, string>;

function floorAssetUrl(segIndex: number, floor: number): string {
  const key = `${INTERIOR_KEYS[segIndex]}_f${floor}.bin`;
  for (const [k, v] of Object.entries(FLOOR_MESH_MODULES)) {
    if (k.endsWith(key)) return v;
  }
  return "";
}
import { Button } from "@/components/ui/button";
import {
  FLOOR_BAND_Y,
  FLOOR_CUT_Y,
  FLOOR_ELEVATIONS,
  FLOOR_LABELS,
  FLOOR_SHORT_LABELS,
  SEGMENTS,
  roomAnchorsForFloor,
  shortCamName,
  type FloorGroup,
} from "@/lib/dss-campus";
import { cn } from "@/lib/utils";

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

interface ProjectedLabel {
  key: string;
  text: string;
  sub: string;
  x: number;
  y: number;
  kind: "segment" | "room" | "public";
  segIndex: number;
  camId?: string;
}

interface DssCampus3DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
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
  targetY: 12 + (FLOOR_ELEVATIONS[floor - 1] - 8.34) * 0.2,
  targetZ: -127 + (SEGMENTS[seg].centerZ + 127) * 0.12,
  span: 154,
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

const VS = `
attribute vec3 aPos;
attribute vec3 aNormal;
attribute vec3 aColor;
uniform vec3 uOrigin;
uniform vec4 uViewport;
uniform vec3 uCamPos;
uniform vec3 uRight;
uniform vec3 uUp;
uniform vec3 uFwd;
uniform float uScale;
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
void main() {
  vec3 world = aPos * 0.01 + uOrigin;
  vWorld = world;
  vNormal = aNormal - vec3(128.0);
  vColor = aColor;
  vec3 rel = world - uCamPos;
  float x = dot(rel, uRight);
  float y = dot(rel, uUp);
  float z = dot(rel, uFwd);
  float halfW = uViewport.x * 0.5;
  float halfH = uViewport.y * 0.5;
  float ndcX = (x * uScale) / halfW;
  float ndcY = (y * uScale) / halfH;
  float ndcZ = (z - 420.0) * 0.0045;
  gl_Position = vec4(ndcX, ndcY, ndcZ, 1.0);
}
`;

const FS = `
precision mediump float;
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
uniform vec3 uLight;
uniform float uClipY;
void main() {
  if (vWorld.y > uClipY) discard;
  vec3 n = normalize(vNormal);
  vec3 nFace = gl_FrontFacing ? n : -n;
  // Cool ambient fill preserves stair and furniture detail on shaded surfaces.
  float sky = 0.5 + 0.5 * nFace.y;
  float sun = max(0.0, dot(nFace, uLight));
  vec3 col = vColor * (mix(vec3(0.59, 0.63, 0.69), vec3(0.82, 0.87, 0.90), sky) + 0.26 * sun);
  gl_FragColor = vec4(col, 1.0);
}
`;

const LINE_VS = `
attribute vec3 aPos;
uniform vec3 uOrigin;
uniform vec4 uViewport;
uniform vec3 uCamPos;
uniform vec3 uRight;
uniform vec3 uUp;
uniform vec3 uFwd;
uniform float uScale;
void main() {
  vec3 world = aPos + uOrigin;
  vec3 rel = world - uCamPos;
  float x = dot(rel, uRight) * uScale;
  float y = dot(rel, uUp) * uScale;
  float z = (dot(rel, uFwd) - 420.0) * 0.0045 - 0.003;
  gl_Position = vec4(x / (uViewport.x * 0.5), y / (uViewport.y * 0.5), z, 1.0);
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

interface PackedGroup {
  name: string;
  batches: Array<{ verts: Uint8Array; indices: Uint8Array }>;
  ox: number;
  oy: number;
  oz: number;
}

/** QSCN v5 vertex layout: int16 × 3, offset normals × 3, RGB × 3. */
function decodeQscnV5(buffer: ArrayBuffer): PackedGroup[] {
  const view = new DataView(buffer);
  if (buffer.byteLength < 12 || view.getUint32(0, false) !== 0x5153434e || view.getUint16(4, true) !== 5) {
    throw new Error("bad QSCN v5 mesh magic");
  }
  const out: PackedGroup[] = [];
  let off = 12;
  const decoder = new TextDecoder("utf-8");

  for (let g = 0; g < view.getUint16(6, true); g++) {
    const nb = view.getUint32(off, true);
    const ox = view.getFloat32(off + 4, true);
    const oy = view.getFloat32(off + 8, true);
    const oz = view.getFloat32(off + 12, true);
    const nameLen = view.getUint8(off + 20);
    const name = decoder.decode(new Uint8Array(buffer, off + 24, nameLen));
    off += 24 + nameLen;

    const batches: PackedGroup["batches"] = [];
    for (let b = 0; b < nb; b++) {
      const nv = view.getUint32(off, true);
      const ni = view.getUint32(off + 4, true);
      off += 8;
      // WebGL reads the packed signed shorts and normalized bytes directly.
      const verts = new Uint8Array(buffer, off, nv * 12);
      off += nv * 12;
      const indices = new Uint8Array(buffer, off, ni * 2);
      off += ni * 2;
      batches.push({ verts, indices });
    }
    out.push({ name, batches, ox, oy, oz });
  }
  return out;
}

export function DssCampus3D({
  floorGroups,
  selectedSeg,
  selectedFloor,
  onSelectFloor,
  onOpenCamera,
}: DssCampus3DProps) {
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const glRef = useRef<WebGLRenderingContext | null>(null);
  const groupMeshesRef = useRef<Map<string, GpuMesh[]>>(new Map());
  const programRef = useRef<WebGLProgram | null>(null);
  const lineProgramRef = useRef<WebGLProgram | null>(null);
  const lineBufRef = useRef<WebGLBuffer | null>(null);

  const camRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const targetCamRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const labelsRef = useRef<ProjectedLabel[]>([]);
  const [labels, setLabels] = useState<ProjectedLabel[]>([]);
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
      gpuList.push({ vbo, ibo, count: b.indices.byteLength / 2, ox: g.ox, oy: g.oy, oz: g.oz });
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
    if (cached) {
      meshes.delete(key);
      meshes.set(key, cached);
      return;
    }

    const ctrl = new AbortController();
    setFloorLoading(true);
    async function loadFloor() {
      const url = floorAssetUrl(selectedSeg!, selectedFloor!);
      if (!url) throw new Error("floor asset missing");
      const response = await fetch(url, { signal: ctrl.signal });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      const data = await response.arrayBuffer();
      const gl = glRef.current;
      if (ctrl.signal.aborted || !gl || gl.isContextLost()) return;
      const groups = decodeQscnV5(data);
      if (!groups.some((group) => group.name === key)) throw new Error("floor mesh mismatch");
      groups.forEach(uploadGroup);
      // Keep three floors in GPU memory, including the floor still on screen.
      const visible = displayedFloorRef.current;
      const visibleKey = visible && floorKey(visible.seg, visible.floor);
      for (const [name, list] of meshes) {
        if (meshes.size <= SHELL_GROUPS.length + 3) break;
        if (!name.startsWith("int_") || name === key || name === visibleKey) continue;
        list.forEach(({ vbo, ibo }) => { gl.deleteBuffer(vbo); gl.deleteBuffer(ibo); });
        meshes.delete(name);
      }
      scheduleRef.current();
    }
    void loadFloor().catch(() => {
      if (!ctrl.signal.aborted) setFloorError(true);
    }).finally(() => {
      if (!ctrl.signal.aborted) setFloorLoading(false);
    });
    return () => ctrl.abort();
  }, [selectedSeg, selectedFloor, modelReady, floorRetry, contextVersion, uploadGroup]);

  const stateRef = useRef({ floorGroups, selectedSeg, selectedFloor });
  stateRef.current = { floorGroups, selectedSeg, selectedFloor };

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
    const { floorGroups, selectedSeg, selectedFloor } = stateRef.current;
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
      targetCamRef.current = displayed ? FOCUS_VIEW(displayed.seg, displayed.floor) : { ...DEFAULT_VIEW };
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
    const camPos: [number, number, number] = [
      cam.targetX - fwd[0] * 420,
      cam.targetY - fwd[1] * 420,
      cam.targetZ - fwd[2] * 420,
    ];

    gl.viewport(0, 0, w, h);
    gl.clearColor(0, 0, 0, 0);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.enable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);

    gl.useProgram(program);
    if (!locRef.current) {
      const u: Record<string, WebGLUniformLocation | null> = {};
      for (const name of ["uOrigin", "uViewport", "uCamPos", "uRight", "uUp", "uFwd", "uScale", "uLight", "uClipY"]) {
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

    const scale = viewScale(cam, w, h);
    gl.uniform4f(uViewport, w, h, 0, 0);
    gl.uniform3fv(uCamPos, camPos);
    gl.uniform3fv(uRight, right);
    gl.uniform3fv(uUp, up);
    gl.uniform3fv(uFwd, fwd);
    gl.uniform1f(uScale, scale);
    gl.uniform3fv(uLight, normalize3([0.45, 0.85, 0.35]));

    const drawGroup = (name: string, height = CLOSED_CUT_Y) => {
      const list = meshes.get(name);
      if (!list) return;
      gl.uniform1f(uClipY, height);
      for (const m of list) {
        if (!m.vbo || !m.ibo || m.count === 0) continue;
        gl.bindBuffer(gl.ARRAY_BUFFER, m.vbo);
        gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, m.ibo);
        gl.enableVertexAttribArray(locPos);
        gl.vertexAttribPointer(locPos, 3, gl.SHORT, false, 12, 0);
        gl.enableVertexAttribArray(locNormal);
        gl.vertexAttribPointer(locNormal, 3, gl.UNSIGNED_BYTE, false, 12, 6);
        gl.enableVertexAttribArray(locColor);
        gl.vertexAttribPointer(locColor, 3, gl.UNSIGNED_BYTE, true, 12, 9);
        gl.uniform3f(uOrigin, m.ox, m.oy, m.oz);
        gl.drawElements(gl.TRIANGLES, m.count, gl.UNSIGNED_SHORT, 0);
      }
    };

    // Draw the ground and connectors without a cut; each building has its own cut height.
    drawGroup("campus_shell");
    INTERIOR_KEYS.forEach((key, seg) => drawGroup(`shell_${key}`, cutY[seg]));
    const outgoing = outgoingFloorRef.current;
    if (outgoing) drawGroup(floorKey(outgoing.seg, outgoing.floor), cutY[outgoing.seg]);
    if (displayed) drawGroup(floorKey(displayed.seg, displayed.floor), cutY[displayed.seg]);

    // Let the accent follow the section plane once it intersects the building.
    if (displayed && cutY[displayed.seg] < 22.87 && lineProgram && lineBufRef.current) {
      const seg = SEGMENTS[displayed.seg];
      const y = cutY[displayed.seg] + 0.05;
      const x0 = -72.15, x1 = -29.85, z0 = Math.min(seg.northZ, seg.southZ), z1 = Math.max(seg.northZ, seg.southZ);
      const corners: Array<[number, number, number]> = [
        [x0, y, z0], [x1, y, z0], [x1, y, z1], [x0, y, z1],
      ];
      const lineVerts: number[] = [];
      for (let i = 0; i < 4; i++) {
        const a = corners[i], b = corners[(i + 1) % 4];
        lineVerts.push(a[0], a[1], a[2], b[0], b[1], b[2]);
      }
      gl.useProgram(lineProgram);
      gl.bindBuffer(gl.ARRAY_BUFFER, lineBufRef.current);
      if (!lineLocRef.current) {
        const u: Record<string, WebGLUniformLocation | null> = {};
        for (const name of ["uOrigin", "uViewport", "uCamPos", "uRight", "uUp", "uFwd", "uScale", "uColor"]) {
          u[name] = gl.getUniformLocation(lineProgram, name);
        }
        lineLocRef.current = { pos: gl.getAttribLocation(lineProgram, "aPos"), u };
      }
      const lPos = lineLocRef.current.pos;
      gl.enableVertexAttribArray(lPos);
      gl.bindBuffer(gl.ARRAY_BUFFER, lineBufRef.current);
      gl.bufferData(gl.ARRAY_BUFFER, new Float32Array(lineVerts), gl.DYNAMIC_DRAW);
      gl.vertexAttribPointer(lPos, 3, gl.FLOAT, false, 12, 0);
      const lu = lineLocRef.current.u;
      gl.uniform3f(lu.uOrigin, 0, 0, 0);
      gl.uniform4f(lu.uViewport, w, h, 0, 0);
      gl.uniform3fv(lu.uCamPos, camPos);
      gl.uniform3fv(lu.uRight, right);
      gl.uniform3fv(lu.uUp, up);
      gl.uniform3fv(lu.uFwd, fwd);
      gl.uniform1f(lu.uScale, scale);
      const ac = seg.accentRgb;
      gl.uniform4f(lu.uColor, ac[0], ac[1], ac[2], 1);
      gl.drawArrays(gl.LINES, 0, lineVerts.length / 3);
    }

    // 3. Projected labels
    const nextLabels: ProjectedLabel[] = [];
    if (!displayed) {
      for (const seg of SEGMENTS) {
        const [px, py] = projectPoint([seg.centerX, 24.5, seg.centerZ], cam, cssW, cssH);
        let gCount = 0;
        for (let f = 1; f <= 5; f++) {
          gCount += floorGroups.get(`${seg.prefix}${FLOOR_LABELS[f - 1]}`)?.cameras.length || 0;
        }
        nextLabels.push({
          key: `seg-${seg.segIndex}`,
          text: seg.prefix,
          sub: `${gCount} 路 · 点选切层`,
          x: px,
          y: py,
          kind: "segment",
          segIndex: seg.segIndex,
        });
      }
    } else if (Math.abs(cutY[displayed.seg] - FLOOR_CUT_Y[displayed.floor - 1]) < 0.25) {
      const { seg: selSeg, floor: selFloor } = displayed;
      const seg = SEGMENTS[selSeg];
      const groupKey = `${seg.prefix}${FLOOR_LABELS[selFloor - 1]}`;
      const cams = floorGroups.get(groupKey)?.cameras || [];
      const anchors = roomAnchorsForFloor(selSeg, selFloor, cams);
      // Sort classroom bays left-to-right in screen space to reduce overlap jitter; place labels slightly above cut plane
      const placed: ProjectedLabel[] = [];
      anchors.forEach((a, i) => {
        const camObj = cams[i];
        if (!camObj) return;
        // Lift label slightly above cut plane so it sits right over its own room
        const labelY = FLOOR_CUT_Y[selFloor - 1] + 0.9;
        const [px, py] = projectPoint([a.x, labelY, a.z], cam, cssW, cssH);
        placed.push({
          key: `room-${a.camId}`,
          text: shortCamName(camObj),
          sub: a.bay > 0 ? `教室 0${a.bay}` : "走廊/公共",
          x: px,
          y: py,
          kind: a.bay > 0 ? "room" : "public",
          segIndex: selSeg,
          camId: a.camId,
        });
      });
      // Simple vertical collision relaxation so labels don't overlap each other
      placed.sort((a, b) => a.x - b.x);
      for (let i = 0; i < placed.length; i++) {
        for (let j = 0; j < i; j++) {
          const dx = Math.abs(placed[i].x - placed[j].x);
          const dy = Math.abs(placed[i].y - placed[j].y);
          if (dx < 76 && dy < 40) {
            placed[i].y = placed[j].y + 38;
          }
        }
      }
      nextLabels.push(...placed);
    }

    // Avoid triggering a React re-render every animation frame when labels are static.
    const prev = labelsRef.current;
    let changed = prev.length !== nextLabels.length;
    if (!changed) {
      for (let i = 0; i < nextLabels.length; i++) {
        const a = prev[i], b = nextLabels[i];
        if (
          a.key !== b.key ||
          a.text !== b.text ||
          a.sub !== b.sub ||
          Math.abs(a.x - b.x) > 1.5 ||
          Math.abs(a.y - b.y) > 1.5
        ) {
          changed = true;
          break;
        }
      }
    }
    if (changed) {
      labelsRef.current = nextLabels;
      setLabels(nextLabels);
    }

    if (!settled) scheduleRef.current();
  }, []);

  const scheduleDraw = useCallback(() => {
    if (!animationRef.current) animationRef.current = window.requestAnimationFrame(drawFrame);
  }, [drawFrame]);
  scheduleRef.current = scheduleDraw;

  useEffect(() => {
    scheduleDraw();
  }, [selectedSeg, selectedFloor, floorGroups, scheduleDraw]);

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
      setGlError("当前浏览器不支持 WebGL，可切换「楼层平面」或「分组卡片」查看监控。");
      return;
    }
    glRef.current = gl;
    const program = createProgram(gl, VS, FS);
    const lineProgram = createProgram(gl, LINE_VS, LINE_FS);
    if (!program || !lineProgram) {
      setGlError("3D 着色器初始化失败，请切换楼层平面或分组卡片。");
      return;
    }
    programRef.current = program;
    lineProgramRef.current = lineProgram;
    lineBufRef.current = gl.createBuffer();

    const ctrl = new AbortController();
    setModelReady(false);
    fetch(campusShellUrl, { signal: ctrl.signal })
      .then((r) => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        return r.arrayBuffer();
      })
      .then((buf) => {
        if (ctrl.signal.aborted || gl.isContextLost()) return;
        const groups = decodeQscnV5(buf);
        if (!SHELL_GROUPS.every((name) => groups.some((group) => group.name === name && group.batches.length))) {
          throw new Error("campus shell mismatch");
        }
        groups.forEach(uploadGroup);
        setModelReady(true);
        scheduleDraw();
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setGlError("3D 楼体模型加载失败，请重试或切换楼层平面。");
      });

    const resize = new ResizeObserver(scheduleDraw);
    resize.observe(canvas);
    const onContextLost = (e: Event) => {
      e.preventDefault();
      ctrl.abort();
      setModelReady(false);
      setGlError("3D 渲染暂时中断，正在等待浏览器恢复。");
    };
    const onContextRestored = () => setContextVersion((v) => v + 1);
    canvas.addEventListener("webglcontextlost", onContextLost);
    canvas.addEventListener("webglcontextrestored", onContextRestored);

    let drag: { x: number; y: number; yaw: number; pitch: number; moved: boolean } | null = null;
    let pinch: { dist: number; span: number } | null = null;

    const onPointerDown = (e: PointerEvent) => {
      drag = { x: e.clientX, y: e.clientY, yaw: targetCamRef.current.yaw, pitch: targetCamRef.current.pitch, moved: false };
      try {
        canvas.setPointerCapture(e.pointerId);
      } catch {
        /* ignore */
      }
    };
    const onPointerMove = (e: PointerEvent) => {
      if (!drag) return;
      const dx = e.clientX - drag.x;
      const dy = e.clientY - drag.y;
      if (Math.hypot(dx, dy) > 5) drag.moved = true;
      if (drag.moved) {
        targetCamRef.current.yaw = drag.yaw - dx * 0.006;
        targetCamRef.current.pitch = Math.max(0.12, Math.min(1.35, drag.pitch + dy * 0.005));
        scheduleDraw();
      }
    };
    const onPointerUp = (e: PointerEvent) => {
      if (!drag) return;
      const wasMoved = drag.moved;
      drag = null;
      if (wasMoved) return;

      const rect = canvas.getBoundingClientRect();
      const px = e.clientX - rect.left;
      const py = e.clientY - rect.top;

      // Camera pins are explicit buttons. A drag or tap near a pin should not start playback.
      const { selectedSeg: selSeg, selectedFloor: selFloor } = stateRef.current;

      const { origin, dir } = unprojectRay(px, py, camRef.current, rect.width, rect.height);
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

      // Click outside buildings while focused -> back to panorama
      if (selSeg !== null && selFloor !== null) {
        onSelectFloor(-1, -1);
      }
    };
    const onDblClick = () => {
      const floor = displayedFloorRef.current;
      targetCamRef.current = floor ? FOCUS_VIEW(floor.seg, floor.floor) : { ...DEFAULT_VIEW };
      scheduleDraw();
    };
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const factor = e.deltaY > 0 ? 1.1 : 0.9;
      targetCamRef.current.span = Math.max(24, Math.min(200, targetCamRef.current.span * factor));
      scheduleDraw();
    };
    const onTouchStart = (e: TouchEvent) => {
      if (e.touches.length === 2) {
        const a = e.touches[0];
        const b = e.touches[1];
        pinch = { dist: Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1, span: targetCamRef.current.span };
        drag = null;
      }
    };
    const onTouchMove = (e: TouchEvent) => {
      if (e.touches.length === 2 && pinch) {
        e.preventDefault();
        const a = e.touches[0];
        const b = e.touches[1];
        const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1;
        targetCamRef.current.span = Math.max(24, Math.min(200, (pinch.span * pinch.dist) / d));
        scheduleDraw();
      }
    };
    const onTouchEnd = (e: TouchEvent) => {
      if (e.touches.length < 2) pinch = null;
    };

    canvas.addEventListener("pointerdown", onPointerDown);
    canvas.addEventListener("pointermove", onPointerMove);
    const cancelDrag = () => { drag = null; };
    canvas.addEventListener("pointerup", onPointerUp);
    canvas.addEventListener("pointercancel", cancelDrag);
    canvas.addEventListener("dblclick", onDblClick);
    canvas.addEventListener("wheel", onWheel, { passive: false });
    canvas.addEventListener("touchstart", onTouchStart, { passive: true });
    canvas.addEventListener("touchmove", onTouchMove, { passive: false });
    canvas.addEventListener("touchend", onTouchEnd);

    return () => {
      ctrl.abort();
      window.cancelAnimationFrame(animationRef.current);
      animationRef.current = 0;
      resize.disconnect();
      canvas.removeEventListener("webglcontextlost", onContextLost);
      canvas.removeEventListener("webglcontextrestored", onContextRestored);
      canvas.removeEventListener("pointercancel", cancelDrag);
      canvas.removeEventListener("pointerdown", onPointerDown);
      canvas.removeEventListener("pointermove", onPointerMove);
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
  }, [contextVersion, onSelectFloor, scheduleDraw, uploadGroup]);

  const zoomBy = (factor: number) => {
    targetCamRef.current.span = Math.max(24, Math.min(200, targetCamRef.current.span * factor));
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

  return (
    <div ref={wrapRef} className="relative w-full overflow-hidden rounded-lg border border-border bg-card select-none">
      <div className="relative h-[360px] w-full bg-muted sm:h-[500px]" style={{
        backgroundImage: "linear-gradient(var(--c-border) 1px, transparent 1px), linear-gradient(90deg, var(--c-border) 1px, transparent 1px)",
        backgroundSize: "24px 24px",
      }}>
        <canvas ref={canvasRef} className="block h-full w-full touch-none" style={{ touchAction: "none" }} />

        <div className="pointer-events-none absolute left-3 top-3 flex flex-wrap items-center gap-2 text-xs">
          <span className="rounded-md bg-background/95 px-2.5 py-1 font-medium text-foreground shadow-sm">
            齐盛高中 · 教学楼（一段 / 二段 / 三段）
          </span>
          {selectedSeg !== null && selectedFloor !== null ? (
            <span className="rounded-md bg-primary/90 px-2.5 py-1 text-primary-foreground shadow-sm">
              {floorLoading || floorError ? "目标楼层" : "剖视"} {SEGMENTS[selectedSeg].prefix} · {FLOOR_SHORT_LABELS[selectedFloor - 1]}
            </span>
          ) : (
            <span className="rounded-md bg-background/90 px-2.5 py-1 text-muted-foreground shadow-sm">
              点楼体立面选楼层 · 拖拽旋转 · 滚轮/双指缩放
            </span>
          )}
        </div>

        <div className="absolute right-3 top-3 flex flex-col gap-1.5">
          <Button variant="outline" size="icon-sm" aria-label="放大视角" className="bg-background/95" onClick={() => zoomBy(0.8)}>
            <Plus className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="缩小视角" className="bg-background/95" onClick={() => zoomBy(1.25)}>
            <Minus className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="复位视角" className="bg-background/95" onClick={resetView}>
            <RotateCcw className="size-4" />
          </Button>
        </div>

        {!glError && modelReady
          ? labels.map((l) => (
              <button
                key={l.key}
                type="button"
                onClick={() => {
                  if ((l.kind === "room" || l.kind === "public") && l.camId) {
                    onOpenCamera(l.camId);
                  } else if (l.kind === "segment") {
                    onSelectFloor(l.segIndex, selectedFloor ?? 1);
                  }
                }}
                style={{
                  left: `${Math.round(l.x)}px`,
                  top: `${Math.round(l.y)}px`,
                  transform: "translate(-50%, -50%)",
                  borderColor: l.kind === "segment" ? SEGMENTS[l.segIndex].accent : l.kind === "room" ? "#1d4ed8" : "#64748b",
                  backgroundColor: l.kind === "segment" ? "#ffffff" : l.kind === "room" ? "#2563eb" : "#475569",
                  color: l.kind === "segment" ? undefined : "#ffffff",
                }}
                className={cn(
                  "absolute z-10 flex flex-col items-center whitespace-nowrap rounded-md border px-2 py-0.5 shadow-md transition-colors",
                  l.kind === "segment" ? "text-xs font-semibold hover:bg-muted" : "text-xs hover:bg-[#1d4ed8]",
                )}
              >
                <span
                  style={l.kind === "segment" ? { color: SEGMENTS[l.segIndex].accent } : undefined}
                  className="leading-tight font-medium"
                >
                  {l.text}
                </span>
                {l.kind === "segment" ? (
                  <span className="text-[10px] leading-tight text-muted-foreground">{l.sub}</span>
                ) : null}
              </button>
            ))
          : null}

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
          <div className="absolute bottom-3 left-3 flex items-center gap-2 rounded-md border border-border bg-background p-2 text-xs" role="status">
            本层室内模型加载失败
            <Button size="xs" variant="outline" onClick={() => setFloorRetry((v) => v + 1)}>重新加载</Button>
          </div>
        ) : null}
        {modelReady && floorLoading && selectedSeg !== null && selectedFloor !== null ? (
          <div className="pointer-events-none absolute left-3 top-14 rounded-md bg-background/95 px-3 py-1.5 text-xs text-foreground shadow">
            正在加载本层室内与课桌椅模型…
          </div>
        ) : null}
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border bg-card px-3 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" variant={selectedSeg === null ? "default" : "outline"} onClick={backToOverview}>
            全景
          </Button>
          {SEGMENTS.map((seg) => (
            <div key={seg.prefix} className="flex items-center rounded-md border border-border bg-card p-0.5">
              <button
                type="button"
                onClick={() => onSelectFloor(seg.segIndex, selectedSeg === seg.segIndex && selectedFloor ? selectedFloor : 1)}
                className="px-2 py-1 text-xs font-semibold"
                style={{ color: seg.accent }}
              >
                {seg.prefix}
              </button>
              {[1, 2, 3, 4, 5].map((f) => {
                const active = selectedSeg === seg.segIndex && selectedFloor === f;
                return (
                  <button
                      key={f}
                      type="button"
                      aria-label={`${seg.prefix} ${f}F`}
                      aria-pressed={active}
                      onClick={() => onSelectFloor(seg.segIndex, f)}
                    className={cn(
                      "rounded px-2 py-1 text-xs transition-colors",
                      active ? "bg-foreground font-semibold text-background" : "text-muted-foreground hover:bg-muted",
                    )}
                  >
                    {f}F
                  </button>
                );
              })}
            </div>
          ))}
        </div>
        <span className="hidden text-xs text-muted-foreground lg:inline">真实建模精细还原 · 含教室课桌椅黑板与内部楼梯 · 西侧连廊串联三段</span>
      </div>
    </div>
  );
}
