import { useCallback, useEffect, useRef, useState } from "react";
import type { CSSProperties } from "react";
import { Expand, Keyboard, Lock, MousePointer2, Power, RefreshCw, Shrink, WifiOff } from "lucide-react";

import { FrameStage } from "@/components/frame-view";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { api, isApiError } from "@/lib/api";
import { cn } from "@/lib/utils";
import { serverNow, serverTimeLeft, useServerNow } from "@/store/clock";
import { controlUnavailableReason, inputControlUnavailableReason, isPollMode } from "@/lib/presence";
import { useViewport } from "@/hooks/use-viewport";
import type { Device } from "@/lib/types";

const NORM = 10000;
const CONTROL_TTL_S = 600;
const PING_INTERVAL_MS = 3_000;

/** 触屏手势参数（对齐 Windows/安卓远程桌面的手感）。 */
const TOUCH_MOVE_SLOP_PX = 12;
const LONG_PRESS_MS = 450;
const DOUBLE_TAP_MS = 300;
const DOUBLE_TAP_SLOP_PX = 40;
const WHEEL_STEP_PX = 36;

/** 触控板模式参数（0.3.29）。 */
const PAD_MOVE_SLOP_PX = 8;
const PAD_LONG_PRESS_MS = 500;
const PAD_WHEEL_STEP_PX = 36;
const PAD_TOUCH_SENSITIVITY = 1.8;
const PAD_MOUSE_SENSITIVITY = 1.0;
const PAD_MOVE_THROTTLE_MS = 16;
/** 双指距离每变化 18% 算一格缩放（对数比，张开/捏合对称）。 */
const PAD_PINCH_LOG_STEP = Math.log(1.18);
/** 惯性滚动：每帧衰减系数、停止阈值（像素/帧）、帧长、单次最多补的格数。 */
const PAD_INERTIA_FRICTION = 0.92;
const PAD_INERTIA_MIN_PX = 1.5;
const PAD_INERTIA_FRAME_MS = 16;
const PAD_MAX_WHEEL_STEPS = 6;
/** Ctrl 的虚拟键码：双指缩放 = Ctrl+滚轮。 */
const VK_CONTROL = 0x11;

type ControlStatus = "idle" | "granting" | "connecting" | "streaming" | "error" | "closed";
type ControlMode = "video" | "pad";

interface ControlSession {
  token: string;
  /** Server clock: when the grant expires. Never compared to a local clock. */
  expiresAtMs: number;
  fps: number;
  quality: number;
  /** false = 触控板模式（不传输画面）。 */
  video: boolean;
}

const STATUS_LABEL: Record<ControlStatus, string> = {
  idle: "待机",
  granting: "申请授权",
  connecting: "连接通道",
  streaming: "实时传输",
  error: "通道错误",
  closed: "会话结束",
};

const STATUS_TONE: Record<ControlStatus, string> = {
  idle: "text-muted-foreground",
  granting: "text-warning",
  connecting: "text-warning",
  streaming: "text-success",
  error: "text-destructive",
  closed: "text-muted-foreground",
};

const STATUS_DOT: Record<ControlStatus, string> = {
  idle: "bg-faint",
  granting: "bg-warning animate-sm-pulse",
  connecting: "bg-warning animate-sm-pulse",
  streaming: "bg-success animate-sm-pulse",
  error: "bg-destructive",
  closed: "bg-faint",
};

/** Windows virtual-key codes for the keys that are not printable text. */
const VK_BY_KEY: Record<string, number> = {
  Backspace: 0x08,
  Tab: 0x09,
  Enter: 0x0d,
  Escape: 0x1b,
  " ": 0x20,
  PageUp: 0x21,
  PageDown: 0x22,
  End: 0x23,
  Home: 0x24,
  ArrowLeft: 0x25,
  ArrowUp: 0x26,
  ArrowRight: 0x27,
  ArrowDown: 0x28,
  Insert: 0x2d,
  Delete: 0x2e,
  Control: 0x11,
  Alt: 0x12,
  Shift: 0x10,
  Meta: 0x5b,
  CapsLock: 0x14,
  F1: 0x70,
  F2: 0x71,
  F3: 0x72,
  F4: 0x73,
  F5: 0x74,
  F6: 0x75,
  F7: 0x76,
  F8: 0x77,
  F9: 0x78,
  F10: 0x79,
  F11: 0x7a,
  F12: 0x7b,
};

function vkCodeFor(event: React.KeyboardEvent): number {
  const mapped = VK_BY_KEY[event.key];
  if (mapped !== undefined) return mapped;
  if (event.code.startsWith("Key") && event.code.length === 4) return event.code.charCodeAt(3);
  if (event.code.startsWith("Digit") && event.code.length === 6) return event.code.charCodeAt(5);
  return 0;
}

/**
 * US 布局下 ASCII 可打印字符 → Windows VK + 是否需要 Shift。
 * 锁屏/Winlogon 密码框不接受 KEYEVENTF_UNICODE 注入，物理键盘输入必须走真实 VK。
 */
function asciiKeyFor(ch: string): { code: number; shift: boolean } | null {
  if (ch.length !== 1) return null;
  const code = ch.charCodeAt(0);
  if (code >= 0x61 && code <= 0x7a) return { code: code - 0x20, shift: false };
  if (code >= 0x41 && code <= 0x5a) return { code, shift: true };
  if (code >= 0x30 && code <= 0x39) return { code, shift: false };
  const map: Record<string, [number, boolean]> = {
    " ": [0x20, false],
    "!": [0x31, true],
    "@": [0x32, true],
    "#": [0x33, true],
    $: [0x34, true],
    "%": [0x35, true],
    "^": [0x36, true],
    "&": [0x37, true],
    "*": [0x38, true],
    "(": [0x39, true],
    ")": [0x30, true],
    "-": [0xbd, false],
    _: [0xbd, true],
    "=": [0xbb, false],
    "+": [0xbb, true],
    "[": [0xdb, false],
    "{": [0xdb, true],
    "]": [0xdd, false],
    "}": [0xdd, true],
    "\\": [0xdc, false],
    "|": [0xdc, true],
    ";": [0xba, false],
    ":": [0xba, true],
    "'": [0xde, false],
    '"': [0xde, true],
    ",": [0xbc, false],
    "<": [0xbc, true],
    ".": [0xbe, false],
    ">": [0xbe, true],
    "/": [0xbf, false],
    "?": [0xbf, true],
    "`": [0xc0, false],
    "~": [0xc0, true],
  };
  const entry = map[ch];
  return entry ? { code: entry[0], shift: entry[1] } : null;
}

/** One telemetry cell of the live status strip. */
function LiveMetric({
  label,
  value,
  unit,
  hint,
  tone,
}: {
  label: string;
  value: string;
  unit?: string;
  hint?: string;
  tone?: string;
}) {
  return (
    <div className="min-w-0 px-6 py-3">
      <p className="truncate text-xs font-medium tracking-[0.08em] text-muted-foreground uppercase">{label}</p>
      <p className={cn("tnum mt-1.5 truncate text-lg font-semibold leading-none tracking-[-0.02em]", tone ?? "text-foreground")}>
        {value}
        {unit ? <span className="ml-0.5 text-xs font-medium text-faint">{unit}</span> : null}
      </p>
      {hint ? <p className="mt-1 truncate text-xs text-faint">{hint}</p> : null}
    </div>
  );
}

interface Props {
  device: Device;
}

/** 画面 / 触控板模式切换。切换会结束当前会话（两种模式的 grant 不同）。 */
function ControlModeToggle({
  mode,
  onChange,
  disabled,
}: {
  mode: ControlMode;
  onChange: (next: ControlMode) => void;
  disabled?: boolean;
}) {
  const options: { value: ControlMode; label: string }[] = [
    { value: "video", label: "画面" },
    { value: "pad", label: "触控板" },
  ];
  return (
    <div
      role="tablist"
      aria-label="控制模式"
      className="inline-flex min-h-9 items-center rounded-md border border-border bg-card p-0.5"
    >
      {options.map((option) => (
        <button
          key={option.value}
          type="button"
          role="tab"
          aria-selected={mode === option.value}
          disabled={disabled}
          onClick={() => onChange(option.value)}
          className={cn(
            "min-h-8 rounded-sm px-3 text-xs font-medium transition-colors disabled:cursor-not-allowed disabled:opacity-50",
            mode === option.value
              ? "bg-foreground text-background"
              : "text-muted-foreground hover:text-foreground",
          )}
        >
          {option.label}
        </button>
      ))}
    </div>
  );
}

const OBSF_MAGIC = [0x4f, 0x42, 0x53, 0x46] as const;
const OBSF_HEADER_BYTES = 10;
const KEYFRAME_REQUEST_MIN_MS = 600;

interface ControlContainerTile {
  x: number;
  y: number;
  w: number;
  h: number;
  offset: number;
  length: number;
}

interface ControlContainer {
  seq: number;
  base: number;
  width: number;
  height: number;
  hasFull: boolean;
  fullLen: number;
  bodyStart: number;
  tiles: ControlContainerTile[];
}

type DecodedFrameImage = ImageBitmap | HTMLImageElement;

function hasObsfMagic(bytes: Uint8Array): boolean {
  return (
    bytes.length >= OBSF_HEADER_BYTES &&
    bytes[0] === OBSF_MAGIC[0] &&
    bytes[1] === OBSF_MAGIC[1] &&
    bytes[2] === OBSF_MAGIC[2] &&
    bytes[3] === OBSF_MAGIC[3]
  );
}

/** 解析 0.3.43 分块增量容器头（与 agent core/control_frame.py 同格式）。 */
function parseControlContainer(bytes: Uint8Array): ControlContainer | null {
  if (!hasObsfMagic(bytes) || bytes[4] !== 1) return null;
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const headerLen = view.getUint32(6, false);
  if (headerLen <= 0 || headerLen > 64 * 1024 || bytes.length < OBSF_HEADER_BYTES + headerLen) return null;
  const bodyStart = OBSF_HEADER_BYTES + headerLen;
  try {
    const header = JSON.parse(new TextDecoder("utf-8").decode(bytes.subarray(OBSF_HEADER_BYTES, bodyStart))) as Record<
      string,
      unknown
    >;
    if (!header || header.v !== 1) return null;
    const seq = Number(header.seq);
    const base = Number(header.base);
    const width = Number(header.w);
    const height = Number(header.h);
    const fullLen = Number(header.fl ?? 0);
    if (
      !Number.isFinite(seq) ||
      !Number.isFinite(base) ||
      !Number.isFinite(width) ||
      !Number.isFinite(height) ||
      !Number.isFinite(fullLen) ||
      width <= 0 ||
      height <= 0 ||
      fullLen < 0 ||
      bodyStart + fullLen > bytes.length
    ) {
      return null;
    }
    const rawTiles = Array.isArray(header.tiles) ? header.tiles : [];
    const tiles: ControlContainerTile[] = [];
    const bodyEnd = bytes.length - bodyStart;
    for (const raw of rawTiles) {
      if (!Array.isArray(raw) || raw.length !== 6) return null;
      const [x, y, w, h, offset, length] = raw.map((value) => Number(value));
      if (
        !Number.isFinite(x) ||
        !Number.isFinite(y) ||
        !Number.isFinite(w) ||
        !Number.isFinite(h) ||
        !Number.isFinite(offset) ||
        !Number.isFinite(length) ||
        x < 0 ||
        y < 0 ||
        w <= 0 ||
        h <= 0 ||
        x + w > width ||
        y + h > height ||
        offset < fullLen ||
        length <= 0 ||
        offset + length > bodyEnd
      ) {
        return null;
      }
      tiles.push({ x, y, w, h, offset, length });
    }
    const hasFull = (bytes[5] & 1) !== 0;
    if (hasFull ? fullLen <= 0 : fullLen !== 0 || tiles.length === 0) return null;
    return { seq, base, width, height, hasFull, fullLen, bodyStart, tiles };
  } catch {
    return null;
  }
}

async function readBlobBytes(blob: Blob): Promise<Uint8Array> {
  if (typeof blob.arrayBuffer === "function") {
    return new Uint8Array(await blob.arrayBuffer());
  }
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      if (reader.result instanceof ArrayBuffer) {
        resolve(new Uint8Array(reader.result));
      } else {
        reject(new Error("无法读取画面帧"));
      }
    };
    reader.onerror = () => reject(reader.error ?? new Error("无法读取画面帧"));
    reader.readAsArrayBuffer(blob);
  });
}

function decodeImageWithElement(blob: Blob): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const url = URL.createObjectURL(blob);
    const image = new Image();
    image.onload = () => {
      URL.revokeObjectURL(url);
      resolve(image);
    };
    image.onerror = () => {
      URL.revokeObjectURL(url);
      reject(new Error("画面帧解码失败"));
    };
    image.src = url;
  });
}

async function decodeFrameImage(blob: Blob): Promise<DecodedFrameImage> {
  if (typeof createImageBitmap === "function") {
    try {
      return await createImageBitmap(blob);
    } catch {
      /* 某些 WebView 的 createImageBitmap 对 JPEG 支持不全，退回 <img> 解码 */
    }
  }
  return decodeImageWithElement(blob);
}

function closeDecodedImage(image: DecodedFrameImage): void {
  if (typeof ImageBitmap !== "undefined" && image instanceof ImageBitmap) image.close();
}

function decodedImageSize(image: DecodedFrameImage): { width: number; height: number } {
  if (image instanceof HTMLImageElement) {
    return { width: image.naturalWidth, height: image.naturalHeight };
  }
  return { width: image.width, height: image.height };
}

/** 4409 等关闭码的真实原因文案（0.3.43：不再把所有 4409 都写成“仅轮询”）。 */
function closeMessage(code: number, reason: string): string {
  if (code === 4408) return "控制会话已到期，请重新开始。";
  if (code === 4410) return "控制会话已撤销。";
  if (code === 4411) return reason ? `受控端已结束实时控制（${reason}）` : "受控端已结束实时控制。";
  if (code === 4409) {
    if (reason === "no realtime channel" || reason === "agent cannot stream control") {
      return "受控端当前没有实时通道，实时控制不可用。";
    }
    if (reason === "agent unreachable") return "受控端链路不可达，实时控制已结束。";
    if (reason === "realtime channel lost") return "实时链路已中断，控制会话已结束。";
    if (reason === "control channel closed") return "控制通道已关闭，实时控制已结束。";
    return reason ? `实时通道已关闭（${reason}）` : "实时通道已关闭，实时控制不可用。";
  }
  if (code === 1000) return "控制会话已结束";
  return reason ? `控制会话已结束（${reason}）` : "控制会话已结束";
}

/**
 * Real-time control.
 *
 * Time handling is the point of this rewrite (A12):
 *  - The grant's `expires_at_ms` is a *server* timestamp; the countdown and the
 *    expiry watchdog compare it with `serverNow()`, never with `Date.now()`. If
 *    the clock is not calibrated yet the view says so instead of guessing.
 *  - `performance.now()` appears only for the input throttle and the ping
 *    round-trip: it is a monotonic stopwatch, not a wall clock.
 *
 * Session hygiene:
 *  - Stopping revokes the grant on the server; closing the tab does too.
 *  - If the device loses its live carrier mid-session, the grant is revoked and
 *    the socket closed, so no orphan control stream keeps running for its TTL.
 *  - `onerror` always closes the socket, which also prevents a second socket
 *    from being opened on top of a half-dead one.
 */
export function LiveView({ device }: Props) {
  const [status, setStatus] = useState<ControlStatus>("idle");
  const [message, setMessage] = useState("");
  const [session, setSession] = useState<ControlSession | null>(null);
  const [hasFrame, setHasFrame] = useState(false);
  const [natural, setNatural] = useState({ width: 0, height: 0 });
  const [fps, setFps] = useState(0);
  const [rttMs, setRttMs] = useState<number | null>(null);
  const [textValue, setTextValue] = useState("");
  const [forceVk, setForceVk] = useState(false);
  const [unlockPassword, setUnlockPassword] = useState("");
  const [isFullscreen, setIsFullscreen] = useState(false);
  // 手表 WebView 的 Fullscreen API 多半被禁用：调用不存在、被拒或解析成功却
  // 永远不触发 fullscreenchange。检测到任何一种情况就退回 CSS 固定层全屏
  // （pseudoFullscreen）——画面铺满表盘，靠右上角按钮退出。
  const [pseudoFullscreen, setPseudoFullscreen] = useState(false);
  // W5: stage 节点也暴露成 state。初始不可控制（polling/offline）时 stage 根本
  // 没渲染，滚轮监听不能只依赖稳定的 send；节点出现/消失时 effect 需要重绑。
  const [stageNode, setStageNode] = useState<HTMLDivElement | null>(null);
  // 0.3.29：控制模式。切换模式会结束当前会话（grant 的 video 标志不同）。
  const [mode, setMode] = useState<ControlMode>("video");
  const [padNode, setPadNode] = useState<HTMLDivElement | null>(null);
  // 触控板每秒输入事件数（触控板模式唯一的"传输"指标）。
  const [inputRate, setInputRate] = useState(0);

  const socketRef = useRef<WebSocket | null>(null);
  const sessionRef = useRef<ControlSession | null>(null);
  const stageRef = useRef<HTMLDivElement | null>(null);
  // W1: 异步启动世代。stop()、设备切换、卸载都会推进它；grant 返回后只要
  // 世代对不上就说明这次启动已作废，必须撤销 grant、绝不能装回会话。
  const lifecycleGenRef = useRef(0);
  // W1: 卸载检查。世代号在 effect 清理里会推进，这里再保留一个显式的
  // "已卸载" 标记，异步返回后双重确认。
  const mountedRef = useRef(true);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  // 0.3.43：分块增量渲染状态——异步解码串行链、当前基底序号、关键帧请求限频。
  const renderGenRef = useRef(0);
  // 0.3.45：改为「最新优先邮箱 + 单消费者」。旧实现把每帧都串进 Promise 链
  // 逐帧解码，链路一旦抖一下浏览器就要把积压的 5~10 帧按时间顺序慢慢放完
  // （表现为点击后固定晚 1.5~2s 才看到反馈）。现在信箱里永远只留尚未画的
  // 帧，消费者取帧时把连续 delta 合并成一帧一次性画，直接跳到最新画面。
  const frameMailboxRef = useRef<Array<{ blob: Blob; socket: WebSocket; generation: number }>>([]);
  const renderRunningRef = useRef(false);
  const lastSeqRef = useRef(0);
  const lastKeyframeReqRef = useRef(0);
  const lastMoveRef = useRef(0);
  const frameCountRef = useRef(0);
  const pingAtRef = useRef(0);
  // F41: 修饰键按下状态——keydown 对修饰键只发 down、keyup 补 up，组合键
  // （Ctrl+C / Alt+F4 / Win 组合）才可用；repeat 事件靠该集合去重。
  const heldModifiersRef = useRef<Set<number>>(new Set());
  // W4: 已按下但可能永远收不到 pointerup 的鼠标键；失焦/停止时补发 up。
  const heldButtonsRef = useRef<Set<number>>(new Set());
  // W4: 最后一次归一化坐标（0..NORM）。补发鼠标 up 必须带真实坐标——agent
  // 收到 mouse 事件会先移动光标，用 0,0 会把远端光标拖到左上角。
  const lastPointRef = useRef({ x: NORM / 2, y: NORM / 2 });
  // 触屏手势状态：单指点按/双击/长按拖拽、双指滚轮（与 Pointer 事件互斥）。
  const touchRef = useRef({
    startX: 0,
    startY: 0,
    lastX: 0,
    lastY: 0,
    moved: false,
    dragging: false,
    longPress: 0,
    lastTapAt: 0,
    lastTapX: 0,
    lastTapY: 0,
    twoFinger: false,
    wheelY: 0,
    wheelAccum: 0,
  });
  // 触控板模式状态（相对位移、双击拖拽、长按右键、双指滚轮）。
  const padRef = useRef({
    pointers: new Map<number, { x: number; y: number }>(),
    lastX: 0,
    lastY: 0,
    startX: 0,
    startY: 0,
    moved: false,
    downAt: 0,
    longPress: 0,
    longPressed: false,
    secondTap: false,
    lastTapAt: 0,
    lastTapX: 0,
    lastTapY: 0,
    dragging: false,
    mouseDown: false,
    twoFinger: false,
    twoFingerMoved: false,
    wheelY: 0,
    wheelAccum: 0,
    accX: 0,
    accY: 0,
    /** 双指初始间距与已消费的缩放格数（捏合/张开）。 */
    pinchDist: 0,
    pinchLog: 0,
    /** 双指抬起后的惯性速度（格/帧）与帧定时器。 */
    inertia: 0,
    inertiaTimer: 0,
    /** 双指最后一次产生位移的时间戳（抬手前停住则清零惯性）。 */
    lastMoveAt: 0,
  });
  const lastPadMoveRef = useRef(0);
  const inputCountRef = useRef(0);

  const uid = device.uid;
  const issue = controlUnavailableReason(device.presence);
  const padIssue = inputControlUnavailableReason(device.presence, device.agent_version);
  const capture = device.presence.capture;
  const captureSessionState = capture?.session_state ?? "";
  const secureDesktop =
    captureSessionState === "LOCKED" ||
    captureSessionState === "LOGON_UI" ||
    captureSessionState === "SECURE_DESKTOP" ||
    (!!capture?.desktop && capture.desktop.toLowerCase() !== "default");
  // W1: 授权请求在途时设备可能失去实时能力。这种情况下世代号不会变（没有
  // 调用 stop），但 start 的闭包拿到的是发起时的旧 issue，所以用 ref 读"当前"
  // 可用性，授权返回后再判一次。在 effect 里同步，避免渲染期写 ref。
  const issueRef = useRef(issue);
  useEffect(() => {
    issueRef.current = issue;
  }, [issue]);
  const padIssueRef = useRef(padIssue);
  useEffect(() => {
    padIssueRef.current = padIssue;
  }, [padIssue]);
  const viewport = useViewport();
  const watch = viewport === "watch";
  // Subscribes to the single 1 Hz ticker so the countdown ages while visible.
  const now = useServerNow();

  // Presentation only: while the stage is fullscreen it should fill the screen
  // instead of keeping the letterboxed 16:9 desktop size.
  useEffect(() => {
    const sync = () => setIsFullscreen(Boolean(document.fullscreenElement));
    document.addEventListener("fullscreenchange", sync);
    return () => document.removeEventListener("fullscreenchange", sync);
  }, []);

  // 会话结束（到期/断开/主动停止）时一并退出 CSS 全屏，避免盖住状态提示。
  useEffect(() => {
    if (!session) setPseudoFullscreen(false);
  }, [session]);

  const fullscreen = isFullscreen || pseudoFullscreen;

  const stageSizeStyle: CSSProperties | undefined = fullscreen
    ? { width: "100%", height: "100%" }
    : viewport === "desktop"
      ? { width: "min(100%, max(20rem, calc((100vh - 26rem) * 16 / 9)))" }
      : undefined;

  const send = useCallback((payload: Record<string, unknown>) => {
    const socket = socketRef.current;
    if (socket && socket.readyState === WebSocket.OPEN) {
      socket.send(JSON.stringify(payload));
    }
  }, []);

  const closeSocket = useCallback(() => {
    const socket = socketRef.current;
    socketRef.current = null;
    if (socket && socket.readyState <= WebSocket.OPEN) socket.close();
  }, []);

  /**
   * W4：释放所有“本地已压下、但 up 帧可能永远收不到”的输入。
   *
   * 浏览器失焦、页面隐藏、停止会话或通道断开时，keyup / pointerup /
   * touchend 不会再派发到 stage；远端会把 Ctrl/Shift/Alt/Meta 或鼠标键一直
   * 按住（下次点击变成组合键/拖拽），直到 agent 侧兜底超时。这里主动补发
   * up 帧并清空本地状态。socket 已关时 send() 是 no-op，所以断线清理可以
   * 复用同一函数。
   */
  const releaseAllInputs = useCallback(() => {
    const point = lastPointRef.current;
    // 触控板会话没有绝对坐标：释放帧必须用相对增量，否则会把远端光标
    // 拽到上次画面坐标（画面模式才有的值）。
    const relative = sessionRef.current?.video === false;
    const releaseEvent = (button: number) =>
      relative
        ? { kind: "mouse", action: "up", button, relative: true, dx: 0, dy: 0 }
        : { kind: "mouse", action: "up", button, x: point.x, y: point.y, norm: true };
    for (const button of heldButtonsRef.current) {
      send({ type: "input", ev: releaseEvent(button) });
    }
    heldButtonsRef.current.clear();

    // 触屏长按拖拽同样可能收不到 touchend。
    const touch = touchRef.current;
    if (touch.longPress) {
      window.clearTimeout(touch.longPress);
      touch.longPress = 0;
    }
    if (touch.dragging) {
      touch.dragging = false;
      send({ type: "input", ev: releaseEvent(1) });
    }
    touch.twoFinger = false;
    touch.wheelAccum = 0;
    touch.moved = false;

    // 触控板状态同样要清：长按右键计时器、双击拖拽、双指滚动。
    const pad = padRef.current;
    if (pad.longPress) {
      window.clearTimeout(pad.longPress);
      pad.longPress = 0;
    }
    if (pad.dragging) {
      pad.dragging = false;
      send({ type: "input", ev: releaseEvent(1) });
    }
    pad.pointers.clear();
    pad.twoFinger = false;
    pad.wheelAccum = 0;
    pad.secondTap = false;
    pad.accX = 0;
    pad.accY = 0;
    pad.pinchDist = 0;
    pad.pinchLog = 0;
    pad.longPressed = false;
    pad.lastMoveAt = 0;
    // 惯性定时器必须停：会话结束后它还会继续往死通道发滚轮。
    if (pad.inertiaTimer) {
      window.clearInterval(pad.inertiaTimer);
      pad.inertiaTimer = 0;
    }
    pad.inertia = 0;

    for (const code of heldModifiersRef.current) {
      send({ type: "input", ev: { kind: "key", code, down: false } });
    }
    heldModifiersRef.current.clear();
  }, [send]);

  const stop = useCallback(
    (nextMessage = "") => {
      // W1：任何停止（用户点击、失能、卸载、换设备）都让在途的 start 过期；
      // 它返回后走撤销分支，而不是把会话重新装回来。
      lifecycleGenRef.current += 1;
      // W4：先补发 up 帧再关 socket——停止/失焦时本地不会再产生 keyup。
      releaseAllInputs();
      const active = sessionRef.current;
      sessionRef.current = null;
      setSession(null);
      closeSocket();
      if (active) {
        // Best-effort cleanup; the server also expires the grant on its own.
        void api.revokeControl(uid, active.token).catch(() => undefined);
      }
      renderGenRef.current += 1;
      frameMailboxRef.current = [];
      lastSeqRef.current = 0;
      // keepMounted 下切换设备时组件不重挂载：清掉上一台的画面尺寸与 RTT，
      // 否则下一台的第一帧绘制之前，指针坐标仍按旧设备宽高比换算
      // （会点到错误位置），RTT 也显示上一台的值。
      setNatural({ width: 0, height: 0 });
      setRttMs(null);
      const canvas = canvasRef.current;
      if (canvas) {
        const ctx = canvas.getContext("2d");
        if (ctx) ctx.clearRect(0, 0, canvas.width, canvas.height);
      }
      setHasFrame(false);
      setFps(0);
      setStatus(nextMessage ? "closed" : "idle");
      setMessage(nextMessage);
    },
    [closeSocket, releaseAllInputs, uid],
  );

  // W1/W4：卸载（包括 keepMounted 下切换设备导致 stop 依赖变化）时标记
  // 已卸载并作废在途启动；releaseAllInputs 已经在 stop 里。
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      stop("");
    };
  }, [stop]);

  // W4：窗口失焦 / 页面隐藏时 keyup 与 pointerup 不会再来，统一补发释放帧。
  // 控制区域自身的失焦（Tab 离开 stage、点进文本输入框）在 JSX 的 onBlur 处理。
  useEffect(() => {
    const onBlur = () => releaseAllInputs();
    const onVisibility = () => {
      if (document.visibilityState === "hidden") releaseAllInputs();
    };
    window.addEventListener("blur", onBlur);
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      window.removeEventListener("blur", onBlur);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [releaseAllInputs]);

  // A device that falls back to polling (or goes offline) cannot carry input:
  // revoke the grant instead of leaving a control stream running unseen.
  useEffect(() => {
    if (!session) return;
    const blocking = session.video ? issue : padIssue;
    if (blocking) stop(blocking);
  }, [issue, padIssue, session, stop]);

  // Frame-rate / input-rate counter and expiry watchdog, both server-clock based.
  useEffect(() => {
    if (!session) return;
    const timer = window.setInterval(() => {
      setFps(frameCountRef.current);
      frameCountRef.current = 0;
      setInputRate(inputCountRef.current);
      inputCountRef.current = 0;
      const current = serverNow();
      if (current !== null && current >= session.expiresAtMs) stop("控制会话已到期");
    }, 1000);
    return () => window.clearInterval(timer);
  }, [session, stop]);

  // Round-trip measurement: `performance.now()` is the monotonic stopwatch.
  useEffect(() => {
    if (status !== "streaming") return;
    const timer = window.setInterval(() => {
      const socket = socketRef.current;
      if (socket?.readyState === WebSocket.OPEN) {
        pingAtRef.current = performance.now();
        socket.send(JSON.stringify({ type: "ping" }));
      }
    }, PING_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [status]);

  const requestKeyframe = (socket: WebSocket): void => {
    const now = performance.now();
    if (now - lastKeyframeReqRef.current < KEYFRAME_REQUEST_MIN_MS) return;
    lastKeyframeReqRef.current = now;
    if (socket.readyState === WebSocket.OPEN) {
      socket.send(JSON.stringify({ type: "keyframe" }));
    }
  };

  /**
   * 0.3.43：把一帧二进制载荷画到常驻 Canvas 上。
   * - OBSF FULL：整帧重绘并作为新基底（可附带合并后的补丁格子）；
   * - OBSF delta：仅当序号接得上上一帧时逐格叠加，否则请求整帧关键帧；
   * - 裸 JPEG：兼容旧受控端的整帧路径。
   * 由 drainFrameMailbox 单消费者调用（同时最多一帧在画），避免异步乱序把旧帧盖到新帧上。
   */
  const applyFrameBlob = async (blob: Blob, socket: WebSocket, generation: number): Promise<void> => {
    const canvas = canvasRef.current;
    const ctx = canvas?.getContext("2d");
    if (!canvas || !ctx) return;
    const stale = () =>
      renderGenRef.current !== generation || socketRef.current !== socket || !mountedRef.current;
    const bytes = await readBlobBytes(blob);
    if (stale()) return;

    if (hasObsfMagic(bytes)) {
      const container = parseControlContainer(bytes);
      if (!container) {
        requestKeyframe(socket);
        return;
      }
      const drawTiles = async (): Promise<boolean> => {
        for (const tile of container.tiles) {
          const start = container.bodyStart + tile.offset;
          const tileBlob = new Blob([bytes.slice(start, start + tile.length)], { type: "image/jpeg" });
          const image = await decodeFrameImage(tileBlob);
          try {
            if (stale()) return false;
            ctx.drawImage(image as CanvasImageSource, tile.x, tile.y, tile.w, tile.h);
          } finally {
            closeDecodedImage(image);
          }
        }
        return true;
      };

      if (container.hasFull) {
        if (canvas.width !== container.width || canvas.height !== container.height) {
          canvas.width = container.width;
          canvas.height = container.height;
        } else {
          ctx.clearRect(0, 0, canvas.width, canvas.height);
        }
        try {
          const fullBlob = new Blob(
            [bytes.slice(container.bodyStart, container.bodyStart + container.fullLen)],
            { type: "image/jpeg" },
          );
          const image = await decodeFrameImage(fullBlob);
          try {
            if (stale()) return;
            ctx.drawImage(image as CanvasImageSource, 0, 0, container.width, container.height);
          } finally {
            closeDecodedImage(image);
          }
        } catch {
          requestKeyframe(socket);
          return;
        }
        try {
          if (!(await drawTiles())) return;
        } catch {
          requestKeyframe(socket);
          return;
        }
        lastSeqRef.current = container.seq;
        setNatural((prev) =>
          prev.width === container.width && prev.height === container.height
            ? prev
            : { width: container.width, height: container.height },
        );
        setHasFrame(true);
        frameCountRef.current += 1;
        return;
      }

      if (
        lastSeqRef.current !== container.base ||
        canvas.width !== container.width ||
        canvas.height !== container.height
      ) {
        requestKeyframe(socket);
        return;
      }
      try {
        if (!(await drawTiles())) return;
      } catch {
        requestKeyframe(socket);
        return;
      }
      lastSeqRef.current = container.seq;
      frameCountRef.current += 1;
      return;
    }

    // 旧版受控端裸 JPEG：整帧解码重绘，并重置增量基底序号。
    try {
      const image = await decodeFrameImage(blob);
      try {
        if (stale()) return;
        const size = decodedImageSize(image);
        if (!size.width || !size.height) return;
        if (canvas.width !== size.width || canvas.height !== size.height) {
          canvas.width = size.width;
          canvas.height = size.height;
        } else {
          ctx.clearRect(0, 0, canvas.width, canvas.height);
        }
        ctx.drawImage(image as CanvasImageSource, 0, 0, size.width, size.height);
        lastSeqRef.current = 0;
        setNatural((prev) =>
          prev.width === size.width && prev.height === size.height ? prev : { width: size.width, height: size.height },
        );
        setHasFrame(true);
        frameCountRef.current += 1;
      } finally {
        closeDecodedImage(image);
      }
    } catch {
      /* 单帧损坏不应结束会话 */
    }
  };

  /**
   * 0.3.45：最新优先渲染——把信箱里尚未画的连续增量合并成一帧一次性绘制。
   * 旧实现逐帧串行 await 解码，链路抖动后浏览器会按时间顺序慢慢放完积压的
   * 5~10 帧（点击反馈固定晚 1.5~2s）。合并补丁后**不丢序号、不断增量链**：
   * 每组补丁仍按先后顺序叠加，只是被后面补丁完整覆盖的旧补丁无需解码。
   */
  const drainFrameMailbox = async (): Promise<void> => {
    if (renderRunningRef.current) return;
    renderRunningRef.current = true;
    try {
      for (;;) {
        const box = frameMailboxRef.current;
        const first = box.shift();
        if (!first) return;
        const batchInput = [first, ...box.splice(0, box.length)];
        type Parsed = { bytes: Uint8Array; container: ControlContainer | null; raw: Blob; socket: WebSocket; generation: number };
        const parsed: Parsed[] = [];
        for (const item of batchInput) {
          try {
            const bytes = await readBlobBytes(item.blob);
            parsed.push({
              bytes,
              container: hasObsfMagic(bytes) ? parseControlContainer(bytes) : null,
              raw: item.blob,
              socket: item.socket,
              generation: item.generation,
            });
          } catch {
            /* 单帧读取失败跳过 */
          }
        }
        if (!parsed.length) continue;
        const head = parsed[0];
        if (renderGenRef.current !== head.generation || socketRef.current !== head.socket) continue;

        // 从尾部往前找最近的「重置基底帧」（FULL 容器或裸 JPEG）：它之前的帧全都不用画。
        let anchorIdx = -1;
        for (let i = parsed.length - 1; i >= 0; i--) {
          const c = parsed[i].container;
          if (!c || c.hasFull) {
            anchorIdx = i;
            break;
          }
        }

        if (anchorIdx >= 0) {
          // 先画这个 FULL/裸 JPEG 锚点，再把它后面紧接的 delta 合并画上。
          const a = parsed[anchorIdx];
          await applyFrameBlob(a.raw, a.socket, a.generation);
          const rest = parsed.slice(anchorIdx + 1).filter((p) => p.container && !p.container.hasFull);
          if (rest.length > 0) {
            await drawDeltaBatch(rest as Array<Parsed & { container: ControlContainer }>, head.socket, head.generation);
          }
        } else {
          const deltas = parsed.filter((p) => p.container && !p.container.hasFull);
          if (deltas.length > 0) {
            await drawDeltaBatch(deltas as Array<Parsed & { container: ControlContainer }>, head.socket, head.generation);
          }
        }
      }
    } finally {
      renderRunningRef.current = false;
      if (frameMailboxRef.current.length > 0) void drainFrameMailbox();
    }
  };

  const drawDeltaBatch = async (
    batch: Array<{
      bytes: Uint8Array;
      container: ControlContainer;
      socket: WebSocket;
      generation: number;
    }>,
    socket: WebSocket,
    generation: number,
  ): Promise<void> => {
    const canvas = canvasRef.current;
    const ctx = canvas?.getContext('2d');
    if (!canvas || !ctx) return;
    const stale = () =>
      renderGenRef.current !== generation || socketRef.current !== socket || !mountedRef.current;
    const first = batch[0].container;
    if (
      canvas.width !== first.width ||
      canvas.height !== first.height ||
      lastSeqRef.current !== first.base
    ) {
      requestKeyframe(socket);
      return;
    }
    // 验证批次内部链条连续（不合规的截断到最后一个连续帧）：
    let upto = 1;
    while (upto < batch.length && batch[upto].container.base === batch[upto - 1].container.seq) {
      upto++;
    }
    const run = batch.slice(0, upto);
    const finalSeq = run[run.length - 1].container.seq;

    type Entry = { bytes: Uint8Array; bodyStart: number; t: ControlContainerTile };
    const entries: Entry[] = [];
    for (const item of run) {
      for (const t of item.container.tiles) {
        entries.push({ bytes: item.bytes, bodyStart: item.container.bodyStart, t });
      }
    }
    // 被后续补丁完整覆盖（或同矩形重复）的旧补丁无需解码绘制——这是合并省时的核心。
    const todo: Entry[] = [];
    for (let i = 0; i < entries.length; i++) {
      const a = entries[i].t;
      const coveredByLater = entries.slice(i + 1).some(
        (b) =>
          b.t.x <= a.x &&
          b.t.y <= a.y &&
          b.t.x + b.t.w >= a.x + a.w &&
          b.t.y + b.t.h >= a.y + a.h,
      );
      if (!coveredByLater) todo.push(entries[i]);
    }
    try {
      for (const { bytes, bodyStart, t } of todo) {
        const start = bodyStart + t.offset;
        const tileBlob = new Blob([bytes.slice(start, start + t.length)], { type: "image/jpeg" });
        const image = await decodeFrameImage(tileBlob);
        try {
          if (stale()) return;
          ctx.drawImage(image as CanvasImageSource, t.x, t.y, t.w, t.h);
        } finally {
          closeDecodedImage(image);
        }
      }
      lastSeqRef.current = finalSeq;
      frameCountRef.current += 1;
    } catch {
      requestKeyframe(socket);
    }
  };

  const start = async () => {
    const video = mode === "video";
    const blocked = video ? issue : padIssue;
    if (blocked) return;
    stop("");
    // W1：stop() 已推进过一次世代，这里再领一个本次启动专属的世代号。
    const generation = ++lifecycleGenRef.current;
    setStatus("granting");
    setMessage("正在申请控制会话…");
    // 记录已签发的 grant：任何失败/过时分支都要把它还给服务端，否则控制流
    // 会一直占着设备直到 TTL（600s）到期。
    let grantedToken = "";
    try {
      const grant = await api.grantControl(uid, CONTROL_TTL_S, video);
      grantedToken = grant.token;
      // W1：授权返回得比停止/卸载/换设备更晚。此时绝不能写 sessionRef、更
      // 不能开 WS；立即撤销 grant，避免"用户已经离开，远程控制却刚开始"。
      if (!mountedRef.current || generation !== lifecycleGenRef.current) {
        void api.revokeControl(uid, grantedToken).catch(() => undefined);
        return;
      }
      // W1：授权等待期间设备失去实时能力（presence 变化不推进世代）：同样
      // 撤销，绝不打开一条没人看得到的控制流。
      const currentIssue = video ? issueRef.current : padIssueRef.current;
      if (currentIssue) {
        void api.revokeControl(uid, grantedToken).catch(() => undefined);
        setStatus("idle");
        setMessage(currentIssue);
        return;
      }
      const next: ControlSession = {
        token: grant.token,
        expiresAtMs: grant.expires_at_ms,
        fps: grant.fps,
        quality: grant.quality,
        video: grant.video ?? video,
      };
      sessionRef.current = next;
      setSession(next);
      setStatus("connecting");
      setMessage("正在建立实时通道…");

      // 控制观看 WS 的候选域名按序尝试（优先序非锁定）：不同设备/网络到
      // 各域名的质量不同，某个域名握不起手（超时/被 CDN 掐断）就切下一个，
      // 同源 host 永远是最后回退（2026-10-25 生产事故：国内 CDN 静默掐断
      // 长连 WS，单一同源连接必然周期性死）。
      const scheme = location.protocol === "https:" ? "wss" : "ws";
      const origins = [
        ...(grant.ws_bases ?? []).map((base) => base.replace(/^http/, "ws").replace(/\/+$/, "")),
        `${scheme}://${location.host}`,
      ].filter((value, index, all) => value && all.indexOf(value) === index);
      let originIndex = 0;
      let ready = false;

      const openSocket = (): void => {
        // 0.3.43：服务端只在观看端声明 delta=1 时协商分块增量；旧缓存前端不带
        // 此参数仍走全量 JPEG，新前端也可兼容不发容器的旧受控端。
        const socket = new WebSocket(
          `${origins[originIndex]}${grant.ws_path}?token=${encodeURIComponent(grant.token)}&delta=1`,
        );
        socket.binaryType = "blob";
        socketRef.current = socket;
        const renderGeneration = ++renderGenRef.current;
        frameMailboxRef.current = [];
        lastSeqRef.current = 0;
        lastKeyframeReqRef.current = 0;
        // 握手看的是服务端 ready 帧；9 秒没等到就视为该域名不可用。
        const handshakeTimeout = window.setTimeout(() => {
          if (!ready) socket.close();
        }, 9000);

        socket.onmessage = (event) => {
          // W1：已被 stop()/新连接替换的旧 socket 迟到的帧不得再写回舞台。
          if (socketRef.current !== socket) return;
          if (typeof event.data === "string") {
            try {
              const parsed = JSON.parse(event.data) as { type?: string };
              if (parsed.type === "ready") {
                ready = true;
                window.clearTimeout(handshakeTimeout);
                setStatus("streaming");
                setMessage("");
              } else if (parsed.type === "pong" && pingAtRef.current > 0) {
                setRttMs(performance.now() - pingAtRef.current);
                pingAtRef.current = 0;
              }
            } catch {
              /* one malformed control frame must not end the session */
            }
            return;
          }
          const blob = event.data as Blob;
          const box = frameMailboxRef.current;
          box.push({ blob, socket, generation: renderGeneration });
          // 信箱最多留 32 帧（异常积压兜底），超出只保留末尾。
          if (box.length > 32) box.splice(0, box.length - 32);
          void drainFrameMailbox();
        };

        socket.onclose = (event) => {
          window.clearTimeout(handshakeTimeout);
          if (socketRef.current !== socket) return;
          socketRef.current = null;
          if (!ready && originIndex + 1 < origins.length) {
            originIndex += 1;
            setMessage(`通道 ${origins[originIndex - 1]} 不可用，切换到 ${origins[originIndex]} …`);
            openSocket();
            return;
          }
          const active = sessionRef.current;
          sessionRef.current = null;
          // F41: 远端断开（受控端重启/通道丢失）也要撤销 grant——否则控制流
          // 残留到 TTL，设备一直被独占。
          if (active) void api.revokeControl(uid, active.token).catch(() => undefined);
          // W4：断线后补发不了任何帧（send 是 no-op），但必须清空本地按下
          // 状态，否则重连后第一次按键会被当成 repeat 吞掉。
          releaseAllInputs();
          renderGenRef.current += 1;
          lastSeqRef.current = 0;
          setHasFrame(false);
          setSession(null);
          setFps(0);
          setStatus(event.code === 4409 ? "error" : "closed");
          setMessage(closeMessage(event.code, event.reason || ""));
        };

        socket.onerror = () => {
          // Always close: a half-open socket would otherwise linger and a second
          // "重新连接" would stack another socket on top of it.
          socket.close();
        };
      };
      openSocket();
    } catch (failure) {
      // 失败路径同样撤销：grant 可能已经签发，只是建 WS 时同步抛了错。
      if (grantedToken) void api.revokeControl(uid, grantedToken).catch(() => undefined);
      // 过时的失败不要改写当前 UI（可能已经是另一次启动/已回到 idle）。
      if (!mountedRef.current || generation !== lifecycleGenRef.current) return;
      closeSocket();
      sessionRef.current = null;
      setSession(null);
      setStatus("error");
      setMessage(isApiError(failure) ? failure.message : "无法开始控制会话");
    }
  };

  const normalized = (clientX: number, clientY: number) => {
    const stage = stageRef.current;
    if (!stage || !natural.width || !natural.height) return { x: 0, y: 0 };
    const rect = stage.getBoundingClientRect();
    const imageAspect = natural.width / natural.height;
    const boxAspect = rect.width / rect.height;
    let drawWidth = rect.width;
    let drawHeight = rect.height;
    if (boxAspect > imageAspect) {
      drawWidth = rect.height * imageAspect;
    } else {
      drawHeight = rect.width / imageAspect;
    }
    const offsetX = (rect.width - drawWidth) / 2;
    const offsetY = (rect.height - drawHeight) / 2;
    const x = (clientX - rect.left - offsetX) / drawWidth;
    const y = (clientY - rect.top - offsetY) / drawHeight;
    const point = {
      x: Math.round(Math.max(0, Math.min(1, x)) * NORM),
      y: Math.round(Math.max(0, Math.min(1, y)) * NORM),
    };
    // W4：记录最后一次真实坐标。失焦补发 mouse up 时 agent 会先按这个坐标
    // 移动光标，不能是 0,0。
    lastPointRef.current = point;
    return point;
  };

  const onPointerMove = (event: React.PointerEvent) => {
    // 触屏手势统一走 touch 处理器：Pointer 与 Touch 对同一次触摸都会触发，
    // 两边都送会变成双倍输入。
    if (event.pointerType === "touch") return;
    // 30 Hz input throttle: monotonic stopwatch, unrelated to the server clock.
    const stamp = performance.now();
    if (stamp - lastMoveRef.current < 33) return;
    lastMoveRef.current = stamp;
    const { x, y } = normalized(event.clientX, event.clientY);
    send({ type: "input", ev: { kind: "mouse", action: "move", x, y, norm: true } });
  };

  const onPointerDown = (event: React.PointerEvent) => {
    if (event.pointerType === "touch") return;
    event.preventDefault();
    (event.currentTarget as HTMLElement).focus?.();
    (event.target as HTMLElement).setPointerCapture?.(event.pointerId);
    const { x, y } = normalized(event.clientX, event.clientY);
    // DOM button: 0=left, 1=middle, 2=right. Agent protocol: 1=left, 2=right, 3=middle.
    const button = event.button === 2 ? 2 : event.button === 1 ? 3 : 1;
    // W4：记下按下的键，失焦时补 up。
    heldButtonsRef.current.add(button);
    send({ type: "input", ev: { kind: "mouse", action: "move", x, y, norm: true } });
    send({ type: "input", ev: { kind: "mouse", action: "down", button, x, y, norm: true } });
  };

  const onPointerUp = (event: React.PointerEvent) => {
    if (event.pointerType === "touch") return;
    const { x, y } = normalized(event.clientX, event.clientY);
    const button = event.button === 2 ? 2 : event.button === 1 ? 3 : 1;
    heldButtonsRef.current.delete(button);
    send({ type: "input", ev: { kind: "mouse", action: "up", button, x, y, norm: true } });
  };

  const onPointerCancel = () => {
    // W4：指针被系统取消（触摸转滚动、窗口失焦等）时收不到 pointerup，
    // 统一走一次释放，避免远端鼠标键卡在按下状态。
    releaseAllInputs();
  };

  // -- 触屏手势（移动端远程桌面惯例）--------------------------------------
  //   单指点按         = 左键单击
  //   快速双击         = 左键双击（两次 down/up）
  //   单指滑动         = 只移动光标，不点击
  //   单指长按后拖动   = 按住左键拖拽，抬起结束
  //   双指上下滑       = 滚轮上/下
  // `touch-none` 已经在 stage 上关掉了浏览器的滚动与缩放，所以不需要
  // preventDefault，React 的合成 touch 事件够用。

  const sendMouseAt = (action: "move" | "down" | "up", clientX: number, clientY: number, button = 1) => {
    const { x, y } = normalized(clientX, clientY);
    send({ type: "input", ev: { kind: "mouse", action, x, y, button, norm: true } });
  };

  const cancelLongPress = () => {
    const touch = touchRef.current;
    if (touch.longPress) {
      window.clearTimeout(touch.longPress);
      touch.longPress = 0;
    }
  };

  const onTouchStart = (event: React.TouchEvent) => {
    if (!sessionRef.current) return;
    const touch = touchRef.current;
    if (event.touches.length >= 2) {
      cancelLongPress();
      if (touch.dragging) {
        touch.dragging = false;
        sendMouseAt("up", touch.lastX, touch.lastY);
      }
      touch.twoFinger = true;
      touch.wheelY = (event.touches[0].clientY + event.touches[1].clientY) / 2;
      touch.wheelAccum = 0;
      return;
    }
    const first = event.touches[0];
    touch.startX = touch.lastX = first.clientX;
    touch.startY = touch.lastY = first.clientY;
    touch.moved = false;
    touch.dragging = false;
    touch.twoFinger = false;
    cancelLongPress();
    touch.longPress = window.setTimeout(() => {
      touch.longPress = 0;
      touch.dragging = true;
      // 长按判定成功：先落点再按下左键，随后拖动沿用 move。
      sendMouseAt("move", touch.lastX, touch.lastY);
      sendMouseAt("down", touch.lastX, touch.lastY);
      navigator.vibrate?.(10);
    }, LONG_PRESS_MS);
  };

  const onTouchMove = (event: React.TouchEvent) => {
    if (!sessionRef.current) return;
    const touch = touchRef.current;
    if (touch.twoFinger) {
      if (event.touches.length < 2) return;
      const midpointY = (event.touches[0].clientY + event.touches[1].clientY) / 2;
      // 手指上滑 → 滚轮上滑（正值 = 远端向上滚）。
      touch.wheelAccum += touch.wheelY - midpointY;
      touch.wheelY = midpointY;
      const steps = Math.trunc(touch.wheelAccum / WHEEL_STEP_PX);
      if (steps !== 0) {
        touch.wheelAccum -= steps * WHEEL_STEP_PX;
        const delta = steps > 0 ? 1 : -1;
        // 一次最多补 3 格，避免快速滑动积累出巨大的滚轮跳变。
        for (let i = 0; i < Math.min(3, Math.abs(steps)); i += 1) {
          send({ type: "input", ev: { kind: "wheel", delta } });
        }
      }
      return;
    }
    const first = event.touches[0];
    if (!first) return;
    touch.lastX = first.clientX;
    touch.lastY = first.clientY;
    if (!touch.dragging && !touch.moved) {
      const dx = first.clientX - touch.startX;
      const dy = first.clientY - touch.startY;
      if (Math.hypot(dx, dy) > TOUCH_MOVE_SLOP_PX) {
        touch.moved = true;
        cancelLongPress();
      }
    }
    if (touch.dragging || touch.moved) {
      // 与鼠标一致的 30 Hz 节流。
      const stamp = performance.now();
      if (stamp - lastMoveRef.current < 33) return;
      lastMoveRef.current = stamp;
      sendMouseAt("move", touch.lastX, touch.lastY);
    }
  };

  const onTouchEnd = (event: React.TouchEvent) => {
    const touch = touchRef.current;
    if (touch.twoFinger) {
      if (event.touches.length < 2) {
        touch.twoFinger = false;
        touch.wheelAccum = 0;
        // 剩余手指抬起时不能再当点按处理。
        touch.moved = true;
      }
      return;
    }
    cancelLongPress();
    if (!sessionRef.current) return;
    if (touch.dragging) {
      touch.dragging = false;
      sendMouseAt("up", touch.lastX, touch.lastY);
      return;
    }
    if (touch.moved) return;
    const nowStamp = performance.now();
    const isDouble =
      nowStamp - touch.lastTapAt <= DOUBLE_TAP_MS &&
      Math.abs(touch.lastX - touch.lastTapX) <= DOUBLE_TAP_SLOP_PX &&
      Math.abs(touch.lastY - touch.lastTapY) <= DOUBLE_TAP_SLOP_PX;
    stageRef.current?.focus();
    if (isDouble) {
      touch.lastTapAt = 0;
      sendMouseAt("move", touch.lastX, touch.lastY);
      sendMouseAt("down", touch.lastX, touch.lastY);
      sendMouseAt("up", touch.lastX, touch.lastY);
      sendMouseAt("down", touch.lastX, touch.lastY);
      sendMouseAt("up", touch.lastX, touch.lastY);
      return;
    }
    touch.lastTapAt = nowStamp;
    touch.lastTapX = touch.lastX;
    touch.lastTapY = touch.lastY;
    sendMouseAt("move", touch.lastX, touch.lastY);
    sendMouseAt("down", touch.lastX, touch.lastY);
    sendMouseAt("up", touch.lastX, touch.lastY);
  };

  const onTouchCancel = () => {
    // W4：触摸被系统取消（来电、通知、手势冲突）时 touchend 不会再来，
    // 用统一释放清掉长按拖拽与双指状态。
    releaseAllInputs();
  };

  // ---- 触控板模式（0.3.29） ----------------------------------------------
  // 没有画面可参照，所有指针输入都改为**相对位移**：agent 用 SendInput 的
  // MOUSEEVENTF_MOVE 按增量移动光标，交给系统指针加速曲线。
  //   拖动            = 移动光标
  //   轻点            = 左键单击
  //   长按            = 右键单击
  //   长按后移动      = 左键拖拽（拖选文件/选区）
  //   双击后按住拖动  = 左键拖拽
  //   双指上下滑      = 滚轮（抬手后有惯性）
  //   双指捏合/张开   = Ctrl+滚轮缩放
  const padButton = (action: "down" | "up" | "click", button: number) => {
    send({ type: "input", ev: { kind: "mouse", action, button, relative: true, dx: 0, dy: 0 } });
    if (action === "down") heldButtonsRef.current.add(button);
    else if (action === "up") heldButtonsRef.current.delete(button);
    inputCountRef.current += 1;
  };

  const padWheel = (steps: number) => {
    const direction = steps > 0 ? 1 : -1;
    for (let i = 0; i < Math.min(PAD_MAX_WHEEL_STEPS, Math.abs(steps)); i += 1) {
      send({ type: "input", ev: { kind: "wheel", delta: direction } });
      inputCountRef.current += 1;
    }
  };

  /** Ctrl+滚轮 = 缩放：按住 Ctrl 期间滚轮对远端是缩放语义。 */
  const padZoom = (steps: number) => {
    if (!steps) return;
    const direction = steps > 0 ? 1 : -1;
    const count = Math.min(PAD_MAX_WHEEL_STEPS, Math.abs(steps));
    send({ type: "input", ev: { kind: "key", code: VK_CONTROL, down: true } });
    for (let i = 0; i < count; i += 1) {
      send({ type: "input", ev: { kind: "wheel", delta: direction } });
      inputCountRef.current += 1;
    }
    send({ type: "input", ev: { kind: "key", code: VK_CONTROL, down: false } });
  };

  const stopPadInertia = () => {
    const pad = padRef.current;
    if (pad.inertiaTimer) {
      window.clearInterval(pad.inertiaTimer);
      pad.inertiaTimer = 0;
    }
    pad.inertia = 0;
  };

  /**
   * 惯性滚动：双指抬起后按末速度衰减。
   *
   * 真实触控板抬手后内容还会继续滑一小段，缺了这一步双指滚动会有"急刹"
   * 的生硬感。速度取抬手前最后一段的像素/帧，按固定摩擦衰减到阈值即停。
   */
  const startPadInertia = (velocity: number) => {
    const pad = padRef.current;
    stopPadInertia();
    if (Math.abs(velocity) < 6) return;
    pad.inertia = velocity;
    pad.inertiaTimer = window.setInterval(() => {
      const current = padRef.current;
      current.inertia *= PAD_INERTIA_FRICTION;
      if (!sessionRef.current || Math.abs(current.inertia) < PAD_INERTIA_MIN_PX) {
        stopPadInertia();
        return;
      }
      current.wheelAccum += current.inertia;
      const steps = Math.trunc(current.wheelAccum / PAD_WHEEL_STEP_PX);
      if (steps !== 0) {
        current.wheelAccum -= steps * PAD_WHEEL_STEP_PX;
        padWheel(steps);
      }
    }, PAD_INERTIA_FRAME_MS);
  };

  const flushPadMove = () => {
    const pad = padRef.current;
    const dx = Math.trunc(pad.accX);
    const dy = Math.trunc(pad.accY);
    if (!dx && !dy) return;
    pad.accX -= dx;
    pad.accY -= dy;
    send({ type: "input", ev: { kind: "mouse", action: "move", relative: true, dx, dy } });
    inputCountRef.current += 1;
  };

  const queuePadMove = (dx: number, dy: number) => {
    const pad = padRef.current;
    pad.accX += dx;
    pad.accY += dy;
    // 60 Hz 上限：事件可以比帧快，但没必要把每个像素都上行。
    const stamp = performance.now();
    if (stamp - lastPadMoveRef.current < PAD_MOVE_THROTTLE_MS) return;
    lastPadMoveRef.current = stamp;
    flushPadMove();
  };

  const cancelPadLongPress = () => {
    const pad = padRef.current;
    if (pad.longPress) {
      window.clearTimeout(pad.longPress);
      pad.longPress = 0;
    }
  };

  const twoFingerMidY = () => {
    const points = [...padRef.current.pointers.values()];
    if (!points.length) return 0;
    return points.reduce((sum, point) => sum + point.y, 0) / points.length;
  };

  const twoFingerDistance = () => {
    const points = [...padRef.current.pointers.values()];
    if (points.length < 2) return 0;
    return Math.hypot(points[0].x - points[1].x, points[0].y - points[1].y);
  };

  const onPadPointerEnter = (event: React.PointerEvent) => {
    if (event.pointerType !== "mouse") return;
    const pad = padRef.current;
    pad.lastX = event.clientX;
    pad.lastY = event.clientY;
  };

  const onPadPointerDown = (event: React.PointerEvent) => {
    if (!sessionRef.current) return;
    event.preventDefault();
    (event.currentTarget as HTMLElement).focus?.();
    event.currentTarget.setPointerCapture?.(event.pointerId);
    const pad = padRef.current;
    if (event.pointerType === "mouse") {
      pad.lastX = event.clientX;
      pad.lastY = event.clientY;
      // 右键/中键直接单击；左键按下后由 pointerup 抬起，支持在触控板上拖动。
      if (event.button === 2) padButton("click", 2);
      else if (event.button === 1) padButton("click", 3);
      else {
        padButton("down", 1);
        pad.mouseDown = true;
      }
      return;
    }

    const point = { x: event.clientX, y: event.clientY };
    pad.pointers.set(event.pointerId, point);
    // 任何新的触摸都打断上一次的惯性滑行（真实触控板同理）。
    stopPadInertia();
    if (pad.pointers.size >= 2) {
      // 第二根手指落下：取消点按/长按候选，进入双指手势。
      cancelPadLongPress();
      pad.longPressed = false;
      if (pad.dragging) {
        pad.dragging = false;
        padButton("up", 1);
      }
      pad.twoFinger = true;
      pad.twoFingerMoved = false;
      pad.moved = true;
      pad.wheelY = twoFingerMidY();
      pad.wheelAccum = 0;
      pad.pinchDist = twoFingerDistance();
      pad.pinchLog = 0;
      pad.lastMoveAt = performance.now();
      return;
    }

    pad.startX = pad.lastX = point.x;
    pad.startY = pad.lastY = point.y;
    pad.moved = false;
    pad.downAt = performance.now();
    pad.longPressed = false;
    pad.twoFinger = false;
    pad.lastMoveAt = 0;
    const now = performance.now();
    pad.secondTap =
      now - pad.lastTapAt <= DOUBLE_TAP_MS &&
      Math.hypot(point.x - pad.lastTapX, point.y - pad.lastTapY) <= DOUBLE_TAP_SLOP_PX;
    cancelPadLongPress();
    pad.longPress = window.setTimeout(() => {
      pad.longPress = 0;
      if (pad.moved || pad.twoFinger || pad.pointers.size !== 1) return;
      // 单指长按 = 右键。这里只**标记**，真正的右键在抬手时才发：
      // 若用户按住后继续移动，说明想做的是拖选，先弹右键菜单会立刻打断它。
      pad.longPressed = true;
      navigator.vibrate?.(10);
    }, PAD_LONG_PRESS_MS);
  };

  const onPadPointerMove = (event: React.PointerEvent) => {
    if (!sessionRef.current) return;
    const pad = padRef.current;
    if (event.pointerType === "mouse") {
      if (!pad.lastX && !pad.lastY) {
        pad.lastX = event.clientX;
        pad.lastY = event.clientY;
        return;
      }
      const dx = event.clientX - pad.lastX;
      const dy = event.clientY - pad.lastY;
      pad.lastX = event.clientX;
      pad.lastY = event.clientY;
      queuePadMove(dx * PAD_MOUSE_SENSITIVITY, dy * PAD_MOUSE_SENSITIVITY);
      return;
    }
    if (!pad.pointers.has(event.pointerId)) return;
    pad.pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });

    if (pad.twoFinger && pad.pointers.size >= 2) {
      const midY = twoFingerMidY();
      const delta = pad.wheelY - midY; // 手指上滑 → 滚轮上滑（正值）
      pad.wheelY = midY;
      const nowMs = performance.now();
      if (Math.abs(delta) > 1) {
        pad.twoFingerMoved = true;
        // 归一到 16ms 帧速度，避免惯性强度随触控采样率漂移。
        const dt = pad.lastMoveAt > 0 ? Math.max(8, Math.min(100, nowMs - pad.lastMoveAt)) : PAD_INERTIA_FRAME_MS;
        pad.inertia = delta * (PAD_INERTIA_FRAME_MS / dt);
        pad.lastMoveAt = nowMs;
      }
      pad.wheelAccum += delta;
      const steps = Math.trunc(pad.wheelAccum / PAD_WHEEL_STEP_PX);
      if (steps !== 0) {
        pad.wheelAccum -= steps * PAD_WHEEL_STEP_PX;
        padWheel(steps);
      }
      // 双指间距变化 → 缩放（Ctrl+滚轮）。用增量对数比，每帧更新基准距离。
      const dist = twoFingerDistance();
      if (pad.pinchDist > 0 && dist > 0) {
        const logRatio = Math.log(dist / pad.pinchDist);
        pad.pinchDist = dist;
        const total = pad.pinchLog + logRatio;
        const stepsZoom = Math.trunc(total / PAD_PINCH_LOG_STEP);
        if (stepsZoom !== 0) {
          pad.pinchLog = total - stepsZoom * PAD_PINCH_LOG_STEP;
          // 张开 = 放大 = 滚轮上滚（正值）。
          padZoom(stepsZoom);
        } else {
          pad.pinchLog = total;
        }
      }
      return;
    }
    if (pad.twoFinger) return; // 双指手势中剩余单指不移动光标

    const dx = event.clientX - pad.lastX;
    const dy = event.clientY - pad.lastY;
    pad.lastX = event.clientX;
    pad.lastY = event.clientY;
    if (!pad.moved) {
      const total = Math.hypot(event.clientX - pad.startX, event.clientY - pad.startY);
      if (total <= PAD_MOVE_SLOP_PX) return;
      pad.moved = true;
      cancelPadLongPress();
      if (pad.longPressed) {
        // 长按已判定为右键，首次移动越阈立刻转为左键拖拽。
        pad.longPressed = false;
        pad.dragging = true;
        padButton("down", 1);
        navigator.vibrate?.(10);
      } else if (pad.secondTap && !pad.dragging) {
        // 双击后按住拖动 = 按住左键拖拽（触控板惯例）。
        pad.dragging = true;
        padButton("down", 1);
      }
    }
    queuePadMove(dx * PAD_TOUCH_SENSITIVITY, dy * PAD_TOUCH_SENSITIVITY);
  };

  const onPadPointerUp = (event: React.PointerEvent) => {
    const pad = padRef.current;
    if (event.pointerType === "mouse") {
      if (event.button === 0 && pad.mouseDown) {
        pad.mouseDown = false;
        padButton("up", 1);
      }
      return;
    }
    if (!pad.pointers.has(event.pointerId)) return;
    pad.pointers.delete(event.pointerId);

    if (pad.twoFinger) {
      if (pad.pointers.size === 0) {
        pad.twoFinger = false;
        pad.wheelAccum = 0;
        // 双指结束后剩余手指抬起不能再算一次点按。
        pad.moved = true;
        // 抬手前已经停住超过 100ms：不启动惯性（避免按住后松手又滑）。
        const stale = performance.now() - pad.lastMoveAt > 100;
        const velocity = stale ? 0 : pad.inertia;
        pad.inertia = 0;
        startPadInertia(velocity);
      } else if (pad.pointers.size >= 2) {
        // 仍是双指（如三指抬起一指）：用新的两指位置重设基准，避免跳变。
        pad.wheelY = twoFingerMidY();
        pad.wheelAccum = 0;
        pad.pinchDist = twoFingerDistance();
        pad.pinchLog = 0;
      }
      return;
    }

    cancelPadLongPress();
    flushPadMove();
    if (pad.longPressed) {
      // 长按且没移动 → 右键单击；移动过则已在 move 里转成拖拽。
      pad.longPressed = false;
      if (!pad.dragging) padButton("click", 2);
      return;
    }
    if (pad.dragging) {
      pad.dragging = false;
      padButton("up", 1);
      return;
    }
    if (pad.moved) return;
    if (performance.now() - pad.downAt < PAD_LONG_PRESS_MS) {
      padButton("click", 1);
    } else {
      // 计时器被事件循环推迟的兜底：按长按处理。
      padButton("click", 2);
    }
    pad.lastTapAt = performance.now();
    pad.lastTapX = event.clientX;
    pad.lastTapY = event.clientY;
  };

  const onPadPointerCancel = () => {
    releaseAllInputs();
  };

  // F41: 滚轮只走下面的原生非 passive 监听。React 根节点的 wheel 是
  // passive 且与原生监听同帧触发——若在这里也 send，一次滚动会双发
  // （远端速度翻倍）。

  // F41: 原生非 passive wheel 监听——preventDefault 真正生效，控制画面
  // 滚轮不再同时滚动控制台页面。
  //
  // W5：effect 依赖 stageNode 而不是在挂载时读 stageRef.current。设备处于
  // offline/polling 时 stage 根本不渲染（上面的早期 return），此时读到的
  // 是 null；设备恢复实时能力后 stage 才出现，旧的 effect 已经结束，监听
  // 永远装不上——滚轮失效。反过来 WS→polling 时 stage 被移除，监听会留在
  // 已移除的节点上。做成 callback ref + effect 依赖节点本身，节点出现即
  // 绑定、消失即解绑。
  useEffect(() => {
    const stage = stageNode;
    if (!stage) return;
    const handler = (event: WheelEvent) => {
      if (!sessionRef.current) return;
      event.preventDefault();
      send({ type: "input", ev: { kind: "wheel", delta: event.deltaY > 0 ? -1 : 1 } });
    };
    stage.addEventListener("wheel", handler, { passive: false });
    return () => stage.removeEventListener("wheel", handler);
  }, [send, stageNode]);

  // 触控板上的鼠标滚轮同理（触屏双指滚动在上面按手势处理）。
  useEffect(() => {
    const pad = padNode;
    if (!pad) return;
    const handler = (event: WheelEvent) => {
      const current = sessionRef.current;
      if (!current || current.video) return;
      event.preventDefault();
      send({ type: "input", ev: { kind: "wheel", delta: event.deltaY > 0 ? -1 : 1 } });
      inputCountRef.current += 1;
    };
    pad.addEventListener("wheel", handler, { passive: false });
    return () => pad.removeEventListener("wheel", handler);
  }, [padNode, send]);

  const MODIFIER_KEYS: Record<string, number> = {
    Control: 0x11,
    Alt: 0x12,
    Shift: 0x10,
    Meta: 0x5b,
  };

  const sendKeyTap = (code: number) => {
    send({ type: "input", ev: { kind: "key", code, down: true } });
    send({ type: "input", ev: { kind: "key", code, down: false } });
  };

  /** 发送 ASCII 物理键；用户已按住 Shift 时直接复用，否则按字符需要临时合成。 */
  const sendAsciiKey = (code: number, shift: boolean) => {
    if (!shift || heldModifiersRef.current.has(0x10)) {
      sendKeyTap(code);
      return;
    }
    send({ type: "input", ev: { kind: "key", code: 0x10, down: true } });
    sendKeyTap(code);
    send({ type: "input", ev: { kind: "key", code: 0x10, down: false } });
  };

  const onKeyDown = (event: React.KeyboardEvent) => {
    if (!sessionRef.current) return;
    // Ctrl+Alt+Backspace is the console's secure-attention sequence.
    if (event.ctrlKey && event.altKey && event.key === "Backspace") {
      event.preventDefault();
      send({ type: "input", ev: { kind: "key", code: 0x2e, down: true } });
      send({ type: "input", ev: { kind: "key", code: 0x2e, down: false } });
      return;
    }
    // ASCII printable characters travel as real VK keys (Winlogon password box
    // rejects KEYEVENTF_UNICODE); non-ASCII falls back to Unicode text injection.
    if (event.key.length === 1 && !event.ctrlKey && !event.altKey && !event.metaKey) {
      event.preventDefault();
      const ascii = asciiKeyFor(event.key);
      if (ascii) {
        sendAsciiKey(ascii.code, ascii.shift);
      } else {
        send({ type: "input", ev: { kind: "text", text: event.key, vk: true } });
      }
      return;
    }
    const code = vkCodeFor(event);
    if (!code) return;
    event.preventDefault();
    if (event.key in MODIFIER_KEYS) {
      // F41: 修饰键按下只发 down；keyup 时才发 up。之前 down+up 立即成对
      // 发送，Ctrl+C 到远端只剩单独的 c——所有组合键实际不可用。
      if (event.repeat || heldModifiersRef.current.has(code)) return;
      heldModifiersRef.current.add(code);
      send({ type: "input", ev: { kind: "key", code, down: true } });
      return;
    }
    send({ type: "input", ev: { kind: "key", code, down: true } });
    send({ type: "input", ev: { kind: "key", code, down: false } });
  };

  const onKeyUp = (event: React.KeyboardEvent) => {
    if (!sessionRef.current) return;
    const code = vkCodeFor(event);
    if (!code) return;
    if (event.key in MODIFIER_KEYS) {
      if (!heldModifiersRef.current.delete(code)) return;
      send({ type: "input", ev: { kind: "key", code, down: false } });
    }
  };

  /** 发送文本；换行还原成远端回车（Unicode 注入不带按键语义）。
   *  安全桌面（锁屏/登录/UAC）或手动强制 VK 时，文本由受控端拆成 VK+Shift 序列。 */
  const sendText = (value: string) => {
    if (!value) return;
    const vk = forceVk || secureDesktop;
    const segments = value.split(/\r?\n/);
    segments.forEach((segment, index) => {
      if (segment) {
        send({ type: "input", ev: vk ? { kind: "text", text: segment, vk: true } : { kind: "text", text: segment } });
      }
      if (index < segments.length - 1) {
        send({ type: "input", ev: { kind: "key", code: 0x0d, down: true } });
        send({ type: "input", ev: { kind: "key", code: 0x0d, down: false } });
      }
    });
  };

  /** 锁屏/登录界面解锁：有密码走 VK 密码序列，无密码留空直接回车解锁；
   *  发送后立即清空密码，不保存。 */
  const sendUnlockPassword = () => {
    if (!sessionRef.current) return;
    if (!unlockPassword) {
      sendKeyTap(0x0d);
      window.setTimeout(() => sendKeyTap(0x0d), 700);
      return;
    }
    send({ type: "input", ev: { kind: "text", text: unlockPassword, vk: true } });
    sendKeyTap(0x0d);
    setUnlockPassword("");
  };

  const requestFullscreen = () => {
    const node = mode === "pad" ? padNode : stageNode;
    const element = node?.parentElement ?? node;
    const enter = (element as { requestFullscreen?: () => unknown } | null)?.requestFullscreen;
    if (typeof enter === "function") {
      try {
        const result = enter.call(element) as Promise<void> | undefined;
        // 兑现不了的承诺：resolve 但 fullscreenchange 永远不来（WebView 未
        // 启用该 feature）。给一次检测机会，没进去就走 CSS 全屏。
        result?.catch?.(() => setPseudoFullscreen(true));
        window.setTimeout(() => {
          if (!document.fullscreenElement) setPseudoFullscreen(true);
        }, 400);
        return;
      } catch {
        /* fall through to the CSS overlay */
      }
    }
    setPseudoFullscreen(true);
  };

  const exitPseudoFullscreen = () => {
    if (document.fullscreenElement) void document.exitFullscreen?.();
    setPseudoFullscreen(false);
  };

  // W5：callback ref。stage 只在设备具备实时能力时渲染，用 state 记录节点，
  // 让 wheel effect 随节点出现/消失重新绑定；stageRef 仍然保留给坐标换算。
  const attachStage = useCallback((node: HTMLDivElement | null) => {
    stageRef.current = node;
    setStageNode(node);
  }, []);

  const attachPad = useCallback((node: HTMLDivElement | null) => {
    setPadNode(node);
  }, []);

  const changeMode = (next: ControlMode) => {
    if (next === mode) return;
    // 两种模式的 grant 不同（video 标志），不能在会话中途切换；先结束，
    // 让用户在新模式下重新开始，避免"画面停了但以为还在传"的错觉。
    if (sessionRef.current) stop("已切换控制模式，请重新开始");
    setMode(next);
  };

  const blockedReason = mode === "video" ? issue : padIssue;
  const busy = status === "granting" || status === "connecting";

  if (blockedReason) {
    const pollMode = isPollMode(device.presence);
    return (
      <div className={cn("min-w-0", watch ? "space-y-3" : "space-y-4")}>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <ControlModeToggle mode={mode} onChange={changeMode} disabled={busy} />
          <p className="text-xs text-faint">
            {mode === "video" && !padIssue ? "可切换到触控板模式，不传输画面" : "当前模式不可用"}
          </p>
        </div>
        <div className="grid min-w-0 gap-2 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center">
          <p className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-center gap-2 text-sm font-medium text-warning">
            <span className="size-2 shrink-0 rounded-full bg-warning" aria-hidden />
            <span className="truncate">{mode === "video" ? "实时控制不可用" : "触控板控制不可用"}</span>
          </p>
          <div className="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap sm:items-center sm:gap-2">
            <Button disabled className="min-h-9" title={blockedReason}>
              <MousePointer2 className="size-4" aria-hidden />
              {mode === "video" ? "开始实时控制" : "开始触控板控制"}
            </Button>
            <Button variant="outline" disabled className="min-h-9" title={blockedReason}>
              <Expand className="size-4" aria-hidden />
              全屏
            </Button>
          </div>
        </div>

        <Alert variant="warning" className="grid grid-cols-[auto_minmax(0,1fr)] items-start gap-2">
          <WifiOff className="mt-0.5 size-4 shrink-0" aria-hidden />
          <div className="min-w-0">
            <AlertDescription className="break-words text-warning">{blockedReason}</AlertDescription>
            <p className="mt-1 break-words text-xs leading-relaxed text-muted-foreground">
              {pollMode
                ? "轮询模式下截图、文件、命令与历史画面仍可用；受控端恢复实时通道后会自动可用。"
                : "截图、文件管理、命令下发与历史画面仍可正常使用。"}
            </p>
          </div>
        </Alert>
      </div>
    );
  }

  const secondsLeft =
    session && now !== null ? Math.max(0, Math.round((serverTimeLeft(session.expiresAtMs) ?? 0) / 1000)) : null;
  const streaming = status === "streaming";
  const padMode = session ? !session.video : mode === "pad";
  const statusText =
    message || (padMode && streaming ? "触控板已连接" : STATUS_LABEL[status]);

  return (
    <div className={cn("min-w-0", watch ? "space-y-3" : "space-y-4")}>
      {/* Compact toolbar: status left, actions right; the stage sits directly below. */}
      <div className="grid min-w-0 gap-2 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center">
        <p
          className={cn(
            "grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-center gap-2 text-sm font-medium",
            STATUS_TONE[status],
          )}
          title={statusText}
        >
          <span className={cn("size-2 shrink-0 rounded-full", STATUS_DOT[status])} aria-hidden />
          <span className="truncate" role="status" aria-live="polite">
            {statusText}
          </span>
        </p>
        <div className="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap sm:items-center sm:gap-2">
          {session ? (
            <Button
              variant="destructive"
              className="col-span-2 min-h-9 sm:col-span-1"
              onClick={() => stop("已结束控制会话")}
            >
              <Power className="size-4" aria-hidden />
              结束控制
            </Button>
          ) : (
            <Button
              className="col-span-2 min-h-9 sm:col-span-1"
              onClick={() => void start()}
              disabled={busy}
            >
              <MousePointer2 className="size-4" aria-hidden />
              {mode === "video" ? "开始实时控制" : "开始触控板控制"}
            </Button>
          )}
          <Button variant="outline" className="min-h-9" onClick={() => void start()} disabled={busy}>
            <RefreshCw className={cn("size-4", busy && "animate-spin")} aria-hidden />
            重新连接
          </Button>
          <Button variant="outline" className="min-h-9" onClick={requestFullscreen}>
            <Expand className="size-4" aria-hidden />
            全屏
          </Button>
        </div>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2">
        <ControlModeToggle mode={mode} onChange={changeMode} disabled={busy} />
        <p className="text-xs text-faint">
          {mode === "pad" ? "触控板：不传输画面，仅上行输入（省流量）" : "画面：实时传输画面 + 输入"}
        </p>
      </div>

      <div
        className={cn(
          "min-w-0 rounded-md border border-border bg-card p-2 sm:p-2.5",
          // CSS 全屏回退：整个卡片变成覆盖层，画面铺满表盘；普通布局不受影响。
          pseudoFullscreen && "fixed inset-0 z-50 flex flex-col justify-center rounded-none border-0 p-1",
        )}
      >
        <div
          className={cn(
            "relative flex min-w-0 justify-center",
            fullscreen && "h-full w-full items-center",
          )}
          style={fullscreen ? { width: "100%", height: "100%" } : undefined}
        >
          {pseudoFullscreen ? (
            <Button
              variant="outline"
              size="sm"
              className="absolute top-2 right-2 z-10 min-h-9 bg-card"
              onClick={exitPseudoFullscreen}
            >
              <Shrink className="size-4" aria-hidden />
              退出全屏
            </Button>
          ) : null}
          {mode === "pad" ? (
            <div
              ref={attachPad}
              tabIndex={0}
              className={cn(
                "relative mx-auto block w-full touch-none select-none overflow-hidden bg-muted outline-none",
                "focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring",
                session ? "cursor-none" : "cursor-default",
                !fullscreen && "rounded-md border border-border",
                fullscreen ? "h-full" : "h-[min(52vh,22rem)]",
                // 手表：高度沿用画面模式的视口上限，拇指不用够到屏幕外。
                watch && !fullscreen && "max-h-[48vh]",
              )}
              style={{
                backgroundImage: "radial-gradient(rgba(127, 127, 127, 0.18) 1px, transparent 1px)",
                backgroundSize: "16px 16px",
                ...(fullscreen ? { width: "100%", height: "100%" } : undefined),
              }}
              onPointerEnter={onPadPointerEnter}
              onPointerDown={onPadPointerDown}
              onPointerMove={onPadPointerMove}
              onPointerUp={onPadPointerUp}
              onPointerCancel={onPadPointerCancel}
              onKeyDown={onKeyDown}
              onKeyUp={onKeyUp}
              onPaste={(event) => {
                if (!sessionRef.current) return;
                const pasted = event.clipboardData.getData("text/plain");
                if (!pasted) return;
                event.preventDefault();
                sendText(pasted);
              }}
              onBlur={releaseAllInputs}
              onContextMenu={(event) => event.preventDefault()}
              aria-label="触控板输入区域"
            >
              <div className="pointer-events-none absolute inset-0 flex flex-col items-center justify-center gap-2 px-4 text-center">
                <MousePointer2 className={cn("shrink-0 text-faint", watch ? "size-5" : "size-6")} aria-hidden />
                <p className="max-w-md break-words text-sm text-muted-foreground">
                  {session ? "拖动移动光标 · 轻点左键 · 长按右键" : "点击上方“开始触控板控制”建立会话"}
                </p>
                <p className="max-w-md break-words text-xs text-faint">
                  长按后拖动 = 拖拽 · 双指上下滑 = 滚轮 · 双指捏合 = 缩放
                  {watch ? "" : " · 不传输画面"}
                </p>
              </div>
              {session ? (
                <div
                  className="absolute right-2 bottom-2 z-10 flex gap-1.5"
                  onPointerDown={(event) => event.stopPropagation()}
                >
                  <Button variant="outline" size="sm" className="min-h-8" onClick={() => padButton("click", 1)}>
                    左键
                  </Button>
                  <Button variant="outline" size="sm" className="min-h-8" onClick={() => padButton("click", 2)}>
                    右键
                  </Button>
                </div>
              ) : null}
            </div>
          ) : (
          <div
            ref={attachStage}
            tabIndex={0}
            className={cn(
              "ratio-16-9 relative mx-auto block w-full touch-none select-none overflow-hidden bg-muted outline-none",
              "focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring",
              session ? "cursor-crosshair" : "cursor-default",
              !fullscreen && "rounded-md border border-border",
              // 全屏（原生或 CSS 回退）时画面铺满，不再受手表的视口高度上限。
              watch && !fullscreen && "max-h-[48vh]",
            )}
            style={stageSizeStyle}
            onPointerMove={onPointerMove}
            onPointerDown={onPointerDown}
            onPointerUp={onPointerUp}
            onPointerCancel={onPointerCancel}
            onTouchStart={onTouchStart}
            onTouchMove={onTouchMove}
            onTouchEnd={onTouchEnd}
            onTouchCancel={onTouchCancel}
            onKeyDown={onKeyDown}
            onKeyUp={onKeyUp}
            // 0.3.21：直接在画面上粘贴文本（含中文/多行）——粘贴板内容走
            // Unicode 注入；IME 组合输入仍建议用下方输入条。
            onPaste={(event) => {
              if (!sessionRef.current) return;
              const pasted = event.clipboardData.getData("text/plain");
              if (!pasted) return;
              event.preventDefault();
              sendText(pasted);
            }}
            // W4：控制区域失去焦点（Tab 移走、点进下方文本框、窗口切走）时
            // keyup 会落在别的元素上，必须主动释放已按下的键与鼠标键。
            onBlur={releaseAllInputs}
            onContextMenu={(event) => event.preventDefault()}
            aria-label="实时画面与输入区域"
          >
            <FrameStage className="h-full w-full">
              <canvas
                ref={canvasRef}
                aria-label="实时画面"
                className={cn("block h-full w-full object-contain", !hasFrame && "hidden")}
              />
              {!hasFrame ? (
                <div className="flex h-full w-full flex-col items-center justify-center bg-muted px-3 text-center">
                  <MousePointer2 className={cn("shrink-0 text-faint", watch ? "size-5" : "size-6")} aria-hidden />
                  <p className="mt-2 break-words text-sm text-muted-foreground">
                    {status === "idle" ? "点击“开始实时控制”建立会话" : message || "等待画面…"}
                  </p>
                </div>
              ) : null}
            </FrameStage>
          </div>
          )}
        </div>
      </div>

      {/* Status strip: every number is server-clock / measured, tabular. */}
      <div className="stat-strip min-w-0 overflow-hidden rounded-md border border-border bg-card">
          {padMode ? (
            <>
              <LiveMetric label="模式" value="触控板" hint="不传输画面" tone="text-success" />
              <LiveMetric
                label="输入"
                value={streaming ? String(inputRate) : "—"}
                unit="/s"
                hint={session ? "相对指针事件" : undefined}
              />
            </>
          ) : (
            <>
              <LiveMetric
                label="帧率"
                value={streaming ? String(fps) : "—"}
                unit="fps"
                hint={session ? `目标 ${session.fps} fps` : undefined}
                tone={streaming ? "text-success" : undefined}
              />
              <LiveMetric label="画质" value={session ? String(session.quality) : "—"} />
            </>
          )}
          <LiveMetric
            label="往返"
            value={rttMs === null ? "—" : rttMs.toFixed(0)}
            unit="ms"
            tone={rttMs !== null && rttMs > 400 ? "text-warning" : undefined}
          />
          <LiveMetric
            label="剩余"
            value={secondsLeft === null ? "—" : String(secondsLeft)}
            unit="s"
            hint="服务端时钟"
            tone={secondsLeft !== null && secondsLeft <= 60 ? "text-warning" : undefined}
          />
      </div>

      {/* Keyboard text row: textarea 支持多行粘贴；回车只属于输入法/换行，
          Ctrl+Enter 或按钮才发送（0.3.21：修中文 IME 候选词回车误发送）。 */}
      <div className="grid grid-cols-[auto_minmax(0,1fr)] items-start gap-2 rounded-md border border-border bg-card p-2.5 sm:grid-cols-[auto_minmax(0,1fr)_auto]">
        <Keyboard className="mt-2 size-4 shrink-0 text-muted-foreground" aria-hidden />
        <Textarea
          rows={2}
          placeholder="输入或粘贴文字（支持多行）；Ctrl+Enter 发送到受控端"
          className="min-h-0 text-sm"
          aria-label="发送文字到受控端"
          value={textValue}
          onChange={(event) => setTextValue(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter" && (event.ctrlKey || event.metaKey)) {
              event.preventDefault();
              sendText(textValue);
              setTextValue("");
            }
          }}
        />
        <Button
          variant="outline"
          className="min-h-9 self-stretch"
          onClick={() => {
            sendText(textValue);
            setTextValue("");
          }}
        >
          发送
        </Button>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border bg-card px-2.5 py-2 text-xs text-muted-foreground">
        <label className="inline-flex cursor-pointer items-center gap-2">
          <input
            type="checkbox"
            className="size-3.5 accent-foreground"
            checked={forceVk}
            onChange={(event) => setForceVk(event.target.checked)}
          />
          强制 VK 码输入（锁屏/安全桌面/画面不可见时）
        </label>
        {secureDesktop ? <span className="text-warning">检测到安全桌面，已自动使用 VK 码</span> : null}
      </div>

      <div className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-2 rounded-md border border-border bg-card p-2.5">
        <Lock className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        <Input
          type="password"
          autoComplete="off"
          placeholder="远程解锁密码（无密码留空直接解锁；仅本次发送，不保存）"
          aria-label="远程解锁密码"
          value={unlockPassword}
          onChange={(event) => setUnlockPassword(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter") {
              event.preventDefault();
              sendUnlockPassword();
            }
          }}
        />
        <Button
          variant="outline"
          className="min-h-9"
          onClick={sendUnlockPassword}
          disabled={!session}
        >
          解锁
        </Button>
      </div>

      <p className="text-xs leading-relaxed text-faint">
        {padMode
          ? "触控板只上行输入、不传输画面，适合低带宽线路；输入经服务器中转并全程审计。点击触控板聚焦后键盘快捷键才生效。"
          : "画面与输入经服务器中转并全程审计；点击画面聚焦后键盘快捷键才生效。移动端：点按 = 单击，双击 = 双击，长按后拖动 = 拖拽，双指上下滑 = 滚轮。"}
      </p>
    </div>
  );
}
