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
import shutil
import time
from typing import Any

from fastapi import APIRouter, HTTPException, Request, WebSocket, WebSocketDisconnect

log = logging.getLogger(__name__)

ws_router = APIRouter(prefix="/dss-relay", tags=["dss-relay"])
config_router = APIRouter(prefix="/dss-relay", tags=["dss-relay"])
HUB_CHECK_INTERVAL_S = 2.0
AGENT_RECENT_WINDOW_S = 60.0
RELAY_COOLDOWN_S = 600.0
RELAY_RESTART_WINDOW_S = 120.0
RELAY_RESTART_LIMIT = 4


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
        self._record_qs: set[asyncio.Queue[bytes]] = set()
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
        self._last_switch_mono = 0.0
        self._last_raw_mono = 0.0
        # Monotonic lifetime restart counter (never reset across failovers).
        self.restart_count = 0
        self._recent_restarts: list[float] = []
        self._consecutive_first_timeouts = 0
        # Raw push (kind=10 H.264 Annex-B, kind=11 G.711 audio) server-side converters.
        self._raw_queues: dict[str, asyncio.Queue[bytes | None]] = {}
        self._raw_tasks: dict[str, asyncio.Task[None]] = {}
        self._audio_convs: dict[str, Any] = {}
        self._ffmpeg_bin: str | None = None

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
        self._stop_raw_converters()
        if self._idle is not None:
            self._idle.cancel()
            self._idle = None
        self.mgr._forget(self)
        self._broadcast(b"")
        if self.task is not None and not self.task.done():
            self.task.cancel()

    async def add_subscriber(self, *, for_recording: bool = False) -> asyncio.Queue[bytes]:
        if self._stopping:
            raise RuntimeError("relay hub is stopping")
        maxsize = 0 if for_recording else (40 if self.mode == "mp4" else (8 if self.mode == "mjpeg" else 40))
        q: asyncio.Queue[bytes] = asyncio.Queue(maxsize=maxsize)
        if for_recording:
            self._record_qs.add(q)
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
        self._record_qs.discard(q)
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
                await asyncio.sleep(10.0)
                if self.subs and not self._stopping and self.mgr.online:
                    self.mgr.send_stream_cmd("start", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent)
        except asyncio.CancelledError:
            raise

    def _ensure_ffmpeg(self) -> str:
        if not self._ffmpeg_bin:
            self._ffmpeg_bin = shutil.which("ffmpeg") or "ffmpeg"
        return self._ffmpeg_bin

    def _stop_raw_converters(self) -> None:
        for q in list(self._raw_queues.values()):
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(None)
        for t in list(self._raw_tasks.values()):
            if not t.done():
                t.cancel()
        self._raw_queues.clear()
        self._raw_tasks.clear()
        self._audio_convs.clear()

    def _feed_mp4_pair(self, agent: str, init: bytes | None, frag: bytes | None) -> None:
        if self._stopping:
            return
        if init:
            self.feed(2, init, agent=agent)
        if frag:
            self.feed(3, frag, agent=agent)

    async def _raw_mp4_worker(self, agent: str, q: asyncio.Queue[bytes | None]) -> None:
        """Per-source H.264 Annex-B -> fMP4 (-c:v copy) on the server; auto-restarts converter."""
        from .dss_relay_raw import RawMp4Converter  # noqa: PLC0415

        conv: Any = None

        async def _boot() -> Any:
            c = RawMp4Converter(self._ensure_ffmpeg(), fps=0, scale_width=0)
            await c.start(
                lambda b: self._feed_mp4_pair(agent, b, None),
                lambda b: self._feed_mp4_pair(agent, None, b),
            )
            return c

        try:
            conv = await _boot()
            while not self._stopping:
                chunk = await q.get()
                if chunk is None:
                    break
                try:
                    await conv.write(chunk)
                except Exception:
                    await conv.close()
                    conv = await _boot()
                    # Note: dropping a few raw packets after restart only affects
                    # until the next IDR (~1-2s); IDR arrives with SPS/PPS from RTSP.
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001
            log.debug("raw mp4 converter worker ended %s agent=%s: %s", self.cid, agent, exc)
        finally:
            if conv is not None:
                with contextlib.suppress(Exception):
                    await conv.close()

    async def _raw_mjpeg_worker(self, agent: str, q: asyncio.Queue[bytes | None]) -> None:
        """Server-side H.264 -> low-rate JPEG for mjpeg viewers (no school ffmpeg)."""
        ffmpeg = self._ensure_ffmpeg()
        while not self._stopping:
            proc = None
            try:
                proc = await asyncio.create_subprocess_exec(
                    ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
                    "-fflags", "+genpts+discardcorrupt", "-f", "h264", "-r", "25", "-i", "pipe:0",
                    "-an", "-vf", "fps=4,scale=480:-2:flags=fast_bilinear", "-f", "mjpeg", "-q:v", "8",
                    "pipe:1",
                    stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
                    stderr=asyncio.subprocess.DEVNULL,
                )

                async def pump_stdin() -> None:
                    assert proc is not None and proc.stdin is not None
                    while not self._stopping:
                        chunk = await q.get()
                        if chunk is None:
                            break
                        try:
                            proc.stdin.write(chunk)
                            await asyncio.wait_for(proc.stdin.drain(), timeout=5.0)
                        except Exception:
                            break
                    with contextlib.suppress(Exception):
                        assert proc is not None and proc.stdin is not None
                        proc.stdin.close()

                async def pump_jpegs() -> None:
                    assert proc is not None and proc.stdout is not None
                    buf = bytearray()
                    while not self._stopping:
                        data = await asyncio.wait_for(proc.stdout.read(65536), timeout=25.0)
                        if not data:
                            break
                        buf.extend(data)
                        while True:
                            s = buf.find(b"\xff\xd8")
                            e = buf.find(b"\xff\xd9", s + 2) if s >= 0 else -1
                            if s < 0 or e < 0:
                                if len(buf) > 512 * 1024:
                                    del buf[:-1024]
                                break
                            jpg = bytes(buf[s : e + 2])
                            del buf[: e + 2]
                            if not self._stopping:
                                self.feed(1, jpg, agent=agent)

                writer = asyncio.create_task(pump_stdin())
                reader = asyncio.create_task(pump_jpegs())
                done, pending = await asyncio.wait({writer, reader}, return_when=asyncio.FIRST_COMPLETED)
                for p in pending:
                    p.cancel()
                await asyncio.gather(*done, *pending, return_exceptions=True)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001
                log.debug("raw mjpeg converter error cid=%s: %s", self.cid, exc)
            finally:
                if proc is not None and proc.returncode is None:
                    with contextlib.suppress(Exception):
                        proc.kill()
                    with contextlib.suppress(Exception):
                        await asyncio.wait_for(proc.wait(), timeout=3)
            # Drain backlog before reconnecting so stale frames never pile up.
            while q.qsize() > 4:
                with contextlib.suppress(asyncio.QueueEmpty):
                    q.get_nowait()
            if self._stopping:
                return
            await asyncio.sleep(1.5)

    async def feed_raw(self, kind: int, payload: bytes, agent: str = "") -> None:
        """Handle raw push frames from pure-Go relay-agent (no ffmpeg on school box)."""
        now = _hub_monotonic()
        self._last_raw_mono = now
        if kind == 11:  # audio: [codecTag, raw...]
            from .dss_relay_raw import AudioPcmConverter  # noqa: PLC0415

            key = agent or "_"
            conv = self._audio_convs.get(key)
            if conv is None:
                conv = AudioPcmConverter()
                self._audio_convs[key] = conv
            if payload and len(payload) >= 1:
                pcm = conv.convert_sync(payload[0], payload[1:])
                if pcm:
                    self.feed(4, pcm, agent=agent)
            return
        if kind != 10 or not payload:
            return
        if agent and self.pinned_agent and agent != self.pinned_agent:
            # Let normal feed() single-source logic reject stray hosts.
            if now - self._last_stray_stop_mono > 8.0:
                self._last_stray_stop_mono = now
                self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality, target_agent=agent)
            return
        key = agent or "_default"
        q = self._raw_queues.get(key)
        if q is None:
            q = asyncio.Queue(maxsize=120)
            self._raw_queues[key] = q
            runner = self._raw_mjpeg_worker if self.mode == "mjpeg" else self._raw_mp4_worker
            self._raw_tasks[key] = asyncio.create_task(runner(key, q), name=f"dss-raw-{self.mode}-{self.cid}")
        if q.full():
            # Never block ingest WS; drop oldest queued raw chunk when converter is behind.
            with contextlib.suppress(asyncio.QueueEmpty):
                q.get_nowait()
        with contextlib.suppress(asyncio.QueueFull):
            q.put_nowait(payload)

    def stop(self) -> None:
        self._stopping = True
        self._stop_raw_converters()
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
        # Right after an encoder restart / agent failover, the OLD encoder may still
        # flush trailing fragments or its exit marker (kind=5). Never let those cut
        # the fresh stream or its viewers.
        in_switch_grace = now - self._last_switch_mono < 15.0 and self._last_switch_mono > 0
        if in_switch_grace:
            if kind == 5:
                return
            if agent and self.pinned_agent and agent != self.pinned_agent:
                return
        # Single-source lock: never mix fragments from two independent encoders.
        if self.source_agent is not None and agent and agent != self.source_agent:
            if now - self._last_stray_stop_mono > 8.0:
                self._last_stray_stop_mono = now
                self.mgr.send_stream_cmd("stop", self.cid, self.mode, self.quality, target_agent=agent)
            return

        self._last_media_mono = now
        recorder = getattr(self.mgr, "agent_media", None)
        if callable(recorder) and agent and kind in (1, 2, 3, 4):
            recorder(agent, len(payload))
        if kind == 2:  # mp4 init
            self.source_agent = agent or self.source_agent
            if not self.header:
                self.header = payload
                for q in list(self.subs):
                    self._init_unread[q] = True
                    with contextlib.suppress(asyncio.QueueFull):
                        q.put_nowait(payload)
            elif payload != self.header:
                # Encoder restarted or reconfigured: MSE viewers reconnect for a fresh
                # SourceBuffer; recording queues get the fresh moov directly so they can
                # roll a clean segment without losing audio continuity.
                log.info("dss relay init changed for %s %s from agent=%s; resetting stream", self.mode, self.cid, agent)
                self.header = payload
                self._received_media = False
                self._started_mono = now
                self._last_media_mono = now
                for q in list(self.subs):
                    while not q.empty():
                        with contextlib.suppress(asyncio.QueueEmpty):
                            q.get_nowait()
                    with contextlib.suppress(asyncio.QueueFull):
                        q.put_nowait(payload if q in self._record_qs else b"")
                    self._init_unread[q] = q not in self._record_qs
        elif kind == 3:  # mp4 media fragment (moof+mdat)
            if not self.header:
                return  # wait for init
            self.source_agent = agent or self.source_agent
            self._received_media = True
            self._consecutive_first_timeouts = 0
            self._broadcast_mp4(payload)
        elif kind == 1:  # mjpeg frame
            self.source_agent = agent or self.source_agent
            self._received_media = True
            self._consecutive_first_timeouts = 0
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 4:  # audio PCM
            self.source_agent = agent or self.source_agent
            self._received_media = True
            self._consecutive_first_timeouts = 0
            for q in list(self.subs):
                while q.full():
                    with contextlib.suppress(asyncio.QueueEmpty):
                        q.get_nowait()
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(payload)
        elif kind == 5:  # end (sent by the pinned source agent when its encoder stops)
            if agent and self.source_agent and agent != self.source_agent:
                return
            self.source_agent = None
            self.header = b""
            self._received_media = False
            # Drain pending fragments first for recording queues so the tail of the
            # recorded segment is preserved before the end sentinel.
            for q in list(self._record_qs):
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(b"")
            self._terminate_subscribers()

    def _broadcast_mp4(self, data: bytes) -> None:
        for q in list(self.subs):
            if q in self._record_qs:
                with contextlib.suppress(asyncio.QueueFull):
                    q.put_nowait(data)
                continue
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
        self.restart_count = 0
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
                first_budget = 12.0 if self.restart_count == 0 else 20.0
                first_timeout = not self._received_media and now - self._started_mono > first_budget
                media_stall = self._received_media and now - self._last_media_mono > 18.0
                # Raw push mode: if raw packets stopped arriving entirely for 20s,
                # the school encoder/network is stalled even before fMP4 reconfig.
                raw_stall = self._last_raw_mono > 0 and now - self._last_raw_mono > 20.0
                if agent_offline or first_timeout or media_stall or raw_stall:
                    alt = self.mgr.pick_agent_for(self.cid, self.mode, self.quality, exclude=self.pinned_agent or "")
                    fresh_candidates = [a for a in online_agents if a not in tried_agents]
                    reason = (
                        "source offline" if agent_offline else ("first-media timeout" if first_timeout else "media stalled")
                    )
                    # Unattended resilience: while viewers (or recorders) are still
                    # attached, NEVER give up and kick them — keep failing over with
                    # bounded backoff. Only a hub nobody watches may retire early.
                    if self.restart_count >= 8 and not self.subs:
                        log.info("dss relay hub %s %s idle after retries; retiring (%s)", self.mode, self.cid, reason)
                        self._terminate_subscribers()
                        break
                    target = (fresh_candidates or ([alt] if alt else []))[:1]
                    new_agent = target[0] if target else self.pinned_agent
                    only_self = not new_agent or new_agent == self.pinned_agent

                    # Push health cooldown: stop banging on a broken school encoder
                    # and mark this cid so callers fall back to local direct RTSP.
                    self._recent_restarts = [t for t in self._recent_restarts if now - t <= RELAY_RESTART_WINDOW_S]
                    if reason == "first-media timeout":
                        self._consecutive_first_timeouts += 1
                    else:
                        self._consecutive_first_timeouts = 0
                    too_many_restarts = len(self._recent_restarts) >= RELAY_RESTART_LIMIT - 1
                    single_self_loop = reason == "first-media timeout" and only_self and self._consecutive_first_timeouts >= 2
                    if too_many_restarts or single_self_loop:
                        log.warning(
                            "dss relay hub %s %s unhealthy (%s, restarts=%s, recent=%s, only_self=%s); cooling down %ss",
                            self.mode, self.cid, reason, self.restart_count, len(self._recent_restarts), only_self,
                            int(RELAY_COOLDOWN_S),
                        )
                        marker = getattr(self.mgr, "mark_cooldown", None)
                        if callable(marker):
                            marker(self.cid, RELAY_COOLDOWN_S)
                        self._terminate_subscribers()
                        break
                    self._recent_restarts.append(now)
                    if new_agent:
                        tried_agents.add(new_agent)
                    self.restart_count += 1
                    if self.restart_count % 6 == 0:
                        # Periodically forget failed hosts so a recovered school box is retried.
                        tried_agents.clear()
                    log.info(
                        "dss relay hub %s %s restarting (%s), switching %s -> %s (attempt %s)",
                        self.mode, self.cid, reason, self.pinned_agent, new_agent, self.restart_count,
                    )
                    # Restart encoder on old agent too (stopStream shortens its lease so
                    # a stale zombie encoder does not keep pushing kind=5 later).
                    self.mgr.send_stream_cmd(
                        "restart", self.cid, self.mode, self.quality, pinned_agent=self.pinned_agent
                    )
                    self._stop_raw_converters()
                    self.source_agent = None
                    self.header = b""
                    self._received_media = False
                    self._last_raw_mono = 0.0
                    self._started_mono = now
                    self._last_media_mono = now
                    self._last_switch_mono = now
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
            self._stop_raw_converters()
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
        # Runtime stats for /link-topology (pure memory).
        self._known_agents: set[str] = set()
        self.last_disconnected_at: dict[str, float] = {}
        self.connected_recent: dict[str, list[float]] = {}
        self.disconnected_recent: dict[str, list[float]] = {}
        self.bytes_recent: dict[str, list[tuple[float, int]]] = {}
        self.last_media_mono: dict[str, float] = {}
        # Per-cid relay cooldown (monotonic deadline) after repeated unhealthy retries.
        self.cooldown_until: dict[str, float] = {}
        # Runtime link mode: "auto" (relay preferred, fallback direct) or "direct".
        self._mode = "auto"
        self._mode_loaded = False

    @property
    def mode(self) -> str:
        return self._mode

    @mode.setter
    def mode(self, value: str) -> None:
        self._mode = value if value in ("auto", "direct") else "auto"
        self._mode_loaded = True

    @property
    def online(self) -> bool:
        return len(self.lanes) > 0

    # -- agent liveness statistics ------------------------------------------
    def _prune_agent(self, agent: str, now: float | None = None) -> None:
        now = _hub_monotonic() if now is None else now
        for bucket in (self.connected_recent, self.disconnected_recent):
            lst = bucket.get(agent)
            if lst is not None:
                bucket[agent] = [t for t in lst if now - t <= AGENT_RECENT_WINDOW_S]
        samples = self.bytes_recent.get(agent)
        if samples is not None:
            self.bytes_recent[agent] = [(t, n) for t, n in samples if now - t <= AGENT_RECENT_WINDOW_S]

    def agent_connected(self, agent: str) -> None:
        name = agent or "default"
        now = _hub_monotonic()
        self._known_agents.add(name)
        self.last_disconnected_at[name] = 0.0
        self.connected_recent.setdefault(name, []).append(now)
        self._prune_agent(name, now)

    def agent_disconnected(self, agent: str) -> None:
        name = agent or "default"
        now = _hub_monotonic()
        self._known_agents.add(name)
        self.disconnected_recent.setdefault(name, []).append(now)
        if self.agent_lanes(name) == 0:
            self.last_disconnected_at[name] = time.time()
        self._prune_agent(name, now)

    def agent_media(self, agent: str, nbytes: int = 0) -> None:
        name = agent or "default"
        now = _hub_monotonic()
        self._known_agents.add(name)
        self.last_media_mono[name] = now
        if nbytes > 0:
            self.bytes_recent.setdefault(name, []).append((now, int(nbytes)))
        self._prune_agent(name, now)

    def agent_recent_counts(self, agent: str, now: float | None = None) -> tuple[int, int, int, float | None]:
        now = _hub_monotonic() if now is None else now
        self._prune_agent(agent, now)
        connected = len(self.connected_recent.get(agent, ()))
        disconnected = len(self.disconnected_recent.get(agent, ()))
        total_bytes = sum(n for _t, n in self.bytes_recent.get(agent, ()))
        last_media = self.last_media_mono.get(agent)
        age = max(0.0, now - last_media) if last_media else None
        return connected, disconnected, total_bytes, age

    def agent_lanes(self, agent: str) -> int:
        return sum(1 for name in self.lane_agents.values() if name == agent)

    def known_agents(self) -> set[str]:
        return (
            set(self._known_agents)
            | set(self.lane_agents.values())
            | set(self.last_media_mono)
            | set(self.last_disconnected_at)
            | set(self.connected_recent)
            | set(self.disconnected_recent)
            | set(self.bytes_recent)
        )

    # -- cooldown -----------------------------------------------------------
    def mark_cooldown(self, cid: str, seconds: float = RELAY_COOLDOWN_S) -> None:
        self.cooldown_until[cid] = _hub_monotonic() + float(seconds)

    def clear_cooldown(self, cid: str) -> None:
        self.cooldown_until.pop(cid, None)

    def in_cooldown(self, cid: str) -> bool:
        until = self.cooldown_until.get(cid)
        if not until:
            return False
        if until > _hub_monotonic():
            return True
        self.cooldown_until.pop(cid, None)
        return False

    # -- link mode ----------------------------------------------------------
    def apply_mode(self, mode: str) -> str:
        self.mode = mode
        return self._mode

    def sync_mode_from_cache(self) -> str:
        """Synchronously adopt the cached settings value if not loaded yet."""
        if self._mode_loaded:
            return self.mode
        try:
            from .settings_store import get_store  # noqa: PLC0415

            values = get_store().cached()
        except Exception:  # noqa: BLE001
            values = None
        if values is not None:
            raw = str(values.get("dss_relay_mode") or "auto")
            self.apply_mode(raw)
        return self.mode

    async def load_mode(self, database: Any = None) -> str:
        if self._mode_loaded:
            return self.mode
        values: dict[str, Any] | None = None
        if database is not None:
            try:
                from .settings_store import get_store  # noqa: PLC0415

                async with database.sessionmaker() as session:
                    values = await get_store().load(session)
            except Exception:  # noqa: BLE001
                values = None
        if values is None:
            return self.sync_mode_from_cache()
        raw = str(values.get("dss_relay_mode") or "auto")
        return self.apply_mode(raw)

    async def set_mode(self, database: Any, mode: str) -> str:
        if mode not in ("auto", "direct"):
            raise ValueError("mode must be auto or direct")
        self.apply_mode(mode)
        if database is not None:
            from .settings_store import get_store  # noqa: PLC0415

            async with database.sessionmaker() as session:
                await get_store().patch(session, {"dss_relay_mode": mode})
        return self.mode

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
        """Send stream start/stop/restart to ONE lane of ONE agent only.

        Sending to all 4 lanes of a school host used to trigger 4 concurrent
        restarts that killed each other's freshly spawned ffmpeg.
        """
        if not self.lanes:
            return
        agent_target = target_agent or pinned_agent or self.pick_agent_for(cid, mode, quality)
        text = json.dumps({"cmd": cmd, "cid": cid, "mode": mode, "q": quality})
        online_agents = set(self.lane_agents.values())
        fallback_single = len(online_agents) == 1 and target_agent is None
        candidates = [
            (lid, ws) for lid, ws in sorted(self.lanes.items())
            if self.lane_agents.get(lid, agent_target) == agent_target
        ]
        if not candidates and fallback_single:
            candidates = sorted(self.lanes.items())[:1]
        elif candidates:
            candidates = candidates[:1]
        for _lid, ws in candidates:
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


async def _check_relay_token(supplied: str, app: Any) -> bool:
    from .settings_store import get_store  # noqa: PLC0415

    if not supplied:
        return False
    settings = app.state.settings
    if supplied == str(settings.secret_key):
        return True
    database = getattr(app.state, "db", None)
    if database is not None:
        async with database.sessionmaker() as session:
            values = await get_store().load(session)
        if values.get("api_key") and supplied == str(values["api_key"]):
            return True
    return False


async def _auth_relay_ws(websocket: WebSocket) -> bool:
    supplied = websocket.headers.get("x-relay-token", "")
    if not supplied:
        auth = websocket.headers.get("authorization", "")
        if auth.lower().startswith("bearer "):
            supplied = auth[7:].strip()
    return await _check_relay_token(supplied, websocket.app)


@config_router.get("/config")
async def relay_cloud_config(request: Request) -> dict[str, Any]:
    """School relay-agent pulls its DSS account list and LAN address from cloud.

    Credentials are never baked into installer packages or written by the
    sidecar to ``relay-config.json`` — the relay fetches them on boot and
    refreshes periodically, so account changes in cloud apply without reinstall.
    """
    supplied = request.headers.get("x-relay-token", "")
    auth = request.headers.get("authorization", "")
    if auth.lower().startswith("bearer "):
        supplied = auth[7:].strip() or supplied
    if not await _check_relay_token(supplied, request.app):
        raise HTTPException(status_code=401, detail="invalid relay token")

    from .dss import _parse_accounts_config  # noqa: PLC0415
    from .settings_store import get_store  # noqa: PLC0415

    settings = request.app.state.settings
    from observatory.core.config import DEFAULT_CONSOLE_HOST  # noqa: PLC0415

    accounts = _parse_accounts_config(settings)
    database = getattr(request.app.state, "db", None)
    if database is not None:
        async with database.sessionmaker() as session:
            values = await get_store().load(session)
        raw_allow = str(values.get("dss_relay_usernames", "") or "")
        for sep in (",", ";", "\n", " ", "\t"):
            raw_allow = raw_allow.replace(sep, ",")
        allow = {p.strip().lower() for p in raw_allow.split(",") if p.strip()}
        if allow:
            accounts = [a for a in accounts if str(a.get("username") or "").lower() in allow]

    host = settings.console_hosts[0] if settings.console_hosts else request.url.hostname or DEFAULT_CONSOLE_HOST
    scheme = "wss" if request.url.scheme in ("https", "wss") else "ws"
    return {
        "relay_url": f"{scheme}://{host}/api/v1/dss-relay/ingest",
        "base_url": "https://172.16.3.2",
        "accounts": accounts,
        "lanes": 4,
        "ttl_seconds": 300,
    }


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
        manager.agent_connected(agent_name)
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
                    if kind in (10, 11):
                        await hub.feed_raw(kind, payload, agent=agent_name)
                    else:
                        hub.feed(kind, payload, agent=agent_name)
    except (WebSocketDisconnect, RuntimeError) as exc:
        log.debug("dss relay lane closed normally: %s", exc)
    except Exception as exc:  # noqa: BLE001
        log.debug("dss relay lane error: %s", exc)
    finally:
        async with manager._lane_lock:
            manager.lanes.pop(lane_id, None)
            manager.lane_agents.pop(lane_id, None)
            manager.agent_disconnected(agent_name)
            log.info("dss relay lane disconnected id=%s remaining=%s", lane_id, len(manager.lanes))
        with contextlib.suppress(Exception):
            await websocket.close()
