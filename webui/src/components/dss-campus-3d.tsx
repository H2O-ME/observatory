import { useCallback, useEffect, useRef, useState } from "react";
import { Minus, Plus, RotateCcw } from "lucide-react";

import campusMeshUrl from "@/assets/campus-segments.bin?url";
import { Button } from "@/components/ui/button";
import {
  FLOOR_BAND_Y,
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
  /** Local origin offset of this mesh in model coordinates. */
  ox: number;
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
  kind: "segment" | "room";
  segIndex: number;
  camId?: string;
  active?: boolean;
}

interface DssCampus3DProps {
  floorGroups: Map<string, FloorGroup>;
  selectedSeg: number | null;
  selectedFloor: number | null;
  onSelectFloor: (segIndex: number, floor: number) => void;
  onOpenCamera: (camId: string) => void;
}

const ORIGINS: Array<[number, number]> = [
  [-52.0, -77.4],
  [-52.0, -127.4],
  [-52.0, -177.4],
  [0.0, 0.0],
];

const DEFAULT_VIEW: CameraView = {
  yaw: 0.38,
  pitch: 0.48,
  targetX: -53,
  targetY: 9,
  targetZ: -125,
  span: 176,
};

const FOCUS_VIEW = (segIndex: number): CameraView => ({
  yaw: 0.42,
  pitch: 0.42,
  targetX: -50,
  targetY: 8,
  targetZ: SEGMENTS[segIndex].centerZ,
  span: 58,
});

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
uniform vec2 uOrigin;
uniform vec4 uViewport; // width, height, unused, unused
uniform vec3 uCamPos;
uniform vec3 uRight;
uniform vec3 uUp;
uniform vec3 uFwd;
uniform float uScale;
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
void main() {
  vec3 world = aPos + vec3(uOrigin.x, 0.0, uOrigin.y);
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
  // Orthographic depth relative to target plane (camera is 400m back): [-1, 1]
  float ndcZ = (z - 400.0) * 0.004;
  gl_Position = vec4(ndcX, ndcY, ndcZ, 1.0);
}
`;

const FS = `
precision mediump float;
varying vec3 vNormal;
varying vec3 vColor;
varying vec3 vWorld;
uniform vec3 uLight;
uniform float uTintMode; // 0 normal, 1 segment dim/highlight, 2 floor highlight, 3 overlay solid
uniform vec3 uTintColor;
uniform float uAlpha;
void main() {
  vec3 n = normalize(vNormal);
  if (n.y < -0.6 && uTintMode < 2.5) discard;
  float diff = max(0.0, dot(n, uLight));
  float lit = 0.52 + 0.62 * diff;
  vec3 col = vColor * lit;
  if (uTintMode > 0.5) {
    col = mix(col, uTintColor, uTintMode > 2.5 ? 0.78 : 0.42);
  }
  gl_FragColor = vec4(col, uAlpha);
}
`;

// Overlay wire/box shader for room pins and floor slabs.
const OVERLAY_VS = `
attribute vec3 aPos;
uniform vec4 uColor;
uniform vec2 uOrigin;
uniform vec4 uViewport;
uniform vec3 uRight;
uniform vec3 uUp;
uniform vec3 uFwd;
uniform vec3 uCamPos;
uniform float uScale;
varying vec4 vColor;
void main() {
  vec3 world = aPos + vec3(uOrigin.x, 0.0, uOrigin.y);
  vec3 rel = world - uCamPos;
  float x = dot(rel, uRight) * uScale;
  float y = dot(rel, uUp) * uScale;
  float z = (dot(rel, uFwd) - 400.0) * 0.004 - 0.02;
  gl_Position = vec4(x / (uViewport.x * 0.5), y / (uViewport.y * 0.5), z, 1.0);
  vColor = uColor;
}
`;

const OVERLAY_FS = `
precision mediump float;
varying vec4 vColor;
void main() {
  gl_FragColor = vColor;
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

function projectPoint(p: [number, number, number], cam: CameraView, w: number, h: number): [number, number] {
  const fwd: [number, number, number] = [
    -Math.cos(cam.pitch) * Math.sin(cam.yaw),
    -Math.sin(cam.pitch),
    -Math.cos(cam.pitch) * Math.cos(cam.yaw),
  ];
  const right = normalize3(cross3(fwd, [0, 1, 0]));
  const up = cross3(right, fwd);
  const rel: [number, number, number] = [p[0] - cam.targetX, p[1] - cam.targetY, p[2] - cam.targetZ];
  const scale = w / cam.span;
  return [w * 0.5 + dot3(rel, right) * scale, h * 0.5 - dot3(rel, up) * scale];
}

function unprojectRay(px: number, py: number, cam: CameraView, w: number, h: number) {
  const fwd: [number, number, number] = [
    -Math.cos(cam.pitch) * Math.sin(cam.yaw),
    -Math.sin(cam.pitch),
    -Math.cos(cam.pitch) * Math.cos(cam.yaw),
  ];
  const right = normalize3(cross3(fwd, [0, 1, 0]));
  const up = cross3(right, fwd);
  const scale = w / cam.span;
  const u = (px - w * 0.5) / scale;
  const v = (h * 0.5 - py) / scale;
  const camPos: [number, number, number] = [
    cam.targetX - fwd[0] * 400 + right[0] * u + up[0] * v,
    cam.targetY - fwd[1] * 400 + right[1] * u + up[1] * v,
    cam.targetZ - fwd[2] * 400 + right[2] * u + up[2] * v,
  ];
  return { origin: camPos, dir: fwd };
}

/** Ray vs axis-aligned box; returns nearest t >= 0 or null. */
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

function decodeMeshes(buffer: ArrayBuffer) {
  const view = new DataView(buffer);
  if (buffer.byteLength < 16 || view.getUint32(0, false) !== 0x5153434d) {
    throw new Error("bad mesh magic");
  }
  const count = view.getUint32(8, true);
  // Expand packed int16 positions into plain float32 vertices (9 floats = 36 bytes/vertex).
  const meshes: Array<{ verts: Float32Array; indices: Uint16Array; nv: number }> = [];
  let off = 16;
  for (let i = 0; i < count; i++) {
    const nv = view.getUint32(off, true);
    const ni = view.getUint32(off + 4, true);
    off += 8;
    const out = new Float32Array(nv * 9);
    for (let v = 0; v < nv; v++) {
      const base = off + v * 12;
      const dst = v * 9;
      out[dst] = view.getInt16(base, true) / 100;
      out[dst + 1] = view.getInt16(base + 2, true) / 100;
      out[dst + 2] = view.getInt16(base + 4, true) / 100;
      out[dst + 3] = (view.getUint8(base + 6) - 128) / 127;
      out[dst + 4] = (view.getUint8(base + 7) - 128) / 127;
      out[dst + 5] = (view.getUint8(base + 8) - 128) / 127;
      out[dst + 6] = view.getUint8(base + 9) / 255;
      out[dst + 7] = view.getUint8(base + 10) / 255;
      out[dst + 8] = view.getUint8(base + 11) / 255;
    }
    off += nv * 12;
    const indices = new Uint16Array(buffer.slice(off, off + ni * 2));
    off += ni * 2;
    meshes.push({ verts: out, indices, nv });
  }
  return meshes;
}

export function DssCampus3D({
  floorGroups,
  selectedSeg,
  selectedFloor,
  onSelectFloor,
  onOpenCamera,
}: DssCampus3DProps) {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const glRef = useRef<WebGLRenderingContext | null>(null);
  const meshesRef = useRef<GpuMesh[]>([]);
  const programRef = useRef<WebGLProgram | null>(null);
  const overlayProgramRef = useRef<WebGLProgram | null>(null);
  const overlayBufRef = useRef<WebGLBuffer | null>(null);
  const pinBufRef = useRef<WebGLBuffer | null>(null);

  const camRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const targetCamRef = useRef<CameraView>({ ...DEFAULT_VIEW });
  const labelsRef = useRef<ProjectedLabel[]>([]);
  const [labels, setLabels] = useState<ProjectedLabel[]>([]);
  const [hoverLabel, setHoverLabel] = useState<string | null>(null);
  const [glError, setGlError] = useState<string | null>(null);
  const [modelReady, setModelReady] = useState(false);

  // Props into refs so event handlers never go stale.
  const stateRef = useRef({ floorGroups, selectedSeg, selectedFloor });
  stateRef.current = { floorGroups, selectedSeg, selectedFloor };

  const drawFrame = useCallback(() => {
    const canvas = canvasRef.current;
    const gl = glRef.current;
    const program = programRef.current;
    const overlayProgram = overlayProgramRef.current;
    if (!canvas || !gl || !program || meshesRef.current.length === 0) return;

    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    const cssW = canvas.clientWidth || 800;
    const cssH = canvas.clientHeight || 460;
    const w = Math.max(1, Math.round(cssW * dpr));
    const h = Math.max(1, Math.round(cssH * dpr));
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }

    // Smooth camera interpolation; stop scheduling once settled.
    const cam = camRef.current;
    const target = targetCamRef.current;
    const lerp = 0.22;
    let settled = true;
    (["yaw", "pitch", "targetX", "targetY", "targetZ", "span"] as const).forEach((k) => {
      const diff = target[k] - cam[k];
      if (Math.abs(diff) > (k === "yaw" || k === "pitch" ? 0.002 : 0.05)) {
        cam[k] += diff * lerp;
        settled = false;
      } else {
        cam[k] = target[k];
      }
    });

    const fwd: [number, number, number] = [
      -Math.cos(cam.pitch) * Math.sin(cam.yaw),
      -Math.sin(cam.pitch),
      -Math.cos(cam.pitch) * Math.cos(cam.yaw),
    ];
    const right = normalize3(cross3(fwd, [0, 1, 0]));
    const up = cross3(right, fwd);
    const camPos: [number, number, number] = [
      cam.targetX - fwd[0] * 400,
      cam.targetY - fwd[1] * 400,
      cam.targetZ - fwd[2] * 400,
    ];

    gl.viewport(0, 0, w, h);
    gl.clearColor(0.91, 0.94, 0.97, 1);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.enable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);

    gl.useProgram(program);
    const locPos = gl.getAttribLocation(program, "aPos");
    const locNormal = gl.getAttribLocation(program, "aNormal");
    const locColor = gl.getAttribLocation(program, "aColor");
    const uOrigin = gl.getUniformLocation(program, "uOrigin");
    const uViewport = gl.getUniformLocation(program, "uViewport");
    const uCamPos = gl.getUniformLocation(program, "uCamPos");
    const uRight = gl.getUniformLocation(program, "uRight");
    const uUp = gl.getUniformLocation(program, "uUp");
    const uFwd = gl.getUniformLocation(program, "uFwd");
    const uScale = gl.getUniformLocation(program, "uScale");
    const uLight = gl.getUniformLocation(program, "uLight");
    const uTintMode = gl.getUniformLocation(program, "uTintMode");
    const uTintColor = gl.getUniformLocation(program, "uTintColor");
    const uAlpha = gl.getUniformLocation(program, "uAlpha");

    const scale = w / cam.span;
    gl.uniform4f(uViewport, w, h, 0, 0);
    gl.uniform3fv(uCamPos, camPos);
    gl.uniform3fv(uRight, right);
    gl.uniform3fv(uUp, up);
    gl.uniform3fv(uFwd, fwd);
    gl.uniform1f(uScale, scale);
    const light = normalize3([0.42, 0.84, 0.42]);
    gl.uniform3fv(uLight, light);
    gl.uniform1f(uAlpha, 1);

    const { selectedSeg: selSeg, selectedFloor: selFloor } = stateRef.current;

    const drawMesh = (idx: number) => {
      const m = meshesRef.current[idx];
      if (!m || !m.vbo || !m.ibo || m.count === 0) return;
      gl.bindBuffer(gl.ARRAY_BUFFER, m.vbo);
      gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, m.ibo);
      gl.enableVertexAttribArray(locPos);
      gl.vertexAttribPointer(locPos, 3, gl.FLOAT, false, 36, 0);
      gl.enableVertexAttribArray(locNormal);
      gl.vertexAttribPointer(locNormal, 3, gl.FLOAT, false, 36, 12);
      gl.enableVertexAttribArray(locColor);
      gl.vertexAttribPointer(locColor, 3, gl.FLOAT, false, 36, 24);
      gl.uniform2f(uOrigin, m.ox, m.oz);
      gl.drawElements(gl.TRIANGLES, m.count, gl.UNSIGNED_SHORT, 0);
    };

    // Pass 1: corridor (bucket 3) muted; segment meshes with optional focus tint.
    gl.uniform1f(uTintMode, 0);
    drawMesh(3);
    for (let s = 0; s < 3; s++) {
      if (selSeg !== null && selSeg !== s) {
        gl.uniform1f(uTintMode, 1);
        gl.uniform3fv(uTintColor, [0.86, 0.89, 0.93]);
      } else {
        gl.uniform1f(uTintMode, 0);
      }
      drawMesh(s);
    }

    // Pass 2: selected floor band highlight (drawn slightly proud of the facade using additive-ish overlay).
    if (overlayProgram && overlayBufRef.current) {
      gl.useProgram(overlayProgram);
      const oPos = gl.getAttribLocation(overlayProgram, "aPos");
      gl.enableVertexAttribArray(oPos);
      gl.bindBuffer(gl.ARRAY_BUFFER, overlayBufRef.current);
      gl.vertexAttribPointer(oPos, 3, gl.FLOAT, false, 12, 0);
      const oColor = gl.getUniformLocation(overlayProgram, "uColor");
      const oOrigin = gl.getUniformLocation(overlayProgram, "uOrigin");
      gl.uniform4f(gl.getUniformLocation(overlayProgram, "uViewport"), w, h, 0, 0);
      gl.uniform3fv(gl.getUniformLocation(overlayProgram, "uCamPos"), camPos);
      gl.uniform3fv(gl.getUniformLocation(overlayProgram, "uRight"), right);
      gl.uniform3fv(gl.getUniformLocation(overlayProgram, "uUp"), up);
      gl.uniform3fv(gl.getUniformLocation(overlayProgram, "uFwd"), fwd);
      gl.uniform1f(gl.getUniformLocation(overlayProgram, "uScale"), scale);
      gl.enable(gl.BLEND);
      gl.blendFunc(gl.SRC_ALPHA, gl.ONE_MINUS_SRC_ALPHA);
      gl.depthMask(false);

      const tris: number[] = [];
      const pushQuad = (x0: number, x1: number, y0: number, y1: number, z: number) => {
        tris.push(x0, y0, z, x1, y0, z, x1, y1, z, x0, y0, z, x1, y1, z, x0, y1, z);
      };
      if (selFloor !== null) {
        const segsToDraw = selSeg !== null ? [selSeg] : [0, 1, 2];
        const band = FLOOR_BAND_Y[selFloor - 1];
        for (const s of segsToDraw) {
          const meta = SEGMENTS[s];
          // Push a translucent highlight frame in front of the south facade so windows stay visible.
          pushQuad(-62.0, -30.8, band[0] + 0.3, band[1] - 0.3, meta.southZ + 0.35);
        }
        const buf = new Float32Array(tris);
        gl.bufferData(gl.ARRAY_BUFFER, buf, gl.DYNAMIC_DRAW);
        gl.uniform4fv(oColor, [0.16, 0.55, 0.95, 0.22]);
        gl.uniform2f(oOrigin, 0, 0);
        gl.drawArrays(gl.TRIANGLES, 0, tris.length / 3);
      }
      gl.depthMask(true);
      gl.disable(gl.BLEND);
    }

    // Overlay HTML labels: segment badges on roofs (or pins for selected segment rooms).
    const nextLabels: ProjectedLabel[] = [];
    if (selSeg === null || selFloor === null) {
      for (const seg of SEGMENTS) {
        const [px, py] = projectPoint([seg.centerX, 23.5, seg.centerZ], cam, cssW, cssH);
        const gCount = [1, 2, 3, 4, 5].reduce((acc, f) => {
          const k = `${seg.prefix}${["一楼", "二楼", "三楼", "四楼", "五楼"][f - 1]}`;
          return acc + (stateRef.current.floorGroups.get(k)?.cameras.length || 0);
        }, 0);
        nextLabels.push({
          key: `seg-${seg.segIndex}`,
          text: seg.prefix,
          sub: `${gCount} 路`,
          x: px,
          y: py,
          kind: "segment",
          segIndex: seg.segIndex,
          active: selSeg === seg.segIndex,
        });
      }
    }
    if (selSeg !== null && selFloor !== null) {
      const groupKey = `${SEGMENTS[selSeg].prefix}${["一楼", "二楼", "三楼", "四楼", "五楼"][selFloor - 1]}`;
      const cams = stateRef.current.floorGroups.get(groupKey)?.cameras || [];
      const anchors = roomAnchorsForFloor(selSeg, selFloor, cams);
      anchors.forEach((a, i) => {
        const camObj = cams[i];
        if (!camObj) return;
        const [px, py] = projectPoint([a.x, a.y, a.z + 1.5], cam, cssW, cssH);
        nextLabels.push({
          key: `room-${a.camId}`,
          text: shortCamName(camObj),
          sub: "点击播放",
          x: px,
          y: py,
          kind: "room",
          segIndex: selSeg,
          camId: a.camId,
        });
      });
    }
    labelsRef.current = nextLabels;
    setLabels(nextLabels);
    void hoverLabel;

    if (!settled) {
      window.requestAnimationFrame(drawFrame);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const scheduleDraw = useCallback(() => {
    window.requestAnimationFrame(drawFrame);
  }, [drawFrame]);

  // Re-render when selection props change.
  useEffect(() => {
    scheduleDraw();
  }, [selectedSeg, selectedFloor, floorGroups, scheduleDraw]);

  // Load mesh binary and initialize WebGL once on mount.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const gl = (canvas.getContext("webgl", { antialias: true, alpha: false }) ||
      canvas.getContext("experimental-webgl")) as WebGLRenderingContext | null;
    if (!gl) {
      setGlError("当前浏览器不支持 WebGL，可切换右侧「2D 平面」或「分组卡片」查看监控。");
      return;
    }
    glRef.current = gl;
    const program = createProgram(gl, VS, FS);
    const overlayProgram = createProgram(gl, OVERLAY_VS, OVERLAY_FS);
    if (!program || !overlayProgram) {
      setGlError("3D 着色器初始化失败，请切换 2D 平面或分组卡片。");
      return;
    }
    programRef.current = program;
    overlayProgramRef.current = overlayProgram;
    overlayBufRef.current = gl.createBuffer();
    pinBufRef.current = gl.createBuffer();

    let cancelled = false;
    fetch(campusMeshUrl)
      .then((r) => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        return r.arrayBuffer();
      })
      .then((buf) => {
        if (cancelled) return;
        const raw = decodeMeshes(buf);
        meshesRef.current = raw.map((m, i) => {
          const vbo = gl.createBuffer();
          gl.bindBuffer(gl.ARRAY_BUFFER, vbo);
          gl.bufferData(gl.ARRAY_BUFFER, m.verts, gl.STATIC_DRAW);
          const ibo = gl.createBuffer();
          gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, ibo);
          gl.bufferData(gl.ELEMENT_ARRAY_BUFFER, m.indices, gl.STATIC_DRAW);
          return { vbo, ibo, count: m.indices.length, ox: ORIGINS[i]?.[0] || 0, oz: ORIGINS[i]?.[1] || 0 };
        });
        setModelReady(true);
        drawFrame();
      })
      .catch(() => {
        if (!cancelled) setGlError("3D 楼体模型加载失败，请切换 2D 平面或分组卡片。");
      });

    const onResize = () => drawFrame();
    window.addEventListener("resize", onResize);

    // Mouse + touch drag / zoom / click.
    let drag: { x: number; y: number; yaw: number; pitch: number; moved: boolean } | null = null;
    let pinch: { dist: number; span: number } | null = null;
    let lastTap = 0;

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
        targetCamRef.current.pitch = Math.max(0.12, Math.min(1.3, drag.pitch + dy * 0.005));
        scheduleDraw();
      }
    };
    const onPointerUp = (e: PointerEvent) => {
      if (!drag) return;
      const wasMoved = drag.moved;
      drag = null;
      if (wasMoved) return;

      // Hit test: first room labels (2D screen distance), then segment floor boxes.
      const rect = canvas.getBoundingClientRect();
      const px = e.clientX - rect.left;
      const py = e.clientY - rect.top;

      let bestRoom: string | null = null;
      let bestDist = 46;
      for (const l of labelsRef.current) {
        if (l.kind !== "room" || !l.camId) continue;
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
      // Test each segment's front-facing facade slab (south face + east face) and roof block.
      let bestT = Infinity;
      let hitFloor: { segIndex: number; floor: number } | null = null;
      for (const seg of SEGMENTS) {
        for (let f = 0; f < 5; f++) {
          const band = FLOOR_BAND_Y[f];
          // South facade band (z near southZ, facing default camera)
          let t = rayBox(
            origin,
            dir,
            [-63, band[0], seg.southZ - 0.5],
            [-30.5, band[1], seg.southZ + 1.5],
          );
          // East gable band (x near -31, z across building depth)
          const tEast = rayBox(
            origin,
            dir,
            [-31.6, band[0], seg.southZ - 17.5],
            [-30.0, band[1], seg.southZ + 1.0],
          );
          if (tEast !== null && (t === null || tEast < t)) t = tEast;
          if (t !== null && t < bestT) {
            bestT = t;
            hitFloor = { segIndex: seg.segIndex, floor: f + 1 };
          }
        }
        // Roof hit -> select that segment's current floor (or 1F).
        const roofT = rayBox(
          origin,
          dir,
          [-73, 19.2, seg.southZ - 18.5],
          [-28, 25.5, seg.southZ + 1.2],
        );
        if (roofT !== null && roofT < bestT) {
          bestT = roofT;
          hitFloor = { segIndex: seg.segIndex, floor: stateRef.current.selectedSeg === seg.segIndex && stateRef.current.selectedFloor ? stateRef.current.selectedFloor : 1 };
        }
      }
      if (hitFloor) {
        onSelectFloor(hitFloor.segIndex, hitFloor.floor);
        return;
      }

      // Clicking segment roof label cycles into focus.
      for (const l of labelsRef.current) {
        if (l.kind === "segment" && Math.abs(l.x - px) < 44 && Math.abs(l.y - py) < 28) {
          const nextFloor = selectedFloor ?? 1;
          onSelectFloor(l.segIndex, nextFloor);
          targetCamRef.current = FOCUS_VIEW(l.segIndex);
          scheduleDraw();
          return;
        }
      }
      void lastTap;
    };
    const onDblClick = () => {
      if (selectedSeg !== null) {
        targetCamRef.current = FOCUS_VIEW(selectedSeg);
      } else {
        targetCamRef.current = { ...DEFAULT_VIEW };
      }
      scheduleDraw();
    };
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const factor = e.deltaY > 0 ? 1.1 : 0.9;
      targetCamRef.current.span = Math.max(28, Math.min(190, targetCamRef.current.span * factor));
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
        targetCamRef.current.span = Math.max(28, Math.min(190, (pinch.span * pinch.dist) / d));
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
      meshesRef.current.forEach((m) => {
        if (m.vbo) gl.deleteBuffer(m.vbo);
        if (m.ibo) gl.deleteBuffer(m.ibo);
      });
      meshesRef.current = [];
      if (overlayBufRef.current) gl.deleteBuffer(overlayBufRef.current);
      if (pinBufRef.current) gl.deleteBuffer(pinBufRef.current);
      if (programRef.current) gl.deleteProgram(programRef.current);
      if (overlayProgramRef.current) gl.deleteProgram(overlayProgramRef.current);
      glRef.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const zoomBy = (factor: number) => {
    targetCamRef.current.span = Math.max(28, Math.min(190, targetCamRef.current.span * factor));
    scheduleDraw();
  };

  const resetView = () => {
    targetCamRef.current = { ...DEFAULT_VIEW };
    scheduleDraw();
  };

  return (
    <div ref={wrapRef} className="relative w-full overflow-hidden rounded-lg border border-border bg-card select-none">
      <div className="relative h-[440px] w-full sm:h-[540px]">
        <canvas ref={canvasRef} className="block h-full w-full touch-none" style={{ touchAction: "none" }} />

        {/* Top-left legend */}
        <div className="pointer-events-none absolute left-3 top-3 flex flex-wrap items-center gap-2 text-xs">
          <span className="rounded-md bg-background/95 px-2.5 py-1 font-medium text-foreground shadow-sm">
            齐盛高中 · 教学楼（一段 / 二段 / 三段）
          </span>
          {selectedSeg !== null && selectedFloor !== null ? (
            <span className="rounded-md bg-primary/90 px-2.5 py-1 text-primary-foreground shadow-sm">
              已选中 {SEGMENTS[selectedSeg].prefix}
              {FLOOR_SHORT_LABELS[selectedFloor - 1]} · 点教室标签播放
            </span>
          ) : (
            <span className="rounded-md bg-background/90 px-2.5 py-1 text-muted-foreground shadow-sm">
              点楼体立面选楼层 · 拖拽旋转 · 双指缩放
            </span>
          )}
        </div>

        {/* Right zoom controls */}
        <div className="absolute right-3 top-3 flex flex-col gap-1.5">
          <Button variant="outline" size="icon-sm" aria-label="放大视角" className="bg-background/95" onClick={() => zoomBy(0.8)}>
            <Plus className="size-4" />
          </Button>
          <Button variant="outline" size="icon-sm" aria-label="缩小视角" className="bg-background/95" onClick={() => zoomBy(1.25)}>
            <Minus className="size-4" />
          </Button>
          <Button
            variant="outline"
            size="icon-sm"
            aria-label="复位视角"
            className="bg-background/95"
            onClick={resetView}
          >
            <RotateCcw className="size-4" />
          </Button>
        </div>

        {/* Projected segment & room labels */}
        {!glError && modelReady
          ? labels.map((l) => (
              <button
                key={l.key}
                type="button"
                onClick={() => {
                  if (l.kind === "room" && l.camId) {
                    onOpenCamera(l.camId);
                  } else if (l.kind === "segment") {
                    const f = selectedFloor ?? 1;
                    onSelectFloor(l.segIndex, f);
                    targetCamRef.current = FOCUS_VIEW(l.segIndex);
                    scheduleDraw();
                  }
                }}
                onMouseEnter={() => setHoverLabel(l.key)}
                onMouseLeave={() => setHoverLabel((cur) => (cur === l.key ? null : cur))}
                style={{
                  left: `${Math.round(l.x)}px`,
                  top: `${Math.round(l.y)}px`,
                  transform: "translate(-50%, -50%)",
                  borderColor: l.kind === "segment" ? SEGMENTS[l.segIndex].accent : "#1d4ed8",
                  backgroundColor: l.kind === "room" ? "#2563eb" : "#ffffff",
                  color: l.kind === "room" ? "#ffffff" : undefined,
                }}
                className={cn(
                  "absolute z-10 flex flex-col items-center whitespace-nowrap rounded-md border px-2.5 py-1 shadow-md transition-colors",
                  l.kind === "segment" ? "text-sm font-bold hover:bg-muted" : "hover:bg-[#1d4ed8]",
                )}
              >
                <span
                  style={l.kind === "segment" ? { color: SEGMENTS[l.segIndex].accent } : undefined}
                  className="leading-tight"
                >
                  {l.text}
                </span>
                <span
                  style={l.kind === "room" ? { color: "#dbeafe" } : undefined}
                  className={cn("text-[10px] leading-tight", l.kind === "room" ? "" : "text-muted-foreground")}
                >
                  {l.sub}
                </span>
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
      </div>

      {/* Floor strip quick selector */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border bg-white/90 px-3 py-2.5">
        <div className="flex flex-wrap items-center gap-2">
          <Button
            size="sm"
            variant={selectedSeg === null ? "default" : "outline"}
            onClick={() => {
              onSelectFloor(-1, -1);
              resetView();
            }}
          >
            全景
          </Button>
          {SEGMENTS.map((seg) => (
            <div key={seg.prefix} className="flex items-center rounded-md border border-border bg-white p-0.5">
              <button
                type="button"
                onClick={() => {
                  targetCamRef.current = FOCUS_VIEW(seg.segIndex);
                  onSelectFloor(seg.segIndex, selectedSeg === seg.segIndex && selectedFloor ? selectedFloor : 1);
                  scheduleDraw();
                }}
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
                    onClick={() => {
                      targetCamRef.current = FOCUS_VIEW(seg.segIndex);
                      onSelectFloor(seg.segIndex, f);
                      scheduleDraw();
                    }}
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
        <span className="hidden text-xs text-muted-foreground md:inline">西端楼梯连廊相连 · 东立面朝南向</span>
      </div>
    </div>
  );
}
