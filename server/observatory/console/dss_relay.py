"""In-school push relay for DSS streams.

An in-school agent (relay-agent, running on SEEWO / class-8 Windows host) opens
several persistent outbound WSS connections to ``/api/v1/dss-relay/ingest`` and
authenticates with the shared relay token. Viewers hitting ``/api/v1/dss/ws`` or
``/dss/stream`` or ``/dss/ws-audio`` subscribe to RemoteHub objects here; media is
multiplexed over the already-established WSS lanes so playback never depends on
per-viewer cross-border TCP/TLS handshakes.

If no relay lane is online (or a specific channel fails to start), callers fall
back to the legacy local ffmpeg StreamHub.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
import time
from typing import Any

from fastapi import APIRouter, WebSocket, WebSocketDisconnect

log = logging.getLogger(__name__)

ws_router = APIRouter(prefix="/dss-relay", tags=["dss-relay"])
HUB_CHECK_INTERVAL_S = 2.0


async def _hub_sleep(seconds: float) -> None:
    await asyncio.sleep(seconds)


def _hub_monotonic() -> float:
    return time.monotonic()


class RemoteHub:
    """Drop-in replacement for StreamHub / AudioHub backed by school push."""

    def __init__(self, cid: str, mode: str, quality: str, mgr: "RelayManager") -> None:
        self.cid = cid
        self.mode = mode  # mp4 | mjpeg | audio
        self.quality = quality  # low | mid | hd
        self.mgr = mgr
        self.key = (cid, mode, quality)
        self.header = b""
        self.subs: set[asyncio.Queue[bytes]] = set()
        self._init_unread: dict[asyncio.Queue[bytes], bool] = {}
        self.task: asyncio.Task[None] | None = None
        self.proc = None  # compatibility with callers inspecting proc
        self._stopping = False
        self._idle: asyncio.TimerHandle | None = None
        self._started_mono = _hub_monotonic()
        self._last_media_mono = _hub_monotonic()
        self._received_media = False
        self.pinned_agent: str | None = None
        self.source_agent: str | None = None
        self._last_stray_stop_mono = 0.0

    @property
    def ref_count(self) -> int:
        return len(self.subs)

    def _terminate_subscribers(self) -> None:
        """Mark this generation as dying IMMEDIATELY and push end marker.

        Never revive a dying RemoteHub via add_subscriber: a replacement hub
        must be created cleanly so two _run loops never fight over the school
        encoder's start/stop lease.
        """
        self._stopping = True
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None
        self.mgr._forget(self)
        self._broadcast(b"")
        if self.task is not None and not self.task.done():
            self.task.cancel()

    async def add_subscriber(self) -> asyncio.Queue[bytes]:
        if self._stopping:
            raise RuntimeError("relay hub is stopping")
        maxsize = 40 if self.mode == "mp4" else (8 if self.mode == "mjpeg" else 40)
        q: asyncio.Queue[bytes] = asyncio.Queue(maxsize=maxsize)
        self._init_unread[q] = True
        if self.header and self.mode == "mp4":
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(self.header)
            self._init_unread[q] = False
        self.subs.add(q)
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None
        if self.task is None:
            self.task = asyncio.create_task(self._run(), name=f"dss-relay-{self.mode}-{self.cid}")
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        self._init_unread.pop(q, None)
        self.subs.discard(q)
        if not self.subs and not self._stopping and self._idle is None:
            self._idle = asyncio.get_running_loop().call_later(6.0, self._idle_expire)

    def _idle_expire(self) -> None:
        self._idle = None
        if not self.subs:
            self.stop()

    async def renew_loop(self) -> None:
        """Periodically renew the school-side demand lease while viewers exist."""
        try:
            while self.subs and not self._stopping:
                await asyncio.sleep(5.0)
                if self.subs and not self._stopping and self.mgr.online:
                    self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent)
        except asyncio.CancelledError:
            raise

    def stop(self) -> None:
        self._stopping = True
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None
        if self.task is not None and not self.task.done():
            self.task.cancel()
        # Tell school agent we no longer need this stream (pinned to same agent).
        if self.mgr.online:
            self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent)
        self.mgr._forget(self)

    def feed(self, kind: int, payload: bytes, agent: str = "") -> None:
        now = _hub_monotonic()
        # Single-source lock: never mix fragments from two independent encoders.
        if self.source_agent is not None and agent and agent != self.source_agent:
            if now - self._last_stray_stop_mono > 8.0:
                self._last_stray_stop_mono = now
                self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality, target_agent=agent)
            return

        self._last_media_mono = now
        if kind == 2:  # mp4 init
            self.source_agent = agent or self.source_agent
            if not self.header:
                self.header = payload
                for q in list(self.subs):
                    self._init_unread[q] = True
                    with contextlib.suppress(asyncio.QueueFull):
                        q.put_nowait(payload)
            elif payload != self.header:
                # Encoder restarted or reconfigured: force clean reconnect so MSE never
                # decodes new moof fragments against stale initialization segment.
                log.info("dss relay init changed for %s %s from agent=%s; resetting stream", self.mode, self.cid, agent)
                self.header = payload
                self._received_media = False
                self._started_mono = now
                for q in list(self.subs):
                    while not q.empty():
                        with contextlib.suppress(asyncio.QueueEmpty):
                            q.get_nowait()
                    with contextlib.suppress(asyncio.QueueFull):
                        q.put_nowait(b"")
        elif kind == 3:  # mp4 media fragment (moof+mdat)
            if not self.header:
                return  # wait for init
            self.source_agent = agent or self.source_agent
            self._received_media = True
            self._broadcast_mp4(payload)
        elif kind == 1:  # mjpeg frame
            self.source_agent = agent or self.source_agent
            self._received_media = True
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 4:  # audio PCM
            self.source_agent = agent or self.source_agent
            self._received_media = True
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 5:  # end
            if agent and self.source_agent and agent != self.source_agent:
                return
                self.source_agent = None
                self.header = b""
                self._received_media = False
                self._terminate_subscribers()

    def _broadcast_mp4(self, data: bytes) -> None:
        for q in list(self.subs):
            if q.full():
                # Never drop mid-stream reference fragments (causes corrupted
                # macroblocks / green screen). End this subscriber cleanly so
                # frontend reconnects with a fresh init segment.
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(b"")
                continue
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(data)

    def _broadcast(self, data: bytes) -> None:
        for q in list(self.subs):
            while q.full():
                with contextlib.suppress(asyncio.QueueEmpty):
                    q.get_nowait()
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(data)

    async def _run(self) -> None:
        self.mgr._register(self)
        self.pinned_agent = self.mgr.pick_agent_for(self.cid, self.mode, self.quality)
        self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent)
        renew_task = asyncio.create_task(self.renew_loop(), name=f"dss-relay-renew-{self.cid}")
        tried_agents: set[str] = set()
        if self.pinned_agent:
            tried_agents.add(self.pinned_agent)
        restart_count = 0
        try:
            while True:
                await _hub_sleep(HUB_CHECK_INTERVAL_S)
                now = _hub_monotonic()
                online_agents = set(self.mgr.lane_agents.values())
                # Fail over when the source host lost all lanes, or a full cycle of
                # retries on the current agent produced no first frame / stalled.
                agent_offline = (
                    self.source_agent
                    and self.source_agent not in online_agents
                    and now - self._last_media_mono > 8.0
                )
                first_budget = 12.0 if restart_count == 0 else 20.0
                first_timeout = not self._received_media and now - self._started_mono > first_budget
                media_stall = self._received_media and now - self._last_media_mono > 18.0
                if agent_offline or first_timeout or media_stall:
                    alt = self.mgr.pick_agent_for(self.cid, self.mode, self.quality, exclude=self.pinned_agent or "")
                    fresh_candidates = [a for a in online_agents if a not in tried_agents]
                    reason = (
                        "source offline" if agent_offline else ("first-media timeout" if first_timeout else "media stalled")
                    )
                    # Prefer switching to an untried online agent; after all agents
                    # have been tried once, restart once more on the same agent (local
                    # encoder restart on the school box may just be slow to warm up).
                    if restart_count >= 4 or (not fresh_candidates and not self.subs):
                        log.info(
                            "dss relay hub %s %s giving up (%s); ending subscribers",
                            self.mode, self.cid, reason,
                        )
                        self._terminate_subscribers()
                        break
                    target = (fresh_candidates or ([alt] if alt else []))[:1]
                    new_agent = target[0] if target else self.pinned_agent
                    if new_agent:
                        tried_agents.add(new_agent)
                    restart_count += 1
                    log.info(
                        "dss relay hub %s %s restarting (%s), switching %s -> %s (attempt %s)",
                        self.mode, self.cid, reason, self.pinned_agent, new_agent, restart_count,
                    )
                    # Restart encoder on old agent too (stopStream shortens its lease so
                    # a stale zombie encoder does not keep pushing kind=5 later).
                    self.mgr.send_stream_cmd(
                        "restart", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent
                    )
                    self.source_agent = None
                    self.header = b""
                    self._received_media = False
                    self._started_mono = now
                    self._last_media_mono = now
                    self.pinned_agent = new_agent
                    # Intentionally do NOT push b"" into subscriber queues here:
                    # dss_ws treats b"" as a fatal disconnect. The old init is
                    # already invalidated, so keep existing clients connected and
                    # resume when fresh kind=2 init arrives from the new encoder.
                    self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent)
        except asyncio.CancelledError:
            raise
        finally:
            renew_task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await renew_task
            # Retire this generation cleanly. NEVER send stream "stop" here:
            # a replacement hub or a failover restart may already hold a fresh
            # encoder lease on the same agent, and stopStream shortens its lease.
            self._stopping = True
            self.mgr._forget(self)
                # Do NOT self.subs.clear(): remove_subscriber() on active WS handlers
                # still relies on ref_count to drive idle cleanup and ownership.


class RelayManager:
    def __init__(self) -> None:
        self.lanes: dict[int, WebSocket] = {}
        self.lane_agents: dict[int, str] = {}
        self._lane_lock = asyncio.Lock()
        self.hubs: dict[tuple[str, str, str], RemoteHub] = {}
        self.cameras_cache: list[dict[str, Any]] = []
        self._pending_channel_futs: list[asyncio.Future[list[dict[str, Any]]]] = []
        self.last_hello_mono = 0.0
        self.accounts: list[str] = []
        self._rr_counter = 0

    @property
    def online(self) -> bool:
        return len(self.lanes) > 0

    def _agents(self) -> list[str]:
        return sorted(set(self.lane_agents.values()) or {"default"})

    def send_json(self, msg: dict[str, Any]) -> None:
        if not self.lanes:
            return
        self._rr_counter = (self._rr_counter + 1) % 1000
        lanes = sorted(self.lanes.items())
        _idx, ws = lanes[self._rr_counter % len(lanes)]
        with contextlib.suppress(Exception):
            asyncio.get_running_loop().create_task(self._safe_send(ws, json.dumps(msg)))

    def pick_agent_for(self, cid: str, mode: str, quality: str, exclude: str = "") -> str:
        agents = [a for a in self._agents() if a != exclude] or self._agents()
        h = 0
        for b in f"{cid}|{mode}|{quality}".encode():
            h = (h * 31 + b) & 0x7FFFFFFF
        return agents[h % len(agents)]

    def send_stream_cmd(
        self,
        cmd: str,
        cid: str,
        mode: str,
        quality: str,
        pinned_agent: str | None = None,
        target_agent: str | None = None,
    ) -> None:
        """Send stream start/stop to every lane of ONE agent only (never re-hash mid-stream)."""
        if not self.lanes:
            return
        agent_target = target_agent or pinned_agent or self.pick_agent_for(cid, mode, quality)
        text = json.dumps({"cmd": cmd, "cid": cid, "mode": mode, "q": quality})
        online_agents = set(self.lane_agents.values())
        fallback_single = len(online_agents) == 1 and target_agent is None
        for lid, ws in list(self.lanes.items()):
            agent = self.lane_agents.get(lid, agent_target)
            if agent == agent_target or fallback_single:
                with contextlib.suppress(Exception):
                    asyncio.get_running_loop().create_task(self._safe_send(ws, text))

    @staticmethod
    async def _safe_send(ws: WebSocket, text: str) -> None:
        with contextlib.suppress(Exception):
            await ws.send_text(text)

    def _register(self, hub: RemoteHub) -> None:
        self.hubs[hub.key] = hub

    def _forget(self, hub: RemoteHub) -> None:
        if self.hubs.get(hub.key) is hub:
            self.hubs.pop(hub.key, None)

    async def fetch_cameras(self, timeout: float = 8.0) -> list[dict[str, Any]]:
        if not self.online:
            return []
        fut: asyncio.Future[list[dict[str, Any]]] = asyncio.get_running_loop().create_future()
        self._pending_channel_futs.append(fut)
        self.send_json({"cmd": "list_channels"})
        try:
            res = await asyncio.wait_for(fut, timeout=timeout)
            if res:
                self.cameras_cache = res
                return res
        except Exception as exc:  # noqa: BLE001
            log.debug("dss relay fetch_cameras via school timed out/failed: %s", exc)
        finally:
            with contextlib.suppress(ValueError):
                self._pending_channel_futs.remove(fut)
        return self.cameras_cache


manager = RelayManager()


def _parse_relay_frame(data: bytes) -> tuple[int, str, str, bytes] | None:
    # Header: [0xD5, 1, kind, qCode, cidHi, cidLo, modeLen, mode..., cid..., payload]
    if len(data) < 7 or data[0] != 0xD5 or data[1] != 1:
        return None
    kind = data[2]
    q_code = data[3]
    quality = {0: "low", 2: "hd"}.get(q_code, "mid")
    cid_len = (data[4] << 8) | data[5]
    mode_len = data[6]
    off = 7
    if len(data) < off + mode_len + cid_len:
        return None
    mode = data[off : off + mode_len].decode("utf-8", "replace")
    cid = data[off + mode_len : off + mode_len + cid_len].decode("utf-8", "replace")
    payload = data[off + mode_len + cid_len :]
    return kind, cid, f"{mode}:{quality}", payload


def _parse_key(key_str: str) -> tuple[str, str]:
    mode, quality = key_str.split(":", 1)
    return mode, quality


async def _auth_relay_ws(websocket: WebSocket) -> bool:
    from .settings_store import get_store  # noqa: PLC0415

    supplied = websocket.headers.get("x-relay-token", "")
    if not supplied:
        auth = websocket.headers.get("authorization", "")
        if auth.lower().startswith("bearer "):
            supplied = auth[7:].strip()
    if not supplied:
        return False
    settings = websocket.app.state.settings
    if supplied == str(settings.secret_key):
        return True
    database = getattr(websocket.app.state, "db", None)
    if database is not None:
        async with database.sessionmaker() as session:
            values = await get_store().load(session)
        if values.get("api_key") and supplied == str(values["api_key"]):
            return True
    return False


@ws_router.websocket("/ingest")
async def relay_ingest_ws(websocket: WebSocket) -> None:
    if not await _auth_relay_ws(websocket):
        await websocket.close(code=4401)
        return
    await websocket.accept()
    lane_id = id(websocket)
    agent_name = websocket.query_params.get("agent") or "default"
    async with manager._lane_lock:
        manager.lanes[lane_id] = websocket
        manager.lane_agents[lane_id] = agent_name
        log.info(
            "dss relay lane connected id=%s agent=%s total_lanes=%s",
            lane_id, agent_name, len(manager.lanes),
        )
        if len(manager.lanes) == 1:
            await websocket.send_text(json.dumps({"cmd": "list_channels"}))
    try:
        while True:
            msg = await websocket.receive()
            if msg.get("type") == "websocket.disconnect":
                break
            text = msg.get("text")
            data = msg.get("bytes")
            if text:
                with contextlib.suppress(Exception):
                    obj = json.loads(text)
                    t = obj.get("type")
                    if t == "hello_ack":
                        manager.last_hello_mono = time.monotonic()
                        accts = obj.get("accounts")
                        if isinstance(accts, list):
                            manager.accounts = accts
                    elif t == "channels":
                        cams = obj.get("cameras") or []
                        log.info("dss relay received channels list count=%s", len(cams) if isinstance(cams, list) else -1)
                        if isinstance(cams, list) and cams:
                            manager.cameras_cache = cams
                            pending = list(manager._pending_channel_futs)
                            manager._pending_channel_futs.clear()
                            for fut in pending:
                                if not fut.done():
                                    fut.set_result(cams)
            elif data:
                parsed = _parse_relay_frame(data)
                if not parsed:
                    continue
                kind, cid, key_str, payload = parsed
                mode, quality = _parse_key(key_str)
                # Route audio to mode="audio", quality="mid" bucket.
                if mode == "audio":
                    hub_key = (cid, "audio", quality)
                    if hub_key not in manager.hubs:
                        hub_key = (cid, "audio", "mid")
                else:
                    hub_key = (cid, mode, quality)
                hub = manager.hubs.get(hub_key)
                if hub is not None:
                    hub.feed(kind, payload, agent=agent_name)
    except (WebSocketDisconnect, RuntimeError) as exc:
        log.debug("dss relay lane closed normally: %s", exc)
    except Exception as exc:  # noqa: BLE001
        log.debug("dss relay lane error: %s", exc)
    finally:
        async with manager._lane_lock:
            manager.lanes.pop(lane_id, None)
            manager.lane_agents.pop(lane_id, None)
            log.info("dss relay lane disconnected id=%s remaining=%s", lane_id, len(manager.lanes))
        with contextlib.suppress(Exception):
            await websocket.close()
