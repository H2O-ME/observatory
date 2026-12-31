"""Realtime control: short-lived grants, a relay socket and a hard TTL.

A5 is enforced in three independent places, so a lost timer or a lost DELETE
cannot leave input flowing:

1. every input frame re-checks the grant and ``now < expires_at_ms`` before it is
   translated into ``session.send("control", action="input")``;
2. a per-grant timer sends ``ctrl_stop`` and closes the browser socket at TTL;
3. ``DELETE /devices/{uid}/control/{token}`` marks the grant revoked, sends
   ``ctrl_stop`` and closes the socket immediately.

Only devices whose presence says ``capabilities.control`` may be granted a
session (A13), and only a WebSocket carrier can carry it.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import json
import logging
import secrets
import threading
from collections.abc import Mapping
from dataclasses import dataclass, field
from typing import Any, Iterable

from fastapi import APIRouter, Depends, Request, WebSocket, WebSocketDisconnect
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from .. import presence
from ..core.clock import now_ms
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import Device
from . import audit
from .companions import host_family_ids
from .deps import client_ip, get_links, get_settings, require_admin, store
from .dto import stamp
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(
    prefix="/devices",
    tags=["control"],
    route_class=ConsoleRoute,
)

DEFAULT_TTL_S = 600
MIN_TTL_S = 30
MAX_TTL_S = 3600
CONTROL_SEND_DEADLINE_MS = 5_000
CONTROL_DEADLINE_MS = 5_000
CLOSE_NO_CHANNEL = 4409
CLOSE_REVOKED = 4410
#: A5: the per-grant TTL timer closes the viewer with an explicit code so the
#: browser can distinguish "your 600 s control session expired" from a revoke.
CLOSE_TTL = 4408
#: 0.3.33：受控端自己上报控制结束（helper 退出/本地租约到期/启动失败）。
#: 单独一个码，观看端才能把它和"没有实时通道"区分开；旧版前端按默认分支
#: 显示"控制会话已结束"。
CLOSE_AGENT_ENDED = 4411
#: WebSocket 关闭原因最多 123 字节 UTF-8。
_MAX_CLOSE_REASON_BYTES = 120

#: 画面模式（video=true）下无法出帧的采屏/会话状态。能力位仍可能为 true
#: （典型：Go 上报 capture.state=ok 但 session_state=SECURE_DESKTOP），必须在
#: 授权前按 snapshot 的真实 capture 字段快速失败，否则会 200 + WS ready 却 0 帧。
_VIDEO_BLOCKING_CAPTURE_STATES = frozenset({"blocked", "locked", "no_session"})
_VIDEO_BLOCKING_SESSION_STATES = frozenset({"SECURE_DESKTOP"})
_VIDEO_BLOCKING_ERROR_KINDS = frozenset({"secure_desktop"})
_GENERIC_SNAPSHOT_REASONS = frozenset({"实时链路已连接", "轮询链路已连接"})


def _video_capture_blocked_reason(snapshot: dict[str, Any]) -> str | None:
    """Return a user-facing reason when video=true cannot actually produce frames.

    Only inspects snapshot fields already produced by ``presence`` (``capture.state``,
    ``capture.session_state``, ``capture.error_kind``, ``reason``); never derives a
    second capability model. Touchpad mode (video=false) deliberately bypasses it.
    """

    capture = snapshot.get("capture")
    if not isinstance(capture, Mapping):
        return None
    capture_state = str(capture.get("state") or "").strip().lower()
    session_state = str(capture.get("session_state") or "").strip().upper()
    error_kind = str(capture.get("error_kind") or "").strip().lower()
    detail = str(capture.get("reason") or "").strip()
    # Python 主机 worker 采屏关闭（disabled/「采集已关闭」）被 runtime 汇总为 starting，
    # 而正常机器刚启动的 starting 不应误伤，故只拦明确停用原因。
    disabled_reason = capture_state == "disabled" or (
        capture_state == "starting" and "采集已关闭" in detail
    )
    if (
        not disabled_reason
        and capture_state not in _VIDEO_BLOCKING_CAPTURE_STATES
        and session_state not in _VIDEO_BLOCKING_SESSION_STATES
        and error_kind not in _VIDEO_BLOCKING_ERROR_KINDS
    ):
        return None
    if detail:
        return detail
    reason = str(snapshot.get("reason") or "").strip()
    if reason and reason not in _GENERIC_SNAPSHOT_REASONS:
        return reason
    if session_state == "SECURE_DESKTOP" or error_kind == "secure_desktop":
        return "当前处于安全桌面，无法采集实时画面，请改用触控板模式"
    return reason or "设备当前不可实时控制"


@dataclass
class Grant:
    token: str
    device_id: int
    device_uid: str
    fps: int
    quality: int
    expires_at_ms: int
    actor: str
    #: 0.3.29 触控板模式：False 时受控端不采集、不上行画面，只注入输入。
    video: bool = True
    #: 0.3.33：Go 伴生接管 control 时，控制信封/二进制帧要发给实际执行者行；
    #: device_id 仍指向请求的主机行（浏览端路径的锚点）。
    agent_device_id: int = 0
    agent_uid: str = ""
    #: 主机级单 viewer 锁的锚点集合：同一台物理主机的全部设备行（Python 主机
    #: 行 + 同机 Go 伴生行）。无论 grant 经哪一行创建，新 grant 都能抢占旧会话，
    #: 卸载/删除/归属切换经任意一行撤销也都能命中。
    lock_ids: frozenset[int] = frozenset()
    revoked: bool = False
    viewer: Any = None
    send_lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    tasks: set[asyncio.Task] = field(default_factory=set)

    @property
    def expired(self) -> bool:
        return now_ms() >= self.expires_at_ms


def _close_reason(text: str) -> str:
    """WebSocket close reasons are capped at 123 bytes of UTF-8."""

    return str(text or "").encode("utf-8")[:_MAX_CLOSE_REASON_BYTES].decode("utf-8", errors="ignore")


class ControlSessions:
    def __init__(self) -> None:
        self._grants: dict[str, Grant] = {}
        self._lock = threading.Lock()

    def grant(
        self,
        *,
        device: Device,
        fps: int,
        quality: int,
        ttl_s: int,
        actor: str,
        video: bool = True,
        agent_device_id: int = 0,
        agent_uid: str = "",
        lock_ids: Iterable[int] = (),
    ) -> Grant:
        token = secrets.token_urlsafe(24)
        executor = int(agent_device_id or device.id)
        grant = Grant(
            token=token,
            device_id=device.id,
            device_uid=device.uid,
            fps=fps,
            quality=quality,
            expires_at_ms=now_ms() + ttl_s * 1000,
            actor=actor,
            video=video,
            agent_device_id=executor,
            agent_uid=str(agent_uid or device.uid),
            lock_ids=frozenset(int(value) for value in lock_ids) | {int(device.id), executor},
        )
        with self._lock:
            self._grants[token] = grant
        return grant

    def get(self, token: str, *, device_id: int | None = None) -> Grant | None:
        grant = self.peek(token)
        if grant is None:
            return None
        if grant.expired or grant.revoked:
            return None
        if device_id is not None and grant.device_id != device_id:
            return None
        return grant

    def peek(self, token: str) -> Grant | None:
        """The grant record as stored, regardless of expiry/revocation."""

        with self._lock:
            return self._grants.get(token)

    def remove(self, token: str) -> Grant | None:
        with self._lock:
            return self._grants.pop(token, None)

    @staticmethod
    def _matches(grant: Grant, device_id: int) -> bool:
        ids = grant.lock_ids or {grant.device_id, grant.agent_device_id or grant.device_id}
        return int(device_id) in ids

    def revoke_device(self, device_id: int) -> list[str]:
        with self._lock:
            tokens = [token for token, grant in self._grants.items() if self._matches(grant, device_id)]
        return [token for token in tokens if self.remove(token) is not None]

    def grants_for(self, device_id: int) -> list[Grant]:
        """Live grant objects for a device (host row or its Go companion)."""

        with self._lock:
            return [grant for grant in self._grants.values() if self._matches(grant, device_id)]

    def active_count(self) -> int:
        with self._lock:
            return sum(1 for grant in self._grants.values() if not grant.expired and not grant.revoked)

    def tokens_for(self, device_id: int) -> list[str]:
        with self._lock:
            return [token for token, grant in self._grants.items() if self._matches(grant, device_id)]


SESSIONS = ControlSessions()


async def _send_to_agent(links: Any, grant: Grant, body: dict[str, Any]) -> bool:
    """Queue one control envelope on the executor's live session (best effort)."""

    agent_session = (
        links.get(int(grant.agent_device_id or grant.device_id)) if links is not None else None
    )
    if agent_session is None:
        return False
    try:
        await agent_session.send("control", body, deadline_ms=CONTROL_SEND_DEADLINE_MS)
        return True
    except Exception as exc:  # noqa: BLE001 - carrier errors are logged, not ignored
        log.warning("control send failed device=%s token_hint=%s: %s", grant.device_id, grant.token[:8], exc)
        return False


async def _close_viewer(grant: Grant, code: int, reason: str) -> None:
    viewer = grant.viewer
    grant.viewer = None
    if viewer is None:
        return
    async with grant.send_lock:
        try:
            await viewer.close(code=code, reason=_close_reason(reason))
        except (RuntimeError, WebSocketDisconnect) as exc:
            # The peer is already gone; log it instead of swallowing silently (A22).
            log.debug("control viewer close failed token_hint=%s code=%s: %s", grant.token[:8], code, exc)


async def _end_grant(links: Any, grant: Grant, *, code: int, reason: str, send_stop: bool = True) -> bool:
    """The one way a grant ends: ``ctrl_stop`` → close the browser socket → cancel timers.

    Idempotent; returns False when the grant had already ended. *send_stop* is
    False when the agent itself reported the end — there is nothing to tell it.
    """

    if grant.revoked:
        return False
    grant.revoked = True
    SESSIONS.remove(grant.token)
    if send_stop:
        await _send_to_agent(links, grant, {"session": grant.token, "action": "stop"})
    await _close_viewer(grant, code, reason)
    for task in list(grant.tasks):
        if task is not asyncio.current_task():
            task.cancel()
    return True


async def stop_grant(request: Request, grant: Grant, *, code: int = CLOSE_REVOKED, reason: str = "revoked") -> None:
    """Send ``ctrl_stop`` and close the browser socket (A5)."""

    await _end_grant(get_links(request), grant, code=code, reason=reason)


async def _expire_after(request: Request, grant: Grant) -> None:
    delay_s = max(0.0, (grant.expires_at_ms - now_ms()) / 1000)
    try:
        await asyncio.sleep(delay_s)
    except asyncio.CancelledError:
        raise
    if grant.revoked:
        return
    log.info("control TTL expired device=%s token_hint=%s", grant.device_id, grant.token[:8])
    await stop_grant(request, grant, code=CLOSE_TTL, reason="ttl expired")


async def _grant_ttl_watchdog(app: Any, grant: Grant) -> None:
    """F23: TTL fallback armed at grant time (the socket timer covers the connected case)."""

    delay_s = max(0.0, (grant.expires_at_ms - now_ms()) / 1000)
    try:
        await asyncio.sleep(delay_s)
    except asyncio.CancelledError:
        raise
    if grant.revoked or grant.viewer is not None:
        # Either already stopped, or the viewer socket owns the full stop path.
        return
    grant.revoked = True
    SESSIONS.remove(grant.token)
    database = getattr(app.state, "db", None)
    if database is not None:
        try:
            async with database.sessionmaker() as session:
                await audit.record(
                    session,
                    action=audit.ACTION_CONTROL_GRANT,
                    detail={"stage": "ttl", "token_hint": grant.token[:8], "device_id": grant.device_id},
                )
        except Exception as exc:  # noqa: BLE001 - audit is best-effort here
            log.warning("control watchdog audit failed: %s", exc)


async def revoke_device_grants(
    app: Any,
    device_id: int,
    *,
    code: int = CLOSE_REVOKED,
    reason: str = "revoked",
) -> int:
    """Stop every live grant for a device (uninstall ack, delete, session swap).

    ``stop_grant`` needs a ``Request`` for the agent session lookup; this variant
    reads the registry straight from ``app.state`` so assembly/background code
    can revoke without a request context. Returns the number of grants stopped.

    *device_id* may be any row of the machine (Python host row or Go companion
    row): grants are matched by their host family, never by one row only.
    """

    stopped = 0
    links = getattr(app.state, "links", None)
    for grant in SESSIONS.grants_for(int(device_id)):
        if await _end_grant(links, grant, code=code, reason=reason):
            stopped += 1
    return stopped


async def revoke_grant_session(
    app: Any, device_id: int, token: str, *, reason: str
) -> bool:
    """The agent itself ended one control session (helper exit / lease / failure).

    The viewer must not sit on a frozen picture until the TTL: close it now
    with :data:`CLOSE_AGENT_ENDED`. Only a row of the grant's own host family
    may end it, and only by the exact session token; anything else is ignored.
    """

    grant = SESSIONS.peek(token)
    if grant is None or not ControlSessions._matches(grant, int(device_id)):
        return False
    return await _end_grant(
        getattr(app.state, "links", None),
        grant,
        code=CLOSE_AGENT_ENDED,
        reason=reason,
        send_stop=False,
    )


async def _load_device(session: AsyncSession, uid: str) -> Device:
    device = (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
    if device is None:
        raise AppError.gone("设备不存在")
    return device


@router.post("/{uid}/control")
async def create_control_grant(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
    _admin: dict = Depends(require_admin),
) -> dict[str, Any]:
    device = await _load_device(session, uid)
    settings = get_settings(request)
    if not payload.get("confirm"):
        raise AppError.bad_request("需要显式确认才能开始远程控制")
    try:
        ttl_s = int(payload.get("ttl_s", DEFAULT_TTL_S))
    except (TypeError, ValueError) as exc:
        raise AppError.bad_request("ttl_s 必须是整数") from exc
    if ttl_s < MIN_TTL_S or ttl_s > MAX_TTL_S:
        raise AppError.bad_request(f"ttl_s 必须在 {MIN_TTL_S}..{MAX_TTL_S} 秒之间")
    # 0.3.29：video=false = 触控板模式，受控端不采集、不上行画面。
    video = payload.get("video", True)
    if not isinstance(video, bool):
        raise AppError.bad_request("video 必须是布尔值")

    effective = await store().effective(session, device.settings or {})
    if not effective.get("control_enabled", True):
        raise AppError.unsupported("该设备的实时控制已被禁用")

    # A13: capability only, never a locally re-derived condition. 0.3.33：
    # 按 go_features 归属解析唯一执行者（主机 Python 行或同机 Go 伴生行）；
    # 默认/回退始终是 Python 主机行，Go 离线或能力位不满足时自动留在主机。
    from .devices import resolve_feature_target

    target, snapshot = await resolve_feature_target(
        session, device, "control", capability="control" if video else "control_input"
    )
    capabilities = snapshot.get("capabilities", {})
    if not capabilities.get("control" if video else "control_input"):
        if not video:
            raise AppError.unsupported("触控板模式需要受控端 0.3.29 或更高版本，且必须有已登录的桌面会话")
        raise AppError.unsupported(str(snapshot.get("reason") or "设备当前不可实时控制"))
    if video:
        blocked_reason = _video_capture_blocked_reason(snapshot)
        if not blocked_reason and not presence.is_go_agent(device):
            # SECURE_DESKTOP 是整机级桌面状态：Go 伴生已明确上报安全桌面（即使
            # resolve_feature_target 回退到上报滞后/采集关闭的 host 行），视频模式同样出不了帧。
            from .devices import _go_companion_device

            comp = await _go_companion_device(session, device)  # noqa: PLC0415
            if comp is not None and str(comp[2].get("state") or "") in {"online", "degraded"}:
                comp_reason = _video_capture_blocked_reason(comp[2])
                comp_cap = (comp[2].get("capture") or {}) if isinstance(comp[2].get("capture"), Mapping) else {}
                comp_ss = str(comp_cap.get("session_state") or "").strip().upper()
                comp_ek = str(comp_cap.get("error_kind") or "").strip().lower()
                if comp_reason and (comp_ss == "SECURE_DESKTOP" or comp_ek == "secure_desktop"):
                    blocked_reason = comp_reason
        if blocked_reason:
            raise AppError.unsupported(blocked_reason)
    agent_session = get_links(request).get(target.id)
    if agent_session is None:
        raise AppError.unsupported("设备没有活动链路")

    # F23: one viewer per machine. The lock spans every row of the host family
    # (Python host row + Go companion rows), whichever row the earlier grant
    # came through — a second grant kills the first instead of the worker's
    # single control stream silently dropping the older viewer's fps to zero
    # while it kept injecting.
    lock_ids = await host_family_ids(session, device)
    for lock_id in sorted(lock_ids):
        await revoke_device_grants(request.app, lock_id, reason="superseded by a new control session")

    grant = SESSIONS.grant(
        device=device,
        fps=int(effective.get("control_fps", 8)),
        quality=int(effective.get("control_quality", 55)),
        ttl_s=ttl_s,
        actor="console",
        video=video,
        agent_device_id=int(target.id),
        agent_uid=str(target.uid or ""),
        lock_ids=lock_ids,
    )
    # F23: the TTL watchdog is armed at grant time, not at socket time — a
    # token that never reaches the WS used to live in the table forever.
    grant.tasks.add(
        asyncio.create_task(_grant_ttl_watchdog(request.app, grant), name=f"control-watchdog-{grant.token}")
    )
    await audit.record(
        session,
        action=audit.ACTION_CONTROL_GRANT,
        device=device,
        ip=client_ip(request),
        # F17: only a short fingerprint — the audit table lives up to 10 years
        # and anyone who can read it must not be able to replay the live token.
        detail={
            "ttl_s": ttl_s,
            "fps": grant.fps,
            "quality": grant.quality,
            "video": grant.video,
            "token_hint": grant.token[:8],
        },
    )
    return stamp(
        {
            "token": grant.token,
            "expires_at_ms": grant.expires_at_ms,
            "fps": grant.fps,
            "quality": grant.quality,
            "video": grant.video,
            "ws_path": f"/api/v1/devices/{device.uid}/control",
            # 观看端 WS 的候选域名（优先序，非锁定）：不同设备/网络到各域名的
            # 质量不同，客户端应逐个尝试并在失败时切换（2026-10-25 生产事故：
            # 国内 CDN 对长连 WS 有分钟级静默掐断，单一同源连接必然周期性死）。
            "ws_bases": list(settings.base_urls),
        },
        deadline=CONTROL_DEADLINE_MS,
    )


@router.delete("/{uid}/control/{token}")
async def revoke_control_grant(
    uid: str,
    token: str,
    request: Request,
    session: AsyncSession = Depends(get_session),
    _admin: dict = Depends(require_admin),
) -> dict[str, Any]:
    device = await _load_device(session, uid)
    grant = SESSIONS.get(token, device_id=device.id)
    if grant is None:
        raise AppError.gone("控制会话不存在或已过期")
    await stop_grant(request, grant)
    await audit.record(
        session,
        action=audit.ACTION_CONTROL_GRANT,
        device=device,
        ip=client_ip(request),
        detail={"stage": "revoked", "token_hint": token[:8]},
    )
    return stamp({"ok": True, "message": "已结束控制会话"})


@router.websocket("/{uid}/control")
async def control_socket(websocket: WebSocket, uid: str) -> None:
    runtime_links = websocket.app.state.links
    grant_token = websocket.query_params.get("token", "")
    if not grant_token:
        await websocket.close(code=4401, reason="control grant required")
        return
    await websocket.accept()

    async with websocket.app.state.db.sessionmaker() as session:
        device = (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
    if device is None:
        await websocket.close(code=4404, reason="device not found")
        return

    grant = SESSIONS.get(grant_token, device_id=device.id)
    if grant is None:
        await websocket.close(code=4401, reason="invalid grant")
        return
    agent_device_id = int(getattr(grant, "agent_device_id", 0) or device.id)
    agent_session = runtime_links.get(agent_device_id)
    if agent_session is None:
        await websocket.close(code=CLOSE_NO_CHANNEL, reason="no realtime channel")
        return
    open_control = getattr(agent_session, "open_control", None)
    if not callable(open_control):
        await websocket.close(code=CLOSE_NO_CHANNEL, reason="agent cannot stream control")
        return
    stream = open_control(grant.token)
    if stream is None:
        await websocket.close(code=CLOSE_NO_CHANNEL, reason="agent cannot stream control")
        return

    grant.viewer = websocket
    # P1（2026-10 业务审查）：观看会话全程留痕。grant 创建有审计，但 WS
    # 建立/结束此前无记录——无法回答"谁在何时真的看了屏幕、看了多久"。
    view_started_ms = now_ms()
    try:
        async with websocket.app.state.db.sessionmaker() as audit_session:
            await audit.record(
                audit_session,
                action=audit.ACTION_CONTROL_VIEW,
                device=device,
                ip=(websocket.client.host if websocket.client else ""),
                detail={"stage": "view_started", "token_hint": grant.token[:8]},
            )
    except Exception:  # noqa: BLE001 - 审计失败不能中断观看
        log.warning("control view_started audit failed")
    # 0.3.43：观看端声明支持 OBSF 分块增量容器时才向受控端协商 delta，
    # 旧缓存 WebUI / 旧受控端继续走全量 JPEG（互不破坏）。
    want_delta = websocket.query_params.get("delta", "").strip().lower() in {"1", "true", "yes", "on"}
    await websocket.send_json(
        {
            "type": "ready",
            "fps": grant.fps,
            "quality": grant.quality,
            "delta": bool(want_delta and grant.video),
            "expires_at_ms": grant.expires_at_ms,
            "server_time_ms": now_ms(),
        }
    )
    sent = await _send_to_agent(
        runtime_links,
        grant,
        {
            "session": grant.token,
            "action": "start",
            "fps": grant.fps,
            "quality": grant.quality,
            "video": grant.video,
            "delta": bool(want_delta and grant.video),
            "ttl_s": max(1, (grant.expires_at_ms - now_ms()) // 1000),
        },
    )
    if not sent:
        await stop_grant(websocket, grant, code=CLOSE_NO_CHANNEL, reason="agent unreachable")
        with contextlib.suppress(Exception):
            await websocket.close(code=CLOSE_NO_CHANNEL, reason="agent unreachable")
        return

    async def send_input(body: dict[str, Any]) -> None:
        """输入事件直发（尽力而为），失败只丢这一条。"""

        transient = getattr(agent_session, "send_transient", None)
        if callable(transient):
            await transient("control", body)
            return
        with contextlib.suppress(Exception):
            await agent_session.send("control", body, deadline_ms=CONTROL_SEND_DEADLINE_MS)

    async def pump_frames() -> None:
        queue = getattr(stream, "queue", None)
        if queue is None:
            return
        while not grant.revoked:
            frame = await queue.get()
            if frame is None:
                # F23: the ControlStream was closed server-side (agent session
                # replaced/closed). ``send_bytes(None)`` used to raise an
                # unretrieved TypeError and leave the viewer silently black.
                await stop_grant(websocket, grant, code=CLOSE_NO_CHANNEL, reason="control channel closed")
                return
            async with grant.send_lock:
                if grant.viewer is not websocket:
                    return
                await websocket.send_bytes(frame)

    async def pump_input() -> None:
        while True:
            message = await websocket.receive()
            if message.get("type") == "websocket.disconnect":
                return
            # A5: the grant is re-checked for every single input event.
            live = SESSIONS.get(grant.token, device_id=device.id)
            if live is None or live.expires_at_ms <= now_ms():
                await stop_grant(websocket, grant, code=CLOSE_TTL, reason="grant expired")
                return
            # F23: a replaced viewer (second tab on the same token) and a
            # degraded carrier must not keep injecting into the dark —
            # capability was only verified at grant time before.
            if grant.viewer is not websocket:
                return
            current_session = websocket.app.state.links.get(agent_device_id)
            if current_session is not agent_session or getattr(current_session, "carrier", "") != "ws":
                await stop_grant(websocket, grant, code=CLOSE_NO_CHANNEL, reason="realtime channel lost")
                return
            text = message.get("text")
            if text:
                try:
                    parsed = json.loads(text)
                except ValueError:
                    continue
                kind = parsed.get("type")
                if kind == "input" and isinstance(parsed.get("ev"), dict):
                    # 输入事件是易失信号：走直发通道，绝不进可靠 outbox。
                    # 之前每次鼠标移动都占一条 at-least-once 信封，30 Hz 下几秒
                    # 就把该设备的 256 条队列灌满，之后文件/命令全部在入队时
                    # 报“下行队列已满，请稍后重试”（2026-10-27 生产反馈）。
                    await send_input({"session": grant.token, "action": "input", "ev": parsed["ev"]})
                elif kind == "ping":
                    async with grant.send_lock:
                        await websocket.send_json({"type": "pong", "server_time_ms": now_ms()})
                elif kind == "keyframe":
                    # 0.3.43：增量链断裂（丢帧/解码失败）→ 受控端下一帧发整帧。
                    if grant.video:
                        await send_input({"session": grant.token, "action": "keyframe"})
            elif message.get("bytes"):
                # Old browsers forwarded raw binary control frames; the legacy
                # bridge must pass them through unchanged, the v3 session carries
                # them as a base64 control envelope.
                forward_binary = getattr(agent_session, "forward_binary", None)
                if callable(forward_binary):
                    await forward_binary(message["bytes"])
                else:
                    await send_input(
                        {
                            "session": grant.token,
                            "action": "input",
                            "data_b64": base64.b64encode(message["bytes"]).decode("ascii"),
                        }
                    )

    timer = asyncio.create_task(_expire_after(websocket, grant), name=f"control-ttl-{grant.token}")
    grant.tasks.add(timer)
    frames_task = asyncio.create_task(pump_frames(), name=f"control-frames-{grant.token}")
    grant.tasks.add(frames_task)
    try:
        await pump_input()
    except WebSocketDisconnect as exc:
        # Normal browser disconnect: still leave a debug trace for A22.
        log.debug("control viewer disconnected token_hint=%s code=%s: %s", grant.token[:8], exc.code, exc)
    except AppError as exc:
        log.info("control closed: %s", exc.message)
    finally:
        for task in (frames_task, timer):
            task.cancel()
        close_control = getattr(agent_session, "close_control", None)
        if callable(close_control):
            close_control(grant.token)
        else:
            log.warning("session has no close_control(); legacy stream may leak token_hint=%s", grant.token[:8])
        grant.viewer = None
        if not grant.revoked:
            await _send_to_agent(runtime_links, grant, {"session": grant.token, "action": "stop"})
        grant.revoked = True
        SESSIONS.remove(grant.token)
        try:
            async with websocket.app.state.db.sessionmaker() as audit_session:
                await audit.record(
                    audit_session,
                    action=audit.ACTION_CONTROL_VIEW,
                    device=device,
                    ip=(websocket.client.host if websocket.client else ""),
                    detail={
                        "stage": "view_ended",
                        "token_hint": grant.token[:8],
                        "view_s": max(0, (now_ms() - view_started_ms) // 1000),
                    },
                )
        except Exception:  # noqa: BLE001
            log.warning("control view_ended audit failed")
        with contextlib.suppress(Exception):
            await websocket.close(code=CLOSE_REVOKED, reason="control closed")


__all__ = [
    "CLOSE_AGENT_ENDED",
    "CLOSE_NO_CHANNEL",
    "CLOSE_REVOKED",
    "ControlSessions",
    "Grant",
    "SESSIONS",
    "router",
    "stop_grant",
]