"""AgentSession — the frozen per-device link surface (C1/C3/C5).

One session exists per device regardless of carrier. It owns the downlink
outbox, the scoped command waiting, the uplink envelope handling and the control
frame fan-out. Console and legacy code talk to this object only.
"""

from __future__ import annotations

import asyncio
import base64
import logging
import time
from collections import OrderedDict, deque
from collections.abc import Mapping
from typing import Any, Awaitable, Callable, Protocol, runtime_checkable

from ..core.clock import Clock, SYSTEM_CLOCK, client_timeout_s, server_deadline_ms
from ..core.config import Settings, resolve_version
from ..core.errors import AppError
from ..core.log import log_event, redact
from .agent_state import DeviceReporter
from .control_merge import is_obsf, merge_queue_frame
from .envelope import (
    PROTOCOL_VERSION,
    Envelope,
    Result,
    new_envelope,
)
from .journal import UNINSTALL_FAILED, CommandJournal
from .outbox import Outbox

log = logging.getLogger(__name__)

#: Bound queue between the agent's control frames and the browser viewer.
# 0.3.45 热修：**绝不抽掉队列中间的增量链环**——增量帧环环相扣（seq+1 的 base
# 依赖前一帧 seq），此前“满了就丢最旧帧”会把整帧基底 seq=1 挤掉、留下 seq=2，
# 浏览器接到 base 不匹配的帧只能全丢并等关键帧（操作后固定卡 1.5~2s 的真相！）。
# 现在队列满时把新补丁**合并进队尾尚未发出的帧**（保持队尾原 base 不变），
# 只有队尾已经是 FULL 基底接不上时才丢弃链首重置基底（触发一次关键帧恢复）。
CONTROL_QUEUE_MAX = 4

CloseHook = Callable[[int, str], Awaitable[None]]
#: ``envelope -> written?`` — the WS carrier's immediate writer. Transient
#: envelopes use it to skip the reliable outbox entirely.
DirectSender = Callable[[Envelope], Awaitable[bool]]
#: ``(device_id, agent_version) -> offer dict | None`` — injected by the assembly
#: so link never imports console (A4). The provider owns the package table read.
UpdateOfferProvider = Callable[[int, str], Awaitable[dict[str, Any] | None]]
#: ``(kind, device_id, uid, body) -> None`` — uplink events the link cannot
#: persist itself (uninstall ack, agent events); the assembly routes them to
#: audit + console state. Failures are logged, never fatal to the link.
AgentEventSink = Callable[[str, int, str, dict[str, Any]], Awaitable[None]]

#: How often a session may ask the update-offer provider (heartbeat is 5-300s;
#: one small SELECT per minute per device is plenty for update propagation).
OFFER_RECHECK_MS = 60_000


@runtime_checkable
class SessionProtocol(Protocol):
    """The minimal frozen session interface (C1).

    ``registry`` and both carriers may rely **only** on this surface. There is
    exactly one implementation family: :class:`AgentSession`. Legacy 0.2.x
    carriers must subclass it and translate their wire shapes, never register a
    second duck-typed state machine (that is what caused the mixed-registry bug).
    """

    device_id: int
    uid: str
    carrier: str
    protocol: int
    last_seen_ms: int
    agent_config: dict[str, Any]
    clock: Clock
    closed: bool

    def touch(self) -> None: ...

    def note_carrier(self, carrier: str, protocol: int | None = None) -> None: ...

    async def send(self, kind: str, body: dict[str, Any], *, deadline_ms: int) -> str: ...

    async def request(
        self,
        kind: str,
        body: dict[str, Any],
        *,
        timeout_s: float | None = None,
        deadline_ms: int | None = None,
    ) -> Result: ...

    async def replay_pending(self, limit: int = 50) -> int: ...

    async def close(self, *, code: int = 1000, reason: str = "") -> None: ...

    def open_control(self, token: str) -> ControlStream: ...

    def push_control_frame(self, token: str, payload: bytes) -> bool: ...


class ControlStream:
    """One browser viewer's frame queue for a control session token."""

    def __init__(self, token: str) -> None:
        self.token = token
        self.queue: asyncio.Queue[bytes | None] = asyncio.Queue(maxsize=CONTROL_QUEUE_MAX)
        self.closed = False

    def push(self, payload: bytes) -> bool:
        """队列满时合并补丁而非抽断增量链（0.3.45 热修）。

        - 新帧是 FULL（自含整帧基底）：保留现有队列（不破坏其前的链），直接把
          新 FULL 作为队列最后一项——如果因此挤掉最旧帧，由于 FULL 自带完整
          画面，排在 FULL **前面**的旧 delta 会被浏览器忽略，排在它后面没有帧。
        - 新帧是 delta 且能按 ``base == 队尾.seq`` 合并进队尾：原地替换队尾
          为合并结果（队列长度不变，链条完全不断）。
        - 合并不了（例如队尾序号比新帧还新）：丢弃队首旧帧腾位，浏览器端
          base 对不上会按既有逻辑请求一次关键帧自愈，绝不静默花屏。
        """

        if self.closed:
            return False
        # 先尝试并入队尾（队尾是控制流里最后一个未被取走的帧）。
        items: list[bytes | None] = []
        while not self.queue.empty():
            try:
                items.append(self.queue.get_nowait())
            except asyncio.QueueEmpty:
                break
        try:
            merged_into_tail = False
            if items and items[-1] is not None:
                merged = merge_queue_frame(items[-1], payload)  # type: ignore[arg-type]
                if merged is not None:
                    items[-1] = merged
                    merged_into_tail = True
            if not merged_into_tail:
                # 新帧自带完整基底（FULL）时，可以直接清掉还没发的旧帧，避免
                # 浏览器白白画一堆马上就要被整帧覆盖的旧补丁（省浏览器解码时间）。
                if is_obsf(payload) and (payload[5] & 0x01):
                    items = [payload]
                else:
                    items.append(payload)
            while len(items) > CONTROL_QUEUE_MAX:
                items.pop(0)
            for item in items:
                try:
                    self.queue.put_nowait(item)
                except asyncio.QueueFull:
                    return False
            return True
        except Exception as exc:  # noqa: BLE001 - 任何合并异常都不破坏队列可用性
            log_event(
                log,
                logging.DEBUG,
                "control.queue_merge_fallback",
                token=self.token,
                error=str(exc),
            )
            try:
                for item in items[:CONTROL_QUEUE_MAX]:
                    self.queue.put_nowait(item)
            except asyncio.QueueFull:
                log.debug("control queue still full after merge fallback token=%s", self.token)
            return False

    def close(self) -> None:
        self.closed = True
        while self.queue.full():
            try:
                self.queue.get_nowait()
            except asyncio.QueueEmpty:
                break
        try:
            self.queue.put_nowait(None)
        except asyncio.QueueFull:
            # Observable no-op: the viewer is already gone and will stop on close.
            log_event(log, logging.DEBUG, "control.stream_close_full", token=self.token)


class AgentSession:
    """The single live view of a device, independent of its carrier."""

    def __init__(
        self,
        *,
        device_id: int,
        uid: str,
        journal: CommandJournal,
        settings: Settings,
        clock: Clock | None = None,
        carrier: str = "http",
        protocol: int = PROTOCOL_VERSION,
        agent_config: Mapping[str, Any] | None = None,
        device_reporter: DeviceReporter | None = None,
        update_offer_provider: UpdateOfferProvider | None = None,
        event_sink: AgentEventSink | None = None,
        credential_current: bool = True,
    ) -> None:
        self.device_id = int(device_id)
        self.uid = str(uid)
        self.carrier = carrier
        self.protocol = int(protocol)
        self.journal = journal
        self.settings = settings
        self.clock = clock or SYSTEM_CLOCK
        #: Agent-safe settings projection computed outside link (A4): the carrier
        #: injects ``agent_view(SettingsStore.effective(...))`` so link never
        #: imports console and there is only one whitelist implementation.
        self.agent_config: dict[str, Any] = dict(agent_config or {})
        #: One DB write path for hello/heartbeat (agent_version/boot_id/protocol/
        #: last_seen_ms); carriers inject it, session never talks to the DB itself.
        self.device_reporter = device_reporter
        #: v3 update loop (F1): the provider turns agent_version into an offer.
        self._update_offer_provider = update_offer_provider
        self._relay_offer_provider: Any | None = None
        self._event_sink = event_sink
        #: False when the carrier authenticated with a superseded token (rotation
        #: grace). Lifecycle-advancing uplinks (uninstall_ack) must not settle or
        #: re-uninstall an active device on stale credentials.
        self.credential_current = bool(credential_current)
        self._last_offer_check_ms = 0
        self.last_seen_ms = self.clock.now_ms()
        self.connected_at_ms = self.last_seen_ms
        self.agent_version = ""
        self.boot_id = ""
        self.last_uplink_id = ""
        self.outbox = Outbox(maxsize=settings.outbox_max_messages)
        #: HTTP 载体已投递的下行 id（FIFO，封顶 512）：watermark ack 只能确认
        #: 真正投递过的消息。旧实现直接 ``ack_up_to(last_ack_id)``——载体切换或
        #: 响应包丢失后，队列里更早但从未到达 agent 的消息会被水位一起弹出，
        #: 下行命令静默丢失（只能等 journal 过期兜底）。
        self.http_delivered: deque[str] = deque(maxlen=512)
        self.closed = False

        self._send_lock = asyncio.Lock()
        self._close_hook: CloseHook | None = None
        #: Installed by the WS carrier only. Live-control input uses it instead
        #: of the outbox: at 30 Hz the bounded at-least-once queue filled with
        #: envelopes nobody acks, and every later command (files/drives) failed
        #: at enqueue with "下行队列已满" (reported 2026-10-27).
        self._direct_sender: DirectSender | None = None
        self._control_streams: dict[str, ControlStream] = {}
        # 0.3.43：在途帧泄漏治理（每会话一个上限，避免旧租约卡死单槽发送器）。
        # 无观看者时收到的帧会触发一次 control stop 回执；限频避免刷屏。
        self._control_stop_requests: dict[str, float] = {}
        self._control_drop_log: dict[str, float] = {}
        self._seen: OrderedDict[str, int] = OrderedDict()
        self._stats: dict[str, int] = {
            "uplink": 0,
            "duplicate": 0,
            "unknown": 0,
            "control_frames": 0,
            "control_dropped": 0,
        }

    # -- state -------------------------------------------------------------
    def touch(self) -> None:
        self.last_seen_ms = self.clock.now_ms()

    def note_carrier(self, carrier: str, protocol: int | None = None) -> None:
        """Record the carrier; WS wins over HTTP when both are alive."""

        if carrier == "ws" or self.carrier != "ws":
            self.carrier = carrier
        if protocol is not None:
            self.protocol = int(protocol)

    def set_close_hook(self, hook: CloseHook | None) -> None:
        self._close_hook = hook

    def set_direct_sender(self, sender: DirectSender | None) -> None:
        """Install/clear the carrier's immediate (unacked) writer."""

        self._direct_sender = sender

    async def send_transient(self, kind: str, body: dict[str, Any]) -> bool:
        """Best-effort downlink that never occupies the reliable outbox.

        Only live-control input uses this. Those events are superseded by the
        next pointer move, so losing one is harmless; keeping them in the
        at-least-once outbox is not — they stay queued until an ack, and a
        30 Hz stream saturates the bounded queue within seconds, after which
        *every* command for that device fails at enqueue.
        """

        if self.closed:
            return False
        sender = self._direct_sender
        if sender is None:
            log_event(
                log,
                logging.WARNING,
                "session.transient_no_carrier",
                device_id=self.device_id,
                kind=kind,
            )
            return False
        envelope = new_envelope(kind, dict(body or {}), clock=self.clock)
        try:
            ok = bool(await sender(envelope))
        except Exception as exc:  # noqa: BLE001 - one dropped event must not end the viewer
            log_event(
                log,
                logging.DEBUG,
                "session.transient_failed",
                device_id=self.device_id,
                kind=kind,
                error=str(exc),
            )
            return False
        if not ok:
            log_event(
                log,
                logging.DEBUG,
                "session.transient_failed",
                device_id=self.device_id,
                kind=kind,
            )
        return ok

    def stats(self) -> dict[str, int]:
        return dict(self._stats)

    # -- downlink ----------------------------------------------------------
    async def send(self, kind: str, body: dict[str, Any], *, deadline_ms: int) -> str:
        """Queue a downlink envelope and return its message id.

        ``deadline_ms`` is embedded for ``command`` envelopes (the agent needs it
        to enforce the budget); other envelope types carry their own body.
        """

        if self.closed:
            raise AppError.gone("链路已关闭，无法下发")
        payload = dict(body or {})
        if kind == "command":
            payload.setdefault("deadline_ms", int(deadline_ms))
        # Command envelopes reuse the command id as message id so an ack and a
        # result always refer to the same identifier on every carrier.
        msg_id = None
        if kind == "command" and isinstance(payload.get("command_id"), str):
            msg_id = payload["command_id"]
        envelope = new_envelope(kind, payload, msg_id=msg_id, clock=self.clock)
        self.outbox.put(envelope)
        log_event(
            log,
            logging.DEBUG,
            "session.sent",
            device_id=self.device_id,
            kind=kind,
            msg_id=envelope.id,
        )
        return envelope.id

    async def replay_pending(self, limit: int = 50) -> int:
        """Re-enqueue commands that were created while the device was offline.

        Called by both carriers when a session (re)appears. The command id is
        stable, so a command delivered twice is deduped by the agent (C3).
        """

        if self.closed:
            return 0
        records = await self.journal.replay_for_device(self.device_id, limit=limit)
        existing = {envelope.id for envelope in self.outbox.pending()}
        queued = 0
        for record in records:
            if record.id in existing:
                continue
            envelope = new_envelope(
                "command",
                record.to_envelope_body(deadline_ms=record.deadline_ms),
                msg_id=record.id,
                clock=self.clock,
            )
            self.outbox.put(envelope)
            queued += 1
        if queued:
            log_event(log, logging.INFO, "session.replayed", device_id=self.device_id, count=queued)
        return queued

    async def request(
        self,
        kind: str,
        body: dict[str, Any],
        *,
        timeout_s: float | None = None,
        deadline_ms: int | None = None,
    ) -> Result:
        """Create a command, send it and wait for the correlated result.

        The waiter lives in an ``async with`` scope, so timeout, cancellation or
        an exception all remove it (A9). Timeout is a normal ``Result``, not an
        exception.

        ``deadline_ms``（0.3.52 追加）供大文件分片读取显式放大单片预算（默认仍取
        ``server_deadline_ms`` 的 25s 上限）。此前调用方即使传了更大的 ``timeout_s``，
        下发给 agent 的 ``deadline_ms`` 仍是 25s，agent 执行前检查超预算会直接回 TIMEOUT。
        """

        default_budget = server_deadline_ms(kind, self.settings)
        budget = max(1_000, int(deadline_ms)) if deadline_ms is not None else default_budget
        wait_for = (
            float(timeout_s)
            if timeout_s is not None
            else (budget / 1000.0 + 2.0 if deadline_ms is not None else client_timeout_s(kind, self.settings))
        )
        record = await self.journal.create(
            self.device_id,
            kind,
            body,
            actor="console",
            timeout_ms=budget,
        )
        started = self.clock.now_ms()
        async with self.journal.expect(record.id) as slot:
            try:
                await self.send(
                    "command",
                    record.to_envelope_body(deadline_ms=budget),
                    deadline_ms=budget,
                )
            except AppError as exc:
                await self.journal.settle_status(
                    record.id,
                    "cancelled",
                    device_id=self.device_id,
                    error=exc.message,
                    error_code=exc.code.value,
                )
                return Result.failed(
                    command_id=record.id,
                    error=exc.message,
                    error_code=exc.code.value,
                    retryable=exc.retryable,
                    deadline_ms=budget,
                    server_time_ms=self.clock.now_ms(),
                    latency_ms=max(0, self.clock.now_ms() - started),
                )
            settled = await slot.wait(wait_for)

        if settled is not None:
            return settled

        # Budget exhausted: mark the command and stop redelivering it. If a result
        # slipped in between the wait timeout and this update, report that result
        # instead of losing it.
        settled = await self.journal.mark_timeout(record.id, device_id=self.device_id)
        self.outbox.ack(record.id)
        if settled is not None and settled.status in {"ok", "error"}:
            return Result(
                ok=settled.status == "ok",
                status=settled.status,
                result=settled.result,
                error=settled.error,
                error_code=settled.error_code,
                retryable=False,
                command_id=record.id,
                deadline_ms=settled.deadline_ms,
                server_time_ms=self.clock.now_ms(),
                latency_ms=max(0, self.clock.now_ms() - started),
            )
        log_event(
            log,
            logging.WARNING,
            "session.request_timeout",
            device_id=self.device_id,
            command_id=record.id,
            kind=kind,
            timeout_s=wait_for,
        )
        return Result.timed_out(
            command_id=record.id,
            error=f"受控端在 {wait_for:.0f} 秒内没有响应",
            deadline_ms=budget,
            server_time_ms=self.clock.now_ms(),
            latency_ms=max(0, self.clock.now_ms() - started),
        )

    # -- uplink ------------------------------------------------------------
    def accept_message(self, message_id: str) -> bool:
        """Uplink idempotency: ``False`` when the id was already seen (5 min LRU)."""

        now = self.clock.now_ms()
        ttl = self.settings.seen_cache_ttl_s * 1000
        while self._seen:
            oldest_at = next(iter(self._seen.values()))
            if len(self._seen) <= self.settings.seen_cache_max and now - oldest_at <= ttl:
                break
            self._seen.popitem(last=False)
        if message_id in self._seen:
            self._stats["duplicate"] += 1
            return False
        self._seen[message_id] = now
        while len(self._seen) > self.settings.seen_cache_max:
            self._seen.popitem(last=False)
        return True

    async def handle_uplink(self, envelope: Envelope) -> list[Envelope]:
        """Process one uplink envelope; returns immediate downlink replies."""

        self.touch()
        self._stats["uplink"] += 1
        self.last_uplink_id = envelope.id
        kind = envelope.t
        #: Any carrier that cannot piggyback the downlink cursor on a batch
        #: response (WS) reports it on every uplink envelope instead. Without
        #: this a long-lived WS link never acked a single non-command downlink,
        #: so `control` envelopes piled up until the outbox was full.
        self._ack_from_body(envelope.body)

        if kind == "hello":
            self._apply_agent_info(envelope.body)
            self.protocol = envelope.v
            await self._persist_device_report(envelope.body, envelope.v)
            return [await self._welcome()]

        if kind == "heartbeat":
            self._apply_agent_info(envelope.body)
            await self._persist_device_report(envelope.body, envelope.v)
            # F1: the only automatic update loop for v3 devices. The agent picks
            # the offer up from the reply batch on either carrier.
            offer = await self._maybe_update_offer()
            replies: list[Envelope] = [offer] if offer is not None else []
            relay_offer = await self._maybe_relay_offer()
            if relay_offer is not None:
                replies.append(relay_offer)
            return replies

        if kind == "result":
            await self._handle_result(envelope.body)
            return []

        if kind == "event":
            await self._handle_agent_event(envelope.body)
            return []

        if kind == "control_frame":
            self._handle_control_envelope(envelope.body)
            return []

        if kind == "uninstall_ack":
            log_event(log, logging.INFO, "session.uninstall_ack", device_id=self.device_id)
            # F2: persist uninstalled_at_ms + audit + revoke grants via the
            # injected sink (same facts the removed legacy endpoint wrote).
            body = dict(envelope.body or {})
            # Internal marker (overwritten here, never trusted from the agent):
            # confirms the token that authenticated this session is current.
            body["__credential_current"] = self.credential_current
            await self._emit("uninstall_ack", body)
            return []

        if kind == "pong":
            return []

        self._stats["unknown"] += 1
        log_event(log, logging.WARNING, "session.unknown_uplink", device_id=self.device_id, kind=kind)
        return []

    async def on_binary(self, header: dict[str, Any], payload: bytes) -> None:
        """WS binary frames (v3 control frames)."""

        if header.get("t") != "ctrl":
            self._stats["unknown"] += 1
            log_event(log, logging.WARNING, "session.unknown_binary", device_id=self.device_id, header=redact(header))
            return
        token = header.get("session")
        if not isinstance(token, str) or not token:
            log_event(log, logging.WARNING, "control.frame_without_session", device_id=self.device_id)
            return
        self._stats["control_frames"] += 1
        if not self.push_control_frame(token, payload):
            # 0.3.43：观看端已结束/stop 丢失时，旧控制租约还会继续发帧（直到
            # 受控端本地 TTL 最长 600s），占满上行并挤死 WS keepalive。这里
            # 无观看者的帧直接回一条 control stop，让受控端尽快停流。
            await self._request_control_stop(token)

    async def _request_control_stop(self, token: str) -> None:
        """对没有观看者的控制会话回 stop（同一 token 5s 内只发一次）。"""

        now = time.monotonic()
        if now - self._control_stop_requests.get(token, 0.0) < 5.0:
            return
        self._control_stop_requests[token] = now
        if len(self._control_stop_requests) > 128:
            cutoff = now - 30.0
            for key in [k for k, at in self._control_stop_requests.items() if at < cutoff]:
                self._control_stop_requests.pop(key, None)
        if self.closed:
            return
        try:
            await self.send("control", {"session": token, "action": "stop"}, deadline_ms=5_000)
        except Exception as exc:  # noqa: BLE001 - 清理失败由受控端 TTL 兜底
            log_event(
                log,
                logging.DEBUG,
                "control.stop_request_failed",
                device_id=self.device_id,
                token=token,
                error=str(exc),
            )

    # -- control streams ---------------------------------------------------
    def open_control(self, token: str) -> ControlStream:
        if not token:
            raise AppError.bad_request("缺少控制会话令牌")
        previous = self._control_streams.pop(token, None)
        if previous is not None:
            previous.close()
            log_event(log, logging.WARNING, "control.stream_replaced", token=token)
        stream = ControlStream(token)
        self._control_streams[token] = stream
        log_event(log, logging.INFO, "control.stream_opened", device_id=self.device_id, token=token)
        return stream

    def close_control(self, token: str) -> ControlStream | None:
        stream = self._control_streams.pop(token, None)
        if stream is not None:
            stream.close()
            log_event(log, logging.INFO, "control.stream_closed", device_id=self.device_id, token=token)
        return stream

    def push_control_frame(self, token: str, payload: bytes) -> bool:
        stream = self._control_streams.get(token)
        if stream is None or stream.closed:
            self._stats["control_dropped"] += 1
            now = time.monotonic()
            if now - self._control_drop_log.get(token, 0.0) >= 5.0:
                self._control_drop_log[token] = now
                if len(self._control_drop_log) > 128:
                    cutoff = now - 30.0
                    for key in [k for k, at in self._control_drop_log.items() if at < cutoff]:
                        self._control_drop_log.pop(key, None)
                log_event(
                    log,
                    logging.WARNING,
                    "control.frame_dropped",
                    device_id=self.device_id,
                    token=token,
                    reason="no active viewer",
                )
            return False
        return stream.push(payload)

    # -- lifecycle ---------------------------------------------------------
    async def close(self, *, code: int = 1000, reason: str = "") -> None:
        if self.closed:
            return
        self.closed = True
        self.outbox.close()
        for token in list(self._control_streams):
            self.close_control(token)
        hook = self._close_hook
        if hook is not None:
            try:
                await hook(code, reason)
            except Exception as exc:  # noqa: BLE001 - closing must not raise to callers
                log_event(log, logging.WARNING, "session.close_hook_failed", device_id=self.device_id, error=str(exc))
        log_event(log, logging.INFO, "session.closed", device_id=self.device_id, code=code, reason=reason)

    # -- internals ---------------------------------------------------------
    async def _emit(self, kind: str, body: dict[str, Any]) -> None:
        """Forward an uplink event to the assembly-provided sink (fail-open)."""

        sink = self._event_sink
        if sink is None:
            return
        try:
            await sink(kind, self.device_id, self.uid, dict(body or {}))
        except Exception as exc:  # noqa: BLE001 - a sink failure must not drop the link
            log_event(
                log,
                logging.WARNING,
                "session.event_sink_failed",
                device_id=self.device_id,
                kind=kind,
                error=str(exc),
            )

    async def _maybe_relay_offer(self) -> Envelope | None:
        """Best-effort ``relay_offer`` piggybacked on heartbeat replies.

        Replies bypass the reliable outbox (both WS and HTTP poll deliver
        ``handle_uplink`` results immediately), so the payload must be idempotent
        — the agent compares (version, sha256, config digest) before downloading.
        """
        provider = getattr(self, "_relay_offer_provider", None)
        if provider is None or self.closed:
            return None
        try:
            offer = await provider(self.device_id)
        except Exception as exc:  # noqa: BLE001 - relay sidecar must never break link
            log.debug("relay offer provider failed for device %s: %s", self.device_id, exc)
            return None
        if not offer:
            return None
        return new_envelope("relay_offer", dict(offer), clock=self.clock)

    async def _maybe_update_offer(self) -> Envelope | None:
        """Build an ``update_offer`` envelope when a newer package exists (F1).

        Gated by the device's effective ``auto_update`` setting (C9: the setting
        must have a real consumer) and throttled to one provider call per minute.
        Any provider failure degrades to "no offer" without touching the link.
        """

        provider = self._update_offer_provider
        if provider is None or self.closed:
            return None
        if not self.agent_config.get("auto_update", True):
            return None
        now = self.clock.now_ms()
        if now - self._last_offer_check_ms < OFFER_RECHECK_MS:
            return None
        self._last_offer_check_ms = now
        try:
            offer = await provider(self.device_id, self.agent_version)
        except Exception as exc:  # noqa: BLE001 - offer is best-effort
            log_event(
                log,
                logging.WARNING,
                "session.update_offer_failed",
                device_id=self.device_id,
                error=str(exc),
            )
            return None
        if not offer:
            return None
        log_event(
            log,
            logging.INFO,
            "session.update_offered",
            device_id=self.device_id,
            version=str(offer.get("version") or ""),
        )
        return new_envelope("update_offer", dict(offer), clock=self.clock)

    async def _welcome(self) -> Envelope:
        payload: dict[str, Any] = {
            "server_version": resolve_version(),
            "heartbeat_interval_s": self.settings.heartbeat_interval_s,
            "server_time_ms": self.clock.now_ms(),
            # Agent-safe projection built by the carrier via
            # core.settings_spec.agent_view (same function as console DTO).
            "config": dict(self.agent_config),
        }
        # Reset the throttle so a fresh connection always checks for an offer —
        # this is what pushes a fleet onto a newly uploaded package.
        self._last_offer_check_ms = 0
        offer = await self._maybe_update_offer()
        if offer is not None:
            payload["update_offer"] = offer.body
        return new_envelope("welcome", payload, clock=self.clock)

    def _apply_agent_info(self, body: dict[str, Any]) -> None:
        version = body.get("agent_version")
        if isinstance(version, str) and version:
            self.agent_version = version[:32]
        boot_id = body.get("boot_id")
        if isinstance(boot_id, str):
            self.boot_id = boot_id[:64]

    async def _persist_device_report(self, body: dict[str, Any], protocol: int) -> None:
        """Persist the report through the injected writer (single DB fact)."""

        if self.device_reporter is None:
            return
        try:
            await self.device_reporter(self.device_id, dict(body), int(protocol))
        except Exception as exc:  # noqa: BLE001 - a DB hiccup must not drop the link
            log_event(
                log,
                logging.ERROR,
                "session.device_report_failed",
                device_id=self.device_id,
                error=str(exc),
            )

    def _ack_from_body(self, body: dict[str, Any]) -> None:
        """Advance the **downlink** cursor (the agent's ``last_ack_id``)."""

        last_ack = body.get("last_ack_id")
        if isinstance(last_ack, str) and last_ack:
            self.outbox.ack_up_to(last_ack)

    def ack_envelope(self) -> Envelope | None:
        """Explicit carrier-level ack: ``ack_id`` = last processed **uplink** id."""

        if not self.last_uplink_id:
            return None
        return new_envelope(
            "pong",
            {"ack_id": self.last_uplink_id, "server_time_ms": self.clock.now_ms()},
            clock=self.clock,
        )

    def ack_http_delivery(self, message_id: str) -> int:
        """HTTP watermark ack，但只确认**本会话真正投递过**的消息。

        从投递记录（FIFO）里逐个弹出并 ``outbox.ack``，直到命中 ``message_id``；
        记录里没有它（服务器重启过 / 该 id 从未投递）就一个都不确认——多投一次
        会被 agent 按信封 id 去重，是安全的；少投才是事故。
        """

        if not message_id:
            return 0
        if message_id not in self.http_delivered:
            return 0
        removed = 0
        while self.http_delivered:
            delivered_id = self.http_delivered.popleft()
            hit = delivered_id == message_id
            if self.outbox.ack(delivered_id):
                removed += 1
            if hit:
                return removed
        return removed

    async def _handle_result(self, body: dict[str, Any]) -> None:
        command_id = body.get("command_id") or body.get("id")
        if not isinstance(command_id, str) or not command_id:
            log_event(log, logging.WARNING, "session.result_without_id", device_id=self.device_id)
            return
        ok = bool(body.get("ok"))
        raw_result = body.get("result")
        if raw_result is not None and not isinstance(raw_result, dict):
            log_event(
                log,
                logging.WARNING,
                "session.result_not_object",
                device_id=self.device_id,
                command_id=command_id,
            )
        result = raw_result if isinstance(raw_result, dict) else None
        # P2: an uninstall handler answers "{started: true}" as soon as it has
        # spawned the helper — that is "accepted", not "done". The row goes to
        # ``running`` and only a persisted ACK may settle it ``ok``; otherwise the
        # console reported success while the purge could still fail.
        #
        # S2：这条分支同时也是卸载回执的**唯一**出口。``settle_started`` 返回
        # ``handled`` 表示回执已被"受理"语义吸收（含重连重放：``changed=False``，
        # 状态保持 running），此时必须 return，绝不能继续往下走普通结算——否则
        # 一次断线重放就能让没有 ACK 的卸载变成 ok。
        if ok and isinstance(result, dict) and result.get("started"):
            ack_timeout_ms = int(getattr(self.settings, "uninstall_ack_timeout_s", 600) or 600) * 1000
            outcome = await self.journal.settle_started(
                command_id, device_id=self.device_id, ack_timeout_ms=ack_timeout_ms
            )
            if outcome.handled:
                self.outbox.ack(command_id)
                await self._emit(
                    "command_updated",
                    {"command_id": command_id, "ok": True, "status": outcome.status},
                )
                return
        error = str(body.get("error") or "") or None
        raw_code = body.get("error_code")
        error_code = str(raw_code) if raw_code else (None if ok else "INTERNAL")
        elapsed_ms = body.get("elapsed_ms")
        if isinstance(elapsed_ms, int) and elapsed_ms >= 0:
            self._stats["last_elapsed_ms"] = elapsed_ms
        # S1：结算目标绑定本会话认证到的设备行 id；别的设备 id 在这条 journal
        # 上不可见（不存在的 id 不会被写入一行）。
        settled_record = await self.journal.settle_result(
            command_id,
            device_id=self.device_id,
            ok=ok,
            result=result,
            error=error,
            error_code=error_code,
        )
        if settled_record is None:
            # 不属于这台设备（或历史行）：不 ack、不发状态变更，留待审计/排查。
            log_event(
                log,
                logging.WARNING,
                "session.result_foreign_device",
                device_id=self.device_id,
                command_id=command_id,
            )
            return
        # A result proves delivery; stop redelivering that command. A late
        # duplicate result is idempotent in the journal (first result wins).
        self.outbox.ack(command_id)
        # F4: command status changed — tell the console hub (best-effort).
        # 以落库后的真实状态为准：卸载命令的普通 ok 回执被 journal 拒绝后仍是
        # running，这里再报 "ok" 就等于把 P2 的假成功从事件通道补回去了。
        await self._emit(
            "command_updated",
            {"command_id": command_id, "ok": settled_record.status == "ok", "status": settled_record.status},
        )

    async def _handle_agent_event(self, body: dict[str, Any]) -> None:
        """Log an uplink event, and settle the command an explicit failure names.

        P2 真机复测（2026-10-30）：``uninstall_failed`` 以前只写日志。设备已经明确
        报告"卸载 helper 在确认前退出"，命令行却停在 ``running``，控制台一直显示
        "正在执行远程卸载"，直到 ``uninstall_ack_timeout_s``（默认 600s）才变成
        "未确认"。失败事件同样是**这台已认证设备**给出的证据，所以它可以把自己
        名下未完成的卸载结算成 ``error``；成功仍然只能由落盘 ACK 结算（S2 不放宽）。
        """

        name = str(body.get("event") or "agent_event")
        log_event(
            log,
            logging.INFO,
            "session.agent_event",
            device_id=self.device_id,
            payload=redact({name: body}),
        )
        if name == "uninstall_failed":
            await self._settle_reported_uninstall_failure(body)
        await self._emit("agent_event", body)

    async def _settle_reported_uninstall_failure(self, body: dict[str, Any]) -> None:
        """``uninstall_failed`` → the device's own open uninstall becomes ``error``."""

        open_command = await self.journal.open_uninstall(self.device_id)
        if open_command is None:
            # 没有待确认的卸载：可能是重复上报，或者设备根本没收到这条命令。
            log_event(log, logging.INFO, "session.uninstall_failed_without_command", device_id=self.device_id)
            return
        data = body.get("data")
        payload = data if isinstance(data, dict) else {}
        reason = str(payload.get("reason") or "").strip() or "受控端报告卸载失败"
        # S1：结算目标按本会话认证到的 device_id 匹配；别的设备的命令在这里不可见。
        settled = await self.journal.settle_result(
            open_command.id,
            device_id=self.device_id,
            ok=False,
            error=reason[:500],
            error_code=UNINSTALL_FAILED,
        )
        if settled is None:
            return
        self.outbox.ack(settled.id)
        log_event(
            log,
            logging.WARNING,
            "session.uninstall_failed",
            device_id=self.device_id,
            command_id=settled.id,
            reason=reason[:200],
        )
        await self._emit(
            "command_updated",
            {"command_id": settled.id, "ok": False, "status": settled.status, "error_code": UNINSTALL_FAILED},
        )

    def _handle_control_envelope(self, body: dict[str, Any]) -> None:
        token = body.get("session")
        data = body.get("data_b64")
        if not isinstance(token, str) or not token:
            log_event(log, logging.WARNING, "control.envelope_without_session", device_id=self.device_id)
            return
        if not isinstance(data, str) or not data:
            log_event(log, logging.WARNING, "control.envelope_without_data", device_id=self.device_id)
            return
        try:
            payload = base64.b64decode(data, validate=True)
        except (ValueError, TypeError) as exc:
            log_event(log, logging.WARNING, "control.envelope_bad_base64", device_id=self.device_id, error=str(exc))
            return
        self._stats["control_frames"] += 1
        self.push_control_frame(token, payload)


__all__ = ["AgentSession", "CONTROL_QUEUE_MAX", "ControlStream", "SessionProtocol"]