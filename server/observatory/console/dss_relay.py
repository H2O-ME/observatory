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
        self._started_mono = time.monotonic()
        self._last_media_mono = time.monotonic()
        self._received_media = False

    @property
    def ref_count(self) -> int:
        return len(self.subs)

    async def add_subscriber(self) -> asyncio.Queue[bytes]:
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
        if self.task is None or self.task.done():
            self._stopping = False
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
                    self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality)
        except asyncio.CancelledError:
            raise

    def stop(self) -> None:
        self._stopping = True
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None
        if self.task is not None and not self.task.done():
            self.task.cancel()
        # Tell school agent we no longer need this stream (pinned to same lane).
        if self.mgr.online:
            self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality)
        self.mgr._forget(self)

    def feed(self, kind: int, payload: bytes) -> None:
        self._last_media_mono = time.monotonic()
        if kind == 2:  # mp4 init
            if not self.header:
                self.header = payload
                for q in list(self.subs):
                    self._init_unread[q] = True
                    with contextlib.suppress(asyncio.QueueFull):
                        q.put_nowait(payload)
        elif kind == 3:  # mp4 media fragment (moof+mdat)
            if not self.header:
                return  # wait for init
            self._received_media = True
            self._broadcast_mp4(payload)
        elif kind == 1:  # mjpeg frame
            self._received_media = True
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 4:  # audio PCM
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 5:  # end
            self._broadcast(b"")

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
        self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality)
        renew_task = asyncio.create_task(self.renew_loop(), name=f"dss-relay-renew-{self.cid}")
        # Watchdog: fail hub if school side cannot start within 25s or stalls >25s.
        try:
            while True:
                await asyncio.sleep(3.0)
                now = time.monotonic()
                if not self._received_media and now - self._started_mono > 25.0:
                    log.info("dss relay hub %s %s timed out waiting first media; broadcasting end", self.mode, self.cid)
                    self._broadcast(b"")
                    break
                if self._received_media and now - self._last_media_mono > 30.0:
                    log.info("dss relay hub %s %s media stalled; broadcasting end", self.mode, self.cid)
                    self._broadcast(b"")
                    break
        except asyncio.CancelledError:
            raise
        finally:
            renew_task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await renew_task
            if self.mgr.online:
                self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality)
            self.mgr._forget(self)
            self.subs.clear()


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

    def send_stream_cmd(self, cmd: str, cid: str, mode: str, quality: str) -> None:
        """Send stream start/stop to every lane of ONE deterministic agent.

        Every lane of that agent receives the command (agent dedupes via its
        stream lease map), and the other school agent never starts an upload.
        """
        if not self.lanes:
            return
        agents = self._agents()
        h = 0
        for b in f"{cid}|{mode}|{quality}".encode():
            h = (h * 31 + b) & 0x7FFFFFFF
        target_agent = agents[h % len(agents)]
        text = json.dumps({"cmd": cmd, "cid": cid, "mode": mode, "q": quality})
        for lid, ws in list(self.lanes.items()):
            agent = self.lane_agents.get(lid, target_agent if len(agents) == 1 else "")
            if agent == target_agent or (len(agents) == 1):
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
                    hub.feed(kind, payload)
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
