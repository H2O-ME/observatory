/**
 * Reading the server's `presence` — read only.
 *
 * The 0.3.0 rule is absolute (spec C4, A13): `presence.py` produces the only
 * online decision and the only `capabilities` map. This module therefore has no
 * fallback table, no `state → capabilities` mapping and no freshness threshold.
 * It names the fields and turns them into the exact strings a view renders.
 */

import type { Capabilities, CaptureHealth, Presence, TransportKind } from "@/lib/types";

export function transportOf(presence: Presence): TransportKind {
  return presence.transport;
}

/** The server's capability verdict, verbatim. */
export function capabilitiesOf(presence: Presence): Capabilities {
  return presence.capabilities;
}

/** Reachable only over the HTTP polling carrier: the fact, not a guess. */
export function isPollMode(presence: Presence): boolean {
  return presence.transport === "poll";
}

/**
 * The carrier that would carry live-control input. Normally the device's own
 * link; when a Go companion owns `control`, the server names its carrier in
 * `control_transport` (it can differ from the host link's).
 */
function controlTransportOf(presence: Presence): TransportKind {
  return presence.control_transport ?? presence.transport;
}

/**
 * Why real-time control cannot be offered right now, or an empty string when it
 * can. Polling is checked first: without the live carrier there is nothing to
 * carry pointer/keyboard input even if a stale capability block says otherwise.
 */
export function controlUnavailableReason(presence: Presence): string {
  if (controlTransportOf(presence) === "poll") return "当前为轮询模式，实时控制不可用";
  if (presence.capabilities.control) return "";
  const capture = presence.capture;
  const captureState = capture?.state ?? "";
  const captureReason = (capture?.reason || "").trim();
  if (captureState === "locked") {
    return captureReason || "锁屏画面采集已关闭，可切换到触控板模式远程输入解锁";
  }
  if ((captureState === "no_session" || captureState === "blocked") && captureReason) {
    return captureReason;
  }
  // 设备在线且链路正常时 presence.reason 是「实时链路已连接」，不能当成实时控制不可用原因回显。
  const reason = presence.reason.trim();
  if (presence.state !== "online" && reason) return reason;
  if (captureReason && captureState) return captureReason;
  return "实时控制当前不可用（请检查是否已在设置中开启实时控制）";
}

function versionAtLeast(version: string, floor: string): boolean {
  const a = (version || "").split(".").map((part) => parseInt(part, 10) || 0);
  const b = floor.split(".").map((part) => parseInt(part, 10) || 0);
  for (let i = 0; i < Math.max(a.length, b.length); i += 1) {
    const x = a[i] ?? 0;
    const y = b[i] ?? 0;
    if (x !== y) return x > y;
  }
  return true;
}

/**
 * Why the input-only trackpad mode cannot be offered right now.
 *
 * It needs a live carrier and an agent new enough to skip capture (0.3.29+).
 * Unlike video control it does not require a working screen capture — the
 * whole point is to save the uplink (also used for blind password entry on the
 * lock screen when lockscreen video capture is disabled by policy).
 */
export function inputControlUnavailableReason(presence: Presence, agentVersion?: string): string {
  if (controlTransportOf(presence) === "poll") return "当前为轮询模式，触控板控制不可用";
  if (presence.capabilities.control_input) return "";
  if (presence.state !== "online") {
    return presence.reason.trim() || "设备不在线，无法建立实时控制";
  }
  const capture = presence.capture;
  if (capture?.state === "no_session") {
    return capture.reason.trim() || "没有已登录的桌面会话，远程输入无处可注入";
  }
  if (agentVersion && !versionAtLeast(agentVersion, "0.3.29")) {
    return "触控板模式需要受控端 0.3.29 或更高版本";
  }
  return "触控板模式当前不可用（请检查设备实时控制开关与链路状态）";
}

/** 会话状态短中文标签（用于卡片与提示条）。 */
export function sessionStateLabel(state: string | undefined): string {
  switch (state) {
    case "LOCKED":
      return "锁屏中";
    case "LOGON_UI":
      return "登录界面";
    case "SECURE_DESKTOP":
      return "安全桌面提示";
    case "DISCONNECTED":
      return "会话已断开";
    case "NO_SESSION":
      return "无桌面会话";
    case "ACTIVE":
      return "用户桌面";
    default:
      return "";
  }
}

/** 实际采集后端短标签。 */
export function captureBackendLabel(backend: string | undefined): string {
  if (backend === "dxgi") return "DXGI";
  if (backend === "gdi") return "GDI";
  return "";
}

/** Hero「截屏」指标卡数值文案：锁屏/登录界面正常采到时直接点明，不笼统写「正常」。 */
export function captureCardValue(capture: CaptureHealth | null): string {
  if (!capture) return "—";
  if (capture.state === "ok") {
    if (capture.session_state === "LOCKED") return "锁屏画面";
    if (capture.session_state === "LOGON_UI") return "登录界面";
    if (capture.session_state === "SECURE_DESKTOP") return "安全桌面";
  }
  const map: Record<string, string> = {
    ok: "正常",
    starting: "启动中",
    no_session: "无会话",
    blocked: "采屏受阻",
    locked: "锁屏停采",
    disabled: "已关闭",
    paused: "控制中",
  };
  return map[capture.state] ?? (capture.state || "—");
}

/** Hero「截屏」指标卡副提示：真实后端 + 会话状态。 */
export function captureCardHint(capture: CaptureHealth | null): string {
  if (!capture) return "采集健康";
  if (capture.reason.trim()) return capture.reason.trim();
  const backend = captureBackendLabel(capture.backend);
  const session = sessionStateLabel(capture.session_state);
  if (capture.state === "ok" && capture.session_state === "LOCKED") {
    return backend ? `锁屏画面可查看/解锁 · ${backend}` : "锁屏画面可查看/解锁";
  }
  if (session && backend) return `${session} · ${backend}`;
  if (backend) return `采集后端 ${backend}`;
  return "采集健康";
}

export interface CaptureStatusBannerInfo {
  tone: "info" | "ok" | "warn";
  icon: "lock" | "shield" | "camera" | "warn";
  title: string;
  detail: string;
}

/**
 * 概览页采集状态提示条：严格按真实 capture.state / session_state / desktop / backend 展示，
 * 不再一刀切归咎「受控端服务运行在会话 0」。
 */
export function captureStatusBanner(capture: CaptureHealth | null, presenceReason: string): CaptureStatusBannerInfo | null {
  if (!capture) return null;
  const st = capture.state;
  const ss = capture.session_state ?? "";
  const backend = captureBackendLabel(capture.backend) || "GDI";
  const reason = capture.reason.trim();
  const presence = presenceReason.trim();

  if (st === "no_session") {
    return {
      tone: "warn",
      icon: "camera",
      title: "当前没有可采集的桌面会话",
      detail: `${reason || presence || "受控端未找到已登录的用户会话"}。设备在线时仍可执行远程命令与文件操作；进入登录界面或用户登录后会自动恢复采集。`,
    };
  }
  if (st === "locked") {
    return {
      tone: "warn",
      icon: "lock",
      title: "锁屏画面采集已关闭（仍可远程解锁）",
      detail:
        "设备当前处于锁屏状态，且「锁屏/登录界面画面采集」设置已关闭。可在设备「设置」中重新开启以直接看到锁屏画面；也可切换到实时控制的「触控板模式」进行盲输密码解锁。",
    };
  }
  if (st === "blocked") {
    return {
      tone: "warn",
      icon: "warn",
      title: "屏幕采集异常（受控端自动重试中）",
      detail: `${reason || "最近抓屏失败"}（实际后端：${backend}${capture.error_kind ? `，错误分类：${capture.error_kind}` : ""}）。若刚发生锁屏/解锁切换，受控端会自动跟随桌面恢复，无需手动重启设备。`,
    };
  }
  if (st === "ok" && ss === "LOCKED") {
    return {
      tone: "ok",
      icon: "lock",
      title: "当前为锁屏画面（支持远程解锁）",
      detail: `已通过安全桌面采集锁屏界面（${backend}），可直接在「实时控制」查看画面并输入密码解锁；不会保存或绕过系统密码。`,
    };
  }
  if (st === "ok" && ss === "LOGON_UI") {
    return {
      tone: "info",
      icon: "shield",
      title: "当前为系统登录界面（尚未有用户登录）",
      detail: `已通过安全桌面显示登录界面（${backend}），可直接在「实时控制」中选择用户并远程登录。`,
    };
  }
  if (st === "ok" && ss === "SECURE_DESKTOP") {
    return {
      tone: "info",
      icon: "shield",
      title: "当前为安全桌面提示（如 UAC 提权确认框）",
      detail: `画面来自安全桌面（${backend}），可直接在「实时控制」中点击授权或取消。`,
    };
  }
  if (st === "ok" && ss === "DISCONNECTED") {
    return {
      tone: "warn",
      icon: "warn",
      title: "目标桌面会话处于断开状态",
      detail: "会话已断开可能导致画面停止刷新；可尝试通过远程命令恢复会话，或等待用户重新连接桌面。",
    };
  }
  return null;
}

/** Why this agent cannot upgrade itself, or an empty string when it can. */
export function selfUpdateBlockedReason(presence: Presence): string {
  const reason = presence.self_update_blocked;
  return typeof reason === "string" ? reason.trim() : "";
}

/**
 * Age of the last contact, computed by the server (`presence.age_ms`).
 * The console never derives this from a local clock (spec C5, A12).
 */
export function presenceAgeMs(presence: Presence): number | null {
  return presence.age_ms;
}