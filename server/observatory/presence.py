"""Presence and capabilities — the **only** online decision (C4, A13).

Every consumer (console, legacy, media, health) must call :func:`snapshot`; no
other module may interpret channel freshness or build a capability map. All
thresholds come from :class:`~observatory.core.config.Settings`; there is no
hardcoded 65 s/120 s anymore.

The module is configured once by the application assembly::

    presence.configure(settings, registry, latest_agent_version=...)

``snapshot`` then works without passing settings around, while
:class:`PresenceContext` is available for tests that want an isolated instance.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass, field
from typing import Any, Mapping

from .core.capture_health import clean_capture_extra
from .core.clock import Clock, SYSTEM_CLOCK
from .core.config import Settings, can_self_update, is_newer, parse_version
from .core.log import log_event
from .core.settings_spec import go_features, update_rollout_allows
from .link.registry import LinkRegistry

log = logging.getLogger(__name__)

STATE_ONLINE = "online"
STATE_DEGRADED = "degraded"
STATE_OFFLINE = "offline"
STATE_UNINSTALLING = "uninstalling"
STATE_UNINSTALLED = "uninstalled"

TRANSPORT_WS = "ws"
TRANSPORT_POLL = "poll"
TRANSPORT_NONE = "none"

# locked 仅指「锁屏画面采集已被策略关闭」（state=locked）；正常采到锁屏/登录界面画面时
# Go 受控端上报 state="ok" + session_state="LOCKED"/"LOGON_UI"，能力位照常开放。
_CAPTURE_BLOCKING_STATES = frozenset({"blocked", "no_session", "locked"})

#: 触控板（仅输入、不传画面）从 0.3.29 起受控端才支持；旧版会忽略 video
#: 标志继续采屏上行，因此不能向他们开放这个模式。
CONTROL_INPUT_ONLY_SINCE = "0.3.29"
#: Go 伴生受控端从 0.3.31 起实现 files（12 种操作 + 分片读写）；旧 Go 版
#: 未实现 files，能力位必须如实为 false（否则服务端会把文件操作路由给旧版）。
GO_FILES_SINCE = "0.3.31"
#: Go 0.3.32 起实现 screenshot 命令与周期采屏/帧上传（timeline）；旧版 Go
#: 不声明这两个能力，服务端路由/采集归属都不会落到旧版。
GO_SCREENSHOT_SINCE = "0.3.32"
#: Go 0.3.33 起实现实时控制（WS 二进制控制帧 + 用户会话 helper 采屏/输入注入）。
GO_CONTROL_SINCE = "0.3.33"
#: Go 0.3.37 起实现自动更新（下载/校验/解压/预检/helper swap/回滚）与远程卸载。
GO_UPDATE_SINCE = "0.3.37"
GO_UNINSTALL_SINCE = "0.3.37"


def _version_at_least(agent_version: str | None, floor: str) -> bool:
    try:
        return parse_version(agent_version or "0.0.0") >= parse_version(floor)
    except ValueError:
        return False


def is_go_agent(device_or_impl: Any) -> bool:
    """True when a device row (or ``agent_impl`` value) is the Go companion agent."""

    if isinstance(device_or_impl, str):
        value = device_or_impl
    else:
        value = getattr(device_or_impl, "agent_impl", "") or ""
    return str(value).strip().lower() == "go"


def _supports_input_only(agent_version: str | None) -> bool:
    try:
        return parse_version(agent_version or "0.0.0") >= parse_version(CONTROL_INPUT_ONLY_SINCE)
    except ValueError:
        return False


@dataclass(frozen=True, slots=True)
class DeviceState:
    """Everything presence needs to know about a device (no ORM dependency)."""

    device_id: int
    uid: str
    last_seen_ms: int = 0
    agent_version: str = ""
    #: Go 受控端并存标记：""/python = 现有受控端，go = Go 阶段 1 受控端。
    agent_impl: str = ""
    #: Go 伴生记录的同机主机 uid（用于折叠到主机卡片）。
    host_uid: str = ""
    protocol: int = 2
    uninstalled_at_ms: int | None = None
    uninstall_pending: bool = False
    settings: Mapping[str, Any] = field(default_factory=dict)
    capture: Mapping[str, Any] | None = None
    boot_id: str = ""

    @classmethod
    def from_orm(cls, device: Any) -> DeviceState:
        """Map an ORM ``Device`` (or any duck-typed row) into the presence input."""

        sysinfo = getattr(device, "sysinfo", None)
        capture = sysinfo.get("capture") if isinstance(sysinfo, dict) else None
        return cls(
            device_id=int(getattr(device, "id", 0) or 0),
            uid=str(getattr(device, "uid", "") or ""),
            last_seen_ms=int(getattr(device, "last_seen_ms", 0) or 0),
            agent_version=str(getattr(device, "agent_version", "") or ""),
            agent_impl=str(getattr(device, "agent_impl", "") or ""),
            host_uid=str(getattr(device, "host_uid", "") or ""),
            protocol=int(getattr(device, "protocol", 2) or 2),
            uninstalled_at_ms=getattr(device, "uninstalled_at_ms", None),
            settings=dict(getattr(device, "settings", None) or {}),
            capture=capture if isinstance(capture, Mapping) else None,
            boot_id=str(getattr(device, "boot_id", "") or ""),
        )


def _transport_of(carrier: str | None) -> str:
    if carrier == TRANSPORT_WS:
        return TRANSPORT_WS
    if carrier in {"http", "poll"}:
        return TRANSPORT_POLL
    return TRANSPORT_NONE


def _effective_capture(capture: Mapping[str, Any] | None, settings: Settings, now: int) -> dict[str, Any] | None:
    if not isinstance(capture, Mapping):
        return None
    try:
        reported = int(capture.get("at_ms") or 0)
    except (TypeError, ValueError):
        return None
    # Missing/zero at_ms is stale by definition: an untimestamped health report
    # must never keep capabilities alive forever.
    if not reported or now - reported > settings.capture_stale_ms:
        return None
    workers_raw = capture.get("workers")
    workers = [str(item)[:120] for item in workers_raw[:32]] if isinstance(workers_raw, list) else []
    sessions_raw = capture.get("sessions")
    try:
        sessions = int(sessions_raw) if sessions_raw is not None else None
    except (TypeError, ValueError):
        sessions = None
    return {
        "state": str(capture.get("state") or "")[:30],
        "reason": str(capture.get("reason") or "")[:200],
        "sessions": sessions,
        "workers": workers,
        "at_ms": reported,
        **clean_capture_extra(capture),
    }


@dataclass
class PresenceContext:
    """Isolated evaluator; production uses the module-level configured instance."""

    settings: Settings
    registry: LinkRegistry
    clock: Clock = SYSTEM_CLOCK
    latest_agent_version: str | None = None
    latest_go_agent_version: str | None = None

    def snapshot(self, device: DeviceState | Any) -> dict[str, Any]:
        state = device if isinstance(device, DeviceState) else DeviceState.from_orm(device)
        now = self.clock.now_ms()

        session = None if state.uninstalled_at_ms else self.registry.get(state.device_id)
        carrier = str(getattr(session, "carrier", "") or "") if session is not None else ""
        session_last = int(getattr(session, "last_seen_ms", 0) or 0) if session is not None else 0
        channel_since = getattr(session, "connected_at_ms", None) if session is not None else None
        protocol = int(getattr(session, "protocol", 0) or state.protocol) if session is not None else state.protocol
        last_seen = max(int(state.last_seen_ms or 0), session_last)

        if state.uninstalled_at_ms:
            presence_state = STATE_UNINSTALLED
            transport = TRANSPORT_NONE
            reason = "受控端已卸载"
        elif state.uninstall_pending:
            presence_state = STATE_UNINSTALLING
            transport = _transport_of(carrier)
            reason = "正在执行远程卸载"
        else:
            fresh_ws = carrier == TRANSPORT_WS and session_last > 0 and now - session_last <= self.settings.ws_stale_ms
            fresh_poll = carrier in {"http", "poll"} and session_last > 0 and now - session_last <= self.settings.poll_stale_ms
            if fresh_ws:
                presence_state = STATE_ONLINE
                transport = TRANSPORT_WS
                reason = "实时链路已连接"
            elif fresh_poll:
                presence_state = STATE_ONLINE
                transport = TRANSPORT_POLL
                reason = "轮询链路已连接"
            elif last_seen and now - last_seen <= self.settings.offline_after_ms:
                presence_state = STATE_DEGRADED
                transport = TRANSPORT_NONE
                reason = f"{max(0, now - last_seen) // 1000} 秒前有上报，当前没有活动链路"
            else:
                presence_state = STATE_OFFLINE
                transport = TRANSPORT_NONE
                reason = f"超过 {self.settings.agent_offline_after_s} 秒没有任何上报"

        capture = _effective_capture(state.capture, self.settings, now)
        has_newer_package = self._has_newer_package(state)
        capabilities = _capabilities(presence_state, transport, state, capture, has_newer_package)
        if presence_state in {STATE_ONLINE, STATE_DEGRADED} and capture:
            capture_state = str(capture.get("state") or "")
            if capture_state in _CAPTURE_BLOCKING_STATES:
                detail = str(capture.get("reason") or "")
                if capture_state == "no_session":
                    reason = detail or "没有已登录的交互式桌面，无法采集屏幕"
                elif capture_state == "locked":
                    reason = detail or "桌面已锁屏且未开启锁屏画面采集（仍可仅输入远程解锁）"
                else:
                    # blocked 表示采集持续失败（如 BitBlt 失败），不代表采屏进程不在运行。
                    reason = detail or "屏幕采集暂时失败（受控端自动重试中）"
                capabilities = {**capabilities, "screenshot": False, "control": False}

        age_ms = max(0, now - last_seen) if last_seen else None
        return {
            "state": presence_state,
            "transport": transport,
            "reason": reason,
            "last_seen_ms": last_seen,
            "age_ms": age_ms,
            "channel_since_ms": channel_since,
            "capabilities": capabilities,
            "capture": capture,
            "self_update_blocked": self._self_update_blocked(state),
            "protocol": protocol,
            "server_time_ms": now,
        }

    def _self_update_blocked(self, state: DeviceState) -> str | None:
        if is_go_agent(state.agent_impl):
            version = (state.agent_version or "").strip()
            if can_self_update(version) and _version_at_least(version, GO_UPDATE_SINCE):
                return None
            if not version:
                return "Go 受控端版本未知，无法自动升级，需重新运行安装脚本"
            return f"Go 受控端 {version} 无法自动升级，需重新运行安装脚本"
        if "update" in go_features((state.settings or {}).get("go_features", "")):
            return "自动更新已由 Go 伴生受控端接管"
        version = (state.agent_version or "").strip()
        if can_self_update(version):
            return None
        if not version:
            return "受控端版本未知，无法自动升级，需重新运行安装脚本"
        return f"受控端 {version} 无法自动升级，需重新运行安装脚本"

    def _go_rollout_allows(self, state: DeviceState) -> bool:
        """Go 伴生的灰度名单判定：名单按主机 uid 配置，也可直接写 -G uid。

        主机卡片的 offer/routing 都以主机 uid 参与灰度（``update_offer``），
        presence 若只拿伴生行自己的 uid 判定，会让名单内的主机在能力位上
        看不到 ``update``，路由随之预下发回退到 Python。
        """

        values = dict(state.settings)
        if update_rollout_allows(values, state.uid):
            return True
        host_uid = str(state.host_uid or "").strip().upper()
        if not host_uid:
            uid = str(state.uid or "").strip()
            if uid.upper().endswith("-G") and len(uid) > 2:
                host_uid = uid[:-2].upper()
        return bool(host_uid) and update_rollout_allows(values, host_uid)

    def _has_newer_package(self, state: DeviceState) -> bool:
        """A newer agent package exists and the device is on an upgradeable base."""

        if is_go_agent(state.agent_impl):
            latest = (self.latest_go_agent_version or "").strip()
            if not latest:
                return False
            if not self._go_rollout_allows(state):
                return False
            return is_newer(latest, state.agent_version or "")
        latest = (self.latest_agent_version or "").strip()
        if not latest:
            return False
        # 灰度发布：名单非空时只有名单内设备看到可更新能力；名单来自
        # effective settings（device_state 注入的全局+设备级合并结果）。
        if not update_rollout_allows(dict(state.settings), state.uid):
            return False
        return is_newer(latest, state.agent_version or "")


def _lockscreen_policy_allows(device: DeviceState, capture: Mapping[str, Any] | None) -> bool:
    """锁屏/登录界面采集策略闸：关闭时不放画面（截图/视频），但不影响仅输入远程解锁。"""

    if capture is None or bool((device.settings or {}).get("lockscreen_capture_enabled", True)):
        return True
    session_state = str(capture.get("session_state") or "").upper()
    return session_state not in {"LOCKED", "LOGON_UI", "SECURE_DESKTOP"}


def _capabilities(
    state: str,
    transport: str,
    device: DeviceState,
    capture: Mapping[str, Any] | None,
    has_newer_package: bool,
) -> dict[str, bool]:
    """The single capability derivation (A13). Nothing else may compute this."""

    if is_go_agent(device.agent_impl):
        # Go 端能力按版本逐个补齐：0.3.31 files；0.3.32 screenshot/timeline；
        # 0.3.33 control/control_input；0.3.37 update/uninstall。
        active = state == STATE_ONLINE
        capture_state = str((capture or {}).get("state") or "")
        capture_ok = capture_state not in _CAPTURE_BLOCKING_STATES
        session_ok = capture_state != "no_session"
        control_enabled = bool(device.settings.get("control_enabled", True))
        screenshot_ready = active and _version_at_least(device.agent_version, GO_SCREENSHOT_SINCE)
        control_ready = (
            active
            and transport == TRANSPORT_WS
            and control_enabled
            and _version_at_least(device.agent_version, GO_CONTROL_SINCE)
        )
        return {
            "control": control_ready and capture_ok and _lockscreen_policy_allows(device, capture),
            "control_input": control_ready and session_ok,
            "files": active and _version_at_least(device.agent_version, GO_FILES_SINCE),
            "screenshot": screenshot_ready and capture_ok and _lockscreen_policy_allows(device, capture),
            "timeline": screenshot_ready,
            "update": (
                active
                and _version_at_least(device.agent_version, GO_UPDATE_SINCE)
                and can_self_update(device.agent_version)
                and has_newer_package
            ),
            "uninstall": active and _version_at_least(device.agent_version, GO_UNINSTALL_SINCE),
        }
    active = state == STATE_ONLINE
    capture_state = str((capture or {}).get("state") or "")
    capture_ok = active and capture_state not in _CAPTURE_BLOCKING_STATES
    control_enabled = bool(device.settings.get("control_enabled", True))
    # 仅输入模式不依赖采屏：只要有一个已登录的交互式会话（worker 存在）即可。
    session_ok = active and capture_state != "no_session"
    update_owned_by_go = "update" in go_features((device.settings or {}).get("go_features", ""))
    return {
        "control": (
            active
            and transport == TRANSPORT_WS
            and control_enabled
            and capture_ok
            and _lockscreen_policy_allows(device, capture)
        ),
        "control_input": (
            active
            and transport == TRANSPORT_WS
            and control_enabled
            and session_ok
            and _supports_input_only(device.agent_version)
        ),
        "files": active,
        "screenshot": capture_ok and _lockscreen_policy_allows(device, capture),
        "timeline": True,
        "update": (
            active
            and has_newer_package
            and can_self_update(device.agent_version)
            and not update_owned_by_go
        ),
        "uninstall": active,
    }


_context: PresenceContext | None = None


def configure(
    settings: Settings,
    registry: LinkRegistry,
    *,
    latest_agent_version: str | None = None,
    latest_go_agent_version: str | None = None,
    clock: Clock | None = None,
) -> PresenceContext:
    """Bind the process-wide evaluator (idempotent; called by ``main.lifespan``)."""

    global _context
    _context = PresenceContext(
        settings=settings,
        registry=registry,
        clock=clock or SYSTEM_CLOCK,
        latest_agent_version=latest_agent_version,
        latest_go_agent_version=latest_go_agent_version,
    )
    log_event(
        log,
        logging.INFO,
        "presence.configured",
        ws_stale_ms=settings.ws_stale_ms,
        poll_stale_ms=settings.poll_stale_ms,
        offline_after_ms=settings.offline_after_ms,
        capture_stale_ms=settings.capture_stale_ms,
    )
    return _context


def set_latest_agent_version(version: str | None) -> None:
    """Refresh the package-fed part of the update capability (console uploads)."""

    context = _require_context()
    context.latest_agent_version = version
    log_event(log, logging.INFO, "presence.latest_agent_version", version=version)


def set_latest_go_agent_version(version: str | None) -> None:
    """Refresh the Go companion update capability (console uploads / startup)."""

    context = _require_context()
    context.latest_go_agent_version = version
    log_event(log, logging.INFO, "presence.latest_go_agent_version", version=version)


def reset() -> None:
    global _context
    _context = None


def _require_context() -> PresenceContext:
    if _context is None:
        raise RuntimeError("presence not configured; call presence.configure() during startup")
    return _context


def snapshot(device: DeviceState | Any) -> dict[str, Any]:
    """The single online/capabilities judgement used by every consumer."""

    return _require_context().snapshot(device)


def snapshot_many(devices: list[DeviceState]) -> list[dict[str, Any]]:
    context = _require_context()
    return [context.snapshot(device) for device in devices]


__all__ = [
    "GO_CONTROL_SINCE",
    "GO_FILES_SINCE",
    "GO_SCREENSHOT_SINCE",
    "GO_UNINSTALL_SINCE",
    "GO_UPDATE_SINCE",
    "STATE_DEGRADED",
    "STATE_OFFLINE",
    "STATE_ONLINE",
    "STATE_UNINSTALLED",
    "STATE_UNINSTALLING",
    "TRANSPORT_NONE",
    "TRANSPORT_POLL",
    "TRANSPORT_WS",
    "DeviceState",
    "PresenceContext",
    "configure",
    "is_go_agent",
    "reset",
    "set_latest_agent_version",
    "set_latest_go_agent_version",
    "snapshot",
    "snapshot_many",
]