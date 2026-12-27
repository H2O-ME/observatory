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

const DEFAULT_VIEW: CameraView = {
  yaw: -0.66,
  pitch: 0.45,
  targetX: -51,
  targetY: 9,
  targetZ: -127,
  span: 158,
};

const FOCUS_VIEW = (segIndex: number, floor: number): CameraView => {
  const meta = SEGMENTS[Math.max(0, Math.min(2, segIndex))];
  const f = floor >= 1 && floor <= 5 ? floor : 1;
  return {
    yaw: 0.38,
    pitch: 0.66,
    targetX: -51,
    targetY: FLOOR_ELEVATIONS[f - 1] + 1.9,
    targetZ: meta.centerZ + 1.2,
    span: 76,
  };
};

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
  vec3 world = aPos + uOrigin;
  vWorld = world;
  vNormal = aNormal;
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
uniform float uTintMode;
uniform vec3 uTintColor;
uniform float uClipEnabled;
uniform vec4 uClipBoxXZ; // xmin, xmax, zmin, zmax
uniform float uClipY;
uniform float uLinkClipY; // also cut connecting-corridor towers above selected storey
void main() {
  if (uClipEnabled > 0.5) {
    if (vWorld.x >= uClipBoxXZ.x && vWorld.x <= uClipBoxXZ.y &&
        vWorld.z >= uClipBoxXZ.z && vWorld.z <= uClipBoxXZ.w &&
        vWorld.y > uClipY) {
      discard;
    }
    if (uLinkClipY > 0.0 && vWorld.x >= -72.2 && vWorld.x <= -61.0 &&
        vWorld.z >= -172.0 && vWorld.z <= -82.0 &&
        vWorld.y > uLinkClipY) {
      discard;
    }
  }
  vec3 n = normalize(vNormal);
  vec3 nFace = gl_FrontFacing ? n : -n;
  // Flat architectural lighting: favor up-facing and side-facing walls
  float diff = max(0.0, dot(nFace, uLight));
  float lit = 0.55 + 0.55 * diff;
  vec3 col = vColor * lit;
  if (uTintMode > 0.5) {
    col = mix(col, uTintColor, 0.2);
  }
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
  const { fwd, right, up } = cameraBasis(cam);
  const camPos: [number, number, number] = [
    cam.targetX - fwd[0] * 420,
    cam.targetY - fwd[1] * 420,
    cam.targetZ - fwd[2] * 420,
  ];
  const rel: [number, number, number] = [p[0] - camPos[0], p[1] - camPos[1], p[2] - camPos[2]];
  const z = Math.max(20, dot3(rel, fwd));
  // Orthographic-like framing matching shader (uses orthographic x/y)
  void z;
  const scale = w / cam.span;
  const r = dot3([p[0] - cam.targetX, p[1] - cam.targetY, p[2] - cam.targetZ], right);
  const u = dot3([p[0] - cam.targetX, p[1] - cam.targetY, p[2] - cam.targetZ], up);
  return [w * 0.5 + r * scale, h * 0.5 - u * scale];
}

function unprojectRay(px: number, py: number, cam: CameraView, w: number, h: number) {
  const { fwd, right, up } = cameraBasis(cam);
  const scale = w / cam.span;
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

/** Decode QSCN v5 (batches of <=60000 vertices with uint16 indices) into GPU-ready meshes. */
function decodeQscnV5(buffer: ArrayBuffer): Array<{ name: string; batches: Array<{ verts: Float32Array; indices: Uint16Array }>; ox: number; oy: number; oz: number }> {
  const view = new DataView(buffer);
  if (buffer.byteLength < 12 || view.getUint32(0, false) !== 0x5153434e || view.getUint16(4, true) !== 5) {
    throw new Error("bad QSCN v5 mesh magic");
  }
  const out: Array<{ name: string; batches: Array<{ verts: Float32Array; indices: Uint16Array }>; ox: number; oy: number; oz: number }> = [];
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

    const batches: Array<{ verts: Float32Array; indices: Uint16Array }> = [];
    for (let b = 0; b < nb; b++) {
      const nv = view.getUint32(off, true);
      const ni = view.getUint32(off + 4, true);
      off += 8;
      const verts = new Float32Array(nv * 9);
      for (let v = 0; v < nv; v++) {
        const base = off + v * 12;
        const dst = v * 9;
        verts[dst] = view.getInt16(base, true) / 100;
        verts[dst + 1] = view.getInt16(base + 2, true) / 100;
        verts[dst + 2] = view.getInt16(base + 4, true) / 100;
        verts[dst + 3] = (view.getUint8(base + 6) - 128) / 127;
        verts[dst + 4] = (view.getUint8(base + 7) - 128) / 127;
        verts[dst + 5] = (view.getUint8(base + 8) - 128) / 127;
        verts[dst + 6] = view.getUint8(base + 9) / 255;
        verts[dst + 7] = view.getUint8(base + 10) / 255;
        verts[dst + 8] = view.getUint8(base + 11) / 255;
      }
      off += nv * 12;
      const indices = new Uint16Array(ni);
      for (let i = 0; i < ni; i++) indices[i] = view.getUint16(off + i * 2, true);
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
  const floorPromisesRef = useRef<Map<string, Promise<void>>>(new Map());
  const glReadyRef = useRef(false);
  const locRef = useRef<{ pos: number; normal: number; color: number; u: Record<string, WebGLUniformLocation | null> } | null>(null);
  const lineLocRef = useRef<{ pos: number; u: Record<string, WebGLUniformLocation | null> } | null>(null);

  const scheduleRef = useRef<() => void>(() => {});

  const uploadGroup = useCallback((g: { name: string; batches: Array<{ verts: Float32Array; indices: Uint16Array }>; ox: number; oy: number; oz: number }) => {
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
      gpuList.push({ vbo, ibo, count: b.indices.length, ox: g.ox, oy: g.oy, oz: g.oz });
    }
    groupMeshesRef.current.set(g.name, gpuList);
  }, []);

  const ensureFloorLoaded = useCallback((segIndex: number, floor: number, silent?: boolean) => {
    const key = `int_${INTERIOR_KEYS[segIndex]}_f${floor}`;
    if (groupMeshesRef.current.has(key)) {
      scheduleRef.current();
      return Promise.resolve();
    }
    const existingPromise = floorPromisesRef.current.get(key);
    if (!silent) setFloorLoading(true);
    const p = existingPromise || (async () => {
      const url = floorAssetUrl(segIndex, floor);
      if (!url) throw new Error("floor asset missing");
      const r = await fetch(url);
      if (!r.ok) throw new Error(`HTTP ${r.status}`);
      const buf = await r.arrayBuffer();
      const decoded = decodeQscnV5(buf);
      decoded.forEach((g) => uploadGroup(g));
    })();
    floorPromisesRef.current.set(key, p);
    return p.then(() => {
      if (!glReadyRef.current) return;
      if (!silent) setFloorLoading(false);
      scheduleRef.current();
    }).catch(() => {
      floorPromisesRef.current.delete(key);
      if (!silent) setFloorLoading(false);
    });
  }, [uploadGroup]);

  const stateRef = useRef({ floorGroups, selectedSeg, selectedFloor });
  stateRef.current = { floorGroups, selectedSeg, selectedFloor };

  const drawFrame = useCallback(() => {
    const canvas = canvasRef.current;
    const gl = glRef.current;
    const program = programRef.current;
    const lineProgram = lineProgramRef.current;
    if (!canvas || !gl || !program || groupMeshesRef.current.size === 0) return;

    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    const cssW = canvas.clientWidth || 800;
    const cssH = canvas.clientHeight || 460;
    const w = Math.max(1, Math.round(cssW * dpr));
    const h = Math.max(1, Math.round(cssH * dpr));
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }

    const cam = camRef.current;
    const target = targetCamRef.current;
    let settled = true;
    (["yaw", "pitch", "targetX", "targetY", "targetZ", "span"] as const).forEach((k) => {
      const diff = target[k] - cam[k];
      if (Math.abs(diff) > (k === "yaw" || k === "pitch" ? 0.002 : 0.05)) {
        cam[k] += diff * 0.2;
        settled = false;
      } else {
        cam[k] = target[k];
      }
    });

    const { fwd, right, up } = cameraBasis(cam);
    const camPos: [number, number, number] = [
      cam.targetX - fwd[0] * 420,
      cam.targetY - fwd[1] * 420,
      cam.targetZ - fwd[2] * 420,
    ];

    gl.viewport(0, 0, w, h);
    gl.clearColor(0.89, 0.92, 0.95, 1);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.enable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);

    gl.useProgram(program);
    if (!locRef.current) {
      const u: Record<string, WebGLUniformLocation | null> = {};
      for (const name of ["uOrigin", "uViewport", "uCamPos", "uRight", "uUp", "uFwd", "uScale", "uLight", "uTintMode", "uTintColor", "uClipEnabled", "uClipBoxXZ", "uClipY", "uLinkClipY"]) {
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
    const uTintMode = locRef.current.u.uTintMode;
    const uTintColor = locRef.current.u.uTintColor;
    const uClipEnabled = locRef.current.u.uClipEnabled;
    const uClipBoxXZ = locRef.current.u.uClipBoxXZ;
    const uClipY = locRef.current.u.uClipY;
    const uLinkClipY = locRef.current.u.uLinkClipY;

    const scale = w / cam.span;
    gl.uniform4f(uViewport, w, h, 0, 0);
    gl.uniform3fv(uCamPos, camPos);
    gl.uniform3fv(uRight, right);
    gl.uniform3fv(uUp, up);
    gl.uniform3fv(uFwd, fwd);
    gl.uniform1f(uScale, scale);
    gl.uniform3fv(uLight, normalize3([0.45, 0.85, 0.35]));
    gl.uniform1f(uTintMode, 0);
    gl.uniform3fv(uTintColor, [0.88, 0.9, 0.93]);
    gl.uniform1f(uClipEnabled, 0);
    gl.uniform4f(uClipBoxXZ, 0, 0, 0, 0);
    gl.uniform1f(uClipY, 1e6);
    gl.uniform1f(uLinkClipY, 0);

    const drawGroup = (name: string, tint?: boolean, clip?: { seg: number; floor: number }) => {
      const list = groupMeshesRef.current.get(name);
      if (!list) return;
      gl.uniform1f(uTintMode, tint ? 1 : 0);
      if (clip) {
        const meta = SEGMENTS[clip.seg];
        const zMin = Math.min(meta.northZ, meta.southZ) - 3.2;
        const zMax = Math.max(meta.northZ, meta.southZ) + 3.2;
        gl.uniform1f(uClipEnabled, 1);
        // Cover full building envelope including roof overhangs (-74.2..-26.8) and north entrance porch.
        gl.uniform4f(uClipBoxXZ, -75.0, -25.5, zMin, zMax);
        gl.uniform1f(uClipY, FLOOR_CUT_Y[clip.floor - 1]);
        gl.uniform1f(uLinkClipY, FLOOR_CUT_Y[clip.floor - 1]);
      } else {
        gl.uniform1f(uClipEnabled, 0);
        gl.uniform4f(uClipBoxXZ, 0, 0, 0, 0);
        gl.uniform1f(uClipY, 1e6);
        gl.uniform1f(uLinkClipY, 0);
      }
      for (const m of list) {
        if (!m.vbo || !m.ibo || m.count === 0) continue;
        gl.bindBuffer(gl.ARRAY_BUFFER, m.vbo);
        gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, m.ibo);
        gl.enableVertexAttribArray(locPos);
        gl.vertexAttribPointer(locPos, 3, gl.FLOAT, false, 36, 0);
        gl.enableVertexAttribArray(locNormal);
        gl.vertexAttribPointer(locNormal, 3, gl.FLOAT, false, 36, 12);
        gl.enableVertexAttribArray(locColor);
        gl.vertexAttribPointer(locColor, 3, gl.FLOAT, false, 36, 24);
        gl.uniform3f(uOrigin, m.ox, m.oy, m.oz);
        gl.drawElements(gl.TRIANGLES, m.count, gl.UNSIGNED_SHORT, 0);
      }
      gl.uniform1f(uClipEnabled, 0);
      gl.uniform1f(uTintMode, 0);
    };

    const { selectedSeg: selSeg, selectedFloor: selFloor } = stateRef.current;
    const cutting = selSeg !== null && selFloor !== null;

    // 1. Exterior shell: clipped on the selected building above official floor cut plane
    if (cutting && selSeg !== null && selFloor !== null) {
      drawGroup("campus_shell", true, { seg: selSeg, floor: selFloor });
      drawGroup(`int_${INTERIOR_KEYS[selSeg]}_f${selFloor}`, false);
    } else {
      drawGroup("campus_shell", false);
    }

    // 2. Thin accent frame on the cut floor outline
    if (cutting && selSeg !== null && selFloor !== null && lineProgram && lineBufRef.current) {
      const seg = SEGMENTS[selSeg];
      const y = FLOOR_CUT_Y[selFloor - 1] + 0.05;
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
    if (!cutting) {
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
    } else if (selSeg !== null && selFloor !== null) {
      const seg = SEGMENTS[selSeg];
      const groupKey = `${seg.prefix}${FLOOR_LABELS[selFloor - 1]}`;
      const cams = stateRef.current.floorGroups.get(groupKey)?.cameras || [];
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

    if (!settled) {
      window.requestAnimationFrame(drawFrame);
    }
  }, []);

  const scheduleDraw = useCallback(() => {
    window.requestAnimationFrame(drawFrame);
  }, [drawFrame]);
  scheduleRef.current = scheduleDraw;

  // Smooth camera transition and lazy-load interior floor package when selection changes.
  useEffect(() => {
    if (selectedSeg !== null && selectedFloor !== null) {
      targetCamRef.current = FOCUS_VIEW(selectedSeg, selectedFloor);
      if (modelReady) ensureFloorLoaded(selectedSeg, selectedFloor);
    } else {
      targetCamRef.current = { ...DEFAULT_VIEW };
      setFloorLoading(false);
    }
    scheduleDraw();
  }, [selectedSeg, selectedFloor, modelReady, ensureFloorLoaded, scheduleDraw]);

  useEffect(() => {
    scheduleDraw();
  }, [floorGroups, scheduleDraw]);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const gl = (canvas.getContext("webgl", { antialias: true, alpha: false }) ||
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

    let cancelled = false;
    fetch(campusShellUrl)
      .then((r) => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        return r.arrayBuffer();
      })
      .then((buf) => {
        if (cancelled) return;
        const decoded = decodeQscnV5(buf);
        for (const g of decoded) uploadGroup(g);
        glReadyRef.current = true;
        setModelReady(true);
        drawFrame();
        // Idle-time background prefetch of all floor packages (each ~0.7 MB) so
        // later floor clicks hit GPU buffers directly with zero network wait.
        const prefetchQueue: Array<[number, number]> = [];
        for (let f = 1; f <= 5; f++) {
          for (let s = 0; s < 3; s++) prefetchQueue.push([s, f]);
        }
        const pump = () => {
          if (cancelled || !glReadyRef.current) return;
          const next = prefetchQueue.shift();
          if (!next) return;
          void ensureFloorLoaded(next[0], next[1], true).finally(() => {
            window.setTimeout(pump, 120);
          });
        };
        window.setTimeout(pump, 800);
      })
      .catch(() => {
        if (!cancelled) setGlError("3D 楼体模型加载失败，请切换楼层平面或分组卡片。");
      });

    const onResize = () => drawFrame();
    window.addEventListener("resize", onResize);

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

      // Prefer HTML label buttons via elementFromPoint; fallback screen-space distance for canvas taps
      const { selectedSeg: selSeg, selectedFloor: selFloor } = stateRef.current;
      let bestRoom: string | null = null;
      let bestDist = 44;
      for (const l of labelsRef.current) {
        if ((l.kind !== "room" && l.kind !== "public") || !l.camId) continue;
        const d = Math.hypot(l.x - px, l.y - py);
        if (d < bestDist) {
          bestDist = d;
          bestRoom = l.camId;
        }
      }
      if (bestRoom) {
        onOpenCamera(bestRoom);
        return;
      }

      const { origin, dir } = unprojectRay(px, py, camRef.current, rect.width, rect.height);
      let bestT = Infinity;
      let hitFloor: { segIndex: number; floor: number } | null = null;
      let hitSegOnly: number | null = null;

      for (const seg of SEGMENTS) {
        const zMin = Math.min(seg.northZ, seg.southZ);
        const zMax = Math.max(seg.northZ, seg.southZ);
        for (let f = 0; f < 5; f++) {
          const band = FLOOR_BAND_Y[f];
          const yTop = selSeg === seg.segIndex && selFloor === f + 1 ? FLOOR_CUT_Y[f] : band[1];
          const t = rayBox(origin, dir, [-72.2, band[0], zMin - 0.3], [-29.8, yTop, zMax + 0.3]);
          if (t !== null && t < bestT) {
            bestT = t;
            hitFloor = { segIndex: seg.segIndex, floor: f + 1 };
          }
        }
        const roofT = rayBox(origin, dir, [-73, 20.2, zMin - 2.5], [-28, 24.5, zMax + 2.5]);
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
      const { selectedSeg: ss, selectedFloor: sf } = stateRef.current;
      targetCamRef.current = ss !== null && sf !== null ? FOCUS_VIEW(ss, sf) : { ...DEFAULT_VIEW };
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
    canvas.addEventListener("pointerup", onPointerUp);
    canvas.addEventListener("dblclick", onDblClick);
    canvas.addEventListener("wheel", onWheel, { passive: false });
    canvas.addEventListener("touchstart", onTouchStart, { passive: true });
    canvas.addEventListener("touchmove", onTouchMove, { passive: false });
    canvas.addEventListener("touchend", onTouchEnd);

    return () => {
      cancelled = true;
      window.removeEventListener("resize", onResize);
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
      if (lineBufRef.current) gl.deleteBuffer(lineBufRef.current);
      if (programRef.current) gl.deleteProgram(programRef.current);
      if (lineProgramRef.current) gl.deleteProgram(lineProgramRef.current);
      glRef.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const zoomBy = (factor: number) => {
    targetCamRef.current.span = Math.max(24, Math.min(200, targetCamRef.current.span * factor));
    scheduleDraw();
  };

  const resetView = () => {
    targetCamRef.current = selectedSeg !== null && selectedFloor !== null ? FOCUS_VIEW(selectedSeg, selectedFloor) : { ...DEFAULT_VIEW };
    scheduleDraw();
  };

  const backToOverview = () => {
    onSelectFloor(-1, -1);
    targetCamRef.current = { ...DEFAULT_VIEW };
    scheduleDraw();
  };

  return (
    <div ref={wrapRef} className="relative w-full overflow-hidden rounded-lg border border-border bg-card select-none">
      <div className="relative h-[440px] w-full sm:h-[540px]">
        <canvas ref={canvasRef} className="block h-full w-full touch-none" style={{ touchAction: "none" }} />

        <div className="pointer-events-none absolute left-3 top-3 flex flex-wrap items-center gap-2 text-xs">
          <span className="rounded-md bg-background/95 px-2.5 py-1 font-medium text-foreground shadow-sm">
            齐盛高中 · 教学楼（一段 / 二段 / 三段）
          </span>
          {selectedSeg !== null && selectedFloor !== null ? (
            <span className="rounded-md bg-primary/90 px-2.5 py-1 text-primary-foreground shadow-sm">
              剖视 {SEGMENTS[selectedSeg].prefix} · {FLOOR_SHORT_LABELS[selectedFloor - 1]}（南排教室 01–05）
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
          <div className="absolute inset-x-4 bottom-4 rounded-md bg-background/95 p-3 text-center text-xs text-foreground shadow">
            {glError}
          </div>
        ) : null}
        {!modelReady && !glError ? (
          <div className="absolute inset-0 flex items-center justify-center text-sm text-muted-foreground">正在加载教学楼 3D 模型…</div>
        ) : null}
        {modelReady && floorLoading && selectedSeg !== null && selectedFloor !== null ? (
          <div className="pointer-events-none absolute left-3 top-14 rounded-md bg-background/95 px-3 py-1.5 text-xs text-foreground shadow">
            正在加载本层室内与课桌椅模型…
          </div>
        ) : null}
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border bg-white/90 px-3 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" variant={selectedSeg === null ? "default" : "outline"} onClick={backToOverview}>
            全景
          </Button>
          {SEGMENTS.map((seg) => (
            <div key={seg.prefix} className="flex items-center rounded-md border border-border bg-white p-0.5">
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
